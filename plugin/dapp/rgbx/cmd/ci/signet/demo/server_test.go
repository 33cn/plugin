package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestIsAnchorPendingProvideError(t *testing.T) {
	require.True(t, isAnchorPendingProvideError(errors.New(
		`sidecar /sim/provide_consignment: HTTP 500: {"error":"consignment anchor tx abcd is not confirmed in the active chain yet (mempool or unknown); retry once it is mined"}`)))
	require.True(t, isAnchorPendingProvideError(errors.New("AnchorPending: anchor not mined yet")))
	require.False(t, isAnchorPendingProvideError(errors.New("invalid consignment")))
	require.False(t, isAnchorPendingProvideError(nil))
}

func TestRetryProvideConsignment_BoundedAndSelective(t *testing.T) {
	ctx := context.Background()

	// Retries only AnchorPending-class errors and returns once settled.
	calls := 0
	settle, err := retryProvideConsignment(ctx, time.Millisecond, func(context.Context) (string, error) {
		calls++
		if calls < 3 {
			return "", errors.New("anchor tx is not confirmed in the active chain yet")
		}
		return "settled", nil
	})
	require.NoError(t, err)
	require.Equal(t, "settled", settle)
	require.Equal(t, 3, calls)

	// Non-anchor errors fail fast.
	calls = 0
	_, err = retryProvideConsignment(ctx, time.Millisecond, func(context.Context) (string, error) {
		calls++
		return "", errors.New("invalid consignment")
	})
	require.Error(t, err)
	require.Equal(t, 1, calls)

	// A persistently pending anchor is bounded by the context deadline.
	timeoutCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	calls = 0
	_, err = retryProvideConsignment(timeoutCtx, time.Millisecond, func(context.Context) (string, error) {
		calls++
		return "", errors.New("anchor tx is not confirmed in the active chain yet")
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "waiting for anchor confirmation")
	require.Greater(t, calls, 0)
}
