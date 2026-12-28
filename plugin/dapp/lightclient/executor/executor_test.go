package executor

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common/crypto"
	dbm "github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	paratypes "github.com/33cn/plugin/plugin/dapp/paracross/types"
	rgbxtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func TestLightclientCheckTxBasic(t *testing.T) {
	cli := newLightclient().(*lightclient)
	_, priv := util.Genaddress()
	lightCfg.BtcNetName = "regtest"

	tx := &types.Transaction{Payload: []byte("invalid")}
	require.Equal(t, ErrDecodeAction, cli.CheckTx(tx, 0))

	action := &ltypes.LightClientAction{Ty: 999}
	tx.Payload = types.Encode(action)
	tx.Sign(types.SECP256K1, priv)
	require.Equal(t, types.ErrActionNotSupport, cli.CheckTx(tx, 0))
}

func TestMapBtcHeaderVerifyErr(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want error
	}{
		{
			name: "difficulty",
			err:  blockchain.RuleError{ErrorCode: blockchain.ErrUnexpectedDifficulty, Description: "bad bits"},
			want: ErrBtcTargetBits,
		},
		{
			name: "time too old",
			err:  blockchain.RuleError{ErrorCode: blockchain.ErrTimeTooOld, Description: "too old"},
			want: ErrBtcHeaderTimeTooOld,
		},
		{
			name: "time too new",
			err:  blockchain.RuleError{ErrorCode: blockchain.ErrTimeTooNew, Description: "too new"},
			want: ErrBtcHeaderTimeTooNew,
		},
		{
			name: "invalid time precision",
			err:  blockchain.RuleError{ErrorCode: blockchain.ErrInvalidTime, Description: "invalid time"},
			want: ErrBtcHeaderInvalidTime,
		},
		{
			name: "fallback",
			err:  errors.New("other"),
			want: ErrBtcHeaderVerify,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, mapBtcHeaderVerifyErr(tc.err))
		})
	}
}

func TestLightclientCheckBtcHeaders(t *testing.T) {
	dir, stateDB, localDB := util.CreateTestDB()
	defer util.CloseTestDB(dir, stateDB)

	cli := newLightclient().(*lightclient)
	setupTestDriver(t, cli)
	cli.SetStateDB(stateDB)
	cli.SetLocalDB(localDB)

	commitAddr, commitPriv := util.Genaddress()
	_, illegalPriv := util.Genaddress()
	useTestGuardianNodes(t, stateDB, commitAddr)
	lightCfg.BtcNetName = "regtest"

	regtest := &chaincfg.RegressionNetParams
	ts := types.Now().Add(-time.Hour)
	// Seed the consensus-state header table with heights 90..100 so median-time-past has
	// the full 11 samples. LocalDB is still populated but must not be used for consensus.
	var prev *ltypes.BtcHeader
	for h := uint64(90); h <= 100; h++ {
		prev = mineBtcHeader(t, prev, h, regtest.PowLimitBits, ts.Add(time.Duration(h-90)*time.Minute))
		encoded, err := ltypes.EncodeBtcHeaderState(prev)
		require.NoError(t, err)
		require.NoError(t, stateDB.Set(btcHeaderStateKey(h), encoded))
	}
	next := mineBtcHeader(t, prev, 101, regtest.PowLimitBits, ts.Add(20*time.Minute))

	require.NoError(t, stateDB.Set(btcLastHeaderKey(), types.Encode(prev)))

	t.Run("illegal commit address", func(t *testing.T) {
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{next}}, illegalPriv)
		require.Equal(t, ErrIllegalCommitAddress, cli.CheckTx(tx, 0))
	})

	t.Run("empty headers", func(t *testing.T) {
		tx := buildCheckTx(t, &ltypes.BtcHeaders{}, commitPriv)
		require.Equal(t, types.ErrInvalidParam, cli.CheckTx(tx, 0))
	})

	t.Run("nil header", func(t *testing.T) {
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{nil}}, commitPriv)
		require.Equal(t, types.ErrInvalidParam, cli.CheckTx(tx, 0))
	})

	t.Run("unknown ancestor", func(t *testing.T) {
		// B3/B4：首个头的父块必须是 canonical 链最近窗口里的已知区块。这里把 prevHash 改成零值，
		// 高度对得上（100）但 hash 对不上，属于"分叉点无从确认"，fail-closed。
		bad := cloneHeader(next)
		bad.PreviousHash = chainhash.Hash{}.String()
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{bad}}, commitPriv)
		require.Equal(t, ErrBtcHeaderUnknownAncestor, cli.CheckTx(tx, 0))
	})

	t.Run("batch internal disorder", func(t *testing.T) {
		// 批内头之间必须严格连续（高度 +1 且 prevHash 对得上）。
		third := mineBtcHeader(t, next, 102, regtest.PowLimitBits, ts.Add(3*time.Minute))
		bad := cloneHeader(third)
		bad.PreviousHash = chainhash.Hash{}.String()
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{next, bad}}, commitPriv)
		require.Equal(t, ErrBtcHeaderDisorder, cli.CheckTx(tx, 0))
	})

	t.Run("invalid wire header", func(t *testing.T) {
		bad := cloneHeader(next)
		bad.MerkleRoot = "not-a-hash"
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{bad}}, commitPriv)
		require.Equal(t, ErrToBtcWireHeader, cli.CheckTx(tx, 0))
	})

	t.Run("invalid header hash", func(t *testing.T) {
		bad := cloneHeader(next)
		bad.Hash = prev.Hash
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{bad}}, commitPriv)
		require.Equal(t, ErrInvalidBtcBlockHash, cli.CheckTx(tx, 0))
	})

	t.Run("target bits mismatch", func(t *testing.T) {
		badBitsHeader := mineBtcHeader(t, prev, 101, regtest.PowLimitBits-1, ts.Add(2*time.Minute))
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{badBitsHeader}}, commitPriv)
		require.Equal(t, ErrBtcTargetBits, cli.CheckTx(tx, 0))
	})

	t.Run("inbound rawHeader rejected", func(t *testing.T) {
		bad := cloneHeader(next)
		bad.RawHeader = []byte{1, 2, 3}
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{bad}}, commitPriv)
		require.Equal(t, types.ErrInvalidParam, cli.CheckTx(tx, 0))
	})

	t.Run("nonce out of uint32 range", func(t *testing.T) {
		bad := cloneHeader(next)
		bad.Nonce = 1 << 32
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{bad}}, commitPriv)
		require.Equal(t, ErrToBtcWireHeader, cli.CheckTx(tx, 0))
	})

	t.Run("bits out of uint32 range", func(t *testing.T) {
		bad := cloneHeader(next)
		bad.Bits = 1 << 32
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{bad}}, commitPriv)
		require.Equal(t, ErrToBtcWireHeader, cli.CheckTx(tx, 0))
	})

	t.Run("negative time", func(t *testing.T) {
		bad := cloneHeader(next)
		bad.Time = -1
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{bad}}, commitPriv)
		require.Equal(t, ErrToBtcWireHeader, cli.CheckTx(tx, 0))
	})

	t.Run("time out of uint32 range", func(t *testing.T) {
		bad := cloneHeader(next)
		bad.Time = 1 << 32
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{bad}}, commitPriv)
		require.Equal(t, ErrToBtcWireHeader, cli.CheckTx(tx, 0))
	})

	t.Run("success", func(t *testing.T) {
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{next}}, commitPriv)
		require.NoError(t, cli.CheckTx(tx, 0))
	})
}

func TestLightclientCheckBtcHeadersBootstrap(t *testing.T) {
	dir, stateDB, localDB := util.CreateTestDB()
	defer util.CloseTestDB(dir, stateDB)

	cli := newLightclient().(*lightclient)
	setupTestDriver(t, cli)
	cli.SetStateDB(stateDB)
	cli.SetLocalDB(localDB)

	commitAddr, commitPriv := util.Genaddress()
	useTestGuardianNodes(t, stateDB, commitAddr)
	lightCfg.BtcNetName = "regtest"

	regtest := &chaincfg.RegressionNetParams
	ts := types.Now().Add(-time.Hour)
	// 现有 CI 链就是从推导出的起点 1（regtest 无内置锚点 ⇒ 中继起点 = 1，即创世之后第一个块）长起来的：
	// 首个头的 previousHash 必须等于创世 hash，新增的锚点校验必须仍然放行。
	h1 := mineBtcHeaderFrom(t, regtest.GenesisHash.String(), 1, regtest.PowLimitBits, ts)
	h2 := mineBtcHeader(t, h1, 2, regtest.PowLimitBits, ts.Add(time.Minute))

	tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{h1, h2}}, commitPriv)
	require.NoError(t, cli.CheckTx(tx, 0))
}

// TestBtcHeadersBootstrapAnchor 覆盖 B5：bootstrap 时首个头必须锚定到该网络的真实链。
func TestBtcHeadersBootstrapAnchor(t *testing.T) {
	regtest := &chaincfg.RegressionNetParams
	genesisHash := regtest.GenesisHash.String()
	ts := types.Now().Add(-time.Hour)

	// 每轮用独立的 DB，避免状态互相污染。
	newCli := func(t *testing.T) (*lightclient, dbm.DB, dbm.KV) {
		t.Helper()
		dir, stateDB, localDB := util.CreateTestDB()
		cli := newLightclient().(*lightclient)
		setupTestDriver(t, cli)
		cli.SetStateDB(stateDB)
		cli.SetLocalDB(localDB)
		lightCfg.BtcNetName = "regtest"
		t.Cleanup(func() { util.CloseTestDB(dir, stateDB) })
		return cli, stateDB, localDB
	}

	t.Run("self-mined first header on a bogus parent is rejected", func(t *testing.T) {
		cli, stateDB, _ := newCli(t)
		commitAddr, commitPriv := util.Genaddress()
		useTestGuardianNodes(t, stateDB, commitAddr)
		// 攻击者自造链：Bits 直接取网络最大目标（powLimit），秒挖出头，且父块不是创世。
		orphan := mineBtcHeaderFrom(t, chainhash.Hash{}.String(), 1, regtest.PowLimitBits, ts)
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{orphan}}, commitPriv)
		require.ErrorIs(t, cli.CheckTx(tx, 0), ErrBtcHeaderNoAnchor)
	})

	t.Run("first header directly on regtest genesis is accepted", func(t *testing.T) {
		cli, stateDB, _ := newCli(t)
		commitAddr, commitPriv := util.Genaddress()
		useTestGuardianNodes(t, stateDB, commitAddr)
		h1 := mineBtcHeaderFrom(t, genesisHash, 1, regtest.PowLimitBits, ts)
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{h1}}, commitPriv)
		require.NoError(t, cli.CheckTx(tx, 0))
	})

	t.Run("first header on a known checkpoint is accepted", func(t *testing.T) {
		cli, stateDB, _ := newCli(t)
		commitAddr, commitPriv := util.Genaddress()
		useTestGuardianNodes(t, stateDB, commitAddr)

		// Anchors must sit on a difficulty-period boundary and carry a trusted raw header.
		checkpoint := mineBtcHeaderFrom(t, genesisHash, 2016, regtest.PowLimitBits, ts)
		installTestBtcCheckpoints(t, regtest.Net, map[uint64]*ltypes.BtcHeader{2016: checkpoint})

		// Height 2017, parent is the anchor, and no historical headers exist in StateDB/LocalDB.
		h2017 := mineBtcHeader(t, checkpoint, 2017, regtest.PowLimitBits, ts.Add(5*time.Minute))
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{h2017}}, commitPriv)
		require.NoError(t, cli.CheckTx(tx, 0))
	})

	t.Run("first header found on a different checkpoint hash is rejected", func(t *testing.T) {
		cli, stateDB, _ := newCli(t)
		commitAddr, commitPriv := util.Genaddress()
		useTestGuardianNodes(t, stateDB, commitAddr)

		checkpoint := mineBtcHeaderFrom(t, genesisHash, 2016, regtest.PowLimitBits, ts)
		installTestBtcCheckpoints(t, regtest.Net, map[uint64]*ltypes.BtcHeader{2016: checkpoint})

		// 父块 hash 与锚点不符：锚点表命中失败，且 localDB 无历史可回溯。
		other := mineBtcHeaderFrom(t, chainhash.Hash{}.String(), 2017, regtest.PowLimitBits, ts.Add(5*time.Minute))
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{other}}, commitPriv)
		require.ErrorIs(t, cli.CheckTx(tx, 0), ErrBtcHeaderNoAnchor)
	})

	t.Run("first header traceable only through localdb is rejected", func(t *testing.T) {
		cli, stateDB, localDB := newCli(t)
		commitAddr, commitPriv := util.Genaddress()
		useTestGuardianNodes(t, stateDB, commitAddr)

		// localDB 里伪造一条回到创世的连续 hash→height 索引链：不能作为 bootstrap 锚点
		// （信任根只有创世/checkpoint；逐高度头只存在共识 StateDB）。
		h1 := mineBtcHeaderFrom(t, genesisHash, 1, regtest.PowLimitBits, ts)
		h2 := mineBtcHeader(t, h1, 2, regtest.PowLimitBits, ts.Add(time.Minute))
		h3 := mineBtcHeader(t, h2, 3, regtest.PowLimitBits, ts.Add(2*time.Minute))
		h4 := mineBtcHeader(t, h3, 4, regtest.PowLimitBits, ts.Add(3*time.Minute))
		for _, h := range []*ltypes.BtcHeader{h1, h2, h3, h4} {
			require.NoError(t, localDB.Set(btcHeaderHashHeightKey(h.GetHash()), types.Encode(&types.Int64{Data: int64(h.Height)})))
		}

		h5 := mineBtcHeader(t, h4, 5, regtest.PowLimitBits, ts.Add(4*time.Minute))
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{h5}}, commitPriv)
		require.ErrorIs(t, cli.CheckTx(tx, 0), ErrBtcHeaderNoAnchor)
	})

	t.Run("broken localdb chain does not anchor", func(t *testing.T) {
		cli, stateDB, localDB := newCli(t)
		commitAddr, commitPriv := util.Genaddress()
		useTestGuardianNodes(t, stateDB, commitAddr)

		// localDB 的索引链在高度 3 处断链，同样不能作为 bootstrap 锚点。
		h1 := mineBtcHeaderFrom(t, genesisHash, 1, regtest.PowLimitBits, ts)
		h2 := mineBtcHeader(t, h1, 2, regtest.PowLimitBits, ts.Add(time.Minute))
		h4 := &ltypes.BtcHeader{Height: 4, Hash: "deadbeef", PreviousHash: h2.Hash}
		require.NoError(t, localDB.Set(btcHeaderHashHeightKey(h1.GetHash()), types.Encode(&types.Int64{Data: int64(h1.Height)})))
		require.NoError(t, localDB.Set(btcHeaderHashHeightKey(h2.GetHash()), types.Encode(&types.Int64{Data: int64(h2.Height)})))
		require.NoError(t, localDB.Set(btcHeaderHashHeightKey(h4.GetHash()), types.Encode(&types.Int64{Data: int64(h4.Height)})))

		h5 := mineBtcHeader(t, h4, 5, regtest.PowLimitBits, ts.Add(4*time.Minute))
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{h5}}, commitPriv)
		require.ErrorIs(t, cli.CheckTx(tx, 0), ErrBtcHeaderNoAnchor)
	})

	t.Run("first header on a non-genesis network is rejected", func(t *testing.T) {
		cli, stateDB, _ := newCli(t)
		commitAddr, commitPriv := util.Genaddress()
		useTestGuardianNodes(t, stateDB, commitAddr)

		// 用 mainnet 创世 hash 冒充 regtest 链的父块：网络不匹配，同样拒绝。
		h1 := mineBtcHeaderFrom(t, chaincfg.MainNetParams.GenesisHash.String(), 1, regtest.PowLimitBits, ts)
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{h1}}, commitPriv)
		require.ErrorIs(t, cli.CheckTx(tx, 0), ErrBtcHeaderNoAnchor)
	})
}

func TestLightclientExecBtcHeaders(t *testing.T) {
	t.Run("get last header error", func(t *testing.T) {
		dir, stateDB, _ := util.CreateTestDB()
		defer util.CloseTestDB(dir, stateDB)
		cli := newLightclient().(*lightclient)
		setupTestDriver(t, cli)
		cli.SetStateDB(stateDB)
		// Corrupt data to force decode error.
		require.NoError(t, stateDB.Set(btcLastHeaderKey(), []byte("bad-data")))

		headers := &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{{Height: 1, Hash: chainhash.Hash{}.String()}}}
		recp, err := cli.Exec_BtcHeaders(headers, &types.Transaction{}, 0)
		require.Nil(t, recp)
		require.Equal(t, ErrBtcGetLastHeader, err)
	})

	t.Run("success", func(t *testing.T) {
		dir, stateDB, _ := util.CreateTestDB()
		defer util.CloseTestDB(dir, stateDB)
		cli := newLightclient().(*lightclient)
		setupTestDriver(t, cli)
		cli.SetStateDB(stateDB)

		ts := time.Unix(1700000000, 0)
		prev := mineBtcHeaderFrom(t, chaincfg.RegressionNetParams.GenesisHash.String(),
			100, chaincfg.RegressionNetParams.PowLimitBits, ts)
		commit := mineBtcHeader(t, prev, 101, chaincfg.RegressionNetParams.PowLimitBits, ts.Add(time.Minute))
		commit.Confirmations = 6
		require.NoError(t, stateDB.Set(btcLastHeaderKey(), types.Encode(prev)))
		encodedPrev, err := ltypes.EncodeBtcHeaderState(prev)
		require.NoError(t, err)
		require.NoError(t, stateDB.Set(btcHeaderStateKey(prev.Height), encodedPrev))

		recp, err := cli.Exec_BtcHeaders(&ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{commit}}, &types.Transaction{}, 0)
		require.NoError(t, err)
		require.EqualValues(t, types.ExecOk, recp.Ty)
		// B3/B4：切换 canonical tip 时写 tip、链索引窗口、逐高度头表与 bootstrap 锚点
		require.Equal(t, types.Encode(commit), kvValue(recp.KV, btcLastHeaderKey()))
		compact := kvValue(recp.KV, btcHeaderStateKey(commit.Height))
		require.NotNil(t, compact)
		require.LessOrEqual(t, len(compact), 120, "逐高度头写入共识状态的是紧凑编码")
		decoded, err := ltypes.DecodeBtcHeaderState(compact)
		require.NoError(t, err)
		require.Equal(t, commit.GetHash(), decoded.GetHash())
		require.Equal(t, commit.GetMerkleRoot(), decoded.GetMerkleRoot())
		require.Equal(t, int64(100), func() int64 {
			anchor := &types.Int64{}
			require.NoError(t, types.Decode(kvValue(recp.KV, btcContextAnchorKey()), anchor))
			return anchor.GetData()
		}())

		saved := &ltypes.BtcHeader{}
		require.NoError(t, types.Decode(kvValue(recp.KV, btcLastHeaderKey()), saved))
		require.Equal(t, commit.Height, saved.Height)
		require.Equal(t, commit.Hash, saved.Hash)

		state := &ltypes.BtcChainState{}
		require.NoError(t, types.Decode(kvValue(recp.KV, btcChainStateKey()), state))
		require.Equal(t, []uint64{100, 101}, chainHeights(state))
		require.Equal(t, commit.Hash, state.GetNodes()[1].GetHash())
		require.NotEmpty(t, state.GetNodes()[1].GetWork, "每个候选节点都要带累积工作量")

		require.Len(t, recp.Logs, 1)
		log := &ltypes.BtcHeadersLog{}
		require.NoError(t, types.Decode(recp.Logs[0].Log, log))
		require.Equal(t, prev.Height, log.LastHeight)
		require.Equal(t, prev.Hash, log.LastHash)
		require.Equal(t, commit.Height, log.CommitHeight)
		require.Equal(t, commit.Hash, log.CommitHash)
		require.Equal(t, commit.Confirmations, log.Confirmations)
		// B3/B4 新增字段：扩展是"挂载在旧 tip 上"的切换
		require.EqualValues(t, 100, log.ForkHeight)
		require.True(t, log.CanonicalSwitched)
		require.EqualValues(t, btcReorgRuleVersion, log.ReorgRuleVersion)
		require.NotEmpty(t, log.TipWork)
	})
}

func TestLightclientExecLocalBtcHeaders(t *testing.T) {
	dir, stateDB, localDB := util.CreateTestDB()
	defer util.CloseTestDB(dir, stateDB)

	cli := newLightclient().(*lightclient)
	setupTestDriver(t, cli)
	cli.SetStateDB(stateDB)
	cli.SetLocalDB(localDB)

	h1 := &ltypes.BtcHeader{Height: 11, Hash: "h11"}
	h2 := &ltypes.BtcHeader{Height: 12, Hash: "h12"}
	// 旧分支残留的 hash 索引不再删除（由 Query_GetBtcHeaderByHash 的 StateDB hash 校验兜底）。
	old1 := &ltypes.BtcHeader{Height: 11, Hash: "old11"}
	require.NoError(t, localDB.Set(btcHeaderHashHeightKey(old1.Hash), types.Encode(&types.Int64{Data: int64(old1.Height)})))

	tx := &types.Transaction{Execer: []byte(ltypes.LightclientX)}
	receiptData := &types.ReceiptData{Logs: []*types.ReceiptLog{
		{Ty: ltypes.TyBtcHeadersLog, Log: types.Encode(&ltypes.BtcHeadersLog{
			LastHeight: 12, ForkHeight: 10, CanonicalSwitched: true,
			TipWork: big.NewInt(1).Bytes(), ReorgRuleVersion: btcReorgRuleVersion,
		})},
	}}
	dbSet, err := cli.ExecLocal_BtcHeaders(&ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{h1, h2}}, tx, receiptData, 0)
	require.NoError(t, err)
	require.NotNil(t, dbSet)

	// LocalDB 只写 hash -> height 查询索引，不写逐高度完整头副本，也不写删除（nil value）。
	require.True(t, hasKV(dbSet.KV, btcHeaderHashHeightKey(h1.Hash)))
	require.True(t, hasKV(dbSet.KV, btcHeaderHashHeightKey(h2.Hash)))
	indexPrefix := btcHeaderHashHeightKey("")
	rollbackKey := types.CalcRollbackKey(types.GetRealExecName(tx.Execer), tx.Hash())
	indexHeights := map[string]int64{}
	rollbackCount := 0
	for _, kv := range dbSet.KV {
		require.NotNil(t, kv.GetValue(), "localdb 更新不得包含删除项")
		require.NotEqual(t, legacyBtcLocalHeaderKey(h1.Height), kv.GetKey())
		require.NotEqual(t, legacyBtcLocalHeaderKey(h2.Height), kv.GetKey())
		switch {
		case bytes.HasPrefix(kv.GetKey(), indexPrefix):
			height := &types.Int64{}
			require.NoError(t, types.Decode(kv.GetValue(), height), "hash->height 索引值必须是 Int64")
			indexHeights[string(kv.GetKey()[len(indexPrefix):])] = height.GetData()
		case bytes.Equal(kv.GetKey(), rollbackKey):
			rbLog := &types.ReceiptLog{}
			require.NoError(t, types.Decode(kv.GetValue(), rbLog), "rollback KV 必须解码为 ReceiptLog")
			require.Equal(t, int32(types.TyLogRollback), rbLog.GetTy())
			rollbackCount++
		default:
			t.Fatalf("unexpected localdb KV key=%q", string(kv.GetKey()))
		}
	}
	require.Equal(t, map[string]int64{h1.Hash: int64(h1.Height), h2.Hash: int64(h2.Height)}, indexHeights,
		"只应写本批两个头的 hash->height 索引")
	require.Equal(t, 1, rollbackCount, "必须存在一条 rollback 记录")
	require.False(t, hasKV(dbSet.KV, btcHeaderHashHeightKey(old1.Hash)),
		"旧分支的 hash 索引允许残留，不主动删除")
	require.False(t, hasKV(dbSet.KV, legacyBtcLocalHeaderKey(old1.Height)))
}

// TestBtcHeadersPerTxLimit 覆盖 B7：单笔交易的头数上限。
func TestBtcHeadersPerTxLimit(t *testing.T) {
	dir, stateDB, localDB := util.CreateTestDB()
	defer util.CloseTestDB(dir, stateDB)

	cli := newLightclient().(*lightclient)
	setupTestDriver(t, cli)
	cli.SetStateDB(stateDB)
	cli.SetLocalDB(localDB)

	commitAddr, commitPriv := util.Genaddress()
	useTestGuardianNodes(t, stateDB, commitAddr)
	lightCfg.BtcNetName = "regtest"

	// 高度逐个 +1 但不挖矿：上限校验发生在 PoW/锚点校验之前，只要求 hash 非空。
	batch := func(n int) []*ltypes.BtcHeader {
		headers := make([]*ltypes.BtcHeader, 0, n)
		for i := 1; i <= n; i++ {
			headers = append(headers, &ltypes.BtcHeader{
				Height:       uint64(i),
				Hash:         fmt.Sprintf("hash-%d", i),
				PreviousHash: fmt.Sprintf("hash-%d", i-1),
			})
		}
		return headers
	}

	t.Run("at limit falls through to the next check", func(t *testing.T) {
		// 64 个头不会被上限拒绝（会因自造 hash 在后面的锚点校验被拒，这里只断言不是 ErrBtcHeadersTooMany）。
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: batch(maxBtcHeadersPerTx)}, commitPriv)
		require.ErrorIs(t, cli.CheckTx(tx, 0), ErrBtcHeaderNoAnchor)
	})

	t.Run("over limit is rejected", func(t *testing.T) {
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: batch(maxBtcHeadersPerTx + 1)}, commitPriv)
		require.Equal(t, ErrBtcHeadersTooMany, cli.CheckTx(tx, 0))
	})

	t.Run("relayer batch size is unaffected", func(t *testing.T) {
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: batch(16)}, commitPriv)
		require.NotEqual(t, ErrBtcHeadersTooMany, cli.CheckTx(tx, 0))
	})
}

// TestBtcHeadersDuplicateHeight 覆盖 B7：同一高度重复提交/跳高被拒。
func TestBtcHeadersDuplicateHeight(t *testing.T) {
	dir, stateDB, localDB := util.CreateTestDB()
	defer util.CloseTestDB(dir, stateDB)

	cli := newLightclient().(*lightclient)
	setupTestDriver(t, cli)
	cli.SetStateDB(stateDB)
	cli.SetLocalDB(localDB)

	commitAddr, commitPriv := util.Genaddress()
	useTestGuardianNodes(t, stateDB, commitAddr)
	lightCfg.BtcNetName = "regtest"

	t.Run("duplicate height in one tx", func(t *testing.T) {
		dup := []*ltypes.BtcHeader{
			{Height: 10, Hash: "hash-a", PreviousHash: "hash-0"},
			{Height: 10, Hash: "hash-b", PreviousHash: "hash-a"},
		}
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: dup}, commitPriv)
		require.Equal(t, ErrBtcHeaderDuplicateHeight, cli.CheckTx(tx, 0))
	})

	t.Run("skipped height in one tx", func(t *testing.T) {
		gap := []*ltypes.BtcHeader{
			{Height: 10, Hash: "hash-a", PreviousHash: "hash-0"},
			{Height: 12, Hash: "hash-b", PreviousHash: "hash-a"},
		}
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: gap}, commitPriv)
		require.Equal(t, ErrBtcHeaderDuplicateHeight, cli.CheckTx(tx, 0))
	})
}

// TestCheckBtcHeadersGuardianAuthorization covers the chain-state guardian authorization:
// missing/empty tables and non-members fail closed, members pass, and membership changes
// (join/quit) take effect on the same state. It also proves the dynamic membership table is
// authoritative over a stale ParaNodeGroupStatus.TargetAddrs record.
func TestCheckBtcHeadersGuardianAuthorization(t *testing.T) {
	regtest := &chaincfg.RegressionNetParams
	h1 := mineBtcHeaderFrom(t, regtest.GenesisHash.String(), 1, regtest.PowLimitBits, types.Now().Add(-time.Hour))

	newCli := func(t *testing.T) (*lightclient, dbm.DB) {
		t.Helper()
		dir, stateDB, localDB := util.CreateTestDB()
		t.Cleanup(func() { util.CloseTestDB(dir, stateDB) })
		cli := newLightclient().(*lightclient)
		setupTestDriver(t, cli)
		cli.SetStateDB(stateDB)
		cli.SetLocalDB(localDB)
		lightCfg.BtcNetName = "regtest"
		return cli, stateDB
	}

	commitAddr, commitPriv := util.Genaddress()
	other, otherPriv := util.Genaddress()

	t.Run("missing guardian table fails closed", func(t *testing.T) {
		cli, _ := newCli(t)
		prev := lightGuardianParachainTitle
		lightGuardianParachainTitle = rgbxtypes.DefaultGuardianParachainTitle
		t.Cleanup(func() { lightGuardianParachainTitle = prev })
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{h1}}, commitPriv)
		require.Equal(t, ErrGuardianNodeGroupUnavailable, cli.CheckTx(tx, 0))
	})

	t.Run("empty guardian table fails closed", func(t *testing.T) {
		cli, stateDB := newCli(t)
		useTestGuardianNodes(t, stateDB, "", " ")
		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{h1}}, commitPriv)
		require.Equal(t, ErrGuardianNodeGroupUnavailable, cli.CheckTx(tx, 0))
	})

	t.Run("non-member rejected, guardian passes, membership change takes effect", func(t *testing.T) {
		cli, stateDB := newCli(t)
		useTestGuardianNodes(t, stateDB, commitAddr)

		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{h1}}, commitPriv)
		require.NoError(t, cli.CheckTx(tx, 0))

		txOther := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{h1}}, otherPriv)
		require.Equal(t, ErrIllegalCommitAddress, cli.CheckTx(txOther, 0))

		// Simulate join/quit: old member leaves, new member joins on the same state.
		setLightGuardianNodesForTest(t, stateDB, lightGuardianParachainTitle, other)
		require.Equal(t, ErrIllegalCommitAddress, cli.CheckTx(tx, 0))
		require.NoError(t, cli.CheckTx(txOther, 0))
	})

	t.Run("reads dynamic membership not stale ParaNodeGroupStatus.TargetAddrs", func(t *testing.T) {
		cli, stateDB := newCli(t)
		useTestGuardianNodes(t, stateDB, commitAddr)
		staleKey := []byte("mavl-paracross-nodegroup-apply-title-" + lightGuardianParachainTitle)
		require.NoError(t, stateDB.Set(staleKey,
			types.Encode(&paratypes.ParaNodeGroupStatus{TargetAddrs: other})))

		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{h1}}, commitPriv)
		require.NoError(t, cli.CheckTx(tx, 0))
		txOther := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{h1}}, otherPriv)
		require.Equal(t, ErrIllegalCommitAddress, cli.CheckTx(txOther, 0))

		// Removing the dynamic table fails closed even though the stale status exists.
		require.NoError(t, stateDB.Delete(rgbxtypes.GuardianNodeGroupKey(lightGuardianParachainTitle)))
		require.Equal(t, ErrGuardianNodeGroupUnavailable, cli.CheckTx(tx, 0))
		require.Equal(t, ErrGuardianNodeGroupUnavailable, cli.CheckTx(txOther, 0))
	})

	t.Run("uses guardianParachainTitle from rgbx config", func(t *testing.T) {
		cli, stateDB := newCli(t)
		cfg := types.NewChain33Config(types.MergeCfg(types.GetDefaultCfgstring(),
			"\n[exec.sub.rgbx]\nguardianParachainTitle=\"  user.p.custom.  \"\n"))
		title := guardianParachainTitleFromCfg(cfg)
		require.Equal(t, "user.p.custom.", title)
		prev := lightGuardianParachainTitle
		lightGuardianParachainTitle = title
		t.Cleanup(func() { lightGuardianParachainTitle = prev })
		setLightGuardianNodesForTest(t, stateDB, title, commitAddr)

		tx := buildCheckTx(t, &ltypes.BtcHeaders{Headers: []*ltypes.BtcHeader{h1}}, commitPriv)
		require.NoError(t, cli.CheckTx(tx, 0))
	})

	t.Run("title defaults when rgbx config is absent", func(t *testing.T) {
		cfg := types.NewChain33Config(types.GetDefaultCfgstring())
		require.Equal(t, rgbxtypes.DefaultGuardianParachainTitle, guardianParachainTitleFromCfg(cfg))
		require.Equal(t, rgbxtypes.DefaultGuardianParachainTitle, guardianParachainTitleFromCfg(nil))
	})
}

func setLightGuardianNodesForTest(t *testing.T, state dbm.KV, title string, addrs ...string) {
	t.Helper()
	key := rgbxtypes.GuardianNodeGroupKey(title)
	item := &types.ConfigItem{
		Key:   string(key),
		Value: &types.ConfigItem_Arr{Arr: &types.ArrayConfig{Value: addrs}},
	}
	require.NoError(t, state.Set(key, types.Encode(item)))
}

// useTestGuardianNodes resets the package guardian title to the default and writes the given
// guardian list into state. Tests restore the previous title automatically.
func useTestGuardianNodes(t *testing.T, state dbm.DB, addrs ...string) {
	t.Helper()
	prev := lightGuardianParachainTitle
	lightGuardianParachainTitle = rgbxtypes.DefaultGuardianParachainTitle
	t.Cleanup(func() { lightGuardianParachainTitle = prev })
	setLightGuardianNodesForTest(t, state, lightGuardianParachainTitle, addrs...)
}

// TestBtcChainContextCheckpoints 覆盖 B5 的锚点表：VerifyCheckpoint / FindPreviousCheckpoint 返回真实值。
func TestBtcChainContextCheckpoints(t *testing.T) {
	regtest := &chaincfg.RegressionNetParams
	hashAt := func(s string) *chainhash.Hash {
		h, err := chainhash.NewHashFromStr(s)
		require.NoError(t, err)
		return h
	}
	const (
		cp100 = "1111111111111111111111111111111111111111111111111111111111111111"
		cp200 = "2222222222222222222222222222222222222222222222222222222222222222"
	)

	// 未配置锚点表的网络：不做任何约束。
	plain := newBtcChainContext(regtest)
	require.True(t, plain.VerifyCheckpoint(100, hashAt(cp100)))
	ctx, err := plain.FindPreviousCheckpoint()
	require.NoError(t, err)
	require.Nil(t, ctx)

	btcCheckpointTable[regtest.Net] = map[uint64]string{100: cp100, 200: cp200}
	defer delete(btcCheckpointTable, regtest.Net)

	chainCtx := newBtcChainContext(regtest)
	require.Len(t, chainCtx.checkpoints, 2)

	require.True(t, chainCtx.VerifyCheckpoint(100, hashAt(cp100)))
	require.True(t, chainCtx.VerifyCheckpoint(200, hashAt(cp200)))
	require.False(t, chainCtx.VerifyCheckpoint(100, hashAt(cp200)))
	// 表里没有的高度不受约束。
	require.True(t, chainCtx.VerifyCheckpoint(150, hashAt(cp100)))

	chainCtx.setCheckHeight(250)
	prev, err := chainCtx.FindPreviousCheckpoint()
	require.NoError(t, err)
	require.NotNil(t, prev)
	require.EqualValues(t, 200, prev.Height())

	// 恰好等于锚点高度时，"之前的锚点"要退到上一个。
	chainCtx.setCheckHeight(200)
	prev, err = chainCtx.FindPreviousCheckpoint()
	require.NoError(t, err)
	require.NotNil(t, prev)
	require.EqualValues(t, 100, prev.Height())

	// 锚点之前（含未设置高度）无前置锚点。
	chainCtx.setCheckHeight(100)
	prev, err = chainCtx.FindPreviousCheckpoint()
	require.NoError(t, err)
	require.Nil(t, prev)

	chainCtx = newBtcChainContext(regtest)
	prev, err = chainCtx.FindPreviousCheckpoint()
	require.NoError(t, err)
	require.Nil(t, prev)
}

func buildCheckTx(t *testing.T, headers *ltypes.BtcHeaders, priv crypto.PrivKey) *types.Transaction {
	t.Helper()
	action := &ltypes.LightClientAction{
		Ty: ltypes.TyBtcHeadersAction,
		Value: &ltypes.LightClientAction_BtcHeaders{
			BtcHeaders: headers,
		},
	}
	tx := &types.Transaction{Payload: types.Encode(action)}
	tx.Sign(types.SECP256K1, priv)
	return tx
}

func mineBtcHeader(t *testing.T, prev *ltypes.BtcHeader, height uint64, bits uint32, ts time.Time) *ltypes.BtcHeader {
	t.Helper()

	prevHash := chainhash.Hash{}.String()
	if prev != nil {
		prevHash = prev.Hash
	}
	return mineBtcHeaderFrom(t, prevHash, height, bits, ts)
}

// mineBtcHeaderFrom 挖一个指定 previousHash 的头。bootstrap 场景下首个头的 previousHash
// 必须是该网络的创世 hash（见 checkBootstrapAnchor）。
func mineBtcHeaderFrom(t *testing.T, prevHash string, height uint64, bits uint32, ts time.Time) *ltypes.BtcHeader {
	t.Helper()

	pre, err := chainhash.NewHashFromStr(prevHash)
	require.NoError(t, err)
	merkle := chainhash.DoubleHashH([]byte{byte(height), byte(height >> 8)})

	head := &wire.BlockHeader{
		Version:    4,
		PrevBlock:  *pre,
		MerkleRoot: merkle,
		Timestamp:  ts,
		Bits:       bits,
	}
	target := blockchain.CompactToBig(bits)
	for {
		hash := head.BlockHash()
		if blockchain.HashToBig(&hash).Cmp(target) <= 0 {
			return &ltypes.BtcHeader{
				Hash:          hash.String(),
				Height:        height,
				Version:       uint32(head.Version),
				MerkleRoot:    head.MerkleRoot.String(),
				Time:          head.Timestamp.Unix(),
				Nonce:         uint64(head.Nonce),
				Bits:          int64(head.Bits),
				PreviousHash:  head.PrevBlock.String(),
				Confirmations: 0,
			}
		}
		head.Nonce++
		if head.Nonce == 0 {
			head.Timestamp = head.Timestamp.Add(time.Second)
		}
	}
}

func hasKV(kvs []*types.KeyValue, key []byte) bool {
	for _, kv := range kvs {
		if bytes.Equal(kv.Key, key) {
			return true
		}
	}
	return false
}

// kvValue 取 key 对应的 value；key 不存在返回 (nil, false) 语义下的 nil（测试里只用于断言"删除"）。
func kvValue(kvs []*types.KeyValue, key []byte) []byte {
	for _, kv := range kvs {
		if bytes.Equal(kv.Key, key) {
			return kv.GetValue()
		}
	}
	return nil
}

func cloneHeader(h *ltypes.BtcHeader) *ltypes.BtcHeader {
	return &ltypes.BtcHeader{
		Hash:          h.GetHash(),
		Confirmations: h.GetConfirmations(),
		Height:        h.GetHeight(),
		Version:       h.GetVersion(),
		MerkleRoot:    h.GetMerkleRoot(),
		Time:          h.GetTime(),
		Nonce:         h.GetNonce(),
		Bits:          h.GetBits(),
		Difficulty:    h.GetDifficulty(),
		PreviousHash:  h.GetPreviousHash(),
		NextHash:      h.GetNextHash(),
		RawHeader:     h.GetRawHeader(),
	}
}

func legacyBtcLocalHeaderKey(height uint64) []byte {
	return []byte(KeyPrefixLocalDB + fmt.Sprintf("btc-header-%010d", height))
}

func setBtcStateHeader(t *testing.T, state dbm.KV, header *ltypes.BtcHeader) {
	t.Helper()
	encoded, err := ltypes.EncodeBtcHeaderState(header)
	require.NoError(t, err)
	require.NoError(t, state.Set(btcHeaderStateKey(header.GetHeight()), encoded))
}

func setupTestDriver(t *testing.T, cli *lightclient) {
	t.Helper()
	api := &mocks.QueueProtocolAPI{}
	cfg := types.NewChain33Config(types.GetDefaultCfgstring())
	api.On("GetConfig").Return(cfg)
	cli.SetAPI(api)
}
