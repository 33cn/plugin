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

// ErrDkgAnchorKeyMismatch is returned when a new non-BTC symbol's initial CommitDKG key
// material does not equal BTC's highest active generation record.
var ErrDkgAnchorKeyMismatch = errors.New("dkg key material does not match btc anchor generation")

// ErrDkgGenerationMismatch is returned when the anchor generation changes between the first
// CommitDKG snapshot and a later guardian commit.
var ErrDkgGenerationMismatch = errors.New("dkg commit generation mismatch")

// ErrDkgAnchorUnavailable is returned when BTC has a CrossChainInfo record but no active
// generation at the current height, so a new non-BTC symbol cannot be anchored.
var ErrDkgAnchorUnavailable = errors.New("no active btc generation to anchor new symbol")
