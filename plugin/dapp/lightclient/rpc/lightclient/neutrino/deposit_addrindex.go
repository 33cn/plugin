package neutrino

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcwallet/walletdb"
)

/*
 * Address-index deposit discovery ("depositSource=addrindex").
 *
 * The watch source imports every registered user P2WSH script into the btcwallet watch set. That
 * works, but the watch set is a single in-memory/filter structure whose cost grows with the number
 * of users, and it is capped by maxWatchedDepositScripts. The address-index source keeps the same
 * registry (userID <-> script) but asks the BTC node which transactions touch each script instead:
 * btcd's searchrawtransactions RPC over its address index. No script is imported into the wallet.
 *
 * Correctness does not depend on the RPC or on the address round-trip: ownership is decided by
 * comparing the transaction output scriptPubKey bytes against the registered P2WSH scripts, exactly
 * like btcWallet.analyzeTransaction does. Confirmation gating, RGB-tx exclusion, the (txid, depositAddress)
 * processed-state dedupe and the chain33 submission path are the same as the watch source.
 *
 * Watermarks: a per-script persisted "last fully scanned height" bounds re-processing. A restart
 * resumes from watermark - depositAddrIndexReorgDepth (6 blocks); transactions in that overlap are
 * re-examined, which is safe because getDepositState dedupes by (txid, depositAddress). The watermark only advances
 * after every eligible transaction of that script was handled successfully; a failed commit or RPC
 * leaves it in place so the transaction is retried (and, after a restart, rescanned). All updates of
 * one round are applied in a single walletdb.Update, so either the whole batch lands or none does.
 *
 * Cost controls: a round is skipped when the best block hash is unchanged since the last successful
 * round, block hashes are cached to heights across rounds, and btcd's "no history" reply (-5) is
 * treated as an empty scan rather than a failure. First-page queries go out as JSON-RPC batches
 * (one HTTP round trip per depositSearchBatchSize scripts) with bounded concurrency; continuation
 * pages for active addresses stay per-script, and all stateful handling stays serial.
 */

const (
	depositSourceWatch         = "watch"
	depositSourceAddrIndex     = "addrindex"
	defaultDepositPollInterval = 30 * time.Second

	// depositAddrIndexReorgDepth is how far back a restart rescans before the persisted watermark.
	// It covers ordinary BTC reorgs; txid dedupe makes the overlap harmless.
	depositAddrIndexReorgDepth = 6
	// depositAddrIndexSearchPageSize is the page size of one searchrawtransactions call.
	depositAddrIndexSearchPageSize = 1000
	// depositAddrIndexHeaderCacheLimit bounds the persistent blockHash -> height cache. Heights are
	// immutable per hash, so entries never go stale; the cap only bounds memory on long uptimes.
	depositAddrIndexHeaderCacheLimit = 4096
)

// depositAddrIndexWatermarkBucket persists per-script scan watermarks:
// key = pkScript hex (a user's scripts across generations are distinct keys),
// value = last fully scanned height (decimal string).
var depositAddrIndexWatermarkBucket = []byte("rgbx-deposit-addrindex-watermark")

// depositScriptWatermarkKey is the per-script watermark key (pkScript hex).
func depositScriptWatermarkKey(pkScript []byte) string {
	return hex.EncodeToString(pkScript)
}

// depositAddrIndexRPC is the subset of the btcd JSON-RPC client used by the address-index source.
// It is an interface so tests can inject a fake (see deposit_addrindex_test.go).
type depositAddrIndexRPC interface {
	SearchRawTransactionsVerbose(address btcutil.Address, skip, count int, includePrevOut, reverse bool,
		filterAddrs []string) ([]*btcjson.SearchRawTransactionsResult, error)
	GetBestBlockHash() (*chainhash.Hash, error)
	GetBlockCount() (int64, error)
	GetBlockHeaderVerbose(blockHash *chainhash.Hash) (*btcjson.GetBlockHeaderVerboseResult, error)
}

// depositAddrIndexScanner discovers deposits for a snapshot of registered scripts.
type depositAddrIndexScanner struct {
	rpc           depositAddrIndexRPC
	chainParams   *chaincfg.Params
	requiredConfs int32
	batchSize     int
	concurrency   int
	// batch is the optional JSON-RPC batch transport for first-page queries. When nil (no RPC host,
	// or construction failed) every script is queried individually, exactly like before.
	batch depositAddrIndexBatchRPC

	// scripts returns a snapshot of the registered userID -> P2WSH pkScript mappings.
	scripts func() []depositScriptEntry
	// processed reports whether a deposit claim for (txid, userID, amount) was already committed
	// to chain33. The chain dedups by the same triple, so same-user multi-generation claims with
	// different amounts stay independent.
	processed func(txid chainhash.Hash, userID string, amount btcutil.Amount) bool
	// knownRgbTxid reports whether the txid belongs to a known RGB transfer. Such transactions are
	// minted through the RGB20 path and must never be minted again as BTC deposits.
	knownRgbTxid func(txid string) bool
	// validate and commit are the same checks the wallet-notification path (depositWatcher) runs.
	validate func(*btcPendingTx) error
	commit   func(*btcPendingTx) error
	// loadWatermarks reads the last fully scanned height for every script key in one store
	// transaction. saveWatermarks applies a whole round's updates as one atomic batch (production
	// uses a single walletdb.Update).
	loadWatermarks func(scriptKeys []string) map[string]int64
	saveWatermarks func(updates map[string]int64) error

	// Cross-round state. lastBestHash is the tip of the last fully successful round; a round whose
	// hash matches it is skipped. headerHeights caches immutable blockHash -> height lookups.
	lastBestHash  *chainhash.Hash
	headerHeights map[chainhash.Hash]int32

	// Per-round state, reset by scanOnce. Keyed by (txid, depositAddress, amount, script): one BTC
	// transaction can pay several registered scripts — different users or the same user's
	// different-generation scripts — and each script claim is handled independently.
	seen map[btcPendingKey]struct{}
}

// scanOnce runs one discovery round over the current registry snapshot.
func (s *depositAddrIndexScanner) scanOnce(ctx context.Context) {
	if s == nil || s.rpc == nil || s.scripts == nil {
		return
	}
	entries := s.scripts()
	if len(entries) == 0 {
		return
	}
	// Skip the round when the tip is unchanged. Compare hashes, not heights: a same-height reorg
	// changes the hash and must still be scanned.
	bestHash, err := s.rpc.GetBestBlockHash()
	if err != nil {
		// A transient failure must not stall discovery, so scan without gating this round.
		log.Warn("depositAddrIndex get best block hash failed, scanning anyway", "err", err)
		bestHash = nil
	} else if bestHash != nil && s.lastBestHash != nil && *s.lastBestHash == *bestHash {
		return
	}
	bestHeight, err := s.rpc.GetBlockCount()
	if err != nil {
		log.Warn("depositAddrIndex get block count failed, retry next round", "err", err)
		return
	}
	// Only blocks with at least requiredConfs confirmations may produce a deposit. The same height
	// is the ceiling a watermark may advance to in this round.
	ceiling := bestHeight - int64(s.requiredConfs) + 1
	if ceiling <= 0 {
		return
	}
	owners := make(map[string]depositScriptEntry, len(entries))
	for _, e := range entries {
		owners[hex.EncodeToString(e.pkScript)] = e
	}
	s.seen = make(map[btcPendingKey]struct{}, len(entries))

	batchSize := s.batchSize
	if batchSize <= 0 {
		batchSize = defaultDepositSearchBatchSize
	}
	concurrency := s.concurrency
	if concurrency <= 0 {
		concurrency = defaultDepositSearchConcurrency
	}
	// Read every watermark through one store transaction instead of one per script.
	watermarks := s.watermarkSnapshot(entries)

	// Plan the batches and, when a batch transport is available, issue every first-page query
	// concurrently. Everything after this point is serial: decoding, handling, continuation pages
	// and watermark staging, so seen/headerHeights need no lock.
	roundStart := time.Now()
	batches := s.planBatches(entries, batchSize)
	replies := s.queryFirstPages(ctx, batches, concurrency)

	stats := depositAddrIndexRoundStats{}
	// Stage every watermark update for the round and persist them in a single batch at the end.
	// A script is only staged when its own scan completed, and a failed batch commit persists
	// nothing, so the same range is retried next round.
	pendingWatermarks := make(map[string]int64)
	roundOK := true
outer:
	for bi := range batches {
		reply := replies[bi]
		stats.httpRequests += reply.Stats.Requests
		stats.rpcCalls += reply.Stats.SubRequests
		stats.responseBytes += reply.Stats.ResponseBytes
		for _, task := range batches[bi].tasks {
			if ctx.Err() != nil {
				break outer
			}
			if task.addr == nil {
				// A structurally invalid registry entry will never succeed; it is not a retryable
				// failure and it has no RPC or watermark work.
				continue
			}
			first := &depositAddrIndexBatchItem{}
			if s.batch != nil {
				if task.item >= 0 && task.item < len(reply.Items) {
					first = &reply.Items[task.item]
					if first.batchFailure && first.fallbackAllowed {
						// The batch as a whole failed before any per-script answer existed (for
						// example the node returned HTTP 500). Retry this script on the per-script
						// path instead of leaving it undiscovered until the batch transport heals.
						first = nil
					}
				} else {
					first.Err = fmt.Errorf("batch reply missing for %s", task.entry.userID)
				}
			} else {
				// No batch transport: let scanScript issue this script's first page itself.
				first = nil
			}
			if !s.scanScript(ctx, task, owners, bestHeight, ceiling,
				watermarks[depositScriptWatermarkKey(task.entry.pkScript)], pendingWatermarks, first, &stats) {
				roundOK = false
				stats.failedScripts++
			}
		}
	}
	if len(pendingWatermarks) > 0 {
		if err := s.saveWatermarks(pendingWatermarks); err != nil {
			log.Error("depositAddrIndex persist watermarks failed, retry next round", "err", err)
			roundOK = false
		}
	}
	// Only remember the tip once the whole round succeeded, so a failed round (including a failed
	// watermark batch) is retried even when no new block arrives.
	if roundOK && bestHash != nil {
		hash := *bestHash
		s.lastBestHash = &hash
	}
	log.Info("depositAddrIndex round complete",
		"scripts", len(entries),
		"batches", len(batches),
		"rpcCalls", stats.rpcCalls,
		"httpRequests", stats.httpRequests,
		"responseBytes", stats.responseBytes,
		"failedScripts", stats.failedScripts,
		"elapsed", time.Since(roundStart).String())
}

// depositAddrIndexTask is one registered script scheduled for a round. addr is nil when the
// registry entry is not a valid v0 P2WSH script; item is its position in the batch reply.
type depositAddrIndexTask struct {
	entry depositScriptEntry
	addr  btcutil.Address
	item  int
}

// depositAddrIndexBatch groups scripts into the payload of one JSON-RPC batch.
type depositAddrIndexBatch struct {
	tasks []depositAddrIndexTask
}

// depositAddrIndexBatchReply is the first-page outcome of one batch, plus its counters.
type depositAddrIndexBatchReply struct {
	Items []depositAddrIndexBatchItem
	Stats depositAddrIndexBatchStats
}

// depositAddrIndexRoundStats aggregates the per-round observability counters.
type depositAddrIndexRoundStats struct {
	httpRequests  int
	rpcCalls      int
	responseBytes int64
	failedScripts int
}

// watermarkSnapshot loads all script watermarks in one store read.
func (s *depositAddrIndexScanner) watermarkSnapshot(entries []depositScriptEntry) map[string]int64 {
	if s.loadWatermarks == nil {
		return make(map[string]int64, len(entries))
	}
	keys := make([]string, 0, len(entries))
	for _, e := range entries {
		keys = append(keys, depositScriptWatermarkKey(e.pkScript))
	}
	return s.loadWatermarks(keys)
}

// planBatches derives each script's address up front and groups the registry snapshot into batches.
// Invalid scripts stay in their batch as markers (addr nil) so they are still counted as completed.
func (s *depositAddrIndexScanner) planBatches(entries []depositScriptEntry,
	batchSize int) []depositAddrIndexBatch {
	var batches []depositAddrIndexBatch
	for start := 0; start < len(entries); start += batchSize {
		end := start + batchSize
		if end > len(entries) {
			end = len(entries)
		}
		batch := depositAddrIndexBatch{tasks: make([]depositAddrIndexTask, 0, end-start)}
		item := 0
		for _, e := range entries[start:end] {
			task := depositAddrIndexTask{entry: e, item: -1}
			addr, err := depositPkScriptAddress(e.pkScript, s.chainParams)
			if err != nil {
				log.Warn("depositAddrIndex registered script is not a v0 P2WSH script, skip",
					"userID", e.userID, "err", err)
			} else {
				task.addr = addr
				task.item = item
				item++
			}
			batch.tasks = append(batch.tasks, task)
		}
		batches = append(batches, batch)
	}
	return batches
}

// queryFirstPages issues one batch query per batch using a worker pool of at most concurrency
// workers. Each worker writes only its own slot of replies, so the slice needs no lock; the serial
// phase reads it after all workers joined.
func (s *depositAddrIndexScanner) queryFirstPages(ctx context.Context,
	batches []depositAddrIndexBatch, concurrency int) []depositAddrIndexBatchReply {
	replies := make([]depositAddrIndexBatchReply, len(batches))
	if s.batch == nil || len(batches) == 0 {
		return replies
	}
	addrs := make([][]btcutil.Address, len(batches))
	for i, batch := range batches {
		for _, task := range batch.tasks {
			if task.addr != nil {
				addrs[i] = append(addrs[i], task.addr)
			}
		}
	}
	jobs := make(chan int, len(batches))
	for i := range batches {
		jobs <- i
	}
	close(jobs)
	workers := concurrency
	if workers > len(batches) {
		workers = len(batches)
	}
	if workers < 1 {
		workers = 1
	}
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for i := range jobs {
				if ctx.Err() != nil || len(addrs[i]) == 0 {
					continue
				}
				items, stats := s.batch.SearchRawTransactionsBatch(ctx, addrs[i])
				replies[i] = depositAddrIndexBatchReply{Items: items, Stats: stats}
			}
		}()
	}
	wg.Wait()
	return replies
}

// scanScript discovers deposits for one registered script. first carries the batch result of the
// first page when a batch transport was used; nil makes this call fetch the first page itself
// (the fallback path). It reports whether the scan completed: on true, the script's watermark
// advance is staged in pending; on false (a transient RPC or handling failure) nothing is staged
// and the same range is retried next round.
func (s *depositAddrIndexScanner) scanScript(ctx context.Context, task depositAddrIndexTask,
	owners map[string]depositScriptEntry, bestHeight, ceiling, watermark int64, pending map[string]int64,
	first *depositAddrIndexBatchItem, stats *depositAddrIndexRoundStats) bool {
	e := task.entry
	lowerBound := watermark - depositAddrIndexReorgDepth
	if lowerBound < 0 {
		lowerBound = 0
	}
	failed := false
	for skip := 0; ; skip += depositAddrIndexSearchPageSize {
		if ctx.Err() != nil {
			return false
		}
		var results []*btcjson.SearchRawTransactionsResult
		var err error
		if skip == 0 && first != nil {
			results, err = first.Results, first.Err
		} else {
			// Reverse order returns the newest transactions first, so once a whole page lies below the
			// reorg overlap the watermark bounds the RPC work as well, not only the processing.
			stats.rpcCalls++
			results, err = s.rpc.SearchRawTransactionsVerbose(task.addr, skip,
				depositAddrIndexSearchPageSize, false, true, nil)
		}
		if err != nil {
			if isNoHistoryError(err) {
				// btcd answers -5 for an address with no history at all. That is an empty, fully
				// scanned range, not a failure: the watermark may advance like a completed scan.
				break
			}
			// Do not advance the watermark: the same range is retried next round.
			log.Warn("depositAddrIndex search raw transactions failed, retry next round",
				"userID", e.userID, "skip", skip, "err", err)
			return false
		}
		pageMaxHeight := int64(-1)
		for _, result := range results {
			if ctx.Err() != nil {
				return false
			}
			if height, ok := s.resultHeight(result); ok && height > pageMaxHeight {
				pageMaxHeight = height
			}
			if err := s.handleResult(result, owners, bestHeight, ceiling, lowerBound); err != nil {
				log.Warn("depositAddrIndex handle transaction failed, retry next round",
					"userID", e.userID, "txid", result.Txid, "err", err)
				failed = true
			}
		}
		if len(results) < depositAddrIndexSearchPageSize {
			break
		}
		// Every result in this page is older than the overlap window: nothing newer follows in
		// reverse order. (Order-independent check: only stop when the whole page is old.)
		if lowerBound > 0 && pageMaxHeight >= 0 && pageMaxHeight < lowerBound {
			break
		}
	}
	if failed {
		return false
	}
	if ceiling > watermark {
		pending[depositScriptWatermarkKey(e.pkScript)] = ceiling
	}
	return true
}

// isNoHistoryError reports whether err is btcd's JSON-RPC error code -5, which
// searchrawtransactions returns ("No information available about address") for an address that has
// never appeared on chain.
func isNoHistoryError(err error) bool {
	var rpcErr *btcjson.RPCError
	return errors.As(err, &rpcErr) && rpcErr.Code == btcjson.ErrRPCNoTxInfo
}

// handleResult turns one searchrawtransactions result into deposit notifications when it pays
// registered scripts. It follows analyzeTransaction's attribution semantics: outputs paying the
// same registered script are summed into one claim, and each paying script gets its own pending
// claim. The chain dedups deposits by (btc txid, depositAddress, amount) and matches a claim's
// generation by its script, so the same user's different-generation scripts must stay separate
// (never summed into one claim). Claims are processed in sorted script order.
func (s *depositAddrIndexScanner) handleResult(result *btcjson.SearchRawTransactionsResult,
	owners map[string]depositScriptEntry, bestHeight, ceiling, lowerBound int64) error {
	if result == nil || result.Hex == "" {
		return nil
	}
	tx, err := decodeBtcTx(result.Hex)
	if err != nil {
		return fmt.Errorf("decode raw transaction: %w", err)
	}
	txid := tx.TxHash()

	// Group by script key (not userID): the same user's scripts from different generations are
	// distinct claims on chain.
	type claim struct {
		entry  depositScriptEntry
		amount btcutil.Amount
	}
	claims := make(map[string]*claim)
	for _, out := range tx.TxOut {
		key := hex.EncodeToString(out.PkScript)
		entry, ok := owners[key]
		if !ok {
			continue
		}
		c := claims[key]
		if c == nil {
			c = &claim{entry: entry}
			claims[key] = c
		}
		c.amount += btcutil.Amount(out.Value)
	}
	if len(claims) == 0 {
		return nil
	}
	scriptKeys := make([]string, 0, len(claims))
	for key := range claims {
		scriptKeys = append(scriptKeys, key)
	}
	sort.Slice(scriptKeys, func(i, j int) bool {
		a, b := claims[scriptKeys[i]], claims[scriptKeys[j]]
		if a.entry.userID != b.entry.userID {
			return a.entry.userID < b.entry.userID
		}
		return scriptKeys[i] < scriptKeys[j]
	})

	pendingKeys := make([]btcPendingKey, len(scriptKeys))
	allSeen := true
	for i, key := range scriptKeys {
		c := claims[key]
		pk := depositPendingKey(txid, c.entry.userID, c.amount, c.entry.pkScript)
		pendingKeys[i] = pk
		if _, ok := s.seen[pk]; !ok {
			allSeen = false
		}
	}
	if allSeen {
		return nil
	}
	if s.knownRgbTxid != nil && s.knownRgbTxid(txid.String()) {
		return nil
	}
	if result.BlockHash == "" {
		// Still in the mempool: not eligible, and it will be seen again once mined.
		return nil
	}
	blockHash, err := chainhash.NewHashFromStr(result.BlockHash)
	if err != nil {
		return fmt.Errorf("invalid block hash %q: %w", result.BlockHash, err)
	}
	headerHeight, err := s.blockHeight(*blockHash)
	if err != nil {
		return err
	}
	height := int64(headerHeight)
	if height > ceiling {
		// Not confirmed enough yet. It is above the watermark ceiling, so it is not skipped forever.
		return nil
	}
	if height < lowerBound {
		// Inside the already-scanned range (allowing for the reorg overlap).
		return nil
	}
	// Confirmations are derived from the round's best height rather than the cached header, so a
	// cached (immutable) height keeps working as the tip advances.
	confirmations := bestHeight - height + 1
	if int64(s.requiredConfs) > 0 && confirmations < int64(s.requiredConfs) {
		return nil
	}

	for i, key := range scriptKeys {
		c := claims[key]
		pk := pendingKeys[i]
		if _, ok := s.seen[pk]; ok {
			continue
		}
		// Mark before handling: the same tx can be returned for several registered scripts, and
		// each (txid,userID,amount,script) claim must be attempted at most once per round.
		s.seen[pk] = struct{}{}
		if s.processed != nil && s.processed(txid, c.entry.userID, c.amount) {
			continue
		}
		pending := &btcPendingTx{
			tx:                    tx,
			txHash:                txid,
			blockHash:             *blockHash,
			blockHeight:           int32(height),
			depositAmount:         c.amount,
			chain33DepositAddress: c.entry.userID,
			depositPkScript:       c.entry.pkScript,
			depositGeneration:     c.entry.generation,
			txType:                transactionTypeDeposit,
			confirmations:         int32(confirmations),
		}
		if s.validate != nil {
			if err := s.validate(pending); err != nil {
				return err
			}
		}
		if s.commit != nil {
			if err := s.commit(pending); err != nil {
				return err
			}
		}
	}
	return nil
}

// blockHeight returns a block hash's height, fetching and caching it on a miss. A block hash's
// height never changes, so entries stay valid across rounds and reorgs; only the confirmation count
// (derived from the current tip) moves.
func (s *depositAddrIndexScanner) blockHeight(hash chainhash.Hash) (int32, error) {
	if height, ok := s.headerHeights[hash]; ok {
		return height, nil
	}
	header, err := s.rpc.GetBlockHeaderVerbose(&hash)
	if err != nil {
		return 0, fmt.Errorf("get block header %s: %w", hash.String(), err)
	}
	if header == nil || header.Height <= 0 {
		return 0, fmt.Errorf("missing block header for %s", hash.String())
	}
	s.cacheBlockHeight(hash, header.Height)
	return header.Height, nil
}

// cacheBlockHeight stores a hash -> height entry, evicting an arbitrary entry when at the cap.
func (s *depositAddrIndexScanner) cacheBlockHeight(hash chainhash.Hash, height int32) {
	if s.headerHeights == nil {
		s.headerHeights = make(map[chainhash.Hash]int32)
	}
	if len(s.headerHeights) >= depositAddrIndexHeaderCacheLimit {
		for evict := range s.headerHeights {
			delete(s.headerHeights, evict)
			break
		}
	}
	s.headerHeights[hash] = height
}

// resultHeight returns the block height of a search result, if it is already mined.
func (s *depositAddrIndexScanner) resultHeight(result *btcjson.SearchRawTransactionsResult) (int64, bool) {
	if result == nil || result.BlockHash == "" {
		return 0, false
	}
	hash, err := chainhash.NewHashFromStr(result.BlockHash)
	if err != nil {
		return 0, false
	}
	height, err := s.blockHeight(*hash)
	if err != nil {
		return 0, false
	}
	return int64(height), true
}

// depositPkScriptAddress converts a registered v0 P2WSH pkScript to its bech32 P2WSH address for
// the searchrawtransactions call.
func depositPkScriptAddress(pkScript []byte, params *chaincfg.Params) (btcutil.Address, error) {
	const p2wshScriptLen = 34 // OP_0 OP_DATA_32 <32-byte program>
	if len(pkScript) != p2wshScriptLen || pkScript[0] != byte(txscript.OP_0) || pkScript[1] != 0x20 {
		return nil, fmt.Errorf("not a v0 P2WSH script (len %d)", len(pkScript))
	}
	return btcutil.NewAddressWitnessScriptHash(pkScript[2:], params)
}

// decodeBtcTx decodes the raw transaction carried by a verbose searchrawtransactions result.
func decodeBtcTx(rawHex string) (*wire.MsgTx, error) {
	raw, err := hex.DecodeString(rawHex)
	if err != nil {
		return nil, err
	}
	tx := wire.NewMsgTx(wire.TxVersion)
	if err := tx.Deserialize(bytes.NewReader(raw)); err != nil {
		return nil, err
	}
	return tx, nil
}

// registerDepositScript derives and records a user's deposit script without importing it into
// btcwallet. It is the addrindex-mode counterpart of btcWallet.ensureUserDepositScript.
//
// The wallet watch-list bound (maxWatchedDepositScripts) does not apply: nothing is imported into
// the wallet, and bounding the registry here would reintroduce the limit this source exists to
// remove.
func (n *neutrinoClient) registerDepositScript(reg depositRegistration) error {
	if n.deposits == nil {
		return fmt.Errorf("deposit script registry is not initialized")
	}
	btcEntry, rgbEntry, err := n.deriveRegistrationEntries(reg)
	if err != nil {
		return err
	}
	var adds []depositScriptEntry
	if !n.deposits.watchedScript(btcEntry.pkScript) {
		adds = append(adds, btcEntry)
	}
	if !n.deposits.watchedScript(rgbEntry.pkScript) {
		adds = append(adds, rgbEntry)
	}
	if len(adds) == 0 {
		return nil
	}
	if err := n.saveDepositScripts(adds); err != nil {
		return fmt.Errorf("persist deposit scripts: %w", err)
	}
	for _, entry := range adds {
		n.deposits.addEntry(entry)
	}
	log.Info("registerDepositScript registered", "userID", reg.userID,
		"generation", reg.generation, "registeredScripts", n.deposits.totalSize())
	return nil
}

// loadDepositAddrIndexWatermarks reads the last fully scanned height for every script key in one
// store transaction. A missing entry reads as 0 (rescan from the start). A malformed entry is
// logged and also reads as 0, so that script rescans instead of being skipped.
func (n *neutrinoClient) loadDepositAddrIndexWatermarks(scriptKeys []string) map[string]int64 {
	watermarks := make(map[string]int64, len(scriptKeys))
	if n == nil || n.neutrinoCfg.Database == nil {
		return watermarks
	}
	err := walletdb.View(n.neutrinoCfg.Database, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket(depositAddrIndexWatermarkBucket)
		if bucket == nil {
			return nil
		}
		for _, key := range scriptKeys {
			value := bucket.Get([]byte(key))
			if len(value) == 0 {
				continue
			}
			parsed, perr := strconv.ParseInt(string(value), 10, 64)
			if perr != nil {
				log.Warn("depositAddrIndex read watermark failed, rescanning from 0",
					"scriptKey", key, "err", perr)
				continue
			}
			if parsed < 0 {
				parsed = 0
			}
			watermarks[key] = parsed
		}
		return nil
	})
	if err != nil {
		log.Warn("depositAddrIndex read watermarks failed, rescanning all from 0", "err", err)
		return make(map[string]int64, len(scriptKeys))
	}
	return watermarks
}

// saveDepositAddrIndexWatermarks persists a round's watermark updates in a single walletdb.Update.
// If the transaction fails, nothing is applied, so the next round retries the same range.
func (n *neutrinoClient) saveDepositAddrIndexWatermarks(updates map[string]int64) error {
	if n == nil || n.neutrinoCfg.Database == nil || len(updates) == 0 {
		return nil
	}
	return walletdb.Update(n.neutrinoCfg.Database, func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket(depositAddrIndexWatermarkBucket)
		if err != nil {
			return err
		}
		for key, height := range updates {
			if err := bucket.Put([]byte(key), []byte(strconv.FormatInt(height, 10))); err != nil {
				return err
			}
		}
		return nil
	})
}

// newDepositAddrIndexScanner wires the production dependencies into a scanner.
func (n *neutrinoClient) newDepositAddrIndexScanner(rpc depositAddrIndexRPC) *depositAddrIndexScanner {
	scanner := &depositAddrIndexScanner{
		rpc:           rpc,
		chainParams:   &n.neutrinoCfg.ChainParams,
		requiredConfs: int32(n.cfg.BlockConfirmations),
		batchSize:     n.cfg.depositSearchBatchSize(),
		concurrency:   n.cfg.depositSearchConcurrency(),
		scripts: func() []depositScriptEntry {
			// Address-index discovery is for **BTC deposits** only. RGB seal scripts carry RGB
			// state; treating their BTC output as a deposit would double-mint it.
			return n.deposits.btcEntries()
		},
		processed: func(txid chainhash.Hash, userID string, amount btcutil.Amount) bool {
			state := n.getDepositState(depositStateKey(txid, userID, amount))
			return bytes.Equal(state, depositStatusProcessed) || bytes.Equal(state, depositStatusRejected)
		},
		knownRgbTxid: func(txid string) bool {
			return n.rgb20 != nil && n.rgb20.IsKnownRgbTxid(txid)
		},
		validate:       validatePendingDeposit,
		commit:         n.commitDepositTx,
		loadWatermarks: n.loadDepositAddrIndexWatermarks,
		saveWatermarks: n.saveDepositAddrIndexWatermarks,
	}
	batch, err := newDepositHTTPBatchRPC(&n.cfg.BtcRPC, depositAddrIndexSearchPageSize)
	if err != nil {
		// Without a batch transport the scanner stays on the per-script path, which is correct
		// but slower; log why so a misconfigured host is not mistaken for normal operation.
		log.Warn("depositAddrIndex batch transport unavailable, using per-script queries", "err", err)
	} else {
		scanner.batch = batch
	}
	return scanner
}

// depositAddrIndexWorker polls the btcd address index for every registered deposit script and
// submits newly confirmed deposits through the same validation/commit path as depositWatcher.
func (n *neutrinoClient) depositAddrIndexWorker() {
	if n == nil || n.cfg.depositSourceMode() != depositSourceAddrIndex || n.deposits == nil {
		return
	}
	var rpc depositAddrIndexRPC
	if n.bw != nil && n.bw.rpcClient != nil {
		rpc = n.bw.rpcClient
	}
	if rpc == nil {
		log.Error("depositAddrIndexWorker needs a btcd JSON-RPC client (neutrino.btcRPC.host); " +
			"address-index deposit discovery is disabled")
		return
	}
	scanner := n.newDepositAddrIndexScanner(rpc)
	interval := n.cfg.depositPollInterval()
	log.Info("depositAddrIndexWorker start", "interval", interval.String(),
		"registeredScripts", n.deposits.size(), "requiredConfirmations", n.cfg.BlockConfirmations,
		"batchSize", scanner.batchSize, "concurrency", scanner.concurrency,
		"batchTransport", scanner.batch != nil)

	// Scan once immediately so a restart does not wait a whole interval.
	scanner.scanOnce(n.ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-ticker.C:
			scanner.scanOnce(n.ctx)
		}
	}
}
