package executor

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"time"

	dbm "github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rgbxtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
)

// CheckTx 实现自定义检验交易接口，供框架调用
func (l *lightclient) CheckTx(tx *types.Transaction, index int) error {

	action := &ltypes.LightClientAction{}

	err := types.Decode(tx.GetPayload(), action)
	if err != nil {
		elog.Error("CheckTx", "txHash", hex.EncodeToString(tx.Hash()), "Decode payload error", err)
		return ErrDecodeAction
	}

	if action.Ty == ltypes.TyBtcHeadersAction {

		err = l.checkBtcHeaders(tx, action.GetBtcHeaders())
	} else {
		err = types.ErrActionNotSupport
	}
	if err != nil {
		elog.Error("CheckTx", "txHash", hex.EncodeToString(tx.Hash()), "actionName", tx.ActionName(), "err", err)
	}
	return err
}

// maxBtcHeadersPerTx 单笔交易允许提交的最大 BTC 头数量。
// 中继（neutrino submitBitcoinHeaders）的 batchSize 正好等于这个值（64：mainnet 追平 10 万头需要的
// 提交速度，见 neutrino/btc_header_sync.go），因此这里是**硬边界**：调小会把中继的正常批次拒掉，
// 调大等于放宽"一笔交易把区块/mempool 灌满"的成本上限——原先只校验 >= 1，没有上界。
const maxBtcHeadersPerTx = 64

func (l *lightclient) checkBtcHeaders(tx *types.Transaction, headers *ltypes.BtcHeaders) error {

	// 授权来源是链上 guardian 节点组：paracross 动态成员表（para node join/quit 维护）。
	// 成员表缺失/为空/解码失败与提交者非成员分别返回可区分的错误（均 fail-closed）：前者是
	// 可变链上状态暂时不可用，后者是授权拒绝。
	guardianAddrs, err := rgbxtypes.GetGuardianNodeAddrsString(l.GetStateDB(), lightGuardianParachainTitle)
	if err != nil {
		elog.Error("checkBtcHeaders get guardian node addrs", "title", lightGuardianParachainTitle, "err", err)
		return ErrGuardianNodeGroupUnavailable
	}
	if !rgbxtypes.IsGuardianAddress(guardianAddrs, tx.From()) {
		elog.Error("checkBtcHeaders invalid committer", "from", tx.From(),
			"title", lightGuardianParachainTitle, "guardians", guardianAddrs)
		return ErrIllegalCommitAddress
	}

	state, err := loadBtcChainState(l.GetStateDB())
	if err != nil {
		elog.Error("checkBtcHeaders", "loadBtcChainState err", err)
		return ErrBtcGetLastHeader
	}
	tipHeader, err := getBtcLastHeader(l.GetStateDB())
	if err != nil {
		elog.Error("checkBtcHeaders", "getBtcLastHeader err", err)
		return ErrBtcGetLastHeader
	}

	list := headers.GetHeaders()
	if len(list) < 1 {
		elog.Error("checkBtcHeaders", "err", "commit empty headers")
		return types.ErrInvalidParam
	}
	if len(list) > maxBtcHeadersPerTx {
		elog.Error("checkBtcHeaders", "err", "too many headers in one tx", "count", len(list), "max", maxBtcHeadersPerTx)
		return ErrBtcHeadersTooMany
	}
	// 批内高度必须"逐个 +1"：同一高度重复提交（重放/灌水）与跳高都在这里挡住。
	// 首个头的高度不在此约束（bootstrap 允许从任意高度起，其合法性由 checkBootstrapAnchor 负责）。
	for i, h := range list {
		if h.GetHash() == "" {
			elog.Error("checkBtcHeaders nil header", "index", i)
			return types.ErrInvalidParam
		}
		// rawHeader 只属于共识 StateDB 的紧凑存储值，入站交易必须携带显式头字段。
		if len(h.GetRawHeader()) != 0 {
			elog.Error("checkBtcHeaders inbound header must not carry rawHeader", "index", i,
				"height", h.GetHeight())
			return types.ErrInvalidParam
		}
		if i > 0 && h.GetHeight() != list[i-1].GetHeight()+1 {
			elog.Error("checkBtcHeaders", "err", "header heights are not strictly increasing by 1",
				"prevHeight", list[i-1].GetHeight(), "height", h.GetHeight(), "index", i)
			return ErrBtcHeaderDuplicateHeight
		}
	}

	params := ltypes.GetBtcChainParams(lightCfg.BtcNetName)
	chainCtx := newBtcChainContext(params)
	timeSource := blockchain.NewMedianTime()

	// isBootstrap：链上还没有任何 BTC 头。有锚点的网络只接受最高锚点的直接子块（且该锚点必须
	// 配置了可信头上下文）；无锚点的网络只接受创世或接创世的首个头（见 resolveBootstrapAnchor）。
	isBootstrap := len(state.GetNodes()) == 0
	var anchor *btcTrustedAnchor
	if isBootstrap {
		anchor, err = resolveBootstrapAnchor(list[0], params)
		if err != nil {
			elog.Error("checkBtcHeaders bootstrap anchor reject", "height", list[0].GetHeight(),
				"hash", list[0].GetHash(), "prevHash", list[0].GetPreviousHash(), "err", err)
			return err
		}
	}

	// B3/B4：本批必须挂到 canonical 链最近窗口里的某个节点上（分叉点可回退但深度受限），
	// 且挂载/选链决策与 Exec 同源（见 planBtcHeadersWithAnchor）。超深度的分叉在这里就被拒（fail-closed）。
	if _, err = planBtcHeadersWithAnchor(state, list, l.GetStateDB(), bootstrapBtcAnchorNode(anchor)); err != nil {
		elog.Error("checkBtcHeaders planBtcHeaders reject", "firstHeight", list[0].GetHeight(),
			"firstHash", list[0].GetHash(), "prevHash", list[0].GetPreviousHash(), "err", err)
		return err
	}

	var prevCtx blockchain.HeaderCtx
	var prevHeader *ltypes.BtcHeader
	var anchorHeight uint64
	if isBootstrap {
		anchorHeight = anchor.Height
		switch {
		case anchor.Height > 0:
			// 可信锚点头作为 bootstrap 的上下文：难度从锚点起按 btcd 规则校验，
			// MTP 样本窗口在锚点以下的部分不可得（仅前 10 个块跳过 MTP，难度仍强制）。
			prevHeader = anchor.Header
			prevCtx = newBtcHeaderContext(anchor.Header, nil, l.GetStateDB(), params)
		case list[0].GetHeight() == 1:
			genesis := btcGenesisHeader(params)
			prevHeader = genesis
			prevCtx = newBtcHeaderContext(genesis, nil, l.GetStateDB(), params)
		}
	} else {
		anchorHeight, err = btcTrustedAnchorHeight(l.GetStateDB(), params)
		if err != nil {
			elog.Error("checkBtcHeaders get context anchor err", err)
			return ErrBtcGetLastHeader
		}
		attach, err := findBtcAttachNode(state, list[0])
		if err != nil {
			elog.Error("checkBtcHeaders findBtcAttachNode reject", "height", list[0].GetHeight(),
				"hash", list[0].GetHash(), "prevHash", list[0].GetPreviousHash(), "err", err)
			return err
		}
		// 挂载点的完整头：校验难度调整与时间需要它的 bits/时间戳/祖先链。
		prevHeader, err = resolveBtcAttachHeader(attach, tipHeader, l.GetStateDB())
		if err != nil {
			return err
		}
		prevCtx = newBtcHeaderContext(prevHeader, nil, l.GetStateDB(), params)
	}

	for _, h := range list {

		// 本批与挂载点（首个头）以及批内头之间必须严格连续：高度逐个 +1 且 prevHash 对得上。
		if prevHeader != nil && (prevHeader.GetHeight()+1 != h.GetHeight() || prevHeader.GetHash() != h.GetPreviousHash()) {
			elog.Error("checkBtcHeaders", "prevHeight", prevHeader.GetHeight(), "prevHash", prevHeader.GetHash(),
				"commitHeight", h.GetHeight(), "commitPrevHash", h.GetPreviousHash())
			return ErrBtcHeaderDisorder
		}

		btcHeader, err := toWireHeader(h)
		if err != nil {
			elog.Error("checkBtcHeaders", "height", h.GetHeight(), "hash", h.GetHash(), "toWireHeader err", err)
			return ErrToBtcWireHeader
		}
		hash := btcHeader.BlockHash()
		if hash.String() != h.GetHash() {
			elog.Error("checkBtcHeaders", "expectHash", hash, "height", h.GetHeight(), "hash", h.GetHash(), "err", err)
			return ErrInvalidBtcBlockHash
		}

		if err = blockchain.CheckBlockHeaderSanity(btcHeader, params.PowLimit, timeSource, blockchain.BFNone); err != nil {
			elog.Error("checkBtcHeaders CheckBlockHeaderSanity", "height", h.GetHeight(), "hash", h.GetHash(), "err", err)
			return mapBtcHeaderVerifyErr(err)
		}
		// 锚点表是所有节点共享的共识常量，任何情况下都强制校验（不依赖 localdb / 历史上下文）。
		chainCtx.setCheckHeight(int32(h.GetHeight()))
		if !chainCtx.VerifyCheckpoint(int32(h.GetHeight()), &hash) {
			elog.Error("checkBtcHeaders checkpoint mismatch", "height", h.GetHeight(), "hash", h.GetHash())
			return ErrBtcHeaderVerify
		}
		// 创世块本身（bootstrap height 0）没有前置上下文；其余头（包括锚点后第一个头）
		// 都必须做 context 校验，不存在"首个头直接跳过"的路径。
		if prevCtx != nil {
			skipMTP, ctxErr := btcHeaderContextMode(prevCtx, chainCtx, anchorHeight)
			if ctxErr != nil {
				elog.Error("checkBtcHeaders header context unavailable", "height", h.GetHeight(),
					"hash", h.GetHash(), "err", ctxErr)
				return ctxErr
			}
			if skipMTP {
				// 仅当 MTP 样本窗口延到受信任锚点以下时跳过 MTP 采样；期望难度仍按 btcd
				// calcNextRequiredDifficulty 规则强制校验。确定性取舍，不因状态差异缺数据跳过。
				if err = checkBtcHeaderContextWithoutMTP(btcHeader, prevCtx, chainCtx); err != nil {
					err = mapBtcHeaderVerifyErr(err)
					elog.Error("checkBtcHeaders header context (difficulty without MTP)", "height", h.GetHeight(),
						"hash", h.GetHash(), "err", err)
					return err
				}
			} else if err = blockchain.CheckBlockHeaderContext(btcHeader, prevCtx, blockchain.BFNone, chainCtx, false); err != nil {
				// regtest 批量导入场景下，连续快速挖块可能出现同秒时间戳。
				err = mapBtcHeaderVerifyErr(err)
				if !(lightCfg.AllowRegtestTimeWarp && lightCfg.BtcNetName == "regtest" && err == ErrBtcHeaderTimeTooOld) {
					elog.Error("checkBtcHeaders CheckBlockHeaderContext", "height", h.GetHeight(), "hash", h.GetHash(), "err", err)
					return err
				}
			}
		}
		prevHeader = h
		prevCtx = newBtcHeaderContext(h, prevCtx, l.GetStateDB(), params)

	}

	return nil

}

func mapBtcHeaderVerifyErr(err error) error {
	var ruleErr blockchain.RuleError
	if errors.As(err, &ruleErr) {
		switch ruleErr.ErrorCode {
		case blockchain.ErrUnexpectedDifficulty:
			return ErrBtcTargetBits
		case blockchain.ErrTimeTooOld:
			return ErrBtcHeaderTimeTooOld
		case blockchain.ErrTimeTooNew:
			return ErrBtcHeaderTimeTooNew
		case blockchain.ErrInvalidTime:
			return ErrBtcHeaderInvalidTime
		}
	}
	return ErrBtcHeaderVerify
}

// btcMedianTimeWindow 是 btcd CalcPastMedianTime 使用的样本数（medianTimeBlocks）。
const btcMedianTimeWindow = 11

// btcTrustedAnchorHeight returns the height below which header context is not part of
// consensus state: the persisted bootstrap anchor if present, else the network's highest
// checkpoint (0 for networks without checkpoints).
func btcTrustedAnchorHeight(sdb dbm.KV, params *chaincfg.Params) (uint64, error) {
	anchor, ok, err := getBtcContextAnchor(sdb)
	if err != nil {
		return 0, err
	}
	if ok {
		return anchor, nil
	}
	if height, _, ok := highestCheckpoint(btcCheckpointTable[params.Net]); ok {
		return height, nil
	}
	return 0, nil
}

// walkBtcHeaderContextToHeight walks prevCtx down to targetHeight through Parent() links.
// It returns false if the chain breaks (missing/corrupt ancestor or height mismatch) before
// reaching targetHeight.
func walkBtcHeaderContextToHeight(ctx blockchain.HeaderCtx, targetHeight int64) (blockchain.HeaderCtx, bool) {
	curr := ctx
	for curr != nil && int64(curr.Height()) > targetHeight {
		next := curr.Parent()
		if next == nil || next.Height() != curr.Height()-1 {
			return nil, false
		}
		curr = next
	}
	if curr == nil || int64(curr.Height()) != targetHeight {
		return curr, false
	}
	return curr, true
}

// btcHeaderContextMode determines which context checks apply to the next header after prevCtx.
//
// A retarget block always requires the full context (difficulty + MTP) and never skips: the
// trusted anchor header is persisted in consensus state at a difficulty-period boundary, so the
// retarget ancestor is available. If it is missing/corrupt, fail closed.
//
// A non-retarget block only needs its parent's bits/timestamp for difficulty. When the 11-sample
// MTP window reaches at or below the trusted anchor (anchor > 0, first 10 headers after the
// anchor), MTP cannot be sampled deterministically and only MTP is skipped (skipMTP=true).
// Missing ancestors above the anchor always fail closed.
func btcHeaderContextMode(prevCtx blockchain.HeaderCtx, chainCtx *btcChainContext,
	anchorHeight uint64) (skipMTP bool, err error) {
	parentHeight := int64(prevCtx.Height())
	nextHeight := parentHeight + 1
	blocksPerRetarget := int64(chainCtx.BlocksPerRetarget())
	sampleNeed := int64(btcMedianTimeWindow - 1)
	if parentHeight < sampleNeed {
		sampleNeed = parentHeight
	}
	desiredLow := parentHeight - sampleNeed

	if nextHeight%blocksPerRetarget == 0 {
		retargetAncestor := parentHeight - (blocksPerRetarget - 1)
		if retargetAncestor < 0 {
			return false, fmt.Errorf("%w: retarget ancestor height %d invalid (parent %d)",
				ErrBtcHeaderContextMissing, retargetAncestor, parentHeight)
		}
		if _, ok := walkBtcHeaderContextToHeight(prevCtx, retargetAncestor); !ok {
			return false, fmt.Errorf("%w: retarget ancestor height %d unavailable (parent %d)",
				ErrBtcHeaderContextMissing, retargetAncestor, parentHeight)
		}
		if anchorHeight > 0 && desiredLow < int64(anchorHeight) {
			return false, fmt.Errorf("%w: retarget block %d requires median-time-past ancestor height %d "+
				"below anchor %d", ErrBtcHeaderContextMissing, nextHeight, desiredLow, anchorHeight)
		}
		if _, ok := walkBtcHeaderContextToHeight(prevCtx, desiredLow); !ok {
			return false, fmt.Errorf("%w: median-time-past ancestor height %d unavailable (parent %d)",
				ErrBtcHeaderContextMissing, desiredLow, parentHeight)
		}
		return false, nil
	}

	requiredLow := desiredLow
	if requiredLow < int64(anchorHeight) {
		requiredLow = int64(anchorHeight)
	}
	if _, ok := walkBtcHeaderContextToHeight(prevCtx, requiredLow); !ok {
		return false, fmt.Errorf("%w: ancestor height %d unavailable (parent %d)",
			ErrBtcHeaderContextMissing, requiredLow, parentHeight)
	}
	if desiredLow < int64(anchorHeight) {
		return true, nil
	}
	return false, nil
}

// checkBtcHeaderContextWithoutMTP enforces everything btcd's CheckBlockHeaderContext does
// except the median-time-past sample check: expected difficulty, version thresholds, the
// testnet4 timewarp rule, checkpoint and fork-before-checkpoint checks.
func checkBtcHeaderContextWithoutMTP(header *wire.BlockHeader, prevCtx blockchain.HeaderCtx,
	chainCtx *btcChainContext) error {
	expectedBits, err := calcBtcNextRequiredBits(prevCtx, header.Timestamp, chainCtx)
	if err != nil {
		return err
	}
	if header.Bits != expectedBits {
		return blockchain.RuleError{
			ErrorCode: blockchain.ErrUnexpectedDifficulty,
			Description: fmt.Sprintf("block difficulty of %d is not the expected value of %d",
				header.Bits, expectedBits),
		}
	}
	params := chainCtx.ChainParams()
	blockHeight := prevCtx.Height() + 1
	if header.Version < 2 && blockHeight >= params.BIP0034Height ||
		header.Version < 3 && blockHeight >= params.BIP0066Height ||
		header.Version < 4 && blockHeight >= params.BIP0065Height {
		return blockchain.RuleError{
			ErrorCode:   blockchain.ErrBlockVersionTooOld,
			Description: fmt.Sprintf("new blocks with version %d are no longer valid", header.Version),
		}
	}
	if params.EnforceBIP94 {
		if err := assertBtcNoTimeWarp(blockHeight, chainCtx.BlocksPerRetarget(),
			header.Timestamp, time.Unix(prevCtx.Timestamp(), 0)); err != nil {
			return err
		}
	}
	blockHash := header.BlockHash()
	if !chainCtx.VerifyCheckpoint(blockHeight, &blockHash) {
		return blockchain.RuleError{
			ErrorCode: blockchain.ErrBadCheckpoint,
			Description: fmt.Sprintf("block at height %d does not match checkpoint hash",
				blockHeight),
		}
	}
	checkpointNode, err := chainCtx.FindPreviousCheckpoint()
	if err != nil {
		return err
	}
	if checkpointNode != nil && blockHeight < checkpointNode.Height() {
		return blockchain.RuleError{
			ErrorCode: blockchain.ErrForkTooOld,
			Description: fmt.Sprintf("block at height %d forks the main chain before the previous "+
				"checkpoint at height %d", blockHeight, checkpointNode.Height()),
		}
	}
	return nil
}

// maxBtcTimeWarp is btcd's maxTimeWarp for the testnet4 (BIP94) difficulty-adjustment rule.
const maxBtcTimeWarp = 600 * time.Second

func assertBtcNoTimeWarp(blockHeight, blocksPerRetarget int32, headerTimestamp,
	prevBlockTimestamp time.Time) error {
	if blockHeight%blocksPerRetarget != 0 {
		return nil
	}
	if headerTimestamp.Before(prevBlockTimestamp.Add(-maxBtcTimeWarp)) {
		return blockchain.RuleError{
			ErrorCode: blockchain.ErrTimewarpAttack,
			Description: fmt.Sprintf("block's timestamp %v is too early on diff adjustment block %v",
				headerTimestamp, prevBlockTimestamp),
		}
	}
	return nil
}

// calcBtcNextRequiredBits mirrors btcd's unexported calcNextRequiredDifficulty.
func calcBtcNextRequiredBits(lastNode blockchain.HeaderCtx, newBlockTime time.Time,
	c *btcChainContext) (uint32, error) {
	params := c.ChainParams()
	if params.PoWNoRetargeting {
		return params.PowLimitBits, nil
	}
	if lastNode == nil {
		return params.PowLimitBits, nil
	}
	blocksPerRetarget := c.BlocksPerRetarget()
	if (lastNode.Height()+1)%blocksPerRetarget != 0 {
		if params.ReduceMinDifficulty {
			reductionTime := int64(params.MinDiffReductionTime / time.Second)
			allowMinTime := lastNode.Timestamp() + reductionTime
			if newBlockTime.Unix() > allowMinTime {
				return params.PowLimitBits, nil
			}
			return findPrevTestNetDifficulty(lastNode, c)
		}
		return lastNode.Bits(), nil
	}
	firstNode := lastNode.RelativeAncestorCtx(blocksPerRetarget - 1)
	if firstNode == nil {
		return 0, fmt.Errorf("%w: retarget ancestor unavailable (parent %d)",
			ErrBtcHeaderContextMissing, lastNode.Height())
	}
	actualTimespan := lastNode.Timestamp() - firstNode.Timestamp()
	adjustedTimespan := actualTimespan
	if actualTimespan < c.MinRetargetTimespan() {
		adjustedTimespan = c.MinRetargetTimespan()
	} else if actualTimespan > c.MaxRetargetTimespan() {
		adjustedTimespan = c.MaxRetargetTimespan()
	}
	oldTarget := blockchain.CompactToBig(lastNode.Bits())
	if params.EnforceBIP94 {
		oldTarget = blockchain.CompactToBig(firstNode.Bits())
	}
	newTarget := new(big.Int).Mul(oldTarget, big.NewInt(adjustedTimespan))
	targetTimeSpan := int64(params.TargetTimespan / time.Second)
	newTarget.Div(newTarget, big.NewInt(targetTimeSpan))
	if newTarget.Cmp(params.PowLimit) > 0 {
		newTarget.Set(params.PowLimit)
	}
	return blockchain.BigToCompact(newTarget), nil
}

// findPrevTestNetDifficulty mirrors btcd's findPrevTestNetDifficulty: walk back over
// testnet minimum-difficulty blocks to the last regular difficulty. Missing ancestors above
// the trusted anchor fail closed instead of silently assuming PowLimitBits.
func findPrevTestNetDifficulty(startNode blockchain.HeaderCtx, c *btcChainContext) (uint32, error) {
	iter := startNode
	for iter != nil && iter.Height()%c.BlocksPerRetarget() != 0 &&
		iter.Bits() == c.ChainParams().PowLimitBits {
		iter = iter.Parent()
	}
	if iter == nil {
		return 0, fmt.Errorf("%w: minimum-difficulty ancestor unavailable (start height %d)",
			ErrBtcHeaderContextMissing, startNode.Height())
	}
	return iter.Bits(), nil
}
