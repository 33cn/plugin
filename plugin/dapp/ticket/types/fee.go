package types

import "github.com/33cn/chain33/types"

// QuoteTicketFee quotes one unsigned transaction. Never serialize the signing
// hint or modify a group header; group fees belong to the final core signer.
func QuoteTicketFee(tx *types.Transaction, signer string, rate, maxFee int64) error {
	if tx == nil || tx.Signature != nil || tx.GroupCount != 0 || rate < 0 {
		return types.ErrInvalidParam
	}
	signID, err := TicketSignID(signer)
	if err != nil {
		return err
	}
	trial := types.CloneTx(tx)
	defer types.FreeTx(trial)
	trial.Signature = &types.Signature{Ty: signID}
	for {
		fee, err := trial.GetRealFee(rate)
		if err != nil {
			return err
		}
		if fee < 0 || (maxFee > 0 && fee > maxFee) {
			return types.ErrTxFeeTooHigh
		}
		if fee <= trial.Fee {
			break
		}
		trial.Fee = fee
	}
	if maxFee > 0 && trial.Fee > maxFee {
		return types.ErrTxFeeTooHigh
	}
	tx.Fee = trial.Fee
	return nil
}
