package lighttypes

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"google.golang.org/protobuf/proto"
)

// btcHeaderRawSize is the fixed serialized size of a Bitcoin block header:
// version (4) || prevHash (32) || merkleRoot (32) || time (4) || bits (4) || nonce (4).
const btcHeaderRawSize = 80

var (
	// ErrInvalidBtcHeaderState is returned when a header cannot be represented in the
	// compact per-height consensus-state encoding or converted to a wire header
	// (malformed field, out-of-range value, hash mismatch, ...).
	ErrInvalidBtcHeaderState = errors.New("invalid compact btc header state")
	// ErrDecodeBtcHeaderState is returned when a stored value is not a valid compact
	// per-height header state encoding.
	ErrDecodeBtcHeaderState = errors.New("decode compact btc header state")
)

// BtcHeaderToWire converts a BtcHeader to a btcd wire.BlockHeader using the exact same
// field parsing and numeric-range validation that EncodeBtcHeaderState uses:
//   - PreviousHash / MerkleRoot must be 64-character hex hashes;
//   - Time must fit an unsigned 32-bit timestamp (0..2^32-1);
//   - Bits must fit an unsigned 32-bit compact target;
//   - Nonce must fit an unsigned 32-bit value.
//
// Version is uint32 in the protobuf and int32 on the wire; the cast preserves the bit
// pattern, so all uint32 values round-trip exactly.
//
// CheckTx (via executor.toWireHeader) and EncodeBtcHeaderState both call this function so
// "accepted by CheckTx" implies "encodable into consensus state".
func BtcHeaderToWire(header *BtcHeader) (*wire.BlockHeader, error) {
	if header == nil {
		return nil, fmt.Errorf("%w: nil header", ErrInvalidBtcHeaderState)
	}
	if len(header.GetRawHeader()) != 0 {
		return nil, fmt.Errorf("%w: explicit fields expected, rawHeader must be empty", ErrInvalidBtcHeaderState)
	}
	prev, err := chainhash.NewHashFromStr(header.GetPreviousHash())
	if err != nil {
		return nil, fmt.Errorf("%w: previousHash %q: %v", ErrInvalidBtcHeaderState, header.GetPreviousHash(), err)
	}
	merkle, err := chainhash.NewHashFromStr(header.GetMerkleRoot())
	if err != nil {
		return nil, fmt.Errorf("%w: merkleRoot %q: %v", ErrInvalidBtcHeaderState, header.GetMerkleRoot(), err)
	}
	if header.GetTime() < 0 || header.GetTime() > math.MaxUint32 {
		return nil, fmt.Errorf("%w: time %d out of uint32 range", ErrInvalidBtcHeaderState, header.GetTime())
	}
	if header.GetBits() < 0 || header.GetBits() > math.MaxUint32 {
		return nil, fmt.Errorf("%w: bits %d out of uint32 range", ErrInvalidBtcHeaderState, header.GetBits())
	}
	if header.GetNonce() > math.MaxUint32 {
		return nil, fmt.Errorf("%w: nonce %d out of uint32 range", ErrInvalidBtcHeaderState, header.GetNonce())
	}
	return &wire.BlockHeader{
		Version:    int32(header.GetVersion()),
		PrevBlock:  *prev,
		MerkleRoot: *merkle,
		Timestamp:  time.Unix(header.GetTime(), 0),
		Bits:       uint32(header.GetBits()),
		Nonce:      uint32(header.GetNonce()),
	}, nil
}

// EncodeBtcHeaderState encodes *BtcHeader into the compact consensus-state value stored at
// BtcHeaderStateKey(height).
//
// Only the immutable consensus inputs are stored: the raw 80-byte Bitcoin header plus the
// height (about 86-90 bytes for typical heights). Every other field is reconstructed on read:
//   - Hash, PreviousHash, MerkleRoot, Version, Time, Bits, Nonce: derived from the raw header.
//   - Confirmations: derived from the canonical tip height by the executor reader.
//   - NextHash: derived from the adjacent height by the query reader.
//   - Difficulty: not populated by the header-relay write path; stays zero.
//
// The value is a BtcHeader protobuf message carrying rawHeader + height, but it is NOT a
// full header: StateDB readers MUST decode it with DecodeBtcHeaderState (the protobuf
// getters only expose Height and RawHeader). Inbound headers carrying a non-empty RawHeader
// are rejected so state payloads cannot be smuggled through transaction arguments.
func EncodeBtcHeaderState(header *BtcHeader) ([]byte, error) {
	if header == nil {
		return nil, fmt.Errorf("%w: nil header", ErrInvalidBtcHeaderState)
	}
	if len(header.GetRawHeader()) != 0 {
		return nil, fmt.Errorf("%w: explicit fields expected, rawHeader must be empty", ErrInvalidBtcHeaderState)
	}
	raw, err := encodeBtcRawHeader(header)
	if err != nil {
		return nil, err
	}
	return proto.Marshal(&BtcHeader{
		Height:    header.GetHeight(),
		RawHeader: raw,
	})
}

// DecodeBtcHeaderState decodes the compact consensus-state value back into a complete
// *BtcHeader (RawHeader cleared, so the result behaves like any other populated header).
//
// Confirmations and NextHash depend on neighbouring consensus state and are left zero here;
// the executor fills them from the canonical tip / adjacent height when serving reads.
func DecodeBtcHeaderState(data []byte) (*BtcHeader, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("%w: empty value", ErrDecodeBtcHeaderState)
	}
	state := &BtcHeader{}
	if err := proto.Unmarshal(data, state); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDecodeBtcHeaderState, err)
	}
	w, err := decodeBtcRawHeader(state.GetRawHeader())
	if err != nil {
		return nil, err
	}
	return &BtcHeader{
		Hash:         w.BlockHash().String(),
		Height:       state.GetHeight(),
		Version:      uint32(w.Version),
		MerkleRoot:   w.MerkleRoot.String(),
		Time:         w.Timestamp.Unix(),
		Nonce:        uint64(w.Nonce),
		Bits:         int64(w.Bits),
		PreviousHash: w.PrevBlock.String(),
	}, nil
}

func encodeBtcRawHeader(header *BtcHeader) ([]byte, error) {
	w, err := BtcHeaderToWire(header)
	if err != nil {
		return nil, err
	}
	hash := w.BlockHash().String()
	if header.GetHash() != hash {
		return nil, fmt.Errorf("%w: hash %q does not match header payload (%s)",
			ErrInvalidBtcHeaderState, header.GetHash(), hash)
	}
	var buf bytes.Buffer
	if err := w.Serialize(&buf); err != nil {
		return nil, fmt.Errorf("%w: serialize: %v", ErrInvalidBtcHeaderState, err)
	}
	if buf.Len() != btcHeaderRawSize {
		return nil, fmt.Errorf("%w: serialized size %d != %d", ErrInvalidBtcHeaderState, buf.Len(), btcHeaderRawSize)
	}
	return buf.Bytes(), nil
}

func decodeBtcRawHeader(raw []byte) (*wire.BlockHeader, error) {
	if len(raw) != btcHeaderRawSize {
		return nil, fmt.Errorf("%w: raw header length %d != %d", ErrDecodeBtcHeaderState, len(raw), btcHeaderRawSize)
	}
	w := &wire.BlockHeader{}
	if err := w.Deserialize(bytes.NewReader(raw)); err != nil {
		return nil, fmt.Errorf("%w: deserialize: %v", ErrDecodeBtcHeaderState, err)
	}
	return w, nil
}
