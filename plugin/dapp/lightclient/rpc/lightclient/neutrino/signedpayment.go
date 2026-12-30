package neutrino

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcwallet/walletdb"
)

// signedPaymentBucket 持久记录"该 burn 已经产出过付款签名"。
//
// 为什么需要它：原先判断"有没有签过付款"只能看 withdraw state 的 sent/confirmed，而这两个状态
// 是在**广播成功之后**才写的——签名成功但广播失败（或进程在两者之间退出）时，本地没有任何
// 痕迹。放弃提现（Unlock）会因此把一笔已经存在签名的提现退回，签名交易一旦落地就是双付。
// 本记录在签名成功之后、返回/广播之前写入，作为"这笔不能再解锁"的后验事实。
//
// 它只写一次、永不清除：清除它等于抹掉"曾经签过"的证据。
//
// 除 burn 级存在标记（遗留形态，值 "signed"）外，RGB20 提现签名还记录本轮实际核对并签名的
// 付款材料 (btcTxid, consignmentHash)，供后续确认签名（thresholdSig）验证"只对验证过的放款签名"。
// 同一 burn 可以有多组不同记录（加价/重建后的多笔放款都签过），每条都永久保留。
var signedPaymentBucket = []byte("rgbx-signed-payment")

const (
	signedPaymentMarker = "signed"
	// signedPayoutKeyPrefix 前缀 + burn(32B) + btcTxid(32B) + consignmentHash(32B)。
	signedPayoutKeyPrefix = "p:"
	signedPayoutKeyLen    = 2 + 32 + 32 + 32
)

// signedPayoutRecord 是一次 RGB20 提现 PSBT 签名轮次实际验证并签名的付款材料，
// 以及该轮选定的签名节点集合（后续确认签名必须复用同一集合）。
type signedPayoutRecord struct {
	BtcTxid         []byte
	ConsignmentHash []byte
	Signers         []string
}

// signedPaymentKV 是持久记录的读写面。生产用 walletdb（与 withdraw state 同一引擎），
// 单测注入错误实现以验证 fail-closed。
type signedPaymentKV interface {
	Has(burnTxHash []byte) (bool, error)
	// PutOnce 幂等：已存在时不重复写。
	PutOnce(burnTxHash []byte) error
	// PutSignedPayout 幂等记录一组已签名的 (burn, btcTxid, consignmentHash) 付款材料与
	// 本轮签名节点集合 signers，同时写 burn 级存在标记（保证 Unlock 拒签语义覆盖该 burn）。
	PutSignedPayout(burnTxHash, btcTxid, consignmentHash []byte, signers []string) error
	// SignedPayouts 返回该 burn 已记录的全部付款材料（可能为多组）。
	SignedPayouts(burnTxHash []byte) ([]signedPayoutRecord, error)
}

type walletSignedPaymentKV struct {
	db walletdb.DB
}

func signedPayoutKey(burnTxHash, btcTxid, consignmentHash []byte) []byte {
	key := make([]byte, 0, signedPayoutKeyLen)
	key = append(key, signedPayoutKeyPrefix...)
	key = append(key, burnTxHash...)
	key = append(key, btcTxid...)
	key = append(key, consignmentHash...)
	return key
}

func validateSignedPayoutMaterial(burnTxHash, btcTxid, consignmentHash []byte) error {
	if len(burnTxHash) != rtypes.OperationIDLen {
		return fmt.Errorf("signed payout: burn tx hash must be %d bytes, got %d", rtypes.OperationIDLen, len(burnTxHash))
	}
	if len(btcTxid) != rtypes.OperationIDLen {
		return fmt.Errorf("signed payout: btc txid must be %d bytes, got %d", rtypes.OperationIDLen, len(btcTxid))
	}
	if len(consignmentHash) != rtypes.ConsignmentHashLen {
		return fmt.Errorf("signed payout: consignment hash must be %d bytes, got %d",
			rtypes.ConsignmentHashLen, len(consignmentHash))
	}
	return nil
}

func (w *walletSignedPaymentKV) Has(burnTxHash []byte) (bool, error) {
	if w == nil || w.db == nil {
		return false, fmt.Errorf("signed payment store is not initialized")
	}
	var found bool
	err := walletdb.View(w.db, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket(signedPaymentBucket)
		if bucket == nil {
			return nil
		}
		found = bucket.Get(burnTxHash) != nil
		return nil
	})
	return found, err
}

func (w *walletSignedPaymentKV) PutOnce(burnTxHash []byte) error {
	if w == nil || w.db == nil {
		return fmt.Errorf("signed payment store is not initialized")
	}
	return walletdb.Update(w.db, func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket(signedPaymentBucket)
		if err != nil {
			return err
		}
		if bucket.Get(burnTxHash) != nil {
			return nil
		}
		return bucket.Put(burnTxHash, []byte(signedPaymentMarker))
	})
}

func (w *walletSignedPaymentKV) PutSignedPayout(burnTxHash, btcTxid, consignmentHash []byte, signers []string) error {
	if w == nil || w.db == nil {
		return fmt.Errorf("signed payment store is not initialized")
	}
	if err := validateSignedPayoutMaterial(burnTxHash, btcTxid, consignmentHash); err != nil {
		return err
	}
	encodedSigners, err := json.Marshal(signers)
	if err != nil {
		return fmt.Errorf("signed payout: encode signers: %w", err)
	}
	return walletdb.Update(w.db, func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket(signedPaymentBucket)
		if err != nil {
			return err
		}
		if bucket.Get(burnTxHash) == nil {
			if err := bucket.Put(burnTxHash, []byte(signedPaymentMarker)); err != nil {
				return err
			}
		}
		key := signedPayoutKey(burnTxHash, btcTxid, consignmentHash)
		existing := bucket.Get(key)
		if existing == nil {
			return bucket.Put(key, encodedSigners)
		}
		// Upgrade a legacy value (empty or the burn-level "signed" marker) to the encoded
		// signer set; any other existing record is kept as-is (idempotent).
		if len(signers) > 0 && (len(existing) == 0 || string(existing) == signedPaymentMarker) {
			return bucket.Put(key, encodedSigners)
		}
		return nil
	})
}

func (w *walletSignedPaymentKV) SignedPayouts(burnTxHash []byte) ([]signedPayoutRecord, error) {
	if w == nil || w.db == nil {
		return nil, fmt.Errorf("signed payment store is not initialized")
	}
	if len(burnTxHash) != rtypes.OperationIDLen {
		return nil, fmt.Errorf("signed payout: burn tx hash must be %d bytes, got %d",
			rtypes.OperationIDLen, len(burnTxHash))
	}
	prefix := append([]byte(signedPayoutKeyPrefix), burnTxHash...)
	var out []signedPayoutRecord
	err := walletdb.View(w.db, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket(signedPaymentBucket)
		if bucket == nil {
			return nil
		}
		return bucket.ForEach(func(k, v []byte) error {
			if len(k) != signedPayoutKeyLen || !bytes.HasPrefix(k, prefix) {
				return nil
			}
			rec := signedPayoutRecord{
				BtcTxid:         append([]byte(nil), k[2+rtypes.OperationIDLen:2+rtypes.OperationIDLen+rtypes.OperationIDLen]...),
				ConsignmentHash: append([]byte(nil), k[signedPayoutKeyLen-rtypes.ConsignmentHashLen:]...),
			}
			// Legacy records (and burn-level markers) carry "signed" or an empty value and have
			// no recorded signer set.
			if len(v) > 0 && string(v) != signedPaymentMarker {
				if err := json.Unmarshal(v, &rec.Signers); err != nil {
					return fmt.Errorf("signed payout: decode signers for key %x: %w", k, err)
				}
			}
			out = append(out, rec)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if c := bytes.Compare(out[i].BtcTxid, out[j].BtcTxid); c != 0 {
			return c < 0
		}
		return bytes.Compare(out[i].ConsignmentHash, out[j].ConsignmentHash) < 0
	})
	return out, nil
}

// signedPaymentStore 返回本节点使用的记录存储（测试可注入 n.signedPayments）。
func (n *neutrinoClient) signedPaymentStore() signedPaymentKV {
	if n.signedPayments != nil {
		return n.signedPayments
	}
	return &walletSignedPaymentKV{db: n.neutrinoCfg.Database}
}

// markSignedPaymentInMemory 记录本进程已经为某笔 burn 产出过签名（持久化失败时的兜底）。
func (n *neutrinoClient) markSignedPaymentInMemory(burnTxHash []byte) {
	n.signedPaymentMu.Lock()
	defer n.signedPaymentMu.Unlock()
	if n.signedPaymentMem == nil {
		n.signedPaymentMem = make(map[string]struct{})
	}
	n.signedPaymentMem[string(burnTxHash)] = struct{}{}
}

func (n *neutrinoClient) signedPaymentInMemory(burnTxHash []byte) bool {
	n.signedPaymentMu.Lock()
	defer n.signedPaymentMu.Unlock()
	_, ok := n.signedPaymentMem[string(burnTxHash)]
	return ok
}

func copySigners(signers []string) []string {
	if signers == nil {
		return nil
	}
	return append([]string(nil), signers...)
}

func (n *neutrinoClient) markSignedPayoutInMemory(burnTxHash, btcTxid, consignmentHash []byte, signers []string) {
	n.signedPaymentMu.Lock()
	defer n.signedPaymentMu.Unlock()
	if n.signedPayoutMem == nil {
		n.signedPayoutMem = make(map[string][]signedPayoutRecord)
	}
	key := string(burnTxHash)
	for i := range n.signedPayoutMem[key] {
		rec := &n.signedPayoutMem[key][i]
		if bytes.Equal(rec.BtcTxid, btcTxid) && bytes.Equal(rec.ConsignmentHash, consignmentHash) {
			if len(rec.Signers) == 0 && len(signers) > 0 {
				rec.Signers = copySigners(signers)
			}
			return
		}
	}
	n.signedPayoutMem[key] = append(n.signedPayoutMem[key], signedPayoutRecord{
		BtcTxid:         append([]byte(nil), btcTxid...),
		ConsignmentHash: append([]byte(nil), consignmentHash...),
		Signers:         copySigners(signers),
	})
}

func (n *neutrinoClient) signedPayoutInMemory(burnTxHash, btcTxid, consignmentHash []byte) bool {
	n.signedPaymentMu.Lock()
	defer n.signedPaymentMu.Unlock()
	for _, rec := range n.signedPayoutMem[string(burnTxHash)] {
		if bytes.Equal(rec.BtcTxid, btcTxid) && bytes.Equal(rec.ConsignmentHash, consignmentHash) {
			return true
		}
	}
	return false
}

// signedPayoutSignersInMemory returns the in-memory fallback record's signer set for an exact
// (burn, btcTxid, consignmentHash) triple. found is true whenever a matching record exists.
func (n *neutrinoClient) signedPayoutSignersInMemory(burnTxHash, btcTxid, consignmentHash []byte) ([]string, bool) {
	n.signedPaymentMu.Lock()
	defer n.signedPaymentMu.Unlock()
	for _, rec := range n.signedPayoutMem[string(burnTxHash)] {
		if bytes.Equal(rec.BtcTxid, btcTxid) && bytes.Equal(rec.ConsignmentHash, consignmentHash) {
			return copySigners(rec.Signers), true
		}
	}
	return nil, false
}

// recordSignedPayment 在签名成功之后落盘。**调用方必须在返回/广播签名之前调用它，并传播错误**：
// 写失败时签名不得离开本节点（fail-closed）。
//
// 无论落盘成功与否都会在本进程内留下标记：落盘失败时签名可能已经产生（例如签名节点的分片
// 已通过协议交换），此时至少保证本进程之后拒绝该 burn 的 Unlock。
func (n *neutrinoClient) recordSignedPayment(burnTxHash []byte) error {
	if len(burnTxHash) == 0 {
		return fmt.Errorf("signed payment: empty burn tx hash")
	}
	n.markSignedPaymentInMemory(burnTxHash)
	if err := n.signedPaymentStore().PutOnce(burnTxHash); err != nil {
		return fmt.Errorf("signed payment: persist %s: %w", hex.EncodeToString(burnTxHash), err)
	}
	return nil
}

// recordSignedPaymentWithPayout 在 RGB20 提现签名成功之后落盘本轮实际验证并签名的付款材料。
// 与 recordSignedPayment 同一顺序/语义：写失败返回错误（调用方不得释放签名）；进程内兜底照写。
func (n *neutrinoClient) recordSignedPaymentWithPayout(burnTxHash, btcTxid, consignmentHash []byte,
	signers []string) error {
	if err := validateSignedPayoutMaterial(burnTxHash, btcTxid, consignmentHash); err != nil {
		return err
	}
	if len(signers) == 0 {
		return fmt.Errorf("signed payout: missing signer set for burn %s", hex.EncodeToString(burnTxHash))
	}
	n.markSignedPaymentInMemory(burnTxHash)
	n.markSignedPayoutInMemory(burnTxHash, btcTxid, consignmentHash, signers)
	if err := n.signedPaymentStore().PutSignedPayout(burnTxHash, btcTxid, consignmentHash, signers); err != nil {
		return fmt.Errorf("signed payout: persist %s: %w", hex.EncodeToString(burnTxHash), err)
	}
	return nil
}

// hasSignedPayment 报告该 burn 是否已产出过付款签名。
//
// 判据 = 进程内标记 OR 持久记录。读失败一律按"已签名"处理（fail-closed）：
// 无法证明没有签名时，绝不能允许解锁。
func (n *neutrinoClient) hasSignedPayment(burnTxHash []byte) bool {
	if len(burnTxHash) == 0 {
		return true
	}
	if n.signedPaymentInMemory(burnTxHash) {
		return true
	}
	signed, err := n.signedPaymentStore().Has(burnTxHash)
	if err != nil {
		log.Error("hasSignedPayment read failed, treating as signed",
			"burnTxHash", hex.EncodeToString(burnTxHash), "err", err)
		return true
	}
	return signed
}

// hasSignedPayout 报告本节点是否记录了**完全相同**的 (burn, btcTxid, consignmentHash)
// 已签名付款材料。写失败后的进程内兜底也算记录；读失败按"没有"拒绝（确认签名 fail-closed）。
// 只有遗留 burn 级标记（无 payout 记录）一律返回 false，不能用于确认签名。
func (n *neutrinoClient) hasSignedPayout(burnTxHash, btcTxid, consignmentHash []byte) (bool, error) {
	_, found, err := n.signedPayoutSigners(burnTxHash, btcTxid, consignmentHash)
	return found, err
}

// signedPayoutSigners returns the exact-triple signed payout record's signer set and whether
// the record exists. A stored record without signers (legacy "signed" value) still counts as
// found (found=true, signers empty); if an in-memory fallback record exists with signers, those
// are returned instead. Read errors are propagated (callers fail closed).
func (n *neutrinoClient) signedPayoutSigners(burnTxHash, btcTxid, consignmentHash []byte) ([]string, bool, error) {
	if err := validateSignedPayoutMaterial(burnTxHash, btcTxid, consignmentHash); err != nil {
		return nil, false, err
	}
	records, err := n.signedPaymentStore().SignedPayouts(burnTxHash)
	if err != nil {
		return nil, false, err
	}
	for _, rec := range records {
		if bytes.Equal(rec.BtcTxid, btcTxid) && bytes.Equal(rec.ConsignmentHash, consignmentHash) {
			if len(rec.Signers) > 0 {
				return copySigners(rec.Signers), true, nil
			}
			if memSigners, ok := n.signedPayoutSignersInMemory(burnTxHash, btcTxid, consignmentHash); ok &&
				len(memSigners) > 0 {
				return memSigners, true, nil
			}
			return nil, true, nil
		}
	}
	memSigners, ok := n.signedPayoutSignersInMemory(burnTxHash, btcTxid, consignmentHash)
	if ok {
		return memSigners, true, nil
	}
	return nil, false, nil
}

// paymentSignatureMayExist 汇总两条"付款签名可能已经存在"的证据：
//   - 新增的持久记录（签名成功即写，覆盖"签名成功但广播失败"的窗口）；
//   - 旧版本的 withdraw state（sent / confirmed，覆盖升级前已经广播过的提现）。
//
// 任一条成立就不允许放弃提现，也不允许该节点再参与 Unlock 组签名。
func paymentSignatureMayExist(signedRecord bool, state []byte) bool {
	return signedRecord || withdrawHasPaymentSignature(state)
}

// recordSignerPayment 是**每个参与付款签名的节点**（协调者与签名节点）在签名成功之后、
// 把结果视为可用之前必须通过的落盘关卡。写失败 ⇒ 返回错误，调用方不得报告签名成功。
//
// 为什么每个节点都要写：解锁的安全性来自门限交集——付款签名用了 t 个节点，解锁也要 t 个节点，
// n=4/t=3 时两个集合至少交 2。只有交集中的节点各自持有"我签过这笔付款"的证据并在 Unlock 轮次
// 拒签，解锁才凑不齐门限。只写在协调者一处时，协调者丢库/换机/作恶即可绕过。
func (t *tssService) recordSignerPayment(burnTxHash []byte) error {
	if t == nil || t.client == nil {
		return fmt.Errorf("signed payment: no bridge to persist the record")
	}
	if err := t.client.recordSignedPayment(burnTxHash); err != nil {
		return fmt.Errorf("signed payment: refuse to release the signing result: %w", err)
	}
	return nil
}

// recordSignerPayout 是 RGB20 提现付款签名的落盘关卡：记录本轮验证并签名的付款材料。
func (t *tssService) recordSignerPayout(burnTxHash, btcTxid, consignmentHash []byte, signers []string) error {
	if t == nil || t.client == nil {
		return fmt.Errorf("signed payout: no bridge to persist the record")
	}
	if err := t.client.recordSignedPaymentWithPayout(burnTxHash, btcTxid, consignmentHash, signers); err != nil {
		return fmt.Errorf("signed payout: refuse to release the signing result: %w", err)
	}
	return nil
}

// signAndRecordOnParticipant 执行一轮签名，并在成功之后、返回成功之前落盘记录。
// 签名失败不写记录；落盘失败则整个调用失败（调用方不得把签名结果当成可用）。
func (t *tssService) signAndRecordOnParticipant(burnTxHash []byte, sign func() error) error {
	if err := sign(); err != nil {
		return err
	}
	return t.recordSignerPayment(burnTxHash)
}

// signAndRecordPayoutOnParticipant 同 signAndRecordOnParticipant，额外记录本轮付款材料。
func (t *tssService) signAndRecordPayoutOnParticipant(burnTxHash, btcTxid, consignmentHash []byte,
	signers []string, sign func() error) error {
	if err := sign(); err != nil {
		return err
	}
	return t.recordSignerPayout(burnTxHash, btcTxid, consignmentHash, signers)
}

// ensureNoPaymentSignature 是签名节点在 Unlock 轮次的门：本节点只要产出过该 burn 的付款签名，
// 就拒绝参与解锁组签名（否则门限交集安全性被破坏，可能双花）。
func (t *tssService) ensureNoPaymentSignature(burnTxHash []byte) error {
	if t == nil || t.client == nil {
		return fmt.Errorf("unlock sign refused: no bridge to read the signed-payment record")
	}
	if paymentSignatureMayExist(t.client.hasSignedPayment(burnTxHash), t.client.getWithdrawState(burnTxHash)) {
		return fmt.Errorf("unlock sign refused: this node already produced a payment signature for %s",
			hex.EncodeToString(burnTxHash))
	}
	return nil
}
