// Copyright Fuzamei Corp. 2018 All Rights Reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package executor

import (
	"bytes"
	"math/big"

	"github.com/33cn/chain33/client"
	"github.com/33cn/chain33/common"
	"github.com/33cn/chain33/types"
	pt "github.com/33cn/plugin/plugin/dapp/paracross/types"
)

func init() {
	types.RegParaTxIndexBuilder(buildParaTxIndex)
}

// paraCrossTx 一笔平行链跨链交易
// noAction为true时tx为nil, 表示区块索引已经确认该交易的跨链执行动作是空操作,
// 执行方不需要交易内容就可以跳过
type paraCrossTx struct {
	ty       uint32
	tx       *types.Transaction
	noAction bool
}

// isParaCrossAssetAction 是否为跨链资产转移类action
// 只有这几类会被execCrossTxNew/rollbackCrossTxNew真正处理, 和FilterParaCrossAssetTxHashes保持一致
func isParaCrossAssetAction(ty uint32) bool {
	return ty == uint32(pt.ParacrossActionAssetTransfer) ||
		ty == uint32(pt.ParacrossActionAssetWithdraw) ||
		ty >= uint32(pt.ParacrossActionCrossAssetTransfer)
}

// newParaCrossTxs 把完整的平行链跨链交易转换成统一的结构
// 交易的执行动作未知, 因此不能标记为noAction, 保持原有的执行路径
func newParaCrossTxs(txs []*types.Transaction) []*paraCrossTx {
	if len(txs) == 0 {
		return nil
	}
	crossTxs := make([]*paraCrossTx, 0, len(txs))
	for _, tx := range txs {
		crossTxs = append(crossTxs, &paraCrossTx{tx: tx})
	}
	return crossTxs
}

// buildParaTxIndex 构建区块的平行链跨链交易索引, 注册到types.RegParaTxIndexBuilder
// 该函数在区块保存时调用, 只能使用区块自身的交易和收据, 不能再读取别的区块
// 返回错误时不写索引, 跨链执行会回退到读取区块体
func buildParaTxIndex(cfg *types.Chain33Config, detail *types.BlockDetail) ([]*types.HeightParaIndex, error) {
	if cfg.IsPara() || detail == nil || detail.Block == nil {
		return nil, nil
	}
	//分叉前跨链执行不走索引路径, 不写无用索引, 与getCrossTxsFromIndex的守卫对齐
	if !pt.IsParaForkHeight(cfg, detail.Block.Height, pt.ForkLoopCheckCommitTxDone) {
		return nil, nil
	}
	//收据缺失时无法复现FilterTxsForPara, 放弃建索引
	if len(detail.Receipts) != len(detail.Block.Txs) {
		return nil, types.ErrInvalidParam
	}
	buckets := bucketParaTxsByTitle(cfg, detail)
	var indexes []*types.HeightParaIndex
	for _, bucket := range buckets {
		index, ok := buildTitleParaTxIndex(cfg, detail, bucket.title, bucket.detail)
		if ok {
			indexes = append(indexes, index)
		}
	}
	return indexes, nil
}

// paraTxTitles 收集区块中出现过的平行链title, 和saveParaTxTable使用的title一致
func paraTxTitles(txs []*types.Transaction) []string {
	var titles []string
	seen := make(map[string]bool)
	for _, tx := range txs {
		title, ok := types.GetParaExecTitleName(string(tx.Execer))
		if !ok || seen[title] {
			continue
		}
		seen[title] = true
		titles = append(titles, title)
	}
	return titles
}

// titleParaTxBucket 单个title的平行链交易集合
type titleParaTxBucket struct {
	title  string
	detail *types.ParaTxDetail
}

// bucketParaTxsByTitle 单次遍历区块, 按title分桶收集平行链交易
// 结果与逐个title调用FilterParaTxsByTitle完全一致: 交易组内任一交易的execer匹配title时,
// 整组交易都会被纳入该title, 组内后续匹配的交易不再重复纳入
func bucketParaTxsByTitle(cfg *types.Chain33Config, detail *types.BlockDetail) []*titleParaTxBucket {
	titles := paraTxTitles(detail.Block.Txs)
	if len(titles) == 0 {
		return nil
	}
	header := detail.Block.GetHeader(cfg)
	titleIndex := make(map[string]int, len(titles))
	buckets := make([]*titleParaTxBucket, len(titles))
	for i, title := range titles {
		titleIndex[title] = i
		buckets[i] = &titleParaTxBucket{
			title:  title,
			detail: &types.ParaTxDetail{Header: header},
		}
	}
	//nextIndex[i]为title buckets[i]下一条待处理交易的下标, 交易组被纳入后跳过组内其余交易
	nextIndex := make([]int, len(titles))
	txs := detail.Block.Txs
	paraKeyLen := len(types.ParaKey)
	for i, tx := range txs {
		exec := string(tx.Execer)
		if !types.IsParaExecName(exec) {
			continue
		}
		for pos := paraKeyLen; pos < len(exec); pos++ {
			if exec[pos] != '.' {
				continue
			}
			idx, ok := titleIndex[exec[:pos+1]]
			if !ok {
				continue
			}
			bucket := buckets[idx]
			if i < nextIndex[idx] {
				continue
			}
			if tx.GroupCount >= 2 {
				txDetails, endIdx := filterParaTxGroupDetails(detail, tx, i)
				bucket.detail.TxDetails = append(bucket.detail.TxDetails, txDetails...)
				nextIndex[idx] = endIdx
				continue
			}
			bucket.detail.TxDetails = append(bucket.detail.TxDetails, &types.TxDetail{
				Tx:      tx,
				Receipt: detail.Receipts[i],
				Index:   uint32(i),
			})
			nextIndex[idx] = i + 1
		}
	}
	return buckets
}

// filterParaTxGroupDetails 获取平行链交易所在交易组的全部交易
// 正常区块的结果与chain33的filterParaTxGroup一致; 畸形区块的GroupCount超出剩余交易时做截断, 避免越界
func filterParaTxGroupDetails(detail *types.BlockDetail, tx *types.Transaction, index int) ([]*types.TxDetail, int) {
	var headIdx int
	txs := detail.Block.Txs
	for i := index; i >= 0; i-- {
		if bytes.Equal(tx.Header, txs[i].Hash()) {
			headIdx = i
			break
		}
	}
	endIdx := headIdx + int(tx.GroupCount)
	if endIdx > len(txs) {
		endIdx = len(txs)
	}
	txDetails := make([]*types.TxDetail, 0, endIdx-headIdx)
	for i := headIdx; i < endIdx; i++ {
		txDetails = append(txDetails, &types.TxDetail{
			Tx:      txs[i],
			Receipt: detail.Receipts[i],
			Index:   uint32(i),
		})
	}
	return txDetails, endIdx
}

// buildTitleParaTxIndex 构建单个title的索引
// 返回false时该title不写索引, 跨链执行会回退到读取区块体
func buildTitleParaTxIndex(cfg *types.Chain33Config, detail *types.BlockDetail, title string, paraTxDetail *types.ParaTxDetail) (*types.HeightParaIndex, bool) {
	//过滤必须和getCrossTxsByRst完全一致, 否则索引和区块体两条路径的结果会不同
	paraTxs := FilterTxsForPara(cfg, paraTxDetail)
	baseIndexes := make(map[string]uint32, len(paraTxs))
	for i, tx := range paraTxs {
		hash := string(tx.Hash())
		if _, exist := baseIndexes[hash]; exist {
			//区块内出现重复交易时, 位图到交易的下标映射不再唯一, 放弃该区块的索引
			clog.Error("buildTitleParaTxIndex duplicate para tx", "height", detail.Block.Height, "title", title,
				"txhash", common.ToHex(tx.Hash()))
			return nil, false
		}
		baseIndexes[hash] = uint32(i)
	}

	index := &types.HeightParaIndex{
		Height:        detail.Block.Height,
		Title:         title,
		Hash:          detail.Block.Hash(cfg),
		BaseHashCount: uint32(len(paraTxs)),
	}
	//分叉后仅保留execer精确对应title的跨链交易, 与区块体路径保持完全一致
	for _, tx := range filterCrossTxsByExactTitle(cfg, detail.Block.Height, title, FilterParaCrossTxs(paraTxs)) {
		baseIndex, exist := baseIndexes[string(tx.Hash())]
		if !exist {
			return nil, false
		}
		item := &types.ParaTxIndexItem{BaseIndex: baseIndex}
		ty, err := paraCrossActionType(tx)
		if err != nil {
			//类型未知时保留完整交易, 执行方会复现同样的解码失败
			clog.Error("buildTitleParaTxIndex decode action", "height", detail.Block.Height, "title", title,
				"txhash", common.ToHex(tx.Hash()), "err", err.Error())
			item.Tx = types.Encode(tx)
		} else {
			item.Ty = int32(ty)
			if isParaCrossAssetAction(ty) {
				item.Tx = types.Encode(tx)
			}
		}
		index.Items = append(index.Items, item)
	}
	return index, true
}

// paraCrossActionType 获取平行链跨链交易的action类型
func paraCrossActionType(tx *types.Transaction) (uint32, error) {
	var payload pt.ParacrossAction
	if err := types.Decode(tx.Payload, &payload); err != nil {
		return 0, err
	}
	return uint32(payload.Ty), nil
}

// getCrossTxsFromIndex 用区块索引重建跨链交易和位图
// done为true时结果可以直接使用, 为false时调用方需要回退到读取区块体
// 索引缺失、不可用以及区块里没有跨链交易都通过done和空结果表达, 不返回错误
func getCrossTxsFromIndex(api client.QueueProtocolAPI, status *pt.ParacrossNodeStatus, execMainHeight int64) ([]*paraCrossTx, []byte, bool, error) {
	cfg := api.GetConfig()
	//只有分叉之后的路径才使用索引, 之前的老路径直接读区块体
	if !pt.IsParaForkHeight(cfg, status.MainBlockHeight, pt.ForkLoopCheckCommitTxDone) {
		return nil, nil, false, nil
	}
	//索引构建按锚定块高度做title过滤, 执行侧按执行高度做title校验;
	//两处分叉态不一致时索引结果和执行结果可能不同, 回退读区块体以保持与执行侧一致
	if cfg.IsDappFork(status.MainBlockHeight, pt.ParaX, pt.ForkParaTitleExecMatch) !=
		cfg.IsDappFork(execMainHeight, pt.ParaX, pt.ForkParaTitleExecMatch) {
		return nil, nil, false, nil
	}

	rst, needCrossTx, err := getCrossTxRst(api, status)
	if err != nil {
		return nil, nil, false, err
	}
	if !needCrossTx {
		return nil, nil, true, nil
	}

	index, err := api.GetParaTxIndex(&types.ReqParaTxIndex{
		Height: status.MainBlockHeight,
		Title:  status.Title,
		Hash:   status.MainBlockHash,
	})
	if err != nil || index == nil {
		return nil, nil, false, nil
	}
	//索引必须来自commit指向的那个区块
	if !bytes.Equal(index.GetHash(), status.MainBlockHash) || index.GetTitle() != status.Title {
		clog.Error("getCrossTxsFromIndex index not match commit", "mainHeight", status.MainBlockHeight,
			"indexHash", common.ToHex(index.GetHash()), "mainHash", common.ToHex(status.MainBlockHash),
			"indexTitle", index.GetTitle(), "title", status.Title)
		return nil, nil, false, nil
	}

	bitmap := big.NewInt(0).SetBytes(rst)
	crossRst := big.NewInt(0)
	var crossTxs []*paraCrossTx
	lastBaseIndex := int64(-1)
	for i, item := range index.GetItems() {
		//BaseIndex严格递增: 重复或逆序说明索引已损坏, 回退读区块体
		if int64(item.GetBaseIndex()) <= lastBaseIndex {
			clog.Error("getCrossTxsFromIndex base index not increasing", "index", i,
				"baseIndex", item.GetBaseIndex(), "lastBaseIndex", lastBaseIndex)
			return nil, nil, false, nil
		}
		lastBaseIndex = int64(item.GetBaseIndex())
		if item.GetBaseIndex() >= index.GetBaseHashCount() {
			clog.Error("getCrossTxsFromIndex base index out of range", "index", i,
				"baseIndex", item.GetBaseIndex(), "baseHashCount", index.GetBaseHashCount())
			return nil, nil, false, nil
		}
		crossTx := &paraCrossTx{ty: uint32(item.GetTy())}
		if len(item.GetTx()) > 0 {
			var tx types.Transaction
			if err := types.Decode(item.GetTx(), &tx); err != nil {
				clog.Error("getCrossTxsFromIndex decode tx", "index", i, "err", err.Error())
				return nil, nil, false, nil
			}
			crossTx.tx = &tx
		} else if isParaCrossAssetAction(crossTx.ty) {
			//资产转移类交易必须有完整字节, 否则索引已损坏
			clog.Error("getCrossTxsFromIndex asset tx missing payload", "index", i, "ty", crossTx.ty)
			return nil, nil, false, nil
		} else {
			crossTx.noAction = true
		}
		if bitmap.Bit(int(item.GetBaseIndex())) == 1 {
			crossRst.SetBit(crossRst, i, 1)
		}
		crossTxs = append(crossTxs, crossTx)
	}
	return crossTxs, crossRst.Bytes(), true, nil
}
