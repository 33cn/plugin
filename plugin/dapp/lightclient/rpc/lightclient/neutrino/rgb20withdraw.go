package neutrino

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"

	"github.com/33cn/chain33/types"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"

	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

// 以下方法使 neutrinoClient 实现 rgb20.Chain33Bridge（提现侧）。

// TSSAddress 返回桥 TSS P2WPKH 地址（DKG 完成后可用）。config.changeAddress 留空时由
// rgb20 适配器据此自动填充，作为 RGB20 提现的找零地址。
func (n *neutrinoClient) TSSAddress() string {
	if n == nil || n.tss == nil || n.tss.tssAddress == nil {
		return ""
	}
	return n.tss.tssAddress.String()
}

// TSSPkScript 返回桥 TSS P2WPKH 输出的 pkScript（签名节点交叉核对提现 PSBT 用）。
func (n *neutrinoClient) TSSPkScript() []byte {
	if n == nil || n.tss == nil {
		return nil
	}
	return n.tss.pkScript
}

// Rgb20WithdrawFeeRate 见 rgb20.Chain33Bridge：某资产 RGB20 提现的桥选矿工费率（sat/vB）。
//
// 与扫集共用同一份动态估算（estimatesmartfee，6 个确认目标）：估算失败 / 节点无估算
// （regtest 常态）/ 结果为 0 时回退到下限 1 sat/vB；估算值向上取整后夹到
// [1, withdrawMaxFeeRateSatPerVbyteForSymbol(symbol)]（资产记录优先、未配置回落全局，
// 再未配置用内置默认上限）。
//
// 与 sweepFeeRate 的差别只在"超上限"的处理：扫集只是 UTXO 整理，超上限可以跳过本轮；
// 提现不能跳过，所以夹到上限继续，而不是放弃这笔提现。
func (n *neutrinoClient) Rgb20WithdrawFeeRate(symbol string) int64 {
	rate := int64(1)
	res, err := sweepFeeRateEstimateFn(n)
	switch {
	case err != nil:
		log.Info("Rgb20WithdrawFeeRate fee estimation failed, use the 1 sat/vB floor", "err", err)
	case res == nil || res.FeeRate == nil || *res.FeeRate <= 0:
		log.Debug("Rgb20WithdrawFeeRate no fee estimate available, use the 1 sat/vB floor")
	default:
		rate = int64(math.Ceil(*res.FeeRate * 1e5))
	}
	if rate < 1 {
		rate = 1
	}
	if maxRate := n.Rgb20WithdrawMaxFeeRate(symbol); rate > maxRate {
		log.Info("Rgb20WithdrawFeeRate estimated fee rate exceeds the governance cap, clamp it",
			"estimatedFeeRate", rate, "maxFeeRate", maxRate)
		rate = maxRate
	}
	log.Debug("Rgb20WithdrawFeeRate", "feeRate", rate)
	return rate
}

// Rgb20WithdrawMaxFeeRate 见 rgb20.Chain33Bridge：某资产本机视图下的提现费率上限（sat/vB）。
// 读该资产链上治理配置 withdrawMaxFeeRateSatPerVbyte（资产记录优先、未配置回落全局）；
// 未配置/查询失败时回退到内置默认值。至少返回 1，保证调用方拿到的区间 [1, cap] 非空。
func (n *neutrinoClient) Rgb20WithdrawMaxFeeRate(symbol string) int64 {
	maxRate := int64(n.withdrawMaxFeeRateSatPerVbyteForSymbol(symbol))
	if maxRate < 1 {
		return 1
	}
	return maxRate
}

const (
	// rgb20WithdrawRecipientDust 与 rgb-sidecar 引擎给提现收款输出硬编码的 dust 一致（546 sat）。
	rgb20WithdrawRecipientDust int64 = 546
	// rgb20WithdrawTapretHostDust 提现交易 vout 0 tapret host（NUMS 内部键 P2TR，承载 RGB 承诺）
	// 的固定 dust（546 sat），与侧车 TAPRET_HOST_DUST 一致。
	rgb20WithdrawTapretHostDust int64 = 546
	// rgb20WithdrawMaxSealInputs 估算最坏交易时假定的 RGB seal 输入数上界。提现可能拼凑多个 seal
	// （按面额），取偏大的上界只会让预留更保守，不影响正常构建。
	rgb20WithdrawMaxSealInputs = 8
	// rgb20WithdrawMaxFeeInputs 单笔 RGB20 提现最多预留（也允许侧车使用）的 BTC 费输入数量上界。
	// 它同时界定预留数量与最坏情况的交易体积（见 rgb20WithdrawFeeReserveTarget：5 输出模型
	// 10 + 41*n + 31*5 + 68*n + 57，n = rgb20WithdrawMaxSealInputs + rgb20WithdrawMaxFeeInputs）。
	rgb20WithdrawMaxFeeInputs = 4
	// rgb20WithdrawPlainChangeDust 明文找零输出（P2WPKH）的最小非灰尘金额（294 sat，与
	// rgb-sidecar 引擎的 SWEEP_DUST_LIMIT 同值口径）。
	rgb20WithdrawPlainChangeDust int64 = 294
	// rgb20WithdrawCommitmentOutputBytes 放款交易里追加的提现承诺 OP_RETURN 输出字节数
	// （value 8 + script 长度前缀 1 + OP_RETURN 1 + push 1 + "rgbx:withdraw:" 14 + 32 字节哈希 = 57），
	// 与侧车 engine.rs 的 extra_output_bytes 同口径。
	rgb20WithdrawCommitmentOutputBytes int64 = 57
	// rgb20ConsolidationSealInputVBytes 合并交易里一枚 RGB seal 输入的最坏体积（P2WSH
	// CHECKSIG 输入按 109 vbytes 计，与侧车的字节模型同源）。
	rgb20ConsolidationSealInputVBytes = 109
)

// rgb20ConsolidationFeeReserveTarget 返回合并预留费输入时要覆盖的最坏情况金额（sat）：
// 新 seal 的 dust + 按「maxInputs 枚 seal 输入 + 有界费输入」估算的矿工费。
func rgb20ConsolidationFeeReserveTarget(maxFeeRate int64, maxInputs uint32) btcutil.Amount {
	if maxFeeRate < 0 {
		maxFeeRate = 0
	}
	if maxInputs < 2 {
		maxInputs = 2
	}
	n := int64(maxInputs) + int64(rgb20WithdrawMaxFeeInputs)
	vbytes := int64(10) + rgb20ConsolidationSealInputVBytes*n + 31*3
	return btcutil.Amount(rgb20WithdrawRecipientDust + vbytes*maxFeeRate)
}

// rgb20WithdrawFeeReserveTarget 返回预留费输入时要覆盖的最坏情况金额（sat）：
// tapret host dust(546) + 收款 dust(546) + RGB 找零封印 dust(546) + 最小非灰尘明文找零(294) +
// 按「seal 输入上界 + 费输入上界」估算的整笔交易矿工费（与侧车 engine 的新提现 5 输出字节模型
// 一致：10 + 41*n + 31*5 + 68*n + 57，P2WPKH 输入；提现有 RGB 找零时输出为 vout0 tapret host
// P2TR、vout1 收款、vout2 RGB 找零封印、vout3 明文找零、vout4 提现承诺 OP_RETURN 共 5 个）。
//
// 假定 seal 自身 BTC 为 0 是保守的：实际 seal 只要带一点 BTC，就能少用候选。
func rgb20WithdrawFeeReserveTarget(maxFeeRate int64) btcutil.Amount {
	if maxFeeRate < 0 {
		maxFeeRate = 0
	}
	n := int64(rgb20WithdrawMaxSealInputs + rgb20WithdrawMaxFeeInputs)
	vbytes := int64(10) + 41*n + 31*5 + 68*n + rgb20WithdrawCommitmentOutputBytes
	outputs := rgb20WithdrawTapretHostDust + 2*rgb20WithdrawRecipientDust + rgb20WithdrawPlainChangeDust
	return btcutil.Amount(outputs + vbytes*maxFeeRate)
}

// ReserveWithdrawFeeInputs 见 rgb20.Chain33Bridge：用 btcwallet 的主池 UTXO 预留 RGB20 提现的
// BTC 费输入候选。
//
// 预留目标按**本次提现实际使用的费率**计算（下限 1 sat/vB）：侧车就是这个费率构建交易的。
// 治理上限只在签名阶段核对，**不参与预留** —— 用 max(费率, 上限) 乘字节模型会多锁定
// 「上限/实际费率」倍的主池 BTC，把费池过早锁死（并发或后续提现拿不到候选），而侧车构建
// 实际只花掉按本次费率算出的那部分。
func (n *neutrinoClient) ReserveWithdrawFeeInputs(symbol string, feeRate int64) ([]*rgb20.FeeInputCandidate, error) {
	if n == nil || n.bw == nil || n.bw.Wallet == nil {
		return nil, fmt.Errorf("btc wallet not started")
	}
	if feeRate < 1 {
		feeRate = 1
	}
	target := rgb20WithdrawFeeReserveTarget(feeRate)
	utxos, err := n.bw.reserveMainPoolUTXOs(target, rgb20WithdrawMaxFeeInputs)
	if err != nil {
		return nil, err
	}
	out := make([]*rgb20.FeeInputCandidate, 0, len(utxos))
	for _, u := range utxos {
		out = append(out, &rgb20.FeeInputCandidate{
			Outpoint: u.OutPoint.String(),
			PkScript: append([]byte(nil), u.PkScript...),
			Amount:   int64(u.Amount),
		})
	}
	log.Debug("ReserveWithdrawFeeInputs", "symbol", symbol, "count", len(out), "targetSat", int64(target),
		"feeRate", feeRate)
	return out, nil
}

// ReleaseWithdrawFeeInputs 见 rgb20.Chain33Bridge：释放预留的候选锁（幂等）。
func (n *neutrinoClient) ReleaseWithdrawFeeInputs(candidates []*rgb20.FeeInputCandidate) {
	if n == nil || n.bw == nil || len(candidates) == 0 {
		return
	}
	utxos := make([]*UTXO, 0, len(candidates))
	for _, c := range candidates {
		if c == nil {
			continue
		}
		op, err := wire.NewOutPointFromString(c.Outpoint)
		if err != nil {
			log.Error("ReleaseWithdrawFeeInputs bad outpoint", "outpoint", c.Outpoint, "err", err)
			continue
		}
		utxos = append(utxos, &UTXO{OutPoint: *op, Amount: btcutil.Amount(c.Amount), PkScript: c.PkScript})
	}
	n.bw.releaseUTXOsExcept(utxos, nil)
	log.Debug("ReleaseWithdrawFeeInputs", "count", len(utxos))
}

// LeaseWithdrawFeeInputs 见 rgb20.Chain33Bridge：sticky 重放返回的旧费输入不在本次候选集合里时，
// 按 outpoint 精确重新取得主池 lease（校验未花 / 主池 TSS 脚本 / 未被其它路径租用）。
func (n *neutrinoClient) LeaseWithdrawFeeInputs(outpoints []string) ([]*rgb20.FeeInputCandidate, error) {
	if len(outpoints) == 0 {
		return nil, nil
	}
	if n == nil || n.bw == nil || n.bw.Wallet == nil {
		return nil, fmt.Errorf("btc wallet not started")
	}
	utxos, err := n.bw.leaseMainPoolOutpoints(outpoints)
	if err != nil {
		return nil, err
	}
	out := make([]*rgb20.FeeInputCandidate, 0, len(utxos))
	for _, u := range utxos {
		out = append(out, &rgb20.FeeInputCandidate{
			Outpoint: u.OutPoint.String(),
			PkScript: append([]byte(nil), u.PkScript...),
			Amount:   int64(u.Amount),
		})
	}
	log.Debug("LeaseWithdrawFeeInputs", "count", len(out))
	return out, nil
}

// ReserveConsolidationFeeInputs 见 rgb20.Chain33Bridge：为 seal 合并预留主池费输入候选。
// 与提现共用同一个费池/锁定机制，目标金额按 maxInputs 枚 P2WSH seal 输入 + 有界费输入的最坏
// 体积计算；费率取「链上上限」与本次费率的较大者，保证覆盖最坏情况。
func (n *neutrinoClient) ReserveConsolidationFeeInputs(symbol string, feeRate int64, maxInputs uint32) ([]*rgb20.FeeInputCandidate, error) {
	if n == nil || n.bw == nil || n.bw.Wallet == nil {
		return nil, fmt.Errorf("btc wallet not started")
	}
	maxRate := int64(n.withdrawMaxFeeRateSatPerVbyteForSymbol(symbol))
	if feeRate > maxRate {
		maxRate = feeRate
	}
	target := rgb20ConsolidationFeeReserveTarget(maxRate, maxInputs)
	utxos, err := n.bw.reserveMainPoolUTXOs(target, rgb20WithdrawMaxFeeInputs)
	if err != nil {
		return nil, err
	}
	out := make([]*rgb20.FeeInputCandidate, 0, len(utxos))
	for _, u := range utxos {
		out = append(out, &rgb20.FeeInputCandidate{
			Outpoint: u.OutPoint.String(),
			PkScript: append([]byte(nil), u.PkScript...),
			Amount:   int64(u.Amount),
		})
	}
	log.Debug("ReserveConsolidationFeeInputs", "symbol", symbol, "count", len(out), "targetSat", int64(target),
		"maxFeeRate", maxRate, "maxInputs", maxInputs)
	return out, nil
}

// RgbSealPoolPkScript 见 rgb20.Chain33Bridge：共享 seal 脚本（合并后的 seal 收款脚本）的
// 34 字节 P2WSH program。由本节点 TSS 群公钥 + 固定 label 派生，签名节点据此独立核对合并输出。
func (n *neutrinoClient) RgbSealPoolPkScript() []byte {
	pub := n.depositTssPubKey()
	if len(pub) == 0 {
		return nil
	}
	pkScript, err := rtypes.DeriveSharedSealPkScript(pub)
	if err != nil {
		log.Error("RgbSealPoolPkScript derive shared seal script", "err", err)
		return nil
	}
	return pkScript
}

// IsUserDepositScript 判断某个输入脚本是否为桥已登记的用户 P2WSH 脚本（BTC 充值脚本 **或**
// 每用户 RGB seal 脚本），返回其 userID。签名节点交叉核对提现 PSBT 输入归属时用（C3）：
// 两类脚本的 program 都由 TSS 群钥控制，只有 CGGMP 组签名才能花，因此都必须被认作"受桥控制"。
func (n *neutrinoClient) IsUserDepositScript(pkScript []byte) (string, bool) {
	userID, _, ok := n.isRegisteredControlledScript(pkScript)
	return userID, ok
}

// IsBtcDepositScript 判断某个输入脚本是否为已登记的 **BTC 充值**脚本（扫集签名核对用）。
// RGB seal 脚本不在这里命中：它承载 RGB 状态，花它必须走 RGB 转移，不能当普通充值扫走。
func (n *neutrinoClient) IsBtcDepositScript(pkScript []byte) (string, bool) {
	if n == nil {
		return "", false
	}
	return n.isWatchedDepositScript(pkScript)
}

// SubmitConfirm 提交 rgbx Confirm 交易（RGB20 提现确认销毁）。所有提现（含 RGB20）的放款
// 交易都带 `rgbx:withdraw:<burn>` 承诺；RGB20 仅金额/收款方在 consignment 中。
func (n *neutrinoClient) SubmitConfirm(confirm *rtypes.ConfirmTx) error {
	if confirm == nil {
		return types.ErrInvalidParam
	}
	if confirm.GetActionType() == rtypes.TyWithdrawAsset {
		if err := n.ensureWithdrawConfirmSigned(confirm); err != nil {
			return err
		}
	}
	_, err := n.submitMainChainTx(rtypes.RgbxX, rtypes.NameConfirmAction, confirm)
	return err
}

// rgb20WithdrawPayoutMaterial extracts the payout material a withdrawal PSBT round covers:
// the non-witness BTC txid (witness signatures do not change it) and sha256(consignment).
// It parses the PSBT with the same parser as ValidateWithdrawPsbt/signPsbt.
func rgb20WithdrawPayoutMaterial(psbtBytes, consignment []byte) (btcTxid, consignmentHash []byte, err error) {
	if len(psbtBytes) == 0 {
		return nil, nil, fmt.Errorf("rgb20 withdraw payout material: empty psbt")
	}
	if len(consignment) == 0 {
		return nil, nil, fmt.Errorf("rgb20 withdraw payout material: empty consignment")
	}
	p, err := psbt.NewFromRawBytes(bytes.NewReader(psbtBytes), false)
	if err != nil {
		return nil, nil, fmt.Errorf("rgb20 withdraw payout material: decode psbt: %w", err)
	}
	if p.UnsignedTx == nil {
		return nil, nil, fmt.Errorf("rgb20 withdraw payout material: psbt missing unsigned tx")
	}
	txHash := p.UnsignedTx.TxHash()
	sum := sha256.Sum256(consignment)
	return txHash.CloneBytes(), sum[:], nil
}

// SignPsbt 通过 TSS 组对 RGB20 提现 PSBT 签名：把提现上下文（chain33 提现哈希、金额、费率、
// 同步高度门槛、收款 invoice、consignment）一并下发，签名节点据此独立核对后参与 CGGMP 组签名（E11）。
func (n *neutrinoClient) SignPsbt(req *rgb20.WithdrawSignRequest) ([]byte, error) {
	if req == nil {
		return nil, fmt.Errorf("invalid rgb20 withdraw sign request: nil")
	}
	btcTxid, consignmentHash, err := rgb20WithdrawPayoutMaterial(req.Psbt, req.Consignment)
	if err != nil {
		return nil, err
	}
	signed, signers, err := n.tss.signPsbt(req)
	if err != nil {
		return nil, err
	}
	// Signing succeeded: persist the signed-payment fact, the payout material (btc txid +
	// consignment hash) and the signer set used in this round before handing the signed PSBT
	// back for finalize/broadcast. A failed write must not release the signature (fail-closed).
	if err := n.recordSignedPaymentWithPayout(req.Chain33TxHash, btcTxid, consignmentHash, signers); err != nil {
		log.Error("SignPsbt recordSignedPaymentWithPayout, refuse to release the signed PSBT",
			"chain33Hash", hex.EncodeToString(req.Chain33TxHash), "err", err)
		return nil, err
	}
	return signed, nil
}

// SignPsbtTestOnly 仅供 E2E 的 sign-psbt 测试端点：无提现上下文，签名节点不做任何提现核对。
// 由本地配置 rgb20.testSignPsbt 显式开启；生产路径不经过这里。
func (n *neutrinoClient) SignPsbtTestOnly(psbtBytes []byte) ([]byte, error) {
	return n.tss.signPsbtTestOnly(psbtBytes)
}

// SignSweepPsbt 通过 TSS 组对一笔扫集 PSBT 签名（C4）。
//
// 扫集没有 chain33 上下文，签名节点能核对的是"钱有没有被挪出桥"：每个输入都是已登记的用户
// 充值脚本（且带自己的 witnessScript）、每个输出都回主池、手续费有上界。判据全部来自 PSBT 与
// 本节点自己的事实（见 rgb20.Adapter.ValidateSweepPsbt），不采信协调者的声称值。
func (n *neutrinoClient) SignSweepPsbt(psbtBytes []byte) ([]byte, error) {
	return n.tss.signSweepPsbt(psbtBytes)
}

// SignConsolidatePsbt 通过 TSS 组对一笔 seal 合并 PSBT 签名（见 rgb20.Adapter.ValidateConsolidatePsbt）。
func (n *neutrinoClient) SignConsolidatePsbt(req *rgb20.ConsolidateSignRequest) ([]byte, error) {
	return n.tss.signConsolidatePsbt(req)
}

// attachRgb20ConsignmentHash 为 RGB20 提现的确认交易填入 consignment 哈希（sha256，32 字节）。
//
// 哈希必须来自**本地实际保存的 consignment 字节**（见 rgb20.Adapter.WithdrawConsignmentHash），
// 并且必须与本节点在提现 PSBT 签名轮次落盘的 (burn, btcTxid) 已签名付款材料一致：前端/审计用它
// 把链上登记值与外部服务收到的那份交付物对上，门限签名也绑定这个哈希。任一缺失/不一致都返回
// 错误 —— 确认不得在哈希缺失时提交（fail-closed，由调用方重试）。
//
// 判据是 txid 的提现标记（不是 IsKnownRgbTxid：后者也含充值收款），BTC 提现不走这里。
func (n *neutrinoClient) attachRgb20ConsignmentHash(confirm *rtypes.ConfirmTx, btcPending *btcPendingTx) error {
	if n == nil {
		return nil
	}
	return attachRgb20ConsignmentHashFrom(confirm, btcPending, n.rgb20, n.signedPaymentStore())
}

// rgb20ConsignmentSource 是「某笔 RGB20 提现的 consignment 交付事实」的最小查询面。
// *rgb20.Adapter 实现它；抽出来是为了让确认载荷的组装可单测（不需要跑完整提现）。
type rgb20ConsignmentSource interface {
	IsRgb20WithdrawTxid(txid string) bool
	WithdrawConsignmentHash(chain33Hash []byte) []byte
}

// attachRgb20ConsignmentHashFrom fills confirm.ConsignmentHash for an RGB20 withdrawal confirm.
// The hash must match the signed-payout record for (burn, btcTxid) that the nodes validated and
// signed in the withdraw PSBT round. When the local consignment file is missing, the recorded
// hash is used as a fallback only if it is unambiguous; any mismatch or missing record is an
// error (fail-closed; the caller retries and never submits an RGB20 confirm without a hash).
func attachRgb20ConsignmentHashFrom(confirm *rtypes.ConfirmTx, btcPending *btcPendingTx,
	src rgb20ConsignmentSource, store signedPaymentKV) error {

	if src == nil || confirm == nil || btcPending == nil {
		return nil
	}
	if !src.IsRgb20WithdrawTxid(btcPending.txHash.String()) {
		return nil
	}
	burn := btcPending.chain33WithdrawTxHash
	if len(burn) != rtypes.OperationIDLen {
		return fmt.Errorf("rgb20 confirm consignment hash: burn tx hash must be %d bytes, got %d",
			rtypes.OperationIDLen, len(burn))
	}
	if store == nil {
		return fmt.Errorf("rgb20 confirm consignment hash: signed payment store unavailable")
	}
	localHash := src.WithdrawConsignmentHash(burn)
	if len(localHash) != 0 && len(localHash) != rtypes.ConsignmentHashLen {
		return fmt.Errorf("rgb20 confirm consignment hash: malformed local hash length %d", len(localHash))
	}
	records, err := store.SignedPayouts(burn)
	if err != nil {
		return fmt.Errorf("rgb20 confirm consignment hash: read signed payout records: %w", err)
	}
	txid := btcPending.txHash.CloneBytes()
	var matched [][]byte
	for _, rec := range records {
		if bytes.Equal(rec.BtcTxid, txid) && len(rec.ConsignmentHash) == rtypes.ConsignmentHashLen {
			matched = append(matched, rec.ConsignmentHash)
		}
	}
	if len(matched) == 0 {
		return fmt.Errorf("rgb20 confirm consignment hash: no signed payout record for burn %s btcTxid %s",
			hex.EncodeToString(burn), btcPending.txHash.String())
	}
	if len(localHash) == rtypes.ConsignmentHashLen {
		for _, h := range matched {
			if bytes.Equal(h, localHash) {
				confirm.ConsignmentHash = append([]byte(nil), localHash...)
				return nil
			}
		}
		return fmt.Errorf("rgb20 confirm consignment hash: local hash %s does not match signed payout record",
			hex.EncodeToString(localHash))
	}
	// Local consignment bytes are missing: fall back to the recorded hash only when unique.
	hash := matched[0]
	for _, h := range matched[1:] {
		if !bytes.Equal(h, hash) {
			return fmt.Errorf("rgb20 confirm consignment hash: ambiguous signed payout records for burn %s btcTxid %s",
				hex.EncodeToString(burn), btcPending.txHash.String())
		}
	}
	confirm.ConsignmentHash = append([]byte(nil), hash...)
	return nil
}

// BroadcastRawTx 广播一笔已定稿的原始交易（扫集用）。
//
// 广播是幂等的：本笔可能已经在本节点可见（上一次广播其实成功了但回包丢失），节点会以
// "已在 mempool/已存在"拒绝，但钱已经在路上 —— 与 BroadcastTx 同一口径，把它算成功。
func (n *neutrinoClient) BroadcastRawTx(rawTx []byte, txid string) error {
	if n == nil || n.bw == nil {
		return fmt.Errorf("btc wallet not started")
	}
	var tx wire.MsgTx
	if err := tx.Deserialize(bytes.NewReader(rawTx)); err != nil {
		return fmt.Errorf("decode sweep tx: %w", err)
	}
	if txid != "" && tx.TxHash().String() != txid {
		return fmt.Errorf("sweep tx hash %s != expected %s", tx.TxHash().String(), txid)
	}
	var lookup txLookup
	if n.bw.rpcClient != nil {
		lookup = n.bw.rpcClient
	}
	if txKnownToNode(lookup, txid) {
		log.Info("BroadcastRawTx sweep already known to the node, skip broadcast", "btcTxid", txid)
		return nil
	}
	if err := n.bw.broadcastTransaction(&tx, txid); err != nil {
		if !broadcastOutcomeIsSuccess(lookup, txid, err) {
			return err
		}
		log.Warn("BroadcastRawTx sweep broadcast failed but the tx is known to the node, treating as success",
			"btcTxid", txid, "err", err)
	}
	return nil
}

// WithdrawState 返回该笔提现落盘的本地状态（空 = 从未处理到广播）。
// 供 rgb20 适配器做与 BTC 侧同构的状态门（见 rgb20.Withdraw 里的 sticky 检查）。
func (n *neutrinoClient) WithdrawState(chain33TxHash []byte) []byte {
	return n.getWithdrawState(chain33TxHash)
}

// WithdrawPaymentKnown 判断该笔提现的已签名付款是否已经广播/上链/对节点可知：
//   - 本地状态为 broadcasted / confirmed；
//   - 广播后落盘的 signed tx 重播记录存在（hasUnconfirmedSignedPayout 的同一证据）；
//   - 给定 txid 对全节点 RPC 可见（txKnownToNode，纯 neutrino 无 RPC 时为 false）。
//
// 复用现有判据，供 rgb20 适配器的 sticky 重放跳过"旧费输入已花"的误失败。
func (n *neutrinoClient) WithdrawPaymentKnown(chain33TxHash []byte, txid string) bool {
	if n == nil {
		return false
	}
	state := n.getWithdrawState(chain33TxHash)
	var signedRaw []byte
	if !bytes.Equal(state, withdrawStatusSent) && !bytes.Equal(state, withdrawStatusConfirmed) {
		raw, err := n.signedWithdrawTxStorage().Get(chain33TxHash)
		if err == nil {
			signedRaw = raw
		}
	}
	var lookup txLookup
	if n.bw != nil && n.bw.rpcClient != nil {
		lookup = n.bw.rpcClient
	}
	txKnown := txid != "" && txKnownToNode(lookup, txid)
	return withdrawPaymentKnown(state, signedRaw, txKnown)
}

// withdrawPaymentKnown 是 WithdrawPaymentKnown 的纯判据（便于单测）。
func withdrawPaymentKnown(state, signedTxRaw []byte, txKnown bool) bool {
	return bytes.Equal(state, withdrawStatusSent) ||
		bytes.Equal(state, withdrawStatusConfirmed) ||
		len(signedTxRaw) > 0 ||
		txKnown
}

// txLookup 是「该 txid 在本节点是否可见」的最小查询面。生产用 btcd 全节点 RPC 的
// *rpcclient.Client（与 BuildSpvProof 同源，需要节点开 --txindex）；单测注入假实现。
type txLookup interface {
	GetRawTransactionVerbose(hash *chainhash.Hash) (*btcjson.TxRawResult, error)
}

// txKnownToNode 判断 txid 是否已经在本节点可见（mempool 或链上）。
// 查询能力不可用（没有全节点 RPC，例如纯 neutrino 部署）时返回 false：那只是退回到
// 「按广播结果判定」的既有行为，不会把真正的失败误判成成功。
func txKnownToNode(lookup txLookup, txid string) bool {
	if lookup == nil || txid == "" {
		return false
	}
	hash, err := chainhash.NewHashFromStr(txid)
	if err != nil {
		return false
	}
	_, err = lookup.GetRawTransactionVerbose(hash)
	return err == nil
}

// broadcastOutcomeIsSuccess 广播的结果是否应当算成功：广播没报错自然算成功；报了错时，只有
// 「节点其实已经知道这笔交易」才算成功——上一次广播的回包可能在中途丢失（超时/连接重置），
// 节点已经收下并转发，只是这次重试被以「已在 mempool / 已存在」拒绝。其余错误照旧失败。
func broadcastOutcomeIsSuccess(lookup txLookup, txid string, broadcastErr error) bool {
	if broadcastErr == nil {
		return true
	}
	return txKnownToNode(lookup, txid)
}

// BroadcastTx 从已签 PSBT 提取交易并广播，同时登记到 btcwallet pending 缓存用于确认跟踪
// （确认后经 withdrawChan → processWithdrawConfirm 提交 rgbx Confirm）。所有提现（含 RGB20）
// 的放款交易都带 `rgbx:withdraw:<burn>` 承诺；RGB20 仅金额/收款方在 consignment 中。
//
// 广播是**幂等**的：本笔可能已经在本节点可见——上一次广播其实成功了但回包丢失（连接超时/重置，
// 见 E9 的事故形态），或侧车按 input_seals 重放出了同一笔交易。这两种情况下节点会以「已在
// mempool / 已存在」拒绝，但钱已经在路上：把它算成功，重试才能收敛（否则重试永远失败，链上那笔
// burn 会一直挂着）。判定依据是「节点是否已经知道这个 txid」，而不是错误文本，避免依赖节点措辞。
func (n *neutrinoClient) BroadcastTx(psbtSigned []byte, txid string) error {
	p, err := psbt.NewFromRawBytes(bytes.NewReader(psbtSigned), false)
	if err != nil {
		return fmt.Errorf("decode signed psbt: %w", err)
	}
	// 若侧车 send_end 未 finalize，这里补 finalize（P2WPKH partial sig → witness）。
	if err := psbt.MaybeFinalizeAll(p); err != nil {
		return fmt.Errorf("finalize psbt: %w", err)
	}
	tx, err := psbt.Extract(p)
	if err != nil {
		return fmt.Errorf("extract tx: %w", err)
	}
	// 通过 txid↔chain33 提现哈希映射找到 pending（确认关联按 txid 映射；放款交易的
	// `rgbx:withdraw:<burn>` 承诺仍由链上校验，两者并存）。
	var chain33Hash []byte
	if n.rgb20 != nil {
		chain33Hash, _ = n.rgb20.GetChain33HashByTxid(txid)
	}

	var lookup txLookup
	if n.bw != nil && n.bw.rpcClient != nil {
		lookup = n.bw.rpcClient
	}
	switch {
	case txKnownToNode(lookup, txid):
		log.Info("BroadcastTx rgb20 withdraw already known to the node, skip broadcast",
			"btcTxid", txid, "chain33Hash", hex.EncodeToString(chain33Hash))
	default:
		if err := n.bw.broadcastTransaction(tx, txid); err != nil {
			if !broadcastOutcomeIsSuccess(lookup, txid, err) {
				return err
			}
			log.Warn("BroadcastTx rgb20 withdraw broadcast failed but the tx is known to the node, treating as success",
				"btcTxid", txid, "chain33Hash", hex.EncodeToString(chain33Hash), "err", err)
		}
	}

	// Persist the final raw transaction keyed by the chain33 burn hash so a dropped
	// transaction can be replayed after a restart. Best-effort: the broadcast already
	// happened, so a write failure must not fail this call.
	if len(chain33Hash) > 0 {
		n.persistSignedWithdrawTxBestEffortWithMeta(chain33Hash, tx,
			&signedWithdrawReplayMeta{Kind: signedWithdrawKindRGB20})
	} else {
		log.Warn("BroadcastTx rgb20 withdraw not persisted for replay: missing chain33 mapping", "btcTxid", txid)
	}

	n.bw.addPendingTx(&btcPendingTx{
		tx:                    tx,
		submitTime:            types.Now(),
		confirmations:         0,
		blockHeight:           -1,
		txHash:                tx.TxHash(),
		txType:                transactionTypeWithdraw,
		chain33WithdrawTxHash: chain33Hash,
	})
	// 状态门（与 BTC 侧 processWithdrawRequest 的同名落盘对齐）：广播成功后落 withdrawStatusSent，
	// 配合 rgb20 适配器的「state 非空且 sticky 为空则停下」护栏，以及后续的 Confirm/不可恢复状态。
	if len(chain33Hash) > 0 {
		if err := n.setWithdrawState(chain33Hash, withdrawStatusSent); err != nil {
			log.Error("BroadcastTx rgb20 setWithdrawState", "btcTxid", txid,
				"chain33Hash", hex.EncodeToString(chain33Hash), "err", err)
		}
	}
	log.Info("BroadcastTx rgb20 withdraw tracked", "btcTxid", txid, "chain33Hash", hex.EncodeToString(chain33Hash))
	return nil
}
