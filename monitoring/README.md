# RGBX 桥监控（monitoring/）

> 用途：给 Bitcoin ↔ Chain33 的 RGB 桥提供**可选**的监控旁路：指标采集、告警、资金看板与三方对账。
> 本目录是纯旁路：**不启动监控栈时，桥照常运行**，所有资金路径不依赖这里的任何组件。

---

## 1. 组成

| 组件 | 作用 | 是否必需 |
|---|---|---|
| Prometheus | 抓取网关 `/metrics` 与 Pushgateway，执行告警规则 | 启用监控栈时必需 |
| Alertmanager | 告警路由（默认只记录，不对外发） | 启用监控栈时必需 |
| Pushgateway | 接收短生命周期对账任务的推送结果 | 跑对账任务时必需（只绑回环） |
| Grafana | 资金/健康看板，**仅 HTTPS + 登录** | 启用监控栈时必需 |
| Loki | 日志聚合 | 可选，默认关闭（compose profile `loki`） |

对账命令在 `plugin/dapp/rgbx/cmd/reconcile/`，不依赖本目录即可单独运行（stdout + 退出码）。

---

## 2. 目录结构

```
monitoring/
├── docker-compose.yml                 # Prometheus / Alertmanager / Pushgateway / Grafana（+ 可选 Loki）
├── .env.example                       # Grafana 管理员密码、绑定地址、端口
├── scripts/gen-cert.sh                # 生成 Grafana 自签 HTTPS 证书
├── prometheus/
│   ├── prometheus.yml                 # 抓取目标：网关 /metrics、Pushgateway
│   └── rules/rgbx.rules.yml           # 全部告警规则
├── alertmanager/alertmanager.yml      # 告警路由（默认 receiver 不外发）
├── grafana/
│   ├── provisioning/                  # 数据源与看板自动加载
│   ├── dashboards/rgbx-funds.json     # 资金、健康、扫集与治理只读（Ops）
│   ├── dashboards/rgbx-finance.json   # 财务派生（Finance）
│   └── certs/                         # server.crt / server.key（不提交）
└── runbooks/                          # 每条告警一份处置手册
```

---

## 3. 快速启用

```bash
cd monitoring
cp .env.example .env            # 修改 GRAFANA_ADMIN_PASSWORD
./scripts/gen-cert.sh           # 生成 grafana/certs/server.{crt,key}
# 编辑 prometheus/prometheus.yml，把网关抓取目标改成实际地址
docker compose up -d
```

访问 `https://<host>:3000`（默认只绑 `127.0.0.1`；远程访问需在 `.env` 设 `GRAFANA_BIND=0.0.0.0` 并配防火墙/反向代理），用 `.env` 里的管理员账号登录。

关闭：

```bash
docker compose down          # 停止并保留卷
docker compose down -v       # 连数据卷一起清空（谨慎）
```

启用可选 Loki：

```bash
docker compose --profile loki up -d
# 然后取消 grafana/provisioning/datasources/datasources.yml 里 Loki 段的注释并重启 grafana
```

---

## 4. 必需端点与凭据

Prometheus 只抓取网关的 `/metrics`（桥把运行时快照推到网关，网关聚合后以 Prometheus 文本暴露）。

| 端点 | 用途 | 配置位置 |
|---|---|---|
| 网关 `GET /metrics` | 桥/网关指标（无鉴权，需只监听回环或内网） | `prometheus/prometheus.yml` 的 `rgb-consignment-gateway.targets` |
| 网关 `GET /bridge/events` | 对账任务读取事件（提现/充值时间线） | 对账命令 `-gateway-url` + `-gateway-token` |
| chain33 JSON-RPC | 读 `GetOperationSupply` / `GetCrossChainInfo` / `GetAsset` | 对账命令 `-chain33-rpc` |
| 侧车 gRPC | 读 `GetBalance` / `ListSeals` | 对账命令 `-sidecar-grpc` |
| Bitcoin JSON-RPC | 读主池 UTXO（float） | 对账命令 `-btc-rpc`（可选） |
| Pushgateway | 接收对账结果 | 对账命令 `-metrics-push`，默认 `http://127.0.0.1:9091` |

凭据只放 `.env` 或部署环境变量（如 `RGBX_GATEWAY_TOKEN`、`RGBX_BTC_RPC_PASS`），**不进仓库、不进告警内容**。

---

## 5. 三方对账任务

对账比较三个视图：

1. **链上用户负债**：rgbx 执行器 `operationSupply`，`minted - burned` 即桥仍欠用户的封装资产。
2. **侧车账本**：`GetBalance`（settled/pending）与 `ListSeals`（minted / pending-mint / consumed）。
3. **链上资产/UTXO**：BTC 主池 UTXO（float）与侧车 seal 承载的 BTC dust。

比较项（`rgbx_reconcile_diff_count{check=...}`）。链上是**负债**，侧车与主池是**桥持有的资产**，所以负债类比较是**覆盖**关系（backing ≥ liability，`relation=lte`），持有多于负债属于正常浮存（桥自发的发行量、找零 seal、运营资金），不算差异；只有同一本账的两侧才要求严格相等（`relation=eq`）：

| check | 关系 | 含义 |
|---|---|---|
| `chain_supply_vs_sidecar` | 覆盖 | 链上未结负债（扣除在途提现）≤ 侧车 settled + pending |
| `sidecar_vs_seals` | 等式 | 侧车账本余额 = seal 合计（同一本账，必须严格一致） |
| `chain_supply_vs_minted_seals` | 覆盖 | 链上未结负债 ≤ minted seal 合计 |
| `asset_total_vs_minted` | 等式 | 资产登记总量 = 操作台账 minted |
| `chain_supply_vs_btc_float` | 覆盖 | BTC 类：链上未结负债 ≤ 主池 sats（seal 上的 dust 不能付款，不计入） |

在途提现由网关事件账本（`withdraw.locked` 无终态）从负债侧扣除——提现的 BTC payout 已离开主池、RGB seal 已被消费，但链上销毁要等确认后才落账；读不到事件时用 `-tolerance` 吸收。所有金额都用资产的**最小单位**（BTC 类为 sats）；链上记录的精度会随报告输出（`precision`，用于换算展示，不改变比较单位）。

### 构建与运行

```bash
# 从仓库根目录构建（输出到 monitoring/bin，已加入 .gitignore）
mkdir -p monitoring/bin
go build -o monitoring/bin/rgbx-reconcile ./plugin/dapp/rgbx/cmd/reconcile/

# 不带任何监控栈，只打印与退出码
./monitoring/bin/rgbx-reconcile -asset RGB20_USDT -asset BTC \
  -chain33-rpc http://127.0.0.1:8801 \
  -sidecar-grpc 127.0.0.1:50051 \
  -gateway-url http://127.0.0.1:8099 -gateway-token "$RGBX_GATEWAY_TOKEN"

# 推送指标 + 写 JSON 日报
./monitoring/bin/rgbx-reconcile -asset RGB20_USDT ... \
  -metrics-push http://127.0.0.1:9091 \
  -report /var/lib/rgbx/reconcile-$(date +%F).json
```

退出码：`0` 全部在容差内，`1` 存在差异，`2` 某个数据源失败。

建议用 cron / systemd timer **每日跑一次**（告警 `RgbxReconcileStale` 监控 26 小时未运行）。日报就是每次运行写出的 JSON 文件；`-json` 可直接把同一份报告打到 stdout。

财务派生指标和治理只读指标由**同一个对账任务**在推送时一并导出。`rgbx_finance_*` 全部是派生值，HELP 文本以 `Derived` 标注；输入不可用时指标省略或标为不可用，不会填 0。提现/锚定矿工费推导需要 BTC RPC 与 `txindex`，最多推导 `-finance-max-txs` 笔（默认 50；0 关闭推导）。治理只读查询失败不会改变退出码，只影响对应指标是否出现。

```bash
# 带财务派生 + 治理只读指标（需要 BTC RPC；txindex 用于推导矿工费）
./monitoring/bin/rgbx-reconcile -asset BTC -asset RGB20_USDT \
  -chain33-rpc http://127.0.0.1:8801 \
  -sidecar-grpc 127.0.0.1:50051 \
  -gateway-url http://127.0.0.1:8099 -gateway-token "$RGBX_GATEWAY_TOKEN" \
  -btc-rpc http://127.0.0.1:18443 -btc-user "$RGBX_BTC_RPC_USER" -btc-pass "$RGBX_BTC_RPC_PASS" \
  -btc-insecure \
  -finance-max-txs 50 \
  -metrics-push http://127.0.0.1:9091
```

### 关键指标

| 指标 | 来源 | 含义 |
|---|---|---|
| `rgbx_bridge_float_sats` | 对账任务 | BTC 主池余额（sats） |
| `rgbx_reconcile_chain_outstanding{asset}` | 对账任务 | 链上未结封装负债 |
| `rgbx_reconcile_sidecar_settled/pending{asset}` | 对账任务 | 侧车账本 |
| `rgbx_reconcile_seal_amount{asset,status}` | 对账任务 | seal 分布 |
| `rgbx_pending_mint_age_seconds{asset}` | 对账任务 | 最久未铸造的已结算充值 |
| `rgbx_pending_withdrawal_age_seconds{asset}` | 对账任务 | 最久未结算提现 |
| `rgbx_reconcile_max_withdrawal_units{asset}` | 对账任务 | 单笔最大提现 |
| `rgbx_withdraw_sign_latency_seconds{quantile}` | 对账任务 | `withdraw.locked → broadcast` 延迟（近似 TSS 签名+构建） |
| `rgbx_reconcile_diff_count{asset,check}` | 对账任务 | 该比较项是否超差（1/0） |
| `rgbx_finance_ledger_available` / `rgbx_finance_ledger_events` | 对账任务（派生） | 本次是否读到网关事件账本，以及聚合的事件数（受 `-max-events` 与网关保留期限制） |
| `rgbx_finance_fee_revenue_min_units{asset}` | 对账任务（派生） | 已结算（`withdraw.settled`）提现的手续费收入；退款（`withdraw.unlocked`）不计入；单位为资产最小单位 |
| `rgbx_finance_settled_withdrawals{asset}` | 对账任务（派生） | 已结算提现笔数 |
| `rgbx_finance_sweep_count` / `_cost_sats` / `_input_sats` | 对账任务（派生） | `sweep.completed` 事件的笔数、矿工费与输入金额；扫集成本为全桥共享 |
| `rgbx_finance_withdraw_miner_fee_sats{kind}` | 对账任务（派生） | 从 `withdraw.broadcast` 的 BTC 交易按（输入 − 输出）推导的矿工费，按支付资产类别 `btc` / `rgb` 拆分 |
| `rgbx_finance_withdraw_miner_fee_enabled` / `_derived` / `_failed` / `_truncated` | 对账任务（派生） | 推导是否启用、成功/失败笔数，以及是否达到 `-finance-max-txs` 上限 |
| `rgbx_finance_costs_sats{asset}` | 对账任务（派生） | BTC 类资产的 sats 计价成本（全桥扫集成本 + 推导的提现/锚定矿工费）；推导不可用时省略 |
| `rgbx_finance_coverage_ratio{asset}` | 对账任务（派生） | BTC 类资产覆盖率 = 已结算手续费收入 ÷ sats 成本；仅成本 > 0 且推导可用时给出 |
| `rgbx_finance_pending_btc_payout_sats` | 对账任务（派生） | 锁定且无终态的 BTC 类提现预期支付额合计 |
| `rgbx_finance_fee_reserve_estimate_sats` | 对账任务（派生） | BTC 主池 sats − 待付 BTC 提现；派生估算，不是会计余额 |
| `rgbx_governance_effective_config{scope,field}` | 对账任务 | 链上有效桥配置（effective config）的数值/布尔字段；`scope=""` 为全局 |
| `rgbx_governance_effective_config_available{scope}` | 对账任务 | 该范围的有效配置查询是否成功 |
| `rgbx_governance_crosschain{asset,field}` / `_available` | 对账任务 | 跨链记录（cross-chain）的 `asset_kind`（0=BTC，1=RGB20）与 `precision`，以及查询是否成功 |
| `rgbx_governance_crosschain_info{asset,asset_symbol,wrapped_symbol,tss_address}` | 对账任务 | 跨链记录只读 info 指标（值为 1，符号/TSS 地址在标签里） |
| `rgbx_bridge_up` / `rgbx_bridge_sidecar_reachable` | 网关 | 桥/侧车可达 |
| `rgbx_bridge_btc_header_tip` | 网关 | BTC 头链进度（deposit scanner 代理） |
| `rgbx_bridge_outbox_pending` | 网关 | 桥事件发件箱积压 |
| `rgbx_bridge_events_total{type}` | 网关 | 事件计数（含 `deposit.rejected`） |
| `rgb_gateway_consignment_queue_pending` / `_nacked` | 网关 | 网关 consignment 队列与 NACK |
| `rgb_gateway_uptime_seconds` / `_data_dir_writable` | 网关 | 网关健康 |

---

## 6. 告警与 runbook

规则全部在 `prometheus/rules/rgbx.rules.yml`，每条告警的 `runbook` 标签指向 `runbooks/` 下对应文件：

| 告警 | 级别 | runbook |
|---|---|---|
| `RgbxBridgeFloatLow` | critical | `runbooks/RgbxBridgeFloatLow.md` |
| `RgbxBridgeFloatMissing` | warning | `runbooks/RgbxBridgeFloatLow.md` |
| `RgbxReconcileMismatch` | critical | `runbooks/RgbxReconcileMismatch.md` |
| `RgbxReconcileFailed` | critical | `runbooks/RgbxReconcileStale.md` |
| `RgbxReconcileStale` | warning | `runbooks/RgbxReconcileStale.md` |
| `RgbxPendingMintTimeout` | warning | `runbooks/RgbxPendingMintTimeout.md` |
| `RgbxDepositScannerStalled` | warning | `runbooks/RgbxDepositScannerStalled.md` |
| `RgbxWithdrawalPendingTimeout` | critical | `runbooks/RgbxWithdrawalPendingTimeout.md` |
| `RgbxWithdrawalLatencyHigh` | warning | `runbooks/RgbxWithdrawalLatencyHigh.md` |
| `RgbxSidecarDown` | critical | `runbooks/RgbxSidecarDown.md` |
| `RgbxBridgeSnapshotStale` | warning | `runbooks/RgbxBridgeSnapshotStale.md` |
| `RgbxGatewayDown` | critical | `runbooks/RgbxGatewayDown.md` |
| `RgbxGatewayQueueBacklog` | warning | `runbooks/RgbxGatewayQueueBacklog.md` |
| `RgbxBridgeOutboxBacklog` | warning | `runbooks/RgbxBridgeOutboxBacklog.md` |
| `RgbxGatewayNackAnomaly` | warning | `runbooks/RgbxGatewayNackAnomaly.md` |

Alertmanager 默认 receiver **不外发**；上线前在 `alertmanager/alertmanager.yml` 配置 webhook / 邮件 / IM。

---

## 7. 看板与演示页映射

只读视图由 Grafana 提供，交互动作留在演示页：

| 视图 | Grafana | 内容 |
|---|---|---|
| 运维（只读） | `rgbx-funds`（uid `rgbx-funds`） | 组件高度（chain33 / BTC 头链）、桥/侧车/网关健康、快照、熔断、扫集（sweep）事件、网关队列/NACK、发件箱（outbox）、对账新鲜度/差异（diff）、待结算提现/待铸（pending mint）时长 |
| 财务（只读、派生） | `rgbx-finance`（uid `rgbx-finance`） | 收入、成本、覆盖率（coverage）、资金池（treasury）、事件账本 |
| 治理（只读部分） | `rgbx-funds` 的“治理（只读）”行 | 有效配置（effective config）数值/布尔字段、待激活高度、跨链精度/资产类型、TSS 地址与符号 |
| User、Developer，以及 Governance 的 apply/approve | 仍只在演示中 | 交互动作、原始逐范围配置记录、长字符串字段、封存脚本推导 |

两个看板 JSON 放在 `grafana/dashboards/`，provisioning 每 30 秒扫描一次（`updateIntervalSeconds: 30`），新增或修改后**不需要重启 Grafana**；两个文件都归入 `RGBX` 文件夹。

两个看板顶部都有 `asset` 变量（显示为“资产”）按资产过滤；变量取值来自 `rgbx_reconcile_chain_outstanding`，即使财务指标尚未推送也能选。

`rgbx-funds` 的行：

- **资金与偿付能力**：桥 BTC 资金池、对账差异数、距上次对账时间、单笔最大提现、链上未结负债 vs 侧车已结算、封存（seal）状态分布、对账差异（按检查项）、待结算提现/待铸时长。
- **桥与网关健康**：桥在线、侧车可达、快照年龄、网关运行时长、提现熔断、网关队列/NACK/发件箱、提现签名延迟、组件高度、扫集事件计数。
- **治理（只读）**：暂停充值/提现、数值限制启用、待激活高度、有效配置数值字段、跨链精度/资产类型。

`rgbx-finance` 的行：

- **收入**：手续费收入合计、已结算提现数、各资产手续费收入。
- **成本**：扫集手续费/输入金额、提现/锚定矿工费、推导截断、成本构成。
- **覆盖率**：BTC 类覆盖率、推导成功/失败笔数、各资产覆盖率、收入与成本对照、覆盖率说明。
- **资金池（treasury）**：费率储备估算、待付 BTC 提现、封存 BTC 粉尘（dust）、资金池构成、侧车账本余额。
- **事件账本（ledger）**：账本可用性、聚合事件数、已结算提现数（按资产）、账本窗口说明。

主池与封存分布的主面板只放在 `rgbx-funds`；`rgbx-finance` 只放派生的资金池对照和不重复的余额面板，并通过看板链接互相引用，避免重复面板。所有指标名和 Prometheus HELP 文本保持英文（指标名是 API）；看板标题、行/面板标题、描述与图例为中文。

---

## 8. 看板导读

| 看板 | uid | 受众 | 回答的问题 |
|---|---|---|---|
| 资金与运维 | `rgbx-funds` | 运维值班、治理审核（只读） | 桥是否安全：负债是否被覆盖、桥/侧车/网关是否健康、治理开关是否正常 |
| 财务 | `rgbx-finance` | 财务（只读） | 手续费收入能否覆盖成本、资金池是否够付待付提现 |

两个看板都按顶部“资产”变量过滤。`rgbx-funds` 同时承载治理只读行；`rgbx-finance` 只放财务派生视图。只读视图以 Grafana 为准，交互动作留在演示页。

**原始值与派生值**：`rgbx-funds` 的资金池、健康与网关面板来自 Prometheus 抓取网关 `/metrics`，是原始指标；对账差异、封存分布、待铸/待结算时长来自周期对账任务推送，是快照或派生值。`rgbx-finance` 的全部数值（收入、成本、覆盖率、储备估算）都是派生估算，**不是会计余额**；输入不可用时指标省略而不是填 0。

**刷新模型**：

- 网关指标：Prometheus 按抓取间隔拉取，接近实时。
- 对账、财务与治理只读指标：由 `rgbx-reconcile` 任务推送到 Pushgateway，**任务不运行就不更新**（通常由 cron / systemd timer 每日一次）。不要用这些面板判断“刚刚发生”的事。

**面板显示“无数据”时**：先确认 `rgbx-reconcile` 最近一次运行成功并已推送，再看 Pushgateway 是否有数据；网关类面板无数据则查 Prometheus 抓取目标（网关 `/metrics`）是否在线。告警与 runbook 见第 6 节。

受众到文件夹/角色的完整对应见下一节「权限模型」；当前所有看板仍在同一个 `RGBX` 文件夹。

---

## 9. 权限模型

- **粒度**：Grafana OSS 的权限在组织（org）、文件夹、看板上，配合团队（team）与 Viewer/Editor/Admin 角色；**没有面板级权限**。需要单独限制的面板只能拆成独立看板并放进受限文件夹。
- **分文件夹**：按 `Ops`、`Finance`、`Governance`、`Shared` 划分；只读受众给 Viewer 角色，Editor/Admin 只给维护者。当前 provisioning 把所有看板放在一个 `RGBX` 文件夹（`grafana/provisioning/dashboards/dashboards.yml`）。
- **数据源权限**：按角色限制能查询哪些数据源是 **Grafana Enterprise** 功能；Grafana OSS 没有。OSS 中能查看看板的人可以执行看板里的查询。
- **OSS 的隔离替代**：独立 Grafana 组织（org）或独立实例。组织之间共享实例与部分配置，隔离弱于独立实例；需要强隔离时用独立实例。
- **按受众拆分**：permission 不落到面板上；把 `rgbx-finance` 与 `rgbx-funds` 的治理行按受众拆成独立看板，再用文件夹权限/团队控制可见性。

---

## 10. 已知边界

- **TSS participation 不在指标里**：桥的快照没有逐签名者字段，看板用 `withdraw.locked → withdraw.broadcast` 延迟近似“签名+构建”耗时；某个签名者掉线会体现为延迟升高，但无法指出是谁。
- **deposit scanner watermark 不在指标里**：用 `rgbx_bridge_btc_header_tip` 是否前进作为代理；头链停滞时 scanner 同样无法前进。若后续在桥快照里加入真实 watermark，可直接替换该告警表达式。
- **事件账本保留期有限**：`rgbx_pending_*`、最大提现与全部 `rgbx_finance_*` 只统计网关保留期内、且不超过 `-max-events` 的事件；跨保留期的旧 pending 需要靠链上/侧车状态判断。
- **财务成本是派生值**：提现/锚定矿工费从 BTC 交易推导（输入 − 输出），需要 `txindex`，最多推导 `-finance-max-txs` 笔；扫集成本为全桥共享。推导不可用时 `rgbx_finance_costs_sats` 与 `rgbx_finance_coverage_ratio` 不出现，而不是填 0。
- **治理只读不是全量**：原始逐范围配置记录与封存脚本推导仍保留在演示中；TSS 地址与资产符号以 info 指标标签暴露在“跨链 TSS 地址与符号（只读）”面板。治理的 apply/approve 是交互动作，不在看板内。
- **并行链高度未导出**：演示通过 `docker exec` 读取，Prometheus 没有对应指标；Ops 看板只提供 chain33 与 BTC 头链高度。
- **对账不是实时风控**：它按日运行，差异告警有最长一天延迟；需要实时拦截时应在提现路径上做，而不是依赖监控。

---

## 11. 安全边界

- Grafana 仅 HTTPS + 登录，匿名注册关闭；证书由 `scripts/gen-cert.sh` 生成或换成正式证书。
- Prometheus / Alertmanager 不发布宿主机端口，只在 compose 内网互通。
- Pushgateway 只绑 `127.0.0.1`，供本机对账任务推送。
- `.env`、`grafana/certs/*` 已在 `.gitignore` 中；不要提交任何凭据。
