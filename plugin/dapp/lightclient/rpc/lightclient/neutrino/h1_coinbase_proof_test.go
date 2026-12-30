package neutrino

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/33cn/chain33/common/merkle"
	"github.com/33cn/chain33/types"
	typesmocks "github.com/33cn/chain33/types/mocks"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

func h1TestTx() *wire.MsgTx {
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.DoubleHashH([]byte("h1-neutrino")), Index: 0}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(1000, []byte{txscript.OP_TRUE}))
	return tx
}

// newH1SpvFixture returns a valid proof for tx in a synthetic block [coinbase, tx], the
// encoded header carrying the matching merkle root, and the txid/confirmations to expect.
func newH1SpvFixture(t *testing.T) (*rtypes.BtcTxProof, *ltypes.BtcHeader, string) {
	t.Helper()
	tx := h1TestTx()
	txData := serializeTestTx(t, tx)
	cb := proofTestCoinbaseTx()
	cbID := cb.TxHash()
	txID := tx.TxHash()
	leaves := [][]byte{cbID.CloneBytes(), txID.CloneBytes()}
	root, cbBranch := merkle.GetMerkleRootAndBranch(append([][]byte(nil), leaves...), 0)
	_, txBranch := merkle.GetMerkleRootAndBranch(append([][]byte(nil), leaves...), 1)
	rootHash, err := chainhash.NewHash(root)
	require.NoError(t, err)
	const blockHash = "00000000000000000000000000000000000000000000000000000000000000bb"
	header := &ltypes.BtcHeader{
		Hash:          blockHash,
		Confirmations: 6,
		Height:        100,
		MerkleRoot:    rootHash.String(),
	}
	proof := &rtypes.BtcTxProof{
		TxData:              txData,
		BlockHash:           blockHash,
		BlockHeight:         100,
		TxIndex:             1,
		MerkleProof:         txBranch,
		CoinbaseTxData:      serializeTestTx(t, cb),
		CoinbaseMerkleProof: cbBranch,
	}
	return proof, header, txID.String()
}

func h1HeaderClient(t *testing.T, header *ltypes.BtcHeader) *neutrinoClient {
	t.Helper()
	chain := &typesmocks.Chain33Client{}
	chain.On("QueryChain", mock.Anything, mock.Anything).Return(
		func(_ context.Context, in *types.ChainExecutor, _ ...grpc.CallOption) (*types.Reply, error) {
			if in.GetFuncName() != "GetBtcHeader" {
				return nil, fmt.Errorf("unexpected query %s", in.GetFuncName())
			}
			return &types.Reply{IsOk: true, Msg: types.Encode(header)}, nil
		}, nil)
	return &neutrinoClient{ctx: context.Background(), mainChainGrpc: chain}
}

func Test_VerifyDepositSpv_coinbaseBinding(t *testing.T) {
	proof, header, wantTxID := newH1SpvFixture(t)
	n := h1HeaderClient(t, header)

	txid, confs, err := n.VerifyDepositSpvWithConfirmations(proof)
	require.NoError(t, err)
	require.Equal(t, wantTxID, txid)
	require.Equal(t, uint64(6), confs)

	clone := func() *rtypes.BtcTxProof {
		out := *proof
		out.CoinbaseTxData = append([]byte(nil), proof.CoinbaseTxData...)
		out.MerkleProof = append([][]byte(nil), proof.MerkleProof...)
		out.CoinbaseMerkleProof = append([][]byte(nil), proof.CoinbaseMerkleProof...)
		return &out
	}

	// Missing coinbase data / proof.
	p := clone()
	p.CoinbaseTxData = nil
	require.ErrorContains(t, n.VerifyDepositSpv(p), "empty coinbase tx data")
	p = clone()
	p.CoinbaseMerkleProof = nil
	require.ErrorContains(t, n.VerifyDepositSpv(p), "invalid spv merkle proof")

	// Coinbase trailing bytes and non-coinbase tx.
	p = clone()
	p.CoinbaseTxData = append(p.CoinbaseTxData, 0x00)
	require.ErrorContains(t, n.VerifyDepositSpv(p), "decode coinbase tx")
	p = clone()
	normal := wire.NewMsgTx(wire.TxVersion)
	normal.AddTxIn(wire.NewTxIn(&wire.OutPoint{Hash: chainhash.Hash{1}, Index: 0}, nil, nil))
	normal.AddTxOut(wire.NewTxOut(1, []byte{txscript.OP_TRUE}))
	p.CoinbaseTxData = serializeTestTx(t, normal)
	require.ErrorContains(t, n.VerifyDepositSpv(p), "not a coinbase")

	// Wrong branch element length and unequal branch depth.
	p = clone()
	p.MerkleProof = [][]byte{bytes.Repeat([]byte{1}, 31)}
	require.ErrorContains(t, n.VerifyDepositSpv(p), "invalid spv merkle proof")
	p = clone()
	p.MerkleProof = append(p.MerkleProof, bytes.Repeat([]byte{1}, 32))
	require.ErrorContains(t, n.VerifyDepositSpv(p), "invalid spv merkle proof")
}

// Test_VerifyDepositSpv_rejectsFakeTxDepthAttack covers the lightclient verifier's copy of H1.
func Test_VerifyDepositSpv_rejectsFakeTxDepthAttack(t *testing.T) {
	proof, _, _ := newH1SpvFixture(t)
	var fakeTx wire.MsgTx
	require.NoError(t, fakeTx.DeserializeNoWitness(bytes.NewReader(proof.TxData)))
	fakeTxID := fakeTx.TxHash()

	y := bytes.Repeat([]byte{0x6b}, 32)
	tID := merkle.GetMerkleRootFromBranch([][]byte{y}, fakeTxID.CloneBytes(), 0)
	cb := proofTestCoinbaseTx()
	cbID := cb.TxHash()
	leaves := [][]byte{cbID.CloneBytes(), tID}
	root, cbBranch := merkle.GetMerkleRootAndBranch(append([][]byte(nil), leaves...), 0)
	forgedBranch := [][]byte{y, cbID.CloneBytes()}
	require.Equal(t, root, merkle.GetMerkleRootFromBranch(forgedBranch, fakeTxID.CloneBytes(), 2))
	rootHash, err := chainhash.NewHash(root)
	require.NoError(t, err)

	forged := &rtypes.BtcTxProof{
		TxData:              proof.TxData,
		BlockHash:           proof.BlockHash,
		BlockHeight:         proof.BlockHeight,
		TxIndex:             2,
		MerkleProof:         forgedBranch,
		CoinbaseTxData:      serializeTestTx(t, cb),
		CoinbaseMerkleProof: cbBranch,
	}
	header := &ltypes.BtcHeader{
		Hash:          proof.BlockHash,
		Confirmations: 6,
		Height:        proof.BlockHeight,
		MerkleRoot:    rootHash.String(),
	}
	n := h1HeaderClient(t, header)
	err = n.VerifyDepositSpv(forged)
	require.ErrorContains(t, err, "invalid spv merkle proof")
	require.ErrorContains(t, err, "depth mismatch")
}

// Test_VerifyDepositSpv_singleTxBlock covers a depth-0 merkle tree (single-tx block,
// coinbase only): valid only with both branches empty, txIndex 0 and TxData == coinbase.
func Test_VerifyDepositSpv_singleTxBlock(t *testing.T) {
	coinbase := proofTestCoinbaseTx()
	coinbaseData := serializeTestTx(t, coinbase)
	coinbaseID := coinbase.TxHash()
	const blockHash = "00000000000000000000000000000000000000000000000000000000000000cc"
	header := &ltypes.BtcHeader{
		Hash:          blockHash,
		Confirmations: 6,
		Height:        100,
		MerkleRoot:    coinbaseID.String(),
	}
	n := h1HeaderClient(t, header)
	valid := &rtypes.BtcTxProof{
		TxData:         coinbaseData,
		BlockHash:      blockHash,
		BlockHeight:    100,
		TxIndex:        0,
		CoinbaseTxData: coinbaseData,
	}
	txid, confs, err := n.VerifyDepositSpvWithConfirmations(valid)
	require.NoError(t, err)
	require.Equal(t, coinbaseID.String(), txid)
	require.Equal(t, uint64(6), confs)

	clone := func() *rtypes.BtcTxProof {
		out := *valid
		out.CoinbaseTxData = append([]byte(nil), valid.CoinbaseTxData...)
		out.MerkleProof = append([][]byte(nil), valid.MerkleProof...)
		out.CoinbaseMerkleProof = append([][]byte(nil), valid.CoinbaseMerkleProof...)
		return &out
	}

	p := clone()
	p.CoinbaseMerkleProof = [][]byte{bytes.Repeat([]byte{1}, 32)}
	require.ErrorContains(t, n.VerifyDepositSpv(p), "invalid spv merkle proof")
	p = clone()
	p.MerkleProof = [][]byte{bytes.Repeat([]byte{1}, 32)}
	require.ErrorContains(t, n.VerifyDepositSpv(p), "invalid spv merkle proof")
	p = clone()
	p.TxIndex = 1
	require.ErrorContains(t, n.VerifyDepositSpv(p), "invalid spv merkle proof")
	p = clone()
	p.TxData = serializeTestTx(t, h1TestTx())
	require.ErrorContains(t, n.VerifyDepositSpv(p), "invalid spv merkle proof")

	// Wrong header root for a depth-0 proof.
	other := proofTestCoinbaseTx()
	other.TxOut[0].Value = 1
	badHeader := &ltypes.BtcHeader{
		Hash:          blockHash,
		Confirmations: 6,
		Height:        100,
		MerkleRoot:    other.TxHash().String(),
	}
	require.ErrorContains(t, h1HeaderClient(t, badHeader).VerifyDepositSpv(clone()), "spv merkle root mismatch")
}

// Test_VerifyDepositSpv_rejectsOutOfRangeIndex covers the txIndex bound in the lightclient
// verifier: replaying a valid depth-1 proof with bit 1<<depth set must fail.
func Test_VerifyDepositSpv_rejectsOutOfRangeIndex(t *testing.T) {
	proof, header, _ := newH1SpvFixture(t)
	n := h1HeaderClient(t, header)
	_, _, err := n.VerifyDepositSpvWithConfirmations(proof)
	require.NoError(t, err)

	replay := *proof
	replay.TxIndex = 1 | (uint32(1) << uint(len(proof.MerkleProof)))
	err = n.VerifyDepositSpv(&replay)
	require.ErrorContains(t, err, "invalid spv merkle proof")
	require.ErrorContains(t, err, "tx index out of range")
}
