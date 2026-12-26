package types

import "errors"

// ErrDuplicateDepositProof is returned by the rgbx executor when a BTC payment txid was
// already consumed by an earlier mint (E1 dedup key). The bridge treats it as an idempotent
// "already minted" outcome.
var ErrDuplicateDepositProof = errors.New("duplicate deposit proof")
