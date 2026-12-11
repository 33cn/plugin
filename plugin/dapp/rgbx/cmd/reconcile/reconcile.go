package main

// Three-way reconciliation of the RGB bridge books.
//
// The bridge keeps the same value in three places that are updated by different processes:
//
//   - chain view   (user liabilities): the rgbx executor's operation ledger on chain33.
//     Minted - burned is the wrapped supply the bridge still owes to holders.
//   - sidecar view (sidecar ledger): the RGB sidecar's settled/pending balance and the
//     seals (RGB UTXOs) it can spend.
//   - on-chain view (BTC assets/UTXOs): the BTC main pool UTXOs held at the asset's TSS
//     address, plus the BTC value locked in non-consumed RGB seals.
//
// A difference between any two views that cannot be explained by work in flight is an
// accounting incident: either the bridge minted more than it backs, or it lost track of a
// seal. This file contains only the pure comparison logic so it can be unit-tested with
// fixtures; the clients that fill a Snapshot live in sources.go.

import (
	"sort"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

// Check names are stable identifiers: they are used as metric labels and in the JSON report.
const (
	CheckAssetTotalVsMinted       = "asset_total_vs_minted"
	CheckChainSupplyVsSidecar     = "chain_supply_vs_sidecar"
	CheckSidecarVsSeals           = "sidecar_vs_seals"
	CheckChainSupplyVsMintedSeals = "chain_supply_vs_minted_seals"
	CheckChainSupplyVsBTCFloat    = "chain_supply_vs_btc_float"
)

// Seal statuses reported by the sidecar (rgb_sidecar.proto, ListSeals).
const (
	SealStatusMinted      = "minted"
	SealStatusPendingMint = "pending-mint"
	SealStatusConsumed    = "consumed"
)

// ChainView is the rgbx executor's view, read through Chain33.Query.
type ChainView struct {
	Symbol      string `json:"symbol,omitempty"`
	AssetKind   uint32 `json:"asset_kind"`
	AssetTotal  int64  `json:"asset_total"`
	Minted      int64  `json:"minted"`
	Burned      int64  `json:"burned"`
	Outstanding int64  `json:"outstanding"`
	TSSAddress  string `json:"tss_address,omitempty"`
}

// SidecarView is the sidecar's ledger: the balance it books plus the seals it can spend.
type SidecarView struct {
	Available          bool             `json:"available"`
	Symbol             string           `json:"symbol,omitempty"`
	Settled            int64            `json:"settled"`
	Pending            int64            `json:"pending"`
	SealAmountByStatus map[string]int64 `json:"seal_amount_by_status,omitempty"`
	SealCountByStatus  map[string]int64 `json:"seal_count_by_status,omitempty"`
	// SealBTCValueSats is the dust carried by seals that are not consumed. It is the BTC
	// float the RGB side can move without touching the main pool.
	SealBTCValueSats int64 `json:"seal_btc_value_sats"`
}

// Total is the sidecar balance including work not yet minted on chain.
func (s SidecarView) Total() int64 { return s.Settled + s.Pending }

// SealAmount sums the asset amount of the named seal statuses.
func (s SidecarView) SealAmount(statuses ...string) int64 {
	var out int64
	for _, status := range statuses {
		out += s.SealAmountByStatus[status]
	}
	return out
}

// SealCount sums the number of seals with the named statuses.
func (s SidecarView) SealCount(statuses ...string) int64 {
	var out int64
	for _, status := range statuses {
		out += s.SealCountByStatus[status]
	}
	return out
}

// BTCView is the on-chain BTC main pool at the asset's TSS address.
type BTCView struct {
	Available bool  `json:"available"`
	Sats      int64 `json:"sats"`
	UTXOs     int64 `json:"utxos"`
}

// EventView is derived from the gateway's append-only event ledger. It covers the signals
// the chain and the sidecar do not expose as timestamps: how long a withdrawal has been
// waiting, how long a settled deposit has been waiting to be minted, the largest single
// withdrawal, and how long signing took.
type EventView struct {
	Available                 bool    `json:"available"`
	PendingWithdrawUnits      int64   `json:"pending_withdraw_units"`
	PendingWithdrawAgeSeconds int64   `json:"pending_withdraw_age_seconds"`
	PendingMintAgeSeconds     int64   `json:"pending_mint_age_seconds"`
	MaxWithdrawalUnits        int64   `json:"max_withdrawal_units"`
	SignLatencyP50Seconds     float64 `json:"sign_latency_p50_seconds"`
	SignLatencyP95Seconds     float64 `json:"sign_latency_p95_seconds"`
	SignLatencyMaxSeconds     float64 `json:"sign_latency_max_seconds"`
	SignLatencySamples        int     `json:"sign_latency_samples"`
}

// Snapshot is one asset's three views at a point in time.
type Snapshot struct {
	Asset         string      `json:"asset"`
	ChainSymbol   string      `json:"chain_symbol,omitempty"`
	SidecarSymbol string      `json:"sidecar_symbol,omitempty"`
	Chain         ChainView   `json:"chain"`
	Sidecar       SidecarView `json:"sidecar"`
	BTC           BTCView     `json:"btc,omitempty"`
	Events        EventView   `json:"events,omitempty"`
}

// Diff is one comparison. Delta is Left - Right. OK means |Delta| <= Tolerance.
type Diff struct {
	Check     string `json:"check"`
	LeftName  string `json:"left_name"`
	RightName string `json:"right_name"`
	Left      int64  `json:"left"`
	Right     int64  `json:"right"`
	Delta     int64  `json:"delta"`
	Tolerance int64  `json:"tolerance"`
	OK        bool   `json:"ok"`
}

func newDiff(check, leftName, rightName string, left, right, tolerance int64) Diff {
	delta := left - right
	if tolerance < 0 {
		tolerance = 0
	}
	ok := delta <= tolerance && delta >= -tolerance
	return Diff{
		Check:     check,
		LeftName:  leftName,
		RightName: rightName,
		Left:      left,
		Right:     right,
		Delta:     delta,
		Tolerance: tolerance,
		OK:        ok,
	}
}

// ComputeDiffs compares the three views.
//
// Pending withdrawals are still counted in the chain's outstanding supply (the executor
// only burns on settlement) while the sidecar has already consumed their seals. The chain
// side of the comparison is therefore reduced by the amount the event ledger shows as
// locked-but-not-settled. Without the event ledger, pass zero and accept a larger
// tolerance during in-flight withdrawals.
func ComputeDiffs(snap Snapshot, tolerance int64) []Diff {
	diffs := make([]Diff, 0, 5)

	// The asset record records the issued total; the operation ledger records what has
	// actually been minted. Only compare when the asset record was actually read: a missing
	// record is indistinguishable from a symbol-spelling mismatch and must not raise a
	// false incident.
	if snap.Chain.AssetTotal > 0 {
		diffs = append(diffs, newDiff(
			CheckAssetTotalVsMinted,
			"asset.total",
			"operation.minted",
			snap.Chain.AssetTotal,
			snap.Chain.Minted,
			tolerance,
		))
	}

	if snap.Sidecar.Available {
		expectedChain := snap.Chain.Outstanding - snap.Events.PendingWithdrawUnits
		// The chain's outstanding supply is what the bridge has minted; the sidecar's
		// settled balance is the same value after allowing for withdrawals that are still
		// locked on chain. Pending sidecar balance is work in flight and is checked
		// against the seals below.
		sidecarSettled := snap.Sidecar.Settled
		sealMinted := snap.Sidecar.SealAmount(SealStatusMinted)
		sealLive := sealMinted + snap.Sidecar.SealAmount(SealStatusPendingMint)

		diffs = append(diffs, newDiff(
			CheckChainSupplyVsSidecar,
			"chain.outstanding - pending_withdrawals",
			"sidecar.settled",
			expectedChain,
			sidecarSettled,
			tolerance,
		))
		diffs = append(diffs, newDiff(
			CheckSidecarVsSeals,
			"sidecar.settled + sidecar.pending",
			"seals.minted + seals.pending_mint",
			snap.Sidecar.Total(),
			sealLive,
			tolerance,
		))
		// A pending-mint seal is a deposit the sidecar already settled but the chain has
		// not minted yet. It is not part of the chain's outstanding supply, so the backing
		// check uses only minted seals.
		diffs = append(diffs, newDiff(
			CheckChainSupplyVsMintedSeals,
			"chain.outstanding - pending_withdrawals",
			"seals.minted",
			expectedChain,
			sealMinted,
			tolerance,
		))
	}

	// BTC-class assets are 1:1 with sats (precision 8), so the wrapped supply must be
	// backed by the main pool UTXOs. RGB20 assets are not backed by BTC value and are
	// checked above instead.
	if snap.BTC.Available && snap.Chain.AssetKind == uint32(rtypes.CrossChainAssetBtc) {
		diffs = append(diffs, newDiff(
			CheckChainSupplyVsBTCFloat,
			"chain.outstanding",
			"btc.main_pool_sats",
			snap.Chain.Outstanding,
			snap.BTC.Sats,
			tolerance,
		))
	}

	return diffs
}

// DiffsOK reports whether every comparison is within tolerance.
func DiffsOK(diffs []Diff) bool {
	for _, d := range diffs {
		if !d.OK {
			return false
		}
	}
	return true
}

// CountMismatches returns how many comparisons are out of tolerance.
func CountMismatches(diffs []Diff) int {
	n := 0
	for _, d := range diffs {
		if !d.OK {
			n++
		}
	}
	return n
}

// SortedSealStatuses returns the statuses present in the map, sorted, so metric and report
// output is deterministic.
func SortedSealStatuses(m map[string]int64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
