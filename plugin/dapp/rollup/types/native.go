package types

import (
	"bytes"
	"errors"
	"math"
	"math/big"
	"strings"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/system/crypto/secp256k1"
	ct "github.com/33cn/chain33/types"
	"github.com/33cn/plugin/plugin/crypto/bls"
	pt "github.com/33cn/plugin/plugin/dapp/paracross/types"
)

var (
	// ErrBatchVersion also covers switching formats inside a fragmented block.
	ErrBatchVersion = errors.New("rollup: unsupported or inactive batch version")
	// ErrNativeBatch means the native transaction list or fragment is inconsistent.
	ErrNativeBatch = errors.New("rollup: inconsistent native batch")
)

// CheckNativeTx verifies an actual block member, not a group's transport wrapper.
// Do not use tx.Check: its fee/expiry context is not the source chain's context.
func CheckNativeTx(tx *ct.Transaction, chainID int32, height int64) error {
	if tx == nil || tx.Signature == nil || len(tx.Execer) == 0 || tx.ChainID != chainID {
		return ErrNativeBatch
	}
	sig := tx.Signature
	if len(tx.ProtoReflect().GetUnknown()) != 0 || len(sig.ProtoReflect().GetUnknown()) != 0 {
		return ErrNativeBatch
	}
	id := ct.ExtractCryptoID(sig.Ty)
	if ct.EncodeSignID(id, ct.ExtractAddressID(sig.Ty)) != sig.Ty ||
		ct.GetSignName(string(tx.Execer), int(sig.Ty)) != ct.GetSignName("", int(sig.Ty)) {
		return ct.ErrSign
	}
	switch id {
	case ct.PQCryptoID:
		if sig.Ty != ct.EncodeSignID(ct.PQCryptoID, ct.PQAddressID) {
			return ct.ErrSign
		}
	case bls.ID:
		if len(sig.Pubkey) != bls.BLSPublicKeyLength || len(sig.Signature) != bls.BLSSignatureLength {
			return ct.ErrSign
		}
	case secp256k1.ID:
	default:
		return ct.ErrNotSupport
	}
	if err := tx.CheckVersion(height); err != nil {
		return err
	}
	if err := ct.CheckSignAddressAtHeight(sig, height); err != nil {
		return err
	}
	if !tx.CheckSign(height) {
		return ct.ErrSign
	}
	return nil
}

// IsCrossChainTx follows the original committer's cross-asset filter.
func IsCrossChainTx(tx *ct.Transaction) bool {
	exec := string(tx.GetExecer())
	var action pt.ParacrossAction
	return ct.IsParaExecName(exec) && strings.HasSuffix(exec, pt.ParaX) &&
		ct.Decode(tx.Payload, &action) == nil && action.Ty == pt.ParacrossActionCrossAssetTransfer
}

// CheckNativeBatch enforces absolute, exclusive offsets. A zero end closes the
// last block. Only an actually empty block may contribute zero transactions.
func CheckNativeBatch(b *BlockBatch, start int32, title string, chainID int32, height int64) error {
	if b.GetTxVersion() != NativeTxVersion || len(b.BlockHeaders) == 0 || start < 0 || b.BlockFragIndex < 0 ||
		len(b.PubKeyList) != 0 || len(b.AggregateTxSign) != 0 || len(b.TxAddrIDList) != 0 {
		return ErrNativeBatch
	}
	remaining := int64(len(b.TxList))
	for i, h := range b.BlockHeaders {
		if h == nil || h.TxCount < 0 || h.TxCount > math.MaxInt32 {
			return ErrNativeBatch
		}
		from, end := int64(0), h.TxCount
		if i == 0 && start > 0 {
			from = int64(start)
		}
		if i == len(b.BlockHeaders)-1 && b.BlockFragIndex > 0 {
			end = int64(b.BlockFragIndex)
			if end >= h.TxCount {
				return ErrNativeBatch
			}
		}
		if end < from || (end == from && h.TxCount != 0) || end-from > remaining {
			return ErrNativeBatch
		}
		remaining -= end - from
	}
	if remaining != 0 {
		return ErrNativeBatch
	}
	var hashes [][]byte
	for _, raw := range b.TxList {
		var tx ct.Transaction
		if ct.Decode(raw, &tx) != nil || !bytes.Equal(ct.Encode(&tx), raw) {
			return ErrNativeBatch
		}
		if err := CheckNativeTx(&tx, chainID, height); err != nil {
			return err
		}
		if IsCrossChainTx(&tx) {
			if string(tx.Execer) != title+pt.ParaX {
				return ErrNativeBatch
			}
			hashes = append(hashes, tx.Hash())
		}
	}
	// Same commitment as paracross.CalcTxHashsHash; its executor imports rollup.
	var digest []byte
	if len(hashes) > 0 {
		digest = common.Sha256(ct.Encode(&ct.ReqHashes{Hashes: hashes}))
	}
	if !bytes.Equal(b.CrossTxCheckHash, digest) || new(big.Int).SetBytes(b.CrossTxResults).BitLen() > len(hashes) ||
		(len(b.CrossTxResults) > 0 && b.CrossTxResults[0] == 0) {
		return ErrNativeBatch
	}
	return nil
}
