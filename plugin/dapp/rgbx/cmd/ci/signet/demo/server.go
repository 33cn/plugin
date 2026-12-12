package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/33cn/chain33/types"
	"github.com/33cn/plugin/plugin/dapp/rgbx/depositrequest"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
)

type app struct {
	cfg        *Config
	chain      *Chain33
	gateway    *Gateway
	sidecar    *Sidecar
	btc        *btcNode
	ledger     ledgerStore
	fees       feeCache
	monitoring *monitoringClient
}

func (a *app) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/config", a.handleConfig)
	mux.HandleFunc("GET /api/status", a.handleStatus)
	mux.HandleFunc("GET /api/balance", a.handleBalance)
	mux.HandleFunc("GET /api/effective-config", a.handleEffectiveConfig)

	mux.HandleFunc("POST /api/btc/register", a.handleBTCRegister)
	mux.HandleFunc("GET /api/btc/deposit-address", a.handleBTCDepositAddress)
	mux.HandleFunc("POST /api/btc/send-test-deposit", a.handleBTCSendTestDeposit)
	mux.HandleFunc("GET /api/btc/received", a.handleBTCReceived)

	mux.HandleFunc("POST /api/withdraw", a.handleWithdraw)
	mux.HandleFunc("GET /api/withdraw/status", a.handleWithdrawStatus)
	mux.HandleFunc("GET /api/tx", a.handleTx)

	mux.HandleFunc("POST /api/deposit/request", a.handleDepositRequest)
	mux.HandleFunc("GET /api/deposit/request", a.handleDepositRequestGet)
	mux.HandleFunc("GET /api/deposit/status", a.handleDepositStatus)

	mux.HandleFunc("GET /api/invoice/expected", a.handleInvoiceExpected)
	mux.HandleFunc("POST /api/invoice/parse", a.handleInvoiceParse)
	mux.HandleFunc("GET /api/sidecar/assets", a.handleSidecarAssets)

	mux.HandleFunc("POST /api/rgb/pay-test", a.handleRGBPayTest)
	mux.HandleFunc("POST /api/rgb/user-invoice", a.handleRGBUserInvoice)

	// User history / status.
	mux.HandleFunc("GET /api/user/history", a.handleUserHistory)

	// Ops (read-only).
	mux.HandleFunc("GET /api/ops/overview", a.handleOpsOverview)
	mux.HandleFunc("GET /api/ops/metrics", a.handleOpsMetrics)
	mux.HandleFunc("GET /api/ops/bridge", a.handleOpsBridge)
	mux.HandleFunc("GET /api/ops/events", a.handleOpsEvents)
	mux.HandleFunc("GET /api/ops/sweep", a.handleOpsSweep)
	mux.HandleFunc("GET /api/ops/treasury", a.handleOpsTreasury)

	// Governance (submits real transactions).
	mux.HandleFunc("GET /api/gov/overview", a.handleGovOverview)
	mux.HandleFunc("GET /api/gov/seal", a.handleGovSeal)
	mux.HandleFunc("POST /api/gov/apply", a.handleGovApply)
	mux.HandleFunc("POST /api/gov/approve", a.handleGovApprove)

	// Finance (read-only, derived from the ledger / BTC txs).
	mux.HandleFunc("GET /api/finance/summary", a.handleFinanceSummary)

	// Monitoring (optional side-car; every endpoint degrades to a not-configured payload).
	mux.HandleFunc("GET /api/monitoring/alerts", a.handleMonitoringAlerts)
	mux.HandleFunc("GET /api/monitoring/reconcile", a.handleMonitoringReconcile)
	mux.HandleFunc("GET /api/monitoring/targets", a.handleMonitoringTargets)

	// Developer / integration.
	mux.HandleFunc("POST /api/dev/query", a.handleDevQuery)
	mux.HandleFunc("GET /api/dev/stream", a.handleDevStream)
}

func (a *app) assetConfig(symbol string) *AssetConfig {
	s := strings.ToUpper(strings.TrimSpace(symbol))
	for _, asset := range []*AssetConfig{&a.cfg.Assets.BTC, &a.cfg.Assets.RGB20} {
		if s == strings.ToUpper(asset.SourceSymbol) || s == strings.ToUpper(asset.MappedSymbol) {
			return asset
		}
	}
	return nil
}

func (a *app) handleConfig(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, a.cfg.safe())
}

func (a *app) handleStatus(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	out := map[string]any{}
	add := func(name string, fn func() (any, error)) {
		value, err := fn()
		if err != nil {
			out[name] = map[string]any{"ok": false, "error": err.Error()}
			return
		}
		out[name] = map[string]any{"ok": true, "value": value}
	}
	add("chain33", func() (any, error) {
		h, err := a.chain.lastHeight()
		return map[string]any{"height": h}, err
	})
	add("gateway", func() (any, error) {
		return nil, a.gateway.health(ctx)
	})
	add("sidecar", func() (any, error) {
		assets, err := a.sidecar.listAssets(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{"assets": len(assets.GetAssets())}, nil
	})
	add("btc", func() (any, error) {
		h, err := a.btc.height()
		return map[string]any{"height": h}, err
	})
	writeJSON(w, http.StatusOK, out)
}

func (a *app) handleBalance(w http.ResponseWriter, r *http.Request) {
	user, err := a.cfg.user(r.URL.Query().Get("user"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	mapped := strings.TrimSpace(r.URL.Query().Get("symbol"))
	if mapped == "" {
		mapped = a.cfg.Assets.RGB20.MappedSymbol
	}
	bal, err := a.chain.balance(user.Address, mapped)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	precision := uint32(0)
	for _, asset := range []AssetConfig{a.cfg.Assets.BTC, a.cfg.Assets.RGB20} {
		if strings.EqualFold(asset.MappedSymbol, mapped) {
			precision = asset.Precision
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"user":      user.ID,
		"address":   user.Address,
		"symbol":    mapped,
		"balance":   bal,
		"precision": precision,
		"display":   formatUnits(bal, precision),
	})
}

func (a *app) handleEffectiveConfig(w http.ResponseWriter, r *http.Request) {
	symbol := r.URL.Query().Get("symbol")
	if symbol == "" {
		symbol = a.cfg.Assets.RGB20.SourceSymbol
	}
	cfg, err := a.chain.effectiveBridgeConfig(symbol)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}

func (a *app) handleBTCRegister(w http.ResponseWriter, r *http.Request) {
	var in struct {
		User string `json:"user"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	user, err := a.cfg.user(in.User)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	hash, err := a.chain.submitAction(rtypes.NameRegisterDepositScriptAction, &rtypes.RegisterDepositScript{}, user.PrivKey)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"txHash": hash, "user": user.ID, "address": user.Address})
}

func (a *app) handleBTCDepositAddress(w http.ResponseWriter, r *http.Request) {
	user, err := a.cfg.user(r.URL.Query().Get("user"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	item, err := a.chain.depositAddress(user.Address)
	if err != nil {
		if isNotFound(err) {
			writeJSON(w, http.StatusOK, map[string]any{"registered": false, "user": user.ID, "address": user.Address})
			return
		}
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"registered":  true,
		"user":        user.ID,
		"chain33":     user.Address,
		"address":     item.GetAddress(),
		"pkScript":    item.GetPkScript(),
		"spec":        item.GetSpec(),
		"height":      item.GetHeight(),
		"index":       item.GetIndex(),
		"rgbPkScript": item.GetRgbPkScript(),
		"rgbAddress":  item.GetRgbAddress(),
	})
}

func (a *app) handleBTCSendTestDeposit(w http.ResponseWriter, r *http.Request) {
	var in struct {
		User string `json:"user"`
		Sats int64  `json:"sats"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	user, err := a.cfg.user(in.User)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if in.Sats <= 0 {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("sats must be positive"))
		return
	}
	item, err := a.chain.depositAddress(user.Address)
	if err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Errorf("read deposit address (register first): %w", err))
		return
	}
	if a.cfg.Sidecar.DataDir != "" {
		if err := waitForScriptImport(r.Context(), a.cfg.Sidecar.DataDir, user.Address, 120*time.Second); err != nil {
			writeErr(w, http.StatusGatewayTimeout, err)
			return
		}
	}
	txid, err := a.btc.sendFromFaucet(item.GetAddress(), in.Sats, 1000)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"txid":    txid,
		"address": item.GetAddress(),
		"sats":    in.Sats,
		"user":    user.ID,
		"chain33": user.Address,
	})
}

func (a *app) handleBTCReceived(w http.ResponseWriter, r *http.Request) {
	addr := r.URL.Query().Get("address")
	if addr == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("address is required"))
		return
	}
	total, err := a.btc.receivedTotal(addr)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"address": addr, "receivedSats": total})
}

func (a *app) handleWithdraw(w http.ResponseWriter, r *http.Request) {
	var in struct {
		User        string `json:"user"`
		Symbol      string `json:"symbol"`
		Amount      int64  `json:"amount"`
		FeeRate     int64  `json:"feeRate"`
		Destination string `json:"destination"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	user, err := a.cfg.user(in.User)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	asset := a.assetConfig(in.Symbol)
	if asset == nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("unknown asset %q", in.Symbol))
		return
	}
	if in.Amount <= 0 || in.Amount > rtypes.MaxAssetAmount {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("amount must be in [1, %d] min units", int64(rtypes.MaxAssetAmount)))
		return
	}
	if strings.TrimSpace(in.Destination) == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("destination is required"))
		return
	}
	if strings.EqualFold(asset.Kind, "RGB20") {
		// RGB20 提现不接受用户费率：链上只接受 0，矿工费率由桥选择。
		in.FeeRate = 0
	} else if in.FeeRate <= 0 {
		in.FeeRate = 1
	}
	payload := &rtypes.WithdrawAsset{
		Amount:          in.Amount,
		FeeRate:         in.FeeRate,
		DestinationAddr: in.Destination,
		AssetSymbol:     asset.SourceSymbol,
	}
	hash, err := a.chain.submitAction(rtypes.NameWithdrawAssetAction, payload, user.PrivKey)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"txHash":      hash,
		"user":        user.ID,
		"asset":       asset.SourceSymbol,
		"amount":      in.Amount,
		"feeRate":     in.FeeRate,
		"destination": in.Destination,
	})
}

func (a *app) handleWithdrawStatus(w http.ResponseWriter, r *http.Request) {
	hash := r.URL.Query().Get("txHash")
	if hash == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("txHash is required"))
		return
	}
	status, err := a.chain.withdrawStatus(hash)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (a *app) handleTx(w http.ResponseWriter, r *http.Request) {
	hash := r.URL.Query().Get("hash")
	if hash == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("hash is required"))
		return
	}
	detail, err := a.chain.txDetail(hash)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (a *app) handleDepositRequest(w http.ResponseWriter, r *http.Request) {
	var in struct {
		User   string `json:"user"`
		Amount int64  `json:"amount"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	user, err := a.cfg.user(in.User)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	asset := a.cfg.Assets.RGB20
	if in.Amount <= 0 || in.Amount > rtypes.MaxAssetAmount {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("amount must be in [1, %d] min units", int64(rtypes.MaxAssetAmount)))
		return
	}
	req := depositrequest.Request{
		RequestID:   fmt.Sprintf("demo-%d", time.Now().UnixNano()),
		Chain33Addr: user.Address,
		AssetSymbol: asset.SourceSymbol,
		Amount:      in.Amount,
		Timestamp:   time.Now().Unix(),
	}
	if err := req.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	priv, err := parsePriv(user.PrivKey)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	pub := priv.PubKey().SerializeCompressed()
	sig := ecdsa.Sign(priv, depositrequest.MessageHash(a.cfg.ChainTitle, req)).Serialize()
	body := depositRequestBody{
		RequestID:   req.RequestID,
		Chain33Addr: req.Chain33Addr,
		AssetSymbol: req.AssetSymbol,
		Amount:      req.Amount,
		Timestamp:   req.Timestamp,
		PublicKey:   hex.EncodeToString(pub),
		Signature:   hex.EncodeToString(sig),
	}
	resp, err := a.gateway.postDepositRequest(r.Context(), body)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"request_id": req.RequestID,
		"gateway":    resp,
		"user":       user.ID,
		"address":    user.Address,
		"asset":      req.AssetSymbol,
		"amount":     req.Amount,
	})
}

func (a *app) handleDepositRequestGet(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("id is required"))
		return
	}
	out, err := a.gateway.getDepositRequest(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *app) handleDepositStatus(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("id is required"))
		return
	}
	out, err := a.gateway.getDepositStatus(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *app) handleInvoiceExpected(w http.ResponseWriter, r *http.Request) {
	symbol := r.URL.Query().Get("symbol")
	if symbol == "" {
		symbol = a.cfg.Assets.RGB20.SourceSymbol
	}
	amount, _ := strconv.ParseInt(r.URL.Query().Get("amount"), 10, 64)
	user := r.URL.Query().Get("user")
	expected, err := a.expectedInvoice(r.Context(), symbol, user, amount)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, expected)
}

func (a *app) handleInvoiceParse(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Invoice string `json:"invoice"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(in.Invoice) == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invoice is required"))
		return
	}
	parsed, err := a.parseInvoice(r.Context(), in.Invoice)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"source": "sidecar", "parsed": parsed})
}

func (a *app) handleSidecarAssets(w http.ResponseWriter, r *http.Request) {
	resp, err := a.sidecar.listAssets(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleRGBPayTest drives the signet harness' test-only payment path: sidecar user_pay ->
// in-container TSS sign-psbt -> broadcast -> provide_consignment -> consignment.post.
func (a *app) handleRGBPayTest(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.SimulatedPayment.Enabled {
		writeErr(w, http.StatusForbidden, fmt.Errorf("simulated payment is disabled in config"))
		return
	}
	var in struct {
		Invoice     string `json:"invoice"`
		ReceiveID   string `json:"receiveId"`
		RecipientID string `json:"recipientId"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if in.Invoice == "" || in.ReceiveID == "" || in.RecipientID == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invoice, receiveId and recipientId are required"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 180*time.Second)
	defer cancel()

	steps := []string{}
	// Promote pending-mint seals so user_pay can select them.
	if err := a.sidecar.sync(ctx); err == nil {
		steps = append(steps, "sidecar sync")
	}
	var psbtHex, consignmentHex string
	var err error
	// The sidecar treats a flapping BTC RPC as "no UTXOs"; run.sh retries those shapes. A
	// manual retry button also works, but a couple of automatic attempts make the demo usable.
	for attempt := 1; attempt <= 3; attempt++ {
		psbtHex, consignmentHex, err = a.sidecar.userPay(ctx, in.Invoice)
		if err == nil {
			break
		}
		msg := err.Error()
		transient := strings.Contains(msg, "BTC inputs (") || strings.Contains(msg, "fee UTXO") ||
			strings.Contains(msg, "error sending request") || strings.Contains(msg, "connection")
		if !transient || attempt == 3 {
			break
		}
		steps = append(steps, fmt.Sprintf("user_pay attempt %d failed; retrying: %v", attempt, err))
		select {
		case <-ctx.Done():
			writeErr(w, http.StatusGatewayTimeout, ctx.Err())
			return
		case <-time.After(10 * time.Second):
		}
	}
	if err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Errorf("user_pay: %w (steps: %s)", err, strings.Join(steps, ", ")))
		return
	}
	steps = append(steps, "user_pay built psbt+consignment")
	signed, err := a.signPSBTInContainer(ctx, psbtHex)
	if err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Errorf("sign-psbt: %w (steps: %s)", err, strings.Join(steps, ", ")))
		return
	}
	steps = append(steps, "signed psbt with TSS")
	txid, err := a.btc.broadcastPSBT(signed)
	if err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Errorf("broadcast psbt: %w (steps: %s)", err, strings.Join(steps, ", ")))
		return
	}
	steps = append(steps, "broadcast BTC tx "+txid)
	settle, err := a.sidecar.provideConsignment(ctx, consignmentHex, in.ReceiveID)
	if err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Errorf("provide_consignment: %w (steps: %s)", err, strings.Join(steps, ", ")))
		return
	}
	steps = append(steps, "sidecar settled receive: "+settle)
	if _, err := a.gateway.postConsignment(ctx, in.RecipientID, txid, 1, consignmentHex); err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Errorf("consignment.post: %w (steps: %s)", err, strings.Join(steps, ", ")))
		return
	}
	steps = append(steps, "consignment posted to gateway")
	writeJSON(w, http.StatusOK, map[string]any{
		"txid":   txid,
		"settle": settle,
		"steps":  steps,
		"note":   "the mint still needs the BTC tx to reach minBtcConfirmations on signet",
	})
}

func (a *app) handleRGBUserInvoice(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.SimulatedPayment.Enabled {
		writeErr(w, http.StatusForbidden, fmt.Errorf("simulated payment is disabled in config"))
		return
	}
	var in struct {
		Amount int64 `json:"amount"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if in.Amount <= 0 {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("amount must be positive"))
		return
	}
	invoice, err := a.sidecar.userInvoice(r.Context(), a.cfg.Assets.RGB20.SidecarSymbol, in.Amount)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"invoice": invoice, "amount": in.Amount})
}

// signPSBTInContainer calls the test-only sign-psbt endpoint inside the official node
// container. That endpoint is bound to the container's loopback, so the host must docker exec.
func (a *app) signPSBTInContainer(ctx context.Context, psbtHex string) (string, error) {
	body, _ := json.Marshal(map[string]any{"psbt": psbtHex})
	out, err := runCommand(ctx, "docker", "exec", a.cfg.SimulatedPayment.ParaContainer,
		"curl", "-sf", "-X", "POST", a.cfg.SimulatedPayment.SignPSBTURL,
		"-H", "Content-Type: application/json", "-d", string(body))
	if err != nil {
		return "", err
	}
	var resp struct {
		Data struct {
			PSBT string `json:"psbt"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return "", fmt.Errorf("decode sign-psbt reply: %w (body: %s)", err, truncate(out, 300))
	}
	if resp.Data.PSBT == "" {
		return "", fmt.Errorf("sign-psbt returned an empty psbt")
	}
	return resp.Data.PSBT, nil
}

func runCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	out, err := commandOutput(ctx, name, args...)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func waitForScriptImport(ctx context.Context, dataDir, userAddr string, timeout time.Duration) error {
	dir := filepath.Join(dataDir, "user_scripts")
	// dataDir is optional: without it we cannot observe the import, so proceed (the bridge
	// still imports on its next poll; a payment that lands earlier may be discovered late).
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return nil
	}
	deadline := time.Now().Add(timeout)
	for {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			b, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				continue
			}
			if strings.Contains(string(b), `"`+userAddr+`"`) {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("official node did not import the deposit script for %s within %s", userAddr, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, types.ErrNotFound) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "not exist")
}

func parsePriv(privHex string) (*btcec.PrivateKey, error) {
	raw, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(privHex), "0x"))
	if err != nil || len(raw) != 32 {
		return nil, fmt.Errorf("invalid private key")
	}
	priv, _ := btcec.PrivKeyFromBytes(raw)
	return priv, nil
}

// formatUnits renders min units with exactly `precision` decimals using integer math only.
func formatUnits(units int64, precision uint32) string {
	if precision == 0 {
		return strconv.FormatInt(units, 10)
	}
	neg := units < 0
	if neg {
		units = -units
	}
	base := int64(1)
	for i := uint32(0); i < precision; i++ {
		base *= 10
	}
	whole := units / base
	frac := units % base
	s := fmt.Sprintf("%d.%0*d", whole, precision, frac)
	if neg {
		s = "-" + s
	}
	return s
}

func readJSON(r *http.Request, out any) error {
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return err
	}
	if len(body) == 0 {
		return fmt.Errorf("empty request body")
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]any{"error": err.Error()})
}
