package executor

import (
	"strings"
	"sync"
	"testing"

	"github.com/33cn/chain33/account"
	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	dbm "github.com/33cn/chain33/common/db"
	_ "github.com/33cn/chain33/system"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	drivers "github.com/33cn/chain33/system/dapp"
	pq "github.com/33cn/chain33/system/dapp/pq/executor"
	pt "github.com/33cn/chain33/system/dapp/pq/types"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	ct "github.com/33cn/plugin/plugin/dapp/coinsx/types"
	"github.com/stretchr/testify/require"
)

var registerMigration sync.Once

// Pin the actual stage-B boundary. The pq executor uses the native account DB,
// not Coinsx.Exec_Transfer. Restricted deployments need an explicit policy
// decision before V1; this test must not be read as granting such approval.
func TestNativeMigrationPolicy(t *testing.T) {
	for _, coin := range []string{"coins", "coinsx"} {
		for _, title := range []string{"local", "user.p.test."} {
			t.Run(coin+"/"+title, func(t *testing.T) {
				raw := "CoinExec=\"" + coin + "\"\n" + strings.Replace(types.GetDefaultCfgstring(), `Title="local"`, `Title="`+title+`"`, 1)
				cfg := types.NewChain33Config(raw)
				require.Equal(t, coin, cfg.GetCoinExec())
				cfg.SetFork(types.ForkQuantumV1, 10)
				cfg.SetFork(types.ForkQuantumEnrollClose, 20)
				cfg.SetFork(types.ForkQuantumSunset, 30)
				registerMigration.Do(func() {
					crypto.Init(&crypto.Config{EnableTypes: []string{"secp256k1", leansphincs.Name}, EnableHeight: map[string]int64{leansphincs.Name: 10}}, nil)
					address.Init(&address.Config{EnableHeight: map[string]int64{"pq": 10}})
					pq.Init(pt.PQX, cfg, nil)
					setPrefix()
				})
				testMigration(t, cfg)
			})
		}
	}
}

func testMigration(t *testing.T, cfg *types.Chain33Config) {
	db, err := dbm.NewGoMemDB("", "", 0)
	require.NoError(t, err)
	defer db.Close()
	api := new(mocks.QueueProtocolAPI)
	api.On("GetConfig").Return(cfg)
	exec := cfg.ExecName(pt.PQX)
	d, err := drivers.LoadDriverWithClient(api, exec, 10)
	require.NoError(t, err)
	d.SetStateDB(db)
	coins := d.GetCoinsAccount()
	token, err := account.NewAccountDB(cfg, "token", "TEST", db)
	require.NoError(t, err)
	old, legacy := util.Genaddress()
	first, err := leansphincs.Driver{}.GenKey()
	require.NoError(t, err)
	second, err := leansphincs.Driver{}.GenKey()
	require.NoError(t, err)
	dest := address.PubKeyToAddr(types.PQAddressID, first.PubKey().Bytes())
	payer := address.PubKeyToAddr(types.PQAddressID, second.PubKey().Bytes())
	vault := drivers.ExecAddress("trade")
	coins.SaveAccount(&types.Account{Addr: old, Balance: 100, Frozen: 7})
	coins.SaveExecAccount(vault, &types.Account{Addr: old, Balance: 30, Frozen: 40})
	token.SaveAccount(&types.Account{Addr: old, Balance: 70})
	if cfg.GetCoinExec() == ct.CoinsxX {
		require.False(t, checkTransferEnable(cfg, db, old, payer))
		for _, tc := range []struct {
			flag     ct.TransferFlag
			managers []string
			allow    bool
		}{
			{ct.TransferFlag_ENABLE, nil, true}, {ct.TransferFlag_DISABLE, []string{old}, true},
			{ct.TransferFlag_DISABLE, []string{payer}, true}, {ct.TransferFlag_DISABLE, nil, false},
		} {
			require.NoError(t, db.Set(calcManagerStatusKey(), types.Encode(&ct.ManagerStatus{TransferFlag: tc.flag, ManagerAccounts: tc.managers})))
			require.Equal(t, tc.allow, checkTransferEnable(cfg, db, old, payer))
		}
	}
	// No fee debit in an executor-only test: fee admission is tested via testnode.
	run := func(height int64, key crypto.PrivKey, action *pt.PQAction) error {
		t.Helper()
		ty := types.EncodeSignID(types.PQCryptoID, types.PQAddressID)
		if action.Ty == pt.PQActionEnroll {
			ty = types.SECP256K1
		}
		tx := &types.Transaction{Execer: []byte(exec), To: drivers.ExecAddress(exec), Payload: types.Encode(action), ChainID: cfg.GetChainID(), Fee: 1000000}
		require.NoError(t, tx.SignTx(ty, key))
		if err := tx.Check(cfg, height, 1000, 0); err != nil {
			return err
		}
		require.True(t, tx.CheckSign(height))
		if err := types.CheckTxBlockedAccountImmediate(cfg, height, tx); err != nil {
			return err
		}
		d.SetEnv(height, 1234, 0)
		r, err := d.Exec(tx, 0)
		if err == nil {
			require.Equal(t, int32(types.ExecOk), r.Ty)
			require.NotEmpty(t, r.Logs)
		}
		return err
	}
	enroll := &pt.PQAction{Ty: pt.PQActionEnroll, Value: &pt.PQAction_Enroll{Enroll: &pt.PQEnroll{PqPubKey: first.PubKey().Bytes(), AlgoID: pt.AlgoLeanSPHINCS, Nonce: 1}}}
	require.ErrorIs(t, run(9, legacy, enroll), types.ErrActionNotSupport)
	require.NoError(t, run(10, legacy, enroll))
	require.ErrorIs(t, run(19, legacy, enroll), pt.ErrAlreadyEnrolled)
	require.ErrorIs(t, run(20, legacy, enroll), pt.ErrEnrollClosed)
	rotate := &pt.PQAction{Ty: pt.PQActionRotate, Value: &pt.PQAction_Rotate{Rotate: &pt.PQRotate{OldAddr: old, PqPubKey: first.PubKey().Bytes(), NewPQPubKey: second.PubKey().Bytes(), AlgoID: pt.AlgoLeanSPHINCS, Nonce: 4}}}
	require.NoError(t, run(20, first, rotate))
	migrate := func(h int64, n uint64, amount int64, to string) error {
		return run(h, second, &pt.PQAction{Ty: pt.PQActionMigrate, Value: &pt.PQAction_Migrate{Migrate: &pt.PQMigrate{OldAddr: old, Amount: amount, Nonce: n, To: to}}})
	}
	check := func(n uint64, balance int64) {
		t.Helper()
		record, err := d.Query("GetEnrollment", types.Encode(&types.ReqString{Data: old}))
		require.NoError(t, err)
		require.Equal(t, n, record.(*pt.PQEnrollment).Nonce)
		require.Equal(t, balance, coins.LoadAccount(old).Balance)
		require.Equal(t, int64(7), coins.LoadAccount(old).Frozen)
		require.Equal(t, int64(30), coins.LoadExecAccount(old, vault).Balance)
		require.Equal(t, int64(40), coins.LoadExecAccount(old, vault).Frozen)
		require.Equal(t, int64(70), token.LoadAccount(old).Balance)
	}
	require.ErrorIs(t, migrate(29, 4, 10, ""), pt.ErrNonceTooLow)
	require.ErrorIs(t, migrate(29, 5, 101, ""), types.ErrNoBalance)
	require.ErrorIs(t, migrate(29, 5, 10, old), pt.ErrInvalidMigrateDestination)
	undo := cfg.SetBlockedAccountsForTest(29, []string{payer})
	require.Error(t, migrate(29, 5, 10, ""))
	undo()
	check(4, 100)
	require.NoError(t, migrate(29, 5, 10, ""))
	require.ErrorIs(t, run(30, legacy, enroll), types.ErrQuantumSunset)
	require.NoError(t, migrate(30, 8, 90, dest))
	check(8, 0)
	require.Equal(t, int64(10), coins.LoadAccount(payer).Balance)
	require.Equal(t, int64(90), coins.LoadAccount(dest).Balance)
	if cfg.GetCoinExec() == ct.CoinsxX {
		require.False(t, checkTransferEnable(cfg, db, old, payer))
	}
}

// Only a configured super manager can change the transfer allow-list. Moving a
// balance to another address must never confer this capability by itself.
func TestPQManagerHandover(t *testing.T) {
	admin, key := util.Genaddress()
	old, _ := util.Genaddress()
	peer, _ := util.Genaddress()
	destKey, err := leansphincs.Driver{}.GenKey()
	require.NoError(t, err)
	dest := address.PubKeyToAddr(types.PQAddressID, destKey.PubKey().Bytes())
	raw := strings.Replace(types.GetDefaultCfgstring(), "superManager=[", "superManager=[\""+admin+"\",", 1)
	cfg := types.NewChain33Config("CoinExec=\"coinsx\"\n" + raw)
	cfg.SetFork(types.ForkQuantumSunset, 30)
	api := new(mocks.QueueProtocolAPI)
	api.On("GetConfig").Return(cfg)
	db, err := dbm.NewGoMemDB("", "", 0)
	require.NoError(t, err)
	defer db.Close()
	d := newCoinsx().(*Coinsx)
	d.SetAPI(api)
	d.SetStateDB(db)
	d.SetEnv(29, 1234, 0)
	require.True(t, isSuperManager(cfg, admin))
	change := func(op ct.AccountOp, addr string) {
		t.Helper()
		cc := &ct.CoinsConfig{Ty: ct.ConfigType_ACCOUNTS, Value: &ct.CoinsConfig_ManagerAccounts{ManagerAccounts: &ct.ManagerAccountsConfig{Op: op, Accounts: addr}}}
		tx := &types.Transaction{Execer: []byte(ct.CoinsxX), To: address.ExecAddress(ct.CoinsxX), ChainID: cfg.GetChainID(), Payload: types.Encode(&ct.CoinsxAction{Ty: ct.CoinsActionConfig, Value: &ct.CoinsxAction_Config{Config: cc}}), Fee: 1e6}
		require.NoError(t, tx.SignTx(types.SECP256K1, key))
		require.True(t, tx.CheckSign(29))
		require.NoError(t, tx.Check(cfg, 29, 1000, 0))
		require.ErrorIs(t, tx.Check(cfg, 30, 0, 0), types.ErrQuantumSunset)
		r, err := d.Exec_Config(cc, tx, 0)
		require.NoError(t, err)
		require.EqualValues(t, types.ExecOk, r.Ty)
		require.Len(t, r.Logs, 1)
		var receipt ct.ReceiptManagerStatus
		require.NoError(t, types.Decode(r.Logs[0].Log, &receipt))
		require.Equal(t, op == ct.AccountOp_ADD, isManager(addr, receipt.Curr.ManagerAccounts))
		for _, kv := range r.KV {
			require.NoError(t, db.Set(kv.Key, kv.Value))
		}
	}
	change(ct.AccountOp_ADD, old)
	require.False(t, checkTransferEnable(cfg, db, dest, peer))
	change(ct.AccountOp_ADD, dest)
	require.True(t, checkTransferEnable(cfg, db, dest, peer))
	require.True(t, checkTransferEnable(cfg, db, old, peer))
	change(ct.AccountOp_DEL, old)
	require.False(t, checkTransferEnable(cfg, db, old, peer))
	require.True(t, checkTransferEnable(cfg, db, dest, peer))
	require.False(t, isSuperManager(cfg, dest))
}
