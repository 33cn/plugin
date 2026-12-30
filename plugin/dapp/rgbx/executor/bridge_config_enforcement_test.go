package executor

import (
	"testing"

	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Test_checkWithdraw_rgb20AmountMustExceedFee covers S1: the chain rejects an RGB20 withdrawal
// whose locked amount does not exceed the governance-configured fixed fee.
func Test_checkWithdraw_rgb20AmountMustExceedFee(t *testing.T) {
	r := newRgbx().(*rgbx)
	dir, state, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(testCfg)
	r.SetAPI(api)
	r.SetStateDB(state)
	setBtcNetNameForTest(t, state, "testnet3")

	setCrossChainInfoForTest(t, state, rtypes.RGB20USDTSymbol, rtypes.CrossChainAssetRgb20,
		rtypes.MaxPrecision, nil)
	setBridgeConfigForTest(t, state, formatSymbol(rtypes.RGB20USDTSymbol), &rtypes.BridgeConfigApply{
		AssetSymbol: rtypes.RGB20USDTSymbol,
		Rgb20WithdrawFee: []*rtypes.Rgb20WithdrawFee{
			{Symbol: rtypes.RGB20USDTSymbol, FeeMinUnits: 100},
		},
	})
	userAddr, _ := util.Genaddress()
	acc, err := r.newAccount(ensureCrossChainSymbol(rtypes.RGB20USDTSymbol))
	require.NoError(t, err)
	rec, err := acc.Mint(userAddr, 1000)
	require.NoError(t, err)
	applyStateKV(t, state, rec.KV)

	req := func(amount int64) *rtypes.WithdrawAsset {
		return &rtypes.WithdrawAsset{
			Amount: amount, DestinationAddr: "rgb:invoice", AssetSymbol: rtypes.RGB20USDTSymbol,
		}
	}
	require.Equal(t, ErrInvalidWithdrawAmount, r.checkWithdraw(userAddr, "tx", req(100)))
	require.NoError(t, r.checkWithdraw(userAddr, "tx", req(101)))
}

// Test_checkWithdraw_governanceFeeRateCap covers S1: the governance-set
// withdrawMaxFeeRateSatPerVbyte bounds the BTC withdrawal fee rate on chain.
func Test_checkWithdraw_governanceFeeRateCap(t *testing.T) {
	r := newRgbx().(*rgbx)
	dir, state, _ := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(testCfg)
	api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).
		Return(&types.ReplyString{Data: "testnet3"}, nil)
	r.SetAPI(api)
	r.SetStateDB(state)
	setBtcNetNameForTest(t, state, "testnet3")

	user := newP2WSHDepositFixture(t, frozenVectorA)
	setCrossChainInfoForTest(t, state, "BTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision, user.tssPub)
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{
		WithdrawMaxFeeRateSatPerVbyte: 20,
	})
	userAddr, _ := util.Genaddress()
	destAddr, _ := newTestnetWitnessAddr(t)
	acc, err := r.newAccount(ensureCrossChainSymbol("BTC"))
	require.NoError(t, err)
	rec, err := acc.Mint(userAddr, 10_000)
	require.NoError(t, err)
	applyStateKV(t, state, rec.KV)

	req := func(rate int64) *rtypes.WithdrawAsset {
		return &rtypes.WithdrawAsset{
			Amount: 1_000, FeeRate: rate, DestinationAddr: destAddr, AssetSymbol: "BTC",
		}
	}
	require.Equal(t, ErrInvalidWithdrawFeeRate, r.checkWithdraw(userAddr, "tx", req(21)))
	require.NoError(t, r.checkWithdraw(userAddr, "tx", req(20)))
}

// TestExecWithdraw_Rgb20FeeRules 直接调 Exec_Withdraw（绕过 CheckTx）：执行期按有效治理
// 配置复验 RGB20 提现金额规则 —— amount >= 1、amount > fee；fee=0 时按 1 个最小单位正常锁定。
func TestExecWithdraw_Rgb20FeeRules(t *testing.T) {
	execWithdraw := func(t *testing.T, fee, amount int64) error {
		t.Helper()
		r := newRgbx().(*rgbx)
		dir, state, _ := util.CreateTestDB()
		t.Cleanup(func() { util.CloseTestDB(dir, state) })
		api := &mocks.QueueProtocolAPI{}
		api.On("GetConfig").Return(testCfg)
		r.SetAPI(api)
		r.SetStateDB(state)
		setBtcNetNameForTest(t, state, "testnet3")

		setCrossChainInfoForTest(t, state, rtypes.RGB20USDTSymbol, rtypes.CrossChainAssetRgb20,
			rtypes.MaxPrecision, nil)
		if fee > 0 {
			setBridgeConfigForTest(t, state, formatSymbol(rtypes.RGB20USDTSymbol), &rtypes.BridgeConfigApply{
				AssetSymbol: rtypes.RGB20USDTSymbol,
				Rgb20WithdrawFee: []*rtypes.Rgb20WithdrawFee{
					{Symbol: rtypes.RGB20USDTSymbol, FeeMinUnits: fee},
				},
			})
		}
		acc, err := r.newAccount(ensureCrossChainSymbol(rtypes.RGB20USDTSymbol))
		require.NoError(t, err)
		rec, err := acc.Mint(testCommitAddr, 10_000)
		require.NoError(t, err)
		applyStateKV(t, state, rec.KV)

		withdraw := &rtypes.WithdrawAsset{
			Amount: amount, FeeRate: 0, DestinationAddr: "rgb:invoice",
			AssetSymbol: rtypes.RGB20USDTSymbol,
		}
		_, err = r.Exec_Withdraw(withdraw, signedTestTx("exec-rgb20-fee"), 0)
		return err
	}

	require.ErrorIs(t, execWithdraw(t, 100, 100), ErrInvalidWithdrawAmount)
	require.ErrorIs(t, execWithdraw(t, 100, 1), ErrInvalidWithdrawAmount)
	require.NoError(t, execWithdraw(t, 100, 101))
	require.NoError(t, execWithdraw(t, 0, 1))
}

// TestExecWithdraw_BtcFeeRateRules 直接调 Exec_Withdraw：BTC 提现费率在执行期按有效治理
// 上限复验，0 / 超过上限被拒，上限内正常。
func TestExecWithdraw_BtcFeeRateRules(t *testing.T) {
	execWithdraw := func(t *testing.T, feeRate int64) error {
		t.Helper()
		r := newRgbx().(*rgbx)
		dir, state, _ := util.CreateTestDB()
		t.Cleanup(func() { util.CloseTestDB(dir, state) })
		api := &mocks.QueueProtocolAPI{}
		api.On("GetConfig").Return(testCfg)
		api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).Return(&types.ReplyString{Data: "testnet3"}, nil)
		r.SetAPI(api)
		r.SetStateDB(state)
		setBtcNetNameForTest(t, state, "testnet3")

		setCrossChainInfoForTest(t, state, "BTC", rtypes.CrossChainAssetBtc,
			rtypes.BTCChainPrecision, newP2WSHDepositFixture(t, frozenVectorA).tssPub)
		setBridgeConfigForTest(t, state, "BTC", &rtypes.BridgeConfigApply{
			AssetSymbol:                   "BTC",
			WithdrawMaxFeeRateSatPerVbyte: 20,
		})
		acc, err := r.newAccount(ensureCrossChainSymbol("BTC"))
		require.NoError(t, err)
		rec, err := acc.Mint(testCommitAddr, 10_000)
		require.NoError(t, err)
		applyStateKV(t, state, rec.KV)

		destAddr, _ := newTestnetWitnessAddr(t)
		withdraw := &rtypes.WithdrawAsset{
			Amount: 600, FeeRate: feeRate,
			DestinationAddr: destAddr,
			AssetSymbol:     "BTC",
		}
		_, err = r.Exec_Withdraw(withdraw, signedTestTx("exec-btc-fee"), 0)
		return err
	}

	require.ErrorIs(t, execWithdraw(t, 21), ErrInvalidWithdrawFeeRate)
	require.ErrorIs(t, execWithdraw(t, 0), ErrInvalidWithdrawFeeRate)
	require.NoError(t, execWithdraw(t, 20))
}

// Test_depositExtraConfirmations_globalConfig covers S1: largeDeposit* placed on the global
// record is honoured (previously only the per-asset record was read).
func Test_depositExtraConfirmations_globalConfig(t *testing.T) {
	r, state, _ := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
	setCrossChainInfoForTest(t, state, "BTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision, []byte{0x02})
	setBridgeConfigForTest(t, state, "", &rtypes.BridgeConfigApply{
		LargeDepositThreshold:          1_000_000,
		LargeDepositExtraConfirmations: 12,
	})
	extra, err := r.depositExtraConfirmations(&rtypes.DepositAsset{AssetSymbol: "BTC", Amount: 1_000_000})
	require.NoError(t, err)
	require.Equal(t, int64(12), extra)
}
