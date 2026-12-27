package lighttypes

import (
	"bytes"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func testCompactBtcHeader(t *testing.T, height uint64) *BtcHeader {
	t.Helper()
	prev, err := chainhash.NewHashFromStr("0000000000000000000000000000000000000000000000000000000000000011")
	require.NoError(t, err)
	merkle, err := chainhash.NewHashFromStr("112233445566778899aabbccddeeff00112233445566778899aabbccddeeff00")
	require.NoError(t, err)
	w := &wire.BlockHeader{
		Version:    2,
		PrevBlock:  *prev,
		MerkleRoot: *merkle,
		Timestamp:  time.Unix(1700000000, 0),
		Bits:       0x207fffff,
		Nonce:      0x01020304,
	}
	return &BtcHeader{
		Hash:          w.BlockHash().String(),
		Confirmations: 42,
		Height:        height,
		Version:       uint32(w.Version),
		MerkleRoot:    w.MerkleRoot.String(),
		Time:          w.Timestamp.Unix(),
		Nonce:         uint64(w.Nonce),
		Bits:          int64(w.Bits),
		PreviousHash:  w.PrevBlock.String(),
	}
}

func serializeWireHeader(t *testing.T, w *wire.BlockHeader) []byte {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, w.Serialize(&buf))
	return buf.Bytes()
}

func TestBtcHeaderStateCodecRoundTripAllFields(t *testing.T) {
	in := testCompactBtcHeader(t, 905_123)
	// NextHash / Difficulty are not part of the relay write path; Confirmations is derived
	// from the canonical tip by the executor reader, so none of them ride in the state value.
	in.NextHash = "ignored-next"
	in.Difficulty = 123

	data, err := EncodeBtcHeaderState(in)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(data), btcHeaderRawSize)
	require.LessOrEqual(t, len(data), 120, "compact per-height header state should stay well under the old ~220B proto layout")

	out, err := DecodeBtcHeaderState(data)
	require.NoError(t, err)
	require.Nil(t, out.GetRawHeader())
	require.Equal(t, in.Hash, out.Hash)
	require.Equal(t, in.Height, out.Height)
	require.Equal(t, in.Version, out.Version)
	require.Equal(t, in.MerkleRoot, out.MerkleRoot)
	require.Equal(t, in.Time, out.Time)
	require.Equal(t, in.Nonce, out.Nonce)
	require.Equal(t, in.Bits, out.Bits)
	require.Equal(t, in.PreviousHash, out.PreviousHash)
	require.Zero(t, out.Confirmations)
	require.Empty(t, out.NextHash)
	require.Zero(t, out.Difficulty)
}

// TestBtcHeaderStateRawProtoIsNotAHeader pins the contract that the stored protobuf only
// carries height + rawHeader: every StateDB reader must go through DecodeBtcHeaderState.
func TestBtcHeaderStateRawProtoIsNotAHeader(t *testing.T) {
	in := testCompactBtcHeader(t, 1)
	data, err := EncodeBtcHeaderState(in)
	require.NoError(t, err)

	raw := &BtcHeader{}
	require.NoError(t, proto.Unmarshal(data, raw))
	require.Len(t, raw.GetRawHeader(), btcHeaderRawSize)
	require.Equal(t, in.Height, raw.GetHeight())
	require.Empty(t, raw.Hash)
	require.Empty(t, raw.MerkleRoot)
	require.Empty(t, raw.PreviousHash)
	require.Zero(t, raw.Version)
	require.Zero(t, raw.Time)
	require.Zero(t, raw.Nonce)
	require.Zero(t, raw.Bits)
	require.Zero(t, raw.Confirmations)
	require.Zero(t, raw.Difficulty)
	require.Empty(t, raw.NextHash)

	decoded, err := DecodeBtcHeaderState(data)
	require.NoError(t, err)
	require.Equal(t, in.Hash, decoded.Hash)
	require.Equal(t, in.MerkleRoot, decoded.MerkleRoot)
	require.Equal(t, in.PreviousHash, decoded.PreviousHash)
	require.Equal(t, in.Version, decoded.Version)
	require.Equal(t, in.Time, decoded.Time)
	require.Equal(t, in.Nonce, decoded.Nonce)
	require.Equal(t, in.Bits, decoded.Bits)
}

// TestBtcHeaderToWireMatchesEncode pins that CheckTx's wire conversion and Exec's state
// encoding accept the same fields and produce the same 80-byte header bytes.
func TestBtcHeaderToWireMatchesEncode(t *testing.T) {
	in := testCompactBtcHeader(t, 123)
	w, err := BtcHeaderToWire(in)
	require.NoError(t, err)
	raw, err := encodeBtcRawHeader(in)
	require.NoError(t, err)
	require.Equal(t, serializeWireHeader(t, w), raw)

	data, err := EncodeBtcHeaderState(in)
	require.NoError(t, err)
	decoded, err := DecodeBtcHeaderState(data)
	require.NoError(t, err)
	w2, err := BtcHeaderToWire(decoded)
	require.NoError(t, err)
	require.Equal(t, raw, serializeWireHeader(t, w2))

	// Re-encoding the decoded header is deterministic and byte-identical.
	data2, err := EncodeBtcHeaderState(decoded)
	require.NoError(t, err)
	require.Equal(t, data, data2)

	// Version is uint32 in the proto and int32 on the wire: the high bit round-trips.
	prev, err := chainhash.NewHashFromStr(in.PreviousHash)
	require.NoError(t, err)
	merkle, err := chainhash.NewHashFromStr(in.MerkleRoot)
	require.NoError(t, err)
	highVerWire := &wire.BlockHeader{
		Version:    -1,
		PrevBlock:  *prev,
		MerkleRoot: *merkle,
		Timestamp:  time.Unix(in.Time, 0),
		Bits:       uint32(in.Bits),
		Nonce:      uint32(in.Nonce),
	}
	highVer := &BtcHeader{
		Hash:         highVerWire.BlockHash().String(),
		Height:       in.Height,
		Version:      0xFFFFFFFF,
		MerkleRoot:   in.MerkleRoot,
		Time:         in.Time,
		Nonce:        in.Nonce,
		Bits:         in.Bits,
		PreviousHash: in.PreviousHash,
	}
	wHigh, err := BtcHeaderToWire(highVer)
	require.NoError(t, err)
	require.Equal(t, int32(-1), wHigh.Version)
	dataHigh, err := EncodeBtcHeaderState(highVer)
	require.NoError(t, err)
	decodedHigh, err := DecodeBtcHeaderState(dataHigh)
	require.NoError(t, err)
	require.Equal(t, uint32(0xFFFFFFFF), decodedHigh.Version)
}

func TestBtcHeaderStateCodecRejectsInvalidInput(t *testing.T) {
	base := testCompactBtcHeader(t, 1)

	cases := []struct {
		name   string
		mutate func(h *BtcHeader)
	}{
		{name: "bad previousHash", mutate: func(h *BtcHeader) { h.PreviousHash = "not-a-hash" }},
		{name: "bad merkleRoot", mutate: func(h *BtcHeader) { h.MerkleRoot = "zz" }},
		{name: "negative time", mutate: func(h *BtcHeader) { h.Time = -1 }},
		{name: "time overflow", mutate: func(h *BtcHeader) { h.Time = 1 << 32 }},
		{name: "negative bits", mutate: func(h *BtcHeader) { h.Bits = -1 }},
		{name: "bits overflow", mutate: func(h *BtcHeader) { h.Bits = 1 << 32 }},
		{name: "nonce overflow", mutate: func(h *BtcHeader) { h.Nonce = 1 << 32 }},
		{name: "non-empty rawHeader", mutate: func(h *BtcHeader) { h.RawHeader = []byte{1, 2, 3} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := *base
			tc.mutate(&h)
			_, err := BtcHeaderToWire(&h)
			require.ErrorIs(t, err, ErrInvalidBtcHeaderState)
			_, err = EncodeBtcHeaderState(&h)
			require.ErrorIs(t, err, ErrInvalidBtcHeaderState)
		})
	}

	t.Run("hash mismatch", func(t *testing.T) {
		h := *base
		h.Hash = "00" + h.Hash[2:]
		_, err := BtcHeaderToWire(&h)
		require.NoError(t, err, "toWireHeader does not check the hash; CheckTx does")
		_, err = EncodeBtcHeaderState(&h)
		require.ErrorIs(t, err, ErrInvalidBtcHeaderState)
	})

	_, err := BtcHeaderToWire(nil)
	require.ErrorIs(t, err, ErrInvalidBtcHeaderState)
	_, err = EncodeBtcHeaderState(nil)
	require.ErrorIs(t, err, ErrInvalidBtcHeaderState)
}

func TestBtcHeaderStateCodecRejectsMalformedState(t *testing.T) {
	valid, err := EncodeBtcHeaderState(testCompactBtcHeader(t, 1))
	require.NoError(t, err)

	legacy, err := proto.Marshal(testCompactBtcHeader(t, 1))
	require.NoError(t, err)
	shortRaw, err := proto.Marshal(&BtcHeader{Height: 1, RawHeader: make([]byte, btcHeaderRawSize-1)})
	require.NoError(t, err)

	for name, data := range map[string][]byte{
		"empty":          nil,
		"garbage":        []byte("not a protobuf message"),
		"legacy full":    legacy,
		"short raw":      shortRaw,
		"truncated wire": valid[:len(valid)/2],
	} {
		t.Run(name, func(t *testing.T) {
			_, err := DecodeBtcHeaderState(data)
			require.Error(t, err)
		})
	}
}
