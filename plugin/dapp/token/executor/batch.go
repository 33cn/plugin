package executor

import (
	"bytes"

	"github.com/33cn/chain33/account"
	"github.com/33cn/chain33/common/address"
	dbm "github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/system/dapp"
	"github.com/33cn/chain33/types"
	tokenty "github.com/33cn/plugin/plugin/dapp/token/types"
)

func (t *token) checkBatch(b *tokenty.TokenBatchTransfer, tx *types.Transaction) error {
	cfg, height := t.GetAPI().GetConfig(), t.GetHeight()
	if height < 0 || !cfg.IsDappFork(height, tokenty.TokenX, tokenty.ForkTokenBatchTransfer) {
		return types.ErrActionNotSupport
	}
	if len(tx.Payload) > tokenty.MaxBatchPayloadSize {
		return types.ErrTxMsgSizeTooBig
	}
	if tx.To != address.ExecAddress(string(tx.Execer)) {
		return types.ErrToAddrNotSameToExecAddr
	}
	if err := b.Validate(cfg, height); err != nil {
		return err
	}
	if tx.Signature == nil {
		return types.ErrSign
	}
	from := address.FormatAddrKey(tx.From())
	for _, out := range b.Outputs {
		if bytes.Equal(from, address.FormatAddrKey(out.To)) {
			return types.ErrSendSameToRecv
		}
		// A batch pays ordinary accounts only. Contract deposits require TransferToExec.
		if dapp.IsDriverAddress(out.To, height) || out.To == tx.To {
			return types.ErrToAddrNotSameToExecAddr
		}
	}
	return nil
}

// batchState stages account.DB writes. A later failure (including a recipient
// overflow) must not expose earlier credits even to callers without a DB transaction.
// Keep first-touch order, not Go map iteration order, for deterministic receipt KVs.
type batchState struct {
	dbm.KV
	writes  map[string]*types.KeyValue
	ordered []*types.KeyValue
	readErr error
}

func (s *batchState) Get(key []byte) ([]byte, error) {
	if kv := s.writes[string(key)]; kv != nil {
		return kv.Value, nil
	}
	value, err := s.KV.Get(key)
	// LoadAccount treats every read error as an empty account. Only a missing
	// recipient may legitimately be empty.
	if err != nil && err != types.ErrNotFound {
		s.readErr = err
	}
	return value, err
}

func (s *batchState) Set(key, value []byte) error {
	kv := s.writes[string(key)]
	if kv == nil {
		kv = &types.KeyValue{Key: key}
		s.writes[string(key)] = kv
		s.ordered = append(s.ordered, kv)
	}
	kv.Value = value
	return nil
}

// Exec_BatchTransfer applies one signed, single-symbol batch in payload order.
func (t *token) Exec_BatchTransfer(b *tokenty.TokenBatchTransfer, tx *types.Transaction, index int) (*types.Receipt, error) {
	if err := t.checkBatch(b, tx); err != nil {
		return nil, err
	}
	state := &batchState{KV: t.GetStateDB(), writes: make(map[string]*types.KeyValue)}
	accounts, err := account.NewAccountDB(t.GetAPI().GetConfig(), t.GetName(), b.Symbol, state)
	if err != nil {
		return nil, err
	}
	from, hash := tx.From(), tx.Hash()
	err = accounts.CheckTransfer(from, "", b.GetAmount())
	if state.readErr != nil {
		return nil, state.readErr
	}
	if err != nil {
		return nil, err
	}
	receipt := &types.Receipt{Ty: types.ExecOk}
	for i, out := range b.Outputs {
		part, err := accounts.Transfer(from, out.To, out.Amount)
		if state.readErr != nil {
			return nil, state.readErr
		}
		if err != nil {
			return nil, err
		}
		log := &tokenty.ReceiptTokenBatchOutput{TxHash: hash, Index: uint32(i), Symbol: b.Symbol, From: from, To: out.To, Amount: out.Amount}
		receipt.Logs = append(receipt.Logs, part.Logs...)
		receipt.Logs = append(receipt.Logs, &types.ReceiptLog{Ty: tokenty.TyLogTokenBatchOutput, Log: types.Encode(log)})
	}
	receipt.KV = state.ordered
	accounts.SetDB(t.GetStateDB()).SaveKVSet(receipt.KV)
	return receipt, nil
}
