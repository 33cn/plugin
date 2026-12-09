# RGB / BTC bridge signet demo

A test-only click-through UI for the signet end-to-end environment at
`plugin/dapp/rgbx/cmd/ci/signet/`. It exercises the real APIs: chain33 transactions, the RGB
consignment gateway, the RGB sidecar, and the external BTC node.

**This is not production software.** The backend holds signet test private keys and the faucet
WIF in a local `config.json`; they are never sent to the browser. Bind the demo to loopback and
never put real keys or production endpoints in it.

The demo does **not** start, stop or reset the harness. Start the signet stack first with
`./run.sh all` (or `./run.sh up` plus the phases you need), then run the demo against it.

## Layout

```
demo/
  main.go              embed static files, start the HTTP server
  config.go            backend config + safe browser config
  chain33.go           JSON-RPC: CreateTransaction / SignRawTx / SendTransaction / Query / GetBalance
  gateway.go           deposit requests, status view, consignment.post
  sidecar.go           gRPC ParseInvoice / ListAssets / Sync + test-sim HTTP endpoints
  invoice.go           expected seal / contract / amount lookup, invoice parsing
  btc.go               signet BTC node: faucet send, PSBT broadcast, received total
  server.go            HTTP handlers (see the API table below)
  index.html/app.js/styles.css   static single-page UI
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
| `expectedSeal.source` | `crosschain-pkScript` (default) or `per-user` (reserved) | see below |
| `localCompute.allowSidecarFallback` | let local-compute mode use the sidecar parser when no browser WASM parser is loaded | default `true` in the example |

No harness change is required: the demo uses ports the stack already publishes. The sign-psbt
endpoint stays on the container loopback and is reached with `docker exec`; it is not exposed.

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
```

## Invoice verification (mandatory)

The UI refuses to display an invoice until all of these hold in `app.js`:

1. **Recipient seal / beneficiary script** equals the expected script. Today the expected script
   is `CrossChainInfo.pkScript` — the TSS script the bridge publishes. The backend models this as
   an `expectedSeal` interface (`invoice.go`); `expectedSeal.source = "per-user"` is the reserved
   switch point for a future per-user seal, and currently fails closed.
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

The signet stack was **not running** while this demo was built, so no flow was exercised against
a live chain, gateway, sidecar or BTC node. What was verified locally:

- `gofmt`, `go vet` and `go build` on the demo package;
- the server starts with a config, serves `index.html` / `app.js` / `styles.css` / the QR asset;
- `/api/config`, `/api/status` and the error paths behave correctly when chain33, the gateway,
  the sidecar and BTC RPC are unreachable (clear per-component errors, no crash).

Still to verify live: registration + deposit address derivation, faucet BTC deposit and mint,
BTC withdraw settlement, gateway invoice issue and verification, simulated RGB payment and mint,
and RGB withdraw settlement.

## Known limits / gaps

- Browser-local invoice parsing is not implemented (see above); the sidecar fallback is labeled.
- The RGB contract id is not on chain; it comes from config or the sidecar and is cross-checked.
- The simulated payment path depends on the harness' test endpoints and `docker exec`; it is not
  a wallet and does not work outside the signet harness. It mirrors `run.sh`'s `vout = 1`
  assumption for `consignment.post`.
- Faucet payments rely on the BTC node's address index (`searchrawtransactions`), the same
  requirement as the harness' `_btc` helper.
- Minting is driven by external signet blocks (~10 minutes each), so a deposit can stay in
  "waiting" for a while; the UI keeps polling and never marks it failed on time alone.
- The demo has no authentication. Keep it on loopback.
