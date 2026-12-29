// Package btcproof contains the shared strict parsing and merkle verification rules for
// Bitcoin SPV proofs used by the rgbx executor and the neutrino deposit verifier.
//
// Both verifiers must agree on every rule: the TV/TXID malleability guard, absence of
// trailing bytes, coinbase binding (equal branch depth between the proven tx and the
// coinbase tx at block index 0), and the 32-byte branch element shape.
package btcproof

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/33cn/chain33/common/merkle"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
)

// MaxMerkleBranchDepth bounds the merkle branch length. A Bitcoin block cannot hold
// anywhere near 2^32 transactions (the block weight limit caps it at a few tens of
// thousands), so 32 is far above any valid tree depth while rejecting absurd proofs.
const MaxMerkleBranchDepth = 32

// HashSize is the size in bytes of a Bitcoin hash (txid / merkle branch element).
const HashSize = 32

var (
	// ErrEmptyTxData means TxData is empty.
	ErrEmptyTxData = errors.New("empty btc tx data")
	// ErrTxDecode means TxData could not be parsed as a non-witness wire.MsgTx.
	ErrTxDecode = errors.New("decode btc tx")
	// ErrTxTrailingBytes means TxData had unconsumed bytes after the transaction.
	ErrTxTrailingBytes = errors.New("trailing bytes after btc tx")

	// ErrEmptyCoinbaseTxData means coinbaseTxData is empty.
	ErrEmptyCoinbaseTxData = errors.New("empty coinbase tx data")
	// ErrCoinbaseDecode means coinbaseTxData could not be parsed as a non-witness wire.MsgTx.
	ErrCoinbaseDecode = errors.New("decode coinbase btc tx")
	// ErrCoinbaseTrailingBytes means coinbaseTxData had unconsumed bytes after the transaction.
	ErrCoinbaseTrailingBytes = errors.New("trailing bytes after coinbase btc tx")
	// ErrNotCoinbaseTx means the parsed coinbase transaction is not a coinbase tx
	// (it must have exactly one input with a null prevout).
	ErrNotCoinbaseTx = errors.New("not a coinbase btc tx")

	// ErrEmptyMerkleProof means merkleProof is empty.
	ErrEmptyMerkleProof = errors.New("empty btc merkle proof")
	// ErrEmptyCoinbaseMerkleProof means coinbaseMerkleProof is empty.
	ErrEmptyCoinbaseMerkleProof = errors.New("empty coinbase merkle proof")
	// ErrInvalidMerkleBranchElement means a merkle branch element is not exactly 32 bytes.
	ErrInvalidMerkleBranchElement = errors.New("invalid btc merkle branch element length")
	// ErrMerkleBranchTooDeep means a merkle branch exceeds MaxMerkleBranchDepth.
	ErrMerkleBranchTooDeep = errors.New("btc merkle branch too deep")
	// ErrMerkleBranchDepthMismatch means the main proof and the coinbase proof have
	// different depths, which cannot happen in a real Bitcoin block merkle tree.
	ErrMerkleBranchDepthMismatch = errors.New("btc merkle branch depth mismatch")
	// ErrMerkleIndexOutOfRange means txIndex has bits set above the merkle branch depth.
	ErrMerkleIndexOutOfRange = errors.New("btc merkle tx index out of range")
	// ErrMerkleRootMismatch means folding the branch did not reproduce the header merkle root.
	ErrMerkleRootMismatch = errors.New("btc merkle root mismatch")
)

// ParseTxStrict parses a non-witness-serialized Bitcoin transaction and rejects any
// trailing bytes after the transaction.
func ParseTxStrict(txData []byte) (*wire.MsgTx, error) {
	if len(txData) == 0 {
		return nil, ErrEmptyTxData
	}
	reader := bytes.NewReader(txData)
	var tx wire.MsgTx
	if err := tx.DeserializeNoWitness(reader); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTxDecode, err)
	}
	if reader.Len() != 0 {
		return nil, fmt.Errorf("%w: %d bytes", ErrTxTrailingBytes, reader.Len())
	}
	return &tx, nil
}

// ParseCoinbaseStrict parses a non-witness-serialized coinbase transaction, rejecting
// trailing bytes and anything that is not a coinbase transaction. A coinbase transaction
// has exactly one input whose previous output is the null outpoint (zero hash, index
// 0xffffffff).
func ParseCoinbaseStrict(txData []byte) (*wire.MsgTx, error) {
	if len(txData) == 0 {
		return nil, ErrEmptyCoinbaseTxData
	}
	reader := bytes.NewReader(txData)
	var tx wire.MsgTx
	if err := tx.DeserializeNoWitness(reader); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCoinbaseDecode, err)
	}
	if reader.Len() != 0 {
		return nil, fmt.Errorf("%w: %d bytes", ErrCoinbaseTrailingBytes, reader.Len())
	}
	if len(tx.TxIn) != 1 {
		return nil, fmt.Errorf("%w: %d inputs", ErrNotCoinbaseTx, len(tx.TxIn))
	}
	prev := tx.TxIn[0].PreviousOutPoint
	if prev.Index != wire.MaxPrevOutIndex || prev.Hash != (chainhash.Hash{}) {
		return nil, fmt.Errorf("%w: non-null prevout", ErrNotCoinbaseTx)
	}
	return &tx, nil
}

// SerializeNoWitness serializes a transaction in the legacy (non-witness) format.
func SerializeNoWitness(tx *wire.MsgTx) ([]byte, error) {
	if tx == nil {
		return nil, errors.New("nil btc tx")
	}
	buf := bytes.NewBuffer(make([]byte, 0, tx.SerializeSizeStripped()))
	if err := tx.SerializeNoWitness(buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// VerifyMerkle checks the shape of both branches and that folding the transaction proof
// at txIndex and the coinbase proof at index 0 both reproduce headerMerkleRoot.
//
// Requiring the coinbase to be present at index 0 and both branches to have the same
// depth binds the proven transaction to a real block's merkle tree. Without the depth
// equality, an attacker can prove a fake tx F by embedding txid(F) in a 64-byte real tx
// T = txid(F) || Y and prepending Y to T's branch (H(txid(F)||Y) = txid(T)).
func VerifyMerkle(txID []byte, txIndex uint32, merkleProof [][]byte,
	coinbaseTxID []byte, coinbaseMerkleProof [][]byte, headerMerkleRoot []byte) error {
	if len(merkleProof) == 0 && len(coinbaseMerkleProof) == 0 {
		// A block containing only the coinbase transaction has a depth-0 merkle tree.
		// Only txIndex 0 proving the coinbase transaction itself is valid.
		if txIndex != 0 {
			return fmt.Errorf("%w: single-tx block requires txIndex 0, got %d", ErrEmptyMerkleProof, txIndex)
		}
		if len(txID) != HashSize || len(coinbaseTxID) != HashSize {
			return fmt.Errorf("%w: txid len", ErrInvalidMerkleBranchElement)
		}
		if !bytes.Equal(txID, coinbaseTxID) {
			return fmt.Errorf("%w: single-tx block requires txID == coinbaseTxID", ErrEmptyMerkleProof)
		}
		if len(headerMerkleRoot) != HashSize {
			return fmt.Errorf("%w: header merkle root len %d", ErrMerkleRootMismatch, len(headerMerkleRoot))
		}
		if !bytes.Equal(txID, headerMerkleRoot) {
			return fmt.Errorf("%w: single-tx proof", ErrMerkleRootMismatch)
		}
		return nil
	}
	if len(merkleProof) == 0 {
		return ErrEmptyMerkleProof
	}
	if len(coinbaseMerkleProof) == 0 {
		return ErrEmptyCoinbaseMerkleProof
	}
	if len(merkleProof) > MaxMerkleBranchDepth {
		return fmt.Errorf("%w: %d > %d", ErrMerkleBranchTooDeep, len(merkleProof), MaxMerkleBranchDepth)
	}
	if len(coinbaseMerkleProof) > MaxMerkleBranchDepth {
		return fmt.Errorf("%w: coinbase %d > %d", ErrMerkleBranchTooDeep, len(coinbaseMerkleProof), MaxMerkleBranchDepth)
	}
	if len(merkleProof) != len(coinbaseMerkleProof) {
		return fmt.Errorf("%w: tx=%d coinbase=%d", ErrMerkleBranchDepthMismatch,
			len(merkleProof), len(coinbaseMerkleProof))
	}
	if err := checkBranchElements(merkleProof); err != nil {
		return fmt.Errorf("tx branch: %w", err)
	}
	if err := checkBranchElements(coinbaseMerkleProof); err != nil {
		return fmt.Errorf("coinbase branch: %w", err)
	}
	if len(txID) != HashSize || len(coinbaseTxID) != HashSize {
		return fmt.Errorf("%w: txid len", ErrInvalidMerkleBranchElement)
	}
	if len(headerMerkleRoot) != HashSize {
		return fmt.Errorf("%w: header merkle root len %d", ErrMerkleRootMismatch, len(headerMerkleRoot))
	}
	depth := len(merkleProof)
	if depth < MaxMerkleBranchDepth && uint64(txIndex) >= (uint64(1)<<uint(depth)) {
		return fmt.Errorf("%w: txIndex=%d depth=%d", ErrMerkleIndexOutOfRange, txIndex, depth)
	}

	txRoot := merkle.GetMerkleRootFromBranch(merkleProof, txID, txIndex)
	if !bytes.Equal(txRoot, headerMerkleRoot) {
		return fmt.Errorf("%w: tx proof", ErrMerkleRootMismatch)
	}
	coinbaseRoot := merkle.GetMerkleRootFromBranch(coinbaseMerkleProof, coinbaseTxID, 0)
	if !bytes.Equal(coinbaseRoot, headerMerkleRoot) {
		return fmt.Errorf("%w: coinbase proof", ErrMerkleRootMismatch)
	}
	return nil
}

func checkBranchElements(branch [][]byte) error {
	for i, elem := range branch {
		if len(elem) != HashSize {
			return fmt.Errorf("%w: element %d has %d bytes", ErrInvalidMerkleBranchElement, i, len(elem))
		}
	}
	return nil
}
