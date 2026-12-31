package types

import (
	"errors"

	"github.com/33cn/chain33/types"
)

// ErrUnsupportedPQCaller is distinct from a malformed address. A pq-v2 account
// has no EVM identity, even when the chain has enabled contract PQVERIFY.
var ErrUnsupportedPQCaller = errors.New("evm: native pq-v2 caller is not supported")

// CheckCallerSignID also rejects inconsistent address/crypto pairs. Check before
// deriving From or accepting an explicit estimation override.
func CheckCallerSignID(signID int32) error {
	if types.ExtractAddressID(signID) == types.PQAddressID || types.ExtractCryptoID(signID) == types.PQCryptoID {
		return ErrUnsupportedPQCaller
	}
	return nil
}
