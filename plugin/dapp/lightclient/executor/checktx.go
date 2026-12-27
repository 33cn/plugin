package executor

import (
	"encoding/hex"
	"errors"
	"fmt"

	dbm "github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rgbxtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg"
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
	anchorHeight, err := btcTrustedAnchorHeight(l.GetStateDB(), params)
	if err != nil {
		elog.Error("checkBtcHeaders get context anchor err", err)
		return ErrBtcGetLastHeader
	}

	// B3/B4：本批必须挂到 canonical 链最近窗口里的某个节点上（分叉点可回退但深度受限），
	// 且挂载/选链决策与 Exec 同源（见 planBtcHeaders）。超深度的分叉在这里就被拒（fail-closed）。
	if _, err = planBtcHeaders(state, list); err != nil {
		elog.Error("checkBtcHeaders planBtcHeaders reject", "firstHeight", list[0].GetHeight(),
			"firstHash", list[0].GetHash(), "prevHash", list[0].GetPreviousHash(), "err", err)
		return err
	}

	// isBootstrap：链上还没有任何 BTC 头，首个头必须锚定到该网络的真实链
	// （父块为创世或命中内置 checkpoint 表），否则任何人都能自造一条短链作为头链起点
	// （见 checkBootstrapAnchor）。旧布局只存在 localdb 的头链不受支持（未上线，无兼容迁移）。
	isBootstrap := len(state.GetNodes()) == 0
	var prevCtx blockchain.HeaderCtx
	var prevHeader *ltypes.BtcHeader
	if !isBootstrap {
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
	} else if err = checkBootstrapAnchor(list[0], params); err != nil {
		elog.Error("checkBtcHeaders bootstrap anchor reject", "height", list[0].GetHeight(),
			"hash", list[0].GetHash(), "prevHash", list[0].GetPreviousHash(), "err", err)
		return err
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
		// 首次提交时(prevCtx=nil)没有前置上下文，仅首个 header 跳过 context 校验。
		if prevCtx != nil {
			canValidate, ctxErr := canValidateHeaderContext(prevCtx, chainCtx, anchorHeight)
			if ctxErr != nil {
				elog.Error("checkBtcHeaders header context unavailable", "height", h.GetHeight(),
					"hash", h.GetHash(), "err", ctxErr)
				return ctxErr
			}
			if !canValidate {
				// 只在受信任锚点（创世/checkpoint）的固定边界窗口内跳过 context：所需祖先落在锚点
				// 之下，任何节点都不可能从共识状态重建出完整样本，判定必须与节点状态无关。
				// sanity（PoW/顺序/锚点）已校验；这是确定性取舍，不是"缺数据就少采样"。
				prevHeader = h
				prevCtx = newBtcHeaderContext(h, prevCtx, l.GetStateDB(), params)
				continue
			}
			// skipCheckpoint=false：启用锚点表校验（见 btcChainContext.VerifyCheckpoint）。
			if err = blockchain.CheckBlockHeaderContext(btcHeader, prevCtx, blockchain.BFNone, chainCtx, false); err != nil {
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

// canValidateHeaderContext decides whether btcd's context validation (difficulty + MTP) has
// the complete ancestor set available from consensus state + candidate batch.
//
// It never degrades to a truncated MTP sample set: if the required ancestors are inside the
// consensus header chain but missing (corruption/gap), it fails closed. The only skip is the
// deterministic trusted-anchor boundary (genesis/checkpoint), where the required ancestor
// heights lie at or below the anchor whose header fields are not part of consensus state.
func canValidateHeaderContext(prevCtx blockchain.HeaderCtx, chainCtx *btcChainContext, anchorHeight uint64) (bool, error) {
	if prevCtx == nil {
		return false, nil
	}
	parentHeight := int64(prevCtx.Height())
	blocksPerRetarget := chainCtx.BlocksPerRetarget()
	if (parentHeight+1)%int64(blocksPerRetarget) == 0 {
		if prevCtx.RelativeAncestorCtx(blocksPerRetarget-1) == nil {
			firstNodeHeight := parentHeight - int64(blocksPerRetarget-1)
			// Genesis (height 0) is synthesized from chaincfg, so only a checkpoint anchor
			// (height > 0, whose header is not in consensus state) may skip this boundary.
			if anchorHeight > 0 && firstNodeHeight <= int64(anchorHeight) {
				return false, nil
			}
			return false, fmt.Errorf("%w: retarget ancestor height %d unavailable (parent %d)",
				ErrBtcHeaderContextMissing, firstNodeHeight, parentHeight)
		}
	}
	need := int32(btcMedianTimeWindow - 1)
	if parentHeight < int64(need) {
		need = int32(parentHeight)
	}
	if need > 0 && prevCtx.RelativeAncestorCtx(need) == nil {
		oldest := parentHeight - int64(btcMedianTimeWindow-1)
		if anchorHeight > 0 && oldest <= int64(anchorHeight) {
			return false, nil
		}
		return false, fmt.Errorf("%w: median-time-past ancestor height %d unavailable (parent %d)",
			ErrBtcHeaderContextMissing, oldest, parentHeight)
	}
	return true, nil
}
