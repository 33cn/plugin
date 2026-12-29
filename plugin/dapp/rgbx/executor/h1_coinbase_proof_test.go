package executor

import (
	"bytes"
	"testing"

	"github.com/33cn/chain33/common/merkle"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func cloneProof(p *rtypes.BtcTxProof) *rtypes.BtcTxProof {
	return proto.Clone(p).(*rtypes.BtcTxProof)
}

func normalTestTx() *wire.MsgTx {
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.DoubleHashH([]byte("h1-normal")), Index: 0}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(1000, []byte{txscript.OP_TRUE}))
	return tx
}

func Test_rgbx_validateBtcTxProof_coinbaseBinding(t *testing.T) {
	r, _, base, _ := newBtcTxProofFixture(t)
	_, err := r.validateBtcTxProof("valid", base)
	require.NoError(t, err)

	t.Run("missing coinbase tx data", func(t *testing.T) {
		p := cloneProof(base)
		p.CoinbaseTxData = nil
		_, err := r.validateBtcTxProof("tx", p)
		require.Equal(t, ErrInvalidBtcTxProof, err)
	})

	t.Run("missing coinbase merkle proof", func(t *testing.T) {
		p := cloneProof(base)
		p.CoinbaseMerkleProof = nil
		_, err := r.validateBtcTxProof("tx", p)
		require.Equal(t, ErrInvalidBtcProofMerkle, err)
	})

	t.Run("coinbase trailing bytes", func(t *testing.T) {
		p := cloneProof(base)
		p.CoinbaseTxData = append(append([]byte{}, base.CoinbaseTxData...), 0xde, 0xad)
		_, err := r.validateBtcTxProof("tx", p)
		require.Equal(t, ErrInvalidBtcTxProof, err)
	})

	t.Run("coinbase decode error", func(t *testing.T) {
		p := cloneProof(base)
		p.CoinbaseTxData = []byte{0xff, 0xff}
		_, err := r.validateBtcTxProof("tx", p)
		require.Equal(t, ErrInvalidBtcTxProof, err)
	})

	t.Run("non-coinbase coinbaseTxData", func(t *testing.T) {
		p := cloneProof(base)
		p.CoinbaseTxData = serializeBtcTxForTest(t, normalTestTx())
		_, err := r.validateBtcTxProof("tx", p)
		require.Equal(t, ErrInvalidBtcTxProof, err)
	})

	t.Run("coinbase with two inputs", func(t *testing.T) {
		cb := testCoinbaseTx()
		cb.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Hash: chainhash.Hash{}, Index: wire.MaxPrevOutIndex}})
		p := cloneProof(base)
		p.CoinbaseTxData = serializeBtcTxForTest(t, cb)
		_, err := r.validateBtcTxProof("tx", p)
		require.Equal(t, ErrInvalidBtcTxProof, err)
	})

	t.Run("unrelated coinbase tx", func(t *testing.T) {
		cb := testCoinbaseTx()
		cb.TxOut[0].Value = 1
		p := cloneProof(base)
		p.CoinbaseTxData = serializeBtcTxForTest(t, cb)
		_, err := r.validateBtcTxProof("tx", p)
		require.Equal(t, ErrInvalidBtcProofMerkle, err)
	})

	t.Run("main branch element wrong length", func(t *testing.T) {
		p := cloneProof(base)
		p.MerkleProof = [][]byte{bytes.Repeat([]byte{1}, 31)}
		_, err := r.validateBtcTxProof("tx", p)
		require.Equal(t, ErrInvalidBtcProofMerkle, err)
	})

	t.Run("coinbase branch element wrong length", func(t *testing.T) {
		p := cloneProof(base)
		p.CoinbaseMerkleProof = [][]byte{bytes.Repeat([]byte{1}, 31)}
		_, err := r.validateBtcTxProof("tx", p)
		require.Equal(t, ErrInvalidBtcProofMerkle, err)
	})

	t.Run("unequal branch depth", func(t *testing.T) {
		p := cloneProof(base)
		p.MerkleProof = append(append([][]byte{}, p.MerkleProof...), bytes.Repeat([]byte{1}, 32))
		_, err := r.validateBtcTxProof("tx", p)
		require.Equal(t, ErrInvalidBtcProofMerkle, err)
	})

	t.Run("absurd branch depth", func(t *testing.T) {
		p := cloneProof(base)
		deep := make([][]byte, 33)
		for i := range deep {
			deep[i] = bytes.Repeat([]byte{byte(i)}, 32)
		}
		p.MerkleProof = deep
		p.CoinbaseMerkleProof = deep
		_, err := r.validateBtcTxProof("tx", p)
		require.Equal(t, ErrInvalidBtcProofMerkle, err)
	})

	t.Run("wrong coinbase branch root", func(t *testing.T) {
		p := cloneProof(base)
		p.CoinbaseMerkleProof = [][]byte{bytes.Repeat([]byte{2}, 32)}
		_, err := r.validateBtcTxProof("tx", p)
		require.Equal(t, ErrInvalidBtcProofMerkle, err)
	})
}

// Test_rgbx_validateBtcTxProof_rejectsFakeTxDepthAttack reproduces H1: a fake tx F is
// "proven" by embedding txid(F)||Y as the prefix of a real 64-byte tx T and prepending Y
// to T's branch. Folding succeeds at the merkle level, but the forged branch is one level
// deeper than the real coinbase branch, so equal-depth validation rejects it.
func Test_rgbx_validateBtcTxProof_rejectsFakeTxDepthAttack(t *testing.T) {
	r, state, base, _ := newBtcTxProofFixture(t)

	var fakeTx wire.MsgTx
	require.NoError(t, fakeTx.DeserializeNoWitness(bytes.NewReader(base.TxData)))
	fakeTxID := fakeTx.TxHash()

	// Y is the attacker-chosen first branch element; txid(T) = H(txid(F) || Y).
	y := bytes.Repeat([]byte{0x7a}, 32)
	tID := merkle.GetMerkleRootFromBranch([][]byte{y}, fakeTxID.CloneBytes(), 0)

	// The real block has [coinbase, T]; its merkle root commits to txid(T).
	coinbase := testCoinbaseTx()
	cbID := coinbase.TxHash()
	leaves := [][]byte{cbID.CloneBytes(), tID}
	root, cbBranch := merkle.GetMerkleRootAndBranch(append([][]byte(nil), leaves...), 0)
	require.Len(t, cbBranch, 1, "real coinbase branch has depth 1")

	// Forged branch for F: [Y, coinbaseID], with TxIndex=2. Folding alone reaches the root.
	forgedBranch := [][]byte{y, cbID.CloneBytes()}
	require.Equal(t, root, merkle.GetMerkleRootFromBranch(forgedBranch, fakeTxID.CloneBytes(), 2),
		"precondition: the forged branch folds to the real header root")

	rootHash, err := chainhash.NewHash(root)
	require.NoError(t, err)
	hdr := setBtcHeaderForTest(t, state, &ltypes.BtcHeader{
		Hash: "deadbeef", Height: 100, MerkleRoot: rootHash.String(),
	})
	forged := &rtypes.BtcTxProof{
		TxData:              base.TxData,
		BlockHeight:         100,
		BlockHash:           hdr.GetHash(),
		TxIndex:             2,
		MerkleProof:         forgedBranch,
		CoinbaseTxData:      serializeBtcTxForTest(t, coinbase),
		CoinbaseMerkleProof: cbBranch,
	}
	_, err = r.validateBtcTxProof("fake-tx-attack", forged)
	require.Equal(t, ErrInvalidBtcProofMerkle, err)
}

// Test_rgbx_validateBtcTxProof_singleTxBlock covers a depth-0 merkle tree (block with only
// the coinbase tx): valid only when both branches are empty, txIndex is 0, and TxData is the
// coinbase tx itself.
func Test_rgbx_validateBtcTxProof_singleTxBlock(t *testing.T) {
	r, state, _, _ := newBtcTxProofFixture(t)
	coinbase := testCoinbaseTx()
	coinbaseData := serializeBtcTxForTest(t, coinbase)
	rootHash := coinbase.TxHash()
	hdr := setBtcHeaderForTest(t, state, &ltypes.BtcHeader{
		Hash: "deadbeef", Height: 100, MerkleRoot: rootHash.String(),
	})
	valid := &rtypes.BtcTxProof{
		TxData:              coinbaseData,
		BlockHeight:         100,
		BlockHash:           hdr.GetHash(),
		TxIndex:             0,
		CoinbaseTxData:      coinbaseData,
		MerkleProof:         nil,
		CoinbaseMerkleProof: nil,
	}
	tx, err := r.validateBtcTxProof("single-tx", valid)
	require.NoError(t, err)
	require.Equal(t, coinbase.TxHash(), tx.TxHash())

	// One branch empty and the other non-empty -> rejected.
	oneSided := cloneProof(valid)
	oneSided.CoinbaseMerkleProof = [][]byte{bytes.Repeat([]byte{1}, 32)}
	_, err = r.validateBtcTxProof("one-sided", oneSided)
	require.Equal(t, ErrInvalidBtcProofMerkle, err)

	oneSided2 := cloneProof(valid)
	oneSided2.MerkleProof = [][]byte{bytes.Repeat([]byte{1}, 32)}
	_, err = r.validateBtcTxProof("one-sided-2", oneSided2)
	require.Equal(t, ErrInvalidBtcProofMerkle, err)

	// Depth 0 with a non-zero txIndex -> rejected.
	badIndex := cloneProof(valid)
	badIndex.TxIndex = 1
	_, err = r.validateBtcTxProof("bad-index", badIndex)
	require.Equal(t, ErrInvalidBtcProofMerkle, err)

	// Depth 0 with a different TxData txid than the coinbase -> rejected.
	badTx := cloneProof(valid)
	badTx.TxData = serializeBtcTxForTest(t, normalTestTx())
	_, err = r.validateBtcTxProof("bad-tx", badTx)
	require.Equal(t, ErrInvalidBtcProofMerkle, err)

	// Depth 0 whose txid does not match the header merkle root -> rejected.
	badRoot := cloneProof(valid)
	other := testCoinbaseTx()
	other.TxOut[0].Value = 1
	otherRoot := other.TxHash()
	badHdr := setBtcHeaderForTest(t, state, &ltypes.BtcHeader{
		Hash: "deadbeef", Height: 100, MerkleRoot: otherRoot.String(),
	})
	badRoot.BlockHash = badHdr.GetHash()
	_, err = r.validateBtcTxProof("bad-root", badRoot)
	require.Equal(t, ErrInvalidBtcProofMerkle, err)
}

// Test_rgbx_validateBtcTxProof_rejectsOutOfRangeIndex covers the txIndex bound:
// folding shifts the index right each level and would otherwise ignore bits above the
// branch depth, letting a valid proof be replayed at a forged high index.
func Test_rgbx_validateBtcTxProof_rejectsOutOfRangeIndex(t *testing.T) {
	r, _, base, _ := newBtcTxProofFixture(t)
	replay := cloneProof(base)
	require.Equal(t, uint32(1), replay.TxIndex)
	replay.TxIndex = 1 | (uint32(1) << uint(len(replay.MerkleProof)))
	_, err := r.validateBtcTxProof("replay-index", replay)
	require.Equal(t, ErrInvalidBtcProofMerkle, err)
}
