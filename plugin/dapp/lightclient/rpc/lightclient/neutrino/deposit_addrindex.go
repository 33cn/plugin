package neutrino

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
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
 * like btcWallet.analyzeTransaction does. Confirmation gating, RGB-tx exclusion, the processed-txid
 * dedupe and the chain33 submission path are the same as the watch source.
 *
 * Watermarks: a per-script persisted "last fully scanned height" bounds re-processing. A restart
 * resumes from watermark - depositAddrIndexReorgDepth (6 blocks); transactions in that overlap are
 * re-examined, which is safe because getDepositState dedupes by txid. The watermark only advances
 * after every eligible transaction of that script was handled successfully; a failed commit or RPC
 * leaves it in place so the transaction is retried (and, after a restart, rescanned). All updates of
 * one round are applied in a single walletdb.Update, so either the whole batch lands or none does.
 *
 * Cost controls: a round is skipped when the best block hash is unchanged since the last successful
 * round, block hashes are cached to heights across rounds, and btcd's "no history" reply (-5) is
 * treated as an empty scan rather than a failure.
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
	// depositAddrIndexBatchSize is the number of scripts processed between context checks and log
	// boundaries. btcd has no multi-address search RPC, so a "batch" is a bounded group of scripts
	// queried one by one; a failure in one script never stops the rest of the batch or the round.
	depositAddrIndexBatchSize = 64
	// depositAddrIndexHeaderCacheLimit bounds the persistent blockHash -> height cache. Heights are
	// immutable per hash, so entries never go stale; the cap only bounds memory on long uptimes.
	depositAddrIndexHeaderCacheLimit = 4096
)

// depositAddrIndexWatermarkBucket persists userID -> last fully scanned height (decimal string).
var depositAddrIndexWatermarkBucket = []byte("rgbx-deposit-addrindex-watermark")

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

	// scripts returns a snapshot of the registered userID -> P2WSH pkScript mappings.
	scripts func() []depositScriptEntry
	// processed reports whether a deposit txid was already committed to chain33.
	processed func(txid chainhash.Hash) bool
	// knownRgbTxid reports whether the txid belongs to a known RGB transfer. Such transactions are
	// minted through the RGB20 path and must never be minted again as BTC deposits.
	knownRgbTxid func(txid string) bool
	// validate and commit are the same checks the wallet-notification path (depositWatcher) runs.
	validate func(*btcPendingTx) error
	commit   func(*btcPendingTx) error
	// loadWatermark reads the last fully scanned height per userID. saveWatermarks applies a whole
	// round's updates as one atomic batch (production uses a single walletdb.Update).
	loadWatermark  func(userID string) int64
	saveWatermarks func(updates map[string]int64) error

	// Cross-round state. lastBestHash is the tip of the last fully successful round; a round whose
	// hash matches it is skipped. headerHeights caches immutable blockHash -> height lookups.
	lastBestHash  *chainhash.Hash
	headerHeights map[chainhash.Hash]int32

	// Per-round state, reset by scanOnce.
	seen map[chainhash.Hash]struct{}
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
	owners := make(map[string]string, len(entries))
	for _, e := range entries {
		owners[hex.EncodeToString(e.pkScript)] = e.userID
	}
	s.seen = make(map[chainhash.Hash]struct{}, len(entries))

	batchSize := s.batchSize
	if batchSize <= 0 {
		batchSize = depositAddrIndexBatchSize
	}
	// Stage every watermark update for the round and persist them in a single batch at the end.
	// A script is only staged when its own scan completed, and a failed batch commit persists
	// nothing, so the same range is retried next round.
	pendingWatermarks := make(map[string]int64)
	roundOK := true
outer:
	for start := 0; start < len(entries); start += batchSize {
		end := start + batchSize
		if end > len(entries) {
			end = len(entries)
		}
		for _, e := range entries[start:end] {
			if ctx.Err() != nil {
				break outer
			}
			if !s.scanScript(ctx, e, owners, bestHeight, ceiling, pendingWatermarks) {
				roundOK = false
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
}

// scanScript discovers deposits for one registered script. It reports whether the scan completed:
// on true, the script's watermark advance is staged in pending; on false (a transient RPC or
// handling failure) nothing is staged and the same range is retried next round.
func (s *depositAddrIndexScanner) scanScript(ctx context.Context, e depositScriptEntry,
	owners map[string]string, bestHeight, ceiling int64, pending map[string]int64) bool {
	addr, err := depositPkScriptAddress(e.pkScript, s.chainParams)
	if err != nil {
		log.Warn("depositAddrIndex registered script is not a v0 P2WSH script, skip",
			"userID", e.userID, "err", err)
		// A structurally invalid registry entry will never succeed; it is not a retryable failure.
		return true
	}
	watermark := s.loadWatermark(e.userID)
	lowerBound := watermark - depositAddrIndexReorgDepth
	if lowerBound < 0 {
		lowerBound = 0
	}
	failed := false
	for skip := 0; ; skip += depositAddrIndexSearchPageSize {
		if ctx.Err() != nil {
			return false
		}
		// Reverse order returns the newest transactions first, so once a whole page lies below the
		// reorg overlap the watermark bounds the RPC work as well, not only the processing.
		results, err := s.rpc.SearchRawTransactionsVerbose(addr, skip, depositAddrIndexSearchPageSize,
			false, true, nil)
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
		pending[e.userID] = ceiling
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

// handleResult turns one searchrawtransactions result into a deposit notification when it pays a
// registered script. It follows analyzeTransaction's attribution semantics: outputs paying
// registered scripts are summed per userID, and a transaction paying several users claims only the
// largest share because the chain dedups deposits by btc txid.
func (s *depositAddrIndexScanner) handleResult(result *btcjson.SearchRawTransactionsResult,
	owners map[string]string, bestHeight, ceiling, lowerBound int64) error {
	if result == nil || result.Hex == "" {
		return nil
	}
	tx, err := decodeBtcTx(result.Hex)
	if err != nil {
		return fmt.Errorf("decode raw transaction: %w", err)
	}
	txid := tx.TxHash()
	// Mark before handling: the same tx can be returned for several registered scripts, and it
	// must produce at most one deposit notification per round.
	if _, ok := s.seen[txid]; ok {
		return nil
	}
	s.seen[txid] = struct{}{}

	deposits := make(map[string]btcutil.Amount)
	for _, out := range tx.TxOut {
		if userID, ok := owners[hex.EncodeToString(out.PkScript)]; ok {
			deposits[userID] += btcutil.Amount(out.Value)
		}
	}
	if len(deposits) == 0 {
		return nil
	}
	if s.processed != nil && s.processed(txid) {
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

	userID, amount := pickDepositUser(&txid, deposits)
	pending := &btcPendingTx{
		tx:                    tx,
		txHash:                txid,
		blockHash:             *blockHash,
		blockHeight:           int32(height),
		depositAmount:         amount,
		chain33DepositAddress: userID,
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
func (n *neutrinoClient) registerDepositScript(userID string) error {
	if err := validateDepositUserID(userID); err != nil {
		return err
	}
	if n.deposits == nil {
		return fmt.Errorf("deposit script registry is not initialized")
	}
	pub := n.depositTssPubKey()
	if len(pub) == 0 {
		return fmt.Errorf("local tss group pubkey is not ready (dkg not completed)")
	}
	btcEntry, rgbEntry, err := deriveUserDepositScripts(userID, pub)
	if err != nil {
		return err
	}
	var adds []depositScriptEntry
	if !n.deposits.watchedKind(userID, depositScriptKindBtc) {
		adds = append(adds, btcEntry)
	}
	if !n.deposits.watchedKind(userID, depositScriptKindRgbSeal) {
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
	log.Info("registerDepositScript registered", "userID", userID,
		"registeredScripts", n.deposits.totalSize())
	return nil
}

// loadDepositAddrIndexWatermark reads the last fully scanned height for a userID (0 if absent).
func (n *neutrinoClient) loadDepositAddrIndexWatermark(userID string) int64 {
	if n == nil || n.neutrinoCfg.Database == nil {
		return 0
	}
	var height int64
	err := walletdb.View(n.neutrinoCfg.Database, func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket(depositAddrIndexWatermarkBucket)
		if bucket == nil {
			return nil
		}
		value := bucket.Get([]byte(userID))
		if len(value) == 0 {
			return nil
		}
		parsed, perr := strconv.ParseInt(string(value), 10, 64)
		if perr != nil {
			return perr
		}
		height = parsed
		return nil
	})
	if err != nil {
		log.Warn("depositAddrIndex read watermark failed, rescanning from 0",
			"userID", userID, "err", err)
		return 0
	}
	if height < 0 {
		return 0
	}
	return height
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
		for userID, height := range updates {
			if err := bucket.Put([]byte(userID), []byte(strconv.FormatInt(height, 10))); err != nil {
				return err
			}
		}
		return nil
	})
}

// newDepositAddrIndexScanner wires the production dependencies into a scanner.
func (n *neutrinoClient) newDepositAddrIndexScanner(rpc depositAddrIndexRPC) *depositAddrIndexScanner {
	return &depositAddrIndexScanner{
		rpc:           rpc,
		chainParams:   &n.neutrinoCfg.ChainParams,
		requiredConfs: int32(n.cfg.BlockConfirmations),
		batchSize:     depositAddrIndexBatchSize,
		scripts: func() []depositScriptEntry {
			// Address-index discovery is for **BTC deposits** only. RGB seal scripts carry RGB
			// state; treating their BTC output as a deposit would double-mint it.
			return n.deposits.btcEntries()
		},
		processed: func(txid chainhash.Hash) bool {
			return bytes.Equal(n.getDepositState(txid[:]), depositStatusProcessed)
		},
		knownRgbTxid: func(txid string) bool {
			return n.rgb20 != nil && n.rgb20.IsKnownRgbTxid(txid)
		},
		validate:       validatePendingDeposit,
		commit:         n.commitDepositTx,
		loadWatermark:  n.loadDepositAddrIndexWatermark,
		saveWatermarks: n.saveDepositAddrIndexWatermarks,
	}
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
		"registeredScripts", n.deposits.size(), "requiredConfirmations", n.cfg.BlockConfirmations)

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
