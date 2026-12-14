#!/usr/bin/env bash
# wait_block.sh — wait until the external BTC node's height advances by N blocks.
#
# Signet has no mining: every "mine N blocks" in the regtest harness becomes "wait for the
# public chain to advance by N". This helper polls btcd's getblockcount and always has three
# exits:
#   * success      : height >= baseline + delta
#   * timeout      : no progress for --timeout seconds (default 900, i.e. 15 min per block)
#   * invalidation : the RPC stays unreachable for --rpc-grace seconds (default 900), or
#                    --require-container is gone
# Every unreachable period logs one OUTAGE_BEGIN / OUTAGE_END duration=Ns pair; when
# SIGNET_OUTAGE_LOG is set the completed durations are appended there for run.sh's summary.
#
# Usage:
#   wait_block.sh --delta 1 [--baseline H] [--timeout 900]
#                 [--rpc host:port] [--user U] [--pass P] [--cert FILE]
#                 [--require-container NAME] [--label TEXT] [--rpc-grace SEC]
#
# Environment fallbacks: SIGNET_BTC_RPC_HOST, SIGNET_BTC_RPC_USER, SIGNET_BTC_RPC_PASS,
# SIGNET_BTC_RPC_CERT, SIGNET_WAIT_BLOCK_TIMEOUT_SEC, SIGNET_RPC_OUTAGE_GRACE_SEC,
# SIGNET_OUTAGE_LOG.
set -euo pipefail

delta=1
baseline=""
timeout="${SIGNET_WAIT_BLOCK_TIMEOUT_SEC:-900}"
rpc="${SIGNET_BTC_RPC_HOST:-127.0.0.1:28443}"
user="${SIGNET_BTC_RPC_USER:-}"
pass="${SIGNET_BTC_RPC_PASS:-}"
cert="${SIGNET_BTC_RPC_CERT:-}"
require_container=""
label="btc block"
si_mode=0
# A tunnel reconnect takes seconds; do not abort on a short RPC outage. Abort only when the
# node has been continuously unreachable for this many seconds.
grace="${SIGNET_RPC_OUTAGE_GRACE_SEC:-900}"
outage_log="${SIGNET_OUTAGE_LOG:-}"
outage_start=""

while [ $# -gt 0 ]; do
    case "$1" in
    --delta) delta="$2"; shift 2 ;;
    --baseline) baseline="$2"; shift 2 ;;
    --timeout) timeout="$2"; shift 2 ;;
    --rpc) rpc="$2"; shift 2 ;;
    --user) user="$2"; shift 2 ;;
    --pass) pass="$2"; shift 2 ;;
    --cert) cert="$2"; shift 2 ;;
    --require-container) require_container="$2"; shift 2 ;;
    --label) label="$2"; shift 2 ;;
    --rpc-grace) grace="$2"; shift 2 ;;
    --si) si_mode=1; shift ;;
    *) echo "wait_block: unknown argument $1" >&2; exit 2 ;;
    esac
done

log() { echo "[$(date +'%Y-%m-%d %H:%M:%S')] $*"; }

outage_begin() {
    [ -z "$outage_start" ] || return 0
    outage_start=$(date +%s)
    log "OUTAGE_BEGIN: BTC RPC unreachable"
}

outage_end() {
    [ -n "$outage_start" ] || return 0
    local duration
    duration=$(($(date +%s) - outage_start))
    outage_start=""
    if [ -n "$outage_log" ]; then
        printf '%s\n' "$duration" >>"$outage_log" || true
    fi
    log "OUTAGE_END duration=${duration}s"
}
# Close a still-open outage on every exit path (success, timeout, invalidation).
trap outage_end EXIT

rpc_call() {
    local body="$1"
    local args=(--noproxy '*' -s -S --max-time 10 -H 'content-type: text/plain' --data-binary "$body")
    if [ -n "$cert" ]; then
        args+=(--cacert "$cert" "https://$rpc/")
    else
        args+=("http://$rpc/")
    fi
    if [ -n "$user" ]; then
        args+=(--user "$user:$pass")
    fi
    curl "${args[@]}"
}

height_now() {
    rpc_call '{"jsonrpc":"1.0","id":1,"method":"getblockcount","params":[]}' |
        sed -n 's/.*"result":\([0-9][0-9]*\).*/\1/p'
}

if [ -z "$baseline" ]; then
    for _ in 1 2 3; do
        baseline="$(height_now 2>/dev/null || true)"
        [ -n "$baseline" ] && break
        sleep 2
    done
    [ -n "$baseline" ] || { log "ERROR: cannot read baseline height from $rpc"; exit 3; }
fi

target=$((baseline + delta))
log "$label: waiting for height $baseline -> $target (${rpc})"

unreach=0
last=$baseline
last_change=$(date +%s)
last_ok=$(date +%s)
last_warn=0
while :; do
    if [ -n "$require_container" ] && ! docker inspect -f '{{.State.Running}}' "$require_container" 2>/dev/null | grep -q true; then
        log "ERROR: container $require_container is gone (invalidation); baseline=$baseline target=$target last=$last"
        exit 4
    fi

    now="$(height_now 2>/dev/null || true)"
    if [ -z "$now" ]; then
        unreach=$((unreach + 1))
        outage_begin
        down=$(( $(date +%s) - last_ok ))
        if [ "$last_warn" -eq 0 ] || [ $(( $(date +%s) - last_warn )) -ge 30 ]; then
            log "WARN: RPC unreachable (${down}s down, ${unreach} consecutive), height still $last"
            last_warn=$(date +%s)
        fi
        if [ "$down" -ge "$grace" ]; then
            log "ERROR: BTC RPC unreachable for ${down}s (grace ${grace}s); aborting (target=$target)"
            exit 5
        fi
        sleep 5
        continue
    fi
    unreach=0
    outage_end
    last_ok=$(date +%s)
    if [ "$now" != "$last" ]; then
        last="$now"
        last_change=$(date +%s)
    fi
    if [ "$si_mode" -eq 1 ]; then
        log "$label: height $now (target $target)"
    fi
    if [ "$now" -ge "$target" ]; then
        log "$label: reached height $now (target $target)"
        exit 0
    fi
    if [ $(( $(date +%s) - last_change )) -ge "$timeout" ]; then
        log "ERROR: no block for ${timeout}s (height stuck at $last, target $target); timeout"
        exit 6
    fi
    sleep 5
done
