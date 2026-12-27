package executor

import (
	"testing"

	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/stretchr/testify/require"
)

// Header context validation must depend only on consensus state + the candidate batch.
// Mutating or truncating the node-private LocalDB must not change any verdict.
func TestBtcHeaderValidationIndependentOfLocalDB(t *testing.T) {
	e := newBtcReorgTester(t)

	chain := e.mineBootstrapChain(1, 5)
	_, _, err := e.submit(chain)
	require.NoError(t, err)

	// Replace LocalDB with a divergent attacker hash -> height index at every height (LocalDB
	// no longer stores per-height headers; only StateDB does).
	for height := uint64(1); height <= 5; height++ {
		fake := mineBtcHeaderFrom(t, "0000000000000000000000000000000000000000000000000000000000000001",
			height, btcTestBits, e.nextTimestamp())
		require.NoError(t, e.localDB.Set(btcHeaderHashHeightKey(fake.GetHash()),
			types.Encode(&types.Int64{Data: int64(height)})))
	}
	// Pollute LocalDB as well: a node with a stale/partial index must not validate differently.
	require.NoError(t, e.localDB.Set(btcHeaderHashHeightKey("stale-branch-hash"),
		types.Encode(&types.Int64{Data: 1})))

	// Next batch spans heights 6..15: median-time-past for its first header needs the full
	// ancestor chain from consensus state, never the (now corrupted) LocalDB.
	next := e.mineChain(chain[len(chain)-1], 6, 15)
	_, _, err = e.submit(next)
	require.NoError(t, err, "a divergent/truncated LocalDB must not reject a valid batch")
	require.EqualValues(t, 15, e.tip().GetHeight())

	// Same batch shape with a gap in the consensus state header table: fail closed.
	e2 := newBtcReorgTester(t)
	chain2 := e2.mineBootstrapChain(1, 5)
	_, _, err = e2.submit(chain2)
	require.NoError(t, err)
	next2 := e2.mineChain(chain2[len(chain2)-1], 6, 15)
	_, _, err = e2.submit(next2)
	require.NoError(t, err)

	// Remove height 10 from consensus state; the next header's MTP window (5..15) is incomplete.
	require.NoError(t, e2.stateDB.Delete(btcHeaderStateKey(10)))
	followUp := mineBtcHeader(t, next2[len(next2)-1], 16, btcTestBits, e2.nextTimestamp())
	_, _, err = e2.submit([]*ltypes.BtcHeader{followUp})
	require.ErrorIs(t, err, ErrBtcHeaderContextMissing,
		"missing consensus-state ancestor must fail closed instead of using fewer MTP samples")
}

// A LocalDB that contains a chain back to genesis must not be accepted as bootstrap anchor.
func TestBtcBootstrapRequiresConsensusAnchor(t *testing.T) {
	e := newBtcReorgTester(t)
	// Seed LocalDB with a real-looking hash -> height index but leave consensus state empty.
	chain := e.mineBootstrapChain(1, 3)
	for _, h := range chain {
		require.NoError(t, e.localDB.Set(btcHeaderHashHeightKey(h.GetHash()),
			types.Encode(&types.Int64{Data: int64(h.GetHeight())})))
	}
	next := mineBtcHeader(t, chain[len(chain)-1], 4, btcTestBits, e.nextTimestamp())
	_, _, err := e.submit([]*ltypes.BtcHeader{next})
	require.ErrorIs(t, err, ErrBtcHeaderNoAnchor)
}
