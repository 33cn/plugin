package rgb20

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// 本文件覆盖「未签名提现构建的持久化与释放」：BuildWithdrawal 返回的未签名 PSBT 与 sticky
// seal 一起落盘；提现进入链上 released 时按该 PSBT 调侧车 AbandonWithdrawal 释放占用并清理记录。

func newAbandonTestAdapter(t *testing.T, mock *MockSidecar, bridge Chain33Bridge) (*Adapter, KVStore, func()) {
	t.Helper()
	seedMockAsset(mock, mockSidecarAssetID, 6)
	sock, cleanup := StartTestSidecar(t, mock)
	store := newMemStore()
	cfg := Config{
		SidecarAddr: sock,
		Contracts: []Contract{
			{Symbol: "RGB20_USDT", AssetID: mockSidecarAssetID, MinDeposit: 100, MinWithdraw: 100},
		},
		ChangeAddress:            "bcrt1qxxxx",
		HeaderRelayConfirmations: 6,
	}
	adapter, err := NewAdapter(cfg, store)
	require.NoError(t, err)
	if bridge != nil {
		adapter.SetBridge(bridge)
	}
	require.NoError(t, adapter.Connect(context.Background()))
	return adapter, store, cleanup
}

// seedUnsignedBuild 走一次构建→校验→落盘，在签名阶段失败，得到一份已持久化但未签名的提现构建。
func seedUnsignedBuild(t *testing.T, adapter *Adapter, mock *MockSidecar, hash string) *WithdrawRequest {
	t.Helper()
	req := withdrawReq(hash)
	armWithdrawBuildFor(t, mock, stickySealA, "tx-"+hash, req.Chain33TxHash)
	_, err := adapter.Withdraw(context.Background(), req)
	require.Error(t, err)
	require.Contains(t, err.Error(), "sign psbt")
	return req
}

// Test_Withdraw_PersistsUnsignedPsbtAlongsideStickySeal 签名前（校验通过、sticky 落盘时）必须把
// 未签名 PSBT 一并持久化，跨重启可读；已有记录绝不覆盖（E9）。
func Test_Withdraw_PersistsUnsignedPsbtAlongsideStickySeal(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{signErr: errors.New("tss timeout")}
	adapter, store, cleanup := newAbandonTestAdapter(t, mock, bridge)
	defer cleanup()

	req := seedUnsignedBuild(t, adapter, mock, "hash-persist-psbt")
	wantPsbt := mock.BuildResp.Psbt
	require.Equal(t, stickySealA, adapter.GetStickySeal(req.Chain33TxHash))
	require.Equal(t, wantPsbt, adapter.GetWithdrawPsbt(req.Chain33TxHash))
	require.Equal(t, [][]byte{req.Chain33TxHash}, adapter.WithdrawPsbtHashes())

	// 跨进程重启：新 adapter 复用同一 store，记录仍在。
	reloaded, err := NewAdapter(adapter.cfg, store)
	require.NoError(t, err)
	require.Equal(t, stickySealA, reloaded.GetStickySeal(req.Chain33TxHash))
	require.Equal(t, wantPsbt, reloaded.GetWithdrawPsbt(req.Chain33TxHash))

	// 同一份 PSBT 幂等；不同的 PSBT 拒绝覆盖并判不可恢复（E9 防覆盖）。
	require.NoError(t, adapter.RecordWithdrawBuild(req.Chain33TxHash, wantPsbt, []string{stickySealA}))
	err = adapter.RecordWithdrawBuild(req.Chain33TxHash, []byte("another-psbt"), []string{stickySealA})
	require.Error(t, err)
	class, unrecoverable := IsUnrecoverableWithdraw(err)
	require.True(t, unrecoverable, "err=%v", err)
	require.Equal(t, unrecoverableClassStickySealMismatch, class)
	require.Equal(t, wantPsbt, adapter.GetWithdrawPsbt(req.Chain33TxHash), "原记录不得被覆盖")
}

// Test_ReleaseWithdrawBuild_CallsAbandonWithPsbtAndCleansRecords released 时以持久化的 PSBT 调
// AbandonWithdrawal；RPC 返回 released=false（幂等）视为成功并清理 PSBT / sticky seal。
func Test_ReleaseWithdrawBuild_CallsAbandonWithPsbtAndCleansRecords(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{signErr: errors.New("tss timeout")}
	adapter, _, cleanup := newAbandonTestAdapter(t, mock, bridge)
	defer cleanup()

	req := seedUnsignedBuild(t, adapter, mock, "hash-release")
	wantPsbt := mock.BuildResp.Psbt
	mock.AbandonReleases = []bool{false} // 侧车已无占用（幂等重放）

	released, err := adapter.ReleaseWithdrawBuild(context.Background(), req.Chain33TxHash)
	require.NoError(t, err)
	require.True(t, released)
	require.Equal(t, [][]byte{wantPsbt}, mock.AbandonRequests(), "必须传入构建时持久化的未签名 PSBT")
	require.Nil(t, adapter.GetWithdrawPsbt(req.Chain33TxHash))
	require.Empty(t, adapter.GetStickySeal(req.Chain33TxHash))
	require.Empty(t, adapter.WithdrawPsbtHashes())

	// 重复调用：记录已清，不再发 RPC。
	released, err = adapter.ReleaseWithdrawBuild(context.Background(), req.Chain33TxHash)
	require.NoError(t, err)
	require.False(t, released)
	require.Len(t, mock.AbandonRequests(), 1)
}

// Test_ReleaseWithdrawBuild_RPCFailureKeepsRecordsThenRetries Abandon RPC 失败：保留 PSBT/sticky
// 记录并返回错误；下次重试成功（released=false 也算成功）后才清理。
func Test_ReleaseWithdrawBuild_RPCFailureKeepsRecordsThenRetries(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{signErr: errors.New("tss timeout")}
	adapter, _, cleanup := newAbandonTestAdapter(t, mock, bridge)
	defer cleanup()

	req := seedUnsignedBuild(t, adapter, mock, "hash-release-retry")
	wantPsbt := mock.BuildResp.Psbt
	mock.AbandonErr = errors.New("sidecar busy")

	released, err := adapter.ReleaseWithdrawBuild(context.Background(), req.Chain33TxHash)
	require.Error(t, err)
	require.False(t, released)
	require.Equal(t, wantPsbt, adapter.GetWithdrawPsbt(req.Chain33TxHash), "RPC 失败必须保留记录")
	require.Equal(t, stickySealA, adapter.GetStickySeal(req.Chain33TxHash))

	mock.AbandonErr = nil
	mock.AbandonReleases = []bool{false}
	released, err = adapter.ReleaseWithdrawBuild(context.Background(), req.Chain33TxHash)
	require.NoError(t, err)
	require.True(t, released)
	require.Equal(t, [][]byte{wantPsbt, wantPsbt}, mock.AbandonRequests())
	require.Nil(t, adapter.GetWithdrawPsbt(req.Chain33TxHash))
	require.Empty(t, adapter.GetStickySeal(req.Chain33TxHash))
}

// Test_ClearWithdrawPsbt_KeepsStickySeal 已结算路径只清理未签名构建记录，sticky seal 绑定保留
// （且不得调用 AbandonWithdrawal）。
func Test_ClearWithdrawPsbt_KeepsStickySeal(t *testing.T) {
	mock := NewMockSidecar()
	bridge := &fakeBridge{signErr: errors.New("tss timeout")}
	adapter, _, cleanup := newAbandonTestAdapter(t, mock, bridge)
	defer cleanup()

	req := seedUnsignedBuild(t, adapter, mock, "hash-settled")
	require.NoError(t, adapter.ClearWithdrawPsbt(req.Chain33TxHash))
	require.Nil(t, adapter.GetWithdrawPsbt(req.Chain33TxHash))
	require.Equal(t, stickySealA, adapter.GetStickySeal(req.Chain33TxHash))
	require.Empty(t, mock.AbandonRequests())
}
