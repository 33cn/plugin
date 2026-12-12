// signet-seed — install or export the neutrino header seed of the signet harness.
//
// A seed is the pair block_headers.bin + reg_filter_headers.bin. It deliberately carries no
// neutrino.db / btcwallet.db, so TSS material and wallet history never cross runs. neutrino keeps
// an index of the flat files in neutrino.db (bucket "header-index"), and a fresh neutrino.db with
// non-empty flat files panics on startup, so this tool rebuilds only that index when a seed is
// installed into a fresh data directory.
//
// 用法:
//
//	-mode probe  -data-dir <dir> -net <net>
//	-mode index  -data-dir <dir> -net <net>
//	-mode copy   -seed-dir <dir> -data-dir <dir> -net <net> [-max-tip <height>]
//	-mode export -data-dir <dir> -seed-dir <dir> -net <net>
//
// <net> uses the same names as neutrino.netName (signet, testnet3, regtest, simnet, mainnet).
// copy refuses a seed whose network/genesis does not match <net> or whose tip is above
// -max-tip (exit code 2); export replaces a seed whose network differs or whose tip is ahead
// of the node (reorg). Both are idempotent.
package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/btcsuite/btcwallet/walletdb"
	_ "github.com/btcsuite/btcwallet/walletdb/bdb"
)

const (
	blockHeaderSize  = 80
	filterHeaderSize = 32

	indexBucket   = "header-index"
	blockTipKey   = "bitcoin"
	filterTipKey  = "regular"
	headersName   = "block_headers.bin"
	filtersName   = "reg_filter_headers.bin"
	metaName      = "seed.json"
	indexDBName   = "neutrino.db"
	indexBatch    = 20000
	dbOpenTimeout = 10 * time.Second
)

// errRefused marks a seed that must be ignored (wrong network, tip ahead of the network, ...).
// run.sh keeps going on this: the node simply syncs from scratch.
var errRefused = errors.New("seed refused")

func refuse(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errRefused, fmt.Sprintf(format, args...))
}

type seedMeta struct {
	Network               string `json:"network"`
	GenesisHash           string `json:"genesis_hash"`
	TipHeight             int64  `json:"tip_height"`
	TipHash               string `json:"tip_hash"`
	BlockHeadersBytes     int64  `json:"block_headers_bytes"`
	RegFilterHeadersBytes int64  `json:"reg_filter_headers_bytes"`
	UpdatedAt             string `json:"updated_at"`
}

type report struct {
	Mode                  string `json:"mode"`
	Action                string `json:"action"`
	Network               string `json:"network"`
	GenesisHash           string `json:"genesis_hash"`
	TipHeight             int64  `json:"tip_height"`
	TipHash               string `json:"tip_hash"`
	BlockHeaders          int64  `json:"block_headers"`
	FilterHeaders         int64  `json:"filter_headers"`
	BlockHeadersBytes     int64  `json:"block_headers_bytes"`
	RegFilterHeadersBytes int64  `json:"reg_filter_headers_bytes"`
	DataDir               string `json:"data_dir"`
	SeedDir               string `json:"seed_dir,omitempty"`
	Note                  string `json:"note,omitempty"`
}

type headerChain struct {
	hashes []chainhash.Hash
}

func main() {
	mode := flag.String("mode", "", "probe|index|copy|export")
	seedDir := flag.String("seed-dir", "", "directory holding block_headers.bin + reg_filter_headers.bin")
	dataDir := flag.String("data-dir", "", "lightclient data directory (holds the flat files and neutrino.db)")
	netName := flag.String("net", "signet", "bitcoin network name")
	maxTip := flag.Int64("max-tip", -1, "reject a seed whose tip is above this height (-1 disables)")
	flag.Parse()

	if *mode == "" || *dataDir == "" {
		flag.Usage()
		os.Exit(1)
	}
	if (*mode == "copy" || *mode == "export") && *seedDir == "" {
		flag.Usage()
		os.Exit(1)
	}

	params := lighttypes.GetBtcChainParams(*netName)
	rep := report{Mode: *mode, Network: *netName, DataDir: *dataDir, SeedDir: *seedDir}
	var err error
	switch *mode {
	case "probe":
		err = runProbe(*dataDir, params, &rep)
	case "index":
		err = runIndex(*dataDir, params, &rep)
	case "copy":
		err = runCopy(*seedDir, *dataDir, params, *netName, *maxTip, &rep)
	case "export":
		err = runExport(*seedDir, *dataDir, params, *netName, &rep)
	default:
		err = fmt.Errorf("unknown mode %q", *mode)
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		if errors.Is(err, errRefused) {
			os.Exit(2)
		}
		os.Exit(1)
	}
	out, _ := json.Marshal(rep)
	fmt.Println(string(out))
}

func runProbe(dataDir string, params *chaincfg.Params, rep *report) error {
	chain, err := loadHeaders(dataDir, params)
	if err != nil {
		return err
	}
	fillReport(chain, rep)
	rep.Action = "probed"

	if _, err := os.Stat(filepath.Join(dataDir, indexDBName)); errors.Is(err, os.ErrNotExist) {
		rep.Note = "neutrino.db has no header index yet"
		return nil
	}
	db, err := openIndexDB(dataDir)
	if err != nil {
		return err
	}
	defer db.Close()
	tipHeight, tipHash, err := readIndexTip(db)
	if err != nil {
		return err
	}
	if tipHeight < 0 {
		rep.Note = "neutrino.db has no header index yet"
		return nil
	}
	if tipHeight != int64(len(chain.hashes)-1) || tipHash == nil || *tipHash != chain.hashes[len(chain.hashes)-1] {
		return fmt.Errorf("neutrino.db index (tip %d) does not match the flat files (tip %d)",
			tipHeight, len(chain.hashes)-1)
	}
	return nil
}

func runIndex(dataDir string, params *chaincfg.Params, rep *report) error {
	chain, err := loadHeaders(dataDir, params)
	if err != nil {
		return err
	}
	fillReport(chain, rep)
	if err := writeIndex(dataDir, chain.hashes); err != nil {
		return err
	}
	rep.Action = "indexed"
	return nil
}

func runCopy(seedDir, dataDir string, params *chaincfg.Params, netName string, maxTip int64, rep *report) error {
	chain, err := loadHeaders(seedDir, params)
	if err != nil {
		// A seed on the wrong chain is a refusal, not an infrastructure failure.
		return errRefusedWith(err)
	}
	fillReport(chain, rep)

	meta, err := readMeta(seedDir)
	if err != nil {
		return err
	}
	if meta != nil {
		if meta.Network != "" && meta.Network != netName {
			return refuse("seed network is %q, want %q", meta.Network, netName)
		}
		if meta.GenesisHash != "" && meta.GenesisHash != rep.GenesisHash {
			return refuse("seed genesis is %s, want %s", meta.GenesisHash, rep.GenesisHash)
		}
		if maxTip >= 0 && meta.TipHeight > maxTip {
			return refuse("seed tip %d is ahead of the network tip %d (reorg or wrong chain)", meta.TipHeight, maxTip)
		}
	}

	state, err := targetState(dataDir)
	if err != nil {
		return err
	}
	switch state {
	case "present":
		// Leave a target that has its own (possibly newer) header chain untouched. When it
		// is the same seed, make sure an interrupted copy still gets its index (writeIndex
		// is a no-op when neutrino.db is already current).
		genesis, tip, count, err := flatTip(dataDir)
		if err != nil {
			return err
		}
		if count != int64(len(chain.hashes)) || genesis != chain.hashes[0] || tip != chain.hashes[len(chain.hashes)-1] {
			rep.Action = "different"
			rep.Note = fmt.Sprintf("existing header files (tip %d) differ from the seed (tip %d); leaving them untouched", count-1, rep.TipHeight)
			return nil
		}
		if err := writeIndex(dataDir, chain.hashes); err != nil {
			return err
		}
		rep.Action = "already-present"
		return nil
	case "partial":
		// An interrupted copy left only one file behind; replacing both from the seed is the
		// only consistent repair.
		rep.Note = "replaced a partial header set"
	}

	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	if err := copyAtomic(filepath.Join(seedDir, headersName), filepath.Join(dataDir, headersName)); err != nil {
		return err
	}
	if err := copyAtomic(filepath.Join(seedDir, filtersName), filepath.Join(dataDir, filtersName)); err != nil {
		return err
	}
	if err := writeIndex(dataDir, chain.hashes); err != nil {
		return err
	}
	if meta == nil {
		// Bootstrap seed.json from the files themselves; keep the captured time (file mtime)
		// rather than pretending the seed was refreshed now.
		updatedAt := time.Now().UTC()
		if info, statErr := os.Stat(filepath.Join(seedDir, headersName)); statErr == nil {
			updatedAt = info.ModTime().UTC()
		}
		if err := writeMeta(seedDir, buildMeta(chain, netName, updatedAt)); err != nil {
			return fmt.Errorf("record seed metadata: %w", err)
		}
	}
	rep.Action = "copied"
	return nil
}

func runExport(seedDir, dataDir string, params *chaincfg.Params, netName string, rep *report) error {
	chain, err := loadHeaders(dataDir, params)
	if err != nil {
		return err
	}
	fillReport(chain, rep)

	old, err := readMeta(seedDir)
	if err != nil {
		return err
	}
	var notes []string
	if old != nil {
		if old.Network != "" && old.Network != netName {
			notes = append(notes, fmt.Sprintf("replaced seed from network %q", old.Network))
		}
		if old.TipHeight > rep.TipHeight {
			notes = append(notes, fmt.Sprintf("replaced seed tip %d ahead of node tip %d (reorg)", old.TipHeight, rep.TipHeight))
		}
	}
	if err := os.MkdirAll(seedDir, 0o755); err != nil {
		return err
	}
	if err := copyAtomic(filepath.Join(dataDir, headersName), filepath.Join(seedDir, headersName)); err != nil {
		return err
	}
	if err := copyAtomic(filepath.Join(dataDir, filtersName), filepath.Join(seedDir, filtersName)); err != nil {
		return err
	}
	if err := writeMeta(seedDir, buildMeta(chain, netName, time.Now().UTC())); err != nil {
		return err
	}
	rep.Action = "exported"
	rep.Note = joinNotes(notes)
	return nil
}

func errRefusedWith(err error) error {
	if errors.Is(err, errRefused) {
		return err
	}
	return refuse("%v", err)
}

func buildMeta(chain *headerChain, netName string, updatedAt time.Time) *seedMeta {
	tip := len(chain.hashes) - 1
	return &seedMeta{
		Network:               netName,
		GenesisHash:           chain.hashes[0].String(),
		TipHeight:             int64(tip),
		TipHash:               chain.hashes[tip].String(),
		BlockHeadersBytes:     int64(len(chain.hashes)) * blockHeaderSize,
		RegFilterHeadersBytes: int64(len(chain.hashes)) * filterHeaderSize,
		UpdatedAt:             updatedAt.UTC().Format(time.RFC3339),
	}
}

func fillReport(chain *headerChain, rep *report) {
	tip := len(chain.hashes) - 1
	rep.GenesisHash = chain.hashes[0].String()
	rep.TipHeight = int64(tip)
	rep.TipHash = chain.hashes[tip].String()
	rep.BlockHeaders = int64(len(chain.hashes))
	rep.FilterHeaders = int64(len(chain.hashes))
	rep.BlockHeadersBytes = int64(len(chain.hashes)) * blockHeaderSize
	rep.RegFilterHeadersBytes = int64(len(chain.hashes)) * filterHeaderSize
}

// loadHeaders reads and validates the flat files: sizes, equal counts, genesis of the requested
// network, and every header's link to its predecessor.
func loadHeaders(dir string, params *chaincfg.Params) (*headerChain, error) {
	blockPath := filepath.Join(dir, headersName)
	filterPath := filepath.Join(dir, filtersName)
	blockInfo, err := os.Stat(blockPath)
	if err != nil {
		return nil, fmt.Errorf("block headers: %w", err)
	}
	filterInfo, err := os.Stat(filterPath)
	if err != nil {
		return nil, fmt.Errorf("filter headers: %w", err)
	}
	if blockInfo.Size() <= 0 || blockInfo.Size()%blockHeaderSize != 0 {
		return nil, fmt.Errorf("%s: size %d is not a positive multiple of %d", blockPath, blockInfo.Size(), blockHeaderSize)
	}
	if filterInfo.Size() <= 0 || filterInfo.Size()%filterHeaderSize != 0 {
		return nil, fmt.Errorf("%s: size %d is not a positive multiple of %d", filterPath, filterInfo.Size(), filterHeaderSize)
	}
	blocks := blockInfo.Size() / blockHeaderSize
	filters := filterInfo.Size() / filterHeaderSize
	if blocks != filters {
		return nil, fmt.Errorf("block headers (%d) and filter headers (%d) disagree; refusing a partial seed", blocks, filters)
	}

	raw, err := os.ReadFile(blockPath)
	if err != nil {
		return nil, err
	}
	hashes := make([]chainhash.Hash, blocks)
	reader := bytes.NewReader(raw)
	var prev chainhash.Hash
	for i := int64(0); i < blocks; i++ {
		var hdr wire.BlockHeader
		if err := hdr.Deserialize(reader); err != nil {
			return nil, fmt.Errorf("header %d: %w", i, err)
		}
		hash := hdr.BlockHash()
		if i == 0 {
			if hash != *params.GenesisHash {
				return nil, fmt.Errorf("genesis %s is not the %s genesis %s", hash, params.Name, params.GenesisHash)
			}
		} else if hdr.PrevBlock != prev {
			return nil, fmt.Errorf("header %d does not link to height %d", i, i-1)
		}
		hashes[i] = hash
		prev = hash
	}
	return &headerChain{hashes: hashes}, nil
}

// targetState reports whether the lightclient directory already has the flat files.
func targetState(dataDir string) (string, error) {
	blockInfo, blockErr := os.Stat(filepath.Join(dataDir, headersName))
	filterInfo, filterErr := os.Stat(filepath.Join(dataDir, filtersName))
	blockExists := blockErr == nil && blockInfo.Size() > 0
	filterExists := filterErr == nil && filterInfo.Size() > 0
	switch {
	case blockExists && filterExists:
		return "present", nil
	case blockExists || filterExists:
		return "partial", nil
	default:
		return "empty", nil
	}
}

// flatTip reads only the genesis and the last header of an existing flat file set.
func flatTip(dir string) (genesis, tip chainhash.Hash, count int64, err error) {
	path := filepath.Join(dir, headersName)
	info, err := os.Stat(path)
	if err != nil {
		return genesis, tip, 0, err
	}
	if info.Size() <= 0 || info.Size()%blockHeaderSize != 0 {
		return genesis, tip, 0, fmt.Errorf("%s: size %d is not a positive multiple of %d", path, info.Size(), blockHeaderSize)
	}
	f, err := os.Open(path)
	if err != nil {
		return genesis, tip, 0, err
	}
	defer f.Close()
	count = info.Size() / blockHeaderSize
	var first, last wire.BlockHeader
	if err := first.Deserialize(f); err != nil {
		return genesis, tip, 0, err
	}
	if _, err := f.Seek((count-1)*blockHeaderSize, io.SeekStart); err != nil {
		return genesis, tip, 0, err
	}
	if err := last.Deserialize(f); err != nil {
		return genesis, tip, 0, err
	}
	return first.BlockHash(), last.BlockHash(), count, nil
}

// openIndexDB opens (or creates) the neutrino.db that holds the header index.
func openIndexDB(dataDir string) (walletdb.DB, error) {
	path := filepath.Join(dataDir, indexDBName)
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return walletdb.Create("bdb", path, false, dbOpenTimeout, false)
	case err != nil:
		return nil, err
	case info.Size() == 0:
		if err := os.Remove(path); err != nil {
			return nil, err
		}
		return walletdb.Create("bdb", path, false, dbOpenTimeout, false)
	default:
		return walletdb.Open("bdb", path, false, dbOpenTimeout, false)
	}
}

// readIndexTip returns the indexed block tip (-1 when the index is empty).
func readIndexTip(db walletdb.DB) (int64, *chainhash.Hash, error) {
	var (
		height int64 = -1
		hash   *chainhash.Hash
	)
	err := walletdb.View(db, func(tx walletdb.ReadTx) error {
		root := tx.ReadBucket([]byte(indexBucket))
		if root == nil {
			return nil
		}
		tipBytes := root.Get([]byte(blockTipKey))
		if len(tipBytes) == 0 {
			return nil
		}
		h, err := chainhash.NewHash(tipBytes)
		if err != nil {
			return err
		}
		sub := root.NestedReadBucket(tipBytes[:2])
		if sub == nil {
			return fmt.Errorf("header index tip %s has no height entry", h)
		}
		raw := sub.Get(tipBytes)
		if len(raw) != 4 {
			return fmt.Errorf("header index tip %s has a malformed height entry", h)
		}
		height = int64(binary.BigEndian.Uint32(raw))
		hash = h
		return nil
	})
	return height, hash, err
}

// writeIndex adds the missing entries to neutrino.db's header index and points both tips at the
// last flat-file header. Entries are written in batches; the tip keys are updated last, so an
// interrupted run is repaired by running it again.
func writeIndex(dataDir string, hashes []chainhash.Hash) error {
	tip := int64(len(hashes) - 1)
	db, err := openIndexDB(dataDir)
	if err != nil {
		return err
	}
	defer db.Close()

	cur, curHash, err := readIndexTip(db)
	if err != nil {
		return err
	}
	if cur > tip {
		return fmt.Errorf("neutrino.db index tip %d is ahead of the flat files (%d)", cur, tip)
	}
	if cur >= 0 && (curHash == nil || *curHash != hashes[cur]) {
		return fmt.Errorf("neutrino.db index diverges from the flat files at height %d; refusing to mix chains", cur)
	}
	if cur == tip {
		return nil
	}

	for from := cur + 1; from <= tip; from += indexBatch {
		to := from + indexBatch - 1
		if to > tip {
			to = tip
		}
		if err := walletdb.Update(db, func(tx walletdb.ReadWriteTx) error {
			root, err := indexBucketForWrite(tx)
			if err != nil {
				return err
			}
			for i := from; i <= to; i++ {
				hash := hashes[i]
				sub, err := root.CreateBucketIfNotExists(hash[:2])
				if err != nil {
					return err
				}
				var raw [4]byte
				binary.BigEndian.PutUint32(raw[:], uint32(i))
				if err := sub.Put(hash[:], raw[:]); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}

	return walletdb.Update(db, func(tx walletdb.ReadWriteTx) error {
		root, err := indexBucketForWrite(tx)
		if err != nil {
			return err
		}
		tipHash := hashes[tip]
		if err := root.Put([]byte(blockTipKey), tipHash[:]); err != nil {
			return err
		}
		return root.Put([]byte(filterTipKey), tipHash[:])
	})
}

func indexBucketForWrite(tx walletdb.ReadWriteTx) (walletdb.ReadWriteBucket, error) {
	if root := tx.ReadWriteBucket([]byte(indexBucket)); root != nil {
		return root, nil
	}
	return tx.CreateTopLevelBucket([]byte(indexBucket))
}

func copyAtomic(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

func readMeta(dir string) (*seedMeta, error) {
	raw, err := os.ReadFile(filepath.Join(dir, metaName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var meta seedMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, metaName), err)
	}
	return &meta, nil
}

func writeMeta(dir string, meta *seedMeta) error {
	raw, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	path := filepath.Join(dir, metaName)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func joinNotes(notes []string) string {
	out := ""
	for i, n := range notes {
		if i > 0 {
			out += "; "
		}
		out += n
	}
	return out
}
