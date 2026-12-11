package main

// Production clients for the three reconciliation views. Each client is intentionally thin:
// it performs one bounded request and returns plain data. All money-path decisions live in
// reconcile.go; the clients never write anything.

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/33cn/chain33/types"
	pb "github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20/pb"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// ---------------------------------------------------------------------------
// chain33
// ---------------------------------------------------------------------------

// chain33Client is a minimal JSON-RPC client for Chain33.Query against the rgbx execer.
type chain33Client struct {
	url string
	hc  *http.Client
}

func newChain33Client(base string, timeout time.Duration) *chain33Client {
	return &chain33Client{
		url: strings.TrimRight(base, "/"),
		hc:  &http.Client{Timeout: timeout},
	}
}

type rpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

func (c *chain33Client) call(ctx context.Context, method string, param any) (json.RawMessage, error) {
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  []any{param},
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("chain33 %s: %w", method, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	var out rpcResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("chain33 %s: decode response: %w", method, err)
	}
	if len(out.Error) > 0 && string(out.Error) != "null" {
		return nil, fmt.Errorf("chain33 %s: %s", method, rpcErrorText(out.Error))
	}
	return out.Result, nil
}

func rpcErrorText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var obj struct {
		Message string `json:"message"`
		Data    string `json:"data"`
	}
	if json.Unmarshal(raw, &obj) == nil && (obj.Message != "" || obj.Data != "") {
		return strings.TrimSpace(obj.Message + " " + obj.Data)
	}
	return string(raw)
}

// query calls one rgbx query function and decodes the PB-JSON reply.
func (c *chain33Client) query(ctx context.Context, funcName string, payload, out types.Message) error {
	payloadJSON, err := types.PBToJSON(payload)
	if err != nil {
		return fmt.Errorf("marshal %s payload: %w", funcName, err)
	}
	raw, err := c.call(ctx, "Chain33.Query", map[string]any{
		"execer":   rtypes.RgbxX,
		"funcName": funcName,
		"payload":  json.RawMessage(payloadJSON),
	})
	if err != nil {
		return err
	}
	if len(raw) == 0 || string(raw) == "null" {
		return fmt.Errorf("%s: empty result", funcName)
	}
	if err := types.JSONToPB(raw, out); err != nil {
		return fmt.Errorf("decode %s reply: %w", funcName, err)
	}
	return nil
}

// fetchChainView reads user liabilities (operation supply), the asset record, and the TSS
// address from the chain. A missing asset record is not fatal: the operation ledger alone
// is enough to compute outstanding supply.
func (c *chain33Client) fetchChainView(ctx context.Context, symbol string) (ChainView, error) {
	view := ChainView{Symbol: symbol}

	supply := &rtypes.OperationSupply{}
	if err := c.query(ctx, "GetOperationSupply", &types.ReqString{Data: symbol}, supply); err != nil {
		return view, err
	}
	view.Minted = supply.GetMinted()
	view.Burned = supply.GetBurned()
	view.Outstanding = view.Minted - view.Burned
	view.Symbol = supply.GetSymbol()

	info := &rtypes.CrossChainInfo{}
	if err := c.query(ctx, "GetCrossChainInfo", &types.ReqString{Data: symbol}, info); err != nil {
		return view, err
	}
	view.AssetKind = info.GetAssetKind()
	view.TSSAddress = info.GetTssAddress()
	if view.Symbol == "" {
		view.Symbol = info.GetAssetSymbol()
	}

	// The asset record is stored under the original symbol, which may differ from the
	// cross-chain symbol the operation ledger uses (BTC vs XBTC). Try the requested symbol
	// first, then the canonical one from CrossChainInfo. A missing record is not an error.
	asset := &rtypes.RgbxAsset{}
	if err := c.query(ctx, "GetAsset", &types.ReqString{Data: symbol}, asset); err != nil || asset.GetTotalAmount() == 0 {
		if canonical := info.GetAssetSymbol(); canonical != "" && canonical != symbol {
			asset = &rtypes.RgbxAsset{}
			if err := c.query(ctx, "GetAsset", &types.ReqString{Data: canonical}, asset); err == nil {
				view.AssetTotal = asset.GetTotalAmount()
			}
		}
	} else {
		view.AssetTotal = asset.GetTotalAmount()
	}
	return view, nil
}

// ---------------------------------------------------------------------------
// sidecar
// ---------------------------------------------------------------------------

type sidecarClient struct {
	conn   *grpc.ClientConn
	client pb.RgbSidecarClient
}

func dialSidecar(ctx context.Context, addr string) (*sidecarClient, error) {
	conn, err := grpc.DialContext(ctx, addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithBlock(),
	)
	if err != nil {
		return nil, fmt.Errorf("dial sidecar %s: %w", addr, err)
	}
	return &sidecarClient{conn: conn, client: pb.NewRgbSidecarClient(conn)}, nil
}

func (s *sidecarClient) close() { _ = s.conn.Close() }

// fetchSidecarView reads the sidecar balance and seal set for one asset.
func (s *sidecarClient) fetchSidecarView(ctx context.Context, symbol string) (SidecarView, error) {
	view := SidecarView{
		Available:          true,
		Symbol:             symbol,
		SealAmountByStatus: make(map[string]int64),
		SealCountByStatus:  make(map[string]int64),
	}

	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	bal, err := s.client.GetBalance(cctx, &pb.GetBalanceRequest{AssetSymbol: symbol})
	if err != nil {
		return view, fmt.Errorf("sidecar GetBalance(%s): %w", symbol, err)
	}
	view.Settled = bal.GetSettled()
	view.Pending = bal.GetPending()

	seals, err := s.client.ListSeals(cctx, &pb.ListSealsRequest{AssetSymbol: symbol})
	if err != nil {
		return view, fmt.Errorf("sidecar ListSeals(%s): %w", symbol, err)
	}
	for _, seal := range seals.GetSeals() {
		status := seal.GetStatus()
		view.SealAmountByStatus[status] += seal.GetAmount()
		view.SealCountByStatus[status]++
		if status != SealStatusConsumed {
			view.SealBTCValueSats += seal.GetBtcValue()
		}
	}
	return view, nil
}

// ---------------------------------------------------------------------------
// BTC main pool
// ---------------------------------------------------------------------------

// btcClient is a minimal Bitcoin JSON-RPC client (Bitcoin Core / btcd compatible).
type btcClient struct {
	url  string
	user string
	pass string
	hc   *http.Client
}

func newBTCClient(base, user, pass string, insecureSkipVerify bool, timeout time.Duration) *btcClient {
	transport := &http.Transport{}
	if insecureSkipVerify {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // #nosec G402 -- operator opt-in for a self-signed signet node
	}
	return &btcClient{
		url:  strings.TrimRight(base, "/"),
		user: user,
		pass: pass,
		hc:   &http.Client{Timeout: timeout, Transport: transport},
	}
}

// listUnspent sums the unspent outputs at addr. It uses listunspent rather than getbalance
// so the count of UTXOs is available too.
func (b *btcClient) listUnspent(ctx context.Context, addr string) (BTCView, error) {
	view := BTCView{}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "1.0",
		"id":      "rgbx-reconcile",
		"method":  "listunspent",
		"params":  []any{0, 9999999, []string{addr}},
	})
	if err != nil {
		return view, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url, bytes.NewReader(body))
	if err != nil {
		return view, err
	}
	req.Header.Set("Content-Type", "application/json")
	if b.user != "" || b.pass != "" {
		req.SetBasicAuth(b.user, b.pass)
	}
	resp, err := b.hc.Do(req)
	if err != nil {
		return view, fmt.Errorf("btc listunspent: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return view, err
	}
	var out struct {
		Result []struct {
			Amount float64 `json:"amount"`
		} `json:"result"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return view, fmt.Errorf("btc listunspent: decode: %w", err)
	}
	if len(out.Error) > 0 && string(out.Error) != "null" {
		return view, fmt.Errorf("btc listunspent: %s", rpcErrorText(out.Error))
	}
	view.Available = true
	for _, u := range out.Result {
		view.Sats += int64(u.Amount*1e8 + 0.5)
		view.UTXOs++
	}
	return view, nil
}

// parseBTCRPCURL splits an http(s) URL into the form the JSON-RPC client needs. It is kept
// separate so bad flags fail before any request is made.
func parseBTCRPCURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("btc rpc url must be http(s), got %q", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("btc rpc url has no host")
	}
	return u.String(), nil
}

// ---------------------------------------------------------------------------
// gateway events
// ---------------------------------------------------------------------------

type gatewayClient struct {
	base  string
	token string
	hc    *http.Client
}

func newGatewayClient(base, token string, timeout time.Duration) *gatewayClient {
	return &gatewayClient{
		base:  strings.TrimRight(base, "/"),
		token: strings.TrimSpace(token),
		hc:    &http.Client{Timeout: timeout},
	}
}

type eventPage struct {
	Events     []LedgerEvent `json:"events"`
	NextCursor int64         `json:"next_cursor"`
	HasMore    bool          `json:"has_more"`
}

// events pages forward from the oldest retained event until it reaches max or the ledger's
// end. Payloads are decoded with UseNumber so asset amounts stay exact.
func (g *gatewayClient) events(ctx context.Context, max int) ([]LedgerEvent, error) {
	if g.token == "" {
		return nil, fmt.Errorf("gateway events token is not configured")
	}
	if max <= 0 {
		max = 20000
	}
	all := make([]LedgerEvent, 0)
	cursor := int64(0)
	for len(all) < max {
		limit := 1000
		if remaining := max - len(all); remaining < limit {
			limit = remaining
		}
		pageURL := fmt.Sprintf("%s/bridge/events?cursor=%d&limit=%d", g.base, cursor, limit)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+g.token)
		resp, err := g.hc.Do(req)
		if err != nil {
			return nil, fmt.Errorf("gateway events: %w", err)
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode/100 != 2 {
			return nil, fmt.Errorf("gateway events: HTTP %d: %s", resp.StatusCode, truncateString(string(raw), 200))
		}
		var page eventPage
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&page); err != nil {
			return nil, fmt.Errorf("gateway events: decode: %w", err)
		}
		all = append(all, page.Events...)
		if !page.HasMore || len(page.Events) == 0 || page.NextCursor <= cursor {
			break
		}
		cursor = page.NextCursor
	}
	return all, nil
}

func truncateString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
