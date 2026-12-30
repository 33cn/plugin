#!/usr/bin/env bash
# 治理（bridge config autonomy）E2E：apply -> autonomy 董事会审批 -> approve -> 生效配置断言。
#
# 覆盖：
#   1. bridge-config-apply / autonomy proposalItem+voteItem / bridge-config-approve 全链路；
#   2. 生效配置（get-effective-bridge-config）等于提案值（限额、BTC 费率上限、RGB20 固定手续费）；
#   3. 不对称时间锁：放松（提费率上限）进 pending、旧值继续生效；收紧（按字段掩码重设稳定值，
#      以及 BTC 记录 limitsEnabled false -> true 的严格收紧）立即生效并取消未生效的放松；
#   4. 限额拒绝（maxPerTx）与暂停拒绝（pauseWithdraw）；以及未暂停资产上的普通提现照常执行；
#   5. 收尾断言：后续场景依赖的资产没被暂停、限额足够、手续费与 rgb20_test.sh 的期望一致。
#
# 放置：run_rgb20_all 之后（此时 RGB20_USDT 已在主链登记）、备份/恢复演练（破坏性）之前。
# 可关：RGBX_GOVERNANCE_TEST=0。
#
# 链的选择（重要）：本 harness 的 rgbx 执行器与全部 deposit/withdraw/confirm 都在**主链**执行；
# 平行链上 [fork.sub.rgbx] Enable=-1（执行器关闭），桥（para1 的 lightclient）也是从
# mainChainGrpc 读 GetBridgeConfig。因此治理必须在主链跑，配置在 docker-compose.sh 的
# config_main 里按 CI 需要渲染（autonomyExec + [mver.autonomy]）。
# **不要**给主链配置加任何 [fork.sub.*] 表：chain33 把它的存在当成 allow-list，会把
# types.AllowUserExec 重置成仅这些 dapp，rgbx/autonomy 都会被拒。stock chain33.test.toml 没有。
#
# 董事会表决权从哪来：CI 主链是 solo，创世没有票。Board 提案由持票人表决，所以先给提案地址
# 开一张票（把币存进 ticket 合约账户 -> TicketOpen 冻结 TicketPrice），一张票 = [mver.autonomy]
# ticketPrice=10000 -> 1 票；total 地址充 20000 coin = 2 票。公开表决比例取 1%，一张票即可通过。
# Item 提案由董事会表决，boardApproveRatio=50，唯一的董事会成员一票即通过。
#
# 时间锁的现实约束：解暂停/提限额/降费都属放松方向，按 bridgeConfigTimelockBlocks=14400 块
# （约 24h）后惰性生效，CI 不可能等。因此暂停场景的"解暂停"只能断言它被**调度**（旧值仍在
# 生效、动作仍被拒），并把暂停放在 BTC 的 **pauseWithdraw** 记录上（后续场景不再发 BTC 提现）；
# "普通动作仍可用"改用 RGB20_USDT 的普通提现（另一条资产记录，未暂停）来证明。
# RGB20_USDT 记录最终停在稳定值（maxPerTx=500000、费率上限 40、手续费 1000），这个上限不低于
# 备份演练的提现额（cap 500000），手续费与 rgb20_test.sh 的期望值一致，后续场景不受影响。
# BTC 记录最终停在 pauseWithdraw=true + limitsEnabled=true（maxPerTx=1000000）且带一条
# 尚未到激活高度的解暂停；后续场景没有任何 BTC 提现，暂停只影响提现方向，充值/扫集不受影响。

GOV_ASSET_SYMBOL="${GOV_ASSET_SYMBOL:-${RGB20_SYMBOL}}"
GOV_BTC_SYMBOL="${GOV_BTC_SYMBOL:-${MINT_SYMBOL}}"
GOV_BOARD_ADDR="${GOV_BOARD_ADDR:-${USER_MAIN_ADDR}}"
GOV_BOARD_KEY="${GOV_BOARD_KEY:-${USER_MAIN_KEY}}"
# autonomy 的 total 地址（[exec.sub.autonomy] total），getTotalVotes 读它的 coins 余额。
GOV_TOTAL_ADDR="${GOV_TOTAL_ADDR:-16htvcBNSEA7fZhAdLJphDwQRQJaHpyHTp}"

# 提案金额/上限：maxPerTx 必须 >= 备份演练的提现额（RGB20_WITHDRAW_AMOUNT=500000）。
# GOV_FEE_RATE_CAP 是 RGB20 记录的**稳定终值**：bootstrap 与"收紧/取消 pending"两步都把它设回
# 这个值，这样 rerun 时两步都不会变成放松方向（否则第一轮收紧成 40、第二轮 bootstrap 设 50
# 就成了一次放松，会被时间锁拦下，断言必挂）。
GOV_MAX_PER_TX="${GOV_MAX_PER_TX:-500000}"
GOV_FEE_RATE_CAP="${GOV_FEE_RATE_CAP:-40}"
GOV_FEE_RATE_CAP_LOOSE="${GOV_FEE_RATE_CAP_LOOSE:-60}"
GOV_FEE_MIN_UNITS="${GOV_FEE_MIN_UNITS:-${RGB20_WITHDRAW_FEE}}"
# BTC 记录上用来做"严格收紧并取消 pending"的数值上限（只约束提现；后续场景不发 BTC 提现）。
GOV_BTC_TIGHT_MAX_PER_TX="${GOV_BTC_TIGHT_MAX_PER_TX:-1000000}"
# 普通提现（证明未暂停资产照常工作）：10000 最小单位 = 0.0001，低于用户余额，也低于 maxPerTx。
GOV_NORMAL_WITHDRAW_UNITS="${GOV_NORMAL_WITHDRAW_UNITS:-10000}"
GOV_OVER_LIMIT_WITHDRAW_UNITS="${GOV_OVER_LIMIT_WITHDRAW_UNITS:-600000}"
# 治理提案的投票窗口：start = 当前高度 + 偏移（solo 链出块很快，偏移必须覆盖提案交易的
# 提交/落块延迟，否则提案会落在 start 之后被 autonomy 以 ErrSetBlockHeight 拒绝），end = start+30。
GOV_HEIGHT_OFFSET="${GOV_HEIGHT_OFFSET:-20}"
GOV_HEIGHT_WINDOW="${GOV_HEIGHT_WINDOW:-30}"

# 门限换代（threshold rotation）场景参数：确定性测试密钥派生出的新代材料（regtest P2WPKH）。
# 公钥 = 冻结向量 v2 的压缩群公钥；tssAddress = bech32(bcrt, hash160(pubkey))；pkScript = 0014 || hash160。
# 新代只登记为 pending（激活高度远高于 CI 可到达的高度），当前生效代仍是第 0 代，后续场景不受影响。
ROTATION_SYMBOL="${ROTATION_SYMBOL:-${GOV_BTC_SYMBOL}}"
ROTATION_GENERATION="${ROTATION_GENERATION:-1}"
ROTATION_NEW_PUBKEY="${ROTATION_NEW_PUBKEY:-03d1ee32d73a68fe4cef8b5736a0ec96bd4cd3395b3dfee7d6423acc857b286ec2}"
ROTATION_NEW_PK_SCRIPT="${ROTATION_NEW_PK_SCRIPT:-0014d8dfcdc1aeeada6996aa9be1ccfcfc5c3f3a413d}"
ROTATION_NEW_TSS_ADDRESS="${ROTATION_NEW_TSS_ADDRESS:-bcrt1qmr0umsdwatdxn942n0suel8utsln5sfa29wkw0}"
# 激活高度 = 当前高度 + 时间锁(14400) + 大余量：确保整个 CI 期间新代保持 pending、不改变当前生效代。
ROTATION_ACTIVATION_OFFSET="${ROTATION_ACTIVATION_OFFSET:-1000000}"
ROTATION_ACTIVATION_MARGIN="${ROTATION_ACTIVATION_MARGIN:-1000}"

# 资金：total 20000 coin -> 2 票（ticketPrice=10000）；ticket 账户 10100 coin -> 开 1 张票
# （冻结 10000）；autonomy 100 coin -> 提案金（每个提案冻结 1 coin 并在投票后转入合约）。
GOV_TOTAL_FUND_COINS="${GOV_TOTAL_FUND_COINS:-20000}"
GOV_TICKET_FUND_COINS="${GOV_TICKET_FUND_COINS:-10100}"
GOV_AUTONOMY_FUND_COINS="${GOV_AUTONOMY_FUND_COINS:-100}"
# 一张票冻结 10000 coin = 1e12 最小单位。
GOV_TICKET_FROZEN_MIN_UNITS="${GOV_TICKET_FROZEN_MIN_UNITS:-1000000000000}"
GOV_AUTONOMY_FUND_THRESHOLD="${GOV_AUTONOMY_FUND_THRESHOLD:-5000000000}"

# gov_fail：治理辅助函数常在 $( ) 里被调用，stdout 会被赋值语句吃掉；失败信息必须走 stderr，
# 同时以非 0 退出让 set -e/调用方中止。
function gov_fail() {
    log_step "ERROR: $*" 1>&2
    exit 1
}

function gov_main_height() {
    ${MAIN_CLI} block last_header 2>/dev/null | jq -r '.height'
}

function gov_bare_hash() {
    echo "$1" | tr 'A-Z' 'a-z' | sed 's/^0x//'
}

function gov_tx_receipt_ty() {
    ${MAIN_CLI} tx query -s "$1" 2>/dev/null | jq -r '.receipt.tyName // empty' || true
}

# 发送并等待落块，断言回执 ExecOk；打印 "0x..." 形式的交易哈希。
# 用法：gov_require_ok <描述> <命令...>
function gov_require_ok() {
    local desc="$1"
    shift
    local out hash bare ty
    out=$("$@" 2>&1) || true
    hash=$(printf '%s\n' "${out}" | sed '/^[[:space:]]*$/d' | tail -1 | tr -d '\r')
    if ! printf '%s' "${hash}" | grep -Eq '^0x[0-9a-fA-F]{64}$'; then
        gov_fail "${desc}: command did not return a tx hash; output: ${out}"
    fi
    bare=$(gov_bare_hash "${hash}")
    tx_wait "${MAIN_CLI}" "${hash}"
    ty=$(gov_tx_receipt_ty "${bare}")
    if [ "${ty}" != "ExecOk" ]; then
        gov_fail "${desc}: receipt is '${ty}' (want ExecOk), tx=${bare}"
    fi
    printf '%s' "${hash}"
}

# 发送一笔应当被 CheckTx 拒绝的交易（暂停/限额）：断言输出里出现期望错误且不含交易哈希。
# 用法：gov_require_rejected <描述> <期望错误片段> <命令...>
function gov_require_rejected() {
    local desc="$1"
    local want="$2"
    shift 2
    local out
    out=$("$@" 2>&1) || true
    if ! printf '%s' "${out}" | grep -qiF -- "${want}"; then
        gov_fail "${desc}: expected rejection containing '${want}'; output: ${out}"
    fi
    if printf '%s' "${out}" | grep -Eq '0x[0-9a-fA-F]{64}'; then
        gov_fail "${desc}: expected rejection but the command returned a tx hash: ${out}"
    fi
    log_step "governance: ${desc}: rejected as expected (${want})"
}

# solo 主链只在有交易时出块：发一笔 0.001 coin 的转账把高度推到 target。
# 转账目标是 total 地址，多出来的零头只影响投票权重（只会更宽松），不改变判定。
function gov_advance_height_to() {
    local target="$1"
    local cur i
    for ((i = 0; i < 60; i++)); do
        cur=$(gov_main_height)
        if [ "${cur}" -ge "${target}" ]; then
            return 0
        fi
        ${MAIN_CLI} send coins transfer -t "${GOV_TOTAL_ADDR}" -a 0.001 -k "${GOV_BOARD_KEY}" >/dev/null 2>&1 || true
        sleep 0.5
    done
    gov_fail "governance: main chain did not reach height ${target} (last=${cur})"
}

# 主链 JSON-RPC（8801 发布在宿主机）上游余额/冻结额，单位是最小单位。
# field: base 账户用 balance；exec 账户用 balance 或 frozen。
function gov_balance_units() {
    local addr="$1"
    local execer="$2"
    local field="${3:-balance}"
    curl -s -m 5 -X POST "http://127.0.0.1:8801" \
        -H 'Content-Type: application/json' \
        -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"Chain33.GetBalance\",\"params\":[{\"addresses\":[\"${addr}\"],\"execer\":\"${execer}\"}]}" |
        jq -r ".result[0].${field} // 0" 2>/dev/null || true
}

# 用通用 CreateTransaction 发一个 CLI 没提供子命令的 action（这里用于 ticket 的 Topen）。
# payload 里的 bytes 字段按 chain33 jsonpb 约定用 base64。
function gov_send_exec_action() {
    local execer="$1"
    local action="$2"
    local payload="$3"
    local key="$4"
    local created raw signed sent
    created=$(curl -s -m 5 -X POST "http://127.0.0.1:8801" \
        -H 'Content-Type: application/json' \
        -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"Chain33.CreateTransaction\",\"params\":[{\"execer\":\"${execer}\",\"actionName\":\"${action}\",\"payload\":${payload}}]}")
    raw=$(echo "${created}" | jq -r '.result // empty' 2>/dev/null)
    if [ -z "${raw}" ]; then
        gov_fail "CreateTransaction ${execer}/${action} failed: $(echo "${created}" | head -c 500)"
    fi
    signed=$(${MAIN_CLI} wallet sign -d "${raw}" -k "${key}" 2>&1 | tr -d '\r' | tail -1)
    sent=$(${MAIN_CLI} wallet send -d "${signed}" 2>&1 | tr -d '\r' | tail -1)
    if ! printf '%s' "${sent}" | grep -Eq '^0x[0-9a-fA-F]{64}$'; then
        gov_fail "${execer}/${action}: wallet send returned no tx hash: ${sent}"
    fi
    printf '%s' "${sent}"
}

# 提案金从提案人的 autonomy 合约账户冻结；余额低了就补一笔。
function gov_ensure_autonomy_exec_funds() {
    local bal
    bal=$(gov_balance_units "${GOV_BOARD_ADDR}" autonomy balance)
    if awk -v b="${bal:-0}" 'BEGIN{exit !(b+0 >= '"${GOV_AUTONOMY_FUND_THRESHOLD}"')}'; then
        return 0
    fi
    log_step "governance: fund the autonomy exec account (${GOV_AUTONOMY_FUND_COINS} coins) for proposal fees"
    gov_require_ok "governance: fund autonomy exec account" \
        ${MAIN_CLI} send coins send_exec -e autonomy -a "${GOV_AUTONOMY_FUND_COINS}" -k "${GOV_BOARD_KEY}" >/dev/null
}

# solo 主链创世没有票。Board 提案由持票人表决，所以给提案地址开一张票：
# 先把币存进 ticket 合约账户，再 Topen（TicketOpen 从该账户冻结 TicketPrice）。
# 一张票 = [mver.autonomy] ticketPrice=10000 -> 1 票。
function gov_ensure_ticket_vote_power() {
    local frozen payload
    frozen=$(gov_balance_units "${GOV_BOARD_ADDR}" ticket frozen)
    if awk -v f="${frozen:-0}" 'BEGIN{exit !(f+0 >= '"${GOV_TICKET_FROZEN_MIN_UNITS}"')}'; then
        log_step "governance: ticket vote power already present (frozen=${frozen} min units)"
        return 0
    fi
    gov_require_ok "governance: deposit into ticket exec account" \
        ${MAIN_CLI} send coins send_exec -e ticket -a "${GOV_TICKET_FUND_COINS}" -k "${GOV_BOARD_KEY}" >/dev/null
    # pubHashes 是 repeated bytes：chain33 的 jsonpb 只接受 0x hex 或 str:// 前缀，不接受 base64
    # （ErrBytesFormat）。32 个零字节写成 0x + 64 个 0。
    payload=$(printf '{"minerAddress":"%s","count":1,"returnAddress":"%s","randSeed":1,"pubHashes":["0x%s"]}' \
        "${GOV_BOARD_ADDR}" "${GOV_BOARD_ADDR}" "$(printf '0%.0s' $(seq 1 64))")
    gov_require_ok "governance: open one ticket (Topen)" \
        gov_send_exec_action ticket Topen "${payload}" "${GOV_BOARD_KEY}" >/dev/null
    frozen=$(gov_balance_units "${GOV_BOARD_ADDR}" ticket frozen)
    awk -v f="${frozen:-0}" 'BEGIN{exit !(f+0 >= '"${GOV_TICKET_FROZEN_MIN_UNITS}"')}' ||
        gov_fail "ticket open did not freeze vote power (frozen=${frozen} min units, want >= ${GOV_TICKET_FROZEN_MIN_UNITS})"
    log_step "governance: vote power ready (one ticket, frozen=${frozen} min units)"
}

# total 地址的 coins 余额决定 totalVotes；20000 coin / ticketPrice 10000 = 2 票。
function gov_fund_total_votes() {
    local bal
    bal=$(gov_balance_units "${GOV_TOTAL_ADDR}" "" balance)
    if awk -v a="${bal:-0}" 'BEGIN{exit !(a+0 >= '"$((GOV_TOTAL_FUND_COINS * 100000000))"')}'; then
        return 0
    fi
    log_step "governance: fund autonomy total-vote account ${GOV_TOTAL_ADDR} (${GOV_TOTAL_FUND_COINS} coins)"
    gov_require_ok "governance: fund total vote account" \
        ${MAIN_CLI} send coins transfer -t "${GOV_TOTAL_ADDR}" -a "${GOV_TOTAL_FUND_COINS}" -k "${GOV_BOARD_KEY}" >/dev/null
}

# 确保主链上存在包含 GOV_BOARD_ADDR 的 active board（不存在就提案 + 投票；已存在则跳过）。
function gov_ensure_active_board() {
    local boards h start end board_hash board_id status
    boards=$(${MAIN_CLI} autonomy showActiveBoard 2>/dev/null | jq -r '.boards[]?' 2>/dev/null || true)
    if printf '%s\n' "${boards}" | grep -qx "${GOV_BOARD_ADDR}"; then
        log_step "governance: active board already contains ${GOV_BOARD_ADDR}"
        return 0
    fi
    if [ -n "${boards}" ]; then
        gov_fail "an active board exists but does not contain ${GOV_BOARD_ADDR}: [$(printf '%s' "${boards}" | tr '\n' ' ')]"
    fi

    log_step "governance: no active board; creating one with ${GOV_BOARD_ADDR}"
    gov_ensure_ticket_vote_power
    gov_fund_total_votes

    h=$(gov_main_height)
    start=$((h + GOV_HEIGHT_OFFSET))
    end=$((start + GOV_HEIGHT_WINDOW))
    board_hash=$(gov_require_ok "governance: proposalBoard" \
        ${MAIN_CLI} send autonomy proposalBoard -s "${start}" -e "${end}" -u 3 -b "${GOV_BOARD_ADDR}" -k "${GOV_BOARD_KEY}")
    # autonomy 以 "0x"+小写 hex 作为提案 key；统一拼写，避免 CLI 输出大小写差异导致查不到。
    board_id="0x$(gov_bare_hash "${board_hash}")"
    log_step "governance: board proposal ${board_id} (start=${start}, end=${end}); waiting to vote"
    gov_advance_height_to $((start + 1))
    gov_require_ok "governance: voteBoard" \
        ${MAIN_CLI} send autonomy voteBoard -r 1 -p "${board_id}" -k "${GOV_BOARD_KEY}" >/dev/null

    status=$(${MAIN_CLI} autonomy showBoard -p "${board_id}" -y 0 2>/dev/null | jq -r '.propBoards[0].status // empty' || true)
    assert_eq "${status}" "4" "governance: board proposal is not terminated/approved (status=${status})"
    boards=$(${MAIN_CLI} autonomy showActiveBoard 2>/dev/null | jq -r '.boards[]?' 2>/dev/null || true)
    printf '%s\n' "${boards}" | grep -qx "${GOV_BOARD_ADDR}" ||
        gov_fail "board vote passed but active board has no ${GOV_BOARD_ADDR}: [$(printf '%s' "${boards}" | tr '\n' ' ')]"
    log_step "governance: active board ready: $(printf '%s' "${boards}" | tr '\n' ' ')"
}

# 走完整治理流程落地一条桥配置：bridge-config-apply -> autonomy proposalItem+voteItem ->
# bridge-config-approve。参数是 bridge-config-apply 的 flag（不含 -k）。
# 用法：gov_set_config <描述> <bridge-config-apply flags...>
function gov_set_config() {
    local desc="$1"
    shift
    local h start end apply_hash apply_bare item_hash item_id item_status item_pass

    log_step "governance: ${desc}: bridge-config-apply"
    apply_hash=$(gov_require_ok "${desc}: bridge-config-apply" \
        ${MAIN_CLI} send rgbx bridge-config-apply "$@" -k "${GOV_BOARD_KEY}")
    apply_bare=$(gov_bare_hash "${apply_hash}")
    log_step "governance: ${desc}: apply tx ${apply_bare} (autonomy item references this hash)"

    h=$(gov_main_height)
    start=$((h + GOV_HEIGHT_OFFSET))
    end=$((start + GOV_HEIGHT_WINDOW))
    item_hash=$(gov_require_ok "${desc}: autonomy proposalItem" \
        ${MAIN_CLI} send autonomy proposalItem -i "${apply_bare}" -p "CI governance: ${desc}" \
        -s "${start}" -e "${end}" -k "${GOV_BOARD_KEY}")
    item_id="0x$(gov_bare_hash "${item_hash}")"
    log_step "governance: ${desc}: autonomy item ${item_id} (start=${start}, end=${end}); waiting to vote"
    gov_advance_height_to $((start + 1))

    log_step "governance: ${desc}: autonomy voteItem"
    gov_require_ok "${desc}: autonomy voteItem" \
        ${MAIN_CLI} send autonomy voteItem -r 1 -p "${item_id}" -k "${GOV_BOARD_KEY}" >/dev/null

    item_status=$(${MAIN_CLI} autonomy showItem -p "${item_id}" -y 0 2>/dev/null | jq -r '.propItems[0].status // empty' || true)
    assert_eq "${item_status}" "4" "${desc}: autonomy item is not terminated (status=${item_status})"
    item_pass=$(${MAIN_CLI} autonomy showItem -p "${item_id}" -y 0 2>/dev/null | jq -r '.propItems[0].boardVoteRes.pass // false' || true)
    assert_eq "${item_pass}" "true" "${desc}: autonomy item board vote did not pass"

    log_step "governance: ${desc}: bridge-config-approve"
    gov_require_ok "${desc}: bridge-config-approve" \
        ${MAIN_CLI} send rgbx bridge-config-approve --apply-id "${apply_bare}" --item-id "${item_id}" \
        -k "${GOV_BOARD_KEY}" >/dev/null
    log_step "governance: ${desc}: approved and applied"
}

# 归一化十六进制字段（去掉可选 0x 前缀、统一小写），用于 JSON 输出与常量比较。
function gov_rot_norm_hex() {
    printf '%s' "$1" | tr 'A-Z' 'a-z' | sed 's/^0x//'
}

# 门槛换代场景：guardian 全体提交 thresholdRotationApply（同一确定性载荷）→ autonomy 提案/表决 →
# thresholdRotationApprove → 断言新代为 pending 且当前生效代仍是旧代；同时覆盖非 guardian / 跳代 /
# 重复 apply 负例。rerun 时若新代已登记则只校验状态、不重复提交（避免污染/重复治理）。
function gov_test_threshold_rotation() {
    local symbol generation apply_args skip_args reapply_args
    local h activation old_info old_pub old_tss existing_gens existing_status expected_activation
    local apply_id item_hash item_id item_status item_pass start end
    local gens_json gen1_json gen0_json gen1_single gen0_single info_json
    local guardian_keys idx key

    symbol="${ROTATION_SYMBOL}"
    generation="${ROTATION_GENERATION}"
    assert_non_empty "${symbol}" "threshold rotation: rotation symbol empty"
    assert_non_empty "${ROTATION_NEW_PUBKEY}" "threshold rotation: new pubkey empty"
    assert_non_empty "${ROTATION_NEW_TSS_ADDRESS}" "threshold rotation: new tss address empty"
    assert_non_empty "${ROTATION_NEW_PK_SCRIPT}" "threshold rotation: new pkScript empty"

    log_step "governance: threshold rotation (generation ${generation}, symbol ${symbol})"

    old_info=$(${MAIN_CLI} rgbx getCrossChainInfo -s "${symbol}" 2>/dev/null) ||
        gov_fail "threshold rotation: getCrossChainInfo ${symbol} failed"
    old_pub=$(printf '%s' "${old_info}" | jq -r '.pubkey // empty')
    old_tss=$(printf '%s' "${old_info}" | jq -r '.tssAddress // empty')
    assert_non_empty "${old_pub}" "threshold rotation: current generation pubkey empty"
    assert_non_empty "${old_tss}" "threshold rotation: current generation tssAddress empty"

    existing_gens=$(${MAIN_CLI} rgbx getCrossChainGenerations -s "${symbol}" 2>/dev/null) ||
        gov_fail "threshold rotation: getCrossChainGenerations ${symbol} failed"
    existing_status=$(printf '%s' "${existing_gens}" | jq -r --argjson g "${generation}"         '.items[]? | select(.generation == $g) | .status // empty' 2>/dev/null | head -1)

    if [ -n "${existing_status}" ]; then
        # rerun：新代已上链，跳过提交与提案；继续做状态断言（并覆盖重复 apply 负例）。
        log_step "  generation ${generation} already present (status=${existing_status}); verifying without resubmitting"
        expected_activation=$(printf '%s' "${existing_gens}" | jq -r --argjson g "${generation}"             '.items[]? | select(.generation == $g) | .activationHeight // 0' 2>/dev/null | head -1)
    else
        h=$(gov_main_height)
        activation=$((h + ROTATION_ACTIVATION_OFFSET + ROTATION_ACTIVATION_MARGIN))
        apply_args=(
            --asset-symbol "${symbol}"
            --generation "${generation}"
            --tss-address "${ROTATION_NEW_TSS_ADDRESS}"
            --pk-script "${ROTATION_NEW_PK_SCRIPT}"
            --pubkey "${ROTATION_NEW_PUBKEY}"
            --activation-height "${activation}"
        )
        skip_args=(
            --asset-symbol "${symbol}"
            --generation 99
            --tss-address "${ROTATION_NEW_TSS_ADDRESS}"
            --pk-script "${ROTATION_NEW_PK_SCRIPT}"
            --pubkey "${ROTATION_NEW_PUBKEY}"
            --activation-height "${activation}"
        )

        # ---- 负例 1：非 guardian 提交必须被拒 ----
        gov_require_rejected "threshold rotation apply by non-guardian" "invalid guardian committer" \
            ${MAIN_CLI} send rgbx threshold-rotation-apply "${apply_args[@]}" -k "${USER_MAIN_KEY}"

        # ---- 负例 2：跳代（generation != next）必须被拒 ----
        gov_require_rejected "threshold rotation apply skips generation" "threshold rotation generation invalid" \
            ${MAIN_CLI} send rgbx threshold-rotation-apply "${skip_args[@]}" -k "${AUTH_KEY1}"

        # 确定性 applyId（与执行器阈值换代记录同口径）；autonomy item 引用它。
        apply_id=$(${MAIN_CLI} rgbx threshold-rotation-apply-id "${apply_args[@]}" 2>/dev/null | tail -1 | tr -d '\r')
        if ! printf '%s' "${apply_id}" | grep -Eq '^[0-9a-fA-F]{64}$'; then
            gov_fail "threshold rotation: invalid apply id '${apply_id}'"
        fi
        apply_id=$(gov_bare_hash "${apply_id}")
        log_step "  threshold rotation apply id=${apply_id} activation=${activation}"

        # 全体 guardian 提交完全相同的载荷（沿用 CommitDKG 的 guardian 确认语义：凑齐 4 个才生成 pending）。
        guardian_keys=("${AUTH_KEY1}" "${AUTH_KEY2}" "${AUTH_KEY3}" "${AUTH_KEY4}")
        for idx in 0 1 2 3; do
            key="${guardian_keys[${idx}]}"
            gov_require_ok "threshold rotation apply guardian $((idx + 1))" \
                ${MAIN_CLI} send rgbx threshold-rotation-apply "${apply_args[@]}" -k "${key}" >/dev/null
        done
        expected_activation="${activation}"

        # autonomy 提案 + 表决（与 bridge-config 同一套董事会流程）。
        h=$(gov_main_height)
        start=$((h + GOV_HEIGHT_OFFSET))
        end=$((start + GOV_HEIGHT_WINDOW))
        item_hash=$(gov_require_ok "threshold rotation: autonomy proposalItem" \
            ${MAIN_CLI} send autonomy proposalItem -i "${apply_id}" \
            -p "CI governance: threshold rotation generation ${generation}" \
            -s "${start}" -e "${end}" -k "${GOV_BOARD_KEY}")
        item_id="0x$(gov_bare_hash "${item_hash}")"
        log_step "  threshold rotation autonomy item ${item_id} (start=${start}, end=${end}); waiting to vote"
        gov_advance_height_to $((start + 1))
        gov_require_ok "threshold rotation: autonomy voteItem" \
            ${MAIN_CLI} send autonomy voteItem -r 1 -p "${item_id}" -k "${GOV_BOARD_KEY}" >/dev/null
        item_status=$(${MAIN_CLI} autonomy showItem -p "${item_id}" -y 0 2>/dev/null | jq -r '.propItems[0].status // empty' || true)
        assert_eq "${item_status}" "4" "threshold rotation: autonomy item is not terminated (status=${item_status})"
        item_pass=$(${MAIN_CLI} autonomy showItem -p "${item_id}" -y 0 2>/dev/null | jq -r '.propItems[0].boardVoteRes.pass // false' || true)
        assert_eq "${item_pass}" "true" "threshold rotation: autonomy item board vote did not pass"

        gov_require_ok "threshold rotation: threshold-rotation-approve" \
            ${MAIN_CLI} send rgbx threshold-rotation-approve --apply-id "${apply_id}" --item-id "${item_id}" \
            -k "${GOV_BOARD_KEY}" >/dev/null
        log_step "  threshold rotation approved (generation ${generation}, activation=${expected_activation})"
    fi

    # ---- 状态断言：新代 pending、当前代仍是旧代 ----
    gens_json=$(${MAIN_CLI} rgbx getCrossChainGenerations -s "${symbol}" 2>/dev/null) ||
        gov_fail "threshold rotation: getCrossChainGenerations after approval failed"
    gen1_json=$(printf '%s' "${gens_json}" | jq -c --arg g "${generation}" \
        '.items[]? | select((.generation | tostring) == $g)' 2>/dev/null | head -1)
    gen0_json=$(printf '%s' "${gens_json}" | jq -c '.items[]? | select((.generation | tostring) == "0")' 2>/dev/null | head -1)
    assert_non_empty "${gen1_json}" "threshold rotation: generation ${generation} missing from getCrossChainGenerations"
    assert_non_empty "${gen0_json}" "threshold rotation: generation 0 missing from getCrossChainGenerations"
    assert_eq "$(printf '%s' "${gen1_json}" | jq -r '.status // empty')" "pending" \
        "threshold rotation: new generation is not pending before activation"
    assert_eq "$(printf '%s' "${gen1_json}" | jq -r '.activationHeight // 0')" "${expected_activation}" \
        "threshold rotation: new generation activationHeight mismatch"
    assert_eq "$(printf '%s' "${gen1_json}" | jq -r '.retireHeight // 0')" "0" \
        "threshold rotation: latest generation must have no retireHeight"
    assert_eq "$(gov_rot_norm_hex "$(printf '%s' "${gen1_json}" | jq -r '.pubkey // empty')")" \
        "$(gov_rot_norm_hex "${ROTATION_NEW_PUBKEY}")" "threshold rotation: new generation pubkey mismatch"
    assert_eq "$(gov_rot_norm_hex "$(printf '%s' "${gen1_json}" | jq -r '.pkScript // empty')")" \
        "$(gov_rot_norm_hex "${ROTATION_NEW_PK_SCRIPT}")" "threshold rotation: new generation pkScript mismatch"
    assert_eq "$(printf '%s' "${gen1_json}" | jq -r '.tssAddress // empty')" "${ROTATION_NEW_TSS_ADDRESS}" \
        "threshold rotation: new generation tssAddress mismatch"
    assert_eq "$(printf '%s' "${gen0_json}" | jq -r '.status // empty')" "active" \
        "threshold rotation: generation 0 must remain active before activation"
    assert_eq "$(printf '%s' "${gens_json}" | jq -r '.currentGeneration // 0')" "0" \
        "threshold rotation: currentGeneration must stay 0 before activation"

    # 指定代查询：新代 pending、旧代 active。
    gen1_single=$(${MAIN_CLI} rgbx getCrossChainGeneration -s "${symbol}" --generation "${generation}" 2>/dev/null) ||
        gov_fail "threshold rotation: getCrossChainGeneration ${generation} failed"
    assert_eq "$(printf '%s' "${gen1_single}" | jq -r '.generation // 0')" "${generation}" \
        "threshold rotation: getCrossChainGeneration generation mismatch"
    assert_eq "$(printf '%s' "${gen1_single}" | jq -r '.status // empty')" "pending" \
        "threshold rotation: getCrossChainGeneration status must be pending"
    assert_eq "$(printf '%s' "${gen1_single}" | jq -r '.activationHeight // 0')" "${expected_activation}" \
        "threshold rotation: getCrossChainGeneration activationHeight mismatch"
    gen0_single=$(${MAIN_CLI} rgbx getCrossChainGeneration -s "${symbol}" --generation 0 2>/dev/null) ||
        gov_fail "threshold rotation: getCrossChainGeneration 0 failed"
    assert_eq "$(printf '%s' "${gen0_single}" | jq -r '.status // empty')" "active" \
        "threshold rotation: generation 0 status must be active"
    assert_eq "$(gov_rot_norm_hex "$(printf '%s' "${gen0_single}" | jq -r '.pubkey // empty')")" \
        "$(gov_rot_norm_hex "${old_pub}")" "threshold rotation: generation 0 pubkey must equal the pre-rotation key"

    # GetCrossChainInfo 兼容口径：激活前仍返回当前生效的旧代。
    info_json=$(${MAIN_CLI} rgbx getCrossChainInfo -s "${symbol}" 2>/dev/null) ||
        gov_fail "threshold rotation: getCrossChainInfo after approval failed"
    assert_eq "$(gov_rot_norm_hex "$(printf '%s' "${info_json}" | jq -r '.pubkey // empty')")" \
        "$(gov_rot_norm_hex "${old_pub}")" "threshold rotation: effective pubkey must remain the old generation before activation"
    assert_eq "$(printf '%s' "${info_json}" | jq -r '.tssAddress // empty')" "${old_tss}" \
        "threshold rotation: effective tssAddress must remain the old generation before activation"
    assert_eq "$(printf '%s' "${info_json}" | jq -r '.generation // 0')" "0" \
        "threshold rotation: effective generation must remain 0 before activation"

    # ---- 负例 3：已存在代不可被重复申请/覆盖（generation != next） ----
    reapply_args=(
        --asset-symbol "${symbol}"
        --generation "${generation}"
        --tss-address "${ROTATION_NEW_TSS_ADDRESS}"
        --pk-script "${ROTATION_NEW_PK_SCRIPT}"
        --pubkey "${ROTATION_NEW_PUBKEY}"
        --activation-height "${expected_activation}"
    )
    gov_require_rejected "threshold rotation re-apply existing generation" "threshold rotation generation invalid" \
        ${MAIN_CLI} send rgbx threshold-rotation-apply "${reapply_args[@]}" -k "${AUTH_KEY1}"

    log_step "governance: threshold rotation PASS (gen ${generation} pending at height ${expected_activation}; current gen stays 0)"
}

function gov_effective_json() {
    ${MAIN_CLI} rgbx get-effective-bridge-config --asset-symbol "$1" 2>/dev/null || true
}

# jq 表达式取生效配置字段；调用方自行给缺省（proto JSON 省略零值/布尔 false）：
#   数值用 `.field // 0`，布尔用 `.field // false`。
function gov_effective_value() {
    local symbol="$1"
    local expr="$2"
    gov_effective_json "${symbol}" | jq -r "${expr}" 2>/dev/null || true
}

function gov_expect_field() {
    local symbol="$1"
    local expr="$2"
    local expect="$3"
    local desc="$4"
    local actual
    actual=$(gov_effective_value "${symbol}" "${expr}")
    if [ "${actual}" != "${expect}" ]; then
        gov_fail "${desc}: expected ${expr}=${expect}, got '${actual}'; effective=$(gov_effective_json "${symbol}")"
    fi
    log_step "  ${desc}: ${expr}=${actual}"
}

function gov_expect_pending_nonzero() {
    local symbol="$1"
    local desc="$2"
    local pending
    pending=$(gov_effective_value "${symbol}" '.pendingActivationHeight // 0')
    if ! awk -v v="${pending}" 'BEGIN{exit !(v > 0)}'; then
        gov_fail "${desc}: expected a pending (timelocked) loosening, pendingActivationHeight=${pending}; effective=$(gov_effective_json "${symbol}")"
    fi
    log_step "  ${desc}: pendingActivationHeight=${pending} (old value still in force)"
}

# 普通提现：证明未被暂停的资产照常执行。断言链上 Withdraw 回执 ExecOk（治理门已放行），
# 并等待桥结算完成 —— 后续备份演练会校验 sidecar 账本指纹，未完成的结算会在恢复后改动该指纹。
function gov_normal_withdraw() {
    local amount="${GOV_NORMAL_WITHDRAW_UNITS}"
    local fee payout balance_units invoice decimal withdraw_hash

    fee=$(gov_effective_value "${GOV_ASSET_SYMBOL}" '.withdrawFeeMinUnits // 0')
    assert_eq "${fee}" "${GOV_FEE_MIN_UNITS}" "governance: effective withdrawFeeMinUnits before normal withdraw"
    payout=$((amount - fee))
    assert_true "$(awk -v p="${payout}" 'BEGIN{print (p > 0) ? "true" : "false"}')" \
        "governance: normal withdraw ${amount} does not cover the fee ${fee}"

    balance_units=$(query_rgb20_balance_units "${USER_MAIN_ADDR}")
    assert_true "$(awk -v b="${balance_units}" -v a="${amount}" 'BEGIN{print (b >= a) ? "true" : "false"}')" \
        "governance: user balance ${balance_units} is below the normal withdraw ${amount}"

    invoice=$(curl -s -X POST http://127.0.0.1:50064/sim/user_invoice \
        -H "Authorization: Bearer ${RGB_SIDECAR_AUTH_TOKEN:-rgbx-ci-sidecar-auth-token}" \
        -H 'Content-Type: application/json' \
        -d "{\"asset_symbol\":\"${RGB20_SIDECAR_SYMBOL}\",\"amount\":${payout}}" | jq -r '.invoice // empty')
    assert_non_empty "${invoice}" "governance: normal withdraw invoice empty"

    decimal=$(awk "BEGIN{printf \"%.8f\", ${amount}/100000000}")
    withdraw_hash=$(gov_require_ok "governance: normal RGB20 withdraw ($((amount)) min units)" \
        ${MAIN_CLI} send rgbx withdraw -a "${decimal}" -f 0 -d "${invoice}" \
        -s "${GOV_ASSET_SYMBOL}" -k "${GOV_BOARD_KEY}")
    wait_no_withdraw_pending_for_user "${USER_MAIN_ADDR}" "${withdraw_hash}"
    log_step "governance: normal withdrawal of ${amount} min units executed (bridge config gate allows it)"
}

function run_governance_all() {
    if [ "${RGBX_GOVERNANCE_TEST:-1}" != "1" ]; then
        log_step "governance test skipped (RGBX_GOVERNANCE_TEST=${RGBX_GOVERNANCE_TEST})"
        return 0
    fi

    log_step "scenario: bridge config governance (apply -> autonomy board -> approve)"
    assert_non_empty "${GOV_ASSET_SYMBOL}" "governance: asset symbol empty (RGB20 env did not run?)"
    assert_non_empty "${GOV_BTC_SYMBOL}" "governance: BTC symbol empty"

    # 每轮都补一次提案金（每个提案冻结 1 coin）；余额够时不会发交易。
    gov_ensure_autonomy_exec_funds
    gov_ensure_active_board

    # ---- 1. 首次生效（bootstrap）：限额 + 费率上限 + RGB20 固定手续费 ----
    gov_set_config "rgb20 bootstrap config" \
        --asset-symbol "${GOV_ASSET_SYMBOL}" \
        --limits-enabled=true \
        --max-per-tx "${GOV_MAX_PER_TX}" \
        --withdraw-max-fee-rate-sat-per-vbyte "${GOV_FEE_RATE_CAP}" \
        --rgb20-withdraw-fee "${GOV_ASSET_SYMBOL}=${GOV_FEE_MIN_UNITS}" \
        --fields limitsEnabled,maxPerTx,withdrawMaxFeeRateSatPerVbyte,rgb20WithdrawFee
    gov_expect_field "${GOV_ASSET_SYMBOL}" '.configured // false' "true" "bootstrap: configured"
    gov_expect_field "${GOV_ASSET_SYMBOL}" '.config.limitsEnabled // false' "true" "bootstrap: limitsEnabled"
    gov_expect_field "${GOV_ASSET_SYMBOL}" '.config.maxPerTx // 0' "${GOV_MAX_PER_TX}" "bootstrap: maxPerTx"
    gov_expect_field "${GOV_ASSET_SYMBOL}" '.config.withdrawMaxFeeRateSatPerVbyte // 0' "${GOV_FEE_RATE_CAP}" "bootstrap: fee-rate cap"
    gov_expect_field "${GOV_ASSET_SYMBOL}" '.withdrawFeeMinUnits // 0' "${GOV_FEE_MIN_UNITS}" "bootstrap: withdrawFeeMinUnits"
    gov_expect_field "${GOV_ASSET_SYMBOL}" '.config.rgb20WithdrawFee[0].feeMinUnits // 0' "${GOV_FEE_MIN_UNITS}" "bootstrap: raw fee table"
    gov_expect_field "${GOV_ASSET_SYMBOL}" '.pendingActivationHeight // 0' "0" "bootstrap: no pending timelock"

    # ---- 2. 放松（提费率上限）必须进时间锁：pending 有值，旧值仍生效 ----
    gov_set_config "rgb20 loosening (raise fee-rate cap)" \
        --asset-symbol "${GOV_ASSET_SYMBOL}" \
        --withdraw-max-fee-rate-sat-per-vbyte "${GOV_FEE_RATE_CAP_LOOSE}" \
        --fields withdrawMaxFeeRateSatPerVbyte
    gov_expect_pending_nonzero "${GOV_ASSET_SYMBOL}" "loosening: scheduled after timelock"
    gov_expect_field "${GOV_ASSET_SYMBOL}" '.config.withdrawMaxFeeRateSatPerVbyte // 0' "${GOV_FEE_RATE_CAP}" "loosening: old fee-rate cap still in force"

    # ---- 3. 收紧立即生效，并取消未生效的放松 ----
    # 这里把费率上限设回稳定值：执行器按"没有任何字段变宽松"判定为收紧（不改变数值同样成立），
    # 走立即生效分支并把 pending 删掉。更严格的"数值方向收紧 + 取消 pending"在下面 BTC 记录上做
    # （limitsEnabled=false -> true，本身是严格收紧）。
    gov_set_config "rgb20 tightening (cancel pending loosening)" \
        --asset-symbol "${GOV_ASSET_SYMBOL}" \
        --withdraw-max-fee-rate-sat-per-vbyte "${GOV_FEE_RATE_CAP}" \
        --fields withdrawMaxFeeRateSatPerVbyte
    gov_expect_field "${GOV_ASSET_SYMBOL}" '.config.withdrawMaxFeeRateSatPerVbyte // 0' "${GOV_FEE_RATE_CAP}" "tightening: applied immediately"
    gov_expect_field "${GOV_ASSET_SYMBOL}" '.pendingActivationHeight // 0' "0" "tightening: cancelled the pending loosening"

    # ---- 4. 限额拒绝：金额超过 maxPerTx 的提现在 CheckTx 就被拒（早于余额检查） ----
    local over_decimal
    over_decimal=$(awk "BEGIN{printf \"%.8f\", ${GOV_OVER_LIMIT_WITHDRAW_UNITS}/100000000}")
    gov_require_rejected "rgb20 over-limit withdraw" "bridge withdraw limit exceeded" \
        ${MAIN_CLI} send rgbx withdraw -a "${over_decimal}" -f 0 \
        -d "rgb:utxob-ci-governance-overlimit" -s "${GOV_ASSET_SYMBOL}" -k "${GOV_BOARD_KEY}"

    # ---- 5. 暂停（BTC 的 pauseWithdraw，避开后续场景使用的资产）----
    # 首次配置该记录 -> 收紧方向 -> 立即生效。
    gov_set_config "btc withdraw pause" \
        --asset-symbol "${GOV_BTC_SYMBOL}" \
        --pause-withdraw=true \
        --fields pauseWithdraw
    gov_expect_field "${GOV_BTC_SYMBOL}" '.config.pauseWithdraw // false' "true" "pause: btc withdrawals paused"
    gov_expect_field "${GOV_BTC_SYMBOL}" '.pendingActivationHeight // 0' "0" "pause: applied immediately"
    gov_require_rejected "paused btc withdraw" "bridge withdraw paused" \
        ${MAIN_CLI} send rgbx withdraw -a 0.001 -f 20 \
        -d "rgb:utxob-ci-governance-paused" -s "${GOV_BTC_SYMBOL}" -k "${GOV_BOARD_KEY}"

    # 解暂停是放松方向：只能进时间锁（14400 块）。断言它被调度、旧值仍生效、动作仍被拒。
    gov_set_config "btc withdraw unpause (timelocked)" \
        --asset-symbol "${GOV_BTC_SYMBOL}" \
        --pause-withdraw=false \
        --fields pauseWithdraw
    gov_expect_pending_nonzero "${GOV_BTC_SYMBOL}" "unpause: scheduled after timelock"
    gov_expect_field "${GOV_BTC_SYMBOL}" '.config.pauseWithdraw // false' "true" "unpause: brake still engaged until activation"
    gov_require_rejected "btc withdraw while unpause is timelocked" "bridge withdraw paused" \
        ${MAIN_CLI} send rgbx withdraw -a 0.001 -f 20 \
        -d "rgb:utxob-ci-governance-paused" -s "${GOV_BTC_SYMBOL}" -k "${GOV_BOARD_KEY}"

    # 严格收紧（数值方向）：给 BTC 记录打开限额并设 maxPerTx（limitsEnabled false -> true）。
    # 立即生效，并取消上面那条尚未生效的解暂停。rerun 时这两项都已是该值，执行器同样按"无字段
    # 变宽松"判为收紧，于是每轮都能把可能的残留 pending 清掉，断言保持稳定。
    gov_set_config "btc strict tightening (enable limits)" \
        --asset-symbol "${GOV_BTC_SYMBOL}" \
        --limits-enabled=true \
        --max-per-tx "${GOV_BTC_TIGHT_MAX_PER_TX}" \
        --fields limitsEnabled,maxPerTx
    gov_expect_field "${GOV_BTC_SYMBOL}" '.pendingActivationHeight // 0' "0" "strict tightening: cancelled the pending unpause"
    gov_expect_field "${GOV_BTC_SYMBOL}" '.config.limitsEnabled // false' "true" "strict tightening: limits enabled"
    gov_expect_field "${GOV_BTC_SYMBOL}" '.config.maxPerTx // 0' "${GOV_BTC_TIGHT_MAX_PER_TX}" "strict tightening: maxPerTx"
    # 暂停本身没被放松，仍然是生效状态。
    gov_expect_field "${GOV_BTC_SYMBOL}" '.config.pauseWithdraw // false' "true" "strict tightening: pause unchanged"

    # 取消 pending 的上面那一步刚把解暂停删掉了。再提交一次解暂停，让收尾状态是"暂停已生效 +
    # 一条已调度、14400 块后自动解除的放松"——而不是永久卡住 BTC 提现（rerun 时由第 5 步开头的
    # pauseWithdraw=true 清掉上一轮留下的 pending，流程可重复）。
    gov_set_config "btc withdraw unpause rescheduled" \
        --asset-symbol "${GOV_BTC_SYMBOL}" \
        --pause-withdraw=false \
        --fields pauseWithdraw
    gov_expect_pending_nonzero "${GOV_BTC_SYMBOL}" "unpause rescheduled: scheduled after timelock"
    gov_expect_field "${GOV_BTC_SYMBOL}" '.config.pauseWithdraw // false' "true" "unpause rescheduled: brake still engaged until activation"
    gov_require_rejected "btc withdraw while rescheduled unpause is timelocked" "bridge withdraw paused" \
        ${MAIN_CLI} send rgbx withdraw -a 0.001 -f 20 \
        -d "rgb:utxob-ci-governance-paused" -s "${GOV_BTC_SYMBOL}" -k "${GOV_BOARD_KEY}"

    # 未暂停的资产（RGB20_USDT）上的普通提现照常执行：治理只作用于被暂停的那条记录。
    gov_normal_withdraw

    # ---- 6. 收尾状态：后续场景（备份演练）依赖的资产保持可用 ----
    gov_expect_field "${GOV_ASSET_SYMBOL}" '.config.pauseWithdraw // false' "false" "final: rgb20 withdrawals not paused"
    gov_expect_field "${GOV_ASSET_SYMBOL}" '.config.pauseDeposit // false' "false" "final: rgb20 deposits not paused"
    gov_expect_field "${GOV_ASSET_SYMBOL}" '.config.maxPerTx // 0' "${GOV_MAX_PER_TX}" "final: rgb20 maxPerTx"
    gov_expect_field "${GOV_ASSET_SYMBOL}" '.withdrawFeeMinUnits // 0' "${GOV_FEE_MIN_UNITS}" "final: rgb20 withdraw fee"
    # 全局记录始终未配置：暂停只落在上面那条 BTC 提现记录上，不会影响其它方向/资产。
    gov_expect_field "" '.config.pauseWithdraw // false' "false" "final: global withdrawals not paused"
    gov_expect_field "" '.config.pauseDeposit // false' "false" "final: global deposits not paused"

    # ---- 7. 门限多代（threshold rotation）：guardian 确认 + autonomy 审批 + pending/当前代断言 ----
    gov_test_threshold_rotation

    log_step "governance: PASS (BTC withdraw brake is engaged with an unpause scheduled for +14400 blocks; no later scenario withdraws BTC; threshold rotation generation pending)"
}
