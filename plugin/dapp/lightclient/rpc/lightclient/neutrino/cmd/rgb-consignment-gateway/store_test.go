package main

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testLogger() *log.Logger {
	return log.New(io.Discard, "", 0)
}

func TestOpenStoreValidation(t *testing.T) {
	_, err := openStore("", time.Hour, testLogger())
	require.Error(t, err)
	_, err = openStore(t.TempDir(), 0, testLogger())
	require.Error(t, err)
}

func TestStoreStartupCleanup(t *testing.T) {
	dir := t.TempDir()
	s1, err := openStore(dir, time.Hour, testLogger())
	require.NoError(t, err)
	s1.now = func() time.Time { return time.Now().Add(-2 * time.Hour) }
	created, err := s1.post("old-recipient", testTxID, nil, []byte("old"))
	require.NoError(t, err)
	require.True(t, created)

	s2, err := openStore(dir, time.Hour, testLogger())
	require.NoError(t, err)
	_, _, err = s2.get("old-recipient")
	require.ErrorIs(t, err, errNotFound)
	assertNoFiles(t, filepath.Join(dir, "blobs"))
	assertNoFiles(t, filepath.Join(dir, "index"))
}

func TestStoreCorruptIndexKeepsBlobs(t *testing.T) {
	dir := t.TempDir()
	s1, err := openStore(dir, time.Hour, testLogger())
	require.NoError(t, err)
	created, err := s1.post("recipient", testTxID, nil, []byte("data"))
	require.NoError(t, err)
	require.True(t, created)

	indexes, err := os.ReadDir(filepath.Join(dir, "index"))
	require.NoError(t, err)
	require.Len(t, indexes, 1)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "index", indexes[0].Name()), []byte("{"), 0o600))

	s2, err := openStore(dir, time.Hour, testLogger())
	require.NoError(t, err)
	require.True(t, s2.orphanGCBlocked)
	_, _, err = s2.get("recipient")
	require.ErrorIs(t, err, errNotFound)

	blobs, err := os.ReadDir(filepath.Join(dir, "blobs"))
	require.NoError(t, err)
	assert.Len(t, blobs, 1, "blobs referenced by an unreadable index must be kept")
}

func TestStoreConcurrentPosts(t *testing.T) {
	s, err := openStore(t.TempDir(), time.Hour, testLogger())
	require.NoError(t, err)

	const workers = 20
	results := make(chan bool, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			created, err := s.post("same-recipient", testTxID, nil, []byte("same-bytes"))
			results <- created
			errs <- err
		}()
	}
	wg.Wait()
	close(results)
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}
	createdCount := 0
	for created := range results {
		if created {
			createdCount++
		}
	}
	assert.Equal(t, 1, createdCount, "exactly one upload should create the entry")

	_, data, err := s.get("same-recipient")
	require.NoError(t, err)
	assert.Equal(t, "same-bytes", string(data))
}

func TestStorePostAckPersistence(t *testing.T) {
	dir := t.TempDir()
	s1, err := openStore(dir, time.Hour, testLogger())
	require.NoError(t, err)
	_, err = s1.post("recipient", testTxID, nil, []byte("data"))
	require.NoError(t, err)

	created, err := s1.postAck("recipient", "", false)
	require.NoError(t, err)
	require.True(t, created)

	created, err = s1.postAck("recipient", "", false)
	require.NoError(t, err)
	require.False(t, created)

	// A NACK is durable too, and it does not consume the consignment.
	s2, err := openStore(dir, time.Hour, testLogger())
	require.NoError(t, err)
	ack, err := s2.getAck("recipient", "")
	require.NoError(t, err)
	require.NotNil(t, ack)
	assert.False(t, *ack)
	_, data, err := s2.get("recipient")
	require.NoError(t, err, "a NACKed consignment must stay retrievable")
	assert.Equal(t, "data", string(data))

	// A later consumer can still accept what the first one rejected; acceptance is final.
	created, err = s2.postAck("recipient", testTxID, true)
	require.NoError(t, err)
	require.True(t, created)
	_, err = s2.postAck("recipient", testTxID, false)
	require.ErrorIs(t, err, errAckConflict)
	_, _, err = s2.get("recipient")
	require.ErrorIs(t, err, errNotFound)

	_, err = s2.getAck("missing", "")
	require.ErrorIs(t, err, errNotFound)
}

// A stale consumer that fetched a consignment and NACKed it must not remove it from the queue
// nor block the entries behind it: the next consignment is delivered first, and the rejected one
// is retried afterwards so the receive it actually belongs to can still accept it.
func TestStoreNackDoesNotSwallowTheConsignment(t *testing.T) {
	s, err := openStore(t.TempDir(), time.Hour, testLogger())
	require.NoError(t, err)

	_, err = s.post("tss-script", testTxID, nil, []byte("first"))
	require.NoError(t, err)
	_, err = s.post("tss-script", testTxID2, nil, []byte("second"))
	require.NoError(t, err)

	e, data, err := s.get("tss-script")
	require.NoError(t, err)
	assert.Equal(t, testTxID, e.TxID)
	assert.Equal(t, "first", string(data))

	// A stale receive rejects the consignment it was not meant for.
	created, err := s.postAck("tss-script", e.TxID, false)
	require.NoError(t, err)
	require.True(t, created)

	// ack=false is reported as a rejection, never as an ACK.
	ack, err := s.getAck("tss-script", e.TxID)
	require.NoError(t, err)
	require.NotNil(t, ack)
	assert.False(t, *ack)

	// The next consignment is delivered normally; the NACKed one no longer blocks the queue.
	next, nextData, err := s.get("tss-script")
	require.NoError(t, err)
	assert.Equal(t, testTxID2, next.TxID)
	assert.Equal(t, "second", string(nextData))

	// A txid-less ACK follows the same order as get, so it lands on the pending entry, not on the
	// rejected one behind it. Accepting consumes it.
	created, err = s.postAck("tss-script", "", true)
	require.NoError(t, err)
	require.True(t, created)
	secondAck, err := s.getAck("tss-script", testTxID2)
	require.NoError(t, err)
	require.NotNil(t, secondAck)
	assert.True(t, *secondAck)
	firstAck, err := s.getAck("tss-script", e.TxID)
	require.NoError(t, err)
	require.NotNil(t, firstAck)
	assert.False(t, *firstAck, "the txid-less ACK must not land on the rejected consignment")

	// Once nothing else is pending, the rejected consignment is retried and can be accepted.
	retried, retriedData, err := s.get("tss-script")
	require.NoError(t, err)
	assert.Equal(t, e.TxID, retried.TxID)
	assert.Equal(t, "first", string(retriedData))
	created, err = s.postAck("tss-script", retried.TxID, true)
	require.NoError(t, err)
	require.True(t, created)
	_, _, err = s.get("tss-script")
	require.ErrorIs(t, err, errNotFound)
}

// Repeated delivery and restarts preserve order and ACK state; a NACK stays pending (deferred)
// rather than being treated as confirmed.
func TestStoreRepeatedDeliveryAndRestart(t *testing.T) {
	dir := t.TempDir()
	s1, err := openStore(dir, time.Hour, testLogger())
	require.NoError(t, err)
	_, err = s1.post("r", testTxID, nil, []byte("first"))
	require.NoError(t, err)
	_, err = s1.post("r", testTxID2, nil, []byte("second"))
	require.NoError(t, err)

	// Fetching does not consume: a consumer that loses the result sees the same entry again.
	for i := 0; i < 2; i++ {
		e, data, err := s1.get("r")
		require.NoError(t, err)
		assert.Equal(t, testTxID, e.TxID)
		assert.Equal(t, "first", string(data))
	}

	// The NACK is durable; after a restart the rejected entry is still deferred behind the
	// consignment that has never been rejected.
	_, err = s1.postAck("r", testTxID, false)
	require.NoError(t, err)
	s2, err := openStore(dir, time.Hour, testLogger())
	require.NoError(t, err)
	e, data, err := s2.get("r")
	require.NoError(t, err)
	assert.Equal(t, testTxID2, e.TxID)
	assert.Equal(t, "second", string(data))
	ack, err := s2.getAck("r", testTxID)
	require.NoError(t, err)
	require.NotNil(t, ack)
	assert.False(t, *ack, "the rejection survives the restart")

	// Accepting the head leaves only the rejected entry, which is retried and can be accepted by
	// a later consumer; the accepted state survives another restart.
	_, err = s2.postAck("r", testTxID2, true)
	require.NoError(t, err)
	e, data, err = s2.get("r")
	require.NoError(t, err)
	assert.Equal(t, testTxID, e.TxID)
	assert.Equal(t, "first", string(data))
	_, err = s2.postAck("r", testTxID, true)
	require.NoError(t, err)

	s3, err := openStore(dir, time.Hour, testLogger())
	require.NoError(t, err)
	for _, txid := range []string{testTxID, testTxID2} {
		ack, err := s3.getAck("r", txid)
		require.NoError(t, err)
		require.NotNil(t, ack)
		assert.True(t, *ack)
	}
	_, _, err = s3.get("r")
	require.ErrorIs(t, err, errNotFound)
}

func TestStoreNoTempFilesLeft(t *testing.T) {
	s, err := openStore(t.TempDir(), time.Hour, testLogger())
	require.NoError(t, err)
	_, err = s.post("recipient", testTxID, nil, []byte("data"))
	require.NoError(t, err)
	assertNoFiles(t, s.tmp)
}

// TestStorePostAckAuthorizedBridgeRecipient covers the single-lock authorization semantics:
// anonymous ACKs may only target bridge-posted entries on a bridge recipient, and the decision
// is based on the entry selected in the same critical section as the write.
func TestStorePostAckAuthorizedBridgeRecipient(t *testing.T) {
	s, err := openStore(t.TempDir(), time.Hour, testLogger())
	require.NoError(t, err)
	recipient := "bridge-recipient"
	_, err = s.postWithAuth(recipient, testTxID2, nil, []byte("withdraw"), true)
	require.NoError(t, err)
	_, err = s.post(recipient, testTxID, nil, []byte("deposit"))
	require.NoError(t, err)

	// Anonymous ACK targeting the user-posted deposit is refused and leaves it untouched.
	_, err = s.postAckAuthorized(recipient, testTxID, true, true, false)
	require.ErrorIs(t, err, errAckUnauthorized)
	ack, err := s.getAck(recipient, testTxID)
	require.NoError(t, err)
	require.Nil(t, ack)

	// Anonymous txid-less ACK selects the pending BridgePosted withdrawal: allowed.
	created, err := s.postAckAuthorized(recipient, "", true, true, false)
	require.NoError(t, err)
	require.True(t, created)

	// Now the pending target is the user-posted deposit; another anonymous txid-less ACK is
	// refused instead of consuming it.
	_, err = s.postAckAuthorized(recipient, "", true, true, false)
	require.ErrorIs(t, err, errAckUnauthorized)
	ack, err = s.getAck(recipient, testTxID)
	require.NoError(t, err)
	require.Nil(t, ack)

	// Bridge credentials may ACK the user-posted deposit.
	created, err = s.postAckAuthorized(recipient, testTxID, true, true, true)
	require.NoError(t, err)
	require.True(t, created)

	// Missing target on a bridge recipient: anonymous requires auth, bridge gets not-found.
	_, err = s.postAckAuthorized("missing", "", true, true, false)
	require.ErrorIs(t, err, errAckUnauthorized)
	_, err = s.postAckAuthorized("missing", "", true, true, true)
	require.ErrorIs(t, err, errNotFound)

	// Non-bridge recipients keep anonymous ACK behavior.
	_, err = s.post("plain", testTxID, nil, []byte("plain"))
	require.NoError(t, err)
	created, err = s.postAckAuthorized("plain", "", true, false, false)
	require.NoError(t, err)
	require.True(t, created)
}

// TestStoreAuthorizedAckConcurrentTargetSwitch verifies under the race detector that concurrent
// anonymous ACKs racing an ACK of the BridgePosted withdrawal never consume the user deposit.
func TestStoreAuthorizedAckConcurrentTargetSwitch(t *testing.T) {
	for i := 0; i < 50; i++ {
		s, err := openStore(t.TempDir(), time.Hour, testLogger())
		require.NoError(t, err)
		recipient := "race-recipient"
		_, err = s.postWithAuth(recipient, testTxID2, nil, []byte("withdraw"), true)
		require.NoError(t, err)
		_, err = s.post(recipient, testTxID, nil, []byte("deposit"))
		require.NoError(t, err)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = s.postAckAuthorized(recipient, "", true, true, false)
		}()
		go func() {
			defer wg.Done()
			_, _ = s.postAckAuthorized(recipient, testTxID2, true, true, false)
		}()
		wg.Wait()

		ack, err := s.getAck(recipient, testTxID)
		require.NoError(t, err)
		require.Nil(t, ack, "anonymous ACK must never consume the user-posted deposit")
		ackW, err := s.getAck(recipient, testTxID2)
		require.NoError(t, err)
		require.NotNil(t, ackW)
		require.True(t, *ackW)
	}
}

func TestCleanupInterval(t *testing.T) {
	assert.Equal(t, time.Second, cleanupInterval(100*time.Millisecond))
	assert.Equal(t, 15*time.Minute, cleanupInterval(time.Hour))
	assert.Equal(t, time.Hour, cleanupInterval(100*time.Hour))
}
