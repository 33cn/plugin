package ethereum

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	c33 "github.com/33cn/chain33/common"
	dbm "github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/rpc/jsonclient"
	rpctypes "github.com/33cn/chain33/rpc/types"
	ct "github.com/33cn/chain33/types"
	"github.com/33cn/plugin/plugin/dapp/relay/chain33tx"
	"github.com/33cn/plugin/plugin/dapp/x2ethereum/ebrelayer/ethtxs"
	"github.com/33cn/plugin/plugin/dapp/x2ethereum/ebrelayer/events"
	ebTypes "github.com/33cn/plugin/plugin/dapp/x2ethereum/ebrelayer/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// The event loop processes one event at a time. A single durable slot prevents
// moving on to another event (including a replacement after a reorg) on restart.
var pendingKey = []byte("x2ethereum:pendingChain33:v1")

type pendingClaim struct {
	Chain         string
	Bank          common.Address
	Block, Source common.Hash
	Index         uint
	Signed        []byte
}

func (r *Relayer4Ethereum) procBridgeBankLogs(l types.Log) error {
	marker, err := r.db.Get(l.TxHash.Bytes())
	if err == nil {
		if string(marker) != "1" {
			return fmt.Errorf("invalid processed marker")
		}
		return nil // keep legacy markers; reconcile legacy submissions separately
	}
	if !errors.Is(err, dbm.ErrNotFoundInDb) {
		return err
	}
	if l.Removed || l.Address != r.bridgeBankAddr || len(l.Topics) == 0 {
		return fmt.Errorf("unexpected or removed BridgeBank log")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	receipt, err := r.clientSpec.TransactionReceipt(ctx, l.TxHash)
	if err != nil {
		return err
	}
	if receipt == nil || receipt.Status != types.ReceiptStatusSuccessful || receipt.TxHash != l.TxHash || receipt.BlockHash != l.BlockHash || receipt.BlockNumber == nil || receipt.BlockNumber.Uint64() != l.BlockNumber || receipt.TransactionIndex != l.TxIndex {
		return fmt.Errorf("source receipt missing, failed or reorged; reconcile")
	}
	// The legacy queue and processed marker are per transaction, not per log.
	// Never settle only the last log of a multi-event source transaction.
	var found *types.Log
	for _, v := range receipt.Logs {
		if v == nil || v.Address != r.bridgeBankAddr || len(v.Topics) == 0 {
			continue
		}
		sig := v.Topics[0].Hex()
		if sig != r.bridgeBankEventLockSig && sig != r.bridgeBankEventBurnSig {
			continue
		}
		if found != nil {
			return fmt.Errorf("multiple BridgeBank events for one tx; reconcile by log index")
		}
		found = v
	}
	if found == nil || found.Removed || found.Index != l.Index || !slices.Equal(found.Topics, l.Topics) || !bytes.Equal(found.Data, l.Data) {
		return fmt.Errorf("BridgeBank log not in source receipt")
	}
	data, err := r.db.Get(pendingKey)
	if err == nil {
		return r.resumeClaim(l, data)
	}
	if !errors.Is(err, dbm.ErrNotFoundInDb) {
		return err
	}
	if l.Topics[0].Hex() == r.bridgeBankEventLockSig {
		return r.handleLogLockEvent(r.clientChainID, r.bridgeBankAbi, events.LogLock.String(), l)
	}
	return r.handleLogBurnEvent(r.clientChainID, r.bridgeBankAbi, events.LogChain33TokenBurn.String(), l)
}

func (r *Relayer4Ethereum) relayClaim(l types.Log, claim *ebTypes.EthBridgeClaim, action string) error {
	r.rwLock.RLock()
	key := r.privateKey4Chain33
	r.rwLock.RUnlock()
	tx, err := ethtxs.SignBridgeClaim(r.signer, key, claim, r.rpcURL2Chain33, action)
	if err != nil {
		return err
	}
	data, err := json.Marshal(pendingClaim{Chain: r.clientChainID.String(), Bank: l.Address, Block: l.BlockHash, Source: l.TxHash, Index: l.Index, Signed: ct.Encode(tx)})
	if err != nil {
		return err
	}
	if err = r.db.SetSync(pendingKey, data); err != nil {
		return err
	}
	return r.broadcastClaim(tx)
}

func (r *Relayer4Ethereum) broadcastClaim(tx *ct.Transaction) error {
	hash, err := ethtxs.SendBridgeClaim(r.rpcURL2Chain33, tx)
	if err != nil {
		return fmt.Errorf("pending %s: %w", c33.ToHex(tx.Hash()), err)
	}
	return fmt.Errorf("awaiting Chain33 execution of %s", hash)
}

func (r *Relayer4Ethereum) resumeClaim(l types.Log, data []byte) error {
	var p pendingClaim
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	if p.Chain != r.clientChainID.String() || p.Bank != l.Address || p.Block != l.BlockHash || p.Source != l.TxHash || p.Index != l.Index {
		return fmt.Errorf("pending claim belongs to another event; reconcile before resuming")
	}
	var tx ct.Transaction
	if err := ct.Decode(p.Signed, &tx); err != nil {
		return err
	}
	if string(tx.Execer) != ethtxs.X2Eth || !tx.CheckSign(-1) || !bytes.Equal(p.Signed, ct.Encode(&tx)) {
		return ct.ErrSign
	}
	hash := c33.ToHex(tx.Hash())
	c, err := jsonclient.New("Chain33", r.rpcURL2Chain33, true)
	if err != nil {
		return err
	}
	var detail rpctypes.TransactionDetail
	err = c.Call("Chain33.QueryTransaction", rpctypes.QueryParm{Hash: hash}, &detail)
	if err != nil {
		// An ambiguous read must not generate a new nonce or a new signature.
		if err.Error() != ct.ErrNotFound.Error() {
			return err
		}
		fees, err := chain33tx.JSONFees(r.rpcURL2Chain33)
		if err != nil {
			return err
		}
		if err = fees.Verify(&tx, r.signer); err != nil {
			return fmt.Errorf("pending %s requires reconciliation: %w", hash, err)
		}
		r.rwLock.RLock()
		key := r.privateKey4Chain33
		r.rwLock.RUnlock()
		if key == nil || !bytes.Equal(key.PubKey().Bytes(), tx.Signature.Pubkey) {
			return fmt.Errorf("pending signer changed; reconcile %s", hash)
		}
		return r.broadcastClaim(&tx)
	}
	if detail.Tx == nil || !strings.EqualFold(detail.Tx.Hash, hash) || detail.Tx.From != tx.From() || (detail.FullHash != "" && !strings.EqualFold(detail.FullHash, c33.ToHex(tx.FullHash()))) || detail.Receipt == nil || detail.Receipt.Ty != ct.ExecOk {
		return fmt.Errorf("missing, failed or mismatched Chain33 execution for %s; reconcile", hash)
	}
	var count ct.Int64
	raw, err := r.db.Get(eth2chain33TxTotalAmount)
	if err == nil {
		if err = ct.Decode(raw, &count); err != nil {
			return err
		}
	} else if !errors.Is(err, dbm.ErrNotFoundInDb) {
		return err
	}
	count.Data++
	batch := r.db.NewBatch(true)
	batch.Set(eth2chain33TxTotalAmount, ct.Encode(&count))
	batch.Set(calcRelay2Chain33Txhash(count.Data), []byte(hash))
	batch.Set(l.TxHash.Bytes(), []byte("1"))
	batch.Delete(pendingKey)
	return batch.Write()
}
