package types

import (
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/types"
)

// Validate checks the parts shared by raw transaction creation and execution.
// A negative height is only for offline construction, never for execution.
func (b *TokenBatchTransfer) Validate(cfg *types.Chain33Config, height int64) error {
	if b.GetSymbol() == "" || len(b.Symbol) > TokenSymbolLenLimit || len(b.Outputs) == 0 || len(b.Outputs) > MaxBatchOutputs {
		return types.ErrInvalidParam
	}
	for _, c := range b.Symbol {
		if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return ErrTokenSymbolUpper
		}
	}
	// account.DB.CheckAmount uses the chain's coin precision even for token accounts.
	// Amounts on the wire are already in token base units, never rescale them here.
	if !types.CheckAmount(b.GetAmount(), cfg.GetCoinPrecision()) {
		return types.ErrAmount
	}
	for _, output := range b.Outputs {
		if err := address.CheckAddress(output.To, height); err != nil {
			return err
		}
		if height >= 0 && cfg.IsBlockedAccount(output.To, height) {
			return types.ErrBlockedAccount
		}
	}
	return nil
}

// GetAmount implements types.Amounter. Invalid amounts must never wrap in a
// transaction summary, including when inspecting an untrusted raw transaction.
func (b *TokenBatchTransfer) GetAmount() int64 {
	var sum int64
	for _, output := range b.GetOutputs() {
		if output.GetAmount() <= 0 || output.Amount > types.MaxTokenBalance-sum {
			return 0
		}
		sum += output.Amount
	}
	return sum
}

// GetAssets includes the batch total without changing existing asset actions.
func (t *TokenType) GetAssets(tx *types.Transaction) ([]*types.Asset, error) {
	name, value, err := t.DecodePayloadValue(tx)
	if err != nil {
		return nil, err
	}
	if name != "BatchTransfer" {
		return t.ExecTypeBase.GetAssets(tx)
	}
	b := value.Interface().(*TokenBatchTransfer)
	return []*types.Asset{{Exec: string(tx.Execer), Symbol: b.Symbol, Amount: b.GetAmount()}}, nil
}
