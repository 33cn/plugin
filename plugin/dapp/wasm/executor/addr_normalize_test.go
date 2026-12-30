// Copyright Fuzamei Corp. 2018 All Rights Reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package executor

// wasm execTransfer/execTransferFrozen 宿主函数地址归一化测试(executor 级):
// ForkWasmFixAddrNormalize 开启后, callback.go 在调用 account 层前,
// 用 common.FmtEthAddressWithFork 将 eth 地址 from/to 归一化为小写。
//
// 说明: eth 地址大小写变体绕过 from==to 自我转账检查而造币的问题, 根因已在 chain33 account 层
// 修复(chain33 v1.72.0, chain33#1377/#1379), 本层为纵深防御, 所以"自我转账被拒绝"的断言在分叉前后
// 均成立, 并不依赖本层改动。本层改动实际固化的行为是:
//   - 分叉后落库的 Account.Addr 为规范(小写)形式("normal transfer unaffected" 子用例);
//   - 分叉前保持调用方传入的大小写("pre-fork" 子用例)。
//
// 归一化依赖系统分叉 ForkEthAddressFormat, 该分叉未激活时 ForkWasmFixAddrNormalize 不产生效果。

import (
	"strings"
	"testing"

	"github.com/33cn/chain33/account"
	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	types2 "github.com/33cn/plugin/plugin/dapp/wasm/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// 测试用 eth 地址: lower 与 mixed 为同一地址的两种大小写形式
const (
	addrNormWasmLowerAddr = "0x1a9a5a0bbe37a15e0cf2bd00b65a4a5ce07a3d01"
	addrNormWasmMixedAddr = "0x1A9A5a0bbe37a15E0cf2bd00b65a4a5ce07a3d01"
	addrNormWasmOtherAddr = "0x2b8c1e6f4d3a2b1c0f9e8d7c6b5a493827160504"
)

// initAddrNormWasmCB 构造回调测试环境, forkHeight<=0 时分叉取默认注册高度(0, 始终生效)
func initAddrNormWasmCB(t *testing.T, forkHeight int64) (*Wasm, *account.DB, string) {
	testCfg := types.NewChain33Config(strings.Replace(types.GetDefaultCfgstring(), "Title=\"local\"", "Title=\"chain33\"", 1))
	if forkHeight > 0 {
		testCfg.SetDappFork(types2.WasmX, types2.ForkWasmFixAddrNormalize, forkHeight)
	}
	dir, ldb, kvdb := util.CreateTestDB()
	t.Cleanup(func() { util.CloseTestDB(dir, ldb) })

	execAddr := address.ExecAddress(testCfg.ExecName(types2.WasmX))
	acc, err := account.NewAccountDB(testCfg, "coins", "bty", kvdb)
	require.Nil(t, err)
	//为测试地址准备主账户余额, 供 transferToExec 充值执行器账户
	acc.SaveAccount(&types.Account{Balance: 100 * types.DefaultCoinPrecision, Addr: addrNormWasmLowerAddr})
	acc.SaveAccount(&types.Account{Balance: 100 * types.DefaultCoinPrecision, Addr: addrNormWasmOtherAddr})

	wasm := newWasm().(*Wasm)
	wasm.SetCoinsAccount(acc)
	wasm.SetStateDB(kvdb)
	wasm.SetLocalDB(kvdb)
	wasm.execAddr = execAddr
	api := mocks.QueueProtocolAPI{}
	api.On("GetConfig").Return(testCfg)
	api.On("GetRandNum", mock.Anything).Return([]byte("hello"), nil)
	wasm.SetAPI(&api)
	wasmCB = wasm
	t.Cleanup(func() { wasmCB = nil })
	return wasm, acc, execAddr
}

func TestWasmExecTransferAddrNormalize(t *testing.T) {
	amount := types.DefaultCoinPrecision

	//分叉后: 大小写变体自我转账被拒绝且余额不变。该拒绝由 chain33 account 层(>= v1.72.0)保证,
	//移除本层归一化该用例依然通过, 因此它不单独固化本层改动, 仅作端到端的安全性回归
	t.Run("post-fork mixed-case self transfer rejected (account-layer guarantee)", func(t *testing.T) {
		_, acc, execAddr := initAddrNormWasmCB(t, 0)
		require.Nil(t, transferToExec(addrNormWasmLowerAddr, execAddr, amount))

		err := execTransfer(addrNormWasmLowerAddr, addrNormWasmMixedAddr, amount)
		require.Equal(t, types.ErrSendSameToRecv, err, "归一化后应命中 account 层自我转账检查")
		require.Equal(t, amount, acc.LoadExecAccount(addrNormWasmLowerAddr, execAddr).Balance, "余额不变, 未造币")
		require.Equal(t, amount, acc.LoadExecAccount(addrNormWasmMixedAddr, execAddr).Balance, "归一化后同一账户, 余额不变")
	})

	//分叉后: execTransferFrozen 同样归一化, 大小写变体自我转账被拒绝
	t.Run("post-fork mixed-case self transferFrozen rejected (account-layer guarantee)", func(t *testing.T) {
		_, acc, execAddr := initAddrNormWasmCB(t, 0)
		require.Nil(t, transferToExec(addrNormWasmLowerAddr, execAddr, amount))
		require.Nil(t, execFrozen(addrNormWasmLowerAddr, amount))

		err := execTransferFrozen(addrNormWasmLowerAddr, addrNormWasmMixedAddr, amount)
		require.Equal(t, types.ErrSendSameToRecv, err, "归一化后应命中 account 层自我转账检查")
		execAcc := acc.LoadExecAccount(addrNormWasmLowerAddr, execAddr)
		require.Equal(t, int64(0), execAcc.Balance, "余额不变")
		require.Equal(t, amount, execAcc.Frozen, "冻结余额不变, 未造币")
	})

	//分叉后: 正常的不同地址转账不受影响, 混合大小写的 to 归一化后入账到同一账户
	t.Run("post-fork normal transfer unaffected", func(t *testing.T) {
		_, acc, execAddr := initAddrNormWasmCB(t, 0)
		require.Nil(t, transferToExec(addrNormWasmLowerAddr, execAddr, amount))

		otherMixed := "0x2B8c1e6f4d3a2b1c0f9e8d7c6b5a493827160504"
		require.Nil(t, execTransfer(addrNormWasmLowerAddr, otherMixed, amount/2))
		require.Equal(t, amount/2, acc.LoadExecAccount(addrNormWasmLowerAddr, execAddr).Balance)
		require.Equal(t, amount/2, acc.LoadExecAccount(addrNormWasmOtherAddr, execAddr).Balance)
		require.Equal(t, addrNormWasmOtherAddr, acc.LoadExecAccount(addrNormWasmOtherAddr, execAddr).Addr,
			"分叉后 to 归一化为小写")
	})

	//分叉前: dapp 层不做归一化(保持原代码路径), 但 account 层已按 FormatAddrKey 归一化后的
	//地址比较 from==to, 大小写变体自我转账同样被拒绝, 不会造币
	t.Run("pre-fork dapp layer not normalized", func(t *testing.T) {
		wasm, acc, execAddr := initAddrNormWasmCB(t, 1000000)
		require.False(t, wasm.GetAPI().GetConfig().IsDappFork(wasm.GetHeight(), types2.WasmX, types2.ForkWasmFixAddrNormalize))
		require.Nil(t, transferToExec(addrNormWasmLowerAddr, execAddr, amount))

		err := execTransfer(addrNormWasmLowerAddr, addrNormWasmMixedAddr, amount)
		require.Equal(t, types.ErrSendSameToRecv, err, "account 层已按归一化地址拒绝自我转账")
		require.Equal(t, amount, acc.LoadExecAccount(addrNormWasmLowerAddr, execAddr).Balance, "余额不变, 未造币")

		// 分叉前 dapp 层不做归一化: 新账户的 Addr 保留传入的混合大小写
		otherMixed := "0x2B8c1e6f4d3a2b1c0f9e8d7c6b5a493827160504"
		require.Nil(t, execTransfer(addrNormWasmLowerAddr, otherMixed, amount/2))
		require.Equal(t, otherMixed, acc.LoadExecAccount(addrNormWasmOtherAddr, execAddr).Addr,
			"分叉前 dapp 层不做归一化, 新账户 Addr 保留传入大小写")
	})
}
