// Copyright Fuzamei Corp. 2018 All Rights Reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package executor

// jsvm exec_transfer 地址归一化测试(executor 级):
// ForkJSFixAddrNormalize 开启后, exec_transfer 绑定(account.go execTransferFunc)在调用 account 层前,
// 用 common.FmtEthAddressWithFork 将 eth 地址 from/to 归一化为小写。
//
// 说明: eth 地址大小写变体绕过 from==to 自我转账检查而造币的问题, 根因已在 chain33 account 层
// 修复(chain33 v1.72.0, chain33#1377/#1379), 本层为纵深防御, 所以"自我转账被拒绝"的断言在分叉前后
// 均成立, 并不依赖本层改动。本层改动实际固化的行为是:
//   - 分叉后落库的 Account.Addr 为规范(小写)形式("normal transfer unaffected" 子用例);
//   - 分叉前保持调用方传入的大小写("pre-fork" 子用例)。
//
// 归一化依赖系统分叉 ForkEthAddressFormat, 该分叉未激活时 ForkJSFixAddrNormalize 不产生效果。

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/33cn/chain33/account"
	"github.com/33cn/chain33/client/mocks"
	"github.com/33cn/chain33/common/address"
	"github.com/33cn/chain33/common/db"
	"github.com/33cn/chain33/rpc/grpcclient"
	"github.com/33cn/chain33/types"
	"github.com/33cn/chain33/util"
	ptypes "github.com/33cn/plugin/plugin/dapp/js/types"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// 测试用 eth 地址: lower 与 mixed 为同一地址的两种大小写形式
const (
	addrNormJSLowerAddr = "0x1a9a5a0bbe37a15e0cf2bd00b65a4a5ce07a3d01"
	addrNormJSMixedAddr = "0x1A9A5a0bbe37a15E0cf2bd00b65a4a5ce07a3d01"
	addrNormJSOtherAddr = "0x2b8c1e6f4d3a2b1c0f9e8d7c6b5a493827160504"
)

var addrNormJSCode = `
function Init(context) {
    this.kvc = new kvcreator("init")
    this.context = context
    return this.kvc.receipt()
}

function ExecInit() {
    this.acc = new account(this.kvc, "coins", "bty")
}

Exec.prototype.mint = function(args) {
    var err = this.acc.execTransfer(this.name, args.from, args.to, args.amount)
    throwerr(err, "execTransfer")
    return this.kvc.receipt()
}
`

// newAddrNormJSConfig 构造启用 eth 地址的测试配置, forkHeight<=0 时分叉取默认注册高度(0, 始终生效)
func newAddrNormJSConfig(forkHeight int64) *types.Chain33Config {
	//Title=local 的配置所有分叉强制为高度0(needSetForkZero), 无法测试分叉前行为,
	//参照 wasm_test.go 将 Title 替换为 chain33, 使 SetDappFork 生效
	cfg := types.NewChain33Config(strings.Replace(types.GetDefaultCfgstring(), "Title=\"local\"", "Title=\"chain33\"", 1))
	//默认配置中 eth 地址驱动禁用([address.enableHeight] eth=-2), 测试启用 eth 地址,
	//模拟支持 eth 地址格式的链(如开启 EVM 的链)
	cfg.GetModuleConfig().Address.EnableHeight["eth"] = 0
	if forkHeight > 0 {
		cfg.SetDappFork(ptypes.JsX, ptypes.ForkJSFixAddrNormalize, forkHeight)
	}
	//地址驱动启用高度为全局配置, 需显式生效
	address.Init(cfg.GetModuleConfig().Address)
	return cfg
}

// initAddrNormJSExec 部署测试合约, 与 jsvm_test.go 的 initExec 逻辑一致, 但使用自定义配置
func initAddrNormJSExec(t *testing.T, cfg *types.Chain33Config, ldb db.DB, kvdb db.KVDB) *js {
	Init(ptypes.JsX, cfg, nil)

	e := newjs().(*js)
	e.SetEnv(1, time.Now().Unix(), 1)
	mockapi := &mocks.QueueProtocolAPI{}
	mockapi.On("Query", "ticket", "RandNumHash", mock.Anything).Return(&types.ReplyHash{Hash: []byte("hello")}, nil)
	mockapi.On("GetConfig", mock.Anything).Return(cfg, nil)
	e.SetAPI(mockapi)
	gclient, err := grpcclient.NewMainChainClient(cfg, "")
	require.Nil(t, err)
	e.SetExecutorAPI(mockapi, gclient)
	e.SetLocalDB(kvdb)
	e.SetStateDB(kvdb)
	//合约名需全局唯一: 包级 codecache 以合约名为 key 缓存 VM, 与其他测试重名会加载到错误代码
	c, tx := createCodeTx("addrnormmint", addrNormJSCode)

	// set config key
	item := &types.ConfigItem{
		Key:  "mavl-manage-js-creator",
		Addr: tx.From(),
		Value: &types.ConfigItem_Arr{
			Arr: &types.ArrayConfig{Value: []string{tx.From()}},
		},
	}
	kvdb.Set([]byte(item.Key), types.Encode(item))

	receipt, err := e.Exec_Create(c, tx, 0)
	require.Nil(t, err)
	util.SaveKVList(ldb, receipt.KV)
	return e
}

// addrNormJSFundExec 向合约执行器账户充值(amount 同时作为主账户初始余额)
func addrNormJSFundExec(t *testing.T, cfg *types.Chain33Config, kvdb db.KVDB, execer, addr string, amount int64) *account.DB {
	acc, err := account.NewAccountDB(cfg, "coins", "bty", kvdb)
	require.Nil(t, err)
	acc.SaveAccount(&types.Account{Balance: amount, Addr: addr})
	_, err = acc.TransferToExec(addr, address.ExecAddress(execer), amount)
	require.Nil(t, err)
	return acc
}

func addrNormJSCallMint(t *testing.T, e *js, from, to string, amount int64) error {
	args, err := json.Marshal(map[string]interface{}{"from": from, "to": to, "amount": amount})
	require.Nil(t, err)
	call, tx := callCodeTx("addrnormmint", "mint", string(args))
	_, err = e.Exec_Call(call, tx, 0)
	return err
}

func TestJSExecTransferAddrNormalize(t *testing.T) {
	userExec := "user." + ptypes.JsX + ".addrnormmint"
	execAddr := address.ExecAddress(userExec)
	amount := types.DefaultCoinPrecision

	//分叉后: 大小写变体自我转账被拒绝且余额不变。该拒绝由 chain33 account 层(>= v1.72.0)保证,
	//移除本层归一化该用例依然通过, 因此它不单独固化本层改动, 仅作端到端的安全性回归
	t.Run("post-fork mixed-case self transfer rejected (account-layer guarantee)", func(t *testing.T) {
		dir, ldb, kvdb := util.CreateTestDB()
		defer util.CloseTestDB(dir, ldb)
		cfg := newAddrNormJSConfig(0)
		e := initAddrNormJSExec(t, cfg, ldb, kvdb)
		acc := addrNormJSFundExec(t, cfg, kvdb, userExec, addrNormJSLowerAddr, amount)

		err := addrNormJSCallMint(t, e, addrNormJSLowerAddr, addrNormJSMixedAddr, amount)
		require.NotNil(t, err, "大小写变体自我转账应被拒绝")
		require.True(t, strings.Contains(err.Error(), types.ErrSendSameToRecv.Error()),
			"归一化后应命中 account 层自我转账检查, 实际错误: %v", err)
		require.Equal(t, amount, acc.LoadExecAccount(addrNormJSLowerAddr, execAddr).Balance, "余额不变, 未造币")
		require.Equal(t, amount, acc.LoadExecAccount(addrNormJSMixedAddr, execAddr).Balance, "归一化后同一账户, 余额不变")
	})

	//分叉后: 正常的不同地址转账不受影响, 混合大小写的 to 归一化后入账到同一账户
	t.Run("post-fork normal transfer unaffected", func(t *testing.T) {
		dir, ldb, kvdb := util.CreateTestDB()
		defer util.CloseTestDB(dir, ldb)
		cfg := newAddrNormJSConfig(0)
		e := initAddrNormJSExec(t, cfg, ldb, kvdb)
		acc := addrNormJSFundExec(t, cfg, kvdb, userExec, addrNormJSLowerAddr, amount)

		otherMixed := "0x2B8c1e6f4d3a2b1c0f9e8d7c6b5a493827160504"
		err := addrNormJSCallMint(t, e, addrNormJSLowerAddr, otherMixed, amount/2)
		require.Nil(t, err)
		require.Equal(t, amount/2, acc.LoadExecAccount(addrNormJSLowerAddr, execAddr).Balance)
		require.Equal(t, amount/2, acc.LoadExecAccount(addrNormJSOtherAddr, execAddr).Balance)
		require.Equal(t, addrNormJSOtherAddr, acc.LoadExecAccount(addrNormJSOtherAddr, execAddr).Addr,
			"分叉后 to 归一化为小写")
	})

	//分叉前: dapp 层不做归一化(保持原代码路径), 但 account 层已按 FormatAddrKey 归一化后的
	//地址比较 from==to, 大小写变体自我转账同样被拒绝, 不会造币
	t.Run("pre-fork dapp layer not normalized", func(t *testing.T) {
		dir, ldb, kvdb := util.CreateTestDB()
		defer util.CloseTestDB(dir, ldb)
		cfg := newAddrNormJSConfig(1000000)
		require.False(t, cfg.IsDappFork(1, ptypes.JsX, ptypes.ForkJSFixAddrNormalize))
		e := initAddrNormJSExec(t, cfg, ldb, kvdb)
		acc := addrNormJSFundExec(t, cfg, kvdb, userExec, addrNormJSLowerAddr, amount)

		err := addrNormJSCallMint(t, e, addrNormJSLowerAddr, addrNormJSMixedAddr, amount)
		require.NotNil(t, err, "account 层已按归一化地址拒绝自我转账")
		require.True(t, strings.Contains(err.Error(), types.ErrSendSameToRecv.Error()),
			"应命中 account 层自我转账检查, 实际错误: %v", err)
		require.Equal(t, amount, acc.LoadExecAccount(addrNormJSLowerAddr, execAddr).Balance, "余额不变, 未造币")

		// 分叉前 dapp 层不做归一化: 新账户的 Addr 保留传入的混合大小写
		otherMixed := "0x2B8c1e6f4d3a2b1c0f9e8d7c6b5a493827160504"
		require.Nil(t, addrNormJSCallMint(t, e, addrNormJSLowerAddr, otherMixed, amount/2))
		require.Equal(t, otherMixed, acc.LoadExecAccount(addrNormJSOtherAddr, execAddr).Addr,
			"分叉前 dapp 层不做归一化, 新账户 Addr 保留传入大小写")
	})
}
