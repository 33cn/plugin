package executor

import (
	"testing"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	rtypes "github.com/33cn/plugin/plugin/dapp/rollup/types"
	"github.com/stretchr/testify/require"
)

func TestNativeBatchActivation(t *testing.T) {
	r, state := newHardeningTestRollup(t, 0)
	cfg := r.GetAPI().GetConfig()
	cfg.SetDappFork(rtypes.RollupX, rtypes.ForkRollupNativeTx, 10)
	h := &types.Header{Height: 1, ParentHash: []byte("genesis"), TxCount: 2}
	cp := &rtypes.CheckPoint{ChainTitle: hardeningTestTitle, CommitRound: 1, Batch: &rtypes.BlockBatch{TxVersion: rtypes.NativeTxVersion, BlockHeaders: []*types.Header{h}}}
	r.SetEnv(9, 0, 0)
	require.ErrorIs(t, r.checkCommit(cp), rtypes.ErrBatchVersion)
	cp.Batch.TxVersion = 0
	require.ErrorIs(t, r.checkCommit(cp), ErrGetValPubs) // historical path is still open
	cp.Batch.TxVersion = 1
	r.SetEnv(10, 0, 0)
	require.ErrorIs(t, r.checkCommit(cp), ErrGetValPubs)
	cfg.SetDappFork(rtypes.RollupX, rtypes.ForkSecurityHardening, 11)
	require.ErrorIs(t, r.checkCommit(cp), rtypes.ErrBatchVersion)
	r.SetEnv(11, 0, 0)
	cp.Batch.TxVersion = 2
	require.ErrorIs(t, r.checkCommit(cp), rtypes.ErrBatchVersion)
	for _, v := range []uint32{0, 1} {
		status := &rtypes.RollupStatus{CommitRound: 1, CommitBlockHeight: 1, CommitBlockHash: common.ToHex(common.Sha256(types.Encode(h))), BlockFragIndex: 1, FragmentTxVersion: v}
		require.NoError(t, state.Set(formatRollupStatusKey(hardeningTestTitle), types.Encode(status)))
		cp.CommitRound = 2
		cp.Batch.TxVersion = 1 - v
		require.ErrorIs(t, r.checkCommit(cp), rtypes.ErrBatchVersion)
		cp.Batch.TxVersion = v
		require.ErrorIs(t, r.checkCommit(cp), ErrGetValPubs)
	}
}

func TestNativeProofAndTransactionChecks(t *testing.T) {
	r, cp, keys := newDedupTestExecutor(t, 4)
	cfg := r.GetAPI().GetConfig()
	_, priv := util.Genaddress()
	tx := &types.Transaction{Execer: []byte("coins"), ChainID: cfg.GetChainID(), Nonce: 1}
	require.NoError(t, tx.SignTx(types.SECP256K1, priv))
	raw := types.Encode(tx)
	b := cp.Batch
	b.TxVersion = rtypes.NativeTxVersion
	b.BlockHeaders[0].TxCount = 1
	b.TxList = [][]byte{raw}
	signWith(t, cp, keys[:2])
	require.ErrorIs(t, r.checkCommit(cp), ErrInvalidValidator)
	signWith(t, cp, append(keys[:3:3], keys[0]))
	require.ErrorIs(t, r.checkCommit(cp), ErrInvalidValidatorSign)
	signWith(t, cp, keys[:3])
	require.NoError(t, r.checkCommit(cp))
	cp.AggregateValidatorSign = nil
	require.ErrorIs(t, r.checkCommit(cp), ErrInvalidValidatorSign)
	signWith(t, cp, keys[:3])
	b.TxList = nil
	require.ErrorIs(t, r.checkCommit(cp), ErrInvalidValidatorSign)
	// Even a valid validator proof does not authorize a missing or modified native signature.
	signWith(t, cp, keys[:3])
	require.ErrorIs(t, r.checkCommit(cp), rtypes.ErrNativeBatch)
	tx.Nonce++
	b.TxList = [][]byte{types.Encode(tx)}
	signWith(t, cp, keys[:3])
	require.ErrorIs(t, r.checkCommit(cp), types.ErrSign)
	tx.ChainID++
	require.NoError(t, tx.SignTx(types.SECP256K1, priv))
	b.TxList[0] = types.Encode(tx)
	signWith(t, cp, keys[:3])
	require.ErrorIs(t, r.checkCommit(cp), rtypes.ErrNativeBatch)
	b.TxList[0] = raw
	check := func(start int32) error { return rtypes.CheckNativeBatch(b, start, cp.ChainTitle, cfg.GetChainID(), 0) }
	require.NoError(t, check(0))
	b.TxAddrIDList = []byte{0}
	require.ErrorIs(t, check(0), rtypes.ErrNativeBatch)
	b.TxAddrIDList = nil
	b.CrossTxResults = []byte{1}
	require.ErrorIs(t, check(0), rtypes.ErrNativeBatch)
	b.CrossTxResults = nil
	b.CrossTxCheckHash = []byte{2}
	require.ErrorIs(t, check(0), rtypes.ErrNativeBatch)
	b.CrossTxCheckHash = nil
	b.TxList[0] = append(append([]byte(nil), raw...), 0xf8, 0x07, 0x01)
	require.ErrorIs(t, check(0), rtypes.ErrNativeBatch)
	b.TxList[0] = raw
	b.BlockHeaders[0].TxCount = 3
	b.BlockFragIndex = 2
	require.NoError(t, check(1))
	require.ErrorIs(t, check(0), rtypes.ErrNativeBatch)
	require.ErrorIs(t, check(2), rtypes.ErrNativeBatch)
	b.BlockFragIndex = 3
	require.ErrorIs(t, check(2), rtypes.ErrNativeBatch)
	b.BlockFragIndex = 0
	require.NoError(t, check(2))
	require.ErrorIs(t, check(3), rtypes.ErrNativeBatch)
}
