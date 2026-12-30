package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/stretchr/testify/require"
)

func TestRGBXTransferHandler(t *testing.T) {
	mock, srv := newFaucetChainMock(t)
	defer srv.Close()
	const userKey = "cc38546e9e659d15e6b4893f0ab32a06d103931a8230b0bde71459d2b27d6944"
	cfg := &Config{}
	cfg.Users = []UserConfig{{ID: "demo", PrivKey: userKey}}
	cfg.Assets.BTC.SourceSymbol = "BTC"
	cfg.Assets.BTC.MappedSymbol = "XBTC"
	cfg.Assets.RGB20.SourceSymbol = "RGB20_USDT"
	cfg.Assets.RGB20.MappedSymbol = "XRGB20_USDT"
	a := &app{cfg: cfg, chain: newChain33(srv.URL)}

	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		a.handleRGBXTransfer(rec, httptest.NewRequest(http.MethodPost, "/api/rgbx/transfer", bytes.NewBufferString(body)))
		return rec
	}

	// Validation failures make no chain calls.
	require.Equal(t, http.StatusBadRequest, post(`{"user":"nope","symbol":"XBTC","to":"14KEKbYtKKQm4wMthSK9J4La4nAiidGozt","amount":100}`).Code)
	require.Equal(t, http.StatusBadRequest, post(`{"user":"demo","symbol":"XDOGE","to":"14KEKbYtKKQm4wMthSK9J4La4nAiidGozt","amount":100}`).Code)
	require.Equal(t, http.StatusBadRequest, post(`{"user":"demo","symbol":"XBTC","to":"not-an-address","amount":100}`).Code)
	require.Equal(t, http.StatusBadRequest, post(`{"user":"demo","symbol":"XBTC","to":"14KEKbYtKKQm4wMthSK9J4La4nAiidGozt","amount":0}`).Code)
	require.Equal(t, http.StatusBadRequest, post(fmt.Sprintf(`{"user":"demo","symbol":"XBTC","to":"14KEKbYtKKQm4wMthSK9J4La4nAiidGozt","amount":%d}`, int64(rtypes.MaxAssetAmount)+1)).Code)
	require.Equal(t, http.StatusBadRequest, post(`{`).Code)
	mock.mu.Lock()
	require.Empty(t, mock.methods)
	mock.mu.Unlock()

	// Success to a 0x eth-format address; symbol is case-insensitive and mapped.
	to0x := "0xABCDEFabcdefABCDEFabcdefABCDEFabcdefABCD"
	rec := post(`{"user":"demo","symbol":"xbtc","to":"` + to0x + `","amount":100000}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp struct {
		TxHash    string `json:"txHash"`
		User      string `json:"user"`
		Symbol    string `json:"symbol"`
		To        string `json:"to"`
		Amount    int64  `json:"amount"`
		Committed bool   `json:"committed"`
		ExecOk    bool   `json:"execOk"`
		Error     string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, mock.txHash, resp.TxHash)
	require.Equal(t, "demo", resp.User)
	require.Equal(t, "XBTC", resp.Symbol)
	require.Equal(t, strings.ToLower(to0x), resp.To)
	require.Equal(t, int64(100000), resp.Amount)
	require.True(t, resp.Committed)
	require.True(t, resp.ExecOk)
	require.Empty(t, resp.Error)

	mock.mu.Lock()
	require.Contains(t, mock.methods, "Chain33.CreateTransaction")
	require.Contains(t, mock.methods, "Chain33.SignRawTx")
	require.Contains(t, mock.methods, "Chain33.SendTransaction")
	require.Contains(t, mock.methods, "Chain33.QueryTransaction")
	require.Equal(t, "rgbx", mock.createParams["execer"])
	require.Equal(t, "Transfer", mock.createParams["actionName"])
	payload, ok := mock.createParams["payload"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "XBTC", payload["symbol"])
	require.Equal(t, strings.ToLower(to0x), payload["to"])
	require.Equal(t, "100000", fmt.Sprint(payload["amount"]))
	require.Equal(t, userKey, mock.signPriv)
	mock.mu.Unlock()

	// Success to a BTC-format chain33 address using the RGB20 mapped symbol.
	toBTC := "14KEKbYtKKQm4wMthSK9J4La4nAiidGozt"
	rec = post(`{"user":"demo","symbol":"XRGB20_USDT","to":"` + toBTC + `","amount":200000}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, "XRGB20_USDT", resp.Symbol)
	require.Equal(t, toBTC, resp.To)
	require.Equal(t, int64(200000), resp.Amount)
	require.True(t, resp.ExecOk)
	mock.mu.Lock()
	payload, ok = mock.createParams["payload"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "XRGB20_USDT", payload["symbol"])
	require.Equal(t, toBTC, payload["to"])
	mock.mu.Unlock()

	// Committed ExecErr is reported with txHash and execOk=false.
	mock.mu.Lock()
	mock.queryExecOK = false
	mock.mu.Unlock()
	rec = post(`{"user":"demo","symbol":"XBTC","to":"` + toBTC + `","amount":1}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.True(t, resp.Committed)
	require.False(t, resp.ExecOk)
	require.NotEmpty(t, resp.TxHash)
	require.Contains(t, resp.Error, "ExecErr")
}
