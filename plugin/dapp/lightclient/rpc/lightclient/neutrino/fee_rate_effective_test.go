package neutrino

import (
	"testing"
	"time"

	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/require"
)

func effectiveFeeRateReader(t *testing.T, assetSymbol string, assetRate, globalRate uint32) *bridgeConfigReader {
	t.Helper()
	return newBridgeConfigReader(func(symbol string) (*rtypes.BridgeConfigApply, error) {
		switch symbol {
		case assetSymbol:
			return &rtypes.BridgeConfigApply{AssetSymbol: symbol, WithdrawMaxFeeRateSatPerVbyte: assetRate}, nil
		case "":
			return &rtypes.BridgeConfigApply{WithdrawMaxFeeRateSatPerVbyte: globalRate}, nil
		default:
			return &rtypes.BridgeConfigApply{}, nil
		}
	}, time.Minute)
}

func TestSweepSettings_MaxFeeRateUsesEffectiveBTCOverride(t *testing.T) {
	n := &neutrinoClient{bridgeConfig: effectiveFeeRateReader(t, rtypes.BTCSymbol, 100, 20)}
	require.Equal(t, uint32(100), n.sweepSettings().maxFeeRate,
		"scanner must use the BTC asset override, not the global record")

	n.bridgeConfig = effectiveFeeRateReader(t, rtypes.BTCSymbol, 0, 20)
	require.Equal(t, uint32(20), n.sweepSettings().maxFeeRate,
		"unset BTC override falls back to the global record")
}

func TestSweepSignFeeRate_UsesBTCEffectiveCap(t *testing.T) {
	client := &neutrinoClient{bridgeConfig: effectiveFeeRateReader(t, rtypes.BTCSymbol, 77, 20)}
	require.Equal(t, uint32(77), (&tssService{client: client}).sweepSignFeeRate())

	client.bridgeConfig = effectiveFeeRateReader(t, rtypes.BTCSymbol, 0, 20)
	require.Equal(t, uint32(20), (&tssService{client: client}).sweepSignFeeRate())
}

func TestConsolidateValidateRequest_UsesPayloadAssetSymbol(t *testing.T) {
	client := &neutrinoClient{bridgeConfig: effectiveFeeRateReader(t, "RGB20_USDT", 100, 20)}
	ts := &tssService{client: client}
	req := ts.consolidateValidateRequest([]byte("psbt"), &rgb20.ConsolidateSignPayload{
		AssetSymbol: "RGB20_USDT",
		Amount:      1000,
		FeeRate:     2,
	})
	require.Equal(t, int64(100), req.MaxFeeRate,
		"signer must use the asset override for its own cap check")
}

func TestValidateRgb20WithdrawSign_UsesPendingAssetSymbolForCap(t *testing.T) {
	ts, _, _ := newTestSignerService(t)
	ts.client.bridgeConfig = effectiveFeeRateReader(t, "RGB20_USDT", 5, 20)
	pending := &rtypes.PendingTx{
		Amount:        500000,
		FeeRate:       0,
		TxBlockHeight: 100,
		TargetAddress: "rgb:invoice",
		AssetSymbol:   "RGB20_USDT",
	}
	claim := &rgb20.WithdrawSignPayload{
		Chain33TxHash:    []byte("chain33-withdraw-hash"),
		Amount:           500000,
		FeeRate:          6, // above the asset cap (5) but below the global cap (20)
		TxBlockHeight:    100,
		RecipientInvoice: "rgb:invoice",
	}
	psbtBytes := buildTestRgb20WithdrawPSBT(t, testRgb20SealOutpoint)
	_, err := ts.validateRgb20WithdrawSign(claim, psbtBytes, []byte("consignment"), pending)
	require.ErrorContains(t, err, "withdraw fee rate out of range",
		"signer cap must come from the pending asset symbol, not the global record")
}

func TestRgb20WithdrawMaxFeeRate_EffectivePerSymbol(t *testing.T) {
	n := &neutrinoClient{bridgeConfig: effectiveFeeRateReader(t, "RGB20_USDT", 100, 20)}
	require.Equal(t, int64(100), n.Rgb20WithdrawMaxFeeRate("RGB20_USDT"))
	require.Equal(t, int64(20), n.Rgb20WithdrawMaxFeeRate("RGB20_OTHER"))
	require.Equal(t, int64(20), n.Rgb20WithdrawMaxFeeRate(rtypes.BTCSymbol))
}
