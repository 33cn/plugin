package executor

import (
	"bytes"
	"math"
	"testing"

	"github.com/33cn/chain33/account"
	apimock "github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	dbm "github.com/33cn/chain33/common/db"
	_ "github.com/33cn/chain33/system/address"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/system/dapp"
	"github.com/33cn/chain33/types"
	pty "github.com/33cn/plugin/plugin/dapp/token/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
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
	require.Equal(t, int64(types.MaxHeight), cfg.GetDappFork(pty.TokenX, pty.ForkTokenBatchTransfer))
	cfg.SetDappFork(pty.TokenX, pty.ForkTokenBatchTransfer, 100)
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

func (e *batchEnv) batch(t *testing.T, outputs ...*pty.TokenBatchOutput) *types.Transaction {
	t.Helper()
	return e.raw(t, "BatchTransfer", &pty.TokenBatchTransfer{Symbol: batchSymbol, Outputs: outputs}, "", 1)
}

func TestBatchAtomicLimits(t *testing.T) {
	e := newBatchEnv(t)
	first := &pty.TokenBatchOutput{To: e.a, Amount: 1}
	tx := e.sign(t, e.batch(t, first))
	e.exec.SetEnv(99, 0, 0)
	require.ErrorIs(t, e.exec.CheckTx(tx, 1), types.ErrActionNotSupport)
	_, err := e.exec.Exec(tx, 1)
	require.ErrorIs(t, err, types.ErrActionNotSupport)
	e.exec.SetEnv(100, 0, 0)
	require.NoError(t, e.exec.CheckTx(tx, 1))
	// Offline address validation cannot cache a success across driver heights.
	address.Init(&address.Config{EnableHeight: map[string]int64{"pq": 101}})
	require.NoError(t, address.CheckAddress(e.a, -1))
	require.Error(t, e.exec.CheckTx(tx, 1))
	address.Init(&address.Config{EnableHeight: map[string]int64{"pq": 10}})
	restore := e.cfg.SetBlockedAccountsForTest(100, []string{e.a})
	require.ErrorIs(t, e.exec.CheckTx(tx, 1), types.ErrBlockedAccount)
	restore()
	e.accounts.SaveAccount(&types.Account{Addr: e.b, Balance: types.MaxTokenBalance})
	before := snapshot(t, e.state)
	var many []*pty.TokenBatchOutput
	for i := 0; i < pty.MaxBatchOutputs; i++ {
		to := address.PubKeyToAddr(types.PQAddressID, bytes.Repeat([]byte{byte(i)}, 32))
		many = append(many, &pty.TokenBatchOutput{To: to, Amount: 10000})
	}
	for _, tc := range []struct {
		name    string
		outputs []*pty.TokenBatchOutput
		want    error
	}{
		{"empty", nil, types.ErrInvalidParam},
		{"too many", append(many, first), types.ErrInvalidParam},
		{"bad address", []*pty.TokenBatchOutput{first, {To: "not-an-address", Amount: 1}}, nil},
		{"zero", []*pty.TokenBatchOutput{first, {To: e.a}}, types.ErrAmount},
		{"negative", []*pty.TokenBatchOutput{first, {To: e.a, Amount: -1}}, types.ErrAmount},
		{"out of range", []*pty.TokenBatchOutput{first, {To: e.a, Amount: types.MaxCoin*e.cfg.GetCoinPrecision() - 1}}, types.ErrAmount},
		{"overflow", []*pty.TokenBatchOutput{first, {To: e.a, Amount: math.MaxInt64}}, types.ErrAmount},
		{"self", []*pty.TokenBatchOutput{first, {To: e.from, Amount: 1}}, types.ErrSendSameToRecv},
		{"exec addr", []*pty.TokenBatchOutput{first, {To: tx.To, Amount: 1}}, types.ErrToAddrNotSameToExecAddr},
		{"insufficient total", []*pty.TokenBatchOutput{first, {To: e.a, Amount: 1000000}}, types.ErrNoBalance},
		{"last credit overflow", []*pty.TokenBatchOutput{first, {To: e.b, Amount: 1}}, types.ErrAmount},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := e.sign(t, e.batch(t, tc.outputs...))
			receipt, err := e.exec.Exec(tx, 0)
			require.Error(t, err)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
			}
			require.Nil(t, receipt)
			require.Equal(t, before, snapshot(t, e.state))
			set, err := e.exec.ExecLocal(tx, &types.ReceiptData{Ty: types.ExecErr}, 0)
			require.NoError(t, err)
			require.Empty(t, set.KV)
			require.Empty(t, snapshot(t, e.local))
		})
	}
	oversized := e.batch(t, first)
	oversized.Payload = protowire.AppendBytes(protowire.AppendTag(oversized.Payload, 100, protowire.BytesType), make([]byte, pty.MaxBatchPayloadSize))
	_, err = e.exec.Exec(e.sign(t, oversized), 0)
	require.ErrorIs(t, err, types.ErrTxMsgSizeTooBig)
	wrong := e.batch(t, first)
	wrong.To = e.a
	require.ErrorIs(t, e.exec.CheckTx(e.sign(t, wrong), 0), types.ErrToAddrNotSameToExecAddr)
	for _, symbol := range []string{"", "bad", "A-B", "ABCDEFGHIJKLMNOPQ"} {
		require.Error(t, (&pty.TokenBatchTransfer{Symbol: symbol, Outputs: []*pty.TokenBatchOutput{first}}).Validate(e.cfg, 100))
	}
	require.Equal(t, before, snapshot(t, e.state))
	tx = e.sign(t, e.batch(t, many...))
	require.LessOrEqual(t, len(tx.Payload), pty.MaxBatchPayloadSize)
	r, err := e.exec.Exec(tx, 1)
	require.NoError(t, err)
	require.Len(t, r.KV, 101)
	require.Len(t, r.Logs, 300)
	require.Zero(t, e.accounts.LoadAccount(e.from).Balance)
	for _, o := range many {
		require.Equal(t, o.Amount, e.accounts.LoadAccount(o.To).Balance)
	}
	t.Logf("100 pq-v2 payees: payload=%d signed=%d fee=%d", len(tx.Payload), types.Size(tx), tx.Fee)
}

func TestBatchRestartRollbackReplay(t *testing.T) {
	e := newBatchEnv(t)
	tx := e.sign(t, e.batch(t, &pty.TokenBatchOutput{To: e.a, Amount: 17}, &pty.TokenBatchOutput{To: e.b, Amount: 31}, &pty.TokenBatchOutput{To: e.a, Amount: 47}))
	amount, err := tx.Amount()
	require.NoError(t, err)
	require.Equal(t, int64(95), amount)
	assets, err := tx.Assets()
	require.NoError(t, err)
	require.Len(t, assets, 1)
	require.Equal(t, amount, assets[0].Amount)
	require.Equal(t, batchSymbol, assets[0].Symbol)
	prev := getAddrReciverKV(batchSymbol, e.b, 29)
	require.NoError(t, e.local.Set(prev.Key, prev.Value))
	require.NoError(t, e.local.Set(calcTokenAssetsKey(e.b), types.Encode(&types.ReplyStrings{Datas: []string{"PREV"}})))
	parent, localBefore := snapshot(t, e.state), snapshot(t, e.local)
	apply := func() *types.ReceiptData {
		r, err := e.exec.Exec(tx, 7)
		require.NoError(t, err)
		require.Len(t, r.KV, 3)
		require.Len(t, r.Logs, 9)
		for i, addr := range []string{e.from, e.a, e.b} {
			require.Equal(t, e.accounts.AccountKey(addr), r.KV[i].Key)
		}
		rd := &types.ReceiptData{Ty: r.Ty, Logs: r.Logs}
		e.localTx(t, tx, rd, 7, false)
		return rd
	}
	rd := apply()
	stateAfter, localAfter := snapshot(t, e.state), snapshot(t, e.local)
	e.close()
	e.open(t)
	require.Equal(t, int64(999905), e.accounts.LoadAccount(e.from).Balance)
	require.Equal(t, int64(64), e.accounts.LoadAccount(e.a).Balance)
	require.Equal(t, int64(31), e.accounts.LoadAccount(e.b).Balance)
	for i, amount := range []int64{17, 31, 47} {
		msg, err := e.exec.Query_GetBatchOutput(&pty.ReqTokenBatchOutput{TxHash: tx.Hash(), Index: uint32(i)})
		require.NoError(t, err)
		out := msg.(*pty.ReceiptTokenBatchOutput)
		require.Equal(t, tx.Hash(), out.TxHash)
		require.Equal(t, uint32(i), out.Index)
		require.Equal(t, amount, out.Amount)
		require.Equal(t, []string{e.a, e.b, e.a}[i], out.To)
		require.Equal(t, e.from, out.From)
		require.Equal(t, batchSymbol, out.Symbol)
		require.Equal(t, types.Encode(out), rd.Logs[3*i+2].Log)
	}
	for _, addr := range []string{"", e.from, e.a, e.b} {
		req := &pty.ReqTokenTx{Symbol: batchSymbol, Height: -1, Addr: addr, Count: 10}
		if addr == e.from {
			req.Flag = dapp.TxIndexFrom
		} else if addr != "" {
			req.Flag = dapp.TxIndexTo
		}
		msg, err := e.exec.Query_GetTxByToken(req)
		require.NoError(t, err)
		infos := msg.(*types.ReplyTxInfos).TxInfos
		require.Len(t, infos, 1)
		require.Equal(t, tx.Hash(), infos[0].Hash)
	}
	for _, tc := range []struct {
		addr string
		recv int64
	}{{e.a, 64}, {e.b, 60}} {
		recv, err := getAddrReciver(e.exec.GetLocalDB(), batchSymbol, tc.addr)
		require.NoError(t, err)
		require.Equal(t, tc.recv, recv)
		symbols, err := e.exec.queryTokenAssetsKey(tc.addr)
		require.NoError(t, err)
		require.Contains(t, symbols.Datas, batchSymbol)
	}
	e.localTx(t, tx, rd, 7, true)
	restoreState(t, e.state, parent)
	require.Equal(t, localBefore, snapshot(t, e.local))
	_, err = e.exec.Query_GetBatchOutput(&pty.ReqTokenBatchOutput{TxHash: tx.Hash()})
	require.ErrorIs(t, err, types.ErrNotFound)
	require.Equal(t, types.Encode(rd), types.Encode(apply()))
	require.Equal(t, stateAfter, snapshot(t, e.state))
	require.Equal(t, localAfter, snapshot(t, e.local))
}

type batchReadFailure struct {
	dbm.KV
	key []byte
}

func (s *batchReadFailure) Get(key []byte) ([]byte, error) {
	if bytes.Equal(s.key, key) {
		return nil, types.ErrInvalidParam
	}
	return s.KV.Get(key)
}

func TestBatchReadFailureAndOptionalIndex(t *testing.T) {
	e := newBatchEnv(t)
	tx := e.sign(t, e.batch(t, &pty.TokenBatchOutput{To: e.a, Amount: 17}, &pty.TokenBatchOutput{To: e.b, Amount: 31}))
	before := snapshot(t, e.state)
	e.exec.SetStateDB(&batchReadFailure{KV: e.state, key: e.accounts.AccountKey(e.b)})
	_, err := e.exec.Exec(tx, 0)
	require.ErrorIs(t, err, types.ErrInvalidParam)
	require.Equal(t, before, snapshot(t, e.state))
	e.exec.SetStateDB(e.state)
	subCfg.SaveTokenTxList = false
	r, err := e.exec.Exec(tx, 0)
	require.NoError(t, err)
	rd := &types.ReceiptData{Ty: r.Ty, Logs: r.Logs}
	e.localTx(t, tx, rd, 0, false)
	_, err = e.exec.Query_GetTxByToken(&pty.ReqTokenTx{Symbol: batchSymbol})
	require.ErrorIs(t, err, types.ErrActionNotSupport)
	for _, bad := range []*pty.ReqTokenBatchOutput{nil, {}, {TxHash: tx.Hash(), Index: pty.MaxBatchOutputs}} {
		_, err := e.exec.Query_GetBatchOutput(bad)
		require.ErrorIs(t, err, types.ErrInvalidParam)
	}
	msg, err := e.exec.Query_GetBatchOutput(&pty.ReqTokenBatchOutput{TxHash: tx.Hash(), Index: 1})
	require.NoError(t, err)
	require.Equal(t, e.b, msg.(*pty.ReceiptTokenBatchOutput).To)
	e.localTx(t, tx, rd, 0, true)
	require.Empty(t, snapshot(t, e.local))
}
