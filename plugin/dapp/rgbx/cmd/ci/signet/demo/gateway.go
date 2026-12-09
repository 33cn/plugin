package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"time"
)

// Gateway is the public RGB consignment gateway plus the signed deposit-request API.
type Gateway struct {
	base string
	hc   *http.Client
}

func newGateway(base string) *Gateway {
	return &Gateway{base: strings.TrimRight(base, "/"), hc: &http.Client{Timeout: 30 * time.Second}}
}

func (g *Gateway) url(path string) string { return g.base + path }

func (g *Gateway) doJSON(ctx context.Context, method, path string, in any, out any) (int, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.url(path), body)
	if err != nil {
		return 0, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, fmt.Errorf("gateway %s: decode: %w (body: %s)", path, err, truncate(raw, 300))
		}
	}
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode, fmt.Errorf("gateway %s: HTTP %d: %s", path, resp.StatusCode, truncate(raw, 300))
	}
	return resp.StatusCode, nil
}

// depositRequestBody is the canonical signed request the gateway verifies.
type depositRequestBody struct {
	RequestID   string `json:"request_id"`
	Chain33Addr string `json:"chain33_addr"`
	AssetSymbol string `json:"asset_symbol"`
	Amount      int64  `json:"amount"`
	Timestamp   int64  `json:"timestamp"`
	PublicKey   string `json:"pubkey"`
	Signature   string `json:"signature"`
}

func (g *Gateway) postDepositRequest(ctx context.Context, body depositRequestBody) (map[string]any, error) {
	var out map[string]any
	_, err := g.doJSON(ctx, http.MethodPost, "/deposit/requests", body, &out)
	return out, err
}

func (g *Gateway) getDepositRequest(ctx context.Context, id string) (map[string]any, error) {
	var out map[string]any
	_, err := g.doJSON(ctx, http.MethodGet, "/deposit/requests/"+id, nil, &out)
	return out, err
}

func (g *Gateway) getDepositStatus(ctx context.Context, id string) (map[string]any, error) {
	var out map[string]any
	_, err := g.doJSON(ctx, http.MethodGet, "/deposit/requests/"+id+"/status", nil, &out)
	return out, err
}

func (g *Gateway) health(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.url("/healthz"), nil)
	if err != nil {
		return err
	}
	resp, err := g.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("gateway health: HTTP %d: %s", resp.StatusCode, truncate(raw, 200))
	}
	return nil
}

// postConsignment uploads consignment bytes through the RGB HTTP JSON-RPC v0.2 endpoint.
func (g *Gateway) postConsignment(ctx context.Context, recipientID, txid string, vout uint32, consignmentHex string) (json.RawMessage, error) {
	blob, err := hex.DecodeString(strings.TrimPrefix(consignmentHex, "0x"))
	if err != nil {
		return nil, fmt.Errorf("decode consignment: %w", err)
	}
	params, _ := json.Marshal(map[string]any{
		"recipient_id": recipientID,
		"txid":         txid,
		"vout":         vout,
	})

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("jsonrpc", "2.0")
	_ = mw.WriteField("id", "1")
	_ = mw.WriteField("method", "consignment.post")
	_ = mw.WriteField("params", string(params))
	part, err := mw.CreateFormFile("file", "consignment.rgb")
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(blob); err != nil {
		return nil, err
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.url("/0.2/json-rpc"), &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := g.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("consignment.post: HTTP %d: %s", resp.StatusCode, truncate(raw, 300))
	}
	var out struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("consignment.post: decode: %w (body: %s)", err, truncate(raw, 300))
	}
	if len(out.Error) > 0 && string(out.Error) != "null" {
		return nil, fmt.Errorf("consignment.post: %s", rpcErrorText(out.Error))
	}
	if len(out.Result) == 0 || string(out.Result) == "null" {
		return nil, fmt.Errorf("consignment.post: empty result")
	}
	return out.Result, nil
}
