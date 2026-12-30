// Copyright Fuzamei Corp. 2018 All Rights Reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package neutrino

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcwallet/walletdb"
)

// btcHeaderStartHeight 头链 bootstrap 的提交起点：**生效锚点表里的最高锚点 + 1**；没有锚点的网络
// → 1（创世之后第一个块）。
//
// 生效锚点表 = btcd chaincfg 内置锚点 + [exec.sub.lightclient] 的 btcCheckpointHeight/hash（见
// config.getChainParamsWithConfig；与执行器 btcCheckpointTable 同源同一份配置），因此中继与执行器
// 在节点配置一致时推出同一个值。起点与执行器锚点不配套时由启动期断言（btcBootstrapAnchorGuard）
// 显式断开（fail-closed）。
//
// 为什么起点有意义（不是"随便挑一个高度"）：bootstrap（链上还没有任何头）时，执行器要求首个头必须
// 锚定到真实链（父块 == 本网络某个锚点，见 executor 的 checkBootstrapAnchor），所以起点必须正好是
// 最高锚点 + 1；从锚点之前起会连一条链上无法证明的分叉。
func btcHeaderStartHeight(params *chaincfg.Params) uint64 {
	top := uint64(0)
	if params != nil {
		for _, cp := range params.Checkpoints {
			if cp.Height > 0 && uint64(cp.Height) > top {
				top = uint64(cp.Height)
			}
		}
	}
	return top + 1
}

/*
 * submitBitcoinHeaders 把 btcd/neutrino 的 canonical 头链提交到 chain33。
 *
 * 关键改动（B3 的中继侧配套）：**每个 tick 先与链上 canonical 头链对账，再决定从哪个高度提交**，
 * 而不是拿一个内存变量单调推进。BTC 重组后中继能自己回退到一致高度重发；对不上的错位（回退深度
 * 超限、起点/锚点配置错位）显式报错并停在那个状态，不再无限重试同一个批。算法与错误语义见
 * btc_header_sync.go。
 */
func (n *neutrinoClient) submitBitcoinHeaders() {
	// Wait for the main-chain lightclient executor fork before touching the main chain.
	// Local P2P header/filter sync runs in its own goroutine and is not gated here.
	n.waitUntilDone("wait lightclient fork active", func() bool {
		return n.mainChainForkStatus(mainChainForkLightclient).Active
	}, 0)

	// Resolve the effective anchor now that the executor is available. This matters when the
	// runtime started before activation (local P2P sync ran with local checkpoints only): the
	// relay must use the main-chain anchor for its bootstrap start height and fail closed on a
	// local/main-chain mismatch (height or hash).
	baseParams := ltypes.GetBtcChainParams(n.cfg.NetName)
	var report btcHeaderReportLimiter
	effectiveParams := n.resolveRelayAnchorOrFail(n.ctx, baseParams, &report)
	if effectiveParams == nil {
		return
	}
	// 起点是生效锚点表（chaincfg 内置 + 部署期配置的锚点）最高锚点 + 1，见 btcHeaderStartHeight。
	// 只在链上还没有任何头（tip==0）时被用到；头链一旦长起来，起点由对账得出。
	startHeight := btcHeaderStartHeight(effectiveParams)
	reconciler := &btcHeaderReconciler{
		chain:       &chain33BtcHeaderView{n: n},
		local:       &neutrinoBtcHeaderView{n: n},
		startHeight: startHeight,
		maxDepth:    maxBtcHeaderReorgDepth,
	}
	// 启动期等主链可查询（与改造前一致）：查不通时不提交，交给后续 tick 继续重试。
	n.waitUntilDone("wait getChain33BtcLastHeader", func() bool {
		_, err := reconciler.chain.chainTipHeader()
		return err == nil
	}, 0)

	log.Info("submitBitcoinHeaders start", "startHeight", startHeight, "netName", n.cfg.NetName,
		"maxReorgDepth", maxBtcHeaderReorgDepth, "batchSize", btcHeaderBatchSize)

	interval := n.cfg.BtcBlockInterval/3 + 1
	ticker := time.NewTicker(time.Second * time.Duration(interval))
	defer ticker.Stop()

	state := &btcHeaderSyncState{}
	for {
		select {
		case <-n.ctx.Done():
			return

		case <-ticker.C:

			best := n.getBestBlock()
			if best == nil || best.Height <= 0 {
				continue
			}
			n.submitBtcHeadersOnce(reconciler, state, uint64(best.Height))

		}
	}
}

// btcConfirmedHeight 本地视图里"已经足够确认、可以提交"的最高高度。
// 本地 tip 还不到配置的确认数时返回 0（改造前这里会 uint64 下溢成极大的高度，进而按高度查一堆
// 根本还不存在的头）。
func (n *neutrinoClient) btcConfirmedHeight(localTip uint64) uint64 {
	confirmations := uint64(n.cfg.BlockConfirmations)
	if localTip <= confirmations {
		return 0
	}
	return localTip - confirmations
}

// buildBtcHeaderBatch 组装 [from, to] 的逐高度头。中途取不到头就截断（保持连续），
// 第一个头就取不到时返回空批。
func (n *neutrinoClient) buildBtcHeaderBatch(from, to, bestHeight uint64) []*ltypes.BtcHeader {
	headers := make([]*ltypes.BtcHeader, 0, to-from+1)
	for height := from; height <= to; height++ {
		header, err := n.neutrinoCS.BlockHeaders.FetchHeaderByHeight(uint32(height))
		if err != nil {
			log.Error("buildBtcHeaderBatch FetchHeaderByHeight", "height", height, "err", err)
			break
		}
		headers = append(headers, &ltypes.BtcHeader{
			Hash:          header.BlockHash().String(),
			Confirmations: bestHeight - height + 1,
			Height:        height,
			Version:       uint32(header.Version),
			MerkleRoot:    header.MerkleRoot.String(),
			Time:          header.Timestamp.Unix(),
			Nonce:         uint64(header.Nonce),
			Bits:          int64(header.Bits),
			PreviousHash:  header.PrevBlock.String(),
		})
	}
	return headers
}

// submitBtcHeadersOnce 对账一次并提交一批头。
//
// 所有错误都只影响本轮：可自愈的问题（查询失败、主链未就绪、本地还没追上）等下一轮；不可自愈的问题
// （链上明确拒收、回退深度超限、起点与锚点不配套）显式报错并停在那个状态，同一个状态只报一次。
// 同一批在途时不会每个 tick 都重发（见 btcHeaderSyncState）。
func (n *neutrinoClient) submitBtcHeadersOnce(r *btcHeaderReconciler, st *btcHeaderSyncState, localTip uint64) {
	// Do not reconcile or submit anything until the main-chain lightclient fork is active;
	// the gate logs the waiting/disabled state with rate limiting and touches no sync state.
	if err := n.requireMainChainForkActiveForExec(ltypes.LightclientX); err != nil {
		return
	}

	plan, err := r.plan(localTip)
	if err != nil {
		switch {
		case errors.Is(err, errBtcReconcileLocalBehind):
			// btcd 还在这条链上往前同步（重启/重建头库）：等它追上，不是错误。
			// 状态是"本地落后"，与每一轮的具体高度无关，故用固定 key（否则每轮都会刷一条）。
			if st.report.allow("local-behind") {
				log.Info("submitBitcoinHeaders waiting for the local btc header view to catch up", "err", err)
			}
		default:
			// 不可自愈：允许窗口内找不到任何一致高度（超深重组 / 换网 / 起点与锚点不配套）。
			// 显式报错，同一状态只报一次，停在这里等运维处理（重新 bootstrap）。
			if st.report.allow("unreconcilable") {
				log.Error("submitBitcoinHeaders cannot reconcile the local btc header view with the on-chain chain, "+
					"header submission is stalled until this changes (re-bootstrap, or make sure the relay and "+
					"the lightclient executor are the same build, so their btc checkpoint tables match)",
					"err", err, "localTip", localTip)
			}
		}
		return
	}
	st.report.reset()

	// L2：只在 bootstrap（链上 tip==0，此时才用得上本地推出的起点）断言起点与链上锚点配套。
	// 不配套就是"每个 batch 都被执行器以 ErrBtcHeaderNoAnchor 确定性拒收"，这里直接不发交易（fail-closed），
	// 并把期望值打进日志；链上不支持该查询（旧执行器）或本网络没有锚点时降级为照常提交。
	if plan.chainTipHeight == 0 && !r.anchor.check(r.chain, r.startHeight) {
		return
	}

	now := time.Now()
	from, to, reason := st.beginSubmit(plan, n.btcConfirmedHeight(localTip), now)
	switch reason {
	case btcHeaderSubmitPlanHalted:
		// 同一个计划刚被链上明确拒收过：在它变化之前不再重复提交（不刷屏），等对账给出新计划。
		log.Debug("submitBtcHeadersOnce plan halted after an unrecoverable rejection", "plan", plan.key())
		return
	case btcHeaderSubmitNothingConfirmed:
		return
	case btcHeaderSubmitAlreadyInFlight:
		log.Debug("submitBtcHeadersOnce batch already in flight", "next", plan.nextSubmitHeight,
			"pendingTop", st.pendingTop)
		return
	}

	headers := n.buildBtcHeaderBatch(from, to, localTip)
	if len(headers) == 0 {
		return
	}
	top := headers[len(headers)-1].GetHeight()
	payload := &ltypes.BtcHeaders{Headers: headers}
	txHash, submitErr := n.submitMainChainTx(ltypes.LightclientX, ltypes.NameBtcHeadersAction, payload)
	result := classifyBtcHeaderSubmitErr(submitErr)

	switch result {
	case btcHeaderSubmitAccepted, btcHeaderSubmitDuplicateAccepted:
		duplicate := result == btcHeaderSubmitDuplicateAccepted
		st.finishSubmit(plan, from, top, now, result)
		// 提交被受理 = 提交侧的问题（临时失败/拒收/空转）已经过去，允许下次重新报告。
		st.submitReport.reset()
		if plan.rolledBack {
			log.Info("submitBtcHeadersOnce resubmitted after rollback", "from", from, "to", top,
				"matchedHeight", plan.matchedHeight, "chainTip", plan.chainTipHeight,
				"localTip", plan.localTipHeight, "probes", plan.probes, "txHash", txHash, "duplicate", duplicate)
		} else {
			log.Debug("submitBtcHeadersOnce submitted", "from", from, "to", top,
				"chainTip", plan.chainTipHeight, "txHash", txHash, "duplicate", duplicate)
		}
		// 反复把同一批当成新交易提交、链上 canonical 链却毫无推进：报一次（不停心跳，也不刷屏）。
		if st.futileSubmits >= maxBtcHeaderFutileSubmits && st.submitReport.allow("futile:"+plan.key()) {
			log.Error("submitBtcHeadersOnce the same batch keeps being resubmitted without advancing the "+
				"on-chain chain (the local chain may be lighter than the on-chain canonical chain, or chain33 is not producing blocks)",
				"from", from, "to", top, "chainTip", plan.chainTipHeight, "count", st.futileSubmits)
		}
	case btcHeaderSubmitRejected:
		// 确定性拒收：重试同一批永远不会成功，记下这个计划并显式报错（只报一次）。
		st.finishSubmit(plan, from, top, now, result)
		if st.submitReport.allow("rejected:" + submitErr.Error()) {
			log.Error("submitBtcHeadersOnce btc header batch rejected by chain33, stop resubmitting this batch",
				"from", from, "to", top, "plan", plan.key(), "err", submitErr)
		}
	default:
		// 可自愈：网络/主链未就绪/费用等，下一轮重试（同一个错只报一次，避免每轮刷屏）。
		if st.submitReport.allow("transient:" + submitErr.Error()) {
			log.Warn("submitBtcHeadersOnce submit btc headers failed, retry next round",
				"from", from, "to", top, "err", submitErr)
		}
	}
}

// depositWatcher 监听比特币充值交易, 并向chain33主链提交rgbx deposit交易
func (n *neutrinoClient) depositWatcher() {

	depositChan := n.bw.GetDepositChannel()
	retryTicker := time.NewTicker(time.Second * 30)
	var retryList []*btcPendingTx
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-retryTicker.C:
			temp := retryList
			retryList = retryList[:0]
			for _, pendingTx := range temp {
				if err := n.commitDepositTx(pendingTx); err != nil {
					if IsWaitingForMainChainForkActivation(err) {
						log.Debug("depositWatcher waiting for main-chain fork activation, retry later",
							"txHash", pendingTx.txHash.String())
					} else {
						log.Error("depositWatcher commitDepositTx retry", "txHash", pendingTx.txHash.String(), "err", err)
					}
					retryList = append(retryList, pendingTx)
				}
			}
		case pendingTx := <-depositChan:

			// 分类排除防御（BL-5）：已知 RGB 交易的充值走 RGB20 路径，绝不经 BTC 路径双铸。
			if n.rgb20 != nil && n.rgb20.IsKnownRgbTxid(pendingTx.txHash.String()) {
				log.Debug("depositWatcher skip known rgb tx", "txHash", pendingTx.txHash.String())
				continue
			}
			if err := validatePendingDeposit(pendingTx); err != nil {
				log.Error("depositWatcher invalid deposit notification", "txHash", pendingTx.txHash.String(),
					"amount", pendingTx.depositAmount, "userID", pendingTx.chain33DepositAddress, "err", err)
				continue
			}

			if err := n.commitDepositTx(pendingTx); err != nil {
				if IsWaitingForMainChainForkActivation(err) {
					log.Debug("depositWatcher waiting for main-chain fork activation, retry later",
						"txHash", pendingTx.txHash.String())
				} else {
					log.Error("depositWatcher commitDepositTx", "txHash", pendingTx.txHash.String(), "err", err)
				}
				retryList = append(retryList, pendingTx)
			}
		}
	}
}

// validatePendingDeposit 校验一笔待提交的充值：归属（userID = chain33 地址串）与金额必须已经由
// analyzeTransaction 从 **派生充值脚本** 反解出来（见 btcwallet.go 的 analyzeTransaction）。
//
// 硬切后**没有**"归属为空就退回第一个输入的 UTXO"这条兜底了：链上 checkDeposit 要求
// depositAddress 是 chain33 地址串（P2WSH 派生里的 userID），UTXO 形态一律 ErrInvalidDepositAddress。
// 兜底只会提交一份必被拒的交易，然后在 retryList 里每 30 秒重试、无限刷 ERROR —— 明确的
// "这笔充值没有归属"比"永远重试一笔注定被拒的交易"更接近事实。
func validatePendingDeposit(p *btcPendingTx) error {
	if p == nil || p.tx == nil {
		return fmt.Errorf("pending tx data missing")
	}
	if p.depositAmount <= 0 {
		return fmt.Errorf("invalid deposit amount %d", p.depositAmount)
	}
	if p.chain33DepositAddress == "" {
		return fmt.Errorf("deposit has no attributed user id: the tx pays no watched deposit script")
	}
	return validateDepositUserID(p.chain33DepositAddress)
}

// depositSubmitResult 一次充值提交（单次 submitMainChainTx）的结果分类。
type depositSubmitResult int

const (
	depositSubmitAccepted depositSubmitResult = iota
	depositSubmitDuplicateAccepted
	depositSubmitRejected
	depositSubmitTransient
)

// depositDeterministicRejectMarkers 执行器对充值证明的确定性拒绝文案（errors.Is 无法跨进程传递，
// 链上错误回包只保留文本）。这些拒绝对同一 payload 重试永远不会成功；其余错误（网络/RPC/费用、
// 确认数不足等）仍交给重试路径。
var depositDeterministicRejectMarkers = []string{
	"deposit script generation ambiguous",
	"deposit script generation retired",
	"deposit script generation not active",
	"deposit script not registered",
	"deposit script registration mismatch",
	"invalid deposit amount",
	"invalid deposit address",
	"invalid deposit p2wsh script",
	"invalid deposit script registration",
	"invalid rgb deposit seal script",
}

// classifyDepositSubmitErr 判定一次充值提交的结果：成功 / duplicate（幂等已受理）/
// 确定性拒绝（记 rejected、不重试）/ 临时失败（返回 error 交给上层重试）。
func classifyDepositSubmitErr(err error) depositSubmitResult {
	if err == nil {
		return depositSubmitAccepted
	}
	// Waiting for fork activation must stay retryable and must never mark the deposit rejected.
	if IsWaitingForMainChainForkActivation(err) {
		return depositSubmitTransient
	}
	msg := err.Error()
	if strings.Contains(msg, "duplicate") {
		return depositSubmitDuplicateAccepted
	}
	for _, marker := range depositDeterministicRejectMarkers {
		if strings.Contains(msg, marker) {
			return depositSubmitRejected
		}
	}
	return depositSubmitTransient
}

func (n *neutrinoClient) commitDepositTx(pendingTx *btcPendingTx) error {
	stateKey := depositStateKey(pendingTx.txHash, pendingTx.chain33DepositAddress, pendingTx.depositAmount)
	if state := n.getDepositState(stateKey); bytes.Equal(state, depositStatusProcessed) || bytes.Equal(state, depositStatusRejected) {
		log.Debug("commitDepositTx already settled", "txHash", pendingTx.txHash.String(),
			"depositAddress", pendingTx.chain33DepositAddress, "amount", pendingTx.depositAmount,
			"state", string(state))
		n.bw.removePendingTx(pendingKeyOf(pendingTx))
		return nil
	}
	// 分类排除防御（BL-5）：已知 RGB 交易由 RGB20 路径铸造，跳过 BTC 铸造。
	if n.rgb20 != nil && n.rgb20.IsKnownRgbTxid(pendingTx.txHash.String()) {
		log.Debug("commitDepositTx skip known rgb tx", "txHash", pendingTx.txHash.String())
		return nil
	}
	// Wait for the main-chain rgbx executor fork before building the SPV proof or submitting.
	if err := n.requireMainChainForkActiveForExec(rtypes.RgbxX); err != nil {
		return err
	}
	proof, err := n.bw.buildTxExistenceProofWithCoinbase(pendingTx)
	if err != nil {
		log.Error("commitDepositTx buildTxExistenceProof", "txHash", pendingTx.txHash.String(), "err", err)
		return err
	}
	spv := proof.spv
	buf := bytes.NewBuffer(make([]byte, 0, pendingTx.tx.SerializeSizeStripped()))
	if err = pendingTx.tx.SerializeNoWitness(buf); err != nil {
		log.Error("commitDepositTx SerializeNoWitness", "txHash", pendingTx.txHash.String(), "err", err)
		return err
	}
	deposit := &rtypes.DepositAsset{
		Amount:         int64(pendingTx.depositAmount),
		DepositAddress: pendingTx.chain33DepositAddress,
		AssetSymbol:    rtypes.BTCSymbol,
		TxProof: &rtypes.BtcTxProof{
			TxData:              buf.Bytes(),
			BlockHash:           pendingTx.blockHash.String(),
			BlockHeight:         uint64(pendingTx.blockHeight),
			TxIndex:             spv.GetTxIndex(),
			MerkleProof:         spv.GetBranchProof(),
			CoinbaseTxData:      proof.coinbaseTxData,
			CoinbaseMerkleProof: proof.coinbaseMerkleProof,
		},
	}
	mainChainTxHash, submitErr := n.submitMainChainTx(rtypes.RgbxX, rtypes.NameDepositAssetAction, deposit)
	switch classifyDepositSubmitErr(submitErr) {
	case depositSubmitAccepted, depositSubmitDuplicateAccepted:
		if submitErr != nil {
			log.Info("commitDepositTx deposit already on chain, treat as accepted",
				"btxHash", pendingTx.txHash.String(), "mainChainTxHash", mainChainTxHash,
				"depositAddress", pendingTx.chain33DepositAddress, "amount", pendingTx.depositAmount, "err", submitErr)
		}
		if err = n.setDepositState(stateKey, depositStatusProcessed); err != nil {
			log.Error("commitDepositTx setDepositState processed", "txHash", pendingTx.txHash.String(),
				"depositAddress", pendingTx.chain33DepositAddress, "amount", pendingTx.depositAmount, "err", err)
		}
		n.bw.removePendingTx(pendingKeyOf(pendingTx))
		log.Debug("commitDepositTx submit deposit success", "btxHash", pendingTx.txHash.String(),
			"depositAddr", deposit.GetDepositAddress(), "amount", deposit.GetAmount(),
			"mainChainTxHash", mainChainTxHash)
		return nil
	case depositSubmitRejected:
		// 确定性拒绝：不重试、不阻塞后续充值。记录终态并移除 pending，重启/重放时直接跳过。
		log.Error("ALERT commitDepositTx deposit claim rejected by chain33, not retried; manual action required: "+
			"verify whether this deposit needs a refund or manual recovery",
			"btxTxHash", pendingTx.txHash.String(), "depositAddress", pendingTx.chain33DepositAddress,
			"amount", pendingTx.depositAmount, "generation", pendingTx.depositGeneration,
			"mainChainTxHash", mainChainTxHash, "err", submitErr)
		if stateErr := n.setDepositState(stateKey, depositStatusRejected); stateErr != nil {
			log.Error("commitDepositTx setDepositState rejected", "txHash", pendingTx.txHash.String(),
				"depositAddress", pendingTx.chain33DepositAddress, "amount", pendingTx.depositAmount, "err", stateErr)
		}
		n.bw.removePendingTx(pendingKeyOf(pendingTx))
		return nil
	default:
		log.Warn("commitDepositTx transient submit failure, retry later", "btxTxHash", pendingTx.txHash.String(),
			"depositAddress", pendingTx.chain33DepositAddress, "amount", pendingTx.depositAmount, "err", submitErr)
		return submitErr
	}
}

func pending2WithdrawRequest(chain33Pending *rtypes.PendingTx) *withdrawRequest {
	return &withdrawRequest{
		chain33WithdrawHash: chain33Pending.GetTxHash(),
		assetSymbol:         chain33Pending.GetAssetSymbol(),
		amount:              btcutil.Amount(chain33Pending.GetAmount()),
		feeRate:             btcutil.Amount(chain33Pending.GetFeeRate()),
		toAddress:           chain33Pending.GetTargetAddress(),
		generation:          chain33Pending.GetGeneration(),
	}
}

func (n *neutrinoClient) processWithdrawRequest(req *withdrawRequest) (err error) {

	// 与"受理放弃提现"互斥：受理方写入 abandoning 之后这里必须立刻让位，不能继续签名/广播；
	// 反过来，签名/广播进行中时受理方必须等它结束再重新检查 hasSignedPayment。
	n.paymentMu.Lock()
	defer n.paymentMu.Unlock()
	txHash := hex.EncodeToString(req.chain33WithdrawHash)
	state := n.getWithdrawState(req.chain33WithdrawHash)
	if isAbandoningState(state) {
		return fmt.Errorf("withdraw %s is being abandoned", txHash)
	}
	// A burn chain33 already settled must never be signed again. This gate used to exist
	// only on the withdrawReqChan intake; a request that was already sitting in the retry
	// queue kept calling buildWithdrawTx once per tick after the local confirm landed.
	if bytes.Equal(state, withdrawStatusConfirmed) {
		log.Debug("processWithdrawRequest skip: withdrawal is already settled", "txHash", txHash)
		return nil
	}
	// 已经换过更高费率的版本时，绝不能再签一次原始低费率交易：周期性重扫可能重新投递同一条
	// pending，若这里照常构造原始交易，会覆盖输入金额记录，甚至把旧版本重新广播出去。
	// 替换后的重播由 signedtx.go 的最新记录负责。
	if req.bump == nil {
		applied, ok, err := n.getAppliedWithdrawFeeRate(req.chain33WithdrawHash)
		if err != nil {
			log.Error("processWithdrawRequest read applied withdraw fee rate; failing closed",
				"txHash", txHash, "err", err)
			return err
		}
		if ok && int64(req.feeRate) < int64(applied) {
			log.Debug("processWithdrawRequest skip: a higher-fee replacement is already applied",
				"txHash", txHash,
				"originalFeeRate", req.feeRate, "appliedFeeRate", applied)
			return nil
		}
	}
	// Never build a second payout while a signed payout for this burn may already be live
	// on the bitcoin network. A stale wallet UTXO view after a restart used to rebuild the
	// payout; the duplicate could only be rejected as an orphan because its inputs were
	// already spent by the original payout. The persisted replay record (written after a
	// successful broadcast) and the broadcasted state are the two traces that survive a
	// restart. Rebroadcasting the exact original bytes is owned by the replay path.
	// Explicit fee replacements (req.bump != nil) are the RBF path and stay allowed.
	if req.bump == nil {
		alreadySigned, err := n.hasUnconfirmedSignedPayout(req.chain33WithdrawHash, state)
		if err != nil {
			// Fail closed: without a trustworthy answer, do not risk a second payout.
			log.Error("processWithdrawRequest check existing signed payout", "txHash", txHash, "err", err)
			return err
		}
		if alreadySigned {
			log.Debug("processWithdrawRequest skip: a signed payout is already broadcast and unconfirmed",
				"txHash", txHash)
			return nil
		}
	}
	// Only build/sign/broadcast after the main-chain rgbx executor fork is active. Returns the
	// waiting sentinel before any wallet input reservation or signing round; nothing is released.
	if err := n.requireMainChainForkActiveForExec(rtypes.RgbxX); err != nil {
		return err
	}
	// Audit: record the locked native-BTC withdrawal as soon as the request is accepted and
	// before build/validation (matching RGB20 semantics), so a later build failure still leaves
	// the ledger pending withdrawal visible to reconcile. Available fields are deterministic:
	// the miner fee is unknown until inputs are selected (fee=0, expected_payout=amount).
	eventFeeRate := int64(req.feeRate)
	if req.bump != nil && req.bump.effectiveFeeRate > 0 {
		eventFeeRate = int64(req.bump.effectiveFeeRate)
	}
	if n.markWithdrawEventOnce(req.chain33WithdrawHash, "locked") {
		n.recordNativeWithdrawEvent("withdraw.locked", txHash,
			nativeWithdrawLockedEventPayload(req, eventFeeRate))
	}

	tx, inputAmounts, lockedUTXOs, err := n.bw.buildWithdrawTx(req)
	if err != nil {
		log.Error("processWithdrawRequest buildWithdrawTx", "txHash", txHash, "err", err)
		return err
	}
	defer func() {
		if r := recover(); r != nil {
			log.Error("processWithdrawRequest panic", "err", err, "panic err", r)
			err = fmt.Errorf("processWithdrawRequest panic: %v", r)
		}
		if err != nil {
			n.bw.releaseUTXOsExcept(lockedUTXOs, req.stickyUTXO)
		}
	}()

	if len(lockedUTXOs) == 0 {
		return fmt.Errorf("no locked UTXOs")
	}
	lastUTXO := lockedUTXOs[len(lockedUTXOs)-1]
	expectedHash := n.getExpectedWithdrawHash(lastUTXO.OutPoint.String())
	if len(expectedHash) > 0 && !bytes.Equal(expectedHash, req.chain33WithdrawHash) {
		log.Error("processWithdrawRequest sticky input mismatch", "expected", hex.EncodeToString(expectedHash),
			"actual", txHash, "stickyOutPoint", lastUTXO.OutPoint.String())
		return fmt.Errorf("invalid sticky input")
	}

	// 提现交易构建后，则和最后一个utxo强绑定，后续不能更改
	if req.stickyUTXO == nil {
		if err = n.setWithdrawStickyUTXO(req.chain33WithdrawHash, lastUTXO); err != nil {
			log.Error("processWithdrawRequest setWithdrawStickyUTXO", "txHash", txHash, "stickyUTXO", lastUTXO.OutPoint.String(), "err", err)
			return err
		}
		req.stickyUTXO = lastUTXO
	}
	// 主节点也进行验证，保证各节点执行相同的逻辑
	err = n.tss.validateWithdrawTx(tx, inputAmounts, req)
	if err != nil {
		log.Error("processSignBtcTx validateWithdrawTx", "txHash", txHash, "err", err)
		return err
	}
	assetSymbol := req.assetSymbol
	if assetSymbol == "" {
		assetSymbol = rtypes.BTCSymbol
	}
	replayMeta := &signedWithdrawReplayMeta{
		Kind:         signedWithdrawKindNative,
		AssetSymbol:  assetSymbol,
		Amount:       int64(req.amount),
		FeeRate:      eventFeeRate,
		InputAmounts: append([]int64(nil), inputAmounts...),
	}
	signOpts := &tssSignOptions{generation: req.generation}
	if req.bump != nil {
		if req.bump.prevSignedTx == nil || len(req.bump.requestTxHash) == 0 {
			return fmt.Errorf("withdraw replacement is missing the previous signed tx or bump request")
		}
		if len(req.bump.prevInputAmounts) != len(req.bump.prevSignedTx.TxIn) {
			return fmt.Errorf("withdraw replacement previous input amounts mismatch: tx=%d amounts=%d",
				len(req.bump.prevSignedTx.TxIn), len(req.bump.prevInputAmounts))
		}
		var prevBuf bytes.Buffer
		prevBuf.Grow(req.bump.prevSignedTx.SerializeSize())
		if err = req.bump.prevSignedTx.Serialize(&prevBuf); err != nil {
			return fmt.Errorf("serialize previous signed withdraw tx: %w", err)
		}
		signOpts.prevBtcTxData = prevBuf.Bytes()
		signOpts.prevInputAmounts = req.bump.prevInputAmounts
		signOpts.bumpRequestTxHash = req.bump.requestTxHash
	}
	btcTxHash := tx.TxHash().String()
	if err = n.tss.processSignBtcTx(tx, transactionTypeWithdraw, inputAmounts, req.chain33WithdrawHash, signOpts); err != nil {
		log.Error("processWithdrawRequest processSignBtcTx", "txHash", txHash, "btcTxid", btcTxHash, "err", err)
		return err
	}
	// Signing succeeded: persist the fact before the signature can leave this node. If the write
	// fails, the signed transaction is not broadcast and the caller retries (fail-closed).
	if err = n.recordSignedPayment(req.chain33WithdrawHash); err != nil {
		log.Error("processWithdrawRequest recordSignedPayment, refuse to broadcast",
			"txHash", txHash, "btcTxid", btcTxHash, "err", err)
		return err
	}

	pending := &btcPendingTx{
		tx:                    tx,
		submitTime:            types.Now(),
		confirmations:         0,
		blockHeight:           -1,
		txHash:                tx.TxHash(),
		txType:                transactionTypeWithdraw,
		withdrawAddress:       req.toAddress,
		chain33WithdrawTxHash: req.chain33WithdrawHash,
	}
	if req.bump != nil {
		// Replacement: persist the new version BEFORE broadcasting so the periodic replay can
		// never push the superseded (lower-fee) transaction. A failed broadcast is not fatal:
		// the persisted record is replayed on the next tick, so the request is considered applied.
		if err = n.replaceSignedWithdrawTx(req.chain33WithdrawHash, tx,
			req.bump.effectiveFeeRate, req.bump.appliedFeeRate, replayMeta); err != nil {
			log.Error("processWithdrawRequest replaceSignedWithdrawTx, refuse to broadcast",
				"txHash", txHash, "btcTxid", btcTxHash, "err", err)
			return err
		}
		if berr := n.bw.broadcastTransaction(tx, btcTxHash); berr != nil {
			log.Warn("processWithdrawRequest replacement broadcast failed; the signed replacement "+
				"is persisted and will be replayed", "txHash", txHash, "btcTxid", btcTxHash, "err", berr)
		} else {
			n.recordNativeWithdrawBroadcast(req, tx, inputAmounts, eventFeeRate, txHash, btcTxHash)
		}
		n.bw.replacePendingTx(pending)
	} else {
		if err = n.bw.broadcastSignedWithdrawTx(tx, btcTxHash, req.chain33WithdrawHash, replayMeta); err != nil {
			log.Error("processWithdrawRequest broadcastTransaction", "txHash", txHash, "btcTxid", btcTxHash, "err", err)
			return err
		}
		n.recordNativeWithdrawBroadcast(req, tx, inputAmounts, eventFeeRate, txHash, btcTxHash)
		n.bw.addPendingTx(pending)
	}

	// Remember the input amounts of the version that is now live, so a later fee bump can prove
	// to the other signers that the replacement spends the same inputs and pays a strictly higher
	// absolute fee. A failure is not fatal for this tx; it only disables future bumps.
	if err = n.saveSignedWithdrawInputAmounts(req.chain33WithdrawHash, inputAmounts); err != nil {
		log.Error("processWithdrawRequest saveSignedWithdrawInputAmounts: later fee bumps will be refused",
			"txHash", txHash, "err", err)
	}

	if setStateErr := n.setWithdrawState(req.chain33WithdrawHash, withdrawStatusSent); setStateErr != nil {
		log.Error("processWithdrawRequest setWithdrawState", "txHash", txHash, "btcTxid", btcTxHash, "err", setStateErr)
		return setStateErr
	}
	log.Debug("processWithdrawRequest success", "withdrawTxHash", txHash, "btcTxid", btcTxHash,
		"replacement", req.bump != nil)
	return nil
}

// nativeWithdrawEventPayload builds the audit payload shared by the native-BTC
// withdraw.locked / withdraw.broadcast events, with the same keys the RGB20 path records.
// Native BTC withdrawals have no asset-level fee; the user pays the BTC miner fee out of the
// payout (receiverPaysFee), so fee is the transaction fee and expected_payout is the amount
// actually sent to the recipient.
// nativeWithdrawLockedEventPayload builds the withdraw.locked payload before the payout tx
// exists. Only request-known fields are filled deterministically; the miner fee is not known
// until inputs are selected, so fee=0 and expected_payout=amount.
func nativeWithdrawLockedEventPayload(req *withdrawRequest, feeRate int64) map[string]any {
	amount := int64(req.amount)
	symbol := req.assetSymbol
	if symbol == "" {
		symbol = rtypes.BTCSymbol
	}
	return map[string]any{
		"chain33_tx_hash": hex.EncodeToString(req.chain33WithdrawHash),
		"asset_symbol":    symbol,
		"amount":          amount,
		"fee":             int64(0),
		"expected_payout": amount,
		"fee_rate":        feeRate,
	}
}

func nativeWithdrawEventPayload(req *withdrawRequest, tx *wire.MsgTx, inputAmounts []int64,
	feeRate int64) map[string]any {

	var totalIn int64
	for _, v := range inputAmounts {
		totalIn += v
	}
	var totalOut int64
	for _, out := range tx.TxOut {
		totalOut += out.Value
	}
	fee := totalIn - totalOut
	if fee < 0 {
		fee = 0
	}
	amount := int64(req.amount)
	expectedPayout := amount - fee
	if expectedPayout < 0 {
		expectedPayout = 0
	}
	symbol := req.assetSymbol
	if symbol == "" {
		symbol = rtypes.BTCSymbol
	}
	return map[string]any{
		"chain33_tx_hash": hex.EncodeToString(req.chain33WithdrawHash),
		"asset_symbol":    symbol,
		"amount":          amount,
		"fee":             fee,
		"expected_payout": expectedPayout,
		"fee_rate":        feeRate,
	}
}

func (n *neutrinoClient) recordNativeWithdrawBroadcast(req *withdrawRequest, tx *wire.MsgTx,
	inputAmounts []int64, feeRate int64, txHash, btcTxHash string) {

	if !n.markWithdrawEventOnce(req.chain33WithdrawHash, "broadcast:"+btcTxHash) {
		return
	}
	payload := nativeWithdrawEventPayload(req, tx, inputAmounts, feeRate)
	payload["btc_txid"] = btcTxHash
	n.recordNativeWithdrawEvent("withdraw.broadcast", txHash, payload)
}

// recordNativeWithdrawEvent dispatches an audit event when the rgb20 adapter (event recorder)
// is configured; without it this is a no-op so BTC-only tests/nodes do not panic.
func (n *neutrinoClient) recordNativeWithdrawEvent(kind, key string, payload map[string]any) {
	if n == nil || n.rgb20 == nil {
		return
	}
	n.rgb20.RecordEvent(kind, key, payload)
}

// recordReplayNativeWithdrawBroadcast records the idempotent withdraw.broadcast event for a
// persisted signed withdrawal replayed after restart (success or already-known). Only native
// BTC withdrawals emit it: RGB20 signed withdrawals share the replay store and already emit
// their own withdraw.broadcast event from the adapter. Payload facts come from the persisted
// replay metadata (original amount, input amounts, fee rate) so the payload matches the
// first-run/broadcast payload (fee = totalIn-totalOut, expected_payout = actual recipient
// payout = amount - fee, fee_rate = applied rate). Legacy records without metadata are skipped.
func (b *btcWallet) recordReplayNativeWithdrawBroadcast(burnTxHash []byte, tx *wire.MsgTx, btcTxid string) {
	if b == nil || b.client == nil || tx == nil {
		return
	}
	meta, err := b.client.loadSignedWithdrawReplayMeta(burnTxHash)
	if err != nil {
		log.Warn("recordReplayNativeWithdrawBroadcast read metadata failed; skip audit event",
			"burnTxHash", hex.EncodeToString(burnTxHash), "btcTxid", btcTxid, "err", err)
		return
	}
	if meta == nil || meta.Kind != signedWithdrawKindNative {
		return
	}
	assetSymbol := meta.AssetSymbol
	if assetSymbol == "" {
		assetSymbol = rtypes.BTCSymbol
	}
	inputAmounts := meta.InputAmounts
	req := &withdrawRequest{
		chain33WithdrawHash: burnTxHash,
		assetSymbol:         assetSymbol,
		amount:              btcutil.Amount(meta.Amount),
		feeRate:             btcutil.Amount(meta.FeeRate),
	}
	if !b.client.markWithdrawEventOnce(burnTxHash, "broadcast:"+btcTxid) {
		return
	}
	payload := nativeWithdrawEventPayload(req, tx, inputAmounts, meta.FeeRate)
	payload["btc_txid"] = btcTxid
	b.client.recordNativeWithdrawEvent("withdraw.broadcast", hex.EncodeToString(burnTxHash), payload)
}

// withdrawEventMarkerBucket stores best-effort per-withdrawal audit-event markers so retries
// do not duplicate withdraw.locked / withdraw.broadcast events.
var withdrawEventMarkerBucket = []byte("rgbx-withdraw-event-marker")

// markWithdrawEventOnce returns true when tag was not recorded yet for this withdrawal and
// records it now. Without a local DB it returns true (audit event is emitted, not dropped).
func (n *neutrinoClient) markWithdrawEventOnce(chain33TxHash []byte, tag string) bool {
	if n == nil || n.neutrinoCfg.Database == nil {
		return true
	}
	key := []byte(hex.EncodeToString(chain33TxHash) + ":" + tag)
	seen := false
	err := walletdb.Update(n.neutrinoCfg.Database, func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket(withdrawEventMarkerBucket)
		if err != nil {
			return err
		}
		if bucket.Get(key) != nil {
			seen = true
			return nil
		}
		return bucket.Put(key, []byte("1"))
	})
	if err != nil {
		log.Error("markWithdrawEventOnce failed; emitting event anyway",
			"txHash", hex.EncodeToString(chain33TxHash), "tag", tag, "err", err)
		return true
	}
	return !seen
}

type confirmWithdraw struct {
	btcPending          *btcPendingTx
	pendingTxBlockIndex *rtypes.TxBlockIndex
	confirmTx           *rtypes.ConfirmTx
}

var (
	withdrawStateBucket     = []byte("rgbx-withdraw-state")
	withdrawStatusSent      = []byte("broadcasted")
	withdrawStatusConfirmed = []byte("confirmed")
	// withdrawStatusUnrecoverable 该提现重试永远不可能成功（如侧车已无 pending 指向的资产）。
	// 保留用于读取旧版本落盘的状态；新路径不再写入它，而是改走解锁（见 unlock.go）。
	withdrawStatusUnrecoverable = []byte("unrecoverable")
	withdrawStickyUTXOBucket    = []byte("rgbx-withdraw-sticky-utxo")

	depositStateBucket     = []byte("rgbx-deposit-state")
	depositStatusProcessed = []byte("processed")
	// depositStatusRejected 链上执行器对该充值证明给出了确定性拒绝（充值脚本多代歧义、已退役、
	// 未激活、未登记、登记不符、金额/地址/脚本非法等）。重试同一 payload 永远不会成功，
	// 保留终态是为了重启/重放时直接跳过这笔 claim，不再重复提交。
	depositStatusRejected = []byte("rejected")
)

func (n *neutrinoClient) getWithdrawState(chain33TxHash []byte) []byte {
	if n == nil || n.neutrinoCfg.Database == nil {
		return nil
	}
	var data []byte
	err := walletdb.View(n.neutrinoCfg.Database, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket(withdrawStateBucket)
		if bucket == nil {
			return walletdb.ErrBucketNotFound
		}
		data = bucket.Get(chain33TxHash)
		return nil
	})
	if err != nil && !errors.Is(err, walletdb.ErrBucketNotFound) {
		log.Error("getWithdrawState", "txHash", hex.EncodeToString(chain33TxHash), "err", err)
	}
	return data
}

func (n *neutrinoClient) setWithdrawState(txHash []byte, status []byte) error {

	return walletdb.Update(n.neutrinoCfg.Database, func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket(withdrawStateBucket)
		if err != nil {
			return err
		}
		return bucket.Put(txHash, status)
	})
}

func encodeOutPoint(op *wire.OutPoint) []byte {
	return []byte(op.String())
}

func decodeOutPoint(data []byte) (*wire.OutPoint, error) {
	return wire.NewOutPointFromString(string(data))
}

func (n *neutrinoClient) getWithdrawStickyUTXO(chain33TxHash []byte) *UTXO {
	var data []byte
	err := walletdb.View(n.neutrinoCfg.Database, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket(withdrawStickyUTXOBucket)
		if bucket == nil {
			return walletdb.ErrBucketNotFound
		}
		data = bucket.Get(chain33TxHash)
		return nil
	})
	if err != nil && !errors.Is(err, walletdb.ErrBucketNotFound) {
		log.Error("getWithdrawStickyUTXO", "txHash", hex.EncodeToString(chain33TxHash), "err", err)
		return nil
	}
	if len(data) == 0 {
		return nil
	}
	u := &rtypes.Utxo{}
	err = types.Decode(data, u)
	if err != nil {
		log.Error("getWithdrawStickyUTXO decode", "txHash", hex.EncodeToString(chain33TxHash), "err", err)
		return nil
	}
	outPoint, err := wire.NewOutPointFromString(u.OutPoint)
	if err != nil {
		log.Error("getWithdrawStickyUTXO NewOutPointFromString", "txHash", hex.EncodeToString(chain33TxHash), "err", err)
		return nil
	}
	return &UTXO{
		OutPoint: *outPoint,
		Amount:   btcutil.Amount(u.Amount),
		PkScript: u.PkScript,
	}
}

func (n *neutrinoClient) getExpectedWithdrawHash(outPoint string) []byte {
	var data []byte
	err := walletdb.View(n.neutrinoCfg.Database, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket(withdrawStickyUTXOBucket)
		if bucket == nil {
			return walletdb.ErrBucketNotFound
		}
		data = bucket.Get([]byte(outPoint))
		return nil
	})
	if err != nil && !errors.Is(err, walletdb.ErrBucketNotFound) {
		log.Error("getExpectedWithdrawHash", "outPoint", outPoint, "err", err)
		return nil
	}
	return data
}

func (n *neutrinoClient) setWithdrawStickyUTXO(chain33TxHash []byte, utxo *UTXO) error {
	u := &rtypes.Utxo{
		OutPoint: utxo.OutPoint.String(),
		Amount:   int64(utxo.Amount),
		PkScript: utxo.PkScript,
	}
	return walletdb.Update(n.neutrinoCfg.Database, func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket(withdrawStickyUTXOBucket)
		if err != nil {
			return err
		}
		err = bucket.Put([]byte(utxo.OutPoint.String()), chain33TxHash)
		if err != nil {
			return err
		}
		return bucket.Put(chain33TxHash, types.Encode(u))
	})
}

func (n *neutrinoClient) clearWithdrawStickyUTXO(chain33TxHash []byte) error {
	return walletdb.Update(n.neutrinoCfg.Database, func(tx walletdb.ReadWriteTx) error {
		bucket := tx.ReadWriteBucket(withdrawStickyUTXOBucket)
		if bucket == nil {
			return nil
		}
		return bucket.Delete(chain33TxHash)
	})
}

// depositStateKey builds the composite processed-state key for one deposit claim:
// (btc txid, depositAddress, amount). The chain dedups deposit proofs by the same triple, so each
// script claim paid by the same BTC transaction is tracked independently — including the same
// user's scripts from different key generations, whose output amounts differ.
func depositStateKey(txHash chainhash.Hash, depositAddress string, amount btcutil.Amount) []byte {
	return []byte(fmt.Sprintf("%s:%s:%d", txHash.String(), depositAddress, int64(amount)))
}

func (n *neutrinoClient) getDepositState(key []byte) []byte {
	var data []byte
	err := walletdb.View(n.neutrinoCfg.Database, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket(depositStateBucket)
		if bucket == nil {
			return walletdb.ErrBucketNotFound
		}
		data = bucket.Get(key)
		return nil
	})
	if err != nil && !errors.Is(err, walletdb.ErrBucketNotFound) {
		log.Error("getDepositState", "key", string(key), "err", err)
	}
	return data
}

func (n *neutrinoClient) setDepositState(key []byte, status []byte) error {
	return walletdb.Update(n.neutrinoCfg.Database, func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket(depositStateBucket)
		if err != nil {
			return err
		}
		return bucket.Put(key, status)
	})
}

func (n *neutrinoClient) getPendingTxBlockIndex(txHash []byte) *rtypes.TxBlockIndex {
	hashStr := hex.EncodeToString(txHash)
	pendingTx := n.rgbx.pendingCache.getTx(hashStr)
	if pendingTx != nil {
		return &rtypes.TxBlockIndex{
			BlockHeight: pendingTx.TxBlockHeight,
			TxIndex:     pendingTx.TxIndex,
		}
	}
	txDetail, err := n.getTxDetail(txHash)
	if err != nil {
		log.Error("getPendingTxBlockIndex getTxDetail", "txHash", hashStr, "err", err)
		return nil
	}
	txBlockIndex := &rtypes.TxBlockIndex{BlockHeight: txDetail.GetHeight(), TxIndex: txDetail.GetIndex()}
	return txBlockIndex
}

// isRgb20Asset 判断资产符号是否为已注册的 RGB20 资产。
//
// 这是**桥侧的分类输入**（本节点作为 guardian 的声明：配置里注册为 RGB20 合约的符号就是 RGB20 类），
// 它只在 CommitDKG 组装载荷时用一次；链上一旦登记，之后所有判定都读链上那份
// （types.IsRgb20CrossChainAsset），不再回头看符号或本节点的配置。
func (n *neutrinoClient) isRgb20Asset(symbol string) bool {
	return n != nil && n.rgb20 != nil && n.rgb20.Registry().IsRegistered(symbol)
}

// processRgb20Withdraw 将 RGB20 提现 pending 交易路由到 rgb20 适配器（Phase 4 接线）。
// 提现全程由 Adapter.Withdraw 内部 mutex 串行；失败返回 error 由调用方加入重试列表。
func (n *neutrinoClient) processRgb20Withdraw(pending *rtypes.PendingTx) error {
	// 费率不在 pending 里（RGB20 提现的链上 feeRate 恒为 0）：由适配器通过
	// Chain33Bridge.Rgb20WithdrawFeeRate 在构建时向桥取一个费率并贯穿签名轮次。
	req := &rgb20.WithdrawRequest{
		Chain33TxHash:    pending.GetTxHash(),
		Amount:           pending.GetAmount(),
		RecipientInvoice: pending.GetTargetAddress(),
		AssetSymbol:      pending.GetAssetSymbol(),
		TxBlockHeight:    pending.GetTxBlockHeight(),
	}
	_, err := n.rgb20.WithdrawFlow(n.ctx, req)
	return err
}

// retryRgb20Withdraw 处理/重试一笔 RGB20 提现，返回"是否应继续重试"。
//
// 不可恢复的失败（pending 指向的资产侧车已不存在，见 rgb20.IsUnrecoverableWithdraw）在这里
// 终止结算重试。如果该 pending 尚未产生任何付款签名，改走 Unlock 把锁定金额退回发起人
// （见 unlock.go）；签名已经产出时只能继续重试结算，绝不解锁。
func (n *neutrinoClient) retryRgb20Withdraw(p *rtypes.PendingTx, logMsg string) bool {
	// Serialize with the manual-abandon acceptance decision: once abandoning is persisted, this
	// path must not resume settlement, and an in-flight settlement must be visible to the acceptor.
	n.paymentMu.Lock()
	defer n.paymentMu.Unlock()
	if !settlementAllowed(n.getWithdrawState(p.GetTxHash())) {
		return false
	}
	// Node-local kill switch / automatic breaker: stop taking on new settlement work. The
	// pending stays on chain and resumes when the operator clears the switch (or restarts after
	// the breaker tripped); confirms of already-broadcast withdrawals are unaffected.
	if reason := n.rgb20.WithdrawalsBlocked(); reason != "" {
		log.Debug("withdrawalProcessor skip rgb20 settlement: locally blocked",
			"txHash", hex.EncodeToString(p.GetTxHash()), "reason", reason)
		return false
	}
	err := n.processRgb20Withdraw(p)
	if err == nil {
		return false
	}
	if IsWaitingForMainChainForkActivation(err) {
		return true
	}
	txHash := hex.EncodeToString(p.GetTxHash())
	if class, unrecoverable := rgb20.IsUnrecoverableWithdraw(err); unrecoverable {
		return n.handleUnrecoverableRgb20Withdraw(p, class, err)
	}
	log.Error(logMsg, "txHash", txHash, "err", err)
	return true
}

// retryWithdrawRequests runs one pass over the native-BTC withdrawal retry queue and
// returns the requests that still need a retry. A request leaves the queue as soon as
// processWithdrawRequest reports success or skips it (settled, abandoning, an already
// broadcast signed payout); only failures stay queued.
func (n *neutrinoClient) retryWithdrawRequests(requests []*withdrawRequest) []*withdrawRequest {
	pending := requests[:0]
	for _, p := range requests {
		// A burn accepted for manual abandonment never goes back to settlement; its
		// unlock retries are driven by abandonWorker (see abandon.go).
		if !settlementAllowed(n.getWithdrawState(p.chain33WithdrawHash)) {
			log.Debug("withdrawalProcessor skip settlement for abandoned withdraw",
				"txHash", hex.EncodeToString(p.chain33WithdrawHash))
			continue
		}
		if err := n.processWithdrawRequest(p); err != nil {
			pending = append(pending, p)
		}
	}
	return pending
}

// withdrawalProcessor 监听chain33主链上比特币提现请求, 构造提现交易到比特币网络，并向chain33主链提交rgbx confirm交易
func (n *neutrinoClient) withdrawalProcessor() {
	// unlock-pending / unlock-submitted burns are retried against chain final state by their
	// own worker: submitting Unlock only reaches the mempool, and pending redelivery cannot be
	// relied on within a process lifetime.
	go n.unlockRetryWorker()
	withdrawalChan := n.bw.GetWithdrawChannel()
	// 根据配置，同时兼容测试和正式环境
	retryTicker := time.NewTicker(time.Second * time.Duration(n.cfg.BtcBlockInterval/15+1))
	defer retryTicker.Stop()
	withdrawReqChan := n.withdrawReqChan
	withdrawReqList := make([]*withdrawRequest, 0, 16)
	rgb20WithdrawRetry := make([]*rtypes.PendingTx, 0, 16)
	confirmRetryList := make([]*confirmWithdraw, 0, 16)

	for {
		select {
		case <-n.ctx.Done():
			return
		case <-retryTicker.C:
			withdrawReqList = n.retryWithdrawRequests(withdrawReqList)
			tempRgb20 := rgb20WithdrawRetry
			rgb20WithdrawRetry = rgb20WithdrawRetry[:0]
			for _, p := range tempRgb20 {
				if !settlementAllowed(n.getWithdrawState(p.GetTxHash())) {
					log.Debug("withdrawalProcessor skip rgb20 settlement for abandoned withdraw",
						"txHash", hex.EncodeToString(p.GetTxHash()))
					continue
				}
				if n.retryRgb20Withdraw(p, "withdrawalProcessor rgb20 retry") {
					rgb20WithdrawRetry = append(rgb20WithdrawRetry, p)
				}
			}
			tempConfirms := confirmRetryList
			confirmRetryList = confirmRetryList[:0]
			for _, p := range tempConfirms {
				if !n.processWithdrawConfirm(p) {
					confirmRetryList = append(confirmRetryList, p)
				}
			}
		case pendingBtc := <-withdrawalChan: // 向chain33主链提交确认提现交易
			confirm := &confirmWithdraw{
				btcPending: pendingBtc,
			}
			if !n.processWithdrawConfirm(confirm) {
				confirmRetryList = append(confirmRetryList, confirm)
			}

		case pending := <-withdrawReqChan: // 向btc链提交提现交易
			state := n.getWithdrawState(pending.GetTxHash())
			if len(state) > 0 && bytes.Equal(state, withdrawStatusConfirmed) {
				log.Debug("withdrawalProcessor hasWithdrawState", "txHash", hex.EncodeToString(pending.GetTxHash()), "state", string(state))
				continue
			}
			// 已解锁在链上 released：终态退回，绝不再走结算（否则会为新构建签一笔收不回来的付款）。
			if bytes.Equal(state, withdrawStatusReleased) {
				log.Debug("withdrawalProcessor skip released withdraw", "txHash", hex.EncodeToString(pending.GetTxHash()), "state", string(state))
				continue
			}
			// 已判定不可恢复的提现（旧版本落盘的 withdrawStatusUnrecoverable）：链上 pending
			// 因为当时不做自动退款而仍然存在，pullPendingTx 每次全量重扫（StartHeight 恒为 0）
			// 都会重新投递它，这里按落盘状态短路，避免每轮重扫都重试一次、无限刷屏。
			if bytes.Equal(state, withdrawStatusUnrecoverable) {
				log.Debug("withdrawalProcessor skip unrecoverable withdraw", "txHash", hex.EncodeToString(pending.GetTxHash()))
				continue
			}
			// 已请求解锁、尚未提交成功：每轮重扫补一次（签名/提交失败不在本地判终态）。
			if bytes.Equal(state, withdrawStatusUnlockPending) {
				// 链上可能已经 released（本地状态没跟上）：先看终态，避免对已终态 burn 重复签名提交。
				if terminal, finalErr := n.getWithdrawFinalState(pending.GetTxHash()); finalErr == nil {
					switch terminal {
					case withdrawFinalReleased:
						// 释放由 releaseWorker 周期对账执行（不在这里同步调侧车 RPC，避免拖住主循环）。
						log.Debug("withdrawalProcessor withdraw already released, skip unlock",
							"txHash", hex.EncodeToString(pending.GetTxHash()))
						continue
					case withdrawFinalSettled:
						if n.rgb20 != nil {
							_ = n.rgb20.ClearWithdrawPsbt(pending.GetTxHash())
						}
						continue
					}
				}
				log.Debug("withdrawalProcessor retry unlock", "txHash", hex.EncodeToString(pending.GetTxHash()))
				if err := n.tryUnlockWithdraw(pending); err != nil {
					if IsWaitingForMainChainForkActivation(err) {
						log.Debug("withdrawalProcessor waiting for main-chain fork activation before retrying unlock",
							"txHash", hex.EncodeToString(pending.GetTxHash()))
					} else {
						log.Error("withdrawalProcessor retry unlock", "txHash", hex.EncodeToString(pending.GetTxHash()), "err", err)
					}
				}
				continue
			}
			// 已提交（或链上已有终态）：终态以链上为准，本地只停止重复签名/提交。
			if bytes.Equal(state, withdrawStatusUnlockSubmitted) {
				log.Debug("withdrawalProcessor skip submitted unlock", "txHash", hex.EncodeToString(pending.GetTxHash()))
				continue
			}
			// 已受理手工放弃：停止一切结算重试。解锁重试由 abandonWorker 驱动（见 abandon.go）：
			// pending 拉取游标只前进，不能指望这里周期性再收到同一笔。
			if isAbandoningState(state) {
				log.Debug("withdrawalProcessor skip settlement for abandoned withdraw",
					"txHash", hex.EncodeToString(pending.GetTxHash()), "state", string(state))
				continue
			}
			// RGB20 提现：路由到 rgb20 适配器（invoice→BuildWithdrawal→TSS signPsbt→Finalize→广播→txid↔pending）。
			if n.isRgb20Asset(pending.GetAssetSymbol()) {
				log.Debug("withdrawalProcessor rgb20 withdraw", "txHash", hex.EncodeToString(pending.GetTxHash()),
					"assetSymbol", pending.GetAssetSymbol())
				if n.retryRgb20Withdraw(pending, "withdrawalProcessor rgb20 withdraw") {
					rgb20WithdrawRetry = append(rgb20WithdrawRetry, pending)
				}
				continue
			}
			req := pending2WithdrawRequest(pending)
			req.stickyUTXO = n.getWithdrawStickyUTXO(pending.GetTxHash())
			// 状态非空时，存在stickyUTXO才允许重试
			if len(state) > 0 && req.stickyUTXO == nil {
				log.Debug("withdrawalProcessor hasWithdrawState but no stickyUTXO", "txHash", hex.EncodeToString(pending.GetTxHash()), "state", string(state))
				continue
			}
			if err := n.processWithdrawRequest(req); err != nil {
				withdrawReqList = append(withdrawReqList, req)
			}
		}
	}
}

func (n *neutrinoClient) commitWithdrawConfirm(confirm *rtypes.ConfirmTx, confirmHash string) (string, error) {

	txHash, err := n.submitMainChainTx(rtypes.RgbxX, rtypes.NameConfirmAction, confirm)
	if err != nil && !strings.Contains(err.Error(), "already confirmed") {
		return "", err
	}
	n.rgbx.pendingCache.removeTx(confirmHash)
	if err := n.setWithdrawState(confirm.TxHash, withdrawStatusConfirmed); err != nil {
		log.Error("commitWithdrawConfirm setWithdrawState", "txHash", txHash,
			"confirmHash", confirmHash, "err", err)
	}
	return txHash, nil
}

func (n *neutrinoClient) buildWithdrawConfirm(btcPending *btcPendingTx, pendingTxBlockIndex *rtypes.TxBlockIndex) *rtypes.ConfirmTx {
	if pendingTxBlockIndex == nil {
		return nil
	}
	proof, err := n.bw.buildTxExistenceProofWithCoinbase(btcPending)
	if err != nil {
		log.Error("buildWithdrawConfirmPayload buildTxExistenceProof", "btcTxHash", btcPending.txHash.String(),
			"chain33WithdrawTxHash", hex.EncodeToString(btcPending.chain33WithdrawTxHash), "err", err)
		return nil
	}
	spv := proof.spv
	buf := bytes.NewBuffer(make([]byte, 0, btcPending.tx.SerializeSizeStripped()))
	if err = btcPending.tx.SerializeNoWitness(buf); err != nil {
		log.Error("buildWithdrawConfirmPayload SerializeNoWitness", "btcTxHash", btcPending.txHash.String(),
			"chain33WithdrawTxHash", hex.EncodeToString(btcPending.chain33WithdrawTxHash), "err", err)
		return nil
	}
	minPendingHeight := n.rgbx.pendingCache.getMinPendingHeight()
	confirm := &rtypes.ConfirmTx{
		ActionType:           rtypes.TyWithdrawAsset,
		ConfirmedBlockHeight: minPendingHeight - 1,
		TxBlockHeight:        pendingTxBlockIndex.GetBlockHeight(),
		TxIndex:              pendingTxBlockIndex.GetTxIndex(),
		TxHash:               btcPending.chain33WithdrawTxHash,
		BtcTxProof: &rtypes.BtcTxProof{
			TxData:              buf.Bytes(),
			BlockHash:           btcPending.blockHash.String(),
			BlockHeight:         uint64(btcPending.blockHeight),
			TxIndex:             spv.GetTxIndex(),
			MerkleProof:         spv.GetBranchProof(),
			CoinbaseTxData:      proof.coinbaseTxData,
			CoinbaseMerkleProof: proof.coinbaseMerkleProof,
		},
	}
	if err := n.attachRgb20ConsignmentHash(confirm, btcPending); err != nil {
		log.Error("buildWithdrawConfirm attach rgb20 consignment hash, retry later",
			"btcTxHash", btcPending.txHash.String(),
			"chain33WithdrawTxHash", hex.EncodeToString(btcPending.chain33WithdrawTxHash), "err", err)
		return nil
	}
	return confirm
}

func (n *neutrinoClient) processWithdrawConfirm(confirm *confirmWithdraw) bool {

	// 已知 RGB20 提现交易但缺 chain33 关联（txid↔pending 映射缺失）→ 直接丢弃，
	// 避免 getPendingTxBlockIndex("") 对空 hash 反复查询造成死循环（HR-2）。
	if confirm.btcPending != nil && n.rgb20 != nil &&
		n.rgb20.IsKnownRgbTxid(confirm.btcPending.txHash.String()) &&
		len(confirm.btcPending.chain33WithdrawTxHash) == 0 {
		log.Error("processWithdrawConfirm rgb20 withdraw missing chain33 mapping",
			"btcTxid", confirm.btcPending.txHash.String())
		n.bw.removePendingTx(pendingKeyOf(confirm.btcPending))
		return true
	}

	// Wait for the main-chain rgbx executor fork before querying pending/confirm data or
	// building a Confirm tx; keep the confirm queued for retry.
	if err := n.requireMainChainForkActiveForExec(rtypes.RgbxX); err != nil {
		return false
	}

	if confirm.pendingTxBlockIndex == nil {
		confirm.pendingTxBlockIndex = n.getPendingTxBlockIndex(confirm.btcPending.chain33WithdrawTxHash)
	}

	if confirm.confirmTx == nil {
		confirm.confirmTx = n.buildWithdrawConfirm(confirm.btcPending, confirm.pendingTxBlockIndex)
	}
	if confirm.confirmTx == nil {
		return false
	}
	confirmHash := hex.EncodeToString(confirm.confirmTx.TxHash)
	if state := n.getWithdrawState(confirm.confirmTx.GetTxHash()); bytes.Equal(state, withdrawStatusConfirmed) {
		n.rgbx.pendingCache.removeTx(confirmHash)
		n.bw.removePendingTx(pendingKeyOf(confirm.btcPending))
		if err := n.clearWithdrawStickyUTXO(confirm.confirmTx.GetTxHash()); err != nil {
			log.Error("processWithdrawConfirm clearWithdrawFirstInput", "confirmHash", confirmHash, "err", err)
		}
		n.dropSignedWithdrawTx(confirm.confirmTx.GetTxHash())
		log.Debug("processWithdrawConfirm already confirmed local state", "confirmHash", confirmHash)
		return true
	}

	// M1: RGB20 withdrawal confirms require a TSS threshold group signature over
	// (burnTxHash, btcTxid, consignmentHash). Never submit an unsigned RGB20 confirm; BTC-class
	// withdrawals pass through unchanged with an empty thresholdSig.
	if err := n.ensureWithdrawConfirmSigned(confirm.confirmTx); err != nil {
		if errors.Is(err, errWithdrawConfirmSignCooldown) {
			log.Debug("processWithdrawConfirm waiting before next rgb20 confirm signing attempt",
				"confirmHash", confirmHash)
		} else if IsWaitingForMainChainForkActivation(err) {
			log.Debug("processWithdrawConfirm waiting for main-chain fork activation, retry later",
				"confirmHash", confirmHash)
		} else {
			log.Error("processWithdrawConfirm sign rgb20 confirm failed, retry later",
				"confirmHash", confirmHash, "err", err)
		}
		return false
	}

	txHash, err := n.commitWithdrawConfirm(confirm.confirmTx, confirmHash)
	if err != nil {
		if IsWaitingForMainChainForkActivation(err) {
			log.Debug("processWithdrawConfirm waiting for main-chain fork activation, retry later",
				"confirmHash", confirmHash)
		} else {
			log.Error("processWithdrawConfirm commitWithdrawConfirm", "txHash", txHash, "confirmHash", confirmHash, "err", err)
		}
		return false
	}
	n.bw.removePendingTx(pendingKeyOf(confirm.btcPending))
	if err := n.clearWithdrawStickyUTXO(confirm.confirmTx.GetTxHash()); err != nil {
		log.Error("processWithdrawConfirm clearWithdrawFirstInput", "confirmHash", confirmHash, "err", err)
	}
	n.dropSignedWithdrawTx(confirm.confirmTx.GetTxHash())
	log.Debug("processWithdrawConfirm success", "txHash", txHash,
		"btcTxHash", confirm.btcPending.txHash.String(), "confirmHash", confirmHash)
	n.rgb20.RecordEvent("withdraw.settled", confirmHash, map[string]any{
		"chain33_tx_hash": confirmHash,
		"btc_txid":        confirm.btcPending.txHash.String(),
		"confirm_tx_hash": txHash,
	})
	return true

}

// buildNativeConfirmBtcTxProof 构造原生资产 Confirm 交易的 BTC Merkle 证明
func (n *neutrinoClient) buildNativeConfirmBtcTxProof(spendingTx *wire.MsgTx, blockHash chainhash.Hash, blockHeight uint32) (*rtypes.BtcTxProof, error) {
	// 创建 btcPendingTx 包装，复用 buildTxExistenceProof
	pending := &btcPendingTx{
		tx:          spendingTx,
		blockHash:   blockHash,
		blockHeight: int32(blockHeight),
		txHash:      spendingTx.TxHash(),
	}
	proof, err := n.bw.buildTxExistenceProofWithCoinbase(pending)
	if err != nil {
		return nil, err
	}
	spv := proof.spv
	// 序列化交易 txData
	buf := bytes.NewBuffer(make([]byte, 0, spendingTx.SerializeSizeStripped()))
	if err = spendingTx.SerializeNoWitness(buf); err != nil {
		return nil, err
	}
	return &rtypes.BtcTxProof{
		TxData:              buf.Bytes(),
		BlockHash:           blockHash.String(),
		BlockHeight:         uint64(blockHeight),
		TxIndex:             spv.GetTxIndex(),
		MerkleProof:         spv.GetBranchProof(),
		CoinbaseTxData:      proof.coinbaseTxData,
		CoinbaseMerkleProof: proof.coinbaseMerkleProof,
	}, nil
}
