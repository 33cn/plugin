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
