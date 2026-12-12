package main

// Optional monitoring proxy for the Ops/Finance tabs.
//
// The signet monitoring stack (repository root monitoring/) is a side-car: the demo must work
// with it absent. Every endpoint therefore returns HTTP 200 with a `configured:false` payload
// when its URL is empty, and an `available:false` payload when the upstream call fails. No
// endpoint invents values.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	promReconcileOK      = "max(rgbx_reconcile_ok)"
	promReconcileDiffs   = "sum(rgbx_reconcile_diff_count)"
	promReconcileLastRun = "max(rgbx_reconcile_last_run_timestamp_seconds) or max(rgbx_reconcile_last_success_timestamp_seconds)"
)

// monitoringClient proxies the Alertmanager and Prometheus HTTP APIs. Both URLs are optional.
type monitoringClient struct {
	alertmanager string
	prometheus   string
	hc           *http.Client
}

func newMonitoringClient(cfg *Config) *monitoringClient {
	return &monitoringClient{
		alertmanager: strings.TrimRight(strings.TrimSpace(cfg.Monitoring.AlertmanagerURL), "/"),
		prometheus:   strings.TrimRight(strings.TrimSpace(cfg.Monitoring.PrometheusURL), "/"),
		hc:           &http.Client{Timeout: 10 * time.Second},
	}
}

func (m *monitoringClient) alertsConfigured() bool {
	return m != nil && m.alertmanager != ""
}

func (m *monitoringClient) prometheusConfigured() bool {
	return m != nil && m.prometheus != ""
}

// fallback keeps handlers safe if an app is built without a monitoring client (tests, embedding).
func (a *app) mon() *monitoringClient {
	if a.monitoring != nil {
		return a.monitoring
	}
	return newMonitoringClient(a.cfg)
}

type monitoringAlert struct {
	Alertname   string `json:"alertname"`
	Severity    string `json:"severity"`
	State       string `json:"state"`
	Summary     string `json:"summary"`
	ActiveSince string `json:"activeSince"`
}

type alertsResponse struct {
	Configured bool              `json:"configured"`
	Available  bool              `json:"available"`
	Message    string            `json:"message,omitempty"`
	Error      string            `json:"error,omitempty"`
	Alerts     []monitoringAlert `json:"alerts"`
}

type reconcileResponse struct {
	Configured bool   `json:"configured"`
	Available  bool   `json:"available"`
	Message    string `json:"message,omitempty"`
	Error      string `json:"error,omitempty"`
	OK         *bool  `json:"ok,omitempty"`
	Diffs      *int64 `json:"diffs,omitempty"`
	LastRun    string `json:"lastRun,omitempty"`
}

type monitoringTarget struct {
	Name      string `json:"name"`
	Job       string `json:"job"`
	Instance  string `json:"instance"`
	Health    string `json:"health"`
	LastError string `json:"lastError,omitempty"`
}

type targetsResponse struct {
	Configured bool               `json:"configured"`
	Available  bool               `json:"available"`
	Message    string             `json:"message,omitempty"`
	Error      string             `json:"error,omitempty"`
	Targets    []monitoringTarget `json:"targets"`
}

// GET /api/monitoring/alerts — Alertmanager /api/v2/alerts, reduced to the fields the Ops tab
// shows. Optional query filters: severity, alertname, state (active|suppressed).
func (a *app) handleMonitoringAlerts(w http.ResponseWriter, r *http.Request) {
	mc := a.mon()
	if !mc.alertsConfigured() {
		writeJSON(w, http.StatusOK, alertsResponse{
			Configured: false,
			Message:    "未启用监控（monitoring）：monitoring is not configured；请在 config.json 设置 monitoring.alertmanagerUrl",
			Alerts:     []monitoringAlert{},
		})
		return
	}
	alerts, err := mc.fetchAlerts(r.Context(), r.URL.Query())
	if err != nil {
		writeJSON(w, http.StatusOK, alertsResponse{
			Configured: true,
			Error:      err.Error(),
			Alerts:     []monitoringAlert{},
		})
		return
	}
	writeJSON(w, http.StatusOK, alertsResponse{Configured: true, Available: true, Alerts: alerts})
}

func (mc *monitoringClient) fetchAlerts(ctx context.Context, query url.Values) ([]monitoringAlert, error) {
	severity := strings.TrimSpace(query.Get("severity"))
	alertname := strings.TrimSpace(query.Get("alertname"))
	state := strings.TrimSpace(query.Get("state"))

	params := url.Values{}
	if severity != "" {
		params.Add("filter", promMatcher("severity", severity))
	}
	if alertname != "" {
		params.Add("filter", promMatcher("alertname", alertname))
	}
	switch state {
	case "":
		// Alertmanager's default: active alerts only.
	case "active":
		params.Set("active", "true")
		params.Set("silenced", "false")
		params.Set("inhibited", "false")
	case "suppressed":
		params.Set("active", "true")
		params.Set("silenced", "true")
		params.Set("inhibited", "true")
	default:
		return nil, fmt.Errorf("不支持的状态 %q（want active or suppressed）", state)
	}

	endpoint := mc.alertmanager + "/api/v2/alerts"
	if enc := params.Encode(); enc != "" {
		endpoint += "?" + enc
	}
	var raw []alertmanagerAlert
	if err := mc.getJSON(ctx, endpoint, &raw); err != nil {
		return nil, fmt.Errorf("alertmanager: %w", err)
	}

	out := make([]monitoringAlert, 0, len(raw))
	for _, a := range raw {
		alertState := a.Status.State
		if alertState == "" {
			alertState = "active"
		}
		if severity != "" && !strings.EqualFold(a.Labels["severity"], severity) {
			continue
		}
		if alertname != "" && a.Labels["alertname"] != alertname {
			continue
		}
		if state != "" && alertState != state {
			continue
		}
		summary := a.Annotations["summary"]
		if summary == "" {
			summary = a.Annotations["description"]
		}
		out = append(out, monitoringAlert{
			Alertname:   a.Labels["alertname"],
			Severity:    defaultString(a.Labels["severity"], "unknown"),
			State:       alertState,
			Summary:     summary,
			ActiveSince: normalizeRFC3339(a.StartsAt),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].State != out[j].State {
			return out[i].State == "active"
		}
		ri, rj := severityRank(out[i].Severity), severityRank(out[j].Severity)
		if ri != rj {
			return ri < rj
		}
		return out[i].Alertname < out[j].Alertname
	})
	return out, nil
}

type alertmanagerAlert struct {
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	StartsAt    string            `json:"startsAt"`
	Status      struct {
		State       string   `json:"state"`
		SilencedBy  []string `json:"silencedBy"`
		InhibitedBy []string `json:"inhibitedBy"`
	} `json:"status"`
}

// GET /api/monitoring/reconcile — last pushed reconcile result from Prometheus. The reconcile
// job exposes rgbx_reconcile_ok, rgbx_reconcile_diff_count and a last-run timestamp; the
// timestamp name is accepted as either last_run_ or last_success_ so an upstream rename keeps
// working.
func (a *app) handleMonitoringReconcile(w http.ResponseWriter, r *http.Request) {
	mc := a.mon()
	if !mc.prometheusConfigured() {
		writeJSON(w, http.StatusOK, reconcileResponse{
			Configured: false,
			Message:    "未启用监控（monitoring）：monitoring is not configured；请在 config.json 设置 monitoring.prometheusUrl",
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()

	okVal, _, okFound, err := mc.query(ctx, promReconcileOK)
	if err != nil {
		writeJSON(w, http.StatusOK, reconcileResponse{Configured: true, Error: err.Error()})
		return
	}
	diffsVal, _, diffsFound, err := mc.query(ctx, promReconcileDiffs)
	if err != nil {
		writeJSON(w, http.StatusOK, reconcileResponse{Configured: true, Error: err.Error()})
		return
	}
	_, lastAt, lastFound, err := mc.query(ctx, promReconcileLastRun)
	if err != nil {
		writeJSON(w, http.StatusOK, reconcileResponse{Configured: true, Error: err.Error()})
		return
	}
	if !okFound && !diffsFound && !lastFound {
		writeJSON(w, http.StatusOK, reconcileResponse{
			Configured: true,
			Message:    "Prometheus 中未找到对账指标（no reconcile metrics found）；请用 -metrics-push 运行 rgbx-reconcile 并让 Pushgateway 被抓取",
		})
		return
	}

	resp := reconcileResponse{Configured: true, Available: true}
	if okFound {
		ok := okVal != 0
		resp.OK = &ok
	}
	if diffsFound {
		diffs := int64(diffsVal)
		resp.Diffs = &diffs
	}
	if lastFound {
		resp.LastRun = lastAt.Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, resp)
}

// GET /api/monitoring/targets — Prometheus /api/v1/targets, filtered to the gateway scrape job
// and the reconcile Pushgateway job (labels.component gateway/reconcile).
func (a *app) handleMonitoringTargets(w http.ResponseWriter, r *http.Request) {
	mc := a.mon()
	if !mc.prometheusConfigured() {
		writeJSON(w, http.StatusOK, targetsResponse{
			Configured: false,
			Message:    "未启用监控（monitoring）：monitoring is not configured；请在 config.json 设置 monitoring.prometheusUrl",
			Targets:    []monitoringTarget{},
		})
		return
	}
	targets, err := mc.fetchTargets(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, targetsResponse{
			Configured: true,
			Error:      err.Error(),
			Targets:    []monitoringTarget{},
		})
		return
	}
	writeJSON(w, http.StatusOK, targetsResponse{Configured: true, Available: true, Targets: targets})
}

func (mc *monitoringClient) fetchTargets(ctx context.Context) ([]monitoringTarget, error) {
	var raw promTargetsResponse
	if err := mc.getJSON(ctx, mc.prometheus+"/api/v1/targets", &raw); err != nil {
		return nil, fmt.Errorf("prometheus targets: %w", err)
	}
	if raw.Status != "success" {
		return nil, fmt.Errorf("prometheus targets: %s", defaultString(raw.Error, "查询失败（query failed）"))
	}
	out := make([]monitoringTarget, 0, len(raw.Data.ActiveTargets))
	for _, t := range raw.Data.ActiveTargets {
		component := t.Labels["component"]
		job := t.Labels["job"]
		if component != "gateway" && component != "reconcile" &&
			job != "rgb-consignment-gateway" && job != "pushgateway" {
			continue
		}
		name := component
		if name == "" {
			name = job
		}
		instance := t.Labels["instance"]
		if instance == "" {
			instance = t.ScrapeURL
		}
		out = append(out, monitoringTarget{
			Name:      name,
			Job:       job,
			Instance:  instance,
			Health:    t.Health,
			LastError: t.LastError,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Instance < out[j].Instance
	})
	return out, nil
}

type promTargetsResponse struct {
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
	Data   struct {
		ActiveTargets []struct {
			Labels     map[string]string `json:"labels"`
			ScrapePool string            `json:"scrapePool"`
			ScrapeURL  string            `json:"scrapeUrl"`
			GlobalURL  string            `json:"globalUrl"`
			LastError  string            `json:"lastError"`
			Health     string            `json:"health"`
		} `json:"activeTargets"`
	} `json:"data"`
}

type promQueryResponse struct {
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string `json:"metric"`
			Value  []json.RawMessage `json:"value"`
		} `json:"result"`
	} `json:"data"`
}

// query runs one instant PromQL query. found is false when the series does not exist (for
// example before the first reconcile push); that is not an error.
func (mc *monitoringClient) query(ctx context.Context, expr string) (value float64, at time.Time, found bool, err error) {
	endpoint := mc.prometheus + "/api/v1/query?query=" + url.QueryEscape(expr)
	var raw promQueryResponse
	if err := mc.getJSON(ctx, endpoint, &raw); err != nil {
		return 0, time.Time{}, false, fmt.Errorf("prometheus query: %w", err)
	}
	if raw.Status != "success" {
		return 0, time.Time{}, false, fmt.Errorf("prometheus query: %s", defaultString(raw.Error, "查询失败（query failed）"))
	}
	if len(raw.Data.Result) == 0 {
		return 0, time.Time{}, false, nil
	}
	sample := raw.Data.Result[0].Value
	if len(sample) < 2 {
		return 0, time.Time{}, false, fmt.Errorf("prometheus query: malformed sample")
	}
	var unix float64
	if err := json.Unmarshal(sample[0], &unix); err != nil {
		return 0, time.Time{}, false, fmt.Errorf("prometheus query: bad timestamp: %w", err)
	}
	var text string
	if err := json.Unmarshal(sample[1], &text); err != nil {
		return 0, time.Time{}, false, fmt.Errorf("prometheus query: bad value: %w", err)
	}
	n, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return 0, time.Time{}, false, fmt.Errorf("prometheus query: parse %q: %w", text, err)
	}
	return n, time.Unix(int64(unix), 0).UTC(), true, nil
}

// getJSON performs a bounded GET and decodes a JSON body. Non-2xx responses are errors.
func (mc *monitoringClient) getJSON(ctx context.Context, endpoint string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := mc.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(raw, 300))
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode: %w (body: %s)", err, truncate(raw, 300))
	}
	return nil
}

// promMatcher renders one Alertmanager v2 filter matcher, quoting the value.
func promMatcher(key, value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `"`, `\"`)
	return key + `="` + value + `"`
}

func normalizeRFC3339(s string) string {
	if s == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	return s
}

func severityRank(severity string) int {
	switch strings.ToLower(severity) {
	case "critical":
		return 0
	case "warning":
		return 1
	case "info":
		return 2
	default:
		return 3
	}
}

func defaultString(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}
