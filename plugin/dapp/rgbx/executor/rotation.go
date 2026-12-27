package executor

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/golang/protobuf/proto"
)

/*
 * Governance-driven threshold key rotation.
 *
 * A rotation follows the same two-step model as bridge configuration, with DKG confirmation
 * semantics for the new key material:
 *
 *  1. thresholdRotationApply: every guardian submits the identical payload (symbol, next
 *     generation number, tssAddress, pkScript, pubkey, activationHeight). Key material is
 *     validated with the same rules as CommitDKG (compressed pubkey, hash160 == pkScript[2:]).
 *     The apply id is the deterministic sha256 of the payload; once all guardians have
 *     confirmed, the rotation becomes a pending record.
 *  2. thresholdRotationApprove: checks the autonomy proposal item in the executing statedb for
 *     an approved (itemId, applyId) pair, re-validates the rotation against current state and
 *     appends the generation to the asset record. The generation becomes effective at
 *     activationHeight.
 *
 * Invariants enforced in CheckTx and Exec:
 *   - only the next sequential generation can be registered (no skipping, no overwrite);
 *   - activationHeight is strictly greater than the previous generation's and at least
 *     thresholdRotationTimelockBlocks ahead of both the apply and the approval height;
 *   - key material must differ from every existing generation.
 */

const (
	thresholdRotationApplyKeyPrefix        = KeyPrefixStateDB + "threshold-rotation-apply-"
	thresholdRotationConfirmKeyPrefix      = KeyPrefixStateDB + "threshold-rotation-confirm-"
	thresholdRotationPendingIndexKeyPrefix = KeyPrefixStateDB + "threshold-rotation-pending-"
	thresholdRotationStatusPending         = int32(1)
	thresholdRotationStatusApproved        = int32(2)
)

// thresholdRotationConfirmations is the per-apply guardian confirmation record (JSON, same
// shape as dkgConfirmations).
type thresholdRotationConfirmations struct {
	Addrs []string `json:"addrs"`
	// Guardians snapshots the guardian node group at the first apply submission. Completion
	// requires every snapshotted guardian to confirm, so guardian join/quit during a rotation
	// cannot move the threshold or let a replacement complete the record in place of a missing
	// snapshotted guardian. Records written before this field existed fall back to the old
	// live-count comparison.
	Guardians []string `json:"guardians,omitempty"`
	Snapshot  []byte   `json:"snapshot"`
}

// thresholdRotationGuardiansComplete reports whether every guardian snapshotted at the first
// apply submission has confirmed. It mirrors dkgGuardiansComplete.
func thresholdRotationGuardiansComplete(rec *thresholdRotationConfirmations, liveGuardianAddrs string) bool {
	if rec == nil {
		return false
	}
	if len(rec.Guardians) == 0 {
		return guardianAddressCount(liveGuardianAddrs) == len(rec.Addrs)
	}
	committed := make(map[string]struct{}, len(rec.Addrs))
	for _, addr := range rec.Addrs {
		committed[strings.TrimSpace(addr)] = struct{}{}
	}
	for _, guardian := range rec.Guardians {
		if _, ok := committed[strings.TrimSpace(guardian)]; !ok {
			return false
		}
	}
	return true
}

// thresholdRotationRecord is the pending/approved apply record keyed by the deterministic id.
type thresholdRotationRecord struct {
	Snapshot         []byte `protobuf:"bytes,1,opt,name=snapshot,proto3"`
	Status           int32  `protobuf:"varint,2,opt,name=status,proto3"`
	Proposer         string `protobuf:"bytes,3,opt,name=proposer,proto3"`
	Height           int64  `protobuf:"varint,4,opt,name=height,proto3"`
	ActivationHeight int64  `protobuf:"varint,5,opt,name=activationHeight,proto3"`
}

func (m *thresholdRotationRecord) Reset()         { *m = thresholdRotationRecord{} }
func (m *thresholdRotationRecord) String() string { return proto.CompactTextString(m) }
func (*thresholdRotationRecord) ProtoMessage()    {}

func formatThresholdRotationApplyKey(id string) []byte {
	return []byte(thresholdRotationApplyKeyPrefix + strings.ToLower(id))
}

func formatThresholdRotationConfirmKey(id string) []byte {
	return []byte(thresholdRotationConfirmKeyPrefix + strings.ToLower(id))
}

func formatThresholdRotationPendingIndexKey(symbol string) []byte {
	return []byte(thresholdRotationPendingIndexKeyPrefix + formatSymbol(symbol))
}

// thresholdRotationPendingIndex lists the apply ids that have reached guardian quorum and are
// waiting for governance approval, per asset symbol. It lets the withdraw self-deposit guard
// see the next generation's pubkey before the apply is approved (and before the generation is
// appended to CrossChainInfo), without scanning state. The index is maintained through receipt
// KV on both the apply-quorum write and the approval removal, so it commits and rolls back
// together with the pending record.
type thresholdRotationPendingIndex struct {
	ApplyIDs []string `json:"applyIds"`
}

func (idx *thresholdRotationPendingIndex) add(id string) {
	for _, existing := range idx.ApplyIDs {
		if existing == id {
			return
		}
	}
	idx.ApplyIDs = append(idx.ApplyIDs, id)
}

func (idx *thresholdRotationPendingIndex) remove(id string) bool {
	kept := idx.ApplyIDs[:0]
	removed := false
	for _, existing := range idx.ApplyIDs {
		if existing == id {
			removed = true
			continue
		}
		kept = append(kept, existing)
	}
	idx.ApplyIDs = kept
	return removed
}

func readThresholdRotationPendingIndex(kdb db.KV, symbol string) (*thresholdRotationPendingIndex, error) {
	idx := &thresholdRotationPendingIndex{}
	if kdb == nil {
		return idx, nil
	}
	val, err := kdb.Get(formatThresholdRotationPendingIndexKey(symbol))
	if errors.Is(err, types.ErrNotFound) {
		return idx, nil
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(val, idx); err != nil {
		return nil, err
	}
	return idx, nil
}

// thresholdRotationApplyID is the deterministic identifier of a rotation payload. Every
// guardian submits the same payload, so they all write into one confirmation record; the
// approval transaction references this id.
func thresholdRotationApplyID(apply *rtypes.ThresholdRotationApply) string {
	return rtypes.ThresholdRotationApplyID(apply)
}

func thresholdRotationApplyEqual(a, b *rtypes.ThresholdRotationApply) bool {
	if a == nil || b == nil {
		return false
	}
	return a.GetAssetSymbol() == b.GetAssetSymbol() &&
		a.GetGeneration() == b.GetGeneration() &&
		a.GetTssAddress() == b.GetTssAddress() &&
		bytes.Equal(a.GetPkScript(), b.GetPkScript()) &&
		bytes.Equal(a.GetPubkey(), b.GetPubkey()) &&
		a.GetActivationHeight() == b.GetActivationHeight()
}

func readThresholdRotationConfirmations(kdb db.KV, key []byte, out *thresholdRotationConfirmations) error {
	val, err := kdb.Get(key)
	if err != nil {
		return err
	}
	return json.Unmarshal(val, out)
}

func normalizeThresholdRotationApplyID(id string) (string, error) {
	id = normalizeAutonomyID(id)
	if id == "" {
		return "", ErrInvalidThresholdRotation
	}
	if _, err := hex.DecodeString(id); err != nil {
		return "", ErrInvalidThresholdRotation
	}
	return id, nil
}

// latestCrossChainGeneration returns the highest-numbered recorded generation.
func latestCrossChainGeneration(info *rtypes.CrossChainInfo) *rtypes.CrossChainGeneration {
	var latest *rtypes.CrossChainGeneration
	for _, gen := range allCrossChainGenerations(info) {
		if latest == nil || gen.GetGeneration() > latest.GetGeneration() {
			latest = gen
		}
	}
	return latest
}

// validateRotationApplyState checks the payload against the current asset record and height.
// It is shared by CheckTx (apply and approve) and Exec (defense in depth).
func (r *rgbx) validateRotationApplyState(txHash string, apply *rtypes.ThresholdRotationApply) (*rtypes.CrossChainInfo, error) {
	if apply == nil {
		return nil, ErrInvalidThresholdRotation
	}
	symbol := apply.GetAssetSymbol()
	if !isValidSymbolCharset(symbol) {
		elog.Error("validateRotationApplyState invalid symbol", "txHash", txHash, "symbol", symbol)
		return nil, ErrInvalidAssetSymbol
	}
	raw, err := r.readCrossChainInfoRaw(symbol)
	if err != nil {
		elog.Error("validateRotationApplyState read asset", "txHash", txHash, "symbol", symbol, "err", err)
		return nil, ErrGetCrossChainInfo
	}
	next := nextCrossChainGeneration(raw)
	if apply.GetGeneration() != next {
		elog.Error("validateRotationApplyState non-sequential generation", "txHash", txHash,
			"symbol", symbol, "generation", apply.GetGeneration(), "expect", next)
		return nil, ErrThresholdRotationInvalidGeneration
	}
	if err = r.validateDkgKeyMaterial(txHash, symbol, apply.GetTssAddress(), apply.GetPkScript(), apply.GetPubkey(), false); err != nil {
		return nil, err
	}
	// Refuse to reuse any existing key material: two generations with the same address would
	// make old-address claim attribution ambiguous.
	for _, gen := range allCrossChainGenerations(raw) {
		if bytes.Equal(gen.GetPubkey(), apply.GetPubkey()) ||
			bytes.Equal(gen.GetPkScript(), apply.GetPkScript()) ||
			gen.GetTssAddress() == apply.GetTssAddress() {
			elog.Error("validateRotationApplyState key material reused", "txHash", txHash,
				"symbol", symbol, "existingGeneration", gen.GetGeneration())
			return nil, ErrThresholdRotationKeyReuse
		}
	}
	latest := latestCrossChainGeneration(raw)
	if latest == nil || apply.GetActivationHeight() <= latest.GetActivationHeight() {
		elog.Error("validateRotationApplyState activation height not increasing", "txHash", txHash,
			"symbol", symbol, "activationHeight", apply.GetActivationHeight(),
			"previousActivationHeight", latest.GetActivationHeight())
		return nil, ErrThresholdRotationInvalidActivation
	}
	height := r.GetHeight()
	if apply.GetActivationHeight() < height+thresholdRotationTimelockBlocks {
		elog.Error("validateRotationApplyState activation height inside timelock", "txHash", txHash,
			"symbol", symbol, "activationHeight", apply.GetActivationHeight(),
			"currentHeight", height, "timelock", thresholdRotationTimelockBlocks)
		return nil, ErrThresholdRotationInvalidActivation
	}
	const maxInt64 = int64(^uint64(0) >> 1)
	if apply.GetActivationHeight() >= maxInt64-generationTransitionBlocks {
		elog.Error("validateRotationApplyState activation height overflow", "txHash", txHash,
			"symbol", symbol, "activationHeight", apply.GetActivationHeight())
		return nil, ErrThresholdRotationInvalidActivation
	}
	return raw, nil
}

// checkThresholdRotationApply is the CheckTx gate for rotation applies (guardian provenance +
// shared DKG key validation + state invariants).
func (r *rgbx) checkThresholdRotationApply(txHash, fromAddr string, apply *rtypes.ThresholdRotationApply) error {
	if _, err := r.validateRotationApplyState(txHash, apply); err != nil {
		return err
	}
	guardianAddrs, err := r.getGuardianNodeAddress(rgbxCfg.GuardianParachainTitle)
	if err != nil {
		elog.Error("checkThresholdRotationApply getGuardianNodeAddress", "txHash", txHash,
			"symbol", apply.GetAssetSymbol(), "err", err)
		return ErrGetGuardianNodeAddress
	}
	if !rtypes.IsGuardianAddress(guardianAddrs, fromAddr) {
		elog.Error("checkThresholdRotationApply invalid committer", "txHash", txHash,
			"symbol", apply.GetAssetSymbol(), "fromAddr", fromAddr)
		return ErrInvalidGuardianCommitter
	}
	return nil
}

// checkThresholdRotationApprove is the cheap CheckTx gate for the approval step. The autonomy
// approval state check stays in Exec (it reads state that may change before block execution).
func (r *rgbx) checkThresholdRotationApprove(txHash string, approve *rtypes.ThresholdRotationApprove) error {
	if approve == nil || approve.GetApplyId() == "" || approve.GetAutonomyItemId() == "" {
		return ErrInvalidThresholdRotation
	}
	id, err := normalizeThresholdRotationApplyID(approve.GetApplyId())
	if err != nil {
		return err
	}
	record, err := r.loadThresholdRotationRecord(id)
	if err != nil {
		return err
	}
	if record.Status != thresholdRotationStatusPending {
		elog.Error("checkThresholdRotationApprove apply not pending", "txHash", txHash, "applyId", id,
			"status", record.Status)
		return ErrThresholdRotationNotPending
	}
	apply := &rtypes.ThresholdRotationApply{}
	if err = types.Decode(record.Snapshot, apply); err != nil {
		return ErrInvalidThresholdRotation
	}
	_, err = r.validateRotationApplyState(txHash, apply)
	return err
}

func (r *rgbx) loadThresholdRotationRecord(id string) (*thresholdRotationRecord, error) {
	if r.GetStateDB() == nil {
		return nil, ErrThresholdRotationApplyNotExist
	}
	value, err := r.GetStateDB().Get(formatThresholdRotationApplyKey(id))
	if errors.Is(err, types.ErrNotFound) {
		return nil, ErrThresholdRotationApplyNotExist
	}
	if err != nil {
		return nil, err
	}
	record := &thresholdRotationRecord{}
	if err = types.Decode(value, record); err != nil {
		return nil, ErrInvalidThresholdRotation
	}
	return record, nil
}

// Exec_ThresholdRotationApply collects guardian confirmations (same quorum semantics as
// CommitDKG). Once every guardian has confirmed the identical payload, the rotation is
// stored as pending; nothing is appended to the asset record until the governance approval.
func (r *rgbx) Exec_ThresholdRotationApply(apply *rtypes.ThresholdRotationApply, tx *types.Transaction, _ int) (*types.Receipt, error) {
	txHash := hex.EncodeToString(tx.Hash())
	if err := r.checkThresholdRotationApply(txHash, tx.From(), apply); err != nil {
		return nil, err
	}
	id := thresholdRotationApplyID(apply)
	confirmKey := formatThresholdRotationConfirmKey(id)
	rec := &thresholdRotationConfirmations{}
	err := readThresholdRotationConfirmations(r.GetStateDB(), confirmKey, rec)
	if err != nil && !errors.Is(err, types.ErrNotFound) {
		elog.Error("Exec_ThresholdRotationApply read confirmations", "txHash", txHash, "applyId", id, "err", err)
		return nil, ErrGetDkgConfirmations
	}
	guardianAddrs := ""
	if errors.Is(err, types.ErrNotFound) {
		// First submission: snapshot the guardian set that must complete this rotation.
		guardianAddrs, err = r.getGuardianNodeAddress(rgbxCfg.GuardianParachainTitle)
		if err != nil {
			return nil, ErrGetGuardianNodeAddress
		}
		guardians := guardianAddressList(guardianAddrs)
		if len(guardians) == 0 {
			elog.Error("Exec_ThresholdRotationApply empty guardian set", "txHash", txHash,
				"applyId", id, "symbol", apply.GetAssetSymbol())
			return nil, ErrGetGuardianNodeAddress
		}
		rec = &thresholdRotationConfirmations{
			Guardians: guardians,
			Snapshot:  types.Encode(apply),
		}
	} else {
		// Defense in depth: the apply id is the sha256 of the payload, so two submissions share a
		// confirmation record only on a hash collision or corrupted state. Keeping the check
		// guarantees that a collision cannot silently merge two different payloads.
		snap := &rtypes.ThresholdRotationApply{}
		if derr := types.Decode(rec.Snapshot, snap); derr != nil || !thresholdRotationApplyEqual(snap, apply) {
			elog.Error("Exec_ThresholdRotationApply snapshot mismatch", "txHash", txHash, "applyId", id)
			return nil, ErrThresholdRotationSnapshotMismatch
		}
	}
	for _, addr := range rec.Addrs {
		if addr == tx.From() {
			return &types.Receipt{Ty: types.ExecOk}, nil
		}
	}
	rec.Addrs = append(rec.Addrs, tx.From())
	// Legacy records (written before the guardian snapshot existed) fall back to counting the
	// live guardian set.
	if len(rec.Guardians) == 0 {
		guardianAddrs, err = r.getGuardianNodeAddress(rgbxCfg.GuardianParachainTitle)
		if err != nil {
			return nil, ErrGetGuardianNodeAddress
		}
	}
	encodedRec, err := json.Marshal(rec)
	if err != nil {
		return nil, ErrGetDkgConfirmations
	}
	receipt := &types.Receipt{Ty: types.ExecOk}
	receipt.KV = append(receipt.KV, &types.KeyValue{Key: confirmKey, Value: encodedRec})
	if thresholdRotationGuardiansComplete(rec, guardianAddrs) {
		record := &thresholdRotationRecord{
			Snapshot:         types.Encode(apply),
			Status:           thresholdRotationStatusPending,
			Proposer:         tx.From(),
			Height:           r.GetHeight(),
			ActivationHeight: apply.GetActivationHeight(),
		}
		// Key the pending index by the canonical registered symbol so the guard reads the same
		// entry regardless of which accepted symbol spelling the apply payload used.
		canonical, cerr := r.canonicalCrossChainSymbol(apply.GetAssetSymbol())
		if cerr != nil {
			elog.Error("Exec_ThresholdRotationApply canonical symbol", "txHash", txHash,
				"applyId", id, "symbol", apply.GetAssetSymbol(), "err", cerr)
			return nil, cerr
		}
		pendingIndex, ierr := readThresholdRotationPendingIndex(r.GetStateDB(), canonical)
		if ierr != nil {
			elog.Error("Exec_ThresholdRotationApply read pending index", "txHash", txHash, "applyId", id, "err", ierr)
			return nil, ErrInvalidThresholdRotation
		}
		pendingIndex.add(id)
		encodedIndex, merr := json.Marshal(pendingIndex)
		if merr != nil {
			return nil, ErrInvalidThresholdRotation
		}
		receipt.KV = append(receipt.KV,
			&types.KeyValue{
				Key:   formatThresholdRotationApplyKey(id),
				Value: types.Encode(record),
			},
			&types.KeyValue{
				Key:   formatThresholdRotationPendingIndexKey(canonical),
				Value: encodedIndex,
			},
		)
		// TyThresholdRotationLog is emitted only by Exec_ThresholdRotationApprove: a pending
		// apply has not taken effect and must not look like an activated generation to
		// downstream log consumers.
		elog.Info("Exec_ThresholdRotationApply pending", "applyId", id, "symbol", apply.GetAssetSymbol(),
			"generation", apply.GetGeneration(), "activationHeight", apply.GetActivationHeight())
	}
	return receipt, nil
}

// Exec_ThresholdRotationApprove promotes a fully confirmed rotation into the asset record
// after autonomy approval. The appended generation is immutable and takes effect at its
// activation height.
func (r *rgbx) Exec_ThresholdRotationApprove(approve *rtypes.ThresholdRotationApprove, _ *types.Transaction, _ int) (*types.Receipt, error) {
	if approve == nil || approve.GetApplyId() == "" || approve.GetAutonomyItemId() == "" {
		return nil, ErrInvalidThresholdRotation
	}
	id, err := normalizeThresholdRotationApplyID(approve.GetApplyId())
	if err != nil {
		elog.Error("Exec_ThresholdRotationApprove invalid apply id", "applyId", approve.GetApplyId())
		return nil, err
	}
	record, err := r.loadThresholdRotationRecord(id)
	if err != nil {
		return nil, err
	}
	if record.Status != thresholdRotationStatusPending {
		return nil, ErrThresholdRotationNotPending
	}
	apply := &rtypes.ThresholdRotationApply{}
	if err = types.Decode(record.Snapshot, apply); err != nil {
		return nil, ErrInvalidThresholdRotation
	}
	raw, err := r.validateRotationApplyState(hex.EncodeToString([]byte(id)), apply)
	if err != nil {
		return nil, err
	}
	// Read the autonomy approval from the executing block's statedb: QueryChain resolves
	// against the node tip, so block validity would depend on when a node validates.
	if err = checkAutonomyApprovedItem(r.GetStateDB(), approve.GetAutonomyItemId(), id); err != nil {
		elog.Error("Exec_ThresholdRotationApprove autonomy approval", "applyId", id,
			"itemId", approve.GetAutonomyItemId(), "err", err)
		return nil, err
	}
	raw.Generations = append(raw.Generations, &rtypes.CrossChainGeneration{
		Generation:       apply.GetGeneration(),
		TssAddress:       apply.GetTssAddress(),
		PkScript:         append([]byte(nil), apply.GetPkScript()...),
		Pubkey:           append([]byte(nil), apply.GetPubkey()...),
		ActivationHeight: apply.GetActivationHeight(),
		// Audit snapshot of the asset-level script versions at approval time. Effective
		// derivation reads the top-level shared fields, which crossChainAssetMeta may backfill
		// later; these fields never override them.
		BtcDepositScriptVersion: raw.GetBtcDepositScriptVersion(),
		RgbSealScriptVersion:    raw.GetRgbSealScriptVersion(),
	})
	record.Status = thresholdRotationStatusApproved
	pendingIndex, ierr := readThresholdRotationPendingIndex(r.GetStateDB(), raw.GetAssetSymbol())
	if ierr != nil {
		elog.Error("Exec_ThresholdRotationApprove read pending index", "applyId", id, "err", ierr)
		return nil, ErrInvalidThresholdRotation
	}
	if !pendingIndex.remove(id) {
		// Every pending record must be indexed; a missing entry means the rotation state is
		// inconsistent and approving would leave a stale pending pubkey in the guard.
		elog.Error("Exec_ThresholdRotationApprove apply not indexed", "applyId", id,
			"symbol", raw.GetAssetSymbol())
		return nil, ErrInvalidThresholdRotation
	}
	encodedIndex, merr := json.Marshal(pendingIndex)
	if merr != nil {
		return nil, ErrInvalidThresholdRotation
	}
	receipt := &types.Receipt{Ty: types.ExecOk}
	receipt.KV = append(receipt.KV,
		&types.KeyValue{Key: formatThresholdRotationApplyKey(id), Value: types.Encode(record)},
		&types.KeyValue{Key: formatCrossChainInfoKey(raw.GetAssetSymbol()), Value: types.Encode(raw)},
		&types.KeyValue{Key: formatThresholdRotationPendingIndexKey(raw.GetAssetSymbol()), Value: encodedIndex},
	)
	receipt.Logs = append(receipt.Logs, &types.ReceiptLog{
		Ty:  rtypes.TyThresholdRotationLog,
		Log: types.Encode(apply),
	})
	elog.Info("Exec_ThresholdRotationApprove approved", "applyId", id, "itemId", approve.GetAutonomyItemId(),
		"symbol", raw.GetAssetSymbol(), "generation", apply.GetGeneration(),
		"activationHeight", apply.GetActivationHeight())
	return receipt, nil
}
