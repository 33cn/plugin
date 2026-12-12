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
			asset = "(unknown)"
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
		"note":      "fee revenue counts withdraw.locked.fee only for withdrawals with a withdraw.settled terminal event; refunded (withdraw.unlocked) ones are excluded",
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
			"note":         "derived from withdraw.broadcast BTC txs (sum of prevout values - outputs); capped at " + strconv.Itoa(maxDerive) + " txs",
		},
	}
	if derivedCount == 0 && failedCount > 0 && len(txids) > 0 {
		costs["withdrawMiner"].(map[string]any)["error"] = "no BTC tx fee could be derived (BTC RPC/txindex unavailable)"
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
			cov["note"] = "indicative: sweep costs are bridge-wide; withdraw/anchor fees are derived from BTC txs"
			if cost, ok := cov["costsSats"].(int64); ok && cost > 0 {
				cov["coverageRatio"] = float64(fa.FeeRevenue) / float64(cost)
			}
		} else {
			cov["comparable"] = false
			cov["note"] = "fee revenue is in RGB asset min units; bridge costs are in BTC sats — not directly comparable"
		}
		coverage = append(coverage, cov)
	}
	out["coverage"] = coverage
	out["eventTypes"] = counts
	writeJSON(w, http.StatusOK, out)
}
