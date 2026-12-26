package executor

import (
	"testing"

	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	paratypes "github.com/33cn/plugin/plugin/dapp/paracross/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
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

	require.NoError(t, state.Delete([]byte(paraNodeGroupStatusKeyPrefix+rgbxCfg.GuardianParachainTitle)))
	_, err = r.getGuardianNodeAddress(rgbxCfg.GuardianParachainTitle)
	require.Error(t, err, "missing consensus guardian record must fail closed")
}
