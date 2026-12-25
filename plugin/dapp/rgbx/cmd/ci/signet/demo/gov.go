package main

import (
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

func (a *app) handleGovOverview(w http.ResponseWriter, r *http.Request) {
	asset := strings.TrimSpace(r.URL.Query().Get("asset"))
	if asset == "" {
		asset = a.cfg.Assets.RGB20.SourceSymbol
	}
	out := map[string]any{"assetSymbol": asset}

	effectiveGlobal, errGlobal := a.chain.effectiveBridgeConfig("")
	effectiveAsset, errAsset := a.chain.effectiveBridgeConfig(asset)
	rawGlobal, errRawGlobal := a.chain.bridgeConfigRaw("")
	rawAsset, errRawAsset := a.chain.bridgeConfigRaw(asset)

	out["effectiveGlobal"] = queryOrError(effectiveGlobal, errGlobal)
	out["effectiveAsset"] = queryOrError(effectiveAsset, errAsset)
	out["rawGlobal"] = queryOrError(rawGlobal, errRawGlobal)
	out["rawAsset"] = queryOrError(rawAsset, errRawAsset)

	var pending []map[string]any
	if effectiveGlobal != nil && effectiveGlobal.GetPendingActivationHeight() > 0 {
		pending = append(pending, map[string]any{
			"scope": "global", "pendingActivationHeight": effectiveGlobal.GetPendingActivationHeight(),
		})
	}
	if effectiveAsset != nil && effectiveAsset.GetPendingActivationHeight() > 0 {
		pending = append(pending, map[string]any{
			"scope": asset, "pendingActivationHeight": effectiveAsset.GetPendingActivationHeight(),
		})
	}
	out["pending"] = pending
	out["note"] = "链上没有任何查询能枚举待生效的 BridgeConfigApply 记录；本面板显示限时（timelocked）的生效高度，以及你在下方提交的申请交易"

	cross := map[string]any{}
	if info, err := a.chain.crossChainInfo(a.cfg.Assets.BTC.SourceSymbol); err != nil {
		cross["btc"] = map[string]any{"error": err.Error()}
	} else {
		cross["btc"] = a.sealInfoWithGenerations(a.cfg.Assets.BTC.SourceSymbol, info)
	}
	if info, err := a.chain.crossChainInfo(a.cfg.Assets.RGB20.SourceSymbol); err != nil {
		cross["rgb20"] = map[string]any{"error": err.Error()}
	} else {
		cross["rgb20"] = a.sealInfoWithGenerations(a.cfg.Assets.RGB20.SourceSymbol, info)
	}
	out["crossChain"] = cross
	writeJSON(w, http.StatusOK, out)
}

func queryOrError(v any, err error) any {
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	return v
}

func sealInfo(info *rtypes.CrossChainInfo) map[string]any {
	return map[string]any{
		"assetSymbol":      info.GetAssetSymbol(),
		"wrappedSymbol":    info.GetWrappedSymbol(),
		"tssAddress":       info.GetTssAddress(),
		"pubkeyHex":        hex.EncodeToString(info.GetPubkey()),
		"pkScriptHex":      hex.EncodeToString(info.GetPkScript()),
		"assetKind":        info.GetAssetKind(),
		"precision":        info.GetPrecision(),
		"generation":       info.GetGeneration(),
		"activationHeight": info.GetActivationHeight(),
	}
}

// sealInfoWithGenerations augments sealInfo with the full generation list (current generation
// first) so the Governance tab can show pending/retired history after a rotation.
func (a *app) sealInfoWithGenerations(symbol string, info *rtypes.CrossChainInfo) map[string]any {
	out := sealInfo(info)
	if gens, err := a.chain.crossChainGenerations(symbol); err == nil {
		items := make([]map[string]any, 0, len(gens.GetItems()))
		for _, gen := range gens.GetItems() {
			items = append(items, map[string]any{
				"generation":       gen.GetGeneration(),
				"tssAddress":       gen.GetTssAddress(),
				"pubkeyHex":        hex.EncodeToString(gen.GetPubkey()),
				"pkScriptHex":      hex.EncodeToString(gen.GetPkScript()),
				"activationHeight": gen.GetActivationHeight(),
				"retireHeight":     gen.GetRetireHeight(),
				"status":           gen.GetStatus(),
			})
		}
		out["currentGeneration"] = gens.GetCurrentGeneration()
		out["currentHeight"] = gens.GetCurrentHeight()
		out["generations"] = items
	}
	return out
}

func (a *app) handleGovSeal(w http.ResponseWriter, r *http.Request) {
	symbol := strings.TrimSpace(r.URL.Query().Get("symbol"))
	if symbol == "" {
		symbol = a.cfg.Assets.BTC.SourceSymbol
	}
	userID := strings.TrimSpace(r.URL.Query().Get("user"))
	info, err := a.chain.crossChainInfo(symbol)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	out := a.sealInfoWithGenerations(symbol, info)
	if userID != "" {
		params, err := btcNetParams(a.cfg.BTC.Network)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		addr, err := rtypes.DeriveDepositAddress(userID, info.GetPubkey(), params)
		if err != nil {
			out["derivationError"] = err.Error()
		} else {
			pkScript, err := rtypes.DeriveDepositPkScript(userID, info.GetPubkey())
			if err != nil {
				out["derivationError"] = err.Error()
			} else {
				witness, err := rtypes.DeriveDepositWitnessScript(userID, info.GetPubkey())
				if err != nil {
					out["derivationError"] = err.Error()
				} else {
					derived := map[string]any{
						"userID":        userID,
						"address":       addr,
						"pkScript":      hex.EncodeToString(pkScript),
						"witnessScript": hex.EncodeToString(witness),
						"spec":          rtypes.P2WSHDepositSpecV1,
					}
					if rgbPk, err := rtypes.DeriveRgbSealPkScript(userID, info.GetPubkey()); err == nil {
						derived["rgbSealPkScript"] = hex.EncodeToString(rgbPk)
					} else {
						derived["rgbSealError"] = err.Error()
					}
					if rgbWitness, err := rtypes.DeriveRgbSealWitnessScript(userID, info.GetPubkey()); err == nil {
						derived["rgbSealWitnessScript"] = hex.EncodeToString(rgbWitness)
					}
					if rgbAddr, err := rtypes.DeriveRgbSealAddress(userID, info.GetPubkey(), params); err == nil {
						derived["rgbSealAddress"] = rgbAddr
					}
					out["derived"] = derived
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

type govApplyRequest struct {
	User                           string   `json:"user"`
	AssetSymbol                    string   `json:"assetSymbol"`
	Fields                         []string `json:"fields"`
	LimitsEnabled                  bool     `json:"limitsEnabled"`
	PauseDeposit                   bool     `json:"pauseDeposit"`
	PauseWithdraw                  bool     `json:"pauseWithdraw"`
	MaxPerTx                       int64    `json:"maxPerTx"`
	MaxPerWindow1h                 int64    `json:"maxPerWindow1h"`
	MaxPerWindow24h                int64    `json:"maxPerWindow24h"`
	MaxMintPerWindow               int64    `json:"maxMintPerWindow"`
	LargeDepositThreshold          int64    `json:"largeDepositThreshold"`
	LargeDepositExtraConfirmations int64    `json:"largeDepositExtraConfirmations"`
	WithdrawMaxFeeRateSatPerVbyte  uint32   `json:"withdrawMaxFeeRateSatPerVbyte"`
	Rgb20WithdrawFeeLockVbytes     uint32   `json:"rgb20WithdrawFeeLockVbytes"`
	Rgb20WithdrawFee               []struct {
		Symbol      string `json:"symbol"`
		FeeMinUnits int64  `json:"feeMinUnits"`
	} `json:"rgb20WithdrawFee"`
}

func (a *app) handleGovApply(w http.ResponseWriter, r *http.Request) {
	var in govApplyRequest
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	user, err := a.cfg.user(in.User)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	apply := &rtypes.BridgeConfigApply{
		AssetSymbol:                    strings.TrimSpace(in.AssetSymbol),
		LimitsEnabled:                  in.LimitsEnabled,
		MaxPerTx:                       in.MaxPerTx,
		MaxPerWindow1H:                 in.MaxPerWindow1h,
		MaxPerWindow24H:                in.MaxPerWindow24h,
		MaxMintPerWindow:               in.MaxMintPerWindow,
		LargeDepositThreshold:          in.LargeDepositThreshold,
		LargeDepositExtraConfirmations: in.LargeDepositExtraConfirmations,
		PauseDeposit:                   in.PauseDeposit,
		PauseWithdraw:                  in.PauseWithdraw,
		WithdrawMaxFeeRateSatPerVbyte:  in.WithdrawMaxFeeRateSatPerVbyte,
		Rgb20WithdrawFeeLockVbytes:     in.Rgb20WithdrawFeeLockVbytes,
	}
	for _, f := range in.Fields {
		f = strings.TrimSpace(f)
		if f != "" {
			apply.Fields = append(apply.Fields, f)
		}
	}
	for _, fee := range in.Rgb20WithdrawFee {
		apply.Rgb20WithdrawFee = append(apply.Rgb20WithdrawFee, &rtypes.Rgb20WithdrawFee{
			Symbol:      strings.TrimSpace(fee.Symbol),
			FeeMinUnits: fee.FeeMinUnits,
		})
	}
	hash, err := a.chain.submitAction(rtypes.NameBridgeConfigApplyAction, apply, user.PrivKey)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"txHash":        hash,
		"applyConfigId": hash,
		"user":          user.ID,
		"note":          "申请交易已提交；只有自治提案（autonomy proposal）批准并且 bridge-config-approve 在链上执行后，它才会生效",
	})
}

func (a *app) handleGovApprove(w http.ResponseWriter, r *http.Request) {
	var in struct {
		User           string `json:"user"`
		ApplyConfigID  string `json:"applyConfigId"`
		AutonomyItemID string `json:"autonomyItemId"`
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
	if strings.TrimSpace(in.ApplyConfigID) == "" || strings.TrimSpace(in.AutonomyItemID) == "" {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("applyConfigId 和 autonomyItemId 为必填项"))
		return
	}
	approve := &rtypes.BridgeConfigApprove{
		ApplyConfigId:  strings.TrimSpace(in.ApplyConfigID),
		AutonomyItemId: strings.TrimSpace(in.AutonomyItemID),
	}
	hash, err := a.chain.submitAction(rtypes.NameBridgeConfigApproveAction, approve, user.PrivKey)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"txHash": hash,
		"note":   "批准交易已提交；只有自治提案已批准时，执行器才会让申请生效。请查询交易回执：被拒绝的批准是 ExecErr，不是成功",
	})
}
