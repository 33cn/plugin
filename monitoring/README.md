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
│   ├── dashboards/rgbx-funds.json     # 资金 & 健康看板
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

Prometheus 只抓取网关的 `/metrics`（任务 #85 已实现：桥把运行时快照推到网关，网关聚合后以 Prometheus 文本暴露）。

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
| `rgbx_bridge_up` / `rgbx_bridge_sidecar_reachable` | 网关 #85 | 桥/侧车可达 |
| `rgbx_bridge_btc_header_tip` | 网关 #85 | BTC 头链进度（deposit scanner 代理） |
| `rgbx_bridge_outbox_pending` | 网关 #85 | 桥事件发件箱积压 |
| `rgbx_bridge_events_total{type}` | 网关 #85 | 事件计数（含 `deposit.rejected`） |
| `rgb_gateway_consignment_queue_pending` / `_nacked` | 网关 #85 | 网关 consignment 队列与 NACK |
| `rgb_gateway_uptime_seconds` / `_data_dir_writable` | 网关 #85 | 网关健康 |

---

## 6. 告警与 runbook

规则全部在 `prometheus/rules/rgbx.rules.yml`，每条告警的 `runbook` 标签指向 `runbooks/` 下对应文件：

| 告警 | 级别 | runbook |
|---|---|---|
| `RgbxBridgeFloatLow` | critical | `runbooks/RgbxBridgeFloatLow.md` |
| `RgbxReconcileMismatch` | critical | `runbooks/RgbxReconcileMismatch.md` |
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

## 7. 看板

`grafana/dashboards/rgbx-funds.json`（uid `rgbx-funds`）分两组：

- **Funds & solvency**：主池 float、对账差异、对账新鲜度、单笔最大提现、链上负债 vs 侧车 settled、seal 分布、对账差异明细、提现/铸造等待时长。
- **Bridge & gateway health**：桥/侧车可达、快照新鲜度、网关 uptime、熔断状态、网关队列/NACK/发件箱、提现签名延迟。

顶部 `asset` 变量按资产过滤。

---

## 8. 已知边界

- **TSS participation 不在指标里**：桥的快照没有逐签名者字段，看板用 `withdraw.locked → withdraw.broadcast` 延迟近似“签名+构建”耗时；某个签名者掉线会体现为延迟升高，但无法指出是谁。
- **deposit scanner watermark 不在指标里**：用 `rgbx_bridge_btc_header_tip` 是否前进作为代理；头链停滞时 scanner 同样无法前进。若后续在桥快照里加入真实 watermark，可直接替换该告警表达式。
- **事件账本保留期有限**：`rgbx_pending_*` 与最大提现只统计网关保留期内的事件；跨保留期的旧 pending 需要靠链上/侧车状态判断。
- **对账不是实时风控**：它按日运行，差异告警有最长一天延迟；需要实时拦截时应在提现路径上做，而不是依赖监控。

---

## 9. 安全边界

- Grafana 仅 HTTPS + 登录，匿名注册关闭；证书由 `scripts/gen-cert.sh` 生成或换成正式证书。
- Prometheus / Alertmanager 不发布宿主机端口，只在 compose 内网互通。
- Pushgateway 只绑 `127.0.0.1`，供本机对账任务推送。
- `.env`、`grafana/certs/*` 已在 `.gitignore` 中；不要提交任何凭据。
