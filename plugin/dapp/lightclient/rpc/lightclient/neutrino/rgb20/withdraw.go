package rgb20

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcwallet/walletdb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
)

var (
	// withdrawTxidBucket 保存 RGB20 提现交易 txid -> chain33 提现交易哈希 的映射。
	// 提现确认后按 txid 关联到 pending；放款交易本身仍带 `rgbx:withdraw:<burn>` 承诺。
	withdrawTxidBucket = []byte("rgb20-withdraw-txid")
	// withdrawStickySealBucket 保存 chain33 提现哈希 -> 绑定的 sticky seal outpoint。
	withdrawStickySealBucket = []byte("rgb20-withdraw-sticky-seal")
	// withdrawPsbtBucket 保存 chain33 提现哈希 -> BuildWithdrawal 返回的**未签名** PSBT。
	// 与 sticky seal 同一时机写入、同一键：侧车对未签名构建占住输入 seal（按未签名 BTC
	// txid），只有 Finalize 成功或 AbandonWithdrawal(psbt) 才释放；本记录让解锁/放弃路径
	// 在跨进程重启后仍能按 PSBT 调 AbandonWithdrawal 释放侧车占用与归档。
	withdrawPsbtBucket = []byte("rgb20-withdraw-psbt")
	// withdrawAbandonPendingBucket 保存"已构建但尚未落成 sticky 记录"的未签名 PSBT，键是
	// PSBT 的 sha256（值即 PSBT 字节）。BuildWithdrawal 成功时侧车已占住 seal 并写了构建归档；
	// 若后续校验/租约/落盘失败或进程崩溃，这份记录让 releaseWorker 周期重试 AbandonWithdrawal
	// 释放占用（不依赖链上终态：这些构建从未落 sticky、未签名、不会广播）。
	withdrawAbandonPendingBucket = []byte("rgb20-withdraw-abandon-pending")
)

// knownRgbWithdrawTxid 是已知 RGB txid 集合里"提现交易"的标记值（充值交易存的是 receiveID）。
// 确认交易只对提现带 consignment 哈希，因此需要把提现与充值收款区分开。
const knownRgbWithdrawTxid = "withdraw"

// WithdrawRequest RGB20 提现请求（对应 rgbx Withdraw 的 pending tx）。
type WithdrawRequest struct {
	Chain33TxHash []byte // Chain33 提现交易哈希
	Amount        int64  // 资产金额（最小单位）
	// FeeRate 已废弃、不再使用：RGB20 提现不接受用户费率（链上要求为 0），矿工费率由桥
	// 选择（见 Chain33Bridge.Rgb20WithdrawFeeRate）。保留字段只为兼容既有调用方。
	FeeRate          int64
	RecipientInvoice string // 用户 RGB 钱包 invoice
	AssetSymbol      string // RGB20_USDT
	TxBlockHeight    int64  // Chain33 提现交易高度（同步高度门槛基准）
}

// WithdrawResult 提现结果。
type WithdrawResult struct {
	Psbt          []byte
	Consignment   []byte
	Txid          string
	RecipientSeal string
	ChangeSeal    string
}

// WithdrawSignPayload 是 RGB20 提现签名轮次下发给 TSS 组的提现上下文（**协调者的声称值**）。
//
// 签名节点不能只信这些字段：金额/费率/高度门槛/收款 invoice 都必须与链上 pending（按
// Chain33TxHash 查得的真值）逐项比对，不一致即拒签（见 neutrino.handleRgb20WithdrawSign）。
// 之所以还要带上它们，是为了让"协调者声称什么"与"链上说什么"的偏离本身成为一个可判定的
// 拒绝理由，而不是默默按链上真值签（那会让签名节点对一笔自己没核对过的提现背书）。
type WithdrawSignPayload struct {
	Chain33TxHash    []byte `json:"chain33TxHash"`    // chain33 提现交易哈希
	Amount           int64  `json:"amount"`           // 资产金额（最小单位）
	FeeRate          int64  `json:"feeRate"`          // 桥选矿工费率（sat/vB，非用户输入）
	TxBlockHeight    int64  `json:"txBlockHeight"`    // chain33 提现交易高度（同步高度门槛基准）
	RecipientInvoice string `json:"recipientInvoice"` // 用户 RGB 钱包 invoice
}

// WithdrawSignRequest RGB20 提现签名请求（协调者 → TSS 组）：
// 提现上下文 + 待签 PSBT + consignment（签名节点独立校验所需的全部材料）。
type WithdrawSignRequest struct {
	WithdrawSignPayload
	Psbt        []byte
	Consignment []byte
}

// WithdrawSignReject 签名节点拒签回执（经 TSS 通知链回传协调者）。
//
// 只在**确定性拒签**（UnrecoverableWithdrawError）时发出：否则本节点拒签只表现为"组签名
// 超时"，协调者会把该笔当可重试、每秒重试刷屏。Class/Reason 由协调者还原成
// UnrecoverableWithdrawError 后走 retryRgb20Withdraw 的"停止重试"路径。
type WithdrawSignReject struct {
	Chain33TxHash []byte `json:"chain33TxHash"`
	Class         string `json:"class"`
	Reason        string `json:"reason"`
	Rejector      string `json:"rejector"` // 拒签节点的 peer id（协调者据此核对来源）
}

// ValidateWithdrawRequest RGB20 提现交叉核对请求（BL-4/HR-3，签名节点用）。
type ValidateWithdrawRequest struct {
	Psbt           []byte
	Consignment    []byte
	ExpectedAmount int64
	// ExpectedRecipientSeal 用户 invoice 解析出的收款脚本（raw pkScript）。提现路径必须非空：
	// 收款输出（vout 1，非 TSS）与 consignment 的 recipient seal script 都必须逐字节等于它（A1）。
	ExpectedRecipientSeal []byte
	// ExpectedAssetID 该提现资产的权威合约 id（本节点注册表/链上口径）；consignment 的 asset_id
	// 必须等于它（A1）。提现路径必须非空。
	ExpectedAssetID string
	// ExpectedInvoiceAmount invoice 声明的资产金额（0 = 未指定）。>0 时与 ExpectedPayout
	// 及 pending 金额核对，防止用另一金额的 invoice 顶替交付。
	ExpectedInvoiceAmount int64
	ExpectedClosedSeals   []string
	MinSyncedHeight       uint64
	// ExpectedWithdrawCommitment is the chain33 withdrawal burn tx hash that the BTC payout
	// transaction must commit to via `rgbx:withdraw:<hash>` OP_RETURN (the transaction's only
	// OP_RETURN; the RGB commitment itself lives in the vout-0 tapret P2TR host output, since
	// Bitcoin standardness allows at most one OP_RETURN). Required by callers (coordinator and
	// signing node); empty skips the check only for legacy direct callers.
	ExpectedWithdrawCommitment []byte
	// FeeRate sat/vB：协调者在签名轮次里声称的、本笔构建使用的桥选费率。签名节点据此核对
	// 提现交易手续费在合理范围（防桥自有费输入被超收），并结合 MaxFeeRate 核对实际生效费率。
	FeeRate int64
	// MaxFeeRate sat/vB：本机视图下的治理费率上限（签名节点用自己的链上治理配置填充，
	// 不采信协调者）。>0 时要求 PSBT 的实际生效费率 ≤ 该值；0 = 跳过该上界检查。
	MaxFeeRate int64
	// ExpectedPayout 本笔提现**应当发给用户的精确资产金额** = 链上 pending 金额 − 该资产配置的
	// 提现手续费（见 Adapter.WithdrawFeeFor / Adapter.ExpectedWithdrawPayout）。
	//
	// >0 时与「PSBT + consignment 体现的、离开桥控制的资产」**精确比对**，多给少给都拒：多给 =
	// 桥替用户垫了手续费（本功能要解决的就是它），少给 = 超收用户。之所以用精确相等而不是容忍区间：
	// 手续费是配置的固定值、两边都是最小单位，`pending − 手续费`精确可算，容忍区间只会给超收/少收
	// 留口子。手续费为 0 时 ExpectedWithdrawPayout 返回 pending 本身（仍 >0，精确比对照常生效）；
	// 0 仅表示调用方未指定应发额（旧直接调用方），此时跳过该项比对。
	ExpectedPayout int64
	// CheckSpentSeals 选填回调：在**全部交叉核对通过之后**、用同一份已验证事实同步调用，
	// 参数是本笔实际花掉且被 consignment 关闭的 RGB seal 集合（详见 spentSealsOf）。
	// 签名节点用它做 sticky seal 核对（E9-B）；协调者用它取回同一集合去记账。
	// 回调返回错误即整次校验失败（拒签），错误原样上抛。
	//
	// 之所以做成回调而不是让调用方再算一次：sticky 核对必须落在**这一份**已验证的
	// consignment 上，否则两次 ValidateConsignment 之间侧车状态可能变化（TOCTOU）。
	CheckSpentSeals func(spentSeals []string) error
}

// rgb20RecipientDustCap 合并（consolidation）共享 seal 输出的金额上限（sats）：合并把多个
// minted seal 汇成一个共享 seal 输出，其金额只承载 dust，其余 BTC 找零回 TSS。
const rgb20RecipientDustCap int64 = 100_000

// rgb20RecipientDust 是提现交易 vout 1 收款输出必须携带的固定 dust（sats）。侧车
// build_withdrawal_with_commitment 固定以 546 sat 支付收款输出（见 engine.rs），签名节点按
// 精确值核对，防止协调者借收款输出把桥的费池转给用户之外的脚本/金额。
const rgb20RecipientDust int64 = 546

// rgb20TapretHostDust 是提现交易 vout 0 tapret host 输出必须携带的固定 dust（sats）。它与侧车
// engine.rs 的 TAPRET_HOST_DUST 相同；签名节点按精确值核对，防止协调者借 host 输出把桥的费池
// 转给任意 P2TR 脚本（即使金额在 dust 上限内）。
const rgb20TapretHostDust int64 = 546

// rgb20TapretHostInternalKey 是侧车 tapret host 输出使用的 BIP341 NUMS x-only 内部键，与
// engine.rs 的 TAPRET_HOST_INTERNAL_KEY 逐字节相同（TapretFirst 关法下由 rgb_commit 用该内部键
// 加 tapret 叶子的 merkle root tweak 出最终 P2TR 输出键）。签名节点必须核对 PSBT 输出的
// tap_internal_key 就是它、且脚本输出键确实是该 NUMS 内部键按所提交 tap tree tweak 的结果，
// 否则协调者可以把 host 输出换成任意 P2TR（有已知私钥）脚本，把 dust 转走。
var rgb20TapretHostInternalKey = []byte{
	0x50, 0x92, 0x9b, 0x74, 0xc1, 0xa0, 0x49, 0x54, 0xb7, 0x8b, 0x4b, 0x60, 0x35, 0xe9, 0x7a,
	0x5e, 0x07, 0x8a, 0x5a, 0x0f, 0x28, 0xec, 0x96, 0xd5, 0x47, 0xbf, 0xee, 0x9a, 0xce, 0x80,
	0x3a, 0xc0,
}

// withdrawCommitmentPrefix is the OP_RETURN commitment prefix shared with the rgbx executor
// and the BTC withdrawal path: `rgbx:withdraw:<32-byte chain33 withdrawal tx hash>`.
const withdrawCommitmentPrefix = "rgbx:withdraw:"

// UnrecoverableWithdrawError 标记"重试永远不可能成功"的 RGB20 提现失败：链上 pending 指向的
// 状态在侧车已不存在（最典型的是账本被重建后资产被重新发行 → pending 的 invoice 编码的是老
// asset_id，而 asset id 由 genesis seal 派生，重试不可能"变回来"）；或者签名侧 sticky seal
// 与本笔实际花掉的 seal 不一致（见 unrecoverableClassStickySealMismatch）。调用方据此停止
// 重试并落盘状态，而不是每秒重试、无限刷屏。
//
// 注意：这不改变任何资金处置 —— 该 pending 会留在链上（用户已锁仓的资产如何处置属产品决策，
// 桥不做自动退款）。
type UnrecoverableWithdrawError struct {
	// Class 机器可判定的失败分类（如 "asset-contract-mismatch"），用于日志/状态检索。
	Class string
	// Reason 侧车给出的原始错误。
	Reason error
}

func (e *UnrecoverableWithdrawError) Error() string {
	return fmt.Sprintf("unrecoverable rgb20 withdrawal (%s): %v", e.Class, e.Reason)
}

func (e *UnrecoverableWithdrawError) Unwrap() error { return e.Reason }

// IsUnrecoverableWithdraw 判定 err 是否为不可恢复的提现失败，并返回其分类。
func IsUnrecoverableWithdraw(err error) (string, bool) {
	var e *UnrecoverableWithdrawError
	if errors.As(err, &e) {
		return e.Class, true
	}
	return "", false
}

// NewUnrecoverableWithdrawError 按分类名重建不可恢复错误。
//
// 用途是跨进程传回：签名节点的拒签原因经 TSS 通知链回到协调者时只剩 JSON（class + reason
// 文本），类型信息已丢失，协调者据此把它还原成同一套 UnrecoverableWithdrawError，走
// retryRgb20Withdraw 的"停止重试"路径。
func NewUnrecoverableWithdrawError(class string, reason error) *UnrecoverableWithdrawError {
	if class == "" {
		class = "permanent"
	}
	return &UnrecoverableWithdrawError{Class: class, Reason: reason}
}

// 判定"不可恢复"的两条依据（fail-closed，只收窄不放宽）：
//  1. 侧车 gRPC 状态码 FailedPrecondition —— 侧车用它显式标记"重试无法成功"（engine
//     PermanentError，见 rgb-sidecar service.rs）；
//  2. 侧车文本里出现下面这些"目标状态已不存在"的固定说法 —— 兼容尚未带该状态码的侧车
//     （另一份侧车源码 / 未升级的部署），两者语义一致，不会把暂时性失败误判为永久失败。
//
// 刻意不包含 "insufficient ...": 桥的持仓可以随后续充值变得充足，那是可恢复的。
const (
	unrecoverableClassAssetMismatch = "asset-contract-mismatch"
	unrecoverableClassAssetGone     = "asset-not-issued"
	// unrecoverableClassStickySealMismatch 本笔 chain33 burn 绑定的 RGB seal 集合与既有记录
	// 不一致（E9）：要么签名节点算不出本笔花了哪个 seal，要么与"上一次为同一笔 burn 签名时"
	// 绑定的 seal 不同。重试改变不了这个绑定关系（正确做法是维持原 seal 重放同一笔交易），
	// 继续重试只会把同一笔 burn 换成另一组 seal 再付一次。
	unrecoverableClassStickySealMismatch = "sticky-seal-mismatch"

	unrecoverableMarkerContractMismatch = "!= asset contract "
	unrecoverableMarkerAssetNotIssued   = "not issued"
	// unrecoverableMarkerStickySealMismatch 是分类名本身：UnrecoverableWithdrawError.Error()
	// 会把 class 打进文本（"unrecoverable rgb20 withdrawal (sticky-seal-mismatch): ..."），
	// 因此签名节点的拒签原因即使经 TSS 通知链/日志跨进程回来、类型信息已丢失，也能按这段
	// 措辞被认出来（见 classifyWithdrawSignError）。
	unrecoverableMarkerStickySealMismatch = unrecoverableClassStickySealMismatch
)

// NewStickySealMismatchError 构造 sticky-seal-mismatch 分类的不可恢复错误。
// 签名节点据此把"拒签原因"回传给协调者（经 TSS 通知链），协调者按 class 归类、停止重试。
func NewStickySealMismatchError(reason error) *UnrecoverableWithdrawError {
	return &UnrecoverableWithdrawError{Class: unrecoverableClassStickySealMismatch, Reason: reason}
}

// classifyWithdrawSidecarError 把侧车 BuildWithdrawal 的失败分为"可重试"与"不可恢复"。
func classifyWithdrawSidecarError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	switch {
	case status.Code(err) == codes.FailedPrecondition:
		// 侧车已显式标记；按下述文本进一步定类（纯标记性，class 缺失时用通用分类）。
		if strings.Contains(msg, unrecoverableMarkerContractMismatch) {
			return &UnrecoverableWithdrawError{Class: unrecoverableClassAssetMismatch, Reason: err}
		}
		if strings.Contains(msg, unrecoverableMarkerAssetNotIssued) {
			return &UnrecoverableWithdrawError{Class: unrecoverableClassAssetGone, Reason: err}
		}
		return &UnrecoverableWithdrawError{Class: "permanent", Reason: err}
	case strings.Contains(msg, unrecoverableMarkerContractMismatch):
		return &UnrecoverableWithdrawError{Class: unrecoverableClassAssetMismatch, Reason: err}
	case strings.Contains(msg, unrecoverableMarkerAssetNotIssued):
		return &UnrecoverableWithdrawError{Class: unrecoverableClassAssetGone, Reason: err}
	}
	return err
}

// classifyWithdrawSignError 把 TSS 签名失败按同样的口径分类：
//   - 已经是 UnrecoverableWithdrawError（本地签名节点自己的拒绝，或协调者已还原过）→ 原样返回；
//   - 否则按固定措辞识别（错误经 TSS 通知链/日志跨进程回来时只剩文本）。
//
// 与侧车错误的分类刻意分开：签名失败里绝大多数是超时等暂时性原因，不能误判为永久失败。
func classifyWithdrawSignError(err error) error {
	if err == nil {
		return nil
	}
	var u *UnrecoverableWithdrawError
	if errors.As(err, &u) {
		return err
	}
	if strings.Contains(err.Error(), unrecoverableMarkerStickySealMismatch) {
		return &UnrecoverableWithdrawError{Class: unrecoverableClassStickySealMismatch, Reason: err}
	}
	return err
}

// resolveChangeAddress 返回 RGB20 提现找零地址：优先 config.changeAddress，留空则用桥
// TSS P2WPKH 地址自动填充（config.go 注释承诺的语义；DKG 完成后 TSS 地址才可用）。
func (a *Adapter) resolveChangeAddress() string {
	if a.cfg.ChangeAddress != "" {
		return a.cfg.ChangeAddress
	}
	if a.bridge != nil {
		return a.bridge.TSSAddress()
	}
	return ""
}

// resolveTssScript 返回桥 TSS P2WPKH pkScript（交叉核对输入/输出归属用）。取桥接口的
// TSSPkScript；config.changeAddress 为空时与 resolveChangeAddress 同源（同一 TSS 公钥）。
func (a *Adapter) resolveTssScript() []byte {
	if a.bridge != nil {
		if s := a.bridge.TSSPkScript(); len(s) > 0 {
			return s
		}
	}
	return nil
}

// resolveUserDepositScript 判断某个输入脚本是否为已登记的用户 P2WSH 充值脚本。
// 无桥（测试 mock）/未登记一律返回 false（fail-closed）。
func (a *Adapter) resolveUserDepositScript(pkScript []byte) (string, bool) {
	if a.bridge == nil || len(pkScript) == 0 {
		return "", false
	}
	return a.bridge.IsUserDepositScript(pkScript)
}

// Withdraw 提现编排：invoice → 侧车 BuildWithdrawal(PSBT) → 交叉核对 → TSS 签 → Finalize → txid↔pending → 广播。
// 全程持 withdrawMu 串行，避免并发花同一 seal。
//
// 主池（TSS 脚本）BTC UTXO 的选择与锁定**只由 Go 侧 btcwallet 负责**：构建前先刷新 seal 索引，
// 再经 btcwallet 预留费输入候选下发给侧车；侧车只允许花这些候选。返回值用命名参数是为了让预留的
// 候选在任意后续失败路径上被释放（成功广播则维持锁定，与既有 lease 生命周期一致）。
func (a *Adapter) Withdraw(ctx context.Context, req *WithdrawRequest) (result *WithdrawResult, err error) {
	a.withdrawMu.Lock()
	defer a.withdrawMu.Unlock()

	if a.cfg.Safety.DisableWithdrawals {
		return nil, fmt.Errorf("withdrawals are disabled by the local safety configuration")
	}
	if reason := a.breaker.tripReason(); reason != "" {
		return nil, fmt.Errorf("withdrawals halted by the local circuit breaker: %s", reason)
	}
	if a.sidecar.Load() == nil {
		return nil, fmt.Errorf("sidecar not started")
	}
	if req == nil || req.Amount <= 0 || req.RecipientInvoice == "" {
		return nil, fmt.Errorf("invalid withdraw request")
	}
	if len(req.Chain33TxHash) == 0 {
		return nil, fmt.Errorf("invalid withdraw request: missing chain33 tx hash")
	}
	contract, ok := a.reg.Get(req.AssetSymbol)
	if !ok {
		return nil, fmt.Errorf("asset not registered: %s", req.AssetSymbol)
	}
	if strings.TrimSpace(contract.AssetID) == "" {
		return nil, fmt.Errorf("asset %s has no contract id configured", req.AssetSymbol)
	}
	if contract.MinWithdraw > 0 && req.Amount < contract.MinWithdraw {
		return nil, fmt.Errorf("withdraw amount %d is below minimum %d for %s",
			req.Amount, contract.MinWithdraw, req.AssetSymbol)
	}
	// A1：用户 invoice 的收款脚本 / 合约 id / 金额必须绑定到实际交付。协调者自检与每个签名节点
	// 都独立解析（签名节点解析链上 pending 的 TargetAddress），不采信对方声称的脚本。
	invoiceBinding, err := a.ResolveWithdrawInvoice(req.RecipientInvoice, contract.AssetID)
	if err != nil {
		return nil, fmt.Errorf("resolve withdraw invoice: %w", err)
	}

	// 选 seal（仅 minted）：侧车 BuildWithdrawal 内部按资产余额选择关闭的 seal；
	// Go 侧通过 ValidateWithdrawPsbt 交叉核对 closed_seals 里没有 pending-mint。
	// 找零地址：config.changeAddress 留空则由桥 TSS 地址自动填充（durable 修复）。
	changeAddr := a.resolveChangeAddress()
	if changeAddr == "" {
		return nil, fmt.Errorf("change address not configured (set rgb20.changeAddress or wait for TSS address)")
	}
	if a.bridge == nil {
		return nil, fmt.Errorf("chain33 bridge not set")
	}
	// Do not build, sign, or broadcast a withdrawal before the main-chain rgbx executor fork
	// is active; return the retryable waiting sentinel without touching any reservation.
	if gate, ok := a.bridge.(interface{ RgbxForkActivationError() error }); ok {
		if gerr := gate.RgbxForkActivationError(); gerr != nil {
			return nil, fmt.Errorf("withdraw: %w", gerr)
		}
	}
	// 桥选费率：RGB20 提现不接受用户自带费率（链上要求为 0）。同一份值贯穿费输入预留、
	// 侧车构建、交叉核对与签名载荷，协调者与签名节点核对的就是这一个数。
	feeRate := a.bridge.Rgb20WithdrawFeeRate(req.AssetSymbol)
	if feeRate < 1 {
		feeRate = 1
	}
	maxFeeRate := a.bridge.Rgb20WithdrawMaxFeeRate(req.AssetSymbol)
	// 与 BTC 侧同构的状态门（bitcoin.go 的 withdrawReqChan 分支：state 非空且 stickyUTXO 为空
	// 则跳过重试）：状态非空 = 本笔已经走到过广播（见 neutrino.BroadcastTx 落盘 withdrawStatusSent），
	// 而 sticky 记录为空 = 我们已经无法重建"上一次到底花了哪组 seal"（记录丢失/存储被清）——此时
	// 按当前账本重新选 seal 构建正是 E9 的双付形态（同一笔 burn 付两次，链上只结算一次），
	// 只能停下（fail-closed，且判为不可恢复：重试不会让那条记录回来）。
	if a.bridge != nil {
		if state := a.bridge.WithdrawState(req.Chain33TxHash); len(state) > 0 && a.GetStickySeal(req.Chain33TxHash) == "" {
			return nil, NewStickySealMismatchError(fmt.Errorf(
				"withdraw state %q but no sticky seal recorded", string(state)))
		}
	}
	// 提现手续费（链上治理配置，见 Adapter.WithdrawFeeFor）：本笔**应当发给用户**的资产 = 链上 pending − 手续费。
	// 先按配置把它算出来（链上 pending 连手续费都不够则直接拒），随后作为精确比对的目标下发给
	// 校验（本节点自检 + 签名节点各自独立自检，见 ValidateWithdrawRequest.ExpectedPayout）。
	// 注意侧车**不知道**手续费：invoice 的金额就是它发出去的金额，所以这条判据只能由桥侧执守
	// ——正因如此才把它放在签名之前的交叉核对里，而不是"相信前端开对了发票"。
	expectedPayout, _, err := a.ExpectedWithdrawPayout(req.AssetSymbol, req.Amount)
	if err != nil {
		return nil, err
	}
	if invoiceBinding.Amount != expectedPayout {
		return nil, &WithdrawPayoutMismatchError{
			Payout:   invoiceBinding.Amount,
			Expected: expectedPayout,
			Pending:  req.Amount,
			Fee:      req.Amount - expectedPayout,
		}
	}
	withdrawFee, err := a.WithdrawFeeFor(req.AssetSymbol)
	if err != nil {
		return nil, fmt.Errorf("resolve withdraw fee: %w", err)
	}
	// Audit: the chain moved the pending amount into the lock address when the user submitted
	// the withdraw. Recorded before any build/sign so the ledger shows the subject even if the
	// withdrawal is later refused and unlocked.
	a.RecordEvent("withdraw.locked", hex.EncodeToString(req.Chain33TxHash), map[string]any{
		"chain33_tx_hash": hex.EncodeToString(req.Chain33TxHash),
		"asset_symbol":    req.AssetSymbol,
		"amount":          req.Amount,
		"fee":             withdrawFee,
		"expected_payout": expectedPayout,
		"fee_rate":        feeRate,
	})

	// 主池费输入候选：先 fail-closed 刷新 seal 索引（侧车已知的 seal 不得被选作费输入），再让
	// btcwallet 预留候选并下发。侧车只允许花返回的候选，绝不自己再挑主池 UTXO。
	if err := a.RefreshSealStatusesForFeeSelection(); err != nil {
		return nil, fmt.Errorf("refresh seal index before selecting rgb20 fee inputs: %w", err)
	}
	candidates, err := a.bridge.ReserveWithdrawFeeInputs(req.AssetSymbol, feeRate)
	if err != nil {
		return nil, fmt.Errorf("reserve rgb20 withdrawal fee inputs: %w", err)
	}
	// 构建成功后：未被侧车使用的候选立即释放；被使用的保留锁定，任意后续失败/panic 路径由这里的
	// defer 释放（成功广播则维持锁定，与 BTC 提现的 lease 生命周期一致）。
	var keptCandidates []*FeeInputCandidate
	leaseCommitted := false
	defer func() {
		if !leaseCommitted && len(keptCandidates) > 0 {
			a.bridge.ReleaseWithdrawFeeInputs(keptCandidates)
		}
	}()
	pbCandidates := make([]*pb.FeeInputCandidate, 0, len(candidates))
	for _, c := range candidates {
		pbCandidates = append(pbCandidates, &pb.FeeInputCandidate{
			Outpoint:     c.Outpoint,
			ScriptPubKey: c.PkScript,
			Amount:       uint64(c.Amount),
		})
	}

	// E9-A：已有 sticky 记录时把它作为 input_seals 下发，侧车按这组 seal **重放**上一次的构建
	// （同一份未签 PSBT、同一 txid）。没有它的话，重试会按当前账本（原 seal 已 consumed、找零 seal
	// 已 minted）重新选 seal，产出另一笔独立有效的转移——用户得两份资产、链上只结算一次。
	// 空记录（首次）⇒ 不下发，侧车走常规选 seal 路径。
	//
	// 重放构建来自侧车的构建归档，**不属于**本次新建：失败时绝不能调 AbandonWithdrawal 把它当孤儿
	// 删掉（归档删了，下一次重试就只能重建出另一笔交易）。因此 replay 路径既不落 pending-abandon
	// 记录，也不挂 orphan 释放 defer。
	stickySeal := a.GetStickySeal(req.Chain33TxHash)
	replayBuild := stickySeal != ""
	rsp, err := a.sidecar.Load().BuildWithdrawal(ctx, &pb.BuildWithdrawalRequest{
		AssetSymbol:        contract.sidecarAssetSymbol(),
		AssetId:            contract.AssetID,
		Amount:             req.Amount,
		RecipientInvoice:   req.RecipientInvoice,
		ChangeAddress:      changeAddr,
		FeeRate:            uint32(feeRate),
		InputSeals:         decodeStickySeals(stickySeal),
		FeeInputCandidates: pbCandidates,
		Chain33TxHash:      req.Chain33TxHash,
	})
	if err != nil {
		// 构建失败：候选一个都没被采用，全部释放。分类在这一层做（而不是调用方）：只有这里看得到
		// 侧车的原始 gRPC 错误码。可重试的失败原样返回；不可恢复的失败包成 UnrecoverableWithdrawError。
		a.bridge.ReleaseWithdrawFeeInputs(candidates)
		return nil, fmt.Errorf("sidecar BuildWithdrawal: %w", classifyWithdrawSidecarError(err))
	}
	// BuildWithdrawal 成功时侧车已经为这份未签名 PSBT 占住 seal 并写了构建归档。先落一条
	// "待放弃"持久记录：后续任何未成功落成 sticky/PSBT 的失败（或进程崩溃）都无法仅靠内存
	// defer 保证释放，releaseWorker 会按这份记录周期重试 AbandonWithdrawal。
	// 重放构建（replayBuild）沿用已有 sticky/PSBT 记录与侧车归档，不能走这套 orphan 逻辑。
	buildOwned := false
	if !replayBuild {
		if perr := a.persistPendingAbandon(rsp.Psbt); perr != nil {
			// The build is never sticky-recorded (and never signed), so the reserved fee inputs
			// are not spent by any finalized transaction: release them. If the immediate or
			// background AbandonWithdrawal fails, the sidecar only holds an unsigned build
			// archive that can no longer be finalized by this bridge.
			if len(candidates) > 0 {
				a.bridge.ReleaseWithdrawFeeInputs(candidates)
			}
			if aerr := a.abandonPendingWithdrawBuild(ctx, rsp.Psbt); aerr != nil {
				log.Error("withdraw persist pending abandon failed and immediate abandon failed",
					"chain33Hash", hex.EncodeToString(req.Chain33TxHash), "err", perr, "abandonErr", aerr)
			}
			return nil, fmt.Errorf("persist pending withdrawal abandon: %w", perr)
		}
		buildOwned = true
		defer func() {
			if !buildOwned {
				return
			}
			// Any failure or panic before the build is recorded as sticky/PSBT must release the
			// sidecar reservation. RPC failure leaves the persisted pending record for the worker.
			if aerr := a.abandonPendingWithdrawBuild(ctx, rsp.Psbt); aerr != nil {
				log.Error("withdraw abandon unrecorded build failed; release worker will retry",
					"chain33Hash", hex.EncodeToString(req.Chain33TxHash), "err", aerr)
			}
		}()
	}

	// 释放未被使用的候选；被使用的继续锁定到 broadcast/放弃。
	// B5：sticky 重放会返回**上一次构建**的 used_fee_inputs，那些 outpoint 可能不在本次新预留的
	// 候选集合里（例如上次签名失败后 lease 已释放、本次预留换了一批 UTXO）。旧费输入同样必须
	// 持有 lease 直到签名结束，否则另一条路径可在这段窗口花掉它、导致重放交易永久无法广播。
	usedCandidate := make(map[string]struct{}, len(rsp.GetUsedFeeInputs()))
	for _, op := range rsp.GetUsedFeeInputs() {
		usedCandidate[op] = struct{}{}
	}
	var unusedCandidates []*FeeInputCandidate
	var replayFeeOutpoints []string
	for _, c := range candidates {
		if _, ok := usedCandidate[c.Outpoint]; ok {
			keptCandidates = append(keptCandidates, c)
		} else {
			unusedCandidates = append(unusedCandidates, c)
		}
	}
	// 不在本次候选里的 used_fee_inputs（重放旧费输入）逐笔重新取得 lease。
	candidateSet := make(map[string]struct{}, len(candidates))
	for _, c := range candidates {
		candidateSet[c.Outpoint] = struct{}{}
	}
	for _, op := range rsp.GetUsedFeeInputs() {
		if op == "" {
			continue
		}
		if _, ok := candidateSet[op]; !ok {
			replayFeeOutpoints = append(replayFeeOutpoints, op)
		}
	}
	a.bridge.ReleaseWithdrawFeeInputs(unusedCandidates)
	if len(replayFeeOutpoints) > 0 {
		// E9 重放：若这笔提现的已签名交易已经广播/上链（本地状态、已保存 signed tx 记录或
		// 节点已知该 txid），旧费输入被那笔交易花掉是预期结果，不能再要求在 unspent 里重新
		// 租用——放行到幂等 SignPsbt/Finalize/BroadcastTx，让 burn 能正常结算。
		txid := unsignedWithdrawTxid(rsp.Psbt)
		if a.bridge.WithdrawPaymentKnown(req.Chain33TxHash, txid) {
			log.Info("withdraw replay: signed payout already broadcast/known, skip re-leasing replayed fee inputs",
				"chain33Hash", hex.EncodeToString(req.Chain33TxHash), "btcTxid", txid)
		} else {
			extra, leaseErr := a.bridge.LeaseWithdrawFeeInputs(replayFeeOutpoints)
			if leaseErr != nil {
				// 旧费输入已不可用（已花 / 不在主池 / 被其它路径租用）：在签名之前失败，绝不签死交易。
				a.bridge.ReleaseWithdrawFeeInputs(keptCandidates)
				keptCandidates = nil
				return nil, fmt.Errorf("re-lease replayed withdrawal fee inputs: %w", leaseErr)
			}
			keptCandidates = append(keptCandidates, extra...)
		}
	}

	// 构造签名节点交叉核对所需参数，先由主节点做一遍相同校验。
	// stickySeals 必须由**同一份已验证事实**推出（PSBT 输入 ∩ consignment 关闭的 seal）：
	// 协调者与签名节点用同一口径，否则同一笔提现在两侧记出不同的值、签名节点会把协调者
	// 自己的合法提现也拒掉（见 CheckSpentSeals 的注释）。
	var stickySeals []string
	valReq := &ValidateWithdrawRequest{
		Psbt:                       rsp.Psbt,
		Consignment:                rsp.Consignment,
		ExpectedAmount:             req.Amount,
		ExpectedPayout:             expectedPayout,
		ExpectedRecipientSeal:      invoiceBinding.RecipientSealScript,
		ExpectedAssetID:            contract.AssetID,
		ExpectedInvoiceAmount:      invoiceBinding.Amount,
		MinSyncedHeight:            uint64(req.TxBlockHeight),
		ExpectedWithdrawCommitment: req.Chain33TxHash,
		FeeRate:                    feeRate,
		MaxFeeRate:                 maxFeeRate,
		CheckSpentSeals: func(spentSeals []string) error {
			stickySeals = spentSeals
			return nil
		},
	}
	if err := a.ValidateWithdrawPsbt(valReq); err != nil {
		// 手续费金额不符（WithdrawPayoutMismatchError）**不**归入"不可恢复"：它取决于桥侧可改的
		// 配置，判成不可恢复会把这条 pending 在本地落成终态、之后即便运维改对了配置也不再重试
		// （retryRgb20Withdraw 的短路按落盘状态走）。而重试的代价很小 —— 只是重新构建一次 PSBT，
		// 既不签名也不广播（拒绝点在校验之后、SignPsbt 之前）。用户资产的去向见
		// WithdrawPayoutMismatchError 的注释（已锁定，等解锁路径）。
		var mismatch *WithdrawPayoutMismatchError
		if errors.As(err, &mismatch) {
			a.metrics.inc(metricPayoutMismatch)
			if a.breaker.recordMismatch(hex.EncodeToString(req.Chain33TxHash)) {
				log.Error("ALERT withdrawal circuit breaker tripped: several distinct withdrawals "+
					"were refused for a payout mismatch; this node stops signing new withdrawals "+
					"until it is restarted and the cause is fixed",
					"threshold", a.cfg.Safety.MaxPayoutMismatchBurns)
			}
		}
		return nil, fmt.Errorf("validate withdrawal: %w", err)
	}
	// sticky-seal + 未签名 PSBT：持久化该笔提现绑定的 seal 与构建产物（重试时不可改选；
	// 已有记录必须一致，绝不覆盖）。这一层同时是「构建后比对」：stickySeals 由**本份**已验证
	// 的 PSBT 与 consignment 推出（PSBT 输入 ∩ closed_seals），与既有记录不一致即判不可恢复
	// ——即使侧车没有按 input_seals 重放（旧版侧车/记录缺失导致重选），也绝不会让同一笔 burn
	// 换一组 seal 悄悄付第二次。PSBT 落盘是为了提现被 Unlock/released 后调用侧车
	// AbandonWithdrawal 释放其占住的 seal（见 ReleaseWithdrawBuild）。
	if err := a.RecordWithdrawBuild(req.Chain33TxHash, rsp.Psbt, stickySeals); err != nil {
		return nil, err
	}
	// Ownership of the build moved to the sticky/PSBT records: failures after this point must
	// NOT Abandon (sticky replay relies on the sidecar archive; release happens only when the
	// burn becomes terminal released). Clear the temporary orphan marker.
	buildOwned = false
	if cerr := a.clearPendingAbandon(rsp.Psbt); cerr != nil {
		log.Warn("withdraw clear pending abandon marker after build recorded failed",
			"chain33Hash", hex.EncodeToString(req.Chain33TxHash), "err", cerr)
	}

	// TSS 签名（主节点下发 PSBT+consignment+提现上下文，签名节点独立核对后 signPsbt）。
	signedPsbt, err := a.bridge.SignPsbt(&WithdrawSignRequest{
		WithdrawSignPayload: WithdrawSignPayload{
			Chain33TxHash:    req.Chain33TxHash,
			Amount:           req.Amount,
			FeeRate:          feeRate,
			TxBlockHeight:    req.TxBlockHeight,
			RecipientInvoice: req.RecipientInvoice,
		},
		Psbt:        rsp.Psbt,
		Consignment: rsp.Consignment,
	})
	if err != nil {
		// 签名失败的错误经 TSS 通知链回来（可能是签名节点的确定性拒签回执），按同一套口径
		// 分类：确定性拒签 ⇒ 不可恢复（停止重试），其余保持可重试。
		return nil, fmt.Errorf("sign psbt: %w", classifyWithdrawSignError(err))
	}

	// Finalize（send_end）。
	fin, err := a.sidecar.Load().FinalizeWithdrawal(ctx, &pb.FinalizeWithdrawalRequest{PsbtSigned: signedPsbt})
	if err != nil {
		// A transport-level failure leaves the outcome ambiguous: the sidecar may already have
		// consumed the sealed inputs and recorded the finalized transaction. Keep the fee-input
		// leases so no other flow can spend inputs that the finalized transaction requires.
		if isAmbiguousSidecarFinalizeError(err) {
			leaseCommitted = true
		}
		return nil, fmt.Errorf("sidecar FinalizeWithdrawal: %w", err)
	}
	// Once FinalizeWithdrawal succeeds the sidecar has consumed the sealed inputs and the
	// finalized transaction spends these fee inputs. Any later failure (persistence, broadcast)
	// must keep the leases: retrying will replay/broadcast the same finalized transaction.
	leaseCommitted = true

	// txid ↔ chain33 提现哈希 映射（跨重启）。
	if err := a.putTxidMap(fin.Txid, req.Chain33TxHash); err != nil {
		return nil, err
	}
	// 已知 RGB txid（排除 BTC 提现路径，HR-2）。
	if err := a.putKnownWithdrawTxid(fin.Txid); err != nil {
		return nil, err
	}
	// change seal 进入 pending-mint。
	if fin.ChangeSealOutpoint != "" {
		_ = a.seals.Add(&Seal{
			Outpoint:    fin.ChangeSealOutpoint,
			AssetSymbol: req.AssetSymbol,
			AssetID:     contract.AssetID,
			Status:      SealStatusPendingMint,
		})
	}

	// consignment 交付：先落盘（确认交易要登记的 sha256 必须来自实际保存的字节），再异步上传。
	// 两步都是 best-effort —— 磁盘/外部服务的异常绝不能阻塞广播与链上结算（钱已经在链上锁定）。
	if err := a.SaveWithdrawConsignment(req.Chain33TxHash, rsp.Consignment); err != nil {
		log.Error("Withdraw save consignment failed; confirm will fall back to the signed payout record",
			"chain33Hash", hex.EncodeToString(req.Chain33TxHash), "err", err)
	}
	// 交付的字节与确认交易登记的哈希必须同源：优先发布**已保存/已存在**的那一份
	// （写入冲突时保留的是旧字节，链上哈希也由它算出）；本地完全没有记录（存储故障）
	// 时才退回本次构建结果，尽力完成交付——此时确认哈希为空。
	publishBytes := rsp.Consignment
	if saved, err := a.GetWithdrawConsignment(req.Chain33TxHash); err == nil && len(saved) > 0 {
		publishBytes = saved
	}
	// 标准 transport：按用户 invoice 的 transports 投递并等待 ACK；invoice 没带可用 transport
	// 时回退到 consignmentPublish.url（见 withdrawdelivery.go）。两条路都是旁路，不阻塞广播。
	a.deliverWithdrawConsignmentAsync(req.Chain33TxHash, publishBytes, req.RecipientInvoice,
		fin.Txid, fin.RecipientSealOutpoint)

	// 广播。
	if err := a.bridge.BroadcastTx(signedPsbt, fin.Txid); err != nil {
		return nil, fmt.Errorf("broadcast: %w", err)
	}

	a.RecordEvent("withdraw.broadcast", hex.EncodeToString(req.Chain33TxHash), map[string]any{
		"chain33_tx_hash": hex.EncodeToString(req.Chain33TxHash),
		"asset_symbol":    req.AssetSymbol,
		"amount":          req.Amount,
		"fee":             withdrawFee,
		"expected_payout": expectedPayout,
		"fee_rate":        feeRate,
		"btc_txid":        fin.Txid,
		"recipient_seal":  fin.RecipientSealOutpoint,
		"change_seal":     fin.ChangeSealOutpoint,
	})

	return &WithdrawResult{
		Psbt:          rsp.Psbt,
		Consignment:   rsp.Consignment,
		Txid:          fin.Txid,
		RecipientSeal: fin.RecipientSealOutpoint,
		ChangeSeal:    fin.ChangeSealOutpoint,
	}, nil
}

// isAmbiguousSidecarFinalizeError reports whether a FinalizeWithdrawal RPC error leaves it
// unknown whether the sidecar applied the finalize (timeout / connection loss / canceled / unknown).
// Deterministic rejection codes (e.g. InvalidArgument, FailedPrecondition) are pre-finalize: the
// sidecar rolls back its local state and the input seals were not consumed.
func isAmbiguousSidecarFinalizeError(err error) bool {
	if err == nil {
		return false
	}
	st, ok := status.FromError(err)
	if !ok {
		// Non-status errors are not a definitive pre-finalize rejection; treat as ambiguous so
		// fee-input leases are kept rather than risking a finalized tx whose inputs get reused.
		return true
	}
	switch st.Code() {
	case codes.DeadlineExceeded, codes.Unavailable, codes.Canceled, codes.Unknown:
		return true
	default:
		return false
	}
}

// unsignedWithdrawTxid derives the txid of an unsigned withdrawal PSBT (segwit witness data
// does not change the txid, so it matches the signed/finalized transaction).
func unsignedWithdrawTxid(psbtBytes []byte) string {
	p, err := psbt.NewFromRawBytes(bytes.NewReader(psbtBytes), false)
	if err != nil || p.UnsignedTx == nil {
		return ""
	}
	return p.UnsignedTx.TxHash().String()
}

// WithdrawPayoutMismatchError 本笔提现实际发给用户的资产金额与「链上 pending 金额 − 配置的提现
// 手续费」不一致（见 ValidateWithdrawRequest.ExpectedPayout）。典型形态是发票按**完整提现额**开、
// 没有扣掉手续费 —— 那正是"桥替用户垫 BTC 矿工费"的形态，必须拒。
//
// **副作用（拒绝发生在链上锁定之后，务必知悉）**：用户提交提现时 chain33 的 Exec_Withdraw 已经把
// 该笔金额从用户余额转进了**锁定地址**（rgbx/executor/crosschain.go 的 accDB.Transfer(tx.From(),
// lockAddr, amount)）。锁定额度只有两个出口：结算时 Burn（Confirm）或解锁退回（Unlock）。
//
// 放款不一致（mismatch）本身**不**归类为不可恢复错误：它取决于桥侧可改的手续费配置，桥会按调度
// 重试重新构建（不签名、不广播），运维改对配置后即可正常结算；同时 `withdrawBreaker` 在多笔不同
// burn 被同一原因拒后会暂停本节点的新提现签名，提示排查配置。若该笔 burn 确定不需要再结算，可走
// **手工放弃路径**（AbandonWithdraw，白名单运营者提案 → TSS 组签 UnlockAsset → Exec_Unlock 把
// 锁定额度退回台账登记的 owner）。只有**明确判为永久不可恢复**（侧车 permanent 错误等）且尚未
// 产生任何付款签名的 burn，桥才会**自动**请求 Unlock（见 neutrino/unlock.go 的
// handleUnrecoverableRgb20Withdraw）。详见 WITHDRAW_LOCK_MODEL.md。
type WithdrawPayoutMismatchError struct {
	// Payout 本笔转移实际发给用户的资产金额（PSBT/consignment 里离开桥控制的资产）。
	Payout int64
	// Expected 应当发给用户的资产金额 = Pending − Fee。
	Expected int64
	// Pending 链上 pending 的提现金额（该资产最小单位）。
	Pending int64
	// Fee 配置的提现手续费（该资产最小单位）。
	Fee int64
}

func (e *WithdrawPayoutMismatchError) Error() string {
	return fmt.Sprintf(
		"withdraw payout mismatch: this transfer pays the user %d but the configured withdrawal fee %d "+
			"requires exactly %d out of the %d chain33 pending amount (off by %+d; "+
			"the recipient invoice must ask for exactly %d min units, i.e. pending minus fee); "+
			"refused before signing and before broadcast",
		e.Payout, e.Fee, e.Expected, e.Pending, e.Payout-e.Expected, e.Expected)
}

// ValidateWithdrawPsbt 签名节点交叉核对（BL-4/HR-3，放宽版）：
//  1. 侧车 ValidateConsignment（确定性、只读）校验 RGB 状态转移 + 金额；
//  2. 所有 PSBT 输入的 prevout 都是 TSS 脚本（受桥控制）：closed RGB seal 之外多出的
//     输入只能是桥自有 BTC 费输入（如 deposit 找零 UTXO），不可能花非 TSS 的币；
//     注：consignment 的 closed_seals 含完整历史（spent seal 的前序转移），故不做
//     closed_seals ⊆ PSBT 输入的严格核对（deposit 校验同样不做该核对）。
//  3. 输出布局：恰好一个 tapret host（vout 0 的 P2TR，NUMS 内部键，仅承载 RGB 承诺、dust）与
//     恰好一个收款输出；两者都受 dust 上限约束（其余非 TSS 输出一律拒绝，BTC 找零回 TSS）。
//     收款输出脚本必须等于用户 invoice 的收款脚本，consignment 的 asset_id / recipient seal
//     script 必须与提现资产合约和 invoice 脚本一致；手续费在合理范围（防 fee 输入被超收 /
//     超付 / 抽走桥 BTC）——这一侧核对的正是「桥可支配的 BTC（PSBT 全部输入）≥ 离开桥控制的
//     输出 + 手续费」。
//  4. 可支配额覆盖（S1）：签名节点自己算出「可支配额」= 本笔实际动用的 seal 面额合计，
//     核对它覆盖提现额，且发给用户的资产不超过链上 pending 提现额（防超付）；同步高度 ≥ 门槛。
//     算不出可支配额一律拒绝（fail-closed），不采信侧车预计算出的单点数字（S1/A2）。
//  5. 提现手续费（req.ExpectedPayout > 0 时）：发给用户的资产**精确等于** `pending − 手续费`，
//     多给（桥垫矿工费）少给（超收）都拒，见 ValidateWithdrawRequest.ExpectedPayout。
func (a *Adapter) ValidateWithdrawPsbt(req *ValidateWithdrawRequest) error {
	if a.sidecar.Load() == nil {
		return fmt.Errorf("sidecar unavailable")
	}
	if req == nil || len(req.Psbt) == 0 || len(req.Consignment) == 0 {
		return fmt.Errorf("invalid validate request")
	}
	// A1（fail-closed）：提现路径必须把用户 invoice 的收款脚本与资产合约 id 交给校验；
	// 空值不得退回侧车的宽松模式（该模式下任何已登记 seal 脚本或共享 TSS 脚本都会被接受）。
	if len(req.ExpectedRecipientSeal) == 0 {
		return fmt.Errorf("withdraw validation requires the invoice recipient seal script")
	}
	if strings.TrimSpace(req.ExpectedAssetID) == "" {
		return fmt.Errorf("withdraw validation requires the withdrawal asset contract id")
	}
	if req.ExpectedInvoiceAmount <= 0 {
		return fmt.Errorf("withdraw validation requires a positive invoice amount, got %d", req.ExpectedInvoiceAmount)
	}
	if req.ExpectedInvoiceAmount > req.ExpectedAmount {
		return fmt.Errorf("invoice amount %d exceeds pending amount %d", req.ExpectedInvoiceAmount, req.ExpectedAmount)
	}
	if req.ExpectedPayout > 0 && req.ExpectedInvoiceAmount != req.ExpectedPayout {
		return &WithdrawPayoutMismatchError{
			Payout:   req.ExpectedInvoiceAmount,
			Expected: req.ExpectedPayout,
			Pending:  req.ExpectedAmount,
			Fee:      req.ExpectedAmount - req.ExpectedPayout,
		}
	}
	p, err := psbt.NewFromRawBytes(bytes.NewReader(req.Psbt), false)
	if err != nil {
		return fmt.Errorf("decode psbt: %w", err)
	}
	if p.UnsignedTx == nil {
		return fmt.Errorf("psbt missing unsigned tx")
	}
	if err := validatePsbtSighashTypes(p); err != nil {
		return fmt.Errorf("withdraw psbt: %w", err)
	}
	if len(req.ExpectedWithdrawCommitment) > 0 {
		expectData := append([]byte(withdrawCommitmentPrefix), req.ExpectedWithdrawCommitment...)
		expectScript, err := txscript.NullDataScript(expectData)
		if err != nil {
			return fmt.Errorf("encode withdraw commitment script: %w", err)
		}
		found := false
		for _, out := range p.UnsignedTx.TxOut {
			if bytes.Equal(out.PkScript, expectScript) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("psbt lacks the withdrawal commitment to burn %x", req.ExpectedWithdrawCommitment)
		}
	}
	psbtInputs := psbtInputOutpoints(p)
	// outpoint -> 输入下标，并累计各输入 prevout 值（witness_utxo / non_witness_utxo）。
	opIndex := make(map[string]int, len(p.Inputs))
	var totalInput int64
	for i := range p.Inputs {
		if i >= len(p.UnsignedTx.TxIn) {
			return fmt.Errorf("psbt input count mismatch")
		}
		op := p.UnsignedTx.TxIn[i].PreviousOutPoint
		opIndex[op.String()] = i
		switch {
		case p.Inputs[i].WitnessUtxo != nil:
			totalInput += p.Inputs[i].WitnessUtxo.Value
		case p.Inputs[i].NonWitnessUtxo != nil:
			if int(op.Index) >= len(p.Inputs[i].NonWitnessUtxo.TxOut) {
				return fmt.Errorf("input %d non-witness utxo out of range", i)
			}
			totalInput += p.Inputs[i].NonWitnessUtxo.TxOut[op.Index].Value
		default:
			return fmt.Errorf("input %d missing witness/non-witness utxo", i)
		}
	}

	// 侧车的 expected_amount 是「本 consignment 交付给收款人的资产额」，不是链上 locked 的
	// pending 总额：提现手续费（若有）已经从 pending 里扣掉，收款人打开的输出 seal 只带
	// payout（见 ExpectedPayout）。传 pending 会让每一笔 fee>0 的提现都在侧车侧被拒
	// （"no opened seal ... matches expected amount"）。旧直接调用方未填 payout 时退回到
	// 已校验为正且等于 invoice 声明金额的 ExpectedInvoiceAmount。
	expectedDelivery := req.ExpectedPayout
	if expectedDelivery <= 0 {
		expectedDelivery = req.ExpectedInvoiceAmount
	}
	v, err := a.sidecar.Load().ValidateConsignment(a.ctx, &pb.ValidateConsignmentRequest{
		Consignment:           req.Consignment,
		ExpectedAmount:        expectedDelivery,
		ExpectedRecipientSeal: req.ExpectedRecipientSeal,
		ExpectedClosedSeals:   req.ExpectedClosedSeals,
	})
	if err != nil {
		return fmt.Errorf("validate consignment: %w", err)
	}
	if !v.Valid {
		return fmt.Errorf("consignment invalid: %s", v.ErrorMessage)
	}
	// A1：consignment 必须属于本笔提现的资产合约，且其收款脚本就是用户 invoice 的收款脚本。
	if v.GetAssetId() != req.ExpectedAssetID {
		return fmt.Errorf("consignment asset contract %q does not match withdrawal asset contract %q",
			v.GetAssetId(), req.ExpectedAssetID)
	}
	if len(v.GetRecipientSealScript()) == 0 {
		return fmt.Errorf("consignment reports no recipient seal script")
	}
	if !bytes.Equal(v.GetRecipientSealScript(), req.ExpectedRecipientSeal) {
		return fmt.Errorf("consignment recipient seal script %x does not match the invoice recipient script %x",
			v.GetRecipientSealScript(), req.ExpectedRecipientSeal)
	}
	for _, seal := range v.GetOpenedSeals() {
		if aid := seal.GetAssetId(); aid != "" && aid != req.ExpectedAssetID {
			return fmt.Errorf("opened seal %s belongs to asset contract %q, expected %q",
				seal.GetOutpoint(), aid, req.ExpectedAssetID)
		}
	}

	// ---- 输入侧交叉核对 ----
	// 每个输入都必须受桥（TSS）控制：RGB seal 输入与 fee 输入都在 TSS 单脚本钱包下，prevout
	// 脚本 == TSS 脚本即证明其受桥控制（非 TSS 的 UTXO 无法被 CGGMP 组签名）。fee 输入（如
	// deposit 找零）只携带 BTC、不携带 RGB 状态；若官方节点夹带其它 TSS 状态 seal 作 fee
	// 输入，其状态会因未在 consignment 中关闭而丢失——该风险由 build_transfer 只选非 seal
	// UTXO 作费输入 + 签名节点对金额/输出结构的核对兜底（见输出侧），与 deposit 校验一致。
	tssScript := a.resolveTssScript()
	if len(tssScript) == 0 {
		return fmt.Errorf("tss script unavailable for input cross-check")
	}
	// 共享 seal 脚本：合并（consolidate.go）把 minted seal 收到的脚本，同样由 TSS 群钥控制；
	// 它不在用户登记表里（由群公钥 + 固定 label 派生），所以提现输入必须单独认它，否则
	// 合并后的第一笔提现会在所有签名节点被拒（"not a TSS-controlled utxo"）。
	var poolScript []byte
	if a.bridge != nil {
		poolScript = a.bridge.RgbSealPoolPkScript()
	}
	for _, key := range psbtInputs {
		i := opIndex[key]
		var prevScript []byte
		if p.Inputs[i].WitnessUtxo != nil {
			prevScript = p.Inputs[i].WitnessUtxo.PkScript
		} else if p.Inputs[i].NonWitnessUtxo != nil {
			op := p.UnsignedTx.TxIn[i].PreviousOutPoint
			prevScript = p.Inputs[i].NonWitnessUtxo.TxOut[op.Index].PkScript
		}
		if bytes.Equal(prevScript, tssScript) {
			continue // 主池 TSS P2WPKH：桥直接控制
		}
		if len(poolScript) > 0 && bytes.Equal(prevScript, poolScript) {
			if len(p.Inputs[i].WitnessScript) == 0 {
				return fmt.Errorf("input %s is a shared seal script but the psbt carries no witness script", key)
			}
			continue
		}
		// C3：用户 P2WSH 充值脚本（`<push userID> OP_DROP <push tssPub> OP_CHECKSIG`）的
		// program 收进来的 BTC 同样只有 CGGMP 群签名才能花掉 —— 花费它的 PSBT 输入必须带
		// witness_script 作 scriptCode，签名节点在这里核对"这个脚本是不是我们发放过的"。
		//
		// **只认已登记的**：登记只发生在桥按需发放充值地址时（bitcoin.go 的
		// depositScripts watch 集，见 deposit_address.go）。一份自称"是用户充值脚本"的
		// 输入，凡不在本节点 watch 集里就拒 —— 否则任何人都能把任意脚本塞进 PSBT 让
		// 签名节点为它背书。注意这与"是不是 P2WSH 形态"无关：判别依据是**登记**，不是形态，
		// 因为 witnessScript 在花费前不可见、形态判别在链上根本不可判定。
		if userID, ok := a.resolveUserDepositScript(prevScript); ok {
			if len(p.Inputs[i].WitnessScript) == 0 {
				return fmt.Errorf("input %s is a user deposit script (userID %s) but the psbt carries no witness script", key, userID)
			}
			continue
		}
		return fmt.Errorf("input %s is not a TSS-controlled utxo", key)
	}
	// Strictly refresh the sidecar seal view before validating: register sidecar-known seals
	// missing from the local index, update pending-mint/consumed status, and fail closed if
	// the sidecar seal view cannot be read. Signing must not rely on a partial local view:
	// an unregistered sidecar seal could otherwise be dragged in as an extra input (F2).
	sealView, err := a.syncSealStatuses()
	if err != nil {
		return fmt.Errorf("refresh seal statuses for withdraw validation: %w", err)
	}

	// 任何 closed seal 若为 pending-mint 则拒绝（HR-5：不能花未确认的充值 seal）
	for _, cs := range v.ClosedSeals {
		if a.seals.IsPendingMint(cs) {
			return fmt.Errorf("closed seal %s is pending-mint", cs)
		}
	}
	// F2：PSBT 里任何已被登记为 RGB seal 的输入都必须在 consignment 中关闭。否则协调者
	// 可以把别的已知 seal（TSS 找零 seal、主池 seal、用户 P2WSH seal）作为额外输入夹带
	// 进交易而不关闭它，导致该 seal 的 RGB 状态被静默丢弃/烧掉。侧车已返回的 closed_seals
	// 是唯一允许被这笔交易动用的 seal 集合。
	closedSet := make(map[string]struct{}, len(v.GetClosedSeals()))
	for _, cs := range v.GetClosedSeals() {
		closedSet[cs] = struct{}{}
	}
	for _, key := range psbtInputs {
		_, sidecarKnown := sealView[key]
		if !sidecarKnown && !a.seals.IsSealOutpoint(key) {
			continue
		}
		if _, ok := closedSet[key]; !ok {
			return fmt.Errorf("input %s is a registered rgb seal but is not closed by the consignment", key)
		}
	}

	// ---- 输出侧防超付（extfiltrate）----
	// RGB 提现的链上布局有两个离开桥控制的输出（非 TSS 脚本），且都只承载 dust：
	//   - vout 0：tapret host（P2TR，NUMS 内部键），承载 RGB 承诺，dust 不可花；
	//   - vout 1：收款输出，脚本必须等于 invoice 收款脚本。
	// 其余 BTC 必须找零回 TSS（唯一 OP_RETURN 是 `rgbx:withdraw:<burn>` 承诺）。
	// 这样 fee 输入（可能很大）的余额只会回流 TSS，桥不会被抽走。
	hostIdx := -1
	var hostVal int64
	extIdx := -1
	var extVal int64
	var extScript []byte
	for i, out := range p.UnsignedTx.TxOut {
		if isOpReturnScript(out.PkScript) {
			continue
		}
		if bytes.Equal(out.PkScript, tssScript) {
			continue // 找零回 TSS
		}
		if isTapretHostScript(out.PkScript) {
			if hostIdx >= 0 {
				return fmt.Errorf("more than one tapret host output (vout %d and %d)", hostIdx, i)
			}
			hostIdx = i
			hostVal = out.Value
			continue
		}
		if extIdx >= 0 {
			return fmt.Errorf("more than one non-TSS output (vout %d and %d)", extIdx, i)
		}
		extIdx = i
		extVal = out.Value
		extScript = out.PkScript
	}
	if hostIdx < 0 {
		return fmt.Errorf("no tapret host (P2TR) output in psbt")
	}
	if hostIdx != 0 {
		return fmt.Errorf("tapret host output must be vout 0, got vout %d", hostIdx)
	}
	if hostIdx >= len(p.Outputs) {
		return fmt.Errorf("tapret host output metadata missing in psbt")
	}
	if err := validateTapretHostOutput(&p.Outputs[hostIdx], p.UnsignedTx.TxOut[hostIdx].PkScript); err != nil {
		return err
	}
	if hostVal != rgb20TapretHostDust {
		return fmt.Errorf("tapret host output value %d must equal %d sats", hostVal, rgb20TapretHostDust)
	}
	if extIdx < 0 {
		return fmt.Errorf("no recipient (non-TSS) output in psbt")
	}
	if extVal != rgb20RecipientDust {
		return fmt.Errorf("recipient output value %d must equal %d sats", extVal, rgb20RecipientDust)
	}
	// A1：唯一收款输出必须付给用户 invoice 指定的收款脚本，不能是攻击者脚本。
	if !bytes.Equal(extScript, req.ExpectedRecipientSeal) {
		return fmt.Errorf("recipient output script %x does not match the invoice recipient script %x",
			extScript, req.ExpectedRecipientSeal)
	}

	// ---- 手续费合理范围（防费输入被超收）----
	// 这里核对的正是覆盖式的 BTC 侧：桥可支配的 BTC（= PSBT 全部输入，且上面已逐笔确认受
	// TSS 控制）≥ 离开桥控制的输出 + 手续费；手续费再给一个上下界，防止费输入被超收
	// （fee < 0 即输出超过输入，等于把桥的 BTC 赔进去）。
	var totalOutput int64
	var tssOutputs int64
	var opReturnBytes int64
	for _, out := range p.UnsignedTx.TxOut {
		totalOutput += out.Value
		if isOpReturnScript(out.PkScript) {
			// 与 engine.rs 的 extra_output_bytes 相同：value(8) + varint(1) + script。
			opReturnBytes += int64(8 + 1 + len(out.PkScript))
			continue
		}
		if bytes.Equal(out.PkScript, tssScript) {
			tssOutputs++
		}
	}
	fee := totalInput - totalOutput
	baseSize := int64(p.UnsignedTx.SerializeSize())
	inputs := int64(len(p.UnsignedTx.TxIn))
	// 两个估算口径不同，不能混用：
	//   - 费率下限镜像侧车 engine.rs build_transfer_to_script 的提现字节模型：
	//     `10 + 41*n_inputs + 31*n_outputs + 68*n_inputs + extra_output_bytes`。
	//     提现布局：vout0 tapret host P2TR + 收款 546 + [有 RGB change 时：RGB change seal 546
	//     + 普通找零] + burn OP_RETURN；侧车 n_outputs = (有 RGB change ? 4 : 3) + 1(tapret host)，
	//     extra_output_bytes 是每个 OP_RETURN 的 `8+1+len(script)`（32 字节 burn 哈希时 57 字节）。
	//     有 RGB change 的侧车交易有 2 个 TSS 输出（change seal + 普通找零），无 change 时 0/1 个；
	//     据此还原 n_outputs，使下限与侧车实际计费模型一致：合法侧车交易不会被误拒，而
	//     旧 3 输出模型漏掉的输出/OP_RETURN 字节对应的超低矿工费会被检出；
	//   - 上界沿用实际序列化体积 + 108/输入的更大口径，只对费率上限做保守约束，不误拒侧车
	//     会产生的合法矿工费。
	nOutputs := int64(4) // 无 RGB change：base 3 个输出 + tapret host
	if tssOutputs >= 2 {
		nOutputs = 5 // 有 RGB change：base 4 个输出 + tapret host
	}
	feeLowerBound := 10 + 41*inputs + 31*nOutputs + 68*inputs + opReturnBytes
	feeUpperBasis := baseSize + inputs*108
	expectedFee := feeUpperBasis * req.FeeRate
	if req.FeeRate > 0 {
		if fee < 0 || fee > 2*expectedFee+1000 {
			return fmt.Errorf("invalid fee: fee=%d cap=%d", fee, 2*expectedFee+1000)
		}
		// 实际生效费率必须落在 [1, 治理上限]：低于 1 说明声称费率与交易实际不符（或交易几乎不付
		// 矿工费），高于上限说明签名节点在为超收的矿工费背书。MaxFeeRate 由签名节点用自己的
		// 链上治理配置填充，不采信协调者的声称值。
		if fee < feeLowerBound {
			return fmt.Errorf("effective fee rate below 1 sat/vB: fee=%d floor=%d", fee, feeLowerBound)
		}
		if req.MaxFeeRate > 0 && fee > feeUpperBasis*req.MaxFeeRate {
			return fmt.Errorf("effective fee rate above governance cap: fee=%d basis=%d cap=%d",
				fee, feeUpperBasis, req.MaxFeeRate)
		}
	}

	// ---- 可支配额覆盖（S1/A2）----
	// 签名节点自己求出「可支配额」并核对覆盖，不采信侧车预计算出的单点数字：侧车的
	// ConsignmentValidation.amount 是「历史中第一个 TSS 脚本 opened seal」的面额（充值收据
	// 口径），对提现只会随 bundle 顺序落到「找零 seal」或「更早的充值收据」上——纯 genesis、
	// 提现额 > 持仓一半时它就是找零，比提现额小，合法的提现被
	// "withdraw amount exceeds sealed balance" 误拒（A2）。
	cov, err := a.resolveWithdrawCoverage(p, v, tssScript, sealView)
	if err != nil {
		// 算不出可支配额一律拒绝（fail-closed）：宁可拒绝，也不退化成采信侧车的单个数字。
		return fmt.Errorf("resolve withdraw coverage: %w", err)
	}
	// 防超付：离开桥控制（发给用户）的资产不得超过链上 pending 的提现额。提现的发出额由
	// pending 的 targetAddress(invoice) 决定（sidecar build_transfer 按 invoice 金额发送），
	// 而链上只销毁了 pending 的金额——发出多于销毁额即桥自己亏。
	if cov.Leaving > req.ExpectedAmount {
		return fmt.Errorf("withdraw payout exceeds pending amount: payout=%d pending=%d", cov.Leaving, req.ExpectedAmount)
	}
	// 提现手续费（链上治理配置，见 Adapter.WithdrawFeeFor）：发给用户的资产必须**精确等于**
	// `链上 pending − 手续费`。这条比上面的上界更严：发票按"完整提现额"开（前端没按手续费扣减）
	// 时，Leaving == pending 不会被上界拦住，只有这里会拒 —— 而它正是"桥替用户垫矿工费"的形态。
	if req.ExpectedPayout > 0 && cov.Leaving != req.ExpectedPayout {
		return &WithdrawPayoutMismatchError{
			Payout:   cov.Leaving,
			Expected: req.ExpectedPayout,
			Pending:  req.ExpectedAmount,
			Fee:      req.ExpectedAmount - req.ExpectedPayout,
		}
	}
	// 被花 seal 面额（可支配额）必须覆盖提现额：这里核对的是资产侧（RGB 状态守恒，被花 seal 的
	// 面额合计 = 发给用户的 + 找零回桥的），与手续费无关。BTC 侧的「桥可支配的 BTC ≥ 离开桥控制
	// 的输出 + 矿工费」由上面的手续费检查独立核对 —— 提现收的资产手续费是**补偿**桥垫付的那笔
	// BTC 矿工费（见 Adapter.WithdrawFeeFor），不改变这里核对的金额关系。
	if cov.Spendable < req.ExpectedAmount {
		return fmt.Errorf("withdraw amount exceeds sealed balance: sealed=%d expected=%d", cov.Spendable, req.ExpectedAmount)
	}
	// 同步高度门槛（HR-3）
	if v.SyncedHeight < req.MinSyncedHeight {
		return fmt.Errorf("sidecar synced height too low: %d < %d", v.SyncedHeight, req.MinSyncedHeight)
	}
	// 全部交叉核对已通过：把「本笔实际花掉且被 consignment 关闭的 RGB seal 集合」交给调用方
	// （签名节点据此做 sticky 核对 E9-B；协调者据此记账）。用同一份已验证事实，避免 TOCTOU。
	if req.CheckSpentSeals != nil {
		if err := req.CheckSpentSeals(spentSealsOf(psbtInputs, v.GetClosedSeals())); err != nil {
			return err
		}
	}
	return nil
}

// withdrawCoverage 是本笔提现的覆盖视图（S1/A2），全部由签名节点自己求出。
type withdrawCoverage struct {
	// Spendable 可支配额：本笔交易实际动用的 seal 面额合计（资产最小单位）。
	Spendable int64
	// Leaving 离开桥控制的资产：锚定在本笔交易上、输出脚本不是 TSS 脚本的 opened seal 面额。
	Leaving int64
	// Returned 回流桥控制的资产：锚定在本笔交易上、输出脚本是 TSS 脚本的 opened seal 面额
	// （找零 seal / 新的桥侧 seal）。
	Returned int64
	// Anchored 锚定在本笔交易上的 opened seal 数。
	Anchored int
	// LedgerSpent 签名节点自己 seal 账本里可见的、本笔被花 seal 的面额合计（交叉核对用）。
	LedgerSpent int64
}

// resolveWithdrawCoverage 由签名节点自己手里的事实独立求出本笔提现的可支配额：
//
//	PSBT（即将签名的交易字节）        → 锚定 txid、每个 seal 的输出归属（TSS / 离开桥控制）
//	consignment（已通过 RGB 共识校验）→ opened seal 的 outpoint 与面额
//	自己的 seal 账本（ListSeals 视图）→ 被花 seal 的面额（上界交叉核对）
//
// 口径（修正 A2）：可支配额 = 本笔交易实际动用的 seal 面额合计，即锚定在「本笔 PSBT 交易」
// 上的 opened seal 面额之和。RGB 状态转移守恒（输入 = 输出）⇒ 它等于被花 seal 的面额合计。
// 只认锚定在本交易 txid 上的 opened seal，历史 bundle（更早的充值/提现）里的 opened seal
// 一律不计入——那正是「提现 > 持仓一半被误拒」的来源。seal 的归属由 PSBT 自己的输出脚本判定，
// 同样不看侧车的 recipient_seal 字段（它对提现是「历史中第一个 TSS 脚本 opened seal」）。
//
// 任一环节算不出来（consignment 没锚定在本交易上、seal 指向交易外的 vout、指向不可花输出、
// 面额为负）→ 返回错误，由调用方 fail-closed 拒绝。
func (a *Adapter) resolveWithdrawCoverage(p *psbt.Packet, v *pb.ConsignmentValidation, tssScript []byte, sealView map[string]*pb.SealInfo) (*withdrawCoverage, error) {
	if p.UnsignedTx == nil {
		return nil, fmt.Errorf("psbt missing unsigned tx")
	}
	// 本笔提现的锚定交易 = 待签名的这笔交易：侧车 build_transfer 以 PSBT 的 txid 作为状态转移的
	// witness id，收款/找零 seal 都锚在它上面（segwit 签名不改变 txid）。
	anchor := p.UnsignedTx.TxHash().String()
	prefix := anchor + ":"
	cov := &withdrawCoverage{}
	for _, seal := range v.GetOpenedSeals() {
		outpoint := seal.GetOutpoint()
		if !strings.HasPrefix(outpoint, prefix) {
			continue // 历史 bundle 打开的 seal：不属于本笔动用的资产
		}
		amount := seal.GetAmount()
		if amount < 0 {
			return nil, fmt.Errorf("invalid seal amount %d at %s", amount, outpoint)
		}
		vout, err := strconv.ParseUint(strings.TrimPrefix(outpoint, prefix), 10, 32)
		if err != nil {
			return nil, fmt.Errorf("invalid seal outpoint %s", outpoint)
		}
		if vout >= uint64(len(p.UnsignedTx.TxOut)) {
			return nil, fmt.Errorf("seal %s points outside the transaction", outpoint)
		}
		script := p.UnsignedTx.TxOut[vout].PkScript
		switch {
		case isOpReturnScript(script):
			// seal 锚在不可花输出上：资产进不去也出不来，结构非法。
			return nil, fmt.Errorf("seal %s anchored at an unspendable output", outpoint)
		case bytes.Equal(script, tssScript):
			cov.Returned += amount
		default:
			cov.Leaving += amount
		}
		cov.Anchored++
	}
	if cov.Anchored == 0 {
		return nil, fmt.Errorf("consignment opens no seal at this transaction %s", anchor)
	}
	cov.Spendable = cov.Leaving + cov.Returned

	// 交叉核对：用签名节点自己的 seal 账本再算一遍「被花 seal 面额」。只取既被本笔交易花掉
	// （PSBT 输入）、又被 consignment 关闭（closed_seals）的 outpoint——历史关闭的 seal 不是
	// 本笔的输入，本地账本里可能残留的陈旧 outpoint 也不在 closed_seals 里，两者都不会被计入。
	// 账本视图只可能「少算」（genesis seal 未经 Go 侧登记、侧车账本重建后不认识旧 outpoint、
	// ListSeals 读不到时按 fail-closed 降级），所以只核对上界：本地账本报出的面额合计不得超过
	// consignment 体现的转移总量，否则两边视图已分叉，宁可拒绝。
	inputs := make(map[string]struct{}, len(p.Inputs))
	for _, op := range psbtInputOutpoints(p) {
		inputs[op] = struct{}{}
	}
	for _, cs := range v.GetClosedSeals() {
		if _, ok := inputs[cs]; !ok {
			continue
		}
		if info, ok := sealView[cs]; ok && info.GetAmount() > 0 {
			cov.LedgerSpent += info.GetAmount()
		}
	}
	if cov.LedgerSpent > cov.Spendable {
		return nil, fmt.Errorf("seal face mismatch: local seals=%d consignment=%d", cov.LedgerSpent, cov.Spendable)
	}
	return cov, nil
}

// isOpReturnScript 判断 pkScript 是否为不可花的 OP_RETURN 输出。
func isOpReturnScript(script []byte) bool {
	return len(script) > 0 && script[0] == txscript.OP_RETURN
}

// isTapretHostScript 判断 pkScript 是否为 P2TR（OP_1 <32-byte output key>），即提现交易的
// tapret host 输出。RGB 承诺以 tapret 关法提交在这个 P2TR 输出上（而非 OP_RETURN），使
// `rgbx:withdraw:<burn>` OP_RETURN 成为交易里唯一的 OP_RETURN（Bitcoin standardness 要求）。
func isTapretHostScript(script []byte) bool {
	return len(script) == 34 && script[0] == 0x51 && script[1] == 0x20
}

// validateTapretHostOutput 核对 tapret host 输出的身份：PSBT 输出元数据里的内部键必须是
// 侧车固定的 BIP341 NUMS 键，且脚本输出键必须是该 NUMS 键按 PSBT 提交的 tap tree（TapretFirst
// 的 tapret 叶子）tweak 后的结果。只判 P2TR 形态不够——协调者可以把 host 换成任意可控 P2TR
// 脚本，把 dust 付给攻击者。
func validateTapretHostOutput(out *psbt.POutput, pkScript []byte) error {
	if out == nil {
		return fmt.Errorf("tapret host output metadata missing in psbt")
	}
	if len(out.TaprootInternalKey) == 0 {
		return fmt.Errorf("tapret host output missing taproot internal key")
	}
	if !bytes.Equal(out.TaprootInternalKey, rgb20TapretHostInternalKey) {
		return fmt.Errorf("tapret host internal key %x is not the BIP341 NUMS host key", out.TaprootInternalKey)
	}
	if len(out.TaprootTapTree) == 0 {
		return fmt.Errorf("tapret host output missing taproot tap tree commitment")
	}
	root, err := tapTreeRootHash(out.TaprootTapTree)
	if err != nil {
		return fmt.Errorf("tapret host tap tree invalid: %w", err)
	}
	internalKey, err := schnorr.ParsePubKey(rgb20TapretHostInternalKey)
	if err != nil {
		return fmt.Errorf("invalid NUMS internal key: %w", err)
	}
	outputKey := txscript.ComputeTaprootOutputKey(internalKey, root[:])
	if !bytes.Equal(pkScript[2:], schnorr.SerializePubKey(outputKey)) {
		return fmt.Errorf("tapret host output key %x is not the NUMS key tweaked by the committed tap tree", pkScript[2:])
	}
	return nil
}

// tapTreeRootHash 解析 BIP371 PSBT_OUT_TAP_TREE 编码（按 DFS 顺序排列的
// `<depth><leaf_version><varint len><script>` 列表），返回单个 tap tree 的 merkle root。
// 叶子在栈上按深度归并（同深度左右兄弟哈希成父节点，TapBranch 哈希内部按字典序排序）。
func tapTreeRootHash(encoded []byte) (chainhash.Hash, error) {
	type stackNode struct {
		node  txscript.TapNode
		depth int
	}
	r := bytes.NewReader(encoded)
	var stack []stackNode
	for r.Len() > 0 {
		depthByte, err := r.ReadByte()
		if err != nil {
			return chainhash.Hash{}, err
		}
		ver, err := r.ReadByte()
		if err != nil {
			return chainhash.Hash{}, err
		}
		script, err := wire.ReadVarBytes(r, 0, 10000, "tap tree leaf script")
		if err != nil {
			return chainhash.Hash{}, err
		}
		cur := stackNode{
			node:  txscript.NewTapLeaf(txscript.TapscriptLeafVersion(ver), script),
			depth: int(depthByte),
		}
		for len(stack) > 0 && stack[len(stack)-1].depth == cur.depth {
			if cur.depth == 0 {
				return chainhash.Hash{}, fmt.Errorf("malformed tap tree: multiple leaves at depth 0")
			}
			sib := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			cur = stackNode{
				node:  txscript.NewTapBranch(sib.node, cur.node),
				depth: cur.depth - 1,
			}
		}
		stack = append(stack, cur)
	}
	if len(stack) != 1 || stack[0].depth != 0 {
		return chainhash.Hash{}, fmt.Errorf("malformed tap tree: %d root nodes", len(stack))
	}
	return stack[0].node.TapHash(), nil
}

// psbtInputOutpoints 提取 PSBT 输入 prevout outpoint 列表。
func psbtInputOutpoints(p *psbt.Packet) []string {
	out := make([]string, 0, len(p.UnsignedTx.TxIn))
	for _, in := range p.UnsignedTx.TxIn {
		out = append(out, in.PreviousOutPoint.String())
	}
	return out
}

// spentSealsOf 求「本笔实际花掉且被 consignment 关闭的 RGB seal 集合」：
// PSBT 输入 ∩ consignment 的 closed_seals。
//
// 口径说明（协调者记账与签名节点核对必须完全一致）：
//   - closed_seals 是侧车按**自己的账本**解析出的、本笔状态转移真正关闭的 seal（含历史
//     bundle 里更早关闭的 seal），故要与本笔 PSBT 的输入取交集才是"本笔花掉的"；
//   - 交集为空意味着这份 consignment 没有把任何 seal 绑到这笔 burn 上——E9 的漏洞形态本身
//     就是"一笔 chain33 burn ↔ 一组 RGB seal"的绑定缺失，因此调用方（CheckStickySeal /
//     persistStickySeal）对空集一律 fail-closed 拒绝，而不是当成"没有记录"放行。
func spentSealsOf(psbtInputs []string, closedSeals []string) []string {
	inPSBT := make(map[string]struct{}, len(psbtInputs))
	for _, op := range psbtInputs {
		inPSBT[op] = struct{}{}
	}
	out := make([]string, 0, len(closedSeals))
	for _, cs := range closedSeals {
		if _, ok := inPSBT[cs]; ok {
			out = append(out, cs)
		}
	}
	return out
}

// encodeStickySeals 把 seal 集合编码成可落盘、可逐字节比较的规范形式：
// 去空、去重、按 outpoint 字典序升序、逗号分隔。用集合而非单个 outpoint 是因为侧车一次
// 提现可能花掉多个 seal（build_transfer 按面额拼凑）。
func encodeStickySeals(seals []string) string {
	seen := make(map[string]struct{}, len(seals))
	uniq := make([]string, 0, len(seals))
	for _, s := range seals {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		uniq = append(uniq, s)
	}
	sort.Strings(uniq)
	return strings.Join(uniq, ",")
}

// decodeStickySeals 是 encodeStickySeals 的逆：把落盘的规范形式还原成 outpoint 列表，
// 作为 BuildWithdrawalRequest.input_seals 下发给侧车（触发重放）。
func decodeStickySeals(recorded string) []string {
	if recorded == "" {
		return nil
	}
	parts := strings.Split(recorded, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// CheckStickySeal 签名节点侧 sticky seal 核对（E9-B）：一笔 chain33 burn 只能绑定一组 RGB seal。
//
//   - 本地无记录（本笔首次签名）⇒ 放行。记录必须由签名成功之后的 SetStickySeal 写入，否则
//     一次失败签名会把该笔提现的合法重试永久锁死；
//   - 有记录 ⇒ 必须与本笔实际花掉的 seal 集合完全一致，否则拒签（sticky-seal-mismatch）。
//
// 空集合一律拒签：本核对的全部意义就是把 burn 绑到 seal 上，放行空集等于本核对不存在。
func (a *Adapter) CheckStickySeal(chain33Hash []byte, spentSeals []string) error {
	if len(chain33Hash) == 0 {
		return NewStickySealMismatchError(fmt.Errorf("empty chain33 withdraw hash"))
	}
	want := encodeStickySeals(spentSeals)
	if want == "" {
		return NewStickySealMismatchError(fmt.Errorf("no rgb seal is spent by this withdrawal"))
	}
	recorded := a.GetStickySeal(chain33Hash)
	if recorded == "" {
		return nil // 首次：放行（见函数注释）
	}
	if recorded != want {
		return NewStickySealMismatchError(fmt.Errorf("sticky seal changed: recorded=%s spending=%s", recorded, want))
	}
	return nil
}

// SetStickySeal 落盘该笔提现绑定的 seal 集合。**只能在签名成功之后调用**（镜像 BTC 侧
// handleSignNotify → setWithdrawStickyUTXO）：签名前写会让一次失败签名锁死合法重试。
//
// 已存在且不一致时拒绝写入并报错：签名已经发生，此时能做的只是不再让记录被冲掉，
// 由调用方记录 ERROR 暴露异常。
func (a *Adapter) SetStickySeal(chain33Hash []byte, spentSeals []string) error {
	want := encodeStickySeals(spentSeals)
	if want == "" {
		return fmt.Errorf("no rgb seal to bind")
	}
	a.stickySealMu.Lock()
	defer a.stickySealMu.Unlock()
	if recorded := a.GetStickySeal(chain33Hash); recorded != "" && recorded != want {
		return NewStickySealMismatchError(fmt.Errorf("refuse to overwrite sticky seal: recorded=%s signed=%s", recorded, want))
	}
	return a.store.Put(withdrawStickySealBucket, chain33Hash, []byte(want))
}

// persistStickySeal 把该笔提现绑定的 RGB seal 集合落盘（键 = chain33 提现哈希）。
//
// **绝不覆盖**：已有记录时要求与本次构建出的集合完全一致，不一致即判为不可恢复失败。
// 这条是 E9 的提交侧防线——`Withdraw()` 每次重试都会重新构建（可能因账本推进选到另一组
// seal），覆盖写会把"上一份已签名/已发出"的绑定抹掉，让同一笔 burn 换一组 seal 再付一次
// （用户得两份资产、链上只结算一次，缺口由桥的 RGB 储备承担）。
func (a *Adapter) persistStickySeal(chain33Hash []byte, spentSeals []string) error {
	if len(chain33Hash) == 0 {
		return fmt.Errorf("empty chain33 withdraw hash")
	}
	want := encodeStickySeals(spentSeals)
	if want == "" {
		// fail-closed：算不出本笔绑定的 seal 就不提现（否则本记录与签名侧的核对都形同虚设）。
		return NewStickySealMismatchError(fmt.Errorf("no rgb seal is spent by this withdrawal"))
	}
	a.stickySealMu.Lock()
	defer a.stickySealMu.Unlock()
	recorded := a.GetStickySeal(chain33Hash)
	switch {
	case recorded == want:
		return nil // 重试构建出同一组 seal：幂等重放，合法
	case recorded != "":
		return NewStickySealMismatchError(fmt.Errorf("sticky seal changed: recorded=%s spending=%s", recorded, want))
	}
	return a.store.Put(withdrawStickySealBucket, chain33Hash, []byte(want))
}

// RecordWithdrawBuild persists the verified withdraw build for a chain33 burn: the sticky seal
// binding and the unsigned PSBT returned by BuildWithdrawal, under the same key and lock.
//
// Existing records are never overwritten (E9): the same seals + same PSBT is idempotent replay;
// any difference is a sticky-seal-mismatch (unrecoverable) so a burn can never silently switch
// to another build. Ordering: the PSBT is written before the sticky seal so a crash in between
// leaves the build releaseable (and a retry must replay the same PSBT); the reverse order would
// leave a sticky binding with no PSBT to release.
func (a *Adapter) RecordWithdrawBuild(chain33Hash, psbtBytes []byte, spentSeals []string) error {
	if len(chain33Hash) == 0 {
		return fmt.Errorf("empty chain33 withdraw hash")
	}
	want := encodeStickySeals(spentSeals)
	if want == "" {
		// fail-closed：算不出本笔绑定的 seal 就不提现（否则本记录与签名侧的核对都形同虚设）。
		return NewStickySealMismatchError(fmt.Errorf("no rgb seal is spent by this withdrawal"))
	}
	if len(psbtBytes) == 0 {
		return fmt.Errorf("empty unsigned withdraw psbt")
	}
	a.stickySealMu.Lock()
	defer a.stickySealMu.Unlock()
	recorded := a.GetStickySeal(chain33Hash)
	switch {
	case recorded == want:
		// same binding: fall through to verify/record the PSBT
	case recorded != "":
		return NewStickySealMismatchError(fmt.Errorf("sticky seal changed: recorded=%s spending=%s", recorded, want))
	}
	psbtRecorded, err := a.store.Get(withdrawPsbtBucket, chain33Hash)
	switch {
	case err == nil:
		if !bytes.Equal(psbtRecorded, psbtBytes) {
			return NewStickySealMismatchError(fmt.Errorf(
				"refuse to overwrite withdrawal psbt for %s: recorded=%d bytes new=%d bytes",
				hex.EncodeToString(chain33Hash), len(psbtRecorded), len(psbtBytes)))
		}
	case errors.Is(err, walletdb.ErrBucketNotFound):
		if err := a.store.Put(withdrawPsbtBucket, chain33Hash, psbtBytes); err != nil {
			return err
		}
	default:
		return err
	}
	if recorded == want {
		return nil
	}
	return a.store.Put(withdrawStickySealBucket, chain33Hash, []byte(want))
}

// GetWithdrawPsbt returns the persisted unsigned withdrawal PSBT for a chain33 burn (nil if none).
func (a *Adapter) GetWithdrawPsbt(chain33Hash []byte) []byte {
	val, err := a.store.Get(withdrawPsbtBucket, chain33Hash)
	if err != nil {
		return nil
	}
	return val
}

// WithdrawPsbtHashes returns the chain33 burn hashes that still have a persisted unsigned
// withdrawal PSBT (used to reconcile sidecar reservations after a burn becomes terminal).
func (a *Adapter) WithdrawPsbtHashes() [][]byte {
	var out [][]byte
	_ = a.store.ForEach(withdrawPsbtBucket, func(k, _ []byte) error {
		out = append(out, append([]byte(nil), k...))
		return nil
	})
	return out
}

func withdrawAbandonPendingKey(psbtBytes []byte) []byte {
	sum := sha256.Sum256(psbtBytes)
	return sum[:]
}

// persistPendingAbandon records an unsigned build whose sidecar reservation must be released
// if the build is never recorded as sticky/PSBT.
func (a *Adapter) persistPendingAbandon(psbtBytes []byte) error {
	if len(psbtBytes) == 0 {
		return fmt.Errorf("empty unsigned withdraw psbt")
	}
	return a.store.Put(withdrawAbandonPendingBucket, withdrawAbandonPendingKey(psbtBytes), psbtBytes)
}

// clearPendingAbandon removes the temporary orphan marker for psbtBytes (idempotent).
func (a *Adapter) clearPendingAbandon(psbtBytes []byte) error {
	if len(psbtBytes) == 0 {
		return nil
	}
	return a.store.Delete(withdrawAbandonPendingBucket, withdrawAbandonPendingKey(psbtBytes))
}

// PendingAbandonPsbts returns every persisted orphan-build PSBT awaiting sidecar release.
func (a *Adapter) PendingAbandonPsbts() [][]byte {
	var out [][]byte
	_ = a.store.ForEach(withdrawAbandonPendingBucket, func(_, v []byte) error {
		out = append(out, append([]byte(nil), v...))
		return nil
	})
	return out
}

// psbtIsRecordedWithdrawBuild reports whether psbtBytes is owned by a persisted sticky/PSBT
// build. A crash between RecordWithdrawBuild and clearing the orphan marker can leave both
// records; the worker must drop the marker without abandoning the recorded build.
func (a *Adapter) psbtIsRecordedWithdrawBuild(psbtBytes []byte) bool {
	for _, hash := range a.WithdrawPsbtHashes() {
		if bytes.Equal(a.GetWithdrawPsbt(hash), psbtBytes) {
			return true
		}
	}
	return false
}

// abandonWithdrawBuildLocked calls sidecar AbandonWithdrawal for psbtBytes. Caller holds
// withdrawReleaseMu. released=false is success (idempotent: the sidecar had nothing to release).
func (a *Adapter) abandonWithdrawBuildLocked(ctx context.Context, psbtBytes []byte) error {
	if len(psbtBytes) == 0 {
		return fmt.Errorf("empty unsigned withdraw psbt")
	}
	sc := a.sidecar.Load()
	if sc == nil {
		return fmt.Errorf("sidecar not available to abandon withdrawal build")
	}
	if _, err := sc.AbandonWithdrawal(ctx, psbtBytes); err != nil {
		return fmt.Errorf("sidecar AbandonWithdrawal: %w", err)
	}
	if err := a.clearPendingAbandon(psbtBytes); err != nil {
		return fmt.Errorf("clear pending abandon record: %w", err)
	}
	return nil
}

// abandonPendingWithdrawBuild attempts an immediate AbandonWithdrawal for a build whose
// orphan marker was persisted. Failure leaves the marker for RetryPendingWithdrawAbandons.
func (a *Adapter) abandonPendingWithdrawBuild(ctx context.Context, psbtBytes []byte) error {
	a.withdrawReleaseMu.Lock()
	defer a.withdrawReleaseMu.Unlock()
	return a.abandonWithdrawBuildLocked(ctx, psbtBytes)
}

// RetryPendingWithdrawAbandons retries every persisted orphan-build PSBT: it abandons the
// build on the sidecar and clears its marker (released=false counts as success). Entries that
// became a recorded sticky/PSBT build are simply dropped without Abandon. Failures are logged
// and left for the next cycle. Serialized with Withdraw via withdrawMu so an in-flight build
// that just persisted its marker cannot be abandoned before it is recorded.
func (a *Adapter) RetryPendingWithdrawAbandons(ctx context.Context) {
	if a == nil {
		return
	}
	for _, psbtBytes := range a.PendingAbandonPsbts() {
		a.withdrawMu.Lock()
		a.withdrawReleaseMu.Lock()
		if a.psbtIsRecordedWithdrawBuild(psbtBytes) {
			err := a.clearPendingAbandon(psbtBytes)
			a.withdrawReleaseMu.Unlock()
			a.withdrawMu.Unlock()
			if err != nil {
				log.Warn("RetryPendingWithdrawAbandons clear recorded build marker failed", "err", err)
			}
			continue
		}
		err := a.abandonWithdrawBuildLocked(ctx, psbtBytes)
		a.withdrawReleaseMu.Unlock()
		a.withdrawMu.Unlock()
		if err != nil {
			log.Error("RetryPendingWithdrawAbandons abandon failed, will retry",
				"psbtBytes", len(psbtBytes), "err", err)
		}
	}
}

// ReleaseWithdrawBuild releases the sidecar seal reservation/archive for an unsigned withdrawal
// build of a burn whose on-chain terminal state is released: calls AbandonWithdrawal(psbt),
// then removes the persisted PSBT and sticky seal. Idempotent: released=false is success (the
// sidecar had nothing left to release). On RPC failure the records are kept so the caller can
// retry later. Returns false without error when no persisted PSBT exists; the sticky seal (if
// any) is still cleared because the burn's released terminal state can never be built again.
func (a *Adapter) ReleaseWithdrawBuild(ctx context.Context, chain33Hash []byte) (bool, error) {
	if len(chain33Hash) == 0 {
		return false, fmt.Errorf("empty chain33 withdraw hash")
	}
	a.withdrawReleaseMu.Lock()
	defer a.withdrawReleaseMu.Unlock()
	psbtBytes, err := a.store.Get(withdrawPsbtBucket, chain33Hash)
	if err != nil && !errors.Is(err, walletdb.ErrBucketNotFound) {
		return false, err
	}
	if len(psbtBytes) == 0 {
		// The burn is already released on chain; drop any leftover sticky binding.
		a.stickySealMu.Lock()
		_ = a.store.Delete(withdrawStickySealBucket, chain33Hash)
		a.stickySealMu.Unlock()
		return false, nil
	}
	if err := a.abandonWithdrawBuildLocked(ctx, psbtBytes); err != nil {
		return false, err
	}
	a.stickySealMu.Lock()
	defer a.stickySealMu.Unlock()
	if err := a.store.Delete(withdrawPsbtBucket, chain33Hash); err != nil {
		return true, fmt.Errorf("delete persisted withdraw psbt: %w", err)
	}
	if err := a.store.Delete(withdrawStickySealBucket, chain33Hash); err != nil {
		return true, fmt.Errorf("delete sticky seal: %w", err)
	}
	return true, nil
}

// ClearWithdrawPsbt drops only the persisted unsigned PSBT build record (used when the
// withdrawal settled on chain: AbandonWithdrawal must NOT be called because the replay archive
// backs the signed/settled payment; the sticky seal is kept as the E9 binding).
func (a *Adapter) ClearWithdrawPsbt(chain33Hash []byte) error {
	return a.store.Delete(withdrawPsbtBucket, chain33Hash)
}

// GetStickySeal 读取该笔提现绑定的 sticky seal。
func (a *Adapter) GetStickySeal(chain33Hash []byte) string {
	val, err := a.store.Get(withdrawStickySealBucket, chain33Hash)
	if err != nil {
		return ""
	}
	return string(val)
}

// putTxidMap 保存 txid -> chain33 提现哈希。
func (a *Adapter) putTxidMap(txid string, chain33Hash []byte) error {
	return a.store.Put(withdrawTxidBucket, []byte(txid), chain33Hash)
}

// GetChain33HashByTxid 按 BTC txid 取 chain33 提现哈希。
func (a *Adapter) GetChain33HashByTxid(txid string) ([]byte, error) {
	return a.store.Get(withdrawTxidBucket, []byte(txid))
}

// putKnownWithdrawTxid 将提现交易 txid 记为已知 RGB txid（排除 BTC 提现路径）。
func (a *Adapter) putKnownWithdrawTxid(txid string) error {
	return a.store.Put(txidBucket, []byte(txid), []byte(knownRgbWithdrawTxid))
}

// RefreshSealStatusesForFeeSelection 在挑选主池费输入之前刷新 seal 索引，**fail-closed**：
//
//   - 任一资产的 ListSeals 失败即返回错误（调用方不得继续构建）；
//   - 侧车已经知道、但本地还没登记的 seal 也登记进本地索引（状态取侧车报告值）。
//
// 第二条是费池排除的关键：充值 seal 在被本节点"看见"并登记之前就已经在侧车的账本里。若只对齐
// 已登记条目，这段窗口里它会被 btcwallet 当成普通主池 UTXO 选作提现费输入 —— 花掉它等于烧掉
// 对应的 RGB 资产背书。登记之后 IsSealOutpoint 对它返回 true，listUnspent 自然把它排除。
//
// Exported for the neutrino package's BTC withdrawal main-pool fee-input selection: BTC
// withdrawals and RGB20 withdraw/consolidate share the same main-pool fee pool and must run
// the same refresh and registration before selecting inputs. The wallet selection entrypoints
// invoke it while holding selectMu so the refresh and the UTXO listing share one critical
// section; the adapter-side pre-checks remain an early gate before reserving candidates.
func (a *Adapter) RefreshSealStatusesForFeeSelection() error {
	if a == nil {
		return fmt.Errorf("rgb20 adapter is nil")
	}
	_, err := a.syncSealStatuses()
	return err
}

// syncSealStatuses 用侧车的 seal 视图**双向**对齐本地 SealIndex，并登记侧车已知但本地未登记
// 的 seal。严格调用方（费输入选择与提现校验）要求 fail-closed：任一 ListSeals 失败即返回错误，
// 调用方不得带着不完整的 seal 视图继续。
//
// 侧车是 seal 生命周期的权威：提现的 change seal 由侧车 sync() 在其锚定交易上链后提升为
// minted，被后一笔提现花掉时由 finalize_withdrawal 置为 consumed。Go 侧只在 FinalizeWithdrawal
// 之后把它登记为 pending-mint，此后没有任何路径提升或退休，因此本地与侧车一旦分叉（账本重建、
// 合约重发、reorg、锚定 tx 一直不上链）就会留下永久垃圾条目，且没有自愈路径。
//
// 判据只认侧车**显式报告**，因为 ListSeals 返回该资产的全部 seal（含 consumed——引擎从不从账本
// 里删除 seal，只改状态）：
//   - 侧车报 minted、本地 pending-mint → MarkMinted（保持既有行为：change seal 上链后可用）；
//   - 侧车报 consumed、本地仍挂 pending-mint/minted → MarkConsumed（退休，终态）；
//   - 侧车报 pending-mint，或**响应里没有这个 outpoint** → 不动本地状态。后者尤其关键：账本重建
//     （侧车 /data 被清空重建）后侧车会大面积"不认识"陈旧 outpoint，那不是"已消费"，按它清退
//     会把仍在链上背书的 seal 误退休——宁可留着垃圾条目也不清退。
//
// 退休只改状态、不删条目：IsSealOutpoint 对登记过的 outpoint 一律 true，consumed 条目仍留在
// BTC 费池排除名单里（HR-5 的护栏不因退休而削弱）。
// 两侧状态一致时本调用无副作用（提升/退休都幂等），因此可以安全地每次校验都跑。
// 只读侧车、不触发 sync：调用方（BuildWithdrawal）刚刚 sync 过同一份账本。
func (a *Adapter) syncSealStatuses() (map[string]*pb.SealInfo, error) {
	sc := a.sidecar.Load()
	if sc == nil {
		return nil, fmt.Errorf("sidecar not started")
	}
	view := make(map[string]*pb.SealInfo)
	var errs []error
	for _, symbol := range a.reg.Symbols() {
		contract, ok := a.reg.Get(symbol)
		if !ok {
			continue
		}
		rsp, err := sc.ListSeals(a.ctx, &pb.ListSealsRequest{AssetSymbol: contract.sidecarAssetSymbol()})
		if err != nil {
			errs = append(errs, fmt.Errorf("ListSeals(%s): %w", symbol, err))
			continue
		}
		for _, s := range rsp.GetSeals() {
			outpoint := s.GetOutpoint()
			if outpoint == "" {
				continue
			}
			view[outpoint] = s
			local, ok := a.seals.Get(outpoint)
			if !ok {
				// 侧车是 seal 生命的权威：它知道的 outpoint 就是 RGB seal（含 pending-mint /
				// consumed），登记进本地索引即可让 listUnspent 排除它（IsSealOutpoint 不看状态）。
				_ = a.seals.Add(&Seal{
					Outpoint:       outpoint,
					AssetID:        s.GetAssetId(),
					AssetSymbol:    contract.Symbol,
					Amount:         s.GetAmount(),
					BtcValue:       s.GetBtcValue(),
					Status:         s.GetStatus(),
					MaturityHeight: s.GetMaturityHeight(),
				})
				continue // 侧车知道、本地未登记：已登记进本地索引
			}
			switch s.GetStatus() {
			case SealStatusMinted:
				if local.Status == SealStatusPendingMint {
					_ = a.seals.MarkMinted(outpoint)
				}
			case SealStatusConsumed:
				if local.Status != SealStatusConsumed {
					_ = a.seals.MarkConsumed(outpoint)
				}
			}
		}
	}
	return view, errors.Join(errs...)
}
