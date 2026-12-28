package neutrino

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcwallet/walletdb"
)

// signedWithdrawTxBucket holds the final raw transaction (witness included) of signed
// withdrawals, keyed by the chain33 burn tx hash. The record exists only to drive the
// periodic rebroadcast of signed-but-unconfirmed withdrawals; it is removed once the
// burn is confirmed.
//
// It is deliberately separate from signedPaymentBucket: that one is the permanent
// "this node signed a payment for this burn, never refund it" marker and must never be
// deleted. Dropping a replay record here does not weaken that invariant.
var signedWithdrawTxBucket = []byte("rgbx-signed-withdraw-tx")
var signedWithdrawTxMetaBucket = []byte("rgbx-signed-withdraw-tx-meta")

const (
	signedWithdrawKindNative = "native_btc"
	signedWithdrawKindRGB20  = "rgb20"
)

// signedWithdrawReplayMeta records the facts needed to replay a signed withdrawal without
// misclassifying it or recomputing a contradictory event payload. Stored beside the raw tx
// bytes keyed by the same chain33 burn hash.
type signedWithdrawReplayMeta struct {
	Kind         string  `json:"kind"`
	AssetSymbol  string  `json:"asset_symbol,omitempty"`
	Amount       int64   `json:"amount,omitempty"`
	FeeRate      int64   `json:"fee_rate,omitempty"`
	InputAmounts []int64 `json:"input_amounts,omitempty"`
}

var (
	// withdrawBumpAppliedRateBucket 记录每笔 burn 已生效的提现费率（sat/vB）。替换必须严格高于
	// 它（BIP125 至少 +1），且跨重启保持单调，避免进程重启后用旧费率覆盖新版本。
	withdrawBumpAppliedRateBucket = []byte("rgbx-withdraw-bump-applied-rate")
	// withdrawSignedInputAmountsBucket 记录每笔 burn 上一版已签交易的输入金额，供下一次加价时
	// 下发给签名节点（签名节点用它校验"新交易绝对手续费高于上一版"）。
	withdrawSignedInputAmountsBucket = []byte("rgbx-withdraw-signed-input-amounts")
)

// signedTxReplayInterval is how often signed-but-unconfirmed withdrawals are pushed to
// the bitcoin network again. A transaction signed by the bridge is safe to rebroadcast
// verbatim: the bytes never change, so a replay can only be accepted once.
const signedTxReplayInterval = 5 * time.Minute

// signedWithdrawTxStore is the persistence surface for replayable signed withdrawals.
// Production uses walletdb; tests inject an in-memory or failing implementation.
type signedWithdrawTxStore interface {
	// PutOnce is idempotent: an existing record for the burn is left untouched.
	PutOnce(burnTxHash, rawTx []byte) error
	// Replace overwrites an existing record. It is only called through
	// replaceSignedWithdrawTx, which enforces the monotonic fee-rate rule.
	Replace(burnTxHash, rawTx []byte) error
	// Get returns nil when there is no record.
	Get(burnTxHash []byte) ([]byte, error)
	// All returns every record, keyed by burn tx hash.
	All() (map[string][]byte, error)
	// PutMeta stores/overwrites replay metadata for the burn.
	PutMeta(burnTxHash, meta []byte) error
	// GetMeta returns nil when there is no metadata record.
	GetMeta(burnTxHash []byte) ([]byte, error)
	Delete(burnTxHash []byte) error
}

type walletSignedWithdrawTxStore struct {
	db walletdb.DB
}

func (s *walletSignedWithdrawTxStore) PutOnce(burnTxHash, rawTx []byte) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("signed withdraw tx store is not initialized")
	}
	return walletdb.Update(s.db, func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket(signedWithdrawTxBucket)
		if err != nil {
			return err
		}
		if bucket.Get(burnTxHash) != nil {
			return nil
		}
		value := append([]byte(nil), rawTx...)
		return bucket.Put(burnTxHash, value)
	})
}

func (s *walletSignedWithdrawTxStore) Replace(burnTxHash, rawTx []byte) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("signed withdraw tx store is not initialized")
	}
	return walletdb.Update(s.db, func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket(signedWithdrawTxBucket)
		if err != nil {
			return err
		}
		value := append([]byte(nil), rawTx...)
		return bucket.Put(burnTxHash, value)
	})
}

func (s *walletSignedWithdrawTxStore) Get(burnTxHash []byte) ([]byte, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("signed withdraw tx store is not initialized")
	}
	var raw []byte
	err := walletdb.View(s.db, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket(signedWithdrawTxBucket)
		if bucket == nil {
			return nil
		}
		if value := bucket.Get(burnTxHash); value != nil {
			raw = append([]byte(nil), value...)
		}
		return nil
	})
	return raw, err
}

func (s *walletSignedWithdrawTxStore) All() (map[string][]byte, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("signed withdraw tx store is not initialized")
	}
	records := make(map[string][]byte)
	err := walletdb.View(s.db, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket(signedWithdrawTxBucket)
		if bucket == nil {
			return nil
		}
		return bucket.ForEach(func(k, v []byte) error {
			records[string(k)] = append([]byte(nil), v...)
			return nil
		})
	})
	return records, err
}

func (s *walletSignedWithdrawTxStore) PutMeta(burnTxHash, meta []byte) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("signed withdraw tx store is not initialized")
	}
	return walletdb.Update(s.db, func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket(signedWithdrawTxMetaBucket)
		if err != nil {
			return err
		}
		value := append([]byte(nil), meta...)
		return bucket.Put(burnTxHash, value)
	})
}

func (s *walletSignedWithdrawTxStore) GetMeta(burnTxHash []byte) ([]byte, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("signed withdraw tx store is not initialized")
	}
	var raw []byte
	err := walletdb.View(s.db, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket(signedWithdrawTxMetaBucket)
		if bucket == nil {
			return nil
		}
		if value := bucket.Get(burnTxHash); value != nil {
			raw = append([]byte(nil), value...)
		}
		return nil
	})
	return raw, err
}

func (s *walletSignedWithdrawTxStore) Delete(burnTxHash []byte) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("signed withdraw tx store is not initialized")
	}
	return walletdb.Update(s.db, func(tx walletdb.ReadWriteTx) error {
		if bucket := tx.ReadWriteBucket(signedWithdrawTxBucket); bucket != nil {
			if err := bucket.Delete(burnTxHash); err != nil {
				return err
			}
		}
		if bucket := tx.ReadWriteBucket(signedWithdrawTxMetaBucket); bucket != nil {
			if err := bucket.Delete(burnTxHash); err != nil {
				return err
			}
		}
		return nil
	})
}

// signedWithdrawTxStorage returns the store used by this node (tests may inject one).
func (n *neutrinoClient) signedWithdrawTxStorage() signedWithdrawTxStore {
	if n.signedTxs != nil {
		return n.signedTxs
	}
	return &walletSignedWithdrawTxStore{db: n.neutrinoCfg.Database}
}

// persistSignedWithdrawTx writes the final transaction bytes once per burn hash.
func (n *neutrinoClient) persistSignedWithdrawTx(burnTxHash []byte, tx *wire.MsgTx) error {
	if n == nil {
		return fmt.Errorf("signed withdraw tx: no bridge to persist the transaction")
	}
	if len(burnTxHash) == 0 {
		return fmt.Errorf("signed withdraw tx: empty burn tx hash")
	}
	if tx == nil {
		return fmt.Errorf("signed withdraw tx: nil transaction")
	}
	var buf bytes.Buffer
	buf.Grow(tx.SerializeSize())
	if err := tx.Serialize(&buf); err != nil {
		return fmt.Errorf("signed withdraw tx: serialize %s: %w", tx.TxHash(), err)
	}
	if err := n.signedWithdrawTxStorage().PutOnce(burnTxHash, buf.Bytes()); err != nil {
		return fmt.Errorf("signed withdraw tx: persist %s: %w", hex.EncodeToString(burnTxHash), err)
	}
	return nil
}

// persistSignedWithdrawTxWithMeta writes the tx bytes and its replay metadata. The raw tx is
// written idempotently once; metadata is overwritten so a replacement updates its facts.
func (n *neutrinoClient) persistSignedWithdrawTxWithMeta(burnTxHash []byte, tx *wire.MsgTx,
	meta *signedWithdrawReplayMeta) error {
	if err := n.persistSignedWithdrawTx(burnTxHash, tx); err != nil {
		return err
	}
	return n.persistSignedWithdrawTxMeta(burnTxHash, meta)
}

func (n *neutrinoClient) persistSignedWithdrawTxMeta(burnTxHash []byte, meta *signedWithdrawReplayMeta) error {
	if meta == nil {
		return nil
	}
	if len(burnTxHash) == 0 {
		return fmt.Errorf("signed withdraw tx: empty burn tx hash for metadata")
	}
	data, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("signed withdraw tx: encode metadata: %w", err)
	}
	if err := n.signedWithdrawTxStorage().PutMeta(burnTxHash, data); err != nil {
		return fmt.Errorf("signed withdraw tx: persist metadata for %s: %w", hex.EncodeToString(burnTxHash), err)
	}
	return nil
}

func (n *neutrinoClient) loadSignedWithdrawReplayMeta(burnTxHash []byte) (*signedWithdrawReplayMeta, error) {
	if n == nil || len(burnTxHash) == 0 {
		return nil, nil
	}
	raw, err := n.signedWithdrawTxStorage().GetMeta(burnTxHash)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	meta := &signedWithdrawReplayMeta{}
	if err := json.Unmarshal(raw, meta); err != nil {
		return nil, fmt.Errorf("decode signed withdraw metadata: %w", err)
	}
	return meta, nil
}

// persistSignedWithdrawTxBestEffort is called only after a successful broadcast. A failed
// write must not turn that broadcast into an error, but it leaves the node without a replay
// record, so it is logged at ERROR level.
func (n *neutrinoClient) persistSignedWithdrawTxBestEffort(burnTxHash []byte, tx *wire.MsgTx) {
	n.persistSignedWithdrawTxBestEffortWithMeta(burnTxHash, tx, nil)
}

func (n *neutrinoClient) persistSignedWithdrawTxBestEffortWithMeta(burnTxHash []byte, tx *wire.MsgTx,
	meta *signedWithdrawReplayMeta) {
	if err := n.persistSignedWithdrawTxWithMeta(burnTxHash, tx, meta); err != nil {
		btcTxid := ""
		if tx != nil {
			btcTxid = tx.TxHash().String()
		}
		log.Error("persistSignedWithdrawTx failed after broadcast: the signed tx will not be replayed if it is dropped",
			"burnTxHash", hex.EncodeToString(burnTxHash), "btcTxid", btcTxid, "err", err)
	}
}

// hasUnconfirmedSignedPayout reports whether a payout for this burn may already be live on
// the bitcoin network without being confirmed yet.
//
// Two traces count, both of which survive a process restart: the replay record (written
// right after a successful broadcast, before the withdraw state is updated) and the
// broadcasted withdraw state. A read error is returned so the caller can fail closed:
// being unable to prove "no signed payout" must never turn into a second payout.
func (n *neutrinoClient) hasUnconfirmedSignedPayout(burnTxHash []byte, state []byte) (bool, error) {
	if bytes.Equal(state, withdrawStatusSent) {
		return true, nil
	}
	raw, err := n.signedWithdrawTxStorage().Get(burnTxHash)
	if err != nil {
		return false, err
	}
	return len(raw) > 0, nil
}

// dropSignedWithdrawTx removes the replay record after the burn is confirmed. The
// signed-payment marker in signedPaymentBucket is intentionally left untouched.
func (n *neutrinoClient) dropSignedWithdrawTx(burnTxHash []byte) {
	if n == nil || len(burnTxHash) == 0 {
		return
	}
	if err := n.signedWithdrawTxStorage().Delete(burnTxHash); err != nil {
		log.Error("dropSignedWithdrawTx", "burnTxHash", hex.EncodeToString(burnTxHash), "err", err)
	}
}

// getAppliedWithdrawFeeRate 读取该 burn 已生效的提现费率。ok=false 表示还没有替换过。
// A database read or decode error is returned to the caller (fail-closed): treating it as
// "no record" would reset the fee-rate floor and allow re-signing at a lower rate.
func (n *neutrinoClient) getAppliedWithdrawFeeRate(burnTxHash []byte) (btcutil.Amount, bool, error) {
	if n == nil || n.neutrinoCfg.Database == nil || len(burnTxHash) == 0 {
		return 0, false, nil
	}
	var raw []byte
	err := walletdb.View(n.neutrinoCfg.Database, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket(withdrawBumpAppliedRateBucket)
		if bucket == nil {
			return nil
		}
		raw = bucket.Get(burnTxHash)
		return nil
	})
	if err != nil {
		log.Error("getAppliedWithdrawFeeRate", "burnTxHash", hex.EncodeToString(burnTxHash), "err", err)
		return 0, false, fmt.Errorf("read applied withdraw fee rate: %w", err)
	}
	if len(raw) == 0 {
		return 0, false, nil
	}
	rate, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || rate <= 0 {
		log.Error("getAppliedWithdrawFeeRate decode", "burnTxHash", hex.EncodeToString(burnTxHash), "err", err)
		return 0, false, fmt.Errorf("decode applied withdraw fee rate: %w", err)
	}
	return btcutil.Amount(rate), true, nil
}

func (n *neutrinoClient) setAppliedWithdrawFeeRate(burnTxHash []byte, rate btcutil.Amount) error {
	if n == nil || n.neutrinoCfg.Database == nil {
		return fmt.Errorf("withdraw bump rate store is not initialized")
	}
	return walletdb.Update(n.neutrinoCfg.Database, func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket(withdrawBumpAppliedRateBucket)
		if err != nil {
			return err
		}
		return bucket.Put(burnTxHash, []byte(strconv.FormatInt(int64(rate), 10)))
	})
}

// replaceSignedWithdrawTx 用加价后的版本覆盖重播记录。
//
// 这是唯一允许覆盖已签交易的入口，并保留单调校验：新费率必须严格高于 floorRate（调用方传入
// max(已生效费率, 链上原始费率)）。先写交易、再写费率：若中间失败，重试时旧费率仍会让本次替换
// 被接受并幂等重写，而不会出现"费率已抬高、交易还是旧版本"的窗口。
func (n *neutrinoClient) replaceSignedWithdrawTx(burnTxHash []byte, tx *wire.MsgTx,
	newRate, floorRate btcutil.Amount, meta ...*signedWithdrawReplayMeta) error {

	if n == nil {
		return fmt.Errorf("signed withdraw tx: no bridge to persist the transaction")
	}
	if len(burnTxHash) == 0 || tx == nil {
		return fmt.Errorf("signed withdraw tx: empty burn hash or nil transaction")
	}
	if newRate < floorRate+1 {
		return fmt.Errorf("signed withdraw tx: replacement fee rate %d is not above the applied rate %d",
			newRate, floorRate)
	}
	var buf bytes.Buffer
	buf.Grow(tx.SerializeSize())
	if err := tx.Serialize(&buf); err != nil {
		return fmt.Errorf("signed withdraw tx: serialize %s: %w", tx.TxHash(), err)
	}
	if err := n.signedWithdrawTxStorage().Replace(burnTxHash, buf.Bytes()); err != nil {
		return fmt.Errorf("signed withdraw tx: replace %s: %w", hex.EncodeToString(burnTxHash), err)
	}
	if len(meta) > 0 && meta[0] != nil {
		if err := n.persistSignedWithdrawTxMeta(burnTxHash, meta[0]); err != nil {
			return err
		}
	}
	if err := n.setAppliedWithdrawFeeRate(burnTxHash, newRate); err != nil {
		return fmt.Errorf("signed withdraw tx: persist applied fee rate %d for %s: %w",
			newRate, hex.EncodeToString(burnTxHash), err)
	}
	return nil
}

// saveSignedWithdrawInputAmounts 记录上一版已签交易的输入金额（供下一次加价下发给签名节点）。
func (n *neutrinoClient) saveSignedWithdrawInputAmounts(burnTxHash []byte, amounts []int64) error {
	if n == nil || n.neutrinoCfg.Database == nil {
		return fmt.Errorf("signed withdraw input amounts store is not initialized")
	}
	parts := make([]string, 0, len(amounts))
	for _, amount := range amounts {
		parts = append(parts, strconv.FormatInt(amount, 10))
	}
	raw := []byte(strings.Join(parts, ","))
	return walletdb.Update(n.neutrinoCfg.Database, func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket(withdrawSignedInputAmountsBucket)
		if err != nil {
			return err
		}
		return bucket.Put(burnTxHash, raw)
	})
}

// loadSignedWithdrawInputAmounts 读回上一版已签交易的输入金额。缺失/损坏返回 false。
func (n *neutrinoClient) loadSignedWithdrawInputAmounts(burnTxHash []byte) ([]int64, bool) {
	if n == nil || n.neutrinoCfg.Database == nil || len(burnTxHash) == 0 {
		return nil, false
	}
	var raw []byte
	err := walletdb.View(n.neutrinoCfg.Database, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket(withdrawSignedInputAmountsBucket)
		if bucket == nil {
			return nil
		}
		raw = bucket.Get(burnTxHash)
		return nil
	})
	if err != nil {
		log.Error("loadSignedWithdrawInputAmounts", "burnTxHash", hex.EncodeToString(burnTxHash), "err", err)
		return nil, false
	}
	if len(raw) == 0 {
		return nil, false
	}
	parts := strings.Split(string(raw), ",")
	amounts := make([]int64, 0, len(parts))
	for _, part := range parts {
		amount, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			log.Error("loadSignedWithdrawInputAmounts decode", "burnTxHash", hex.EncodeToString(burnTxHash), "err", err)
			return nil, false
		}
		amounts = append(amounts, amount)
	}
	return amounts, true
}

// signedTxReplayEligible reports whether a burn's local state still allows rebroadcasting.
// Empty state means the broadcast happened but the state write did not, so the signed tx is
// still replayable. Every other non-"broadcasted" state is terminal for replay purposes
// (confirmed, unrecoverable, unlock-*, abandoning).
func signedTxReplayEligible(state []byte) bool {
	if len(state) == 0 {
		return true
	}
	return bytes.Equal(state, withdrawStatusSent)
}

// broadcastErrorIsAlreadyKnown reports errors that mean "the node already has this tx"
// (mempool or chain). Those are the expected outcome of a periodic rebroadcast.
func broadcastErrorIsAlreadyKnown(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	// Specific "node already has this tx" messages only (never a generic "already" match).
	for _, marker := range []string{
		"txn-already-known",
		"txn-already-in-mempool",
		"already have transaction",
		"transaction already exists",
		"transaction already in the mempool",
		"transaction already in block chain",
		"already-in-chain",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// pendingWithdrawByBurnHash finds the in-memory pending entry for a burn.
func (b *btcWallet) pendingWithdrawByBurnHash(burnTxHash []byte) *btcPendingTx {
	b.pendingMu.RLock()
	defer b.pendingMu.RUnlock()
	for _, pending := range b.pendingTxs {
		if pending == nil || pending.tx == nil {
			continue
		}
		if pending.txType == transactionTypeWithdraw && bytes.Equal(pending.chain33WithdrawTxHash, burnTxHash) {
			return pending
		}
	}
	return nil
}

// signedWithdrawTxForReplay prefers the in-memory pending transaction (it is the one the
// wallet is already tracking) and falls back to the persisted bytes after a restart.
func signedWithdrawTxForReplay(pending *btcPendingTx, raw []byte) (*wire.MsgTx, error) {
	if pending != nil && pending.tx != nil {
		return pending.tx, nil
	}
	var tx wire.MsgTx
	if err := tx.Deserialize(bytes.NewReader(raw)); err != nil {
		return nil, fmt.Errorf("decode persisted signed withdraw tx: %w", err)
	}
	return &tx, nil
}

// replaySignedWithdrawTxs rebroadcasts every signed withdrawal that has not been confirmed.
// It is driven by persisted records, so it also works after a process restart when the
// in-memory pending map is empty. The transaction bytes are never modified.
func (b *btcWallet) replaySignedWithdrawTxs() {
	if b == nil || b.client == nil {
		return
	}
	if b.client.signedTxs == nil && b.client.neutrinoCfg.Database == nil {
		return
	}
	records, err := b.client.signedWithdrawTxStorage().All()
	if err != nil {
		log.Error("replaySignedWithdrawTxs read records", "err", err)
		return
	}
	for burnKey, raw := range records {
		burnTxHash := []byte(burnKey)
		state := b.client.getWithdrawState(burnTxHash)
		if !signedTxReplayEligible(state) {
			// Confirmation is the only state after which the replay record has no
			// purpose. Other terminal states keep the record for observability.
			if bytes.Equal(state, withdrawStatusConfirmed) {
				b.client.dropSignedWithdrawTx(burnTxHash)
			}
			continue
		}

		pending := b.pendingWithdrawByBurnHash(burnTxHash)
		if pending != nil && (pending.blockHeight > 0 || pending.confirmations > 0) {
			// The tx is already in a block: do not replay. Keep the record until the burn
			// reaches the locally confirmed state, so the exact bytes remain available
			// through the confirmation window (including a shallow reorg).
			log.Debug("replaySignedWithdrawTxs tx already confirmed by height, skip",
				"burnTxHash", burnKey, "btcTxid", pending.txHash.String())
			continue
		}

		tx, err := signedWithdrawTxForReplay(pending, raw)
		if err != nil {
			log.Error("replaySignedWithdrawTxs decode record", "burnTxHash", burnKey, "err", err)
			continue
		}
		btcTxid := tx.TxHash()
		err = b.sendRawTransaction(tx)
		switch {
		case err == nil:
			log.Debug("replaySignedWithdrawTxs rebroadcast", "burnTxHash", burnKey, "btcTxid", btcTxid.String())
			b.recordReplayNativeWithdrawBroadcast(burnTxHash, tx, btcTxid.String())
		case broadcastErrorIsAlreadyKnown(err):
			log.Debug("replaySignedWithdrawTxs already known to the node",
				"burnTxHash", burnKey, "btcTxid", btcTxid.String(), "err", err)
			b.recordReplayNativeWithdrawBroadcast(burnTxHash, tx, btcTxid.String())
		default:
			log.Warn("replaySignedWithdrawTxs rebroadcast failed",
				"burnTxHash", burnKey, "btcTxid", btcTxid.String(), "err", err)
		}
	}
}

// decodeSignedWithdrawTx is a small helper used by tests and diagnostics.
func decodeSignedWithdrawTx(raw []byte) (*wire.MsgTx, error) {
	var tx wire.MsgTx
	if err := tx.Deserialize(bytes.NewReader(raw)); err != nil {
		return nil, err
	}
	return &tx, nil
}
