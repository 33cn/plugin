package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/chaincfg"
)

// sealExpectation is the per-user RGB seal a deposit invoice must pay.
//
// After #104 the chain stores a dedicated RGB seal script next to the BTC deposit script.
// GetDepositAddress returns both; we use rgbPkScript as the expected beneficiary and re-derive
// it independently from the on-chain TSS pubkey. Both must be present and equal. The legacy
// shared CrossChainInfo.pkScript is only reachable when explicitly enabled for an old chain
// that has no per-user field.
type sealExpectation struct {
	ScriptHex             string `json:"scriptHex"`
	Source                string `json:"source"`
	LegacyFallback        bool   `json:"legacyFallback"`
	RGBAddress            string `json:"rgbAddress,omitempty"`
	RegisteredRgbPkScript string `json:"registeredRgbPkScript,omitempty"`
	DerivedScriptHex      string `json:"derivedScriptHex,omitempty"`
	TSSPubkeyHex          string `json:"tssPubkeyHex,omitempty"`
	DepositBTCAddress     string `json:"depositBtcAddress,omitempty"`
	DepositBTCPkScript    string `json:"depositBtcPkScript,omitempty"`
	RgbSealScriptVersion  uint32 `json:"rgbSealScriptVersion,omitempty"`
}

// resolveUserAddress accepts either a configured demo user ID (e.g. "demo" from the UI
// dropdown) or a raw chain33 address, returning the chain33 address used by on-chain queries.
func (a *app) resolveUserAddress(idOrAddr string) (string, error) {
	v := strings.TrimSpace(idOrAddr)
	if v == "" {
		return "", fmt.Errorf("缺少用户参数（user）")
	}
	if u, err := a.cfg.user(v); err == nil {
		return u.Address, nil
	}
	for i := range a.cfg.Users {
		if strings.EqualFold(a.cfg.Users[i].Address, v) {
			return a.cfg.Users[i].Address, nil
		}
	}
	// Raw chain33 address (or fallback for older callers) is passed through as-is; the chain
	// query decides whether it is valid/registered.
	return v, nil
}

func (a *app) expectedRGBSeal(ctx context.Context, user string, rgbInfo *rtypes.CrossChainInfo) (*sealExpectation, error) {
	addr, err := a.resolveUserAddress(user)
	if err != nil {
		return nil, err
	}
	user = addr
	item, err := a.chain.depositAddress(user)
	if err != nil {
		return nil, fmt.Errorf("读取 %s 的充值注册信息失败：%w", user, err)
	}
	rgbPk := strings.TrimSpace(item.GetRgbPkScript())
	rgbAddr := strings.TrimSpace(item.GetRgbAddress())

	if rgbPk != "" || rgbAddr != "" {
		if rgbPk == "" || rgbAddr == "" {
			return nil, fmt.Errorf("%s 的注册信息只有 rgbPkScript / rgbAddress 其中之一；请在当前链上重新注册", user)
		}
		// The per-user seal is only meaningful for the scheme this build derives. A missing
		// (0) or unknown version must fail closed instead of being assumed to be V1.
		if version := rgbInfo.GetRgbSealScriptVersion(); version != rtypes.RgbSealScriptVersionV1 {
			return nil, fmt.Errorf("链上为 %s 记录的 rgbSealScriptVersion=%d，但本构建只支持每用户 RGB 封存方案 %d；拒绝推导（fail closed）",
				rgbInfo.GetAssetSymbol(), version, rtypes.RgbSealScriptVersionV1)
		}
		btcInfo, err := a.chain.crossChainInfo(a.cfg.Assets.BTC.SourceSymbol)
		if err != nil {
			return nil, fmt.Errorf("读取 BTC TSS 公钥失败：%w", err)
		}
		tssPub := btcInfo.GetPubkey()
		if len(tssPub) == 0 {
			return nil, fmt.Errorf("链上 BTC TSS 公钥为空（DKG 尚未提交？）")
		}
		if len(rgbInfo.GetPubkey()) > 0 && !bytes.Equal(rgbInfo.GetPubkey(), tssPub) {
			return nil, fmt.Errorf("BTC 与 RGB20 链上 TSS 公钥不一致（fail closed）")
		}
		params, err := btcNetParams(a.cfg.BTC.Network)
		if err != nil {
			return nil, fmt.Errorf("BTC 网络参数错误：%w", err)
		}
		derivedHex, _, err := verifyPerUserRgbSeal(user, tssPub, rgbPk, rgbAddr, params)
		if err != nil {
			return nil, err
		}
		return &sealExpectation{
			ScriptHex:             derivedHex,
			Source:                "per-user-rgb-seal",
			RGBAddress:            rgbAddr,
			RegisteredRgbPkScript: rgbPk,
			DerivedScriptHex:      derivedHex,
			TSSPubkeyHex:          hex.EncodeToString(tssPub),
			DepositBTCAddress:     item.GetAddress(),
			DepositBTCPkScript:    item.GetPkScript(),
			RgbSealScriptVersion:  rgbInfo.GetRgbSealScriptVersion(),
		}, nil
	}

	// The chain has no per-user field. Do not silently fall back to the shared TSS script:
	// require an explicit opt-in and a legacy source, otherwise fail closed.
	if a.cfg.ExpectedSeal.Source != "crosschain-pkScript" || !a.cfg.ExpectedSeal.AllowLegacyFallback {
		return nil, fmt.Errorf("链上没有 %s 的每用户 rgbPkScript / rgbAddress；请在当前链上重新注册（旧版 crosschain-pkScript 回退默认关闭）", user)
	}
	if len(rgbInfo.GetPkScript()) == 0 {
		return nil, fmt.Errorf("请求了旧版回退（legacy fallback），但 CrossChainInfo(%s).pkScript 为空", rgbInfo.GetAssetSymbol())
	}
	return &sealExpectation{
		ScriptHex:          hex.EncodeToString(rgbInfo.GetPkScript()),
		Source:             "crosschain-pkScript-legacy",
		LegacyFallback:     true,
		TSSPubkeyHex:       hex.EncodeToString(rgbInfo.GetPubkey()),
		DepositBTCAddress:  item.GetAddress(),
		DepositBTCPkScript: item.GetPkScript(),
	}, nil
}

// verifyPerUserRgbSeal is the core fail-closed check: the registered rgbPkScript/rgbAddress
// must both exist and equal the values independently derived from the on-chain TSS pubkey.
func verifyPerUserRgbSeal(user string, tssPub []byte, registeredPk, registeredAddr string, params *chaincfg.Params) (derivedPkHex, derivedAddr string, err error) {
	if strings.TrimSpace(registeredPk) == "" || strings.TrimSpace(registeredAddr) == "" {
		return "", "", fmt.Errorf("注册信息中没有每用户 rgbPkScript / rgbAddress；请在当前链上重新注册")
	}
	raw, err := hex.DecodeString(strings.TrimSpace(registeredPk))
	if err != nil || len(raw) != 34 {
		return "", "", fmt.Errorf("注册的 rgbPkScript 不是 34 字节的 P2WSH 程序")
	}
	derivedPk, err := rtypes.DeriveRgbSealPkScript(user, tssPub)
	if err != nil {
		return "", "", fmt.Errorf("推导每用户 RGB 封存失败：%w", err)
	}
	derivedPkHex = hex.EncodeToString(derivedPk)
	if !strings.EqualFold(strings.TrimSpace(registeredPk), derivedPkHex) {
		return "", "", fmt.Errorf("注册的 rgbPkScript %s 与独立推导出的 %s 不一致（fail closed）", registeredPk, derivedPkHex)
	}
	derivedAddr, err = rtypes.DeriveRgbSealAddress(user, tssPub, params)
	if err != nil {
		return "", "", fmt.Errorf("推导每用户 RGB 封存地址失败：%w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(registeredAddr), derivedAddr) {
		return "", "", fmt.Errorf("注册的 rgbAddress %s 与独立推导出的 %s 不一致（fail closed）", registeredAddr, derivedAddr)
	}
	return derivedPkHex, derivedAddr, nil
}

// expectedInvoice is everything the browser needs to verify one invoice locally.
type expectedInvoice struct {
	Symbol                string `json:"symbol"`
	ScriptHex             string `json:"scriptHex"`
	ContractID            string `json:"contractId"`
	Precision             uint32 `json:"precision"`
	Amount                int64  `json:"amount"`
	SealSource            string `json:"sealSource"`
	SealError             string `json:"sealError,omitempty"`
	LegacyFallback        bool   `json:"legacyFallback"`
	TSSAddress            string `json:"tssAddress,omitempty"`
	AssetKind             uint32 `json:"assetKind"`
	AssetSymbol           string `json:"assetSymbol"`
	RGBAddress            string `json:"rgbAddress,omitempty"`
	RegisteredRgbPkScript string `json:"registeredRgbPkScript,omitempty"`
	DerivedScriptHex      string `json:"derivedScriptHex,omitempty"`
	TSSPubkeyHex          string `json:"tssPubkeyHex,omitempty"`
	DepositBTCAddress     string `json:"depositBtcAddress,omitempty"`
	DepositBTCPkScript    string `json:"depositBtcPkScript,omitempty"`
	RgbSealScriptVersion  uint32 `json:"rgbSealScriptVersion,omitempty"`
}

func (a *app) expectedInvoice(ctx context.Context, symbol, user string, amount int64) (*expectedInvoice, error) {
	resolvedUser, err := a.resolveUserAddress(user)
	if err != nil {
		return nil, err
	}
	user = resolvedUser
	info, err := a.chain.crossChainInfo(symbol)
	if err != nil {
		return nil, err
	}
	if info.GetPrecision() == rtypes.PrecisionUnknown {
		return nil, fmt.Errorf("%s 的精度（precision）尚未回填到链上（PrecisionUnknown）", symbol)
	}
	if info.GetAssetKind() != uint32(rtypes.CrossChainAssetRgb20) {
		return nil, fmt.Errorf("%s 未注册为 RGB20 资产（assetKind=%d）", symbol, info.GetAssetKind())
	}
	out := &expectedInvoice{
		Symbol:      symbol,
		ContractID:  "",
		Precision:   info.GetPrecision(),
		Amount:      amount,
		SealSource:  a.cfg.ExpectedSeal.Source,
		TSSAddress:  info.GetTssAddress(),
		AssetKind:   info.GetAssetKind(),
		AssetSymbol: info.GetAssetSymbol(),
	}
	seal, sealErr := a.expectedRGBSeal(ctx, user, info)
	if sealErr != nil {
		// A missing/mismatched per-user seal must fail closed for deposits (empty script never
		// matches). It must not block withdrawal-invoice checks, which do not use this seal.
		out.SealError = sealErr.Error()
	} else {
		out.ScriptHex = seal.ScriptHex
		out.SealSource = seal.Source
		out.LegacyFallback = seal.LegacyFallback
		out.RGBAddress = seal.RGBAddress
		out.RegisteredRgbPkScript = seal.RegisteredRgbPkScript
		out.DerivedScriptHex = seal.DerivedScriptHex
		out.TSSPubkeyHex = seal.TSSPubkeyHex
		out.DepositBTCAddress = seal.DepositBTCAddress
		out.DepositBTCPkScript = seal.DepositBTCPkScript
		out.RgbSealScriptVersion = seal.RgbSealScriptVersion
	}
	contractID, err := a.expectedContract(ctx, symbol, info)
	if err != nil {
		return nil, err
	}
	out.ContractID = contractID
	return out, nil
}

// expectedContract prefers the configured contract id and cross-checks it with the sidecar's
// ListAssets. The chain does not carry the RGB contract id, so those are the two local sources.
func (a *app) expectedContract(ctx context.Context, symbol string, info *rtypes.CrossChainInfo) (string, error) {
	cfgAsset := a.assetConfig(strings.ToUpper(symbol))
	configured := ""
	if cfgAsset != nil {
		configured = strings.TrimSpace(cfgAsset.ContractID)
	}
	sidecarID := ""
	if cfgAsset != nil && cfgAsset.SidecarSymbol != "" {
		id, _, err := a.sidecar.assetIDFor(ctx, cfgAsset.SidecarSymbol)
		if err == nil {
			sidecarID = id
		}
	}
	switch {
	case configured != "" && sidecarID != "" && configured != sidecarID:
		return "", fmt.Errorf("配置的 contractId %s 与侧车合约 %s 不一致", configured, sidecarID)
	case configured != "":
		return configured, nil
	case sidecarID != "":
		return sidecarID, nil
	default:
		return "", fmt.Errorf("无法确定 %s 的 RGB 合约 ID（请设置 assets.rgb20.contractId 或启动侧车）", symbol)
	}
}

// parseResult is the browser-facing form of the sidecar's ParseInvoice reply. All checks that
// decide whether an invoice may be shown happen in the browser; the backend only parses.
type parseResult struct {
	ContractID       string   `json:"contract_id"`
	SchemaID         string   `json:"schema_id"`
	Amount           string   `json:"amount"`
	WitnessScriptHex string   `json:"witness_script_hex"`
	SecretSeal       string   `json:"secret_seal"`
	Transports       []string `json:"transports"`
	Expiry           int64    `json:"expiry"`
	AssignmentName   string   `json:"assignment_name"`
	RecipientID      string   `json:"recipient_id"`
}

func (a *app) parseInvoice(ctx context.Context, invoice string) (*parseResult, error) {
	parsed, err := a.sidecar.parseInvoice(ctx, invoice)
	if err != nil {
		return nil, fmt.Errorf("侧车 ParseInvoice 失败：%w", err)
	}
	out := &parseResult{
		ContractID:       parsed.GetContractId(),
		SchemaID:         parsed.GetSchemaId(),
		Amount:           strconv.FormatInt(parsed.GetAmount(), 10),
		WitnessScriptHex: hex.EncodeToString(parsed.GetWitnessScript()),
		SecretSeal:       parsed.GetSecretSeal(),
		Transports:       parsed.GetTransports(),
		Expiry:           parsed.GetExpiry(),
		AssignmentName:   parsed.GetAssignmentName(),
		RecipientID:      parsed.GetRecipientId(),
	}
	if out.Transports == nil {
		out.Transports = []string{}
	}
	return out, nil
}
