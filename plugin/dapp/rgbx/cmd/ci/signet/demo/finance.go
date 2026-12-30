package main

import (
	"net/http"
	"sort"
	"strconv"
)

type financeAsset struct {
	AssetSymbol        string `json:"assetSymbol"`
	SettledWithdrawals int    `json:"settledWithdrawals"`
	LockedAmount       int64  `json:"lockedAmount"`
	ExpectedPayout     int64  `json:"expectedPayout"`
	FeeRevenue         int64  `json:"feeRevenue"`
}

func (a *app) handleFinanceSummary(w http.ResponseWriter, r *http.Request) {
	events, cursor, err := a.ledgerEvents(r.Context())
	out := map[string]any{}
	treasury := a.treasury(r.Context())
	out["treasury"] = treasury

	if err != nil {
		out["ledger"] = map[string]any{"available": false, "error": err.Error()}
		out["revenue"] = map[string]any{"available": false, "error": err.Error()}
		out["costs"] = map[string]any{"available": false, "error": err.Error()}
		writeJSON(w, http.StatusOK, out)
		return
	}
	out["ledger"] = map[string]any{"available": true, "events": len(events), "last_cursor": cursor}

	lifecycles, counts := buildWithdrawLifecycles(events)
	byAsset := map[string]*financeAsset{}
	for _, lc := range lifecycles {
		asset := lc.Asset
		if asset == "" {
			asset = "（未知）"
		}
		fa := byAsset[asset]
		if fa == nil {
			fa = &financeAsset{AssetSymbol: asset}
			byAsset[asset] = fa
		}
		if lc.Terminal != nil && lc.Terminal.Type == "withdraw.settled" {
			fa.SettledWithdrawals++
			fa.LockedAmount += lc.Amount
			fa.ExpectedPayout += lc.Payout
			fa.FeeRevenue += lc.Fee
		}
	}
	assets := make([]*financeAsset, 0, len(byAsset))
	for _, fa := range byAsset {
		assets = append(assets, fa)
	}
	sort.Slice(assets, func(i, j int) bool { return assets[i].AssetSymbol < assets[j].AssetSymbol })
	out["revenue"] = map[string]any{
		"available": true,
		"assets":    assets,
		"note":      "手续费收入只统计带有 withdraw.settled 终态事件的提现所对应的 withdraw.locked.fee；已退回（withdraw.unlocked）的提现不计入",
	}

	// Sweep costs come straight from sweep.completed events.
	var sweepFee, sweepInput int64
	var sweepCount int
	for _, e := range events {
		if e.Type != "sweep.completed" {
			continue
		}
		f, _ := payloadInt(e, "fee")
		in, _ := payloadInt(e, "input_value")
		sweepFee += f
		sweepInput += in
		sweepCount++
	}

	// Withdrawal / RGB anchor miner fees are derivable from the broadcast BTC transaction
	// (inputs - outputs). Bound the work and report how many could be derived.
	assetByTx := map[string]string{}
	var txids []string
	seenTx := map[string]bool{}
	for _, lc := range lifecycles {
		if lc.BTCTxID == "" || seenTx[lc.BTCTxID] {
			continue
		}
		seenTx[lc.BTCTxID] = true
		assetByTx[lc.BTCTxID] = lc.Asset
		txids = append(txids, lc.BTCTxID)
	}
	const maxDerive = 50
	if len(txids) > maxDerive {
		txids = txids[len(txids)-maxDerive:]
	}
	derivedCount, failedCount := 0, 0
	btcWithdrawFee, rgbAnchorFee := int64(0), int64(0)
	var deriveErrors []string
	for i, txid := range txids {
		if i >= maxDerive {
			break
		}
		fee, err := a.cachedTxFee(txid)
		if err != nil {
			failedCount++
			if len(deriveErrors) < 5 {
				deriveErrors = append(deriveErrors, txid+": "+err.Error())
			}
			continue
		}
		derivedCount++
		if isBTCSymbol(assetByTx[txid]) {
			btcWithdrawFee += fee
		} else {
			rgbAnchorFee += fee
		}
	}
	costs := map[string]any{
		"available": true,
		"sweep": map[string]any{
			"available": true,
			"count":     sweepCount,
			"feeSats":   sweepFee,
			"inputSats": sweepInput,
		},
		"withdrawMiner": map[string]any{
			"available":    derivedCount > 0 || len(txids) == 0,
			"derivedCount": derivedCount,
			"failedCount":  failedCount,
			"feeSats":      btcWithdrawFee + rgbAnchorFee,
			"btcFeeSats":   btcWithdrawFee,
			"rgbFeeSats":   rgbAnchorFee,
			"truncated":    len(txids) > maxDerive,
			"errors":       deriveErrors,
			"note":         "由 withdraw.broadcast 的 BTC 交易推导（前置输出金额合计 − 输出金额合计，估算 / derived）；最多推导 " + strconv.Itoa(maxDerive) + " 笔交易",
		},
	}
	if derivedCount == 0 && failedCount > 0 && len(txids) > 0 {
		costs["withdrawMiner"].(map[string]any)["error"] = "无法推导任何 BTC 交易手续费（BTC RPC / txindex 不可用）"
	}
	out["costs"] = costs

	coverage := []map[string]any{}
	for _, fa := range assets {
		cov := map[string]any{
			"assetSymbol":  fa.AssetSymbol,
			"revenueUnits": fa.FeeRevenue,
		}
		if isBTCSymbol(fa.AssetSymbol) {
			cov["costsSats"] = btcWithdrawFee + rgbAnchorFee + sweepFee
			cov["comparable"] = true
			cov["note"] = "仅供参考（indicative）：扫集成本是桥级别的；提现 / 锚定手续费由 BTC 交易推导（估算 / derived）"
			if cost, ok := cov["costsSats"].(int64); ok && cost > 0 {
				cov["coverageRatio"] = float64(fa.FeeRevenue) / float64(cost)
			}
		} else {
			cov["comparable"] = false
			cov["note"] = "手续费收入以 RGB 资产最小单位计，桥成本以 BTC 聪（sats）计 —— 不能直接比较"
		}
		coverage = append(coverage, cov)
	}
	out["coverage"] = coverage
	out["eventTypes"] = counts
	writeJSON(w, http.StatusOK, out)
}
