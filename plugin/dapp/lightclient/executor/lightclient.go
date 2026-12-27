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
	// AllowBtcIndexMismatch 逃生阀（默认 false）：localdb 的逐高度头与 statedb 的 canonical 窗口/tip
	// 不一致时，查询默认 fail-closed 拒绝（见 btc_index_guard.go）。仅在确认要冷修（重建本地索引）时
	// 临时打开；打开后不一致只报错、不拒绝。
	AllowBtcIndexMismatch bool `json:"allowBtcIndexMismatch"`
	// BtcCheckpointHeight / BtcCheckpointHash: deploy-time BTC checkpoint anchor under
	// [exec.sub.lightclient]. Both must be set together (or both absent); 0/absent disables.
	// Read from the same sub-config by the neutrino relay, so executor and relay share one value.
	BtcCheckpointHeight int64  `json:"btcCheckpointHeight"`
	BtcCheckpointHash   string `json:"btcCheckpointHash"`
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

func getBtcLastHeader(sdb db.KV) (*ltypes.BtcHeader, error) {

	header := &ltypes.BtcHeader{}
	err := readDB(sdb, btcLastHeaderKey(), header)
	if err == types.ErrNotFound {
		return &ltypes.BtcHeader{}, nil
	}
	return header, err
}

func getBtcHeader(ldb db.KV, height uint64) (*ltypes.BtcHeader, error) {

	header := &ltypes.BtcHeader{}
	err := readDB(ldb, btcHeaderKey(height), header)
	return header, err
}

// getBtcHeaderFromState reads the consensus-state canonical header table. This is the only
// source consensus validation may use for historical header context (LocalDB is a query cache).
func getBtcHeaderFromState(sdb db.KV, height uint64) (*ltypes.BtcHeader, error) {
	header := &ltypes.BtcHeader{}
	err := readDB(sdb, btcHeaderStateKey(height), header)
	if err != nil {
		return nil, err
	}
	if header.GetHash() == "" {
		return nil, types.ErrNotFound
	}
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
