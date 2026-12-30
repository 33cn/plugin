package neutrino

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"sort"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

/*
 * Multi-generation RGB seal resolution.
 *
 * The chain accepts an RGB20 deposit seal derived from any BTC generation that is active at
 * the execution height (activated and not yet retired, see executor.activeGenerationsAt). The
 * bridge must therefore recognise the same window: inside the rotation transition the chain
 * still accepts an older generation's seal, so the bridge has to validate and sign it instead
 * of rejecting it against the current generation. Retired and not-yet-activated generations
 * stay excluded; the chain remains the authority for the window check.
 */

// rgbSealGenerationCandidate is one on-chain-active generation's RGB seal derivation for a user.
// Material is nil when the local keyring has no share for that generation; such a candidate is
// still valid for validation (the chain accepts it), but signing fails closed with a clear error.
type rgbSealGenerationCandidate struct {
	Generation uint64
	Script     []byte
	Material   *generationKeyMaterial
}

// activeRgbSealCandidates derives the user's per-generation RGB seal script for every BTC
// generation reported active by the chain (including generations inside the rotation transition
// window). The effective generation (highest active generation) comes first. Pending and retired
// generations are excluded; any malformed active generation record fails closed.
func (n *neutrinoClient) activeRgbSealCandidates(userID string) ([]rgbSealGenerationCandidate, error) {
	if err := validateDepositUserID(userID); err != nil {
		return nil, err
	}
	gens, err := n.queryChainGenerations(rtypes.BTCSymbol)
	if err != nil {
		return nil, fmt.Errorf("query on-chain btc generations: %w", err)
	}
	var out []rgbSealGenerationCandidate
	seen := make(map[string]bool)
	for _, item := range gens {
		if item.GetStatus() != "active" {
			continue
		}
		pub, perr := rtypes.ParseDepositTssPubKey(item.GetPubkey())
		if perr != nil {
			return nil, fmt.Errorf("on-chain btc generation %d has invalid tss pubkey: %w",
				item.GetGeneration(), perr)
		}
		script, derr := rtypes.DeriveRgbSealPkScript(userID, pub)
		if derr != nil {
			return nil, fmt.Errorf("derive rgb seal script for generation %d: %w", item.GetGeneration(), derr)
		}
		key := hex.EncodeToString(script)
		if seen[key] {
			continue
		}
		seen[key] = true
		cand := rgbSealGenerationCandidate{Generation: item.GetGeneration(), Script: script}
		if mat := n.depositTssMaterialForGeneration(item.GetGeneration()); mat != nil &&
			bytes.Equal(mat.pubBytes(), item.GetPubkey()) {
			cand.Material = mat
		}
		out = append(out, cand)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no active on-chain btc generation (rgb seal derivation window is empty)")
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Generation > out[j].Generation })
	return out, nil
}

// RgbSealPkScripts implements rgb20.Chain33Bridge: it returns the per-user RGB seal pkScripts
// that derive from every BTC generation currently active on chain. The effective/current
// generation comes first; historical generations inside the transition window follow.
//
// Pure derivation, no watch-set mutation. ResolveDepositSealScript/ValidateDepositConsignment
// use this list so a consignment bound to an older generation's seal stays mintable while the
// chain accepts it; retired and not-yet-activated generations are not returned.
func (n *neutrinoClient) RgbSealPkScripts(userID string) ([][]byte, error) {
	cands, err := n.activeRgbSealCandidates(userID)
	if err != nil {
		return nil, err
	}
	out := make([][]byte, 0, len(cands))
	for _, c := range cands {
		out = append(out, c.Script)
	}
	return out, nil
}

// rgbSealSignGeneration maps a deposit's (userID, sealScript) to the active on-chain generation
// whose key material must sign it. It fails closed when the seal matches no active generation
// (unknown / retired / pending) or when the local keyring lacks that generation's share.
func (n *neutrinoClient) rgbSealSignGeneration(userID string, sealScript []byte) (uint64, *generationKeyMaterial, error) {
	if len(sealScript) == 0 {
		return 0, nil, fmt.Errorf("empty rgb seal script")
	}
	cands, err := n.activeRgbSealCandidates(userID)
	if err != nil {
		return 0, nil, err
	}
	for _, c := range cands {
		if !bytes.Equal(c.Script, sealScript) {
			continue
		}
		if c.Material == nil {
			return 0, nil, fmt.Errorf("local tss key material for rgb seal generation %d is unavailable; "+
				"cannot sign a deposit bound to this generation", c.Generation)
		}
		return c.Generation, c.Material, nil
	}
	return 0, nil, fmt.Errorf("rgb seal script %x matches no active on-chain generation for %s",
		sealScript, userID)
}
