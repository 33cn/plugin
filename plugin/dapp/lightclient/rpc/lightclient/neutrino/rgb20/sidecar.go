package rgb20

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

// 侧车 gRPC 鉴权的环境变量约定（与侧车进程共用）：
//   - RGB_SIDECAR_AUTH_TOKEN：共享 bearer token；每个 gRPC 请求带
//     metadata `authorization: Bearer <token>`。
//   - RGB_SIDECAR_ALLOW_INSECURE：仅测试用逃生阀；为 true 或 1 时允许空 token 直连。
const (
	SidecarAuthTokenEnv     = "RGB_SIDECAR_AUTH_TOKEN"
	SidecarAllowInsecureEnv = "RGB_SIDECAR_ALLOW_INSECURE"
)

// SidecarAuthTokenFromEnv 读取环境变量里的侧车 bearer token。
func SidecarAuthTokenFromEnv() string {
	return strings.TrimSpace(os.Getenv(SidecarAuthTokenEnv))
}

// SidecarAllowInsecureFromEnv 判断是否显式开启了空 token 逃生阀。
func SidecarAllowInsecureFromEnv() bool {
	v := strings.TrimSpace(os.Getenv(SidecarAllowInsecureEnv))
	return strings.EqualFold(v, "true") || v == "1"
}

// ResolveSidecarAuthToken 返回生效的侧车 token：显式配置优先，否则读环境变量。
// token 为空且未开启 RGB_SIDECAR_ALLOW_INSECURE 时返回错误（fail-closed）。
func ResolveSidecarAuthToken(configured string) (string, error) {
	token := strings.TrimSpace(configured)
	if token == "" {
		token = SidecarAuthTokenFromEnv()
	}
	if token == "" && !SidecarAllowInsecureFromEnv() {
		return "", fmt.Errorf("sidecar auth token not configured: set %s or rgb20.sidecarAuthToken "+
			"(set %s=true or 1 only for tests)", SidecarAuthTokenEnv, SidecarAllowInsecureEnv)
	}
	return token, nil
}

// SidecarAuthUnaryInterceptor 为每个 unary gRPC 请求附带 `authorization: Bearer <token>`。
// token 为空（仅 allow-insecure 测试路径）时原样透传。
func SidecarAuthUnaryInterceptor(token string) grpc.UnaryClientInterceptor {
	token = strings.TrimSpace(token)
	return func(ctx context.Context, method string, req, reply interface{},
		cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if token != "" {
			ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// SidecarConfig 侧车连接配置。
type SidecarConfig struct {
	// Addr 侧车地址：unix socket 路径（/path/to.sock 或 unix:///path/to.sock）优先，
	// 否则按 TCP host:port 处理。
	Addr string
	// Timeout 单次 RPC 超时（默认 10s）。
	Timeout time.Duration
	// AuthToken 侧车 gRPC bearer token；空则回退到环境变量 RGB_SIDECAR_AUTH_TOKEN。
	AuthToken string
	// AllowInsecure 仅测试用：显式允许空 token 直连（也可用 RGB_SIDECAR_ALLOW_INSECURE）。
	AllowInsecure bool
	// AllowInsecureTCP 显式允许对非 loopback TCP 侧车地址使用明文 gRPC（默认 false）。
	// unix socket 与 loopback（127.0.0.1/::1/localhost）始终允许。
	AllowInsecureTCP bool
}

// Sidecar 是 RGB 侧车的 gRPC 客户端封装，向侧车发起全部 RGB 共识操作。
// 侧车为 watch-only 单脚本（wpkh(TSS 压缩公钥)），不持私钥；所有签名都由 TSS 组完成。
type Sidecar struct {
	client  pb.RgbSidecarClient
	conn    *grpc.ClientConn
	timeout time.Duration
}

// NewSidecar 建立到侧车的 gRPC 连接。unix socket 优先。
// 使用阻塞拨号 + 短超时，侧车不可达时快速失败（供调用方降级/跳过）。
func NewSidecar(ctx context.Context, cfg SidecarConfig) (*Sidecar, error) {
	if cfg.Addr == "" {
		return nil, fmt.Errorf("sidecar addr empty")
	}
	if err := ValidateSidecarAddr(cfg.Addr, cfg.AllowInsecureTCP); err != nil {
		return nil, err
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	dialTimeout := cfg.Timeout
	if dialTimeout > 5*time.Second {
		dialTimeout = 5 * time.Second
	}
	token := strings.TrimSpace(cfg.AuthToken)
	if token == "" {
		token = SidecarAuthTokenFromEnv()
	}
	if token == "" && !cfg.AllowInsecure && !SidecarAllowInsecureFromEnv() {
		return nil, fmt.Errorf("sidecar auth token not configured: set %s or rgb20.sidecarAuthToken "+
			"(set %s=true or 1 only for tests)", SidecarAuthTokenEnv, SidecarAllowInsecureEnv)
	}
	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithBlock(),
	}
	if token != "" {
		opts = append(opts, grpc.WithUnaryInterceptor(SidecarAuthUnaryInterceptor(token)))
	}
	target := cfg.Addr
	if strings.HasPrefix(cfg.Addr, "/") {
		// 裸路径 -> unix socket
		opts = append(opts, grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", cfg.Addr)
		}))
		target = "passthrough:///rgb-sidecar"
	} else if strings.HasPrefix(cfg.Addr, "unix://") {
		opts = append(opts, grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", strings.TrimPrefix(cfg.Addr, "unix://"))
		}))
		target = "passthrough:///rgb-sidecar"
	}
	conn, err := grpc.DialContext(dialCtx, target, opts...)
	if err != nil {
		return nil, fmt.Errorf("sidecar dial %q: %w", cfg.Addr, err)
	}
	return &Sidecar{
		client:  pb.NewRgbSidecarClient(conn),
		conn:    conn,
		timeout: cfg.Timeout,
	}, nil
}

// Close 关闭 gRPC 连接。
func (s *Sidecar) Close() error {
	if s.conn != nil {
		return s.conn.Close()
	}
	return nil
}

// heavyCallTimeout bounds RGB calls that build or finalize a transition.
// An RGB transition plus round-trips to a remote node can exceed the fast-fail
// RPC default; this is a deadline, not a hang detector.
const heavyCallTimeout = 2 * time.Minute

func (s *Sidecar) ctx(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, s.timeout)
}

// ctxHeavy is ctx for heavy RGB calls, using heavyCallTimeout unless the
// configured timeout is longer (a config-supplied long timeout still wins).
func (s *Sidecar) ctxHeavy(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := heavyCallTimeout
	if s.timeout > timeout {
		timeout = s.timeout
	}
	return context.WithTimeout(ctx, timeout)
}

// CreateReceive 创建充值 receive（witness_receive），返回 invoice 与 receive_id。
func (s *Sidecar) CreateReceive(ctx context.Context, req *pb.CreateReceiveRequest) (*pb.ReceiveData, error) {
	cctx, cancel := s.ctx(ctx)
	defer cancel()
	return s.client.CreateReceive(cctx, req)
}

// ProvideConsignment 交付 consignment，触发结算。
func (s *Sidecar) ProvideConsignment(ctx context.Context, req *pb.ProvideConsignmentRequest) (*pb.TransferState, error) {
	cctx, cancel := s.ctx(ctx)
	defer cancel()
	return s.client.ProvideConsignment(cctx, req)
}

// ListTransfers 轮询转账状态。
func (s *Sidecar) ListTransfers(ctx context.Context, req *pb.ListTransfersRequest) (*pb.ListTransfersResponse, error) {
	cctx, cancel := s.ctx(ctx)
	defer cancel()
	return s.client.ListTransfers(cctx, req)
}

// ValidateConsignment 只读校验 consignment（签名节点使用），返回 closed/open seals 与 synced_height。
func (s *Sidecar) ValidateConsignment(ctx context.Context, req *pb.ValidateConsignmentRequest) (*pb.ConsignmentValidation, error) {
	cctx, cancel := s.ctxHeavy(ctx)
	defer cancel()
	return s.client.ValidateConsignment(cctx, req)
}

// Sync 触发侧车同步。
func (s *Sidecar) Sync(ctx context.Context, req *pb.SyncRequest) (*pb.SyncResponse, error) {
	cctx, cancel := s.ctx(ctx)
	defer cancel()
	return s.client.Sync(cctx, req)
}

// ListSeals 列出侧车已知 seal。
func (s *Sidecar) ListSeals(ctx context.Context, req *pb.ListSealsRequest) (*pb.ListSealsResponse, error) {
	cctx, cancel := s.ctx(ctx)
	defer cancel()
	return s.client.ListSeals(cctx, req)
}

// GetBalance 查询侧车余额。
func (s *Sidecar) GetBalance(ctx context.Context, req *pb.GetBalanceRequest) (*pb.Balance, error) {
	cctx, cancel := s.ctx(ctx)
	defer cancel()
	return s.client.GetBalance(cctx, req)
}

// ListAssets 列出侧车支持的资产。
func (s *Sidecar) ListAssets(ctx context.Context, req *pb.ListAssetsRequest) (*pb.ListAssetsResponse, error) {
	cctx, cancel := s.ctx(ctx)
	defer cancel()
	return s.client.ListAssets(cctx, req)
}

// BuildWithdrawal 构造提现（send_begin 阶段），返回未签 PSBT + consignment。
func (s *Sidecar) BuildWithdrawal(ctx context.Context, req *pb.BuildWithdrawalRequest) (*pb.BuildWithdrawalResponse, error) {
	cctx, cancel := s.ctxHeavy(ctx)
	defer cancel()
	return s.client.BuildWithdrawal(cctx, req)
}

// FinalizeWithdrawal 提交已签 PSBT（send_end 阶段），返回 txid 与打开的 seal。
func (s *Sidecar) FinalizeWithdrawal(ctx context.Context, req *pb.FinalizeWithdrawalRequest) (*pb.FinalizeWithdrawalResponse, error) {
	cctx, cancel := s.ctxHeavy(ctx)
	defer cancel()
	return s.client.FinalizeWithdrawal(cctx, req)
}

// AbandonWithdrawal 放弃一笔未签名的提现构建：释放其占用的 RGB seal 并删除重放归档。
// 仅用于构建后不签名/不广播的放弃路径；重复调用幂等（released=false 不报错）。
func (s *Sidecar) AbandonWithdrawal(ctx context.Context, psbt []byte) (bool, error) {
	cctx, cancel := s.ctxHeavy(ctx)
	defer cancel()
	rsp, err := s.client.AbandonWithdrawal(cctx, &pb.AbandonWithdrawalRequest{Psbt: psbt})
	if err != nil {
		return false, err
	}
	return rsp.GetReleased(), nil
}

// BuildConsolidation 请求侧车把同一资产的多枚 minted seal 合并成一枚（共享 seal 脚本）。
// psbt 为空表示本轮未达阈值（no-op），不是错误。
func (s *Sidecar) BuildConsolidation(ctx context.Context, req *pb.BuildConsolidationRequest) (*pb.BuildConsolidationResponse, error) {
	cctx, cancel := s.ctxHeavy(ctx)
	defer cancel()
	return s.client.BuildConsolidation(cctx, req)
}

// FinalizeConsolidation 提交已签的合并 PSBT，返回 txid、新 seal outpoint 与交易字节。
func (s *Sidecar) FinalizeConsolidation(ctx context.Context, req *pb.FinalizeConsolidationRequest) (*pb.FinalizeConsolidationResponse, error) {
	cctx, cancel := s.ctxHeavy(ctx)
	defer cancel()
	return s.client.FinalizeConsolidation(cctx, req)
}

// AbandonConsolidation 放弃一笔未定稿的合并构建：释放其持久化 seal 预留并移除 pending 记录。
// 重复调用幂等（released=false 不报错）。
func (s *Sidecar) AbandonConsolidation(ctx context.Context, psbt []byte) (bool, error) {
	cctx, cancel := s.ctxHeavy(ctx)
	defer cancel()
	rsp, err := s.client.AbandonConsolidation(cctx, &pb.AbandonWithdrawalRequest{Psbt: psbt})
	if err != nil {
		return false, err
	}
	return rsp.GetReleased(), nil
}

// RegisterDepositScripts 把桥的用户 P2WSH 充值脚本登记下发给侧车（C4），返回侧车登记的**并集**
// （含别的节点推来的条目）。侧车不采信下发内容：逐条按自己的 tssPub 重新派生核对。
func (s *Sidecar) RegisterDepositScripts(ctx context.Context, req *pb.RegisterDepositScriptsRequest) (*pb.RegisterDepositScriptsResponse, error) {
	cctx, cancel := s.ctxHeavy(ctx)
	defer cancel()
	return s.client.RegisterDepositScripts(cctx, req)
}

// BuildSweep 请求侧车构造一笔扫集（把用户 P2WSH 上的充值 UTXO 归集回主池）。
// `input_count == 0` 表示当前没有值得扫的（未达阈值/确认数），不是错误。
func (s *Sidecar) BuildSweep(ctx context.Context, req *pb.BuildSweepRequest) (*pb.BuildSweepResponse, error) {
	cctx, cancel := s.ctxHeavy(ctx)
	defer cancel()
	return s.client.BuildSweep(cctx, req)
}

// FinalizeSweep 提交已签的扫集 PSBT：侧车重新核对不变式（输出必须全回主池）后返回交易字节。
func (s *Sidecar) FinalizeSweep(ctx context.Context, req *pb.FinalizeSweepRequest) (*pb.FinalizeSweepResponse, error) {
	cctx, cancel := s.ctxHeavy(ctx)
	defer cancel()
	return s.client.FinalizeSweep(cctx, req)
}

// ParseBtcTx 解析 BTC 交易是否携带 RGB 承诺。
func (s *Sidecar) ParseBtcTx(ctx context.Context, req *pb.ParseBtcTxRequest) (*pb.ParseBtcTxResponse, error) {
	cctx, cancel := s.ctx(ctx)
	defer cancel()
	return s.client.ParseBtcTx(cctx, req)
}

// ParseInvoice 让侧车解析 RGB invoice（transports / expiry / assignment_name 等），
// Go 侧不做任何 RGB 解析。
func (s *Sidecar) ParseInvoice(ctx context.Context, req *pb.ParseInvoiceRequest) (*pb.ParsedInvoiceResponse, error) {
	cctx, cancel := s.ctx(ctx)
	defer cancel()
	return s.client.ParseInvoice(cctx, req)
}
