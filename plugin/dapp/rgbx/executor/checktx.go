package executor

import (
	"bytes"
	"encoding/hex"
	"errors"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

var (
	ErrInvalidSymbolLength           = errors.New("invalid asset symbol length")
	ErrInvalidAssetKind              = errors.New("invalid cross chain asset kind")
	ErrCrossChainPrecisionAlreadySet = errors.New("cross chain asset precision already set")
	ErrInvalidAssetAmount            = errors.New("invalid asset amount")
	ErrInvalidMetaHashLength         = errors.New("invalid meta hash length")
	ErrNilGenesisOut                 = errors.New("nil genesis output")
	ErrDuplicateAssetSymbol          = errors.New("duplicate asset symbol")
	ErrAssetNotExist                 = errors.New("asset not exist")
	ErrDecodeBtcTx                   = errors.New("decode btc tx error")
	ErrPendingTxNotExist             = errors.New("pending tx not exist")
	// ErrInvalidConfirmActionType a Confirm carries an action type that no pending record can
	// have (only mint, transfer and withdraw produce a pending tx that Confirm may settle).
	ErrInvalidConfirmActionType = errors.New("invalid confirm action type")
	// ErrConfirmActionTypeMismatch Confirm.ActionType disagrees with the ActionType recorded on
	// the pending tx it confirms. The payload bytes can decode as more than one action message,
	// so dispatching on the attacker-supplied Confirm.ActionType alone would settle a pending
	// tx as a different action than the one it was created for.
	ErrConfirmActionTypeMismatch = errors.New("confirm action type mismatch")
	// ErrConfirmPendingPositionMismatch Confirm's (TxBlockHeight, TxIndex) disagrees with the
	// position recorded on the consensus pending record for confirm.TxHash. The pending identity
	// is its tx hash; pinning the position stops replaying the same confirm against a fabricated
	// block position.
	ErrConfirmPendingPositionMismatch = errors.New("confirm pending position mismatch")
	// ErrConfirmOutputIndexOutOfRange the certified BTC tx has no output at opRetOutputIdx+1,
	// which is the default owner/change output for mint/transfer settlement.
	ErrConfirmOutputIndexOutOfRange     = errors.New("confirm owner/change output missing")
	ErrConfirmPayloadNotExist           = errors.New("confirm payload not exist")
	ErrTxAlreadyConfirmed               = errors.New("tx already confirmed")
	ErrConfirmedHashNotEqual            = errors.New("confirmed hash not equal")
	ErrSpendingInputNotEqual            = errors.New("spending input not equal")
	ErrFromUtxoPkScriptNotSet           = errors.New("ErrFromUtxoPkScriptNotSet")
	ErrInvalidAssetPrecision            = errors.New("ErrInvalidAssetPrecision")
	ErrInvalidAssetSender               = errors.New("ErrInvalidAssetSender")
	ErrInvalidFromUtxo                  = errors.New("invalid from utxo")
	ErrInvalidSpendingTxIn              = errors.New("invalid spending tx input")
	ErrInvalidWithdrawAmount            = errors.New("invalid withdraw amount")
	ErrInvalidWithdrawDestination       = errors.New("invalid withdraw destination")
	ErrInvalidWithdrawDestinationScript = errors.New("invalid withdraw destination script")
	// ErrWithdrawToDepositScript 提现目标**就是提现发起人自己的充值脚本**
	// （program == P2WSH(tx.From(), 本 symbol 的 tssPub)）。
	//
	// E15-a 卫生项（纵深防御）：提现是 receiverPaysFee=true（btcwallet.go buildTransaction），
	// 收款输出只有 amount−fee；而去掉充值 OP_RETURN 后，链上充值判定取的是"实际付到派生
	// P2WSH 的输出值"（validateDepositTxContentWithGeneration 累加实际输出，**不是**名义金额）。
	// 两条前提合起来 ⇒ 把提现目标填成自己的充值地址再拿那笔付款当充值证明，这一圈
	// **是自我限制的**：用户每轮净亏一次手续费，桥的总资产不变（BTC 落在桥自己控制的
	// P2WSH 里，用户拿不走），真实后果只是主池流动性被反复抽干（其他用户提现可能因
	// 主池不足而失败）。所以这是低成本卫生项，不是"资金被偷"级紧急项。
	// **这两个前提不要被改掉**（提现保持 receiverPaysFee=true；充值金额保持"实际输出值"）。
	//
	// 只拒"我们自己的充值脚本"，**不拒一般的 P2WSH**：交易所/多签钱包/闪电通道大量使用
	// P2WSH 与 P2TR 地址，一刀切会把合法提现也拒了。
	ErrWithdrawToDepositScript = errors.New("withdraw destination is a bridge deposit script")
	ErrInvalidDepositAmount    = errors.New("invalid deposit amount")
	ErrInvalidDepositAddress   = errors.New("invalid deposit address")
	// ErrInvalidDepositScript 充值交易里没有任何输出付给该用户的 P2WSH 派生脚本
	// （充值地址错 / tssPub 换代 / 用户打到了别的地址）。与 ErrInvalidDepositAmount 分开，
	// 便于桥侧把"地址不对"与"金额不对"区分开。旧 OP_RETURN 承诺口径（ErrInvalidDepositCommitment）
	// 已随硬切删除：v1 的绑定完全由派生承担（见 validate_proof.go 的"充值绑定"注释）。
	ErrInvalidDepositScript = errors.New("invalid deposit p2wsh script")
	// ErrDepositTxIsWithdrawPayout a BTC-class deposit proof points at a BTC transaction that
	// contains a `rgbx:withdraw:` commitment, i.e. a bridge withdrawal payout. Accepting it as
	// a deposit would let the payee register the derived deposit script and claim the same
	// withdrawal transaction again (double mint). Rejected regardless of registration order.
	ErrDepositTxIsWithdrawPayout = errors.New("deposit btc tx is a withdrawal payout")
	// ErrDepositScriptNotRegistered BTC 充值地址没有经链上 RegisterDepositScript 登记。
	// 未登记的地址不在桥的 watch 集里；允许它认领 BTC 充值会让"提现到自己另一个未登记充值地址
	// → 再用同一笔 BTC 付款认领充值"形成绕开 E15-a 的自循环（主池流动性被抽干）。
	ErrDepositScriptNotRegistered = errors.New("deposit script not registered")
	// ErrDepositScriptMismatch 链上登记项与当前 (depositAddress, BTC tssPub) 的派生结果不一致
	// （脚本 / 规格 / userID 不符，或 tssPub 已换代）。登记记录必须是当前派生脚本的精确快照。
	ErrDepositScriptMismatch = errors.New("deposit script registration mismatch")
	// ErrRgbAssetIdentityNotSet the RGB20 asset has no contractId / schemaId / seal-script
	// version recorded yet. Those are issuance-time facts written once by crossChainAssetMeta;
	// until they are set the RGB deposit path fails closed (BTC-class assets never read them).
	ErrRgbAssetIdentityNotSet = errors.New("rgb asset identity is not configured")
	// ErrInvalidDepositSealScript an RGB20 deposit's sealScript is empty or does not equal the
	// per-user RGB seal program derived from (depositAddress, BTC TSS pubkey). It is covered
	// by thresholdSig, but is also checked explicitly: a group signature over an empty/wrong
	// seal must not be able to redirect the mint.
	ErrInvalidDepositSealScript = errors.New("invalid rgb deposit seal script")
	// ErrRgbAssetIdentityConflict crossChainAssetMeta tries to change an RGB identity value
	// that is already recorded. Identity is write-once (like precision).
	ErrRgbAssetIdentityConflict = errors.New("rgb asset identity already recorded with another value")
	// ErrUnsupportedRgbSealScriptVersion an unknown seal derivation version was submitted.
	// Only 0 (unset) and 1 (this derivation) are defined.
	ErrUnsupportedRgbSealScriptVersion = errors.New("unsupported rgb seal script version")
	// ErrUnsupportedBtcDepositScriptVersion the on-chain BTC deposit script derivation
	// version is missing or unknown to this build. Only version 1 (p2wsh-deposit-v1) is
	// implemented; failing closed keeps a future scheme from being used with the wrong script.
	ErrUnsupportedBtcDepositScriptVersion = errors.New("unsupported btc deposit script version")
	ErrInvalidWithdrawFeeRate             = errors.New("invalid withdraw fee rate")
	// ErrHeightIndexLimitReached a per-height request list (bump/abandon) reached its bound.
	ErrHeightIndexLimitReached = errors.New("per-height request list limit reached")
	// ErrRgb20WithdrawFeeRateNotAllowed RGB20 提现不接受用户自带的矿工费率：费率由桥
	// 按 estimatesmartfee 估算并夹到治理上限后决定，链上这个字段只允许是 0。
	ErrRgb20WithdrawFeeRateNotAllowed   = errors.New("rgb20 withdraw must not set a fee rate")
	ErrInvalidAssetSymbol               = errors.New("invalid asset symbol")
	ErrInvalidBtcTxProof                = errors.New("invalid btc tx proof")
	ErrWithdrawConfirmTimeoutNotAllowed = errors.New("withdraw confirm timeout not allowed")
	ErrInvalidBtcBlockHash              = errors.New("invalid btc block hash")
	ErrGetBtcHeader                     = errors.New("get btc header error")
	ErrInvalidBtcProofBlock             = errors.New("invalid btc proof block info")
	ErrInvalidBtcProofCommitment        = errors.New("invalid btc withdraw commitment")
	ErrInvalidBtcProofMerkle            = errors.New("invalid btc merkle proof")
	ErrCalcBtcMerkleRoot                = errors.New("calc btc merkle root error")
	ErrInvalidCrossChainInfo            = errors.New("invalid cross chain info")
	ErrNewAccountDB                     = errors.New("new account db error")
	ErrGetCrossChainInfo                = errors.New("get cross chain info error")
	// ErrDuplicateDepositProof 充值证明的 btc-txid 已被用于铸造（E1 去重）。
	// 定义在 rtypes 以便桥侧用 errors.Is 做 typed 匹配（neutrino rgb20/deposit.go）。
	ErrDuplicateDepositProof    = rtypes.ErrDuplicateDepositProof
	ErrInvalidGuardianCommitter = errors.New("invalid guardian committer")
	ErrDuplicateDKGCommit       = errors.New("duplicate dkg commit")
	ErrGetGuardianNodeAddress   = errors.New("get guardian node address error")
	ErrGetDkgConfirmations      = errors.New("get dkg confirmations error")
	ErrDkgCommitMismatch        = errors.New("dkg commit fields mismatch")
	ErrDkgGenerationMismatch    = rtypes.ErrDkgGenerationMismatch
	ErrDkgAnchorKeyMismatch     = rtypes.ErrDkgAnchorKeyMismatch
	ErrDkgAnchorUnavailable     = rtypes.ErrDkgAnchorUnavailable
	ErrInvalidDkgAddress        = errors.New("invalid dkg address")
	// ErrInvalidConsignmentHash the Confirm carries a consignment hash that is neither empty nor
	// a 32-byte sha256. Any other length cannot be the digest of a consignment.
	ErrInvalidConsignmentHash = errors.New("invalid consignment hash")
	// ErrConsignmentHashNotAllowed a non-empty consignment hash was attached to a withdrawal
	// whose on-chain asset is not an RGB20 cross-chain asset (BTC-class payouts have no
	// consignment; accepting one would record a hash that means nothing).
	ErrConsignmentHashNotAllowed = errors.New("consignment hash not allowed for this asset")
	// ErrThresholdSigNotAllowed a non-empty thresholdSig was attached to a withdrawal whose
	// on-chain asset is not an RGB20 cross-chain asset. Only RGB20 withdrawal confirms carry a
	// TSS group signature over (burnTxHash, btcTxid, consignmentHash).
	ErrThresholdSigNotAllowed = errors.New("threshold signature not allowed for this asset")
	// ErrWithdrawAlreadyConfirmed 同一笔提现 burn 已被结算（放款）过（S3）。
	// 文案保留 "already confirmed" 子串：桥侧重试路径按该子串把重复提交视为幂等成功
	// （neutrino commitWithdrawConfirm 对含 "already confirmed" 的错误不再重试）。
	ErrWithdrawAlreadyConfirmed = errors.New("withdraw already confirmed")
	// ErrMintAlreadyConfirmed 同一笔 mint 确认已在共识状态里结算过（E14）。
	// 与提现侧 S3 对称：判据是 stateDB 的 formatConfirmUsedKey（见 checkConfirmNotUsed）。
	// 文案同样保留 "already confirmed" 子串：桥侧 commitPendingTx 按该子串把重复提交视为幂等成功。
	ErrMintAlreadyConfirmed = errors.New("mint already confirmed")
	// ErrTransferAlreadyConfirmed 同一笔 transfer 确认已在共识状态里结算过（E14，与 mint 侧对称）。
	// mint 与 transfer 是 Exec_Confirm 里仅有的两条走 UtxoProof/SpendingTx 的结算分支，
	// 二者的去重键与理由完全相同（见 formatConfirmUsedKey）。
	ErrTransferAlreadyConfirmed = errors.New("transfer already confirmed")
	// ErrInsufficientBtcConfirmations B8：证明所在 BTC 区块在 canonical 头链里的确认数不足
	// （tip.Height < proof.BlockHeight + minBtcConfirmations - 1），或无法确定 tip
	// （查询失败 / 头链为空）时一律拒绝。错误信息带 tip 高度 / 证明高度 / 要求的 N。
	ErrInsufficientBtcConfirmations = errors.New("insufficient btc confirmations")
	// ErrInvalidOperationID operationId 派生输入非法（提现侧 symbol/burn 哈希异常）。
	// 与 ErrOperationNotExist 分开：这是"算不出 id"，不是"没记录过"。
	ErrInvalidOperationID = errors.New("invalid operation id")
	// ErrOperationNotExist 提现结算时，共识状态里没有对应的提现销毁台账记录（S2）。
	// 含义：这笔 burn 没有经过 Exec_Withdraw 的锁定登记（或状态被回滚/损坏），不允许放款。
	ErrOperationNotExist = errors.New("operation not recorded")
	// ErrOperationMismatch 台账记录与本次结算的**身份**不一致（S2）：kind/symbol/chain33 交易哈希对不上。
	ErrOperationMismatch = errors.New("operation record mismatch")
	// ErrOperationAmountMismatch 台账记录的金额与 payload 里的提现金额不一致（S2）。
	// 含义：本次要销毁的额度不是锁定时登记的那笔额度，拒绝。
	ErrOperationAmountMismatch = errors.New("operation amount mismatch")
	// ErrDuplicateOperation 同一 operationId 已被登记（S2）：台账只可新增、不可改/不可重复入账。
	ErrDuplicateOperation = errors.New("duplicate operation")
	// ErrInsufficientMintedSupply 待销毁额度超过台账里的"已铸造 − 已销毁"（S2）。
	// 含义：这笔提现没有对应的充值铸造记录（proof-of-mint 不成立），拒绝放款。
	ErrInsufficientMintedSupply = errors.New("insufficient minted supply")
	// ErrInvalidUnlockRequest the Unlock action is missing its required identity (empty burnTxHash).
	ErrInvalidUnlockRequest = errors.New("invalid unlock request")
	// ErrWithdrawNotExist no Withdraw payload can be read for the burn hash referenced by Unlock.
	// Meaning: the hash does not name a withdrawal that was locked on chain (or state is unreadable).
	ErrWithdrawNotExist = errors.New("withdraw not exist")
	// ErrWithdrawAlreadyFinal the burn already reached a terminal state: settled (paid out through
	// Confirm) or released (refunded through Unlock). A burn can have only one terminal state.
	ErrWithdrawAlreadyFinal = errors.New("withdraw already final")
	// ErrOperationOwnerMismatch the ledger record's owner differs from the owner in the Unlock
	// payload. The refund recipient is the ledger's owner, so a mismatch means the signed message
	// does not describe this burn.
	ErrOperationOwnerMismatch = errors.New("operation owner mismatch")
	// ErrInvalidBridgeConfig the bridge config snapshot is malformed: negative limits, or a
	// global (empty symbol) record that carries per-asset numeric limits.
	ErrInvalidBridgeConfig = errors.New("invalid bridge config")
	// ErrBridgeConfigApplyExists an apply record with the same transaction hash already exists.
	ErrBridgeConfigApplyExists = errors.New("bridge config apply already exists")
	// ErrBridgeConfigApplyNotExist no apply record exists for the referenced apply id.
	ErrBridgeConfigApplyNotExist = errors.New("bridge config apply not exist")
	// ErrBridgeConfigNotPending the apply record is not awaiting approval (already approved).
	ErrBridgeConfigNotPending = errors.New("bridge config apply not pending")
	// ErrBridgeDepositPaused the governance-approved global config pauses deposits.
	ErrBridgeDepositPaused = errors.New("bridge deposit paused")
	// ErrBridgeWithdrawPaused the governance-approved global config pauses withdrawals.
	ErrBridgeWithdrawPaused = errors.New("bridge withdraw paused")
	// ErrBridgeWithdrawLimitExceeded a withdrawal exceeds maxPerTx or a rolling window limit.
	ErrBridgeWithdrawLimitExceeded = errors.New("bridge withdraw limit exceeded")
	// ErrBridgeMintLimitExceeded a deposit exceeds maxMintPerWindow.
	ErrBridgeMintLimitExceeded = errors.New("bridge mint limit exceeded")
	// ErrInvalidAbandonRequest the abandon proposal is missing its required identity
	// (burnTxHash / owner).
	ErrInvalidAbandonRequest = errors.New("invalid abandon request")
	// ErrInvalidDepositScriptRequest the deposit-script registration has no usable user id,
	// or its derivation inputs (pubkey / user id) are invalid.
	ErrInvalidDepositScriptRequest = errors.New("invalid deposit script registration")
	// ErrInvalidBumpWithdrawFeeRequest the fee-bump request names no withdrawal.
	ErrInvalidBumpWithdrawFeeRequest = errors.New("invalid bump withdraw fee request")
	// ErrBumpWithdrawFeeNotSupported only BTC-class withdrawals can be bumped. RGB20 withdrawals
	// never carry a fee rate (the bridge selects it and the chain rejects any non-zero value at
	// withdraw time), so there is no rate for a bump request to raise.
	ErrBumpWithdrawFeeNotSupported = errors.New("bump withdraw fee not supported for this asset")
	// ErrBumpWithdrawFeeNotOwner the submitter is not the withdrawal's original sender.
	// Only that sender may ask the bridge to re-sign the withdrawal with a higher fee.
	ErrBumpWithdrawFeeNotOwner = errors.New("bump withdraw fee not owner")
	// ErrBumpWithdrawFeeRateNotHigher the requested rate is not higher than the effective old
	// rate, defined as max(original withdrawal rate, latest accepted bump rate). Monotonicity is
	// enforced on chain: a lower later request cannot lower the fee bound used to validate an
	// already-signed confirm. Repeating the exact latest accepted bump rate is idempotent.
	ErrBumpWithdrawFeeRateNotHigher = errors.New("bump withdraw fee rate not higher")
	// ErrInvalidBumpWithdrawFeeRecord the stored latest-bump record is corrupt or does not
	// match the withdrawal it is indexed by (fail-closed on the withdrawal fee bound).
	ErrInvalidBumpWithdrawFeeRecord = errors.New("invalid bump withdraw fee record")
	// ErrBtcNetNameNotPinned the BTC network name has not been pinned in consensus state yet,
	// or the pinned record is corrupt (fail-closed).
	ErrBtcNetNameNotPinned = errors.New("btc net name not pinned")
	// ErrBtcNetNameMismatch the BTC address/network being validated disagrees with the network
	// name pinned in consensus state.
	ErrBtcNetNameMismatch = errors.New("btc net name mismatch")
	// ErrNoActiveCrossChainGeneration no registered generation has activated yet at the
	// queried height (fail-closed: nothing may use the asset's key material).
	ErrNoActiveCrossChainGeneration = errors.New("no active cross chain generation")
	// ErrDepositGenerationNotActive the registered deposit item belongs to a generation that
	// is not effective at the current height.
	ErrDepositGenerationNotActive = errors.New("deposit script generation not active")
	// ErrDepositGenerationRetired the registered deposit item belongs to a generation past
	// its transition window; claims are refused (fail-closed).
	ErrDepositGenerationRetired = errors.New("deposit script generation retired")
	// ErrDepositGenerationAmbiguous the BTC transaction pays the same amount to more than one
	// registered generation of this deposit address, so the claim cannot be attributed.
	ErrDepositGenerationAmbiguous = errors.New("deposit script generation ambiguous")
	// ErrInvalidThresholdRotation the rotation apply/approve payload is malformed.
	ErrInvalidThresholdRotation = errors.New("invalid threshold rotation")
	// ErrThresholdRotationInvalidGeneration the requested generation is not the next
	// sequential generation (no skipping and no overwriting an existing generation).
	ErrThresholdRotationInvalidGeneration = errors.New("threshold rotation generation invalid")
	// ErrThresholdRotationKeyReuse the rotation reuses key material from an existing generation.
	ErrThresholdRotationKeyReuse = errors.New("threshold rotation reuses existing key material")
	// ErrThresholdRotationInvalidActivation the activation height does not increase or falls
	// inside the rotation timelock.
	ErrThresholdRotationInvalidActivation = errors.New("threshold rotation activation height invalid")
	// ErrThresholdRotationApplyNotExist no threshold rotation record exists for the apply id.
	ErrThresholdRotationApplyNotExist = errors.New("threshold rotation apply not exist")
	// ErrThresholdRotationNotPending the threshold rotation was not fully guardian-confirmed
	// or was already approved.
	ErrThresholdRotationNotPending = errors.New("threshold rotation not pending")
	// ErrThresholdRotationSnapshotMismatch guardian submissions for one apply id disagree.
	ErrThresholdRotationSnapshotMismatch = errors.New("threshold rotation snapshot mismatch")
)

const (
	maxBtcFeeRate        = int64(1000)
	minBtcWithdrawAmount = int64(546)
	// minRgb20WithdrawAmount RGB20 提现最小金额（token 最小单位口径）。
	minRgb20WithdrawAmount = int64(1)
)

// CheckTx 实现自定义检验交易接口，供框架调用
func (r *rgbx) CheckTx(tx *types.Transaction, index int) error {

	txHash := hex.EncodeToString(tx.Hash())
	action := &rtypes.RgbxAction{}
	err := types.Decode(tx.GetPayload(), action)
	if err != nil {
		elog.Error("CheckTx", "txHash", txHash, "Decode payload error", err)
		return types.ErrActionNotSupport
	}

	switch action.Ty {
	case rtypes.TyMintAction:
		err = r.checkMint(txHash, action.GetMint())
	case rtypes.TyTransferAction:
		err = r.checkTransfer(tx, txHash, action.GetTransfer())
	case rtypes.TyCommitDKGAction:
		err = r.checkCommitDKG(txHash, tx.From(), action.GetCommitDKG())
	case rtypes.TyDepositAsset:
		err = r.checkDeposit(txHash, action.GetDeposit())
	case rtypes.TyWithdrawAsset:
		err = r.checkWithdraw(tx.From(), txHash, action.GetWithdraw())
	case rtypes.TyCrossChainMetaAction:
		err = r.checkCrossChainMeta(txHash, tx.From(), action.GetCrossChainMeta())
	case rtypes.TyConfirmAction:
		err = r.checkConfirm(tx.From(), txHash, action.GetConfirm())
	case rtypes.TyUnlockAsset:
		err = r.checkUnlock(txHash, action.GetUnlock())
	case rtypes.TyBridgeConfigApply:
		err = r.checkBridgeConfigApply(action.GetBridgeConfigApply())
	case rtypes.TyBridgeConfigApprove:
		err = r.checkBridgeConfigApprove(action.GetBridgeConfigApprove())
	case rtypes.TyAbandonWithdraw:
		err = r.checkAbandon(txHash, action.GetAbandon())
	case rtypes.TyRegisterDepositScript:
		err = r.checkRegisterDepositScript(txHash, tx.From())
	case rtypes.TyBumpWithdrawFee:
		err = r.checkBumpWithdrawFee(tx.From(), txHash, action.GetBumpWithdrawFee())
	case rtypes.TyThresholdRotationApply:
		err = r.checkThresholdRotationApply(txHash, tx.From(), action.GetThresholdRotationApply())
	case rtypes.TyThresholdRotationApprove:
		err = r.checkThresholdRotationApprove(txHash, action.GetThresholdRotationApprove())
	default:
		err = types.ErrActionNotSupport

	}
	if err != nil {
		elog.Error("rgbx CheckTx", "txHash", txHash, "actionName", tx.ActionName(),
			"err", err, "action", string(types.MustPBToJSON(action)))
	}
	return err
}

func (r *rgbx) checkMint(txHash string, mint *rtypes.MintAsset) error {

	if len(mint.GetSymbol()) < 1 || len(mint.GetSymbol()) > rtypes.MaxAssetSymbolLength {
		elog.Error("checkMint", "txHash", txHash,
			"symbol", mint.Symbol, "symbolLen", len(mint.GetSymbol()))
		return ErrInvalidSymbolLength
	}

	// A6：symbol 进入白名单字符集校验（formatSymbol 的 ToUpper 只在 ASCII 字母/数字/下划线上单射），
	// 否则 "xſ" 这类输入会与 "xs" 归一化为同一个 asset key，可抢注/别名化已有 symbol。
	if !isValidSymbolCharset(mint.GetSymbol()) {
		elog.Error("checkMint invalid symbol charset", "txHash", txHash, "symbol", mint.Symbol)
		return ErrInvalidAssetSymbol
	}

	if isCrossChainSymbol(mint.GetSymbol()) {
		return ErrInvalidAssetSymbol
	}

	ty := rtypes.AssetType(mint.GetType())
	if mint.GetTotalAmount() <= 0 || mint.GetTotalAmount() > rtypes.MaxAssetAmount ||
		(ty == rtypes.Collectible && mint.GetTotalAmount() != 1) {
		elog.Error("checkMint", "txHash", txHash, "symbol", mint.Symbol,
			"amount", mint.GetTotalAmount(), "type", ty.String())
		return ErrInvalidAssetAmount
	}
	if ty != rtypes.Collectible && mint.GetPrecision() > rtypes.MaxPrecision {
		elog.Error("checkMint", "txHash", txHash, "symbol", mint.Symbol,
			"precision", mint.GetPrecision(), "maxPrecision", rtypes.MaxPrecision)
		return ErrInvalidAssetPrecision
	}

	if len(mint.GetMetaHash()) > rtypes.MetaHashLen {
		elog.Error("checkMint", "txHash", txHash, "symbol", mint.Symbol,
			"metaHashLen", len(mint.GetMetaHash()))
		return ErrInvalidMetaHashLength
	}

	_, err := r.GetStateDB().Get(formatAssetKey(mint.GetSymbol()))
	if !errors.Is(err, types.ErrNotFound) {
		elog.Error("checkMint duplicate asset", "txHash", txHash, "symbol", mint.Symbol)
		return ErrDuplicateAssetSymbol
	}

	if mint.GetGenesisOut().GetHash() == "" || mint.GetGenesisOut().GetPkScript() == nil {
		elog.Error("checkMint invalid genesis out", "txHash", txHash, "symbol", mint.Symbol)
		return ErrNilGenesisOut
	}

	return nil
}

func (r *rgbx) checkTransfer(tx *types.Transaction, txHash string, transfer *rtypes.TransferAsset) error {

	if transfer.GetAmount() <= 0 {
		elog.Error("checkTransfer amount", "txHash", txHash, "symbol", transfer.GetSymbol(), "amount", transfer.GetAmount())
		return ErrInvalidAssetAmount
	}
	fromAddr := tx.From()
	if isCrossChainSymbol(transfer.GetSymbol()) {
		if address.CheckAddress(transfer.GetTo(), -1) != nil ||
			(transfer.GetChangeAddr() != "" && address.CheckAddress(transfer.GetChangeAddr(), -1) != nil) {
			elog.Error("checkTransfer cross chain address", "txHash", txHash, "symbol", transfer.GetSymbol(),
				"from", fromAddr, "to", transfer.GetTo(), "changeAddr", transfer.GetChangeAddr())
			return types.ErrInvalidAddress
		}
		return r.checkCrossChainTransfer(txHash, fromAddr, transfer)
	}
	fromUtxo := transfer.GetFromUtxo()
	if fromUtxo != "" {
		if !rtypes.IsUtxoAddress(fromUtxo) || len(transfer.GetFromUtxoPkScript()) == 0 {
			elog.Error("checkTransfer invalid fromUtxo", "txHash", txHash, "symbol", transfer.GetSymbol(), "fromUtxo", fromUtxo)
			return ErrInvalidFromUtxo
		}
		fromAddr = fromUtxo
	}
	if address.CheckAddress(transfer.GetTo(), -1) != nil ||
		(transfer.GetChangeAddr() != "" && address.CheckAddress(transfer.GetChangeAddr(), -1) != nil) {
		elog.Error("checkTransfer address", "txHash", txHash, "symbol", transfer.GetSymbol(),
			"from", fromAddr, "to", transfer.GetTo(), "changeAddr", transfer.GetChangeAddr())
		return types.ErrInvalidAddress
	}

	asset := &rtypes.RgbxAsset{}
	err := readDB(r.GetStateDB(), formatAssetKey(transfer.GetSymbol()), asset)
	if err != nil {
		elog.Error("checkTransfer get asset", "txHash", txHash, "symbol", transfer.GetSymbol(),
			"err", err)
		return ErrAssetNotExist
	}

	assetTy := rtypes.AssetType(asset.GetType())
	if assetTy == rtypes.Normal {
		accDb, err := r.newAccount(transfer.GetSymbol())
		if err != nil {
			elog.Error("checkTransfer newAccount", "txHash", txHash, "symbol", transfer.GetSymbol(), "err", err)
			return ErrNewAccountDB
		}
		balance := accDb.LoadAccount(fromAddr).GetBalance()
		if balance < transfer.GetAmount() {
			elog.Error("checkTransfer insufficient balance", "txHash", txHash, "from", fromAddr,
				"symbol", transfer.GetSymbol(), "need", transfer.GetAmount(), "balance", balance)
			return types.ErrInsufficientBalance
		}
	} else if fromAddr != asset.Owner {
		elog.Error("checkTransfer invalid owner", "txHash", txHash, "symbol", transfer.GetSymbol(),
			"from", fromAddr, "assetOwner", asset.Owner)
		return ErrInvalidAssetSender
	}
	return nil
}

func (r *rgbx) checkCrossChainTransfer(txHash, fromAddr string, transfer *rtypes.TransferAsset) error {

	accDB, err := r.newAccount(transfer.GetSymbol())
	if err != nil {
		elog.Error("checkCrossChainTransfer newCrossChainAccount", "txHash", txHash, "symbol", transfer.GetSymbol(), "err", err)
		return ErrNewAccountDB
	}
	if accDB.LoadAccount(fromAddr).GetBalance() < transfer.GetAmount() {
		elog.Error("checkCrossChainTransfer insufficient balance", "txHash", txHash, "from", fromAddr,
			"symbol", transfer.GetSymbol(), "need", transfer.GetAmount())
		return types.ErrInsufficientBalance
	}
	return nil
}

func (r *rgbx) checkCommitDKG(txHash, fromAddr string, commitDKG *rtypes.CommitDKG) error {

	symbol := commitDKG.GetAssetSymbol()
	// A6：同 checkMint —— CrossChainInfo 以 formatSymbol(symbol) 为 key，别名化 symbol 会写到
	// 另一个资产的 key 上（例如占用/抢先注册 RGB20_USDT 的 CrossChainInfo，进而影响充值验签）。
	if !isValidSymbolCharset(symbol) {
		elog.Error("checkCommitDKG invalid symbol charset", "txHash", txHash, "symbol", symbol)
		return ErrInvalidAssetSymbol
	}
	// 资产类别与精度在建记录时就要落定，且两者必须配套（见 checkCrossChainAssetMeta）：
	// 类别决定该符号之后所有充值/提现走哪条门禁分支，精度是前端/CLI 换算金额的唯一依据。
	kind := rtypes.CrossChainAssetKind(commitDKG.GetAssetKind())
	if !kind.Valid() {
		elog.Error("checkCommitDKG invalid asset kind", "txHash", txHash, "symbol", symbol,
			"assetKind", commitDKG.GetAssetKind())
		return ErrInvalidAssetKind
	}
	if err := checkCommitDKGPrecision(kind, commitDKG.GetPrecision()); err != nil {
		elog.Error("checkCommitDKG invalid precision", "txHash", txHash, "symbol", symbol,
			"assetKind", kind.String(), "precision", commitDKG.GetPrecision(), "err", err)
		return err
	}
	if err := r.validateDkgKeyMaterial(txHash, symbol, commitDKG.GetDkgAddress(), commitDKG.GetPkScript(), commitDKG.GetPubkey(), true); err != nil {
		return err
	}
	guardianAddrs, err := r.getGuardianNodeAddress(rgbxCfg.GuardianParachainTitle)
	if err != nil {
		elog.Error("checkCommitDKG getGuardianNodeAddress", "txHash", txHash, "symbol", symbol, "err", err)
		return ErrGetGuardianNodeAddress
	}
	if !rtypes.IsGuardianAddress(guardianAddrs, fromAddr) {
		elog.Error("checkCommitDKG invalid committer", "txHash", txHash, "symbol", symbol, "fromAddr", fromAddr)
		return ErrInvalidGuardianCommitter
	}
	_, err = r.GetStateDB().Get(formatCrossChainInfoKey(symbol))
	if err == nil {
		elog.Error("checkCommitDKG duplicate cross chain info", "txHash", txHash, "symbol", symbol)
		return ErrDuplicateDKGCommit
	}
	anchorGen, aerr := r.commitDKGAnchor(symbol, commitDKG)
	if aerr != nil {
		elog.Error("checkCommitDKG anchor validation failed", "txHash", txHash,
			"symbol", symbol, "dkgAddr", commitDKG.GetDkgAddress(), "err", aerr)
		return aerr
	}
	if err = r.checkDkgCommitMatchesExisting(symbol, commitDKG, anchorGen); err != nil {
		return err
	}
	return nil
}

// validateDkgKeyMaterial validates the DKG commitment fields shared by CommitDKG and
// thresholdRotationApply: the tssAddress must decode to pkScript and the compressed group
// pubkey must hash160 to pkScript[2:] (same semantics as the original DKG commitment check).
//
// The BTC network name is derived deterministically from the address HRP. First-pin paths
// (CommitDKG) may run before the name is pinned in state and require the derived name to
// match state once pinned; pinned-only paths (rotation) fail closed when state has no pin.
func (r *rgbx) validateDkgKeyMaterial(txHash, symbol, dkgAddress string, pkScript, pubkey []byte, allowFirstPin bool) error {
	derivedNet, err := btcNetNameForAddress(dkgAddress)
	if err != nil {
		elog.Error("validateDkgKeyMaterial unknown btc network", "txHash", txHash,
			"symbol", symbol, "dkgAddress", dkgAddress, "err", err)
		return ErrInvalidDkgAddress
	}
	pinned, ok, perr := readPinnedBtcNetName(r.GetStateDB())
	if perr != nil {
		elog.Error("validateDkgKeyMaterial read pinned net name", "txHash", txHash, "err", perr)
		return perr
	}
	if ok && pinned != derivedNet {
		elog.Error("validateDkgKeyMaterial network mismatch", "txHash", txHash,
			"symbol", symbol, "dkgAddress", dkgAddress,
			"derivedNet", derivedNet, "pinnedNet", pinned)
		return ErrBtcNetNameMismatch
	}
	if !ok && !allowFirstPin {
		elog.Error("validateDkgKeyMaterial btc network not pinned", "txHash", txHash,
			"symbol", symbol, "dkgAddress", dkgAddress)
		return ErrBtcNetNameNotPinned
	}
	decoded, err := decodeBtcAddressScriptForNet(dkgAddress, derivedNet)
	if err != nil || !bytes.Equal(decoded, pkScript) {
		elog.Error("validateDkgKeyMaterial decode btc address script", "txHash", txHash,
			"symbol", symbol, "dkgAddress", dkgAddress,
			"pkScript", hex.EncodeToString(pkScript), "expectPkScript", hex.EncodeToString(decoded), "err", err)
		return ErrInvalidDkgAddress
	}
	// All symbols (including BTC/XBTC) must submit the TSS group pubkey and prove
	// hash160(pubkey) == pkScript[2:]; only the 33-byte compressed form is accepted.
	pub, err := rtypes.ParseDepositTssPubKey(pubkey)
	if err != nil {
		elog.Error("validateDkgKeyMaterial parse tss pubkey", "txHash", txHash, "symbol", symbol,
			"pubkeyLen", len(pubkey), "err", err)
		return ErrInvalidDkgAddress
	}
	pubHash := btcutil.Hash160(pub)
	if len(decoded) != 22 || decoded[0] != txscript.OP_0 || decoded[1] != 0x14 ||
		!bytes.Equal(pubHash, decoded[2:]) {
		elog.Error("validateDkgKeyMaterial pubkey mismatch", "txHash", txHash, "symbol", symbol,
			"pubHash", hex.EncodeToString(pubHash), "pkScript", hex.EncodeToString(decoded))
		return ErrInvalidDkgAddress
	}
	return nil
}

// checkDkgCommitMatchesExisting rejects a CommitDKG whose (pubkey, pkScript, assetKind,
// precision) differs from the first guardian's snapshotted commit for this (symbol, dkgAddress),
// or whose snapshotted anchor generation no longer matches the current BTC anchor.
func (r *rgbx) checkDkgCommitMatchesExisting(symbol string, commitDKG *rtypes.CommitDKG,
	anchorGen uint64) error {
	rec := &dkgConfirmations{}
	err := readDkgConfirmations(r.GetStateDB(), formatDkgConfirmationsKey(symbol, commitDKG.GetDkgAddress()), rec)
	if errors.Is(err, types.ErrNotFound) {
		return nil
	}
	if err != nil {
		return ErrGetDkgConfirmations
	}
	if rec.Generation != anchorGen {
		elog.Error("checkCommitDKG anchor generation changed", "symbol", symbol,
			"dkgAddr", commitDKG.GetDkgAddress(), "snapGeneration", rec.Generation,
			"anchorGeneration", anchorGen)
		return ErrDkgGenerationMismatch
	}
	if !dkgCommitMatchesSnapshot(rec, commitDKG) {
		elog.Error("checkCommitDKG snapshot mismatch", "symbol", symbol,
			"dkgAddr", commitDKG.GetDkgAddress(), "snapAssetKind", rec.AssetKind,
			"snapPrecision", rec.Precision, "commitAssetKind", commitDKG.GetAssetKind(),
			"commitPrecision", commitDKG.GetPrecision())
		return ErrDkgCommitMismatch
	}
	return nil
}

func dkgCommitMatchesSnapshot(rec *dkgConfirmations, commitDKG *rtypes.CommitDKG) bool {
	return rec != nil &&
		bytes.Equal(rec.Pubkey, commitDKG.GetPubkey()) &&
		bytes.Equal(rec.PkScript, commitDKG.GetPkScript()) &&
		rec.AssetKind == commitDKG.GetAssetKind() &&
		rec.Precision == commitDKG.GetPrecision()
}

// checkCommitDKGPrecision 校验 CommitDKG 里声明的精度与该资产类别是否配套。
//
// 两个类别对精度的可取值完全不同，理由都是"当时并不知道别的值"：
//   - BTC 类：恒为 BTCChainPrecision（8）。它是 BTC 最小单位的协议定义，不依赖任何外部读数，
//     所以不允许提交者填别的值（否则前端按错的口径换算，静默差 10^n 倍）。
//   - RGB20 类：**只能是 PrecisionUnknown**。真实精度只能来自合约，而合约在 DKG 提交时往往
//     还没发行 / 还没被侧车采纳（"连侧车"与"等 DKG"是启动路径上两条独立的 goroutine），
//     所以不允许在这里猜；真实值由桥核对出合约精度后经 crossChainAssetMeta 一次性回填
//     （见 checkCrossChainMeta）。
func checkCommitDKGPrecision(kind rtypes.CrossChainAssetKind, precision uint32) error {
	switch kind {
	case rtypes.CrossChainAssetBtc:
		if precision != rtypes.BTCChainPrecision {
			return ErrInvalidAssetPrecision
		}
	case rtypes.CrossChainAssetRgb20:
		if precision != rtypes.PrecisionUnknown {
			return ErrInvalidAssetPrecision
		}
	default:
		return ErrInvalidAssetKind
	}
	return nil
}

// checkCrossChainMeta 跨链资产精度回填（crossChainAssetMeta）的链上校验。
//
// 为什么需要这条动作、而不是靠二次 CommitDKG 补写：CommitDKG 的语义是"每个 symbol 只提交一次"
// （组公钥不可替换，重复提交一律 ErrDuplicateDKGCommit），精度又不可能随首次提交带来（见
// checkCommitDKGPrecision）。回填是**一次性**的：只在记录还是 PrecisionUnknown 时接受，
// 或者幂等地重复提交同一个值；已经回填过别的值一律拒绝（后写覆盖前写会让"链上精度"失去意义）。
//
// 提交者受与 CommitDKG 相同的 guardian 白名单约束：精度在链上无法自证（没有预言机、也不该有），
// 只能由受信集合提交 —— 否则任何人都能把某个资产的精度改成别的值，让前端/CLI 静默算错金额。
func (r *rgbx) checkCrossChainMeta(txHash, fromAddr string, meta *rtypes.CrossChainAssetMeta) error {
	symbol := meta.GetAssetSymbol()
	if !isValidSymbolCharset(symbol) {
		elog.Error("checkCrossChainMeta invalid symbol charset", "txHash", txHash, "symbol", symbol)
		return ErrInvalidAssetSymbol
	}
	precision := meta.GetPrecision()
	if !rtypes.IsKnownPrecision(precision) || precision > rtypes.MaxPrecision {
		elog.Error("checkCrossChainMeta invalid precision", "txHash", txHash, "symbol", symbol,
			"precision", precision, "maxPrecision", rtypes.MaxPrecision)
		return ErrInvalidAssetPrecision
	}
	guardianAddrs, err := r.getGuardianNodeAddress(rgbxCfg.GuardianParachainTitle)
	if err != nil {
		elog.Error("checkCrossChainMeta getGuardianNodeAddress", "txHash", txHash, "symbol", symbol, "err", err)
		return ErrGetGuardianNodeAddress
	}
	if !rtypes.IsGuardianAddress(guardianAddrs, fromAddr) {
		elog.Error("checkCrossChainMeta invalid committer", "txHash", txHash, "symbol", symbol, "fromAddr", fromAddr)
		return ErrInvalidGuardianCommitter
	}
	info, err := r.getCrossChainInfo(symbol)
	if err != nil {
		elog.Error("checkCrossChainMeta getCrossChainInfo", "txHash", txHash, "symbol", symbol, "err", err)
		return ErrGetCrossChainInfo
	}
	// 只有 RGB20 类的精度需要回填（BTC 类建记录时就是链上常量），类别对不上说明这条记录的
	// 类别登记与提交者理解不一致，拒绝而不是照写。
	if !rtypes.IsRgb20CrossChainAsset(info) {
		elog.Error("checkCrossChainMeta asset is not an rgb20 asset", "txHash", txHash, "symbol", symbol,
			"assetKind", info.GetAssetKind())
		return ErrInvalidAssetKind
	}
	switch {
	case info.GetPrecision() == rtypes.PrecisionUnknown:
		// 首次回填。
	case info.GetPrecision() == precision:
		// 幂等重发（多个 guardian 各自核对后都会提交一次）。
	default:
		elog.Error("checkCrossChainMeta precision already backfilled with another value", "txHash", txHash,
			"symbol", symbol, "onChainPrecision", info.GetPrecision(), "submittedPrecision", precision)
		return ErrCrossChainPrecisionAlreadySet
	}
	// RGB 资产身份（contractId / schemaId / seal 版本）与精度走同一套一次性语义：
	// 未设置可写、相同可幂等重发、已设置成别的值一律拒绝。
	if _, _, _, err = mergeCrossChainMetaIdentity(info, meta); err != nil {
		elog.Error("checkCrossChainMeta rgb asset identity", "txHash", txHash, "symbol", symbol,
			"err", err, "onChainContractIdLen", len(info.GetContractId()),
			"onChainSchemaIdLen", len(info.GetSchemaId()),
			"onChainSealVersion", info.GetRgbSealScriptVersion(),
			"submittedContractIdLen", len(meta.GetContractId()),
			"submittedSchemaIdLen", len(meta.GetSchemaId()),
			"submittedSealVersion", meta.GetRgbSealScriptVersion())
		return err
	}
	return nil
}

func (r *rgbx) checkWithdraw(fromAddr, txHash string, withdraw *rtypes.WithdrawAsset) error {

	// Governance-approved bridge config comes first: pause and limits are cheaper than the
	// asset/account checks and must reject regardless of how the rest of the payload looks.
	if err := r.checkWithdrawBridgeConfig(withdraw); err != nil {
		elog.Error("checkWithdraw bridge config", "txHash", txHash,
			"symbol", withdraw.GetAssetSymbol(), "err", err)
		return err
	}

	// 两套拼写（BTC / XBTC）必须先归一到登记记录里的原始符号：账户、台账与限额键都只认
	// 这一个拼写，否则交替提交两种拼写会把同一资产拆成两套计数、绕过限额。
	canonical, err := r.canonicalCrossChainSymbol(withdraw.GetAssetSymbol())
	if err != nil {
		elog.Error("checkWithdraw canonical symbol", "txHash", txHash, "symbol", withdraw.GetAssetSymbol(), "err", err)
		return err
	}
	symbol := ensureCrossChainSymbol(canonical)

	// 走哪条分支看**链上登记的资产类别**（不再看 symbol 字面量）：类别未知 / 记录缺失都
	// fail-closed（早拒比事后卡住好，而且拿错类别会把 RGB20 提现按 BTC 地址解码处理）。
	info, err := r.getCrossChainInfo(canonical)
	if err != nil {
		elog.Error("checkWithdraw getCrossChainInfo", "txHash", txHash, "symbol", canonical, "err", err)
		return ErrGetCrossChainInfo
	}

	// RGB20 分支：destinationAddr 是用户 RGB 钱包 invoice（非 BTC 地址），跳过地址解码；
	// 金额/费率规则与 Exec_Withdraw 共用 checkWithdrawFeeRules。
	if rtypes.IsRgb20CrossChainAsset(info) {
		if err := r.checkWithdrawFeeRules(txHash, canonical, info, withdraw); err != nil {
			return err
		}
		if withdraw.GetDestinationAddr() == "" {
			elog.Error("checkWithdraw rgb20 empty invoice", "txHash", txHash)
			return ErrInvalidWithdrawDestination
		}
		accDB, err := r.newAccount(symbol)
		if err != nil {
			elog.Error("checkWithdraw rgb20 newAccount", "txHash", txHash, "symbol", withdraw.GetAssetSymbol(), "err", err)
			return err
		}
		balance := accDB.LoadAccount(fromAddr).GetBalance()
		if balance < withdraw.GetAmount() {
			elog.Error("checkWithdraw rgb20 insufficient balance", "txHash", txHash, "from", fromAddr,
				"symbol", symbol, "need", withdraw.GetAmount(), "balance", balance)
			return types.ErrInsufficientBalance
		}
		return nil
	}

	if err := r.checkWithdrawFeeRules(txHash, canonical, info, withdraw); err != nil {
		return err
	}
	if err := r.checkWithdrawDestinationNotOwnDeposit(txHash, fromAddr, canonical, withdraw); err != nil {
		elog.Error("checkWithdraw own deposit script check", "txHash", txHash, "symbol", symbol,
			"address", withdraw.GetDestinationAddr(), "err", err)
		return err
	}
	accDB, err := r.newAccount(symbol)
	if err != nil {
		elog.Error("checkWithdraw newAccount", "txHash", txHash, "symbol", withdraw.GetAssetSymbol(), "err", err)
		return err
	}
	balance := accDB.LoadAccount(fromAddr).GetBalance()
	if balance < withdraw.GetAmount() {
		elog.Error("checkWithdraw insufficient balance", "txHash", txHash, "from", fromAddr,
			"symbol", symbol, "need", withdraw.GetAmount(), "balance", balance)
		return types.ErrInsufficientBalance
	}
	return nil
}

// checkWithdrawDestinationNotOwnDeposit rejects a BTC-class withdrawal whose destination is
// the sender's own deposit script (E15-a). Every recorded generation is checked, including
// pending and retired ones: a pending generation's address can be derived before activation,
// and accepting it as a withdrawal target would let the attacker register that address after
// activation and claim the same BTC payment back into the bridge. The key material is read
// from the raw CrossChainInfo (fail-closed: missing / invalid pubkey rejects the withdrawal).
//
// Shared by CheckTx (checkWithdraw) and Exec_Withdraw so a block producer cannot bypass the
// mempool gate.
func (r *rgbx) checkWithdrawDestinationNotOwnDeposit(txHash, fromAddr, canonical string, withdraw *rtypes.WithdrawAsset) error {
	destScript, err := r.decodeBtcAddressScript(withdraw.GetDestinationAddr())
	if err != nil {
		elog.Error("checkWithdraw invalid btc destination", "txHash", txHash,
			"address", withdraw.GetDestinationAddr(), "err", err)
		return ErrInvalidWithdrawDestination
	}
	isOwnDeposit, err := r.isOwnDepositScriptForAnyGeneration(canonical, fromAddr, destScript)
	if err != nil {
		elog.Error("isOwnDepositScriptForAnyGeneration", "txHash", txHash, "symbol", canonical, "err", err)
		return err
	}
	if isOwnDeposit {
		elog.Error("checkWithdraw destination is own deposit script", "txHash", txHash,
			"fromAddr", fromAddr, "symbol", canonical, "address", withdraw.GetDestinationAddr(),
			"destScript", hex.EncodeToString(destScript))
		return ErrWithdrawToDepositScript
	}
	return nil
}

// checkWithdrawFeeRules enforces the withdrawal amount floor and fee/rate rules against the
// asset's registered kind and the effective governance config at the current height. It is
// shared by CheckTx (checkWithdraw) and Exec_Withdraw so both reject the same withdrawals:
//   - RGB20: amount >= minRgb20WithdrawAmount, feeRate == 0, and amount > fixed fee when set;
//   - BTC: amount >= minBtcWithdrawAmount and 1 <= feeRate <= withdrawFeeRateCap.
func (r *rgbx) checkWithdrawFeeRules(txHash, canonical string, info *rtypes.CrossChainInfo,
	withdraw *rtypes.WithdrawAsset) error {
	if rtypes.IsRgb20CrossChainAsset(info) {
		if withdraw.GetAmount() < minRgb20WithdrawAmount {
			elog.Error("checkWithdraw rgb20 amount", "txHash", txHash, "amount", withdraw.GetAmount())
			return ErrInvalidWithdrawAmount
		}
		// 费率由桥决定（estimatesmartfee 估算后夹到治理上限），链上不接受用户自带费率：
		// 这个字段在 RGB20 提现里不参与任何判定，写一个非零值只会留下一个看似有效的记录。
		if withdraw.GetFeeRate() != 0 {
			elog.Error("checkWithdraw rgb20 feeRate must be zero", "txHash", txHash,
				"feeRate", withdraw.GetFeeRate())
			return ErrRgb20WithdrawFeeRateNotAllowed
		}
		cfg, err := r.effectiveBridgeConfig(canonical)
		if err != nil {
			elog.Error("checkWithdraw bridge config", "txHash", txHash, "symbol", canonical, "err", err)
			return err
		}
		if fee := effectiveRgb20WithdrawFee(cfg, canonical); fee > 0 && withdraw.GetAmount() <= fee {
			elog.Error("checkWithdraw rgb20 amount must exceed fee", "txHash", txHash,
				"amount", withdraw.GetAmount(), "fee", fee)
			return ErrInvalidWithdrawAmount
		}
		return nil
	}
	if withdraw.GetAmount() < minBtcWithdrawAmount {
		elog.Error("checkWithdraw amount", "txHash", txHash, "amount", withdraw.GetAmount())
		return ErrInvalidWithdrawAmount
	}
	feeCap, err := r.withdrawFeeRateCap(canonical)
	if err != nil {
		elog.Error("checkWithdraw fee cap load", "txHash", txHash, "symbol", canonical, "err", err)
		return err
	}
	if withdraw.GetFeeRate() < 1 || withdraw.GetFeeRate() > feeCap {
		elog.Error("checkWithdraw feeRate", "txHash", txHash, "feeRate", withdraw.GetFeeRate(),
			"cap", feeCap)
		return ErrInvalidWithdrawFeeRate
	}
	return nil
}

// checkDepositDuplicate 充值防双铸检查（E1 修复 B）。
// 旧口径（TxData 原始字节哈希）可被"同一笔交易的另一份编码"绕过：追加尾部字节后 key 变化、
// 重复检查不触发，而 merkle/金额/OP_RETURN 校验沿用同一份解析结果 → 同一笔真实充值可重复铸币。
// 故唯一标识改用交易的规范化身份：先对 TxData 做严格解析（尾部多余字节直接拒绝），
// 再以解析后交易的 (btc txid, depositAddress, amount) 查重。txid 对同一笔交易恒定、不随 TxData
// 的编码变化，因此"同一笔真实充值的另一份编码"必然命中同一 key；带上收款地址使同一笔
// 交易付给多个用户时各人能独立认领；带上认领金额使同一交易付给同一用户两代充值脚本时
// 两笔充值各有自己的键。
func (r *rgbx) checkDepositDuplicate(txHash string, deposit *rtypes.DepositAsset) error {
	txID, err := parseBtcTxIDStrict(txHash, deposit.GetTxProof().GetTxData())
	if err != nil {
		return err
	}
	if _, err = r.GetStateDB().Get(formatDepositUsedTxIDKey(txID, deposit.GetDepositAddress(), deposit.GetAmount())); !errors.Is(err, types.ErrNotFound) {
		elog.Error("checkDeposit duplicate proof", "txHash", txHash, "symbol", deposit.GetAssetSymbol(),
			"proofID", "btc-txid", "btcTxID", hex.EncodeToString(txID),
			"depositAddr", deposit.GetDepositAddress(), "err", err)
		return ErrDuplicateDepositProof
	}
	return nil
}

// resolveRegisteredDepositGenerations enforces the on-chain BTC deposit-address registration
// gate (A4): a BTC-class (P2WSH) deposit may only be claimed for an address that was registered
// via RegisterDepositScript, and the stored item must still match the (depositAddress, BTC
// tssPub) derivation of its own generation. RGB20 deposits are bound by their signed deposit
// request, thresholdSig and sealScript instead and do not go through this gate.
//
// Why this is consensus-level: without it, an attacker can use a second address's BTC deposit
// script as a withdrawal destination (the bridge ignores outputs to unregistered scripts) and
// then claim a deposit with the same BTC payment, draining the main pool in a loop.
//
// It validates the user's on-chain deposit registrations
// (head + archived per-generation records) against the BTC generations they claim to belong
// to. It returns every generation whose registration still matches its own derivation; the
// payment transaction then selects which of them the deposit actually paid to.
func (r *rgbx) resolveRegisteredDepositGenerations(txHash string, deposit *rtypes.DepositAsset) ([]*rtypes.CrossChainGeneration, error) {
	addr := deposit.GetDepositAddress()
	head := &rtypes.DepositScriptItem{}
	err := readDB(r.GetStateDB(), formatDepositScriptKey(addr), head)
	if err != nil {
		if errors.Is(err, types.ErrNotFound) {
			elog.Error("resolveRegisteredDepositGenerations not registered", "txHash", txHash,
				"depositAddr", addr)
			return nil, ErrDepositScriptNotRegistered
		}
		elog.Error("resolveRegisteredDepositGenerations read registration", "txHash", txHash,
			"depositAddr", addr, "err", err)
		return nil, err
	}
	raw, err := r.readCrossChainInfoRaw(rtypes.BTCSymbol)
	if err != nil {
		elog.Error("resolveRegisteredDepositGenerations get btc crossChainInfo", "txHash", txHash, "err", err)
		return nil, ErrGetCrossChainInfo
	}
	candidates := []*rtypes.DepositScriptItem{head}
	for _, gen := range allCrossChainGenerations(raw) {
		if gen.GetGeneration() == head.GetGeneration() {
			continue
		}
		item := &rtypes.DepositScriptItem{}
		if perr := readDB(r.GetStateDB(), formatDepositScriptGenerationKey(gen.GetGeneration(), addr), item); perr == nil {
			candidates = append(candidates, item)
		} else if !errors.Is(perr, types.ErrNotFound) {
			return nil, perr
		}
	}
	var matched []*rtypes.CrossChainGeneration
	for _, item := range candidates {
		if item.GetUserID() != addr || item.GetSpec() != rtypes.P2WSHDepositSpecV1 {
			elog.Error("resolveRegisteredDepositGenerations item mismatch", "txHash", txHash,
				"depositAddr", addr, "registeredUserID", item.GetUserID(),
				"spec", item.GetSpec(), "generation", item.GetGeneration())
			return nil, ErrDepositScriptMismatch
		}
		gen, ok := generationByNumber(raw, item.GetGeneration())
		if !ok {
			elog.Error("resolveRegisteredDepositGenerations unknown generation", "txHash", txHash,
				"depositAddr", addr, "generation", item.GetGeneration())
			continue
		}
		if err = checkBtcDepositScriptVersionValue(txHash, rtypes.BTCSymbol, gen.GetBtcDepositScriptVersion()); err != nil {
			return nil, err
		}
		tssPub, perr := rtypes.ParseDepositTssPubKey(gen.GetPubkey())
		if perr != nil {
			elog.Error("resolveRegisteredDepositGenerations invalid btc tss pubkey", "txHash", txHash,
				"generation", gen.GetGeneration(), "pubkeyLen", len(gen.GetPubkey()), "err", perr)
			return nil, ErrInvalidCrossChainInfo
		}
		expectPkScript, derr := rtypes.DeriveDepositPkScript(addr, tssPub)
		if derr != nil {
			elog.Error("resolveRegisteredDepositGenerations derive pkScript", "txHash", txHash,
				"depositAddr", addr, "err", derr)
			return nil, ErrInvalidDepositScript
		}
		expectRgbPkScript, derr := rtypes.DeriveRgbSealPkScript(addr, tssPub)
		if derr != nil {
			elog.Error("resolveRegisteredDepositGenerations derive rgb seal", "txHash", txHash,
				"depositAddr", addr, "err", derr)
			return nil, ErrInvalidDepositScript
		}
		if item.GetPkScript() != hex.EncodeToString(expectPkScript) ||
			item.GetRgbPkScript() != hex.EncodeToString(expectRgbPkScript) {
			continue
		}
		matched = append(matched, gen)
	}
	if len(matched) == 0 {
		elog.Error("resolveRegisteredDepositGenerations derivation mismatch", "txHash", txHash,
			"depositAddr", addr, "registeredPkScript", head.GetPkScript(),
			"registeredGeneration", head.GetGeneration())
		return nil, ErrDepositScriptMismatch
	}
	return matched, nil
}

// selectDepositGenerationForPayment picks the registered generation whose P2WSH script and
// output amount exactly match this claim, then applies activation / retirement fail-closed
// rules. Every recorded generation of the address is considered (a single BTC transaction may
// pay both the old and the new generation's script); only a unique (script, amount) match is
// accepted, and retired generations are never selectable.
func (r *rgbx) selectDepositGenerationForPayment(txHash string, deposit *rtypes.DepositAsset, gens []*rtypes.CrossChainGeneration, btcTx *wire.MsgTx) (*rtypes.CrossChainGeneration, error) {
	height := r.GetHeight()
	raw, err := r.readCrossChainInfoRaw(rtypes.BTCSymbol)
	if err != nil {
		return nil, ErrGetCrossChainInfo
	}
	addr := deposit.GetDepositAddress()
	var exact, retiredExact, pendingExact, paidWrongAmount []*rtypes.CrossChainGeneration
	for _, gen := range gens {
		expectPkScript, derr := rtypes.DeriveDepositPkScript(addr, gen.GetPubkey())
		if derr != nil {
			return nil, ErrInvalidDepositScript
		}
		var amount int64
		matched := 0
		for _, out := range btcTx.TxOut {
			if bytes.Equal(out.PkScript, expectPkScript) {
				amount += out.Value
				matched++
			}
		}
		if matched == 0 {
			continue
		}
		if amount != deposit.GetAmount() {
			paidWrongAmount = append(paidWrongAmount, gen)
			continue
		}
		switch {
		case gen.GetActivationHeight() > height:
			pendingExact = append(pendingExact, gen)
		case isGenerationRetired(raw, gen.GetGeneration(), height):
			retiredExact = append(retiredExact, gen)
		default:
			exact = append(exact, gen)
		}
	}
	switch {
	case len(exact) > 1 || len(exact)+len(retiredExact)+len(pendingExact) > 1:
		elog.Error("selectDepositGenerationForPayment ambiguous generation match", "txHash", txHash,
			"depositAddr", addr, "amount", deposit.GetAmount(),
			"activeMatches", len(exact), "retiredMatches", len(retiredExact),
			"pendingMatches", len(pendingExact))
		return nil, ErrDepositGenerationAmbiguous
	case len(exact) == 1:
		return exact[0], nil
	case len(retiredExact) > 0:
		gen := retiredExact[0]
		elog.Error("selectDepositGenerationForPayment generation retired", "txHash", txHash,
			"depositAddr", addr, "generation", gen.GetGeneration(),
			"retireHeight", retireHeight(raw, gen.GetGeneration()), "height", height)
		return nil, ErrDepositGenerationRetired
	case len(pendingExact) > 0:
		gen := pendingExact[0]
		elog.Error("selectDepositGenerationForPayment generation not active", "txHash", txHash,
			"depositAddr", addr, "generation", gen.GetGeneration(),
			"activationHeight", gen.GetActivationHeight(), "height", height)
		return nil, ErrDepositGenerationNotActive
	case len(paidWrongAmount) > 0:
		elog.Error("selectDepositGenerationForPayment amount mismatch", "txHash", txHash,
			"depositAddr", addr, "expectedAmount", deposit.GetAmount(),
			"candidateGenerations", len(paidWrongAmount))
		return nil, ErrInvalidDepositAmount
	}
	elog.Error("selectDepositGenerationForPayment no registered generation paid", "txHash", txHash,
		"symbol", deposit.GetAssetSymbol(), "depositAddr", addr,
		"candidateGenerations", len(gens))
	return nil, ErrInvalidDepositScript
}

func (r *rgbx) checkDeposit(txHash string, deposit *rtypes.DepositAsset) error {
	if err := r.checkDepositPaused(deposit); err != nil {
		elog.Error("checkDeposit bridge config", "txHash", txHash,
			"symbol", deposit.GetAssetSymbol(), "err", err)
		return err
	}
	if deposit.GetAmount() <= 0 {
		elog.Error("checkDeposit amount", "txHash", txHash, "amount", deposit.GetAmount())
		return ErrInvalidDepositAmount
	}
	// The mint window is checked before the expensive proof validation: the limit depends
	// only on the amount and the asset symbol, and a paused/over-limit deposit must not pay
	// for proof verification.
	if err := r.checkDepositMintLimit(deposit); err != nil {
		elog.Error("checkDeposit bridge mint limit", "txHash", txHash,
			"symbol", deposit.GetAssetSymbol(), "amount", deposit.GetAmount(), "err", err)
		return err
	}
	// 充值地址必须是 chain33 地址串：它同时是 P2WSH 派生里的 userID（原样字节，见
	// types/p2wsh_deposit.go）。UTXO 形态（<btc txid>:<idx>，旧 fromUtxo 承诺路径的遗留）
	// 不再是合法充值地址 —— 硬切后没有 OP_RETURN / 首输入承诺可依赖，拒绝而非兼容。
	// IsUtxoAddress 必须显式排除：address.CheckAddress(addr, -1) 对 "<64hex>:<idx>" 这样的串
	// 也会返回 nil（任一 driver 通过即算合法），只靠它挡不住 UTXO 形态。
	addr := deposit.GetDepositAddress()
	if addr == "" || rtypes.IsUtxoAddress(addr) || address.CheckAddress(addr, -1) != nil {
		elog.Error("checkDeposit address invalid", "txHash", txHash, "address", addr,
			"utxoForm", rtypes.IsUtxoAddress(addr))
		return ErrInvalidDepositAddress
	}
	if err := r.checkDepositDuplicate(txHash, deposit); err != nil {
		return err
	}
	btcTx, err := r.validateBtcTxProof(txHash, deposit.GetTxProof())
	if err != nil {
		elog.Error("checkDeposit validate btc tx proof", "txHash", txHash, "btcProof", btcProof2String(deposit.GetTxProof()), "err", err)
		return err
	}
	// 走哪条分支看**链上登记的资产类别**（见 types.CrossChainAssetKind），不再看 symbol 字面量：
	// 类别未知 / 记录缺失都 fail-closed。先把两套拼写归一到登记符号，后续 Exec 才用同一个
	// 拼写派生台账/限额键。
	canonical, err := r.canonicalCrossChainSymbol(deposit.GetAssetSymbol())
	if err != nil {
		elog.Error("checkDeposit canonical symbol", "txHash", txHash, "symbol", deposit.GetAssetSymbol(), "err", err)
		return err
	}
	info, err := r.getCrossChainInfo(canonical)
	if err != nil {
		elog.Error("checkDeposit getCrossChainInfo", "txHash", txHash, "symbol", canonical, "err", err)
		return ErrGetCrossChainInfo
	}
	// RGB20 分支：跳过链上 OP_RETURN 承诺与链上金额校验（RGB 金额在 consignment 内，由侧车验证），
	// 改验 TSS 阈值签名 thresholdSig（btcec 直验 C=sha256("rgbx/deposit/v1"||0x00||Encode(DepositAsset{thresholdSig:nil}))）。
	if rtypes.IsRgb20CrossChainAsset(info) {
		// F3：与 BTC 分支同一判据 —— 带 `rgbx:withdraw:` 承诺的 BTC 交易是提现放款，绝不能
		// 反过来当充值证明（否则放款交易可被重放成 RGB20 充值）。
		if hasWithdrawCommitmentMarker(btcTx) {
			elog.Error("checkDeposit rgb20 btc tx is a withdrawal payout", "txHash", txHash,
				"symbol", canonical, "depositAddr", deposit.GetDepositAddress())
			return ErrDepositTxIsWithdrawPayout
		}
		// Fail closed until the asset identity (contract / schema / seal-script version) has been
		// recorded, and require the beneficiary seal to be this user's dedicated RGB seal script.
		if err := checkRgbAssetIdentity(txHash, info); err != nil {
			elog.Error("checkDeposit rgb asset identity", "txHash", txHash,
				"symbol", deposit.GetAssetSymbol(), "err", err)
			return err
		}
		if err := r.checkRgbDepositSeal(txHash, deposit); err != nil {
			elog.Error("checkDeposit rgb deposit seal", "txHash", txHash,
				"symbol", deposit.GetAssetSymbol(), "err", err)
			return err
		}
		if err := r.verifyThresholdSigForAsset(canonical, deposit); err != nil {
			elog.Error("checkDeposit rgb20 verifyThresholdSig", "txHash", txHash, "symbol", deposit.GetAssetSymbol(), "err", err)
			return err
		}
		// The mint must carry the user's signed request: it is what binds the recipient and
		// amount to the user (the invoice was issued off chain).
		if err := r.checkDepositRequest(deposit); err != nil {
			elog.Error("checkDeposit rgb20 deposit request", "txHash", txHash,
				"symbol", deposit.GetAssetSymbol(), "err", err)
			return err
		}
	} else {
		// F1：桥的提现放款交易带 `rgbx:withdraw:` 承诺，绝不能反过来当充值证明认领 —— 收款方
		// 在拿款之前或之后登记该派生充值脚本都能认领同一笔 BTC 交易，造成重复铸造。判据只看
		// 交易本身（与登记先后无关），且只作用于 BTC 类充值；RGB20 充值由其自己的绑定路径判定。
		if hasWithdrawCommitmentMarker(btcTx) {
			elog.Error("checkDeposit btc tx is a withdrawal payout", "txHash", txHash,
				"symbol", canonical, "depositAddr", deposit.GetDepositAddress())
			return ErrDepositTxIsWithdrawPayout
		}
		// A4：BTC 充值地址必须先经链上 RegisterDepositScript 登记，且登记项与当前派生一致。
		// 否则攻击者可把提现目标填成自己另一个未登记 BTC 充值地址（不在桥 watch 集 → 绕开
		// E15-a 的 watched 输出检查），再用同一笔 BTC 付款认领充值，循环抽取主池流动性。
		// RGB20 分支不走这里：其归属由 signed request + thresholdSig + sealScript 绑定。
		gens, err := r.resolveRegisteredDepositGenerations(txHash, deposit)
		if err != nil {
			return err
		}
		gen, err := r.selectDepositGenerationForPayment(txHash, deposit, gens, btcTx)
		if err != nil {
			return err
		}
		// 硬切：充值只认 P2WSH 派生脚本（金额 + 归属一次判定），不再有 OP_RETURN 承诺。
		// 金额校验必须按登记地址所属代的公钥重建，不能用当前生效代（旧代过渡窗口内认领）。
		if err = r.validateDepositTxContentWithGeneration(txHash, deposit, btcTx, gen); err != nil {
			return err
		}
	}
	// B8：链上最小确认数（放最后，理由见 checkBtcConfirmations 的注释）。
	// 大额充值按治理配置要求更深的确认数（链上可执行；提现侧没有对应项）。
	extra, err := r.depositExtraConfirmations(deposit)
	if err != nil {
		return err
	}
	return r.checkBtcConfirmations("deposit", txHash, deposit.GetTxProof(), extra)
}

// isValidConfirmActionType returns true only for the action types that create a pending tx
// Confirm can settle: mint, BTC-utxo transfer, and withdrawal.
func isValidConfirmActionType(actionType int32) bool {
	switch actionType {
	case rtypes.TyMintAction, rtypes.TyTransferAction, rtypes.TyWithdrawAsset:
		return true
	default:
		return false
	}
}

func (r *rgbx) checkConfirm(fromAddr, txHash string, confirm *rtypes.ConfirmTx) error {

	confirmTxHash := hex.EncodeToString(confirm.TxHash)
	action := rtypes.GetActionName(confirm.GetActionType())

	// A2: Confirm.ActionType is attacker-supplied and must be one of the action types this
	// executor defines before any dispatch happens.
	if !isValidConfirmActionType(confirm.GetActionType()) {
		elog.Error("checkConfirm invalid action type", "action", action,
			"txHash", txHash, "confirmTxHash", confirmTxHash,
			"actionType", confirm.GetActionType())
		return ErrInvalidConfirmActionType
	}
	// A3: only a current guardian node (paracross dynamic membership table) may submit
	// confirms; a missing/empty guardian set or a non-member fails closed.
	guardianAddrs, err := r.getGuardianNodeAddress(rgbxCfg.GuardianParachainTitle)
	if err != nil {
		elog.Error("checkConfirm getGuardianNodeAddress", "action", action,
			"txHash", txHash, "confirmTxHash", confirmTxHash, "err", err)
		return ErrGetGuardianNodeAddress
	}
	if !rtypes.IsGuardianAddress(guardianAddrs, fromAddr) {
		elog.Error("checkConfirm invalid committer", "action", action,
			"txHash", txHash, "confirmTxHash", confirmTxHash,
			"fromAddr", fromAddr, "guardians", guardianAddrs)
		return ErrInvalidGuardianCommitter
	}

	// Settlement dedup/terminal guard comes before the pending-record lookup: settlement is
	// recorded by the consensus-state used/final key, and a duplicate confirm/replay must be
	// recognized by that key instead of being misreported as a generic pending error.
	// It applies to every Confirm including Timeout=true: a timeout confirm on an already
	// settled tx must still be rejected (withdraw timeout remains rejected later as well).
	if confirm.GetActionType() == rtypes.TyWithdrawAsset {
		if _, err := r.GetStateDB().Get(formatWithdrawFinalKey(confirm.GetTxHash())); !errors.Is(err, types.ErrNotFound) {
			elog.Error("checkConfirm withdrawal already final", "action", action,
				"txHash", txHash, "confirmTxHash", confirmTxHash,
				"burnTxHash", hex.EncodeToString(confirm.GetTxHash()), "err", err)
			return ErrWithdrawAlreadyConfirmed
		}
	} else if err := r.checkConfirmNotUsed(confirm, txHash, confirmTxHash); err != nil {
		return err
	}

	// The tx state record lives in consensus state (written by Exec_Mint / Exec_Transfer /
	// Exec_Withdraw), indexed by the confirmed transaction hash, holding both the pending
	// binding fields and the action payload. Reading it from stateDB — never from the
	// node-local LocalDB — keeps block validity identical on every node even when LocalDB is
	// missing, stale or disabled. Settlement dedup is checked against the consensus-state keys
	// (formatConfirmUsedKey / formatWithdrawFinalKey) in checkConfirmNotUsed and
	// checkWithdrawConfirm.
	txState := &rtypes.RgbxTxState{}
	err = readTxState(r.GetStateDB(), confirm.GetTxHash(), txState)
	if err != nil || txState.GetPending() == nil {
		elog.Error("checkConfirm read pending tx", "action", action,
			"txHash", txHash, "confirmTxHash", confirmTxHash,
			"height", confirm.TxBlockHeight, "index", confirm.TxIndex, "err", err)
		return ErrPendingTxNotExist
	}
	pendingTx := txState.GetPending()

	// A2: bind Confirm.ActionType to the action that actually created the pending tx. The same
	// payload bytes can decode as both MintAsset and TransferAsset (proto keeps mismatched
	// wire-type fields as unknown), so dispatching on Confirm.ActionType alone would let a
	// confirm settle a pending mint as a transfer (or vice versa).
	if confirm.GetActionType() != pendingTx.GetActionType() {
		elog.Error("checkConfirm action type mismatch", "action", action,
			"txHash", txHash, "confirmTxHash", confirmTxHash,
			"pendingActionType", pendingTx.GetActionType(),
			"pendingAction", rtypes.GetActionName(pendingTx.GetActionType()))
		return ErrConfirmActionTypeMismatch
	}

	if len(txState.GetPayload()) == 0 {
		elog.Error("checkConfirm empty payload", "action", action,
			"txHash", txHash, "confirmTxHash", confirmTxHash)
		return ErrConfirmPayloadNotExist
	}
	if !bytes.Equal(confirm.GetTxHash(), pendingTx.GetTxHash()) {
		elog.Error("checkConfirm tx hash not equal", "action", action,
			"txHash", txHash, "confirmTxHash", confirmTxHash,
			"expectConfirmHash", hex.EncodeToString(pendingTx.GetTxHash()))
		return ErrConfirmedHashNotEqual
	}
	// Pin the confirm to the block position recorded when the pending tx was executed. Without
	// this check the same pending tx could be replayed with a different (height, index) pair.
	if confirm.GetTxBlockHeight() != pendingTx.GetTxBlockHeight() ||
		confirm.GetTxIndex() != pendingTx.GetTxIndex() {
		elog.Error("checkConfirm pending position mismatch", "action", action,
			"txHash", txHash, "confirmTxHash", confirmTxHash,
			"confirmHeight", confirm.GetTxBlockHeight(), "confirmIndex", confirm.GetTxIndex(),
			"pendingHeight", pendingTx.GetTxBlockHeight(), "pendingIndex", pendingTx.GetTxIndex())
		return ErrConfirmPendingPositionMismatch
	}

	if confirm.GetActionType() == rtypes.TyWithdrawAsset {
		if confirm.Timeout {
			elog.Error("checkConfirm timeout not supported for withdraw", "action", action,
				"txHash", txHash, "confirmTxHash", confirmTxHash)
			return ErrWithdrawConfirmTimeoutNotAllowed
		}
		return r.checkWithdrawConfirm(txHash, confirmTxHash, confirm, pendingTx)
	}

	if confirm.Timeout {
		elog.Debug("checkConfirm timeout", "action", action,
			"txHash", txHash, "confirmTxHash", confirmTxHash)
		return nil
	}

	// A collectible transfer must still be sourced from the current on-chain owner. Two pending
	// transfers from the same utxo can both be created while the owner matches; once the first
	// one settles the owner changes and the second must be rejected here (and again at Exec)
	// instead of overwriting the buyer.
	if confirm.GetActionType() == rtypes.TyTransferAction {
		transferPayload := &rtypes.TransferAsset{}
		if terr := readTxPayload(r.GetStateDB(), confirm.GetTxHash(), transferPayload); terr != nil {
			elog.Error("checkConfirm read transfer payload", "action", action,
				"txHash", txHash, "confirmTxHash", confirmTxHash, "err", terr)
			return ErrConfirmPayloadNotExist
		}
		asset := &rtypes.RgbxAsset{}
		aerr := readDB(r.GetStateDB(), formatAssetKey(transferPayload.GetSymbol()), asset)
		if aerr != nil {
			elog.Error("checkConfirm read transfer asset", "action", action,
				"txHash", txHash, "confirmTxHash", confirmTxHash,
				"symbol", transferPayload.GetSymbol(), "err", aerr)
			if errors.Is(aerr, types.ErrNotFound) {
				return ErrAssetNotExist
			}
			return aerr
		}
		if oerr := checkCollectibleTransferOwner(asset, transferPayload, pendingTx, txHash, confirmTxHash); oerr != nil {
			return oerr
		}
	}

	// E14：mint / transfer 的确认去重已在上方（pending 记录读取之前）检查。

	// 内容判据一律以 **merkle 认证过的** BtcTxProof.TxData 为准，不看 UtxoProof.SpendingTx
	// 这份调用方自带的字节：后者与 merkle 证明之间没有绑定关系，改了它照样能过证明。
	// 这同时覆盖了本分支早前用 parseSpendingTxStrict 防的尾随字节可塑性问题
	// （见 validateBtcTxProof 的尾随字节校验）；对 mint/transfer 确认而言，
	// 认证过的交易优先，SpendingTx 在这条路径上不再参与判定。
	btcTx, err := r.validateBtcTxProof(txHash, confirm.GetBtcTxProof())
	if err != nil {
		elog.Error("checkConfirm validate btc tx proof", "action", action,
			"txHash", txHash, "confirmTxHash", confirmTxHash,
			"btcProof", btcProof2String(confirm.GetBtcTxProof()), "err", err)
		return err
	}

	spendingInputIdx := int(confirm.GetUtxoProof().GetSpendingInputIdx())
	if spendingInputIdx >= len(btcTx.TxIn) {
		elog.Error("checkConfirm spending tx input", "action", action,
			"txHash", txHash, "confirmTxHash", confirmTxHash,
			"inputIdx", spendingInputIdx, "txInLen", len(btcTx.TxIn))
		return ErrInvalidSpendingTxIn
	}

	// check input
	expectInput := pendingTx.Utxo.ToString()
	actualInput := btcTx.TxIn[spendingInputIdx].PreviousOutPoint.String()
	if expectInput != actualInput {
		elog.Error("checkConfirm input utxo not equal", "action", action,
			"txHash", txHash, "confirmTxHash", confirmTxHash,
			"expectInput", expectInput, "actualInput", actualInput)
		return ErrSpendingInputNotEqual
	}

	// B8：mint / transfer 确认与充值、提现确认一样，要求证明所在 BTC 区块达到链上最小确认数。
	// 临时性的深度判定同样放在永久性判定之后（见 checkBtcConfirmations 的注释）。
	checkConfirmations := func() error {
		return r.checkBtcConfirmations(action+"Confirm", txHash, confirm.GetBtcTxProof(), 0)
	}

	opRetOutIdx := int(confirm.GetUtxoProof().GetOpRetOutputIdx())
	// 表示op_return输出不存在，即utxo已经在btc链花费, 但没有构建rgbx所约束的op_return输出
	if opRetOutIdx < 0 || opRetOutIdx >= len(btcTx.TxOut) {
		elog.Debug("checkConfirm opReturn output not exist",
			"action", action, "txHash", txHash,
			"confirmTxHash", confirmTxHash)
		return checkConfirmations()
	}

	// 验证指定输出是否为OP_RETURN，如果不是则说明该utxo已花费但无有效承诺（资产冻结）
	if len(btcTx.TxOut[opRetOutIdx].PkScript) == 0 || btcTx.TxOut[opRetOutIdx].PkScript[0] != txscript.OP_RETURN {
		elog.Debug("checkConfirm opReturn output not OP_RETURN",
			"action", action, "txHash", txHash,
			"confirmTxHash", confirmTxHash)
		return checkConfirmations()
	}

	// Mirror Exec_Confirm's deterministic owner/change output check: a mint (or a transfer
	// without an explicit ChangeAddr that owes positive change) needs an output at opRetIdx+1,
	// so reject it at mempool admission with the same error instead of letting a block fail at
	// execution time.
	nextOutIdx := opRetOutIdx + 1
	if nextOutIdx >= len(btcTx.TxOut) {
		needsOwnerOutput := confirm.GetActionType() == rtypes.TyMintAction
		if confirm.GetActionType() == rtypes.TyTransferAction {
			transferPayload := &rtypes.TransferAsset{}
			if terr := readTxPayload(r.GetStateDB(), confirm.GetTxHash(), transferPayload); terr == nil {
				needsOwnerOutput = r.transferConfirmNeedsChangeOutput(transferPayload)
			}
		}
		if needsOwnerOutput {
			elog.Error("checkConfirm owner/change output missing", "action", action,
				"txHash", txHash, "confirmTxHash", confirmTxHash,
				"opRetOutIdx", opRetOutIdx, "txOutLen", len(btcTx.TxOut))
			return ErrConfirmOutputIndexOutOfRange
		}
	}

	return checkConfirmations()
}

// checkConfirmNotUsed E14：mint / transfer 的确认去重守卫（共识判据）。
// 与提现侧 S3（checkWithdrawConfirm 里的 formatWithdrawFinalKey）完全对称：
// 键写在合约级 statedb 上，由 Exec_Confirm 在**结算成功**时随回执 KV 写入，
// 因此随 stateDB 一起回滚（重组重放不会误伤），且全网各节点读到的结论一致。
//
// 读的失败语义与 S3 一致（fail-closed）：ErrNotFound ⇒ 未结算过、放行；
// 其余任何错误（含键存在）⇒ 一律拒绝 —— 不把"读不到"当成"没结算过"。
func (r *rgbx) checkConfirmNotUsed(confirm *rtypes.ConfirmTx, txHash, confirmTxHash string) error {

	_, err := r.GetStateDB().Get(formatConfirmUsedKey(confirm.GetTxHash()))
	if errors.Is(err, types.ErrNotFound) {
		return nil
	}
	alreadyConfirmed := ErrTransferAlreadyConfirmed
	if confirm.GetActionType() == rtypes.TyMintAction {
		alreadyConfirmed = ErrMintAlreadyConfirmed
	}
	elog.Error("checkConfirm confirm already used", "action", rtypes.GetActionName(confirm.GetActionType()),
		"txHash", txHash, "confirmTxHash", confirmTxHash,
		"confirmHash", hex.EncodeToString(confirm.GetTxHash()), "err", err)
	return alreadyConfirmed
}

// checkUnlock validates an Unlock action, which refunds the amount still locked for an
// unsettled withdrawal burn back to that withdrawal's original owner.
//
// Authorization comes solely from the TSS group signature (unlockSig). tx.From() is
// deliberately NOT checked: the submitter is irrelevant, the group signature decides.
//
// The refund amount and recipient are taken from the ledger record written when the
// withdrawal was locked (Exec_Withdraw), not from the payload. The payload copies must
// match the ledger exactly, and they are also covered by the signature digest, so one
// signature cannot be replayed for another burn, amount, or owner.
func (r *rgbx) checkUnlock(txHash string, unlock *rtypes.UnlockAsset) error {
	burnTxHash := unlock.GetBurnTxHash()
	if len(burnTxHash) == 0 {
		elog.Error("checkUnlock empty burn tx hash", "txHash", txHash)
		return ErrInvalidUnlockRequest
	}
	withdraw := &rtypes.WithdrawAsset{}
	if err := readTxPayload(r.GetStateDB(), burnTxHash, withdraw); err != nil {
		elog.Error("checkUnlock read withdraw payload", "txHash", txHash,
			"burnTxHash", hex.EncodeToString(burnTxHash), "err", err)
		return ErrWithdrawNotExist
	}
	// Compare the two accepted spellings in canonical form: the withdrawal payload may be
	// stored with either, and both resolve to the same registered asset. The signature still
	// binds the raw payload (verifyUnlockSig below), so this only decides "same asset".
	withdrawSymbol, err := r.canonicalCrossChainSymbol(withdraw.GetAssetSymbol())
	if err != nil {
		elog.Error("checkUnlock canonical withdraw symbol", "txHash", txHash,
			"symbol", withdraw.GetAssetSymbol(), "err", err)
		return ErrGetCrossChainInfo
	}
	unlockSymbol, err := r.canonicalCrossChainSymbol(unlock.GetAssetSymbol())
	if err != nil {
		elog.Error("checkUnlock canonical unlock symbol", "txHash", txHash,
			"symbol", unlock.GetAssetSymbol(), "err", err)
		return ErrGetCrossChainInfo
	}
	if unlockSymbol != withdrawSymbol {
		elog.Error("checkUnlock symbol mismatch", "txHash", txHash,
			"burnTxHash", hex.EncodeToString(burnTxHash),
			"unlockSymbol", unlock.GetAssetSymbol(), "withdrawSymbol", withdraw.GetAssetSymbol())
		return ErrOperationMismatch
	}
	symbol := ensureCrossChainSymbol(withdrawSymbol)
	opID, err := rtypes.BurnOperationID(symbol, burnTxHash)
	if err != nil {
		elog.Error("checkUnlock derive burn operation id", "txHash", txHash,
			"symbol", symbol, "burnTxHash", hex.EncodeToString(burnTxHash), "err", err)
		return ErrInvalidOperationID
	}
	rec := &rtypes.OperationRecord{}
	if err = readDB(r.GetStateDB(), formatOperationRecordKey(opID), rec); err != nil {
		elog.Error("checkUnlock read operation record", "txHash", txHash, "symbol", symbol,
			"burnTxHash", hex.EncodeToString(burnTxHash), "opID", hex.EncodeToString(opID), "err", err)
		return ErrOperationNotExist
	}
	if rec.GetKind() != rtypes.OperationKindBurn || rec.GetSymbol() != formatSymbol(symbol) {
		elog.Error("checkUnlock operation kind mismatch", "txHash", txHash, "symbol", symbol,
			"burnTxHash", hex.EncodeToString(burnTxHash), "opID", hex.EncodeToString(opID),
			"kind", rec.GetKind(), "recSymbol", rec.GetSymbol())
		return ErrOperationMismatch
	}
	// The refund goes to the ledger's owner and for the ledger's amount: both must be covered
	// exactly by the signed payload.
	if rec.GetOwner() != unlock.GetOwner() {
		elog.Error("checkUnlock owner mismatch", "txHash", txHash, "symbol", symbol,
			"burnTxHash", hex.EncodeToString(burnTxHash), "opID", hex.EncodeToString(opID),
			"recordOwner", rec.GetOwner(), "payloadOwner", unlock.GetOwner())
		return ErrOperationOwnerMismatch
	}
	if rec.GetAmount() != unlock.GetAmount() {
		elog.Error("checkUnlock amount mismatch", "txHash", txHash, "symbol", symbol,
			"burnTxHash", hex.EncodeToString(burnTxHash), "opID", hex.EncodeToString(opID),
			"recordedAmount", rec.GetAmount(), "payloadAmount", unlock.GetAmount())
		return ErrOperationAmountMismatch
	}
	// Terminal state guard: either settled or released blocks the refund. A read failure other
	// than ErrNotFound is fail-closed (do not treat "cannot read" as "not final").
	_, err = r.GetStateDB().Get(formatWithdrawFinalKey(burnTxHash))
	if err == nil {
		elog.Error("checkUnlock withdraw already final", "txHash", txHash, "symbol", symbol,
			"burnTxHash", hex.EncodeToString(burnTxHash))
		return ErrWithdrawAlreadyFinal
	}
	if !errors.Is(err, types.ErrNotFound) {
		elog.Error("checkUnlock read final key", "txHash", txHash, "symbol", symbol,
			"burnTxHash", hex.EncodeToString(burnTxHash), "err", err)
		return err
	}
	accDB, err := r.newAccount(symbol)
	if err != nil {
		elog.Error("checkUnlock newAccount", "txHash", txHash, "symbol", symbol, "err", err)
		return err
	}
	lockAddr := r.crossChainLockAddress(accDB)
	balance := accDB.LoadAccount(lockAddr).GetBalance()
	if balance < rec.GetAmount() {
		elog.Error("checkUnlock insufficient locked balance", "txHash", txHash, "symbol", symbol,
			"burnTxHash", hex.EncodeToString(burnTxHash), "lockAddr", lockAddr,
			"need", rec.GetAmount(), "balance", balance)
		return types.ErrInsufficientBalance
	}
	// Signature verification last, matching checkDeposit: all cheap/permanent checks come first.
	// Verify with the group key of the generation that locked this withdrawal.
	pubkey, err := r.unlockPubkeyForWithdraw(withdraw)
	if err != nil {
		elog.Error("checkUnlock generation pubkey", "txHash", txHash, "symbol", withdrawSymbol,
			"generation", withdraw.GetGeneration(), "err", err)
		return err
	}
	return verifyUnlockSig(pubkey, unlock)
}
