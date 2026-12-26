package types

import "errors"

// ErrDuplicateDepositProof is returned by the rgbx executor when a BTC payment txid was
// already consumed by an earlier mint (E1 dedup key). The bridge treats it as an idempotent
// "already minted" outcome.
var ErrDuplicateDepositProof = errors.New("duplicate deposit proof")

// ErrWaitingForMainChainForkActivation is returned by bridge-side submission paths when the
// main-chain rgbx/lightclient executor fork is not active at the current main-chain height.
// Callers must treat it as a retryable wait (never as a permanent failure) and leave all
// reservations and local state untouched.
var ErrWaitingForMainChainForkActivation = errors.New("waiting for main-chain fork activation")
