package rollup

import (
	"bytes"
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/crypto"
	"github.com/33cn/chain33/system/crypto/leansphincs"
	"github.com/33cn/chain33/system/crypto/secp256k1"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	"github.com/33cn/plugin/plugin/crypto/bls"
	pt "github.com/33cn/plugin/plugin/dapp/paracross/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rollup/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

const testTitle = "user.p.test."
const testRate int64 = 12345

var testPQID = types.EncodeSignID(types.PQCryptoID, types.PQAddressID)

// Drivers are process global. Don't enable PQ for the legacy node tests.
func testRollup(t *testing.T) (*RollUp, *types.Chain33Config) {
	t.Helper()
	main := types.NewChain33Config(types.GetDefaultCfgstring())
	para := types.NewChain33Config(types.GetDefaultCfgstring())
	para.SetTitleOnlyForTest(testTitle)
	names, _ := crypto.GetCryptoList()
	var prev []string
	for _, name := range names {
		if _, err := crypto.Load(name, 0); err == nil {
			prev = append(prev, name)
		}
	}
	pqHeight := int64(-1)
	if _, err := address.LoadDriver(types.PQAddressID, 0); err == nil {
		pqHeight = 0
	}
	t.Cleanup(func() {
		crypto.Init(&crypto.Config{EnableTypes: prev}, nil)
		address.Init(&address.Config{EnableHeight: map[string]int64{"pq": pqHeight}})
	})
	crypto.Init(&crypto.Config{EnableTypes: append(prev, leansphincs.Name, bls.Name, secp256k1.Name), EnableHeight: map[string]int64{leansphincs.Name: 0}}, nil)
	address.Init(&address.Config{EnableHeight: map[string]int64{"pq": 0}})
	_, auth := util.Genaddress()
	_, validatorKey := bls.MustPrivKeyFromBytes(auth.Bytes())
	key, err := (leansphincs.Driver{}).GenKey()
	require.NoError(t, err)
	cfg := Config{
		FullDataCommit: true, FullDataVersion: 1, AuthKey: common.ToHex(auth.Bytes()),
		SubmitSignType: leansphincs.Name, SubmitKey: common.ToHex(key.Bytes()), SubmitPQUsed: new(uint64),
	}
	r := &RollUp{ctx: context.Background(), cfg: cfg, chainCfg: para, cross: &crossTxHandler{}, val: &validator{}, cache: newCommitCache(0)}
	status := &rtypes.RollupStatus{}
	r.cross.init(r, status)
	require.NoError(t, r.val.init(cfg, &rtypes.ValidatorPubs{BlsPubs: []string{common.ToHex(validatorKey.PubKey().Bytes())}}, status))
	return r, main
}

func userTx(t *testing.T, r *RollUp, ty int32, nonce int64, size int, cross bool) *types.Transaction {
	t.Helper()
	key, err := crypto.Load(types.GetSignName("", int(ty)), 0)
	require.NoError(t, err)
	priv, err := key.GenKey()
	require.NoError(t, err)
	tx := &types.Transaction{ChainID: r.chainCfg.GetChainID(), Nonce: nonce, Execer: []byte("coins"), Payload: make([]byte, size)}
	if cross {
		tx.Execer = []byte(testTitle + pt.ParaX)
		transfer := &pt.CrossAssetTransfer{AssetExec: testTitle + pt.ParaX, AssetSymbol: "coins.bty", Amount: 100,
			ToAddr: address.PubKeyToAddr(0, priv.PubKey().Bytes()), Note: string(make([]byte, size))}
		tx.Payload = types.Encode(&pt.ParacrossAction{Ty: pt.ParacrossActionCrossAssetTransfer,
			Value: &pt.ParacrossAction_CrossAssetTransfer{CrossAssetTransfer: transfer}})
	}
	require.NoError(t, tx.SignTx(ty, priv))
	return tx
}

func testBlock(height int64, txs ...*types.Transaction) *types.BlockDetail {
	d := &types.BlockDetail{Block: &types.Block{Height: height, Txs: txs, ParentHash: []byte("genesis")}}
	for i := range txs {
		d.Receipts = append(d.Receipts, &types.ReceiptData{Ty: int32(types.ExecOk - i%2)})
	}
	return d
}

func prepared(t *testing.T, r *RollUp, part batchPart, round int64) *commitInfo {
	t.Helper()
	r.cache.addCommitInfo(r.makeCommit(part, round))
	r.cache.addValidatorSign(true, r.val.sign(round, part.batch))
	info := r.cache.getPreparedCommit(round, r.val.aggregateSign)
	require.NotNil(t, info)
	return info
}

func TestCIP002NativeSlices(t *testing.T) {
	r, _ := testRollup(t)
	first := testBlock(1, userTx(t, r, secp256k1.ID, 1, 50, false))
	var txs []*types.Transaction
	for i := 0; i < 12; i++ {
		txs = append(txs, userTx(t, r, []int32{bls.ID, testPQID, secp256k1.ID}[i%3], int64(i+2), 8500, true))
	}
	second := testBlock(2, txs...)
	h := first.Block.GetHeader(r.chainCfg)
	h.Hash = nil
	second.Block.ParentHash = common.Sha256(types.Encode(h))
	input := []*types.BlockDetail{first, second, testBlock(3)}
	orig := types.Encode(second)
	r.cross.addMainChainCrossTx(42, txs)
	parts, err := r.buildCommitData(input, 0)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(parts), 3)
	require.Len(t, parts[0].batch.BlockHeaders, 2)
	var offset int32
	for i, p := range parts {
		b := p.batch
		require.NoError(t, rtypes.CheckNativeBatch(b, offset, testTitle, r.chainCfg.GetChainID(), 123))
		require.LessOrEqual(t, newBatchBudget(testTitle).size(b, len(p.hashes)), types.MaxTxSize)
		info := prepared(t, r, p, int64(i+1))
		if i > 0 {
			status := &rtypes.RollupStatus{CommitRound: int64(i), CommitBlockHeight: 2, BlockFragIndex: offset,
				CommitBlockHash: common.ToHex(common.Sha256(types.Encode(b.BlockHeaders[0]))), FragmentTxVersion: 1}
			require.True(t, info.follows(status))
			status.BlockFragIndex++
			require.False(t, info.follows(status))
			status.BlockFragIndex = offset
			status.FragmentTxVersion = 0
			require.False(t, info.follows(status))
			status.FragmentTxVersion = 1
			status.CommitBlockHash = "other branch"
			require.False(t, info.follows(status))
		}
		raw := b.TxList
		if i == 0 {
			require.Equal(t, types.Encode(first.Block.Txs[0]), raw[0])
			raw = raw[1:]
		}
		require.Len(t, info.crossTx.TxIndices, len(raw))
		results := new(big.Int).SetBytes(b.CrossTxResults)
		for j, encoded := range raw {
			idx := info.crossTx.TxIndices[j]
			require.Equal(t, types.Encode(txs[offset]), encoded)
			require.Equal(t, offset, idx.FilterIndex)
			require.EqualValues(t, 42, idx.BlockHeight)
			require.Equal(t, txs[offset].Hash(), idx.TxHash)
			require.EqualValues(t, 1-offset%2, results.Bit(j))
			offset++
		}
		if i+1 < len(parts) {
			require.Equal(t, offset, b.BlockFragIndex)
			require.EqualValues(t, 41, info.cp.CrossTxSyncedHeight)
			suffix, err := r.buildCommitData(input[1:], offset)
			require.NoError(t, err)
			require.Len(t, suffix, len(parts)-1-i)
			for j, next := range suffix {
				require.Equal(t, types.Encode(parts[i+1+j].batch), types.Encode(next.batch))
			}
		} else {
			require.Zero(t, b.BlockFragIndex)
			require.EqualValues(t, 42, info.cp.CrossTxSyncedHeight)
		}
	}
	require.EqualValues(t, len(txs), offset)
	require.Equal(t, orig, types.Encode(second))
}

func TestCIP002BatchLimitsAndLegacy(t *testing.T) {
	r, _ := testRollup(t)
	build := func(ds ...*types.BlockDetail) ([]batchPart, error) { return r.buildCommitData(ds, 0) }
	empty, err := build(testBlock(1))
	require.NoError(t, err)
	require.NoError(t, rtypes.CheckNativeBatch(empty[0].batch, 0, testTitle, r.chainCfg.GetChainID(), 1))
	limit := types.MaxTxSize
	size := 60000
	for i := 0; i < 2; i++ {
		parts, err := build(testBlock(1, userTx(t, r, bls.ID, 1, size, false)))
		require.NoError(t, err)
		actual := newBatchBudget(testTitle).size(parts[0].batch, 0)
		if i == 1 {
			require.Equal(t, limit, actual)
		}
		size += limit - actual
	}
	_, err = build(testBlock(1, userTx(t, r, bls.ID, 1, size+1, false)))
	require.ErrorIs(t, err, types.ErrTxMsgSizeTooBig)
	a := userTx(t, r, bls.ID, 1, 49000, false)
	b := userTx(t, r, bls.ID, 2, 49000, false)
	prefix, err := build(testBlock(1, a), testBlock(2, b))
	require.NoError(t, err)
	require.Len(t, prefix, 1)
	require.Len(t, prefix[0].batch.BlockHeaders, 1)
	require.Zero(t, prefix[0].batch.BlockFragIndex)
	r.cfg.FullDataVersion = 0
	legacy, err := build(testBlock(1, a, b))
	require.NoError(t, err)
	require.Len(t, legacy, 2)
	for _, p := range legacy {
		batch := p.batch
		require.Zero(t, batch.TxVersion)
		require.Len(t, batch.TxList, 1)
		require.Len(t, batch.TxAddrIDList, 1)
		driver := bls.Driver{}
		pub, err := driver.PubKeyFromBytes(batch.PubKeyList[0])
		require.NoError(t, err)
		sig, err := driver.SignatureFromBytes(batch.AggregateTxSign)
		require.NoError(t, err)
		require.NoError(t, driver.VerifyAggregatedN([]crypto.PubKey{pub}, batch.TxList, sig))
	}
	pq := userTx(t, r, testPQID, 3, 0, false)
	_, err = build(testBlock(1, pq))
	require.ErrorContains(t, err, "BLS")
	r.cfg.FullDataCommit = false
	headers, err := build(testBlock(1, pq))
	require.NoError(t, err)
	require.Empty(t, headers[0].batch.TxList)
	require.Empty(t, headers[0].batch.AggregateTxSign)
	r.cfg.FullDataCommit = true
	r.cfg.FullDataVersion = 1
	pq.Signature.Ty = types.PQCryptoID
	_, err = build(testBlock(1, pq))
	require.Error(t, err)
}

func TestCIP002SubmitterAndFees(t *testing.T) {
	r, main := testRollup(t)
	auth, err := loadKey(secp256k1.Name, r.cfg.AuthKey)
	require.NoError(t, err)
	legacy, err := newSubmitter(Config{}, auth)
	require.NoError(t, err)
	require.NotEqual(t, legacy.commitAddr, r.val.commitAddr)
	cfg := &types.ChainConfigInfo{ChainID: main.GetChainID(), MinTxFeeRate: testRate, MaxTxFee: 10000000}
	for _, cross := range []bool{false, true} {
		parts, err := r.buildCommitData([]*types.BlockDetail{testBlock(1, userTx(t, r, testPQID, 1, 5, cross))}, 0)
		require.NoError(t, err)
		info := prepared(t, r, parts[0], 1)
		proof := types.Encode(info.cp)
		for _, s := range []*submitter{&legacy, &r.val.submitter} {
			tx, err := s.signCommit(info, cfg, 10, testRate-1)
			require.NoError(t, err)
			require.Equal(t, proof, types.Encode(info.cp))
			require.Equal(t, s.commitAddr, tx.From())
			require.NoError(t, tx.Check(main, 10, testRate, cfg.MaxTxFee))
			require.LessOrEqual(t, types.Size(tx), newBatchBudget(testTitle).size(info.cp.Batch, len(parts[0].hashes)))
			if cross {
				group, err := tx.GetTxGroup()
				require.NoError(t, err)
				require.Len(t, group.Txs, 2)
				require.True(t, group.CheckSign(10))
				require.Zero(t, group.Txs[1].Fee)
				require.Equal(t, s.commitAddr, group.Txs[1].From())
				fee, err := group.GetRealFee(testRate)
				require.NoError(t, err)
				require.GreaterOrEqual(t, tx.Fee, fee)
			} else {
				require.True(t, tx.CheckSign(10))
				fee, err := tx.GetRealFee(testRate)
				require.NoError(t, err)
				require.GreaterOrEqual(t, tx.Fee, fee)
			}
		}
	}
	require.EqualValues(t, 3, r.val.pqUsed)
	info := r.cache.getPreparedCommit(1, r.val.aggregateSign)
	cfg.MaxTxFee = 1
	_, err = r.val.signCommit(info, cfg, 10, testRate)
	require.ErrorIs(t, err, types.ErrTxFeeTooHigh)
	require.EqualValues(t, 3, r.val.pqUsed)
	cfg.MaxTxFee = 10000000
	r.val.pqUsed = leansphincs.MaxSignatures - 1
	_, err = r.val.signCommit(info, cfg, 10, testRate)
	require.Error(t, err)
	for _, bad := range []Config{
		{SubmitKey: r.cfg.SubmitKey}, {SubmitSignType: "unknown"},
		{SubmitSignType: leansphincs.Name, SubmitKey: r.cfg.SubmitKey},
		{SubmitSignType: leansphincs.Name, SubmitKey: r.cfg.AuthKey, SubmitPQUsed: new(uint64)},
		{SubmitSignType: leansphincs.Name, SubmitKey: r.cfg.SubmitKey, SubmitPQUsed: new(uint64), AddressID: 2},
	} {
		_, err := newSubmitter(bad, auth)
		require.Error(t, err)
	}
	for _, target := range []int{7999, 8000} {
		tx := &types.Transaction{Execer: []byte("rollup"), ChainID: main.GetChainID(), Nonce: 1, Fee: 8 * testRate, Payload: make([]byte, 160)}
		require.NoError(t, tx.SignTx(testPQID, r.val.key))
		tx.Payload = make([]byte, len(tx.Payload)+target-types.Size(tx))
		require.NoError(t, tx.SignTx(testPQID, r.val.key))
		require.True(t, tx.CheckSign(10))
		require.Equal(t, target, types.Size(tx))
		fee, err := tx.GetRealFee(testRate)
		require.NoError(t, err)
		require.Equal(t, int64(target/1000+1)*testRate, fee)
		if target == 8000 {
			require.ErrorIs(t, checkFee(tx.Fee, fee, 0), types.ErrTxFeeTooLow)
		} else {
			require.NoError(t, checkFee(tx.Fee, fee, 0))
		}
	}
}

type testMain struct {
	types.Chain33Client
	status rtypes.RollupStatus
	cfg    types.ChainConfigInfo
	height int64
	forks  map[string]int64
	sent   []*types.Transaction
}

func (m *testMain) GetChainConfig(context.Context, *types.ReqNil, ...grpc.CallOption) (*types.ChainConfigInfo, error) {
	return &m.cfg, nil
}
func (m *testMain) GetLastHeader(context.Context, *types.ReqNil, ...grpc.CallOption) (*types.Header, error) {
	return &types.Header{Height: m.height}, nil
}
func (m *testMain) GetFork(_ context.Context, k *types.ReqKey, _ ...grpc.CallOption) (*types.Int64, error) {
	h, ok := m.forks[string(k.Key)]
	if !ok {
		return nil, types.ErrNotFound
	}
	return &types.Int64{Data: h}, nil
}
func (m *testMain) QueryChain(context.Context, *types.ChainExecutor, ...grpc.CallOption) (*types.Reply, error) {
	return &types.Reply{IsOk: true, Msg: types.Encode(&m.status)}, nil
}
func (m *testMain) GetProperFee(context.Context, *types.ReqProperFee, ...grpc.CallOption) (*types.ReplyProperFee, error) {
	return &types.ReplyProperFee{ProperFee: testRate}, nil
}
func (m *testMain) SendTransaction(_ context.Context, tx *types.Transaction, _ ...grpc.CallOption) (*types.Reply, error) {
	m.sent = append(m.sent, tx)
	return &types.Reply{IsOk: true}, nil
}
func TestCIP002RetryAndGates(t *testing.T) {
	r, _ := testRollup(t)
	parts, err := r.buildCommitData([]*types.BlockDetail{testBlock(1)}, 0)
	require.NoError(t, err)
	info := prepared(t, r, parts[0], 1)
	main := &testMain{height: 9, forks: map[string]int64{types.ForkQuantumSunset: 20, rtypes.RollupX + "-" + rtypes.ForkRollupNativeTx: 10, rtypes.RollupX + "-" + rtypes.ForkSecurityHardening: 5}}
	main.cfg.ChainID = r.chainCfg.GetChainID()
	r.mainChainGrpc = main
	require.ErrorIs(t, r.commit2MainChain(info), rtypes.ErrBatchVersion)
	main.height = 10
	main.cfg.ChainID++
	require.ErrorIs(t, r.commit2MainChain(info), types.ErrTxChainID)
	main.cfg.ChainID--
	require.NoError(t, r.commit2MainChain(info))
	now := time.Now()
	attempt := commitAttempt{1, now}
	require.False(t, attempt.ready(1, now))
	require.True(t, attempt.ready(1, now.Add(retryInterval)))
	require.True(t, attempt.ready(2, now))
	require.NoError(t, r.commit2MainChain(info))
	main.status.CommitRound = 1
	require.Error(t, r.commit2MainChain(info))
	require.Len(t, main.sent, 2)
	main.status.CommitRound = 0
	main.status.CommitBlockHash = "different parent"
	require.Error(t, r.commit2MainChain(info))
	require.EqualValues(t, 2, r.val.pqUsed)
	main.status.CommitBlockHash = ""
	r.cache.cleanHistory(1)
	require.NoError(t, r.commit2MainChain(r.cache.getPreparedCommit(1, r.val.aggregateSign)))
	require.Len(t, main.sent, 3)
	require.True(t, bytes.Equal(main.sent[2].Payload, main.sent[0].Payload))
	main.height = 19
	require.ErrorIs(t, r.commit2MainChain(info), types.ErrQuantumSunset)
	_, _, err = r.mainRules(&rtypes.BlockBatch{}, false)
	require.ErrorIs(t, err, types.ErrQuantumSunset)
	delete(main.forks, types.ForkQuantumSunset)
	require.Error(t, r.commit2MainChain(info))
	require.EqualValues(t, 3, r.val.pqUsed)
}

func TestCIP002Rotation(t *testing.T) {
	r, _ := testRollup(t)
	cfg := r.cfg
	addr, key := util.Genaddress()
	cfg.SubmitSignType, cfg.SubmitPQUsed = secp256k1.Name, nil
	cfg.SubmitKey, cfg.SubmitAccount = common.ToHex(key.Bytes()), addr
	self := common.ToHex(r.val.blsKey.PubKey().Bytes())
	var peer []*validator
	var pub []string
	for i := 0; i < 4; i++ {
		k, err := r.val.blsDriver.GenKey()
		require.NoError(t, err)
		peer = append(peer, &validator{blsKey: k})
		pub = append(pub, common.ToHex(k.PubKey().Bytes()))
	}
	members := &rtypes.ValidatorPubs{BlsPubs: []string{pub[0], pub[0][2:], self, pub[1], pub[2]}}
	v := new(validator)
	require.NoError(t, v.init(cfg, members, &rtypes.RollupStatus{}))
	require.Equal(t, addr, v.commitAddr)
	require.NotEqual(t, r.val.commitAddr, v.commitAddr)
	require.Equal(t, 4, v.getValidatorCount())
	round, ok := v.isMyCommitTurn(60)
	require.True(t, ok)
	require.EqualValues(t, 1, round)
	b := &rtypes.BlockBatch{BlockHeaders: []*types.Header{{Height: 1}}}
	sig := v.sign(round, b)
	require.Equal(t, types.Encode(r.val.sign(round, b)), types.Encode(sig))
	set := &validatorSignMsgSet{self: sig, others: []*rtypes.ValidatorSignMsg{
		sig, peer[0].sign(round, b), peer[1].sign(round+1, b), peer[2].sign(round, &rtypes.BlockBatch{}),
	}}
	pubs, _ := v.aggregateSign(set)
	require.Empty(t, pubs)
	set.others = append(set.others, peer[1].sign(round, b))
	pubs, proof := v.aggregateSign(set)
	require.Len(t, pubs, 3)
	require.Len(t, proof, bls.BLSSignatureLength)
	v.updateValidators(&rtypes.ValidatorPubs{BlsPubs: []string{pub[2], self, pub[1], pub[3]}})
	require.False(t, v.validateSignMsg(peer[0].sign(round, b)))
	pubs, _ = v.aggregateSign(set)
	require.Empty(t, pubs)
	set.others = append(set.others, peer[3].sign(round, b))
	pubs, _ = v.aggregateSign(set)
	require.Len(t, pubs, 3)
	require.Equal(t, addr, v.commitAddr)
	v.updateValidators(&rtypes.ValidatorPubs{BlsPubs: pub})
	v.updateValidators(&rtypes.ValidatorPubs{})
	_, ok = v.isMyCommitTurn(60)
	require.False(t, ok)
	pubs, _ = v.aggregateSign(set)
	require.Empty(t, pubs)
}

func TestCIP002LegacyBLSOnlyPayer(t *testing.T) {
	r, main := testRollup(t)
	crypto.Init(&crypto.Config{EnableTypes: []string{bls.Name}}, nil)
	_, err := crypto.Load(secp256k1.Name, 10)
	require.ErrorIs(t, err, crypto.ErrDriverNotEnable)
	r.cfg.FullDataVersion = 0
	auth, err := loadKey(secp256k1.Name, r.cfg.AuthKey)
	require.NoError(t, err)
	legacy, err := newSubmitter(Config{}, auth)
	require.NoError(t, err)
	cfg := &types.ChainConfigInfo{ChainID: main.GetChainID(), MinTxFeeRate: testRate}
	var signed []*types.Transaction
	for _, cross := range []bool{false, true} {
		parts, err := r.buildCommitData([]*types.BlockDetail{testBlock(1, userTx(t, r, bls.ID, 1, 5, cross))}, 0)
		require.NoError(t, err)
		info := prepared(t, r, parts[0], 1)
		tx, err := legacy.signCommit(info, cfg, 10, testRate)
		require.NoError(t, err)
		signed = append(signed, tx)
		_, err = r.val.signCommit(info, cfg, 10, testRate)
		require.ErrorIs(t, err, crypto.ErrDriverNotEnable)
	}
	crypto.Init(&crypto.Config{EnableTypes: []string{bls.Name, secp256k1.Name}}, nil)
	require.True(t, signed[0].CheckSign(10))
	group, err := signed[1].GetTxGroup()
	require.NoError(t, err)
	require.True(t, group.CheckSign(10))
}
