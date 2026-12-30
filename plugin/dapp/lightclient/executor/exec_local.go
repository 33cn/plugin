package executor

import (
	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
)

/*
 * 实现交易相关数据本地执行，数据不上链
 * 非关键数据，本地存储(localDB), 用于辅助查询，效率高
 */

// ExecLocal_BtcHeaders 维护 localDB 的 hash -> height 查询索引（只供 GetBtcHeaderByHash
// 定位高度；完整的逐高度头只存共识 StateDB，LocalDB 不再保存副本）。
//
// reorg 切链时不删除旧分支的 hash 索引：Query_GetBtcHeaderByHash 取到 height 后会从
// StateDB 读 canonical 头并校验 hash，不一致返回 ErrNotFound；若后续切回旧分支，残留
// 索引仍可命中。是否需要写索引由回执日志（Exec 写出，所有节点一致）决定。
func (l *lightclient) ExecLocal_BtcHeaders(headers *ltypes.BtcHeaders, tx *types.Transaction, receiptData *types.ReceiptData, index int) (*types.LocalDBSet, error) {
	dbSet := &types.LocalDBSet{}

	kv := l.btcHeadersLocalKV(headers.GetHeaders(), receiptData)
	if len(kv) == 0 {
		return dbSet, nil
	}
	//auto gen for localdb auto rollback
	return l.addAutoRollBack(tx, kv), nil
}

// btcHeadersLocalKV 计算本批头需要写入的 localdb hash -> height 索引 kv。
func (l *lightclient) btcHeadersLocalKV(headers []*ltypes.BtcHeader, receiptData *types.ReceiptData) []*types.KeyValue {
	log, err := findBtcHeadersLog(receiptData)
	if err != nil {
		elog.Error("btcHeadersLocalKV decode BtcHeadersLog err", "err", err)
		return nil
	}
	if log == nil {
		elog.Error("btcHeadersLocalKV no BtcHeadersLog in receipt, skip localdb update")
		return nil
	}
	if !log.GetCanonicalSwitched() && log.GetReorgRuleVersion() >= btcReorgRuleVersion {
		// 本批是更轻的分叉：canonical 链没变，不写索引。
		return nil
	}
	return appendBtcHeadersKV(nil, headers)
}

// appendBtcHeadersKV 写入每个头的 hash -> height 索引（LocalDB 不存完整头副本）。
func appendBtcHeadersKV(kv []*types.KeyValue, headers []*ltypes.BtcHeader) []*types.KeyValue {
	for _, h := range headers {
		kv = append(kv, &types.KeyValue{
			Key:   btcHeaderHashHeightKey(h.GetHash()),
			Value: types.Encode(&types.Int64{Data: int64(h.GetHeight())}),
		})
	}
	return kv
}

// findBtcHeadersLog 从回执日志里取 BtcHeadersLog；没有该日志时返回 (nil, nil)。
func findBtcHeadersLog(receiptData *types.ReceiptData) (*ltypes.BtcHeadersLog, error) {
	if receiptData == nil {
		return nil, nil
	}
	for _, receiptLog := range receiptData.GetLogs() {
		if receiptLog.GetTy() != ltypes.TyBtcHeadersLog {
			continue
		}
		log := &ltypes.BtcHeadersLog{}
		if err := types.Decode(receiptLog.GetLog(), log); err != nil {
			return nil, err
		}
		return log, nil
	}
	return nil, nil
}

// 当区块回滚时，框架支持自动回滚localdb kv，需要对exec-local返回的kv进行封装
func (l *lightclient) addAutoRollBack(tx *types.Transaction, kv []*types.KeyValue) *types.LocalDBSet {

	dbSet := &types.LocalDBSet{}
	dbSet.KV = l.AddRollbackKV(tx, tx.Execer, kv)
	return dbSet
}
