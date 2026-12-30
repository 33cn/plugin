package neutrino

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
)

/*
 * Batch transport for the address-index deposit source.
 *
 * btcd has no multi-address search RPC, but its JSON-RPC server accepts an HTTP request whose body
 * is an array of requests and answers with an array of responses (the JSON-RPC 2.0 batch shape).
 * Issuing one searchrawtransactions per registered script therefore becomes one HTTP round trip per
 * batch instead of one per script, which is what makes tens of thousands of addresses scan in
 * seconds over a link with 10-20ms RTT.
 *
 * A sub-request that fails only fails its own script: the response's error object is preserved as
 * *btcjson.RPCError so the scanner's existing isNoHistoryError (-5) handling keeps working. Only a
 * transport-level failure (HTTP status, unreadable or oversized body, missing/duplicate ids) fails
 * the whole batch; the item then carries batchFailure so the scanner can retry each script once on
 * the per-script path. Timeouts are deliberately excluded from that retry (a half-open tunnel would
 * otherwise cost one timeout per script), and an oversized body is excluded too (the per-script path
 * would refetch the same data).
 */

const (
	// depositAddrIndexBatchTimeout bounds one HTTP batch round trip. It is independent of the poll
	// interval: the worker must not stall forever on a hung connection.
	depositAddrIndexBatchTimeout = 60 * time.Second
	// maxDepositBatchResponseBytes bounds the response body of one batch. A larger reply would
	// already mean several thousand transactions for the batch, and is treated as a failed batch
	// (its scripts keep their watermarks and retry next round) instead of being buffered blindly.
	maxDepositBatchResponseBytes = 64 << 20
)

// depositAddrIndexBatchItem is the outcome of one searchrawtransactions sub-request.
type depositAddrIndexBatchItem struct {
	// Results is the page returned for the address. Nil when Err is set.
	Results []*btcjson.SearchRawTransactionsResult
	// Err is either a JSON-RPC error (*btcjson.RPCError, including -5 "no history") or a
	// batch-wide transport error.
	Err error
	// batchFailure marks Err as a whole-batch failure rather than this script's own RPC error.
	batchFailure bool
	// fallbackAllowed is set on a whole-batch failure that the scanner may retry on the per-script
	// path. It is false for timeouts (per-script retries would each wait out the same stall) and
	// for responses over maxDepositBatchResponseBytes (the per-script path would hit the same data).
	fallbackAllowed bool
}

// depositAddrIndexBatchStats are the per-call counters a scan round aggregates.
type depositAddrIndexBatchStats struct {
	// Requests is the number of HTTP round trips.
	Requests int
	// SubRequests is the number of searchrawtransactions sub-requests.
	SubRequests int
	// ResponseBytes is the number of response body bytes read.
	ResponseBytes int64
}

// depositAddrIndexBatchRPC is the batch counterpart of depositAddrIndexRPC. It is an interface so
// tests can inject a fake; production uses depositHTTPBatchRPC.
type depositAddrIndexBatchRPC interface {
	SearchRawTransactionsBatch(ctx context.Context, addrs []btcutil.Address) ([]depositAddrIndexBatchItem, depositAddrIndexBatchStats)
}

// depositHTTPBatchRPC posts JSON-RPC batches directly to btcd over net/http.
type depositHTTPBatchRPC struct {
	endpoint         string
	user             string
	pass             string
	client           *http.Client
	pageSize         int
	timeout          time.Duration
	maxResponseBytes int64
}

// depositAddrIndexBatchResponse is the subset of a JSON-RPC response the batch parser needs. The
// id is kept raw because btcd echoes the numeric id we sent, while a malformed-batch reply may
// omit it entirely.
type depositAddrIndexBatchResponse struct {
	Result json.RawMessage   `json:"result"`
	Error  *btcjson.RPCError `json:"error"`
	ID     json.RawMessage   `json:"id"`
}

// newDepositHTTPBatchRPC builds the batch transport from the same connection settings the JSON-RPC
// client uses. The caller falls back to per-script queries when this returns an error.
func newDepositHTTPBatchRPC(cfg *btcRPCConfig, pageSize int) (*depositHTTPBatchRPC, error) {
	if cfg == nil || strings.TrimSpace(cfg.Host) == "" {
		return nil, fmt.Errorf("neutrino.btcRPC.host is empty")
	}
	conn, err := cfg.toConnConfig()
	if err != nil {
		return nil, fmt.Errorf("build btc RPC connection config: %w", err)
	}
	endpoint := conn.Host
	if !strings.Contains(endpoint, "://") {
		scheme := "https"
		if conn.DisableTLS {
			scheme = "http"
		}
		endpoint = scheme + "://" + endpoint
	}
	endpoint = strings.TrimRight(endpoint, "/")

	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Do not route btcd RPC through an HTTP proxy inherited from the environment: the JSON-RPC
	// client does not, and a proxy here would silently change which node is queried.
	transport.Proxy = nil
	if !conn.DisableTLS && len(conn.Certificates) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(conn.Certificates) {
			return nil, fmt.Errorf("btcRPC.certFile contains no usable certificate")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool}
	}
	if pageSize <= 0 {
		pageSize = depositAddrIndexSearchPageSize
	}
	return &depositHTTPBatchRPC{
		endpoint:         endpoint,
		user:             conn.User,
		pass:             conn.Pass,
		client:           &http.Client{Transport: transport},
		pageSize:         pageSize,
		timeout:          depositAddrIndexBatchTimeout,
		maxResponseBytes: maxDepositBatchResponseBytes,
	}, nil
}

// depositAddrIndexBatchRequestBody returns the JSON array of searchrawtransactions requests. The
// sub-commands are built with btcjson.NewSearchRawTransactionsCmd so the parameter order always
// matches btcd (address, verbose, skip, count, vinExtra, reverse, filterAddrs).
func depositAddrIndexBatchRequestBody(addrs []btcutil.Address, pageSize int) ([]byte, error) {
	var body bytes.Buffer
	body.WriteByte('[')
	verbose := 1
	skip := 0
	count := pageSize
	reverse := true
	for i, addr := range addrs {
		if i > 0 {
			body.WriteByte(',')
		}
		cmd := btcjson.NewSearchRawTransactionsCmd(addr.EncodeAddress(), &verbose, &skip, &count,
			nil, &reverse, nil)
		raw, err := btcjson.MarshalCmd(btcjson.RpcVersion1, i+1, cmd)
		if err != nil {
			return nil, fmt.Errorf("marshal searchrawtransactions for %s: %w", addr, err)
		}
		body.Write(raw)
	}
	body.WriteByte(']')
	return body.Bytes(), nil
}

// SearchRawTransactionsBatch sends one request per address and matches responses back by id. The
// returned slice is in the same order as addrs; every address always has an item, so a whole-batch
// failure is reported per address (with fallbackAllowed telling the scanner whether a per-script
// retry is worthwhile) rather than as a single batch-wide error.
func (b *depositHTTPBatchRPC) SearchRawTransactionsBatch(ctx context.Context,
	addrs []btcutil.Address) ([]depositAddrIndexBatchItem, depositAddrIndexBatchStats) {

	items := make([]depositAddrIndexBatchItem, len(addrs))
	stats := depositAddrIndexBatchStats{}
	if len(addrs) == 0 {
		return items, stats
	}
	failAll := func(err error, fallbackAllowed bool) ([]depositAddrIndexBatchItem, depositAddrIndexBatchStats) {
		for i := range items {
			items[i].Err = err
			items[i].batchFailure = true
			items[i].fallbackAllowed = fallbackAllowed
		}
		return items, stats
	}

	body, err := depositAddrIndexBatchRequestBody(addrs, b.pageSize)
	if err != nil {
		return failAll(err, true)
	}
	timeout := b.timeout
	if timeout <= 0 {
		timeout = depositAddrIndexBatchTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, b.endpoint, bytes.NewReader(body))
	if err != nil {
		return failAll(fmt.Errorf("build batch request: %w", err), true)
	}
	req.Header.Set("Content-Type", "application/json")
	if b.user != "" || b.pass != "" {
		req.SetBasicAuth(b.user, b.pass)
	}
	stats.Requests = 1
	stats.SubRequests = len(addrs)

	resp, err := b.client.Do(req)
	if err != nil {
		wrapped := fmt.Errorf("post batch request: %w", err)
		return failAll(wrapped, !depositBatchFailureIsTimeout(wrapped))
	}
	defer resp.Body.Close()
	limit := b.maxResponseBytes
	if limit <= 0 {
		limit = maxDepositBatchResponseBytes
	}
	// Read one byte past the limit so an oversized body is detected without buffering all of it.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		wrapped := fmt.Errorf("read batch response: %w", err)
		return failAll(wrapped, !depositBatchFailureIsTimeout(wrapped))
	}
	stats.ResponseBytes = int64(len(raw))
	if int64(len(raw)) > limit {
		// Do not fall back per script: the same oversized data would be re-fetched one page at a
		// time, and the round would stall on it. The batch stays failed until the response shrinks.
		return failAll(fmt.Errorf("batch response exceeds %d bytes", limit), false)
	}
	if resp.StatusCode != http.StatusOK {
		return failAll(fmt.Errorf("batch request returned HTTP %d: %s", resp.StatusCode,
			strings.TrimSpace(string(truncateForError(raw)))), true)
	}

	responses, err := depositParseBatchResponses(raw)
	if err != nil {
		// A malformed batch can still be retried one script at a time.
		return failAll(err, true)
	}
	for i, addr := range addrs {
		response, ok := responses[i+1]
		if !ok {
			items[i].Err = fmt.Errorf("batch response missing for %s", addr)
			continue
		}
		if response.Error != nil {
			items[i].Err = response.Error
			continue
		}
		var results []*btcjson.SearchRawTransactionsResult
		if len(response.Result) > 0 && string(response.Result) != "null" {
			if err := json.Unmarshal(response.Result, &results); err != nil {
				items[i].Err = fmt.Errorf("decode batch result for %s: %w", addr, err)
				continue
			}
		}
		items[i].Results = results
	}
	return items, stats
}

// depositParseBatchResponses parses a batch response body and indexes it by request id. A single
// object (btcd's answer to an unparsable batch) or an empty array yields an error for the batch.
func depositParseBatchResponses(raw []byte) (map[int]depositAddrIndexBatchResponse, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty batch response")
	}
	if trimmed[0] != '[' {
		var single depositAddrIndexBatchResponse
		if err := json.Unmarshal(trimmed, &single); err != nil {
			return nil, fmt.Errorf("decode batch response: %w", err)
		}
		return nil, fmt.Errorf("batch response was not an array: %s", strings.TrimSpace(string(truncateForError(trimmed))))
	}
	var responses []depositAddrIndexBatchResponse
	if err := json.Unmarshal(trimmed, &responses); err != nil {
		return nil, fmt.Errorf("decode batch response array: %w", err)
	}
	if len(responses) == 0 {
		return nil, fmt.Errorf("empty batch response array")
	}
	byID := make(map[int]depositAddrIndexBatchResponse, len(responses))
	for _, response := range responses {
		id, ok := depositBatchResponseID(response.ID)
		if !ok {
			return nil, fmt.Errorf("batch response has no usable id")
		}
		if _, dup := byID[id]; dup {
			return nil, fmt.Errorf("batch response repeats id %d", id)
		}
		byID[id] = response
	}
	return byID, nil
}

// depositBatchResponseID decodes an id sent as a JSON number (btcd echoes the number it received)
// or, defensively, as a string.
func depositBatchResponseID(raw json.RawMessage) (int, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var number int
	if err := json.Unmarshal(raw, &number); err == nil {
		return number, true
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		parsed, err := strconv.Atoi(text)
		if err == nil {
			return parsed, true
		}
	}
	return 0, false
}

// truncateForError keeps error messages bounded even when the server returns a large body.
func truncateForError(raw []byte) []byte {
	const limit = 256
	if len(raw) <= limit {
		return raw
	}
	return raw[:limit]
}

// depositBatchFailureIsTimeout reports whether a batch-wide failure is a deadline/timeout. Such a
// failure must not be retried per script: on a half-open tunnel every script would wait out the
// same timeout and turn one round into tens of minutes.
func depositBatchFailureIsTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}
