package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

// expectedSeal resolves the script a deposit invoice must pay. Today the bridge publishes one
// TSS script per asset in CrossChainInfo.pkScript, so that is the expected seal. The interface
// leaves room for a per-user seal script later without changing the verification code.
type expectedSeal interface {
	Script(ctx context.Context, symbol, user string) (script []byte, source string, err error)
}

// crossChainPkScriptSeal is the current model: CrossChainInfo.pkScript (the TSS script).
type crossChainPkScriptSeal struct {
	chain *Chain33
}

func (s crossChainPkScriptSeal) Script(_ context.Context, symbol, _ string) ([]byte, string, error) {
	info, err := s.chain.crossChainInfo(symbol)
	if err != nil {
		return nil, "", err
	}
	if len(info.GetPkScript()) == 0 {
		return nil, "", fmt.Errorf("CrossChainInfo(%s).pkScript is empty (DKG not committed?)", symbol)
	}
	return info.GetPkScript(), "crosschain-pkScript", nil
}

// perUserSeal is the documented extension point. A future deployment derives a seal script from
// the user (for example from the chain33 address) and this is the only implementation that
// changes. Until then it fails closed rather than silently skipping the check.
type perUserSeal struct{}

func (perUserSeal) Script(_ context.Context, symbol, user string) ([]byte, string, error) {
	return nil, "", fmt.Errorf("per-user seal source is not configured for %s user %s", symbol, user)
}

func newExpectedSeal(source string, chain *Chain33) expectedSeal {
	if source == "per-user" {
		return perUserSeal{}
	}
	return crossChainPkScriptSeal{chain: chain}
}

// expectedInvoice is everything the browser needs to verify one invoice locally.
type expectedInvoice struct {
	Symbol      string `json:"symbol"`
	ScriptHex   string `json:"scriptHex"`
	ContractID  string `json:"contractId"`
	Precision   uint32 `json:"precision"`
	Amount      int64  `json:"amount"`
	SealSource  string `json:"sealSource"`
	SealError   string `json:"sealError,omitempty"`
	TSSAddress  string `json:"tssAddress,omitempty"`
	AssetKind   uint32 `json:"assetKind"`
	AssetSymbol string `json:"assetSymbol"`
}

func (a *app) expectedInvoice(ctx context.Context, symbol, user string, amount int64) (*expectedInvoice, error) {
	info, err := a.chain.crossChainInfo(symbol)
	if err != nil {
		return nil, err
	}
	if info.GetPrecision() == rtypes.PrecisionUnknown {
		return nil, fmt.Errorf("%s precision is not yet backfilled on chain (PrecisionUnknown)", symbol)
	}
	if info.GetAssetKind() != uint32(rtypes.CrossChainAssetRgb20) {
		return nil, fmt.Errorf("%s is not registered as an RGB20 asset (assetKind=%d)", symbol, info.GetAssetKind())
	}
	script, source, sealErr := a.seal.Script(ctx, symbol, user)
	sealError := ""
	if sealErr != nil {
		// A missing seal must fail closed for deposits (empty script never matches). It must
		// not block withdrawal-invoice checks, which do not use the bridge seal.
		sealError = sealErr.Error()
	}
	contractID, err := a.expectedContract(ctx, symbol, info)
	if err != nil {
		return nil, err
	}
	return &expectedInvoice{
		Symbol:      symbol,
		ScriptHex:   hex.EncodeToString(script),
		ContractID:  contractID,
		Precision:   info.GetPrecision(),
		Amount:      amount,
		SealSource:  source,
		SealError:   sealError,
		TSSAddress:  info.GetTssAddress(),
		AssetKind:   info.GetAssetKind(),
		AssetSymbol: info.GetAssetSymbol(),
	}, nil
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
		return "", fmt.Errorf("configured contractId %s does not match sidecar contract %s", configured, sidecarID)
	case configured != "":
		return configured, nil
	case sidecarID != "":
		return sidecarID, nil
	default:
		return "", fmt.Errorf("cannot determine the RGB contract id for %s (set assets.rgb20.contractId or start the sidecar)", symbol)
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
		return nil, fmt.Errorf("sidecar ParseInvoice: %w", err)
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
