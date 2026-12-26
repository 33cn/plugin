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

// ChainView is the rgbx executor's view, read through Chain33.Query. Every amount is in the
// asset's minimum units (for BTC assets, that is satoshis).
type ChainView struct {
	Symbol      string `json:"symbol,omitempty"`
	AssetKind   uint32 `json:"asset_kind"`
	AssetTotal  int64  `json:"asset_total"`
	Minted      int64  `json:"minted"`
	Burned      int64  `json:"burned"`
	Outstanding int64  `json:"outstanding"`
	Precision   uint32 `json:"precision"`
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
	// SealBTCValueSats is the dust carried by seals that are not consumed. It is reported for
	// completeness only: dust cannot fund a payout, so it is not counted as backing.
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

// Relations a Diff can have.
const (
	// RelationEqual requires |Left - Right| <= Tolerance: the two sides book the same value.
	RelationEqual = "eq"
	// RelationCovered requires Left <= Right + Tolerance: Right is the backing that must cover
	// the liability on the Left. A surplus on the Right is not an incident.
	RelationCovered = "lte"
)

// Diff is one comparison. Delta is Left - Right.
type Diff struct {
	Check     string `json:"check"`
	Relation  string `json:"relation"`
	LeftName  string `json:"left_name"`
	RightName string `json:"right_name"`
	Left      int64  `json:"left"`
	Right     int64  `json:"right"`
	Delta     int64  `json:"delta"`
	Tolerance int64  `json:"tolerance"`
	OK        bool   `json:"ok"`
}

// newDiff compares two sides that must book the same value.
func newDiff(check, leftName, rightName string, left, right, tolerance int64) Diff {
	delta := left - right
	if tolerance < 0 {
		tolerance = 0
	}
	ok := delta <= tolerance && delta >= -tolerance
	return Diff{
		Check:     check,
		Relation:  RelationEqual,
		LeftName:  leftName,
		RightName: rightName,
		Left:      left,
		Right:     right,
		Delta:     delta,
		Tolerance: tolerance,
		OK:        ok,
	}
}

// newCoverage compares a liability (left) against the backing that must cover it (right). Being
// over-backed is normal float, not an incident; being under-backed is.
func newCoverage(check, leftName, rightName string, liability, backing, tolerance int64) Diff {
	delta := liability - backing
	if tolerance < 0 {
		tolerance = 0
	}
	return Diff{
		Check:     check,
		Relation:  RelationCovered,
		LeftName:  leftName,
		RightName: rightName,
		Left:      liability,
		Right:     backing,
		Delta:     delta,
		Tolerance: tolerance,
		OK:        delta <= tolerance,
	}
}

// ComputeDiffs compares the three views.
//
// The chain ledger records the bridge's liability (the wrapped supply it owes); the sidecar
// ledger and the BTC pool record what the bridge holds. Those two sides are not the same
// number even in a healthy bridge: the treasury also carries float that backs no wrapped
// token (issuance held by the bridge, change seals from deposits and withdrawals, operator
// capital). The liability checks are therefore **coverage** checks: the backing must be at
// least the liability, and a surplus is normal. Only the sidecar-ledger-vs-seals check is an
// equality, because both sides are the same bookkeeping and must agree exactly.
//
// Pending withdrawals are still counted in the chain's outstanding supply (the executor
// only burns on settlement) while the sidecar has already consumed their seals and the BTC
// payout has left the main pool. The liability side is therefore reduced by the amount the
// event ledger shows as locked-but-not-settled. Without the event ledger, pass zero and
// accept a larger tolerance during in-flight withdrawals.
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
		// What the bridge still owes after excluding withdrawals that are already being (or
		// have just been) paid out but whose chain burn has not landed yet.
		liability := snap.Chain.Outstanding - snap.Events.PendingWithdrawUnits
		sealMinted := snap.Sidecar.SealAmount(SealStatusMinted)
		sealLive := sealMinted + snap.Sidecar.SealAmount(SealStatusPendingMint)

		diffs = append(diffs, newCoverage(
			CheckChainSupplyVsSidecar,
			"chain.outstanding - pending_withdrawals",
			"sidecar.settled + sidecar.pending",
			liability,
			snap.Sidecar.Total(),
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
		diffs = append(diffs, newCoverage(
			CheckChainSupplyVsMintedSeals,
			"chain.outstanding - pending_withdrawals",
			"seals.minted",
			liability,
			sealMinted,
			tolerance,
		))
	}

	// BTC-class assets are 1:1 with sats (precision 8), so the wrapped supply must be
	// covered by the main pool UTXOs. RGB20 assets are not backed by BTC value and are
	// checked above instead. Seal dust is not part of the float: it cannot fund a payout.
	if snap.BTC.Available && snap.Chain.AssetKind == uint32(rtypes.CrossChainAssetBtc) {
		diffs = append(diffs, newCoverage(
			CheckChainSupplyVsBTCFloat,
			"chain.outstanding - pending_withdrawals",
			"btc.main_pool_sats",
			snap.Chain.Outstanding-snap.Events.PendingWithdrawUnits,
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
