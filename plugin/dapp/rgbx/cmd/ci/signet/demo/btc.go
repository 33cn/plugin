package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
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
const regtestAutoMineInterval = 3 * time.Second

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
			return nil, fmt.Errorf("读取 BTC RPC 证书失败：%w", err)
		}
		rc.Certificates = b
	} else {
		rc.DisableTLS = true
	}
	client, err := rpcclient.New(rc, nil)
	if err != nil {
		return nil, fmt.Errorf("连接 BTC RPC 失败：%w", err)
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
	return nil, fmt.Errorf("不支持的 BTC 网络 %q", name)
}

// btcFundingAddress derives the P2WPKH address of the faucet WIF. It is safe to expose: it is
// a signet test address, not a secret.
func btcFundingAddress(cfg BTCConfig) (string, error) {
	if strings.TrimSpace(cfg.FundingWIF) == "" {
		return "", fmt.Errorf("未配置 btc.fundingWif")
	}
	net, err := btcNetParams(cfg.Network)
	if err != nil {
		return "", err
	}
	wif, err := btcutil.DecodeWIF(strings.TrimSpace(cfg.FundingWIF))
	if err != nil {
		return "", fmt.Errorf("解码水龙头 WIF 失败：%w", err)
	}
	if !wif.IsForNet(net) {
		return "", fmt.Errorf("水龙头 WIF 属于其他网络")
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
		return nil, fmt.Errorf("BTC RPC 未配置")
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

// btcFaucetSource is one address form derived from the faucet WIF. Legacy selects P2PKH
// ScriptSig signing; otherwise inputs are signed as P2WPKH witness.
type btcFaucetSource struct {
	Addr   string
	Script []byte
	Legacy bool
}

// faucetSources derives both P2WPKH and P2PKH addresses for the faucet WIF, in preference
// order: P2WPKH first, then P2PKH (btcd --miningaddr coinbase outputs pay the P2PKH address).
func faucetSources(wif *btcutil.WIF, net *chaincfg.Params) ([]btcFaucetSource, error) {
	pub := wif.PrivKey.PubKey().SerializeCompressed()
	hash := btcutil.Hash160(pub)
	wAddr, err := btcutil.NewAddressWitnessPubKeyHash(hash, net)
	if err != nil {
		return nil, err
	}
	wScript, err := txscript.PayToAddrScript(wAddr)
	if err != nil {
		return nil, err
	}
	lAddr, err := btcutil.NewAddressPubKeyHash(hash, net)
	if err != nil {
		return nil, err
	}
	lScript, err := txscript.PayToAddrScript(lAddr)
	if err != nil {
		return nil, err
	}
	return []btcFaucetSource{
		{Addr: wAddr.EncodeAddress(), Script: wScript, Legacy: false},
		{Addr: lAddr.EncodeAddress(), Script: lScript, Legacy: true},
	}, nil
}

func p2wpkhOf(wif *btcutil.WIF, net *chaincfg.Params) (btcutil.Address, []byte, error) {
	addr, err := btcutil.NewAddressWitnessPubKeyHash(btcutil.Hash160(wif.PrivKey.PubKey().SerializeCompressed()), net)
	if err != nil {
		return nil, nil, err
	}
	script, err := txscript.PayToAddrScript(addr)
	return addr, script, err
}

// pickFaucetUTXOs selects the largest UTXOs from a single source until they cover need.
func pickFaucetUTXOs(utxos []btcUTXO, need int64) ([]btcUTXO, int64) {
	sorted := append([]btcUTXO(nil), utxos...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Amount > sorted[j].Amount })
	var picked []btcUTXO
	var total int64
	for _, u := range sorted {
		if total >= need {
			break
		}
		picked = append(picked, u)
		total += u.Amount
	}
	return picked, total
}

// chooseFaucetSource tries sources in preference order and picks UTXOs from the first one that
// has enough confirmed value for amount+fee. RPC errors on one source are treated as that
// source having no spendable UTXOs so the other source type is still tried.
func chooseFaucetSource(sources []btcFaucetSource, need int64,
	fetch func(addr string) ([]btcUTXO, error)) (btcFaucetSource, []btcUTXO, int64, error) {
	var details []string
	for _, src := range sources {
		utxos, err := fetch(src.Addr)
		if err != nil {
			details = append(details, fmt.Sprintf("%s 查询失败：%v", src.Addr, err))
			continue
		}
		picked, total := pickFaucetUTXOs(utxos, need)
		if total >= need {
			return src, picked, total, nil
		}
		details = append(details, fmt.Sprintf("%s 只有 %d 聪", src.Addr, total))
	}
	return btcFaucetSource{}, nil, 0,
		fmt.Errorf("水龙头（faucet）没有足够 UTXO：%s（需要 %d 聪 / sats）", strings.Join(details, "；"), need)
}

// buildFaucetTx creates and signs a faucet payout transaction from one source type.
func buildFaucetTx(src btcFaucetSource, picked []btcUTXO, dstScript []byte, sats, feeSats int64,
	privKey *btcec.PrivateKey) (*wire.MsgTx, error) {
	need := sats + feeSats
	var total int64
	tx := wire.NewMsgTx(wire.TxVersion)
	for _, u := range picked {
		total += u.Amount
		tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&u.TxID, u.Vout), nil, nil))
	}
	if total < need {
		return nil, fmt.Errorf("水龙头（faucet）%s UTXO 合计 %d 聪，不足 %d 聪", src.Addr, total, need)
	}
	tx.AddTxOut(wire.NewTxOut(sats, dstScript))
	if change := total - need; change > 546 {
		tx.AddTxOut(wire.NewTxOut(change, src.Script))
	}

	prevOuts := make(map[wire.OutPoint]*wire.TxOut, len(picked))
	for _, u := range picked {
		prevOuts[wire.OutPoint{Hash: u.TxID, Index: u.Vout}] = wire.NewTxOut(u.Amount, u.PkScript)
	}
	prevFetcher := txscript.NewMultiPrevOutFetcher(prevOuts)
	sigHashes := txscript.NewTxSigHashes(tx, prevFetcher)
	for i, u := range picked {
		if src.Legacy {
			sig, err := txscript.SignatureScript(tx, i, u.PkScript, txscript.SigHashAll, privKey, true)
			if err != nil {
				return nil, fmt.Errorf("签名 P2PKH 输入 %d 失败：%w", i, err)
			}
			tx.TxIn[i].SignatureScript = sig
			continue
		}
		witness, err := txscript.WitnessSignature(tx, sigHashes, i, u.Amount, u.PkScript, txscript.SigHashAll, privKey, true)
		if err != nil {
			return nil, fmt.Errorf("签名 P2WPKH 输入 %d 失败：%w", i, err)
		}
		tx.TxIn[i].Witness = witness
	}
	return tx, nil
}

// isAlreadyBroadcastError reports whether broadcast failed only because the exact transaction
// is already known (mempool or chain), e.g. btcd -26 txn-already-in-mempool / "already have
// transaction". Callers treat this as success with the locally computed txid.
func isAlreadyBroadcastError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"-26", "-27", "txn-already-known", "txn-already-in-mempool",
		"already have transaction", "already in mempool", "already in block chain",
		"already known",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func (b *btcNode) isRegtest() bool {
	return b.net != nil && b.net.Name == chaincfg.RegressionNetParams.Name
}

// generateBlocks calls the BTC RPC `generate` method to mine n blocks (regtest/auto-mine helper).
func (b *btcNode) generateBlocks(n int) error {
	if b.c == nil {
		return fmt.Errorf("BTC RPC 未配置")
	}
	if n <= 0 {
		n = 1
	}
	raw, err := b.c.RawRequest("generate", []json.RawMessage{btcMustJSON(n)})
	if err != nil {
		return fmt.Errorf("generate %d blocks: %w", n, err)
	}
	var hashes []string
	if err := json.Unmarshal(raw, &hashes); err != nil {
		return fmt.Errorf("decode generate result: %w", err)
	}
	if len(hashes) == 0 {
		return fmt.Errorf("generate returned no block hashes")
	}
	return nil
}

// mineRegtestBlocks mines blocks only when the configured network is regtest; signet/mainnet
// never auto-mine. Mining errors are logged and do not hide an already-broadcast transaction.
func (b *btcNode) mineRegtestBlocks(n int) {
	if b == nil || !b.isRegtest() || b.c == nil {
		return
	}
	if err := b.generateBlocks(n); err != nil {
		log.Printf("demo: regtest 自动挖矿失败：%v", err)
	}
}

// startRegtestMiner mines initialBlocks synchronously, then one block every interval until the
// returned stop function is called or ctx is done. It is a no-op on non-regtest networks.
func (a *app) startRegtestMiner(ctx context.Context, interval time.Duration, initialBlocks int) func() {
	if a.btc == nil || !a.btc.isRegtest() || a.btc.c == nil {
		return func() {}
	}
	if initialBlocks > 0 {
		a.btc.mineRegtestBlocks(initialBlocks)
	}
	minerCtx, cancel := context.WithCancel(ctx)
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-minerCtx.Done():
				return
			case <-ticker.C:
				a.btc.mineRegtestBlocks(1)
			}
		}
	}()
	return cancel
}

// sendFromFaucet pays `sats` to `to` from the configured faucet WIF and returns the txid. It
// supports both the P2WPKH and P2PKH addresses of the WIF, preferring P2WPKH when both have
// enough UTXOs (btcd --miningaddr coinbase outputs may only exist on the P2PKH address).
func (b *btcNode) sendFromFaucet(to string, sats, feeSats int64) (string, error) {
	if b.c == nil {
		return "", fmt.Errorf("BTC RPC 未配置")
	}
	if sats <= 0 {
		return "", fmt.Errorf("充值金额必须为正数")
	}
	if feeSats <= 0 {
		feeSats = 1000
	}
	wif, err := btcutil.DecodeWIF(strings.TrimSpace(b.cfg.FundingWIF))
	if err != nil {
		return "", fmt.Errorf("解码水龙头 WIF 失败：%w", err)
	}
	if !wif.IsForNet(b.net) {
		return "", fmt.Errorf("水龙头 WIF 属于其他网络")
	}
	sources, err := faucetSources(wif, b.net)
	if err != nil {
		return "", err
	}
	dstAddr, err := btcutil.DecodeAddress(to, b.net)
	if err != nil {
		return "", fmt.Errorf("解码充值地址失败 %q：%w", to, err)
	}
	dstScript, err := txscript.PayToAddrScript(dstAddr)
	if err != nil {
		return "", err
	}
	need := sats + feeSats
	src, picked, _, err := chooseFaucetSource(sources, need, b.unspent)
	if err != nil {
		return "", err
	}
	tx, err := buildFaucetTx(src, picked, dstScript, sats, feeSats, wif.PrivKey)
	if err != nil {
		return "", err
	}
	hash, err := b.c.SendRawTransaction(tx, false)
	if err != nil {
		if !isAlreadyBroadcastError(err) {
			return "", fmt.Errorf("广播充值交易失败：%w", err)
		}
		// Already in mempool / chain from an earlier attempt: treat as success and use the
		// locally computed txid, then still mine on regtest so it confirms.
		localHash := tx.TxHash()
		hash = &localHash
	}
	if b.isRegtest() {
		b.mineRegtestBlocks(2)
	}
	return hash.String(), nil
}

// broadcastPSBT extracts and broadcasts a fully signed PSBT (hex).
func (b *btcNode) broadcastPSBT(psbtHex string) (string, error) {
	if b.c == nil {
		return "", fmt.Errorf("BTC RPC 未配置")
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(psbtHex), "0x"))
	if err != nil {
		return "", fmt.Errorf("解码 PSBT 失败：%w", err)
	}
	packet, err := psbt.NewFromRawBytes(bytes.NewReader(raw), false)
	if err != nil {
		return "", fmt.Errorf("解析 PSBT 失败：%w", err)
	}
	tx, err := psbt.Extract(packet)
	if err != nil {
		return "", fmt.Errorf("提取 PSBT 失败（是否尚未完整签名？）：%w", err)
	}
	hash, err := b.c.SendRawTransaction(tx, false)
	if err != nil {
		if isAlreadyBroadcastError(err) {
			return tx.TxHash().String(), nil
		}
		return "", fmt.Errorf("sendrawtransaction 失败：%w", err)
	}
	return hash.String(), nil
}

func (b *btcNode) height() (int64, error) {
	if b.c == nil {
		return 0, fmt.Errorf("BTC RPC 未配置")
	}
	return b.c.GetBlockCount()
}
