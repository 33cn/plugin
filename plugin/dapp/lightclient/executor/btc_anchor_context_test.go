package executor

import (
	"strings"
	"testing"
	"time"

	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

// TestBtcBootstrapOnlyHighestAnchorChild pins B1 with a mainnet-like checkpoint table:
// once anchors exist, genesis and old-checkpoint children are rejected; only the child of the
// highest anchor is accepted.
func TestBtcBootstrapOnlyHighestAnchorChild(t *testing.T) {
	mainnet := &chaincfg.MainNetParams
	ts := types.Now().Add(-time.Hour)

	cp810432 := makeCheckpointHeader(t, 1, 810432, mainnet.PowLimitBits, ts)
	cp812448 := makeCheckpointHeader(t, 2, 812448, mainnet.PowLimitBits, ts.Add(time.Minute))

	oldTable, hadTable := btcCheckpointTable[mainnet.Net]
	oldHeaders, hadHeaders := btcCheckpointHeaderTable[mainnet.Net]
	t.Cleanup(func() {
		if hadTable {
			btcCheckpointTable[mainnet.Net] = oldTable
		} else {
			delete(btcCheckpointTable, mainnet.Net)
		}
		if hadHeaders {
			btcCheckpointHeaderTable[mainnet.Net] = oldHeaders
		} else {
			delete(btcCheckpointHeaderTable, mainnet.Net)
		}
	})
	table := restateChaincfg(mainnet)
	table[810432] = cp810432.GetHash()
	table[812448] = cp812448.GetHash()
	btcCheckpointTable[mainnet.Net] = table
	btcCheckpointHeaderTable[mainnet.Net] = map[uint64]*ltypes.BtcHeader{
		812448: cp812448,
	}

	genesisChild := &ltypes.BtcHeader{
		Height:       1,
		Hash:         strings.Repeat("a1", 32),
		PreviousHash: mainnet.GenesisHash.String(),
	}
	require.ErrorIs(t, checkBootstrapAnchor(genesisChild, mainnet), ErrBtcHeaderNoAnchor)

	oldAnchorChild := &ltypes.BtcHeader{
		Height:       810433,
		Hash:         strings.Repeat("a2", 32),
		PreviousHash: cp810432.GetHash(),
	}
	require.ErrorIs(t, checkBootstrapAnchor(oldAnchorChild, mainnet), ErrBtcHeaderNoAnchor)

	highestChild := &ltypes.BtcHeader{
		Height:       812449,
		Hash:         strings.Repeat("a3", 32),
		PreviousHash: cp812448.GetHash(),
	}
	require.NoError(t, checkBootstrapAnchor(highestChild, mainnet))
}

// TestBtcAnchorFirstChildDifficulty pins B2: anchor+1 with powLimit Bits must be rejected
// because the expected difficulty inherits the trusted anchor's Bits.
func TestBtcAnchorFirstChildDifficulty(t *testing.T) {
	const anchorHeight = 2016
	anchorBits := chaincfg.SimNetParams.PowLimitBits - 1
	anchorTS := time.Unix(types.Now().Add(-15*24*time.Hour).Unix(), 0)
	anchor := makeCheckpointHeader(t, 7, anchorHeight, anchorBits, anchorTS)
	configureTestBtcCheckpoint(t, "simnet", anchorHeight, anchor)

	e := newBtcNetTester(t, "simnet")

	// powLimit Bits (easier than the anchor) must be rejected at anchor+1.
	wrongChild := mineBtcHeaderFrom(t, anchor.GetHash(), anchorHeight+1,
		chaincfg.SimNetParams.PowLimitBits, anchorTS.Add(5*time.Minute))
	_, _, err := e.submit([]*ltypes.BtcHeader{wrongChild})
	require.Equal(t, ErrBtcTargetBits, err)

	// The anchor's Bits are accepted (MTP window below the anchor is skipped).
	goodChild := mineBtcHeaderFrom(t, anchor.GetHash(), anchorHeight+1,
		anchorBits, anchorTS.Add(5*time.Minute))
	tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{goodChild}}, e.commitPriv)
	require.NoError(t, e.cli.CheckTx(tx, 0))
}

// TestBtcAnchorChainThroughRetarget pins B2 end-to-end: a chain from the boundary anchor
// through the first retarget is accepted, and a wrong-Bits header at the retarget is rejected.
func TestBtcAnchorChainThroughRetarget(t *testing.T) {
	const anchorHeight = 2016
	anchorBits := chaincfg.SimNetParams.PowLimitBits - 1
	anchorTS := time.Unix(types.Now().Add(-15*24*time.Hour).Unix(), 0)
	anchor := makeCheckpointHeader(t, 9, anchorHeight, anchorBits, anchorTS)
	configureTestBtcCheckpoint(t, "simnet", anchorHeight, anchor)

	e := newBtcNetTester(t, "simnet")

	// Timestamps span exactly TargetTimespan (14 days) from the anchor to height 4031, so the
	// retarget at 4032 has the same expected Bits (anchorBits), while staying under the
	// testnet min-difficulty reduction interval on every step.
	tsAt := func(height uint64) time.Time {
		i := int64(height - anchorHeight)
		if i <= 0 {
			return anchorTS
		}
		if i > 2015 {
			i = 2015
		}
		extra := i
		if extra > 600 {
			extra = 600
		}
		secs := i*600 + extra
		if height >= 4032 {
			secs += 600
		}
		return anchorTS.Add(time.Duration(secs) * time.Second)
	}

	var headers []*ltypes.BtcHeader
	prevHash := anchor.GetHash()
	for height := uint64(anchorHeight + 1); height <= 4031; height++ {
		h := mineBtcHeaderFrom(t, prevHash, height, anchorBits, tsAt(height))
		headers = append(headers, h)
		prevHash = h.GetHash()
	}
	for start := 0; start < len(headers); start += maxBtcHeadersPerTx {
		end := start + maxBtcHeadersPerTx
		if end > len(headers) {
			end = len(headers)
		}
		_, _, err := e.submit(headers[start:end])
		require.NoError(t, err, "headers %d..%d", headers[start].GetHeight(), headers[end-1].GetHeight())
	}
	require.EqualValues(t, 4031, e.tip().GetHeight())

	// First retarget after the anchor: wrong Bits (parent/anchor Bits replaced by powLimit) rejected.
	wrongRetarget := mineBtcHeaderFrom(t, prevHash, 4032,
		chaincfg.SimNetParams.PowLimitBits, tsAt(4032))
	_, _, err := e.submit([]*ltypes.BtcHeader{wrongRetarget})
	require.Equal(t, ErrBtcTargetBits, err)

	// Correct expected Bits accepted at the retarget boundary (full difficulty + MTP checked).
	goodRetarget := mineBtcHeaderFrom(t, prevHash, 4032, anchorBits, tsAt(4032))
	_, _, err = e.submit([]*ltypes.BtcHeader{goodRetarget})
	require.NoError(t, err)
	require.EqualValues(t, 4032, e.tip().GetHeight())
	require.Equal(t, goodRetarget.GetHash(), e.tip().GetHash())
}

// TestBtcGenesisBootstrapEnforcesDifficulty verifies genesis bootstrap uses the synthetic
// genesis context and enforces expected difficulty from height 1.
func TestBtcGenesisBootstrapEnforcesDifficulty(t *testing.T) {
	e := newBtcReorgTester(t)
	genesisHash := chaincfg.RegressionNetParams.GenesisHash.String()
	ts := e.nextTimestamp()

	wrong := mineBtcHeaderFrom(t, genesisHash, 1,
		chaincfg.RegressionNetParams.PowLimitBits-1, ts)
	_, _, err := e.submit([]*ltypes.BtcHeader{wrong})
	require.Equal(t, ErrBtcTargetBits, err)

	good := mineBtcHeaderFrom(t, genesisHash, 1, chaincfg.RegressionNetParams.PowLimitBits, ts)
	_, _, err = e.submit([]*ltypes.BtcHeader{good})
	require.NoError(t, err)
	require.Equal(t, good.GetHash(), e.tip().GetHash())
}

// TestBtcAnchorHeaderPersisted verifies bootstrap persists the trusted anchor header into
// per-height consensus state (compact encoding) and records the anchor height itself.
func TestBtcAnchorHeaderPersisted(t *testing.T) {
	const anchorHeight = 2016
	regtest := &chaincfg.RegressionNetParams
	ts := types.Now().Add(-time.Hour)
	anchor := mineBtcHeaderFrom(t, regtest.GenesisHash.String(), anchorHeight,
		regtest.PowLimitBits, ts)
	installTestBtcCheckpoints(t, regtest.Net, map[uint64]*ltypes.BtcHeader{anchorHeight: anchor})

	e := newBtcNetTester(t, "regtest")
	h2017 := mineBtcHeader(t, anchor, 2017, regtest.PowLimitBits, ts.Add(time.Minute))
	h2018 := mineBtcHeader(t, h2017, 2018, regtest.PowLimitBits, ts.Add(2*time.Minute))
	_, log, err := e.submit([]*ltypes.BtcHeader{h2017, h2018})
	require.NoError(t, err)
	require.EqualValues(t, anchorHeight, log.GetForkHeight())

	raw, err := e.stateDB.Get(btcHeaderStateKey(anchorHeight))
	require.NoError(t, err)
	require.NotEmpty(t, raw)
	require.LessOrEqual(t, len(raw), 120, "anchor header must use compact encoding")
	decoded, err := ltypes.DecodeBtcHeaderState(raw)
	require.NoError(t, err)
	require.Equal(t, anchor.GetHash(), decoded.GetHash())
	require.Equal(t, anchor.GetHeight(), decoded.GetHeight())
	require.Equal(t, anchor.GetBits(), decoded.GetBits())
	require.Equal(t, anchor.GetTime(), decoded.GetTime())

	// Later batches read the anchor header from consensus state as parent context.
	stored, err := getBtcHeaderFromState(e.stateDB, anchorHeight)
	require.NoError(t, err)
	require.Equal(t, anchor.GetHash(), stored.GetHash())

	anchorVal := &types.Int64{}
	require.NoError(t, types.Decode(mustStateValue(t, e, btcContextAnchorKey()), anchorVal))
	require.EqualValues(t, anchorHeight, anchorVal.GetData())
}

func mustStateValue(t *testing.T, e *btcReorgTester, key []byte) []byte {
	t.Helper()
	val, err := e.stateDB.Get(key)
	require.NoError(t, err)
	return val
}

// TestBtcAnchorMissingAncestorAboveAnchorFailsClosed verifies a missing consensus header
// above the trusted anchor is not silently skipped during the MTP-skip window.
func TestBtcAnchorMissingAncestorAboveAnchorFailsClosed(t *testing.T) {
	const anchorHeight = 2016
	regtest := &chaincfg.RegressionNetParams
	ts := types.Now().Add(-time.Hour)
	anchor := mineBtcHeaderFrom(t, regtest.GenesisHash.String(), anchorHeight,
		regtest.PowLimitBits, ts)
	installTestBtcCheckpoints(t, regtest.Net, map[uint64]*ltypes.BtcHeader{anchorHeight: anchor})

	e := newBtcNetTester(t, "regtest")
	var batch []*ltypes.BtcHeader
	prev := anchor
	for height := uint64(anchorHeight + 1); height <= anchorHeight+9; height++ {
		prev = mineBtcHeader(t, prev, height, regtest.PowLimitBits, ts.Add(time.Duration(height-anchorHeight)*time.Minute))
		batch = append(batch, prev)
	}
	_, _, err := e.submit(batch)
	require.NoError(t, err)

	// Corrupt consensus state within the anchor's MTP-skip window.
	require.NoError(t, e.stateDB.Delete(btcHeaderStateKey(anchorHeight+4)))

	next := mineBtcHeader(t, prev, anchorHeight+10, regtest.PowLimitBits,
		ts.Add(10*time.Minute))
	_, _, err = e.submit([]*ltypes.BtcHeader{next})
	require.ErrorIs(t, err, ErrBtcHeaderContextMissing)
}

// TestBtcBootstrapAnchorKeepsAnchorInWindow verifies that bootstrapping from a trusted
// checkpoint with fewer than btcWorkWindowSize headers still keeps the anchor node (height H,
// work=0) in the chain-state window, so a later legal fork branching from H can attach and
// be selected by chainwork instead of failing with ErrBtcHeaderUnknownAncestor.
func TestBtcBootstrapAnchorKeepsAnchorInWindow(t *testing.T) {
	const anchorHeight = 2016
	regtest := &chaincfg.RegressionNetParams
	ts := types.Now().Add(-time.Hour)
	anchor := mineBtcHeaderFrom(t, regtest.GenesisHash.String(), anchorHeight,
		regtest.PowLimitBits, ts)
	installTestBtcCheckpoints(t, regtest.Net, map[uint64]*ltypes.BtcHeader{anchorHeight: anchor})

	e := newBtcNetTester(t, "regtest")

	// Bootstrap with only 3 headers (H+1..H+3), far below the 25-node window.
	var batch []*ltypes.BtcHeader
	prev := anchor
	for height := uint64(anchorHeight + 1); height <= anchorHeight+3; height++ {
		prev = mineBtcHeader(t, prev, height, regtest.PowLimitBits, e.nextTimestamp())
		batch = append(batch, prev)
	}
	_, log, err := e.submit(batch)
	require.NoError(t, err)
	require.True(t, log.GetCanonicalSwitched())

	state := e.chainState()
	require.Equal(t, []uint64{anchorHeight, anchorHeight + 1, anchorHeight + 2, anchorHeight + 3}, chainHeights(state))
	require.Equal(t, anchor.GetHash(), chainNodeHashes(state)[anchorHeight])
	require.Empty(t, state.GetNodes()[0].GetWork(), "anchor is the work origin (work=0)")

	// A competing heavier fork branching directly from H must attach and switch canonical.
	var fork []*ltypes.BtcHeader
	prev = anchor
	for height := uint64(anchorHeight + 1); height <= anchorHeight+5; height++ {
		prev = mineBtcHeader(t, prev, height, regtest.PowLimitBits, e.nextTimestamp())
		fork = append(fork, prev)
	}
	_, log, err = e.submit(fork)
	require.NoError(t, err)
	require.True(t, log.GetCanonicalSwitched())
	require.EqualValues(t, anchorHeight, log.GetForkHeight())
	require.Equal(t, fork[len(fork)-1].GetHash(), e.tip().GetHash())
	state = e.chainState()
	require.Equal(t, []uint64{anchorHeight, anchorHeight + 1, anchorHeight + 2, anchorHeight + 3, anchorHeight + 4, anchorHeight + 5},
		chainHeights(state))
	require.Equal(t, fork[0].GetHash(), chainNodeHashes(state)[anchorHeight+1])
	require.Equal(t, anchor.GetHash(), chainNodeHashes(state)[anchorHeight])

	// A lighter fork branching from H is still accepted (valid) but does not switch canonical.
	lighter := []*ltypes.BtcHeader{
		mineBtcHeader(t, anchor, anchorHeight+1, regtest.PowLimitBits, e.nextTimestamp()),
	}
	_, log, err = e.submit(lighter)
	require.NoError(t, err)
	require.False(t, log.GetCanonicalSwitched())
	require.Equal(t, fork[len(fork)-1].GetHash(), e.tip().GetHash())
}
