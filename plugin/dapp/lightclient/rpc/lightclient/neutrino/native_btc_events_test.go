package neutrino

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

type capturedBridgeEvent struct {
	Type    string         `json:"type"`
	Payload map[string]any `json:"payload"`
}

type eventCapture struct {
	mu     sync.Mutex
	events []capturedBridgeEvent
}

func (c *eventCapture) waitFor(t *testing.T, typ string, count int) []capturedBridgeEvent {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		var matched []capturedBridgeEvent
		for _, ev := range c.events {
			if ev.Type == typ {
				matched = append(matched, ev)
			}
		}
		c.mu.Unlock()
		if len(matched) >= count {
			return matched
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	t.Fatalf("timed out waiting for %d %s events; got %+v", count, typ, c.events)
	return nil
}

// newEventCaptureAdapter builds a real rgb20 adapter whose event recorder posts to a local
// httptest gateway, so tests can assert the audit event payloads emitted by the native BTC path.
func newEventCaptureAdapter(t *testing.T) (*rgb20.Adapter, *eventCapture) {
	t.Helper()
	cap := &eventCapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev capturedBridgeEvent
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		cap.mu.Lock()
		cap.events = append(cap.events, ev)
		cap.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	adapter, err := rgb20.NewAdapter(rgb20.Config{
		SidecarAddr:              "/tmp/nonexistent.sock",
		TransportGateway:         srv.URL,
		GatewayToken:             "token-0123456789",
		AllowInsecureGatewayHTTP: true,
	}, rgb20.NewMemStore())
	require.NoError(t, err)
	t.Cleanup(func() {
		adapter.Stop()
		srv.Close()
	})
	return adapter, cap
}

// TestProcessWithdrawRequest_recordsLockedBeforeBuildFailure covers F7: the native BTC
// withdraw.locked event must be recorded as soon as the request is accepted, before
// build/validation, so a build failure still leaves the pending withdrawal in the ledger.
func TestProcessWithdrawRequest_recordsLockedBeforeBuildFailure(t *testing.T) {
	t.Helper()
	adapter, cap := newEventCaptureAdapter(t)
	buildCalls := 0
	n := newWithdrawQueueTestClient(t, nil, &memSignedWithdrawTxStore{}, &buildCalls)
	n.rgb20 = adapter
	burn := bytes.Repeat([]byte{0x55}, 32)
	err := n.processWithdrawRequest(withdrawQueueTestRequest(burn))
	require.Error(t, err, "build must fail (no sidecar connected) after the locked event is recorded")

	events := cap.waitFor(t, "withdraw.locked", 1)
	ev := events[0]
	require.Equal(t, hex.EncodeToString(burn), ev.Payload["chain33_tx_hash"])
	require.Equal(t, "BTC", ev.Payload["asset_symbol"])
	require.EqualValues(t, 100000, ev.Payload["amount"])
	require.EqualValues(t, 0, ev.Payload["fee"])
	require.EqualValues(t, 100000, ev.Payload["expected_payout"])
	require.EqualValues(t, 1, ev.Payload["fee_rate"])
}

// TestReplaySignedWithdrawTxs_recordsBroadcastEvent covers F7's replay gap: rebroadcasting a
// persisted signed native BTC withdrawal (success or already-known) records the idempotent
// withdraw.broadcast event with btc_txid/finance fields.
func TestReplaySignedWithdrawTxs_recordsBroadcastEvent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sendErr error
	}{
		{name: "success"},
		{name: "already known", sendErr: errors.New("txn-already-known")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter, cap := newEventCaptureAdapter(t)
			store := &memSignedWithdrawTxStore{}
			n := &neutrinoClient{signedTxs: store, rgb20: adapter}
			b := &btcWallet{
				client:     n,
				pendingTxs: make(map[btcPendingKey]*btcPendingTx),
			}
			burn := []byte("burn-replay-event-" + tc.name)
			tx := testSignedWithdrawTx(9)
			const persistAmount = int64(20000)
			require.NoError(t, n.persistSignedWithdrawTxWithMeta(burn, tx, &signedWithdrawReplayMeta{
				Kind:         signedWithdrawKindNative,
				AssetSymbol:  "BTC",
				Amount:       persistAmount,
				FeeRate:      3,
				InputAmounts: []int64{persistAmount},
			}))
			b.sendRawTxFn = func(*wire.MsgTx) error { return tc.sendErr }

			b.replaySignedWithdrawTxs()

			events := cap.waitFor(t, "withdraw.broadcast", 1)
			payload := events[0].Payload
			require.Equal(t, hex.EncodeToString(burn), payload["chain33_tx_hash"])
			require.Equal(t, tx.TxHash().String(), payload["btc_txid"])
			require.Equal(t, "BTC", payload["asset_symbol"])
			require.EqualValues(t, persistAmount, payload["amount"])
			fee := persistAmount - tx.TxOut[0].Value
			require.EqualValues(t, fee, payload["fee"])
			require.EqualValues(t, tx.TxOut[0].Value, payload["expected_payout"],
				"expected_payout must equal actual recipient payout (amount - fee), not double-subtract")
			require.EqualValues(t, 3, payload["fee_rate"])
		})
	}
}

// TestReplaySignedWithdrawTxs_skipsNativeBroadcastForRGB20 covers finding 3: RGB20 signed
// withdrawals share the replay store; replaying them must not emit a native BTC
// withdraw.broadcast event (wrong payload/metric and same event ID).
func TestReplaySignedWithdrawTxs_skipsNativeBroadcastForRGB20(t *testing.T) {
	adapter, cap := newEventCaptureAdapter(t)
	store := &memSignedWithdrawTxStore{}
	n := &neutrinoClient{signedTxs: store, rgb20: adapter}
	b := &btcWallet{client: n, pendingTxs: make(map[btcPendingKey]*btcPendingTx)}
	burn := []byte("burn-rgb20-replay")
	tx := testSignedWithdrawTx(12)
	require.NoError(t, n.persistSignedWithdrawTxWithMeta(burn, tx, &signedWithdrawReplayMeta{
		Kind: signedWithdrawKindRGB20,
	}))
	sent := 0
	b.sendRawTxFn = func(*wire.MsgTx) error { sent++; return nil }

	b.replaySignedWithdrawTxs()
	require.Equal(t, 1, sent, "the signed withdrawal must still be rebroadcast")

	time.Sleep(200 * time.Millisecond)
	cap.mu.Lock()
	events := append([]capturedBridgeEvent(nil), cap.events...)
	cap.mu.Unlock()
	require.Empty(t, events, "RGB20 replay must not emit a native BTC withdraw.broadcast event")
}
