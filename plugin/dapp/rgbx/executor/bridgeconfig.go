package executor

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/33cn/chain33/types"
	rtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
	"github.com/golang/protobuf/proto"
)

/*
 * Governance-driven bridge configuration.
 *
 * The executor itself never decides who may change the bridge limits. A change is a two-step
 * process mirrored from the manage executor's apply/approve flow:
 *
 *  1. bridgeConfigApply stores a complete snapshot as a pending record keyed by the apply
 *     transaction hash. The proposer then references that id in an autonomy item.
 *  2. bridgeConfigApprove checks the autonomy proposal item in the executing statedb for an
 *     approved (itemId, applyId) pair. Only then is the snapshot promoted to the effective
 *     config state.
 *
 * Effective config lives in consensus state, so every node reaches the same verdict for a
 * given block. When no config was ever approved the bridge is unlimited (all switches off),
 * which keeps the existing behaviour unchanged.
 */

const (
	// bridgeConfigKeyPrefix is the effective (approved) config key prefix.
	// The global record has the fixed suffix "global"; per-asset records use the normalized
	// (upper-case) symbol. Symbols are validated to be ASCII and normalized with
	// formatSymbol, so a symbol can never collide with the lower-case "global" suffix.
	bridgeConfigKeyPrefix    = KeyPrefixStateDB + "bridge-config-"
	bridgeConfigGlobalSuffix = "global"

	// bridgeConfigApplyKeyPrefix prefixes the pending apply records: key = prefix + apply id,
	// where apply id is the hex form of the apply transaction hash.
	bridgeConfigApplyKeyPrefix = KeyPrefixStateDB + "bridge-config-apply-"

	// bridgeConfigPendingKeyPrefix prefixes a scheduled (timelocked) loosening. One slot per
	// record: a newer approval replaces it; a tightening approval marks it cancelled. Cancellation
	// is an explicit state in the record (never a nil-value delete), because StateDB has no
	// delete semantics.
	bridgeConfigPendingKeyPrefix = KeyPrefixStateDB + "bridge-config-pending-"

	// bridgeWindowKeyPrefix prefixes the rolling window counters used by the numeric limits.
	bridgeWindowKeyPrefix = KeyPrefixStateDB + "bridge-window-"

	// Apply record status values.
	bridgeConfigStatusApply    = int32(1)
	bridgeConfigStatusApproved = int32(2)

	// maxRgb20WithdrawFeeLockVbytes is the upper bound for the conservative transaction size
	// used to derive the xBTC lock cap on the RGB20 BTC-paying channel. A realistic RGB20
	// transfer plus its BTC anchor is a few hundred vB; 2000 vB keeps the derived cap
	// meaningful while still bounding what a single governance proposal can introduce.
	maxRgb20WithdrawFeeLockVbytes = uint32(2000)

	// bridgeConfigTimelockBlocks delays changes that loosen the bridge's protections
	// (unpausing, raising a limit, lowering a fee). Tightening changes apply as soon as the
	// governance approval lands. At the assumed 6s block interval this is 24 hours: enough
	// for users and operators to see a loosening proposal before it can take effect, while a
	// protective change is never delayed.
	bridgeConfigTimelockBlocks = int64(14400)
)

// bridgeConfigMaskedFields maps a field-mask name to its copy operation. The same table
// drives both apply-time validation (an unknown name rejects the whole apply) and the
// approve-time merge, so the two sides cannot drift. Field names are the proto field names,
// defined in rtypes.BridgeConfigField*.
//
// assetSymbol and fields are deliberately absent: the former identifies the record, the
// latter is the mask itself, so neither can be changed through a mask.
var bridgeConfigMaskedFields = map[string]func(dst, src *rtypes.BridgeConfigApply){
	rtypes.BridgeConfigFieldLimitsEnabled: func(dst, src *rtypes.BridgeConfigApply) {
		dst.LimitsEnabled = src.GetLimitsEnabled()
	},
	rtypes.BridgeConfigFieldMaxPerTx: func(dst, src *rtypes.BridgeConfigApply) {
		dst.MaxPerTx = src.GetMaxPerTx()
	},
	rtypes.BridgeConfigFieldMaxPerWindow1H: func(dst, src *rtypes.BridgeConfigApply) {
		dst.MaxPerWindow1H = src.GetMaxPerWindow1H()
	},
	rtypes.BridgeConfigFieldMaxPerWindow24H: func(dst, src *rtypes.BridgeConfigApply) {
		dst.MaxPerWindow24H = src.GetMaxPerWindow24H()
	},
	rtypes.BridgeConfigFieldMaxMintPerWindow: func(dst, src *rtypes.BridgeConfigApply) {
		dst.MaxMintPerWindow = src.GetMaxMintPerWindow()
	},
	rtypes.BridgeConfigFieldLargeDepositThreshold: func(dst, src *rtypes.BridgeConfigApply) {
		dst.LargeDepositThreshold = src.GetLargeDepositThreshold()
	},
	rtypes.BridgeConfigFieldLargeDepositExtraConfirmations: func(dst, src *rtypes.BridgeConfigApply) {
		dst.LargeDepositExtraConfirmations = src.GetLargeDepositExtraConfirmations()
	},
	rtypes.BridgeConfigFieldPauseDeposit: func(dst, src *rtypes.BridgeConfigApply) {
		dst.PauseDeposit = src.GetPauseDeposit()
	},
	rtypes.BridgeConfigFieldPauseWithdraw: func(dst, src *rtypes.BridgeConfigApply) {
		dst.PauseWithdraw = src.GetPauseWithdraw()
	},
	rtypes.BridgeConfigFieldWithdrawMaxFeeRateSatPerVbyte: func(dst, src *rtypes.BridgeConfigApply) {
		dst.WithdrawMaxFeeRateSatPerVbyte = src.GetWithdrawMaxFeeRateSatPerVbyte()
	},
	rtypes.BridgeConfigFieldRgb20WithdrawFeeLockVbytes: func(dst, src *rtypes.BridgeConfigApply) {
		dst.Rgb20WithdrawFeeLockVbytes = src.GetRgb20WithdrawFeeLockVbytes()
	},
	rtypes.BridgeConfigFieldRgb20WithdrawFee: func(dst, src *rtypes.BridgeConfigApply) {
		// A list-valued field is replaced wholesale when the mask names it: the mask means
		// "this field", not "merge entries one by one".
		dst.Rgb20WithdrawFee = append([]*rtypes.Rgb20WithdrawFee(nil), src.GetRgb20WithdrawFee()...)
	},
}

// Window sizes are derived from the chain's block interval, never from wall-clock time:
// the verdict must be reproducible by every node from consensus data alone. The interval
// below is the assumed bridge parachain block interval; change it here if the deployed
// chain runs at a different pace (no state migration is needed, counters are per bucket).
//
// The 1h window is the current hourly bucket. The 24h window is a rolling sum of the last
// 24 hourly buckets, so it slides forward every hour. Buckets reset on their boundary; a
// true per-block sliding sum would need an unbounded number of state reads.
const (
	assumedBlockIntervalSeconds = int64(6)
	blocksPerHour               = 3600 / assumedBlockIntervalSeconds
	// h24WindowBuckets is how many hourly buckets make up the 24h rolling window.
	h24WindowBuckets = int64(24)
)

// bridgeWindowKind distinguishes the two rate-limited directions.
type bridgeWindowKind byte

const (
	bridgeWindowWithdraw bridgeWindowKind = 'w'
	bridgeWindowMint     bridgeWindowKind = 'm'
)

// bridgeConfigRecord is the pending apply record. It is deliberately defined here (instead
// of in rgbx.proto) because the wire contract for the actions is frozen; the record is
// executor-private state and never crosses the transaction boundary.
type bridgeConfigRecord struct {
	Snapshot []byte `protobuf:"bytes,1,opt,name=snapshot,proto3"`
	Status   int32  `protobuf:"varint,2,opt,name=status,proto3"`
	Proposer string `protobuf:"bytes,3,opt,name=proposer,proto3"`
	Height   int64  `protobuf:"varint,4,opt,name=height,proto3"`
}

func (m *bridgeConfigRecord) Reset()         { *m = bridgeConfigRecord{} }
func (m *bridgeConfigRecord) String() string { return proto.CompactTextString(m) }
func (*bridgeConfigRecord) ProtoMessage()    {}

// formatBridgeConfigKey returns the effective config key. An empty symbol addresses the
// global record (master switch + pause flags); anything else addresses that asset.
func formatBridgeConfigKey(symbol string) []byte {
	if symbol == "" {
		return []byte(bridgeConfigKeyPrefix + bridgeConfigGlobalSuffix)
	}
	return []byte(bridgeConfigKeyPrefix + formatSymbol(symbol))
}

func formatBridgeConfigApplyKey(id string) []byte {
	return []byte(bridgeConfigApplyKeyPrefix + strings.ToLower(id))
}

// bridgePendingConfig is the executor-private record of a governance change that loosens a
// protection and therefore waits for bridgeConfigTimelockBlocks. It is never part of the wire
// contract. Until ActivationHeight the previously effective config stays in force.
type bridgePendingConfig struct {
	Snapshot         []byte `protobuf:"bytes,1,opt,name=snapshot,proto3"`
	ActivationHeight int64  `protobuf:"varint,2,opt,name=activationHeight,proto3"`
	ApplyID          string `protobuf:"bytes,3,opt,name=applyId,proto3"`
	// Cancelled marks a scheduled loosening superseded by a tightening approval. Cancelled
	// records are ignored by readers (never applied) and overwritten by a later scheduling;
	// StateDB has no delete, so the tombstone is an explicit non-empty state.
	Cancelled bool `protobuf:"varint,4,opt,name=cancelled,proto3"`
}

func (m *bridgePendingConfig) Reset()         { *m = bridgePendingConfig{} }
func (m *bridgePendingConfig) String() string { return proto.CompactTextString(m) }
func (*bridgePendingConfig) ProtoMessage()    {}

func formatBridgeConfigPendingKey(symbol string) []byte {
	if symbol == "" {
		return []byte(bridgeConfigPendingKeyPrefix + bridgeConfigGlobalSuffix)
	}
	return []byte(bridgeConfigPendingKeyPrefix + formatSymbol(symbol))
}

// bridgeWindowCounter is the value stored in a fixed rolling-window slot. The stored bucket
// number lets readers detect a stale value left in the slot by an earlier 24h cycle. It is
// executor-private state and never crosses the transaction boundary.
type bridgeWindowCounter struct {
	Bucket int64 `protobuf:"varint,1,opt,name=bucket,proto3"`
	Amount int64 `protobuf:"varint,2,opt,name=amount,proto3"`
}

func (m *bridgeWindowCounter) Reset()         { *m = bridgeWindowCounter{} }
func (m *bridgeWindowCounter) String() string { return proto.CompactTextString(m) }
func (*bridgeWindowCounter) ProtoMessage()    {}

// bridgeWindowSlot maps an hourly bucket onto one of the fixed 24 ring slots.
func bridgeWindowSlot(bucket int64) int64 {
	slot := bucket % h24WindowBuckets
	if slot < 0 {
		slot += h24WindowBuckets
	}
	return slot
}

// formatBridgeWindowKey indexes one of the fixed 24 hourly counter slots for (symbol,
// direction). The key only carries (bucket % 24); the bucket number itself lives in the value
// (bridgeWindowCounter) so a slot reused by a later day is recognised as stale by readers.
func formatBridgeWindowKey(symbol string, kind bridgeWindowKind, bucket int64) []byte {
	return []byte(fmt.Sprintf("%s%s-%c-%02d", bridgeWindowKeyPrefix, formatSymbol(symbol), byte(kind),
		bridgeWindowSlot(bucket)))
}

// bridgeWindowBucket maps a block height onto an hourly bucket.
func bridgeWindowBucket(height int64) int64 {
	if height < 0 {
		return 0
	}
	return height / blocksPerHour
}

// loadBridgeConfig reads an effective config record. A missing record is reported as
// (nil, nil): "not configured" means "no restriction", not an error. A scheduled loosening
// replaces the stored record once its activation height has been reached.
func (r *rgbx) loadBridgeConfig(symbol string) (*rtypes.BridgeConfigApply, error) {
	cfg, err := r.loadBridgeConfigRecord(symbol)
	if err != nil {
		return nil, err
	}
	if r.GetStateDB() == nil {
		return cfg, nil
	}
	pending, err := r.activatedBridgePending(symbol)
	if err != nil {
		return nil, err
	}
	if pending != nil {
		activated := &rtypes.BridgeConfigApply{}
		if err = types.Decode(pending.Snapshot, activated); err != nil {
			elog.Error("loadBridgeConfig decode activated pending config", "symbol", symbol, "err", err)
			return nil, err
		}
		return activated, nil
	}
	return cfg, nil
}

// activatedBridgePending returns the scheduled loosening once its activation height has been
// reached at the current block height, and nil while it is missing, cancelled or still waiting.
func (r *rgbx) activatedBridgePending(symbol string) (*bridgePendingConfig, error) {
	if r.GetStateDB() == nil {
		return nil, nil
	}
	pending, err := r.loadBridgePendingConfig(symbol)
	if err != nil || pending == nil {
		return nil, err
	}
	if r.GetHeight() < pending.ActivationHeight {
		return nil, nil
	}
	return pending, nil
}

// effectiveBridgeConfig returns the merged config the executor enforces for symbol
// (global record merged with the asset record). An empty symbol returns the global record.
func (r *rgbx) effectiveBridgeConfig(symbol string) (*rtypes.BridgeConfigApply, error) {
	global, err := r.loadBridgeConfig("")
	if err != nil {
		return nil, err
	}
	if symbol == "" {
		if global == nil {
			return &rtypes.BridgeConfigApply{}, nil
		}
		return global, nil
	}
	asset, err := r.loadBridgeConfig(symbol)
	if err != nil {
		return nil, err
	}
	return mergeEffectiveBridgeConfig(global, asset), nil
}

// withdrawFeeRateCap returns the effective BTC fee-rate cap (sat/vB) for a symbol: the
// governance-set withdrawMaxFeeRateSatPerVbyte when configured, otherwise the hard cap.
func (r *rgbx) withdrawFeeRateCap(symbol string) (int64, error) {
	cfg, err := r.effectiveBridgeConfig(symbol)
	if err != nil {
		return 0, err
	}
	cap := maxBtcFeeRate
	if cfg != nil {
		if configured := int64(cfg.GetWithdrawMaxFeeRateSatPerVbyte()); configured > 0 && configured < cap {
			cap = configured
		}
	}
	return cap, nil
}

// loadBridgeConfigRecord reads the stored (currently effective) config, ignoring scheduled
// changes. Both spellings of an asset symbol are accepted (exact first); see symbolSpellings.
func (r *rgbx) loadBridgeConfigRecord(symbol string) (*rtypes.BridgeConfigApply, error) {
	if r.GetStateDB() == nil {
		return nil, nil
	}
	_, value, err := readSymbolRecord(r.GetStateDB(), formatBridgeConfigKey, symbol)
	if errors.Is(err, types.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	cfg := &rtypes.BridgeConfigApply{}
	if err = types.Decode(value, cfg); err != nil {
		elog.Error("loadBridgeConfig decode", "symbol", symbol, "err", err)
		return nil, err
	}
	return cfg, nil
}

// readBridgePendingConfig reads the raw pending-config record (both spellings accepted),
// including cancelled records. A missing record returns (nil, nil).
func (r *rgbx) readBridgePendingConfig(symbol string) (*bridgePendingConfig, error) {
	if r.GetStateDB() == nil {
		return nil, nil
	}
	_, value, err := readSymbolRecord(r.GetStateDB(), formatBridgeConfigPendingKey, symbol)
	if errors.Is(err, types.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	pending := &bridgePendingConfig{}
	if err = types.Decode(value, pending); err != nil {
		elog.Error("readBridgePendingConfig decode", "symbol", symbol, "err", err)
		return nil, err
	}
	return pending, nil
}

// loadBridgePendingConfig reads a scheduled loosening, if any (both spellings accepted).
// Cancelled records are ignored: they no longer schedule anything.
func (r *rgbx) loadBridgePendingConfig(symbol string) (*bridgePendingConfig, error) {
	pending, err := r.readBridgePendingConfig(symbol)
	if err != nil || pending == nil || pending.Cancelled {
		return nil, err
	}
	return pending, nil
}

// loadBridgeWindowCounter reads one hourly bucket; a missing bucket counts as zero. The slot
// holds a bucket number: if it belongs to a different (older) bucket, the slot is stale and
// reads as zero. This is how the 24 fixed slots preserve the rolling-window boundary semantics.
func (r *rgbx) loadBridgeWindowCounter(symbol string, kind bridgeWindowKind, bucket int64) (int64, error) {
	if r.GetStateDB() == nil || bucket < 0 {
		return 0, nil
	}
	value, err := r.GetStateDB().Get(formatBridgeWindowKey(symbol, kind, bucket))
	if errors.Is(err, types.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	counter := &bridgeWindowCounter{}
	if err = types.Decode(value, counter); err != nil {
		elog.Error("loadBridgeWindowCounter decode", "symbol", symbol, "bucket", bucket, "err", err)
		return 0, err
	}
	if counter.Bucket != bucket {
		return 0, nil
	}
	return counter.Amount, nil
}

// bumpBridgeWindowCounter returns the receipt KV that adds amount to the current bucket.
func (r *rgbx) bumpBridgeWindowCounter(symbol string, kind bridgeWindowKind, amount int64) (*types.KeyValue, error) {
	bucket := bridgeWindowBucket(r.GetHeight())
	current, err := r.loadBridgeWindowCounter(symbol, kind, bucket)
	if err != nil {
		return nil, err
	}
	return &types.KeyValue{
		Key:   formatBridgeWindowKey(symbol, kind, bucket),
		Value: types.Encode(&bridgeWindowCounter{Bucket: bucket, Amount: current + amount}),
	}, nil
}

// bridgeLimitSymbol returns the canonical spelling used for the bridge-limit state keys
// (config record, rolling counters). Registered assets resolve to the symbol stored in their
// CrossChainInfo record, so the original and mapped spellings share one counter.
//
// An unregistered symbol keeps its formatSymbol spelling: these checks deliberately run before
// the action's registration check so that a paused bridge still reports the pause, and a
// transaction whose asset was never registered is rejected by the action boundary before it can
// touch consensus state anyway.
func (r *rgbx) bridgeLimitSymbol(symbol string) string {
	if canonical, err := r.canonicalCrossChainSymbol(symbol); err == nil {
		return canonical
	}
	return formatSymbol(symbol)
}

// exceedsLimit reports whether existing+amount goes over limit. limit <= 0 means unlimited.
// The comparison is written to avoid overflowing int64 for absurd accumulations.
func exceedsLimit(existing, amount, limit int64) bool {
	if limit <= 0 {
		return false
	}
	if existing >= limit {
		return amount > 0
	}
	return amount > limit-existing
}

// checkBridgeConfigApply validates the payload shape and the referenced asset.
//
// An empty asset symbol is the global record: it may only carry the switches, shared knobs
// and the large-deposit parameters, so the numeric per-asset limits must be zero and the
// per-asset RGB20 fee table must be empty. A non-empty symbol must name an already registered
// cross-chain asset (CommitDKG).
func (r *rgbx) checkBridgeConfigApply(apply *rtypes.BridgeConfigApply) error {
	if apply == nil {
		return ErrInvalidBridgeConfig
	}
	if err := checkBridgeConfigFieldMask(apply.GetFields()); err != nil {
		return err
	}
	// The fee-rate cap and the conservative transaction size are shared by both payment
	// channels, so they are validated on every record. 0 means "not configured", which keeps
	// pre-existing full-snapshot callers (who cannot know these fields) valid; a configured
	// value must be non-zero and within the executor's hard bounds.
	if apply.GetWithdrawMaxFeeRateSatPerVbyte() > uint32(maxBtcFeeRate) {
		elog.Error("checkBridgeConfigApply withdraw fee rate cap out of range",
			"symbol", apply.GetAssetSymbol(), "cap", apply.GetWithdrawMaxFeeRateSatPerVbyte(),
			"max", maxBtcFeeRate)
		return ErrInvalidBridgeConfig
	}
	if apply.GetRgb20WithdrawFeeLockVbytes() > maxRgb20WithdrawFeeLockVbytes {
		elog.Error("checkBridgeConfigApply rgb20 lock vbytes out of range",
			"symbol", apply.GetAssetSymbol(), "vbytes", apply.GetRgb20WithdrawFeeLockVbytes(),
			"max", maxRgb20WithdrawFeeLockVbytes)
		return ErrInvalidBridgeConfig
	}
	// The global record never carries the RGB20 fee table: enforcement and the effective
	// query only read per-asset fee tables, so accepting it would store a field nobody reads.
	if apply.GetAssetSymbol() == "" && len(apply.GetRgb20WithdrawFee()) > 0 {
		elog.Error("checkBridgeConfigApply global config with rgb20 withdraw fee table",
			"feeEntries", len(apply.GetRgb20WithdrawFee()))
		return ErrInvalidBridgeConfig
	}
	if err := r.checkRgb20WithdrawFees(apply.GetRgb20WithdrawFee()); err != nil {
		return err
	}
	if apply.GetMaxPerTx() < 0 || apply.GetMaxPerWindow1H() < 0 || apply.GetMaxPerWindow24H() < 0 ||
		apply.GetMaxMintPerWindow() < 0 || apply.GetLargeDepositThreshold() < 0 ||
		apply.GetLargeDepositExtraConfirmations() < 0 {
		elog.Error("checkBridgeConfigApply negative limit", "symbol", apply.GetAssetSymbol())
		return ErrInvalidBridgeConfig
	}
	if apply.GetAssetSymbol() == "" {
		if apply.GetMaxPerTx() != 0 || apply.GetMaxPerWindow1H() != 0 ||
			apply.GetMaxPerWindow24H() != 0 || apply.GetMaxMintPerWindow() != 0 {
			elog.Error("checkBridgeConfigApply global config with numeric limits",
				"maxPerTx", apply.GetMaxPerTx(), "maxPerWindow1h", apply.GetMaxPerWindow1H(),
				"maxPerWindow24h", apply.GetMaxPerWindow24H(), "maxMintPerWindow", apply.GetMaxMintPerWindow())
			return ErrInvalidBridgeConfig
		}
		return nil
	}
	if !isValidSymbolCharset(apply.GetAssetSymbol()) {
		elog.Error("checkBridgeConfigApply invalid symbol", "symbol", apply.GetAssetSymbol())
		return ErrInvalidAssetSymbol
	}
	if _, err := r.getCrossChainInfo(apply.GetAssetSymbol()); err != nil {
		elog.Error("checkBridgeConfigApply asset not registered", "symbol", apply.GetAssetSymbol(), "err", err)
		return ErrGetCrossChainInfo
	}
	return nil
}

// checkBridgeConfigFieldMask rejects any unknown field name in an apply's mask. An unknown
// name rejects the whole apply instead of being ignored: silently dropping it would let a
// proposer believe a field was changed when it was not.
func checkBridgeConfigFieldMask(fields []string) error {
	for _, name := range fields {
		if _, ok := bridgeConfigMaskedFields[name]; !ok {
			elog.Error("checkBridgeConfigApply unknown field in mask", "field", name)
			return ErrInvalidBridgeConfig
		}
	}
	return nil
}

// checkRgb20WithdrawFees validates the per-asset RGB20 fixed-fee table. Each symbol must be
// a registered cross-chain asset of kind RGB20 (a missing registration is rejected rather
// than assumed), fees are non-negative (0 is legal) and duplicate symbols are rejected after
// normalization, so "usdt" cannot shadow "USDT".
func (r *rgbx) checkRgb20WithdrawFees(fees []*rtypes.Rgb20WithdrawFee) error {
	seen := make(map[string]struct{}, len(fees))
	for _, fee := range fees {
		if fee == nil {
			elog.Error("checkBridgeConfigApply nil rgb20 withdraw fee entry")
			return ErrInvalidBridgeConfig
		}
		symbol := fee.GetSymbol()
		if !isValidSymbolCharset(symbol) {
			elog.Error("checkBridgeConfigApply invalid rgb20 fee symbol", "symbol", symbol)
			return ErrInvalidAssetSymbol
		}
		normalized := formatSymbol(symbol)
		if _, dup := seen[normalized]; dup {
			elog.Error("checkBridgeConfigApply duplicate rgb20 fee symbol", "symbol", normalized)
			return ErrInvalidBridgeConfig
		}
		seen[normalized] = struct{}{}
		if fee.GetFeeMinUnits() < 0 {
			elog.Error("checkBridgeConfigApply negative rgb20 fee", "symbol", symbol,
				"fee", fee.GetFeeMinUnits())
			return ErrInvalidBridgeConfig
		}
		info, err := r.getCrossChainInfo(symbol)
		if err != nil {
			elog.Error("checkBridgeConfigApply rgb20 fee asset not registered",
				"symbol", symbol, "err", err)
			return ErrGetCrossChainInfo
		}
		if !rtypes.IsRgb20CrossChainAsset(info) {
			elog.Error("checkBridgeConfigApply rgb20 fee asset kind mismatch",
				"symbol", symbol, "assetKind", info.GetAssetKind())
			return ErrInvalidAssetKind
		}
	}
	return nil
}

// canonicalizeBridgeConfigSymbols maps the spellings of the apply's asset (and of every RGB20
// fee entry) onto the spelling the asset is registered under, so a proposal made with the
// mapped symbol (XBTC) and one made with the original (BTC) address the same record. The apply
// is cloned; the caller's payload is not mutated. Validation has already established that every
// referenced asset exists.
func (r *rgbx) canonicalizeBridgeConfigSymbols(apply *rtypes.BridgeConfigApply) (*rtypes.BridgeConfigApply, error) {
	if apply.GetAssetSymbol() == "" && len(apply.GetRgb20WithdrawFee()) == 0 {
		return apply, nil
	}
	out := proto.Clone(apply).(*rtypes.BridgeConfigApply)
	resolve := func(symbol string) (string, error) {
		matched, _, err := readSymbolRecord(r.GetStateDB(), formatCrossChainInfoKey, symbol)
		if err != nil {
			return "", err
		}
		// Keep the caller's spelling when it is already the registered one (so "usdt" stays
		// "usdt"); only replace a mapped spelling with the record's original. The stored key is
		// case-normalized either way, so both spellings address the same record.
		if formatSymbol(symbol) == matched {
			return symbol, nil
		}
		return matched, nil
	}
	if out.GetAssetSymbol() != "" {
		symbol, err := resolve(out.GetAssetSymbol())
		if err != nil {
			return nil, err
		}
		out.AssetSymbol = symbol
	}
	for _, fee := range out.GetRgb20WithdrawFee() {
		symbol, err := resolve(fee.GetSymbol())
		if err != nil {
			return nil, err
		}
		fee.Symbol = symbol
	}
	return out, nil
}

// mergeBridgeConfig returns the config that should become effective when src is applied on
// top of base. An empty mask is a full replacement (the historical behaviour); a non-empty
// mask copies only the named fields and keeps every other value from base. List-valued
// fields are replaced wholesale. The mask is never persisted in the effective config.
func mergeBridgeConfig(base, src *rtypes.BridgeConfigApply) *rtypes.BridgeConfigApply {
	// Clone rather than copy by value: generated protobuf structs embed a mutex and must
	// never be copied with a struct assignment.
	if len(src.GetFields()) == 0 {
		merged := proto.Clone(src).(*rtypes.BridgeConfigApply)
		merged.Fields = nil
		// A first record created by a full snapshot has no mask to say whether the unset
		// limitsEnabled bool means "off" or was simply omitted. Fail safe: creating a record
		// must not silently disable numeric limits; disabling requires an explicit masked
		// apply naming limitsEnabled.
		if base == nil && !merged.LimitsEnabled {
			merged.LimitsEnabled = true
		}
		return merged
	}
	merged := &rtypes.BridgeConfigApply{}
	if base != nil {
		merged = proto.Clone(base).(*rtypes.BridgeConfigApply)
	}
	merged.AssetSymbol = src.GetAssetSymbol()
	merged.Fields = nil
	// Creating a record with a mask must not read an unlisted limitsEnabled as "off": the
	// zero value of the bool would silently switch numeric limits off for an asset whose
	// record (or global master switch) is being created. Default it on unless the mask names
	// the field explicitly.
	if base == nil && !bridgeConfigMaskNames(src.GetFields(), rtypes.BridgeConfigFieldLimitsEnabled) {
		merged.LimitsEnabled = true
	}
	for _, name := range src.GetFields() {
		if set, ok := bridgeConfigMaskedFields[name]; ok {
			set(merged, src)
		}
	}
	return merged
}

// bridgeConfigMaskNames reports whether name is present in a field mask.
func bridgeConfigMaskNames(fields []string, name string) bool {
	for _, field := range fields {
		if field == name {
			return true
		}
	}
	return false
}

// bridgeConfigTightens reports whether every difference between base and next makes the
// bridge more conservative. It is deliberately strict: a change that loosens any field, or
// whose direction is ambiguous, is not a tightening and must wait out the timelock.
//
// base == nil is the bootstrap case (the first config ever): it applies immediately, since
// there is no previously granted protection to take away.
func bridgeConfigTightens(base, next *rtypes.BridgeConfigApply) bool {
	if base == nil {
		return true
	}
	// Pause flags: turning a pause on is tightening; turning it off is loosening.
	if base.GetPauseDeposit() != next.GetPauseDeposit() && !next.GetPauseDeposit() {
		return false
	}
	if base.GetPauseWithdraw() != next.GetPauseWithdraw() && !next.GetPauseWithdraw() {
		return false
	}
	// Enabling numeric limits is tightening; disabling them is loosening.
	if base.GetLimitsEnabled() != next.GetLimitsEnabled() && !next.GetLimitsEnabled() {
		return false
	}
	// Upper bounds: a positive limit below the old one (or under "unlimited") is tighter.
	for _, pair := range []struct{ old, next int64 }{
		{base.GetMaxPerTx(), next.GetMaxPerTx()},
		{base.GetMaxPerWindow1H(), next.GetMaxPerWindow1H()},
		{base.GetMaxPerWindow24H(), next.GetMaxPerWindow24H()},
		{base.GetMaxMintPerWindow(), next.GetMaxMintPerWindow()},
		{base.GetLargeDepositThreshold(), next.GetLargeDepositThreshold()},
	} {
		if pair.old == pair.next {
			continue
		}
		if !(pair.next > 0 && (pair.old <= 0 || pair.next < pair.old)) {
			return false
		}
	}
	// Extra confirmations for large deposits: raising them is tighter.
	if next.GetLargeDepositExtraConfirmations() < base.GetLargeDepositExtraConfirmations() {
		return false
	}
	// Fee-rate cap: a tighter (lower, but configured) cap is protective.
	if oldCap, newCap := base.GetWithdrawMaxFeeRateSatPerVbyte(), next.GetWithdrawMaxFeeRateSatPerVbyte(); oldCap != newCap {
		if !(newCap > 0 && (oldCap == 0 || newCap < oldCap)) {
			return false
		}
	}
	// RGB20 lock size: locking more xBTC per withdrawal is more conservative.
	if oldLock, newLock := base.GetRgb20WithdrawFeeLockVbytes(), next.GetRgb20WithdrawFeeLockVbytes(); oldLock != newLock {
		if !(newLock > 0 && (oldLock == 0 || newLock > oldLock)) {
			return false
		}
	}
	return rgb20FeesTighten(base.GetRgb20WithdrawFee(), next.GetRgb20WithdrawFee())
}

// rgb20FeesTighten reports whether the new fee table charges at least as much as the old one.
// Removing a symbol's fee (or dropping the whole entry) is loosening.
func rgb20FeesTighten(oldFees, newFees []*rtypes.Rgb20WithdrawFee) bool {
	oldBySymbol := make(map[string]int64, len(oldFees))
	for _, fee := range oldFees {
		if fee != nil {
			oldBySymbol[formatSymbol(fee.GetSymbol())] = fee.GetFeeMinUnits()
		}
	}
	seen := make(map[string]struct{}, len(newFees))
	for _, fee := range newFees {
		if fee == nil {
			return false
		}
		symbol := formatSymbol(fee.GetSymbol())
		seen[symbol] = struct{}{}
		if fee.GetFeeMinUnits() < oldBySymbol[symbol] {
			return false
		}
	}
	for symbol := range oldBySymbol {
		if _, ok := seen[symbol]; !ok {
			return false
		}
	}
	return true
}

// checkBridgeConfigApprove performs the cheap payload checks. The autonomy approval state and
// the record status check happen in Exec (they read state that may change between CheckTx and
// block execution).
func (r *rgbx) checkBridgeConfigApprove(approve *rtypes.BridgeConfigApprove) error {
	if approve == nil || approve.GetApplyConfigId() == "" || approve.GetAutonomyItemId() == "" {
		return ErrInvalidBridgeConfig
	}
	return nil
}

// normalizeBridgeConfigApplyID validates an apply id (hex, optional 0x/0X prefix) and returns
// its canonical lower-case bare hex form, which is also the apply record key suffix. Prefix
// stripping and lowercasing share normalizeAutonomyID so CLI and chain accept the same shapes.
func normalizeBridgeConfigApplyID(id string) (string, error) {
	id = normalizeAutonomyID(id)
	if id == "" {
		return "", ErrInvalidBridgeConfig
	}
	if _, err := hex.DecodeString(id); err != nil {
		return "", ErrInvalidBridgeConfig
	}
	return id, nil
}

// Exec_BridgeConfigApply stores a complete snapshot as a pending record keyed by this
// transaction hash. Nothing becomes effective here; bridgeConfigApprove is required.
func (r *rgbx) Exec_BridgeConfigApply(apply *rtypes.BridgeConfigApply, tx *types.Transaction, _ int) (*types.Receipt, error) {
	if err := r.checkBridgeConfigApply(apply); err != nil {
		return nil, err
	}
	apply, err := r.canonicalizeBridgeConfigSymbols(apply)
	if err != nil {
		elog.Error("Exec_BridgeConfigApply canonicalize symbols", "symbol", apply.GetAssetSymbol(), "err", err)
		return nil, err
	}
	id := hex.EncodeToString(tx.Hash())
	key := formatBridgeConfigApplyKey(id)
	if r.GetStateDB() != nil {
		if _, err := r.GetStateDB().Get(key); !errors.Is(err, types.ErrNotFound) {
			elog.Error("Exec_BridgeConfigApply duplicate apply record", "applyId", id, "err", err)
			return nil, ErrBridgeConfigApplyExists
		}
	}
	record := &bridgeConfigRecord{
		Snapshot: types.Encode(apply),
		Status:   bridgeConfigStatusApply,
		Proposer: tx.From(),
		Height:   r.GetHeight(),
	}
	elog.Info("Exec_BridgeConfigApply pending", "applyId", id, "symbol", apply.GetAssetSymbol(),
		"proposer", tx.From(), "height", r.GetHeight())
	return &types.Receipt{
		Ty: types.ExecOk,
		KV: []*types.KeyValue{{Key: key, Value: types.Encode(record)}},
	}, nil
}

// Exec_BridgeConfigApprove checks the autonomy item in consensus state for an approved
// (itemId, applyId) pair and, only on success, promotes the stored snapshot to the effective
// config state.
func (r *rgbx) Exec_BridgeConfigApprove(approve *rtypes.BridgeConfigApprove, _ *types.Transaction, _ int) (*types.Receipt, error) {
	if err := r.checkBridgeConfigApprove(approve); err != nil {
		return nil, err
	}
	id, err := normalizeBridgeConfigApplyID(approve.GetApplyConfigId())
	if err != nil {
		elog.Error("Exec_BridgeConfigApprove invalid apply id", "applyId", approve.GetApplyConfigId())
		return nil, err
	}
	recordKey := formatBridgeConfigApplyKey(id)
	if r.GetStateDB() == nil {
		return nil, ErrBridgeConfigApplyNotExist
	}
	value, err := r.GetStateDB().Get(recordKey)
	if errors.Is(err, types.ErrNotFound) {
		elog.Error("Exec_BridgeConfigApprove apply record not found", "applyId", id)
		return nil, ErrBridgeConfigApplyNotExist
	}
	if err != nil {
		elog.Error("Exec_BridgeConfigApprove read apply record", "applyId", id, "err", err)
		return nil, err
	}
	record := &bridgeConfigRecord{}
	if err = types.Decode(value, record); err != nil {
		elog.Error("Exec_BridgeConfigApprove decode apply record", "applyId", id, "err", err)
		return nil, err
	}
	if record.Status != bridgeConfigStatusApply {
		elog.Error("Exec_BridgeConfigApprove apply record not pending", "applyId", id, "status", record.Status)
		return nil, ErrBridgeConfigNotPending
	}
	// Read the autonomy approval from the executing block's statedb: QueryChain resolves
	// against the node tip, so block validity would depend on when a node validates.
	if err = checkAutonomyApprovedItem(r.GetStateDB(), approve.GetAutonomyItemId(), id); err != nil {
		elog.Error("Exec_BridgeConfigApprove autonomy approval", "applyId", id,
			"itemId", approve.GetAutonomyItemId(), "err", err)
		return nil, err
	}
	snapshot := &rtypes.BridgeConfigApply{}
	if err = types.Decode(record.Snapshot, snapshot); err != nil {
		elog.Error("Exec_BridgeConfigApprove decode snapshot", "applyId", id, "err", err)
		return nil, err
	}
	// A masked apply is merged with the config as it stands at approval time, not with the
	// one that existed when the apply was submitted: approval is when the change takes
	// effect, so fields the mask did not name keep their current (possibly newer) values.
	base, err := r.loadBridgeConfig(snapshot.GetAssetSymbol())
	if err != nil {
		elog.Error("Exec_BridgeConfigApprove load effective config", "applyId", id, "err", err)
		return nil, err
	}
	effective := mergeBridgeConfig(base, snapshot)
	// The snapshot was validated at apply time; re-run the shape check on the merged result
	// so a corrupt record can never promote a malformed config (cheap, and it keeps the
	// invariant local).
	if err = r.checkBridgeConfigApply(effective); err != nil {
		return nil, err
	}
	symbol := effective.GetAssetSymbol()
	record.Status = bridgeConfigStatusApproved
	recordKV := &types.KeyValue{Key: recordKey, Value: types.Encode(record)}
	pendingKey := formatBridgeConfigPendingKey(symbol)
	pendingRecord, err := r.readBridgePendingConfig(symbol)
	if err != nil {
		return nil, err
	}
	activatedPending := pendingRecord != nil && !pendingRecord.Cancelled &&
		r.GetHeight() >= pendingRecord.ActivationHeight
	// Classify the change by the merged configs the executor actually enforces: inherited
	// global values (shared knobs, master limits switch, pause flags) count on both sides.
	// For the global record, compare its raw values; on first creation the implicit old
	// global had limits enabled (a missing global record does not disable asset limits).
	var baseEff, nextEff *rtypes.BridgeConfigApply
	if symbol == "" {
		nextEff = effective
		if base != nil {
			baseEff = base
		} else {
			baseEff = &rtypes.BridgeConfigApply{LimitsEnabled: true}
		}
	} else {
		global, err := r.loadBridgeConfig("")
		if err != nil {
			elog.Error("Exec_BridgeConfigApprove load global config", "applyId", id, "err", err)
			return nil, err
		}
		baseEff = mergeEffectiveBridgeConfig(global, base)
		nextEff = mergeEffectiveBridgeConfig(global, effective)
	}
	if bridgeConfigTightens(baseEff, nextEff) {
		// Tightening (or the bootstrap config) applies now. It also cancels a loosening that
		// was waiting out its timelock: a protective vote supersedes a pending relaxation.
		// base already includes an activated pending snapshot, so writing effective keeps the
		// activated values that the cancellation tombstone stops loadBridgeConfig from reading.
		elog.Info("Exec_BridgeConfigApprove approved", "applyId", id, "itemId", approve.GetAutonomyItemId(),
			"symbol", symbol, "limitsEnabled", effective.GetLimitsEnabled(),
			"pauseDeposit", effective.GetPauseDeposit(), "pauseWithdraw", effective.GetPauseWithdraw(),
			"activationHeight", r.GetHeight())
		kvs := []*types.KeyValue{
			recordKV,
			{Key: formatBridgeConfigKey(symbol), Value: types.Encode(effective)},
		}
		// Cancel any scheduled loosening with an explicit cancelled record (StateDB has no
		// delete semantics; a nil-value write would leave the old loosening readable).
		if pendingRecord != nil && !pendingRecord.Cancelled {
			cancelled := *pendingRecord
			cancelled.Cancelled = true
			kvs = append(kvs, &types.KeyValue{Key: pendingKey, Value: types.Encode(&cancelled)})
		}
		return &types.Receipt{Ty: types.ExecOk, KV: kvs}, nil
	}
	kvs := []*types.KeyValue{recordKV}
	// Materialize an activated pending snapshot into the effective key before the pending slot
	// is replaced, so it stays in force once the slot no longer points at it.
	if activatedPending {
		kvs = append(kvs, &types.KeyValue{Key: formatBridgeConfigKey(symbol), Value: types.Encode(base)})
	}
	scheduled := effective
	// A loosening approved while an earlier loosening is still waiting out its timelock must
	// compose with it instead of dropping its fields when the single pending slot is replaced.
	if pendingRecord != nil && !pendingRecord.Cancelled && !activatedPending {
		earlier := &rtypes.BridgeConfigApply{}
		if err = types.Decode(pendingRecord.Snapshot, earlier); err != nil {
			elog.Error("Exec_BridgeConfigApprove decode pending snapshot", "applyId", pendingRecord.ApplyID, "err", err)
			return nil, err
		}
		scheduled = mergeBridgeConfig(earlier, snapshot)
		scheduled.Fields = nil
		if err = r.checkBridgeConfigApply(scheduled); err != nil {
			return nil, err
		}
	}
	activation := r.GetHeight() + bridgeConfigTimelockBlocks
	pending := &bridgePendingConfig{
		Snapshot:         types.Encode(scheduled),
		ActivationHeight: activation,
		ApplyID:          id,
	}
	elog.Info("Exec_BridgeConfigApprove scheduled loosening after timelock", "applyId", id,
		"itemId", approve.GetAutonomyItemId(), "symbol", symbol,
		"activationHeight", activation)
	kvs = append(kvs, &types.KeyValue{Key: pendingKey, Value: types.Encode(pending)})
	return &types.Receipt{Ty: types.ExecOk, KV: kvs}, nil
}

// numericLimitsEnabled decides whether an asset's numeric limits apply. The asset record's
// own switch must be on; if a global record exists, its switch is the master kill switch.
// A missing global record is not "switched off" — it simply was never configured — so an
// asset record can carry limits on its own.
func numericLimitsEnabled(global, cfg *rtypes.BridgeConfigApply) bool {
	if cfg == nil || !cfg.GetLimitsEnabled() {
		return false
	}
	return global == nil || global.GetLimitsEnabled()
}

// checkWithdrawBridgeConfig applies the effective bridge config to a Withdraw action.
// Pause flags are independent of the numeric switches.
func (r *rgbx) checkWithdrawBridgeConfig(withdraw *rtypes.WithdrawAsset) error {
	global, err := r.loadBridgeConfig("")
	if err != nil {
		return err
	}
	if global != nil && global.GetPauseWithdraw() {
		elog.Error("checkWithdrawBridgeConfig withdrawals paused")
		return ErrBridgeWithdrawPaused
	}
	symbol := r.bridgeLimitSymbol(withdraw.GetAssetSymbol())
	// An empty symbol is the global record itself; it never carries per-asset limits.
	if symbol == "" {
		return nil
	}
	cfg, err := r.loadBridgeConfig(symbol)
	if err != nil {
		return err
	}
	// An emergency brake may be approved globally or for a single asset; either one rejects.
	if cfg != nil && cfg.GetPauseWithdraw() {
		elog.Error("checkWithdrawBridgeConfig asset withdrawals paused", "symbol", symbol)
		return ErrBridgeWithdrawPaused
	}
	if !numericLimitsEnabled(global, cfg) {
		return nil
	}
	amount := withdraw.GetAmount()
	if cfg.GetMaxPerTx() > 0 && amount > cfg.GetMaxPerTx() {
		elog.Error("checkWithdrawBridgeConfig max per tx exceeded", "symbol", symbol,
			"amount", amount, "maxPerTx", cfg.GetMaxPerTx())
		return ErrBridgeWithdrawLimitExceeded
	}
	bucket := bridgeWindowBucket(r.GetHeight())
	if cfg.GetMaxPerWindow1H() > 0 {
		used, err := r.loadBridgeWindowCounter(symbol, bridgeWindowWithdraw, bucket)
		if err != nil {
			return err
		}
		if exceedsLimit(used, amount, cfg.GetMaxPerWindow1H()) {
			elog.Error("checkWithdrawBridgeConfig 1h window exceeded", "symbol", symbol,
				"amount", amount, "used", used, "limit", cfg.GetMaxPerWindow1H())
			return ErrBridgeWithdrawLimitExceeded
		}
	}
	if cfg.GetMaxPerWindow24H() > 0 {
		var used int64
		for i := int64(0); i < h24WindowBuckets; i++ {
			counter, err := r.loadBridgeWindowCounter(symbol, bridgeWindowWithdraw, bucket-i)
			if err != nil {
				return err
			}
			used += counter
		}
		if exceedsLimit(used, amount, cfg.GetMaxPerWindow24H()) {
			elog.Error("checkWithdrawBridgeConfig 24h window exceeded", "symbol", symbol,
				"amount", amount, "used", used, "limit", cfg.GetMaxPerWindow24H())
			return ErrBridgeWithdrawLimitExceeded
		}
	}
	return nil
}

// withdrawWindowKV returns the KV that accounts a successful withdrawal against the rolling
// window, or nil when no window limit is active. Called from Exec_Withdraw after the lock
// transfer succeeded, so the counter and the lock roll back together.
func (r *rgbx) withdrawWindowKV(withdraw *rtypes.WithdrawAsset) (*types.KeyValue, error) {
	global, err := r.loadBridgeConfig("")
	if err != nil {
		return nil, err
	}
	symbol := r.bridgeLimitSymbol(withdraw.GetAssetSymbol())
	if symbol == "" {
		return nil, nil
	}
	cfg, err := r.loadBridgeConfig(symbol)
	if err != nil {
		return nil, err
	}
	if !numericLimitsEnabled(global, cfg) {
		return nil, nil
	}
	// maxPerTx needs no counter; only the rolling windows do.
	if cfg.GetMaxPerWindow1H() <= 0 && cfg.GetMaxPerWindow24H() <= 0 {
		return nil, nil
	}
	return r.bumpBridgeWindowCounter(symbol, bridgeWindowWithdraw, withdraw.GetAmount())
}

// checkDepositPaused rejects deposits while the emergency brake is engaged, globally or for
// this asset.
func (r *rgbx) checkDepositPaused(deposit *rtypes.DepositAsset) error {
	global, err := r.loadBridgeConfig("")
	if err != nil {
		return err
	}
	if global != nil && global.GetPauseDeposit() {
		elog.Error("checkDeposit bridge deposits paused")
		return ErrBridgeDepositPaused
	}
	symbol := r.bridgeLimitSymbol(deposit.GetAssetSymbol())
	if symbol == "" {
		return nil
	}
	cfg, err := r.loadBridgeConfig(symbol)
	if err != nil {
		return err
	}
	if cfg != nil && cfg.GetPauseDeposit() {
		elog.Error("checkDeposit asset deposits paused", "symbol", symbol)
		return ErrBridgeDepositPaused
	}
	return nil
}

// depositExtraConfirmations returns the extra BTC confirmations a large deposit must wait
// for on top of the base count. 0 means the base count is enough.
//
// This delay lives on the deposit side on purpose: minting is a consensus action, so the
// chain can enforce it. A withdrawal delay would have to be honoured by the bridge before it
// signs, which the chain cannot verify, so there is deliberately no withdrawal counterpart.
func (r *rgbx) depositExtraConfirmations(deposit *rtypes.DepositAsset) (int64, error) {
	symbol := r.bridgeLimitSymbol(deposit.GetAssetSymbol())
	if symbol == "" {
		return 0, nil
	}
	cfg, err := r.effectiveBridgeConfig(symbol)
	if err != nil {
		return 0, err
	}
	if cfg == nil || cfg.GetLargeDepositExtraConfirmations() <= 0 {
		return 0, nil
	}
	if cfg.GetLargeDepositThreshold() <= 0 || deposit.GetAmount() < cfg.GetLargeDepositThreshold() {
		return 0, nil
	}
	return cfg.GetLargeDepositExtraConfirmations(), nil
}

// checkDepositMintLimit enforces maxMintPerWindow for the asset.
func (r *rgbx) checkDepositMintLimit(deposit *rtypes.DepositAsset) error {
	global, err := r.loadBridgeConfig("")
	if err != nil {
		return err
	}
	symbol := r.bridgeLimitSymbol(deposit.GetAssetSymbol())
	if symbol == "" {
		return nil
	}
	cfg, err := r.loadBridgeConfig(symbol)
	if err != nil {
		return err
	}
	if !numericLimitsEnabled(global, cfg) || cfg.GetMaxMintPerWindow() <= 0 {
		return nil
	}
	used, err := r.loadBridgeWindowCounter(symbol, bridgeWindowMint, bridgeWindowBucket(r.GetHeight()))
	if err != nil {
		return err
	}
	if exceedsLimit(used, deposit.GetAmount(), cfg.GetMaxMintPerWindow()) {
		elog.Error("checkDeposit mint window exceeded", "symbol", symbol,
			"amount", deposit.GetAmount(), "used", used, "limit", cfg.GetMaxMintPerWindow())
		return ErrBridgeMintLimitExceeded
	}
	return nil
}

// depositWindowKV accounts a successful mint against the rolling mint window, or nil when
// no mint limit is active.
func (r *rgbx) depositWindowKV(deposit *rtypes.DepositAsset) (*types.KeyValue, error) {
	global, err := r.loadBridgeConfig("")
	if err != nil {
		return nil, err
	}
	symbol := r.bridgeLimitSymbol(deposit.GetAssetSymbol())
	if symbol == "" {
		return nil, nil
	}
	cfg, err := r.loadBridgeConfig(symbol)
	if err != nil {
		return nil, err
	}
	if !numericLimitsEnabled(global, cfg) || cfg.GetMaxMintPerWindow() <= 0 {
		return nil, nil
	}
	return r.bumpBridgeWindowCounter(symbol, bridgeWindowMint, deposit.GetAmount())
}

// mergeEffectiveBridgeConfig merges the global and asset governance records the way
// enforcement does:
//   - numeric limits apply only when the asset switch is on and the global record does not
//     veto them (numericLimitsEnabled);
//   - pause flags are independent: either record pauses the direction;
//   - the shared knobs (BTC fee-rate cap, RGB20 lock size, large-deposit parameters) use the
//     asset record's configured value when non-zero, otherwise they fall back to the global
//     record;
//   - numeric limits and the RGB20 fee table come from the asset record.
//
// A nil asset is the "global only" case. The caller handles the empty (global) symbol itself,
// where the global record is the effective one rather than a master switch.
func mergeEffectiveBridgeConfig(global, asset *rtypes.BridgeConfigApply) *rtypes.BridgeConfigApply {
	merged := &rtypes.BridgeConfigApply{}
	if asset != nil {
		merged = proto.Clone(asset).(*rtypes.BridgeConfigApply)
	}
	merged.Fields = nil
	merged.LimitsEnabled = numericLimitsEnabled(global, asset)
	if global != nil {
		merged.PauseDeposit = merged.GetPauseDeposit() || global.GetPauseDeposit()
		merged.PauseWithdraw = merged.GetPauseWithdraw() || global.GetPauseWithdraw()
		if merged.GetWithdrawMaxFeeRateSatPerVbyte() == 0 {
			merged.WithdrawMaxFeeRateSatPerVbyte = global.GetWithdrawMaxFeeRateSatPerVbyte()
		}
		if merged.GetRgb20WithdrawFeeLockVbytes() == 0 {
			merged.Rgb20WithdrawFeeLockVbytes = global.GetRgb20WithdrawFeeLockVbytes()
		}
		if merged.GetLargeDepositThreshold() == 0 {
			merged.LargeDepositThreshold = global.GetLargeDepositThreshold()
		}
		if merged.GetLargeDepositExtraConfirmations() == 0 {
			merged.LargeDepositExtraConfirmations = global.GetLargeDepositExtraConfirmations()
		}
	}
	return merged
}

// effectiveRgb20WithdrawFee resolves the asset's fixed RGB20 withdrawal fee from the merged
// fee table. 0 means "unconfigured" (the bridge charges nothing and expects a 1:1 invoice).
func effectiveRgb20WithdrawFee(cfg *rtypes.BridgeConfigApply, symbol string) int64 {
	for _, fee := range cfg.GetRgb20WithdrawFee() {
		if fee != nil && strings.EqualFold(fee.GetSymbol(), symbol) {
			return fee.GetFeeMinUnits()
		}
	}
	return 0
}

// pendingBridgeConfigActivationHeight returns the activation height of a scheduled loosening
// that has not taken effect yet, or 0 when none is pending. It mirrors the height comparison
// loadBridgeConfig uses, so "pending" here means exactly "not applied by loadBridgeConfig".
func (r *rgbx) pendingBridgeConfigActivationHeight(symbol string) (int64, error) {
	pending, err := r.loadBridgePendingConfig(symbol)
	if err != nil || pending == nil {
		return 0, err
	}
	if r.GetStateDB() == nil || r.GetHeight() >= pending.ActivationHeight {
		return 0, nil
	}
	return pending.ActivationHeight, nil
}

// Query_GetEffectiveBridgeConfig returns the config the executor will actually enforce for a
// symbol: the global record merged with the asset record, a configured flag, the activation
// height of a scheduled loosening, and the asset's resolved RGB20 withdrawal fee.
//
// Both spellings of an asset symbol are accepted (exact first), matching
// Query_GetBridgeConfig. An empty symbol returns the global record's effective values. The
// old Query_GetBridgeConfig contract is unchanged: it still returns the raw stored record.
func (r *rgbx) Query_GetEffectiveBridgeConfig(req *types.ReqString) (types.Message, error) {
	symbol := strings.TrimSpace(req.GetData())
	global, err := r.loadBridgeConfig("")
	if err != nil {
		return nil, err
	}
	pendingHeight, err := r.pendingBridgeConfigActivationHeight(symbol)
	if err != nil {
		return nil, err
	}

	reply := &rtypes.EffectiveBridgeConfig{PendingActivationHeight: pendingHeight}
	if symbol == "" {
		// The global record is the effective config; there is no master switch above it.
		cfg := &rtypes.BridgeConfigApply{}
		if global != nil {
			cfg = proto.Clone(global).(*rtypes.BridgeConfigApply)
			cfg.Fields = nil
		}
		reply.Config = cfg
		reply.Configured = global != nil || pendingHeight > 0
		return reply, nil
	}

	asset, err := r.loadBridgeConfig(symbol)
	if err != nil {
		return nil, err
	}
	effective := mergeEffectiveBridgeConfig(global, asset)
	effective.AssetSymbol = r.bridgeLimitSymbol(symbol)
	reply.AssetSymbol = effective.AssetSymbol
	reply.Config = effective
	reply.Configured = global != nil || asset != nil || pendingHeight > 0
	reply.WithdrawFeeMinUnits = effectiveRgb20WithdrawFee(effective, effective.AssetSymbol)
	return reply, nil
}

// Query_GetBridgeConfig returns the effective config. An empty request symbol addresses the
// global record. Both spellings of an asset symbol are accepted (BTC / XBTC, RGB20_USDT /
// XRGB20_USDT), with the exact spelling taking precedence; governance is stored under the
// asset's original symbol regardless of the spelling used in the proposal. A missing record
// returns an empty config (defaults = unlimited) instead of an error, matching
// GetCrossChainInfo.
func (r *rgbx) Query_GetBridgeConfig(req *types.ReqString) (types.Message, error) {
	symbol := req.GetData()
	cfg, err := r.loadBridgeConfig(symbol)
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		return &rtypes.BridgeConfigApply{AssetSymbol: formatSymbol(symbol)}, nil
	}
	return cfg, nil
}
