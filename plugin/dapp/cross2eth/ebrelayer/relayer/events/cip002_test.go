package events

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLegacyBridgeReceiverWidth(t *testing.T) {
	require.False(t, validReceiver(make([]byte, 20)))
	for _, n := range []int{19, 20, 21, 38} {
		require.Equal(t, n == 20, validReceiver(bytes.Repeat([]byte{1}, n)))
	}
}
