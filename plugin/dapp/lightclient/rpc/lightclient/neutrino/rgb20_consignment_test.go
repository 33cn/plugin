package neutrino

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"testing"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/stretchr/testify/require"
)

// fakeConsignmentSource 让确认载荷的组装脱离完整提现流程可测。
type fakeConsignmentSource struct {
	rgb  bool
	hash []byte
}

func (f fakeConsignmentSource) IsRgb20WithdrawTxid(string) bool       { return f.rgb }
func (f fakeConsignmentSource) WithdrawConsignmentHash([]byte) []byte { return f.hash }

func testConsignmentPayoutStore(t *testing.T, burn []byte, txHash chainhash.Hash,
	consignmentHash []byte) *memSignedPaymentStore {
	t.Helper()
	store := &memSignedPaymentStore{}
	require.NoError(t, store.PutSignedPayout(burn, txHash.CloneBytes(), consignmentHash, []string{"peer-a", "peer-b", "peer-c"}))
	return store
}

// Test_attachRgb20ConsignmentHash covers how the confirm payload gets its consignment hash:
// only RGB20 withdrawals; the hash must match the signed-payout record for (burn, btcTxid);
// a missing local consignment file may fall back to the recorded hash; missing/mismatched
// records are errors (fail-closed, never submit an RGB20 confirm without a hash).
func Test_attachRgb20ConsignmentHash(t *testing.T) {
	burn := bytes.Repeat([]byte{0x0a}, rtypes.OperationIDLen)
	txHash := chainhash.Hash{0x01}
	pending := &btcPendingTx{txHash: txHash, chain33WithdrawTxHash: burn}
	sum := sha256.Sum256([]byte("consignment-bytes"))
	other := sha256.Sum256([]byte("other-consignment"))

	t.Run("rgb20 with a saved consignment hash matching the signed payout record", func(t *testing.T) {
		confirm := &rtypes.ConfirmTx{}
		store := testConsignmentPayoutStore(t, burn, txHash, sum[:])
		require.NoError(t, attachRgb20ConsignmentHashFrom(confirm, pending,
			fakeConsignmentSource{rgb: true, hash: sum[:]}, store))
		require.Equal(t, sum[:], confirm.GetConsignmentHash())
	})

	t.Run("missing local consignment falls back to the recorded hash", func(t *testing.T) {
		confirm := &rtypes.ConfirmTx{}
		store := testConsignmentPayoutStore(t, burn, txHash, sum[:])
		require.NoError(t, attachRgb20ConsignmentHashFrom(confirm, pending,
			fakeConsignmentSource{rgb: true}, store))
		require.Equal(t, sum[:], confirm.GetConsignmentHash())
	})

	t.Run("missing signed payout record is an error", func(t *testing.T) {
		confirm := &rtypes.ConfirmTx{}
		err := attachRgb20ConsignmentHashFrom(confirm, pending,
			fakeConsignmentSource{rgb: true, hash: sum[:]}, &memSignedPaymentStore{})
		require.ErrorContains(t, err, "no signed payout record")
		require.Empty(t, confirm.GetConsignmentHash())
	})

	t.Run("legacy marker only is not a signed payout record", func(t *testing.T) {
		confirm := &rtypes.ConfirmTx{}
		store := &memSignedPaymentStore{signed: map[string]bool{string(burn): true}}
		err := attachRgb20ConsignmentHashFrom(confirm, pending,
			fakeConsignmentSource{rgb: true, hash: sum[:]}, store)
		require.ErrorContains(t, err, "no signed payout record")
	})

	t.Run("local hash mismatching the signed payout record is an error", func(t *testing.T) {
		confirm := &rtypes.ConfirmTx{}
		store := testConsignmentPayoutStore(t, burn, txHash, other[:])
		err := attachRgb20ConsignmentHashFrom(confirm, pending,
			fakeConsignmentSource{rgb: true, hash: sum[:]}, store)
		require.ErrorContains(t, err, "does not match signed payout record")
		require.Empty(t, confirm.GetConsignmentHash())
	})

	t.Run("malformed local hash is treated as an error", func(t *testing.T) {
		confirm := &rtypes.ConfirmTx{}
		store := testConsignmentPayoutStore(t, burn, txHash, sum[:])
		err := attachRgb20ConsignmentHashFrom(confirm, pending,
			fakeConsignmentSource{rgb: true, hash: make([]byte, 31)}, store)
		require.ErrorContains(t, err, "malformed local hash")
	})

	t.Run("record read error fails closed", func(t *testing.T) {
		confirm := &rtypes.ConfirmTx{}
		store := &memSignedPaymentStore{readPayoutErr: errors.New("db down")}
		err := attachRgb20ConsignmentHashFrom(confirm, pending,
			fakeConsignmentSource{rgb: true, hash: sum[:]}, store)
		require.ErrorContains(t, err, "db down")
	})

	t.Run("btc withdrawal never gets a hash", func(t *testing.T) {
		confirm := &rtypes.ConfirmTx{}
		require.NoError(t, attachRgb20ConsignmentHashFrom(confirm, pending,
			fakeConsignmentSource{rgb: false, hash: sum[:]}, &memSignedPaymentStore{}))
		require.Empty(t, confirm.GetConsignmentHash())
	})

	t.Run("nil inputs are tolerated", func(t *testing.T) {
		require.NoError(t, attachRgb20ConsignmentHashFrom(nil, pending,
			fakeConsignmentSource{rgb: true, hash: sum[:]}, &memSignedPaymentStore{}))
		require.NoError(t, attachRgb20ConsignmentHashFrom(&rtypes.ConfirmTx{}, nil,
			fakeConsignmentSource{rgb: true, hash: sum[:]}, &memSignedPaymentStore{}))
		require.NoError(t, attachRgb20ConsignmentHashFrom(&rtypes.ConfirmTx{}, pending, nil, &memSignedPaymentStore{}))
	})
}
