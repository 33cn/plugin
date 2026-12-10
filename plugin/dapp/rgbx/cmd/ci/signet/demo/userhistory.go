package main

import (
	"fmt"
	"net/http"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

// handleUserHistory returns the user's operations (mint/burn ledger), pending withdrawals and
// the subset of gateway audit events that can be tied to the user. All reads; no transactions.
func (a *app) handleUserHistory(w http.ResponseWriter, r *http.Request) {
	user, err := a.cfg.user(r.URL.Query().Get("user"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	out := map[string]any{
		"user":    user.ID,
		"address": user.Address,
	}

	symbols := []string{a.cfg.Assets.BTC.MappedSymbol, a.cfg.Assets.RGB20.MappedSymbol}
	var operations []*rtypes.OperationRecord
	var opErrors []string
	seenTx := map[string]bool{}
	for _, symbol := range symbols {
		for _, kind := range []int32{rtypes.OperationKindMint, rtypes.OperationKindBurn} {
			records, err := a.chain.listOperations(symbol, kind, 0, 200)
			if err != nil {
				opErrors = append(opErrors, fmt.Sprintf("%s kind=%d: %v", symbol, kind, err))
				continue
			}
			for _, rec := range records.GetRecords() {
				if rec.GetOwner() != user.Address {
					continue
				}
				operations = append(operations, rec)
				if len(rec.GetChain33TxHash()) > 0 {
					seenTx[fmt.Sprintf("%x", rec.GetChain33TxHash())] = true
				}
			}
		}
	}
	out["operations"] = operations
	if len(opErrors) > 0 {
		out["operationErrors"] = opErrors
	}

	pending, err := a.chain.listPendingByFrom(user.Address)
	if err != nil {
		out["pending"] = map[string]any{"available": false, "error": err.Error()}
	} else {
		out["pending"] = map[string]any{"available": true, "items": pending.GetPendingList()}
		for _, p := range pending.GetPendingList() {
			if len(p.GetTxHash()) > 0 {
				seenTx[fmt.Sprintf("%x", p.GetTxHash())] = true
			}
		}
	}

	events, _, ledgerErr := a.ledgerEvents(r.Context())
	if ledgerErr != nil {
		out["events"] = map[string]any{"available": false, "error": ledgerErr.Error()}
	} else {
		var mine []ledgerEvent
		for _, e := range events {
			hit := payloadString(e, "chain33_addr") == user.Address
			tx := payloadString(e, "chain33_tx_hash")
			if !hit && tx != "" {
				hit = seenTx[tx] || seenTx["0x"+tx]
			}
			if hit {
				mine = append(mine, e)
			}
		}
		out["events"] = map[string]any{
			"available": true,
			"items":     latestEvents(mine, 100),
			"total":     len(mine),
		}
	}
	writeJSON(w, http.StatusOK, out)
}
