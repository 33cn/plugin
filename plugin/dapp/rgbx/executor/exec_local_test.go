package executor

import (
	"testing"

	"github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/require"
)

func testSetKV(t *testing.T, db db.DB, kvSet *types.LocalDBSet, del bool) {

	var err error
	for _, kv := range kvSet.GetKV() {
		if !del {
			err = db.Set(kv.Key, kv.Value)
			require.Nil(t, err)
			continue
		}
		if kv.Value == nil {
			err = db.Delete(kv.Key)
		} else {
			err = db.Set(kv.Key, kv.Value)
		}
		require.Nil(t, err)
	}
}

func TestRgbx_ExecLocal_Mint(t *testing.T) {

	r := newRgbx()
	tx, err := r.GetExecutorType().CreateTransaction(rtypes.NameMintAction, &rtypes.MintAsset{})
	require.Nil(t, err)

	dir, db, local := util.CreateTestDB()
	defer util.CloseTestDB(dir, db)
	r.SetLocalDB(local)
	kvSet, err := r.ExecLocal(tx, &types.ReceiptData{Logs: []*types.ReceiptLog{{
		Ty: rtypes.TyPendingTxLog, Log: types.Encode(&rtypes.PendingTx{ActionType: rtypes.TyMintAction})}}}, 0)
	require.Nil(t, err)
	testSetKV(t, db, kvSet, false)

	pendTx := &rtypes.PendingTx{}
	key := formatPendingTxKey(0, 0)
	require.Nil(t, readDB(local, key, pendTx))
	require.Equal(t, int32(rtypes.TyMintAction), pendTx.ActionType)
	kvSet, err = r.ExecDelLocal(tx, nil, 0)
	require.Nil(t, err)
	testSetKV(t, db, kvSet, true)
	_, err = db.Get(key)
	require.Equal(t, types.ErrNotFound, err)
}

func TestRgbx_ExecLocal_Transfer(t *testing.T) {
	r := newRgbx()
	tx, err := r.GetExecutorType().CreateTransaction(rtypes.NameTransferAction, &rtypes.TransferAsset{})
	require.Nil(t, err)

	dir, db, local := util.CreateTestDB()
	defer util.CloseTestDB(dir, db)
	r.SetLocalDB(local)
	kvSet, err := r.ExecLocal(tx, &types.ReceiptData{Logs: []*types.ReceiptLog{{
		Ty: rtypes.TyPendingTxLog, Log: types.Encode(&rtypes.PendingTx{ActionType: rtypes.TyTransferAction})}}}, 0)
	require.Nil(t, err)
	testSetKV(t, db, kvSet, false)

	pendTx := &rtypes.PendingTx{}
	key := formatPendingTxKey(0, 0)
	require.Nil(t, readDB(local, key, pendTx))
	require.Equal(t, int32(rtypes.TyTransferAction), pendTx.ActionType)
	kvSet, err = r.ExecDelLocal(tx, nil, 0)
	require.Nil(t, err)
	testSetKV(t, db, kvSet, true)
	_, err = db.Get(key)
	require.Equal(t, types.ErrNotFound, err)

}

func TestRgbx_ExecLocal_Confirm(t *testing.T) {

	r := newRgbx()
	tx, err := r.GetExecutorType().CreateTransaction(rtypes.NameConfirmAction, &rtypes.ConfirmTx{ConfirmedBlockHeight: 1})
	require.Nil(t, err)

	dir, db, local := util.CreateTestDB()
	defer util.CloseTestDB(dir, db)
	r.SetLocalDB(local)
	kvSet, err := r.ExecLocal(tx, &types.ReceiptData{Logs: []*types.ReceiptLog{{
		Ty: types.TyLogMint}}}, 0)
	require.Nil(t, err)
	testSetKV(t, db, kvSet, false)

	pendTx := &rtypes.PendingTx{}
	key := formatPendingTxKey(0, 0)
	require.Nil(t, readDB(local, key, pendTx))
	require.True(t, pendTx.Confirmed)
	heightData := &types.Int64{}
	require.Nil(t, readDB(local, []byte(confirmedHeightKey), heightData))
	require.Equal(t, int64(1), heightData.Data)

	kvSet, err = r.ExecDelLocal(tx, nil, 0)
	require.Nil(t, err)
	testSetKV(t, db, kvSet, true)
	_, err = db.Get(key)
	require.Equal(t, types.ErrNotFound, err)
	_, err = db.Get([]byte(confirmedHeightKey))
	require.Equal(t, types.ErrNotFound, err)
}

func TestRgbx_ExecLocal_DepositAsset(t *testing.T) {
	r := newRgbx()
	tx, err := r.GetExecutorType().CreateTransaction(rtypes.NameDepositAssetAction, &rtypes.DepositAsset{})
	require.Nil(t, err)

	dir, db, local := util.CreateTestDB()
	defer util.CloseTestDB(dir, db)
	r.SetLocalDB(local)
	kvSet, err := r.ExecLocal(tx, &types.ReceiptData{Logs: []*types.ReceiptLog{{
		Ty: rtypes.TyPendingTxLog, Log: types.Encode(&rtypes.PendingTx{ActionType: rtypes.TyDepositAsset})}}}, 0)
	require.Nil(t, err)
	testSetKV(t, db, kvSet, false)

	pendTx := &rtypes.PendingTx{}
	key := formatPendingTxKey(0, 0)
	require.Equal(t, types.ErrNotFound, readDB(local, key, pendTx))

	kvSet, err = r.ExecDelLocal(tx, nil, 0)
	require.Nil(t, err)
	testSetKV(t, db, kvSet, true)
	_, err = db.Get(key)
	require.Equal(t, types.ErrNotFound, err)
}

func TestRgbx_ExecLocal_WithdrawAsset(t *testing.T) {
	r := newRgbx()
	tx, err := r.GetExecutorType().CreateTransaction(rtypes.NameWithdrawAssetAction, &rtypes.WithdrawAsset{})
	require.Nil(t, err)

	dir, db, local := util.CreateTestDB()
	defer util.CloseTestDB(dir, db)
	r.SetLocalDB(local)
	kvSet, err := r.ExecLocal(tx, &types.ReceiptData{Logs: []*types.ReceiptLog{{
		Ty: rtypes.TyPendingTxLog, Log: types.Encode(&rtypes.PendingTx{ActionType: rtypes.TyWithdrawAsset})}}}, 0)
	require.Nil(t, err)
	testSetKV(t, db, kvSet, false)

	pendTx := &rtypes.PendingTx{}
	key := formatPendingTxKey(0, 0)
	require.Nil(t, readDB(local, key, pendTx))
	require.Equal(t, int32(rtypes.TyWithdrawAsset), pendTx.ActionType)

	// The withdrawal is also indexed by tx hash, which is the only handle
	// get-withdraw-status has.
	index := &rtypes.TxBlockIndex{}
	require.Nil(t, readDB(local, formatPendingTxHashKey(tx.Hash()), index))
	require.Equal(t, int64(0), index.GetBlockHeight())
	require.Equal(t, int64(0), index.GetTxIndex())

	kvSet, err = r.ExecDelLocal(tx, nil, 0)
	require.Nil(t, err)
	testSetKV(t, db, kvSet, true)
	_, err = db.Get(key)
	require.Equal(t, types.ErrNotFound, err)
	_, err = db.Get(formatPendingTxHashKey(tx.Hash()))
	require.Equal(t, types.ErrNotFound, err)
}

// TestRgbx_ExecLocal_WithdrawHashIndexRemovedByConfirm proves the hash index is not left
// behind after the bridge confirms the burn: otherwise a later status query would keep
// reporting the stale pending record.
func TestRgbx_ExecLocal_WithdrawHashIndexRemovedByConfirm(t *testing.T) {
	r := newRgbx()
	withdrawTx, err := r.GetExecutorType().CreateTransaction(rtypes.NameWithdrawAssetAction, &rtypes.WithdrawAsset{})
	require.Nil(t, err)

	dir, db, local := util.CreateTestDB()
	defer util.CloseTestDB(dir, db)
	r.SetLocalDB(local)
	require.NoError(t, db.Set(formatPendingTxKey(7, 2), types.Encode(&rtypes.PendingTx{
		TxBlockHeight: 7, TxIndex: 2, TxHash: withdrawTx.Hash(), FromAddress: "from",
	})))
	require.NoError(t, db.Set(formatPendingTxHashKey(withdrawTx.Hash()),
		types.Encode(&rtypes.TxBlockIndex{BlockHeight: 7, TxIndex: 2})))

	confirmTx, err := r.GetExecutorType().CreateTransaction(rtypes.NameConfirmAction, &rtypes.ConfirmTx{
		TxBlockHeight: 7, TxIndex: 2,
	})
	require.Nil(t, err)
	kvSet, err := r.ExecLocal(confirmTx, &types.ReceiptData{Logs: []*types.ReceiptLog{{
		Ty: types.TyLogBurn}}}, 0)
	require.Nil(t, err)
	testSetKV(t, db, kvSet, true)

	_, err = db.Get(formatPendingTxHashKey(withdrawTx.Hash()))
	require.Equal(t, types.ErrNotFound, err)
}

// TestRgbx_ExecLocal_ConfirmNoopDoesNotSettle covers L3: Exec_Confirm returns an empty ExecOk
// receipt (no logs) whenever the certified BTC tx lacks a valid rgbx OP_RETURN commitment
// (opRet output missing / out of range / not OP_RETURN) or on timeout. In those cases
// consensus does not settle, so ExecLocal_Confirm must leave the local pending record and the
// confirmed-height watermark untouched. A real settlement receipt does update both.
func TestRgbx_ExecLocal_ConfirmNoopDoesNotSettle(t *testing.T) {
	const symbol = "localnoop"
	for _, tc := range []struct {
		name        string
		opRetOutIdx int32
	}{
		{"missing opRet output", -1},
		{"opRet output out of range", 5},
		{"opRet output not OP_RETURN", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newE14ConfirmFixture(t, symbol+tc.name, rtypes.TyMintAction)
			f.setPayload(t, &rtypes.MintAsset{Symbol: symbol + tc.name, TotalAmount: 7})
			f.confirm.UtxoProof.OpRetOutputIdx = tc.opRetOutIdx

			confirmedTx, err := f.r.GetExecutorType().CreateTransaction(rtypes.NameConfirmAction, f.confirm)
			require.NoError(t, err)

			// Pre-existing local state: pending record + earlier watermark + hash index.
			require.NoError(t, f.state.Set([]byte(confirmedHeightKey), types.Encode(&types.Int64{Data: 3})))
			require.NoError(t, f.state.Set(formatPendingTxHashKey(f.txHash),
				types.Encode(&rtypes.TxBlockIndex{BlockHeight: 0, TxIndex: 0})))

			receipt, err := f.r.Exec_Confirm(f.confirm, confirmedTx, 0)
			require.NoError(t, err)
			require.Empty(t, receipt.Logs, "no-op confirm must return an empty ExecOk receipt")

			kvSet, err := f.r.ExecLocal(confirmedTx, &types.ReceiptData{Ty: receipt.Ty, Logs: receipt.Logs}, 0)
			require.NoError(t, err)
			testSetKV(t, f.state, kvSet, true)

			pending := &rtypes.PendingTx{}
			require.NoError(t, readDB(f.local, formatPendingTxKey(0, 0), pending))
			require.False(t, pending.GetConfirmed(), "no-op confirm must not mark pending confirmed")
			require.NotEmpty(t, pending.GetTxHash(), "no-op confirm must not remove pending record")
			height := &types.Int64{}
			require.NoError(t, readDB(f.local, []byte(confirmedHeightKey), height))
			require.Equal(t, int64(3), height.GetData(), "no-op confirm must not advance watermark")
			idx := &rtypes.TxBlockIndex{}
			require.NoError(t, readDB(f.local, formatPendingTxHashKey(f.txHash), idx),
				"no-op confirm must not drop the hash index")
		})
	}

	t.Run("real confirm updates local pending and watermark", func(t *testing.T) {
		const realSymbol = "localreal"
		f := newE14ConfirmFixture(t, realSymbol, rtypes.TyMintAction)
		f.setPayload(t, &rtypes.MintAsset{Symbol: realSymbol, TotalAmount: 7})
		f.confirm.ConfirmedBlockHeight = 9
		require.NoError(t, f.state.Set([]byte(confirmedHeightKey), types.Encode(&types.Int64{Data: 3})))

		confirmedTx, err := f.r.GetExecutorType().CreateTransaction(rtypes.NameConfirmAction, f.confirm)
		require.NoError(t, err)
		receipt, err := f.r.Exec_Confirm(f.confirm, confirmedTx, 0)
		require.NoError(t, err)
		require.NotEmpty(t, receipt.Logs, "real settlement must emit receipt logs")

		kvSet, err := f.r.ExecLocal(confirmedTx, &types.ReceiptData{Ty: receipt.Ty, Logs: receipt.Logs}, 0)
		require.NoError(t, err)
		testSetKV(t, f.state, kvSet, true)

		pending := &rtypes.PendingTx{}
		require.NoError(t, readDB(f.local, formatPendingTxKey(0, 0), pending))
		require.True(t, pending.GetConfirmed(), "real confirm must mark pending confirmed")
		height := &types.Int64{}
		require.NoError(t, readDB(f.local, []byte(confirmedHeightKey), height))
		require.Equal(t, int64(9), height.GetData(), "real confirm must advance watermark")
	})
}

// TestRgbx_ExecLocal_ConfirmTimeout covers local side effects of a timeout confirm: it is a
// no-op (Exec_Confirm returns an empty receipt), so it must neither remove the local pending
// record nor advance/rewind the confirmed-height watermark.
func TestRgbx_ExecLocal_ConfirmTimeout(t *testing.T) {
	r := newRgbx()
	tx, err := r.GetExecutorType().CreateTransaction(rtypes.NameConfirmAction, &rtypes.ConfirmTx{
		TxBlockHeight: 1, TxIndex: 2, Timeout: true, ConfirmedBlockHeight: 5,
	})
	require.NoError(t, err)

	dir, db, local := util.CreateTestDB()
	defer util.CloseTestDB(dir, db)
	r.SetLocalDB(local)
	require.NoError(t, db.Set(formatPendingTxKey(1, 2), types.Encode(&rtypes.PendingTx{
		TxBlockHeight: 1, TxIndex: 2, TxHash: []byte("pending-timeout"),
	})))
	require.NoError(t, db.Set([]byte(confirmedHeightKey), types.Encode(&types.Int64{Data: 3})))

	kvSet, err := r.ExecLocal(tx, &types.ReceiptData{}, 0)
	require.NoError(t, err)
	testSetKV(t, db, kvSet, true)

	pending := &rtypes.PendingTx{}
	require.NoError(t, readDB(local, formatPendingTxKey(1, 2), pending))
	require.Equal(t, []byte("pending-timeout"), pending.GetTxHash(), "timeout must not remove pending")

	height := &types.Int64{}
	require.NoError(t, readDB(local, []byte(confirmedHeightKey), height))
	require.Equal(t, int64(3), height.GetData(), "timeout must not change the confirmed-height watermark")
}
