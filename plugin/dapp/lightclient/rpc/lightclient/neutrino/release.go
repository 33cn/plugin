package neutrino

import (
	"context"
	"encoding/hex"
	"fmt"
	"time"
)

// 侧车 B1 修复后，BuildWithdrawal 会按未签名 BTC txid 占住输入 RGB seal
// （ledger.pending_seal_reservations），只有 FinalizeWithdrawal 成功或 AbandonWithdrawal(psbt)
// 才释放。Go 只在 Finalize 前持久化了 sticky seal 与未签名 PSBT（rgb20.Adapter.RecordWithdrawBuild），
// 因此已构建但未签名的提现一旦在链上进入 released（自动不可恢复解锁 / 手工 abandon），必须按
// 持久化的 PSBT 调侧车 AbandonWithdrawal 释放，否则占用与重放归档永久残留、后续提现选不到这些 seal。
//
// 释放时机选在**链上终态为 released**（getWithdrawFinalState）而不是本地提交 unlock 或 pending
// 消失：unlock 提交后到链上确认前，旧 burn 仍有可能被结算（本地提交不等于已上链），此时释放
// 会让另一笔提现复用同一 seal；只有链上终态键 released 排除了结算（Exec_Unlock 与 Confirm 共用
// 终态键，先到者胜），此时旧构建已永远不可能生效，释放才是安全的。反过来 settled 绝不能调
// Abandon —— 那是已签付款/已结算的提现，侧车归档正是重放/对账依据。

// withdrawStatusReleased 链上已确认 released（Unlock 退回）后的本地终态标记。
//
// 保留而不是删除 withdraw state：pending 记录在链上 Unlock 后仍可能被 pullPendingTx 重新投递
// （重启全量重扫），状态若为空会被当成新提现重新构建、签名并广播 BTC 付款（而 Confirm 会被链上
// 终态键拒绝）——那是直接的资金损失。该标记让结算重试永久跳过它。
var withdrawStatusReleased = []byte("released")

// releaseRgb20WithdrawBuild 释放一笔链上已 released 提现的侧车构建占用：有持久化 PSBT 时调
// sidecar AbandonWithdrawal（RPC 幂等，released=false 也视为成功），成功后清理 sticky seal /
// 持久化 PSBT，并把本地状态落为 withdrawStatusReleased。RPC 或清理失败返回错误、记录保留，
// 由下一个周期重试（不阻塞主循环）。非 RGB20 / 无持久化 PSBT 时仅落终态标记。
func (n *neutrinoClient) releaseRgb20WithdrawBuild(burnTxHash []byte) error {
	if n == nil || len(burnTxHash) == 0 {
		return fmt.Errorf("release withdraw build: empty burn tx hash")
	}
	if n.rgb20 != nil {
		if _, err := n.rgb20.ReleaseWithdrawBuild(n.ctx, burnTxHash); err != nil {
			return err
		}
	}
	if err := n.setWithdrawState(burnTxHash, withdrawStatusReleased); err != nil {
		return fmt.Errorf("persist released withdraw state: %w", err)
	}
	return nil
}

// reconcileWithdrawBuild 检查单笔有持久化 PSBT 的 RGB20 提现构建的链上终态并据此处置：
//   - released：调 AbandonWithdrawal 释放侧车占用并清理记录；
//   - settled：**不调** Abandon（保留侧车归档），只丢弃本地未签名构建记录、保留 sticky seal 绑定；
//   - 空（仍在推进）/查询失败：原样保留，下个周期再查。
func (n *neutrinoClient) reconcileWithdrawBuild(burnTxHash []byte) {
	if n == nil || n.rgb20 == nil || len(burnTxHash) == 0 {
		return
	}
	terminal, err := n.getWithdrawFinalState(burnTxHash)
	if err != nil {
		log.Warn("reconcile rgb20 withdraw build: read final state failed, retry later",
			"burnTxHash", hex.EncodeToString(burnTxHash), "err", err)
		return
	}
	switch terminal {
	case withdrawFinalReleased:
		if err := n.releaseRgb20WithdrawBuild(burnTxHash); err != nil {
			log.Error("reconcile rgb20 withdraw build: release sidecar seal failed, retry later",
				"burnTxHash", hex.EncodeToString(burnTxHash), "err", err)
			return
		}
		log.Info("reconcile rgb20 withdraw build: released sidecar seal reservation",
			"burnTxHash", hex.EncodeToString(burnTxHash))
	case withdrawFinalSettled:
		// Settled payment keeps the sidecar replay archive intact (never Abandon). Drop only
		// the local unsigned-build record so this burn is not re-queried every cycle.
		if err := n.rgb20.ClearWithdrawPsbt(burnTxHash); err != nil {
			log.Warn("reconcile rgb20 withdraw build: clear build record for settled withdraw failed",
				"burnTxHash", hex.EncodeToString(burnTxHash), "err", err)
		}
	}
}

// releasePollInterval 释放对账周期。Abandon RPC 可能因侧车不可达而变慢，对账放在独立
// goroutine 里按固定周期跑，失败只记录并下周期重试，不阻塞 withdrawalProcessor 的结算/确认主循环。
const releasePollInterval = 10 * time.Second

// releaseWorker 周期性对账持久化的未签名提现构建，覆盖自动 unlock 路径
// （handleUnrecoverableRgb20Withdraw 提交 unlock 后没有本地回调点）与重启恢复；手工 abandon
// 路径在 retryAbandonedWithdraw 里还会直接调用 releaseRgb20WithdrawBuild（两处共用 Adapter
// 的串行化释放锁，重复调用幂等）。
func (n *neutrinoClient) releaseWorker() {
	ticker := time.NewTicker(releasePollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-ticker.C:
			n.reconcileWithdrawBuildsOnce()
		}
	}
}

// reconcileWithdrawBuildsOnce 对全部仍在库的未签名提现构建做一轮终态对账，并重试
// "构建后失败/崩溃留下、从未落成 sticky/PSBT"的待放弃构建（无需链上终态查询：它们从未签名、
// 不会广播，只需把侧车占用释放掉）。
func (n *neutrinoClient) reconcileWithdrawBuildsOnce() {
	if n == nil || n.rgb20 == nil {
		return
	}
	n.retryPendingWithdrawAbandonsOnce()
	for _, hash := range n.rgb20.WithdrawPsbtHashes() {
		n.reconcileWithdrawBuild(hash)
	}
}

// retryPendingWithdrawAbandonsOnce 跑一轮待放弃构建的 Abandon 重试；失败由 Adapter 记录并保留，
// 下个周期继续。使用节点生命周期 ctx（无则 context.Background）。
func (n *neutrinoClient) retryPendingWithdrawAbandonsOnce() {
	if n == nil || n.rgb20 == nil {
		return
	}
	ctx := n.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	n.rgb20.RetryPendingWithdrawAbandons(ctx)
}
