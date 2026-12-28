package executor

import (
	"strings"
	"sync"

	"github.com/33cn/chain33/common/db"
	log "github.com/33cn/chain33/common/log/log15"
	drivers "github.com/33cn/chain33/system/dapp"
	"github.com/33cn/chain33/types"
	ltypes "github.com/33cn/plugin/plugin/dapp/lightclient/lighttypes"
	rgbxtypes "github.com/33cn/plugin/plugin/dapp/rgbx/types"
)

/*
 * 执行器相关定义
 * 重载基类相关接口
 */

type config struct {
	BtcNetName           string `json:"btcNetName"`
	AllowRegtestTimeWarp bool   `json:"allowRegtestTimeWarp"`
	// BtcCheckpointHeight / BtcCheckpointHash: deploy-time BTC checkpoint anchor under
	// [exec.sub.lightclient]. Both must be set together (or both absent); 0/absent disables.
	// Read from the same sub-config by the neutrino relay, so executor and relay share one value.
	// BtcCheckpointHeader: hex of the full 80-byte raw BTC block header for the checkpoint
	// (required by the executor when a checkpoint is configured; its derived hash must match
	// BtcCheckpointHash and the height must be a difficulty-period boundary).
	BtcCheckpointHeight int64  `json:"btcCheckpointHeight"`
	BtcCheckpointHash   string `json:"btcCheckpointHash"`
	BtcCheckpointHeader string `json:"btcCheckpointHeader"`
}

var (
	//日志
	elog        = log.New("module", "lightclient.exec")
	lightCfg    config
	cfgInitOnce sync.Once
	// lightGuardianParachainTitle is the rgbx guardianParachainTitle read from the chain33
	// config in Init; checkBtcHeaders authorizes header submitters against this title's
	// paracross dynamic node group.
	lightGuardianParachainTitle = rgbxtypes.DefaultGuardianParachainTitle
)

var driverName = ltypes.LightclientX

// Init register dapp
func Init(_ string, cfg *types.Chain33Config, sub []byte) {
	fork := cfg.GetDappFork(driverName, "Enable")
	initFromConfig(cfg, sub)
	drivers.Register(cfg, GetName(), newLightclient, fork)
	InitExecType()
}

// initFromConfig initializes both the executor sub-config and the guardian title wiring.
// Split from Init so tests can verify the [exec.sub.rgbx].guardianParachainTitle -> package
// guardian title path without registering the driver.
func initFromConfig(cfg *types.Chain33Config, sub []byte) {
	initCfg(sub)
	// The guardian set is owned by rgbx ([exec.sub.rgbx].guardianParachainTitle); reuse the
	// same value instead of duplicating a lightclient-specific config key.
	setGuardianParachainTitle(guardianParachainTitleFromCfg(cfg))
}

// guardianParachainTitleFromCfg reads rgbx's guardianParachainTitle from the chain33 config,
// falling back to the same default as rgbx when absent.
func guardianParachainTitleFromCfg(cfg *types.Chain33Config) string {
	if cfg == nil {
		return rgbxtypes.DefaultGuardianParachainTitle
	}
	title := strings.TrimSpace(types.ConfSub(cfg, rgbxtypes.RgbxX).GStr("guardianParachainTitle"))
	if title == "" {
		return rgbxtypes.DefaultGuardianParachainTitle
	}
	return title
}

func setGuardianParachainTitle(title string) {
	title = strings.TrimSpace(title)
	if title == "" {
		title = rgbxtypes.DefaultGuardianParachainTitle
	}
	lightGuardianParachainTitle = title
}

// mainChainExecutorEnabled reports whether a configured dapp fork height enables the executor.
// chain33 converts an explicit Enable=-1 to types.MaxHeight (disabled). A registered dapp fork key
// omitted from toml keeps its compiled default 0 (enabled); only a completely unregistered key
// reports types.MaxHeight. Either way, MaxHeight and negative heights must be treated as disabled,
// so only a non-negative height strictly below MaxHeight counts as enabled.
func mainChainExecutorEnabled(forkHeight int64) bool {
	return forkHeight >= 0 && forkHeight < types.MaxHeight
}

func initCfg(sub []byte) {

	cfgInitOnce.Do(func() {
		initCfgOnce(sub)
	})
}

// initCfgOnce decodes and validates [exec.sub.lightclient] and rebuilds btcCheckpointTable with
// the deploy-time checkpoint. Separated from initCfg so tests can exercise it without cfgInitOnce.
func initCfgOnce(sub []byte) {
	types.MustDecode(sub, &lightCfg)
	if lightCfg.BtcNetName == "" {
		lightCfg.BtcNetName = "mainnet"
	}
	// sub 为空 = 本链没有 [exec.sub.lightclient] 段（例如平行链只跑 neutrino RPC、不提交
	// BTC 头），执行器不会用来写头链，无需校验 checkpoint 配置。
	if len(sub) == 0 {
		return
	}
	if err := applyBtcCheckpointConfig(sub, lightCfg.BtcNetName); err != nil {
		panic(err)
	}
}

// InitExecType Init Exec Type
func InitExecType() {
	ety := types.LoadExecutorType(driverName)
	ety.InitFuncList(types.ListMethod(&lightclient{}))
}

type lightclient struct {
	drivers.DriverBase
}

func newLightclient() drivers.Driver {
	t := &lightclient{}
	t.SetChild(t)
	t.SetExecutorType(types.LoadExecutorType(driverName))
	return t
}

// GetName get driver name
func GetName() string {
	return newLightclient().GetName()
}

func (l *lightclient) GetDriverName() string {
	return driverName
}

// ExecutorOrder 设置localdb的EnableRead
func (l *lightclient) ExecutorOrder() int64 {
	return drivers.ExecLocalSameTime
}

func readDB(kdb db.KV, key []byte, result types.Message) error {

	val, err := kdb.Get(key)
	if err != nil {
		return err
	}
	return types.Decode(val, result)
}

// getBtcLastHeader reads the canonical tip header stored at btc-lastheader (full protobuf
// header as submitted by the relay). Only Height/Hash are consensus-relevant; its stored
// Confirmations is the submission-time value and is not kept in sync with per-height reads
// (which derive Confirmations from this tip height).
func getBtcLastHeader(sdb db.KV) (*ltypes.BtcHeader, error) {

	header := &ltypes.BtcHeader{}
	err := readDB(sdb, btcLastHeaderKey(), header)
	if err == types.ErrNotFound {
		return &ltypes.BtcHeader{}, nil
	}
	return header, err
}

// getBtcHeaderFromState reads the canonical per-height header from consensus state, which
// stores the compact encoding (raw 80-byte Bitcoin header + height). Every lightclient
// reader of StateDB per-height values must go through this helper (or
// ltypes.DecodeBtcHeaderState): the raw protobuf message carries only rawHeader + height and
// is NOT a populated BtcHeader. This is the only source consensus validation may use for
// historical header context (LocalDB is a query index).
//
// Heights above the canonical tip are treated as absent: reorgs never delete stale per-height
// entries (StateDB has no effective delete under kvmvccmavl), so the tip boundary is what
// hides an orphaned old branch. A later canonical header written at the same height overwrites
// the stale value and becomes visible.
func getBtcHeaderFromState(sdb db.KV, height uint64) (*ltypes.BtcHeader, error) {
	if sdb == nil {
		return nil, types.ErrNotFound
	}
	tip, err := getBtcLastHeader(sdb)
	if err != nil {
		return nil, err
	}
	if tip.GetHash() == "" || height > tip.GetHeight() {
		return nil, types.ErrNotFound
	}
	val, err := sdb.Get(btcHeaderStateKey(height))
	if err != nil {
		return nil, err
	}
	if len(val) == 0 {
		return nil, types.ErrNotFound
	}
	header, err := ltypes.DecodeBtcHeaderState(val)
	if err != nil {
		elog.Error("getBtcHeaderFromState decode compact header", "height", height, "err", err)
		return nil, err
	}
	if header.GetHeight() != height {
		elog.Error("getBtcHeaderFromState height mismatch", "keyHeight", height, "storedHeight", header.GetHeight())
		return nil, types.ErrNotFound
	}
	// Per-height reads derive Confirmations from the canonical tip (canonical semantics);
	// btc-lastheader's own stored Confirmations is the relay submission-time value and is
	// intentionally not used here.
	header.Confirmations = tip.GetHeight() - height + 1
	return header, nil
}

// getBtcContextAnchor returns the trusted anchor height recorded at bootstrap, if any.
func getBtcContextAnchor(sdb db.KV) (uint64, bool, error) {
	anchor := &types.Int64{}
	err := readDB(sdb, btcContextAnchorKey(), anchor)
	if err == types.ErrNotFound {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if anchor.GetData() < 0 {
		return 0, false, types.ErrInvalidParam
	}
	return uint64(anchor.GetData()), true, nil
}

func getBtcHeight(ldb db.KV, hash string) (*types.Int64, error) {

	height := &types.Int64{}
	err := readDB(ldb, btcHeaderHashHeightKey(hash), height)
	return height, err
}
