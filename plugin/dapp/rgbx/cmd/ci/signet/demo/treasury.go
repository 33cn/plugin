package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

// btcFeeEntry caches a derived BTC transaction fee.
type btcFeeEntry struct {
	fee int64
	err error
	at  time.Time
}

type feeCache struct {
	mu      sync.Mutex
	entries map[string]btcFeeEntry
}

// txFee derives the miner fee of a BTC transaction: sum(prevout values) - sum(output values).
// It needs txindex on the BTC node to fetch the previous transactions.
func (b *btcNode) txFee(txid string) (int64, error) {
	if b.c == nil {
		return 0, fmt.Errorf("BTC RPC is not configured")
	}
	raw, err := b.c.RawRequest("getrawtransaction", []json.RawMessage{btcMustJSON(txid), btcMustJSON(1)})
	if err != nil {
		return 0, fmt.Errorf("getrawtransaction %s: %w", txid, err)
	}
	var tx struct {
		Vin []struct {
			TxID     string `json:"txid"`
			Vout     uint32 `json:"vout"`
			Coinbase string `json:"coinbase"`
		} `json:"vin"`
		Vout []btcTxOut `json:"vout"`
	}
	if err := json.Unmarshal(raw, &tx); err != nil {
		return 0, fmt.Errorf("decode tx %s: %w", txid, err)
	}
	prevCache := map[string]map[uint32]int64{}
	var inSats int64
	for _, vin := range tx.Vin {
		if vin.TxID == "" {
			return 0, fmt.Errorf("tx %s has a coinbase input", txid)
		}
		outs, ok := prevCache[vin.TxID]
		if !ok {
			prevRaw, err := b.c.RawRequest("getrawtransaction", []json.RawMessage{btcMustJSON(vin.TxID), btcMustJSON(1)})
			if err != nil {
				return 0, fmt.Errorf("getrawtransaction prevout %s: %w", vin.TxID, err)
			}
			var prev struct {
				Vout []btcTxOut `json:"vout"`
			}
			if err := json.Unmarshal(prevRaw, &prev); err != nil {
				return 0, fmt.Errorf("decode prevout tx %s: %w", vin.TxID, err)
			}
			outs = map[uint32]int64{}
			for _, v := range prev.Vout {
				outs[v.N] = int64(v.Value*1e8 + 0.5)
			}
			prevCache[vin.TxID] = outs
		}
		value, ok := outs[vin.Vout]
		if !ok {
			return 0, fmt.Errorf("prevout %s:%d not found", vin.TxID, vin.Vout)
		}
		inSats += value
	}
	var outSats int64
	for _, v := range tx.Vout {
		outSats += int64(v.Value*1e8 + 0.5)
	}
	if inSats < outSats {
		return 0, fmt.Errorf("tx %s inputs %d < outputs %d", txid, inSats, outSats)
	}
	return inSats - outSats, nil
}

func (a *app) cachedTxFee(txid string) (int64, error) {
	a.fees.mu.Lock()
	if a.fees.entries == nil {
		a.fees.entries = map[string]btcFeeEntry{}
	}
	if e, ok := a.fees.entries[txid]; ok && time.Since(e.at) < 5*time.Minute {
		a.fees.mu.Unlock()
		return e.fee, e.err
	}
	a.fees.mu.Unlock()

	fee, err := a.btc.txFee(txid)
	a.fees.mu.Lock()
	a.fees.entries[txid] = btcFeeEntry{fee: fee, err: err, at: time.Now()}
	a.fees.mu.Unlock()
	return fee, err
}

// treasury returns the bridge's BTC / RGB holdings and a clearly-labelled fee-reserve estimate.
func (a *app) treasury(ctx context.Context) map[string]any {
	out := map[string]any{}
	var errors []string

	mainPool := map[string]any{"available": false}
	if info, err := a.chain.crossChainInfo(a.cfg.Assets.BTC.SourceSymbol); err != nil {
		mainPool["error"] = err.Error()
		errors = append(errors, "BTC CrossChainInfo: "+err.Error())
	} else if info.GetTssAddress() == "" {
		mainPool["error"] = "CrossChainInfo.tssAddress is empty"
		errors = append(errors, "BTC tssAddress is empty")
	} else {
		mainPool["address"] = info.GetTssAddress()
		if utxos, err := a.btc.unspent(info.GetTssAddress()); err != nil {
			mainPool["error"] = err.Error()
			errors = append(errors, "main pool BTC: "+err.Error())
		} else {
			var sats int64
			for _, u := range utxos {
				sats += u.Amount
			}
			mainPool["available"] = true
			mainPool["balanceSats"] = sats
			mainPool["utxos"] = len(utxos)
		}
	}
	out["mainPool"] = mainPool

	seals := map[string]any{"available": false}
	if a.cfg.Assets.RGB20.SidecarSymbol != "" {
		if resp, err := a.sidecar.listSeals(ctx, a.cfg.Assets.RGB20.SidecarSymbol); err != nil {
			seals["error"] = err.Error()
			errors = append(errors, "seals: "+err.Error())
		} else {
			counts := map[string]int{}
			var dust int64
			var assetAmount int64
			for _, s := range resp.GetSeals() {
				counts[s.GetStatus()]++
				if s.GetStatus() != "consumed" {
					dust += s.GetBtcValue()
					assetAmount += s.GetAmount()
				}
			}
			seals["available"] = true
			seals["count"] = len(resp.GetSeals())
			seals["btcSats"] = dust
			seals["assetMinUnits"] = assetAmount
			seals["byStatus"] = counts
		}
	} else {
		seals["error"] = "assets.rgb20.sidecarSymbol is not configured"
	}
	out["seals"] = seals

	rgbTreasury := map[string]any{"available": false}
	if a.cfg.Assets.RGB20.SidecarSymbol != "" {
		if bal, err := a.sidecar.getBalance(ctx, a.cfg.Assets.RGB20.SidecarSymbol); err != nil {
			rgbTreasury["error"] = err.Error()
			errors = append(errors, "sidecar balance: "+err.Error())
		} else {
			rgbTreasury["available"] = true
			rgbTreasury["symbol"] = a.cfg.Assets.RGB20.SourceSymbol
			rgbTreasury["settled"] = bal.GetSettled()
			rgbTreasury["pending"] = bal.GetPending()
		}
	}
	out["rgb"] = rgbTreasury

	// Fee reserve: estimate pending BTC payouts from the ledger and compare with the main pool.
	reserve := map[string]any{"available": false, "estimate": true}
	events, _, err := a.ledgerEvents(ctx)
	if err != nil {
		reserve["error"] = err.Error()
	} else {
		lifecycles, _ := buildWithdrawLifecycles(events)
		var pendingPayout int64
		for _, lc := range lifecycles {
			if lc.Terminal != nil {
				continue
			}
			if !isBTCSymbol(lc.Asset) {
				continue
			}
			pendingPayout += lc.Payout
		}
		reserve["available"] = true
		reserve["pendingBtcPayoutSats"] = pendingPayout
		if sats, ok := mainPool["balanceSats"].(int64); ok {
			reserve["mainPoolSats"] = sats
			reserve["estimateSats"] = sats - pendingPayout
		} else {
			reserve["error"] = "main pool balance unavailable"
		}
	}
	out["feeReserve"] = reserve
	if len(errors) > 0 {
		out["errors"] = errors
	}
	return out
}

func isBTCSymbol(symbol string) bool {
	return len(symbol) >= 3 && (symbol == "BTC" || symbol == "XBTC")
}
