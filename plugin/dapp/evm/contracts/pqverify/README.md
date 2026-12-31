# CIP-002：PQVERIFY 和 ERC-1271 示例

**决议：隔离原生 pq-v2 调用者，不做 20 字节映射。** 合约钱包或桥可以由受支持的外层账户代发交易，在合约内部验证另一把 PQ 公钥对指定摘要的签名。验证成功不会改变 `msg.sender`，不会创建映射账户、转移原生余额或消耗原生 PQ 账户的 nonce。此功能不修改 `ecrecover`，也不把 PQ 签名放入 `(v,r,s)`。

## 预编译接口（待链方评审，默认关闭）

- 候选地址 `0x0000000000000000000000000000000000200004`，沿用本链自定义预编译地址段。`[fork.sub.evm]` 的 `ForkEVMPQVerify` 默认 `-1`（`MaxHeight`）。仅在执行区块高度达到所配置的 H 后生效；无显式系统分叉配置的 local/旧平行链自动归零不视为启用。
- `CALL` / `STATICCALL` 直接传 7,804 字节：`publicKey[32] || digest[32] || signature[7740]`，没有方法选择器、偏移、长度或填充。核心 `leansphincs.VerifyPrecompile` 原样验证传入的摘要，不再做消息哈希。这里的 32 字节是**公钥**，不是地址哈希。
- 返回一个 32 字节 ABI 布尔值：成功为 `1`，错误摘要、错误签名或长度不符为 `0`。两种情况均预扣固定 **100,000 gas**；不足时为 OOG，无返回值。不要只检查低级调用的 `success`，也不要附带金额：返回 `0` 不会让转账回滚。
- H 之前仍按普通地址处理，H 起同址的旧代码不再优先于预编译。**上线前核对地址占用、历史交易、定价和激活高度**；不要在未激活的链上信任样例。旧代码也可能返回 `1`，不能以调用结果探测是否激活。

## 调用样例

`PQSignatureValidator.sol` 是只读适配器，不是完整钱包。构造时固定 `bytes32` 公钥；`isValidSignature(bytes32,bytes)` 返回 ERC-1271 魔数 `0x1626ba7e` 或失败值 `0xffffffff`。合约用 `abi.encodePacked` 组帧，以 `STATICCALL` 调用预编译，同时检查返回长度和值。应用必须自行绑定链 ID、合约、操作参数、nonce、期限等并实施防重放。这里的应用摘要**不是** Chain33 原生交易签名域 `C33-PQ-TX-v1`。

以下命令从 `plugin/dapp/evm` 目录运行。测试向量来自 Chain33 `system/crypto/leansphincs/leansphincs/testdata/ethlib_vectors.json` 的 `lean_known_answer`，按上面的三个字段顺序拼接（EthLib aa99d5f，CC0-1.0）。测试公钥仅用于演示。

```bash
frame=$(cat executor/vm/runtime/testdata/pqverify.hex)
key=0x${frame:0:64}
digest=0x${frame:64:64}
sig=0x${frame:128}
artifact=contracts/pqverify/PQSignatureValidator
# 示例假设币精度为 1e8、签名类型为 secp256k1。请按目标链调整预算。
chain33-cli evm create --code "$(cat "$artifact.bin")" --abi "$(cat "$artifact.abi")" \
  --parameter "constructor($key)" --signID 1 --fee 0.01
```

上一步只输出裸交易。由支持的账户通过钱包签名、广播，等部署成功后，把回执中的合约地址赋给 `validator`，再查询：

```bash
abi_dir=$(mktemp -d)
cp "$artifact.abi" "$abi_dir/${validator:?请设置部署后的地址}.abi"
chain33-cli evm query --path "$abi_dir/" --address "$validator" \
  --input "isValidSignature($digest,$sig)"
```

预期返回 `0x1626ba7e`（字节数组 `[22 38 186 126]`）；更换摘要或截短签名应返回 `0xffffffff`。无需节点的端到端 VM 用例 `TestPQVerifyERC1271` 会实际部署下面的编译产物，核对插件与以太坊 ABI 编码并检查返回字节。

## 复现编译和 gas 测量

已附 `.abi` 和创建字节码 `.bin`，测试不依赖 Node.js。如需重编（solc 0.8.39、Berlin、optimizer runs=200）：

```bash
tools=$(mktemp -d)
npm install --prefix "$tools" --no-save solc@0.8.39
NODE_PATH="$tools/node_modules" node contracts/pqverify/compile.js
```

```bash
go test -p 2 -mod=readonly ./executor ./executor/vm/runtime -run '^TestPQVerify' -count=1 -v
go test -p 2 -mod=readonly ./executor/vm/runtime -run '^$' -bench '^BenchmarkPQVerify$' -benchtime=200ms -benchmem
go test -p 2 -mod=readonly . ./types ./rpc ./commands ./executor -run '^(TestPQCaller|TestPQNetworkFee|TestUnsignedFee|TestEVM.*Fee|TestTransferWalletFeeCheck)' -count=1
```

| 测量位置 | 本样例的 gas |
| --- | ---: |
| 直接进入预编译（不含上层开销） | 100,000 |
| 执行器直接调用，含此向量的 intrinsic 145,468 | 245,468 |
| VM 部署适配器，不含交易 intrinsic | 145,715 |
| VM 调用适配器，合法 / 错误签名 | 121,867 / 121,863 |
| VM 调用适配器，长度错误 / 分叉前空地址 | 523 / 21,668 |

VM 数据由上述固定字节码和向量测得，不代表其他交易的预算。一次 Apple M4 Pro（darwin/arm64）预编译基准为 216,475 ns/op、449,012 B/op、2,121 allocs/op；这不是跨平台定价依据，启用前仍须评审区块资源上界。

## 原生调用者、预检和历史回放

- 原生 `EncodeSignID(262,5)` 从驱动可用起（含提前启用的 Stage A）就不可直接部署、调用或转账。`CheckTx` 和 `Exec` 返回 `ErrUnsupportedPQCaller`；显式 pq-v2 查询、两种估算及创建地址计算同样拒绝。不得覆盖 `From` 绕过，不截断、不替换为零地址。这里与 `ForkEVMPQVerify` 无关。
- 开启执行器预检的普通交易在 mempool 即被拒，不扣费。不能把这一结论推广到关闭预检、交易组非首成员或直接出块：核心可能在执行器拒绝前已扣费，产生仅含费用和错误的 `ExecPack`；EVM 业务状态及 nonce 不推进。
- 合法 BTC / ETH 沿用历史地址规则。旧的非 PQ 调用者解码失败，在 `ForkQuantumV1` 之前回放时保留原有错误字节而不触发 panic；此后用业务错误。若目标链此前已开放 Stage A，部署前还需排查是否有历史 PQ → EVM 失败回执，不能直接假定其错误字节相同。

## 网络费与 gas 是两项检查

- `evm create/call` 和 `evm.CreateDeployTx/CreateCallTx/CreateTransferOnlyTx` 仅构造单笔裸交易。可用 `--signID` / `signID` 提示编码后的签名类型，提示只放在估费副本，不写入裸交易。`0` 表示未知，只是报价，最终签名端必须按实际类型重算。原生 PQ 类型不支持；合约参数内的 PQ 签名按普通 payload 字节计费。
- `evm transfer` 交给核心钱包 `Chain33.SignRawTx`，按返回的签名和编码大小复核 `CheckSign`、最低费及上限后才发送。CLI `--fee` 以币计，RPC `fee` 以最小单位计。先设置 nonce、chain ID，再按链费率计算网络最低费；沿用原有预算高于最低费时额外加一次的约定，并计入 Fee 编码导致的跨段增长。普通收费单笔的 `tx.Fee` 同时给出 1:1 gas 上限；只满足字节费并不保证能支付 intrinsic 和执行开销，转账默认预算 0 时也应检查。
- 费率 12,345 下，真实 PQ 签名交易 7,999 / 8,000 字节对应 8 / 9 段，最低费 98,760 / 111,105；含驱动余量的估算均为 111,105。这是网络费测试，不表示允许其作为 EVM caller。`TestPQCallerMempool` 用真实 solo 节点检查旧签名成功、缺费拒绝、PQ 足额仍被隔离及余额不变。
- 此入口不提供离线 PQ 签名，也不重签已有签名或交易组。组费重算和 Header 重建交给核心钱包；不能靠改一笔已签成员补费。PQ 签名计数由实际签名端管理，恢复后用量未知不得按零处理；本适配器只验签，不使用本地签名次数。
