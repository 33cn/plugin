package main

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ledgerStore caches the gateway's append-only event ledger. The ledger is the only source for
// withdrawal fees, sweep costs and bridge audit facts that are not on chain.
type ledgerStore struct {
	mu         sync.Mutex
	at         time.Time
	events     []ledgerEvent
	lastCursor int64
	err        error
}

var errLedgerUnavailable = fmt.Errorf("gateway event ledger is not configured (set gateway.eventsToken or gateway.bridgeToken)")

func (c *Config) ledgerToken() string {
	if strings.TrimSpace(c.Gateway.EventsToken) != "" {
		return c.Gateway.EventsToken
	}
	return c.Gateway.BridgeToken
}

func (c *Config) gatewayToken() string {
	if strings.TrimSpace(c.Gateway.EventsToken) != "" {
		return c.Gateway.EventsToken
	}
	return c.Gateway.BridgeToken
}

// ledgerEvents loads at most cfg.Ops.MaxEvents events (oldest first) and caches them for 15s.
func (a *app) ledgerEvents(ctx context.Context) ([]ledgerEvent, int64, error) {
	token := a.cfg.ledgerToken()
	if token == "" {
		return nil, 0, errLedgerUnavailable
	}
	a.ledger.mu.Lock()
	defer a.ledger.mu.Unlock()
	if !a.ledger.at.IsZero() && time.Since(a.ledger.at) < 15*time.Second {
		return a.ledger.events, a.ledger.lastCursor, a.ledger.err
	}

	max := a.cfg.Ops.MaxEvents
	if max <= 0 {
		max = 5000
	}
	// The ledger API only pages forward. Use the gateway's last-seq metric to start near the
	// newest events instead of always replaying from seq 0; fall back to 0 when unavailable.
	start := int64(0)
	if raw, err := a.gateway.metrics(ctx, a.cfg.Gateway.MetricsURL); err == nil {
		if last, ok := metricValue(raw, "rgb_gateway_event_last_seq"); ok && last > int64(max) {
			start = last - int64(max)
		}
	}
	cursor := start
	var events []ledgerEvent
	for len(events) < max {
		limit := 1000
		if remaining := max - len(events); remaining < limit {
			limit = remaining
		}
		page, err := a.gateway.events(ctx, token, cursor, limit)
		if err != nil {
			a.ledger.at = time.Now()
			a.ledger.events = events
			a.ledger.lastCursor = cursor
			a.ledger.err = err
			return events, cursor, err
		}
		events = append(events, page.Events...)
		cursor = page.NextCursor
		if !page.HasMore || len(page.Events) == 0 {
			break
		}
		if len(events) >= max {
			break
		}
	}
	a.ledger.at = time.Now()
	a.ledger.events = events
	a.ledger.lastCursor = cursor
	a.ledger.err = nil
	return events, cursor, nil
}

func metricValue(raw, name string) (int64, bool) {
	for _, s := range parseMetrics(raw) {
		if s.Name != name {
			continue
		}
		v, err := strconv.ParseInt(s.Value, 10, 64)
		if err == nil {
			return v, true
		}
	}
	return 0, false
}

func payloadString(e ledgerEvent, key string) string {
	v, ok := e.Payload[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func payloadInt(e ledgerEvent, key string) (int64, bool) {
	v, ok := e.Payload[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case int64:
		return n, true
	case int32:
		return int64(n), true
	case float64:
		return int64(n), true
	case int:
		return int64(n), true
	case string:
		var out int64
		if _, err := fmt.Sscan(n, &out); err == nil {
			return out, true
		}
	}
	if num, ok := v.(interface{ Int64() (int64, error) }); ok {
		if n, err := num.Int64(); err == nil {
			return n, true
		}
	}
	return 0, false
}

// filterEvents keeps events matching an exact type and/or a substring of the serialized event.
func filterEvents(events []ledgerEvent, typ, contains string) []ledgerEvent {
	typ = strings.TrimSpace(typ)
	contains = strings.ToLower(strings.TrimSpace(contains))
	var out []ledgerEvent
	for _, e := range events {
		if typ != "" && e.Type != typ {
			continue
		}
		if contains != "" && !strings.Contains(strings.ToLower(fmt.Sprintf("%+v", e.Payload)), contains) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// latestEvents returns the last n events, oldest first.
func latestEvents(events []ledgerEvent, n int) []ledgerEvent {
	if n <= 0 || n > len(events) {
		n = len(events)
	}
	if n == 0 {
		return nil
	}
	return events[len(events)-n:]
}

// withdrawLifecycle pairs withdraw.locked events with their terminal events by chain33_tx_hash.
type withdrawLifecycle struct {
	Locked     ledgerEvent
	Terminal   *ledgerEvent // withdraw.settled or withdraw.unlocked
	Asset      string
	Fee        int64
	Amount     int64
	Payout     int64
	FeeRate    int64
	BTCTxID    string
	TerminalAt string
}

func buildWithdrawLifecycles(events []ledgerEvent) ([]withdrawLifecycle, map[string]int) {
	index := map[string]int{}
	var out []withdrawLifecycle
	for _, e := range events {
		tx := payloadString(e, "chain33_tx_hash")
		if tx == "" {
			continue
		}
		switch e.Type {
		case "withdraw.locked":
			lc := withdrawLifecycle{Locked: e, Asset: payloadString(e, "asset_symbol")}
			lc.Fee, _ = payloadInt(e, "fee")
			lc.Amount, _ = payloadInt(e, "amount")
			lc.Payout, _ = payloadInt(e, "expected_payout")
			lc.FeeRate, _ = payloadInt(e, "fee_rate")
			index[tx] = len(out)
			out = append(out, lc)
		case "withdraw.broadcast":
			if i, ok := index[tx]; ok {
				out[i].BTCTxID = payloadString(e, "btc_txid")
			}
		case "withdraw.settled", "withdraw.unlocked":
			if i, ok := index[tx]; ok {
				copy := e
				out[i].Terminal = &copy
			}
		}
	}
	counts := map[string]int{}
	for _, e := range events {
		counts[e.Type]++
	}
	return out, counts
}

func sortedTypes(counts map[string]int) []string {
	types := make([]string, 0, len(counts))
	for t := range counts {
		types = append(types, t)
	}
	sort.Strings(types)
	return types
}
