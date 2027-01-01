package executor

import (
	"encoding/hex"
	"testing"

	"github.com/33cn/chain33/account"
	apimock "github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common/address"
	dbm "github.com/33cn/chain33/common/db"
	_ "github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
	pty "github.com/33cn/plugin/plugin/dapp/unfreeze/types"
	"github.com/stretchr/testify/require"
)

// The initiator and beneficiary must each exit their own share. Here the
// withdrawal and termination have the same block time (no further vesting).
func TestPQUnfreezeExit(t *testing.T) {
	const total = int64(10000)
	a, b, escrow := string(Nodes[0]), string(Nodes[1]), address.ExecAddress(pty.UnfreezeX)
	state, err := dbm.NewGoMemDB("pq", "", 100)
	require.NoError(t, err)
	defer state.Close()
	db, err := account.NewAccountDB(chain33TestCfg, AssetExecPara, Symbol, state)
	require.NoError(t, err)
	check := func(r *types.Receipt, err error) {
		t.Helper()
		require.NoError(t, err)
		require.EqualValues(t, types.ExecOk, r.Ty)
		require.NotEmpty(t, r.Logs)
	}
	db.SaveAccount(&types.Account{Addr: a, Balance: total})
	check(db.TransferToExec(a, escrow, total))
	api := new(apimock.QueueProtocolAPI)
	api.On("GetConfig").Return(chain33TestCfg)
	exec := newUnfreeze()
	exec.SetAPI(api)
	exec.SetStateDB(state)
	h := chain33TestCfg.GetDappFork(pty.UnfreezeX, pty.ForkUnfreezeIDX)
	exec.SetEnv(h, 10, 1)
	ty := new(pty.UnfreezeType)
	ty.SetConfig(chain33TestCfg)
	create, err := ty.RPC_UnfreezeCreateTx(&pty.UnfreezeCreate{StartTime: 10, AssetExec: AssetExecPara, AssetSymbol: Symbol, TotalCount: total, Beneficiary: b, Means: "FixAmount", MeansOpt: &pty.UnfreezeCreate_FixAmount{FixAmount: &pty.FixAmount{Period: 10, Amount: 2}}})
	require.NoError(t, err)
	create, err = signTx(create, PrivKeyA)
	require.NoError(t, err)
	check(exec.Exec(create, 1))
	require.Equal(t, total, db.LoadExecAccount(a, escrow).Frozen)
	id := hex.EncodeToString(create.Hash())
	exec.SetEnv(h+1, 20, 1)
	withdraw, err := ty.RPC_UnfreezeWithdrawTx(&pty.UnfreezeWithdraw{UnfreezeID: id})
	require.NoError(t, err)
	withdraw, err = signTx(withdraw, PrivKeyB)
	require.NoError(t, err)
	check(exec.Exec(withdraw, 1))
	vested := db.LoadExecAccount(b, escrow).Balance
	require.Positive(t, vested)
	require.Less(t, vested, total)
	require.Equal(t, total-vested, db.LoadExecAccount(a, escrow).Frozen)
	terminate, err := ty.RPC_UnfreezeTerminateTx(&pty.UnfreezeTerminate{UnfreezeID: id})
	require.NoError(t, err)
	terminate, err = signTx(terminate, PrivKeyA)
	require.NoError(t, err)
	check(exec.Exec(terminate, 2))
	for old, amount := range map[string]int64{a: total - vested, b: vested} {
		key, err := leansphincs.Driver{}.GenKey()
		require.NoError(t, err)
		dest := address.PubKeyToAddr(types.PQAddressID, key.PubKey().Bytes())
		require.Zero(t, db.LoadExecAccount(old, escrow).Frozen)
		require.Equal(t, amount, db.LoadExecAccount(old, escrow).Balance)
		check(db.TransferWithdraw(old, escrow, amount))
		require.Zero(t, db.LoadExecAccount(old, escrow).Balance)
		require.Equal(t, amount, db.LoadAccount(old).Balance)
		check(db.Transfer(old, dest, amount))
		require.Zero(t, db.LoadAccount(old).Balance)
		require.Equal(t, amount, db.LoadAccount(dest).Balance)
	}
	require.Zero(t, db.LoadAccount(escrow).Balance)
	t.Logf("vested=%d returned=%d", vested, total-vested)
}
