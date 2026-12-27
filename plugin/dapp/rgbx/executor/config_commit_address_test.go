package executor

import (
	"errors"
	"testing"

	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	paratypes "github.com/33cn/plugin/plugin/dapp/paracross/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/require"
)

// TestInitCfgWithoutCommitAddress covers the removal of [exec.sub.rgbx].commitAddress: no
// startup address is required, guardianParachainTitle defaults/trims, and other defaults hold.
func TestInitCfgWithoutCommitAddress(t *testing.T) {
	orig := rgbxCfg
	t.Cleanup(func() { rgbxCfg = orig })

	rgbxCfg = config{}
	require.NotPanics(t, func() { initCfgOnce([]byte(`{}`)) })
	require.Equal(t, rtypes.DefaultGuardianParachainTitle, rgbxCfg.GuardianParachainTitle)
	require.Equal(t, defaultMinBtcConfirmations, rgbxCfg.MinBtcConfirmations)
	require.Equal(t, "X", rgbxCfg.CrossChainAssetPrefix)

	rgbxCfg = config{}
	require.NotPanics(t, func() {
		initCfgOnce([]byte(`{"guardianParachainTitle":"  user.p.custom.  "}`))
	})
	require.Equal(t, "user.p.custom.", rgbxCfg.GuardianParachainTitle)
}

func setupGuardianConfirmFixture(t *testing.T, members []string) (*rgbx, db.DB, *rtypes.ConfirmTx) {
	t.Helper()
	dir, state, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })
	r := newRgbx().(*rgbx)
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(testCfg)
	r.SetAPI(api)
	r.SetStateDB(state)
	if members != nil {
		setGuardianNodesForTest(t, state, rgbxCfg.GuardianParachainTitle, members)
	}
	confirm := &rtypes.ConfirmTx{
		ActionType:    rtypes.TyMintAction,
		TxBlockHeight: 1,
		TxIndex:       0,
		TxHash:        []byte("guardian-confirm-tx"),
		Timeout:       true,
	}
	require.NoError(t, state.Set(formatPendingTxStateKey(confirm.TxHash), types.Encode(&rtypes.PendingTx{
		ActionType: rtypes.TyMintAction, TxBlockHeight: 1, TxIndex: 0, TxHash: confirm.TxHash,
	})))
	require.NoError(t, state.Set(formatPayloadKey(confirm.TxHash), types.Encode(&rtypes.MintAsset{Symbol: "g"})))
	return r, state, confirm
}

// TestCheckConfirmGuardianAuthorization verifies Confirm admission comes from the dynamic
// guardian membership table and fails closed when it is missing or empty.
func TestCheckConfirmGuardianAuthorization(t *testing.T) {
	guardian, _ := util.Genaddress()
	second, _ := util.Genaddress()
	other, _ := util.Genaddress()

	t.Run("non-member rejected, guardian passes", func(t *testing.T) {
		r, _, confirm := setupGuardianConfirmFixture(t, []string{guardian, second})
		require.ErrorIs(t, r.checkConfirm(other, "txH", confirm), ErrInvalidGuardianCommitter)
		require.NoError(t, r.checkConfirm(guardian, "txH", confirm))
		require.NoError(t, r.checkConfirm(second, "txH", confirm))
	})

	t.Run("missing guardian table fails closed", func(t *testing.T) {
		r, _, confirm := setupGuardianConfirmFixture(t, nil)
		require.ErrorIs(t, r.checkConfirm(guardian, "txH", confirm), ErrGetGuardianNodeAddress)
	})

	t.Run("empty guardian table fails closed", func(t *testing.T) {
		r, _, confirm := setupGuardianConfirmFixture(t, []string{"", " "})
		require.ErrorIs(t, r.checkConfirm(guardian, "txH", confirm), ErrGetGuardianNodeAddress)
	})

	t.Run("membership change join/quit takes effect on the same state", func(t *testing.T) {
		r, state, confirm := setupGuardianConfirmFixture(t, []string{guardian})
		require.NoError(t, r.checkConfirm(guardian, "txH", confirm))

		// Simulate para node quit (guardian leaves) + join (new member joins).
		setGuardianNodesForTest(t, state, rgbxCfg.GuardianParachainTitle, []string{guardian, other})
		require.NoError(t, r.checkConfirm(other, "txH", confirm))
		setGuardianNodesForTest(t, state, rgbxCfg.GuardianParachainTitle, []string{other})
		require.ErrorIs(t, r.checkConfirm(guardian, "txH", confirm), ErrInvalidGuardianCommitter)
		require.NoError(t, r.checkConfirm(other, "txH", confirm))
	})

	t.Run("reads dynamic membership not stale ParaNodeGroupStatus.TargetAddrs", func(t *testing.T) {
		r, state, confirm := setupGuardianConfirmFixture(t, []string{guardian})
		staleKey := []byte("mavl-paracross-nodegroup-apply-title-" + rgbxCfg.GuardianParachainTitle)
		require.NoError(t, state.Set(staleKey,
			types.Encode(&paratypes.ParaNodeGroupStatus{TargetAddrs: other})))

		// The stale status names `other`, but only the dynamic table member is accepted.
		require.ErrorIs(t, r.checkConfirm(other, "txH", confirm), ErrInvalidGuardianCommitter)
		require.NoError(t, r.checkConfirm(guardian, "txH", confirm))

		// Removing the dynamic table must fail closed even though the stale status exists.
		require.NoError(t, state.Delete(rtypes.GuardianNodeGroupKey(rgbxCfg.GuardianParachainTitle)))
		require.ErrorIs(t, r.checkConfirm(guardian, "txH", confirm), ErrGetGuardianNodeAddress)
		require.ErrorIs(t, r.checkConfirm(other, "txH", confirm), ErrGetGuardianNodeAddress)
	})
}

// TestGetGuardianNodeAddressReadsDynamicMembership verifies the shared reader path used by
// CommitDKG / CrossChainMeta / ThresholdRotationApply returns normalized dynamic members and
// distinguishes missing, empty and stale records.
func TestGetGuardianNodeAddressReadsDynamicMembership(t *testing.T) {
	dir, state, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })
	r := newRgbx().(*rgbx)
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(testCfg)
	r.SetAPI(api)
	r.SetStateDB(state)

	title := rgbxCfg.GuardianParachainTitle
	staleKey := []byte("mavl-paracross-nodegroup-apply-title-" + title)
	require.NoError(t, state.Set(staleKey, types.Encode(&paratypes.ParaNodeGroupStatus{
		TargetAddrs: "stale-a,stale-b",
	})))

	_, err := r.getGuardianNodeAddress(title)
	require.ErrorIs(t, err, rtypes.ErrGuardianNodeGroupNotFound)

	setGuardianNodesForTest(t, state, title, []string{" addr-a ", "", "addr-b", "addr-a"})
	addrs, err := r.getGuardianNodeAddress(title)
	require.NoError(t, err)
	require.Equal(t, "addr-a,addr-b", addrs)

	// nil Arr is an empty group, not "no record".
	require.NoError(t, state.Set(rtypes.GuardianNodeGroupKey(title),
		types.Encode(&types.ConfigItem{Key: string(rtypes.GuardianNodeGroupKey(title))})))
	_, err = r.getGuardianNodeAddress(title)
	require.ErrorIs(t, err, rtypes.ErrGuardianNodeGroupEmpty)
	require.False(t, errors.Is(err, rtypes.ErrGuardianNodeGroupNotFound))
}
