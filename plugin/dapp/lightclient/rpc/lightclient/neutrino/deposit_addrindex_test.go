package neutrino

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/require"
)

// Tests for the address-index deposit source (depositSource=addrindex).
// The btcd RPC is faked through depositAddrIndexRPC; no live node is needed.

const (
	testDepositUserA = "14KEKbYtKKQm4wMthSK9J4La4nAiidGozt"
	testDepositUserB = "1KSBd17H7ZK8iT37aJztFB22XGwsPTdwE4"
	testDepositUserC = "12CiL9Q4gmir5LwZ8bEXeNdVGvFCxMzHdR"
)

// testP2WSHDepositScript builds a valid v0 P2WSH pkScript (OP_0 PUSH32 <program>).
func testP2WSHDepositScript(seed string) []byte {
	program := sha256.Sum256([]byte("deposit-script/" + seed))
	script := make([]byte, 34)
	script[1] = 0x20
	copy(script[2:], program[:])
	return script
}

// testP2WSHDepositAddress is the bech32 address the scanner must query for a script.
func testP2WSHDepositAddress(t *testing.T, script []byte) string {
	t.Helper()
	addr, err := btcutil.NewAddressWitnessScriptHash(script[2:], &chaincfg.RegressionNetParams)
	require.NoError(t, err)
	return addr.String()
}

func testDepositEntry(userID string) depositScriptEntry {
	return depositScriptEntry{userID: userID, pkScript: testP2WSHDepositScript(userID)}
}

func testDepositTx(seed byte, outputs ...*wire.TxOut) *wire.MsgTx {
	tx := wire.NewMsgTx(wire.TxVersion)
	prev := wire.OutPoint{Hash: chainhash.HashH([]byte{seed}), Index: 0}
	tx.AddTxIn(wire.NewTxIn(&prev, nil, nil))
	for _, output := range outputs {
		tx.AddTxOut(output)
	}
	return tx
}

func testSearchResult(t *testing.T, tx *wire.MsgTx, blockHash string) *btcjson.SearchRawTransactionsResult {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, tx.Serialize(&buf))
	return &btcjson.SearchRawTransactionsResult{
		Txid:      tx.TxHash().String(),
		Hex:       hex.EncodeToString(buf.Bytes()),
		BlockHash: blockHash,
	}
}

func testBlockHash(seed string) chainhash.Hash {
	return chainhash.HashH([]byte("block/" + seed))
}

// fakeDepositAddrIndexRPC implements depositAddrIndexRPC for tests.
type fakeDepositAddrIndexRPC struct {
	bestHeight int64
	bestErr    error
	results    map[string][]*btcjson.SearchRawTransactionsResult
	searchErr  map[string]error
	headers    map[string]*btcjson.GetBlockHeaderVerboseResult
}

func newFakeDepositAddrIndexRPC(bestHeight int64) *fakeDepositAddrIndexRPC {
	return &fakeDepositAddrIndexRPC{
		bestHeight: bestHeight,
		results:    make(map[string][]*btcjson.SearchRawTransactionsResult),
		searchErr:  make(map[string]error),
		headers:    make(map[string]*btcjson.GetBlockHeaderVerboseResult),
	}
}

func (f *fakeDepositAddrIndexRPC) GetBlockCount() (int64, error) {
	return f.bestHeight, f.bestErr
}

func (f *fakeDepositAddrIndexRPC) GetBlockHeaderVerbose(hash *chainhash.Hash) (*btcjson.GetBlockHeaderVerboseResult, error) {
	header, ok := f.headers[hash.String()]
	if !ok {
		return nil, fmt.Errorf("no header for %s", hash)
	}
	return header, nil
}

func (f *fakeDepositAddrIndexRPC) SearchRawTransactionsVerbose(addr btcutil.Address, skip, count int,
	_ bool, _ bool, _ []string) ([]*btcjson.SearchRawTransactionsResult, error) {
	if err := f.searchErr[addr.String()]; err != nil {
		return nil, err
	}
	all := f.results[addr.String()]
	if skip >= len(all) {
		return nil, nil
	}
	end := skip + count
	if end > len(all) {
		end = len(all)
	}
	return all[skip:end], nil
}

func (f *fakeDepositAddrIndexRPC) addHeader(blockHash chainhash.Hash, height int32, confirmations int64) {
	f.headers[blockHash.String()] = &btcjson.GetBlockHeaderVerboseResult{
		Hash:          blockHash.String(),
		Height:        height,
		Confirmations: confirmations,
	}
}

func newTestDepositAddrIndexScanner(rpc depositAddrIndexRPC, scripts []depositScriptEntry,
	watermarks map[string]int64, commits *[]*btcPendingTx) *depositAddrIndexScanner {
	return &depositAddrIndexScanner{
		rpc:           rpc,
		chainParams:   &chaincfg.RegressionNetParams,
		requiredConfs: 6,
		batchSize:     2,
		scripts:       func() []depositScriptEntry { return scripts },
		processed:     func(chainhash.Hash) bool { return false },
		knownRgbTxid:  func(string) bool { return false },
		validate:      validatePendingDeposit,
		commit:        func(p *btcPendingTx) error { *commits = append(*commits, p); return nil },
		loadWatermark: func(userID string) int64 { return watermarks[userID] },
		saveWatermark: func(userID string, height int64) error {
			watermarks[userID] = height
			return nil
		},
	}
}

// Test_depositAddrIndexScanner_attributesDeposit checks ownership (script bytes, not the address
// round-trip), amount summing across outputs of the same tx, block metadata and watermark advance.
func Test_depositAddrIndexScanner_attributesDeposit(t *testing.T) {
	scriptA := testP2WSHDepositScript(testDepositUserA)
	tx := testDepositTx(1,
		wire.NewTxOut(1000, scriptA),
		wire.NewTxOut(2500, scriptA),
	)
	blockHash := testBlockHash("a")

	rpc := newFakeDepositAddrIndexRPC(10)
	rpc.results[testP2WSHDepositAddress(t, scriptA)] = []*btcjson.SearchRawTransactionsResult{
		testSearchResult(t, tx, blockHash.String()),
	}
	rpc.addHeader(blockHash, 5, 6)

	var commits []*btcPendingTx
	watermarks := make(map[string]int64)
	scanner := newTestDepositAddrIndexScanner(rpc, []depositScriptEntry{
		{userID: testDepositUserA, pkScript: scriptA},
	}, watermarks, &commits)

	scanner.scanOnce(context.Background())

	require.Len(t, commits, 1)
	require.Equal(t, testDepositUserA, commits[0].chain33DepositAddress)
	require.EqualValues(t, 3500, commits[0].depositAmount)
	require.Equal(t, int32(5), commits[0].blockHeight)
	require.Equal(t, blockHash, commits[0].blockHash)
	require.Equal(t, tx.TxHash(), commits[0].txHash)
	require.Equal(t, int64(5), watermarks[testDepositUserA], "watermark advances to the confirmed ceiling")
}

// Test_depositAddrIndexScanner_confirmationGate checks the requiredConfirmations gate: a tx with too
// few confirmations is not committed, and is picked up once the chain tip makes it eligible.
func Test_depositAddrIndexScanner_confirmationGate(t *testing.T) {
	scriptA := testP2WSHDepositScript(testDepositUserA)
	tx := testDepositTx(2, wire.NewTxOut(5000, scriptA))
	blockHash := testBlockHash("b")

	rpc := newFakeDepositAddrIndexRPC(10)
	rpc.results[testP2WSHDepositAddress(t, scriptA)] = []*btcjson.SearchRawTransactionsResult{
		testSearchResult(t, tx, blockHash.String()),
	}
	rpc.addHeader(blockHash, 9, 2) // height 9 at tip 10 = 2 confirmations < 6

	var commits []*btcPendingTx
	watermarks := make(map[string]int64)
	scanner := newTestDepositAddrIndexScanner(rpc, []depositScriptEntry{
		{userID: testDepositUserA, pkScript: scriptA},
	}, watermarks, &commits)

	scanner.scanOnce(context.Background())
	require.Empty(t, commits, "an under-confirmed deposit must not be committed")
	require.Equal(t, int64(5), watermarks[testDepositUserA], "the watermark stops at the confirmed ceiling")

	// The tip advances; now height 9 has 6 confirmations.
	rpc.bestHeight = 14
	rpc.addHeader(blockHash, 9, 6)
	scanner.scanOnce(context.Background())
	require.Len(t, commits, 1)
	require.EqualValues(t, 5000, commits[0].depositAmount)
	require.Equal(t, int64(9), watermarks[testDepositUserA])
}

// Test_depositAddrIndexScanner_skipsProcessedAndRgbTxids covers both exclusion gates.
func Test_depositAddrIndexScanner_skipsProcessedAndRgbTxids(t *testing.T) {
	for _, tc := range []struct {
		name  string
		apply func(*depositAddrIndexScanner, chainhash.Hash)
	}{
		{
			name: "already processed",
			apply: func(s *depositAddrIndexScanner, txid chainhash.Hash) {
				s.processed = func(h chainhash.Hash) bool { return h == txid }
			},
		},
		{
			name: "known rgb tx",
			apply: func(s *depositAddrIndexScanner, txid chainhash.Hash) {
				s.knownRgbTxid = func(h string) bool { return h == txid.String() }
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scriptA := testP2WSHDepositScript(testDepositUserA)
			tx := testDepositTx(3, wire.NewTxOut(7000, scriptA))
			blockHash := testBlockHash("c")

			rpc := newFakeDepositAddrIndexRPC(10)
			rpc.results[testP2WSHDepositAddress(t, scriptA)] = []*btcjson.SearchRawTransactionsResult{
				testSearchResult(t, tx, blockHash.String()),
			}
			rpc.addHeader(blockHash, 5, 6)

			var commits []*btcPendingTx
			watermarks := make(map[string]int64)
			scanner := newTestDepositAddrIndexScanner(rpc, []depositScriptEntry{
				{userID: testDepositUserA, pkScript: scriptA},
			}, watermarks, &commits)
			tc.apply(scanner, tx.TxHash())

			scanner.scanOnce(context.Background())

			require.Empty(t, commits)
			require.Equal(t, int64(5), watermarks[testDepositUserA],
				"a transaction that was deliberately skipped still counts as handled")
		})
	}
}

// Test_depositAddrIndexScanner_isolatesScriptFailures checks that one failing script (RPC or
// commit) neither stops the other scripts nor advances the failing script's watermark.
func Test_depositAddrIndexScanner_isolatesScriptFailures(t *testing.T) {
	scriptA := testP2WSHDepositScript(testDepositUserA)
	scriptB := testP2WSHDepositScript(testDepositUserB)
	scriptC := testP2WSHDepositScript(testDepositUserC)
	blockHash := testBlockHash("d")

	txB := testDepositTx(4, wire.NewTxOut(4000, scriptB))
	txC := testDepositTx(5, wire.NewTxOut(6000, scriptC))

	rpc := newFakeDepositAddrIndexRPC(10)
	rpc.searchErr[testP2WSHDepositAddress(t, scriptA)] = errors.New("rpc unavailable for A")
	rpc.results[testP2WSHDepositAddress(t, scriptB)] = []*btcjson.SearchRawTransactionsResult{
		testSearchResult(t, txB, blockHash.String()),
	}
	rpc.results[testP2WSHDepositAddress(t, scriptC)] = []*btcjson.SearchRawTransactionsResult{
		testSearchResult(t, txC, blockHash.String()),
	}
	rpc.addHeader(blockHash, 5, 6)

	var commits []*btcPendingTx
	watermarks := make(map[string]int64)
	scanner := newTestDepositAddrIndexScanner(rpc, []depositScriptEntry{
		{userID: testDepositUserA, pkScript: scriptA},
		{userID: testDepositUserB, pkScript: scriptB},
		{userID: testDepositUserC, pkScript: scriptC},
	}, watermarks, &commits)
	// B succeeds, C fails at commit.
	scanner.commit = func(p *btcPendingTx) error {
		if p.chain33DepositAddress == testDepositUserC {
			return errors.New("chain33 unavailable")
		}
		commits = append(commits, p)
		return nil
	}

	scanner.scanOnce(context.Background())

	require.Len(t, commits, 1)
	require.Equal(t, testDepositUserB, commits[0].chain33DepositAddress)
	require.Zero(t, watermarks[testDepositUserA], "an RPC failure must not advance that script's watermark")
	require.Equal(t, int64(5), watermarks[testDepositUserB])
	require.Zero(t, watermarks[testDepositUserC], "a commit failure must not advance that script's watermark")
}

// Test_depositAddrIndexScanner_watermarkOverlap checks restart semantics: scanning resumes from
// watermark - reorgDepth, the overlap is re-examined, and blocks older than the overlap are skipped.
func Test_depositAddrIndexScanner_watermarkOverlap(t *testing.T) {
	scriptA := testP2WSHDepositScript(testDepositUserA)
	oldBlock := testBlockHash("old")
	overlapBlock := testBlockHash("overlap")
	txOld := testDepositTx(6, wire.NewTxOut(1000, scriptA))
	txOverlap := testDepositTx(7, wire.NewTxOut(2000, scriptA))

	rpc := newFakeDepositAddrIndexRPC(21) // ceiling = 21 - 6 + 1 = 16, overlap starts at 16-6 = 10
	rpc.results[testP2WSHDepositAddress(t, scriptA)] = []*btcjson.SearchRawTransactionsResult{
		testSearchResult(t, txOld, oldBlock.String()),         // height 8: below the overlap
		testSearchResult(t, txOverlap, overlapBlock.String()), // height 12: inside the overlap
	}
	rpc.addHeader(oldBlock, 8, 14)
	rpc.addHeader(overlapBlock, 12, 10)

	var commits []*btcPendingTx
	watermarks := map[string]int64{testDepositUserA: 15}
	scanner := newTestDepositAddrIndexScanner(rpc, []depositScriptEntry{
		{userID: testDepositUserA, pkScript: scriptA},
	}, watermarks, &commits)

	scanner.scanOnce(context.Background())

	require.Len(t, commits, 1, "only the transaction in the reorg overlap is re-examined")
	require.Equal(t, txOverlap.TxHash(), commits[0].txHash)
	require.Equal(t, int64(16), watermarks[testDepositUserA])
}

// Test_depositAddrIndexScanner_singleDepositPerTxPicksLargest matches analyzeTransaction: one tx
// paying several registered scripts yields one claim, for the largest share.
func Test_depositAddrIndexScanner_singleDepositPerTxPicksLargest(t *testing.T) {
	scriptA := testP2WSHDepositScript(testDepositUserA)
	scriptB := testP2WSHDepositScript(testDepositUserB)
	tx := testDepositTx(8,
		wire.NewTxOut(100, scriptA),
		wire.NewTxOut(900, scriptB),
	)
	blockHash := testBlockHash("shared")

	rpc := newFakeDepositAddrIndexRPC(10)
	result := testSearchResult(t, tx, blockHash.String())
	rpc.results[testP2WSHDepositAddress(t, scriptA)] = []*btcjson.SearchRawTransactionsResult{result}
	rpc.results[testP2WSHDepositAddress(t, scriptB)] = []*btcjson.SearchRawTransactionsResult{result}
	rpc.addHeader(blockHash, 5, 6)

	var commits []*btcPendingTx
	watermarks := make(map[string]int64)
	scanner := newTestDepositAddrIndexScanner(rpc, []depositScriptEntry{
		{userID: testDepositUserA, pkScript: scriptA},
		{userID: testDepositUserB, pkScript: scriptB},
	}, watermarks, &commits)

	scanner.scanOnce(context.Background())

	require.Len(t, commits, 1, "one btc tx can only be claimed once")
	require.Equal(t, testDepositUserB, commits[0].chain33DepositAddress)
	require.EqualValues(t, 900, commits[0].depositAmount)
}

// Test_depositAddrIndexScanner_skipsInvalidRegisteredScript: a malformed registry entry is skipped
// without stopping the round and without advancing its watermark.
func Test_depositAddrIndexScanner_skipsInvalidRegisteredScript(t *testing.T) {
	scriptB := testP2WSHDepositScript(testDepositUserB)
	txB := testDepositTx(9, wire.NewTxOut(3000, scriptB))
	blockHash := testBlockHash("invalid")

	rpc := newFakeDepositAddrIndexRPC(10)
	rpc.results[testP2WSHDepositAddress(t, scriptB)] = []*btcjson.SearchRawTransactionsResult{
		testSearchResult(t, txB, blockHash.String()),
	}
	rpc.addHeader(blockHash, 5, 6)

	var commits []*btcPendingTx
	watermarks := make(map[string]int64)
	scanner := newTestDepositAddrIndexScanner(rpc, []depositScriptEntry{
		{userID: testDepositUserA, pkScript: []byte{0x00, 0x20, 0x01}}, // truncated
		{userID: testDepositUserB, pkScript: scriptB},
	}, watermarks, &commits)

	scanner.scanOnce(context.Background())

	require.Len(t, commits, 1)
	require.Equal(t, testDepositUserB, commits[0].chain33DepositAddress)
	require.Zero(t, watermarks[testDepositUserA])
	require.Equal(t, int64(5), watermarks[testDepositUserB])
}

// Test_config_depositSource verifies normalization/validation and that the default "watch" mode is
// untouched.
func Test_config_depositSource(t *testing.T) {
	// Default: watch, wallet import on, 30s default interval.
	defaults := config{}
	require.NoError(t, defaults.validateDepositConfig())
	require.Equal(t, depositSourceWatch, defaults.DepositSource)
	require.Equal(t, depositSourceWatch, defaults.depositSourceMode())
	require.True(t, defaults.walletImportsDepositScripts())
	require.Equal(t, defaultDepositPollInterval, defaults.depositPollInterval())

	// Explicit watch is accepted unchanged.
	watch := config{DepositSource: depositSourceWatch}
	require.NoError(t, watch.validateDepositConfig())
	require.True(t, watch.walletImportsDepositScripts())

	// Addrindex on the official node requires btcRPC.host.
	addrIndex := config{
		DepositSource:  depositSourceAddrIndex,
		IsOfficialNode: true,
		BtcRPC:         btcRPCConfig{Host: "127.0.0.1:18443"},
	}
	require.NoError(t, addrIndex.validateDepositConfig())
	require.Equal(t, depositSourceAddrIndex, addrIndex.depositSourceMode())
	require.False(t, addrIndex.walletImportsDepositScripts())

	noHost := config{DepositSource: depositSourceAddrIndex, IsOfficialNode: true}
	require.Error(t, noHost.validateDepositConfig())

	// A validator node does not run the discovery worker, so it needs no RPC client.
	validator := config{DepositSource: depositSourceAddrIndex}
	require.NoError(t, validator.validateDepositConfig())

	unknown := config{DepositSource: "mempool"}
	require.Error(t, unknown.validateDepositConfig())

	badInterval := config{DepositPollInterval: "30 seconds"}
	require.Error(t, badInterval.validateDepositConfig())

	nonPositive := config{DepositPollInterval: "0s"}
	require.Error(t, nonPositive.validateDepositConfig())

	oneMinute := config{DepositPollInterval: "1m"}
	require.NoError(t, oneMinute.validateDepositConfig())
	require.Equal(t, time.Minute, oneMinute.depositPollInterval())
}
