#!/usr/bin/env bash
# run.sh — dedicated RGB-bridge test environment on an external Bitcoin node (signet).
#
# This harness is intentionally separate from the regtest CI harness in the parent directory:
#   compose project  rgbx-signet      containers  signet-*      ports  28xxx
# It never mines: every regtest "mine N blocks" becomes "wait until the public chain advances".
#
# Phases (run in order; a failure stops the run):
#   up       render configs, build images, start main+para1..4+gateway, run DKG, snapshot state
#   phase0   stack/DKG checks, chain33 basics, sidecar gRPC health, deposit-address derivation
#            (no BTC transaction is broadcast)
#   phase1   fund the TSS address, issue the RGB asset, minimal BTC deposit + BTC withdrawal
#   phase2   RGB (USDT) deposit + withdrawal
#   phase3   the combined cross-chain flow (BTC deposit -> RGB deposit -> BTC withdraw -> RGB withdraw)
#   phase4   on-chain bridge governance: apply/approve through autonomy (main chain), asymmetric
#            timelock, pause/limits enforcement, RGB20 withdrawal fee + fee-rate cap
#   all      up + phase0 + phase1 + phase2 + phase3 + phase4
#   phase1-btc   stage-one BTC-only profile (SIGNET_PROFILE=phase1): up + phase0 + phase1 with
#            no gateway/sidecar, no rgb20 config section, depositSource=watch and BTC-only
#            governance before the deposit/withdraw flow
#   seed     install the neutrino header seed into empty para volumes / refresh it from a synced node
#   status | down | reset
#   monitoring up|down|check   opt-in Prometheus/Alertmanager/Pushgateway/Grafana side-car for this
#            stack (never started by `all` or a phase; `check` also smokes the gateway metrics)
#
# Usage:
#   cp .env.example .env && $EDITOR .env   # real values only ever live in .env / runtime.env
#   ./run.sh all                           # full RGB regression (also the default profile)
#   ./run.sh phase1-btc                    # BTC-only stage-one shape (SIGNET_PROFILE=phase1)
set -euo pipefail

ENV_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO_ROOT="$(cd "$ENV_DIR/../../../../../.." && pwd)"
cd "$ENV_DIR"

if [ -f "$ENV_DIR/.env" ]; then
    set -a
    # shellcheck disable=SC1091
    . "$ENV_DIR/.env"
    set +a
fi
if [ -f "$ENV_DIR/runtime.env" ]; then
    set -a
    # shellcheck disable=SC1091
    . "$ENV_DIR/runtime.env"
    set +a
fi

# ----- profile (deployment shape) -----
# rgb (default): full RGB bridge stack (main + para1..4 + gateway + sidecar), phase0..4.
# phase1: stage-one production shape — BTC cross-chain only (XBTC): no sidecar, no gateway, no
#   [rpc.sub.light.neutrino.rgb20] section, deposit discovery defaults to the neutrino wallet
#   "watch" mode. `./run.sh phase1-btc` (or `SIGNET_PROFILE=phase1 ./run.sh ...`) selects it.
ACTION="${1:-all}"
_profile="${SIGNET_PROFILE:-}"
if [ "$ACTION" = "phase1-btc" ]; then
    case "$_profile" in
    "" | phase1 | btc | phase1-btc) _profile="phase1" ;;
    *)
        echo "ERROR: phase1-btc conflicts with SIGNET_PROFILE=${SIGNET_PROFILE}" >&2
        exit 1
        ;;
    esac
fi
case "$_profile" in
"" | rgb | full | all) SIGNET_PROFILE="rgb" ;;
phase1 | btc | phase1-btc) SIGNET_PROFILE="phase1" ;;
*)
    echo "ERROR: unknown SIGNET_PROFILE=${_profile} (use rgb or phase1)" >&2
    exit 1
    ;;
esac
export SIGNET_PROFILE
rgb_enabled() { [ "$SIGNET_PROFILE" = "rgb" ]; }

# ----- defaults (deployment-specific values must come from .env) -----
export COMPOSE_PROJECT_NAME="${COMPOSE_PROJECT_NAME:-rgbx-signet}"
case "$(uname -m)" in
arm64 | aarch64) _host_platform="linux/arm64" ;;
*) _host_platform="linux/amd64" ;;
esac
set -a
SIGNET_PLATFORM="${SIGNET_PLATFORM:-$_host_platform}"
case "$SIGNET_PLATFORM" in
*arm64*) _host_arch="arm64" ;;
*amd64*) _host_arch="amd64" ;;
*) _host_arch="$(cd "$REPO_ROOT" && go env GOARCH)" ;;
esac
SIGNET_GOARCH="${SIGNET_GOARCH:-$_host_arch}"
SIGNET_BTC_NETWORK="${SIGNET_BTC_NETWORK:-signet}"
# btcwallet scan baseline (RFC3339). Production requires the unified deployment start time;
# on signet each fresh stack is deployed when `up`/`render` runs, so default to that moment.
SIGNET_BTC_WALLET_BIRTHDAY="${SIGNET_BTC_WALLET_BIRTHDAY:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}"
# Optional deploy-time config simulation (rendered into the main chain33.test.toml only).
# BTC checkpoint anchor: both vars set together or both empty (empty omits the fields).
SIGNET_BTC_CHECKPOINT_HEIGHT="${SIGNET_BTC_CHECKPOINT_HEIGHT:-}"
SIGNET_BTC_CHECKPOINT_HASH="${SIGNET_BTC_CHECKPOINT_HASH:-}"
# Main-chain fork activation height for rgbx/lightclient: empty or 0 renders no [fork.sub.*]
# tables (current behavior); a positive height renders the fork block (see render_configs).
SIGNET_MAIN_FORK_ENABLE_HEIGHT="${SIGNET_MAIN_FORK_ENABLE_HEIGHT:-}"
# Pre-fork observation window (seconds; default 60, 0 disables): after the para restart the TSS
# nodes must wait healthy on the fork gate before `up` nudges the solo main chain to the fork
# height (see observe_para_prefork_wait).
SIGNET_MAIN_FORK_HOLD_SECONDS="${SIGNET_MAIN_FORK_HOLD_SECONDS:-60}"
SIGNET_SIDECAR_AUTH_TOKEN="${SIGNET_SIDECAR_AUTH_TOKEN:-}"
RGB_SIDECAR_AUTH_TOKEN="${SIGNET_SIDECAR_AUTH_TOKEN}"
SIGNET_BTC_RPC_CERT_IN_CONTAINER="${SIGNET_BTC_RPC_CERT_IN_CONTAINER:-/btcd/rpc.cert}"
SIGNET_BTC_RPC_HOST_LOCAL="${SIGNET_BTC_RPC_HOST_LOCAL:-127.0.0.1:28443}"
SIGNET_BTC_P2P_HOST="${SIGNET_BTC_P2P_HOST:-host.docker.internal:28444}"
SIGNET_BTC_P2P_DNS="${SIGNET_BTC_P2P_DNS:-host.docker.internal}"
SIGNET_GATEWAY_PORT="${SIGNET_GATEWAY_PORT:-28080}"
SIGNET_MAIN_JRPC_PORT="${SIGNET_MAIN_JRPC_PORT:-28801}"
SIGNET_MAIN_GRPC_PORT="${SIGNET_MAIN_GRPC_PORT:-28802}"
SIGNET_SIDECAR_GRPC_PORT="${SIGNET_SIDECAR_GRPC_PORT:-28061}"
SIGNET_SIDECAR_TEST_PORT="${SIGNET_SIDECAR_TEST_PORT:-28064}"
SIGNET_SIDECAR_DATA_DIR="${SIGNET_SIDECAR_DATA_DIR:-$ENV_DIR/data/sidecar}"
SIGNET_SIDECAR_IMAGE="${SIGNET_SIDECAR_IMAGE:-rgbx-signet-rgb-sidecar:local}"
# Neutrino header seed: block_headers.bin + reg_filter_headers.bin + seed.json. It saves the
# hours-long header/filter download after a reset; neutrino.db/btcwallet.db are never seeded.
SIGNET_NEUTRINO_SEED_DIR="${SIGNET_NEUTRINO_SEED_DIR:-$ENV_DIR/data/neutrino-seed}"
SIGNET_SEED_IMAGE="${SIGNET_SEED_IMAGE:-alpine:3.20}"
# Volume names and the network tip bound are overridable so the seed paths can be exercised on a
# throwaway volume without a synced signet node.
SIGNET_SEED_VOLUMES="${SIGNET_SEED_VOLUMES:-}"
SIGNET_SEED_REFRESH_VOLUME="${SIGNET_SEED_REFRESH_VOLUME:-}"
SIGNET_SEED_NETWORK_TIP="${SIGNET_SEED_NETWORK_TIP:-}"
SIGNET_RGB20_SYMBOL="${SIGNET_RGB20_SYMBOL:-RGB20_USDT}"
SIGNET_SIDECAR_SYMBOL="${SIGNET_SIDECAR_SYMBOL:-USDT}"
SIGNET_RGB20_PRECISION="${SIGNET_RGB20_PRECISION:-8}"
SIGNET_BTC_DEPOSIT_SATS="${SIGNET_BTC_DEPOSIT_SATS:-1500}"
SIGNET_BTC_WITHDRAW_SATS="${SIGNET_BTC_WITHDRAW_SATS:-1000}"
SIGNET_BTC_MIN_FEE_SATS="${SIGNET_BTC_MIN_FEE_SATS:-500}"
SIGNET_BTC_WITHDRAW_FEE_RATE="${SIGNET_BTC_WITHDRAW_FEE_RATE:-1}"
# Two TSS funding outputs (RGB genesis seal + plain BTC fee pool). The phase2/phase3 carrier
# withdrawals spend several fee UTXOs, so 3000 sats per output leaves the pool short; 10000
# matches .env.example.
SIGNET_TSS_FUND_OUTPUTS="${SIGNET_TSS_FUND_OUTPUTS:-10000,10000}"
SIGNET_RGB_DEPOSIT_UNITS="${SIGNET_RGB_DEPOSIT_UNITS:-100000}"
SIGNET_RGB_WITHDRAW_UNITS="${SIGNET_RGB_WITHDRAW_UNITS:-50000}"
# Signet blocks average ten minutes but gaps over twenty are normal; a shorter wait turns a
# quiet chain into a phase failure instead of waiting for the next block.
SIGNET_WAIT_BLOCK_TIMEOUT_SEC="${SIGNET_WAIT_BLOCK_TIMEOUT_SEC:-1800}"
# Deposit discovery mode. rgb profile: btcd address index instead of the neutrino wallet notify
# stream (the notify stream can stall — upstream neutrino issue — and then miss deposits forever,
# while the address index scan is an independent poll). phase1 profile: neutrino wallet "watch"
# mode (scripts imported into btcwallet, deposits seen from wallet notifications). An explicit
# SIGNET_DEPOSIT_SOURCE (environment or .env) always wins.
if [ -z "${SIGNET_DEPOSIT_SOURCE:-}" ]; then
    if rgb_enabled; then SIGNET_DEPOSIT_SOURCE="addrindex"; else SIGNET_DEPOSIT_SOURCE="watch"; fi
fi
SIGNET_DEPOSIT_POLL_INTERVAL="${SIGNET_DEPOSIT_POLL_INTERVAL:-10s}"
# A tunnel reconnect takes seconds; abort only after this much continuous RPC downtime. This is
# the per-outage tolerance for await_btc_rpc, wait_header_sync and wait_block.sh --rpc-grace.
SIGNET_RPC_OUTAGE_GRACE_SEC="${SIGNET_RPC_OUTAGE_GRACE_SEC:-900}"
# Optional self-healing tunnel. When SIGNET_TUNNEL_SSH (user@host) is set, await_btc_rpc starts
# and restarts the two loopback forwards itself and cleans up only its own process. Leave both
# empty to keep managing the tunnel by hand. Real values live in .env, never in this file.
SIGNET_TUNNEL_SSH="${SIGNET_TUNNEL_SSH:-}"
SIGNET_TUNNEL_KEY="${SIGNET_TUNNEL_KEY:-}"
SIGNET_HEADER_SYNC_TIMEOUT_SEC="${SIGNET_HEADER_SYNC_TIMEOUT_SEC:-14400}"
SIGNET_DKG_TIMEOUT_SEC="${SIGNET_DKG_TIMEOUT_SEC:-900}"
SIGNET_BRIDGE_READY_TIMEOUT_SEC="${SIGNET_BRIDGE_READY_TIMEOUT_SEC:-420}"
SIGNET_BALANCE_TIMEOUT_SEC="${SIGNET_BALANCE_TIMEOUT_SEC:-2700}"
# Governance phase (phase4). rgbx runs on the main chain (the para nodes run the neutrino bridge
# and read the bridge config from main), so the autonomy board and config live on main.
SIGNET_GOVERNANCE_ASSET="${SIGNET_GOVERNANCE_ASSET:-XBTC}"
SIGNET_GOVERNANCE_RGB20_SYMBOL="${SIGNET_GOVERNANCE_RGB20_SYMBOL:-$SIGNET_RGB20_SYMBOL}"
SIGNET_GOVERNANCE_MAX_PER_TX="${SIGNET_GOVERNANCE_MAX_PER_TX:-500000}"
SIGNET_GOVERNANCE_RGB20_WITHDRAW_FEE="${SIGNET_GOVERNANCE_RGB20_WITHDRAW_FEE:-1000}"
SIGNET_GOVERNANCE_FEE_RATE_CAP="${SIGNET_GOVERNANCE_FEE_RATE_CAP:-100}"
# Optional monitoring side-car (./run.sh monitoring up|down|check). It is a separate compose
# project from the standalone monitoring/ stack, with loopback-only ports, and a rendered
# Prometheus config whose gateway job is named for signet. Nothing starts unless requested.
SIGNET_MONITORING_PROJECT="${SIGNET_MONITORING_PROJECT:-rgbx-signet-monitoring}"
SIGNET_MONITORING_PROMETHEUS_PORT="${SIGNET_MONITORING_PROMETHEUS_PORT:-29090}"
SIGNET_MONITORING_PUSHGATEWAY_PORT="${SIGNET_MONITORING_PUSHGATEWAY_PORT:-29091}"
SIGNET_MONITORING_GRAFANA_PORT="${SIGNET_MONITORING_GRAFANA_PORT:-23000}"
SIGNET_MONITORING_JOB_NAME="${SIGNET_MONITORING_JOB_NAME:-signet-consignment-gateway}"
SIGNET_MONITORING_CONFIG_DIR="${SIGNET_MONITORING_CONFIG_DIR:-$ENV_DIR/data/monitoring}"
SIGNET_MONITORING_PROMETHEUS_CONFIG="${SIGNET_MONITORING_PROMETHEUS_CONFIG:-$SIGNET_MONITORING_CONFIG_DIR/prometheus.signet.yml}"
SIGNET_RECONCILE_BIN="${SIGNET_RECONCILE_BIN:-$ENV_DIR/bin/rgbx-reconcile}"
set +a

# Local chain33 test fixtures (public constants of the local test chain, not deployment secrets).
PARA_TITLE="user.p.rgbx."
GENESIS_KEY="CC38546E9E659D15E6B4893F0AB32A06D103931A8230B0BDE71459D2B27D6944"
AUTH_ADDR1="1KSBd17H7ZK8iT37aJztFB22XGwsPTdwE4"
AUTH_ADDR2="1JRNjdEqp4LJ5fqycUBm9ayCKSeeskgMKR"
AUTH_ADDR3="1NLHPEcbTWWxxU3dGUZBhayjrCHD3psX7k"
AUTH_ADDR4="1MCftFynyvG2F4ED5mdHYgziDxx6vDrScs"
AUTH_KEY1="0x6da92a632ab7deb67d38c0f6560bcfed28167998f6496db64c258d5e8393a81b"
# AUTH_KEY2..4 are referenced indirectly via `eval echo \$AUTH_KEY$i`.
# shellcheck disable=SC2034
AUTH_KEY2="0x19c069234f9d3e61135fefbeb7791b149cdf6af536f26bebb310d4cd22c3fee4"
# shellcheck disable=SC2034
AUTH_KEY3="0x7a80a1f75d7360c6123c32a78ecf978c1ac55636f87892df38d8b85a9aeff115"
# shellcheck disable=SC2034
AUTH_KEY4="0xcacb1f5d51700aea07fca2246ab43b0917d70405c65edea9b5063d72eb5c6b71"
USER_MAIN_ADDR="14KEKbYtKKQm4wMthSK9J4La4nAiidGozt"
USER_MAIN_KEY="$GENESIS_KEY"
USER_B_ADDR="$AUTH_ADDR2"
WALLET_PASS="1314fuzamei"
WALLET_MNEMONIC="tortoise main civil member grace happy century convince father cage beach hip maid merry rib"
# Autonomy total-vote account (chain33 default `[exec.sub.autonomy] total`). It must hold coins
# before a board proposal starts so getTotalVotes() is non-zero; USER_MAIN_ADDR supplies the
# public vote through a freshly opened ticket (the main chain runs solo).
AUTONOMY_TOTAL_ADDR="16htvcBNSEA7fZhAdLJphDwQRQJaHpyHTp"
# A syntactically invalid BTC destination: with limits on, CheckTx must stop at the limit; with
# limits off, it must reach (and fail) the destination check instead. This proves the limit layer
# without needing a spendable balance or broadcasting a withdrawal.
GOV_BAD_BTC_DEST="not-a-btc-address"
# Tightened per-tx limit from the timelock step; the enforcement checks use it.
GOV_TIGHT_MAX=0

RUNLOG="$ENV_DIR/RUNLOG.md"
RUNTIME_ENV="$ENV_DIR/runtime.env"
SIGNET_SEED_BIN="$ENV_DIR/bin/signet-seed"
# The para containers mount their datadir volume at this path; the lightclient data (neutrino
# flat files + neutrino.db) is the "lightclient" subdirectory of the volume.
PARA_DATA_MOUNT="/root/paradatadir"

# ----- logging / assertions -----
log() { echo "[$(date +'%Y-%m-%d %H:%M:%S')] $*"; }
rl() { echo "- $(date +'%Y-%m-%d %H:%M:%S')  $*" >>"$RUNLOG"; }
fail() {
    log "ERROR: $*"
    rl "**FAIL**: $*"
    exit 1
}
assert_non_empty() { [ -n "$1" ] && [ "$1" != "null" ] || fail "${2:-value empty} (got '$1')"; }
assert_eq() { [ "$1" = "$2" ] || fail "${3:-assert_eq failed}: expect=$2 actual=$1"; }

# ----- convergence / outage helpers -----
# A probe used with wait_converged returns:
#   0   converged (its stdout is kept in WAIT_CONVERGED_OUT)
#   42  the polled object is gone (container/process missing): stop at once
#   43  a real product error (terminal failure, wrong amount); stdout is the reason
#   any other non-zero: transient (transport error, still pending): keep polling
# 124 is reserved for wait_converged's own timeout result.
WAIT_INVALIDATED=42
WAIT_FATAL=43
WAIT_TIMEOUT=124
WAIT_CONVERGED_OUT=""

# wait_converged <timeout-sec> <interval-sec> <description> <command...>
# Polls the command until it succeeds. Returns 0 on success, WAIT_INVALIDATED / WAIT_FATAL when
# the probe says so, and WAIT_TIMEOUT when the total budget is spent. Progress is logged at most
# once every 30 s so a long outage does not flood the run log.
wait_converged() {
    local timeout="$1" interval="$2" desc="$3"
    shift 3
    local start deadline rc out last_report
    start=$(date +%s)
    deadline=$((start + timeout))
    last_report=0
    WAIT_CONVERGED_OUT=""
    while :; do
        rc=0
        out="$("$@" 2>/dev/null)" || rc=$?
        if [ "$rc" -eq 0 ]; then
            WAIT_CONVERGED_OUT="$out"
            return 0
        fi
        if [ "$rc" -eq "$WAIT_INVALIDATED" ] || [ "$rc" -eq "$WAIT_FATAL" ]; then
            WAIT_CONVERGED_OUT="$out"
            return "$rc"
        fi
        if [ "$last_report" -eq 0 ] || [ $(($(date +%s) - last_report)) -ge 30 ]; then
            log "waiting for ${desc} (pending after $(($(date +%s) - start))s)"
            last_report=$(date +%s)
        fi
        if [ "$(date +%s)" -ge "$deadline" ]; then
            WAIT_CONVERGED_OUT="$out"
            return "$WAIT_TIMEOUT"
        fi
        sleep "$interval"
    done
}

# Strict form: same arguments, but every non-zero result becomes a fail() with the probe's own
# reason where one was supplied.
wait_until() {
    local timeout="$1" interval="$2" desc="$3"
    shift 3
    local rc=0
    wait_converged "$timeout" "$interval" "$desc" "$@" || rc=$?
    case "$rc" in
    0) return 0 ;;
    "$WAIT_INVALIDATED") fail "${desc}: the polled object disappeared (invalidated)" ;;
    "$WAIT_FATAL") fail "${desc}: ${WAIT_CONVERGED_OUT:-probe reported a terminal error}" ;;
    "$WAIT_TIMEOUT") fail "${desc}: timed out after ${timeout}s" ;;
    *) fail "${desc}: probe exited ${rc}: ${WAIT_CONVERGED_OUT:-no output}" ;;
    esac
}

# ----- RPC outage tracking -----
# Each completed outage is appended to OUTAGE_LOG so the EXIT summary covers this process and
# wait_block.sh children (they receive the same file through wait_btc_blocks).
OUTAGE_LOG="$(mktemp "${TMPDIR:-/tmp}/signet-outage.XXXXXX")"
OUTAGE_START=""
TUNNEL_PID=""
TUNNEL_OWNED=0
TUNNEL_RECONNECTS=0

rpc_outage_begin() {
    [ -z "$OUTAGE_START" ] || return 0
    OUTAGE_START=$(date +%s)
    log "OUTAGE_BEGIN: BTC RPC unreachable"
}

rpc_outage_end() {
    [ -n "$OUTAGE_START" ] || return 0
    local duration
    duration=$(($(date +%s) - OUTAGE_START))
    OUTAGE_START=""
    printf '%s\n' "$duration" >>"$OUTAGE_LOG" || true
    log "OUTAGE_END duration=${duration}s"
}

tunnel_probe_alive() { [ -n "$TUNNEL_PID" ] && kill -0 "$TUNNEL_PID" 2>/dev/null; }

tunnel_start() {
    local -a args=(ssh -N -o ExitOnForwardFailure=yes -o ServerAliveInterval=15
        -o ServerAliveCountMax=3 -o BatchMode=yes)
    if [ -n "${SIGNET_TUNNEL_KEY:-}" ]; then
        args+=(-i "$SIGNET_TUNNEL_KEY")
    fi
    args+=(-L 127.0.0.1:28443:127.0.0.1:28443
        -L 127.0.0.1:28444:127.0.0.1:28444
        "$SIGNET_TUNNEL_SSH")
    # ssh's own output can name the target; keep it out of the run log.
    ssh "${args[@]}" >/dev/null 2>&1 &
    TUNNEL_PID=$!
    TUNNEL_OWNED=1
}

# Keep the local forwards alive when SIGNET_TUNNEL_SSH is set. A no-op otherwise, so the
# hand-managed tunnel path is unchanged.
tunnel_ensure() {
    [ -n "${SIGNET_TUNNEL_SSH:-}" ] || return 0
    if tunnel_probe_alive; then
        return 0
    fi
    if [ -n "$TUNNEL_PID" ]; then
        wait "$TUNNEL_PID" 2>/dev/null || true
        TUNNEL_PID=""
    fi
    TUNNEL_RECONNECTS=$((TUNNEL_RECONNECTS + 1))
    log "tunnel: (re)starting local port forwarding (attempt ${TUNNEL_RECONNECTS})"
    tunnel_start
}

tunnel_cleanup() {
    [ "$TUNNEL_OWNED" -eq 1 ] && [ -n "$TUNNEL_PID" ] || return 0
    kill "$TUNNEL_PID" 2>/dev/null || true
    wait "$TUNNEL_PID" 2>/dev/null || true
    TUNNEL_PID=""
    TUNNEL_OWNED=0
}

run_summary() {
    rpc_outage_end
    local count=0 total=0 d
    if [ -s "$OUTAGE_LOG" ]; then
        while IFS= read -r d; do
            [[ "$d" =~ ^[0-9]+$ ]] || continue
            count=$((count + 1))
            total=$((total + d))
        done <"$OUTAGE_LOG"
    fi
    rm -f "$OUTAGE_LOG"
    log "OUTAGE_SUMMARY count=${count} total=${total}s"
    [ "$count" -eq 0 ] || rl "outages: count=${count} total=${total}s" || true
    if [ -n "${SIGNET_TUNNEL_SSH:-}" ]; then
        log "TUNNEL_SUMMARY reconnects=${TUNNEL_RECONNECTS}"
    fi
    tunnel_cleanup
}
trap run_summary EXIT

save_runtime() {
    local tmp
    tmp="$(mktemp "$ENV_DIR/runtime.env.XXXXXX")"
    {
        echo "SIGNET_GATEWAY_TOKEN='${SIGNET_GATEWAY_TOKEN:-}'"
        echo "SIGNET_SIDECAR_AUTH_TOKEN='${SIGNET_SIDECAR_AUTH_TOKEN:-}'"
        echo "SIGNET_TSS_PUBKEY='${SIGNET_TSS_PUBKEY:-}'"
        echo "SIGNET_TSS_ADDRESS='${SIGNET_TSS_ADDRESS:-}'"
        echo "SIGNET_RGB20_ASSET_ID='${SIGNET_RGB20_ASSET_ID:-}'"
        echo "SIGNET_ASSET_SEAL='${SIGNET_ASSET_SEAL:-}'"
        echo "SIGNET_DKG_BACKUP='${SIGNET_DKG_BACKUP:-}'"
        echo "SIGNET_ISSUED_BACKUP='${SIGNET_ISSUED_BACKUP:-}'"
        echo "SIGNET_BTC_WALLET_BIRTHDAY='${SIGNET_BTC_WALLET_BIRTHDAY:-}'"
    } >"$tmp"
    chmod 600 "$tmp"
    mv "$tmp" "$RUNTIME_ENV"
}

require_var() {
    local name="$1"
    local val="${!name:-}"
    [ -n "$val" ] || fail "required env $name is empty; set it in $ENV_DIR/.env (see .env.example)"
}

# The phase1 profile renders no [rpc.sub.light.neutrino.btcRPC] section (pure neutrino P2P
# watch), so only depositSource=watch is valid there. addrindex needs that RPC section
# (config.go validates it) and is supported by the rgb profile only. Fail fast instead of
# rendering a node that cannot start.
require_phase1_deposit_source() {
    if ! rgb_enabled && [ "${SIGNET_DEPOSIT_SOURCE:-}" != "watch" ]; then
        fail "SIGNET_PROFILE=phase1 requires SIGNET_DEPOSIT_SOURCE=watch (got '${SIGNET_DEPOSIT_SOURCE:-}'): phase1 renders pure P2P watch with no [rpc.sub.light.neutrino.btcRPC] section, and addrindex requires that RPC section (rgb profile only); leave SIGNET_DEPOSIT_SOURCE unset or set watch"
    fi
}

preflight() {
    require_phase1_deposit_source
    require_var SIGNET_BTC_RPC_CERT
    require_var SIGNET_BTC_RPC_HOST
    require_var SIGNET_BTC_RPC_DNS
    require_var SIGNET_BTC_RPC_USER
    require_var SIGNET_BTC_RPC_PASS
    require_var SIGNET_FUNDING_WIF
    [ -r "$SIGNET_BTC_RPC_CERT" ] || fail "cert not readable: $SIGNET_BTC_RPC_CERT"
    # The phase1 profile never starts the gateway or the rgb-sidecar, so it does not need
    # these tokens (compose() supplies a placeholder for the unused gateway interpolation).
    if rgb_enabled; then
        if [ -z "${SIGNET_GATEWAY_TOKEN:-}" ]; then
            SIGNET_GATEWAY_TOKEN="$(openssl rand -hex 16)"
            export SIGNET_GATEWAY_TOKEN
        fi
        if [ -z "${SIGNET_SIDECAR_AUTH_TOKEN:-}" ]; then
            SIGNET_SIDECAR_AUTH_TOKEN="$(openssl rand -hex 32)"
            export SIGNET_SIDECAR_AUTH_TOKEN
        fi
    fi
    export RGB_SIDECAR_AUTH_TOKEN="${SIGNET_SIDECAR_AUTH_TOKEN}"
    mkdir -p "$SIGNET_SIDECAR_DATA_DIR"
    command -v jq >/dev/null || fail "jq is required"
    command -v docker >/dev/null || fail "docker is required"
}

# ----- compose / node helpers -----
compose() {
    if rgb_enabled; then
        docker compose -f "$ENV_DIR/docker-compose.yml" "$@"
        return
    fi
    # The phase1 profile never starts the gateway, but docker-compose.yml requires a non-empty
    # SIGNET_GATEWAY_TOKEN for that service; supply a placeholder so status/down/reset work
    # without real tokens. The sidecar token already has an empty-safe compose default.
    SIGNET_GATEWAY_TOKEN="${SIGNET_GATEWAY_TOKEN:-phase1-unused}" \
        docker compose -f "$ENV_DIR/docker-compose.yml" "$@"
}
main_cli() { compose exec -T main /root/chain33-cli --conf=chain33.test.toml "$@"; }
para_cli() {
    local svc="$1"
    shift
    compose exec -T "$svc" /root/chain33-cli --conf="chain33.${svc}.toml" --paraName="$PARA_TITLE" "$@"
}

container_running() { docker inspect -f '{{.State.Running}}' "$1" 2>/dev/null | grep -q true; }

wait_container() {
    local name="$1" timeout="${2:-120}" i
    for ((i = 0; i < timeout; i++)); do
        container_running "$name" && return 0
        sleep 1
    done
    fail "container $name not running after ${timeout}s"
}

wait_cli_ready() {
    local cli_name="$1" container="$2" retries="${3:-180}" i
    for ((i = 0; i < retries; i++)); do
        container_running "$container" || fail "container $container disappeared while waiting for $cli_name"
        if $cli_name block last_header 2>/dev/null | jq -e '.height != null' >/dev/null 2>&1; then
            return 0
        fi
        sleep 1
    done
    fail "cli not ready: $cli_name (container $container)"
}

btc_rpc() {
    local method="$1" params="${2:-[]}"
    curl --noproxy '*' -s -S --max-time 15 \
        --cacert "$SIGNET_BTC_RPC_CERT" \
        --user "$SIGNET_BTC_RPC_USER:$SIGNET_BTC_RPC_PASS" \
        -H 'content-type: text/plain' \
        --data-binary "{\"jsonrpc\":\"1.0\",\"id\":1,\"method\":\"${method}\",\"params\":${params}}" \
        "https://${SIGNET_BTC_RPC_HOST_LOCAL}/"
}

btc_height() { btc_rpc getblockcount 2>/dev/null | jq -r '.result // empty'; }

# confirmed UTXO count for an address (0 on any error, including a never-funded address which
# btcd reports as "No information available about address" with a non-zero exit under pipefail)
btc_utxo_count() {
    { "$ENV_DIR/bin/signet-btc" utxos --rpc-host "$SIGNET_BTC_RPC_HOST_LOCAL" \
        --rpc-user "$SIGNET_BTC_RPC_USER" --rpc-pass "$SIGNET_BTC_RPC_PASS" \
        --rpc-cert "$SIGNET_BTC_RPC_CERT" --address "$1" 2>/dev/null || true; } |
        sed -n 's/^total=.*utxos=//p'
}

# wait_btc_tx_confirmed <txid> [timeout]: wait until the tx itself has >=1 confirmation.
# A height bump alone does not mean the tx was included in that block. A transport failure is
# retried (and logged as an outage); only the total timeout or a gone container stops the wait.
wait_btc_tx_confirmed() {
    local txid="$1" timeout="${2:-$SIGNET_WAIT_BLOCK_TIMEOUT_SEC}" deadline conf resp
    deadline=$(( $(date +%s) + timeout ))
    while :; do
        container_running signet-main || fail "signet-main disappeared while waiting for tx $txid"
        resp="$(btc_rpc getrawtransaction "[\"$txid\",1]" 2>/dev/null || true)"
        if [ -z "$resp" ]; then
            rpc_outage_begin
            tunnel_ensure
            conf=0
        else
            rpc_outage_end
            conf="$(echo "$resp" | jq -r '.result.confirmations // 0' 2>/dev/null || echo 0)"
        fi
        if [ "${conf:-0}" -ge 1 ]; then
            log "tx confirmed: $txid (confirmations=$conf)"
            return 0
        fi
        [ "$(date +%s)" -ge "$deadline" ] && fail "tx not confirmed within ${timeout}s: $txid"
        sleep 10
    done
}

# Wait until the tunnel-backed BTC RPC answers. Callers use it before an operation that would
# otherwise fail fast on a flapping tunnel (the sidecar treats an RPC failure as "no UTXOs").
# When SIGNET_TUNNEL_SSH is set this also starts/restarts the local forward while it is down.
await_btc_rpc() {
    local grace="${1:-$SIGNET_RPC_OUTAGE_GRACE_SEC}" start h
    start=$(date +%s)
    while :; do
        h="$(btc_height || true)"
        if [ -n "$h" ]; then
            rpc_outage_end
            return 0
        fi
        rpc_outage_begin
        tunnel_ensure
        if [ $(( $(date +%s) - start )) -ge "$grace" ]; then
            fail "BTC RPC unavailable for ${grace}s (tunnel)"
        fi
        log "waiting for the BTC RPC/tunnel to come back..."
        sleep 10
    done
}

# wait_btc_blocks <baseline-height> <delta> [label]: success / per-block timeout / invalidation.
wait_btc_blocks() {
    local baseline="$1" delta="$2" label="${3:-btc block}"
    SIGNET_OUTAGE_LOG="$OUTAGE_LOG" "$ENV_DIR/wait_block.sh" \
        --baseline "$baseline" --delta "$delta" \
        --timeout "$SIGNET_WAIT_BLOCK_TIMEOUT_SEC" \
        --rpc "$SIGNET_BTC_RPC_HOST_LOCAL" \
        --user "$SIGNET_BTC_RPC_USER" --pass "$SIGNET_BTC_RPC_PASS" \
        --cert "$SIGNET_BTC_RPC_CERT" \
        --rpc-grace "$SIGNET_RPC_OUTAGE_GRACE_SEC" \
        --require-container signet-main \
        --label "$label"
}

tx_wait() {
    local cli_name="$1" tx_hash="$2" retries="${3:-120}" i
    for ((i = 0; i < retries; i++)); do
        if $cli_name tx query_hash -s "$tx_hash" 2>/dev/null |
            jq -e '.txs? | map(select(. != null)) | length > 0' >/dev/null 2>&1; then
            return 0
        fi
        sleep 0.5
    done
    fail "tx not found: $tx_hash"
}

# ----- config rendering -----
render_configs() {
    require_phase1_deposit_source
    log "render chain33 configs (netName=${SIGNET_BTC_NETWORK})"
    local chain33_dir main_cfg
    local cp_height cp_hash cp_header cp_block="" fork_height
    cp_height="${SIGNET_BTC_CHECKPOINT_HEIGHT:-}"
    cp_hash="${SIGNET_BTC_CHECKPOINT_HASH:-}"
    cp_header="${SIGNET_BTC_CHECKPOINT_HEADER:-}"
    if [ -n "$cp_height" ] || [ -n "$cp_hash" ] || [ -n "$cp_header" ]; then
        if [ -z "$cp_height" ] || [ -z "$cp_hash" ] || [ -z "$cp_header" ]; then
            fail "SIGNET_BTC_CHECKPOINT_HEIGHT, SIGNET_BTC_CHECKPOINT_HASH and SIGNET_BTC_CHECKPOINT_HEADER must all be set (or all unset)"
        fi
        [[ "$cp_height" =~ ^[0-9]+$ ]] && [ $((10#$cp_height)) -gt 0 ] ||
            fail "SIGNET_BTC_CHECKPOINT_HEIGHT must be a positive integer (got '${cp_height}')"
        [[ "$cp_hash" =~ ^[0-9a-fA-F]{64}$ ]] ||
            fail "SIGNET_BTC_CHECKPOINT_HASH must be 64 hex characters (got '${cp_hash}')"
        [[ "$cp_header" =~ ^[0-9a-fA-F]{160}$ ]] ||
            fail "SIGNET_BTC_CHECKPOINT_HEADER must be 160 hex characters (80-byte raw header, got ${#cp_header} chars)"
        cp_height="$((10#$cp_height))"
        cp_block="$(printf '\nbtcCheckpointHeight=%s\nbtcCheckpointHash="%s"\nbtcCheckpointHeader="%s"' "$cp_height" "$cp_hash" "$cp_header")"
    fi
    fork_height="${SIGNET_MAIN_FORK_ENABLE_HEIGHT:-}"
    if [ -n "$fork_height" ]; then
        [[ "$fork_height" =~ ^[0-9]+$ ]] ||
            fail "SIGNET_MAIN_FORK_ENABLE_HEIGHT must be 0 or a positive integer (got '${fork_height}')"
        fork_height="$((10#$fork_height))"
        [ "$fork_height" -gt 0 ] || fork_height=""
    fi
    chain33_dir="$(cd "$REPO_ROOT" && go list -m -f '{{.Dir}}' github.com/33cn/chain33)"
    [ -n "$chain33_dir" ] || fail "cannot locate the chain33 module (go list)"
    main_cfg="$ENV_DIR/chain33.test.toml"
    [ -f "$main_cfg" ] && chmod u+w "$main_cfg"
    cp "$chain33_dir/cmd/chain33/chain33.test.toml" "$main_cfg"
    chmod u+w "$main_cfg"
    # With fork simulation enabled the main title must NOT be "local": chain33's
    # needSetForkZero() treats Title="local" as a unit-test chain, resets every fork to 0 via
    # setLocalFork() and skips [fork] parsing entirely, which would silently ignore the
    # [fork.sub.rgbx]/[fork.sub.lightclient] Enable=H tables. Title "chain33" makes chain33
    # load [fork] normally; TestNet stays true. Default (no fork simulation) keeps Title="local".
    local main_title="local"
    if [ -n "$fork_height" ]; then main_title="chain33"; fi
    perl -i -pe 's/^Title=.*/Title="'"${main_title}"'"/' "$main_cfg"
    perl -i -pe 's/^TestNet=.*/TestNet=true/' "$main_cfg"
    if [ -n "$fork_height" ]; then
        # A [fork] section makes chain33 require every registered fork to be declared (system and
        # dapp, otherwise initForkConfig panics). DisableForkCheck=true skips only that panic;
        # the declared fork values still take effect. It must be a top-level key before the first
        # table header.
        perl -i -0pe 's/^(TestNet=true\n)/$1DisableForkCheck=true\n/m' "$main_cfg"
        grep -q '^DisableForkCheck=true$' "$main_cfg" ||
            fail "chain33.test.toml: could not set top-level DisableForkCheck=true"
    fi
    perl -i -pe 's/^jrpcBindAddr=.*/jrpcBindAddr="0.0.0.0:8801"/' "$main_cfg"
    perl -i -pe 's/^grpcBindAddr=.*/grpcBindAddr="0.0.0.0:8802"/' "$main_cfg"
    perl -i -pe 's/^whitelist=.*/whitelist=["*"]/' "$main_cfg"
    perl -i -pe 's/^isLevelFee=.*/isLevelFee=false/' "$main_cfg"
    # Signet needs ~5,200 header-relay transactions to commit the whole header chain from genesis.
    # At the stock test rate (100000 per tx-size unit) that is ~80+ coins per relay node, which
    # the 100-coin CI grant does not cover. This is a disposable local test chain, so fees are 0.
    perl -i -pe 's/^minTxFeeRate=.*/minTxFeeRate=0/' "$main_cfg"
    # rgbx (and therefore BridgeConfigApply/Approve) runs on the main chain: its fork is disabled
    # on the para nodes ([fork.sub.rgbx] Enable=-1) and neutrino reads the bridge config from main
    # via mainChainGrpc. The main chain must run autonomy so on-chain governance voting and its
    # proposal item state exist; BridgeConfigApprove reads mavl-autonomy-item-<itemId> directly
    # from the executing block's statedb (no QueryChain), so it does not depend on autonomyExec.
    # Keep autonomyExec="autonomy" for the manage/autonomy governance config itself.
    if grep -q '^autonomyExec=' "$main_cfg"; then
        perl -i -pe 's/^autonomyExec=.*/autonomyExec="autonomy"/' "$main_cfg"
    else
        perl -i -0pe 's/\[exec\.sub\.manage\]\n/[exec.sub.manage]\nautonomyExec="autonomy"\n/' "$main_cfg"
    fi
    grep -q '^autonomyExec="autonomy"' "$main_cfg" ||
        fail "chain33.test.toml: could not set [exec.sub.manage] autonomyExec=autonomy"
    # It only affects regtest headers, so on signet it is inert; the production-shaped phase1
    # profile still renders it as false to mirror the production value.
    local timewarp=false
    if rgb_enabled; then timewarp=true; fi
    cat >>"$main_cfg" <<EOF

[exec.sub.lightclient]
btcNetName="${SIGNET_BTC_NETWORK}"
allowRegtestTimeWarp=${timewarp}${cp_block}

[exec.sub.rgbx]
crossChainAssetPrefix="X"
guardianParachainTitle="${PARA_TITLE}"
# Signet-only low depth: waiting the production N=6 would take ~60 minutes per deposit.
# B (blockConfirmations) and mainChainConfirmations are likewise test-only low values (below).
minBtcConfirmations=1
EOF

    # Governance phase parameters (signet-only test values, not production defaults). The
    # autonomy board is bootstrapped from the genesis account: it opens one ticket for the public
    # vote (step 1) and the total-vote account is funded with 2 votes. The deliberately low public
    # ratios let that single vote pass. The default item/board approve ratio of 50% lets the same
    # account pass an item as the only board member.
    # By default the main config adds NO [fork.*] table: chain33 treats [fork.sub.*] presence as
    # an AllowUserExec allow-list and resets types.AllowUserExec to only those dapps, which would
    # reject rgbx, autonomy and every other user exec. The stock chain33.test.toml has none, so
    # all registered dapps are allowed; the [mver.autonomy] table below does not trigger that
    # reset. The optional fork simulation block appended below lists every dapp the signet main
    # chain uses, since its [fork.sub.*] tables reset AllowUserExec to that set (plus user.*).
    cat >>"$main_cfg" <<'EOF'

[mver.autonomy]
minBoards=1
maxBoards=100
publicPeriod=10
# Same price as the consensus ticket: the one opened ticket freezes 10,000 coins and is worth
# one vote, keeping chain33's int32 `votes*100` comparisons far from overflow.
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
    grep -q '^\[mver\.autonomy\]' "$main_cfg" ||
        fail "chain33.test.toml: [mver.autonomy] block missing after render"

    # Optional main-chain fork-activation simulation (SIGNET_MAIN_FORK_ENABLE_HEIGHT=<H>).
    # Required pieces (see the Title/DisableForkCheck edits above):
    #   - Title="chain33" so needSetForkZero() no longer bypasses [fork] parsing;
    #   - top-level DisableForkCheck=true so chain33 does not panic on the unlisted registered
    #     forks (only checks are skipped; the listed values still apply);
    #   - a complete [fork.system] with the setLocalFork() equivalent values (all registered
    #     system forks from chain33.system.fork.toml = 0, ForkBlockHash=1, ForkRootHash=1,
    #     ForkQuantumV1/EnrollClose/Sunset=-1 (disabled)),
    #     keeping system-fork behavior identical to the default local-title config (e.g.
    #     ForkStateDBSet=0) instead of falling back to mainnet/registered defaults; the two
    #     blacklist forks enabled at 0 require empty [mver.blacklist.*] sections or chain33
    #     panics on load;
    #   - the 7 [fork.sub.*] tables below: they are also chain33's AllowUserExec allow-list, so
    #     they must list every dapp the signet main chain uses (coins, manage, autonomy,
    #     paracross, ticket, rgbx, lightclient; all register the "Enable" fork key). rgbx and
    #     lightclient activate at H; the rest are active from height 0. paracross additionally
    #     sets ForkParaSelfConsStages/ForkParaFullMinerHeight/ForkParaRootHash=0 because they
    #     register MaxHeight by default while local-title setLocalFork() forces all to 0 (signet
    #     main uses paracross). Other unlisted dapps (trade, evm, ...) keep their registered
    #     defaults (some MaxHeight), so this simulation is no longer fully equivalent to
    #     local-title for them; the signet main chain does not use them.
    # main_cfg is re-copied from the stock template each render, so nothing accumulates.
    if [ -n "$fork_height" ]; then
        local system_fork_toml="$chain33_dir/cmd/chain33/chain33.system.fork.toml"
        [ -f "$system_fork_toml" ] ||
            fail "chain33.system.fork.toml not found in the chain33 module: $system_fork_toml"
        local system_fork_keys
        # Take keys from the [fork.system] table only. The file also carries [fork.sub.pq]
        # (Enable=...), which must not leak into the rendered [fork.system].
        system_fork_keys="$(awk '
            /^[[:space:]]*\[/ { in_sys = ($0 ~ /^[[:space:]]*\[fork\.system\][[:space:]]*(#.*)?$/); next }
            in_sys && /^[A-Za-z][A-Za-z0-9_]*[[:space:]]*=/ { sub(/[[:space:]]*=.*/, ""); print }
        ' "$system_fork_toml" | sort -u)"
        [ -n "$system_fork_keys" ] || fail "chain33.system.fork.toml has no system fork keys"
        cat >>"$main_cfg" <<EOF

# Deploy-time fork simulation: rgbx/lightclient Enable=H means their executors reject txs before
# main-chain height ${fork_height} (DKG/header-relay/bridge txs wait for activation).
[fork.system]
EOF
        local fork_key
        {
            while IFS= read -r fork_key; do
                [ -n "$fork_key" ] || continue
                case "$fork_key" in
                ForkBlockHash | ForkRootHash) echo "${fork_key}=1" ;;
                # Quantum forks stay disabled like in every template; 0 would make Sunset <= V1 and panic.
                ForkQuantumV1 | ForkQuantumEnrollClose | ForkQuantumSunset) echo "${fork_key}=-1" ;;
                *) echo "${fork_key}=0" ;;
                esac
            done <<<"$system_fork_keys"
        } >>"$main_cfg"
        cat >>"$main_cfg" <<EOF

# chain33 requires an mver blacklist section for every blacklist fork enabled at >= 0; local
# setLocalFork() has ForkAccountBlacklist/ForkAccountBlacklistV2 at 0 with no entries, so declare
# the equivalent empty lists instead of disabling the forks with -1.
[mver.blacklist.ForkAccountBlacklist]
accountBlacklist=[]
[mver.blacklist.ForkAccountBlacklistV2]
accountBlacklist=[]

[fork.sub.coins]
Enable=0
[fork.sub.manage]
Enable=0
[fork.sub.autonomy]
Enable=0
[fork.sub.paracross]
Enable=0
ForkParaSelfConsStages=0
ForkParaFullMinerHeight=0
ForkParaRootHash=0
[fork.sub.ticket]
Enable=0
[fork.sub.rgbx]
Enable=${fork_height}
[fork.sub.lightclient]
Enable=${fork_height}
EOF
        local fork_tables
        fork_tables="$(grep -c '^\[fork\.sub\.' "$main_cfg")"
        [ "$fork_tables" -eq 7 ] ||
            fail "chain33.test.toml: expected 7 [fork.sub.*] tables, got ${fork_tables}"
        grep -q '^\[fork\.system\]$' "$main_cfg" ||
            fail "chain33.test.toml: [fork.system] block missing after render"
        grep -q '^ForkBlockHash=1$' "$main_cfg" && grep -q '^ForkRootHash=1$' "$main_cfg" &&
            grep -q '^ForkStateDBSet=0$' "$main_cfg" ||
            fail "chain33.test.toml: [fork.system] does not match the local-fork values (ForkBlockHash/ForkRootHash/ForkStateDBSet)"
    fi

    local i file rank official auth_addr
    for i in 1 2 3 4; do
        file="chain33.para${i}.toml"
        case "$i" in
        1) rank=0; official=true; auth_addr="$AUTH_ADDR1" ;;
        *) rank=1; official=false; auth_addr="$(eval echo \$AUTH_ADDR$i)" ;;
        esac
        cp "$REPO_ROOT/chain33.para.toml" "$ENV_DIR/$file"
        chmod u+w "$ENV_DIR/$file"
        perl -i -pe 's/^Title=.*/Title="'"${PARA_TITLE}"'"/' "$ENV_DIR/$file"
        perl -i -pe 's/^TestNet=.*/TestNet=true/' "$ENV_DIR/$file"
        perl -i -pe 's/^mainChainGrpcAddr=.*/mainChainGrpcAddr="main:8802"/' "$ENV_DIR/$file"
        perl -i -pe 's/^jrpcBindAddr=.*/jrpcBindAddr="0.0.0.0:8801"/' "$ENV_DIR/$file"
        perl -i -pe 's/^authAccount=.*/authAccount="'"${auth_addr}"'"/' "$ENV_DIR/$file"
        perl -i -pe 's/^startHeight=.*/startHeight=1/' "$ENV_DIR/$file"
        perl -i -pe 's/^enableTSS=.*/enableTSS=true/' "$ENV_DIR/$file"
        if ! grep -q '^enableTSS=' "$ENV_DIR/$file"; then
            perl -i -0pe 's/\[crypto\]\n/[crypto]\nenableTSS=true\n/' "$ENV_DIR/$file"
        fi
        perl -i -pe 's/^mainForkParacrossCommitTx=.*/mainForkParacrossCommitTx=1/' "$ENV_DIR/$file"
        perl -i -pe 's/^mainLoopCheckCommitTxDoneForkHeight=.*/mainLoopCheckCommitTxDoneForkHeight=1/' "$ENV_DIR/$file"
        perl -i -pe 's/^emptyBlockInterval=.*/emptyBlockInterval=["0:1"]/' "$ENV_DIR/$file"
        perl -i -pe 's/^types=.*/types=["dht"]/' "$ENV_DIR/$file"
        perl -i -pe 's/^enable=.*/enable=true/' "$ENV_DIR/$file"
        perl -i -pe 's/^waitPid=.*/waitPid=false/' "$ENV_DIR/$file"
        perl -i -pe 's|^dbPath="parawallet"|dbPath="paradatadir/parawallet"|' "$ENV_DIR/$file"
        grep -q '^dbPath="paradatadir/parawallet"' "$ENV_DIR/$file" ||
            fail "$file: para wallet dbPath not relocated (chain33.para.toml changed?)"

        local gateway_block="" abandon_block="" sweep_block="" rgb_block="" btc_rpc_block=""
        if [ "$official" = "true" ]; then
            if rgb_enabled; then
                gateway_block='
testListen="127.0.0.1:17000"
transportGateway="http://gateway:8080/0.2/json-rpc"
# Local compose gateway uses plaintext http and loopback transports; explicit test-only opt-ins
# required by the fail-closed rgb20 startup validation.
allowInsecureGatewayHTTP=true
allowInsecureTransports=true
gatewayToken="'"${SIGNET_GATEWAY_TOKEN}"'"
gatewayMetricsInterval="2s"
transportEndpoint="rpc://127.0.0.1:'"${SIGNET_GATEWAY_PORT}"'/0.2/json-rpc"'
            fi
            abandon_block='
abandonOperators=["'"${AUTH_ADDR1}"'"]'
            sweep_block='

[rpc.sub.light.neutrino.userDepositSweep]
enable=true
intervalSeconds=3
minUtxos=1
feeRate=2
minConfirmations=1'
        fi
        # phase1 profile: omit the whole rgb20 section so the node starts BTC-only and
        # initRgb20Adapter skips (SidecarAddr empty).
        if rgb_enabled; then
            # The rgb profile needs the external btcd RPC for addrindex deposits, wallet
            # queries and broadcasts. The phase1 profile renders no btcRPC section at all so
            # the node runs in the production stage-one shape: pure neutrino P2P watch,
            # no external Bitcoin node dependency (broadcast falls back to the neutrino
            # chain client; the harness itself still uses the external node for faucet
            # funding and block waits).
            btc_rpc_block="

[rpc.sub.light.neutrino.btcRPC]
host=\"${SIGNET_BTC_RPC_HOST}\"
user=\"${SIGNET_BTC_RPC_USER}\"
pass=\"${SIGNET_BTC_RPC_PASS}\"
mode=\"http\"
disableTLS=false
certFile=\"${SIGNET_BTC_RPC_CERT_IN_CONTAINER}\""
            rgb_block="

[rpc.sub.light.neutrino.rgb20]
sidecarAddr=\"rgb-sidecar:50061\"
# Compose sidecar service name is non-loopback TCP (plaintext gRPC), test-only opt-in.
allowInsecureSidecarTCP=true${gateway_block}
testSignPsbt=true

[[rpc.sub.light.neutrino.rgb20.contracts]]
symbol=\"${SIGNET_RGB20_SYMBOL}\"
sidecarSymbol=\"${SIGNET_SIDECAR_SYMBOL}\"
assetId=\"${SIGNET_RGB20_ASSET_ID:-}\""
        fi

        cat >>"$ENV_DIR/$file" <<EOF

[rpc.sub.light]
clients=["neutrino"]
commitAddr="${auth_addr}"

[rpc.sub.light.neutrino]
isOfficialNode=${official}
netName="${SIGNET_BTC_NETWORK}"
connectPeers=["${SIGNET_BTC_P2P_HOST}"]
btcBlockInterval=2
blockConfirmations=1
mainChainConfirmations=1
btcWalletBirthday="${SIGNET_BTC_WALLET_BIRTHDAY}"
depositSource="${SIGNET_DEPOSIT_SOURCE}"
depositPollInterval="${SIGNET_DEPOSIT_POLL_INTERVAL}"
maxUtxoRescanTime=60${abandon_block}${sweep_block}${btc_rpc_block}

[rpc.sub.light.neutrino.tss]
peers=[]
threshold=3
rank=${rank}${rgb_block}
EOF
    done
    local btc_rpc_desc="${SIGNET_BTC_RPC_HOST}"
    if ! rgb_enabled; then btc_rpc_desc="omitted (pure P2P watch)"; fi
    local checkpoint_desc="unset" fork_desc="none"
    if [ -n "$cp_height" ]; then checkpoint_desc="${cp_height}:${cp_hash}"; fi
    if [ -n "$fork_height" ]; then fork_desc="${fork_height} (rgbx/lightclient Enable=${fork_height}, others Enable=0)"; fi
    log "configs: btcCheckpoint=${checkpoint_desc} mainForkEnableHeight=${fork_desc}"
    rl "configs rendered: profile=${SIGNET_PROFILE}, depositSource=${SIGNET_DEPOSIT_SOURCE}, netName=${SIGNET_BTC_NETWORK}, btcRPC=${btc_rpc_desc}, connectPeers=${SIGNET_BTC_P2P_HOST}, btcWalletBirthday=${SIGNET_BTC_WALLET_BIRTHDAY}, blockConfirmations=1, btcCheckpoint=${checkpoint_desc}, mainForkEnableHeight=${fork_desc}"
}

rewrite_tss_peers_only() {
    local csv="$1" file arr
    arr="$(echo "$csv" | awk -F, '{printf "["; for (i=1;i<=NF;i++){ if (i>1) printf ","; printf "\"%s\"", $i } printf "]"}')"
    [ "$arr" != "[]" ] || fail "empty TSS peer list"
    for file in chain33.para1.toml chain33.para2.toml chain33.para3.toml chain33.para4.toml; do
        perl -i -pe "s|^peers=.*|peers=${arr}|" "$ENV_DIR/$file"
    done
}

rewrite_asset_id_only() {
    local asset_id="$1" file
    for file in chain33.para1.toml chain33.para2.toml chain33.para3.toml chain33.para4.toml; do
        grep -q '^assetId=' "$ENV_DIR/$file" || fail "$file has no assetId line"
        perl -i -pe "s|^assetId=.*|assetId=\"${asset_id}\"|" "$ENV_DIR/$file"
    done
}

copy_para_toml_into_container() {
    local svc="$1"
    local cid
    cid="$(compose ps -q "$svc" | head -1)"
    [ -n "$cid" ] || fail "no running container for $svc"
    docker cp "$ENV_DIR/chain33.${svc}.toml" "${cid}:/root/chain33.${svc}.toml"
}

restart_paras() {
    local svc
    for svc in para1 para2 para3 para4; do copy_para_toml_into_container "$svc"; done
    compose restart para1 para2 para3 para4
    sleep 3
}

# ----- builds -----
build_binaries() {
    log "build linux chain33 binaries, gateway, and host helpers"
    local goarch
    goarch="${SIGNET_GOARCH:-$(cd "$REPO_ROOT" && go env GOARCH)}"
    (
        cd "$REPO_ROOT"
        CGO_ENABLED=0 GOOS=linux GOARCH="$goarch" go build -o "$ENV_DIR/bin/chain33" .
        CGO_ENABLED=0 GOOS=linux GOARCH="$goarch" go build -o "$ENV_DIR/bin/chain33-cli" github.com/33cn/plugin/cli
        CGO_ENABLED=0 GOOS=linux GOARCH="$goarch" go build -o "$ENV_DIR/bin/rgb-consignment-gateway" \
            ./plugin/dapp/lightclient/rpc/lightclient/neutrino/cmd/rgb-consignment-gateway
        CGO_ENABLED=0 go build -o "$ENV_DIR/bin/signet-btc" ./plugin/dapp/rgbx/cmd/ci/signet/_btc
        CGO_ENABLED=0 go build -o "$ENV_DIR/bin/signet-grpc" ./plugin/dapp/rgbx/cmd/ci/signet/_grpc
        CGO_ENABLED=0 go build -o "$ENV_DIR/bin/rgb-deposit-sign" ./plugin/dapp/rgbx/cmd/rgb-deposit-sign
    ) || fail "chain33/gateway build failed"
    build_seed_helper
}

# Static helper that installs/exports the neutrino header seed inside a throwaway container.
build_seed_helper() {
    local goarch
    goarch="${SIGNET_GOARCH:-$(cd "$REPO_ROOT" && go env GOARCH)}"
    (
        cd "$REPO_ROOT"
        CGO_ENABLED=0 GOOS=linux GOARCH="$goarch" go build -o "$SIGNET_SEED_BIN" \
            ./plugin/dapp/rgbx/cmd/ci/signet/_seed
    ) || fail "seed helper build failed"
}

build_sidecar_image() {
    local src="${SIGNET_SIDECAR_SRC:-$REPO_ROOT/plugin/dapp/lightclient/rpc/lightclient/neutrino/rgb-sidecar}"
    [ -f "$src/Dockerfile" ] || fail "sidecar source not found: $src"
    log "build sidecar image ${SIGNET_SIDECAR_IMAGE} from $src"
    docker build -t "$SIGNET_SIDECAR_IMAGE" "$src" || fail "sidecar image build failed"
}

# ----- neutrino header seed -----
# The seed directory holds block_headers.bin, reg_filter_headers.bin and seed.json. Installing it
# into empty para volumes before the containers start replaces the hours-long BIP157 header/filter
# download over the tunnel. The helper also rebuilds neutrino.db's header index from the flat
# files: neutrino cannot open a populated flat-file pair with a fresh index (it panics), and the
# index carries no TSS/wallet state, so the wallet stays fresh.

# Para volume names; SIGNET_SEED_VOLUMES overrides the list (space-separated).
seed_volume_names() {
    if [ -n "${SIGNET_SEED_VOLUMES:-}" ]; then
        echo "$SIGNET_SEED_VOLUMES"
        return 0
    fi
    local i
    for i in 1 2 3 4; do printf '%s ' "${COMPOSE_PROJECT_NAME}_signet-para${i}-data"; done
}

# Tip height the seed is allowed to reach. The live network tip when reachable, -1 otherwise
# (SIGNET_SEED_NETWORK_TIP overrides, which also makes the bound testable offline).
seed_network_tip() {
    if [ -n "${SIGNET_SEED_NETWORK_TIP:-}" ]; then
        echo "$SIGNET_SEED_NETWORK_TIP"
        return 0
    fi
    # Standalone `seed` may run without the tunnel/BTC credentials; do not spend the RPC timeout.
    if [ -n "${SIGNET_BTC_RPC_CERT:-}" ] && [ -r "${SIGNET_BTC_RPC_CERT}" ]; then
        btc_height 2>/dev/null || true
    fi
}

seed_run() {
    local mode="$1" volume="$2" max_tip="${3:-}"
    local mount="${volume}:/data"
    [ "$mode" = "copy" ] || mount="${mount}:ro"
    local -a args=(--rm --platform "$SIGNET_PLATFORM" \
        -v "$mount" \
        -v "${SIGNET_SEED_BIN}:/seed-index:ro" \
        -v "${SIGNET_NEUTRINO_SEED_DIR}:/seed" \
        "$SIGNET_SEED_IMAGE" /seed-index -mode "$mode" -net "$SIGNET_BTC_NETWORK")
    if [ "$mode" = "copy" ]; then
        args+=(-seed-dir /seed -data-dir /data/lightclient -max-tip "$max_tip")
    else
        args+=(-data-dir /data/lightclient -seed-dir /seed)
    fi
    docker run "${args[@]}"
}

# seed_copy [--no-create]: install the seed into every para volume that does not have it yet.
# Creating an empty volume up front is what lets the copy run before `compose up` creates them.
seed_copy() {
    local create=1
    [ "${1:-}" = "--no-create" ] && create=0
    local seed_dir="$SIGNET_NEUTRINO_SEED_DIR"
    if [ ! -s "$seed_dir/block_headers.bin" ] || [ ! -s "$seed_dir/reg_filter_headers.bin" ]; then
        log "neutrino seed: none in $seed_dir; headers will sync from the network"
        return 0
    fi
    [ -x "$SIGNET_SEED_BIN" ] || build_seed_helper
    local net_tip out rc vol
    log "neutrino seed: para lightclient data is ${PARA_DATA_MOUNT}/lightclient in-container"
    net_tip="$(seed_network_tip)"
    if [ -z "$net_tip" ]; then
        log "neutrino seed: network tip unavailable; skipping the reorg bound"
        net_tip=-1
    fi
    for vol in $(seed_volume_names); do
        if ! docker volume inspect "$vol" >/dev/null 2>&1; then
            if [ "$create" = "1" ]; then
                docker volume create "$vol" >/dev/null || fail "cannot create volume $vol"
            else
                log "neutrino seed: volume $vol absent; skip"
                continue
            fi
        fi
        rc=0
        out="$(seed_run copy "$vol" "$net_tip" 2>&1)" || rc=$?
        case "$rc" in
        0) log "neutrino seed -> $vol: $out" ;;
        2) log "WARN: neutrino seed refused for $vol: $(echo "$out" | tail -2); headers will sync from the network" ;;
        # Never make the seed a hard dependency: a failed install only costs the network sync.
        *) log "WARN: neutrino seed install into $vol failed: $(echo "$out" | tail -5); headers will sync from the network" ;;
        esac
    done
}

# seed_refresh: export the (current) node's flat files back into the seed directory.
seed_refresh() {
    local vol="${SIGNET_SEED_REFRESH_VOLUME:-${COMPOSE_PROJECT_NAME}_signet-para1-data}"
    local seed_dir="$SIGNET_NEUTRINO_SEED_DIR"
    if ! docker volume inspect "$vol" >/dev/null 2>&1; then
        log "neutrino seed refresh: volume $vol absent; skip"
        return 0
    fi
    [ -x "$SIGNET_SEED_BIN" ] || build_seed_helper
    mkdir -p "$seed_dir"
    local out rc
    rc=0
    out="$(seed_run export "$vol" 2>&1)" || rc=$?
    if [ "$rc" -ne 0 ]; then
        log "WARN: neutrino seed refresh skipped: $(echo "$out" | tail -3)"
        return 0
    fi
    log "neutrino seed refreshed: $out"
    rl "neutrino seed refreshed from ${vol}: $out"
}

# ----- wallet / accounts / DKG -----
save_seed_and_unlock() {
    local cli_name="$1"
    $cli_name seed save -p "$WALLET_PASS" -s "$WALLET_MNEMONIC" >/dev/null 2>&1 || true
    $cli_name wallet unlock -p "$WALLET_PASS" -t 0 >/dev/null 2>&1 || true
}

import_key_idempotent() {
    local cli_name="$1" key="$2" label="$3" out
    if out=$($cli_name account import_key -k "$key" -l "$label" 2>&1); then
        return 0
    fi
    echo "$out" | grep -q "ErrLabelHasUsed" && return 0
    fail "import_key $label failed: $out"
}

prepare_accounts() {
    save_seed_and_unlock main_cli
    import_key_idempotent main_cli "4257D8692EF7FE13C68B65D6A52F03933DB2FA5CE8FAF210B5B8B80C721CED01" minerAddr
    import_key_idempotent main_cli "$GENESIS_KEY" returnAddr
    main_cli send coins transfer -t "$USER_B_ADDR" -a 100 -k "$GENESIS_KEY" >/dev/null 2>&1 || true

    local i cli_name key
    for i in 1 2 3 4; do
        cli_name="para_cli para$i"
        key="$(eval echo \$AUTH_KEY$i)"
        save_seed_and_unlock "$cli_name"
        import_key_idempotent "$cli_name" "$key" "paraAuth$i"
    done
}

para_cli_for() { echo "para_cli $1"; }

wait_para_dht_discovery() {
    log "wait para DHT discovery"
    local i count
    for ((i = 0; i < 180; i++)); do
        container_running signet-para1 || fail "signet-para1 disappeared during DHT discovery"
        count="$(para_cli para1 net peer 2>/dev/null | jq -r '[.. | objects | .name? | strings] | .[]' 2>/dev/null | sort -u | sed '/^$/d' | wc -l | xargs)"
        if [ "${count:-0}" -ge 4 ]; then
            log "DHT ready: para1 sees ${count} peers after ${i}s"
            return 0
        fi
        sleep 1
    done
    fail "DHT peer discovery timeout"
}

discover_tss_peer_names() {
    para_cli para1 net peer 2>/dev/null |
        jq -r '[.. | objects | .name? | strings] | .[]' 2>/dev/null |
        sort -u | sed '/^$/d' | head -4 | paste -sd, -
}

setup_para_nodegroup_on_main() {
    log "setup para nodegroup on main chain"
    local existing cnt
    existing="$(main_cli para nodegroup addrs --paraName="$PARA_TITLE" 2>/dev/null | jq -r '.value // empty' || true)"
    cnt="$(echo "$existing" | tr ',' '\n' | sed '/^$/d' | wc -l | xargs)"
    if [ "${cnt:-0}" -ge 1 ]; then
        log "nodegroup already exists (${cnt} addrs), skip"
        return 0
    fi
    local i
    for i in 1 2 3 4; do
        local addr key
        addr="$(eval echo \$AUTH_ADDR$i)"
        key="$(eval echo \$AUTH_KEY$i)"
        main_cli send coins transfer -t "$addr" -a 100 -k "$GENESIS_KEY" >/dev/null
        main_cli send coins send_exec -e paracross -a 20 -k "$key" >/dev/null
    done
    local addrs apply_hash approve_hash
    addrs="${AUTH_ADDR1},${AUTH_ADDR2},${AUTH_ADDR3},${AUTH_ADDR4}"
    apply_hash="$(main_cli send para nodegroup apply --paraName="$PARA_TITLE" -a "$addrs" -c 5 -k "$AUTH_KEY1")"
    [ "${#apply_hash}" -eq 66 ] || fail "nodegroup apply hash bad: $apply_hash"
    tx_wait main_cli "$apply_hash"
    approve_hash="$(main_cli send para nodegroup approve --paraName="$PARA_TITLE" -i "$apply_hash" -c 5 -k "$AUTH_KEY1")"
    [ "${#approve_hash}" -eq 66 ] || fail "nodegroup approve hash bad: $approve_hash"
    tx_wait main_cli "$approve_hash"
    main_cli para nodegroup addrs --paraName="$PARA_TITLE"
}

wait_auto_dkg_commit() {
    log "wait DKG commit (BTC CrossChainInfo.tssAddress)"
    local i info
    for ((i = 0; i < SIGNET_DKG_TIMEOUT_SEC; i++)); do
        container_running signet-main || fail "signet-main disappeared while waiting for DKG"
        container_running signet-para1 || fail "signet-para1 disappeared while waiting for DKG"
        info="$(main_cli rgbx getCrossChainInfo -s BTC 2>/dev/null || true)"
        if echo "$info" | jq -e '(.tssAddress // "") != ""' >/dev/null 2>&1; then
            SIGNET_TSS_PUBKEY="$(echo "$info" | jq -r '.pubkey // empty')"
            SIGNET_TSS_ADDRESS="$(echo "$info" | jq -r '.tssAddress // empty')"
            save_runtime
            log "DKG done: tssAddress=${SIGNET_TSS_ADDRESS} pubkey=${SIGNET_TSS_PUBKEY}"
            rl "DKG complete: tssAddress=\`${SIGNET_TSS_ADDRESS}\` pubkey=\`${SIGNET_TSS_PUBKEY}\`"
            return 0
        fi
        sleep 1
    done
    fail "DKG commit timeout after ${SIGNET_DKG_TIMEOUT_SEC}s"
}

# ----- snapshots -----
backup_state() {
    local name="$1"
    local dst="$ENV_DIR/backups/$name"
    mkdir -p "$dst"
    log "snapshot chain33/TSS state -> $dst"
    local vol short
    for short in main-data para1-data para2-data para3-data para4-data; do
        docker run --rm \
            -v "${COMPOSE_PROJECT_NAME}_signet-${short}:/data:ro" \
            -v "$dst:/backup" \
            alpine:3.20 tar czf "/backup/${short}.tgz" -C /data . \
            || fail "snapshot of ${short} failed"
    done
    if rgb_enabled; then
        tar czf "$dst/sidecar-data.tgz" -C "$SIGNET_SIDECAR_DATA_DIR" . || true
    fi
    cp -a "$ENV_DIR"/chain33.test.toml "$ENV_DIR"/chain33.para*.toml "$dst"/ 2>/dev/null || true
    cp -a "$RUNTIME_ENV" "$dst"/ 2>/dev/null || true
    LAST_BACKUP_DIR="$dst"
    rl "snapshot \`$name\` written to \`$dst\`"
}

# =====================================================================
# up: stack + DKG
# =====================================================================
cmd_up() {
    preflight
    save_runtime
    render_configs
    build_binaries
    if rgb_enabled; then build_sidecar_image; fi
    # Install the header seed into the (not yet started) para volumes: neutrino cannot start
    # usefully without it and the sync over the tunnel takes hours.
    seed_copy
    local -a stack_services=(main para1 para2 para3 para4)
    if rgb_enabled; then
        stack_services+=(gateway rgb-sidecar)
        log "start stack (profile=${SIGNET_PROFILE}: main + para1..4 + gateway + rgb-sidecar)"
    else
        # phase1 profile: BTC cross-chain only; no gateway, no rgb-sidecar. Remove them if a
        # previous rgb-profile run left the containers behind (compose up does not treat a
        # defined-but-unselected service as an orphan).
        log "start stack (profile=${SIGNET_PROFILE}: main + para1..4, BTC-only; gateway/sidecar removed)"
        compose rm -sf gateway rgb-sidecar >/dev/null 2>&1 || true
    fi
    # The sidecar is normally left running by phase 1. A resume after the whole stack was
    # stopped must start it here too: phase 2's bridge HTTP readiness waits for the sidecar
    # connection, so without it the sign-psbt endpoint never comes up.
    compose up -d --build --remove-orphans "${stack_services[@]}"
    wait_container signet-main 60
    wait_cli_ready main_cli signet-main
    local i
    for i in 1 2 3 4; do wait_cli_ready "para_cli para$i" "signet-para$i"; done
    prepare_accounts

    wait_para_dht_discovery
    local peers
    peers="$(discover_tss_peer_names)"
    [ -n "$peers" ] || fail "cannot discover TSS peers"
    log "discovered TSS peers: $peers"
    rewrite_tss_peers_only "$peers"

    setup_para_nodegroup_on_main

    log "restart para nodes so TSS init re-runs after nodegroup approval"
    # Start of the pre-fork log window: the hold after the restart scans para logs from here so
    # TSS startup errors are included.
    PREFORK_LOG_SINCE="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    restart_paras
    for i in 1 2 3 4; do wait_cli_ready "para_cli para$i" "signet-para$i"; done
    prepare_accounts
    # Fork simulation (after the restart, before DKG): hold/observe the para fork gate while
    # main is below H, then advance the solo main chain to H. No-op when the simulation is off
    # or the main chain is already past H.
    advance_main_to_fork_height

    wait_auto_dkg_commit
    rl "stack up: main height=$(main_cli block last_header | jq -r .height)"
}

# =====================================================================
# phase 0: checks without broadcasting BTC
# =====================================================================
cmd_phase0() {
    rl ""
    if rgb_enabled; then
        rl "## Phase 0 — stack / DKG / chain33 basics / sidecar health / deposit address (no BTC tx)"
    else
        rl "## Phase 0 — stack / DKG / chain33 basics / deposit address (no BTC tx; profile=phase1, BTC-only)"
    fi
    preflight

    # Stage-one production shape assertions: no RGB component, BTC-only config, official para1.
    if ! rgb_enabled; then
        local pcfg
        for pcfg in chain33.para1.toml chain33.para2.toml chain33.para3.toml chain33.para4.toml; do
            [ -f "$pcfg" ] || fail "$pcfg missing (run ./run.sh up first)"
            grep -q "^depositSource=\"${SIGNET_DEPOSIT_SOURCE}\"" "$pcfg" ||
                fail "$pcfg: depositSource does not match SIGNET_DEPOSIT_SOURCE=${SIGNET_DEPOSIT_SOURCE}"
            ! grep -q '^\[rpc.sub.light.neutrino.rgb20\]' "$pcfg" ||
                fail "$pcfg: phase1 profile must not render [rpc.sub.light.neutrino.rgb20]"
            ! grep -q '^\[rpc\.sub\.light\.neutrino\.btcRPC\]' "$pcfg" ||
                fail "$pcfg: phase1 profile must be pure P2P watch without a Bitcoin node (remove [rpc.sub.light.neutrino.btcRPC])"
            grep -q '^btcWalletBirthday="' "$pcfg" ||
                fail "$pcfg: btcWalletBirthday missing (re-run ./run.sh up to render the configs)"
        done
        grep -q '^isOfficialNode=true' chain33.para1.toml ||
            fail "chain33.para1.toml: official node must have isOfficialNode=true"
        for pcfg in chain33.para2.toml chain33.para3.toml chain33.para4.toml; do
            grep -q '^isOfficialNode=false' "$pcfg" || fail "$pcfg: non-official node must have isOfficialNode=false"
        done
        if container_running signet-gateway; then
            fail "profile=phase1 must not have signet-gateway running"
        fi
        if container_running signet-rgb-sidecar; then
            fail "profile=phase1 must not have signet-rgb-sidecar running"
        fi
        [ "$SIGNET_DEPOSIT_SOURCE" = "watch" ] ||
            fail "profile=phase1 requires depositSource=watch (got ${SIGNET_DEPOSIT_SOURCE})"
        rl "profile check: BTC-only (no rgb20/btcRPC config, no gateway/sidecar), official=para1, depositSource=${SIGNET_DEPOSIT_SOURCE}"
    fi

    # chain33 basics
    local h0 h1
    h0="$(main_cli block last_header | jq -r '.height')"
    log "chain33 main height=$h0"
    local before after
    before="$(query_coins_balance "$USER_B_ADDR")"
    main_cli send coins transfer -t "$USER_B_ADDR" -a 1 -k "$GENESIS_KEY" >/dev/null
    sleep 2
    after="$(query_coins_balance "$USER_B_ADDR")"
    log "chain33 transfer check: $before -> $after"
    awk -v a="$after" -v b="$before" 'BEGIN{exit !(a > b)}' || fail "chain33 transfer did not increase balance"
    h1="$(main_cli block last_header | jq -r '.height')"
    [ "$h1" -gt "$h0" ] || fail "chain33 main height did not advance ($h0 -> $h1)"
    rl "chain33 basics: block $h0->$h1, transfer $before->$after (asset query/account list OK)"
    rl "  command: \`docker exec signet-main /root/chain33-cli --conf=chain33.test.toml block last_header\`"

    # DKG facts
    local info
    info="$(main_cli rgbx getCrossChainInfo -s BTC)"
    echo "$info" | jq -e '(.tssAddress // "") != ""' >/dev/null || fail "BTC CrossChainInfo has no tssAddress"
    SIGNET_TSS_PUBKEY="$(echo "$info" | jq -r '.pubkey')"
    SIGNET_TSS_ADDRESS="$(echo "$info" | jq -r '.tssAddress')"
    save_runtime
    rl "DKG: tssAddress=\`${SIGNET_TSS_ADDRESS}\`, pubkey=\`${SIGNET_TSS_PUBKEY}\`"

    # snapshot right after DKG (so a rebuild never needs a new DKG / asset)
    backup_state "dkg-$(date +%Y%m%d-%H%M%S)"
    SIGNET_DKG_BACKUP="$LAST_BACKUP_DIR"
    save_runtime

    # sidecar gRPC health (asset is issued in phase 1; empty list is fine here)
    if rgb_enabled; then
        export SIGNET_TSS_PUBKEY
        compose up -d rgb-sidecar
        wait_container signet-rgb-sidecar 60
        local grpc_out=""
        for i in $(seq 1 60); do
            if grpc_out="$("$ENV_DIR/bin/signet-grpc" -addr "127.0.0.1:${SIGNET_SIDECAR_GRPC_PORT}" -timeout 5s 2>&1)"; then
                break
            fi
            container_running signet-rgb-sidecar || fail "sidecar container disappeared during gRPC health check"
            sleep 1
        done
        echo "$grpc_out" | grep -q "ListAssets OK" || fail "sidecar gRPC health failed: $grpc_out"
        rl "sidecar gRPC health: ${grpc_out//$'\n'/; }"
        # Stop it: phase 1 issues into the same data dir and needs exclusive access.
        compose stop rgb-sidecar >/dev/null 2>&1 || true
    else
        log "profile=${SIGNET_PROFILE}: skip sidecar gRPC health (BTC-only)"
    fi

    # deposit-address derivation (chain33 action only; no BTC broadcast)
    local dep_addr reg_hash reg_bare
    dep_addr="$(rgbx_query GetDepositAddress "{\"data\":\"${USER_MAIN_ADDR}\"}" | jq -r '.result.address // empty' 2>/dev/null || true)"
    if [ -z "$dep_addr" ]; then
        reg_hash="$(send_main_rgbx_action RegisterDepositScript '{}' "$USER_MAIN_KEY")"
        reg_bare="$(normalize_tx_hash "$reg_hash")"
        wait_main_tx_committed "$reg_bare" >/dev/null
        log "RegisterDepositScript tx=$reg_bare"
        local i2
        for ((i2 = 0; i2 < 60; i2++)); do
            dep_addr="$(rgbx_query GetDepositAddress "{\"data\":\"${USER_MAIN_ADDR}\"}" | jq -r '.result.address // empty' 2>/dev/null || true)"
            [ -n "$dep_addr" ] && break
            container_running signet-para1 || fail "signet-para1 disappeared while waiting for deposit address"
            sleep 1
        done
    fi
    [ -n "$dep_addr" ] || fail "deposit address empty after RegisterDepositScript"
    case "$dep_addr" in
    tb1q*) ;;
    *) fail "deposit address is not a signet P2WSH address: $dep_addr" ;;
    esac
    rl "deposit-address derivation: user=${USER_MAIN_ADDR} -> \`${dep_addr}\` (no BTC broadcast, depositSource=${SIGNET_DEPOSIT_SOURCE})"
    rl "**Phase 0 PASS**"
}

# ----- chain33 raw-JSON helpers (host side) -----
rgbx_query() {
    local func_name="$1" payload="$2" out="" i
    for ((i = 0; i < 30; i++)); do
        out="$(curl -s --noproxy '*' -m 5 -X POST "http://127.0.0.1:${SIGNET_MAIN_JRPC_PORT}" \
            -H 'Content-Type: application/json' \
            -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"Chain33.Query\",\"params\":[{\"execer\":\"rgbx\",\"funcName\":\"${func_name}\",\"payload\":${payload}}]}")"
        [ -n "$out" ] && { printf '%s' "$out"; return 0; }
        sleep 1
    done
    return 0
}

normalize_tx_hash() { echo "$1" | tr 'A-Z' 'a-z' | sed 's/^0x//'; }

send_main_rgbx_action() {
    local action="$1" payload="$2" key="$3"
    local created raw signed sent
    created="$(curl -s --noproxy '*' -X POST "http://127.0.0.1:${SIGNET_MAIN_JRPC_PORT}" \
        -H 'Content-Type: application/json' \
        -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"Chain33.CreateTransaction\",\"params\":[{\"execer\":\"rgbx\",\"actionName\":\"${action}\",\"payload\":${payload}}]}")"
    raw="$(echo "$created" | jq -r '.result // empty')"
    [ -n "$raw" ] || fail "CreateTransaction ${action} failed: $(echo "$created" | head -c 400)"
    signed="$(main_cli wallet sign -d "$raw" -k "$key")"
    signed="$(echo "$signed" | tr -d '\r' | tail -1)"
    sent="$(main_cli wallet send -d "$signed")"
    sent="$(echo "$sent" | tr -d '\r' | tail -1)"
    [ "${#sent}" -eq 66 ] || fail "${action}: wallet send returned no 0x hash: $sent"
    echo "$sent"
}

# send_main_exec_action <execer> <action> <payload-json> <key>: the same CreateTransaction path
# for actions the CLI does not expose (phase4 uses it for the ticket executor's `Topen`).
send_main_exec_action() {
    local execer="$1" action="$2" payload="$3" key="$4"
    local created raw signed sent
    created="$(curl -s --noproxy '*' -X POST "http://127.0.0.1:${SIGNET_MAIN_JRPC_PORT}" \
        -H 'Content-Type: application/json' \
        -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"Chain33.CreateTransaction\",\"params\":[{\"execer\":\"${execer}\",\"actionName\":\"${action}\",\"payload\":${payload}}]}")"
    raw="$(echo "$created" | jq -r '.result // empty')"
    [ -n "$raw" ] || fail "CreateTransaction ${execer}/${action} failed: $(echo "$created" | head -c 400)"
    signed="$(main_cli wallet sign -d "$raw" -k "$key")"
    signed="$(echo "$signed" | tr -d '\r' | tail -1)"
    sent="$(main_cli wallet send -d "$signed")"
    sent="$(echo "$sent" | tr -d '\r' | tail -1)"
    [ "${#sent}" -eq 66 ] || fail "${execer}/${action}: wallet send returned no 0x hash: $sent"
    echo "$sent"
}

wait_main_tx_committed() {
    local bare="$1" retries="${2:-120}" i height
    for ((i = 0; i < retries; i++)); do
        height="$(main_cli tx query -s "$bare" 2>/dev/null | jq -r '.height // 0' || true)"
        if [[ "$height" =~ ^[0-9]+$ ]] && [ "$height" -gt 0 ]; then
            echo "$height"
            return 0
        fi
        sleep 1
    done
    fail "main-chain tx not committed: $bare"
}

query_rgb20_units() {
    local addr="$1"
    curl -s --noproxy '*' -X POST "http://127.0.0.1:${SIGNET_MAIN_JRPC_PORT}" \
        -H 'Content-Type: application/json' \
        -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"Chain33.GetBalance\",\"params\":[{\"addresses\":[\"${addr}\"],\"execer\":\"rgbx\",\"asset_exec\":\"rgbx\",\"asset_symbol\":\"X${SIGNET_RGB20_SYMBOL}\"}]}" |
        jq -r '.result[0].balance // "0"'
}

# Consensus-state terminal value of a burn: "" (locked) | "settled" | "released".
# The user balance drops into the lock address as soon as the withdraw tx executes, so the
# balance alone does not prove the bridge paid out and burned; this does.
query_withdraw_final_state() {
    local burn_hash="$1"
    rgbx_query GetWithdrawFinalState "{\"data\":\"${burn_hash}\"}" | jq -r '.result.data // empty'
}

query_xbtc_balance() {
    # Raw min units (sats). `asset balance` truncates the display to 4 decimals, so a valid
    # 2,500-sat deposit (0.000025 XBTC) prints as 0.0000 and any >= comparison fails.
    curl -s --noproxy '*' -X POST "http://127.0.0.1:${SIGNET_MAIN_JRPC_PORT}" \
        -H 'Content-Type: application/json' \
        -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"Chain33.GetBalance\",\"params\":[{\"addresses\":[\"$1\"],\"execer\":\"rgbx\",\"asset_exec\":\"rgbx\",\"asset_symbol\":\"XBTC\"}]}" |
        jq -r '.result[0].balance // "0"'
}

query_coins_balance() {
    main_cli account balance -a "$1" |
        jq -r '[.execAccount[]? | select(.execer == "coins") | .account.balance] | first // "0"'
}

# wait_units <addr> <symbol:rgb20|xbtc> <min-units-as-display> ... implemented below
rgb20_min_probe() {
    local addr="$1" want="$2" got
    container_running signet-main || return "$WAIT_INVALIDATED"
    got="$(query_rgb20_units "$addr")"
    [[ "$got" =~ ^[0-9]+$ ]] || return 1
    [ "$got" -ge "$want" ] || return 1
    printf '%s' "$got"
}

xbtc_min_probe() {
    local addr="$1" want="$2" got
    container_running signet-main || return "$WAIT_INVALIDATED"
    got="$(query_xbtc_balance "$addr")"
    [[ "$got" =~ ^[0-9]+$ ]] || return 1
    [ "$got" -ge "$want" ] || return 1
    printf '%s' "$got"
}

wait_rgb20_units() {
    local addr="$1" want="$2" timeout="${3:-$SIGNET_BALANCE_TIMEOUT_SEC}"
    wait_until "$timeout" 2 "RGB20 balance >= ${want} for ${addr}" rgb20_min_probe "$addr" "$want"
    echo "$WAIT_CONVERGED_OUT"
}

wait_xbtc_balance() {
    local addr="$1" want="$2" timeout="${3:-$SIGNET_BALANCE_TIMEOUT_SEC}"
    wait_until "$timeout" 2 "XBTC balance >= ${want} for ${addr}" xbtc_min_probe "$addr" "$want"
    echo "$WAIT_CONVERGED_OUT"
}

bridge_http_probe() {
    local code
    container_running signet-para1 || return "$WAIT_INVALIDATED"
    code="$(docker exec signet-para1 curl -s -o /dev/null -w '%{http_code}' --max-time 2 http://127.0.0.1:17000/ 2>/dev/null | tail -1 || true)"
    case "$code" in
    [0-9][0-9][0-9]) ;;
    *) code=000 ;;
    esac
    if [ "$code" != "000" ] && [ "$code" -lt 500 ]; then
        printf '%s' "$code"
        return 0
    fi
    return 1
}

wait_bridge_http_ready() {
    log "wait bridge rgb20 HTTP (sign-psbt endpoint) ready"
    wait_until "$SIGNET_BRIDGE_READY_TIMEOUT_SEC" 1 "bridge rgb20 HTTP" bridge_http_probe
    log "bridge rgb20 HTTP ready (status=${WAIT_CONVERGED_OUT})"
}

wait_header_sync() {
    log "wait for the signet header relay to catch up (chain33 lightcli btc last)"
    local deadline; deadline=$(( $(date +%s) + SIGNET_HEADER_SYNC_TIMEOUT_SEC ))
    local last_print=0 last_report=0 btc chain last_ok down
    last_ok=$(date +%s)
    while :; do
        container_running signet-main || fail "signet-main disappeared during header sync"
        container_running signet-para1 || fail "signet-para1 disappeared during header sync"
        btc="$(btc_height || true)"
        if [ -z "$btc" ]; then
            rpc_outage_begin
            tunnel_ensure
            down=$(( $(date +%s) - last_ok ))
            if [ "$last_report" -eq 0 ] || [ $(( $(date +%s) - last_report )) -ge 30 ]; then
                log "WARN: BTC RPC unreachable (${down}s down) during header sync"
                last_report=$(date +%s)
            fi
            [ "$down" -lt "$SIGNET_RPC_OUTAGE_GRACE_SEC" ] ||
                fail "BTC RPC unreachable for ${down}s (grace ${SIGNET_RPC_OUTAGE_GRACE_SEC}s) during header sync"
            sleep 5
            continue
        fi
        rpc_outage_end
        last_ok=$(date +%s)
        chain="$(main_cli lightcli btc last 2>/dev/null | jq -r '.height // 0' 2>/dev/null || echo 0)"
        [[ "$chain" =~ ^[0-9]+$ ]] || chain=0
        if [ $(( $(date +%s) - last_print )) -ge 30 ]; then
            log "header sync: chain33 btc tip=$chain / btcd tip=$btc (lag $((btc - chain)))"
            last_print=$(date +%s)
        fi
        if [ "$chain" -ge $((btc - 2)) ]; then
            log "header relay caught up: chain=$chain btc=$btc"
            rl "header relay caught up: chain33 btc tip=$chain, btcd tip=$btc"
            return 0
        fi
        [ "$(date +%s)" -le "$deadline" ] || fail "header sync timeout: chain=$chain btc=$btc"
        sleep 10
    done
}

# The watch-only wallet (and therefore deposit detection) only sees blocks once neutrino's
# BIP157 filter headers are current. `isCurrent` is the service's own verdict (headers+filters).
wait_wallet_sync() {
    log "wait for the neutrino wallet/filter view to become current"
    local deadline; deadline=$(( $(date +%s) + SIGNET_HEADER_SYNC_TIMEOUT_SEC ))
    local last_print=0 line
    while :; do
        container_running signet-para1 || fail "signet-para1 disappeared during wallet sync"
        line="$(compose logs --since 5m para1 2>/dev/null | grep 'checkTip' | tail -1 || true)"
        if [ -n "$line" ] && echo "$line" | grep -q "isCurrent.*true"; then
            log "wallet/filter view current: $line"
            rl "neutrino wallet/filter view current: $(echo "$line" | sed 's/.*checkTip *//')"
            return 0
        fi
        if [ $(( $(date +%s) - last_print )) -ge 60 ]; then
            log "wallet sync: ${line:-no checkTip line yet}"
            last_print=$(date +%s)
        fi
        [ "$(date +%s)" -le "$deadline" ] || fail "wallet/filter sync timeout (last: ${line:-none})"
        sleep 15
    done
}

# =====================================================================
# phase 1: TSS funding, asset issuance, minimal BTC deposit + withdrawal
# =====================================================================
# Derive the DKG P2WPKH address and fund it with two confirmed UTXOs (one RGB genesis seal, one
# plain BTC pool UTXO for withdrawals). BTC-only (phase1 profile) and RGB runs both need this.
fund_tss_address() {
    local tss_pub tss_addr
    tss_pub="$(main_cli rgbx getCrossChainInfo -s BTC | jq -r '.pubkey')"
    [ -n "$tss_pub" ] || fail "TSS pubkey empty before funding"
    tss_addr="$("$ENV_DIR/bin/signet-btc" derive-p2wpkh --net "$SIGNET_BTC_NETWORK" --pubkey "$tss_pub")"
    SIGNET_TSS_PUBKEY="$tss_pub"
    SIGNET_TSS_ADDRESS="$tss_addr"
    save_runtime
    log "TSS address: $tss_addr"

    # Fund two separate outputs so one becomes the RGB genesis seal and the other stays a plain
    # BTC pool UTXO (RGB seals are excluded from the withdrawal fee pool). On a resume the address
    # may already be funded: skip a second funding tx and reuse those UTXOs.
    local outs h0 txout count txid
    count="$(btc_utxo_count "$tss_addr")"
    if [ "${count:-0}" -ge 2 ]; then
        log "TSS address already has ${count} confirmed UTXO(s); skip funding"
    else
        outs="$(echo "$SIGNET_TSS_FUND_OUTPUTS" | awk -F, -v a="$tss_addr" '{for(i=1;i<=NF;i++) printf "%s%s:%s", (i>1?",":""), a, $i}')"
        h0="$(btc_height)"
        [ -n "$h0" ] || fail "cannot read BTC height before funding the TSS address"
        txout="$("$ENV_DIR/bin/signet-btc" send --net "$SIGNET_BTC_NETWORK" \
            --rpc-host "$SIGNET_BTC_RPC_HOST_LOCAL" --rpc-user "$SIGNET_BTC_RPC_USER" \
            --rpc-pass "$SIGNET_BTC_RPC_PASS" --rpc-cert "$SIGNET_BTC_RPC_CERT" \
            --wif "$SIGNET_FUNDING_WIF" --outputs "$outs" --fee-sats "$SIGNET_BTC_MIN_FEE_SATS")"
        txid="$(echo "$txout" | sed -n 's/^txid=//p')"
        [ -n "$txid" ] || fail "TSS funding tx failed: $txout"
        log "TSS funding tx=$txid outputs=$outs; waiting for confirmation"
        rl "TSS funding: tx \`$txid\` -> ${outs} (fee ${SIGNET_BTC_MIN_FEE_SATS} sats)"
        wait_btc_tx_confirmed "$txid"
        count="$(btc_utxo_count "$tss_addr")"
    fi
    [ "${count:-0}" -ge 2 ] || fail "TSS address has fewer than 2 UTXOs after funding (got ${count:-0})"
}

issue_asset() {
    if [ -n "${SIGNET_RGB20_ASSET_ID:-}" ]; then
        log "asset id already configured: ${SIGNET_RGB20_ASSET_ID}; skip issuance"
        # The sidecar is stopped before issuance (phase0 also stops it for exclusive DB
        # access), so a rerun that skips issuance must still bring it back up.
        compose up -d rgb-sidecar
        wait_container signet-rgb-sidecar 60
        local i grpc_out=""
        for i in $(seq 1 60); do
            if grpc_out="$("$ENV_DIR/bin/signet-grpc" -addr "127.0.0.1:${SIGNET_SIDECAR_GRPC_PORT}" -timeout 5s 2>&1)"; then break; fi
            container_running signet-rgb-sidecar || fail "sidecar disappeared while restarting after skipped issuance"
            sleep 1
        done
        echo "$grpc_out" | grep -q "ListAssets OK" || fail "sidecar gRPC unhealthy after skipped issuance: $grpc_out"
        return 0
    fi
    fund_tss_address
    local tss_pub
    tss_pub="$SIGNET_TSS_PUBKEY"

    # Stop the sidecar (it may be running from phase 0) so issue_usdt gets exclusive DB access.
    compose stop rgb-sidecar >/dev/null 2>&1 || true
    log "issue RGB20 asset under TSS pubkey $tss_pub"
    local out asset_id
    out="$(compose run --rm --no-deps -T \
        -e RGB_SIDECAR_DATA_DIR=/data \
        -e RGB_SIDECAR_TSS_PUBKEY="$tss_pub" \
        -e RGB_BTC_NETWORK="$SIGNET_BTC_NETWORK" \
        -e RGB_BITCOIND_RPC="$SIGNET_BTC_RPC_HOST" \
        -e RGB_BITCOIND_USER="$SIGNET_BTC_RPC_USER" \
        -e RGB_BITCOIND_PASS="$SIGNET_BTC_RPC_PASS" \
        -e RGB_BITCOIND_CERT="$SIGNET_BTC_RPC_CERT_IN_CONTAINER" \
        rgb-sidecar /sidecar/issue_usdt 2>&1)" || fail "issue_usdt failed: $(echo "$out" | tail -20)"
    echo "$out" | tail -8
    echo "$out" | grep -q "ISSUE-DONE" || fail "issue_usdt did not complete: $(echo "$out" | tail -20)"
    asset_id="$(echo "$out" | sed -n 's/^issued [^ ]* asset_id=\(.*\)$/\1/p' | head -1 | tr -d '\r')"
    assert_non_empty "$asset_id" "cannot read issued asset id from issue_usdt output"
    SIGNET_RGB20_ASSET_ID="$asset_id"
    SIGNET_ASSET_SEAL="$(echo "$out" | sed -n 's/^seal: outpoint=\([^ ]*\) .*/\1/p' | head -1)"
    save_runtime
    log "issued asset: $asset_id (seal ${SIGNET_ASSET_SEAL:-unknown})"
    rl "asset issued: \`${SIGNET_RGB20_SYMBOL}\` (sidecar symbol ${SIGNET_SIDECAR_SYMBOL}) assetId=\`${asset_id}\`, genesis seal \`${SIGNET_ASSET_SEAL:-?}\`"

    # Start the sidecar and hand the asset id to the bridge.
    export SIGNET_TSS_PUBKEY="$tss_pub"
    compose up -d rgb-sidecar
    wait_container signet-rgb-sidecar 60
    local grpc_out="" i
    for i in $(seq 1 60); do
        if grpc_out="$("$ENV_DIR/bin/signet-grpc" -addr "127.0.0.1:${SIGNET_SIDECAR_GRPC_PORT}" -timeout 5s 2>&1)"; then break; fi
        container_running signet-rgb-sidecar || fail "sidecar disappeared after issuance"
        sleep 1
    done
    echo "$grpc_out" | grep -q "ListAssets OK" || fail "sidecar gRPC unhealthy after issuance: $grpc_out"
    rl "sidecar assets: ${grpc_out//$'\n'/; }"

    rewrite_asset_id_only "$asset_id"
    log "inject contracts.assetId into para1-4 and restart light clients"
    restart_paras
    for i in 1 2 3 4; do wait_cli_ready "para_cli para$i" "signet-para$i"; done
    prepare_accounts
    wait_bridge_http_ready
    wait_on_chain_precision "$SIGNET_RGB20_SYMBOL" "$SIGNET_RGB20_PRECISION"
}

wait_on_chain_precision() {
    local symbol="$1" want="$2" i info precision
    for ((i = 0; i < 180; i++)); do
        container_running signet-main || fail "signet-main disappeared while waiting for precision"
        info="$(main_cli rgbx getCrossChainInfo -s "$symbol" 2>/dev/null || true)"
        precision="$(echo "$info" | jq -r '.precision // empty' 2>/dev/null || true)"
        if [ "$precision" = "$want" ]; then
            log "on-chain precision for $symbol = $want"
            return 0
        fi
        sleep 1
    done
    fail "on-chain precision for $symbol not set to $want"
}

btc_received_total() {
    "$ENV_DIR/bin/signet-btc" received --rpc-host "$SIGNET_BTC_RPC_HOST_LOCAL" \
        --rpc-user "$SIGNET_BTC_RPC_USER" --rpc-pass "$SIGNET_BTC_RPC_PASS" \
        --rpc-cert "$SIGNET_BTC_RPC_CERT" --address "$1" | sed -n 's/^total_received=//p'
}

deposit_btc() {
    local label="$1" amount="${2:-$SIGNET_BTC_DEPOSIT_SATS}"
    log "BTC deposit ($label): ${amount} sats to the registered P2WSH address"
    local dep_addr before after h0 txid out
    dep_addr="$(rgbx_query GetDepositAddress "{\"data\":\"${USER_MAIN_ADDR}\"}" | jq -r '.result.address // empty')"
    [ -n "$dep_addr" ] || fail "deposit address empty (run phase0 first)"
    # The official node persists the imported script (wallet + sidecar registry). After a
    # container restart the "watch set grown" log is not re-emitted for an already-known script,
    # so check the persisted registry first and fall back to the log for a new registration.
    # With depositSource=watch (phase1 profile) there is no sidecar registry: the para1
    # "watch set grown" log is the only evidence, and deposits are then discovered from the
    # btcwallet notification stream once the filter view is current (wait_wallet_sync).
    local i known=false
    for ((i = 0; i < 180; i++)); do
        container_running signet-para1 || fail "signet-para1 disappeared while waiting for watch set"
        # Sidecar registry evidence only exists in the rgb profile. Without this profile gate a
        # stale sidecar data dir from an earlier rgb run would mask a missing watch import.
        if rgb_enabled && grep -Rqs "\"user_id\"[[:space:]]*:[[:space:]]*\"${USER_MAIN_ADDR}\"" \
            "$SIGNET_SIDECAR_DATA_DIR/user_scripts" 2>/dev/null; then
            known=true
            break
        fi
        if compose logs para1 2>/dev/null | perl -pe 's/\e\[[0-9;]*m//g' |
            grep -E "watch set grown.*userID=${USER_MAIN_ADDR}|loadDepositScripts done.*btcScripts=[1-9][0-9]*.*walletWatching=true" >/dev/null; then
            known=true
            break
        fi
        sleep 1
    done
    [ "$known" = true ] ||
        fail "official node did not import the deposit script for ${USER_MAIN_ADDR} within 180s"

    before="$(query_xbtc_balance "$USER_MAIN_ADDR")"
    await_btc_rpc
    h0="$(btc_height)"
    [ -n "$h0" ] || fail "cannot read BTC height before BTC deposit"
    out="$("$ENV_DIR/bin/signet-btc" send --net "$SIGNET_BTC_NETWORK" \
        --rpc-host "$SIGNET_BTC_RPC_HOST_LOCAL" --rpc-user "$SIGNET_BTC_RPC_USER" \
        --rpc-pass "$SIGNET_BTC_RPC_PASS" --rpc-cert "$SIGNET_BTC_RPC_CERT" \
        --wif "$SIGNET_FUNDING_WIF" --to "$dep_addr" --amount-sats "$amount" \
        --fee-sats "$SIGNET_BTC_MIN_FEE_SATS")"
    txid="$(echo "$out" | sed -n 's/^txid=//p')"
    [ -n "$txid" ] || fail "BTC deposit broadcast failed: $out"
    log "BTC deposit tx=$txid; waiting for the block that includes it"
    wait_btc_blocks "$h0" 1 "BTC deposit confirm"
    rl "BTC deposit ($label): tx \`$txid\` -> \`$dep_addr\` amount=${amount}sats (broadcast)"

    # The mint needs the deposit tx's header committed by the relay (blockConfirmations=1 keeps
    # the relay one block behind btcd), so it may take one extra block. Poll, and advance one
    # block per round when nothing changed. Every round tolerates a transient RPC outage; only
    # the total round budget or a vanished container ends it.
    local want round rc
    want=$(( ${before:-0} + amount ))
    after=""
    for round in 1 2 3 4; do
        rc=0
        wait_converged 600 5 "BTC deposit mint (round $round)" \
            xbtc_min_probe "$USER_MAIN_ADDR" "$want" || rc=$?
        case "$rc" in
        0)
            after="$WAIT_CONVERGED_OUT"
            rl "BTC deposit ($label): minted, XBTC (min units) $before -> $after"
            log "BTC deposit minted: XBTC $before -> $after (min units)"
            # Harness observability state: last successful BTC deposit tx/address.
            # shellcheck disable=SC2034
            BTC_LAST_DEPOSIT_TX="$txid"
            # shellcheck disable=SC2034
            BTC_LAST_DEPOSIT_ADDR="$dep_addr"
            return 0
            ;;
        "$WAIT_INVALIDATED") fail "signet-main disappeared during BTC deposit mint" ;;
        "$WAIT_FATAL") fail "BTC deposit mint: ${WAIT_CONVERGED_OUT:-terminal error}" ;;
        esac
        await_btc_rpc
        h0="$(btc_height)"
        [ -n "$h0" ] || fail "cannot read BTC height during BTC deposit relay round $round"
        wait_btc_blocks "$h0" 1 "BTC deposit relay round $round"
    done
    after="$(query_xbtc_balance "$USER_MAIN_ADDR" 2>/dev/null || true)"
    fail "BTC deposit not minted after 4 rounds: XBTC $before -> ${after:-?} min units, want >= $want"
}

btc_payout_probe() {
    local tx_hash="$1" dest="$2" received_before="$3" want="$4" min_payout="$5"
    local received after delta state
    container_running signet-para1 || return "$WAIT_INVALIDATED"
    container_running signet-main || return "$WAIT_INVALIDATED"
    # Require the consensus terminal state too: the balance drops into the lock address as soon
    # as the withdraw tx executes, so payout + balance alone do not prove bridge Confirm burned it.
    state="$(query_withdraw_final_state "$tx_hash" 2>/dev/null || true)"
    if [ "$state" = "released" ]; then
        printf 'withdrawal was released (unlocked), not settled'
        return "$WAIT_FATAL"
    fi
    [ "$state" = "settled" ] || return 1
    received="$(btc_received_total "$dest" 2>/dev/null || true)"
    [[ "$received" =~ ^[0-9]+$ ]] || return 1
    after="$(query_xbtc_balance "$USER_MAIN_ADDR")"
    [[ "$after" =~ ^[0-9]+$ ]] || return 1
    delta=$(( received - received_before ))
    if [ "$delta" -ge "$min_payout" ] && [ "$after" -le "$want" ]; then
        printf '%s %s' "$received" "$after"
        return 0
    fi
    return 1
}

withdraw_btc() {
    local label="$1" amount="${2:-$SIGNET_BTC_WITHDRAW_SATS}"
    log "BTC withdraw ($label): ${amount} sats"
    local dest before after want received_before received_after tx_hash amt round rc delta
    dest="${SIGNET_BTC_WITHDRAW_DEST:-}"
    if [ -z "$dest" ]; then
        dest="$("$ENV_DIR/bin/signet-btc" derive-p2wpkh --net "$SIGNET_BTC_NETWORK" --wif "$SIGNET_FUNDING_WIF")"
    fi
    before="$(query_xbtc_balance "$USER_MAIN_ADDR")"
    await_btc_rpc
    received_before="$(btc_received_total "$dest" 2>/dev/null || true)"
    [[ "$received_before" =~ ^[0-9]+$ ]] || fail "cannot read the destination received total before the withdrawal"
    amt="$(awk -v a="$amount" 'BEGIN{printf "%.8f", a/100000000}')"
    tx_hash="$(main_cli send rgbx withdraw -a "$amt" -f "$SIGNET_BTC_WITHDRAW_FEE_RATE" \
        -d "$dest" -s BTC -k "$GENESIS_KEY")"
    [ "${#tx_hash}" -eq 66 ] || fail "BTC withdraw tx hash bad: $tx_hash"
    log "BTC withdraw chain33 tx=$tx_hash; waiting for the bridge payout"
    rl "BTC withdraw ($label): chain33 tx \`$tx_hash\` amount=${amount}sats feeRate=${SIGNET_BTC_WITHDRAW_FEE_RATE} dest=\`$dest\`"

    want=$(( ${before:-0} - amount ))
    received_after="$received_before"
    after="$before"
    # Minimum net payout: the bridge deducts a fee; anything above ~half the amount is evidence
    # that the payout happened (the exact fee depends on the tx size and fee rate).
    local min_payout=$(( amount / 2 ))
    for round in 1 2 3 4; do
        rc=0
        wait_converged 600 5 "BTC payout (round $round)" \
            btc_payout_probe "$tx_hash" "$dest" "$received_before" "$want" "$min_payout" || rc=$?
        case "$rc" in
        0)
            read -r received_after after <<<"$WAIT_CONVERGED_OUT"
            delta=$(( ${received_after:-0} - ${received_before:-0} ))
            rl "BTC withdrawal ($label): payout tx confirmed, destination \`$dest\` +${delta} sats; XBTC (min units) $before -> $after"
            log "BTC withdraw settled: received +${delta} sats, XBTC $before -> $after (min units)"
            # Harness observability state: last successful BTC withdrawal tx/amount.
            # shellcheck disable=SC2034
            BTC_LAST_WITHDRAW_TX="$tx_hash"
            # shellcheck disable=SC2034
            BTC_LAST_WITHDRAW_RECEIVED="$delta"
            return 0
            ;;
        "$WAIT_INVALIDATED") fail "a signet container disappeared during BTC withdrawal" ;;
        "$WAIT_FATAL") fail "BTC withdrawal: ${WAIT_CONVERGED_OUT:-terminal error}" ;;
        esac
        await_btc_rpc
        local h
        h="$(btc_height)"
        [ -n "$h" ] || fail "cannot read BTC height during BTC withdraw settle round $round"
        wait_btc_blocks "$h" 1 "BTC withdraw settle round $round"
    done
    received_after="$(btc_received_total "$dest" 2>/dev/null || true)"
    after="$(query_xbtc_balance "$USER_MAIN_ADDR" 2>/dev/null || true)"
    local final_state
    final_state="$(query_withdraw_final_state "$tx_hash" 2>/dev/null || true)"
    fail "BTC withdraw not settled after 4 rounds: finalState=${final_state:-locked}, received $received_before -> ${received_after:-?}, XBTC $before -> ${after:-?}"
}

# =====================================================================
# phase 2: RGB deposit + withdrawal
# =====================================================================
GATEWAY_INVOICE_REC=""

# The record from the gateway once its invoice is visible, or non-zero while it is not.
gateway_invoice_json() {
    local request_id="$1" rec
    rec="$(curl -s --noproxy '*' \
        "http://127.0.0.1:${SIGNET_GATEWAY_PORT}/deposit/requests/${request_id}" 2>/dev/null || true)"
    if echo "$rec" | jq -e '(.invoice // empty) != ""' >/dev/null 2>&1; then
        printf '%s' "$rec"
        return 0
    fi
    return 1
}

# Publish the signed request only when the gateway has no invoice for it yet, so a retry after a
# lost response does not post a duplicate; a 4xx is a real rejection, not a transport failure.
gateway_invoice_probe() {
    local request_id="$1" signed="$2" code
    container_running signet-gateway || return "$WAIT_INVALIDATED"
    gateway_invoice_json "$request_id" && return 0
    code="$(curl -s -o /dev/null -w '%{http_code}' --noproxy '*' -X POST \
        "http://127.0.0.1:${SIGNET_GATEWAY_PORT}/deposit/requests" \
        -H 'Content-Type: application/json' -d "$signed" 2>/dev/null || true)"
    case "$code" in
    2??) ;;
    000 | "") return 1 ;;
    5??) return 1 ;;
    *)
        printf 'gateway rejected the deposit request (HTTP %s)' "$code"
        return "$WAIT_FATAL"
        ;;
    esac
    gateway_invoice_json "$request_id"
}

gateway_deposit_invoice() {
    local request_id="$1" amount="$2" signed
    signed="$(cd "$REPO_ROOT" && "$ENV_DIR/bin/rgb-deposit-sign" -priv "$USER_MAIN_KEY" \
        -chain-title "$PARA_TITLE" -request-id "$request_id" \
        -symbol "$SIGNET_RGB20_SYMBOL" -amount "$amount")" || return 1
    wait_until 60 1 "gateway invoice for ${request_id}" gateway_invoice_probe "$request_id" "$signed"
    GATEWAY_INVOICE_REC="$WAIT_CONVERGED_OUT"
}

deposit_rgb() {
    local label="$1" amount="${2:-$SIGNET_RGB_DEPOSIT_UNITS}"
    local request_id
    request_id="signet-${label}-$(date +%s)"
    log "RGB20 deposit ($label): ${amount} min units (request ${request_id})"
    local rec invoice receive_id recipient_id pay_json psbt_hex cons_hex signed_psbt settle_json settle_status
    local txid cons_file cons_up before want got i
    rec=""
    gateway_deposit_invoice "$request_id" "$amount" ||
        fail "gateway did not publish an invoice for $request_id"
    rec="$GATEWAY_INVOICE_REC"
    invoice="$(echo "$rec" | jq -r '.invoice')"
    receive_id="$(echo "$rec" | jq -r '.receive_id // empty')"
    recipient_id="$(echo "$rec" | jq -r '.recipient_id // empty')"
    assert_non_empty "$receive_id" "receive_id empty"

    # Promote PendingMint seals (change from a settled withdrawal) before select_seals; the
    # sidecar's user_pay path does not sync on its own, and select_seals only counts Minted.
    # Run the sync inside the retry loop: a cold-restarted sidecar can also come back without
    # the scripts (and their UTXOs) that were in its watch set before the restart, so one sync
    # before the loop may run too early. Failures are logged, not swallowed.
    # The sidecar's wallet UTXO view comes from btcd RPC and is treated as empty when the RPC
    # fails; on a flapping tunnel user_pay then reports "BTC inputs (0) … no fee UTXO". Retry
    # that transient shape (the receive stays waiting) until the RPC answers.
    local attempt sync_out
    pay_json=""
    for ((attempt = 1; attempt <= 180; attempt++)); do
        if ! sync_out="$("$ENV_DIR/bin/signet-grpc" -addr "127.0.0.1:${SIGNET_SIDECAR_GRPC_PORT}" -sync -timeout 60s 2>&1)"; then
            log "WARN: sidecar sync failed before user_pay (attempt ${attempt}): $(echo "$sync_out" | tail -c 300)"
        fi
        await_btc_rpc "$SIGNET_RPC_OUTAGE_GRACE_SEC" || true
        pay_json="$(curl -s --noproxy '*' -X POST "http://127.0.0.1:${SIGNET_SIDECAR_TEST_PORT}/sim/user_pay" \
            -H "Authorization: Bearer ${SIGNET_SIDECAR_AUTH_TOKEN}" \
            -H 'Content-Type: application/json' -d "{\"invoice\":\"${invoice}\"}")"
        psbt_hex="$(echo "$pay_json" | jq -r '.psbt // empty' 2>/dev/null || true)"
        cons_hex="$(echo "$pay_json" | jq -r '.consignment // empty' 2>/dev/null || true)"
        if [ -n "$psbt_hex" ] && [ -n "$cons_hex" ]; then
            break
        fi
        if echo "$pay_json" | grep -qE "BTC inputs \([0-9]+\)|no bridge-owned BTC fee UTXO|error sending request|connection|not in the wallet's watch set"; then
            log "user_pay: sidecar view unavailable (attempt ${attempt}); retrying after resync/tunnel recovery"
            sleep 10
            continue
        fi
        fail "user_pay psbt empty: $(echo "$pay_json" | head -c 400)"
    done
    assert_non_empty "$psbt_hex" "user_pay psbt empty after retries: $(echo "$pay_json" | head -c 400)"
    assert_non_empty "$cons_hex" "user_pay consignment empty after retries: $(echo "$pay_json" | head -c 400)"

    signed_psbt="$(compose exec -T para1 curl -sf -X POST http://127.0.0.1:17000/rgbx/v1/sign-psbt \
        -H 'Content-Type: application/json' -d "{\"psbt\":\"${psbt_hex}\"}" 2>/dev/null | jq -r '.data.psbt // empty' || true)"
    assert_non_empty "$signed_psbt" "sign-psbt returned empty"
    local h0
    await_btc_rpc
    h0="$(btc_height)"
    [ -n "$h0" ] || fail "cannot read BTC height before RGB deposit payment"
    # The sidecar's /sim/user_pay_submit calls btcd "generate" after broadcasting (regtest-only;
    # src/test_sim.rs:156). Signet cannot mine, so the harness broadcasts the signed PSBT itself
    # and then settles the receive through /sim/provide_consignment (no broadcast, no mining).
    txid="$("$ENV_DIR/bin/signet-btc" broadcast-psbt --rpc-host "$SIGNET_BTC_RPC_HOST_LOCAL" \
        --rpc-user "$SIGNET_BTC_RPC_USER" --rpc-pass "$SIGNET_BTC_RPC_PASS" \
        --rpc-cert "$SIGNET_BTC_RPC_CERT" --psbt "$signed_psbt" 2>/dev/null || true)"
    assert_non_empty "$txid" "broadcast-psbt failed (is the PSBT fully signed?)"
    log "RGB deposit payment broadcast by harness: tx=$txid (sidecar test-sim mining is regtest-only)"
    # The sidecar settles a consignment only once its anchor transaction is confirmed in the
    # active chain (AnchorPending otherwise). Signet cannot mine, so wait for at least one BTC
    # confirmation before provide_consignment; retry AnchorPending with bounded extra block waits.
    local anchor_round settle_retry
    settle_status=""
    for ((anchor_round = 1; anchor_round <= 4; anchor_round++)); do
        wait_btc_blocks "$h0" 1 "RGB deposit anchor confirm (round ${anchor_round})"
        for ((settle_retry = 1; settle_retry <= 3; settle_retry++)); do
            settle_json="$(curl -s --noproxy '*' -X POST "http://127.0.0.1:${SIGNET_SIDECAR_TEST_PORT}/sim/provide_consignment" \
                -H "Authorization: Bearer ${SIGNET_SIDECAR_AUTH_TOKEN}" \
                -H 'Content-Type: application/json' \
                -d "{\"consignment\":\"${cons_hex}\",\"receive_id\":\"${receive_id}\"}")"
            settle_status="$(echo "$settle_json" | jq -r '.status // empty' 2>/dev/null || true)"
            if [ "$settle_status" = "settled" ]; then
                break 2
            fi
            if echo "$settle_json" | grep -qiE "not confirmed|AnchorPending|anchor tx|retry once it is mined|not mined|mempool or unknown"; then
                log "provide_consignment: anchor tx ${txid} not confirmed yet (round ${anchor_round}, attempt ${settle_retry}); waiting"
                sleep 10
                continue
            fi
            fail "provide_consignment status=$settle_status: $(echo "$settle_json" | head -c 500)"
        done
        h0="$(btc_height)"
        [ -n "$h0" ] || fail "cannot read BTC height while waiting for RGB deposit anchor confirmation"
    done
    [ "$settle_status" = "settled" ] || fail "provide_consignment status=$settle_status after anchor confirmation retries: $(echo "$settle_json" | head -c 500)"

    cons_file="$(mktemp "${TMPDIR:-/tmp}/signet-consignment.XXXXXX")"
    echo "$cons_hex" | xxd -r -p >"$cons_file"
    cons_up="$(curl -s --noproxy '*' -X POST "http://127.0.0.1:${SIGNET_GATEWAY_PORT}/0.2/json-rpc" \
        -F 'jsonrpc=2.0' -F 'id=1' -F 'method=consignment.post' \
        -F "params={\"recipient_id\":\"${recipient_id}\",\"txid\":\"${txid}\",\"vout\":1}" \
        -F "file=@${cons_file}")"
    rm -f "$cons_file"
    echo "$cons_up" | jq -e '.result != null' >/dev/null || fail "consignment.post failed: $(echo "$cons_up" | head -c 400)"

    log "RGB deposit BTC tx=$txid; waiting for its block"
    wait_btc_blocks "$h0" 1 "RGB deposit confirm"
    before="$(query_rgb20_units "$USER_MAIN_ADDR")"
    want=$(( ${before:-0} + amount ))
    log "waiting for chain33 mint: ${before:-0} -> >= ${want} min units; BTC tx=$txid"
    local got="" round rc
    for round in 1 2 3 4; do
        rc=0
        wait_converged 600 5 "RGB deposit mint (round $round)" \
            rgb20_min_probe "$USER_MAIN_ADDR" "$want" || rc=$?
        case "$rc" in
        0)
            got="$WAIT_CONVERGED_OUT"
            rl "RGB deposit ($label): btcTx \`$txid\` amount=${amount} units; chain33 balance ${before:-0} -> ${got}"
            log "RGB20 deposit minted: ${before:-0} -> ${got}"
            # Harness observability state: last successful RGB deposit BTC tx.
            # shellcheck disable=SC2034
            RGB_LAST_DEPOSIT_TX="$txid"
            return 0
            ;;
        "$WAIT_INVALIDATED") fail "a signet container disappeared during RGB deposit mint" ;;
        "$WAIT_FATAL") fail "RGB deposit mint: ${WAIT_CONVERGED_OUT:-terminal error}" ;;
        esac
        await_btc_rpc
        h0="$(btc_height)"
        [ -n "$h0" ] || fail "cannot read BTC height during RGB deposit relay round $round"
        wait_btc_blocks "$h0" 1 "RGB deposit relay round $round"
    done
    got="$(query_rgb20_units "$USER_MAIN_ADDR" 2>/dev/null || true)"
    fail "RGB deposit not minted after 4 rounds: balance ${before:-0} -> ${got:-?}, want >= $want"
}

rgb_withdraw_probe() {
    local tx_hash="$1" want="$2" after state
    container_running signet-para1 || return "$WAIT_INVALIDATED"
    container_running signet-main || return "$WAIT_INVALIDATED"
    after="$(query_rgb20_units "$USER_MAIN_ADDR")"
    [[ "$after" =~ ^[0-9]+$ ]] || return 1
    state="$(query_withdraw_final_state "$tx_hash")"
    if [ "$state" = "settled" ]; then
        if [ "$after" -gt "$want" ]; then
            printf 'settled but balance %s > expected <= %s' "$after" "$want"
            return "$WAIT_FATAL"
        fi
        printf '%s' "$after"
        return 0
    fi
    if [ "$state" = "released" ]; then
        printf 'released, not settled (the bridge refused/abandoned it)'
        return "$WAIT_FATAL"
    fi
    return 1
}

withdraw_rgb() {
    local label="$1" amount="${2:-$SIGNET_RGB_WITHDRAW_UNITS}"
    log "RGB20 withdraw ($label): ${amount} min units"
    local before invoice amt tx_hash after want round rc h
    local eff fee fee_json invoice_amount
    before="$(query_rgb20_units "$USER_MAIN_ADDR")"
    [ "${before:-0}" -ge "$amount" ] || fail "RGB20 balance ${before:-0} < withdraw ${amount}"

    # The bridge pays the recipient exactly `amount - fee` and requires the recipient invoice to
    # ask for that amount; chain33 still burns the full `amount`. Read the effective RGB20 fee
    # from the same on-chain config phase 4 sets (top-level withdrawFeeMinUnits).
    eff="$(query_effective_config "$SIGNET_RGB20_SYMBOL")"
    fee_json="$(echo "$eff" | jq -r 'if has("withdrawFeeMinUnits") then .withdrawFeeMinUnits else empty end' 2>/dev/null || true)"
    if [[ "$fee_json" =~ ^[0-9]+$ ]]; then
        fee="$fee_json"
    else
        fee=0
        log "WARN: effective config for $SIGNET_RGB20_SYMBOL does not expose withdrawFeeMinUnits; assuming fee=0"
    fi
    [ "$fee" -lt "$amount" ] ||
        fail "RGB20 withdrawal amount ${amount} <= configured fee ${fee}: no payout would reach the recipient"
    invoice_amount=$(( amount - fee ))
    log "RGB20 withdraw ($label): effective fee=${fee}, recipient invoice=${invoice_amount}, chain33 amount=${amount}"

    invoice="$(curl -s --noproxy '*' -X POST "http://127.0.0.1:${SIGNET_SIDECAR_TEST_PORT}/sim/user_invoice" \
        -H "Authorization: Bearer ${SIGNET_SIDECAR_AUTH_TOKEN}" \
        -H 'Content-Type: application/json' \
        -d "{\"asset_symbol\":\"${SIGNET_SIDECAR_SYMBOL}\",\"amount\":${invoice_amount}}" | jq -r '.invoice // empty')"
    assert_non_empty "$invoice" "user invoice empty"
    amt="$(awk -v a="$amount" 'BEGIN{printf "%.8f", a/100000000}')"
    # RGB20 提现不接受用户费率：-f 必须为 0，矿工费率由桥选择。
    tx_hash="$(main_cli send rgbx withdraw -a "$amt" -f 0 \
        -d "$invoice" -s "$SIGNET_RGB20_SYMBOL" -k "$GENESIS_KEY")"
    [ "${#tx_hash}" -eq 66 ] || fail "RGB withdraw tx hash bad: $tx_hash"
    log "RGB20 withdraw chain33 tx=$tx_hash; waiting for burn + payout"
    rl "RGB withdraw ($label): chain33 tx \`$tx_hash\` amount=${amount} units feeRate=0(bridge-selected)"
    want=$(( ${before:-0} - amount ))
    after="$before"
    local state="" fin=""
    for round in 1 2 3 4 5 6; do
        rc=0
        wait_converged 600 5 "RGB withdrawal terminal state (round $round)" \
            rgb_withdraw_probe "$tx_hash" "$want" || rc=$?
        case "$rc" in
        0)
            after="$WAIT_CONVERGED_OUT"
            # Find the bridge's BTC payout tx from the sidecar ledger (finalized withdrawal).
            fin=""
            if [ -f "$SIGNET_SIDECAR_DATA_DIR/ledger.json" ]; then
                fin="$(jq -r --arg h "${tx_hash#0x}" '[.finalized_withdrawals | to_entries[]? | select((.key|ascii_downcase)==($h|ascii_downcase)) | .value.txid] | first // empty' "$SIGNET_SIDECAR_DATA_DIR/ledger.json" 2>/dev/null || true)"
            fi
            rl "RGB withdrawal ($label): finalState=settled, balance $before -> $after; BTC payout tx=\`${fin:-see para1 log}\`"
            log "RGB20 withdraw settled: $before -> $after (btc payout ${fin:-unknown})"
            RGB_LAST_WITHDRAW_TX="$tx_hash"
            return 0
            ;;
        "$WAIT_INVALIDATED") fail "a signet container disappeared during RGB withdrawal" ;;
        "$WAIT_FATAL") fail "RGB withdrawal: ${WAIT_CONVERGED_OUT:-terminal error}" ;;
        esac
        await_btc_rpc
        h="$(btc_height)"
        [ -n "$h" ] || fail "cannot read BTC height during RGB withdraw settle round $round"
        wait_btc_blocks "$h" 1 "RGB withdraw settle round $round"
    done
    state="$(query_withdraw_final_state "$tx_hash" 2>/dev/null || true)"
    after="$(query_rgb20_units "$USER_MAIN_ADDR" 2>/dev/null || true)"
    fail "RGB20 withdraw not settled after 6 rounds: state=${state:-locked}, balance $before -> ${after:-?}, want <= $want"
}

require_rgb_profile() {
    rgb_enabled || fail "$1 requires the RGB profile (unset SIGNET_PROFILE or set SIGNET_PROFILE=rgb); current profile=${SIGNET_PROFILE}"
}

cmd_phase1() {
    rl ""
    if rgb_enabled; then
        rl "## Phase 1 — TSS funding, asset issuance, minimal BTC deposit + withdrawal"
    else
        rl "## Phase 1 — TSS funding, BTC governance, minimal BTC deposit + withdrawal (profile=phase1, BTC-only)"
    fi
    preflight
    # A recreated container has a locked wallet; the header relay and TSS sign through it.
    prepare_accounts
    # Resume path: if the fork simulation is enabled and the main chain is still below H
    # (e.g. resumed phase1 after an earlier `up` stopped short), advance it now.
    advance_main_to_fork_height
    # The sidecar and the bridge wallet talk to the node directly; the header relay is only needed
    # for SPV proofs at deposit time. Wait for the local (neutrino) view first, then issue while the
    # relay keeps catching up in the background.
    wait_wallet_sync
    if rgb_enabled; then
        issue_asset
        # Snapshot again: from here on a restore keeps the same assetId. Skip when an earlier run
        # already took it (the volumes are large; a phase resume should not re-tar them).
        if [ -z "${SIGNET_ISSUED_BACKUP:-}" ]; then
            backup_state "issued-$(date +%Y%m%d-%H%M%S)"
            SIGNET_ISSUED_BACKUP="$LAST_BACKUP_DIR"
            save_runtime
        fi
    else
        log "profile=${SIGNET_PROFILE}: skip asset issuance and sidecar steps (BTC-only)"
        fund_tss_address
    fi
    wait_header_sync
    # Both the neutrino header/filter view (wait_wallet_sync) and the relay (wait_header_sync) are
    # current now: refresh the seed so the next reset starts from the same tip.
    seed_refresh
    # Stage-one production shape: bridge governance configured for BTC before any user flow.
    if ! rgb_enabled; then
        phase1_governance_btc
    fi
    deposit_btc "phase1-btc-deposit"
    withdraw_btc "phase1-btc-withdraw"
    rl "**Phase 1 PASS**"
}

cmd_phase2() {
    require_rgb_profile phase2
    rl ""
    rl "## Phase 2 — RGB (USDT) deposit + withdrawal"
    preflight
    prepare_accounts
    wait_bridge_http_ready
    deposit_rgb "phase2-rgb-deposit"
    withdraw_rgb "phase2-rgb-withdraw"
    # Opt-in: only runs when the monitoring side-car is up, so the default path is unchanged.
    reconcile_if_monitoring_up
    rl "**Phase 2 PASS**"
}

cmd_phase3() {
    require_rgb_profile phase3
    rl ""
    rl "## Phase 3 — combined cross-chain business flow"
    preflight
    prepare_accounts
    wait_bridge_http_ready
    deposit_btc "phase3-btc-deposit" "$SIGNET_BTC_DEPOSIT_SATS"
    deposit_rgb "phase3-rgb-deposit" "$SIGNET_RGB_DEPOSIT_UNITS"
    withdraw_btc "phase3-btc-withdraw" "$SIGNET_BTC_WITHDRAW_SATS"
    withdraw_rgb "phase3-rgb-withdraw" "$SIGNET_RGB_WITHDRAW_UNITS"
    rl "**Phase 3 PASS**"
}

cmd_phase3_withdraw() {
    require_rgb_profile phase3-withdraw
    rl ""
    rl "## Phase 3 (resume) — BTC + RGB withdrawals"
    preflight
    prepare_accounts
    wait_bridge_http_ready
    withdraw_btc "phase3-btc-withdraw" "$SIGNET_BTC_WITHDRAW_SATS"
    withdraw_rgb "phase3-rgb-withdraw" "$SIGNET_RGB_WITHDRAW_UNITS"
    rl "**Phase 3 withdrawals PASS**"
}

# =====================================================================
# phase 4: on-chain bridge governance (main chain)
# =====================================================================
# rgbx runs on the main chain, so BridgeConfigApply/Approve and the autonomy approval run there
# (the para nodes only run the neutrino bridge and read the bridge config from main). The flow
# is chain33's two-step governance mirror:
#   1. bridge-config-apply stores a pending snapshot keyed by the apply tx hash;
#   2. an autonomy board item referencing that hash is proposed and approved;
#   3. bridge-config-approve reads the autonomy proposal item state key directly from the
#      executing block's statedb (mavl-autonomy-item-<itemId>) and checks that the item is for
#      this applyId and passed the board vote; it never queries the autonomy executor via
#      QueryChain. Only then it promotes the snapshot: immediately when it tightens, after
#      bridgeConfigTimelockBlocks when it loosens.

main_height() { main_cli block last_header | jq -r '.height'; }

wait_main_height() {
    local target="$1" timeout="${2:-300}" deadline h
    deadline=$(( $(date +%s) + timeout ))
    while :; do
        container_running signet-main || fail "signet-main disappeared while waiting for height $target"
        h="$(main_cli block last_header 2>/dev/null | jq -r '.height // 0' 2>/dev/null || echo 0)"
        [[ "$h" =~ ^[0-9]+$ ]] || h=0
        if [ "$h" -ge "$target" ]; then
            echo "$h"
            return 0
        fi
        [ "$(date +%s)" -le "$deadline" ] ||
            fail "main height did not reach $target within ${timeout}s (current $h)"
        # chain33's solo consensus only mines when the mempool has a transaction, so an idle
        # main chain never advances. Nudge it forward with a small transfer.
        main_cli send coins transfer -t "$USER_B_ADDR" -a 1 -k "$USER_MAIN_KEY" >/dev/null 2>&1 || true
        sleep 1
    done
}

# Positive main-chain fork simulation height (SIGNET_MAIN_FORK_ENABLE_HEIGHT), or empty when the
# simulation is off (unset or 0).
main_fork_height() {
    local h="${SIGNET_MAIN_FORK_ENABLE_HEIGHT:-}"
    if [ -n "$h" ]; then
        [[ "$h" =~ ^[0-9]+$ ]] ||
            fail "SIGNET_MAIN_FORK_ENABLE_HEIGHT must be 0 or a positive integer (got '${h}')"
        h="$((10#$h))"
        [ "$h" -gt 0 ] || h=""
    fi
    echo "$h"
}

# Pre-fork observation window length in seconds (SIGNET_MAIN_FORK_HOLD_SECONDS, default 60;
# 0 disables the hold).
main_fork_hold_seconds() {
    local s="${SIGNET_MAIN_FORK_HOLD_SECONDS:-60}"
    [[ "$s" =~ ^[0-9]+$ ]] ||
        fail "SIGNET_MAIN_FORK_HOLD_SECONDS must be a non-negative integer (got '${s}')"
    echo "$((10#$s))"
}

# observe_para_prefork_wait <fork-height>: hold the main chain below <fork-height> for the
# pre-fork observation window while the restarted para TSS nodes wait on the main-chain fork
# gate. Asserts, before the solo chain is nudged:
#   - main height stays < H for the full window (nothing nudges the solo chain during the hold);
#     if a transaction already in the mempool (e.g. the prepare_accounts transfer, when
#     H == height+1) mines and activates the fork during the hold, the hold ends early without
#     failure and the marker requirement is skipped (recorded as "ended early");
#   - para1 logs the fork-gate wait marker (main_chain_fork_gate.go log.Info) within the window;
#   - para1..4 containers do not restart (RestartCount unchanged) and their logs contain none of
#     the fatal/error markers from neutrino's gate/TSS/abandon paths.
# Logs the observation result (waited seconds, marker seen, no errors, start->end main height,
# which is below the fork height unless the pre-existing-tx early exit fired).
# Sets PREFORK_GATE_OBSERVED=yes|no|skipped and PREFORK_HOLD_WAITED=<seconds>. With
# SIGNET_MAIN_FORK_HOLD_SECONDS=0 the hold is skipped and only a best-effort para1 marker
# observation is recorded.
observe_para_prefork_wait() {
    local fork_h hold h h_start start deadline now p
    local gate_marker gate_seen err_re marker_since since
    local restarts_before="" restarts_now hits
    fork_h="$1"
    hold="$(main_fork_hold_seconds)"
    PREFORK_HOLD_WAITED=0
    gate_marker="waiting for main-chain fork activation before submitting bridge transactions"
    if [ "$hold" -le 0 ]; then
        gate_seen=no
        if container_running signet-para1 &&
            docker logs --tail 5000 signet-para1 2>&1 | grep -F "$gate_marker" >/dev/null; then
            gate_seen=yes
        fi
        PREFORK_GATE_OBSERVED="$gate_seen"
        log "pre-fork hold disabled (SIGNET_MAIN_FORK_HOLD_SECONDS=0); para1 gate-wait log observed=${gate_seen}"
        return 0
    fi
    h="$(main_cli block last_header 2>/dev/null | jq -r '.height // 0' 2>/dev/null || echo 0)"
    [[ "$h" =~ ^[0-9]+$ ]] || h=0
    if [ "$h" -ge "$fork_h" ]; then
        PREFORK_GATE_OBSERVED="skipped"
        log "pre-fork hold skipped: main height=${h} already >= fork=${fork_h}"
        return 0
    fi

    for p in 1 2 3 4; do
        restarts_before+="$(docker inspect -f '{{.RestartCount}}' "signet-para$p" 2>/dev/null || echo missing) "
    done
    # Error markers taken from actual neutrino/gate log strings: Go panic/fatal, startup
    # refusals, unrecoverable withdraw/unlock failures, chain rejections and key mismatches.
    # Benign wait/rate-limit lines (the gate marker, "failing closed and waiting", abandon
    # disabled) do not match these patterns.
    err_re='panic:|fatal error:|UNRECOVERABLE|refuse to start|unlock failed|ALERT commitDepositTx|abandon proposal refused|different tss pubkey'
    # Error scan window: PREFORK_LOG_SINCE (captured before restart_paras in `up`) so TSS
    # startup errors are included; on the phase1 resume path, start at the hold start.
    since="${PREFORK_LOG_SINCE:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}"
    # Gate marker scan window: this container's start, so a resumed node's existing wait log
    # counts as well.
    marker_since="$(docker inspect -f '{{.State.StartedAt}}' signet-para1 2>/dev/null || true)"
    [ -n "$marker_since" ] || marker_since="$since"

    start=$(date +%s)
    deadline=$((start + hold))
    gate_seen=no
    h_start="$h"
    log "pre-fork hold: ${hold}s with main height=${h} < fork=${fork_h}; para TSS nodes must stay healthy while the fork gate waits"
    while :; do
        now=$(date +%s)
        restarts_now=""
        for p in 1 2 3 4; do
            restarts_now+="$(docker inspect -f '{{.RestartCount}}' "signet-para$p" 2>/dev/null || echo missing) "
        done
        [ "$restarts_now" = "$restarts_before" ] ||
            fail "pre-fork hold: a para container restarted while waiting for the fork gate (RestartCount before='${restarts_before}' now='${restarts_now}')"
        h="$(main_cli block last_header 2>/dev/null | jq -r '.height // 0' 2>/dev/null || echo 0)"
        [[ "$h" =~ ^[0-9]+$ ]] || h=0
        if [ "$gate_seen" = "no" ] && container_running signet-para1; then
            if docker logs --since "$marker_since" --tail 5000 signet-para1 2>&1 | grep -F "$gate_marker" >/dev/null; then
                gate_seen=yes
                log "pre-fork hold: fork-gate wait marker observed in signet-para1 logs after $((now - start))s"
            fi
        fi
        for p in 1 2 3 4; do
            hits="$(docker logs --since "$since" --tail 5000 "signet-para$p" 2>&1 |
                grep -E "$err_re" || true)"
            [ -z "$hits" ] ||
                fail "pre-fork hold: unexpected error in signet-para$p logs: $(echo "$hits" | head -3 | tr '\n' '; ')"
        done
        if [ "$h" -ge "$fork_h" ]; then
            # A transaction already in the mempool (e.g. the second prepare_accounts coins
            # transfer, when H == height+1) can be mined during the hold and activate the fork
            # without any harness nudge. That is not a failure: end the hold early, record it,
            # and do not require the gate wait marker (para may never have waited).
            PREFORK_HOLD_WAITED=$(( $(date +%s) - start ))
            PREFORK_GATE_OBSERVED="$gate_seen"
            log "pre-fork hold: main height reached ${h} >= fork ${fork_h} during the hold via a pre-existing mempool tx (no harness nudge); fork activated inside the hold, gate wait marker observed=${gate_seen}, skipping the remaining hold assertions"
            rl "pre-fork hold ended early: fork activated during hold by a pre-existing mempool tx, waited=${PREFORK_HOLD_WAITED}s mainHeight=${h_start}->${h} forkHeight=${fork_h} gateMarkerSeen=${gate_seen}"
            return 0
        fi
        [ "$now" -lt "$deadline" ] || break
        sleep 5
    done
    PREFORK_HOLD_WAITED=$(( $(date +%s) - start ))
    restarts_now=""
    for p in 1 2 3 4; do
        restarts_now+="$(docker inspect -f '{{.RestartCount}}' "signet-para$p" 2>/dev/null || echo missing) "
    done
    [ "$restarts_now" = "$restarts_before" ] ||
        fail "pre-fork hold: a para container restarted during the hold (RestartCount before='${restarts_before}' now='${restarts_now}')"
    [ "$gate_seen" = "yes" ] ||
        fail "pre-fork hold: fork-gate wait marker not observed in signet-para1 logs within ${hold}s (marker: ${gate_marker}); the para TSS nodes did not wait on the main-chain fork gate"
    PREFORK_GATE_OBSERVED=yes
    log "pre-fork hold OK: waited ${PREFORK_HOLD_WAITED}s, main height=${h_start}->${h} < fork=${fork_h}, para1 gate wait marker seen, para1..4 no errors/panics/restarts"
    rl "pre-fork hold ok: waited=${PREFORK_HOLD_WAITED}s mainHeight=${h_start}->${h} forkHeight=${fork_h} gateMarkerSeen=${gate_seen} paraRestarts=none paraErrors=none"
}

# advance_main_to_fork_height: when the fork simulation is enabled, observe the para fork gate
# while the main chain is still below the activation height H, then nudge the solo main chain
# until its height reaches H before anything waits on the fork gate. The main chain (solo) only
# mines when the mempool has a transaction, so it never advances to H on its own. A transaction
# is accepted once the last header height is >= H: chain33's Forks.IsFork is `height >= fork`
# (types/fork.go) and mempool CheckTx loads the executor with the last-header height
# (drivers.LoadDriver: `height >= driverHeight`, mempool/check.go), so the target is main height
# >= H (the tx then lands in block H+1, which executes with height H+1 >= H). One small transfer
# per iteration produces one block; ~H seconds at ~1s per block. Called on `up` (after the para
# restart and before wait_auto_dkg_commit) and on `phase1` resume. No-op when the simulation is
# off or the main chain is already past H.
advance_main_to_fork_height() {
    local fork_h h current progress timeout deadline
    fork_h="$(main_fork_height)"
    [ -n "$fork_h" ] || return 0
    container_running signet-main ||
        fail "signet-main disappeared while advancing the main chain to fork activation height ${fork_h}"
    current="$(main_cli block last_header 2>/dev/null | jq -r '.height // 0' 2>/dev/null || echo 0)"
    [[ "$current" =~ ^[0-9]+$ ]] || current=0
    if [ "$current" -ge "$fork_h" ]; then
        log "main-chain fork activation height already reached: main height=${current} fork=${fork_h}"
        rl "main-chain fork activation height reached: mainHeight=${current} forkHeight=${fork_h} (already past)"
        return 0
    fi

    # Pre-fork observation window: the restarted para TSS nodes must show a healthy wait on the
    # fork gate before the solo chain is nudged to H (SIGNET_MAIN_FORK_HOLD_SECONDS, 0 disables).
    PREFORK_GATE_OBSERVED="skipped"
    PREFORK_HOLD_WAITED=0
    observe_para_prefork_wait "$fork_h"

    # The hold may have ended early because a pre-existing mempool tx already pushed main to
    # >= H; re-read the height so no nudge is sent and the "reached" path is reported correctly.
    current="$(main_cli block last_header 2>/dev/null | jq -r '.height // 0' 2>/dev/null || echo 0)"
    [[ "$current" =~ ^[0-9]+$ ]] || current=0
    if [ "$current" -ge "$fork_h" ]; then
        log "main-chain fork activation height reached during pre-fork hold: main height=${current} fork=${fork_h} (no harness nudge)"
        rl "main-chain fork activation height reached: mainHeight=${current} forkHeight=${fork_h} (via pre-fork hold, no nudge)"
        return 0
    fi

    timeout=$(( fork_h * 5 + 300 ))
    deadline=$(( $(date +%s) + timeout ))
    progress="$current"
    h="$current"
    log "advancing solo main chain to fork activation height ${fork_h} from ${current} (~${fork_h}s at one block per nudge transfer)"
    while [ "$h" -lt "$fork_h" ]; do
        container_running signet-main ||
            fail "signet-main disappeared while advancing the main chain to fork activation height ${fork_h} (current ${h})"
        # Solo consensus only mines when the mempool has a transaction: one transfer = one block.
        main_cli send coins transfer -t "$USER_B_ADDR" -a 1 -k "$USER_MAIN_KEY" >/dev/null 2>&1 || true
        sleep 1
        h="$(main_cli block last_header 2>/dev/null | jq -r '.height // 0' 2>/dev/null || echo 0)"
        [[ "$h" =~ ^[0-9]+$ ]] || h=0
        if [ "$h" -ge "$((${progress} + 20))" ]; then
            log "main-chain fork height progress: main height=${h}/${fork_h}"
            progress="$h"
        fi
        [ "$(date +%s)" -le "$deadline" ] ||
            fail "main chain height did not reach the fork activation height ${fork_h} within ${timeout}s (current height ${h}); main-chain fork simulation cannot proceed"
    done
    log "main-chain fork activation height reached: main height=${h} fork=${fork_h}"
    rl "main-chain fork activation height reached: mainHeight=${h} forkHeight=${fork_h}"
    rl "fork simulation: preforkHold=${PREFORK_HOLD_WAITED}s para1GateObserved=${PREFORK_GATE_OBSERVED} before advancing main from ${current} to ${fork_h}"
}

# Base (coins) account balance in minimum units. `account balance` spans every execer; the
# autonomy total-vote account is read from the base account.
query_base_coins_raw() {
    curl -s --noproxy '*' -X POST "http://127.0.0.1:${SIGNET_MAIN_JRPC_PORT}" \
        -H 'Content-Type: application/json' \
        -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"Chain33.GetBalance\",\"params\":[{\"addresses\":[\"$1\"],\"execer\":\"\"}]}" |
        jq -r '.result[0].balance // "0"'
}

# Exec-account frozen balance in minimum units (used for the ticket vote power).
query_exec_frozen_raw() {
    curl -s --noproxy '*' -X POST "http://127.0.0.1:${SIGNET_MAIN_JRPC_PORT}" \
        -H 'Content-Type: application/json' \
        -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"Chain33.GetBalance\",\"params\":[{\"addresses\":[\"$1\"],\"execer\":\"$2\"}]}" |
        jq -r '.result[0].frozen // "0"'
}

# Exec-account spendable balance in minimum units.
query_exec_balance_raw() {
    curl -s --noproxy '*' -X POST "http://127.0.0.1:${SIGNET_MAIN_JRPC_PORT}" \
        -H 'Content-Type: application/json' \
        -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"Chain33.GetBalance\",\"params\":[{\"addresses\":[\"$1\"],\"execer\":\"$2\"}]}" |
        jq -r '.result[0].balance // "0"'
}

wait_main_tx_ok() {
    local bare="$1" height receipt ty
    height="$(wait_main_tx_committed "$bare")"
    receipt="$(main_cli tx query -s "$bare" 2>/dev/null || true)"
    ty="$(echo "$receipt" | jq -r '.receipt.ty // empty' 2>/dev/null || true)"
    [ "$ty" = "2" ] ||
        fail "tx $bare executed with failure at height $height: $(echo "$receipt" | head -c 600)"
    echo "$height"
}

# send_and_wait_ok <label> <cli...>: run a one-step `send`, require a 66-char hash, wait for the
# receipt and require ExecOk. Prints the hash and never logs to stdout (callers capture it).
send_and_wait_ok() {
    local label="$1" out hash
    shift
    if ! out="$("$@" 2>&1)"; then
        fail "$label: send failed: $(echo "$out" | tail -6)"
    fi
    hash="$(echo "$out" | tr -d '\r' | tail -1)"
    [ "${#hash}" -eq 66 ] || fail "$label: unexpected tx hash '$hash'"
    wait_main_tx_ok "$(normalize_tx_hash "$hash")" >/dev/null
    echo "$hash"
}

# expect_send_failure <label> <pattern> <cli...>: assert the transaction is rejected and the
# rejection mentions <pattern>.
expect_send_failure() {
    local label="$1" pattern="$2" out
    shift 2
    # chain33-cli's `send` exits 0 even when the node rejects the tx at CheckTx (it prints the
    # node's error and no tx hash), so the expected error text, not the exit code, decides.
    if out="$("$@" 2>&1)"; then
        echo "$out" | grep -qi -- "$pattern" && {
            log "$label: rejected as expected ('$pattern')"
            return 0
        }
        fail "$label: expected rejection matching '$pattern', but the tx was accepted: $(echo "$out" | tail -3)"
    fi
    echo "$out" | grep -qi -- "$pattern" ||
        fail "$label: rejected, but the error does not mention '$pattern': $(echo "$out" | tail -6)"
    log "$label: rejected as expected ('$pattern')"
}

query_effective_config() {
    local symbol="$1" out
    out="$(rgbx_query GetEffectiveBridgeConfig "{\"data\":\"${symbol}\"}")"
    echo "$out" | jq -e '(.result // null) != null' >/dev/null 2>&1 ||
        fail "GetEffectiveBridgeConfig($symbol) failed: $(echo "$out" | head -c 400)"
    echo "$out" | jq -c '.result'
}

# apply_bridge_config <asset> <fields> <label> [flags...]: apply and wait for ExecOk, then print
# the canonical (bare, lower-case) apply id the autonomy item must reference.
apply_bridge_config() {
    local asset="$1" fields="$2" label="$3" hash
    shift 3
    local -a args=(main_cli send rgbx bridge-config-apply)
    [ -n "$asset" ] && args+=(--asset-symbol "$asset")
    args+=(--fields "$fields")
    args+=("$@")
    args+=(-k "$USER_MAIN_KEY")
    hash="$(send_and_wait_ok "bridge-config-apply($label)" "${args[@]}")"
    echo "$(normalize_tx_hash "$hash")"
}

# approve_bridge_config <apply-id-bare> <label>: propose an autonomy item that references the
# apply, get it board-approved (one vote terminates it when the ratio is met), then land the
# approve tx.
approve_bridge_config() {
    local apply_id="$1" label="$2" h start end item_hash item_id item_json status pass approve_hash
    h="$(main_height)"
    start=$((h + 20))
    end=$((start + 300))
    item_hash="$(send_and_wait_ok "autonomy proposalItem($label)" \
        main_cli send autonomy proposalItem -i "$apply_id" -p "phase4: $label" \
        -s "$start" -e "$end" -k "$USER_MAIN_KEY")"
    # Autonomy keys proposals as "0x" + lower-case hex; normalize so the vote/query/approve all
    # address the same record even if a CLI version prints the hash differently.
    item_id="0x$(normalize_tx_hash "$item_hash")"
    rl "governance item ($label): itemId=\`$item_id\`, applyId=\`$apply_id\`, vote window [$start,$end]"
    wait_main_height "$start" 600 >/dev/null
    send_and_wait_ok "autonomy voteItem($label)" \
        main_cli send autonomy voteItem -p "$item_id" -r 1 -k "$USER_MAIN_KEY" >/dev/null
    item_json="$(main_cli autonomy showItem -p "$item_id" -y 0 2>/dev/null || true)"
    status="$(echo "$item_json" | jq -r '.propItems[0].status // empty' 2>/dev/null || true)"
    pass="$(echo "$item_json" | jq -r '.propItems[0].boardVoteRes.pass // false' 2>/dev/null || true)"
    [ "$status" = "4" ] ||
        fail "autonomy item $item_id status=$status (want 4/TmintPropItem): $(echo "$item_json" | head -c 500)"
    [ "$pass" = "true" ] ||
        fail "autonomy item $item_id did not pass (boardVoteRes.pass=$pass)"
    approve_hash="$(send_and_wait_ok "bridge-config-approve($label)" \
        main_cli send rgbx bridge-config-approve --apply-id "$apply_id" --item-id "$item_id" \
        -k "$USER_MAIN_KEY")"
    log "governance change approved ($label): apply=$apply_id item=$item_id tx=$approve_hash"
    rl "governance change approved ($label): applyTx=\`$apply_id\`, item=\`$item_id\`, approveTx=\`$approve_hash\`"
}

# Autonomy freezes each proposal's ProposalAmount from the proposer's *autonomy exec account*,
# not from the base account. Keep a few proposals' worth of balance there.
ensure_autonomy_exec_funds() {
    local bal
    bal="$(query_exec_balance_raw "$USER_MAIN_ADDR" "autonomy")"
    if ! awk -v b="${bal:-0}" 'BEGIN{exit !(b+0 >= 5000000000)}'; then
        log "fund the autonomy exec account for proposal fees (100 coins)"
        send_and_wait_ok "fund autonomy exec account" \
            main_cli send coins send_exec -e autonomy -a 100 -k "$USER_MAIN_KEY" >/dev/null
    fi
}

# The signet main chain runs solo, whose genesis has no tickets. Autonomy board proposals are
# voted by ticket holders, so give USER_MAIN_ADDR one ticket: deposit into the ticket exec
# account, then open a ticket (TicketOpen freezes TicketPrice from that account). One ticket =
# one vote at ticketPrice=10000 in [mver.autonomy].
ensure_ticket_vote_power() {
    local ticket_exec payload tx_hash frozen
    frozen="$(query_exec_frozen_raw "$USER_MAIN_ADDR" "ticket")"
    if awk -v f="${frozen:-0}" 'BEGIN{exit !(f+0 >= 1000000000000)}'; then
        log "ticket vote power already present (frozen=${frozen} min units); skip ticket open"
        return 0
    fi
    ticket_exec="$(main_cli exec addr -e ticket 2>/dev/null | tr -d '\r' | tail -1)"
    [ -n "$ticket_exec" ] || fail "cannot resolve the ticket exec address"
    send_and_wait_ok "deposit to the ticket exec account" \
        main_cli send coins send_exec -e ticket -a 10100 -k "$USER_MAIN_KEY" >/dev/null
    # pubHashes is repeated bytes. chain33's jsonpb parser accepts hex (0x...) or str://, not
    # base64, so use 32 zero bytes in hex.
    payload="$(printf '{"minerAddress":"%s","count":1,"returnAddress":"%s","randSeed":1,"pubHashes":["0x%s"]}' \
        "$USER_MAIN_ADDR" "$USER_MAIN_ADDR" "$(printf '0%.0s' $(seq 1 64))")"
    tx_hash="$(send_main_exec_action "ticket" "Topen" "$payload" "$USER_MAIN_KEY")"
    wait_main_tx_ok "$(normalize_tx_hash "$tx_hash")" >/dev/null
    frozen="$(query_exec_frozen_raw "$USER_MAIN_ADDR" "ticket")"
    awk -v f="${frozen:-0}" 'BEGIN{exit !(f+0 >= 1000000000000)}' ||
        fail "ticket open did not freeze vote power (frozen=$frozen min units, want >= 1e12)"
    rl "autonomy vote power: opened 1 ticket (tx \`$(normalize_tx_hash "$tx_hash")\`, frozen=$frozen min units)"
}

# Idempotently make USER_MAIN_ADDR the active autonomy board. Board proposals are voted by
# ticket holders, item proposals by the board, so bootstrapping gives the genesis account one
# ticket (see ensure_ticket_vote_power) and funds the total-vote account with coins.
ensure_autonomy_board() {
    local board="$USER_MAIN_ADDR" active boards total_bal h start end prop_hash prop_id
    active="$(main_cli autonomy showActiveBoard 2>/dev/null || true)"
    boards="$(echo "$active" | jq -r '[.boards[]?] | join(",")' 2>/dev/null || true)"
    if [ "$boards" = "$board" ]; then
        log "autonomy board already active: [$board]"
        return 0
    fi
    log "bootstrap autonomy board [$board] (public ticket-holder vote)"
    ensure_ticket_vote_power
    total_bal="$(query_base_coins_raw "$AUTONOMY_TOTAL_ADDR")"
    # ticketPrice=10000 coins, so 20000 coins = 2 total votes and the one opened ticket gives
    # the voter 1 vote; the 1% ratios in [mver.autonomy] make that a pass. Fund before start.
    if ! awk -v a="${total_bal:-0}" 'BEGIN{exit !(a+0 >= 2000000000000)}'; then
        log "fund autonomy total-vote account $AUTONOMY_TOTAL_ADDR (20000 coins = 2 votes)"
        send_and_wait_ok "fund autonomy total vote account" \
            main_cli send coins transfer -t "$AUTONOMY_TOTAL_ADDR" -a 20000 -k "$USER_MAIN_KEY" >/dev/null
    fi
    h="$(main_height)"
    start=$((h + 20))
    end=$((start + 300))
    prop_hash="$(send_and_wait_ok "autonomy proposalBoard" \
        main_cli send autonomy proposalBoard -u 3 -b "$board" -s "$start" -e "$end" \
        -k "$USER_MAIN_KEY")"
    prop_id="0x$(normalize_tx_hash "$prop_hash")"
    log "board proposal $prop_id; waiting for vote window start $start"
    wait_main_height "$start" 600 >/dev/null
    send_and_wait_ok "autonomy voteBoard" \
        main_cli send autonomy voteBoard -p "$prop_id" -r 1 -k "$USER_MAIN_KEY" >/dev/null
    active="$(main_cli autonomy showActiveBoard 2>/dev/null || true)"
    boards="$(echo "$active" | jq -r '[.boards[]?] | join(",")' 2>/dev/null || true)"
    [ "$boards" = "$board" ] ||
        fail "autonomy board not active after the vote (active='${boards:-none}')"
    rl "autonomy board bootstrapped: [$board] (proposal \`$prop_id\`)"
}

# Copy the rendered main config into a container built before governance was added, then restart
# main so it loads autonomyExec. The normal `up` path never needs this.
ensure_main_governance_config() {
    local cid="$1"
    if docker exec "$cid" grep -q '^autonomyExec="autonomy"' /root/chain33.test.toml 2>/dev/null; then
        return 0
    fi
    grep -q '^autonomyExec="autonomy"' "$ENV_DIR/chain33.test.toml" 2>/dev/null ||
        fail "main config has no autonomyExec; run ./run.sh render and ./run.sh up first"
    log "main container predates the governance config; copying chain33.test.toml and restarting main"
    docker cp "$ENV_DIR/chain33.test.toml" "$cid:/root/chain33.test.toml"
    compose restart main
    wait_container signet-main 120
    wait_cli_ready main_cli signet-main
}

require_cross_chain_asset() {
    local symbol="$1" info
    info="$(main_cli rgbx getCrossChainInfo -s "$symbol" 2>/dev/null || true)"
    [ -n "$(echo "$info" | jq -r '.assetSymbol // empty' 2>/dev/null || true)" ] ||
        fail "cross-chain asset '$symbol' is not registered; run phase1/phase2 first"
}

# Floor for the enabled per-tx limit: 10x the larger configured BTC deposit/withdrawal amount,
# at least 10000 sats, so the phase1 limit never blocks the user flow.
governance_limit_floor() {
    local floor=$SIGNET_BTC_DEPOSIT_SATS
    [ "$SIGNET_BTC_WITHDRAW_SATS" -gt "$floor" ] && floor=$SIGNET_BTC_WITHDRAW_SATS
    floor=$((floor * 10))
    [ "$floor" -ge 10000 ] || floor=10000
    echo "$floor"
}

governance_limits_timelock() {
    local asset="$SIGNET_GOVERNANCE_ASSET" eff cur_max apply_id pending h loose tight floor target bootstrap
    floor="$(governance_limit_floor)"
    eff="$(query_effective_config "$asset")"
    cur_max="$(echo "$eff" | jq -r '.config.maxPerTx // 0')"
    [[ "$cur_max" =~ ^[0-9]+$ ]] || cur_max=0
    if [ "$cur_max" -le 0 ]; then
        bootstrap=$SIGNET_GOVERNANCE_MAX_PER_TX
        if [ "$bootstrap" -le "$floor" ]; then
            log "limits: SIGNET_GOVERNANCE_MAX_PER_TX=$bootstrap is not above the phase1 floor; bootstrapping with $((floor + 1))"
            bootstrap=$((floor + 1))
        fi
        log "limits: bootstrap $asset limitsEnabled=true maxPerTx=$bootstrap (first config applies immediately)"
        apply_id="$(apply_bridge_config "$asset" "limitsEnabled,maxPerTx" "bootstrap limits" \
            --limits-enabled=true --max-per-tx="$bootstrap")"
        approve_bridge_config "$apply_id" "bootstrap limits"
        eff="$(query_effective_config "$asset")"
        cur_max="$(echo "$eff" | jq -r '.config.maxPerTx // 0')"
        [ "$cur_max" = "$bootstrap" ] ||
            fail "limits bootstrap not effective: maxPerTx=$cur_max want=$bootstrap"
        pending="$(echo "$eff" | jq -r '.pendingActivationHeight // 0')"
        [ "${pending:-0}" = "0" ] || fail "limits bootstrap was scheduled (pending=$pending); expected immediate"
        rl "governance bootstrap: $asset limitsEnabled=true maxPerTx=$cur_max (immediate)"
    fi
    if [ "$cur_max" -lt "$floor" ]; then
        fail "limits: $asset maxPerTx=$cur_max is below the phase1 floor $floor (10x max(deposit, withdraw)); a raise is timelocked and cannot take effect now; run ./run.sh reset and rerun"
    fi

    # Loosening (raise the limit): scheduled; the old value stays in force.
    loose=$((cur_max * 2))
    apply_id="$(apply_bridge_config "$asset" "maxPerTx" "raise limit (loosening)" --max-per-tx="$loose")"
    approve_bridge_config "$apply_id" "raise limit (loosening)"
    eff="$(query_effective_config "$asset")"
    h="$(main_height)"
    pending="$(echo "$eff" | jq -r '.pendingActivationHeight // 0')"
    [ "${pending:-0}" -gt "$h" ] ||
        fail "raised limit was not scheduled: pending=$pending height=$h"
    [ "$(echo "$eff" | jq -r '.config.maxPerTx // 0')" = "$cur_max" ] ||
        fail "raised limit took effect before the timelock: maxPerTx=$(echo "$eff" | jq -r '.config.maxPerTx // 0') want old $cur_max"
    rl "timelock (loosening): maxPerTx $cur_max -> $loose scheduled at height $pending; old value remains effective"

    # Tightening (lower the limit): applies now and cancels the pending loosening. The target
    # is deterministic (configured-1, floored at the phase1 floor), so reruns do not keep
    # decrementing; when the target is already in force, re-applying the same value still
    # takes the immediate tightening path and cancels the pending loosening.
    target=$((SIGNET_GOVERNANCE_MAX_PER_TX - 1))
    [ "$target" -ge "$floor" ] || target=$floor
    tight=$target
    [ "$tight" -le "$cur_max" ] || tight=$cur_max
    apply_id="$(apply_bridge_config "$asset" "maxPerTx" "lower limit (tightening)" --max-per-tx="$tight")"
    approve_bridge_config "$apply_id" "lower limit (tightening)"
    eff="$(query_effective_config "$asset")"
    [ "$(echo "$eff" | jq -r '.config.maxPerTx // 0')" = "$tight" ] ||
        fail "tightened limit not effective: maxPerTx=$(echo "$eff" | jq -r '.config.maxPerTx // 0') want=$tight"
    pending="$(echo "$eff" | jq -r '.pendingActivationHeight // 0')"
    [ "${pending:-0}" = "0" ] ||
        fail "tightening did not cancel the pending loosening (pending=$pending)"
    if [ "$tight" -eq "$cur_max" ]; then
        rl "timelock (tightening): maxPerTx held at $tight (phase1 floor/configured target) and the pending loosening was cancelled immediately"
    else
        rl "timelock (tightening): maxPerTx $cur_max -> $tight applied immediately and cancelled the pending loosening"
    fi
    GOV_TIGHT_MAX="$tight"
}

governance_limits_rejection() {
    local amount=$((GOV_TIGHT_MAX + 1)) amt
    [ "$amount" -ge 546 ] || amount=546
    amt="$(awk -v a="$amount" 'BEGIN{printf "%.8f", a/100000000}')"
    expect_send_failure "over-limit BTC withdraw" "bridge withdraw limit exceeded" \
        main_cli send rgbx withdraw -a "$amt" -f 1 -d "$GOV_BAD_BTC_DEST" -s BTC -k "$USER_MAIN_KEY"
    rl "limits enforcement: BTC withdraw of $amount sats rejected at CheckTx (maxPerTx=$GOV_TIGHT_MAX)"
}

governance_global_fee_cap() {
    local apply_id eff got
    # Setting the global fee-rate cap and limitsEnabled=true is a tightening (0/unlimited -> cap):
    # it applies immediately and also repairs a rerun state where limitsEnabled is already false.
    apply_id="$(apply_bridge_config "" "limitsEnabled,withdrawMaxFeeRateSatPerVbyte" \
        "global fee cap" --limits-enabled=true \
        --withdraw-max-fee-rate-sat-per-vbyte="$SIGNET_GOVERNANCE_FEE_RATE_CAP")"
    approve_bridge_config "$apply_id" "global fee cap"
    eff="$(query_effective_config "")"
    got="$(echo "$eff" | jq -r '.config.limitsEnabled // false')"
    [ "$got" = "true" ] || fail "global limitsEnabled=$got (want true for a masked first record)"
    got="$(echo "$eff" | jq -r '.config.withdrawMaxFeeRateSatPerVbyte // 0')"
    [ "$got" = "$SIGNET_GOVERNANCE_FEE_RATE_CAP" ] ||
        fail "global fee-rate cap=$got want=$SIGNET_GOVERNANCE_FEE_RATE_CAP"
    rl "global fee cap: withdrawMaxFeeRateSatPerVbyte=$SIGNET_GOVERNANCE_FEE_RATE_CAP (limitsEnabled=true)"
}

governance_global_master_timelock() {
    local apply_id eff got pending h
    # Disabling the global master switch is a loosening: it must be scheduled and the old
    # protections (limitsEnabled=true and the effective fee-rate cap) stay in force.
    apply_id="$(apply_bridge_config "" "limitsEnabled" "global master off (timelocked)" \
        --limits-enabled=false)"
    approve_bridge_config "$apply_id" "global master off (timelocked)"
    eff="$(query_effective_config "")"
    h="$(main_height)"
    pending="$(echo "$eff" | jq -r '.pendingActivationHeight // 0')"
    [ "${pending:-0}" -gt "$h" ] ||
        fail "global master off was not scheduled: pending=$pending height=$h"
    got="$(echo "$eff" | jq -r '.config.limitsEnabled // false')"
    [ "$got" = "true" ] ||
        fail "global limitsEnabled=$got took effect before the timelock (want true)"
    got="$(echo "$eff" | jq -r '.config.withdrawMaxFeeRateSatPerVbyte // 0')"
    [ "$got" = "$SIGNET_GOVERNANCE_FEE_RATE_CAP" ] ||
        fail "global fee-rate cap=$got changed before the timelock (want $SIGNET_GOVERNANCE_FEE_RATE_CAP)"
    eff="$(query_effective_config "$SIGNET_GOVERNANCE_ASSET")"
    got="$(echo "$eff" | jq -r '.config.limitsEnabled // false')"
    [ "$got" = "true" ] ||
        fail "asset limits disabled before the timelock (limitsEnabled=$got)"
    rl "timelock (global master off): limitsEnabled stays true until height $pending; asset limits remain enforced"
    governance_limits_rejection
}

governance_rgb20_fee() {
    local symbol="$SIGNET_GOVERNANCE_RGB20_SYMBOL" apply_id eff got
    apply_id="$(apply_bridge_config "$symbol" "rgb20WithdrawFee" "rgb20 withdraw fee" \
        --rgb20-withdraw-fee "${symbol}=${SIGNET_GOVERNANCE_RGB20_WITHDRAW_FEE}")"
    approve_bridge_config "$apply_id" "rgb20 withdraw fee"
    eff="$(query_effective_config "$symbol")"
    got="$(echo "$eff" | jq -r '.withdrawFeeMinUnits // 0')"
    [ "$got" = "$SIGNET_GOVERNANCE_RGB20_WITHDRAW_FEE" ] ||
        fail "withdrawFeeMinUnits=$got want=$SIGNET_GOVERNANCE_RGB20_WITHDRAW_FEE"
    got="$(echo "$eff" | jq -r --arg s "$symbol" \
        '[.config.rgb20WithdrawFee[]? | select((.symbol | ascii_upcase) == ($s | ascii_upcase)) | .feeMinUnits] | first // empty')"
    [ "$got" = "$SIGNET_GOVERNANCE_RGB20_WITHDRAW_FEE" ] ||
        fail "effective rgb20WithdrawFee[$symbol]=$got want=$SIGNET_GOVERNANCE_RGB20_WITHDRAW_FEE"
    got="$(echo "$eff" | jq -r '.config.withdrawMaxFeeRateSatPerVbyte // 0')"
    [ "$got" = "$SIGNET_GOVERNANCE_FEE_RATE_CAP" ] ||
        fail "effective fee-rate cap=$got want=$SIGNET_GOVERNANCE_FEE_RATE_CAP"
    rl "fee change: $symbol rgb20WithdrawFee=$SIGNET_GOVERNANCE_RGB20_WITHDRAW_FEE (withdrawFeeMinUnits), withdrawMaxFeeRateSatPerVbyte=$SIGNET_GOVERNANCE_FEE_RATE_CAP"
}

governance_pause() {
    local asset="$SIGNET_GOVERNANCE_ASSET" apply_id eff got pending h
    apply_id="$(apply_bridge_config "$asset" "pauseDeposit" "pause deposits" --pause-deposit=true)"
    approve_bridge_config "$apply_id" "pause deposits"
    eff="$(query_effective_config "$asset")"
    got="$(echo "$eff" | jq -r '.config.pauseDeposit // false')"
    [ "$got" = "true" ] || fail "pauseDeposit not effective after approval (got $got)"
    expect_send_failure "paused deposit" "bridge deposit paused" \
        main_cli send rgbx deposit -a 1000 -d "$USER_MAIN_ADDR" -s BTC \
        --blockHeight 1 --txIndex 0 --blockHash 00 --txData 00 \
        --coinbaseTxData 00 --coinbaseMerkleProof 00 -k "$USER_MAIN_KEY"
    rl "pause: $asset deposits paused (tightening applies immediately); deposit rejected at CheckTx"

    # Unpause is a loosening: it is scheduled, not applied. The paused value stays in force until
    # the activation height -- the asymmetric timelock, by design.
    apply_id="$(apply_bridge_config "$asset" "pauseDeposit" "unpause deposits (timelocked)" --pause-deposit=false)"
    approve_bridge_config "$apply_id" "unpause deposits (timelocked)"
    eff="$(query_effective_config "$asset")"
    h="$(main_height)"
    pending="$(echo "$eff" | jq -r '.pendingActivationHeight // 0')"
    [ "${pending:-0}" -gt "$h" ] || fail "unpause was not scheduled (pending=$pending height=$h)"
    got="$(echo "$eff" | jq -r '.config.pauseDeposit // false')"
    [ "$got" = "true" ] ||
        fail "unpause took effect before the timelock (pauseDeposit=$got); the asymmetric timelock is broken"
    rl "pause: unpause scheduled at height $pending (bridgeConfigTimelockBlocks); paused value remains in force until then"
    log "NOTE: the deposit pause stays in force until the timelock height $pending; immediate unpause is not allowed by design"
}

# Stage-one (BTC-only) bridge governance: apply the global limits master + shared fee-rate cap
# and the BTC asset limits through autonomy, exercise the asymmetric timelock and over-limit
# CheckTx rejection, and leave limits enabled with the cap set (production stage-one state).
# RGB20 fee and deposit pause stay in phase4 (rgb profile).
phase1_governance_btc() {
    local cid g_eff eff max_per_tx apply_id
    rl ""
    rl "## Phase 1 governance — BTC-only on-chain bridge governance (main chain)"
    cid="$(compose ps -q main | head -1)"
    [ -n "$cid" ] || fail "phase1 governance: main container is not running (run ./run.sh up)"
    ensure_main_governance_config "$cid"
    prepare_accounts
    require_cross_chain_asset "BTC"
    ensure_autonomy_exec_funds
    ensure_autonomy_board

    apply_id="$(apply_bridge_config "" "limitsEnabled,withdrawMaxFeeRateSatPerVbyte" \
        "stage1 global limits + fee cap" --limits-enabled=true \
        --withdraw-max-fee-rate-sat-per-vbyte="$SIGNET_GOVERNANCE_FEE_RATE_CAP")"
    approve_bridge_config "$apply_id" "stage1 global limits + fee cap"
    g_eff="$(query_effective_config "")"
    [ "$(echo "$g_eff" | jq -r '.config.limitsEnabled // false')" = "true" ] ||
        fail "stage1 global limitsEnabled is not true"
    [ "$(echo "$g_eff" | jq -r '.config.withdrawMaxFeeRateSatPerVbyte // 0')" = "$SIGNET_GOVERNANCE_FEE_RATE_CAP" ] ||
        fail "stage1 global withdrawMaxFeeRateSatPerVbyte != $SIGNET_GOVERNANCE_FEE_RATE_CAP"
    rl "stage1 governance global: limitsEnabled=true, withdrawMaxFeeRateSatPerVbyte=$SIGNET_GOVERNANCE_FEE_RATE_CAP"

    governance_limits_timelock
    eff="$(query_effective_config "$SIGNET_GOVERNANCE_ASSET")"
    [ "$(echo "$eff" | jq -r '.configured // false')" = "true" ] ||
        fail "$SIGNET_GOVERNANCE_ASSET effective config is not configured after approval"
    [ "$(echo "$eff" | jq -r '.config.limitsEnabled // false')" = "true" ] ||
        fail "$SIGNET_GOVERNANCE_ASSET limitsEnabled is not true after bootstrap"
    max_per_tx="$(echo "$eff" | jq -r '.config.maxPerTx // 0')"
    [ "$max_per_tx" = "$GOV_TIGHT_MAX" ] ||
        fail "$SIGNET_GOVERNANCE_ASSET maxPerTx=$max_per_tx want=$GOV_TIGHT_MAX"
    [ "$(echo "$eff" | jq -r '.config.withdrawMaxFeeRateSatPerVbyte // 0')" = "$SIGNET_GOVERNANCE_FEE_RATE_CAP" ] ||
        fail "$SIGNET_GOVERNANCE_ASSET effective fee-rate cap != $SIGNET_GOVERNANCE_FEE_RATE_CAP"
    rl "stage1 governance asset: $SIGNET_GOVERNANCE_ASSET configured=true limitsEnabled=true maxPerTx=$max_per_tx; fee-rate cap visible"

    governance_limits_rejection
    rl "**Phase 1 governance PASS** (global limits+fee cap, $SIGNET_GOVERNANCE_ASSET limits timelock and over-limit rejection)"
}

cmd_phase4() {
    require_rgb_profile phase4
    rl ""
    rl "## Phase 4 — on-chain bridge governance (main chain: apply/approve, asymmetric timelock, pause/limits, RGB20 fee)"
    preflight
    local cid g_eff g_configured g_limits eff
    cid="$(compose ps -q main | head -1)"
    [ -n "$cid" ] || fail "phase4: main container is not running (run ./run.sh up)"
    ensure_main_governance_config "$cid"
    prepare_accounts
    require_cross_chain_asset "BTC"
    require_cross_chain_asset "$SIGNET_GOVERNANCE_RGB20_SYMBOL"
    ensure_autonomy_exec_funds
    ensure_autonomy_board

    # apply -> autonomy item -> approve; the effective config must reflect the change.
    governance_limits_timelock
    eff="$(query_effective_config "$SIGNET_GOVERNANCE_ASSET")"
    [ "$(echo "$eff" | jq -r '.configured // false')" = "true" ] ||
        fail "$SIGNET_GOVERNANCE_ASSET effective config is not configured after approval"
    rl "apply/approve: $SIGNET_GOVERNANCE_ASSET configured=$(echo "$eff" | jq -r '.configured'), maxPerTx=$(echo "$eff" | jq -r '.config.maxPerTx')"

    # Limit enforcement. On a re-run the global master already vetoes limits (see the cleanup
    # step), so a fresh tightening would not be enforced; skip with a log instead of failing.
    g_eff="$(query_effective_config "")"
    g_configured="$(echo "$g_eff" | jq -r '.configured // false')"
    g_limits="$(echo "$g_eff" | jq -r '.config.limitsEnabled // false')"
    if [ "$g_configured" = "true" ] && [ "$g_limits" = "false" ]; then
        log "limit enforcement: global master already disables limits (previous run); skipping the rejection check"
    else
        governance_limits_rejection
    fi

    # Shared withdraw fee-rate cap (tightening -> immediate), then global master off (loosening -> timelocked).
    governance_global_fee_cap
    governance_global_master_timelock

    # RGB20 fixed withdrawal fee + effective query.
    governance_rgb20_fee

    # Pause / unpause (unpause is timelocked by design).
    governance_pause

    rl "**Phase 4 PASS** (governance: apply/approve, asymmetric timelock, limits/pause, RGB20 fee)"
}

# =====================================================================
# optional monitoring side-car (./run.sh monitoring up|down|check)
# =====================================================================
MONITORING_DIR="$REPO_ROOT/monitoring"
MONITORING_OVERLAY="$ENV_DIR/docker-compose.monitoring.yml"

monitoring_compose() {
    PUSHGATEWAY_PORT="$SIGNET_MONITORING_PUSHGATEWAY_PORT" \
        GRAFANA_PORT="$SIGNET_MONITORING_GRAFANA_PORT" \
        SIGNET_MONITORING_PROMETHEUS_CONFIG="$SIGNET_MONITORING_PROMETHEUS_CONFIG" \
        SIGNET_MONITORING_PROMETHEUS_PORT="$SIGNET_MONITORING_PROMETHEUS_PORT" \
        docker compose -p "$SIGNET_MONITORING_PROJECT" \
        -f "$MONITORING_DIR/docker-compose.yml" \
        -f "$MONITORING_OVERLAY" "$@"
}

monitoring_is_up() {
    monitoring_compose ps --status running --services 2>/dev/null | grep -qx prometheus
}

monitoring_require() {
    command -v docker >/dev/null || fail "docker is required"
    command -v jq >/dev/null || fail "jq is required"
    command -v curl >/dev/null || fail "curl is required"
    [ -d "$MONITORING_DIR" ] || fail "monitoring directory not found: $MONITORING_DIR"
    [ -f "$MONITORING_OVERLAY" ] || fail "monitoring overlay not found: $MONITORING_OVERLAY"
}

# The rendered config keeps the canonical scrape/alert wiring but points the gateway job at this
# stack and gives it a dedicated job name, so it can never collide with a standalone deployment.
render_monitoring_config() {
    local src="$MONITORING_DIR/prometheus/prometheus.yml" dst="$SIGNET_MONITORING_PROMETHEUS_CONFIG"
    [ -f "$src" ] || fail "monitoring source config not found: $src"
    mkdir -p "$(dirname "$dst")"
    sed -e "s|targets: \[\"host.docker.internal:8099\"\]|targets: [\"host.docker.internal:${SIGNET_GATEWAY_PORT}\"]|" \
        -e "s|job_name: rgb-consignment-gateway|job_name: ${SIGNET_MONITORING_JOB_NAME}|" \
        "$src" >"$dst"
    grep -q "host.docker.internal:${SIGNET_GATEWAY_PORT}" "$dst" ||
        fail "rendered Prometheus config: gateway target was not replaced (monitoring/prometheus/prometheus.yml changed?)"
    grep -q "job_name: ${SIGNET_MONITORING_JOB_NAME}" "$dst" ||
        fail "rendered Prometheus config: gateway job name was not replaced"
    log "monitoring: rendered $dst (gateway host.docker.internal:${SIGNET_GATEWAY_PORT}, job ${SIGNET_MONITORING_JOB_NAME})"
}

# Grafana serves HTTPS and refuses to start without the certificate pair its compose file mounts.
ensure_monitoring_cert() {
    local dir="$MONITORING_DIR/grafana/certs"
    [ -f "$dir/server.crt" ] && [ -f "$dir/server.key" ] && return 0
    command -v openssl >/dev/null || fail "openssl is required to create the Grafana TLS certificate"
    log "monitoring: generating the self-signed Grafana certificate"
    "$MONITORING_DIR/scripts/gen-cert.sh" >/dev/null || fail "Grafana certificate generation failed"
}

wait_for_http() {
    local url="$1" name="$2" timeout="${3:-120}" i
    for ((i = 0; i < timeout; i++)); do
        if curl -sfk --noproxy '*' --max-time 2 "$url" >/dev/null 2>&1; then
            return 0
        fi
        sleep 1
    done
    fail "$name not ready at $url after ${timeout}s"
}

# Grafana credentials as compose will resolve them: shell environment first, then monitoring/.env,
# then the template. This mirrors compose interpolation (OS env wins over the .env file).
monitoring_grafana_credentials() {
    local user="${GRAFANA_ADMIN_USER:-}" pass="${GRAFANA_ADMIN_PASSWORD:-}" f v
    for f in "$MONITORING_DIR/.env" "$MONITORING_DIR/.env.example"; do
        [ -f "$f" ] || continue
        if [ -z "$user" ]; then
            v="$(sed -n 's/^GRAFANA_ADMIN_USER=//p' "$f" | tail -1)"
            user="$v"
        fi
        if [ -z "$pass" ]; then
            v="$(sed -n 's/^GRAFANA_ADMIN_PASSWORD=//p' "$f" | tail -1)"
            pass="$v"
        fi
    done
    GRAFANA_USER="${user:-admin}"
    GRAFANA_PASS="${pass:-change-me}"
}

cmd_monitoring_up() {
    monitoring_require
    if [ ! -f "$MONITORING_DIR/.env" ]; then
        log "monitoring: monitoring/.env is absent; compose defaults apply (Grafana admin/change-me)"
    fi
    ensure_monitoring_cert
    render_monitoring_config
    log "monitoring: start project ${SIGNET_MONITORING_PROJECT} (gateway target host.docker.internal:${SIGNET_GATEWAY_PORT})"
    monitoring_compose up -d || fail "monitoring: compose up failed"
    wait_for_http "http://127.0.0.1:${SIGNET_MONITORING_PROMETHEUS_PORT}/-/ready" "prometheus"
    monitoring_compose exec -T alertmanager amtool check-config /etc/alertmanager/alertmanager.yml >/dev/null ||
        fail "monitoring: alertmanager rejected its config"
    wait_for_http "http://127.0.0.1:${SIGNET_MONITORING_PUSHGATEWAY_PORT}/-/ready" "pushgateway"
    wait_for_http "https://127.0.0.1:${SIGNET_MONITORING_GRAFANA_PORT}/api/health" "grafana"
    curl -sf --noproxy '*' -X POST "http://127.0.0.1:${SIGNET_MONITORING_PROMETHEUS_PORT}/-/reload" >/dev/null ||
        fail "monitoring: prometheus rejected the rendered config (see compose logs prometheus)"
    log "monitoring up: prometheus=http://127.0.0.1:${SIGNET_MONITORING_PROMETHEUS_PORT} pushgateway=http://127.0.0.1:${SIGNET_MONITORING_PUSHGATEWAY_PORT} grafana=https://127.0.0.1:${SIGNET_MONITORING_GRAFANA_PORT}"
    rl "monitoring up: project=\`${SIGNET_MONITORING_PROJECT}\`, gateway target=\`host.docker.internal:${SIGNET_GATEWAY_PORT}\`, job=\`${SIGNET_MONITORING_JOB_NAME}\`, grafana=https://127.0.0.1:${SIGNET_MONITORING_GRAFANA_PORT}"
}

cmd_monitoring_down() {
    monitoring_require
    monitoring_compose down || fail "monitoring: compose down failed"
    log "monitoring stopped (project ${SIGNET_MONITORING_PROJECT}); data volumes retained"
    rl "monitoring down: project=\`${SIGNET_MONITORING_PROJECT}\`"
}

cmd_monitoring_check() {
    monitoring_require
    monitoring_is_up || fail "monitoring is not running; run ./run.sh monitoring up first"
    local prom="http://127.0.0.1:${SIGNET_MONITORING_PROMETHEUS_PORT}"
    local grafana="https://127.0.0.1:${SIGNET_MONITORING_GRAFANA_PORT}"
    local gateway_metrics="http://127.0.0.1:${SIGNET_GATEWAY_PORT}/metrics"
    local i health targets rules_json expected loaded ds search metrics

    wait_for_http "$prom/-/ready" "prometheus" 60
    wait_for_http "http://127.0.0.1:${SIGNET_MONITORING_PUSHGATEWAY_PORT}/-/ready" "pushgateway" 60
    monitoring_compose exec -T alertmanager amtool check-config /etc/alertmanager/alertmanager.yml >/dev/null ||
        fail "alertmanager config check failed"
    monitoring_compose exec -T alertmanager amtool --alertmanager.url=http://127.0.0.1:9093 alert query >/dev/null 2>&1 ||
        fail "alertmanager is not answering"
    wait_for_http "$grafana/api/health" "grafana" 60

    # 1) The gateway scrape target is UP. A bounded wait covers the first scrape interval (30s).
    for ((i = 0; i < 120; i++)); do
        targets="$(curl -sf --noproxy '*' "$prom/api/v1/targets?state=active" 2>/dev/null || true)"
        health="$(echo "$targets" | jq -r --arg job "$SIGNET_MONITORING_JOB_NAME" \
            '[.data.activeTargets[]? | select(.labels.job == $job) | .health] | first // empty' 2>/dev/null || true)"
        [ "$health" = "up" ] && break
        sleep 2
    done
    [ "$health" = "up" ] ||
        fail "Prometheus target job=${SIGNET_MONITORING_JOB_NAME} is '${health:-missing}' (want up); check the gateway at ${gateway_metrics} and the rendered config ${SIGNET_MONITORING_PROMETHEUS_CONFIG}"

    # 2) Every alert rule in the shared rules file is loaded.
    monitoring_compose exec -T prometheus promtool check rules /etc/prometheus/rules/rgbx.rules.yml >/dev/null ||
        fail "promtool rejected monitoring/prometheus/rules/rgbx.rules.yml"
    expected="$(grep -c -- '- alert:' "$MONITORING_DIR/prometheus/rules/rgbx.rules.yml" || true)"
    rules_json="$(curl -sf --noproxy '*' "$prom/api/v1/rules?type=alert")" ||
        fail "Prometheus rules API is unreachable"
    loaded="$(echo "$rules_json" | jq '[.data.groups[].rules[]? | select(.type == "alerting")] | length')"
    [ "$loaded" -ge "$expected" ] ||
        fail "Prometheus loaded ${loaded} alert rules, want >= ${expected}"

    # 3) Grafana provisioned the Prometheus datasource and the funds dashboard.
    monitoring_grafana_credentials
    for ((i = 0; i < 30; i++)); do
        ds="$(curl -sfk -u "${GRAFANA_USER}:${GRAFANA_PASS}" "$grafana/api/datasources/uid/prometheus" 2>/dev/null || true)"
        search="$(curl -sfk -u "${GRAFANA_USER}:${GRAFANA_PASS}" --get --data-urlencode "query=RGBX" --data-urlencode "type=dash-db" "$grafana/api/search" 2>/dev/null || true)"
        if echo "$ds" | jq -e '.uid == "prometheus" and .type == "prometheus"' >/dev/null 2>&1 &&
            echo "$search" | jq -e 'any(.[]; (.uid // "") == "rgbx-funds")' >/dev/null 2>&1; then
            break
        fi
        sleep 2
    done
    echo "$ds" | jq -e '.uid == "prometheus" and .type == "prometheus"' >/dev/null 2>&1 ||
        fail "Grafana did not provision the Prometheus datasource: $(echo "$ds" | head -c 300)"
    echo "$search" | jq -e 'any(.[]; (.uid // "") == "rgbx-funds")' >/dev/null 2>&1 ||
        fail "Grafana did not provision the rgbx-funds dashboard: $(echo "$search" | head -c 300)"

    # 4) The gateway exposes the consignment queue gauge the queue alert depends on.
    metrics="$(curl -sf --noproxy '*' "$gateway_metrics")" ||
        fail "gateway /metrics is unreachable at $gateway_metrics (is the signet stack up?)"
    echo "$metrics" | grep -q '^rgb_gateway_consignment_queue_pending ' ||
        fail "gateway /metrics has no rgb_gateway_consignment_queue_pending sample"

    log "monitoring check OK: target=${SIGNET_MONITORING_JOB_NAME}=up, rules=${loaded}/${expected}, alertmanager=ok, grafana=datasource+dashboard, gateway=queue gauge"
    rl "monitoring check PASS: target \`${SIGNET_MONITORING_JOB_NAME}\`=up, alert rules ${loaded}/${expected} loaded, alertmanager config ok, grafana datasource+dashboard provisioned, gateway /metrics has \`rgb_gateway_consignment_queue_pending\`"
}

# The bridge fills the gateway's event ledger from an async outbox. Wait (bounded) for the last
# withdrawal's terminal event: without it a just-settled withdrawal still counts as in-flight and
# the reconcile run would report a diff that is not an accounting incident.
gateway_terminal_probe() {
    local tx="$1" cursor=0 ev has_more
    container_running signet-gateway || return "$WAIT_INVALIDATED"
    while :; do
        ev="$(curl -s --noproxy '*' -H "Authorization: Bearer ${SIGNET_GATEWAY_TOKEN}" \
            "http://127.0.0.1:${SIGNET_GATEWAY_PORT}/bridge/events?cursor=${cursor}&limit=1000" 2>/dev/null || true)"
        [ -n "$ev" ] || return 1
        if echo "$ev" | jq -e --arg h "$tx" \
            '[.events[]? | select(.type == "withdraw.settled" or .type == "withdraw.unlocked") |
              select((.payload.chain33_tx_hash // "") | ascii_downcase == ($h | ascii_downcase))] | length > 0' \
            >/dev/null 2>&1; then
            return 0
        fi
        has_more="$(echo "$ev" | jq -r '.has_more // false' 2>/dev/null || echo false)"
        [ "$has_more" = "true" ] || break
        cursor="$(echo "$ev" | jq -r '.next_cursor // 0' 2>/dev/null || echo 0)"
    done
    return 1
}

wait_gateway_withdraw_terminal() {
    local tx="${1#0x}" timeout="${2:-60}" rc=0
    [ -n "$tx" ] || return 0
    wait_converged "$timeout" 2 "gateway terminal event for the withdrawal" \
        gateway_terminal_probe "$tx" || rc=$?
    case "$rc" in
    0) return 0 ;;
    "$WAIT_INVALIDATED") fail "signet-gateway disappeared while waiting for the withdrawal terminal event" ;;
    "$WAIT_FATAL") fail "gateway terminal event: ${WAIT_CONVERGED_OUT:-terminal error}" ;;
    "$WAIT_TIMEOUT") log "WARN: gateway ledger has no terminal event for $tx after ${timeout}s; reconciling anyway" ;;
    *) log "WARN: gateway ledger read failed (rc=${rc}); reconciling anyway" ;;
    esac
    return 0
}

# Run once after the RGB deposit/withdraw steps, only when the monitoring side-car is up.
# Exit 0 = no diff, 1 = mismatch (a bridge/ledger incident), 2 = a data source failed (report it;
# a closed tunnel or a stopped sidecar is not a bridge bug).
reconcile_if_monitoring_up() {
    if ! monitoring_is_up; then
        log "monitoring: side-car not running; skipping the reconcile check (./run.sh monitoring up enables it)"
        return 0
    fi
    command -v go >/dev/null || fail "go is required to build the reconcile job"
    (cd "$REPO_ROOT" && go build -o "$SIGNET_RECONCILE_BIN" ./plugin/dapp/rgbx/cmd/reconcile) ||
        fail "reconcile build failed"
    wait_gateway_withdraw_terminal "${RGB_LAST_WITHDRAW_TX:-}"

    mkdir -p "$SIGNET_MONITORING_CONFIG_DIR"
    local report json err_file rc=0 diff errors
    report="$SIGNET_MONITORING_CONFIG_DIR/reconcile-$(date +%Y%m%d-%H%M%S).json"
    err_file="$(mktemp "${TMPDIR:-/tmp}/signet-reconcile.XXXXXX")"
    local -a args=(
        -asset BTC
        -asset "${SIGNET_RGB20_SYMBOL}=${SIGNET_SIDECAR_SYMBOL}"
        -chain33-rpc "http://127.0.0.1:${SIGNET_MAIN_JRPC_PORT}"
        -sidecar-grpc "127.0.0.1:${SIGNET_SIDECAR_GRPC_PORT}"
        -gateway-url "http://127.0.0.1:${SIGNET_GATEWAY_PORT}"
        -gateway-token "${SIGNET_GATEWAY_TOKEN:-}"
        -metrics-push "http://127.0.0.1:${SIGNET_MONITORING_PUSHGATEWAY_PORT}"
        -instance signet
        -json
        -report "$report"
    )
    if [ -n "${SIGNET_BTC_RPC_HOST_LOCAL:-}" ] && [ -n "${SIGNET_BTC_RPC_USER:-}" ]; then
        args+=(-btc-rpc "https://${SIGNET_BTC_RPC_HOST_LOCAL}" -btc-user "$SIGNET_BTC_RPC_USER" \
            -btc-pass "${SIGNET_BTC_RPC_PASS:-}" -btc-insecure)
    fi
    json="$("$SIGNET_RECONCILE_BIN" "${args[@]}" 2>"$err_file")" || rc=$?
    case "$rc" in
    0)
        log "reconcile: no diff; report $report"
        rl "reconcile: PASS (no diff, exit 0; report \`$report\`)"
        ;;
    1)
        diff="$(echo "$json" | jq -c '[.assets[] | {asset, diffs: [.diffs[] | select((.ok // false) | not)]}]' 2>/dev/null || true)"
        [ -n "$diff" ] && [ "$diff" != "null" ] || diff="$(head -c 2000 "$report" 2>/dev/null || true)"
        # The liability checks are coverage checks and the ledger-vs-seals check is an
        # equality; after the terminal event wait above, any difference is a real incident.
        rl "**FAIL** reconcile differences (exit 1): ${diff:-see \`$report\`}"
        fail "reconcile reported differences (exit 1): ${diff:-see $report}"
        ;;
    2)
        errors="$(echo "$json" | jq -c '.errors' 2>/dev/null || true)"
        if [ -z "$errors" ] || [ "$errors" = "null" ]; then
            errors="$(tail -3 "$err_file" 2>/dev/null | tr '\n' ' ' || true)"
        fi
        log "WARN: reconcile could not read a data source (exit 2; not a bridge mismatch): ${errors:-see $report}"
        rl "**WARN** reconcile data-source failure (exit 2, not a bridge mismatch): ${errors:-see \`$report\`}"
        ;;
    *)
        fail "reconcile: unexpected exit $rc: $(head -c 1000 "$err_file" 2>/dev/null || true)"
        ;;
    esac
    rm -f "$err_file"
}

cmd_status() {
    echo "--- profile ---"
    echo "  SIGNET_PROFILE=${SIGNET_PROFILE} depositSource=${SIGNET_DEPOSIT_SOURCE}"
    compose ps
    echo "--- runtime ---"
    [ -f "$RUNTIME_ENV" ] && sed 's/^/  /' "$RUNTIME_ENV"
    echo "--- btc ---"
    echo "  height=$(btc_height || echo unreachable)"
    echo "  chain33 btc tip=$(main_cli lightcli btc last 2>/dev/null | jq -r '.height // 0' 2>/dev/null || echo '?')"
}

cmd_down() { compose down --remove-orphans; }
# The sidecar data dir is a host bind mount, not a compose volume. Clearing only the volumes
# leaves the old asset, seals and ledger behind: the next run skips issuance (and with it the
# TSS funding) while the fresh chain has a new TSS key, so deposits cannot be built.
cmd_reset() {
    compose down -v --remove-orphans
    rm -rf "$SIGNET_SIDECAR_DATA_DIR"/ledger.json "$SIGNET_SIDECAR_DATA_DIR"/stock \
        "$SIGNET_SIDECAR_DATA_DIR"/builds "$SIGNET_SIDECAR_DATA_DIR"/user_scripts
    mkdir -p "$SIGNET_SIDECAR_DATA_DIR"
    # runtime.env pins the asset id, TSS key and seals of the previous chain. Keeping it makes
    # the next run skip issuance while the sidecar has no stock, so the nodes refuse to start.
    rm -f "$RUNTIME_ENV"
}

# Standalone seed maintenance: install the seed into existing para volumes that lack it and, when
# a synced node volume is present, refresh the seed from it. No BTC RPC/sync is needed.
cmd_seed() {
    command -v docker >/dev/null || fail "docker is required"
    mkdir -p "$SIGNET_NEUTRINO_SEED_DIR"
    seed_copy --no-create
    seed_refresh
}

mkdir -p "$ENV_DIR/backups" "$SIGNET_SIDECAR_DATA_DIR" "$SIGNET_NEUTRINO_SEED_DIR"
case "$ACTION" in
all)
    cmd_up
    cmd_phase0
    cmd_phase1
    if rgb_enabled; then
        cmd_phase2
        cmd_phase3
        cmd_phase4
    else
        log "profile=${SIGNET_PROFILE}: all stops after phase1 (RGB phases 2..4 skipped)"
    fi
    ;;
phase1-btc)
    # Stage-one production shape: full BTC cross-chain (XBTC) flow without any RGB component.
    cmd_up
    cmd_phase0
    cmd_phase1
    ;;
up) cmd_up ;;
render) preflight; save_runtime; render_configs ;;
build) preflight; build_binaries; if rgb_enabled; then build_sidecar_image; fi ;;
phase0) cmd_phase0 ;;
phase1) cmd_phase1 ;;
phase2) cmd_phase2 ;;
phase3) cmd_phase3 ;;
phase3-withdraw) cmd_phase3_withdraw ;;
phase4) cmd_phase4 ;;
status) cmd_status ;;
down) cmd_down ;;
reset) cmd_reset ;;
seed) cmd_seed ;;
monitoring)
    case "${2:-}" in
    up) cmd_monitoring_up ;;
    down | stop) cmd_monitoring_down ;;
    check) cmd_monitoring_check ;;
    *) fail "usage: ./run.sh monitoring up|down|check" ;;
    esac
    ;;
*) fail "unknown action: $ACTION (up|phase0|phase1|phase1-btc|phase2|phase3|phase4|all|status|down|reset|seed|monitoring)" ;;
esac
