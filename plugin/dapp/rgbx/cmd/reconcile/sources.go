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
	"strconv"
	"strings"
	"time"

	"github.com/33cn/chain33/types"
	"github.com/33cn/plugin/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb20"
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
	view.Precision = info.GetPrecision()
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

// effectiveBridgeConfig reads the merged (global + asset) bridge config for a scope. An
// empty scope addresses the global record. This is the same query the demo's Governance tab
// uses; it is read-only.
func (c *chain33Client) effectiveBridgeConfig(ctx context.Context, scope string) (*rtypes.EffectiveBridgeConfig, error) {
	out := &rtypes.EffectiveBridgeConfig{}
	if err := c.query(ctx, "GetEffectiveBridgeConfig", &types.ReqString{Data: scope}, out); err != nil {
		return nil, err
	}
	return out, nil
}

// crossChainInfo reads the on-chain cross-chain record (asset kind, precision, TSS address,
// symbols). String fields are exposed as labels on an info metric; numeric fields as gauges.
func (c *chain33Client) crossChainInfo(ctx context.Context, symbol string) (*rtypes.CrossChainInfo, error) {
	out := &rtypes.CrossChainInfo{}
	if err := c.query(ctx, "GetCrossChainInfo", &types.ReqString{Data: symbol}, out); err != nil {
		return nil, err
	}
	return out, nil
}

// crossChainGenerations reads every threshold-key generation of an asset (read-only). The
// effective store returned by GetCrossChainInfo is the current generation; this surfaces the
// historical generations and their status for reconciliation.
func (c *chain33Client) crossChainGenerations(ctx context.Context, symbol string) (*rtypes.CrossChainGenerations, error) {
	out := &rtypes.CrossChainGenerations{}
	if err := c.query(ctx, "GetCrossChainGenerations", &rtypes.ReqCrossChainGenerations{AssetSymbol: symbol}, out); err != nil {
		return nil, err
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// sidecar
// ---------------------------------------------------------------------------

type sidecarClient struct {
	conn   *grpc.ClientConn
	client pb.RgbSidecarClient
}

func dialSidecar(ctx context.Context, addr string) (*sidecarClient, error) {
	token, err := rgb20.ResolveSidecarAuthToken("")
	if err != nil {
		return nil, err
	}
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithBlock(),
	}
	if token != "" {
		opts = append(opts, grpc.WithUnaryInterceptor(rgb20.SidecarAuthUnaryInterceptor(token)))
	}
	conn, err := grpc.DialContext(ctx, addr, opts...)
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

// listUnspent sums the unspent outputs at addr. btcd has no wallet and does not implement the
// wallet RPC listunspent, so use the address index (searchrawtransactions) and confirm each
// candidate output with gettxout.
func (b *btcClient) listUnspent(ctx context.Context, addr string) (BTCView, error) {
	view := BTCView{}
	txs, err := b.searchAddressTxs(ctx, addr)
	if err != nil {
		return view, err
	}
	for _, tx := range txs {
		for _, v := range tx.Vout {
			if v.ScriptPubKey.Address != addr {
				matched := false
				for _, a := range v.ScriptPubKey.Addresses {
					if a == addr {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
			}
			spent, err := b.txOutSpent(ctx, tx.TxID, v.N)
			if err != nil {
				return view, err
			}
			if !spent {
				view.Sats += int64(v.Value*1e8 + 0.5)
				view.UTXOs++
			}
		}
	}
	view.Available = true
	return view, nil
}

type btcRawTx struct {
	TxID          string `json:"txid"`
	Confirmations int64  `json:"confirmations"`
	Vin           []struct {
		TxID     string `json:"txid"`
		Vout     uint32 `json:"vout"`
		Coinbase string `json:"coinbase"`
	} `json:"vin"`
	Vout []struct {
		N            uint32  `json:"n"`
		Value        float64 `json:"value"`
		ScriptPubKey struct {
			Address   string   `json:"address"`
			Addresses []string `json:"addresses"`
		} `json:"scriptPubKey"`
	} `json:"vout"`
}

func (b *btcClient) searchAddressTxs(ctx context.Context, addr string) ([]btcRawTx, error) {
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "1.0",
		"id":      "rgbx-reconcile",
		"method":  "searchrawtransactions",
		"params":  []any{addr, 1, 0, 100000},
	})
	if err != nil {
		return nil, err
	}
	raw, err := b.call(ctx, body)
	if err != nil {
		return nil, fmt.Errorf("btc searchrawtransactions: %w", err)
	}
	var out struct {
		Result []btcRawTx      `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("btc searchrawtransactions: decode: %w", err)
	}
	if len(out.Error) > 0 && string(out.Error) != "null" {
		return nil, fmt.Errorf("btc searchrawtransactions: %s", rpcErrorText(out.Error))
	}
	return out.Result, nil
}

// txOutSpent reports whether the output is spent (or unknown) according to gettxout.
func (b *btcClient) txOutSpent(ctx context.Context, txid string, n uint32) (bool, error) {
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "1.0",
		"id":      "rgbx-reconcile",
		"method":  "gettxout",
		"params":  []any{txid, n, true},
	})
	if err != nil {
		return true, err
	}
	raw, err := b.call(ctx, body)
	if err != nil {
		return true, fmt.Errorf("btc gettxout: %w", err)
	}
	var out struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return true, fmt.Errorf("btc gettxout: decode: %w", err)
	}
	if len(out.Error) > 0 && string(out.Error) != "null" {
		return true, fmt.Errorf("btc gettxout: %s", rpcErrorText(out.Error))
	}
	trimmed := strings.TrimSpace(string(out.Result))
	return trimmed == "" || trimmed == "null", nil
}

// callRPC posts one Bitcoin JSON-RPC request and returns the "result" member. It is used by
// the read-only finance fee derivation; the existing helpers keep their specialised decoding.
func (b *btcClient) callRPC(ctx context.Context, method string, params []any) (json.RawMessage, error) {
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "1.0",
		"id":      "rgbx-reconcile",
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, err
	}
	raw, err := b.call(ctx, body)
	if err != nil {
		return nil, err
	}
	var out struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("btc %s: decode: %w", method, err)
	}
	if len(out.Error) > 0 && string(out.Error) != "null" {
		return nil, fmt.Errorf("btc %s: %s", method, rpcErrorText(out.Error))
	}
	return out.Result, nil
}

// txFee derives a transaction's miner fee (inputs - outputs, in sats). It needs txindex on
// the BTC node to fetch the previous transactions, exactly like the demo's btc.txFee.
func (b *btcClient) txFee(ctx context.Context, txid string) (int64, error) {
	if b == nil {
		return 0, fmt.Errorf("BTC RPC is not configured")
	}
	raw, err := b.callRPC(ctx, "getrawtransaction", []any{txid, 1})
	if err != nil {
		return 0, err
	}
	var tx btcRawTx
	if err := json.Unmarshal(raw, &tx); err != nil {
		return 0, fmt.Errorf("btc getrawtransaction %s: decode: %w", txid, err)
	}

	prevCache := map[string]map[uint32]int64{}
	var inSats int64
	for _, vin := range tx.Vin {
		if vin.TxID == "" {
			return 0, fmt.Errorf("tx %s has a coinbase input", txid)
		}
		outs, ok := prevCache[vin.TxID]
		if !ok {
			prevRaw, err := b.callRPC(ctx, "getrawtransaction", []any{vin.TxID, 1})
			if err != nil {
				return 0, fmt.Errorf("prevout %s: %w", vin.TxID, err)
			}
			var prev btcRawTx
			if err := json.Unmarshal(prevRaw, &prev); err != nil {
				return 0, fmt.Errorf("prevout %s: decode: %w", vin.TxID, err)
			}
			outs = map[uint32]int64{}
			for _, v := range prev.Vout {
				outs[v.N] = satsFromBTC(v.Value)
			}
			prevCache[vin.TxID] = outs
		}
		value, ok := outs[vin.Vout]
		if !ok {
			return 0, fmt.Errorf("prevout %s:%d not found", vin.TxID, vin.Vout)
		}
		inSats += value
	}
	var outSats int64
	for _, v := range tx.Vout {
		outSats += satsFromBTC(v.Value)
	}
	if inSats < outSats {
		return 0, fmt.Errorf("tx %s inputs %d < outputs %d", txid, inSats, outSats)
	}
	return inSats - outSats, nil
}

func satsFromBTC(v float64) int64 {
	return int64(v*1e8 + 0.5)
}

// call posts one JSON-RPC request and returns the raw response body.
func (b *btcClient) call(ctx context.Context, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if b.user != "" || b.pass != "" {
		req.SetBasicAuth(b.user, b.pass)
	}
	resp, err := b.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, 8<<20))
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
	// The ledger API only pages forward. Start near the newest retained events when the
	// gateway exposes its last sequence number, matching the demo's ledgerEvents reader;
	// fall back to 0 when the unauthenticated metrics endpoint is unavailable.
	cursor := int64(0)
	if last, ok := g.lastEventSeq(ctx); ok && last > int64(max) {
		cursor = last - int64(max)
	}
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

// lastEventSeq reads the gateway's highest assigned ledger sequence from its unauthenticated
// /metrics endpoint. It is best-effort: any failure falls back to reading from cursor 0.
func (g *gatewayClient) lastEventSeq(ctx context.Context) (int64, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.base+"/metrics", nil)
	if err != nil {
		return 0, false
	}
	resp, err := g.hc.Do(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return 0, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, false
	}
	const metric = "rgb_gateway_event_last_seq "
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, metric) {
			continue
		}
		last, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, metric)), 10, 64)
		if err != nil {
			return 0, false
		}
		return last, true
	}
	return 0, false
}

func truncateString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
