package executor

import (
	"math/big"
	"testing"

	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

func TestBtcHeaderStateStoredCompact(t *testing.T) {
	e := newBtcReorgTester(t)

	chain := e.mineBootstrapChain(1, 3)
	_, _, err := e.submit(chain)
	require.NoError(t, err)

	for _, h := range chain {
		val, err := e.stateDB.Get(btcHeaderStateKey(h.GetHeight()))
		require.NoError(t, err)
		require.NotEmpty(t, val)
		require.LessOrEqual(t, len(val), 120, "per-height state value must use the compact encoding")

		decoded, err := ltypes.DecodeBtcHeaderState(val)
		require.NoError(t, err)
		require.Nil(t, decoded.GetRawHeader())
		require.Equal(t, h.GetHash(), decoded.GetHash())
		require.Equal(t, h.GetHeight(), decoded.GetHeight())
		require.Equal(t, h.GetVersion(), decoded.GetVersion())
		require.Equal(t, h.GetMerkleRoot(), decoded.GetMerkleRoot())
		require.Equal(t, h.GetTime(), decoded.GetTime())
		require.Equal(t, h.GetNonce(), decoded.GetNonce())
		require.Equal(t, h.GetBits(), decoded.GetBits())
		require.Equal(t, h.GetPreviousHash(), decoded.GetPreviousHash())

		// The stored protobuf carries only rawHeader + height: direct field access is not a
		// populated header, every reader must go through DecodeBtcHeaderState.
		raw := &ltypes.BtcHeader{}
		require.NoError(t, types.Decode(val, raw))
		require.Len(t, raw.GetRawHeader(), 80)
		require.Equal(t, h.GetHeight(), raw.GetHeight())
		require.Empty(t, raw.Hash)
		require.Empty(t, raw.MerkleRoot)
		require.Empty(t, raw.PreviousHash)
		require.Zero(t, raw.Version)
		require.Zero(t, raw.Time)
		require.Zero(t, raw.Nonce)
		require.Zero(t, raw.Bits)

		// LocalDB holds only the hash -> height query index, never a per-height header copy.
		e.assertNoLocalHeaderCopies(h.GetHeight())
		height, ok := e.localIndexHeight(h.GetHash())
		require.True(t, ok)
		require.Equal(t, h.GetHeight(), height)
	}

	// State reads derive Confirmations from the canonical tip.
	header, err := getBtcHeaderFromState(e.stateDB, 2)
	require.NoError(t, err)
	require.Equal(t, uint64(2), header.GetConfirmations()) // tip 3 - height 2 + 1
	require.Empty(t, header.GetNextHash())

	// Query fills NextHash from the adjacent canonical height.
	msg, err := e.cli.Query_GetBtcHeader(&ltypes.ReqGetBtcHeader{Height: 2})
	require.NoError(t, err)
	got := msg.(*ltypes.BtcHeader)
	require.Equal(t, chain[1].GetHash(), got.GetHash())
	require.Equal(t, chain[2].GetHash(), got.GetNextHash())
	require.Equal(t, uint64(2), got.GetConfirmations())
	require.Equal(t, chain[1].GetMerkleRoot(), got.GetMerkleRoot())
	require.Equal(t, chain[1].GetPreviousHash(), got.GetPreviousHash())
	require.Equal(t, chain[1].GetVersion(), got.GetVersion())
	require.Equal(t, chain[1].GetTime(), got.GetTime())
	require.Equal(t, chain[1].GetBits(), got.GetBits())
	require.Equal(t, chain[1].GetNonce(), got.GetNonce())

	// The tip has no NextHash and one confirmation.
	msg, err = e.cli.Query_GetBtcHeader(&ltypes.ReqGetBtcHeader{Height: 3})
	require.NoError(t, err)
	require.Empty(t, msg.(*ltypes.BtcHeader).GetNextHash())
	require.Equal(t, uint64(1), msg.(*ltypes.BtcHeader).GetConfirmations())
}

func TestBtcHeaderQueriesByHeightAndHash(t *testing.T) {
	e := newBtcReorgTester(t)

	chain := e.mineBootstrapChain(1, 5)
	_, _, err := e.submit(chain)
	require.NoError(t, err)

	msg, err := e.cli.Query_GetBtcHeader(&ltypes.ReqGetBtcHeader{Height: 3})
	require.NoError(t, err)
	require.Equal(t, chain[2].GetHash(), msg.(*ltypes.BtcHeader).GetHash())

	msg, err = e.cli.Query_GetBtcHeaderByHash(&types.ReqString{Data: chain[2].GetHash()})
	require.NoError(t, err)
	require.Equal(t, chain[2].GetHash(), msg.(*ltypes.BtcHeader).GetHash())
	require.Equal(t, chain[2].GetHeight(), msg.(*ltypes.BtcHeader).GetHeight())

	// Unknown hash, missing height, and heights above the canonical tip are all ErrNotFound.
	_, err = e.cli.Query_GetBtcHeaderByHash(&types.ReqString{Data: "not-in-the-index"})
	require.ErrorIs(t, err, types.ErrNotFound)
	_, err = e.cli.Query_GetBtcHeader(&ltypes.ReqGetBtcHeader{Height: 0})
	require.ErrorIs(t, err, types.ErrNotFound)
	_, err = e.cli.Query_GetBtcHeader(&ltypes.ReqGetBtcHeader{Height: 6})
	require.ErrorIs(t, err, types.ErrNotFound)

	// A stale/incorrect hash index resolves a height whose canonical hash differs -> ErrNotFound.
	require.NoError(t, e.localDB.Set(btcHeaderHashHeightKey("stale-branch-hash"),
		types.Encode(&types.Int64{Data: 3})))
	_, err = e.cli.Query_GetBtcHeaderByHash(&types.ReqString{Data: "stale-branch-hash"})
	require.ErrorIs(t, err, types.ErrNotFound)

	// Without LocalDB, by-height still works from StateDB; by-hash fails closed.
	e.cli.SetLocalDB(nil)
	msg, err = e.cli.Query_GetBtcHeader(&ltypes.ReqGetBtcHeader{Height: 3})
	require.NoError(t, err)
	require.Equal(t, chain[2].GetHash(), msg.(*ltypes.BtcHeader).GetHash())
	_, err = e.cli.Query_GetBtcHeaderByHash(&types.ReqString{Data: chain[2].GetHash()})
	require.ErrorIs(t, err, types.ErrNotFound)
}

// TestBtcReorgLowerTipHidesStaleHeadersAndOverwrite simulates a canonical switch to a shorter
// (but heavier) branch: the old entries at heights above the new tip stay physically in StateDB
// (no nil-value deletion), but every state header read hides them until a later canonical header
// overwrites the same height.
func TestBtcReorgLowerTipHidesStaleHeadersAndOverwrite(t *testing.T) {
	e := newBtcReorgTester(t)

	chainA := e.mineBootstrapChain(1, 7)
	_, _, err := e.submit(chainA)
	require.NoError(t, err)
	require.EqualValues(t, 7, e.tip().GetHeight())

	// Craft the stored work window so the shorter branch wins (regtest uses one bits value, so
	// work is normally length-proportional; a real lower-tip switch is a heavier epoch). The
	// plan/exec switch path is the same.
	state := e.chainState()
	require.Len(t, state.GetNodes(), 7)
	fakeWork := encodeBtcWork(big.NewInt(1000))
	for _, node := range state.GetNodes() {
		if node.GetHeight() >= 5 {
			node.Work = fakeWork
		}
	}
	require.NoError(t, e.stateDB.Set(btcChainStateKey(), types.Encode(state)))

	// Fork from height 5 with one new header at height 6: canonical tip drops from 7 to 6.
	forkPoint := chainA[4] // height 5
	b6 := mineBtcHeader(t, forkPoint, 6, btcTestBits, e.nextTimestamp())
	_, log, err := e.submit([]*ltypes.BtcHeader{b6})
	require.NoError(t, err)
	require.True(t, log.GetCanonicalSwitched())
	require.EqualValues(t, 6, e.tip().GetHeight())
	require.Equal(t, b6.GetHash(), e.tip().GetHash())

	// Old A7 is still physically present at state key 7 (StateDB has no effective delete)...
	rawA7, err := e.stateDB.Get(btcHeaderStateKey(7))
	require.NoError(t, err)
	decodedA7, err := ltypes.DecodeBtcHeaderState(rawA7)
	require.NoError(t, err)
	require.Equal(t, chainA[6].GetHash(), decodedA7.GetHash())

	// ...but all reads treat heights above the canonical tip as nonexistent.
	_, err = getBtcHeaderFromState(e.stateDB, 7)
	require.ErrorIs(t, err, types.ErrNotFound)
	_, err = e.cli.Query_GetBtcHeader(&ltypes.ReqGetBtcHeader{Height: 7})
	require.ErrorIs(t, err, types.ErrNotFound)

	// A6 is now overwritten by B6; A7 is above tip. Both old hashes resolve to ErrNotFound,
	// even though their LocalDB hash index entries remain (stale entries are harmless).
	_, err = e.cli.Query_GetBtcHeaderByHash(&types.ReqString{Data: chainA[6].GetHash()})
	require.ErrorIs(t, err, types.ErrNotFound)
	_, err = e.cli.Query_GetBtcHeaderByHash(&types.ReqString{Data: chainA[5].GetHash()})
	require.ErrorIs(t, err, types.ErrNotFound)
	_, ok := e.localIndexHeight(chainA[6].GetHash())
	require.True(t, ok, "旧分支 hash 索引允许残留")
	msg, err := e.cli.Query_GetBtcHeaderByHash(&types.ReqString{Data: b6.GetHash()})
	require.NoError(t, err)
	require.Equal(t, b6.GetHash(), msg.(*ltypes.BtcHeader).GetHash())
	msg, err = e.cli.Query_GetBtcHeader(&ltypes.ReqGetBtcHeader{Height: 6})
	require.NoError(t, err)
	require.Equal(t, b6.GetHash(), msg.(*ltypes.BtcHeader).GetHash())

	// Header context (difficulty / MTP / RelativeAncestor) also respects the tip boundary.
	staleA8 := &ltypes.BtcHeader{Height: 8, PreviousHash: chainA[6].GetHash()}
	ctx := newBtcHeaderContext(staleA8, nil, e.stateDB, &chaincfg.RegressionNetParams)
	require.Nil(t, ctx.Parent())
	require.Nil(t, ctx.RelativeAncestorCtx(1))

	// Attach resolution fails closed for a window node above the canonical tip.
	_, err = resolveBtcAttachHeader(&ltypes.BtcChainNode{Height: 7, Hash: chainA[6].GetHash()}, e.tip(), e.stateDB)
	require.ErrorIs(t, err, ErrBtcHeaderContextMissing)

	// Rebuilding the work window from consensus state stops at the canonical tip (6), not 7.
	require.NoError(t, e.stateDB.Delete(btcChainStateKey()))
	rebuilt, err := loadBtcChainState(e.stateDB)
	require.NoError(t, err)
	require.Equal(t, []uint64{1, 2, 3, 4, 5, 6}, chainHeights(rebuilt))

	// Extending the canonical chain to height 7 overwrites the stale A7 value with B7.
	b7 := mineBtcHeader(t, b6, 7, btcTestBits, e.nextTimestamp())
	_, log, err = e.submit([]*ltypes.BtcHeader{b7})
	require.NoError(t, err)
	require.True(t, log.GetCanonicalSwitched())
	require.EqualValues(t, 7, e.tip().GetHeight())

	raw7, err := e.stateDB.Get(btcHeaderStateKey(7))
	require.NoError(t, err)
	decoded7, err := ltypes.DecodeBtcHeaderState(raw7)
	require.NoError(t, err)
	require.Equal(t, b7.GetHash(), decoded7.GetHash())

	msg, err = e.cli.Query_GetBtcHeader(&ltypes.ReqGetBtcHeader{Height: 7})
	require.NoError(t, err)
	require.Equal(t, b7.GetHash(), msg.(*ltypes.BtcHeader).GetHash())
	_, err = e.cli.Query_GetBtcHeaderByHash(&types.ReqString{Data: chainA[6].GetHash()})
	require.ErrorIs(t, err, types.ErrNotFound)
	msg, err = e.cli.Query_GetBtcHeaderByHash(&types.ReqString{Data: b7.GetHash()})
	require.NoError(t, err)
	require.Equal(t, b7.GetHash(), msg.(*ltypes.BtcHeader).GetHash())
}

func TestBtcHeaderFromStateDecodeErrors(t *testing.T) {
	e := newBtcReorgTester(t)
	chain := e.mineBootstrapChain(1, 3)
	_, _, err := e.submit(chain)
	require.NoError(t, err)

	// Corrupt compact value at height 2: decode fails (and the error is not ErrNotFound).
	require.NoError(t, e.stateDB.Set(btcHeaderStateKey(2), []byte("bad-compact-value")))
	_, err = getBtcHeaderFromState(e.stateDB, 2)
	require.ErrorIs(t, err, ltypes.ErrDecodeBtcHeaderState)
	_, err = e.cli.Query_GetBtcHeader(&ltypes.ReqGetBtcHeader{Height: 2})
	require.ErrorIs(t, err, ltypes.ErrDecodeBtcHeaderState)

	// Stored height must match the key height; a mismatch is rejected as nonexistent.
	encoded, err := ltypes.EncodeBtcHeaderState(chain[1])
	require.NoError(t, err)
	mismatch := &ltypes.BtcHeader{}
	require.NoError(t, types.Decode(encoded, mismatch))
	mismatch.Height = 3
	require.NoError(t, e.stateDB.Set(btcHeaderStateKey(2), types.Encode(mismatch)))
	_, err = getBtcHeaderFromState(e.stateDB, 2)
	require.ErrorIs(t, err, types.ErrNotFound)
	_, err = e.cli.Query_GetBtcHeader(&ltypes.ReqGetBtcHeader{Height: 2})
	require.ErrorIs(t, err, types.ErrNotFound)
}

func TestBtcQueryHeaderByHashRejectsBadIndex(t *testing.T) {
	e := newBtcReorgTester(t)
	chain := e.mineBootstrapChain(1, 3)
	_, _, err := e.submit(chain)
	require.NoError(t, err)

	// Negative index value.
	require.NoError(t, e.localDB.Set(btcHeaderHashHeightKey("negative-height"),
		types.Encode(&types.Int64{Data: -1})))
	_, err = e.cli.Query_GetBtcHeaderByHash(&types.ReqString{Data: "negative-height"})
	require.ErrorIs(t, err, types.ErrNotFound)

	// Corrupt index value (fails decode; must return an error, not panic).
	require.NoError(t, e.localDB.Set(btcHeaderHashHeightKey("corrupt-height"), []byte("bad")))
	_, err = e.cli.Query_GetBtcHeaderByHash(&types.ReqString{Data: "corrupt-height"})
	require.Error(t, err)

	// Index points above the canonical tip.
	require.NoError(t, e.localDB.Set(btcHeaderHashHeightKey("above-tip"),
		types.Encode(&types.Int64{Data: 99})))
	_, err = e.cli.Query_GetBtcHeaderByHash(&types.ReqString{Data: "above-tip"})
	require.ErrorIs(t, err, types.ErrNotFound)
}

func TestBtcQueryNextHashRequiresLink(t *testing.T) {
	e := newBtcReorgTester(t)
	chain := e.mineBootstrapChain(1, 3)
	_, _, err := e.submit(chain)
	require.NoError(t, err)

	// Overwrite height 2 with a valid header on a different branch: height 3 still points at
	// the old height-2 hash, so neither side forms a NextHash link.
	alt2 := mineBtcHeaderFrom(t, "0000000000000000000000000000000000000000000000000000000000000001",
		2, btcTestBits, e.nextTimestamp())
	setBtcStateHeader(t, e.stateDB, alt2)

	msg, err := e.cli.Query_GetBtcHeader(&ltypes.ReqGetBtcHeader{Height: 2})
	require.NoError(t, err)
	require.Equal(t, alt2.GetHash(), msg.(*ltypes.BtcHeader).GetHash())
	require.Empty(t, msg.(*ltypes.BtcHeader).GetNextHash(),
		"adjacent height does not link back (previousHash mismatch) -> no NextHash")

	msg, err = e.cli.Query_GetBtcHeader(&ltypes.ReqGetBtcHeader{Height: 1})
	require.NoError(t, err)
	require.Empty(t, msg.(*ltypes.BtcHeader).GetNextHash(),
		"height 2 no longer links to height 1 -> no NextHash")
}

func TestBtcHeaderWireAndEncodingConsistency(t *testing.T) {
	e := newBtcReorgTester(t)
	chain := e.mineBootstrapChain(1, 1)
	h := chain[0]

	wireHeader, err := toWireHeader(h)
	require.NoError(t, err)
	encoded, err := ltypes.EncodeBtcHeaderState(h)
	require.NoError(t, err)
	decoded, err := ltypes.DecodeBtcHeaderState(encoded)
	require.NoError(t, err)

	wireFromDecoded, err := toWireHeader(decoded)
	require.NoError(t, err)
	require.Equal(t, wireHeader.BlockHash(), wireFromDecoded.BlockHash())
	require.Equal(t, wireHeader.Version, wireFromDecoded.Version)
	require.Equal(t, wireHeader.PrevBlock, wireFromDecoded.PrevBlock)
	require.Equal(t, wireHeader.MerkleRoot, wireFromDecoded.MerkleRoot)
	require.Equal(t, wireHeader.Timestamp.Unix(), wireFromDecoded.Timestamp.Unix())
	require.Equal(t, wireHeader.Bits, wireFromDecoded.Bits)
	require.Equal(t, wireHeader.Nonce, wireFromDecoded.Nonce)

	// Same boundary rules as EncodeBtcHeaderState: CheckTx's wire conversion rejects
	// out-of-range values so accepted headers are always encodable into state.
	for name, mutate := range map[string]func(*ltypes.BtcHeader){
		"nonce + 1<<32": func(x *ltypes.BtcHeader) { x.Nonce = 1 << 32 },
		"bits + 1<<32":  func(x *ltypes.BtcHeader) { x.Bits = 1 << 32 },
		"negative time": func(x *ltypes.BtcHeader) { x.Time = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			bad := cloneHeader(h)
			mutate(bad)
			_, wireErr := toWireHeader(bad)
			require.ErrorIs(t, wireErr, ltypes.ErrInvalidBtcHeaderState)
			_, encErr := ltypes.EncodeBtcHeaderState(bad)
			require.ErrorIs(t, encErr, ltypes.ErrInvalidBtcHeaderState)
		})
	}
}
