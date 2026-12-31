package executor

import (
	"fmt"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/system/dapp"
	"github.com/33cn/chain33/types"
	tokenty "github.com/33cn/plugin/plugin/dapp/token/types"
)

func batchOutputKey(hash []byte, index uint32) []byte {
	return []byte(fmt.Sprintf("LODB-token-batch:%x:%03d", hash, index))
}

// ExecLocal_BatchTransfer keeps one record per output, but only one transaction
// per address in GetTxByToken so existing (height,index) cursors still work.
func (t *token) ExecLocal_BatchTransfer(b *tokenty.TokenBatchTransfer, tx *types.Transaction, receipt *types.ReceiptData, index int) (*types.LocalDBSet, error) {
	if receipt.GetTy() != types.ExecOk {
		return &types.LocalDBSet{}, nil
	}
	var kvs []*types.KeyValue
	var info []byte
	height, pos := t.GetHeight(), int64(index)
	if subCfg.SaveTokenTxList {
		info = makeReplyTxInfo(tx, height, pos, b.Symbol)
		for _, key := range tokenTxkeys(b.Symbol, tx.From(), "", height, pos) {
			kvs = append(kvs, &types.KeyValue{Key: key, Value: info})
		}
	}
	// Read the individual output logs, not the account debit/credit pairs.
	// Accumulate repeated recipients before generating any local writes.
	amounts := make(map[string]int64)
	var recipients []string
	for _, log := range receipt.Logs {
		if log.Ty != tokenty.TyLogTokenBatchOutput {
			continue
		}
		var output tokenty.ReceiptTokenBatchOutput
		if err := types.Decode(log.Log, &output); err != nil {
			return nil, err
		}
		kvs = append(kvs, &types.KeyValue{Key: batchOutputKey(output.TxHash, output.Index), Value: log.Log})
		to := string(address.FormatAddrKey(output.To))
		if _, seen := amounts[to]; !seen {
			recipients = append(recipients, to)
		}
		amounts[to] += output.Amount
	}
	for _, to := range recipients {
		prev, err := getAddrReciver(t.GetLocalDB(), b.Symbol, to)
		if err != nil {
			return nil, err
		}
		kvs = append(kvs, getAddrReciverKV(b.Symbol, to, prev+amounts[to]))
		assets, err := tokenAssetKVs(to, t.GetLocalDB(), b.Symbol)
		if err != nil {
			return nil, err
		}
		kvs = append(kvs, assets...)
		if subCfg.SaveTokenTxList {
			kvs = append(kvs, &types.KeyValue{Key: calcTokenAddrTxKey(b.Symbol, to, height, pos), Value: info},
				&types.KeyValue{Key: calcTokenAddrTxDirKey(b.Symbol, to, dapp.TxIndexTo, height, pos), Value: info})
		}
	}
	return &types.LocalDBSet{KV: t.AddRollbackKV(tx, tx.Execer, kvs)}, nil
}

// ExecDelLocal_BatchTransfer restores even previously absent asset and amount keys.
func (t *token) ExecDelLocal_BatchTransfer(_ *tokenty.TokenBatchTransfer, tx *types.Transaction, receipt *types.ReceiptData, index int) (*types.LocalDBSet, error) {
	if receipt.GetTy() != types.ExecOk {
		return &types.LocalDBSet{}, nil
	}
	kvs, err := t.DelRollbackKV(tx, tx.Execer)
	return &types.LocalDBSet{KV: kvs}, err
}

// Query_GetBatchOutput looks up a zero-based output even when SaveTokenTxList is off.
func (t *token) Query_GetBatchOutput(req *tokenty.ReqTokenBatchOutput) (types.Message, error) {
	if len(req.GetTxHash()) != common.Sha256Len || req.Index >= tokenty.MaxBatchOutputs {
		return nil, types.ErrInvalidParam
	}
	data, err := t.GetLocalDB().Get(batchOutputKey(req.TxHash, req.Index))
	if err != nil {
		return nil, err
	}
	var out tokenty.ReceiptTokenBatchOutput
	if err := types.Decode(data, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
