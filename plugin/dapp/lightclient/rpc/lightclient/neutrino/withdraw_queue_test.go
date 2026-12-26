package neutrino

import (
	"bytes"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightninglabs/neutrino"
	"github.com/stretchr/testify/require"
)

var errTestStopWithdrawBuild = errors.New("test: buildWithdrawTx reached")

func withdrawQueueTestRequest(burn []byte) *withdrawRequest {
	return &withdrawRequest{
		chain33WithdrawHash: burn,
		amount:              100_000,
		feeRate:             1,
		toAddress:           "bcrt1qw508d6qejxtdg4y5r3zarvary0c5xw7kygt080",
	}
}

// newWithdrawQueueTestClient returns a client whose wallet stops as soon as input
// selection is reached, so a test can observe whether a payout build was attempted.
func newWithdrawQueueTestClient(t *testing.T, db walletdb.DB, store signedWithdrawTxStore,
	buildCalls *int) *neutrinoClient {
	t.Helper()
	n := &neutrinoClient{
		neutrinoCfg:       neutrino.Config{Database: db},
		mainChainForkGate: newTestActiveForkGate(),
		signedTxs:         store,
		deposits:          newDepositScriptSet(),
	}
	n.bw = &btcWallet{
		client:      n,
		chainParams: chaincfg.RegressionNetParams,
		tssPkScript: append([]byte{txscript.OP_0, 0x14}, bytes.Repeat([]byte{0x11}, 20)...),
		selectInputsFn: func(target, feeRate btcutil.Amount, sticky *UTXO) ([]*UTXO, btcutil.Amount, error) {
			*buildCalls++
			return nil, 0, errTestStopWithdrawBuild
		},
	}
	return n
}

// TestRetryWithdrawRequests_settledBurnStopsRebuild reproduces the signet loop: a request
// that is already in the retry queue when chain33 settles the burn kept calling
// buildWithdrawTx once per tick. Once the local state says confirmed, the request must
// leave the queue without touching the wallet.
func TestRetryWithdrawRequests_settledBurnStopsRebuild(t *testing.T) {
	dir := t.TempDir()
	_, db, err := openWalletDB(dir, "neutrino.db")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	burn := bytes.Repeat([]byte{0xab}, 32)
	require.NoError(t, (&neutrinoClient{neutrinoCfg: neutrino.Config{Database: db}}).
		setWithdrawState(burn, withdrawStatusConfirmed))

	buildCalls := 0
	n := newWithdrawQueueTestClient(t, db, nil, &buildCalls)
	remaining := n.retryWithdrawRequests([]*withdrawRequest{withdrawQueueTestRequest(burn)})

	require.Empty(t, remaining, "a settled request must leave the retry queue")
	require.Zero(t, buildCalls, "a settled withdrawal must not call buildWithdrawTx")
}

// TestRetryWithdrawRequests_doesNotRebuildUnconfirmedSignedPayout covers the stale-wallet
// restart: a payout was already signed and broadcast but is not confirmed yet. Its inputs
// are spent by that payout, so rebuilding a second one can only be rejected as an orphan.
func TestRetryWithdrawRequests_doesNotRebuildUnconfirmedSignedPayout(t *testing.T) {
	cases := []struct {
		name    string
		state   []byte
		persist bool
	}{
		{name: "persisted signed tx", persist: true},
		{name: "broadcasted state", state: withdrawStatusSent},
		{name: "both traces", state: withdrawStatusSent, persist: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			_, db, err := openWalletDB(dir, "neutrino.db")
			require.NoError(t, err)
			defer func() { _ = db.Close() }()

			burn := bytes.Repeat([]byte{0xcd}, 32)
			store := &memSignedWithdrawTxStore{}
			if tc.persist {
				require.NoError(t, store.PutOnce(burn, mustSerializeTx(t, testSignedWithdrawTx(3))))
			}
			if tc.state != nil {
				require.NoError(t, (&neutrinoClient{neutrinoCfg: neutrino.Config{Database: db}}).
					setWithdrawState(burn, tc.state))
			}

			buildCalls := 0
			n := newWithdrawQueueTestClient(t, db, store, &buildCalls)
			remaining := n.retryWithdrawRequests([]*withdrawRequest{withdrawQueueTestRequest(burn)})

			require.Empty(t, remaining)
			require.Zero(t, buildCalls, "an already broadcast payout must not be rebuilt")
		})
	}
}

// TestProcessWithdrawRequest_buildsWhenNoSignedPayoutExists keeps the guard narrow: the
// first payout for a burn must still be built.
func TestProcessWithdrawRequest_buildsWhenNoSignedPayoutExists(t *testing.T) {
	buildCalls := 0
	n := newWithdrawQueueTestClient(t, nil, &memSignedWithdrawTxStore{}, &buildCalls)
	err := n.processWithdrawRequest(withdrawQueueTestRequest(bytes.Repeat([]byte{0x11}, 32)))

	require.ErrorIs(t, err, errTestStopWithdrawBuild)
	require.Equal(t, 1, buildCalls)
}

// TestProcessWithdrawRequest_failsClosedWhenSignedStoreUnreadable verifies that being
// unable to prove "no signed payout" never turns into a second payout.
func TestProcessWithdrawRequest_failsClosedWhenSignedStoreUnreadable(t *testing.T) {
	store := &memSignedWithdrawTxStore{getErr: errors.New("signed tx store unavailable")}
	buildCalls := 0
	n := newWithdrawQueueTestClient(t, nil, store, &buildCalls)
	err := n.processWithdrawRequest(withdrawQueueTestRequest(bytes.Repeat([]byte{0x33}, 32)))

	require.Error(t, err)
	require.NotErrorIs(t, err, errTestStopWithdrawBuild)
	require.Zero(t, buildCalls)
}

// TestProcessWithdrawRequest_replacementStillBuilds verifies the explicit RBF path is not
// blocked by the existing-payout guard.
func TestProcessWithdrawRequest_replacementStillBuilds(t *testing.T) {
	burn := bytes.Repeat([]byte{0x22}, 32)
	store := &memSignedWithdrawTxStore{}
	require.NoError(t, store.PutOnce(burn, mustSerializeTx(t, testSignedWithdrawTx(4))))

	buildCalls := 0
	n := newWithdrawQueueTestClient(t, nil, store, &buildCalls)
	req := withdrawQueueTestRequest(burn)
	req.stickyUTXO = &UTXO{
		OutPoint: wire.OutPoint{Hash: chainhash.Hash{9}, Index: 0},
		Amount:   100_000,
		PkScript: append([]byte{txscript.OP_0, 0x14}, bytes.Repeat([]byte{0x11}, 20)...),
	}
	req.bump = &withdrawBumpContext{requestedFeeRate: 5, appliedFeeRate: 1}

	err := n.processWithdrawRequest(req)
	require.ErrorIs(t, err, errTestStopWithdrawBuild)
	require.Equal(t, 1, buildCalls)
}
