package rgb20

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestReceiveStoreConcurrentUpdatesPreserveFields guards the read-modify-write lock: concurrent
// status and consignment updates for one receive must not clobber each other's field.
func TestReceiveStoreConcurrentUpdatesPreserveFields(t *testing.T) {
	store := newReceiveStore(NewMemStore())
	require.NoError(t, store.Put(&ReceiveRecord{
		ReceiveID: "receive-1",
		Status:    ReceiveStatusCreated,
	}))

	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := store.UpdateStatus("receive-1", ReceiveStatusSettled); err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wg.Done()
			if err := store.SetConsignment("receive-1", []byte("consignment-bytes")); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	rec, err := store.Get("receive-1")
	require.NoError(t, err)
	require.Equal(t, ReceiveStatusSettled, rec.Status, "status update must not be lost")
	require.Equal(t, []byte("consignment-bytes"), rec.Consignment, "consignment update must not be lost")
}
