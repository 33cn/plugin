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

	armWithdrawBuild(t, mock, stickySealA, "tx-fee")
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
	armWithdrawBuild(t, mock, stickySealA, "tx-fresh-seal")

	_, err := adapter.Withdraw(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, 1, bridge.reserveCallCount())
	require.True(t, adapter.IsSealOutpoint(freshSeal), "侧车已知的 seal 必须登记进本地排除集")
}
