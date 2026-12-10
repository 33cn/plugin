package rgb20

import (
	"context"
	"testing"

	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// 本文件覆盖"RGB20 提现的矿工费率由桥选择"：
//   - 协调者构建/签名载荷/费输入预留使用同一个桥选费率，而不是 pending 里的用户费率；
//   - 签名核对要求 PSBT 的实际生效费率落在 [1, 治理上限]。

// Test_Withdraw_UsesBridgeSelectedFeeRate 桥选费率贯穿构建、费输入预留与签名载荷，
// 请求里携带的（已废弃的）FeeRate 不参与任何一步。
func Test_Withdraw_UsesBridgeSelectedFeeRate(t *testing.T) {
	const selected = int64(7)
	req := withdrawReq("chain33-withdraw-hash")
	req.FeeRate = 999 // 用户/pending 费率必须被忽略

	mock := NewMockSidecar()
	bridge := &fakeBridge{withdrawFeeRate: selected, withdrawMaxFeeRate: 50}
	var reservedRate int64
	bridge.setReserveFeeFn(func(rate int64) ([]*FeeInputCandidate, error) {
		reservedRate = rate
		return nil, nil
	})
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	armWithdrawBuild(t, mock, stickySealA, "tx-a")
	res, err := adapter.Withdraw(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, "tx-a", res.Txid)

	builds := mock.buildRequests()
	require.Len(t, builds, 1)
	require.Equal(t, uint32(selected), builds[0].FeeRate,
		"侧车构建必须使用桥选费率，而不是请求里的 pending 费率")
	require.Equal(t, selected, reservedRate, "费输入预留使用同一份桥选费率")
	signReq := bridge.signRequest()
	require.NotNil(t, signReq)
	require.Equal(t, selected, signReq.FeeRate, "签名载荷携带同一份桥选费率")
}

// Test_ValidateWithdrawPsbt_EffectiveFeeRateBounds 签名核对：PSBT 实际生效费率必须落在
// [1, 治理上限]。上限由签名节点自己的治理视图填充（MaxFeeRate），不采信协调者。
func Test_ValidateWithdrawPsbt_EffectiveFeeRateBounds(t *testing.T) {
	tss := (&fakeBridge{}).TSSPkScript()
	const (
		leaving = int64(1000)
		change  = int64(200000)
	)
	// 输入固定 5000，输出为 OP_RETURN + 收款 dust 546 + 回 TSS 的找零。fee 由此确定。
	build := func(t *testing.T, fee int64) []byte {
		t.Helper()
		return buildWithdrawPSBT(t, coverageSealOutpoint, tss, 5000,
			wire.NewTxOut(0, []byte{txscript.OP_RETURN, 0x01}),
			wire.NewTxOut(546, []byte{0x51}),
			wire.NewTxOut(5000-546-fee, tss),
		)
	}
	validate := func(t *testing.T, fee, claimRate, maxFeeRate int64) error {
		t.Helper()
		psbtBytes := build(t, fee)
		mock := NewMockSidecar()
		mock.ValidateResp = []*pb.ConsignmentValidation{
			anchoredConsignment(t, psbtBytes, change, []string{coverageSealOutpoint},
				anchoredSeal{vout: 1, amount: leaving},
				anchoredSeal{vout: 2, amount: change}),
		}
		adapter, cleanup := newTestAdapter(t, mock, &fakeBridge{})
		defer cleanup()
		return adapter.ValidateWithdrawPsbt(&ValidateWithdrawRequest{
			Psbt:            psbtBytes,
			Consignment:     []byte("consignment"),
			ExpectedAmount:  leaving,
			MinSyncedHeight: 100,
			FeeRate:         claimRate,
			MaxFeeRate:      maxFeeRate,
		})
	}

	// fee 454 在 [1 sat/vB 下限, 50 sat/vB 上限] 内（侧车计费基准 ≈ 210）。
	require.NoError(t, validate(t, 454, 2, 50))

	// 低于 1 sat/vB 下限（该 PSBT 的下限基准 = SerializeSize + 68 ≈ 170，fee 100 < 170）。
	err := validate(t, 100, 1, 50)
	require.Error(t, err)
	require.Contains(t, err.Error(), "effective fee rate below 1 sat/vB")

	// 高于治理上限 5（上限基准 ≈ 210，5×210 = 1050 < fee 4454）；声称费率 20 使旧的 2x 上界仍然
	// 通过，只有治理上限这一条会拒绝它。
	err = validate(t, 4454, 20, 5)
	require.Error(t, err)
	require.Contains(t, err.Error(), "effective fee rate above governance cap")
}
