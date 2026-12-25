package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/33cn/chain33/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

// handleDevQuery is an allowlisted API explorer. It never takes a URL from the browser; every
// target/name pair maps to a fixed backend call.
func (a *app) handleDevQuery(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Target string         `json:"target"`
		Name   string         `json:"name"`
		Params map[string]any `json:"params"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if in.Params == nil {
		in.Params = map[string]any{}
	}
	result, err := a.devQuery(r, in.Target, in.Name, in.Params)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"target": in.Target, "name": in.Name, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"target": in.Target, "name": in.Name, "result": result})
}

func paramString(params map[string]any, key string) string {
	if v, ok := params[key]; ok {
		return strings.TrimSpace(fmt.Sprint(v))
	}
	return ""
}

func paramInt(params map[string]any, key string, def int64) int64 {
	if v, ok := params[key]; ok {
		switch n := v.(type) {
		case float64:
			return int64(n)
		case json.Number:
			if i, err := n.Int64(); err == nil {
				return i
			}
		case string:
			if i, err := strconv.ParseInt(n, 10, 64); err == nil {
				return i
			}
		}
	}
	return def
}

func (a *app) userIdOrAddress(params map[string]any) (string, error) {
	if id := paramString(params, "user"); id != "" {
		u, err := a.cfg.user(id)
		if err != nil {
			return "", err
		}
		return u.Address, nil
	}
	addr := paramString(params, "address")
	if addr == "" {
		return "", fmt.Errorf("需要 params.user 或 params.address")
	}
	return addr, nil
}

func (a *app) devQuery(r *http.Request, target, name string, params map[string]any) (any, error) {
	ctx := r.Context()
	switch target {
	case "chain":
		switch name {
		case "GetCrossChainInfo":
			return a.chain.queryRaw(name, &types.ReqString{Data: paramString(params, "symbol")})
		case "GetCrossChainGenerations":
			return a.chain.queryRaw(name, &rtypes.ReqCrossChainGenerations{AssetSymbol: paramString(params, "symbol")})
		case "GetEffectiveBridgeConfig":
			return a.chain.queryRaw(name, &types.ReqString{Data: paramString(params, "symbol")})
		case "GetBridgeConfig":
			return a.chain.queryRaw(name, &types.ReqString{Data: paramString(params, "symbol")})
		case "GetAsset":
			return a.chain.queryRaw(name, &types.ReqString{Data: paramString(params, "symbol")})
		case "GetWithdrawStatus", "GetWithdrawFinalState":
			return a.chain.queryRaw(name, &types.ReqString{Data: paramString(params, "txHash")})
		case "GetDepositAddress":
			addr, err := a.userIdOrAddress(params)
			if err != nil {
				return nil, err
			}
			return a.chain.queryRaw(name, &types.ReqString{Data: addr})
		case "ListPendingTxByFrom":
			addr, err := a.userIdOrAddress(params)
			if err != nil {
				return nil, err
			}
			return a.chain.queryRaw(name, &types.ReqString{Data: addr})
		case "ListOperations":
			return a.chain.queryRaw(name, &rtypes.ReqListOperations{
				AssetSymbol: paramString(params, "symbol"),
				Kind:        int32(paramInt(params, "kind", int64(rtypes.OperationKindMint))),
				Start:       paramInt(params, "start", 0),
				Count:       int32(paramInt(params, "count", 20)),
			})
		case "GetBalance":
			addr, err := a.userIdOrAddress(params)
			if err != nil {
				return nil, err
			}
			bal, err := a.chain.balance(addr, paramString(params, "symbol"))
			if err != nil {
				return nil, err
			}
			return map[string]any{"address": addr, "symbol": paramString(params, "symbol"), "balance": bal}, nil
		default:
			return nil, fmt.Errorf("不支持的链查询 %q", name)
		}
	case "sidecar":
		switch name {
		case "ListAssets":
			return a.sidecar.listAssets(ctx)
		case "ListSeals":
			return a.sidecar.listSeals(ctx, paramString(params, "symbol"))
		case "GetBalance":
			return a.sidecar.getBalance(ctx, paramString(params, "symbol"))
		case "ParseInvoice":
			return a.sidecar.parseInvoice(ctx, paramString(params, "invoice"))
		default:
			return nil, fmt.Errorf("不支持的侧车查询 %q", name)
		}
	case "gateway":
		switch name {
		case "healthz":
			return map[string]any{"ok": a.gateway.health(ctx) == nil}, nil
		case "deposit-status":
			return a.gateway.getDepositStatus(ctx, paramString(params, "id"))
		case "deposit-request":
			return a.gateway.getDepositRequest(ctx, paramString(params, "id"))
		case "events":
			return a.gateway.events(ctx, a.cfg.gatewayToken(), paramInt(params, "cursor", 0), int(paramInt(params, "limit", 100)))
		case "metrics":
			raw, err := a.gateway.metrics(ctx, a.cfg.Gateway.MetricsURL)
			if err != nil {
				return nil, err
			}
			return map[string]any{"raw": truncate([]byte(raw), 200_000), "series": parseMetrics(raw)}, nil
		case "bridge-metrics":
			return a.gateway.bridgeSnapshots(ctx, a.cfg.gatewayToken())
		default:
			return nil, fmt.Errorf("不支持的网关查询 %q", name)
		}
	case "btc":
		switch name {
		case "height":
			h, err := a.btc.height()
			if err != nil {
				return nil, err
			}
			return map[string]any{"height": h}, nil
		case "received":
			total, err := a.btc.receivedTotal(paramString(params, "address"))
			if err != nil {
				return nil, err
			}
			return map[string]any{"address": paramString(params, "address"), "receivedSats": total}, nil
		case "tx":
			if a.btc.c == nil {
				return nil, fmt.Errorf("BTC RPC is not configured")
			}
			raw, err := a.btc.c.RawRequest("getrawtransaction", []json.RawMessage{
				btcMustJSON(paramString(params, "txid")), btcMustJSON(1),
			})
			if err != nil {
				return nil, err
			}
			return raw, nil
		case "fee":
			fee, err := a.cachedTxFee(paramString(params, "txid"))
			if err != nil {
				return nil, err
			}
			return map[string]any{"txid": paramString(params, "txid"), "feeSats": fee}, nil
		default:
			return nil, fmt.Errorf("不支持的 BTC 查询 %q", name)
		}
	}
	return nil, fmt.Errorf("不支持的目标 %q", target)
}

func (a *app) handleDevStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, fmt.Errorf("当前服务器不支持流式输出（streaming）"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	resp, err := a.gateway.openDepositStream(r.Context(), a.cfg.Gateway.BridgeToken)
	if err != nil {
		writeSSE(w, "stream-error", map[string]any{"error": err.Error()})
		flusher.Flush()
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		writeSSE(w, "stream-error", map[string]any{"error": fmt.Sprintf("网关 HTTP %d：%s", resp.StatusCode, truncate(raw, 300))})
		flusher.Flush()
		return
	}
	writeSSE(w, "stream-open", map[string]any{"message": "已连接网关充值请求流（deposit-request stream）"})
	flusher.Flush()

	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			flusher.Flush()
		}
		if err != nil {
			if err != io.EOF {
				writeSSE(w, "stream-error", map[string]any{"error": err.Error()})
				flusher.Flush()
			}
			return
		}
	}
}

func writeSSE(w http.ResponseWriter, event string, data any) {
	raw, _ := json.Marshal(data)
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw)
}
