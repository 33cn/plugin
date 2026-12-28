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
	// rotationActivationTimelockBlocks mirrors the rgbx executor's
	// thresholdRotationTimelockBlocks: thresholdRotationApply activationHeight must be at
	// least currentHeight + timelock at both apply and approve execution.
	rotationActivationTimelockBlocks = int64(14400)
	// rotationActivationLeadBlocks leaves one full timelock of headroom beyond the apply
	// timelock so an approval executed later than the apply still satisfies the rule.
	rotationActivationLeadBlocks = 2 * rotationActivationTimelockBlocks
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

// readyForSign reports whether this node holds usable signing material for the generation.
// Signing (cggmp.ProcessSign via signMsgForGeneration) needs the refresh share; after the
// first refresh the DKG root share is stripped, so the steady-state material has Refresh != nil
// and a non-empty Share. Public-only material (DKG public keys without a usable refresh share)
// is not signable and must not count as available.
func (m *generationKeyMaterial) readyForSign() bool {
	return m != nil && m.DKG != nil && m.PublicKey != nil &&
		m.Refresh != nil && len(m.Refresh.Share) > 0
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
			return nil, fmt.Errorf("%w: GetCrossChainGenerations returned no generations for %s",
				errCrossChainInfoNotOnChain, symbol)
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

// rotationPreviousActivation returns the activation height of the latest recorded generation
// in items (0 when items is empty or the latest generation has no activation yet).
func rotationPreviousActivation(items []*rtypes.CrossChainGenerationInfo) int64 {
	var latestGen uint64
	var prevActivation int64
	found := false
	for _, it := range items {
		if it == nil {
			continue
		}
		if !found || it.GetGeneration() >= latestGen {
			latestGen = it.GetGeneration()
			prevActivation = it.GetActivationHeight()
			found = true
		}
	}
	return prevActivation
}

// computeRotationActivationHeight derives a deterministic per-generation activation height
// satisfying the executor rules: strictly greater than the previous generation's activation
// and >= chainHeight + timelock at both apply and (later) approval execution.
//
// Determinism: the previous activation is chain state and identical on every node. When the
// chain-height floor is needed it is rounded up to a fixed timelock grid so nodes observing
// slightly different heights compute the same value (converging after the next grid slot);
// the 2*timelock lead leaves a full timelock of headroom for approval execution.
func computeRotationActivationHeight(cfgActivation, prevActivation, chainHeight int64, hasChainHeight bool) int64 {
	activation := prevActivation + rotationActivationTimelockBlocks
	if cfgActivation > activation {
		activation = cfgActivation
	}
	if hasChainHeight {
		need := chainHeight + rotationActivationLeadBlocks
		if activation < need {
			activation = ((need + rotationActivationTimelockBlocks - 1) / rotationActivationTimelockBlocks) *
				rotationActivationTimelockBlocks
		}
	}
	if activation <= prevActivation {
		activation = prevActivation + rotationActivationTimelockBlocks
	}
	return activation
}

// rotationApplyActivation computes the activation height for the next sequential generation
// from the on-chain generation list and, when available, the main-chain height.
func (t *tssService) rotationApplyActivation(items []*rtypes.CrossChainGenerationInfo,
	queryHeight func() (int64, error)) (int64, error) {
	cfgActivation := t.rotationActivationHeight()
	if cfgActivation <= 0 {
		return 0, errRotationActivationNotConfigured
	}
	prevActivation := rotationPreviousActivation(items)
	var chainHeight int64
	hasChainHeight := false
	if queryHeight != nil {
		h, err := queryHeight()
		if err != nil {
			return 0, fmt.Errorf("query main chain height for rotation activation: %w", err)
		}
		chainHeight = h
		hasChainHeight = true
	}
	return computeRotationActivationHeight(cfgActivation, prevActivation, chainHeight, hasChainHeight), nil
}

// submitRotationApply submits thresholdRotationApply for every configured symbol using the
// given generation's key material. Governance approval (autonomy) is performed separately.
func (t *tssService) submitRotationApply(mat *generationKeyMaterial) {
	var chainHeight int64
	hasChainHeight := false
	if t.client != nil {
		if h, err := t.client.getMainChainHeightBounded(); err == nil {
			chainHeight = h
			hasChainHeight = true
		} else {
			log.Warn("submitRotationApply query main chain height failed; using generation anchor only", "err", err)
		}
	}
	activation := computeRotationActivationHeight(t.rotationActivationHeight(), 0, chainHeight, hasChainHeight)
	err := t.submitRotationApplyForSymbols(mat, t.client.shareCheckSymbols(), activation, t.client.submitMainChainTx)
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
// given symbols at the already-computed activation height. It returns the first failure (or
// errRotationActivationNotConfigured when automatic submission is disabled).
func (t *tssService) submitRotationApplyForSymbols(mat *generationKeyMaterial, symbols []string,
	activation int64, submit func(exec, action string, payload types.Message) (string, error)) error {
	if mat == nil || mat.PublicKey == nil || mat.Address == nil {
		return fmt.Errorf("generation key material incomplete")
	}
	if t.rotationActivationHeight() <= 0 || activation <= 0 {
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

// errGenerationDKGRefused is the fail-closed refusal for a generation-specific DKG or
// rotation apply. The chain's generation list is append-only and each entry is immutable, so
// continuing with a target key the chain cannot accept would produce signatures no node
// accepts (and, for deposits, addresses that can never be claimed).
type errGenerationDKGRefused struct {
	Symbol     string
	Generation uint64
	Reason     string
}

func (e *errGenerationDKGRefused) Error() string {
	return fmt.Sprintf("refuse generation %d key material for symbol %s: %s",
		e.Generation, e.Symbol, e.Reason)
}

// generationDKGQueryRetryInterval is how long the startup generation gate waits before
// retrying a transient chain-generation query.
var generationDKGQueryRetryInterval = 3 * time.Second

// validateGenerationDKGStart gates running a DKG for generation targetGen (>0) against the
// current on-chain generation list of one symbol.
//
// Only the next sequential generation may be created for an existing symbol, and only when
// that generation is not already recorded: the chain rejects non-sequential applies and reuses
// of existing key material, so a new DKG for an existing/older generation produces a key that
// can never be activated (the local node would then mark DKG complete and sign with an
// unrecognised key). A symbol with no CrossChainInfo yet is onboarded directly at the target
// generation (anchored to BTC's latest recorded generation), so only usable local material for
// targetGen itself is required.
func validateGenerationDKGStart(symbol string, items []*rtypes.CrossChainGenerationInfo,
	absent bool, targetGen uint64, hasLocalMaterial func(gen uint64) bool) error {
	if targetGen == 0 {
		return nil
	}
	if absent {
		if hasLocalMaterial == nil || !hasLocalMaterial(targetGen) {
			return &errGenerationDKGRefused{Symbol: symbol, Generation: targetGen,
				Reason: fmt.Sprintf("chain has no cross chain info for the symbol and this node has no usable local key material for target generation %d", targetGen)}
		}
		return nil
	}
	var maxGen uint64
	for _, it := range items {
		if it == nil {
			continue
		}
		if it.GetGeneration() > maxGen {
			maxGen = it.GetGeneration()
		}
		if it.GetGeneration() >= targetGen {
			return &errGenerationDKGRefused{Symbol: symbol, Generation: targetGen,
				Reason: fmt.Sprintf("on-chain generation %d already exists (pubkey=%s tssAddress=%s); a new DKG would produce a different group public key the chain rejects",
					it.GetGeneration(), hexOrEmpty(it.GetPubkey()), it.GetTssAddress())}
		}
	}
	if targetGen != maxGen+1 {
		return &errGenerationDKGRefused{Symbol: symbol, Generation: targetGen,
			Reason: fmt.Sprintf("target generation is not the next sequential generation (max on-chain generation is %d)", maxGen)}
	}
	return nil
}

// generationDKGStartCheck runs validateGenerationDKGStart over every symbol. Refusal errors
// are returned separately from transient query errors so the caller can fail closed on a
// refusal and retry a transient query without ever starting the DKG.
func (t *tssService) generationDKGStartCheck(gen uint64, symbols []string,
	query func(string) ([]*rtypes.CrossChainGenerationInfo, error)) (refusal error, queryErr error) {
	for _, symbol := range symbols {
		items, err := query(symbol)
		absent := false
		if err != nil {
			if !errors.Is(err, errCrossChainInfoNotOnChain) {
				return nil, fmt.Errorf("%s: query chain generations: %w", symbol, err)
			}
			absent = true
		}
		hasLocalMaterial := func(gen uint64) bool {
			return t.materialForGeneration(gen).readyForSign()
		}
		if verr := validateGenerationDKGStart(symbol, items, absent, gen, hasLocalMaterial); verr != nil {
			return verr, nil
		}
	}
	return nil, nil
}

// ensureGenerationDKGAllowed blocks until the on-chain generation state allows a DKG for
// generation gen. Transient chain errors are retried (fail-closed: the DKG never starts on an
// unknown chain state); a refusal is returned to the caller, which must abort startup.
func (t *tssService) ensureGenerationDKGAllowed(gen uint64) error {
	if t == nil || t.client == nil {
		return fmt.Errorf("generation DKG gate: no chain client")
	}
	for {
		if err := t.client.requireMainChainForkActiveForExec(rtypes.RgbxX); err != nil {
			log.Debug("ensureGenerationDKGAllowed waiting for main-chain fork activation",
				"generation", gen)
			if !t.sleepRetry(generationDKGQueryRetryInterval) {
				return err
			}
			continue
		}
		refusal, qerr := t.generationDKGStartCheck(gen, t.client.shareCheckSymbols(),
			t.client.queryChainGenerations)
		if refusal != nil {
			return refusal
		}
		if qerr != nil {
			log.Warn("ensureGenerationDKGAllowed query chain generations failed, retrying",
				"generation", gen, "err", qerr)
			if !t.sleepRetry(generationDKGQueryRetryInterval) {
				return qerr
			}
			continue
		}
		return nil
	}
}

// generationItemMatchesMaterial reports whether the on-chain generation record carries the
// local material's group public key (or its P2WPKH script when the record has no pubkey).
func generationItemMatchesMaterial(it *rtypes.CrossChainGenerationInfo, mat *generationKeyMaterial) bool {
	if it == nil || mat == nil || mat.PublicKey == nil {
		return false
	}
	if len(it.GetPubkey()) > 0 {
		return bytes.Equal(it.GetPubkey(), mat.pubBytes())
	}
	return len(mat.PkScript) > 0 && bytes.Equal(it.GetPkScript(), mat.PkScript)
}

// inspectChainGenerationsForTarget validates that the on-chain generation list does not
// conflict with target (same generation with another key, or target key reused at another
// generation) and returns the highest on-chain generation and whether target is recorded.
func inspectChainGenerationsForTarget(symbol string, items []*rtypes.CrossChainGenerationInfo,
	target *generationKeyMaterial) (maxGen uint64, present bool, err error) {
	if target == nil || target.PublicKey == nil {
		return 0, false, fmt.Errorf("target generation material missing for symbol %s", symbol)
	}
	for _, it := range items {
		if it == nil {
			continue
		}
		if it.GetGeneration() > maxGen {
			maxGen = it.GetGeneration()
		}
		if it.GetGeneration() == target.Generation {
			if generationItemMatchesMaterial(it, target) {
				present = true
				continue
			}
			return maxGen, false, &errGenerationDKGRefused{Symbol: symbol, Generation: target.Generation,
				Reason: fmt.Sprintf("on-chain generation %d already carries different key material (pubkey=%s tssAddress=%s)",
					it.GetGeneration(), hexOrEmpty(it.GetPubkey()), it.GetTssAddress())}
		}
		if generationItemMatchesMaterial(it, target) {
			return maxGen, false, &errGenerationDKGRefused{Symbol: symbol, Generation: target.Generation,
				Reason: fmt.Sprintf("target key material is already recorded as on-chain generation %d (pubkey=%s)",
					it.GetGeneration(), hexOrEmpty(it.GetPubkey()))}
		}
	}
	return maxGen, present, nil
}

// targetGenerationPlan describes how the configured target generation relates to the chain.
type targetGenerationPlan struct {
	targetPresent  bool
	nextGeneration bool
}

// planTargetGenerationOnChain is the strict post-DKG plan: the target generation must either
// already be recorded with the target public key or be exactly the next sequential one.
func planTargetGenerationOnChain(symbol string, items []*rtypes.CrossChainGenerationInfo,
	target *generationKeyMaterial) (targetGenerationPlan, error) {
	maxGen, present, err := inspectChainGenerationsForTarget(symbol, items, target)
	if err != nil {
		return targetGenerationPlan{}, err
	}
	if present {
		return targetGenerationPlan{targetPresent: true}, nil
	}
	if target.Generation != maxGen+1 {
		return targetGenerationPlan{}, &errGenerationDKGRefused{Symbol: symbol, Generation: target.Generation,
			Reason: fmt.Sprintf("target generation is not the next sequential generation (max on-chain generation is %d)", maxGen)}
	}
	return targetGenerationPlan{nextGeneration: true}, nil
}

// nextGenerationApplyMaterial returns the local material whose thresholdRotationApply should
// be submitted next to move the symbol toward target. When the target generation is already
// recorded (matching pubkey) it returns (nil, true, nil). When a symbol lags behind the
// target, the next sequential generation's local material is returned so each step can be
// approved in order (the chain rejects skipped generations).
func (t *tssService) nextGenerationApplyMaterial(symbol string,
	items []*rtypes.CrossChainGenerationInfo, target *generationKeyMaterial) (*generationKeyMaterial, bool, error) {
	maxGen, present, err := inspectChainGenerationsForTarget(symbol, items, target)
	if err != nil {
		return nil, false, err
	}
	if present {
		return nil, true, nil
	}
	if target.Generation == maxGen+1 {
		return target, false, nil
	}
	if target.Generation <= maxGen {
		return nil, false, &errGenerationDKGRefused{Symbol: symbol, Generation: target.Generation,
			Reason: fmt.Sprintf("target generation is not recorded but the chain already advanced to generation %d", maxGen)}
	}
	nextGen := maxGen + 1
	intermediate := t.materialForGeneration(nextGen)
	if intermediate == nil || intermediate.PublicKey == nil {
		return nil, false, &errGenerationDKGRefused{Symbol: symbol, Generation: target.Generation,
			Reason: fmt.Sprintf("target generation is not sequential (max on-chain generation is %d) and no local material exists for intermediate generation %d",
				maxGen, nextGen)}
	}
	// The intermediate material must not reuse an existing on-chain key either; inspect it
	// against the existing items (which have generation numbers < nextGen here).
	for _, it := range items {
		if it != nil && generationItemMatchesMaterial(it, intermediate) {
			return nil, false, &errGenerationDKGRefused{Symbol: symbol, Generation: intermediate.Generation,
				Reason: fmt.Sprintf("intermediate generation key material is already recorded as on-chain generation %d", it.GetGeneration())}
		}
	}
	return intermediate, false, nil
}

// generationEnsureDeps injects the chain dependencies used while ensuring a loaded keyring's
// generations exist on chain.
type generationEnsureDeps struct {
	queryGenerations func(string) ([]*rtypes.CrossChainGenerationInfo, error)
	queryInfo        func(string) (*rtypes.CrossChainInfo, error)
	submitDKG        func(exec, action string, payload *rtypes.CommitDKG) (string, error)
	submit           func(exec, action string, payload types.Message) (string, error)
	// queryHeight returns the main-chain height used for the rotation activation timelock.
	queryHeight func() (int64, error)
	// now/retryInterval override the clock and resubmission interval in tests.
	now           func() time.Time
	retryInterval time.Duration
}

func (d generationEnsureDeps) clockNow() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

func (d generationEnsureDeps) applyRetryInterval() time.Duration {
	if d.retryInterval > 0 {
		return d.retryInterval
	}
	return rotationApplyRetryInterval
}

// anchorGenerationMatchesMaterial reports whether an on-chain BTC generation record carries
// exactly the material's group pubkey, tss address and pkScript.
func anchorGenerationMatchesMaterial(it *rtypes.CrossChainGenerationInfo,
	mat *generationKeyMaterial) bool {
	if it == nil || mat == nil || mat.PublicKey == nil || mat.Address == nil {
		return false
	}
	return bytes.Equal(it.GetPubkey(), mat.pubBytes()) &&
		it.GetTssAddress() == mat.Address.EncodeAddress() &&
		bytes.Equal(it.GetPkScript(), mat.PkScript)
}

// checkAbsentSymbolAnchor validates that a first CommitDKG for a symbol with no
// CrossChainInfo can be recorded at the target generation. BTC bootstrap stays generation 0.
// A non-BTC symbol anchors to the highest recorded BTC generation: it waits retryably while
// BTC has not reached the target generation, and refuses when BTC is already ahead or its
// generation carries different key material.
func checkAbsentSymbolAnchor(symbol string, target *generationKeyMaterial,
	queryGenerations func(string) ([]*rtypes.CrossChainGenerationInfo, error)) error {
	if target == nil || target.PublicKey == nil {
		return &errGenerationDKGRefused{Symbol: symbol, Generation: target.Generation,
			Reason: "target generation material is missing"}
	}
	if symbol == rtypes.BTCSymbol {
		if target.Generation != 0 {
			return &errGenerationDKGRefused{Symbol: symbol, Generation: target.Generation,
				Reason: "BTC bootstrap can only establish generation 0; local target material is at another generation"}
		}
		return nil
	}
	if queryGenerations == nil {
		return fmt.Errorf("%s: BTC anchor generation query unavailable", symbol)
	}
	btcItems, err := queryGenerations(rtypes.BTCSymbol)
	if err != nil {
		if !errors.Is(err, errCrossChainInfoNotOnChain) {
			return fmt.Errorf("%s: query BTC anchor generations: %w", symbol, err)
		}
		btcItems = nil
	}
	var latest *rtypes.CrossChainGenerationInfo
	for _, it := range btcItems {
		if it == nil {
			continue
		}
		if latest == nil || it.GetGeneration() > latest.GetGeneration() {
			latest = it
		}
	}
	if latest == nil {
		if target.Generation == 0 {
			return nil
		}
		return fmt.Errorf("%s: BTC anchor generation %d not yet recorded on chain; waiting before the initial CommitDKG",
			symbol, target.Generation)
	}
	switch {
	case target.Generation > latest.GetGeneration():
		return fmt.Errorf("%s: BTC anchor generation %d not yet recorded on chain (latest BTC generation %d); waiting before the initial CommitDKG",
			symbol, target.Generation, latest.GetGeneration())
	case target.Generation < latest.GetGeneration():
		return &errGenerationDKGRefused{Symbol: symbol, Generation: target.Generation,
			Reason: fmt.Sprintf("BTC anchor is already at generation %d; the initial record cannot use target generation %d",
				latest.GetGeneration(), target.Generation)}
	}
	if !anchorGenerationMatchesMaterial(latest, target) {
		return &errGenerationDKGRefused{Symbol: symbol, Generation: target.Generation,
			Reason: fmt.Sprintf("target key material does not match BTC generation %d anchor (pubkey=%s tssAddress=%s)",
				latest.GetGeneration(), hexOrEmpty(latest.GetPubkey()), latest.GetTssAddress())}
	}
	return nil
}

// establishTargetGenerationOnChain establishes the initial CrossChainInfo for a symbol with no
// record yet by submitting its target generation material directly. The executor derives the
// anchor generation deterministically from BTC's recorded generations; the pre-check above
// waits/refuses before anything is submitted.
func (t *tssService) establishTargetGenerationOnChain(symbol string, target *generationKeyMaterial,
	queryGenerations func(string) ([]*rtypes.CrossChainGenerationInfo, error),
	queryInfo func(string) (*rtypes.CrossChainInfo, error),
	submitDKG func(exec, action string, payload *rtypes.CommitDKG) (string, error)) error {
	if target == nil || !target.readyForSign() || target.Address == nil {
		gen := uint64(0)
		if target != nil {
			gen = target.Generation
		}
		return &errGenerationDKGRefused{Symbol: symbol, Generation: gen,
			Reason: fmt.Sprintf("chain has no cross chain info and this node has no usable local key material for target generation %d", gen)}
	}
	if err := checkAbsentSymbolAnchor(symbol, target, queryGenerations); err != nil {
		return err
	}
	payload := t.buildCommitDKGPayloadForMaterial(symbol, target)
	if payload == nil {
		return fmt.Errorf("build CommitDKG payload for symbol %s: local generation %d material incomplete",
			symbol, target.Generation)
	}
	if queryInfo == nil || submitDKG == nil {
		return fmt.Errorf("establish initial cross chain info for symbol %s: CommitDKG dependencies unavailable", symbol)
	}
	ctx := context.Background()
	if t.client != nil && t.client.ctx != nil {
		ctx = t.client.ctx
	}
	if err := t.commitDKGToChainWith(ctx, payload, queryInfo, submitDKG); err != nil {
		if errors.Is(err, errChainGroupKeyMismatch) {
			return &errGenerationDKGRefused{Symbol: symbol, Generation: target.Generation,
				Reason: fmt.Sprintf("initial CommitDKG conflicts with the existing on-chain cross chain info: %v", err)}
		}
		return err
	}
	log.Info("initial CommitDKG confirmed at target generation",
		"symbol", symbol, "generation", target.Generation, "pubkey", hex.EncodeToString(target.pubBytes()))
	return nil
}

// runDKGForGeneration runs a fresh DKG for the requested generation, persists it, runs its
// refresh round, and verifies the chain accepts the target key material (submitting
// thresholdRotationApply when needed; governance approval remains an external step).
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
	target := t.materialForGeneration(gen)
	if target == nil || target.PublicKey == nil {
		refusal := &errGenerationDKGRefused{Symbol: rtypes.BTCSymbol, Generation: gen,
			Reason: "local key material for the target generation is missing after resolving chain generations"}
		log.Error("runDKGForGeneration refuse to continue", "err", refusal)
		panic(refusal)
	}
	if err := t.verifyGenerationOnChainLoop(target); err != nil {
		log.Error("runDKGForGeneration chain rejected target key material, refuse to continue",
			"generation", gen, "err", err)
		panic(err)
	}
	t.dkgCompleted.Store(true)
	t.waitSelfPeerId()
}

// generationRotationDeps injects the chain dependencies used to verify the post-DKG target
// generation on chain.
type generationRotationDeps struct {
	symbols          []string
	queryGenerations func(string) ([]*rtypes.CrossChainGenerationInfo, error)
	queryInfo        func(string) (*rtypes.CrossChainInfo, error)
	submitDKG        func(exec, action string, payload *rtypes.CommitDKG) (string, error)
	submit           func(exec, action string, payload types.Message) (string, error)
	// submittedApplies records when each symbol:generation apply was last accepted by the
	// chain so an awaiting generation is not resubmitted every tick, while an accepted but
	// unmined apply is retried after the retry interval instead of being suppressed forever.
	submittedApplies map[string]time.Time
	// queryHeight returns the main-chain height used for the rotation activation timelock.
	queryHeight func() (int64, error)
	// now/retryInterval override the clock and resubmission interval in tests.
	now           func() time.Time
	retryInterval time.Duration
}

func (d generationRotationDeps) clockNow() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

func (d generationRotationDeps) applyRetryInterval() time.Duration {
	if d.retryInterval > 0 {
		return d.retryInterval
	}
	return rotationApplyRetryInterval
}

// rotationApplyThrottled reports whether an accepted apply should still be treated as
// in-flight rather than resubmitted now. Duplicate tx rejections are treated as idempotent
// success by isDuplicateRotationSubmitError; after the interval the same payload is
// resubmitted until the chain records the generation.
func rotationApplyThrottled(submitted map[string]time.Time, key string, now time.Time, interval time.Duration) bool {
	last, ok := submitted[key]
	if !ok {
		return false
	}
	return now.Sub(last) < interval
}

// isDuplicateRotationSubmitError reports a chain33 ErrDupTx / duplicate transaction response.
// Resubmitting the same rotation apply payload is idempotent on chain (each guardian's
// confirmation is appended once), so a duplicate transaction means the apply is already
// in flight and is treated as accepted.
func isDuplicateRotationSubmitError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "ErrDupTx") || strings.Contains(msg, "duplicate")
}

// isPermanentRotationSubmitError reports whether a thresholdRotationApply submission was
// rejected by a deterministic rule (retrying the same key material cannot succeed).
func isPermanentRotationSubmitError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, marker := range []string{
		"threshold rotation generation invalid",
		"threshold rotation reuses existing key material",
		"invalid threshold rotation",
		"threshold rotation activation height invalid",
		"invalid dkg address",
		"threshold rotation snapshot mismatch",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// verifyGenerationOnChainWith checks, for every symbol, that the chain's generation list
// accepts the target key material: either the target generation is already recorded with the
// target pubkey, or it is the next sequential generation and thresholdRotationApply was
// accepted. A symbol missing CrossChainInfo is onboarded directly at the target generation
// with its target material (anchored to BTC's latest recorded generation). Any refusal is
// fail-closed; waiting for the BTC anchor to reach the target generation is retryable.
func (t *tssService) verifyGenerationOnChainWith(target *generationKeyMaterial,
	deps generationRotationDeps) error {
	if target == nil || target.PublicKey == nil {
		return fmt.Errorf("verify generation on chain: target material missing")
	}
	for _, symbol := range deps.symbols {
		items, err := deps.queryGenerations(symbol)
		if err != nil {
			if !errors.Is(err, errCrossChainInfoNotOnChain) {
				return fmt.Errorf("%s: query chain generations: %w", symbol, err)
			}
			if cerr := t.establishTargetGenerationOnChain(symbol, target,
				deps.queryGenerations, deps.queryInfo, deps.submitDKG); cerr != nil {
				return cerr
			}
			log.Info("verifyGenerationOnChain initial CommitDKG confirmed",
				"symbol", symbol, "generation", target.Generation,
				"pubkey", hex.EncodeToString(target.pubBytes()))
			items, err = deps.queryGenerations(symbol)
			if err != nil {
				return fmt.Errorf("%s: query chain generations after initial CommitDKG: %w", symbol, err)
			}
		}
		nextMat, targetPresent, perr := t.nextGenerationApplyMaterial(symbol, items, target)
		if perr != nil {
			return perr
		}
		if targetPresent {
			log.Info("verifyGenerationOnChain target generation confirmed on chain",
				"symbol", symbol, "generation", target.Generation,
				"pubkey", hex.EncodeToString(target.pubBytes()))
			continue
		}
		if nextMat == nil {
			return &errGenerationDKGRefused{Symbol: symbol, Generation: target.Generation,
				Reason: "no local material for the next sequential generation"}
		}
		if deps.submit == nil {
			return &errGenerationDKGRefused{Symbol: symbol, Generation: nextMat.Generation,
				Reason: "rotation apply submission dependency unavailable"}
		}
		applyKey := generationSubmitKey(symbol, nextMat.Generation)
		if deps.submittedApplies != nil &&
			rotationApplyThrottled(deps.submittedApplies, applyKey, deps.clockNow(), deps.applyRetryInterval()) {
			if nextMat.Generation != target.Generation {
				return fmt.Errorf("%s: intermediate generation %d rotation apply awaiting on-chain recording before target generation %d",
					symbol, nextMat.Generation, target.Generation)
			}
			log.Info("verifyGenerationOnChain target rotation apply already accepted (awaiting governance approval)",
				"symbol", symbol, "generation", target.Generation,
				"pubkey", hex.EncodeToString(target.pubBytes()))
			continue
		}
		activation, aerr := t.rotationApplyActivation(items, deps.queryHeight)
		if aerr != nil {
			if errors.Is(aerr, errRotationActivationNotConfigured) {
				return &errGenerationDKGRefused{Symbol: symbol, Generation: nextMat.Generation,
					Reason: "rotationActivationHeight is not configured; cannot submit thresholdRotationApply to put the target generation on chain"}
			}
			return fmt.Errorf("%s: rotation activation: %w", symbol, aerr)
		}
		serr := t.submitRotationApplyForSymbols(nextMat, []string{symbol}, activation, deps.submit)
		if isDuplicateRotationSubmitError(serr) {
			serr = nil
		}
		switch {
		case serr == nil:
			if deps.submittedApplies != nil {
				deps.submittedApplies[applyKey] = deps.clockNow()
			}
			if nextMat.Generation != target.Generation {
				// An intermediate generation's apply was accepted, but the target cannot be
				// applied until the chain records this generation: report a retryable error
				// so the caller keeps polling and does not treat the target as accepted.
				return fmt.Errorf("%s: intermediate generation %d rotation apply accepted, awaiting on-chain recording before target generation %d",
					symbol, nextMat.Generation, target.Generation)
			}
			log.Info("verifyGenerationOnChain rotation apply accepted (awaiting governance approval)",
				"symbol", symbol, "generation", target.Generation,
				"pubkey", hex.EncodeToString(target.pubBytes()))
		case errors.Is(serr, errRotationActivationNotConfigured):
			return &errGenerationDKGRefused{Symbol: symbol, Generation: nextMat.Generation,
				Reason: "rotationActivationHeight is not configured; cannot submit thresholdRotationApply to put the target generation on chain"}
		case isPermanentRotationSubmitError(serr):
			return &errGenerationDKGRefused{Symbol: symbol, Generation: nextMat.Generation,
				Reason: fmt.Sprintf("chain rejected thresholdRotationApply: %v", serr)}
		default:
			return fmt.Errorf("%s: rotation apply incomplete: %w", symbol, serr)
		}
	}
	return nil
}

// retryContext returns the client context, or a background context when no client is wired
// (unit tests that construct a bare service).
func (t *tssService) retryContext() context.Context {
	if t != nil && t.client != nil && t.client.ctx != nil {
		return t.client.ctx
	}
	return context.Background()
}

func (t *tssService) claimTargetRetryKey(key string) bool {
	t.targetRetryMu.Lock()
	defer t.targetRetryMu.Unlock()
	if t.targetRetryKeys == nil {
		t.targetRetryKeys = make(map[string]struct{})
	}
	if _, ok := t.targetRetryKeys[key]; ok {
		return false
	}
	t.targetRetryKeys[key] = struct{}{}
	return true
}

func (t *tssService) releaseTargetRetryKey(key string) {
	t.targetRetryMu.Lock()
	defer t.targetRetryMu.Unlock()
	delete(t.targetRetryKeys, key)
}

func (t *tssService) hasTargetRetryKey(key string) bool {
	t.targetRetryMu.Lock()
	defer t.targetRetryMu.Unlock()
	_, ok := t.targetRetryKeys[key]
	return ok
}

// sleepContext waits d or until ctx is cancelled; false on cancellation.
func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		d = rotationApplyRetryInterval
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// targetGenerationRecorded reports whether every symbol in deps has the target generation
// recorded on chain with matching public key material.
func (t *tssService) targetGenerationRecorded(target *generationKeyMaterial, deps generationRotationDeps) bool {
	if target == nil || deps.queryGenerations == nil {
		return false
	}
	for _, symbol := range deps.symbols {
		items, err := deps.queryGenerations(symbol)
		if err != nil {
			return false
		}
		found := false
		for _, it := range items {
			if it == nil || it.GetGeneration() != target.Generation {
				continue
			}
			if generationItemMatchesMaterial(it, target) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// runTargetGenerationApplyRetry keeps resubmitting an accepted-but-unrecorded target
// generation apply on the retry cadence until the chain records the target generation, a
// permanent refusal is returned, or ctx is cancelled. Duplicate-tx responses are already
// treated as idempotent accepted by verifyGenerationOnChainWith.
func (t *tssService) runTargetGenerationApplyRetry(ctx context.Context, target *generationKeyMaterial,
	deps generationRotationDeps) {
	if ctx == nil {
		ctx = context.Background()
	}
	if t.targetGenerationRecorded(target, deps) {
		return
	}
	interval := deps.applyRetryInterval()
	for {
		if !sleepContext(ctx, interval) {
			return
		}
		err := t.verifyGenerationOnChainWith(target, deps)
		if err != nil {
			var refusal *errGenerationDKGRefused
			if errors.As(err, &refusal) {
				log.Error("target generation apply retry refused", "generation", target.Generation, "err", err)
				return
			}
			log.Warn("target generation apply retry incomplete", "generation", target.Generation, "err", err)
		}
		if t.targetGenerationRecorded(target, deps) {
			log.Info("target generation recorded on chain, stopping background retry",
				"generation", target.Generation)
			return
		}
	}
}

// startTargetGenerationApplyRetry launches one background retry loop per symbol/target
// generation. The initial verify already returned success once the target apply was accepted;
// this keeps retrying accepted-but-unrecorded applies in the background without blocking
// startup on governance approval. Duplicate loops for the same symbol:generation are suppressed.
func (t *tssService) startTargetGenerationApplyRetry(target *generationKeyMaterial, deps generationRotationDeps) {
	if t == nil || target == nil {
		return
	}
	ctx := t.retryContext()
	for _, symbol := range deps.symbols {
		key := generationSubmitKey(symbol, target.Generation)
		if !t.claimTargetRetryKey(key) {
			log.Debug("target generation apply retry already running", "symbol", symbol,
				"generation", target.Generation)
			continue
		}
		symDeps := deps
		symDeps.symbols = []string{symbol}
		// Fresh throttle map for the background loop: it resubmits at the retry cadence and
		// records each accepted submission itself.
		symDeps.submittedApplies = make(map[string]time.Time)
		go func(key string, deps generationRotationDeps) {
			defer t.releaseTargetRetryKey(key)
			t.runTargetGenerationApplyRetry(ctx, target, deps)
		}(key, symDeps)
	}
}

// verifyGenerationOnChainLoop retries transient query/submission failures until the chain
// accepts the target generation; deterministic refusals are returned immediately. Once the
// target apply is accepted, a background loop keeps retrying until the chain records the
// generation (accepted is not terminal for a queued-but-unmined transaction).
func (t *tssService) verifyGenerationOnChainLoop(target *generationKeyMaterial) error {
	deps := generationRotationDeps{
		symbols:          t.client.shareCheckSymbols(),
		queryGenerations: t.client.queryChainGenerations,
		queryInfo:        t.client.queryCrossChainInfoBounded,
		submitDKG:        t.submitDKGToMainChain,
		submit:           t.client.submitMainChainTx,
		queryHeight:      t.client.getMainChainHeightBounded,
		submittedApplies: make(map[string]time.Time),
	}
	ctx := context.Background()
	if t.client != nil && t.client.ctx != nil {
		ctx = t.client.ctx
	}
	for {
		err := t.verifyGenerationOnChainWith(target, deps)
		if err == nil {
			t.startTargetGenerationApplyRetry(target, deps)
			return nil
		}
		var refusal *errGenerationDKGRefused
		if errors.As(err, &refusal) {
			return err
		}
		if ctx.Err() != nil {
			return err
		}
		log.Warn("verifyGenerationOnChain incomplete, retrying",
			"generation", target.Generation, "err", err)
		if !t.sleepRetry(generationDKGQueryRetryInterval) {
			return err
		}
	}
}

// ensureLoadedGenerationsOnChain checks that the configured target generation's key material
// is recorded on chain for every symbol. Missing symbols are established directly at the target
// generation with an initial CommitDKG anchored to BTC's latest recorded generation; existing
// lagging symbols are walked sequentially via thresholdRotationApply. Failed submissions are
// retried in the background until accepted.
func (t *tssService) ensureLoadedGenerationsOnChain() {
	submitted := make(map[string]time.Time)
	if err := t.ensureLoadedGenerationsOnChainDeps(t.client.shareCheckSymbols(),
		generationEnsureDeps{
			queryGenerations: t.client.queryChainGenerations,
			queryInfo:        t.client.queryCrossChainInfoBounded,
			submitDKG:        t.submitDKGToMainChain,
			submit:           t.client.submitMainChainTx,
			queryHeight:      t.client.getMainChainHeightBounded,
		}, submitted); err != nil {
		if IsWaitingForMainChainForkActivation(err) {
			log.Debug("ensureLoadedGenerationsOnChain waiting for main-chain fork activation, retrying periodically")
		} else {
			log.Error("ensureLoadedGenerationsOnChain incomplete, retrying periodically", "err", err)
		}
		go t.retryEnsureLoadedGenerationsOnChain(submitted)
	}
}

func (t *tssService) retryEnsureLoadedGenerationsOnChain(submitted map[string]time.Time) {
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
		err := t.ensureLoadedGenerationsOnChainDeps(t.client.shareCheckSymbols(),
			generationEnsureDeps{
				queryGenerations: t.client.queryChainGenerations,
				queryInfo:        t.client.queryCrossChainInfoBounded,
				submitDKG:        t.submitDKGToMainChain,
				submit:           t.client.submitMainChainTx,
				queryHeight:      t.client.getMainChainHeightBounded,
			}, submitted)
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
// and submission dependencies injected for tests.
func (t *tssService) ensureLoadedGenerationsOnChainWith(symbols []string,
	query func(symbol string) ([]*rtypes.CrossChainGenerationInfo, error),
	submit func(exec, action string, payload types.Message) (string, error),
	submitted map[string]time.Time) error {
	deps := generationEnsureDeps{
		queryGenerations: query,
		submit:           submit,
	}
	if t.client != nil {
		deps.queryInfo = t.client.queryCrossChainInfoBounded
		deps.submitDKG = t.submitDKGToMainChain
	}
	return t.ensureLoadedGenerationsOnChainDeps(symbols, deps, submitted)
}

func generationSubmitKey(symbol string, gen uint64) string {
	return fmt.Sprintf("%s:%d", symbol, gen)
}

// ensureLoadedGenerationsOnChainDeps is the implementation with all chain dependencies
// injected. submitted tracks symbol:generation applies already accepted in this process so a
// retry does not resubmit them before governance approval lands.
func (t *tssService) ensureLoadedGenerationsOnChainDeps(symbols []string,
	deps generationEnsureDeps, submitted map[string]time.Time) error {
	if submitted == nil {
		submitted = make(map[string]time.Time)
	}
	if deps.queryGenerations == nil {
		return fmt.Errorf("ensureLoadedGenerationsOnChain: generation query unavailable")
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
		items, err := deps.queryGenerations(symbol)
		if err != nil {
			if !errors.Is(err, errCrossChainInfoNotOnChain) {
				log.Warn("ensureLoadedGenerationsOnChain query failed, will retry",
					"symbol", symbol, "err", err)
				failures = append(failures, fmt.Errorf("%s: query: %w", symbol, err))
				continue
			}
			// The symbol has no CrossChainInfo yet (newly configured asset): establish the
			// initial record directly at the target generation (anchored to BTC).
			log.Warn("ensureLoadedGenerationsOnChain chain has no cross chain info, establishing initial CommitDKG",
				"symbol", symbol)
			if cerr := t.establishTargetGenerationOnChain(symbol, target,
				deps.queryGenerations, deps.queryInfo, deps.submitDKG); cerr != nil {
				log.Warn("ensureLoadedGenerationsOnChain establish initial cross chain info failed",
					"symbol", symbol, "err", cerr)
				failures = append(failures, fmt.Errorf("%s: initial CommitDKG: %w", symbol, cerr))
				continue
			}
			items, err = deps.queryGenerations(symbol)
			if err != nil {
				failures = append(failures, fmt.Errorf("%s: query after initial CommitDKG: %w", symbol, err))
				continue
			}
		}
		nextMat, targetPresent, perr := t.nextGenerationApplyMaterial(symbol, items, target)
		if perr != nil {
			log.Warn("ensureLoadedGenerationsOnChain generation plan refused", "symbol", symbol, "err", perr)
			failures = append(failures, perr)
			continue
		}
		if targetPresent {
			log.Info("ensureLoadedGenerationsOnChain target generation matches chain",
				"symbol", symbol, "generation", target.Generation)
			delete(submitted, generationSubmitKey(symbol, target.Generation))
			continue
		}
		if nextMat == nil {
			failures = append(failures, fmt.Errorf("%s: no local material for the next generation", symbol))
			continue
		}
		key := generationSubmitKey(symbol, nextMat.Generation)
		if rotationApplyThrottled(submitted, key, deps.clockNow(), deps.applyRetryInterval()) {
			log.Info("ensureLoadedGenerationsOnChain rotation apply awaiting governance approval",
				"symbol", symbol, "generation", nextMat.Generation)
			if nextMat.Generation != target.Generation {
				// Keep the retry loop alive so the next sequential generation is submitted
				// once governance approves this intermediate one.
				failures = append(failures, fmt.Errorf("%s: generation %d apply awaiting approval before target generation %d",
					symbol, nextMat.Generation, target.Generation))
			}
			continue
		}
		activation, aerr := t.rotationApplyActivation(items, deps.queryHeight)
		if aerr != nil {
			if errors.Is(aerr, errRotationActivationNotConfigured) {
				log.Warn("ensureLoadedGenerationsOnChain target generation is not on chain and "+
					"rotationActivationHeight is unset; submit thresholdRotationApply manually",
					"symbol", symbol, "generation", nextMat.Generation)
				failures = append(failures, fmt.Errorf("%s: %w", symbol, aerr))
				continue
			}
			log.Warn("ensureLoadedGenerationsOnChain rotation activation failed, will retry",
				"symbol", symbol, "generation", nextMat.Generation, "err", aerr)
			failures = append(failures, fmt.Errorf("%s: rotation activation: %w", symbol, aerr))
			continue
		}
		serr := t.submitRotationApplyForSymbols(nextMat, []string{symbol}, activation, deps.submit)
		if isDuplicateRotationSubmitError(serr) {
			serr = nil
		}
		if errors.Is(serr, errRotationActivationNotConfigured) {
			log.Warn("ensureLoadedGenerationsOnChain target generation is not on chain and "+
				"rotationActivationHeight is unset; submit thresholdRotationApply manually",
				"symbol", symbol, "generation", nextMat.Generation)
			failures = append(failures, fmt.Errorf("%s: %w", symbol, serr))
			continue
		}
		if serr != nil {
			if IsWaitingForMainChainForkActivation(serr) {
				log.Debug("ensureLoadedGenerationsOnChain submit rotation apply waiting for main-chain fork activation",
					"symbol", symbol, "generation", nextMat.Generation)
			} else {
				log.Error("ensureLoadedGenerationsOnChain submit rotation apply failed, will retry",
					"symbol", symbol, "generation", nextMat.Generation, "err", serr)
			}
			failures = append(failures, fmt.Errorf("%s: %w", symbol, serr))
			continue
		}
		submitted[key] = deps.clockNow()
		log.Info("ensureLoadedGenerationsOnChain rotation apply submitted (awaiting governance approval)",
			"symbol", symbol, "generation", nextMat.Generation)
		if nextMat.Generation != target.Generation {
			failures = append(failures, fmt.Errorf("%s: generation %d apply awaiting approval before target generation %d",
				symbol, nextMat.Generation, target.Generation))
		}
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
