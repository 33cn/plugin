package lighttypes

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
)

// BtcCheckpointHeightKey, BtcCheckpointHashKey and BtcCheckpointHeaderKey are the deploy-time
// BTC checkpoint keys under [exec.sub.lightclient]. They are read by both the lightclient
// executor (consensus trust root) and the neutrino relay (bootstrap start height / chaincfg
// checkpoints) from the same node sub-config, so the two sides cannot diverge unless the node
// configs diverge.
const (
	BtcCheckpointHeightKey = "btcCheckpointHeight"
	BtcCheckpointHashKey   = "btcCheckpointHash"
	BtcCheckpointHeaderKey = "btcCheckpointHeader"
)

type btcCheckpointConfig struct {
	Height int64  `json:"btcCheckpointHeight"`
	Hash   string `json:"btcCheckpointHash"`
	Header string `json:"btcCheckpointHeader"`
}

// BtcCheckpointAnchor is the deploy-time checkpoint with its trusted raw block header.
type BtcCheckpointAnchor struct {
	Checkpoint *chaincfg.Checkpoint
	Header     *BtcHeader
}

// ParseBtcCheckpointConfig parses the deploy-time BTC checkpoint from the raw
// [exec.sub.lightclient] sub-config bytes and validates it against the chaincfg params of
// netName. An absent/zero height with an empty hash means "disabled" and returns (nil, nil).
//
// Both keys must be set together. The height must be positive and the hash must be a 64-hex
// SHA256 block hash (upper/lower case accepted, normalized to lowercase). When the network has
// built-in chaincfg checkpoints, the height must be strictly higher than the highest one.
// Networks without built-in checkpoints (testnet4/signet/regtest/simnet) may still configure a
// checkpoint, which is useful for testnets.
func ParseBtcCheckpointConfig(sub []byte, netName string) (*chaincfg.Checkpoint, error) {
	return ParseBtcCheckpointConfigForParams(sub, GetBtcChainParams(netName))
}

// ParseBtcCheckpointConfigForParams is ParseBtcCheckpointConfig against explicit chaincfg params.
func ParseBtcCheckpointConfigForParams(sub []byte, params *chaincfg.Params) (*chaincfg.Checkpoint, error) {
	if len(sub) == 0 {
		return nil, nil
	}
	var raw btcCheckpointConfig
	if err := json.Unmarshal(sub, &raw); err != nil {
		return nil, fmt.Errorf("lightclient btc checkpoint: decode [exec.sub.lightclient] sub-config: %w", err)
	}
	hashStr := strings.TrimSpace(raw.Hash)
	// Both absent/zero = disabled.
	if raw.Height == 0 && hashStr == "" {
		return nil, nil
	}
	if raw.Height <= 0 {
		return nil, fmt.Errorf("lightclient btc checkpoint: btcCheckpointHeight (%d) and btcCheckpointHash "+
			"must be set together and height must be > 0", raw.Height)
	}
	if hashStr == "" {
		return nil, fmt.Errorf("lightclient btc checkpoint: btcCheckpointHeight=%d requires btcCheckpointHash",
			raw.Height)
	}
	if raw.Height > math.MaxInt32 {
		return nil, fmt.Errorf("lightclient btc checkpoint: btcCheckpointHeight %d exceeds int32 range", raw.Height)
	}
	hash, err := ParseBtcCheckpointHash(hashStr)
	if err != nil {
		return nil, fmt.Errorf("lightclient btc checkpoint: btcCheckpointHash %q: %w", hashStr, err)
	}
	if params != nil && len(params.Checkpoints) > 0 {
		var maxBuiltin int32
		for _, cp := range params.Checkpoints {
			if cp.Height > maxBuiltin {
				maxBuiltin = cp.Height
			}
		}
		if raw.Height <= int64(maxBuiltin) {
			return nil, fmt.Errorf("lightclient btc checkpoint: btcCheckpointHeight %d must be strictly higher "+
				"than the highest built-in chaincfg checkpoint %d for %s", raw.Height, maxBuiltin, params.Name)
		}
	}
	return &chaincfg.Checkpoint{Height: int32(raw.Height), Hash: hash}, nil
}

// ParseBtcCheckpointConfigWithAnchor parses the deploy-time BTC checkpoint together with its
// full 80-byte raw block header from the [exec.sub.lightclient] sub-config. It extends
// ParseBtcCheckpointConfig (whose signature/semantics are kept for the neutrino relay) with the
// executor's consensus needs:
//   - when a checkpoint is configured, btcCheckpointHeader is required: hex of the serialized
//     80-byte wire.BlockHeader (160 hex characters), whose derived block hash must equal
//     btcCheckpointHash;
//   - the configured height must fall on a difficulty-period boundary
//     (height % (TargetTimespan/TargetTimePerBlock) == 0), so the anchor header is the first
//     block of its difficulty window and the next retarget has complete context.
func ParseBtcCheckpointConfigWithAnchor(sub []byte, netName string) (*BtcCheckpointAnchor, error) {
	return ParseBtcCheckpointConfigWithAnchorForParams(sub, GetBtcChainParams(netName))
}

// ParseBtcCheckpointConfigWithAnchorForParams is ParseBtcCheckpointConfigWithAnchor against
// explicit chaincfg params.
func ParseBtcCheckpointConfigWithAnchorForParams(sub []byte, params *chaincfg.Params) (*BtcCheckpointAnchor, error) {
	if len(sub) == 0 {
		return nil, nil
	}
	var raw btcCheckpointConfig
	if err := json.Unmarshal(sub, &raw); err != nil {
		return nil, fmt.Errorf("lightclient btc checkpoint: decode [exec.sub.lightclient] sub-config: %w", err)
	}
	cp, err := ParseBtcCheckpointConfigForParams(sub, params)
	if err != nil {
		return nil, err
	}
	headerHex := strings.TrimSpace(raw.Header)
	if cp == nil {
		if headerHex != "" {
			return nil, fmt.Errorf("lightclient btc checkpoint: %s requires %s and %s",
				BtcCheckpointHeaderKey, BtcCheckpointHeightKey, BtcCheckpointHashKey)
		}
		return nil, nil
	}
	if headerHex == "" {
		return nil, fmt.Errorf("lightclient btc checkpoint: %s=%d requires %s (hex of the full 80-byte raw "+
			"Bitcoin block header)", BtcCheckpointHeightKey, cp.Height, BtcCheckpointHeaderKey)
	}
	if params == nil {
		return nil, fmt.Errorf("lightclient btc checkpoint: nil chaincfg params")
	}
	blocksPerRetarget := int64(params.TargetTimespan / params.TargetTimePerBlock)
	if blocksPerRetarget <= 0 {
		return nil, fmt.Errorf("lightclient btc checkpoint: invalid retarget interval for %s", params.Name)
	}
	if int64(cp.Height)%blocksPerRetarget != 0 {
		return nil, fmt.Errorf("lightclient btc checkpoint: %s %d must be a difficulty-period boundary for %s "+
			"(height %% %d == 0)", BtcCheckpointHeightKey, cp.Height, params.Name, blocksPerRetarget)
	}
	header, err := ParseBtcCheckpointHeaderHex(headerHex, int64(cp.Height))
	if err != nil {
		return nil, fmt.Errorf("lightclient btc checkpoint: %s: %w", BtcCheckpointHeaderKey, err)
	}
	if header.GetHash() != cp.Hash.String() {
		return nil, fmt.Errorf("lightclient btc checkpoint: %s block hash %s does not match %s %s",
			BtcCheckpointHeaderKey, header.GetHash(), BtcCheckpointHashKey, cp.Hash.String())
	}
	return &BtcCheckpointAnchor{Checkpoint: cp, Header: header}, nil
}

// ParseBtcCheckpointHeaderHex decodes a hex-encoded serialized 80-byte Bitcoin block header
// and returns it as a populated *BtcHeader at the given height. The derived block hash must be
// matched against the configured checkpoint hash by the caller.
func ParseBtcCheckpointHeaderHex(headerHex string, height int64) (*BtcHeader, error) {
	headerHex = strings.TrimSpace(headerHex)
	if len(headerHex) != 160 {
		return nil, fmt.Errorf("must be 160 hex characters (80-byte raw Bitcoin block header), got %d characters",
			len(headerHex))
	}
	raw, err := hex.DecodeString(headerHex)
	if err != nil {
		return nil, fmt.Errorf("not valid hex: %w", err)
	}
	var w wire.BlockHeader
	reader := bytes.NewReader(raw)
	if err := w.Deserialize(reader); err != nil {
		return nil, fmt.Errorf("deserialize block header: %w", err)
	}
	if reader.Len() != 0 {
		return nil, fmt.Errorf("serialized block header has %d trailing bytes", reader.Len())
	}
	return &BtcHeader{
		Hash:         w.BlockHash().String(),
		Height:       uint64(height),
		Version:      uint32(w.Version),
		MerkleRoot:   w.MerkleRoot.String(),
		Time:         w.Timestamp.Unix(),
		Nonce:        uint64(w.Nonce),
		Bits:         int64(w.Bits),
		PreviousHash: w.PrevBlock.String(),
	}, nil
}

// ParseBtcCheckpointHash validates a 64-character hex SHA256 block hash (upper/lower case
// accepted) and returns the parsed hash. Output is always lowercase via String().
func ParseBtcCheckpointHash(hashStr string) (*chainhash.Hash, error) {
	hashStr = strings.TrimSpace(hashStr)
	if len(hashStr) != 64 {
		return nil, fmt.Errorf("must be a 64-character hex SHA256 block hash, got %d characters", len(hashStr))
	}
	normalized := strings.ToLower(hashStr)
	if _, err := hex.DecodeString(normalized); err != nil {
		return nil, fmt.Errorf("not valid hex: %w", err)
	}
	hash, err := chainhash.NewHashFromStr(normalized)
	if err != nil {
		return nil, fmt.Errorf("not a valid block hash: %w", err)
	}
	return hash, nil
}

// BtcChainParamsWithConfiguredCheckpoint returns a copy of GetBtcChainParams(netName) whose
// Checkpoints include the deploy-time checkpoint parsed from the raw [exec.sub.lightclient]
// sub-config bytes. The returned params never alias the global chaincfg slices.
func BtcChainParamsWithConfiguredCheckpoint(sub []byte, netName string) (*chaincfg.Params, error) {
	params := GetBtcChainParams(netName)
	cp, err := ParseBtcCheckpointConfigForParams(sub, params)
	if err != nil {
		return nil, err
	}
	return BtcChainParamsWithCheckpoint(params, cp)
}

// BtcChainParamsWithCheckpoint returns a copy of params with cp appended to Checkpoints (kept
// sorted ascending by height). cp must be strictly above the highest built-in checkpoint when
// the network has any; if cp matches an existing entry at the same height and hash it is a
// no-op, while a conflicting hash is rejected. A nil cp returns an unchanged copy.
func BtcChainParamsWithCheckpoint(params *chaincfg.Params, cp *chaincfg.Checkpoint) (*chaincfg.Params, error) {
	if params == nil {
		return nil, fmt.Errorf("lightclient btc checkpoint: nil chaincfg params")
	}
	out := *params
	out.Checkpoints = append([]chaincfg.Checkpoint(nil), params.Checkpoints...)
	if cp == nil {
		return &out, nil
	}
	if cp.Height <= 0 || cp.Hash == nil {
		return nil, fmt.Errorf("lightclient btc checkpoint: checkpoint must have height > 0 and a non-nil hash")
	}
	var maxBuiltin int32
	for _, existing := range out.Checkpoints {
		if existing.Height == cp.Height {
			if existing.Hash != nil && existing.Hash.IsEqual(cp.Hash) {
				return &out, nil
			}
			return nil, fmt.Errorf("lightclient btc checkpoint: configured checkpoint at height %d (%s) "+
				"conflicts with the built-in checkpoint %v", cp.Height, cp.Hash, existing.Hash)
		}
		if existing.Height > maxBuiltin {
			maxBuiltin = existing.Height
		}
	}
	if len(out.Checkpoints) > 0 && cp.Height <= maxBuiltin {
		return nil, fmt.Errorf("lightclient btc checkpoint: configured checkpoint height %d must be strictly "+
			"higher than the highest built-in checkpoint %d for %s", cp.Height, maxBuiltin, params.Name)
	}
	out.Checkpoints = append(out.Checkpoints, *cp)
	sort.Slice(out.Checkpoints, func(i, j int) bool {
		return out.Checkpoints[i].Height < out.Checkpoints[j].Height
	})
	return &out, nil
}
