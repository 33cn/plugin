package main

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/33cn/chain33/common/address"
	_ "github.com/33cn/chain33/system/address/btc"
	_ "github.com/33cn/chain33/system/address/eth"
	"github.com/btcsuite/btcd/btcec/v2"
)

// Config is the backend-only configuration. It may contain TEST-ONLY private keys and the
// signet faucet WIF, so it is never served to the browser and config.json is gitignored.
type Config struct {
	Listen     string `json:"listen"`
	ChainTitle string `json:"chainTitle"`

	Chain33 struct {
		RPC string `json:"rpc"`
	} `json:"chain33"`
	Gateway struct {
		BaseURL string `json:"baseUrl"`
		// EventsToken is an optional read-only token for GET /bridge/events*. When empty the
		// demo falls back to BridgeToken for reads.
		EventsToken string `json:"eventsToken"`
		// BridgeToken is the gateway's --bridge-token. It is used for the deposit-request SSE
		// stream and, when EventsToken is empty, for read-only ledger/metrics calls.
		BridgeToken string `json:"bridgeToken"`
		// MetricsURL overrides <baseUrl>/metrics (useful behind a reverse proxy).
		MetricsURL string `json:"metricsUrl"`
	} `json:"gateway"`
	Ops struct {
		// ParaNodes lists parallel-chain nodes queried with `docker exec ... chain33-cli`.
		// The signet compose file publishes no para RPC ports, so this is the read-only path.
		ParaNodes []ParaNode `json:"paraNodes"`
		// MaxEvents bounds how many ledger events the console loads (default 5000).
		MaxEvents int `json:"maxEvents"`
	} `json:"ops"`
	Sidecar struct {
		GRPC     string `json:"grpc"`
		TestHTTP string `json:"testHttp"`
		// AuthToken is an optional explicit sidecar bearer token. When empty the demo
		// falls back to RGB_SIDECAR_AUTH_TOKEN, then SIGNET_SIDECAR_AUTH_TOKEN (the variable
		// written to the signet harness runtime.env).
		AuthToken string `json:"authToken"`
		// DataDir is the host-side RGB sidecar data directory (the `data/sidecar` bind mount).
		// When set, the demo waits for a freshly registered deposit script to appear in
		// <dataDir>/user_scripts before paying it. Optional.
		DataDir string `json:"dataDir"`
	} `json:"sidecar"`

	Assets struct {
		BTC   AssetConfig `json:"btc"`
		RGB20 AssetConfig `json:"rgb20"`
	} `json:"assets"`

	ExpectedSeal struct {
		// "per-user-rgb-seal" (default) compares the invoice beneficiary with the user's
		// registered rgbPkScript and independently re-derives it from the on-chain TSS pubkey.
		// "crosschain-pkScript" is the legacy shared-TSS fallback and is disabled unless
		// AllowLegacyFallback is explicitly true.
		Source              string `json:"source"`
		AllowLegacyFallback bool   `json:"allowLegacyFallback"`
	} `json:"expectedSeal"`

	Users []UserConfig `json:"users"`

	BTC BTCConfig `json:"btc"`

	SimulatedPayment struct {
		// Enabled turns on the test-only "simulate RGB invoice payment" helper. It runs
		// `docker exec <paraContainer> curl` against the in-container sign-psbt endpoint,
		// which exists only in the signet harness.
		Enabled       bool   `json:"enabled"`
		ParaContainer string `json:"paraContainer"`
		SignPSBTURL   string `json:"signPsbtUrl"`
	} `json:"simulatedPayment"`

	LocalCompute struct {
		// AllowSidecarFallback lets local-compute mode use the local sidecar parser when no
		// browser WASM parser is loaded. The UI labels the fallback explicitly.
		AllowSidecarFallback bool `json:"allowSidecarFallback"`
	} `json:"localCompute"`

	// EVM is optional. It exposes the chain33 EVM RPC and deployed RgbxToken wrapper
	// contracts so the browser can connect an injected wallet and transfer wrapped assets.
	// No private keys belong here: the browser signs with the user's own wallet.
	EVM struct {
		ChainID         uint64           `json:"chainId"`
		ChainName       string           `json:"chainName"`
		RPCURL          string           `json:"rpcUrl"`
		NativeSymbol    string           `json:"nativeSymbol"`
		NativePrecision uint32           `json:"nativePrecision"`
		ExplorerURL     string           `json:"explorerUrl"`
		Assets          []EVMAssetConfig `json:"assets"`
		// FaucetEnabled is strictly test-only and defaults to false. FaucetAmount is in
		// chain33 native coin minimum units (8 decimals by default, e.g. 100 BTY =
		// 10000000000). FaucetKey is backend-only; empty falls back to users[0].PrivKey.
		FaucetEnabled         bool   `json:"faucetEnabled"`
		FaucetAmount          int64  `json:"faucetAmount"`
		FaucetKey             string `json:"faucetKey"`
		FaucetCooldownSeconds *int64 `json:"faucetCooldownSeconds"`
		// AssetFaucetEnabled enables the test-only wrapped RGBX faucet (default false).
		// AssetFaucetSymbol must match a configured evm.assets[].symbol; AssetFaucetAmount is
		// in that asset's minimum units (default 1 XBTC at 8 decimals = 100000000).
		// AssetFaucetKey is backend-only; empty falls back to FaucetKey then users[0].PrivKey.
		AssetFaucetEnabled bool   `json:"assetFaucetEnabled"`
		AssetFaucetSymbol  string `json:"assetFaucetSymbol"`
		AssetFaucetAmount  int64  `json:"assetFaucetAmount"`
		AssetFaucetKey     string `json:"assetFaucetKey"`
	} `json:"evm"`

	// Monitoring is optional. With every URL empty the demo runs unchanged and the Ops/Finance
	// panels report that monitoring is not configured.
	Monitoring struct {
		// AlertmanagerURL enables GET /api/monitoring/alerts (proxied /api/v2/alerts).
		AlertmanagerURL string `json:"alertmanagerUrl"`
		// PrometheusURL enables GET /api/monitoring/reconcile and /api/monitoring/targets.
		PrometheusURL string `json:"prometheusUrl"`
		// GrafanaURL is a plain link shown on the Finance tab; it is never embedded.
		GrafanaURL string `json:"grafanaUrl"`
	} `json:"monitoring"`
}

// AssetConfig identifies one bridged asset.
type AssetConfig struct {
	SourceSymbol  string `json:"sourceSymbol"`
	MappedSymbol  string `json:"mappedSymbol"`
	SidecarSymbol string `json:"sidecarSymbol"`
	Precision     uint32 `json:"precision"`
	// ContractID is the RGB contract id (rgb:...). It is not stored on chain today; the demo
	// keeps a copy here and cross-checks it with the sidecar's ListAssets when both are present.
	ContractID string `json:"contractId"`
	Kind       string `json:"kind"`
}

// UserConfig is one demo user. PrivKey is a signet TEST key only.
type UserConfig struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	PrivKey string `json:"privKey"`
	Address string `json:"address"`
}

// ParaNode is one parallel-chain node reachable through `docker exec`.
type ParaNode struct {
	Name      string `json:"name"`
	Container string `json:"container"`
	Conf      string `json:"conf"`
}

// BTCConfig is the external signet BTC node plus the faucet key used by the demo helper.
type BTCConfig struct {
	Network    string `json:"network"`
	RPCHost    string `json:"rpcHost"`
	RPCUser    string `json:"rpcUser"`
	RPCPass    string `json:"rpcPass"`
	RPCCert    string `json:"rpcCert"`
	FundingWIF string `json:"fundingWif"`
	// FaucetURL is an optional public-testnet faucet web page URL. It is shown in the browser
	// only and does not participate in backend logic.
	FaucetURL string `json:"faucetUrl"`
}

func loadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:8099"
	}
	if cfg.ChainTitle == "" {
		return nil, fmt.Errorf("chainTitle is required (the gateway's --chain-title, e.g. user.p.rgbx.)")
	}
	if cfg.Chain33.RPC == "" {
		return nil, fmt.Errorf("chain33.rpc is required")
	}
	if cfg.Gateway.BaseURL == "" {
		return nil, fmt.Errorf("gateway.baseUrl is required")
	}
	if cfg.Sidecar.GRPC == "" {
		return nil, fmt.Errorf("sidecar.grpc is required for invoice parsing")
	}
	if cfg.ExpectedSeal.Source == "" {
		cfg.ExpectedSeal.Source = "per-user-rgb-seal"
	}
	if cfg.Ops.MaxEvents <= 0 {
		cfg.Ops.MaxEvents = 5000
	}
	switch cfg.ExpectedSeal.Source {
	case "per-user-rgb-seal", "per-user":
		cfg.ExpectedSeal.Source = "per-user-rgb-seal"
	case "crosschain-pkScript":
		// Legacy fallback only; expectedRGBSeal still fails closed unless
		// AllowLegacyFallback is true and the chain has no per-user field.
	default:
		return nil, fmt.Errorf("expectedSeal.source must be per-user-rgb-seal or crosschain-pkScript")
	}
	if cfg.Assets.BTC.SourceSymbol == "" {
		cfg.Assets.BTC.SourceSymbol = "BTC"
	}
	if cfg.Assets.BTC.MappedSymbol == "" {
		cfg.Assets.BTC.MappedSymbol = "X" + cfg.Assets.BTC.SourceSymbol
	}
	if cfg.Assets.BTC.Precision == 0 {
		cfg.Assets.BTC.Precision = 8
	}
	if cfg.Assets.BTC.Kind == "" {
		cfg.Assets.BTC.Kind = "BTC"
	}
	if cfg.Assets.RGB20.SourceSymbol == "" {
		cfg.Assets.RGB20.SourceSymbol = "RGB20_USDT"
	}
	if cfg.Assets.RGB20.MappedSymbol == "" {
		cfg.Assets.RGB20.MappedSymbol = "X" + cfg.Assets.RGB20.SourceSymbol
	}
	if cfg.Assets.RGB20.Kind == "" {
		cfg.Assets.RGB20.Kind = "RGB20"
	}
	if len(cfg.Users) == 0 {
		return nil, fmt.Errorf("at least one users[] entry is required")
	}
	seen := map[string]bool{}
	for i := range cfg.Users {
		u := &cfg.Users[i]
		if u.ID == "" {
			u.ID = fmt.Sprintf("user%d", i+1)
		}
		if seen[u.ID] {
			return nil, fmt.Errorf("duplicate user id %q", u.ID)
		}
		seen[u.ID] = true
		priv, addr, err := deriveUserKey(u.PrivKey)
		if err != nil {
			return nil, fmt.Errorf("user %q: %w", u.ID, err)
		}
		u.PrivKey = priv
		if u.Address != "" && u.Address != addr {
			return nil, fmt.Errorf("user %q: configured address %s does not match privKey address %s", u.ID, u.Address, addr)
		}
		u.Address = addr
		if u.Label == "" {
			u.Label = u.ID
		}
	}
	if err := normalizeEVMConfig(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func deriveUserKey(privHex string) (priv, addr string, err error) {
	raw := strings.TrimPrefix(strings.TrimSpace(privHex), "0x")
	keyBytes, err := hex.DecodeString(raw)
	if err != nil || len(keyBytes) != 32 {
		return "", "", fmt.Errorf("privKey must be a 32-byte hex string")
	}
	privKey, _ := btcec.PrivKeyFromBytes(keyBytes)
	pub := privKey.PubKey().SerializeCompressed()
	return raw, address.PubKeyToAddr(-1, pub), nil
}

func deriveFaucetKeyAddresses(privHex string) (btcAddr, ethAddr string, err error) {
	raw := strings.TrimPrefix(strings.TrimSpace(privHex), "0x")
	keyBytes, err := hex.DecodeString(raw)
	if err != nil || len(keyBytes) != 32 {
		return "", "", fmt.Errorf("privKey must be a 32-byte hex string")
	}
	privKey, _ := btcec.PrivKeyFromBytes(keyBytes)
	pub := privKey.PubKey().SerializeCompressed()
	return address.PubKeyToAddr(-1, pub), address.PubKeyToAddr(2, pub), nil
}

func (c *Config) user(id string) (*UserConfig, error) {
	for i := range c.Users {
		if c.Users[i].ID == id {
			return &c.Users[i], nil
		}
	}
	return nil, fmt.Errorf("unknown user %q", id)
}

func (c *Config) userByAddress(addr string) (*UserConfig, bool) {
	for i := range c.Users {
		if c.Users[i].Address == addr {
			return &c.Users[i], true
		}
	}
	return nil, false
}

// safeConfig is the subset returned to the browser. It never contains private keys, the
// faucet WIF or the gateway token.
type safeConfig struct {
	Environment      string           `json:"environment"`
	TestOnly         bool             `json:"testOnly"`
	ChainTitle       string           `json:"chainTitle"`
	Chain33RPC       string           `json:"chain33Rpc"`
	GatewayURL       string           `json:"gatewayUrl"`
	SidecarGRPC      string           `json:"sidecarGrpc"`
	Assets           safeAssets       `json:"assets"`
	Users            []safeUser       `json:"users"`
	ExpectedSeal     string           `json:"expectedSealSource"`
	SealLegacy       bool             `json:"sealLegacyFallback"`
	SimulatedPayment bool             `json:"simulatedPayment"`
	LocalCompute     safeLocalCompute `json:"localCompute"`
	BTC              safeBTC          `json:"btc"`
	Capabilities     safeCapabilities `json:"capabilities"`
	Monitoring       safeMonitoring   `json:"monitoring"`
	EVM              safeEVM          `json:"evm"`
}

// safeEVM is the public EVM demo configuration. It contains only chain metadata, the RPC URL,
// wrapper addresses and the minimal wrapper ABI; keys never reach the browser.
type safeEVM struct {
	Configured            bool            `json:"configured"`
	ChainID               uint64          `json:"chainId,omitempty"`
	ChainName             string          `json:"chainName,omitempty"`
	RPCURL                string          `json:"rpcUrl,omitempty"`
	NativeSymbol          string          `json:"nativeSymbol,omitempty"`
	NativePrecision       uint32          `json:"nativePrecision,omitempty"`
	ExplorerURL           string          `json:"explorerUrl,omitempty"`
	FaucetEnabled         bool            `json:"faucetEnabled"`
	FaucetAmount          int64           `json:"faucetAmount,omitempty"`
	FaucetCooldownSeconds int64           `json:"faucetCooldownSeconds"`
	AssetFaucetEnabled    bool            `json:"assetFaucetEnabled"`
	AssetFaucetSymbol     string          `json:"assetFaucetSymbol,omitempty"`
	AssetFaucetAmount     int64           `json:"assetFaucetAmount,omitempty"`
	ABI                   json.RawMessage `json:"abi"`
	Assets                []safeEVMAsset  `json:"assets"`
}

type safeEVMAsset struct {
	Symbol       string `json:"symbol"`
	Name         string `json:"name"`
	Address      string `json:"address"`
	SourceSymbol string `json:"sourceSymbol"`
}

// safeMonitoring tells the browser which optional panels are configured. The Alertmanager and
// Prometheus URLs stay backend-only; only the Grafana link is exposed.
type safeMonitoring struct {
	Configured bool   `json:"configured"`
	Alerts     bool   `json:"alerts"`
	Reconcile  bool   `json:"reconcile"`
	Targets    bool   `json:"targets"`
	GrafanaURL string `json:"grafanaUrl,omitempty"`
}

type safeCapabilities struct {
	EventLedger     bool `json:"eventLedger"`
	DepositSSE      bool `json:"depositSse"`
	BridgeSnapshots bool `json:"bridgeSnapshots"`
}

type safeAssets struct {
	BTC   safeAsset `json:"btc"`
	RGB20 safeAsset `json:"rgb20"`
}

type safeAsset struct {
	SourceSymbol  string `json:"sourceSymbol"`
	MappedSymbol  string `json:"mappedSymbol"`
	SidecarSymbol string `json:"sidecarSymbol"`
	Precision     uint32 `json:"precision"`
	ContractID    string `json:"contractId,omitempty"`
	Kind          string `json:"kind"`
}

type safeUser struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Address string `json:"address"`
}

type safeLocalCompute struct {
	AllowSidecarFallback bool `json:"allowSidecarFallback"`
}

type safeBTC struct {
	Network        string `json:"network"`
	FundingAddress string `json:"fundingAddress,omitempty"`
	FaucetURL      string `json:"faucetUrl,omitempty"`
}

func (c *Config) safe() safeConfig {
	environment := strings.ToLower(strings.TrimSpace(c.BTC.Network))
	if environment == "" {
		environment = "signet"
	}
	out := safeConfig{
		Environment:      environment,
		TestOnly:         true,
		ChainTitle:       c.ChainTitle,
		Chain33RPC:       c.Chain33.RPC,
		GatewayURL:       c.Gateway.BaseURL,
		SidecarGRPC:      c.Sidecar.GRPC,
		ExpectedSeal:     c.ExpectedSeal.Source,
		SealLegacy:       c.ExpectedSeal.AllowLegacyFallback,
		SimulatedPayment: c.SimulatedPayment.Enabled,
		LocalCompute:     safeLocalCompute{AllowSidecarFallback: c.LocalCompute.AllowSidecarFallback},
		BTC:              safeBTC{Network: c.BTC.Network, FaucetURL: c.BTC.FaucetURL},
	}
	out.Assets.BTC = c.Assets.BTC.toSafeAsset()
	out.Assets.RGB20 = c.Assets.RGB20.toSafeAsset()
	for _, u := range c.Users {
		out.Users = append(out.Users, safeUser{ID: u.ID, Label: u.Label, Address: u.Address})
	}
	if addr, err := btcFundingAddress(c.BTC); err == nil {
		out.BTC.FundingAddress = addr
	}
	out.Capabilities = safeCapabilities{
		EventLedger:     c.Gateway.EventsToken != "" || c.Gateway.BridgeToken != "",
		DepositSSE:      c.Gateway.BridgeToken != "",
		BridgeSnapshots: c.Gateway.EventsToken != "" || c.Gateway.BridgeToken != "",
	}
	alerts := strings.TrimSpace(c.Monitoring.AlertmanagerURL) != ""
	prometheus := strings.TrimSpace(c.Monitoring.PrometheusURL) != ""
	out.Monitoring = safeMonitoring{
		Configured: alerts || prometheus,
		Alerts:     alerts,
		Reconcile:  prometheus,
		Targets:    prometheus,
		GrafanaURL: strings.TrimSpace(c.Monitoring.GrafanaURL),
	}
	out.EVM = safeEVM{
		Configured:            c.evmConfigured(),
		ChainID:               c.EVM.ChainID,
		ChainName:             c.EVM.ChainName,
		RPCURL:                c.EVM.RPCURL,
		NativeSymbol:          c.EVM.NativeSymbol,
		NativePrecision:       c.EVM.NativePrecision,
		ExplorerURL:           c.EVM.ExplorerURL,
		FaucetEnabled:         c.EVM.FaucetEnabled,
		FaucetAmount:          c.EVM.FaucetAmount,
		FaucetCooldownSeconds: c.faucetCooldownSeconds(),
		AssetFaucetEnabled:    c.EVM.AssetFaucetEnabled,
		AssetFaucetSymbol:     c.EVM.AssetFaucetSymbol,
		AssetFaucetAmount:     c.EVM.AssetFaucetAmount,
		ABI:                   json.RawMessage(evmWrapperABI),
	}
	for _, asset := range c.EVM.Assets {
		out.EVM.Assets = append(out.EVM.Assets, safeEVMAsset{
			Symbol:       asset.Symbol,
			Name:         asset.Name,
			Address:      asset.Address,
			SourceSymbol: asset.SourceSymbol,
		})
	}
	return out
}

func (a AssetConfig) toSafeAsset() safeAsset {
	return safeAsset{
		SourceSymbol:  a.SourceSymbol,
		MappedSymbol:  a.MappedSymbol,
		SidecarSymbol: a.SidecarSymbol,
		Precision:     a.Precision,
		ContractID:    a.ContractID,
		Kind:          a.Kind,
	}
}
