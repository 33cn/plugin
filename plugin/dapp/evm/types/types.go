// Copyright Fuzamei Corp. 2018 All Rights Reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package types

import (
	"reflect"

	"github.com/33cn/chain33/types"
)

const (
	// EvmCreateAction 创建合约
	EvmCreateAction = 1
	// EvmCallAction 调用合约
	EvmCallAction = 2

	// TyLogContractData  合约代码变更日志
	TyLogContractData = 601
	// TyLogContractState  合约状态数据变更日志
	TyLogContractState = 602
	// TyLogCallContract  合约状态数据变更日志
	TyLogCallContract = 603
	// TyLogEVMStateChangeItem  合约状态数据变更项日志
	TyLogEVMStateChangeItem = 604
	// TyLogEVMEventData 合约生成新的event日志数据
	TyLogEVMEventData = 605

	// MaxGasLimit  最大Gas消耗上限 5
	MaxGasLimit = (100000000 * 5)
)

const (
	// EVMEnable 启用EVM
	EVMEnable = "Enable"
	// ForkEVMState EVM合约中的数据分散存储，支持大数据量
	ForkEVMState = "ForkEVMState"
	// ForkEVMKVHash EVM合约状态数据生成哈希，保存在主链的StateDB中
	ForkEVMKVHash = "ForkEVMKVHash"
	// ForkEVMABI EVM合约支持ABI绑定和调用
	ForkEVMABI = "ForkEVMABI"
	// ForkEVMFrozen EVM合约用户金额冻结
	ForkEVMFrozen = "ForkEVMFrozen"
	// ForkEVMYoloV1 YoloV1虚拟机指令分叉
	ForkEVMYoloV1 = "ForkEVMYoloV1"
	//ForkEVMTxGroup 交易组中的交易通过GAS检查
	ForkEVMTxGroup = "ForkEVMTxGroup"
	// ForkEVMMixAddress evm同时兼容base58及16进制地址混合调用处理
	ForkEVMMixAddress = "ForkEVMMixAddress"
	//ForkIntrinsicGas evm packdata 固定Gas 花费
	ForkIntrinsicGas = "ForkIntrinsicGas"
	// ForkEVMAddressInit 初始化以太坊格式地址
	ForkEVMAddressInit = "ForkEVMAddressInit"
	//ForkEvmExecNonce 执行器校验nonce
	ForkEvmExecNonce   = "ForkEvmExecNonce"
	ForkEvmExecNonceV2 = "ForkEvmExecNonceV2"
	// ForkEVMFixOverflow 修复 uint64→int64 金额溢出漏洞，在所有资产操作前增加溢出检查
	ForkEVMFixOverflow = "ForkEVMFixOverflow"
	// ForkEVMSuicidePayer SELFDESTRUCT pays from the executing account (Address()) instead of
	// CodeAddr, so that reading the balance, debiting it and suiciding all use the same account
	ForkEVMSuicidePayer = "ForkEVMSuicidePayer"
	// ForkEVMTransferRevert makes value transfers revertible: transferChange restores the
	// pre-transfer account KV, a failed CREATE rolls back its value, and Snapshot.revert
	// unwinds entries in reverse order. Without it a reverted transfer stays in the account
	// cache while its receipt KV is dropped, so a later call in the same tx can spend the
	// phantom balance. Registered in InitFork at MaxHeight, so chains must opt in explicitly.
	ForkEVMTransferRevert = "ForkEVMTransferRevert"
	// ForkEVMCompat aligns the interpreter with Ethereum behind a single activation height:
	//   - internal CREATE/CREATE2: address from the executing account and its nonce, nonce
	//     increment persisted, address collision check, EIP-150 63/64 gas;
	//   - opcodes PUSH0 and BASEFEE.
	// An account that already holds code but has no stored nonce (a contract deployed before
	// the fork) is treated as nonce 1, so its first post-fork internal CREATE matches Ethereum.
	// Enable it at the same height as ForkEVMTransferRevert: the latter rolls back the value
	// attached to a failed CREATE, which this fork alone does not do.
	ForkEVMCompat = "ForkEVMCompat"
	// ForkEVMRgbxMapping enables the rgbx cross-chain asset EVM mapping precompile
	// (address 0x...200003), wrapper authorization registry and rgbx transfer path.
	// Registered at MaxHeight so a chain opts in explicitly. Transfers additionally
	// require ForkEVMTransferRevert to be active (fail closed).
	ForkEVMRgbxMapping = "ForkEVMRgbxMapping"
	// ForkEVMPQVerify enables only the contract-level digest verifier, not native PQ callers.
	ForkEVMPQVerify = "ForkEVMPQVerify"
)

var (
	// EvmPrefix  本执行器前缀
	EvmPrefix = "user.evm."
	// ExecutorName  本执行器名称
	ExecutorName = "evm"

	// ExecerEvm EVM执行器名称
	ExecerEvm = []byte(ExecutorName)
	// UserPrefix 执行器前缀
	UserPrefix = []byte(EvmPrefix)

	logInfo = map[int64]*types.LogInfo{
		TyLogCallContract:       {Ty: reflect.TypeOf(ReceiptEVMContract{}), Name: "LogCallContract"},
		TyLogContractData:       {Ty: reflect.TypeOf(EVMContractData{}), Name: "LogContractData"},
		TyLogContractState:      {Ty: reflect.TypeOf(EVMContractState{}), Name: "LogContractState"},
		TyLogEVMStateChangeItem: {Ty: reflect.TypeOf(EVMStateChangeItem{}), Name: "LogEVMStateChangeItem"},
		TyLogEVMEventData:       {Ty: reflect.TypeOf(types.EVMLog{}), Name: "LogEVMEventData"},
	}
)
