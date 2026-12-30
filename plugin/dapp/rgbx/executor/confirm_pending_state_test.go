package executor

import (
	"testing"

	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

// TestConfirmPendingFromStateDB_IgnoresLocalDB covers the consensus gate fix: CheckTx's
// checkConfirm must read the pending record from stateDB. An empty node-local LocalDB must not
// change whether a block is valid.
func TestConfirmPendingFromStateDB_IgnoresLocalDB(t *testing.T) {
	const symbol = "statemint"
	f := newE14ConfirmFixture(t, symbol, rtypes.TyMintAction)
	f.setPayload(t, &rtypes.MintAsset{Symbol: symbol, TotalAmount: 7})

	// Replace LocalDB with a fresh, empty database: no pending record, no tombstones.
	dir, state, emptyLocal := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, state) })
	f.r.SetLocalDB(emptyLocal)

	require.NoError(t, f.r.checkConfirm(testCommitAddr, "txH", f.confirm))
	recp := testExec(t, f.r, rtypes.NameConfirmAction, f.confirm, nil, 0)
	require.NotNil(t, recp)
	applyStateKV(t, f.state, recp.KV)
	acc, err := f.r.newAccount(symbol)
	require.NoError(t, err)
	require.Equal(t, int64(7), acc.LoadAccount(f.ownerUtxo).Balance)
}

// TestConfirmPendingFromStateDB_RejectsMismatches pins the binding checks: the consensus
// pending record must match the confirm's tx hash, action type and (height, index) position.
func TestConfirmPendingFromStateDB_RejectsMismatches(t *testing.T) {
	t.Run("missing state pending despite localdb present", func(t *testing.T) {
		f := newE14ConfirmFixture(t, "statemissing", rtypes.TyMintAction)
		f.setPayload(t, &rtypes.MintAsset{Symbol: "statemissing", TotalAmount: 7})
		f.confirm.TxHash = []byte("no-state-record")
		f.confirm.BtcTxProof = nil // state lookup must fail before proof validation
		require.Equal(t, ErrPendingTxNotExist, f.r.checkConfirm(testCommitAddr, "txH", f.confirm))
	})

	t.Run("stored tx hash mismatch", func(t *testing.T) {
		f := newE14ConfirmFixture(t, "statehash", rtypes.TyMintAction)
		f.setPayload(t, &rtypes.MintAsset{Symbol: "statehash", TotalAmount: 7})
		setTxStateForTest(t, f.state, f.txHash, &rtypes.MintAsset{Symbol: "statehash", TotalAmount: 7},
			&rtypes.PendingTx{
				ActionType: rtypes.TyMintAction, TxBlockHeight: 0, TxIndex: 0,
				TxHash: []byte("someone-else"), Utxo: &rtypes.OutPoint{},
			})
		require.Equal(t, ErrConfirmedHashNotEqual, f.r.checkConfirm(testCommitAddr, "txH", f.confirm))
	})

	t.Run("stored action type mismatch", func(t *testing.T) {
		f := newE14ConfirmFixture(t, "stateaction", rtypes.TyMintAction)
		f.setPayload(t, &rtypes.MintAsset{Symbol: "stateaction", TotalAmount: 7})
		setTxStateForTest(t, f.state, f.txHash, &rtypes.MintAsset{Symbol: "stateaction", TotalAmount: 7},
			&rtypes.PendingTx{
				ActionType: rtypes.TyTransferAction, TxBlockHeight: 0, TxIndex: 0, TxHash: f.txHash,
			})
		require.Equal(t, ErrConfirmActionTypeMismatch, f.r.checkConfirm(testCommitAddr, "txH", f.confirm))
	})

	for _, tc := range []struct {
		name   string
		height int64
		index  int64
	}{
		{"height mismatch", 9, 0},
		{"index mismatch", 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newE14ConfirmFixture(t, "statepos", rtypes.TyMintAction)
			f.setPayload(t, &rtypes.MintAsset{Symbol: "statepos", TotalAmount: 7})
			setTxStateForTest(t, f.state, f.txHash, &rtypes.MintAsset{Symbol: "statepos", TotalAmount: 7},
				&rtypes.PendingTx{
					ActionType: rtypes.TyMintAction, TxBlockHeight: tc.height, TxIndex: tc.index,
					TxHash: f.txHash,
				})
			require.Equal(t, ErrConfirmPendingPositionMismatch,
				f.r.checkConfirm(testCommitAddr, "txH", f.confirm))
		})
	}
}

// TestExecWritesPendingTxToStateDB verifies Exec_Mint / Exec_Transfer / Exec_Withdraw persist
// the PendingTx record into consensus state (receipt KV), so checkConfirm has a stateDB source.
func TestExecWritesPendingTxToStateDB(t *testing.T) {
	t.Run("mint", func(t *testing.T) {
		r := newRgbx().(*rgbx)
		dir, state, _ := util.CreateTestDB()
		defer util.CloseTestDB(dir, state)
		api := &mocks.QueueProtocolAPI{}
		api.On("GetConfig").Return(types.NewChain33Config(types.GetDefaultCfgstring()))
		r.SetAPI(api)
		r.SetStateDB(state)
		r.SetEnv(5, 0, 0)
		tx := signedTestTx("mint-pending-state")
		receipt, err := r.Exec_Mint(&rtypes.MintAsset{Symbol: "mp", TotalAmount: 1,
			GenesisOut: &rtypes.OutPoint{Hash: "h", Index: 0}}, tx, 2)
		require.NoError(t, err)
		require.Len(t, receipt.KV, 1, "payload and pending fields live in one record")
		require.Equal(t, formatTxStateKey(tx.Hash()), receipt.KV[0].Key)
		applyStateKV(t, state, receipt.KV)
		txState := &rtypes.RgbxTxState{}
		require.NoError(t, readTxState(state, tx.Hash(), txState))
		pending := txState.GetPending()
		require.NotNil(t, pending)
		require.NotEmpty(t, txState.GetPayload())
		require.EqualValues(t, rtypes.TyMintAction, pending.ActionType)
		require.Equal(t, tx.Hash(), pending.TxHash)
		require.Equal(t, int64(5), pending.TxBlockHeight)
		require.Equal(t, int64(2), pending.TxIndex)
		payload := &rtypes.MintAsset{}
		require.NoError(t, readTxPayload(state, tx.Hash(), payload))
		require.Equal(t, "mp", payload.GetSymbol())
	})

	t.Run("transfer", func(t *testing.T) {
		r := newRgbx().(*rgbx)
		dir, state, _ := util.CreateTestDB()
		defer util.CloseTestDB(dir, state)
		api := &mocks.QueueProtocolAPI{}
		api.On("GetConfig").Return(types.NewChain33Config(types.GetDefaultCfgstring()))
		r.SetAPI(api)
		r.SetStateDB(state)
		r.SetEnv(6, 0, 0)
		tx := signedTestTx("transfer-pending-state")
		receipt, err := r.Exec_Transfer(&rtypes.TransferAsset{FromUtxo: "aa:0", FromUtxoPkScript: []byte{0x51}}, tx, 1)
		require.NoError(t, err)
		require.Len(t, receipt.KV, 1, "payload and pending fields live in one record")
		require.Equal(t, formatTxStateKey(tx.Hash()), receipt.KV[0].Key)
		applyStateKV(t, state, receipt.KV)
		txState := &rtypes.RgbxTxState{}
		require.NoError(t, readTxState(state, tx.Hash(), txState))
		pending := txState.GetPending()
		require.NotNil(t, pending)
		require.NotEmpty(t, txState.GetPayload())
		require.EqualValues(t, rtypes.TyTransferAction, pending.ActionType)
		require.Equal(t, tx.Hash(), pending.TxHash)
		require.Equal(t, int64(6), pending.TxBlockHeight)
		require.Equal(t, int64(1), pending.TxIndex)
	})

	t.Run("withdraw", func(t *testing.T) {
		r, state, api := newBridgeConfigTestExec(t, bridgeConfigTestChainCfg())
		api.On("Query", ltypes.LightclientX, "GetBtcNetName", mock.Anything).Return(
			&types.ReplyString{Data: "testnet3"}, nil)
		setCrossChainInfoForTest(t, state, "BTC", rtypes.CrossChainAssetBtc, rtypes.BTCChainPrecision,
			newP2WSHDepositFixture(t, frozenVectorA).tssPub)
		acc, err := r.newAccount("xBTC")
		require.NoError(t, err)
		_, err = acc.Mint(testCommitAddr, 1000)
		require.NoError(t, err)
		destAddr, _ := newTestnetWitnessAddr(t)
		r.SetEnv(7, 0, 0)
		tx := signedTestTx("withdraw-pending-state")
		receipt, err := r.Exec_Withdraw(&rtypes.WithdrawAsset{
			Amount: 600, FeeRate: 10, DestinationAddr: destAddr, AssetSymbol: "BTC",
		}, tx, 2)
		require.NoError(t, err)
		var stateCount int
		for _, kv := range receipt.KV {
			require.NotNil(t, kv.Value, "StateDB KV must never use nil-value delete")
			if string(kv.Key) == string(formatTxStateKey(tx.Hash())) {
				stateCount++
			}
		}
		require.Equal(t, 1, stateCount, "withdraw writes one tx-state record")
		applyStateKV(t, state, receipt.KV)
		txState := &rtypes.RgbxTxState{}
		require.NoError(t, readTxState(state, tx.Hash(), txState))
		pending := txState.GetPending()
		require.NotNil(t, pending)
		require.NotEmpty(t, txState.GetPayload())
		require.EqualValues(t, rtypes.TyWithdrawAsset, pending.ActionType)
		require.Equal(t, tx.Hash(), pending.TxHash)
		require.Equal(t, int64(7), pending.TxBlockHeight)
		require.Equal(t, int64(2), pending.TxIndex)
	})
}
