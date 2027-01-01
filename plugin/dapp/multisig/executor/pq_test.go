package executor

import (
	"bytes"
	"testing"

	"github.com/33cn/chain33/account"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	dbm "github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/system/address/btc"
	_ "github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/types"
	mty "github.com/33cn/plugin/plugin/dapp/multisig/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestPQOwnersAfterSunset(t *testing.T) {
	crypto.Init(&crypto.Config{EnableTypes: []string{"secp256k1", leansphincs.Name}}, nil)
	address.Init(&address.Config{EnableHeight: map[string]int64{"pq": 0}})
	keys := make([]crypto.PrivKey, 2)
	owners := make([]*mty.Owner, 2)
	for i := range keys {
		key, err := leansphincs.Driver{}.GenKey()
		require.NoError(t, err)
		keys[i] = key
		owners[i] = &mty.Owner{OwnerAddr: address.PubKeyToAddr(types.PQAddressID, key.PubKey().Bytes()), Weight: uint64(i + 2)}
	}
	for _, migrate := range []bool{false, true} {
		t.Run(map[bool]string{false: "new", true: "replace"}[migrate], func(t *testing.T) {
			h := newStaleWeightTestDriver(t, 100)
			defer h.stateDB.Close()
			local, err := dbm.NewGoMemDB("local", "", 0)
			require.NoError(t, err)
			defer local.Close()
			h.driver.SetLocalDB(dbm.NewKVDB(local))
			apply := func(tx *types.Transaction, receipt *types.Receipt, rollback bool) {
				t.Helper()
				data := &types.ReceiptData{Ty: receipt.Ty, Logs: receipt.Logs}
				fn := h.driver.ExecLocal
				if rollback {
					fn = h.driver.ExecDelLocal
				}
				set, err := fn(tx, data, 0)
				require.NoError(t, err)
				require.NotEmpty(t, set.GetKV())
				for _, kv := range set.KV {
					require.NoError(t, local.Set(kv.Key, kv.Value))
				}
			}
			h.cfg.SetFork(types.ForkQuantumV1, 10)
			h.cfg.SetFork(types.ForkQuantumSunset, 101)
			var height int64 = 100
			exec := func(tx *types.Transaction, i int) *types.Receipt {
				t.Helper()
				tx.Fee = 1000000
				require.NoError(t, tx.SignTx(types.EncodeSignID(types.PQCryptoID, types.PQAddressID), keys[i]))
				require.True(t, tx.CheckSign(height))
				require.NoError(t, tx.Check(h.cfg, height, 1000, 0))
				require.NoError(t, h.driver.CheckTx(tx, 0))
				r, err := h.driver.Exec(tx, 0)
				require.NoError(t, err)
				require.Equal(t, int32(types.ExecOk), r.Ty)
				require.NotEmpty(t, r.Logs)
				return r
			}
			initial := owners
			if migrate {
				initial = []*mty.Owner{owners[0], {OwnerAddr: AddrB, Weight: 3}}
			}
			create, err := multiSigAccCreate(&mty.MultiSigAccCreate{Owners: initial, RequiredWeight: 5, DailyLimit: &mty.SymbolDailyLimit{Execer: Asset, Symbol: Symbol, DailyLimit: 1}})
			require.NoError(t, err)
			r := exec(create, 0)
			apply(create, r, false)
			addr := btc.FormatBtcAddr(address.MultiSignVer, create.Hash())
			var created mty.MultiSig
			require.NoError(t, types.Decode(r.Logs[0].Log, &created))
			require.Equal(t, addr, created.MultiSigAddr)
			lookup := func(tx *types.Transaction) {
				h.api.On("GetTransactionByHash", mock.MatchedBy(func(req *types.ReqHashes) bool {
					return len(req.GetHashes()) == 1 && bytes.Equal(req.Hashes[0], tx.Hash())
				})).Return(&types.TransactionDetails{Txs: []*types.TransactionDetail{{Tx: tx}}}, nil)
			}
			if migrate {
				replace, err := multiSigOwnerOperate(&mty.MultiSigOwnerOperate{MultiSigAccAddr: addr, OldOwner: AddrB, NewOwner: owners[1].OwnerAddr, OperateFlag: mty.OwnerReplace})
				require.NoError(t, err)
				apply(replace, exec(replace, 0), false)
				lookup(replace)
				confirm, err := multiSigConfirmTx(&mty.MultiSigConfirmTx{MultiSigAccAddr: addr, TxId: 0, ConfirmOrRevoke: true})
				require.NoError(t, err)
				confirm, err = signTx(confirm, PrivKeyB)
				require.NoError(t, err)
				receipt, err := h.driver.Exec(confirm, 0)
				require.NoError(t, err)
				// Roll back and replay the local owner index from the same receipt.
				for _, step := range []struct {
					rollback bool
					owner    string
				}{{false, owners[1].OwnerAddr}, {true, AddrB}, {false, owners[1].OwnerAddr}} {
					apply(confirm, receipt, step.rollback)
					reply, err := h.driver.Query_MultiSigAccountInfo(&mty.ReqMultiSigAccInfo{MultiSigAccAddr: addr})
					require.NoError(t, err)
					require.Equal(t, step.owner, reply.(*mty.MultiSig).Owners[1].OwnerAddr)
				}
				require.True(t, h.executed(t, addr, 0))
			}
			height = 101
			h.driver.SetEnv(height, 1539918075, 0)
			acc, err := getMultiSigAccFromDb(h.stateDB, addr)
			require.NoError(t, err)
			require.Equal(t, owners[1].OwnerAddr, acc.Owners[1].OwnerAddr)
			assets, err := account.NewAccountDB(h.cfg, Asset, getRealSymbol(Symbol), h.stateDB)
			require.NoError(t, err)
			vault := address.ExecAddress(mty.MultiSigX)
			assets.SaveExecAccount(vault, &types.Account{Addr: owners[0].OwnerAddr, Balance: 10})
			deposit, err := multiSigExecTransferTo(&mty.MultiSigExecTransferTo{To: addr, Amount: 10, Execname: Asset, Symbol: Symbol}, true)
			require.NoError(t, err)
			exec(deposit, 0)
			require.Equal(t, int64(10), assets.LoadExecAccount(addr, vault).Frozen)
			pay := func(amount int64) *types.Transaction {
				tx, err := multiSigExecTransferFrom(&mty.MultiSigExecTransferFrom{From: addr, To: owners[1].OwnerAddr, Amount: amount, Execname: Asset, Symbol: Symbol}, true)
				require.NoError(t, err)
				exec(tx, 0)
				return tx
			}
			pay(1) // within the daily limit
			require.Equal(t, int64(9), assets.LoadExecAccount(addr, vault).Frozen)
			proposal := pay(5)
			lookup(proposal)
			id := acc.TxCount + 1
			confirm := func(i int, yes bool) {
				tx, err := multiSigConfirmTx(&mty.MultiSigConfirmTx{MultiSigAccAddr: addr, TxId: id, ConfirmOrRevoke: yes})
				require.NoError(t, err)
				exec(tx, i)
			}
			confirm(0, false)
			confirm(1, true)
			require.False(t, h.executed(t, addr, id))
			require.Equal(t, int64(9), assets.LoadExecAccount(addr, vault).Frozen)
			confirm(0, true)
			require.True(t, h.executed(t, addr, id))
			require.Equal(t, int64(4), assets.LoadExecAccount(addr, vault).Frozen)
			require.Equal(t, int64(6), assets.LoadExecAccount(owners[1].OwnerAddr, vault).Balance)
		})
	}
}
