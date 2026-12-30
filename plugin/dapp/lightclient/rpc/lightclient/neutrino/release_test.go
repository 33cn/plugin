package neutrino

import (
	"context"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/33cn/chain33/types"
	typesmocks "github.com/33cn/chain33/types/mocks"
	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20"
	rgb20pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

const releaseTestAssetID = "rgb:asset-RGB20_USDT"

// newReleaseTestAdapter 构造一个连到假侧车的真实 rgb20.Adapter（内存 store）。
func newReleaseTestAdapter(t *testing.T, sc *rgb20.MockSidecar) *rgb20.Adapter {
	t.Helper()
	sc.Assets = []*rgb20pb.AssetInfo{{
		AssetId:     releaseTestAssetID,
		AssetSymbol: "USDT",
		Schema:      "InflatableFungibleAsset",
		Precision:   6,
	}}
	sock, cleanup := rgb20.StartTestSidecar(t, sc)
	t.Cleanup(cleanup)
	adapter, err := rgb20.NewAdapter(rgb20.Config{
		SidecarAddr: sock,
		Contracts: []rgb20.Contract{{
			Symbol:  "RGB20_USDT",
			AssetID: releaseTestAssetID,
		}},
	}, rgb20.NewMemStore())
	require.NoError(t, err)
	require.NoError(t, adapter.Connect(context.Background()))
	t.Cleanup(adapter.Stop)
	return adapter
}

// newFinalStateChain 造一个只回答 GetWithdrawFinalState 的主链 gRPC mock。
func newFinalStateChain(finalStates map[string]string) *typesmocks.Chain33Client {
	chain := &typesmocks.Chain33Client{}
	chain.On("QueryChain", mock.Anything, mock.Anything).Return(
		func(_ context.Context, in *types.ChainExecutor, _ ...grpc.CallOption) (*types.Reply, error) {
			if in.GetFuncName() != "GetWithdrawFinalState" {
				return &types.Reply{IsOk: false, Msg: []byte("unexpected func " + in.GetFuncName())}, nil
			}
			req := &types.ReqString{}
			if err := types.Decode(in.GetParam(), req); err != nil {
				return &types.Reply{IsOk: false, Msg: []byte(err.Error())}, nil
			}
			return &types.Reply{
				IsOk: true,
				Msg:  types.Encode(&types.ReplyString{Data: finalStates[req.GetData()]}),
			}, nil
		}, nil)
	return chain
}

// newReleaseTestClient 构造带 DB 的 neutrinoClient（状态读写需要 walletdb）。
func newReleaseTestClient(t *testing.T, adapter *rgb20.Adapter, chain *typesmocks.Chain33Client) *neutrinoClient {
	t.Helper()
	dir := t.TempDir()
	_, db, err := openWalletDB(dir, "release.db")
	if err != nil {
		t.Skipf("walletdb/bdb unavailable: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	n := &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain, rgb20: adapter,
		mainChainForkGate: newTestActiveForkGate()}
	n.neutrinoCfg.Database = db
	return n
}

func seedReleaseBuild(t *testing.T, adapter *rgb20.Adapter, burn []byte, psbt []byte) {
	t.Helper()
	require.NoError(t, adapter.RecordWithdrawBuild(burn, psbt, []string{"seal-outpoint:0"}))
}

// Test_ReleasedWithdrawalReleasesSidecarSeal_AutoUnlockPath 自动 unlock 路径：unlock 已提交后
// 链上进入 released，withdrawalProcessor 周期对账调用 AbandonWithdrawal 传入正确 PSBT 并清理
// 记录、把本地状态落为 released；再跑一轮不重复调用。
func Test_ReleasedWithdrawalReleasesSidecarSeal_AutoUnlockPath(t *testing.T) {
	sc := rgb20.NewMockSidecar()
	adapter := newReleaseTestAdapter(t, sc)
	burn := []byte("auto-unlock-burn")
	psbt := []byte("auto-unsigned-psbt")
	seedReleaseBuild(t, adapter, burn, psbt)
	chain := newFinalStateChain(map[string]string{hex.EncodeToString(burn): withdrawFinalReleased})
	n := newReleaseTestClient(t, adapter, chain)
	require.NoError(t, n.setWithdrawState(burn, withdrawStatusUnlockSubmitted))

	n.reconcileWithdrawBuildsOnce()

	require.Equal(t, [][]byte{psbt}, sc.AbandonRequests(), "必须传入构建时持久化的未签名 PSBT")
	require.Nil(t, adapter.GetWithdrawPsbt(burn), "成功后清理持久化 PSBT")
	require.Empty(t, adapter.GetStickySeal(burn), "成功后清理 sticky seal")
	require.Equal(t, withdrawStatusReleased, n.getWithdrawState(burn))

	n.reconcileWithdrawBuildsOnce()
	require.Len(t, sc.AbandonRequests(), 1, "记录已清理，不重复调用")
}

// Test_ReleasedWithdrawalReleasesSidecarSeal_ManualAbandonPath 手工 abandon 路径：链上 released
// 时 retryAbandonedWithdraw 调 AbandonWithdrawal 并以 released=false 幂等成功收尾。
func Test_ReleasedWithdrawalReleasesSidecarSeal_ManualAbandonPath(t *testing.T) {
	sc := rgb20.NewMockSidecar()
	adapter := newReleaseTestAdapter(t, sc)
	burn := []byte("manual-abandon-burn")
	psbt := []byte("manual-unsigned-psbt")
	seedReleaseBuild(t, adapter, burn, psbt)
	chain := newFinalStateChain(map[string]string{hex.EncodeToString(burn): withdrawFinalReleased})
	n := newReleaseTestClient(t, adapter, chain)
	require.NoError(t, n.setWithdrawState(burn, withdrawStatusAbandoning))
	sc.AbandonReleases = []bool{false}

	keep := n.retryAbandonedWithdraw(burn)
	require.False(t, keep, "released 且释放成功，移出重试集合")
	require.Equal(t, [][]byte{psbt}, sc.AbandonRequests())
	require.Nil(t, adapter.GetWithdrawPsbt(burn))
	require.Empty(t, adapter.GetStickySeal(burn))
	require.Equal(t, withdrawStatusReleased, n.getWithdrawState(burn))
}

// Test_ReleasedWithdrawal_AbandonFailureRetries Abandon RPC 失败：记录保留、burn 留在重试集合；
// 下一轮成功（重复 RPC 幂等 released=false 视为成功）后清理。
func Test_ReleasedWithdrawal_AbandonFailureRetries(t *testing.T) {
	sc := rgb20.NewMockSidecar()
	adapter := newReleaseTestAdapter(t, sc)
	burn := []byte("retry-burn")
	psbt := []byte("retry-unsigned-psbt")
	seedReleaseBuild(t, adapter, burn, psbt)
	chain := newFinalStateChain(map[string]string{hex.EncodeToString(burn): withdrawFinalReleased})
	n := newReleaseTestClient(t, adapter, chain)
	require.NoError(t, n.setWithdrawState(burn, withdrawStatusAbandoning))
	sc.AbandonErr = errors.New("sidecar unavailable")

	keep := n.retryAbandonedWithdraw(burn)
	require.True(t, keep, "释放失败必须留在重试集合")
	require.Equal(t, psbt, adapter.GetWithdrawPsbt(burn), "失败时保留持久化 PSBT")
	require.Equal(t, "seal-outpoint:0", adapter.GetStickySeal(burn))
	require.Equal(t, withdrawStatusAbandoning, n.getWithdrawState(burn))

	// 自动对账路径同样失败保留、不置终态标记。
	n.reconcileWithdrawBuildsOnce()
	require.Equal(t, withdrawStatusAbandoning, n.getWithdrawState(burn))
	require.NotNil(t, adapter.GetWithdrawPsbt(burn))

	sc.AbandonErr = nil
	sc.AbandonReleases = []bool{false}
	require.False(t, n.retryAbandonedWithdraw(burn))
	require.Nil(t, adapter.GetWithdrawPsbt(burn))
	require.Empty(t, adapter.GetStickySeal(burn))
	require.Equal(t, withdrawStatusReleased, n.getWithdrawState(burn))
	// 每次尝试都传了同一份 PSBT。
	for _, req := range sc.AbandonRequests() {
		require.Equal(t, psbt, req)
	}
}

// Test_SettledWithdrawalDoesNotAbandon settled 是另一条终态：绝不能调用 AbandonWithdrawal
// （那会删掉支撑已签付款重放的侧车归档），自动路径与手工路径都不行。
func Test_SettledWithdrawalDoesNotAbandon(t *testing.T) {
	sc := rgb20.NewMockSidecar()
	adapter := newReleaseTestAdapter(t, sc)
	manualBurn := []byte("settled-manual-burn")
	autoBurn := []byte("settled-auto-burn")
	seedReleaseBuild(t, adapter, manualBurn, []byte("settled-manual-psbt"))
	seedReleaseBuild(t, adapter, autoBurn, []byte("settled-auto-psbt"))
	chain := newFinalStateChain(map[string]string{
		hex.EncodeToString(manualBurn): withdrawFinalSettled,
		hex.EncodeToString(autoBurn):   withdrawFinalSettled,
	})
	n := newReleaseTestClient(t, adapter, chain)
	require.NoError(t, n.setWithdrawState(manualBurn, withdrawStatusAbandoning))
	require.NoError(t, n.setWithdrawState(autoBurn, withdrawStatusUnlockSubmitted))

	require.False(t, n.retryAbandonedWithdraw(manualBurn))
	n.reconcileWithdrawBuildsOnce()

	require.Empty(t, sc.AbandonRequests(), "settled 路径绝不能调用 AbandonWithdrawal")
	require.Nil(t, adapter.GetWithdrawPsbt(manualBurn))
	require.Nil(t, adapter.GetWithdrawPsbt(autoBurn))
	require.Equal(t, "seal-outpoint:0", adapter.GetStickySeal(manualBurn), "sticky seal 绑定保留")
	require.Equal(t, withdrawStatusAbandoning, n.getWithdrawState(manualBurn))
	require.Equal(t, withdrawStatusUnlockSubmitted, n.getWithdrawState(autoBurn))
}

// Test_WithdrawFinalStateTimeoutDoesNotBlockNextBuild 单条 GetWithdrawFinalState 查询挂起时，
// 超时后本周期继续处理下一条（不阻塞 releaseWorker 永久），挂起那条保留记录等待下轮重试。
func Test_WithdrawFinalStateTimeoutDoesNotBlockNextBuild(t *testing.T) {
	sc := rgb20.NewMockSidecar()
	adapter := newReleaseTestAdapter(t, sc)
	hangBurn := []byte("hang-burn")
	okBurn := []byte("ok-burn")
	hangPsbt := []byte("hang-psbt")
	okPsbt := []byte("ok-psbt")
	seedReleaseBuild(t, adapter, hangBurn, hangPsbt)
	seedReleaseBuild(t, adapter, okBurn, okPsbt)

	chain := &typesmocks.Chain33Client{}
	chain.On("QueryChain", mock.Anything, mock.Anything).Return(
		func(ctx context.Context, in *types.ChainExecutor, _ ...grpc.CallOption) (*types.Reply, error) {
			if in.GetFuncName() != "GetWithdrawFinalState" {
				return &types.Reply{IsOk: false, Msg: []byte("unexpected func " + in.GetFuncName())}, nil
			}
			req := &types.ReqString{}
			if err := types.Decode(in.GetParam(), req); err != nil {
				return &types.Reply{IsOk: false, Msg: []byte(err.Error())}, nil
			}
			if req.GetData() == hex.EncodeToString(hangBurn) {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return &types.Reply{
				IsOk: true,
				Msg:  types.Encode(&types.ReplyString{Data: withdrawFinalReleased}),
			}, nil
		}, nil)
	n := newReleaseTestClient(t, adapter, chain)

	oldTimeout := withdrawFinalStateQueryTimeout
	withdrawFinalStateQueryTimeout = 50 * time.Millisecond
	t.Cleanup(func() { withdrawFinalStateQueryTimeout = oldTimeout })

	start := time.Now()
	n.reconcileWithdrawBuildsOnce()
	require.Less(t, time.Since(start), 2*time.Second, "a hung query must time out and not block the cycle")

	require.Equal(t, [][]byte{okPsbt}, sc.AbandonRequests(),
		"the healthy build is processed after the hung one times out")
	require.Nil(t, adapter.GetWithdrawPsbt(okBurn))
	require.Equal(t, hangPsbt, adapter.GetWithdrawPsbt(hangBurn),
		"the timed-out build stays for the next cycle")
}
