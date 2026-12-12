package main

// rgbx-reconcile: a standalone, short-lived three-way reconciliation job.
//
// Usage (no monitoring stack required):
//
//	rgbx-reconcile -asset BTC -asset RGB20_USDT -chain33-rpc http://127.0.0.1:8801
//
// With the sidecar and event ledger:
//
//	rgbx-reconcile -asset RGB20_USDT \
//	  -sidecar-grpc 127.0.0.1:50051 \
//	  -gateway-url http://127.0.0.1:8099 -gateway-token "$RGBX_GATEWAY_TOKEN" \
//	  -metrics-push http://127.0.0.1:9091
//
// Exit codes: 0 = every comparison within tolerance, 1 = mismatch, 2 = a source failed.
// See monitoring/README.md for deployment and monitoring/runbooks/ for alert handling.

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

type assetSpecs []string

func (a *assetSpecs) String() string { return strings.Join(*a, ",") }

func (a *assetSpecs) Set(v string) error {
	v = strings.TrimSpace(v)
	if v == "" {
		return fmt.Errorf("empty asset")
	}
	*a = append(*a, v)
	return nil
}

type assetSpec struct {
	chainSymbol   string
	sidecarSymbol string
}

func parseAssetSpec(raw string) assetSpec {
	parts := strings.SplitN(raw, "=", 2)
	spec := assetSpec{chainSymbol: strings.TrimSpace(parts[0])}
	if len(parts) == 2 {
		spec.sidecarSymbol = strings.TrimSpace(parts[1])
	}
	if spec.sidecarSymbol == "" {
		spec.sidecarSymbol = spec.chainSymbol
	}
	return spec
}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fs := flag.NewFlagSet("rgbx-reconcile", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	assets := assetSpecs{}
	chain33RPC := fs.String("chain33-rpc", "http://127.0.0.1:8801", "chain33 JSON-RPC endpoint")
	sidecarGRPC := fs.String("sidecar-grpc", "", "RGB sidecar gRPC address (empty disables the sidecar view)")
	gatewayURL := fs.String("gateway-url", "", "consignment gateway base URL (empty disables the event view)")
	gatewayToken := fs.String("gateway-token", os.Getenv("RGBX_GATEWAY_TOKEN"), "gateway events token")
	btcRPC := fs.String("btc-rpc", "", "Bitcoin JSON-RPC URL for the main-pool float (empty disables it)")
	btcUser := fs.String("btc-user", "", "Bitcoin RPC user")
	btcPass := fs.String("btc-pass", os.Getenv("RGBX_BTC_RPC_PASS"), "Bitcoin RPC password")
	btcInsecure := fs.Bool("btc-insecure", false, "skip TLS verification for the Bitcoin RPC (self-signed signet nodes)")
	btcAsset := fs.String("btc-asset", "BTC", "asset whose TSS address holds the BTC main pool")
	tolerance := fs.Int64("tolerance", 0, "absolute tolerance, in asset minimum units, for every comparison")
	metricsPush := fs.String("metrics-push", "", "Pushgateway base URL (empty disables pushing)")
	instance := fs.String("instance", "", "Pushgateway instance label")
	reportPath := fs.String("report", "", "write the JSON report to this path")
	jsonOut := fs.Bool("json", false, "print the JSON report to stdout instead of the human summary")
	timeout := fs.Duration("timeout", 30*time.Second, "per-run timeout")
	maxEvents := fs.Int("max-events", 20000, "maximum gateway events to read")
	financeMaxTxs := fs.Int("finance-max-txs", 50, "maximum withdraw.broadcast BTC transactions whose miner fee is derived for finance metrics (0 disables derivation)")
	fs.Var(&assets, "asset", "asset to reconcile, optionally chainSymbol=sidecarSymbol (repeatable)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// With no -asset flag, reconcile the two standard bridge assets. An explicit -asset list
	// replaces the default rather than appending to it.
	if len(assets) == 0 {
		assets = assetSpecs{"BTC", "RGB20_USDT"}
	}

	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	if *btcRPC != "" {
		parsed, err := parseBTCRPCURL(*btcRPC)
		if err != nil {
			fmt.Fprintf(os.Stderr, "rgbx-reconcile: %v\n", err)
			return 2
		}
		*btcRPC = parsed
	}

	report := Report{GeneratedAt: started}

	chain := newChain33Client(*chain33RPC, *timeout)

	var sidecar *sidecarClient
	if *sidecarGRPC != "" {
		sc, err := dialSidecar(ctx, *sidecarGRPC)
		if err != nil {
			report.Errors = append(report.Errors, err.Error())
		} else {
			sidecar = sc
			defer sidecar.close()
		}
	}

	var gateway *gatewayClient
	var events []LedgerEvent
	ledgerAvailable := false
	if *gatewayURL != "" {
		gateway = newGatewayClient(*gatewayURL, *gatewayToken, *timeout)
		ev, err := gateway.events(ctx, *maxEvents)
		if err != nil {
			report.Errors = append(report.Errors, "gateway events: "+err.Error())
		} else {
			events = ev
			ledgerAvailable = true
		}
	}

	var btc *btcClient
	if *btcRPC != "" {
		btc = newBTCClient(*btcRPC, *btcUser, *btcPass, *btcInsecure, *timeout)
	}

	// The read-only Governance views are best-effort: a failed config query is recorded in
	// the report and omitted from the metric body, but it never changes the exit code.
	report.Governance = fetchGovernanceView(ctx, chain, assets)

	for _, raw := range assets {
		spec := parseAssetSpec(raw)
		if spec.chainSymbol == "" {
			continue
		}
		assetReport := reconcileAsset(ctx, chain, sidecar, events, spec, *tolerance)
		// The BTC main pool belongs to the BTC asset, whichever spec names it.
		if btc != nil && strings.EqualFold(spec.chainSymbol, *btcAsset) && assetReport.Chain.TSSAddress != "" {
			view, err := btc.listUnspent(ctx, assetReport.Chain.TSSAddress)
			if err != nil {
				assetReport.Errors = append(assetReport.Errors, "btc listunspent: "+err.Error())
			} else {
				assetReport.BTC = view
				// The float comparison depends on the pool, so recompute after filling it.
				assetReport.Diffs = ComputeDiffs(snapshotOf(assetReport, spec), *tolerance)
			}
		}
		report.Assets = append(report.Assets, assetReport)
	}

	// Finance view: the same ledger arithmetic as the demo's Finance tab. Fee derivation is
	// capped by -finance-max-txs and bounded by its own deadline so it cannot consume the
	// whole run budget before the result is pushed.
	var deriveFee TxFeeFunc
	if btc != nil && *financeMaxTxs > 0 {
		feeCtx, feeCancel := context.WithTimeout(ctx, 20*time.Second)
		defer feeCancel()
		deriveFee = func(txid string) (int64, error) { return btc.txFee(feeCtx, txid) }
	}
	finance := ComputeFinance(events, deriveFee, *financeMaxTxs, ledgerAvailable)
	// The BTC main pool is shared by the bridge; the first asset that read it wins, the
	// same choice the BTC pool metrics make.
	var poolSats int64
	var poolAvailable bool
	for _, asset := range report.Assets {
		if asset.BTC.Available {
			poolSats = asset.BTC.Sats
			poolAvailable = true
			break
		}
	}
	finance.SetMainPool(poolSats, poolAvailable)
	report.Finance = &finance

	report.DurationSeconds = time.Since(started).Seconds()
	for _, a := range report.Assets {
		report.Mismatches += CountMismatches(a.Diffs)
		report.Errors = append(report.Errors, a.Errors...)
	}
	report.OK = len(report.Errors) == 0 && report.Mismatches == 0

	if *reportPath != "" {
		if err := writeReport(*reportPath, report); err != nil {
			report.Errors = append(report.Errors, "write report: "+err.Error())
			report.OK = false
		}
	}
	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
	} else {
		WriteHuman(os.Stdout, report)
	}

	if *metricsPush != "" {
		if err := PushMetrics(ctx, *metricsPush, *instance, RenderMetrics(report)); err != nil {
			fmt.Fprintf(os.Stderr, "rgbx-reconcile: %v\n", err)
			report.OK = false
		}
	}

	if len(report.Errors) > 0 {
		return 2
	}
	if report.Mismatches > 0 {
		return 1
	}
	return 0
}

// reconcileAsset reads the chain view and, for RGB20 assets, the sidecar view and computes
// the diffs. Source failures are recorded per asset rather than aborting the whole run: a
// sidecar outage must not hide a chain-side accounting problem.
func reconcileAsset(ctx context.Context, chain *chain33Client, sidecar *sidecarClient,
	events []LedgerEvent, spec assetSpec, tolerance int64) AssetReport {

	report := AssetReport{Asset: spec.chainSymbol, ChainSymbol: spec.chainSymbol, SidecarSymbol: spec.sidecarSymbol}

	chainView, err := chain.fetchChainView(ctx, spec.chainSymbol)
	if err != nil {
		report.Errors = append(report.Errors, "chain view: "+err.Error())
	} else {
		report.Chain = chainView
	}

	// The sidecar is only meaningful for RGB20-class assets. CrossChainInfo defaults
	// AssetKind to BTC (0), so an unregistered asset is never silently treated as RGB20.
	if sidecar != nil && chainView.AssetKind == uint32(rtypes.CrossChainAssetRgb20) {
		sidecarView, err := sidecar.fetchSidecarView(ctx, spec.sidecarSymbol)
		if err != nil {
			report.Errors = append(report.Errors, "sidecar view: "+err.Error())
		} else {
			report.Sidecar = sidecarView
		}
	}

	if events != nil {
		report.Events = ComputeEventView(events, spec.chainSymbol, time.Now())
	}

	snap := snapshotOf(report, spec)
	report.Diffs = ComputeDiffs(snap, tolerance)
	return report
}

func snapshotOf(report AssetReport, spec assetSpec) Snapshot {
	return Snapshot{
		Asset:         spec.chainSymbol,
		ChainSymbol:   report.ChainSymbol,
		SidecarSymbol: report.SidecarSymbol,
		Chain:         report.Chain,
		Sidecar:       report.Sidecar,
		BTC:           report.BTC,
		Events:        report.Events,
	}
}

func writeReport(path string, report Report) error {
	dir := strings.TrimSpace(path)
	if dir == "" {
		return fmt.Errorf("empty report path")
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	return enc.Encode(report)
}
