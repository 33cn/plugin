# RGB / BTC bridge signet console

A test-only, role-based console for the signet end-to-end environment at
`plugin/dapp/rgbx/cmd/ci/signet/`. It exercises the real APIs: chain33 transactions, the RGB
consignment gateway, the RGB sidecar, and the external BTC node. The UI has four tabs: **User**,
**EVM Wallet**, **Governance** (submits apply/approve), and **Developer / Integration**. Read-only ops and finance
views live in the Grafana dashboards `rgbx-funds` / `rgbx-finance`; the header links to it.

**This is not production software.** The backend holds signet test private keys, the faucet WIF,
and optional gateway tokens in a local `config.json`; they are never sent to the browser. Bind
the console to loopback and never put real keys, production tokens or production endpoints in it.

The console does **not** start, stop or reset the harness. Start the signet stack first with
`./run.sh all` (or `./run.sh up` plus the phases you need), then run it against that stack.

## Layout

```
demo/
  main.go              embed static files, start the HTTP server
  config.go            backend config + safe browser config
  chain33.go           JSON-RPC: CreateTransaction / SignRawTx / SendTransaction / Query / GetBalance
  gateway.go           deposit requests, status view, consignment.post, events, metrics, SSE
  sidecar.go           gRPC ParseInvoice / ListAssets / ListSeals / GetBalance / Sync + test-sim HTTP
  invoice.go           expected seal / contract / amount lookup, invoice parsing
  btc.go               signet BTC node: faucet send, PSBT broadcast, received total
  ledger.go            append-only event ledger cache, filters, withdraw lifecycle pairing
  ops.go               ops health / para heights / metrics / snapshots / events / sweep
  monitoring.go        optional Alertmanager/Prometheus proxy (backend endpoints; views live in Grafana)
  treasury.go          main-pool balance, seal dust, fee-reserve estimate, BTC tx fee derivation
  finance.go           fee revenue, bridge costs, coverage (derived, labelled estimates; Grafana source)
  gov.go               BridgeConfig read/apply/approve + TSS/seal derivation
  dev.go               allowlisted API explorer + deposit-request SSE proxy
  evm.go               EVM wallet / wrapped RGBX ERC20 reads (eth_call), transfer calldata, receipt proxy
  userhistory.go       on-chain operations + pending + user-related events
  seal_test.go         unit tests for the per-user RGB seal match / fail-closed logic
  server.go            HTTP handlers (see the API table below)
  index.html/app.js/styles.css   static single-page UI (four role tabs, no build step)
  assets/qrcode.min.js           vendored node-qrcode 1.5.1 (MIT)
  assets/rgb-invoice-parser.example.js   contract for a future browser WASM parser
  config.example.json  template; copy to config.json (gitignored)
```

## Run

Prerequisites: Go 1.23+, the signet stack running, and this shell able to reach the published
ports (`28801`, `28080`, `28061`, `28064`) plus the host-side BTC RPC tunnel
(`SIGNET_BTC_RPC_HOST_LOCAL`).

```bash
cd plugin/dapp/rgbx/cmd/ci/signet/demo
cp config.example.json config.json
$EDITOR config.json          # fill in the test keys, BTC RPC and faucet WIF
# The sidecar bearer token comes from config `sidecar.authToken`, else
# RGB_SIDECAR_AUTH_TOKEN, else SIGNET_SIDECAR_AUTH_TOKEN. The signet harness writes the
# token to ../runtime.env, so either source it or export it explicitly:
set -a; . ../runtime.env; set +a        # provides SIGNET_SIDECAR_AUTH_TOKEN
# or: export RGB_SIDECAR_AUTH_TOKEN="$(. ../runtime.env; printf %s "$SIGNET_SIDECAR_AUTH_TOKEN")"
go run . -config config.json
# open http://127.0.0.1:8099
```

`config.json` is gitignored. The example contains the harness' well-known test key
`GENESIS_KEY` / `USER_MAIN_ADDR` (already committed in `run.sh`); replace it if your environment
uses different users.

### Config keys

| Key | Meaning | Where to get it |
| --- | --- | --- |
| `listen` | demo listen address (loopback recommended) | — |
| `chainTitle` | gateway `--chain-title`; must equal the bridge's `guardianParachainTitle` | `user.p.rgbx.` in the signet config |
| `chain33.rpc` | main-chain JSON-RPC | `SIGNET_MAIN_JRPC_PORT` (28801) |
| `gateway.baseUrl` | consignment gateway HTTP | `SIGNET_GATEWAY_PORT` (28080) |
| `gateway.eventsToken` | read-only gateway token for `GET /bridge/events*` and `/bridge/metrics/latest` | optional `--events-token` on the gateway; when empty the bridge token is used for reads |
| `gateway.bridgeToken` | gateway `--bridge-token`; needed for the deposit-request SSE stream (and used as the read token when no events token is set) | `SIGNET_GATEWAY_TOKEN` |
| `gateway.metricsUrl` | override for the unauthenticated `/metrics` URL | empty = `<baseUrl>/metrics` |
| `ops.paraNodes` | para nodes queried with `docker exec … chain33-cli` | `signet-para1..4` + their `chain33.paraN.toml` |
| `ops.maxEvents` | maximum ledger events loaded by the console | default 5000 |
| `sidecar.grpc` | sidecar gRPC (ParseInvoice / ListAssets / Sync) | `SIGNET_SIDECAR_GRPC_PORT` (28061) |
| `sidecar.testHttp` | sidecar test-sim HTTP (test-only; requests send `Authorization: Bearer <resolved token>`) | `SIGNET_SIDECAR_TEST_PORT` (28064) |
| `sidecar.authToken` | optional explicit sidecar bearer token; when empty the demo falls back to `RGB_SIDECAR_AUTH_TOKEN`, then `SIGNET_SIDECAR_AUTH_TOKEN` | `.env` / `runtime.env` (`SIGNET_SIDECAR_AUTH_TOKEN`) |
| `sidecar.dataDir` | host path of the sidecar `data` bind mount; used to wait for a new deposit script to be imported | `SIGNET_SIDECAR_DATA_DIR` |
| `assets.rgb20.contractId` | RGB contract id (`rgb:...`) | `SIGNET_RGB20_ASSET_ID` in `runtime.env`; leave empty to read it from the sidecar's `ListAssets` |
| `users[].privKey` | signet TEST chain33 private key | harness `GENESIS_KEY` / `USER_MAIN_KEY` (test-only) |
| `btc.network` | BTC network | `SIGNET_BTC_NETWORK` |
| `btc.rpcHost` | **host-side** BTC JSON-RPC (host + tunnel port) | `SIGNET_BTC_RPC_HOST_LOCAL` (e.g. `127.0.0.1:28443`), **not** the container-side `SIGNET_BTC_RPC_HOST` |
| `btc.rpcUser` / `btc.rpcPass` | BTC RPC credentials | `SIGNET_BTC_RPC_USER` / `SIGNET_BTC_RPC_PASS` |
| `btc.rpcCert` | BTC RPC TLS certificate | `SIGNET_BTC_RPC_CERT` |
| `btc.fundingWif` | faucet key used by "send test BTC deposit" and the faucet panel's BTC button | `SIGNET_FUNDING_WIF` |
| `btc.faucetUrl` | external BTC faucet link. On non-regtest networks (signet/testnet) `POST /api/btc/faucet` returns this link instead of sending from the local WIF; on regtest it is shown as an alternative link while direct send stays active | e.g. `https://bitcoinsignetfaucet.com/` |
| `simulatedPayment.enabled` | enable the test-only RGB payment helper | set `true` only on the signet harness |
| `simulatedPayment.paraContainer` | official node container | `signet-para1` |
| `simulatedPayment.signPsbtUrl` | in-container test sign-psbt endpoint | `http://127.0.0.1:17000/rgbx/v1/sign-psbt` |
| `expectedSeal.source` | `per-user-rgb-seal` (default) or `crosschain-pkScript` (legacy; requires the next flag) | see below |
| `expectedSeal.allowLegacyFallback` | allow the old shared TSS script **only** when the chain has no per-user RGB seal field; default `false` (fail closed) | set `true` only for an old chain, together with `source=crosschain-pkScript` |
| `localCompute.allowSidecarFallback` | let local-compute mode use the sidecar parser when no browser WASM parser is loaded | default `true` in the example |
| `evm.chainId` / `evm.chainName` / `evm.nativeSymbol` / `evm.nativePrecision` | EVM network metadata shown in the wallet panel and passed to `wallet_addEthereumChain`; `nativePrecision` is the chain33 native coin precision (default `8`, 100 BTY = `10000000000` minimum units) | chain Id of the chain33 EVM RPC (example uses `2999`; the signet harness may differ) |
| `evm.rpcUrl` | chain33 EVM JSON-RPC endpoint used for read-only `eth_call` / receipt proxy; also offered to the wallet when adding the network | deployer's EVM RPC URL (must be reachable from both the demo backend and the browser wallet). Regtest CI one-click env: `http://127.0.0.1:8545` |
| `evm.explorerUrl` | optional block explorer link passed to `wallet_addEthereumChain` | deployer |
| `evm.assets[]` | wrapped RGBX ERC20 wrappers: `symbol`, `name`, `sourceSymbol`, `address` | regtest CI `./docker-compose.sh env` deploys/prints the wrapper address; production deploys `RgbxToken` from the official template creation code (see `docs/rgbx-bridge/02-1-部署与配置.md`), then paste the deployed address |
| `evm.faucetEnabled` / `evm.faucetAmount` | test-only native BTY faucet in the EVM panel (`POST /api/evm/faucet`). Default `false`; `faucetAmount` is in native minimum units (default 100 BTY, capped at 1000 BTY) | enable only on test networks; never enable in production |
| `evm.faucetCooldownSeconds` | per-address faucet cooldown in seconds, default `60`, allowed `[0, 86400]`; `0`/`1` are convenient for local demo. Applies to the User tab BTC and BTY faucets, EVM BTY faucet and wrapped-asset faucet | local demo: `0` or `1`; production/testnet: `60` or higher |
| `evm.faucetKey` | optional backend-only private key used to send faucet coins; when empty `users[0].privKey` is used. It is never returned by `/api/config`. **For local harness set this to the separate funded `AUTH_KEY2` account (`1JRNjdEqp4LJ5fqycUBm9ayCKSeeskgMKR`), not `users[0]` (`14KEK…`)**: sending from the faucet key to its own address is rejected with HTTP 400 to avoid a cryptic self-transfer ExecErr | harness `AUTH_KEY2` or another funded test key, optional |
| `evm.assetFaucetEnabled` / `evm.assetFaucetSymbol` / `evm.assetFaucetAmount` | test-only wrapped RGBX faucet in the EVM panel (`POST /api/evm/asset-faucet`). Default `false`; symbol must match a configured `evm.assets[].symbol` (default `XBTC`); amount is in that asset's minimum units (default 1 XBTC = `100000000`, capped at 10 XBTC) | enable only on test networks; never enable in production |
| `evm.assetFaucetKey` | optional backend-only private key of the test sender that holds the asset (used for chain33 rgbx `Transfer`); when empty falls back to `evm.faucetKey` then `users[0].privKey`. Never returned by `/api/config` | test sender key with XBTC balance (e.g. demo user / harness test key), optional |

No harness change is required: the demo uses ports the stack already publishes. The sign-psbt
endpoint stays on the container loopback and is reached with `docker exec`; it is not exposed.

## Monitoring (optional)

The console links to the optional monitoring stack at the repository root (`monitoring/`). The
header link **监控看板（Grafana）** opens `monitoring.grafanaUrl` in a new tab, falling back to
`https://127.0.0.1:23000` when the key is empty. Read-only ops and finance views live in the
Grafana dashboards `rgbx-funds` and `rgbx-finance`. Alertmanager and Prometheus stay backend-only;
the demo proxies them for scripts.

| Key | Meaning | Endpoint it enables |
| --- | --- | --- |
| `monitoring.alertmanagerUrl` | Alertmanager base URL (e.g. `http://127.0.0.1:9093`) | `GET /api/monitoring/alerts` |
| `monitoring.prometheusUrl` | Prometheus base URL (e.g. `http://127.0.0.1:9090`) | `GET /api/monitoring/reconcile`, `GET /api/monitoring/targets` |
| `monitoring.grafanaUrl` | target of the header link; never embedded (empty = `https://127.0.0.1:23000`) | — |

`/api/monitoring/reconcile` reads `rgbx_reconcile_ok`, `sum(rgbx_reconcile_diff_count)` and the
last-run timestamp pushed by `rgbx-reconcile`; `/api/monitoring/targets` keeps only the
`component=gateway` and `component=reconcile` scrape targets. Every monitoring endpoint returns
HTTP 200 with `configured:false` when its URL is empty, and `available:false` with the real error
when the upstream is unreachable, so an absent monitoring stack never breaks the console. In the
reference stack Prometheus/Alertmanager are not published to the host; expose them (or point the
URLs at a reachable reverse proxy) before relying on them.

## Flows and the APIs they call

| Flow | Calls |
| --- | --- |
| BTC deposit | `Chain33.CreateTransaction(RegisterDepositScript)` → `SignRawTx` → `SendTransaction`; `Chain33.Query(GetDepositAddress)`; faucet payment via BTC RPC (`searchrawtransactions`, `gettxout`, `sendrawtransaction`); `Chain33.GetBalance` on `XBTC` |
| BTC withdraw | `Chain33.CreateTransaction(Withdraw)`; `Chain33.Query(GetWithdrawStatus)` |
| USDT/RGB deposit (API mode) | signed `POST /deposit/requests`, `GET /deposit/requests/{id}/status`; sidecar gRPC `ParseInvoice`; test-only: sidecar `/sim/user_pay`, `docker exec … sign-psbt`, BTC broadcast, `/sim/provide_consignment`, gateway `consignment.post` |
| USDT/RGB withdraw | `Chain33.Query(GetEffectiveBridgeConfig)` for the fixed fee; sidecar `/sim/user_invoice` for a test payout invoice; `Chain33.CreateTransaction(Withdraw)`; `GetWithdrawStatus` |
| Invoice verification | `Chain33.Query(GetCrossChainInfo)` → `pkScript` / `precision` / `assetKind`; sidecar `ListAssets` + `ParseInvoice` |
| User RGBX asset transfer | `POST /api/rgbx/transfer` `{user, symbol, to, amount}` → chain33 rgbx `Transfer` action (`CreateTransaction` → `SignRawTx` → `SendTransaction`, then waits briefly for commit and returns `txHash`/`execOk`) |
| EVM wallet transfer | injected wallet `eth_requestAccounts` / `wallet_switchEthereumChain` / `eth_sendTransaction`; backend `GET /api/evm/wrapper` (`decimals` / `totalSupply` / `balanceOf` via `eth_call`), `POST /api/evm/transfer-calldata` (`transfer(address,uint256)`), `GET /api/evm/receipt` (`eth_getTransactionReceipt`) |
| EVM BTY faucet | backend `GET /api/evm/native-balance` (chain33 native coin balance of a `0x` address) and `POST /api/evm/faucet` (sends bounded test BTY from `evm.faucetKey` / `users[0]`, waits briefly for commit, returns `txHash` and updated balance) |
| User BTY faucet | backend `POST /api/bty/faucet` (sends bounded test native BTY from `evm.faucetKey` / `users[0]` to a chain33 BTC-format or `0x` address; default 100 BTY, max 1000 BTY, per-address cooldown from `evm.faucetCooldownSeconds` (default 60s); returns `txHash` and balance) |
| EVM wrapped asset faucet | backend `POST /api/evm/asset-faucet` (sends bounded test `XBTC` via chain33 rgbx `Transfer` from `evm.assetFaucetKey` / `evm.faucetKey` / `users[0]`, waits briefly for commit, returns `txHash`, amount, wrapper balance) |

The backend exposes the following JSON endpoints to the browser (all proxied; no CORS):

```
GET  /api/config
GET  /api/status
GET  /api/balance?user=&symbol=
GET  /api/effective-config?symbol=
POST /api/btc/register
GET  /api/btc/deposit-address?user=
POST /api/btc/faucet
POST /api/bty/faucet
POST /api/btc/send-test-deposit
GET  /api/btc/received?address=
POST /api/withdraw
GET  /api/withdraw/status?txHash=
GET  /api/tx?hash=
POST /api/rgbx/transfer
POST /api/deposit/request
GET  /api/deposit/request?id=
GET  /api/deposit/status?id=
GET  /api/invoice/expected?symbol=&amount=&user=
POST /api/invoice/parse
GET  /api/sidecar/assets
POST /api/rgb/pay-test
POST /api/rgb/user-invoice
GET  /api/user/history?user=
GET  /api/evm/wrapper?asset=&address=
POST /api/evm/transfer-calldata
GET  /api/evm/receipt?hash=
GET  /api/evm/native-balance?address=
POST /api/evm/faucet
POST /api/evm/asset-faucet
```

## Test faucet panel (User tab)

The User tab has a full-width **领取测试币** card at the top with two pure test faucets (no
bridge, invoice or mint flow):

- **BTC (纯 BTC 链水龙头)**: address input (default: the selected demo user's registered BTC
  deposit address if available; any valid test-network BTC address can be entered) + sats,
  button **领取测试币**. `POST /api/btc/faucet` validates the address with
  `btcutil.DecodeAddress` against `btc.network` and bounds sats to `[1, 10,000,000]`.
  - **Local regtest**: sends directly from `btc.fundingWif` via `sendFromFaucet` (per-address
    cooldown from `evm.faucetCooldownSeconds`, default 60s), including auto-mining, and returns the `txid`.
  - **Signet / testnet (any non-regtest network)**: does **not** silently send from the local
    WIF; it returns `{external:true, faucetUrl:<btc.faucetUrl>, address, sats, network, txid:""}`
    and the UI shows/opens the external faucet link (`btc.faucetUrl`). If `btc.faucetUrl` is
    empty the response/UI reports that an external faucet link is required. On regtest a
    configured `btc.faucetUrl` is also shown as an alternative link while direct send stays
    active.
  - It never registers a deposit script, requests an invoice, or waits for XBTC minting.
- **BTY (chain33 原生币，gas/fuel)**: chain33 address input (default: the selected demo user's
  chain33 address; accepts BTC-format chain33 or `0x` eth-format addresses) + amount in BTY
  (default 100, max 1000), button **领取 BTY**. `POST /api/bty/faucet` takes `{address, amount}`
  (`amount` in native minimum units; omitted/zero defaults to 100 BTY), validates the chain33
  address, bounds `[1, 1000 BTY]`, applies the configurable `evm.faucetCooldownSeconds`
  (default 60s), and sends native coins from `evm.faucetKey` (or `users[0].privKey`) via chain33
  `CreateRawTransaction` / `SignRawTx` / `SendTransaction`. It returns `txHash` and updated coin
  balance, and is a pure gas/fuel shortcut (no bridge/mint). If the faucet sender address equals
  the recipient (e.g. `evm.faucetKey` omitted so `users[0]` sends to the default
  `14KEK…` address), the endpoint returns HTTP 400 with guidance to configure a separate funded
  `evm.faucetKey` such as local harness `AUTH_KEY2` (`1JRNjdEqp4LJ5fqycUBm9ayCKSeeskgMKR`).
- **Full cross-chain BTC deposit** stays in the **BTC 充值 / 提现** card below
  (`POST /api/btc/send-test-deposit`): register the deposit address, send BTC to the P2WSH
  address, and poll for XBTC minting.
- **USDT**: there is no USDT faucet button in this card. Use the real **USDT 充值 / 提现** card
  below: generate the invoice there and use its **模拟支付** button (`POST /api/rgb/pay-test`,
  only when `simulatedPayment.enabled` is true) or pay from a real wallet.
- EVM `0x` wallet faucets (BTY/XBTC) live only in the separate **EVM 钱包** tab.

**Regtest auto-mining**: when `btc.network` is `regtest` (there is no external miner), the
backend calls BTC RPC `generate` automatically:
- `POST /api/btc/faucet` (direct mode) and `POST /api/btc/send-test-deposit`: broadcast through
  the same `sendFromFaucet` helper, treat `-26` / already-in-mempool / already-known as success
  with the existing txid (retries are idempotent), then mine 2 blocks so the payment confirms
  and the mempool clears.
- `POST /api/rgb/pay-test`: after broadcasting the PSBT, mines 2 blocks immediately, then mines
  one block every ~3s while waiting for `provide_consignment` (bounded by the existing 20-minute
  context), and one extra block after settlement so header sync to chain33 can progress and the
  wallet/mint confirmation sees the anchor confirmed.
On `signet` / `mainnet` these mining calls are no-ops and BTC faucet/external behavior is as
described above.

## RGBX asset transfer card (User tab)

The User tab has a full-width **RGBX 资产转账** card below the BTC/USDT cards:

- Sent from the selected demo user's chain33 address (`user` = demo user id on the backend, signed
  with that user's configured test key).
- Asset select lists the configured mapped symbols (`XBTC`, `XRGB20_USDT`); the backend accepts
  either mapped or source symbol and sends the mapped symbol (e.g. `XBTC`) as required by rgbx
  `Exec_Transfer`.
- Recipient input accepts a chain33 BTC-format address (`1…`/`14…`) or a `0x` eth-format
  address (lowercased and stored in the corresponding rgbx account key space).
- Amount is in minimum units (`[1, rtypes.MaxAssetAmount]`); submit calls
  `POST /api/rgbx/transfer` and shows the `txHash` / execution status, then refreshes balances
  and user history. This is a chain33 account transfer only; wallet ERC20 transfers are in the
  **EVM 钱包** tab, and BTC/USDT bridging remains in the deposit/withdraw cards.

## EVM wallet / wrapped RGBX ERC20 tab

The **EVM 钱包** top-level tab hosts the **EVM 钱包 / 包装 ERC20（Wrapped RGBX）** card, separate
from the chain33 demo-user deposit/withdraw flows in the User tab. When `evm.rpcUrl`, a non-zero
`evm.chainId` and at least one `evm.assets[]` entry with a non-empty wrapper `address` are
configured, the tab enables the wallet flow; otherwise it shows an EVM-not-configured notice.
Wallet discovery starts on page load and the tab refreshes discovery/balances whenever it is
shown. It uses injected EIP-1193 wallets (MetaMask, OKX, etc.):

- **Wallet picker**: discovers installed injected wallets via EIP-6963 (`eip6963:requestProvider`
  / `eip6963:announceProvider`), falling back to legacy `window.ethereum` / `window.ethereum.providers`
  when discovery is absent. The card shows one button per wallet (MetaMask, OKX Wallet, etc.); the
  user explicitly selects which provider to connect, and the selected provider is kept for
  subsequent requests (`eth_chainId`, `eth_requestAccounts`, `wallet_switchEthereumChain`,
  `eth_sendTransaction`). `accountsChanged` / `chainChanged` are listened to on the active provider.
- **Connect wallet**: requests accounts from the selected provider, shows the `0x` account and
  current `chainId`.
- **Switch / add network**: calls `wallet_switchEthereumChain`, falling back to
  `wallet_addEthereumChain` with `evm.rpcUrl`, `evm.chainName` and `evm.nativeSymbol`.
- **Asset table**: lists the configured wrappers with `decimals`, `totalSupply` and the connected
  wallet's `balanceOf`, read by the backend through `eth_call` against `evm.rpcUrl`. Each row
  prominently shows the wrapper contract address and has a **复制地址** button; both `XBTC` and
  `XRGB20_USDT` rows appear when both are configured.
- **EVM test faucets (EVM tab only, test-only shortcuts)**: both faucet buttons live in the
  **EVM 测试水龙头** section of the EVM tab and send only to the connected `0x` wallet address
  (shown explicitly as the faucet target). They are direct test shortcuts, not the real
  cross-chain deposit flow. The User-tab faucet card takes an explicit address (defaulting to
  the selected demo user's) and is separate from the EVM `0x` wallet faucets.
- **Wrapped asset faucet**: when `evm.assetFaucetEnabled` is true, a **领取测试 XBTC** button
  appears in that faucet section. It calls `POST /api/evm/asset-faucet` for the connected
  `0x` address (bounded fixed amount, same configurable per-address cooldown) using a backend-only test sender
  key via chain33 rgbx `Transfer`; it shows the `txHash` and refreshes the asset table. The sender
  must hold the test asset (default `XBTC`); deposit XBTC to the demo user first if its balance is
  zero. This creates real XBTC balance on the 0x account, so ERC20 `transfer` can then be tested.
- **BTY balance / test faucet**: shows the connected wallet's native chain33 coin balance
  (`evm.nativeSymbol`, default BTY) via `GET /api/evm/native-balance`. When
  `evm.faucetEnabled` is true, a **领取测试 BTY** button appears and calls `POST /api/evm/faucet`
  for the connected `0x` address, showing the `txHash` and refreshing the balance. The native
  balance is the chain33 coin account for the eth-format address (`eth_getBalance` on ethrpc
  converts it to 18-decimal wei, which is what MetaMask displays); a fresh 0x account shows
  0 BTY until funded. Faucet is disabled by default (test-only), capped per request, uses the
  configurable `evm.faucetCooldownSeconds` (default 60s), and uses the backend-only
  `evm.faucetKey` or `users[0]`.
- **Transfer**: builds `transfer(address,uint256)` calldata in the backend and asks the wallet to
  sign and send `eth_sendTransaction` from the connected account. The result shows the `txHash`
  and polls the receipt until mined, then refreshes balances.
- Deposit and withdrawal are unchanged: this panel only moves existing wrapped balances between
  EVM `0x` accounts. P3 (EVM burn initiating BTC withdrawal) is not enabled. Without a wallet, or
  when the wallet is rejected / on the wrong chain, the panel reports a clear message instead of
  failing silently.

The backend exposes chain metadata and test-faucet settings (`chainId`, `chainName`, `rpcUrl`,
`nativeSymbol`, `nativePrecision`, `explorerUrl`, `faucetEnabled` / `faucetAmount` /
`faucetCooldownSeconds`, `assetFaucetEnabled` / `assetFaucetSymbol` / `assetFaucetAmount`), the
wrapper addresses and the minimal wrapper ABI in `/api/config`; no private keys are added to the
browser. The wrapper ABIs and bytecode are documented in `docs/rgbx-bridge/04-EVM资产映射.md`.
If the signet stack does not run an EVM RPC or deployed wrappers yet, keep the placeholder
addresses empty and deploy/register the wrappers (and publish the EVM JSON-RPC port) before
filling in the `evm` section. The **regtest CI one-click environment** (`./docker-compose.sh env`
in `plugin/dapp/rgbx/cmd/ci/`) already enables and publishes ethrpc on
`http://127.0.0.1:8545` (chainId `2998`), deploys/reuses the configured wrappers (default both
`XBTC` and `XRGB20_USDT`, after RGB20 env backfills XRGB20_USDT precision) without any BTC
deposit or user transfer, and prints both wrapper addresses in its hint. Local demo config
example (copy the two addresses from the `EVM wrapper: ...` hint lines):
```json
"evm": {
  "chainId": 2998,
  "rpcUrl": "http://127.0.0.1:8545",
  "nativeSymbol": "BTY",
  "nativePrecision": 8,
  "assets": [
    {"symbol": "XBTC", "name": "WrappedBTC", "sourceSymbol": "BTC", "address": "0x<XBTC wrapper from env hint>"},
    {"symbol": "XRGB20_USDT", "name": "WrappedRGB20USDT", "sourceSymbol": "RGB20_USDT", "address": "0x<XRGB20_USDT wrapper from env hint>"}
  ]
}
```

The EVM tab also has a **MetaMask/外部钱包配置** card showing the network metadata with copy
buttons: network name, chainId (`2998` for local regtest; production bityuan convention `2999`),
RPC URL (`http://127.0.0.1:8545`), native symbol `BTY`, chain33 native precision
(`evm.nativePrecision`, default `8`) and wallet `nativeCurrency.decimals` `18` (ethrpc
`eth_getBalance` returns 18-decimal wei). Wrapper contract addresses are shown canonically in
the EVM asset table below (one row per `XBTC` / `XRGB20_USDT`, with address, copy button,
`decimals()`, totalSupply and balance), not duplicated in the network card. Local
MetaMask/network and token values:

| Field | Local regtest value |
| --- | --- |
| Network name | `config.json` `evm.chainName` |
| chainId | `2998` |
| RPC URL | `http://127.0.0.1:8545` |
| Native currency symbol | `BTY` |
| Chain33 native precision | `8` |
| Wallet nativeCurrency decimals | `18` |
| XBTC wrapper (asset table) | `EVM wrapper: XBTC=0x...` (decimals `8`, copy button in asset table) |
| XRGB20_USDT wrapper (asset table) | `EVM wrapper: XRGB20_USDT=0x...` (decimals from `CrossChainInfo.precision`, copy button in asset table) |

## Role tabs

| Tab | Scope | Read-only vs submits |
| --- | --- | --- |
| **User** | The original chain33 demo-user flows: bind/register the BTC deposit address (shows both the BTC deposit script and the per-user RGB seal script from the same registration), BTC deposit + withdraw, USDT/RGB invoice deposit with mandatory per-user RGB seal verification, USDT/RGB withdraw, balances, on-chain mint/burn history, pending withdrawals and user-related ledger events. The **领取测试币** card offers pure BTC and BTY faucets; the **RGBX 资产转账** card transfers mapped XBTC/XRGB20_USDT between chain33 accounts. | Submits chain33 txs and the test-only payment helper. |
| **EVM 钱包** | Connect an injected wallet (EIP-6963 picker with MetaMask/OKX etc., legacy `window.ethereum` fallback), switch/add the EVM network, view wrapped RGBX ERC20 balances and totalSupply, use test-only BTY/XBTC faucets that target the connected `0x` wallet, and send wrapper `transfer`. Faucets are test shortcuts, not the real deposit flow. | Reads via backend EVM RPC; wallet transfers are signed by the injected wallet; test faucets submit test txs. |
| **Governance** | `BridgeConfigApply` form, `BridgeConfigApprove` form, and tx receipt check. The read-only effective-config view is in Grafana. | **Submits real transactions** (apply/approve). If autonomy is absent or the item is not approved, the tx executes as `ExecErr`; the console shows that, never a fake success. |
| **Developer / Integration** | Invoice parse/verify playground (sidecar parser + expected on-chain values; both modes), allowlisted API explorer for chain33/sidecar/gateway/BTC, gateway deposit-request SSE viewer, raw event ledger with type/contains/limit filters, TSS pubkey / pkScript and per-user P2WSH seal derivation. | Read-only except the playground's parsing (no transactions). |

Read-only ops and finance views (component health and heights, treasury, sweep, gateway metrics,
bridge snapshots, monitoring alerts/reconcile, withdrawal fee revenue, bridge costs and coverage)
live in the Grafana dashboards `rgbx-funds` and `rgbx-finance`. The backend endpoints below serve
those views.

Additional endpoints kept for the role tabs and Grafana:

```
# Ops (read-only backend, used by Grafana)
GET  /api/ops/overview              # chain33 + para heights, sidecar/gateway/BTC health, bridge summary
GET  /api/ops/metrics               # gateway /metrics (raw + parsed rgbx_/rgb_gateway_ series)
GET  /api/ops/bridge                # /bridge/metrics/latest snapshots, breaker, outbox
GET  /api/ops/events?type=&contains=&limit=   # recent ledger events (server-side cache, filters)
GET  /api/ops/sweep                 # sweep.completed totals + recent events
GET  /api/ops/treasury              # main pool/TSS BTC, seal dust, RGB balance, fee-reserve estimate

# Governance (apply/approve submit transactions)
GET  /api/gov/overview?asset=       # effective global + asset, raw records, pending heights, cross-chain info
GET  /api/gov/seal?symbol=&user=    # TSS pubkey/pkScript + derived per-user P2WSH address
POST /api/gov/apply                 # BridgeConfigApply (returns applyConfigId = tx hash)
POST /api/gov/approve               # BridgeConfigApprove (applyConfigId + autonomyItemId)

# Finance (read-only backend, used by Grafana)
GET  /api/finance/summary           # revenue, costs, coverage, treasury, ledger status

# Monitoring (optional; 200 + configured:false when off)
GET  /api/monitoring/alerts         # Alertmanager /api/v2/alerts, compact alert list
GET  /api/monitoring/reconcile      # Prometheus rgbx_reconcile_ok / diff_count / last run
GET  /api/monitoring/targets        # Prometheus targets filtered to gateway / reconcile

# Developer / Integration
POST /api/dev/query                 # allowlisted {target,name,params}; never a browser-supplied URL
GET  /api/dev/stream                # SSE proxy of /bridge/deposit/requests/stream (bridge token)
```

`gateway.eventsToken` / `gateway.bridgeToken` are backend-only. They are never returned by
`/api/config`; the browser only sees capability booleans. The event ledger and bridge snapshots
show `available:false` with the real error when no token is configured or the gateway is down.
Parallel-chain heights need `ops.paraNodes` and a reachable Docker daemon (`docker exec`);
otherwise they show `ok:false` with the command error.

## Invoice verification (mandatory)

The **发票校验（强制）** panel lives inside the **USDT 充值 / 提现** card in the User tab (it is
no longer a standalone card below). The UI refuses to display an invoice until all of these hold
in `app.js`:

1. **Recipient seal / beneficiary script** equals the user's **per-user RGB seal script**.
   `GetDepositAddress` returns `rgbPkScript` (34-byte P2WSH hex) and `rgbAddress` from the
   same registration as the BTC deposit script. The backend:
   - requires both fields (either missing => fail closed);
   - reads the on-chain TSS pubkey from `CrossChainInfo(BTC).pubkey` (and fails closed if the
     RGB20 record carries a different non-empty pubkey) and independently derives
     `DeriveRgbSealPkScript(userID, tssPub)` (and `DeriveRgbSealAddress` for the address);
   - requires the registered `rgbPkScript`/`rgbAddress` to equal the derived values.

   The old shared `CrossChainInfo.pkScript` is **not** used for RGB deposits by default. It is
   available only as a legacy fallback when the chain has no per-user field, and only with
   `expectedSeal.source = "crosschain-pkScript"` **and**
   `expectedSeal.allowLegacyFallback = true`. Without both, an old registration fails closed and
   the UI tells the user to re-register on the current chain.
2. **Contract / asset** equals the expected RGB contract id. The chain does not store the RGB
   contract id, so the demo uses `assets.rgb20.contractId` and cross-checks it with the sidecar's
   `ListAssets`; a mismatch is an error.
3. **Amount** equals the amount the user entered (`amount` for deposits, `amount − withdrawFee`
   for withdrawals).

On any mismatch the invoice box, QR and copy button are hidden and the UI shows a refusal. A
blinded-seal invoice has no witness script and is refused for deposits because the seal cannot
be bound to the TSS script.

### Two modes

- **API mode** obtains the invoice from the gateway's deposit-request API
  (`POST /deposit/requests` → poll `GET /deposit/requests/{id}/status`). The invoice is parsed by
  the local sidecar's read-only `ParseInvoice` gRPC, then verified in the browser.
- **Local-compute mode** accepts a pasted invoice and tries `window.RGBInvoiceParser.parse` in the
  browser. No browser/WASM parser is implemented in this repo. The npm packages checked are not
  local verifiers: `rgb-invoicing` is the Rust crate the sidecar links natively
  (`rgb-invoicing = 0.11.2-rc.2`, lib `rgbinvoice`, no WASM target); `rgb-sdk` is
  TypeScript/Node bindings that call an external RGB Node; `rgb-lib` is Node.js bindings, not a
  browser/WASM package. Building a browser parser requires a `wasm-bindgen` wrapper around
  `RgbInvoice::from_str` / `Pay2Vout::to_script` compiled to wasm32.
  `assets/rgb-invoice-parser.example.js` documents the exact return shape and what is missing.

  Until that exists, local-compute mode falls back to the local sidecar parser when
  `localCompute.allowSidecarFallback` is true, and the UI labels the parse source
  (`sidecar` vs `wasm-browser`) on every verification result. With the fallback disabled it
  refuses to display an unverified invoice. The sidecar is a separate process from the gateway,
  so this fallback closes the gateway/MITM hole, but it is not a fully independent client-side
  parser; the label makes that trust boundary visible.

### Withdrawal invoices

A withdrawal invoice pays the user, not the bridge TSS script, so the seal check is explicitly
marked not applicable. The contract and the payout amount are still checked; the payout must
equal `amount − withdrawFeeMinUnits`, read from `GetEffectiveBridgeConfig` before every
withdrawal.

## Simulated RGB payment (test-only)

`POST /api/rgb/pay-test` reproduces the harness sequence from `run.sh`:

1. sidecar `Sync` (best effort), then `POST /sim/user_pay` to build the PSBT + consignment;
2. `docker exec signet-para1 curl … 127.0.0.1:17000/rgbx/v1/sign-psbt` for the TSS signature;
3. broadcast the signed PSBT through the BTC RPC (`broadcastPSBT`);
4. `POST /sim/provide_consignment`, then `consignment.post` to the gateway.

Signet cannot mine, so the mint still waits for the external chain to confirm the BTC payment
and for the bridge to pass its depth gate. The UI polls the gateway status and the XRGB20_USDT
balance. The helper is disabled with `simulatedPayment.enabled = false`; a real RGB wallet can
pay the verified invoice instead.

## Known limits / gaps

- Browser-local invoice parsing is not implemented (see above); the sidecar fallback is labeled.
- The RGB contract id is not on chain; it comes from config or the sidecar and is cross-checked.
- Registrations without `rgbPkScript`/`rgbAddress` are refused (fail closed). Re-register on the
  current chain. The legacy shared-TSS fallback is
  disabled unless both `expectedSeal.source=crosschain-pkScript` and
  `expectedSeal.allowLegacyFallback=true` are set, and even then it is only used when the per-user
  fields are absent.
- The simulated payment path depends on the harness' test endpoints and `docker exec`; it is not
  a wallet and does not work outside the signet harness. It mirrors `run.sh`'s `vout = 1`
  assumption for `consignment.post`.
- Faucet payments rely on the BTC node's address index (`searchrawtransactions`), the same
  requirement as the harness' `_btc` helper.
- Minting is driven by external signet blocks (~10 minutes each), so a deposit can stay in
  "waiting" for a while; the UI keeps polling and never marks it failed on time alone.
- **Governance pending applies cannot be enumerated**: the chain has no query for pending
  `BridgeConfigApply` records. The console shows the receipt/exec result of applies submitted in
  this session; it does not list other pending applies. `BridgeConfigApprove` only succeeds if the
  autonomy item is approved; an absent/unapproved item is surfaced as `ExecErr` (receipt check),
  not a success message.
- **Finance is event-ledger based**: revenue/cost numbers cover at most `ops.maxEvents` ledger
  events and the gateway's retention (default 90 days). Withdrawal/anchor miner fees are derived
  from `withdraw.broadcast` BTC txs (inputs − outputs), capped at 50 txs, and require BTC
  `txindex`; unavailable derivations are labelled instead of guessed. These values feed the
  `rgbx-finance` Grafana dashboard.
- **Event ledger and ops endpoints need tokens/agents**: the Developer tab's event ledger and the
  bridge-snapshot endpoints need `gateway.eventsToken` or `gateway.bridgeToken`; para heights need
  `ops.paraNodes` and a reachable Docker daemon. Without them the UI shows the real error or the
  endpoint returns `available:false`.
- The demo has no authentication and holds test keys. Keep it on loopback.
