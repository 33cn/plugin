package rollup

import (
	"bytes"
	"sync"

	rtypes "github.com/33cn/plugin/plugin/dapp/rollup/types"
)

const (
	// 缓存已提交的历史checkpoint数量(主要应对主链可能的分叉回滚情况)
	historyCacheCount = 10
)

type commitCache struct {
	lock          sync.RWMutex
	minCacheRound int64
	commitList    map[int64]*commitInfo
	signList      map[int64]*validatorSignMsgSet
}

func newCommitCache(currRound int64) *commitCache {

	c := &commitCache{minCacheRound: currRound}
	c.commitList = make(map[int64]*commitInfo, 32)
	c.signList = make(map[int64]*validatorSignMsgSet, 32)
	return c
}

func (c *commitCache) addCommitInfo(info *commitInfo) {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.commitList[info.cp.CommitRound] = info
}

func (c *commitCache) getCheckPoint(round int64) *rtypes.CheckPoint {

	c.lock.RLock()
	defer c.lock.RUnlock()
	if info := c.commitList[round]; info != nil {
		return info.cp
	}
	return nil
}

func (c *commitCache) addValidatorSign(isSelf bool, sign *rtypes.ValidatorSignMsg) {
	c.lock.Lock()
	defer c.lock.Unlock()
	set, ok := c.signList[sign.CommitRound]
	if !ok {
		set = &validatorSignMsgSet{others: make([]*rtypes.ValidatorSignMsg, 0, 8)}
		c.signList[sign.CommitRound] = set
	}
	if isSelf {
		set.self = sign
		return
	}

	// 检测是否有重复
	if set.self != nil && !bytes.Equal(set.self.MsgHash, sign.MsgHash) {
		return
	}
	for i, other := range set.others {
		if bytes.Equal(sign.PubKey, other.PubKey) {
			set.others[i] = sign
			return
		}
	}
	set.others = append(set.others, sign)
}

// clean already commit batch and sign
func (c *commitCache) cleanHistory(currRound int64) {
	c.lock.Lock()
	defer c.lock.Unlock()

	maxDelRound := currRound - historyCacheCount
	for i := c.minCacheRound; i <= maxDelRound; i++ {
		delete(c.signList, i)
		delete(c.commitList, i)
	}

	if maxDelRound >= c.minCacheRound {
		c.minCacheRound = maxDelRound + 1
	}
}

func (c *commitCache) localSign(round int64) *rtypes.ValidatorSignMsg {
	c.lock.RLock()
	defer c.lock.RUnlock()
	if set := c.signList[round]; set != nil {
		return set.self
	}
	return nil
}

func (c *commitCache) getPreparedCommit(round int64, aggreSign aggreSignFunc) *commitInfo {

	c.lock.Lock()
	defer c.lock.Unlock()

	if c.commitList[round] == nil {
		return nil
	}
	signSet := c.signList[round]
	pubs, aSign := aggreSign(signSet)
	if pubs == nil {
		return nil
	}
	info := c.commitList[round]

	cp := info.cp
	return &commitInfo{startIndex: info.startIndex, crossTx: info.crossTx, cp: &rtypes.CheckPoint{
		ChainTitle: cp.ChainTitle, CommitRound: cp.CommitRound, Batch: cp.Batch,
		CrossTxSyncedHeight: cp.CrossTxSyncedHeight, ValidatorPubs: pubs, AggregateValidatorSign: aSign,
	}}
}
