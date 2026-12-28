package main

// Finance view derived from the gateway event ledger.
//
// This mirrors the read-only Finance tab of the signet demo:
//
//   - plugin/dapp/rgbx/cmd/ci/signet/demo/finance.go (handleFinanceSummary)
//   - plugin/dapp/rgbx/cmd/ci/signet/demo/ledger.go (buildWithdrawLifecycles)
//   - plugin/dapp/rgbx/cmd/ci/signet/demo/treasury.go (fee-reserve estimate)
//
// The arithmetic is pure so it can be tested with fixtures. It never invents a value:
// when the ledger or the BTC fee derivation is unavailable, the affected fields are
// marked unavailable and their gauges are omitted by the renderer.

import (
	"fmt"
	"sort"
)

// TxFeeFunc derives the miner fee of a BTC transaction (inputs - outputs, in sats).
type TxFeeFunc func(txid string) (int64, error)

// FinanceAsset is one asset's settled-withdrawal revenue and, for BTC-class assets, the
// BTC-denominated costs the demo makes comparable with that revenue.
type FinanceAsset struct {
	AssetSymbol        string  `json:"asset_symbol"`
	SettledWithdrawals int     `json:"settled_withdrawals"`
	FeeRevenue         int64   `json:"fee_revenue_min_units"`
	Comparable         bool    `json:"comparable"`
	CostsSats          int64   `json:"costs_sats"`
	CoverageRatio      float64 `json:"coverage_ratio"`
	CoverageAvailable  bool    `json:"coverage_available"`
}

// FinanceSweep is the bridge-wide sweep cost derived from sweep.completed events.
type FinanceSweep struct {
	Count     int   `json:"count"`
	FeeSats   int64 `json:"fee_sats"`
	InputSats int64 `json:"input_sats"`
}

// FinanceWithdrawMiner is the withdrawal / RGB anchor miner fee derived from the broadcast
// BTC transactions. Available mirrors the demo: it is true when at least one fee was derived
// or when there was nothing to derive.
type FinanceWithdrawMiner struct {
	Enabled      bool  `json:"enabled"`
	Available    bool  `json:"available"`
	DerivedCount int   `json:"derived_count"`
	FailedCount  int   `json:"failed_count"`
	Truncated    bool  `json:"truncated"`
	BTCFeeSats   int64 `json:"btc_fee_sats"`
	RGBFeeSats   int64 `json:"rgb_fee_sats"`
	TotalFeeSats int64 `json:"total_fee_sats"`
}

// FinanceView is the whole Finance tab in metric form.
type FinanceView struct {
	LedgerAvailable        bool                 `json:"ledger_available"`
	Events                 int                  `json:"events"`
	Assets                 []FinanceAsset       `json:"assets"`
	Sweep                  FinanceSweep         `json:"sweep"`
	WithdrawMiner          FinanceWithdrawMiner `json:"withdraw_miner"`
	PendingBTCPayoutSats   int64                `json:"pending_btc_payout_sats"`
	FeeReserveAvailable    bool                 `json:"fee_reserve_available"`
	FeeReserveEstimateSats int64                `json:"fee_reserve_estimate_sats"`
}

// financeLifecycle pairs a withdraw.locked event with its broadcast and terminal events,
// keyed by chain33_tx_hash. It is the same pairing buildWithdrawLifecycles uses in the demo.
type financeLifecycle struct {
	Asset    string
	Fee      int64
	Amount   int64
	Payout   int64
	BTCTxID  string
	Terminal *LedgerEvent
}

// isBTCFinanceSymbol matches the demo's isBTCSymbol: only BTC and XBTC are BTC-class.
func isBTCFinanceSymbol(symbol string) bool {
	return symbol == "BTC" || symbol == "XBTC"
}

// financePayloadString mirrors the demo's payloadString: strings pass through, other
// scalars are formatted with fmt.Sprint.
func financePayloadString(ev LedgerEvent, key string) string {
	v, ok := ev.Payload[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func buildFinanceLifecycles(events []LedgerEvent) []financeLifecycle {
	index := map[string]int{}
	var out []financeLifecycle
	for _, ev := range events {
		tx := financePayloadString(ev, "chain33_tx_hash")
		if tx == "" {
			continue
		}
		switch ev.Type {
		case "withdraw.locked":
			lc := financeLifecycle{Asset: financePayloadString(ev, "asset_symbol")}
			lc.Fee, _ = eventPayloadInt(ev, "fee")
			lc.Amount, _ = eventPayloadInt(ev, "amount")
			lc.Payout, _ = eventPayloadInt(ev, "expected_payout")
			index[tx] = len(out)
			out = append(out, lc)
		case "withdraw.broadcast":
			if i, ok := index[tx]; ok {
				out[i].BTCTxID = financePayloadString(ev, "btc_txid")
				// Broadcast payload is authoritative for fee/payout/amount when present: native
				// BTC locked events are emitted before tx build (fee/payout unknown there), and
				// RGB20 broadcast carries the same values as locked. Older broadcast events
				// without these keys leave the locked facts untouched.
				if _, ok := ev.Payload["fee"]; ok {
					out[i].Fee, _ = eventPayloadInt(ev, "fee")
				}
				if _, ok := ev.Payload["expected_payout"]; ok {
					out[i].Payout, _ = eventPayloadInt(ev, "expected_payout")
				}
				if _, ok := ev.Payload["amount"]; ok {
					out[i].Amount, _ = eventPayloadInt(ev, "amount")
				}
			}
		case "withdraw.settled", "withdraw.unlocked":
			if i, ok := index[tx]; ok {
				copy := ev
				out[i].Terminal = &copy
			}
		}
	}
	return out
}

// ComputeFinance builds the Finance view from the retained gateway event ledger.
//
// maxDeriveTxs is the cap on how many broadcast BTC transactions have their miner fee
// derived. The demo uses 50; 0 disables derivation and marks the cost view unavailable.
// ledgerAvailable must be false when the ledger could not be read; in that case only the
// availability gauge is rendered.
func ComputeFinance(events []LedgerEvent, deriveFee TxFeeFunc, maxDeriveTxs int, ledgerAvailable bool) FinanceView {
	view := FinanceView{LedgerAvailable: ledgerAvailable}
	if !ledgerAvailable {
		return view
	}
	view.Events = len(events)
	if maxDeriveTxs < 0 {
		maxDeriveTxs = 0
	}
	view.WithdrawMiner.Enabled = maxDeriveTxs > 0

	lifecycles := buildFinanceLifecycles(events)

	// Revenue: fee revenue counts withdraw.locked.fee only for withdrawals with a
	// withdraw.settled terminal event; refunded (withdraw.unlocked) ones are excluded.
	byAsset := map[string]*FinanceAsset{}
	for _, lc := range lifecycles {
		asset := lc.Asset
		if asset == "" {
			asset = "(unknown)"
		}
		fa := byAsset[asset]
		if fa == nil {
			fa = &FinanceAsset{AssetSymbol: asset}
			byAsset[asset] = fa
		}
		if lc.Terminal != nil && lc.Terminal.Type == "withdraw.settled" {
			fa.SettledWithdrawals++
			fa.FeeRevenue += lc.Fee
		}
	}
	assets := make([]FinanceAsset, 0, len(byAsset))
	for _, fa := range byAsset {
		assets = append(assets, *fa)
	}
	sort.Slice(assets, func(i, j int) bool { return assets[i].AssetSymbol < assets[j].AssetSymbol })

	// Sweep costs come straight from sweep.completed events.
	for _, ev := range events {
		if ev.Type != "sweep.completed" {
			continue
		}
		fee, _ := eventPayloadInt(ev, "fee")
		in, _ := eventPayloadInt(ev, "input_value")
		view.Sweep.FeeSats += fee
		view.Sweep.InputSats += in
		view.Sweep.Count++
	}

	// Withdrawal / RGB anchor miner fees are derived from the broadcast BTC transaction
	// (inputs - outputs). Deduplicate txids, then cap at the newest maxDeriveTxs.
	assetByTx := map[string]string{}
	var txids []string
	for _, lc := range lifecycles {
		if lc.BTCTxID == "" {
			continue
		}
		if _, ok := assetByTx[lc.BTCTxID]; ok {
			continue
		}
		assetByTx[lc.BTCTxID] = lc.Asset
		txids = append(txids, lc.BTCTxID)
	}
	totalTxids := len(txids)
	view.WithdrawMiner.Truncated = maxDeriveTxs > 0 && totalTxids > maxDeriveTxs
	if maxDeriveTxs > 0 && len(txids) > maxDeriveTxs {
		txids = txids[len(txids)-maxDeriveTxs:]
	}
	if maxDeriveTxs == 0 {
		txids = nil
	}
	for _, txid := range txids {
		if deriveFee == nil {
			view.WithdrawMiner.FailedCount++
			continue
		}
		fee, err := deriveFee(txid)
		if err != nil {
			view.WithdrawMiner.FailedCount++
			continue
		}
		view.WithdrawMiner.DerivedCount++
		if isBTCFinanceSymbol(assetByTx[txid]) {
			view.WithdrawMiner.BTCFeeSats += fee
		} else {
			view.WithdrawMiner.RGBFeeSats += fee
		}
	}
	view.WithdrawMiner.TotalFeeSats = view.WithdrawMiner.BTCFeeSats + view.WithdrawMiner.RGBFeeSats
	view.WithdrawMiner.Available = view.WithdrawMiner.DerivedCount > 0 || totalTxids == 0
	// maxDeriveTxs == 0 disables derivation: there is nothing derived, but this is not a
	// failure, so FailedCount stays zero and Enabled reports the disabled state.

	// Coverage: only BTC-class revenue is in sats and directly comparable with the
	// bridge's BTC-denominated costs. The demo adds bridge-wide sweep costs to every
	// BTC-class asset, so we do the same. Costs and the ratio are emitted only when the
	// fee derivation is available; otherwise the components remain individually visible.
	for i := range assets {
		if !isBTCFinanceSymbol(assets[i].AssetSymbol) {
			continue
		}
		assets[i].Comparable = true
		if !view.WithdrawMiner.Available {
			continue
		}
		assets[i].CostsSats = view.WithdrawMiner.TotalFeeSats + view.Sweep.FeeSats
		if assets[i].CostsSats > 0 {
			assets[i].CoverageAvailable = true
			assets[i].CoverageRatio = float64(assets[i].FeeRevenue) / float64(assets[i].CostsSats)
		}
	}
	view.Assets = assets

	// Fee reserve: pending BTC payouts are the expected payout of BTC-class withdrawals
	// that are locked but have no settled/refunded terminal event.
	for _, lc := range lifecycles {
		if lc.Terminal != nil || !isBTCFinanceSymbol(lc.Asset) {
			continue
		}
		view.PendingBTCPayoutSats += lc.Payout
	}
	return view
}

// SetMainPool fills the fee-reserve estimate once the BTC main pool has been read. It is
// deliberately not called when either side is unavailable: the estimate is derived and must
// never be guessed.
func (v *FinanceView) SetMainPool(sats int64, available bool) {
	if v == nil || !v.LedgerAvailable || !available {
		return
	}
	v.FeeReserveAvailable = true
	v.FeeReserveEstimateSats = sats - v.PendingBTCPayoutSats
}
