package neutrino

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

// Tests for the JSON-RPC batch transport of the address-index deposit source. The HTTP side is
// exercised through httptest; the scanner side injects a fake depositAddrIndexBatchRPC.

// ---------- batch transport (HTTP) ----------

// batchTestAddr returns the address the scanner would query for a seed.
func batchTestAddr(t testing.TB, seed string) btcutil.Address {
	t.Helper()
	addr, err := btcutil.NewAddressWitnessScriptHash(testP2WSHDepositScript(seed)[2:],
		&chaincfg.RegressionNetParams)
	require.NoError(t, err)
	return addr
}

// decodeBatchRequest decodes the posted JSON array into per-request params.
func decodeBatchRequest(r *http.Request) ([][]json.RawMessage, error) {
	var requests []btcjson.Request
	if err := json.NewDecoder(r.Body).Decode(&requests); err != nil {
		return nil, err
	}
	params := make([][]json.RawMessage, 0, len(requests))
	for _, request := range requests {
		if request.Method != "searchrawtransactions" {
			return nil, fmt.Errorf("unexpected method %q", request.Method)
		}
		params = append(params, request.Params)
	}
	return params, nil
}

// Test_depositHTTPBatchRPC_mixedOutOfOrderResponses covers the happy path: responses arrive out of
// id order, one succeeds and two fail with distinct RPC errors. The error objects must survive so
// the scanner's -5 handling still applies.
func Test_depositHTTPBatchRPC_mixedOutOfOrderResponses(t *testing.T) {
	addrA := batchTestAddr(t, "batch-a")
	addrB := batchTestAddr(t, "batch-b")
	addrC := batchTestAddr(t, "batch-c")

	successPayload, err := json.Marshal([]*btcjson.SearchRawTransactionsResult{
		{Txid: "aa", Hex: "00"},
	})
	require.NoError(t, err)

	var paramsMu sync.Mutex
	var gotParams [][]json.RawMessage
	var gotUser, gotPass string
	var gotAuth bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		params, err := decodeBatchRequest(r)
		paramsMu.Lock()
		gotUser, gotPass, gotAuth, gotParams = user, pass, ok, params
		paramsMu.Unlock()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// Reply in reverse order: id 3 (success), id 2 (other error), id 1 (-5).
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `[
			{"result": %s, "error": null, "id": 3},
			{"result": null, "error": {"code": -32601, "message": "method disabled"}, "id": 2},
			{"result": null, "error": {"code": -5, "message": "No information available about address"}, "id": 1}
		]`, successPayload)
	}))
	defer server.Close()

	batch, err := newDepositHTTPBatchRPC(&btcRPCConfig{
		Host: server.URL, User: "rpcuser", Pass: "rpcpass", DisableTLS: true,
	}, depositAddrIndexSearchPageSize)
	require.NoError(t, err)

	items, stats := batch.SearchRawTransactionsBatch(context.Background(),
		[]btcutil.Address{addrA, addrB, addrC})
	require.Len(t, items, 3)
	require.True(t, isNoHistoryError(items[0].Err), "id 1 is a -5 no-history reply")
	var otherErr *btcjson.RPCError
	require.ErrorAs(t, items[1].Err, &otherErr)
	require.Equal(t, btcjson.RPCErrorCode(-32601), otherErr.Code)
	require.NoError(t, items[2].Err)
	require.Len(t, items[2].Results, 1)
	require.Equal(t, "aa", items[2].Results[0].Txid)

	require.Equal(t, 1, stats.Requests)
	require.Equal(t, 3, stats.SubRequests)
	require.Positive(t, stats.ResponseBytes)

	paramsMu.Lock()
	params := gotParams
	user, pass, authed := gotUser, gotPass, gotAuth
	paramsMu.Unlock()
	require.True(t, authed)
	require.Equal(t, "rpcuser", user)
	require.Equal(t, "rpcpass", pass)

	// Parameter order must come from btcjson, not a hand-written list.
	require.Len(t, params, 3)
	for i, itemParams := range params {
		require.Len(t, itemParams, 6)
		var address string
		var verbose, skip, count int
		var reverse bool
		require.NoError(t, json.Unmarshal(itemParams[0], &address))
		require.NoError(t, json.Unmarshal(itemParams[1], &verbose))
		require.NoError(t, json.Unmarshal(itemParams[2], &skip))
		require.NoError(t, json.Unmarshal(itemParams[3], &count))
		require.NoError(t, json.Unmarshal(itemParams[5], &reverse))
		require.Equal(t, []btcutil.Address{addrA, addrB, addrC}[i].EncodeAddress(), address)
		require.Equal(t, 1, verbose)
		require.Equal(t, 0, skip)
		require.Equal(t, depositAddrIndexSearchPageSize, count)
		require.True(t, reverse)
	}
}

// Test_depositHTTPBatchRPC_httpErrorFailsWholeBatch checks that a transport-level failure is
// reported on every address, not as a silently empty batch.
func Test_depositHTTPBatchRPC_httpErrorFailsWholeBatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "node unavailable", http.StatusInternalServerError)
	}))
	defer server.Close()

	batch, err := newDepositHTTPBatchRPC(&btcRPCConfig{Host: server.URL, DisableTLS: true},
		depositAddrIndexSearchPageSize)
	require.NoError(t, err)

	items, stats := batch.SearchRawTransactionsBatch(context.Background(),
		[]btcutil.Address{batchTestAddr(t, "err-a"), batchTestAddr(t, "err-b")})
	require.Len(t, items, 2)
	for _, item := range items {
		require.Error(t, item.Err)
		require.Contains(t, item.Err.Error(), "HTTP 500")
	}
	require.Equal(t, 1, stats.Requests)
	require.Equal(t, 2, stats.SubRequests)
}

// Test_depositHTTPBatchRPC_emptyArrayFailsBatch checks that an empty response array (nothing
// matched) fails the batch instead of looking like "no history" for every script.
func Test_depositHTTPBatchRPC_emptyArrayFailsBatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]\n"))
	}))
	defer server.Close()

	batch, err := newDepositHTTPBatchRPC(&btcRPCConfig{Host: server.URL, DisableTLS: true},
		depositAddrIndexSearchPageSize)
	require.NoError(t, err)

	items, _ := batch.SearchRawTransactionsBatch(context.Background(),
		[]btcutil.Address{batchTestAddr(t, "empty-a")})
	require.Len(t, items, 1)
	require.Error(t, items[0].Err)
	require.False(t, isNoHistoryError(items[0].Err))
}

// Test_depositHTTPBatchRPC_skipsEmptyInput: with no addresses there is no HTTP call at all.
func Test_depositHTTPBatchRPC_skipsEmptyInput(t *testing.T) {
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))
	defer server.Close()

	batch, err := newDepositHTTPBatchRPC(&btcRPCConfig{Host: server.URL, DisableTLS: true},
		depositAddrIndexSearchPageSize)
	require.NoError(t, err)
	items, stats := batch.SearchRawTransactionsBatch(context.Background(), nil)
	require.Empty(t, items)
	require.Zero(t, stats.Requests)
	require.False(t, called)
}

// Test_newDepositHTTPBatchRPC_requiresHost checks the constructor failure that makes the scanner
// fall back to per-script queries.
func Test_newDepositHTTPBatchRPC_requiresHost(t *testing.T) {
	_, err := newDepositHTTPBatchRPC(&btcRPCConfig{}, depositAddrIndexSearchPageSize)
	require.Error(t, err)
	_, err = newDepositHTTPBatchRPC(nil, depositAddrIndexSearchPageSize)
	require.Error(t, err)
}

// ---------- scanner with the batch transport ----------

// fakeDepositAddrIndexBatchRPC answers a batch from per-address fixtures. A missing address is
// reported as btcd's -5, and errs models a transport-level failure for that address.
type fakeDepositAddrIndexBatchRPC struct {
	mu          sync.Mutex
	calls       int
	subRequests int
	results     map[string][]*btcjson.SearchRawTransactionsResult
	errs        map[string]error
}

func newFakeDepositAddrIndexBatchRPC() *fakeDepositAddrIndexBatchRPC {
	return &fakeDepositAddrIndexBatchRPC{
		results: make(map[string][]*btcjson.SearchRawTransactionsResult),
		errs:    make(map[string]error),
	}
}

func (f *fakeDepositAddrIndexBatchRPC) SearchRawTransactionsBatch(_ context.Context,
	addrs []btcutil.Address) ([]depositAddrIndexBatchItem, depositAddrIndexBatchStats) {
	f.mu.Lock()
	f.calls++
	f.subRequests += len(addrs)
	f.mu.Unlock()

	items := make([]depositAddrIndexBatchItem, len(addrs))
	for i, addr := range addrs {
		key := addr.String()
		if err, ok := f.errs[key]; ok {
			items[i].Err = err
			continue
		}
		if results, ok := f.results[key]; ok {
			items[i].Results = results
			continue
		}
		items[i].Err = &btcjson.RPCError{
			Code:    btcjson.ErrRPCNoTxInfo,
			Message: "No information available about address",
		}
	}
	return items, depositAddrIndexBatchStats{
		Requests:      1,
		SubRequests:   len(addrs),
		ResponseBytes: int64(len(addrs) * 2),
	}
}

func (f *fakeDepositAddrIndexBatchRPC) counters() (calls, subRequests int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.subRequests
}

// Test_depositAddrIndexScanner_batchCallCount checks the core scaling property: N scripts produce
// ceil(N/batchSize) batch calls and exactly N sub-requests, with no per-script RPC left.
func Test_depositAddrIndexScanner_batchCallCount(t *testing.T) {
	const scriptCount = 5
	scripts := make([]depositScriptEntry, 0, scriptCount)
	for i := 0; i < scriptCount; i++ {
		userID := fmt.Sprintf("batch-user-%d", i)
		scripts = append(scripts, depositScriptEntry{userID: userID, pkScript: testP2WSHDepositScript(userID)})
	}

	rpc := newFakeDepositAddrIndexRPC(10)
	batch := newFakeDepositAddrIndexBatchRPC()
	var commits []*btcPendingTx
	watermarks := make(map[string]int64)
	scanner := newTestDepositAddrIndexScanner(rpc, scripts, watermarks, &commits)
	scanner.batch = batch

	scanner.scanOnce(context.Background())

	calls, subRequests := batch.counters()
	require.Equal(t, 3, calls, "ceil(5/2) batch requests")
	require.Equal(t, scriptCount, subRequests)
	require.Zero(t, rpc.searchCalls, "the first page must not use the per-script RPC")
	for _, script := range scripts {
		require.Equal(t, int64(5), watermarks[testDepositEntryKey(script)])
	}
}

// Test_depositAddrIndexScanner_batchScriptErrorIsolation models per-script RPC errors inside an
// otherwise healthy batch: only those scripts' watermarks stay put, the other batch advances, and
// the failed round is retried at the same tip. (Whole-batch transport failures are covered below.)
func Test_depositAddrIndexScanner_batchScriptErrorIsolation(t *testing.T) {
	scriptA := testP2WSHDepositScript("fail-a")
	scriptB := testP2WSHDepositScript("fail-b")
	scriptC := testP2WSHDepositScript("ok-c")
	scriptD := testP2WSHDepositScript("ok-d")
	scripts := []depositScriptEntry{
		{userID: "fail-a", pkScript: scriptA},
		{userID: "fail-b", pkScript: scriptB},
		{userID: "ok-c", pkScript: scriptC},
		{userID: "ok-d", pkScript: scriptD},
	}

	rpc := newFakeDepositAddrIndexRPC(10)
	batch := newFakeDepositAddrIndexBatchRPC()
	// batchSize is 2 in the test helper: A and B each report their own RPC error, C and D succeed.
	scriptErr := fmt.Errorf("searchrawtransactions failed for this script")
	batch.errs[batchTestAddr(t, "fail-a").EncodeAddress()] = scriptErr
	batch.errs[batchTestAddr(t, "fail-b").EncodeAddress()] = scriptErr

	var commits []*btcPendingTx
	watermarks := make(map[string]int64)
	scanner := newTestDepositAddrIndexScanner(rpc, scripts, watermarks, &commits)
	scanner.batch = batch

	scanner.scanOnce(context.Background())
	require.Zero(t, watermarks[testDepositScriptKey("fail-a")])
	require.Zero(t, watermarks[testDepositScriptKey("fail-b")])
	require.Equal(t, int64(5), watermarks[testDepositScriptKey("ok-c")])
	require.Equal(t, int64(5), watermarks[testDepositScriptKey("ok-d")])

	// The failed round must not arm the tip gate, so the unchanged tip is scanned again.
	callsBefore, _ := batch.counters()
	scanner.scanOnce(context.Background())
	callsAfter, _ := batch.counters()
	require.Equal(t, callsBefore+2, callsAfter, "both batches are queried again on the retry")
}

// Test_depositAddrIndexScanner_batchNoHistoryAdvancesWatermark: a -5 sub-response is an empty,
// fully scanned range and advances the watermark without any per-script call.
func Test_depositAddrIndexScanner_batchNoHistoryAdvancesWatermark(t *testing.T) {
	scriptA := testP2WSHDepositScript("no-history-batch")
	rpc := newFakeDepositAddrIndexRPC(10)
	batch := newFakeDepositAddrIndexBatchRPC()
	var commits []*btcPendingTx
	watermarks := make(map[string]int64)
	scanner := newTestDepositAddrIndexScanner(rpc, []depositScriptEntry{
		{userID: "no-history-batch", pkScript: scriptA},
	}, watermarks, &commits)
	scanner.batch = batch

	scanner.scanOnce(context.Background())

	require.Empty(t, commits)
	require.Equal(t, int64(5), watermarks[testDepositScriptKey("no-history-batch")])
	require.Zero(t, rpc.searchCalls)
}

// continuationRecordingRPC wraps the standard fake and records every continuation page request.
type continuationRecordingRPC struct {
	*fakeDepositAddrIndexRPC
	skips []int
	pages map[int][]*btcjson.SearchRawTransactionsResult
}

func (r *continuationRecordingRPC) SearchRawTransactionsVerbose(_ btcutil.Address, skip, _ int,
	_ bool, _ bool, _ []string) ([]*btcjson.SearchRawTransactionsResult, error) {
	r.skips = append(r.skips, skip)
	if page, ok := r.pages[skip]; ok {
		return page, nil
	}
	return nil, &btcjson.RPCError{Code: btcjson.ErrRPCNoTxInfo}
}

// Test_depositAddrIndexScanner_batchContinuationPages checks that only the first page comes from
// the batch: an active address with a full first page still pages through the per-script RPC.
func Test_depositAddrIndexScanner_batchContinuationPages(t *testing.T) {
	scriptA := testP2WSHDepositScript("paged")
	// A full first page with no block hash keeps the reverse cutoff inert and forces a next page.
	firstPage := make([]*btcjson.SearchRawTransactionsResult, depositAddrIndexSearchPageSize)
	for i := range firstPage {
		firstPage[i] = &btcjson.SearchRawTransactionsResult{Txid: fmt.Sprintf("%064x", i)}
	}
	rpc := &continuationRecordingRPC{
		fakeDepositAddrIndexRPC: newFakeDepositAddrIndexRPC(10),
		pages: map[int][]*btcjson.SearchRawTransactionsResult{
			depositAddrIndexSearchPageSize: {{Txid: "tail"}},
		},
	}
	batch := newFakeDepositAddrIndexBatchRPC()
	batch.results[batchTestAddr(t, "paged").EncodeAddress()] = firstPage

	var commits []*btcPendingTx
	watermarks := make(map[string]int64)
	scanner := newTestDepositAddrIndexScanner(rpc, []depositScriptEntry{
		{userID: "paged", pkScript: scriptA},
	}, watermarks, &commits)
	scanner.batch = batch
	scanner.batchSize = 8

	scanner.scanOnce(context.Background())

	require.Equal(t, []int{depositAddrIndexSearchPageSize}, rpc.skips,
		"exactly one continuation request, for the second page")
	calls, subRequests := batch.counters()
	require.Equal(t, 1, calls)
	require.Equal(t, 1, subRequests)
	require.Equal(t, int64(5), watermarks[testDepositScriptKey("paged")])
}

// Test_depositAddrIndexScanner_batchLargeN verifies the 10k-script round structure without any
// network latency: 10000 scripts become ceil(10000/32) batch calls and 10000 sub-requests.
func Test_depositAddrIndexScanner_batchLargeN(t *testing.T) {
	const n = 10000
	scripts := make([]depositScriptEntry, 0, n)
	for i := 0; i < n; i++ {
		userID := fmt.Sprintf("large-user-%06d", i)
		scripts = append(scripts, depositScriptEntry{userID: userID, pkScript: testP2WSHDepositScript(userID)})
	}
	rpc := newFakeDepositAddrIndexRPC(10)
	batch := newFakeDepositAddrIndexBatchRPC()
	var commits []*btcPendingTx
	watermarks := make(map[string]int64, n)
	scanner := newTestDepositAddrIndexScanner(rpc, scripts, watermarks, &commits)
	scanner.batch = batch
	scanner.batchSize = defaultDepositSearchBatchSize
	scanner.concurrency = defaultDepositSearchConcurrency

	scanner.scanOnce(context.Background())

	calls, subRequests := batch.counters()
	require.Equal(t, (n+defaultDepositSearchBatchSize-1)/defaultDepositSearchBatchSize, calls)
	require.Equal(t, n, subRequests)
	require.Zero(t, rpc.searchCalls)
	require.Len(t, watermarks, n)
	require.Equal(t, int64(5), watermarks[testDepositScriptKey("large-user-000000")])
	require.Equal(t, int64(5), watermarks[testDepositScriptKey(fmt.Sprintf("large-user-%06d", n-1))])
}

// Test_depositAddrIndexScanner_batchHTTPFailureFallsBackPerScript: a whole-batch transport failure
// (HTTP 500 here) makes the scanner retry each script on the existing per-script RPC, so a broken
// batch endpoint does not silently stop deposit discovery.
func Test_depositAddrIndexScanner_batchHTTPFailureFallsBackPerScript(t *testing.T) {
	var requests int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		http.Error(w, "node unavailable", http.StatusInternalServerError)
	}))
	defer server.Close()

	batch, err := newDepositHTTPBatchRPC(&btcRPCConfig{Host: server.URL, DisableTLS: true},
		depositAddrIndexSearchPageSize)
	require.NoError(t, err)

	const scriptCount = 4
	scripts := make([]depositScriptEntry, 0, scriptCount)
	for i := 0; i < scriptCount; i++ {
		userID := fmt.Sprintf("fallback-user-%d", i)
		scripts = append(scripts, depositScriptEntry{userID: userID, pkScript: testP2WSHDepositScript(userID)})
	}
	// No results: the per-script fallback answers -5 for every script, which still advances the
	// watermark, proving the fallback actually ran.
	rpc := newFakeDepositAddrIndexRPC(10)
	var commits []*btcPendingTx
	watermarks := make(map[string]int64)
	scanner := newTestDepositAddrIndexScanner(rpc, scripts, watermarks, &commits)
	scanner.batch = batch

	scanner.scanOnce(context.Background())

	require.Equal(t, int32(scriptCount/2), atomic.LoadInt32(&requests), "ceil(4/2) batch attempts")
	require.Equal(t, scriptCount, rpc.searchCalls, "each script retried once on the per-script path")
	for _, script := range scripts {
		require.Equal(t, int64(5), watermarks[testDepositEntryKey(script)])
	}
}

// Test_depositAddrIndexScanner_batchTimeoutDoesNotFallBack: a timeout must not trigger per-script
// retries, otherwise a half-open tunnel would make every script wait out the same timeout.
func Test_depositAddrIndexScanner_batchTimeoutDoesNotFallBack(t *testing.T) {
	// The handler is held open until the test releases it; the client has already timed out by
	// then, so it sees a deadline error. (Relying on r.Context().Done() would deadlock Close: an
	// HTTP/1.1 server does not always observe the client disconnect here.)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer func() {
		close(release)
		server.Close()
	}()

	batch, err := newDepositHTTPBatchRPC(&btcRPCConfig{Host: server.URL, DisableTLS: true},
		depositAddrIndexSearchPageSize)
	require.NoError(t, err)
	batch.timeout = 30 * time.Millisecond

	const scriptCount = 2
	scripts := make([]depositScriptEntry, 0, scriptCount)
	for i := 0; i < scriptCount; i++ {
		userID := fmt.Sprintf("timeout-user-%d", i)
		scripts = append(scripts, depositScriptEntry{userID: userID, pkScript: testP2WSHDepositScript(userID)})
	}
	rpc := newFakeDepositAddrIndexRPC(10)
	var commits []*btcPendingTx
	watermarks := make(map[string]int64)
	scanner := newTestDepositAddrIndexScanner(rpc, scripts, watermarks, &commits)
	scanner.batch = batch

	scanner.scanOnce(context.Background())

	require.Zero(t, rpc.searchCalls, "a timeout must not be retried per script")
	for _, script := range scripts {
		require.Zero(t, watermarks[testDepositEntryKey(script)])
	}
}

// Test_depositHTTPBatchRPC_responseLimitFailsBatch checks that an oversized response is rejected
// before it is buffered and marks the whole batch failed.
func Test_depositHTTPBatchRPC_responseLimitFailsBatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, 256)) // larger than the test limit below
	}))
	defer server.Close()

	batch, err := newDepositHTTPBatchRPC(&btcRPCConfig{Host: server.URL, DisableTLS: true},
		depositAddrIndexSearchPageSize)
	require.NoError(t, err)
	batch.maxResponseBytes = 32

	items, stats := batch.SearchRawTransactionsBatch(context.Background(),
		[]btcutil.Address{batchTestAddr(t, "limit-a"), batchTestAddr(t, "limit-b")})
	require.Len(t, items, 2)
	for _, item := range items {
		require.Error(t, item.Err)
		require.Contains(t, item.Err.Error(), "exceeds 32 bytes")
		require.True(t, item.batchFailure)
		require.False(t, item.fallbackAllowed, "an oversized reply must not be re-fetched per script")
	}
	require.EqualValues(t, 33, stats.ResponseBytes, "reads at most limit+1 bytes")
}

// Test_depositAddrIndexScanner_batchOversizeResponseNoWatermark: an oversized batch reply leaves
// every script's watermark in place and does not fall back per script.
func Test_depositAddrIndexScanner_batchOversizeResponseNoWatermark(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, 256))
	}))
	defer server.Close()

	batch, err := newDepositHTTPBatchRPC(&btcRPCConfig{Host: server.URL, DisableTLS: true},
		depositAddrIndexSearchPageSize)
	require.NoError(t, err)
	batch.maxResponseBytes = 32

	const scriptCount = 2
	scripts := make([]depositScriptEntry, 0, scriptCount)
	for i := 0; i < scriptCount; i++ {
		userID := fmt.Sprintf("oversize-user-%d", i)
		scripts = append(scripts, depositScriptEntry{userID: userID, pkScript: testP2WSHDepositScript(userID)})
	}
	rpc := newFakeDepositAddrIndexRPC(10)
	var commits []*btcPendingTx
	watermarks := make(map[string]int64)
	scanner := newTestDepositAddrIndexScanner(rpc, scripts, watermarks, &commits)
	scanner.batch = batch

	scanner.scanOnce(context.Background())

	require.Zero(t, rpc.searchCalls, "oversized replies must not be retried per script")
	for _, script := range scripts {
		require.Zero(t, watermarks[testDepositEntryKey(script)])
	}
}

// BenchmarkDepositAddrIndexBatchScanRound measures one full round over N scripts through the batch
// transport with a zero-latency fake. It reports the batch and sub-request counts per round; wall
// time here is decoding/CPU overhead, not network latency.
func BenchmarkDepositAddrIndexBatchScanRound(b *testing.B) {
	for _, n := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			scripts := make([]depositScriptEntry, 0, n)
			for i := 0; i < n; i++ {
				userID := fmt.Sprintf("bench-batch-%06d", i)
				scripts = append(scripts, depositScriptEntry{userID: userID, pkScript: testP2WSHDepositScript(userID)})
			}
			rpc := newFakeDepositAddrIndexRPC(10)
			batch := newFakeDepositAddrIndexBatchRPC()
			watermarks := make(map[string]int64, n)
			var commits []*btcPendingTx
			scanner := newTestDepositAddrIndexScanner(rpc, scripts, watermarks, &commits)
			scanner.batch = batch
			scanner.batchSize = defaultDepositSearchBatchSize
			scanner.concurrency = defaultDepositSearchConcurrency

			callsBefore, subBefore := batch.counters()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rpc.bestHeight++ // force a new best hash so the round is not gated
				scanner.scanOnce(context.Background())
			}
			b.StopTimer()
			callsAfter, subAfter := batch.counters()
			perOp := float64(b.N)
			b.ReportMetric(float64(callsAfter-callsBefore)/perOp, "batch/op")
			b.ReportMetric(float64(subAfter-subBefore)/perOp, "rpc/op")
		})
	}
}
