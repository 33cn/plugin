package executor

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"

	"github.com/33cn/chain33/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

/*
 * Bump-withdraw-fee requests.
 *
 * A withdrawal can get stuck when the fee it was signed with no longer clears the mempool.
 * The sender may ask the bridge to re-sign the replacement transaction at a higher rate, but
 * the chain only records that request and emits an event: settlement (Confirm) and abandonment
 * (Unlock/Abandon) are unchanged, and re-signing happens off chain.
 *
 * What the chain does enforce:
 *
 *   - only the withdrawal's original sender may bump it (tx.From() == the burn ledger owner);
 *   - the burn must still be open: the payload exists and no terminal state (settled by
 *     Confirm, released by Unlock) has been recorded;
 *   - the requested rate is above the effective rate (the maximum of the original withdrawal
 *     rate and the latest accepted bump) and within the governance effective fee-rate cap
 *     (withdrawFeeRateCap, which falls back to the hard cap).
 *
 * Keeping the latest bump monotonic prevents a later lower request from lowering the fee bound
 * used by validateWithdrawTxContent, which would otherwise reject a confirm already signed at a
 * previously accepted higher rate. Repeating an identical accepted request stays idempotent.
 */

const (
	bumpWithdrawFeeRequestKeyPrefix     = KeyPrefixStateDB + "bump-req-"
	bumpWithdrawFeeHeightCountKeyPrefix = KeyPrefixStateDB + "bump-count-"
	// bumpWithdrawFeeLatestKeyPrefix indexes the latest accepted bump per burn. The same item
	// shape is stored here and in the per-height index; this key gives readers the current
	// request for a burn without walking its whole history and is the floor later bumps must beat.
	bumpWithdrawFeeLatestKeyPrefix = KeyPrefixStateDB + "bump-latest-"
	// bumpWithdrawFeeDedupKeyPrefix indexes equivalent bump requests: sha256(withdrawalTxHash
	// || feeRate). An identical repeat is idempotent (no new height-index record or count).
	bumpWithdrawFeeDedupKeyPrefix = KeyPrefixStateDB + "bump-dedup-"
)

func formatBumpWithdrawFeeDedupKey(withdrawalTxHash []byte, feeRate int64) []byte {
	h := sha256.New()
	h.Write(withdrawalTxHash)
	h.Write([]byte{0})
	h.Write([]byte(strconv.FormatInt(feeRate, 10)))
	return append([]byte(bumpWithdrawFeeDedupKeyPrefix), h.Sum(nil)...)
}

// formatBumpWithdrawFeeLatestKey indexes the latest bump of a withdrawal by its burn hash.
// Fixed length: hash first, then concatenate (same shape as formatWithdrawFinalKey).
func formatBumpWithdrawFeeLatestKey(withdrawalTxHash []byte) []byte {
	hash := sha256.Sum256(withdrawalTxHash)
	return append([]byte(bumpWithdrawFeeLatestKeyPrefix), hash[:]...)
}

// latestAcceptedBumpFeeRate returns the fee rate of the latest accepted bump record for a
// withdrawal burn hash, or 0 when no bump has been accepted. A corrupt or mismatched record
// fails closed with ErrInvalidBumpWithdrawFeeRecord.
func (r *rgbx) latestAcceptedBumpFeeRate(withdrawalTxHash []byte) (int64, error) {
	if len(withdrawalTxHash) == 0 {
		return 0, nil
	}
	item := &rtypes.BumpWithdrawFeeItem{}
	err := readDB(r.GetStateDB(), formatBumpWithdrawFeeLatestKey(withdrawalTxHash), item)
	if errors.Is(err, types.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		elog.Error("latestAcceptedBumpFeeRate decode", "withdrawalTxHash", hex.EncodeToString(withdrawalTxHash), "err", err)
		return 0, ErrInvalidBumpWithdrawFeeRecord
	}
	if !bytes.Equal(item.GetWithdrawalTxHash(), withdrawalTxHash) ||
		item.GetFeeRate() <= 0 || item.GetFeeRate() > maxBtcFeeRate {
		elog.Error("latestAcceptedBumpFeeRate invalid record", "withdrawalTxHash", hex.EncodeToString(withdrawalTxHash),
			"recordHash", hex.EncodeToString(item.GetWithdrawalTxHash()), "feeRate", item.GetFeeRate())
		return 0, ErrInvalidBumpWithdrawFeeRecord
	}
	return item.GetFeeRate(), nil
}

// checkBumpWithdrawFee is the CheckTx entry point. Exec repeats the same validation (Exec may
// be reached without CheckTx) through validateBumpWithdrawFee.
func (r *rgbx) checkBumpWithdrawFee(fromAddr, txHash string, bump *rtypes.BumpWithdrawFee) error {
	_, err := r.validateBumpWithdrawFee(fromAddr, txHash, bump)
	return err
}

// validateBumpWithdrawFee checks a bump request and returns the effective old rate (the maximum
// of the original withdrawal rate and the latest accepted bump), which is the floor the
// requested rate must beat. The returned rate is also what Exec records as OldFeeRate.
func (r *rgbx) validateBumpWithdrawFee(fromAddr, txHash string,
	bump *rtypes.BumpWithdrawFee) (int64, error) {

	if bump == nil || len(bump.GetWithdrawalTxHash()) == 0 || fromAddr == "" {
		elog.Error("checkBumpWithdrawFee invalid request", "txHash", txHash,
			"withdrawalTxHashLen", len(bump.GetWithdrawalTxHash()), "from", fromAddr)
		return 0, ErrInvalidBumpWithdrawFeeRequest
	}
	withdrawalTxHash := bump.GetWithdrawalTxHash()
	withdraw := &rtypes.WithdrawAsset{}
	if err := readDB(r.GetStateDB(), formatPayloadKey(withdrawalTxHash), withdraw); err != nil {
		elog.Error("checkBumpWithdrawFee read withdraw payload", "txHash", txHash,
			"withdrawalTxHash", hex.EncodeToString(withdrawalTxHash), "err", err)
		return 0, ErrWithdrawNotExist
	}

	// Only BTC-class withdrawals can be bumped. An RGB20 withdrawal has no user fee rate to raise
	// (the chain requires it to be zero and the bridge picks the miner rate at signing time), so a
	// bump request would describe a rate that neither the chain nor the bridge can apply.
	info, err := r.getCrossChainInfo(withdraw.GetAssetSymbol())
	if err != nil {
		elog.Error("checkBumpWithdrawFee getCrossChainInfo", "txHash", txHash,
			"withdrawalTxHash", hex.EncodeToString(withdrawalTxHash),
			"symbol", withdraw.GetAssetSymbol(), "err", err)
		return 0, ErrGetCrossChainInfo
	}
	if rtypes.IsRgb20CrossChainAsset(info) {
		elog.Error("checkBumpWithdrawFee rgb20 not supported", "txHash", txHash,
			"withdrawalTxHash", hex.EncodeToString(withdrawalTxHash), "symbol", withdraw.GetAssetSymbol())
		return 0, ErrBumpWithdrawFeeNotSupported
	}

	// Terminal state guard: settled (paid out) or released (refunded) leaves nothing to bump.
	// A read error other than ErrNotFound is fail-closed.
	if _, err := r.GetStateDB().Get(formatWithdrawFinalKey(withdrawalTxHash)); err == nil {
		elog.Error("checkBumpWithdrawFee withdraw already final", "txHash", txHash,
			"withdrawalTxHash", hex.EncodeToString(withdrawalTxHash))
		return 0, ErrWithdrawAlreadyFinal
	} else if !errors.Is(err, types.ErrNotFound) {
		elog.Error("checkBumpWithdrawFee read final key", "txHash", txHash,
			"withdrawalTxHash", hex.EncodeToString(withdrawalTxHash), "err", err)
		return 0, err
	}

	// The burn ledger is the consensus-state record of who locked the withdrawal, written by
	// Exec_Withdraw. Authorization is checked against it, not against the payload or tx.From()
	// alone.
	symbol := ensureCrossChainSymbol(withdraw.GetAssetSymbol())
	opID, err := rtypes.BurnOperationID(symbol, withdrawalTxHash)
	if err != nil {
		elog.Error("checkBumpWithdrawFee derive burn operation id", "txHash", txHash,
			"symbol", symbol, "withdrawalTxHash", hex.EncodeToString(withdrawalTxHash), "err", err)
		return 0, ErrInvalidOperationID
	}
	record := &rtypes.OperationRecord{}
	if err = readDB(r.GetStateDB(), formatOperationRecordKey(opID), record); err != nil {
		elog.Error("checkBumpWithdrawFee read operation record", "txHash", txHash, "symbol", symbol,
			"withdrawalTxHash", hex.EncodeToString(withdrawalTxHash),
			"opID", hex.EncodeToString(opID), "err", err)
		return 0, ErrOperationNotExist
	}
	if record.GetKind() != rtypes.OperationKindBurn || record.GetSymbol() != formatSymbol(symbol) ||
		!bytes.Equal(record.GetChain33TxHash(), withdrawalTxHash) {
		elog.Error("checkBumpWithdrawFee operation record mismatch", "txHash", txHash, "symbol", symbol,
			"withdrawalTxHash", hex.EncodeToString(withdrawalTxHash), "kind", record.GetKind(),
			"recordSymbol", record.GetSymbol(), "recordBurnHash", hex.EncodeToString(record.GetChain33TxHash()))
		return 0, ErrOperationMismatch
	}
	if record.GetOwner() != fromAddr {
		elog.Error("checkBumpWithdrawFee owner mismatch", "txHash", txHash, "symbol", symbol,
			"withdrawalTxHash", hex.EncodeToString(withdrawalTxHash),
			"recordOwner", record.GetOwner(), "from", fromAddr)
		return 0, ErrBumpWithdrawFeeNotOwner
	}

	feeRate := bump.GetFeeRate()
	feeCap, err := r.withdrawFeeRateCap(r.bridgeLimitSymbol(withdraw.GetAssetSymbol()))
	if err != nil {
		elog.Error("checkBumpWithdrawFee load fee cap", "txHash", txHash,
			"withdrawalTxHash", hex.EncodeToString(withdrawalTxHash), "err", err)
		return 0, err
	}
	if feeRate > feeCap {
		elog.Error("checkBumpWithdrawFee fee rate too high", "txHash", txHash,
			"withdrawalTxHash", hex.EncodeToString(withdrawalTxHash),
			"feeRate", feeRate, "feeCap", feeCap)
		return 0, ErrInvalidWithdrawFeeRate
	}
	latestRate, err := r.latestAcceptedBumpFeeRate(withdrawalTxHash)
	if err != nil {
		elog.Error("checkBumpWithdrawFee read latest bump", "txHash", txHash,
			"withdrawalTxHash", hex.EncodeToString(withdrawalTxHash), "err", err)
		return 0, err
	}
	effectiveOldRate := withdraw.GetFeeRate()
	if latestRate > effectiveOldRate {
		effectiveOldRate = latestRate
	}
	if feeRate <= effectiveOldRate {
		// An identical repeat of the latest accepted bump is an idempotent no-op (Exec checks the
		// same dedup key and returns an empty receipt without recording a new item).
		if feeRate == latestRate && latestRate > withdraw.GetFeeRate() {
			if _, derr := r.GetStateDB().Get(formatBumpWithdrawFeeDedupKey(withdrawalTxHash, feeRate)); derr == nil {
				return effectiveOldRate, nil
			} else if !errors.Is(derr, types.ErrNotFound) {
				return 0, derr
			}
		}
		elog.Error("checkBumpWithdrawFee fee rate not higher", "txHash", txHash,
			"withdrawalTxHash", hex.EncodeToString(withdrawalTxHash),
			"feeRate", feeRate, "oldFeeRate", effectiveOldRate,
			"withdrawFeeRate", withdraw.GetFeeRate(), "latestBumpRate", latestRate)
		return 0, ErrBumpWithdrawFeeRateNotHigher
	}
	return effectiveOldRate, nil
}

// Exec_BumpWithdrawFee records a request: the latest-per-burn record, one entry in the
// per-height index (for the bridge's range polling) and a receipt log.
func (r *rgbx) Exec_BumpWithdrawFee(bump *rtypes.BumpWithdrawFee, tx *types.Transaction,
	index int) (*types.Receipt, error) {

	txHash := hex.EncodeToString(tx.Hash())
	withdrawFeeRate, err := r.validateBumpWithdrawFee(tx.From(), txHash, bump)
	if err != nil {
		return nil, err
	}
	dedupKey := formatBumpWithdrawFeeDedupKey(bump.GetWithdrawalTxHash(), bump.GetFeeRate())
	if _, derr := r.GetStateDB().Get(dedupKey); derr == nil {
		elog.Info("Exec_BumpWithdrawFee duplicate equivalent request; idempotent no-op", "txHash", txHash,
			"withdrawalTxHash", hex.EncodeToString(bump.GetWithdrawalTxHash()), "feeRate", bump.GetFeeRate())
		return &types.Receipt{Ty: types.ExecOk}, nil
	} else if !errors.Is(derr, types.ErrNotFound) {
		return nil, derr
	}
	height := r.GetHeight()
	sequence, err := r.heightIndexCount(bumpWithdrawFeeHeightCountKeyPrefix, height)
	if err != nil {
		return nil, err
	}
	if sequence >= maxHeightIndexItems {
		elog.Error("Exec_BumpWithdrawFee per-height request limit reached", "height", height,
			"limit", maxHeightIndexItems)
		return nil, ErrHeightIndexLimitReached
	}
	item := &rtypes.BumpWithdrawFeeItem{
		TxHash:           tx.Hash(),
		WithdrawalTxHash: bump.GetWithdrawalTxHash(),
		Owner:            tx.From(),
		FeeRate:          bump.GetFeeRate(),
		OldFeeRate:       withdrawFeeRate,
		Height:           height,
		Index:            int32(index),
	}
	kvs := []*types.KeyValue{
		{Key: formatBumpWithdrawFeeLatestKey(bump.GetWithdrawalTxHash()), Value: types.Encode(item)},
		{Key: dedupKey, Value: []byte("1")},
	}
	kvs = append(kvs, r.heightIndexKVs(bumpWithdrawFeeRequestKeyPrefix,
		bumpWithdrawFeeHeightCountKeyPrefix, height, sequence, item)...)
	elog.Info("Exec_BumpWithdrawFee recorded", "txHash", txHash,
		"withdrawalTxHash", hex.EncodeToString(bump.GetWithdrawalTxHash()), "owner", tx.From(),
		"oldFeeRate", withdrawFeeRate, "feeRate", bump.GetFeeRate(), "height", height, "index", index)
	return &types.Receipt{
		Ty: types.ExecOk,
		KV: kvs,
		Logs: []*types.ReceiptLog{
			{Ty: rtypes.TyBumpWithdrawFeeLog, Log: types.Encode(item)},
		},
	}, nil
}

// Query_ListBumpWithdrawFeeRequests lists accepted requests in a height range, so the bridge can
// poll by advancing StartHeight. Paging rules match Query_ListAbandonRequests.
func (r *rgbx) Query_ListBumpWithdrawFeeRequests(req *rtypes.ReqListPendingTx) (*rtypes.BumpWithdrawFeeList, error) {
	items, err := listHeightIndexed(r, req, bumpWithdrawFeeRequestKeyPrefix,
		bumpWithdrawFeeHeightCountKeyPrefix,
		func() *rtypes.BumpWithdrawFeeItem { return &rtypes.BumpWithdrawFeeItem{} })
	if err != nil {
		return nil, err
	}
	return &rtypes.BumpWithdrawFeeList{Items: items}, nil
}
