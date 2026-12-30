package rgb20

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

// Config RGB20 适配器配置（由 neutrino 主包的 rgb20Config 映射而来）。
type Config struct {
	// SidecarAddr 侧车地址（unix socket 或 tcp host:port）。
	SidecarAddr string
	// SidecarAuthToken 侧车 gRPC bearer token（环境变量 RGB_SIDECAR_AUTH_TOKEN 同值）。
	// 空则回退到环境变量；两者都空且未开 RGB_SIDECAR_ALLOW_INSECURE 时拒绝连接（fail-closed）。
	SidecarAuthToken string
	// TestListen **仅测试用**监听地址（127.0.0.1:port 或 unix 路径），且必须同时打开
	// TestSignPsbt；生产留空。它只提供 E2E 的 sign-psbt 端点，桥不对外提供任何 HTTP API。
	TestListen string
	// TransportEndpoint 写进充值 invoice 的公网标准 transport endpoint
	// （如 `rpcs://gw.example.com/0.2/json-rpc`）。空 = invoice 不携带 transports。
	TransportEndpoint string
	// TransportGateway 桥轮询 consignment 的内网 RGB HTTP JSON-RPC 网关地址
	// （如 `http://gw:8080/0.2/json-rpc`）。空 = 不启用网关轮询。
	//
	// 与 TransportEndpoint 相互独立：前者是付款方看到的公网字符串，后者是桥自己使用的
	// 内网地址；两者可以相同，也可以经不同的入口指向同一台网关。
	TransportGateway string
	// GatewayToken /bridge/* 接口的 bearer token（充值请求流与 invoice 回写）。
	// 与 TransportGateway 同时配置才会订阅充值请求；空 = 不订阅（旧的自定义入口已删除）。
	GatewayToken string
	// GatewayMetricsInterval 主动推送运行指标到网关的间隔。<=0 = 关闭；
	// 未配置时由 neutrino 主包填入默认值（30s）。
	GatewayMetricsInterval time.Duration
	// NodeID 本节点在网关指标视图里的稳定标识（chain title + hostname + rank）。
	// 空则由适配器回退到 ChainTitle。
	NodeID string
	// ChainTitle 本链 Title：充值请求的签名消息里包含它，桥在出票前用它验签
	// （权威校验仍在铸造时的链上执行）。必须与网关的 chain-title 一致。
	ChainTitle string
	// ChangeAddress 提现找零地址（TSS P2WPKH 地址）。
	ChangeAddress string
	// Contracts 注册的 RGB20 资产合约。
	//
	// 这里**没有**默认精度：精度不是配置，而是合约自己的声明（见 ContractPrecisions）。
	Contracts []Contract
	// MinConfirmations 充值铸造所需 BTC 确认数（默认与桥的 blockConfirmations 对齐）。
	MinConfirmations uint32
	// ConsignmentPublish 提现 consignment 的外部交付配置（空 url = 只本地保存）。
	ConsignmentPublish ConsignmentPublishConfig
	// HeaderRelayConfirmations 中继提交头链时**保留的确认深度** B
	// （= [rpc.sub.light.neutrino].blockConfirmations，默认 6）。
	//
	// 头链提交只到 best - B（neutrino/bitcoin.go 的 btcConfirmedHeight），因此中继提交任何东西的
	// 那一刻，链上可见的头链 tip 至多到 best - B。充值提交前的本地深度门控
	// （deposit.go 的 checkSubmitDepth）用它把链上判据换算成本地判据：
	//
	//	链上：canonical tip >= H + N - 1   （H = 付款交易高度，N = 链上 minBtcConfirmations）
	//	本地：best         >= H + B + N - 1
	//
	// 0 = 未配置（等价于"头链不保留深度"，只影响门控的保守程度，不影响链上校验）。
	HeaderRelayConfirmations uint32
	// AllowInsecureTransports 仅测试/本地：允许用户 invoice 携带 http/rpc transport 并放行
	// 内网/loopback 目标（默认 false：只允许 https/rpcs 且拒绝 loopback/私有/metadata IP）。
	AllowInsecureTransports bool
	// AllowInsecureGatewayHTTP 显式允许 transportGateway 与 consignmentPublish.url 使用明文
	// http/rpc（默认 false）。
	AllowInsecureGatewayHTTP bool
	// AllowInsecureSidecarTCP 显式允许对非 loopback TCP 侧车地址使用明文 gRPC（默认 false）。
	// unix socket 与 loopback 始终允许。
	AllowInsecureSidecarTCP bool
	// WithdrawDeliveryMaxAttempts 单次提现 consignment 交付的最大总尝试次数（默认 5）。
	WithdrawDeliveryMaxAttempts int
	// TestSignPsbt 是否允许"无提现上下文的 PSBT 签名"（E2E 的 sign-psbt 测试端点用）。
	//
	// 该能力等于"用 TSS 组私钥签任意 PSBT"：签名节点无法对被签内容做任何提现核对，因此
	// **生产环境必须为 false**（默认 false），只有 E2E/regtest 部署显式打开。打开时协调者侧
	// 的 HTTP 端点与签名节点侧的通知处理都会放行，并在此路径上打 WARN 日志。
	TestSignPsbt bool
	// Safety 节点本地（不参与共识）的安全开关。
	Safety SafetyConfig
}

// SafetyConfig is the node-local kill switch surface. These values are not consensus state:
// they only decide whether *this* node takes on new work, and an operator can change them
// without a governance round. Money that has already left the bridge (broadcast withdrawals,
// on-chain confirms) is not affected — only new settlement work stops.
type SafetyConfig struct {
	// DisableDeposits stops this node from signing/submitting new mints. Deposits already in
	// flight stay in the local receive store and resume after the switch is cleared.
	DisableDeposits bool `json:"disableDeposits"`
	// DisableWithdrawals stops this node from starting new withdrawal settlements. Broadcast
	// withdrawals are still confirmed (the money has already moved).
	DisableWithdrawals bool `json:"disableWithdrawals"`
	// MaxPayoutMismatchBurns trips the automatic withdrawal breaker once this many distinct
	// burns were refused with a payout mismatch. 0 keeps the default (3); a negative value
	// disables the breaker.
	MaxPayoutMismatchBurns int `json:"maxPayoutMismatchBurns"`
}

// Contract 一个 RGB20 资产的合约注册项。
//
// 精度不在这里：它是合约声明的事实（ContractPrecisions 从侧车读），不是可以手填的配置。
// 提现手续费也不在这里：它读链上 rgbx 治理配置的 rgb20WithdrawFee（按 symbol），见
// Adapter.WithdrawFeeFor。
type Contract struct {
	Symbol        string `json:"symbol"`        // chain33 侧资产符号，如 RGB20_USDT（Registry 索引键）
	SidecarSymbol string `json:"sidecarSymbol"` // 侧车发行资产符号，如 USDT；空则回退 Symbol
	AssetID       string `json:"assetId"`       // rgb:...
	MinDeposit    int64  `json:"minDeposit"`    // 最小充值（最小单位）
	MinWithdraw   int64  `json:"minWithdraw"`   // 最小提现（最小单位）
}

// sidecarAssetSymbol 返回调用侧车 RPC 时使用的资产符号。
func (c *Contract) sidecarAssetSymbol() string {
	if c != nil && c.SidecarSymbol != "" {
		return c.SidecarSymbol
	}
	if c != nil {
		return c.Symbol
	}
	return ""
}

// FeeInputCandidate 是 btcwallet 为 RGB20 提现**预留并锁定**的一笔主池（TSS 脚本）BTC 费输入
// 候选，由桥下发给侧车（BuildWithdrawalRequest.fee_input_candidates）。
//
// scriptPubKey / amount 是权威值：BIP143 的 sighash 把 prevout 面额算进被签消息，侧车据此填充
// PSBT，不再回读钱包。侧车只允许从这些候选中补充额外 BTC 费输入 —— 主池 UTXO 的选择与锁定只由
// Go 侧 btcwallet 负责一处，避免 BTC 提现与 RGB 提现各自选到同一笔 UTXO。
type FeeInputCandidate struct {
	Outpoint string // "txid:vout"
	PkScript []byte // 该 UTXO 的 pkScript（主池 TSS P2WPKH）
	Amount   int64  // sat
}

// Registry 合约注册表（按 symbol 索引）。
type Registry struct {
	mu        sync.RWMutex
	contracts map[string]*Contract
}

func newRegistry(contracts []Contract) *Registry {
	reg := &Registry{contracts: make(map[string]*Contract, len(contracts))}
	for i := range contracts {
		c := contracts[i]
		if c.Symbol != "" {
			reg.contracts[c.Symbol] = &c
		}
	}
	return reg
}

// Register 注册合约。
func (r *Registry) Register(c *Contract) {
	if c == nil || c.Symbol == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *c
	r.contracts[c.Symbol] = &cp
}

// Get 按 symbol 取合约。
func (r *Registry) Get(symbol string) (*Contract, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.contracts[symbol]
	if !ok {
		return nil, false
	}
	cp := *c
	return &cp, true
}

// IsRegistered 判断 symbol 是否已注册的 RGB20 合约。
func (r *Registry) IsRegistered(symbol string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.contracts[symbol]
	return ok
}

// Symbols 返回全部已注册的合约符号（chain33 侧符号）。
func (r *Registry) Symbols() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.contracts))
	for symbol := range r.contracts {
		out = append(out, symbol)
	}
	return out
}

// Chain33Bridge 是 rgb20 适配器回连 neutrino 主包所需的链上/签名接口。
// 由 neutrino 主包实现，注入适配器（避免 rgb20 -> neutrino 的导入环）。
type Chain33Bridge interface {
	// GetMainChainHeight 返回主链最新高度。
	GetMainChainHeight() int64
	// BuildSpvProof 构造付款 BTC 交易的存在性证明（SPV，对 lightclient 头）。
	BuildSpvProof(txid string) (*SpvProof, error)
	// VerifyDepositSpv 签名节点独立验证充值 SPV 证明（对 lightclient 头）。
	// 实现方必须同时拒绝非规范编码的 TxData（尾部多余字节，A3）：txid 口径的 SPV 本身
	// 无法区分"同一笔交易的另一份编码"，见 neutrino/rgb20deposit.go。
	VerifyDepositSpv(proof *rtypes.BtcTxProof) error
	// VerifyDepositSpvWithConfirmations 同 VerifyDepositSpv，并返回：
	//   - 规范编码付款交易的 txid（标准显示顺序 hex，与侧车/链上 outpoint 的 txid 口径一致）；
	//   - 该 BTC 头在**链上 lightclient canonical 视图**下的确认数（tipHeight - height + 1），
	//     供签名节点核对确认深度（validator 节点没有本地 neutrino best，不能依赖本地区块视图）。
	VerifyDepositSpvWithConfirmations(proof *rtypes.BtcTxProof) (txid string, confirmations uint64, err error)
	// SubmitDeposit 提交 rgbx Deposit 交易（RGB20 分支：验 thresholdSig 后铸造）。
	SubmitDeposit(dep *rtypes.DepositAsset) error
	// SubmitConfirm 提交 rgbx Confirm 交易（RGB20 提现确认销毁）。
	SubmitConfirm(confirm *rtypes.ConfirmTx) error
	// SignDepositMessage 执行 rgb20-deposit TSS 签名轮次，返回阈值签名（DER）。
	SignDepositMessage(payload *DepositSignPayload) ([]byte, error)
	// SignPsbt 通过 TSS 组对 RGB20 提现 PSBT 签名，并把提现上下文（chain33 提现哈希、金额、
	// 费率、同步高度门槛、收款 invoice、consignment）一并下发给 TSS 组，供签名节点独立核对
	// （E11：签名节点必须拿到上下文才可能执行 ValidateWithdrawPsbt；缺上下文的签名一律拒签）。
	SignPsbt(req *WithdrawSignRequest) ([]byte, error)
	// SignPsbtTestOnly 仅 E2E 的 sign-psbt 测试端点使用：**无提现上下文**，签名节点不做任何
	// 提现核对就直接参与 CGGMP 组签名。生产提现路径永远不走这里（见 Config.TestSignPsbt）。
	SignPsbtTestOnly(psbtBytes []byte) ([]byte, error)
	// BtcBestHeight 返回本节点 BTC 视图的 best height（中继自己的头链视图，与头链提交同源）。
	// 充值提交前的本地深度门控用它算"提交那一刻链上可见 tip 到哪"；取不到时返回错误（门控 fail-closed）。
	BtcBestHeight() (uint64, error)
	// RgbxMinBtcConfirmations 返回链上 rgbx 执行器生效的最小 BTC 确认数 N（B8）。
	// 中继不镜像这个值，直接向链上查询（N 的单一真相 = [exec.sub.rgbx].minBtcConfirmations）；
	// 查询失败时返回错误（门控 fail-closed）。
	RgbxMinBtcConfirmations() (uint64, error)
	// BroadcastTx 广播已签提现交易（由 neutrino 主包实现，走 btcwallet）。
	BroadcastTx(psbtSigned []byte, txid string) error
	// Rgb20WithdrawFeeRate 返回指定资产本笔 RGB20 提现使用的 BTC 矿工费率（sat/vB）。
	//
	// RGB20 提现不接受用户自带费率：链上该字段必须为 0，由桥在这里选一个费率并下发给
	// 侧车构建、签名轮次。实现方按 estimatesmartfee（6 个确认目标）估算，再夹到
	// [1, Rgb20WithdrawMaxFeeRate(symbol)]（该资产生效的治理上限；资产记录优先、未配置
	// 回落全局，仍未配置时用内置默认上限），因此协调者构建时使用的费率是确定的。签名
	// 节点不要求与自己的估算相等（估算是本地读数），只核对声称费率与实际生效费率都落在
	// 同一区间。
	Rgb20WithdrawFeeRate(symbol string) int64
	// Rgb20WithdrawMaxFeeRate 返回指定资产本机视图下的提现费率上限（sat/vB），即链上治理
	// 配置的 withdrawMaxFeeRateSatPerVbyte（资产记录非 0 优先，否则回落全局记录；未配置时
	// 用内置默认值，见实现方）。用于协调者自检与签名节点核对"实际生效费率 ≤ 治理上限"。
	Rgb20WithdrawMaxFeeRate(symbol string) int64
	// ReserveWithdrawFeeInputs 通过 btcwallet 为 RGB20 提现预留（LeaseOutput）主池费输入候选。
	//
	// 实现方（neutrino 主包）必须：
	//   - 用 btcwallet 的 listUnspent（已排除 RGB seal）列出主池 UTXO；
	//   - 按确定顺序选取并锁定**足够覆盖最坏情况**的 UTXO（链上最大费率 × 有界输入数）；
	//   - 返回候选（含 outpoint / 脚本 / 面额），失败时释放已锁定的部分。
	// 侧车只会从返回集合里取费输入；拿不到足够的候选时调用方必须自行失败，不能退回"自己挑"。
	ReserveWithdrawFeeInputs(symbol string, feeRate int64) ([]*FeeInputCandidate, error)
	// ReleaseWithdrawFeeInputs 释放 ReserveWithdrawFeeInputs 预留的候选锁（幂等）。
	// 未被侧车使用的候选应立即释放；已使用的保留到 broadcast/放弃（与既有 lease 生命周期一致）。
	// seal 合并（consolidation）复用同一个释放入口。
	ReleaseWithdrawFeeInputs(candidates []*FeeInputCandidate)
	// LeaseWithdrawFeeInputs 为 sticky 重放返回的**旧费输入**（不在本次候选集合里的 outpoint）
	// 按 outpoint 精确重新取得主池 lease（校验未花、仍属主池 TSS、未被其它路径租用）。
	// 任一 outpoint 不可用即返回错误（调用方在签名前失败）；成功后返回的候选须由调用方在
	// 失败路径上经 ReleaseWithdrawFeeInputs 释放（与普通候选同一生命周期）。
	LeaseWithdrawFeeInputs(outpoints []string) ([]*FeeInputCandidate, error)
	// ReserveConsolidationFeeInputs 为指定资产的 seal 合并预留主池费输入候选。与提现同一个
	// 费池、同一条约束（只由 Go 侧 btcwallet 选池/锁池），但金额目标按 maxInputs 枚 P2WSH
	// seal 输入 + 有界费输入的最坏体积计算；费率上限按该资产生效配置取值。
	ReserveConsolidationFeeInputs(symbol string, feeRate int64, maxInputs uint32) ([]*FeeInputCandidate, error)
	// SignConsolidatePsbt 通过 TSS 组对一笔 seal 合并 PSBT 签名。签名节点独立核对
	// "输入正是那组 seal、输出只有一枚共享 seal 脚本 + 主池找零、费率在 [1, 治理上限]"后参与签名
	// （见 Adapter.ValidateConsolidatePsbt）。
	SignConsolidatePsbt(req *ConsolidateSignRequest) ([]byte, error)
	// RgbSealPoolPkScript 返回共享 seal 脚本的 34 字节 P2WSH program（由本节点 TSS 群公钥 +
	// 固定 label 派生）。签名节点用它核对合并输出，不采信协调者下发的脚本。
	RgbSealPoolPkScript() []byte
	// WithdrawState 返回该笔提现落盘的本地状态（空 = 从未处理到广播；见 neutrino 的
	// withdrawStateBucket）。RGB20 提现用它做与 BTC 侧同构的状态门：状态非空说明本笔已经走到过
	// 广播，此时若 sticky seal 记录为空，重新选 seal 构建就是 E9 的双付形态，必须停下。
	WithdrawState(chain33Hash []byte) []byte
	// WithdrawPaymentKnown 判断该笔提现的已签名付款是否已经广播/上链/对节点可知：本地终态
	// 状态（broadcasted/confirmed）、广播后落盘的 signed tx 重播记录，或该 txid 对全节点 RPC
	// 可见（txKnownToNode）。sticky 重放时若为 true，旧费输入被那笔交易花掉是预期结果，不得
	// 再要求在未花列表里重新租用，应继续走幂等 Sign/Finalize/BroadcastTx。
	WithdrawPaymentKnown(chain33Hash []byte, txid string) bool
	// TSSAddress 返回桥 TSS 的 P2WPKH 地址（regtest bcrt1…/testnet tb1…/mainnet bc1…）。
	// RGB20 提现的找零地址；config.changeAddress 留空时据此自动填充。
	TSSAddress() string
	// TSSPkScript 返回桥 TSS P2WPKH 输出的 pkScript（16 进制? 不，raw bytes）。
	// 签名节点交叉核对提现 PSBT 时，用它判断额外输入/找零输出是否受桥（TSS）控制。
	TSSPkScript() []byte
	// SignSweepPsbt 通过 TSS 组对一笔**扫集** PSBT 签名（C4）。
	//
	// 与 SignPsbt（提现）的差别在于可核对的东西：提现能拿链上 pending 当真值逐项比对，扫集没有
	// 任何链上上下文可对，所以签名节点改为核对"这笔交易有没有把桥的钱挪出桥"——每个输入都是
	// 桥控制的已登记用户充值脚本、每个输出都回主池、手续费有上界（见 Adapter.ValidateSweepPsbt）。
	// 判据全部来自 PSBT 与本节点自己的事实，不采信协调者的任何声称值。
	SignSweepPsbt(psbtBytes []byte) ([]byte, error)
	// BroadcastRawTx 广播一笔已定稿的原始交易（扫集用；提现走 BroadcastTx 是因为它还要登记
	// txid↔chain33 提现哈希的映射与 pending 确认跟踪，扫集两者都不需要）。
	BroadcastRawTx(rawTx []byte, txid string) error
	// IsUserDepositScript 判断某个输出脚本是否为**已登记**的用户 P2WSH 脚本（BTC 充值脚本
	// 或每用户 RGB seal 脚本），返回其 userID（= chain33 充值地址串）。
	//
	// 这类脚本同样受桥（TSS 群钥）控制 —— 脚本里的 `<tssPub>` 就是群公钥，花费需要 CGGMP 组签名
	// —— 因此签名节点交叉核对输入归属时必须接受它们；反过来，**未登记**的 P2WSH 一律不接受
	// （登记与否是签名节点自己的判断，不采信协调者下发的 PSBT 自称）。
	IsUserDepositScript(pkScript []byte) (string, bool)
	// IsBtcDepositScript 判断某个输出脚本是否为已登记的 **BTC 充值**脚本（不含 RGB seal 脚本）。
	// 扫集的输入只允许这类脚本：RGB seal 上的 UTXO 承载 RGB 状态，扫走它会直接丢状态。
	IsBtcDepositScript(pkScript []byte) (string, bool)
	// RgbSealPkScript 按 (userID, 本节点当前有效的 BTC TSS 群公钥) 派生该用户的 RGB seal
	// pkScript（34 字节 v0 P2WSH program）。它就是开票（CreateReceive）命名的那份脚本。
	//
	// 实现方取自本节点的 TSS 群公钥；该公钥在启动自检时已与链上 BTC CrossChainInfo.pubkey
	// 对齐（见 client.checkTssShareAgainstChain），因此与链上执行器的派生同源。
	RgbSealPkScript(userID string) ([]byte, error)
	// RgbSealPkScripts 返回该用户在当前链上窗口内每一代（当前代 + 仍在换代过渡窗口内的历史代）
	// 派生出的 RGB seal pkScript；当前代在前。已退休 / 未激活的代不返回。
	//
	// 充值路径用它核对 consignment 的收款 seal：链上按 activeGenerationsAt 接受过渡窗口内的任一
	// 代，桥必须能核对并签名同一窗口内的老代 seal；窗口本身仍以链上为准。纯派生，不改动 watch 集。
	RgbSealPkScripts(userID string) ([][]byte, error)
	// EnsureRgbSealScript 派生该用户当前代的 RGB seal pkScript，并确保桥/侧车的 watch 集已经登记
	// 该脚本（幂等）。CreateReceive 用它作为 invoice beneficiary：侧车只有扫描到这个脚本的 UTXO，
	// 才能把充值 seal 从 pending-mint 推进到 minted（提现选 seal 的前提）。
	//
	// RGB20 充值不要求用户绑定 BTC 充值地址，所以登记由发 invoice 触发，而不是
	// ensureUserDepositScript。开票始终使用当前代；只有充值兑现路径需要接受过渡窗口内的老代。
	EnsureRgbSealScript(userID string) ([]byte, error)
	// RgbSealScriptUser 按脚本反解出登记的 RGB seal 归属；未登记或类别不是 RGB seal 时 ok=false。
	// 充值路径用它把侧车报的 recipient_seal_script 反查回 userID，再与 DepositAddress 绑定。
	RgbSealScriptUser(pkScript []byte) (string, bool)
}

// RGB20Adapter 是 neutrino 主包使用的适配器接口。
type RGB20Adapter interface {
	// Connect 建立侧车 gRPC 连接（所有节点：签名节点用只读校验）。
	Connect(ctx context.Context) error
	// Start 启动充值轮询 + HTTP（官方节点）。
	Start(ctx context.Context) error
	Stop()
	// IsConnected 侧车连接是否已建立。
	IsConnected() bool
	// Sidecar 返回底层侧车客户端（用于签名节点只读校验）。
	Sidecar() *Sidecar
	// ContractPrecisions 返回每个已注册合约**声明**的精度（chain33 侧符号为键），
	// 合约没声明精度 / 侧车不认识它时以 ErrContractPrecisionUnusable 拒绝。
	// 调用方（neutrino 主包）拿它与链上 crossChainInfo.precision 比对，并把值回填上链。
	ContractPrecisions(ctx context.Context) (map[string]uint32, error)
	// ContractAssets 返回每个已注册合约的身份（contractId / schemaId）与声明精度；
	// 链上 crossChainAssetMeta 回填需要这三项一起提交。
	ContractAssets(ctx context.Context) (map[string]ContractAsset, error)
	// IsKnownRgbTxid 判断 txid 是否为已知 RGB 交易（充值收款 / 提现交易），
	// btcwallet.analyzeTransaction 分类排除用。
	IsKnownRgbTxid(txid string) bool
	// IsSealOutpoint 判断 outpoint 是否为已登记 RGB seal（含 pending-mint），
	// btcwallet.listUnspent 排除用。
	IsSealOutpoint(outpoint string) bool
	ReceiveStore() *ReceiveStore
	Seals() *SealIndex
	Registry() *Registry
	// Bridge 返回注入的链上桥接实现（可为空，测试用 mock）。
	Bridge() Chain33Bridge
	SetBridge(b Chain33Bridge)
	// ValidateDepositConsignment 签名节点对 rgb20-deposit 消息做独立校验。
	ValidateDepositConsignment(payload *DepositSignPayload) error
	// ValidateWithdrawPsbt 签名节点对 rgb20 提现 PSBT+consignment 做交叉核对（BL-4/HR-3）。
	ValidateWithdrawPsbt(req *ValidateWithdrawRequest) error
	// BuildDepositSignMessage 构造 rgb20-deposit 签名消息（主节点侧）。
	BuildDepositSignMessage(rec *ReceiveRecord, consignment []byte, blockHeight uint64, blockHash string, txIndex uint32) (*DepositSignPayload, error)
	// RecordEvent 投递一条审计事件到网关账本（未配置网关时为空操作）。
	RecordEvent(kind, key string, payload map[string]any)
	// WithdrawalsBlocked 返回本地禁止新提现结算的原因（空 = 允许）。
	WithdrawalsBlocked() string
	// DepositsDisabled 返回本地是否禁止新的充值铸造。
	DepositsDisabled() bool
}

// 编译期断言：*Adapter 满足 RGB20Adapter 接口。
var _ RGB20Adapter = (*Adapter)(nil)

// Adapter RGB20 适配器实现。
type Adapter struct {
	sidecar  atomic.Pointer[Sidecar]
	store    KVStore
	receives *ReceiveStore
	seals    *SealIndex
	reg      *Registry
	cfg      Config
	bridge   Chain33Bridge
	// withdrawFeeSource 返回某链上资产符号的提现手续费（该资产最小单位，0 = 不收费）。
	// 由 neutrino 主包注入（读链上 rgbx 治理配置的 rgb20WithdrawFee，按 symbol）；
	// nil 时一律返回 0 = 不收费（应发额 = pending，仍做金额精确比对）。
	// 查询失败且无缓存时返回 error：调用方拒签/拒绝构建，不折叠成 0。
	withdrawFeeSource func(symbol string) (int64, error)
	// depositSigs 已签充值的落盘产物（签名轮次的产出：提交失败/深度不够时只重发，见 deposit.go 与
	// depositsig.go）。
	depositSigs *DepositSignatureStore
	// depositNotes 充值重试路径的日志限流（30s 轮询会把同一个状态反复带回来，同一个 key 只报一次）。
	depositNotes *depositNoteOnce
	// events 网关审计账本的投递器（未配置网关时为 nil）。
	events *eventRecorder
	// breaker 提现自动熔断（见 withdrawBreaker）。
	breaker *withdrawBreaker
	// metrics 进程生命周期内的事件计数器（见 metrics.go）。
	metrics *bridgeMetricCounters
	// startedAt 适配器构造时间，用于快照的 uptime_seconds。
	startedAt time.Time

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// publishClient consignment 上传复用的 HTTP 客户端（超时来自配置）。
	publishClient *http.Client

	// withdrawMu 提现串行（一次只处理一笔，避免并发花同一 seal）。
	withdrawMu sync.Mutex
	// stickySealMu 串行 sticky seal 记录的「读-比对-写」（两个调用方各自都在提现串行区内，
	// 这层锁只保证记录本身不会被交叉读改写）。**不可跨签名/构建调用持有**：它只保护记录。
	stickySealMu sync.Mutex
	// withdrawReleaseMu 串行「释放一笔已 released 提现的侧车占用」（ReleaseWithdrawBuild），
	// 避免自动对账与手工 abandon 路径并发对同一 PSBT 重复调用 AbandonWithdrawal。
	withdrawReleaseMu sync.Mutex
	// startupRecoveryDone is closed once the Start goroutine has completed its one-time
	// orphaned-consolidation recovery; tests wait on it to avoid racing fixture writes
	// against the startup recovery pass.
	startupRecoveryDone chan struct{}
	startupRecoveryOnce sync.Once
}

// NewAdapter 构造适配器。
func NewAdapter(cfg Config, store KVStore) (*Adapter, error) {
	if cfg.SidecarAddr == "" {
		return nil, fmt.Errorf("rgb20 sidecar addr empty")
	}
	if err := ValidateGatewayEndpoint(cfg.TransportGateway, cfg.AllowInsecureGatewayHTTP); err != nil {
		return nil, err
	}
	if err := ValidateConsignmentPublishEndpoint(cfg.ConsignmentPublish.URL, cfg.AllowInsecureGatewayHTTP); err != nil {
		return nil, err
	}
	if err := ValidateSidecarAddr(cfg.SidecarAddr, cfg.AllowInsecureSidecarTCP); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	a := &Adapter{
		cfg:                 cfg,
		store:               store,
		receives:            newReceiveStore(store),
		seals:               newSealIndex(store),
		reg:                 newRegistry(cfg.Contracts),
		ctx:                 ctx,
		cancel:              cancel,
		depositNotes:        newDepositNoteOnce(),
		metrics:             newBridgeMetricCounters(),
		startedAt:           time.Now(),
		startupRecoveryDone: make(chan struct{}),
		// 上传是旁路：客户端只服务 consignment 交付，超时按配置（默认 10s）；复用
		// 网关共享客户端（不跟随重定向、连接/响应头有界），避免 bearer token 被重定向转发。
		publishClient: newGatewayHTTPClient(cfg.ConsignmentPublish.timeout()),
	}
	// 已签充值的落盘产物：与 receive/seal 共用同一个 KVStore（不引入新存储引擎）。metrics
	// 必须在 load() 之前传入，否则启动时被隔离的坏条目不会计入 quarantine 指标。
	a.depositSigs = newDepositSignatureStore(store, a.metrics)
	// 审计事件投递：与充值轮询共用 gateway 配置；未配置网关时为空，记录全部变成空操作。
	// metrics 在后台 goroutine 启动前传入，避免首轮 drain 与赋值竞态。
	a.events = newEventRecorder(cfg, store, a.metrics)
	a.breaker = newWithdrawBreaker(cfg.Safety.MaxPayoutMismatchBurns)
	return a, nil
}

// Connect 建立侧车 gRPC 连接（unix socket 优先）。所有节点都需要（签名节点只读校验）。
//
// 连接成功后**立刻读一次合约精度**（见 ContractPrecisions）并校验其可用性，只有通过才把连接挂上：
// 于是 `IsConnected()`（提现/充值轮询等所有业务的入口）成立时，合约精度一定已经读过并可用 ——
// 否则会存在一个"业务已经在动钱、精度还没核对"的窗口。合约侧的**静态分歧**（合约没声明精度、
// 侧车不认识该合约）以 ErrContractPrecisionUnusable 返回，由调用方 fail-closed 拒绝启动；
// 其余错误（侧车暂时连不上/查询失败）返回普通 error，调用方按可重试处理。
//
// 注意这里只做**本地**判定（精度是否存在、是否在链上口径内）。与链上记录是否一致由
// neutrino 包在侧车连上之后单独做（见 ensureCrossChainAssetPrecisions）—— 那一步要用到主链，
// 不属于本适配器的职责。
func (a *Adapter) Connect(ctx context.Context) error {
	if a.sidecar.Load() != nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	sc, err := NewSidecar(ctx, SidecarConfig{
		Addr:             a.cfg.SidecarAddr,
		AuthToken:        a.cfg.SidecarAuthToken,
		AllowInsecureTCP: a.cfg.AllowInsecureSidecarTCP,
	})
	if err != nil {
		return err
	}
	a.sidecar.Store(sc)
	precisions, err := a.ContractPrecisions(ctx)
	if err != nil {
		// 核对没过就把连接摘掉：`IsConnected()` 的语义必须是"连上**且精度已核对**"，否则所有
		// 以它为入口的业务（提现/充值轮询）会在这段窗口里动钱。摘掉之后调用方要么重试
		// （暂时性失败），要么 fail-closed 拒绝启动（静态分歧，见 ErrContractPrecisionUnusable）。
		a.sidecar.CompareAndSwap(sc, nil)
		return err
	}
	log.Info("Connect rgb20 sidecar connected, contract precisions verified",
		"contracts", len(a.cfg.Contracts), "withDeclaredPrecision", len(precisions))
	return nil
}

// IsConnected 侧车连接是否已建立。
func (a *Adapter) IsConnected() bool {
	return a.sidecar.Load() != nil
}

// AssetIDForSymbol 返回某资产符号在本节点注册表里的合约 id（未配置/未知返回空）。
// 提现交叉核对用它钉住 consignment 与待提现资产的合约身份。
func (a *Adapter) AssetIDForSymbol(symbol string) string {
	if a == nil || a.reg == nil {
		return ""
	}
	c, ok := a.reg.Get(symbol)
	if !ok {
		return ""
	}
	return c.AssetID
}

// WithdrawInvoiceBinding 从用户提现 invoice 解析出的、必须与实际交付逐项绑定的字段。
type WithdrawInvoiceBinding struct {
	RecipientSealScript []byte // WitnessVout 收款脚本（PSBT 收款输出与 consignment recipient seal script 必须等于它）
	ContractID          string // invoice 指定的合约 id（空 = invoice 未指定；非空必须等于资产注册的 assetId）
	Amount              int64  // invoice 请求的资产金额（最小单位；0 = 未指定）
}

// ResolveWithdrawInvoice 用侧车解析用户 invoice 并取出收款脚本 / 合约 id / 金额。
// expectedAssetID 是本节点该提现资产的合约 id（权威值）；invoice 若声明了合约必须与它一致。
// 只支持 WitnessVout（与侧车 build_withdrawal 一致）：无 witness_script 一律拒绝（fail-closed）。
func (a *Adapter) ResolveWithdrawInvoice(invoice, expectedAssetID string) (*WithdrawInvoiceBinding, error) {
	if strings.TrimSpace(invoice) == "" {
		return nil, fmt.Errorf("withdraw invoice empty")
	}
	if strings.TrimSpace(expectedAssetID) == "" {
		return nil, fmt.Errorf("withdraw asset contract id not configured")
	}
	sc := a.sidecar.Load()
	if sc == nil {
		return nil, fmt.Errorf("sidecar unavailable")
	}
	parsed, err := sc.ParseInvoice(a.ctx, &pb.ParseInvoiceRequest{Invoice: invoice})
	if err != nil {
		return nil, fmt.Errorf("parse withdraw invoice: %w", err)
	}
	if len(parsed.GetWitnessScript()) == 0 {
		return nil, fmt.Errorf("withdraw invoice has no witness script (blinded invoices unsupported)")
	}
	cid := strings.TrimSpace(parsed.GetContractId())
	if cid == "" {
		return nil, fmt.Errorf("withdraw invoice must specify a contract id")
	}
	if cid != expectedAssetID {
		return nil, fmt.Errorf("withdraw invoice contract %s does not match asset contract %s", cid, expectedAssetID)
	}
	if parsed.GetAmount() <= 0 {
		return nil, fmt.Errorf("withdraw invoice must specify a positive amount, got %d", parsed.GetAmount())
	}
	return &WithdrawInvoiceBinding{
		RecipientSealScript: append([]byte(nil), parsed.GetWitnessScript()...),
		ContractID:          cid,
		Amount:              parsed.GetAmount(),
	}, nil
}

// Start 启动充值轮询 + HTTP（仅官方节点调用）。非阻塞：
// 后台等待侧车连接成功后自动启动轮询与 HTTP（侧车可能晚于本节点启动）。
func (a *Adapter) Start(ctx context.Context) error {
	// Best-effort consistency check against the gateway (chain title and bridge token). It runs
	// in the background with its own short deadline and never blocks or fails startup.
	if a.cfg.TransportGateway != "" && a.cfg.GatewayToken != "" {
		a.wg.Add(1)
		go a.runGatewaySelfCheck()
	}
	// Runtime metrics (#85) start independently of the sidecar connection: "sidecar unreachable"
	// is one of the states operators need to see, so the pusher must not wait for Connect.
	if a.cfg.TransportGateway != "" && a.cfg.GatewayToken != "" && a.cfg.GatewayMetricsInterval > 0 {
		a.wg.Add(1)
		go a.runMetricsPusher(a.cfg.GatewayMetricsInterval)
	}
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		defer a.startupRecoveryOnce.Do(func() { close(a.startupRecoveryDone) })
		// 等待侧车连接（Connect 由所有节点的后台 goroutine 建立，这里兜底重试）。
		for {
			if a.sidecar.Load() != nil {
				break
			}
			select {
			case <-a.ctx.Done():
				return
			case <-time.After(3 * time.Second):
				if err := a.Connect(ctx); err != nil {
					log.Debug("Start rgb20 connect retry", "err", err)
				}
			}
		}
		// Release any consolidation seal reservations left behind by a crash before normal
		// background work starts. Later Consolidate calls retry any failures.
		a.withdrawMu.Lock()
		a.recoverOrphanedConsolidations(a.ctx, a.sidecar.Load())
		a.withdrawMu.Unlock()
		a.wg.Add(1)
		go a.pollTransfers()
		if a.cfg.TransportGateway != "" {
			// 生产路径以网关为主；自定义上传端点（若同时配置）仍然保留。
			if a.cfg.TransportEndpoint == "" {
				log.Warn("rgb20 transportGateway is configured without transportEndpoint: invoices will not advertise a transport, so payers must learn the delivery address out of band",
					"gateway", a.cfg.TransportGateway)
			}
			a.wg.Add(1)
			go a.runTransportGatewayPolling()
		} else {
			if a.cfg.TransportEndpoint != "" {
				log.Warn("rgb20 transportEndpoint is configured but transportGateway is empty: invoices advertise a gateway this node will not poll; deposits must be delivered out of band",
					"endpoint", a.cfg.TransportEndpoint)
			}
			log.Info("rgb20 transportGateway not configured; using the custom consignment upload endpoint only")
		}
		if a.cfg.TransportGateway != "" && a.cfg.GatewayToken != "" && a.cfg.ChainTitle != "" {
			a.wg.Add(1)
			go a.runDepositRequestStream()
		} else if a.cfg.TransportGateway != "" {
			log.Warn("rgb20 deposit requests disabled: gatewayToken/chainTitle not configured",
				"gateway", a.cfg.TransportGateway)
		}
		if a.cfg.TestListen != "" {
			if !a.cfg.TestSignPsbt {
				// sign-psbt signs arbitrary PSBTs with the TSS group; never serve it implicitly.
				log.Error("rgb20 testListen ignored: testSignPsbt is disabled")
			} else {
				a.wg.Add(1)
				go a.serveTestHTTP(a.cfg.TestListen)
			}
		}
		log.Info("rgb20 adapter started", "sidecar", a.cfg.SidecarAddr)
	}()
	return nil
}

// Stop 关闭适配器。
func (a *Adapter) Stop() {
	a.cancel()
	a.wg.Wait()
	if a.events != nil {
		a.events.stop()
	}
	if sc := a.sidecar.Load(); sc != nil {
		_ = sc.Close()
	}
}

// RecordEvent queues one audit event for the gateway ledger. A nil recorder (no gateway
// configured) makes it a no-op. It never blocks the caller's money path.
func (a *Adapter) RecordEvent(kind, key string, payload map[string]any) {
	if a == nil {
		return
	}
	// Counters are updated here, at the single place every audit event passes through, so no
	// money-path call site has to know about metrics.
	a.metrics.inc(kind)
	a.events.record(kind, key, payload)
}

// WithdrawalsBlocked reports why this node must not start a new withdrawal settlement
// (node-local kill switch or the automatic breaker). An empty reason means "allowed".
func (a *Adapter) WithdrawalsBlocked() string {
	if a == nil {
		return ""
	}
	if a.cfg.Safety.DisableWithdrawals {
		return "withdrawals are disabled by the local safety configuration"
	}
	return a.breaker.tripReason()
}

// DepositsDisabled reports whether the node-local kill switch rejects new mints.
func (a *Adapter) DepositsDisabled() bool {
	return a != nil && a.cfg.Safety.DisableDeposits
}

func (a *Adapter) Sidecar() *Sidecar { return a.sidecar.Load() }

func (a *Adapter) IsKnownRgbTxid(txid string) bool {
	if a.receives == nil || txid == "" {
		return false
	}
	return a.receives.IsKnownRgbTxid(txid)
}

func (a *Adapter) IsSealOutpoint(outpoint string) bool {
	if a.seals == nil || outpoint == "" {
		return false
	}
	return a.seals.IsSealOutpoint(outpoint)
}

func (a *Adapter) ReceiveStore() *ReceiveStore { return a.receives }
func (a *Adapter) Seals() *SealIndex           { return a.seals }
func (a *Adapter) Registry() *Registry         { return a.reg }

// SetWithdrawFeeSource 注入提现手续费的取值来源（由 neutrino 主包接上链上 BridgeConfig）。
// fn 返回该资产最小单位的手续费；0 表示不收费（应发额 = pending，仍做金额精确比对）。
func (a *Adapter) SetWithdrawFeeSource(fn func(symbol string) (int64, error)) {
	a.withdrawFeeSource = fn
}

// WithdrawFeeFor 返回某个链上资产符号的提现手续费（该资产的最小单位）。
//
// 值来自注入的链上配置读取器（rgbx 治理的 rgb20WithdrawFee，按 symbol）。未注入、该符号
// 没有配置、治理未设置（0）都返回 0 = 不收费（应发额 = pending，仍做金额精确比对）。
// 配置查询失败且无上次成功缓存时返回 error。
func (a *Adapter) WithdrawFeeFor(symbol string) (int64, error) {
	if a.withdrawFeeSource == nil {
		return 0, nil
	}
	return a.withdrawFeeSource(symbol)
}

// ExpectedWithdrawPayout 算出本笔提现**应当发到用户手里**的精确资产金额，即
// `链上 pending 金额 − 该资产的手续费`（见 WithdrawFeeFor）。
//
//	configured 仅表示是否配置了非零手续费；payout 始终是精确应发额（无手续费时即 pending）。
//	err != nil：手续费查询失败（无缓存）、配置为负，或链上 pending 金额连手续费都不够
//	  （应发金额 ≤ 0）⇒ 这笔提现必须被拒绝，调用方原样上抛。
//
// 协调者与签名节点用**同一个**函数取值（各自读链上同一份治理配置），口径天然一致。
func (a *Adapter) ExpectedWithdrawPayout(symbol string, pendingAmount int64) (int64, bool, error) {
	fee, err := a.WithdrawFeeFor(symbol)
	if err != nil {
		return 0, false, err
	}
	if fee < 0 {
		return 0, false, fmt.Errorf("withdraw fee for %s is negative: %d", symbol, fee)
	}
	if pendingAmount <= fee {
		return 0, false, fmt.Errorf(
			"withdraw amount %d does not cover the configured withdrawal fee %d for %s",
			pendingAmount, fee, symbol)
	}
	return pendingAmount - fee, fee > 0, nil
}

func (a *Adapter) Bridge() Chain33Bridge     { return a.bridge }
func (a *Adapter) SetBridge(b Chain33Bridge) { a.bridge = b }

// TestSignEnabled 是否允许无上下文的 PSBT 签名（E2E 的 sign-psbt 测试端点）。默认关闭。
func (a *Adapter) TestSignEnabled() bool { return a.cfg.TestSignPsbt }

// FormatOutpoint 将 txid 与 vout 格式化为 "txid:vout"。
func FormatOutpoint(txid string, vout uint32) string {
	return fmt.Sprintf("%s:%d", txid, vout)
}
