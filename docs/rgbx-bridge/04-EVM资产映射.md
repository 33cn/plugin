# 跨链资产的 EVM 映射方案

把桥接进来的跨链资产（XBTC、RGB20 USDT 及其他已登记的 RGB20 合约资产）在 chain33 自带的
`evm` 上暴露为标准 ERC20。**P1（只读预编译 + 包装合约 + 单测）与 P2（transfer + 授权注册表 +
fork 门控 + E2E 场景）已实现**；P3（EVM 内 burn 直接发起提现）暂缓，见 §6。

## 1. 结论与边界

采用**同链预编译 + ERC20 包装合约**方案：EVM 里的余额就是 `rgbx` 账户库里那笔余额，不另铸一份。

| 维度 | 结论 |
| --- | --- |
| 账本 | 单一，仍是 `rgbx` 执行器下的 `account.DB` |
| 跨链证明 | 不需要（同一条链内读写） |
| 新增信任边界 | 无（只新增一个受限的合约可调用入口） |
| 共识改动 | 有：新预编译 + 新 fork（`ForkEVMRgbxMapping`）+ 硬依赖既有 `ForkEVMTransferRevert` 与 `ForkEVMCompat` |
| 反向（EVM → 比特币） | P3，暂缓，见 §6 |

不适用外部公链 EVM。若目标是外部 EVM，需要 TSS 组签名 + 目标链验签 + burn 去重的跨链证明桥，
是另一套系统，不在本文范围内。

## 2. 现状与前置核验（P0）

已确认并落地的前置条件：

1. **地址驱动**：bityuan 主链 EVM 配置 `addressDriver="eth"`。EVM 用户使用 **eth 格式（0x 小写）
   的 chain33 地址**；预编译读写 rgbx 账户库时直接使用 `Address.String()`，不引入额外地址映射层。
   EVM 交易的签名地址类型用 `wallet sign -p 2`（eth 地址格式），使 `tx.From()` 与 EVM 地址一致；
   eth 地址与 base58 地址在 rgbx 账户库里是**两个独立 key**，btc-format rgbx 账户余额对 EVM 账户不可见。
2. **跨执行器写态**：EVM `MemoryStateDB` 可以写 `mavl-rgbx-*` 键，前提是 `rgbx` 执行器实现
   `IsFriend`（见 §4.3）；写入沿用 token 预编译的 `capturePreState` + `transferChange` + 回执 KV
   路径，`checkKV` 与 EVM 回滚都生效。
3. **精度与金额**：账户库为 `int64`；映射资产要求 `CrossChainInfo.precision` 不是 `PrecisionUnknown`
   哨兵且 `<= MaxPrecision`（8）。`transfer` 对 uint256 金额做 `int64` 范围与 `> 0` 检查。

## 3. 架构

| 组件 | 位置 | 职责 |
| --- | --- | --- |
| 预编译 | `plugin/dapp/evm/executor/vm/runtime/rgbx.go`，地址 `0x0000000000000000000000000000000000200003` | `register(string)`、`balanceOf` / `totalSupply` / `decimals` / `transfer` |
| 库合约 | `plugin/dapp/evm/contracts/rgbx/PreRgbxToken.sol` | 对预编译的调用封装，供包装合约引用 |
| 包装合约 | `plugin/dapp/evm/contracts/rgbx/RgbxToken.sol` | 每个资产一份 ERC20 包装：`name` / `symbol` / `decimals` / `totalSupply` / `balanceOf` / `allowance` / `approve` / `transfer` / `transferFrom`；构造函数调用 `register(symbol)` |
| 绑定 | `plugin/dapp/evm/contracts/rgbx/generated/` | go binding（ABI + 编译后的 wrapper 部署字节码） |
| 授权注册表 | EVM 状态：`mavl-evm-rgbx-token-<wrapper>` 与 `mavl-evm-rgbx-symbol-<SYMBOL>` | 包装合约地址 ↔ 跨链账户符号（1:1 绑定，注册后不可改绑） |
| 只读查询 | `evm` 执行器 `Query_RgbxWrapper(symbol)` | 返回某跨链账户符号当前绑定的包装合约地址；未登记返回 `ErrNotFound` |

地址顺延现有分配：`0x…200001` 为 `token`，`0x…200002` 为 `comflix`，`0x…200003` 为 `rgbx`。

### 3.1 数据来源

| 方法 | 来源 |
| --- | --- |
| `balanceOf` | `rgbx` 账户库 `LoadAccount(addr).Balance`（账户符号为映射符号，如 `XBTC`） |
| `decimals` | `CrossChainInfo.precision`（由映射符号反查 `CrossChainInfo`，校验 `WrappedSymbol` 一致） |
| `totalSupply` | `rgbx` 供应量台账 `OperationSupply.Minted - Burned`（`mavl-rgbx-opsupply-<SYMBOL>`） |
| `transfer` | `rgbx` 账户库 `Transfer`，先过 EVM 账户黑名单 `isBlockedAccount`，并记录 revert 前状态 |

金额口径与 `token` 预编译一致：账户库是 `int64`，`decimals` 只作为展示与换算依据，不做缩放。
`totalSupply` 与余额来自同一本账，恒等式 `Σbalance == totalSupply` 在 rgbx 侧已成立（未进行过 rgbx
充值/提现操作时供应量记录缺失，按 0 处理）。

### 3.2 包装合约部署与注册

每个资产部署一份 `RgbxToken` 包装合约（构造函数参数 `name_`、`symbol_`）。构造函数调用预编译的
`register(symbol_)`，将**当前合约地址**与符号绑定；注册前校验：

- 注册无权限限制（permissionless）：任何部署者只要部署的创建代码是官方模板即可注册；
- 注册时序：只能在 `ForkEVMRgbxMapping` 激活后（且 `ForkEVMTransferRevert`、`ForkEVMCompat` 均已
  生效）进行，先到先得；fork 前预编译返回空成功，包装合约构造函数因返回值不是 32 字节而 revert，
  因此**无法 fork 前预注册**，也没有管理员预留或特权注册路径；
- 合约创建代码必须是官方模板：`register` 校验创建交易 init code 前 4758 字节（官方 `RgbxToken.bin`
  创建字节码）的 SHA-256 命中 `creationCodePrefixHash`（模板版本列表只增不改；创建字节码后只能
  追加 ABI 编码构造参数）；非 `register` 路径信任已注册包装合约查找（能完成注册即说明构造时通过了
  官方模板校验）；
- 符号归一化为大写，只允许 ASCII 字母/数字/下划线，长度上限 `MaxMappedSymbolLength`
  （`2 * MaxAssetSymbolLength`，超长输入在 Trim/大写/资产后缀枚举前直接拒绝）；
- 符号必须能在 `CrossChainInfo` 中解析到已登记资产，且精度可用；
- 地址与符号均只能绑定一次：同一合约不能改绑其它符号，同一符号不能被第二个合约绑定；重复提交
  同一组绑定幂等成功。fork 激活后的首个合法注册者决定该符号的包装合约地址与构造函数 `name()`。

包装合约的 ERC20 语义（`allowance` / `approve` / `transferFrom`）在合约内维护；所有实际余额变动
都落到预编译 → `rgbx` 账户库。

## 4. 安全设计

`token` 预编译的 `from` 取自 calldata，依赖"包装合约由官方模板部署 + Solidity 里
`from = msg.sender`"兜住。本方案收紧为：

1. **授权注册表**：包装合约必须先注册并与唯一 symbol 绑定；未注册的调用直接 revert。
   恶意合约无法自建通道（只有官方模板创建代码能通过校验）。注册无权限限制且先到先得：任何
   部署者都可在 fork 激活后抢占一个合法 symbol，fork 激活区块可能存在注册竞争；官方模板代码
   不可变且无特权函数，因此首个注册者只决定包装合约地址与构造函数 `name()`，不改变资产语义，
   也不会造成资金损失。前端与部署必须通过 `RgbxWrapper(symbol)` 查询规范的包装合约地址，展示
   元数据（名称/精度等）以链上 `CrossChainInfo` 官方记录为准，不信任包装合约 `name()`。
2. **`from` 由包装合约填入 `msg.sender`**（`transferFrom` 在合约内校验 allowance 后填 `from`），
   预编译只接受已注册包装合约的调用，不接受外部地址直接指定转账方；预编译校验 `from`/`to`
   非零地址。
   **信任假设（无法在预编译内精确强制）**：预编译运行时只能看到本次调用的直接调用者（已注册包装
   合约的地址），看不到包装合约这一层 CALL 的 `msg.sender`，也没有可信的调用栈/原始调用者接口；
   因此预编译无法独立核验 calldata 里的 `from` 是否等于最外层用户的 `msg.sender`。该不变量完全
   由包装合约字节码保证：`transfer` 必须传 `from = msg.sender`，`transferFrom` 必须在合约内校验
   allowance 后再传 `from`（`transferFrom` 的 `from != msg.sender` 是合法路径，所以不能用
   `from == 直接调用者` 这类判据）。`ForkEVMRgbxMapping` 默认关闭（`MaxHeight`）；启用前必须审计/
   核对每个已注册包装合约的源码与部署字节码，且包装合约须由官方模板创建代码部署。
   预编译额外强制校验：`register` 校验 init code 前 `creationCodePrefixLen` 字节的 SHA-256 等于
   `creationCodePrefixHash`（注册无权限限制）；
   非 `register` 路径信任已注册包装合约查找（能完成注册即说明构造时通过了官方模板校验，且链上
   合约代码不可变）；模板字节码变更需追加新模板并配合新 fork 高度。
3. **资产白名单**：只在 `CrossChainInfo` 中登记、`WrappedSymbol` 与登记符号一致、类别合法且
   精度可用的 symbol 可被映射；内部记账符号（`opsupply-`、`crosschain-info-` 等）不可暴露。
4. **fork 门控**：
   - `ForkEVMRgbxMapping`（新 EVM dapp fork，默认 `MaxHeight`，按链显式开启）：未生效时预编译
     返回空成功，模拟"调用空地址"的语义，避免历史区块重放分歧；`rgbx.IsFriend` 也要求该 fork；
   - 所有写路径（注册、transfer、`IsFriend` 放行 rgbx 账户写入）额外要求
     `ForkEVMTransferRevert` 已生效，否则 fail-closed（保证 snapshot 回滚可用）；
   - `ForkEVMCompat` 是硬前置：`ForkEVMRgbxMapping` 已生效而 `ForkEVMCompat` 未生效时，预编译所有
     方法（含读取）返回 `ForkEVMCompat is not active`，注册/transfer 被拒绝，`IsFriend` 返回
     false；生产配置必须保证 `ForkEVMCompat` 激活高度不晚于 `ForkEVMRgbxMapping`。
5. **黑名单一致**：与 `token` 路径共用同一份 EVM 账户黑名单判定（`from`/`to` 任一命中即拒）。
6. **金额与精度校验**：`transfer` 拒绝 `uint256 → int64` 溢出、零/负金额；`decimals` 与
   资产解析拒绝 `PrecisionUnknown` 哨兵及超上限精度。
7. **跨执行器写态限制**：`rgbx.IsFriend` 只放行 EVM 执行器（含 `user.evm.*`）对
   `mavl-rgbx-<UPPERCASE_SYMBOL>-<addr>` 普通账户键的写入，且符号必须是当前已登记、精度可用的
   映射资产；`exec-` 账户键、内部前缀键一律拒绝。
   不变量：**这些账户键的唯一写入口是 RGBX 预编译的 `transfer`（`RgbxTransfer`）**。`IsFriend`
   无法识别 EVM 调用栈，只按交易执行器前缀与键形放行；新增任何 EVM 侧写 rgbx 状态的路径必须走
   该预编译，或在此收口（拒绝矩阵见 `plugin/dapp/rgbx/executor/is_friend_test.go`）。

## 5. 分期与实现状态

| 阶段 | 内容 | 状态 / 交付 |
| --- | --- | --- |
| P0 | 前置核验 | 已完成，见 §2 |
| P1 | 只读预编译 + 包装合约 + 单测 | **已实现**：`balanceOf` / `decimals` / `totalSupply` 与 rgbx 状态（账户库 / CrossChainInfo / OperationSupply）逐个对齐；单测覆盖读取、注册校验负例 |
| P2 | `transfer` + 注册表 + fork 门控 + E2E | **已实现**：transfer、注册表、fork 门控、`IsFriend`、回滚/checkKV 单测；E2E harness `plugin/dapp/rgbx/cmd/ci/scripts/evm_mapping_test.sh` 覆盖 BTC 充值 → 转 eth 格式账户 → 包装合约部署 → 读接口对账 → EVM 转账 → 转回普通地址 → 提现，以及超额转账/重复符号注册与恶意模板负例 |
| P3 | 反向：EVM 内 burn 直接发起提现 | **暂缓**（见 §6） |

当前 P1/P2 交付边界：用户提现走"EVM 账户经现有 rgbx transfer 转回普通链地址 → 现有提现接口"，
或在 EVM 账户上使用 eth 地址格式签名的现有 rgbx 提现接口（`--signAddrType 2`）。

### 5.1 测试覆盖与运行入口

- 单测：
  - `plugin/dapp/evm/executor/vm/runtime/rgbx_test.go`：fork 门控（含 `ForkEVMCompat` 硬前置、
    fork 前注册失败）、注册权限/符号长度/资产/精度校验、1:1 绑定、读接口与 rgbx 状态一致、
    transfer 余额/回滚/黑名单/溢出/零地址/自转账余额检查负例。
  - `plugin/dapp/evm/executor/vm/runtime/rgbx_wrapper_test.go`：部署编译后的 wrapper 字节码，
    验证构造函数注册与 balanceOf / decimals / totalSupply / transfer（含超额与自转账回滚、
    transferFrom 自转账回滚不扣 allowance、重复符号拒绝、无权限注册）。
  - `plugin/dapp/evm/executor/transfer_revert_rgbx_checkkv_test.go`：生产 StateDB 形制下的
    `checkKV` + 回滚（转账与注册表写入）。
  - `plugin/dapp/rgbx/executor/is_friend_test.go`：IsFriend 放行/拒绝矩阵（EVM 执行器、账户键形状、
    已登记资产、fork 门控）。
  - `plugin/dapp/evm/executor/fork_config_test.go`：`ForkEVMRgbxMapping` 默认 `MaxHeight` 与配置文件声明检查。
- 合约产物一致性：`plugin/dapp/evm/contracts/rgbx/check_artifacts.sh`（CI `ci_rgbx` 前置步骤）用
  固定 solc 0.8.39（optimizer runs=200、berlin）重编 `.sol`，校验 `RgbxToken.bin`/`.abi`、
  `generated/rgbx.go` 与运行时 `creationCodePrefixLen/Hash` 常量一致；单测
  `TestRgbxTokenArtifactMatchesTemplateHash` 校验 `.bin` 与运行时常量。
- E2E（regtest harness）：`plugin/dapp/rgbx/cmd/ci/scripts/evm_mapping_test.sh`，由
  `plugin/dapp/rgbx/cmd/ci/testcase.sh` 在 P2WSH 充值之后调用，并复用同链上已登记的包装合约。主链测试配置在
  `docker-compose.sh::config_main` 渲染 `addressDriver="eth"`、`preCompile.superManager`（供 `token` 预编译使用）及低高度
  EVM fork（`ForkEVMTransferRevert=0`、`ForkEVMCompat=0`、`ForkEVMRgbxMapping=0`），并启用主链
  ethrpc（`[rpc.sub.eth] enable=true`、`httpAddr="0.0.0.0:8545"`，compose 发布 `8545:8545`）。
- 一键环境前置：`./docker-compose.sh env` 在主链/DKG 与 `run_rgb20_env`（含重新发行 RGB20 测试资产
  与精度回填）之后调用 `run_evm_env`，自动补足 `EVM_ACCOUNT` gas coins、部署/复用配置资产的包装合约
  并校验注册表与只读字段，随后打印 EVM RPC 与包装合约地址；该步骤不需要 BTC 充值或用户资产转账，
  也不运行完整转账/提现场景。

## 6. 反向路径（P3，暂缓）

**可行性结论**：技术上可行。若 EVM 内 burn **只**创建一条 `Locked` 状态的既有提现记录（复用
`Exec_Withdraw` 的锁定 + 操作台账 + pending payload），不改动 `formatWithdrawFinalKey` 的
`settled`/`released` 二值终态语义即可闭合（同一笔 burn 仍只有一个结算域消费它）；若要让 EVM burn
直接进入另一个独立结算域，才需要把终态键扩成三值并在所有读取点（结算、解锁、加价、放弃、查询）
互查。

实现上不建议在预编译里重写这套写态逻辑，应把提现记录的构造与写入抽成执行器与预编译共用的
包级辅助函数，避免两份实现漂移；EVM 侧销毁同样必须计入提现窗口限额与熔断判定，不能成为绕过通道。

P3 暂缓前需要拍板的开放项：

- **地址口径**：EVM 侧 `from` 为 eth 格式（0x）地址，提现台账 / pending / unlock 的 owner 与
  地址键如何统一（保持 0x 字符串还是映射到链地址格式）。
- **注册表归属**：授权注册表是否由 EVM 执行器侧治理（例如后续限制注册者）管理，还是迁到 rgbx 治理流程。
- **burn 语义**：EVM burn 仅生成既有 `Locked` 提现记录，还是引入独立结算域（后者需要三值终态键）。

## 7. 尚未决定 / 后续

- P3 上述三项开放项。
- 注册表目前每个资产一份 wrapper 合约（便于各自命名与元数据），未提供工厂合约；是否提供统一工厂
  留作后续易用性优化。
- `name` / `symbol` 当前由包装合约构造参数提供，地址与符号绑定写入注册表时只校验符号与
  `CrossChainInfo.WrappedSymbol` 一致，不强制 `name()` 与链上记录一致；注册是 fork 激活后的先到
  先得，因此展示名称与包装地址必须经 `RgbxWrapper(symbol)` 与链上官方 `CrossChainInfo` 元数据
  校验，不得直接信任 `name()` 或假定固定地址。
- 多链部署时 `CrossChainAssetPrefix` 非 `X` 的资产解析已通过枚举映射符号后缀兼容，但包装合约符号
  仍应与链上 `WrappedSymbol` 保持一致。
