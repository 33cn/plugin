package executor

import (
	"bytes"
	"testing"

	"github.com/33cn/chain33/account"
	apimock "github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	dbm "github.com/33cn/chain33/common/db"
	_ "github.com/33cn/chain33/system/address"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
	pty "github.com/33cn/plugin/plugin/dapp/token/types"
	"github.com/stretchr/testify/require"
)

const batchSymbol = "PQTEST"

var batchPQID = types.EncodeSignID(types.PQCryptoID, types.PQAddressID)

type batchEnv struct {
	cfg          *types.Chain33Config
	dir          string
	state, local dbm.DB
	exec         *token
	accounts     *account.DB
	key          crypto.PrivKey
	from, a, b   string
}

func newBatchEnv(t *testing.T) *batchEnv {
	t.Helper()
	cfg := dupFinishCfg(0)
	cfg.SetFork(types.ForkQuantumV1, 10)
	cfg.SetFork(types.ForkQuantumSunset, 200)
	cfg.SetFork("ForkTransferExec", 0)
	cfg.SetFork("ForkWithdraw", 0)
	cfg.SetFork("ForkBlockCheck", 0)
	var enabled []string
	names, _ := crypto.GetCryptoList()
	for _, name := range names {
		if name != "none" {
			enabled = append(enabled, name)
		}
	}
	crypto.Init(&crypto.Config{EnableTypes: enabled, EnableHeight: map[string]int64{leansphincs.Name: 10}}, nil)
	address.Init(&address.Config{EnableHeight: map[string]int64{"pq": 10}})
	prev := subCfg.SaveTokenTxList
	subCfg.SaveTokenTxList = true
	t.Cleanup(func() {
		subCfg.SaveTokenTxList = prev
		address.Init(&address.Config{EnableHeight: map[string]int64{"pq": -1}})
		crypto.Init(&crypto.Config{EnableHeight: map[string]int64{leansphincs.Name: -1}}, nil)
	})
	InitExecType()
	key, err := leansphincs.Driver{}.PrivKeyFromBytes(bytes.Repeat([]byte{32}, leansphincs.SeedSize))
	require.NoError(t, err)
	e := &batchEnv{cfg: cfg, dir: t.TempDir(), key: key, from: address.PubKeyToAddr(types.PQAddressID, key.PubKey().Bytes()),
		a: address.PubKeyToAddr(types.PQAddressID, bytes.Repeat([]byte{1}, 32)), b: string(Nodes[1])}
	e.open(t)
	t.Cleanup(e.close)
	e.accounts.SaveAccount(&types.Account{Addr: e.from, Balance: 1000000})
	return e
}

func (e *batchEnv) open(t *testing.T) {
	t.Helper()
	var err error
	e.state, err = dbm.NewGoLevelDB("state", e.dir, 8)
	require.NoError(t, err)
	e.local, err = dbm.NewGoLevelDB("local", e.dir, 8)
	require.NoError(t, err)
	e.accounts, err = account.NewAccountDB(e.cfg, pty.TokenX, batchSymbol, e.state)
	require.NoError(t, err)
	e.exec = newToken().(*token)
	api := new(apimock.QueueProtocolAPI)
	api.On("GetConfig").Return(e.cfg)
	e.exec.SetAPI(api)
	e.exec.SetStateDB(e.state)
	e.exec.SetLocalDB(dbm.NewKVDB(e.local))
	e.exec.SetEnv(100, 12345, 1)
}

func (e *batchEnv) close() { e.state.Close(); e.local.Close() }

func snapshot(t *testing.T, db dbm.DB) map[string][]byte {
	t.Helper()
	rows := map[string][]byte{}
	it := db.Iterator(nil, nil, false)
	defer it.Close()
	for it.Rewind(); it.Valid(); it.Next() {
		rows[string(it.Key())] = it.ValueCopy()
	}
	require.NoError(t, it.Error())
	return rows
}

// The store, not ExecDelLocal, restores the parent state root on a reorg.
func restoreState(t *testing.T, db dbm.DB, parent map[string][]byte) {
	t.Helper()
	for key := range snapshot(t, db) {
		if _, ok := parent[key]; !ok {
			require.NoError(t, db.Delete([]byte(key)))
		}
	}
	for key, value := range parent {
		require.NoError(t, db.Set([]byte(key), value))
	}
}

func (e *batchEnv) localTx(t *testing.T, tx *types.Transaction, receipt *types.ReceiptData, index int, undo bool) {
	t.Helper()
	fn := e.exec.ExecLocal
	if undo {
		fn = e.exec.ExecDelLocal
	}
	set, err := fn(tx, receipt, index)
	require.NoError(t, err)
	require.NotEmpty(t, set.KV)
	for _, kv := range set.KV {
		if kv.Value == nil {
			require.NoError(t, e.local.Delete(kv.Key))
		} else {
			require.NoError(t, e.local.Set(kv.Key, kv.Value))
		}
	}
}

func (e *batchEnv) raw(t *testing.T, action string, msg types.Message, to string, nonce int64) *types.Transaction {
	t.Helper()
	tx, err := types.CallCreateTransaction(pty.TokenX, action, msg)
	require.NoError(t, err)
	tx.To = to
	tx, err = types.FormatTx(e.cfg, pty.TokenX, tx)
	require.NoError(t, err)
	tx.Nonce, tx.Fee, tx.Signature = nonce, 0, &types.Signature{Ty: batchPQID}
	return tx
}

func (e *batchEnv) sign(t *testing.T, tx *types.Transaction) *types.Transaction {
	t.Helper()
	fee, err := tx.GetRealFee(types.DefaultMinFee)
	require.NoError(t, err)
	tx.Fee = fee
	require.NoError(t, tx.SignTx(batchPQID, e.key))
	require.True(t, tx.CheckSign(100))
	require.NoError(t, tx.Check(e.cfg, 100, types.DefaultMinFee, 0))
	require.Equal(t, e.from, tx.From())
	return tx
}
