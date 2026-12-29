package rgb20

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"sort"
	"strings"

	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	"github.com/btcsuite/btcd/btcutil/psbt"
)

/*
 * Seal 合并（consolidation）。
 *
 * 每笔 RGB 充值都会在用户的 RGB seal 脚本上留下一枚 dust seal；提现按面额可能花多枚，seal
 * 数量会无界增长。合并是桥的一次**自转移**：把同一资产的 N 枚 minted seal 花掉，在**共享 seal
 * 脚本**上生成一枚新 seal，资产总额守恒。它不改变任何用户可见余额，也不写 chain33 状态，因此
 * 没有链上 pending 可对——签名节点的核对只能来自 PSBT 与本节点自己的事实：
 *
 *   - 输入必须是桥控制的 RGB seal（已登记的用户 RGB seal 脚本，或共享 seal 脚本）或主池费输入；
 *     声明的 seal 集合必须与 PSBT 输入里的 RGB seal 集合完全一致；
 *   - 输出只有一个非主池/非 OP_RETURN 的输出，且必须付给共享 seal 脚本、只承载 dust；
 *   - 手续费在 [1 sat/vB, 治理上限] 内。
 *
 * 与提现一样，全程持 withdrawMu 串行：合并与提现会花同一批 seal，构建→签名→定稿之间不能交错。
 */

// ConsolidateRequest 一次 seal 合并请求（协调者侧参数）。
type ConsolidateRequest struct {
	AssetSymbol      string // 链上资产符号（Registry 键）
	MinSeals         uint32 // 低于这个数量的可花 seal 就不做（no-op）
	MaxInputs        uint32 // 单次最多花几枚 seal
	MinConfirmations uint32 // seal 至少达到该确认数（0 = 含未确认）
}

// consolidationPendingBucket 已定稿但尚未广播成功的合并交易（txid → raw tx）。
//
// 侧车在 FinalizeConsolidation 里已经把输入 seal 标成 consumed，因此定稿之后如果广播失败
// （节点不可达、回包丢失），重建会选到"剩下的" seal，而这一笔花掉的 seal 会从账本视图里消失。
// 把定稿交易落盘、下一轮先重播它（广播是幂等的），才能保证"账本说花掉的 seal 最终真的上链"。
var consolidationPendingBucket = []byte("rgb20-consolidation-pending")

// consolidationBuiltBucket persists a built-but-not-yet-finalized consolidation PSBT
// (txid -> PSBT bytes). The sidecar reserves the input seals when BuildConsolidation succeeds;
// if this process crashes (or AbandonConsolidation fails) before Finalize/Abandon, that
// reservation would otherwise be orphaned forever. The next Consolidate call abandons every
// leftover entry before retrying pending finalizations.
var consolidationBuiltBucket = []byte("rgb20-consolidation-built")

func consolidationBuiltKey(built *pb.BuildConsolidationResponse) []byte {
	if built != nil && built.GetTxid() != "" {
		return []byte(built.GetTxid())
	}
	sum := sha256.Sum256(built.GetPsbt())
	return sum[:]
}

// recoverOrphanedConsolidations releases sidecar seal reservations for consolidations this
// process built but never finalized nor abandoned. Successful entries are deleted; failures keep
// the record so the next round retries. Finalized outbox entries live in a separate bucket and
// are never touched here.
func (a *Adapter) recoverOrphanedConsolidations(ctx context.Context, sc *Sidecar) {
	if a == nil || a.store == nil || sc == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	type entry struct{ key, psbt []byte }
	var orphans []entry
	if err := a.store.ForEach(consolidationBuiltBucket, func(k, v []byte) error {
		if len(v) == 0 {
			return nil
		}
		orphans = append(orphans, entry{
			key:  append([]byte(nil), k...),
			psbt: append([]byte(nil), v...),
		})
		return nil
	}); err != nil {
		log.Warn("recoverOrphanedConsolidations read built bucket failed", "err", err)
		return
	}
	sort.Slice(orphans, func(i, j int) bool { return bytes.Compare(orphans[i].key, orphans[j].key) < 0 })
	for _, o := range orphans {
		released, err := sc.AbandonConsolidation(ctx, o.psbt)
		if err != nil {
			log.Warn("recoverOrphanedConsolidations AbandonConsolidation failed; keeping record for retry",
				"txid", string(o.key), "err", err)
			continue
		}
		// Only a consolidation the sidecar actually abandoned had its seals unfinalized and its
		// main-pool fee-input leases still held by this process.
		if released {
			a.releaseOrphanedConsolidationFeeInputs(o.psbt)
			if err := a.store.Delete(consolidationBuiltBucket, o.key); err != nil {
				log.Error("recoverOrphanedConsolidations delete built record failed",
					"txid", string(o.key), "err", err)
				continue
			}
			log.Info("recoverOrphanedConsolidations abandoned a stale built consolidation",
				"txid", string(o.key))
			continue
		}
		// released=false means the sidecar already finalized this consolidation (its input seals
		// are consumed). The built marker was upgraded to the signed PSBT before finalize, so if
		// the finalized tx never reached the broadcast outbox (e.g. the outbox write failed) it can
		// still be recovered here and broadcast instead of being silently lost. The fee inputs
		// stay leased: the finalized tx spends them.
		txid, rawTx, ok := finalizedConsolidationFromMarker(o.psbt)
		if !ok {
			// A legacy/unsigned marker carries no broadcastable transaction; drop it as before.
			if err := a.store.Delete(consolidationBuiltBucket, o.key); err != nil {
				log.Error("recoverOrphanedConsolidations delete stale built record failed",
					"txid", string(o.key), "err", err)
				continue
			}
			log.Info("recoverOrphanedConsolidations removed a stale built consolidation marker",
				"txid", string(o.key))
			continue
		}
		if err := a.store.Put(consolidationPendingBucket, []byte(txid), rawTx); err != nil {
			log.Warn("recoverOrphanedConsolidations persist finalized tx into outbox failed; keeping marker for retry",
				"btcTxid", txid, "err", err)
			continue
		}
		if err := a.store.Delete(consolidationBuiltBucket, o.key); err != nil {
			log.Error("recoverOrphanedConsolidations delete built marker after recovering finalized tx failed",
				"btcTxid", txid, "err", err)
			continue
		}
		log.Info("recoverOrphanedConsolidations recovered a finalized consolidation into the broadcast outbox",
			"btcTxid", txid)
	}
}

// finalizedConsolidationFromMarker extracts the raw transaction from a built marker that was
// upgraded to the finalized signed PSBT before FinalizeConsolidation. It returns ok=false when
// the stored bytes are not a completed PSBT (e.g. an unsigned built marker).
func finalizedConsolidationFromMarker(psbtBytes []byte) (txid string, rawTx []byte, ok bool) {
	p, err := psbt.NewFromRawBytes(bytes.NewReader(psbtBytes), false)
	if err != nil || p.UnsignedTx == nil || !p.IsComplete() {
		return "", nil, false
	}
	tx, err := psbt.Extract(p)
	if err != nil {
		return "", nil, false
	}
	var buf bytes.Buffer
	if err := tx.Serialize(&buf); err != nil {
		return "", nil, false
	}
	return tx.TxHash().String(), buf.Bytes(), true
}

// recoverFinalizedConsolidationFromMarker persists the finalized transaction extracted from the
// persisted signed marker into the broadcast outbox. The marker is deleted only after the outbox
// write succeeds; on failure the marker stays for the next recovery attempt. The caller owns the
// fee-input leases and must keep them held (the finalized tx spends them).
func (a *Adapter) recoverFinalizedConsolidationFromMarker(builtKey, marker []byte, cause error) error {
	txid, rawTx, ok := finalizedConsolidationFromMarker(marker)
	if !ok {
		if cause != nil {
			return fmt.Errorf("%w (signed consolidation marker holds no broadcastable transaction)", cause)
		}
		return fmt.Errorf("consolidation finalized but the signed marker holds no broadcastable transaction")
	}
	if err := a.store.Put(consolidationPendingBucket, []byte(txid), rawTx); err != nil {
		log.Error("consolidation finalized but persisting the recovered tx into the outbox failed; "+
			"keeping the signed marker for retry", "btcTxid", txid, "err", err)
		return fmt.Errorf("persist consolidation broadcast outbox %s: %w (finalize error: %v)", txid, err, cause)
	}
	if derr := a.store.Delete(consolidationBuiltBucket, builtKey); derr != nil {
		log.Error("recovered finalized consolidation but deleting built marker failed",
			"btcTxid", txid, "err", derr)
	}
	if cause != nil {
		return fmt.Errorf("%w (finalized tx %s recovered into the broadcast outbox)", cause, txid)
	}
	return fmt.Errorf("finalized tx %s recovered into the broadcast outbox after an ambiguous finalize", txid)
}

// releaseOrphanedConsolidationFeeInputs releases the main-pool (TSS) fee-input leases held for an
// abandoned consolidation. The built PSBT is parsed for its non-seal inputs matching the TSS
// script; missing or malformed PSBT data is logged and skipped (the lease expires on its own).
func (a *Adapter) releaseOrphanedConsolidationFeeInputs(psbtBytes []byte) {
	if a == nil || a.bridge == nil {
		return
	}
	tssScript := a.resolveTssScript()
	if len(tssScript) == 0 {
		log.Warn("releaseOrphanedConsolidationFeeInputs tss script unavailable; fee input leases not released")
		return
	}
	p, err := psbt.NewFromRawBytes(bytes.NewReader(psbtBytes), false)
	if err != nil {
		log.Warn("releaseOrphanedConsolidationFeeInputs decode built psbt failed; fee input leases not released", "err", err)
		return
	}
	if p.UnsignedTx == nil || len(p.Inputs) != len(p.UnsignedTx.TxIn) {
		log.Warn("releaseOrphanedConsolidationFeeInputs built psbt has inconsistent inputs; fee input leases not released")
		return
	}
	var candidates []*FeeInputCandidate
	for i := range p.Inputs {
		var prevScript []byte
		var value int64
		switch {
		case p.Inputs[i].WitnessUtxo != nil:
			prevScript = p.Inputs[i].WitnessUtxo.PkScript
			value = p.Inputs[i].WitnessUtxo.Value
		case p.Inputs[i].NonWitnessUtxo != nil:
			op := p.UnsignedTx.TxIn[i].PreviousOutPoint
			if int(op.Index) >= len(p.Inputs[i].NonWitnessUtxo.TxOut) {
				log.Warn("releaseOrphanedConsolidationFeeInputs non-witness utxo out of range", "input", i)
				continue
			}
			prevScript = p.Inputs[i].NonWitnessUtxo.TxOut[op.Index].PkScript
			value = p.Inputs[i].NonWitnessUtxo.TxOut[op.Index].Value
		default:
			log.Warn("releaseOrphanedConsolidationFeeInputs input missing utxo", "input", i)
			continue
		}
		if !bytes.Equal(prevScript, tssScript) {
			continue // RGB seal input; only main-pool fee inputs are leased
		}
		candidates = append(candidates, &FeeInputCandidate{
			Outpoint: p.UnsignedTx.TxIn[i].PreviousOutPoint.String(),
			PkScript: append([]byte(nil), prevScript...),
			Amount:   value,
		})
	}
	if len(candidates) == 0 {
		return
	}
	a.bridge.ReleaseWithdrawFeeInputs(candidates)
	log.Info("releaseOrphanedConsolidationFeeInputs released fee inputs of an abandoned consolidation",
		"count", len(candidates))
}

// flushPendingConsolidations 重播已定稿但上次广播失败的合并交易（幂等；成功的删除）。
func (a *Adapter) flushPendingConsolidations() {
	if a == nil || a.bridge == nil || a.store == nil {
		return
	}
	type entry struct{ txid, raw []byte }
	var pending []entry
	if err := a.store.ForEach(consolidationPendingBucket, func(k, v []byte) error {
		pending = append(pending, entry{
			txid: append([]byte(nil), k...),
			raw:  append([]byte(nil), v...),
		})
		return nil
	}); err != nil {
		log.Warn("flushPendingConsolidations read outbox failed", "err", err)
		return
	}
	for _, p := range pending {
		txid := string(p.txid)
		if err := a.bridge.BroadcastRawTx(p.raw, txid); err != nil {
			log.Warn("flushPendingConsolidations broadcast failed; will retry", "btcTxid", txid, "err", err)
			continue
		}
		if err := a.store.Delete(consolidationPendingBucket, p.txid); err != nil {
			log.Error("flushPendingConsolidations delete after broadcast failed", "btcTxid", txid, "err", err)
			continue
		}
		log.Info("flushPendingConsolidations broadcast a previously finalized consolidation", "btcTxid", txid)
	}
}

// ConsolidateResult 一次合并的结果。
type ConsolidateResult struct {
	Txid         string
	InputSeals   []string
	InputCount   int
	TotalAmount  int64
	Fee          uint64
	SealOutpoint string
}

// ConsolidateSignPayload 是合并签名轮次下发给 TSS 组的上下文（协调者的声称值）。
//
// 签名节点不采信 Amount / FeeRate：InputSeals 与 PSBT 输入必须完全一致，手续费按自己的治理
// 上限核对（MaxFeeRate 由签名节点本地填充），金额仅用于本地 seal 索引一致时的交叉核对。
type ConsolidateSignPayload struct {
	InputSeals  []string `json:"inputSeals"`
	AssetSymbol string   `json:"assetSymbol"`
	Amount      int64    `json:"amount"`
	FeeRate     int64    `json:"feeRate"`
	// Consignment 侧车为这次合并构造的 RGB 自转移 consignment。签名节点必须独立跑
	// ValidateConsignment 并把它锚定到 PSBT（收款 seal outpoint = PSBT txid:共享 seal 输出，
	// 关闭的 seal 恰好是 PSBT 的 seal 输入），否则一笔只花 BTC 不更新 RGB 状态的交易会被签字。
	Consignment []byte `json:"consignment,omitempty"`
}

// ConsolidateSignRequest 合并签名请求（协调者 → TSS 组）。
type ConsolidateSignRequest struct {
	ConsolidateSignPayload
	Psbt []byte
}

// ValidateConsolidateRequest 签名节点对一笔合并 PSBT 的核对输入。
type ValidateConsolidateRequest struct {
	Psbt []byte
	// Consignment 侧车构造的 RGB 自转移 consignment；缺失即拒绝（fail-closed）。签名节点用
	// 侧车 ValidateConsignment 校验它，并核对它绑定的就是这笔 PSBT 的输入 seal 与共享 seal 输出。
	Consignment []byte
	// AssetSymbol 协调者声明的资产符号（声称值）。ValidateConsolidatePsbt 用本地 SealIndex
	// 解析出的 seal 输入实际资产符号与之核对，并用实际符号决定治理费率上限。
	AssetSymbol string
	InputSeals  []string
	Amount      int64
	FeeRate     int64
	// MaxFeeRate 本机视图下的治理费率上限（sat/vB）；0 = 跳过上界检查。
	MaxFeeRate int64
}

// Consolidate 编排一次合并：侧车构造 → 本地核对 → TSS 签名 → 侧车定稿 → 广播。
//
// 低于阈值（侧车返回空 psbt）返回 (nil, nil)：对闲时 ticker 而言"没什么可做"不是错误。
// 主池费输入候选的选择与锁定只由 Go 侧 btcwallet 负责；未被侧车使用的候选立即释放。
func (a *Adapter) Consolidate(ctx context.Context, req *ConsolidateRequest) (result *ConsolidateResult, err error) {
	if a == nil {
		return nil, fmt.Errorf("nil adapter")
	}
	a.withdrawMu.Lock()
	defer a.withdrawMu.Unlock()

	if req == nil || req.AssetSymbol == "" {
		return nil, fmt.Errorf("invalid consolidate request")
	}
	if req.MaxInputs < 2 {
		return nil, fmt.Errorf("consolidate maxInputs must be at least 2, got %d", req.MaxInputs)
	}
	if req.MinSeals < 2 {
		req.MinSeals = 2
	}
	sc := a.sidecar.Load()
	if sc == nil {
		return nil, fmt.Errorf("sidecar not started")
	}
	if a.bridge == nil {
		return nil, fmt.Errorf("chain33 bridge not set")
	}
	// Clean up built consolidations left behind by a crash or a failed AbandonConsolidation first,
	// then retry previously finalized consolidations before building a new one: a finalized tx
	// spends seals the sidecar already marked consumed, so it must reach the chain.
	a.recoverOrphanedConsolidations(ctx, sc)
	a.flushPendingConsolidations()
	contract, ok := a.reg.Get(req.AssetSymbol)
	if !ok {
		return nil, fmt.Errorf("asset not registered: %s", req.AssetSymbol)
	}

	feeRate := a.bridge.Rgb20WithdrawFeeRate(req.AssetSymbol)
	if feeRate < 1 {
		feeRate = 1
	}
	maxFeeRate := a.bridge.Rgb20WithdrawMaxFeeRate(req.AssetSymbol)
	if maxFeeRate < 1 {
		maxFeeRate = 1
	}

	// Fail-closed refresh before reserving candidates: a seal the sidecar knows must never be
	// picked as a main-pool fee input (spending it would burn the RGB backing).
	if err := a.RefreshSealStatusesForFeeSelection(); err != nil {
		return nil, fmt.Errorf("refresh seal index before selecting consolidation fee inputs: %w", err)
	}
	candidates, err := a.bridge.ReserveConsolidationFeeInputs(req.AssetSymbol, feeRate, req.MaxInputs)
	if err != nil {
		return nil, fmt.Errorf("reserve consolidation fee inputs: %w", err)
	}
	var keptCandidates []*FeeInputCandidate
	defer func() {
		if err != nil && len(keptCandidates) > 0 {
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

	built, err := sc.BuildConsolidation(ctx, &pb.BuildConsolidationRequest{
		AssetSymbol:        contract.sidecarAssetSymbol(),
		MinSeals:           req.MinSeals,
		MaxInputs:          req.MaxInputs,
		MinConfirmations:   req.MinConfirmations,
		FeeRate:            uint32(feeRate),
		FeeInputCandidates: pbCandidates,
	})
	if err != nil {
		a.bridge.ReleaseWithdrawFeeInputs(candidates)
		return nil, fmt.Errorf("sidecar BuildConsolidation: %w", err)
	}
	if len(built.GetPsbt()) == 0 {
		// Below threshold: nothing was built, release every candidate.
		a.bridge.ReleaseWithdrawFeeInputs(candidates)
		return nil, nil
	}

	builtPsbt := built.GetPsbt()
	builtKey := consolidationBuiltKey(built)
	// Persist the built PSBT before signing: if the coordinator crashes before Finalize or
	// Abandon, the next run finds this record and releases the sidecar seal reservation.
	if perr := a.store.Put(consolidationBuiltBucket, builtKey, builtPsbt); perr != nil {
		log.Error("consolidation built PSBT persist failed; abandoning sidecar reservation",
			"txid", built.GetTxid(), "err", perr)
		if _, aerr := sc.AbandonConsolidation(context.Background(), builtPsbt); aerr != nil {
			log.Error("consolidation built PSBT persist failed and AbandonConsolidation also failed; "+
				"sidecar seal reservation may persist", "txid", built.GetTxid(), "err", aerr)
		}
		a.bridge.ReleaseWithdrawFeeInputs(candidates)
		return nil, fmt.Errorf("persist built consolidation: %w", perr)
	}

	// Any failure after BuildConsolidation leaves a persisted sidecar reservation + pending
	// consolidation; release it explicitly unless finalize succeeded. A successful abandon also
	// clears the built marker so a later restart does not abandon it again. released=false means
	// the sidecar no longer holds a pending entry (already finalized): never delete the signed
	// marker in that case — recover the broadcastable tx from it instead.
	markerPSBT := builtPsbt
	finalized := false
	finalizeResolved := false
	defer func() {
		if err == nil || finalized || finalizeResolved || len(builtPsbt) == 0 {
			return
		}
		released, aerr := sc.AbandonConsolidation(context.Background(), markerPSBT)
		if aerr != nil {
			log.Error("consolidation failed and AbandonConsolidation also failed; keeping marker and fee leases for recovery",
				"txid", built.GetTxid(), "err", aerr)
			// The finalize state is unknown; never release fee inputs that a finalized tx may spend.
			keptCandidates = nil
			return
		}
		if released {
			if derr := a.store.Delete(consolidationBuiltBucket, builtKey); derr != nil {
				log.Error("consolidation abandoned but deleting built marker failed",
					"txid", built.GetTxid(), "err", derr)
			}
			return
		}
		// The sidecar already finalized this consolidation: recover the tx and keep fee leases.
		keptCandidates = nil
		if rerr := a.recoverFinalizedConsolidationFromMarker(builtKey, markerPSBT, err); rerr != nil {
			log.Error("recover finalized consolidation from signed marker failed",
				"txid", built.GetTxid(), "err", rerr)
		}
	}()

	usedCandidate := make(map[string]struct{}, len(built.GetUsedFeeInputs()))
	for _, op := range built.GetUsedFeeInputs() {
		usedCandidate[op] = struct{}{}
	}
	var unusedCandidates []*FeeInputCandidate
	for _, c := range candidates {
		if _, ok := usedCandidate[c.Outpoint]; ok {
			keptCandidates = append(keptCandidates, c)
		} else {
			unusedCandidates = append(unusedCandidates, c)
		}
	}
	a.bridge.ReleaseWithdrawFeeInputs(unusedCandidates)

	if len(built.GetConsignment()) == 0 {
		return nil, fmt.Errorf("sidecar BuildConsolidation returned no RGB consignment")
	}
	payload := ConsolidateSignPayload{
		InputSeals:  append([]string(nil), built.GetInputSeals()...),
		AssetSymbol: req.AssetSymbol,
		Amount:      built.GetTotalAmount(),
		FeeRate:     feeRate,
		Consignment: append([]byte(nil), built.GetConsignment()...),
	}
	if err := a.ValidateConsolidatePsbt(&ValidateConsolidateRequest{
		Psbt:        built.GetPsbt(),
		Consignment: payload.Consignment,
		AssetSymbol: payload.AssetSymbol,
		InputSeals:  payload.InputSeals,
		Amount:      payload.Amount,
		FeeRate:     feeRate,
		MaxFeeRate:  maxFeeRate,
	}); err != nil {
		return nil, fmt.Errorf("validate consolidation: %w", err)
	}

	signed, err := a.bridge.SignConsolidatePsbt(&ConsolidateSignRequest{
		ConsolidateSignPayload: payload,
		Psbt:                   built.GetPsbt(),
	})
	if err != nil {
		return nil, fmt.Errorf("sign consolidation: %w", err)
	}
	// Upgrade the durable built marker to the signed (finalized) PSBT BEFORE finalize: after
	// FinalizeConsolidation the sidecar has consumed the input seals, so if the finalize
	// response cannot be written to the outbox the recovery path must still be able to extract
	// and broadcast the exact signed transaction from this marker. Failure here abandons the
	// build (defer below) and never finalizes.
	if perr := a.store.Put(consolidationBuiltBucket, builtKey, signed); perr != nil {
		return nil, fmt.Errorf("persist signed consolidation psbt: %w", perr)
	}
	markerPSBT = signed
	fin, ferr := sc.FinalizeConsolidation(ctx, &pb.FinalizeConsolidationRequest{PsbtSigned: signed})
	if ferr != nil || fin == nil || len(fin.GetRawTx()) == 0 {
		finalizeResolved = true
		// The RPC failed or returned no transaction: the sidecar may still have finalized the
		// consolidation (response lost / timed out). Resolve the ambiguity by asking the sidecar
		// to abandon the pending entry: released=true proves it was not finalized and frees the
		// reservation; released=false with nil error proves it was already finalized, in which
		// case the signed marker is the only copy of the broadcastable transaction.
		released, aerr := sc.AbandonConsolidation(context.Background(), signed)
		if aerr != nil {
			keptCandidates = nil
			log.Error("consolidation finalize outcome unknown and AbandonConsolidation failed; "+
				"keeping the signed marker for recovery", "txid", built.GetTxid(), "err", aerr)
			if ferr != nil {
				return nil, fmt.Errorf("sidecar FinalizeConsolidation: %w", ferr)
			}
			return nil, fmt.Errorf("sidecar returned an empty consolidation tx")
		}
		if released {
			if derr := a.store.Delete(consolidationBuiltBucket, builtKey); derr != nil {
				log.Error("consolidation finalized failed but abandon released; deleting built marker failed",
					"txid", built.GetTxid(), "err", derr)
			}
			if ferr != nil {
				return nil, fmt.Errorf("sidecar FinalizeConsolidation: %w", ferr)
			}
			return nil, fmt.Errorf("sidecar returned an empty consolidation tx")
		}
		// released == false: the sidecar had already finalized the consolidation. Its input seals
		// are consumed, so recover the transaction from the signed marker into the outbox and keep
		// the fee-input leases.
		keptCandidates = nil
		var cause error
		if ferr != nil {
			cause = fmt.Errorf("sidecar FinalizeConsolidation: %w", ferr)
			log.Warn("consolidation FinalizeConsolidation returned an error but the sidecar already finalized it; recovering the signed marker",
				"txid", built.GetTxid(), "err", ferr)
		} else {
			cause = fmt.Errorf("sidecar returned an empty consolidation tx")
		}
		return nil, a.recoverFinalizedConsolidationFromMarker(builtKey, signed, cause)
	}
	finalized = true
	// Persist before broadcasting: after FinalizeConsolidation the sidecar has consumed the input
	// seals, so a broadcast that never happens must still be retried on a later tick.
	// Outbox first, broadcast second: if the durable record cannot be written we must NOT
	// broadcast (otherwise a node crash could forget an already-finalized tx and the sidecar
	// seals would stay consumed without a relayable transaction). Return the error so the next
	// tick retries; the signed built marker (written before finalize) lets recovery extract the
	// finalized transaction and hand it to the outbox. The used fee candidates stay leased
	// because the finalized tx spends them.
	if err := a.store.Put(consolidationPendingBucket, []byte(fin.GetTxid()), fin.GetRawTx()); err != nil {
		keptCandidates = nil
		log.Error("consolidation finalized but the broadcast outbox write failed; withholding broadcast",
			"btcTxid", fin.GetTxid(), "err", err)
		return nil, fmt.Errorf("persist consolidation broadcast outbox %s: %w", fin.GetTxid(), err)
	}
	// The consolidation is finalized now (not an orphan); clear the built marker after the outbox
	// write so a later restart never abandons a finalized consolidation.
	if derr := a.store.Delete(consolidationBuiltBucket, builtKey); derr != nil {
		log.Error("consolidation finalized but deleting built marker failed",
			"btcTxid", fin.GetTxid(), "err", derr)
	}
	if err := a.bridge.BroadcastRawTx(fin.GetRawTx(), fin.GetTxid()); err != nil {
		// Keep the used candidates leased: the finalized tx spends them, and a later broadcast
		// of that same tx must not race a re-selected candidate.
		keptCandidates = nil
		return nil, fmt.Errorf("broadcast consolidation %s: %w", fin.GetTxid(), err)
	}
	if err := a.store.Delete(consolidationPendingBucket, []byte(fin.GetTxid())); err != nil {
		log.Error("consolidation broadcast but outbox delete failed (will be re-broadcast, idempotent)",
			"btcTxid", fin.GetTxid(), "err", err)
	}

	// Track the consolidated seal locally as pending-mint so the BTC fee pool excludes it before
	// the next sidecar sync reports it. Best-effort: the sidecar ledger is authoritative.
	if fin.SealOutpoint != "" {
		_ = a.seals.Add(&Seal{
			Outpoint:    fin.SealOutpoint,
			AssetSymbol: req.AssetSymbol,
			AssetID:     contract.AssetID,
			Amount:      built.GetTotalAmount(),
			Status:      SealStatusPendingMint,
		})
	}
	a.RecordEvent("seal.consolidated", fin.GetTxid(), map[string]any{
		"asset_symbol":  req.AssetSymbol,
		"input_seals":   payload.InputSeals,
		"input_count":   len(payload.InputSeals),
		"total_amount":  payload.Amount,
		"fee":           built.GetFee(),
		"fee_rate":      feeRate,
		"seal_outpoint": fin.SealOutpoint,
		"btc_txid":      fin.GetTxid(),
	})
	return &ConsolidateResult{
		Txid:         fin.GetTxid(),
		InputSeals:   payload.InputSeals,
		InputCount:   len(payload.InputSeals),
		TotalAmount:  payload.Amount,
		Fee:          built.GetFee(),
		SealOutpoint: fin.SealOutpoint,
	}, nil
}

// normalizeConsolidateAssetSymbol 归一化资产符号以做身份比较：与链上 rgbx 执行器的口径一致
// 忽略大小写（ToUpper），并去掉首尾空白；空结果视为无效符号。
func normalizeConsolidateAssetSymbol(symbol string) string {
	return strings.ToUpper(strings.TrimSpace(symbol))
}

// consolidationScripts 返回合并交叉核对需要的两枚桥控制脚本，缺任一即 fail-closed。
func (a *Adapter) consolidationScripts() (tssScript, poolScript []byte, err error) {
	tssScript = a.resolveTssScript()
	if len(tssScript) == 0 {
		return nil, nil, fmt.Errorf("tss script unavailable for consolidation cross-check")
	}
	if a.bridge == nil {
		return nil, nil, fmt.Errorf("shared seal script unavailable for consolidation cross-check")
	}
	poolScript = a.bridge.RgbSealPoolPkScript()
	if len(poolScript) == 0 {
		return nil, nil, fmt.Errorf("shared seal script unavailable for consolidation cross-check")
	}
	return tssScript, poolScript, nil
}

// inspectConsolidationInputs 校验合并 PSBT 的输入侧（脚本归属、witnessScript、本地 seal 索引
// 与资产一致性），返回 seal 输入 outpoint 集合、输入总额，以及本地 SealIndex 解析出的实际
// 资产符号（已规范化）。任一 seal 不在本地索引、符号为空或 seal 间资产不一致都拒绝。
func (a *Adapter) inspectConsolidationInputs(p *psbt.Packet, tssScript, poolScript []byte) (
	sealInputs []string, totalInput int64, actualSymbol string, err error) {
	sealInputs = make([]string, 0, len(p.Inputs))
	for i := range p.Inputs {
		var prevScript []byte
		var value int64
		switch {
		case p.Inputs[i].WitnessUtxo != nil:
			prevScript = p.Inputs[i].WitnessUtxo.PkScript
			value = p.Inputs[i].WitnessUtxo.Value
		case p.Inputs[i].NonWitnessUtxo != nil:
			op := p.UnsignedTx.TxIn[i].PreviousOutPoint
			if int(op.Index) >= len(p.Inputs[i].NonWitnessUtxo.TxOut) {
				return nil, 0, "", fmt.Errorf("input %d non-witness utxo out of range", i)
			}
			prevScript = p.Inputs[i].NonWitnessUtxo.TxOut[op.Index].PkScript
			value = p.Inputs[i].NonWitnessUtxo.TxOut[op.Index].Value
		default:
			return nil, 0, "", fmt.Errorf("input %d missing witness/non-witness utxo", i)
		}
		totalInput += value
		if bytes.Equal(prevScript, tssScript) {
			continue // main-pool BTC fee input
		}
		outpoint := p.UnsignedTx.TxIn[i].PreviousOutPoint.String()
		if !a.isConsolidationSealScript(prevScript, poolScript) {
			return nil, 0, "", fmt.Errorf("consolidation input %d (%s) is neither a main-pool utxo nor a bridge-controlled "+
				"RGB seal script", i, outpoint)
		}
		if len(p.Inputs[i].WitnessScript) == 0 {
			return nil, 0, "", fmt.Errorf("consolidation input %d is a P2WSH seal but carries no witness script", i)
		}
		seal, ok := a.seals.Get(outpoint)
		if !ok {
			return nil, 0, "", fmt.Errorf("consolidation seal input %d (%s) is not in the local seal index; "+
				"its asset cannot be verified", i, outpoint)
		}
		symbol := normalizeConsolidateAssetSymbol(seal.AssetSymbol)
		if symbol == "" {
			return nil, 0, "", fmt.Errorf("consolidation seal input %d (%s) has no asset symbol in the local seal index",
				i, outpoint)
		}
		if actualSymbol == "" {
			actualSymbol = symbol
		} else if actualSymbol != symbol {
			return nil, 0, "", fmt.Errorf("consolidation seal inputs belong to different assets: %s and %s",
				actualSymbol, symbol)
		}
		sealInputs = append(sealInputs, outpoint)
	}
	if len(sealInputs) < 2 {
		return nil, 0, "", fmt.Errorf("consolidation must spend at least two RGB seals, got %d", len(sealInputs))
	}
	return sealInputs, totalInput, actualSymbol, nil
}

// ResolveConsolidateAssetSymbol 从本地 SealIndex 解析一笔合并 PSBT 全部 RGB seal 输入共同的
// 资产符号（已规范化）。未知 seal、符号为空或 seal 间资产不一致均返回错误。签名节点在查询
// 治理费率上限之前用它确定实际资产，避免用协调者未验证的声称符号抬高上限。
func (a *Adapter) ResolveConsolidateAssetSymbol(psbtBytes []byte) (string, error) {
	if a == nil || len(psbtBytes) == 0 {
		return "", fmt.Errorf("invalid consolidation psbt")
	}
	p, err := psbt.NewFromRawBytes(bytes.NewReader(psbtBytes), false)
	if err != nil {
		return "", fmt.Errorf("decode psbt: %w", err)
	}
	if p.UnsignedTx == nil {
		return "", fmt.Errorf("psbt missing unsigned tx")
	}
	if len(p.Inputs) == 0 || len(p.Inputs) != len(p.UnsignedTx.TxIn) {
		return "", fmt.Errorf("psbt input count mismatch")
	}
	tssScript, poolScript, err := a.consolidationScripts()
	if err != nil {
		return "", err
	}
	_, _, symbol, err := a.inspectConsolidationInputs(p, tssScript, poolScript)
	if err != nil {
		return "", err
	}
	return symbol, nil
}

// ValidateConsolidatePsbt 签名节点对一笔合并 PSBT 的全部判定（不签名、不落盘、不广播）：
//
//  1. 每个输入都是桥控制的脚本：主池 TSS（纯 BTC 费输入）或 RGB seal（已登记的用户 RGB seal
//     脚本 / 共享 seal 脚本）。BTC 充值脚本与任何未登记脚本一律拒绝 —— 花它们会丢 RGB 状态或
//     为不受控的 UTXO 背书。P2WSH 输入必须带 witnessScript（BIP143 scriptCode）。
//  2. PSBT 里的 RGB seal 输入集合必须**恰好**是声明的 InputSeals（不采信"多花了几枚"或
//     "少花了几枚"）；空集合拒绝。
//  3. 输出侧：只有一个非主池/非 OP_RETURN 输出，付给**本节点派生的**共享 seal 脚本，金额不超过
//     dust 上限；其余输出只能是主池脚本（找零）。
//  4. 手续费在 [1 sat/vB, MaxFeeRate] 内（MaxFeeRate 由签名节点本地填充）。
//  5. 本地 seal 索引必须认识每个输入 seal：未知 seal、seal 间资产不一致、或声明的资产符号
//     与本地索引解析出的实际资产符号不一致（规范化后比较；空符号拒绝）一律拒绝；面额合计
//     必须等于声明的 Amount（面额未知的条目跳过合计核对）。
//
// 关于 synced-height 门控：与 ValidateWithdrawPsbt 不同，合并没有需要按区块高度验证的链上
// 证明（无 merkle/确认数/SPV 输入），输入是本地 SealIndex 里已登记的桥自有 seal，构建由侧车
// 基于其自身同步账本完成，因此这里不存在"引用了侧车尚未同步到的高度"的判据，无需
// MinSyncedHeight 字段。
func (a *Adapter) ValidateConsolidatePsbt(req *ValidateConsolidateRequest) error {
	if req == nil || len(req.Psbt) == 0 {
		return fmt.Errorf("invalid consolidation validate request")
	}
	// Fail-closed: without the RGB consignment there is no state transition to validate, and
	// signing the PSBT would burn the input seals without updating RGB state.
	if len(req.Consignment) == 0 {
		return fmt.Errorf("consolidation validation requires the RGB consignment")
	}
	if a == nil || a.sidecar.Load() == nil {
		return fmt.Errorf("sidecar unavailable")
	}
	p, err := psbt.NewFromRawBytes(bytes.NewReader(req.Psbt), false)
	if err != nil {
		return fmt.Errorf("decode psbt: %w", err)
	}
	if p.UnsignedTx == nil {
		return fmt.Errorf("psbt missing unsigned tx")
	}
	if len(p.Inputs) == 0 || len(p.Inputs) != len(p.UnsignedTx.TxIn) {
		return fmt.Errorf("psbt input count mismatch")
	}
	if err := validatePsbtSighashTypes(p); err != nil {
		return fmt.Errorf("consolidate psbt: %w", err)
	}
	tssScript, poolScript, err := a.consolidationScripts()
	if err != nil {
		return err
	}

	// ---- 输入侧 ----
	sealInputs, totalInput, actualSymbol, err := a.inspectConsolidationInputs(p, tssScript, poolScript)
	if err != nil {
		return err
	}
	if !sameOutpointSet(sealInputs, req.InputSeals) {
		return fmt.Errorf("consolidation seal inputs %v do not match the declared set %v", sealInputs, req.InputSeals)
	}
	expectedSymbol := normalizeConsolidateAssetSymbol(req.AssetSymbol)
	if expectedSymbol == "" {
		return fmt.Errorf("consolidation asset symbol is required")
	}
	if expectedSymbol != actualSymbol {
		return fmt.Errorf("consolidation asset symbol %q does not match the local seal asset %q",
			req.AssetSymbol, actualSymbol)
	}

	// ---- 输出侧 ----
	poolOutputs := 0
	poolVout := -1
	var poolValue int64
	var totalOutput int64
	for i, out := range p.UnsignedTx.TxOut {
		totalOutput += out.Value
		if isOpReturnScript(out.PkScript) {
			continue
		}
		if bytes.Equal(out.PkScript, tssScript) {
			continue // BTC change back to the bridge
		}
		if bytes.Equal(out.PkScript, poolScript) {
			poolOutputs++
			poolVout = i
			poolValue = out.Value
			continue
		}
		return fmt.Errorf("consolidation output %d pays %x which is neither the shared seal script nor "+
			"the main pool", i, out.PkScript)
	}
	if poolOutputs != 1 {
		return fmt.Errorf("consolidation must have exactly one shared-seal output, got %d", poolOutputs)
	}
	if poolValue <= 0 {
		return fmt.Errorf("consolidation shared-seal output must carry a positive dust value")
	}
	if poolValue > rgb20RecipientDustCap {
		return fmt.Errorf("consolidation shared-seal output value %d exceeds dust cap %d", poolValue, rgb20RecipientDustCap)
	}

	// ---- 金额（本地视图完整时）----
	if req.Amount <= 0 {
		return fmt.Errorf("consolidation amount must be positive, got %d", req.Amount)
	}
	var sum int64
	for _, op := range sealInputs {
		seal, ok := a.seals.Get(op)
		if !ok {
			return fmt.Errorf("consolidation seal input %s is not in the local seal index", op)
		}
		if seal.Amount <= 0 {
			return fmt.Errorf("consolidation seal input %s has no positive local amount", op)
		}
		sum += seal.Amount
	}
	if sum != req.Amount {
		return fmt.Errorf("consolidation amount %d does not match the local seals total %d", req.Amount, sum)
	}

	// ---- 手续费区间（防费输入被超收/把桥 BTC 烧成手续费）----
	if req.FeeRate < 1 {
		return fmt.Errorf("consolidation fee rate must be at least 1 sat/vB, got %d", req.FeeRate)
	}
	fee := totalInput - totalOutput
	baseSize := int64(p.UnsignedTx.SerializeSize())
	inputs := int64(len(p.UnsignedTx.TxIn))
	feeLowerBound := baseSize + inputs*68
	feeUpperBasis := baseSize + inputs*108
	if fee < feeLowerBound {
		return fmt.Errorf("consolidation effective fee rate below 1 sat/vB: fee=%d floor=%d", fee, feeLowerBound)
	}
	if req.MaxFeeRate > 0 && fee > feeUpperBasis*req.MaxFeeRate {
		return fmt.Errorf("consolidation effective fee rate above governance cap: fee=%d basis=%d cap=%d",
			fee, feeUpperBasis, req.MaxFeeRate)
	}

	// ---- RGB 状态转移（consignment）----
	// 仅核对 BTC 交易形状不够：一笔输入脚本/金额/费率都合法、但没有任何有效 RGB 转移（或
	// consignment 锚在别处）的交易一样能让签名节点签字，广播后输入 seal 被烧掉而 RGB 状态
	// 未更新。必须由侧车校验 consignment 并核对它绑定的正是这笔 PSBT：金额 = 输入 seal 合计、
	// 收款 seal 脚本 = 共享 seal 脚本、关闭的 seal 恰好是 PSBT 的 seal 输入、打开的收款 seal
	// 锚定在 PSBT txid 的共享 seal 输出上。
	expectedAssetID := a.consolidationAssetID(actualSymbol)
	if expectedAssetID == "" {
		return fmt.Errorf("consolidation asset %q has no configured contract id", actualSymbol)
	}
	v, err := a.sidecar.Load().ValidateConsignment(a.ctx, &pb.ValidateConsignmentRequest{
		Consignment:           req.Consignment,
		ExpectedAmount:        req.Amount,
		ExpectedRecipientSeal: poolScript,
		ExpectedClosedSeals:   sealInputs,
	})
	if err != nil {
		return fmt.Errorf("validate consolidation consignment: %w", err)
	}
	if !v.GetValid() {
		return fmt.Errorf("consolidation consignment invalid: %s", v.GetErrorMessage())
	}
	if v.GetAssetId() != expectedAssetID {
		return fmt.Errorf("consolidation consignment asset contract %q does not match asset %q (%s)",
			v.GetAssetId(), actualSymbol, expectedAssetID)
	}
	if !bytes.Equal(v.GetRecipientSealScript(), poolScript) {
		return fmt.Errorf("consolidation consignment recipient seal script %x does not match the shared seal script %x",
			v.GetRecipientSealScript(), poolScript)
	}
	anchor := p.UnsignedTx.TxHash().String()
	expectedSealOutpoint := fmt.Sprintf("%s:%d", anchor, poolVout)
	if v.GetRecipientSeal() != expectedSealOutpoint {
		return fmt.Errorf("consolidation consignment anchor seal %q does not match the psbt output %q",
			v.GetRecipientSeal(), expectedSealOutpoint)
	}
	if v.GetAmount() != req.Amount {
		return fmt.Errorf("consolidation consignment amount %d does not match the declared amount %d",
			v.GetAmount(), req.Amount)
	}
	closedSet := make(map[string]struct{}, len(v.GetClosedSeals()))
	for _, cs := range v.GetClosedSeals() {
		closedSet[strings.ToLower(strings.TrimSpace(cs))] = struct{}{}
	}
	for _, op := range sealInputs {
		if _, ok := closedSet[strings.ToLower(strings.TrimSpace(op))]; !ok {
			return fmt.Errorf("consolidation seal input %s is not closed by the consignment", op)
		}
	}
	for _, seal := range v.GetOpenedSeals() {
		if aid := seal.GetAssetId(); aid != "" && aid != expectedAssetID {
			return fmt.Errorf("consolidation opened seal %s belongs to asset contract %q, expected %q",
				seal.GetOutpoint(), aid, expectedAssetID)
		}
	}
	return nil
}

// consolidationAssetID 按规范化符号查本节点注册的合约 id（规范化比较避免大小写差异绕过）。
func (a *Adapter) consolidationAssetID(symbol string) string {
	if a == nil || a.reg == nil {
		return ""
	}
	if c, ok := a.reg.Get(symbol); ok {
		return c.AssetID
	}
	for _, s := range a.reg.Symbols() {
		if normalizeConsolidateAssetSymbol(s) == symbol {
			if c, ok := a.reg.Get(s); ok {
				return c.AssetID
			}
		}
	}
	return ""
}

// isConsolidationSealScript 判断输入脚本是否是桥控制的 RGB seal：
// 共享 seal 脚本，或已登记的每用户 RGB seal 脚本（kind=1）。BTC 充值脚本（kind=0）明确排除。
func (a *Adapter) isConsolidationSealScript(script, poolScript []byte) bool {
	if bytes.Equal(script, poolScript) {
		return true
	}
	if _, ok := a.resolveUserDepositScript(script); !ok {
		return false
	}
	if _, ok := a.resolveBtcDepositScript(script); ok {
		return false
	}
	return true
}

// sameOutpointSet 比较两个 outpoint 集合（忽略顺序/重复；空集合也算相同，由调用方另行拒绝）。
func sameOutpointSet(a, b []string) bool {
	norm := func(in []string) []string {
		seen := make(map[string]struct{}, len(in))
		out := make([]string, 0, len(in))
		for _, s := range in {
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			if _, ok := seen[s]; ok {
				continue
			}
			seen[s] = struct{}{}
			out = append(out, s)
		}
		sort.Strings(out)
		return out
	}
	na, nb := norm(a), norm(b)
	if len(na) != len(nb) {
		return false
	}
	for i := range na {
		if na[i] != nb[i] {
			return false
		}
	}
	return true
}
