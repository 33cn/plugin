package neutrino

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20"
	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/walletdb"
)

/*
 * 每用户 P2WSH BTC 充值地址（C2）。
 *
 * 派生规格是冻结的、纯函数：地址 = f(userID, tssPub)，userID 就是 chain33 充值地址串，
 * 链上执行器只凭 (depositAddress, CrossChainInfo.Pubkey) 重建同一个 program 来认定归属
 * （见 plugin/dapp/rgbx/types/p2wsh_deposit.go 与 executor/validate_proof.go）。
 * 因此**桥侧不需要任何"地址注册表"**：谁要地址就现算一个，算出来的永远是同一个。
 *
 * 桥唯一需要**记住**的东西是 watch 集（program ↔ userID）：钱包只有订阅了该脚本才能"看见"
 * 打进来的充值（analyzeTransaction 靠 program 反解归属），而 waddrmgr 对 watching-only 钱包
 * **不保存 witnessScript 本身**（见 waddrmgr.ImportWitnessScript 的注释），所以映射只能自己留一份。
 * 这份映射**不是权威**（权威是链上派生判定），丢了只会漏认充值、不会认错账，重建也只需用户再要一次地址。
 *
 * watch 集随用户数增长，代价与界（C0 §6④）：
 *   - 每 import 一个脚本 = 往 neutrino 的 watch 列表里加一个 34 字节 program（内存 + 每块 filter 匹配
 *     的常数项），**不增加任何逐地址的 RPC**（Go 侧走 neutrino 的本地 filter 匹配，不是侧车那种逐脚本
 *     searchrawtransactions）；
 *   - 真正的大头是**首次 import 触发的那次 rescan**：rescan 未在跑时 NotifyReceived 会从钱包生日起
 *     回扫一遍（在跑时只是 AddAddrs，不重扫）。所以"按需发放"的隐含成本 = 每个新用户一次 rescan；
 *     N 个用户分散发放 = N 次 rescan，批量发放（或先发地址后集中 import）能把它们并进一次。
 *   - 界：maxWatchedDepositScripts（配置键）是显式上限，超限**拒绝发新地址**（明确失败优于
 *     静默变慢/静默漏认）。默认 1e4；实测口径见 C2 汇报（本仓无 E2E 数据，量级判断：1e4 个 program
 *     的 watch 列表对 neutrino 的 filter 匹配是常数级开销，瓶颈在 rescan 次数而非集合大小）。
 */

const (
	// defaultMaxWatchedDepositScripts watch 集默认上限（配置键未设或为 0 时生效）。
	defaultMaxWatchedDepositScripts = 10000
	// depositScriptBucket 用户充值脚本 watch 集的持久化 bucket：
	//   - 有钱包的节点（官方节点）：btcwallet.db —— 与脚本导入共用一个 bolt 事务，发放地址只需
	//     一次提交（O6）；
	//   - 没有钱包的节点：neutrino.db —— 它们不 watch，只需持有登记供签名核对。
	// key = pkScript hex（脚本是 watch 与去重的主键，同一 user+kind 的多代脚本并存），
	// value = depositScriptRecord JSON（userID / kind / generation / pkScript）。
	depositScriptBucket = "rgbx-deposit-scripts"

	// depositScriptKindBtc 用户 BTC 充值脚本（扫集/watch 对象）。
	depositScriptKindBtc uint32 = 0
	// depositScriptKindRgbSeal 每用户 RGB seal 脚本（承载 RGB 状态，**不参与扫集**）。
	// 与链上 rgbx/types.RgbSealScriptVersionV1 的语义对应。
	depositScriptKindRgbSeal uint32 = 1
	// waddrmgrNamespaceKey 与 btcwallet wallet 包内同名常量一致（那边是私有的），
	// 导入脚本必须写进同一个命名空间。
	waddrmgrNamespaceKey = "waddrmgr"
	// depositScriptSyncTimeout 一次 watch 集下发的超时。1e4 条的集合也就百 KB 量级，给足余量。
	depositScriptSyncTimeout = 60 * time.Second
	// depositScriptSyncInterval 跨节点补齐的轮询间隔（见 syncDepositScriptsWithSidecar）。
	// 收敛延迟的期望值约为该间隔的一半；扫集/提现本身按需重试，所以这里不需要更密。
	depositScriptSyncInterval = 30 * time.Second
)

// depositScriptSet 用户脚本登记集：program(pkScript) ↔ (userID, kind) 双向索引。
//
// 每个用户有两条脚本（kind=BTC 充值 / kind=RGB seal），它们都是 TSS 群钥控制的 P2WSH，但用途
// 不同：BTC 充值脚本是扫集对象，RGB seal 脚本承载 RGB 状态、花它必须走 RGB 转移。读多写少
// （每条钱包通知读、发放地址时写），自持锁。
type depositScriptSet struct {
	mu        sync.RWMutex
	byProgram map[string]depositScriptEntry            // pkScript hex → entry (script identity)
	byUser    map[depositScriptKey]map[string]struct{} // (userID, kind) → set of pkScript hex
}

// depositScriptKey 一个用户在某一类别下的登记键。
type depositScriptKey struct {
	userID string
	kind   uint32
}

func newDepositScriptSet() *depositScriptSet {
	return &depositScriptSet{
		byProgram: make(map[string]depositScriptEntry),
		byUser:    make(map[depositScriptKey]map[string]struct{}),
	}
}

// lookupScript 按输出脚本与类别反解 userID。
func (s *depositScriptSet) lookupScript(pkScript []byte, kind uint32) (string, bool) {
	if s == nil {
		return "", false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.byProgram[hex.EncodeToString(pkScript)]
	if !ok || entry.kind != kind {
		return "", false
	}
	return entry.userID, true
}

// lookupUser 按输出脚本反解 **BTC 充值**归属（= chain33 充值地址串）。
// **这是 BTC 充值归因的唯一判据**：能反解出 userID，说明这笔输出付给了按
// (userID, tssPub) 派生出的充值脚本。RGB seal 脚本不会在这里命中 —— 打到它上面的普通
// BTC 不是充值。
func (s *depositScriptSet) lookupUser(pkScript []byte) (string, bool) {
	return s.lookupScript(pkScript, depositScriptKindBtc)
}

// lookupDepositEntry 按输出脚本反解 **BTC 充值**登记条目（含 generation；同用户多代脚本各自命中）。
func (s *depositScriptSet) lookupDepositEntry(pkScript []byte) (depositScriptEntry, bool) {
	if s == nil {
		return depositScriptEntry{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.byProgram[hex.EncodeToString(pkScript)]
	if !ok || entry.kind != depositScriptKindBtc {
		return depositScriptEntry{}, false
	}
	return entry, true
}

// lookupRgbSealUser 按输出脚本反解 **RGB seal** 归属。
func (s *depositScriptSet) lookupRgbSealUser(pkScript []byte) (string, bool) {
	return s.lookupScript(pkScript, depositScriptKindRgbSeal)
}

// lookupAnyUser 按输出脚本反解归属（任意类别），返回 userID 与类别。
func (s *depositScriptSet) lookupAnyUser(pkScript []byte) (string, uint32, bool) {
	if s == nil {
		return "", 0, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.byProgram[hex.EncodeToString(pkScript)]
	if !ok {
		return "", 0, false
	}
	return entry.userID, entry.kind, true
}

// watchedKind 该 userID 的某一类别脚本是否至少登记了一条（任意代次）。
func (s *depositScriptSet) watchedKind(userID string, kind uint32) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.byUser[depositScriptKey{userID: userID, kind: kind}]) > 0
}

// watchedScript 该 pkScript 是否已经登记（脚本主键去重；同 user+kind 的多代脚本各自独立）。
func (s *depositScriptSet) watchedScript(pkScript []byte) bool {
	if s == nil || len(pkScript) == 0 {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.byProgram[hex.EncodeToString(pkScript)]
	return ok
}

// watched 该 userID 的 BTC 充值脚本是否已经在 watch 集里。
func (s *depositScriptSet) watched(userID string) bool {
	return s.watchedKind(userID, depositScriptKindBtc)
}

// size watch 集里 **BTC 充值脚本**的条目数（= 受 maxWatchedDepositScripts 约束的用户数）。
// RGB seal 脚本不 import 钱包、也不触发 rescan，不占这个上限。
func (s *depositScriptSet) size() int {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, entry := range s.byProgram {
		if entry.kind == depositScriptKindBtc {
			n++
		}
	}
	return n
}

// totalSize 登记的总条目数（两类脚本合计，仅用于日志/对账）。
func (s *depositScriptSet) totalSize() int {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.byProgram)
}

// addEntry 记入一条登记（幂等）。
func (s *depositScriptSet) addEntry(entry depositScriptEntry) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byProgram == nil {
		s.byProgram = make(map[string]depositScriptEntry)
	}
	if s.byUser == nil {
		s.byUser = make(map[depositScriptKey]map[string]struct{})
	}
	program := hex.EncodeToString(entry.pkScript)
	s.byProgram[program] = entry
	key := depositScriptKey{userID: entry.userID, kind: entry.kind}
	if s.byUser[key] == nil {
		s.byUser[key] = make(map[string]struct{})
	}
	s.byUser[key][program] = struct{}{}
}

// add 记入一条 BTC 充值脚本（兼容既有调用）。
func (s *depositScriptSet) add(userID string, pkScript []byte) {
	s.addEntry(depositScriptEntry{userID: userID, kind: depositScriptKindBtc, pkScript: pkScript})
}

// entries 返回登记集的全部条目（两类脚本），供下发/对账用。
func (s *depositScriptSet) entries() []depositScriptEntry {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]depositScriptEntry, 0, len(s.byProgram))
	for _, entry := range s.byProgram {
		out = append(out, entry)
	}
	return out
}

// btcEntries 返回 BTC 充值脚本条目（地址索引发现用；RGB seal 绝不能当充值扫进来）。
func (s *depositScriptSet) btcEntries() []depositScriptEntry {
	all := s.entries()
	out := make([]depositScriptEntry, 0, len(all))
	for _, entry := range all {
		if entry.kind == depositScriptKindBtc {
			out = append(out, entry)
		}
	}
	return out
}

// depositScriptEntry 登记集的一条（userID + 类别 + 代次 + 该用户的 34 字节 P2WSH program）。
type depositScriptEntry struct {
	userID        string
	kind          uint32
	generation    uint64
	pkScript      []byte
	witnessScript []byte
}

// depositScriptRecord 是 watch 集持久化的值（键为 pkScript hex）。generation 记录该脚本由哪一代
// 群公钥派生，重启载入/跨节点校验时按它选对应代公钥，不用 active 代冒充。
type depositScriptRecord struct {
	UserID     string `json:"userID"`
	Kind       uint32 `json:"kind"`
	Generation uint64 `json:"generation"`
	PkScript   string `json:"pkScript"`
}

// depositScriptStorageKey 持久化键：脚本的 pkScript hex。脚本是 watch 与去重的主键。
func depositScriptStorageKey(pkScript []byte) []byte {
	return []byte(hex.EncodeToString(pkScript))
}

// encodeDepositScriptEntry 返回一条登记的持久化键与值。
func encodeDepositScriptEntry(e depositScriptEntry) ([]byte, []byte, error) {
	if len(e.pkScript) == 0 {
		return nil, nil, fmt.Errorf("deposit script %s kind %d has empty pkScript", e.userID, e.kind)
	}
	raw, err := json.Marshal(depositScriptRecord{
		UserID:     e.userID,
		Kind:       e.kind,
		Generation: e.generation,
		PkScript:   hex.EncodeToString(e.pkScript),
	})
	if err != nil {
		return nil, nil, err
	}
	return depositScriptStorageKey(e.pkScript), raw, nil
}

// depositTssPubKey 本地 DKG 群公钥（33 字节压缩）。取不到（DKG 还没完成）返回 nil。
//
// 直接读 tss 服务而不是缓存到 wallet：tssPublicKey 只在 DKG 完成时写一次，且写在
// dkgCompleted 置位之前，而发放地址/监听交易都发生在 dkgCompleted 之后（client.Start 里
// waitDKGCompleted → bw.start → HTTP/通知循环）。
func (n *neutrinoClient) depositTssPubKey() []byte {
	if n == nil || n.tss == nil {
		return nil
	}
	if active := n.tss.activeMaterial(); active != nil && active.PublicKey != nil {
		return active.PublicKey.SerializeCompressed()
	}
	if n.tss.tssPublicKey == nil {
		return nil
	}
	return n.tss.tssPublicKey.SerializeCompressed()
}

// depositTssGeneration returns the active generation number (the generation new registrations
// use). Legacy single-generation services report 0.
func (n *neutrinoClient) depositTssGeneration() uint64 {
	if n == nil || n.tss == nil {
		return 0
	}
	if active := n.tss.activeMaterial(); active != nil {
		return active.Generation
	}
	return n.tss.currentGen
}

// depositTssMaterialForGeneration returns the local key material for one exact generation.
// It never substitutes the active generation: callers validating an on-chain registration must
// fail closed when the local keyring lacks that generation.
func (n *neutrinoClient) depositTssMaterialForGeneration(generation uint64) *generationKeyMaterial {
	if n == nil || n.tss == nil {
		return nil
	}
	for _, m := range n.tss.allGenerationMaterials() {
		if m.Generation == generation && len(m.pubBytes()) > 0 {
			return m
		}
	}
	return nil
}

// depositTssMaterials returns every locally held generation's material (deduped by pubkey).
func (n *neutrinoClient) depositTssMaterials() []*generationKeyMaterial {
	if n == nil || n.tss == nil {
		return nil
	}
	var out []*generationKeyMaterial
	seen := make(map[string]bool)
	for _, m := range n.tss.allGenerationMaterials() {
		pub := m.pubBytes()
		if len(pub) == 0 {
			continue
		}
		key := hex.EncodeToString(pub)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, m)
	}
	return out
}

// depositTssPubKeys returns every locally held generation's group pubkey (current and
// historical). Loading/merging deposit scripts tries each one so old-generation user scripts
// remain recognised inside the transition window.
func (n *neutrinoClient) depositTssPubKeys() [][]byte {
	var out [][]byte
	for _, m := range n.depositTssMaterials() {
		out = append(out, m.pubBytes())
	}
	if len(out) == 0 {
		if pub := n.depositTssPubKey(); len(pub) > 0 {
			out = append(out, pub)
		}
	}
	return out
}

// deriveMatchingDepositEntry finds the generation pubkey whose derivation matches the stored
// or remote pkScript. Returns the derived entry (with generation and witnessScript) and the
// matching pubkey.
func (n *neutrinoClient) deriveMatchingDepositEntry(userID string, kind uint32, pkScript []byte) (depositScriptEntry, []byte, error) {
	var lastErr error
	for _, m := range n.depositTssMaterials() {
		pub := m.pubBytes()
		derived, err := deriveDepositEntry(userID, kind, pub, m.Generation)
		if err != nil {
			lastErr = err
			continue
		}
		if bytes.Equal(derived.pkScript, pkScript) {
			return derived, pub, nil
		}
		lastErr = fmt.Errorf("derivation does not match stored pkScript")
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no local tss pubkey available")
	}
	return depositScriptEntry{}, nil, lastErr
}

// deriveDepositEntryForGeneration derives one script for an exact generation and verifies it
// matches pkScript (when given). It fails closed if the local keyring lacks that generation.
func (n *neutrinoClient) deriveDepositEntryForGeneration(userID string, kind uint32, generation uint64, pkScript []byte) (depositScriptEntry, error) {
	m := n.depositTssMaterialForGeneration(generation)
	if m == nil {
		return depositScriptEntry{}, fmt.Errorf("local keyring has no material for tss generation %d", generation)
	}
	derived, err := deriveDepositEntry(userID, kind, m.pubBytes(), generation)
	if err != nil {
		return depositScriptEntry{}, err
	}
	if len(pkScript) > 0 && !bytes.Equal(derived.pkScript, pkScript) {
		return depositScriptEntry{}, fmt.Errorf("derived pkScript does not match generation %d stored script", generation)
	}
	return derived, nil
}

// depositRegistration is one on-chain registration (ListDepositRegistrations item) converted
// to bytes. The generation and pkScript are authoritative and are validated against the local
// keyring material of that exact generation.
type depositRegistration struct {
	userID      string
	generation  uint64
	pkScript    []byte
	rgbPkScript []byte
}

// deriveRegistrationEntries validates a chain registration against the matching generation's
// local keyring material and derives both user scripts. It never falls back to the active
// generation: a missing generation fails closed so the registry retries.
func (n *neutrinoClient) deriveRegistrationEntries(reg depositRegistration) (depositScriptEntry, depositScriptEntry, error) {
	if err := validateDepositUserID(reg.userID); err != nil {
		return depositScriptEntry{}, depositScriptEntry{}, err
	}
	if len(reg.pkScript) == 0 {
		return depositScriptEntry{}, depositScriptEntry{}, fmt.Errorf("registration for %s has empty pkScript", reg.userID)
	}
	mat := n.depositTssMaterialForGeneration(reg.generation)
	if mat == nil {
		return depositScriptEntry{}, depositScriptEntry{}, fmt.Errorf("local keyring has no material for tss generation %d", reg.generation)
	}
	btcEntry, rgbEntry, err := deriveUserDepositScripts(reg.userID, mat.pubBytes(), reg.generation)
	if err != nil {
		return depositScriptEntry{}, depositScriptEntry{}, err
	}
	if !bytes.Equal(btcEntry.pkScript, reg.pkScript) {
		return depositScriptEntry{}, depositScriptEntry{}, fmt.Errorf(
			"registration for %s generation %d: chain pkScript %s does not match local derivation %s",
			reg.userID, reg.generation, hex.EncodeToString(reg.pkScript), hex.EncodeToString(btcEntry.pkScript))
	}
	if len(reg.rgbPkScript) > 0 && !bytes.Equal(rgbEntry.pkScript, reg.rgbPkScript) {
		return depositScriptEntry{}, depositScriptEntry{}, fmt.Errorf(
			"registration for %s generation %d: chain rgbPkScript %s does not match local derivation %s",
			reg.userID, reg.generation, hex.EncodeToString(reg.rgbPkScript), hex.EncodeToString(rgbEntry.pkScript))
	}
	return btcEntry, rgbEntry, nil
}

// maxWatchedDepositScripts watch 集上限（配置未设则用默认值）。
func (n *neutrinoClient) maxWatchedDepositScripts() int {
	if n == nil || n.cfg.MaxWatchedDepositScripts <= 0 {
		return defaultMaxWatchedDepositScripts
	}
	return n.cfg.MaxWatchedDepositScripts
}

// ensureUserDepositScript 按需把一个用户的 P2WSH 充值脚本纳入 watch 集，返回该用户的 BTC 充值地址。
//
// 幂等：同一 userID 重复请求只 import 一次，返回同一个地址（派生是纯函数）。
// 失败一律返回 error（不返回"尽力而为"的地址）：地址发出去就意味着用户会往那儿打钱。
func (b *btcWallet) ensureUserDepositScript(userID string) (string, error) {
	if err := validateDepositUserID(userID); err != nil {
		return "", err
	}
	pub := b.client.depositTssPubKey()
	if len(pub) == 0 {
		return "", fmt.Errorf("local tss group pubkey is not ready (dkg not completed)")
	}
	generation := b.client.depositTssGeneration()
	// 先算脚本：派生失败（userID 超长 / pubkey 非法）就没有必要动 watch 集。
	btcEntry, rgbEntry, err := deriveUserDepositScripts(userID, pub, generation)
	if err != nil {
		return "", err
	}
	return b.ensureDerivedUserDepositScripts(userID, btcEntry, rgbEntry)
}

// ensureRegisteredDepositScript registers the scripts described by one on-chain registration.
// The pubkey comes from the registration's own generation; a missing generation fails closed so
// the registry processor retries instead of substituting the active generation.
func (b *btcWallet) ensureRegisteredDepositScript(reg depositRegistration) (string, error) {
	btcEntry, rgbEntry, err := b.client.deriveRegistrationEntries(reg)
	if err != nil {
		return "", err
	}
	return b.ensureDerivedUserDepositScripts(reg.userID, btcEntry, rgbEntry)
}

// ensureDerivedUserDepositScripts adds the derived current-generation scripts to the watch set.
// Dedupe is per script (pkScript), so a user's earlier-generation scripts stay registered while
// the new generation's scripts are added alongside them.
func (b *btcWallet) ensureDerivedUserDepositScripts(userID string, btcEntry, rgbEntry depositScriptEntry) (string, error) {
	addr, err := btcutil.NewAddressWitnessScriptHash(sha256Sum(btcEntry.witnessScript), &b.chainParams)
	if err != nil {
		return "", fmt.Errorf("derive deposit address: %w", err)
	}
	needBtc := !b.client.deposits.watchedScript(btcEntry.pkScript)
	needRgb := !b.client.deposits.watchedScript(rgbEntry.pkScript)
	if !needBtc && !needRgb {
		return addr.EncodeAddress(), nil
	}
	// 只有新增 BTC 充值脚本才占 watch 集上限：它会被导入钱包并触发一次 rescan。RGB seal 脚本
	// 只登记给侧车（PSBT 填充用），不 import 钱包。
	if needBtc {
		if size, limit := b.client.deposits.size(), b.client.maxWatchedDepositScripts(); size >= limit {
			return "", fmt.Errorf("deposit watch set is full (%d >= maxWatchedDepositScripts %d), "+
				"refusing to hand out a new deposit address: a script the wallet does not watch would make the "+
				"user's BTC invisible to the bridge", size, limit)
		}
		entries := []depositScriptEntry{btcEntry}
		if needRgb {
			entries = append(entries, rgbEntry)
		}
		if _, err := b.importAndSaveDepositScripts(userID, entries); err != nil {
			return "", err
		}
	} else if needRgb {
		// 老记录只有 BTC 脚本：补登记 RGB seal 脚本（不 import 钱包）。
		if err := b.client.saveDepositScripts([]depositScriptEntry{rgbEntry}); err != nil {
			return "", fmt.Errorf("persist rgb seal script: %w", err)
		}
	}
	if needBtc {
		b.client.deposits.addEntry(btcEntry)
	}
	if needRgb {
		b.client.deposits.addEntry(rgbEntry)
	}
	log.Info("ensureUserDepositScript watch set grown", "userID", userID, "address", addr.EncodeAddress(),
		"generation", btcEntry.generation,
		"btcAdded", needBtc, "rgbSealAdded", needRgb,
		"watchSetSize", b.client.deposits.size(), "totalScripts", b.client.deposits.totalSize(),
		"limit", b.client.maxWatchedDepositScripts())
	// 立刻下发（不等下一轮轮询）：地址已经发给用户了，签名节点/侧车越早拿到登记，
	// 那笔充值上账后能立刻被花掉。
	b.client.syncDepositScriptsWithSidecar()
	return addr.EncodeAddress(), nil
}

// deriveUserDepositScripts 从 (userID, tssPub) 派生用户的 BTC 充值脚本与 RGB seal 脚本。
// 两者都是 TSS 控制的 v0 P2WSH，但脚本标签不同（RGB 带 "rgb-seal:" 域前缀），地址必然不同。
func deriveUserDepositScripts(userID string, pub []byte, generation uint64) (depositScriptEntry, depositScriptEntry, error) {
	btcEntry, err := deriveDepositEntry(userID, depositScriptKindBtc, pub, generation)
	if err != nil {
		return depositScriptEntry{}, depositScriptEntry{}, err
	}
	rgbEntry, err := deriveDepositEntry(userID, depositScriptKindRgbSeal, pub, generation)
	if err != nil {
		return depositScriptEntry{}, depositScriptEntry{}, err
	}
	return btcEntry, rgbEntry, nil
}

// deriveDepositEntry 按类别派生一条登记（witnessScript + pkScript）。
func deriveDepositEntry(userID string, kind uint32, pub []byte, generation uint64) (depositScriptEntry, error) {
	var witnessScript, pkScript []byte
	var err error
	switch kind {
	case depositScriptKindBtc:
		witnessScript, err = rtypes.DeriveDepositWitnessScript(userID, pub)
		if err != nil {
			return depositScriptEntry{}, fmt.Errorf("derive deposit witness script: %w", err)
		}
		pkScript, err = rtypes.DeriveDepositPkScript(userID, pub)
		if err != nil {
			return depositScriptEntry{}, fmt.Errorf("derive deposit pk script: %w", err)
		}
	case depositScriptKindRgbSeal:
		witnessScript, err = rtypes.DeriveRgbSealWitnessScript(userID, pub)
		if err != nil {
			return depositScriptEntry{}, fmt.Errorf("derive rgb seal witness script: %w", err)
		}
		pkScript, err = rtypes.DeriveRgbSealPkScript(userID, pub)
		if err != nil {
			return depositScriptEntry{}, fmt.Errorf("derive rgb seal pk script: %w", err)
		}
	default:
		return depositScriptEntry{}, fmt.Errorf("unknown deposit script kind %d", kind)
	}
	return depositScriptEntry{userID: userID, kind: kind, generation: generation,
		pkScript: pkScript, witnessScript: witnessScript}, nil
}

// validateDepositUserID 校验充值 userID：必须是 chain33 地址串（它同时是 P2WSH 派生里的 userID）。
//
// 与链上 checkDeposit 同一口径：拒绝 UTXO 形态（<btc txid>:<idx>，旧 fromUtxo 承诺路径的遗留），
// 并要求 address.CheckAddress 通过 —— 链上会用这个串去派生脚本，串写错了钱就落到没人认领的脚本里。
func validateDepositUserID(userID string) error {
	if userID == "" {
		return fmt.Errorf("empty deposit user id")
	}
	if rtypes.IsUtxoAddress(userID) {
		return fmt.Errorf("deposit user id must be a chain33 address, not a utxo form (%s)", userID)
	}
	if address.CheckAddress(userID, -1) != nil {
		return fmt.Errorf("invalid chain33 address: %s", userID)
	}
	return nil
}

// importAndSaveDepositScript 把用户充值脚本导入钱包地址管理器，并在**同一个 bolt 事务**里记下
// userID → pkScript 的映射（O6）。一次提交保证"钱包在 watch"与"桥记得它属于谁"不会只落一半：
// 任一写入失败整笔事务回滚，地址就不会发给用户。
//
// 订阅（NotifyReceived）在事务提交之后：它不在磁盘上，失败时返回错误、地址不发放，重启后由
// loadDepositScripts 重新导入并订阅。
func (b *btcWallet) importAndSaveDepositScript(userID string, witnessScript, pkScript []byte) (btcutil.Address, error) {
	return b.importAndSaveDepositScripts(userID, []depositScriptEntry{{
		userID: userID, kind: depositScriptKindBtc, pkScript: pkScript, witnessScript: witnessScript,
	}})
}

// importAndSaveDepositScripts 导入该用户的 BTC 充值脚本（kind=BTC，其余类别只登记），并在同一
// bolt 事务里写入全部登记。地址由 BTC 脚本的 witnessScript 重新算出来返回。
func (b *btcWallet) importAndSaveDepositScripts(userID string, entries []depositScriptEntry) (btcutil.Address, error) {
	if err := validateDepositUserID(userID); err != nil {
		return nil, err
	}
	manager, err := b.ensureScopedKeyManager(waddrmgr.KeyScopeBIP0084)
	if err != nil {
		return nil, fmt.Errorf("fetch bip84 scoped key manager: %w", err)
	}
	bs := b.Wallet.Manager.SyncedTo()
	var addr btcutil.Address
	err = walletdb.Update(b.db, func(tx walletdb.ReadWriteTx) error {
		ns := tx.ReadWriteBucket([]byte(waddrmgrNamespaceKey))
		if ns == nil {
			return fmt.Errorf("waddrmgr namespace not found in wallet db")
		}
		// 登记先写：它失败时导入还没发生，连地址管理器的内存缓存都不会被污染（导入会先更新
		// 缓存再依赖事务提交）。导入失败则整笔回滚，登记也不会留下。
		bucket, berr := tx.CreateTopLevelBucket([]byte(depositScriptBucket))
		if berr != nil {
			return berr
		}
		for _, entry := range entries {
			key, value, eerr := encodeDepositScriptEntry(entry)
			if eerr != nil {
				return eerr
			}
			if berr := bucket.Put(key, value); berr != nil {
				return berr
			}
			if entry.kind != depositScriptKindBtc {
				continue
			}
			// witnessVersion=0（v0 P2WSH）、isSecretScript=false：watch-only 钱包只能以非机密脚本
			// 导入（脚本用公开密钥加密存储；watching-only 下 waddrmgr 不保留 witnessScript 原文，
			// 需要时由 (userID, tssPub) 重新派生，见本文件开头）。
			managed, ierr := manager.ImportWitnessScript(ns, entry.witnessScript, &bs, 0, false)
			switch {
			case ierr == nil:
				addr = managed.Address()
			case waddrmgr.IsError(ierr, waddrmgr.ErrDuplicateAddress):
				// 已导入过：重新算出地址（P2WSH 地址 = bech32(sha256(witnessScript))，与派生同源）。
				derived, derr := btcutil.NewAddressWitnessScriptHash(sha256Sum(entry.witnessScript), &b.chainParams)
				if derr != nil {
					return fmt.Errorf("rebuild deposit address after duplicate import: %w", derr)
				}
				addr = derived
			default:
				return ierr
			}
		}
		if addr == nil {
			return fmt.Errorf("no BTC deposit entry to import for %s", userID)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("import and register deposit script: %w", err)
	}
	if err := b.notifyAddrs([]btcutil.Address{addr}); err != nil {
		return nil, fmt.Errorf("subscribe deposit address: %w", err)
	}
	return addr, nil
}

// importDepositWitnessScripts 批量导入用户充值脚本，并**只订阅一次**（NotifyReceived 一次一批）。
//
// 为什么批量：rescan 未在跑时每次 NotifyReceived 都会触发一次回扫，N 个脚本分 N 次调用就是 N 次
// 回扫（C2 注释里的"按需发放的隐含成本 = 每个新用户一次 rescan"）。跨节点补齐一次可能带回来成
// 百上千条（见 syncDepositScriptsWithSidecar），逐条调用会把代价放大 N 倍。
func (b *btcWallet) importDepositWitnessScripts(witnessScripts [][]byte) ([]btcutil.Address, error) {
	if len(witnessScripts) == 0 {
		return nil, nil
	}
	manager, err := b.ensureScopedKeyManager(waddrmgr.KeyScopeBIP0084)
	if err != nil {
		return nil, fmt.Errorf("fetch bip84 scoped key manager: %w", err)
	}
	bs := b.Wallet.Manager.SyncedTo()
	addrs := make([]btcutil.Address, 0, len(witnessScripts))
	err = walletdb.Update(b.db, func(tx walletdb.ReadWriteTx) error {
		ns := tx.ReadWriteBucket([]byte(waddrmgrNamespaceKey))
		if ns == nil {
			return fmt.Errorf("waddrmgr namespace not found in wallet db")
		}
		for _, witnessScript := range witnessScripts {
			// witnessVersion=0（v0 P2WSH）、isSecretScript=false：watch-only 钱包只能以非机密脚本
			// 导入（脚本用公开密钥加密存储；watching-only 下 waddrmgr 不保留 witnessScript 原文，
			// 需要时由 (userID, tssPub) 重新派生，见本文件开头）。
			managed, ierr := manager.ImportWitnessScript(ns, witnessScript, &bs, 0, false)
			switch {
			case ierr == nil:
				addrs = append(addrs, managed.Address())
			case waddrmgr.IsError(ierr, waddrmgr.ErrDuplicateAddress):
				// 已导入过：重新算出地址（P2WSH 地址 = bech32(sha256(witnessScript))，与派生同源）。
				derived, derr := btcutil.NewAddressWitnessScriptHash(sha256Sum(witnessScript), &b.chainParams)
				if derr != nil {
					return fmt.Errorf("rebuild deposit address after duplicate import: %w", derr)
				}
				addrs = append(addrs, derived)
			default:
				return ierr
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("import deposit witness scripts: %w", err)
	}
	if err := b.notifyAddrs(addrs); err != nil {
		return nil, fmt.Errorf("subscribe %d deposit addresses: %w", len(addrs), err)
	}
	return addrs, nil
}

// notifyAddrs 通知链客户端订阅地址（默认走 chainClient.NotifyReceived，测试可注入）。
func (b *btcWallet) notifyAddrs(addrs []btcutil.Address) error {
	if b.notifyFn != nil {
		return b.notifyFn(addrs)
	}
	if b.chainClient == nil {
		return fmt.Errorf("chain client not started")
	}
	err := b.chainClient.NotifyReceived(addrs)
	if err == nil {
		return nil
	}
	// btcwallet never clears its scanning state after the initial rescan ends, so a later
	// NotifyReceived tries to update a finished rescan and neutrino rejects it. The address is
	// already in the wallet database; restarting the rescan from the wallet's synced tip brings
	// all watched addresses (including the new one) back into a live rescan.
	if !strings.Contains(err.Error(), "Rescan is already done and cannot be updated") {
		return err
	}
	log.Warn("NotifyReceived rejected because the rescan is already done; restarting wallet rescan", "err", err)
	if rerr := b.restartWalletRescanErr(); rerr != nil {
		return fmt.Errorf("restart wallet rescan after NotifyReceived: %w (notify error: %v)", rerr, err)
	}
	return nil
}

// loadDepositScripts 从本节点的持久化 bucket 载入 watch 集，并**按当前群公钥重新派生**每条记录的 program：
// 对不上（旧世代 DKG 的残留 / 记录损坏）就跳过并告警 —— 那种脚本上的 BTC 已经不可花费
// （群公钥一变所有地址作废，见 C0 §1.6），继续 watch 只会把不可认领的充值误认成充值。
//
// bucket 在本节点的主库（有钱包的节点是 btcwallet.db，其余节点是 neutrino.db）。
//
// 载入时**顺带重新导入**钱包地址管理器（幂等）：脚本的权威存放处是 btcwallet.db，而登记与
// 钱包可能不同步（钱包恢复/重建），重新导入让"记在集合里的脚本一定真的被 watch"这条不变式自愈，
// 代价只是启动时一次 AddAddrs（rescan 已在跑时）或一次 rescan。
func (n *neutrinoClient) loadDepositScripts() {
	if len(n.depositTssPubKeys()) == 0 || n.deposits == nil {
		return
	}
	primary := n.depositRegistryDB()
	if primary == nil {
		return
	}
	stored, err := readDepositScriptEntries(primary)
	if err != nil {
		log.Error("loadDepositScripts read bucket", "err", err)
		return
	}
	entries := stored
	skipped := 0
	// 本轮新载入的脚本（钱包不在 watch 的节点只维护登记，不导入）。
	var loaded [][]byte
	var adds []depositScriptEntry
	for _, e := range entries {
		program := hex.EncodeToString(e.pkScript)
		derived, derr := n.deriveDepositEntryForGeneration(e.userID, e.kind, e.generation, e.pkScript)
		if derr != nil || hex.EncodeToString(derived.pkScript) != program {
			skipped++
			log.Warn("loadDepositScripts stale watch entry (generation derivation mismatch), skip",
				"userID", e.userID, "kind", e.kind, "generation", e.generation,
				"storedProgram", program, "err", derr)
			continue
		}
		// 只有真的在 watch 的节点才需要把 **BTC 充值脚本**导入钱包：非官方节点不跑交易监听，
		// 导入了也看不见东西（而且它的链客户端没启动，NotifyReceived 会失败）。RGB seal 脚本
		// 只用于 PSBT 的 witnessScript，不 import 钱包。
		if n.depositImporter != nil && e.kind == depositScriptKindBtc {
			loaded = append(loaded, derived.witnessScript)
		}
		adds = append(adds, derived)
	}
	// 一次导入 + 一次订阅（见 importDepositWitnessScripts 的注释：逐条调用 = 逐条 rescan）。
	if len(loaded) > 0 {
		if err := n.depositImporter(loaded); err != nil {
			log.Error("loadDepositScripts re-import failed, keep the watch set unchanged",
				"count", len(loaded), "err", err)
			return
		}
	}
	for _, a := range adds {
		n.deposits.addEntry(a)
	}
	log.Info("loadDepositScripts done", "btcScripts", n.deposits.size(), "totalScripts", n.deposits.totalSize(),
		"skipped", skipped, "walletWatching", n.depositImporter != nil)
	// 标记载入完成（只在真的跑完这一轮时置位）：轮询那边据此避免重复导入（见 depositScriptSyncWorker）。
	// 中途失败（读库/导入出错，上面已 return）不置位 —— 下一轮轮询会再试一次。
	n.depositsLoaded.Store(true)
	// 启动即下发一次：本节点可能不是发放地址的那个（重启前在别处发过），下发顺带把侧车持有的
	// 并集拉回来（见 syncDepositScriptsWithSidecar）。
	n.syncDepositScriptsWithSidecar()
}

// sidecarClient 侧车客户端（未配置/未连接返回 nil）。
func (n *neutrinoClient) sidecarClient() *rgb20.Sidecar {
	if n == nil || n.rgb20 == nil || !n.rgb20.IsConnected() {
		return nil
	}
	return n.rgb20.Sidecar()
}

// syncDepositScriptsWithSidecar 把本地 watch 集下发给（本地节点连的）侧车，并把侧车返回的
// **并集**并入本地。幂等、可重入：两侧都按 userID/program 去重。
//
// 失败只告警不返回错误：这一步是"让别处也知道"的传播，不是本节点发放地址的前置条件 —— 但**必须
// 解释后果**（用户充值会花不掉），所以日志要写到能排障的程度。
func (n *neutrinoClient) syncDepositScriptsWithSidecar() {
	sc := n.sidecarClient()
	if sc == nil {
		return
	}
	local := n.deposits.entries()
	req := &pb.RegisterDepositScriptsRequest{Scripts: make([]*pb.DepositScriptEntry, 0, len(local))}
	for _, e := range local {
		witnessScript := e.witnessScript
		if len(witnessScript) == 0 {
			derived, derr := n.deriveDepositEntryForGeneration(e.userID, e.kind, e.generation, e.pkScript)
			if derr != nil {
				log.Warn("syncDepositScriptsWithSidecar derive witness script, skip",
					"userID", e.userID, "kind", e.kind, "generation", e.generation, "err", derr)
				continue
			}
			witnessScript = derived.witnessScript
		}
		req.Scripts = append(req.Scripts, &pb.DepositScriptEntry{
			UserId:        e.userID,
			PkScript:      e.pkScript,
			Kind:          e.kind,
			WitnessScript: witnessScript,
		})
	}
	ctx, cancel := context.WithTimeout(context.Background(), depositScriptSyncTimeout)
	defer cancel()
	resp, err := sc.RegisterDepositScripts(ctx, req)
	if err != nil {
		log.Warn("syncDepositScriptsWithSidecar register failed, retry next round",
			"pushed", len(req.Scripts), "err", err)
		return
	}
	n.mergeRemoteDepositScripts(resp.GetScripts())
}

// depositScriptSyncWorker 周期性地下发/补齐 watch 集（所有节点都跑，见 syncDepositScriptsWithSidecar）。
// DKG 未完成时没有群公钥可派生，跳过本轮（等 TSS 就绪）。
func (n *neutrinoClient) depositScriptSyncWorker() {
	if n == nil || n.deposits == nil {
		return
	}
	ticker := time.NewTicker(depositScriptSyncInterval)
	defer ticker.Stop()
	loaded := false
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-ticker.C:
			// DKG 未完成时没有群公钥可派生，跳过本轮（等 TSS 就绪）。
			if len(n.depositTssPubKey()) == 0 {
				continue
			}
			// 官方节点在钱包起来时已经载入过（见 waitAndImportTSSAddress）；其余节点在这里补一次
			// （它顺带把本地 neutrino.db 里的登记恢复出来）。**只在没人载入过时才补**：重复载入
			// 虽然幂等，但会多触发一次 NotifyReceived ⇒ 一次 rescan（主网代价大）。
			if !loaded {
				if !n.depositsLoaded.Load() {
					n.loadDepositScripts()
				}
				loaded = true
			}
			n.syncDepositScriptsWithSidecar()
		}
	}
}

// mergeRemoteDepositScripts 把侧车回带的条目（可能来自别的节点）并进本地 watch 集。
//
// 每一条都**在本地重新派生一遍**再比对（不因为"侧车说它登记过"就收下）：判据始终是
// (userID, 本节点的 tssPub) → program，与链上执行器的判据同源。对不上就跳过并告警 ——
// 那说明本节点与对方/侧车的群公钥不是同一把（换过钥，或配置错），收下反而会认错账。
func (n *neutrinoClient) mergeRemoteDepositScripts(entries []*pb.DepositScriptEntry) {
	if len(n.depositTssPubKeys()) == 0 || n.deposits == nil {
		return
	}
	var witnessScripts [][]byte
	var adds []depositScriptEntry
	skipped, full := 0, false
	for _, e := range entries {
		if e.GetUserId() == "" || len(e.GetPkScript()) == 0 {
			skipped++
			continue
		}
		kind := e.GetKind()
		if kind != depositScriptKindBtc && kind != depositScriptKindRgbSeal {
			skipped++
			log.Warn("mergeRemoteDepositScripts unknown script kind, skip", "userID", e.GetUserId(), "kind", kind)
			continue
		}
		if n.deposits.watchedScript(e.GetPkScript()) {
			continue
		}
		if err := validateDepositUserID(e.GetUserId()); err != nil {
			skipped++
			log.Warn("mergeRemoteDepositScripts invalid user id, skip", "userID", e.GetUserId(), "err", err)
			continue
		}
		derived, _, err := n.deriveMatchingDepositEntry(e.GetUserId(), kind, e.GetPkScript())
		if err != nil || !bytes.Equal(derived.pkScript, e.GetPkScript()) {
			skipped++
			log.Warn("mergeRemoteDepositScripts derivation mismatch, skip", "userID", e.GetUserId(),
				"kind", kind, "remotePkScript", hex.EncodeToString(e.GetPkScript()), "err", err)
			continue
		}
		if len(e.GetWitnessScript()) > 0 && !bytes.Equal(derived.witnessScript, e.GetWitnessScript()) {
			skipped++
			log.Warn("mergeRemoteDepositScripts witnessScript mismatch, skip", "userID", e.GetUserId(),
				"kind", kind, "remoteWitnessScript", hex.EncodeToString(e.GetWitnessScript()))
			continue
		}
		// 只有新增 BTC 充值脚本才占 watch 集上限（它会被导入钱包并触发一次 rescan）。
		if kind == depositScriptKindBtc {
			if size, limit := n.deposits.size(), n.maxWatchedDepositScripts(); size >= limit {
				full = true
				break
			}
			if n.depositImporter != nil {
				witnessScripts = append(witnessScripts, derived.witnessScript)
			}
		}
		adds = append(adds, derived)
	}
	if full {
		log.Error("mergeRemoteDepositScripts watch set is full, stopping the merge "+
			"(raise neutrino.maxWatchedDepositScripts, or the rest of the registry stays unknown here)",
			"size", n.deposits.size(), "limit", n.maxWatchedDepositScripts())
	}
	if len(adds) == 0 {
		return
	}
	// 只有真的在 watch 的节点才需要把脚本导入钱包：非官方节点不跑交易监听，导入了也看不见东西，
	// 而且它的链客户端没启动（NotifyReceived 会失败）。它只需要"知道这个脚本是充值脚本"来给
	// 签名做归属核对。
	if n.depositImporter != nil {
		if err := n.depositImporter(witnessScripts); err != nil {
			log.Error("mergeRemoteDepositScripts import into wallet failed, keep the watch set unchanged",
				"count", len(witnessScripts), "err", err)
			return
		}
	}
	// 整批一次提交：逐条 Update 会把一次下发放大成 N 次 fsync（这批可能上千条）。
	if err := n.saveDepositScripts(adds); err != nil {
		log.Error("mergeRemoteDepositScripts persist watch entries failed", "count", len(adds), "err", err)
	}
	for _, a := range adds {
		n.deposits.addEntry(a)
	}
	log.Info("mergeRemoteDepositScripts merged remote deposit scripts", "merged", len(adds),
		"btcScripts", n.deposits.size(), "totalScripts", n.deposits.totalSize(),
		"skipped", skipped, "walletWatching", n.depositImporter != nil)
}

// depositRegistryDB 返回本节点持久化 watch 集所用的库。
//
// 有钱包的节点用钱包库：发地址时"导入脚本"与"记下映射"是同一个 btcwallet.db 事务（O6），
// 一笔提交、要么都在要么都不在。没有钱包的验证节点用 neutrino.db（它只需要登记本身）。
func (n *neutrinoClient) depositRegistryDB() walletdb.DB {
	if n == nil {
		return nil
	}
	if n.bw != nil && n.bw.db != nil {
		return n.bw.db
	}
	return n.neutrinoCfg.Database
}

// readDepositScriptEntries 读出一个库里的全部登记（空库 = 空集）。
func readDepositScriptEntries(db walletdb.DB) ([]depositScriptEntry, error) {
	if db == nil {
		return nil, nil
	}
	var out []depositScriptEntry
	err := walletdb.View(db, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket([]byte(depositScriptBucket))
		if bucket == nil {
			return nil
		}
		return bucket.ForEach(func(k, v []byte) error {
			var rec depositScriptRecord
			if err := json.Unmarshal(v, &rec); err != nil {
				log.Warn("readDepositScriptEntries malformed record, skip", "key", string(k), "err", err)
				return nil
			}
			pkScript, err := hex.DecodeString(rec.PkScript)
			if err != nil || len(pkScript) == 0 || hex.EncodeToString(pkScript) != string(k) {
				log.Warn("readDepositScriptEntries invalid pkScript record, skip",
					"key", string(k), "pkScript", rec.PkScript, "err", err)
				return nil
			}
			if rec.UserID == "" || (rec.Kind != depositScriptKindBtc && rec.Kind != depositScriptKindRgbSeal) {
				log.Warn("readDepositScriptEntries invalid user/kind record, skip",
					"key", string(k), "userID", rec.UserID, "kind", rec.Kind)
				return nil
			}
			out = append(out, depositScriptEntry{
				userID: rec.UserID, kind: rec.Kind, generation: rec.Generation, pkScript: pkScript,
			})
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// writeDepositScriptEntries 在一个事务里写入一批登记。任一写入失败整笔回滚。
func writeDepositScriptEntries(db walletdb.DB, entries []depositScriptEntry) error {
	if db == nil || len(entries) == 0 {
		return nil
	}
	return walletdb.Update(db, func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket([]byte(depositScriptBucket))
		if err != nil {
			return err
		}
		for _, e := range entries {
			key, value, err := encodeDepositScriptEntry(e)
			if err != nil {
				return err
			}
			if err := bucket.Put(key, value); err != nil {
				return err
			}
		}
		return nil
	})
}

// saveDepositScripts 把一批 watch 记录持久化到本节点的主库（重启后不必等用户再要一次地址）。
func (n *neutrinoClient) saveDepositScripts(entries []depositScriptEntry) error {
	return writeDepositScriptEntries(n.depositRegistryDB(), entries)
}

// isWatchedDepositScript 目标脚本是不是已发放的 **BTC 充值**脚本（BTC 充值归因与提现护栏用）。
// RGB seal 脚本不会在这里命中。
func (n *neutrinoClient) isWatchedDepositScript(pkScript []byte) (string, bool) {
	return n.deposits.lookupUser(pkScript)
}

// isRegisteredControlledScript 目标脚本是不是本桥登记过的任一类别脚本（BTC 充值或 RGB seal）。
// 签名节点交叉核对 PSBT 输入归属时用它：两类脚本里的 <tssPub> 都是群公钥，花费都需要 CGGMP 签名。
func (n *neutrinoClient) isRegisteredControlledScript(pkScript []byte) (string, uint32, bool) {
	if n == nil {
		return "", 0, false
	}
	return n.deposits.lookupAnyUser(pkScript)
}

// rgbSealScriptUser 按脚本反解出该用户的 RGB seal 归属（充值路径的 sealScript 绑定用）。
func (n *neutrinoClient) rgbSealScriptUser(pkScript []byte) (string, bool) {
	if n == nil {
		return "", false
	}
	return n.deposits.lookupRgbSealUser(pkScript)
}

// RgbSealPkScript 实现 rgb20.Chain33Bridge：按 (userID, 本节点 TSS 群公钥) 派生每用户 RGB
// seal 的 34 字节 P2WSH program。纯派生，不改动 watch 集；签名节点用它独立核对 consignment
// 的收款脚本。
func (n *neutrinoClient) RgbSealPkScript(userID string) ([]byte, error) {
	if err := validateDepositUserID(userID); err != nil {
		return nil, err
	}
	pub := n.depositTssPubKey()
	if len(pub) == 0 {
		return nil, fmt.Errorf("local tss group pubkey is not ready (dkg not completed)")
	}
	return rtypes.DeriveRgbSealPkScript(userID, pub)
}

// EnsureRgbSealScript 实现 rgb20.Chain33Bridge：派生每用户 RGB seal pkScript，并确保它已登记
// 进本节点的 watch 集、立即下发给侧车（幂等）。
//
// RGB20 充值不要求用户绑定 BTC 充值地址，登记由开票（CreateReceive）触发，而不是
// ensureUserDepositScript。侧车据此扫描该脚本的 UTXO，把充值 seal 从 pending-mint 推进到
// minted；否则提现会因"没有 minted seal"失败。RGB seal 脚本不 import btcwallet、不参与扫集。
func (n *neutrinoClient) EnsureRgbSealScript(userID string) ([]byte, error) {
	if err := validateDepositUserID(userID); err != nil {
		return nil, err
	}
	pub := n.depositTssPubKey()
	if len(pub) == 0 {
		return nil, fmt.Errorf("local tss group pubkey is not ready (dkg not completed)")
	}
	generation := n.depositTssGeneration()
	entry, err := deriveDepositEntry(userID, depositScriptKindRgbSeal, pub, generation)
	if err != nil {
		return nil, err
	}
	if n.deposits.watchedScript(entry.pkScript) {
		return entry.pkScript, nil
	}
	if err := n.saveDepositScripts([]depositScriptEntry{entry}); err != nil {
		return nil, fmt.Errorf("persist rgb seal script: %w", err)
	}
	n.deposits.addEntry(entry)
	// 立刻下发，不等周期 worker：失败只告警（worker 下一轮会重试），不影响开票。
	n.syncDepositScriptsWithSidecar()
	return entry.pkScript, nil
}

// RgbSealScriptUser 实现 rgb20.Chain33Bridge：按脚本反解登记的 RGB seal 归属。
func (n *neutrinoClient) RgbSealScriptUser(pkScript []byte) (string, bool) {
	return n.rgbSealScriptUser(pkScript)
}

// mustPkScript 仅供日志/派生用：把地址转成 pkScript；失败返回 nil（调用方只用于日志）。
func mustPkScript(addr btcutil.Address) []byte {
	if addr == nil {
		return nil
	}
	script, err := txscript.PayToAddrScript(addr)
	if err != nil {
		return nil
	}
	return script
}

// sha256Sum 返回 sha256(witnessScript)，即 P2WSH 的 program。
func sha256Sum(b []byte) []byte {
	sum := sha256.Sum256(b)
	return sum[:]
}
