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
	"sync"
	"time"

	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/types"
	"github.com/33cn/plugin/plugin/dapp/rgbx/depositrequest"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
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
	evm        *evmClient

	faucetMu         sync.Mutex
	faucetLast       map[string]time.Time
	faucetNow        func() time.Time
	faucetCommitWait time.Duration
}

func (a *app) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/config", a.handleConfig)
	mux.HandleFunc("GET /api/status", a.handleStatus)
	mux.HandleFunc("GET /api/balance", a.handleBalance)
	mux.HandleFunc("GET /api/effective-config", a.handleEffectiveConfig)

	mux.HandleFunc("POST /api/btc/register", a.handleBTCRegister)
	mux.HandleFunc("GET /api/btc/deposit-address", a.handleBTCDepositAddress)
	mux.HandleFunc("POST /api/btc/send-test-deposit", a.handleBTCSendTestDeposit)
	mux.HandleFunc("POST /api/btc/faucet", a.handleBTCFaucet)
	mux.HandleFunc("POST /api/bty/faucet", a.handleBTYFaucet)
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
	mux.HandleFunc("POST /api/rgbx/transfer", a.handleRGBXTransfer)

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

	// EVM wallet / wrapped RGBX ERC20 (reads are proxied; transfers are signed by the
	// browser's injected wallet).
	mux.HandleFunc("GET /api/evm/wrapper", a.handleEVMWrapper)
	mux.HandleFunc("POST /api/evm/transfer-calldata", a.handleEVMTransferCalldata)
	mux.HandleFunc("GET /api/evm/receipt", a.handleEVMReceipt)
	mux.HandleFunc("GET /api/evm/native-balance", a.handleEVMNativeBalance)
	mux.HandleFunc("POST /api/evm/faucet", a.handleEVMFaucet)
	mux.HandleFunc("POST /api/evm/asset-faucet", a.handleEVMAssetFaucet)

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
	// The sidecar's engine lock is held for the duration of build/sweep operations that call
	// btcd through the tunnel; a 5s budget reports a healthy sidecar as offline whenever a
	// deposit or sweep is in flight. The other checks are cheap, so one shared, longer budget
	// keeps the status honest at the cost of a slower worst case.
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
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

const btcFaucetMaxSats int64 = 10_000_000

func (a *app) btcFaucetExternalMode() bool {
	network := strings.ToLower(strings.TrimSpace(a.cfg.BTC.Network))
	if network == "" {
		network = "signet"
	}
	return network != "regtest"
}

// handleBTCFaucet is a pure BTC-chain test faucet. On regtest it sends test BTC directly from
// the configured faucet WIF to the user-supplied BTC address (including auto-mining); on
// signet/testnet (or any non-regtest network) it returns the external btc.faucetUrl link
// instead of silently sending from the local WIF. It never registers a deposit script or mints
// XBTC.
func (a *app) handleBTCFaucet(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Address string `json:"address"`
		Sats    int64  `json:"sats"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var netParams = a.btcNet()
	addrStr := strings.TrimSpace(in.Address)
	if addrStr == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("缺少 BTC 地址（address）"))
		return
	}
	addr, err := btcutil.DecodeAddress(addrStr, netParams)
	if err != nil || !addr.IsForNet(netParams) {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("无效的 BTC 地址 %q（网络 %s）", addrStr, a.cfg.BTC.Network))
		return
	}
	if in.Sats <= 0 || in.Sats > btcFaucetMaxSats {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("数量必须在 [1, %d] 聪（sats）之间", btcFaucetMaxSats))
		return
	}
	canonical := addr.EncodeAddress()
	externalURL := strings.TrimSpace(a.cfg.BTC.FaucetURL)
	if a.btcFaucetExternalMode() {
		writeJSON(w, http.StatusOK, map[string]any{
			"external":  true,
			"faucetUrl": externalURL,
			"address":   canonical,
			"sats":      in.Sats,
			"network":   a.cfg.BTC.Network,
			"txid":      "",
			"note":      "当前网络使用外部 BTC 水龙头：请打开 faucetUrl 领取测试 BTC 并发送到 address；不会从本地 WIF 直接发送",
		})
		return
	}
	if a.btc == nil || !a.btc.ready() {
		writeErr(w, http.StatusServiceUnavailable, fmt.Errorf("BTC RPC 未配置"))
		return
	}
	if strings.TrimSpace(a.cfg.BTC.FundingWIF) == "" {
		writeErr(w, http.StatusServiceUnavailable, fmt.Errorf("BTC 水龙头未配置（btc.fundingWif）"))
		return
	}
	slot := "btc:" + canonical
	if err := a.reserveFaucetSlot(slot, a.evmFaucetNow()); err != nil {
		writeErr(w, http.StatusTooManyRequests, err)
		return
	}
	txid, err := a.btc.sendFromFaucet(canonical, in.Sats, 1000)
	if err != nil {
		a.releaseFaucetSlot(slot)
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"external":  false,
		"faucetUrl": externalURL,
		"txid":      txid,
		"address":   canonical,
		"sats":      in.Sats,
		"network":   a.cfg.BTC.Network,
		"note":      "纯 BTC 链测试水龙头：直接发送 BTC，不注册充值脚本、不申请发票、不自动铸币 XBTC",
	})
}

func (a *app) btcNet() *chaincfg.Params {
	if a.btc != nil && a.btc.net != nil {
		return a.btc.net
	}
	net, err := btcNetParams(a.cfg.BTC.Network)
	if err != nil {
		return &chaincfg.SigNetParams
	}
	return net
}

const (
	btyFaucetDefaultAmount int64 = 100 * 100000000 // 100 BTY at 8 decimals
	btyFaucetMaxAmount     int64 = 1000 * 100000000
)

func (a *app) nativeCoinPrecision() uint32 {
	if a.cfg.EVM.NativePrecision > 0 {
		return a.cfg.EVM.NativePrecision
	}
	return 8
}

func (a *app) nativeCoinSymbol() string {
	if s := strings.TrimSpace(a.cfg.EVM.NativeSymbol); s != "" {
		return s
	}
	return "BTY"
}

// handleBTYFaucet sends bounded test native chain33 coins (BTY) from the configured test
// faucet key/users[0] to a chain33 address (btc-format or 0x eth-format). It is a pure
// gas/fuel faucet, not a bridge/mint flow.
func (a *app) handleBTYFaucet(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Address string `json:"address"`
		Amount  int64  `json:"amount"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	addr := strings.TrimSpace(in.Address)
	if addr == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("缺少 chain33 地址（address）"))
		return
	}
	if evmAddressPattern.MatchString(addr) {
		addr = strings.ToLower(addr)
	} else if err := address.CheckAddress(addr, -1); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("无效的 chain33 地址 %q", in.Address))
		return
	}
	amount := in.Amount
	if amount == 0 {
		amount = btyFaucetDefaultAmount
	}
	if amount < 1 || amount > btyFaucetMaxAmount {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("数量必须在 [1, %d] 最小单位之间", btyFaucetMaxAmount))
		return
	}
	key := a.cfg.evmFaucetKey()
	if key == "" {
		writeErr(w, http.StatusServiceUnavailable, fmt.Errorf("BTY 水龙头未配置测试私钥（evm.faucetKey 或 users[0]）"))
		return
	}
	if btcSender, ethSender, err := deriveFaucetKeyAddresses(key); err == nil &&
		(strings.EqualFold(addr, btcSender) || strings.EqualFold(addr, ethSender)) {
		writeErr(w, http.StatusBadRequest, fmt.Errorf(
			"BTY 水龙头发送账户（%s）与收款地址相同，拒绝自转；请填写其他地址，或在 config.json 的 evm.faucetKey 配置独立且有余额的测试水龙头账户（本地 harness 可用 AUTH_KEY2 / 1JRNjdEqp4LJ5fqycUBm9ayCKSeeskgMKR），不要使用 users[0]", btcSender))
		return
	}
	slot := "bty:" + addr
	if err := a.reserveFaucetSlot(slot, a.evmFaucetNow()); err != nil {
		writeErr(w, http.StatusTooManyRequests, err)
		return
	}
	txHash, err := a.chain.transferCoins(addr, amount, key)
	if err != nil {
		a.releaseFaucetSlot(slot)
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	committed, execOk, waitErr := a.waitChain33Tx(r.Context(), txHash)
	if committed && !execOk {
		a.releaseFaucetSlot(slot)
		writeErr(w, http.StatusBadGateway, fmt.Errorf("BTY 水龙头交易已上链但执行失败：%s", txHash))
		return
	}
	precision := a.nativeCoinPrecision()
	resp := map[string]any{
		"address":   addr,
		"txHash":    txHash,
		"amount":    amount,
		"symbol":    a.nativeCoinSymbol(),
		"precision": precision,
		"committed": committed,
		"execOk":    committed && execOk,
		"note":      "纯 chain33 原生币（BTY）测试水龙头：用于 gas/fuel，不经过跨链桥",
	}
	if waitErr != nil {
		resp["waitError"] = waitErr.Error()
	}
	if bal, balErr := a.chain.coinBalance(addr); balErr == nil {
		resp["balance"] = bal
		resp["display"] = formatUnits(bal, precision)
	} else {
		resp["balanceError"] = balErr.Error()
	}
	writeJSON(w, http.StatusOK, resp)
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
		writeErr(w, http.StatusBadRequest, fmt.Errorf("sats 必须为正数"))
		return
	}
	item, err := a.chain.depositAddress(user.Address)
	if err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Errorf("读取充值地址失败（请先注册）：%w", err))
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
		writeErr(w, http.StatusBadRequest, fmt.Errorf("缺少地址（address）"))
		return
	}
	total, err := a.btc.receivedTotal(addr)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"address": addr, "receivedSats": total})
}

// handleRGBXTransfer transfers a mapped cross-chain RGBX asset (XBTC / XRGB20_USDT) between
// chain33 accounts using the selected demo user's key. The recipient may be a BTC-format or 0x
// eth-format chain33 address.
func (a *app) handleRGBXTransfer(w http.ResponseWriter, r *http.Request) {
	var in struct {
		User   string `json:"user"`
		Symbol string `json:"symbol"`
		To     string `json:"to"`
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
	asset := a.assetConfig(in.Symbol)
	if asset == nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("未知资产 %q（可用：%s / %s）", in.Symbol, a.cfg.Assets.BTC.MappedSymbol, a.cfg.Assets.RGB20.MappedSymbol))
		return
	}
	symbol := strings.TrimSpace(asset.MappedSymbol)
	if symbol == "" {
		symbol = "X" + asset.SourceSymbol
	}
	to := strings.TrimSpace(in.To)
	if to == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("缺少收款地址（to）"))
		return
	}
	if evmAddressPattern.MatchString(to) {
		to = strings.ToLower(to)
	} else if err := address.CheckAddress(to, -1); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("无效的 chain33 地址 %q（支持 BTC 格式或 0x 地址）", in.To))
		return
	}
	if in.Amount <= 0 || in.Amount > int64(rtypes.MaxAssetAmount) {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("数量必须在 [1, %d] 最小单位之间", int64(rtypes.MaxAssetAmount)))
		return
	}
	txHash, err := a.chain.transferAsset(symbol, to, in.Amount, user.PrivKey)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	committed, execOk, waitErr := a.waitChain33Tx(r.Context(), txHash)
	resp := map[string]any{
		"txHash":    txHash,
		"user":      user.ID,
		"symbol":    symbol,
		"to":        to,
		"amount":    in.Amount,
		"committed": committed,
		"execOk":    committed && execOk,
	}
	if waitErr != nil {
		resp["waitError"] = waitErr.Error()
	}
	if committed && !execOk {
		resp["error"] = "转账交易已上链但执行失败（ExecErr）"
	}
	writeJSON(w, http.StatusOK, resp)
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
		writeErr(w, http.StatusBadRequest, fmt.Errorf("未知资产 %q", in.Symbol))
		return
	}
	if in.Amount <= 0 || in.Amount > rtypes.MaxAssetAmount {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("数量必须在 [1, %d] 最小单位之间", int64(rtypes.MaxAssetAmount)))
		return
	}
	if strings.TrimSpace(in.Destination) == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("缺少目标地址（destination）"))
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
		writeErr(w, http.StatusBadRequest, fmt.Errorf("缺少交易哈希（txHash）"))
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
		writeErr(w, http.StatusBadRequest, fmt.Errorf("缺少哈希（hash）"))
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
		writeErr(w, http.StatusBadRequest, fmt.Errorf("数量必须在 [1, %d] 最小单位之间", int64(rtypes.MaxAssetAmount)))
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
		writeErr(w, http.StatusBadRequest, fmt.Errorf("缺少 id"))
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
		writeErr(w, http.StatusBadRequest, fmt.Errorf("缺少 id"))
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
		writeErr(w, http.StatusBadRequest, fmt.Errorf("缺少发票（invoice）"))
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

const (
	// rgbPayProvideTimeout bounds how long /api/rgb/pay-test waits for the broadcast anchor
	// transaction to be mined before give up (signet block time is ~10 minutes; ~2 blocks).
	rgbPayProvideTimeout = 20 * time.Minute
	// rgbPayProvideRetryInterval is the delay between AnchorPending retries of provide_consignment.
	rgbPayProvideRetryInterval = 10 * time.Second
)

// isAnchorPendingProvideError reports whether provide_consignment failed only because the
// anchor transaction is still unconfirmed (sidecar AnchorPending / HTTP 500 "not confirmed").
func isAnchorPendingProvideError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"not confirmed",
		"anchorpending",
		"anchor tx",
		"retry once it is mined",
		"not mined",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// retryProvideConsignment retries provide_consignment only for AnchorPending-class errors,
// bounded by ctx. A transaction confirmation on signet can take ~10 minutes; other errors
// (invalid consignment, wrong receive, transport failure) return immediately.
func retryProvideConsignment(ctx context.Context, interval time.Duration,
	provide func(context.Context) (string, error)) (string, error) {
	for {
		settle, err := provide(ctx)
		if err == nil {
			return settle, nil
		}
		if !isAnchorPendingProvideError(err) {
			return "", err
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", fmt.Errorf("waiting for anchor confirmation: %w (last error: %v)", ctx.Err(), err)
		case <-timer.C:
		}
	}
}

// handleRGBPayTest drives the signet harness' test-only payment path: sidecar user_pay ->
// in-container TSS sign-psbt -> broadcast -> wait for anchor confirmation ->
// provide_consignment -> consignment.post.
func (a *app) handleRGBPayTest(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.SimulatedPayment.Enabled {
		writeErr(w, http.StatusForbidden, fmt.Errorf("配置中已禁用模拟支付（simulated payment）"))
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
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invoice、receiveId 和 recipientId 为必填项"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 180*time.Second)
	defer cancel()

	steps := []string{}
	// Promote pending-mint seals so user_pay can select them.
	if err := a.sidecar.sync(ctx); err == nil {
		steps = append(steps, "侧车同步（sidecar sync）")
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
		steps = append(steps, fmt.Sprintf("user_pay 暂时失败，正在重试：%v", err))
		select {
		case <-ctx.Done():
			writeErr(w, http.StatusGatewayTimeout, ctx.Err())
			return
		case <-time.After(10 * time.Second):
		}
	}
	if err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Errorf("user_pay 失败：%w（步骤：%s）", err, strings.Join(steps, ", ")))
		return
	}
	steps = append(steps, "user_pay 已生成 psbt 与交割凭证（consignment）")
	signed, err := a.signPSBTInContainer(ctx, psbtHex)
	if err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Errorf("sign-psbt 失败：%w（步骤：%s）", err, strings.Join(steps, ", ")))
		return
	}
	steps = append(steps, "已用 TSS 签名 psbt")
	txid, err := a.btc.broadcastPSBT(signed)
	if err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Errorf("广播 psbt 失败：%w（步骤：%s）", err, strings.Join(steps, ", ")))
		return
	}
	steps = append(steps, "已广播 BTC 交易（tx）："+txid+"；等待至少 1 个 BTC 确认后交割")
	provideCtx, cancelProvide := context.WithTimeout(r.Context(), rgbPayProvideTimeout)
	defer cancelProvide()
	// regtest has no external miner: mine immediately and periodically while waiting for the
	// anchor confirmation, bounded by provideCtx. No-op on signet/mainnet.
	stopAutoMine := a.startRegtestMiner(provideCtx, regtestAutoMineInterval, 2)
	defer stopAutoMine()
	if a.btc != nil && a.btc.isRegtest() {
		steps = append(steps, "regtest 自动挖矿已开启（generate）")
	}
	settle, err := retryProvideConsignment(provideCtx, rgbPayProvideRetryInterval,
		func(c context.Context) (string, error) {
			return a.sidecar.provideConsignment(c, consignmentHex, in.ReceiveID)
		})
	if err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Errorf("provide_consignment 失败（等待 BTC 确认超时或出错）：%w（步骤：%s）", err, strings.Join(steps, ", ")))
		return
	}
	stopAutoMine()
	if a.btc != nil && a.btc.isRegtest() {
		// One more block after settlement so header sync to chain33 can progress and the
		// wallet/mint confirmation sees the anchor confirmed.
		a.btc.mineRegtestBlocks(1)
		steps = append(steps, "regtest 自动挖矿补出 1 块")
	}
	steps = append(steps, "侧车已完成接收（settled receive）："+settle)
	postCtx, cancelPost := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancelPost()
	if _, err := a.gateway.postConsignment(postCtx, in.RecipientID, txid, 1, consignmentHex); err != nil {
		writeErr(w, http.StatusBadGateway, fmt.Errorf("consignment.post 失败：%w（步骤：%s）", err, strings.Join(steps, ", ")))
		return
	}
	steps = append(steps, "交割凭证已提交到网关（gateway）")
	writeJSON(w, http.StatusOK, map[string]any{
		"txid":   txid,
		"settle": settle,
		"steps":  steps,
		"note":   "交割已在这笔 BTC 交易确认后完成；铸币仍需等待该交易在 signet 上达到 minBtcConfirmations 确认数",
	})
}

func (a *app) handleRGBUserInvoice(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.SimulatedPayment.Enabled {
		writeErr(w, http.StatusForbidden, fmt.Errorf("配置中已禁用模拟支付（simulated payment）"))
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
		return "", fmt.Errorf("解码 sign-psbt 响应失败：%w（响应体：%s）", err, truncate(out, 300))
	}
	if resp.Data.PSBT == "" {
		return "", fmt.Errorf("sign-psbt 返回了空的 psbt")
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
			return fmt.Errorf("官方节点未在 %s 内导入用户 %s 的充值脚本", timeout, userAddr)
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
		return nil, fmt.Errorf("私钥无效（invalid private key）")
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
		return fmt.Errorf("请求体为空（empty request body）")
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("JSON 无效：%w", err)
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
