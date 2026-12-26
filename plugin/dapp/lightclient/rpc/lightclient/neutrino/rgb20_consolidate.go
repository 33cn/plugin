package neutrino

import (
	"context"
	"time"

	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20"
)

/*
 * RGB seal 合并触发（consolidation，Go 侧）。
 *
 * 为什么需要它：每笔 RGB 充值都会在用户的 RGB seal 脚本上留下一枚 dust seal；提现按面额可能
 * 花多枚，seal 数量会无界增长。合并把同一资产的多枚 minted seal 花掉、在共享 seal 脚本上生成
 * 一枚新 seal，资产总额守恒 —— 它只影响"提现时要拼多少输入"，不改变任何用户余额。
 *
 * 触发方是**官方节点**：它与扫集一样需要协调者身份（btcwallet 的主池费池、TSS 签名轮次）。
 * 合并与提现共用 Adapter 的 withdrawMu，构建→签名→定稿不会和提现交错。
 *
 * 失败不致命：未达阈值、侧车未就绪、费输入不足都只是本轮跳过，下一轮再来。
 */

const (
	// defaultConsolidationIntervalSeconds 触发检查间隔默认值（合并是低优先级维护动作）。
	defaultConsolidationIntervalSeconds = 3600
	// defaultConsolidationMinSeals 触发阈值默认值。
	defaultConsolidationMinSeals = 10
	// defaultConsolidationMaxInputs 单次合并输入上界默认值。
	defaultConsolidationMaxInputs = 32
	// defaultConsolidationMinConfirmations 只合并达到该确认数的 seal。
	defaultConsolidationMinConfirmations = 6
)

// consolidationSettings 合并的有效配置（把"未配置"折成默认值，只算一次）。
type consolidationSettings struct {
	interval         time.Duration
	minSeals         uint32
	maxInputs        uint32
	minConfirmations uint32
}

func (n *neutrinoClient) consolidationSettings() consolidationSettings {
	c := n.cfg.Rgb20Consolidation
	s := consolidationSettings{
		interval:         time.Second * defaultConsolidationIntervalSeconds,
		minSeals:         defaultConsolidationMinSeals,
		maxInputs:        defaultConsolidationMaxInputs,
		minConfirmations: defaultConsolidationMinConfirmations,
	}
	if c.IntervalSeconds > 0 {
		s.interval = time.Second * time.Duration(c.IntervalSeconds)
	}
	if c.MinSeals > 0 {
		s.minSeals = uint32(c.MinSeals)
	}
	if s.minSeals < 2 {
		s.minSeals = 2
	}
	if c.MaxInputs > 0 {
		s.maxInputs = uint32(c.MaxInputs)
	}
	if s.maxInputs < 2 {
		s.maxInputs = 2
	}
	// Never ask the sidecar to merge fewer than the threshold: that would be a no-op forever.
	if s.maxInputs < s.minSeals {
		s.maxInputs = s.minSeals
	}
	if c.MinConfirmations > 0 {
		s.minConfirmations = uint32(c.MinConfirmations)
	}
	return s
}

// consolidationWorker 闲时合并循环（只在官方节点 + rgb20Consolidation.enable 打开时启动）。
func (n *neutrinoClient) consolidationWorker() {
	s := n.consolidationSettings()
	log.Info("consolidationWorker start", "interval", s.interval, "minSeals", s.minSeals,
		"maxInputs", s.maxInputs, "minConfirmations", s.minConfirmations)
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-ticker.C:
			n.consolidateOnce(n.consolidationSettings())
		}
	}
}

// consolidateOnce 对每个已注册资产各尝试一次合并；低于阈值/无候选费输入都只是跳过。
func (n *neutrinoClient) consolidateOnce(s consolidationSettings) {
	if n.rgb20 == nil || !n.rgb20.IsConnected() {
		log.Debug("consolidateOnce sidecar not connected, skip")
		return
	}
	registry := n.rgb20.Registry()
	if registry == nil {
		return
	}
	for _, symbol := range registry.Symbols() {
		ctx, cancel := context.WithTimeout(n.ctx, 5*time.Minute)
		res, err := n.rgb20.Consolidate(ctx, &rgb20.ConsolidateRequest{
			AssetSymbol:      symbol,
			MinSeals:         s.minSeals,
			MaxInputs:        s.maxInputs,
			MinConfirmations: s.minConfirmations,
		})
		cancel()
		if err != nil {
			// Not fatal: a consolidation is maintenance, not a money path. Retry next tick.
			log.Error("consolidateOnce failed, retry next round", "asset", symbol, "err", err)
			continue
		}
		if res == nil {
			log.Debug("consolidateOnce nothing to consolidate", "asset", symbol,
				"minSeals", s.minSeals, "minConfirmations", s.minConfirmations)
			continue
		}
		log.Info("consolidateOnce consolidated seals",
			"asset", symbol, "btcTxid", res.Txid, "seals", res.InputCount,
			"totalAmount", res.TotalAmount, "fee", res.Fee, "sealOutpoint", res.SealOutpoint)
	}
}
