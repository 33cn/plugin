#!/usr/bin/env bash

set -e
set -o pipefail

ROOT_DIR=$(cd "$(dirname "$0")" && pwd)
export PATH="${ROOT_DIR}:${PATH}"

# shellcheck disable=SC1091
source "${ROOT_DIR}/scripts/assertions.sh"
# shellcheck disable=SC1091
source "${ROOT_DIR}/scripts/bootstrap.sh"

ACTION=""
PROJECT=""
if [ "$#" -gt 0 ]; then
    case "${1}" in
    run | up | down | reset | init | config | test | native | all | env)
        ACTION="${1}"
        PROJECT="${2:-rgbx-ci}"
        ;;
    *)
        PROJECT="${1}"
        ;;
    esac
else
    # 无参数**不再默认 run**：误敲一次就会对整个环境跑完整 E2E（up + 全部用例，动辄几十分钟，
    # 还会动链上状态）。交互式终端要求显式确认；非交互调用直接报错退出。
    if [ -t 0 ]; then
        echo "no action given: 'run' starts the FULL e2e (up + all testcases) against the current environment."
        printf "type 'run' to continue (anything else aborts): "
        read -r confirm
        if [ "${confirm}" != "run" ]; then
            echo "aborted: no action given" >&2
            exit 1
        fi
        ACTION="run"
    else
        fail "no action given; pass one explicitly, e.g. './docker-compose.sh run' (run|up|down|reset|init|config|test|native|all|env)"
    fi
fi
if [ -z "${PROJECT}" ]; then
    PROJECT="rgbx-ci"
fi

export COMPOSE_PROJECT_NAME="${PROJECT}"

# Phase 5：RGB20 服务/override 独立 compose 文件，与基础文件合并。
# 基础 docker-compose.yml 保持纯净；main healthcheck + para 等待 main healthy + RGB 链服务
# 都放在 docker-compose-rgb20.yml。这样基础文件改动最小，避免与其他分支冲突。
export COMPOSE_FILE="${COMPOSE_FILE:-docker-compose.yml:docker-compose-rgb20.yml}"

# 镜像架构：默认跟随**宿主**（见 docker-compose.yml 顶部注释的完整理由）。
#
# 关键点：chain33 二进制由 `make build_ci` 按宿主架构编出（Makefile:37-44 的 GOARCH=$(go env
# GOARCH) / Linux 分支直接 go build），所以**镜像架构必须与它一致**——不能靠改 build_ci 去迁就
# 镜像，那会把原生 arm64 弄坏。写死 amd64 的后果是 M1 上"amd64 镜像里装着 arm64 二进制"，
# 靠宿主 binfmt 才跑得起来，且容器里其余一切（shell、btcd、electrs 的 Rust 构建）都在被 QEMU
# 翻译的 x86-64 环境里，实测把这轮 E2E 拖到 25 分钟。
# amd64 宿主（含 GitHub Actions runner）推导结果仍是 linux/amd64，行为与改动前逐字相同；
# 需要强制某个架构时显式设 RGBX_CI_PLATFORM。
case "$(uname -m)" in
    arm64|aarch64) _rgbx_host_platform="linux/arm64" ;;
    x86_64|amd64)  _rgbx_host_platform="linux/amd64" ;;
    *)             _rgbx_host_platform="linux/amd64" ;;
esac
export RGBX_CI_PLATFORM="${RGBX_CI_PLATFORM:-${_rgbx_host_platform}}"

if command -v docker-compose >/dev/null 2>&1; then
    COMPOSE_BIN="docker-compose"
elif docker compose version >/dev/null 2>&1; then
    COMPOSE_BIN="docker compose"
else
    fail "docker compose is required"
fi

function compose_cmd() {
    ${COMPOSE_BIN} "$@"
}

MAIN_CLI="compose_cmd exec -T main /root/chain33-cli --conf=chain33.test.toml"
PARA1_CLI="compose_cmd exec -T para1 /root/chain33-cli --conf=chain33.para1.toml --paraName=user.p.rgbx."
PARA2_CLI="compose_cmd exec -T para2 /root/chain33-cli --conf=chain33.para2.toml --paraName=user.p.rgbx."
PARA3_CLI="compose_cmd exec -T para3 /root/chain33-cli --conf=chain33.para3.toml --paraName=user.p.rgbx."
PARA4_CLI="compose_cmd exec -T para4 /root/chain33-cli --conf=chain33.para4.toml --paraName=user.p.rgbx."
BTCD_RPC_USER="${BTCD_RPC_USER:-root}"
BTCD_RPC_PASS="${BTCD_RPC_PASS:-1314}"
BTC_CTL="compose_cmd exec -T btcd /usr/local/bin/btcctl --configfile=/tmp/btcctl.conf --rpcserver=127.0.0.1:18443 --rpcuser=${BTCD_RPC_USER} --rpcpass=${BTCD_RPC_PASS}"

BTC_NETWORK="${BTC_NETWORK:-regtest}"
# 单 btcd 收敛（Phase 5 收尾）：BTC 桥 + RGB 链共用同一个 btcd 全节点（BIP157 committed
# filters，neutrino 能同步头/过滤器；bitcoind 不服务 BIP157 是原 SPV EOF 根因）。para 的
# neutrino connectPeers 指 btcd:18444（P2P），btcRPC 指 btcd:18443（TLS + /btcd/rpc.cert）。
BTC_P2P_ADDR="${BTC_P2P_ADDR:-btcd:18444}"
BTC_RPC_ADDR="${BTC_RPC_ADDR:-btcd:18443}"
HOST_BTC_RPC_ADDR="${HOST_BTC_RPC_ADDR:-127.0.0.1:18443}"
PARA_TITLE="${PARA_TITLE:-user.p.rgbx.}"
TSS_THRESHOLD="${TSS_THRESHOLD:-3}"
AUTO_DISCOVER_TSS_PEERS="${AUTO_DISCOVER_TSS_PEERS:-true}"

# 14KEKbYtKKQm4wMthSK9J4La4nAiidGozt
GENESIS_KEY="CC38546E9E659D15E6B4893F0AB32A06D103931A8230B0BDE71459D2B27D6944"

# 4 para validators: one official TSS node + three validating nodes.
AUTH_ADDR1="1KSBd17H7ZK8iT37aJztFB22XGwsPTdwE4"
AUTH_ADDR2="1JRNjdEqp4LJ5fqycUBm9ayCKSeeskgMKR"
AUTH_ADDR3="1NLHPEcbTWWxxU3dGUZBhayjrCHD3psX7k"
AUTH_ADDR4="1MCftFynyvG2F4ED5mdHYgziDxx6vDrScs"
AUTH_KEY1="0x6da92a632ab7deb67d38c0f6560bcfed28167998f6496db64c258d5e8393a81b"
AUTH_KEY2="0x19c069234f9d3e61135fefbeb7791b149cdf6af536f26bebb310d4cd22c3fee4"
AUTH_KEY3="0x7a80a1f75d7360c6123c32a78ecf978c1ac55636f87892df38d8b85a9aeff115"
AUTH_KEY4="0xcacb1f5d51700aea07fca2246ab43b0917d70405c65edea9b5063d72eb5c6b71"
TSS_PEERS="${TSS_PEERS:-${AUTH_ADDR1},${AUTH_ADDR2},${AUTH_ADDR3},${AUTH_ADDR4}}"

MINT_SYMBOL="${MINT_SYMBOL:-BTC}"
WITHDRAW_DEST_ADDR="${WITHDRAW_DEST_ADDR:-bcrt1qnnwpfpljh5n8m3a8xtf3x5ayvhjjplxmhuexyh}"
BTC_FUNDING_PRIV_HEX="${BTC_FUNDING_PRIV_HEX:-0000000000000000000000000000000000000000000000000000000000000001}"
BTC_DEPOSIT_AMOUNT_SATS="${BTC_DEPOSIT_AMOUNT_SATS:-20000000}"
BTC_WITHDRAW_AMOUNT_SATS="${BTC_WITHDRAW_AMOUNT_SATS:-500000}"
# 扫集场景（C4）的充值额：独立于上面那笔，断言只围绕它自己的 UTXO。
SWEEP_DEPOSIT_AMOUNT_SATS="${SWEEP_DEPOSIT_AMOUNT_SATS:-3000000}"

# ===== RGB20 (Phase 5) =====
# RGB20 链全走 compose 内部网络：rgb-bitcoind(rgb 链) + rgb-electrs(索引) + rgb-sidecar(gRPC 50061 + test-sim 50064)。
# 侧车镜像在 Docker 内构建（源码目录里的 Dockerfile，宿主 macOS 二进制无法进 Linux 容器）。
RGB20_SYMBOL="${RGB20_SYMBOL:-RGB20_USDT}"
RGB20_SIDECAR_SYMBOL="${RGB20_SIDECAR_SYMBOL:-USDT}"
# RGB20 合约 id（`[[rpc.sub.light.neutrino.rgb20.contracts]].assetId`）。
#
# 合约是**运行期现发**的（run_rgb20_env 里的 issue_usdt），所以这里只能是空占位：toml 先渲染出
# `assetId=""`，等发行完、拿到真实合约 id 后由 apply_rgb20_asset_id_and_restart 回填并重启光客户端。
#
# 为什么必须回填：桥的充值路径**强校验** consignment 的 asset_id == contracts.assetId（任务 #58，
# fail-closed），漏配不是"少校验一层"而是**所有充值被拒**（提现不受影响）。
# 症状反查（这一步没生效时）：充值场景卡在余额不涨，para1 日志出现
#   deposit asset contract mismatch: contract assetId not configured: symbol=RGB20_USDT declares no assetId ...
RGB20_ASSET_ID="${RGB20_ASSET_ID:-}"
RGB20_SIDECAR_ADDR="${RGB20_SIDECAR_ADDR:-rgb-sidecar:50061}"
# 侧车 gRPC 鉴权共享 token：compose 同时注入 rgb-sidecar 与所有 chain33 节点；宿主侧
# sidecar smoke / genesis 探针也继承它。CI 用固定测试值，生产部署必须换成随机密钥。
export RGB_SIDECAR_AUTH_TOKEN="${RGB_SIDECAR_AUTH_TOKEN:-rgbx-ci-sidecar-auth-token}"
RGB20_SIDECAR_TEST_ADDR="${RGB20_SIDECAR_TEST_ADDR:-127.0.0.1:50064}"
# RGB20 资产精度：**不是配置项**，是 issue_usdt 发行出来的合约自述精度（本 harness 里写死 8，
# engine.issue_asset 的入参）。它在这里只作为**断言期望值**与 `-a` 的换算口径。
#
# 桥侧不再有 `rgb20.precision` / `contracts[].precision`：精度由桥从侧车读合约（sidecar ListAssets），
# 核对通过后写进链上的 crossChainInfo.precision —— 前端 / CLI 一律从链上读，不再手填。
# 因此这里的值只用来：
#   ① run_rgb20_env 断言"链上回填的精度 == 合约精度"（见 assert_on_chain_precision）；
#   ② rgb20_test.sh 把 min units 换算成十进制 `-a`（amt=min_units/1e8）。
# 想把 E2E 挪到精度 6（真实 USDT 的口径）以覆盖"精度 ≠ 8"的整条链路，要同时改两处：
# issue_usdt 的 8、以及 rgb20_test.sh 里的 /1e8 → /1e6（`-a` 的口径现在从链上读，无需再传参）。
RGB20_PRECISION="${RGB20_PRECISION:-8}"
# RGB 链收敛到单 btcd：sidecar/issue_usdt/test-sim 的 RPC 指向 btcd（TLS，凭据 root/1314，
# cert=/btcd/rpc.cert）。RGB_BITCOIND_RPC 为 host:port（无 scheme），scheme 由 cert 是否设置决定。
RGB20_BITCOIND_RPC="${RGB20_BITCOIND_RPC:-btcd:18443}"
RGB20_BITCOIND_USER="${RGB20_BITCOIND_USER:-${BTCD_RPC_USER:-root}}"
RGB20_BITCOIND_PASS="${RGB20_BITCOIND_PASS:-${BTCD_RPC_PASS:-1314}}"
RGB20_BITCOIND_CERT="${RGB20_BITCOIND_CERT:-/btcd/rpc.cert}"
RGB20_DEPOSIT_AMOUNT="${RGB20_DEPOSIT_AMOUNT:-1000000}"   # 1.0 USDT (min units)
RGB20_WITHDRAW_AMOUNT="${RGB20_WITHDRAW_AMOUNT:-500000}"  # 0.5 USDT
# 每笔 RGB20 提现收取的固定手续费（该资产最小单位）。**不再写进桥的 TOML**：唯一权威是链上
# rgbx 治理配置的 rgb20WithdrawFee（`bridge-config-apply` + autonomy 审批 → `bridge-config-approve`，
# 见 CONFIG.md §4.4.5）。本地配置会让每个签名节点各有一份，漏配/配错就给出不同结论。
#
# 这个变量表示本 harness **期望**链上生效的值（rgb20_test.sh 不再直接使用它，而是在运行时查询
# 当前生效的链上手续费来构造"发票扣手续费"的金额）。
# 治理流程由 scripts/governance_test.sh 跑通（apply -> autonomy 董事会表决 -> approve），把该值
# （连同限额与 BTC 费率上限）写到主链；见 testcase.sh 的接入位置。
# 桥对**每一笔**提现都按实际生效的链上手续费精确核对应发额，包括手续费为 0 时（此时应发额必须
# 等于链上 pending 全额）。RGB20 场景在运行时查询当前生效的链上手续费，而不是假设本变量：首次
# 运行（干净链）治理尚未落值，查到的就是 0；rerun 时链上已是本值。
#
# CI 用非零值（0 会让依赖"发票扣手续费"的负例失去判别力），但要远小于各场景的
# 提现额（最小的一笔是 RGB20_TRUNCATION_WITHDRAW_AMOUNT），否则手续费会把应发金额算成 0 而被拒。
RGB20_WITHDRAW_FEE="${RGB20_WITHDRAW_FEE:-1000}"                # 0.00001 USDT
# 两连提现场景每笔金额（0.2 USDT）：两笔合计不超过上一场景提现后的剩余额（默认 0.5），
# 第二笔必须花掉第一笔的 change seal。
RGB20_TWO_WITHDRAW_AMOUNT="${RGB20_TWO_WITHDRAW_AMOUNT:-200000}"
# 易截断金额的提现（60000 min units = 0.0006 的 -a 口径）：1..2,000,000 最小单位中有 7.99%
# 在旧的浮点换算（int64(float64 相乘)）下会少 1（0.0006*1e8 = 59999.99999999999 -> 59999）。
# 其余场景的金额（500000/200000）恰好精确，覆盖不到这个雷区。
RGB20_TRUNCATION_WITHDRAW_AMOUNT="${RGB20_TRUNCATION_WITHDRAW_AMOUNT:-60000}"
# 手续费负例（scenario_rgb20_withdraw_fee_mismatch）的提现额：发票**不扣**手续费，桥必须拒。
# 取小值是因为它排在最后、且会永久锁住这笔资产（前序场景已 burn 掉 960000/1000000，
# 用户余额还剩 40000），同时仍要够大以覆盖手续费、让应发额为正。
RGB20_FEE_MISMATCH_WITHDRAW_AMOUNT="${RGB20_FEE_MISMATCH_WITHDRAW_AMOUNT:-20000}"
# #70 unlock E2E: the withdrawal is locked briefly and then refunded by Unlock, so it does not
# consume the user's balance. It runs before the fee-mismatch case (which needs 20000 of the
# 40000 left after the earlier withdrawals), hence the small value.
RGB20_UNLOCK_WITHDRAW_AMOUNT="${RGB20_UNLOCK_WITHDRAW_AMOUNT:-10000}"
BTC_WITHDRAW_FEE_RATE="${BTC_WITHDRAW_FEE_RATE:-20}"
XBTC_TRANSFER_AMOUNT="${XBTC_TRANSFER_AMOUNT:-500000}"

BTCD_RPC_CERT_IN_CONTAINER="${BTCD_RPC_CERT_IN_CONTAINER:-/btcd/rpc.cert}"
USER_B_KEY="${USER_B_KEY:-${AUTH_KEY2}}"
USER_B_ADDR="${USER_B_ADDR:-${AUTH_ADDR2}}"
# Fixed regtest mining identity (privHex=...0001 -> mrCDr...).
BTCD_MINING_ADDR="mrCDrCybB6J1vRfbwM5hemdJz73FwDBC8r"
BTC_FUNDING_WIF="${BTC_FUNDING_WIF:-}"
USER_MAIN_ADDR="${USER_MAIN_ADDR:-14KEKbYtKKQm4wMthSK9J4La4nAiidGozt}"
# 用户（USER_MAIN_ADDR）的 chain33 私钥：E2E 用它签充值请求（地址由该钥派生，必须匹配）。
USER_MAIN_KEY="${USER_MAIN_KEY:-CC38546E9E659D15E6B4893F0AB32A06D103931A8230B0BDE71459D2B27D6944}"

# ===== EVM asset mapping (P2) =====
# Fixed Ethereum-style test accounts (public test keys, not secrets). Signing with
# wallet sign -p 2 makes tx.From the eth-address form (0x...) so the chain33
# rgbx account key matches the EVM address the precompile reads/writes.
# EVM_ACCOUNT also funds wrapper deployment / calls and is in preCompile.superManager;
# EVM_TO receives the EVM transfer. Both are funded with coins for tx fees.
EVM_ACCOUNT_KEY="${EVM_ACCOUNT_KEY:-c8729f05b10cc74d40feeb00376e11aa5b50e92b369d778b31b6e902c528f141}"
EVM_ACCOUNT_ADDR="${EVM_ACCOUNT_ADDR:-0xd83b69c56834e85e023b1738e69bfa2f0dd52905}"
EVM_TO_KEY="${EVM_TO_KEY:-0000000000000000000000000000000000000000000000000000000000000002}"
EVM_TO_ADDR="${EVM_TO_ADDR:-0x2b5ad5c4795c026514f8317c7a215e218dccd6cf}"
EVM_WRAPPER_SYMBOL="${EVM_WRAPPER_SYMBOL:-XBTC}"
# Space-separated list of wrapped symbols the one-click `env` action should deploy/reuse.
# Defaults to both bridged assets (XBTC and XRGB20_USDT); the E2E scenario still uses
# EVM_WRAPPER_SYMBOL (XBTC) for its transfer/withdraw path.
EVM_WRAPPER_SYMBOLS="${EVM_WRAPPER_SYMBOLS:-XBTC XRGB20_USDT}"
EVM_ETHRPC_PORT="${EVM_ETHRPC_PORT:-8545}"
EVM_ETHRPC_URL="${EVM_ETHRPC_URL:-http://127.0.0.1:${EVM_ETHRPC_PORT}}"
EVM_WRAPPER_DEPLOYED=""
EVM_SETUP_AMOUNT="${EVM_SETUP_AMOUNT:-300000}"          # min units moved to the EVM account
EVM_TRANSFER_AMOUNT="${EVM_TRANSFER_AMOUNT:-100000}"    # EVM transfer EVM_ACCOUNT -> EVM_TO
EVM_RETURN_AMOUNT="${EVM_RETURN_AMOUNT:-40000}"         # moved back via existing rgbx transfer
EVM_WITHDRAW_AMOUNT_SATS="${EVM_WITHDRAW_AMOUNT_SATS:-50000}" # withdrawn from the EVM account
# 桥 ↔ 网关：/bridge/* 的 bearer token（E2E 固定值；生产由部署方生成）。
RGB20_GATEWAY_TOKEN="${RGB20_GATEWAY_TOKEN:-e2e-bridge-token-0123456789abcd}"
# 网关在宿主机发布的端口（E2E 的"用户钱包"是宿主机脚本）。
RGB20_GATEWAY_PORT="${RGB20_GATEWAY_PORT:-18080}"
# 写进 invoice 的公网 transport：E2E 的"用户钱包"是宿主机脚本，所以用宿主发布端口。
RGB20_GATEWAY_PUBLIC_ENDPOINT="${RGB20_GATEWAY_PUBLIC_ENDPOINT:-rpc://127.0.0.1:18080/0.2/json-rpc}"

# 手工放弃提现（Abandon）场景（E2E）：
#   - ABANDON_OPERATOR_ADDR/KEY：白名单提案人（链上只按 tx.From() 比对，取本 harness 持有的
#     AUTH_ADDR1；它在主链有余额可付手续费）；
#   - RGB20_ABANDON_WITHDRAW_AMOUNT：被放弃的提现额（min units）。它排在 fee-mismatch 场景之后，
#     用户此时只剩 20000，且放弃会原额退回，故取 10000（> 链上手续费 1000，能被桥构建）。
#   - DEPOSIT_BIND_*：#78 充值地址绑定场景的被测账户与充值额（sats）。
ABANDON_OPERATOR_ADDR="${ABANDON_OPERATOR_ADDR:-${AUTH_ADDR1}}"
ABANDON_OPERATOR_KEY="${ABANDON_OPERATOR_KEY:-${AUTH_KEY1}}"
RGB20_ABANDON_WITHDRAW_AMOUNT="${RGB20_ABANDON_WITHDRAW_AMOUNT:-10000}"
DEPOSIT_BIND_USER_ADDR="${DEPOSIT_BIND_USER_ADDR:-${USER_B_ADDR}}"
DEPOSIT_BIND_USER_KEY="${DEPOSIT_BIND_USER_KEY:-${USER_B_KEY}}"
DEPOSIT_BIND_AMOUNT_SATS="${DEPOSIT_BIND_AMOUNT_SATS:-200000}"

function join_csv_as_toml_array() {
    local csv="${1}"
    local out=""
    IFS=',' read -r -a items <<<"${csv}"
    local i
    for ((i = 0; i < ${#items[@]}; i++)); do
        local item
        item=$(echo "${items[$i]}" | xargs)
        if [ -n "${item}" ]; then
            if [ -n "${out}" ]; then
                out="${out},"
            fi
            out="${out}\"${item}\""
        fi
    done
    echo "[${out}]"
}

function config_main() {
    log_step "configure chain33.test.toml"
    local main_cfg="${ROOT_DIR}/chain33.test.toml"
    if [ -f "${main_cfg}" ]; then
        chmod u+w "${main_cfg}" 2>/dev/null || true
    fi
    perl -i -pe 's/^Title=.*/Title="local"/' "${main_cfg}"
    perl -i -pe 's/^TestNet=.*/TestNet=true/' "${main_cfg}"
    perl -i -pe 's/^jrpcBindAddr=.*/jrpcBindAddr="0.0.0.0:8801"/' "${main_cfg}"
    perl -i -pe 's/^grpcBindAddr=.*/grpcBindAddr="0.0.0.0:8802"/' "${main_cfg}"
    perl -i -pe 's/^whitelist=.*/whitelist=["*"]/' "${main_cfg}"
    perl -i -pe 's/^isLevelFee=.*/isLevelFee=false/' "${main_cfg}"

    # ===== 桥配置治理（autonomy）=====
    # bridge-config-approve 会向 [exec.sub.manage] autonomyExec 指定的执行器查询
    # IsAutonomyApprovedItem，只有 (itemId, applyId) 已由董事会表决通过才让配置生效。
    # chain33.test.toml（build.sh 从 chain33 模块拷来）缺这个键，也缺 [mver.autonomy]
    # 参数段（ticketPrice=0 会让投票权重换算除零），这里按 CI 需要补齐。
    # 只改 build/ 下渲染出来的 chain33.test.toml，**不动仓库根模板**。
    #
    # 为什么治理在主链：rgbx 执行器与全部 deposit/withdraw/confirm 都在主链执行；平行链上
    # [fork.sub.rgbx] Enable=-1（执行器关闭），桥（para1 的 lightclient）也是从 mainChainGrpc
    # 读 GetBridgeConfig。治理记录放平行链既不生效也没人读。
    #
    # 注意**不要**给主链配置加任何 [fork.sub.*] 表：chain33 把它的存在当成 allow-list，
    # 会把 types.AllowUserExec 重置成仅这些 dapp，rgbx/autonomy 都会被拒。stock
    # chain33.test.toml 没有 fork 表，[mver.autonomy] 不触发这个重置。
    if ! grep -q '^autonomyExec=' "${main_cfg}" 2>/dev/null; then
        # 注意用 [ \t]* 而不是 \s*：\s 会连行尾换行一起吃掉，替换结果会和下一行粘在一起。
        perl -i -pe 's/^\[exec\.sub\.manage\][ \t]*$/[exec.sub.manage]\nautonomyExec="autonomy"/' "${main_cfg}"
    fi
    grep -q '^autonomyExec="autonomy"' "${main_cfg}" ||
        fail "chain33.test.toml: could not set [exec.sub.manage] autonomyExec=autonomy"
    if ! grep -q '^\[mver\.autonomy\]' "${main_cfg}" 2>/dev/null; then
        cat >>"${main_cfg}" <<'EOF'

# CI 专用：bridge-config 治理的提案/表决参数（只进 build/ 下的渲染配置，不是主网模板）。
# 主链是 solo，创世没有票；governance_test.sh 给提案地址开一张票（ticketPrice=10000 coin
# 对应 1 票），并把 total 地址充成 2 票。公开表决比例取 1%，一张票即可通过；item 提案由
# 董事会表决，boardApproveRatio=50，唯一成员一票即通过。
# proposalAmount / largeProjectAmount 单位是 coin；ticketPrice 参与表决权重换算；高度类参数
# 直接是块高。startEndBlockPeriod=1、propEndBlockPeriod 取大值，让脚本能在几块内完成
# "提案 -> 投票"而不必等满默认的 720 块窗口。
[mver.autonomy]
minBoards=1
maxBoards=100
publicPeriod=10
ticketPrice=10000
largeProjectAmount=1
proposalAmount=1
boardApproveRatio=50
pubAttendRatio=1
pubApproveRatio=1
pubOpposeRatio=1
startEndBlockPeriod=1
propEndBlockPeriod=1000000
minPublicPeriod=1
maxPublicPeriod=1000000
minProposalAmount=1
maxProposalAmount=1000
minLargeProjectAmount=1
maxLargeProjectAmount=100000000
minBoardApproveRatio=50
maxBoardApproveRatio=66
minPubAttendRatio=1
maxPubAttendRatio=80
minPubApproveRatio=1
maxPubApproveRatio=80
minPubOpposeRatio=1
maxPubOpposeRatio=50
itemWaitBlockNumber=1
maxBoardPeriodAmount=100000000000
boardPeriod=10000
EOF
    fi
    grep -q '^\[mver\.autonomy\]' "${main_cfg}" ||
        fail "chain33.test.toml: [mver.autonomy] block missing after render"

    # 合约身份（#58）：这里**故意没有** rgb20 contracts 块 —— main 只跑 lightclient **执行器**
    # （上面的 [exec.sub.lightclient]）与 rgbx 执行器，不跑 [rpc.sub.light] 光客户端/桥
    # （chain33.test.toml 里没有任何 neutrino/relay 配置），所以 `contracts.assetId` 这条校验在 main
    # 上无处生效。跑桥的是 para1-4，配置写在 config_para_file 里（那里才是需要 assetId 的地方）。
    if ! grep -q '^\[exec.sub.rgbx\]' "${main_cfg}" 2>/dev/null; then
        cat >>"${main_cfg}" <<EOF

[exec.sub.lightclient]
btcNetName="regtest"
commitAddress="${AUTH_ADDR1}"
allowRegtestTimeWarp=true

[exec.sub.rgbx]
commitAddress="${AUTH_ADDR1}"
crossChainAssetPrefix="X"
guardianParachainTitle="${PARA_TITLE}"
# CI 显式用 1：本 harness 的 BTC 确认数整体是 1（blockConfirmations=1），E2E 依赖"1 个后续块即确认"
# 的时序；而被屏蔽的 scenario_user_deposit_via_btc_tx 等待循环不再挖块，一旦重新启用，生产默认值 6
# 会让它等不到确认而卡死。生产/主网不要照抄这个值（默认 6）。
minBtcConfirmations=1
EOF
    fi

    # Local demo EVM chain ID: avoid 3999 (YuanChain/YCC on chainlist) so wallets do not mislabel it.
    perl -i -pe 's/^evmChainID=.*/evmChainID=2998/' "${main_cfg}"

    # ===== EVM cross-chain asset mapping (P1/P2) =====
    # [exec.sub.evm] already exists in chain33.test.toml (ethMapFromExecutor/ethMapFromSymbol).
    # EVM users are eth-format chain33 addresses (0x lowercase); the precompile reads/writes
    # the rgbx account DB using Address.String() as-is, so addressDriver="eth" is required.
    if grep -q '^addressDriver=' "${main_cfg}"; then
        perl -i -pe 's/^addressDriver=.*/addressDriver="eth"/' "${main_cfg}"
    else
        perl -i -pe 's/^(ethMapFromSymbol=.*)$/$1\naddressDriver="eth"/' "${main_cfg}"
    fi
    grep -q '^addressDriver="eth"' "${main_cfg}" ||
        fail "chain33.test.toml: could not set [exec.sub.evm] addressDriver=eth"

    # Expose the chain33 EVM JSON-RPC (ethrpc) on 0.0.0.0:8545 so local MetaMask/demo can
    # access the EVM directly; compose publishes 8545:8545 on main. The base chain33 test
    # template has [rpc.sub.eth] with httpAddr=localhost:8545; rewrite that section in place.
    if ! grep -q '^\[rpc\.sub\.eth\]' "${main_cfg}" 2>/dev/null; then
        cat >>"${main_cfg}" <<'EOF'

[rpc.sub.eth]
enable=true
httpAddr="0.0.0.0:8545"
httpApi=["eth","web3","personal","admin","net"]
EOF
    else
        local ethrpc_tmp="${main_cfg}.ethrpc.tmp"
        awk '
            /^\[rpc\.sub\.eth\]/ { insec=1; print; print "enable=true"; next }
            /^\[/ { insec=0 }
            insec && /^enable=/ { next }
            insec && /^httpAddr=/ { print "httpAddr=\"0.0.0.0:8545\""; next }
            { print }
        ' "${main_cfg}" >"${ethrpc_tmp}" || fail "chain33.test.toml: failed to rewrite [rpc.sub.eth]"
        mv "${ethrpc_tmp}" "${main_cfg}"
    fi
    awk '/^\[rpc\.sub\.eth\]/{f=1;next} /^\[/{f=0} f && /^enable=true/{ok=1} END{exit !ok}' "${main_cfg}" ||
        fail "chain33.test.toml: [rpc.sub.eth] enable=true missing"
    awk '/^\[rpc\.sub\.eth\]/{f=1;next} /^\[/{f=0} f && /^httpAddr="0\.0\.0\.0:8545"/{ok=1} END{exit !ok}' "${main_cfg}" ||
        fail "chain33.test.toml: [rpc.sub.eth] httpAddr=0.0.0.0:8545 missing"

    # Wrapper contracts must be deployed by a superManager address (same trust anchor as the
    # token precompile). EVM_ACCOUNT_ADDR is the eth-format chain33 address of a fixed test key.
    if ! grep -q '^\[exec\.sub\.evm\.preCompile\]' "${main_cfg}" 2>/dev/null; then
        cat >>"${main_cfg}" <<EOF

[exec.sub.evm.preCompile]
superManager=["${EVM_ACCOUNT_ADDR}"]
EOF
    fi
    grep -q "^superManager=\[\"${EVM_ACCOUNT_ADDR}\"\]" "${main_cfg}" ||
        fail "chain33.test.toml: [exec.sub.evm.preCompile] superManager missing ${EVM_ACCOUNT_ADDR}"

    # Explicit test-height forks. Title="local" already forces every registered fork to 0
    # (and skips the [fork.sub.*] allow-list reset), so these keys are documentation of the
    # required opt-in set and make the intent explicit rather than relying on production
    # MaxHeight defaults if the title ever changes.
    if ! grep -q '^\[fork\.sub\.evm\]' "${main_cfg}" 2>/dev/null; then
        cat >>"${main_cfg}" <<'EOF'

[fork.sub.evm]
Enable=0
ForkEVMState=0
ForkEVMKVHash=0
ForkEVMABI=0
ForkEVMFrozen=0
ForkEVMYoloV1=0
ForkEVMTxGroup=0
ForkEVMMixAddress=0
ForkIntrinsicGas=0
ForkEVMAddressInit=0
ForkEvmExecNonce=0
ForkEvmExecNonceV2=0
ForkEVMFixOverflow=0
ForkEVMSuicidePayer=0
ForkEVMTransferRevert=0
ForkEVMCompat=0
ForkEVMRgbxMapping=0
EOF
    fi
    grep -q '^ForkEVMRgbxMapping=0' "${main_cfg}" ||
        fail "chain33.test.toml: [fork.sub.evm] ForkEVMRgbxMapping not explicitly enabled"
}

function config_para_file() {
    local file="$1"
    local auth_addr="$2"
    local rank="$3"
    local official="$4"
    local path="${ROOT_DIR}/${file}"

    if [ -f "${path}" ]; then
        chmod u+w "${path}" 2>/dev/null || true
    fi
    cp "${ROOT_DIR}/chain33.para.toml" "${path}"
    chmod u+w "${path}" 2>/dev/null || true
    perl -i -pe 's/^Title=.*/Title="'"${PARA_TITLE}"'"/' "${path}"
    perl -i -pe 's/^TestNet=.*/TestNet=true/' "${path}"
    perl -i -pe 's/^mainChainGrpcAddr=.*/mainChainGrpcAddr="main:8802"/' "${path}"
    perl -i -pe 's/^jrpcBindAddr=.*/jrpcBindAddr="0.0.0.0:8801"/' "${path}"
    perl -i -pe 's/^authAccount=.*/authAccount="'"${auth_addr}"'"/' "${path}"
    perl -i -pe 's/^startHeight=.*/startHeight=1/' "${path}"
    perl -i -pe 's/^enableTSS=.*/enableTSS=true/' "${path}"
    if ! grep -q '^enableTSS=' "${path}" 2>/dev/null; then
        perl -i -0pe 's/\[crypto\]\n/[crypto]\nenableTSS=true\n/' "${path}"
    fi
    # Phase 5 DKG 修复：para 链 paracross fork 高度与主链(local)对齐。
    # 主链 local 下 ForkCommitTx/ForkLoopCheckCommitTxDone 都被特殊处理为 1；
    # para 链若用默认 2270000/4320000，nodegroup apply 无条件写带前缀 key 而 approve
    # 在 fork 未激活时用 raw id 查询，key 不一致导致 para 链 nodegroup 建立失败（getNodegGroupId ErrNotFound）。
    perl -i -pe 's/^mainForkParacrossCommitTx=.*/mainForkParacrossCommitTx=1/' "${path}"
    perl -i -pe 's/^mainLoopCheckCommitTxDoneForkHeight=.*/mainLoopCheckCommitTxDoneForkHeight=1/' "${path}"
    # Phase 5 DKG 修复：RGB20 CI 屏蔽旧 BTC 跨链用例后，主链没有持续的 para 交易，
    # para 链若按默认空块间隔(0:50)推进，会长期停在 nodegroup approve 高度导致 blockSync 追不上主链
    # （syncCaughtUp=false → para is not Sync）。这里收紧到每 1 个主链区块产出一个空 para 区块，让 para 快速追上主链。
    perl -i -pe 's/^emptyBlockInterval=.*/emptyBlockInterval=["0:1"]/' "${path}"
    # Para nodes must enable DHT before peer discovery and TSS peer collection.
    perl -i -pe 's/^types=.*/types=["dht"]/' "${path}"
    perl -i -pe 's/^enable=.*/enable=true/' "${path}"
    perl -i -pe 's/^waitPid=.*/waitPid=false/' "${path}"

    # 账户钱包从 /root/parawallet 挪进 datadir 卷（[wallet] dbPath 默认 "parawallet"）。
    #
    # 为什么：这个钱包持有 authAccount（AUTH_ADDRn）的私钥，而它是**节点身份**级的东西 ——
    # para 共识的签名钥就来自它（chain33 para 的 commitMsgClient.fetchPriKey →
    # ExecWalletFunc("wallet", "DumpPrivkey", authAccount)），TSS 的 CommitDKG 提交也用同一把钥。
    # 放在卷外有两个毛病：① 冷备只打卷 ⇒ 它不在备份集里（丢 key = 该节点再也无法以自己注册在链上的
    # 地址签名，参考 B5 那一类"不在 datadir 卷里的关键状态"）；② 它在容器可写层 ⇒ 容器一旦重建就丢。
    # 挪进卷里两个问题一起解决，备份/恢复演练（scripts/backup_test.sh）也就能真的覆盖它。
    perl -i -pe 's|^dbPath="parawallet"|dbPath="paradatadir/parawallet"|' "${path}"
    grep -q '^dbPath="paradatadir/parawallet"' "${path}" ||
        fail "${file}: para wallet dbPath not relocated (chain33.para.toml changed?); expected dbPath=\"paradatadir/parawallet\""

    # 用户 BTC 充值地址发放 HTTP（P2WSH C2）。只有官方节点（para1）跑真正的 BTC 桥
    # （btc wallet + 充值 watch 集），也只有它需要"按需 import 用户充值脚本"这个入口；
    # 非官方节点开了也没有钱包可发行（请求会 503），只是多一个空转的监听，故这里关掉。
    # 网关订阅 / 测试签名端点：只有官方节点需要（充值请求由它出票；sign-psbt 是 E2E 模拟用户付款）。
    # 非官方节点一个监听都不开 —— 这正是"桥零入站"的验证点。
    local rgb20_gateway_block=""
    # 手工放弃提现（Abandon）的本地白名单。只有官方节点跑协调者（abandonWorker），也就只有它
    # 需要这份列表；E2E 用它同时验证"白名单受理"与"非白名单忽略"两条路径。
    local abandon_block=""
    # 扫集（C4）：与"发放充值地址"同一个开关理由 —— 只有官方节点跑真正的 BTC 桥（钱包 + 充值
    # watch 集），也只有它看得见那些停在用户 P2WSH 上的充值 UTXO。E2E 把阈值/间隔/确认数都压到
    # 最小，好让扫集在场景里立刻发生；生产默认是 5 笔 / 300s / 6 确认（见 lightclient config.go）。
    local sweep_block=""
    if [ "${official}" = "true" ]; then
        # testListen 只绑 loopback（sign-psbt）；充值请求走桥→网关的出站 SSE。
        rgb20_gateway_block='
testListen="127.0.0.1:17000"
transportGateway="http://gateway:8080/0.2/json-rpc"
# CI 本地网关走 http + loopback transport（仅测试/本地环境显式允许）。
allowInsecureGatewayHTTP=true
allowInsecureTransports=true
gatewayToken="'"${RGB20_GATEWAY_TOKEN}"'"
# #85: push runtime metrics to the gateway quickly so the scenario can assert on them.
gatewayMetricsInterval="2s"
# 写进 invoice 的公网 transport：E2E 的"用户钱包"是宿主机脚本，所以用宿主发布端口。
transportEndpoint="'"${RGB20_GATEWAY_PUBLIC_ENDPOINT}"'"'
        abandon_block='
abandonOperators=["'"${ABANDON_OPERATOR_ADDR}"'"]'
        sweep_block='

[rpc.sub.light.neutrino.userDepositSweep]
enable=true
intervalSeconds=3
minUtxos=1
feeRate=2
minConfirmations=1'
    fi

    local toml_peers
    toml_peers=$(join_csv_as_toml_array "${TSS_PEERS}")
    cat >>"${path}" <<EOF

[rpc.sub.light]
clients=["neutrino"]
commitAddr="${auth_addr}"

[rpc.sub.light.neutrino]
isOfficialNode=${official}
netName="${BTC_NETWORK}"
connectPeers=["${BTC_P2P_ADDR}"]
btcBlockInterval=2
blockConfirmations=1
# E2E 的链高度推进不像生产那样连续；本链确认深度保持 1（与拆分前的行为一致），
# 否则依赖"提交后尽快被桥看到"的场景（如 #70 unlock）会等不到深度。
mainChainConfirmations=1
maxUtxoRescanTime=60${abandon_block}${sweep_block}

[rpc.sub.light.neutrino.btcRPC]
host="${BTC_RPC_ADDR}"
user="${BTCD_RPC_USER}"
pass="${BTCD_RPC_PASS}"
mode="http"
disableTLS=false
certFile="${BTCD_RPC_CERT_IN_CONTAINER}"

[rpc.sub.light.neutrino.tss]
peers=${toml_peers}
threshold=${TSS_THRESHOLD}
rank=${rank}

[rpc.sub.light.neutrino.rgb20]
sidecarAddr="${RGB20_SIDECAR_ADDR}"
# CI compose 侧车服务名不是 loopback（明文 gRPC），仅测试环境显式允许。
allowInsecureSidecarTCP=true${rgb20_gateway_block}
# 注意这里**没有** precision：精度不是配置，是合约声明的值（桥从侧车读、核对后回填上链）。
# testSignPsbt 打开 E2E 的 sign-psbt 测试端点（用 TSS 组签任意 PSBT，模拟用户付款）。
# 该能力等于"用组私钥签任意内容"，签名节点无从核对 ⇒ 生产环境必须为 false（默认关闭），
# 这里只为 E2E/regtest 打开。
testSignPsbt=true

[[rpc.sub.light.neutrino.rgb20.contracts]]
symbol="${RGB20_SYMBOL}"
sidecarSymbol="${RGB20_SIDECAR_SYMBOL}"
# 精度同样不在这里：合约注册项只声明"哪个链上符号对应哪个合约"（assetId）与金额下限。
# 合约身份（#58）：充值路径强校验 consignment 的 asset_id == 这个值，空值 = 拒收所有充值。
# 空占位是**故意**的：合约运行期才发行，发行后由 apply_rgb20_asset_id_and_restart 回填。
assetId="${RGB20_ASSET_ID}"
# 提现手续费不在这里：读链上 rgbx 治理配置的 rgb20WithdrawFee（按 symbol），见 CONFIG.md §4.4.5。
EOF
}

# repo_root finds the repository root (nearest ancestor with go.mod). The harness runs from a
# generated copy under build/, so the depth is not fixed.
function repo_root() {
    local d="${ROOT_DIR}"
    while [ "${d}" != "/" ] && [ ! -f "${d}/go.mod" ]; do
        d=$(dirname "${d}")
    done
    echo "${d}"
}

# build_gateway_binary builds the static Linux gateway used by the compose service. Building it
# on the host (like chain33) avoids a second in-compose Go toolchain.
function build_gateway_binary() {
    log_step "build rgb-consignment-gateway (linux static)"
    ( cd "$(repo_root)" && CGO_ENABLED=0 GOOS=linux GOARCH="$(go env GOARCH)" go build \
        -o "${ROOT_DIR}/rgb-consignment-gateway" \
        ./plugin/dapp/lightclient/rpc/lightclient/neutrino/cmd/rgb-consignment-gateway ) ||
        fail "build rgb-consignment-gateway failed"
}

function init_env() {
    log_step "init realistic topology config (main + 4 para + btcd)"
    build_gateway_binary
    # make build_ci_dapp puts chain33 / chain33-cli in <repo>/build, while the Dockerfile
    # copies them from ${ROOT_DIR} (the generated build/ci/<dapp> dir). Stage them here.
    log_step "stage chain33 binaries into ${ROOT_DIR}"
    local bin_src_dir
    bin_src_dir="$(repo_root)/build"
    local bin_name
    for bin_name in chain33 chain33-cli; do
        if [ ! -f "${ROOT_DIR}/${bin_name}" ]; then
            if [ ! -f "${bin_src_dir}/${bin_name}" ]; then
                fail "missing ${bin_name}: run 'make build_ci_dapp dapp=rgbx' first"
            fi
            cp "${bin_src_dir}/${bin_name}" "${ROOT_DIR}/${bin_name}"
        fi
    done
    config_main
    config_para_file chain33.para1.toml "${AUTH_ADDR1}" 0 true
    config_para_file chain33.para2.toml "${AUTH_ADDR2}" 1 false
    config_para_file chain33.para3.toml "${AUTH_ADDR3}" 1 false
    config_para_file chain33.para4.toml "${AUTH_ADDR4}" 1 false
}

function btcd_container_id() {
    # 无容器时输出为空；查询本身失败也不应让调用方（set -e/pipefail）中断。
    compose_cmd ps -aq btcd 2>/dev/null | head -1 || true
}

# up_rgb_sidecar_preserving_btcd：只 up/重建 rgb-sidecar，绝不让 compose 顺带重建 btcd。
# 部分 compose 版本在 `up -d rgb-sidecar` 时会把 depends_on 的 btcd 一起重建；btcd v0.24.2
# 在 --regtest 下每次启动都清链（见 start_env 注释），所以必须 --no-deps 并在前后核对容器 id。
function up_rgb_sidecar_preserving_btcd() {
    local before after
    before=$(btcd_container_id)
    compose_cmd up -d --no-deps rgb-sidecar
    after=$(btcd_container_id)
    if [ "${before}" != "${after}" ]; then
        fail "btcd container changed across 'compose up -d --no-deps rgb-sidecar' (${before:0:12} -> ${after:0:12}): btcd v0.24.2 wipes the regtest chain on start. Run './docker-compose.sh reset' for a clean environment."
    fi
}

# btcd regtest 链的当前 tip（"<height>:<bestblockhash>"）。btcd 没在跑/查询失败时返回空，
# 调用方据此跳过比对（探测失败不应阻断流程）。
function btcd_chain_tip() {
    local height hash
    height=$(${BTC_CTL} --"${BTC_NETWORK}" getblockcount 2>/dev/null) || return 0
    hash=$(${BTC_CTL} --"${BTC_NETWORK}" getbestblockhash 2>/dev/null) || return 0
    if [ -n "${height}" ] && [ -n "${hash}" ]; then
        echo "${height}:${hash}"
    fi
    return 0
}

function chain33_state_volume_preexists() {
    # 只回答"此刻数据卷是否已存在"。必须在 do_up_only 里、任何 compose 命令之前取快照
    # （compose run main 那一步会顺带把 main-data 卷创建出来），否则干净环境上会误报。
    if [ -n "$(docker volume ls -q --filter "name=^${COMPOSE_PROJECT_NAME}_main-data$" 2>/dev/null)" ]; then
        echo "true"
    else
        echo "false"
    fi
}

# =====================================================================
# start_env：**只 up，不 down** —— btcd 的 regtest 链必须跨 run 存活
# =====================================================================
# 为什么不能再 `down` 全体后 `up`（这是本 harness 的核心约束，别"优化"回去）：
#
#   btcd v0.24.2 在 --regtest 下**每次进程启动都无条件删除区块库**，源码注释即
#   "The regression test is special in that it needs a clean database for each run"
#   （btcd/btcd.go）：
#       func removeRegressionDB(dbPath string) error {
#           if !cfg.RegressionTest { return nil }      // 唯一的门，没有任何 datadir 保护
#           ... os.RemoveAll(dbPath) ...
#       }
#       func loadBlockDB() { ...; removeRegressionDB(blockDbPath(cfg.DbType)); ... }
#   而 dbPath = <datadir>/<net>/blocks_ffldb（config.go 里 cfg.DataDir 末尾已拼上网络名
#   netName(activeNetParams)），所以换 --datadir 也躲不掉 —— docker-compose.yml 里那条
#   --datadir 注释曾经得出的"可原位恢复"结论是错的。
#
#   后果：btcd 一旦被**重建或重启**（进程重新执行 entrypoint），链就回到 genesis；而 chain33
#   的 lightclient 已把**旧链**的 BTC 头提交上链，头链接不上新链 → ErrBtcHeaderDisorder /
#   "invalid btc proof block info" → 充值 SPV 永久失败，且无法原地恢复（只能 reset 重跑
#   DKG，很慢）。这正是"run 第一遍 OK、第二遍必废"的根因。
#
#   所以：`run` 能连续跑的前提是 **btcd 容器/进程不被动**；需要全新环境时用 reset（down -v），
#   那是 reset 的职责，语义不变。
#
# 只 up 的语义（compose 只重建"配置/镜像变了"的服务）：
#   - chain33 各服务（main/para1-4/rgb-sidecar）改了镜像或 toml 时照旧重建，不会跑旧二进制；
#   - btcd 配置/镜像没变时 compose 判定无需重建 → 容器保持运行、regtest 链不丢。
# 但"btcd 变了"本身是致命的，故这里显式探测（容器被重建 / 被原地重启 / 链 tip 变了）并**直接
# 报错要求 reset**，而不是静默沿用旧容器、静默跑到 SPV 上才炸。
function start_env() {
    log_step "start docker-compose services (in-place up: btcd container must stay untouched)"

    local btcd_cid_before="" btcd_status_before="" btcd_tip_before=""
    btcd_cid_before=$(btcd_container_id)
    if [ -n "${btcd_cid_before}" ]; then
        btcd_status_before=$(docker inspect -f '{{.State.Status}}' "${btcd_cid_before}" 2>/dev/null || true)
        if [ "${btcd_status_before}" = "running" ]; then
            btcd_tip_before=$(btcd_chain_tip)
            log_step "existing btcd container ${btcd_cid_before:0:12} is running (tip=${btcd_tip_before:-unknown}); preserving it"
        else
            log_step "existing btcd container ${btcd_cid_before:0:12} is '${btcd_status_before}'"
        fi
    elif [ "${CHAIN33_VOLUME_PREEXISTED:-false}" = "true" ]; then
        # 容器没了但 chain33 链数据还在（例如有人先 `down` 再 `run`）：btcd 会以新容器从
        # genesis 起链，而 chain33 若已提交过旧链的 BTC 头就再也接不上。无法在这里断定
        # chain33 是否已有 BTC 头，故不直接失败，但把话说在前面（真要干净环境请 reset）。
        log_step "WARNING: no btcd container while chain33 volume ${COMPOSE_PROJECT_NAME}_main-data still exists."
        log_step "WARNING: a fresh btcd chain will be created; if chain33 already committed BTC headers from the previous chain, deposit SPV will fail. Prefer './docker-compose.sh reset' for a clean environment."
    fi

    # 只 up（不 down）：见上方注释，btcd --regtest 每次启动清链，down + up 必废头链。
    # RGBX_CI_USE_EXISTING_SIDECAR_IMAGE is only set by .github/workflows/build_rgbx.yml.
    if [ "${RGBX_CI_USE_EXISTING_SIDECAR_IMAGE:-}" = "true" ]; then
        # CI 已预构建/恢复 rgb-sidecar 镜像（带 compose 标签）：不带 --build，复用该镜像；
        # compose 仍会自动构建其余缺失镜像（main/para/btcd）。
        compose_cmd up -d --remove-orphans
    else
        compose_cmd up --build -d --remove-orphans
    fi
    sleep 8
    compose_cmd ps

    local btcd_cid_after=""
    btcd_cid_after=$(btcd_container_id)
    assert_non_empty "${btcd_cid_after}" "btcd container missing after compose up"

    if [ -n "${btcd_cid_before}" ] && [ "${btcd_cid_before}" != "${btcd_cid_after}" ]; then
        fail "btcd container was RECREATED (${btcd_cid_before:0:12} -> ${btcd_cid_after:0:12}) because its config/image changed. btcd v0.24.2 wipes the regtest chain on every start, so the BTC header chain chain33 already committed is stale and deposits would fail with ErrBtcHeaderDisorder. Run './docker-compose.sh reset' for a clean environment."
    fi
    if [ -n "${btcd_cid_before}" ] && [ "${btcd_status_before}" != "running" ]; then
        fail "btcd container ${btcd_cid_before:0:12} existed but was '${btcd_status_before}'; starting it re-runs btcd (which wipes the regtest chain) while chain33 still holds the old chain's BTC headers. Run './docker-compose.sh reset' for a clean environment."
    fi
    if [ -n "${btcd_tip_before}" ]; then
        local btcd_tip_after
        btcd_tip_after=$(btcd_chain_tip)
        if [ -n "${btcd_tip_after}" ] && [ "${btcd_tip_after}" != "${btcd_tip_before}" ]; then
            fail "btcd regtest chain changed across this start (${btcd_tip_before} -> ${btcd_tip_after}): the chain was reset/restarted under us, so chain33's committed BTC headers are stale. Run './docker-compose.sh reset' for a clean environment."
        fi
    fi
}

function wait_cli_ready() {
    local cli="$1"
    local retries=120
    local i
    for ((i = 0; i < retries; i++)); do
        # chain33-cli 在 RPC 失败时退出码为 0，必须校验输出内容（有效 JSON 且含 height），
        # 否则节点未就绪也会被误判为就绪，导致后续查询在 RPC 未监听时失败
        if ${cli} block last_header 2>/dev/null | jq -e '.height != null' >/dev/null 2>&1; then
            return 0
        fi
        sleep 1
    done
    fail "cli not ready: ${cli}"
}

function wait_btcd_ready() {
    log_step "wait btcd ready"
    # Ensure btcd home/config paths exist under bind-mounted volume.
    compose_cmd exec -T btcd sh -c 'mkdir -p /root/.btcd /tmp && [ -f /root/.btcd/btcd.conf ] || : > /root/.btcd/btcd.conf' >/dev/null 2>&1 || true
    local retries=10
    local i
    local last_err=""
    for ((i = 0; i < retries; i++)); do
        local out
        if out=$(${BTC_CTL} --"${BTC_NETWORK}" getblockcount 2>&1); then
            return 0
        fi
        last_err="${out}"
        sleep 1
    done
    if [ -n "${last_err}" ]; then
        log_step "btcd probe last error: ${last_err}"
    fi
    compose_cmd ps btcd || true
    compose_cmd logs --tail=120 btcd || true
    fail "btcd not ready"
}

function block_wait() {
    local cli="$1"
    local delta="$2"
    local cur
    local expect
    cur=$(${cli} block last_header | jq ".height")
    expect=$((cur + delta))
    local count=300
    while [ "${count}" -gt 0 ]; do
        local now
        now=$(${cli} block last_header | jq ".height")
        if [ "${now}" -ge "${expect}" ]; then
            return 0
        fi
        count=$((count - 1))
        sleep 0.2
    done
    fail "wait block timeout for ${cli}, expect=${expect}"
}

function tx_wait() {
    local cli="$1"
    local tx_hash="$2"
    local retries=20
    local i
    for ((i = 0; i < retries; i++)); do
        # chain33-cli 在 RPC 失败时退出码为 0，必须校验输出内容；
        # 未上链 tx 的 GetTxByHashes 返回 {"txs":[null]}，须过滤掉 null 再判断非空
        if ${cli} tx query_hash -s "${tx_hash}" 2>/dev/null | jq -e '.txs? | map(select(. != null)) | length > 0' >/dev/null 2>&1; then
            return 0
        fi
        sleep 0.5
    done
    fail "tx not found: ${tx_hash}"
}

function prepare_btcd_mining_identity() {
    local raw_output
    local key_info
    raw_output=$(compose_cmd run --rm --no-deps -T main /root/chain33-cli rgbx btcKeyInfo --net "${BTC_NETWORK}" --privHex "${BTC_FUNDING_PRIV_HEX}")
    # docker compose may print progress lines before command output; keep JSON payload only.
    key_info=$(echo "${raw_output}" | awk 'BEGIN{keep=0} /^\{/ {keep=1} keep==1 {print}')
    assert_non_empty "${key_info}" "btcKeyInfo json output empty"
    BTC_FUNDING_WIF=$(echo "${key_info}" | jq -r '.wif')
    local derived_addr
    derived_addr=$(echo "${key_info}" | jq -r '.address')
    assert_non_empty "${BTC_FUNDING_WIF}" "btc funding wif empty"
    assert_non_empty "${derived_addr}" "btcd mining address empty"
    assert_eq "${derived_addr}" "${BTCD_MINING_ADDR}" "btc funding key does not match fixed BTCD_MINING_ADDR"
    log_step "prepared btcd mining identity address=${BTCD_MINING_ADDR}"
}

function get_main_addr_by_label() {
    local label="$1"
    ${MAIN_CLI} account list | jq -r --arg l "${label}" '[.[]? | select(.label == $l) | .addr][0] // empty'
}

function query_xbtc_balance() {
    local addr="$1"
    ${MAIN_CLI} asset balance -a "${addr}" --asset_exec=rgbx --asset_symbol=XBTC | jq -r '.balance // "0"'
}

function wait_xbtc_balance_not_less_than() {
    local addr="$1"
    local expected="$2"
    local retries="${3:-120}"
    local i
    for ((i = 0; i < retries; i++)); do
        local balance
        balance=$(query_xbtc_balance "${addr}")
        if awk "BEGIN{exit !(${balance} >= ${expected})}"; then
            return 0
        fi
        sleep 1
    done
    fail "xbtc balance not reached, addr=${addr}, expected>=${expected}"
}

function mine_btcd_blocks() {
    local count="$1"
    ${BTC_CTL} --"${BTC_NETWORK}" generate "${count}" >/dev/null
}

# btcd regtest 的 coinbase 每 150 块减半（chaincfg.RegressionNetParams.SubsidyHalvingInterval），
# 故"往回退一档"= 面额翻倍，见 build_mature_coinbase_utxo。
BTCD_REGTEST_HALVING_INTERVAL="${BTCD_REGTEST_HALVING_INTERVAL:-150}"

# build_mature_coinbase_utxo [min_amount_sats]：挑一个成熟、**未被花费**且面额足够（默认不限）的
# coinbase 输出给挖矿地址，输出 "txid:vout:amountSats:pkScriptHex"。
#
# 为什么不能只取"最新成熟块"：链被反复复用时（见 start_env：btcd 的 regtest 链不能重建，重跑只能
# 原地续跑）高度会一路涨，而 coinbase 面额每 150 块减半 —— 实测 h≈1400 时最新成熟 coinbase 只剩
# 9765625 sats，不够一笔 0.2 BTC 的充值额，充值场景无论桥是否正常都必失败。故按 halving 档位往回
# 退（每退一档面额翻倍），直到找到面额 >= min_amount 且仍未被花费的那个。
function build_mature_coinbase_utxo() {
    local min_amount="${1:-0}"
    assert_non_empty "${BTCD_MINING_ADDR}" "BTCD_MINING_ADDR empty"
    local best_height
    best_height=$(${BTC_CTL} --"${BTC_NETWORK}" getblockcount)
    local mature_height=$((best_height - 100))
    if [ "${mature_height}" -lt 1 ]; then
        fail "no mature coinbase yet: bestHeight=${best_height}"
    fi

    local height="${mature_height}"
    local tries=0
    while [ "${height}" -ge 1 ] && [ "${tries}" -lt 20 ]; do
        local utxo
        if utxo=$(coinbase_utxo_at_height "${height}" "${min_amount}"); then
            echo "${utxo}"
            return 0
        fi
        height=$((height - BTCD_REGTEST_HALVING_INTERVAL))
        tries=$((tries + 1))
    done
    fail "no mature unspent coinbase >= ${min_amount} sats (bestHeight=${best_height})"
}

# coinbase_utxo_at_height <height> <min_amount_sats>：该高度 coinbase 里付给挖矿地址、面额达标且
# 尚未被花费的输出；任一条件不满足返回非 0（让调用方继续往回找）。
function coinbase_utxo_at_height() {
    local height="$1"
    local min_amount="$2"

    local block_hash
    block_hash=$(${BTC_CTL} --"${BTC_NETWORK}" getblockhash "${height}")
    local coinbase_tx
    coinbase_tx=$(${BTC_CTL} --"${BTC_NETWORK}" getblock "${block_hash}" 1 | jq -r '.tx[0] // empty')
    assert_non_empty "${coinbase_tx}" "coinbase tx empty at height=${height}"
    local tx_json
    tx_json=$(${BTC_CTL} --"${BTC_NETWORK}" getrawtransaction "${coinbase_tx}" 1)
    local vout
    vout=$(echo "${tx_json}" | jq -r --arg a "${BTCD_MINING_ADDR}" '.vout[] | select(.scriptPubKey.addresses[]? == $a) | .n' | head -1)
    if [ -z "${vout}" ]; then
        return 1
    fi
    local amount_sats
    amount_sats=$(echo "${tx_json}" | jq -r --argjson v "${vout}" '.vout[] | select(.n == $v) | (.value * 100000000 | floor)')
    local pk_script
    pk_script=$(echo "${tx_json}" | jq -r --argjson v "${vout}" '.vout[] | select(.n == $v) | .scriptPubKey.hex')
    if [ -z "${amount_sats}" ] || [ -z "${pk_script}" ]; then
        return 1
    fi
    if [ "${amount_sats}" -lt "${min_amount}" ]; then
        return 1
    fi
    # 已被花掉的输出不能当输入（btcd 没有钱包视图，用 gettxout 判：null = 已花费或不存在）。
    if ! ${BTC_CTL} --"${BTC_NETWORK}" gettxout "${coinbase_tx}" "${vout}" 2>/dev/null | jq -e '. != null' >/dev/null; then
        return 1
    fi
    echo "${coinbase_tx}:${vout}:${amount_sats}:${pk_script}"
}

# wait_no_withdraw_pending_for_user <from_addr> [tx_hash]
#
# 无 tx_hash：等该地址的提现 pending 全部清空（旧行为，BTC 场景用）。
# 有 tx_hash：等"本轮发出的这一笔"（hex，带 0x 前缀）走完 —— 先等它真的出现在 pending 列表里
# （提现交易落块后 chain33 才登记 pending；不先等它出现的话，紧接着的一次查询会"看不到"它而
# 被误判为已完成，后面的断言就在提现还没被桥处理时跑），再等它从列表里消失（= 桥提交的
# rgbx Confirm 已执行，这是"这笔提现真的走完了"的判据）。
#
# 为什么要按笔判定：chain33 对提现**没有**取消/超时路径（checktx 明确拒绝 Timeout=true 的
# withdraw confirm：ErrWithdrawConfirmTimeoutNotAllowed），上一轮失败遗留的 pending 会永远留在
# 列表里。而每轮 run_rgb20_env 都会重建侧车账本、重新发行资产（见该函数注释：不重发的话桥的
# 可支配余额会随付款耗尽），资产 id 一变，老 pending 里的 invoice 就永远不可能被这一版资产满足
# ——把它算在本轮头上会让环境"一次失败、此后每个 run 必失败"。老 pending 由桥侧停在那里并报
# 明确错误（lightclient neutrino：UNRECOVERABLE 日志 + 落盘状态），本轮只对本轮这一笔负责。
function wait_no_withdraw_pending_for_user() {
    local from_addr="$1"
    local tx_hash="${2:-}"
    local retries=45
    local i
    local cnt=0
    local seen=0
    # pending 列表里的 txHash 与 CLI 返回的提现哈希是同一个 0x 十六进制串（chain33 的 CLI JSON
    # 把 bytes 渲染成 hex），统一小写后直接比。
    local want_hash=""
    if [ -n "${tx_hash}" ]; then
        want_hash=$(echo "${tx_hash}" | tr 'A-Z' 'a-z')
    fi
    for ((i = 0; i < retries; i++)); do
        local pend_hashes
        # set -e + pipefail 下 RPC 未就绪时 jq 会失败并中止脚本，须用 || 兜底成空列表
        pend_hashes=$(${MAIN_CLI} rgbx listPendingTxByFrom -f "${from_addr}" 2>/dev/null |
            jq -r '[.pendingList[]? | select(.actionType == 106) | .txHash | ascii_downcase]' 2>/dev/null) || pend_hashes="[]"
        [ -n "${pend_hashes}" ] || pend_hashes="[]"
        cnt=$(echo "${pend_hashes}" | jq 'length' 2>/dev/null) || cnt=0
        cnt=${cnt:-0}
        if [ -n "${want_hash}" ]; then
            if echo "${pend_hashes}" | jq -e --arg h "${want_hash}" 'index($h) != null' >/dev/null; then
                seen=1
            elif [ "${seen}" -eq 1 ]; then
                if [ "${cnt}" -gt 0 ]; then
                    log_step "  (this run's withdrawal confirmed; ${cnt} pending(s) left by earlier runs stay put)"
                fi
                return 0
            fi
        elif [ "${cnt}" -eq 0 ]; then
            return 0
        fi
        mine_btcd_blocks 1
        sleep 2
    done
    fail "withdraw pending not cleared for ${from_addr}， txHash=${tx_hash:-any}， cnt=${cnt}， seen=${seen}"
}

function query_latest_received_sats() {
    local addr="$1"
    local txs
    if ! txs=$(${BTC_CTL} --"${BTC_NETWORK}" searchrawtransactions "${addr}" 1 0 1 0 true 2>/dev/null); then
        echo 0
        return 0
    fi
    echo "${txs}" | jq -r --arg addr "${addr}" '
        [
            .[0]?.vout[]?
            | select((((.scriptPubKey.addresses? // []) | index($addr)) != null) or (.scriptPubKey.address? == $addr))
            | (.value * 100000000 | floor)
        ] | add // 0'
}

function wait_btc_address_received_not_less_than() {
    local addr="$1"
    local expected_sats="$2"
    local retries=3
    local i
    for ((i = 0; i < retries; i++)); do
        local received_sats
        received_sats=$(query_btc_address_received_sats "${addr}")
        if awk "BEGIN{exit !(${received_sats} >= ${expected_sats})}"; then
            log_step "btc address received: addr=${addr}, sats=${received_sats}"
            return 0
        fi
        mine_btcd_blocks 1
        sleep 1
    done
    fail "btc withdraw destination balance not received, addr=${addr}, expect>=${expected_sats}"
}

function prepare_accounts() {
    log_step "prepare wallets and auth keys"

    save_seed_and_unlock "${MAIN_CLI}"
    import_default_keys "${MAIN_CLI}"
    ${MAIN_CLI} account import_key -k "${USER_B_KEY}" -l rgbxUserB >/dev/null || true
    ${MAIN_CLI} send coins transfer -t "${USER_B_ADDR}" -a 100 -k "${GENESIS_KEY}" >/dev/null

    prepare_para_accounts
}

# Phase 5 DKG 修复（追加）：para 钱包 seed/解锁/AUTH 私钥导入。
# para 重启后钱包需要重新解锁，且 import 的 AUTH 账户需要重新导入（否则 TSS 拿不到 commit 私钥，
# submitMainChainTx 一直失败重试，BTC/RGB20 CrossChainInfo 建不出来）。
function prepare_para_accounts() {
    save_seed_and_unlock "${PARA1_CLI}" || true
    save_seed_and_unlock "${PARA2_CLI}" || true
    save_seed_and_unlock "${PARA3_CLI}" || true
    save_seed_and_unlock "${PARA4_CLI}" || true

    ${PARA1_CLI} account import_key -k "${AUTH_KEY1}" -l paraAuth1 >/dev/null || true
    ${PARA2_CLI} account import_key -k "${AUTH_KEY2}" -l paraAuth2 >/dev/null || true
    ${PARA3_CLI} account import_key -k "${AUTH_KEY3}" -l paraAuth3 >/dev/null || true
    ${PARA4_CLI} account import_key -k "${AUTH_KEY4}" -l paraAuth4 >/dev/null || true
}

function collect_peer_names_from_cli() {
    local cli="$1"
    ${cli} net peer | jq -r '[.. | objects | .name? | strings] | .[]' 2>/dev/null || true
}

function peer_count_from_cli() {
    local cli="$1"
    local peers
    peers=$(collect_peer_names_from_cli "${cli}" | sort | uniq | sed '/^$/d')
    echo "${peers}" | sed '/^$/d' | wc -l | xargs
}

function wait_para_dht_discovery() {
    log_step "wait para dht discovery"
    # Four nodes restarting together need longer than the old 30s budget: measured convergence on a
    # loaded machine is ~60s, and CI runners are slower than a developer laptop. A longer ceiling
    # does not weaken the check (it still fails when discovery never happens), it only stops the
    # result from depending on how busy the host is.
    local retries=120
    local i
    for ((i = 0; i < retries; i++)); do
        local count
        count=$(peer_count_from_cli "${PARA1_CLI}")
        # In a 4-para topology, para1 should discover at least the other 3 peers,
        if [ "${count}" -ge 4 ]; then
            log_step "dht ready: para1=${count} after ${i}s"
            return 0
        fi
        if (( i > 0 && i % 15 == 0 )); then
            log_step "dht discovery still waiting: para1=${count} peers after ${i}s"
        fi
        sleep 1
    done
    fail "dht peer discovery timeout; check p2p.dht and container network"
}

function discover_tss_peer_names() {
    local retries=30
    local i
    for ((i = 0; i < retries; i++)); do
        # All para nodes use the same tss peers config. Query from one node is enough.
        local peers
        peers=$(collect_peer_names_from_cli "${PARA1_CLI}" | sort | uniq | sed '/^$/d')
        local count
        count=$(echo "${peers}" | sed '/^$/d' | wc -l | xargs)
        if [ "${count}" -ge 4 ]; then
            echo "${peers}" | head -4 | paste -sd, -
            return 0
        fi
        sleep 1
    done
    return 1
}

function rewrite_tss_peers_only() {
    local toml_peers
    toml_peers=$(join_csv_as_toml_array "${TSS_PEERS}")
    local file
    for file in chain33.para1.toml chain33.para2.toml chain33.para3.toml chain33.para4.toml; do
        perl -i -pe "s/^peers=.*/peers=${toml_peers}/" "${ROOT_DIR}/${file}"
    done
}

# rewrite_rgb20_asset_id_only 把**运行期发行出来的**合约 id 回填进 4 个 para toml 的 contracts 块。
#
# 只改 contracts 块里那一行（`^assetId=`），不动别的字段；**4 个 para 都要改** —— 每个签名节点都用它做
# 独立校验（ValidateDepositConsignment 的合约身份检查），只配官方节点会让阈值签名根本凑不齐。
# 该行由 config_para_file 渲染（初始为空占位），这里只做替换；找不到就说明 toml 是旧版生成的，
# 直接失败（否则会静默留下一份 assetId 为空、把所有充值都拒掉的配置）。
function rewrite_rgb20_asset_id_only() {
    local asset_id="$1"
    assert_non_empty "${asset_id}" "rgb20 asset id empty"
    local file
    for file in chain33.para1.toml chain33.para2.toml chain33.para3.toml chain33.para4.toml; do
        if ! grep -q '^assetId=' "${ROOT_DIR}/${file}" 2>/dev/null; then
            fail "${file} has no 'assetId=' line in the rgb20 contracts block; regenerate the para tomls (init_env) before injecting the contract id"
        fi
        perl -i -pe "s|^assetId=.*|assetId=\"${asset_id}\"|" "${ROOT_DIR}/${file}"
    done
}

function copy_para_toml_into_container() {
    local svc="$1"
    local f="chain33.${svc}.toml"
    local cid
    cid=$(compose_cmd ps -q "${svc}" 2>/dev/null | head -1)
    assert_non_empty "${cid}" "no running container for ${svc}; copy ${f} skipped"
    docker cp "${ROOT_DIR}/${f}" "${cid}:/root/${f}"
}

function restart_para_nodes_with_new_toml() {
    log_step "push updated para toml into para1-4 and restart those services (main/btcd unchanged)"
    local svc
    for svc in para1 para2 para3 para4; do
        copy_para_toml_into_container "${svc}"
    done
    compose_cmd restart para1 para2 para3 para4
    sleep 3
}

# apply_rgb20_asset_id_and_restart 合约身份（#58）的 E2E 接线：回填 assetId → 推进容器 → 重启 para1-4
# → 等 CLI + 重新解锁账户。
#
# 为什么必须整组重启：桥在**启动时**读配置（neutrino client.initRgb20Adapter 把 contracts 映射进
# rgb20.Config），没有热加载；而 asset_id 只有合约发行之后才存在。所以只能"发行 → 回填 → 重启光客户端"，
# 与 init 阶段"改 TSS peers 后只重启 para"是同一套路（见 restart_para_nodes_with_new_toml）。
#
# 重启后要补的两件事（与 run_tests 里 init 阶段那次重启完全一致）：
#   ① 等 4 个 para 的 CLI 就绪；
#   ② 重新解锁钱包 + 重新 import AUTH 账户（para 重启后钱包上锁，TSS 拿不到 commit 私钥）。
# 第三步（等桥的 rgb20 HTTP 就绪）由调用方接着 wait_bridge_signing_ready：重启后桥要重跑启动流程，
# 而它的 rgb20 HTTP 在 dkgCompleted 之前不服务（DKG 结果与 refresh 材料都在 neutrino.db 里，重启通常
# 不必重算；但**不等**就等于把"桥还没起来"当成"桥坏了"——本 harness 踩过这个假失败）。
function apply_rgb20_asset_id_and_restart() {
    local asset_id="$1"
    log_step "rgb20 contract identity: inject contracts.assetId=${asset_id} into para1-4 and restart the light clients"
    rewrite_rgb20_asset_id_only "${asset_id}"
    restart_para_nodes_with_new_toml
    wait_cli_ready "${PARA1_CLI}"
    wait_cli_ready "${PARA2_CLI}"
    wait_cli_ready "${PARA3_CLI}"
    wait_cli_ready "${PARA4_CLI}"
    prepare_para_accounts
}

function apply_dynamic_tss_peers_and_restart() {
    if [ "${AUTO_DISCOVER_TSS_PEERS}" != "true" ]; then
        log_step "skip dynamic peer discovery; use static TSS_PEERS=${TSS_PEERS}"
        return 0
    fi

    wait_para_dht_discovery

    local discovered
    discovered=$(discover_tss_peer_names) || fail "failed to discover 4 peer names from net peer"
    TSS_PEERS="${discovered}"
    log_step "discovered TSS_PEERS=${TSS_PEERS}"

    log_step "rewrite TSS peers in para toml, copy into containers, restart para only"
    rewrite_tss_peers_only
    restart_para_nodes_with_new_toml
    wait_cli_ready "${PARA1_CLI}"
    wait_cli_ready "${PARA2_CLI}"
    wait_cli_ready "${PARA3_CLI}"
    wait_cli_ready "${PARA4_CLI}"
}

# Phase 5 DKG 修复：把"发现 TSS peers 写入 toml"与"重启 para"解耦。
# nodegroup approve 前重启 para 会让 TSS init 因 guardian 未就绪而挂起；
# 故先只把 DHT 发现的 peers 写进 para toml，等 nodegroup 就绪后再统一重启 para。
function prepare_para_tss_peers() {
    if [ "${AUTO_DISCOVER_TSS_PEERS}" != "true" ]; then
        log_step "skip dynamic peer discovery; use static TSS_PEERS=${TSS_PEERS}"
        return 0
    fi

    wait_para_dht_discovery

    local discovered
    discovered=$(discover_tss_peer_names) || fail "failed to discover 4 peer names from net peer"
    TSS_PEERS="${discovered}"
    log_step "discovered TSS_PEERS=${TSS_PEERS}"

    log_step "rewrite TSS peers in para toml (no restart yet)"
    rewrite_tss_peers_only
}

# Phase 5 DKG 修复（核心）：把环境初始化（含 DKG）独立成一个阶段，与测试用例分离。
#   1. 主链 setup para nodegroup（apply+approve）——para 链 paracross fork 高度已与主链(local)对齐，
#      nodegroup apply/approve 在 para 链重放成功（见 config_para_file 的 fork 修复）；
#   2. 重启 para 节点——让 TSS init 重跑：para 初次启动时 nodegroup 尚未 approve，
#      CommitDKG 提交被 para 链 rgbx 拒绝（ErrGetGuardianNodeAddress）后无限重试挂起；
#      重启后 nodegroup 已就绪，DKG keygen 在 4 节点间重开并提交成功；
#   3. 重启后 para 钱包重新上锁，须再次解锁（save_seed_and_unlock），否则 TSS 拿不到 commit 私钥，
#      submitMainChainTx 一直失败重试（这是"init 完成但 BTC getCrossChainInfo 为空"的又一阻塞点）；
#   4. 等主链 BTC CrossChainInfo.tssAddress 落地（4 个 guardian 均提交 CommitDKG 后创建）。
# 这样 compose up 即"环境就绪"，测试阶段只跑用例、不碰初始化时序。
function init_chain33_dkg() {
    log_step "chain33 DKG init phase: nodegroup -> restart para(TSS re-init) -> unlock -> wait DKG commit"

    wait_cli_ready "${MAIN_CLI}"
    setup_para_nodegroup_on_main

    # 等 para RPC ready 再准备账户（wallet seed/import key 依赖 para 已启动，过早执行会静默失败）。
    wait_cli_ready "${PARA1_CLI}"
    wait_cli_ready "${PARA2_CLI}"
    wait_cli_ready "${PARA3_CLI}"
    wait_cli_ready "${PARA4_CLI}"
    # 钱包/账户就绪：TSS 提交 CommitDKG 需要钱包私钥（AUTH 地址），para 共识 fetchPriKey 也依赖解锁钱包。
    prepare_accounts

    # 重启 para（push 最新 toml + restart）：TSS init 重跑，nodegroup 已就绪可提交 DKG。
    restart_para_nodes_with_new_toml
    wait_cli_ready "${PARA1_CLI}"
    wait_cli_ready "${PARA2_CLI}"
    wait_cli_ready "${PARA3_CLI}"
    wait_cli_ready "${PARA4_CLI}"

    # 重启后 para 钱包重新上锁：再次解锁 para1-4（TSS 提交 CommitDKG / para 共识 fetchPriKey 都需要钱包私钥）。
    save_seed_and_unlock "${PARA1_CLI}" || true
    save_seed_and_unlock "${PARA2_CLI}" || true
    save_seed_and_unlock "${PARA3_CLI}" || true
    save_seed_and_unlock "${PARA4_CLI}" || true

    # 等主链 DKG 落地（4 个 guardian 均提交 CommitDKG 后创建 CrossChainInfo）。
    wait_auto_dkg_commit
    log_step "chain33 DKG init done"
}

# 主链上已有的 nodegroup addrs（逗号分隔）；查询失败（如链上还没有 nodegroup）返回非 0。
function nodegroup_addrs_on_main() {
    set +e
    local out
    out=$(${MAIN_CLI} para nodegroup addrs --paraName="${PARA_TITLE}" 2>/dev/null)
    local rc=$?
    set -e
    if [ "${rc}" -ne 0 ]; then
        return 1
    fi
    echo "${out}" | jq -r '.value // empty'
}

function setup_para_nodegroup_on_main() {
    log_step "setup para nodegroup on main chain"

    # 幂等前置检查（本 harness 可重入的前提）：链上已有 nodegroup 时**跳过 apply/approve**。
    # 否则第二次 run 的 apply 会回执 ErrParaNodesExisted、随后的 approve 又因找不到本次 apply
    # 记录而失败 ⇒ 在保留环境上无法原地续跑。而"保留环境"正是必需项：btcd 的 regtest 链
    # 不能重建（见 start_env），想连续跑就必须能对同一条链重跑。
    local existing_addrs existing_cnt
    existing_addrs=$(nodegroup_addrs_on_main) || existing_addrs=""
    existing_cnt=$(echo "${existing_addrs}" | tr ',' '\n' | sed '/^$/d' | wc -l | xargs)
    if [ "${existing_cnt}" -ge 1 ]; then
        log_step "nodegroup already exists on main chain (${existing_cnt} addrs), skip apply/approve (existing)"
        ${MAIN_CLI} para nodegroup addrs --paraName="${PARA_TITLE}"
        return 0
    fi

    ${MAIN_CLI} send coins transfer -t "${AUTH_ADDR1}" -a 100 -k "${GENESIS_KEY}" >/dev/null
    ${MAIN_CLI} send coins transfer -t "${AUTH_ADDR2}" -a 100 -k "${GENESIS_KEY}" >/dev/null
    ${MAIN_CLI} send coins transfer -t "${AUTH_ADDR3}" -a 100 -k "${GENESIS_KEY}" >/dev/null
    ${MAIN_CLI} send coins transfer -t "${AUTH_ADDR4}" -a 100 -k "${GENESIS_KEY}" >/dev/null

    ${MAIN_CLI} send coins send_exec -e paracross -a 20 -k "${AUTH_KEY1}" >/dev/null
    ${MAIN_CLI} send coins send_exec -e paracross -a 20 -k "${AUTH_KEY2}" >/dev/null
    ${MAIN_CLI} send coins send_exec -e paracross -a 20 -k "${AUTH_KEY3}" >/dev/null
    ${MAIN_CLI} send coins send_exec -e paracross -a 20 -k "${AUTH_KEY4}" >/dev/null

    local addrs="${AUTH_ADDR1},${AUTH_ADDR2},${AUTH_ADDR3},${AUTH_ADDR4}"
    local apply_hash
    apply_hash=$(${MAIN_CLI} send para nodegroup apply --paraName="${PARA_TITLE}" -a "${addrs}" -c 5 -k "${AUTH_KEY1}")
    assert_length "${apply_hash}" 66
    tx_wait "${MAIN_CLI}" "${apply_hash}"

    local approve_hash
    approve_hash=$(${MAIN_CLI} send para nodegroup approve --paraName="${PARA_TITLE}" -i "${apply_hash}" -c 5 -k "${AUTH_KEY1}")
    assert_length "${approve_hash}" 66
    tx_wait "${MAIN_CLI}" "${approve_hash}"
    ${MAIN_CLI} para nodegroup addrs --paraName="${PARA_TITLE}"
}

function wait_para_nodegroup_ready() {
    # Phase 5 DKG 修复：para 侧 nodegroup 需同步主链后才可查。
    # para 初次 TSS init 在 nodegroup approve 前已失败并挂起重试，此时 para 链可能停在旧高度，
    # 重启 para 重新同步后此轮询才能通过（作为 DKG 提交前置校验）。
    log_step "wait para nodegroup visible on para chain (para1)"
    local retries=120
    local i
    for ((i = 0; i < retries; i++)); do
        local addrs
        addrs=$(${PARA1_CLI} para nodegroup addrs --paraName="${PARA_TITLE}" 2>/dev/null | jq -r '.value // empty')
        local cnt
        cnt=$(echo "${addrs}" | tr ',' '\n' | sed '/^$/d' | wc -l | xargs)
        if [ "${cnt}" -ge 4 ]; then
            log_step "para nodegroup ready on para chain: ${addrs}"
            return 0
        fi
        sleep 2
    done
    fail "para nodegroup not visible on para chain within timeout"
}

function ensure_btc_crosschain_prerequisite() {
    log_step "check BTC cross-chain prerequisite only (no mint bootstrap)"
    local info
    set +e
    info=$(${MAIN_CLI} rgbx getCrossChainInfo -s "${MINT_SYMBOL}" 2>/dev/null)
    local rc=$?
    set -e
    # 双保险：既看退出码（chain33 PR#1373 之后 CLI 会在 RPC 失败时非零退出），
    # 也校验输出内容 —— 更老的 CLI 在 RPC 失败时退出码仍为 0，只看 rc 会误判为"就绪"。
    if [ "${rc}" -ne 0 ] ||
        ! echo "${info}" | jq -e '(.assetSymbol // "") != ""' >/dev/null 2>&1; then
        fail "BTC cross-chain info not ready; please pre-configure rgbx BTC asset and cross-chain metadata before running this CI"
    fi
    local symbol
    symbol=$(echo "${info}" | jq -r '.assetSymbol')
    if [ -z "${symbol}" ]; then
        fail "BTC cross-chain info missing; this test does not create asset via mint"
    fi
}

function wait_auto_dkg_commit() {
    log_step "wait auto DKG commit by neutrino+tss"
    # 慢环境（neutrino+tss 协同提交）偶发超过 60s。本分支场景更多、单套环境更重，
    # 取两侧较大的值（180 次 × 2s）。
    local retries=180
    local i
    local info
    for ((i = 0; i < retries; i++)); do
        set +e
        local info
        info=$(${MAIN_CLI} rgbx getCrossChainInfo -s "${MINT_SYMBOL}" 2>/dev/null)
        local rc=$?
        set -e
        # 双保险：退出码 + 输出内容（老 CLI 在 RPC 失败时退出码仍为 0）
        if [ "${rc}" -eq 0 ] &&
            echo "${info}" | jq -e '(.tssAddress // "") != ""' >/dev/null 2>&1; then
            local tss_addr
            tss_addr=$(echo "${info}" | jq -r '.tssAddress')
            log_step "auto DKG done, tssAddress=${tss_addr}"
            return 0
        fi
        sleep 1
    done
    fail "auto DKG commit timeout"
}

function scenario_para_health() {
    log_step "scenario: 4 para nodes sync and network health"
    ${PARA1_CLI} net is_sync >/dev/null
    ${PARA2_CLI} net is_sync >/dev/null
    ${PARA3_CLI} net is_sync >/dev/null
    ${PARA4_CLI} net is_sync >/dev/null
}

function scenario_native_asset_mint() {
    log_step "scenario: native asset mint with btc spending confirm"

    # 1. Get a mature coinbase UTXO
    local utxo
    utxo=$(build_mature_coinbase_utxo 0)
    assert_non_empty "${utxo}" "native mint funding utxo empty"

    local utxo_txid
    local utxo_vout
    local utxo_amount
    local utxo_pkscript
    utxo_txid=$(echo "${utxo}" | cut -d: -f1)
    utxo_vout=$(echo "${utxo}" | cut -d: -f2)
    utxo_amount=$(echo "${utxo}" | cut -d: -f3)
    utxo_pkscript=$(echo "${utxo}" | cut -d: -f4)
    assert_non_empty "${utxo_txid}" "native mint utxo txid empty"
    assert_non_empty "${utxo_pkscript}" "native mint utxo pkscript empty"

    # genesis_out format for mint: hash:index:pkScript
    local genesis_out="${utxo_txid}:${utxo_vout}:${utxo_pkscript}"

    # Verify chain33 is producing blocks before mint
    local pre_height
    pre_height=$(${MAIN_CLI} block last_header | jq '.height')
    log_step "chain33 height before mint: ${pre_height}"

    # 2. Mint a native asset on chain33 with the genesis UTXO
    local mint_hash
    local mint_rc
    local mint_stdout
    mint_stdout=$(${MAIN_CLI} send rgbx mint -s NATIVE1 -a 10000 -p 8 -o "${genesis_out}" -m "6e6174697665316d657461" -k "${GENESIS_KEY}" 2>/tmp/mint_stderr.$$)
    mint_rc=$?
    mint_hash="${mint_stdout}"
    if [ ${mint_rc} -ne 0 ] || [ -z "${mint_hash}" ] || [ ${#mint_hash} -lt 64 ]; then
        log_step "mint send stderr: $(head -5 /tmp/mint_stderr.$$ 2>/dev/null)"
        rm -f /tmp/mint_stderr.$$
        fail "native mint send failed, rc=${mint_rc}, hash=${mint_hash}"
    fi
    rm -f /tmp/mint_stderr.$$

    # Wait for mint tx to be confirmed on chain33
    # send command already waits for the tx to be committed in a block
    local post_height
    post_height=$(${MAIN_CLI} block last_header | jq '.height')
    log_step "mint tx hash: ${mint_hash}, height after mint: ${post_height}"

    # 3. Get the full mint tx hash from chain33 for OP_RETURN commitment
    # The send output gives us the chain33 tx hash hex (may contain 0x prefix)
    local mint_tx_hash_hex="${mint_hash}"
    mint_tx_hash_hex="${mint_tx_hash_hex#0x}"

    # 4. Construct, sign, and broadcast BTC spending transaction using btcMintSpend
    local fee=1000
    local spend_amount=$((utxo_amount - fee))
    if [ "${spend_amount}" -le 0 ]; then
        fail "native mint insufficient utxo amount=${utxo_amount}, fee=${fee}"
    fi

    local spend_txid
    spend_txid=$(compose_cmd exec -T main /root/chain33-cli rgbx btcMintSpend \
        --net "${BTC_NETWORK}" \
        --rpcHost "${BTC_RPC_ADDR}" \
        --rpcUser "${BTCD_RPC_USER}" \
        --rpcPass "${BTCD_RPC_PASS}" \
        --disableTLS=false \
        --rpcCertFile "${BTCD_RPC_CERT_IN_CONTAINER}" \
        --wif "${BTC_FUNDING_WIF}" \
        --utxo "${utxo}" \
        --destAddress "${BTCD_MINING_ADDR}" \
        --opReturnData "${mint_tx_hash_hex}" \
        --fee "${fee}")
    assert_non_empty "${spend_txid}" "native mint btcMintSpend failed"

    # Mine BTC blocks for confirmations (neutrino uses blockConfirmations=1)
    mine_btcd_blocks 2

    # 5. Wait for the neutrino service to detect the UTXO spend and submit a confirm tx
    log_step "wait for neutrino to confirm native asset mint (NATIVE1)"
    local retries=60
    local i
    for ((i = 0; i < retries; i++)); do
        set +e
        local asset_info
        asset_info=$(${MAIN_CLI} rgbx getAsset -s NATIVE1 2>/dev/null)
        local rc=$?
        set -e
        if [ "${rc}" -eq 0 ]; then
            local symbol
            symbol=$(echo "${asset_info}" | jq -r '.symbol // empty')
            if [ "${symbol}" = "NATIVE1" ]; then
                local total_amount
                total_amount=$(echo "${asset_info}" | jq -r '.totalAmount // 0')
                log_step "native asset NATIVE1 created, totalAmount=${total_amount}"
                # 导出给 testcase.sh 的重复确认负例用（E14：同一笔确认提交两次必须被去重拒绝）。
                # 只做记录，不改变本场景的任何判定。
                # shellcheck disable=SC2034
                # testcase.sh's E14 scenario reads NATIVE_MINT_TX_HASH after sourcing.
                NATIVE_MINT_TX_HASH="${mint_hash}"
                return 0
            fi
        fi
        mine_btcd_blocks 1
        sleep 2
    done

    fail "native asset NATIVE1 not created after timeout"
}

function ensure_btcd_network_consistency() {
    if [ "${BTC_NETWORK}" != "regtest" ]; then
        fail "unsupported BTC_NETWORK=${BTC_NETWORK}; this CI uses btcd --regtest only"
    fi
}

# =====================================================================
# RGB20 E2E helpers (Phase 5)
# =====================================================================


function bootstrap_dkg_env() {
    # ===== 环境初始化（保留）：chain33 主链 + 4 para TSS + btcd + DKG =====
    ensure_btcd_network_consistency
    prepare_btcd_mining_identity
    wait_btcd_ready
    scenario_para_health
    setup_para_nodegroup_on_main

    # Phase 5 DKG 修复（追加，不改原有流程）：nodegroup 建立后 para 需要重启一次，
    # 让 TSS init 重跑（para 初次启动时 nodegroup 尚未 approve，CommitDKG 提交被拒后无限重试挂起）；
    # 重启后 nodegroup 已就绪、fork 高度已对齐，DKG 可提交成功。重启后钱包重新上锁，须再解锁。
    restart_para_nodes_with_new_toml
    wait_cli_ready "${PARA1_CLI}"
    wait_cli_ready "${PARA2_CLI}"
    wait_cli_ready "${PARA3_CLI}"
    wait_cli_ready "${PARA4_CLI}"
    # 重启后 para 钱包重新上锁 + AUTH 账户需重新导入，否则 TSS 拿不到 commit 私钥。
    prepare_para_accounts

    wait_auto_dkg_commit
}

function run_tests() {
    bootstrap_dkg_env

    # ===== 测试入口（testcase.sh）：屏蔽旧 BTC + RGB20 全部（env/充值/提现/smoke）=====
    # 旧 BTC 功能用例已屏蔽（函数定义在 scripts/btc_test.sh，入口见 testcase.sh）。
    source "${ROOT_DIR}/testcase.sh"
    testcase_entry
}

function run_native_tests() {
    ensure_btcd_network_consistency
    prepare_btcd_mining_identity
    wait_btcd_ready
    scenario_para_health
    setup_para_nodegroup_on_main
    wait_auto_dkg_commit

    # Mine BTC blocks so build_mature_coinbase_utxo can find a mature coinbase
    mine_btcd_blocks 101
    scenario_native_asset_mint
}

function print_logs_hint() {
    log_step "collect logs with: ${COMPOSE_BIN} logs --tail=200"
    log_step "neutrino peer endpoint: ${BTC_P2P_ADDR}"
    log_step "neutrino rpc endpoint: ${BTC_RPC_ADDR}"
    log_step "for neutrino config: netName=${BTC_NETWORK}, connectPeers=[\"${BTC_P2P_ADDR}\"], btcRPC.host=\"${BTC_RPC_ADDR}\", btcRPC.disableTLS=false"
    log_step "TSS roles: para1 official(rank=0), para2-4 validators(rank=1), threshold=${TSS_THRESHOLD}"
}

function do_up_only() {
    ensure_btcd_network_consistency
    mkdir -p "${ROOT_DIR}/btcd-data"
    init_env
    # 快照（必须在下面任何 compose 命令之前）：留到 start_env 判"btcd 容器没了但链数据还在"。
    CHAIN33_VOLUME_PREEXISTED=$(chain33_state_volume_preexists)
    prepare_btcd_mining_identity
    start_env
    wait_btcd_ready
    apply_dynamic_tss_peers_and_restart
    prepare_accounts
}

function do_run_all() {
    do_up_only
    run_tests
    print_logs_hint
}

function run_evm_env() {
    # One-click EVM prerequisite setup for `./docker-compose.sh env`. It requires no P2WSH/BTC
    # deposit or user asset transfer; do_env_only calls it after run_rgb20_env so both BTC and
    # RGB20 CrossChainInfo precision (including XRGB20_USDT, backfilled by the RGB20 bridge)
    # are ready before deploying/reusing the wrappers. Safe to re-run (reuses registered
    # wrappers and keeps existing gas balance).
    log_step "EVM env: ensure ethrpc, gas coin, wrapper registry and read-only views"
    EVM_WRAPPER_DEPLOYED=""
    local url="${EVM_ETHRPC_URL}"
    local i ready=false
    for ((i = 0; i < 60; i++)); do
        if curl -s -m 2 -X POST "${url}" -H 'Content-Type: application/json' \
            -d '{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}' 2>/dev/null |
            jq -e '.result' >/dev/null 2>&1; then
            ready=true
            break
        fi
        sleep 1
    done
    [ "${ready}" = "true" ] || fail "EVM ethrpc not ready at ${url}"
    log_step "  ethrpc ready: ${url}"

    evm_fund_account "${EVM_ACCOUNT_ADDR}" "EVM_ACCOUNT"

    local symbol source_symbol precision info wrapper dec supply bal
    for symbol in ${EVM_WRAPPER_SYMBOLS}; do
        source_symbol="${symbol#X}"
        precision=""
        for ((i = 0; i < 60; i++)); do
            info=$(${MAIN_CLI} rgbx getCrossChainInfo -s "${source_symbol}" 2>/dev/null) || true
            precision=$(echo "${info}" | jq -r '.precision // empty' 2>/dev/null) || precision=""
            if [ -n "${precision}" ] && [ "${precision}" != "4294967295" ] && [ "${precision}" -gt 0 ] 2>/dev/null; then
                break
            fi
            precision=""
            sleep 1
        done
        [ -n "${precision}" ] || fail "EVM env: CrossChainInfo precision not ready for ${source_symbol} (wrapped ${symbol})"

        wrapper=$(evm_query_wrapper "${symbol}")
        if [ -n "${wrapper}" ]; then
            wrapper=$(evm_addr_clean "${wrapper}")
            log_step "  reusing registered wrapper ${symbol}=${wrapper}"
        else
            wrapper=$(evm_deploy_wrapper "${EVM_ACCOUNT_KEY}" "${symbol}")
            log_step "  deployed wrapper ${symbol}=${wrapper}"
        fi
        assert_eq "$(evm_addr_clean "$(evm_query_wrapper "${symbol}")")" "${wrapper}" \
            "EVM env: registry lookup for ${symbol}"
        dec=$(evm_wrapper_decimals "${wrapper}")
        assert_eq "${dec}" "${precision}" "EVM env: wrapper decimals for ${symbol}"
        supply=$(evm_wrapper_total_supply_units "${wrapper}")
        [[ "${supply}" =~ ^[0-9]+$ ]] || fail "EVM env: invalid totalSupply '${supply}' for ${symbol}"
        bal=$(evm_wrapper_balance_units "${wrapper}" "${EVM_ACCOUNT_ADDR}")
        [[ "${bal}" =~ ^[0-9]+$ ]] || fail "EVM env: invalid balanceOf '${bal}' for ${symbol}"
        EVM_WRAPPER_DEPLOYED="${EVM_WRAPPER_DEPLOYED}${symbol}=${wrapper}"$'\n'
        log_step "  wrapper ${symbol}=${wrapper} decimals=${dec} totalSupply=${supply} balanceOf(${EVM_ACCOUNT_ADDR})=${bal}"
    done
    log_step "EVM env ready: ethrpc=${url}, wrappers=$(echo "${EVM_WRAPPER_DEPLOYED}" | tr '\n' ' ')"
}

function print_env_access_hint() {
    local evm_chain_id
    evm_chain_id=$(grep -m1 '^evmChainID=' "${ROOT_DIR}/chain33.test.toml" 2>/dev/null | cut -d= -f2 | tr -d ' \r"') || true
    [ -n "${evm_chain_id}" ] || evm_chain_id=2998
    log_step "chain33 main JSON-RPC: http://127.0.0.1:8801 (chain title ${PARA_TITLE})"
    log_step "RGB20 gateway: http://127.0.0.1:${RGB20_GATEWAY_PORT}, bearer token=${RGB20_GATEWAY_TOKEN}"
    log_step "rgb-sidecar gRPC: 127.0.0.1:50061, test HTTP: http://127.0.0.1:50064"
    log_step "btcd regtest RPC: ${HOST_BTC_RPC_ADDR} (user ${BTCD_RPC_USER} / pass ${BTCD_RPC_PASS}), rpc.cert: ${ROOT_DIR}/btcd-data/rpc.cert"
    log_step "RGB20 asset id: ${RGB20_ASSET_ID:-}"
    log_step "EVM ethrpc (MetaMask/demo): ${EVM_ETHRPC_URL} (chainId ${evm_chain_id})"
    if [ -n "${EVM_WRAPPER_DEPLOYED:-}" ]; then
        local wrapper_line
        while IFS= read -r wrapper_line; do
            [ -n "${wrapper_line}" ] && log_step "EVM wrapper: ${wrapper_line}"
        done <<< "${EVM_WRAPPER_DEPLOYED}"
    fi
    log_step "no testcases were executed; for a demo config see plugin/dapp/rgbx/cmd/ci/signet/demo/README.md (use EVM rpcUrl http://127.0.0.1:8545, chainId ${evm_chain_id}, and the wrapper addresses above)"
}

function do_env_only() {
    do_up_only
    bootstrap_dkg_env
    source "${ROOT_DIR}/testcase.sh"
    # RGB20 env backfills XRGB20_USDT CrossChainInfo precision (no BTC deposit or user
    # transfer); run_evm_env then deploys/reuses both XBTC and XRGB20_USDT wrappers from the
    # superManager key. Full transfer/withdraw scenario remains E2E-only.
    run_rgb20_env
    run_evm_env
    print_env_access_hint
}

function do_down() {
    compose_cmd down --remove-orphans
}

# 一次性全量清空：删容器 + 删卷（main/para/DKG、btcd 链），下次 up 从零重建。
# 用于 btcd 清链等导致 chain33 头链与 BTC 链错位、无法原地恢复的场景 —— 只要 btcd 被重建或
# 重启（含 down 后 up、容器 stop 后 start、镜像/配置变更导致的重建），regtest 链就回到 genesis，
# chain33 已提交的旧链 BTC 头必然错位，这是**唯一**的恢复路径。
# 反过来：想连续跑 run 就不要碰 btcd 容器（见 start_env 的说明）。
function do_reset() {
    log_step "reset: remove containers AND volumes (DKG/chain state will be rebuilt on next up)"
    compose_cmd down -v --remove-orphans
}

case "${ACTION}" in
run)
    do_run_all
    ;;
native)
    do_up_only
    run_native_tests
    print_logs_hint
    ;;
all)
    # `all` 与 `run` 等价：run_tests 已包含 scenario_native_asset_mint
    do_run_all
    ;;
up)
    do_up_only
    ;;
env)
    do_env_only
    ;;
init)
    init_env
    ;;
config)
    prepare_accounts
    ;;
test)
    run_tests
    ;;
down)
    do_down
    ;;
reset)
    do_reset
    ;;
*)
    fail "unknown action: ${ACTION}"
    ;;
esac
