package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolveUserAddressAcceptsIDAndRawAddress(t *testing.T) {
	addr := "14KEKbYtKKQm4wMthSK9J4La4nAiidGozt"
	cfg := &Config{Users: []UserConfig{{ID: "demo", Address: addr}}}
	a := &app{cfg: cfg}

	got, err := a.resolveUserAddress("demo")
	require.NoError(t, err)
	require.Equal(t, addr, got)

	got, err = a.resolveUserAddress("  " + addr + "  ")
	require.NoError(t, err)
	require.Equal(t, addr, got)

	// Case-insensitive match of a configured chain33 address returns its canonical form.
	got, err = a.resolveUserAddress(strings.ToLower(addr))
	require.NoError(t, err)
	require.Equal(t, addr, got)

	// Unknown raw address is passed through (the chain decides whether it exists).
	got, err = a.resolveUserAddress("1JRNjdEqp4LJ5fqycUBm9ayCKSeeskgMKR")
	require.NoError(t, err)
	require.Equal(t, "1JRNjdEqp4LJ5fqycUBm9ayCKSeeskgMKR", got)

	_, err = a.resolveUserAddress("")
	require.Error(t, err)
}

func TestExpectedInvoiceResolvesUserIDToChain33Address(t *testing.T) {
	user, pub, pkHex, rgbAddr := testRgbSeal(t)
	pubHex := "0x" + hex.EncodeToString(pub)
	const depositBTC = "tb1qdepositaddress"

	var (
		mu        sync.Mutex
		depositTo []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any               `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		require.Equal(t, "Chain33.Query", req.Method)
		var q struct {
			Execer   string `json:"execer"`
			FuncName string `json:"funcName"`
			Payload  struct {
				Data string `json:"data"`
			} `json:"payload"`
		}
		require.NoError(t, json.Unmarshal(req.Params[0], &q))
		require.Equal(t, "rgbx", q.Execer)
		write := func(result any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}
		switch q.FuncName {
		case "GetDepositAddress":
			mu.Lock()
			depositTo = append(depositTo, q.Payload.Data)
			mu.Unlock()
			if q.Payload.Data != user {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"error": map[string]any{"code": 1, "message": "ErrNotFound"},
				})
				return
			}
			write(map[string]any{
				"userID":      user,
				"address":     depositBTC,
				"pkScript":    "0020" + hex.EncodeToString(make([]byte, 32)),
				"spec":        "p2wsh-deposit-v1",
				"rgbPkScript": pkHex,
				"rgbAddress":  rgbAddr,
			})
		case "GetCrossChainInfo":
			switch q.Payload.Data {
			case "BTC":
				write(map[string]any{
					"assetSymbol": "BTC", "wrappedSymbol": "XBTC",
					"pubkey": pubHex, "precision": 8, "assetKind": 0,
					"rgbSealScriptVersion": 1,
				})
			case "RGB20_USDT":
				write(map[string]any{
					"assetSymbol": "RGB20_USDT", "wrappedSymbol": "XRGB20_USDT",
					"pubkey": pubHex, "precision": 8, "assetKind": 1,
					"rgbSealScriptVersion": 1,
				})
			default:
				t.Fatalf("unexpected CrossChainInfo symbol %q", q.Payload.Data)
			}
		default:
			t.Fatalf("unexpected query %s", q.FuncName)
		}
	}))
	defer srv.Close()

	cfg := &Config{}
	cfg.BTC.Network = "signet"
	cfg.ExpectedSeal.Source = "per-user-rgb-seal"
	cfg.Assets.BTC.SourceSymbol = "BTC"
	cfg.Assets.RGB20.SourceSymbol = "RGB20_USDT"
	cfg.Assets.RGB20.ContractID = "rgb:testcontract"
	cfg.Assets.RGB20.SidecarSymbol = ""
	cfg.Users = []UserConfig{{ID: "demo", Address: user}}
	a := &app{cfg: cfg, chain: newChain33(srv.URL)}

	out, err := a.expectedInvoice(context.Background(), "RGB20_USDT", "demo", 12345)
	require.NoError(t, err)
	require.Empty(t, out.SealError)
	require.Equal(t, pkHex, out.ScriptHex)
	require.Equal(t, rgbAddr, out.RGBAddress)
	require.Equal(t, depositBTC, out.DepositBTCAddress)
	require.Equal(t, "rgb:testcontract", out.ContractID)
	require.Equal(t, int64(12345), out.Amount)

	// Raw address passed directly must also work.
	outRaw, err := a.expectedInvoice(context.Background(), "RGB20_USDT", user, 12345)
	require.NoError(t, err)
	require.Empty(t, outRaw.SealError)
	require.Equal(t, pkHex, outRaw.ScriptHex)

	mu.Lock()
	require.NotEmpty(t, depositTo)
	for _, got := range depositTo {
		require.Equal(t, user, got)
		require.NotEqual(t, "demo", got)
	}
	mu.Unlock()

	// HTTP handler end-to-end regression: UI sends `user=demo` (the user id).
	rec := httptest.NewRecorder()
	a.handleInvoiceExpected(rec, httptest.NewRequest(http.MethodGet,
		"/api/invoice/expected?symbol=RGB20_USDT&amount=12345&user=demo", nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got struct {
		ScriptHex   string `json:"scriptHex"`
		RGBAddress  string `json:"rgbAddress"`
		SealError   string `json:"sealError"`
		DepositBTC  string `json:"depositBtcAddress"`
		ContractID  string `json:"contractId"`
		AssetSymbol string `json:"assetSymbol"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Empty(t, got.SealError)
	require.Equal(t, pkHex, got.ScriptHex)
	require.Equal(t, rgbAddr, got.RGBAddress)
	require.Equal(t, depositBTC, got.DepositBTC)
	require.Equal(t, "rgb:testcontract", got.ContractID)
	require.Equal(t, "RGB20_USDT", got.AssetSymbol)
}
