package executor

import (
	"fmt"
	"math"
	"sort"
	"time"

	dbm "github.com/33cn/chain33/common/db"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
)

// btcCheckpointTable 已知 BTC 区块头锚点表：网络 → 高度 → 该高度区块的 hash
// （chainhash.Hash.String() 的小写 hex 口径，与 ltypes.BtcHeader.Hash 一致）。
//
// 两个用途都要求"该高度已深度确认、不可能再回滚"：
//  1. bootstrap 锚点：链上还没有任何 BTC 头时，首个头必须能沿 prevHash 回溯到创世或命中本表
//     （见 checkBootstrapAnchor）。没有它，mainnet 只能从创世开始同步几百万个头，不现实；
//  2. 同步校验：已同步的链走到表中高度时，头 hash 必须与表一致，否则整条链都不是真实链
//     （见 btcChainContext.VerifyCheckpoint）。
//
// **表的来源**：由 init() 按网络从 btcd chaincfg 的内置 Checkpoints 直接生成（每个网络最后一条锚点见
// TestBtcCheckpointTableGolden），并在 initCfg 合入**部署期锚点** [exec.sub.lightclient] 的
// btcCheckpointHeight/btcCheckpointHash（主网上线推荐；改配置不需重编译，见
// lighttypes.ParseBtcCheckpointConfig，无内置锚点的网络如 signet/testnet4 也可配置）；仍保留编译期扩展层
// extraBtcCheckpoints（只能比合并后的最高锚点更高）。
//
// 由此带来两条必须知道的运行约束：
//   - **锚点集合随 btcd 版本变化**：升级 btcd = 同时改变执行器与中继（neutrino 把头链硬锚在
//     btcd 的 checkpoint 上，见 blockmanager.findNextHeaderCheckpoint）的锚点集合；
//   - **所有节点必须配置一致（并尽量同一个 build）**：各节点 `[exec.sub.lightclient]` 锚点/btcd 版本不同
//     时，执行器 VerifyCheckpoint 会命中错锚点报 ErrBadCheckpoint→ErrBtcHeaderVerify。中继启动/fork
//     激活时会查询主链 `Query_GetBtcCheckpoint` 并与本地配置比对，不一致按 fail-closed 报错退出（panic），
//     bootstrap 起点断言也会拒绝提交不配套的批，而不再只有"静默停滞"一种表现。regtest 链每次启动都会重建，
//     默认不要填锚点（仅测试需要固定锚点时用全新状态配置）；btcd 里 regtest 的 Net 是 wire.TestNet，
//     chaincfg 对它是 nil。
var btcCheckpointTable = map[wire.BitcoinNet]map[uint64]string{}

// btcCheckpointHeaderTable holds the trusted full header for the deploy-time configured
// checkpoint (net → height → header). Built-in chaincfg checkpoints have no header context;
// bootstrapping onto an anchor without a trusted header fails closed (see checkBootstrapAnchor).
var btcCheckpointHeaderTable = map[wire.BitcoinNet]map[uint64]*ltypes.BtcHeader{}

// btcCheckpointNetNames 本执行器维护锚点的网络名，取值与 ltypes.GetBtcChainParams 一一对应。
//
// 这里用"网络名"而不是 wire.BitcoinNet 列表，是为了让锚点表与中继共用**同一个** net→params 映射
// （中继的 neutrino.Config.ChainParams 与执行器都来自 ltypes.GetBtcChainParams）：两边锚点一旦不同源，
// 中继启动/激活时的锚点比对与 bootstrap 起点断言会按 fail-closed 报错（不再只有静默停滞）。
var btcCheckpointNetNames = []string{"mainnet", "testnet3", "testnet4", "regtest", "simnet", "signet"}

// extraBtcCheckpoints 可选的**编译期**扩展层：在 chaincfg 内置锚点之上追加更高的锚点。
//
// 规则（见 buildBtcCheckpointTable，违反即 init() panic 拒绝启动）：
//  1. 必须**完整包含**本网络 chaincfg 的每一条锚点（同高度同 hash）——少一条或改一条都拒绝；
//  2. 只允许新增**严格高于** chaincfg 最高锚点的高度；
//  3. chaincfg 没有锚点的网络（regtest/testnet4/signet/simnet）不允许扩展。
//
// 当前主网上线应优先用部署期配置 [exec.sub.lightclient] 的 btcCheckpointHeight/btcCheckpointHash
// （见 lighttypes.ParseBtcCheckpointConfig；改动不需要重新编译）。本编译期扩展层作为历史机制保留，
// 中继启动时会向执行器查询 Query_GetBtcCheckpoint 并采用其最高锚点（因此扩展层/部署期配置都能被中继
// 一致看到）。
//
// 合并校验：配置锚点与扩展层都只能严格高于 chaincfg 最高锚点；配置锚点还必须在合并扩展层后的最高锚点
// 之上（或与同高度同 hash 的已有锚点一致），冲突/过低会在启动时 panic（fail-closed）。
//
// 当前为空：所有网络的锚点都来自 chaincfg，不需要扩展。
var extraBtcCheckpoints = map[wire.BitcoinNet]map[uint64]string{
	// 示例（当前不启用）：
	// wire.MainNet: {
	//	// 必须原样重述 chaincfg 的每一条锚点，再追加更高的一条。
	//	810000: "000000000000000000028028ca82b6aa81ce789e4eb9e0321b74c3cbaf405dd1",
	//	840000: "<getblockhash 840000 的结果>",
	// },
}

func init() {
	if err := reloadBtcCheckpointTable(extraBtcCheckpoints); err != nil {
		// fail-closed：锚点表是信任根，写错一条 = 头链在该高度永久过不去（静默停滞），
		// 写少一条 = 该网络失去锚点约束。这两张表都是编译期常量，写错属于代码缺陷，必须让它在
		// 启动/CI 阶段就炸出来，绝不允许带着一张错的表跑起来。
		panic(err)
	}
}

// reloadBtcCheckpointTable 按 btcCheckpointNetNames 重新生成 btcCheckpointTable。
// 生产上 init() 调用一次（只含编译期扩展层）；initCfg 再调一次合入部署期配置的锚点；
// 单测用它验证注入路径，用完必须用 extraBtcCheckpoints 再调一次恢复原状。
func reloadBtcCheckpointTable(extra map[wire.BitcoinNet]map[uint64]string) error {
	return reloadBtcCheckpointTableWithCheckpoint(extra, "", nil, nil)
}

// reloadBtcCheckpointTableWithCheckpoint rebuilds btcCheckpointTable from chaincfg built-ins,
// the compile-time extra layer and (when configured != nil) the deploy-time checkpoint for
// netName. The full table is built before swapping so a validation error never leaves a
// partially-updated global table behind. header (when non-nil) is stored as the trusted anchor
// header for the configured checkpoint and must match its height and hash.
func reloadBtcCheckpointTableWithCheckpoint(extra map[wire.BitcoinNet]map[uint64]string,
	netName string, configured *chaincfg.Checkpoint, header *ltypes.BtcHeader) error {
	var configuredNet wire.BitcoinNet
	if configured != nil {
		configuredNet = ltypes.GetBtcChainParams(netName).Net
	}
	next := make(map[wire.BitcoinNet]map[uint64]string, len(btcCheckpointNetNames))
	nextHeaders := make(map[wire.BitcoinNet]map[uint64]*ltypes.BtcHeader)
	for _, name := range btcCheckpointNetNames {
		params := ltypes.GetBtcChainParams(name)
		var cp *chaincfg.Checkpoint
		var hdr *ltypes.BtcHeader
		if configured != nil && params.Net == configuredNet {
			cp = configured
			hdr = header
		}
		checkpoints, err := buildBtcCheckpointTableWithConfig(params, extra[params.Net], cp)
		if err != nil {
			return err
		}
		if hdr != nil {
			if cp == nil || cp.Hash == nil || hdr.GetHeight() != uint64(cp.Height) ||
				hdr.GetHash() != cp.Hash.String() {
				return fmt.Errorf("btc checkpoint: trusted header does not match configured checkpoint for %s",
					params.Name)
			}
			nextHeaders[params.Net] = map[uint64]*ltypes.BtcHeader{uint64(cp.Height): hdr}
		}
		next[params.Net] = checkpoints
	}
	btcCheckpointTable = next
	btcCheckpointHeaderTable = nextHeaders
	return nil
}

// applyBtcCheckpointConfig validates the deploy-time checkpoint (including its required raw
// block header and difficulty-period boundary) in the raw [exec.sub.lightclient] sub-config
// and rebuilds btcCheckpointTable with it.
func applyBtcCheckpointConfig(sub []byte, netName string) error {
	anchor, err := ltypes.ParseBtcCheckpointConfigWithAnchor(sub, netName)
	if err != nil {
		return err
	}
	if anchor == nil {
		return reloadBtcCheckpointTableWithCheckpoint(extraBtcCheckpoints, netName, nil, nil)
	}
	return reloadBtcCheckpointTableWithCheckpoint(extraBtcCheckpoints, netName, anchor.Checkpoint, anchor.Header)
}

// lookupBtcAnchorHeader returns the trusted header for the configured anchor at height, but
// only when its hash matches the anchor hash in btcCheckpointTable.
func lookupBtcAnchorHeader(net wire.BitcoinNet, height uint64, hash string) (*ltypes.BtcHeader, bool) {
	headers := btcCheckpointHeaderTable[net]
	if headers == nil {
		return nil, false
	}
	header := headers[height]
	if header == nil || header.GetHash() != hash {
		return nil, false
	}
	return header, true
}

// buildBtcCheckpointTable 把 chaincfg 的内置锚点与扩展层合并成本网络的有效锚点表，并执行扩展层断言。
//
// 返回的表恒等于"chaincfg 的全部锚点 + extra 里更高的那些"；extra 与 chaincfg 冲突、少项、
// 或试图加更低的高度时返回错误（调用方 init() 直接 panic）。纯函数，便于单测覆盖各类违反。
func buildBtcCheckpointTable(params *chaincfg.Params, extra map[uint64]string) (map[uint64]string, error) {
	return buildBtcCheckpointTableWithConfig(params, extra, nil)
}

// buildBtcCheckpointTableWithConfig additionally merges the deploy-time configured checkpoint.
// The configured checkpoint must be strictly above every built-in and compile-time extra anchor
// (or match an existing anchor with the same hash).
func buildBtcCheckpointTableWithConfig(params *chaincfg.Params, extra map[uint64]string,
	configured *chaincfg.Checkpoint) (map[uint64]string, error) {
	table, err := buildBtcCheckpointTableBase(params, extra)
	if err != nil || configured == nil {
		return table, err
	}
	if configured.Hash == nil || configured.Height <= 0 {
		return nil, fmt.Errorf("btc checkpoint: configured checkpoint for %s must have height > 0 and a non-nil hash",
			params.Name)
	}
	height := uint64(configured.Height)
	hash := configured.Hash.String()
	if existing, ok := table[height]; ok {
		if existing == hash {
			return table, nil
		}
		return nil, fmt.Errorf("btc checkpoint: configured checkpoint for %s at height %d (%s) conflicts with "+
			"existing anchor %s", params.Name, height, hash, existing)
	}
	maxHeight, _, _ := highestCheckpoint(table)
	if height <= maxHeight {
		return nil, fmt.Errorf("btc checkpoint: configured btcCheckpointHeight %d (%s) for %s must be strictly "+
			"higher than the highest known anchor %d", height, hash, params.Name, maxHeight)
	}
	table[height] = hash
	return table, nil
}

func buildBtcCheckpointTableBase(params *chaincfg.Params, extra map[uint64]string) (map[uint64]string, error) {
	table := make(map[uint64]string, len(params.Checkpoints)+len(extra))
	// maxHeight chaincfg 内置的最高锚点高度；没有内置锚点时保持 0。
	var maxHeight uint64
	builtin := make(map[uint64]string, len(params.Checkpoints))
	for _, cp := range params.Checkpoints {
		if cp.Hash == nil {
			return nil, fmt.Errorf("btc checkpoint: chaincfg %s has a nil hash at height %d", params.Name, cp.Height)
		}
		height := uint64(cp.Height)
		table[height] = cp.Hash.String()
		builtin[height] = cp.Hash.String()
		if height > maxHeight {
			maxHeight = height
		}
	}
	if len(extra) == 0 {
		return table, nil
	}
	if len(builtin) == 0 {
		return nil, fmt.Errorf("btc checkpoint: extraBtcCheckpoints[%s] is set but chaincfg has no built-in "+
			"checkpoint for this net, so 'only above the highest chaincfg anchor' cannot be asserted; "+
			"nets without built-in anchors (regtest/testnet4/signet/simnet) must not be anchored at all",
			params.Name)
	}
	// 规则 1：完整包含 chaincfg（同高度同 hash）。改一条 = 手填错锚点，少一条 = 悄悄丢掉一个锚点。
	for height, hash := range builtin {
		got, ok := extra[height]
		if !ok {
			return nil, fmt.Errorf("btc checkpoint: extraBtcCheckpoints[%s] must restate every chaincfg anchor "+
				"unchanged, but height %d (%s) is missing", params.Name, height, hash)
		}
		if got != hash {
			return nil, fmt.Errorf("btc checkpoint: extraBtcCheckpoints[%s] changes the chaincfg anchor at height "+
				"%d: chaincfg=%s extra=%s", params.Name, height, hash, got)
		}
	}
	// 规则 2：只允许新增严格高于 chaincfg 最高锚点的高度。
	for height, hash := range extra {
		if _, ok := builtin[height]; ok {
			continue
		}
		if height <= maxHeight {
			return nil, fmt.Errorf("btc checkpoint: extraBtcCheckpoints[%s] adds height %d (%s), which is not "+
				"above the highest chaincfg anchor %d; the extension layer may only add fresher anchors",
				params.Name, height, hash, maxHeight)
		}
		table[height] = hash
	}
	return table, nil
}

type btcChainContext struct {
	params *chaincfg.Params
	// checkpoints 本网络已配置的锚点表，取自 btcCheckpointTable（无则为 nil）。
	checkpoints map[uint64]string
	// checkHeight 当前待校验区块的高度。btcd 的 ChainCtx 接口不带高度参数，而
	// FindPreviousCheckpoint 需要知道"校验到哪了"，故由调用方在每次校验前设置（setCheckHeight）。
	checkHeight int32
}

func newBtcChainContext(params *chaincfg.Params) *btcChainContext {
	return &btcChainContext{params: params, checkpoints: btcCheckpointTable[params.Net]}
}

// setCheckHeight 记录本次要校验的区块高度，供 FindPreviousCheckpoint 定位其之前的最近锚点。
func (c *btcChainContext) setCheckHeight(height int32) {
	c.checkHeight = height
}

func (c *btcChainContext) ChainParams() *chaincfg.Params {
	return c.params
}

func (c *btcChainContext) BlocksPerRetarget() int32 {
	return int32(c.params.TargetTimespan / c.params.TargetTimePerBlock)
}

func (c *btcChainContext) MinRetargetTimespan() int64 {
	target := int64(c.params.TargetTimespan / time.Second)
	return target / c.params.RetargetAdjustmentFactor
}

func (c *btcChainContext) MaxRetargetTimespan() int64 {
	target := int64(c.params.TargetTimespan / time.Second)
	return target * c.params.RetargetAdjustmentFactor
}

// VerifyCheckpoint 校验"该高度的区块 hash 是否与本网络已知锚点一致"。
// 表里没有记录该高度时返回 true——不知道就不假装知道，只对已维护的锚点做强约束。
func (c *btcChainContext) VerifyCheckpoint(height int32, hash *chainhash.Hash) bool {
	want, ok := c.checkpoints[uint64(height)]
	if !ok {
		return true
	}
	return hash != nil && want == hash.String()
}

// FindPreviousCheckpoint 返回当前校验高度之前最近的一个已知锚点。
// 本执行器只接受"接在当前 tip 上"的头（单个高度、不允许分叉），已提交的链不可能回退到锚点之前，
// 故该返回值只会用于 btcd 的"禁止在锚点之前分叉"判断，属防御性冗余。
func (c *btcChainContext) FindPreviousCheckpoint() (blockchain.HeaderCtx, error) {
	height, hash, ok := previousCheckpoint(c.checkpoints, c.checkHeight)
	if !ok {
		return nil, nil
	}
	return newBtcHeaderContext(&ltypes.BtcHeader{Height: height, Hash: hash}, nil, nil, nil), nil
}

// previousCheckpoint 取 (height, hash) 之前（严格小于）最近的一个锚点。
func previousCheckpoint(checkpoints map[uint64]string, height int32) (uint64, string, bool) {
	if height <= 0 {
		return 0, "", false
	}
	return highestCheckpointBelow(checkpoints, uint64(height))
}

// highestCheckpoint 取表里最高的锚点（= 本网络最新鲜的信任根，bootstrap 起点就锚在它上面）。
func highestCheckpoint(checkpoints map[uint64]string) (uint64, string, bool) {
	return highestCheckpointBelow(checkpoints, math.MaxUint64)
}

// highestCheckpointBelow 取表中严格小于 limit 的最高锚点；没有则 ok=false。
func highestCheckpointBelow(checkpoints map[uint64]string, limit uint64) (uint64, string, bool) {
	var best uint64
	var bestHash string
	found := false
	for h, hash := range checkpoints {
		if h >= limit {
			continue
		}
		if !found || h > best {
			best, bestHash, found = h, hash, true
		}
	}
	return best, bestHash, found
}

// btcHeaderContext is the deterministic header context handed to btcd. Ancestors come only
// from the candidate batch (in-memory parent chain) and consensus state (statedb header
// table); LocalDB is deliberately never consulted.
type btcHeaderContext struct {
	header  *ltypes.BtcHeader
	parent  blockchain.HeaderCtx
	stateDB dbm.KV
	params  *chaincfg.Params
}

func newBtcHeaderContext(header *ltypes.BtcHeader, parent blockchain.HeaderCtx, stateDB dbm.KV,
	params *chaincfg.Params) *btcHeaderContext {
	return &btcHeaderContext{
		header:  header,
		parent:  parent,
		stateDB: stateDB,
		params:  params,
	}
}

// btcGenesisHeader builds the synthetic height-0 header from chaincfg parameters.
func btcGenesisHeader(params *chaincfg.Params) *ltypes.BtcHeader {
	genesis := &params.GenesisBlock.Header
	return &ltypes.BtcHeader{
		Hash:         params.GenesisHash.String(),
		Height:       0,
		Version:      uint32(genesis.Version),
		MerkleRoot:   genesis.MerkleRoot.String(),
		Time:         genesis.Timestamp.Unix(),
		Nonce:        uint64(genesis.Nonce),
		Bits:         int64(genesis.Bits),
		PreviousHash: genesis.PrevBlock.String(),
	}
}

// newBtcGenesisHeaderContext builds the synthetic height-0 context from chaincfg. It lets
// chains bootstrapped from genesis validate difficulty and median-time-past from height 1 onward.
func newBtcGenesisHeaderContext(params *chaincfg.Params, stateDB dbm.KV) *btcHeaderContext {
	return newBtcHeaderContext(btcGenesisHeader(params), nil, stateDB, params)
}

func (h *btcHeaderContext) Height() int32 {
	return int32(h.header.GetHeight())
}

func (h *btcHeaderContext) Bits() uint32 {
	return uint32(h.header.GetBits())
}

func (h *btcHeaderContext) Timestamp() int64 {
	return h.header.GetTime()
}

func (h *btcHeaderContext) Parent() blockchain.HeaderCtx {
	if h.parent != nil {
		return h.parent
	}
	if h.header.GetHeight() == 0 {
		return nil
	}
	parentHeight := h.header.GetHeight() - 1
	// Genesis is the only ancestor not stored in consensus state: synthesize it from the
	// network parameters, but only when the child really points at the network genesis.
	if parentHeight == 0 && h.params != nil && h.params.GenesisHash != nil &&
		h.header.GetPreviousHash() == h.params.GenesisHash.String() {
		parent := newBtcGenesisHeaderContext(h.params, h.stateDB)
		h.parent = parent
		return parent
	}
	if h.stateDB == nil {
		return nil
	}
	parentHeader, err := getBtcHeaderFromState(h.stateDB, parentHeight)
	if err != nil {
		return nil
	}
	if parentHeader.GetHash() != h.header.GetPreviousHash() {
		return nil
	}
	parent := newBtcHeaderContext(parentHeader, nil, h.stateDB, h.params)
	h.parent = parent
	return parent
}

func (h *btcHeaderContext) RelativeAncestorCtx(distance int32) blockchain.HeaderCtx {
	if distance <= 0 {
		return h
	}
	curr := blockchain.HeaderCtx(h)
	for i := int32(0); i < distance && curr != nil; i++ {
		curr = curr.Parent()
	}
	return curr
}

// btcTrustedAnchor is the bootstrap trust root: the anchor height/hash and, when the network
// has anchors, the trusted full header context of the highest anchor.
type btcTrustedAnchor struct {
	Height uint64
	Hash   string
	Header *ltypes.BtcHeader
}

// resolveBootstrapAnchor validates that the first header of a bootstrap batch (no BTC headers
// in consensus state yet) is anchored to the network's real chain and returns the trusted
// anchor context:
//   - networks WITH anchors: the first header MUST be exactly highestAnchorHeight+1 with
//     previousHash == highestAnchorHash, and the highest anchor MUST have a trusted raw header
//     configured ([exec.sub.lightclient].btcCheckpointHeader). Genesis entry (height 0/1) is
//     rejected once anchors exist.
//   - networks WITHOUT anchors: only genesis (height 0 with genesis hash) or its direct child
//     (height 1 with prevHash == genesis hash) are accepted.
func resolveBootstrapAnchor(first *ltypes.BtcHeader, params *chaincfg.Params) (*btcTrustedAnchor, error) {
	height := first.GetHeight()
	genesisHash := params.GenesisHash.String()
	checkpoints := btcCheckpointTable[params.Net]

	// reject 拒绝时把"照做就能过"的信息一并给出（L1）：原来的 ErrBtcHeaderNoAnchor 只说被拒了，
	// 运维既看不到本网络有哪些锚点，也不知道中继本该从哪个高度起 —— 只能猜。
	reject := func(detail string) error {
		elog.Error("checkBootstrapAnchor first btc header cannot be anchored to the real chain",
			"detail", detail)
		return fmt.Errorf("%w: %s", ErrBtcHeaderNoAnchor, detail)
	}

	if topHeight, topHash, ok := highestCheckpoint(checkpoints); ok {
		if height != topHeight+1 || first.GetPreviousHash() != topHash {
			return nil, reject(anchorRejectDetail(first, params, checkpoints))
		}
		header, ok := lookupBtcAnchorHeader(params.Net, topHeight, topHash)
		if !ok {
			detail := anchorRejectDetail(first, params, checkpoints) +
				" highestCheckpointHasTrustedHeader=false: configure the deploy-time checkpoint header " +
				"[exec.sub.lightclient] btcCheckpointHeight/btcCheckpointHash plus btcCheckpointHeader " +
				"(hex of the full 80-byte raw BTC block header) at a difficulty-period boundary height"
			return nil, reject(detail)
		}
		return &btcTrustedAnchor{Height: topHeight, Hash: topHash, Header: header}, nil
	}

	// 本网络没有任何锚点：只接受创世块本身或直接接创世的首个头。
	if height == 0 {
		if first.GetHash() != genesisHash {
			return nil, reject(anchorRejectDetail(first, params, checkpoints))
		}
		return &btcTrustedAnchor{Height: 0, Hash: genesisHash}, nil
	}
	if height == 1 && first.GetPreviousHash() == genesisHash {
		return &btcTrustedAnchor{Height: 0, Hash: genesisHash}, nil
	}
	return nil, reject(anchorRejectDetail(first, params, checkpoints))
}

// checkBootstrapAnchor validates the bootstrap anchor rule and discards the context.
func checkBootstrapAnchor(first *ltypes.BtcHeader, params *chaincfg.Params) error {
	_, err := resolveBootstrapAnchor(first, params)
	return err
}

// anchorRejectDetail 组装 bootstrap 锚点被拒时的可操作信息（错误信息与日志同源）：
// 本网络已知锚点高度列表、首个头的高度、以及中继本该推出的提交起点（= 最高锚点 + 1）。
//
// 起点那一项（expectedRelayStartHeight）是诊断值：中继从自己生效的 checkpoint 表（chaincfg 内置
// + [exec.sub.lightclient] 的 btcCheckpointHeight/hash）推出它。给出它是为了在"两边对不上"时能直接
// 看出根因是两边 checkpoint 集不同源（各节点配置不一致、两边 btcd 版本不同，或执行器用
// extraBtcCheckpoints 加了中继没有的锚点）。
func anchorRejectDetail(first *ltypes.BtcHeader, params *chaincfg.Params, checkpoints map[uint64]string) string {
	heights := make([]uint64, 0, len(checkpoints))
	for h := range checkpoints {
		heights = append(heights, h)
	}
	sort.Slice(heights, func(i, j int) bool { return heights[i] < heights[j] })

	detail := fmt.Sprintf("net=%s firstHeight=%d firstPrevHash=%s genesisHash=%s knownCheckpointHeights=%v",
		params.Name, first.GetHeight(), first.GetPreviousHash(), params.GenesisHash.String(), heights)
	if top, topHash, ok := highestCheckpoint(checkpoints); ok {
		detail += fmt.Sprintf(" highestCheckpoint=%d:%s expectedRelayStartHeight=%d", top, topHash, top+1)
	} else {
		detail += " highestCheckpoint=none (this net has no anchor: bootstrap only works from genesis, expectedRelayStartHeight=1)"
	}
	return detail + anchorMismatchHint
}

// anchorMismatchHint explains the cause at the end of a rejection (error text and log share the
// same source): the relay derives the start height from its effective btc checkpoint table, so a
// mismatch means the relay and executor do not share the same checkpoint set (config keys differ
// across nodes, different btcd builds, or extraBtcCheckpoints).
const anchorMismatchHint = " (configure btcCheckpointHeight/btcCheckpointHash plus btcCheckpointHeader (hex of the " +
	"full 80-byte raw BTC block header at a difficulty-period boundary) once on the main chain in " +
	"[exec.sub.lightclient]; the relay follows the on-chain lightclient anchor, so remove any conflicting local " +
	"btcCheckpointHeight/btcCheckpointHash on para nodes, use the same btcd build on both sides, or check the " +
	"executor's extraBtcCheckpoints)"

// toWireHeader converts an inbound BtcHeader to a wire header through lighttypes so CheckTx
// and Exec_BtcHeaders (EncodeBtcHeaderState) share the exact same field parsing and
// Version/Bits/Nonce/Time range checks: anything CheckTx accepts is encodable into state.
func toWireHeader(head *ltypes.BtcHeader) (*wire.BlockHeader, error) {
	return ltypes.BtcHeaderToWire(head)
}
