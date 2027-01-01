package types

import (
	"math"

	"github.com/33cn/chain33/types"
)

// QuoteTicketFee quotes one unsigned transaction. Never serialize the signing
// hint or modify a group header; group fees belong to the final core signer.
func QuoteTicketFee(tx *types.Transaction, signer string, rate, maxFee int64) error {
	if tx == nil || tx.Signature != nil || tx.GroupCount != 0 || len(tx.Header) != 0 || len(tx.Next) != 0 || rate < 0 {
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
		units, err := trial.GetRealFee(1)
		if err != nil {
			return err
		}
		if rate != 0 && units > math.MaxInt64/rate {
			return types.ErrTxFeeTooHigh
		}
		fee := units * rate
		if maxFee > 0 && fee > maxFee {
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
