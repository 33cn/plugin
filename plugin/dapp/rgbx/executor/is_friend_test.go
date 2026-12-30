package executor

import (
	"strings"
	"testing"

	apimock "github.com/33cn/chain33/client/mocks"
	ctypes "github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	evmtypes "github.com/33cn/plugin/plugin/dapp/evm/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/require"
)

func newIsFriendTestDriver(t *testing.T, mappingForkHeight, transferRevertForkHeight int64) (*rgbx, *ctypes.Chain33Config) {
	t.Helper()
	cfgStr := strings.Replace(ctypes.GetDefaultCfgstring(), `Title="local"`, `Title="integration-test"`, 1)
	cfg := ctypes.NewChain33Config(cfgStr)
	cfg.SetDappFork(evmtypes.ExecutorName, evmtypes.ForkEVMRgbxMapping, mappingForkHeight)
	cfg.SetDappFork(evmtypes.ExecutorName, evmtypes.ForkEVMTransferRevert, transferRevertForkHeight)
	cfg.SetDappFork(evmtypes.ExecutorName, evmtypes.ForkEVMCompat, 0)

	api := new(apimock.QueueProtocolAPI)
	api.On("GetConfig").Return(cfg)

	dir, stateDB, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, stateDB) })

	r, ok := newRgbx().(*rgbx)
	require.True(t, ok)
	r.SetAPI(api)
	r.SetStateDB(stateDB)
	r.SetEnv(700000, 0, 0)
	return r, cfg
}

func seedIsFriendAsset(t *testing.T, r *rgbx) {
	t.Helper()
	info := &rtypes.CrossChainInfo{
		AssetSymbol:   "BTC",
		WrappedSymbol: "XBTC",
		AssetKind:     uint32(rtypes.CrossChainAssetBtc),
		Precision:     rtypes.BTCChainPrecision,
	}
	require.NoError(t, r.GetStateDB().Set(rtypes.FormatCrossChainInfoKey("BTC"), ctypes.Encode(info)))
}

func TestRgbxIsFriendAllowsEVMAccountWrite(t *testing.T) {
	r, cfg := newIsFriendTestDriver(t, 0, 0)
	seedIsFriendAsset(t, r)

	evmTx := &ctypes.Transaction{Execer: []byte(cfg.ExecName(evmtypes.ExecutorName))}
	require.True(t, r.IsFriend([]byte("rgbx"), []byte("mavl-rgbx-XBTC-0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), evmTx))

	// EVM user contract exec namespaces are accepted too.
	userEvmTx := &ctypes.Transaction{Execer: []byte("user.evm.contract")}
	require.True(t, r.IsFriend([]byte("rgbx"), []byte("mavl-rgbx-XBTC-0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"), userEvmTx))

	// Non-EVM execers, including other user.* namespaces, and nil tx are rejected.
	nonEvmTx := []*ctypes.Transaction{
		{Execer: []byte("coins")},
		{Execer: []byte("user.other.contract")},
		{Execer: []byte("user.evmx.contract")},
	}
	for _, tx := range nonEvmTx {
		require.Falsef(t, r.IsFriend([]byte("rgbx"), []byte("mavl-rgbx-XBTC-0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), tx),
			"execer %q must not write rgbx account keys", tx.Execer)
	}
	require.False(t, r.IsFriend([]byte("rgbx"), []byte("mavl-rgbx-XBTC-0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), nil))

	// Non-account keys, exec accounts, unregistered symbols and non-account spellings are rejected.
	rejectedKeys := []string{
		"mavl-rgbx-opsupply-XBTC",
		"mavl-rgbx-crosschain-info-BTC",
		"mavl-rgbx-XBTC-exec-0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"mavl-rgbx-BTC-0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"mavl-rgbx-XDOGE-0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"mavl-rgbx-xbtc-0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"mavl-token-BTY-0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	for _, key := range rejectedKeys {
		require.Falsef(t, r.IsFriend([]byte("rgbx"), []byte(key), evmTx), "key %s must be rejected", key)
	}
}

func TestRgbxIsFriendForkGate(t *testing.T) {
	r, cfg := newIsFriendTestDriver(t, ctypes.MaxHeight, 0)
	seedIsFriendAsset(t, r)
	evmTx := &ctypes.Transaction{Execer: []byte(cfg.ExecName(evmtypes.ExecutorName))}
	require.False(t, r.IsFriend([]byte("rgbx"), []byte("mavl-rgbx-XBTC-0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), evmTx))
}

func TestRgbxIsFriendRequiresTransferRevertFork(t *testing.T) {
	r, cfg := newIsFriendTestDriver(t, 0, ctypes.MaxHeight)
	seedIsFriendAsset(t, r)
	evmTx := &ctypes.Transaction{Execer: []byte(cfg.ExecName(evmtypes.ExecutorName))}
	require.False(t, r.IsFriend([]byte("rgbx"), []byte("mavl-rgbx-XBTC-0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), evmTx),
		"ForkEVMRgbxMapping alone must not allow writes while ForkEVMTransferRevert is off")

	// Both forks active at the current height.
	r, cfg = newIsFriendTestDriver(t, 0, 0)
	seedIsFriendAsset(t, r)
	evmTx = &ctypes.Transaction{Execer: []byte(cfg.ExecName(evmtypes.ExecutorName))}
	require.True(t, r.IsFriend([]byte("rgbx"), []byte("mavl-rgbx-XBTC-0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), evmTx))
}

func TestRgbxIsFriendRequiresEVMCompatFork(t *testing.T) {
	r, cfg := newIsFriendTestDriver(t, 0, 0)
	seedIsFriendAsset(t, r)
	cfg.SetDappFork(evmtypes.ExecutorName, evmtypes.ForkEVMCompat, ctypes.MaxHeight)
	evmTx := &ctypes.Transaction{Execer: []byte(cfg.ExecName(evmtypes.ExecutorName))}
	require.False(t, r.IsFriend([]byte("rgbx"), []byte("mavl-rgbx-XBTC-0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), evmTx),
		"ForkEVMRgbxMapping + ForkEVMTransferRevert without ForkEVMCompat must not allow writes")
}
