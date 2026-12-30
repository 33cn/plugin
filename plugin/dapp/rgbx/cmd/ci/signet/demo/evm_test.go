package main

import (
	"bytes"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/stretchr/testify/require"
)

const (
	testEVMWrapper = "0x2222222222222222222222222222222222222222"
	testEVMAccount = "0x3333333333333333333333333333333333333333"
	testEVMTxHash  = "0x4444444444444444444444444444444444444444444444444444444444444444"
)

func evmRPCServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		var req struct {
			Jsonrpc string            `json:"jsonrpc"`
			ID      any               `json:"id"`
			Method  string            `json:"method"`
			Params  []json.RawMessage `json:"params"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		write := func(result any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		switch req.Method {
		case "eth_call":
			var call struct {
				To   string `json:"to"`
				Data string `json:"data"`
			}
			require.NoError(t, json.Unmarshal(req.Params[0], &call))
			require.Equal(t, testEVMWrapper, strings.ToLower(call.To))
			selector := call.Data[:10]
			var (
				out []byte
				err error
			)
			switch selector {
			case hexutil.Encode(evmWrapperParsed.Methods["decimals"].ID)[:10]:
				out, err = evmWrapperParsed.Methods["decimals"].Outputs.Pack(uint8(8))
			case hexutil.Encode(evmWrapperParsed.Methods["totalSupply"].ID)[:10]:
				out, err = evmWrapperParsed.Methods["totalSupply"].Outputs.Pack(bigFromUint64(123456))
			case hexutil.Encode(evmWrapperParsed.Methods["balanceOf"].ID)[:10]:
				out, err = evmWrapperParsed.Methods["balanceOf"].Outputs.Pack(bigFromUint64(4200))
			default:
				t.Fatalf("unexpected selector %s", selector)
			}
			require.NoError(t, err)
			write(hexutil.Encode(out))
		case "eth_getTransactionReceipt":
			var hash string
			require.NoError(t, json.Unmarshal(req.Params[0], &hash))
			require.Equal(t, testEVMTxHash, hash)
			write(map[string]any{"status": "0x1", "blockNumber": "0x10"})
		default:
			t.Fatalf("unexpected RPC method %s", req.Method)
		}
	}))
}

func bigFromUint64(v uint64) *big.Int {
	return new(big.Int).SetUint64(v)
}

func testEVMConfig(rpcURL string) *Config {
	cfg := &Config{}
	cfg.ChainTitle = "user.p.rgbx."
	cfg.Chain33.RPC = "http://127.0.0.1:1"
	cfg.Gateway.BaseURL = "http://127.0.0.1:2"
	cfg.Sidecar.GRPC = "127.0.0.1:3"
	cfg.EVM.ChainID = 2999
	cfg.EVM.ChainName = "Test EVM"
	cfg.EVM.NativeSymbol = "BTY"
	cfg.EVM.RPCURL = rpcURL
	cfg.EVM.Assets = []EVMAssetConfig{{Symbol: "XBTC", Name: "Wrapped BTC", Address: testEVMWrapper, SourceSymbol: "BTC"}}
	return cfg
}

func TestEVMConfigNormalizeAndSafeConfig(t *testing.T) {
	raw, err := json.Marshal(testEVMConfig("http://127.0.0.1:8545"))
	require.NoError(t, err)
	var cfg Config
	require.NoError(t, json.Unmarshal(raw, &cfg))
	cfg.EVM.Assets = append(cfg.EVM.Assets,
		EVMAssetConfig{Symbol: "xbtc", Address: ""}, // placeholder skipped
		EVMAssetConfig{Symbol: "XRGB20_USDT", Address: "0xABCDEFabcdefABCDEFabcdefABCDEFabcdefABCD", Name: "Wrapped USDT"},
	)
	require.NoError(t, normalizeEVMConfig(&cfg))
	require.True(t, cfg.evmConfigured())
	require.Len(t, cfg.EVM.Assets, 2)
	require.Equal(t, "XBTC", cfg.EVM.Assets[0].Symbol)
	require.Equal(t, strings.ToLower("0xABCDEFabcdefABCDEFabcdefABCDEFabcdefABCD"), cfg.EVM.Assets[1].Address)
	require.Equal(t, "RGB20_USDT", cfg.EVM.Assets[1].SourceSymbol)

	safe := cfg.safe()
	require.True(t, safe.EVM.Configured)
	require.Equal(t, uint64(2999), safe.EVM.ChainID)
	require.Equal(t, "http://127.0.0.1:8545", safe.EVM.RPCURL)
	require.Equal(t, []safeEVMAsset{
		{Symbol: "XBTC", Name: "Wrapped BTC", Address: testEVMWrapper, SourceSymbol: "BTC"},
		{Symbol: "XRGB20_USDT", Name: "Wrapped USDT", Address: cfg.EVM.Assets[1].Address, SourceSymbol: "RGB20_USDT"},
	}, safe.EVM.Assets)
	var abiDoc []map[string]any
	require.NoError(t, json.Unmarshal(safe.EVM.ABI, &abiDoc))
	require.NotEmpty(t, abiDoc)
}

func TestNormalizeEVMConfigValidation(t *testing.T) {
	cfg := testEVMConfig("http://127.0.0.1:8545")
	cfg.EVM.Assets[0].Address = "not-an-address"
	require.ErrorContains(t, normalizeEVMConfig(cfg), "20-byte hex address")

	cfg = testEVMConfig("http://127.0.0.1:8545")
	cfg.EVM.Assets = append(cfg.EVM.Assets, cfg.EVM.Assets[0])
	require.ErrorContains(t, normalizeEVMConfig(cfg), "duplicate evm asset")

	cfg = testEVMConfig("")
	require.ErrorContains(t, normalizeEVMConfig(cfg), "evm.rpcUrl is required")

	cfg = testEVMConfig("ftp://127.0.0.1:8545")
	require.ErrorContains(t, normalizeEVMConfig(cfg), "http(s) URL")

	cfg = testEVMConfig("http://127.0.0.1:8545")
	cfg.EVM.ChainID = 0
	require.ErrorContains(t, normalizeEVMConfig(cfg), "chainId")

	cfg = testEVMConfig("http://127.0.0.1:8545")
	cfg.EVM.Assets = []EVMAssetConfig{{Symbol: "XBTC", Address: ""}}
	require.NoError(t, normalizeEVMConfig(cfg))
	require.False(t, cfg.evmConfigured())
}

func TestLoadConfigDerivesEVMWithoutLeakingSecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	cfgJSON := map[string]any{
		"chainTitle": "user.p.rgbx.",
		"chain33":    map[string]any{"rpc": "http://127.0.0.1:28801"},
		"gateway":    map[string]any{"baseUrl": "http://127.0.0.1:28080", "bridgeToken": "secret-token"},
		"sidecar":    map[string]any{"grpc": "127.0.0.1:28061"},
		"users": []any{map[string]any{
			"id":      "demo",
			"privKey": "CC38546E9E659D15E6B4893F0AB32A06D103931A8230B0BDE71459D2B27D6944",
		}},
		"evm": map[string]any{
			"chainId":            2999,
			"chainName":          "Test EVM",
			"rpcUrl":             "http://127.0.0.1:8545",
			"faucetEnabled":      true,
			"faucetKey":          "c8729f05b10cc74d40feeb00376e11aa5b50e92b369d778b31b6e902c528f141",
			"assetFaucetEnabled": true,
			"assetFaucetSymbol":  "XBTC",
			"assetFaucetKey":     "0000000000000000000000000000000000000000000000000000000000000002",
			"assets": []any{
				map[string]any{"symbol": "XBTC", "address": testEVMWrapper},
				map[string]any{"symbol": "XRGB20_USDT", "address": ""},
			},
		},
	}
	raw, err := json.Marshal(cfgJSON)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, raw, 0o600))
	cfg, err := loadConfig(path)
	require.NoError(t, err)
	require.True(t, cfg.evmConfigured())
	safeRaw, err := json.Marshal(cfg.safe())
	require.NoError(t, err)
	require.NotContains(t, string(safeRaw), "CC38546E")
	require.NotContains(t, string(safeRaw), "secret-token")
	require.NotContains(t, string(safeRaw), "c8729f05b10cc74d40feeb00376e11aa5b50e92b369d778b31b6e902c528f141")
	require.NotContains(t, string(safeRaw), "faucetKey")
	require.True(t, cfg.safe().EVM.FaucetEnabled)
	require.Equal(t, evmFaucetDefaultAmount, cfg.safe().EVM.FaucetAmount)
	require.NotContains(t, string(safeRaw), "assetFaucetKey")
	require.NotContains(t, string(safeRaw), "0000000000000000000000000000000000000000000000000000000000000002")
	require.True(t, cfg.safe().EVM.AssetFaucetEnabled)
	require.Equal(t, "XBTC", cfg.safe().EVM.AssetFaucetSymbol)
	require.Equal(t, evmAssetFaucetDefaultAmount, cfg.safe().EVM.AssetFaucetAmount)
	require.Contains(t, string(safeRaw), testEVMWrapper)
	require.Contains(t, string(safeRaw), `"abi"`)
}

func TestEVMTransferCalldata(t *testing.T) {
	data, err := evmTransferCalldata(testEVMAccount, "100000")
	require.NoError(t, err)
	require.Equal(t, "0xa9059cbb", hexutil.Encode(data[:4]))
	require.Len(t, data, 4+32+32)
	require.Equal(t, gethcommon.HexToAddress(testEVMAccount), gethcommon.BytesToAddress(data[4:36]))
	require.Equal(t, "100000", gethcommon.BytesToHash(data[36:68]).Big().String())

	for _, tc := range []struct{ to, amount string }{
		{"0x1234", "1"},
		{testEVMAccount, "0"},
		{testEVMAccount, "-1"},
		{testEVMAccount, "1.5"},
		{testEVMAccount, ""},
		{testEVMAccount, "1" + strings.Repeat("0", 80)},
	} {
		_, err := evmTransferCalldata(tc.to, tc.amount)
		require.Error(t, err, "to=%s amount=%s", tc.to, tc.amount)
	}
}

func TestEVMHandlers(t *testing.T) {
	rpc := evmRPCServer(t)
	defer rpc.Close()
	cfg := testEVMConfig(rpc.URL)
	require.NoError(t, normalizeEVMConfig(cfg))
	a := &app{cfg: cfg, evm: newEVMClient(cfg)}
	mux := http.NewServeMux()
	a.routes(mux)

	// Not configured degrades to configured:false.
	unconfigured := &app{cfg: testEVMConfig("")}
	rec := httptest.NewRecorder()
	unconfigured.handleEVMWrapper(rec, httptest.NewRequest(http.MethodGet, "/api/evm/wrapper?asset=XBTC", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"configured":false`)

	// Happy read path.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"/api/evm/wrapper?asset=xbtc&address="+testEVMAccount, nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var readResp struct {
		Configured  bool   `json:"configured"`
		Decimals    uint8  `json:"decimals"`
		TotalSupply string `json:"totalSupply"`
		BalanceOf   string `json:"balanceOf"`
		Address     string `json:"address"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &readResp))
	require.True(t, readResp.Configured)
	require.Equal(t, uint8(8), readResp.Decimals)
	require.Equal(t, "123456", readResp.TotalSupply)
	require.Equal(t, "4200", readResp.BalanceOf)
	require.Equal(t, testEVMAccount, readResp.Address)

	// Unknown asset / invalid address.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/evm/wrapper?asset=NOPE", nil))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/evm/wrapper?asset=XBTC&address=0x12", nil))
	require.Equal(t, http.StatusBadRequest, rec.Code)

	// Transfer calldata.
	body, _ := json.Marshal(map[string]string{"asset": "XBTC", "to": testEVMAccount, "amount": "100000"})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/evm/transfer-calldata", bytes.NewReader(body)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var callResp struct {
		Asset string `json:"asset"`
		To    string `json:"to"`
		Data  string `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &callResp))
	require.Equal(t, "XBTC", callResp.Asset)
	require.Equal(t, testEVMWrapper, callResp.To)
	require.True(t, strings.HasPrefix(callResp.Data, "0xa9059cbb"))

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/evm/transfer-calldata",
		bytes.NewReader([]byte(`{"asset":"XBTC","to":"0x12","amount":"1"}`))))
	require.Equal(t, http.StatusBadRequest, rec.Code)

	// Receipt proxy.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/evm/receipt?hash="+testEVMTxHash, nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"status":"0x1"`)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/evm/receipt?hash=0x12", nil))
	require.Equal(t, http.StatusBadRequest, rec.Code)
}
