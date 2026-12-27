package executor

import (
	"testing"
	"time"

	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

/*
 * Header context must come from the candidate batch + consensus state (statedb header table),
 * never from node-private LocalDB. Missing ancestors are nil (no truncated-parent synthesis).
 */

// storeStateHeaders mines [1,n] and writes them into the consensus-state header table.
func storeStateHeaders(t *testing.T, e *btcReorgTester, n uint64) []*ltypes.BtcHeader {
	t.Helper()
	headers := make([]*ltypes.BtcHeader, 0, n)
	var prev *ltypes.BtcHeader
	ts := time.Unix(1700000000, 0)
	for h := uint64(1); h <= n; h++ {
		ts = ts.Add(time.Minute)
		if prev == nil {
			prev = mineBtcHeaderFrom(t, chaincfg.RegressionNetParams.GenesisHash.String(), h, btcTestBits, ts)
		} else {
			prev = mineBtcHeader(t, prev, h, btcTestBits, ts)
		}
		setBtcStateHeader(t, e.stateDB, prev)
		headers = append(headers, prev)
	}
	require.NoError(t, e.stateDB.Set(btcLastHeaderKey(), types.Encode(prev)))
	return headers
}

func TestBtcHeaderContextParentFromState(t *testing.T) {
	e := newBtcReorgTester(t)
	headers := storeStateHeaders(t, e, 11)

	attach := newBtcHeaderContext(headers[10], nil, e.stateDB, &chaincfg.RegressionNetParams)
	parent := attach.Parent()
	require.NotNil(t, parent)
	require.Equal(t, int32(10), parent.Height())
	require.Equal(t, headers[9].GetTime(), parent.Timestamp())

	// Full 11 samples: heights 11..1 in state (height 0 genesis synthetic).
	var samples []int64
	for ctx := blockchain.HeaderCtx(attach); ctx != nil; ctx = ctx.Parent() {
		samples = append(samples, ctx.Timestamp())
	}
	require.Len(t, samples, 12)
	require.NotNil(t, attach.RelativeAncestorCtx(10))

	// A timestamp below the parent but above the 11-block median is legal.
	median := blockchain.CalcPastMedianTime(attach)
	lowButLegal := headers[9].GetTime() - 30
	require.Less(t, median.Unix(), lowButLegal)
	require.Less(t, lowButLegal, headers[10].GetTime())
}

func TestBtcHeaderContextParentRejectsBranchMismatch(t *testing.T) {
	e := newBtcReorgTester(t)
	headers := storeStateHeaders(t, e, 10)

	// Height 9 in state holds a different branch: Parent() must not accept it.
	other := mineBtcHeaderFrom(t, "0000000000000000000000000000000000000000000000000000000000000001", 9, btcTestBits, time.Unix(1600000000, 0))
	setBtcStateHeader(t, e.stateDB, other)

	attach := newBtcHeaderContext(headers[9], nil, e.stateDB, &chaincfg.RegressionNetParams)
	require.Nil(t, attach.Parent())
}

func TestBtcHeaderContextIgnoresLocalDB(t *testing.T) {
	e := newBtcReorgTester(t)
	headers := storeStateHeaders(t, e, 11)

	// LocalDB holds a completely different (attacker-built) hash -> height query index;
	// consensus reads must never consult it (only StateDB holds per-height headers).
	for height := uint64(1); height <= 11; height++ {
		fake := mineBtcHeaderFrom(t, "0000000000000000000000000000000000000000000000000000000000000001",
			height, btcTestBits, time.Unix(1600000000, 0))
		require.NoError(t, e.localDB.Set(btcHeaderHashHeightKey(fake.GetHash()),
			types.Encode(&types.Int64{Data: int64(height)})))
	}

	attach := newBtcHeaderContext(headers[10], nil, e.stateDB, &chaincfg.RegressionNetParams)
	require.NotNil(t, attach.Parent())
	require.Equal(t, headers[9].GetHash(), attach.Parent().(*btcHeaderContext).header.GetHash())
	require.Equal(t, headers[5].GetTime(), attach.RelativeAncestorCtx(5).Timestamp())
}

func TestBtcHeaderContextMissingStateAncestor(t *testing.T) {
	e := newBtcReorgTester(t)
	headers := storeStateHeaders(t, e, 11)
	// Remove height 5 from consensus state; there must be no localdb fallback.
	require.NoError(t, e.stateDB.Delete(btcHeaderStateKey(5)))

	attach := newBtcHeaderContext(headers[10], nil, e.stateDB, &chaincfg.RegressionNetParams)
	require.Nil(t, attach.RelativeAncestorCtx(10))
}
