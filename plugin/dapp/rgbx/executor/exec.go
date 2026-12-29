package executor

import (
	"bytes"
	"encoding/hex"
	"errors"

	log "github.com/33cn/chain33/common/log/log15"
	"github.com/33cn/chain33/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

/*
 * 实现交易的链上执行接口
 * 关键数据上链（statedb）并生成交易回执（log）
 */

func (r *rgbx) Exec_Mint(mint *rtypes.MintAsset, tx *types.Transaction, index int) (*types.Receipt, error) {
	receipt := &types.Receipt{Ty: types.ExecOk}

	txHash := hex.EncodeToString(tx.Hash())
	elog.Debug("Exec_Mint", "txHash", txHash, "symbol", mint.Symbol,
		"amount", mint.TotalAmount, "genesisOut", mint.GetGenesisOut().ToString())
	pendingTx := &rtypes.PendingTx{
		ActionType:    rtypes.TyMintAction,
		Timestamp:     r.GetBlockTime(),
		TxBlockHeight: r.GetHeight(),
		TxIndex:       int64(index),
		TxHash:        tx.Hash(),
		Utxo:          mint.GetGenesisOut(),
	}
	// The pending record is committed with the receipt KV (consensus state), so CheckTx
	// validates Confirm against the same state every node computes for the block. Payload and
	// pending binding fields share one record (StateDB has no delete semantics).
	receipt.KV = append(receipt.KV, makeTxStateKV(tx.Hash(), pendingTx, mint))

	receipt.Logs = append(receipt.Logs, &types.ReceiptLog{
		Ty:  rtypes.TyPendingTxLog,
		Log: types.Encode(pendingTx),
	})

	return receipt, nil
}

func (r *rgbx) Exec_Transfer(transfer *rtypes.TransferAsset, tx *types.Transaction, index int) (*types.Receipt, error) {

	txHash := hex.EncodeToString(tx.Hash())

	fromAddr := tx.From()
	elog.Debug("Exec_Transfer", "txHash", txHash, "symbol", transfer.Symbol, "amount", transfer.Amount,
		"from", fromAddr, "to", transfer.GetTo(),
		"changeAddr", transfer.GetChangeAddr(), "fromUtxo", transfer.GetFromUtxo())

	if isCrossChainSymbol(transfer.GetSymbol()) {
		accDB, err := r.newAccount(transfer.GetSymbol())
		if err != nil {
			elog.Error("Exec_Transfer newCrossChainAccount", "txHash", txHash, "from", tx.From(),
				"to", transfer.To, "symbol", transfer.Symbol, "amount", transfer.Amount, "err", err)
			return nil, err
		}
		receipt, err := accDB.Transfer(fromAddr, transfer.GetTo(), transfer.GetAmount())
		if err != nil {
			elog.Error("Exec_Transfer cross transfer", "txHash", txHash, "from", tx.From(),
				"to", transfer.To, "symbol", transfer.Symbol, "amount", transfer.Amount, "err", err)
			return nil, err
		}
		return receipt, nil
	}

	// from是btc utxo, 记录并等待confirm交易
	if transfer.GetFromUtxo() != "" {
		// check tx 阶段已经校验过地址
		utxo, _ := rtypes.NewOutPointFromString(transfer.GetFromUtxo())
		utxo.PkScript = transfer.GetFromUtxoPkScript()
		pendingTx := &rtypes.PendingTx{
			ActionType:    rtypes.TyTransferAction,
			Timestamp:     r.GetBlockTime(),
			TxBlockHeight: r.GetHeight(),
			TxIndex:       int64(index),
			TxHash:        tx.Hash(),
			Utxo:          utxo,
		}
		receipt := &types.Receipt{
			Ty: types.ExecOk,
			KV: []*types.KeyValue{makeTxStateKV(tx.Hash(), pendingTx, transfer)},
		}
		receipt.Logs = append(receipt.Logs, &types.ReceiptLog{
			Ty:  rtypes.TyPendingTxLog,
			Log: types.Encode(pendingTx),
		})
		return receipt, nil
	}

	asset := &rtypes.RgbxAsset{}
	err := readDB(r.GetStateDB(), formatAssetKey(transfer.GetSymbol()), asset)
	if err != nil {
		elog.Error("Exec_Transfer get asset", "txHash", txHash, "symbol", transfer.GetSymbol(),
			"err", err)
		return nil, ErrAssetNotExist
	}

	if asset.Type == uint32(rtypes.Collectible) {
		return r.assetReceipt(asset, transfer.GetTo()), nil
	}

	accDB, err := r.newAccount(transfer.GetSymbol())
	if err != nil {
		elog.Error("Exec_Transfer newAccount", "txHash", txHash, "from", fromAddr,
			"to", transfer.To, "symbol", transfer.Symbol, "amount", transfer.Amount, "err", err)
		return nil, err
	}
	receipt, err := accDB.Transfer(fromAddr, transfer.GetTo(), transfer.GetAmount())
	if err != nil {
		elog.Error("Exec_Transfer transfer", "txHash", txHash, "from", fromAddr,
			"to", transfer.To, "symbol", transfer.Symbol, "amount", transfer.Amount, "err", err)
		return nil, err
	}
	return receipt, nil
}

func (r *rgbx) assetReceipt(asset *rtypes.RgbxAsset, owner string) *types.Receipt {

	if asset.Type == uint32(rtypes.Collectible) {
		asset.Owner = owner
	}
	assetVal := types.Encode(asset)
	receipt := &types.Receipt{
		Ty:   types.ExecOk,
		KV:   []*types.KeyValue{{Key: formatAssetKey(asset.Symbol), Value: assetVal}},
		Logs: []*types.ReceiptLog{{Ty: rtypes.TyAssetLog, Log: assetVal}},
	}
	return receipt
}

func (r *rgbx) Exec_Confirm(confirm *rtypes.ConfirmTx, tx *types.Transaction, index int) (*types.Receipt, error) {

	txHash := hex.EncodeToString(tx.Hash())
	confirmHash := hex.EncodeToString(confirm.GetTxHash())
	action := rtypes.GetActionName(confirm.GetActionType())
	elog.Debug("Exec_Confirm", "opRetOutIdx", confirm.GetUtxoProof().GetOpRetOutputIdx(),
		"timeout", confirm.GetTimeout(), "txHash", txHash, "confirmHash", confirmHash,
		"action", action)
	if confirm.GetTimeout() {
		return &types.Receipt{Ty: types.ExecOk}, nil
	}
	// Defense in depth: exec may be reached without CheckTx. Reject action types outside the
	// legal set and dispatch explicitly instead of falling through to transferAsset.
	if !isValidConfirmActionType(confirm.GetActionType()) {
		elog.Error("Exec_Confirm invalid action type", "txHash", txHash, "confirmHash", confirmHash,
			"action", action, "actionType", confirm.GetActionType())
		return nil, ErrInvalidConfirmActionType
	}
	if confirm.ActionType == rtypes.TyWithdrawAsset {
		return r.confirmWithdrawSettlement(confirm, txHash, confirmHash)
	}

	// 归属 utxo id（spendHash）取 **merkle 证明所绑定**的那笔 BTC 交易的身份，不看
	// UtxoProof.SpendingTx 这份调用方自带的字节：后者与 merkle 证明之间没有任何绑定关系，
	// 改了它照样能过证明。txid 由解析后的交易重算（TxHash() 内部按 no-witness 重新序列化），
	// 不直接对原始字节取 DoubleHashH —— 尾随字节能改变后者却改变不了交易本身，
	// 会让同一笔花费落到另一个 owner id / 另一个 GenesisBtcTxHash 上。
	//
	// 注：本分支早前用 parseSpendingTxStrict 做同一件事（严格解析 SpendingTx、拒尾随字节）。
	// 合并上游后口径更强（认证过的交易优先），那条路在 mint/transfer 确认上已不再需要；
	// CheckTx 侧同样以 merkle 认证过的交易为准（见 checkConfirm）。
	btcTxData := confirm.GetBtcTxProof().GetTxData()
	// 绑定资产的utxo已经在btc链上花费，但op return不存在或承诺数据不正确，
	// 交易仅做标记并返回，相关资产永久冻结，无法转移
	var btcTx wire.MsgTx
	opRetIdx := confirm.GetUtxoProof().GetOpRetOutputIdx()
	if opRetIdx >= 0 && len(btcTxData) > 0 {
		if err := btcTx.DeserializeNoWitness(bytes.NewReader(btcTxData)); err != nil {
			elog.Error("Exec_Confirm deserialize btc tx", "action", action,
				"txHash", txHash, "confirmHash", confirmHash, "err", err)
			return nil, err
		}
	}
	// spendHash 取 merkle 证明所绑定交易的 txid（解析后重序列化的 no-witness 哈希），
	// 不用原始字节直接哈希——原始字节可拼接尾随字节改变 DoubleHashH 结果，
	// 导致 spendHash 与 merkle 验证过的 txid 不一致，污染 GenesisBtcTxHash 与资产 owner
	spendHash := btcTx.TxHash().String()

	commitment, _ := txscript.NullDataScript(confirm.GetTxHash())
	if opRetIdx < 0 || int(opRetIdx) >= len(btcTx.TxOut) ||
		!bytes.Equal(commitment, btcTx.TxOut[opRetIdx].PkScript) {

		elog.Warn("Exec_Confirm op return commitment", "action", action,
			"txHash", txHash, "confirmHash", confirmHash, "opRetIdx", opRetIdx,
			"spendHash", spendHash, "txOutLen", len(btcTx.TxOut),
			"expectCommit", hex.EncodeToString(commitment))
		return &types.Receipt{Ty: types.ExecOk}, nil
	}

	// The opRetIdx+1 output is the default owner (mint) / change owner (transfer without an
	// explicit ChangeAddr that owes positive change). If the certified BTC tx has no such
	// output, fail with an explicit error instead of silently minting/crediting an unspendable
	// "frozen" utxo.
	nextOutIdx := int(confirm.GetUtxoProof().GetOpRetOutputIdx()) + 1
	if nextOutIdx >= len(btcTx.TxOut) {
		needsOwnerOutput := confirm.ActionType == rtypes.TyMintAction
		if confirm.ActionType == rtypes.TyTransferAction {
			transferPayload := &rtypes.TransferAsset{}
			if terr := readTxPayload(r.GetStateDB(), confirm.GetTxHash(), transferPayload); terr == nil {
				needsOwnerOutput = r.transferConfirmNeedsChangeOutput(transferPayload)
			}
		}
		if needsOwnerOutput {
			elog.Error("Exec_Confirm owner/change output missing", "action", action,
				"txHash", txHash, "confirmHash", confirmHash,
				"opRetOutIdx", opRetIdx, "txOutLen", len(btcTx.TxOut))
			return nil, ErrConfirmOutputIndexOutOfRange
		}
	}

	// mint 与 transfer 都走上面那份 UtxoProof/SpendingTx 证明，结算成功后统一登记"已消费"键。
	var settleReceipt *types.Receipt
	var settleErr error
	switch confirm.ActionType {
	case rtypes.TyMintAction:
		settleReceipt, settleErr = r.mintAsset(confirm, txHash, confirmHash, spendHash)
	case rtypes.TyTransferAction:
		settleReceipt, settleErr = r.transferAsset(confirm, txHash, confirmHash, spendHash)
	default:
		return nil, ErrInvalidConfirmActionType
	}
	return markConfirmUsed(confirm.GetTxHash(), settleReceipt, settleErr)
}

// markConfirmUsed E14：mint / transfer 结算成功时，登记"该确认已在共识状态里消费"
// （键见 formatConfirmUsedKey），作为 checkConfirmNotUsed 的权威判据。
// 与提现侧 S3（confirmWithdrawSettlement 里的 formatWithdrawFinalKey）完全对称。
//
// 四条要点：
//   - **随回执 KV 写入**（而不是局部/直接写库）：回执 KV 由框架随 stateDB 一起提交，
//     重组回滚时一并撤销，所以不会误伤"回滚后重放同一笔确认"。
//   - **只在真正结算成功的回执上写**：Exec_Confirm 里"仅标记/冻结"的两条早退路径
//     （SpendingTx 非规范编码、OP_RETURN 承诺不成立）返回空回执、不改变任何资产归属，
//     也就不能写键 —— 那类确认补一份正确证明后重试是合法的，写键会把合法重试挡掉。
//     将本包装套在 mintAsset / transferAsset 的**返回值**上，冻结路径天然落在包装之外。
//   - 错误 / 空回执一律不写（mintAsset / transferAsset 失败时不产生结算）。
//   - 不删除待确认交易记录：StateDB 没有删除语义（写 nil value 在 kvmvccmavl 下仍会读出旧值），
//     终态完全由本函数写的 used 键表达。
func markConfirmUsed(confirmHash []byte, receipt *types.Receipt, err error) (*types.Receipt, error) {

	if err != nil || receipt == nil {
		return receipt, err
	}
	receipt.KV = append(receipt.KV,
		&types.KeyValue{
			Key:   formatConfirmUsedKey(confirmHash),
			Value: []byte("used"),
		},
	)
	return receipt, nil
}

func (r *rgbx) confirmWithdrawSettlement(confirm *rtypes.ConfirmTx, txHash, confirmHash string) (*types.Receipt, error) {
	withdraw := &rtypes.WithdrawAsset{}
	if err := readTxPayload(r.GetStateDB(), confirm.GetTxHash(), withdraw); err != nil {
		elog.Error("confirmWithdrawSettlement read payload", "txHash", txHash, "confirmHash", confirmHash, "err", err)
		return nil, err
	}
	// The payload may have been written with either accepted spelling (older state, or a
	// withdrawal submitted before Exec normalized it); resolve it to the registered symbol
	// before deriving the burn operation id and account.
	symbol := r.crossChainAccountSymbol(withdraw.GetAssetSymbol())
	// S2：Exec 侧再核一次台账记录（纵深防御）。CheckTx 已在**同一笔交易执行内**先跑过完整判据
	//（checkWithdrawOperationLedger，含供应量闸门），这里只需要挡住"没有登记过就销毁"这一种状态，
	// 保证供应量计数不会漏记一笔 burn —— 记录与资产必须成对出现/成对回滚。
	// 复用同一份派生与记录口径，避免两处判据漂移。
	opID, err := rtypes.BurnOperationID(symbol, confirm.GetTxHash())
	if err != nil {
		elog.Error("confirmWithdrawSettlement derive burn operation id", "txHash", txHash,
			"confirmHash", confirmHash, "symbol", symbol, "err", err)
		return nil, ErrInvalidOperationID
	}
	rec := &rtypes.OperationRecord{}
	if err = readDB(r.GetStateDB(), formatOperationRecordKey(opID), rec); err != nil {
		elog.Error("confirmWithdrawSettlement read operation record", "txHash", txHash, "confirmHash", confirmHash,
			"symbol", symbol, "opID", hex.EncodeToString(opID), "err", err)
		return nil, ErrOperationNotExist
	}
	if rec.GetKind() != rtypes.OperationKindBurn || rec.GetSymbol() != formatSymbol(symbol) ||
		rec.GetAmount() != withdraw.GetAmount() {
		elog.Error("confirmWithdrawSettlement operation record mismatch", "txHash", txHash,
			"confirmHash", confirmHash, "symbol", symbol, "opID", hex.EncodeToString(opID),
			"kind", rec.GetKind(), "recSymbol", rec.GetSymbol(), "recAmount", rec.GetAmount(),
			"payloadAmount", withdraw.GetAmount())
		return nil, ErrOperationAmountMismatch
	}
	// F2 defense in depth: Exec may be reached without CheckTx. For RGB20 withdrawals re-verify
	// the M1 threshold signature (and require a 32-byte consignment hash) before any state is
	// written, matching the Exec_Deposit/Exec_Unlock pattern. BTC-class records have no
	// CrossChainInfo in older fixtures/state; only fail closed when the confirm carries
	// RGB20-only fields but the asset record cannot be read.
	info, infoErr := r.getCrossChainInfo(withdraw.GetAssetSymbol())
	if infoErr == nil && rtypes.IsRgb20CrossChainAsset(info) {
		if err := r.verifyWithdrawConfirmThresholdSigFromProof(confirm, withdraw); err != nil {
			elog.Error("confirmWithdrawSettlement rgb20 threshold sig", "txHash", txHash,
				"confirmHash", confirmHash, "symbol", withdraw.GetAssetSymbol(), "err", err)
			return nil, err
		}
	} else if infoErr != nil && (len(confirm.GetThresholdSig()) > 0 || len(confirm.GetConsignmentHash()) > 0) {
		elog.Error("confirmWithdrawSettlement getCrossChainInfo", "txHash", txHash,
			"confirmHash", confirmHash, "symbol", withdraw.GetAssetSymbol(), "err", infoErr)
		return nil, ErrGetCrossChainInfo
	} else if infoErr == nil && len(confirm.GetThresholdSig()) > 0 {
		elog.Error("confirmWithdrawSettlement threshold sig on non-rgb20 asset", "txHash", txHash,
			"confirmHash", confirmHash, "symbol", withdraw.GetAssetSymbol())
		return nil, ErrThresholdSigNotAllowed
	}
	accDB, err := r.newAccount(symbol)
	if err != nil {
		return nil, err
	}
	lockAddr := r.crossChainLockAddress(accDB)
	receipt, err := accDB.Burn(lockAddr, withdraw.GetAmount())
	if err != nil {
		elog.Error("confirmWithdrawSettlement burn lock", "txHash", txHash, "confirmHash", confirmHash,
			"lockAddr", lockAddr, "symbol", withdraw.GetAssetSymbol(), "amount", withdraw.GetAmount(), "err", err)
		return nil, err
	}
	// S3：登记该笔 burn 的终态为已结算（settled）。与 Exec_Deposit 登记已消费充值的 txid key 对称。
	// 结算成功才写；写入随回执 KV 生效，重组时随 statedb 一起回滚，因此不会误伤重放。
	receipt.KV = append(receipt.KV, &types.KeyValue{
		Key:   formatWithdrawFinalKey(confirm.GetTxHash()),
		Value: withdrawFinalSettled,
	})
	// S2：销毁成功，供应量台账 burned += amount（与充电侧的 minted += amount 对称）。
	// 与上面的已消费键同一位置：结算成功才累加，回滚随 statedb。
	burnedKV, err := r.bumpBurnedOperationSupply(symbol, withdraw.GetAmount())
	if err != nil {
		elog.Error("confirmWithdrawSettlement bump burned supply", "txHash", txHash, "confirmHash", confirmHash,
			"symbol", symbol, "amount", withdraw.GetAmount(), "err", err)
		return nil, err
	}
	receipt.KV = append(receipt.KV, burnedKV)
	// RGB20 提现：把桥交付的 consignment 哈希登记到共识状态，供按提现哈希查询。
	// 空哈希 = 桥本地没有该笔的 consignment（提现照常结算，只是没有可查询的交付凭证）。
	// 非空时再核一次资产类别与长度（纵深防御；CheckTx 已按同一判据拒绝）：哈希只描述
	// RGB20 的 consignment，给 BTC 类提现记账等于凭空造出一份不存在的交付物。
	if consignmentHash := confirm.GetConsignmentHash(); len(consignmentHash) > 0 {
		if len(consignmentHash) != rtypes.ConsignmentHashLen {
			elog.Error("confirmWithdrawSettlement invalid consignment hash length", "txHash", txHash,
				"confirmHash", confirmHash, "consignmentHashLen", len(consignmentHash),
				"expectLen", rtypes.ConsignmentHashLen)
			return nil, ErrInvalidConsignmentHash
		}
		info, err := r.getCrossChainInfo(withdraw.GetAssetSymbol())
		if err != nil {
			elog.Error("confirmWithdrawSettlement getCrossChainInfo", "txHash", txHash,
				"confirmHash", confirmHash, "symbol", withdraw.GetAssetSymbol(), "err", err)
			return nil, ErrGetCrossChainInfo
		}
		if !rtypes.IsRgb20CrossChainAsset(info) {
			elog.Error("confirmWithdrawSettlement consignment hash on non-rgb20 asset", "txHash", txHash,
				"confirmHash", confirmHash, "symbol", withdraw.GetAssetSymbol())
			return nil, ErrConsignmentHashNotAllowed
		}
		receipt.KV = append(receipt.KV, &types.KeyValue{
			Key:   formatWithdrawConsignmentKey(confirm.GetTxHash()),
			Value: consignmentHash,
		})
		receipt.Logs = append(receipt.Logs, &types.ReceiptLog{
			Ty: rtypes.TyWithdrawConsignmentLog,
			Log: types.Encode(&rtypes.WithdrawConsignment{
				BurnTxHash:      confirm.GetTxHash(),
				ConsignmentHash: consignmentHash,
			}),
		})
	}
	// The pending record is kept: StateDB has no delete semantics (writing a nil value does not
	// remove the old value under kvmvccmavl). Terminal dedup relies on formatWithdrawFinalKey.
	return receipt, nil
}

func (r *rgbx) mintAsset(confirm *rtypes.ConfirmTx, txHash, confirmHash, spendHash string) (*types.Receipt, error) {

	mint := &rtypes.MintAsset{}
	err := readTxPayload(r.GetStateDB(), confirm.GetTxHash(), mint)

	if err != nil {
		elog.Error("mintAsset readDB", "txHash", txHash,
			"confirmHash", confirmHash, "err", err)
		return nil, err
	}
	// Reject a second mint settlement for a symbol that already has an asset record. CheckTx's
	// checkMint guards the original mint; this guards the confirm settlement path as well.
	existing := &rtypes.RgbxAsset{}
	if err = readDB(r.GetStateDB(), formatAssetKey(mint.GetSymbol()), existing); err == nil {
		elog.Error("mintAsset duplicate asset", "txHash", txHash, "confirmHash", confirmHash,
			"symbol", mint.Symbol)
		return nil, ErrDuplicateAssetSymbol
	} else if !errors.Is(err, types.ErrNotFound) {
		elog.Error("mintAsset read existing asset", "txHash", txHash, "confirmHash", confirmHash,
			"symbol", mint.Symbol, "err", err)
		return nil, err
	}
	assetTy := rtypes.AssetType(mint.GetType())
	log.Debug("mintAsset", "symbol", mint.Symbol, "amount", mint.TotalAmount,
		"txHash", txHash, "confirmHash", confirmHash, "assetTy", assetTy.String(),
		"spendingTxHash", spendHash, "metaHash", mint.MetaHash)
	asset := &rtypes.RgbxAsset{
		Symbol:           formatSymbol(mint.Symbol),
		Type:             mint.Type,
		TotalAmount:      mint.TotalAmount,
		MetaHash:         mint.MetaHash,
		GenesisBtcTxHash: spendHash,
		Precision:        mint.Precision,
	}
	// 默认opReturn的下一个utxo作为资产所有者， 如果不存在，资产将被永久冻结，无法转移
	owner := rtypes.FormatUtxo(spendHash, uint32(confirm.GetUtxoProof().GetOpRetOutputIdx()+1))
	receipt := r.assetReceipt(asset, owner)
	if assetTy == rtypes.Collectible {
		return receipt, nil
	}

	// Normal asset
	accDB, err := r.newAccount(mint.GetSymbol())
	if err != nil {
		elog.Error("Exec_Transfer newAccount", "txHash", txHash,
			"from", confirmHash, "err", err)
		return nil, err
	}
	mintReceipt, err := accDB.Mint(owner, mint.GetTotalAmount())
	if err != nil {
		elog.Error("mintAsset mint", "txHash", txHash,
			"confirmHash", confirmHash, "symbol", mint.Symbol, "owner", owner,
			"amount", mint.TotalAmount, "err", err)
		return nil, err
	}

	receipt.KV = append(receipt.KV, mintReceipt.KV...)
	receipt.Logs = append(receipt.Logs, mintReceipt.Logs...)
	return receipt, nil

}

// transferConfirmNeedsChangeOutput reports whether a transfer confirmation requires the
// opRetIdx+1 output as its default change-owner utxo. It mirrors transferAsset's change logic:
// an explicit ChangeAddr never needs it, Collectible and cross-chain transfers have no change,
// and a full-balance transfer (balance - amount <= 0) owes no change. Only a positive change
// amount actually transfers to the opRetIdx+1 utxo.
func (r *rgbx) transferConfirmNeedsChangeOutput(transfer *rtypes.TransferAsset) bool {
	if transfer == nil || transfer.GetChangeAddr() != "" {
		return false
	}
	if isCrossChainSymbol(transfer.GetSymbol()) {
		return false
	}
	asset := &rtypes.RgbxAsset{}
	if err := readDB(r.GetStateDB(), formatAssetKey(transfer.GetSymbol()), asset); err != nil {
		// transferAsset rejects the confirm later; keep the historical owner-output requirement.
		return true
	}
	if rtypes.AssetType(asset.GetType()) == rtypes.Collectible {
		return false
	}
	accDB, err := r.newAccount(transfer.GetSymbol())
	if err != nil {
		return true
	}
	return accDB.LoadAccount(transfer.GetFromUtxo()).GetBalance() > transfer.GetAmount()
}

// checkCollectibleTransferOwner re-validates that the current on-chain owner of a collectible
// still matches the pending transfer's source: the BTC utxo when the transfer spent one, or
// the pending record's FromAddress otherwise. It is shared by CheckTx (checkConfirm) and Exec
// (transferAsset) so both reject a stale second pending settlement before any state write.
func checkCollectibleTransferOwner(asset *rtypes.RgbxAsset, transfer *rtypes.TransferAsset,
	pending *rtypes.PendingTx, txHash, confirmHash string) error {
	if rtypes.AssetType(asset.GetType()) != rtypes.Collectible {
		return nil
	}
	source := transfer.GetFromUtxo()
	if source == "" && pending != nil {
		source = pending.GetFromAddress()
	}
	if source != asset.GetOwner() {
		elog.Error("collectible transfer source is not current owner", "txHash", txHash,
			"confirmHash", confirmHash, "symbol", transfer.GetSymbol(),
			"source", source, "owner", asset.GetOwner(), "to", transfer.GetTo())
		return ErrInvalidAssetSender
	}
	return nil
}

func (r *rgbx) transferAsset(confirm *rtypes.ConfirmTx, txHash, confirmHash, spendHash string) (*types.Receipt, error) {

	transfer := &rtypes.TransferAsset{}
	err := readTxPayload(r.GetStateDB(), confirm.GetTxHash(), transfer)
	if err != nil {
		elog.Error("transferAsset readDB", "txHash", txHash,
			"confirmHash", confirmHash, "err", err)
		return nil, err
	}

	if isCrossChainSymbol(transfer.GetSymbol()) {
		return nil, types.ErrNotSupport
	}

	changeAddress := transfer.GetChangeAddr()
	// 未指定找零地址时， 则使用opReturn的下一个utxo， 如果不存在，资产将被永久冻结，无法转移
	if changeAddress == "" {
		changeAddress = rtypes.FormatUtxo(spendHash, uint32(confirm.GetUtxoProof().GetOpRetOutputIdx()+1))
	}

	log.Debug("transferAsset", "symbol", transfer.Symbol, "amount", transfer.Amount,
		"txHash", txHash, "confirmHash", confirmHash, "spendHash", spendHash,
		"from", transfer.FromUtxo, "to", transfer.To, "change", changeAddress)

	asset := &rtypes.RgbxAsset{}
	err = readDB(r.GetStateDB(), formatAssetKey(transfer.GetSymbol()), asset)
	if err != nil {
		elog.Error("transferAsset get asset", "txHash", txHash, "confirmHash", confirmHash,
			"symbol", transfer.GetSymbol(), "err", err)
		return nil, ErrAssetNotExist
	}
	if asset.Type == uint32(rtypes.Collectible) {
		// A collectible has one owner, so a pending transfer can only settle while its source
		// still owns the asset. Without this re-check two pending transfers from the same utxo
		// could both pass CheckTx and whichever settles second would overwrite the first buyer.
		txState := &rtypes.RgbxTxState{}
		if err = readTxState(r.GetStateDB(), confirm.GetTxHash(), txState); err != nil {
			elog.Error("transferAsset read tx state", "txHash", txHash, "confirmHash", confirmHash,
				"symbol", transfer.GetSymbol(), "err", err)
			return nil, err
		}
		if err = checkCollectibleTransferOwner(asset, transfer, txState.GetPending(), txHash, confirmHash); err != nil {
			return nil, err
		}
		return r.assetReceipt(asset, transfer.GetTo()), nil
	}
	accDB, err := r.newAccount(transfer.GetSymbol())
	if err != nil {
		elog.Error("transferAsset newAccount", "txHash", txHash,
			"confirmHash", confirmHash, "from", transfer.FromUtxo, "to", transfer.To,
			"symbol", transfer.Symbol, "amount", transfer.Amount, "err", err)
		return nil, err
	}

	changeAmount := accDB.LoadAccount(transfer.GetFromUtxo()).GetBalance() - transfer.GetAmount()
	receipt, err := accDB.Transfer(transfer.GetFromUtxo(), transfer.GetTo(), transfer.GetAmount())
	if err != nil {
		elog.Error("transferAsset transfer", "txHash", txHash, "confirmHash", confirmHash,
			"from", transfer.FromUtxo, "to", transfer.To,
			"symbol", transfer.Symbol, "amount", transfer.Amount, "err", err)
		return nil, err
	}

	// handle change
	if changeAmount <= 0 {
		elog.Debug("transferAsset transfer zero change", "txHash", txHash, "confirmHash", confirmHash)
		return receipt, nil
	}

	changeReceipt, err := accDB.Transfer(transfer.GetFromUtxo(), changeAddress, changeAmount)
	if err != nil {
		elog.Error("transferAsset change", "txHash", txHash, "confirmHash", confirmHash,
			"from", transfer.FromUtxo, "changeAddr", changeAddress,
			"symbol", transfer.Symbol, "amount", changeAmount, "err", err)
		return nil, err
	}

	receipt.KV = append(receipt.KV, changeReceipt.KV...)
	receipt.Logs = append(receipt.Logs, changeReceipt.Logs...)
	return receipt, nil
}
