package commands

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBatchAmounts(t *testing.T) {
	// The first amount cannot be represented exactly by a float64.
	batch, err := parseBatch("ABC", []string{"a:9007199254740993", "b:1", "a:2"})
	require.NoError(t, err)
	require.Equal(t, int64(9007199254740993), batch.Outputs[0].Amount)
	require.Equal(t, "b", batch.Outputs[1].To)
	require.Equal(t, "a", batch.Outputs[2].To)
	for _, text := range []string{"", "addr", ":1", "a:0", "a:-1", "a:1.0", "a:1e5", "a:9223372036854775808", "a:1:2"} {
		_, err := parseBatch("ABC", []string{"a:1", text})
		require.Error(t, err, text)
	}
}
