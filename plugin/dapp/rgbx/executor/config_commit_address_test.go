package executor

import (
	"testing"

	"github.com/33cn/chain33/util"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/require"
)

// TestValidateCommitAddress covers A3: [exec.sub.rgbx].commitAddress must be present and a
// valid chain33 address.
func TestValidateCommitAddress(t *testing.T) {
	require.Error(t, validateCommitAddress(""))
	require.Contains(t, validateCommitAddress("").Error(), "commitAddress")
	require.Error(t, validateCommitAddress("not-a-chain33-address"))
	require.Error(t, validateCommitAddress("74503993e7c8d4280f6fbb99ae5aaa92231a1981a358e40f97e2b4f4dfbea13c:0"))
	require.NoError(t, validateCommitAddress(testCommitAddr))
	require.NoError(t, validateCommitAddress("1KSBd17H7ZK8iT37aJztFB22XGwsPTdwE4"))
}

// TestInitCfgRequiresCommitAddress checks the startup validation path used by Init: a
// configured [exec.sub.rgbx] section with an empty or invalid commitAddress panics.
func TestInitCfgRequiresCommitAddress(t *testing.T) {
	orig := rgbxCfg
	t.Cleanup(func() { rgbxCfg = orig })

	for _, sub := range []string{
		`{}`,
		`{"commitAddress":""}`,
		`{"commitAddress":"not-a-chain33-address"}`,
	} {
		rgbxCfg = config{}
		require.Panicsf(t, func() { initCfgOnce([]byte(sub)) }, "sub=%s", sub)
	}

	rgbxCfg = config{}
	require.NotPanics(t, func() {
		initCfgOnce([]byte(`{"commitAddress":"` + testCommitAddr + `"}`))
	})
	require.Equal(t, testCommitAddr, rgbxCfg.CommitAddress)
	require.Equal(t, defaultMinBtcConfirmations, rgbxCfg.MinBtcConfirmations)
	require.Equal(t, "X", rgbxCfg.CrossChainAssetPrefix)
}

// TestCheckConfirmRejectsEmptyOrWrongCommitAddress verifies runtime fail-closed behavior:
// a confirm from another address, or when commitAddress is empty, is rejected.
func TestCheckConfirmRejectsEmptyOrWrongCommitAddress(t *testing.T) {
	orig := rgbxCfg.CommitAddress
	t.Cleanup(func() { rgbxCfg.CommitAddress = orig })

	r := newRgbx().(*rgbx)
	confirm := &rtypes.ConfirmTx{ActionType: rtypes.TyMintAction}

	rgbxCfg.CommitAddress = testCommitAddr
	other, _ := util.Genaddress()
	require.ErrorIs(t, r.checkConfirm(other, "txH", confirm), ErrInvalidCommitAddress)

	rgbxCfg.CommitAddress = ""
	require.ErrorIs(t, r.checkConfirm(testCommitAddr, "txH", confirm), ErrInvalidCommitAddress)
}
