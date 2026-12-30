package executor

import (
	"bytes"
	"testing"

	"github.com/33cn/chain33/common/merkle"
	"github.com/33cn/plugin/plugin/dapp/rgbx/btcproof"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// signWithdrawConfirmProof produces the M1 RGB20 Confirm threshold signature over the digest
// built from the payout BTC tx parsed out of confirm.BtcTxProof.TxData, exactly as the
// executor verifies it: (burn tx hash, btcTx.TxHash().CloneBytes(), consignmentHash).
func signWithdrawConfirmProof(t *testing.T, priv *btcec.PrivateKey, confirm *rtypes.ConfirmTx) []byte {
	t.Helper()
	btcTx, err := btcproof.ParseTxStrict(confirm.GetBtcTxProof().GetTxData())
	require.NoError(t, err)
	txHash := btcTx.TxHash()
	digest := rtypes.WithdrawConfirmSignDigest(confirm.GetTxHash(),
		txHash.CloneBytes(), confirm.GetConsignmentHash())
	return ecdsa.Sign(priv, digest).Serialize()
}

// testCoinbaseTx returns a deterministic valid coinbase transaction used by synthetic
// block merkle fixtures.
func testCoinbaseTx() *wire.MsgTx {
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Hash: chainhash.Hash{}, Index: wire.MaxPrevOutIndex},
		SignatureScript:  []byte{0x03, 'r', 'g', 'x'},
		Sequence:         wire.MaxTxInSequenceNum,
	})
	tx.AddTxOut(wire.NewTxOut(5_000_000_000, []byte{txscript.OP_TRUE}))
	return tx
}

func serializeBtcTxForTest(t *testing.T, tx *wire.MsgTx) []byte {
	t.Helper()
	buf := bytes.NewBuffer(make([]byte, 0, tx.SerializeSizeStripped()))
	require.NoError(t, tx.SerializeNoWitness(buf))
	return buf.Bytes()
}

// btcBlockFixture is a synthetic Bitcoin block merkle tree whose leaf 0 is a coinbase
// transaction and whose remaining leaves are the given target transactions (block index
// i+1 for txs[i]).
type btcBlockFixture struct {
	coinbaseTxData []byte
	coinbaseBranch [][]byte
	root           string
	branches       [][][]byte
}

func buildBtcBlockFixture(t *testing.T, txs ...*wire.MsgTx) *btcBlockFixture {
	t.Helper()
	coinbase := testCoinbaseTx()
	leaves := make([][]byte, 0, len(txs)+1)
	coinbaseHash := coinbase.TxHash()
	leaves = append(leaves, coinbaseHash.CloneBytes())
	for _, tx := range txs {
		txHash := tx.TxHash()
		leaves = append(leaves, txHash.CloneBytes())
	}
	root, cbBranch := merkle.GetMerkleRootAndBranch(append([][]byte(nil), leaves...), 0)
	rootHash, err := chainhash.NewHash(root)
	require.NoError(t, err)
	branches := make([][][]byte, len(txs))
	for i := range txs {
		_, br := merkle.GetMerkleRootAndBranch(append([][]byte(nil), leaves...), uint32(i+1))
		branches[i] = br
	}
	return &btcBlockFixture{
		coinbaseTxData: serializeBtcTxForTest(t, coinbase),
		coinbaseBranch: cbBranch,
		root:           rootHash.String(),
		branches:       branches,
	}
}

// SingleTargetBlockFixture builds a [coinbase, tx] synthetic block and returns:
// the tx branch, the coinbase tx data, the coinbase branch and the header merkle root.
func singleTargetBlockFixture(t *testing.T, tx *wire.MsgTx) (branch [][]byte, coinbaseTxData []byte, coinbaseBranch [][]byte, root string) {
	t.Helper()
	b := buildBtcBlockFixture(t, tx)
	return b.branches[0], b.coinbaseTxData, b.coinbaseBranch, b.root
}

// setValidCoinbaseProof fills the coinbase fields and main branch for a [coinbase, tx]
// block whose target transaction is encoded in proof.TxData. Returns the header merkle root.
func setValidCoinbaseProof(t *testing.T, proof *rtypes.BtcTxProof) string {
	t.Helper()
	var tx wire.MsgTx
	require.NoError(t, tx.DeserializeNoWitness(bytes.NewReader(proof.TxData)))
	branch, coinbaseTxData, coinbaseBranch, root := singleTargetBlockFixture(t, &tx)
	proof.TxIndex = 1
	proof.MerkleProof = branch
	proof.CoinbaseTxData = coinbaseTxData
	proof.CoinbaseMerkleProof = coinbaseBranch
	return root
}
