# 提现「锁定模型」设计文档

> **状态：已实现**（含 `UnlockAsset` / `Exec_Unlock` / `AbandonWithdraw` 与
> `Query_GetCrossChainLockAddress`）。文中的 `file:line` 是静态阅读快照，实现变动后可能漂移，
> 定位以符号名为准。

---

## 0. 锁定模型

用户提交 `rgbx withdraw` 时，链上**不销毁**，而是把资产从 `tx.From()` **转进一个锁定地址**
（`crosschain.go:416`，`accDB.Transfer(tx.From(), lockAddr, withdraw.GetAmount())`）。

- 锁定地址是确定性的：`accDB.ExecAddress(RgbxX + "-crosschain-lock")`（`account.go:12-14`）。
- 真正的销毁发生在**结算**时：桥提交 `Confirm` 之后，`confirmWithdrawSettlement` 从锁定地址 `Burn`（`exec.go:313`）。
- 解锁走独立路径：门限组对 `UnlockAsset` 出具签名后，`Exec_Unlock` 把锁定额度转回台账登记的 owner。

锁定地址的额度只能被 `Burn` 或 `Unlock` 消耗一次。状态机、防重放键、台账语义都围绕这条不变式设计：

> **解锁不是"从销毁改成锁定"，而是给已经存在的锁定补上退回路径，并把"什么时候允许解锁"做成可判定的判据。**

---

## 1. 现状：一笔提现的完整生命周期

### 1.1 链上（chain33 / rgbx 执行器）

| 步骤 | 位置 | 做什么 | 落在哪 |
|---|---|---|---|
| ① 提交 | `checktx.go:678` `checkWithdraw` | 先验检查（见 §5 表） | 无 |
| ② 锁定 | `crosschain.go:354` `Exec_Withdraw` | 派生 `BurnOperationID(symbol, chain33TxHash)`（`crosschain.go:404`） | — |
| ③ 记台账 | `crosschain.go:410` → `operation.go:113-141` `recordBurnOperation` | 写不可变记录 + 下标 + 供应量索引（**不动 `burned`**，`operation.go:110-112`） | stateDB（共识） |
| ④ 转账 | `crosschain.go:416` | `tx.From()` → 锁定地址 | stateDB（账户余额） |
| ⑤ 存单条共识交易记录 | `crosschain.go` `Exec_Withdraw` | `formatTxStateKey(txHash)` 写一条 `RgbxTxState{Pending, Payload}`（归一后的 `WithdrawAsset` + `PendingTx{...}`） | stateDB（共识） |
| ⑥ 发日志 | `crosschain.go` `Exec_Withdraw` | `TyPendingTxLog`（`ExecLocal_Withdraw` 据此写 LocalDB 查询索引） | 回执 log |
| ⑦ 写 LocalDB 查询索引 | `exec_local.go:50-82` `ExecLocal_Withdraw` | 由 ⑥ 的 log 写 height/index、按 from、txhash→blockIndex 索引供 `Query_ListPendingTx` 桥轮询（**不是共识判据**） | LocalDB（节点私有，查询索引） |
| ⑧ 桥拉取 | `rgbx.go:109-170` `pullPendingTx`（每 10s） | `Query_ListPendingTx` → `withdrawReqChan`（`rgbx.go:142-145`） | — |
| ⑨ 桥构造+签名+广播 | 见 §1.2 | — | 桥本地 bolt（`neutrino.db`） |
| ⑩ 桥提交确认 | `bitcoin.go:1040` `commitWithdrawConfirm` / `processWithdrawConfirm`（`bitcoin.go:1089`） | 提交 `ConfirmTx{ActionType: TyWithdrawAsset}`；RGB20 先走 TSS 签名轮次填充 `thresholdSig`（`withdrawconfirm.go`） | chain33 交易 |
| ⑪ 确认校验 | `checktx.go:1135` `checkConfirm` → `validate_proof.go:71` `checkWithdrawConfirm` | 终态/去重键检查（`checktx.go:1156-1170`，在 pending 查询之前）→ 读共识 pending（`checktx.go:1172-1185`）→ SPV 证明 → OP_RETURN 承诺（BTC 与 RGB20 均需）→ （非 RGB20）金额脚本 → 台账 → （RGB20）TSS 门限签名 `thresholdSig` → 确认深度 | — |
| ⑫ 销毁 | `exec.go` `confirmWithdrawSettlement` | 复验台账 → **从锁定地址 Burn** → 写终态键 `formatWithdrawFinalKey` → `burned += amount`；共识交易记录不再删除（StateDB 无删除语义，终态由 final/used 键表达） | stateDB（共识） |

关键点：

- **⑤ 的单条交易记录存在共识状态**（`formatTxStateKey`：`pending` 绑定字段 + `payload` 原始 action 合并为一条 `RgbxTxState`；mint/transfer 同理），⑫ 与 `validate_proof.go` 从同一条记录读 `payload` 拿到金额，所以「这笔提现的金额」在锁定时就被钉死，结算时不可篡改 —— 这是 `S2` 台账设计的原意（`operation.go:104-112`、`operation.go:162-174`）。
- **⑥ 的 pendingTx 绑定字段与 payload 在同一条共识记录里**，`checkConfirm` 用 `readTxState` / `readTxPayload` 从 stateDB 读取；终态/去重键检查（`formatWithdrawFinalKey` / `formatConfirmUsedKey`）更早执行，且对所有 `Confirm`（含 `Timeout`）生效。**不删除待确认记录**：StateDB 没有删除语义（写 nil value 在 kvmvccmavl 下仍会读出旧值），结算/解锁成功后记录保留，终态只由 final/used 键判定（`markConfirmUsed` / `confirmWithdrawSettlement` 均不写删除 KV）。**⑦ 的 LocalDB 记录只是节点私有查询索引**（`exec_local.go:15-21,50-82`），不是确认判据；**任何新的解锁判据都不能依赖它或任何节点私有数据**（`validate_proof.go:82-85` 已确立这条原则：CheckTx 在出块执行阶段被每个节点重跑，读节点私有数据会让"区块是否合法"依赖各节点本地库；共识交易记录与终态键在 stateDB 才保证各节点同结论）。
- **⑪ 显式拒绝 `Timeout`**（`checktx.go:1222-1227`，错误码 `ErrWithdrawConfirmTimeoutNotAllowed`，`checktx.go:113`），且 `Exec_Confirm` 对 `Timeout` 直接返回空回执（`exec.go:156-158`）。也就是说**当前提现这条路上完全没有"超时即处理"的机制** —— 这正是问题所在：桥不推进，资产永远躺在锁定地址里。

### 1.1.1 Confirm 的信任假设（RGB20）

- 链上 `Confirm`（`checkWithdrawConfirm`，`validate_proof.go`）核对的是：提交者为当前 guardian 节点（paracross 动态成员表 `mavl-paracross-nodes-title-<guardianParachainTitle>`，见 `checktx.go` 的 `checkConfirm`）、
  SPV/merkle 证明有效、BTC 放款交易带 `rgbx:withdraw:<burn>` OP_RETURN 承诺、台账/供应量一致、
  （RGB20）`thresholdSig` 为门限组对 `(burn tx hash, BTC 放款 txid, consignmentHash)` 的有效 DER 签名、
  确认深度足够；非 RGB20 提现额外核对输出金额与收款脚本，**RGB20 提现有意不核对发票/交付内容**。
- **RGB20 提现确认需要 TSS 门限组签名**（`Confirm.thresholdSig`，字段 10；非 RGB20 必须为空，否则
  `ErrThresholdSigNotAllowed`）：单个 guardian 不能再用一笔自造的最小 BTC 交易（只带 `rgbx:withdraw:<burn>`
  OP_RETURN）销毁用户锁定的余额。签名用锁定时那一代的组公钥（`unlockPubkeyForWithdraw`）验证；摘要为
  `WithdrawConfirmSignDigest` = `sha256("rgbx/withdraw/v1" || 0x00 || u32be(len)||burn || u32be(len)||btcTxid ||
  u32be(len)||consignmentHash)`，其中 `btcTxid` 是 `wire.MsgTx.TxHash().CloneBytes()`（chainhash 内部字节序，
  非反转展示字符串），`consignmentHash` 为空或 32 字节 sha256（长度前缀让两者明确区分）。桥侧签名轮次与
  链上验签共用同一个 `rtypes.WithdrawConfirmSignDigest`，签名类型为
  `transactionTypeRgbxWithdrawConfirm`（`withdrawconfirm.go`）；签名节点按链上事实核对 pending / Withdraw
  payload / CrossChainInfo / 终态 / 代数后才签本地派生的摘要。
- 签名轮次仍依赖门限组的诚实性（门限组必须确认放款交易与 RGB 交付真实）：链上无法验证 consignment
  内部交付内容，但单个 guardian（或单把泄露密钥）已不足以触发结算。
- 可选未来加固：`Confirm.ConsignmentHash` 的内容仍未被链上核对（目前只做 32 字节结构校验、仅 RGB20
  携带）；若未来要求提交并核对 consignment 摘要，可把「这份 consignment 与该笔 burn 的绑定」变成
  更完整的可判定事实，但链上仍无法验证 consignment 内部交付内容。

### 1.1.2 BTC 提现 Confirm 的金额结算规则

BTC 提现的 `Confirm` 结算金额校验（`validate_proof.go` `validateWithdrawTxContent`）是**上限规则**，不是净额精确相等规则：

- 收款输出金额必须满足 `destAmount > 0` 且 `destAmount <= pending.Amount`；
- 实际手续费 `fee = pending.Amount - destAmount` 必须满足 `fee <= max(btcTx.SerializeSizeStripped() + 108*len(TxIn), btcTx.SerializeSize()) * effectiveFeeRate + 546`；
- `effectiveFeeRate = max(pending.FeeRate, latestAcceptedBumpFeeRate)`，`pending.FeeRate <= 0` 时按 1 取。
- 不要求手续费严格等于某个构造值：最终签名交易大小随签名 DER 长度波动，被接受的加价（fee bump）也会抬高费率；546 sat 的容差（`withdrawFeeToleranceSats`）吸收这部分差异。

现有单测已覆盖「精确手续费通过、恰在上限通过、超过上限拒绝」三种情形；实现与判定以此上限口径为准。

### 1.2 桥侧（neutrino）

- 主循环 `withdrawalProcessor`（`bitcoin.go:636-714`），三类队列（BTC 提现 / RGB20 提现 / confirm）在同一个 `retryTicker` 上重试（`bitcoin.go:650-671`）。
- **BTC 提现**：`processWithdrawRequest`（`bitcoin.go:341-411`）
  - 构建 → 选 UTXO 并锁定 → 首次写 `stickyUTXO`（`bitcoin.go:371-377`，之后不可改）
  - 自校验 → `processSignBtcTx` → 广播（`bitcoin.go:390`）
  - 广播后落盘 `withdrawStatusSent`（`bitcoin.go:405`）
  - 已有快照非空但 sticky 为空 ⇒ 直接跳过重试（`bitcoin.go:705-708`，fail-closed）
- **RGB20 提现**：`retryRgb20Withdraw`（`bitcoin.go:617-633`）→ `rgb20.Withdraw`（`rgb20/withdraw.go:255-391`）
  - `BuildWithdrawal`（侧车）→ `ValidateWithdrawPsbt` 交叉核对 → `persistStickySeal`（`rgb20/withdraw.go:330`）→ `SignPsbt`（TSS）→ `FinalizeWithdrawal` → txid↔pending 映射 → `BroadcastTx`（`rgb20/withdraw.go:380`）
  - `BroadcastTx` 成功后落盘 `withdrawStatusSent`（`rgb20withdraw.go:198-203`）
- **不可恢复的失败**：`retryRgb20Withdraw` 经 `rgb20.IsUnrecoverableWithdraw` 判为永久（侧车 permanent 错误等）后走 `handleUnrecoverableRgb20Withdraw`（`unlock.go`）：若该 burn **尚未产生任何付款签名**，自动落盘 `withdrawStatusUnlockPending` 并请求 TSS 组签 `UnlockAsset`（`tryUnlockWithdraw`）；若已有付款签名，只能继续重试结算，绝不解锁（防双付）。
- 桥本地状态桶（全部在 `n.neutrinoCfg.Database`，即 `neutrino.db`，`bitcoin.go:434`）：
  - `rgbx-withdraw-state`：`broadcasted` / `confirmed` / `unrecoverable`（`bitcoin.go:419-425`）
  - `rgbx-withdraw-sticky-utxo`（`bitcoin.go:426`）
  - `rgb20-withdraw-sticky-seal` / `rgb20-withdraw-txid`（`rgb20/withdraw.go:22-24`）
  - **这些全是节点私有的，不是共识状态，且不随 chain33 重组回滚。**

### 1.3 TSS 签名轮次（门限）

- 协调者发起：`signPsbt`（`tss.go:859-900`）→ 挑签名者 → 广播 `rgb20-withdraw` 签名通知（带完整提现上下文，`tss.go:879-886`）→ `signPsbtWithSigners` → 每个输入一次 `signMsg`。
- `signMsg`（`tss.go:750-775`）直接调 `cggmp.ProcessSign(signers, t.threshold, msg, dkgResult, refreshResult, sessionName)`（`tss.go:758`）。
- 签名者选取：`waitForSufficientSigners`（`tss.go:624-631`）→ `pickSigners`（`tss.go:642-658`）→ `selectSignerCombination`（`tss.go:668-686`），**返回恰好 `threshold` 个**，并要求 Birkhoff rank 升序满足 `rank_i <= i`（`tss.go:694-700` 的 `validateSignerCombination`）。

**门限数**：

- 代码里**没有** `TSS_THRESHOLD` 这个 Go 常量；门限是配置项 `Threshold uint32`（`config.go:182`）。
- 部署形态是 **4 节点 + threshold = 3**，rank = `{0,1,1,1}`（`config.go:177-186`、`tss.go:259-262`、`tss.go:660-667`）。
- CI 里 `TSS_THRESHOLD` 是 shell 变量，默认 3，渲染进 TSS 配置：`plugin/dapp/rgbx/cmd/ci/docker-compose.sh:98`（`TSS_THRESHOLD="${TSS_THRESHOLD:-3}"`）与 `:333`（`threshold=${TSS_THRESHOLD}`）。

**结论：门限 = 3/4；部分签名 1–2 份不构成威胁。**

---

## 2. 状态机

### 2.1 状态

一笔提现（以 **chain33 burn 交易哈希** 为唯一身份，也就是 `BurnOperationID` 的原像之一，`types/operation.go:87`）落在一个终态三选一上：

| 状态 | 含义 | 资产在哪 | 能否再变 |
|---|---|---|---|
| `Locked` | 已锁定，等待桥推进 | 锁定地址 | 能 |
| `Settled` | 已销毁放款 | 已销毁（`burned` 已累加） | **终态** |
| `Released` | 已解锁退回 | 已回到原主 | **终态** |

### 2.2 允许的迁移

| from | to | 触发者 | 授权要求 | 链上判据 |
|---|---|---|---|---|
| — | `Locked` | 用户本人 | 用户签名 + `checkWithdraw` 全部先验检查 | `checktx.go:678-749` |
| `Locked` | `Settled` | 桥（任何人可提交，但…） | `tx.From()` 为链上 guardian 节点组成员（paracross 动态成员表，见 `checktx.go` 的 `checkConfirm`）+ 有效 SPV/merkle 证明 + OP_RETURN 承诺（BTC 与 RGB20 均需）+ 金额脚本（非 RGB20）+ 台账一致 +（RGB20）`thresholdSig` 门限签名 + 确认深度 | `validate_proof.go:67-190` |
| `Locked` | `Released` | 桥（提交者无关，门限组出放弃签名） | 门限组对 `UnlockAsset` 的签名（`unlockSig`）+ 台账 / 终态检查 | **已实现**：`checkUnlock` / `Exec_Unlock` |

### 2.3 禁止的迁移

- `Settled → Released`、`Released → Settled`：两者互斥，必须由同一个终态键挡住（见 §4）。
- `Locked → Locked`：同一 burn 哈希不可能被 `Exec_Withdraw` 执行两次（交易身份唯一）。
- **`Locked → Released` 不得由「超时」单独触发**。`Confirm.Timeout` 这条路已经被显式关掉（`checktx.go:1222-1227`），解锁若复用"超时即退"等于把它从后门打开，而超时不等于未签名。

---

## 3. 「签名是否达成」这个判据怎么落地

### 3.1 这个事实存在哪：**只存在于进程内，重启即丢，且不可被第三方验证**

逐条核实：

| 相关事实 | 存放位置 | 落盘？ | 重启后？ | 第三方可验证？ |
|---|---|---|---|---|
| 该轮选了哪些签名节点 | `tssService.signRoundSigners`，**内存 map**（定义 `tss.go:205-214`；写 `tss.go:1010-1014`；读 `tss.go:1017-1021`） | ❌ | ❌ 丢 | ❌ |
| 确定性拒签回执 | `tssService.signRejections`，**内存 map**（定义 `tss.go:210-213`；读 `tss.go:1024-1031`） | ❌ | ❌ 丢 | ❌ |
| 组签名的**产物** | `signResult.sig`（`tss.go:179-182`），函数局部 → 返回给 `Adapter.Withdraw`（`rgb20/withdraw.go:338`）→ Finalize（`rgb20/withdraw.go:356`）→ 广播（`rgb20/withdraw.go:380`） | ❌ **从不落盘** | ❌ | ❌ |
| 「桥已经推进到广播」 | `withdrawStatusSent`（常量 `bitcoin.go:421`；写 BTC 侧 `bitcoin.go:405`、RGB20 侧 `rgb20withdraw.go:199`；读 `bitcoin.go:432-446`） | ✅ bolt（`neutrino.db`） | ✅ | ❌ **节点私有** |
| 「链上是否已结算」 | `formatWithdrawUsedKey(burnTxHash)`（`kv.go:77-80`；写 `exec.go:265-268`；读 `validate_proof.go:73-78`） | ✅ stateDB | ✅ | ✅（共识） |
| 「链上是否登记过这笔提现」 | 台账记录 `formatOperationRecordKey(opID)`（`kv.go:121-123`；写 `operation.go:56-65`） | ✅ stateDB | ✅ | ✅（共识） |

**链上完全没有"这笔提现签过名"的任何痕迹。** 链上与提现相关的共识状态只有三样：payload（`crosschain.go:176`）、台账记录（`operation.go:104`）、已结算键（`exec.go:265`）。

注意 `withdrawStatusSent` 的**位置很尴尬**：它写在**广播成功之后**，也就是说「签名已达成但广播失败/还没广播」这个窗口里它是**空**的。而 `rgb20.Withdraw` 里的那条护栏（`rgb20/withdraw.go:282-287`）恰恰把「state 非空但 sticky 为空」当成致命不一致处理 —— 说明作者也认为「有 state 就一定签过」，但反向（「无 state 就没签过」）**不成立**。

### 3.2 结论：让它变成可判定，只有一条路 —— 把它做成一次门限签名的**产物**

「签名达成了」**可以**被证明（出示签名即可验证）；「签名**没有**达成」**无法**被证明（否认事实，要穷举所有可能的签名轮次）。「签名没有达成本身无法证明」也是同一个道理，只是换到了签名这一层。

所以解锁条件**不能**定义成「证明桥没签名」，而必须定义成：

> **门限组对「放弃这笔提现」这件事本身出具一次签名。出示不出这个签名，就不允许解锁。**

这样：
- 「放弃」需要一个 3/4 门限签名；
- 「付款」需要同一个 3/4 门限签名（`signMsg` 用同一把 DKG 群钥，`tss.go:758` → `tss.go:765-771`）；
- 二者绑在同一笔 pending 上 ⇒ **单节点两边都做不了**。

### 3.3 链上已经有现成的验证原语，不需要新造

充值侧早就实现了「链上验一个 TSS 门限签名」：

```go
// threshold.go:33-58
func verifyThresholdSig(pub []byte, dep *rtypes.DepositAsset) error {
    ...
    pubKey, err := btcec.ParsePubKey(pub)          // pub = CrossChainInfo.Pubkey
    sig, err := ecdsa.ParseDERSignature(dep.GetThresholdSig())
    msg := computeDepositSignMessage(dep)          // threshold.go:23-29
    if !sig.Verify(msg, pubKey) { return ErrInvalidThresholdSig }
    ...
}
```

配套事实：

- 群公钥存在共识状态：`Exec_CommitDKG` 写 `CrossChainInfo.Pubkey`（`crosschain.go:52-64`，字段在 `:59`）。
- **所有 symbol 都强制带公钥**，包括 BTC：`checkCommitDKG` 的注释与实现明确写死（`checktx.go:296-302`：*"所有 symbol（含 BTC/XBTC）都必须提交 TSS 组公钥，并校验 hash160(pubkey) == pkScript[2:]，… 原 RGB20 分支 BL-1 提升为全局"*），实现见 `checktx.go:304-313`（`ParseDepositTssPubKey` + `pkScript[2:]` 逐字节比对，无 symbol 分支）。
- 消息口径是 `sha256("rgbx/deposit/v1" || 0x00 || types.Encode(DepositAsset{thresholdSig: nil}))`（`rtypes.DepositSignDigest`），桥侧同形实现见 `tss.go:1123-1126`。

**所以「放弃证书」可以直接复用这条路径**：链上按同一套口径算消息、用同一把公钥验签。BTC 与 RGB20 两条提现路径都能用。

### 3.4 字段与 action

1. 一个 proto 消息（`plugin/dapp/rgbx/proto/rgbx.proto`），语义 = 一笔**放弃授权**：
   ```
   message UnlockAsset {
       string asset_symbol       = 1;  // 与 withdraw 同一归一化口径
       bytes  chain33_tx_hash    = 2;  // burn 的 chain33 哈希（唯一身份）
       int64  amount             = 3;  // 必须等于锁定时写下的台账金额
       bytes  threshold_sig      = 4;  // 门限组对 (1)(2)(3) 的签名；进消息原像时置空
   }
   ```
   消息原像口径与充值同形（带各自 domain）：`sha256("rgbx/unlock/v1" || 0x00 || types.Encode(&UnlockAsset{..., unlockSig: nil}))`（`rtypes.UnlockSignDigest`）。

2. 一个 action 类型 `TyUnlockAsset` + `NameUnlockAssetAction = "Unlock"` + `ActionName` 映射（现表在 `types/rgbx.go:26-62`，`GetActionName` 在 `:116-134`）。

3. **一个终态键**（共识状态）—— 这是防重放的核心，见 §4。

链上不维护"是否已签名"的状态字段：签名本身就是判据，链上验签即可（"签没签过"在链上本来就拿不到真值）。
`CrossChainInfo` 与 `PendingTx` / localdb 结构都不需要改动。

### 3.5 反向的一半（"已达成则不可放弃"）在链上不可判，只能靠桥侧策略

「付款签名已达成 ⇒ 不可放弃」这一半，链上做不到：付款签名存在与否，链上无从知道（桥可以把签名藏起来）。

可落地的策略护栏：

- 新增签名轮次类型 `rgb20-withdraw-abandon`（现有类型定义见 `tss.go:37-48`，`transactionTypeRgb20Withdraw` / `...Reject` / `...TestSign`）。
- 签名节点在参与放弃签名**之前**，先查自己的 `WithdrawState(burnHash)`（`rgb20withdraw.go:106-110` → `bitcoin.go:432-446`）：**非空（= `broadcasted`）即拒签放弃**。理由是广播意味着签名已达成且付款可能已在路上。
- 这条是**策略**（各桥节点本地行为），不是共识判据 ⇒ 它挡的是"诚实节点被误导"，挡不住"3/4 节点合谋"（合谋超出整个桥的信任假设，可接受）。

**残余风险见 §7-Q2**：桥侧失联/作恶时，用户仍可能拿到一个合法的放弃证书，而桥手里同时握着一个有效的付款签名。这是本模型最大的未闭合面。

---

## 4. 防重放：同一笔 pending 不能既解锁又销毁

### 4.1 当前机制（结算侧）

- `formatWithdrawUsedKey(burnTxHash)`（`kv.go:77-80`，`sha256` 定长化后拼前缀），写点在 `exec.go:265-268`（**只在结算成功时随回执 KV 写**），读点在 `validate_proof.go:73-78`。
- 读的语义是 fail-closed：**只有 `ErrNotFound` 才放行**（`validate_proof.go:74`：`if !errors.Is(err, types.ErrNotFound) { return ErrWithdrawAlreadyConfirmed }`）。
- 随状态库一起提交/回滚，所以重组后重放同一笔确认不会被误判（`kv.go:82-105` 的 E14 注释把这条原则写透了）。
- 台账记录另有第二层：`newOperationRecordKV` 只允许写一次，读到任何已存在的键就拒（`operation.go:56-65`），且**没有更新路径**。

### 4.2 竞态清单与结论

**C1 —— 同区块内 `Confirm` 与 `Unlock` 同时提交（最核心的一条）**

- chain33 在一个区块内**串行**执行交易，后一笔看得到前一笔写入的 stateDB。因此互斥是**可达成的**，但**前提是两边都查**。
- 只查一边就会漏：当前 `markConfirmUsed`（`exec.go:209-219`）**只写不查**，查在 CheckTx 的另一侧（`validate_proof.go:73`）。解锁如果只在 CheckTx 里查「已结算键」、而结算侧不查「已解锁键」，那么在一个块里 `Confirm` 排在 `Unlock` 后面时，`Confirm` 会照常销毁 —— 同一笔 burn 既解锁又销毁。
- **结论：必须两边互查。** 具体见 §7-Q3。
- **建议（更稳）**：把两条终态收敛到**一把键**、**写一次**：
  ```
  formatWithdrawFinalKey(burnTxHash) -> "settled" | "released"
  ```
  第一笔写者赢，第二笔读到即拒。少一处漂移、语义单一、天然幂等。代价是动了既有的 `formatWithdrawUsedKey` 口径（本链未上线，`validate_proof.go:122-124` 与 `kv.go:110-113` 都已确立"不留兼容分支"的先例）。

**C2 —— 同一笔 `Unlock` 重复提交**

- 靠 C1 的终态键挡住：第二次读到键即拒（幂等键 = burn 哈希，天然唯一，不需要额外序号）。
- 链上也天然防一层：必须重新发一笔交易，而状态已经变了。

**C3 —— 时序竞态：解锁先上链，桥随后才广播付款**

- **链上不可判**（§3.2）。
- 后果：用户拿回锁定额度 **且** 收到 RGB/BTC 资产 = 桥净亏。
- 缓解只能在桥侧：签名节点拒签放弃（§3.5）。**残余风险见 §7-Q2。**

**C4 —— 重组（reorg）**

- 链上：所有终态键都在 stateDB ⇒ 随重组回滚 ⇒ "回滚后重放同一笔"不会被误判（既有原则，`kv.go:82-105`）。
- 桥侧：`withdrawStatusSent` / `confirmed` / sticky 都在 `neutrino.db`，**不随 chain33 回滚**。重组后链上回到 `Locked`，桥侧仍是 `broadcasted`。解锁引入后，这个既有偏差的新表现是"链上允许解锁、桥侧仍认为已付款"。
- **结论：不改结构，但要在运维文档里明确**，且 §3.5 的护栏按"桥侧状态偏保守"设计（sticky/state 非空一律不当成可放弃）。

**C5 —— 跨节点一致性**

- 终态键在共识状态 ⇒ CheckTx 各节点读到同一结论（`validate_proof.go:82-85` 已确立）。
- **解锁路径必须同样不读 LocalDB**，尤其不能读 `pendingTx` 的 LocalDB 查询索引（那是节点私有的，`exec_local.go:50-82`；共识交易记录在 stateDB 的 `formatTxStateKey` 下，单条 `RgbxTxState` 同时含 pending 绑定字段与 payload）；金额与归属一律取共识状态里的台账记录（`operation.go:113-141`）与同一交易记录的 payload（`crosschain.go` `Exec_Withdraw`）。

**C6 —— `Timeout` 路径不得复用**

- `checkConfirm` 对 withdraw 显式拒绝 `Timeout`（`checktx.go:1222-1227`）；`Exec_Confirm` 对 `Timeout` 直接返回空回执（`exec.go:156-158`）。
- 解锁**不能**挂在 `Confirm.Timeout` 上，否则等于从后门恢复"超时即退"，而超时不等于未签名。**结论：解锁必须是独立的 action。**

**C7 —— 解锁金额与接收方**

- 解锁量必须**恰好等于锁定时登记的金额**，取台账记录的 `rec.Amount`（`operation.go:118-130`），不能从锁定地址余额反推（锁定地址服务多笔提现，余额是聚合量）。
- `confirmWithdrawSettlement` 已经是这个口径（`exec.go:244-251` 逐项比对 kind / symbol / amount），解锁照抄同一份判据即可，**复用 `checkWithdrawOperationLedger`（`operation.go:175-221`）是自然选择**。
- 接收方建议取 `rec.Owner`（= burn 时的 `tx.From()`，`operation.go:127`），**不接受调用方指定地址** —— 否则放弃证书的语义就从"退回"变成"授权转账"。

**C8 —— 锁定地址的额度守恒**

- 锁定地址是一个共享账户（`account.go:12-14` 是确定性地址，不带用户维度）。所以「这笔提现的额度」与「锁定地址的总余额」是两个量，任何解锁逻辑都必须用前者。这与 C7 是同一条，单列因为它是这个模型最容易写错的地方。

---

## 5. 失败分类表

三栏：**先验拒绝**（提交时就该拒，根本不该锁定）／**可放弃**（后验、但可判定为"未达成签名"）／**只能人工**。

| 序 | 失败 | 可判定性 | 当前行为（file:line） | 设计行为 | 判据 |
|---|---|---|---|---|---|
| 1 | BTC 金额 < 546 sat | 先验 | 已拒（`checktx.go:369`） | 不变 | `minBtcWithdrawAmount`（`checktx.go:119`） |
| 2 | RGB20 金额 < 1 最小单位 | 先验 | 已拒（`checktx.go:343`） | 不变 | `minRgb20WithdrawAmount`（`checktx.go:121`） |
| 3 | 付款地址（BTC）无法解码 | 先验 | 已拒（`checktx.go:374-378`） | 不变 | `decodeBtcAddressScript` |
| 4 | RGB20 invoice 为空 | 先验 | 已拒（`checktx.go:347-350`） | 不变 | — |
| 5 | **RGB20 invoice 语法/网络非法** | 先验（理论上） | **链上不判**（只查非空）。桥侧 `BuildWithdrawal` 失败后经 `classifyWithdrawSidecarError`（`rgb20/withdraw.go:178-200`）归 `permanent` → 最终 `withdrawStatusUnrecoverable`（`bitcoin.go:623-630`） | 提交时就拒，**不该锁定** | **链上没有解析能力**（解析器只在 Rust 侧车：`rgb-sidecar/src/invoice.rs:57`）→ 见 §7-Q4 |
| 6 | **RGB20 合约身份不符（asset_id ≠ 配置）** | 先验（理论上） | 桥侧 `asset-contract-mismatch`（`rgb20/withdraw.go:188`，判定依据 `classifyWithdrawSidecarError`）→ 不可恢复 | 提交时就拒 | 链上 `CrossChainInfo` **只有 pubkey、没有 asset_id** ⇒ 需要新增字段，见 §7-Q4 |
| 7 | feeRate 越界 | 先验 | 已拒（BTC `checktx.go:379`；RGB20 `checktx.go:351`） | 不变 | `maxBtcFeeRate = 1000`（`checktx.go:118`） |
| 8 | 余额不足 | 先验 | 已拒（BTC `checktx.go:423`；RGB20 `checktx.go:361`） | 不变 | — |
| 9 | 提现目标 = 自己的充值脚本 | 先验 | 已拒（`checktx.go:411-416`，E15-a） | 不变 | `rtypes.IsDepositPkScript` |
| 10 | 侧车永久错误：资产未发行 / 合约不符 / 账本重建后 asset_id 变化 | 后验，**可判** | 归 `UnrecoverableWithdrawError`（`rgb20/withdraw.go:105-133`，标记来源 `:147-170`）→ 停重试、留链上 pending（`bitcoin.go:617-633`） | **可放弃** | `IsUnrecoverableWithdraw`（`rgb20/withdraw.go:127-133`）+ 签名未达成 |
| 11 | sticky seal 不一致（E9） | 后验，**可判** | 归 `sticky-seal-mismatch` → 不可恢复（`rgb20/withdraw.go:172-176`、`:803-822`） | **可放弃**（但这是防双付护栏，放弃前必须确认该 seal 集合确实没被签过） | 同上 |
| 12 | 组签名凑不齐（< 3 个节点在线 / 候选不足） | 后验，**可判** | 可重试、无限等（`tss.go:624-631` 每 3s 一轮；`selectSignerCombination` 凑不出返回 nil，`tss.go:668-671`） | **可放弃**（签名未达成） | 门限判据 |
| 13 | 组签名已达成，但 Finalize / 提取失败 | 后验 | 可重试（`rgb20/withdraw.go:356-359`） | **不可放弃**（签名已达成） | 门限判据 |
| 14 | 广播失败（网络 / 被拒） | 后验 | 可重试；若节点已知该 txid 则算成功（`rgb20withdraw.go:133-141`，`rgb20withdraw.go:174-185`） | 重播 / 替换；都无效才人工 | 桥侧 |
| 15 | 广播成功但长时间不上链 | 后验 | 可重试 | 重播（RBF/替换费率不在本模型范围） | 桥侧 |
| 16 | BTC 确认数不足 / 确认延迟 | 后验 | 可重试，`ErrInsufficientBtcConfirmations`（`validate_proof.go:385-415`） | 只能等；**不可放弃** | 门限 + 桥侧广播状态 |
| 17 | 桥侧数据丢失（`neutrino.db` 被清） | 后验 | sticky 为空 + state 非空 ⇒ 停下（`rgb20/withdraw.go:282-287`）；BTC 侧同样跳过（`bitcoin.go:705-708`） | **只能人工** | 桥侧 |
| 18 | 桥整体失联 / 全部节点下线 | 后验 | 卡住 | **只能人工**（或由 Q1 的授权形态决定） | — |

**分界线**：第 1–9 项是**先验可判**的 —— 它们全部依赖"提交时就能拿到的信息"。链上覆盖第 1–4、7–9 项；
**第 5、6 项是缺口**（见 §7-Q4）。第 10–12 项走解锁路径；第 16–18 项明确不自动退款。

### 5.1 Payout mismatch 与 Unlock/Abandon 的关系

`WithdrawPayoutMismatchError`（发票金额 ≠ 链上 pending − 配置手续费）发生在**链上锁定之后、签名之前**。
它**不**被归为不可恢复错误（`IsUnrecoverableWithdraw` 返回 false）：原因取决于桥侧可改的手续费配置，
桥按调度重试重新构建 PSBT（不签名、不广播），运维改对配置后同一笔 burn 可正常结算。为了不让一次
配置错误持续背书错误金额，本节点的 `withdrawBreaker` 在累计 N 笔不同 burn 因 mismatch 被拒后会暂停
新提现签名（需排查后重启恢复）。

被 mismatch 卡住的 burn 若要释放锁定额度，走以下路径：
1. **手工放弃**：白名单运营者提交 `AbandonWithdraw` 提案 → 各节点 `evaluateAbandonProposal` 核对
   （白名单、burn 台账 owner、非终态、无付款签名）→ `abandonWorker` 发起 TSS 组签 `UnlockAsset` →
   提交 `Exec_Unlock`，锁定额度按台账 `rec.Amount` 退回 `rec.Owner`（不受 mismatch 金额影响）。
2. **自动解锁**：仅当失败被明确判为 permanent（如侧车 `asset-contract-mismatch`）且无付款签名时，
   `handleUnrecoverableRgb20Withdraw` 自动请求 unlock；mismatch 不在此列。

Unlock 成功后链上终态键为 `released`（`Query_GetWithdrawFinalState` 可查），`burned` 不变，
后续 Confirm 被 `ErrWithdrawAlreadyConfirmed` 拒。

### 5.2 多节点 breaker 协调与重启恢复

`withdrawBreaker` 是**节点本地**状态（内存，不写链、不跨节点共享）：每个节点独立累计自己拒绝的
不同 burn 哈希，达到阈值（默认 3，可配 `safety.maxPayoutMismatchBurns`，负值禁用）后只停**本节点**
的新提现签名。多节点场景下，先遇到 mismatch 的节点可能先熔断，其余节点仍在签名并可能因同一配置
继续失败各自熔断；无需跨节点协调——所有节点应读同一份链上治理手续费配置，修复配置后逐个重启即可
恢复。重启会清空内存计数并重新放开签名（这是有意的：熔断的用途是提示运维排查，而不是持久封禁）。
注意：已广播提现的确认流程不受 breaker 影响。

### 5.3 桥付款不得落到用户 P2WSH 的执行点

桥自有付款（提现放款、找零、合并）若付给已发放的用户 P2WSH 充值脚本，收款用户可拿同一笔 BTC
付款当充值证明再铸一次。三层执行点：
1. **提现收款输出**：`btcWallet.buildWithdrawTx` 用 `isWatchedDepositScript` 拒绝已登记的用户充值脚本
   （`TestBuildWithdrawTx_refusesUserDepositScript`）；链上执行器另有 E15-a 拒发起人自己的充值脚本。
2. **提现找零**：`buildTransactionForPool` 的找零输出固定走 `poolScript`（TSS/主池脚本），不取自用户
   输入；`ValidateWithdrawPsbt` 只允许 TSS 输出、tapret host 与 invoice 收款输出。
3. **合并**：`ValidateConsolidatePsbt` 只允许 shared seal 脚本与主池脚本输出，其他脚本（包括用户
   P2WSH 充值脚本）一律拒绝；输入侧也排除 BTC 充值脚本。

---

## 6. E2E 用例

前置说明：锁定地址由 `crossChainLockAddress`（`ExecAddress(RgbxX + "-crosschain-lock")`）确定性派生。查询入口是 `Query_GetCrossChainLockAddress`（按 symbol 返回该地址）；用例 1/2/4/5 需要它的余额断言，可用该 query 取地址后再查余额。

| 序 | 用例 | 断言 |
|---|---|---|
| 1 | `scenario_unlock_after_rejection` | 构造一笔必然被侧车永久拒的提现（例如 invoice 的 asset_id 与配置不符）→ **断言**：a) 锁定发生（用户余额 −amount，锁定地址 +amount）；b) 桥归为不可恢复（`withdrawStatusUnrecoverable` 落盘）；c) 完成放弃签名并提交 `Unlock` 后，**用户余额回到提现前**、**锁定地址余额归零**；d) `Query_GetOperation.settled == false` 且终态 = released；e) `Query_GetOperationSupply` 的 `burned` **不变**（从未销毁）；f) `minted − burned` 回到提现前的值 |
| 2 | `scenario_withdraw_settle_then_burn` | 正常提现走完 → **断言**：a) 锁定地址余额归零；b) 终态 = settled；c) `burned += amount`；d) 用户余额 −amount |
| 3 | `scenario_duplicate_unlock_rejected` | 同一 burn 连提两次 `Unlock` → **断言**：第一笔成功；第二笔**交易失败**（预期错误码 `ErrWithdrawAlreadyReleased`），且**用户余额只恢复一次**、锁定地址余额为 0 |
| 4 | `scenario_unlock_after_settle_rejected` | 对**已结算**的 burn 提交 `Unlock` → **断言**：被拒（预期 `ErrWithdrawAlreadyConfirmed`），用户余额与锁定地址余额**都不变** |
| 5 | `scenario_settle_after_release_rejected` | 对**已解锁**的 burn 提交 `Confirm` → **断言**：被拒，锁定地址余额保持 0，`burned` **不增加**（关键：不能出现"已解锁的额度又被销毁一次"） |
| 6 | `scenario_unlock_signature_invalid` | 提交 `UnlockAsset` 但 `thresholdSig` 伪造/为空/被改过金额 → **断言**：被拒（`ErrInvalidThresholdSig` 家族），状态不变 |
| 7 | `scenario_broadcast_failure_then_retry` | 让一次广播失败（btcd 不可达或注入一个已知 txid）→ **断言**：a) 桥保持 `broadcasted` 前的重试状态；b) 恢复后重播成功；c) 最终正常确认销毁；d) **期间从未产生解锁**（这是"广播失败走重播"这条的正例） |

---

## 7. 设计约束

> **触发范围**：解锁只覆盖「**后验必然失败**」。瞬时的网络 / 时序失败（侧车暂不可用、签名轮次中断、广播失败、确认慢）一律无限重试，不进入解锁流程。触发信号是**可判定的**：侧车明确判为 permanent（`classifyWithdrawSidecarError` → `withdrawStatusUnrecoverable`）且该 pending **尚未产生任何签名**。不按时间判——「超时」分不清「永远成不了」和「确认慢」。

**Q1 —— 解锁的授权者**：链上验门限组签名（`unlockSig`），**不用单个静态提交地址授权**——那会把风险从「协议防作恶」降成「运维不出错」。

- 签名内容必须绑定用途与参数：`用途标签 || pending tx hash || 金额 || 收款人`，否则与充值签名可互相挪用（域分隔）。
- 不需要把签名送到用户手里的渠道：链上验的是组签名，提交者是谁无关紧要；桥自行收集后提交即可。
- CGGMP 产出的就是标准 ECDSA 签名，与充值签名同一套密码学（DER → `verifyThresholdSig`）。

**Q2 —— "已达成签名"的判定**：链上只验 `unlockSig`。「已产生付款签名则不可解锁」由签名节点拒签保证（§3.5）。

- 残余风险要求门限组**整体**作恶；该组本身已能签充值（即凭空铸币），解锁只能把已锁余额退回原记录里的 owner。**组被攻破时能做的事严格多于解锁**，信任边界没有扩大。

**Q3 —— 终态键**：一把终态键 `settled | released`，写一次。链未上线，不做兼容迁移。

**Q4 —— invoice 语义校验不进共识**：链上维持弱校验（非空 / 前缀 / 长度上界）。

- 发票写错锁住的是提交者自己的资金，不构成对他人的攻击面。让共识层长期维护一份跟随第三方协议格式演进的解析器，格式一变就要硬分叉。
- 发生率靠链外预检压低（前端 / 工具侧），漏网的走 `unlockSig` 兜底。
- `CrossChainInfo.asset_id` 属于充值侧的资产身份校验，是安全项，单独做。

**Q5 —— 锁定期间的产品语义**：不设时限、不设自动处置。长期无人认领只能人工 / 治理处理。

### 7.1 实现约定

- 新 action 命名 `UnlockAsset` / `NameUnlockAssetAction = "Unlock"`；错误码沿用 `ErrInvalidThresholdSig`（`threshold.go:17`）+ 新增 `ErrWithdrawAlreadyReleased`。
- 解锁金额取台账记录的 `rec.Amount`，接收方取 `rec.Owner`（= burn 的 `tx.From()`），**不接受调用方指定地址**（见 §4.2-C7）。
- **解锁不改 `burned`**（从未销毁），不改 `minted`，不改台账记录本身（不可变原则，`operation.go:16-20`）；只新增终态键。
- `OperationRecord.Settled`（`query.go:228-234` 补算）保持"已结算放款"的既有 bool 语义，released 用**新增字段/新查询**表达，不复用 `Settled`。
- 「放弃证书」的消息原像口径与充值同形但做 domain separation：充值用 `DepositSignDigest`（`"rgbx/deposit/v1" || 0x00 || Encode(DepositAsset{thresholdSig:nil})`），放弃用 `UnlockSignDigest`（`"rgbx/unlock/v1" || 0x00 || Encode(UnlockAsset{unlockSig:nil})`），提现确认用 `WithdrawConfirmSignDigest`（`"rgbx/withdraw/v1" || 0x00 ||` 三个长度前缀字段：burn tx hash / btc txid / consignmentHash），三类签名不可互换；复用 btcec 验签路径，禁用 chain33 `VerifyBytes`（双重哈希陷阱）。
