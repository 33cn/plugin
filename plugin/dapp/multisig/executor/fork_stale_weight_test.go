package executor

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/33cn/chain33/account"
	apimock "github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common/address"
	dbm "github.com/33cn/chain33/common/db"
	dbmock "github.com/33cn/chain33/common/db/mocks"
	"github.com/33cn/chain33/system/address/btc"
	"github.com/33cn/chain33/types"
	mty "github.com/33cn/plugin/plugin/dapp/multisig/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func newStaleWeightForkConfig(t *testing.T, forkHeight int64) *types.Chain33Config {
	t.Helper()
	cfgString := strings.Replace(types.GetDefaultCfgstring(), `Title="local"`, `Title="test"`, 1)
	cfg := types.NewChain33Config(cfgString)
	cfg.SetDappFork(mty.MultiSigX, mty.ForkMultiSigFixStaleWeight, forkHeight)
	require.False(t, cfg.IsDappFork(forkHeight-1, mty.MultiSigX, mty.ForkMultiSigFixStaleWeight))
	require.True(t, cfg.IsDappFork(forkHeight, mty.MultiSigX, mty.ForkMultiSigFixStaleWeight))
	return cfg
}

func TestMultiSigConfirmUsesCurrentOwnerWeight(t *testing.T) {
	for _, tc := range []struct {
		name          string
		height        int64
		expectExecAtC bool
	}{
		{name: "pre-fork keeps stale snapshot", height: 99, expectExecAtC: true},
		{name: "post-fork uses current owners", height: 100, expectExecAtC: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newStaleWeightForkConfig(t, 100)
			stateDB, err := dbm.NewGoMemDB("state", "state", 100)
			require.NoError(t, err)
			api := new(apimock.QueueProtocolAPI)
			api.On("GetConfig", mock.Anything).Return(cfg, nil)

			driver := newMultiSig()
			driver.SetEnv(tc.height, 1539918074, 1539918074)
			driver.SetAPI(api)
			driver.SetStateDB(stateDB)
			driver.SetLocalDB(new(dbmock.KVDB))

			multiSigAddr := btc.FormatBtcAddr(address.MultiSignVer, []byte("stale-weight-executor-test"))
			origTx, err := multiSigExecTransferFrom(&mty.MultiSigExecTransferFrom{
				From:     multiSigAddr,
				To:       AddrD,
				Amount:   5,
				Execname: Asset,
				Symbol:   Symbol,
			}, true)
			require.NoError(t, err)
			origTx, err = signTx(origTx, PrivKeyA)
			require.NoError(t, err)
			api.On("GetTransactionByHash", mock.Anything).Return(&types.TransactionDetails{
				Txs: []*types.TransactionDetail{{Tx: origTx}},
			}, nil)

			acc := &mty.MultiSig{
				MultiSigAddr:   multiSigAddr,
				CreateAddr:     AddrA,
				Owners:         []*mty.Owner{{OwnerAddr: AddrA, Weight: 4}, {OwnerAddr: AddrB, Weight: 5}, {OwnerAddr: AddrC, Weight: 5}, {OwnerAddr: AddrD, Weight: 10}},
				RequiredWeight: 10,
				TxCount:        1,
				DailyLimits: []*mty.DailyLimit{{
					Symbol: Symbol, Execer: Asset, DailyLimit: 1, SpentToday: 0, LastDay: 1539918074,
				}},
			}
			setMultiSigAccToDb(stateDB, acc)
			setMultiSigAccTxToDb(stateDB, &mty.MultiSigTx{
				MultiSigAddr:   multiSigAddr,
				Txid:           0,
				TxHash:         hex.EncodeToString(origTx.Hash()),
				TxType:         mty.TransferOperate,
				ConfirmedOwner: []*mty.Owner{{OwnerAddr: AddrA, Weight: 4}, {OwnerAddr: AddrB, Weight: 5}},
			})
			coinAcc, err := account.NewAccountDB(cfg, Asset, getRealSymbol(Symbol), stateDB)
			require.NoError(t, err)
			coinAcc.SaveExecAccount(address.ExecAddress(mty.MultiSigX), &types.Account{Addr: multiSigAddr, Frozen: 100})

			delTx, err := multiSigOwnerOperate(&mty.MultiSigOwnerOperate{
				MultiSigAccAddr: multiSigAddr, OldOwner: AddrB, OperateFlag: mty.OwnerDel,
			})
			require.NoError(t, err)
			delTx, err = signTx(delTx, PrivKeyD)
			require.NoError(t, err)
			_, err = driver.Exec(delTx, 2)
			require.NoError(t, err)
			accountAfterDelete, err := getMultiSigAccFromDb(stateDB, multiSigAddr)
			require.NoError(t, err)
			require.NotNil(t, accountAfterDelete)
			for _, owner := range accountAfterDelete.Owners {
				assert.NotEqual(t, AddrB, owner.OwnerAddr)
			}

			confirmC, err := multiSigConfirmTx(&mty.MultiSigConfirmTx{
				MultiSigAccAddr: multiSigAddr, TxId: 0, ConfirmOrRevoke: true,
			})
			require.NoError(t, err)
			confirmC, err = signTx(confirmC, PrivKeyC)
			require.NoError(t, err)
			_, err = driver.Exec(confirmC, 2)
			require.NoError(t, err)
			pending, err := getMultiSigAccTxFromDb(stateDB, multiSigAddr, 0)
			require.NoError(t, err)
			require.NotNil(t, pending)
			assert.Equal(t, tc.expectExecAtC, pending.Executed)

			if !tc.expectExecAtC {
				confirmD, err := multiSigConfirmTx(&mty.MultiSigConfirmTx{
					MultiSigAccAddr: multiSigAddr, TxId: 0, ConfirmOrRevoke: true,
				})
				require.NoError(t, err)
				confirmD, err = signTx(confirmD, PrivKeyD)
				require.NoError(t, err)
				_, err = driver.Exec(confirmD, 2)
				require.NoError(t, err)
				pending, err = getMultiSigAccTxFromDb(stateDB, multiSigAddr, 0)
				require.NoError(t, err)
				require.NotNil(t, pending)
				assert.True(t, pending.Executed)
			}
		})
	}
}

type staleWeightTestDriver struct {
	cfg     *types.Chain33Config
	stateDB *dbm.GoMemDB
	api     *apimock.QueueProtocolAPI
	driver  *MultiSig
}

func newStaleWeightTestDriver(t *testing.T, height int64) *staleWeightTestDriver {
	t.Helper()
	cfg := newStaleWeightForkConfig(t, 100)
	stateDB, err := dbm.NewGoMemDB("state", "state", 100)
	require.NoError(t, err)
	api := new(apimock.QueueProtocolAPI)
	api.On("GetConfig", mock.Anything).Return(cfg, nil)
	driver, ok := newMultiSig().(*MultiSig)
	require.True(t, ok)
	driver.SetEnv(height, 1539918074, 1539918074)
	driver.SetAPI(api)
	driver.SetStateDB(stateDB)
	driver.SetLocalDB(new(dbmock.KVDB))
	return &staleWeightTestDriver{cfg: cfg, stateDB: stateDB, api: api, driver: driver}
}

func (d *staleWeightTestDriver) execSigned(t *testing.T, tx *types.Transaction, privKey string) {
	t.Helper()
	signedTx, err := signTx(tx, privKey)
	require.NoError(t, err)
	_, err = d.driver.Exec(signedTx, 2)
	require.NoError(t, err)
}

func (d *staleWeightTestDriver) confirm(t *testing.T, multiSigAddr string, txid uint64, privKey string) {
	t.Helper()
	confirmTx, err := multiSigConfirmTx(&mty.MultiSigConfirmTx{
		MultiSigAccAddr: multiSigAddr, TxId: txid, ConfirmOrRevoke: true,
	})
	require.NoError(t, err)
	d.execSigned(t, confirmTx, privKey)
}

const staleWeightNewOwner = "1KHwX7ZadNeQDjBGpnweb4k2dqj2CWtAYo"

// staleWeightProposal 三类需多签确认的提案，分别经过 executeTransferTx / executeAccOperateTx / executeOwnerOperateTx 的内层权重判定
type staleWeightProposal struct {
	name          string
	buildProposal func(t *testing.T, multiSigAddr string) *types.Transaction
	checkExecuted func(t *testing.T, h *staleWeightTestDriver, multiSigAddr string)
}

func staleWeightProposals() []staleWeightProposal {
	return []staleWeightProposal{
		{
			name: "transfer",
			buildProposal: func(t *testing.T, multiSigAddr string) *types.Transaction {
				tx, err := multiSigExecTransferFrom(&mty.MultiSigExecTransferFrom{
					From:     multiSigAddr,
					To:       AddrD,
					Amount:   5,
					Execname: Asset,
					Symbol:   Symbol,
				}, true)
				require.NoError(t, err)
				return tx
			},
		},
		{
			name: "account operate",
			buildProposal: func(t *testing.T, multiSigAddr string) *types.Transaction {
				tx, err := multiSigAccOperate(&mty.MultiSigAccOperate{
					MultiSigAccAddr: multiSigAddr, OperateFlag: mty.AccWeightOp, NewRequiredWeight: 12,
				})
				require.NoError(t, err)
				return tx
			},
			checkExecuted: func(t *testing.T, h *staleWeightTestDriver, multiSigAddr string) {
				accountAfterExec, err := getMultiSigAccFromDb(h.stateDB, multiSigAddr)
				require.NoError(t, err)
				require.NotNil(t, accountAfterExec)
				assert.Equal(t, uint64(12), accountAfterExec.RequiredWeight)
			},
		},
		{
			name: "owner operate",
			buildProposal: func(t *testing.T, multiSigAddr string) *types.Transaction {
				tx, err := multiSigOwnerOperate(&mty.MultiSigOwnerOperate{
					MultiSigAccAddr: multiSigAddr, OperateFlag: mty.OwnerAdd, NewOwner: staleWeightNewOwner, NewWeight: 1,
				})
				require.NoError(t, err)
				return tx
			},
			checkExecuted: func(t *testing.T, h *staleWeightTestDriver, multiSigAddr string) {
				accountAfterExec, err := getMultiSigAccFromDb(h.stateDB, multiSigAddr)
				require.NoError(t, err)
				require.NotNil(t, accountAfterExec)
				newOwnerWeight, isowner := isOwner(accountAfterExec, staleWeightNewOwner)
				assert.True(t, isowner)
				assert.Equal(t, uint64(1), newOwnerWeight)
			},
		},
	}
}

func TestMultiSigConfirmUsesIncreasedOwnerWeight(t *testing.T) {
	for _, tc := range staleWeightProposals() {
		for _, fork := range []struct {
			name          string
			height        int64
			expectExecAtC bool
		}{
			{name: "pre-fork keeps stale snapshot", height: 99, expectExecAtC: false},
			{name: "post-fork uses current owners", height: 100, expectExecAtC: true},
		} {
			t.Run(tc.name+"/"+fork.name, func(t *testing.T) {
				h := newStaleWeightTestDriver(t, fork.height)
				multiSigAddr := btc.FormatBtcAddr(address.MultiSignVer, []byte("stale-weight-increased-"+tc.name))
				setMultiSigAccToDb(h.stateDB, &mty.MultiSig{
					MultiSigAddr:   multiSigAddr,
					CreateAddr:     AddrA,
					Owners:         []*mty.Owner{{OwnerAddr: AddrA, Weight: 4}, {OwnerAddr: AddrB, Weight: 1}, {OwnerAddr: AddrC, Weight: 1}, {OwnerAddr: AddrD, Weight: 10}},
					RequiredWeight: 10,
					DailyLimits: []*mty.DailyLimit{{
						Symbol: Symbol, Execer: Asset, DailyLimit: 1, SpentToday: 0, LastDay: 1539918074,
					}},
				})
				coinAcc, err := account.NewAccountDB(h.cfg, Asset, getRealSymbol(Symbol), h.stateDB)
				require.NoError(t, err)
				coinAcc.SaveExecAccount(address.ExecAddress(mty.MultiSigX), &types.Account{Addr: multiSigAddr, Frozen: 100})

				proposalTx := tc.buildProposal(t, multiSigAddr)
				proposalTx, err = signTx(proposalTx, PrivKeyA)
				require.NoError(t, err)
				h.api.On("GetTransactionByHash", mock.Anything).Return(&types.TransactionDetails{
					Txs: []*types.TransactionDetail{{Tx: proposalTx}},
				}, nil)
				_, err = h.driver.Exec(proposalTx, 2)
				require.NoError(t, err)
				h.confirm(t, multiSigAddr, 0, PrivKeyB)
				pending, err := getMultiSigAccTxFromDb(h.stateDB, multiSigAddr, 0)
				require.NoError(t, err)
				require.NotNil(t, pending)
				assert.False(t, pending.Executed)

				modifyTx, err := multiSigOwnerOperate(&mty.MultiSigOwnerOperate{
					MultiSigAccAddr: multiSigAddr, OldOwner: AddrB, OperateFlag: mty.OwnerModify, NewWeight: 6,
				})
				require.NoError(t, err)
				h.execSigned(t, modifyTx, PrivKeyD)
				accountAfterModify, err := getMultiSigAccFromDb(h.stateDB, multiSigAddr)
				require.NoError(t, err)
				require.NotNil(t, accountAfterModify)
				ownerWeight, isowner := isOwner(accountAfterModify, AddrB)
				require.True(t, isowner)
				require.Equal(t, uint64(6), ownerWeight)
				pending, err = getMultiSigAccTxFromDb(h.stateDB, multiSigAddr, 0)
				require.NoError(t, err)
				require.NotNil(t, pending)
				assert.False(t, pending.Executed)

				h.confirm(t, multiSigAddr, 0, PrivKeyC)
				pending, err = getMultiSigAccTxFromDb(h.stateDB, multiSigAddr, 0)
				require.NoError(t, err)
				require.NotNil(t, pending)
				assert.Equal(t, fork.expectExecAtC, pending.Executed)

				if !fork.expectExecAtC {
					h.confirm(t, multiSigAddr, 0, PrivKeyD)
					pending, err = getMultiSigAccTxFromDb(h.stateDB, multiSigAddr, 0)
					require.NoError(t, err)
					require.NotNil(t, pending)
					assert.True(t, pending.Executed)
				}
				if tc.checkExecuted != nil {
					tc.checkExecuted(t, h, multiSigAddr)
				}
			})
		}
	}
}

func (d *staleWeightTestDriver) executed(t *testing.T, multiSigAddr string, txid uint64) bool {
	t.Helper()
	multiSigTx, err := getMultiSigAccTxFromDb(d.stateDB, multiSigAddr, txid)
	require.NoError(t, err)
	require.NotNil(t, multiSigTx)
	return multiSigTx.Executed
}

// TestMultiSigConfirmUsesDowngradedOwnerWeight 降权后确认时快照高于当前权重：分叉前外层判定与
// 三类提案的内层判定都必须按快照执行，分叉后都必须按当前权重保持 pending。
// 提权用例只能钉住分叉后的内层接线，分叉前账户操作/owner操作的内层接线依赖本用例。
func TestMultiSigConfirmUsesDowngradedOwnerWeight(t *testing.T) {
	for _, tc := range staleWeightProposals() {
		for _, fork := range []struct {
			name          string
			height        int64
			expectExecAtC bool
		}{
			{name: "pre-fork keeps stale snapshot", height: 99, expectExecAtC: true},
			{name: "post-fork uses current owners", height: 100, expectExecAtC: false},
		} {
			t.Run(tc.name+"/"+fork.name, func(t *testing.T) {
				h := newStaleWeightTestDriver(t, fork.height)
				multiSigAddr := btc.FormatBtcAddr(address.MultiSignVer, []byte("stale-weight-downgrade-"+tc.name))
				setMultiSigAccToDb(h.stateDB, &mty.MultiSig{
					MultiSigAddr:   multiSigAddr,
					CreateAddr:     AddrA,
					Owners:         []*mty.Owner{{OwnerAddr: AddrA, Weight: 4}, {OwnerAddr: AddrB, Weight: 5}, {OwnerAddr: AddrC, Weight: 4}, {OwnerAddr: AddrD, Weight: 10}},
					RequiredWeight: 10,
					DailyLimits: []*mty.DailyLimit{{
						Symbol: Symbol, Execer: Asset, DailyLimit: 1, SpentToday: 0, LastDay: 1539918074,
					}},
				})
				coinAcc, err := account.NewAccountDB(h.cfg, Asset, getRealSymbol(Symbol), h.stateDB)
				require.NoError(t, err)
				coinAcc.SaveExecAccount(address.ExecAddress(mty.MultiSigX), &types.Account{Addr: multiSigAddr, Frozen: 100})

				// A(4) 提交、B(5) 确认：4+5=9 < 10，保持 pending
				proposalTx, err := signTx(tc.buildProposal(t, multiSigAddr), PrivKeyA)
				require.NoError(t, err)
				h.api.On("GetTransactionByHash", mock.Anything).Return(&types.TransactionDetails{
					Txs: []*types.TransactionDetail{{Tx: proposalTx}},
				}, nil)
				_, err = h.driver.Exec(proposalTx, 2)
				require.NoError(t, err)
				h.confirm(t, multiSigAddr, 0, PrivKeyB)
				require.False(t, h.executed(t, multiSigAddr, 0))

				// D(10) 单独把 B 降为 1
				modifyTx, err := multiSigOwnerOperate(&mty.MultiSigOwnerOperate{
					MultiSigAccAddr: multiSigAddr, OldOwner: AddrB, OperateFlag: mty.OwnerModify, NewWeight: 1,
				})
				require.NoError(t, err)
				h.execSigned(t, modifyTx, PrivKeyD)
				accountAfterModify, err := getMultiSigAccFromDb(h.stateDB, multiSigAddr)
				require.NoError(t, err)
				require.NotNil(t, accountAfterModify)
				ownerWeight, isowner := isOwner(accountAfterModify, AddrB)
				require.True(t, isowner)
				require.Equal(t, uint64(1), ownerWeight)
				require.False(t, h.executed(t, multiSigAddr, 0))

				// C(4) 确认：分叉前快照 4+5+4=13 执行；分叉后当前权重 4+1+4=9 仍 pending，补 D(10) 后执行
				h.confirm(t, multiSigAddr, 0, PrivKeyC)
				assert.Equal(t, fork.expectExecAtC, h.executed(t, multiSigAddr, 0))
				if !fork.expectExecAtC {
					h.confirm(t, multiSigAddr, 0, PrivKeyD)
					assert.True(t, h.executed(t, multiSigAddr, 0))
				}
				if tc.checkExecuted != nil {
					tc.checkExecuted(t, h, multiSigAddr)
				}
			})
		}
	}
}

func TestQueryMultiSigTxConfirmedWeightUsesCurrentOwnerWeight(t *testing.T) {
	for _, tc := range []struct {
		name   string
		height int64
		want   uint64
	}{
		{name: "pre-fork uses snapshot", height: 99, want: 10},
		{name: "post-fork uses current owners", height: 100, want: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newStaleWeightForkConfig(t, 100)
			api := new(apimock.QueueProtocolAPI)
			api.On("GetConfig", mock.Anything).Return(cfg, nil)
			multiSig, ok := newMultiSig().(*MultiSig)
			require.True(t, ok)
			localDB := new(dbmock.KVDB)
			multiSig.SetEnv(tc.height, 1539918074, 1539918074)
			multiSig.SetAPI(api)
			multiSig.SetLocalDB(localDB)

			multiSigAddr := btc.FormatBtcAddr(address.MultiSignVer, []byte("stale-weight-query-test"))
			acc := &mty.MultiSig{
				MultiSigAddr: multiSigAddr,
				Owners:       []*mty.Owner{{OwnerAddr: AddrA, Weight: 5}},
			}
			tx := &mty.MultiSigTx{
				MultiSigAddr: multiSigAddr,
				ConfirmedOwner: []*mty.Owner{
					{OwnerAddr: AddrA, Weight: 5},
					{OwnerAddr: AddrB, Weight: 5},
				},
			}
			localDB.On("Get", calcMultiSigAcc(multiSigAddr)).Return(types.Encode(acc), nil)
			localDB.On("Get", calcMultiSigAccTx(multiSigAddr, 0)).Return(types.Encode(tx), nil)

			reply, err := multiSig.Query_MultiSigTxConfirmedWeight(&mty.ReqMultiSigTxInfo{
				MultiSigAddr: multiSigAddr, TxId: 0,
			})
			require.NoError(t, err)
			confirmed, ok := reply.(*mty.Uint64)
			require.True(t, ok)
			assert.Equal(t, tc.want, confirmed.Data)
		})
	}
}
