package executor

import (
	"bytes"
	"sync/atomic"
	"testing"

	"github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/common/merkle"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

var depositProofHeightSeq int64 = 1000

// installValidDepositProof replaces deposit.TxProof with a proof that passes the full consensus
// deposit validation: a BTC transaction whose output pays the address's derived P2WSH deposit
// script, with the matching header and confirmation tip installed in state. When register is
// true it also registers the deposit script for the address (BTC-class deposits).
//
// The output script derivation uses the BTC CrossChainInfo pubkey from state; callers must set
// that record first.
func installValidDepositProof(t *testing.T, r *rgbx, state db.DB, deposit *rtypes.DepositAsset,
	seed string, register bool) {
	t.Helper()

	var script []byte
	if info, err := r.getCrossChainInfo(rtypes.BTCSymbol); err == nil {
		if tssPub, perr := rtypes.ParseDepositTssPubKey(info.GetPubkey()); perr == nil {
			if pk, derr := rtypes.DeriveDepositPkScript(deposit.GetDepositAddress(), tssPub); derr == nil {
				script = pk
			}
		}
	}
	if len(script) == 0 {
		script = []byte{0x51}
	}

	tx := &wire.MsgTx{Version: 2}
	tx.TxIn = append(tx.TxIn,
		wire.NewTxIn(&wire.OutPoint{Hash: chainhash.DoubleHashH([]byte(seed)), Index: 0}, nil, nil))
	tx.TxOut = append(tx.TxOut, wire.NewTxOut(deposit.GetAmount(), script))
	var raw bytes.Buffer
	require.NoError(t, tx.SerializeNoWitness(&raw))
	txID := tx.TxHash()
	leaves := [][]byte{txID.CloneBytes()}
	_, branch := merkle.GetMerkleRootAndBranch(leaves, 0)
	rootHash, err := chainhash.NewHash(merkle.GetMerkleRoot(leaves))
	require.NoError(t, err)

	height := atomic.AddInt64(&depositProofHeightSeq, 1)
	blockHash := "deposit-block-" + seed
	setBtcHeaderForTest(t, state, &ltypes.BtcHeader{
		Hash:       blockHash,
		Height:     uint64(height),
		MerkleRoot: rootHash.String(),
	})
	setBtcLastHeaderForTest(t, state, &ltypes.BtcHeader{
		Hash:   "deposit-tip-" + seed,
		Height: uint64(height) + uint64(defaultMinBtcConfirmations) - 1,
	})
	deposit.TxProof = &rtypes.BtcTxProof{
		TxData:      raw.Bytes(),
		BlockHeight: uint64(height),
		BlockHash:   blockHash,
		TxIndex:     0,
		MerkleProof: branch,
	}
	// Pin a network only if the test has not done so already; deposit script derivation reads it.
	if _, ok, err := readPinnedBtcNetName(state); err == nil && !ok {
		setBtcNetNameForTest(t, state, "testnet3")
	}
	if register {
		setDepositScriptRegisteredForTest(t, r, state, deposit.GetDepositAddress())
	}
}
