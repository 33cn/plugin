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
  Dockerfile          chain33 node image (built from ./bin)
  run.sh              entry point: up / phase0..3 / all / status / down / reset
  wait_block.sh       wait-until-height+N with success / timeout / invalidation exits
  .env.example        every knob, no real values
  .gitignore          bin/, data/, backups/, generated configs, RUNLOG.md
  _btc/               host helper: find/spend P2WPKH UTXOs, derive TSS / deposit addresses
  _grpc/              host helper: sidecar ListAssets health probe
```

## Prerequisites

* Docker + Docker Compose v2 (Docker Desktop on macOS is fine).
* Go toolchain (builds linux `chain33`/`chain33-cli`, the gateway and the host helpers).
* An external Bitcoin node with JSON-RPC and P2P reachable from the host, normally through an
  SSH tunnel bound to `127.0.0.1`.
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
* `phase1` — fund the TSS address, issue the RGB asset, wait for the BTC header relay to catch
  up, run a minimal BTC deposit + BTC withdrawal.
* `phase2` — RGB (USDT) deposit + withdrawal.
* `phase3` — combined production-shaped flow: BTC deposit → RGB deposit → BTC withdraw →
  RGB withdraw.

Useful subcommands: `./run.sh status`, `./run.sh down`, `./run.sh reset` (reset also removes
volumes; the next `up` runs a new DKG, which changes the TSS address and requires re-issuing
the asset).

Everything that happens is appended to `RUNLOG.md` (untracked) with the exact commands,
txids, asset ids and balances.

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
delta`), timeout (no new block for `--timeout`, default 15 min), and invalidation (RPC
unreachable 3 consecutive polls, or `--require-container` is gone). The bridge's
`blockConfirmations=1` keeps the header relay one block behind the node, so some steps need a
block beyond the obvious one; `run.sh` polls in bounded rounds and advances one block per
round instead of spinning.

## Scope

Regtest-only conveniences are intentionally absent: no local btcd, no `generate` mining, no
`build/ci/rgbx` reuse. Anything that cannot work on a public chain is recorded in `RUNLOG.md`
with file:line rather than worked around silently.
