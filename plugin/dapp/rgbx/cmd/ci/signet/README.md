# Signet RGB-bridge test environment

A self-contained harness that runs the chain33 RGB bridge (main + 4 para validators + RGB
sidecar + consignment gateway) against an **external** Bitcoin node — signet by default, but
any `bitcoind`/`btcd` network works. There is no local Bitcoin node and **no mining**: every
regtest "mine N blocks" becomes "wait until the public chain advances by N".

It is deliberately isolated from the regtest CI harness one directory up:

| | this harness | regtest CI |
|---|---|---|
| compose project | `rgbx-signet` | `build` / `rgbx-ci` |
| containers | `signet-main`, `signet-para1..4`, `signet-rgb-sidecar`, `signet-gateway` | `<project>-main`, ... |
| host ports | `28080`, `28061`, `28064`, `28801`, `28802` | `18443/18444`, `88xx`, `18080` |
| volumes | `rgbx-signet_signet-*-data` | `rgbx-ci_*` |

## Layout

```
signet/
  docker-compose.yml  compose stack (no btcd); all values via env
  docker-compose.monitoring.yml  opt-in monitoring overlay (used by `./run.sh monitoring`)
  Dockerfile          chain33 node image (built from ./bin)
  run.sh              entry point: up / phase0..4 / all / status / down / reset / monitoring up|down|check
  wait_block.sh       wait-until-height+N with success / timeout / invalidation exits
  .env.example        every knob, no real values
  .gitignore          bin/, data/, backups/, generated configs, RUNLOG.md
  _btc/               host helper: find/spend P2WPKH UTXOs, derive TSS / deposit addresses
  _grpc/              host helper: sidecar ListAssets health probe
```

Sidecar gRPC and the test-sim HTTP endpoints (`/sim/*`) are authenticated with the same bearer
token: `run.sh` generates `SIGNET_SIDECAR_AUTH_TOKEN` (or uses the value from `.env`), writes it
to `runtime.env`, exports it as `RGB_SIDECAR_AUTH_TOKEN` for commands it starts, and injects it
into `rgb-sidecar` and every chain33 node container. A separately started helper or the demo
console must load the token itself (`set -a; . ./runtime.env; set +a`, or export
`RGB_SIDECAR_AUTH_TOKEN`); the demo accepts either `RGB_SIDECAR_AUTH_TOKEN` or
`SIGNET_SIDECAR_AUTH_TOKEN` (and optional `sidecar.authToken` in `config.json`). Set a fixed value
in `.env` only if you need the token to survive across runs; `openssl rand -hex 32` is
recommended.

## Prerequisites

* Docker + Docker Compose v2 (Docker Desktop on macOS is fine).
* Go toolchain (builds linux `chain33`/`chain33-cli`, the gateway and the host helpers).
* An external Bitcoin node with JSON-RPC and P2P reachable from the host, normally through an
  SSH tunnel bound to `127.0.0.1`. The tunnel is managed by hand unless `SIGNET_TUNNEL_SSH` is
  set (see below).
* The node's self-signed `rpc.cert`.
* A faucet WIF with a small amount of BTC (a few tens of thousands of sats on signet).

### TLS hostname requirement

The Go bridge verifies the RPC hostname against the certificate. A tunnel alias such as
`host.docker.internal` is not in btcd's auto-generated SAN list, so set `SIGNET_BTC_RPC_HOST`
to a name that **matches the certificate SAN** (btcd uses its hostname; the cert also carries
`localhost` and `127.0.0.1`). `SIGNET_BTC_RPC_DNS` is the hostname part; compose maps it to
the Docker host gateway so the tunnel bound to the host's loopback is reachable from inside
the containers. The Rust sidecar pins the certificate and ignores the hostname.

P2P (`connectPeers`) is plain TCP and usually goes through `host.docker.internal`.

## Usage

```bash
cd plugin/dapp/rgbx/cmd/ci/signet
cp .env.example .env && $EDITOR .env      # real values only here / in runtime.env
./run.sh all                              # up + phase0 + phase1 + phase2 + phase3
```

Phases (the runner stops at the first failure):

* `up` — render `chain33.test.toml` / `chain33.para{1..4}.toml`, build images, start the
  stack, run DKG, snapshot `(TSS share, chain33 datadir, sidecar /data)`.
* `phase0` — stack/DKG checks, chain33 basics (block/transfer/balance), sidecar gRPC health,
  deposit-address derivation. **No BTC transaction is broadcast.**
* `phase1` — fund the TSS address, issue the RGB asset (rgb profile); under `phase1` run
  BTC-only bridge governance instead; wait for the BTC header relay to catch up, run a minimal
  BTC deposit + BTC withdrawal and assert the withdrawal's consensus terminal state is `settled`.
* `phase2` — RGB (USDT) deposit + withdrawal. (The pending consignment is not provided to the
  sidecar until its anchor BTC transaction has at least one confirmation; the harness waits for
  blocks and retries `AnchorPending` a bounded number of rounds.)
* `phase3` — combined production-shaped flow: BTC deposit → RGB deposit → BTC withdraw →
  RGB withdraw.
* `phase4` — on-chain bridge governance: apply a `BridgeConfig` change, approve it through
  autonomy, and verify the effective-config query; asymmetric timelock (a loosening is
  scheduled, a tightening applies immediately and cancels the pending loosening); pause and
  per-tx limit enforcement; RGB20 fixed withdrawal fee and the shared fee-rate cap.

Useful subcommands: `./run.sh status`, `./run.sh down`, `./run.sh reset` (reset also removes
volumes; the next `up` runs a new DKG, which changes the TSS address and requires re-issuing
the asset).

### Stage-one BTC-only mode (`phase1-btc`)

`./run.sh phase1-btc` (equivalent to `SIGNET_PROFILE=phase1 ./run.sh all`, and the profile can
also be selected per command with `SIGNET_PROFILE=phase1 ./run.sh up|render|phase0|phase1`)
models the stage-one production deployment: **BTC cross-chain (XBTC) only**, with no RGB
component.

What differs from the default `all` run:

| | `all` (profile `rgb`) | `phase1-btc` (profile `phase1`) |
|---|---|---|
| services started | main, para1..4, gateway, rgb-sidecar | main, para1..4 only; stale gateway/sidecar containers are removed |
| `[rpc.sub.light.neutrino.rgb20]` | rendered (with the `allowInsecure*` test opt-ins for plaintext gateway/sidecar) | **omitted** (`initRgb20Adapter` skips) |
| `[rpc.sub.light.neutrino.btcRPC]` | rendered (external signet node RPC, TLS cert + credentials) | **omitted** (pure neutrino P2P watch, no Bitcoin node dependency for the chain33/neutrino node) |
| `depositSource` default | `addrindex` | `watch` (neutrino/btcwallet watch set) |
| sidecar image build | yes | skipped |
| phases run | up, phase0..4 | up, phase0, phase1 |
| phase0 checks | chain33 basics, DKG, deposit address, sidecar gRPC health | same plus BTC-only profile assertions (no rgb20/btcRPC config, no gateway/sidecar containers, official=para1, watch default) |
| phase1 asset issuance / RGB backup | yes | skipped; TSS funding, `wait_header_sync`, `seed_refresh`, BTC-only governance, `deposit_btc`, `withdraw_btc` kept |
| phase1 governance | phase4 (limits, timelock, pause, RGB20 fee) | BTC-only governance before user flow: global limits + fee-rate cap, `XBTC` limits timelock and over-limit CheckTx rejection; the limit left enabled is at least 10x max(deposit, withdraw) (floor 10000 sats) and its tightened target is deterministic across reruns |
| BTC withdrawal check | payout + balance | payout + balance + consensus terminal state `settled` |

An explicit `SIGNET_DEPOSIT_SOURCE` (environment or `.env`) overrides the profile default. The
rgb profile accepts `addrindex` or `watch`; the phase1 profile only supports `watch` — any other
value fails fast in `preflight`/`render_configs` (phase1 renders no
`[rpc.sub.light.neutrino.btcRPC]` section, which `addrindex` requires; `addrindex` is rgb-profile
only). In `watch` mode the
official para1 node imports each registered deposit script into the btcwallet watch set
(`watch set grown` in its logs) and deposits are discovered from the wallet notification stream
once the neutrino filter view is current; the sidecar registry check in `deposit_btc` is
bypassed when no sidecar is present, so it cannot mask a missing import with stale sidecar data.

Signet-only differences that remain in the `phase1` profile (all documented as test values):

* Confirmation depths are low: `[exec.sub.rgbx].minBtcConfirmations=1`,
  `rpc.sub.light.neutrino.blockConfirmations=1`, `mainChainConfirmations=1`. Signet cannot mine
  (production N=6 would add ~60 minutes per deposit) and the solo main chain only advances on a
  transaction (so a pending window >1 would stall). This hides the production `B + N` depth
  interaction described in `CONFIG.md` §2.2.1 / §9.
* `userDepositSweep` uses `intervalSeconds=3`, `minUtxos=1`, `minConfirmations=1` (production
  defaults are 300 / 5 / 6) and `abandonOperators` is the local test address.
* `[mver.autonomy]` uses test ratios / ticket price, and the governance step uses the
  signet-only `SIGNET_GOVERNANCE_MAX_PER_TX` / `SIGNET_GOVERNANCE_FEE_RATE_CAP` values. The
  phase1 limit is clamped to at least 10x the larger configured BTC deposit/withdrawal amount
  (floor 10000 sats), and the tightened target is derived from the configured value rather than
  the current one so reruns do not keep decrementing it.
* `btcWalletBirthday` defaults to the first render/up time of a fresh stack and is persisted in
  `runtime.env`, so later re-renders/resumes keep the same value until `reset` (production must
  set the unified deployment start time); signet also cannot avoid the fresh-wallet-on-history
  alert because the public chain already has blocks.
* The `phase1` profile omits `[rpc.sub.light.neutrino.btcRPC]` from every chain33 config: the
  chain33/neutrino node runs pure P2P watch with no external Bitcoin node dependency. Withdrawals
  broadcast through the neutrino chain client P2P, and deposit/confirmation detection falls back to
  the wallet notification stream. The harness itself still uses the external signet node RPC
  (`.env` `SIGNET_BTC_RPC_*`, TLS cert + credentials) for faucet/TSS funding, transaction/block
  waits and test setup. `watch` mode does not require `addrindex=1`.
* `allowRegtestTimeWarp` is rendered `false` in this profile (it only affects regtest anyway).

Switching between profiles on the same volumes is not supported: the `phase1` and `rgb` runs
differ in issued assets, sidecar state and governance state; run `./run.sh reset` first.

Prerequisites are the same as the default stack (`.env` with the external signet node /
tunnel / RPC cert / faucet WIF and the Go + Docker toolchain). `SIGNET_GATEWAY_TOKEN` and
`SIGNET_SIDECAR_AUTH_TOKEN` are not required for this profile; `status`, `down` and `reset`
also run without them. RGB phases (`phase2`, `phase3`, `phase3-withdraw`, `phase4`) refuse
to run under `SIGNET_PROFILE=phase1`; the default profile keeps the full RGB regression
unchanged.

Use `./run.sh render` with `SIGNET_PROFILE=phase1` to inspect the rendered configs without
starting anything.

### Deploy-time config simulation

`render_configs` can reproduce two production deploy-time settings in the main
`chain33.test.toml` from `.env`. Both are off by default and leave the configs unchanged.

| Variable | Default | Meaning |
|---|---|---|
| `SIGNET_BTC_CHECKPOINT_HEIGHT` | empty | BTC checkpoint anchor height rendered into main `[exec.sub.lightclient]` as `btcCheckpointHeight`. Must be set together with `SIGNET_BTC_CHECKPOINT_HASH` and `SIGNET_BTC_CHECKPOINT_HEADER` (any one without the others fails the render). The height must be a difficulty-period boundary (`height % 2016 == 0`). |
| `SIGNET_BTC_CHECKPOINT_HASH` | empty | 64-hex checkpoint hash rendered as `btcCheckpointHash`. |
| `SIGNET_BTC_CHECKPOINT_HEADER` | empty | 160-hex full 80-byte raw block header rendered as `btcCheckpointHeader`; its derived block hash must match `SIGNET_BTC_CHECKPOINT_HASH` (the executor also validates this at startup). |
| `SIGNET_MAIN_FORK_ENABLE_HEIGHT` | empty / `0` | Empty or `0` renders no `[fork.sub.*]` tables. A positive height `H` appends the fork block (see below); recommended example: `100`. |
| `SIGNET_MAIN_FORK_HOLD_SECONDS` | `60` | Pre-fork observation window used when the fork simulation is enabled; `0` disables the hold (see below). |

The checkpoint belongs in the **main** config only: the para nodes' neutrino relay resolves the
effective anchor from the main-chain lightclient executor (`GetBtcCheckpoint`) on chain, and a
locally configured checkpoint on a para node must match that anchor.

`SIGNET_MAIN_FORK_ENABLE_HEIGHT=H` turns the main config into a fork-simulating config. It is
not enough to append `[fork.sub.rgbx]`/`[fork.sub.lightclient]` alone: chain33 ignores `[fork]`
for the default `Title="local"` (`needSetForkZero()` resets every fork to 0 and skips
`initForkConfig`), so the render also:

* sets the main `Title="chain33"` (keeping `TestNet=true`) so `[fork]` is parsed;
* adds top-level `DisableForkCheck=true` before the first table — with a `[fork]` section chain33
  requires every registered system and dapp fork to be declared and panics otherwise;
  `DisableForkCheck` skips only that check, the declared values still apply;
* appends a complete `[fork.system]` generated from chain33's `chain33.system.fork.toml`: every
  key of the `[fork.system]` table (not `[fork.sub.pq]`) `=0` except `ForkBlockHash=1`, `ForkRootHash=1`
  and the three `ForkQuantum*` keys (`=-1`, disabled), matching the default local
  `setLocalFork()` values (e.g. `ForkStateDBSet=0`); mainnet/registered defaults are not used.
  Because `ForkAccountBlacklist`/`ForkAccountBlacklistV2` are enabled at 0, empty
  `[mver.blacklist.ForkAccountBlacklist]` and `[mver.blacklist.ForkAccountBlacklistV2]` sections
  (`accountBlacklist=[]`) are rendered too; chain33 panics on load if they are missing;
* appends the seven `[fork.sub.*]` tables: `Enable=0` for `coins`, `manage`, `autonomy`,
  `paracross`, `ticket`, and `Enable=<H>` for `rgbx` and `lightclient` (all seven register the
  `Enable` fork key). `paracross` also sets `ForkParaSelfConsStages=0`,
  `ForkParaFullMinerHeight=0`, `ForkParaRootHash=0` because those keys register `MaxHeight` by
  default while local-title `setLocalFork()` forces every fork to 0 (signet main uses paracross).
  Other unlisted dapps (`trade`, `evm`, ...) keep their registered defaults — some are
  `MaxHeight` — so the simulation is no longer fully equivalent to local-title for them; the
  signet main chain does not use them.

Presence of `[fork.sub.*]` tables is also chain33's `AllowUserExec` allow-list: it resets allowed
user execs to exactly those dapps (plus the `user.*` prefix), so the block must list every dapp
the signet main chain uses. This simulates production activation waiting: before height `H` the
main-chain `rgbx`/`lightclient` executors reject transactions, so DKG, header-relay and bridge
transactions wait for the activation height.

The main chain runs `solo` (it only mines when the mempool has a transaction), so it would never
advance to `H` on its own. When `SIGNET_MAIN_FORK_ENABLE_HEIGHT` is positive, `up` runs this
sequence after the para restart (when the main chain is still below `H`):
para restart → pre-fork hold/observe → advance main chain to `>= H` → DKG commit wait
(`wait_auto_dkg_commit`). The early `setup_para_nodegroup_on_main`/restart steps only use
`coins`/`paracross`, whose forks are `Enable=0`, so they do not need `rgbx`/`lightclient`.

The pre-fork hold lasts `SIGNET_MAIN_FORK_HOLD_SECONDS` (default 60; `0` disables the hold). It
runs while the restarted para TSS nodes are waiting on the fork gate and asserts before the main
chain is nudged:

* main-chain height stays below the fork height `H` (transactions already in the mempool may
  still be mined during the hold; if one activates the fork, i.e. height reaches `>= H`, that is
  not a failure — the hold ends early, records the pre-existing-mempool-tx activation, and skips
  the remaining assertions including the marker requirement);
* para1 logs the fork-gate wait marker (`waiting for main-chain fork activation before submitting
  bridge transactions`, from `main_chain_fork_gate.go`) within the window;
* para1..4 containers do not restart (`RestartCount` unchanged) and their logs contain none of
  the neutrino fatal/error markers (Go `panic:`/`fatal error:`, `UNRECOVERABLE`,
  `refuse to start`, `unlock failed`, `ALERT commitDepositTx`, `abandon proposal refused`,
  `different tss pubkey`).

It logs and records in RUNLOG the result (waited seconds, marker seen, no errors, main height
`<start>-><end>` below `H` — or the early pre-existing-tx activation), then `run.sh` advances
the main chain to at least `H` automatically: one small
`coins` transfer per block, with progress logged every ~20 blocks and a timeout failure if it
stalls. This takes roughly `H` seconds at ~1s per block. `phase1` also runs the hold/advance
after `prepare_accounts`, covering a resume where the main chain is still below `H`, and records
the observation result in RUNLOG. Submission is accepted once the last header height is `>= H`
(chain33 `Forks.IsFork` is `height >= fork`; mempool `CheckTx` loads the driver at the
last-header height, so the tx lands in block `H+1`).

### Tunnel connectivity and outage tolerance

The BTC link is expected to drop and recover during a long run. Waits are convergent rather
than fixed: a probe that fails transiently (transport error, or a bridge/ledger state that is
still pending) is polled again, and only three things stop the wait — the probe succeeds, the
total budget for that wait is spent, or a container the wait depends on disappears. Real
product errors (a withdrawal in `released`, a settled withdrawal whose balance is wrong, a
gateway that rejects the signed request) still fail immediately.

| Variable | Default | Meaning |
|---|---|---|
| `SIGNET_RPC_OUTAGE_GRACE_SEC` | `900` | Maximum continuous BTC RPC downtime tolerated for one outage before aborting. Used by `await_btc_rpc`, the header-sync wait, and `wait_block.sh --rpc-grace`. |
| `SIGNET_BRIDGE_READY_TIMEOUT_SEC` | `420` | Total budget for the bridge HTTP convergence wait. |
| `SIGNET_BALANCE_TIMEOUT_SEC` | `2700` | Total budget for the balance-arrival convergence waits. |
| `SIGNET_TUNNEL_SSH` | unset | Optional `user@host`. When set, `await_btc_rpc` starts the two loopback forwards (`28443`, `28444`) while the RPC is unreachable, restarts them when they die, and kills only its own process at exit. Unset keeps the manual-tunnel behavior. |
| `SIGNET_TUNNEL_KEY` | unset | Optional private-key path passed to that `ssh -i`. |

Real hosts and key paths belong only in `.env` (untracked); `.env.example` carries
placeholders. Every unreachable period logs one `OUTAGE_BEGIN` line and one
`OUTAGE_END duration=Ns` line, and the run ends with `OUTAGE_SUMMARY count=N total=Ns`
(plus `TUNNEL_SUMMARY reconnects=N` when self-healing is enabled).

### Monitoring (optional)

The Prometheus/Alertmanager/Pushgateway/Grafana side-car in `monitoring/` is never started by
`all` or a phase. When it is up, `phase2` additionally runs one three-way reconciliation after
the RGB deposit/withdraw steps (exit 0 = no diff; exit 1 fails with the JSON diff; exit 2 is
reported as a data-source failure, not a bridge mismatch).

```bash
./run.sh monitoring up       # render config + start, loopback ports 29090/29091/23000
./run.sh monitoring check    # target UP, rules loaded, Grafana provisioning, queue gauge
./run.sh monitoring down     # stop; data volumes retained
```

The compose project (`rgbx-signet-monitoring`) and volumes are separate from a standalone
`monitoring/` deployment. Grafana keeps HTTPS; generate `monitoring/grafana/certs` with its
`scripts/gen-cert.sh` (the harness does this on first `up`). The rendered Prometheus config is
`data/monitoring/prometheus.signet.yml` and uses the dedicated job name
`signet-consignment-gateway`.

Everything that happens is appended to `RUNLOG.md` (untracked) with the exact commands,
txids, asset ids and balances.

## Governance (phase 4)

`rgbx` runs on the **main chain** (`[fork.sub.rgbx] Enable=-1` on the para nodes); the neutrino
bridge on the para nodes reads the bridge config from main over `mainChainGrpc`. Governance
therefore runs on main: `render_configs` sets `[exec.sub.manage] autonomyExec="autonomy"` and a
signet-only `[mver.autonomy]` block so the on-chain autonomy governance can run and its proposal
item state exists. `BridgeConfigApprove` does not query the autonomy executor: it reads the
executing block's statedb entry `mavl-autonomy-item-<itemId>` directly and checks
`ProposalID`/`ItemTxHash`/`TmintPropItem`/`BoardVoteRes.Pass` (no `QueryChain`, independent of
`autonomyExec`). By default the main config adds **no** `[fork.*]` table: chain33
treats `[fork.sub.*]` presence as an allow-list and would reset `AllowUserExec` to only those
dapps, rejecting rgbx and autonomy themselves. The optional `SIGNET_MAIN_FORK_ENABLE_HEIGHT`
block (see "Deploy-time config simulation") therefore switches `Title` to `chain33`, adds
`DisableForkCheck` plus a complete `[fork.system]`, and lists every dapp the signet main chain
uses in `[fork.sub.*]`.

Phase 4 bootstraps a one-member autonomy board from the genesis account `USER_MAIN_ADDR`. The
main chain runs `solo` (no genesis tickets), so the board's public vote needs ticket power: the
phase deposits into the ticket executor account, opens one `TicketOpen` ticket, funds the
total-vote account with coins, and funds the autonomy exec account (proposal fees are frozen
there, not from the base account). It then for each change: `bridge-config-apply`
→ autonomy `proposalItem` → `voteItem` → `bridge-config-approve`. It asserts:

* the approved config is visible through `GetEffectiveBridgeConfig` and the raw `GetBridgeConfig`;
* an increase of `maxPerTx` is **scheduled** (`pendingActivationHeight > 0`, old value still
  in force) while a decrease applies immediately and cancels the pending loosening;
* `limitsEnabled` plus a tight `maxPerTx` rejects an over-limit withdrawal at CheckTx
  (`bridge withdraw limit exceeded`); the global record's `limitsEnabled=false` master switch
  then vetoes the asset limits, and the same withdrawal reaches the destination check instead;
* `rgb20WithdrawFee` is reflected by `withdrawFeeMinUnits`, and the global
  `withdrawMaxFeeRateSatPerVbyte` cap is merged into the asset's effective config;
* `pauseDeposit=true` rejects a deposit at CheckTx (`bridge deposit paused`), and the unpause is
  **scheduled** (`pendingActivationHeight > 0`) with the paused value still in force.

Prerequisites: phases 1–2 must have run (BTC and `RGB20_USDT` registered; the RGB20 asset needs
the sidecar issuance from phase 1). Phase 4 is idempotent for apply/approve and board setup, and
can be run on its own with `./run.sh phase4`.

**Timelock caveat:** the asymmetric timelock (`bridgeConfigTimelockBlocks`, 14400 blocks) is a
consensus constant. Phase 4 therefore *asserts* the scheduled unpause rather than waiting for
it; the deposit pause stays in force until that height (do not run phase 4 before a phase that
deposits). The limit cleanup is immediate because it uses the global master switch, which is a
first-time record in this phase. The RGB20 withdrawal fee also stays set (reducing it is a
loosening and is timelocked too): a later RGB20 withdrawal must subtract
`withdrawFeeMinUnits` from its invoice.

## Asset issuance and the TSS key

The asset's genesis seal must sit on the **current DKG group key's** P2WPKH address; only that
group can sign later deposits/withdrawals. An asset issued standalone under the sidecar's
default developer key (`0x11…`, signet address `tb1ql3e9p…`) can never be spent by a real
4-node DKG group, so this harness issues a fresh asset under the environment's own TSS pubkey
after `up` (phase 1). To pin an asset instead, set `SIGNET_RGB20_ASSET_ID` in `.env` **and**
pre-populate `SIGNET_SIDECAR_DATA_DIR` (or `SIGNET_SIDECAR_SEED_DIR`) with its ledger; the
sidecar TSS pubkey must then be the one that controls the seal.

Because issuance needs one funded TSS UTXO, phase 1 broadcasts a small BTC transaction; that
is why issuance is not part of phase 0.

## Block waiting

`wait_block.sh` polls `getblockcount` and has three exits: success (`height >= baseline +
delta`), timeout (no new block for `--timeout`, default 15 min), and invalidation (the RPC
stays unreachable for `--rpc-grace`, default 900 s, or `--require-container` is gone). The
bridge's `blockConfirmations=1` keeps the header relay one block behind the node, so some steps
need a block beyond the obvious one; `run.sh` polls in bounded rounds and advances one block per
round instead of spinning.

## Scope

Regtest-only conveniences are intentionally absent: no local btcd, no `generate` mining, no
`build/ci/rgbx` reuse. Anything that cannot work on a public chain is recorded in `RUNLOG.md`
with file:line rather than worked around silently.
