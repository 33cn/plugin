package neutrino

import (
	"errors"
	"testing"
	"time"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/stretchr/testify/require"
)

// TestRgb20WithdrawFeeRate 桥选费率：estimatesmartfee（6 确认目标）估算 → 向上取整 →
// 夹到 [1, withdrawMaxFeeRateSatPerVbyte]。估算失败/无结果回退到 1 sat/vB 下限，
// 估算值超上限时夹到上限（提现不能像扫集那样跳过本轮）。
func TestRgb20WithdrawFeeRate(t *testing.T) {
	tests := []struct {
		name     string
		estimate func(*neutrinoClient) (*btcjson.EstimateSmartFeeResult, error)
		cap      uint32
		want     int64
	}{
		{
			name:     "estimate used",
			estimate: func(*neutrinoClient) (*btcjson.EstimateSmartFeeResult, error) { return feeRateResult(0.00003), nil },
			cap:      50,
			want:     3,
		},
		{
			name:     "estimate rounded up",
			estimate: func(*neutrinoClient) (*btcjson.EstimateSmartFeeResult, error) { return feeRateResult(0.0000301), nil },
			cap:      50,
			want:     4,
		},
		{
			name:     "estimate above cap is clamped",
			estimate: func(*neutrinoClient) (*btcjson.EstimateSmartFeeResult, error) { return feeRateResult(0.001), nil }, // 100 sat/vB
			cap:      50,
			want:     50,
		},
		{
			name:     "estimate below one is floored",
			estimate: func(*neutrinoClient) (*btcjson.EstimateSmartFeeResult, error) { return feeRateResult(0.000001), nil }, // 0.1 sat/vB
			cap:      50,
			want:     1,
		},
		{
			name: "missing feerate floors",
			estimate: func(*neutrinoClient) (*btcjson.EstimateSmartFeeResult, error) {
				return &btcjson.EstimateSmartFeeResult{}, nil
			},
			cap:  50,
			want: 1,
		},
		{
			name: "rpc failure floors",
			estimate: func(*neutrinoClient) (*btcjson.EstimateSmartFeeResult, error) {
				return nil, errors.New("Insufficient data or no feerate found")
			},
			cap:  50,
			want: 1,
		},
		{
			name:     "governance cap below the estimate",
			estimate: func(*neutrinoClient) (*btcjson.EstimateSmartFeeResult, error) { return feeRateResult(0.00003), nil },
			cap:      2,
			want:     2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := &neutrinoClient{}
			if tt.cap > 0 {
				cap := tt.cap
				n.bridgeConfig = newBridgeConfigReader(func(string) (*rtypes.BridgeConfigApply, error) {
					return &rtypes.BridgeConfigApply{WithdrawMaxFeeRateSatPerVbyte: cap}, nil
				}, time.Minute)
			}
			withSweepFeeEstimateFn(t, tt.estimate)
			require.Equal(t, tt.want, n.Rgb20WithdrawFeeRate(rtypes.BTCSymbol))
		})
	}
}

// TestRgb20WithdrawMaxFeeRate 上限读链上全局治理值；未设置/未初始化时回退到内置默认值，
// 且始终 ≥ 1（保证 [1, cap] 区间非空）。
func TestRgb20WithdrawMaxFeeRate(t *testing.T) {
	n := &neutrinoClient{}
	require.Equal(t, int64(defaultSweepMaxFeeRate), n.Rgb20WithdrawMaxFeeRate(rtypes.BTCSymbol))

	n.bridgeConfig = newBridgeConfigReader(func(string) (*rtypes.BridgeConfigApply, error) {
		return &rtypes.BridgeConfigApply{WithdrawMaxFeeRateSatPerVbyte: 42}, nil
	}, time.Minute)
	require.Equal(t, int64(42), n.Rgb20WithdrawMaxFeeRate(rtypes.BTCSymbol))

	n.bridgeConfig = newBridgeConfigReader(func(string) (*rtypes.BridgeConfigApply, error) {
		return &rtypes.BridgeConfigApply{}, nil
	}, time.Minute)
	require.Equal(t, int64(defaultSweepMaxFeeRate), n.Rgb20WithdrawMaxFeeRate(rtypes.BTCSymbol))
}
