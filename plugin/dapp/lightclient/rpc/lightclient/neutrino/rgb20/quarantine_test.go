package rgb20

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func hexString(b []byte) string { return hex.EncodeToString(b) }

func TestEventRecorderQuarantinesCorruptOutboxEntry(t *testing.T) {
	store := NewMemStore()
	require.NoError(t, store.Put([]byte(bridgeEventOutboxBucket), []byte("bad-key"), []byte("{not-json")))
	metrics := newBridgeMetricCounters()
	r := &eventRecorder{
		store:   store,
		metrics: metrics,
		client:  newGatewayHTTPClient(time.Second),
		ctx:     context.Background(),
	}
	require.True(t, r.drain())

	// Original removed from the outbox; raw bytes + key preserved in quarantine.
	_, err := store.Get([]byte(bridgeEventOutboxBucket), []byte("bad-key"))
	require.Error(t, err)
	raw, err := store.Get(quarantineBucket, []byte(string(bridgeEventOutboxBucket)+":"+hexString([]byte("bad-key"))))
	require.NoError(t, err)
	var rec quarantinedRecord
	require.NoError(t, json.Unmarshal(raw, &rec))
	require.Equal(t, string(bridgeEventOutboxBucket), rec.Source)
	require.Equal(t, hexString([]byte("bad-key")), rec.Key)
	require.Equal(t, []byte("{not-json"), rec.Raw)
	require.Equal(t, int64(1), metrics.snapshot()[metricRecordQuarantined])
}

func TestDepositSigStoreQuarantinesCorruptRecord(t *testing.T) {
	store := NewMemStore()
	bad := []byte("{broken")
	require.NoError(t, store.Put(depositSigBucket, []byte("tx-bad"), bad))
	metrics := newBridgeMetricCounters()
	s := &DepositSignatureStore{store: store, metrics: metrics, cache: make(map[string]*SignedDepositArtifact)}
	s.load()
	require.Zero(t, s.Len())
	_, err := store.Get(depositSigBucket, []byte("tx-bad"))
	require.Error(t, err, "original corrupt entry must be moved out")
	qraw, err := store.Get(quarantineBucket, []byte(string(depositSigBucket)+":"+hexString([]byte("tx-bad"))))
	require.NoError(t, err)
	var rec quarantinedRecord
	require.NoError(t, json.Unmarshal(qraw, &rec))
	require.Equal(t, bad, rec.Raw)
	require.Equal(t, int64(1), metrics.snapshot()[metricRecordQuarantined])
}
