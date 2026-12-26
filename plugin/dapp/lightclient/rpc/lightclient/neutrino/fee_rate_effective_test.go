package neutrino

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20"
	rgb20pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/wire"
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

const (
	consolidateSealOpA = "1111111111111111111111111111111111111111111111111111111111111111:0"
	consolidateSealOpB = "2222222222222222222222222222222222222222222222222222222222222222:0"
)

func buildConsolidateAssetTestPSBT(t *testing.T, poolScript []byte, ops []string) []byte {
	t.Helper()
	tx := wire.NewMsgTx(wire.TxVersion)
	for _, raw := range ops {
		op, err := wire.NewOutPointFromString(raw)
		require.NoError(t, err)
		tx.AddTxIn(wire.NewTxIn(op, nil, nil))
	}
	tx.AddTxOut(wire.NewTxOut(546, poolScript))
	p, err := psbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)
	for i := range p.Inputs {
		p.Inputs[i].WitnessUtxo = &wire.TxOut{Value: 546, PkScript: poolScript}
		p.Inputs[i].WitnessScript = []byte{0x51}
	}
	var buf bytes.Buffer
	require.NoError(t, p.Serialize(&buf))
	return buf.Bytes()
}

// newConsolidateTestService builds a signer-side tssService wired to a real rgb20 adapter
// (mock sidecar) whose local SealIndex holds the given seal outpoints.
func newConsolidateTestService(t *testing.T, seals map[string]string) (*tssService, *stubRgb20Bridge) {
	t.Helper()
	mock := rgb20.NewMockSidecar()
	mock.Assets = append(mock.Assets, &rgb20pb.AssetInfo{
		AssetId: mockSidecarAssetID, AssetSymbol: "USDT", Schema: "InflatableFungibleAsset", Precision: 6,
	})
	sock, cleanup := rgb20.StartTestSidecar(t, mock)
	t.Cleanup(cleanup)
	bridge := &stubRgb20Bridge{poolScript: append([]byte{0x00, 0x20}, bytes.Repeat([]byte{0xab}, 32)...)}
	adapter, err := rgb20.NewAdapter(rgb20.Config{
		SidecarAddr: sock,
		Contracts: []rgb20.Contract{
			{Symbol: "RGB20_USDT", AssetID: mockSidecarAssetID, MinDeposit: 100, MinWithdraw: 100},
		},
		ChangeAddress: "bcrt1qxxxx",
	}, rgb20.NewMemStore())
	require.NoError(t, err)
	adapter.SetBridge(bridge)
	require.NoError(t, adapter.Connect(context.Background()))
	require.NoError(t, adapter.Start(context.Background()))
	t.Cleanup(adapter.Stop)
	for outpoint, symbol := range seals {
		require.NoError(t, adapter.Seals().Add(&rgb20.Seal{Outpoint: outpoint, AssetSymbol: symbol, Amount: 1_000}))
	}
	return &tssService{client: &neutrinoClient{rgb20: adapter}}, bridge
}

func TestConsolidateValidateRequest_UsesVerifiedSealAssetSymbol(t *testing.T) {
	ts, bridge := newConsolidateTestService(t, map[string]string{
		consolidateSealOpA: "RGB20_USDT",
		consolidateSealOpB: "RGB20_USDT",
	})
	reader := newBridgeConfigReader(func(symbol string) (*rtypes.BridgeConfigApply, error) {
		switch symbol {
		case "RGB20_USDT":
			return &rtypes.BridgeConfigApply{AssetSymbol: symbol, WithdrawMaxFeeRateSatPerVbyte: 100}, nil
		case "RGB20_EVIL":
			return &rtypes.BridgeConfigApply{AssetSymbol: symbol, WithdrawMaxFeeRateSatPerVbyte: 1000}, nil
		case "":
			return &rtypes.BridgeConfigApply{WithdrawMaxFeeRateSatPerVbyte: 20}, nil
		default:
			return &rtypes.BridgeConfigApply{}, nil
		}
	}, time.Minute)
	ts.client.bridgeConfig = reader
	psbtBytes := buildConsolidateAssetTestPSBT(t, bridge.poolScript, []string{consolidateSealOpA, consolidateSealOpB})
	base := rgb20.ConsolidateSignPayload{
		InputSeals:  []string{consolidateSealOpA, consolidateSealOpB},
		AssetSymbol: "RGB20_USDT",
		Amount:      2_000,
		FeeRate:     2,
	}

	t.Run("matching symbol uses the asset override", func(t *testing.T) {
		req, err := ts.consolidateValidateRequest(psbtBytes, &base)
		require.NoError(t, err)
		require.Equal(t, int64(100), req.MaxFeeRate,
			"signer must use the verified seal asset's override for its cap check")
		require.Equal(t, "RGB20_USDT", req.AssetSymbol)
		require.NoError(t, ts.client.rgb20.ValidateConsolidatePsbt(req))
	})

	t.Run("claimed symbol cannot raise the cap", func(t *testing.T) {
		claimed := base
		claimed.AssetSymbol = "RGB20_EVIL"
		req, err := ts.consolidateValidateRequest(psbtBytes, &claimed)
		require.NoError(t, err)
		require.Equal(t, int64(100), req.MaxFeeRate,
			"cap must come from the local seal asset, never the unverified payload symbol")
		err = ts.client.rgb20.ValidateConsolidatePsbt(req)
		require.ErrorContains(t, err, "does not match the local seal asset")
	})

	t.Run("empty or missing claimed symbol is rejected", func(t *testing.T) {
		claimed := base
		claimed.AssetSymbol = ""
		req, err := ts.consolidateValidateRequest(psbtBytes, &claimed)
		require.NoError(t, err)
		require.ErrorContains(t, ts.client.rgb20.ValidateConsolidatePsbt(req), "asset symbol is required")
	})

	t.Run("nil payload does not panic", func(t *testing.T) {
		req, err := ts.consolidateValidateRequest(psbtBytes, nil)
		require.Error(t, err)
		require.Nil(t, req)
	})

	t.Run("unset asset override falls back to global", func(t *testing.T) {
		ts.client.bridgeConfig = effectiveFeeRateReader(t, "RGB20_USDT", 0, 20)
		req, err := ts.consolidateValidateRequest(psbtBytes, &base)
		require.NoError(t, err)
		require.Equal(t, int64(20), req.MaxFeeRate)
	})

	t.Run("unset config falls back to the built-in default", func(t *testing.T) {
		ts.client.bridgeConfig = effectiveFeeRateReader(t, "RGB20_USDT", 0, 0)
		req, err := ts.consolidateValidateRequest(psbtBytes, &base)
		require.NoError(t, err)
		require.Equal(t, int64(50), req.MaxFeeRate)
	})
}

func TestConsolidateValidateRequest_RejectsUnknownOrMixedSeals(t *testing.T) {
	t.Run("unknown seal is rejected before any cap lookup", func(t *testing.T) {
		ts, bridge := newConsolidateTestService(t, map[string]string{
			consolidateSealOpA: "RGB20_USDT",
		})
		ts.client.bridgeConfig = effectiveFeeRateReader(t, "RGB20_USDT", 100, 20)
		psbtBytes := buildConsolidateAssetTestPSBT(t, bridge.poolScript, []string{consolidateSealOpA, consolidateSealOpB})
		req, err := ts.consolidateValidateRequest(psbtBytes, &rgb20.ConsolidateSignPayload{
			InputSeals:  []string{consolidateSealOpA, consolidateSealOpB},
			AssetSymbol: "RGB20_USDT",
			Amount:      2_000,
			FeeRate:     2,
		})
		require.ErrorContains(t, err, "not in the local seal index")
		require.Nil(t, req)
	})

	t.Run("seals of different assets are rejected", func(t *testing.T) {
		ts, bridge := newConsolidateTestService(t, map[string]string{
			consolidateSealOpA: "RGB20_USDT",
			consolidateSealOpB: "RGB20_OTHER",
		})
		ts.client.bridgeConfig = effectiveFeeRateReader(t, "RGB20_USDT", 100, 20)
		psbtBytes := buildConsolidateAssetTestPSBT(t, bridge.poolScript, []string{consolidateSealOpA, consolidateSealOpB})
		req, err := ts.consolidateValidateRequest(psbtBytes, &rgb20.ConsolidateSignPayload{
			InputSeals:  []string{consolidateSealOpA, consolidateSealOpB},
			AssetSymbol: "RGB20_USDT",
			Amount:      2_000,
			FeeRate:     2,
		})
		require.ErrorContains(t, err, "different assets")
		require.Nil(t, req)
	})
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
