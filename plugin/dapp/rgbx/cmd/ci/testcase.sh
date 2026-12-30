#!/usr/bin/env bash
# RGB20 测试入口（由 docker-compose.sh run_tests 通过 source 调用）。
#
# 分工：
#   - 环境初始化（chain33 主链 + 4 para TSS + btcd + DKG）由 docker-compose.sh do_up_only / run_tests 完成；
#   - 本入口负责：RGB20 全部（env/充值/提现/sidecar smoke）+ 桥配置治理（apply -> autonomy ->
#     approve，scripts/governance_test.sh）+ P2WSH 充值（C1/C2）+ 屏蔽旧 BTC 功能用例。
#
# 说明：脚本通过 source 引入（同一进程），可复用 docker-compose.sh 定义的辅助
# （MAIN_CLI/PARA1_CLI/compose_cmd/assert_*/log_step/wait_* 等）。

source "${ROOT_DIR}/scripts/btc_test.sh"
source "${ROOT_DIR}/scripts/rgb20_test.sh"
source "${ROOT_DIR}/scripts/governance_test.sh"
source "${ROOT_DIR}/scripts/evm_mapping_test.sh"
source "${ROOT_DIR}/scripts/backup_test.sh"

function testcase_entry() {
    # ---- 旧 BTC 功能用例（Phase 5 屏蔽，保留函数定义；如需启用去掉注释）----
    # 屏蔽的是 transfer / 旧 BTC 提现 / restart 三条：BTC 提现已迁到 RGB20 侧
    # （见下面的 scenario_rgb20_withdraw，E11/E9/E9-A 覆盖），旧用例断言的是 P2WPKH 时代的路径。
    # run_btc_functional_all

    # ---- RGB20 全部：env + 充值 + 提现 + sidecar smoke ----
    run_rgb20_all

    # ---- BTC 头查询：直接读共识 StateDB + canonical tip 边界 + 旧配置键已下线 ----
    # 放在 RGB20 之后：本场景直接查主链头链（lightcli btc last/header），要求头链已提交。
    scenario_btc_header_state_query

    # ---- P2WSH 充值（C1/C2 新流程）：向桥领派生地址 -> 用户付 BTC -> 桥按 program 归因 -> mint XBTC ----
    # 放在 RGB20 之后：本场景是新增覆盖（此前一直屏蔽），万一卡住也不该吞掉前面已验证过的用例结果。
    scenario_user_deposit_via_btc_tx

    # ---- 扫集（C4）：把上面那笔充值（以及本场景自己那笔）归集回主池 ----
    # 没有扫集，P2WSH 充值地址就是"钱进得去、出不来"：钱停在用户各自的 P2WSH 上，
    # 而提现只能花主池的 BTC。
    scenario_user_deposit_sweep

    # ---- EVM 资产映射（P1/P2）：包装合约 + balanceOf/decimals/totalSupply + EVM 转账 + 转回/提现 ----
    # 放在 P2WSH 充值之后：此时 USER_MAIN_ADDR 已有 XBTC 可转入 eth 格式账户。
    # 放在治理之前：治理的暂停场景最终把 BTC 提现置为 pauseWithdraw=true（解暂停要等时间锁），
    # 本场景会从 EVM 账户发起 XBTC 提现，必须在暂停生效前跑。
    # 放在备份演练之前：演练会销毁并还原全部链数据。
    run_evm_mapping_scenario

    # ---- 桥配置治理（bridge config autonomy）：apply -> 董事会提案/表决 -> approve -> 生效配置 ----
    # 放在 RGB20 之后：此时 RGB20_USDT 已在主链登记（手续费/限额提案要求资产已登记）。
    # 放在 EVM 映射之后：暂停场景只落在 BTC 的 pauseWithdraw 记录上，后续不再有 BTC 提现场景；
    # 解暂停属放松方向要等 14400 块，脚本断言它被调度而不等待生效（见脚本头注释）。
    run_governance_all

    # ---- 上游 native asset 场景（合并 upstream 时保留）：纯 chain33 原生资产 mint
    # + btcMintSpend 的 OP_RETURN 承诺确认。放最后：它覆盖的是**链上原生资产**这条
    # 与 BTC 桥充值不同的路径，失败不影响前面已验过的过桥用例；合并确认路径
    # （checkConfirm 改以 merkle 认证过的交易为准）后需要它来证明旧路径没被改坏。
    scenario_native_asset_mint

    # ---- E14 主动负例：把上面那笔 mint 的确认**再提交一次**，断言被去重护栏拒绝 ----
    # 依赖 scenario_native_asset_mint 导出的 NATIVE_MINT_TX_HASH（在它成功分支里赋值）。
    # 放最后：它需要一笔"已经确认结算过"的 mint，且失败不该吞掉前面已验过的用例结果。
    scenario_duplicate_confirm_rejected "${NATIVE_MINT_TX_HASH}"

    # ---- 备份/恢复演练（#30 / BACKUP_RECOVERY.md G8）：备 → 真的销毁 → 还原 → 充值 + 提现 ----
    # 另含单节点恢复（整组包 + `--only`，只还原 para2）。整体放在**整个入口的最后**：
    # 第一个场景会销毁并还原 main/para1-4/侧车的全部数据（含主链、TSS share、libp2p 身份私钥、
    # 侧车账本），失败时环境停在"已销毁"态 —— 那会盖掉后面所有用例的结果，所以它必须是最后一个。
    # 跳过方式：RGBX_BACKUP_DRILL=0（两个场景一起跳过）。
    run_backup_drill_all
}

# 供 scripts/btc_test.sh 顶层分组调用（当前未启用）。
function run_btc_functional_all() {
    scenario_user_deposit_via_btc_tx
    scenario_user_deposit_sweep
    scenario_user_transfer_crosschain_asset
    scenario_user_withdraw_auto_confirm
    scenario_restart_recovery
}
