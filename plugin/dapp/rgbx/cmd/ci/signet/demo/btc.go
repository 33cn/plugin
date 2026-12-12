package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/rpcclient"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

// btcNode is a thin wrapper over the external signet BTC node. The demo uses it to fund a
// deposit address from the test faucet WIF, broadcast signed PSBTs and read received totals.
type btcNode struct {
	cfg BTCConfig
	net *chaincfg.Params
	c   *rpcclient.Client
}

func newBTCNode(cfg BTCConfig) (*btcNode, error) {
	net, err := btcNetParams(cfg.Network)
	if err != nil {
		return nil, err
	}
	if cfg.RPCHost == "" {
		return &btcNode{cfg: cfg, net: net}, nil
	}
	rc := &rpcclient.ConnConfig{
		Host:         cfg.RPCHost,
		User:         cfg.RPCUser,
		Pass:         cfg.RPCPass,
		HTTPPostMode: true,
		DisableTLS:   false,
	}
	if cfg.RPCCert != "" {
		b, err := os.ReadFile(cfg.RPCCert)
		if err != nil {
			return nil, fmt.Errorf("read BTC RPC cert: %w", err)
		}
		rc.Certificates = b
	} else {
		rc.DisableTLS = true
	}
	client, err := rpcclient.New(rc, nil)
	if err != nil {
		return nil, fmt.Errorf("connect BTC RPC: %w", err)
	}
	return &btcNode{cfg: cfg, net: net, c: client}, nil
}

func (b *btcNode) close() {
	if b.c != nil {
		b.c.Shutdown()
	}
}

func (b *btcNode) ready() bool { return b.c != nil }

func btcNetParams(name string) (*chaincfg.Params, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "signet":
		return &chaincfg.SigNetParams, nil
	case "mainnet", "main", "bitcoin":
		return &chaincfg.MainNetParams, nil
	case "testnet", "testnet3":
		return &chaincfg.TestNet3Params, nil
	case "testnet4":
		return &chaincfg.TestNet4Params, nil
	case "regtest":
		return &chaincfg.RegressionNetParams, nil
	case "simnet":
		return &chaincfg.SimNetParams, nil
	}
	return nil, fmt.Errorf("unsupported BTC network %q", name)
}

// btcFundingAddress derives the P2WPKH address of the faucet WIF. It is safe to expose: it is
// a signet test address, not a secret.
func btcFundingAddress(cfg BTCConfig) (string, error) {
	if strings.TrimSpace(cfg.FundingWIF) == "" {
		return "", fmt.Errorf("btc.fundingWif is not configured")
	}
	net, err := btcNetParams(cfg.Network)
	if err != nil {
		return "", err
	}
	wif, err := btcutil.DecodeWIF(strings.TrimSpace(cfg.FundingWIF))
	if err != nil {
		return "", fmt.Errorf("decode funding WIF: %w", err)
	}
	if !wif.IsForNet(net) {
		return "", fmt.Errorf("funding WIF is for a different network")
	}
	addr, err := btcutil.NewAddressWitnessPubKeyHash(btcutil.Hash160(wif.PrivKey.PubKey().SerializeCompressed()), net)
	if err != nil {
		return "", err
	}
	return addr.EncodeAddress(), nil
}

type btcTxOut struct {
	Value        float64 `json:"value"`
	N            uint32  `json:"n"`
	ScriptPubKey struct {
		Hex       string   `json:"hex"`
		Address   string   `json:"address"`
		Addresses []string `json:"addresses"`
	} `json:"scriptPubKey"`
}

type btcRawTx struct {
	TxID          string     `json:"txid"`
	Confirmations int64      `json:"confirmations"`
	Vout          []btcTxOut `json:"vout"`
}

func (t *btcRawTx) pays(addr string) []btcTxOut {
	var out []btcTxOut
	for _, v := range t.Vout {
		hit := v.ScriptPubKey.Address == addr
		for _, a := range v.ScriptPubKey.Addresses {
			if a == addr {
				hit = true
			}
		}
		if hit {
			out = append(out, v)
		}
	}
	return out
}

func btcMustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func (b *btcNode) searchTxs(addr string) ([]btcRawTx, error) {
	if b.c == nil {
		return nil, fmt.Errorf("BTC RPC is not configured")
	}
	raw, err := b.c.RawRequest("searchrawtransactions", []json.RawMessage{
		btcMustJSON(addr), btcMustJSON(1), btcMustJSON(0), btcMustJSON(200), btcMustJSON(0), btcMustJSON(true),
	})
	if err != nil {
		return nil, fmt.Errorf("searchrawtransactions %s: %w", addr, err)
	}
	var txs []btcRawTx
	if err := json.Unmarshal(raw, &txs); err != nil {
		return nil, fmt.Errorf("decode searchrawtransactions: %w", err)
	}
	return txs, nil
}

type btcUTXO struct {
	TxID     chainhash.Hash
	Vout     uint32
	Amount   int64
	PkScript []byte
}

func (b *btcNode) unspent(addr string) ([]btcUTXO, error) {
	txs, err := b.searchTxs(addr)
	if err != nil {
		return nil, err
	}
	var out []btcUTXO
	for _, t := range txs {
		if t.Confirmations <= 0 {
			continue
		}
		h, err := chainhash.NewHashFromStr(t.TxID)
		if err != nil {
			continue
		}
		for _, v := range t.pays(addr) {
			raw, err := b.c.RawRequest("gettxout", []json.RawMessage{
				btcMustJSON(t.TxID), btcMustJSON(v.N), btcMustJSON(true),
			})
			if err != nil || strings.TrimSpace(string(raw)) == "null" {
				continue
			}
			script, _ := hex.DecodeString(v.ScriptPubKey.Hex)
			out = append(out, btcUTXO{TxID: *h, Vout: v.N, Amount: int64(v.Value*1e8 + 0.5), PkScript: script})
		}
	}
	return out, nil
}

func (b *btcNode) receivedTotal(addr string) (int64, error) {
	txs, err := b.searchTxs(addr)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, t := range txs {
		for _, v := range t.pays(addr) {
			total += int64(v.Value*1e8 + 0.5)
		}
	}
	return total, nil
}

// sendFromFaucet pays `sats` to `to` from the configured faucet WIF and returns the txid.
func (b *btcNode) sendFromFaucet(to string, sats, feeSats int64) (string, error) {
	if b.c == nil {
		return "", fmt.Errorf("BTC RPC is not configured")
	}
	if sats <= 0 {
		return "", fmt.Errorf("deposit amount must be positive")
	}
	if feeSats <= 0 {
		feeSats = 1000
	}
	wif, err := btcutil.DecodeWIF(strings.TrimSpace(b.cfg.FundingWIF))
	if err != nil {
		return "", fmt.Errorf("decode funding WIF: %w", err)
	}
	if !wif.IsForNet(b.net) {
		return "", fmt.Errorf("funding WIF is for a different network")
	}
	srcAddr, srcScript, err := p2wpkhOf(wif, b.net)
	if err != nil {
		return "", err
	}
	dstAddr, err := btcutil.DecodeAddress(to, b.net)
	if err != nil {
		return "", fmt.Errorf("decode deposit address %q: %w", to, err)
	}
	dstScript, err := txscript.PayToAddrScript(dstAddr)
	if err != nil {
		return "", err
	}

	utxos, err := b.unspent(srcAddr.EncodeAddress())
	if err != nil {
		return "", err
	}
	sort.Slice(utxos, func(i, j int) bool { return utxos[i].Amount > utxos[j].Amount })
	need := sats + feeSats
	var picked []btcUTXO
	var total int64
	for _, u := range utxos {
		if total >= need {
			break
		}
		picked = append(picked, u)
		total += u.Amount
	}
	if total < need {
		return "", fmt.Errorf("faucet %s has %d sats, need %d", srcAddr.EncodeAddress(), total, need)
	}

	tx := wire.NewMsgTx(wire.TxVersion)
	for _, u := range picked {
		tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&u.TxID, u.Vout), nil, nil))
	}
	tx.AddTxOut(wire.NewTxOut(sats, dstScript))
	if change := total - need; change > 546 {
		tx.AddTxOut(wire.NewTxOut(change, srcScript))
	}

	prevOuts := make(map[wire.OutPoint]*wire.TxOut, len(picked))
	for _, u := range picked {
		prevOuts[wire.OutPoint{Hash: u.TxID, Index: u.Vout}] = wire.NewTxOut(u.Amount, u.PkScript)
	}
	sigHashes := txscript.NewTxSigHashes(tx, txscript.NewMultiPrevOutFetcher(prevOuts))
	for i, u := range picked {
		witness, err := txscript.WitnessSignature(tx, sigHashes, i, u.Amount, u.PkScript, txscript.SigHashAll, wif.PrivKey, true)
		if err != nil {
			return "", fmt.Errorf("sign input %d: %w", i, err)
		}
		tx.TxIn[i].Witness = witness
	}
	hash, err := b.c.SendRawTransaction(tx, false)
	if err != nil {
		return "", fmt.Errorf("broadcast deposit: %w", err)
	}
	return hash.String(), nil
}

func p2wpkhOf(wif *btcutil.WIF, net *chaincfg.Params) (btcutil.Address, []byte, error) {
	addr, err := btcutil.NewAddressWitnessPubKeyHash(btcutil.Hash160(wif.PrivKey.PubKey().SerializeCompressed()), net)
	if err != nil {
		return nil, nil, err
	}
	script, err := txscript.PayToAddrScript(addr)
	return addr, script, err
}

// broadcastPSBT extracts and broadcasts a fully signed PSBT (hex).
func (b *btcNode) broadcastPSBT(psbtHex string) (string, error) {
	if b.c == nil {
		return "", fmt.Errorf("BTC RPC is not configured")
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(psbtHex), "0x"))
	if err != nil {
		return "", fmt.Errorf("decode PSBT: %w", err)
	}
	packet, err := psbt.NewFromRawBytes(bytes.NewReader(raw), false)
	if err != nil {
		return "", fmt.Errorf("parse PSBT: %w", err)
	}
	tx, err := psbt.Extract(packet)
	if err != nil {
		return "", fmt.Errorf("extract PSBT (not fully signed?): %w", err)
	}
	hash, err := b.c.SendRawTransaction(tx, false)
	if err != nil {
		return "", fmt.Errorf("sendrawtransaction: %w", err)
	}
	return hash.String(), nil
}

func (b *btcNode) height() (int64, error) {
	if b.c == nil {
		return 0, fmt.Errorf("BTC RPC is not configured")
	}
	return b.c.GetBlockCount()
}
