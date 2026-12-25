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
func testP2WSHDepositAddress(t testing.TB, script []byte) string {
	t.Helper()
	addr, err := btcutil.NewAddressWitnessScriptHash(script[2:], &chaincfg.RegressionNetParams)
	require.NoError(t, err)
	return addr.String()
}

func testDepositEntry(userID string) depositScriptEntry {
	return depositScriptEntry{userID: userID, pkScript: testP2WSHDepositScript(userID)}
}

// testDepositScriptKey is the per-script watermark key used by the address-index scanner.
func testDepositScriptKey(userID string) string {
	return hex.EncodeToString(testP2WSHDepositScript(userID))
}

func testDepositEntryKey(e depositScriptEntry) string {
	return hex.EncodeToString(e.pkScript)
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

func testSearchResult(t testing.TB, tx *wire.MsgTx, blockHash string) *btcjson.SearchRawTransactionsResult {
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
	// bestHash overrides the hash returned by GetBestBlockHash (used to model a same-height
	// reorg). When nil, the hash is derived from bestHeight so a tip advance changes it.
	bestHash    *chainhash.Hash
	results     map[string][]*btcjson.SearchRawTransactionsResult
	searchErr   map[string]error
	headers     map[string]*btcjson.GetBlockHeaderVerboseResult
	searchCalls int
	headerCalls int
}

func newFakeDepositAddrIndexRPC(bestHeight int64) *fakeDepositAddrIndexRPC {
	return &fakeDepositAddrIndexRPC{
		bestHeight: bestHeight,
		results:    make(map[string][]*btcjson.SearchRawTransactionsResult),
		searchErr:  make(map[string]error),
		headers:    make(map[string]*btcjson.GetBlockHeaderVerboseResult),
	}
}

func (f *fakeDepositAddrIndexRPC) GetBestBlockHash() (*chainhash.Hash, error) {
	if f.bestHash != nil {
		hash := *f.bestHash
		return &hash, nil
	}
	hash := chainhash.HashH([]byte(fmt.Sprintf("best/%d", f.bestHeight)))
	return &hash, nil
}

func (f *fakeDepositAddrIndexRPC) GetBlockCount() (int64, error) {
	return f.bestHeight, f.bestErr
}

func (f *fakeDepositAddrIndexRPC) GetBlockHeaderVerbose(hash *chainhash.Hash) (*btcjson.GetBlockHeaderVerboseResult, error) {
	f.headerCalls++
	header, ok := f.headers[hash.String()]
	if !ok {
		return nil, fmt.Errorf("no header for %s", hash)
	}
	return header, nil
}

func (f *fakeDepositAddrIndexRPC) SearchRawTransactionsVerbose(addr btcutil.Address, skip, count int,
	_ bool, _ bool, _ []string) ([]*btcjson.SearchRawTransactionsResult, error) {
	f.searchCalls++
	if err := f.searchErr[addr.String()]; err != nil {
		return nil, err
	}
	all := f.results[addr.String()]
	if skip >= len(all) {
		// Mirror btcd: an address with no (more) history is JSON-RPC error -5.
		return nil, &btcjson.RPCError{
			Code:    btcjson.ErrRPCNoTxInfo,
			Message: "No information available about address",
		}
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
		processed:     func(chainhash.Hash, string, btcutil.Amount) bool { return false },
		knownRgbTxid:  func(string) bool { return false },
		validate:      validatePendingDeposit,
		commit:        func(p *btcPendingTx) error { *commits = append(*commits, p); return nil },
		loadWatermarks: func(keys []string) map[string]int64 {
			out := make(map[string]int64, len(keys))
			for _, key := range keys {
				out[key] = watermarks[key]
			}
			return out
		},
		saveWatermarks: func(updates map[string]int64) error {
			for key, height := range updates {
				watermarks[key] = height
			}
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
	require.Equal(t, int64(5), watermarks[testDepositScriptKey(testDepositUserA)], "watermark advances to the confirmed ceiling")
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
	require.Equal(t, int64(5), watermarks[testDepositScriptKey(testDepositUserA)], "the watermark stops at the confirmed ceiling")

	// The tip advances; now height 9 has 6 confirmations.
	rpc.bestHeight = 14
	rpc.addHeader(blockHash, 9, 6)
	scanner.scanOnce(context.Background())
	require.Len(t, commits, 1)
	require.EqualValues(t, 5000, commits[0].depositAmount)
	require.Equal(t, int64(9), watermarks[testDepositScriptKey(testDepositUserA)])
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
				s.processed = func(h chainhash.Hash, _ string, _ btcutil.Amount) bool { return h == txid }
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
			require.Equal(t, int64(5), watermarks[testDepositScriptKey(testDepositUserA)],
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
	require.Zero(t, watermarks[testDepositScriptKey(testDepositUserA)], "an RPC failure must not advance that script's watermark")
	require.Equal(t, int64(5), watermarks[testDepositScriptKey(testDepositUserB)])
	require.Zero(t, watermarks[testDepositScriptKey(testDepositUserC)], "a commit failure must not advance that script's watermark")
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
	watermarks := map[string]int64{testDepositScriptKey(testDepositUserA): 15}
	scanner := newTestDepositAddrIndexScanner(rpc, []depositScriptEntry{
		{userID: testDepositUserA, pkScript: scriptA},
	}, watermarks, &commits)

	scanner.scanOnce(context.Background())

	require.Len(t, commits, 1, "only the transaction in the reorg overlap is re-examined")
	require.Equal(t, txOverlap.TxHash(), commits[0].txHash)
	require.Equal(t, int64(16), watermarks[testDepositScriptKey(testDepositUserA)])
}

// Test_depositAddrIndexScanner_multiUserDepositCommitsEachUser matches analyzeTransaction and
// the chain's (txid, depositAddress) dedupe: one tx paying several registered scripts yields one
// commit per paying user, in deterministic user order, and each is attempted only once per round.
func Test_depositAddrIndexScanner_multiUserDepositCommitsEachUser(t *testing.T) {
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
		{userID: testDepositUserB, pkScript: scriptB},
		{userID: testDepositUserA, pkScript: scriptA},
	}, watermarks, &commits)

	scanner.scanOnce(context.Background())

	require.Len(t, commits, 2, "each paying user gets its own commit")
	require.Equal(t, testDepositUserA, commits[0].chain33DepositAddress)
	require.EqualValues(t, 100, commits[0].depositAmount)
	require.Equal(t, testDepositUserB, commits[1].chain33DepositAddress)
	require.EqualValues(t, 900, commits[1].depositAmount)
	require.Equal(t, tx.TxHash(), commits[0].txHash)
	require.Equal(t, tx.TxHash(), commits[1].txHash)
}

// Test_depositAddrIndexScanner_processedPerUser checks processed is evaluated per
// (txid, userID): one already-processed user is skipped while the other user's claim still commits.
func Test_depositAddrIndexScanner_processedPerUser(t *testing.T) {
	scriptA := testP2WSHDepositScript(testDepositUserA)
	scriptB := testP2WSHDepositScript(testDepositUserB)
	tx := testDepositTx(10,
		wire.NewTxOut(100, scriptA),
		wire.NewTxOut(900, scriptB),
	)
	blockHash := testBlockHash("processed")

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
	scanner.processed = func(h chainhash.Hash, userID string, amount btcutil.Amount) bool {
		return h == tx.TxHash() && userID == testDepositUserA && amount == 100
	}

	scanner.scanOnce(context.Background())

	require.Len(t, commits, 1)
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
	require.Zero(t, watermarks[testDepositScriptKey(testDepositUserA)])
	require.Equal(t, int64(5), watermarks[testDepositScriptKey(testDepositUserB)])
}

// Test_depositAddrIndexScanner_noHistoryAdvancesWatermark checks that btcd's -5 ("no information
// about address") is treated as an empty, fully scanned range: the scanner commits nothing but
// advances the script's watermark instead of retrying forever.
func Test_depositAddrIndexScanner_noHistoryAdvancesWatermark(t *testing.T) {
	scriptA := testP2WSHDepositScript(testDepositUserA)

	rpc := newFakeDepositAddrIndexRPC(10) // ceiling = 5
	// No entry for the address: the fake answers JSON-RPC -5 for a never-used script.
	require.Empty(t, rpc.results[testP2WSHDepositAddress(t, scriptA)])

	var commits []*btcPendingTx
	watermarks := make(map[string]int64)
	scanner := newTestDepositAddrIndexScanner(rpc, []depositScriptEntry{
		{userID: testDepositUserA, pkScript: scriptA},
	}, watermarks, &commits)

	scanner.scanOnce(context.Background())

	require.Empty(t, commits)
	require.Equal(t, 1, rpc.searchCalls)
	require.Equal(t, int64(5), watermarks[testDepositScriptKey(testDepositUserA)],
		"a no-history address is a completed scan and advances the watermark")
}

// Test_depositAddrIndexScanner_tipGate checks that an unchanged tip skips the round entirely, while
// a same-height reorg (same height, different hash) still scans.
func Test_depositAddrIndexScanner_tipGate(t *testing.T) {
	newRound := func(t *testing.T) (*fakeDepositAddrIndexRPC, *depositAddrIndexScanner, map[string]int64) {
		t.Helper()
		scriptA := testP2WSHDepositScript(testDepositUserA)
		tx := testDepositTx(20, wire.NewTxOut(1000, scriptA))
		blockHash := testBlockHash("gate")
		rpc := newFakeDepositAddrIndexRPC(10)
		rpc.results[testP2WSHDepositAddress(t, scriptA)] = []*btcjson.SearchRawTransactionsResult{
			testSearchResult(t, tx, blockHash.String()),
		}
		rpc.addHeader(blockHash, 5, 6)
		watermarks := make(map[string]int64)
		var commits []*btcPendingTx
		scanner := newTestDepositAddrIndexScanner(rpc, []depositScriptEntry{
			{userID: testDepositUserA, pkScript: scriptA},
		}, watermarks, &commits)
		scanner.scanOnce(context.Background())
		require.Equal(t, 1, rpc.searchCalls)
		return rpc, scanner, watermarks
	}

	t.Run("unchanged tip is skipped", func(t *testing.T) {
		rpc, scanner, _ := newRound(t)
		scanner.scanOnce(context.Background())
		require.Equal(t, 1, rpc.searchCalls, "an unchanged best block hash must issue no searches")
	})

	t.Run("same-height reorg still scans", func(t *testing.T) {
		rpc, scanner, _ := newRound(t)
		reorged := chainhash.HashH([]byte("reorged-at-the-same-height"))
		rpc.bestHash = &reorged
		scanner.scanOnce(context.Background())
		require.Equal(t, 2, rpc.searchCalls, "a new hash at the same height must still scan")
	})
}

// Test_depositAddrIndexScanner_headerCacheAcrossRounds checks that a block hash's height is cached
// across rounds: a new tip reusing already-seen blocks does not refetch their headers.
func Test_depositAddrIndexScanner_headerCacheAcrossRounds(t *testing.T) {
	scriptA := testP2WSHDepositScript(testDepositUserA)
	tx := testDepositTx(21, wire.NewTxOut(1000, scriptA))
	blockHash := testBlockHash("cached")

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
	require.Equal(t, 1, rpc.headerCalls)
	require.Len(t, commits, 1)

	// New tip, same already-seen block: the height comes from the cross-round cache.
	rpc.bestHeight = 11
	scanner.scanOnce(context.Background())
	require.Equal(t, 2, rpc.searchCalls, "the new tip must be scanned")
	require.Equal(t, 1, rpc.headerCalls, "the cached height avoids a second getblockheader")
	require.Equal(t, int64(6), watermarks[testDepositScriptKey(testDepositUserA)])
}

// Test_depositAddrIndexScanner_batchesWatermarks checks that all watermark updates of a round are
// applied through one batch call. Production maps that call to a single walletdb.Update; the test
// fake is the observable boundary.
func Test_depositAddrIndexScanner_batchesWatermarks(t *testing.T) {
	// Three scripts must all commit successfully to observe a full batch; testDepositUserC is a
	// Bitcoin-form address that deliberately fails chain33 validation and is not usable here.
	users := []string{testDepositUserA, testDepositUserB, "1A1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa"}
	scripts := make([]depositScriptEntry, 0, len(users))
	for _, userID := range users {
		scripts = append(scripts, depositScriptEntry{userID: userID, pkScript: testP2WSHDepositScript(userID)})
	}
	blockHash := testBlockHash("batch")

	newScanner := func(t *testing.T) (*fakeDepositAddrIndexRPC, *depositAddrIndexScanner,
		map[string]int64, *int) {
		t.Helper()
		rpc := newFakeDepositAddrIndexRPC(10)
		var commits []*btcPendingTx
		watermarks := make(map[string]int64)
		scanner := newTestDepositAddrIndexScanner(rpc, scripts, watermarks, &commits)
		for i, e := range scripts {
			tx := testDepositTx(byte(30+i), wire.NewTxOut(1000, e.pkScript))
			rpc.results[testP2WSHDepositAddress(t, e.pkScript)] = []*btcjson.SearchRawTransactionsResult{
				testSearchResult(t, tx, blockHash.String()),
			}
		}
		rpc.addHeader(blockHash, 5, 6)
		batchCalls := 0
		save := scanner.saveWatermarks
		scanner.saveWatermarks = func(updates map[string]int64) error {
			batchCalls++
			return save(updates)
		}
		return rpc, scanner, watermarks, &batchCalls
	}

	t.Run("one batch per round", func(t *testing.T) {
		_, scanner, watermarks, batchCalls := newScanner(t)
		scanner.scanOnce(context.Background())
		require.Equal(t, 1, *batchCalls, "several scripts still commit through one batch call")
		for _, userID := range users {
			require.Equal(t, int64(5), watermarks[testDepositScriptKey(userID)])
		}
	})

	t.Run("failed batch advances nothing and retries", func(t *testing.T) {
		rpc, scanner, watermarks, batchCalls := newScanner(t)
		scanner.saveWatermarks = func(map[string]int64) error {
			*batchCalls++
			return errors.New("walletdb unavailable")
		}

		scanner.scanOnce(context.Background())
		require.Equal(t, 1, *batchCalls)
		for _, userID := range users {
			require.Zero(t, watermarks[testDepositScriptKey(userID)], "a failed batch must not partially apply")
		}

		// A failed round does not update the tip gate, so the unchanged tip is retried: every
		// script is searched again and the batch is retried.
		scanner.scanOnce(context.Background())
		require.Equal(t, len(users)*2, rpc.searchCalls, "each of two rounds searches each script once")
		require.Equal(t, 2, *batchCalls)
	})
}

// BenchmarkDepositAddrIndexScanRound measures one full round over N registered scripts with one
// deposit result each. The tip advances on every iteration so the gate does not skip the round.
func BenchmarkDepositAddrIndexScanRound(b *testing.B) {
	for _, n := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			blockHash := testBlockHash("bench")
			rpc := newFakeDepositAddrIndexRPC(10)
			rpc.addHeader(blockHash, 5, 6)

			scripts := make([]depositScriptEntry, 0, n)
			for i := 0; i < n; i++ {
				userID := fmt.Sprintf("bench-user-%06d", i)
				script := testP2WSHDepositScript(userID)
				scripts = append(scripts, depositScriptEntry{userID: userID, pkScript: script})
				tx := testDepositTx(byte(i), wire.NewTxOut(1000, script))
				rpc.results[testP2WSHDepositAddress(b, script)] = []*btcjson.SearchRawTransactionsResult{
					testSearchResult(b, tx, blockHash.String()),
				}
			}
			watermarks := make(map[string]int64, n)
			var commits []*btcPendingTx
			scanner := newTestDepositAddrIndexScanner(rpc, scripts, watermarks, &commits)
			// The generated user IDs are not chain33 addresses; the benchmark measures scanning,
			// not address validation, so bypass validation like the commit sink.
			scanner.validate = func(*btcPendingTx) error { return nil }
			scanner.commit = func(*btcPendingTx) error { return nil }

			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rpc.bestHeight++ // force a new best hash so the round is not gated
				scanner.scanOnce(context.Background())
			}
			b.StopTimer()
			b.ReportMetric(float64(rpc.searchCalls)/float64(b.N), "search/op")
			b.ReportMetric(float64(rpc.headerCalls)/float64(b.N), "header/op")
		})
	}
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
	require.Equal(t, defaultDepositSearchBatchSize, defaults.depositSearchBatchSize())
	require.Equal(t, defaultDepositSearchConcurrency, defaults.depositSearchConcurrency())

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

	// Batch tuning: 0 means default, the documented range is accepted, out-of-range is rejected.
	batchDefaults := config{}
	require.NoError(t, batchDefaults.validateDepositConfig())
	require.Equal(t, defaultDepositSearchBatchSize, batchDefaults.depositSearchBatchSize())
	require.Equal(t, defaultDepositSearchConcurrency, batchDefaults.depositSearchConcurrency())

	batchBounds := config{DepositSearchBatchSize: 1, DepositSearchConcurrency: 16}
	require.NoError(t, batchBounds.validateDepositConfig())
	require.Equal(t, 1, batchBounds.depositSearchBatchSize())
	require.Equal(t, 16, batchBounds.depositSearchConcurrency())

	require.Error(t, (&config{DepositSearchBatchSize: maxDepositSearchBatchSize + 1}).validateDepositConfig())
	require.Error(t, (&config{DepositSearchBatchSize: -1}).validateDepositConfig())
	require.Error(t, (&config{DepositSearchConcurrency: maxDepositSearchConcurrency + 1}).validateDepositConfig())
	require.Error(t, (&config{DepositSearchConcurrency: -1}).validateDepositConfig())
}
