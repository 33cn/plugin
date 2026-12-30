package rgb20

import (
	"context"
	"errors"
	"testing"

	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	"github.com/stretchr/testify/require"
)

// 本文件覆盖 #102：**主池（TSS 脚本）BTC UTXO 的选择只由 Go 侧 btcwallet 负责**。
//
// 提现构建前必须：
//   1. fail-closed 地从侧车刷新 seal 索引（刷新失败就不构建；侧车已知的 seal 也登记进排除集）；
//   2. 经 btcwallet 预留费输入候选，并原样下发给侧车；
//   3. 构建后释放未被侧车使用的候选，保留已使用的；任意后续失败则全部释放。

const (
	feeCandidateA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa:0"
	feeCandidateB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb:1"
	freshSeal     = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc:0"
)

func Test_Withdraw_ReservesCandidatesBeforeBuildAndReleasesUnused(t *testing.T) {
	req := withdrawReq("chain33-fee-candidates")

	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	armWithdrawBuildFor(t, mock, stickySealA, "tx-fee", req.Chain33TxHash)
	candA := &FeeInputCandidate{Outpoint: feeCandidateA, PkScript: []byte{0x51}, Amount: 1000}
	candB := &FeeInputCandidate{Outpoint: feeCandidateB, PkScript: []byte{0x52}, Amount: 2000}
	bridge.setReserveFeeFn(func(int64) ([]*FeeInputCandidate, error) {
		return []*FeeInputCandidate{candA, candB}, nil
	})
	// 侧车只使用了 A。
	mock.BuildResp.UsedFeeInputs = []string{candA.Outpoint}

	_, err := adapter.Withdraw(context.Background(), req)
	require.NoError(t, err)

	require.Equal(t, 1, bridge.reserveCallCount(), "候选必须在构建前预留一次")
	builds := mock.buildRequests()
	require.Len(t, builds, 1)
	require.Len(t, builds[0].FeeInputCandidates, 2, "预留的候选必须原样下发")
	require.Equal(t, candA.Outpoint, builds[0].FeeInputCandidates[0].Outpoint)
	require.Equal(t, uint64(candA.Amount), builds[0].FeeInputCandidates[0].Amount)
	require.Equal(t, candA.PkScript, builds[0].FeeInputCandidates[0].ScriptPubKey)
	require.Equal(t, []string{candB.Outpoint}, bridge.releasedOutpoints(),
		"只释放侧车没用到的候选；已使用的继续锁定到广播")
}

func Test_Withdraw_ReleasesAllCandidatesWhenBuildFails(t *testing.T) {
	req := withdrawReq("chain33-fee-candidates-build-fail")

	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	mock.BuildErr = errors.New("sidecar build failed")
	bridge.setReserveFeeFn(func(int64) ([]*FeeInputCandidate, error) {
		return []*FeeInputCandidate{
			{Outpoint: feeCandidateA, Amount: 1000},
			{Outpoint: feeCandidateB, Amount: 2000},
		}, nil
	})

	_, err := adapter.Withdraw(context.Background(), req)
	require.Error(t, err)
	require.Equal(t, 1, bridge.reserveCallCount())
	require.ElementsMatch(t, []string{feeCandidateA, feeCandidateB}, bridge.releasedOutpoints(),
		"构建失败时候选一个都没被采用，必须全部释放")
}

func Test_Withdraw_RefreshSealFailsClosedBeforeSelecting(t *testing.T) {
	req := withdrawReq("chain33-fee-candidates-refresh-fail")

	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	mock.ListSealsErr = errors.New("seal view unavailable")

	_, err := adapter.Withdraw(context.Background(), req)
	require.Error(t, err)
	require.Contains(t, err.Error(), "refresh seal index", "刷新失败必须中断构建（fail-closed）")
	require.Equal(t, 0, bridge.reserveCallCount(), "刷新失败时不得进入主池选池")
	require.Empty(t, mock.buildRequests(), "刷新失败时不得构建")
}

// Test_Withdraw_RefreshRegistersFreshSealBeforeSelecting 侧车**已经知道**、但本地还没登记的 seal，
// 必须在选池之前进入排除集，否则会被当成普通主池 UTXO 选作费输入。这里让"预留"这一步读取
// adapter.IsSealOutpoint —— 若刷新没有先登记它，预留就报错、测试失败。
func Test_Withdraw_RefreshRegistersFreshSealBeforeSelecting(t *testing.T) {
	req := withdrawReq("chain33-fee-candidates-fresh-seal")

	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	// 侧车报告的"刚 mint"的 seal：本地索引此时还没有它。
	mock.addSeal(&pb.SealInfo{
		Outpoint:    freshSeal,
		AssetId:     mockSidecarAssetID,
		AssetSymbol: "USDT",
		Amount:      1,
		BtcValue:    5000,
		Status:      SealStatusMinted,
	})
	bridge.setReserveFeeFn(func(int64) ([]*FeeInputCandidate, error) {
		if !adapter.IsSealOutpoint(freshSeal) {
			return nil, errors.New("fresh seal was not registered before fee-input selection")
		}
		// 侧车已知的 seal 被排除后，本例不需要额外的费输入候选。
		return nil, nil
	})
	armWithdrawBuildFor(t, mock, stickySealA, "tx-fresh-seal", req.Chain33TxHash)

	_, err := adapter.Withdraw(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, 1, bridge.reserveCallCount())
	require.True(t, adapter.IsSealOutpoint(freshSeal), "侧车已知的 seal 必须登记进本地排除集")
}

// B5：sticky 重放会返回**上一次构建**的旧费输入（不在本次新预留的候选里）。协调者必须在签名前
// 重新为旧费输入取得 lease 并保持到签名结束/失败释放；期间另一路径不得再选走它。
func Test_Withdraw_ReplayReleasesReplayFeeInputsToFreshCandidates(t *testing.T) {
	req := withdrawReq("chain33-replay-fee-lease")
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	oldFee := &FeeInputCandidate{Outpoint: feeCandidateA, PkScript: []byte{0x51}, Amount: 1000}
	newFee := &FeeInputCandidate{Outpoint: feeCandidateB, PkScript: []byte{0x52}, Amount: 2000}

	var leased []string
	bridge.setLeaseFeeFn(func(outpoints []string) ([]*FeeInputCandidate, error) {
		require.Equal(t, []string{oldFee.Outpoint}, outpoints)
		leased = append(leased, outpoints...)
		return []*FeeInputCandidate{oldFee}, nil
	})

	// 第一次尝试：预留候选 A 并被使用；签名失败 ⇒ A 的 lease 被释放，sticky 已落盘。
	armWithdrawBuildFor(t, mock, stickySealA, "tx-replay", req.Chain33TxHash)
	mock.BuildResp.UsedFeeInputs = []string{oldFee.Outpoint}
	bridge.setReserveFeeFn(func(int64) ([]*FeeInputCandidate, error) {
		return []*FeeInputCandidate{oldFee}, nil
	})
	bridge.signErr = errors.New("sign timeout")
	_, err := adapter.Withdraw(context.Background(), req)
	require.Error(t, err)
	require.Contains(t, err.Error(), "sign psbt")
	require.Equal(t, []string{oldFee.Outpoint}, bridge.releasedOutpoints(), "failed signing releases the fee lease")

	// 第二次（重放）：本次只预留到候选 B；侧车重放返回旧 PSBT 的 used_fee_inputs = A。
	// A 必须被精确重租（且 B 在未用时释放）。
	bridge.signErr = nil
	bridge.setReserveFeeFn(func(int64) ([]*FeeInputCandidate, error) {
		return []*FeeInputCandidate{newFee}, nil
	})
	armWithdrawBuildFor(t, mock, stickySealA, "tx-replay", req.Chain33TxHash)
	mock.BuildResp.UsedFeeInputs = []string{oldFee.Outpoint}
	res, err := adapter.Withdraw(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, "tx-replay", res.Txid)
	require.Equal(t, [][]string{{oldFee.Outpoint}}, bridge.leaseRequests(),
		"replayed fee input from the old build must be re-leased by exact outpoint")
	require.Contains(t, leased, oldFee.Outpoint)

	// 失败路径同样必须释放重租到的旧费输入（lease 生命周期与候选一致）。
	bridge.setReserveFeeFn(func(int64) ([]*FeeInputCandidate, error) {
		return []*FeeInputCandidate{newFee}, nil
	})
	mock.BuildResp.UsedFeeInputs = []string{oldFee.Outpoint}
	bridge.signErr = errors.New("sign timeout again")
	before := len(bridge.releasedOutpoints())
	_, err = adapter.Withdraw(context.Background(), req)
	require.Error(t, err)
	released := bridge.releasedOutpoints()[before:]
	require.Contains(t, released, oldFee.Outpoint, "replayed fee input lease must be released on sign failure")
}

// B5：重放返回的旧费输入已不可用（已花 / 不在主池 / 被其它路径租用），且这笔提现的已签名
// 付款尚未广播/上链时，必须在签名前失败，不能静默继续签一笔永远广播不出去的重放交易。
// （同一 outpoint 的本钱包 utxoLockID 残留租约由 btcwallet.leaseMainPoolOutpoints 接受并续租；
// 已广播/已上链的情况见下一条测试，此时旧费输入已花是预期结果，必须放行到幂等广播。）
func Test_Withdraw_ReplayUnavailableFeeInputFailsBeforeSigning(t *testing.T) {
	req := withdrawReq("chain33-replay-fee-unavailable")
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	armWithdrawBuildFor(t, mock, stickySealA, "tx-old", req.Chain33TxHash)
	mock.BuildResp.UsedFeeInputs = []string{feeCandidateA}
	bridge.signErr = errors.New("sign timeout")
	bridge.setReserveFeeFn(func(int64) ([]*FeeInputCandidate, error) {
		return []*FeeInputCandidate{{Outpoint: feeCandidateA, PkScript: []byte{0x51}, Amount: 1000}}, nil
	})
	_, err := adapter.Withdraw(context.Background(), req)
	require.Error(t, err)

	// 重放时旧费输入已被另一路径花掉/租走。
	bridge.signErr = nil
	signsBefore := bridge.signCallCount()
	bridge.setReserveFeeFn(func(int64) ([]*FeeInputCandidate, error) {
		return []*FeeInputCandidate{{Outpoint: feeCandidateB, PkScript: []byte{0x52}, Amount: 2000}}, nil
	})
	bridge.setLeaseFeeFn(func([]string) ([]*FeeInputCandidate, error) {
		return nil, errors.New("replayed fee input used: already spent")
	})
	_, err = adapter.Withdraw(context.Background(), req)
	require.Error(t, err)
	require.Contains(t, err.Error(), "re-lease replayed withdrawal fee inputs")
	require.Equal(t, signsBefore, bridge.signCallCount(), "must fail before signing a dead replay transaction")
}

// B5 + E9：重放返回的旧费输入已经不在 unspent（上次已签名/已广播的交易花掉了它），但这笔
// 提现的已签名付款已经广播/上链（WithdrawPaymentKnown）。此时不得再要求在签名前重新租用旧
// 费输入——必须放行到幂等的 SignPsbt/Finalize/BroadcastTx，否则 burn 会永久卡住。
func Test_Withdraw_ReplaySpentFeeInputAllowedWhenPaymentAlreadyKnown(t *testing.T) {
	req := withdrawReq("chain33-replay-payment-known")
	mock := NewMockSidecar()
	bridge := &fakeBridge{}
	adapter, cleanup := newTestAdapter(t, mock, bridge)
	defer cleanup()

	oldFee := &FeeInputCandidate{Outpoint: feeCandidateA, PkScript: []byte{0x51}, Amount: 1000}
	newFee := &FeeInputCandidate{Outpoint: feeCandidateB, PkScript: []byte{0x52}, Amount: 2000}

	// First attempt: build recorded, signing fails => sticky binding/PSBT exist.
	armWithdrawBuildFor(t, mock, stickySealA, "tx-known", req.Chain33TxHash)
	mock.BuildResp.UsedFeeInputs = []string{oldFee.Outpoint}
	bridge.setReserveFeeFn(func(int64) ([]*FeeInputCandidate, error) {
		return []*FeeInputCandidate{oldFee}, nil
	})
	bridge.signErr = errors.New("sign timeout")
	_, err := adapter.Withdraw(context.Background(), req)
	require.Error(t, err)

	// Replay: old fee input was spent by the broadcast transaction, so lease fails if called.
	bridge.signErr = nil
	bridge.setWithdrawPaymentKnown(true)
	bridge.setReserveFeeFn(func(int64) ([]*FeeInputCandidate, error) {
		return []*FeeInputCandidate{newFee}, nil
	})
	bridge.setLeaseFeeFn(func([]string) ([]*FeeInputCandidate, error) {
		return nil, errors.New("replayed fee input used: already spent")
	})
	armWithdrawBuildFor(t, mock, stickySealA, "tx-known", req.Chain33TxHash)
	mock.BuildResp.UsedFeeInputs = []string{oldFee.Outpoint}

	res, err := adapter.Withdraw(context.Background(), req)
	require.NoError(t, err, "a replay whose payment is already broadcast must not fail on spent old fee inputs")
	require.Equal(t, "tx-known", res.Txid)
	require.Empty(t, bridge.leaseRequests(),
		"the known-payment replay must skip re-leasing old fee inputs (the first attempt had it as a candidate)")
	require.Equal(t, 1, bridge.broadcastCallCount(), "replay continues through the idempotent BroadcastTx path")
	require.NotNil(t, bridge.signRequest(), "the replay is signed after skipping the old fee-input lease")
}
