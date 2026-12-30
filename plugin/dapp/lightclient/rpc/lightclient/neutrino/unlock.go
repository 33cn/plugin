package neutrino

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcwallet/walletdb"
)

// transactionTypeRgbxUnlock 放弃提现（Unlock）的 TSS 签名通知类型。
//
// Payload 是协调者声明的 unlockSignPayload（被签内容的声称值）；签名节点不接受这些声称值，
// 而是按 burnTxHash 从链上重新读出 pending 与 Withdraw payload（真值），逐项比对后才签
// 自己派生的 UnlockAsset。与提现 PSBT 签名一样，通知类型本身就是路由：没有"Payload 为空就
// 跳过核对"的旁路。
const transactionTypeRgbxUnlock = "rgbx-unlock"

// unlockSignPayload 协调者下发给签名节点的"被签内容"声称值。
//
// 它不参与签名：双方各自用链上事实重建 UnlockAsset，再对 rtypes.UnlockSignDigest 签名。
// 带上它只是为了让"协调者声称什么"与"链上说什么"的偏离成为一个可判定的拒绝理由。
type unlockSignPayload struct {
	BurnTxHash  string `json:"burnTxHash"` // hex
	AssetSymbol string `json:"assetSymbol"`
	Amount      int64  `json:"amount"`
	Owner       string `json:"owner"`
}

// withdrawStatusUnlockPending 该提现已被判定为永久失败、且尚未产生付款签名，桥已请求放弃
// 提现（Unlock）。它不是终态：链上的 settled/released 键才是权威，提交成功前按调度周期重试。
var withdrawStatusUnlockPending = []byte("unlock-pending")

// withdrawStatusUnlockSubmitted 本地已把 Unlock 提交到主链（或链上已有终态）。仅用于停止
// 本地重复签名/提交，**不是**终态标记；终态只能由链上键判定。
var withdrawStatusUnlockSubmitted = []byte("unlock-submitted")

// withdrawHasPaymentSignature 报告该 pending 是否已经产生过付款签名/广播。
//
// 判据只用现有状态键：
//   - withdrawStatusSent 在签名并广播成功之后写入（BTC 侧 processWithdrawRequest、RGB20 侧
//     BroadcastTx）；
//   - withdrawStatusConfirmed 在链上结算确认之后写入。
//
// 两者任一存在 ⇒ 签名已经产出：此时绝不解锁（否则签名交易一旦落地就是双付），只能继续重试
// 结算。注意反向不成立（签名成功但广播失败时还没有状态），这个窗口由新增的
// signed-payment 持久记录补齐；判定时用 paymentSignatureMayExist 把两条证据合起来看。
func withdrawHasPaymentSignature(state []byte) bool {
	return bytes.Equal(state, withdrawStatusSent) || bytes.Equal(state, withdrawStatusConfirmed)
}

// unlockEligible 是"这笔提现可以走 Unlock"的完整判定：失败被明确判为永久（unrecoverable）
// 且尚未产生付款签名。永久判定由调用方从 rgb20.IsUnrecoverableWithdraw 得到——不用超时。
//
// signedRecord 是新增的持久签名记录：它覆盖"签名成功但广播失败"的窗口（此时旧状态还是空）。
func unlockEligible(unrecoverable bool, state []byte, signedRecord bool) bool {
	return unrecoverable && !paymentSignatureMayExist(signedRecord, state)
}

// handleUnrecoverableRgb20Withdraw 处理"重试永远不可能成功"的 RGB20 提现：在未产生付款签名
// 的前提下改为放弃提现（Unlock），把锁定金额退回发起人。返回"是否继续重试结算"。
//
// 已经产生付款签名时返回 true：按契约，签名已产出只能继续重试结算，绝不解锁。
func (n *neutrinoClient) handleUnrecoverableRgb20Withdraw(p *rtypes.PendingTx, class string, cause error) bool {
	txHash := hex.EncodeToString(p.GetTxHash())
	state := n.getWithdrawState(p.GetTxHash())
	if !unlockEligible(true, state, n.hasSignedPayment(p.GetTxHash())) {
		log.Error("withdrawalProcessor rgb20 withdraw UNRECOVERABLE but payment signature already produced, refuse to unlock",
			"txHash", txHash, "assetSymbol", p.GetAssetSymbol(), "state", string(state),
			"class", class, "err", cause)
		// A signed payment may still land; the only safe path is to keep retrying settlement.
		return true
	}

	// Record the unlock request before doing anything slow, so a restart between here and the
	// submission retries the unlock instead of falling back to the (permanently failing) settle path.
	if err := n.setWithdrawState(p.GetTxHash(), withdrawStatusUnlockPending); err != nil {
		log.Error("withdrawalProcessor setWithdrawState unlock-pending", "txHash", txHash, "err", err)
	}
	log.Error("withdrawalProcessor rgb20 withdraw UNRECOVERABLE, requesting unlock (refund)",
		"txHash", txHash, "assetSymbol", p.GetAssetSymbol(), "class", class, "err", cause)
	if err := n.tryUnlockWithdraw(p); err != nil {
		if IsWaitingForMainChainForkActivation(err) {
			log.Debug("withdrawalProcessor unlock waiting for main-chain fork activation", "txHash", txHash)
		} else {
			log.Error("withdrawalProcessor unlock failed, will retry", "txHash", txHash, "err", err)
		}
	}
	return false
}

// buildUnlockAsset 从链上事实重建被签的 UnlockAsset（协调者用）。
//
// 字段来源：burnTxHash 是 chain33 提现交易哈希；assetSymbol 取 Withdraw payload 的**原始**
// 值（链上 Exec_Unlock 逐字比对，pending 里的符号是 formatSymbol 后的结果，不能替代）；
// amount/owner 取锁定时写入的台账口径（Withdraw 金额 + 交易发起人，与 PendingTx 一致）。
func (n *neutrinoClient) buildUnlockAsset(p *rtypes.PendingTx) (*rtypes.UnlockAsset, error) {
	withdraw, err := n.getRgbxWithdrawAsset(p.GetTxHash())
	if err != nil {
		return nil, fmt.Errorf("read withdraw payload: %w", err)
	}
	return newUnlockAsset(p, withdraw)
}

// newUnlockAsset 纯组装与一致性校验（便于单测）。金额/发起人必须与 Withdraw payload 完全一致：
// 任何不一致都说明"这笔 pending 描述的不是这条 Withdraw"，fail-closed。
func newUnlockAsset(p *rtypes.PendingTx, withdraw *rtypes.WithdrawAsset) (*rtypes.UnlockAsset, error) {
	if p == nil || withdraw == nil {
		return nil, fmt.Errorf("nil pending or withdraw payload")
	}
	if len(p.GetTxHash()) == 0 {
		return nil, fmt.Errorf("empty burn tx hash")
	}
	if p.GetActionType() != rtypes.TyWithdrawAsset {
		return nil, fmt.Errorf("pending action type %d is not a withdraw", p.GetActionType())
	}
	if p.GetConfirmed() {
		return nil, fmt.Errorf("withdraw %s already confirmed", hex.EncodeToString(p.GetTxHash()))
	}
	if withdraw.GetAssetSymbol() == "" {
		return nil, fmt.Errorf("withdraw %s has empty asset symbol", hex.EncodeToString(p.GetTxHash()))
	}
	if withdraw.GetAmount() != p.GetAmount() {
		return nil, fmt.Errorf("withdraw %s amount mismatch: payload=%d pending=%d",
			hex.EncodeToString(p.GetTxHash()), withdraw.GetAmount(), p.GetAmount())
	}
	if p.GetFromAddress() == "" {
		return nil, fmt.Errorf("withdraw %s has empty owner", hex.EncodeToString(p.GetTxHash()))
	}
	return &rtypes.UnlockAsset{
		BurnTxHash:  p.GetTxHash(),
		AssetSymbol: withdraw.GetAssetSymbol(),
		Amount:      withdraw.GetAmount(),
		Owner:       p.GetFromAddress(),
	}, nil
}

// tryUnlockWithdraw 走一轮多节点 TSS 组签名，然后把 Unlock 提交到主链。
//
// 签名必须由门限组完成（授权只来自组签名，链上不看提交者是谁）：先广播签名通知让其它签名
// 节点独立核对后入场，本节点再加入同一轮 CGGMP 签名。任一步失败都返回错误，由调度器重试；
// 重复提交被链上以 ErrWithdrawAlreadyFinal 拒绝，说明该 burn 已有终态，本地停止重试。
func (n *neutrinoClient) tryUnlockWithdraw(p *rtypes.PendingTx) error {
	// One CGGMP round at a time: automatic (RGB20 permanent) and manual (abandon) paths can
	// otherwise race into the same signing session.
	n.unlockMu.Lock()
	defer n.unlockMu.Unlock()
	if p == nil || len(p.GetTxHash()) == 0 {
		return fmt.Errorf("unlock: empty burn tx hash")
	}
	if n.tss == nil {
		return fmt.Errorf("unlock: tss service not available")
	}
	if p.GetConfirmed() {
		return fmt.Errorf("unlock: withdraw %s already confirmed", hex.EncodeToString(p.GetTxHash()))
	}
	// Do not run a CGGMP signing round or submit anything before the rgbx fork is active.
	if err := n.requireMainChainForkActiveForExec(rtypes.RgbxX); err != nil {
		return fmt.Errorf("unlock: %w", err)
	}
	// Final gate for every participant, including the coordinator's own local signing round:
	// never co-sign an unlock for a burn this node already signed a payment for.
	if err := n.tss.ensureNoPaymentSignature(p.GetTxHash()); err != nil {
		return fmt.Errorf("unlock: %w", err)
	}
	// Consensus terminal state is authoritative: do not start a CGGMP round (or submit) for a
	// burn that is already settled or released on chain.
	if err := ensureUnlockNotFinal(n, p.GetTxHash()); err != nil {
		return fmt.Errorf("unlock: %w", err)
	}

	msg, err := n.buildUnlockAsset(p)
	if err != nil {
		return fmt.Errorf("unlock: build message: %w", err)
	}
	generation := p.GetGeneration()
	signers := n.tss.waitForSufficientSignersForGeneration(generation)
	if len(signers) == 0 {
		return fmt.Errorf("unlock: no tss signers available")
	}

	// Same ordering as the deposit/withdraw rounds: publish the notification first so every
	// signer validates the burn independently, then join the local CGGMP round.
	claimed, err := json.Marshal(&unlockSignPayload{
		BurnTxHash:  hex.EncodeToString(msg.GetBurnTxHash()),
		AssetSymbol: msg.GetAssetSymbol(),
		Amount:      msg.GetAmount(),
		Owner:       msg.GetOwner(),
	})
	if err != nil {
		return fmt.Errorf("unlock: marshal payload: %w", err)
	}
	sessionNonce := nextSignSessionNonce()
	n.tss.pubMsg(tssSignNotifyTopic, types.Encode(&ltypes.TssSignNotify{
		TxType:       transactionTypeRgbxUnlock,
		Payload:      claimed,
		Signers:      signers,
		SessionNonce: sessionNonce,
	}))

	sessionName := unlockSessionName(msg, sessionNonce)
	res := n.tss.signMsgForGeneration(generation, rtypes.UnlockSignDigest(msg), sessionName, signers)
	if res.err != nil {
		return fmt.Errorf("unlock: tss sign: %w", res.err)
	}
	msg.UnlockSig = res.sig

	if _, err := n.submitSignedUnlockTx(p, msg); err != nil {
		if !isWithdrawAlreadyFinalError(err) {
			return fmt.Errorf("unlock: submit: %w", err)
		}
		// The chain already holds a terminal state (settled or released). Chain state is the
		// authority; re-signing the same message every cycle cannot change it.
		log.Info("unlock: chain already holds a terminal state for this withdraw, stop resubmitting",
			"txHash", hex.EncodeToString(msg.GetBurnTxHash()))
	} else {
		n.rgb20.RecordEvent("withdraw.unlocked", hex.EncodeToString(msg.GetBurnTxHash()), map[string]any{
			"chain33_tx_hash": hex.EncodeToString(msg.GetBurnTxHash()),
			"asset_symbol":    msg.GetAssetSymbol(),
			"amount":          msg.GetAmount(),
			"owner":           msg.GetOwner(),
		})
	}

	// Deliberately not a terminal marker: settled/released on chain is the only terminal truth.
	// This only stops the local scheduler from signing and submitting the same unlock again.
	// A manual abandonment marker must never be downgraded or cleared: the abandoning record is
	// single-direction local evidence, and losing it would let settlement retries resume after a
	// restart. The manual path decides when to stop by reading the chain's terminal key.
	if !isAbandoningState(n.getWithdrawState(p.GetTxHash())) {
		if err := n.setWithdrawState(p.GetTxHash(), withdrawStatusUnlockSubmitted); err != nil {
			log.Error("unlock: setWithdrawState unlock-submitted", "txHash", hex.EncodeToString(p.GetTxHash()), "err", err)
		}
	}
	return nil
}

// signedUnlockTxBucket persists the signed chain33 Unlock transaction, keyed by the chain33
// burn tx hash, so an unlock dropped from the mempool (or a node restart before the block
// lands) can be re-broadcast verbatim instead of requiring a fresh CGGMP round. Unlock is a
// refund (never a payment): re-broadcasting the exact signed bytes is idempotent, and the
// chain's terminal-state key rejects a duplicate once settled/released.
var signedUnlockTxBucket = []byte("rgbx-signed-unlock-tx")

// unlockRetryPollInterval is how often unlock-pending / unlock-submitted burns are checked
// against chain final state and retried/resubmitted.
var unlockRetryPollInterval = 30 * time.Second

// submitSignedUnlockTx mirrors submitMainChainTx for Unlock, persisting the signed
// transaction before broadcast so retries can replay the exact same bytes.
func (n *neutrinoClient) submitSignedUnlockTx(p *rtypes.PendingTx, msg *rtypes.UnlockAsset) (string, error) {
	if err := n.requireMainChainForkActiveForExec(rtypes.RgbxX); err != nil {
		return "", err
	}
	tx, err := n.createTx(rtypes.RgbxX, rtypes.NameUnlockAssetAction, types.Encode(msg))
	if err != nil {
		log.Error("submitSignedUnlockTx createTx", "err", err)
		return "", err
	}
	txHash := hex.EncodeToString(tx.Hash())
	tx.Fee, err = n.commitSigner.EstimateFee(tx, n.getProperFeeRate())
	if err != nil {
		log.Error("submitSignedUnlockTx EstimateFee", "txHash", txHash, "err", err)
		return "", err
	}
	if err = n.commitSigner.Sign(tx); err != nil {
		log.Error("submitSignedUnlockTx sign", "txHash", txHash, "err", err)
		return "", err
	}
	burnTxHash := p.GetTxHash()
	if err := n.persistSignedUnlockTx(burnTxHash, tx); err != nil {
		return "", fmt.Errorf("persist signed unlock tx: %w", err)
	}
	if err = n.sendTx2MainChain(tx); err != nil {
		log.Error("submitSignedUnlockTx sendTx2MainChain", "txHash", txHash, "err", err)
		return "", err
	}
	return txHash, nil
}

// persistSignedUnlockTx stores the signed Unlock transaction (overwrites on a fresh signing
// round; the signed payload is deterministic per burn, so any stored version is replayable).
func (n *neutrinoClient) persistSignedUnlockTx(burnTxHash []byte, tx *types.Transaction) error {
	if n == nil || n.neutrinoCfg.Database == nil {
		return fmt.Errorf("signed unlock tx store is not initialized")
	}
	if len(burnTxHash) == 0 {
		return fmt.Errorf("signed unlock tx: empty burn tx hash")
	}
	if tx == nil {
		return fmt.Errorf("signed unlock tx: nil transaction")
	}
	raw := types.Encode(tx)
	return walletdb.Update(n.neutrinoCfg.Database, func(txdb walletdb.ReadWriteTx) error {
		bucket, err := txdb.CreateTopLevelBucket(signedUnlockTxBucket)
		if err != nil {
			return err
		}
		return bucket.Put(burnTxHash, raw)
	})
}

// loadSignedUnlockTx returns the persisted signed Unlock transaction, or nil when absent.
func (n *neutrinoClient) loadSignedUnlockTx(burnTxHash []byte) (*types.Transaction, error) {
	if n == nil || n.neutrinoCfg.Database == nil || len(burnTxHash) == 0 {
		return nil, nil
	}
	var raw []byte
	err := walletdb.View(n.neutrinoCfg.Database, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket(signedUnlockTxBucket)
		if bucket == nil {
			return nil
		}
		if value := bucket.Get(burnTxHash); value != nil {
			raw = append([]byte(nil), value...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	out := &types.Transaction{}
	if err := types.Decode(raw, out); err != nil {
		return nil, fmt.Errorf("decode persisted unlock tx: %w", err)
	}
	return out, nil
}

// broadcastSignedUnlockTx re-broadcasts a persisted signed Unlock transaction.
func (n *neutrinoClient) broadcastSignedUnlockTx(tx *types.Transaction) error {
	if err := n.requireMainChainForkActiveForExec(rtypes.RgbxX); err != nil {
		return err
	}
	return n.sendTx2MainChain(tx)
}

// isMainChainDuplicateTxError reports whether the chain/mempool rejected a resubmission
// because the same transaction is already known (idempotent, not a failure).
func isMainChainDuplicateTxError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	return strings.Contains(msg, "ErrDupTx") || strings.Contains(lower, "duplicate") ||
		strings.Contains(lower, "transaction already exists") ||
		strings.Contains(lower, "already in mempool") ||
		strings.Contains(lower, "already in block")
}

// unlockRetryBurn is one local withdraw record that still wants its unlock retried.
type unlockRetryBurn struct {
	hash  []byte
	state []byte
}

// unlockRetryProcessor drives unlock-pending / unlock-submitted burns: every pass checks the
// authoritative chain final state and, while the burn is not terminal, re-broadcasts the
// persisted signed Unlock tx (or re-runs tryUnlockWithdraw when no signed tx was persisted).
// The chain's terminal-state check and the no-payment-signature gate still run before any
// resubmission; a terminal burn stops being retried.
type unlockRetryProcessor struct {
	loadBurns               func() ([]unlockRetryBurn, error)
	finalState              func(burnTxHash []byte) (string, error)
	checkNoPaymentSignature func(burnTxHash []byte) error
	loadSigned              func(burnTxHash []byte) (*types.Transaction, error)
	broadcastSigned         func(tx *types.Transaction) error
	loadPending             func(burnTxHash []byte) (*rtypes.PendingTx, error)
	unlock                  func(p *rtypes.PendingTx) error
	markSubmitted           func(burnTxHash []byte)
	onSettled               func(burnTxHash []byte)
	done                    map[string]bool
}

func (p *unlockRetryProcessor) runOnce() {
	if p == nil || p.loadBurns == nil {
		return
	}
	if p.done == nil {
		p.done = make(map[string]bool)
	}
	burns, err := p.loadBurns()
	if err != nil {
		log.Error("unlockRetryProcessor load local unlock states failed", "err", err)
		return
	}
	current := make(map[string]bool, len(burns))
	for _, b := range burns {
		current[hex.EncodeToString(b.hash)] = true
	}
	for key := range p.done {
		if !current[key] {
			delete(p.done, key)
		}
	}
	for _, b := range burns {
		key := hex.EncodeToString(b.hash)
		if p.done[key] {
			continue
		}
		p.processBurn(b.hash, b.state, key)
	}
}

func (p *unlockRetryProcessor) processBurn(burnTxHash, state []byte, key string) {
	if len(burnTxHash) == 0 {
		return
	}
	terminal, err := p.finalState(burnTxHash)
	if err != nil {
		// Cannot prove the burn is still open: fail closed, do not resubmit until the query works.
		log.Warn("unlockRetryProcessor read final state failed, retry later",
			"txHash", hex.EncodeToString(burnTxHash), "err", err)
		return
	}
	switch terminal {
	case withdrawFinalSettled:
		p.done[key] = true
		if p.onSettled != nil {
			p.onSettled(burnTxHash)
		}
		log.Info("unlockRetryProcessor withdraw settled on chain, stop unlocking",
			"txHash", hex.EncodeToString(burnTxHash))
		return
	case withdrawFinalReleased:
		p.done[key] = true
		log.Info("unlockRetryProcessor withdraw released on chain, stop retrying",
			"txHash", hex.EncodeToString(burnTxHash))
		return
	}

	// A burn that already produced a payment signature must never be refunded, even by
	// replaying an old signed Unlock tx.
	if p.checkNoPaymentSignature != nil {
		if err := p.checkNoPaymentSignature(burnTxHash); err != nil {
			log.Error("unlockRetryProcessor payment signature exists, refuse to resubmit unlock",
				"txHash", hex.EncodeToString(burnTxHash), "err", err)
			return
		}
	}

	if p.loadSigned != nil && p.broadcastSigned != nil {
		tx, lerr := p.loadSigned(burnTxHash)
		if lerr != nil {
			log.Error("unlockRetryProcessor load persisted signed unlock tx failed, retry later",
				"txHash", hex.EncodeToString(burnTxHash), "err", lerr)
			return
		}
		if tx != nil {
			berr := p.broadcastSigned(tx)
			switch {
			case berr == nil:
				log.Debug("unlockRetryProcessor resubmitted persisted unlock tx",
					"txHash", hex.EncodeToString(burnTxHash), "state", string(state))
				if p.markSubmitted != nil {
					p.markSubmitted(burnTxHash)
				}
			case isWithdrawAlreadyFinalError(berr):
				p.done[key] = true
				log.Info("unlockRetryProcessor chain already holds a terminal state, stop resubmitting",
					"txHash", hex.EncodeToString(burnTxHash))
			case isMainChainDuplicateTxError(berr):
				log.Debug("unlockRetryProcessor unlock tx already known to main chain",
					"txHash", hex.EncodeToString(burnTxHash), "err", berr)
				// The signed tx is already in flight; record unlock-submitted so the normal
				// rescan path does not re-enter tryUnlockWithdraw and start a new signing round.
				if p.markSubmitted != nil {
					p.markSubmitted(burnTxHash)
				}
			default:
				log.Warn("unlockRetryProcessor resubmit persisted unlock tx failed, retry later",
					"txHash", hex.EncodeToString(burnTxHash), "err", berr)
			}
			return
		}
	}

	// No persisted signed tx (e.g. legacy state or the submit failed before signing was
	// persisted): safely re-run the full unlock path, which re-checks the final-state and
	// payment-signature gates and signs with the current generation material.
	if p.loadPending == nil || p.unlock == nil {
		return
	}
	pending, perr := p.loadPending(burnTxHash)
	if perr != nil {
		log.Warn("unlockRetryProcessor load pending failed, retry later",
			"txHash", hex.EncodeToString(burnTxHash), "err", perr)
		return
	}
	if pending == nil {
		return
	}
	if uerr := p.unlock(pending); uerr != nil {
		switch {
		case IsWaitingForMainChainForkActivation(uerr):
			log.Debug("unlockRetryProcessor waiting for main-chain fork activation",
				"txHash", hex.EncodeToString(burnTxHash))
		case isWithdrawAlreadyFinalError(uerr):
			p.done[key] = true
			log.Info("unlockRetryProcessor chain already holds a terminal state, stop retrying",
				"txHash", hex.EncodeToString(burnTxHash))
		default:
			log.Error("unlockRetryProcessor retry unlock failed, retry later",
				"txHash", hex.EncodeToString(burnTxHash), "err", uerr)
		}
	}
}

// loadUnlockRetryBurns returns every local burn in unlock-pending or unlock-submitted state.
func (n *neutrinoClient) loadUnlockRetryBurns() ([]unlockRetryBurn, error) {
	if n == nil || n.neutrinoCfg.Database == nil {
		return nil, nil
	}
	var out []unlockRetryBurn
	err := walletdb.View(n.neutrinoCfg.Database, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket(withdrawStateBucket)
		if bucket == nil {
			return nil
		}
		return bucket.ForEach(func(k, v []byte) error {
			if !bytes.Equal(v, withdrawStatusUnlockPending) && !bytes.Equal(v, withdrawStatusUnlockSubmitted) {
				return nil
			}
			key := append([]byte(nil), k...)
			state := append([]byte(nil), v...)
			out = append(out, unlockRetryBurn{hash: key, state: state})
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// unlockRetryWorker periodically rechecks unlock states against the chain and retries /
// resubmits until the burn reaches a terminal on-chain state.
func (n *neutrinoClient) unlockRetryWorker() {
	p := &unlockRetryProcessor{
		loadBurns:  n.loadUnlockRetryBurns,
		finalState: n.getWithdrawFinalState,
		checkNoPaymentSignature: func(burnTxHash []byte) error {
			if n.tss == nil {
				return fmt.Errorf("tss service not available")
			}
			return n.tss.ensureNoPaymentSignature(burnTxHash)
		},
		loadSigned:      n.loadSignedUnlockTx,
		broadcastSigned: n.broadcastSignedUnlockTx,
		loadPending:     n.getRgbxPendingTxByHash,
		unlock:          n.tryUnlockWithdraw,
		markSubmitted: func(burnTxHash []byte) {
			// Never downgrade a manual abandonment marker; its retry path owns the burn.
			if isAbandoningState(n.getWithdrawState(burnTxHash)) {
				return
			}
			if err := n.setWithdrawState(burnTxHash, withdrawStatusUnlockSubmitted); err != nil {
				log.Error("unlockRetryProcessor setWithdrawState unlock-submitted",
					"txHash", hex.EncodeToString(burnTxHash), "err", err)
			}
		},
		onSettled: func(burnTxHash []byte) {
			if n.rgb20 != nil {
				_ = n.rgb20.ClearWithdrawPsbt(burnTxHash)
			}
		},
		done: make(map[string]bool),
	}
	ticker := time.NewTicker(unlockRetryPollInterval)
	defer ticker.Stop()
	p.runOnce()
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-ticker.C:
			p.runOnce()
		}
	}
}

// unlockSessionName CGGMP 会话名：由**被签内容**与**轮次标识**共同派生，协调者与签名节点
// 各自算出的名字要一致。轮次标识随签名通知下发，因此同一笔内容的重试会换一个新名，
// 上一轮残留的消息不会混进新一轮。
func unlockSessionName(msg *rtypes.UnlockAsset, sessionNonce uint64) string {
	return signSessionName("rgbx-unlock-"+hex.EncodeToString(rtypes.UnlockSignDigest(msg)), sessionNonce)
}

// isWithdrawAlreadyFinalError 链上是否已有该 burn 的终态。错误经 gRPC 回包只保留文本，因此按
// 执行器的固定措辞识别（executor.ErrWithdrawAlreadyFinal = "withdraw already final"）。
func isWithdrawAlreadyFinalError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "withdraw already final")
}

// handleUnlockSign 签名节点处理 unlock 轮次：按链上事实重建消息、逐项核对协调者的声称值，
// 通过后才签 rtypes.UnlockSignDigest（与链上验签共用同一个摘要函数）。
func (t *tssService) handleUnlockSign(notify *ltypes.TssSignNotify) error {
	if notify == nil || len(notify.Payload) == 0 {
		return fmt.Errorf("unlock sign notify without payload")
	}
	claim := &unlockSignPayload{}
	if err := json.Unmarshal(notify.Payload, claim); err != nil {
		return fmt.Errorf("decode unlock payload: %w", err)
	}
	burnHash, err := hex.DecodeString(claim.BurnTxHash)
	if err != nil || len(burnHash) == 0 {
		return fmt.Errorf("invalid unlock burn tx hash %q", claim.BurnTxHash)
	}
	if t.client == nil {
		return fmt.Errorf("no chain33 bridge")
	}

	// Truth from the chain, not from the coordinator's claim.
	pending, err := t.client.getRgbxPendingTxByHash(burnHash)
	if err != nil {
		return fmt.Errorf("read pending for unlock: %w", err)
	}
	withdraw, err := t.client.getRgbxWithdrawAsset(burnHash)
	if err != nil {
		return fmt.Errorf("read withdraw payload for unlock: %w", err)
	}
	if err := verifyUnlockClaim(claim, pending, withdraw); err != nil {
		return err
	}
	// Threshold-intersection safety: a node that ever produced a payment signature for this burn
	// must refuse to co-sign its refund. Otherwise the payment signer set and the unlock signer set
	// need not intersect, and a signed payment plus a refund can both land.
	if err := t.ensureNoPaymentSignature(burnHash); err != nil {
		return err
	}
	// LocalDB pending is only supplementary: consensus state holds the terminal outcome. Refuse
	// to sign when the burn is already settled or released, and fail closed when the query fails.
	if err := ensureUnlockNotFinal(t.client, burnHash); err != nil {
		return fmt.Errorf("unlock sign refused: %w", err)
	}

	// Sign the locally derived message, never the claimed one.
	msg := &rtypes.UnlockAsset{
		BurnTxHash:  pending.GetTxHash(),
		AssetSymbol: withdraw.GetAssetSymbol(),
		Amount:      pending.GetAmount(),
		Owner:       pending.GetFromAddress(),
	}
	if err := validateSignSessionNonce(notify.SessionNonce); err != nil {
		return err
	}
	res := t.signMsgForGeneration(pending.GetGeneration(), rtypes.UnlockSignDigest(msg), unlockSessionName(msg, notify.SessionNonce), notify.Signers)
	if res.err != nil {
		return res.err
	}
	log.Debug("handleUnlockSign signed", "burnTxHash", claim.BurnTxHash, "signers", len(notify.Signers))
	return nil
}

// ensureUnlockNotFinal reads the burn's consensus terminal state and refuses when it is already
// settled or released. A query error fails closed: without a proven "still open" answer the node
// must not co-sign an unlock.
func ensureUnlockNotFinal(n *neutrinoClient, burnTxHash []byte) error {
	if n == nil {
		return fmt.Errorf("read withdraw final state: no chain33 bridge")
	}
	terminal, err := n.getWithdrawFinalState(burnTxHash)
	if err != nil {
		return fmt.Errorf("read withdraw final state: %w", err)
	}
	if terminal != "" {
		return fmt.Errorf("withdraw %s is already final on chain: %s",
			hex.EncodeToString(burnTxHash), terminal)
	}
	return nil
}

// verifyUnlockClaim 签名节点侧的逐项核对（纯逻辑，便于单测）。
func verifyUnlockClaim(claim *unlockSignPayload, pending *rtypes.PendingTx, withdraw *rtypes.WithdrawAsset) error {
	if claim == nil || pending == nil || withdraw == nil {
		return fmt.Errorf("incomplete unlock claim")
	}
	if pending.GetConfirmed() {
		return fmt.Errorf("unlock sign refused: withdraw %s already confirmed", claim.BurnTxHash)
	}
	if pending.GetActionType() != rtypes.TyWithdrawAsset {
		return fmt.Errorf("unlock sign refused: pending action type %d is not a withdraw", pending.GetActionType())
	}
	if claim.BurnTxHash != hex.EncodeToString(pending.GetTxHash()) {
		return fmt.Errorf("unlock sign refused: burn tx hash mismatch")
	}
	if claim.AssetSymbol != withdraw.GetAssetSymbol() {
		return fmt.Errorf("unlock sign refused: symbol mismatch: claimed=%q onchain=%q",
			claim.AssetSymbol, withdraw.GetAssetSymbol())
	}
	if claim.Amount != withdraw.GetAmount() || claim.Amount != pending.GetAmount() {
		return fmt.Errorf("unlock sign refused: amount mismatch: claimed=%d withdraw=%d pending=%d",
			claim.Amount, withdraw.GetAmount(), pending.GetAmount())
	}
	if claim.Owner != pending.GetFromAddress() {
		return fmt.Errorf("unlock sign refused: owner mismatch: claimed=%q onchain=%q",
			claim.Owner, pending.GetFromAddress())
	}
	return nil
}
