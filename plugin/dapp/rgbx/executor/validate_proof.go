package executor

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/33cn/plugin/plugin/dapp/rgbx/btcproof"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

const withdrawCommitmentPrefix = "rgbx:withdraw:"

/*
 * 充值绑定：P2WSH 派生脚本（硬切，v1）
 *
 * 非 RGB20（BTC/XBTC）的充值绑定 = "这笔 BTC 交易付给了 (depositAddress, tssPub) 派生出的
 * P2WSH program，且金额相符"。派生由 rtypes.DeriveDepositPkScript 给出，逐字节遵循冻结规格
 * （plugin/dapp/rgbx/types/p2wsh_deposit.go，测试向量 testdata/p2wsh_deposit_vectors.json）。
 *
 * 为什么"去掉 OP_RETURN 承诺"仍然安全（后来者别以为 OP_RETURN 是可有可无的冗余）：
 * 派生是确定性的、且 userID（= chain33 充值地址串）是原像的一部分 ——
 *   - 想领别人那笔付款：得让 program 命中别人的 userID，做不可行（要 sha256 原像）；
 *   - 想给自己记别人的账：得让对方的地址派生出的 program 命中自己那把钥，同样不可行。
 * 于是"付给谁的 P2WSH"就等于"记谁的账"，不再需要额外在 tx 里写承诺。
 * BTC 充值地址还必须已通过链上 RegisterDepositScript 登记（A4，见 resolveRegisteredDepositGenerations，
 * 仅作用于本 BTC/P2WSH 分支），所以"能被认领的 BTC 充值脚本"与桥 watch 集里的已登记脚本是
 * 同一集合。下面这条不变式仍须由桥遵守：
 *
 *   【不变式·冻结】用户 P2WSH 脚本只允许由**外部充值方**付款；
 *   桥的任何自有付款（提现放款、扫集找零、手续费补贴、批量归集）都不得落到用户 P2WSH 上。
 *
 * 违反它的后果：桥自己付出去的那笔交易，收款用户可以拿着它回头当**充值证明**再铸一次
 * ——因为链上只能看到"这笔 tx 付了 P2WSH(该用户)"，看不出付款方是谁（链上没有任何标记能
 * 区分"外部充值"与"桥的付款"，见 docs/rgbx-bridge/01-系统设计.md 的安全模型）。逐轮记账的净额是：
 * 供给 ±0（烧多少铸多少）、主池 −X、桥控脚本 +X —— 桥的总资产不变、用户也没多拿，
 * 所以它不是"资金被偷"，但会让提现额度与主池流动性被反复抽干（主池被抽干后，
 * 其他用户的提现会因主池不足而失败）。因此活干在三头：
 *   - BTC 充值侧：resolveRegisteredDepositGenerations 只接受已链上登记的充值地址（A4，按登记代次重建脚本）；
 *   - 提现侧：checkWithdraw 直接拒绝发起人自己的充值脚本（链上可判定，见 E15-a）；
 *   - 扫集/找零/补贴侧：一律回主池 TSS P2WPKH，不许回用户 P2WSH（C4 落地，约束现在立此存照）。
 *
 * 其它已冻结的边界：
 *   - 主托管（TSS 主池）脚本形态不变，仍是 P2WPKH：P2WSH 只作用于"BTC 充值收款"。
 *   - RGB20 充值分支不走这条 P2WSH 派生路径（归属由 thresholdSig + signed request 判定，H4）。
 *   - `withdrawCommitmentPrefix` 保留：所有提现（含 RGB20）都要 OP_RETURN 承诺把放款交易绑定到
 *     burn；RGB20 仅金额/收款方由 consignment 承载。
 */

func btcProof2String(txProof *rtypes.BtcTxProof) string {
	return fmt.Sprintf("btcBlockHeight: %d, btcBlockHash: %s, btcTxIndex: %d, btcTxData: %s",
		txProof.GetBlockHeight(), txProof.GetBlockHash(),
		txProof.GetTxIndex(), hex.EncodeToString(txProof.GetTxData()))
}

func merkleProof2String(merkleProof [][]byte) string {
	result := ""
	for _, proof := range merkleProof {
		result += hex.EncodeToString(proof) + "|"
	}
	return result
}

func (r *rgbx) checkWithdrawConfirm(txHash, confirmHash string, confirm *rtypes.ConfirmTx, pendingTx *rtypes.PendingTx) error {
	// consignment 哈希只可能是"空"或一份 consignment 的 sha256（32 字节）。先把这条最便宜的
	// 结构判据挡在前面：任何其它长度都不是摘要，不必往下走（也不该被当成"某个哈希"落库）。
	if hash := confirm.GetConsignmentHash(); len(hash) != 0 && len(hash) != rtypes.ConsignmentHashLen {
		elog.Error("checkWithdrawConfirm invalid consignment hash length", "txHash", txHash,
			"confirmHash", confirmHash, "burnTxHash", hex.EncodeToString(confirm.GetTxHash()),
			"consignmentHashLen", len(hash), "expectLen", rtypes.ConsignmentHashLen)
		return ErrInvalidConsignmentHash
	}
	// S3：同一笔提现 burn 只允许进入一个终态。键命中（settled 或 released）即拒绝：
	// settled = 已放款，released = 已通过 Unlock 退回，两者都不允许再结算。
	// 该守卫落在合约级 statedb（共识状态）上，而不是 LocalDB 的 pending.Confirmed 标记：
	// dapp CheckTx 在出块执行阶段会被每个节点重跑（chain33 executor/execenv.go Exec → CheckTx），
	// 读节点私有数据会让"区块是否合法"依赖各节点本地库，且本地库丢失/落后时同一 burn 会被二次结算
	// （第二次再从共享锁仓地址销毁一遍，侵蚀其他 pending 提现的锁定额度）。与充值侧 formatDepositUsedTxIDKey 对称。
	_, err := r.GetStateDB().Get(formatWithdrawFinalKey(confirm.GetTxHash()))
	if !errors.Is(err, types.ErrNotFound) {
		elog.Error("checkWithdrawConfirm burn already used", "txHash", txHash, "confirmHash", confirmHash,
			"burnTxHash", hex.EncodeToString(confirm.GetTxHash()), "err", err)
		return ErrWithdrawAlreadyConfirmed
	}
	btcTx, err := r.validateBtcTxProof(txHash, confirm.GetBtcTxProof())
	if err != nil {
		elog.Error("checkWithdrawConfirm validate btc tx proof", "txHash", txHash, "confirmHash", confirmHash,
			"btcProof", btcProof2String(confirm.GetBtcTxProof()), "err", err)
		return err
	}
	// 走哪条分支看**链上登记的资产类别**（不再看 symbol 字面量）；记录缺失 fail-closed。
	info, err := r.getCrossChainInfo(pendingTx.GetAssetSymbol())
	if err != nil {
		elog.Error("checkWithdrawConfirm getCrossChainInfo", "txHash", txHash, "confirmHash", confirmHash,
			"symbol", pendingTx.GetAssetSymbol(), "err", err)
		return ErrGetCrossChainInfo
	}
	// consignment 只属于 RGB20 提现：BTC 类提现的放款证明里没有 consignment，带哈希只能是
	// 桥侧把两个分支搞混了，拒绝（否则会为一个不存在的交付物记账）。
	if len(confirm.GetConsignmentHash()) > 0 && !rtypes.IsRgb20CrossChainAsset(info) {
		elog.Error("checkWithdrawConfirm consignment hash on non-rgb20 asset", "txHash", txHash,
			"confirmHash", confirmHash, "symbol", pendingTx.GetAssetSymbol(),
			"burnTxHash", hex.EncodeToString(confirm.GetTxHash()))
		return ErrConsignmentHashNotAllowed
	}
	// thresholdSig 只属于 RGB20 提现：BTC 类提现由 validateWithdrawTxContent 校验金额/脚本，
	// 带门限签名说明桥侧把两个分支搞混了，拒绝（避免签名被错挂到另一类资产上）。
	if len(confirm.GetThresholdSig()) > 0 && !rtypes.IsRgb20CrossChainAsset(info) {
		elog.Error("checkWithdrawConfirm threshold sig on non-rgb20 asset", "txHash", txHash,
			"confirmHash", confirmHash, "symbol", pendingTx.GetAssetSymbol(),
			"burnTxHash", hex.EncodeToString(confirm.GetTxHash()))
		return ErrThresholdSigNotAllowed
	}
	// 所有提现（含 RGB20）都必须把 BTC 放款交易绑定到本笔 burn：交易里要带
	// `rgbx:withdraw:<burn tx hash>` 的 OP_RETURN 承诺。任意一笔达到确认数的 BTC 交易
	// 都不能用来结算别的 burn。
	if !hasWithdrawCommitment(btcTx, confirm.GetTxHash()) {
		elog.Error("checkWithdrawConfirm commitment mismatch", "txHash", txHash, "confirmHash", confirmHash,
			"btcProof", btcProof2String(confirm.GetBtcTxProof()))
		return ErrInvalidBtcProofCommitment
	}
	// RGB20 分支：金额/收款脚本在 consignment 内（链上没有 invoice 解析能力），只需上面的承诺绑定。
	if !rtypes.IsRgb20CrossChainAsset(info) {
		if err = r.validateWithdrawTxContent(txHash, pendingTx, btcTx); err != nil {
			return err
		}
	}
	// S2：放款前必须对得上全局操作台账 —— 这笔 burn 在**锁定时**就登记过、金额与 payload 一致、
	// 且待销毁额度不超过台账里"已铸造 − 已销毁"。判据全部落在共识状态（记录 + 供应量 + payload），
	// 不读 LocalDB；判定式与边界见 checkWithdrawOperationLedger。
	//
	// 排在这里而不是最前面：前面几项（S3 去重 / SPV 证明 / OP_RETURN 承诺 / 金额脚本）判的是
	// "这份证明本身对不对"，是最有诊断价值的拒绝（桥发来的东西有问题）；台账判的是"链上允不允许
	// 放这笔款"。两者都是**永久性**判据，故都排在最后的暂时性判据（确认深度）之前。
	withdraw := &rtypes.WithdrawAsset{}
	if err = readTxPayload(r.GetStateDB(), confirm.GetTxHash(), withdraw); err != nil {
		elog.Error("checkWithdrawConfirm read payload", "txHash", txHash, "confirmHash", confirmHash,
			"burnTxHash", hex.EncodeToString(confirm.GetTxHash()), "err", err)
		return ErrConfirmPayloadNotExist
	}
	if err = r.checkWithdrawOperationLedger(confirm.GetTxHash(), withdraw); err != nil {
		return err
	}
	// M1：RGB20 提现确认必须携带门限组签名。签名覆盖 (burnTxHash, BTC 放款交易 txid,
	// consignmentHash)，用锁定时那代的组公钥（unlockPubkeyForWithdraw）验签，使单个 guardian
	// 无法凭自造的最小 BTC 交易（只带 OP_RETURN 承诺）永久销毁用户锁定的 RGB20 余额。
	// RGB20 确认还必须携带 32 字节 consignmentHash（空哈希无意义，且门限签名必须绑定它）。
	if rtypes.IsRgb20CrossChainAsset(info) {
		if err = r.verifyWithdrawConfirmThresholdSig(confirm, withdraw, btcTx); err != nil {
			elog.Error("checkWithdrawConfirm rgb20 threshold sig", "txHash", txHash,
				"confirmHash", confirmHash, "symbol", pendingTx.GetAssetSymbol(),
				"burnTxHash", hex.EncodeToString(confirm.GetTxHash()), "err", err)
			return err
		}
	}
	// B8：链上最小确认数（放最后，理由见 checkBtcConfirmations 的注释）。
	return r.checkBtcConfirmations("withdrawConfirm", txHash, confirm.GetBtcTxProof(), 0)
}

// verifyWithdrawConfirmThresholdSig enforces the M1 RGB20 confirm gate: a 32-byte consignment
// hash and a non-empty TSS group signature over (burnTxHash, btcTxid, consignmentHash) made by
// the generation that locked the withdrawal.
func (r *rgbx) verifyWithdrawConfirmThresholdSig(confirm *rtypes.ConfirmTx,
	withdraw *rtypes.WithdrawAsset, btcTx *wire.MsgTx) error {
	if len(confirm.GetConsignmentHash()) != rtypes.ConsignmentHashLen {
		elog.Error("verifyWithdrawConfirmThresholdSig invalid consignment hash length",
			"burnTxHash", hex.EncodeToString(confirm.GetTxHash()),
			"consignmentHashLen", len(confirm.GetConsignmentHash()), "expectLen", rtypes.ConsignmentHashLen)
		return ErrInvalidConsignmentHash
	}
	if len(confirm.GetThresholdSig()) == 0 {
		elog.Error("verifyWithdrawConfirmThresholdSig missing rgb20 threshold sig",
			"burnTxHash", hex.EncodeToString(confirm.GetTxHash()))
		return ErrInvalidThresholdSig
	}
	pubkey, err := r.unlockPubkeyForWithdraw(withdraw)
	if err != nil {
		elog.Error("verifyWithdrawConfirmThresholdSig generation pubkey",
			"symbol", withdraw.GetAssetSymbol(), "generation", withdraw.GetGeneration(), "err", err)
		return err
	}
	btcTxHash := btcTx.TxHash()
	digest := rtypes.WithdrawConfirmSignDigest(confirm.GetTxHash(), btcTxHash.CloneBytes(),
		confirm.GetConsignmentHash())
	return verifyGroupSignature(pubkey, confirm.GetThresholdSig(), digest)
}

// verifyWithdrawConfirmThresholdSigFromProof is the Exec-side defense-in-depth wrapper: it
// parses the certified BTC tx from the confirm proof and re-runs the same RGB20 threshold gate
// as CheckTx (so Exec cannot settle an RGB20 withdrawal without a valid group signature).
func (r *rgbx) verifyWithdrawConfirmThresholdSigFromProof(confirm *rtypes.ConfirmTx,
	withdraw *rtypes.WithdrawAsset) error {
	if len(confirm.GetConsignmentHash()) != rtypes.ConsignmentHashLen {
		elog.Error("verifyWithdrawConfirmThresholdSigFromProof invalid consignment hash length",
			"burnTxHash", hex.EncodeToString(confirm.GetTxHash()),
			"consignmentHashLen", len(confirm.GetConsignmentHash()), "expectLen", rtypes.ConsignmentHashLen)
		return ErrInvalidConsignmentHash
	}
	if len(confirm.GetThresholdSig()) == 0 {
		elog.Error("verifyWithdrawConfirmThresholdSigFromProof missing rgb20 threshold sig",
			"burnTxHash", hex.EncodeToString(confirm.GetTxHash()))
		return ErrInvalidThresholdSig
	}
	if confirm.GetBtcTxProof() == nil || len(confirm.GetBtcTxProof().GetTxData()) == 0 {
		elog.Error("verifyWithdrawConfirmThresholdSigFromProof missing btc tx proof",
			"burnTxHash", hex.EncodeToString(confirm.GetTxHash()))
		return ErrInvalidBtcTxProof
	}
	btcTx, err := btcproof.ParseTxStrict(confirm.GetBtcTxProof().GetTxData())
	if err != nil {
		elog.Error("verifyWithdrawConfirmThresholdSigFromProof parse btc tx",
			"burnTxHash", hex.EncodeToString(confirm.GetTxHash()), "err", err)
		return ErrInvalidBtcTxProof
	}
	return r.verifyWithdrawConfirmThresholdSig(confirm, withdraw, btcTx)
}

// checkRgbAssetIdentity requires the RGB asset identity recorded by crossChainAssetMeta:
// contractId, schemaId and the seal derivation version. Any missing piece makes the RGB
// deposit path fail closed; BTC-class assets never call this.
func checkRgbAssetIdentity(txHash string, info *rtypes.CrossChainInfo) error {
	if len(info.GetContractId()) == 0 || len(info.GetSchemaId()) == 0 ||
		info.GetRgbSealScriptVersion() != rtypes.RgbSealScriptVersionV1 {
		elog.Error("checkRgbAssetIdentity not configured", "txHash", txHash,
			"symbol", info.GetAssetSymbol(), "contractIdLen", len(info.GetContractId()),
			"schemaIdLen", len(info.GetSchemaId()),
			"sealScriptVersion", info.GetRgbSealScriptVersion(),
			"supportedVersion", rtypes.RgbSealScriptVersionV1)
		return ErrRgbAssetIdentityNotSet
	}
	return nil
}

// checkRgbDepositSeal binds an RGB20 deposit to the beneficiary seal script from the validated
// consignment: it must be non-empty and equal to the user's dedicated RGB seal program, derived
// from (depositAddress, BTC TSS pubkey).
//
// Why the BTC record's pubkey: registration (Exec_RegisterDepositScript) derives the user's
// scripts from the BTC CrossChainInfo, and the RGB seal is a Bitcoin P2WSH script controlled by
// the same TSS group. Using one source for derivation and verification keeps the address that
// Query_GetDepositAddress hands out exactly the script the chain accepts. If a deployment ever
// gives the RGB20 symbol a different group key, registration and this check would both need to
// move to that record together.
//
// The seal is covered by thresholdSig too, but this explicit check is what stops a group
// signature over an empty/wrong seal from redirecting a mint: the chain must verify attribution
// itself, not only trust the signer.
func (r *rgbx) checkRgbDepositSeal(txHash string, deposit *rtypes.DepositAsset) error {
	sealScript := deposit.GetSealScript()
	if len(sealScript) == 0 {
		elog.Error("checkRgbDepositSeal empty seal script", "txHash", txHash,
			"symbol", deposit.GetAssetSymbol(), "depositAddr", deposit.GetDepositAddress())
		return ErrInvalidDepositSealScript
	}
	raw, err := r.readCrossChainInfoRaw(rtypes.BTCSymbol)
	if err != nil {
		elog.Error("checkRgbDepositSeal get btc crossChainInfo", "txHash", txHash, "err", err)
		return ErrGetCrossChainInfo
	}
	height := r.GetHeight()
	generations := activeGenerationsAt(raw, height)
	if len(generations) == 0 {
		elog.Error("checkRgbDepositSeal no active btc generation", "txHash", txHash, "height", height)
		return ErrNoActiveCrossChainGeneration
	}
	// The RGB seal is derived from the same BTC group key as the user's BTC deposit script, so
	// accept every generation still inside its transition window: a consignment bound to an
	// older generation's seal remains valid until that generation retires (fail-closed after).
	for _, gen := range generations {
		tssPub, perr := rtypes.ParseDepositTssPubKey(gen.GetPubkey())
		if perr != nil {
			elog.Error("checkRgbDepositSeal invalid btc tss pubkey", "txHash", txHash,
				"generation", gen.GetGeneration(), "pubkeyLen", len(gen.GetPubkey()), "err", perr)
			return ErrInvalidCrossChainInfo
		}
		expect, derr := rtypes.DeriveRgbSealPkScript(deposit.GetDepositAddress(), tssPub)
		if derr != nil {
			elog.Error("checkRgbDepositSeal derive", "txHash", txHash, "generation", gen.GetGeneration(),
				"depositAddr", deposit.GetDepositAddress(), "err", derr)
			return ErrInvalidDepositSealScript
		}
		if bytes.Equal(sealScript, expect) {
			return nil
		}
	}
	elog.Error("checkRgbDepositSeal mismatch", "txHash", txHash,
		"symbol", deposit.GetAssetSymbol(), "depositAddr", deposit.GetDepositAddress(),
		"sealScript", hex.EncodeToString(sealScript), "generations", len(generations))
	return ErrInvalidDepositSealScript
}

// validateDepositTxContentWithGeneration checks the BTC payment against the script derived
// from the registered address's own generation (not the currently effective one), so claims
// for an older generation stay valid inside the transition window.
//
// 累加"等于该用户 P2WSH program"的输出，要求总和**恰好等于**申报金额。两个错误码分得开：
//   - ErrInvalidDepositScript：这笔 tx 里**根本没有**付给该用户 P2WSH 的输出（充值地址错、
//     tssPub 换代、或用户打到了别的地址）；
//   - ErrInvalidDepositAmount：有这个输出，但金额与申报不符（多付/少报、想多记别人的付款）。
//
// 允许一笔 tx 同时给多个用户的 P2WSH 付款：各用户各自索赔时只累加自己那份（各自
// deposit.GetAmount() 必须与自己那段相等），互不影响。
func (r *rgbx) validateDepositTxContentWithGeneration(txHash string, deposit *rtypes.DepositAsset, btcTx *wire.MsgTx, gen *rtypes.CrossChainGeneration) error {
	if gen == nil {
		return ErrInvalidCrossChainInfo
	}
	if err := checkBtcDepositScriptVersionValue(txHash, deposit.GetAssetSymbol(), gen.GetBtcDepositScriptVersion()); err != nil {
		return err
	}
	expectPkScript, err := rtypes.DeriveDepositPkScript(deposit.GetDepositAddress(), gen.GetPubkey())
	if err != nil {
		elog.Error("validateDepositTxContentWithGeneration derive p2wsh", "txHash", txHash,
			"symbol", deposit.GetAssetSymbol(), "depositAddr", deposit.GetDepositAddress(),
			"generation", gen.GetGeneration(), "tssPubLen", len(gen.GetPubkey()), "err", err)
		return ErrInvalidCrossChainInfo
	}
	return validateDepositOutputs(txHash, deposit, btcTx, expectPkScript)
}

func validateDepositOutputs(txHash string, deposit *rtypes.DepositAsset, btcTx *wire.MsgTx, expectPkScript []byte) error {
	var amount int64
	matched := 0
	for _, out := range btcTx.TxOut {
		if bytes.Equal(out.PkScript, expectPkScript) {
			amount += out.Value
			matched++
		}
	}
	if matched == 0 {
		elog.Error("validateDepositTxContent no p2wsh output for user", "txHash", txHash,
			"symbol", deposit.GetAssetSymbol(), "depositAddr", deposit.GetDepositAddress(),
			"expectPkScript", hex.EncodeToString(expectPkScript))
		return ErrInvalidDepositScript
	}
	if amount != deposit.GetAmount() {
		elog.Error("validateDepositTxContent amount mismatch", "txHash", txHash,
			"depositAddr", deposit.GetDepositAddress(),
			"expect", deposit.GetAmount(), "actual", amount, "matchedOutputs", matched)
		return ErrInvalidDepositAmount
	}
	return nil
}

func (r *rgbx) validateWithdrawTxContent(txHash string, pendingTx *rtypes.PendingTx, btcTx *wire.MsgTx) error {
	if pendingTx == nil {
		return ErrPendingTxNotExist
	}
	// 只被 BTC 分支调用（RGB20 的提现金额在链下，见 checkWithdrawConfirm 的类别分叉）。
	raw, err := r.readCrossChainInfoRaw(pendingTx.GetAssetSymbol())
	if err != nil {
		elog.Error("validateWithdrawTxContent getCrossChainInfo", "txHash", txHash, "symbol", pendingTx.GetAssetSymbol(), "err", err)
		return ErrInvalidCrossChainInfo
	}
	// Funds belong to the generation active when the withdrawal was locked. Prefer the
	// consensus payload's generation; the local pending record is only a fallback.
	generation := pendingTx.GetGeneration()
	if len(pendingTx.GetTxHash()) > 0 {
		payload := &rtypes.WithdrawAsset{}
		if perr := readTxPayload(r.GetStateDB(), pendingTx.GetTxHash(), payload); perr == nil {
			generation = payload.GetGeneration()
		}
	}
	gen, ok := generationByNumber(raw, generation)
	if !ok {
		elog.Error("validateWithdrawTxContent generation not found", "txHash", txHash,
			"symbol", pendingTx.GetAssetSymbol(), "generation", generation)
		return ErrInvalidCrossChainInfo
	}
	tssScript := gen.GetPkScript()
	destScript, err := r.decodeBtcAddressScript(pendingTx.GetTargetAddress())
	if err != nil {
		elog.Error("validateWithdrawTxContent decode target address", "txHash", txHash, "address", pendingTx.GetTargetAddress(), "err", err)
		return ErrInvalidWithdrawDestination
	}
	var destAmount int64
	for _, out := range btcTx.TxOut {
		if len(out.PkScript) > 0 && out.PkScript[0] == txscript.OP_RETURN {
			continue
		}
		if bytes.Equal(out.PkScript, destScript) {
			destAmount += out.Value
			continue
		}
		if !bytes.Equal(out.PkScript, tssScript) {
			elog.Error("validateWithdrawTxContent unexpected output script", "txHash", txHash,
				"generation", gen.GetGeneration(), "script", hex.EncodeToString(out.PkScript))
			return ErrInvalidWithdrawDestinationScript
		}
	}
	if destAmount <= 0 || destAmount > pendingTx.GetAmount() {
		elog.Error("validateWithdrawTxContent dest amount invalid", "txHash", txHash,
			"destAmount", destAmount, "expectAmount", pendingTx.GetAmount())
		return ErrInvalidWithdrawAmount
	}
	// The bridge pays the receiver `pending.Amount - fee`, where fee is bounded by
	// (estimateBtcFee) = (unsigned tx size + 108 bytes per input) * feeRate. Reject a payout
	// that burns an unreasonably large fee (the receiver would silently receive far less than
	// the pending amount). The signed tx's stripped size equals the unsigned size for segwit
	// inputs; include the witness size too and fall back to the +108/input estimate so the
	// bound always covers the bridge's fee calculation.
	fee := pendingTx.GetAmount() - destAmount
	if fee < 0 {
		return ErrInvalidWithdrawAmount
	}
	feeRate := pendingTx.GetFeeRate()
	if feeRate <= 0 {
		feeRate = 1
	}
	// A fee bump re-signs the payout at a higher rate and is recorded in consensus state
	// without rewriting the PendingTx, so the bound must use the higher accepted rate.
	bumpRate, err := r.latestAcceptedBumpFeeRate(pendingTx.GetTxHash())
	if err != nil {
		elog.Error("validateWithdrawTxContent bump fee rate", "txHash", txHash,
			"pendingTxHash", hex.EncodeToString(pendingTx.GetTxHash()), "err", err)
		return err
	}
	if bumpRate > feeRate {
		feeRate = bumpRate
	}
	feeBaseSize := int64(btcTx.SerializeSizeStripped()) + int64(len(btcTx.TxIn))*btcWitnessEstimatePerInput
	if signedSize := int64(btcTx.SerializeSize()); signedSize > feeBaseSize {
		feeBaseSize = signedSize
	}
	maxFee := feeBaseSize*feeRate + withdrawFeeToleranceSats
	if fee > maxFee {
		elog.Error("validateWithdrawTxContent fee too high", "txHash", txHash,
			"fee", fee, "maxFee", maxFee, "feeRate", feeRate,
			"amount", pendingTx.GetAmount(), "destAmount", destAmount)
		return ErrInvalidWithdrawAmount
	}

	return nil
}

const (
	// btcWitnessEstimatePerInput is the per-input witness size estimate used by the bridge's
	// estimateBtcFee (signature + pubkey + stack framing).
	btcWitnessEstimatePerInput = 108
	// withdrawFeeToleranceSats absorbs minor size differences (e.g. signature DER length).
	withdrawFeeToleranceSats = 546
)

// getCrossChainInfo reads the registered record for a cross-chain asset. It accepts both the
// original and the mapped spelling (exact spelling first), so governance and action paths that
// were handed either spelling resolve to the same record. The canonical key is the original
// symbol written by CommitDKG; this function only widens the lookup, it never rewrites it.
func (r *rgbx) getCrossChainInfo(symbol string) (*rtypes.CrossChainInfo, error) {
	raw, err := r.readCrossChainInfoRaw(symbol)
	if err != nil {
		return raw, err
	}
	effective, err := effectiveCrossChainInfo(raw, r.GetHeight())
	if err != nil {
		return raw, err
	}
	return effective, nil
}

// canonicalCrossChainSymbol resolves either accepted spelling of a cross-chain asset (BTC /
// XBTC, RGB20_USDT / XRGB20_USDT) to the symbol stored in its registered CrossChainInfo
// record, i.e. the original symbol written by CommitDKG. The exact spelling is tried first.
//
// Every consensus key derived from one action's symbol must go through this value before it is
// built: operation ids, the burn/lock ledger, pending payloads and the rolling bridge-limit
// counters. Otherwise a payer could submit the original and mapped spellings alternately and
// split one asset's accounting across two key spaces, bypassing the per-tx / window limits.
//
// A symbol with no registered record yields ErrGetCrossChainInfo, the same error the action
// boundaries already return when the asset is unknown (fail-closed).
func (r *rgbx) canonicalCrossChainSymbol(symbol string) (string, error) {
	trimmed := strings.TrimSpace(symbol)
	if trimmed == "" {
		return "", ErrGetCrossChainInfo
	}
	matched, value, err := readSymbolRecord(r.GetStateDB(), formatCrossChainInfoKey, trimmed)
	if err != nil {
		return "", ErrGetCrossChainInfo
	}
	info := &rtypes.CrossChainInfo{}
	if err = types.Decode(value, info); err != nil {
		return "", ErrGetCrossChainInfo
	}
	if canonical := formatSymbol(info.GetAssetSymbol()); canonical != "" {
		return canonical, nil
	}
	// A record written without AssetSymbol (not produced by CommitDKG) still has a
	// canonical key: the spelling that matched.
	return matched, nil
}

// crossChainAccountSymbol resolves a payload/action symbol to the account symbol used for
// balances, transfers and the operation ledger (e.g. BTC -> XBTC, XBTC -> XBTC). Registered
// assets go through the canonical record spelling first, so both spellings collapse onto one
// account. An unregistered symbol falls back to ensureCrossChainSymbol: production paths
// reject it before it can touch state, and direct (legacy) callers keep their previous key.
func (r *rgbx) crossChainAccountSymbol(symbol string) string {
	if canonical, err := r.canonicalCrossChainSymbol(symbol); err == nil {
		return ensureCrossChainSymbol(canonical)
	}
	return ensureCrossChainSymbol(symbol)
}

func (r *rgbx) decodeBtcAddressScript(addr string) ([]byte, error) {
	if addr == "" {
		return nil, types.ErrInvalidAddress
	}
	netName, err := r.getBtcNetName()
	if err != nil {
		return nil, err
	}
	return decodeBtcAddressScriptForNet(addr, netName)
}

// parseBtcTxIDStrict 严格解析 BtcTxProof.TxData 并返回解析后交易的 txid（规范身份）。
// 严格 = 解析后 reader 必须被完整消费（r.Len() == 0），任何尾部多余字节都直接拒绝。
//
// E1 修复（A）：btcwire 的 DeserializeNoWitness 只按需读取、不校验 reader 是否耗尽，
// 给一笔已上链交易追加任意尾部字节后解析结果完全相同（txid、输出、OP_RETURN 承诺、金额都不变），
// 只有原始字节变了 —— 这让所有"按原始字节取哈希"的身份判断都可被绕过（充值防双铸首当其冲）。
func parseBtcTxIDStrict(txHash string, txData []byte) ([]byte, error) {
	if len(txData) == 0 {
		elog.Error("parseBtcTxIDStrict empty btc tx data", "txHash", txHash)
		return nil, ErrInvalidBtcTxProof
	}
	reader := bytes.NewReader(txData)
	var btcTx wire.MsgTx
	if err := btcTx.DeserializeNoWitness(reader); err != nil {
		elog.Error("parseBtcTxIDStrict decode btc tx", "txHash", txHash, "err", err)
		return nil, ErrInvalidBtcTxProof
	}
	if reader.Len() != 0 {
		elog.Error("parseBtcTxIDStrict trailing bytes after btc tx", "txHash", txHash,
			"txDataLen", len(txData), "trailingLen", reader.Len())
		return nil, ErrInvalidBtcTxProof
	}
	txID := btcTx.TxHash()
	return txID.CloneBytes(), nil
}

// parseSpendingTxStrict 已删除：它保护的"归属 utxo id 可塑性"（E1 家族 A2）现在由更强的口径覆盖 ——
// mint / transfer 的内容判据一律取 merkle 认证过的 BtcTxProof.TxData（validateBtcTxProof 已拒尾随字节），
// 归属 utxo id 由解析后交易的 TxHash() 导出（见 checkConfirm / Exec_Confirm）。
// 充值侧的 parseBtcTxIDStrict 仍在用（充值 txid 直接来自用户提交的 TxData，没有 merkle 认证可依附）。

func (r *rgbx) validateBtcTxProof(txHash string, proof *rtypes.BtcTxProof) (*wire.MsgTx, error) {
	if proof == nil || len(proof.GetTxData()) == 0 {
		elog.Error("validateBtcTxProof empty btc proof", "txHash", txHash)
		return nil, ErrInvalidBtcTxProof
	}
	// Strict parse: rejects trailing bytes so the merkle-certified txid cannot diverge
	// from the raw bytes used elsewhere.
	btcTx, err := btcproof.ParseTxStrict(proof.GetTxData())
	if err != nil {
		elog.Error("validateBtcTxProof parse btc tx", "txHash", txHash, "err", err)
		return nil, ErrInvalidBtcTxProof
	}

	blockHashStr := proof.GetBlockHash()
	header, err := r.getBtcHeader(proof.GetBlockHeight())
	if err != nil {
		elog.Error("validateBtcTxProof get btc header", "txHash", txHash,
			"blockHash", blockHashStr, "height", proof.GetBlockHeight(), "err", err)
		return nil, ErrGetBtcHeader
	}
	if header.GetHash() != blockHashStr || header.GetHeight() != proof.GetBlockHeight() {
		elog.Error("validateBtcTxProof header mismatch", "txHash", txHash,
			"expectHash", blockHashStr, "actualHash", header.GetHash(),
			"expectHeight", proof.GetBlockHeight(), "actualHeight", header.GetHeight())
		return nil, ErrInvalidBtcProofBlock
	}

	headerMerkleRoot, err := chainhash.NewHashFromStr(header.GetMerkleRoot())
	if err != nil {
		elog.Error("validateBtcTxProof invalid header merkleRoot", "txHash", txHash,
			"merkleRoot", header.GetMerkleRoot(), "err", err)
		return nil, ErrInvalidBtcProofMerkle
	}

	// Coinbase binding (H1): the block's coinbase transaction must be supplied and its
	// inclusion branch must have the same depth as the proven transaction's branch.
	// This blocks the 64-byte fake-tx attack where txid(F)||Y is mined as a real tx T
	// and Y is prepended to T's branch: the forged main branch is one level deeper than
	// the real coinbase branch.
	if len(proof.GetCoinbaseTxData()) == 0 {
		elog.Error("validateBtcTxProof empty coinbase tx data", "txHash", txHash,
			"blockHash", blockHashStr)
		return nil, ErrInvalidBtcTxProof
	}
	coinbaseTx, err := btcproof.ParseCoinbaseStrict(proof.GetCoinbaseTxData())
	if err != nil {
		elog.Error("validateBtcTxProof parse coinbase tx", "txHash", txHash, "err", err)
		return nil, ErrInvalidBtcTxProof
	}

	txID := btcTx.TxHash()
	coinbaseTxID := coinbaseTx.TxHash()
	if err := btcproof.VerifyMerkle(txID.CloneBytes(), proof.GetTxIndex(), proof.GetMerkleProof(),
		coinbaseTxID.CloneBytes(), proof.GetCoinbaseMerkleProof(), headerMerkleRoot.CloneBytes()); err != nil {
		if errors.Is(err, btcproof.ErrMerkleRootMismatch) {
			elog.Error("validateBtcTxProof merkle root not match", "txHash", txHash,
				"expectMerkleRoot", header.GetMerkleRoot(),
				"merkleProof", merkleProof2String(proof.GetMerkleProof()),
				"coinbaseMerkleProof", merkleProof2String(proof.GetCoinbaseMerkleProof()),
				"err", err)
		} else {
			elog.Error("validateBtcTxProof invalid merkle proof", "txHash", txHash,
				"txIndex", proof.GetTxIndex(),
				"merkleProofLen", len(proof.GetMerkleProof()),
				"coinbaseMerkleProofLen", len(proof.GetCoinbaseMerkleProof()),
				"err", err)
		}
		return nil, ErrInvalidBtcProofMerkle
	}
	return btcTx, nil
}

// getBtcCanonicalTip 从**当前执行区块的 statedb**读 lightclient 的 canonical BTC tip
// （mavl-lightclient-btc-lastheader），不经过 tip-state query。
//
// 为什么必须读执行状态的 statedb：GetAPI().Query 不绑定 StateHash，执行器只能按链上当前 tip
// 开一个全新的 statedb 来回答，历史重放 / 追赶同步时校验证明会对着错误的链状态；而共识判定
// 必须只依赖"本区块执行时的父状态 + 本区块已执行交易写入"这一份确定性视图。
//
// 头链还没写入过任何头时返回零值头（Hash == ""），调用方按"无 tip"处理（fail-closed）。
func (r *rgbx) getBtcCanonicalTip() (*ltypes.BtcHeader, error) {
	header := &ltypes.BtcHeader{}
	err := readDB(r.GetStateDB(), ltypes.BtcLastHeaderStateKey(), header)
	if errors.Is(err, types.ErrNotFound) {
		return header, nil
	}
	if err != nil {
		elog.Error("getBtcCanonicalTip read executing statedb", "err", err)
		return nil, err
	}
	return header, nil
}

// btcConfirmations proofHeight 处的块在 tipHeight 处的确认数（含该块自身）：tip == proofHeight 时为 1。
// tip 还没到该高度（含 canonical 链被重组回退到该块之前）时为 0 —— 这正是 B8 想让"重组"可见的地方。
func btcConfirmations(tipHeight, proofHeight uint64) uint64 {
	if tipHeight < proofHeight {
		return 0
	}
	return tipHeight - proofHeight + 1
}

// checkBtcConfirmations 链上最小确认数（B8）：要求
//
//	canonical tip 高度 >= proof.BlockHeight + N - 1        （N = rgbxCfg.MinBtcConfirmations，默认 6）
//
// 即证明所在 BTC 区块在链上被确认至少 N 个块，否则拒绝。
//
// 两个调用点（checkDeposit / checkWithdrawConfirm）都把它安排在**其它校验全部通过之后**：
// 确认深度是**会随时间自愈**的暂时状态（tip 前进即满足）；而被重组回退时它又会重新不满足 ——
// 后者正是本项要的效果：头链能跟随重组回退（B3/B4）之后，链上"看得见的深度"才有意义。
// 相比 txid 去重 / 严格解析 / OP_RETURN 承诺 / 金额校验这些**永久性**判定，暂时性的拒绝必须排在后面，
// 否则"这份证明永远无效"会被报成"确认不足"，把运维引向等待。
//
// fail-closed：查询不到 canonical tip（lightclient 不可用、头链为空）时同样拒绝 ——
// 确定不了深度就不能默认深度足够。
func (r *rgbx) checkBtcConfirmations(action, txHash string, proof *rtypes.BtcTxProof, extra int64) error {
	required := rgbxCfg.MinBtcConfirmations
	if required <= 0 {
		// 防御性兜底：initCfg 保证 > 0（<= 0 取默认值）；此处覆盖绕过 Init 直接构造的调用方。
		required = defaultMinBtcConfirmations
	}
	// Large deposits may require a deeper confirmation depth (governed config). The extra
	// applies only to deposits; withdrawals pass 0.
	required += extra
	height := proof.GetBlockHeight()

	tip, err := r.getBtcCanonicalTip()
	if err != nil {
		elog.Error("checkBtcConfirmations get canonical tip", "action", action, "txHash", txHash,
			"proofHeight", height, "required", required, "err", err)
		return fmt.Errorf("%w: tipHeight=unknown proofHeight=%d required=%d err=%v",
			ErrInsufficientBtcConfirmations, height, required, err)
	}
	if tip.GetHash() == "" {
		elog.Error("checkBtcConfirmations empty canonical tip", "action", action, "txHash", txHash,
			"proofHeight", height, "required", required)
		return fmt.Errorf("%w: tipHeight=none proofHeight=%d required=%d",
			ErrInsufficientBtcConfirmations, height, required)
	}

	confs := btcConfirmations(tip.GetHeight(), height)
	if confs < uint64(required) {
		elog.Error("checkBtcConfirmations insufficient confirmations", "action", action, "txHash", txHash,
			"tipHeight", tip.GetHeight(), "proofHeight", height, "confirmations", confs, "required", required)
		return fmt.Errorf("%w: tipHeight=%d proofHeight=%d confirmations=%d required=%d",
			ErrInsufficientBtcConfirmations, tip.GetHeight(), height, confs, required)
	}
	return nil
}

// getBtcHeader reads the canonical BTC header at height from the executing block's statedb
// (lightclient's consensus header table). A missing entry fails closed: consensus validation
// must never fall back to the node-private LocalDB index or a tip-state query.
//
// The canonical tip bounds the readable heights. The lightclient state layout no longer
// deletes headers above the tip after a reorg; it only hides them by this read boundary.
// Without the height <= tip.Height check a reorg that lowers the tip would still serve stale
// headers from the abandoned branch to mint/transfer confirmations (which do not run the
// confirmation-depth check). Missing/corrupt tip or a height above the tip fails closed.
func (r *rgbx) getBtcHeader(height uint64) (*ltypes.BtcHeader, error) {
	tip := &ltypes.BtcHeader{}
	if err := readDB(r.GetStateDB(), ltypes.BtcLastHeaderStateKey(), tip); err != nil {
		elog.Error("getBtcHeader read canonical tip", "height", height, "err", err)
		return nil, err
	}
	if tip.GetHash() == "" {
		elog.Error("getBtcHeader empty canonical tip", "height", height)
		return nil, types.ErrNotFound
	}
	if height > tip.GetHeight() {
		elog.Error("getBtcHeader height above canonical tip", "height", height, "tipHeight", tip.GetHeight())
		return nil, types.ErrNotFound
	}
	// Per-height headers are stored in lightclient's compact consensus-state encoding
	// (raw 80-byte header + height); decode via DecodeBtcHeaderState to reconstruct the
	// full header (hash / merkleRoot / height / version / time / bits / nonce / prevHash).
	// Writing/reading the full proto layout here would fail closed on decode.
	raw, err := r.GetStateDB().Get(ltypes.BtcHeaderStateKey(height))
	if err != nil {
		elog.Error("getBtcHeader read executing statedb", "height", height, "err", err)
		return nil, err
	}
	if len(raw) == 0 {
		elog.Error("getBtcHeader empty value in consensus state", "height", height)
		return nil, types.ErrNotFound
	}
	header, err := ltypes.DecodeBtcHeaderState(raw)
	if err != nil {
		elog.Error("getBtcHeader decode compact btc header state", "height", height, "err", err)
		return nil, err
	}
	if header.GetHeight() != height {
		elog.Error("getBtcHeader height mismatch", "keyHeight", height, "storedHeight", header.GetHeight())
		return nil, types.ErrNotFound
	}
	if header.GetHash() == "" {
		elog.Error("getBtcHeader empty header in consensus state", "height", height)
		return nil, types.ErrNotFound
	}
	return header, nil
}

// hasWithdrawCommitmentMarker reports whether any OP_RETURN output carries the
// `rgbx:withdraw:` marker. The bridge's withdrawal payouts always carry it; a BTC funding
// transaction that does is a withdrawal (possibly paying a derived deposit script), and must
// never be claimable as a deposit (F1).
func hasWithdrawCommitmentMarker(tx *wire.MsgTx) bool {
	prefix := []byte(withdrawCommitmentPrefix)
	for _, out := range tx.TxOut {
		if opReturnContainsPrefix(out.PkScript, prefix) {
			return true
		}
	}
	return false
}

// opReturnContainsPrefix decodes the push-data items of an OP_RETURN script and reports
// whether any item starts with prefix. Non-data opcodes terminate the scan (fail-closed:
// standard bridge outputs are single-push null data).
func opReturnContainsPrefix(script, prefix []byte) bool {
	if len(script) < 2 || script[0] != txscript.OP_RETURN {
		return false
	}
	for i := 1; i < len(script); {
		op := script[i]
		i++
		var n int
		switch {
		case op < txscript.OP_PUSHDATA1:
			n = int(op)
		case op == txscript.OP_PUSHDATA1:
			if len(script)-i < 1 {
				return false
			}
			n = int(script[i])
			i++
		case op == txscript.OP_PUSHDATA2:
			if len(script)-i < 2 {
				return false
			}
			n = int(uint16(script[i]) | uint16(script[i+1])<<8)
			i += 2
		case op == txscript.OP_PUSHDATA4:
			if len(script)-i < 4 {
				return false
			}
			n64 := uint64(script[i]) | uint64(script[i+1])<<8 |
				uint64(script[i+2])<<16 | uint64(script[i+3])<<24
			if n64 > uint64(len(script)-i-4) {
				return false
			}
			n = int(n64)
			i += 4
		default:
			return false
		}
		if len(script)-i < n {
			return false
		}
		if bytes.HasPrefix(script[i:i+n], prefix) {
			return true
		}
		i += n
	}
	return false
}

// 提现确认一律要求 OP_RETURN 承诺 rgbx:withdraw:<chain33 burn txHash>，所有资产（含 RGB20）都把放款
// 交易绑定到该笔 burn；RGB20 的金额/收款方由 consignment 承载，不走链上的 validateWithdrawTxContent。
// 充值侧自 v1 起**没有**这一层：绑定改由 P2WSH 派生承担（见文件头的"充值绑定"注释）。
func hasWithdrawCommitment(tx *wire.MsgTx, chain33TxHash []byte) bool {
	expectData := append([]byte(withdrawCommitmentPrefix), chain33TxHash...)
	return hasExpectedOpReturnData(tx, expectData)
}

func hasExpectedOpReturnData(tx *wire.MsgTx, expectData []byte) bool {
	expectScript, err := txscript.NullDataScript(expectData)
	if err != nil {
		elog.Error("hasExpectedOpReturnData null data script", "err", err)
		return false
	}
	for _, out := range tx.TxOut {
		if len(out.PkScript) == 0 || out.PkScript[0] != txscript.OP_RETURN {
			continue
		}
		if bytes.Equal(out.PkScript, expectScript) {
			return true
		}
	}
	return false
}
