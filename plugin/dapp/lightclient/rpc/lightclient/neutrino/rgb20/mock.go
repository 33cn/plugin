package rgb20

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"

	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// MockSidecar 内存假侧车，供 Go 单测驱动 rgb20 适配器。
type MockSidecar struct {
	pb.UnimplementedRgbSidecarServer

	mu             sync.Mutex
	receiveCounter int
	transfers      map[string]*pb.TransferState // receive_id -> 状态
	seals          map[string]*pb.SealInfo
	// 可配置行为
	ValidateResp []*pb.ConsignmentValidation // 依次返回；耗尽后返回 valid=false
	BuildResp    *pb.BuildWithdrawalResponse
	BuildErr     error // 非空则 BuildWithdrawal 返回该错误（驱动不可恢复失败路径）
	FinalizeResp *pb.FinalizeWithdrawalResponse
	ParseResp    *pb.ParseBtcTxResponse
	// ParseInvoiceResp 非空则 ParseInvoice 返回它；默认返回 WitnessScript=0x51（与提现测试 PSBT 的
	// 非 TSS 收款输出脚本一致）。
	ParseInvoiceResp *pb.ParsedInvoiceResponse
	ParseInvoiceFn   func(ctx context.Context, req *pb.ParseInvoiceRequest) (*pb.ParsedInvoiceResponse, error)
	parseInvoiceReqs []*pb.ParseInvoiceRequest
	ListSealsErr     error // 非空则 ListSeals 返回该错误（驱动 fail-closed 降级路径）
	// OnListSeals, when non-nil, is called before ListSeals returns (outside the mock lock)
	// so tests can synchronize on seal refreshes.
	OnListSeals func()
	// ListAssetsErr 非空则 ListAssets 返回该错误（驱动"精度核对时侧车查询失败"这条可重试路径）。
	ListAssetsErr error
	// Assets ListAssets 返回的资产（精度核对读它；默认空 = 侧车不认识任何合约）。
	Assets          []*pb.AssetInfo
	CreateReceiveFn func(ctx context.Context, req *pb.CreateReceiveRequest) (*pb.ReceiveData, error)
	OnProvide       func(ctx context.Context, req *pb.ProvideConsignmentRequest) (*pb.TransferState, error)
	SidecarAddr     string // 提供给 BuildWithdrawal 的找零地址（TSS 地址）
	// buildReqs 依次记录收到的 BuildWithdrawal 请求（断言重放时下发 input_seals、状态门拦住时不下发）。
	buildReqs []*pb.BuildWithdrawalRequest
	// validateReqs 依次记录收到的 ValidateConsignment 请求（断言 expected_recipient_seal 是派生的 pkScript）。
	validateReqs []*pb.ValidateConsignmentRequest
	// AbandonErr 非空则 AbandonWithdrawal 返回该错误（驱动释放失败保留记录重试路径）。
	AbandonErr error
	// AbandonReleases 依次作为 AbandonWithdrawal / AbandonConsolidation 的 released 返回值；
	// 耗尽后返回 true。设为 []bool{false} 可模拟幂等重放或已定稿的合并。
	AbandonReleases []bool
	// abandonReqs 记录 AbandonWithdrawal 收到的 PSBT（断言传入的是构建 PSBT）。
	abandonReqs [][]byte
	// 合并（consolidation）的假响应与记录。
	BuildConsolidationResp    *pb.BuildConsolidationResponse
	BuildConsolidationErr     error
	FinalizeConsolidationResp *pb.FinalizeConsolidationResponse
	FinalizeConsolidationErr  error
	buildConsolidationReqs    []*pb.BuildConsolidationRequest
	consolidationAbandonReqs  [][]byte
}

// AbandonRequests 返回 AbandonWithdrawal 收到的 PSBT 列表（副本）。
func (m *MockSidecar) AbandonRequests() [][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([][]byte, len(m.abandonReqs))
	for i, r := range m.abandonReqs {
		out[i] = append([]byte(nil), r...)
	}
	return out
}

// buildRequests 返回全部 BuildWithdrawal 请求（副本）。
func (m *MockSidecar) buildRequests() []*pb.BuildWithdrawalRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*pb.BuildWithdrawalRequest, len(m.buildReqs))
	copy(out, m.buildReqs)
	return out
}

// validateRequests 返回全部 ValidateConsignment 请求（副本）。
func (m *MockSidecar) validateRequests() []*pb.ValidateConsignmentRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*pb.ValidateConsignmentRequest, len(m.validateReqs))
	copy(out, m.validateReqs)
	return out
}

// NewMockSidecar 构造假侧车。
func NewMockSidecar() *MockSidecar {
	return &MockSidecar{
		transfers: make(map[string]*pb.TransferState),
		seals:     make(map[string]*pb.SealInfo),
	}
}

// seedMockAsset 让假侧车把某个合约"报出来"（ListAssets 的返回项）。
//
// 凡是要走到 `Adapter.Connect` 的 fixture 都必须调它：Connect 会读"合约声明的 precision"并要求
// 它可用（见 ContractPrecisions），假侧车默认不报任何合约，等于"这份部署注册的合约侧车根本不认识"，
// 连接会被拒。
func seedMockAsset(mock *MockSidecar, assetID string, precision uint32) {
	mock.Assets = append(mock.Assets, &pb.AssetInfo{
		AssetId:     assetID,
		AssetSymbol: "USDT",
		Schema:      "InflatableFungibleAsset",
		Precision:   precision,
	})
}

// StartTestSidecar 在临时 unix socket 上启动假侧车 gRPC 服务，返回 socket 路径与清理函数。
// 注意：unix socket 路径长度受限（~104），需用短临时目录。
func StartTestSidecar(t testing.TB, mock *MockSidecar) (string, func()) {
	t.Helper()
	// 侧车 gRPC 客户端默认要求 bearer token（fail-closed）；单测用固定测试 token。
	if os.Getenv(SidecarAuthTokenEnv) == "" {
		if setter, ok := t.(interface{ Setenv(string, string) }); ok {
			setter.Setenv(SidecarAuthTokenEnv, "test-sidecar-auth-token")
		} else {
			_ = os.Setenv(SidecarAuthTokenEnv, "test-sidecar-auth-token")
		}
	}
	dir, err := os.MkdirTemp("", "rgb")
	if err != nil {
		t.Fatalf("mkdir temp: %v", err)
	}
	sock := filepath.Join(dir, "s.sock")
	lis, err := net.Listen("unix", sock)
	if err != nil {
		_ = os.RemoveAll(dir)
		t.Fatalf("listen unix: %v", err)
	}
	srv := grpc.NewServer()
	pb.RegisterRgbSidecarServer(srv, mock)
	go func() { _ = srv.Serve(lis) }()
	cleanup := func() {
		srv.Stop()
		_ = lis.Close()
		_ = os.RemoveAll(dir)
	}
	return sock, cleanup
}

func (m *MockSidecar) CreateReceive(_ context.Context, req *pb.CreateReceiveRequest) (*pb.ReceiveData, error) {
	if m.CreateReceiveFn != nil {
		return m.CreateReceiveFn(context.Background(), req)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.receiveCounter++
	rid := fmt.Sprintf("recv-%d", m.receiveCounter)
	m.transfers[rid] = &pb.TransferState{
		ReceiveId: rid,
		Status:    "waiting-counterparty",
		Amount:    req.Amount,
		AssetId:   fmt.Sprintf("rgb:asset-%s", req.AssetSymbol),
	}
	return &pb.ReceiveData{
		Invoice:     fmt.Sprintf("rgb:invoice-%d", m.receiveCounter),
		ReceiveId:   rid,
		RecipientId: fmt.Sprintf("bcrt:%s", rid),
	}, nil
}

func (m *MockSidecar) ProvideConsignment(ctx context.Context, req *pb.ProvideConsignmentRequest) (*pb.TransferState, error) {
	if m.OnProvide != nil {
		return m.OnProvide(ctx, req)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rid := req.ReceiveIdHint
	st, ok := m.transfers[rid]
	if !ok {
		return nil, fmt.Errorf("receive %s not found", rid)
	}
	st.Status = "settled"
	st.Txid = "0000000000000000000000000000000000000000000000000000000000000001"
	st.Vout = 0
	return st, nil
}

func (m *MockSidecar) ListTransfers(_ context.Context, req *pb.ListTransfersRequest) (*pb.ListTransfersResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := &pb.ListTransfersResponse{}
	for _, st := range m.transfers {
		if req.StatusFilter == "" || st.Status == req.StatusFilter {
			out.Transfers = append(out.Transfers, proto.Clone(st).(*pb.TransferState))
		}
	}
	return out, nil
}

func (m *MockSidecar) ValidateConsignment(_ context.Context, req *pb.ValidateConsignmentRequest) (*pb.ConsignmentValidation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.validateReqs = append(m.validateReqs, proto.Clone(req).(*pb.ValidateConsignmentRequest))
	if len(m.ValidateResp) > 0 {
		resp := m.ValidateResp[0]
		m.ValidateResp = m.ValidateResp[1:]
		return resp, nil
	}
	return &pb.ConsignmentValidation{Valid: false, ErrorMessage: "no mock validation"}, nil
}

func (m *MockSidecar) Sync(_ context.Context, _ *pb.SyncRequest) (*pb.SyncResponse, error) {
	return &pb.SyncResponse{}, nil
}

// AddSeal adds a seal view to the mock sidecar (ListSeals returns it).
func (m *MockSidecar) AddSeal(info *pb.SealInfo) {
	m.addSeal(info)
}

// addSeal 把一条 seal 视图加入假侧车（ListSeals 会返回它）。
func (m *MockSidecar) addSeal(info *pb.SealInfo) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seals[info.Outpoint] = info
}

func (m *MockSidecar) ListSeals(_ context.Context, _ *pb.ListSealsRequest) (*pb.ListSealsResponse, error) {
	if m.ListSealsErr != nil {
		if hook := m.OnListSeals; hook != nil {
			hook()
		}
		return nil, m.ListSealsErr
	}
	m.mu.Lock()
	out := &pb.ListSealsResponse{}
	for _, s := range m.seals {
		out.Seals = append(out.Seals, proto.Clone(s).(*pb.SealInfo))
	}
	hook := m.OnListSeals
	m.mu.Unlock()
	if hook != nil {
		hook()
	}
	return out, nil
}

func (m *MockSidecar) GetBalance(_ context.Context, _ *pb.GetBalanceRequest) (*pb.Balance, error) {
	return &pb.Balance{}, nil
}

func (m *MockSidecar) ListAssets(_ context.Context, _ *pb.ListAssetsRequest) (*pb.ListAssetsResponse, error) {
	if m.ListAssetsErr != nil {
		return nil, m.ListAssetsErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := &pb.ListAssetsResponse{}
	for _, a := range m.Assets {
		out.Assets = append(out.Assets, proto.Clone(a).(*pb.AssetInfo))
	}
	return out, nil
}

func (m *MockSidecar) BuildWithdrawal(_ context.Context, req *pb.BuildWithdrawalRequest) (*pb.BuildWithdrawalResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.buildReqs = append(m.buildReqs, proto.Clone(req).(*pb.BuildWithdrawalRequest))
	if m.BuildErr != nil {
		return nil, m.BuildErr
	}
	if m.BuildResp != nil {
		return m.BuildResp, nil
	}
	return nil, fmt.Errorf("BuildWithdrawal not configured in mock")
}

func (m *MockSidecar) FinalizeWithdrawal(_ context.Context, _ *pb.FinalizeWithdrawalRequest) (*pb.FinalizeWithdrawalResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FinalizeResp != nil {
		return m.FinalizeResp, nil
	}
	return nil, fmt.Errorf("FinalizeWithdrawal not configured in mock")
}

func (m *MockSidecar) AbandonWithdrawal(_ context.Context, req *pb.AbandonWithdrawalRequest) (*pb.AbandonWithdrawalResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.abandonReqs = append(m.abandonReqs, append([]byte(nil), req.GetPsbt()...))
	if m.AbandonErr != nil {
		return nil, m.AbandonErr
	}
	released := true
	if len(m.AbandonReleases) > 0 {
		released = m.AbandonReleases[0]
		m.AbandonReleases = m.AbandonReleases[1:]
	}
	return &pb.AbandonWithdrawalResponse{Released: released}, nil
}

func (m *MockSidecar) BuildConsolidation(_ context.Context, req *pb.BuildConsolidationRequest) (*pb.BuildConsolidationResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.buildConsolidationReqs = append(m.buildConsolidationReqs, proto.Clone(req).(*pb.BuildConsolidationRequest))
	if m.BuildConsolidationErr != nil {
		return nil, m.BuildConsolidationErr
	}
	if m.BuildConsolidationResp != nil {
		return m.BuildConsolidationResp, nil
	}
	return &pb.BuildConsolidationResponse{}, nil
}

func (m *MockSidecar) AbandonConsolidation(_ context.Context, req *pb.AbandonWithdrawalRequest) (*pb.AbandonWithdrawalResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.consolidationAbandonReqs = append(m.consolidationAbandonReqs,
		append([]byte(nil), req.GetPsbt()...))
	if m.AbandonErr != nil {
		return nil, m.AbandonErr
	}
	released := true
	if len(m.AbandonReleases) > 0 {
		released = m.AbandonReleases[0]
		m.AbandonReleases = m.AbandonReleases[1:]
	}
	return &pb.AbandonWithdrawalResponse{Released: released}, nil
}

func (m *MockSidecar) consolidationAbandonRequests() [][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([][]byte, len(m.consolidationAbandonReqs))
	for i, r := range m.consolidationAbandonReqs {
		out[i] = append([]byte(nil), r...)
	}
	return out
}

func (m *MockSidecar) FinalizeConsolidation(_ context.Context, req *pb.FinalizeConsolidationRequest) (*pb.FinalizeConsolidationResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FinalizeConsolidationErr != nil {
		return nil, m.FinalizeConsolidationErr
	}
	if m.FinalizeConsolidationResp != nil {
		return m.FinalizeConsolidationResp, nil
	}
	return nil, fmt.Errorf("FinalizeConsolidation not configured in mock")
}

// consolidationRequests 返回收到的合并构建请求（副本）。
func (m *MockSidecar) consolidationRequests() []*pb.BuildConsolidationRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*pb.BuildConsolidationRequest, len(m.buildConsolidationReqs))
	copy(out, m.buildConsolidationReqs)
	return out
}

func (m *MockSidecar) ParseInvoice(ctx context.Context, req *pb.ParseInvoiceRequest) (*pb.ParsedInvoiceResponse, error) {
	m.mu.Lock()
	m.parseInvoiceReqs = append(m.parseInvoiceReqs, proto.Clone(req).(*pb.ParseInvoiceRequest))
	m.mu.Unlock()
	if m.ParseInvoiceFn != nil {
		return m.ParseInvoiceFn(ctx, req)
	}
	m.mu.Lock()
	resp := m.ParseInvoiceResp
	m.mu.Unlock()
	if resp != nil {
		return proto.Clone(resp).(*pb.ParsedInvoiceResponse), nil
	}
	return &pb.ParsedInvoiceResponse{
		WitnessScript: []byte{0x51},
		ContractId:    "rgb:asset-RGB20_USDT",
		Amount:        500000,
	}, nil
}

func (m *MockSidecar) parseInvoiceRequests() []*pb.ParseInvoiceRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*pb.ParseInvoiceRequest, len(m.parseInvoiceReqs))
	copy(out, m.parseInvoiceReqs)
	return out
}

func (m *MockSidecar) ParseBtcTx(_ context.Context, _ *pb.ParseBtcTxRequest) (*pb.ParseBtcTxResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ParseResp != nil {
		return m.ParseResp, nil
	}
	return &pb.ParseBtcTxResponse{}, nil
}
