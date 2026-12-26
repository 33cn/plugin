package executor

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/33cn/chain33/types"
	paratypes "github.com/33cn/plugin/plugin/dapp/paracross/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/golang/protobuf/proto"
)

const defaultGuardianParachainTitle = "user.p.rgbxguardians."

// guardianAddressCount counts the non-empty guardian node addresses in the comma-separated
// group status list.
func guardianAddressCount(guardianAddrs string) int {
	n := 0
	for _, item := range strings.Split(guardianAddrs, ",") {
		if strings.TrimSpace(item) != "" {
			n++
		}
	}
	return n
}

func (r *rgbx) Exec_CommitDKG(commit *rtypes.CommitDKG, tx *types.Transaction, index int) (*types.Receipt, error) {

	symbol := formatSymbol(commit.GetAssetSymbol())
	receipt := &types.Receipt{Ty: types.ExecOk}
	txHash := hex.EncodeToString(tx.Hash())
	// Pin the BTC network name deterministically from the DKG address HRP. The first CommitDKG
	// fixes it in consensus state; later commits/rotations with a different network fail closed.
	netName, err := btcNetNameForAddress(commit.GetDkgAddress())
	if err != nil {
		elog.Error("Exec_CommitDKG unknown btc network", "txHash", txHash, "symbol", symbol,
			"dkgAddr", commit.DkgAddress, "err", err)
		return nil, ErrInvalidDkgAddress
	}
	netKVs, err := pinBtcNetName(r.GetStateDB(), netName)
	if err != nil {
		elog.Error("Exec_CommitDKG pin btc network", "txHash", txHash, "symbol", symbol,
			"dkgAddr", commit.DkgAddress, "netName", netName, "err", err)
		return nil, err
	}
	receipt.KV = append(receipt.KV, netKVs...)
	commitAddr := tx.From()
	rec := &dkgConfirmations{}
	err = readDkgConfirmations(r.GetStateDB(), formatDkgConfirmationsKey(symbol, commit.DkgAddress), rec)
	if err != nil && !errors.Is(err, types.ErrNotFound) {
		elog.Error("Exec_CommitDKG", "txHash", txHash, "symbol", symbol, "dkgAddr", commit.DkgAddress, "readDB err", err)
		return nil, ErrGetDkgConfirmations
	}
	if errors.Is(err, types.ErrNotFound) {
		// First guardian to confirm: snapshot the fields that decide the asset class.
		rec = &dkgConfirmations{
			Pubkey:    append([]byte(nil), commit.GetPubkey()...),
			PkScript:  append([]byte(nil), commit.GetPkScript()...),
			AssetKind: commit.GetAssetKind(),
			Precision: commit.GetPrecision(),
		}
	} else if !dkgCommitMatchesSnapshot(rec, commit) {
		elog.Error("Exec_CommitDKG snapshot mismatch", "txHash", txHash, "symbol", symbol,
			"dkgAddr", commit.DkgAddress, "snapAssetKind", rec.AssetKind, "snapPrecision", rec.Precision,
			"commitAssetKind", commit.GetAssetKind(), "commitPrecision", commit.GetPrecision())
		return nil, ErrDkgCommitMismatch
	}
	for _, addr := range rec.Addrs {
		if commitAddr == addr {
			return receipt, nil
		}
	}
	rec.Addrs = append(rec.Addrs, commitAddr)
	guardianAddrs, err := r.getGuardianNodeAddress(rgbxCfg.GuardianParachainTitle)
	if err != nil {
		elog.Error("Exec_CommitDKG", "txHash", txHash, "symbol", symbol, "getGuardianNodeAddress err", err)
		return nil, ErrGetGuardianNodeAddress
	}

	encodeRec, err := json.Marshal(rec)
	if err != nil {
		elog.Error("Exec_CommitDKG encode confirmations", "txHash", txHash, "err", err)
		return nil, ErrGetDkgConfirmations
	}
	receipt.KV = append(receipt.KV, &types.KeyValue{
		Key:   formatDkgConfirmationsKey(symbol, commit.GetDkgAddress()),
		Value: encodeRec,
	})

	receipt.Logs = append(receipt.Logs, &types.ReceiptLog{
		Ty:  rtypes.TyCommitDKGLog,
		Log: types.Encode(&types.ReqAddrs{Addrs: rec.Addrs}),
	})

	if guardianAddressCount(guardianAddrs) == len(rec.Addrs) {

		info := &rtypes.CrossChainInfo{
			AssetSymbol:   symbol,
			WrappedSymbol: formatCrossChainSymbol(symbol),
			TssAddress:    commit.DkgAddress,
			PkScript:      rec.PkScript,
			// RGB20 分支（BL-1）：TSS 组公钥，供 checkDeposit/Exec_Deposit 验 thresholdSig。
			// 同一 (symbol,address) 的所有 CommitDKG 必须提交相同 pubkey（快照校验保证）。
			Pubkey: rec.Pubkey,
			// 类别与精度取自第一笔提交的快照，后续不一致的提交在 CheckTx/Exec 均被拒绝。
			AssetKind: rec.AssetKind,
			Precision: rec.Precision,
			// RGB 资产身份（contractId / schemaId / seal 派生版本）是发行期事实：CommitDKG 时
			// 合约可能还没发行，所以这里留零值（0 / empty），由桥核对出合约后经
			// crossChainAssetMeta 一次性回填。回填前 RGB20 充值 fail-closed；BTC 分支不读它们。
			// 初始 DKG 建立第 0 代，自本区块高度起生效；后续换代经治理动作追加。
			Generation:       0,
			ActivationHeight: r.GetHeight(),
		}
		// BTC 充值脚本派生方案在建记录时就已确定（不依赖任何发行后事实），因此随 CommitDKG
		// 一起落链；登记与充值路径据此拒绝本版不认识的方案。RGB20 记录不使用 BTC 脚本，留 0。
		if rtypes.CrossChainAssetKind(rec.AssetKind) == rtypes.CrossChainAssetBtc {
			info.BtcDepositScriptVersion = rtypes.BtcDepositScriptVersionV1
		}
		receipt.KV = append(receipt.KV, &types.KeyValue{
			Key:   formatCrossChainInfoKey(symbol),
			Value: types.Encode(info),
		})
	}

	return receipt, nil

}

// Exec_CrossChainMeta 把已核对过的合约精度回填到链上 CrossChainInfo（发行后回填路径）。
//
// 语义是**一次性**的：只在记录还是 PrecisionUnknown（DKG 提交时未知）时写入，或者幂等地重复
// 提交同一个值；已回填成别的值由 checkCrossChainMeta 拒绝。写入随回执 KV 生效，回滚时随
// statedb 一起回滚（与 CommitDKG 建记录同一机制）。
//
// 为什么精度必须来自载荷（而不是 Exec 里去读桥的侧车/配置）：Exec 会在每个节点上重跑，读本地
// 服务会让"区块是否合法"依赖各节点本地状态（同一区块在不同节点上算出不同结果）。载荷里的值由
// guardian 提交、经 CheckTx 与历史状态校验，节点之间只有共识状态作为判据。
func (r *rgbx) Exec_CrossChainMeta(meta *rtypes.CrossChainAssetMeta, tx *types.Transaction, index int) (*types.Receipt, error) {
	receipt := &types.Receipt{Ty: types.ExecOk}
	txHash := hex.EncodeToString(tx.Hash())
	// 防御性复验（CheckTx 已验，这里防止绕过 CheckTx 直接 Exec）：提交者必须是 guardian。
	guardianAddrs, err := r.getGuardianNodeAddress(rgbxCfg.GuardianParachainTitle)
	if err != nil {
		elog.Error("Exec_CrossChainMeta getGuardianNodeAddress", "txHash", txHash, "err", err)
		return nil, ErrGetGuardianNodeAddress
	}
	if !isGuardianAddress(guardianAddrs, tx.From()) {
		elog.Error("Exec_CrossChainMeta invalid committer", "txHash", txHash, "fromAddr", tx.From())
		return nil, ErrInvalidGuardianCommitter
	}
	info, err := r.readCrossChainInfoRaw(meta.GetAssetSymbol())
	if err != nil {
		elog.Error("Exec_CrossChainMeta getCrossChainInfo", "txHash", txHash,
			"symbol", meta.GetAssetSymbol(), "err", err)
		return nil, ErrGetCrossChainInfo
	}
	if !rtypes.IsRgb20CrossChainAsset(info) {
		elog.Error("Exec_CrossChainMeta asset is not an rgb20 asset", "txHash", txHash,
			"symbol", meta.GetAssetSymbol(), "assetKind", info.GetAssetKind())
		return nil, ErrInvalidAssetKind
	}
	switch {
	case info.GetPrecision() == rtypes.PrecisionUnknown:
	case info.GetPrecision() == meta.GetPrecision():
	default:
		elog.Error("Exec_CrossChainMeta precision already backfilled with another value", "txHash", txHash,
			"symbol", meta.GetAssetSymbol(), "onChainPrecision", info.GetPrecision(),
			"submittedPrecision", meta.GetPrecision())
		return nil, ErrCrossChainPrecisionAlreadySet
	}
	contractID, schemaID, sealVersion, err := mergeCrossChainMetaIdentity(info, meta)
	if err != nil {
		elog.Error("Exec_CrossChainMeta merge rgb asset identity", "txHash", txHash,
			"symbol", meta.GetAssetSymbol(), "err", err)
		return nil, err
	}
	info.Precision = meta.GetPrecision()
	info.ContractId = contractID
	info.SchemaId = schemaID
	info.RgbSealScriptVersion = sealVersion
	receipt.KV = append(receipt.KV, &types.KeyValue{
		Key:   formatCrossChainInfoKey(info.GetAssetSymbol()),
		Value: types.Encode(info),
	})
	// 回执日志：链上"精度是什么时候、被谁写成了什么"，按区块可查（KV 只留最终状态）。
	receipt.Logs = append(receipt.Logs, &types.ReceiptLog{
		Ty:  rtypes.TyCrossChainMetaLog,
		Log: types.Encode(meta),
	})
	elog.Info("Exec_CrossChainMeta precision backfilled", "txHash", txHash,
		"symbol", info.GetAssetSymbol(), "precision", info.GetPrecision())
	return receipt, nil
}

// mergeCrossChainMetaIdentity applies the write-once semantics of the RGB asset identity
// fields carried by crossChainAssetMeta. It is shared by CheckTx and Exec so both enforce the
// same rules, and it never mutates info.
//
// Semantics per field:
//   - the submit does not carry the field (empty / version 0) → keep the on-chain value;
//   - the on-chain value is unset → record the submitted value;
//   - the values are equal → idempotent repeat (several guardians submit the same meta);
//   - they differ → ErrRgbAssetIdentityConflict (identity is immutable once recorded).
//
// An unknown seal version (> 1) is rejected rather than recorded: a future scheme must ship a
// new executor that understands it, otherwise the chain would bless a derivation it cannot
// verify and the RGB deposit path would accept scripts nobody can rebuild.
func mergeCrossChainMetaIdentity(info *rtypes.CrossChainInfo, meta *rtypes.CrossChainAssetMeta) (contractID, schemaID []byte, sealVersion uint32, err error) {
	contractID, err = mergeOnceBytes(info.GetContractId(), meta.GetContractId())
	if err != nil {
		return nil, nil, 0, err
	}
	schemaID, err = mergeOnceBytes(info.GetSchemaId(), meta.GetSchemaId())
	if err != nil {
		return nil, nil, 0, err
	}
	submittedVersion := meta.GetRgbSealScriptVersion()
	if submittedVersion != 0 && submittedVersion != rtypes.RgbSealScriptVersionV1 {
		return nil, nil, 0, ErrUnsupportedRgbSealScriptVersion
	}
	sealVersion, err = mergeOnceVersion(info.GetRgbSealScriptVersion(), submittedVersion)
	if err != nil {
		return nil, nil, 0, err
	}
	return contractID, schemaID, sealVersion, nil
}

// mergeOnceBytes implements the write-once merge for one byte field.
func mergeOnceBytes(current, submitted []byte) ([]byte, error) {
	if len(submitted) == 0 {
		return current, nil
	}
	if len(current) == 0 || bytes.Equal(current, submitted) {
		return submitted, nil
	}
	return nil, ErrRgbAssetIdentityConflict
}

// mergeOnceVersion implements the write-once merge for the seal version (0 = unset).
func mergeOnceVersion(current, submitted uint32) (uint32, error) {
	if submitted == 0 {
		return current, nil
	}
	if current == 0 || current == submitted {
		return submitted, nil
	}
	return 0, ErrRgbAssetIdentityConflict
}

func (r *rgbx) Exec_Deposit(deposit *rtypes.DepositAsset, tx *types.Transaction, index int) (*types.Receipt, error) {

	receipt := &types.Receipt{Ty: types.ExecOk}
	txHash := tx.Hash()
	// Defense in depth: the executor's CheckTx is only run by the mempool, so a block can
	// carry transactions that were admitted before the config/counters changed. Re-check the
	// pause flag and the mint window here so every node enforces the limit deterministically.
	if err := r.checkDepositPaused(deposit); err != nil {
		elog.Error("Exec_Deposit bridge config", "txHash", hex.EncodeToString(txHash),
			"symbol", deposit.GetAssetSymbol(), "err", err)
		return nil, err
	}
	if err := r.checkDepositMintLimit(deposit); err != nil {
		elog.Error("Exec_Deposit bridge mint limit", "txHash", hex.EncodeToString(txHash),
			"symbol", deposit.GetAssetSymbol(), "amount", deposit.GetAmount(), "err", err)
		return nil, err
	}
	// Exec re-decodes the original action and never relies on CheckTx having normalized it:
	// resolve both accepted spellings to the registered symbol here too, so the operation id,
	// ledger, mint account and window counter all use one key space.
	canonical, err := r.canonicalCrossChainSymbol(deposit.GetAssetSymbol())
	if err != nil {
		elog.Error("Exec_Deposit canonical symbol", "txHash", hex.EncodeToString(txHash),
			"symbol", deposit.GetAssetSymbol(), "err", err)
		return nil, err
	}
	symbol := ensureCrossChainSymbol(canonical)
	// 类别取**链上登记**值（不再看 symbol 字面量）。
	info, err := r.getCrossChainInfo(canonical)
	if err != nil {
		elog.Error("Exec_Deposit getCrossChainInfo", "txHash", hex.EncodeToString(txHash), "symbol", symbol, "err", err)
		return nil, ErrGetCrossChainInfo
	}
	// RGB20 分支：防御性复验 thresholdSig（CheckTx 已验，这里防止绕过 CheckTx 直接 Exec）。
	if rtypes.IsRgb20CrossChainAsset(info) {
		// Fail closed until the asset identity is configured, and bind the beneficiary seal to
		// this user's dedicated RGB seal script. Both checks are state-only and cheap, so they
		// run before the signature verification.
		if err := checkRgbAssetIdentity(hex.EncodeToString(txHash), info); err != nil {
			elog.Error("Exec_Deposit rgb asset identity", "txHash", hex.EncodeToString(txHash),
				"symbol", symbol, "err", err)
			return nil, err
		}
		if err := r.checkRgbDepositSeal(hex.EncodeToString(txHash), deposit); err != nil {
			elog.Error("Exec_Deposit rgb deposit seal", "txHash", hex.EncodeToString(txHash),
				"symbol", symbol, "err", err)
			return nil, err
		}
		if err := r.verifyThresholdSigForAsset(canonical, deposit); err != nil {
			elog.Error("Exec_Deposit verifyThresholdSig", "txHash", hex.EncodeToString(txHash), "symbol", symbol, "err", err)
			return nil, err
		}
		if err := r.checkDepositRequest(deposit); err != nil {
			elog.Error("Exec_Deposit deposit request", "txHash", hex.EncodeToString(txHash),
				"symbol", symbol, "err", err)
			return nil, err
		}
	}
	// 防双铸标记 + 台账记录都要用到"解析后 btc 交易的规范 txid（E1 口径）"，因此在铸造前先解析：
	//   - 台账的 operationId 以该 txid 为原像之一（types.MintOperationID）；
	//   - 台账要在铸造**之前**完成"写一次"校验（同 id 已存在则拒绝，见 newOperationRecordKV），
	//     否则就变成"先铸后判"，判失败时资产已经进账。
	// CheckTx（checkDepositDuplicate → parseBtcTxIDStrict）已强制严格解析，这里失败不可达；
	// 真发生时按 fail-closed 处理：整笔充值失败（不铸、不登记），而不是静默地"铸了但不记账"
	// —— 后者会让供应量少算，把合法的后续提现挡在退出闸门外。
	txID, err := parseBtcTxIDStrict(hex.EncodeToString(txHash), deposit.GetTxProof().GetTxData())
	if err != nil {
		elog.Error("Exec_Deposit parse strict btc tx id", "txHash", hex.EncodeToString(txHash),
			"symbol", symbol, "err", err)
		return nil, err
	}
	owner := deposit.GetDepositAddress()
	opID, err := rtypes.MintOperationID(symbol, txID, owner, deposit.GetAmount())
	if err != nil {
		elog.Error("Exec_Deposit derive mint operation id", "txHash", hex.EncodeToString(txHash),
			"symbol", symbol, "depositAddr", owner, "amount", deposit.GetAmount(), "err", err)
		return nil, ErrInvalidOperationID
	}
	operationKVs, err := r.recordMintOperation(opID, txID, symbol, owner, deposit.GetAmount(), txHash)
	if err != nil {
		elog.Error("Exec_Deposit record mint operation", "txHash", hex.EncodeToString(txHash),
			"symbol", symbol, "opID", hex.EncodeToString(opID), "err", err)
		return nil, err
	}

	accDB, err := r.newAccount(symbol)
	if err != nil {
		elog.Error("Exec_Deposit newCrossChainAccount", "txHash", hex.EncodeToString(txHash), "symbol", symbol,
			"err", err)
		return nil, err
	}
	depositReceipt, err := accDB.Mint(owner, deposit.GetAmount())
	if err != nil {
		elog.Error("Exec_Deposit Mint", "txHash", hex.EncodeToString(txHash), "symbol", symbol,
			"depositAddr", owner, "amount", deposit.GetAmount(), "err", err)
		return nil, err
	}
	receipt.KV = append(receipt.KV, depositReceipt.KV...)
	receipt.Logs = append(receipt.Logs, depositReceipt.Logs...)

	// 铸造成功才登记：防双铸标记（E1 的 txid 口径）+ 全局操作台账（S2：记录 + 下标 + 供应量）。
	// 三者都是回执 KV，随 stateDB 一起提交/回滚。
	receipt.KV = append(receipt.KV, &types.KeyValue{
		Key:   formatDepositUsedTxIDKey(txID, owner, deposit.GetAmount()),
		Value: []byte("used"),
	})
	// RGB20: burn the request id so the same signed request cannot mint twice.
	if rtypes.IsRgb20CrossChainAsset(info) {
		receipt.KV = append(receipt.KV, depositRequestUsedKV(deposit))
	}
	receipt.KV = append(receipt.KV, operationKVs...)
	// Numeric mint limit: account the mint against the rolling window only after the mint
	// succeeded, so the counter follows the same commit/rollback path as the minted supply.
	mintWindowKV, err := r.depositWindowKV(deposit)
	if err != nil {
		elog.Error("Exec_Deposit mint window counter", "txHash", hex.EncodeToString(txHash),
			"symbol", symbol, "amount", deposit.GetAmount(), "err", err)
		return nil, err
	}
	if mintWindowKV != nil {
		receipt.KV = append(receipt.KV, mintWindowKV)
	}

	return receipt, nil

}

func (r *rgbx) Exec_Withdraw(withdraw *rtypes.WithdrawAsset, tx *types.Transaction, index int) (*types.Receipt, error) {
	receipt := &types.Receipt{Ty: types.ExecOk}
	txHash := tx.Hash()
	// Defense in depth: CheckTx only guards the mempool. Re-check pause/limits at execution
	// time so several withdrawals packed into one block cannot jointly exceed the window.
	if err := r.checkWithdrawBridgeConfig(withdraw); err != nil {
		elog.Error("Exec_Withdraw bridge config", "txHash", hex.EncodeToString(txHash),
			"symbol", withdraw.GetAssetSymbol(), "err", err)
		return nil, err
	}
	// Exec re-decodes the original action: canonicalize here as well, so the lock transfer,
	// burn operation id, ledger record, pending payload and window counter all agree.
	canonical, err := r.canonicalCrossChainSymbol(withdraw.GetAssetSymbol())
	if err != nil {
		elog.Error("Exec_Withdraw canonical symbol", "txHash", hex.EncodeToString(txHash),
			"symbol", withdraw.GetAssetSymbol(), "err", err)
		return nil, err
	}
	// CheckTx guards only the mempool. Re-check the amount/fee/rate rules at execution time
	// (against the effective governance config at this height), so a block producer that
	// bypasses CheckTx cannot land a withdrawal the bridge will refuse to sign or that
	// violates the fee policy.
	info, err := r.getCrossChainInfo(canonical)
	if err != nil {
		elog.Error("Exec_Withdraw getCrossChainInfo", "txHash", hex.EncodeToString(txHash),
			"symbol", canonical, "err", err)
		return nil, ErrGetCrossChainInfo
	}
	if err := r.checkWithdrawFeeRules(hex.EncodeToString(txHash), canonical, info, withdraw); err != nil {
		elog.Error("Exec_Withdraw withdraw fee rules", "txHash", hex.EncodeToString(txHash),
			"symbol", canonical, "err", err)
		return nil, err
	}
	// Defense in depth: the E15-a self-deposit guard must hold for blocks that bypass CheckTx.
	if !rtypes.IsRgb20CrossChainAsset(info) {
		if err := r.checkWithdrawDestinationNotOwnDeposit(hex.EncodeToString(txHash), tx.From(), canonical, withdraw); err != nil {
			elog.Error("Exec_Withdraw destination is own deposit script", "txHash", hex.EncodeToString(txHash),
				"symbol", canonical, "err", err)
			return nil, err
		}
	}
	symbol := ensureCrossChainSymbol(canonical)
	accDB, err := r.newAccount(symbol)
	if err != nil {
		return nil, err
	}
	lockAddr := r.crossChainLockAddress(accDB)
	// S2：锁定前先按 (symbol, 本笔 burn 的 chain33 哈希) 派生 operationId 并完成台账"写一次"校验。
	// 从锁定成功这一刻起，本笔提现的金额就固定写进了共识状态（不可变记录），结算时的放款判据
	// （checkWithdrawOperationLedger）以它为准，而不是以结算时可变的输入为准。
	opID, err := rtypes.BurnOperationID(symbol, txHash)
	if err != nil {
		elog.Error("Exec_Withdraw derive burn operation id", "txHash", hex.EncodeToString(txHash),
			"symbol", symbol, "err", err)
		return nil, ErrInvalidOperationID
	}
	operationKVs, err := r.recordBurnOperation(opID, symbol, tx.From(), withdraw.GetAmount(), txHash)
	if err != nil {
		elog.Error("Exec_Withdraw record burn operation", "txHash", hex.EncodeToString(txHash),
			"symbol", symbol, "opID", hex.EncodeToString(opID), "err", err)
		return nil, err
	}
	lockReceipt, err := accDB.Transfer(tx.From(), lockAddr, withdraw.GetAmount())
	if err != nil {
		elog.Error("Exec_Withdraw lock transfer", "txHash", hex.EncodeToString(txHash), "from", tx.From(),
			"symbol", symbol, "amount", withdraw.GetAmount(), "err", err)
		return nil, err
	}
	receipt.KV = append(receipt.KV, lockReceipt.KV...)
	receipt.Logs = append(receipt.Logs, lockReceipt.Logs...)
	receipt.KV = append(receipt.KV, operationKVs...)
	// Numeric withdraw limits: account the amount against the rolling window after the lock
	// transfer succeeded. The counter is receipt KV, so a reorg rolls it back with the lock.
	windowKV, err := r.withdrawWindowKV(withdraw)
	if err != nil {
		elog.Error("Exec_Withdraw window counter", "txHash", hex.EncodeToString(txHash),
			"symbol", symbol, "amount", withdraw.GetAmount(), "err", err)
		return nil, err
	}
	if windowKV != nil {
		receipt.KV = append(receipt.KV, windowKV)
	}

	// 存进共识状态的是**归一后**的 payload：后续 confirm / unlock / bump 都按这个符号
	// 取台账与账户，不能随提交时用了哪种拼写而分叉。txhash 仍由原始交易决定，不受影响。
	withdrawPayload := proto.Clone(withdraw).(*rtypes.WithdrawAsset)
	withdrawPayload.AssetSymbol = canonical
	// Bind the withdrawal to the generation that is effective at lock time: settlement pays
	// out from that generation's TSS script even after a later rotation activates.
	withdrawPayload.Generation = info.GetGeneration()
	receipt.KV = append(receipt.KV, &types.KeyValue{
		Key:   formatPayloadKey(txHash),
		Value: types.Encode(withdrawPayload),
	})
	pendingTx := &rtypes.PendingTx{
		ActionType:    rtypes.TyWithdrawAsset,
		Timestamp:     r.GetBlockTime(),
		TxBlockHeight: r.GetHeight(),
		TxIndex:       int64(index),
		TxHash:        txHash,
		FromAddress:   tx.From(),
		AssetSymbol:   canonical,
		TargetAddress: withdraw.GetDestinationAddr(),
		Amount:        withdraw.GetAmount(),
		FeeRate:       withdraw.GetFeeRate(),
		Generation:    info.GetGeneration(),
	}
	receipt.KV = append(receipt.KV, &types.KeyValue{
		Key:   formatPendingTxStateKey(txHash),
		Value: types.Encode(pendingTx),
	})
	receipt.Logs = append(receipt.Logs, &types.ReceiptLog{
		Ty:  rtypes.TyPendingTxLog,
		Log: types.Encode(pendingTx),
	})
	return receipt, nil
}

// paraNodeGroupStatusKeyPrefix is paracross's consensus-state key for a node group status
// record (plugin/dapp/paracross/executor/kv.go: paraNodeGroupStatusAddrs + title).
const paraNodeGroupStatusKeyPrefix = "mavl-paracross-nodegroup-apply-title-"

// getGuardianNodeAddress reads the guardian node group from the executing block's statedb.
//
// The previous implementation called GetAPI().Query(ParaX, "GetNodeGroupStatus"), which does
// not set StateHash and therefore answers from the node's current tip state; DKG-commit
// authorization and cross-chain-meta admission then depended on the tip rather than on the
// block being validated (not replay-stable). Reading the consensus-state key directly binds
// admission to the executing state; a missing record fails closed.
func (r *rgbx) getGuardianNodeAddress(title string) (string, error) {
	status := &paratypes.ParaNodeGroupStatus{}
	if err := readDB(r.GetStateDB(), []byte(paraNodeGroupStatusKeyPrefix+title), status); err != nil {
		elog.Error("getGuardianNodeAddress read executing statedb", "title", title, "err", err)
		return "", err
	}
	return status.GetTargetAddrs(), nil
}
