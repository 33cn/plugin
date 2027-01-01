package rollup

import (
	"testing"

	"github.com/33cn/chain33/account"
	apimock "github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	dbm "github.com/33cn/chain33/common/db"
	dbmock "github.com/33cn/chain33/common/db/mocks"
	"github.com/33cn/chain33/pluginmgr"
	"github.com/33cn/chain33/system/crypto/secp256k1"
	drivers "github.com/33cn/chain33/system/dapp"
	"github.com/33cn/chain33/types"
	"github.com/33cn/plugin/plugin/crypto/bls"
	pexec "github.com/33cn/plugin/plugin/dapp/paracross/executor"
	pt "github.com/33cn/plugin/plugin/dapp/paracross/types"
	rexec "github.com/33cn/plugin/plugin/dapp/rollup/executor"
	rtypes "github.com/33cn/plugin/plugin/dapp/rollup/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Use real drivers, encoding, account writes and signatures. Only membership,
// the source tx lookup and block application are supplied by the test harness.
func TestCIP002Settlement(t *testing.T) {
	r, main := testRollup(t)
	pluginmgr.InitExec(main)
	state, err := dbm.NewGoMemDB("state", "state", 1024)
	require.NoError(t, err)
	defer state.Close()
	api := new(apimock.QueueProtocolAPI)
	api.On("GetConfig").Return(main)
	api.On("Query", mock.Anything, "GetNodeGroupStatus", mock.Anything).Return(&pt.ParaNodeGroupStatus{BlsPubKeys: common.ToHex(r.val.blsKey.PubKey().Bytes())}, nil)
	cross := userTx(t, r, testPQID, 1, 0, true)
	api.On("QueryTx", mock.Anything).Return(&types.TransactionDetail{Tx: cross}, nil)
	driver := func(name string) drivers.Driver {
		d, err := drivers.LoadDriver(name, -1)
		require.NoError(t, err)
		d.SetAPI(api)
		d.SetStateDB(state)
		d.SetLocalDB(new(dbmock.KVDB))
		d.SetEnv(10, 1000, 0)
		d.SetBlockInfo(nil, nil, 0)
		return d
	}
	roll, para := driver(rtypes.RollupX), driver(pt.ParaX)
	acc, err := account.NewAccountDB(main, "coins", "bty", state)
	require.NoError(t, err)
	pool, exec := address.ExecAddress(testTitle+pt.ParaX), address.ExecAddress(pt.ParaX)
	_, err = acc.ExecDeposit(pool, exec, 1000)
	require.NoError(t, err)
	apply := func(d drivers.Driver, tx *types.Transaction, index int) {
		receipt, err := d.Exec(tx, index)
		require.NoError(t, err)
		require.EqualValues(t, types.ExecOk, receipt.Ty)
		for _, kv := range receipt.KV {
			require.NoError(t, state.Set(kv.Key, kv.Value))
		}
	}
	cfg := &types.ChainConfigInfo{ChainID: main.GetChainID(), MinTxFeeRate: testRate, MaxTxFee: 10000000}
	blocks := []*types.BlockDetail{
		testBlock(1, userTx(t, r, testPQID, 2, 1, false)), // header only
		testBlock(2, userTx(t, r, bls.ID, 3, 0, false)),   // legacy BLS aggregate
		testBlock(3, userTx(t, r, bls.ID, 4, 0, false), userTx(t, r, secp256k1.ID, 5, 0, false)),
		testBlock(4, cross), // all PQ with a real withdrawal
		testBlock(5, userTx(t, r, bls.ID, 6, 43000, false), userTx(t, r, testPQID, 7, 1, false), userTx(t, r, secp256k1.ID, 8, 43000, false)),
	}
	var round int64
	for i, block := range blocks {
		r.cfg.FullDataCommit = i != 0
		r.cfg.FullDataVersion = 0
		if i >= 2 {
			r.cfg.FullDataVersion = rtypes.NativeTxVersion
		}
		if i > 0 {
			h := blocks[i-1].Block.GetHeader(r.chainCfg)
			h.Hash = nil
			block.Block.ParentHash = common.Sha256(types.Encode(h))
		}
		parts, err := r.buildCommitData([]*types.BlockDetail{block}, 0)
		require.NoError(t, err)
		if i == 4 {
			require.Len(t, parts, 2)
		}
		for _, part := range parts {
			round++
			info := prepared(t, r, part, round)
			wire, err := r.val.signCommit(info, cfg, 10, testRate)
			require.NoError(t, err)
			tx := new(types.Transaction)
			require.NoError(t, types.Decode(types.Encode(wire), tx))
			require.NoError(t, tx.Check(main, 10, testRate, cfg.MaxTxFee))
			head := tx
			group, err := tx.GetTxGroup()
			require.NoError(t, err)
			if group != nil {
				require.True(t, group.CheckSign(10))
				head = group.Txs[0]
			} else {
				require.True(t, tx.CheckSign(10))
			}
			require.NoError(t, roll.CheckTx(head, 0))
			apply(roll, head, 0)
			require.ErrorIs(t, roll.CheckTx(head, 0), rexec.ErrOutOfOrderCommit)
			status, err := rexec.GetRollupStatus(state, testTitle)
			require.NoError(t, err)
			require.Equal(t, round, status.CommitRound)
			require.Equal(t, block.Block.Height, status.CommitBlockHeight)
			require.Equal(t, r.val.commitAddr, status.CommitAddr)
			require.Equal(t, part.batch.BlockFragIndex, status.BlockFragIndex)
			if status.BlockFragIndex > 0 {
				require.Equal(t, rtypes.NativeTxVersion, status.FragmentTxVersion)
			} else {
				require.Zero(t, status.FragmentTxVersion)
			}
			record, err := rexec.GetRoundInfo(state, testTitle, round)
			require.NoError(t, err)
			if i >= 2 {
				require.EqualValues(t, len(part.batch.TxList), record.CommitTxCount)
			} else if i == 1 {
				require.EqualValues(t, 2, record.CommitTxCount)
			}
			if i == 3 {
				require.NotNil(t, group)
				apply(para, group.Txs[1], 1)
				require.EqualValues(t, 900, acc.LoadExecAccount(pool, exec).Balance)
				replay, err := r.val.signCommit(info, cfg, 10, testRate)
				require.NoError(t, err)
				again, err := replay.GetTxGroup()
				require.NoError(t, err)
				require.True(t, again.CheckSign(10))
				_, err = para.Exec(again.Txs[1], 1)
				require.ErrorIs(t, err, pexec.ErrRollupRoundSettled)
				require.EqualValues(t, 900, acc.LoadExecAccount(pool, exec).Balance)
			}
			t.Logf("round=%d height=%d version=%d txs=%d fragment=%d transport=%d fee=%d proof=%d pubs=%d", round, status.CommitBlockHeight, part.batch.TxVersion, len(part.batch.TxList), status.BlockFragIndex, types.Size(tx), tx.Fee, len(info.cp.AggregateValidatorSign), len(info.cp.ValidatorPubs))
		}
	}
}
