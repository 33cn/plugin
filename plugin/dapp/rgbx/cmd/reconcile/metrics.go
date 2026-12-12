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
	GeneratedAt     time.Time     `json:"generated_at"`
	DurationSeconds float64       `json:"duration_seconds"`
	Assets          []AssetReport `json:"assets"`
	Errors          []string      `json:"errors,omitempty"`
	Mismatches      int           `json:"mismatches"`
	OK              bool          `json:"ok"`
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

	return b.String()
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
