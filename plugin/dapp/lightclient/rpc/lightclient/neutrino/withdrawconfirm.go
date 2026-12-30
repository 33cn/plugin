package neutrino

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/33cn/plugin/plugin/dapp/rgbx/btcproof"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

// transactionTypeRgbxWithdrawConfirm RGB20 提现确认（Confirm.thresholdSig）的 TSS 签名通知类型。
// Payload 是协调者声明的 withdrawConfirmSignPayload（burn tx hash / btc txid / consignmentHash
// / generation）；签名节点不接受这些声称值，而是按 burnTxHash 从链上重新读出 pending、
// Withdraw payload 与 CrossChainInfo（真值），逐项核对后才签自己派生的摘要。
const transactionTypeRgbxWithdrawConfirm = "rgbx-withdraw-confirm"

// withdrawConfirmSignAttemptInterval 同一笔提现两次 RGB20 确认签名轮次的最小间隔，避免重试循环
// 在签名者不足 / TSS 暂不可用时每个 tick 都启动一轮 CGGMP 签名（刷屏）。
var withdrawConfirmSignAttemptInterval = 30 * time.Second

var errWithdrawConfirmSignCooldown = errors.New("withdraw confirm signing cooldown")

// withdrawConfirmSignPayload 协调者下发给签名节点的"被签内容"声称值。
//
// 它不参与签名本身：双方各自按链上事实重建被签元组，再对 WithdrawConfirmSignDigest 签名。
// 字段长度约定：BurnTxHash = 32 字节 chain33 交易哈希；BtcTxid = 32 字节 BTC txid 的
// chainhash 内部字节（非反转的展示字符串）；ConsignmentHash = 32 字节 sha256（必填）。
type withdrawConfirmSignPayload struct {
	BurnTxHash      string `json:"burnTxHash"`
	BtcTxid         string `json:"btcTxid"`
	ConsignmentHash string `json:"consignmentHash"`
	Generation      uint64 `json:"generation"`
}

// parseWithdrawConfirmClaim decodes and length-validates the coordinator's claim.
func parseWithdrawConfirmClaim(claim *withdrawConfirmSignPayload) (burnHash, btcTxid, consignmentHash []byte, err error) {
	if claim == nil {
		return nil, nil, nil, fmt.Errorf("nil withdraw confirm claim")
	}
	burnHash, err = hex.DecodeString(claim.BurnTxHash)
	if err != nil || len(burnHash) != rtypes.OperationIDLen {
		return nil, nil, nil, fmt.Errorf("invalid withdraw confirm burn tx hash %q", claim.BurnTxHash)
	}
	btcTxid, err = hex.DecodeString(claim.BtcTxid)
	if err != nil || len(btcTxid) != rtypes.OperationIDLen {
		return nil, nil, nil, fmt.Errorf("invalid withdraw confirm btc txid %q", claim.BtcTxid)
	}
	if claim.ConsignmentHash == "" {
		return nil, nil, nil, fmt.Errorf("invalid withdraw confirm consignment hash: empty")
	}
	consignmentHash, err = hex.DecodeString(claim.ConsignmentHash)
	if err != nil || len(consignmentHash) != rtypes.ConsignmentHashLen {
		return nil, nil, nil, fmt.Errorf("invalid withdraw confirm consignment hash %q", claim.ConsignmentHash)
	}
	return burnHash, btcTxid, consignmentHash, nil
}

// verifyWithdrawConfirmClaim is the pure signer-side validation: the claim's generation and
// fields must match chain facts (pending tx, withdraw payload, cross-chain asset record).
func verifyWithdrawConfirmClaim(claim *withdrawConfirmSignPayload, burnHash, btcTxid, consignmentHash []byte,
	pending *rtypes.PendingTx, withdraw *rtypes.WithdrawAsset, info *rtypes.CrossChainInfo) error {
	if claim == nil || pending == nil || withdraw == nil || info == nil {
		return fmt.Errorf("incomplete withdraw confirm claim")
	}
	if pending.GetActionType() != rtypes.TyWithdrawAsset {
		return fmt.Errorf("withdraw confirm sign refused: pending action type %d is not a withdraw",
			pending.GetActionType())
	}
	if pending.GetConfirmed() {
		return fmt.Errorf("withdraw confirm sign refused: withdraw %s already confirmed", claim.BurnTxHash)
	}
	if !bytes.Equal(pending.GetTxHash(), burnHash) {
		return fmt.Errorf("withdraw confirm sign refused: burn tx hash mismatch")
	}
	if len(btcTxid) != rtypes.OperationIDLen {
		return fmt.Errorf("withdraw confirm sign refused: btc txid must be 32 bytes, got %d", len(btcTxid))
	}
	if len(consignmentHash) != rtypes.ConsignmentHashLen {
		return fmt.Errorf("withdraw confirm sign refused: consignment hash must be 32 bytes, got %d",
			len(consignmentHash))
	}
	if claim.Generation != pending.GetGeneration() {
		return fmt.Errorf("withdraw confirm sign refused: generation mismatch: claimed=%d pending=%d",
			claim.Generation, pending.GetGeneration())
	}
	// pending is the state truth: Exec_Withdraw overwrites the state payload and PendingTx with
	// the generation active at lock time. The original withdrawal tx payload (read by
	// getRgbxWithdrawAsset) never carries that generation (omitted -> 0), so the payload must
	// not be compared on Generation; bind its amount and the asset symbol instead.
	if withdraw.GetAssetSymbol() == "" || pending.GetAssetSymbol() == "" {
		return fmt.Errorf("withdraw confirm sign refused: empty asset symbol")
	}
	if info.GetAssetSymbol() != "" &&
		!strings.EqualFold(strings.TrimSpace(info.GetAssetSymbol()), strings.TrimSpace(pending.GetAssetSymbol())) {
		return fmt.Errorf("withdraw confirm sign refused: asset symbol mismatch: info=%q pending=%q",
			info.GetAssetSymbol(), pending.GetAssetSymbol())
	}
	if withdraw.GetAmount() != pending.GetAmount() {
		return fmt.Errorf("withdraw confirm sign refused: amount mismatch: withdraw=%d pending=%d",
			withdraw.GetAmount(), pending.GetAmount())
	}
	if !rtypes.IsRgb20CrossChainAsset(info) {
		return fmt.Errorf("withdraw confirm sign refused: asset %q is not an RGB20 cross-chain asset",
			withdraw.GetAssetSymbol())
	}
	return nil
}

// withdrawConfirmBtcTxid derives the BTC payout txid exactly as the executor does: parse the
// certified TxData strictly and take wire.MsgTx.TxHash().CloneBytes() (chainhash internal order).
func withdrawConfirmBtcTxid(confirm *rtypes.ConfirmTx) ([]byte, error) {
	if confirm == nil || confirm.GetBtcTxProof() == nil || len(confirm.GetBtcTxProof().GetTxData()) == 0 {
		return nil, fmt.Errorf("withdraw confirm: missing btc tx proof")
	}
	btcTx, err := btcproof.ParseTxStrict(confirm.GetBtcTxProof().GetTxData())
	if err != nil {
		return nil, fmt.Errorf("withdraw confirm: decode btc tx: %w", err)
	}
	txHash := btcTx.TxHash()
	return txHash.CloneBytes(), nil
}

// newWithdrawConfirmSignPayload builds and validates the claim from coordinator-side inputs.
// The returned byte slices are the exact values covered by the digest.
func newWithdrawConfirmSignPayload(confirm *rtypes.ConfirmTx, pending *rtypes.PendingTx,
	withdraw *rtypes.WithdrawAsset, info *rtypes.CrossChainInfo) (*withdrawConfirmSignPayload,
	[]byte, []byte, []byte, error) {
	if confirm == nil || pending == nil || withdraw == nil || info == nil {
		return nil, nil, nil, nil, fmt.Errorf("withdraw confirm: incomplete signing context")
	}
	burnHash := confirm.GetTxHash()
	if len(burnHash) != rtypes.OperationIDLen {
		return nil, nil, nil, nil, fmt.Errorf("withdraw confirm: burn tx hash must be 32 bytes, got %d", len(burnHash))
	}
	btcTxid, err := withdrawConfirmBtcTxid(confirm)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	consignmentHash := confirm.GetConsignmentHash()
	if len(consignmentHash) != rtypes.ConsignmentHashLen {
		return nil, nil, nil, nil, fmt.Errorf("withdraw confirm: consignment hash must be 32 bytes, got %d",
			len(consignmentHash))
	}
	claim := &withdrawConfirmSignPayload{
		BurnTxHash:      hex.EncodeToString(burnHash),
		BtcTxid:         hex.EncodeToString(btcTxid),
		ConsignmentHash: hex.EncodeToString(consignmentHash),
		Generation:      pending.GetGeneration(),
	}
	if err := verifyWithdrawConfirmClaim(claim, burnHash, btcTxid, consignmentHash, pending, withdraw, info); err != nil {
		return nil, nil, nil, nil, err
	}
	return claim, burnHash, btcTxid, consignmentHash, nil
}

// sameSignerSet reports whether a and b contain the same distinct signer names in any order.
// Duplicate names in either list make the comparison fail (a signer list must be a set).
func sameSignerSet(a, b []string) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	set := make(map[string]struct{}, len(a))
	for _, s := range a {
		if _, dup := set[s]; dup {
			return false
		}
		set[s] = struct{}{}
	}
	for _, s := range b {
		if _, ok := set[s]; !ok {
			return false
		}
		delete(set, s)
	}
	return len(set) == 0
}

// withdrawConfirmSessionName CGGMP 会话名：由被签摘要与轮次标识派生，协调者与签名节点算出的
// 名字必须一致；重试换 nonce 就不与上一轮残留消息撞名。
func withdrawConfirmSessionName(digest []byte, sessionNonce uint64) string {
	return signSessionName("rgbx-withdraw-confirm-"+hex.EncodeToString(digest), sessionNonce)
}

// takeWithdrawConfirmSignSlot records a signing attempt for this burn and reports whether it is
// allowed to start now. A false result means a round was attempted recently.
func (n *neutrinoClient) takeWithdrawConfirmSignSlot(burnTxHash []byte) bool {
	key := hex.EncodeToString(burnTxHash)
	n.withdrawConfirmSignMu.Lock()
	defer n.withdrawConfirmSignMu.Unlock()
	if n.withdrawConfirmSignAt == nil {
		n.withdrawConfirmSignAt = make(map[string]time.Time)
	}
	now := time.Now()
	if last, ok := n.withdrawConfirmSignAt[key]; ok && now.Sub(last) < withdrawConfirmSignAttemptInterval {
		return false
	}
	n.withdrawConfirmSignAt[key] = now
	return true
}

// ensureWithdrawConfirmSigned attaches the RGB20 threshold signature required on a withdrawal
// Confirm. BTC-class withdrawals return nil without touching thresholdSig (must stay empty).
// For RGB20 withdrawals the group key of the generation that locked the withdrawal signs
// WithdrawConfirmSignDigest(burnTxHash, btcTxid, consignmentHash); any failure returns an
// error so the caller never submits an unsigned RGB20 confirm.
func (n *neutrinoClient) ensureWithdrawConfirmSigned(confirm *rtypes.ConfirmTx) error {
	if confirm == nil {
		return fmt.Errorf("withdraw confirm: nil confirm")
	}
	if confirm.GetActionType() != rtypes.TyWithdrawAsset {
		return nil
	}
	if len(confirm.GetThresholdSig()) > 0 {
		return nil
	}
	burnHash := confirm.GetTxHash()
	if len(burnHash) == 0 {
		return fmt.Errorf("withdraw confirm: empty burn tx hash")
	}
	// Asset class comes from chain facts: the withdraw payload symbol -> CrossChainInfo.assetKind.
	pending, err := n.getRgbxPendingTxByHash(burnHash)
	if err != nil {
		return fmt.Errorf("withdraw confirm: read pending: %w", err)
	}
	if pending == nil || len(pending.GetTxHash()) == 0 {
		return fmt.Errorf("withdraw confirm: pending tx not found for %s", hex.EncodeToString(burnHash))
	}
	withdraw, err := n.getRgbxWithdrawAsset(burnHash)
	if err != nil {
		return fmt.Errorf("withdraw confirm: read withdraw payload: %w", err)
	}
	info, err := n.queryCrossChainInfoBounded(withdraw.GetAssetSymbol())
	if err != nil {
		return fmt.Errorf("withdraw confirm: read cross chain info: %w", err)
	}
	if !rtypes.IsRgb20CrossChainAsset(info) {
		// BTC-class withdrawal: unchanged, no threshold signature.
		return nil
	}
	if n.tss == nil || n.tss.client == nil {
		return fmt.Errorf("withdraw confirm: tss service not available")
	}
	if err := ensureUnlockNotFinal(n, burnHash); err != nil {
		return fmt.Errorf("withdraw confirm: %w", err)
	}
	if len(confirm.GetConsignmentHash()) != rtypes.ConsignmentHashLen {
		return fmt.Errorf("withdraw confirm: rgb20 confirm requires a %d-byte consignment hash, got %d",
			rtypes.ConsignmentHashLen, len(confirm.GetConsignmentHash()))
	}
	claim, burnHash, btcTxid, consignmentHash, err := newWithdrawConfirmSignPayload(confirm, pending, withdraw, info)
	if err != nil {
		return err
	}
	// The coordinator signs only the payout it validated and signed itself in the withdraw PSBT
	// round, and must reuse exactly the signer set recorded with that payout: every selected
	// signer persisted the same record and refuses to sign a confirm without it.
	recordedSigners, found, err := n.signedPayoutSigners(burnHash, btcTxid, consignmentHash)
	if err != nil {
		return fmt.Errorf("withdraw confirm: read signed payout record: %w", err)
	}
	if !found {
		return fmt.Errorf("withdraw confirm: no matching signed payout record for burn %s",
			hex.EncodeToString(burnHash))
	}
	if len(recordedSigners) == 0 {
		return fmt.Errorf("withdraw confirm: signed payout record for burn %s is missing signer set (legacy record); "+
			"refusing to sign", hex.EncodeToString(burnHash))
	}
	if !n.takeWithdrawConfirmSignSlot(burnHash) {
		return errWithdrawConfirmSignCooldown
	}
	generation := pending.GetGeneration()
	signers, err := n.tss.waitForRecordedSignersForGeneration(generation, recordedSigners)
	if err != nil {
		return fmt.Errorf("withdraw confirm: %w", err)
	}
	if len(signers) == 0 {
		return fmt.Errorf("withdraw confirm: no tss signers available for generation %d", generation)
	}
	claimed, err := json.Marshal(claim)
	if err != nil {
		return fmt.Errorf("withdraw confirm: marshal payload: %w", err)
	}
	sessionNonce := nextSignSessionNonce()
	n.tss.pubMsg(tssSignNotifyTopic, types.Encode(&ltypes.TssSignNotify{
		TxType:       transactionTypeRgbxWithdrawConfirm,
		Payload:      claimed,
		Signers:      signers,
		SessionNonce: sessionNonce,
	}))
	digest := rtypes.WithdrawConfirmSignDigest(burnHash, btcTxid, consignmentHash)
	res := n.tss.signMsgForGeneration(generation, digest,
		withdrawConfirmSessionName(digest, sessionNonce), signers)
	if res.err != nil {
		return fmt.Errorf("withdraw confirm: tss sign: %w", res.err)
	}
	confirm.ThresholdSig = res.sig
	return nil
}

// handleWithdrawConfirmSign 签名节点处理 RGB20 提现确认轮次：按链上事实重建并核对 Claim，
// 通过后才签本地派生的 WithdrawConfirmSignDigest（与链上验签共用同一个摘要函数）。
func (t *tssService) handleWithdrawConfirmSign(notify *ltypes.TssSignNotify) error {
	if notify == nil || len(notify.Payload) == 0 {
		return fmt.Errorf("withdraw confirm sign notify without payload")
	}
	claim := &withdrawConfirmSignPayload{}
	if err := json.Unmarshal(notify.Payload, claim); err != nil {
		return fmt.Errorf("decode withdraw confirm payload: %w", err)
	}
	burnHash, btcTxid, consignmentHash, err := parseWithdrawConfirmClaim(claim)
	if err != nil {
		return err
	}
	if t.client == nil {
		return fmt.Errorf("no chain33 bridge")
	}
	pending, err := t.client.getRgbxPendingTxByHash(burnHash)
	if err != nil {
		return fmt.Errorf("read pending for withdraw confirm: %w", err)
	}
	withdraw, err := t.client.getRgbxWithdrawAsset(burnHash)
	if err != nil {
		return fmt.Errorf("read withdraw payload for withdraw confirm: %w", err)
	}
	info, err := t.client.queryCrossChainInfoBounded(withdraw.GetAssetSymbol())
	if err != nil {
		return fmt.Errorf("read cross chain info for withdraw confirm: %w", err)
	}
	if err := verifyWithdrawConfirmClaim(claim, burnHash, btcTxid, consignmentHash, pending, withdraw, info); err != nil {
		return err
	}
	if err := ensureUnlockNotFinal(t.client, burnHash); err != nil {
		return fmt.Errorf("withdraw confirm sign refused: %w", err)
	}
	// Bind the confirm signature to the payout this node actually validated and signed in the
	// withdraw PSBT round, and require the coordinator's signer set to match the recorded one.
	// Legacy burn-only markers have no payout record and are refused here.
	recordedSigners, found, err := t.client.signedPayoutSigners(burnHash, btcTxid, consignmentHash)
	if err != nil {
		return fmt.Errorf("withdraw confirm sign refused: read signed payout record: %w", err)
	}
	if !found {
		return fmt.Errorf("withdraw confirm sign refused: no matching signed payout record for burn %s txid %s",
			claim.BurnTxHash, claim.BtcTxid)
	}
	if len(recordedSigners) == 0 {
		return fmt.Errorf("withdraw confirm sign refused: signed payout record for burn %s txid %s is missing signer set (legacy record)",
			claim.BurnTxHash, claim.BtcTxid)
	}
	if !sameSignerSet(notify.Signers, recordedSigners) {
		return fmt.Errorf("withdraw confirm sign refused: signers do not match recorded payout signer set")
	}
	if err := validateSignSessionNonce(notify.SessionNonce); err != nil {
		return err
	}
	digest := rtypes.WithdrawConfirmSignDigest(burnHash, btcTxid, consignmentHash)
	res := t.signMsgForGeneration(pending.GetGeneration(), digest,
		withdrawConfirmSessionName(digest, notify.SessionNonce), notify.Signers)
	if res.err != nil {
		return res.err
	}
	log.Debug("handleWithdrawConfirmSign signed", "burnTxHash", claim.BurnTxHash,
		"btcTxid", claim.BtcTxid, "signers", len(notify.Signers))
	return nil
}
