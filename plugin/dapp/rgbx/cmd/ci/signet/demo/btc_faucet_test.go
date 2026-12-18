package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/require"
)

type btcFaucetRPCMock struct {
	mu           sync.Mutex
	methods      []string
	generateArgs [][]json.RawMessage
	pkhAddr      string
	pkhScript    []byte
	txid         string
	sendErr      string
	sendTxs      []string
}

func (m *btcFaucetRPCMock) server(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any               `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		m.mu.Lock()
		m.methods = append(m.methods, req.Method)
		m.mu.Unlock()
		writeResult := func(v any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": v, "error": nil, "id": req.ID})
		}
		writeErr := func(code int, msg string) {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": nil, "error": map[string]any{"code": code, "message": msg}, "id": req.ID})
		}
		switch req.Method {
		case "searchrawtransactions":
			var addr string
			require.NoError(t, json.Unmarshal(req.Params[0], &addr))
			if addr != m.pkhAddr {
				writeErr(-5, "No information available about address")
				return
			}
			writeResult([]map[string]any{{
				"txid":          strings.Repeat("a", 64),
				"confirmations": 101,
				"vout": []map[string]any{{
					"value": 0.001,
					"n":     0,
					"scriptPubKey": map[string]any{
						"hex":       hex.EncodeToString(m.pkhScript),
						"address":   m.pkhAddr,
						"addresses": []string{m.pkhAddr},
					},
				}},
			}})
		case "getinfo":
			writeResult(map[string]any{"version": 240200})
		case "gettxout":
			writeResult(map[string]any{"value": 0.001})
		case "sendrawtransaction":
			var txHex string
			require.NoError(t, json.Unmarshal(req.Params[0], &txHex))
			m.mu.Lock()
			m.sendTxs = append(m.sendTxs, txHex)
			errMsg := m.sendErr
			txid := m.txid
			m.mu.Unlock()
			if errMsg != "" {
				writeErr(-26, errMsg)
				return
			}
			writeResult(txid)
		case "generate":
			m.mu.Lock()
			m.generateArgs = append(m.generateArgs, req.Params)
			m.mu.Unlock()
			var n int
			require.NoError(t, json.Unmarshal(req.Params[0], &n))
			var hashes []string
			for i := 0; i < n; i++ {
				hashes = append(hashes, strings.Repeat("c", 64))
			}
			writeResult(hashes)
		default:
			t.Fatalf("unexpected BTC RPC method %s", req.Method)
		}
	}))
}

func TestBTCFaucetHandlerValidationAndPureSend(t *testing.T) {
	wif := testKeyOneWIF(t, &chaincfg.RegressionNetParams)
	sources, err := faucetSources(wif, &chaincfg.RegressionNetParams)
	require.NoError(t, err)
	pkhAddr := sources[1].Addr
	mock := &btcFaucetRPCMock{
		pkhAddr:   pkhAddr,
		pkhScript: sources[1].Script,
		txid:      strings.Repeat("b", 64),
	}
	srv := mock.server(t)
	defer srv.Close()

	cfg := &Config{}
	cfg.BTC.Network = "regtest"
	cfg.BTC.RPCHost = strings.TrimPrefix(srv.URL, "http://")
	cfg.BTC.RPCUser = "test"
	cfg.BTC.RPCPass = "test"
	cfg.BTC.FundingWIF = wif.String()
	node, err := newBTCNode(cfg.BTC)
	require.NoError(t, err)
	defer node.close()
	a := &app{cfg: cfg, btc: node}
	now := time.Unix(1_700_000_000, 0)
	a.faucetNow = func() time.Time { return now }

	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		a.handleBTCFaucet(rec, httptest.NewRequest(http.MethodPost, "/api/btc/faucet", bytes.NewBufferString(body)))
		return rec
	}

	// Validation rejects without touching the BTC RPC.
	require.Equal(t, http.StatusBadRequest, post(`{"address":"not-a-btc-address","sats":10000}`).Code)
	require.Equal(t, http.StatusBadRequest, post(`{"address":"`+pkhAddr+`","sats":0}`).Code)
	require.Equal(t, http.StatusBadRequest, post(`{"address":"`+pkhAddr+`","sats":`+jsonInt(btcFaucetMaxSats+1)+`}`).Code)
	require.Equal(t, http.StatusBadRequest, post(`{`).Code)
	mock.mu.Lock()
	require.Empty(t, mock.methods)
	mock.mu.Unlock()

	rec := post(`{"address":"` + pkhAddr + `","sats":10000}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp struct {
		TxID    string `json:"txid"`
		Address string `json:"address"`
		Sats    int64  `json:"sats"`
		Network string `json:"network"`
		Note    string `json:"note"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, mock.txid, resp.TxID)
	require.Equal(t, pkhAddr, resp.Address)
	require.Equal(t, int64(10000), resp.Sats)
	require.Equal(t, "regtest", resp.Network)
	require.Contains(t, resp.Note, "不自动铸币")

	mock.mu.Lock()
	require.Contains(t, mock.methods, "searchrawtransactions")
	require.Contains(t, mock.methods, "gettxout")
	require.Contains(t, mock.methods, "sendrawtransaction")
	require.Len(t, mock.generateArgs, 1)
	require.Equal(t, "2", string(mock.generateArgs[0][0]), "regtest faucet must mine 2 blocks")
	require.Len(t, mock.sendTxs, 1)
	mock.mu.Unlock()

	// Per-address cooldown, then allowed again.
	require.Equal(t, http.StatusTooManyRequests, post(`{"address":"`+pkhAddr+`","sats":10000}`).Code)
	now = now.Add(time.Minute + time.Second)
	require.Equal(t, http.StatusOK, post(`{"address":"`+pkhAddr+`","sats":20000}`).Code)

	// Duplicate broadcast (-26 already in mempool) is success with a locally computed txid and
	// still mines blocks.
	mock.mu.Lock()
	mock.sendErr = "txn-already-in-mempool"
	mock.mu.Unlock()
	now = now.Add(time.Minute + time.Second)
	rec = post(`{"address":"` + pkhAddr + `","sats":30000}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var dupResp struct {
		TxID string `json:"txid"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &dupResp))
	require.Len(t, dupResp.TxID, 64)
	require.NotEqual(t, mock.txid, dupResp.TxID)
	mock.mu.Lock()
	require.Len(t, mock.generateArgs, 3)
	mock.mu.Unlock()
}

func jsonInt(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestBTCFaucetExternalModeReturnsLink(t *testing.T) {
	wif := testKeyOneWIF(t, &chaincfg.SigNetParams)
	sigSources, err := faucetSources(wif, &chaincfg.SigNetParams)
	require.NoError(t, err)
	addr := sigSources[0].Addr

	cfg := &Config{}
	cfg.BTC.Network = "signet"
	cfg.BTC.FaucetURL = "https://faucet.example.test/btc"
	cfg.BTC.RPCHost = ""
	// No RPC / WIF is required in external-faucet mode: it must return the link, not send.
	node, err := newBTCNode(cfg.BTC)
	require.NoError(t, err)
	a := &app{cfg: cfg, btc: node}
	rec := httptest.NewRecorder()
	a.handleBTCFaucet(rec, httptest.NewRequest(http.MethodPost, "/api/btc/faucet",
		bytes.NewBufferString(`{"address":"`+addr+`","sats":10000}`)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp struct {
		External  bool   `json:"external"`
		FaucetURL string `json:"faucetUrl"`
		Address   string `json:"address"`
		Sats      int64  `json:"sats"`
		Network   string `json:"network"`
		TxID      string `json:"txid"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.True(t, resp.External)
	require.Equal(t, cfg.BTC.FaucetURL, resp.FaucetURL)
	require.Equal(t, addr, resp.Address)
	require.Equal(t, int64(10000), resp.Sats)
	require.Equal(t, "signet", resp.Network)
	require.Empty(t, resp.TxID)

	// Still validates invalid address and amount bounds.
	rec = httptest.NewRecorder()
	a.handleBTCFaucet(rec, httptest.NewRequest(http.MethodPost, "/api/btc/faucet",
		bytes.NewBufferString(`{"address":"not-a-btc-address","sats":10000}`)))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	rec = httptest.NewRecorder()
	a.handleBTCFaucet(rec, httptest.NewRequest(http.MethodPost, "/api/btc/faucet",
		bytes.NewBufferString(`{"address":"`+addr+`","sats":`+jsonInt(btcFaucetMaxSats+1)+`}`)))
	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestBTYFaucetHandler(t *testing.T) {
	mock, srv := newFaucetChainMock(t)
	defer srv.Close()
	cfg := &Config{}
	cfg.ChainTitle = "user.p.rgbx."
	cfg.Users = []UserConfig{{ID: "demo", PrivKey: "c8729f05b10cc74d40feeb00376e11aa5b50e92b369d778b31b6e902c528f141"}}
	cfg.EVM.NativeSymbol = "BTY"
	cfg.EVM.NativePrecision = 8
	a := &app{cfg: cfg, chain: newChain33(srv.URL)}
	now := time.Unix(1_700_000_000, 0)
	a.faucetNow = func() time.Time { return now }

	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		a.handleBTYFaucet(rec, httptest.NewRequest(http.MethodPost, "/api/bty/faucet", bytes.NewBufferString(body)))
		return rec
	}

	// Validation.
	require.Equal(t, http.StatusBadRequest, post(`{"address":"not-a-chain33-address"}`).Code)
	require.Equal(t, http.StatusBadRequest, post(`{"address":"","amount":100}`).Code)
	require.Equal(t, http.StatusBadRequest, post(`{"address":"0x3333333333333333333333333333333333333333","amount":`+jsonInt(btyFaucetMaxAmount+1)+`}`).Code)
	require.Equal(t, http.StatusBadRequest, post(`{`).Code)
	mock.mu.Lock()
	require.Empty(t, mock.methods)
	mock.mu.Unlock()

	// Default amount (100 BTY) to a valid btc-format chain33 address.
	btcAddr := "14KEKbYtKKQm4wMthSK9J4La4nAiidGozt"
	rec := post(`{"address":"` + btcAddr + `"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp struct {
		Address   string `json:"address"`
		TxHash    string `json:"txHash"`
		Amount    int64  `json:"amount"`
		Symbol    string `json:"symbol"`
		Precision uint32 `json:"precision"`
		Committed bool   `json:"committed"`
		ExecOk    bool   `json:"execOk"`
		Balance   int64  `json:"balance"`
		Display   string `json:"display"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, btcAddr, resp.Address)
	require.Equal(t, mock.txHash, resp.TxHash)
	require.Equal(t, btyFaucetDefaultAmount, resp.Amount)
	require.Equal(t, "BTY", resp.Symbol)
	require.Equal(t, uint32(8), resp.Precision)
	require.True(t, resp.Committed)
	require.True(t, resp.ExecOk)
	require.Equal(t, mock.balance, resp.Balance)
	require.Equal(t, "200.00000000", resp.Display)

	mock.mu.Lock()
	require.Contains(t, mock.methods, "Chain33.CreateRawTransaction")
	require.Equal(t, btcAddr, mock.rawParams["to"])
	require.Equal(t, "coins", mock.rawParams["execer"])
	require.Equal(t, float64(btyFaucetDefaultAmount), mock.rawParams["amount"])
	require.Equal(t, cfg.Users[0].PrivKey, mock.signPriv)
	mock.mu.Unlock()

	// Per-address rate limit; 0x address is lowercased and can claim after cooldown.
	require.Equal(t, http.StatusTooManyRequests, post(`{"address":"`+btcAddr+`"}`).Code)
	now = now.Add(time.Minute + time.Second)
	rec = post(`{"address":"0xABCDEFabcdefABCDEFabcdefABCDEFabcdefABCD","amount":200000000}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp0x struct {
		Address string `json:"address"`
		Amount  int64  `json:"amount"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp0x))
	require.Equal(t, "0xabcdefabcdefabcdefabcdefabcdefabcdefabcd", resp0x.Address)
	require.Equal(t, int64(200000000), resp0x.Amount)
}

func TestBTYFaucetRejectsSelfTransferAndHonorsCooldownConfig(t *testing.T) {
	mock, srv := newFaucetChainMock(t)
	defer srv.Close()
	const key = "c8729f05b10cc74d40feeb00376e11aa5b50e92b369d778b31b6e902c528f141"
	cfg := &Config{}
	cfg.Users = []UserConfig{{ID: "demo", PrivKey: key}}
	cfg.EVM.NativeSymbol = "BTY"
	cfg.EVM.NativePrecision = 8
	one := int64(1)
	cfg.EVM.FaucetCooldownSeconds = &one
	a := &app{cfg: cfg, chain: newChain33(srv.URL)}
	now := time.Unix(1_700_000_000, 0)
	a.faucetNow = func() time.Time { return now }

	senderBTC, senderETH, err := deriveFaucetKeyAddresses(key)
	require.NoError(t, err)
	require.NotEmpty(t, senderBTC)
	require.NotEmpty(t, senderETH)

	// Sending from the faucet key to its own address is rejected with a clear 400.
	for _, body := range []string{
		`{"address":"` + senderBTC + `","amount":100000000}`,
		`{"address":"` + senderETH + `","amount":100000000}`,
	} {
		rec := httptest.NewRecorder()
		a.handleBTYFaucet(rec, httptest.NewRequest(http.MethodPost, "/api/bty/faucet", bytes.NewBufferString(body)))
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "与收款地址相同")
		require.Contains(t, rec.Body.String(), "AUTH_KEY2")
	}
	mock.mu.Lock()
	require.Empty(t, mock.methods)
	mock.mu.Unlock()

	// A different valid chain33 address succeeds; cooldownSeconds=1 rejects within 1s and
	// allows after 1s.
	rec := httptest.NewRecorder()
	a.handleBTYFaucet(rec, httptest.NewRequest(http.MethodPost, "/api/bty/faucet",
		bytes.NewBufferString(`{"address":"14KEKbYtKKQm4wMthSK9J4La4nAiidGozt","amount":100000000}`)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	now = now.Add(500 * time.Millisecond)
	rec = httptest.NewRecorder()
	a.handleBTYFaucet(rec, httptest.NewRequest(http.MethodPost, "/api/bty/faucet",
		bytes.NewBufferString(`{"address":"14KEKbYtKKQm4wMthSK9J4La4nAiidGozt","amount":100000000}`)))
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	now = now.Add(600 * time.Millisecond)
	rec = httptest.NewRecorder()
	a.handleBTYFaucet(rec, httptest.NewRequest(http.MethodPost, "/api/bty/faucet",
		bytes.NewBufferString(`{"address":"14KEKbYtKKQm4wMthSK9J4La4nAiidGozt","amount":100000000}`)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// cooldownSeconds=0 disables the limit for local demo use.
	zero := int64(0)
	cfg.EVM.FaucetCooldownSeconds = &zero
	now = now.Add(time.Millisecond)
	rec = httptest.NewRecorder()
	a.handleBTYFaucet(rec, httptest.NewRequest(http.MethodPost, "/api/bty/faucet",
		bytes.NewBufferString(`{"address":"14KEKbYtKKQm4wMthSK9J4La4nAiidGozt","amount":100000000}`)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = httptest.NewRecorder()
	a.handleBTYFaucet(rec, httptest.NewRequest(http.MethodPost, "/api/bty/faucet",
		bytes.NewBufferString(`{"address":"14KEKbYtKKQm4wMthSK9J4La4nAiidGozt","amount":100000000}`)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}
