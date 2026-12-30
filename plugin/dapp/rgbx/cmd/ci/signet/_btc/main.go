// Small signet-facing helper for the RGB-bridge signet environment.
//
// It is deliberately outside the product packages (directory starts with "_" so `go build ./...`
// ignores it) and only speaks btcd JSON-RPC:
//
//   - send             spend P2WPKH UTXOs of a WIF and pay one or more outputs
//   - derive-p2wpkh    address of a pubkey (e.g. the DKG TSS pubkey) on a network
//   - derive-deposit   P2WSH deposit address for (chain33 user, TSS pubkey)
//   - utxos            list unspent outputs paying an address
//
// Run it from the repository root, e.g.
//
//	go run ./plugin/dapp/rgbx/cmd/ci/signet/_btc send ...
package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"

	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/rpcclient"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

func netParams(name string) (*chaincfg.Params, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "mainnet", "main", "bitcoin":
		return &chaincfg.MainNetParams, nil
	case "testnet", "testnet3":
		return &chaincfg.TestNet3Params, nil
	case "testnet4":
		return &chaincfg.TestNet4Params, nil
	case "signet":
		return &chaincfg.SigNetParams, nil
	case "regtest":
		return &chaincfg.RegressionNetParams, nil
	case "simnet":
		return &chaincfg.SimNetParams, nil
	}
	return nil, fmt.Errorf("unsupported net %q", name)
}

type rpcOpts struct {
	host, user, pass, cert string
}

func (o *rpcOpts) add(fs *flag.FlagSet) {
	fs.StringVar(&o.host, "rpc-host", "127.0.0.1:28443", "btcd RPC host:port")
	fs.StringVar(&o.user, "rpc-user", "", "btcd RPC user")
	fs.StringVar(&o.pass, "rpc-pass", "", "btcd RPC pass")
	fs.StringVar(&o.cert, "rpc-cert", "", "btcd RPC TLS certificate (PEM)")
}

func (o *rpcOpts) client() (*rpcclient.Client, error) {
	cfg := &rpcclient.ConnConfig{
		Host:         o.host,
		User:         o.user,
		Pass:         o.pass,
		HTTPPostMode: true,
		DisableTLS:   false,
	}
	if o.cert != "" {
		b, err := os.ReadFile(o.cert)
		if err != nil {
			return nil, fmt.Errorf("read rpc cert: %w", err)
		}
		cfg.Certificates = b
	} else {
		cfg.DisableTLS = true
	}
	return rpcclient.New(cfg, nil)
}

type txOut struct {
	Value        float64 `json:"value"`
	N            uint32  `json:"n"`
	ScriptPubKey struct {
		Hex       string   `json:"hex"`
		Address   string   `json:"address"`
		Addresses []string `json:"addresses"`
	} `json:"scriptPubKey"`
}

type rawTx struct {
	TxID          string  `json:"txid"`
	Confirmations int64   `json:"confirmations"`
	BlockHash     string  `json:"blockhash"`
	Vout          []txOut `json:"vout"`
}

func (t *rawTx) pays(addr string) []txOut {
	var out []txOut
	for _, v := range t.Vout {
		hit := v.ScriptPubKey.Address == addr
		if !hit {
			for _, a := range v.ScriptPubKey.Addresses {
				if a == addr {
					hit = true
					break
				}
			}
		}
		if hit {
			out = append(out, v)
		}
	}
	return out
}

// searchTxs returns the address' transactions (confirmed only, newest first).
func searchTxs(c *rpcclient.Client, addr string) ([]rawTx, error) {
	raw, err := c.RawRequest("searchrawtransactions", []json.RawMessage{
		mustJSON(addr), mustJSON(1), mustJSON(0), mustJSON(200), mustJSON(0), mustJSON(true),
	})
	if err != nil {
		return nil, fmt.Errorf("searchrawtransactions %s: %w", addr, err)
	}
	var txs []rawTx
	if err := json.Unmarshal(raw, &txs); err != nil {
		return nil, fmt.Errorf("decode searchrawtransactions: %w", err)
	}
	return txs, nil
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

type utxo struct {
	TxID     chainhash.Hash
	Vout     uint32
	Amount   int64 // sats
	PkScript []byte
}

func (u utxo) String() string {
	return fmt.Sprintf("%s:%d:%d", u.TxID.String(), u.Vout, u.Amount)
}

func unspentFor(c *rpcclient.Client, addr string) ([]utxo, error) {
	txs, err := searchTxs(c, addr)
	if err != nil {
		return nil, err
	}
	var out []utxo
	for _, t := range txs {
		if t.Confirmations <= 0 {
			continue
		}
		h, err := chainhash.NewHashFromStr(t.TxID)
		if err != nil {
			continue
		}
		for _, v := range t.pays(addr) {
			raw, err := c.RawRequest("gettxout", []json.RawMessage{
				mustJSON(t.TxID), mustJSON(v.N), mustJSON(true),
			})
			if err != nil || strings.TrimSpace(string(raw)) == "null" {
				continue
			}
			script, _ := hex.DecodeString(v.ScriptPubKey.Hex)
			out = append(out, utxo{
				TxID:     *h,
				Vout:     v.N,
				Amount:   int64(v.Value*1e8 + 0.5),
				PkScript: script,
			})
		}
	}
	return out, nil
}

func addrP2WPKH(wif *btcutil.WIF, net *chaincfg.Params) (btcutil.Address, []byte, error) {
	addr, err := btcutil.NewAddressWitnessPubKeyHash(btcutil.Hash160(wif.PrivKey.PubKey().SerializeCompressed()), net)
	if err != nil {
		return nil, nil, err
	}
	script, err := txscript.PayToAddrScript(addr)
	return addr, script, err
}

func cmdSend(args []string) error {
	fs := flag.NewFlagSet("send", flag.ExitOnError)
	var rpc rpcOpts
	rpc.add(fs)
	netName := fs.String("net", "signet", "bitcoin network")
	wifStr := fs.String("wif", "", "funding WIF")
	fee := fs.Int64("fee-sats", 1000, "absolute fee in sats")
	outputs := fs.String("outputs", "", "comma separated addr:sats list")
	to := fs.String("to", "", "single destination address")
	amount := fs.Int64("amount-sats", 0, "single destination amount (with --to)")
	_ = fs.Parse(args)

	net, err := netParams(*netName)
	if err != nil {
		return err
	}
	c, err := rpc.client()
	if err != nil {
		return err
	}
	defer c.Shutdown()

	wif, err := btcutil.DecodeWIF(strings.TrimSpace(*wifStr))
	if err != nil {
		return fmt.Errorf("decode wif: %w", err)
	}
	if !wif.IsForNet(net) {
		return fmt.Errorf("wif is for another network than %s", *netName)
	}
	srcAddr, srcScript, err := addrP2WPKH(wif, net)
	if err != nil {
		return err
	}

	type dst struct {
		addr   btcutil.Address
		script []byte
		sats   int64
	}
	var dsts []dst
	addDst := func(a string, sats int64) error {
		if sats <= 0 {
			return fmt.Errorf("output amount must be > 0 (got %d for %s)", sats, a)
		}
		pa, err := btcutil.DecodeAddress(strings.TrimSpace(a), net)
		if err != nil {
			return fmt.Errorf("decode destination %q: %w", a, err)
		}
		sc, err := txscript.PayToAddrScript(pa)
		if err != nil {
			return err
		}
		dsts = append(dsts, dst{addr: pa, script: sc, sats: sats})
		return nil
	}
	if *outputs != "" {
		for _, item := range strings.Split(*outputs, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			parts := strings.Split(item, ":")
			if len(parts) != 2 {
				return fmt.Errorf("bad --outputs item %q (want addr:sats)", item)
			}
			var sats int64
			if _, err := fmt.Sscanf(parts[1], "%d", &sats); err != nil {
				return fmt.Errorf("bad sats in %q: %w", item, err)
			}
			if err := addDst(parts[0], sats); err != nil {
				return err
			}
		}
	} else if *to != "" {
		if err := addDst(*to, *amount); err != nil {
			return err
		}
	} else {
		return fmt.Errorf("give --to/--amount-sats or --outputs")
	}

	var need int64 = *fee
	for _, d := range dsts {
		need += d.sats
	}

	utxos, err := unspentFor(c, srcAddr.EncodeAddress())
	if err != nil {
		return err
	}
	sort.Slice(utxos, func(i, j int) bool { return utxos[i].Amount > utxos[j].Amount })
	var picked []utxo
	var total int64
	for _, u := range utxos {
		if total >= need {
			break
		}
		picked = append(picked, u)
		total += u.Amount
	}
	if total < need {
		return fmt.Errorf("insufficient funds at %s: have %d sats in %d utxo(s), need %d",
			srcAddr.EncodeAddress(), total, len(utxos), need)
	}

	tx := wire.NewMsgTx(wire.TxVersion)
	for _, u := range picked {
		tx.AddTxIn(wire.NewTxIn(wire.NewOutPoint(&u.TxID, u.Vout), nil, nil))
	}
	for _, d := range dsts {
		tx.AddTxOut(wire.NewTxOut(d.sats, d.script))
	}
	change := total - need
	if change > 546 {
		tx.AddTxOut(wire.NewTxOut(change, srcScript))
	} else if change > 0 {
		// Fold dust change into the fee instead of creating an unspendable output.
		change = 0
	}

	prevOuts := make(map[wire.OutPoint]*wire.TxOut, len(picked))
	for i, u := range picked {
		prevOuts[wire.OutPoint{Hash: u.TxID, Index: u.Vout}] = wire.NewTxOut(u.Amount, u.PkScript)
		_ = i
	}
	sigHashes := txscript.NewTxSigHashes(tx, txscript.NewMultiPrevOutFetcher(prevOuts))
	for i, u := range picked {
		witness, err := txscript.WitnessSignature(tx, sigHashes, i, u.Amount,
			u.PkScript, txscript.SigHashAll, wif.PrivKey, true)
		if err != nil {
			return fmt.Errorf("sign input %d: %w", i, err)
		}
		tx.TxIn[i].Witness = witness
	}

	outHash, err := c.SendRawTransaction(tx, false)
	if err != nil {
		return fmt.Errorf("broadcast: %w", err)
	}
	fmt.Printf("txid=%s\ninputs=%d\nin_sats=%d\nout_sats=%d\nchange_sats=%d\n",
		outHash.String(), len(picked), total, need-*fee, change)
	for _, u := range picked {
		fmt.Printf("  spent %s\n", u.String())
	}
	return nil
}

func cmdDeriveP2WPKH(args []string) error {
	fs := flag.NewFlagSet("derive-p2wpkh", flag.ExitOnError)
	netName := fs.String("net", "signet", "bitcoin network")
	pubHex := fs.String("pubkey", "", "compressed secp256k1 public key hex")
	wifStr := fs.String("wif", "", "alternatively, a WIF whose key address is derived")
	_ = fs.Parse(args)
	net, err := netParams(*netName)
	if err != nil {
		return err
	}
	var pubBytes []byte
	if *wifStr != "" {
		wif, err := btcutil.DecodeWIF(strings.TrimSpace(*wifStr))
		if err != nil {
			return fmt.Errorf("decode wif: %w", err)
		}
		pubBytes = wif.PrivKey.PubKey().SerializeCompressed()
	} else {
		pubBytes, err = hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(*pubHex), "0x"))
		if err != nil {
			return fmt.Errorf("decode pubkey: %w", err)
		}
	}
	addr, err := btcutil.NewAddressWitnessPubKeyHash(btcutil.Hash160(pubBytes), net)
	if err != nil {
		return err
	}
	fmt.Println(addr.EncodeAddress())
	return nil
}

func cmdDeriveDeposit(args []string) error {
	fs := flag.NewFlagSet("derive-deposit", flag.ExitOnError)
	netName := fs.String("net", "signet", "bitcoin network")
	user := fs.String("user", "", "chain33 user address (deposit userID)")
	pubHex := fs.String("tss-pubkey", "", "TSS compressed public key hex")
	_ = fs.Parse(args)
	net, err := netParams(*netName)
	if err != nil {
		return err
	}
	pubBytes, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(*pubHex), "0x"))
	if err != nil {
		return fmt.Errorf("decode tss pubkey: %w", err)
	}
	addr, err := rtypes.DeriveDepositAddress(strings.TrimSpace(*user), pubBytes, net)
	if err != nil {
		return err
	}
	fmt.Println(addr)
	return nil
}

func cmdBroadcastPSBT(args []string) error {
	fs := flag.NewFlagSet("broadcast-psbt", flag.ExitOnError)
	var rpc rpcOpts
	rpc.add(fs)
	psbtHex := fs.String("psbt", "", "hex-encoded signed PSBT")
	_ = fs.Parse(args)
	raw, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(*psbtHex), "0x"))
	if err != nil {
		return fmt.Errorf("decode psbt: %w", err)
	}
	packet, err := psbt.NewFromRawBytes(bytes.NewReader(raw), false)
	if err != nil {
		return fmt.Errorf("parse psbt: %w", err)
	}
	tx, err := psbt.Extract(packet)
	if err != nil {
		return fmt.Errorf("extract psbt (not fully signed?): %w", err)
	}
	c, err := rpc.client()
	if err != nil {
		return err
	}
	defer c.Shutdown()
	txid, err := c.SendRawTransaction(tx, false)
	if err != nil {
		return fmt.Errorf("sendrawtransaction: %w", err)
	}
	fmt.Println(txid.String())
	return nil
}

func cmdReceived(args []string) error {
	fs := flag.NewFlagSet("received", flag.ExitOnError)
	var rpc rpcOpts
	rpc.add(fs)
	addr := fs.String("address", "", "address")
	_ = fs.Parse(args)
	c, err := rpc.client()
	if err != nil {
		return err
	}
	defer c.Shutdown()
	txs, err := searchTxs(c, *addr)
	if err != nil {
		return err
	}
	var total int64
	fmt.Printf("address=%s txs=%d\n", *addr, len(txs))
	for _, t := range txs {
		for _, v := range t.pays(*addr) {
			sats := int64(v.Value*1e8 + 0.5)
			total += sats
			fmt.Printf("  tx=%s vout=%d sats=%d conf=%d\n", t.TxID, v.N, sats, t.Confirmations)
		}
	}
	fmt.Printf("total_received=%d\n", total)
	return nil
}

func cmdTx(args []string) error {
	fs := flag.NewFlagSet("tx", flag.ExitOnError)
	var rpc rpcOpts
	rpc.add(fs)
	txid := fs.String("txid", "", "transaction id")
	_ = fs.Parse(args)
	c, err := rpc.client()
	if err != nil {
		return err
	}
	defer c.Shutdown()
	raw, err := c.RawRequest("getrawtransaction", []json.RawMessage{mustJSON(*txid), mustJSON(1)})
	if err != nil {
		return err
	}
	fmt.Println(string(raw))
	return nil
}

func cmdUtxos(args []string) error {
	fs := flag.NewFlagSet("utxos", flag.ExitOnError)
	var rpc rpcOpts
	rpc.add(fs)
	addr := fs.String("address", "", "address")
	_ = fs.Parse(args)
	c, err := rpc.client()
	if err != nil {
		return err
	}
	defer c.Shutdown()
	us, err := unspentFor(c, *addr)
	if err != nil {
		return err
	}
	for _, u := range us {
		fmt.Println(u.String())
	}
	fmt.Printf("total=%d sats utxos=%d\n", sum(us), len(us))
	return nil
}

func sum(us []utxo) int64 {
	var t int64
	for _, u := range us {
		t += u.Amount
	}
	return t
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: btc <send|derive-p2wpkh|derive-deposit|utxos> [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "send":
		err = cmdSend(os.Args[2:])
	case "derive-p2wpkh":
		err = cmdDeriveP2WPKH(os.Args[2:])
	case "derive-deposit":
		err = cmdDeriveDeposit(os.Args[2:])
	case "utxos":
		err = cmdUtxos(os.Args[2:])
	case "received":
		err = cmdReceived(os.Args[2:])
	case "broadcast-psbt":
		err = cmdBroadcastPSBT(os.Args[2:])
	case "tx":
		err = cmdTx(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
