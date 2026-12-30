package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func monitoringMux(cfg *Config) *http.ServeMux {
	a := &app{cfg: cfg, monitoring: newMonitoringClient(cfg)}
	mux := http.NewServeMux()
	a.routes(mux)
	return mux
}

func getJSON(t *testing.T, h http.Handler, target string, out any) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: status %d, body %s", target, rec.Code, rec.Body.String())
	}
	if out != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatalf("GET %s: decode: %v (body %s)", target, err, rec.Body.String())
		}
	}
	return rec
}

func TestMonitoringAlertsNotConfigured(t *testing.T) {
	var resp alertsResponse
	getJSON(t, monitoringMux(&Config{}), "/api/monitoring/alerts", &resp)

	if resp.Configured || resp.Available {
		t.Fatalf("not-configured payload claims data: %+v", resp)
	}
	if !strings.Contains(resp.Message, "not configured") {
		t.Fatalf("message = %q, want a not-configured explanation", resp.Message)
	}
	if resp.Alerts == nil || len(resp.Alerts) != 0 {
		t.Fatalf("alerts = %#v, want an empty list", resp.Alerts)
	}
}

func TestMonitoringAlertsMappingAndFilters(t *testing.T) {
	var gotFilter []string
	am := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/alerts" {
			t.Errorf("unexpected Alertmanager path %q", r.URL.Path)
		}
		gotFilter = r.URL.Query()["filter"]
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[
			{"labels":{"alertname":"RgbxReconcileMismatch","severity":"critical"},
			 "annotations":{"summary":"Three-way mismatch"},
			 "startsAt":"2026-01-02T03:04:05.123456789Z",
			 "status":{"state":"active"}},
			{"labels":{"alertname":"RgbxReconcileStale","severity":"warning"},
			 "annotations":{"description":"No reconcile for 26h"},
			 "startsAt":"2026-01-02T04:00:00Z",
			 "status":{"state":"suppressed","silencedBy":["silence-1"]}}
		]`)
	}))
	defer am.Close()

	cfg := &Config{}
	cfg.Monitoring.AlertmanagerURL = am.URL + "/"

	var resp alertsResponse
	getJSON(t, monitoringMux(cfg), "/api/monitoring/alerts?severity=critical", &resp)

	if !resp.Configured || !resp.Available {
		t.Fatalf("response not available: %+v", resp)
	}
	if len(resp.Alerts) != 1 {
		t.Fatalf("alerts = %+v, want only the critical one after filtering", resp.Alerts)
	}
	got := resp.Alerts[0]
	if got.Alertname != "RgbxReconcileMismatch" || got.Severity != "critical" ||
		got.State != "active" || got.Summary != "Three-way mismatch" ||
		got.ActiveSince != "2026-01-02T03:04:05Z" {
		t.Fatalf("mapped alert = %+v", got)
	}
	if len(gotFilter) != 1 || gotFilter[0] != `severity="critical"` {
		t.Fatalf("upstream filter = %#v, want severity matcher passthrough", gotFilter)
	}
}

func TestMonitoringAlertsUpstreamError(t *testing.T) {
	am := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer am.Close()

	cfg := &Config{}
	cfg.Monitoring.AlertmanagerURL = am.URL

	var resp alertsResponse
	getJSON(t, monitoringMux(cfg), "/api/monitoring/alerts", &resp)

	if !resp.Configured {
		t.Fatalf("upstream-error response should still report configured: %+v", resp)
	}
	if resp.Available || !strings.Contains(resp.Error, "HTTP 500") {
		t.Fatalf("upstream-error response = %+v, want available=false with HTTP 500", resp)
	}
	if resp.Alerts == nil || len(resp.Alerts) != 0 {
		t.Fatalf("alerts = %#v, want an empty list", resp.Alerts)
	}
}

func TestMonitoringReconcileMapsMetrics(t *testing.T) {
	var queries []string
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/query" {
			t.Errorf("unexpected Prometheus path %q", r.URL.Path)
		}
		q := r.URL.Query().Get("query")
		queries = append(queries, q)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(q, "rgbx_reconcile_ok"):
			fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"1"]}]}}`)
		case strings.Contains(q, "rgbx_reconcile_diff_count"):
			fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"2"]}]}}`)
		case strings.Contains(q, "timestamp_seconds"):
			fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000100,"1700000100"]}]}}`)
		default:
			fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
		}
	}))
	defer prom.Close()

	cfg := &Config{}
	cfg.Monitoring.PrometheusURL = prom.URL

	var resp reconcileResponse
	getJSON(t, monitoringMux(cfg), "/api/monitoring/reconcile", &resp)

	if !resp.Configured || !resp.Available {
		t.Fatalf("response not available: %+v", resp)
	}
	if resp.OK == nil || !*resp.OK {
		t.Fatalf("ok = %v, want true", resp.OK)
	}
	if resp.Diffs == nil || *resp.Diffs != 2 {
		t.Fatalf("diffs = %v, want 2", resp.Diffs)
	}
	if resp.LastRun != "2023-11-14T22:15:00Z" {
		t.Fatalf("lastRun = %q, want 2023-11-14T22:15:00Z", resp.LastRun)
	}
	if len(queries) != 3 {
		t.Fatalf("queries = %#v, want 3", queries)
	}
}

func TestMonitoringReconcileNoData(t *testing.T) {
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
	}))
	defer prom.Close()

	cfg := &Config{}
	cfg.Monitoring.PrometheusURL = prom.URL

	var resp reconcileResponse
	getJSON(t, monitoringMux(cfg), "/api/monitoring/reconcile", &resp)

	if !resp.Configured || resp.Available {
		t.Fatalf("no-data response = %+v, want configured but not available", resp)
	}
	if resp.OK != nil || resp.Diffs != nil || resp.LastRun != "" {
		t.Fatalf("no-data response invented values: %+v", resp)
	}
	if !strings.Contains(resp.Message, "no reconcile metrics") {
		t.Fatalf("message = %q", resp.Message)
	}
}

func TestMonitoringReconcileUpstreamError(t *testing.T) {
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusBadGateway)
	}))
	defer prom.Close()

	cfg := &Config{}
	cfg.Monitoring.PrometheusURL = prom.URL

	var resp reconcileResponse
	getJSON(t, monitoringMux(cfg), "/api/monitoring/reconcile", &resp)

	if !resp.Configured || resp.Available {
		t.Fatalf("upstream-error response = %+v, want configured but not available", resp)
	}
	if !strings.Contains(resp.Error, "HTTP 502") {
		t.Fatalf("error = %q, want HTTP 502", resp.Error)
	}
}

func TestMonitoringTargetsFiltersToGatewayAndReconcile(t *testing.T) {
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/targets" {
			t.Errorf("unexpected Prometheus path %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"success","data":{"activeTargets":[
			{"labels":{"job":"rgb-consignment-gateway","instance":"host:8099","component":"gateway"},"scrapeUrl":"http://host:8099/metrics","health":"up"},
			{"labels":{"job":"pushgateway","instance":"pushgateway:9091","component":"reconcile"},"scrapeUrl":"http://pushgateway:9091/metrics","health":"down","lastError":"connection refused"},
			{"labels":{"job":"node","instance":"host:9100","component":"host"},"scrapeUrl":"http://host:9100/metrics","health":"up"}
		]}}`)
	}))
	defer prom.Close()

	cfg := &Config{}
	cfg.Monitoring.PrometheusURL = prom.URL

	var resp targetsResponse
	getJSON(t, monitoringMux(cfg), "/api/monitoring/targets", &resp)

	if !resp.Configured || !resp.Available {
		t.Fatalf("response not available: %+v", resp)
	}
	if len(resp.Targets) != 2 {
		t.Fatalf("targets = %+v, want only gateway and reconcile", resp.Targets)
	}
	if resp.Targets[0].Name != "gateway" || resp.Targets[0].Health != "up" {
		t.Fatalf("gateway target = %+v", resp.Targets[0])
	}
	if resp.Targets[1].Name != "reconcile" || resp.Targets[1].Health != "down" ||
		resp.Targets[1].LastError != "connection refused" {
		t.Fatalf("reconcile target = %+v", resp.Targets[1])
	}
}

func TestMonitoringTargetsNotConfigured(t *testing.T) {
	var resp targetsResponse
	getJSON(t, monitoringMux(&Config{}), "/api/monitoring/targets", &resp)

	if resp.Configured || resp.Available || !strings.Contains(resp.Message, "not configured") {
		t.Fatalf("not-configured payload = %+v", resp)
	}
}

func TestSafeConfigMonitoring(t *testing.T) {
	cfg := &Config{}
	cfg.Monitoring.AlertmanagerURL = "http://am:9093"
	cfg.Monitoring.PrometheusURL = "http://prom:9090"
	cfg.Monitoring.GrafanaURL = "https://grafana.example/"

	safe := cfg.safe()
	if !safe.Monitoring.Configured || !safe.Monitoring.Alerts ||
		!safe.Monitoring.Reconcile || !safe.Monitoring.Targets ||
		safe.Monitoring.GrafanaURL != "https://grafana.example/" {
		t.Fatalf("safe monitoring = %+v", safe.Monitoring)
	}

	empty := (&Config{}).safe()
	if empty.Monitoring.Configured || empty.Monitoring.Alerts ||
		empty.Monitoring.Reconcile || empty.Monitoring.Targets || empty.Monitoring.GrafanaURL != "" {
		t.Fatalf("safe monitoring from empty config = %+v", empty.Monitoring)
	}
}
