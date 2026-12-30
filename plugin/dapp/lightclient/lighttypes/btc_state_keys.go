package lighttypes

import "fmt"

// Consensus-state keys owned by the lightclient executor. They are exported so that other
// executors (rgbx) can read the canonical BTC header chain directly from their own executing
// statedb instead of going through a tip-state query, which is not replay-stable.
const (
	// BtcStateKeyPrefix is the prefix every lightclient statedb key must start with.
	BtcStateKeyPrefix = "mavl-lightclient-"
)

// BtcLastHeaderStateKey is the canonical BTC tip header (state).
func BtcLastHeaderStateKey() []byte {
	return []byte(BtcStateKeyPrefix + "btc-lastheader")
}

// BtcHeaderStateKey is the canonical BTC header stored at a height (state).
//
// The value is the compact encoding written by the lightclient executor (rawHeader +
// height only); readers MUST decode it through DecodeBtcHeaderState, never by reading the
// protobuf fields directly.
func BtcHeaderStateKey(height uint64) []byte {
	return []byte(BtcStateKeyPrefix + fmt.Sprintf("btc-header-%010d", height))
}

// BtcChainStateStateKey is the canonical work-selection window (state).
func BtcChainStateStateKey() []byte {
	return []byte(BtcStateKeyPrefix + "btc-chainstate")
}

// BtcContextAnchorStateKey records the height of the trusted anchor the chain was bootstrapped
// from (0 = genesis, >0 = checkpoint), i.e. the height below which header context is not part
// of consensus state.
func BtcContextAnchorStateKey() []byte {
	return []byte(BtcStateKeyPrefix + "btc-context-anchor")
}
