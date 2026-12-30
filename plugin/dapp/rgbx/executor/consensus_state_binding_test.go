package executor

import (
	"testing"

	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	paratypes "github.com/33cn/plugin/plugin/dapp/paracross/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Consensus validation must read BTC headers from the executing block's statedb and fail
// closed when they are absent; a tip-state cross-executor query is never a fallback.
func Test_validateBtcTxProof_readsExecutingStateOnly(t *testing.T) {
	r, state, proof, rootStr := newBtcTxProofFixture(t)
	api := r.GetAPI().(*mocks.QueueProtocolAPI)
	// Simulate an attacker-controlled/lagging tip query that would return a valid header.
	api.On("Query", ltypes.LightclientX, "GetBtcHeader", mock.Anything).Return(&ltypes.BtcHeader{
		Hash:       "deadbeef",
		Height:     100,
		MerkleRoot: rootStr,
	}, nil)

	// State has the header: validation succeeds without relying on the query.
	tx, err := r.validateBtcTxProof("tx1", proof)
	require.NoError(t, err)
	require.NotNil(t, tx)

	// State missing: must fail closed even though the query would answer.
	require.NoError(t, state.Delete(ltypes.BtcHeaderStateKey(100)))
	_, err = r.validateBtcTxProof("tx1", proof)
	require.Equal(t, ErrGetBtcHeader, err)
}

// Canonical tip for confirmation depth comes from executing state, never from a tip query.
func Test_checkBtcConfirmations_readsExecutingStateOnly(t *testing.T) {
	dir, state, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })
	r := newRgbx().(*rgbx)
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(types.NewChain33Config(types.GetDefaultCfgstring()))
	api.On("Query", ltypes.LightclientX, "GetBtcLastHeader", mock.Anything).Return(
		&ltypes.BtcHeader{Hash: "tip-query", Height: 1_000_000}, nil)
	r.SetAPI(api)
	r.SetStateDB(state)

	proof := &rtypes.BtcTxProof{BlockHeight: 100}
	// Query would say depth is huge, but executing state has no tip → fail closed.
	require.ErrorIs(t, r.checkBtcConfirmations("deposit", "tx", proof, 0), ErrInsufficientBtcConfirmations)

	// With a sufficient tip in executing state, validation succeeds.
	setBtcLastHeaderForTest(t, state, &ltypes.BtcHeader{Hash: "tip-state", Height: 105})
	require.NoError(t, r.checkBtcConfirmations("deposit", "tx", proof, 0))
}

// Guardian set is read from the executing statedb (paracross status record), not a tip query.
func Test_getGuardianNodeAddress_readsExecutingStateOnly(t *testing.T) {
	dir, state, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })
	r := newRgbx().(*rgbx)
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(types.NewChain33Config(types.GetDefaultCfgstring()))
	// Tip query returns a different guardian set; it must be ignored.
	api.On("Query", paratypes.ParaX, "GetNodeGroupStatus", mock.Anything).Return(
		&paratypes.ParaNodeGroupStatus{TargetAddrs: "tip-query-guardian"}, nil)
	r.SetAPI(api)
	r.SetStateDB(state)

	setGuardianStatusForTest(t, state, "state-a,state-b")
	addrs, err := r.getGuardianNodeAddress(rgbxCfg.GuardianParachainTitle)
	require.NoError(t, err)
	require.Equal(t, "state-a,state-b", addrs)

	require.NoError(t, state.Delete(rtypes.GuardianNodeGroupKey(rgbxCfg.GuardianParachainTitle)))
	_, err = r.getGuardianNodeAddress(rgbxCfg.GuardianParachainTitle)
	require.Error(t, err, "missing consensus guardian record must fail closed")
}

// Test_getBtcHeader_boundedByCanonicalTip covers the reorg read boundary: headers above a
// lowered canonical tip may still exist in state (lightclient no longer deletes them), but
// getBtcHeader must treat them as absent. Missing or corrupt tip also fails closed.
func Test_getBtcHeader_boundedByCanonicalTip(t *testing.T) {
	r, state, proof, _ := newBtcTxProofFixture(t)

	header, err := r.getBtcHeader(100)
	require.NoError(t, err)
	require.Equal(t, proof.BlockHash, header.GetHash())

	// Lower the canonical tip (reorg) while the old header at height 100 stays stored.
	setBtcLastHeaderForTest(t, state, &ltypes.BtcHeader{Hash: "reorged-tip", Height: 99})
	_, err = r.getBtcHeader(100)
	require.Equal(t, types.ErrNotFound, err)
	_, err = r.validateBtcTxProof("tx1", proof)
	require.Equal(t, ErrGetBtcHeader, err)

	// Missing tip fails closed.
	require.NoError(t, state.Delete(ltypes.BtcLastHeaderStateKey()))
	_, err = r.getBtcHeader(100)
	require.Equal(t, types.ErrNotFound, err)
	_, err = r.validateBtcTxProof("tx1", proof)
	require.Equal(t, ErrGetBtcHeader, err)

	// Corrupt tip fails closed.
	require.NoError(t, state.Set(ltypes.BtcLastHeaderStateKey(), []byte("bad-data")))
	_, err = r.getBtcHeader(100)
	require.Error(t, err)
	_, err = r.validateBtcTxProof("tx1", proof)
	require.Equal(t, ErrGetBtcHeader, err)
}

// Test_checkConfirm_rejectsHeaderAboveTip covers the mint/transfer path, which never calls
// checkBtcConfirmations: a stale header above the canonical tip must still be rejected at
// checkConfirm (the header remains in state after a reorg).
func Test_checkConfirm_rejectsHeaderAboveTip(t *testing.T) {
	for _, tc := range []struct {
		name    string
		action  int32
		payload func(symbol string) types.Message
	}{
		{"mint", rtypes.TyMintAction, func(symbol string) types.Message {
			return &rtypes.MintAsset{Symbol: symbol, TotalAmount: 7}
		}},
		{"transfer", rtypes.TyTransferAction, func(symbol string) types.Message {
			return &rtypes.TransferAsset{Symbol: symbol, Amount: 3}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const symbol = "stalehdr"
			f := newE14ConfirmFixture(t, symbol, tc.action)
			f.setPayload(t, tc.payload(symbol))
			if tc.action == rtypes.TyTransferAction {
				require.NoError(t, f.state.Set(formatAssetKey(symbol),
					types.Encode(&rtypes.RgbxAsset{Symbol: formatSymbol(symbol)})))
			}
			// Header at e14ProofHeight remains stored, but the canonical tip was lowered below it.
			setBtcLastHeaderForTest(t, f.state, &ltypes.BtcHeader{
				Hash: "reorged-tip", Height: e14ProofHeight - 1,
			})
			_, err := f.state.Get(ltypes.BtcHeaderStateKey(e14ProofHeight))
			require.NoError(t, err, "stale header is still present in state")
			require.Equal(t, ErrGetBtcHeader, f.r.checkConfirm(testCommitAddr, "txH", f.confirm))
		})
	}
}

// Test_getBtcHeader_compactCrossPackageConsistency pins the rgbx/lightclient compact header
// state contract: a header encoded by lightclient's EncodeBtcHeaderState decodes in rgbx with
// matching hash/merkleRoot/height, while the old full-proto layout fails closed at decode.
func Test_getBtcHeader_compactCrossPackageConsistency(t *testing.T) {
	dir, state, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })
	r := newRgbx().(*rgbx)
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(types.NewChain33Config(types.GetDefaultCfgstring()))
	r.SetAPI(api)
	r.SetStateDB(state)

	merkleRoot := chainhash.DoubleHashH([]byte("cross-package-merkle")).String()
	hdr := newTestBtcHeader(t, 100, merkleRoot, "cross-package")
	encoded, err := ltypes.EncodeBtcHeaderState(hdr)
	require.NoError(t, err)
	require.NoError(t, state.Set(ltypes.BtcHeaderStateKey(100), encoded))
	setBtcLastHeaderForTest(t, state, &ltypes.BtcHeader{Hash: hdr.GetHash(), Height: 100})

	got, err := r.getBtcHeader(100)
	require.NoError(t, err)
	require.Equal(t, hdr.GetHash(), got.GetHash())
	require.Equal(t, merkleRoot, got.GetMerkleRoot())
	require.Equal(t, uint64(100), got.GetHeight())

	// A compact header whose stored Height disagrees with the queried key must be rejected
	// as not-found (aligned with lightclient's getBtcHeaderFromState height check).
	require.NoError(t, state.Set(ltypes.BtcHeaderStateKey(99), encoded))
	_, err = r.getBtcHeader(99)
	require.Equal(t, types.ErrNotFound, err)

	// Old full-proto layout (not the compact encoding) must fail closed on decode.
	require.NoError(t, state.Set(ltypes.BtcHeaderStateKey(100), types.Encode(hdr)))
	_, err = r.getBtcHeader(100)
	require.ErrorIs(t, err, ltypes.ErrDecodeBtcHeaderState)
}
