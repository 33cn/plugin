package executor

import (
	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
)

/*
 * 实现交易的链上执行接口
 * 关键数据上链（statedb）并生成交易回执（log）
 */

func (l *lightclient) Exec_BtcHeaders(headers *ltypes.BtcHeaders, tx *types.Transaction, index int) (*types.Receipt, error) {
	receipt := &types.Receipt{Ty: types.ExecOk}

	// 决策与 CheckTx 同一套逻辑（statedb 状态 + 本批头），保证"交易能过检查"与"执行结果"一致。
	state, err := loadBtcChainState(l.GetStateDB())
	if err != nil {
		elog.Error("Exec_BtcHeaders", "loadBtcChainState err", err)
		return nil, ErrBtcGetLastHeader
	}
	isBootstrap := len(state.GetNodes()) == 0
	var anchor *btcTrustedAnchor
	if isBootstrap && len(headers.GetHeaders()) > 0 {
		params := ltypes.GetBtcChainParams(lightCfg.BtcNetName)
		anchor, err = resolveBootstrapAnchor(headers.GetHeaders()[0], params)
		if err != nil {
			elog.Error("Exec_BtcHeaders resolve bootstrap anchor err", err)
			return nil, err
		}
	}
	plan, err := planBtcHeadersWithAnchor(state, headers.GetHeaders(), l.GetStateDB(),
		bootstrapBtcAnchorNode(anchor))
	if err != nil {
		elog.Error("Exec_BtcHeaders", "planBtcHeaders err", err)
		return nil, err
	}

	prevHeader, err := getBtcLastHeader(l.GetStateDB())
	if err != nil {
		elog.Error("Exec_BtcHeaders", "getBtcLastHeader err", err)
		return nil, ErrBtcGetLastHeader
	}

	commitHeader := plan.tip
	elog.Debug("Exec_BtcHeaders", "lastHeight", prevHeader.GetHeight(), "lastHash", prevHeader.GetHash(),
		"commitHeight", commitHeader.GetHeight(), "commitHash", commitHeader.GetHash(),
		"forkHeight", plan.forkHeight, "switched", plan.switched, "tipWork", plan.tipWork)

	log := &ltypes.BtcHeadersLog{
		LastHeight:    prevHeader.GetHeight(),
		LastHash:      prevHeader.GetHash(),
		CommitHash:    commitHeader.GetHash(),
		CommitHeight:  commitHeader.GetHeight(),
		Confirmations: commitHeader.GetConfirmations(),
		// B3/B4：本批的挂载点与选链结论，ExecLocal 靠它决定是否写入 localdb hash→height 索引。
		ForkHeight:        plan.forkHeight,
		CanonicalSwitched: plan.switched,
		TipWork:           encodeBtcWork(plan.tipWork),
		ReorgRuleVersion:  btcReorgRuleVersion,
	}

	// 未切换（本批是一条合法的、但累积工作量不占优的分叉）：不改 canonical 链，
	// 也不写任何状态——只留日志，运维据此能看到"收到了更轻的分叉"。
	if plan.switched {
		receipt.KV = append(receipt.KV,
			&types.KeyValue{
				Key:   btcLastHeaderKey(),
				Value: types.Encode(commitHeader),
			},
			&types.KeyValue{
				Key:   btcChainStateKey(),
				Value: types.Encode(plan.state),
			})
		// 共识状态里的逐高度头表：MTP/难度调整/挂载点上下文与 SPV 证明校验都只读这里，
		// 不允许回退到节点私有的 LocalDB。按高度存紧凑编码（原始 80B 头 + 高度）。
		// reorg 降 tip 后不删除新 tip 之上的旧分支头（StateDB 无有效删除）；读侧按
		// canonical tip 边界隐藏它们，后续同高度新头写入自然覆盖旧值。
		// bootstrap 时把受信任锚点头也写入同一张表（高度 = 锚点高度），供后续批次的
		// MTP/重调难度窗口把它当作父上下文读取；创世锚点（高度 0）由 chaincfg 合成，不落盘。
		if anchor != nil && anchor.Height > 0 {
			value, err := ltypes.EncodeBtcHeaderState(anchor.Header)
			if err != nil {
				elog.Error("Exec_BtcHeaders encode compact anchor header", "height", anchor.Height,
					"hash", anchor.Hash, "err", err)
				return nil, ErrToBtcWireHeader
			}
			receipt.KV = append(receipt.KV, &types.KeyValue{
				Key:   btcHeaderStateKey(anchor.Height),
				Value: value,
			})
		}
		for _, h := range plan.headers {
			value, err := ltypes.EncodeBtcHeaderState(h)
			if err != nil {
				elog.Error("Exec_BtcHeaders encode compact header", "height", h.GetHeight(),
					"hash", h.GetHash(), "err", err)
				return nil, ErrToBtcWireHeader
			}
			receipt.KV = append(receipt.KV, &types.KeyValue{
				Key:   btcHeaderStateKey(h.GetHeight()),
				Value: value,
			})
		}
		// 第一次写入头链时记录信任锚点高度（0=创世，>0=checkpoint），
		// 作为 context 校验的确定性边界。
		if _, ok, aerr := getBtcContextAnchor(l.GetStateDB()); aerr == nil && !ok {
			anchorHeight := plan.forkHeight
			if anchor != nil {
				anchorHeight = anchor.Height
			}
			receipt.KV = append(receipt.KV, &types.KeyValue{
				Key:   btcContextAnchorKey(),
				Value: types.Encode(&types.Int64{Data: int64(anchorHeight)}),
			})
		}
	}

	receipt.Logs = append(receipt.Logs, &types.ReceiptLog{
		Ty:  ltypes.TyBtcHeadersLog,
		Log: types.Encode(log),
	})

	return receipt, nil
}
