package rgb20

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"

	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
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
	require.Equal(t, req.Chain33TxHash, builds[0].Chain33TxHash,
		"侧车必须收到 chain33 burn 哈希以写入放款交易的提现承诺")
	signReq := bridge.signRequest()
	require.NotNil(t, signReq)
	require.Equal(t, selected, signReq.FeeRate, "签名载荷携带同一份桥选费率")

	bridge.mu.Lock()
	feeSymbols := append([]string(nil), bridge.withdrawFeeSymbols...)
	maxSymbols := append([]string(nil), bridge.withdrawMaxFeeSymbols...)
	reserveSymbols := append([]string(nil), bridge.reserveFeeSymbols...)
	bridge.mu.Unlock()
	require.Contains(t, feeSymbols, req.AssetSymbol, "选费率按资产符号取上限")
	require.Contains(t, maxSymbols, req.AssetSymbol, "协调者自检按资产符号取上限")
	require.Contains(t, reserveSymbols, req.AssetSymbol, "费输入预留按资产符号取上限")
}

// Test_ValidateWithdrawPsbt_EffectiveFeeRateBounds 签名核对：PSBT 实际生效费率必须落在
// [1, 治理上限]。上限由签名节点自己的治理视图填充（MaxFeeRate），不采信协调者。
func Test_ValidateWithdrawPsbt_EffectiveFeeRateBounds(t *testing.T) {
	tss := (&fakeBridge{}).TSSPkScript()
	const (
		leaving = int64(1000)
		change  = int64(200000)
	)
	// 输入固定 6000，输出为 tapret host P2TR 546 + 收款 dust 546 + 回 TSS 的找零 + burn OP_RETURN。
	// fee 由此确定。
	build := func(t *testing.T, fee int64) []byte {
		t.Helper()
		return buildWithdrawPSBT(t, coverageSealOutpoint, tss, 6000,
			tapretHostOut(546),
			wire.NewTxOut(546, []byte{0x51}),
			wire.NewTxOut(6000-546-546-fee, tss),
			burnCommitmentOut(t, []byte("chain33-withdraw-hash")),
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
			ExpectedRecipientSeal: []byte{0x51},
			ExpectedAssetID:       mockSidecarAssetID,
			ExpectedInvoiceAmount: leaving,
			Psbt:                  psbtBytes,
			Consignment:           []byte("consignment"),
			ExpectedAmount:        leaving,
			MinSyncedHeight:       100,
			FeeRate:               claimRate,
			MaxFeeRate:            maxFeeRate,
		})
	}

	// fee 454 在 [1 sat/vB 下限, 50 sat/vB 上限] 内（该 PSBT 的下限基准 = 10+41+31*4+68+57 = 300）。
	require.NoError(t, validate(t, 454, 2, 50))

	// 低于 1 sat/vB 下限（该 PSBT 的下限基准 300，fee 100 < 300；实际签名后 vsize≈250，1 sat/vB
	// 都不够，属于"真实 vsize 下费率不足 1 sat/vB"的形态）。
	err := validate(t, 100, 1, 50)
	require.Error(t, err)
	require.Contains(t, err.Error(), "effective fee rate below 1 sat/vB")

	// 高于治理上限 5（上限基准约 250，5×250 = 1250 < fee 4454）；声称费率 20 使旧的 2x 上界仍然
	// 通过，只有治理上限这一条会拒绝它。
	err = validate(t, 4454, 20, 5)
	require.Error(t, err)
	require.Contains(t, err.Error(), "effective fee rate above governance cap")
}

// Test_ValidateWithdrawPsbt_FeeLowerBoundMatchesSidecarModel 回归：1 sat/vB 下限必须镜像
// 侧车 engine.rs build_transfer_to_script 的提现字节模型，而不是旧的 3 输出 OpretFirst 模型：
//
//	10 + 41*n_inputs + 31*n_outputs + 68*n_inputs + extra_output_bytes
//
// 有 RGB change 的提现（5 个输出：host、收款、RGB change seal、普通找零、burn OP_RETURN）在
// 2 个输入时下限 = 440；无 RGB change（4 个输出）时下限 = 409。旧模型 321 会放行低于新模型
// 的矿工费，必须被拒。
func Test_ValidateWithdrawPsbt_FeeLowerBoundMatchesSidecarModel(t *testing.T) {
	tss := (&fakeBridge{}).TSSPkScript()
	sealOp, err := wire.NewOutPointFromString(coverageSealOutpoint)
	require.NoError(t, err)
	feeOp, err := wire.NewOutPointFromString(strings.Repeat("22", 32) + ":0")
	require.NoError(t, err)

	// 旧 3 输出模型下限：10 + 41*2 + 31*3 + 68*2 = 321 sat @ 1 sat/vB。
	const oldModelFee = int64(321)
	// 有 RGB change 的新提现布局（5 个输出 + 57 字节 OP_RETURN）：
	// 10 + 41*2 + 31*5 + 68*2 + 57 = 440 sat @ 1 sat/vB。
	const newWithdrawModelFee = int64(440)
	// 无 RGB change 的提现布局（4 个输出 + 57 字节 OP_RETURN）：
	// 10 + 41*2 + 31*4 + 68*2 + 57 = 409 sat @ 1 sat/vB。
	const noChangeModelFee = int64(409)
	build := func(fee int64, withRgbChange bool) []byte {
		tx := wire.NewMsgTx(wire.TxVersion)
		tx.AddTxIn(wire.NewTxIn(sealOp, nil, nil))
		tx.AddTxIn(wire.NewTxIn(feeOp, nil, nil))
		tx.AddTxOut(tapretHostOut(546))
		tx.AddTxOut(wire.NewTxOut(546, []byte{0x51}))
		if withRgbChange {
			tx.AddTxOut(wire.NewTxOut(546, tss)) // RGB change seal
			tx.AddTxOut(wire.NewTxOut(2*5000-546*3-fee, tss))
		} else {
			tx.AddTxOut(wire.NewTxOut(2*5000-546*2-fee, tss))
		}
		tx.AddTxOut(burnCommitmentOut(t, bytes.Repeat([]byte{0x42}, 32)))
		p, err := psbt.NewFromUnsignedTx(tx)
		require.NoError(t, err)
		for i := range p.Inputs {
			p.Inputs[i].WitnessUtxo = &wire.TxOut{Value: 5000, PkScript: tss}
		}
		attachTapretHostMeta(t, p)
		var buf bytes.Buffer
		require.NoError(t, p.Serialize(&buf))
		return buf.Bytes()
	}
	validate := func(fee int64, withRgbChange bool) error {
		psbtBytes := build(fee, withRgbChange)
		mock := NewMockSidecar()
		anchored := []anchoredSeal{{vout: 1, amount: 1000}}
		if withRgbChange {
			anchored = append(anchored, anchoredSeal{vout: 2, amount: 200000})
		}
		mock.ValidateResp = []*pb.ConsignmentValidation{
			anchoredConsignment(t, psbtBytes, 200000, []string{coverageSealOutpoint}, anchored...),
		}
		adapter, cleanup := newTestAdapter(t, mock, &fakeBridge{})
		defer cleanup()
		return adapter.ValidateWithdrawPsbt(&ValidateWithdrawRequest{
			ExpectedRecipientSeal: []byte{0x51},
			ExpectedAssetID:       mockSidecarAssetID,
			ExpectedInvoiceAmount: 1000,
			Psbt:                  psbtBytes,
			Consignment:           []byte("consignment"),
			ExpectedAmount:        1000,
			MinSyncedHeight:       100,
			FeeRate:               1,
			MaxFeeRate:            50,
		})
	}

	require.NoError(t, validate(newWithdrawModelFee, true), "the exact sidecar model fee must pass")
	require.NoError(t, validate(noChangeModelFee, false), "the no-RGB-change model fee must pass")
	require.ErrorContains(t, validate(newWithdrawModelFee-1, true), "effective fee rate below 1 sat/vB")
	require.ErrorContains(t, validate(noChangeModelFee-1, false), "effective fee rate below 1 sat/vB")
	// 旧的 3 输出下限（321）在两种新布局下都必须被拒（正是 reviewer 指出的漏检场景）。
	require.ErrorContains(t, validate(oldModelFee, true), "effective fee rate below 1 sat/vB")
	require.ErrorContains(t, validate(oldModelFee, false), "effective fee rate below 1 sat/vB")
}
