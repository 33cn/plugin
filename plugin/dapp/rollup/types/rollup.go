package types

import (
	"reflect"
	"strings"

	log "github.com/33cn/chain33/common/log/log15"
	"github.com/33cn/chain33/types"
)

/*
 * 交易相关类型定义
 * 交易action通常有对应的log结构，用于交易回执日志记录
 * 每一种action和log需要用id数值和name名称加以区分
 */

const (

	// RollupCommitTimeout rollup提交超时秒数, 超过该值未提交下一个round数据, 即为超时
	RollupCommitTimeout = 600

	// ForkRollupNativeTx enables signed native transactions inside BlockBatch.
	ForkRollupNativeTx = "ForkRollupNativeTx"
	// NativeTxVersion preserves the complete transaction signing domain.
	NativeTxVersion uint32 = 1
)

// action类型id和name，这些常量可以自定义修改
const (
	TyUnknowAction = iota + 100
	TyCommitAction

	NameCommitAction = "Commit"
)

// log类型id值
const (
	TyUnknownLog = iota + 100
	TyCommitRoundInfoLog
	TyRollupStatusLog

	NameCommitRoundInfoLog = "CommitRoundInfoLog"
	NameRollupStatusLog    = "RollupStatusLog"
)

var (
	//RollupX 执行器名称定义
	RollupX = "rollup"
	//ForkSecurityHardening 分叉后 rollup 提交的 2/3 门槛按【去重后的验证人公钥数】计算。
	//分叉前的判定是"提交列表的条目数 >= len(成员公钥列表)*2/3+1"，而提交列表由提交者自填、从不去重；
	//校验用的 VerifyAggregatedOne 又是"公钥求和后验一个签名"，重复的公钥同样参与求和
	//（t 份同一公钥的聚合 = t*pk，对 t 份同一签名 = t*sig 依然验证通过），
	//因此把【自己那一把】已注册公钥重复 t 遍，即可用单把验证人密钥伪造 2/3。
	//分叉后基准改为"去重后的成员公钥数"，并只计"去重后的提交公钥数"，重复提交不再计入。
	ForkSecurityHardening = "ForkSecurityHardening"
	//定义actionMap
	actionMap = map[string]int32{
		NameCommitAction: TyCommitAction,
	}
	//定义log的id和具体log类型及名称，填入具体自定义log类型
	logMap = map[int64]*types.LogInfo{
		TyCommitRoundInfoLog: {Ty: reflect.TypeOf(CommitRoundInfo{}), Name: NameCommitRoundInfoLog},
		TyRollupStatusLog:    {Ty: reflect.TypeOf(RollupStatus{}), Name: NameRollupStatusLog},
	}
	tlog = log.New("module", "rollup.types")
)

// init defines a register function
func init() {
	types.AllowUserExec = append(types.AllowUserExec, []byte(RollupX))
	//注册合约启用高度
	types.RegFork(RollupX, InitFork)
	types.RegExec(RollupX, InitExecutor)
}

// InitFork defines register fork
func InitFork(cfg *types.Chain33Config) {
	cfg.RegisterDappFork(RollupX, "Enable", 0)
	cfg.RegisterDappFork(RollupX, ForkSecurityHardening, 0)
	cfg.RegisterDappFork(RollupX, ForkRollupNativeTx, types.MaxHeight)
}

// InitExecutor defines register executor
func InitExecutor(cfg *types.Chain33Config) {
	types.RegistorExecutor(RollupX, NewType(cfg))
}

type rollupType struct {
	types.ExecTypeBase
}

func NewType(cfg *types.Chain33Config) *rollupType {
	c := &rollupType{}
	c.SetChild(c)
	c.SetConfig(cfg)
	return c
}

// GetPayload 获取合约action结构
func (r *rollupType) GetPayload() types.Message {
	return &RollupAction{}
}

// GetTypeMap 获取合约action的id和name信息
func (r *rollupType) GetTypeMap() map[string]int32 {
	return actionMap
}

// GetLogMap 获取合约log相关信息
func (r *rollupType) GetLogMap() map[int64]*types.LogInfo {
	return logMap
}

// FormatHexPubKey format
func FormatHexPubKey(pubKey string) string {
	if strings.HasPrefix(pubKey, "0x") {
		return pubKey[2:]
	}
	return pubKey
}
