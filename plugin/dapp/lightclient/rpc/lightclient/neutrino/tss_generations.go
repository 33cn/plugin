package neutrino

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/33cn/chain33/system/crypto/tss"
	"github.com/33cn/chain33/system/crypto/tss/cggmp"
	"github.com/33cn/chain33/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcwallet/walletdb"
)

/*
 * Multi-generation TSS keyring.
 *
 * A node may hold DKG/refresh material for several threshold-key generations (see
 * docs/rgbx-bridge/07-门限换代与迁移.md). The legacy keys (`cggmp-dkg-result` /
 * `cggmp-refresh-result`) stay as the mirror of the active generation so the offline backup
 * tool and single-generation deployments remain readable. Additional generations are stored
 * under `cggmp-dkg-result-gen-<N>` / `cggmp-refresh-result-gen-<N>` with an index record
 * `cggmp-keyring-generations`.
 *
 * Routing rules:
 *   - a BTC withdrawal/unlock uses the generation recorded on its chain33 PendingTx;
 *   - a PSBT input selects the generation from its own script (witnessScript's embedded
 *     <tssPub> for P2WSH user/seal scripts, or the P2WPKH pool script for fee inputs);
 *   - RGB20 deposit invoices are issued on the current active generation, while a deposit's
 *     signing generation is selected from the generation that derives its (active-window) RGB
 *     seal script (see rgb_seal_generations.go); unknown/retired seals fail closed.
 */

const (
	keyringIndexKey        = "cggmp-keyring-generations"
	dkgResultGenPrefix     = "cggmp-dkg-result-gen-"
	refreshResultGenPrefix = "cggmp-refresh-result-gen-"
	// rotationApplyRetryInterval is how often a failed thresholdRotationApply submission is
	// retried in the background.
	rotationApplyRetryInterval = time.Minute
)

// errRotationActivationNotConfigured means the node is not configured to submit rotation
// applies automatically (tss.rotationActivationHeight == 0); retrying cannot fix it.
var errRotationActivationNotConfigured = errors.New("rotation activation height not configured")

func dkgResultGenKey(gen uint64) string     { return fmt.Sprintf("%s%d", dkgResultGenPrefix, gen) }
func refreshResultGenKey(gen uint64) string { return fmt.Sprintf("%s%d", refreshResultGenPrefix, gen) }

// generationKeyMaterial is one generation's local key material.
type generationKeyMaterial struct {
	Generation uint64
	DKG        *cggmp.DKGResult
	Refresh    *cggmp.RefreshResult
	PublicKey  *btcec.PublicKey
	Address    btcutil.Address
	PkScript   []byte
}

func (m *generationKeyMaterial) pubBytes() []byte {
	if m == nil || m.PublicKey == nil {
		return nil
	}
	return m.PublicKey.SerializeCompressed()
}

func (m *generationKeyMaterial) readyForSign() bool {
	return m != nil && m.DKG != nil && m.Refresh != nil && m.PublicKey != nil
}

// buildGenerationMaterial derives the public key/address/script for one generation.
func (t *tssService) buildGenerationMaterial(gen uint64, dkg *cggmp.DKGResult, refresh *cggmp.RefreshResult) (*generationKeyMaterial, error) {
	if dkg == nil {
		return nil, fmt.Errorf("generation %d: nil dkg result", gen)
	}
	pub, err := groupPubKeyFromDKG(dkg)
	if err != nil {
		return nil, fmt.Errorf("generation %d: group pubkey: %w", gen, err)
	}
	params := &t.client.neutrinoCfg.ChainParams
	addr, err := btcutil.NewAddressWitnessPubKeyHash(btcutil.Hash160(pub.SerializeCompressed()), params)
	if err != nil {
		return nil, fmt.Errorf("generation %d: p2wpkh address: %w", gen, err)
	}
	pkScript, err := txscript.PayToAddrScript(addr)
	if err != nil {
		return nil, fmt.Errorf("generation %d: p2wpkh script: %w", gen, err)
	}
	return &generationKeyMaterial{
		Generation: gen,
		DKG:        dkg,
		Refresh:    refresh,
		PublicKey:  pub,
		Address:    addr,
		PkScript:   pkScript,
	}, nil
}

func (t *tssService) ensureMaterialMaps() {
	if t.materialsByGen == nil {
		t.materialsByGen = make(map[uint64]*generationKeyMaterial)
	}
	if t.materialsByPub == nil {
		t.materialsByPub = make(map[string]*generationKeyMaterial)
	}
}

func (t *tssService) registerMaterial(m *generationKeyMaterial) {
	if m == nil || m.PublicKey == nil {
		return
	}
	t.ensureMaterialMaps()
	t.materialsByGen[m.Generation] = m
	t.materialsByPub[hex.EncodeToString(m.pubBytes())] = m
}

// readKeyringIndex reads the list of additionally stored generations.
func (t *tssService) readKeyringIndex() []uint64 {
	raw, err := t.readTssRecord(keyringIndexKey)
	if err != nil {
		return nil
	}
	var gens []uint64
	if err := json.Unmarshal(raw, &gens); err != nil {
		return nil
	}
	return gens
}

// loadStoredMaterials reads the legacy primary keys and every keyring generation.
func (t *tssService) loadStoredMaterials() ([]*generationKeyMaterial, error) {
	var out []*generationKeyMaterial
	byPub := make(map[string]*generationKeyMaterial)

	// legacy primary record (generation 0 unless overwritten by an annotated entry with the
	// same public key)
	if raw, err := t.readTssRecord(dkgResultKey); err == nil {
		var dkg cggmp.DKGResult
		if err := json.Unmarshal(raw, &dkg); err != nil {
			return nil, fmt.Errorf("decode local cggmp dkg result: %w", err)
		}
		var refresh *cggmp.RefreshResult
		if rawRef, rerr := t.readTssRecord(refreshResultKey); rerr == nil {
			var rec refreshRecord
			if json.Unmarshal(rawRef, &rec) == nil && rec.Result != nil &&
				rec.DkgRid == hex.EncodeToString(dkg.Rid) {
				refresh = rec.Result
			}
		}
		mat, err := t.buildGenerationMaterial(0, &dkg, refresh)
		if err != nil {
			return nil, err
		}
		byPub[hex.EncodeToString(mat.pubBytes())] = mat
	}
	for _, gen := range t.readKeyringIndex() {
		raw, err := t.readTssRecord(dkgResultGenKey(gen))
		if err != nil {
			continue
		}
		var dkg cggmp.DKGResult
		if err := json.Unmarshal(raw, &dkg); err != nil {
			return nil, fmt.Errorf("decode local cggmp dkg result (generation %d): %w", gen, err)
		}
		var refresh *cggmp.RefreshResult
		if rawRef, rerr := t.readTssRecord(refreshResultGenKey(gen)); rerr == nil {
			var rec refreshRecord
			if json.Unmarshal(rawRef, &rec) == nil && rec.Result != nil &&
				rec.DkgRid == hex.EncodeToString(dkg.Rid) {
				refresh = rec.Result
			}
		}
		mat, err := t.buildGenerationMaterial(gen, &dkg, refresh)
		if err != nil {
			return nil, err
		}
		byPub[hex.EncodeToString(mat.pubBytes())] = mat
	}
	for _, m := range byPub {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Generation < out[j].Generation })
	return out, nil
}

// persistGenerationMaterial stores one generation (per-generation keys + index) and mirrors
// the active material into the legacy keys used by the backup tool.
func (t *tssService) persistGenerationMaterial(m *generationKeyMaterial) error {
	if m == nil || m.DKG == nil {
		return fmt.Errorf("nil key material")
	}
	ensureIndex := func(gen uint64) error {
		gens := t.readKeyringIndex()
		for _, g := range gens {
			if g == gen {
				return nil
			}
		}
		gens = append(gens, gen)
		sort.Slice(gens, func(i, j int) bool { return gens[i] < gens[j] })
		raw, err := json.Marshal(gens)
		if err != nil {
			return err
		}
		return t.writeTssRecord(keyringIndexKey, raw)
	}
	if err := ensureIndex(m.Generation); err != nil {
		return err
	}
	dkgRaw, err := json.Marshal(m.DKG)
	if err != nil {
		return err
	}
	if err := t.writeTssRecord(dkgResultGenKey(m.Generation), dkgRaw); err != nil {
		return err
	}
	if m.Refresh != nil {
		refRaw, err := json.Marshal(&refreshRecord{DkgRid: hex.EncodeToString(m.DKG.Rid), Result: m.Refresh})
		if err != nil {
			return err
		}
		if err := t.writeTssRecord(refreshResultGenKey(m.Generation), refRaw); err != nil {
			return err
		}
	}
	return nil
}

// mirrorMaterialAsLegacy writes m into the legacy keys (offline tool / single-gen readers).
func (t *tssService) mirrorMaterialAsLegacy(m *generationKeyMaterial) {
	if m == nil || m.DKG == nil {
		return
	}
	dkgRaw, err := json.Marshal(m.DKG)
	if err != nil {
		log.Error("mirrorMaterialAsLegacy marshal dkg", "err", err)
		return
	}
	if err := t.writeTssRecord(dkgResultKey, dkgRaw); err != nil {
		log.Error("mirrorMaterialAsLegacy write dkg", "err", err)
	}
	if m.Refresh != nil {
		refRaw, err := json.Marshal(&refreshRecord{DkgRid: hex.EncodeToString(m.DKG.Rid), Result: m.Refresh})
		if err != nil {
			return
		}
		if err := t.writeTssRecord(refreshResultKey, refRaw); err != nil {
			log.Error("mirrorMaterialAsLegacy write refresh", "err", err)
		}
	}
}

// setActiveMaterial points the legacy single-generation fields at m.
func (t *tssService) setActiveMaterial(m *generationKeyMaterial) {
	if m == nil {
		return
	}
	t.dkgResult = m.DKG
	t.refreshResult = m.Refresh
	t.tssPublicKey = m.PublicKey
	t.tssAddress = m.Address
	t.pkScript = m.PkScript
	t.currentGen = m.Generation
}

// activeGeneration returns the generation number of the active key material.
func (t *tssService) activeGeneration() uint64 {
	if t == nil {
		return 0
	}
	if m := t.activeMaterial(); m != nil {
		return m.Generation
	}
	return t.currentGen
}

// validateSignersAnyGeneration accepts a signer list if it is a valid combination for at least
// one locally held generation (old-generation withdrawals/sweeps sign with that generation's
// Birkhoff table). Falls back to the legacy single-generation Bks when no material is loaded.
func (t *tssService) validateSignersAnyGeneration(signers []string) error {
	var lastErr error
	found := false
	for _, m := range t.allGenerationMaterials() {
		if m.DKG == nil || len(m.DKG.Bks) == 0 {
			continue
		}
		found = true
		if err := validateSignerCombination(signers, m.DKG.Bks, t.cfg.Threshold); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	if !found {
		return validateSignerCombination(signers, t.dkgBks(), t.cfg.Threshold)
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no loaded generation has birkhoff parameters")
	}
	return lastErr
}

// pickSignersForGeneration selects exactly threshold signers from the given connected peers
// using the target generation's Birkhoff table. A returning error means no valid combination
// can be formed with this peer set.
func (t *tssService) pickSignersForGeneration(generation uint64, connected []string) ([]string, error) {
	mat := t.materialForGeneration(generation)
	if mat == nil || mat.DKG == nil || len(mat.DKG.Bks) == 0 {
		return nil, fmt.Errorf("no usable birkhoff parameters for generation %d", generation)
	}
	candidates := make([]string, 0, len(connected))
	for _, peer := range connected {
		if bk, ok := mat.DKG.Bks[peer]; ok && bk != nil {
			candidates = append(candidates, peer)
		}
	}
	signers := selectSignerCombination(candidates, mat.DKG.Bks, t.cfg.Threshold)
	if len(signers) == 0 {
		return nil, fmt.Errorf("no valid signer combination for generation %d", generation)
	}
	return signers, nil
}

// generationSignerBks extracts the Birkhoff tables of every material used by a signing round.
// Materials without Birkhoff parameters are rejected: a keyring-backed round must be able to
// validate the signer set for every generation it touches.
func generationSignerBks(mats []*generationKeyMaterial) ([]map[string]*tss.BK, error) {
	out := make([]map[string]*tss.BK, 0, len(mats))
	for _, m := range mats {
		if m == nil || m.DKG == nil || len(m.DKG.Bks) == 0 {
			return nil, fmt.Errorf("key material for generation %d has no birkhoff parameters",
				generationOfMaterial(m))
		}
		out = append(out, m.DKG.Bks)
	}
	return out, nil
}

func generationOfMaterial(m *generationKeyMaterial) uint64 {
	if m == nil {
		return 0
	}
	return m.Generation
}

// validateSignerCombinationForMaterials checks that one signer set is valid for every
// generation involved in the round (CGGMP requires exactly threshold peers satisfying the
// Birkhoff rank condition under each generation's key).
func validateSignerCombinationForMaterials(signers []string, bksList []map[string]*tss.BK, threshold uint32) error {
	if len(bksList) == 0 {
		return fmt.Errorf("no generation birkhoff parameters to validate signers against")
	}
	for i, bks := range bksList {
		if err := validateSignerCombination(signers, bks, threshold); err != nil {
			return fmt.Errorf("generation #%d: %w", i, err)
		}
	}
	return nil
}

// selectSignerCombinationForMaterials picks exactly threshold signers that are valid for every
// generation's Birkhoff table. It returns nil when no such combination exists.
func selectSignerCombinationForMaterials(candidates []string, bksList []map[string]*tss.BK,
	threshold uint32) []string {
	if threshold == 0 || len(bksList) == 0 || len(candidates) < int(threshold) {
		return nil
	}
	seen := make(map[string]bool, len(candidates))
	common := make([]string, 0, len(candidates))
	for _, c := range candidates {
		if seen[c] {
			continue
		}
		ok := true
		for _, bks := range bksList {
			if bk, exists := bks[c]; !exists || bk == nil {
				ok = false
				break
			}
		}
		if ok {
			seen[c] = true
			common = append(common, c)
		}
	}
	if len(common) < int(threshold) {
		return nil
	}
	sort.Slice(common, func(i, j int) bool {
		for _, bks := range bksList {
			ri, rj := bks[common[i]].GetRank(), bks[common[j]].GetRank()
			if ri != rj {
				return ri < rj
			}
		}
		return common[i] < common[j]
	})
	pick := make([]string, 0, threshold)
	var chosen []string
	var dfs func(start int)
	dfs = func(start int) {
		if chosen != nil {
			return
		}
		if len(pick) == int(threshold) {
			if validateSignerCombinationForMaterials(pick, bksList, threshold) == nil {
				chosen = append([]string(nil), pick...)
			}
			return
		}
		for i := start; i < len(common); i++ {
			pick = append(pick, common[i])
			dfs(i + 1)
			if chosen != nil {
				return
			}
			pick = pick[:len(pick)-1]
		}
	}
	dfs(0)
	return chosen
}

// waitForSufficientSignersForGeneration picks signers using the generation's Birkhoff table.
func (t *tssService) waitForSufficientSignersForGeneration(generation uint64) []string {
	if len(t.materialsByGen) == 0 {
		return t.waitForSufficientSigners()
	}
	if mat := t.materialForGeneration(generation); mat == nil || mat.DKG == nil {
		return nil
	}
	var signers []string
	t.client.waitUntilDone("waitForSufficientSignersForGeneration", func() bool {
		connected, err := tss.FetchConnectedPeers(t.client.qclient, 3*time.Second)
		if err != nil {
			return false
		}
		names := make([]string, 0, len(connected))
		for _, peer := range connected {
			names = append(names, peer.Name)
		}
		picked, perr := t.pickSignersForGeneration(generation, names)
		if perr != nil {
			return false
		}
		signers = picked
		return true
	}, time.Second*3)
	return signers
}

// activeMaterial returns the in-memory active key material. Services constructed directly in
// tests (fields set, maps nil) get a synthetic single-generation material.
func (t *tssService) activeMaterial() *generationKeyMaterial {
	if t == nil {
		return nil
	}
	if m, ok := t.materialsByGen[t.currentGen]; ok && m.DKG != nil &&
		t.dkgResult != nil && m.DKG == t.dkgResult {
		if m.Refresh == nil {
			m.Refresh = t.refreshResult
		}
		m.PublicKey = t.tssPublicKey
		m.Address = t.tssAddress
		m.PkScript = t.pkScript
		return m
	}
	if t.tssPublicKey != nil {
		return &generationKeyMaterial{
			Generation: t.currentGen,
			DKG:        t.dkgResult,
			Refresh:    t.refreshResult,
			PublicKey:  t.tssPublicKey,
			Address:    t.tssAddress,
			PkScript:   t.pkScript,
		}
	}
	return nil
}

// materialForGeneration looks up key material by generation number.
func (t *tssService) materialForGeneration(gen uint64) *generationKeyMaterial {
	if t == nil {
		return nil
	}
	if m, ok := t.materialsByGen[gen]; ok {
		return m
	}
	// Tests and legacy single-generation services do not populate the map.
	if len(t.materialsByGen) == 0 {
		if active := t.activeMaterial(); active != nil && (gen == active.Generation || gen == 0) {
			return active
		}
		if t.dkgResult != nil && t.refreshResult != nil && (gen == t.currentGen || gen == 0) {
			return &generationKeyMaterial{
				Generation: t.currentGen,
				DKG:        t.dkgResult,
				Refresh:    t.refreshResult,
				PublicKey:  t.tssPublicKey,
				Address:    t.tssAddress,
				PkScript:   t.pkScript,
			}
		}
	}
	return nil
}

// pkScriptForGeneration returns the P2WPKH pool script of generation gen. A keyring-backed
// service fails closed (nil) for an unknown generation; only the legacy no-keyring path falls
// back to the single cached script.
func (t *tssService) pkScriptForGeneration(gen uint64) []byte {
	if m := t.materialForGeneration(gen); m != nil && len(m.PkScript) > 0 {
		return m.PkScript
	}
	if t != nil && len(t.materialsByGen) == 0 {
		return t.pkScript
	}
	return nil
}

// allGenerationMaterials returns all loaded materials (plus the synthetic active one).
func (t *tssService) allGenerationMaterials() []*generationKeyMaterial {
	if t == nil {
		return nil
	}
	out := make([]*generationKeyMaterial, 0, len(t.materialsByGen)+1)
	seen := make(map[uint64]bool)
	for _, m := range t.materialsByGen {
		out = append(out, m)
		seen[m.Generation] = true
	}
	if active := t.activeMaterial(); active != nil && !seen[active.Generation] {
		out = append(out, active)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Generation < out[j].Generation })
	return out
}

// localGroupPubKeys returns every local group public key known to the keyring.
func (t *tssService) localGroupPubKeys() []*btcec.PublicKey {
	var out []*btcec.PublicKey
	seen := make(map[string]bool)
	for _, m := range t.allGenerationMaterials() {
		if m.PublicKey == nil {
			continue
		}
		key := hex.EncodeToString(m.pubBytes())
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, m.PublicKey)
	}
	return out
}

// materialForWitnessScript finds the generation whose group pubkey is embedded in a P2WSH
// deposit/seal witnessScript (`<push label> OP_DROP <push tssPub> OP_CHECKSIG`).
func (t *tssService) materialForWitnessScript(ws []byte) *generationKeyMaterial {
	if len(ws) == 0 {
		return nil
	}
	for _, m := range t.allGenerationMaterials() {
		if m.PublicKey != nil && rtypes.IsDepositWitnessScriptShape(ws, m.pubBytes()) {
			return m
		}
	}
	return nil
}

// materialForP2WPKHScript finds the generation that owns a P2WPKH pool script.
func (t *tssService) materialForP2WPKHScript(script []byte) *generationKeyMaterial {
	for _, m := range t.allGenerationMaterials() {
		if len(m.PkScript) > 0 && bytes.Equal(m.PkScript, script) {
			return m
		}
	}
	return nil
}

// queryChainGenerations returns all on-chain generations for a symbol. It prefers the
// GetCrossChainGenerations query (which includes generation 0); only when the chain reports
// that query method is unsupported (legacy single-generation node) does it fall back to the
// effective GetCrossChainInfo record as a single generation. Transient RPC/timeout/decode/
// empty responses fail closed so callers retry instead of treating the window as single-generation
// and rejecting old-generation RGB seals.
func (n *neutrinoClient) queryChainGenerations(symbol string) ([]*rtypes.CrossChainGenerationInfo, error) {
	if n == nil || n.mainChainGrpc == nil {
		return nil, fmt.Errorf("main chain client unavailable")
	}
	ctx, cancel := context.WithTimeout(n.ctx, shareCheckQueryTimeout)
	defer cancel()
	reply, err := n.mainChainGrpc.QueryChain(ctx, &types.ChainExecutor{
		Driver:   rtypes.RgbxX,
		FuncName: "GetCrossChainGenerations",
		Param:    types.Encode(&rtypes.ReqCrossChainGenerations{AssetSymbol: symbol}),
	})
	if err == nil && reply.GetIsOk() {
		list := &rtypes.CrossChainGenerations{}
		if derr := types.Decode(reply.GetMsg(), list); derr != nil {
			return nil, fmt.Errorf("decode GetCrossChainGenerations: %w", derr)
		}
		if len(list.GetItems()) == 0 {
			return nil, fmt.Errorf("GetCrossChainGenerations returned no generations for %s", symbol)
		}
		return list.GetItems(), nil
	}
	if !generationQueryUnsupported(err, reply) {
		if err != nil {
			return nil, fmt.Errorf("query GetCrossChainGenerations: %w", err)
		}
		return nil, fmt.Errorf("query GetCrossChainGenerations failed for %s: %s",
			symbol, string(reply.GetMsg()))
	}
	info, ferr := n.queryCrossChainInfoBounded(symbol)
	if ferr != nil {
		return nil, ferr
	}
	// Fallback: the effective record itself (legacy single-generation chain).
	return []*rtypes.CrossChainGenerationInfo{{
		Generation:       info.GetGeneration(),
		TssAddress:       info.GetTssAddress(),
		PkScript:         info.GetPkScript(),
		Pubkey:           info.GetPubkey(),
		ActivationHeight: info.GetActivationHeight(),
		Status:           "active",
	}}, nil
}

// generationQueryUnsupported reports whether the chain rejected GetCrossChainGenerations
// because the query method does not exist (chain33 DriverBase.Query returns
// types.ErrActionNotSupport for an unknown Query_ function).
func generationQueryUnsupported(err error, reply *types.Reply) bool {
	if err != nil {
		return strings.Contains(err.Error(), types.ErrActionNotSupport.Error())
	}
	return reply != nil && !reply.GetIsOk() &&
		strings.Contains(string(reply.GetMsg()), types.ErrActionNotSupport.Error())
}

// resolveMaterialGenerations maps local key material onto on-chain generation numbers by
// public key. Unknown materials keep their stored annotation. When the chain's current
// generation matches a local material, that material becomes active.
func (t *tssService) resolveMaterialGenerations() {
	if t == nil || t.client == nil {
		return
	}
	t.resolveMaterialGenerationsWith(t.client.queryChainGenerations)
}

// resolveMaterialGenerationsWith is resolveMaterialGenerations with the chain query injected
// for tests.
func (t *tssService) resolveMaterialGenerationsWith(
	query func(symbol string) ([]*rtypes.CrossChainGenerationInfo, error)) {
	if t == nil || query == nil {
		return
	}
	items, err := query(rtypes.BTCSymbol)
	if err != nil {
		log.Warn("resolveMaterialGenerations query chain generations failed, keep local annotations",
			"err", err)
		return
	}
	byPub := make(map[string]uint64)
	currentGen := uint64(0)
	currentFound := false
	for _, item := range items {
		key := hex.EncodeToString(item.GetPubkey())
		if key != "" {
			byPub[key] = item.GetGeneration()
		}
		if item.GetStatus() == "active" {
			currentGen = item.GetGeneration()
			currentFound = true
		}
	}
	matList := t.allGenerationMaterials()
	for _, m := range matList {
		key := hex.EncodeToString(m.pubBytes())
		if gen, ok := byPub[key]; ok {
			m.Generation = gen
		}
	}
	// Generations may have been renumbered above: rebuild both index maps from scratch so old
	// generation numbers no longer point at remapped materials.
	t.materialsByGen = make(map[uint64]*generationKeyMaterial, len(matList))
	t.materialsByPub = make(map[string]*generationKeyMaterial, len(matList))
	var current *generationKeyMaterial
	for _, m := range matList {
		t.registerMaterial(m)
		if currentFound && m.Generation == currentGen {
			current = m
		}
	}
	if current != nil {
		t.setActiveMaterial(current)
		t.mirrorMaterialAsLegacy(current)
		log.Info("resolveMaterialGenerations active generation mapped to local material",
			"generation", current.Generation, "pubkey", hex.EncodeToString(current.pubBytes()))
	} else {
		log.Warn("resolveMaterialGenerations no local share for the current on-chain generation; "+
			"old-generation shares remain available for sweep/withdraw routing",
			"currentGeneration", currentGen, "localMaterials", len(t.allGenerationMaterials()))
	}
}

// chainInfoMatchesLocal reports whether any local key material matches the chain record
// (effective generation or any recorded generation).
func (t *tssService) chainInfoMatchesLocal(info *rtypes.CrossChainInfo) bool {
	if info == nil {
		return false
	}
	local := t.localGroupPubKeys()
	match := func(pub []byte) bool {
		for _, lp := range local {
			if bytes.Equal(lp.SerializeCompressed(), pub) {
				return true
			}
		}
		return false
	}
	if len(info.GetPubkey()) > 0 && match(info.GetPubkey()) {
		return true
	}
	for _, gen := range info.GetGenerations() {
		if gen != nil && len(gen.GetPubkey()) > 0 && match(gen.GetPubkey()) {
			return true
		}
	}
	return false
}

// rotateActivationHeight returns the configured activation height for a new generation (0 =
// rotation submission disabled).
func (t *tssService) rotationActivationHeight() int64 {
	if t == nil {
		return 0
	}
	return t.cfg.RotationActivationHeight
}

// submitRotationApply submits thresholdRotationApply for every configured symbol using the
// given generation's key material. Governance approval (autonomy) is performed separately.
func (t *tssService) submitRotationApply(mat *generationKeyMaterial) {
	err := t.submitRotationApplyForSymbols(mat, t.client.shareCheckSymbols(), t.client.submitMainChainTx)
	if errors.Is(err, errRotationActivationNotConfigured) {
		log.Warn("rotation activation height not configured (tss.rotationActivationHeight); "+
			"skipping thresholdRotationApply submission", "generation", generationOfMaterial(mat))
		return
	}
	if err != nil {
		log.Error("submitRotationApply failed", "generation", generationOfMaterial(mat), "err", err)
	}
}

// submitRotationApplyForSymbols builds and submits thresholdRotationApply payloads for the
// given symbols. It returns the first failure (or errRotationActivationNotConfigured when
// automatic submission is disabled).
func (t *tssService) submitRotationApplyForSymbols(mat *generationKeyMaterial, symbols []string,
	submit func(exec, action string, payload types.Message) (string, error)) error {
	if mat == nil || mat.PublicKey == nil || mat.Address == nil {
		return fmt.Errorf("generation key material incomplete")
	}
	activation := t.rotationActivationHeight()
	if activation <= 0 {
		return errRotationActivationNotConfigured
	}
	var firstErr error
	for _, symbol := range symbols {
		payload := &rtypes.ThresholdRotationApply{
			AssetSymbol:      symbol,
			Generation:       mat.Generation,
			TssAddress:       mat.Address.EncodeAddress(),
			PkScript:         append([]byte(nil), mat.PkScript...),
			Pubkey:           append([]byte(nil), mat.pubBytes()...),
			ActivationHeight: activation,
		}
		hash, err := submit(rtypes.RgbxX, rtypes.NameThresholdRotationApplyAction, payload)
		if err != nil {
			if IsWaitingForMainChainForkActivation(err) {
				log.Debug("submitRotationApply waiting for main-chain fork activation",
					"symbol", symbol, "generation", mat.Generation)
			} else {
				log.Error("submitRotationApply failed", "symbol", symbol, "generation", mat.Generation, "err", err)
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("symbol %s: %w", symbol, err)
			}
			continue
		}
		log.Info("submitRotationApply submitted", "symbol", symbol, "generation", mat.Generation,
			"activationHeight", activation, "txHash", hash)
	}
	return firstErr
}

// import helpers used by client.go and tests.
func loadLocalGroupPubKeysFromDB(db walletdb.DB) ([]*btcec.PublicKey, error) {
	if db == nil {
		return nil, nil
	}
	pubs := make(map[string]*btcec.PublicKey)
	readDKG := func(key string) {
		var raw []byte
		err := walletdb.View(db, func(tx walletdb.ReadTx) error {
			bucket := tx.ReadBucket([]byte(tssBucketName))
			if bucket == nil {
				return walletdb.ErrBucketNotFound
			}
			raw = append([]byte(nil), bucket.Get([]byte(key))...)
			if raw == nil {
				return types.ErrNotFound
			}
			return nil
		})
		if err != nil || len(raw) == 0 {
			return
		}
		var dkg cggmp.DKGResult
		if json.Unmarshal(raw, &dkg) != nil {
			return
		}
		if pub, derr := groupPubKeyFromDKG(&dkg); derr == nil {
			pubs[hex.EncodeToString(pub.SerializeCompressed())] = pub
		}
	}
	readDKG(dkgResultKey)
	var idxRaw []byte
	_ = walletdb.View(db, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket([]byte(tssBucketName))
		if bucket == nil {
			return nil
		}
		idxRaw = append([]byte(nil), bucket.Get([]byte(keyringIndexKey))...)
		return nil
	})
	var gens []uint64
	if len(idxRaw) > 0 && json.Unmarshal(idxRaw, &gens) == nil {
		for _, gen := range gens {
			readDKG(dkgResultGenKey(gen))
		}
	}
	out := make([]*btcec.PublicKey, 0, len(pubs))
	for _, p := range pubs {
		out = append(out, p)
	}
	return out, nil
}

// dkgSessionNameForGeneration gives each generation its own DKG session so a re-keying round
// never collides with the initial generation's session state.
func dkgSessionNameForGeneration(gen uint64) string {
	if gen == 0 {
		return dkgSessionName
	}
	return fmt.Sprintf("%s-gen-%d", dkgSessionName, gen)
}

// runDKGForGeneration runs a fresh DKG for the requested generation, persists it, runs its
// refresh round, and (when configured) submits thresholdRotationApply for governance approval.
func (t *tssService) runDKGForGeneration(gen uint64) {
	var dkgResult *cggmp.DKGResult
	var err error
	for {
		dkgResult, err = cggmp.ProcessDKG(t.cfg.Peers, t.cfg.Threshold, t.cfg.Rank,
			dkgSessionNameForGeneration(gen), cggmp.WithTimeout(tssDKGTimeout))
		if err == nil {
			break
		}
		log.Error("runDKGForGeneration ProcessDKG retry", "generation", gen, "err", err)
		time.Sleep(time.Minute)
	}
	mat, err := t.buildGenerationMaterial(gen, dkgResult, nil)
	if err != nil {
		log.Error("runDKGForGeneration build material", "generation", gen, "err", err)
		return
	}
	t.ensureMaterialMaps()
	t.registerMaterial(mat)
	t.setActiveMaterial(mat)
	if err = t.persistGenerationMaterial(mat); err != nil {
		log.Error("runDKGForGeneration persist", "generation", gen, "err", err)
	}
	t.mirrorMaterialAsLegacy(mat)
	if err = t.ensureRefreshResult(); err != nil {
		log.Error("runDKGForGeneration unrecoverable tss key material, refuse to start",
			"generation", gen, "err", err)
		panic(err)
	}
	t.resolveMaterialGenerations()
	t.ensureLoadedGenerationsOnChain()
	t.dkgCompleted.Store(true)
	t.waitSelfPeerId()
}

// ensureLoadedGenerationsOnChain checks that the configured target generation's key material
// is recorded on chain for every symbol. Missing target generations are re-submitted through
// thresholdRotationApply (governance approval is an external step); failed submissions are
// retried in the background until accepted.
func (t *tssService) ensureLoadedGenerationsOnChain() {
	submitted := make(map[string]bool)
	if err := t.ensureLoadedGenerationsOnChainWith(t.client.shareCheckSymbols(),
		t.client.queryChainGenerations, t.client.submitMainChainTx, submitted); err != nil {
		if IsWaitingForMainChainForkActivation(err) {
			log.Debug("ensureLoadedGenerationsOnChain waiting for main-chain fork activation, retrying periodically")
		} else {
			log.Error("ensureLoadedGenerationsOnChain incomplete, retrying periodically", "err", err)
		}
		go t.retryEnsureLoadedGenerationsOnChain(submitted)
	}
}

func (t *tssService) retryEnsureLoadedGenerationsOnChain(submitted map[string]bool) {
	ctx := context.Background()
	if t.client != nil && t.client.ctx != nil {
		ctx = t.client.ctx
	}
	ticker := time.NewTicker(rotationApplyRetryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		err := t.ensureLoadedGenerationsOnChainWith(t.client.shareCheckSymbols(),
			t.client.queryChainGenerations, t.client.submitMainChainTx, submitted)
		if err == nil {
			log.Info("ensureLoadedGenerationsOnChain completed after retry")
			return
		}
		if IsWaitingForMainChainForkActivation(err) {
			log.Debug("ensureLoadedGenerationsOnChain retry waiting for main-chain fork activation")
			continue
		}
		log.Error("ensureLoadedGenerationsOnChain retry failed", "err", err)
	}
}

// ensureLoadedGenerationsOnChainWith is ensureLoadedGenerationsOnChain with the chain query
// and submission dependencies injected for tests. submitted tracks symbols whose apply was
// already accepted in this process so a retry does not resubmit them before approval lands.
func (t *tssService) ensureLoadedGenerationsOnChainWith(symbols []string,
	query func(symbol string) ([]*rtypes.CrossChainGenerationInfo, error),
	submit func(exec, action string, payload types.Message) (string, error),
	submitted map[string]bool) error {
	if submitted == nil {
		submitted = make(map[string]bool)
	}
	// Do not query or submit before the main-chain rgbx executor fork is active; return the
	// retryable waiting sentinel so callers wait instead of logging query errors.
	if t.client != nil && t.client.mainChainGrpc != nil {
		if err := t.client.requireMainChainForkActiveForExec(rtypes.RgbxX); err != nil {
			return err
		}
	}
	target := t.materialForGeneration(t.cfg.Generation)
	if target == nil || target.PublicKey == nil {
		log.Warn("ensureLoadedGenerationsOnChain no local material for configured generation",
			"generation", t.cfg.Generation)
		return nil
	}
	var failures []error
	for _, symbol := range symbols {
		items, err := query(symbol)
		if err != nil {
			if errors.Is(err, errCrossChainInfoNotOnChain) {
				log.Warn("ensureLoadedGenerationsOnChain chain has no cross chain info yet",
					"symbol", symbol)
				continue
			}
			log.Warn("ensureLoadedGenerationsOnChain query failed, will retry",
				"symbol", symbol, "err", err)
			failures = append(failures, fmt.Errorf("%s: query: %w", symbol, err))
			continue
		}
		if chainGenerationsContainTarget(items, target) {
			log.Info("ensureLoadedGenerationsOnChain target generation matches chain",
				"symbol", symbol, "generation", target.Generation)
			delete(submitted, symbol)
			continue
		}
		if submitted[symbol] {
			log.Info("ensureLoadedGenerationsOnChain rotation apply awaiting governance approval",
				"symbol", symbol, "generation", target.Generation)
			continue
		}
		serr := t.submitRotationApplyForSymbols(target, []string{symbol}, submit)
		if errors.Is(serr, errRotationActivationNotConfigured) {
			log.Warn("ensureLoadedGenerationsOnChain target generation is not on chain and "+
				"rotationActivationHeight is unset; submit thresholdRotationApply manually",
				"symbol", symbol, "generation", target.Generation)
			continue
		}
		if serr != nil {
			if IsWaitingForMainChainForkActivation(serr) {
				log.Debug("ensureLoadedGenerationsOnChain submit rotation apply waiting for main-chain fork activation",
					"symbol", symbol, "generation", target.Generation)
			} else {
				log.Error("ensureLoadedGenerationsOnChain submit rotation apply failed, will retry",
					"symbol", symbol, "generation", target.Generation, "err", serr)
			}
			failures = append(failures, fmt.Errorf("%s: %w", symbol, serr))
			continue
		}
		submitted[symbol] = true
		log.Info("ensureLoadedGenerationsOnChain rotation apply submitted (awaiting governance approval)",
			"symbol", symbol, "generation", target.Generation)
	}
	if len(failures) > 0 {
		return fmt.Errorf("rotation apply incomplete: %w", errors.Join(failures...))
	}
	return nil
}

// chainGenerationsContainTarget reports whether the target material's public key is already a
// recorded generation on chain.
func chainGenerationsContainTarget(items []*rtypes.CrossChainGenerationInfo,
	target *generationKeyMaterial) bool {
	if target == nil || target.PublicKey == nil {
		return false
	}
	pub := target.pubBytes()
	for _, it := range items {
		if it == nil {
			continue
		}
		if bytes.Equal(it.GetPubkey(), pub) {
			return true
		}
		if len(it.GetPubkey()) == 0 && len(target.PkScript) > 0 &&
			bytes.Equal(it.GetPkScript(), target.PkScript) {
			return true
		}
	}
	return false
}
