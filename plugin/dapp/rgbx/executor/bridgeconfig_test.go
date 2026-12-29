package executor

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

/*
 * Covers the governance-driven bridge config:
 *   - apply stores a pending snapshot; approve promotes it only after autonomy says yes;
 *   - the effective config drives pause flags and the rolling numeric limits;
 *   - with no config at all nothing changes (unlimited).
 */

// bridgeConfigTestChainCfg returns a config for the bridge governance tests.
func bridgeConfigTestChainCfg() *types.Chain33Config {
	return types.NewChain33Config(strings.Replace(types.GetDefaultCfgstring(), `autonomyExec=""`, `autonomyExec="autonomy"`, 1))
}

func newBridgeConfigTestExec(t *testing.T, cfg *types.Chain33Config) (*rgbx, db.DB, *mocks.QueueProtocolAPI) {
	t.Helper()
	dir, state, local := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(cfg)
	r := newRgbx().(*rgbx)
	r.SetAPI(api)
	r.SetStateDB(state)
	r.SetLocalDB(local)
	setBtcNetNameForTest(t, state, "testnet3")
	return r, state, api
}

func signedTestTx(payload string) *types.Transaction {
	tx := &types.Transaction{Payload: []byte(payload)}
	tx.Sign(types.SECP256K1, testPriv)
	return tx
}

func setBridgeConfigForTest(t *testing.T, state kvSetter, symbol string, cfg *rtypes.BridgeConfigApply) {
	t.Helper()
	require.NoError(t, state.Set(formatBridgeConfigKey(symbol), types.Encode(cfg)))
}

func setBridgeWindowForTest(t *testing.T, state kvSetter, symbol string, kind bridgeWindowKind, bucket, amount int64) {
	t.Helper()
	require.NoError(t, state.Set(formatBridgeWindowKey(symbol, kind, bucket),
		types.Encode(&bridgeWindowCounter{Bucket: bucket, Amount: amount})))
}

// newWithdrawConfigFixture registers an RGB20 asset and funds fromAddr, so checkWithdraw
// gets past the asset/balance branches and reaches the config verdict.
func newWithdrawConfigFixture(t *testing.T, cfg *types.Chain33Config) (*rgbx, db.DB, string) {
	t.Helper()
	r, state, _ := newBridgeConfigTestExec(t, cfg)
	from, _ := util.Genaddress()
	setCrossChainInfoForTest(t, state, "usdt", rtypes.CrossChainAssetRgb20, 6, []byte{0x02})
	acc, err := r.newAccount(ensureCrossChainSymbol("usdt"))
	require.NoError(t, err)
	_, err = acc.Mint(from, 1_000_000)
	require.NoError(t, err)
	return r, state, from
}

func rgb20Withdraw(amount int64) *rtypes.WithdrawAsset {
	return &rtypes.WithdrawAsset{
		Amount:          amount,
		FeeRate:         0, // RGB20 提现不接受用户费率，矿工费率由桥选择
		DestinationAddr: "rgb:utxob-test-invoice",
		AssetSymbol:     "usdt",
	}
}

func TestBridgeConfig_ApplyApprove(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	r.SetEnv(100, 0, 0)
	setCrossChainInfoForTest(t, state, "usdt", rtypes.CrossChainAssetRgb20, 6, []byte{0x02})
	api.On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)

	global := &rtypes.BridgeConfigApply{LimitsEnabled: true, PauseDeposit: true}
	globalTx := signedTestTx("apply-global")
	receipt, err := r.Exec_BridgeConfigApply(global, globalTx, 0)
	require.NoError(t, err)
	require.Len(t, receipt.GetKV(), 1)
	applyStateKV(t, state, receipt.GetKV())

	// The record is stored, but nothing is effective yet.
	msg, err := r.Query_GetBridgeConfig(&types.ReqString{})
	require.NoError(t, err)
	require.False(t, msg.(*rtypes.BridgeConfigApply).GetPauseDeposit())

	// Approve without an approved autonomy item in consensus state is rejected and the
	// record stays pending.
	rejectExec, rejectState, _ := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	rejectReceipt, err := rejectExec.Exec_BridgeConfigApply(global, globalTx, 0)
	require.NoError(t, err)
	applyStateKV(t, rejectState, rejectReceipt.GetKV())
	_, err = rejectExec.Exec_BridgeConfigApprove(&rtypes.BridgeConfigApprove{
		ApplyConfigId: hex.EncodeToString(globalTx.Hash()), AutonomyItemId: "item-1",
	}, signedTestTx("approve"), 0)
	require.Error(t, err)
	msg, err = rejectExec.Query_GetBridgeConfig(&types.ReqString{})
	require.NoError(t, err)
	require.False(t, msg.(*rtypes.BridgeConfigApply).GetPauseDeposit())

	// Approve with autonomy approval in consensus state promotes the snapshot.
	setAutonomyApprovedItemForTest(t, state, "item-1", hex.EncodeToString(globalTx.Hash()))
	approveReceipt, err := r.Exec_BridgeConfigApprove(&rtypes.BridgeConfigApprove{
		ApplyConfigId: hex.EncodeToString(globalTx.Hash()), AutonomyItemId: "item-1",
	}, signedTestTx("approve-global"), 0)
	require.NoError(t, err)
	require.Len(t, approveReceipt.GetKV(), 2)
	applyStateKV(t, state, approveReceipt.GetKV())

	msg, err = r.Query_GetBridgeConfig(&types.ReqString{})
	require.NoError(t, err)
	effective := msg.(*rtypes.BridgeConfigApply)
	require.True(t, effective.GetLimitsEnabled())
	require.True(t, effective.GetPauseDeposit())

	// The same apply cannot be approved twice.
	_, err = r.Exec_BridgeConfigApprove(&rtypes.BridgeConfigApprove{
		ApplyConfigId: hex.EncodeToString(globalTx.Hash()), AutonomyItemId: "item-1",
	}, signedTestTx("approve-again"), 0)
	require.ErrorIs(t, err, ErrBridgeConfigNotPending)

	// Asset record approves into its own effective key.
	asset := &rtypes.BridgeConfigApply{AssetSymbol: "usdt", LimitsEnabled: true, MaxPerTx: 500}
	assetTx := signedTestTx("apply-asset")
	assetReceipt, err := r.Exec_BridgeConfigApply(asset, assetTx, 0)
	require.NoError(t, err)
	applyStateKV(t, state, assetReceipt.GetKV())
	setAutonomyApprovedItemForTest(t, state, "item-2", hex.EncodeToString(assetTx.Hash()))
	assetApproveReceipt, err := r.Exec_BridgeConfigApprove(&rtypes.BridgeConfigApprove{
		ApplyConfigId: hex.EncodeToString(assetTx.Hash()), AutonomyItemId: "item-2",
	}, signedTestTx("approve-asset"), 0)
	require.NoError(t, err)
	applyStateKV(t, state, assetApproveReceipt.GetKV())
	assetEffective, err := r.loadBridgeConfig("usdt")
	require.NoError(t, err)
	require.Equal(t, int64(500), assetEffective.GetMaxPerTx())
}

func TestBridgeConfig_ApplyValidation(t *testing.T) {
	r, state, _ := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())

	// Empty symbol is the global record: numeric per-asset limits are not allowed.
	_, err := r.Exec_BridgeConfigApply(&rtypes.BridgeConfigApply{MaxPerTx: 1}, signedTestTx("a"), 0)
	require.ErrorIs(t, err, ErrInvalidBridgeConfig)

	// Negative values are rejected.
	_, err = r.Exec_BridgeConfigApply(&rtypes.BridgeConfigApply{AssetSymbol: "usdt", MaxPerTx: -1}, signedTestTx("b"), 0)
	require.ErrorIs(t, err, ErrInvalidBridgeConfig)

	// Non-empty symbol must be a registered cross-chain asset.
	_, err = r.Exec_BridgeConfigApply(&rtypes.BridgeConfigApply{AssetSymbol: "usdt", MaxPerTx: 1}, signedTestTx("c"), 0)
	require.ErrorIs(t, err, ErrGetCrossChainInfo)

	setCrossChainInfoForTest(t, state, "usdt", rtypes.CrossChainAssetRgb20, 6, []byte{0x02})
	_, err = r.Exec_BridgeConfigApply(&rtypes.BridgeConfigApply{AssetSymbol: "usdt", MaxPerTx: 1}, signedTestTx("d"), 0)
	require.NoError(t, err)
}

func TestBridgeConfig_ApproveUsesConsensusStateOnly(t *testing.T) {
	// Approval acceptance must depend only on the autonomy item in consensus state, never on
	// node-local config (the default config leaves autonomyExec empty).
	r, state, _ := newBridgeConfigTestExec(t, types.NewChain33Config(types.GetDefaultCfgstring()))
	applyTx := signedTestTx("apply-no-autonomy")
	receipt, err := r.Exec_BridgeConfigApply(&rtypes.BridgeConfigApply{PauseWithdraw: true}, applyTx, 0)
	require.NoError(t, err)
	applyStateKV(t, state, receipt.GetKV())

	// No approved item in state: fail closed.
	_, err = r.Exec_BridgeConfigApprove(&rtypes.BridgeConfigApprove{
		ApplyConfigId: hex.EncodeToString(applyTx.Hash()), AutonomyItemId: "item",
	}, signedTestTx("approve"), 0)
	require.ErrorIs(t, err, types.ErrNotFound)

	// Approved item in state: succeeds even without autonomyExec configured.
	setAutonomyApprovedItemForTest(t, state, "item", hex.EncodeToString(applyTx.Hash()))
	approveReceipt, err := r.Exec_BridgeConfigApprove(&rtypes.BridgeConfigApprove{
		ApplyConfigId: hex.EncodeToString(applyTx.Hash()), AutonomyItemId: "item",
	}, signedTestTx("approve-2"), 0)
	require.NoError(t, err)
	require.NotEmpty(t, approveReceipt.GetKV())
}

func TestBridgeConfig_WithdrawLimits(t *testing.T) {
	cfg := bridgeConfigTestChainCfg()
	r, state, from := newWithdrawConfigFixture(t, cfg)

	// No config at all: unlimited.
	require.NoError(t, r.checkWithdraw(from, "tx", rgb20Withdraw(500_000)))

	// Pause is independent of limitsEnabled.
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{PauseWithdraw: true})
	require.ErrorIs(t, r.checkWithdraw(from, "tx", rgb20Withdraw(1)), ErrBridgeWithdrawPaused)

	// Master switch off: per-asset limits are not enforced.
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{LimitsEnabled: false})
	setBridgeConfigForTest(t, state, "usdt", &rtypes.BridgeConfigApply{LimitsEnabled: true, MaxPerTx: 10})
	require.NoError(t, r.checkWithdraw(from, "tx", rgb20Withdraw(100)))

	// Per-asset pause is honored independently of the global record.
	setBridgeConfigForTest(t, state, "usdt", &rtypes.BridgeConfigApply{PauseWithdraw: true})
	require.ErrorIs(t, r.checkWithdraw(from, "tx", rgb20Withdraw(1)), ErrBridgeWithdrawPaused)
}

func TestBridgeConfig_AssetRecordWithoutGlobalRecord(t *testing.T) {
	// An asset record can carry limits on its own; a missing global record is "not
	// configured", not "master switch off".
	r, state, from := newWithdrawConfigFixture(t, bridgeConfigTestChainCfg())
	setBridgeConfigForTest(t, state, "usdt", &rtypes.BridgeConfigApply{LimitsEnabled: true, MaxPerTx: 10})
	require.ErrorIs(t, r.checkWithdraw(from, "tx", rgb20Withdraw(100)), ErrBridgeWithdrawLimitExceeded)
	require.NoError(t, r.checkWithdraw(from, "tx", rgb20Withdraw(10)))
}

func TestBridgeConfig_WithdrawMaxPerTx(t *testing.T) {
	r, state, from := newWithdrawConfigFixture(t, bridgeConfigTestChainCfg())
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{LimitsEnabled: true})
	setBridgeConfigForTest(t, state, "usdt", &rtypes.BridgeConfigApply{LimitsEnabled: true, MaxPerTx: 100})

	require.ErrorIs(t, r.checkWithdraw(from, "tx", rgb20Withdraw(101)), ErrBridgeWithdrawLimitExceeded)
	require.NoError(t, r.checkWithdraw(from, "tx", rgb20Withdraw(100)))
}

func TestBridgeConfig_WithdrawWindow1h(t *testing.T) {
	r, state, from := newWithdrawConfigFixture(t, bridgeConfigTestChainCfg())
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{LimitsEnabled: true})
	setBridgeConfigForTest(t, state, "usdt", &rtypes.BridgeConfigApply{LimitsEnabled: true, MaxPerWindow1H: 100})

	height := blocksPerHour*3 + 7
	r.SetEnv(height, 0, 0)
	setBridgeWindowForTest(t, state, "usdt", bridgeWindowWithdraw, bridgeWindowBucket(height), 90)

	require.ErrorIs(t, r.checkWithdraw(from, "tx", rgb20Withdraw(20)), ErrBridgeWithdrawLimitExceeded)
	require.NoError(t, r.checkWithdraw(from, "tx", rgb20Withdraw(10)))

	// Crossing into the next hourly bucket resets the 1h window.
	r.SetEnv(height+blocksPerHour, 0, 0)
	require.NoError(t, r.checkWithdraw(from, "tx", rgb20Withdraw(100)))
}

func TestBridgeConfig_WithdrawWindow24h(t *testing.T) {
	r, state, from := newWithdrawConfigFixture(t, bridgeConfigTestChainCfg())
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{LimitsEnabled: true})
	setBridgeConfigForTest(t, state, "usdt", &rtypes.BridgeConfigApply{LimitsEnabled: true, MaxPerWindow24H: 100})

	height := blocksPerHour * 100
	r.SetEnv(height, 0, 0)
	bucket := bridgeWindowBucket(height)
	setBridgeWindowForTest(t, state, "usdt", bridgeWindowWithdraw, bucket, 40)
	setBridgeWindowForTest(t, state, "usdt", bridgeWindowWithdraw, bucket-1, 60)

	require.ErrorIs(t, r.checkWithdraw(from, "tx", rgb20Withdraw(1)), ErrBridgeWithdrawLimitExceeded)

	// The 24h window is rolling: the earlier bucket only drops out after 24 hours.
	r.SetEnv(height+blocksPerHour, 0, 0)
	require.ErrorIs(t, r.checkWithdraw(from, "tx", rgb20Withdraw(1)), ErrBridgeWithdrawLimitExceeded)
	r.SetEnv(height+24*blocksPerHour, 0, 0)
	require.NoError(t, r.checkWithdraw(from, "tx", rgb20Withdraw(1)))
}

// TestBridgeConfig_WindowFixedRingSlots covers the fixed 24-slot layout: buckets that are
// 24 apart share one key, the value records the bucket number so a stale slot reads as zero,
// and wrapping to a new day neither loses the current bucket nor resurrects an old one.
func TestBridgeConfig_WindowFixedRingSlots(t *testing.T) {
	r, state, from := newWithdrawConfigFixture(t, bridgeConfigTestChainCfg())
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{LimitsEnabled: true})
	setBridgeConfigForTest(t, state, "usdt", &rtypes.BridgeConfigApply{
		LimitsEnabled: true, MaxPerWindow1H: 100, MaxPerWindow24H: 100,
	})

	oldBucket := int64(100)
	newBucket := oldBucket + h24WindowBuckets
	require.Equal(t, formatBridgeWindowKey("usdt", bridgeWindowWithdraw, oldBucket),
		formatBridgeWindowKey("usdt", bridgeWindowWithdraw, newBucket),
		"buckets 24 apart share one fixed slot key")
	require.NotEqual(t, formatBridgeWindowKey("usdt", bridgeWindowWithdraw, oldBucket),
		formatBridgeWindowKey("usdt", bridgeWindowWithdraw, oldBucket+1),
		"adjacent buckets occupy distinct slots")

	// Seed the old bucket's slot; reading the new bucket in the reused slot must treat it as
	// stale (bucket mismatch) and return zero.
	setBridgeWindowForTest(t, state, "usdt", bridgeWindowWithdraw, oldBucket, 80)
	stale, err := r.loadBridgeWindowCounter("usdt", bridgeWindowWithdraw, newBucket)
	require.NoError(t, err)
	require.Zero(t, stale, "a slot written by an older bucket reads as zero")

	height := newBucket * blocksPerHour
	r.SetEnv(height, 0, 0)
	require.NoError(t, r.checkWithdraw(from, "tx", rgb20Withdraw(100)),
		"stale slot must not count against the new day's window")

	// Writing the current bucket into the reused slot updates its value and bucket tag.
	kv, err := r.bumpBridgeWindowCounter("usdt", bridgeWindowWithdraw, 100)
	require.NoError(t, err)
	require.NotNil(t, kv)
	applyStateKV(t, state, []*types.KeyValue{kv})
	got, err := r.loadBridgeWindowCounter("usdt", bridgeWindowWithdraw, newBucket)
	require.NoError(t, err)
	require.Equal(t, int64(100), got)
	require.ErrorIs(t, r.checkWithdraw(from, "tx", rgb20Withdraw(1)), ErrBridgeWithdrawLimitExceeded)

	// The old bucket no longer reads the overwritten slot either.
	oldVal, err := r.loadBridgeWindowCounter("usdt", bridgeWindowWithdraw, oldBucket)
	require.NoError(t, err)
	require.Zero(t, oldVal)

	// Crossing into the next hour resets the 1h bucket (different slot) even while 24h keeps it.
	setBridgeConfigForTest(t, state, "usdt", &rtypes.BridgeConfigApply{
		LimitsEnabled: true, MaxPerWindow1H: 100,
	})
	r.SetEnv(height+blocksPerHour, 0, 0)
	require.NoError(t, r.checkWithdraw(from, "tx", rgb20Withdraw(100)))
}

func TestBridgeConfig_DepositPauseAndMintLimit(t *testing.T) {
	cfg := bridgeConfigTestChainCfg()
	r, state, _ := newBridgeConfigTestExec(t, cfg)
	addr, _ := util.Genaddress()
	deposit := func(amount int64) *rtypes.DepositAsset {
		return &rtypes.DepositAsset{Amount: amount, DepositAddress: addr, AssetSymbol: "usdt"}
	}

	// No config: pause does not trigger.
	require.Error(t, r.checkDeposit("tx", deposit(1))) // stops later at proof validation
	require.NotErrorIs(t, r.checkDeposit("tx", deposit(1)), ErrBridgeDepositPaused)

	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{PauseDeposit: true})
	require.ErrorIs(t, r.checkDeposit("tx", deposit(1)), ErrBridgeDepositPaused)

	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{LimitsEnabled: true})
	setBridgeConfigForTest(t, state, "usdt", &rtypes.BridgeConfigApply{LimitsEnabled: true, MaxMintPerWindow: 100})
	height := blocksPerHour * 2
	r.SetEnv(height, 0, 0)
	setBridgeWindowForTest(t, state, "usdt", bridgeWindowMint, bridgeWindowBucket(height), 60)

	require.ErrorIs(t, r.checkDeposit("tx", deposit(50)), ErrBridgeMintLimitExceeded)
	// Within the limit the config lets it through; the dummy proof then fails later.
	require.NotErrorIs(t, r.checkDeposit("tx", deposit(40)), ErrBridgeMintLimitExceeded)

	// Pause wins over the mint limit.
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{LimitsEnabled: true, PauseDeposit: true})
	require.ErrorIs(t, r.checkDeposit("tx", deposit(50)), ErrBridgeDepositPaused)

	// A per-asset pause is honored as well.
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{LimitsEnabled: true})
	setBridgeConfigForTest(t, state, "usdt", &rtypes.BridgeConfigApply{LimitsEnabled: true, PauseDeposit: true})
	require.ErrorIs(t, r.checkDeposit("tx", deposit(50)), ErrBridgeDepositPaused)
}

func TestBridgeConfig_ExecDepositEnforcesConfig(t *testing.T) {
	r, state, _ := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{PauseDeposit: true})
	_, err := r.Exec_Deposit(&rtypes.DepositAsset{Amount: 1, AssetSymbol: "btc"}, signedTestTx("d0"), 0)
	require.ErrorIs(t, err, ErrBridgeDepositPaused)

	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{LimitsEnabled: true})
	setBridgeConfigForTest(t, state, "btc", &rtypes.BridgeConfigApply{LimitsEnabled: true, MaxMintPerWindow: 10})
	setBridgeWindowForTest(t, state, "btc", bridgeWindowMint, bridgeWindowBucket(0), 10)
	_, err = r.Exec_Deposit(&rtypes.DepositAsset{Amount: 1, AssetSymbol: "btc"}, signedTestTx("d1"), 0)
	require.ErrorIs(t, err, ErrBridgeMintLimitExceeded)
}

func TestBridgeConfig_ExecDepositTracksMintWindow(t *testing.T) {
	r, state, _ := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	setCrossChainInfoForTest(t, state, "btc", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision,
		newP2WSHDepositFixture(t, frozenVectorA).tssPub)
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{LimitsEnabled: true})
	setBridgeConfigForTest(t, state, "btc", &rtypes.BridgeConfigApply{LimitsEnabled: true, MaxMintPerWindow: 10_000})

	height := int64(1234)
	r.SetEnv(height, 0, 0)
	deposit := &rtypes.DepositAsset{
		Amount:         100,
		DepositAddress: testCommitAddr,
		AssetSymbol:    "btc",
	}
	installValidDepositProof(t, r, state, deposit, "bridge-mint-window", true)
	receipt, err := r.Exec_Deposit(deposit, signedTestTx("deposit"), 0)
	require.NoError(t, err)
	applyStateKV(t, state, receipt.GetKV())

	counter, err := r.loadBridgeWindowCounter("btc", bridgeWindowMint, bridgeWindowBucket(height))
	require.NoError(t, err)
	require.Equal(t, int64(100), counter)
}

func TestBridgeConfig_ExecWithdrawTracksWindow(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).Return(&types.ReplyString{Data: "testnet3"}, nil)
	setCrossChainInfoForTest(t, state, "BTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision,
		newP2WSHDepositFixture(t, frozenVectorA).tssPub)
	acc, err := r.newAccount("xBTC")
	require.NoError(t, err)
	_, err = acc.Mint(testCommitAddr, 1000)
	require.NoError(t, err)
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{LimitsEnabled: true})
	setBridgeConfigForTest(t, state, "BTC", &rtypes.BridgeConfigApply{LimitsEnabled: true, MaxPerWindow1H: 1000})

	height := int64(77)
	r.SetEnv(height, 0, 0)
	destAddr, _ := newTestnetWitnessAddr(t)
	withdraw := &rtypes.WithdrawAsset{
		Amount:          600,
		FeeRate:         10,
		DestinationAddr: destAddr,
		AssetSymbol:     "BTC",
	}
	receipt, err := r.Exec_Withdraw(withdraw, signedTestTx("withdraw"), 0)
	require.NoError(t, err)
	applyStateKV(t, state, receipt.GetKV())

	counter, err := r.loadBridgeWindowCounter("BTC", bridgeWindowWithdraw, bridgeWindowBucket(height))
	require.NoError(t, err)
	require.Equal(t, int64(600), counter)
}

func TestBridgeConfig_ExecWithdrawEnforcesWindow(t *testing.T) {
	// Exec must reject the second withdrawal packed into
	// the same block when the pair exceeds the window.
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).Return(&types.ReplyString{Data: "testnet3"}, nil)
	setCrossChainInfoForTest(t, state, "BTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision,
		newP2WSHDepositFixture(t, frozenVectorA).tssPub)
	acc, err := r.newAccount("xBTC")
	require.NoError(t, err)
	_, err = acc.Mint(testCommitAddr, 1000)
	require.NoError(t, err)
	setBridgeConfigForTest(t, state, "BTC", &rtypes.BridgeConfigApply{LimitsEnabled: true, MaxPerWindow1H: 700})
	r.SetEnv(10, 0, 0)

	destAddr, _ := newTestnetWitnessAddr(t)
	withdraw := func(amount int64) *rtypes.WithdrawAsset {
		return &rtypes.WithdrawAsset{
			Amount:          amount,
			FeeRate:         10,
			DestinationAddr: destAddr,
			AssetSymbol:     "BTC",
		}
	}
	first, err := r.Exec_Withdraw(withdraw(600), signedTestTx("withdraw-first"), 0)
	require.NoError(t, err)
	applyStateKV(t, state, first.GetKV())

	_, err = r.Exec_Withdraw(withdraw(600), signedTestTx("withdraw-second"), 1)
	require.ErrorIs(t, err, ErrBridgeWithdrawLimitExceeded)
}

func TestBridgeConfig_QueryDefaultsToUnlimited(t *testing.T) {
	r, _, _ := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	msg, err := r.Query_GetBridgeConfig(&types.ReqString{Data: "usdt"})
	require.NoError(t, err)
	cfg := msg.(*rtypes.BridgeConfigApply)
	require.Equal(t, "USDT", cfg.GetAssetSymbol())
	require.False(t, cfg.GetLimitsEnabled())
	require.False(t, cfg.GetPauseWithdraw())
}

// TestBridgeConfig_ActionDispatch proves the action names in the frozen oneof are wired to
// the Exec methods (DriverBase dispatches "Exec_" + oneof field name).
func TestBridgeConfig_ActionDispatch(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api.On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)

	apply := &rtypes.BridgeConfigApply{PauseWithdraw: true}
	applyTx, err := r.GetExecutorType().CreateTransaction(rtypes.NameBridgeConfigApplyAction, apply)
	require.NoError(t, err)
	applyTx.Sign(types.SECP256K1, testPriv)
	applyReceipt, err := r.Exec(applyTx, 0)
	require.NoError(t, err)
	require.Len(t, applyReceipt.GetKV(), 1)
	applyStateKV(t, state, applyReceipt.GetKV())
	setAutonomyApprovedItemForTest(t, state, "item", hex.EncodeToString(applyTx.Hash()))

	approve := &rtypes.BridgeConfigApprove{
		ApplyConfigId:  hex.EncodeToString(applyTx.Hash()),
		AutonomyItemId: "item",
	}
	approveTx, err := r.GetExecutorType().CreateTransaction(rtypes.NameBridgeConfigApproveAction, approve)
	require.NoError(t, err)
	approveTx.Sign(types.SECP256K1, testPriv)
	_, err = r.Exec(approveTx, 0)
	require.NoError(t, err)

	// CheckTx dispatch uses the same action names.
	badApply, err := r.GetExecutorType().CreateTransaction(rtypes.NameBridgeConfigApplyAction,
		&rtypes.BridgeConfigApply{MaxPerTx: 1})
	require.NoError(t, err)
	require.ErrorIs(t, r.CheckTx(badApply, 0), ErrInvalidBridgeConfig)
	badApprove, err := r.GetExecutorType().CreateTransaction(rtypes.NameBridgeConfigApproveAction,
		&rtypes.BridgeConfigApprove{})
	require.NoError(t, err)
	require.ErrorIs(t, r.CheckTx(badApprove, 0), ErrInvalidBridgeConfig)
}

// TestBridgeConfig_DepositExtraConfirmations pins the large-deposit confirmation rule: the
// extra depth applies only at or above the configured threshold, only to that asset, and
// nothing changes when no config exists.
func TestBridgeConfig_DepositExtraConfirmations(t *testing.T) {
	r, state, _ := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())

	extra, err := r.depositExtraConfirmations(&rtypes.DepositAsset{AssetSymbol: "BTC", Amount: 1_000_000})
	require.NoError(t, err)
	require.Zero(t, extra, "no config means no extra wait")

	setBridgeConfigForTest(t, state, formatSymbol("BTC"), &rtypes.BridgeConfigApply{
		AssetSymbol:                    "BTC",
		LargeDepositThreshold:          1_000_000,
		LargeDepositExtraConfirmations: 12,
	})

	below, err := r.depositExtraConfirmations(&rtypes.DepositAsset{AssetSymbol: "BTC", Amount: 999_999})
	require.NoError(t, err)
	require.Zero(t, below, "below the threshold uses the base confirmation count")

	at, err := r.depositExtraConfirmations(&rtypes.DepositAsset{AssetSymbol: "BTC", Amount: 1_000_000})
	require.NoError(t, err)
	require.Equal(t, int64(12), at, "at the threshold the extra depth applies")

	other, err := r.depositExtraConfirmations(&rtypes.DepositAsset{AssetSymbol: "RGB20_USDT", Amount: 1_000_000})
	require.NoError(t, err)
	require.Zero(t, other, "a different asset is unaffected")
}

// applyAndApproveBridgeConfig runs the two-step governance flow and applies the resulting
// receipt KVs, so the test observes what the chain would store.
func applyAndApproveBridgeConfig(t *testing.T, r *rgbx, state kvSetter,
	cfg *rtypes.BridgeConfigApply, label string) {
	t.Helper()
	applyTx := signedTestTx("apply-" + label)
	applyReceipt, err := r.Exec_BridgeConfigApply(cfg, applyTx, 0)
	require.NoError(t, err)
	applyStateKV(t, state, applyReceipt.GetKV())
	setAutonomyApprovedItemForTest(t, state, "item-"+label, hex.EncodeToString(applyTx.Hash()))

	approveReceipt, err := r.Exec_BridgeConfigApprove(&rtypes.BridgeConfigApprove{
		ApplyConfigId:  hex.EncodeToString(applyTx.Hash()),
		AutonomyItemId: "item-" + label,
	}, signedTestTx("approve-"+label), 0)
	require.NoError(t, err)
	applyStateKV(t, state, approveReceipt.GetKV())
}

// advancePastBridgeTimelock moves execution past the activation height of a scheduled
// loosening so the test can observe the promoted config.
func advancePastBridgeTimelock(r *rgbx) {
	r.SetEnv(r.GetHeight()+bridgeConfigTimelockBlocks+1, 0, 0)
}

func TestBridgeConfig_LooseningWaitsForTimelock(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api.On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)
	r.SetEnv(1000, 0, 0)
	// Start from an effective config that pauses withdrawals.
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{PauseWithdraw: true})

	// Unpausing is a loosening: approval stores a pending record, the pause stays in force.
	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{PauseWithdraw: false}, "unpause")
	effective, err := r.loadBridgeConfig("")
	require.NoError(t, err)
	require.True(t, effective.GetPauseWithdraw(), "an unpause must not take effect before the timelock")

	pending, err := r.loadBridgePendingConfig("")
	require.NoError(t, err)
	require.NotNil(t, pending)
	require.Equal(t, int64(1000)+bridgeConfigTimelockBlocks, pending.ActivationHeight)

	// At the activation height the scheduled config becomes effective without another tx.
	r.SetEnv(pending.ActivationHeight, 0, 0)
	effective, err = r.loadBridgeConfig("")
	require.NoError(t, err)
	require.False(t, effective.GetPauseWithdraw())
}

func TestBridgeConfig_TighteningAppliesImmediatelyAndCancelsPending(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api.On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)
	r.SetEnv(2000, 0, 0)
	setBridgeConfigForTest(t, state, "usdt", &rtypes.BridgeConfigApply{
		AssetSymbol: "usdt", LimitsEnabled: true, MaxPerTx: 100,
	})
	setCrossChainInfoForTest(t, state, "usdt", rtypes.CrossChainAssetRgb20, 6, []byte{0x02})

	// Schedule a loosening (raise the limit).
	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		AssetSymbol: "usdt", MaxPerTx: 500, Fields: []string{rtypes.BridgeConfigFieldMaxPerTx},
	}, "raise")
	require.NotNil(t, mustPending(t, r, "usdt"))

	// A later tightening takes effect immediately and removes the scheduled loosening.
	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		AssetSymbol: "usdt", PauseWithdraw: true, Fields: []string{rtypes.BridgeConfigFieldPauseWithdraw},
	}, "pause")
	effective, err := r.loadBridgeConfig("usdt")
	require.NoError(t, err)
	require.True(t, effective.GetPauseWithdraw())
	require.Equal(t, int64(100), effective.GetMaxPerTx(), "the scheduled raise was cancelled")
	require.Nil(t, mustPending(t, r, "usdt"))

	// Cancellation is stored as an explicit non-empty record (StateDB has no delete semantics).
	raw, err := r.readBridgePendingConfig("usdt")
	require.NoError(t, err)
	require.NotNil(t, raw)
	require.True(t, raw.Cancelled)

	// A cancelled loosening must not activate even after its original timelock height.
	r.SetEnv(2000+bridgeConfigTimelockBlocks+1, 0, 0)
	effective, err = r.loadBridgeConfig("usdt")
	require.NoError(t, err)
	require.Equal(t, int64(100), effective.GetMaxPerTx(), "cancelled loosening must never take effect")
	require.Nil(t, mustPending(t, r, "usdt"))

	// A later loosening can still schedule a fresh pending record that activates normally.
	baseHeight := r.GetHeight()
	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		AssetSymbol: "usdt", MaxPerTx: 700, Fields: []string{rtypes.BridgeConfigFieldMaxPerTx},
	}, "raise-again")
	pending := mustPending(t, r, "usdt")
	require.NotNil(t, pending)
	require.False(t, pending.Cancelled)
	require.Equal(t, baseHeight+bridgeConfigTimelockBlocks, pending.ActivationHeight)
	r.SetEnv(pending.ActivationHeight, 0, 0)
	effective, err = r.loadBridgeConfig("usdt")
	require.NoError(t, err)
	require.Equal(t, int64(700), effective.GetMaxPerTx())
}

func mustPending(t *testing.T, r *rgbx, symbol string) *bridgePendingConfig {
	t.Helper()
	pending, err := r.loadBridgePendingConfig(symbol)
	require.NoError(t, err)
	return pending
}

func TestBridgeConfig_PartialMaskOnlyTouchesListedFields(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api.On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)
	setCrossChainInfoForTest(t, state, "usdt", rtypes.CrossChainAssetRgb20, 6, []byte{0x02})

	setBridgeConfigForTest(t, state, "usdt", &rtypes.BridgeConfigApply{
		AssetSymbol:                   "usdt",
		LimitsEnabled:                 true,
		MaxPerTx:                      100,
		PauseDeposit:                  true,
		WithdrawMaxFeeRateSatPerVbyte: 50,
	})

	// The apply names maxPerTx only; its other payload values must not leak into the
	// effective config.
	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		AssetSymbol:   "usdt",
		MaxPerTx:      200,
		PauseWithdraw: true,
		Fields:        []string{rtypes.BridgeConfigFieldMaxPerTx},
	}, "mask")
	// Raising a limit is a loosening: it waits out the timelock before it is visible.
	advancePastBridgeTimelock(r)

	effective, err := r.loadBridgeConfig("usdt")
	require.NoError(t, err)
	require.Equal(t, int64(200), effective.GetMaxPerTx(), "listed field is updated")
	require.True(t, effective.GetLimitsEnabled(), "unlisted field keeps its on-chain value")
	require.True(t, effective.GetPauseDeposit(), "unlisted field keeps its on-chain value")
	require.False(t, effective.GetPauseWithdraw(), "an unlisted payload value is not applied")
	require.Equal(t, uint32(50), effective.GetWithdrawMaxFeeRateSatPerVbyte())
	require.Empty(t, effective.GetFields(), "the mask itself is never persisted")
}

func TestBridgeConfig_PartialMaskOnMissingBaseUsesZeroDefaults(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api.On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)
	setCrossChainInfoForTest(t, state, "usdt", rtypes.CrossChainAssetRgb20, 6, []byte{0x02})

	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		AssetSymbol:  "usdt",
		PauseDeposit: true,
		MaxPerTx:     999,
		Fields:       []string{rtypes.BridgeConfigFieldPauseDeposit},
	}, "first-mask")

	effective, err := r.loadBridgeConfig("usdt")
	require.NoError(t, err)
	require.True(t, effective.GetPauseDeposit())
	require.Zero(t, effective.GetMaxPerTx(), "unlisted fields default to zero on first apply")
}

func TestBridgeConfig_UnknownMaskFieldRejected(t *testing.T) {
	r, state, _ := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	setCrossChainInfoForTest(t, state, "usdt", rtypes.CrossChainAssetRgb20, 6, []byte{0x02})

	_, err := r.Exec_BridgeConfigApply(&rtypes.BridgeConfigApply{
		AssetSymbol: "usdt", Fields: []string{"notAField"},
	}, signedTestTx("unknown-field"), 0)
	require.ErrorIs(t, err, ErrInvalidBridgeConfig)

	// assetSymbol identifies the record and cannot be changed through a mask.
	_, err = r.Exec_BridgeConfigApply(&rtypes.BridgeConfigApply{
		AssetSymbol: "usdt", Fields: []string{"assetSymbol"},
	}, signedTestTx("mask-asset-symbol"), 0)
	require.ErrorIs(t, err, ErrInvalidBridgeConfig)

	// The same check runs in CheckTx.
	bad, txErr := r.GetExecutorType().CreateTransaction(rtypes.NameBridgeConfigApplyAction,
		&rtypes.BridgeConfigApply{AssetSymbol: "usdt", Fields: []string{"notAField"}})
	require.NoError(t, txErr)
	require.ErrorIs(t, r.CheckTx(bad, 0), ErrInvalidBridgeConfig)
}

func TestBridgeConfig_Rgb20WithdrawFeeValidation(t *testing.T) {
	r, state, _ := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	setCrossChainInfoForTest(t, state, "usdt", rtypes.CrossChainAssetRgb20, 6, []byte{0x02})
	setCrossChainInfoForTest(t, state, "btc", rtypes.CrossChainAssetBtc,
		rtypes.BTCChainPrecision, []byte{0x02})

	// fee = 0 is legal.
	_, err := r.Exec_BridgeConfigApply(&rtypes.BridgeConfigApply{
		AssetSymbol:      "usdt",
		Rgb20WithdrawFee: []*rtypes.Rgb20WithdrawFee{{Symbol: "usdt", FeeMinUnits: 0}},
	}, signedTestTx("fee-zero"), 0)
	require.NoError(t, err)

	// Negative fee is rejected.
	_, err = r.Exec_BridgeConfigApply(&rtypes.BridgeConfigApply{
		AssetSymbol:      "usdt",
		Rgb20WithdrawFee: []*rtypes.Rgb20WithdrawFee{{Symbol: "usdt", FeeMinUnits: -1}},
	}, signedTestTx("fee-negative"), 0)
	require.ErrorIs(t, err, ErrInvalidBridgeConfig)

	// Duplicate symbols are rejected after normalization.
	_, err = r.Exec_BridgeConfigApply(&rtypes.BridgeConfigApply{
		AssetSymbol: "usdt",
		Rgb20WithdrawFee: []*rtypes.Rgb20WithdrawFee{
			{Symbol: "usdt", FeeMinUnits: 1},
			{Symbol: "USDT", FeeMinUnits: 2},
		},
	}, signedTestTx("fee-duplicate"), 0)
	require.ErrorIs(t, err, ErrInvalidBridgeConfig)

	// Empty symbol is invalid.
	_, err = r.Exec_BridgeConfigApply(&rtypes.BridgeConfigApply{
		AssetSymbol:      "usdt",
		Rgb20WithdrawFee: []*rtypes.Rgb20WithdrawFee{{Symbol: "", FeeMinUnits: 1}},
	}, signedTestTx("fee-empty-symbol"), 0)
	require.ErrorIs(t, err, ErrInvalidAssetSymbol)

	// A registered BTC-kind asset is not allowed.
	_, err = r.Exec_BridgeConfigApply(&rtypes.BridgeConfigApply{
		AssetSymbol:      "usdt",
		Rgb20WithdrawFee: []*rtypes.Rgb20WithdrawFee{{Symbol: "btc", FeeMinUnits: 1}},
	}, signedTestTx("fee-btc"), 0)
	require.ErrorIs(t, err, ErrInvalidAssetKind)

	// An unregistered asset is rejected rather than assumed to be RGB20.
	_, err = r.Exec_BridgeConfigApply(&rtypes.BridgeConfigApply{
		AssetSymbol:      "usdt",
		Rgb20WithdrawFee: []*rtypes.Rgb20WithdrawFee{{Symbol: "unknown", FeeMinUnits: 1}},
	}, signedTestTx("fee-unknown"), 0)
	require.ErrorIs(t, err, ErrGetCrossChainInfo)
}

// The global record must not carry the RGB20 fee table: enforcement and the effective
// query only read per-asset fee tables.
func TestBridgeConfig_GlobalApplyRejectsRgb20WithdrawFee(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api.On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)
	setCrossChainInfoForTest(t, state, "usdt", rtypes.CrossChainAssetRgb20, 6, []byte{0x02})

	_, err := r.Exec_BridgeConfigApply(&rtypes.BridgeConfigApply{
		Rgb20WithdrawFee: []*rtypes.Rgb20WithdrawFee{{Symbol: "usdt", FeeMinUnits: 1}},
	}, signedTestTx("global-fee"), 0)
	require.ErrorIs(t, err, ErrInvalidBridgeConfig)

	// The asset record still accepts the fee table, and effective/query keep working.
	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		AssetSymbol:      "usdt",
		Rgb20WithdrawFee: []*rtypes.Rgb20WithdrawFee{{Symbol: "usdt", FeeMinUnits: 7}},
	}, "asset-fee")
	effective := queryEffectiveBridgeConfig(t, r, "usdt")
	require.Equal(t, int64(7), effective.GetWithdrawFeeMinUnits())
	require.Len(t, effective.GetConfig().GetRgb20WithdrawFee(), 1)
}

func TestBridgeConfig_FeeRelatedUpperBounds(t *testing.T) {
	r, _, _ := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())

	// The fee-rate cap uses the executor's existing hard bound (1000 sat/vB).
	_, err := r.Exec_BridgeConfigApply(&rtypes.BridgeConfigApply{
		WithdrawMaxFeeRateSatPerVbyte: uint32(maxBtcFeeRate) + 1,
	}, signedTestTx("rate-over"), 0)
	require.ErrorIs(t, err, ErrInvalidBridgeConfig)
	_, err = r.Exec_BridgeConfigApply(&rtypes.BridgeConfigApply{
		WithdrawMaxFeeRateSatPerVbyte: uint32(maxBtcFeeRate),
	}, signedTestTx("rate-max"), 0)
	require.NoError(t, err)

	// The conservative transaction size is bounded by maxRgb20WithdrawFeeLockVbytes.
	_, err = r.Exec_BridgeConfigApply(&rtypes.BridgeConfigApply{
		Rgb20WithdrawFeeLockVbytes: maxRgb20WithdrawFeeLockVbytes + 1,
	}, signedTestTx("vbytes-over"), 0)
	require.ErrorIs(t, err, ErrInvalidBridgeConfig)
	_, err = r.Exec_BridgeConfigApply(&rtypes.BridgeConfigApply{
		Rgb20WithdrawFeeLockVbytes: maxRgb20WithdrawFeeLockVbytes,
	}, signedTestTx("vbytes-max"), 0)
	require.NoError(t, err)
}

func TestBridgeConfig_QueryReturnsFeeFields(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api.On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)
	setCrossChainInfoForTest(t, state, "usdt", rtypes.CrossChainAssetRgb20, 6, []byte{0x02})
	setCrossChainInfoForTest(t, state, "other", rtypes.CrossChainAssetRgb20, 6, []byte{0x02})

	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		AssetSymbol:                   "usdt",
		WithdrawMaxFeeRateSatPerVbyte: 25,
		Rgb20WithdrawFeeLockVbytes:    500,
		Rgb20WithdrawFee: []*rtypes.Rgb20WithdrawFee{
			{Symbol: "usdt", FeeMinUnits: 100},
			{Symbol: "other", FeeMinUnits: 0},
		},
	}, "query")

	msg, err := r.Query_GetBridgeConfig(&types.ReqString{Data: "usdt"})
	require.NoError(t, err)
	cfg := msg.(*rtypes.BridgeConfigApply)
	require.Equal(t, uint32(25), cfg.GetWithdrawMaxFeeRateSatPerVbyte())
	require.Equal(t, uint32(500), cfg.GetRgb20WithdrawFeeLockVbytes())
	require.Len(t, cfg.GetRgb20WithdrawFee(), 2)
	require.Equal(t, "usdt", cfg.GetRgb20WithdrawFee()[0].GetSymbol())
	require.Equal(t, int64(100), cfg.GetRgb20WithdrawFee()[0].GetFeeMinUnits())
	require.Equal(t, "other", cfg.GetRgb20WithdrawFee()[1].GetSymbol())
	require.Zero(t, cfg.GetRgb20WithdrawFee()[1].GetFeeMinUnits())
}

func TestBridgeConfig_MaskReplacesFeeListWholesale(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api.On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)
	setCrossChainInfoForTest(t, state, "usdt", rtypes.CrossChainAssetRgb20, 6, []byte{0x02})
	setCrossChainInfoForTest(t, state, "other", rtypes.CrossChainAssetRgb20, 6, []byte{0x02})

	setBridgeConfigForTest(t, state, "usdt", &rtypes.BridgeConfigApply{
		AssetSymbol: "usdt",
		Rgb20WithdrawFee: []*rtypes.Rgb20WithdrawFee{
			{Symbol: "usdt", FeeMinUnits: 5},
			{Symbol: "other", FeeMinUnits: 7},
		},
	})

	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		AssetSymbol:      "usdt",
		Rgb20WithdrawFee: []*rtypes.Rgb20WithdrawFee{{Symbol: "usdt", FeeMinUnits: 9}},
		Fields:           []string{rtypes.BridgeConfigFieldRgb20WithdrawFee},
	}, "list-replace")
	// Dropping "other" from the list lowers the fees collected: a loosening.
	advancePastBridgeTimelock(r)

	effective, err := r.loadBridgeConfig("usdt")
	require.NoError(t, err)
	require.Len(t, effective.GetRgb20WithdrawFee(), 1, "the list is replaced, not merged")
	require.Equal(t, "usdt", effective.GetRgb20WithdrawFee()[0].GetSymbol())
	require.Equal(t, int64(9), effective.GetRgb20WithdrawFee()[0].GetFeeMinUnits())
}

// A config record is stored under the original symbol; a query for the mapped spelling that
// balances use (XBTC) must find it. When both records exist, the exact spelling wins.
func TestBridgeConfig_QueryAcceptsMappedSpelling(t *testing.T) {
	r, state, _ := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	setBridgeConfigForTest(t, state, "btc", &rtypes.BridgeConfigApply{AssetSymbol: "BTC", MaxPerTx: 123})

	for _, spelling := range []string{"BTC", "XBTC"} {
		msg, err := r.Query_GetBridgeConfig(&types.ReqString{Data: spelling})
		require.NoError(t, err, "symbol=%s", spelling)
		require.Equal(t, int64(123), msg.(*rtypes.BridgeConfigApply).GetMaxPerTx(), "symbol=%s", spelling)
	}

	setBridgeConfigForTest(t, state, "xbtc", &rtypes.BridgeConfigApply{AssetSymbol: "XBTC", MaxPerTx: 456})
	msg, err := r.Query_GetBridgeConfig(&types.ReqString{Data: "XBTC"})
	require.NoError(t, err)
	require.Equal(t, int64(456), msg.(*rtypes.BridgeConfigApply).GetMaxPerTx(),
		"an exact XBTC query must prefer the XBTC record")
	msg, err = r.Query_GetBridgeConfig(&types.ReqString{Data: "BTC"})
	require.NoError(t, err)
	require.Equal(t, int64(123), msg.(*rtypes.BridgeConfigApply).GetMaxPerTx(),
		"an exact BTC query must prefer the BTC record")
}

// A proposal made with the mapped spelling (XBTC) must be stored under the original symbol,
// so it is the same record as one made with BTC - not a parallel config under a second key.
func TestBridgeConfig_ApplyMappedSpellingTargetsOriginalRecord(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api.On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)
	r.SetEnv(100, 0, 0)
	setCrossChainInfoForTest(t, state, "btc", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision, []byte{0x02})

	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		AssetSymbol:   "XBTC",
		LimitsEnabled: true,
		MaxPerTx:      1000,
	}, "mapped-symbol")

	// Stored under the original symbol only.
	_, err := state.Get(formatBridgeConfigKey("BTC"))
	require.NoError(t, err, "config must be stored under the original symbol")
	_, err = state.Get(formatBridgeConfigKey("XBTC"))
	require.ErrorIs(t, err, types.ErrNotFound, "the mapped spelling must not create a second record")

	for _, spelling := range []string{"BTC", "XBTC"} {
		cfg, err := r.loadBridgeConfig(spelling)
		require.NoError(t, err, "symbol=%s", spelling)
		require.Equal(t, int64(1000), cfg.GetMaxPerTx(), "symbol=%s", spelling)
	}
}

// RGB20 fee entries are keyed by symbol inside the config. A fee proposed with the mapped
// spelling must be stored under the original symbol, otherwise the sidecar (which looks the
// fee up by the action's symbol) would never find it.
func TestBridgeConfig_ApplyMappedSymbolCanonicalizesFeeEntry(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api.On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)
	r.SetEnv(100, 0, 0)
	setCrossChainInfoForTest(t, state, "rgb20_usdt", rtypes.CrossChainAssetRgb20, 6, []byte{0x02})

	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		AssetSymbol:      "RGB20_USDT",
		Rgb20WithdrawFee: []*rtypes.Rgb20WithdrawFee{{Symbol: "XRGB20_USDT", FeeMinUnits: 1000}},
	}, "mapped-fee")

	effective, err := r.loadBridgeConfig("RGB20_USDT")
	require.NoError(t, err)
	require.Len(t, effective.GetRgb20WithdrawFee(), 1)
	require.Equal(t, "RGB20_USDT", effective.GetRgb20WithdrawFee()[0].GetSymbol())
}

// ---------------------------------------------------------------------------
// Alias spellings must not split consensus accounting.
// ---------------------------------------------------------------------------

// TestBridgeConfig_CheckWithdrawAlternateSpellingSharesCounter proves the CheckTx limit path
// treats the original (USDT) and mapped (XUSDT) spellings as one asset: both read the same
// rolling counter, so alternating spellings cannot reset the window.
func TestBridgeConfig_CheckWithdrawAlternateSpellingSharesCounter(t *testing.T) {
	r, state, from := newWithdrawConfigFixture(t, bridgeConfigTestChainCfg())
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{LimitsEnabled: true})
	setBridgeConfigForTest(t, state, "usdt", &rtypes.BridgeConfigApply{LimitsEnabled: true, MaxPerWindow1H: 100})

	height := blocksPerHour*2 + 5
	r.SetEnv(height, 0, 0)
	setBridgeWindowForTest(t, state, "USDT", bridgeWindowWithdraw, bridgeWindowBucket(height), 60)

	withdraw := func(symbol string, amount int64) *rtypes.WithdrawAsset {
		return &rtypes.WithdrawAsset{
			Amount:          amount,
			FeeRate:         0, // RGB20 提现不接受用户费率
			DestinationAddr: "rgb:utxob-test-invoice",
			AssetSymbol:     symbol,
		}
	}

	// 60 used + 40 = 100 (the exact limit) passes under the original spelling.
	require.NoError(t, r.checkWithdraw(from, "tx", withdraw("USDT", 40)))
	// The mapped spelling must see the same 60: 60 + 41 exceeds 100.
	require.ErrorIs(t, r.checkWithdraw(from, "tx", withdraw("XUSDT", 41)), ErrBridgeWithdrawLimitExceeded)
	require.NoError(t, r.checkWithdraw(from, "tx", withdraw("XUSDT", 40)))

	// An unknown symbol is still rejected at the action boundary.
	require.ErrorIs(t, r.checkWithdraw(from, "tx", withdraw("DOGE", 1)), ErrGetCrossChainInfo)
}

// TestBridgeConfig_ExecWithdrawAlternateSpellingSharesWindow runs both spellings through
// Exec_Withdraw and checks (a) the window counter, (b) the burn ledger operation id.
func TestBridgeConfig_ExecWithdrawAlternateSpellingSharesWindow(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).Return(&types.ReplyString{Data: "testnet3"}, nil)
	// Only the original spelling is registered.
	setCrossChainInfoForTest(t, state, "btc", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision,
		newP2WSHDepositFixture(t, frozenVectorA).tssPub)
	acc, err := r.newAccount("xbtc")
	require.NoError(t, err)
	_, err = acc.Mint(testCommitAddr, 5000)
	require.NoError(t, err)
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{LimitsEnabled: true})
	setBridgeConfigForTest(t, state, "BTC", &rtypes.BridgeConfigApply{LimitsEnabled: true, MaxPerWindow1H: 2000})

	height := int64(77)
	r.SetEnv(height, 0, 0)
	bucket := bridgeWindowBucket(height)
	destAddr, _ := newTestnetWitnessAddr(t)
	withdraw := func(symbol string, amount int64) *rtypes.WithdrawAsset {
		return &rtypes.WithdrawAsset{
			Amount:          amount,
			FeeRate:         10,
			DestinationAddr: destAddr,
			AssetSymbol:     symbol,
		}
	}

	txBtc := signedTestTx("withdraw-btc")
	receipt, err := r.Exec_Withdraw(withdraw("BTC", 600), txBtc, 0)
	require.NoError(t, err)
	applyStateKV(t, state, receipt.GetKV())

	txXbtc := signedTestTx("withdraw-xbtc")
	receipt, err = r.Exec_Withdraw(withdraw("XBTC", 550), txXbtc, 1)
	require.NoError(t, err)
	applyStateKV(t, state, receipt.GetKV())

	// One counter, keyed by the canonical symbol: 600 + 550.
	counter, err := r.loadBridgeWindowCounter("BTC", bridgeWindowWithdraw, bucket)
	require.NoError(t, err)
	require.Equal(t, int64(1150), counter)
	_, err = state.Get(formatBridgeWindowKey("XBTC", bridgeWindowWithdraw, bucket))
	require.ErrorIs(t, err, types.ErrNotFound)

	// Both burn records live under the canonical account symbol (XBTC), regardless of the
	// spelling the payer submitted.
	for _, tx := range []*types.Transaction{txBtc, txXbtc} {
		opID, err := rtypes.BurnOperationID(ensureCrossChainSymbol("BTC"), tx.Hash())
		require.NoError(t, err)
		rec := &rtypes.OperationRecord{}
		require.NoError(t, readDB(state, formatOperationRecordKey(opID), rec))
		require.Equal(t, "XBTC", rec.GetSymbol())
	}

	// An unknown symbol fails at Exec too (Exec must not rely on CheckTx normalizing).
	_, err = r.Exec_Withdraw(withdraw("DOGE", 1), signedTestTx("withdraw-doge"), 2)
	require.ErrorIs(t, err, ErrGetCrossChainInfo)
}

// TestBridgeConfig_DepositAlternateSpellingSharesMintWindow is the deposit counterpart: the
// mint window counter, the mint account and the mint operation id all use one spelling.
func TestBridgeConfig_DepositAlternateSpellingSharesMintWindow(t *testing.T) {
	r, state, _ := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	setCrossChainInfoForTest(t, state, "btc", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision,
		newP2WSHDepositFixture(t, frozenVectorA).tssPub)
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{LimitsEnabled: true})
	setBridgeConfigForTest(t, state, "BTC", &rtypes.BridgeConfigApply{LimitsEnabled: true, MaxMintPerWindow: 10_000})

	height := int64(1234)
	r.SetEnv(height, 0, 0)
	bucket := bridgeWindowBucket(height)
	deposit := func(symbol, seed string, amount int64) (*rtypes.DepositAsset, *types.Transaction) {
		dep := &rtypes.DepositAsset{
			Amount:         amount,
			DepositAddress: testCommitAddr,
			AssetSymbol:    symbol,
		}
		installValidDepositProof(t, r, state, dep, seed, symbol != "DOGE")
		return dep, signedTestTx(seed)
	}

	btcDeposit, btcTx := deposit("BTC", "deposit-btc", 300)
	receipt, err := r.Exec_Deposit(btcDeposit, btcTx, 0)
	require.NoError(t, err)
	applyStateKV(t, state, receipt.GetKV())

	xbtcDeposit, xbtcTx := deposit("XBTC", "deposit-xbtc", 200)
	receipt, err = r.Exec_Deposit(xbtcDeposit, xbtcTx, 1)
	require.NoError(t, err)
	applyStateKV(t, state, receipt.GetKV())

	counter, err := r.loadBridgeWindowCounter("BTC", bridgeWindowMint, bucket)
	require.NoError(t, err)
	require.Equal(t, int64(500), counter)
	_, err = state.Get(formatBridgeWindowKey("XBTC", bridgeWindowMint, bucket))
	require.ErrorIs(t, err, types.ErrNotFound)

	acc, err := r.newAccount("xbtc")
	require.NoError(t, err)
	require.Equal(t, int64(500), acc.LoadAccount(testCommitAddr).GetBalance())

	for _, d := range []*rtypes.DepositAsset{btcDeposit, xbtcDeposit} {
		txID, err := parseBtcTxIDStrict("unused", d.GetTxProof().GetTxData())
		require.NoError(t, err)
		opID, err := rtypes.MintOperationID(ensureCrossChainSymbol("BTC"), txID, testCommitAddr, d.GetAmount())
		require.NoError(t, err)
		rec := &rtypes.OperationRecord{}
		require.NoError(t, readDB(state, formatOperationRecordKey(opID), rec))
		require.Equal(t, "XBTC", rec.GetSymbol())
	}

	// CheckTx mint limits see the same counter for the other spelling (the limit check runs
	// before proof validation, so a dummy proof is enough to reach it).
	setBridgeConfigForTest(t, state, "BTC", &rtypes.BridgeConfigApply{LimitsEnabled: true, MaxMintPerWindow: 600})
	err = r.checkDeposit("tx", &rtypes.DepositAsset{
		Amount: 101, DepositAddress: testCommitAddr, AssetSymbol: "XBTC",
	})
	require.ErrorIs(t, err, ErrBridgeMintLimitExceeded)

	// Unknown symbol is still rejected.
	dogeDeposit := &rtypes.DepositAsset{
		Amount: 1, DepositAddress: testCommitAddr, AssetSymbol: "DOGE",
	}
	installValidDepositProof(t, r, state, dogeDeposit, "deposit-doge", false)
	_, err = r.Exec_Deposit(dogeDeposit, signedTestTx("deposit-doge"), 2)
	require.ErrorIs(t, err, ErrGetCrossChainInfo)
}

// TestBridgeConfig_WindowCrossHourKeeps24hAndWrapReusesSlot covers two boundary properties of
// the fixed-slot layout: crossing an hour resets 1h but 24h still counts the previous bucket,
// and a full 24h wrap reuses the old slot while ignoring its stale bucket tag.
func TestBridgeConfig_WindowCrossHourKeeps24hAndWrapReusesSlot(t *testing.T) {
	r, state, from := newWithdrawConfigFixture(t, bridgeConfigTestChainCfg())
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{LimitsEnabled: true})
	setBridgeConfigForTest(t, state, "usdt", &rtypes.BridgeConfigApply{
		LimitsEnabled: true, MaxPerWindow1H: 100, MaxPerWindow24H: 100,
	})

	bucket := int64(50)
	height := bucket * blocksPerHour
	setBridgeWindowForTest(t, state, "usdt", bridgeWindowWithdraw, bucket, 60)
	r.SetEnv(height, 0, 0)
	require.ErrorIs(t, r.checkWithdraw(from, "tx", rgb20Withdraw(41)), ErrBridgeWithdrawLimitExceeded)
	require.NoError(t, r.checkWithdraw(from, "tx", rgb20Withdraw(40)),
		"1h and 24h both see 60 used, 60+40 = 100 is within limit")

	// Next hour: the 1h bucket is fresh, but the 24h window still includes the previous bucket.
	r.SetEnv(height+blocksPerHour, 0, 0)
	require.NoError(t, r.checkWithdraw(from, "tx", rgb20Withdraw(40)))
	require.ErrorIs(t, r.checkWithdraw(from, "tx", rgb20Withdraw(41)), ErrBridgeWithdrawLimitExceeded)

	// 24h wrap: bucket+24 reuses bucket's slot. The stored bucket tag mismatches, so the old
	// value reads as zero and the new day's window starts empty.
	wrapBucket := bucket + h24WindowBuckets
	require.Equal(t, formatBridgeWindowKey("usdt", bridgeWindowWithdraw, bucket),
		formatBridgeWindowKey("usdt", bridgeWindowWithdraw, wrapBucket))
	r.SetEnv(wrapBucket*blocksPerHour, 0, 0)
	stale, err := r.loadBridgeWindowCounter("usdt", bridgeWindowWithdraw, wrapBucket)
	require.NoError(t, err)
	require.Zero(t, stale, "old bucket value must be ignored after slot reuse")
	require.NoError(t, r.checkWithdraw(from, "tx", rgb20Withdraw(100)))

	kv, err := r.bumpBridgeWindowCounter("usdt", bridgeWindowWithdraw, 100)
	require.NoError(t, err)
	applyStateKV(t, state, []*types.KeyValue{kv})
	newVal, err := r.loadBridgeWindowCounter("usdt", bridgeWindowWithdraw, wrapBucket)
	require.NoError(t, err)
	require.Equal(t, int64(100), newVal)
	oldVal, err := r.loadBridgeWindowCounter("usdt", bridgeWindowWithdraw, bucket)
	require.NoError(t, err)
	require.Zero(t, oldVal, "the reused slot no longer belongs to the old bucket")
	require.ErrorIs(t, r.checkWithdraw(from, "tx", rgb20Withdraw(1)), ErrBridgeWithdrawLimitExceeded)
}

// TestBridgeConfig_WindowNegativeBucket pins negative bucket handling: slots normalize to
// non-negative indices, bridgeWindowBucket clamps negative heights to zero, and negative
// buckets read as empty (never matched against a slot).
func TestBridgeConfig_WindowNegativeBucket(t *testing.T) {
	require.Equal(t, int64(23), bridgeWindowSlot(-1))
	require.Equal(t, int64(23), bridgeWindowSlot(-25))
	require.Equal(t, int64(0), bridgeWindowSlot(-24))
	require.Equal(t, int64(0), bridgeWindowBucket(-1))

	r, state, from := newWithdrawConfigFixture(t, bridgeConfigTestChainCfg())
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{LimitsEnabled: true})
	setBridgeConfigForTest(t, state, "usdt", &rtypes.BridgeConfigApply{LimitsEnabled: true, MaxPerWindow24H: 100})
	require.Equal(t, formatBridgeWindowKey("usdt", bridgeWindowWithdraw, -1),
		formatBridgeWindowKey("usdt", bridgeWindowWithdraw, 23))

	// Seed the slot of bucket -1 with an explicit negative bucket tag; loading it directly or
	// as part of the 24h window at bucket 0 must return zero.
	require.NoError(t, state.Set(formatBridgeWindowKey("usdt", bridgeWindowWithdraw, -1),
		types.Encode(&bridgeWindowCounter{Bucket: -1, Amount: 80})))
	got, err := r.loadBridgeWindowCounter("usdt", bridgeWindowWithdraw, -1)
	require.NoError(t, err)
	require.Zero(t, got)
	r.SetEnv(-1, 0, 0)
	require.Equal(t, int64(0), bridgeWindowBucket(r.GetHeight()))
	r.SetEnv(0, 0, 0)
	require.NoError(t, r.checkWithdraw(from, "tx", rgb20Withdraw(100)),
		"negative buckets must not contribute to the rolling window")
}

// TestBridgeConfig_GlobalPendingCancelAndReschedule covers the global (symbol="") record for
// explicit pending cancellation and a subsequent fresh loosening.
func TestBridgeConfig_GlobalPendingCancelAndReschedule(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api.On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)
	r.SetEnv(5000, 0, 0)
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{PauseWithdraw: true})

	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{PauseWithdraw: false}, "global-unpause")
	pending := mustPending(t, r, "")
	require.NotNil(t, pending)
	require.Equal(t, int64(5000)+bridgeConfigTimelockBlocks, pending.ActivationHeight)

	// A tightening approval explicitly cancels the global pending loosening.
	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{PauseWithdraw: true}, "global-repause")
	raw, err := r.readBridgePendingConfig("")
	require.NoError(t, err)
	require.NotNil(t, raw)
	require.True(t, raw.Cancelled)
	require.Nil(t, mustPending(t, r, ""))

	// Past the original activation height the cancelled loosening never takes effect.
	r.SetEnv(5000+bridgeConfigTimelockBlocks+1, 0, 0)
	effective, err := r.loadBridgeConfig("")
	require.NoError(t, err)
	require.True(t, effective.GetPauseWithdraw(), "cancelled global loosening must not activate")

	// A new loosening can be scheduled and activates at its own height.
	baseHeight := r.GetHeight()
	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{PauseWithdraw: false}, "global-unpause-2")
	pending = mustPending(t, r, "")
	require.NotNil(t, pending)
	require.False(t, pending.Cancelled)
	require.Equal(t, baseHeight+bridgeConfigTimelockBlocks, pending.ActivationHeight)
	r.SetEnv(pending.ActivationHeight, 0, 0)
	effective, err = r.loadBridgeConfig("")
	require.NoError(t, err)
	require.False(t, effective.GetPauseWithdraw())
}

// TestBridgeConfig_ActivatedPendingMaterializedBeforeNewPending covers an activated loosening
// that is replaced by a new pending record and then superseded by a tightening approval: the
// activated values must be written to the effective key so they survive the pending rewrite.
func TestBridgeConfig_ActivatedPendingMaterializedBeforeNewPending(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api.On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)
	setCrossChainInfoForTest(t, state, "usdt", rtypes.CrossChainAssetRgb20, 6, []byte{0x02})
	r.SetEnv(1000, 0, 0)
	setBridgeConfigForTest(t, state, "usdt", &rtypes.BridgeConfigApply{
		AssetSymbol:                   "usdt",
		LimitsEnabled:                 true,
		MaxPerTx:                      100,
		PauseDeposit:                  true,
		WithdrawMaxFeeRateSatPerVbyte: 50,
	})

	// P1 loosens the per-tx limit and waits out its timelock.
	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		AssetSymbol: "usdt", MaxPerTx: 500, Fields: []string{rtypes.BridgeConfigFieldMaxPerTx},
	}, "p1")
	p1 := mustPending(t, r, "usdt")
	require.NotNil(t, p1)

	// At its activation height P1 is effective through the pending slot only.
	r.SetEnv(p1.ActivationHeight, 0, 0)
	effective, err := r.loadBridgeConfig("usdt")
	require.NoError(t, err)
	require.Equal(t, int64(500), effective.GetMaxPerTx())

	// P2 loosens the fee-rate cap while P1 is activated. Approving it must materialize P1
	// into the effective key and schedule P2 on top.
	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		AssetSymbol: "usdt", WithdrawMaxFeeRateSatPerVbyte: 80,
		Fields: []string{rtypes.BridgeConfigFieldWithdrawMaxFeeRateSatPerVbyte},
	}, "p2")
	p2 := mustPending(t, r, "usdt")
	require.NotNil(t, p2)
	require.False(t, p2.Cancelled)

	stored, err := r.loadBridgeConfigRecord("usdt")
	require.NoError(t, err)
	require.Equal(t, int64(500), stored.GetMaxPerTx(), "activated P1 must be materialized into the effective key")
	effective, err = r.loadBridgeConfig("usdt")
	require.NoError(t, err)
	require.Equal(t, int64(500), effective.GetMaxPerTx(), "P1 remains visible while P2 waits out its timelock")
	require.Equal(t, uint32(50), effective.GetWithdrawMaxFeeRateSatPerVbyte(), "P2 is not effective before activation")
	require.True(t, effective.GetPauseDeposit())

	// P3 tightening cancels P2 and applies immediately; the activated P1 values survive the
	// pending cancellation.
	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		AssetSymbol: "usdt", PauseWithdraw: true, Fields: []string{rtypes.BridgeConfigFieldPauseWithdraw},
	}, "p3")
	require.Nil(t, mustPending(t, r, "usdt"))
	effective, err = r.loadBridgeConfig("usdt")
	require.NoError(t, err)
	require.True(t, effective.GetPauseWithdraw())
	require.Equal(t, int64(500), effective.GetMaxPerTx(), "P1 must not be dropped by the tightening cancellation")
	require.Equal(t, uint32(50), effective.GetWithdrawMaxFeeRateSatPerVbyte(), "cancelled P2 must not apply")
	require.True(t, effective.GetPauseDeposit())
}

// TestBridgeConfig_PendingDuringTimelockNotLost covers a second loosening approved while an
// earlier loosening is still inside its timelock: the earlier fields must be composed into the
// replacement pending record instead of disappearing with it.
func TestBridgeConfig_PendingDuringTimelockNotLost(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api.On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)
	setCrossChainInfoForTest(t, state, "usdt", rtypes.CrossChainAssetRgb20, 6, []byte{0x02})
	r.SetEnv(2000, 0, 0)
	setBridgeConfigForTest(t, state, "usdt", &rtypes.BridgeConfigApply{
		AssetSymbol:                   "usdt",
		LimitsEnabled:                 true,
		MaxPerTx:                      100,
		MaxPerWindow1H:                1000,
		PauseDeposit:                  true,
		WithdrawMaxFeeRateSatPerVbyte: 50,
	})

	// P1 loosens the per-tx limit and waits out its timelock.
	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		AssetSymbol: "usdt", MaxPerTx: 500, Fields: []string{rtypes.BridgeConfigFieldMaxPerTx},
	}, "p1")
	p1 := mustPending(t, r, "usdt")
	require.NotNil(t, p1)

	// P2 loosens another field during P1's timelock: it replaces the pending slot but must
	// retain P1's field.
	r.SetEnv(3000, 0, 0)
	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		AssetSymbol: "usdt", WithdrawMaxFeeRateSatPerVbyte: 80,
		Fields: []string{rtypes.BridgeConfigFieldWithdrawMaxFeeRateSatPerVbyte},
	}, "p2")
	p2 := mustPending(t, r, "usdt")
	require.NotNil(t, p2)
	require.Equal(t, int64(3000)+bridgeConfigTimelockBlocks, p2.ActivationHeight)

	// Before activation the effective config is still the original one.
	effective, err := r.loadBridgeConfig("usdt")
	require.NoError(t, err)
	require.Equal(t, int64(100), effective.GetMaxPerTx())
	require.Equal(t, uint32(50), effective.GetWithdrawMaxFeeRateSatPerVbyte())

	// A third loosening on another field replaces the pending slot again; P1 and P2 fields
	// must both still be composed into it.
	r.SetEnv(3500, 0, 0)
	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		AssetSymbol: "usdt", MaxPerWindow1H: 2000, Fields: []string{rtypes.BridgeConfigFieldMaxPerWindow1H},
	}, "p3")
	p3 := mustPending(t, r, "usdt")
	require.NotNil(t, p3)

	// Once the pending record activates, every relaxed field is present and earlier loosening
	// fields were not lost.
	r.SetEnv(p3.ActivationHeight, 0, 0)
	effective, err = r.loadBridgeConfig("usdt")
	require.NoError(t, err)
	require.Equal(t, int64(500), effective.GetMaxPerTx(), "P1 must survive P2/P3 pending replacement")
	require.Equal(t, uint32(80), effective.GetWithdrawMaxFeeRateSatPerVbyte(), "P2 must survive P3 pending replacement")
	require.Equal(t, int64(2000), effective.GetMaxPerWindow1H())
	require.True(t, effective.GetPauseDeposit())
}

// TestBridgeConfig_FirstAssetCreatedUnderGlobalInheritsEffective covers timelock
// classification against the merged effective config: a first asset record whose value is
// looser than the global value it inherits must wait out the timelock.
func TestBridgeConfig_FirstAssetCreatedUnderGlobalInheritsEffective(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api.On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)
	setCrossChainInfoForTest(t, state, "usdt", rtypes.CrossChainAssetRgb20, 6, []byte{0x02})
	r.SetEnv(1000, 0, 0)
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{
		LimitsEnabled:                 true,
		WithdrawMaxFeeRateSatPerVbyte: 50,
	})

	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		AssetSymbol:                   "usdt",
		WithdrawMaxFeeRateSatPerVbyte: 1000,
		Fields:                        []string{rtypes.BridgeConfigFieldWithdrawMaxFeeRateSatPerVbyte},
	}, "first-asset-looser")
	pending := mustPending(t, r, "usdt")
	require.NotNil(t, pending, "50 -> 1000 is a loosening and must be timelocked")
	require.Equal(t, int64(1000)+bridgeConfigTimelockBlocks, pending.ActivationHeight)
	effective, err := r.effectiveBridgeConfig("usdt")
	require.NoError(t, err)
	require.Equal(t, uint32(50), effective.GetWithdrawMaxFeeRateSatPerVbyte())

	r.SetEnv(pending.ActivationHeight, 0, 0)
	effective, err = r.effectiveBridgeConfig("usdt")
	require.NoError(t, err)
	require.Equal(t, uint32(1000), effective.GetWithdrawMaxFeeRateSatPerVbyte())
}

// TestBridgeConfig_ZeroAssetFieldInheritingGlobalIsLoosening covers an asset field left at
// 0 (inheriting the global value): raising it above the inherited global value loosens the
// effective config and must wait out the timelock.
func TestBridgeConfig_ZeroAssetFieldInheritingGlobalIsLoosening(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api.On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)
	setCrossChainInfoForTest(t, state, "usdt", rtypes.CrossChainAssetRgb20, 6, []byte{0x02})
	r.SetEnv(2000, 0, 0)
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{
		LimitsEnabled:                 true,
		WithdrawMaxFeeRateSatPerVbyte: 50,
	})
	setBridgeConfigForTest(t, state, "usdt", &rtypes.BridgeConfigApply{
		AssetSymbol:   "usdt",
		LimitsEnabled: true,
	})

	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		AssetSymbol:                   "usdt",
		WithdrawMaxFeeRateSatPerVbyte: 200,
		Fields:                        []string{rtypes.BridgeConfigFieldWithdrawMaxFeeRateSatPerVbyte},
	}, "zero-field-looser")
	pending := mustPending(t, r, "usdt")
	require.NotNil(t, pending, "inherited 50 -> 200 is a loosening and must be timelocked")
	effective, err := r.effectiveBridgeConfig("usdt")
	require.NoError(t, err)
	require.Equal(t, uint32(50), effective.GetWithdrawMaxFeeRateSatPerVbyte())
	r.SetEnv(pending.ActivationHeight, 0, 0)
	effective, err = r.effectiveBridgeConfig("usdt")
	require.NoError(t, err)
	require.Equal(t, uint32(200), effective.GetWithdrawMaxFeeRateSatPerVbyte())

	// A tightening value (inherited 200 -> 20) still applies immediately.
	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		AssetSymbol:                   "usdt",
		WithdrawMaxFeeRateSatPerVbyte: 20,
		Fields:                        []string{rtypes.BridgeConfigFieldWithdrawMaxFeeRateSatPerVbyte},
	}, "zero-field-tighter")
	require.Nil(t, mustPending(t, r, "usdt"))
	effective, err = r.effectiveBridgeConfig("usdt")
	require.NoError(t, err)
	require.Equal(t, uint32(20), effective.GetWithdrawMaxFeeRateSatPerVbyte())
}

// TestBridgeConfig_MaskedFirstGlobalApplyKeepsLimitsEnabled covers a masked first global
// apply that names only pauseDeposit: limitsEnabled must default to true so the global
// master switch does not silently disable an existing asset's numeric limits.
func TestBridgeConfig_MaskedFirstGlobalApplyKeepsLimitsEnabled(t *testing.T) {
	r, state, from := newWithdrawConfigFixture(t, bridgeConfigTestChainCfg())
	r.GetAPI().(*mocks.QueueProtocolAPI).On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)
	setBridgeConfigForTest(t, state, "usdt", &rtypes.BridgeConfigApply{
		AssetSymbol:   "usdt",
		LimitsEnabled: true,
		MaxPerTx:      10,
	})

	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		PauseDeposit: true,
		Fields:       []string{rtypes.BridgeConfigFieldPauseDeposit},
	}, "global-pause-only")

	global, err := r.loadBridgeConfig("")
	require.NoError(t, err)
	require.NotNil(t, global)
	require.True(t, global.GetPauseDeposit())
	require.True(t, global.GetLimitsEnabled(), "unlisted limitsEnabled defaults on for a masked first record")
	asset, err := r.loadBridgeConfig("usdt")
	require.NoError(t, err)
	require.True(t, numericLimitsEnabled(global, asset))

	// The existing asset limit is still enforced after the global record appears.
	require.ErrorIs(t, r.checkWithdraw(from, "tx", rgb20Withdraw(100)), ErrBridgeWithdrawLimitExceeded)
	require.NoError(t, r.checkWithdraw(from, "tx", rgb20Withdraw(10)))
}

// TestBridgeConfig_FirstGlobalExplicitLimitsOffIsTimelocked covers an explicit
// limitsEnabled=false on the first global record: it would loosen every asset whose limits
// are on, so it must not apply immediately.
func TestBridgeConfig_FirstGlobalExplicitLimitsOffIsTimelocked(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api.On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)
	setCrossChainInfoForTest(t, state, "usdt", rtypes.CrossChainAssetRgb20, 6, []byte{0x02})
	r.SetEnv(1000, 0, 0)

	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		LimitsEnabled: false,
		Fields:        []string{rtypes.BridgeConfigFieldLimitsEnabled},
	}, "global-limits-off")
	pending := mustPending(t, r, "")
	require.NotNil(t, pending, "turning off the master limits switch loosens existing assets")
	global, err := r.loadBridgeConfig("")
	require.NoError(t, err)
	require.Nil(t, global, "not effective before the timelock")

	r.SetEnv(pending.ActivationHeight, 0, 0)
	global, err = r.loadBridgeConfig("")
	require.NoError(t, err)
	require.NotNil(t, global)
	require.False(t, global.GetLimitsEnabled())
}

func TestBridgeConfig_FirstFullSnapshotRecordKeepsLimitsEnabled(t *testing.T) {
	r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api.On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)
	setCrossChainInfoForTest(t, state, "usdt", rtypes.CrossChainAssetRgb20, 6, []byte{0x02})

	// First asset record created by a full snapshot (no mask) with limitsEnabled omitted:
	// defaults on instead of silently disabling the maxPerTx it sets.
	applyAndApproveBridgeConfig(t, r, state, &rtypes.BridgeConfigApply{
		AssetSymbol: "usdt", MaxPerTx: 1_000_000,
	}, "full-first")
	effective, err := r.loadBridgeConfig("usdt")
	require.NoError(t, err)
	require.True(t, effective.GetLimitsEnabled())
	require.Equal(t, int64(1_000_000), effective.GetMaxPerTx())

	// Global first record via full snapshot also defaults on.
	r2, state2, api2 := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	api2.On("QueryChain", mock.Anything).Return(&types.ReplyString{}, nil)
	applyAndApproveBridgeConfig(t, r2, state2, &rtypes.BridgeConfigApply{
		PauseDeposit: true,
	}, "full-global-first")
	global, err := r2.loadBridgeConfig("")
	require.NoError(t, err)
	require.True(t, global.GetLimitsEnabled())
	require.True(t, global.GetPauseDeposit())
}
