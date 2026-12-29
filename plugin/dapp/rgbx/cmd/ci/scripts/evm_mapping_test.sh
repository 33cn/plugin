#!/usr/bin/env bash
# EVM cross-chain asset mapping (P1/P2) E2E scenario.
#
# Covers:
#   - explicit EVM fork/config on main (addressDriver=eth; preCompile.superManager for the token precompile);
#   - moving XBTC from a normal chain33 account to an eth-format (0x) account;
#   - deploying the per-asset wrapper contract (permissionless from the official RgbxToken template);
#   - EVM balanceOf / decimals / totalSupply matching rgbx state;
#   - EVM transfer (wrapper -> precompile -> rgbx account DB) and negative reverts;
#   - rejecting duplicate wrapper registrations (write-once binding) and minimal malicious wrapper creation
#     code (register/transfer attempted from a non-official constructor);
#   - moving XBTC back to a normal chain33 account and withdrawing via the existing
#     rgbx withdraw path.
#
# Depends on helpers from docker-compose.sh -> scripts/btc_test.sh / rgb20_test.sh.

EVM_RPC_URL="${EVM_RPC_URL:-http://127.0.0.1:8801}"
EVM_DEPLOY_FEE="${EVM_DEPLOY_FEE:-100000000}"
EVM_CALL_FEE="${EVM_CALL_FEE:-50000000}"

function evm_rpc() {
    local method="$1" params="$2"
    curl -s -m 15 -X POST "${EVM_RPC_URL}" \
        -H 'Content-Type: application/json' \
        -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"${method}\",\"params\":${params}}"
}

function evm_hex_to_dec() {
    local h="$1"
    h="${h#0x}"
    h="${h#0X}"
    h="${h//[[:space:]]/}"
    h="${h#"${h%%[!0]*}"}"
    [ -n "${h}" ] || h=0
    echo $((16#${h}))
}

function evm_addr_clean() {
    echo "$1" | tr '[:upper:]' '[:lower:]'
}

function evm_encode_address() {
    local a="${1#0x}"
    printf '000000000000000000000000%s' "$(evm_addr_clean "${a}")"
}

function evm_encode_uint256() {
    printf '%064x' "$1"
}

function evm_asset_balance_units() {
    local symbol="$1" addr="$2"
    curl -s -m 10 -X POST "${EVM_RPC_URL}" \
        -H 'Content-Type: application/json' \
        -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"Chain33.GetBalance\",\"params\":[{\"addresses\":[\"${addr}\"],\"execer\":\"rgbx\",\"asset_exec\":\"rgbx\",\"asset_symbol\":\"${symbol}\"}]}" |
        jq -r '.result[0].balance // "0"'
}

function evm_coin_balance_units() {
    local addr="$1"
    curl -s -m 10 -X POST "${EVM_RPC_URL}" \
        -H 'Content-Type: application/json' \
        -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"Chain33.GetBalance\",\"params\":[{\"addresses\":[\"${addr}\"]}]}" |
        jq -r '.result[0].balance // "0"'
}

function evm_fund_account() {
    local addr="$1" label="$2"
    local bal
    bal=$(evm_coin_balance_units "${addr}")
    # 50 coins is enough for wrapper deployment + many calls; avoid topping up on every
    # rerun just because gas fees left the balance slightly below the initial 100 coins.
    if [ "${bal:-0}" -lt 5000000000 ] 2>/dev/null; then
        local hash bare
        hash=$(${MAIN_CLI} send coins transfer -t "${addr}" -a 100 -k "${GENESIS_KEY}")
        assert_length "${hash}" 66 "evm fund transfer for ${label}"
        bare=$(normalize_tx_hash "${hash}")
        wait_main_tx_committed "${bare}" >/dev/null
        assert_eq "$(main_tx_receipt_ty "${bare}")" "ExecOk" "evm fund transfer receipt for ${label}"
        bal=$(evm_coin_balance_units "${addr}")
    fi
    log_step "  EVM account ${label} (${addr}) gas coins=${bal:-0}"
}

function evm_sign_send_tx() {
    local raw="$1" key="$2"
    local signed sent
    signed=$(${MAIN_CLI} wallet sign -d "${raw}" -k "${key}" -p 2 2>&1 | tr -d '\r' | tail -1)
    assert_non_empty "${signed}" "wallet sign failed for evm tx"
    sent=$(${MAIN_CLI} wallet send -d "${signed}" 2>&1 | tr -d '\r' | tail -1)
    assert_length "${sent}" 66 "evm tx hash (wallet send): ${sent}"
    echo "${sent}"
}

function evm_wait_tx_ty() {
    local hash="$1" bare
    bare=$(normalize_tx_hash "${hash}")
    wait_main_tx_committed "${bare}" >/dev/null
    main_tx_receipt_ty "${bare}"
}

function evm_query_raw() {
    local contract="$1" calldata="$2" caller="${3:-}"
    local payload resp
    payload=$(jq -n --arg a "${contract}" --arg i "${calldata}" --arg c "${caller}" \
        '{address:$a,input:$i,caller:$c}')
    resp=$(curl -s -m 15 -X POST "${EVM_RPC_URL}" \
        -H 'Content-Type: application/json' \
        -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"Chain33.Query\",\"params\":[{\"execer\":\"evm\",\"funcName\":\"Query\",\"payload\":${payload}}]}")
    echo "${resp}" | jq -r '.result.rawData // empty'
}

function evm_wrapper_balance_units() {
    local wrapper="$1" addr="$2" raw
    raw=$(evm_query_raw "${wrapper}" "0x70a08231$(evm_encode_address "${addr}")" "${addr}")
    assert_non_empty "${raw}" "evm balanceOf(${addr}) returned empty"
    evm_hex_to_dec "${raw}"
}

function evm_wrapper_decimals() {
    local wrapper="$1" raw
    raw=$(evm_query_raw "${wrapper}" "0x313ce567" "")
    assert_non_empty "${raw}" "evm decimals() returned empty"
    evm_hex_to_dec "${raw}"
}

function evm_wrapper_total_supply_units() {
    local wrapper="$1" raw
    raw=$(evm_query_raw "${wrapper}" "0x18160ddd" "")
    assert_non_empty "${raw}" "evm totalSupply() returned empty"
    evm_hex_to_dec "${raw}"
}

function evm_query_wrapper() {
    local symbol="$1"
    curl -s -m 10 -X POST "${EVM_RPC_URL}" \
        -H 'Content-Type: application/json' \
        -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"Chain33.Query\",\"params\":[{\"execer\":\"evm\",\"funcName\":\"RgbxWrapper\",\"payload\":{\"data\":\"${symbol}\"}}]}" |
        jq -r '.result.data // empty'
}

function evm_create_and_send_call() {
    local contract="$1" key="$2" parameter="$3"
    local abi req resp raw hash
    abi=$(cat "${ROOT_DIR}/RgbxToken.abi")
    req=$(jq -n --arg contract "${contract}" --arg abi "${abi}" --arg parameter "${parameter}" \
        --argjson fee "${EVM_CALL_FEE}" \
        '{jsonrpc:"2.0",id:1,method:"evm.CreateCallTx",params:[{amount:0,fee:$fee,note:"",parameter:$parameter,contractAddr:$contract,expire:"120s",paraName:"",abi:$abi}]}')
    resp=$(curl -s -m 15 -X POST "${EVM_RPC_URL}" -H 'Content-Type: application/json' -d "${req}")
    raw=$(echo "${resp}" | jq -r '.result // empty')
    assert_non_empty "${raw}" "evm.CreateCallTx failed: $(echo "${resp}" | head -c 400)"
    hash=$(evm_sign_send_tx "${raw}" "${key}")
    echo "${hash}"
}

# evm_deploy_wrapper <key> [symbol] [name]
# Deploys RgbxToken with constructor(name_, symbol_) for the target mapped symbol (default
# EVM_WRAPPER_SYMBOL). The registry symbol must be the mapped symbol (e.g. XBTC /
# XRGB20_USDT); the display name defaults to WrappedBTC / WrappedRGB20USDT.
function evm_deploy_wrapper() {
    local key="$1" symbol="${2:-${EVM_WRAPPER_SYMBOL:-XBTC}}" name="${3:-}"
    if [ -z "${name}" ]; then
        case "${symbol}" in
        XBTC) name="WrappedBTC" ;;
        XRGB20_USDT) name="WrappedRGB20USDT" ;;
        *) name="Wrapped${symbol#X}" ;;
        esac
    fi
    local abi code req resp raw hash bare wrapper alias
    alias="rgbxWrapper_${symbol}"
    abi=$(cat "${ROOT_DIR}/RgbxToken.abi")
    code=$(cat "${ROOT_DIR}/RgbxToken.bin" | tr -d '\r\n')
    req=$(jq -n --arg code "${code}" --arg abi "${abi}" --argjson fee "${EVM_DEPLOY_FEE}" \
        --arg alias "${alias}" --arg name "${name}" --arg symbol "${symbol}" \
        '{jsonrpc:"2.0",id:1,method:"evm.CreateDeployTx",params:[{code:$code,abi:$abi,fee:$fee,note:"",alias:$alias,parameter:("constructor(" + $name + "," + $symbol + ")"),expire:"120s",paraName:"",amount:0}]}')
    resp=$(curl -s -m 15 -X POST "${EVM_RPC_URL}" -H 'Content-Type: application/json' -d "${req}")
    raw=$(echo "${resp}" | jq -r '.result // empty')
    assert_non_empty "${raw}" "evm.CreateDeployTx (${symbol}) failed: $(echo "${resp}" | head -c 400)"
    hash=$(evm_sign_send_tx "${raw}" "${key}")
    bare=$(normalize_tx_hash "${hash}")
    wait_main_tx_committed "${bare}" >/dev/null
    assert_eq "$(main_tx_receipt_ty "${bare}")" "ExecOk" "wrapper deployment receipt (${symbol})"
    wrapper=$(evm_rpc "evm.CalcNewContractAddr" \
        "$(jq -n --arg caller "${EVM_ACCOUNT_ADDR}" --arg txhash "${bare}" '[{caller:$caller, txhash:$txhash}]')" |
        jq -r '.result // empty')
    assert_non_empty "${wrapper}" "evm.CalcNewContractAddr returned empty"
    evm_addr_clean "${wrapper}"
}

# evm_precompile_call_initcode <selector> [32-byte-word-hex ...]
# Builds a minimal EVM creation bytecode whose constructor CALLs the rgbx
# precompile (0x200003) with the ABI-encoded calldata and reverts unless the
# call succeeds. Used to exercise non-official wrapper creation without solc.
function evm_precompile_call_initcode() {
    local calldata="$1"; shift
    local word
    for word in "$@"; do
        calldata+="${word}"
    done
    while [ "${#calldata}" -lt 256 ]; do
        calldata+="00"
    done
    if [ "${#calldata}" -ne 256 ]; then
        fail "evm_precompile_call_initcode: calldata must fit 128 bytes, got ${#calldata} hex chars"
    fi
    local code="" i offset
    for i in 0 1 2 3; do
        offset=$(printf '%02x' $((i * 32)))
        code+="7f${calldata:$((i * 64)):64}60${offset}52"
    done
    # CALL(gas=1000000, to=0x200003, value=0, in=0..100, out=0x80..0x20)
    # ISZERO; PUSH1 0xbd; JUMPI; RETURN(0,0); JUMPDEST; REVERT(0,0)
    code+="60206080606460006000730000000000000000000000000000000000200003620f4240f11560bd5760006000f35b60006000fd"
    printf '%s' "${code}"
}

# evm_deploy_raw_expect_fail <key> <label> <code_hex>
function evm_deploy_raw_expect_fail() {
    local key="$1" label="$2" code="$3"
    local req resp raw hash bare ty
    req=$(jq -n --arg code "${code}" --argjson fee "${EVM_DEPLOY_FEE}" --arg alias "${label}" \
        '{jsonrpc:"2.0",id:1,method:"evm.CreateDeployTx",params:[{code:$code,abi:"",fee:$fee,note:"",alias:$alias,parameter:"",expire:"120s",paraName:"",amount:0}]}')
    resp=$(curl -s -m 15 -X POST "${EVM_RPC_URL}" -H 'Content-Type: application/json' -d "${req}")
    raw=$(echo "${resp}" | jq -r '.result // empty')
    assert_non_empty "${raw}" "malicious wrapper deploy tx creation failed: $(echo "${resp}" | head -c 400)"
    hash=$(evm_sign_send_tx "${raw}" "${key}")
    bare=$(normalize_tx_hash "${hash}")
    wait_main_tx_committed "${bare}" >/dev/null
    ty=$(main_tx_receipt_ty "${bare}")
    if [ "${ty}" = "ExecOk" ]; then
        fail "${label}: non-official wrapper deployment unexpectedly succeeded"
    fi
    log_step "  rejected non-official wrapper deployment: ${label} (receipt=${ty})"
}

function evm_rgbx_transfer() {
    local from_key="$1" to_addr="$2" amount_units="$3" sign_addr_type="$4"
    local amount_decimal hash
    amount_decimal=$(awk "BEGIN{printf \"%.8f\", ${amount_units}/100000000}")
    hash=$(${MAIN_CLI} send rgbx transfer -a "${amount_decimal}" -s XBTC \
        -t "${to_addr}" --signAddrType "${sign_addr_type}" -k "${from_key}")
    assert_length "${hash}" 66 "rgbx transfer tx hash"
    local bare
    bare=$(normalize_tx_hash "${hash}")
    wait_main_tx_committed "${bare}" >/dev/null
    assert_eq "$(main_tx_receipt_ty "${bare}")" "ExecOk" "rgbx transfer receipt"
}

function run_evm_mapping_scenario() {
    log_step "scenario: EVM cross-chain asset mapping (wrapper deploy, reads, EVM transfer, return/withdraw)"
    local symbol="${EVM_WRAPPER_SYMBOL}"
    local account="${EVM_ACCOUNT_ADDR}"
    local to="${EVM_TO_ADDR}"

    # 1) Fund the two eth-format accounts with coins for EVM tx fees.
    evm_fund_account "${account}" "EVM_ACCOUNT"
    evm_fund_account "${to}" "EVM_TO"

    # 2) Put XBTC on the eth-format account through the existing rgbx transfer path.
    local before_user before_account before_to
    before_user=$(query_xbtc_balance "${USER_MAIN_ADDR}")
    assert_true "$(awk "BEGIN{print (${before_user} >= ${EVM_SETUP_AMOUNT}/100000000)?\"true\":\"false\"}")" \
        "USER_MAIN_ADDR needs XBTC for EVM mapping scenario (have=${before_user}, need=${EVM_SETUP_AMOUNT}/1e8)"
    before_account=$(evm_asset_balance_units XBTC "${account}")
    evm_rgbx_transfer "${USER_MAIN_KEY}" "${account}" "${EVM_SETUP_AMOUNT}" 0
    before_account=$((before_account + EVM_SETUP_AMOUNT))
    assert_eq "$(evm_asset_balance_units XBTC "${account}")" "${before_account}" \
        "rgbx XBTC balance of eth-format account after transfer"
    before_to=$(evm_asset_balance_units XBTC "${to}")

    # 3) Reuse an already-registered wrapper or deploy a new one (permissionless official template).
    local wrapper
    wrapper=$(evm_query_wrapper "${symbol}")
    if [ -n "${wrapper}" ]; then
        wrapper=$(evm_addr_clean "${wrapper}")
        log_step "  reusing registered wrapper ${wrapper} for ${symbol}"
    else
        wrapper=$(evm_deploy_wrapper "${EVM_ACCOUNT_KEY}" "${symbol}")
        log_step "  deployed wrapper ${wrapper} for ${symbol}"
        assert_eq "$(evm_addr_clean "$(evm_query_wrapper "${symbol}")")" "${wrapper}" \
            "wrapper registry reverse lookup after deploy"
    fi

    # 4) Read-only views match rgbx state.
    local evm_decimals evm_balance evm_supply supply_resp minted burned
    evm_decimals=$(evm_wrapper_decimals "${wrapper}")
    assert_eq "${evm_decimals}" "8" "wrapper decimals must equal BTC precision"
    evm_balance=$(evm_wrapper_balance_units "${wrapper}" "${account}")
    assert_eq "${evm_balance}" "${before_account}" "wrapper balanceOf(account) must match rgbx account balance"
    supply_resp=$(rgbx_query "GetOperationSupply" "{\"data\":\"${symbol}\"}")
    minted=$(echo "${supply_resp}" | jq -r '.result.minted // "0"')
    burned=$(echo "${supply_resp}" | jq -r '.result.burned // "0"')
    assert_true "$(awk "BEGIN{print (${minted} > 0)?\"true\":\"false\"}")" \
        "operation supply minted must be positive before blaming wrapper totalSupply (minted=${minted}, burned=${burned})"
    evm_supply=$(evm_wrapper_total_supply_units "${wrapper}")
    assert_eq "${evm_supply}" "$((minted - burned))" "wrapper totalSupply must equal minted-burned"
    log_step "  reads: decimals=${evm_decimals} balance=${evm_balance} totalSupply=${evm_supply}"

    # Negative: unknown symbol has no registered wrapper.
    if [ -n "$(evm_query_wrapper "XDOGE_NOT_REGISTERED")" ]; then
        fail "unregistered symbol XDOGE_NOT_REGISTERED unexpectedly returned a wrapper"
    fi

    # 5) EVM transfer EVM_ACCOUNT -> EVM_TO.
    local transfer_hash transfer_ty
    transfer_hash=$(evm_create_and_send_call "${wrapper}" "${EVM_ACCOUNT_KEY}" \
        "transfer(${to}, ${EVM_TRANSFER_AMOUNT})")
    transfer_ty=$(evm_wait_tx_ty "${transfer_hash}")
    assert_eq "${transfer_ty}" "ExecOk" "EVM transfer receipt"
    local after_account after_to
    after_account=$((before_account - EVM_TRANSFER_AMOUNT))
    after_to=$((before_to + EVM_TRANSFER_AMOUNT))
    assert_eq "$(evm_asset_balance_units XBTC "${account}")" "${after_account}" \
        "rgbx account balance after EVM transfer"
    assert_eq "$(evm_asset_balance_units XBTC "${to}")" "${after_to}" \
        "rgbx recipient balance after EVM transfer"
    assert_eq "$(evm_wrapper_balance_units "${wrapper}" "${account}")" "${after_account}" \
        "wrapper balanceOf sender after EVM transfer"
    assert_eq "$(evm_wrapper_balance_units "${wrapper}" "${to}")" "${after_to}" \
        "wrapper balanceOf recipient after EVM transfer"
    log_step "  EVM transfer ok: account=${after_account} to=${after_to}"

    # Negative: EVM transfer above balance reverts and changes nothing.
    local bad_hash bad_ty
    bad_hash=$(evm_create_and_send_call "${wrapper}" "${EVM_ACCOUNT_KEY}" \
        "transfer(${to}, 999999999999)")
    bad_ty=$(evm_wait_tx_ty "${bad_hash}")
    if [ "${bad_ty}" = "ExecOk" ]; then
        fail "over-balance EVM transfer unexpectedly succeeded"
    fi
    assert_eq "$(evm_asset_balance_units XBTC "${account}")" "${after_account}" \
        "reverted EVM transfer must not change sender balance"
    assert_eq "$(evm_asset_balance_units XBTC "${to}")" "${after_to}" \
        "reverted EVM transfer must not change recipient balance"

    # Negative: a duplicate official wrapper for an already-bound symbol is rejected (write-once binding).
    local rogue_abi rogue_code rogue_req rogue_resp rogue_raw rogue_hash rogue_ty
    rogue_abi=$(cat "${ROOT_DIR}/RgbxToken.abi")
    rogue_code=$(cat "${ROOT_DIR}/RgbxToken.bin" | tr -d '\r\n')
    rogue_req=$(jq -n --arg code "${rogue_code}" --arg abi "${rogue_abi}" --argjson fee "${EVM_DEPLOY_FEE}" \
        '{jsonrpc:"2.0",id:1,method:"evm.CreateDeployTx",params:[{code:$code,abi:$abi,fee:$fee,note:"",alias:"rogueWrapper",parameter:"constructor(ROGUE,XBTC)",expire:"120s",paraName:"",amount:0}]}')
    rogue_resp=$(curl -s -m 15 -X POST "${EVM_RPC_URL}" -H 'Content-Type: application/json' -d "${rogue_req}")
    rogue_raw=$(echo "${rogue_resp}" | jq -r '.result // empty')
    assert_non_empty "${rogue_raw}" "rogue deploy tx creation failed unexpectedly"
    rogue_hash=$(evm_sign_send_tx "${rogue_raw}" "${EVM_TO_KEY}")
    rogue_ty=$(evm_wait_tx_ty "${rogue_hash}")
    if [ "${rogue_ty}" = "ExecOk" ]; then
        fail "duplicate wrapper for already-bound symbol unexpectedly succeeded"
    fi
    # Negative: a contract whose creation code is not the official RgbxToken
    # template cannot register or move RGBx balances. Minimal
    # constructor bytecode calls the precompile directly and reverts on rejection.
    local evil_register_code evil_transfer_code wrapper_after_evil
    evil_register_code=$(evm_precompile_call_initcode "f2c298be" \
        "0000000000000000000000000000000000000000000000000000000000000020" \
        "0000000000000000000000000000000000000000000000000000000000000004" \
        "5842544300000000000000000000000000000000000000000000000000000000")
    evm_deploy_raw_expect_fail "${EVM_ACCOUNT_KEY}" "maliciousRgbxRegister" "${evil_register_code}"
    evil_transfer_code=$(evm_precompile_call_initcode "beabacc8" \
        "$(evm_encode_address "${account}")" \
        "$(evm_encode_address "${to}")" \
        "$(evm_encode_uint256 1)")
    evm_deploy_raw_expect_fail "${EVM_ACCOUNT_KEY}" "maliciousRgbxTransfer" "${evil_transfer_code}"
    assert_eq "$(evm_asset_balance_units XBTC "${account}")" "${after_account}" \
        "malicious wrapper must not change sender rgbx balance"
    assert_eq "$(evm_asset_balance_units XBTC "${to}")" "${after_to}" \
        "malicious wrapper must not change recipient rgbx balance"
    wrapper_after_evil=$(evm_addr_clean "$(evm_query_wrapper XBTC)")
    assert_eq "${wrapper_after_evil}" "${wrapper}" \
        "malicious wrapper must not change the registered XBTC wrapper"
    log_step "  negative checks ok: over-balance revert + duplicate wrapper + non-official template rejected"

    # 6) Move part of the XBTC back to a normal chain33 address through the existing
    #    rgbx transfer path (thin wrapper around the same account DB).
    local to_after_transfer
    to_after_transfer=$(evm_asset_balance_units XBTC "${to}")
    evm_rgbx_transfer "${EVM_TO_KEY}" "${USER_MAIN_ADDR}" "${EVM_RETURN_AMOUNT}" 2
    assert_eq "$(evm_asset_balance_units XBTC "${to}")" "$((to_after_transfer - EVM_RETURN_AMOUNT))" \
        "rgbx balance after moving XBTC back to normal account"
    assert_eq "$(evm_wrapper_balance_units "${wrapper}" "${to}")" "$((to_after_transfer - EVM_RETURN_AMOUNT))" \
        "wrapper balanceOf after moving XBTC back"

    # 7) Withdraw the remaining XBTC from the eth-format account using the existing
    #    rgbx withdraw interface (eth-signed tx so tx.From is the 0x account).
    local withdraw_amount_decimal withdraw_hash withdraw_bare
    withdraw_amount_decimal=$(awk "BEGIN{printf \"%.8f\", ${EVM_WITHDRAW_AMOUNT_SATS}/100000000}")
    withdraw_hash=$(${MAIN_CLI} send rgbx withdraw -a "${withdraw_amount_decimal}" -f "${BTC_WITHDRAW_FEE_RATE}" \
        -d "${WITHDRAW_DEST_ADDR}" -s "${MINT_SYMBOL}" --signAddrType 2 -k "${EVM_TO_KEY}")
    assert_length "${withdraw_hash}" 66 "withdraw tx hash from EVM account"
    withdraw_bare=$(normalize_tx_hash "${withdraw_hash}")
    wait_main_tx_committed "${withdraw_bare}" >/dev/null
    assert_eq "$(main_tx_receipt_ty "${withdraw_bare}")" "ExecOk" "withdraw receipt from EVM account"
    wait_no_withdraw_pending_for_user "${to}" "${withdraw_hash}"
    assert_eq "$(evm_asset_balance_units XBTC "${to}")" \
        "$((to_after_transfer - EVM_RETURN_AMOUNT - EVM_WITHDRAW_AMOUNT_SATS))" \
        "rgbx balance after withdraw from EVM account"
    log_step "PASS: EVM mapping: wrapper=${wrapper} account=${account} to=${to} " \
        "transfer=${EVM_TRANSFER_AMOUNT} returned=${EVM_RETURN_AMOUNT} withdrawn=${EVM_WITHDRAW_AMOUNT_SATS}"
}
