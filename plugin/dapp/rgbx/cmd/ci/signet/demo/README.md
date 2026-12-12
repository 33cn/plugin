# RGB / BTC bridge signet console

A test-only, role-based console for the signet end-to-end environment at
`plugin/dapp/rgbx/cmd/ci/signet/`. It exercises the real APIs: chain33 transactions, the RGB
consignment gateway, the RGB sidecar, and the external BTC node. The UI has three tabs: **User**,
**Governance** (submits apply/approve), and **Developer / Integration**. Read-only ops and finance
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
  userhistory.go       on-chain operations + pending + user-related events
  seal_test.go         unit tests for the per-user RGB seal match / fail-closed logic
  server.go            HTTP handlers (see the API table below)
  index.html/app.js/styles.css   static single-page UI (three role tabs, no build step)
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
| `sidecar.testHttp` | sidecar test-sim HTTP (test-only) | `SIGNET_SIDECAR_TEST_PORT` (28064) |
| `sidecar.dataDir` | host path of the sidecar `data` bind mount; used to wait for a new deposit script to be imported | `SIGNET_SIDECAR_DATA_DIR` |
| `assets.rgb20.contractId` | RGB contract id (`rgb:...`) | `SIGNET_RGB20_ASSET_ID` in `runtime.env`; leave empty to read it from the sidecar's `ListAssets` |
| `users[].privKey` | signet TEST chain33 private key | harness `GENESIS_KEY` / `USER_MAIN_KEY` (test-only) |
| `btc.network` | BTC network | `SIGNET_BTC_NETWORK` |
| `btc.rpcHost` | **host-side** BTC JSON-RPC (host + tunnel port) | `SIGNET_BTC_RPC_HOST_LOCAL` (e.g. `127.0.0.1:28443`), **not** the container-side `SIGNET_BTC_RPC_HOST` |
| `btc.rpcUser` / `btc.rpcPass` | BTC RPC credentials | `SIGNET_BTC_RPC_USER` / `SIGNET_BTC_RPC_PASS` |
| `btc.rpcCert` | BTC RPC TLS certificate | `SIGNET_BTC_RPC_CERT` |
| `btc.fundingWif` | faucet key used by "send test BTC deposit" | `SIGNET_FUNDING_WIF` |
| `simulatedPayment.enabled` | enable the test-only RGB payment helper | set `true` only on the signet harness |
| `simulatedPayment.paraContainer` | official node container | `signet-para1` |
| `simulatedPayment.signPsbtUrl` | in-container test sign-psbt endpoint | `http://127.0.0.1:17000/rgbx/v1/sign-psbt` |
| `expectedSeal.source` | `per-user-rgb-seal` (default) or `crosschain-pkScript` (legacy; requires the next flag) | see below |
| `expectedSeal.allowLegacyFallback` | allow the old shared TSS script **only** when the chain has no per-user RGB seal field; default `false` (fail closed) | set `true` only for an old chain, together with `source=crosschain-pkScript` |
| `localCompute.allowSidecarFallback` | let local-compute mode use the sidecar parser when no browser WASM parser is loaded | default `true` in the example |

No harness change is required: the demo uses ports the stack already publishes. The sign-psbt
endpoint stays on the container loopback and is reached with `docker exec`; it is not exposed.

## Monitoring (optional)

The console links to the optional monitoring stack at the repository root (`monitoring/`). The
header link **监控看板（Grafana）** opens `monitoring.grafanaUrl` in a new tab, falling back to
`https://127.0.0.1:23000` when the key is empty. Read-only ops and finance views now live in the
Grafana dashboards `rgbx-funds` and `rgbx-finance`. Alertmanager and Prometheus stay backend-only;
the demo still proxies them for scripts, but the console no longer renders those panels.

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

The backend exposes the following JSON endpoints to the browser (all proxied; no CORS):

```
GET  /api/config
GET  /api/status
GET  /api/balance?user=&symbol=
GET  /api/effective-config?symbol=
POST /api/btc/register
GET  /api/btc/deposit-address?user=
POST /api/btc/send-test-deposit
GET  /api/btc/received?address=
POST /api/withdraw
GET  /api/withdraw/status?txHash=
GET  /api/tx?hash=
POST /api/deposit/request
GET  /api/deposit/request?id=
GET  /api/deposit/status?id=
GET  /api/invoice/expected?symbol=&amount=&user=
POST /api/invoice/parse
GET  /api/sidecar/assets
POST /api/rgb/pay-test
POST /api/rgb/user-invoice
GET  /api/user/history?user=
```

## Role tabs

| Tab | Scope | Read-only vs submits |
| --- | --- | --- |
| **User** | The original flows: bind/register the BTC deposit address (shows both the BTC deposit script and the per-user RGB seal script from the same registration), BTC deposit + withdraw, USDT/RGB invoice deposit with mandatory per-user RGB seal verification, USDT/RGB withdraw, balances, on-chain mint/burn history, pending withdrawals and user-related ledger events. | Submits chain33 txs and the test-only payment helper. |
| **Governance** | `BridgeConfigApply` form, `BridgeConfigApprove` form, and tx receipt check. The read-only effective-config view moved to Grafana. | **Submits real transactions** (apply/approve). If autonomy is absent or the item is not approved, the tx executes as `ExecErr`; the console shows that, never a fake success. |
| **Developer / Integration** | Invoice parse/verify playground (sidecar parser + expected on-chain values; both modes), allowlisted API explorer for chain33/sidecar/gateway/BTC, gateway deposit-request SSE viewer, raw event ledger with type/contains/limit filters, TSS pubkey / pkScript and per-user P2WSH seal derivation. | Read-only except the playground's parsing (no transactions). |

Read-only ops and finance views (component health and heights, treasury, sweep, gateway metrics,
bridge snapshots, monitoring alerts/reconcile, withdrawal fee revenue, bridge costs and coverage)
live in the Grafana dashboards `rgbx-funds` and `rgbx-finance`. The backend endpoints below are
kept for them; the console no longer renders those panels.

Additional endpoints kept for the role tabs and Grafana:

```
# Ops (read-only backend; no console tab, used by Grafana)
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

# Finance (read-only backend; no console tab, used by Grafana)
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

The UI refuses to display an invoice until all of these hold in `app.js`:

1. **Recipient seal / beneficiary script** equals the user's **per-user RGB seal script**. After
   #104 `GetDepositAddress` returns `rgbPkScript` (34-byte P2WSH hex) and `rgbAddress` from the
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
  browser. The candidates named in the task were checked against the npm registry:

  - `rgb-invoicing`: not published to npm (registry returns 404). It is the Rust crate the sidecar
    links natively (`rgb-invoicing = 0.11.2-rc.2`, lib `rgbinvoice`, plus
    `rgb-strict-encoding`/armor). There is no WASM target or wrapper in this repo.
  - `rgb-sdk@1.3.0`: TypeScript/Node bindings for an **external RGB Node**. It declares browser
    compatibility (with Node polyfills), but `decodeRGBInvoice` is an RGB Node HTTP call, and its
    README says it is "not designed for untrusted clients" and assumes the RGB Node is in the same
    trust domain. It is therefore not a local invoice verifier; using it would swap the gateway for
    another trusted service.
  - `rgb-lib@0.3.0-beta.7`: Node.js bindings, not a browser/WASM package.

  Building a browser parser therefore requires a `wasm-bindgen` wrapper around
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

## What was tested

The signet stack was **not running** while this console was built, so no flow was exercised
against a live chain, gateway, sidecar or BTC node. What was verified locally:

- `gofmt`, `go vet`, `go build`, `go test` and `node --check` on the demo package;
- a unit test (`seal_test.go`) checks that a registered per-user RGB seal matches
  `DeriveRgbSealPkScript`/`DeriveRgbSealAddress`, and that a missing/wrong script, wrong address
  or another user's registration fails closed;
- the server starts with a config, serves the three-tab `index.html` / `app.js` / `styles.css` /
  QR asset, and `/api/config` contains no keys or tokens;
- every new endpoint was called with chain33/gateway/sidecar/BTC down: ops, governance, finance,
  monitoring, user history, developer explorer and the SSE proxy return per-component errors or
  `available:false` instead of crashing or inventing numbers; para queries report the real
  `docker exec` error; the SSE endpoint emits a `stream-error` event.

Still to verify live: registration + dual script/address derivation (#104), the per-user RGB
seal match between `GetDepositAddress` and `DeriveRgbSealPkScript`, faucet BTC deposit and mint,
BTC withdraw settlement, gateway invoice issue and per-user seal verification, simulated RGB
payment and mint, RGB withdraw settlement, gateway metrics/ledger snapshots, para heights via
Docker, apply/approve against autonomy, and the derived finance numbers against real events.

## Known limits / gaps

- Browser-local invoice parsing is not implemented (see above); the sidecar fallback is labeled.
- The RGB contract id is not on chain; it comes from config or the sidecar and is cross-checked.
- Registrations created before #104 have no `rgbPkScript`/`rgbAddress`; the console refuses their
  RGB invoices (fail closed). Re-register on the current chain. The legacy shared-TSS fallback is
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
