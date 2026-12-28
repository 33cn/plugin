package executor

import (
	"errors"
	"sort"

	"github.com/33cn/chain33/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/golang/protobuf/proto"
)

/*
 * Threshold-key generations.
 *
 * Each cross-chain asset keeps an append-only list of threshold-key generations. The base
 * generation lives in the top-level CrossChainInfo fields written by the initial CommitDKG;
 * its number is CrossChainInfo.generation (0 for BTC/bootstrap, or the latest recorded BTC
 * generation when a new non-BTC symbol is onboarded). Additional generations live in
 * CrossChainInfo.generations and are appended by an approved thresholdRotationApprove. A
 * generation is immutable once recorded.
 *
 * The effective generation at a confirmed block height H is the highest generation whose
 * activationHeight <= H. Every node computes it from consensus state alone, so queries and
 * validation agree deterministically.
 *
 * Retirement rule (fail-closed): once a successor generation exists, generation N stops
 * accepting new deposit claims at retireHeight = activationHeight(N+1) +
 * generationTransitionBlocks. Before that height it is still recognised (transition window),
 * after it claims are rejected with ErrDepositGenerationRetired. Registration always binds
 * the current generation; old generations keep their registration records for lookup.
 */

const (
	// generationTransitionBlocks is the transition window after the next generation activates
	// during which deposits to the previous generation's addresses are still recognised.
	// At the assumed 6s block interval this is 24 hours.
	generationTransitionBlocks = int64(14400)

	// thresholdRotationTimelockBlocks is the minimum delay between a rotation apply / approval
	// and its activation height (same 24h as bridgeConfigTimelockBlocks).
	thresholdRotationTimelockBlocks = bridgeConfigTimelockBlocks
)

// baseCrossChainGeneration returns the base generation from the top-level CrossChainInfo
// fields. Its number is stored in CrossChainInfo.generation.
func baseCrossChainGeneration(info *rtypes.CrossChainInfo) *rtypes.CrossChainGeneration {
	return &rtypes.CrossChainGeneration{
		Generation:              info.GetGeneration(),
		TssAddress:              info.GetTssAddress(),
		PkScript:                info.GetPkScript(),
		Pubkey:                  info.GetPubkey(),
		ActivationHeight:        info.GetActivationHeight(),
		BtcDepositScriptVersion: info.GetBtcDepositScriptVersion(),
		RgbSealScriptVersion:    info.GetRgbSealScriptVersion(),
	}
}

// allCrossChainGenerations returns the base generation plus every recorded additional
// generation, sorted by generation number. The returned records are copies.
func allCrossChainGenerations(info *rtypes.CrossChainInfo) []*rtypes.CrossChainGeneration {
	out := make([]*rtypes.CrossChainGeneration, 0, 1+len(info.GetGenerations()))
	out = append(out, baseCrossChainGeneration(info))
	for _, gen := range info.GetGenerations() {
		if gen == nil {
			continue
		}
		out = append(out, proto.Clone(gen).(*rtypes.CrossChainGeneration))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].GetGeneration() < out[j].GetGeneration() })
	return out
}

// maxCrossChainGeneration returns the highest recorded generation number (0 when only the
// base generation exists).
func maxCrossChainGeneration(info *rtypes.CrossChainInfo) uint64 {
	var max uint64
	for _, gen := range allCrossChainGenerations(info) {
		if gen.GetGeneration() > max {
			max = gen.GetGeneration()
		}
	}
	return max
}

// nextCrossChainGeneration returns the only generation number a new rotation may use.
func nextCrossChainGeneration(info *rtypes.CrossChainInfo) uint64 {
	return maxCrossChainGeneration(info) + 1
}

// generationByNumber returns the generation record with the requested number.
func generationByNumber(info *rtypes.CrossChainInfo, generation uint64) (*rtypes.CrossChainGeneration, bool) {
	for _, gen := range allCrossChainGenerations(info) {
		if gen.GetGeneration() == generation {
			return gen, true
		}
	}
	return nil, false
}

// retireHeight returns the height at which generation N stops being accepted, or 0 when it
// is the latest recorded generation. The successor is the smallest generation number
// greater than N.
func retireHeight(info *rtypes.CrossChainInfo, generation uint64) int64 {
	var next *rtypes.CrossChainGeneration
	for _, gen := range allCrossChainGenerations(info) {
		if gen.GetGeneration() <= generation {
			continue
		}
		if next == nil || gen.GetGeneration() < next.GetGeneration() {
			next = gen
		}
	}
	if next == nil {
		return 0
	}
	return next.GetActivationHeight() + generationTransitionBlocks
}

// selectGenerationAt returns the effective generation at the given block height: the highest
// generation whose activationHeight <= height.
func selectGenerationAt(info *rtypes.CrossChainInfo, height int64) (*rtypes.CrossChainGeneration, error) {
	var selected *rtypes.CrossChainGeneration
	for _, gen := range allCrossChainGenerations(info) {
		if gen.GetActivationHeight() <= height {
			if selected == nil || gen.GetGeneration() > selected.GetGeneration() {
				selected = gen
			}
		}
	}
	if selected == nil {
		return nil, ErrNoActiveCrossChainGeneration
	}
	return selected, nil
}

// activeGenerationsAt returns generations that are usable at height: activated and not yet
// retired. They are returned in ascending generation order.
func activeGenerationsAt(info *rtypes.CrossChainInfo, height int64) []*rtypes.CrossChainGeneration {
	var out []*rtypes.CrossChainGeneration
	for _, gen := range allCrossChainGenerations(info) {
		if gen.GetActivationHeight() > height {
			continue
		}
		rh := retireHeight(info, gen.GetGeneration())
		if rh > 0 && height >= rh {
			continue
		}
		out = append(out, gen)
	}
	return out
}

// isGenerationRetired reports whether generation is past its retirement height at height.
func isGenerationRetired(info *rtypes.CrossChainInfo, generation uint64, height int64) bool {
	rh := retireHeight(info, generation)
	return rh > 0 && height >= rh
}

// effectiveCrossChainInfo overlays the effective generation's key material onto the
// symbol-level metadata. The stored record (base generation at top level plus generations
// list) is never mutated.
//
// Script versions are asset-level shared fields (CrossChainInfo top level), not per-generation
// facts: RGB20 seal versions are backfilled by crossChainAssetMeta after CommitDKG and may be
// written after a rotation was approved. Reading the audit snapshot stored on the generation
// would pin an old generation to 0 forever, so the top-level value is authoritative.
func effectiveCrossChainInfo(info *rtypes.CrossChainInfo, height int64) (*rtypes.CrossChainInfo, error) {
	gen, err := selectGenerationAt(info, height)
	if err != nil {
		return nil, err
	}
	out := proto.Clone(info).(*rtypes.CrossChainInfo)
	out.Generation = gen.GetGeneration()
	out.ActivationHeight = gen.GetActivationHeight()
	out.TssAddress = gen.GetTssAddress()
	out.PkScript = append([]byte(nil), gen.GetPkScript()...)
	out.Pubkey = append([]byte(nil), gen.GetPubkey()...)
	return out, nil
}

// readCrossChainInfoRaw reads the stored record without applying generation selection.
func (r *rgbx) readCrossChainInfoRaw(symbol string) (*rtypes.CrossChainInfo, error) {
	if symbol == "" {
		symbol = rtypes.BTCSymbol
	}
	info := &rtypes.CrossChainInfo{}
	_, value, err := readSymbolRecord(r.GetStateDB(), formatCrossChainInfoKey, symbol)
	if err != nil {
		return info, err
	}
	if err = types.Decode(value, info); err != nil {
		return info, err
	}
	return info, nil
}

// crossChainGenerationQueryItem builds the public status view of one generation at height.
func crossChainGenerationQueryItem(info *rtypes.CrossChainInfo, gen *rtypes.CrossChainGeneration, height int64) *rtypes.CrossChainGenerationInfo {
	rh := retireHeight(info, gen.GetGeneration())
	status := "active"
	switch {
	case gen.GetActivationHeight() > height:
		status = "pending"
	case rh > 0 && height >= rh:
		status = "retired"
	}
	return &rtypes.CrossChainGenerationInfo{
		Generation:              gen.GetGeneration(),
		TssAddress:              gen.GetTssAddress(),
		PkScript:                append([]byte(nil), gen.GetPkScript()...),
		Pubkey:                  append([]byte(nil), gen.GetPubkey()...),
		ActivationHeight:        gen.GetActivationHeight(),
		RetireHeight:            rh,
		BtcDepositScriptVersion: gen.GetBtcDepositScriptVersion(),
		RgbSealScriptVersion:    gen.GetRgbSealScriptVersion(),
		Status:                  status,
	}
}

// formatDepositScriptGenerationKey stores the immutable registration of (generation, userID).
func formatDepositScriptGenerationKey(generation uint64, userID string) []byte {
	return []byte(depositScriptKeyPrefix + "gen-" + itoaUint64(generation) + "-" + userID)
}

// itoaUint64 is a small dependency-free decimal formatter.
func itoaUint64(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

// isNotFound reports whether err means the key is absent.
func isNotFound(err error) bool {
	return errors.Is(err, types.ErrNotFound)
}

// verifyThresholdSigForAsset accepts an RGB20 threshold signature made by any generation that
// is still usable at the current height (active or inside its transition window). Unknown
// symbol / no usable generation fails closed.
func (r *rgbx) verifyThresholdSigForAsset(symbol string, deposit *rtypes.DepositAsset) error {
	raw, err := r.readCrossChainInfoRaw(symbol)
	if err != nil {
		elog.Error("verifyThresholdSigForAsset read asset", "symbol", symbol, "err", err)
		return ErrGetCrossChainInfo
	}
	generations := activeGenerationsAt(raw, r.GetHeight())
	if len(generations) == 0 {
		elog.Error("verifyThresholdSigForAsset no usable generation", "symbol", symbol, "height", r.GetHeight())
		return ErrNoActiveCrossChainGeneration
	}
	var lastErr error
	for _, gen := range generations {
		if err = verifyThresholdSig(gen.GetPubkey(), deposit); err == nil {
			return nil
		}
		lastErr = err
	}
	return lastErr
}

// unlockPubkeyForWithdraw returns the group pubkey of the generation that locked the
// withdrawal, so an unlock signed by an older generation's key still verifies after a rotation.
func (r *rgbx) unlockPubkeyForWithdraw(withdraw *rtypes.WithdrawAsset) ([]byte, error) {
	raw, err := r.readCrossChainInfoRaw(withdraw.GetAssetSymbol())
	if err != nil {
		elog.Error("unlockPubkeyForWithdraw read asset", "symbol", withdraw.GetAssetSymbol(), "err", err)
		return nil, ErrGetCrossChainInfo
	}
	gen, ok := generationByNumber(raw, withdraw.GetGeneration())
	if !ok {
		elog.Error("unlockPubkeyForWithdraw generation not found", "symbol", withdraw.GetAssetSymbol(),
			"generation", withdraw.GetGeneration())
		return nil, ErrInvalidCrossChainInfo
	}
	return gen.GetPubkey(), nil
}

// isOwnDepositScriptForAnyGeneration reports whether destScript is any recorded generation's
// deposit script for fromAddr (used by the withdraw self-deposit guard across a rotation).
//
// Every recorded generation is checked, including pending and retired ones: a pending
// generation's address can be derived before activation, and accepting it as a withdrawal
// target would let the attacker register that address after activation and claim the very same
// BTC payment back into the bridge (self-deposit loop). Retired generations are checked for the
// same reason (an accepted withdrawal could still be in flight during the transition window).
//
// Quorum-confirmed rotation applies that have not been approved yet are checked too: their
// payload (including the next generation's pubkey) is public, so the future deposit address can
// already be derived and targeted before the generation appears in CrossChainInfo.
func (r *rgbx) isOwnDepositScriptForAnyGeneration(symbol, fromAddr string, destScript []byte) (bool, error) {
	raw, err := r.readCrossChainInfoRaw(symbol)
	if err != nil {
		return false, ErrGetCrossChainInfo
	}
	for _, gen := range allCrossChainGenerations(raw) {
		pub, perr := rtypes.ParseDepositTssPubKey(gen.GetPubkey())
		if perr != nil {
			elog.Error("isOwnDepositScriptForAnyGeneration invalid pubkey", "symbol", symbol,
				"generation", gen.GetGeneration(), "err", perr)
			return false, ErrInvalidCrossChainInfo
		}
		if rtypes.IsDepositPkScript(destScript, fromAddr, pub) {
			return true, nil
		}
	}
	pendingIndex, err := readThresholdRotationPendingIndex(r.GetStateDB(), symbol)
	if err != nil {
		elog.Error("isOwnDepositScriptForAnyGeneration pending index", "symbol", symbol, "err", err)
		return false, ErrInvalidCrossChainInfo
	}
	for _, id := range pendingIndex.ApplyIDs {
		record, rerr := r.loadThresholdRotationRecord(id)
		if rerr != nil {
			elog.Error("isOwnDepositScriptForAnyGeneration pending apply", "symbol", symbol,
				"applyId", id, "err", rerr)
			return false, ErrInvalidCrossChainInfo
		}
		if record.Status != thresholdRotationStatusPending {
			continue
		}
		apply := &rtypes.ThresholdRotationApply{}
		if derr := types.Decode(record.Snapshot, apply); derr != nil {
			elog.Error("isOwnDepositScriptForAnyGeneration decode pending apply", "symbol", symbol,
				"applyId", id, "err", derr)
			return false, ErrInvalidCrossChainInfo
		}
		applySymbol, cerr := r.canonicalCrossChainSymbol(apply.GetAssetSymbol())
		if cerr != nil || formatSymbol(applySymbol) != formatSymbol(symbol) {
			elog.Error("isOwnDepositScriptForAnyGeneration pending apply symbol mismatch", "symbol", symbol,
				"applyId", id, "applySymbol", apply.GetAssetSymbol(), "err", cerr)
			return false, ErrInvalidCrossChainInfo
		}
		pub, perr := rtypes.ParseDepositTssPubKey(apply.GetPubkey())
		if perr != nil {
			elog.Error("isOwnDepositScriptForAnyGeneration invalid pending pubkey", "symbol", symbol,
				"applyId", id, "err", perr)
			return false, ErrInvalidCrossChainInfo
		}
		if rtypes.IsDepositPkScript(destScript, fromAddr, pub) {
			return true, nil
		}
	}
	return false, nil
}
