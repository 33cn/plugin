package ticket

import (
	"fmt"
	"testing"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	dbm "github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/system/address/pq"
	"github.com/33cn/chain33/types"
	"github.com/33cn/plugin/plugin/dapp/ticket/executor"
	ty "github.com/33cn/plugin/plugin/dapp/ticket/types"
	"github.com/stretchr/testify/require"
)

type testMiner struct {
	addr   string
	key    crypto.PrivKey
	signID int32
}

func testIdentity(t *testing.T, id int32) testMiner {
	t.Helper()
	driverName := "secp256k1"
	if id == pq.AddressID {
		driverName = "leansphincs"
	}
	driver, err := crypto.Load(driverName, -1)
	require.NoError(t, err)
	key, err := driver.GenKey()
	require.NoError(t, err)
	addr := address.PubKeyToAddr(id, key.PubKey().Bytes())
	signID, err := ty.TicketSignID(addr)
	require.NoError(t, err)
	return testMiner{addr, key, signID}
}

func (m testMiner) sign(t *testing.T, cfg *types.Chain33Config, a *ty.TicketAction) *types.Transaction {
	t.Helper()
	tx, err := types.CreateFormatTx(cfg, ty.TicketX, types.Encode(a))
	require.NoError(t, err)
	require.NoError(t, ty.QuoteTicketFee(tx, m.addr, cfg.GetMinTxFeeRate(), cfg.GetMaxTxFee(99)))
	require.Nil(t, tx.Signature)
	require.NoError(t, tx.SignTx(m.signID, m.key))
	require.True(t, tx.CheckSign(99))
	require.Equal(t, m.addr, tx.From())
	require.NoError(t, tx.Check(cfg, 99, cfg.GetMinTxFeeRate(), cfg.GetMaxTxFee(99)))
	return tx
}

// Snapshot state like a versioned state store. Local indices, by contrast,
// must be unwound by the executor's real ExecDelLocal in reverse tx order.
func ticketSnapshot(db *dbm.GoMemDB) map[string][]byte {
	snapshot := map[string][]byte{}
	it := db.Iterator(nil, nil, false)
	defer it.Close()
	for it.Rewind(); it.Valid(); it.Next() {
		snapshot[string(it.Key())] = append([]byte(nil), it.Value()...)
	}
	return snapshot
}

func TestTicketMigrationReplay(t *testing.T) {
	if !isolatedPQTest(t) {
		return
	}
	cfg := pqNodeConfig(t)
	forks, err := cfg.GetForks()
	require.NoError(t, err)
	forks[types.ForkQuantumSunset] = 100
	address.Init(cfg.GetModuleConfig().Address)
	crypto.Init(cfg.GetModuleConfig().Crypto, nil)
	executor.InitExecType()
	p := ty.GetTicketMinerParam(cfg, 99)
	outsider := testIdentity(t, pq.AddressID)
	oldMiner, oldOwner := testIdentity(t, 0), testIdentity(t, 0)
	newMiner, newOwner := testIdentity(t, pq.AddressID), testIdentity(t, pq.AddressID)
	for _, tc := range []struct {
		name                 string
		miner, owner, closer testMiner
		closeHeight          int64
	}{
		{"legacy", oldMiner, oldOwner, oldOwner, 99},
		{"miner-only", newMiner, oldOwner, newMiner, 100},
		{"owner-only", oldMiner, newOwner, newOwner, 100},
		{"both", newMiner, newOwner, newMiner, 100},
		{"self", newOwner, newOwner, newOwner, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			miner, owner := tc.miner, tc.owner
			state, err := dbm.NewGoMemDB("", "", 0)
			require.NoError(t, err)
			defer state.Close()
			local, err := dbm.NewGoMemDB("", "", 0)
			require.NoError(t, err)
			defer local.Close()
			d := &executor.Ticket{}
			d.SetChild(d)
			d.SetExecutorType(types.LoadExecutorType(ty.TicketX))
			d.SetAPI(newTestClient(t, cfg).GetAPI())
			d.SetStateDB(dbm.NewKVDB(state))
			d.SetLocalDB(dbm.NewKVDB(local))
			execAddr := address.ExecAddress(ty.TicketX)
			coins := d.GetCoinsAccount()
			coins.SaveExecAccount(execAddr, &types.Account{Addr: owner.addr, Balance: 2 * p.TicketPrice})
			balance := func(avail, frozen int64) {
				t.Helper()
				acct := coins.LoadExecAccount(owner.addr, execAddr)
				require.Equal(t, avail, acct.Balance)
				require.Equal(t, frozen, acct.Frozen)
				if miner.addr != owner.addr {
					other := coins.LoadExecAccount(miner.addr, execAddr)
					require.Zero(t, other.Balance)
					require.Zero(t, other.Frozen)
				}
			}
			list := func(status int32, n int) []*ty.Ticket {
				t.Helper()
				msg, err := d.Query_TicketList(&ty.TicketList{Addr: miner.addr, Status: status})
				require.NoError(t, err)
				tickets := msg.(*ty.ReplyTicketList).Tickets
				require.Len(t, tickets, n)
				return tickets
			}
			apply := func(set *types.LocalDBSet) {
				t.Helper()
				for _, kv := range set.KV {
					if kv.Value == nil {
						require.NoError(t, local.Delete(kv.Key))
					} else {
						require.NoError(t, local.Set(kv.Key, kv.Value))
					}
				}
			}
			type step struct {
				tx         *types.Transaction
				height, at int64
				index      int
				receipt    *types.ReceiptData
			}
			var history []step
			run := func(tx *types.Transaction, height, at int64, index int) {
				t.Helper()
				d.SetEnv(height, at, 0)
				require.NoError(t, tx.Check(cfg, height, 0, 0))
				require.True(t, tx.CheckSign(height))
				r, err := d.Exec(tx, index)
				require.NoError(t, err)
				require.Equal(t, int32(types.ExecOk), r.Ty)
				data := &types.ReceiptData{Ty: r.Ty, Logs: r.Logs}
				set, err := d.ExecLocal(tx, data, index)
				require.NoError(t, err)
				apply(set)
				history = append(history, step{tx, height, at, index, data})
			}
			before := ticketSnapshot(state)
			bind := func(addr string) *types.Transaction {
				return owner.sign(t, cfg, &ty.TicketAction{Ty: ty.TicketActionBind, Value: &ty.TicketAction_Tbind{Tbind: &ty.TicketBind{ReturnAddress: owner.addr, MinerAddress: addr}}})
			}
			delegated := owner.addr != miner.addr
			if delegated {
				run(bind(oldMiner.addr), 94, 998, 1)
				if oldMiner.addr != miner.addr {
					run(bind(miner.addr), 95, 999, 1)
					_, err := d.Query_MinerSourceList(&types.ReqString{Data: oldMiner.addr})
					require.ErrorIs(t, err, types.ErrNotFound)
				}
				sources, err := d.Query_MinerSourceList(&types.ReqString{Data: miner.addr})
				require.NoError(t, err)
				require.Equal(t, []string{owner.addr}, sources.(*types.ReplyStrings).Datas)
			}
			open := &ty.TicketOpen{Count: 2, MinerAddress: miner.addr, ReturnAddress: owner.addr, RandSeed: 42}
			for i := 0; i < 2; i++ {
				open.PubHashes = append(open.PubHashes, common.Sha256(ty.TicketPrivHash(miner.key, i, "42")))
			}
			openTx := miner.sign(t, cfg, &ty.TicketAction{Ty: ty.TicketActionOpen, Value: &ty.TicketAction_Topen{Topen: open}})
			run(openTx, 96, 1000, 1)
			balance(0, 2*p.TicketPrice)
			if delegated {
				run(bind(""), 97, 1001, 1)
				_, err = d.Query_MinerAddress(&types.ReqString{Data: owner.addr})
				require.ErrorIs(t, err, types.ErrNotFound)
				_, err = d.Query_MinerSourceList(&types.ReqString{Data: miner.addr})
				require.ErrorIs(t, err, types.ErrNotFound)
				_, err = d.Exec(openTx, 1)
				require.ErrorIs(t, err, ty.ErrMinerNotPermit)
			}
			opened := list(ty.TicketOpened, 2)
			ids := make([]string, 2)
			for i := range ids {
				ids[i] = fmt.Sprintf("%s:%s:%010d:%x:42", miner.addr, common.ToHex(openTx.Hash()), i, open.PubHashes[i])
			}
			require.ElementsMatch(t, ids, []string{opened[0].TicketId, opened[1].TicketId})
			for _, ticket := range opened {
				require.Equal(t, owner.addr, ticket.ReturnAddress)
				require.Equal(t, miner.addr, ticket.MinerAddress)
			}
			reveal, err := ty.MiningHash(opened[0], miner.key)
			require.NoError(t, err)
			mineTx := miner.sign(t, cfg, &ty.TicketAction{Ty: ty.TicketActionMiner, Value: &ty.TicketAction_Miner{Miner: &ty.TicketMiner{TicketId: opened[0].TicketId, PrivHash: reveal, Reward: p.CoinReward}}})
			require.ErrorIs(t, d.CheckTx(mineTx, -1), ty.ErrMinerTx)
			d.SetEnv(98, 1000+p.TicketFrozenTime-1, 0)
			_, err = d.Exec(mineTx, 0)
			require.ErrorIs(t, err, ty.ErrTime)
			_, err = d.Exec(mineTx, 1)
			require.ErrorIs(t, err, types.ErrCoinBaseIndex)
			minedAt := 1000 + p.TicketWithdrawTime - 1
			run(mineTx, 98, minedAt, 0)
			balance(0, 2*p.TicketPrice+p.CoinReward)
			mined := list(ty.TicketMined, 1)[0]
			unmined := list(ty.TicketOpened, 1)[0]
			require.Equal(t, opened[0].TicketId, mined.TicketId)
			require.Equal(t, p.CoinReward, mined.MinerValue)
			early, ok := ty.CloseTime(unmined, p)
			require.True(t, ok)
			require.Equal(t, 1000+p.TicketWithdrawTime, early)
			late, ok := ty.CloseTime(mined, p)
			require.True(t, ok)
			require.Equal(t, minedAt+p.TicketMinerWaitTime, late)
			closeAction := func(id string) *ty.TicketAction {
				return &ty.TicketAction{Ty: ty.TicketActionClose, Value: &ty.TicketAction_Tclose{Tclose: &ty.TicketClose{TicketId: []string{id}}}}
			}
			if tc.closeHeight == 100 {
				legacy := oldOwner
				if miner.addr == oldMiner.addr {
					legacy = oldMiner
				}
				require.ErrorIs(t, legacy.sign(t, cfg, closeAction(mined.TicketId)).Check(cfg, 100, 0, 0), types.ErrQuantumSunset)
			}
			for i, tk := range []*ty.Ticket{unmined, mined} {
				at := []int64{early, late}[i]
				tx := tc.closer.sign(t, cfg, closeAction(tk.TicketId))
				d.SetEnv(tc.closeHeight, at-1, 0)
				_, err = d.Exec(tx, 1)
				require.ErrorIs(t, err, ty.ErrTime)
				d.SetEnv(tc.closeHeight, at, 0)
				_, err = d.Exec(outsider.sign(t, cfg, closeAction(tk.TicketId)), 1)
				require.ErrorIs(t, err, types.ErrFromAddr)
				run(tx, tc.closeHeight, at, 1)
				list(ty.TicketClosed, i+1)
				if i == 0 {
					balance(p.TicketPrice, p.TicketPrice+p.CoinReward)
				}
			}
			balance(2*p.TicketPrice+p.CoinReward, 0)
			finalState, finalLocal := ticketSnapshot(state), ticketSnapshot(local)
			for i := len(history) - 1; i >= 0; i-- {
				s := history[i]
				d.SetEnv(s.height, s.at, 0)
				set, err := d.ExecDelLocal(s.tx, s.receipt, s.index)
				require.NoError(t, err)
				apply(set)
			}
			require.Empty(t, ticketSnapshot(local))
			for key := range finalState {
				require.NoError(t, state.Delete([]byte(key)))
			}
			for key, val := range before {
				require.NoError(t, state.Set([]byte(key), val))
			}
			balance(2*p.TicketPrice, 0)
			replay := history
			history = nil
			for _, s := range replay {
				run(s.tx, s.height, s.at, s.index)
			}
			require.Equal(t, finalState, ticketSnapshot(state))
			require.Equal(t, finalLocal, ticketSnapshot(local))
			balance(2*p.TicketPrice+p.CoinReward, 0)
		})
	}
}
