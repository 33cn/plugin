package rollup

import (
	"testing"
	"time"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/system/crypto/secp256k1"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	"github.com/33cn/chain33/util/testnode"
	"github.com/33cn/plugin/plugin/crypto/bls"
	pt "github.com/33cn/plugin/plugin/dapp/paracross/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rollup/types"
	"github.com/stretchr/testify/require"
)

// Register the validator by normal paracross transactions, then confirm both
// payers via a local main-chain mempool, solo consensus and state queries.
func TestCIP002Mempool(t *testing.T) {
	r, main := testRollup(t)
	m := main.GetModuleConfig()
	m.Crypto.EnableTypes = []string{secp256k1.Name, bls.Name, leansphincs.Name}
	m.Crypto.EnableHeight[leansphincs.Name] = 0
	m.Address.EnableHeight["pq"] = 0
	require.NoError(t, main.CheckPQConfig())
	node := testnode.NewWithConfig(main, nil)
	defer node.Close()
	api := node.GetAPI()
	send := func(tx *types.Transaction) int64 {
		t.Helper()
		reply, err := api.SendTx(tx)
		require.NoError(t, err)
		require.True(t, reply.GetIsOk(), string(reply.GetMsg()))
		var d *types.TransactionDetail
		require.Eventually(t, func() bool {
			d, err = api.QueryTx(&types.ReqHash{Hash: tx.Hash()})
			return err == nil && d.GetReceipt() != nil
		}, 10*time.Second, 50*time.Millisecond)
		require.EqualValues(t, types.ExecOk, d.Receipt.Ty, "%s", d.Receipt)
		return d.Height
	}
	send(util.CreateCoinsTx(main, node.GetGenesisKey(), r.val.commitAddr, 100*main.GetCoinPrecision()))
	register := func(cfg *pt.ParaNodeGroupConfig) string {
		t.Helper()
		action := &pt.ParacrossAction{Ty: pt.ParacrossActionNodeGroupApply,
			Value: &pt.ParacrossAction_NodeGroupConfig{NodeGroupConfig: cfg}}
		tx, err := types.FormatTx(main, testTitle+pt.ParaX, &types.Transaction{Payload: types.Encode(action)})
		require.NoError(t, err)
		require.NoError(t, tx.SignTx(types.SECP256K1, node.GetGenesisKey()))
		send(tx)
		return common.ToHex(tx.Hash())
	}
	pub := common.ToHex(r.val.blsKey.PubKey().Bytes())
	apply := register(&pt.ParaNodeGroupConfig{Title: testTitle, Op: pt.ParacrossNodeGroupApply, Addrs: node.GetGenesisAddress(), BlsPubKeys: pub})
	register(&pt.ParaNodeGroupConfig{Title: testTitle, Op: pt.ParacrossNodeGroupApprove, Id: apply})
	title := &rtypes.ChainTitle{Value: testTitle}
	members, err := api.Query(rtypes.RollupX, "GetValidatorPubs", title)
	require.NoError(t, err)
	require.Equal(t, []string{pub}, members.(*rtypes.ValidatorPubs).BlsPubs)
	legacy, err := newSubmitter(Config{}, node.GetGenesisKey())
	require.NoError(t, err)
	parent := []byte("genesis")
	for i, payer := range []*submitter{&r.val.submitter, &r.val.submitter, &legacy} {
		round := int64(i + 1)
		r.cfg.FullDataCommit, r.cfg.FullDataVersion = i > 0, 0
		if i > 0 {
			r.cfg.FullDataVersion = rtypes.NativeTxVersion
		}
		block := testBlock(round, userTx(t, r, testPQID, round, 1, false))
		block.Block.ParentHash = parent
		parts, err := r.buildCommitData([]*types.BlockDetail{block}, 0)
		require.NoError(t, err)
		info := prepared(t, r, parts[0], round)
		tip, err := api.GetLastHeader()
		require.NoError(t, err)
		cfg := &types.ChainConfigInfo{ChainID: main.GetChainID(), MinTxFeeRate: main.GetMinTxFeeRate(), MaxTxFee: main.GetMaxTxFee(tip.Height)}
		tx, err := payer.signCommit(info, cfg, tip.Height, cfg.MinTxFeeRate)
		require.NoError(t, err)
		height := send(tx)
		result, err := api.Query(rtypes.RollupX, "GetRollupStatus", title)
		require.NoError(t, err)
		status := result.(*rtypes.RollupStatus)
		require.Equal(t, round, status.CommitRound)
		require.Equal(t, payer.commitAddr, status.CommitAddr)
		parent = common.Sha256(types.Encode(parts[0].batch.BlockHeaders[0]))
		require.Equal(t, common.ToHex(parent), status.CommitBlockHash)
		t.Logf("confirmed round=%d height=%d payer=%d bytes=%d fee=%d proof=%d", round, height, payer.signID, types.Size(tx), tx.Fee, len(info.cp.AggregateValidatorSign))
	}
}
