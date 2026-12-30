package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

func ledgerEvent(typ string, at int64, payload map[string]any) LedgerEvent {
	return LedgerEvent{Type: typ, OccurredAt: at, Payload: payload}
}

func financeFixtureEvents() []LedgerEvent {
	return []LedgerEvent{
		// A: BTC withdrawal, settled.
		ledgerEvent("withdraw.locked", 100, map[string]any{
			"chain33_tx_hash": "a", "asset_symbol": "BTC", "fee": int64(1000), "amount": int64(100000), "expected_payout": int64(99000),
		}),
		ledgerEvent("withdraw.broadcast", 110, map[string]any{"chain33_tx_hash": "a", "btc_txid": "btc-a"}),
		ledgerEvent("withdraw.settled", 120, map[string]any{"chain33_tx_hash": "a"}),
		// B: RGB20 withdrawal, settled.
		ledgerEvent("withdraw.locked", 200, map[string]any{
			"chain33_tx_hash": "b", "asset_symbol": "RGB20_USDT", "fee": int64(50), "amount": int64(500), "expected_payout": int64(450),
		}),
		ledgerEvent("withdraw.broadcast", 210, map[string]any{"chain33_tx_hash": "b", "btc_txid": "btc-b"}),
		ledgerEvent("withdraw.settled", 220, map[string]any{"chain33_tx_hash": "b"}),
		// C: BTC withdrawal, refunded. Its broadcast fee still exists but its fee revenue does not.
		ledgerEvent("withdraw.locked", 300, map[string]any{
			"chain33_tx_hash": "c", "asset_symbol": "BTC", "fee": int64(200), "amount": int64(20000), "expected_payout": int64(19800),
		}),
		ledgerEvent("withdraw.broadcast", 310, map[string]any{"chain33_tx_hash": "c", "btc_txid": "btc-c"}),
		ledgerEvent("withdraw.unlocked", 320, map[string]any{"chain33_tx_hash": "c"}),
		// D: BTC withdrawal, still pending.
		ledgerEvent("withdraw.locked", 400, map[string]any{
			"chain33_tx_hash": "d", "asset_symbol": "BTC", "fee": int64(300), "amount": int64(30000), "expected_payout": int64(29700),
		}),
		// Sweeps are bridge-wide.
		ledgerEvent("sweep.completed", 500, map[string]any{"fee": int64(400), "input_value": int64(50000)}),
		ledgerEvent("sweep.completed", 510, map[string]any{"fee": int64(600), "input_value": int64(60000)}),
	}
}

func fixtureDeriveFee(txid string) (int64, error) {
	switch txid {
	case "btc-a":
		return 100, nil
	case "btc-b":
		return 200, nil
	case "btc-c":
		return 300, nil
	}
	return 0, fmt.Errorf("unknown tx %s", txid)
}

func TestComputeFinanceMatchesDemoSemantics(t *testing.T) {
	events := financeFixtureEvents()
	view := ComputeFinance(events, fixtureDeriveFee, 50, true)

	if !view.LedgerAvailable || view.Events != len(events) {
		t.Fatalf("ledger = available:%t events:%d, want true/%d", view.LedgerAvailable, view.Events, len(events))
	}

	if len(view.Assets) != 2 {
		t.Fatalf("assets = %+v, want BTC and RGB20_USDT", view.Assets)
	}
	btc, usdt := view.Assets[0], view.Assets[1]
	if btc.AssetSymbol != "BTC" || btc.SettledWithdrawals != 1 || btc.FeeRevenue != 1000 {
		t.Fatalf("BTC revenue = %+v, want one settled withdrawal with fee 1000", btc)
	}
	// Costs: btc withdrawal fees 100+300 (the refunded one still paid a fee), RGB anchor
	// 200, plus bridge-wide sweeps 1000. Revenue excludes the refunded withdrawal.
	if !btc.Comparable || !btc.CoverageAvailable || btc.CostsSats != 1600 {
		t.Fatalf("BTC costs = %+v, want 1600 sats and comparable", btc)
	}
	if want := 1000.0 / 1600.0; btc.CoverageRatio != want {
		t.Fatalf("BTC coverage = %v, want %v", btc.CoverageRatio, want)
	}
	if usdt.AssetSymbol != "RGB20_USDT" || usdt.SettledWithdrawals != 1 || usdt.FeeRevenue != 50 || usdt.Comparable {
		t.Fatalf("RGB20 revenue = %+v, want 50 min units and not comparable", usdt)
	}

	if view.Sweep.Count != 2 || view.Sweep.FeeSats != 1000 || view.Sweep.InputSats != 110000 {
		t.Fatalf("sweep = %+v", view.Sweep)
	}
	miner := view.WithdrawMiner
	if !miner.Enabled || !miner.Available || miner.DerivedCount != 3 || miner.FailedCount != 0 || miner.Truncated {
		t.Fatalf("withdraw miner = %+v", miner)
	}
	if miner.BTCFeeSats != 400 || miner.RGBFeeSats != 200 || miner.TotalFeeSats != 600 {
		t.Fatalf("withdraw miner fees = %+v, want btc=400 rgb=200 total=600", miner)
	}
	if view.PendingBTCPayoutSats != 29700 {
		t.Fatalf("pending BTC payout = %d, want 29700", view.PendingBTCPayoutSats)
	}

	view.SetMainPool(100000, true)
	if !view.FeeReserveAvailable || view.FeeReserveEstimateSats != 70300 {
		t.Fatalf("fee reserve = %+v, want 70300", view)
	}

	// Without a main pool the estimate must stay unavailable rather than guessing.
	noPool := ComputeFinance(events, fixtureDeriveFee, 50, true)
	noPool.SetMainPool(0, false)
	if noPool.FeeReserveAvailable {
		t.Fatalf("fee reserve must be unavailable without a main pool: %+v", noPool)
	}
}

func TestComputeFinanceUnavailableFeeDerivation(t *testing.T) {
	events := financeFixtureEvents()
	view := ComputeFinance(events, func(string) (int64, error) {
		return 0, fmt.Errorf("btc rpc down")
	}, 50, true)

	if view.WithdrawMiner.Available || view.WithdrawMiner.DerivedCount != 0 || view.WithdrawMiner.FailedCount != 3 {
		t.Fatalf("withdraw miner = %+v, want unavailable with 3 failures", view.WithdrawMiner)
	}
	for _, asset := range view.Assets {
		if asset.Comparable && (asset.CostsSats != 0 || asset.CoverageAvailable) {
			t.Fatalf("costs must not be guessed when derivation failed: %+v", asset)
		}
	}

	body := RenderMetrics(Report{Finance: &view})
	for _, unwanted := range []string{
		"rgbx_finance_withdraw_miner_fee_sats",
		"rgbx_finance_costs_sats",
		"rgbx_finance_coverage_ratio",
	} {
		if strings.Contains(body, unwanted) {
			t.Fatalf("%s must be omitted when derivation is unavailable:\n%s", unwanted, body)
		}
	}
	for _, want := range []string{
		`rgbx_finance_ledger_available 1`,
		`rgbx_finance_fee_revenue_min_units{asset="BTC"} 1000`,
		`rgbx_finance_sweep_cost_sats 1000`,
		`rgbx_finance_withdraw_miner_fee_failed 3`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q\n%s", want, body)
		}
	}
}

func TestComputeFinanceNilDeriver(t *testing.T) {
	view := ComputeFinance(financeFixtureEvents(), nil, 50, true)
	if view.WithdrawMiner.Available || view.WithdrawMiner.FailedCount != 3 {
		t.Fatalf("nil deriver = %+v, want unavailable with 3 failures", view.WithdrawMiner)
	}
}

func TestComputeFinanceDisabledDerivation(t *testing.T) {
	view := ComputeFinance(financeFixtureEvents(), nil, 0, true)
	if view.WithdrawMiner.Enabled || view.WithdrawMiner.Available {
		t.Fatalf("withdraw miner = %+v, want disabled and unavailable", view.WithdrawMiner)
	}
	if view.WithdrawMiner.FailedCount != 0 {
		t.Fatalf("disabled derivation must not be reported as failures: %+v", view.WithdrawMiner)
	}
	body := RenderMetrics(Report{Finance: &view})
	if !strings.Contains(body, `rgbx_finance_withdraw_miner_fee_enabled 0`) {
		t.Fatalf("enabled gauge missing:\n%s", body)
	}
	if strings.Contains(body, "rgbx_finance_withdraw_miner_fee_sats") {
		t.Fatalf("miner fee must be omitted when derivation is disabled:\n%s", body)
	}
}

func TestComputeFinanceTruncatesFeeDerivation(t *testing.T) {
	var events []LedgerEvent
	for i := 0; i < 55; i++ {
		hash := fmt.Sprintf("w%02d", i)
		txid := fmt.Sprintf("tx%02d", i)
		events = append(events,
			ledgerEvent("withdraw.locked", int64(i), map[string]any{
				"chain33_tx_hash": hash, "asset_symbol": "BTC", "fee": int64(1), "amount": int64(10), "expected_payout": int64(9),
			}),
			ledgerEvent("withdraw.broadcast", int64(i), map[string]any{"chain33_tx_hash": hash, "btc_txid": txid}),
		)
	}
	var calls int
	view := ComputeFinance(events, func(string) (int64, error) {
		calls++
		return 10, nil
	}, 50, true)

	if calls != 50 {
		t.Fatalf("derived %d fees, want the last 50 transactions", calls)
	}
	if !view.WithdrawMiner.Truncated || view.WithdrawMiner.DerivedCount != 50 {
		t.Fatalf("withdraw miner = %+v, want truncated with 50 derived", view.WithdrawMiner)
	}
}

func TestComputeFinanceLedgerUnavailable(t *testing.T) {
	view := ComputeFinance(financeFixtureEvents(), fixtureDeriveFee, 50, false)
	if view.LedgerAvailable || view.Events != 0 || len(view.Assets) != 0 {
		t.Fatalf("unavailable ledger must not aggregate: %+v", view)
	}
	body := RenderMetrics(Report{Finance: &view})
	if !strings.Contains(body, `rgbx_finance_ledger_available 0`) {
		t.Fatalf("availability gauge missing:\n%s", body)
	}
	if strings.Contains(body, "rgbx_finance_fee_revenue_min_units") {
		t.Fatalf("revenue must be omitted when the ledger is unavailable:\n%s", body)
	}
}

func TestRenderFinanceMetricsMarksDerived(t *testing.T) {
	view := ComputeFinance(financeFixtureEvents(), fixtureDeriveFee, 50, true)
	view.SetMainPool(100000, true)
	body := RenderMetrics(Report{Finance: &view})

	for _, want := range []string{
		`rgbx_finance_ledger_available 1`,
		`rgbx_finance_ledger_events 12`,
		`rgbx_finance_fee_revenue_min_units{asset="BTC"} 1000`,
		`rgbx_finance_fee_revenue_min_units{asset="RGB20_USDT"} 50`,
		`rgbx_finance_settled_withdrawals{asset="BTC"} 1`,
		`rgbx_finance_sweep_count 2`,
		`rgbx_finance_sweep_cost_sats 1000`,
		`rgbx_finance_sweep_input_sats 110000`,
		`rgbx_finance_withdraw_miner_fee_enabled 1`,
		`rgbx_finance_withdraw_miner_fee_derived 3`,
		`rgbx_finance_withdraw_miner_fee_failed 0`,
		`rgbx_finance_withdraw_miner_fee_truncated 0`,
		`rgbx_finance_withdraw_miner_fee_sats{kind="btc"} 400`,
		`rgbx_finance_withdraw_miner_fee_sats{kind="rgb"} 200`,
		`rgbx_finance_costs_sats{asset="BTC"} 1600`,
		`rgbx_finance_coverage_ratio{asset="BTC"} 0.625`,
		`rgbx_finance_pending_btc_payout_sats 29700`,
		`rgbx_finance_fee_reserve_estimate_sats 70300`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q\n%s", want, body)
		}
	}
	for _, family := range []string{
		"rgbx_finance_fee_revenue_min_units",
		"rgbx_finance_sweep_cost_sats",
		"rgbx_finance_withdraw_miner_fee_sats",
		"rgbx_finance_costs_sats",
		"rgbx_finance_coverage_ratio",
		"rgbx_finance_pending_btc_payout_sats",
		"rgbx_finance_fee_reserve_estimate_sats",
	} {
		help := "# HELP " + family + " "
		idx := strings.Index(body, help)
		if idx < 0 {
			t.Fatalf("missing HELP for %s:\n%s", family, body)
		}
		line := body[idx+len(help):]
		if end := strings.IndexByte(line, '\n'); end >= 0 {
			line = line[:end]
		}
		if !strings.Contains(strings.ToLower(line), "derived") {
			t.Fatalf("%s HELP must say derived: %q", family, line)
		}
	}
	if strings.Contains(body, "NaN") || strings.Contains(body, "Inf") {
		t.Fatalf("metrics contain a non-finite value:\n%s", body)
	}
}

func TestRenderGovernanceMetrics(t *testing.T) {
	view := &GovernanceView{
		Configs: []GovernanceConfig{
			{
				Scope:                   "",
				Available:               true,
				Configured:              true,
				PendingActivationHeight: 500,
				WithdrawFeeMinUnits:     7,
				Config: &rtypes.BridgeConfigApply{
					LimitsEnabled:                  true,
					PauseWithdraw:                  true,
					MaxPerTx:                       100,
					MaxPerWindow1H:                 200,
					MaxPerWindow24H:                300,
					MaxMintPerWindow:               400,
					LargeDepositThreshold:          500,
					LargeDepositExtraConfirmations: 6,
					WithdrawMaxFeeRateSatPerVbyte:  10,
					Rgb20WithdrawFeeLockVbytes:     200,
				},
			},
			{Scope: "RGB20_USDT", Available: false, Error: "query failed"},
		},
		CrossChain: []GovernanceCrossChain{
			{
				Asset:     "BTC",
				Available: true,
				Info: &rtypes.CrossChainInfo{
					AssetSymbol:   "BTC",
					WrappedSymbol: "XBTC",
					TssAddress:    "tb1qexample",
					AssetKind:     0,
					Precision:     8,
				},
			},
			{Asset: "RGB20_USDT", Available: false, Error: "query failed"},
		},
	}
	body := RenderMetrics(Report{Governance: view})

	for _, want := range []string{
		`rgbx_governance_effective_config_available{scope=""} 1`,
		`rgbx_governance_effective_config_available{scope="RGB20_USDT"} 0`,
		`rgbx_governance_effective_config{field="configured",scope=""} 1`,
		`rgbx_governance_effective_config{field="pending_activation_height",scope=""} 500`,
		`rgbx_governance_effective_config{field="pause_withdraw",scope=""} 1`,
		`rgbx_governance_effective_config{field="max_per_tx",scope=""} 100`,
		`rgbx_governance_effective_config{field="withdraw_fee_min_units",scope=""} 7`,
		`rgbx_governance_crosschain_available{asset="BTC"} 1`,
		`rgbx_governance_crosschain_available{asset="RGB20_USDT"} 0`,
		`rgbx_governance_crosschain{asset="BTC",field="asset_kind"} 0`,
		`rgbx_governance_crosschain{asset="BTC",field="precision"} 8`,
		`rgbx_governance_crosschain_info{asset="BTC",asset_symbol="BTC",tss_address="tb1qexample",wrapped_symbol="XBTC"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("governance metrics missing %q\n%s", want, body)
		}
	}
	if strings.Contains(body, "NaN") {
		t.Fatalf("governance metrics contain NaN:\n%s", body)
	}
}

func TestGatewayEventsStartsNearNewest(t *testing.T) {
	var gotCursor string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics":
			fmt.Fprint(w, "# HELP rgb_gateway_event_last_seq highest sequence\nrgb_gateway_event_last_seq 1000\n")
		case "/bridge/events":
			gotCursor = r.URL.Query().Get("cursor")
			if auth := r.Header.Get("Authorization"); auth != "Bearer token" {
				t.Errorf("authorization = %q", auth)
			}
			fmt.Fprint(w, `{"events":[],"next_cursor":1000,"has_more":false}`)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	client := newGatewayClient(srv.URL, "token", 5*time.Second)
	if _, err := client.events(context.Background(), 100); err != nil {
		t.Fatalf("events: %v", err)
	}
	if gotCursor != "900" {
		t.Fatalf("cursor = %q, want 900 (last 100 of 1000)", gotCursor)
	}
}

func TestBTCTxFee(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		var txid string
		_ = json.Unmarshal(req.Params[0], &txid)
		calls = append(calls, txid)
		w.Header().Set("Content-Type", "application/json")
		switch txid {
		case "child":
			fmt.Fprint(w, `{"result":{"txid":"child","vin":[{"txid":"parent","vout":0}],"vout":[{"n":0,"value":0.00009}]},"error":null}`)
		case "parent":
			fmt.Fprint(w, `{"result":{"txid":"parent","vout":[{"n":0,"value":0.0001}]},"error":null}`)
		default:
			fmt.Fprintf(w, `{"result":null,"error":{"code":-5,"message":"not found"}}`)
		}
	}))
	defer srv.Close()

	client := newBTCClient(srv.URL, "", "", false, 5e9)
	fee, err := client.txFee(context.Background(), "child")
	if err != nil {
		t.Fatalf("txFee: %v", err)
	}
	if fee != 1000 {
		t.Fatalf("fee = %d, want 1000", fee)
	}
	if len(calls) != 2 || calls[0] != "child" || calls[1] != "parent" {
		t.Fatalf("rpc calls = %#v, want child then parent", calls)
	}
}
