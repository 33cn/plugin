// Copyright Fuzamei Corp. 2018 All Rights Reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package executor

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/types"
	"github.com/33cn/plugin/plugin/dapp/paracross/testnode"
	pt "github.com/33cn/plugin/plugin/dapp/paracross/types"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	indexTestTitle   = "user.p.test."
	indexTestHeight  = int64(100)
	indexTestExec    = "user.p.test.paracross"
	indexTestParaTx  = "user.p.test.coins"
	indexTestAddress = "1KSBd17H7ZK8iT37aJztFB22XGwsPTdwE4"
)

// newIndexTestTx 构造一笔交易, ty为跨链action类型
func newIndexTestTx(t testing.TB, cfg *types.Chain33Config, execer string, ty int32) *types.Transaction {
	return newIndexTestTxNonce(t, cfg, execer, ty, 0)
}

// newIndexTestTxNonce 同上, nonce用于区分同一区块内的重复交易
func newIndexTestTxNonce(t testing.TB, cfg *types.Chain33Config, execer string, ty int32, nonce int64) *types.Transaction {
	payload := &pt.ParacrossAction{Ty: ty}
	switch ty {
	case int32(pt.ParacrossActionAssetTransfer):
		payload.Value = &pt.ParacrossAction_AssetTransfer{AssetTransfer: &types.AssetsTransfer{
			Cointoken: "test", Amount: 10, To: indexTestAddress, Note: []byte("transfer")}}
	case int32(pt.ParacrossActionAssetWithdraw):
		payload.Value = &pt.ParacrossAction_AssetWithdraw{AssetWithdraw: &types.AssetsWithdraw{
			Cointoken: "test", Amount: 11, To: indexTestAddress}}
	case int32(pt.ParacrossActionCrossAssetTransfer):
		payload.Value = &pt.ParacrossAction_CrossAssetTransfer{CrossAssetTransfer: &pt.CrossAssetTransfer{
			AssetExec: "coins", AssetSymbol: "bty", Amount: 12, ToAddr: indexTestAddress}}
	default:
		payload.Value = &pt.ParacrossAction_Commit{Commit: &pt.ParacrossCommitAction{
			Status: &pt.ParacrossNodeStatus{Title: indexTestTitle, Height: 1}}}
	}
	tx := &types.Transaction{Execer: []byte(execer), Payload: types.Encode(payload), Nonce: nonce}
	tx.To = address.ExecAddress(execer)
	require.NotEmpty(t, tx.Hash())
	return tx
}

// newIndexTestDetail 构造区块, 收据全部ExecOk
func newIndexTestDetail(txs ...*types.Transaction) *types.BlockDetail {
	receipts := make([]*types.ReceiptData, len(txs))
	for i := range receipts {
		receipts[i] = &types.ReceiptData{Ty: types.ExecOk}
	}
	return &types.BlockDetail{
		Block:    &types.Block{Height: indexTestHeight, Txs: txs},
		Receipts: receipts,
	}
}

// newIndexTestStatus 构造commit状态, bitMapBits为平行链提交的跨链结果位图
func newIndexTestStatus(cfg *types.Chain33Config, detail *types.BlockDetail, bitMapBits ...uint) *pt.ParacrossNodeStatus {
	bitMap := big.NewInt(0)
	for _, bit := range bitMapBits {
		bitMap.SetBit(bitMap, int(bit), 1)
	}
	return &pt.ParacrossNodeStatus{
		Title:           indexTestTitle,
		Height:          1,
		MainBlockHeight: detail.Block.Height,
		MainBlockHash:   detail.Block.Hash(cfg),
		TxResult:        []byte(hex.EncodeToString(bitMap.Bytes())),
		// 长度不等于ParaCrossStatusBitMapVerLen, 否则会走"老版本平行链"的提前返回
		CrossTxResult: []byte("01"),
	}
}

// newIndexTestAPI 构造mock, 同时提供区块体和索引
func newIndexTestAPI(t *testing.T, cfg *types.Chain33Config, detail *types.BlockDetail,
	status *pt.ParacrossNodeStatus, index *types.HeightParaIndex, indexErr error) *mocks.QueueProtocolAPI {
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(cfg)
	api.On("GetBlockByHashes", mock.Anything).Return(
		&types.BlockDetails{Items: []*types.BlockDetail{detail}}, nil)
	req := mock.MatchedBy(func(r *types.ReqParaTxIndex) bool {
		return r.GetHeight() == status.MainBlockHeight && r.GetTitle() == status.Title &&
			bytes.Equal(r.GetHash(), status.MainBlockHash)
	})
	if indexErr != nil {
		api.On("GetParaTxIndex", req).Return(nil, indexErr)
	} else {
		api.On("GetParaTxIndex", req).Return(index, nil)
	}
	return api
}

// requireSameCrossTxs 断言索引路径和区块体路径得到相同的跨链交易序列
func requireSameCrossTxs(t *testing.T, indexTxs []*paraCrossTx, blockTxs []*types.Transaction) {
	require.Equal(t, len(blockTxs), len(indexTxs), "cross tx count not equal")
	for i := range blockTxs {
		item := indexTxs[i]
		if item.noAction {
			//索引标记为空操作的前提是非资产转移类型(资产类交易必须保留完整字节)
			require.False(t, isParaCrossAssetAction(item.ty),
				"tx %d skipped but ty %d needs execution", i, item.ty)
			continue
		}
		require.True(t, bytes.Equal(types.Encode(blockTxs[i]), types.Encode(item.tx)),
			"tx %d not byte equal", i)
	}
}

// TestParaTxIndexEquivalence 索引路径和区块体路径必须得到完全相同的(crossTxs, crossRst)
func TestParaTxIndexEquivalence(t *testing.T) {
	cfg := chain33TestMainCfg

	cases := []struct {
		name string
		txs  []*types.Transaction
		bits []uint
		// 位图是否应该置位, 没有跨链交易时位图必然为空
		wantBit bool
	}{
		{
			name: "with asset transfer",
			txs: []*types.Transaction{
				newIndexTestTxNonce(t, cfg, indexTestExec, 0, 1),
				newIndexTestTxNonce(t, cfg, indexTestExec, int32(pt.ParacrossActionAssetTransfer), 2),
				newIndexTestTxNonce(t, cfg, indexTestParaTx, 0, 3),
				newIndexTestTxNonce(t, cfg, indexTestExec, int32(pt.ParacrossActionCrossAssetTransfer), 4),
				newIndexTestTxNonce(t, cfg, indexTestExec, int32(pt.ParacrossActionAssetWithdraw), 5),
			},
			// 位图覆盖索引元素: 0=commit, 1=para tx, 2,3,4=资产转移
			bits:    []uint{0, 2, 3, 4},
			wantBit: true,
		},
		{
			name: "non-cross para tx between cross txs",
			txs: []*types.Transaction{
				newIndexTestTxNonce(t, cfg, indexTestExec, 0, 1),
				newIndexTestTxNonce(t, cfg, indexTestParaTx, 0, 2),
				newIndexTestTxNonce(t, cfg, indexTestExec, int32(pt.ParacrossActionAssetTransfer), 3),
				newIndexTestTxNonce(t, cfg, indexTestParaTx, 0, 4),
				newIndexTestTxNonce(t, cfg, indexTestExec, int32(pt.ParacrossActionCrossAssetTransfer), 5),
			},
			// 位图按base下标: base0和base4置位; 索引元素下标与base下标不同(i=1对应base2, i=2对应base4)
			bits:    []uint{0, 4},
			wantBit: true,
		},
		{
			name: "without asset transfer",
			txs: []*types.Transaction{
				newIndexTestTxNonce(t, cfg, indexTestExec, 0, 1),
				newIndexTestTxNonce(t, cfg, indexTestParaTx, 0, 2),
				newIndexTestTxNonce(t, cfg, indexTestExec, 0, 3),
			},
			bits:    []uint{0, 1, 2},
			wantBit: true,
		},
		{
			name: "without paracross tx",
			txs: []*types.Transaction{
				newIndexTestTxNonce(t, cfg, indexTestParaTx, 0, 1),
				newIndexTestTxNonce(t, cfg, indexTestParaTx, 0, 2),
			},
			bits: []uint{0, 1},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			detail := newIndexTestDetail(tc.txs...)
			status := newIndexTestStatus(cfg, detail, tc.bits...)

			// 区块体路径
			blockTxs, blockRst, err := getCrossTxsByRst(apiWithConfigOnly(cfg, detail), status)
			require.NoError(t, err)

			// 索引路径
			indexes, err := buildParaTxIndex(cfg, detail)
			require.NoError(t, err)
			index := findParaTxIndex(t, indexes, indexTestTitle)
			require.NotNil(t, index, "index should be built")
			require.Equal(t, status.MainBlockHash, index.GetHash())
			require.Equal(t, uint32(len(FilterTxsForPara(cfg, detail.FilterParaTxsByTitle(cfg, indexTestTitle)))),
				index.GetBaseHashCount())

			indexTxs, indexRst, done, err := getCrossTxsFromIndex(
				newIndexTestAPI(t, cfg, detail, status, index, nil), status, indexTestHeight)
			require.NoError(t, err)
			require.True(t, done)

			require.Equal(t, len(blockTxs), len(indexTxs))
			requireSameCrossTxs(t, indexTxs, blockTxs)
			// 位图逐字节相同
			require.True(t, bytes.Equal(blockRst, indexRst),
				"bitmap not equal, block %x index %x", blockRst, indexRst)
			// 位图确实有置位, 否则上面的比较没有意义
			require.Equal(t, tc.wantBit, new(big.Int).SetBytes(indexRst).Sign() > 0,
				"index bitmap %x", indexRst)
		})
	}
}

// apiWithConfigOnly 只提供区块体的mock, 用于构造区块体路径的期望结果
func apiWithConfigOnly(cfg *types.Chain33Config, detail *types.BlockDetail) *mocks.QueueProtocolAPI {
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(cfg)
	api.On("GetBlockByHashes", mock.Anything).Return(
		&types.BlockDetails{Items: []*types.BlockDetail{detail}}, nil)
	return api
}

func findParaTxIndex(t *testing.T, indexes []*types.HeightParaIndex, title string) *types.HeightParaIndex {
	for _, index := range indexes {
		if index.GetTitle() == title {
			return index
		}
	}
	return nil
}

// TestParaTxIndexFallback 索引不可用时必须回退到区块体路径, 且不能返回错误
func TestParaTxIndexFallback(t *testing.T) {
	cfg := chain33TestMainCfg
	txs := []*types.Transaction{
		newIndexTestTxNonce(t, cfg, indexTestExec, 0, 1),
		newIndexTestTxNonce(t, cfg, indexTestExec, int32(pt.ParacrossActionAssetTransfer), 2),
		newIndexTestTxNonce(t, cfg, indexTestParaTx, 0, 3),
	}
	detail := newIndexTestDetail(txs...)
	status := newIndexTestStatus(cfg, detail, 0, 2)

	indexes, err := buildParaTxIndex(cfg, detail)
	require.NoError(t, err)
	index := findParaTxIndex(t, indexes, indexTestTitle)
	require.NotNil(t, index)

	// 损坏的索引: 资产转移类交易没有保留完整字节
	brokenMissPayload := &types.HeightParaIndex{
		Height: index.GetHeight(), Title: index.GetTitle(), Hash: index.GetHash(),
		BaseHashCount: index.GetBaseHashCount(),
		Items: []*types.ParaTxIndexItem{
			{BaseIndex: 0, Ty: 0},
			{BaseIndex: 1, Ty: int32(pt.ParacrossActionAssetTransfer)},
		},
	}
	// 损坏的索引: baseIndex越界
	brokenIndex := &types.HeightParaIndex{
		Height: index.GetHeight(), Title: index.GetTitle(), Hash: index.GetHash(),
		BaseHashCount: 1,
		Items:         []*types.ParaTxIndexItem{{BaseIndex: 5, Ty: 0}},
	}

	cases := []struct {
		name  string
		index *types.HeightParaIndex
		err   error
	}{
		{name: "query failed", err: types.ErrNotFound},
		{name: "empty index", index: nil},
		{name: "block hash mismatch", index: &types.HeightParaIndex{
			Height: index.GetHeight(), Title: index.GetTitle(),
			Hash: []byte("other block hash"), BaseHashCount: index.GetBaseHashCount(),
			Items: index.GetItems()}},
		{name: "title mismatch", index: &types.HeightParaIndex{
			Height: index.GetHeight(), Title: "user.p.other.", Hash: index.GetHash(),
			BaseHashCount: index.GetBaseHashCount(), Items: index.GetItems()}},
		{name: "asset tx missing payload", index: brokenMissPayload},
		{name: "base index out of range", index: brokenIndex},
		{name: "duplicate base index", index: &types.HeightParaIndex{
			Height: index.GetHeight(), Title: index.GetTitle(), Hash: index.GetHash(),
			BaseHashCount: 2,
			Items: []*types.ParaTxIndexItem{
				{BaseIndex: 0, Ty: 0},
				{BaseIndex: 0, Ty: 0},
			}}},
		{name: "decreasing base index", index: &types.HeightParaIndex{
			Height: index.GetHeight(), Title: index.GetTitle(), Hash: index.GetHash(),
			BaseHashCount: 2,
			Items: []*types.ParaTxIndexItem{
				{BaseIndex: 1, Ty: 0},
				{BaseIndex: 0, Ty: 0},
			}}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newIndexTestAPI(t, cfg, detail, status, tc.index, tc.err)
			crossTxs, crossRst, done, err := getCrossTxsFromIndex(api, status, indexTestHeight)
			// 索引不可用不能向上抛错, 必须交给调用方回退
			require.NoError(t, err)
			require.False(t, done)
			require.Nil(t, crossTxs)
			require.Nil(t, crossRst)

			// 回退路径必须仍然得出和区块体路径一致的结果
			paraCrossTxs, expectRst, err := getCrossTxs(api, status)
			require.NoError(t, err)
			require.NotNil(t, paraCrossTxs)
			require.False(t, bytes.Equal(crossRst, expectRst))

			fallbackTxs, fallbackRst, err := getCrossTxsByRst(api, status)
			require.NoError(t, err)
			require.Equal(t, len(paraCrossTxs), len(fallbackTxs))
			require.True(t, bytes.Equal(expectRst, fallbackRst))
		})
	}
}

// TestBuildParaTxIndexSkipsUnsupportedBlocks 收据数量不匹配时不能建索引
func TestBuildParaTxIndexSkipsUnsupportedBlocks(t *testing.T) {
	cfg := chain33TestMainCfg
	detail := newIndexTestDetail(
		newIndexTestTx(t, cfg, indexTestExec, 0),
		newIndexTestTx(t, cfg, indexTestParaTx, 0),
	)
	// 收据缺失
	detail.Receipts = nil
	_, err := buildParaTxIndex(cfg, detail)
	require.Equal(t, types.ErrInvalidParam, err)

	// 区块内出现重复交易时放弃索引, 保证位图到交易的下标映射唯一
	dup := newIndexTestTxNonce(t, cfg, indexTestExec, 0, 1)
	dupDetail := newIndexTestDetail(dup.Clone(), dup.Clone())
	indexes, err := buildParaTxIndex(cfg, dupDetail)
	require.NoError(t, err)
	require.Nil(t, indexes)

	// 平行链节点不写主链索引
	paraCfg := types.NewChain33Config(testnode.DefaultConfig)
	require.True(t, paraCfg.IsPara())
	detail.Receipts = []*types.ReceiptData{{Ty: types.ExecOk}, {Ty: types.ExecOk}}
	paraIndexes, err := buildParaTxIndex(paraCfg, detail)
	require.NoError(t, err)
	require.Nil(t, paraIndexes)
}

// TestParaCrossActionTypeMatchesAssetFilter 索引保留交易字节的类型集合必须覆盖执行侧真正处理的类型
func TestParaCrossActionTypeMatchesAssetFilter(t *testing.T) {
	require.True(t, isParaCrossAssetAction(uint32(pt.ParacrossActionAssetTransfer)))
	require.True(t, isParaCrossAssetAction(uint32(pt.ParacrossActionAssetWithdraw)))
	require.True(t, isParaCrossAssetAction(uint32(pt.ParacrossActionCrossAssetTransfer)))
	require.True(t, isParaCrossAssetAction(uint32(pt.ParacrossActionCrossAssetTransfer)+1))
	require.False(t, isParaCrossAssetAction(uint32(pt.ParacrossActionNodeConfig)))
	require.False(t, isParaCrossAssetAction(uint32(pt.ParacrossActionNodeGroupApply)))
	require.False(t, isParaCrossAssetAction(uint32(pt.ParacrossActionSelfStageConfig)))
	require.False(t, isParaCrossAssetAction(0))
}

// TestGetCrossTxsFromIndexForkMismatch 锚定块高度与执行高度的title分叉态不一致时必须回退读区块体,
// 否则索引路径会跳过执行侧的title校验, 与区块体路径执行结果不一致
func TestGetCrossTxsFromIndexForkMismatch(t *testing.T) {
	cfg := newTitleForkTestCfg(100)
	cfg.SetDappFork(pt.ParaX, pt.ForkLoopCheckCommitTxDone, 0)
	const (
		title      = "user.p.super."
		prefixExec = "user.p.super.x.paracross"
	)
	buildIndex := func(height int64) (*types.BlockDetail, *types.HeightParaIndex) {
		detail := newIndexTestDetail(newIndexTestTxNonce(t, cfg, prefixExec, 0, 1))
		detail.Block.Height = height
		indexes, err := buildParaTxIndex(cfg, detail)
		require.NoError(t, err)
		index := findParaTxIndex(t, indexes, title)
		require.NotNil(t, index)
		return detail, index
	}
	newStatus := func(detail *types.BlockDetail) *pt.ParacrossNodeStatus {
		return &pt.ParacrossNodeStatus{
			Title:           title,
			Height:          1,
			MainBlockHeight: detail.Block.Height,
			MainBlockHash:   detail.Block.Hash(cfg),
			TxResult:        []byte(hex.EncodeToString(big.NewInt(1).Bytes())),
			CrossTxResult:   []byte("01"),
		}
	}

	detailPre, indexPre := buildIndex(10)
	statusPre := newStatus(detailPre)
	// 分叉前后一致: 正常使用索引
	_, _, done, err := getCrossTxsFromIndex(
		newIndexTestAPI(t, cfg, detailPre, statusPre, indexPre, nil), statusPre, 10)
	require.NoError(t, err)
	require.True(t, done)

	// 锚定块在分叉前, 执行高度在分叉后: 回退读区块体
	api := newIndexTestAPI(t, cfg, detailPre, statusPre, indexPre, nil)
	txs, rst, done, err := getCrossTxsFromIndex(api, statusPre, 200)
	require.NoError(t, err)
	require.False(t, done)
	require.Nil(t, txs)
	require.Nil(t, rst)

	detailPost, indexPost := buildIndex(200)
	statusPost := newStatus(detailPost)
	_, _, done, err = getCrossTxsFromIndex(
		newIndexTestAPI(t, cfg, detailPost, statusPost, indexPost, nil), statusPost, 200)
	require.NoError(t, err)
	require.True(t, done)

	// 回退到区块体路径后, execCrossTxs按执行高度做title校验并返回ErrInvalidTitle
	blockApi := apiWithConfigOnly(cfg, detailPre)
	blockTxs, blockRst, err := getCrossTxsByRst(blockApi, statusPre)
	require.NoError(t, err)
	require.Len(t, blockTxs, 1)
	exec, _, err := newTitleOnlyExec(cfg)
	require.NoError(t, err)
	exec.SetEnv(200, 0, 0)
	a := &action{exec: exec, api: blockApi}
	receipt, err := a.execCrossTxs(title, statusPre.Height, newParaCrossTxs(blockTxs), blockRst)
	require.Nil(t, receipt)
	require.Equal(t, pt.ErrInvalidTitle, errors.Cause(err))
}

// TestBuildParaTxIndexFiltersExactTitle 分叉后builder必须过滤掉仅前缀匹配title的跨链交易,
// 保证索引和区块体路径保留的跨链交易一致
func TestBuildParaTxIndexFiltersExactTitle(t *testing.T) {
	cfg := newTitleForkTestCfg(100)
	cfg.SetDappFork(pt.ParaX, pt.ForkLoopCheckCommitTxDone, 0)
	const (
		title          = "user.p.super."
		exactExec      = "user.p.super.paracross"
		prefixOnlyExec = "user.p.super.x.paracross"
	)
	detail := newIndexTestDetail(
		newIndexTestTxNonce(t, cfg, exactExec, 0, 1),
		newIndexTestTxNonce(t, cfg, prefixOnlyExec, 0, 2),
	)
	detail.Block.Height = 200

	indexes, err := buildParaTxIndex(cfg, detail)
	require.NoError(t, err)
	index := findParaTxIndex(t, indexes, title)
	require.NotNil(t, index)
	require.Len(t, index.GetItems(), 1)

	// 与区块体路径一致
	status := &pt.ParacrossNodeStatus{
		Title:           title,
		Height:          1,
		MainBlockHeight: 200,
		MainBlockHash:   detail.Block.Hash(cfg),
		TxResult:        []byte(hex.EncodeToString(big.NewInt(1).Bytes())),
		CrossTxResult:   []byte("01"),
	}
	blockTxs, _, err := getCrossTxsByRst(apiWithConfigOnly(cfg, detail), status)
	require.NoError(t, err)
	require.Len(t, blockTxs, 1)
	require.Equal(t, exactExec, string(blockTxs[0].Execer))
}

// TestBuildParaTxIndexForkGate 分叉前的区块不写无用索引, 到达ForkLoopCheckCommitTxDone后照常构建
func TestBuildParaTxIndexForkGate(t *testing.T) {
	const forkHeight = int64(200)
	newCfg := func() *types.Chain33Config {
		cfg := types.NewChain33Config(strings.Replace(types.GetDefaultCfgstring(), "Title=\"local\"", "Title=\"test\"", 1))
		cfg.SetDappFork(pt.ParaX, pt.ForkLoopCheckCommitTxDone, forkHeight)
		return cfg
	}
	cfg := newCfg()
	preDetail := newIndexTestDetail(newIndexTestTx(t, cfg, indexTestExec, int32(pt.ParacrossActionAssetTransfer)))
	preDetail.Block.Height = forkHeight - 1
	indexes, err := buildParaTxIndex(cfg, preDetail)
	require.NoError(t, err)
	require.Nil(t, indexes)

	forkDetail := newIndexTestDetail(newIndexTestTx(t, cfg, indexTestExec, int32(pt.ParacrossActionAssetTransfer)))
	forkDetail.Block.Height = forkHeight
	indexes, err = buildParaTxIndex(cfg, forkDetail)
	require.NoError(t, err)
	require.NotNil(t, findParaTxIndex(t, indexes, indexTestTitle))
}

// TestGetCrossTxsFromIndexPreFork 锚定块高度在ForkLoopCheckCommitTxDone之前时索引路径不可用, 返回done=false;
// 分叉前走getCrossTxs的旧分支(按commit携带的CrossTxHashs从区块体取交易), 与分叉后按位图重建的路径不同
func TestGetCrossTxsFromIndexPreFork(t *testing.T) {
	cfg := newTitleForkTestCfg(0)
	cfg.SetDappFork(pt.ParaX, pt.ForkLoopCheckCommitTxDone, 200)
	detail := newIndexTestDetail(newIndexTestTx(t, cfg, indexTestExec, 0))
	detail.Block.Height = 100
	status := newIndexTestStatus(cfg, detail, 0)
	require.False(t, pt.IsParaForkHeight(cfg, status.MainBlockHeight, pt.ForkLoopCheckCommitTxDone))

	// 构造一个与该区块匹配的有效索引: 去掉守卫时索引路径会直接返回done=true, 用例必须失败
	index := &types.HeightParaIndex{
		Height: detail.Block.Height, Title: indexTestTitle, Hash: detail.Block.Hash(cfg),
		BaseHashCount: 1, Items: []*types.ParaTxIndexItem{{BaseIndex: 0, Ty: 0}},
	}
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(cfg)
	api.On("GetParaTxIndex", mock.Anything).Run(func(mock.Arguments) {
		t.Error("pre-fork block must not query para tx index")
	}).Return(index, nil)

	crossTxs, crossRst, done, err := getCrossTxsFromIndex(api, status, status.MainBlockHeight)
	require.NoError(t, err)
	require.False(t, done)
	require.Nil(t, crossTxs)
	require.Nil(t, crossRst)
	api.AssertNotCalled(t, "GetParaTxIndex", mock.Anything)
}

// newIndexTestCfgWithHeightList 构造带 ignore/hit 高度列表的主链配置
func newIndexTestCfgWithHeightList(t *testing.T, list ...string) *types.Chain33Config {
	t.Helper()
	cfgStr := strings.Replace(types.GetDefaultCfgstring(), "Title=\"local\"", "Title=\"test\"", 1) +
		"\n[exec.sub.paracross]\nparaCrossAssetTxHeightList = [\"" + strings.Join(list, "\", \"") + "\"]\n"
	return types.NewChain33Config(cfgStr)
}

// TestGetCrossTxsFromIndexNeedCrossTxFalse needCrossTx=false时必须返回done=true且不查询索引
func TestGetCrossTxsFromIndexNeedCrossTxFalse(t *testing.T) {
	cfgIgnore := newIndexTestCfgWithHeightList(t, "test.ignore.1-10")
	cases := []struct {
		name string
		cfg  *types.Chain33Config
		// 返回status的构造函数, 依赖detail计算区块hash
		makeStatus func(detail *types.BlockDetail) *pt.ParacrossNodeStatus
	}{
		{
			name: "legacy bitmap version without cross tx",
			cfg:  chain33TestMainCfg,
			makeStatus: func(detail *types.BlockDetail) *pt.ParacrossNodeStatus {
				status := newIndexTestStatus(chain33TestMainCfg, detail, 0)
				// 长度等于ParaCrossStatusBitMapVerLen(4): 新版本且没有跨链交易
				status.CrossTxResult = []byte("v1.0")
				return status
			},
		},
		{
			name: "ignore height list hit",
			cfg:  cfgIgnore,
			makeStatus: func(detail *types.BlockDetail) *pt.ParacrossNodeStatus {
				return newIndexTestStatus(cfgIgnore, detail, 0)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			detail := newIndexTestDetail(newIndexTestTx(t, tc.cfg, indexTestExec, 0))
			status := tc.makeStatus(detail)
			api := &mocks.QueueProtocolAPI{}
			api.On("GetConfig").Return(tc.cfg)
			api.On("GetParaTxIndex", mock.Anything).Run(func(mock.Arguments) {
				t.Error("needCrossTx=false must not query para tx index")
			}).Return(&types.HeightParaIndex{}, nil)

			crossTxs, crossRst, done, err := getCrossTxsFromIndex(api, status, detail.Block.Height)
			require.NoError(t, err)
			require.True(t, done)
			require.Nil(t, crossTxs)
			require.Nil(t, crossRst)
			api.AssertNotCalled(t, "GetParaTxIndex", mock.Anything)
		})
	}
}

func newProcCrossTxsAction(t *testing.T, cfg *types.Chain33Config, api *mocks.QueueProtocolAPI, height int64) *action {
	t.Helper()
	exec, _, err := newTitleOnlyExec(cfg)
	require.NoError(t, err)
	exec.SetEnv(height, 0, 0)
	return &action{exec: exec, api: api}
}

// newProcCrossTxsAPI 构造procCrossTxs用的mock, blockReadErr非空时读区块体必定失败(用于断言走索引)
func newProcCrossTxsAPI(t *testing.T, cfg *types.Chain33Config, detail *types.BlockDetail,
	index *types.HeightParaIndex, indexErr error, blockReadErr error) *mocks.QueueProtocolAPI {
	t.Helper()
	api := &mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(cfg)
	if indexErr != nil {
		api.On("GetParaTxIndex", mock.Anything).Return(nil, indexErr)
	} else {
		api.On("GetParaTxIndex", mock.Anything).Return(index, nil)
	}
	if blockReadErr != nil {
		api.On("GetBlockByHashes", mock.Anything).Return(nil, blockReadErr)
	} else {
		api.On("GetBlockByHashes", mock.Anything).Return(
			&types.BlockDetails{Items: []*types.BlockDetail{detail}}, nil)
	}
	return api
}

// TestProcCrossTxsUsesIndex 索引有效时procCrossTxs走索引路径, 不读区块体
func TestProcCrossTxsUsesIndex(t *testing.T) {
	prev := enableParacrossTransfer
	enableParacrossTransfer = true
	defer func() { enableParacrossTransfer = prev }()

	cfg := chain33TestMainCfg
	detail := newIndexTestDetail(newIndexTestTx(t, cfg, indexTestExec, 0))
	status := newIndexTestStatus(cfg, detail, 0)
	indexes, err := buildParaTxIndex(cfg, detail)
	require.NoError(t, err)
	index := findParaTxIndex(t, indexes, indexTestTitle)
	require.NotNil(t, index)

	api := newProcCrossTxsAPI(t, cfg, detail, index, nil, errors.New("index path must not read block body"))
	a := newProcCrossTxsAction(t, cfg, api, status.MainBlockHeight)
	receipt, err := a.procCrossTxs(status)
	require.NoError(t, err)
	require.NotNil(t, receipt)
	api.AssertNotCalled(t, "GetBlockByHashes", mock.Anything)
}

// TestProcCrossTxsFallbackToBlockBody 索引缺失或查询失败时procCrossTxs回退读区块体
func TestProcCrossTxsFallbackToBlockBody(t *testing.T) {
	prev := enableParacrossTransfer
	enableParacrossTransfer = true
	defer func() { enableParacrossTransfer = prev }()

	cfg := chain33TestMainCfg
	detail := newIndexTestDetail(newIndexTestTx(t, cfg, indexTestExec, 0))
	status := newIndexTestStatus(cfg, detail, 0)
	indexes, err := buildParaTxIndex(cfg, detail)
	require.NoError(t, err)
	validIndex := findParaTxIndex(t, indexes, indexTestTitle)
	require.NotNil(t, validIndex)

	cases := []struct {
		name     string
		index    *types.HeightParaIndex
		indexErr error
	}{
		{name: "index query failed", indexErr: types.ErrNotFound},
		{name: "empty index", index: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newProcCrossTxsAPI(t, cfg, detail, tc.index, tc.indexErr, nil)
			a := newProcCrossTxsAction(t, cfg, api, status.MainBlockHeight)
			receipt, err := a.procCrossTxs(status)
			require.NoError(t, err)
			require.NotNil(t, receipt)
			api.AssertCalled(t, "GetBlockByHashes", mock.Anything)
		})
	}
}

// newIndexTestGroup 把txs组成交易组, 组内交易共享组头hash与组大小
func newIndexTestGroup(txs ...*types.Transaction) []*types.Transaction {
	if len(txs) < 2 {
		panic("tx group needs at least two txs")
	}
	for _, tx := range txs {
		tx.GroupCount = int32(len(txs))
	}
	header := txs[0].Hash()
	for _, tx := range txs {
		tx.Header = header
	}
	return txs
}

// TestBucketParaTxsMatchesChain33 单次遍历分桶的结果必须与chain33的FilterParaTxsByTitle逐个title完全一致
func TestBucketParaTxsMatchesChain33(t *testing.T) {
	cfg := chain33TestMainCfg
	const (
		titleTest       = "user.p.test."
		titleSuper      = "user.p.super."
		execSuperX      = "user.p.super.x.paracross"
		execSuperXCoins = "user.p.super.x.coins"
		execSuper       = "user.p.super.paracross"
		execTest        = "user.p.test.paracross"
		execTestCoins   = "user.p.test.coins"
	)
	txMain := newIndexTestTxNonce(t, cfg, "coins", 0, 1)
	txTest1 := newIndexTestTxNonce(t, cfg, execTest, 0, 2)
	txTestCoins := newIndexTestTxNonce(t, cfg, execTestCoins, 0, 3)
	txSuper := newIndexTestTxNonce(t, cfg, execSuper, 0, 4)
	txSuperX := newIndexTestTxNonce(t, cfg, execSuperX, 0, 5)
	txSuperXCoins := newIndexTestTxNonce(t, cfg, execSuperXCoins, 0, 6)
	// 组1: 组头是主链交易, 组内含test title交易
	group1 := newIndexTestGroup(
		newIndexTestTxNonce(t, cfg, "coins", 0, 7),
		newIndexTestTxNonce(t, cfg, execTest, 0, 8),
	)
	// 组2: 组内跨title(super与super.x), 第一个匹配的成员在组中间
	group2 := newIndexTestGroup(
		newIndexTestTxNonce(t, cfg, "coins", 0, 9),
		newIndexTestTxNonce(t, cfg, execSuperXCoins, 0, 10),
		newIndexTestTxNonce(t, cfg, execSuper, 0, 11),
	)
	// 组3: 组内多笔交易匹配同一title, 只能纳入一次
	group3 := newIndexTestGroup(
		newIndexTestTxNonce(t, cfg, execTest, 0, 12),
		newIndexTestTxNonce(t, cfg, execTestCoins, 0, 13),
		newIndexTestTxNonce(t, cfg, execTest, 0, 14),
	)
	txs := []*types.Transaction{txMain, txTest1, txSuper, txSuperX}
	txs = append(txs, group1...)
	txs = append(txs, txTestCoins)
	txs = append(txs, group2...)
	txs = append(txs, txSuperXCoins)
	txs = append(txs, group3...)
	txs = append(txs, txMain.Clone())

	detail := newIndexTestDetail(txs...)
	buckets := bucketParaTxsByTitle(cfg, detail)
	require.Len(t, buckets, 2)
	bucketByTitle := make(map[string]*types.ParaTxDetail, len(buckets))
	for _, bucket := range buckets {
		bucketByTitle[bucket.title] = bucket.detail
	}
	for _, title := range []string{titleTest, titleSuper} {
		expect := detail.FilterParaTxsByTitle(cfg, title)
		got, ok := bucketByTitle[title]
		require.True(t, ok, "missing title %s", title)
		require.Equal(t, expect.GetHeader().GetHash(), got.GetHeader().GetHash())
		require.Equal(t, len(expect.TxDetails), len(got.TxDetails), "title %s tx detail count", title)
		for i := range expect.TxDetails {
			require.Equal(t, expect.TxDetails[i].GetIndex(), got.TxDetails[i].GetIndex(), "title %s index %d", title, i)
			require.True(t, bytes.Equal(expect.TxDetails[i].Tx.Hash(), got.TxDetails[i].Tx.Hash()),
				"title %s tx hash %d", title, i)
			require.Equal(t, expect.TxDetails[i].GetReceipt().GetTy(), got.TxDetails[i].GetReceipt().GetTy())
		}
	}
}

// newManyTitlesDetail 构造txCount个不同title的区块, 每个title下一笔commit交易
func newManyTitlesDetail(tb testing.TB, cfg *types.Chain33Config, txCount int) *types.BlockDetail {
	txs := make([]*types.Transaction, 0, txCount)
	for i := 0; i < txCount; i++ {
		execer := fmt.Sprintf("user.p.t%d.paracross", i)
		txs = append(txs, newIndexTestTxNonce(tb, cfg, execer, 0, int64(i+1)))
	}
	return newIndexTestDetail(txs...)
}

// TestBucketParaTxsStressManyTitles 多个不同title时每个title各建一条索引
func TestBucketParaTxsStressManyTitles(t *testing.T) {
	cfg := chain33TestMainCfg
	const txCount = 2000
	detail := newManyTitlesDetail(t, cfg, txCount)

	indexes, err := buildParaTxIndex(cfg, detail)
	require.NoError(t, err)
	require.Len(t, indexes, txCount)
	for _, index := range indexes {
		require.Equal(t, uint32(1), index.GetBaseHashCount())
		require.Len(t, index.GetItems(), 1)
	}
}

// BenchmarkBuildParaTxIndexManyTitles 多个不同title时buildParaTxIndex的耗时
func BenchmarkBuildParaTxIndexManyTitles(b *testing.B) {
	cfg := chain33TestMainCfg
	const txCount = 2000
	detail := newManyTitlesDetail(b, cfg, txCount)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := buildParaTxIndex(cfg, detail)
		if err != nil {
			b.Fatal(err)
		}
	}
}
