package lighttypes

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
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

func testBtcRawHeader(t *testing.T, seed byte, height uint64, bits uint32) (*BtcHeader, string) {
	t.Helper()
	var prev chainhash.Hash
	prev[0] = seed
	merkle := chainhash.DoubleHashH([]byte{seed, byte(height), byte(height >> 8)})
	w := &wire.BlockHeader{
		Version:    4,
		PrevBlock:  prev,
		MerkleRoot: merkle,
		Timestamp:  time.Unix(1700000000+int64(seed), 0),
		Bits:       bits,
		Nonce:      uint32(seed),
	}
	var buf bytes.Buffer
	require.NoError(t, w.Serialize(&buf))
	require.Len(t, buf.Bytes(), 80)
	header := &BtcHeader{
		Hash:         w.BlockHash().String(),
		Height:       height,
		Version:      uint32(w.Version),
		MerkleRoot:   w.MerkleRoot.String(),
		Time:         w.Timestamp.Unix(),
		Nonce:        uint64(w.Nonce),
		Bits:         int64(w.Bits),
		PreviousHash: w.PrevBlock.String(),
	}
	return header, hex.EncodeToString(buf.Bytes())
}

func TestParseBtcCheckpointConfigWithAnchor(t *testing.T) {
	const height = 862848 // 428 * 2016
	header, headerHex := testBtcRawHeader(t, 1, height, chaincfg.MainNetParams.PowLimitBits)
	sub := []byte(fmt.Sprintf(`{"btcCheckpointHeight":%d,"btcCheckpointHash":%q,"btcCheckpointHeader":%q}`,
		height, header.GetHash(), headerHex))

	anchor, err := ParseBtcCheckpointConfigWithAnchor(sub, "mainnet")
	require.NoError(t, err)
	require.NotNil(t, anchor)
	require.EqualValues(t, height, anchor.Checkpoint.Height)
	require.Equal(t, header.GetHash(), anchor.Checkpoint.Hash.String())
	require.Equal(t, header.GetHash(), anchor.Header.GetHash())
	require.Equal(t, uint64(height), anchor.Header.GetHeight())
	require.Equal(t, header.GetBits(), anchor.Header.GetBits())
	require.Equal(t, header.GetTime(), anchor.Header.GetTime())
	require.Equal(t, header.GetPreviousHash(), anchor.Header.GetPreviousHash())

	// Uppercase header hex and hash are accepted and normalized.
	upperSub := []byte(fmt.Sprintf(`{"btcCheckpointHeight":%d,"btcCheckpointHash":%q,"btcCheckpointHeader":%q}`,
		height, strings.ToUpper(header.GetHash()), strings.ToUpper(headerHex)))
	upper, err := ParseBtcCheckpointConfigWithAnchor(upperSub, "mainnet")
	require.NoError(t, err)
	require.Equal(t, header.GetHash(), upper.Checkpoint.Hash.String())

	// Absent/disabled config keeps returning nil.
	anchor, err = ParseBtcCheckpointConfigWithAnchor([]byte(`{"btcNetName":"mainnet"}`), "mainnet")
	require.NoError(t, err)
	require.Nil(t, anchor)
	anchor, err = ParseBtcCheckpointConfigWithAnchor(nil, "mainnet")
	require.NoError(t, err)
	require.Nil(t, anchor)

	// Old helper stays compatible without the header key.
	cp, err := ParseBtcCheckpointConfig([]byte(fmt.Sprintf(
		`{"btcCheckpointHeight":%d,"btcCheckpointHash":%q}`, height, header.GetHash())), "mainnet")
	require.NoError(t, err)
	require.EqualValues(t, height, cp.Height)
}

func TestParseBtcCheckpointConfigWithAnchorRejectsInvalid(t *testing.T) {
	const height = 862848 // 428 * 2016
	header, headerHex := testBtcRawHeader(t, 2, height, chaincfg.MainNetParams.PowLimitBits)
	otherHeader, otherHex := testBtcRawHeader(t, 3, height, chaincfg.MainNetParams.PowLimitBits)
	_ = otherHeader
	nonBoundaryHeader, nonBoundaryHex := testBtcRawHeader(t, 4, 862849, chaincfg.MainNetParams.PowLimitBits)

	makeSub := func(h int64, hash, hexHeader string) []byte {
		return []byte(fmt.Sprintf(`{"btcCheckpointHeight":%d,"btcCheckpointHash":%q,"btcCheckpointHeader":%q}`,
			h, hash, hexHeader))
	}
	cases := []struct {
		name string
		sub  []byte
	}{
		{"missing header", []byte(fmt.Sprintf(
			`{"btcCheckpointHeight":%d,"btcCheckpointHash":%q}`, height, header.GetHash()))},
		{"header without checkpoint", []byte(fmt.Sprintf(`{"btcCheckpointHeader":%q}`, headerHex))},
		{"short header hex", makeSub(height, header.GetHash(), "abcd")},
		{"non-hex header", makeSub(height, header.GetHash(), strings.Repeat("z", 160))},
		{"header hash mismatch", makeSub(height, otherHeader.GetHash(), headerHex)},
		{"non-boundary height", makeSub(862849, nonBoundaryHeader.GetHash(), nonBoundaryHex)},
		{"boundary at builtin max", makeSub(810000, header.GetHash(), headerHex)},
		{"trailing header bytes", makeSub(height, header.GetHash(), headerHex+strings.Repeat("00", 2))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseBtcCheckpointConfigWithAnchor(tc.sub, "mainnet")
			require.Error(t, err)
		})
	}
	_ = otherHex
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
