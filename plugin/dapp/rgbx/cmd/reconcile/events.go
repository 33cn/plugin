package main

// Event-ledger aggregation.
//
// The gateway keeps an append-only audit ledger (GET /bridge/events). The events carry the
// wall-clock timestamps that the chain and the sidecar do not: when a withdrawal was locked,
// when it was broadcast/settled, when a deposit settled, when it minted. The reconcile job
// turns those timestamps into the age and latency signals used by the alert rules.
//
// This file is pure: it takes decoded events and returns an EventView, so the arithmetic can
// be tested with fixtures.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"time"
)

// LedgerEvent is one event from the gateway ledger. Payload is decoded with json.Number so
// large asset amounts do not lose precision through float64.
type LedgerEvent struct {
	Seq        int64          `json:"seq"`
	ID         string         `json:"id"`
	Type       string         `json:"type"`
	OccurredAt int64          `json:"occurred_at"`
	Payload    map[string]any `json:"payload,omitempty"`
}

// DecodeLedgerEvents decodes a gateway event page, preserving integer precision.
func DecodeLedgerEvents(raw []byte) ([]LedgerEvent, error) {
	var page struct {
		Events []LedgerEvent `json:"events"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&page); err != nil {
		return nil, err
	}
	return page.Events, nil
}

// eventPayloadInt reads an integer from an event payload. JSON numbers decoded with
// UseNumber arrive as json.Number; tests may supply plain int64.
func eventPayloadInt(ev LedgerEvent, key string) (int64, bool) {
	v, ok := ev.Payload[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case int64:
		return n, true
	case int:
		return int64(n), true
	case int32:
		return int64(n), true
	case float64:
		return int64(n), true
	case string:
		var out int64
		if _, err := fmt.Sscan(n, &out); err != nil {
			return 0, false
		}
		return out, true
	}
	return 0, false
}

func eventPayloadString(ev LedgerEvent, key string) string {
	v, ok := ev.Payload[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// withdrawalState tracks one withdrawal from lock to its terminal event.
type withdrawalState struct {
	amount      int64
	lockedAt    int64
	broadcastAt int64
	terminal    bool
}

// ComputeEventView aggregates events for one asset. An empty asset matches every event.
//
// Withdrawals are paired by chain33_tx_hash and deposits by receive_id. A withdrawal is
// pending until withdraw.settled or withdraw.unlocked; a deposit is pending until
// deposit.minted or deposit.rejected. Age is measured against now, so an old terminal
// event never contributes.
func ComputeEventView(events []LedgerEvent, asset string, now time.Time) EventView {
	view := EventView{Available: true}
	if now.IsZero() {
		now = time.Now()
	}

	withdrawals := make(map[string]*withdrawalState)
	// Deposits are keyed by receive_id; the value is the settle time.
	pendingMints := make(map[string]int64)

	for _, ev := range events {
		evAsset := eventPayloadString(ev, "asset_symbol")
		if asset != "" && evAsset != "" && evAsset != asset {
			continue
		}
		switch ev.Type {
		case "withdraw.locked":
			hash := eventPayloadString(ev, "chain33_tx_hash")
			if hash == "" {
				continue
			}
			amount, _ := eventPayloadInt(ev, "amount")
			withdrawals[hash] = &withdrawalState{
				amount:   amount,
				lockedAt: ev.OccurredAt,
			}
			if amount > view.MaxWithdrawalUnits {
				view.MaxWithdrawalUnits = amount
			}
		case "withdraw.broadcast":
			hash := eventPayloadString(ev, "chain33_tx_hash")
			if w, ok := withdrawals[hash]; ok && w.broadcastAt == 0 {
				w.broadcastAt = ev.OccurredAt
			}
		case "withdraw.settled", "withdraw.unlocked":
			hash := eventPayloadString(ev, "chain33_tx_hash")
			if w, ok := withdrawals[hash]; ok {
				w.terminal = true
			}
		case "deposit.settled":
			id := eventPayloadString(ev, "receive_id")
			if id == "" {
				continue
			}
			if _, ok := pendingMints[id]; !ok {
				pendingMints[id] = ev.OccurredAt
			}
		case "deposit.minted", "deposit.rejected":
			id := eventPayloadString(ev, "receive_id")
			delete(pendingMints, id)
		}
	}

	var latency []float64
	for _, w := range withdrawals {
		if w.terminal {
			continue
		}
		view.PendingWithdrawUnits += w.amount
		if age := now.Unix() - w.lockedAt; age > view.PendingWithdrawAgeSeconds {
			view.PendingWithdrawAgeSeconds = age
		}
		if w.broadcastAt > w.lockedAt {
			latency = append(latency, float64(w.broadcastAt-w.lockedAt))
		}
	}
	// A broadcast that later settled is still useful latency evidence; collect it above
	// only for non-terminal withdrawals, so add the terminal ones separately.
	for _, w := range withdrawals {
		if !w.terminal || w.broadcastAt <= w.lockedAt {
			continue
		}
		latency = append(latency, float64(w.broadcastAt-w.lockedAt))
	}

	for _, settledAt := range pendingMints {
		if age := now.Unix() - settledAt; age > view.PendingMintAgeSeconds {
			view.PendingMintAgeSeconds = age
		}
	}

	if len(latency) > 0 {
		sort.Float64s(latency)
		view.SignLatencySamples = len(latency)
		view.SignLatencyP50Seconds = percentile(latency, 0.50)
		view.SignLatencyP95Seconds = percentile(latency, 0.95)
		view.SignLatencyMaxSeconds = latency[len(latency)-1]
	}

	// Clamp negative ages: a clock step backwards must not raise a false timeout alert.
	if view.PendingWithdrawAgeSeconds < 0 {
		view.PendingWithdrawAgeSeconds = 0
	}
	if view.PendingMintAgeSeconds < 0 {
		view.PendingMintAgeSeconds = 0
	}
	return view
}

// percentile returns the nearest-rank percentile of a sorted slice.
func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if p <= 0 {
		return sorted[0]
	}
	if p >= 1 {
		return sorted[len(sorted)-1]
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}
