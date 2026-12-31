package executor

import (
	"bytes"
	"testing"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/system/dapp"
	"github.com/33cn/chain33/types"
	pty "github.com/33cn/plugin/plugin/dapp/token/types"
	"github.com/stretchr/testify/require"
)

func TestPQTokenExecRestartRollbackReplay(t *testing.T) {
	e := newBatchEnv(t)
	trade := address.ExecAddress("trade")
	transfer := e.raw(t, "Transfer", &types.AssetsTransfer{Cointoken: batchSymbol, To: e.a, Amount: 12345}, e.a, 1)
	deposit := e.raw(t, "TransferToExec", &types.AssetsTransferToExec{Cointoken: batchSymbol, To: trade, Amount: 50001, ExecName: "trade"}, trade, 2)
	withdraw := e.raw(t, "Withdraw", &types.AssetsWithdraw{Cointoken: batchSymbol, To: trade, Amount: 50001, ExecName: "trade"}, trade, 3)
	txs := []*types.Transaction{transfer, deposit, withdraw}
	for _, tx := range txs {
		e.sign(t, tx)
	}
	parent := snapshot(t, e.state)
	apply := func() []*types.ReceiptData {
		var receipts []*types.ReceiptData
		for i, tx := range txs {
			require.NoError(t, e.exec.CheckTx(tx, i))
			r, err := e.exec.Exec(tx, i)
			require.NoError(t, err)
			require.Equal(t, int32(types.ExecOk), r.Ty)
			rd := &types.ReceiptData{Ty: r.Ty, Logs: r.Logs}
			receipts = append(receipts, rd)
			e.localTx(t, tx, rd, i, false)
			if tx == deposit {
				// Exercise the same account API a cancelled order uses: freeze,
				// refund, then withdraw the returned funds via the token dapp.
				_, err = e.accounts.ExecFrozen(e.from, trade, 50001)
				require.NoError(t, err)
				require.Equal(t, int64(50001), e.accounts.LoadExecAccount(e.from, trade).Frozen)
				_, err = e.accounts.ExecActive(e.from, trade, 50001)
				require.NoError(t, err)
				require.Equal(t, int64(50001), e.accounts.LoadExecAccount(e.from, trade).Balance)
			}
		}
		return receipts
	}
	receipts := apply()
	after, indices := snapshot(t, e.state), snapshot(t, e.local)
	e.close()
	e.open(t)
	require.Zero(t, e.accounts.LoadExecAccount(e.from, trade).Balance)
	require.Zero(t, e.accounts.LoadExecAccount(e.from, trade).Frozen)
	for _, tc := range []struct {
		addr          string
		balance, recv int64
		flag          int32
		count         int
	}{
		{e.from, 987655, 50001, dapp.TxIndexFrom, 3}, {e.a, 12345, 12345, dapp.TxIndexTo, 1},
	} {
		msg, err := e.exec.Query_GetAccountTokenAssets(&pty.ReqAccountTokenAssets{Address: tc.addr, Execer: pty.TokenX})
		require.NoError(t, err)
		assets := msg.(*pty.ReplyAccountTokenAssets).TokenAssets
		require.Len(t, assets, 1)
		require.Equal(t, batchSymbol, assets[0].Symbol)
		require.Equal(t, tc.balance, assets[0].Account.Balance)
		msg, err = e.exec.Query_GetAddrReceiverforTokens(&pty.ReqAddrTokens{Addr: tc.addr, Token: []string{batchSymbol}})
		require.NoError(t, err)
		require.Equal(t, tc.recv, msg.(*pty.ReplyAddrRecvForTokens).TokenRecvs[0].Recv)
		msg, err = e.exec.Query_GetTxByToken(&pty.ReqTokenTx{Symbol: batchSymbol, Addr: tc.addr, Flag: tc.flag, Height: -1, Count: 10})
		require.NoError(t, err)
		require.Len(t, msg.(*types.ReplyTxInfos).TxInfos, tc.count)
	}
	for i := len(txs) - 1; i >= 0; i-- {
		e.localTx(t, txs[i], receipts[i], i, true)
	}
	require.Empty(t, snapshot(t, e.local))
	restoreState(t, e.state, parent)
	apply()
	require.Equal(t, after, snapshot(t, e.state))
	require.Equal(t, indices, snapshot(t, e.local))
}

func TestPQTokenSunsetAndLegacyRollback(t *testing.T) {
	e := newBatchEnv(t)
	pqToOld := e.sign(t, e.raw(t, "Transfer", &types.AssetsTransfer{Cointoken: batchSymbol, To: e.b, Amount: 1}, e.b, 4))
	oldToPQ := e.raw(t, "Transfer", &types.AssetsTransfer{Cointoken: batchSymbol, To: e.a, Amount: 2}, e.a, 5)
	oldToPQ.Fee = types.DefaultMinFee
	oldToPQ, err := signTx(oldToPQ, PrivKeyA)
	require.NoError(t, err)
	require.True(t, oldToPQ.CheckSign(199))
	require.NoError(t, oldToPQ.Check(e.cfg, 199, types.DefaultMinFee, 0))
	require.ErrorIs(t, oldToPQ.Check(e.cfg, 200, types.DefaultMinFee, 0), types.ErrQuantumSunset)
	require.NoError(t, pqToOld.Check(e.cfg, 200, types.DefaultMinFee, 0))
	e.exec.SetEnv(200, 0, 0)
	_, err = e.exec.Exec(pqToOld, 0)
	require.NoError(t, err)
	require.Equal(t, int64(1), e.accounts.LoadAccount(e.b).Balance)

	// Before P1 there is no rollback journal; retain the original inverse update.
	legacy := e.raw(t, "Transfer", &types.AssetsTransfer{Cointoken: batchSymbol, To: e.b, Amount: 7}, e.b, 6)
	legacy, err = signTx(legacy, PrivKeyA)
	require.NoError(t, err)
	e.exec.SetEnv(9, 0, 0)
	rd := &types.ReceiptData{Ty: types.ExecOk}
	e.localTx(t, legacy, rd, 1, false)
	_, err = e.local.Get(types.CalcRollbackKey(legacy.Execer, legacy.Hash()))
	require.ErrorIs(t, err, types.ErrNotFound)
	recv, err := getAddrReciver(e.exec.GetLocalDB(), batchSymbol, e.b)
	require.NoError(t, err)
	require.Equal(t, int64(7), recv)
	e.localTx(t, legacy, rd, 1, true)
	recv, err = getAddrReciver(e.exec.GetLocalDB(), batchSymbol, e.b)
	require.NoError(t, err)
	require.Zero(t, recv)
}

func TestBatchPQCost(t *testing.T) {
	const n, rate = 10, types.DefaultMinFee
	e := newBatchEnv(t)
	var outputs []*pty.TokenBatchOutput
	var members []*types.Transaction
	var plainSize, groupSize int
	var plainFee, plainMin int64
	for i := 0; i < n; i++ {
		to := address.PubKeyToAddr(types.PQAddressID, bytes.Repeat([]byte{byte(i)}, 32))
		outputs = append(outputs, &pty.TokenBatchOutput{To: to, Amount: 10000})
		msg := &types.AssetsTransfer{Cointoken: batchSymbol, To: to, Amount: 10000}
		plain := e.sign(t, e.raw(t, "Transfer", msg, to, int64(i+1)))
		plainSize += len(types.Encode(plain))
		plainFee += plain.Fee
		fee, err := plain.GetRealFee(rate)
		require.NoError(t, err)
		plainMin += fee
		members = append(members, e.raw(t, "Transfer", msg, to, int64(i+1)))
	}
	group, err := types.CreateTxGroup(members, rate)
	require.NoError(t, err)
	for i, tx := range group.Txs {
		require.NoError(t, group.SignN(i, batchPQID, e.key))
		groupSize += len(types.Encode(tx))
	}
	require.True(t, group.CheckSign(100))
	require.NoError(t, group.Check(e.cfg, 100, rate, 0))
	groupMin, err := group.GetRealFee(rate)
	require.NoError(t, err)
	batch := e.sign(t, e.batch(t, outputs...))
	batchMin, err := batch.GetRealFee(rate)
	require.NoError(t, err)
	require.Less(t, types.Size(batch), plainSize)
	require.Less(t, batch.Fee, plainFee)
	require.Less(t, batch.Fee, group.Txs[0].Fee)
	t.Logf("signatures, signed member bytes, paid fee, required fee (rate %d)", rate)
	t.Logf("ordinary: %d %d %d %d", n, plainSize, plainFee, plainMin)
	t.Logf("group:    %d %d %d %d", n, groupSize, group.Txs[0].Fee, groupMin)
	t.Logf("batch:    1 %d %d %d", len(types.Encode(batch)), batch.Fee, batchMin)
}
