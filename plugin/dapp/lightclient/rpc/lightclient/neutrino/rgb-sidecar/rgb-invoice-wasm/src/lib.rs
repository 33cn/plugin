//! Browser-loadable RGB invoice parser/builder.
//!
//! This crate is a thin, self-contained wrapper around `rgb-invoicing` 0.11.2-rc.2 (the same
//! library the RGB sidecar uses). It performs no chain/RPC or network access: it only decodes
//! and encodes the invoice string the caller already holds.
//!
//! Two wasm-bindgen exports are provided on `wasm32`:
//! - [`parse`] — decode an RGB invoice into a JSON object with the beneficiary script (hex),
//!   contract/schema ids, amount, transport endpoints and chain net.
//! - [`build`] — build an address-based (WitnessVout) invoice from a JSON object, mirroring
//!   `rgb-sidecar/src/invoice.rs::build_address_invoice`.
//!
//! The pure-Rust functions in this module are compiled (and unit-tested) on every target; the
//! wasm-bindgen shims are only compiled for `wasm32`.

use std::str::FromStr;

use rgbcore::{ChainNet, ContractId, SchemaId};
use rgbinvoice::bitcoin::{Network, ScriptBuf};
use rgbinvoice::{
    AddressPayload, Beneficiary, InvoiceState, Pay2Vout, RgbInvoice, RgbInvoiceBuilder, XChainNet,
};
use serde::Serialize;

/// Fields decoded from an RGB invoice. Property names are stable and snake_case; the demo's
/// `normalizeParsed` accepts them directly.
///
/// Both `beneficiary_script_hex` and the demo-compatible alias `witness_script_hex` carry the
/// same 34-byte WitnessVout pkScript (e.g. `0020…` for P2WSH); `transport_endpoints` and
/// `transports` are likewise the same list.
#[derive(Clone, Debug, Serialize)]
pub struct ParsedInvoice {
    /// `<chain-net>:<beneficiary>` identifier exactly as rendered in the invoice.
    pub recipient_id: String,
    /// 34-byte (P2WSH) or 22-byte (P2WPKH) pkScript for WitnessVout beneficiaries; empty for
    /// blinded seals.
    pub beneficiary_script_hex: String,
    /// Demo-compatible alias of `beneficiary_script_hex`.
    pub witness_script_hex: String,
    pub contract_id: String,
    pub schema_id: String,
    /// Amount in asset minimum units, rendered as a decimal string to avoid JS precision loss.
    pub amount: String,
    pub transport_endpoints: Vec<String>,
    /// Demo-compatible alias of `transport_endpoints`.
    pub transports: Vec<String>,
    /// RGB chain-net prefix: `bc` / `tb3` / `tb4` / `sb` / `bcrt` / `sbc` / `lq` / `tl`.
    pub chain_net: String,
    /// `witness-vout` or `blinded-seal`.
    pub beneficiary_type: String,
    /// True when the beneficiary cannot be turned into a pkScript locally (blinded seal).
    pub unsupported_beneficiary: bool,
    /// Concealed seal for blinded-seal invoices; empty for WitnessVout.
    pub secret_seal: String,
    /// UTC unix timestamp, or 0 when the invoice carries no expiry.
    pub expiry: i64,
    /// Assignment name the transfer must target (e.g. `assetOwner`).
    pub assignment_name: String,
}

/// Input for [`build_invoice`]. Both a typed struct and a JSON-object path are provided so the
/// Rust tests need no JS values.
#[derive(Clone, Debug)]
pub struct BuildRequest {
    /// `bitcoin` / `mainnet` / `bc`, `testnet` / `testnet3` / `tb3`, `testnet4` / `tb4`,
    /// `signet` / `sb`, `regtest` / `bcrt`. Defaults to `signet` when omitted.
    pub network: String,
    /// Beneficiary output script as hex (e.g. the 34-byte per-user RGB seal `0020…`).
    pub beneficiary_script_hex: String,
    /// Contract id (`rgb:…` or hex).
    pub contract_id: String,
    /// Schema id (`rgb:sch:…` or hex).
    pub schema_id: String,
    /// Amount in asset minimum units.
    pub amount: u64,
    /// Optional transport endpoint, e.g. `rpcs://gw.example.com/0.2/json-rpc`.
    pub transport_endpoint: Option<String>,
}

impl BuildRequest {
    /// Decode the JSON object accepted by the wasm `build` export.
    pub fn from_json(value: &serde_json::Value) -> Result<Self, String> {
        let obj = value
            .as_object()
            .ok_or_else(|| "build fields must be a JSON object".to_string())?;

        let network = match obj.get("network") {
            None | Some(serde_json::Value::Null) => "signet".to_string(),
            Some(serde_json::Value::String(s)) => s.clone(),
            Some(_) => return Err("network must be a string".to_string()),
        };
        let beneficiary_script_hex =
            string_field(obj, &["beneficiary_script_hex", "witness_script_hex"])?;
        let contract_id = string_field(obj, &["contract_id"])?;
        let schema_id = string_field(obj, &["schema_id"])?;
        let amount = uint_field(obj, "amount")?;
        let transport_endpoint = optional_string_field(obj, &["transport_endpoint", "transport"])?;

        Ok(Self {
            network,
            beneficiary_script_hex,
            contract_id,
            schema_id,
            amount,
            transport_endpoint,
        })
    }
}

fn string_field(
    obj: &serde_json::Map<String, serde_json::Value>,
    keys: &[&str],
) -> Result<String, String> {
    for key in keys {
        match obj.get(*key) {
            Some(serde_json::Value::String(s)) => return Ok(s.clone()),
            Some(serde_json::Value::Null) | None => continue,
            Some(_) => return Err(format!("{key} must be a string")),
        }
    }
    Err(format!("missing string field {}", keys.join("/")))
}

fn optional_string_field(
    obj: &serde_json::Map<String, serde_json::Value>,
    keys: &[&str],
) -> Result<Option<String>, String> {
    for key in keys {
        match obj.get(*key) {
            Some(serde_json::Value::String(s)) if s.is_empty() => return Ok(None),
            Some(serde_json::Value::String(s)) => return Ok(Some(s.clone())),
            Some(serde_json::Value::Null) | None => continue,
            Some(_) => return Err(format!("{key} must be a string")),
        }
    }
    Ok(None)
}

fn uint_field(obj: &serde_json::Map<String, serde_json::Value>, key: &str) -> Result<u64, String> {
    match obj.get(key) {
        Some(serde_json::Value::String(s)) => s
            .parse::<u64>()
            .map_err(|e| format!("{key} must be an unsigned integer string: {e}")),
        Some(serde_json::Value::Number(n)) => n
            .as_u64()
            .ok_or_else(|| format!("{key} must be an unsigned 64-bit integer")),
        Some(serde_json::Value::Null) | None => Err(format!("missing field {key}")),
        Some(_) => Err(format!("{key} must be a string or number")),
    }
}

/// Parse an RGB invoice into [`ParsedInvoice`].
pub fn parse_invoice(invoice: &str) -> Result<ParsedInvoice, String> {
    let invoice = RgbInvoice::from_str(invoice).map_err(|e| format!("parse invoice: {e}"))?;

    let chain_net = invoice.beneficiary.chain_network().prefix().to_string();
    let recipient_id = invoice.beneficiary.to_string();

    let (beneficiary_script_hex, secret_seal, beneficiary_type, unsupported_beneficiary) =
        match invoice.beneficiary.into_inner() {
            Beneficiary::WitnessVout(pay2vout, _) => (
                pay2vout.to_script().to_hex_string(),
                String::new(),
                "witness-vout".to_string(),
                false,
            ),
            Beneficiary::BlindedSeal(seal) => (
                String::new(),
                seal.to_string(),
                "blinded-seal".to_string(),
                true,
            ),
        };

    let amount = match invoice.assignment_state {
        Some(InvoiceState::Amount(amount)) => amount.value().to_string(),
        _ => "0".to_string(),
    };
    let transports: Vec<String> = invoice.transports.iter().map(ToString::to_string).collect();

    Ok(ParsedInvoice {
        beneficiary_script_hex: beneficiary_script_hex.clone(),
        witness_script_hex: beneficiary_script_hex,
        contract_id: invoice.contract.map(|c| c.to_string()).unwrap_or_default(),
        schema_id: invoice.schema.map(|s| s.to_string()).unwrap_or_default(),
        amount,
        transport_endpoints: transports.clone(),
        transports,
        chain_net,
        beneficiary_type,
        unsupported_beneficiary,
        secret_seal,
        expiry: invoice.expiry.unwrap_or(0),
        assignment_name: invoice
            .assignment_name
            .map(|n| n.to_string())
            .unwrap_or_default(),
        recipient_id,
    })
}

/// Build an address-based (WitnessVout) RGB invoice. Mirrors
/// `rgb-sidecar/src/invoice.rs::build_address_invoice`: assignment name `assetOwner`, optional
/// transport endpoint.
pub fn build_invoice(request: &BuildRequest) -> Result<String, String> {
    let network = parse_network(&request.network)?;
    let script = ScriptBuf::from_hex(&request.beneficiary_script_hex)
        .map_err(|e| format!("beneficiary_script_hex is not valid hex: {e}"))?;
    let contract_id = ContractId::from_str(&request.contract_id)
        .map_err(|e| format!("invalid contract id {:?}: {e}", request.contract_id))?;
    let schema_id = SchemaId::from_str(&request.schema_id)
        .map_err(|e| format!("invalid schema id {:?}: {e}", request.schema_id))?;

    let payload = AddressPayload::from_script(&script)
        .map_err(|e| format!("script to address payload: {e}"))?;
    let beneficiary = XChainNet::with(
        network_to_chainnet(network),
        Beneficiary::WitnessVout(Pay2Vout::new(payload), None),
    );
    let mut builder = RgbInvoiceBuilder::new(beneficiary)
        .set_contract(contract_id)
        .set_schema(schema_id)
        .set_amount_raw(request.amount)
        .set_assignment_name("assetOwner");
    if let Some(endpoint) = request
        .transport_endpoint
        .as_deref()
        .filter(|endpoint| !endpoint.is_empty())
    {
        builder = builder
            .add_transport(endpoint)
            .map_err(|(_builder, e)| format!("invalid transport endpoint {endpoint:?}: {e}"))?;
    }
    Ok(builder.finish().to_string())
}

fn parse_network(value: &str) -> Result<Network, String> {
    match value.to_ascii_lowercase().as_str() {
        "bitcoin" | "mainnet" | "bc" => Ok(Network::Bitcoin),
        "testnet" | "testnet3" | "tb3" => Ok(Network::Testnet),
        "testnet4" | "tb4" => Ok(Network::Testnet4),
        "signet" | "sb" => Ok(Network::Signet),
        "regtest" | "bcrt" => Ok(Network::Regtest),
        other => Err(format!("unsupported network {other:?}")),
    }
}

fn network_to_chainnet(network: Network) -> ChainNet {
    match network {
        Network::Bitcoin => ChainNet::BitcoinMainnet,
        Network::Testnet => ChainNet::BitcoinTestnet3,
        Network::Testnet4 => ChainNet::BitcoinTestnet4,
        Network::Signet => ChainNet::BitcoinSignet,
        Network::Regtest => ChainNet::BitcoinRegtest,
    }
}

#[cfg(target_arch = "wasm32")]
mod wasm {
    use wasm_bindgen::prelude::*;

    use super::{build_invoice, parse_invoice, BuildRequest};

    fn js_error(message: impl ToString) -> JsValue {
        JsValue::from_str(&message.to_string())
    }

    /// Parse an RGB invoice. Returns a JSON object; see `ParsedInvoice`.
    #[wasm_bindgen]
    pub fn parse(invoice: &str) -> Result<JsValue, JsValue> {
        let parsed = parse_invoice(invoice).map_err(js_error)?;
        serde_wasm_bindgen::to_value(&parsed).map_err(js_error)
    }

    /// Build an address-based RGB invoice from a JSON object; see `BuildRequest`.
    #[wasm_bindgen]
    pub fn build(fields: JsValue) -> Result<String, JsValue> {
        let value: serde_json::Value = serde_wasm_bindgen::from_value(fields).map_err(js_error)?;
        let request = BuildRequest::from_json(&value).map_err(js_error)?;
        build_invoice(&request).map_err(js_error)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    // Same parameters as the sidecar's `invoice.rs` tests.
    fn p2wsh_script() -> ScriptBuf {
        // OP_0 <32-byte program>: the 34-byte v0 P2WSH program (per-user RGB seal form).
        let mut bytes = vec![0x00u8, 0x20];
        bytes.extend([9u8; 32]);
        ScriptBuf::from_bytes(bytes)
    }

    fn build_request(endpoint: Option<&str>) -> BuildRequest {
        BuildRequest {
            network: "regtest".to_string(),
            beneficiary_script_hex: p2wsh_script().to_hex_string(),
            contract_id: ContractId::from([1u8; 32]).to_string(),
            schema_id: SchemaId::from([2u8; 32]).to_string(),
            amount: 42,
            transport_endpoint: endpoint.map(str::to_string),
        }
    }

    fn expected_script_hex() -> String {
        p2wsh_script().to_hex_string()
    }

    /// Verbatim mirror of `rgb-sidecar/src/invoice.rs::build_address_invoice`, so the parse test
    /// consumes an invoice built independently of this crate's `build_invoice`.
    fn sidecar_build_address_invoice(
        network: Network,
        script: &ScriptBuf,
        contract_id: ContractId,
        schema_id: SchemaId,
        amount: u64,
        transport_endpoint: Option<&str>,
    ) -> String {
        let payload = AddressPayload::from_script(script).expect("script to address payload");
        let beneficiary = XChainNet::with(
            network_to_chainnet(network),
            Beneficiary::WitnessVout(Pay2Vout::new(payload), None),
        );
        let mut builder = RgbInvoiceBuilder::new(beneficiary)
            .set_contract(contract_id)
            .set_schema(schema_id)
            .set_amount_raw(amount)
            .set_assignment_name("assetOwner");
        if let Some(endpoint) = transport_endpoint.filter(|endpoint| !endpoint.is_empty()) {
            builder = builder.add_transport(endpoint).expect("valid endpoint");
        }
        builder.finish().to_string()
    }

    #[test]
    fn parses_the_sidecar_builder_invoice() {
        let endpoint = "rpcs://gw.example.com/0.2/json-rpc";
        let invoice = sidecar_build_address_invoice(
            Network::Regtest,
            &p2wsh_script(),
            ContractId::from([1u8; 32]),
            SchemaId::from([2u8; 32]),
            42,
            Some(endpoint),
        );
        // Our builder mirrors the sidecar byte for byte.
        assert_eq!(
            invoice,
            build_invoice(&build_request(Some(endpoint))).expect("build")
        );
        let parsed = parse_invoice(&invoice).expect("parse");

        assert_eq!(parsed.beneficiary_script_hex, expected_script_hex());
        assert_eq!(parsed.witness_script_hex, expected_script_hex());
        assert_eq!(parsed.contract_id, ContractId::from([1u8; 32]).to_string());
        assert_eq!(parsed.schema_id, SchemaId::from([2u8; 32]).to_string());
        assert_eq!(parsed.amount, "42");
        assert_eq!(
            parsed.transport_endpoints,
            vec!["rpcs://gw.example.com/0.2/json-rpc".to_string()]
        );
        assert_eq!(parsed.transports, parsed.transport_endpoints);
        assert_eq!(parsed.chain_net, "bcrt");
        assert_eq!(parsed.beneficiary_type, "witness-vout");
        assert!(!parsed.unsupported_beneficiary);
        assert!(parsed.secret_seal.is_empty());
        assert!(parsed.recipient_id.starts_with("bcrt:"));
        assert_eq!(parsed.expiry, 0);
        assert_eq!(parsed.assignment_name, "assetOwner");
    }

    #[test]
    fn build_parse_build_round_trips() {
        let invoice = build_invoice(&build_request(Some("rpcs://gw.example.com/0.2/json-rpc")))
            .expect("build");
        let parsed = parse_invoice(&invoice).expect("parse");

        let rebuilt = build_invoice(&BuildRequest {
            network: parsed.chain_net.clone(),
            beneficiary_script_hex: parsed.beneficiary_script_hex.clone(),
            contract_id: parsed.contract_id.clone(),
            schema_id: parsed.schema_id.clone(),
            amount: parsed.amount.parse().expect("amount"),
            transport_endpoint: parsed.transport_endpoints.first().cloned(),
        })
        .expect("rebuild");
        assert_eq!(rebuilt, invoice);
    }

    #[test]
    fn no_endpoint_means_no_transports() {
        let parsed =
            parse_invoice(&build_invoice(&build_request(None)).expect("build")).expect("parse");
        assert!(parsed.transport_endpoints.is_empty());
        assert!(parsed.transports.is_empty());

        let empty = parse_invoice(
            &build_invoice(&build_request(Some(""))).expect("build with empty endpoint"),
        )
        .expect("parse");
        assert!(empty.transport_endpoints.is_empty());
    }

    #[test]
    fn invalid_input_is_an_error() {
        assert!(parse_invoice("not-an-invoice").is_err());
        assert!(parse_invoice("").is_err());
    }

    #[test]
    fn invalid_build_fields_are_errors() {
        // Invalid transport endpoint.
        let mut request = build_request(Some("not-a-transport"));
        assert!(build_invoice(&request).is_err());

        // Invalid contract id.
        request = build_request(None);
        request.contract_id = "not-a-contract".to_string();
        assert!(build_invoice(&request).is_err());

        // Invalid script hex.
        request = build_request(None);
        request.beneficiary_script_hex = "zz".to_string();
        assert!(build_invoice(&request).is_err());
    }

    #[test]
    fn blinded_seal_is_reported_as_unsupported() {
        let seal = rgbcore::SecretSeal::from([3u8; 32]);
        let beneficiary = XChainNet::with(ChainNet::BitcoinSignet, Beneficiary::BlindedSeal(seal));
        let invoice = RgbInvoiceBuilder::new(beneficiary)
            .set_contract(ContractId::from([1u8; 32]))
            .set_schema(SchemaId::from([2u8; 32]))
            .set_amount_raw(7u64)
            .set_assignment_name("assetOwner")
            .finish()
            .to_string();

        let parsed = parse_invoice(&invoice).expect("parse blinded");
        assert!(parsed.beneficiary_script_hex.is_empty());
        assert!(parsed.witness_script_hex.is_empty());
        assert_eq!(parsed.beneficiary_type, "blinded-seal");
        assert!(parsed.unsupported_beneficiary);
        assert!(!parsed.secret_seal.is_empty());
        assert_eq!(parsed.chain_net, "sb");
        assert_eq!(parsed.amount, "7");
    }

    #[test]
    fn build_request_json_accepts_string_amount_and_aliases() {
        let json = serde_json::json!({
            "network": "signet",
            "witness_script_hex": expected_script_hex(),
            "contract_id": ContractId::from([1u8; 32]).to_string(),
            "schema_id": SchemaId::from([2u8; 32]).to_string(),
            "amount": "42",
            "transport_endpoint": "rpcs://gw.example.com/0.2/json-rpc"
        });
        let request = BuildRequest::from_json(&json).expect("decode");
        let invoice = build_invoice(&request).expect("build");
        let parsed = parse_invoice(&invoice).expect("parse");
        assert_eq!(parsed.amount, "42");
        assert_eq!(parsed.chain_net, "sb");
    }
}
