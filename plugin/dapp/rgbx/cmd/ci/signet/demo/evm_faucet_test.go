package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type faucetChainMock struct {
	mu            sync.Mutex
	methods       []string
	rawParams     map[string]any
	createParams  map[string]any
	lastCreatedTx string
	signPriv      string
	sentTx        string
	balance       int64
	txHash        string
	queryExecOK   bool
	queryHeight   int64
	rawTxErr      string
	createTxErr   string
	signRawTxCall bool
}

func newFaucetChainMock(t *testing.T) (*faucetChainMock, *httptest.Server) {
	t.Helper()
	m := &faucetChainMock{
		balance:     20000000000, // 200 BTY
		txHash:      "0x1111111111111111111111111111111111111111111111111111111111111111",
		queryExecOK: true,
		queryHeight: 1,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any               `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		m.mu.Lock()
		m.methods = append(m.methods, req.Method)
		m.mu.Unlock()
		write := func(result any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		switch req.Method {
		case "Chain33.CreateRawTransaction":
			var p map[string]any
			require.NoError(t, json.Unmarshal(req.Params[0], &p))
			m.mu.Lock()
			m.rawParams = p
			rawErr := m.rawTxErr
			m.mu.Unlock()
			if rawErr != "" {
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": 1, "message": rawErr}})
				return
			}
			m.mu.Lock()
			m.lastCreatedTx = "0xrawtx"
			m.mu.Unlock()
			write("0xrawtx")
		case "Chain33.CreateTransaction":
			var p map[string]any
			require.NoError(t, json.Unmarshal(req.Params[0], &p))
			m.mu.Lock()
			m.createParams = p
			createErr := m.createTxErr
			m.lastCreatedTx = "0xrgbxtx"
			m.mu.Unlock()
			if createErr != "" {
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": 1, "message": createErr}})
				return
			}
			write("0xrgbxtx")
		case "Chain33.SignRawTx":
			var p struct {
				Privkey string `json:"privkey"`
				TxHex   string `json:"txHex"`
			}
			require.NoError(t, json.Unmarshal(req.Params[0], &p))
			m.mu.Lock()
			require.Equal(t, m.lastCreatedTx, p.TxHex)
			m.signPriv = p.Privkey
			m.mu.Unlock()
			write("0xsignedtx")
		case "Chain33.SendTransaction":
			var p struct {
				Data string `json:"data"`
			}
			require.NoError(t, json.Unmarshal(req.Params[0], &p))
			require.Equal(t, "0xsignedtx", p.Data)
			m.mu.Lock()
			m.sentTx = p.Data
			hash := m.txHash
			m.mu.Unlock()
			write(hash)
		case "Chain33.QueryTransaction":
			var p struct {
				Hash string `json:"hash"`
			}
			require.NoError(t, json.Unmarshal(req.Params[0], &p))
			m.mu.Lock()
			hash, height, ok := m.txHash, m.queryHeight, m.queryExecOK
			m.mu.Unlock()
			require.Equal(t, hash, p.Hash)
			ty := int32(2)
			tyName := "ExecOk"
			if !ok {
				ty, tyName = 0, "ExecErr"
			}
			write(map[string]any{
				"height": height, "index": 0, "fullHash": hash, "actionName": "Transfer",
				"receipt": map[string]any{"ty": ty, "tyName": tyName},
			})
		case "Chain33.GetBalance":
			var p struct {
				Addresses []string `json:"addresses"`
			}
			require.NoError(t, json.Unmarshal(req.Params[0], &p))
			require.Len(t, p.Addresses, 1)
			m.mu.Lock()
			bal := m.balance
			m.mu.Unlock()
			write([]map[string]any{{"balance": bal}})
		default:
			t.Fatalf("unexpected RPC method %s", req.Method)
		}
	}))
	return m, srv
}

func faucetTestConfig(t *testing.T, rpcURL string) *Config {
	t.Helper()
	cfg := testEVMConfig(rpcURL)
	cfg.EVM.FaucetEnabled = true
	cfg.EVM.FaucetKey = "c8729f05b10cc74d40feeb00376e11aa5b50e92b369d778b31b6e902c528f141"
	require.NoError(t, normalizeEVMConfig(cfg))
	return cfg
}

func TestFaucetConfigDefaultsAndSafeConfig(t *testing.T) {
	cfg := testEVMConfig("http://127.0.0.1:8545")
	cfg.EVM.FaucetEnabled = true
	cfg.EVM.FaucetKey = "c8729f05b10cc74d40feeb00376e11aa5b50e92b369d778b31b6e902c528f141"
	require.NoError(t, normalizeEVMConfig(cfg))
	require.Equal(t, evmFaucetDefaultAmount, cfg.EVM.FaucetAmount)
	require.NotNil(t, cfg.EVM.FaucetCooldownSeconds)
	require.Equal(t, int64(60), *cfg.EVM.FaucetCooldownSeconds)
	require.Equal(t, uint32(8), cfg.EVM.NativePrecision)
	require.Equal(t, "c8729f05b10cc74d40feeb00376e11aa5b50e92b369d778b31b6e902c528f141", cfg.EVM.FaucetKey)

	safe := cfg.safe()
	require.True(t, safe.EVM.FaucetEnabled)
	require.Equal(t, evmFaucetDefaultAmount, safe.EVM.FaucetAmount)
	require.Equal(t, int64(60), safe.EVM.FaucetCooldownSeconds)
	require.Equal(t, uint32(8), safe.EVM.NativePrecision)
	raw, err := json.Marshal(safe)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "c8729f05b10cc74d40feeb00376e11aa5b50e92b369d778b31b6e902c528f141")
	require.NotContains(t, string(raw), `"faucetKey"`)

	// Disabled by default when the key is omitted.
	off := testEVMConfig("http://127.0.0.1:8545")
	require.NoError(t, normalizeEVMConfig(off))
	require.False(t, off.EVM.FaucetEnabled)
}

func TestFaucetConfigValidation(t *testing.T) {
	cfg := testEVMConfig("http://127.0.0.1:8545")
	cfg.EVM.FaucetEnabled = true
	cfg.EVM.FaucetAmount = evmFaucetMaxAmount + 1
	require.ErrorContains(t, normalizeEVMConfig(cfg), "faucetAmount")

	cfg = testEVMConfig("http://127.0.0.1:8545")
	cfg.EVM.FaucetEnabled = true
	cfg.EVM.FaucetAmount = -1
	require.ErrorContains(t, normalizeEVMConfig(cfg), "faucetAmount")

	cfg = testEVMConfig("http://127.0.0.1:8545")
	cfg.EVM.FaucetKey = "not-a-key"
	require.ErrorContains(t, normalizeEVMConfig(cfg), "faucetKey")

	cfg = testEVMConfig("http://127.0.0.1:8545")
	cfg.EVM.NativePrecision = 19
	require.ErrorContains(t, normalizeEVMConfig(cfg), "nativePrecision")

	// faucetCooldownSeconds: default 60, 0/1 allowed for local demo, negative/too large rejected.
	for _, sec := range []int64{0, 1, 60} {
		cfg = testEVMConfig("http://127.0.0.1:8545")
		v := sec
		cfg.EVM.FaucetCooldownSeconds = &v
		require.NoError(t, normalizeEVMConfig(cfg))
		require.Equal(t, sec, cfg.faucetCooldownSeconds())
	}
	cfg = testEVMConfig("http://127.0.0.1:8545")
	neg := int64(-1)
	cfg.EVM.FaucetCooldownSeconds = &neg
	require.ErrorContains(t, normalizeEVMConfig(cfg), "faucetCooldownSeconds")
	cfg = testEVMConfig("http://127.0.0.1:8545")
	tooBig := int64(86401)
	cfg.EVM.FaucetCooldownSeconds = &tooBig
	require.ErrorContains(t, normalizeEVMConfig(cfg), "faucetCooldownSeconds")

	cfg = testEVMConfig("http://127.0.0.1:8545")
	cfg.EVM.FaucetEnabled = true
	cfg.EVM.FaucetAmount = 123456
	require.NoError(t, normalizeEVMConfig(cfg))
	require.Equal(t, int64(123456), cfg.EVM.FaucetAmount)
}

func TestEVMFaucetHandlerDebitAndRateLimit(t *testing.T) {
	mock, srv := newFaucetChainMock(t)
	defer srv.Close()
	cfg := faucetTestConfig(t, srv.URL)
	a := &app{cfg: cfg, chain: newChain33(srv.URL), evm: newEVMClient(cfg)}
	mux := http.NewServeMux()
	a.routes(mux)

	base := time.Unix(1_700_000_000, 0)
	now := base
	a.faucetNow = func() time.Time { return now }

	addr := "0xABCDEFabcdefABCDEFabcdefABCDEFabcdefABCD"
	body, _ := json.Marshal(map[string]string{"address": addr})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/evm/faucet", bytes.NewReader(body)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp struct {
		Address         string `json:"address"`
		TxHash          string `json:"txHash"`
		Amount          int64  `json:"amount"`
		NativeSymbol    string `json:"nativeSymbol"`
		NativePrecision uint32 `json:"nativePrecision"`
		Committed       bool   `json:"committed"`
		ExecOk          bool   `json:"execOk"`
		Balance         int64  `json:"balance"`
		Display         string `json:"display"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, strings.ToLower(addr), resp.Address)
	require.Equal(t, mock.txHash, resp.TxHash)
	require.Equal(t, evmFaucetDefaultAmount, resp.Amount)
	require.Equal(t, "BTY", resp.NativeSymbol)
	require.Equal(t, uint32(8), resp.NativePrecision)
	require.True(t, resp.Committed)
	require.True(t, resp.ExecOk)
	require.Equal(t, mock.balance, resp.Balance)
	require.Equal(t, "200.00000000", resp.Display)

	mock.mu.Lock()
	require.Equal(t, []string{
		"Chain33.CreateRawTransaction",
		"Chain33.SignRawTx",
		"Chain33.SendTransaction",
		"Chain33.QueryTransaction",
		"Chain33.GetBalance",
	}, mock.methods)
	require.Equal(t, strings.ToLower(addr), strings.ToLower(mock.rawParams["to"].(string)))
	require.Equal(t, "coins", mock.rawParams["execer"])
	require.Equal(t, float64(evmFaucetDefaultAmount), mock.rawParams["amount"])
	require.Equal(t, cfg.EVM.FaucetKey, mock.signPriv)
	mock.mu.Unlock()

	// Immediate second claim for the same address is rate-limited.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/evm/faucet", bytes.NewReader(body)))
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.Contains(t, rec.Body.String(), "rate limited")

	// Another address is independent.
	otherBody, _ := json.Marshal(map[string]string{"address": "0x3333333333333333333333333333333333333333"})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/evm/faucet", bytes.NewReader(otherBody)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// After the cooldown the first address can claim again.
	now = base.Add(evmFaucetCooldown + time.Second)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/evm/faucet", bytes.NewReader(body)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestEVMFaucetHandlerRejectionsAndRollback(t *testing.T) {
	mock, srv := newFaucetChainMock(t)
	defer srv.Close()
	cfg := faucetTestConfig(t, srv.URL)
	a := &app{cfg: cfg, chain: newChain33(srv.URL), evm: newEVMClient(cfg)}
	mux := http.NewServeMux()
	a.routes(mux)

	// Invalid address.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/evm/faucet", strings.NewReader(`{"address":"0x12"}`)))
	require.Equal(t, http.StatusBadRequest, rec.Code)

	// Invalid JSON.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/evm/faucet", strings.NewReader(`{`)))
	require.Equal(t, http.StatusBadRequest, rec.Code)

	// Disabled by default.
	disabled := faucetTestConfig(t, srv.URL)
	disabled.EVM.FaucetEnabled = false
	aDisabled := &app{cfg: disabled, chain: newChain33(srv.URL), evm: newEVMClient(disabled)}
	rec = httptest.NewRecorder()
	aDisabled.handleEVMFaucet(rec, httptest.NewRequest(http.MethodPost, "/api/evm/faucet", strings.NewReader(`{"address":"0x3333333333333333333333333333333333333333"}`)))
	require.Equal(t, http.StatusForbidden, rec.Code)

	// A failed send is rolled back so the address can retry immediately.
	mock.mu.Lock()
	mock.rawTxErr = "insufficient balance"
	mock.mu.Unlock()
	body := `{"address":"0x3333333333333333333333333333333333333333"}`
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/evm/faucet", strings.NewReader(body)))
	require.Equal(t, http.StatusBadGateway, rec.Code)
	mock.mu.Lock()
	mock.rawTxErr = ""
	mock.mu.Unlock()
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/evm/faucet", strings.NewReader(body)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestEVMNativeBalanceHandler(t *testing.T) {
	mock, srv := newFaucetChainMock(t)
	defer srv.Close()
	mock.balance = 123456789
	cfg := faucetTestConfig(t, srv.URL)
	a := &app{cfg: cfg, chain: newChain33(srv.URL), evm: newEVMClient(cfg)}
	mux := http.NewServeMux()
	a.routes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/evm/native-balance?address=0xABCDEFabcdefABCDEFabcdefABCDEFabcdefABCD", nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp struct {
		Address   string `json:"address"`
		Balance   int64  `json:"balance"`
		Precision uint32 `json:"precision"`
		Symbol    string `json:"symbol"`
		Display   string `json:"display"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, "0xabcdefabcdefabcdefabcdefabcdefabcdefabcd", resp.Address)
	require.Equal(t, int64(123456789), resp.Balance)
	require.Equal(t, uint32(8), resp.Precision)
	require.Equal(t, "BTY", resp.Symbol)
	require.Equal(t, "1.23456789", resp.Display)

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/evm/native-balance?address=nope", nil))
	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func assetFaucetTestConfig(t *testing.T, evmRPCURL string) *Config {
	t.Helper()
	cfg := testEVMConfig(evmRPCURL)
	cfg.EVM.FaucetEnabled = true
	cfg.EVM.FaucetKey = "c8729f05b10cc74d40feeb00376e11aa5b50e92b369d778b31b6e902c528f141"
	cfg.EVM.AssetFaucetEnabled = true
	cfg.EVM.AssetFaucetKey = "0000000000000000000000000000000000000000000000000000000000000002"
	require.NoError(t, normalizeEVMConfig(cfg))
	return cfg
}

func TestAssetFaucetConfigDefaultsAndSafeConfig(t *testing.T) {
	cfg := testEVMConfig("http://127.0.0.1:8545")
	cfg.EVM.AssetFaucetEnabled = true
	cfg.EVM.AssetFaucetKey = "0000000000000000000000000000000000000000000000000000000000000002"
	require.NoError(t, normalizeEVMConfig(cfg))
	require.Equal(t, "XBTC", cfg.EVM.AssetFaucetSymbol)
	require.Equal(t, evmAssetFaucetDefaultAmount, cfg.EVM.AssetFaucetAmount)
	require.Equal(t, "0000000000000000000000000000000000000000000000000000000000000002", cfg.EVM.AssetFaucetKey)

	safe := cfg.safe()
	require.True(t, safe.EVM.AssetFaucetEnabled)
	require.Equal(t, "XBTC", safe.EVM.AssetFaucetSymbol)
	require.Equal(t, evmAssetFaucetDefaultAmount, safe.EVM.AssetFaucetAmount)
	raw, err := json.Marshal(safe)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "assetFaucetKey")
	require.NotContains(t, string(raw), "0000000000000000000000000000000000000000000000000000000000000002")

	// Disabled by default.
	off := testEVMConfig("http://127.0.0.1:8545")
	require.NoError(t, normalizeEVMConfig(off))
	require.False(t, off.EVM.AssetFaucetEnabled)
}

func TestAssetFaucetConfigValidation(t *testing.T) {
	cfg := testEVMConfig("http://127.0.0.1:8545")
	cfg.EVM.AssetFaucetEnabled = true
	cfg.EVM.AssetFaucetSymbol = "XDOGE"
	require.ErrorContains(t, normalizeEVMConfig(cfg), "assetFaucetSymbol")

	cfg = testEVMConfig("http://127.0.0.1:8545")
	cfg.EVM.AssetFaucetEnabled = true
	cfg.EVM.AssetFaucetAmount = evmAssetFaucetMaxAmount + 1
	require.ErrorContains(t, normalizeEVMConfig(cfg), "assetFaucetAmount")

	cfg = testEVMConfig("http://127.0.0.1:8545")
	cfg.EVM.AssetFaucetKey = "bad"
	require.ErrorContains(t, normalizeEVMConfig(cfg), "assetFaucetKey")

	// Falls back to FOucet key/users[0] when AssetFaucetKey is empty.
	cfg = testEVMConfig("http://127.0.0.1:8545")
	cfg.EVM.FaucetEnabled = true
	cfg.EVM.FaucetKey = "c8729f05b10cc74d40feeb00376e11aa5b50e92b369d778b31b6e902c528f141"
	cfg.EVM.AssetFaucetEnabled = true
	require.NoError(t, normalizeEVMConfig(cfg))
	require.Equal(t, cfg.EVM.FaucetKey, cfg.evmAssetFaucetKey())
}

func TestEVMAssetFaucetHandler(t *testing.T) {
	chainMock, chainSrv := newFaucetChainMock(t)
	defer chainSrv.Close()
	evmSrv := evmRPCServer(t)
	defer evmSrv.Close()
	cfg := assetFaucetTestConfig(t, evmSrv.URL)
	a := &app{cfg: cfg, chain: newChain33(chainSrv.URL), evm: newEVMClient(cfg)}
	mux := http.NewServeMux()
	a.routes(mux)
	base := time.Unix(1_700_000_000, 0)
	now := base
	a.faucetNow = func() time.Time { return now }

	addr := "0xABCDEFabcdefABCDEFabcdefABCDEFabcdefABCD"
	body, _ := json.Marshal(map[string]string{"address": addr, "asset": "xbtc"})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/evm/asset-faucet", bytes.NewReader(body)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp struct {
		Address   string `json:"address"`
		Asset     string `json:"asset"`
		TxHash    string `json:"txHash"`
		Amount    int64  `json:"amount"`
		Decimals  uint8  `json:"decimals"`
		Balance   string `json:"balance"`
		Display   string `json:"display"`
		Committed bool   `json:"committed"`
		ExecOk    bool   `json:"execOk"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, strings.ToLower(addr), resp.Address)
	require.Equal(t, "XBTC", resp.Asset)
	require.Equal(t, chainMock.txHash, resp.TxHash)
	require.Equal(t, evmAssetFaucetDefaultAmount, resp.Amount)
	require.Equal(t, uint8(8), resp.Decimals)
	require.Equal(t, "4200", resp.Balance)
	require.Equal(t, "0.00004200", resp.Display)
	require.True(t, resp.Committed)
	require.True(t, resp.ExecOk)

	chainMock.mu.Lock()
	require.Contains(t, chainMock.methods, "Chain33.CreateTransaction")
	require.Contains(t, chainMock.methods, "Chain33.SignRawTx")
	require.Contains(t, chainMock.methods, "Chain33.SendTransaction")
	require.Contains(t, chainMock.methods, "Chain33.QueryTransaction")
	require.Equal(t, "rgbx", chainMock.createParams["execer"])
	require.Equal(t, "Transfer", chainMock.createParams["actionName"])
	payload, ok := chainMock.createParams["payload"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "XBTC", payload["symbol"])
	require.Equal(t, strings.ToLower(addr), strings.ToLower(payload["to"].(string)))
	require.Equal(t, "100000000", payload["amount"])
	require.Equal(t, cfg.EVM.AssetFaucetKey, chainMock.signPriv)
	chainMock.mu.Unlock()

	// Second call is rate limited; another address is independent; after cooldown it works.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/evm/asset-faucet", bytes.NewReader(body)))
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	now = base.Add(evmFaucetCooldown + time.Second)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/evm/asset-faucet", bytes.NewReader(body)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Wrong asset, invalid address, disabled.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/evm/asset-faucet", strings.NewReader(`{"address":"0x3333333333333333333333333333333333333333","asset":"XRGB20_USDT"}`)))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/evm/asset-faucet", strings.NewReader(`{"address":"0x12"}`)))
	require.Equal(t, http.StatusBadRequest, rec.Code)

	disabled := assetFaucetTestConfig(t, evmSrv.URL)
	disabled.EVM.AssetFaucetEnabled = false
	aDisabled := &app{cfg: disabled, chain: newChain33(chainSrv.URL), evm: newEVMClient(disabled)}
	rec = httptest.NewRecorder()
	aDisabled.handleEVMAssetFaucet(rec, httptest.NewRequest(http.MethodPost, "/api/evm/asset-faucet", strings.NewReader(`{"address":"0x3333333333333333333333333333333333333333"}`)))
	require.Equal(t, http.StatusForbidden, rec.Code)
}
