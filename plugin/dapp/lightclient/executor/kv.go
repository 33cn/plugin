package executor

import (
	"fmt"

	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
)

/*
 * 用户合约存取kv数据时，key值前缀需要满足一定规范
 * 即key = keyPrefix + userKey
 * 需要字段前缀查询时，使用’-‘作为分割符号
 */

var (
	//KeyPrefixStateDB state db key必须前缀
	KeyPrefixStateDB = ltypes.BtcStateKeyPrefix
	//KeyPrefixLocalDB local db的key必须前缀
	KeyPrefixLocalDB = "LODB-lightclient-"
)

// statedb

func btcLastHeaderKey() []byte {
	return ltypes.BtcLastHeaderStateKey()
}

// btcChainStateKey B3/B4：canonical 头链最近若干节点的索引窗口（含每个节点的累积工作量）
func btcChainStateKey() []byte {
	return ltypes.BtcChainStateStateKey()
}

// btcHeaderStateKey consensus-state per-height canonical header table.
func btcHeaderStateKey(height uint64) []byte {
	return ltypes.BtcHeaderStateKey(height)
}

// btcContextAnchorKey records the trusted anchor height a chain was bootstrapped from.
func btcContextAnchorKey() []byte {
	return ltypes.BtcContextAnchorStateKey()
}

// localdb

func btcHeaderKey(height uint64) []byte {
	return []byte(KeyPrefixLocalDB + fmt.Sprintf("btc-header-%010d", height))
}

func btcHeaderHashHeightKey(hash string) []byte {
	return []byte(KeyPrefixLocalDB + "btc-hash2height-" + hash)
}
