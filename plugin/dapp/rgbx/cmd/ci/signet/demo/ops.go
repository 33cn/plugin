package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

func (a *app) handleOpsOverview(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	out := map[string]any{}

	var mu sync.Mutex
	var wg sync.WaitGroup
	put := func(key string, val map[string]any) {
		mu.Lock()
		out[key] = val
		mu.Unlock()
	}

	wg.Add(4)
	go func() {
		defer wg.Done()
		h, err := a.chain.lastHeight()
		if err != nil {
			put("chain33", map[string]any{"ok": false, "error": err.Error()})
			return
		}
		put("chain33", map[string]any{"ok": true, "height": h})
	}()
	go func() {
		defer wg.Done()
		assets, err := a.sidecar.listAssets(ctx)
		if err != nil {
			put("sidecar", map[string]any{"ok": false, "error": err.Error()})
			return
		}
		put("sidecar", map[string]any{"ok": true, "assets": len(assets.GetAssets())})
	}()
	go func() {
		defer wg.Done()
		if err := a.gateway.health(ctx); err != nil {
			put("gateway", map[string]any{"ok": false, "error": err.Error()})
			return
		}
		put("gateway", map[string]any{"ok": true})
	}()
	go func() {
		defer wg.Done()
		h, err := a.btc.height()
		if err != nil {
			put("btc", map[string]any{"ok": false, "error": err.Error()})
			return
		}
		put("btc", map[string]any{"ok": true, "height": h})
	}()

	// Parallel-chain nodes have no published RPC port in the signet compose file; query them
	// through `docker exec ... chain33-cli`. Each node gets its own bounded call.
	paras := make([]map[string]any, 0, len(a.cfg.Ops.ParaNodes))
	var paraMu sync.Mutex
	var paraWG sync.WaitGroup
	for _, node := range a.cfg.Ops.ParaNodes {
		node := node
		paraWG.Add(1)
		go func() {
			defer paraWG.Done()
			entry := map[string]any{"name": node.Name}
			h, err := paraHeight(ctx, node, a.cfg.ChainTitle)
			if err != nil {
				entry["ok"] = false
				entry["error"] = err.Error()
			} else {
				entry["ok"] = true
				entry["height"] = h
			}
			paraMu.Lock()
			paras = append(paras, entry)
			paraMu.Unlock()
		}()
	}
	paraWG.Wait()
	wg.Wait()
	sort.Slice(paras, func(i, j int) bool { return fmt.Sprint(paras[i]["name"]) < fmt.Sprint(paras[j]["name"]) })

	out["paras"] = paras
	if len(a.cfg.Ops.ParaNodes) == 0 {
		out["parasNote"] = "ops.paraNodes is empty; parallel-chain heights are unavailable (no published RPC port)"
	}

	// Bridge snapshots are optional: they need the gateway bridge/events token.
	if snap, err := a.gateway.bridgeSnapshots(ctx, a.cfg.gatewayToken()); err != nil {
		out["bridge"] = map[string]any{"available": false, "error": err.Error()}
	} else {
		out["bridge"] = map[string]any{"available": true, "snapshots": snap, "summary": summarizeSnapshots(snap)}
	}
	writeJSON(w, http.StatusOK, out)
}

func paraHeight(ctx context.Context, node ParaNode, paraName string) (int64, error) {
	if node.Container == "" || node.Conf == "" {
		return 0, fmt.Errorf("para node %q: container/conf not configured", node.Name)
	}
	out, err := commandOutput(ctx, "docker", "exec", node.Container,
		"/root/chain33-cli", "--conf="+node.Conf, "--paraName="+paraName, "block", "last_header")
	if err != nil {
		return 0, err
	}
	var header struct {
		Height int64 `json:"height"`
	}
	if err := json.Unmarshal(out, &header); err != nil {
		return 0, fmt.Errorf("decode chain33-cli output: %w (body: %s)", err, truncate(out, 200))
	}
	if header.Height == 0 {
		return 0, fmt.Errorf("chain33-cli returned no height")
	}
	return header.Height, nil
}

type metricSeries struct {
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels,omitempty"`
	Value  string            `json:"value"`
}

func (a *app) handleOpsMetrics(w http.ResponseWriter, r *http.Request) {
	raw, err := a.gateway.metrics(r.Context(), a.cfg.Gateway.MetricsURL)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	series := parseMetrics(raw)
	writeJSON(w, http.StatusOK, map[string]any{
		"url":    a.gateway.metricsURL(a.cfg.Gateway.MetricsURL),
		"raw":    truncate([]byte(raw), 200_000),
		"series": series,
	})
}

func parseMetrics(raw string) []metricSeries {
	var out []metricSeries
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		sp := strings.LastIndexByte(line, ' ')
		if sp <= 0 {
			continue
		}
		namePart := line[:sp]
		value := line[sp+1:]
		if !strings.HasPrefix(namePart, "rgbx_") && !strings.HasPrefix(namePart, "rgb_gateway_") {
			continue
		}
		name := namePart
		labels := map[string]string{}
		if brace := strings.IndexByte(namePart, '{'); brace >= 0 {
			name = namePart[:brace]
			inside := strings.TrimSuffix(namePart[brace+1:], "}")
			for _, kv := range strings.Split(inside, ",") {
				eq := strings.IndexByte(kv, '=')
				if eq <= 0 {
					continue
				}
				k := strings.TrimSpace(kv[:eq])
				v := strings.Trim(strings.TrimSpace(kv[eq+1:]), `"`)
				if k != "" {
					labels[k] = v
				}
			}
		}
		if _, err := strconv.ParseFloat(value, 64); err != nil {
			continue
		}
		out = append(out, metricSeries{Name: name, Labels: labels, Value: value})
	}
	return out
}

func (a *app) handleOpsBridge(w http.ResponseWriter, r *http.Request) {
	snap, err := a.gateway.bridgeSnapshots(r.Context(), a.cfg.gatewayToken())
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"available": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"available": true,
		"snapshots": snap,
		"summary":   summarizeSnapshots(snap),
	})
}

// summarizeSnapshots flattens the gateway's {"nodes":[...]} reply for the console.
func summarizeSnapshots(snap map[string]any) map[string]any {
	out := map[string]any{"nodes": 0, "breakerTripped": false, "breakerReason": "", "outboxPending": int64(0)}
	nodes, _ := snap["nodes"].([]any)
	out["nodes"] = len(nodes)
	var outbox int64
	for _, n := range nodes {
		node, _ := n.(map[string]any)
		if breaker, ok := node["breaker"].(map[string]any); ok {
			if tripped, _ := breaker["tripped"].(bool); tripped {
				out["breakerTripped"] = true
				out["breakerReason"] = fmt.Sprint(breaker["reason"])
			}
		}
		if gauges, ok := node["gauges"].(map[string]any); ok {
			if v, ok := anyInt(gauges["outbox_pending"]); ok {
				outbox += v
			}
		}
	}
	out["outboxPending"] = outbox
	return out
}

func anyInt(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case string:
		i, err := strconv.ParseInt(n, 10, 64)
		return i, err == nil
	}
	return 0, false
}

func (a *app) handleOpsEvents(w http.ResponseWriter, r *http.Request) {
	events, cursor, err := a.ledgerEvents(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"available": false, "error": err.Error()})
		return
	}
	limit := 100
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 && v <= 1000 {
		limit = v
	}
	filtered := filterEvents(events, r.URL.Query().Get("type"), r.URL.Query().Get("contains"))
	counts := map[string]int{}
	for _, e := range events {
		counts[e.Type]++
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"available":   true,
		"events":      latestEvents(filtered, limit),
		"total":       len(events),
		"matched":     len(filtered),
		"last_cursor": cursor,
		"types":       counts,
	})
}

func (a *app) handleOpsSweep(w http.ResponseWriter, r *http.Request) {
	events, _, err := a.ledgerEvents(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"available": false, "error": err.Error()})
		return
	}
	var sweeps []ledgerEvent
	var fee, input int64
	for _, e := range events {
		if e.Type != "sweep.completed" {
			continue
		}
		f, _ := payloadInt(e, "fee")
		in, _ := payloadInt(e, "input_value")
		fee += f
		input += in
		sweeps = append(sweeps, e)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"available": true,
		"count":     len(sweeps),
		"feeSats":   fee,
		"inputSats": input,
		"events":    latestEvents(sweeps, 20),
		"note":      "derived from sweep.completed events in the gateway ledger",
	})
}

func (a *app) handleOpsTreasury(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.treasury(r.Context()))
}
