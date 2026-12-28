package main

import (
	"testing"
	"time"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

// TestNativeBTCWithdrawEventsPendingAndFinance covers F7: native BTC withdrawals now emit
// withdraw.locked / withdraw.broadcast with the RGB20 payload keys, so the event view tracks
// them as pending (deducting the pending amount from the chain liability) and the finance
// lifecycle pairs them with their broadcast/settled events.
func TestNativeBTCWithdrawEventsPendingAndFinance(t *testing.T) {
	const (
		burnTx = "native-btc-burn-1"
		btcTx  = "btc-native-payout-1"
		amount = int64(100_000_000)
		fee    = int64(500)
		payout = amount - fee
	)
	events := []LedgerEvent{
		ledgerEvent("withdraw.locked", 8000, map[string]any{
			"chain33_tx_hash": burnTx,
			"asset_symbol":    "BTC",
			"amount":          amount,
			"fee":             fee,
			"expected_payout": payout,
			"fee_rate":        int64(2),
		}),
		ledgerEvent("withdraw.broadcast", 8030, map[string]any{
			"chain33_tx_hash": burnTx,
			"asset_symbol":    "BTC",
			"amount":          amount,
			"fee":             fee,
			"expected_payout": payout,
			"fee_rate":        int64(2),
			"btc_txid":        btcTx,
		}),
	}

	now := time.Unix(8300, 0)
	view := ComputeEventView(events, "BTC", now)
	if view.PendingWithdrawUnits != amount {
		t.Fatalf("pending withdraw units = %d, want %d", view.PendingWithdrawUnits, amount)
	}
	if view.PendingWithdrawAgeSeconds != 300 {
		t.Fatalf("pending withdraw age = %d, want 300", view.PendingWithdrawAgeSeconds)
	}
	if view.SignLatencySamples != 1 || view.SignLatencyP50Seconds != 30 {
		t.Fatalf("sign latency = %+v, want one 30s sample", view)
	}

	// The pending amount is deducted from the BTC liability so a healthy snapshot reconciles.
	snap := Snapshot{
		Asset:  "BTC",
		Chain:  ChainView{AssetKind: uint32(rtypes.CrossChainAssetBtc), Outstanding: amount},
		BTC:    BTCView{Available: true, Sats: 0, UTXOs: 1},
		Events: EventView{Available: true, PendingWithdrawUnits: view.PendingWithdrawUnits},
	}
	if diffs := ComputeDiffs(snap, 0); !DiffsOK(diffs) {
		t.Fatalf("pending native BTC withdrawal must be deducted from liability, got %+v", diffs)
	}
	snap.Events = EventView{}
	if DiffsOK(ComputeDiffs(snap, 0)) {
		t.Fatal("without the event view the same snapshot must mismatch")
	}

	finance := ComputeFinance(events, func(txid string) (int64, error) {
		if txid != btcTx {
			t.Fatalf("unexpected txid %s", txid)
		}
		return fee, nil
	}, 50, true)
	if finance.PendingBTCPayoutSats != payout {
		t.Fatalf("pending BTC payout = %d, want %d", finance.PendingBTCPayoutSats, payout)
	}
	if len(finance.Assets) != 1 || finance.Assets[0].AssetSymbol != "BTC" ||
		finance.Assets[0].SettledWithdrawals != 0 {
		t.Fatalf("finance assets = %+v, want BTC with no settled withdrawals yet", finance.Assets)
	}
	if finance.WithdrawMiner.BTCFeeSats != fee || finance.WithdrawMiner.DerivedCount != 1 {
		t.Fatalf("withdraw miner = %+v, want derived native BTC fee %d", finance.WithdrawMiner, fee)
	}

	lcs := buildFinanceLifecycles(events)
	if len(lcs) != 1 || lcs[0].BTCTxID != btcTx || lcs[0].Payout != payout || lcs[0].Terminal != nil {
		t.Fatalf("finance lifecycle = %+v, want one pending native BTC lifecycle", lcs)
	}

	// Once settled, the lifecycle becomes terminal and fee revenue counts it.
	settled := append(append([]LedgerEvent{}, events...),
		ledgerEvent("withdraw.settled", 8100, map[string]any{
			"chain33_tx_hash": burnTx, "asset_symbol": "BTC", "btc_txid": btcTx,
		}))
	after := ComputeFinance(settled, func(string) (int64, error) { return fee, nil }, 50, true)
	if after.PendingBTCPayoutSats != 0 {
		t.Fatalf("pending payout after settle = %d, want 0", after.PendingBTCPayoutSats)
	}
	if len(after.Assets) != 1 || after.Assets[0].SettledWithdrawals != 1 || after.Assets[0].FeeRevenue != fee {
		t.Fatalf("settled native BTC asset = %+v, want 1 settled with fee %d", after.Assets, fee)
	}
}

// TestNativeBTCFinanceUsesBroadcastFeeAndPayoutAfterEarlyLocked covers finding 5: native BTC
// withdraw.locked is emitted before tx build with fee=0/expected_payout=amount; the
// withdraw.broadcast payload supplies the authoritative fee/expected payout so pending payout
// and settled fee revenue are correct.
func TestNativeBTCFinanceUsesBroadcastFeeAndPayoutAfterEarlyLocked(t *testing.T) {
	const (
		burn   = "native-btc-early-locked"
		btcTx  = "native-btc-payout-early"
		amount = int64(100_000_000)
		fee    = int64(500)
		payout = amount - fee
	)
	events := []LedgerEvent{
		ledgerEvent("withdraw.locked", 8000, map[string]any{
			"chain33_tx_hash": burn,
			"asset_symbol":    "BTC",
			"amount":          amount,
			"fee":             int64(0),
			"expected_payout": amount,
			"fee_rate":        int64(0),
		}),
		ledgerEvent("withdraw.broadcast", 8030, map[string]any{
			"chain33_tx_hash": burn,
			"asset_symbol":    "BTC",
			"amount":          amount,
			"fee":             fee,
			"expected_payout": payout,
			"fee_rate":        int64(2),
			"btc_txid":        btcTx,
		}),
	}
	derive := func(txid string) (int64, error) {
		if txid != btcTx {
			t.Fatalf("unexpected txid %s", txid)
		}
		return fee, nil
	}
	pending := ComputeFinance(events, derive, 50, true)
	if pending.PendingBTCPayoutSats != payout {
		t.Fatalf("pending BTC payout = %d, want actual payout %d", pending.PendingBTCPayoutSats, payout)
	}

	settled := append(append([]LedgerEvent{}, events...),
		ledgerEvent("withdraw.settled", 8100, map[string]any{
			"chain33_tx_hash": burn, "asset_symbol": "BTC", "btc_txid": btcTx,
		}))
	after := ComputeFinance(settled, derive, 50, true)
	if after.PendingBTCPayoutSats != 0 {
		t.Fatalf("pending payout after settle = %d, want 0", after.PendingBTCPayoutSats)
	}
	if len(after.Assets) != 1 || after.Assets[0].AssetSymbol != "BTC" ||
		after.Assets[0].FeeRevenue != fee || after.Assets[0].SettledWithdrawals != 1 {
		t.Fatalf("settled native BTC asset = %+v, want fee revenue %d", after.Assets, fee)
	}
	if after.WithdrawMiner.BTCFeeSats != fee || after.WithdrawMiner.DerivedCount != 1 {
		t.Fatalf("withdraw miner = %+v, want derived fee %d", after.WithdrawMiner, fee)
	}
}
