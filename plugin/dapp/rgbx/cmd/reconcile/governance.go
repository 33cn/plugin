package main

// Read-only Governance view exported from the same chain queries the demo's Governance tab
// uses (plugin/dapp/rgbx/cmd/ci/signet/demo/gov.go): the effective global + per-asset bridge
// config and the cross-chain records.
//
// Only numeric/boolean config fields and a small info metric are exported as Prometheus
// metrics. Raw per-scope records, free-form strings beyond the info labels, and the
// interactive apply/approve forms stay in the demo. Query failures are recorded here and
// omitted from the metric body; they never fail the reconcile run or change its exit code.

import (
	"context"
	"fmt"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

// GovernanceConfig is one effective bridge-config scope ("" is global).
type GovernanceConfig struct {
	Scope                   string                    `json:"scope"`
	Available               bool                      `json:"available"`
	Configured              bool                      `json:"configured"`
	Config                  *rtypes.BridgeConfigApply `json:"config,omitempty"`
	PendingActivationHeight int64                     `json:"pending_activation_height,omitempty"`
	WithdrawFeeMinUnits     int64                     `json:"withdraw_fee_min_units,omitempty"`
	Error                   string                    `json:"error,omitempty"`
}

// GovernanceCrossChain is one asset's cross-chain record.
type GovernanceCrossChain struct {
	Asset       string                        `json:"asset"`
	Available   bool                          `json:"available"`
	Info        *rtypes.CrossChainInfo        `json:"info,omitempty"`
	Generations *rtypes.CrossChainGenerations `json:"generations,omitempty"`
	Error       string                        `json:"error,omitempty"`
}

// GovernanceView is the read-only Governance tab in metric form.
type GovernanceView struct {
	Configs    []GovernanceConfig     `json:"configs"`
	CrossChain []GovernanceCrossChain `json:"cross_chain"`
}

// fetchGovernanceView reads the effective config for the global scope and each asset, plus
// the cross-chain record for each asset. It is best-effort: a failed query marks that entry
// unavailable instead of aborting.
func fetchGovernanceView(ctx context.Context, chain *chain33Client, assets assetSpecs) *GovernanceView {
	view := &GovernanceView{}
	if chain == nil {
		return view
	}

	scopes := []string{""}
	seenScope := map[string]bool{"": true}
	symbols := make([]string, 0, len(assets))
	seenSymbol := map[string]bool{}
	for _, raw := range assets {
		symbol := parseAssetSpec(raw).chainSymbol
		if symbol == "" {
			continue
		}
		if !seenScope[symbol] {
			seenScope[symbol] = true
			scopes = append(scopes, symbol)
		}
		if !seenSymbol[symbol] {
			seenSymbol[symbol] = true
			symbols = append(symbols, symbol)
		}
	}

	for _, scope := range scopes {
		entry := GovernanceConfig{Scope: scope}
		cfg, err := chain.effectiveBridgeConfig(ctx, scope)
		if err != nil {
			entry.Error = err.Error()
		} else {
			entry.Available = true
			entry.Configured = cfg.GetConfigured()
			entry.Config = cfg.GetConfig()
			entry.PendingActivationHeight = cfg.GetPendingActivationHeight()
			entry.WithdrawFeeMinUnits = cfg.GetWithdrawFeeMinUnits()
		}
		view.Configs = append(view.Configs, entry)
	}

	for _, symbol := range symbols {
		entry := GovernanceCrossChain{Asset: symbol}
		info, err := chain.crossChainInfo(ctx, symbol)
		if err != nil {
			entry.Error = err.Error()
		} else if info.GetAssetSymbol() == "" {
			// Mirror the demo: an empty record is indistinguishable from a symbol mismatch
			// and must not be rendered as a real precision/asset-kind zero.
			entry.Error = fmt.Sprintf("asset %s has no cross-chain record", symbol)
		} else {
			entry.Available = true
			entry.Info = info
			if gens, gerr := chain.crossChainGenerations(ctx, symbol); gerr == nil {
				entry.Generations = gens
			}
		}
		view.CrossChain = append(view.CrossChain, entry)
	}
	return view
}
