package executor

import (
	"math/big"

	dbm "github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/btcsuite/btcd/blockchain"
)

/*
 * B3 + B4：BTC 头链的 reorg 回退（深度上限）与按累积工作量选链。
 *
 * 改造前的语义是"只接受接在当前 tip 上的头"（prevHeader.Height+1 == h.Height 且 hash 对得上），
 * 任何分叉一律 ErrBtcHeaderDisorder，且没有任何回退机制 —— BTC 一旦重组（真机上见过 tip 停在
 * 旧链高度 771、btcd 已换新链），头链就永久卡死，SPV 证明继续按旧分叉的头校验。
 *
 * 现在的语义（与 Bitcoin 的 header chain 一致，但把可回退深度限制在有界范围内）：
 *  1. 本批首个头必须挂在一个**已知的 canonical 节点**上：statedb 里保存了一个"最近节点窗口"
 *     （含 tip，共 btcWorkWindowSize 个），窗口里任一节点都可作为分叉点；
 *  2. 每个节点记录 (height, hash, chainwork)，chainwork 由 Bits 用 btcd 的 CalcWork 累积而来；
 *  3. 本批 tip 的累积工作量 **严格大于** 当前 canonical tip 时才切换 canonical 链，
 *     否则本批只是一条合法的更轻分叉：交易仍然成功，但不动 canonical（改了 canonical 才是更糟的设计，
 *     见下）；
 *  4. 分叉点比 tip 旧超过 maxBtcReorgDepth → fail-closed 拒绝（ErrBtcReorgTooDeep）。
 *
 * 为什么"更轻的分叉只验不切"而不是直接拒绝：拒绝会让中继在收到自己视图里合法、只是不占优的分支时
 * 无法推进（例如中继回退到分叉点后重发 canonical 链自身），而接受 + 不切 canonical 与 Bitcoin 节点
 * 的行为一致。代价是不保存侧链索引（保存侧链需要连侧链的逐高度头一起存，才能做上下文/难度校验，
 * 状态与复杂度都不划算）：因此侧链必须在分叉点重新提交（中继按 canonical tip 与自身视图比对后回退），
 * 这条约束由检查侧（ErrBtcHeaderUnknownAncestor）明确暴露出来。
 *
 * chainwork 的口径：work 的绝对值没有外部含义，只有**同一条状态序列内**可比较 —— 原点取"本链第一次
 * 写入状态时窗口里最老的那个节点"。所有分支的 work 都从窗口内某个节点（或本批自身）起算，因此相互可比。
 */

const (
	// maxBtcReorgDepth 允许的头链回退深度（块）。
	// 取值依据：BTC 主网史上最深的一次重组是 2013-03-11 的 24 块（BIP50 那次），其后远小于此；
	// 深度只放大"必须更重才能切换"这一条约束的状态与计算量，不放大攻击面（想切换仍要更多工作量），
	// 所以留足余量比卡死划算：超过这个深度的重组只能靠运维重新 bootstrap（错误码会明确报出）。
	maxBtcReorgDepth = 24
	// btcWorkWindowSize canonical 链在 statedb 里保留的节点数（含 tip）。窗口大小 = 可回退深度 + 1。
	btcWorkWindowSize = maxBtcReorgDepth + 1
	// btcReorgRuleVersion 写出 BtcHeadersLog 的规则版本，见 ltypes.BtcHeadersLog.reorgRuleVersion。
	btcReorgRuleVersion = 1
)

// btcWorkOfBits 该难度（nBits 紧凑表示）对应的累积工作量，复用 btcd 的实现。
func btcWorkOfBits(bits int64) *big.Int {
	return blockchain.CalcWork(uint32(bits))
}

// encodeBtcWork 累积工作量编码：big.Int 的大端字节（无前导零，确定性编码）；0 编码为空 bytes。
func encodeBtcWork(work *big.Int) []byte {
	if work == nil || work.Sign() <= 0 {
		return nil
	}
	return work.Bytes()
}

func decodeBtcWork(data []byte) *big.Int {
	return new(big.Int).SetBytes(data)
}

// getBtcChainState 读取 statedb 里的头链状态；全新链尚未写入时返回空状态。
// 只存在节点私有 localdb 的旧状态不受支持（未上线，升级需要全新的链状态）。
func getBtcChainState(sdb dbm.KV) (*ltypes.BtcChainState, error) {
	state := &ltypes.BtcChainState{}
	err := readDB(sdb, btcChainStateKey(), state)
	if err == types.ErrNotFound {
		return &ltypes.BtcChainState{}, nil
	}
	if err != nil {
		return nil, err
	}
	return state, nil
}

// loadBtcChainState 读取头链状态，并在 statedb 里还没有窗口时用 btc-lastheader + statedb 的
// 逐高度头表重建窗口。
//
// 只读共识状态：LocalDB 是节点私有的查询缓存，绝不能参与共识重建（否则各节点的窗口/上下文会
// 不同）。statedb 的头表若在中途有缺口，重建就停在那里；窗口退化成只有 tip 一个节点是确定性的，
// 扩展仍可用、回退会被拒（fail-closed）。
func loadBtcChainState(sdb dbm.KV) (*ltypes.BtcChainState, error) {
	state, err := getBtcChainState(sdb)
	if err != nil {
		return nil, err
	}
	if len(state.GetNodes()) > 0 {
		return state, nil
	}
	tip, err := getBtcLastHeader(sdb)
	if err != nil {
		return nil, err
	}
	if tip.GetHash() == "" {
		return state, nil
	}
	return rebuildBtcChainState(tip, sdb), nil
}

// rebuildBtcChainState 用 tip（statedb 的 btc-lastheader）和 statedb 的逐高度头表重建窗口。
func rebuildBtcChainState(tip *ltypes.BtcHeader, sdb dbm.KV) *ltypes.BtcChainState {
	headers := []*ltypes.BtcHeader{tip}
	cur := tip
	for len(headers) < btcWorkWindowSize && cur.GetHeight() > 0 {
		prev, err := getBtcHeaderFromState(sdb, cur.GetHeight()-1)
		if err != nil || prev.GetHash() == "" || prev.GetHash() != cur.GetPreviousHash() {
			break
		}
		headers = append(headers, prev)
		cur = prev
	}
	// headers 是从 tip 往回的顺序，反转成升序后从头累积工作量（最老节点的 work 即该链的 work 原点）。
	nodes := make([]*ltypes.BtcChainNode, 0, len(headers))
	work := new(big.Int)
	for i := len(headers) - 1; i >= 0; i-- {
		work = new(big.Int).Add(work, btcWorkOfBits(headers[i].GetBits()))
		nodes = append(nodes, &ltypes.BtcChainNode{
			Height: headers[i].GetHeight(),
			Hash:   headers[i].GetHash(),
			Work:   encodeBtcWork(work),
		})
	}
	return &ltypes.BtcChainState{Nodes: nodes}
}

// findBtcAttachNode 在窗口里查找本批首个头的父块。
//
// 错误码语义：
//   - ErrBtcHeaderDisorder：窗口为空（调用方应走 bootstrap 分支）或父块高度在 tip 之上（跳高，链不连续）；
//   - ErrBtcReorgTooDeep：父块比 tip 旧超过 maxBtcReorgDepth；
//   - ErrBtcHeaderUnknownAncestor：父块高度在窗口范围内但没有匹配的节点（分叉点不是我们的 canonical 链）。
func findBtcAttachNode(state *ltypes.BtcChainState, first *ltypes.BtcHeader) (*ltypes.BtcChainNode, error) {
	nodes := state.GetNodes()
	if len(nodes) == 0 || first.GetHeight() == 0 {
		return nil, ErrBtcHeaderDisorder
	}
	tipNode := nodes[len(nodes)-1]
	parentHeight := first.GetHeight() - 1
	if parentHeight > tipNode.GetHeight() {
		return nil, ErrBtcHeaderDisorder
	}
	if parentHeight+maxBtcReorgDepth < tipNode.GetHeight() {
		return nil, ErrBtcReorgTooDeep
	}
	for _, node := range nodes {
		if node.GetHeight() != parentHeight {
			continue
		}
		if node.GetHash() == first.GetPreviousHash() {
			return node, nil
		}
		return nil, ErrBtcHeaderUnknownAncestor
	}
	return nil, ErrBtcHeaderUnknownAncestor
}

// resolveBtcAttachHeader 取挂载点的完整头（构建难度/时间校验上下文用）。
// 只从共识状态读（statedb 的 tip 或逐高度头表），不读 LocalDB；拿不到就 fail-closed。
func resolveBtcAttachHeader(node *ltypes.BtcChainNode, tip *ltypes.BtcHeader, sdb dbm.KV) (*ltypes.BtcHeader, error) {
	if tip != nil && tip.GetHash() != "" &&
		tip.GetHash() == node.GetHash() && tip.GetHeight() == node.GetHeight() {
		return tip, nil
	}
	header, err := getBtcHeaderFromState(sdb, node.GetHeight())
	if err != nil || header.GetHash() != node.GetHash() {
		elog.Error("resolveBtcAttachHeader missing attach header in consensus state", "height", node.GetHeight(),
			"hash", node.GetHash(), "err", err)
		return nil, ErrBtcHeaderContextMissing
	}
	return header, nil
}

// btcHeadersPlan 一批头的处理决策：Exec 据此写 statedb，ExecLocal 据此写 localdb。
type btcHeadersPlan struct {
	headers []*ltypes.BtcHeader
	tip     *ltypes.BtcHeader
	tipWork *big.Int
	// switched 本批 tip 的累积工作量是否严格大于 canonical tip（bootstrap 时恒为 true）。
	switched bool
	// state 切换后的新窗口；未切换时等于原状态（不产生任何状态变更）。
	state *ltypes.BtcChainState
	// forkHeight 挂载点高度（本批首个头的父块高度）。
	forkHeight uint64
}

// planBtcHeaders 计算本批头的挂载点、累积工作量与 canonical tip 是否切换。
// 只依赖 statedb 状态（不读 localDB、不做 PoW/难度校验——那些由 checkBtcHeaders 负责），
// 因此 CheckTx 与 Exec 可以复用同一套确定性逻辑。sdb 是共识 statedb 的逐高度头表，
// 用于在切换到更短分支后把新窗口补回满（见 backfillBtcWorkWindow）。
func planBtcHeaders(state *ltypes.BtcChainState, headers []*ltypes.BtcHeader, sdb dbm.KV) (*btcHeadersPlan, error) {
	return planBtcHeadersWithAnchor(state, headers, sdb, nil)
}

// bootstrapBtcAnchorNode 把受信任的 bootstrap 锚点转成窗口节点（work=0，即本链 work 原点）。
// 高度 0（创世）由 chaincfg 合成、不落盘，也不放入窗口，保持无锚点网络的行为不变。
func bootstrapBtcAnchorNode(anchor *btcTrustedAnchor) *ltypes.BtcChainNode {
	if anchor == nil || anchor.Height == 0 {
		return nil
	}
	return &ltypes.BtcChainNode{
		Height: anchor.Height,
		Hash:   anchor.Hash,
		Work:   encodeBtcWork(new(big.Int)),
	}
}

// planBtcHeadersWithAnchor 同 planBtcHeaders，但在 bootstrap 时把受信任锚点节点也放进新窗口：
// 窗口因此覆盖锚点 H，后续从 H 分叉的合法重组可以定位到挂载点（而不必等锚点 height 到达窗口）。
// 锚点只在高度/父哈希与本批首个头匹配时加入，工作量仍从本批首个头起算（锚点 work=0）。
func planBtcHeadersWithAnchor(state *ltypes.BtcChainState, headers []*ltypes.BtcHeader, sdb dbm.KV,
	anchor *ltypes.BtcChainNode) (*btcHeadersPlan, error) {
	if len(headers) == 0 {
		return nil, types.ErrInvalidParam
	}
	nodes := state.GetNodes()
	plan := &btcHeadersPlan{headers: headers, tip: headers[len(headers)-1]}

	attachWork := new(big.Int)
	var bootstrapAnchor *ltypes.BtcChainNode
	if len(nodes) == 0 {
		// bootstrap：链上还没有任何索引，本批首个头的父块必须锚定到创世或已知 checkpoint
		// （见 checkBootstrapAnchor），工作量从本批首个头起算。
		if headers[0].GetHeight() > 0 {
			plan.forkHeight = headers[0].GetHeight() - 1
		}
		if anchor != nil && headers[0].GetHeight() > 0 &&
			anchor.GetHeight() == plan.forkHeight &&
			anchor.GetHash() == headers[0].GetPreviousHash() {
			bootstrapAnchor = anchor
		}
	} else {
		attach, err := findBtcAttachNode(state, headers[0])
		if err != nil {
			return nil, err
		}
		attachWork = decodeBtcWork(attach.GetWork())
		plan.forkHeight = attach.GetHeight()
	}

	works := make([]*big.Int, len(headers))
	tipWork := new(big.Int).Set(attachWork)
	for i, h := range headers {
		tipWork = new(big.Int).Add(tipWork, btcWorkOfBits(h.GetBits()))
		works[i] = tipWork
	}
	plan.tipWork = tipWork

	// bootstrap（窗口为空）恒等于切换：这条链就是由此批头定义的。
	plan.switched = len(nodes) == 0 || tipWork.Cmp(decodeBtcWork(nodes[len(nodes)-1].GetWork())) > 0
	if !plan.switched {
		plan.state = state
		return plan, nil
	}

	// 切换：新窗口 = 旧窗口里 <= forkHeight 的节点（分叉点及其之前，两条链共有）+ 本批节点，
	// 再截取最近 btcWorkWindowSize 个（新 tip 更低时，被替换掉的旧分支节点会自然滑出窗口）。
	newNodes := make([]*ltypes.BtcChainNode, 0, len(nodes)+len(headers)+1)
	if bootstrapAnchor != nil {
		newNodes = append(newNodes, bootstrapAnchor)
	}
	for _, node := range nodes {
		if node.GetHeight() <= plan.forkHeight {
			newNodes = append(newNodes, node)
		}
	}
	for i, h := range headers {
		newNodes = append(newNodes, &ltypes.BtcChainNode{
			Height: h.GetHeight(),
			Hash:   h.GetHash(),
			Work:   encodeBtcWork(works[i]),
		})
	}
	if len(newNodes) > btcWorkWindowSize {
		newNodes = newNodes[len(newNodes)-btcWorkWindowSize:]
	}
	if len(newNodes) < btcWorkWindowSize && sdb != nil {
		newNodes = backfillBtcWorkWindow(newNodes, headers, sdb)
	}
	plan.state = &ltypes.BtcChainState{Nodes: newNodes}
	// Backfill may shift the additive work scale to keep the oldest ancestor's work positive;
	// keep the reported tipWork consistent with the tip node Work in the state we commit.
	if len(newNodes) > 0 {
		plan.tipWork = decodeBtcWork(newNodes[len(newNodes)-1].GetWork())
	}
	return plan, nil
}

// backfillBtcWorkWindow extends a switched window that ended up shorter than
// btcWorkWindowSize (e.g. a short heavier branch forked near the bottom of the old window)
// by walking prevHash back from the new window's oldest node through the per-height header
// table in consensus state. Without this, a later legitimate reorg forking a few blocks
// below the new tip would fail with ErrBtcHeaderUnknownAncestor because the window is too
// short. Work values are kept additive-consistent with the existing window by deriving each
// ancestor's work from its child (and shifting all nodes by a constant if needed to stay
// positive). Deterministic: depends only on state, the batch headers, and the statedb lookup.
func backfillBtcWorkWindow(nodes []*ltypes.BtcChainNode, batch []*ltypes.BtcHeader,
	sdb dbm.KV) []*ltypes.BtcChainNode {
	if len(nodes) == 0 || len(nodes) >= btcWorkWindowSize {
		return nodes
	}
	batchByHash := make(map[string]*ltypes.BtcHeader, len(batch))
	for _, h := range batch {
		if h != nil {
			batchByHash[h.GetHash()] = h
		}
	}
	oldest := nodes[0]
	oldestHeader, ok := batchByHash[oldest.GetHash()]
	if !ok || oldestHeader.GetHeight() != oldest.GetHeight() {
		stateHeader, err := getBtcHeaderFromState(sdb, oldest.GetHeight())
		if err != nil || stateHeader.GetHash() != oldest.GetHash() {
			return nodes
		}
		oldestHeader = stateHeader
	}

	// Walk backward collecting ancestor headers (closest to oldest first).
	var ancestors []*ltypes.BtcHeader
	cur := oldestHeader
	for len(nodes)+len(ancestors) < btcWorkWindowSize && cur.GetHeight() > 0 {
		prev, err := getBtcHeaderFromState(sdb, cur.GetHeight()-1)
		if err != nil || prev.GetHash() == "" || prev.GetHash() != cur.GetPreviousHash() {
			break
		}
		ancestors = append(ancestors, prev)
		cur = prev
	}
	if len(ancestors) == 0 {
		return nodes
	}

	// Ancestor[0] is the parent of the old window's oldest node; ancestor[i] is the parent
	// of ancestor[i-1]. Work(child) = Work(parent) + work(bits(child)).
	ancestorWorks := make([]*big.Int, len(ancestors))
	childWork := new(big.Int).Set(decodeBtcWork(oldest.GetWork()))
	childBits := btcWorkOfBits(oldestHeader.GetBits())
	ancestorWorks[0] = new(big.Int).Sub(childWork, childBits)
	for i := 1; i < len(ancestors); i++ {
		ancestorWorks[i] = new(big.Int).Sub(ancestorWorks[i-1],
			btcWorkOfBits(ancestors[i-1].GetBits()))
	}

	// Work must stay positive for encoding. Shift the whole window by a constant so the
	// oldest ancestor's work equals its own block work (additive relations are preserved).
	oldestAncestorWork := ancestorWorks[len(ancestorWorks)-1]
	shift := new(big.Int)
	if oldestAncestorWork.Sign() <= 0 {
		shift.Neg(oldestAncestorWork)
		shift.Add(shift, btcWorkOfBits(ancestors[len(ancestors)-1].GetBits()))
		if shift.Sign() < 0 {
			shift.SetInt64(0)
		}
	}

	out := make([]*ltypes.BtcChainNode, 0, btcWorkWindowSize)
	for i := len(ancestors) - 1; i >= 0; i-- {
		work := new(big.Int).Add(ancestorWorks[i], shift)
		out = append(out, &ltypes.BtcChainNode{
			Height: ancestors[i].GetHeight(),
			Hash:   ancestors[i].GetHash(),
			Work:   encodeBtcWork(work),
		})
	}
	for _, node := range nodes {
		work := new(big.Int).Add(decodeBtcWork(node.GetWork()), shift)
		out = append(out, &ltypes.BtcChainNode{
			Height: node.GetHeight(),
			Hash:   node.GetHash(),
			Work:   encodeBtcWork(work),
		})
	}
	return out
}
