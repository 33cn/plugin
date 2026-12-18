package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

func testKeyOneWIF(t *testing.T, net *chaincfg.Params) *btcutil.WIF {
	t.Helper()
	keyBytes := make([]byte, 32)
	keyBytes[31] = 1
	priv, _ := btcec.PrivKeyFromBytes(keyBytes)
	wif, err := btcutil.NewWIF(priv, net, true)
	require.NoError(t, err)
	return wif
}

func TestFaucetSourcesDeriveP2WPKHAndP2PKH(t *testing.T) {
	wif := testKeyOneWIF(t, &chaincfg.RegressionNetParams)
	sources, err := faucetSources(wif, &chaincfg.RegressionNetParams)
	require.NoError(t, err)
	require.Len(t, sources, 2)
	// Key 1 on regtest: BIP173/BIP44 known addresses; btcd --miningaddr uses this P2PKH.
	require.False(t, sources[0].Legacy)
	require.Equal(t, "bcrt1qw508d6qejxtdg4y5r3zarvary0c5xw7kygt080", sources[0].Addr)
	require.True(t, sources[1].Legacy)
	require.Equal(t, "mrCDrCybB6J1vRfbwM5hemdJz73FwDBC8r", sources[1].Addr)
	require.NotEqual(t, sources[0].Script, sources[1].Script)
}

func makeUTXO(id byte, amount int64, script []byte) btcUTXO {
	var h chainhash.Hash
	h[0] = id
	return btcUTXO{TxID: h, Vout: 0, Amount: amount, PkScript: script}
}

func TestChooseFaucetSourcePrefersP2WPKHAndFallsBackToP2PKH(t *testing.T) {
	wif := testKeyOneWIF(t, &chaincfg.RegressionNetParams)
	sources, err := faucetSources(wif, &chaincfg.RegressionNetParams)
	require.NoError(t, err)
	wpkhAddr, pkhAddr := sources[0].Addr, sources[1].Addr

	t.Run("both sufficient prefers P2WPKH", func(t *testing.T) {
		fetch := func(addr string) ([]btcUTXO, error) {
			switch addr {
			case wpkhAddr:
				return []btcUTXO{makeUTXO(1, 100000, sources[0].Script)}, nil
			case pkhAddr:
				return []btcUTXO{makeUTXO(2, 200000, sources[1].Script)}, nil
			}
			return nil, errors.New("unexpected")
		}
		src, picked, total, err := chooseFaucetSource(sources, 50000, fetch)
		require.NoError(t, err)
		require.Equal(t, wpkhAddr, src.Addr)
		require.False(t, src.Legacy)
		require.Len(t, picked, 1)
		require.Equal(t, int64(100000), total)
	})

	t.Run("P2WPKH insufficient falls back to P2PKH", func(t *testing.T) {
		fetch := func(addr string) ([]btcUTXO, error) {
			switch addr {
			case wpkhAddr:
				return []btcUTXO{makeUTXO(1, 10000, sources[0].Script)}, nil
			case pkhAddr:
				return []btcUTXO{makeUTXO(2, 100000, sources[1].Script)}, nil
			}
			return nil, errors.New("unexpected")
		}
		src, picked, total, err := chooseFaucetSource(sources, 50000, fetch)
		require.NoError(t, err)
		require.Equal(t, pkhAddr, src.Addr)
		require.True(t, src.Legacy)
		require.Len(t, picked, 1)
		require.Equal(t, int64(100000), total)
	})

	t.Run("P2WPKH RPC error falls back to P2PKH", func(t *testing.T) {
		fetch := func(addr string) ([]btcUTXO, error) {
			if addr == wpkhAddr {
				return nil, errors.New("searchrawtransactions -5: no utxos")
			}
			return []btcUTXO{makeUTXO(2, 100000, sources[1].Script)}, nil
		}
		src, _, _, err := chooseFaucetSource(sources, 50000, fetch)
		require.NoError(t, err)
		require.Equal(t, pkhAddr, src.Addr)
	})

	t.Run("selects largest UTXOs until need covered", func(t *testing.T) {
		fetch := func(addr string) ([]btcUTXO, error) {
			if addr != wpkhAddr {
				return nil, errors.New("no utxos")
			}
			return []btcUTXO{
				makeUTXO(1, 60000, sources[0].Script),
				makeUTXO(2, 100000, sources[0].Script),
				makeUTXO(3, 90000, sources[0].Script),
			}, nil
		}
		src, picked, total, err := chooseFaucetSource(sources, 150000, fetch)
		require.NoError(t, err)
		require.Equal(t, wpkhAddr, src.Addr)
		require.Len(t, picked, 2)
		require.Equal(t, int64(100000), picked[0].Amount)
		require.Equal(t, int64(90000), picked[1].Amount)
		require.Equal(t, int64(190000), total)
	})

	t.Run("both insufficient reports both addresses", func(t *testing.T) {
		fetch := func(addr string) ([]btcUTXO, error) {
			if addr == wpkhAddr {
				return nil, errors.New("not found")
			}
			return []btcUTXO{makeUTXO(2, 100, sources[1].Script)}, nil
		}
		_, _, _, err := chooseFaucetSource(sources, 50000, fetch)
		require.Error(t, err)
		require.Contains(t, err.Error(), wpkhAddr)
		require.Contains(t, err.Error(), pkhAddr)
		require.Contains(t, err.Error(), "50000")
	})
}

func TestBuildFaucetTxSignsWitnessAndLegacyInputs(t *testing.T) {
	wif := testKeyOneWIF(t, &chaincfg.RegressionNetParams)
	sources, err := faucetSources(wif, &chaincfg.RegressionNetParams)
	require.NoError(t, err)

	dstKeyBytes := make([]byte, 32)
	dstKeyBytes[31] = 2
	dstPriv, _ := btcec.PrivKeyFromBytes(dstKeyBytes)
	dstAddr, err := btcutil.NewAddressWitnessPubKeyHash(btcutil.Hash160(dstPriv.PubKey().SerializeCompressed()), &chaincfg.RegressionNetParams)
	require.NoError(t, err)
	dstScript, err := txscript.PayToAddrScript(dstAddr)
	require.NoError(t, err)

	for _, src := range sources {
		name := "p2wpkh"
		if src.Legacy {
			name = "p2pkh"
		}
		t.Run(name, func(t *testing.T) {
			utxo := makeUTXO(7, 100000, src.Script)
			tx, err := buildFaucetTx(src, []btcUTXO{utxo}, dstScript, 50000, 1000, wif.PrivKey)
			require.NoError(t, err)
			require.Len(t, tx.TxIn, 1)
			require.Len(t, tx.TxOut, 2)
			require.Equal(t, int64(50000), tx.TxOut[0].Value)
			require.Equal(t, dstScript, tx.TxOut[0].PkScript)
			require.Equal(t, int64(49000), tx.TxOut[1].Value)
			require.Equal(t, src.Script, tx.TxOut[1].PkScript)

			if src.Legacy {
				require.Empty(t, tx.TxIn[0].Witness)
				require.NotEmpty(t, tx.TxIn[0].SignatureScript)
			} else {
				require.NotEmpty(t, tx.TxIn[0].Witness)
				require.Empty(t, tx.TxIn[0].SignatureScript)
			}

			prevOut := wire.OutPoint{Hash: utxo.TxID, Index: utxo.Vout}
			fetcher := txscript.NewMultiPrevOutFetcher(map[wire.OutPoint]*wire.TxOut{
				prevOut: wire.NewTxOut(utxo.Amount, src.Script),
			})
			sigHashes := txscript.NewTxSigHashes(tx, fetcher)
			engine, err := txscript.NewEngine(src.Script, tx, 0, txscript.StandardVerifyFlags,
				nil, sigHashes, utxo.Amount, fetcher)
			require.NoError(t, err)
			require.NoError(t, engine.Execute())
		})
	}

	t.Run("insufficient picked total", func(t *testing.T) {
		src := sources[0]
		_, err := buildFaucetTx(src, []btcUTXO{makeUTXO(7, 1000, src.Script)}, dstScript, 50000, 1000, wif.PrivKey)
		require.Error(t, err)
		require.True(t, strings.Contains(err.Error(), "不足"))
	})
}

func TestIsAlreadyBroadcastError(t *testing.T) {
	for _, err := range []error{
		errors.New("-26: txn-already-in-mempool"),
		errors.New("-26: already have transaction"),
		errors.New("txn-already-known"),
		errors.New("-27: transaction already in block chain"),
	} {
		require.True(t, isAlreadyBroadcastError(err), "expected already-broadcast: %v", err)
	}
	for _, err := range []error{
		nil,
		errors.New("-25: missing inputs"),
		errors.New("error sending request"),
		errors.New("insufficient fee"),
	} {
		require.False(t, isAlreadyBroadcastError(err), "unexpected already-broadcast: %v", err)
	}
}

func TestGenerateBlocksRegtestRPCAndSignetNoop(t *testing.T) {
	var (
		mu      sync.Mutex
		methods []string
		params  []json.RawMessage
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any               `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		mu.Lock()
		methods = append(methods, req.Method)
		params = append(params, req.Params...)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result": []string{"0000000000000000000000000000000000000000000000000000000000000001"},
			"error":  nil,
			"id":     req.ID,
		})
	}))
	defer srv.Close()

	node, err := newBTCNode(BTCConfig{
		Network: "regtest",
		RPCHost: strings.TrimPrefix(srv.URL, "http://"),
		RPCUser: "test",
		RPCPass: "test",
		RPCCert: "",
	})
	require.NoError(t, err)
	defer node.close()
	require.True(t, node.isRegtest())
	require.NoError(t, node.generateBlocks(2))

	mu.Lock()
	require.Equal(t, []string{"generate"}, methods)
	require.Len(t, params, 1)
	require.Equal(t, "2", string(params[0]))
	mu.Unlock()

	// startRegtestMiner mines initialBlocks synchronously and stops cleanly.
	a := &app{btc: node}
	ctx, cancel := context.WithCancel(context.Background())
	stop := a.startRegtestMiner(ctx, time.Hour, 2)
	mu.Lock()
	require.Len(t, methods, 2)
	require.Equal(t, "2", string(params[len(params)-1]))
	mu.Unlock()
	stop()
	cancel()

	// Signet node: mining is a no-op and never calls generate.
	sig := &btcNode{net: &chaincfg.SigNetParams}
	require.False(t, sig.isRegtest())
	stopSig := (&app{btc: sig}).startRegtestMiner(context.Background(), time.Millisecond, 2)
	stopSig()
	sig.mineRegtestBlocks(2)
	mu.Lock()
	require.Len(t, methods, 2)
	mu.Unlock()
}
