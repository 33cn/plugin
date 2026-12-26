package main

// Report rendering and metric exposition.
//
// The job is short-lived, so results are not held in a process-local registry. It renders a
// Prometheus text body and optionally pushes it to a Pushgateway. Everything is also written
// to stdout (human-readable) or a JSON report file, so the job is useful with no monitoring
// stack at all.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

// AssetReport is one asset's snapshot plus its diffs.
type AssetReport struct {
	Asset         string      `json:"asset"`
	ChainSymbol   string      `json:"chain_symbol,omitempty"`
	SidecarSymbol string      `json:"sidecar_symbol,omitempty"`
	Chain         ChainView   `json:"chain"`
	Sidecar       SidecarView `json:"sidecar"`
	BTC           BTCView     `json:"btc,omitempty"`
	Events        EventView   `json:"events,omitempty"`
	Diffs         []Diff      `json:"diffs"`
	Errors        []string    `json:"errors,omitempty"`
}

// Report is the whole run.
type Report struct {
	GeneratedAt     time.Time       `json:"generated_at"`
	DurationSeconds float64         `json:"duration_seconds"`
	Assets          []AssetReport   `json:"assets"`
	Finance         *FinanceView    `json:"finance,omitempty"`
	Governance      *GovernanceView `json:"governance,omitempty"`
	Errors          []string        `json:"errors,omitempty"`
	Mismatches      int             `json:"mismatches"`
	OK              bool            `json:"ok"`
}

// RenderMetrics renders the report in Prometheus text exposition format.
func RenderMetrics(report Report) string {
	var b strings.Builder

	writeFamily(&b, "rgbx_reconcile_up", "gauge", "1 while the last reconcile run completed without a source error.")
	writeSample(&b, "rgbx_reconcile_up", nil, boolFloat(len(report.Errors) == 0))

	writeFamily(&b, "rgbx_reconcile_last_run_timestamp_seconds", "gauge", "Unix time of the last reconcile run.")
	writeSample(&b, "rgbx_reconcile_last_run_timestamp_seconds", nil, float64(report.GeneratedAt.Unix()))

	writeFamily(&b, "rgbx_reconcile_duration_seconds", "gauge", "Wall-clock duration of the last reconcile run.")
	writeSample(&b, "rgbx_reconcile_duration_seconds", nil, report.DurationSeconds)

	writeFamily(&b, "rgbx_reconcile_ok", "gauge", "1 when every comparison is within tolerance, 0 otherwise.")
	writeSample(&b, "rgbx_reconcile_ok", nil, boolFloat(report.OK))

	writeFamily(&b, "rgbx_reconcile_mismatches", "gauge", "Number of comparisons outside tolerance in the last run.")
	writeSample(&b, "rgbx_reconcile_mismatches", nil, float64(report.Mismatches))

	writeFamily(&b, "rgbx_reconcile_asset_total", "gauge", "Issued asset total from the rgbx asset record.")
	writeFamily(&b, "rgbx_reconcile_asset_precision", "gauge", "On-chain precision (decimal places) of the cross-chain asset; absent until it is backfilled.")
	writeFamily(&b, "rgbx_reconcile_chain_minted", "gauge", "Cumulative minted amount from the on-chain operation ledger.")
	writeFamily(&b, "rgbx_reconcile_chain_burned", "gauge", "Cumulative burned amount from the on-chain operation ledger.")
	writeFamily(&b, "rgbx_reconcile_chain_outstanding", "gauge", "Minted minus burned: the wrapped supply the bridge owes.")
	writeFamily(&b, "rgbx_reconcile_sidecar_settled", "gauge", "Settled sidecar balance.")
	writeFamily(&b, "rgbx_reconcile_sidecar_pending", "gauge", "Pending sidecar balance.")
	writeFamily(&b, "rgbx_reconcile_seal_amount", "gauge", "Asset amount held in sidecar seals, by seal status.")
	writeFamily(&b, "rgbx_reconcile_seal_count", "gauge", "Number of sidecar seals, by seal status.")
	writeFamily(&b, "rgbx_reconcile_seal_btc_sats", "gauge", "BTC dust carried by non-consumed sidecar seals.")
	writeFamily(&b, "rgbx_reconcile_diff_count", "gauge", "1 when this comparison is outside tolerance, 0 otherwise.")
	writeFamily(&b, "rgbx_pending_withdrawal_units", "gauge", "Asset units in withdrawals that are locked but not settled.")
	writeFamily(&b, "rgbx_pending_withdrawal_age_seconds", "gauge", "Age of the oldest withdrawal that is locked but not settled.")
	writeFamily(&b, "rgbx_pending_mint_age_seconds", "gauge", "Age of the oldest deposit settled by the sidecar but not minted on chain.")
	writeFamily(&b, "rgbx_reconcile_max_withdrawal_units", "gauge", "Largest single withdrawal observed in the retained event ledger.")
	writeFamily(&b, "rgbx_withdraw_sign_latency_seconds", "summary", "Seconds from withdraw.locked to withdraw.broadcast.")
	writeFamily(&b, "rgbx_withdraw_sign_latency_seconds_max", "gauge", "Largest observed withdraw.locked to withdraw.broadcast latency.")

	// The BTC main pool is shared by the whole bridge, so it is one series, not one per
	// asset. Pick the first asset that managed to read it.
	for _, asset := range report.Assets {
		if !asset.BTC.Available {
			continue
		}
		writeFamily(&b, "rgbx_bridge_float_sats", "gauge", "BTC held in the main pool at the asset's TSS address.")
		writeFamily(&b, "rgbx_bridge_float_utxos", "gauge", "Unspent outputs in the BTC main pool.")
		writeSample(&b, "rgbx_bridge_float_sats", nil, float64(asset.BTC.Sats))
		writeSample(&b, "rgbx_bridge_float_utxos", nil, float64(asset.BTC.UTXOs))
		break
	}

	for _, asset := range report.Assets {
		labels := []label{{"asset", asset.Asset}}
		writeSample(&b, "rgbx_reconcile_asset_total", labels, float64(asset.Chain.AssetTotal))
		if rtypes.IsKnownPrecision(asset.Chain.Precision) {
			writeSample(&b, "rgbx_reconcile_asset_precision", labels, float64(asset.Chain.Precision))
		}
		writeSample(&b, "rgbx_reconcile_chain_minted", labels, float64(asset.Chain.Minted))
		writeSample(&b, "rgbx_reconcile_chain_burned", labels, float64(asset.Chain.Burned))
		writeSample(&b, "rgbx_reconcile_chain_outstanding", labels, float64(asset.Chain.Outstanding))

		if asset.Sidecar.Available {
			writeSample(&b, "rgbx_reconcile_sidecar_settled", labels, float64(asset.Sidecar.Settled))
			writeSample(&b, "rgbx_reconcile_sidecar_pending", labels, float64(asset.Sidecar.Pending))
			writeSample(&b, "rgbx_reconcile_seal_btc_sats", labels, float64(asset.Sidecar.SealBTCValueSats))
			for _, status := range SortedSealStatuses(asset.Sidecar.SealAmountByStatus) {
				sealLabels := []label{{"asset", asset.Asset}, {"status", status}}
				writeSample(&b, "rgbx_reconcile_seal_amount", sealLabels, float64(asset.Sidecar.SealAmountByStatus[status]))
				writeSample(&b, "rgbx_reconcile_seal_count", sealLabels, float64(asset.Sidecar.SealCountByStatus[status]))
			}
		}

		if asset.Events.Available {
			writeSample(&b, "rgbx_pending_withdrawal_units", labels, float64(asset.Events.PendingWithdrawUnits))
			writeSample(&b, "rgbx_pending_withdrawal_age_seconds", labels, float64(asset.Events.PendingWithdrawAgeSeconds))
			writeSample(&b, "rgbx_pending_mint_age_seconds", labels, float64(asset.Events.PendingMintAgeSeconds))
			writeSample(&b, "rgbx_reconcile_max_withdrawal_units", labels, float64(asset.Events.MaxWithdrawalUnits))
			if asset.Events.SignLatencySamples > 0 {
				q50 := []label{{"asset", asset.Asset}, {"quantile", "0.5"}}
				q95 := []label{{"asset", asset.Asset}, {"quantile", "0.95"}}
				writeSample(&b, "rgbx_withdraw_sign_latency_seconds", q50, asset.Events.SignLatencyP50Seconds)
				writeSample(&b, "rgbx_withdraw_sign_latency_seconds", q95, asset.Events.SignLatencyP95Seconds)
				writeSample(&b, "rgbx_withdraw_sign_latency_seconds_max", labels, asset.Events.SignLatencyMaxSeconds)
			}
		}

		for _, diff := range asset.Diffs {
			diffLabels := []label{{"asset", asset.Asset}, {"check", diff.Check}}
			writeSample(&b, "rgbx_reconcile_diff_count", diffLabels, boolFloat(!diff.OK))
		}
	}

	renderFinanceMetrics(&b, report.Finance)
	renderGovernanceMetrics(&b, report.Governance)

	return b.String()
}

// renderFinanceMetrics writes the derived Finance view. Every derived family says so in its
// HELP text; families whose input is unavailable are omitted rather than filled with zero.
func renderFinanceMetrics(b *strings.Builder, f *FinanceView) {
	if f == nil {
		return
	}
	writeFamily(b, "rgbx_finance_ledger_available", "gauge",
		"1 when the gateway event ledger was read successfully for this run; 0 otherwise. Finance metrics are omitted when 0.")
	writeSample(b, "rgbx_finance_ledger_available", nil, boolFloat(f.LedgerAvailable))
	if !f.LedgerAvailable {
		return
	}

	writeFamily(b, "rgbx_finance_ledger_events", "gauge",
		"Retained gateway ledger events aggregated by the finance view (bounded by -max-events).")
	writeSample(b, "rgbx_finance_ledger_events", nil, float64(f.Events))

	writeFamily(b, "rgbx_finance_fee_revenue_min_units", "gauge",
		"Derived from the gateway ledger: withdraw.locked fee for withdrawals that reached withdraw.settled; refunded (withdraw.unlocked) withdrawals are excluded. Units are the asset minimum unit.")
	writeFamily(b, "rgbx_finance_settled_withdrawals", "gauge",
		"Derived from the gateway ledger: withdrawals with a withdraw.settled terminal event in the aggregated window.")
	for _, asset := range f.Assets {
		labels := []label{{"asset", asset.AssetSymbol}}
		writeSample(b, "rgbx_finance_fee_revenue_min_units", labels, float64(asset.FeeRevenue))
		writeSample(b, "rgbx_finance_settled_withdrawals", labels, float64(asset.SettledWithdrawals))
	}

	writeFamily(b, "rgbx_finance_sweep_count", "gauge",
		"Derived from the gateway ledger: number of sweep.completed events in the aggregated window.")
	writeFamily(b, "rgbx_finance_sweep_cost_sats", "gauge",
		"Derived from the gateway ledger: miner fee (sats) paid by sweep.completed events in the aggregated window.")
	writeFamily(b, "rgbx_finance_sweep_input_sats", "gauge",
		"Derived from the gateway ledger: input value (sats) swept by sweep.completed events in the aggregated window.")
	writeSample(b, "rgbx_finance_sweep_count", nil, float64(f.Sweep.Count))
	writeSample(b, "rgbx_finance_sweep_cost_sats", nil, float64(f.Sweep.FeeSats))
	writeSample(b, "rgbx_finance_sweep_input_sats", nil, float64(f.Sweep.InputSats))

	writeFamily(b, "rgbx_finance_withdraw_miner_fee_enabled", "gauge",
		"Derived: 1 when withdrawal miner-fee derivation is enabled for this run (-finance-max-txs > 0), 0 when it is disabled.")
	writeFamily(b, "rgbx_finance_withdraw_miner_fee_derived", "gauge",
		"Derived: number of withdraw.broadcast BTC transactions whose miner fee was derived from inputs - outputs.")
	writeFamily(b, "rgbx_finance_withdraw_miner_fee_failed", "gauge",
		"Derived: number of withdraw.broadcast BTC transactions whose miner fee could not be derived (BTC RPC or txindex unavailable).")
	writeFamily(b, "rgbx_finance_withdraw_miner_fee_truncated", "gauge",
		"Derived: 1 when the withdrawal fee derivation was capped at -finance-max-txs; older transactions are not included.")
	writeSample(b, "rgbx_finance_withdraw_miner_fee_enabled", nil, boolFloat(f.WithdrawMiner.Enabled))
	writeSample(b, "rgbx_finance_withdraw_miner_fee_derived", nil, float64(f.WithdrawMiner.DerivedCount))
	writeSample(b, "rgbx_finance_withdraw_miner_fee_failed", nil, float64(f.WithdrawMiner.FailedCount))
	writeSample(b, "rgbx_finance_withdraw_miner_fee_truncated", nil, boolFloat(f.WithdrawMiner.Truncated))

	if f.WithdrawMiner.Available {
		writeFamily(b, "rgbx_finance_withdraw_miner_fee_sats", "gauge",
			"Derived from BTC transactions: miner fee (inputs - outputs) attributable to withdrawals, split by payout asset class (btc or rgb anchor). Emitted only when at least one fee was derived or there was nothing to derive.")
		writeSample(b, "rgbx_finance_withdraw_miner_fee_sats", []label{{"kind", "btc"}}, float64(f.WithdrawMiner.BTCFeeSats))
		writeSample(b, "rgbx_finance_withdraw_miner_fee_sats", []label{{"kind", "rgb"}}, float64(f.WithdrawMiner.RGBFeeSats))
	}

	costsDeclared, coverageDeclared := false, false
	for _, asset := range f.Assets {
		if !asset.Comparable || !f.WithdrawMiner.Available {
			continue
		}
		if !costsDeclared {
			writeFamily(b, "rgbx_finance_costs_sats", "gauge",
				"Derived BTC-denominated costs for a BTC-class asset: bridge-wide sweep costs plus derived withdrawal/anchor miner fees. Emitted only when the fee derivation is available.")
			costsDeclared = true
		}
		labels := []label{{"asset", asset.AssetSymbol}}
		writeSample(b, "rgbx_finance_costs_sats", labels, float64(asset.CostsSats))
		if !asset.CoverageAvailable {
			continue
		}
		if !coverageDeclared {
			writeFamily(b, "rgbx_finance_coverage_ratio", "gauge",
				"Derived indicative coverage: settled withdrawal fee revenue divided by BTC-denominated costs. Only for BTC-class assets, only when costs are above zero and the fee derivation is available; RGB20 revenue is in asset minimum units and is not comparable.")
			coverageDeclared = true
		}
		writeSample(b, "rgbx_finance_coverage_ratio", labels, asset.CoverageRatio)
	}

	writeFamily(b, "rgbx_finance_pending_btc_payout_sats", "gauge",
		"Derived from the gateway ledger: expected payout of BTC-class withdrawals that are locked with no settled/refunded terminal event.")
	writeSample(b, "rgbx_finance_pending_btc_payout_sats", nil, float64(f.PendingBTCPayoutSats))
	if f.FeeReserveAvailable {
		writeFamily(b, "rgbx_finance_fee_reserve_estimate_sats", "gauge",
			"Derived estimate: BTC main-pool sats minus pending BTC payout. Not an accounting balance.")
		writeSample(b, "rgbx_finance_fee_reserve_estimate_sats", nil, float64(f.FeeReserveEstimateSats))
	}
}

// renderGovernanceMetrics writes the read-only Governance view. Numeric/boolean fields are
// gauges; string fields are labels on an info metric. Raw records stay in the demo.
func renderGovernanceMetrics(b *strings.Builder, g *GovernanceView) {
	if g == nil {
		return
	}
	if len(g.Configs) > 0 {
		writeFamily(b, "rgbx_governance_effective_config_available", "gauge",
			"1 when GetEffectiveBridgeConfig succeeded for this scope; 0 when the chain query failed.")
		for _, cfg := range g.Configs {
			writeSample(b, "rgbx_governance_effective_config_available", []label{{"scope", cfg.Scope}}, boolFloat(cfg.Available))
		}

		writeFamily(b, "rgbx_governance_effective_config", "gauge",
			"Read-only effective bridge config fields from the chain (numeric and boolean values). Raw per-scope records and long string fields stay in the demo.")
		for _, cfg := range g.Configs {
			if !cfg.Available {
				continue
			}
			scope := []label{{"scope", cfg.Scope}}
			writeSample(b, "rgbx_governance_effective_config", append(scope, label{"field", "configured"}), boolFloat(cfg.Configured))
			writeSample(b, "rgbx_governance_effective_config", append(scope, label{"field", "pending_activation_height"}), float64(cfg.PendingActivationHeight))
			if !cfg.Configured || cfg.Config == nil {
				continue
			}
			c := cfg.Config
			fields := []struct {
				name  string
				value float64
			}{
				{"limits_enabled", boolFloat(c.GetLimitsEnabled())},
				{"pause_deposit", boolFloat(c.GetPauseDeposit())},
				{"pause_withdraw", boolFloat(c.GetPauseWithdraw())},
				{"max_per_tx", float64(c.GetMaxPerTx())},
				{"max_per_window_1h", float64(c.GetMaxPerWindow1H())},
				{"max_per_window_24h", float64(c.GetMaxPerWindow24H())},
				{"max_mint_per_window", float64(c.GetMaxMintPerWindow())},
				{"large_deposit_threshold", float64(c.GetLargeDepositThreshold())},
				{"large_deposit_extra_confirmations", float64(c.GetLargeDepositExtraConfirmations())},
				{"withdraw_max_fee_rate_sat_per_vbyte", float64(c.GetWithdrawMaxFeeRateSatPerVbyte())},
				{"rgb20_withdraw_fee_lock_vbytes", float64(c.GetRgb20WithdrawFeeLockVbytes())},
				{"withdraw_fee_min_units", float64(cfg.WithdrawFeeMinUnits)},
			}
			for _, f := range fields {
				writeSample(b, "rgbx_governance_effective_config", append(scope, label{"field", f.name}), f.value)
			}
		}
	}

	if len(g.CrossChain) > 0 {
		writeFamily(b, "rgbx_governance_crosschain_available", "gauge",
			"1 when GetCrossChainInfo succeeded for this asset; 0 when the chain query failed.")
		for _, record := range g.CrossChain {
			writeSample(b, "rgbx_governance_crosschain_available", []label{{"asset", record.Asset}}, boolFloat(record.Available))
		}

		writeFamily(b, "rgbx_governance_crosschain", "gauge",
			"Read-only cross-chain record fields from the chain: asset kind (0 BTC, 1 RGB20) and precision in decimal places.")
		writeFamily(b, "rgbx_governance_crosschain_info", "gauge",
			"Read-only cross-chain identity: 1 with the asset symbols and TSS address as labels.")
		for _, record := range g.CrossChain {
			if !record.Available || record.Info == nil {
				continue
			}
			labels := []label{{"asset", record.Asset}}
			writeSample(b, "rgbx_governance_crosschain", append(labels, label{"field", "asset_kind"}), float64(record.Info.GetAssetKind()))
			writeSample(b, "rgbx_governance_crosschain", append(labels, label{"field", "precision"}), float64(record.Info.GetPrecision()))
			writeSample(b, "rgbx_governance_crosschain", append(labels, label{"field", "generation"}), float64(record.Info.GetGeneration()))
			writeSample(b, "rgbx_governance_crosschain", append(labels, label{"field", "activation_height"}), float64(record.Info.GetActivationHeight()))
			if record.Generations != nil {
				writeSample(b, "rgbx_governance_crosschain", append(labels, label{"field", "generation_count"}),
					float64(len(record.Generations.GetItems())))
				writeSample(b, "rgbx_governance_crosschain", append(labels, label{"field", "current_generation"}),
					float64(record.Generations.GetCurrentGeneration()))
				for _, gen := range record.Generations.GetItems() {
					writeSample(b, "rgbx_governance_crosschain_generation", []label{
						{"asset", record.Asset},
						{"generation", fmt.Sprintf("%d", gen.GetGeneration())},
						{"status", gen.GetStatus()},
					}, 1)
				}
			}
			writeSample(b, "rgbx_governance_crosschain_info", []label{
				{"asset", record.Asset},
				{"asset_symbol", record.Info.GetAssetSymbol()},
				{"wrapped_symbol", record.Info.GetWrappedSymbol()},
				{"tss_address", record.Info.GetTssAddress()},
			}, 1)
		}
	}
}

// WriteHuman renders a compact human-readable summary for stdout.
func WriteHuman(w io.Writer, report Report) {
	fmt.Fprintf(w, "rgbx-reconcile %s (%.2fs) ok=%t mismatches=%d\n",
		report.GeneratedAt.Format(time.RFC3339), report.DurationSeconds, report.OK, report.Mismatches)
	for _, err := range report.Errors {
		fmt.Fprintf(w, "  ERROR %s\n", err)
	}
	for _, asset := range report.Assets {
		fmt.Fprintf(w, "asset %s: chain outstanding=%d minted=%d burned=%d asset_total=%d precision=%s (amounts in minimum units)\n",
			asset.Asset, asset.Chain.Outstanding, asset.Chain.Minted, asset.Chain.Burned,
			asset.Chain.AssetTotal, precisionLabel(asset.Chain.Precision))
		if asset.Sidecar.Available {
			fmt.Fprintf(w, "  sidecar settled=%d pending=%d seals=", asset.Sidecar.Settled, asset.Sidecar.Pending)
			statuses := SortedSealStatuses(asset.Sidecar.SealAmountByStatus)
			for i, status := range statuses {
				if i > 0 {
					fmt.Fprint(w, ", ")
				}
				fmt.Fprintf(w, "%s:%d(%d)",
					status, asset.Sidecar.SealAmountByStatus[status], asset.Sidecar.SealCountByStatus[status])
			}
			fmt.Fprintln(w)
		}
		if asset.BTC.Available {
			fmt.Fprintf(w, "  btc main pool: %d sats in %d utxos\n", asset.BTC.Sats, asset.BTC.UTXOs)
		}
		if asset.Events.Available {
			fmt.Fprintf(w, "  events: pending withdrawals=%d age=%ds, pending mint age=%ds, max withdrawal=%d, sign latency p50=%.0fs p95=%.0fs\n",
				asset.Events.PendingWithdrawUnits, asset.Events.PendingWithdrawAgeSeconds,
				asset.Events.PendingMintAgeSeconds, asset.Events.MaxWithdrawalUnits,
				asset.Events.SignLatencyP50Seconds, asset.Events.SignLatencyP95Seconds)
		}
		for _, diff := range asset.Diffs {
			status := "ok"
			if !diff.OK {
				status = "MISMATCH"
			}
			// "lte" means the left side is a liability that the right side must cover.
			op := "=="
			if diff.Relation == RelationCovered {
				op = "<="
			}
			fmt.Fprintf(w, "  [%s] %s: %s=%d %s %s=%d delta=%d tolerance=%d\n",
				status, diff.Check, diff.LeftName, diff.Left, op, diff.RightName, diff.Right, diff.Delta, diff.Tolerance)
		}
		for _, err := range asset.Errors {
			fmt.Fprintf(w, "  ERROR %s: %s\n", asset.Asset, err)
		}
	}
}

// PushMetrics pushes a rendered metric body to a Pushgateway. The job grouping label is
// fixed ("job=rgbx-reconcile") so repeated runs replace the previous result instead of
// accumulating stale series.
func PushMetrics(ctx context.Context, pushURL, instance, body string) error {
	pushURL = strings.TrimRight(pushURL, "/")
	if !strings.Contains(pushURL, "/metrics/job/") {
		pushURL += "/metrics/job/rgbx-reconcile"
	}
	if instance = strings.TrimSpace(instance); instance != "" {
		pushURL += "/instance/" + url.PathEscape(instance)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, pushURL, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("push metrics: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return fmt.Errorf("push metrics: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}

// ---------------------------------------------------------------------------
// Prometheus text primitives
// ---------------------------------------------------------------------------

type label struct {
	Name  string
	Value string
}

func writeFamily(b *strings.Builder, name, typ, help string) {
	b.WriteString("# HELP ")
	b.WriteString(name)
	b.WriteByte(' ')
	b.WriteString(help)
	b.WriteByte('\n')
	b.WriteString("# TYPE ")
	b.WriteString(name)
	b.WriteByte(' ')
	b.WriteString(typ)
	b.WriteByte('\n')
}

func writeSample(b *strings.Builder, name string, labels []label, value float64) {
	b.WriteString(name)
	if len(labels) > 0 {
		sorted := append([]label(nil), labels...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
		b.WriteByte('{')
		for i, l := range sorted {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(l.Name)
			b.WriteString(`="`)
			b.WriteString(escapeLabel(l.Value))
			b.WriteByte('"')
		}
		b.WriteByte('}')
	}
	b.WriteByte(' ')
	b.WriteString(strconv.FormatFloat(value, 'g', -1, 64))
	b.WriteByte('\n')
}

func escapeLabel(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}

func boolFloat(v bool) float64 {
	if v {
		return 1
	}
	return 0
}

func precisionLabel(p uint32) string {
	if !rtypes.IsKnownPrecision(p) {
		return "unknown"
	}
	return strconv.FormatUint(uint64(p), 10)
}
