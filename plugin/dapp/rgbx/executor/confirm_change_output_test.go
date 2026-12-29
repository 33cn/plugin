package executor

import (
	"bytes"
	"testing"

	"github.com/33cn/chain33/common/merkle"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// stripOwnerOutput rebuilds the certified BTC spend tx with only the OP_RETURN commitment output
// (no opRetIdx+1 owner/change output).
func stripOwnerOutput(t *testing.T, f *e14ConfirmFixture) {
	t.Helper()
	commitment, err := txscript.NullDataScript(f.txHash)
	require.NoError(t, err)
	tx := &wire.MsgTx{Version: 2}
	tx.TxIn = append(tx.TxIn, wire.NewTxIn(&wire.OutPoint{Hash: *f.prevHash, Index: 0}, nil, nil))
	tx.TxOut = append(tx.TxOut, wire.NewTxOut(0, commitment))
	buf := new(bytes.Buffer)
	require.NoError(t, tx.SerializeNoWitness(buf))
	txid := tx.TxHash()
	leaves := [][]byte{txid.CloneBytes()}
	_, branch := merkle.GetMerkleRootAndBranch(leaves, 0)
	rootHash, err := chainhash.NewHash(merkle.GetMerkleRoot(leaves))
	require.NoError(t, err)
	hdr := setBtcHeaderForTest(t, f.state, &ltypes.BtcHeader{
		Hash: "no-owner-" + string(f.txHash), Height: e14ProofHeight, MerkleRoot: rootHash.String(),
	})
	f.confirm.BtcTxProof = &rtypes.BtcTxProof{
		TxData:      buf.Bytes(),
		BlockHeight: e14ProofHeight,
		BlockHash:   hdr.GetHash(),
		TxIndex:     0,
		MerkleProof: branch,
	}
}

func Test_Confirm_FullBalanceTransferWithoutChangeOutputSucceeds(t *testing.T) {
	const symbol = "fullbal"
	addr, _ := util.Genaddress()
	f := newE14ConfirmFixture(t, symbol, rtypes.TyTransferAction)
	f.fundAsset(t, symbol, 5)
	f.setPayload(t, &rtypes.TransferAsset{
		Symbol: symbol, Amount: 5, FromUtxo: f.pendingUtxo, To: addr,
	})
	stripOwnerOutput(t, f)

	require.NoError(t, f.r.checkConfirm(testCommitAddr, "txH", f.confirm),
		"full-balance transfer owes no change and must not require opRetIdx+1")

	tx := &types.Transaction{}
	tx.Sign(types.SECP256K1, testPriv)
	_, err := f.r.Exec_Confirm(f.confirm, tx, 0)
	require.NoError(t, err, "full-balance transfer must settle without a change output")
}

func Test_Confirm_MissingChangeOutputRejectedWhenChangeOwed(t *testing.T) {
	const symbol = "owedchange"
	addr, _ := util.Genaddress()
	f := newE14ConfirmFixture(t, symbol, rtypes.TyTransferAction)
	f.fundAsset(t, symbol, 10)
	f.setPayload(t, &rtypes.TransferAsset{
		Symbol: symbol, Amount: 3, FromUtxo: f.pendingUtxo, To: addr,
	})
	stripOwnerOutput(t, f)

	require.ErrorIs(t, f.r.checkConfirm(testCommitAddr, "txH", f.confirm),
		ErrConfirmOutputIndexOutOfRange)

	tx := &types.Transaction{}
	tx.Sign(types.SECP256K1, testPriv)
	_, err := f.r.Exec_Confirm(f.confirm, tx, 0)
	require.ErrorIs(t, err, ErrConfirmOutputIndexOutOfRange)
}
