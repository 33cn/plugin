# RGBX 配置说明手册（运维/测试）

本文档仅说明配置项及含义，覆盖：

- Chain33 主链配置
- Chain33 平行链配置
- Neutrino 子配置（`rpc.sub.light.neutrino`）
- Bitcoin 节点关键配置

## 1. 配置文件范围

建议按职责拆分为三类配置：

- 主链配置（示例：`chain33.toml`）
- 平行链配置（示例：`chain33.para.toml`）
- BTC 节点配置（示例：`bitcoin.conf` 或等价启动参数）

其中跨链相关核心段落在主链和平行链里分别是：

- 主链：`[exec.sub.lightclient]`、`[exec.sub.rgbx]`
- 平行链：`[rpc.sub.light]`、`[rpc.sub.light.neutrino]`、`[rpc.sub.light.neutrino.btcRPC]`、`[rpc.sub.light.neutrino.tss]`

## 2. Chain33 主链配置项

### 2.1 `[exec.sub.lightclient]`

- `btcNetName`
  - 含义：BTC 网络类型
  - 常用值：`regtest`、`testnet`、`mainnet`
- `btcCheckpointHeight` (int) / `btcCheckpointHash` (string) / `btcCheckpointHeader` (string)
  - 含义：**部署期配置的 BTC 区块头锚点**（高度 + 该高度区块的 `getblockhash` 哈希，64 位十六进制，
    输出统一小写，输入大小写均可；以及该区块完整的 80 字节原始区块头序列化 hex，160 位十六进制）。
    不配置或高度/哈希都为空 = 关闭，只使用 btcd `chaincfg` 内置锚点。
  - `btcCheckpointHeader` 是执行器 bootstrap 校验难度与上下文所需的受信任锚点头：
    配置了 checkpoint 时**必填**；其推导出的区块 hash 必须等于 `btcCheckpointHash`；高度必须落在
    难度调整周期边界（`height % (TargetTimespan/TargetTimePerBlock) == 0`，mainnet/testnet 为 `2016`）。
    可用 `bitcoin-cli getblockheader <hash> false` 获取该 hex。
  - **生产上只需在主链节点配置这一处**（`[exec.sub.lightclient]`）：主链执行器把它作为共识信任根
    `btcCheckpointTable` 的最高锚点（`Query_GetBtcCheckpoint` 返回它）；**`isOfficialNode=true` 的
    para 官方节点**的 neutrino 中继启动时向主链查询同一个锚点并自动采用（bootstrap 起点 = `height + 1`，
    写入自己的 `ChainParams.Checkpoints`），**para 节点通常不需要配置本段**。非 official 节点不运行
    neutrino 中继（不调用 `initOfficialNeutrinoRuntime`/`submitBitcoinHeaders`），只在 `initNeutrinoConfig`
    里按本地 `[exec.sub.lightclient]` + 内置 chaincfg 校验。**不要**在
    `[rpc.sub.light.neutrino]` 里配置这组字段。
  - **必须成对/成组出现**：只配高度或只配哈希、缺少 `btcCheckpointHeader`、高度 ≤ 0、非法 hex / 长度不为 64、
    高度不在难度周期边界（`height % 2016 != 0`，mainnet/testnet）、锚点头 hash 与 `btcCheckpointHash` 不符、
    或（网络有内置锚点时）高度不严格高于内置最高锚点，都会让节点**启动失败**（fail-closed）。
    没有内置锚点的网络（signet/testnet4/regtest/simnet）允许配置任意边界高度 + 合法哈希与对应头
    （供测试网使用）。
  - **与内置锚点的关系**：配置的锚点必须是 synced 之后**最高**的锚点（严格高于 btcd 内置最高锚点；
    mainnet 内置最高 `810000`、testnet3 `2344474`）。它会成为执行器的最高锚点（`Query_GetBtcCheckpoint`
    返回它）和中继的 bootstrap 起点（`configuredHeight + 1`），因此不要填一个链上没有/深度不足的块。
  - **para 节点可选本地配置（必须与主链一致）**：若某个节点（如 para）的 `[exec.sub.lightclient]`
    也配了这组字段，会在中继里与主链锚点比对（fork 已激活时在启动期比对，未激活时在激活后解析锚点时
    比对）：**高度与哈希必须完全一致，否则节点 fail-closed 报错退出（不会静默覆盖）**。para 节点即使
    `[fork.sub.lightclient] Enable=-1`，配了该段也可供 neutrino 读取（执行器禁用时不要求执行器启动校验）。
    **前提**：`Enable=-1` 要真正生效，para 配置必须设置 `EnableParaFork=true` 或提供完整
    `[fork.system]`（chain33 的 `needSetForkZero()` 在 `isPara()` 且无 `[fork.system]` 且未设
    `EnableParaFork=true` 时会走 `setForkForParaZero()`，把 `[fork.sub.lightclient] Enable=-1`
    静默压成 0；生产 `chain33.para.toml` 已满足该前提）。
  - **主链配置是共识关键**：所有节点实际使用的锚点都来自主链配置（或主链的 btcd 内置锚点）。主链
    `btcCheckpointHeight/Hash` 改动后，已有 BTC 头链不会回写历史；只能在**全新链/全新头链状态**下设置或
    调整。bityuan 部署仓库模板只需用同一组变量写进主链 `chain33.toml`；para 配置无需复制该段。
  - 示例：
    ```toml
    # 主链 chain33.toml
    [exec.sub.lightclient]
    btcNetName="mainnet"
    btcCheckpointHeight=<height>          # 必须是 2016 的整数倍
    btcCheckpointHash="<hash>"
    btcCheckpointHeader="<raw-80-byte-header-hex>"
    ```
- 提交者授权（无静态配置项）
  - 本执行器不再读取 `[exec.sub.lightclient].commitAddress`。`checkBtcHeaders` 从执行状态读取
    paracross 动态 guardian 节点成员表 `mavl-paracross-nodes-title-<title>`（`types.ConfigItem` 的
    `Arr.Value`；与 `para node join/quit` + 投票维护、与 paracross `getConfigNodes` /
    `Query_GetNodeGroupAddrs` 同源），校验 `tx.From()` 是当前成员。
  - `title` 不在 `[exec.sub.lightclient]` 单独配置：Init 时读取链配置
    `[exec.sub.rgbx].guardianParachainTitle`（trim），为空时取默认值 `user.p.rgbxguardians.`，与 rgbx
    执行器保持同一个取值来源。
  - 成员表缺失、解出为空或解码失败返回 `ErrGuardianNodeGroupUnavailable`；提交者不是当前成员返回
    `ErrIllegalCommitAddress`。两者均 fail-closed，但中继侧不把它们当作永久拒收（授权来源是可变链上
    状态：nodegroup 稍后建立或成员 join/quit 后同一批头可恢复提交），按 transient 重试。
  - 停用方式：确实不需要该执行器时，删除 `[exec.sub.lightclient]` 段并保持
    `[fork.sub.lightclient] Enable=-1`（para 上需同时满足 `EnableParaFork=true` 或完整 `[fork.system]`，
    否则 `-1` 会被 chain33 压成 0、执行器按启用处理）。
- `allowRegtestTimeWarp`
  - 含义：仅用于 regtest 测试场景的时间容错开关
  - 建议：仅在 regtest 打开，生产网络关闭
- BTC 头查询与状态布局（无静态配置项）
  - 逐高度头只存在共识 StateDB 的 `mavl-lightclient-btc-header-<height>`（其中 `<height>` 是十进制
    `%010d` 零填充，例如 `mavl-lightclient-btc-header-0000000001`），使用紧凑编码：只保存原始 80 字节
    BTC 头（version/prevHash/merkleRoot/time/bits/nonce）与高度（约 90 B/高度，原 proto 完整头约
    220–260 B/高度，改编码会改变 stateHash，需重置链状态）。读时重建完整 `BtcHeader`：
    `Hash` / `PreviousHash` / `MerkleRoot` / `Version` / `Time` / `Bits` / `Nonce` 由原始头推导，
    `Confirmations` 由 canonical tip 高度推导，`NextHash` 由相邻的 `height+1` 头推导，`Difficulty`
    保持 0（提交路径不填充该字段）。`btc-lastheader` 仍保存完整 tip 头。
  - `Query_GetBtcHeader` 直接读共识 StateDB，不读 LocalDB。高度高于 canonical tip
    （`btc-lastheader.Height`）的一律按不存在处理（`ErrNotFound`）：reorg 降 tip 不删除状态里新 tip
    之上的旧分支头（StateDB 无有效删除），由这条 tip 边界在查询与共识校验中隐藏它们；后续 canonical
    链在该高度写入新头时自然覆盖旧值。
  - LocalDB 只保留 `hash → height` 查询索引（`LODB-lightclient-btc-hash2height-<hash>`），
    `ExecLocal_BtcHeaders` 不再保存逐高度完整头副本。`Query_GetBtcHeaderByHash` 用索引定位高度后从
    共识 StateDB 读头并校验 hash 一致，不一致（含旧分支索引残留、index 丢失）返回 `ErrNotFound`；旧分支
    hash 索引不主动删除，若后续切回该分支仍可命中。LocalDB 缺失不影响按高度查询，只让按 hash 查询返回
    `ErrNotFound`。
  - StateDB 值的 protobuf 只填 `rawHeader` + `height`（不是完整头），读取必须经
    `lighttypes.DecodeBtcHeaderState`（执行器内统一走 `getBtcHeaderFromState`）；入站 `BtcHeaders`
    交易若携带非空 `rawHeader` 会被 CheckTx 拒绝（`ErrInvalidParam`）。`btc-lastheader` 仍保存提交时
    完整头，其 `Confirmations` 是提交期信息值（共识/中继只用 Height/Hash，且与按高度查询由 tip 推导的
    `Confirmations` 不同步）。
  - LocalDB 查询索引的恢复（`LODB-lightclient-btc-hash2height-*` 丢失时）：重启不会重放历史区块的
    `ExecLocal`；现有重建通道都由版本升级触发（`blockchain.reindex` 在 `LocalDBMeta` 大版本变化时逐
    高度重放，`delAllKeys` 不含 `LODB-<execer>-` 前缀；以及 `[blockchain] enableReExecLocal=true` 配合
    `StoreDBMeta` 大版本变化触发的 `ReExecBlock`，见 chain33 `blockchain/reindex.go`、`restore.go` 与
    `blockstore.AddTxs`），运维无法自行触发。索引丢失只影响 `GetBtcHeaderByHash`（返回
    `ErrNotFound`），按高度查询与共识校验完全走 StateDB；另 localdb 与 statedb 是两次独立提交，崩溃
    窗口内 localdb 可能领先于 statedb，按 hash 查询有 StateDB hash 校验兜底。

### 2.1.1 BTC 头链锚点（bootstrap 信任根）

头链在链上**没有原生锚点**，若放任不管就是"谁先提交谁定义这条链"：攻击者把难度位设成网络最大目标
（PoW sanity 只校验"自己的 hash ≤ 自己声明的 Bits"，必过）即可秒挖出第一个头，并在同一个难度调整
窗口内一路自造头，凭空造出承载伪造充值交易的"比特币链"。因此 bootstrap（链上还没有任何 BTC 头）
时的首个头必须锚定到**该网络的真实链**：

1. **本网络存在锚点时**：首个头必须正好是 `height == 最高锚点高度 + 1` 且 `previousHash == 最高锚点
   hash`；该最高锚点必须有受信任的锚点头上下文（部署期 `btcCheckpointHeader`，否则 fail-closed 报错）。
   创世入口与旧锚点子块一律拒绝；
2. **本网络没有任何锚点时**：只接受直接接创世——高度为 1 且 `previousHash` == 该网络创世 hash
   （或创世块本身；由 btcd `chaincfg` 给出，无需维护）。

受信任锚点头在 bootstrap 时按紧凑编码写入共识 StateDB，作为后续批次的难度/上下文父链；
锚点后第一个头即强制校验期望难度（不再跳过 context），MTP 样本不足的锚点边界窗口仅跳过 MTP。

锚点表定义在 `plugin/dapp/lightclient/executor/btcd_validate.go` 的 `btcCheckpointTable`，来源为
**btcd 内置 chaincfg checkpoint + 部署期配置的锚点**：

- **内置来源 = btcd 的 chaincfg checkpoint**：格式仍是 `网络 → 高度 → 该高度区块的 hash`（`getblockhash`
  口径），键为 btcd 的 `wire.BitcoinNet`，由 `init()` 按 `ltypes.GetBtcChainParams`（中继侧共用同一份
  net→params 映射）从 `chaincfg.*.Checkpoints` 生成。当前各网络最高锚点：**mainnet `810000`**、
  **testnet3 `2344474`**（regtest/testnet4/signet/simnet 无内置锚点）。
- **部署期锚点 = `[exec.sub.lightclient]` 的 `btcCheckpointHeight` + `btcCheckpointHash` + `btcCheckpointHeader`**（见 2.1；高度须为 2016 周期边界）：
  这是**主网上线推荐的更新鲜起点**做法，不需要改插件代码。配置在主链节点后：
  - 执行器把它追加进 `btcCheckpointTable`（必须是最高锚点，`Query_GetBtcCheckpoint` 返回它）；
  - **`isOfficialNode=true` 的 para 官方节点**才启动 neutrino 中继：中继启动时向主链查询
    `Query_GetBtcCheckpoint`，把主链锚点追加进自己生效的 `chaincfg.Params.Checkpoints`，并据此推出
    bootstrap 起点 `configuredHeight + 1`（见 4.1.1）。非 official 节点不参与中继查询/提交，只在
    `initNeutrinoConfig` 按本地 `[exec.sub.lightclient]` + 内置 chaincfg 校验。
  - **生产只需主链配这一处**：para 节点无需复制 `[exec.sub.lightclient]`；若某节点本地也配了
    `btcCheckpointHeight/Hash`，必须与主链锚点完全一致，否则在启动期或 fork 激活后的锚点解析阶段
    按 fail-closed 报错退出（不静默覆盖）。
  - 主链尚未就绪 / 查询失败时，中继启动会持续重试（不建 ChainService）、不下发任何 BTC 头；主链明确
    返回无锚点（`height=0`）时，只有**无内置锚点网络**（signet/testnet4/regtest/simnet）按无 checkpoint
    网络行为继续；有内置锚点网络（mainnet/testnet3）会判定为 mismatch 并按 fail-closed 报错退出。
  配置的锚点要选**深度确认**的块（例如当前 tip 往前 1000+ 个块），且只在**全新链/全新头链状态**下设置；
  已有 BTC 头链的节点不要更换锚点。获取方式：在可信的自有 Bitcoin 节点上对目标高度执行
  `getblockhash <height>`（例如 `bitcoin-cli getblockhash <height>`），把输出（64 位 hex）填进
  `btcCheckpointHash`。bityuan 部署仓库的 `chain33.toml` 模板只需用同一组变量写进主链配置，
  para 官方节点无需复制（其 neutrino 中继启动时自动跟随主链锚点；非 official 节点不跑中继）。
- **锚点随 btcd 版本变化**：`TestBtcCheckpointTableGolden` 钉住了内置最高锚点，**升级 btcd 会让它变红**——
  那是一次显式事件：锚点集合同时影响执行器**和中继**（neutrino 把自己的头链硬锚在 btcd 的 checkpoint 上，
  同步到该高度时 hash 必须相同，否则断 peer 并回滚头库），需要确认所有节点配置一致（部署期锚点与 btcd
  版本一致）。各节点/本地配置与主链锚点不一致时，中继启动或 fork 激活后解析锚点会按 fail-closed 报错退出
  （panic），bootstrap 起点断言也会拒绝提交不配套的批；链上头链不再只有"静默停滞"一种表现。
- **头链提交起点 = 生效锚点表最高锚点 + 1**（主链配置了部署期锚点时就是 `btcCheckpointHeight + 1`；
  没有锚点的网络 → `1`）。中继启动时向主链执行器查询锚点后推出（见 4.1.1）。
- **仍保留编译期扩展层 `extraBtcCheckpoints`**（主网上线用部署期配置即可，不必用它）：必须**完整重述**
  chaincfg 的每一条锚点（同高度同 hash）、只允许新增**更高**的高度、且不给没有内置锚点的网络扩展。
  违反任一条 → 节点启动直接 panic、CI 单测同时变红（fail-closed，不允许带错表跑起来）。若同时使用部署期配置，
  配置锚点必须严格高于扩展层合并后的最高锚点（或与同高度同 hash 的已有锚点一致）。
- 该表同时用于同步过程校验：链走到表中高度时头 hash 必须与表一致，否则整条链都不是真实链
  （报 `ErrBtcHeaderVerify`）。
- **regtest 默认不要填**：regtest 链每次启动都会重建（btcd `removeRegressionDB`），chaincfg 对它没有锚点；
  仅测试场景需要固定锚点时才配置（必须用全新状态）。signet/testnet4 无内置锚点，允许部署期配置，供测试网使用。

bootstrap（链上还没有任何 BTC 头）时，有锚点的网络首个头必须正好悬在**最高锚点**上（高度 +1、父 hash
= 最高锚点 hash，且该锚点配置了受信任 `btcCheckpointHeader`），无锚点网络只接受接创世，否则报
`ErrBtcHeaderNoAnchor` 并拒收；**错误与日志会一并给出照做就能过的信息**：本网络已知
锚点高度列表、首个头的高度、以及期望的中继提交起点（= 最高锚点 + 1）。注意执行器侧这条信息里的日志键名
是 `expectedRelayStartHeight`（诊断值，其来源是生效锚点表，见 4.1.1）——它给出的值应当与中继本地推出
的起点一致；两边对不上说明中继与执行器的 checkpoint 集不同源（para 本地配置了与主链不同的
`btcCheckpointHeight/Hash`、两边不是同一个 build，或执行器额外加了编译期锚点，见
`extraBtcCheckpoints`）。

此外，单笔交易（`BtcHeaders` action）允许提交的头数上限为 **64**，且同一笔交易内的头高度必须逐个 +1
（重复高度或跳高都会被拒绝）。中继自身 `batchSize=64`——**正好用满**这个上限（mainnet 内置锚点只到
`810000`，距当前 tip 约 10 万头：16 头/批要追 ~15 天，64 头/批 ~4 天），中继侧也会把更大的批截断到 64。

### 2.2 `[exec.sub.rgbx]`

- 提交者授权（无静态配置项）
  - `[exec.sub.rgbx]` 不再有 `commitAddress` 配置项。`CommitDKG`、`CrossChainMeta`、`Confirm`、
    `ThresholdRotationApply` 等动作的提交者授权均从执行状态的 paracross 动态 guardian 成员表
    `mavl-paracross-nodes-title-<guardianParachainTitle>` 读取（`types.ConfigItem` 的 `Arr.Value`，
    由 `para node join/quit` + 投票维护），而不是读取只在建组/改参数时写入的
    `mavl-paracross-nodegroup-apply-title-<title>` 的 `ParaNodeGroupStatus.TargetAddrs`。
  - 成员表缺失/为空时返回 `ErrGetGuardianNodeAddress`（fail-closed）；提交者不是当前成员时拒绝
    （`ErrInvalidGuardianCommitter`）。
  - 授权随节点组加入/退出即时变化，无需改配置或重启。
- `crossChainAssetPrefix`
  - 含义：跨链映射资产前缀
  - 示例：`X`，则 BTC 映射资产为 `XBTC`
- `guardianParachainTitle`
  - 含义：受信平行链标题（para title），同时是读取链上 guardian 动态成员表的 key 后缀
    （`mavl-paracross-nodes-title-<guardianParachainTitle>`）；lightclient 执行器也从本段读取该值
  - 默认：未配置或为空时取 `user.p.rgbxguardians.`
  - 要求：与平行链 `Title` 完全一致，且该平行链节点组动态成员表非空
- `minBtcConfirmations` (int64)
  - 含义：**链上最小确认数 N（B8）**。充值证明 / 提现确认证明所在 BTC 区块，必须在 lightclient 的
    canonical 头链里被确认至少 N 个块，否则执行器拒绝该交易（`ErrInsufficientBtcConfirmations`）。
  - 默认行为：未配置或 ≤ 0 一律取 **6**（不允许用 0 表达"不校验深度"）。
  - 影响：N 越大，"头链看得见的深度"越深，重组导致 mint-on-orphan 的概率越低，但**充值到账更慢约
    N 个 BTC 块**（主网 ~10N 分钟）。见下面的"中继侧如何使用 N"。
  - **中继侧如何使用 N（N 的单一真相）**：中继**不镜像**这个值，而是经 lightclient 执行器的只读查询
    `GetRgbxMinBtcConfirmations` 直接读链上生效值（执行器读的就是本节这一段配置，取值口径一致）。
    中继不做本地副本 ⇒ 不存在"两处配置人肉配套"，改这里并重启主链即对中继生效。

**本链重组（运营假设）**：生产主链 bityuan 使用 ticket 共识，且平行链只用于桥，主链重组深度预期
远小于 `mainChainConfirmations`（默认 6）。因此**本链侧不做重组检测/自动暂停**，把
`mainChainConfirmations` 当作回退窗口；BTC 侧重由 N/B 保护（见 2.2.1）。

如果真的出现超过 `mainChainConfirmations` 的深重组，桥不会自动停：运维应立即用链上治理
`pauseDeposit`/`pauseWithdraw`（或节点本地 `rgb20.safety.disable*`）急停，人工核对回滚后的 pending /
confirm 与侧车账本，再按 `WITHDRAW_LOCK_MODEL.md` 处置受影响的提现。
    - 中继读不到 N（主链未就绪、或主链执行器还是旧版本、没有这个查询）→ **不提交充值**（fail-closed，
      限流 WARN，下个轮询周期重试）：算不出深度就不提交，绝不用猜测值凑门控。
    - CI 里把 N 配成 `1`（`rgbx/cmd/ci/docker-compose.sh`）：那是为了让 E2E 的"1 个后续块即确认"时序
      成立，**会掩盖"提交那一刻链上可见深度是 0"这类交互问题**（N=1 时深度 0 也够），生产不要照抄。

#### 2.2.1 中继提交充值的深度门控（为什么充值要先等几个块）

中继把 BTC 头链提交到主链时，**只提交到 `best - B`**（B = 4.1 的 `blockConfirmations`，见
`bitcoin.go` 的 `btcConfirmedHeight`）。而 B8 要求 `链上 canonical tip >= H + N - 1`（H = 付款交易所在
BTC 高度）。两者相减 ⇒ 中继**刚收到充值通知就提交**的话，那一刻链上可见深度是 0，首笔提交必然被拒。

因此中继在提交前先做本地门控，判据：

```
best >= H + B + N - 1          （等价于：提交后链上可见深度 >= N）
```

- **正常路径因此不再产生"注定被链上拒"的提交**：B8 退回为纯兜底（本地判据万一算漏时的最后一道闸）。
- 代价是**充值到账延迟 ≈ N 个 BTC 块**（主网 ~10N 分钟）。这是与 B8 相同的时延，只是从"被拒后重试"
  变成"等够了只提交一次"；N 取值是延迟与重组风险的取舍（见 2.2）。
- 门控过不去时中继**不驱动签名轮次**（那是最贵的一步，一轮 GG18 30s 起）、也不提交，只在下个 30s
  轮询重新判断，直到 best 长够。
- 头链本身落后（例如刚 bootstrap、或头链提交停滞）时本地判据可能偏乐观：那种情况下链上仍会按 B8
  拒绝，重试走"只重发"（见 4.4.2），代价可控。

### 2.3 Main-chain executor fork activation gating

The main-chain `rgbx` and `lightclient` executors are only loaded once their dapp fork height is
reached:

```toml
# Main chain chain33.toml
[fork.sub.rgbx]
Enable=<height>          # -1 -> types.MaxHeight = disabled; omitting the key keeps default 0 (enabled)

[fork.sub.lightclient]
Enable=<height>
```

- Before activation (`currentHeight < Enable`), chain33 does not load the executor and rejects its
  transactions. The para-side bridge therefore checks the main chain first: current height
  (`GetLastHeader`) and fork heights (`GetFork` with keys `rgbx.Enable` / `lightclient.Enable`).
- A fork is active when its height is not `types.MaxHeight` (and not `< 0`), and the main-chain
  height is `>=` the fork height. `Enable=0` is active at height 0.
- **Missing key semantics**: `Forks.GetFork` returns `types.MaxHeight` only for an **unregistered**
  key. `rgbx.Enable` / `lightclient.Enable` are registered by the plugin init with compiled default
  `0`, and `initForkConfig` does not overwrite an omitted key — so omitting `Enable` from toml yields
  `0` (enabled from height 0), not disabled. To delay activation or disable the executor, set
  `Enable=<height>` or `Enable=-1` explicitly in `[fork.sub.rgbx]` / `[fork.sub.lightclient]`
  (`-1` is converted to `types.MaxHeight` on config load). With a `[fork]` section present, omitting
  rgbx/lightclient entries makes chain33 fail its fork-declaration check at startup unless
  `disableForkCheck=true`, in which case the compiled default `0` (enabled) applies.
- While a fork is not active (height not reached, disabled via explicit `-1`, an unregistered key
  reporting `MaxHeight`, or RPC error/timeout - fail-closed), chain-submitting actions return the
  retryable waiting error (`ErrWaitingForMainChainForkActivation`) before building, signing, or
  broadcasting anything, and rate-limited logs explain the wait/disabled state.
- Gate scope:
  - `lightclient.Enable`: BTC header relay submissions (`BtcHeaders`). Local P2P header/filter
    sync, watch-set persistence and local address derivation are not gated.
  - `rgbx.Enable`: every bridge main-chain transaction (DKG `CommitDKG`, deposit submit/confirm,
    withdraw confirm, unlock/abandon, withdraw fee bump, cross-chain asset meta, rotation apply,
    etc.).
  - Waiting never marks a failure as permanent, never releases/abandons reservations, and never
    advances error counters or the withdrawal circuit breaker; background loops retry.
- EVM asset mapping uses a separate main-chain fork (`[fork.sub.evm] ForkEVMRgbxMapping`), not
  `rgbx.Enable`/`lightclient.Enable`.
- Queries are cached briefly (a few seconds) so bridge loops do not call the main-chain RPC on
  every tick.

## 3. Chain33 平行链配置项

### 3.1 平行链基础配置（按模块归属）

- 根级：`Title`
  - 含义：平行链标题
  - 要求：与主链 `guardianParachainTitle` 一致
- `[rpc.parachain]`：`mainChainGrpcAddr`
  - 含义：主链 gRPC 地址
  - 用途：平行链访问主链查询/提交接口
- `[consensus.sub.para]`：`authAccount`
  - 含义：平行链共识节点账户
  - 用途：节点身份与权限校验（跨链节点需与钱包私钥对应）
- `[crypto]`：`enableTSS`
  - 含义：是否开启 TSS 功能
  - 建议：跨链节点必须开启
- `[p2p]`：`types`、`enable`、`waitPid`
  - 含义：P2P 网络与 DHT 开关配置
  - 建议：开启 DHT（`types=["dht"]`、`enable=true`），保证 TSS 节点发现与消息分发
- `[p2p.sub.dht]`：`DHTDataPath`
  - 含义：DHT 数据目录
  - 建议：配置稳定持久化路径，避免重启后频繁重建邻居关系

### 3.2 `[rpc.sub.light]`

- `clients`
  - 含义：light client 插件列表
  - RGBX 场景固定为：`["neutrino"]`
- `commitAddr`
  - 含义：light RPC（para1 本地中继）提交交易时使用的**本地签名地址**
  - 要求：与对应提交私钥匹配
  - 注意：它不是链上共识授权来源。BTC 头 / RGBX 动作的链上提交者授权由 paracross 动态 guardian
    节点成员表决定（见 2.1 / 2.2），`commitAddr` 对应的地址必须本身是当前 guardian 节点成员

## 4. Neutrino 配置项（平行链）

以下字段定义来源于 `plugin/dapp/lightclient/rpc/lightclient/neutrino/config.go`。

### 4.1 `[rpc.sub.light.neutrino]`

- `isOfficialNode` (bool)
  - `true`：启动官方流程（BTC 同步、充值监听、提现处理、确认提交）
  - `false`：不执行官方提交流程，通常用于验证/协作节点
- `abandonOperators` ([]string)
  - 含义：手工放弃提现（`AbandonWithdraw`）提案的本地白名单（chain33 地址）
  - 作用：只有提案人（提案交易的 `From`）在此列表内的链上提案才会被受理；受理后停止该笔的结算重试，
    改用 TSS 组签名的 `Unlock` 把锁定金额退回台账 owner
  - 默认行为：空列表 = 关闭手工放弃（已受理过的 `abandoning` 记录仍会继续重试解锁）
  - 要求：各节点配置同一份列表；地址区分大小写、按原样比对
  - 安全前提：本节点从未产出过该笔提现的付款签名（新记录 + 旧版 `broadcasted`/`confirmed` 状态任一命中即拒绝）
- `maxPeer` (int)
  - 含义：Neutrino 最大对等节点数
  - 默认行为：小于 1 时使用默认值（实现内为 8）
- `blockCacheSize` (uint64)
  - 含义：区块缓存大小（字节）
  - 默认行为：小于 1MB 时使用默认值（约 20MB）
- `netName` (string)
  - 含义：BTC 网络名
  - 要求：与主链 lightclient 的 `btcNetName` 一致
- `addPeers` ([]string)
  - 含义：启动后主动增加的 P2P 节点列表
- `connectPeers` ([]string)
  - 含义：固定连接节点列表
  - 说明：配置后通常只连该列表，不再自动找出站节点
- `btcBlockInterval` (uint32)
  - 含义：BTC 区块同步轮询间隔基准（秒）
  - 默认行为：未设置时采用实现默认值
- `blockConfirmations` (uint32)
  - 含义：**BTC** 确认数门限
  - 影响：BTC 钱包待确认、区块头提交深度、扫集默认确认数
  - 说明（头链保留深度 B）：中继提交头链时只提交到 `best - B`，因此"提交那一刻链上可见的 tip"
    也由它决定。**B 与链上 `[exec.sub.rgbx].minBtcConfirmations`（N）是同一个门控的两个参数**：
    中继提交充值前要求 `best >= H + B + N - 1`（见 2.2.1），改动任一个都会改变充值到账时延。
  - 注意：它**不**决定本链 pending 的等待深度（见 `mainChainConfirmations`）。
  - 默认行为：未设置时为 6。
- `mainChainConfirmations` (uint32)
  - 含义：本链（chain33）pending（提现请求、充值/提现确认）的等待深度
  - 影响：中继只处理 `主链高度 - N + 1` 及之前的 pending；给本链重组留回退窗口
  - 说明：与 BTC 的 `blockConfirmations` 是两个独立旋钮。BTC 一块约 10 分钟、本链一块数秒，
    一个值不可能同时合适；此前两者共用 `blockConfirmations`，按 BTC 配置会让本链白等。
  - 默认行为：未设置时为 6。
- `btcWalletBirthday` (string, RFC3339)
  - 含义：btcwallet 的**交易扫描基线**，通常配置为**统一部署起始时间**（如 `"2026-01-01T00:00:00Z"`）。
  - 作用：新建 `btcwallet.db` 时用它作为钱包生日，钱包从该时刻起回扫 BTC 链，因此能看到部署以来的
    全部历史充值。未配置时新建钱包从"现在"开始扫，部署之前的充值**永远看不到**（钱不会丢，但桥无法认领）。
  - **生产必填**：未配置时创建钱包会退回"现在"并打印 `ALERT ... btcWalletBirthday is not configured`
    的 ERROR 日志（fail-safe，不静默取默认）。配置值不是合法 RFC3339 时**启动直接报错**。
  - 启动自检：已存在的钱包，其持久化生日（= 配置值 − 48h，btcwallet 的安全宽限）与配置基线不一致会告警：
    钱包扫描起点晚于基线 → `ALERT wallet birthday does not cover ...`（危险，可能漏充值）；早于基线
    → WARN（安全，只是配置与钱包不一致）。该自检**不替代** G7 探针：后者专管"本进程新建的钱包落在
    非空 BTC 链上"，二者各覆盖一种情形。
  - 注意：这**不是**已删除的 `btcHeaderStartHeight`（头链提交起点，见 4.1.1）；本项只约束钱包交易扫描。
  - 已有钱包改这项**不会**改变它的生日：只能从备份还原 `btcwallet.db`，或触发一次从基线开始的重扫。

**确认深度分层（S5）**：三层各自独立配置，各管一件事，不要互相替代：

| 层 | 配置 | 管什么 | 谁裁决 |
| --- | --- | --- | --- |
| 源链事件深度 | `[exec.sub.rgbx].minBtcConfirmations`（N） | 充值证明/提现确认所在的 BTC 区块在 canonical 头链上的最小深度 | 链上执行器（共识） |
| 头链保留深度 | `blockConfirmations`（B） | 中继提交头链只到 `best - B`，决定"提交那一刻链上可见 tip" | 本地节点 |
| 大额额外深度 | 治理配置 `largeDepositThreshold` / `largeDepositExtraConfirmations` | 超过阈值的单笔充值再额外等待的 BTC 块数 | 链上执行器（共识） |

中继侧的本地门控把三者合成一个判据（见 2.2.1）。**不要**用改 B 来调整到账延迟：B 同时是头链保留
深度与充值通知的确认数，改它会同时改变两件事。
- `maxUtxoRescanTime` (int64)
  - 含义：UTXO 重扫超时（单位：小时）
  - 特性：0 表示不超时；内部会转为秒

#### 4.1.1 头链提交起点（由生效锚点表推导）

- 含义：链上头链还是空（`tip==0`）时，中继从哪个高度开始提交 BTC 头。头链长起来之后起点由"与链上对账"
  得出，这个起点就不再参与（见中继的对账逻辑）。
- 取值：**生效锚点表里的最高锚点 + 1**。生效锚点表 = btcd 内置 chaincfg checkpoint + 本节点
  `[exec.sub.lightclient]` 配置的 `btcCheckpointHeight/Hash`（见 2.1 / 2.1.1）：
  - 主链未配置部署期锚点时：mainnet `810000` → `810001`、testnet3 `2344474` → `2344475`；没有内置锚点的
    网络（regtest/testnet4/signet/simnet）→ `1`（创世之后第一个块）；
  - 主链配置了部署期锚点时：**`btcCheckpointHeight + 1`**（例如配置 `901152` → 起点 `901153`；
    高度须为 2016 的整数倍）。
- **没有单独的 `rpc.sub.light.neutrino` 配置项**：中继启动时向主链执行器查询 `Query_GetBtcCheckpoint`
  取其最高锚点（内置或主链 `[exec.sub.lightclient]` 部署期配置），据此构造本地
  `ChainParams.Checkpoints` 并推出起点（见 2.1 / 2.1.1）。启动期主链查询失败（不可达/超时）会持续重试
  直到拿到确定的 fork 状态，期间不建 ChainService、不下发头；不会把查询失败误当作「fork 未激活」或
  「无锚点」从创世同步。此前那个 `btcHeaderStartHeight` 配置项已删除；老 TOML 里留着它**无害**（解析时被
  未知键忽略，也不影响起点推导），不必先清理配置文件。
- **启动期断言（L2）**：链上头链还是空时，中继会向主链查询本网络最高锚点，并断言"本地推出的起点 ==
  锚点高度 + 1"：
  - 一致 → 正常提交头；
  - 不一致 → **限流 ERROR（同一状态只报一次）+ 不发交易（fail-closed）**。这说明中继与主链执行器的
    checkpoint 集不同源：该 para 节点本地又配了一份与主链不同的 `btcCheckpointHeight/Hash`（fork 激活后
    解析主链锚点时若非 ctx 取消的不一致，节点会按 fail-closed 直接报错退出/panic，需修正配置后重启）、
    两边不是同一个 build / 不是同一版 btcd，或执行器启用了 `extraBtcCheckpoints`；日志里给出链上锚点与
    它期望的起点，让本地配置与主链一致 / 升级 btcd 同 build 后重启即恢复；
  - 查询不被支持（主链是旧版执行器，`ErrActionNotSupport`）→ WARN，按本节点生效锚点表继续（兼容旧节点）；
    查询失败（主链未就绪/网络抖动）→ 启动阶段持续重试、**不下发头**（不降级为无锚点）；
  - 本网络没有锚点 → 跳过断言（那种网络只能从创世起，由执行器的锚点校验兜底）。
- **只在全新链/全新头链状态下设置/调整主链部署期锚点**：已有 BTC 头链已按旧锚点长起来，改配置不会回写
  历史，只能使用全新状态。para 节点本地配了与主链不一致的锚点会在启动期或 fork 激活后解析锚点时按
  fail-closed 报错退出（需修正配置后重启）。
- **不是钱包重扫的下限**：钱包能看见哪些 BTC 交易由它自己的生日（= `btcWalletBirthday` 配置值；未配置时用
  `btcwallet.db` **创建时刻**；持久化时再减 48h，waddrmgr 的安全宽限）决定，与起点
  无关；中继的读/重放窗口是"有 watermark 用 watermark，没有就从钱包自己的最早点读起"，**不设最低高度**
  （理由见 4.1.2）。

#### 4.1.2 钱包交易重放窗口（无配置项）

- 中继启动时按 `min-pending-height`（水位线，落盘在 `neutrino.db` 的 `rgbx-btcwallet-monitor` bucket）
  决定从哪个高度重放钱包自己的交易：
  - **有水位线** → 从水位线重放（停机重启后补齐停机期间的交易）；
  - **没有水位线**（全新节点 / 只清了 `neutrino.db`）→ **从钱包自己的最早点读起（高度 0，不设下限）**。
    从 0 读不贵：tx store 按"有交易的块"走游标，成本与区间长度无关。
- **为什么不留"最低高度"**：钱包能"看见"哪些 BTC 交易完全由它的生日决定（生日 = `btcWalletBirthday`
  配置值，neutrino 的 rescan 用 `StartTime=生日` 截断，生日之前的块根本不会被下载 filter），任何最小值都
  扩大不了"发现历史充值"的能力；把下限配成"桥部署时刻"还会在钱包从更早的备份恢复时**截断本该重放的历史**。
  因此下限只应来自钱包自己的生日，而不是另一个独立配置。
- **推论（重要）**：全新节点首启能看到的充值下限由 `btcWalletBirthday` 决定；**未配置**时生日 = 现在，
  首启之前的充值看不到（启动会打 ALERT，见 4.1）。`btcwallet.db`
  被清/重建同样看不到（且旧 TSS UTXO 对钱包不可见，那部分 BTC 桥上花不出去），**只能从备份还原
  `btcwallet.db`**；例外是重建时配置了正确的 `btcWalletBirthday`，新钱包会从该基线回扫。唯一靠重放能救的是
  "只清了 `neutrino.db`、钱包 DB 还在"。

#### 4.1.3 每用户 P2WSH 充值地址（充值发放与 watch 集）

BTC 充值不再打到单一的 TSS P2WPKH 地址上，而是**每个用户一个 P2WSH 地址**：

```
witnessScript = push(userID) OP_DROP push(tssPub) OP_CHECKSIG     // userID = chain33 充值地址串
program       = sha256(witnessScript);  address = bech32 v0(program)
```

派生是纯函数（冻结规格见 `plugin/dapp/rgbx/types/p2wsh_deposit.go`，链上执行器用同一份派生认定归属），
所以**桥不保存任何"地址簿"**。桥唯一要记住的是 **watch 集**：钱包必须先 import 该脚本才看得见打进来的
充值（若看不到，那笔充值不会被自动认领 —— 钱不会丢，但会卡在桥控脚本里）。

- 充值地址登记（**链上**，无 HTTP 接口）
  - 用户向链上提交 `RegisterDepositScript`（payload 空，userID = `tx.From()`）；执行器按
    `P2WSH(chain33 地址, TSS 公钥)` 派生地址并写入登记表，回执 `DepositScriptLog` 携带
    address / pkScript / spec / height。重复提交幂等。
  - 官方节点的 `depositRegistryWorker` 轮询链上登记，把新脚本 import 进钱包 watch 集
    （`depositSource="addrindex"` 时只登记/落盘、**不导入钱包**，充值发现改由地址索引轮询完成，见下）；
    签名节点通过侧车并集补齐自己的 watch 集。
  - 地址查询：`GetDepositAddress`（参数为 chain33 地址；未登记返回 `ErrNotFound`，**不现场派生**）。
  - 桥不提供任何地址发放 HTTP 接口；地址本身是公开可算的，登记绑定的是提交人的 userID。
- `maxWatchedDepositScripts` (int)
  - 含义：watch 集上限，达到上限后**拒绝导入新的链上登记**（明确失败优于静默变慢/静默漏认充值）。
  - 默认行为：未设置或 <=0 时用默认值 10000。
  - 代价量级：每个脚本往 neutrino 的 watch 列表加一个 34 字节 program（内存 + 每块 filter 匹配的常数项，
    **不产生逐地址的 RPC**）；大头是**首次 import 触发的那次 rescan**（rescan 未在跑时会从钱包生日回扫），
    批量发放/集中 import 可以把多个用户并进同一次 rescan。
  - 注意：这个上限只约束**钱包 watch 列表**，`depositSource="addrindex"` 下不生效（见下）。
- `depositSource` (string)
  - 含义：用户 P2WSH 充值地址的**发现来源**。取值：
    - `"watch"`（默认）：把每条链上登记 import 进 btcwallet watch 集，靠钱包通知发现充值（历史路径，
      受 `maxWatchedDepositScripts` 约束）；
    - `"addrindex"`：**不**把用户脚本导入钱包，改为按登记集合轮询 btcd 的地址索引
      （`searchrawtransactions`）。适用于数万级地址，且不受 `maxWatchedDepositScripts` 约束。
  - 前提：`addrindex` 要求 BTC 节点开启地址索引（btcd：`addrindex=1`；Bitcoin Core：
    `-addressindex=1`，同时需要 `txindex=1`）。未开启时 `searchrawtransactions` 直接报错，
    充值发现会持续失败并打 WARN。
  - 无关值：启动时直接报错拒绝（不会带着"静默不发现充值"的配置跑起来）。
  - 两种来源的归属判据一致：都按**输出 scriptPubKey 字节**与已登记脚本比对，确认数门限、RGB 交易排除、
    已处理的 `(btc txid, depositAddress)` 去重与 `DepositAsset` 提交路径也相同。去重键带上收款地址，
    因此一笔 tx 同时付给多个已登记 P2WSH 地址时，各地址可分别认领。
- `depositPollInterval` (string)
  - 含义：`depositSource="addrindex"` 的轮询间隔，Go duration 字符串（如 `"30s"`、`"5m"`）。
  - 默认行为：未设置时为 `"30s"`；`watch` 模式忽略该项。
  - 说明：每个脚本有一个落盘的"已扫到高度"水位线；重启后从 `水位线 - 6` 个块重扫（重组重叠区，
    重复处理由 `(btc txid, depositAddress)` 去重兜底）。水位线只在该脚本这一轮所有候选交易都处理成功后才推进，
    失败项下一轮重试。
- `depositSearchBatchSize` (int)
  - 含义：`depositSource="addrindex"` 每轮首查时，一个 JSON-RPC batch 里打包多少个脚本的
    `searchrawtransactions` 子请求（即一次 HTTP 往返携带的子请求数）。这是万地址规模下把
    "每脚本一次往返"降为"每批一次往返"的关键参数。
  - 默认行为：未设置或 0 时为 32；有效范围 1..200，越界启动报错；`watch` 模式忽略该项。
  - 内存上限：单个 batch 的响应体上限为 64 MiB；超限视为整批失败，该批脚本本轮不推进水位线、
    下轮重试（不会退回逐脚本重查，避免重复拉取同样超大的数据）。
- `depositSearchConcurrency` (int)
  - 含义：`depositSource="addrindex"` 同时在途的 batch HTTP 请求数。
  - 默认行为：未设置或 0 时为 4；有效范围 1..16，越界启动报错；`watch` 模式忽略该项。
  - 说明：只有**首轮**查询走 batch 并发；解码、交易处理、翻页续查（活跃地址）与水位线写入仍串行，
    因此不需要对扫描状态加锁。两个参数的乘积决定单轮在途子请求规模，调大前先确认 BTC 节点和链路能承受。
- 运维要点
  - 换群公钥（re-DKG）会让**所有**已有充值地址作废：watch 集里对不上当前群公钥的条目在启动载入时
    会被跳过并告警（见 `deposit_address.go` 的 `loadDepositScripts`），旧地址上的 BTC 桥也花不了。
  - 桥的自有付款（提现、扫集找零）**不得**落到用户充值脚本上，否则收款用户能把那笔交易当充值证明
    再铸一次（见 `rgbx/executor/validate_proof.go` 的冻结不变式）。提现侧已按 watch 集拒付。
  - **跨节点分发**：watch 集只在"发放过地址的那个节点"上增长，而侧车（要 witnessScript 才签得出
    scriptCode）与每个签名节点的桥（`IsUserDepositScript` 是输入归属的判据）都必须持有同一份登记。
    故每个节点都把自己那份下发给**本地侧车**、并接收侧车回带的**并集**（proto 的
    `RegisterDepositScripts`；启动、发放新地址后立即各一次，另每 30s 兜一次）。侧车不采信下发内容：
    逐条按自己的 `tssPub` 重新派生核对，对不上整批拒（桥与侧车的群公钥必须一致）。
    **侧车部署形态**有两种：全组共用一个 `full` 侧车，或每个签名节点再各带一个 `validator` 侧车
    （只读校验面，见 §4.4.11）。共用一个侧车时这条通道是全局并集；每节点各带一个互不相通的侧车时
    退化为"各管各的"。两种形态对 watch 集、备份范围与单点风险的影响见 `02-1-部署与配置.md` §4。

#### 4.1.4 扫集：把用户 P2WSH 上的充值归集回主池

P2WSH 充值地址上线后，用户的充值**不再进主池**（钱停在各自的 P2WSH 上），而提现只能花主池的 BTC。
没有扫集，桥就是"钱进得去、出不来" —— 所以扫集不是可选项，而是提现可用的前提。

- `userDepositSweep.enable` (bool)
  - 含义：是否开启扫集（默认 **false**）。只在**发放充值地址的那个节点**（官方节点）上开启。
  - 不开启的后果：打到每用户地址上的 BTC 会一直停在那里（启动时打一条 Info 说明），提现没有主池
    BTC 可花 —— 除非别的东西往主池补钱。
- `userDepositSweep.intervalSeconds` (int)
  - 含义：触发检查间隔（秒）。默认 300。
- `userDepositSweep.minUtxos` (int)
  - 含义：触发阈值：可扫的充值 UTXO 少于这个数就不扫（等它攒够，手续费才划算）。默认 5。
- `userDepositSweep.feeRate` (int)
  - 含义：扫集费率的**下限**（sat/vB）。默认 2。
  - 动态估算：每轮扫集前向 btcd 请求 `estimatesmartfee`（6 个确认目标）；估算值低于本值时仍用本值，
    避免费率过低导致扫集长期不上链。估算失败、节点没有估算结果（regtest 常态）或结果为 0 时也回退到本值。
- 费率上限（不在本地配置里）
  - 来源：链上 rgbx 治理配置的 `withdrawMaxFeeRateSatPerVbyte`。取值与链上
    `mergeEffectiveBridgeConfig` 一致：**资产记录非 0 时优先用资产值**，否则**回落全局记录**
    （查询入口 `GetBridgeConfig`，空 symbol）。扫集按 BTC 符号取值；RGB20 提现按资产符号取值，
    其 BTC 付费通道中，提现选费率（`Rgb20WithdrawFeeRate`）、seal 合并预留
    （`ReserveConsolidationFeeInputs`）与签名核对都按该资产符号读上限；提现费输入预留
    （`ReserveWithdrawFeeInputs`）**不**读上限，只按本次提现实际选定的费率估算并预留（`symbol`
    仅用于日志）。
  - 行为：动态估算值**超过**上限时**这一轮跳过扫集**（日志 INFO 给出估算值与上限），不降级到上限继续扫，
    下一轮再重新估算；估算值不超过上限时取 `max(估算值, feeRate)`。
  - 签名核对：上限同时是签名节点核对扫集/提现/合并手续费区间的上界参考值。协调者与签名节点按同一
    资产符号读链上生效配置，因此各节点天然一致，不再要求本地配置对齐。
  - 回退：资产记录未配置（链上值为 0）时回落全局记录；资产与全局都未配置（链上值为 0）时用内置
    默认值 50（sat/vB，有界的安全默认），日志 Debug；查询失败且**从未成功过**时同样用该默认值，
    日志 WARN；曾经成功过、之后查询失败则用最后一次成功值（日志 WARN，缓存 30s）。回退不会让签名
    节点拒签合法扫集。
- `userDepositSweep.minConfirmations` (int)
  - 含义：只归集达到该确认数的充值 UTXO。默认 6。
- 形态与不变式
  - 扫集是一笔**纯 UTXO 整理**交易：不改变任何 RGB 账（入账在铸币那一刻已完成），也不写任何本地
    状态。一笔最多合并 100 个输入（超出标准交易大小上限的交易会被中继直接拒），按面额从大到小取。
  - **归集目标只有主池 TSS 脚本，没有"找零回用户脚本"这种形态**（规格 §2.3(b) 的冻结不变式：
    桥的自有付款落到用户 P2WSH 会被该用户回头当充值证明再认领一次）。签名节点与侧车在广播前
    各核对一遍这条不变式，判据全部来自 PSBT 与本节点自己的事实（不采信协调者的声称值）。

#### 4.1.5 RGB seal 合并（consolidation）

每笔 RGB 充值都会在用户的 RGB seal 脚本上留下一枚 dust seal；提现按面额可能花多枚，seal 数量会
无界增长。合并是桥的一次**自转移**：花掉同一资产的 N 枚 minted seal，在**共享 seal 脚本**上生成
一枚新 seal，资产总额守恒。它不改变任何用户余额、不写 chain33 状态，只付一笔桥自有的 BTC 矿工费。

- `rgb20Consolidation.enable` (bool)
  - 含义：是否开启合并（默认 **false**）。只在**官方节点**开启（与扫集一样需要 btcwallet 费池与
    TSS 协调者身份）。
  - 不开启的后果：每笔充值留一枚 seal，提现输入数量随充值笔数增长（启动时打一条 Info 说明）。
- `rgb20Consolidation.intervalSeconds` (int)
  - 含义：触发检查间隔（秒）。默认 3600。合并是低优先级维护动作，不需要像扫集那样频繁。
- `rgb20Consolidation.minSeals` (int)
  - 含义：可花的 minted seal 少于这个数就不做（返回 no-op，不是错误）。默认 10；最小 2。
- `rgb20Consolidation.maxInputs` (int)
  - 含义：单次合并最多花几枚 seal。默认 32；最小 2；小于 `minSeals` 时按 `minSeals` 处理。
- `rgb20Consolidation.minConfirmations` (int)
  - 含义：只合并达到该确认数的 seal。默认 6。
- 共享 seal 脚本
  - 派生：与每用户脚本同一套冻结模板（`<push label> OP_DROP <push tssPub> OP_CHECKSIG`），但
    label 固定为 `"rgb-seal-pool"`。它与每用户 BTC 充值脚本、每用户 RGB seal 脚本都是不同的
    program，因此扫集与用户脚本的花费路径都不会碰它；它仍由 TSS 群钥控制，可以继续合并。
- 费输入与费
  - 合并的 BTC 费输入只从桥预留的主池候选中取（与提现同一条约束：侧车绝不自己挑主池 UTXO）。
    候选覆盖不了新 seal 的 dust + 矿工费时，这一轮跳过，下一轮重试。
  - 矿工费由桥承担（不向用户收），费率与提现同一套估算并夹到 `[1, withdrawMaxFeeRateSatPerVbyte]`
    （按该资产符号取生效上限：资产记录优先、未配置回落全局记录）。
- 签名核对
  - 协调者与签名节点用同一套判据：输入是声明的 seal 集合（PSBT 里的 RGB seal 输入必须与声明
    完全一致，且只能是已登记的用户 RGB seal 脚本 / 共享 seal 脚本 / 主池费输入）；输出只有一枚
    共享 seal 脚本（dust）+ 主池找零；手续费在 `[1 sat/vB, 治理上限]`。
  - 定稿时逐输入核对签名 PSBT 的 outpoint 与 prevout（value + scriptPubKey）与构建时记录一致，
    不采信调用方提交的 PSBT prevout。
- 串行
  - 合并与提现共用同一个串行锁（构建→签名→定稿不会交错），避免同一批 seal 被两边同时花。
- 预留与恢复
  - 合并构建会持久化 pending 构建与 seal 预留（`ledger.json` 的 `pending_consolidations` +
    `pending_seal_reservations`），重启时恢复并核对预留，重启后可继续定稿。
  - 协调者在构建成功后、签名前把未定稿 PSBT 落盘到 `rgb20-consolidation-built`；定稿成功或
    `AbandonConsolidation` 成功后删除。重启/下一轮合并开始时先扫描该 bucket，对遗留项调用
    `AbandonConsolidation` 释放侧车预留（成功删除、失败保留待重试），再重播
    `rgb20-consolidation-pending` 中已定稿待广播的交易。
  - 构建后若签名/校验/定稿失败，协调者调用 `AbandonConsolidation` 释放该笔预留并移除 pending
    构建（幂等；未知或已定稿的 txid 返回 `released=false`）。
- 观测
  - 成功：日志 `consolidateOnce consolidated seals`（asset / btcTxid / seals / totalAmount / fee /
    sealOutpoint），并投递审计事件 `seal.consolidated`。
  - no-op：DEBUG 日志 `consolidateOnce nothing to consolidate`。
  - 失败：ERROR 日志 `consolidateOnce failed, retry next round`，下一轮自动重试。
  - 广播失败：定稿交易先落盘（`rgb20-consolidation-pending`），下一轮开始前先重播它（广播幂等）。
    侧车定稿时已把输入 seal 标成 consumed，重播保证"账本说花掉的 seal 最终真的上链"。

#### 4.1.6 侧车崩溃一致性与提现前置校验（无配置项）

- **prevout 绑定**：提现与合并构建时记录每个输入 outpoint 的 prevout（value + scriptPubKey）；
  定稿时逐输入核对签名 PSBT 的实际 prevout 与构建记录，缺失或不一致直接拒绝。签名节点不信任
  调用方随 PSBT 提交的 prevout。
- **提现/合并构建恢复**：seal 预留与 pending 构建随 `ledger.json` 原子落盘。侧车重启时恢复
  pending 合并并确认 seal 预留仍在；未定稿的构建通过 `AbandonWithdrawal` / `AbandonConsolidation`
  释放预留。
- **consignment 结算恢复**：`Stock::accept_transfer` 之前先把 pending settlement 与 spent-opout
  标记落盘（`pending_settlements`）；启动时按 Stock 中 `recipient_outpoint` 的分配情况对账：
  已接受则补记 spent-opout、结算状态与 seal，未接受则丢弃该记录。

### 4.2 `[rpc.sub.light.neutrino.btcRPC]`

- `host`
  - 含义：BTC RPC 地址（host:port）
- `user`
  - 含义：BTC RPC 用户名
- `pass`
  - 含义：BTC RPC 密码
- `mode`
  - 含义：RPC 连接模式，支持 `ws`（默认）或 `http`
- `disableTLS` (bool)
  - 含义：是否禁用 TLS
  - 建议：生产环境使用 TLS
- `certFile`
  - 含义：TLS 证书路径（可选）
  - 要求：启用 TLS 时路径可读且证书与 `host` 匹配

### 4.3 `[rpc.sub.light.neutrino.tss]`

- `peers` ([]string)
  - 含义：TSS 参与节点地址列表
  - 要求：所有参与节点配置一致
- `threshold` (uint32)
  - 含义：阈值签名门限（t-of-n 中的 t），且不大于节点总数
  - **同时是签名者个数**：CGGMP 的 `ProcessSign` 要求 `len(peers) == threshold`，每轮签名只挑
    `threshold` 个节点参与（挑法见 4.3.2）。4 节点取 3 即 3-of-4。
- `rank` (uint32)
  - 含义：本节点的 **Birkhoff rank**（alice CGGMP 的导数阶，**不是**节点序号），必须满足
    **`rank + 1 < threshold`**（即 `rank <= threshold - 2`）。
  - 建议取值：**4 节点 + `threshold=3` ⇒ `{0,1,1,1}`**（官方节点 `0`，其余三个第三方节点都是 `1`）。
    **多个节点共用同一个 rank 是正常的**——alice 用各自的 x 坐标区分同 rank 的参与者；
    照抄"`0,1,2,3`"这种索引式分配会被 alice 的 `EnsureRank` 直接拒，DKG 永远跑不起来。
  - 要求：同一节点在全网配置必须稳定一致；不合规时**启动自检直接拒绝启动**（见 4.3.2），
    不会退化成"每 60s 重试一次 DKG"。
- `generation` (uint64，默认 0)
  - 本次运行/新 DKG 针对的门限代次（见 [07-门限换代与迁移.md](../../../../../docs/rgbx-bridge/07-门限换代与迁移.md)）。
  - 本地 keyring 缺少该代材料时，启动会以代次专属会话名跑一轮 DKG 并保存到多代 keyring；
    0 保持原有"首次 DKG / 载入既有材料"行为。启动自检接受本地任一已持有代次与链上任一代次匹配。
  - 启动/载入完成后按 `generation` 对应材料的群公钥核对链上 generation 列表：缺失时自动提交
    `thresholdRotationApply`（不因本地旧代已匹配链上而跳过）；目标代已在链上则不重复提交。
- `rotationActivationHeight` (int64，默认 0)
  - 新代次通过 `thresholdRotationApply` 登记时的激活高度；0 表示不自动提交申请（由运维手工提交）。
  - 需满足链上时间锁（≥ 当前高度 + 14400 区块）。
  - 提交失败会记录 ERROR 并在后台按分钟重试，直到链上接受（本进程内已受理并等待审批的 symbol
    不重复提交；重启后若目标代仍不在链上会重新提交）。

- `allowShareMismatch` (bool)
  - 含义：**逃生阀**，默认 `false`（不写即关闭）。见 4.3.1：启动自检发现本地 share 与链上组公钥
    不一致时，关闭（默认）即**拒绝启动**；打开后只打 ERROR 日志、照常启动。
  - 只在为了临时把节点拉起来做冷修时打开，修好必须改回 `false`。

#### 4.3.1 启动自检：share ↔ 链上组公钥一致性（无配置项，逃生阀见 4.3）

- 含义：中继启动时（`client.Start()` 最开始，早于 TSS/RGBX 任何后台流程）读取本地持久化的**全部代次**
  组公钥（`neutrino.db` bucket `rgbx-tss`：旧键 `cggmp-dkg-result` + 多代 keyring 索引
  `cggmp-keyring-generations` 指向的 `cggmp-dkg-result-gen-<N>`，见 `tss_generations.go:28-47`、
  `client.go:758-780`），对每个已知 symbol（`BTC` + `[rpc.sub.light.neutrino.rgb20]` 里注册的每个
  `contracts.symbol`）查询链上代次列表 `GetCrossChainGenerations`；**任一本地代次公钥与链上任一代次
  （active/history）匹配即通过**，全部本地代次都不匹配才 **ERROR + 拒绝启动**（panic，节点退出）。
- 为什么 fail-closed：链上同一 symbol 的 `CommitDKG` 仍不可重复（`duplicate` 拒），但多代轮换通过
  `ThresholdRotationApply`/代次历史记录在链上；本地 share 所属的所有代次若与链上任一代次都对不上，该
  节点仍能"参与签名"，但产出的签名链上/其他节点不认——**表现是静默失灵而不是报错**
  （提现卡住、充值签名无效），所以默认拒绝启动。
- 典型成因：share 丢失后自动 re-DKG、换过钥、或从别的环境恢复过数据（`neutrino.db` 与链不是同一代）。
- 比对口径：
  - **所有 symbol（含 `BTC` / `XBTC`）的正常路径都是比对压缩公钥逐字节相等**：`checkCommitDKG`
    对所有 symbol 都强制 33 字节压缩公钥，并校验 `hash160(pubkey) == pkScript[2:]`
    （P2WSH 充值地址 = f(userID, tssPub)，缺了公钥充值无法判定）；
  - 链上记录没有 pubkey 时（只可能是 `checkCommitDKG` 硬切前的历史记录）→ 退化为比对
    `hash160(本地组公钥) == pkScript[2:]`；新提交的记录一律带 pubkey，这条只剩防御意义；
  - 链上两者都没有 → 没有判据，不判定。
- **不判定的情形**（不把正常的当异常）：① 链上该 symbol 还没有任何代次记录（DKG 尚未 commit），或
  主链查询不可用/不支持（查询失败只跳过该 symbol，不判 mismatch）；② 本地还没有任何 DKG 结果
  （首次启动、DKG 还没跑）；③ 本地 DKG 记录读出来解不开（损坏）。
- 查询与回退：主查询 `GetCrossChainGenerations` 使用 8s 超时、**单次尝试**（不重试）；只有链上明确返回
  `ErrActionNotSupport`（旧执行器不支持多代查询）才回退到 `GetCrossChainInfo` 单代路径（`queryCrossChainInfoBounded`），
  该回退查询才带 **8s 超时 + 最多 2 次尝试**（传输层错误与 decode 失败都会重试，间隔 1s；执行器明确的业务结果不重试）。
  瞬时失败/超时/空列表一律 fail-closed（不降级
  成单代结果），因此**不会因为主链 `QueryChain` hang 而卡住启动**；查不到按"不判定"处理。
- 逃生阀：`tss.allowShareMismatch=true`（见 4.3）。打开后不一致只打一条 ERROR 日志、照常启动——
  **打开期间该节点"参与签名但不被认"，只是把静默失灵换成了可运行的静默失灵**，仅用于临时拉起来冷修。
- 恢复办法（真出现不一致时）：把**与链上同一代**的 `neutrino.db` 还原回去（备份里有就还原），
  或重建整组（清链重跑 DKG）。**重新 DKG 不能修**：新组公钥上不了链（同 symbol 的
  `CrossChainInfo` 已被占死）。

#### 4.3.2 CGGMP 密钥材料的落盘、备份与"只许 refresh、不许 re-DKG"

签名协议是 **CGGMP**（不再是 GG18），每个节点要持久化**两份**材料（多代轮换时每代各一份），都在
`neutrino.db` 的 bucket `rgbx-tss` 里（同一份数据库文件，按"整个数据目录"备份即可覆盖）：

| key | 内容 | 敏感度 |
|---|---|---|
| `cggmp-dkg-result` / `cggmp-dkg-result-gen-<N>` | 群公钥、各节点 Birkhoff 参数、DKG rid、各节点 partial pubkey；**首次 refresh 成功落盘后本节点 share 被抹掉**（只留公开参数）。旧键是当前活跃代的镜像，多代各自存于 `-gen-<N>`（索引 `cggmp-keyring-generations`，`tss_generations.go:43-47`） | 抹 share 前**等同私钥 share**；抹掉后是公开参数 |
| `cggmp-refresh-result` / `cggmp-refresh-result-gen-<N>` | refresh 后的 share、**本节点 Paillier 私钥素数**（`paillierP/Q`）、`ySecret`、各节点 Pedersen/ppk/y 参数；旧键是当前活跃代的镜像，多代各自存于 `-gen-<N>` | **等同私钥 share**（Paillier 素数 + share 即可参与组签名） |

- **备份范围必须包含所有代次与索引**：只备份旧键 `cggmp-dkg-result` / `cggmp-refresh-result` 是不完整的
  ——还要包含 `cggmp-keyring-generations`、所有 `cggmp-dkg-result-gen-<N>` /
  `cggmp-refresh-result-gen-<N>`（按整个数据目录/DB 备份即可）。这些记录都是**明文 JSON**
  （与本地其它 TSS 材料一样不做额外加密），备份介质的机密性要求与私钥一致。
- **refresh 是必经阶段，不是可选优化**：DKG 之后每把钥必须跑一次 refresh 才能签名（Paillier /
  Pedersen 材料由它一次性 provision），产物落盘后**每次签名复用**，不是每签一次跑一次。
  启动时若发现本地没有与当前 DKG（按 `rid` 比对）配套的 refresh 记录，会自动补跑一轮
  （会话名由 `rid` 派生，因此**缺记录的节点必须一起重启**才会落在同一轮；正常路径不会出现
  部分节点缺记录——两条记录是同一条启动路径上先后两步写入的）。
- **首次 refresh 成功后根 share 被刻意抹掉**：顺序严格是"refresh 记录确认落盘 → 才抹
  `cggmp-dkg-result` 里的 share"（`stripDKGShare`）；落盘失败则不抹，保持原样重试。
  抹掉之后签名只用 refresh 记录里的 share，DKG 记录只提供群公钥 / Birkhoff / partial pubkey。
  ⇒ **删除 `cggmp-refresh-result` 再重启补跑不再是恢复手段**（重跑 `ProcessRefresh` 需要根 share）；
  若记录损坏或丢失，只能从**同一代**的离线备份还原。既无根 share 又无可用 refresh 记录时，
  节点启动会直接 fail-closed（`errTssKeyMaterialLost`），不会进入注定失败的 refresh 重试。
- **超时按阶段给**：DKG/PPK/签名沿用包装器默认 30s，**refresh 给 5 分钟**——它要在每个节点上
  现生成 2048-bit Paillier 安全素数（本机 4 节点实测 ≈23s），30s 在真实网络下必炸。
- **rank 自检**：启动时按 4.3 的规则校验 `rank + 1 < threshold`，不合规即拒绝启动
  （`validateCggmpRank`）。
- **链上已有该 symbol 的 `CrossChainInfo` 时，禁止自动重跑 DKG**（资金安全闸门）：此时本节点没有
  DKG 结果（容器重建 / 数据目录被清）就**拒绝启动**（panic，见 `errRedkgRefusedOnChainWithoutLocalShare`），
  因为 re-DKG 会换出新的群公钥，而链上那把钥每个 symbol 只有一份、写死不可改 ⇒ 已发放的 P2WSH
  充值地址收到的 BTC 永远花不出去、RGB20 的 `threshold_sig` 永远验不过，**资金永久锁死**。
  正确处置：① 从**同一代**备份还原 `neutrino.db`；② 整组重建（那就要连链一起重建：全新链上没有
  旧记录）。注意：首次 refresh 成功后根 share 已被抹掉，**"删 refresh 记录再全员重启重跑"这条
  路已不存在**（重跑需要根 share）；恢复只能依赖当前代的离线备份。
- 同类闸门：链上记录存在但群公钥**是另一把**时，`ensureDKGOnChain` 不再"报 stall 无限等"，而是
  直接拒绝启动（不可自愈，且不能靠重跑 DKG 修）。

#### 4.3.3 签名会话名与重试（非配置项）

- 每轮签名的会话名 = **被签内容派生的基名 + 轮次标识**：PSBT 为 `psbt-<txid>-<输入下标>`，
  BTC 提现为 `btctx-<txid>-<输入下标>`，解锁为 `rgbx-unlock-<摘要>`；RGB20 充值沿用协调者下发的
  `SessionID`（`rgbx-deposit-<txid>-<纳秒时间戳>`，本身已按次变化）。
- **轮次标识（`sessionNonce`）由协调者每轮生成，随签名通知（proto 字段 `sessionNonce`）下发**。
  同一轮的所有签名节点必须使用同一个值（否则各自算出的会话名不同、收不到彼此的消息）；
  重试会换一个新值，因此上一轮迟到/残留的消息按旧会话名缓存，不会在注册新会话时被灌进新一轮
  （chain33 `cggmp/session.go` 的会话注册表按会话名缓存并在注册时回灌）。
- 跨版本升级必须整组一起做：旧版通知不带 `sessionNonce`，新版节点会拒绝该签名轮次
  （`sign notification carries no session nonce`）。

### 4.4 `[rpc.sub.light.neutrino.rgb20]`

RGB20（跨链 USDT）桥的侧车/合约配置（`sidecarAddr` / `sidecarAuthToken` / `contracts` /
`changeAddress` / `consignmentPublish` / `transportEndpoint` / `transportGateway` /
`gatewayToken` / `gatewayMetricsInterval`）见 4.4.7 与 `docs/rgbx-bridge/` 的交付文档；本节描述充值重试行为
（4.4.1–4.4.2）、精度落链（4.4.3）、链上 CLI 金额口径（4.4.4）与**提现手续费**（4.4.5）。

**桥不提供任何对外 HTTP API**：充值请求由网关通过桥发起的 SSE 长连接推送，consignment 由桥
轮询网关取得。唯一剩下的监听是 `testListen` + `testSignPsbt`（仅 E2E）：它只绑 loopback 或
unix socket，提供 `sign-psbt`（用 TSS 组签任意 PSBT，签名节点无从核对），**生产环境必须两者
都留空/关闭**。
本节的行为都**不需要**与主链 `[exec.sub.rgbx]` 人肉对齐：链上最小确认数 N 由中继直接查链上
（见 2.2）。

#### 4.4.1 充值提交的深度门控（无配置项）

见 2.2.1：充值提交前要求 `best >= H + B + N - 1`（B = 4.1 `blockConfirmations`，N = 链上
`minBtcConfirmations`）。行为要点：

- 不够深时**不签名、不提交**，只在下个 30s 轮询重新判断；够深时**一次提交即成**。
- 到账延迟 ≈ N 个 BTC 块（主网 ~10N 分钟），与 B8 的时延相同，只是改成"等够了再提交一次"。
- 取不到 best（neutrino 还没同步出 best block）或读不到链上 N → 不提交（fail-closed），日志限流
  WARN/ERROR（同一个 receive 只报一次）。

#### 4.4.2 签名落盘、重试优先重发（无配置项）

充值签名轮次产出的完整 `DepositAsset`（含 `thresholdSig`）会**落盘**（与 receive/seal 同一个 KVStore
的顶层 bucket `rgb20-deposit-sig`，key = 由 receive 身份/Txid/地址/符号/RequestID/金额组成的复合 key），顺序是**先落盘、再提交**。于是：

- **重试优先重发**这份已签对象，不再驱动签名轮次：不再每 30s 空跑一轮 GG18（签名轮次是整条链路上
  最贵的一步，30s 起）。
- 这份落盘产物是**性能缓存，不是重试的唯一依据**：产物丢了就重新签一轮，记录自己能走通，不会卡死。
  重签是安全的 —— 签的是 `C = sha256("rgbx/deposit/v1" || 0x00 || types.Encode(DepositAsset{thresholdSig:nil}))`，内容只有金额 /
  目标地址 / 资产符号 + SPV 证明，没有 nonce、时间戳或 UTXO 选择，所以同一笔充值每次重签得到的 `C`
  逐字节相同；链上还按 `(btc txid, depositAddress, amount)` 去重（`formatDepositUsedTxIDKey`：原始身份字段做
  长度前缀编码后取 sha256 的**定长 32 字节 key**，避免拼接碰撞且 key 长度不随输入变化）兜底，不会多铸
  （一笔 BTC 交易付给多个已登记 P2WSH 地址时，每个地址可分别认领，金额是认领身份的一部分）。
- 铸造成功后产物被清掉（不只增不删）。
- 重发被链上按 `(btc txid, depositAddress, amount)` 去重拒绝（`duplicate deposit proof`）时按**已铸造**处理：这是链上已认过这笔
  付款交易的信号（多半是上次提交其实进了链、只是本地没记上 minted），否则会每 30s 重发一次、永远停在
  settled。
- 重启/崩溃不影响：产物在盘上就继续重发。**落盘失败就不提交**（下一轮重试落盘）；进程若在落盘成功前
  重启，产物随之丢失，下一轮重新签一轮即可（只多花一轮 GG18，不影响正确性）。
- **产物丢失是可自愈的常态**（落盘失败后重启、数据目录被清、从旧快照恢复等原因，导致本地只剩一条
  settled 的 receive 而没有 `rgb20-deposit-sig` 记录）：中继直接走"构造 + 签名 + 落盘 + 提交"的正常
  路径，不需要任何人工干预，也没有需要运维放行的异常态。

#### 4.4.3 资产精度：**在链上登记**，桥按合约核对

精度不是配置项（配置里**没有** `precision` 这个字段了）。它是跨链资产在链上的一条登记事实
（`crossChainInfo.precision`），前端与 CLI 从那里读，因此**没有任何"手填精度"的入口**：

| 资产类别 | 精度来源 | 何时落链 |
| --- | --- | --- |
| BTC 类（`assetKind=0`） | 协议常量 8（聪） | 随 `CommitDKG` 一起写进记录（链上强制该值） |
| RGB20 类（`assetKind=1`） | **合约声明的精度**（侧车 `ListAssets` 的 `AssetInfo.precision`） | 由桥经 `crossChainAssetMeta` **一次性回填** |

- 类别（`assetKind`）与精度都由 `CommitDKG` / `crossChainAssetMeta` 的**载荷**带入链上状态：
  `Exec` 会在每个节点重跑，读本地服务（侧车 / 配置文件 / 网络）会让"区块是否合法"依赖各节点
  私有状态，所以链上写入一律只认载荷，桥侧读到的合约精度只是"提交什么"的输入。
- RGB20 的精度为什么不能随 `CommitDKG` 一起写：精度只能来自合约，而"连侧车"与"等 DKG"是启动
  路径上两条独立的 goroutine，提交 DKG 时侧车不一定就绪（也不该去等它，否则 DKG 会被侧车拖住）；
  `CommitDKG` 又是"每个 symbol 只提交一次"（组公钥不可换），所以精度只能走单独的一次性回填。
  回填**只接受"尚未回填"或幂等地回填同一个值**，写进去之后不可改写。
- 桥的启动自检（侧车连上之后、任何业务开跑之前）把两侧对齐，**不一致就拒绝启动**（进程 panic，
  与 4.3 的 TSS share 自检同一取向）：

| 侧车报告的合约精度 | 链上记录的精度 | 桥的行为 |
| --- | --- | --- |
| 某个可用精度（0..`MaxPrecision`） | 哨兵 `4294967295`（尚未回填） | 提交一次回填，等链上出现真实值 |
| 同上 | 等于合约精度 | 通过 |
| 同上 | 别的值 | **拒绝启动**（静态分歧；链上那份是前端/CLI 的换算依据，不能将就） |
| 同上 | 记录的类别不是 RGB20 | **拒绝启动** |
| `4294967295`（未知：合约没有可识别的精度全局） | — | **拒绝启动** |
| 大于 `rgbx` 的 `MaxPrecision`（8） | — | **拒绝启动** |
| 侧车里查不到该 `assetId`（合约没被 adopt） | — | **拒绝启动** |

- 精度的来源按 schema 区分：IFA（`InflatableFungibleAsset`）读 `spec` global；
  BFA（`BridgedFungibleAsset`）读**顶层 `precision` global**（BFA 没有 `spec`）。
  两者都读不到才是"未知"（`4294967295`），侧车不会静默取 0。
- 拒绝启动的理由是同一个：精度算错会让金额整体差 `10^n` 倍且**全程静默**（用户以为在提 1 USDT，
  链上烧掉的是 100 USDT 对应的最小单位）。日志里会一次列出**所有**对不上的合约。
- `contracts[].assetId` 为空时**跳过**（此时无法确定是哪个合约）并打 WARN：空 assetId 本身
  已经在充值路径上 fail-closed（合约身份校验），这里再拦一次只会让"先起节点、后回填
  assetId"的部署起不来。E2E 就是这个形状：发行合约 → 回填 `assetId` → 重启 → 桥在同一轮启动里
  读合约精度并把它回填上链。
- 精度的**未知与 0 是两件事**：`0` 是真实精度（不可分割资产），"未知"表示合约从未声明过精度。
  侧车照样采纳这样的合约（拒绝一个描述性字段缺失的合约比报一个不精确的更糟），但会打 WARN，
  并在 `AssetInfo.precision` 上报 `4294967295`；桥据此拒绝服务，**不替它猜**。
  哨兵值在两侧同名常量里：Rust `service::PRECISION_UNKNOWN`、Go `rgb20.PrecisionUnknown`，
  链上同一个值由 `rgbx/types.PrecisionUnknown` 定义（回填前 `crossChainInfo.precision` 就是它）。
- 链上提现 CLI 的 `-a` 是十进制金额，它的**小数位数**一律从链上读（见 §4.4.4），**没有**
  `-p/--precision` 这个参数了：旧接口要求调用方手填桥接资产的精度，而"填错就静默差 10^n 倍"
  正是它的问题；现在这个值由桥核对后写进链上的跨链资产记录，CLI 读得到。

#### 4.4.4 链上 CLI 的金额口径（`-a` 的小数位从哪来）

`rgbx withdraw -a <decimal>` 的小数位数按下面的顺序取，**没有手填入口**（不存在 `-p`）：

1. **跨链资产记录**（`rgbx getCrossChainInfo` 的 `precision`）：桥接资产（BTC 类 / RGB20 类）都
   在这里。值仍是"尚未回填"哨兵（说明桥还没核对出该资产的合约精度）时**报错**，不猜；
2. **本地发行/铸造资产的记录**（`rgbx getAsset` 的 `precision`）：发行方在 `MintAsset` 里声明；
3. BTC 且链上还没有跨链记录（DKG 尚未提交）：回落协议常量 8（链上对 BTC 类强制同一个值，
   这是常量而不是猜测）；
4. 都没有 → 报错。

金额换算全程定点运算（十进制字符串 → 最小单位整数），不经过 `float64`：`0.0006` 这类值在浮点下
会少 1 个最小单位，而链上 pending 的提现额与侧车发放额必须逐单位相等，差 1 就会被签名节点的
核对（正确地）拒掉，让用户已 burn 的资产卡住。

#### 4.4.5 提现手续费（链上 `rgb20WithdrawFee`）

**为什么收**：RGB20 提现本身就是一笔普通 BTC 交易，矿工费只能用 BTC 付，而这笔 BTC 出自桥的
**主池** —— 不收手续费就是桥替每个提现用户垫矿工费、持续透支。

**来源**：手续费的唯一权威是链上 rgbx 治理配置（`BridgeConfigApply.rgb20WithdrawFee`，按资产
symbol，单位是**该资产的最小单位**，与 §4.4.3 链上记录的精度同口径）。桥侧 TOML **不再有**
`rgb20.contracts[].withdrawFee`：本地配置会让每个签名节点各有一份，漏配/配错就会对同一笔提现
给出不同结论；读链上之后所有节点看到的是同一个值。

用治理两步流程设置（命令见 `docs/rgbx-bridge/02-5-治理与日常操作.md` §4：`bridge-config-apply`
提案 → autonomy 董事会审批 → `bridge-config-approve` 落地）。

查询生效值（前端也应从这里读，不要手填；查询语义以 `docs/rgbx-bridge/03-前端对接.md` §2 为准）：

```bash
chain33-cli rgbx get-effective-bridge-config --asset-symbol RGB20_USDT
# → withdrawFeeMinUnits
```

**Asymmetric timelock**：治理审批通过后，收紧方向的改动（暂停、降低限额/费率上限、提高手续费）
立即生效；放松方向的改动（解除暂停、提高限额、降低手续费、关闭限额）要等
`bridgeConfigTimelockBlocks`（14400 个区块，按 6s 出块约 24 小时）才自动生效，期间旧配置继续有效。
生效是惰性的（按高度判定，不需要额外交易）；若有新的收紧提案获批，会取消尚未生效的放松配置。
首次配置（链上还没有任何生效配置）没有可被削弱的保护，因此立即生效。

**用户侧口径**：提现时用户自己开的 invoice 金额必须是 `提现额 − 手续费`（按上面的链上值）。
侧车**不知道**手续费 —— invoice 写多少它就发多少 —— 所以这条策略只能由桥侧执守。

**桥的校验**（精确相等，不做容忍区间）：该笔实际**发给用户**的资产金额必须等于
`链上 pending 金额 − 手续费`，否则整笔拒绝，错误信息给出期望值、实际值、手续费与差额。
多给 = 桥替用户垫了矿工费（本项要解决的形态），少给 = 超收用户，两个方向都拒。用精确相等而不是
容忍区间，是因为手续费是链上配置的固定值、两边都是最小单位，`pending − 手续费`精确可算，容忍区间
只会给超收/少收留口子。

拒绝点在**签名与广播之前**（`rgb20.Adapter.Withdraw`）：不下发签名请求、不广播、不落 sticky 绑定。
invoice 必须携带合约 id 与正金额（缺任一在构建前拒绝），且金额必须精确等于应发额；侧车
`BuildWithdrawal` 同样要求 invoice 带合约 id 与正金额（缺了直接拒绝，不会按"全额付出/跳过合约比对"继续）。
一处需要说清的口径：判据比对的是「构建出来的转移实际发给谁多少」。桥在构建前后用侧车
`ParseInvoice` 解析链上 pending 的 `TargetAddress`（用户 invoice），把收款脚本（WitnessVout）、
合约 id 与 invoice 金额绑定到本次交付：PSBT 唯一非 TSS 收款输出脚本、consignment 的 recipient
seal script 都必须等于用户 invoice 收款脚本，consignment asset id 必须等于该资产在注册表里的
合约 id，`ExpectedRecipientSeal` 为空时提现路径 fail-closed 拒绝（不会退回侧车按"任一已登记
seal 脚本"的宽松模式）。协调者自检与每个签名节点各自独立解析，签名节点用的是自己从链上 pending
取到的 `TargetAddress`，不采信协调者声称的脚本；payload 里的 `RecipientInvoice` 仍与链上
`TargetAddress` 逐字节比对。典型触发形态是前端没按手续费扣减、发票按完整提现额开 —— 此时
"发出额 ≤ pending"的上界判据不会拦，只有这条会计较。

**副作用（拒绝发生在链上锁定之后）**：用户提交 `rgbx withdraw` 时链上 `Exec_Withdraw` 已经把这笔
金额从用户余额转进了**锁定地址**。锁定地址的出口有两条：结算时 `Burn`，以及**解锁**
（`UnlockAsset` / `Exec_Unlock`，含人工 `abandon-withdraw`，见 `WITHDRAW_LOCK_MODEL.md`）。因此被拒的
这笔提现会一直躺在锁定地址里，直到走解锁路径退回；桥**不做**自动退款，也不会换个金额放款（放款金额
只有一个来源：链上 pending 与用户发票）。

**跨节点一致性与失败语义**：每个签名节点都从链上读同一份配置做同样的比对
（`tssService.validateRgb20WithdrawSign` —— 协调者声称什么都不算数），所以不存在"配置不一致"这一
类拒签。读取带 30s 缓存：

- 链上值为 0（治理未设置）→ 不收取手续费，应发额 = `pending`；桥仍执行**精确比对**，invoice 金额
  必须等于 `pending`（不再跳过金额比对）；
- 查询失败且**从未成功过** → 拒绝（返回错误，不折叠成 0 或跳过比对）；
- 曾成功过、之后查询失败 → 用最后一次成功值（WARN）。

精确比对在所有手续费取值下都生效：手续费为 0 时 invoice 必须开 `pending`，配了正数时必须开
`pending − 手续费`；两个方向（多给/少给）都拒绝。

**锁定体积**：链上还有 `rgb20WithdrawFeeLockVbytes`（RGB20 的 BTC 付费通道估算 xBTC 锁定上限时
采用的保守交易体积，vB）。桥侧已提供同源的读取入口（`rgb20WithdrawFeeLockVbytes`），当前还没有
消费方；0 = 治理未设置。

#### 4.4.6 Consignment delivery (`[rpc.sub.light.neutrino.rgb20.consignmentPublish]`)

Every RGB20 withdrawal produces a consignment that the recipient (or a service acting for it)
needs in order to claim the transferred asset. The bridge persists it and delivers it out of band:

```toml
[rpc.sub.light.neutrino.rgb20.consignmentPublish]
url="https://consignment.example.com/ingest"
token="..."          # optional; sent as Authorization: Bearer <token>
timeoutSeconds=10    # optional; per-attempt timeout (default 10)
```

Service contract (one POST per delivery attempt):

- body: the raw consignment bytes, unchanged;
- `Content-Type: application/octet-stream`;
- `X-Consignment-Hash`: `sha256(consignment)` in lowercase hex;
- `X-Withdraw-Hash`: the chain33 withdrawal (burn) transaction hash in lowercase hex;
- `Authorization: Bearer <token>` when `token` is configured;
- any 2xx is success; every other status or network error is a failure.

Ordering and failure semantics:

- The raw consignment is saved locally first (walletdb bucket `rgb20-withdraw-consignment`, key =
  the burn hash, value = the exact bytes). A storage failure is logged at ERROR and does **not**
  fail the withdrawal.
- Upload runs asynchronously and never blocks broadcast or settlement. Failures retry with
  exponential backoff from 5 seconds up to a 5-minute cap; every failure is logged at WARN.
- When the withdrawal `Confirm` is built, its `consignmentHash` is `sha256` of the bytes actually
  stored locally. BTC-class withdrawals with no local record log ERROR and submit the confirm with
  an empty hash. RGB20 withdrawals require the local consignment (or the unique recorded
  signed-payout hash fallback) to match the signed payout record; otherwise the bridge refuses to
  sign and submit the confirm and retries, so settlement is delayed rather than lost.
- For RGB20 withdrawals the confirm also carries `thresholdSig`: a TSS group signature over
  `WithdrawConfirmSignDigest(burnTxHash, btcTxid, consignmentHash)` (domain `rgbx/withdraw/v1`,
  length-prefixed fields). The bridge runs the signing round before submission and fails closed
  (never submits an unsigned RGB20 confirm) when signers/TSS are unavailable.
- Empty `url`: the bridge only saves locally and logs WARN; no upload is attempted. Local saving
  and the confirm hash still work.
- Consumers should treat `(X-Withdraw-Hash, X-Consignment-Hash)` as the idempotency key: retries
  may deliver the same bytes more than once.
- `url` must be `https` (or `rpcs`) unless `allowInsecureGatewayHTTP=true`; startup refuses a
  plaintext `http`/`rpc` upload URL otherwise. Uploads use the shared gateway client: redirects
  are not followed, and connect/response-header waits are bounded.

Query the registered value with `rgbx get-withdraw-consignment --tx-hash <burn hex>` (returns the
sha256 hex), or `GetWithdrawConsignmentHash` over JSON-RPC. It returns `ErrNotFound` when the
confirm carried no hash (no local record at confirm time, or the withdrawal is not an RGB20 one).

#### 4.4.7 Standard RGB transport (`transportEndpoint` / `transportGateway`)

Deposits use the standard [RGB HTTP JSON-RPC v0.2](https://github.com/RGB-Tools/rgb-http-json-rpc)
transport plus the gateway's deposit-request API. The bridge never listens for inbound traffic:

```toml
[rpc.sub.light.neutrino.rgb20]
# Public address written into every deposit invoice's `transports` field.
# Must be reachable by the paying wallet; TLS is normally terminated by a reverse proxy.
transportEndpoint="rpcs://gw.example.com/0.2/json-rpc"
# Internal address the bridge itself uses (consignment polling + the /bridge/* stream).
transportGateway="http://gw:8080/0.2/json-rpc"
# Bearer token for /bridge/*. Required for the deposit-request stream.
gatewayToken="<shared secret>"
# Push runtime metrics to the gateway every 30s. Go duration; empty = default 30s,
# "0s" (or any non-positive value) disables pushing.
gatewayMetricsInterval="30s"
# Allow plaintext http/rpc for transportGateway (default false; https/rpcs required).
# Set true only for a trusted internal/local gateway (e.g. CI compose).
allowInsecureGatewayHTTP=false
# Allow user-invoice transports with http/rpc schemes and private/loopback targets
# (default false: https/rpcs only, loopback/RFC1918/link-local/metadata IPs rejected;
# redirects disabled). Set true only for local tests.
allowInsecureTransports=false
# Max total delivery attempts per withdrawal consignment (<=0 means default 5).
withdrawDeliveryMaxAttempts=5
# Allow plaintext gRPC to a non-loopback TCP sidecarAddr (default false). Unix sockets
# and loopback (127.0.0.1/::1/localhost) are always allowed; production should use a
# unix socket (or TLS/mTLS), and only set true for a trusted private network.
allowInsecureSidecarTCP=false
# E2E only: loopback/unix listener for sign-psbt (requires testSignPsbt).
testListen=""   # production: empty
```

- `transportEndpoint` is a public string embedded in the invoice; the payer delivers consignments
  there.
- `transportGateway` is where the bridge polls `consignment.get` and subscribes to
  `/bridge/deposit/requests/stream` (SSE). It must be reachable *outbound* from the bridge; the
  gateway does not need to reach the bridge. Plaintext `http`/`rpc` gateway URLs are rejected at
  startup unless `allowInsecureGatewayHTTP=true`; use `https`/`rpcs` in production.
- Invoice `transports` from withdrawals are restricted to `https`/`rpcs` (and any `http`/`rpc`
  only with `allowInsecureTransports=true` for tests). Targets resolving to loopback, RFC1918,
  link-local/metadata (e.g. `169.254.169.254`), or unspecified addresses are rejected unless the
  endpoint equals the configured `transportGateway` endpoint (or `allowInsecureTransports=true`).
  Gateway/transport HTTP clients never follow redirects and bound the response-header wait
  (30s) plus connect/idle timeouts; each withdrawal delivery makes at most
  `withdrawDeliveryMaxAttempts` attempts (default 5).
- `gatewayToken` authenticates `/bridge/*`. An empty token disables the deposit-request stream.
- `gatewayMetricsInterval` is how often the bridge POSTs a runtime snapshot to
  `<transportGateway>/bridge/metrics` (only when `transportGateway` and `gatewayToken` are set).
  Counters are process-lifetime totals and reset on restart; the gateway keeps only the latest
  snapshot per node in memory and renders it at its unauthenticated `GET /metrics`. A push failure
  is logged at WARN and retried on the next interval; it never affects deposits or withdrawals.

Deposit flow:

1. The user's app posts a **signed** request to the gateway (`POST /deposit/requests`): request id,
   chain33 address, asset symbol, amount, timestamp, compressed pubkey, DER signature over the
   canonical message (`depositrequest` package). The gateway verifies it and stores it.
2. The bridge consumes pending requests over the SSE stream, verifies the signature again, creates
   the receive (`CreateReceive`), and posts the invoice back (`POST /bridge/deposit/invoices`).
3. The app polls `GET /deposit/requests/{id}` for the invoice and pays it.
4. The bridge polls `consignment.get(recipient_id)`. `-400` ("not found") means "not delivered yet".
5. The mint transaction carries the signed request; the executor re-verifies it and rejects a
   replay of the request id, so the minted recipient and amount are pinned to the user's signature.

The old bridge endpoints (`/rgbx/v1/deposit`, `/rgbx/v1/consignment`) are gone.

Failure semantics:

- Validation failure (sidecar answered and refused) → `ack.post(false)`. The bridge never ACKs
  true for a consignment the sidecar did not accept.
- `FAILED_PRECONDITION` (`NotForReceive`: bytes valid but do not settle this receive) →
  `ack.post(false)` keyed by the transport txid **without** storing a final `gatewayAck` on the
  receive record. The gateway keeps NACKed entries queued but defers them behind fresh entries, so
  a mismatched/foreign consignment at the head of a shared `recipient_id` queue cannot block the
  real consignment; the receive keeps polling until it gets its own bytes and ACKs true.
- Gateway unreachable / HTTP 5xx / sidecar `Unavailable` → **no ACK at all**; the round is retried
  with exponential backoff from 5s up to 60s. This never blocks settlement or other receives.
- `ack.post` repeating the same value is idempotent (the gateway answers `false`); a conflicting
  value (`-100`) is logged as an ERROR.
- The gateway's `txid` is advisory; the settled outpoint comes from the sidecar. A mismatch is
  logged at WARN and does not change the ACK.

Withdrawals use the same transport in the opposite direction (the bridge is the payer):

1. The user's invoice is parsed by the sidecar (`ParseInvoice`), which returns its `transports`
   and `recipient_id`.
2. Every `rpc://` / `rpcs://` transport is normalised to `http://` / `https://` and tried in
   order until one accepts `consignment.post(recipient_id, txid, vout)` with the consignment as
   the multipart `file` part. Other transport kinds (`rest`, `ws`, …) are skipped with a WARN.
3. The bridge then polls `ack.get(recipient_id)` for up to two minutes. `true` is logged at INFO,
   `false` at ERROR, and a missing verdict at WARN. The verdict does not gate the BTC broadcast:
   the consignment already embeds the anchoring transaction, so a late recipient can still
   validate it.
4. Delivery is retried with exponential backoff (5s → 5min) until one endpoint accepts the post.
   An invoice with no usable transport cannot be delivered to a standard wallet at all (wallets
   do not import raw files), so the bridge records the consignment on its own gateway under the
   invoice's `recipient_id` (content-addressed, retrievable via `consignment.get`). If no gateway
   is configured it falls back to `consignmentPublish.url`; with neither, the consignment is only
   kept locally (WARN). The on-chain confirm still carries its sha256 either way.

#### 4.4.8 Bridge event ledger (audit / statistics)

The bridge posts audit facts the chain does not carry (withdrawal ↔ consignment mapping, BTC
miner fees paid by the bridge, sweep funding) to the gateway's append-only ledger. There is no
separate switch: when `transportGateway` and `gatewayToken` are configured, events are recorded
automatically.

- Endpoint: `POST <gateway>/bridge/events` with `{id, type, payload}`; the id is derived from
  `(type, subject key)`, so a retry or a re-derived event collapses on the gateway.
- Delivery is at-least-once: the event is first written to the local outbox
  (`bridge-event-outbox` bucket in the bridge wallet DB), posted, and only deleted after the
  gateway acknowledges it. Delivery never blocks the money path; retries back off from 2s to
  2min, and an event the gateway refuses with a 4xx is dropped with an ERROR log.
- Event types and payloads: see `docs/rgbx-bridge/03-前端对接.md` §8.4 and the gateway README
  (the authoritative list).
- The bridge never sends key material, invoice contents or consignment bytes. The gateway is a
  mirror, not the authoritative ledger; an operator's statistics backend reads it with
  `GET /bridge/events/query?cursor=N&limit=M`. The gateway can be started with a separate
  read-only `--events-token` so the audit backend never holds the bridge's write secret.

#### 4.4.9 Node-local safety switches (`safety`)

These are local, not consensus state: they only decide whether *this* node takes on new work.
Changing them needs no governance round.

```toml
[rpc.sub.light.neutrino.rgb20.safety]
# Stop signing/submitting new mints on this node. In-flight receives stay in the local store
# and resume after the switch is cleared.
disableDeposits=false
# Stop starting new withdrawal settlements. Withdrawals that were already broadcast are still
# confirmed (the money has already moved); unlocks are unaffected.
disableWithdrawals=false
# Automatic breaker: after this many DISTINCT burns were refused for a payout mismatch
# ("transfer pays the user X but pending − fee requires Y"), this node stops signing new
# withdrawals until it is restarted. 0 = default (3); negative disables the breaker.
# Node-local in-memory state (not shared across nodes, not persisted): each node trips on its
# own refusals; fix the fee config and restart to recover. Already-broadcast withdrawals still
# confirm normally.
maxPayoutMismatchBurns=3
```

The breaker is deliberately not self-clearing: a systematic payout mismatch means the bridge's
accounting or fee configuration is wrong, and an operator must look at it before payments resume.
Retries of a single burn are counted once, so a repeatedly rejected withdrawal cannot trip it.

#### 4.4.10 EVM claim resolver（BFA 铸造的外部凭证）

BFA（`BridgedFungibleAsset`）的 `mint` 会带一个 `Claim::Lock`：锁仓发生在 Arbitrum 上，RGB 侧无从
自证。侧车默认**拒绝**这类 consignment；要让 BFA mint 通过，必须配置一个 EVM claim resolver。

- **开关**：环境变量 `RGB_SIDECAR_EVM_CLAIM_RESOLVER` 指向一个 JSON 文件；变量未设置或为空即未配置。
  文件只在侧车**启动时**读取一次，改动后需重启侧车。
- **一个进程只支持一个 resolver、一个 bridge 合约**：resolver 的 `chainId` / `contractAddress`
  会与合约自述的 `bridgeLocation` 逐项比对，不一致即拒绝该 claim。
- **查询必须打到至少 2 个互不相同的 `rpcUrls`**：每个端点都会查，结果按区块哈希对齐后必须一致；
  任一端点不可达、超时或结果不一致都算失败，不会"取多数"或静默采信单个端点。生产环境不要用
  同一 provider 的两个入口充当"两个端点"。
- **`witnessId` 必填**：未配置 `witnessId` 的 resolver 在启动时被拒绝（fail-closed）；配置了
  `witnessId` 但不匹配则 claim 不通过。`confirmations` 必须大于 0。
- **不跟随 HTTP 重定向**：端点返回 3xx 视为 RPC 失败；`rpcUrls` 还会校验 scheme、host、端口与
  禁止 userinfo / 空白控制字符。
- **未配置 resolver 时 BFA mint 是硬拒绝**：错误为
  `no claim resolver is configured ... refusing to accept it unverified`，不是告警放行。

字段（JSON 使用 camelCase，顶层未知字段会被拒绝）：

| 字段 | 含义 |
| --- | --- |
| `chainId` | bridge 合约所在 EVM 链的 EIP-155 chain id（Utexo 文档口径为 Arbitrum One `42161`） |
| `contractAddress` | 记录锁仓的 bridge 合约地址 |
| `rpcUrls` | JSON-RPC 端点数组，至少 2 个且互不相同；必须是 `http://` 或 `https://`，禁止 userinfo，不跟随重定向 |
| `confirmations` | 记录达到多少确认后才算 confirmed（必须 > 0） |
| `timeoutMs` | 每个 JSON-RPC 请求的超时（毫秒，必须 > 0） |
| `query.mode` | `logs`（`eth_getLogs`）或 `call`（只读 `eth_call`） |

`logs` 模式按事件读记录：`eventTopic` 是 `topic0`，`fromBlock` 可选；`opid` / `witnessId` 用
`source`（`topic` 或 `data`）+ `index` / `offset` + `byteOrder`（`internal` 或 `display`，不猜）
定位，`amount` 用 `source`（`topic` 或 `data`）+ `index` / `offset` + `type`（`uint256` 或 `uint64`）。
`call` 模式用 `selector` + `opidByteOrder` 调用读方法，再按 `offset` 解析 `amount` / `blockNumber` /
`witnessId`。

最小示例（字段布局须按 Utexo 实际 ABI 填写）：

```json
{
  "chainId": 42161,
  "contractAddress": "0x0000000000000000000000000000000000000000",
  "rpcUrls": ["https://arb1.example-a.net", "https://arb1.example-b.net"],
  "confirmations": 12,
  "timeoutMs": 5000,
  "query": {
    "mode": "logs",
    "eventTopic": "0x0000000000000000000000000000000000000000000000000000000000000000",
    "fromBlock": 0,
    "opid": { "source": "topic", "index": 1, "byteOrder": "display" },
    "amount": { "source": "data", "offset": 0, "type": "uint256" },
    "witnessId": { "source": "data", "offset": 32, "byteOrder": "internal" }
  }
}
```

启动成功会打印 `EVM claim resolver enabled from <path>`；配置错误（端点不足、重复、非 HTTP(S)、
非法 host/端口、超时非正、`confirmations` 为 0、缺少 `witnessId`、地址不可解析等）会让侧车启动失败。

#### 4.4.10.1 侧车启动默认值（生产安全）

侧车进程的生产默认值是 fail-closed 的：

- **监听地址**：`RGB_SIDECAR_LISTEN` 未设置时默认 `127.0.0.1:50061`（仅 loopback）。容器/跨机部署
  必须显式设置（如 `0.0.0.0:50061`）并配合网络隔离/鉴权。
- **必须显式提供**：`RGB_SIDECAR_NETWORK`（未知/空值拒绝启动，不再静默回退 regtest）、
  `RGB_BITCOIND_RPC` / `RGB_BITCOIND_USER` / `RGB_BITCOIND_PASS`、`RGB_SIDECAR_TSS_PUBKEY`。
  拒绝默认凭证（`root` / `1314`）与内置测试 TSS 公钥；公钥必须是合法的 33 字节压缩公钥。
- **测试/开发逃生阀**：显式设置 `RGB_SIDECAR_ALLOW_DEV_DEFAULTS=true`（或 `1`）才允许回退到
  regtest、`root`/`1314` 与测试 TSS 公钥（CI/本地 regtest harness 显式开启此变量）。
- **test-sim 默认关闭**：`RGB_SIDECAR_TEST_LISTEN` 未设置即不启动；镜像与配置文件都不再默认开启，
  测试环境需显式设置 `RGB_SIDECAR_TEST_LISTEN`。
- `RGB_SIDECAR_EVM_CLAIM_RESOLVER` 的配置错误（见 §4.4.10）同样导致启动失败。

#### 4.4.11 侧车运行模式：`full` / `validator`

侧车进程有两种形态，由环境变量 **`RGB_SIDECAR_MODE`** 选择：

- `full`（默认，未设置或空）：原有形态。打开钱包与账本，提供全部 RPC，是唯一**变更状态**的侧车
  （创建 receive、结算 consignment、扫集、提现、合并）。
- `validator`：签名节点形态。加载 RGB stock 与内置 schema 规则（只安装 schema，不写入合约/账本
  状态）、只读 btcd 解析 witness，**不打开钱包、不打开账本**，只提供无状态的校验面。用于让每个
  签名节点独立重跑确定性校验，而不是采信官方节点那一个 full 侧车的结论。

开关在**启动时**读取一次，改动后需重启侧车。

**validator 模式必配项**

| 环境变量 | 作用 |
| --- | --- |
| `RGB_SIDECAR_DATA_DIR` | stock 与 schema 的存放目录（该形态不产生钱包/账本文件）。建议用独立目录：validator 只需要 schema，独立副本才谈得上独立验证 |
| `RGB_BITCOIND_RPC` / `RGB_BITCOIND_USER` / `RGB_BITCOIND_PASS` / `RGB_BITCOIND_CERT` | 只读 witness 解析（`getrawtransaction`、`getblockcount`）；BTC 节点需开 `txindex` |
| `RGB_SIDECAR_NETWORK` | 链网络，必须与合约/genesis 一致 |
| `RGB_SIDECAR_TSS_PUBKEY` | 当前代 TSS 群公钥，用于识别遗留的共享 TSS 脚本；必须与桥当前代一致 |
| `RGB_SIDECAR_TSS_GENERATIONS` | 可选：JSON 数组 `[{"generation":0,"pubkey":"02..."},{"generation":1,"pubkey":"03..."}]`，配置当前与历史代 TSS 群公钥（旧代充值/RGB seal 脚本与扫集需保留）。未设置时等价于单代 `[{generation:0,pubkey:RGB_SIDECAR_TSS_PUBKEY}]` |
| `RGB_SIDECAR_CURRENT_GENERATION` | 可选：当前代编号，必须在 `RGB_SIDECAR_TSS_GENERATIONS` 中；缺省取列表最大代次。扫集/提现默认主池脚本取当前代，旧代用户脚本仍可登记与扫集 |
| `RGB_SIDECAR_CONTRACTS` | 合约声明文件。validator 用它从 genesis **描述**合约（`ListAssets` 的 `precision` / `schemaId`）；`assetId` 必须与 genesis 一致，否则拒绝启动 |
| `RGB_SIDECAR_EVM_CLAIM_RESOLVER` | 可选；BFA mint 的 EVM claim 校验，语义同 §4.4.10 |

未声明合约时 `ListAssets` 返回空：validator 本身仍能校验 consignment（校验只用内置 schema 规则），
但桥的 `ContractPrecisions` 自检会因"侧车不认识该合约"拒绝启动。需要服务某资产时必须声明它的 genesis。

**RPC 面**

| RPC | validator |
| --- | --- |
| `ParseInvoice` | 支持（无状态） |
| `ListAssets` | 支持，返回声明合约的描述（不读账本） |
| `ValidateConsignment` | 支持，与 full 走同一条确定性校验路径 |
| `ListSeals` | **UNIMPLEMENTED**：seal 生命周期是账本状态，validator 不打开账本 |
| `CreateReceive` / `ProvideConsignment` / `ListTransfers` / `GetBalance` / `Sync` / `AdoptContract` / `RegisterDepositScripts` | **UNIMPLEMENTED**：依赖钱包或账本 |
| `BuildWithdrawal` / `FinalizeWithdrawal` / `BuildConsolidation` / `FinalizeConsolidation` / `BuildSweep` / `FinalizeSweep` | **UNIMPLEMENTED**：不构建/定稿 PSBT，不扫集、不提现、不合并 |
| `ParseBtcTx` | **UNIMPLEMENTED**：不属于验证面 |

返回的是明确的 `UNIMPLEMENTED` 错误，**不是空成功**：空 `ListSeals`/`GetBalance` 会被误读成
"侧车没有 seal/余额"，与"validator 不知道"无法区分。`RGB_SIDECAR_TEST_LISTEN` 在 validator 模式下忽略。

**fail-closed 语义**

- stock 打不开或损坏 → **拒绝启动**，绝不替换成空 stock；
- 内置 schema 安装失败 → **拒绝启动**；
- 声明的 genesis 校验失败、`assetId` 与字节不符、或它引用的 schema 未安装 → **拒绝启动**；
- 校验请求里的 consignment 引用未安装的 schema → 返回 `valid=false` 与明确错误，不会按空规则放行；
- 全新的数据目录视为合法首次启动（与 full 相同），只有**打不开**的库才拒绝。

**验证边界（残余依赖）**

validator 的 `ValidateConsignment` 返回的 `recipient_seal_script` 来自"本笔转移实际交付的输出脚本"，
签名节点会用自己的 `(DepositAddress, TSS 公钥)` 派生值逐字节比对后才签名，所以 validator 不需要
watch 集也能独立验证充值。`closed_seals` 依赖 stock 中**已接受的**合约状态；validator 不接收转移，
因此只有在部署方给它一份**已同步的 stock 副本**（只读）时该字段才有值，否则为空。`ListSeals` 是账本
视图，validator 上始终 `UNIMPLEMENTED`；提现签名核对里的 sealed 覆盖度与 `ListSeals` 仍需要账本，
目前仍由官方节点的 full 侧车提供（或将来的 validator 自有只读账本）。

#### 4.4.12 侧车鉴权（`RGB_SIDECAR_AUTH_TOKEN` / `sidecarAuthToken`）

侧车必须鉴权：gRPC（`sidecarAddr`）每个请求带 metadata `authorization: Bearer <token>`；
启用 test-sim HTTP（`RGB_SIDECAR_TEST_LISTEN`，测试专用）时，`/sim/*` 的每个 HTTP 请求也要求
`Authorization: Bearer <token>` 请求头（同一声明式 token，不是独立密钥）。桥（协调者与每个签名节点）
以及运维工具（`reconcile`、signet `_grpc` / `demo`）、E2E 脚本都从 **`RGB_SIDECAR_AUTH_TOKEN`**
环境变量读取共享 token；桥的 TOML 也支持
`[rpc.sub.light.neutrino.rgb20]` 下的 `sidecarAuthToken`（显式配置优先，空则回退到环境变量）。
同一部署内的所有 bridge 节点与侧车（以及 `full` / `validator` 侧车实例）必须使用**同一个** token。

- **生成**：`openssl rand -hex 32`，放在部署密钥管理 / 环境变量注入（compose 用
  `${RGB_SIDECAR_AUTH_TOKEN}` 注入 `rgb-sidecar` 与所有 chain33 节点）；文档、仓库与日志里只放占位符。
- **空 token 默认拒绝**：侧车在 token 为空时**启动失败**；Go 侧车客户端在缺少 token 时也拒绝建立
  连接（fail-closed，日志/错误会提示配置 `RGB_SIDECAR_AUTH_TOKEN` 或 `sidecarAuthToken`）。
- **测试逃生阀**：仅测试可用 `RGB_SIDECAR_ALLOW_INSECURE=true`（或 `1`）允许空 token（侧车与 Go 客户端两侧都
  认同一开关），生产部署禁止设置。
- **网络隔离**：侧车 gRPC 端口只应监听/发布在受控内网或 unix socket 上（不经公网暴露）；即便已启用
  token，也应把 `50061` 限制在 compose 内部网络 / 部署内网，或用 mTLS/反向代理做传输层保护。
  不要把侧车端口直接映射到公网。明文 gRPC 传输只默认允许 unix socket 或 loopback
  （`127.0.0.1` / `::1` / `localhost`）；非 loopback TCP 地址（如 compose 的 `rgb-sidecar:50061`）
  必须在 `[rpc.sub.light.neutrino.rgb20]` 显式设置 `allowInsecureSidecarTCP=true`，否则启动/连接
  fail-closed 报错。生产建议 unix socket 或 TLS，且不要打开该开关。
- **故障症状**：token 不一致/缺失时 gRPC 返回 `Unauthenticated`，桥无法连接侧车（启动期精度核对
  失败或后台轮询报错）。检查两侧环境变量与 TOML 配置是否一致后重启对应进程即可。

## 5. Bitcoin 节点关键配置项

以下示例使用 `bitcoin.conf` 格式说明关键配置（btcd/bitcoin-core 参数名有差异时，以节点实现文档为准）。
示例值为占位符，生产必须替换为强随机凭据：

```ini
# 网络（与 Chain33 的 btcNetName/netName 保持一致）
regtest=1
# testnet=1
# mainnet 默认不需要显式开启

# RPC 监听地址（需保证 Neutrino 的 btcRPC.host 可达）
rpcbind=0.0.0.0
rpcport=18443

# RPC 认证（需与 rpc.sub.light.neutrino.btcRPC.user/pass 一致）
rpcuser=<rpc-user>
rpcpassword=<strong-password>

# TLS / 证书（若启用 TLS，证书路径需与 Neutrino certFile 对应）
# 常见做法是由节点自动生成证书；若禁用 TLS 则需与 disableTLS=true 匹配
# rpcssl=1
# rpcsslcertificatechainfile=/path/to/rpc.cert

# 交易与地址索引（txindex 必须开启）
# 侧车校验 consignment 要用不带 blockhash 的 getrawtransaction，提现确认兜底也读交易；
# 节点还必须保留全链交易数据，否则上述查询会失败。
# addrindex=1 是 neutrino.depositSource="addrindex" 的前提：桥用
# searchrawtransactions 按地址发现充值。watch 模式不需要它。
txindex=1
addrindex=1

# 过滤能力（支持neutrino轻节点）
blockfilterindex=1
peerblockfilters=1
```

字段对照关系：

- `rpc.sub.light.neutrino.btcRPC.host` <-> `rpcbind/rpcport`
- `rpc.sub.light.neutrino.btcRPC.user` <-> `rpcuser`
- `rpc.sub.light.neutrino.btcRPC.pass` <-> `rpcpassword`
- `rpc.sub.light.neutrino.btcRPC.disableTLS/certFile` <-> TLS/证书配置
- `rpc.sub.light.neutrino.netName` <-> `regtest/testnet/mainnet` 网络选择

补充说明（参考 Bitcoin Core Neutrino 模式文档）：

- `txindex=1` 是**硬前提**，不是建议：侧车解析 consignment 锚定的 Bitcoin 交易依赖不带 blockhash 的
  `getrawtransaction`，提现确认的兜底路径也读交易；节点还必须保留**全链交易数据**。
- Bitcoin Core 需支持 BIP157/BIP158（常见要求为 0.21.0+）
- 首次开启 `blockfilterindex=1` 后，节点会重建过滤索引，过程可能较慢
- 如果不希望节点对外自动发现，可在 `bitcoin.conf` 配置 `discover=0`

## 6. TSS 组网说明（当前实现约束）

当前实现建议采用：**1 个官方节点 + N 个第三方节点**（N >= 2，且满足阈值）。

- 官方节点：
  - `rpc.sub.light.neutrino.isOfficialNode=true`
  - 负责发起业务主流程（BTC 同步、充值监听、提现处理、确认提交）
- 第三方节点：
  - `rpc.sub.light.neutrino.isOfficialNode=false`
  - 参与 DKG 和签名协作，不发起官方提交流程
- 角色约定（实践中）：
  - 官方节点 `rank=0`
  - 第三方节点 `rank=1`
- 全体节点必须保持一致：
  - `rpc.sub.light.neutrino.tss.peers`
  - `rpc.sub.light.neutrino.tss.threshold`
- 组网依赖：
  - 平行链需启用 DHT P2P（`[p2p] types=["dht"]` 且 `enable=true`）

## 7. 配置一致性检查清单

上线/联调前建议逐项核对：

- `btcNetName == netName == BTC 节点 network`
  - **`btcNetName` 是共识级配置**：除了决定 BTC 头校验，它还决定 `RegisterDepositScript` 写进共识状态的
    充值地址串。各节点取值不一致会让同一笔绑定交易写出不同的状态，直接造成状态不一致。
- 主链 `guardianParachainTitle == 平行链 Title`
- `commitAddr/authAccount` 与私钥管理匹配；且中继节点地址属于链上 guardian 节点组
- 主链 `[exec.sub.rgbx].guardianParachainTitle` 与平行链 `Title` 一致；该平行链的 paracross 动态
  guardian 节点成员表 `mavl-paracross-nodes-title-<title>` 非空且仅包含受控节点（执行器提交者授权
  以此为准，`[exec.sub.lightclient]` / `[exec.sub.rgbx]` 均不再使用 `commitAddress`）
- `[rpc.sub.light] commitAddr` 只是 para1 本地中继签名地址，不是链上共识授权来源
- **所有节点同一个 build**（锚点表由 btcd 内置 + 部署期配置，见 2.1.1；不同 build 的锚点集合不同，
  头链会在某个高度静默停滞）
- **部署期 BTC 锚点（如启用）只需在主链配置**：主链 `[exec.sub.lightclient]` 配
  `btcCheckpointHeight` + `btcCheckpointHash` + `btcCheckpointHeader`（高度为 2016 周期边界）；para 节点无需复制，中继启动时自动向主链查询并跟随。
  若某 para 本地也配了，必须与主链锚点完全一致（否则启动失败）。不要在
  `[rpc.sub.light.neutrino]` 重复配；bityuan 模板用同一组变量写进主链配置（见 2.1）
- 头链提交起点 = 生效锚点表最高锚点 + 1（主链配置了部署期锚点时为 `btcCheckpointHeight + 1`），由主链
  执行器锚点决定、中继启动时向主链查询后采用；推导、启动期断言与不一致时的处置见 4.1.1
- `blockConfirmations` 符合环境安全要求（测试可低，生产应高）
- `btcWalletBirthday` 已配置为**统一部署起始时间**（RFC3339，**生产必填**）：未配置时新建
  `btcwallet.db` 从"现在"开始扫，部署之前的充值看不到（启动会打 ALERT）
- `mainChainConfirmations` 与本链的出块速度和重组风险匹配（默认 6）：它只影响本链 pending 的
  等待深度，与 BTC 的 `blockConfirmations` 无关
- 链上 `[exec.sub.rgbx].minBtcConfirmations`（N）符合上线要求（默认 6）：它就是充值到账延迟
  （≈ N 个 BTC 块）与重组风险的那个旋钮；中继**不需要**配任何镜像值，它直接查链上（见 2.2）
- `btcRPC.host/user/pass/TLS` 与 BTC 节点一致
- 全部 TSS 节点的 `peers/threshold` 一致，且 `rank` 分配无冲突
- 每个节点的 `neutrino.db` 是**与当前链同一代**的那份（启动自检会拒掉与链上组公钥不一致的节点，
  见 4.3.1）；`tss.allowShareMismatch` 保持默认关闭

## 8. 最小示例（仅配置片段）

```toml
# main
[exec.sub.lightclient]
btcNetName="regtest"
allowRegtestTimeWarp=true
# 可选（主网在主链配置填；必须成对；para 无需复制，中继自动跟随主链锚点。
# 此处 regtest 示例留空 = 使用默认无锚点）
# btcCheckpointHeight=<height>   # 必须是 2016 的整数倍
# btcCheckpointHash="<hash>"
# btcCheckpointHeader="<raw-80-byte-header-hex>"

[exec.sub.rgbx]
crossChainAssetPrefix="X"
guardianParachainTitle="user.p.rgbx."

# para root-level
Title="user.p.rgbx."

[p2p]
types=["dht"]
enable=true
waitPid=false

[p2p.sub.dht]
DHTDataPath="paradatadir/p2pstore"

[rpc.parachain]
mainChainGrpcAddr="127.0.0.1:8802"

[consensus.sub.para]
authAccount="1xxxxxxxxxxxxxxxx"

[crypto]
enableTSS=true

[rpc.sub.light]
clients=["neutrino"]
commitAddr="1xxxxxxxxxxxxxxxx"

[rpc.sub.light.neutrino]
isOfficialNode=true
netName="regtest"
connectPeers=["127.0.0.1:18444"]
btcBlockInterval=2
blockConfirmations=1
mainChainConfirmations=6
btcWalletBirthday="2026-01-01T00:00:00Z" # 统一部署起始时间；生产必填，示例值需替换
maxUtxoRescanTime=60

[rpc.sub.light.neutrino.btcRPC]
host="127.0.0.1:18443"
user="<rpc-user>"          # 示例值，生产必须替换为强随机凭据
pass="<strong-password>"
disableTLS=false
certFile="/path/to/rpc.cert"

[rpc.sub.light.neutrino.tss]
peers=["1addrA","1addrB","1addrC","1addrD"]
threshold=3
rank=0 # 官方节点；第三方节点配置为 rank=1，且 isOfficialNode=false
```

第三方节点相对官方节点的最小差异：

- `[rpc.sub.light.neutrino] isOfficialNode=false`
- `[rpc.sub.light.neutrino.tss] rank=1`
- 节点自身 `authAccount` / `commitAddr` 使用本节点受控地址
- `peers` 与 `threshold` 必须与官方节点保持一致

## 9. 常见配置错误

- 网络不一致：`netName` 与 BTC 实际网络不一致导致校验失败
- TLS 不匹配：启用 TLS 但 `certFile` 错误或证书主机名不匹配
- TSS 不一致：节点间 `peers/threshold` 不一致导致 DKG 或签名异常
- 多官方节点：多个 `isOfficialNode=true` 节点并行处理，导致重复提交/状态竞争
- 确认数过低：测试通过但生产抗重组能力不足
- 授权地址不匹配：`commitAddr/authAccount` 与私钥不对应，或该地址不在链上 guardian 节点组成员表中
- 侧车 gRPC 返回 `Unauthenticated` / 启动报 `sidecar auth token not configured`：桥节点与侧车的
  `RGB_SIDECAR_AUTH_TOKEN`（或 TOML `rgb20.sidecarAuthToken`）缺失或不一致，见 4.4.12
- 交易被拒 `ErrGuardianNodeGroupUnavailable` / `ErrIllegalCommitAddress` / `ErrGetGuardianNodeAddress` / `ErrInvalidGuardianCommitter`：
  链上 guardian 动态成员表缺失/为空，或提交者不是当前 guardian 节点组（paracross 动态成员表
  `mavl-paracross-nodes-title-<title>`）成员；按 2.1 / 2.2 核对平行链节点组状态与
  `guardianParachainTitle`。不再是 `commitAddress` 配置缺失问题（该配置项已移除）
- 首个 BTC 头被拒（`ErrBtcHeaderNoAnchor`）：bootstrap 起点既不是创世、也没命中锚点表；按 2.1.1 的锚点
  规则处置（错误信息已给出本网络已知锚点与期望的首个提交高度）
- 启动期 ERROR "the locally derived bootstrap start height does not match the on-chain btc checkpoint,
  refusing to submit btc headers"：中继采用的起点与主链执行器给出的锚点不配套，说明两边 checkpoint
  集不同源：检查 para 本地 `[exec.sub.lightclient]` 是否配了与主链不同的 `btcCheckpointHeight/Hash`、
  是否同一个 build / 同一版 btcd、是否启用了 `extraBtcCheckpoints`；中继按 fail-closed 不发交易，配置
  一致后重启即恢复（见 4.1.1）
- 启动失败 `btc checkpoint mismatch: local [exec.sub.lightclient] configures ... but the main-chain
  lightclient executor anchor is ...`：para 本地配置的锚点与主链不一致，按 fail-closed 拒绝启动；删除
  para 本地该段（自动跟随主链）或改为主链同值后重启
- `btcCheckpointHeight/Hash/Header` 配错或缺失：节点启动失败（校验见 2.1）；高度必须严格高于内置最高锚点、
  为 2016 的整数倍（难度周期边界），哈希为 64 位 hex，`btcCheckpointHeader` 为 80 字节原始头的 160 位 hex
  且推导 hash 与 `btcCheckpointHash` 一致，且只在全新链/头链状态下设置
- 读不到历史充值（重启后/换机后老充值不出现）：中继只重放钱包自己看得见的交易，而钱包能看见哪些由它的
  生日（`btcwallet.db` 创建时刻）决定 —— 全新节点首启、或 `btcwallet.db` 被清/重建，都看不到更早的充值，
  且**没有任何配置能改变这一点**（唯一恢复途径是从备份还原 `btcwallet.db`，见 4.1.2）
- 提交头数过大（`ErrBtcHeadersTooMany`）：单笔超过 64 个头会被拒（中继自身 batchSize=64，正好在上限，
  且会截断更大的批）。自行写中继脚本时同样要 ≤ 64
- 批内高度重复/跳高（`ErrBtcHeaderDuplicateHeight`）：中继必须按高度逐个 +1 提交，不能跳块或重发
- 充值迟迟不到账（比预期晚几个块）：正常行为，见 2.2.1/4.4.1 —— 中继会等
  `best >= H + B + N - 1` 才提交（延迟 ≈ N 个 BTC 块）。想缩短就把链上 `minBtcConfirmations`（N）
  调小（代价是重组风险，见 2.2），**不要**去改 `blockConfirmations`（它同时是头链保留深度与充值通知
  阈值，改了会同时影响头链提交与既有确认语义）
- 充值一直不提交、日志里 `deposit depth gate: ... confirmations unavailable`：中继读不到链上 N
  （主链未就绪，或主链执行器是旧版本、没有 `GetRgbxMinBtcConfirmations` 查询）。中继按 fail-closed
  不提交（见 2.2），升级主链执行器即恢复，不需要改中继配置
- E2E/CI 里看不出"提交那一刻链上深度是 0"的坑：CI 把 `blockConfirmations=1` 与
  `minBtcConfirmations=1` 一起配（见 2.2 与 4.1），N=1 时深度 0 也够，等于把这条交互掩盖了。本地验证
  必须显式用 N > 1（单测已覆盖，见 `rgb20/deposit_retry_test.go`）
- 启动即退出、ERROR "local tss share does not match the on-chain cross chain info"：该节点的 share
  与链上组公钥不是同一代（share 丢失后 re-DKG / 换过钥 / 从别的环境恢复过数据），按 fail-closed
  **拒绝启动**（见 4.3.1）。恢复办法是还原与链同一代的 `neutrino.db`，或重建整组；**重新 DKG 修不了**
  （同 symbol 的 `CrossChainInfo` 已被占死，新组公钥提交会被按 duplicate 放过）。
  `tss.allowShareMismatch=true` 只是临时把它拉起来（带病运行），不是修复
