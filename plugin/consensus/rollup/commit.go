package rollup

import (
	"fmt"
	"time"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/types"
	pt "github.com/33cn/plugin/plugin/dapp/paracross/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rollup/types"
)

func (r *RollUp) makeCommit(part batchPart, round int64) *commitInfo {
	// Resolve in slice order. The sync point may not include the next slice.
	title := r.chainCfg.GetTitle()
	indices := r.cross.removePackedCrossTx(part.hashes)
	return &commitInfo{
		startIndex: part.startIndex,
		cp: &rtypes.CheckPoint{ChainTitle: title, CommitRound: round, Batch: part.batch,
			CrossTxSyncedHeight: r.cross.refreshSyncedHeight()},
		crossTx: &pt.RollupCrossTx{ChainTitle: title, CommitRound: round, TxIndices: indices},
	}
}

func (r *RollUp) handleBuildBatch() {
	fragIndex := r.initFragIndex
	for r.ctx.Err() == nil {
		details, prepared := r.getNextBatchBlocks(r.nextBuildHeight, fragIndex)
		if len(details) == 0 || (!prepared && fragIndex == 0) {
			time.Sleep(3 * time.Second)
			continue
		}
		parts, err := r.buildCommitData(details, fragIndex)
		if err == nil {
			cross := false
			for _, part := range parts {
				cross = cross || len(part.hashes) > 0
			}
			_, _, err = r.mainRules(parts[0].batch, cross)
		}
		if err != nil {
			rlog.Error("rollup build paused", "height", r.nextBuildHeight, "index", fragIndex, "err", err)
			time.Sleep(5 * time.Second)
			continue
		}
		for _, part := range parts {
			commit := r.makeCommit(part, r.nextBuildRound)
			sign := r.val.sign(r.nextBuildRound, part.batch)
			r.cache.addCommitInfo(commit)
			r.cache.addValidatorSign(true, sign)
			r.tryPubMsg(psValidatorSignTopic, types.Encode(sign), sign.CommitRound)
			r.nextBuildRound++
		}
		fragIndex = 0
		headers := parts[len(parts)-1].batch.BlockHeaders
		r.nextBuildHeight = headers[len(headers)-1].Height + 1
	}
}

const retryInterval = 30 * time.Second

type commitAttempt struct {
	round int64
	at    time.Time
}

func (a commitAttempt) ready(round int64, now time.Time) bool {
	return round != a.round || now.Sub(a.at) >= retryInterval
}

// An accepted RPC is not a confirmation. Only the on-chain status advances
// the round; a rollback can make a retained earlier round eligible again.
func (r *RollUp) handleCommit() {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var attempt, broadcast commitAttempt
	for {
		select {
		case <-r.ctx.Done():
			return
		case now := <-ticker.C:
			r.val.lock.RLock()
			round := r.val.status.CommitRound + 1
			r.val.lock.RUnlock()
			if sign := r.cache.localSign(round); sign != nil && broadcast.ready(round, now) {
				r.tryPubMsg(psValidatorSignTopic, types.Encode(sign), round)
				broadcast = commitAttempt{round, now}
			}
			next, ok := r.val.isMyCommitTurn(r.cfg.MaxCommitInterval)
			if !ok || !attempt.ready(next, now) {
				continue
			}
			commit := r.cache.getPreparedCommit(next, r.val.aggregateSign)
			if commit == nil {
				continue
			}
			attempt = commitAttempt{next, now}
			if err := r.commit2MainChain(commit); err != nil {
				rlog.Error("rollup submit", "round", next, "err", err)
			}
		}
	}
}

// A rollback can change the boundary or parent without changing the round.
// A stale fragment must not be signed or charged to the new branch.
func (info *commitInfo) follows(status *rtypes.RollupStatus) bool {
	if status == nil || status.CommitRound+1 != info.cp.CommitRound || status.BlockFragIndex != info.startIndex || len(info.cp.Batch.BlockHeaders) == 0 {
		return false
	}
	h := info.cp.Batch.BlockHeaders[0]
	if info.startIndex > 0 {
		return status.FragmentTxVersion == info.cp.Batch.TxVersion && h.Height == status.CommitBlockHeight && status.CommitBlockHash == common.ToHex(common.Sha256(types.Encode(h)))
	}
	return h.Height == status.CommitBlockHeight+1 && (status.CommitBlockHash == "" || status.CommitBlockHash == common.ToHex(h.ParentHash))
}

func (r *RollUp) commit2MainChain(info *commitInfo) error {
	status := r.getRollupStatus()
	if !info.follows(status) {
		return fmt.Errorf("rollup: main-chain progress changed; sync or restart to rebuild from confirmed status")
	}
	cfg, height, err := r.mainRules(info.cp.Batch, len(info.crossTx.GetTxIndices()) != 0)
	if err != nil {
		return err
	}
	rate, err := r.getProperFeeRate()
	if err != nil {
		return err
	}
	tx, err := r.val.submitter.signCommit(info, cfg, height, rate)
	if err != nil {
		return err
	}
	rlog.Info("rollup submit", "round", info.cp.CommitRound, "bytes", types.Size(tx), "fee", tx.Fee,
		"proofBytes", len(info.cp.AggregateValidatorSign), "signers", len(info.cp.ValidatorPubs), "pqUsed", r.val.pqUsed)
	return r.sendTx2MainChain(tx)
}
