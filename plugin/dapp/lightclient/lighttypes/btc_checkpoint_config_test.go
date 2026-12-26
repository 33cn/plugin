package lighttypes

import (
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

const testCheckpointHash = "0000000011111111111111111111111111111111111111111111111111111111"

func TestParseBtcCheckpointConfig(t *testing.T) {
	sub := []byte(`{"btcCheckpointHeight":860000,"btcCheckpointHash":"` +
		"00000000AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" + `"}`)
	cp, err := ParseBtcCheckpointConfig(sub, "mainnet")
	require.NoError(t, err)
	require.NotNil(t, cp)
	require.EqualValues(t, 860000, cp.Height)
	require.Equal(t, "00000000aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", cp.Hash.String())

	// Absent/disabled.
	cp, err = ParseBtcCheckpointConfig([]byte(`{"btcNetName":"mainnet"}`), "mainnet")
	require.NoError(t, err)
	require.Nil(t, cp)
	cp, err = ParseBtcCheckpointConfig(nil, "mainnet")
	require.NoError(t, err)
	require.Nil(t, cp)

	// Half config / invalid / not above built-in.
	for _, tc := range []string{
		`{"btcCheckpointHeight":860000}`,
		`{"btcCheckpointHash":"` + testCheckpointHash + `"}`,
		`{"btcCheckpointHeight":-1,"btcCheckpointHash":"` + testCheckpointHash + `"}`,
		`{"btcCheckpointHeight":860000,"btcCheckpointHash":"zz1234"}`,
		`{"btcCheckpointHeight":810000,"btcCheckpointHash":"` + testCheckpointHash + `"}`,
	} {
		_, err := ParseBtcCheckpointConfig([]byte(tc), "mainnet")
		require.Error(t, err, tc)
	}

	// Networks without built-in checkpoints allow a configured checkpoint.
	cp, err = ParseBtcCheckpointConfig(sub, "signet")
	require.NoError(t, err)
	require.NotNil(t, cp)
}

func TestBtcChainParamsWithCheckpointDoesNotMutateGlobal(t *testing.T) {
	base := GetBtcChainParams("mainnet")
	originalLen := len(base.Checkpoints)
	cp, err := ParseBtcCheckpointConfig([]byte(`{"btcCheckpointHeight":860000,"btcCheckpointHash":"`+
		testCheckpointHash+`"}`), "mainnet")
	require.NoError(t, err)
	params, err := BtcChainParamsWithCheckpoint(base, cp)
	require.NoError(t, err)
	require.Len(t, params.Checkpoints, originalLen+1)
	require.Len(t, base.Checkpoints, originalLen, "global chaincfg params must not be mutated")
	require.Len(t, GetBtcChainParams("mainnet").Checkpoints, originalLen)
	require.Equal(t, cp.Height, params.Checkpoints[originalLen].Height)
	require.Equal(t, testCheckpointHash, params.Checkpoints[originalLen].Hash.String())

	// Nil checkpoint returns a copy with the same checkpoints.
	same, err := BtcChainParamsWithCheckpoint(base, nil)
	require.NoError(t, err)
	require.Len(t, same.Checkpoints, originalLen)

	// Signet has no built-ins: configured checkpoint is appended.
	signet := GetBtcChainParams("signet")
	signetParams, err := BtcChainParamsWithCheckpoint(signet, cp)
	require.NoError(t, err)
	require.Len(t, signetParams.Checkpoints, 1)

	// Conflicting / too-low checkpoint is rejected.
	if originalLen > 0 {
		low := &chaincfg.Checkpoint{Height: base.Checkpoints[0].Height, Hash: cp.Hash}
		_, err = BtcChainParamsWithCheckpoint(base, low)
		require.Error(t, err)
	}
}
