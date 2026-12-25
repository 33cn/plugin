package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/33cn/chain33/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

// Chain33 is a minimal JSON-RPC client for the signet main node. It uses the node's
// CreateTransaction / SignRawTx / SendTransaction methods so the browser never sees a key and
// the demo does not have to reimplement transaction encoding.
type Chain33 struct {
	url string
	hc  *http.Client
}

func newChain33(url string) *Chain33 {
	return &Chain33{url: url, hc: &http.Client{Timeout: 15 * time.Second}}
}

type rpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

func (c *Chain33) call(method string, param any) (json.RawMessage, error) {
	reqBody, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  []any{param},
	})
	if err != nil {
		return nil, err
	}
	resp, err := c.hc.Post(c.url, "application/json", bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("chain33 %s: %w", method, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var out rpcResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("chain33 %s: decode response: %w (body: %s)", method, err, truncate(body, 300))
	}
	if len(out.Error) > 0 && string(out.Error) != "null" {
		return nil, fmt.Errorf("chain33 %s: %s", method, rpcErrorText(out.Error))
	}
	return out.Result, nil
}

func rpcErrorText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var obj struct {
		Message string `json:"message"`
		Data    string `json:"data"`
	}
	if json.Unmarshal(raw, &obj) == nil && (obj.Message != "" || obj.Data != "") {
		return strings.TrimSpace(obj.Message + " " + obj.Data)
	}
	return string(raw)
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "..."
}

// createTransaction builds an unsigned transaction for an rgbx action.
func (c *Chain33) createTransaction(actionName string, payload types.Message) (string, error) {
	payloadJSON, err := types.PBToJSON(payload)
	if err != nil {
		return "", fmt.Errorf("marshal %s payload: %w", actionName, err)
	}
	raw, err := c.call("Chain33.CreateTransaction", map[string]any{
		"execer":     rtypes.RgbxX,
		"actionName": actionName,
		"payload":    json.RawMessage(payloadJSON),
	})
	if err != nil {
		return "", err
	}
	var txHex string
	if err := json.Unmarshal(raw, &txHex); err != nil {
		return "", fmt.Errorf("decode created transaction: %w", err)
	}
	return txHex, nil
}

// signRawTx signs with the TEST private key supplied by the backend config. The key is posted
// only to the local signet node, never to the browser.
func (c *Chain33) signRawTx(txHex, privHex string) (string, error) {
	raw, err := c.call("Chain33.SignRawTx", map[string]any{
		"privkey":   strings.TrimPrefix(privHex, "0x"),
		"txHex":     txHex,
		"expire":    "120s",
		"addressID": -1,
	})
	if err != nil {
		return "", err
	}
	var signed string
	if err := json.Unmarshal(raw, &signed); err != nil {
		return "", fmt.Errorf("decode signed transaction: %w", err)
	}
	return signed, nil
}

func (c *Chain33) sendTransaction(signedHex string) (string, error) {
	raw, err := c.call("Chain33.SendTransaction", map[string]any{"data": signedHex})
	if err != nil {
		return "", err
	}
	var hash string
	if err := json.Unmarshal(raw, &hash); err != nil {
		return "", fmt.Errorf("decode transaction hash: %w", err)
	}
	return hash, nil
}

// submitAction builds, signs and sends one rgbx action. It returns the transaction hash.
func (c *Chain33) submitAction(action string, payload types.Message, privHex string) (string, error) {
	unsigned, err := c.createTransaction(action, payload)
	if err != nil {
		return "", err
	}
	signed, err := c.signRawTx(unsigned, privHex)
	if err != nil {
		return "", err
	}
	return c.sendTransaction(signed)
}

// transferCoins builds a native coin transfer (CreateRawTransaction keeps tx.To as the
// eth-format recipient), signs it with the test faucet key and broadcasts it. It returns the
// chain33 transaction hash.
func (c *Chain33) transferCoins(to string, amount int64, privHex string) (string, error) {
	raw, err := c.call("Chain33.CreateRawTransaction", map[string]any{
		"to":     to,
		"amount": amount,
		"note":   "demo BTY faucet",
		"execer": "coins",
	})
	if err != nil {
		return "", err
	}
	var txHex string
	if err := json.Unmarshal(raw, &txHex); err != nil {
		return "", fmt.Errorf("decode created coin transaction: %w", err)
	}
	signed, err := c.signRawTx(txHex, privHex)
	if err != nil {
		return "", err
	}
	return c.sendTransaction(signed)
}

// transferAsset submits a chain33 rgbx cross-chain asset transfer from the configured test
// sender key to an eth-format 0x address.
func (c *Chain33) transferAsset(symbol, to string, amount int64, privHex string) (string, error) {
	return c.submitAction(rtypes.NameTransferAction, &rtypes.TransferAsset{
		Symbol: symbol,
		Amount: amount,
		To:     to,
	}, privHex)
}

// coinBalance returns the native chain33 coin balance (minimum units) of an address.
func (c *Chain33) coinBalance(addr string) (int64, error) {
	raw, err := c.call("Chain33.GetBalance", map[string]any{"addresses": []string{addr}})
	if err != nil {
		return 0, err
	}
	var accounts []struct {
		Balance int64 `json:"balance"`
	}
	if err := json.Unmarshal(raw, &accounts); err != nil {
		return 0, fmt.Errorf("decode coin balance: %w", err)
	}
	if len(accounts) == 0 {
		return 0, nil
	}
	return accounts[0].Balance, nil
}

// query calls Chain33.Query for an rgbx query function and decodes the PB-JSON reply.
func (c *Chain33) query(funcName string, payload types.Message, out types.Message) error {
	payloadJSON, err := types.PBToJSON(payload)
	if err != nil {
		return fmt.Errorf("marshal %s query payload: %w", funcName, err)
	}
	raw, err := c.call("Chain33.Query", map[string]any{
		"execer":   rtypes.RgbxX,
		"funcName": funcName,
		"payload":  json.RawMessage(payloadJSON),
	})
	if err != nil {
		return err
	}
	if len(raw) == 0 || string(raw) == "null" {
		return fmt.Errorf("%s：空结果（empty result）", funcName)
	}
	if err := types.JSONToPB(raw, out); err != nil {
		return fmt.Errorf("decode %s reply: %w (body: %s)", funcName, err, truncate(raw, 300))
	}
	return nil
}

func (c *Chain33) crossChainInfo(symbol string) (*rtypes.CrossChainInfo, error) {
	out := &rtypes.CrossChainInfo{}
	if err := c.query("GetCrossChainInfo", &types.ReqString{Data: symbol}, out); err != nil {
		return nil, err
	}
	if out.AssetSymbol == "" {
		return nil, fmt.Errorf("资产 %s 没有跨链记录", symbol)
	}
	return out, nil
}

func (c *Chain33) crossChainGenerations(symbol string) (*rtypes.CrossChainGenerations, error) {
	out := &rtypes.CrossChainGenerations{}
	if err := c.query("GetCrossChainGenerations", &rtypes.ReqCrossChainGenerations{AssetSymbol: symbol}, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Chain33) effectiveBridgeConfig(symbol string) (*rtypes.EffectiveBridgeConfig, error) {
	out := &rtypes.EffectiveBridgeConfig{}
	if err := c.query("GetEffectiveBridgeConfig", &types.ReqString{Data: symbol}, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Chain33) depositAddress(userAddr string) (*rtypes.DepositScriptItem, error) {
	out := &rtypes.DepositScriptItem{}
	if err := c.query("GetDepositAddress", &types.ReqString{Data: userAddr}, out); err != nil {
		return nil, err
	}
	if out.Address == "" {
		return nil, types.ErrNotFound
	}
	return out, nil
}

func (c *Chain33) withdrawStatus(txHash string) (*rtypes.WithdrawStatus, error) {
	out := &rtypes.WithdrawStatus{}
	if err := c.query("GetWithdrawStatus", &types.ReqString{Data: strings.TrimPrefix(txHash, "0x")}, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Chain33) balance(addr, assetSymbol string) (int64, error) {
	raw, err := c.call("Chain33.GetBalance", map[string]any{
		"addresses":    []string{addr},
		"execer":       rtypes.RgbxX,
		"asset_exec":   rtypes.RgbxX,
		"asset_symbol": assetSymbol,
	})
	if err != nil {
		return 0, err
	}
	var accounts []struct {
		Balance int64 `json:"balance"`
	}
	if err := json.Unmarshal(raw, &accounts); err != nil {
		return 0, fmt.Errorf("decode balance: %w", err)
	}
	if len(accounts) == 0 {
		return 0, nil
	}
	return accounts[0].Balance, nil
}

func (c *Chain33) lastHeight() (int64, error) {
	raw, err := c.call("Chain33.GetLastHeader", nil)
	if err != nil {
		return 0, err
	}
	var header struct {
		Height int64 `json:"height"`
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		return 0, err
	}
	return header.Height, nil
}

// txDetail reports whether a submitted transaction has been included in a block.
func (c *Chain33) txDetail(txHash string) (map[string]any, error) {
	raw, err := c.call("Chain33.QueryTransaction", map[string]any{"hash": txHash})
	if err != nil {
		return nil, err
	}
	var out struct {
		Height     int64  `json:"height"`
		Index      int64  `json:"index"`
		Hash       string `json:"fullHash"`
		ActionName string `json:"actionName"`
		Receipt    *struct {
			Ty     int32             `json:"ty"`
			TyName string            `json:"tyName"`
			Logs   []json.RawMessage `json:"logs"`
		} `json:"receipt"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	detail := map[string]any{
		"hash":      out.Hash,
		"height":    out.Height,
		"index":     out.Index,
		"committed": out.Height > 0,
		"action":    out.ActionName,
	}
	if out.Receipt != nil {
		detail["receiptTy"] = out.Receipt.Ty
		detail["receiptTyName"] = out.Receipt.TyName
		detail["execOk"] = out.Receipt.Ty == int32(types.ExecOk)
		detail["execErr"] = out.Receipt.Ty == int32(types.ExecErr)
		detail["logs"] = out.Receipt.Logs
	}
	return detail, nil
}

// queryRaw calls Chain33.Query and returns the PB-JSON reply without decoding it.
func (c *Chain33) queryRaw(funcName string, payload types.Message) (json.RawMessage, error) {
	payloadJSON, err := types.PBToJSON(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal %s query payload: %w", funcName, err)
	}
	return c.call("Chain33.Query", map[string]any{
		"execer":   rtypes.RgbxX,
		"funcName": funcName,
		"payload":  json.RawMessage(payloadJSON),
	})
}

func (c *Chain33) bridgeConfigRaw(symbol string) (*rtypes.BridgeConfigApply, error) {
	out := &rtypes.BridgeConfigApply{}
	if err := c.query("GetBridgeConfig", &types.ReqString{Data: symbol}, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Chain33) listPendingByFrom(addr string) (*rtypes.PendingTxs, error) {
	out := &rtypes.PendingTxs{}
	if err := c.query("ListPendingTxByFrom", &types.ReqString{Data: addr}, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Chain33) listOperations(symbol string, kind int32, start int64, count int32) (*rtypes.OperationRecords, error) {
	out := &rtypes.OperationRecords{}
	if err := c.query("ListOperations", &rtypes.ReqListOperations{
		AssetSymbol: symbol,
		Kind:        kind,
		Start:       start,
		Count:       count,
	}, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Chain33) asset(symbol string) (*rtypes.RgbxAsset, error) {
	out := &rtypes.RgbxAsset{}
	if err := c.query("GetAsset", &types.ReqString{Data: symbol}, out); err != nil {
		return nil, err
	}
	return out, nil
}
