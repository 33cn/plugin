//! Prints the fixture invoice used by `tests/node_smoke.js`.
//!
//! Run with: `cargo run --example print_sample_invoice > tests/fixtures/sample_invoice.txt`
//!
//! Parameters match the sidecar's `invoice.rs` tests (regtest, 34-byte P2WSH seal, amount 42,
//! one transport endpoint).

use rgb_invoice_wasm::{build_invoice, BuildRequest};
use rgbcore::{ContractId, SchemaId};

fn main() {
    let script_hex = format!("0020{}", "09".repeat(32));
    let invoice = build_invoice(&BuildRequest {
        network: "regtest".to_string(),
        beneficiary_script_hex: script_hex,
        contract_id: ContractId::from([1u8; 32]).to_string(),
        schema_id: SchemaId::from([2u8; 32]).to_string(),
        amount: 42,
        transport_endpoint: Some("rpcs://gw.example.com/0.2/json-rpc".to_string()),
    })
    .expect("build sample invoice");
    println!("{invoice}");
}
