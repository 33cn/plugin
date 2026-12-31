package executor

import (
	"testing"

	"github.com/33cn/chain33/account"
	"github.com/33cn/chain33/common/address"
	_ "github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
	pty "github.com/33cn/plugin/plugin/dapp/trade/types"
	"github.com/stretchr/testify/require"
)

// Reconcile the order and both account ledgers, without pretending that a
// native pq.Migrate transaction can move a token or cancel an order.
func TestPQTradeExit(t *testing.T) {
	setTradeForks(t, 0)
	env := newStatusGateEnv(t)
	const total = int64(200)
	old, escrow := string(Nodes[1]), address.ExecAddress(pty.TradeX)
	key, err := leansphincs.Driver{}.GenKey()
	require.NoError(t, err)
	dest := address.PubKeyToAddr(types.PQAddressID, key.PubKey().Bytes())
	db, err := account.NewAccountDB(chain33TestCfg, AssetExecToken, SymbolA, env.stateDB)
	require.NoError(t, err)
	check := func(r *types.Receipt, err error) {
		t.Helper()
		require.NoError(t, err)
		require.EqualValues(t, types.ExecOk, r.Ty)
		require.NotEmpty(t, r.Logs)
	}
	db.SaveAccount(&types.Account{Addr: old, Balance: total})
	check(db.TransferToExec(old, escrow, total))
	id := execBuyLimit(t, env, 2, 100)
	require.Equal(t, total, db.LoadExecAccount(old, escrow).Frozen)
	require.Zero(t, db.LoadExecAccount(old, escrow).Balance)
	require.Zero(t, db.LoadAccount(old).Balance)
	cancel, err := pty.CreateRawTradeRevokeBuyTx(chain33TestCfg, &pty.TradeRevokeBuyTx{BuyID: id})
	require.NoError(t, err)
	cancel, err = signTx(cancel, PrivKeyB)
	require.NoError(t, err)
	check(env.driver.Exec(cancel, 0))
	require.EqualValues(t, pty.TradeOrderStatusBuyRevoked, loadBuyOrder(t, env, id).Status)
	require.Zero(t, db.LoadExecAccount(old, escrow).Frozen)
	require.Equal(t, total, db.LoadExecAccount(old, escrow).Balance)
	check(db.TransferWithdraw(old, escrow, total))
	require.Equal(t, total, db.LoadAccount(old).Balance)
	require.Zero(t, db.LoadExecAccount(old, escrow).Balance)
	check(db.Transfer(old, dest, total))
	require.Zero(t, db.LoadAccount(old).Balance)
	require.Zero(t, db.LoadAccount(escrow).Balance)
	require.Equal(t, total, db.LoadAccount(dest).Balance)
}
