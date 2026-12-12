// Example contract for a future browser-side RGB invoice parser.
//
// This file is NOT loaded by index.html. Copy it to a <script> tag only after you have a real
// WASM build; the shipped stub below throws, which makes local-compute mode fail closed.
//
// What is missing:
//   - A wasm-bindgen wrapper around the Rust crate the sidecar already uses
//     (`rgb-invoicing = 0.11.2-rc.2`, lib `rgbinvoice`, plus `rgb-strict-encoding`/`armor`).
//     The wrapper must expose `RgbInvoice::from_str`, `Beneficiary::WitnessVout(Pay2Vout)`,
//     `Pay2Vout::to_script()`, `contract`, `assignment_state` and `amount`.
//   - Compilation to wasm32-unknown-unknown (or wasm32-wasi) and a small JS glue file.
//   - `rgb-invoicing` is not on npm (404). `rgb-sdk@1.3.0` is browser-compatible only with Node
//     polyfills and delegates `decodeRGBInvoice` to an external RGB Node in the same trust
//     domain; `rgb-lib@0.3.0-beta.7` ships Node.js bindings. Neither is a local verifier.
//
// Required return shape (snake_case or camelCase are both accepted by app.js):
//   {
//     contract_id: "rgb:...",                 // invoice.contract
//     schema_id: "rgb:sch:...",               // optional
//     amount: "100000",                       // assignment amount in asset min units (number or
//                                             // decimal string); "0" if unset
//     witness_script_hex: "0014...",          // Pay2Vout script bytes as hex
//     secret_seal: "",                        // set for blinded-seal invoices
//     transports: ["rpc://..."],
//     expiry: 0,
//     assignment_name: "assetOwner",
//     recipient_id: "signet:..."
//   }
//
// If the invoice uses a blinded seal, witness_script_hex must be empty. The UI refuses a
// deposit invoice it cannot bind to the expected TSS script (fail closed).

window.RGBInvoiceParser = {
  async parse(_invoice) {
    throw new Error(
      'no browser RGB invoice parser is installed: build and load an rgb-invoicing WASM wrapper, ' +
      'or let local-compute mode use the local sidecar fallback (config.localCompute.allowSidecarFallback)'
    );
  },
};
