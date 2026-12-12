# RGB 跨链桥文档索引

chain33 `rgbx` 跨链桥（XBTC / RGB20 USDT）的文档总入口。按**读者与场景**分组，每条注明「给谁看、
回答什么问题」。配置项以 [CONFIG.md](../../plugin/dapp/lightclient/rpc/lightclient/neutrino/CONFIG.md)
为准，接口与金额口径以 [03-前端对接.md](03-前端对接.md) 为准。

状态标记：`现行` = 与当前代码一致；`参考` = 仍有价值但非权威来源；`计划中` = 已规划、尚未实施；
`未实现` = 仅设计文档。标 `测试环境` 的是验收/联调工具，不是生产部署物。

## 入门与总览

| 文档 | 读者 | 回答的问题 | 状态 |
| --- | --- | --- | --- |
| [01-系统设计.md](01-系统设计.md) | 架构评审、安全审计、开发 | 信任模型、组件、充值/提现流程、安全机制、失败分类与测试覆盖边界 | 现行 |
| [02-运维手册.md](02-运维手册.md) | 运维、SRE | 部署拓扑、上线清单，以及运维子文档的分工与索引 | 现行 |

## 部署与运维

| 文档 | 读者 | 回答的问题 | 状态 |
| --- | --- | --- | --- |
| [02-1-部署与配置.md](02-1-部署与配置.md) | 运维、SRE | 部署顺序、上线前必须确认的生产值、网关日常运维 | 现行 |
| [02-2-备份与恢复.md](02-2-备份与恢复.md) | 运维、SRE | 备份范围、冷备与恢复命令、演练覆盖边界 | 现行 |
| [02-3-监控与告警.md](02-3-监控与告警.md) | 运维、值班 | 健康检查、日志关键字、事件账本、指标与告警接入 | 现行 |
| [02-4-应急预案.md](02-4-应急预案.md) | 值班、SRE | 按故障场景的处置表 | 现行 |
| [02-5-治理与日常操作.md](02-5-治理与日常操作.md) | 运维、治理 | 治理提案/审批、暂停、手续费、加价、放弃、急停、熔断 | 现行 |
| [CONFIG.md](../../plugin/dapp/lightclient/rpc/lightclient/neutrino/CONFIG.md) | 运维、测试 | 主链/平行链/Neutrino/侧车配置项的逐项权威说明（含 BFA EVM claim resolver） | 现行 |
| [网关 README](../../plugin/dapp/lightclient/rpc/lightclient/neutrino/cmd/rgb-consignment-gateway/README.md) | 网关运维、钱包开发 | RGB HTTP JSON-RPC 0.2、鉴权与限流、健康检查、事件账本 | 现行 |
| [rgb-tss-tool README](../../plugin/dapp/lightclient/rpc/lightclient/neutrino/cmd/rgb-tss-tool/README.md) | 运维 | 单节点 CGGMP 密钥材料的离线导出/导入，避免整库备份 | 现行 |
| [signet harness README](../../plugin/dapp/rgbx/cmd/ci/signet/README.md) | 测试、SRE | 对外部 Bitcoin 节点跑端到端：布局、端口、`run.sh` 用法、监控与治理阶段 | 现行（测试环境） |
| [regtest E2E 目录](../../plugin/dapp/rgbx/cmd/ci/) | 测试、开发 | 本地 regtest harness 的 compose 与脚本入口（目录无 README） | 现行（测试环境） |

## 监控、对账与看板

| 文档 | 读者 | 回答的问题 | 状态 |
| --- | --- | --- | --- |
| [monitoring/README.md](../../monitoring/README.md) | 运维、财务、治理审核 | 监控栈组成与快速启用、必需端点与凭据、三方对账任务、告警、看板导读（§8）、已知边界 | 现行 |
| [reconcile 命令](../../plugin/dapp/rgbx/cmd/reconcile/) | 运维、财务 | `rgbx-reconcile` 三方差值对账 job 的入口；参数、退出码与推送方式见 monitoring/README §5 | 现行 |

告警处置手册（`monitoring/runbooks/`，共 13 份，按告警级别）：

| Runbook | 级别 | 回答的问题 |
| --- | --- | --- |
| [RgbxBridgeFloatLow.md](../../monitoring/runbooks/RgbxBridgeFloatLow.md) | critical | BTC 主池浮存低于 0.05 BTC 时如何补充与核对 |
| [RgbxReconcileMismatch.md](../../monitoring/runbooks/RgbxReconcileMismatch.md) | critical | 三方对账出现差异时如何逐项定位 |
| [RgbxReconcileStale.md](../../monitoring/runbooks/RgbxReconcileStale.md) | warning | 对账任务超过 26 小时未运行时如何恢复调度 |
| [RgbxPendingMintTimeout.md](../../monitoring/runbooks/RgbxPendingMintTimeout.md) | warning | 充值已结算但链上超过 30 分钟未铸币时如何排查 |
| [RgbxDepositScannerStalled.md](../../monitoring/runbooks/RgbxDepositScannerStalled.md) | warning | BTC 头链停止前进、充值扫描停滞时如何确认与处理 |
| [RgbxWithdrawalPendingTimeout.md](../../monitoring/runbooks/RgbxWithdrawalPendingTimeout.md) | critical | 提现锁定超过 1 小时未结算/退款时如何追踪 |
| [RgbxWithdrawalLatencyHigh.md](../../monitoring/runbooks/RgbxWithdrawalLatencyHigh.md) | warning | 提现签名+广播 p95 超过 10 分钟时如何排查 |
| [RgbxSidecarDown.md](../../monitoring/runbooks/RgbxSidecarDown.md) | critical | 桥连不上 RGB 侧车时如何确认与恢复 |
| [RgbxBridgeSnapshotStale.md](../../monitoring/runbooks/RgbxBridgeSnapshotStale.md) | warning | 网关超过 5 分钟收不到桥快照时如何排查 |
| [RgbxGatewayDown.md](../../monitoring/runbooks/RgbxGatewayDown.md) | critical | 网关不可抓取或不可用时如何恢复 |
| [RgbxGatewayQueueBacklog.md](../../monitoring/runbooks/RgbxGatewayQueueBacklog.md) | warning | 网关 consignment 队列积压时如何消化 |
| [RgbxBridgeOutboxBacklog.md](../../monitoring/runbooks/RgbxBridgeOutboxBacklog.md) | warning | 桥发件箱事件投递积压时如何定位 |
| [RgbxGatewayNackAnomaly.md](../../monitoring/runbooks/RgbxGatewayNackAnomaly.md) | warning | consignment 被 NACK 或充值被拒异常升高时如何区分原因 |

## 前端 / 钱包对接

| 文档 | 读者 | 回答的问题 | 状态 |
| --- | --- | --- | --- |
| [03-前端对接.md](03-前端对接.md) | 钱包、前端开发 | 充值请求签名、invoice、提现与查询接口、金额/手续费/精度口径、联调清单 | 现行 |
| [rgb-invoice-wasm README](../../plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb-sidecar/rgb-invoice-wasm/README.md) | 钱包、前端开发 | 浏览器内本地解析/构建 RGB invoice（WASM）的导出接口与用法 | 现行 |

## 演示与联调

| 文档 | 读者 | 回答的问题 | 状态 |
| --- | --- | --- | --- |
| [demo README](../../plugin/dapp/rgbx/cmd/ci/signet/demo/README.md) | 联调、测试 | 仅测试用的角色控制台：启动、配置、调用的 API、已验证范围与已知限制 | 现行（测试环境） |
| [使用指南.md](../../plugin/dapp/rgbx/cmd/ci/signet/demo/使用指南.md) | 初次使用者 | 中文操作指南：用户/治理/开发者三个页签能做什么 | 现行（测试环境） |

演示控制台不负责启停 signet 栈，先按 [signet harness README](../../plugin/dapp/rgbx/cmd/ci/signet/README.md)
启动环境。

## 安全与迁移

| 文档 | 读者 | 回答的问题 | 状态 |
| --- | --- | --- | --- |
| [07-密码学迁移预案.md](07-密码学迁移预案.md) | 架构评审、安全审计、运维 | 后量子迁移需要完成的动作、当前缺口与触发条件 | 计划中 |
| [BACKUP_RECOVERY.md](../../plugin/dapp/lightclient/rpc/lightclient/neutrino/BACKUP_RECOVERY.md) | 安全、运维 | 备份范围、状态丢失后果、恢复路径与已知缺口（带证据标记） | 现行 |
| [WITHDRAW_LOCK_MODEL.md](../../plugin/dapp/lightclient/rpc/lightclient/neutrino/WITHDRAW_LOCK_MODEL.md) | 架构、安全 | 提现锁定/解锁模型与决策记录（含实现状态说明） | 现行 |

平台级安全分析（`docs/security/`，非桥专属，但涉及桥所依赖的 EVM/共识行为）：

| 文档 | 回答的问题 | 状态 |
| --- | --- | --- |
| [evm-account-blacklist.md](../security/evm-account-blacklist.md) | 框架层黑名单之外，为何仍需 EVM 内部检查 | 参考 |
| [evm-uint64-overflow-attack-analysis.md](../security/evm-uint64-overflow-attack-analysis.md) | EVM uint64→int64 溢出攻击的过程与修复 | 参考 |
| [paracross-nodegroup-title-takeover-analysis.md](../security/paracross-nodegroup-title-takeover-analysis.md) | Paracross 节点组「标题前缀」接管攻击 | 参考 |
| [ticket-checkblock-miner-execer-bypass-analysis.md](../security/ticket-checkblock-miner-execer-bypass-analysis.md) | CheckBlock 不校验 tx[0] 执行器导致的无票出块 | 参考 |
| [ticket-close-duplicate-ticketid-double-payout-analysis.md](../security/ticket-close-duplicate-ticketid-double-payout-analysis.md) | TicketClose 对重复 ticketId 重复付款 | 参考 |

## 规划与背景

| 文档 | 读者 | 回答的问题 | 状态 |
| --- | --- | --- | --- |
| [04-EVM资产映射.md](04-EVM资产映射.md) | 架构评审、开发 | 把跨链资产暴露为 chain33 EVM 上 ERC20 的方案、数据来源、安全边界与分期 | 未实现 |
| [05-外部依赖评估-USDT-on-Bitcoin.md](05-外部依赖评估-USDT-on-Bitcoin.md) | 产品、架构、对接 | USDT on Bitcoin 的公开信息、披露缺口与接入硬前提（主网尚未上线） | 参考 |
| [06-后续升级与规划.md](06-后续升级与规划.md) | 架构、运维、产品 | 当前不做但已规划的升级项、前置条件与触发条件 | 计划中 |
| [PERF_P2WSH.md](../../plugin/dapp/lightclient/rpc/lightclient/neutrino/PERF_P2WSH.md) | 架构、性能 | P2WSH 多地址并发充值的性能口径、实测数字与拐点判断 | 参考 |
| [RGB_USDT_ONBOARDING.md](../../plugin/dapp/lightclient/rpc/lightclient/neutrino/RGB_USDT_ONBOARDING.md) | 商务、对接 | 对接 Tether / UTEXO 的需求单：需要对方提供哪些输入 | 参考 |

## 环境要求

- **chain33 最低版本 v1.75.6**（含 CGGMP TTL 修复；本仓 `go.mod` 对 chain33 无 `replace`）。
  跨版本升级必须**整组一起做**，不要新旧版本混跑。
- BFA（`BridgedFungibleAsset`）资产的侧车需配 `RGB_SIDECAR_EVM_CLAIM_RESOLVER`（≥2 个独立的
  Arbitrum JSON-RPC），见 [CONFIG.md](../../plugin/dapp/lightclient/rpc/lightclient/neutrino/CONFIG.md) §4.4.10。
