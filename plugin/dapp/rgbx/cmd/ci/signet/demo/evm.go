package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"regexp"
	"strings"
	"time"

	gethabi "github.com/ethereum/go-ethereum/accounts/abi"
	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

// evmWrapperABI is the minimal RgbxToken ABI the demo needs: wrapper metadata, balances and
// transfer. The full ABI and bytecode live in plugin/dapp/evm/contracts/rgbx/generated.
const evmWrapperABI = `[
  {"inputs":[{"internalType":"address","name":"account","type":"address"}],"name":"balanceOf","outputs":[{"internalType":"uint256","name":"","type":"uint256"}],"stateMutability":"view","type":"function"},
  {"inputs":[],"name":"decimals","outputs":[{"internalType":"uint8","name":"","type":"uint8"}],"stateMutability":"view","type":"function"},
  {"inputs":[],"name":"totalSupply","outputs":[{"internalType":"uint256","name":"","type":"uint256"}],"stateMutability":"view","type":"function"},
  {"inputs":[{"internalType":"address","name":"to","type":"address"},{"internalType":"uint256","name":"amount","type":"uint256"}],"name":"transfer","outputs":[{"internalType":"bool","name":"","type":"bool"}],"stateMutability":"nonpayable","type":"function"}
]`

const (
	evmFaucetDefaultAmount      int64 = 100 * 100000000 // 100 BTY at 8 decimals
	evmFaucetMaxAmount          int64 = 1000 * 100000000
	evmAssetFaucetDefaultAmount int64 = 100000000 // 1 XBTC at 8 decimals
	evmAssetFaucetMaxAmount     int64 = 10 * 100000000
	evmFaucetCooldown                 = time.Minute
	evmFaucetCommitWait               = 10 * time.Second
)

var (
	evmAddressPattern = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)
	evmTxHashPattern  = regexp.MustCompile(`^0x[0-9a-fA-F]{64}$`)
	evmWrapperParsed  = func() gethabi.ABI {
		var parsed gethabi.ABI
		if err := json.Unmarshal([]byte(evmWrapperABI), &parsed); err != nil {
			panic(fmt.Sprintf("demo: invalid embedded EVM wrapper ABI: %v", err))
		}
		return parsed
	}()
)

// EVMAssetConfig is one deployed RgbxToken wrapper on the chain33 EVM.
type EVMAssetConfig struct {
	Symbol       string `json:"symbol"`
	Name         string `json:"name"`
	Address      string `json:"address"`
	SourceSymbol string `json:"sourceSymbol"`
}

func normalizeEVMConfig(c *Config) error {
	evm := &c.EVM
	evm.RPCURL = strings.TrimSpace(evm.RPCURL)
	evm.ChainName = strings.TrimSpace(evm.ChainName)
	evm.NativeSymbol = strings.TrimSpace(evm.NativeSymbol)
	evm.ExplorerURL = strings.TrimSpace(evm.ExplorerURL)
	if evm.ChainName == "" {
		evm.ChainName = "Chain33 EVM"
	}
	if evm.NativeSymbol == "" {
		evm.NativeSymbol = "BTY"
	}
	if evm.NativePrecision == 0 {
		evm.NativePrecision = 8
	}
	if evm.NativePrecision > 18 {
		return fmt.Errorf("evm.nativePrecision must be <= 18")
	}
	if evm.FaucetKey != "" {
		priv, _, err := deriveUserKey(evm.FaucetKey)
		if err != nil {
			return fmt.Errorf("evm.faucetKey: %w", err)
		}
		evm.FaucetKey = priv
	}
	if evm.FaucetCooldownSeconds == nil {
		v := int64(evmFaucetCooldown / time.Second)
		evm.FaucetCooldownSeconds = &v
	}
	if *evm.FaucetCooldownSeconds < 0 || *evm.FaucetCooldownSeconds > 86400 {
		return fmt.Errorf("evm.faucetCooldownSeconds must be in [0, 86400]")
	}
	if evm.FaucetEnabled {
		if evm.FaucetAmount == 0 {
			evm.FaucetAmount = evmFaucetDefaultAmount
		}
		if evm.FaucetAmount < 1 || evm.FaucetAmount > evmFaucetMaxAmount {
			return fmt.Errorf("evm.faucetAmount must be in [1, %d] native minimum units", evmFaucetMaxAmount)
		}
	} else if evm.FaucetAmount < 0 || evm.FaucetAmount > evmFaucetMaxAmount {
		return fmt.Errorf("evm.faucetAmount must be in [0, %d] native minimum units", evmFaucetMaxAmount)
	}
	if evm.AssetFaucetSymbol != "" {
		evm.AssetFaucetSymbol = strings.ToUpper(strings.TrimSpace(evm.AssetFaucetSymbol))
	}
	if evm.AssetFaucetKey != "" {
		priv, _, err := deriveUserKey(evm.AssetFaucetKey)
		if err != nil {
			return fmt.Errorf("evm.assetFaucetKey: %w", err)
		}
		evm.AssetFaucetKey = priv
	}
	if evm.AssetFaucetEnabled {
		if evm.AssetFaucetSymbol == "" {
			evm.AssetFaucetSymbol = "XBTC"
		}
		found := false
		for i := range evm.Assets {
			if evm.Assets[i].Symbol == evm.AssetFaucetSymbol {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("evm.assetFaucetSymbol %q must match a configured evm.assets[].symbol", evm.AssetFaucetSymbol)
		}
		if evm.AssetFaucetAmount == 0 {
			evm.AssetFaucetAmount = evmAssetFaucetDefaultAmount
		}
		if evm.AssetFaucetAmount < 1 || evm.AssetFaucetAmount > evmAssetFaucetMaxAmount {
			return fmt.Errorf("evm.assetFaucetAmount must be in [1, %d] asset minimum units", evmAssetFaucetMaxAmount)
		}
	} else if evm.AssetFaucetAmount < 0 || evm.AssetFaucetAmount > evmAssetFaucetMaxAmount {
		return fmt.Errorf("evm.assetFaucetAmount must be in [0, %d] asset minimum units", evmAssetFaucetMaxAmount)
	}
	seenSymbol := map[string]bool{}
	seenAddr := map[string]bool{}
	filtered := make([]EVMAssetConfig, 0, len(evm.Assets))
	for i := range evm.Assets {
		a := &evm.Assets[i]
		a.Symbol = strings.ToUpper(strings.TrimSpace(a.Symbol))
		a.Name = strings.TrimSpace(a.Name)
		a.Address = strings.ToLower(strings.TrimSpace(a.Address))
		a.SourceSymbol = strings.TrimSpace(a.SourceSymbol)
		if a.Address == "" {
			// Placeholder entries are kept in config.json until the wrapper is deployed.
			continue
		}
		if a.Symbol == "" {
			return fmt.Errorf("evm.assets[%d].symbol is required", i)
		}
		if !evmAddressPattern.MatchString(a.Address) {
			return fmt.Errorf("evm.assets[%d].address must be a 0x-prefixed 20-byte hex address", i)
		}
		if seenSymbol[a.Symbol] {
			return fmt.Errorf("duplicate evm asset symbol %q", a.Symbol)
		}
		if seenAddr[a.Address] {
			return fmt.Errorf("duplicate evm wrapper address %s", a.Address)
		}
		seenSymbol[a.Symbol] = true
		seenAddr[a.Address] = true
		if a.Name == "" {
			a.Name = a.Symbol
		}
		if a.SourceSymbol == "" {
			a.SourceSymbol = strings.TrimPrefix(a.Symbol, "X")
		}
		filtered = append(filtered, *a)
	}
	evm.Assets = filtered
	if evm.RPCURL != "" || len(evm.Assets) > 0 {
		if evm.RPCURL == "" {
			return fmt.Errorf("evm.rpcUrl is required when evm wrapper assets are configured")
		}
		if !strings.HasPrefix(evm.RPCURL, "http://") && !strings.HasPrefix(evm.RPCURL, "https://") {
			return fmt.Errorf("evm.rpcUrl must be an http(s) URL")
		}
		if evm.ChainID == 0 {
			return fmt.Errorf("evm.chainId must be greater than 0")
		}
	}
	return nil
}

func (c *Config) evmConfigured() bool {
	return c.EVM.RPCURL != "" && c.EVM.ChainID != 0 && len(c.EVM.Assets) > 0
}

func (c *Config) evmAsset(symbol string) (*EVMAssetConfig, error) {
	s := strings.ToUpper(strings.TrimSpace(symbol))
	for i := range c.EVM.Assets {
		if c.EVM.Assets[i].Symbol == s {
			return &c.EVM.Assets[i], nil
		}
	}
	return nil, fmt.Errorf("unknown evm asset %q", symbol)
}

// evmClient is a minimal read-only JSON-RPC client for the chain33 EVM RPC endpoint.
type evmClient struct {
	url string
	hc  *http.Client
}

func newEVMClient(c *Config) *evmClient {
	return &evmClient{url: c.EVM.RPCURL, hc: &http.Client{Timeout: 15 * time.Second}}
}

type evmRPCResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error"`
}

func (c *evmClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("evm %s: %w", method, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("evm %s: %w", method, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("evm %s: read response: %w", method, err)
	}
	var out evmRPCResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("evm %s: decode response: %w (body: %s)", method, err, truncate(raw, 300))
	}
	if out.Error != nil {
		msg := out.Error.Message
		if len(out.Error.Data) > 0 && string(out.Error.Data) != "null" {
			msg = strings.TrimSpace(msg + " " + string(out.Error.Data))
		}
		return nil, fmt.Errorf("evm %s: %s", method, msg)
	}
	return out.Result, nil
}

func (c *evmClient) ethCall(ctx context.Context, to string, data []byte) ([]byte, error) {
	raw, err := c.call(ctx, "eth_call", []any{
		map[string]string{"to": to, "data": hexutil.Encode(data)},
		"latest",
	})
	if err != nil {
		return nil, err
	}
	var hexResult string
	if err := json.Unmarshal(raw, &hexResult); err != nil {
		return nil, fmt.Errorf("evm eth_call: decode result: %w", err)
	}
	out, err := hexutil.Decode(hexResult)
	if err != nil {
		return nil, fmt.Errorf("evm eth_call: decode hex result: %w", err)
	}
	return out, nil
}

func (c *evmClient) readUint(ctx context.Context, to, method string, args ...any) (*big.Int, error) {
	data, err := evmWrapperParsed.Pack(method, args...)
	if err != nil {
		return nil, err
	}
	out, err := c.ethCall(ctx, to, data)
	if err != nil {
		return nil, err
	}
	values, err := evmWrapperParsed.Unpack(method, out)
	if err != nil {
		return nil, fmt.Errorf("evm %s: unpack result: %w", method, err)
	}
	if len(values) != 1 {
		return nil, fmt.Errorf("evm %s: unexpected result count %d", method, len(values))
	}
	switch v := values[0].(type) {
	case *big.Int:
		return v, nil
	case uint8:
		return new(big.Int).SetUint64(uint64(v)), nil
	case uint64:
		return new(big.Int).SetUint64(v), nil
	case uint16:
		return new(big.Int).SetUint64(uint64(v)), nil
	case uint32:
		return new(big.Int).SetUint64(uint64(v)), nil
	default:
		return nil, fmt.Errorf("evm %s: unexpected result type %T", method, values[0])
	}
}

func (c *evmClient) decimals(ctx context.Context, wrapper string) (uint8, error) {
	v, err := c.readUint(ctx, wrapper, "decimals")
	if err != nil {
		return 0, err
	}
	if !v.IsUint64() || v.Uint64() > 255 {
		return 0, fmt.Errorf("evm decimals: value %s out of range", v)
	}
	return uint8(v.Uint64()), nil
}

func (c *evmClient) totalSupply(ctx context.Context, wrapper string) (*big.Int, error) {
	return c.readUint(ctx, wrapper, "totalSupply")
}

func (c *evmClient) balanceOf(ctx context.Context, wrapper, account string) (*big.Int, error) {
	return c.readUint(ctx, wrapper, "balanceOf", gethcommon.HexToAddress(account))
}

// evmTransferCalldata encodes RgbxToken.transfer(address,uint256). The amount is supplied in
// minimum units as a base-10 integer string.
func validTxHash(hash string) bool {
	return evmTxHashPattern.MatchString(hash)
}

func evmTransferCalldata(to, amount string) ([]byte, error) {
	if !evmAddressPattern.MatchString(to) {
		return nil, fmt.Errorf("recipient must be a 0x-prefixed 20-byte hex address")
	}
	amount = strings.TrimSpace(amount)
	value, ok := new(big.Int).SetString(amount, 10)
	if !ok || value.Sign() <= 0 {
		return nil, fmt.Errorf("amount must be a positive base-10 integer in minimum units")
	}
	max := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	if value.Cmp(max) > 0 {
		return nil, fmt.Errorf("amount exceeds uint256")
	}
	return evmWrapperParsed.Pack("transfer", gethcommon.HexToAddress(to), value)
}

func (c *Config) evmFaucetKey() string {
	if c.EVM.FaucetKey != "" {
		return c.EVM.FaucetKey
	}
	if len(c.Users) > 0 {
		return c.Users[0].PrivKey
	}
	return ""
}

func (c *Config) faucetCooldown() time.Duration {
	if c.EVM.FaucetCooldownSeconds != nil {
		return time.Duration(*c.EVM.FaucetCooldownSeconds) * time.Second
	}
	return evmFaucetCooldown
}

func (c *Config) faucetCooldownSeconds() int64 {
	return int64(c.faucetCooldown() / time.Second)
}

func (a *app) evmFaucetNow() time.Time {
	if a.faucetNow != nil {
		return a.faucetNow()
	}
	return time.Now()
}

func (a *app) waitChain33Tx(ctx context.Context, txHash string) (committed, execOk bool, err error) {
	wait := evmFaucetCommitWait
	if a.faucetCommitWait > 0 {
		wait = a.faucetCommitWait
	}
	deadline := time.Now().Add(wait)
	for {
		detail, derr := a.chain.txDetail(txHash)
		if derr == nil {
			if c, _ := detail["committed"].(bool); c {
				ok, _ := detail["execOk"].(bool)
				return true, ok, nil
			}
		}
		if time.Now().After(deadline) {
			return false, false, nil
		}
		select {
		case <-ctx.Done():
			return false, false, ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func bigUnitsDisplay(v *big.Int, precision uint8) string {
	if v == nil {
		return ""
	}
	s := v.String()
	if precision == 0 {
		return s
	}
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	for len(s) <= int(precision) {
		s = "0" + s
	}
	cut := len(s) - int(precision)
	out := s[:cut] + "." + s[cut:]
	if neg {
		out = "-" + out
	}
	return out
}

func (c *Config) evmAssetFaucetKey() string {
	if c.EVM.AssetFaucetKey != "" {
		return c.EVM.AssetFaucetKey
	}
	return c.evmFaucetKey()
}

// reserveFaucetSlot enforces the per-address cooldown and returns a rollback function.
func (a *app) reserveFaucetSlot(key string, now time.Time) error {
	a.faucetMu.Lock()
	defer a.faucetMu.Unlock()
	if a.faucetLast == nil {
		a.faucetLast = map[string]time.Time{}
	}
	cooldown := a.cfg.faucetCooldown()
	if cooldown <= 0 {
		return nil
	}
	if last, ok := a.faucetLast[key]; ok {
		elapsed := now.Sub(last)
		if elapsed < cooldown {
			wait := cooldown - elapsed
			return fmt.Errorf("水龙头请求过于频繁（rate limited），请约 %d 秒后再试", int((wait+time.Second-1)/time.Second))
		}
	}
	a.faucetLast[key] = now
	return nil
}

func (a *app) releaseFaucetSlot(key string) {
	a.faucetMu.Lock()
	delete(a.faucetLast, key)
	a.faucetMu.Unlock()
}

// handleEVMAssetFaucet sends a bounded amount of a wrapped RGBX test asset from the configured
// test sender to an eth-format 0x address using the existing rgbx Transfer action.
func (a *app) handleEVMAssetFaucet(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Address string `json:"address"`
		Asset   string `json:"asset"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if !a.cfg.EVM.AssetFaucetEnabled {
		writeErr(w, http.StatusForbidden, fmt.Errorf("包装资产测试水龙头未启用（set evm.assetFaucetEnabled=true only on test networks）"))
		return
	}
	if !a.cfg.evmConfigured() {
		writeErr(w, http.StatusServiceUnavailable, fmt.Errorf("EVM is not configured"))
		return
	}
	addr := strings.ToLower(strings.TrimSpace(in.Address))
	if !evmAddressPattern.MatchString(addr) {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("address must be a 0x-prefixed 20-byte hex address"))
		return
	}
	symbol := a.cfg.EVM.AssetFaucetSymbol
	if requested := strings.ToUpper(strings.TrimSpace(in.Asset)); requested != "" {
		if requested != symbol {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("asset %q is not enabled for the test faucet (configured: %s)", requested, symbol))
			return
		}
	}
	asset, err := a.cfg.evmAsset(symbol)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, fmt.Errorf("configured faucet asset is not available: %w", err))
		return
	}
	key := a.cfg.evmAssetFaucetKey()
	if key == "" {
		writeErr(w, http.StatusServiceUnavailable, fmt.Errorf("asset faucet key is not configured"))
		return
	}
	amount := a.cfg.EVM.AssetFaucetAmount
	if amount <= 0 || amount > evmAssetFaucetMaxAmount {
		writeErr(w, http.StatusServiceUnavailable, fmt.Errorf("invalid asset faucet amount"))
		return
	}
	slot := "asset:" + symbol + ":" + addr
	if err := a.reserveFaucetSlot(slot, a.evmFaucetNow()); err != nil {
		writeErr(w, http.StatusTooManyRequests, err)
		return
	}
	txHash, err := a.chain.transferAsset(symbol, addr, amount, key)
	if err != nil {
		a.releaseFaucetSlot(slot)
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	committed, execOk, waitErr := a.waitChain33Tx(r.Context(), txHash)
	if committed && !execOk {
		a.releaseFaucetSlot(slot)
		writeErr(w, http.StatusBadGateway, fmt.Errorf("asset faucet tx committed but failed: %s", txHash))
		return
	}
	resp := map[string]any{
		"address":   addr,
		"asset":     symbol,
		"txHash":    txHash,
		"amount":    amount,
		"committed": committed,
		"execOk":    committed && execOk,
	}
	if waitErr != nil {
		resp["waitError"] = waitErr.Error()
	}
	client := a.evm
	if client == nil {
		client = newEVMClient(a.cfg)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if decimals, derr := client.decimals(ctx, asset.Address); derr == nil {
		resp["decimals"] = decimals
		if balance, berr := client.balanceOf(ctx, asset.Address, addr); berr == nil {
			resp["balance"] = balance.String()
			resp["display"] = bigUnitsDisplay(balance, decimals)
		} else {
			resp["balanceError"] = berr.Error()
		}
	} else {
		resp["balanceError"] = derr.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleEVMFaucet sends a bounded amount of test native BTY coins to an eth-format 0x address
// from the configured test faucet key (default users[0]). It is disabled by default and
// rate-limited per address.
func (a *app) handleEVMFaucet(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Address string `json:"address"`
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if !a.cfg.EVM.FaucetEnabled {
		writeErr(w, http.StatusForbidden, fmt.Errorf("BTY 测试水龙头未启用（set evm.faucetEnabled=true only on test networks）"))
		return
	}
	if !a.cfg.evmConfigured() {
		writeErr(w, http.StatusServiceUnavailable, fmt.Errorf("EVM is not configured"))
		return
	}
	addr := strings.ToLower(strings.TrimSpace(in.Address))
	if !evmAddressPattern.MatchString(addr) {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("address must be a 0x-prefixed 20-byte hex address"))
		return
	}
	key := a.cfg.evmFaucetKey()
	if key == "" {
		writeErr(w, http.StatusServiceUnavailable, fmt.Errorf("faucet key is not configured"))
		return
	}
	amount := a.cfg.EVM.FaucetAmount
	if amount <= 0 || amount > evmFaucetMaxAmount {
		writeErr(w, http.StatusServiceUnavailable, fmt.Errorf("invalid faucet amount"))
		return
	}

	slot := "evm-bty:" + addr
	if err := a.reserveFaucetSlot(slot, a.evmFaucetNow()); err != nil {
		writeErr(w, http.StatusTooManyRequests, err)
		return
	}
	rollback := func() { a.releaseFaucetSlot(slot) }

	txHash, err := a.chain.transferCoins(addr, amount, key)
	if err != nil {
		rollback()
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	committed, execOk, waitErr := a.waitChain33Tx(r.Context(), txHash)
	if committed && !execOk {
		rollback()
		writeErr(w, http.StatusBadGateway, fmt.Errorf("faucet tx committed but failed: %s", txHash))
		return
	}
	resp := map[string]any{
		"address":         addr,
		"txHash":          txHash,
		"amount":          amount,
		"nativeSymbol":    a.cfg.EVM.NativeSymbol,
		"nativePrecision": a.cfg.EVM.NativePrecision,
		"committed":       committed,
		"execOk":          committed && execOk,
	}
	if waitErr != nil {
		resp["waitError"] = waitErr.Error()
	}
	if bal, balErr := a.chain.coinBalance(addr); balErr == nil {
		resp["balance"] = bal
		resp["display"] = formatUnits(bal, a.cfg.EVM.NativePrecision)
	} else {
		resp["balanceError"] = balErr.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleEVMNativeBalance returns the chain33 native coin balance of an eth-format address.
func (a *app) handleEVMNativeBalance(w http.ResponseWriter, r *http.Request) {
	addr := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("address")))
	if !evmAddressPattern.MatchString(addr) {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("address must be a 0x-prefixed 20-byte hex address"))
		return
	}
	precision := a.cfg.EVM.NativePrecision
	if precision == 0 {
		precision = 8
	}
	symbol := a.cfg.EVM.NativeSymbol
	if symbol == "" {
		symbol = "BTY"
	}
	bal, err := a.chain.coinBalance(addr)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"address":   addr,
		"balance":   bal,
		"precision": precision,
		"symbol":    symbol,
		"display":   formatUnits(bal, precision),
	})
}

// handleEVMWrapper returns decimals/totalSupply and, when address is supplied, balanceOf.
func (a *app) handleEVMWrapper(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.evmConfigured() {
		writeJSON(w, http.StatusOK, map[string]any{"configured": false})
		return
	}
	asset, err := a.cfg.evmAsset(r.URL.Query().Get("asset"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	account := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("address")))
	if account != "" && !evmAddressPattern.MatchString(account) {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("address must be a 0x-prefixed 20-byte hex address"))
		return
	}
	client := a.evm
	if client == nil {
		client = newEVMClient(a.cfg)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	decimals, err := client.decimals(ctx, asset.Address)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	totalSupply, err := client.totalSupply(ctx, asset.Address)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	out := map[string]any{
		"configured":  true,
		"asset":       map[string]any{"symbol": asset.Symbol, "name": asset.Name, "address": asset.Address, "sourceSymbol": asset.SourceSymbol},
		"decimals":    decimals,
		"totalSupply": totalSupply.String(),
	}
	if account != "" {
		balance, err := client.balanceOf(ctx, asset.Address, account)
		if err != nil {
			writeErr(w, http.StatusBadGateway, err)
			return
		}
		out["address"] = account
		out["balanceOf"] = balance.String()
	}
	writeJSON(w, http.StatusOK, out)
}

// handleEVMTransferCalldata builds wrapper.transfer(to, amount) calldata for the injected
// wallet to sign. The browser never supplies an RPC URL or contract address.
func (a *app) handleEVMTransferCalldata(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.evmConfigured() {
		writeErr(w, http.StatusServiceUnavailable, fmt.Errorf("EVM is not configured"))
		return
	}
	var req struct {
		Asset  string `json:"asset"`
		To     string `json:"to"`
		Amount string `json:"amount"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid request body: %w", err))
		return
	}
	asset, err := a.cfg.evmAsset(req.Asset)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	to := strings.ToLower(strings.TrimSpace(req.To))
	data, err := evmTransferCalldata(to, req.Amount)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"asset": asset.Symbol,
		"to":    asset.Address,
		"data":  hexutil.Encode(data),
	})
}

// handleEVMReceipt proxies eth_getTransactionReceipt for a transaction hash returned by the
// injected wallet.
func (a *app) handleEVMReceipt(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.evmConfigured() {
		writeJSON(w, http.StatusOK, map[string]any{"configured": false, "receipt": nil})
		return
	}
	hash := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("hash")))
	if !validTxHash(hash) {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("hash must be a 0x-prefixed 32-byte hex string"))
		return
	}
	client := a.evm
	if client == nil {
		client = newEVMClient(a.cfg)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	raw, err := client.call(ctx, "eth_getTransactionReceipt", []string{hash})
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	if len(raw) == 0 || string(raw) == "null" {
		writeJSON(w, http.StatusOK, map[string]any{"configured": true, "hash": hash, "receipt": nil})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"configured": true, "hash": hash, "receipt": json.RawMessage(raw)})
}
