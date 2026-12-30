package types

import (
	"errors"
	"reflect"

	"github.com/33cn/chain33/types"
	"github.com/33cn/plugin/plugin/dapp/js/types/jsproto"
)

// action for executor
const (
	jsActionCreate = 0
	jsActionCall   = 1
)

// 日志类型
const (
	TyLogJs = 10000
)

// JsCreator 配置项 创建js合约的管理员
const JsCreator = "js-creator"

var (
	typeMap = map[string]int32{
		"Create": jsActionCreate,
		"Call":   jsActionCall,
	}
	logMap = map[int64]*types.LogInfo{
		TyLogJs: {Ty: reflect.TypeOf(jsproto.JsLog{}), Name: "TyLogJs"},
	}
)

// JsX 插件名字
var JsX = "jsvm"

// dapp 分叉
const (
	// ForkJSFixAddrNormalize 分叉后 exec_transfer 在调用 account 层前先将 eth 地址 from/to 归一化为小写,
	// 使落库的 Account.Addr 及回执地址为规范形式。
	// 造币问题(大小写变体绕过 from==to 检查)的根因已在 chain33 account 层修复
	// (chain33 v1.72.0, chain33#1377/#1379), 本分叉为纵深防御。
	// 依赖系统分叉 ForkEthAddressFormat: 该分叉未激活(-1/未来高度)时归一化不生效。
	ForkJSFixAddrNormalize = "ForkJSFixAddrNormalize"
)

// 错误常量
var (
	ErrDupName            = errors.New("ErrDupName")
	ErrJsReturnNotObject  = errors.New("ErrJsReturnNotObject")
	ErrJsReturnKVSFormat  = errors.New("ErrJsReturnKVSFormat")
	ErrJsReturnLogsFormat = errors.New("ErrJsReturnLogsFormat")
	//ErrInvalidFuncFormat 错误的函数调用格式(没有_)
	ErrInvalidFuncFormat = errors.New("chain33.js: invalid function name format")
	//ErrInvalidFuncPrefix not exec_ execloal_ query_
	ErrInvalidFuncPrefix = errors.New("chain33.js: invalid function prefix format")
	//ErrFuncNotFound 函数没有找到
	ErrFuncNotFound = errors.New("chain33.js: invalid function name not found")
	ErrSymbolName   = errors.New("chain33.js: ErrSymbolName")
	ErrExecerName   = errors.New("chain33.js: ErrExecerName")
	ErrDBType       = errors.New("chain33.js: ErrDBType")
	// ErrJsCreator
	ErrJsCreator = errors.New("ErrJsCreator")
)

func init() {
	types.AllowUserExec = append(types.AllowUserExec, []byte(JsX))
	types.RegFork(JsX, InitFork)
	types.RegExec(JsX, InitExecutor)
}

// InitFork ...
func InitFork(cfg *types.Chain33Config) {
	cfg.RegisterDappFork(JsX, "Enable", 0)
	cfg.RegisterDappFork(JsX, ForkJSFixAddrNormalize, 0)
}

// InitExecutor ...
func InitExecutor(cfg *types.Chain33Config) {
	types.RegistorExecutor(JsX, NewType(cfg))
}

// JsType 类型
type JsType struct {
	types.ExecTypeBase
}

// NewType 新建一个plugin 类型
func NewType(cfg *types.Chain33Config) *JsType {
	c := &JsType{}
	c.SetChild(c)
	c.SetConfig(cfg)
	return c
}

// GetPayload 获取 交易构造
func (t *JsType) GetPayload() types.Message {
	return &jsproto.JsAction{}
}

// GetTypeMap 获取类型映射
func (t *JsType) GetTypeMap() map[string]int32 {
	return typeMap
}

// GetLogMap 获取日志映射
func (t *JsType) GetLogMap() map[int64]*types.LogInfo {
	return logMap
}
