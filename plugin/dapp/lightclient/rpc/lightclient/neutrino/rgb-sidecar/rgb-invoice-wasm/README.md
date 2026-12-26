# rgb-invoice-wasm

A small, self-contained WebAssembly package that parses and builds RGB invoices in the browser.
It wraps `rgb-invoicing = 0.11.2-rc.2` (the same library the RGB sidecar uses), so a front end can
verify an invoice locally — beneficiary seal script, contract/schema id, amount and transport
endpoint — instead of trusting the backend.

The crate performs no chain, RPC or network access. It is a standalone crate next to (not part
of) the `rgb-sidecar` binary.

## Exports

Both functions are exported through `wasm-bindgen` (generated global `wasm_bindgen` with
`--target no-modules`).

### `parse(invoice: string) -> object`

Decodes an RGB invoice and returns:

| key | meaning |
| --- | --- |
| `recipient_id` | `<chain-net>:<beneficiary>` identifier as rendered in the invoice |
| `beneficiary_script_hex` | pkScript for `WitnessVout` (e.g. the 34-byte P2WSH `0020…`); empty for blinded seals |
| `witness_script_hex` | alias of `beneficiary_script_hex` (the demo's parser contract) |
| `contract_id` | `rgb:…` |
| `schema_id` | `rgb:sch:…` |
| `amount` | amount in asset minimum units, as a decimal string (avoids JS precision loss) |
| `transport_endpoints` | list of transport endpoints |
| `transports` | alias of `transport_endpoints` |
| `chain_net` | `bc` / `tb3` / `tb4` / `sb` / `bcrt` / `sbc` / `lq` / `tl` |
| `beneficiary_type` | `witness-vout` or `blinded-seal` |
| `unsupported_beneficiary` | `true` when no pkScript can be derived locally (blinded seal) |
| `secret_seal` | concealed seal for blinded-seal invoices; empty otherwise |
| `expiry` | UTC unix timestamp, or `0` |
| `assignment_name` | e.g. `assetOwner` |

Invalid input rejects the returned promise with an error.

### `build(fields: object) -> string`

Builds an address-based (`WitnessVout`) invoice, mirroring
`rgb-sidecar/src/invoice.rs::build_address_invoice` (assignment name `assetOwner`).

| field | meaning |
| --- | --- |
| `network` | `bitcoin`/`mainnet`/`bc`, `testnet`/`testnet3`/`tb3`, `testnet4`/`tb4`, `signet`/`sb`, `regtest`/`bcrt`; defaults to `signet` |
| `beneficiary_script_hex` (or `witness_script_hex`) | beneficiary output script hex, e.g. the 34-byte per-user RGB seal |
| `contract_id` | `rgb:…` or hex |
| `schema_id` | `rgb:sch:…` or hex |
| `amount` | unsigned integer or decimal string, in asset minimum units |
| `transport_endpoint` (or `transport`) | optional endpoint, e.g. `rpcs://gw.example.com/0.2/json-rpc` |

## Build

Prerequisites:

```sh
rustup target add wasm32-unknown-unknown
cargo install wasm-bindgen-cli --version 0.2.127   # must match the wasm-bindgen crate pin
```

`secp256k1-sys` compiles C, so the build also needs a C compiler that can target wasm32.
Apple clang does **not** include the WebAssembly backend. Use LLVM or Zig, for example:

```sh
# Homebrew LLVM
make wasm CC_wasm32_unknown_unknown=/opt/homebrew/opt/llvm/bin/clang \
          AR_wasm32_unknown_unknown=/opt/homebrew/opt/llvm/bin/llvm-ar
```

Then generate the JS glue and copy everything into the signet demo:

```sh
make copy       # writes dist/, then demo/assets/rgb-invoice-parser.{wasm,glue.js}
```

`make wasm` produces `dist/rgb_invoice_wasm.js` and `dist/rgb_invoice_wasm_bg.wasm`
(`--target no-modules`). Built binaries are ignored by git (`dist/`, `target/`, and the demo's
copied files).

## Demo wiring

`demo/assets/rgb-invoice-parser.loader.js` (always served) probes for
`demo/assets/rgb-invoice-parser.glue.js`. If `make copy` has been run, it loads the glue, calls
`wasm_bindgen({ module_or_path: '/assets/rgb-invoice-parser.wasm' })`, and publishes
`window.RGBInvoiceParser`. If the built files are absent, it does nothing and the demo keeps the
sidecar fallback controlled by `config.localCompute.allowSidecarFallback`.

The demo embeds its assets with `//go:embed ... assets`, so rebuild/restart the demo after
copying the wasm files.

## Tests

```sh
cargo test          # native tests (parse/build/round-trip/invalid input/blinded seal)
make node-smoke     # builds the wasm, then parses tests/fixtures/sample_invoice.txt via the glue
```

`examples/print_sample_invoice.rs` regenerates the fixture:

```sh
cargo run --example print_sample_invoice > tests/fixtures/sample_invoice.txt
```
