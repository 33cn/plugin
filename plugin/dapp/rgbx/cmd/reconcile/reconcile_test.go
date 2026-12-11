package main

import (
	"strings"
	"testing"
	"time"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

func TestComputeDiffsMatching(t *testing.T) {
	snap := Snapshot{
		Asset: "RGB20_USDT",
		Chain: ChainView{AssetKind: uint32(rtypes.CrossChainAssetRgb20), AssetTotal: 800, Minted: 800, Burned: 0, Outstanding: 800},
		Sidecar: SidecarView{
			Available:          true,
			Settled:            800,
			Pending:            200,
			SealAmountByStatus: map[string]int64{SealStatusMinted: 800, SealStatusPendingMint: 200},
		},
	}
	diffs := ComputeDiffs(snap, 0)
	if !DiffsOK(diffs) {
		t.Fatalf("expected all diffs OK, got %+v", diffs)
	}
	if CountMismatches(diffs) != 0 {
		t.Fatalf("expected 0 mismatches, got %d", CountMismatches(diffs))
	}
}

func TestComputeDiffsMismatchFixture(t *testing.T) {
	// chain says 1000 outstanding; the sidecar books 950 and its seals only hold 920.
	// Every leg should report the shortfall.
	snap := Snapshot{
		Asset: "RGB20_USDT",
		Chain: ChainView{AssetKind: uint32(rtypes.CrossChainAssetRgb20), AssetTotal: 1000, Minted: 1000, Burned: 0, Outstanding: 1000},
		Sidecar: SidecarView{
			Available:          true,
			Settled:            900,
			Pending:            50,
			SealAmountByStatus: map[string]int64{SealStatusMinted: 900, SealStatusPendingMint: 20},
		},
	}
	diffs := ComputeDiffs(snap, 0)
	if DiffsOK(diffs) {
		t.Fatal("expected mismatches")
	}
	got := map[string]Diff{}
	for _, d := range diffs {
		got[d.Check] = d
	}

	if d := got[CheckChainSupplyVsSidecar]; d.Delta != 100 || d.OK {
		t.Fatalf("%s: delta=%d ok=%t, want delta=100 ok=false", CheckChainSupplyVsSidecar, d.Delta, d.OK)
	}
	if d := got[CheckSidecarVsSeals]; d.Delta != 30 || d.OK {
		t.Fatalf("%s: delta=%d ok=%t, want delta=30 ok=false", CheckSidecarVsSeals, d.Delta, d.OK)
	}
	if d := got[CheckChainSupplyVsMintedSeals]; d.Delta != 100 || d.OK {
		t.Fatalf("%s: delta=%d ok=%t, want delta=100 ok=false", CheckChainSupplyVsMintedSeals, d.Delta, d.OK)
	}
	if d := got[CheckAssetTotalVsMinted]; d.Delta != 0 || !d.OK {
		t.Fatalf("%s: delta=%d ok=%t, want delta=0 ok=true", CheckAssetTotalVsMinted, d.Delta, d.OK)
	}
}

func TestComputeDiffsToleranceAbsorbsInFlight(t *testing.T) {
	// A withdrawal locked on chain but already consumed on the sidecar is explained by the
	// event ledger; the chain side is reduced by that amount before comparing.
	snap := Snapshot{
		Asset: "RGB20_USDT",
		Chain: ChainView{AssetKind: uint32(rtypes.CrossChainAssetRgb20), AssetTotal: 1000, Minted: 1000, Outstanding: 1000},
		Sidecar: SidecarView{
			Available:          true,
			Settled:            900,
			SealAmountByStatus: map[string]int64{SealStatusMinted: 900},
		},
		Events: EventView{Available: true, PendingWithdrawUnits: 100},
	}
	diffs := ComputeDiffs(snap, 0)
	if !DiffsOK(diffs) {
		t.Fatalf("pending withdrawal adjustment should reconcile the views, got %+v", diffs)
	}

	// The same snapshot without the event view is a real mismatch.
	snap.Events = EventView{}
	if DiffsOK(ComputeDiffs(snap, 0)) {
		t.Fatal("without the pending-withdrawal adjustment the views must not reconcile")
	}
}

func TestComputeDiffsBTCFloat(t *testing.T) {
	snap := Snapshot{
		Asset: "BTC",
		Chain: ChainView{AssetKind: uint32(rtypes.CrossChainAssetBtc), AssetTotal: 200_000_000, Minted: 200_000_000, Outstanding: 200_000_000},
		BTC:   BTCView{Available: true, Sats: 200_000_000, UTXOs: 3},
	}
	diffs := ComputeDiffs(snap, 0)
	if !DiffsOK(diffs) {
		t.Fatalf("expected BTC supply backed by the pool, got %+v", diffs)
	}

	snap.BTC.Sats = 190_000_000
	diffs = ComputeDiffs(snap, 0)
	var found bool
	for _, d := range diffs {
		if d.Check == CheckChainSupplyVsBTCFloat {
			found = true
			if d.Delta != 10_000_000 || d.OK {
				t.Fatalf("%s: delta=%d ok=%t", d.Check, d.Delta, d.OK)
			}
		}
	}
	if !found {
		t.Fatal("BTC float check missing")
	}
}

func TestComputeDiffsTolerance(t *testing.T) {
	snap := Snapshot{
		Asset:   "RGB20_USDT",
		Chain:   ChainView{AssetKind: uint32(rtypes.CrossChainAssetRgb20), AssetTotal: 1000, Minted: 1000, Outstanding: 1000},
		Sidecar: SidecarView{Available: true, Settled: 990, SealAmountByStatus: map[string]int64{SealStatusMinted: 990}},
	}
	if DiffsOK(ComputeDiffs(snap, 9)) {
		t.Fatal("10-unit deficit must not fit a 9-unit tolerance")
	}
	if !DiffsOK(ComputeDiffs(snap, 10)) {
		t.Fatal("10-unit deficit must fit a 10-unit tolerance")
	}
}

// TestComputeDiffsSidecarExceedsChain covers the other side of the tolerance band: the sidecar
// books more than the chain has minted. A negative delta outside tolerance is as much an
// incident as a shortfall, so the check must fail only if both halves of |delta| <= tolerance
// are enforced.
func TestComputeDiffsSidecarExceedsChain(t *testing.T) {
	snap := Snapshot{
		Asset: "RGB20_USDT",
		Chain: ChainView{AssetKind: uint32(rtypes.CrossChainAssetRgb20), AssetTotal: 1100, Minted: 1100, Outstanding: 1000},
		Sidecar: SidecarView{
			Available:          true,
			Settled:            1100,
			SealAmountByStatus: map[string]int64{SealStatusMinted: 1100},
		},
	}
	diffs := ComputeDiffs(snap, 0)

	var found bool
	for _, d := range diffs {
		if d.Check == CheckChainSupplyVsSidecar {
			found = true
			if d.Delta != -100 || d.OK {
				t.Fatalf("%s: delta=%d ok=%t, want delta=-100 ok=false", d.Check, d.Delta, d.OK)
			}
		}
	}
	if !found {
		t.Fatal("chain-supply check missing")
	}
	if DiffsOK(diffs) {
		t.Fatalf("a sidecar balance above the chain outstanding must not reconcile: %+v", diffs)
	}
}

func TestComputeEventView(t *testing.T) {
	now := time.Unix(10000, 0)
	events := []LedgerEvent{
		// Withdrawal A: locked, broadcast, settled.
		{Type: "withdraw.locked", OccurredAt: 9000, Payload: map[string]any{"chain33_tx_hash": "a", "asset_symbol": "USDT", "amount": int64(100)}},
		{Type: "withdraw.broadcast", OccurredAt: 9300, Payload: map[string]any{"chain33_tx_hash": "a", "asset_symbol": "USDT"}},
		{Type: "withdraw.settled", OccurredAt: 9500, Payload: map[string]any{"chain33_tx_hash": "a"}},
		// Withdrawal B: locked and still pending.
		{Type: "withdraw.locked", OccurredAt: 8000, Payload: map[string]any{"chain33_tx_hash": "b", "asset_symbol": "USDT", "amount": int64(250)}},
		// Deposit D1: settled, not minted.
		{Type: "deposit.settled", OccurredAt: 8500, Payload: map[string]any{"receive_id": "d1", "asset_symbol": "USDT", "amount": int64(40)}},
		// Deposit D2: settled then minted.
		{Type: "deposit.settled", OccurredAt: 8200, Payload: map[string]any{"receive_id": "d2", "asset_symbol": "USDT", "amount": int64(60)}},
		{Type: "deposit.minted", OccurredAt: 8300, Payload: map[string]any{"receive_id": "d2", "asset_symbol": "USDT"}},
	}

	view := ComputeEventView(events, "USDT", now)
	if view.PendingWithdrawUnits != 250 {
		t.Fatalf("pending withdraw units = %d, want 250", view.PendingWithdrawUnits)
	}
	if view.PendingWithdrawAgeSeconds != 2000 {
		t.Fatalf("pending withdraw age = %d, want 2000", view.PendingWithdrawAgeSeconds)
	}
	if view.PendingMintAgeSeconds != 1500 {
		t.Fatalf("pending mint age = %d, want 1500", view.PendingMintAgeSeconds)
	}
	if view.MaxWithdrawalUnits != 250 {
		t.Fatalf("max withdrawal = %d, want 250", view.MaxWithdrawalUnits)
	}
	if view.SignLatencySamples != 1 || view.SignLatencyP50Seconds != 300 || view.SignLatencyP95Seconds != 300 {
		t.Fatalf("latency = %+v, want one 300s sample", view)
	}

	if other := ComputeEventView(events, "BTC", now); other.PendingWithdrawUnits != 0 || other.MaxWithdrawalUnits != 0 {
		t.Fatalf("asset filter leaked: %+v", other)
	}
}

func TestPercentile(t *testing.T) {
	xs := []float64{10, 20, 30, 40, 50}
	cases := []struct {
		p    float64
		want float64
	}{{0, 10}, {0.5, 30}, {0.95, 50}, {1, 50}}
	for _, tc := range cases {
		if got := percentile(xs, tc.p); got != tc.want {
			t.Fatalf("percentile(%v)=%v, want %v", tc.p, got, tc.want)
		}
	}
}

func TestParseAssetSpec(t *testing.T) {
	if got := parseAssetSpec("RGB20_USDT=USDT"); got.chainSymbol != "RGB20_USDT" || got.sidecarSymbol != "USDT" {
		t.Fatalf("unexpected spec: %+v", got)
	}
	if got := parseAssetSpec("BTC"); got.chainSymbol != "BTC" || got.sidecarSymbol != "BTC" {
		t.Fatalf("sidecar symbol should default to the chain symbol: %+v", got)
	}
}

func TestRenderMetrics(t *testing.T) {
	report := Report{
		GeneratedAt: time.Unix(123, 0),
		Assets: []AssetReport{
			{
				Asset: "RGB20_USDT",
				Chain: ChainView{Minted: 1000, Outstanding: 1000},
				Sidecar: SidecarView{Available: true, Settled: 900, Pending: 100,
					SealAmountByStatus: map[string]int64{SealStatusMinted: 900, SealStatusPendingMint: 100},
					SealCountByStatus:  map[string]int64{SealStatusMinted: 2, SealStatusPendingMint: 1}},
				BTC:    BTCView{Available: true, Sats: 5000000, UTXOs: 2},
				Events: EventView{Available: true, PendingWithdrawAgeSeconds: 42, SignLatencySamples: 1, SignLatencyP50Seconds: 10, SignLatencyP95Seconds: 10, SignLatencyMaxSeconds: 10},
				Diffs:  []Diff{newDiff(CheckChainSupplyVsSidecar, "l", "r", 1000, 1000, 0)},
			},
			{
				// A second asset also reads the same shared BTC main pool. The float gauges
				// are bridge-wide, so they must still be emitted once (the first asset wins).
				Asset: "BTC",
				Chain: ChainView{Minted: 100, Outstanding: 100},
				BTC:   BTCView{Available: true, Sats: 7000000, UTXOs: 3},
			},
		},
	}
	body := RenderMetrics(report)
	for _, want := range []string{
		`rgbx_reconcile_diff_count{asset="RGB20_USDT",check="chain_supply_vs_sidecar"} 0`,
		`rgbx_bridge_float_sats 5e+06`,
		`rgbx_pending_withdrawal_age_seconds{asset="RGB20_USDT"} 42`,
		`rgbx_reconcile_seal_amount{asset="RGB20_USDT",status="minted"} 900`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q\n%s", want, body)
		}
	}
	if got := strings.Count(body, "\nrgbx_bridge_float_sats "); got != 1 {
		t.Fatalf("float must be emitted exactly once, got %d:\n%s", got, body)
	}
}
