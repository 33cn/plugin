package neutrino

import (
	"bytes"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// 签名节点侧的落盘关卡：每个参与付款签名的节点在签名成功之后、报告成功之前写记录；
// 写失败不得把签名结果当成可用；持有记录的节点必须拒绝同一 burn 的 Unlock 组签名。

type memSignedPaymentStore struct {
	signed        map[string]bool
	payouts       map[string][]signedPayoutRecord
	putErr        error
	hasErr        error
	putPayoutErr  error
	readPayoutErr error
}

func (m *memSignedPaymentStore) Has(burnTxHash []byte) (bool, error) {
	if m.hasErr != nil {
		return false, m.hasErr
	}
	return m.signed[string(burnTxHash)], nil
}

func (m *memSignedPaymentStore) PutOnce(burnTxHash []byte) error {
	if m.putErr != nil {
		return m.putErr
	}
	if m.signed == nil {
		m.signed = make(map[string]bool)
	}
	m.signed[string(burnTxHash)] = true
	return nil
}

func (m *memSignedPaymentStore) PutSignedPayout(burnTxHash, btcTxid, consignmentHash []byte) error {
	if m.putPayoutErr != nil {
		return m.putPayoutErr
	}
	if err := validateSignedPayoutMaterial(burnTxHash, btcTxid, consignmentHash); err != nil {
		return err
	}
	if m.signed == nil {
		m.signed = make(map[string]bool)
	}
	m.signed[string(burnTxHash)] = true
	if m.payouts == nil {
		m.payouts = make(map[string][]signedPayoutRecord)
	}
	key := string(burnTxHash)
	for _, rec := range m.payouts[key] {
		if bytes.Equal(rec.BtcTxid, btcTxid) && bytes.Equal(rec.ConsignmentHash, consignmentHash) {
			return nil
		}
	}
	m.payouts[key] = append(m.payouts[key], signedPayoutRecord{
		BtcTxid:         append([]byte(nil), btcTxid...),
		ConsignmentHash: append([]byte(nil), consignmentHash...),
	})
	return nil
}

func (m *memSignedPaymentStore) SignedPayouts(burnTxHash []byte) ([]signedPayoutRecord, error) {
	if m.readPayoutErr != nil {
		return nil, m.readPayoutErr
	}
	recs := m.payouts[string(burnTxHash)]
	out := make([]signedPayoutRecord, 0, len(recs))
	for _, rec := range recs {
		out = append(out, signedPayoutRecord{
			BtcTxid:         append([]byte(nil), rec.BtcTxid...),
			ConsignmentHash: append([]byte(nil), rec.ConsignmentHash...),
		})
	}
	return out, nil
}

// Test_signerRecordsPaymentBeforeReportingSuccess 签名成功 ⇒ 记录已写、handler 才报告成功；
// 该节点随后 hasSignedPayment 为真。
func Test_signerRecordsPaymentBeforeReportingSuccess(t *testing.T) {
	n := &neutrinoClient{signedPayments: &memSignedPaymentStore{}}
	tss := &tssService{client: n}
	burn := []byte("burn-hash")

	signed := false
	released := false
	err := tss.signAndRecordOnParticipant(burn, func() error {
		signed = true
		return nil
	})
	if err == nil {
		released = true
	}
	require.NoError(t, err)
	require.True(t, signed, "the signing round must have run")
	require.True(t, released, "success is reported only after the record is persisted")
	require.True(t, n.hasSignedPayment(burn), "the signer node must hold its own record")
}

// Test_signerRecordFailureDoesNotReleaseSignature 写失败 ⇒ handler 不报告成功（不释放签名结果）。
func Test_signerRecordFailureDoesNotReleaseSignature(t *testing.T) {
	n := &neutrinoClient{signedPayments: &memSignedPaymentStore{putErr: errors.New("disk full")}}
	tss := &tssService{client: n}
	burn := []byte("burn-hash")

	released := false
	err := tss.signAndRecordOnParticipant(burn, func() error { return nil })
	if err == nil {
		released = true
	}
	require.ErrorContains(t, err, "disk full")
	require.False(t, released, "a signature whose record could not be persisted must not be released")
	// Even though the durable write failed, this process must still refuse an unlock for the burn.
	require.True(t, n.hasSignedPayment(burn), "in-memory fail-safe after a failed durable write")
	require.ErrorContains(t, tss.ensureNoPaymentSignature(burn), "already produced a payment signature")
}

// Test_signerSigningFailureDoesNotWriteRecord 签名轮次失败 ⇒ 不写记录（失败签名不得让节点
// 永久拒绝后续合法的 Unlock）。
func Test_signerSigningFailureDoesNotWriteRecord(t *testing.T) {
	n := &neutrinoClient{signedPayments: &memSignedPaymentStore{}}
	tss := &tssService{client: n}
	burn := []byte("burn-hash")

	err := tss.signAndRecordOnParticipant(burn, func() error { return errors.New("signing round failed") })
	require.ErrorContains(t, err, "signing round failed")
	require.False(t, n.hasSignedPayment(burn))
}

// Test_signerRefusesUnlockAfterPaymentSignature 门限交集安全：本节点签过付款 ⇒ 拒绝 Unlock；
// 未签过 ⇒ 允许参与。
func Test_signerRefusesUnlockAfterPaymentSignature(t *testing.T) {
	burn := []byte("burn-hash")

	signed := &neutrinoClient{signedPayments: &memSignedPaymentStore{signed: map[string]bool{string(burn): true}}}
	err := (&tssService{client: signed}).ensureNoPaymentSignature(burn)
	require.ErrorContains(t, err, "already produced a payment signature")

	clean := &neutrinoClient{signedPayments: &memSignedPaymentStore{}}
	require.NoError(t, (&tssService{client: clean}).ensureNoPaymentSignature(burn))
}

func testPayoutBytes(t *testing.T) (burn, txidA, txidB, consA, consB []byte) {
	t.Helper()
	return bytes.Repeat([]byte{0x01}, 32), bytes.Repeat([]byte{0x02}, 32),
		bytes.Repeat([]byte{0x03}, 32), bytes.Repeat([]byte{0x04}, 32), bytes.Repeat([]byte{0x05}, 32)
}

// Test_signedPayout_recordsMultiplePairsAndExactMatch pins the F1 record semantics: multiple
// distinct (btcTxid, consignmentHash) pairs per burn are retained; only an exact triple matches;
// a legacy burn-only marker never matches a payout record.
func Test_signedPayout_recordsMultiplePairsAndExactMatch(t *testing.T) {
	burn, txidA, txidB, consA, consB := testPayoutBytes(t)
	store := &memSignedPaymentStore{}
	n := &neutrinoClient{signedPayments: store}

	// Legacy marker only: Has is true (Unlock refusal) but no payout record matches.
	require.NoError(t, n.recordSignedPayment(burn))
	require.True(t, n.hasSignedPayment(burn))
	ok, err := n.hasSignedPayout(burn, txidA, consA)
	require.NoError(t, err)
	require.False(t, ok, "legacy marker alone cannot authorize confirm signing")

	require.NoError(t, n.recordSignedPaymentWithPayout(burn, txidA, consA))
	require.NoError(t, n.recordSignedPaymentWithPayout(burn, txidB, consB))
	// Idempotent re-record does not duplicate.
	require.NoError(t, n.recordSignedPaymentWithPayout(burn, txidA, consA))

	for _, tc := range []struct {
		name                    string
		btcTxid, consignmentHsh []byte
		want                    bool
	}{
		{"first pair", txidA, consA, true},
		{"second pair", txidB, consB, true},
		{"wrong txid", txidB, consA, false},
		{"wrong consignment", txidA, consB, false},
		{"other burn", txidA, consA, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := burn
			if tc.name == "other burn" {
				b = bytes.Repeat([]byte{0x99}, 32)
			}
			ok, err := n.hasSignedPayout(b, tc.btcTxid, tc.consignmentHsh)
			require.NoError(t, err)
			require.Equal(t, tc.want, ok)
		})
	}
	require.True(t, n.hasSignedPayment(burn))
	require.Len(t, store.payouts[string(burn)], 2)
}

// Test_signedPayout_readErrorFailsClosed: a signed-payout read error refuses confirm signing.
func Test_signedPayout_readErrorFailsClosed(t *testing.T) {
	burn, txid, _, cons, _ := testPayoutBytes(t)
	store := &memSignedPaymentStore{readPayoutErr: errors.New("storage read failed")}
	n := &neutrinoClient{signedPayments: store}
	_, err := n.hasSignedPayout(burn, txid, cons)
	require.ErrorContains(t, err, "storage read failed")

	// Signer handler refuses on read error too.
	ts := &tssService{client: n}
	_, err = ts.client.hasSignedPayout(burn, txid, cons)
	require.ErrorContains(t, err, "storage read failed")
}

// Test_signedPayout_participantWriteFailureDoesNotReleaseSignature mirrors the signed-payment
// gate: a failed durable payout write fails the call and must not release the signing result.
func Test_signedPayout_participantWriteFailureDoesNotReleaseSignature(t *testing.T) {
	burn, txid, _, cons, _ := testPayoutBytes(t)
	n := &neutrinoClient{signedPayments: &memSignedPaymentStore{putPayoutErr: errors.New("disk full")}}
	tss := &tssService{client: n}

	signed := false
	err := tss.signAndRecordPayoutOnParticipant(burn, txid, cons, func() error {
		signed = true
		return nil
	})
	require.True(t, signed)
	require.ErrorContains(t, err, "disk full")
	// In-process fail-safe still remembers both the burn and the exact payout pair.
	require.True(t, n.hasSignedPayment(burn))
	ok, rerr := n.hasSignedPayout(burn, txid, cons)
	require.NoError(t, rerr)
	require.True(t, ok)
	require.ErrorContains(t, tss.ensureNoPaymentSignature(burn), "already produced a payment signature")

	// Length validation fails before writing.
	clean := &neutrinoClient{signedPayments: &memSignedPaymentStore{}}
	require.Error(t, clean.recordSignedPaymentWithPayout(burn, txid, cons[:31]))
}

// Test_signedPayout_persistAndReload: payout records survive a walletdb reopen (restart).
func Test_signedPayout_persistAndReload(t *testing.T) {
	dir := t.TempDir()
	_, db, err := openWalletDB(dir, "signed_payout.db")
	if err != nil {
		t.Skipf("walletdb/bdb unavailable: %v", err)
	}
	burn, txidA, txidB, consA, consB := testPayoutBytes(t)

	n := &neutrinoClient{}
	n.neutrinoCfg.Database = db
	require.NoError(t, n.recordSignedPaymentWithPayout(burn, txidA, consA))
	require.NoError(t, n.recordSignedPaymentWithPayout(burn, txidB, consB))
	ok, err := n.hasSignedPayout(burn, txidB, consB)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, db.Close())

	_, db2, err := openWalletDB(dir, "signed_payout.db")
	require.NoError(t, err)
	defer db2.Close()
	reloaded := &neutrinoClient{}
	reloaded.neutrinoCfg.Database = db2
	require.True(t, reloaded.hasSignedPayment(burn))
	for _, tc := range []struct {
		txid, cons []byte
		want       bool
	}{
		{txidA, consA, true},
		{txidB, consB, true},
		{txidA, consB, false},
	} {
		ok, err := reloaded.hasSignedPayout(burn, tc.txid, tc.cons)
		require.NoError(t, err)
		require.Equal(t, tc.want, ok)
	}
	// Legacy marker persisted by PutOnce is still visible but matches no payout.
	legacyBurn := bytes.Repeat([]byte{0x77}, 32)
	require.NoError(t, reloaded.recordSignedPayment(legacyBurn))
	require.True(t, reloaded.hasSignedPayment(legacyBurn))
	ok, err = reloaded.hasSignedPayout(legacyBurn, txidA, consA)
	require.NoError(t, err)
	require.False(t, ok)
}
