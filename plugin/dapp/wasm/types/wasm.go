package types

import (
	"reflect"
	"regexp"

	"github.com/33cn/chain33/types"
)

var NameReg *regexp.Regexp

const (
	WasmX      = "wasm"
	NameRegExp = "^[a-z0-9]+$"
	//TODO: max size to define
	MaxCodeSize = 1 << 20

	// ForkWasmFixAddrNormalize 分叉后 execTransfer/execTransferFrozen 宿主函数在调用 account 层前
	// 先将 eth 地址 from/to 归一化为小写, 使落库的 Account.Addr 及回执地址为规范形式。
	// 造币问题(大小写变体绕过 from==to 检查)的根因已在 chain33 account 层修复
	// (chain33 v1.72.0, chain33#1377/#1379), 本分叉为纵深防御。
	// 依赖系统分叉 ForkEthAddressFormat: 该分叉未激活(-1/未来高度)时归一化不生效。
	ForkWasmFixAddrNormalize = "ForkWasmFixAddrNormalize"
)

// action for executor
const (
	WasmActionCreate = iota + 1
	WasmActionUpdate
	WasmActionCall
)

// log ty for executor
const (
	TyLogWasmCreate = iota + 100
	TyLogWasmUpdate
	TyLogWasmCall
	TyLogCustom
	TyLogLocalData
)

func init() {
	types.AllowUserExec = append(types.AllowUserExec, []byte(WasmX))
	types.RegFork(WasmX, InitFork)
	types.RegExec(WasmX, InitExecutor)

	NameReg, _ = regexp.Compile(NameRegExp)
}

func InitFork(cfg *types.Chain33Config) {
	cfg.RegisterDappFork(WasmX, "Enable", 0)
	cfg.RegisterDappFork(WasmX, ForkWasmFixAddrNormalize, 0)
}

func InitExecutor(cfg *types.Chain33Config) {
	types.RegistorExecutor(WasmX, NewType(cfg))
}

type WasmType struct {
	types.ExecTypeBase
}

func NewType(cfg *types.Chain33Config) *WasmType {
	c := &WasmType{}
	c.SetChild(c)
	c.SetConfig(cfg)
	return c
}

func (t *WasmType) GetPayload() types.Message {
	return &WasmAction{}
}

func (t *WasmType) GetTypeMap() map[string]int32 {
	return map[string]int32{
		"Create": WasmActionCreate,
		"Update": WasmActionUpdate,
		"Call":   WasmActionCall,
	}
}

func (t *WasmType) GetLogMap() map[int64]*types.LogInfo {
	return map[int64]*types.LogInfo{
		TyLogWasmCreate: {Ty: reflect.TypeOf(CreateContractLog{}), Name: "LogWasmCreate"},
		TyLogWasmUpdate: {Ty: reflect.TypeOf(UpdateContractLog{}), Name: "LogWasmUpdate"},
		TyLogWasmCall:   {Ty: reflect.TypeOf(CallContractLog{}), Name: "LogWasmCall"},
		TyLogCustom:     {Ty: reflect.TypeOf(CustomLog{}), Name: "LogWasmCustom"},
		TyLogLocalData:  {Ty: reflect.TypeOf(LocalDataLog{}), Name: "LogWasmLocalData"},
	}
}
