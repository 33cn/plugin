package rollup

import (
	"fmt"
	"math"
	"math/big"
	"strings"

	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
	"github.com/33cn/plugin/plugin/crypto/bls"
	pt "github.com/33cn/plugin/plugin/dapp/paracross/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rollup/types"
	"google.golang.org/protobuf/encoding/protowire"
)

// A fixed proof reserve keeps the cut independent of fee payer, rate, local
// index cache and signer arrival order, including across validator rotations.
const maxProofKeys = 128

func commitAction(cp *rtypes.CheckPoint) *rtypes.RollupAction {
	return &rtypes.RollupAction{Ty: rtypes.TyCommitAction, Value: &rtypes.RollupAction_Commit{Commit: cp}}
}

func crossAction(cross *pt.RollupCrossTx) *pt.ParacrossAction {
	return &pt.ParacrossAction{Ty: pt.TyActionRollupCrossTx, Value: &pt.ParacrossAction_RollupCrossTx{RollupCrossTx: cross}}
}

// Bound the actual protobuf transport, including both copies of the group
// head in Transactions.Tx(). Reserve a PQ signature even for a legacy payer.
type batchBudget struct {
	proof                            *rtypes.CheckPoint
	head, tail, crossBase, indexSize int
}

func newBatchBudget(title string) *batchBudget {
	cp := &rtypes.CheckPoint{ChainTitle: title, CommitRound: math.MaxInt64, CrossTxSyncedHeight: math.MaxInt64,
		AggregateValidatorSign: make([]byte, bls.BLSSignatureLength)}
	for i := 0; i < maxProofKeys; i++ {
		cp.ValidatorPubs = append(cp.ValidatorPubs, make([]byte, bls.BLSPublicKeyLength))
	}
	outer := &types.Transaction{ChainID: -1, Fee: math.MaxInt64, Nonce: math.MaxInt64, To: strings.Repeat("x", 128),
		GroupCount: 2, Header: make([]byte, 32), Next: make([]byte, 32), Execer: []byte(rtypes.RollupX),
		Signature: &types.Signature{Ty: types.EncodeSignID(types.PQCryptoID, types.PQAddressID),
			Pubkey: make([]byte, leansphincs.PubKeySize), Signature: make([]byte, leansphincs.SigSize+32)}}
	b := &batchBudget{proof: cp, head: types.Size(outer)}
	outer.Execer = []byte(pt.ParaX)
	b.tail = types.Size(outer)
	cross := &pt.RollupCrossTx{ChainTitle: title, CommitRound: math.MaxInt64}
	// Allow up to 5 bytes for growth of the action's embedded message length.
	b.crossBase = types.Size(crossAction(cross)) + 5
	idx := &pt.CrossTxIndex{BlockHeight: math.MaxInt64, FilterIndex: math.MaxInt32, TxHash: make([]byte, 32)}
	b.indexSize = 1 + protowire.SizeBytes(types.Size(idx))
	return b
}

func (b *batchBudget) size(batch *rtypes.BlockBatch, crossCount int) int {
	b.proof.Batch = batch
	head := b.head + 1 + protowire.SizeBytes(types.Size(commitAction(b.proof)))
	if crossCount == 0 {
		return head
	}
	tail := b.tail + 1 + protowire.SizeBytes(b.crossBase+crossCount*b.indexSize)
	group := 2 + protowire.SizeBytes(head) + protowire.SizeBytes(tail)
	return head + 1 + protowire.SizeBytes(group)
}

type batchPart struct {
	startIndex int32
	batch      *rtypes.BlockBatch
	hashes     [][]byte
	signs      []crypto.Signature
}

// Preview a candidate without modifying the previous slice or the source block.
// The placeholder hash/signature have their final encoded lengths.
func (part batchPart) candidate(header *types.Header, detail *types.BlockDetail, i int, full bool) (batchPart, error) {
	old := part.batch
	b := &rtypes.BlockBatch{TxVersion: old.TxVersion, BlockHeaders: old.BlockHeaders,
		TxList: old.TxList, PubKeyList: old.PubKeyList, TxAddrIDList: old.TxAddrIDList,
		AggregateTxSign: old.AggregateTxSign, CrossTxCheckHash: old.CrossTxCheckHash, CrossTxResults: old.CrossTxResults}
	part.batch = b
	if len(b.BlockHeaders) == 0 || b.BlockHeaders[len(b.BlockHeaders)-1] != header {
		b.BlockHeaders = append(b.BlockHeaders, header)
	}
	if i < 0 { // empty block
		return part, nil
	}
	tx := detail.Block.Txs[i]
	if tx == nil {
		return part, types.ErrInvalidParam
	}
	if full {
		if i+1 < len(detail.Block.Txs) {
			b.BlockFragIndex = int32(i + 1)
		}
		if b.TxVersion == rtypes.NativeTxVersion {
			b.TxList = append(b.TxList, types.Encode(tx))
		} else {
			unsigned := types.CloneTx(tx)
			unsigned.Signature = nil
			b.TxList = append(b.TxList, types.Encode(unsigned))
			b.PubKeyList = append(b.PubKeyList, tx.Signature.Pubkey)
			b.TxAddrIDList = append(b.TxAddrIDList, byte(types.ExtractAddressID(tx.Signature.Ty)))
			sig, err := (bls.Driver{}).SignatureFromBytes(tx.Signature.Signature)
			if err != nil {
				return part, err
			}
			part.signs = append(part.signs, sig)
			b.AggregateTxSign = tx.Signature.Signature
		}
	}
	if isCrossChainTx(tx) {
		if i >= len(detail.Receipts) || detail.Receipts[i] == nil {
			return part, fmt.Errorf("rollup: missing receipt at %d:%d", header.Height, i)
		}
		if detail.Receipts[i].Ty == types.ExecOk {
			bits := new(big.Int).SetBytes(b.CrossTxResults)
			b.CrossTxResults = bits.SetBit(bits, len(part.hashes), 1).Bytes()
		}
		hash := tx.Hash()
		part.hashes = append(part.hashes, hash)
		b.CrossTxCheckHash = hash
	}
	return part, nil
}

func (p *batchPart) seal() error {
	if len(p.signs) > 0 {
		sig, err := (bls.Driver{}).Aggregate(p.signs)
		if err != nil {
			return err
		}
		p.batch.AggregateTxSign = sig.Bytes()
	}
	p.batch.CrossTxCheckHash = calcCrossTxCheckHash(p.hashes)
	return nil
}

// Return a complete prefix. Re-select the following window after a split, so
// restarting from (height, absolute index) produces exactly the same suffix.
// The caller only consumes cross indices after the whole prefix succeeds.
func (r *RollUp) buildCommitData(details []*types.BlockDetail, start int32) ([]batchPart, error) {
	version, full := r.cfg.FullDataVersion, r.cfg.FullDataCommit
	if len(details) == 0 || start < 0 || version > rtypes.NativeTxVersion || (!full && (start != 0 || version != 0)) {
		return nil, types.ErrInvalidParam
	}
	budget := newBatchBudget(r.chainCfg.GetTitle())
	var out []batchPart
	part := batchPart{startIndex: start, batch: &rtypes.BlockBatch{TxVersion: version}}
	seal := func() error {
		if err := part.seal(); err != nil {
			return err
		}
		out = append(out, part)
		part = batchPart{startIndex: part.batch.BlockFragIndex, batch: &rtypes.BlockBatch{TxVersion: version}}
		return nil
	}
	for k, detail := range details {
		block := detail.GetBlock()
		if block == nil || len(block.Txs) > math.MaxInt32 {
			return nil, types.ErrInvalidParam
		}
		header := block.GetHeader(r.chainCfg)
		header.Hash = nil
		first := 0
		if k == 0 && start != 0 {
			first = int(start)
			if first >= len(block.Txs) {
				return nil, rtypes.ErrNativeBatch
			}
		}
		if len(block.Txs) == 0 {
			first = -1
		}
		beforeBlock := part
		for i := first; i < len(block.Txs); i++ {
			if full && i >= 0 {
				tx := block.Txs[i]
				if version == 0 && types.ExtractCryptoID(tx.GetSignature().GetTy()) != bls.ID {
					return nil, fmt.Errorf("rollup: %d:%d legacy full data requires BLS; activate fullDataVersion=1 or use headers", block.Height, i)
				}
				if version == rtypes.NativeTxVersion && isCrossChainTx(tx) && string(tx.Execer) != r.chainCfg.GetTitle()+pt.ParaX {
					return nil, fmt.Errorf("rollup: cross transaction is for a different chain at %d:%d", block.Height, i)
				}
				if err := rtypes.CheckNativeTx(tx, r.chainCfg.GetChainID(), block.Height); err != nil {
					return nil, fmt.Errorf("rollup: unsupported or invalid transaction %d:%d (Ty=%d): %w", block.Height, i, tx.GetSignature().GetTy(), err)
				}
			}
			next, err := part.candidate(header, detail, i, full)
			if err != nil {
				return nil, err
			}
			// Headers-only mode may split between blocks, never inside a block.
			if !full && i+1 < len(block.Txs) {
				part = next
				continue
			}
			if budget.size(next.batch, len(next.hashes)) > types.MaxTxSize {
				if !full || i == first {
					if len(beforeBlock.batch.BlockHeaders) == 0 {
						return nil, types.ErrTxMsgSizeTooBig
					}
					part = beforeBlock
					if err := seal(); err != nil {
						return nil, err
					}
					return out, nil
				}
				if err := seal(); err != nil {
					return nil, err
				}
				next, err = part.candidate(header, detail, i, full)
				if err != nil {
					return nil, err
				}
				if budget.size(next.batch, len(next.hashes)) > types.MaxTxSize {
					return nil, types.ErrTxMsgSizeTooBig
				}
			}
			part = next
		}
		if start > 0 || len(out) > 0 {
			break
		}
	}
	if err := seal(); err != nil {
		return nil, err
	}
	return out, nil
}
