package executor

import (
	"encoding/json"

	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rgbxtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

// Query_GetBtcLastHeader returns the canonical tip header as stored at btc-lastheader
// (the relay-submitted full header). Its Confirmations field is the informational value
// supplied at submission time and may differ from the per-height query's tip-derived
// Confirmations (height == tip -> 1); consensus/relay callers use Height/Hash, never the
// tip's Confirmations.
func (l *lightclient) Query_GetBtcLastHeader(req *types.ReqNil) (types.Message, error) {

	header, err := getBtcLastHeader(l.GetStateDB())
	return header, err
}

// Query_GetBtcHeader 按高度返回 canonical 链上的 BTC 头。
//
// 直接读共识 StateDB 的逐高度头表（紧凑编码，见 getBtcHeaderFromState），不读 LocalDB：
// 返回内容由共识状态决定，且高度高于 canonical tip 的 reorg 残留头按 ErrNotFound 处理。
// 字段合同：原始头字段由紧凑编码重建；Confirmations 由 canonical tip 高度推导（tip 为 1）；
// NextHash 由相邻的 height+1 头推导（存在且 prevHash 衔接时）。注意 btc-lastheader 仍保存
// 提交时的完整头（其 Confirmations 是提交期值），与这里按 tip 推导的语义不同，见
// Query_GetBtcLastHeader 的说明。
func (l *lightclient) Query_GetBtcHeader(req *ltypes.ReqGetBtcHeader) (types.Message, error) {
	return l.getBtcHeaderForQuery(req.GetHeight())
}

// getBtcHeaderForQuery 读 canonical 头并补齐依赖相邻头的派生字段 NextHash。
func (l *lightclient) getBtcHeaderForQuery(height uint64) (*ltypes.BtcHeader, error) {
	sdb := l.GetStateDB()
	header, err := getBtcHeaderFromState(sdb, height)
	if err != nil {
		return nil, err
	}
	tip, err := getBtcLastHeader(sdb)
	if err != nil {
		return nil, err
	}
	if tip.GetHash() != "" && height < tip.GetHeight() {
		if next, nerr := getBtcHeaderFromState(sdb, height+1); nerr == nil && next.GetPreviousHash() == header.GetHash() {
			header.NextHash = next.GetHash()
		}
	}
	return header, nil
}

// Query_GetBtcHeaderByHash 按 hash 返回 canonical 链上的 BTC 头（先经 LocalDB 的
// hash → height 查询索引，再读共识 StateDB 的头并校验 hash 一致）。
//
// 允许旧分支的 hash 索引在 reorg 后残留：取到 height 后从 StateDB 读 canonical 头，
// 若 hash 不一致（或高度高于当前 tip / 该高度缺失）返回 ErrNotFound；若后续切回旧分支，
// 同一个索引仍能命中。LocalDB 缺失或未绑定同样返回 ErrNotFound（fail-closed）。
func (l *lightclient) Query_GetBtcHeaderByHash(req *types.ReqString) (types.Message, error) {
	hash := req.GetData()
	ldb := l.GetLocalDB()
	if ldb == nil {
		return nil, types.ErrNotFound
	}
	storedHeight, err := getBtcHeight(ldb, hash)
	if err != nil {
		return nil, err
	}
	if storedHeight.GetData() < 0 {
		return nil, types.ErrNotFound
	}
	header, err := l.getBtcHeaderForQuery(uint64(storedHeight.GetData()))
	if err != nil {
		return nil, err
	}
	if header.GetHash() != hash {
		elog.Debug("Query_GetBtcHeaderByHash stale hash index", "hash", hash,
			"height", storedHeight.GetData(), "canonicalHash", header.GetHash())
		return nil, types.ErrNotFound
	}
	return header, nil
}

func (l *lightclient) Query_GetBtcNetName(req *types.ReqNil) (types.Message, error) {
	return &types.ReplyString{Data: lightCfg.BtcNetName}, nil
}

// Query_GetBtcCheckpoint 返回本网络最高的有效锚点（= bootstrap 的信任根），复用 ltypes.BtcHeader，
// 不新增 proto。
//
// 用途（L2）：中继在链上头链还是空（tip==0）时用它断言"本地推出的起点 == 本查询给出的锚点高度 + 1"。
// 起点由中继从它生效的 checkpoint 表（chaincfg 内置 + [exec.sub.lightclient] 的
// btcCheckpointHeight/hash）推出（neutrino 的 btcHeaderStartHeight）；起点与锚点不配套的话，
// bootstrap 的每个批都会被执行器以 ErrBtcHeaderNoAnchor 拒收（见 checkBootstrapAnchor），而中继自己
// 不会退（同一个批重发多少次都一样）—— 中继启动期就把它变成一条显式的 ERROR，而不是让人从运行期的
// 报错里反推。两边对不上说明两边 checkpoint 集不同源：各节点 [exec.sub.lightclient] 的
// btcCheckpointHeight/hash 不一致、两边 build 的 btcd 版本不同，或本执行器启用了 extraBtcCheckpoints。
//
// 本网络没有锚点（regtest/testnet4/signet/simnet）时返回高度 0 的空头：调用方据此跳过断言，
// 不做硬依赖。
func (l *lightclient) Query_GetBtcCheckpoint(req *types.ReqNil) (types.Message, error) {
	params := ltypes.GetBtcChainParams(lightCfg.BtcNetName)
	height, hash, ok := highestCheckpoint(btcCheckpointTable[params.Net])
	if !ok {
		return &ltypes.BtcHeader{}, nil
	}
	return &ltypes.BtcHeader{Height: height, Hash: hash}, nil
}

// rgbxMinBtcConfirmationsDefault 链上最小确认数（B8）的默认值：与 rgbx 执行器
// （plugin/dapp/rgbx/executor/rgbx.go 的 defaultMinBtcConfirmations）保持一致。
const rgbxMinBtcConfirmationsDefault = int64(6)

// Query_GetRgbxMinBtcConfirmations 返回本链 rgbx 执行器**实际生效**的最小 BTC 确认数 N（B8）。
//
// 存在理由（N 的单一真相）：中继要在提交充值证明之前判断"提交那一刻链上看得见的确认深度够不够"，
// 就必须知道 N。N 属于 rgbx 执行器（`[exec.sub.rgbx].minBtcConfirmations`，默认 6），中继既不想、
// 也不该自己再配一份必须人肉对齐的值 —— 于是链上把它暴露成一次只读查询，中继读它就够了：
//   - 配置只有一份：`[exec.sub.rgbx].minBtcConfirmations`；
//   - 取值口径只有一份：这里按 json 解码该段，规则与 rgbx 执行器 initCfg 完全一致
//     （正数用它；未配置 / 非正数一律取默认值 6，不允许用 0 表达"不校验深度"）。
//
// 复用 types.Int64，不新增 proto。链上没有 rgbx 执行器（缺 `[exec.sub.rgbx]` 段）时返回默认值 6：
// 那种链上本来也提交不了 rgbx Deposit（执行器不存在），给默认值不影响任何行为。
//
// 中继侧的用法与失败取向见 neutrino 的 RgbxMinBtcConfirmations：查询不到就不提交（fail-closed）。
func (l *lightclient) Query_GetRgbxMinBtcConfirmations(_ *types.ReqNil) (types.Message, error) {
	var cfg *types.Chain33Config
	if api := l.GetAPI(); api != nil {
		cfg = api.GetConfig()
	}
	return &types.Int64{Data: rgbxMinBtcConfirmations(cfg)}, nil
}

// rgbxMinBtcConfirmations 从链配置里取 rgbx 执行器生效的最小确认数（无配置/取不到时给默认值）。
func rgbxMinBtcConfirmations(cfg *types.Chain33Config) int64 {
	if cfg == nil || cfg.GetSubConfig() == nil {
		return rgbxMinBtcConfirmationsDefault
	}
	// 段名 = 执行器名（chain33 pluginmgr 用 `cfg.GetSubConfig().Exec[execName]` 取子配置，见
	// pluginmgr/base.go 的 InitExec），rgbx 的执行器名就是 rgbxtypes.RgbxX。
	return rgbxMinBtcConfirmationsFromSub(cfg.GetSubConfig().Exec[rgbxtypes.RgbxX])
}

// rgbxMinBtcConfirmationsFromSub 解析 `[exec.sub.rgbx]` 段（子配置以 json 存放）。
// 口径与 rgbx 执行器 initCfg 一致，方向都是 fail-closed：解不出来 / 配了非正数都取默认值 6，
// 绝不解释成"不做深度校验"。
func rgbxMinBtcConfirmationsFromSub(sub []byte) int64 {
	if len(sub) == 0 {
		return rgbxMinBtcConfirmationsDefault
	}
	c := struct {
		MinBtcConfirmations int64 `json:"minBtcConfirmations"`
	}{}
	if err := json.Unmarshal(sub, &c); err != nil {
		// 同一段字节在启动期由 rgbx 执行器用 types.MustDecode(=json.Unmarshal) 解过，
		// 解不出来说明 rgbx 那边已经 panic 起不来，这里只是不让查询把它变成 panic。
		elog.Error("rgbxMinBtcConfirmationsFromSub decode [exec.sub.rgbx]", "err", err)
		return rgbxMinBtcConfirmationsDefault
	}
	if c.MinBtcConfirmations <= 0 {
		return rgbxMinBtcConfirmationsDefault
	}
	return c.MinBtcConfirmations
}
