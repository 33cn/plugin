package types

import (
	"math"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/types"
)

// SetUnsignedFee prices one EVM transaction, after nonce and chain ID are set.
// Zero signID means quote only: the wallet must reprice with the actual signer.
// Signed transactions and group members must never be rewritten by a builder.
func SetUnsignedFee(tx *types.Transaction, signID int32, rate, maxFee, gasBudget int64) error {
	if tx == nil || tx.Signature != nil || tx.GroupCount != 0 || len(tx.Header) != 0 || len(tx.Next) != 0 || rate < 0 || gasBudget < 0 {
		return types.ErrInvalidParam
	}
	if err := CheckCallerSignID(signID); err != nil {
		return err
	}
	if signID != 0 {
		if signID < 0 || !address.CanPubKeyToAddr(types.ExtractAddressID(signID)) {
			return types.ErrSign
		}
		if _, err := crypto.Load(types.GetSignName(string(tx.Execer), int(signID)), -1); err != nil {
			return err
		}
	}
	fee, err := unsignedFee(tx, signID, rate, gasBudget)
	if err != nil {
		return err
	}
	if maxFee > 0 && fee > maxFee {
		return types.ErrTxFeeTooHigh
	}
	tx.Fee = fee
	return nil
}

// NetworkFee uses the core's size rules for both estimates and signed bytes.
// GetRealFee multiplies without checking overflow, so obtain the segment count
// at unit rate before applying the chain's rate.
func NetworkFee(tx *types.Transaction, rate int64) (int64, error) {
	if tx == nil || rate < 0 {
		return 0, types.ErrInvalidParam
	}
	units, err := tx.GetRealFee(1)
	if err != nil {
		return 0, err
	}
	if rate != 0 && units > math.MaxInt64/rate {
		return 0, types.ErrTxFeeTooHigh
	}
	return units * rate, nil
}

// Keep the signature hint off the wire. GetRealFee selects the driver's size
// reporter (or its default allowance); it also counts the encoded Fee itself.
func unsignedFee(tx *types.Transaction, signID int32, rate, gasBudget int64) (int64, error) {
	trial := types.CloneTx(tx)
	defer types.FreeTx(trial)
	if signID != 0 {
		trial.Signature = &types.Signature{Ty: signID}
	}
	trial.Fee = 0
	// Preserve the existing create/call convention: a budget above the
	// network minimum is added once, not again on every size adjustment.
	var extra int64
	for {
		minimum, err := NetworkFee(trial, rate)
		if err != nil {
			return 0, err
		}
		if trial.Fee == 0 && gasBudget > minimum {
			extra = gasBudget
		}
		if extra > math.MaxInt64-minimum {
			return 0, types.ErrTxFeeTooHigh
		}
		if minimum+extra <= trial.Fee {
			return trial.Fee, nil
		}
		trial.Fee = minimum + extra
	}
}
