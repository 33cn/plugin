//! Tests for the configuration-driven EVM claim resolver.
//!
//! Every test runs against local TCP servers that speak just enough JSON-RPC for this resolver
//! (`eth_chainId`, `eth_blockNumber`, `eth_getBlockByNumber`, `eth_getLogs`, `eth_call`). No real
//! network is involved, so the trust model (agreement across endpoints, timeouts) can be exercised
//! deterministically.

use std::collections::HashMap;
use std::io::{BufRead, BufReader, Read, Write};
use std::net::{TcpListener, TcpStream};
use std::str::FromStr;
use std::sync::Arc;
use std::time::Duration;

use bitcoin::hashes::Hash;
use rgb_sidecar::evm_claim::{EvmClaimConfig, EvmClaimResolver, WitnessVerification};
use rgbcore::validation::Claim;
use rgbcore::{OpId, Txid};
use rgbstd::containers::{ClaimResolverError, ResolveClaim};
use rgbstd::stl::{BridgeLocation, EvmAddress, EvmContract};
use serde_json::{json, Value};

const CHAIN_ID: u64 = 42161;
const CONTRACT: &str = "0x00000000000000000000000000000000000000aa";
const EVENT_TOPIC: &str = "0x00000000000000000000000000000000000000000000000000000000000000bb";
const RECORD_BLOCK: u64 = 100;
const LATEST_BLOCK: u64 = 110;
const CONFIRMATIONS: u64 = 3;
const BEFORE_BLOCK: u64 = 1_000;
const AMOUNT: u64 = 250_000_000;
const BLOCK_HASH: [u8; 32] = [0xab; 32];

// =====================================================================
// Mock JSON-RPC node
// =====================================================================

#[derive(Clone)]
struct MockNode {
    chain_id: u64,
    latest: u64,
    blocks: HashMap<u64, [u8; 32]>,
    logs: Vec<Value>,
    call_result: Vec<u8>,
    delay: Duration,
}

fn standard_blocks(hash: [u8; 32]) -> HashMap<u64, [u8; 32]> {
    (0..=LATEST_BLOCK).map(|number| (number, hash)).collect()
}

fn node_with_logs(logs: Vec<Value>) -> MockNode {
    MockNode {
        chain_id: CHAIN_ID,
        latest: LATEST_BLOCK,
        blocks: standard_blocks(BLOCK_HASH),
        logs,
        call_result: Vec::new(),
        delay: Duration::ZERO,
    }
}

fn node_with_call_result(call_result: Vec<u8>) -> MockNode {
    MockNode {
        chain_id: CHAIN_ID,
        latest: LATEST_BLOCK,
        blocks: standard_blocks(BLOCK_HASH),
        logs: Vec::new(),
        call_result,
        delay: Duration::ZERO,
    }
}

fn start_node(node: MockNode) -> String {
    let listener = TcpListener::bind("127.0.0.1:0").expect("bind mock EVM RPC");
    let address = listener.local_addr().expect("local addr").to_string();
    let node = Arc::new(node);
    std::thread::spawn(move || {
        for stream in listener.incoming() {
            let Ok(stream) = stream else { continue };
            let node = node.clone();
            std::thread::spawn(move || handle_conn(stream, node));
        }
    });
    format!("http://{address}")
}

fn handle_conn(mut stream: TcpStream, node: Arc<MockNode>) {
    let mut reader = BufReader::new(stream.try_clone().expect("clone stream"));
    let mut request_line = String::new();
    if reader.read_line(&mut request_line).unwrap_or(0) == 0 {
        return;
    }
    let mut len = 0usize;
    loop {
        let mut header = String::new();
        if reader.read_line(&mut header).unwrap_or(0) == 0 {
            return;
        }
        let header = header.trim().to_ascii_lowercase();
        if header.is_empty() {
            break;
        }
        if let Some(value) = header.strip_prefix("content-length:") {
            len = value.trim().parse().unwrap_or(0);
        }
    }
    let mut body = vec![0u8; len];
    if len > 0 && reader.read_exact(&mut body).is_err() {
        return;
    }
    let Ok(request) = serde_json::from_slice::<Value>(&body) else {
        return;
    };

    if !node.delay.is_zero() {
        std::thread::sleep(node.delay);
    }

    let method = request.get("method").and_then(Value::as_str).unwrap_or("");
    let params = request.get("params").cloned().unwrap_or_else(|| json!([]));
    let id = request.get("id").cloned().unwrap_or_else(|| json!(1));

    let (result, error): (Value, Value) = match method {
        "eth_chainId" => (json!(quantity(node.chain_id)), Value::Null),
        "eth_blockNumber" => (json!(quantity(node.latest)), Value::Null),
        "eth_getBlockByNumber" => {
            let number = params
                .get(0)
                .and_then(Value::as_str)
                .map(parse_quantity)
                .unwrap_or(0);
            let result = match node.blocks.get(&number) {
                Some(hash) => json!({"number": quantity(number), "hash": data_hex(hash)}),
                None => Value::Null,
            };
            (result, Value::Null)
        }
        "eth_getLogs" => (Value::Array(node.logs.clone()), Value::Null),
        "eth_call" => (json!(data_hex(&node.call_result)), Value::Null),
        other => (
            Value::Null,
            json!({"code": -32601, "message": format!("unexpected method {other}")}),
        ),
    };

    let response = json!({
        "jsonrpc": "2.0",
        "id": id,
        "result": result,
        "error": error,
    });
    let text = response.to_string();
    let header = format!(
        "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
        text.len()
    );
    let _ = stream.write_all(header.as_bytes());
    let _ = stream.write_all(text.as_bytes());
    let _ = stream.flush();
}

fn quantity(value: u64) -> String {
    format!("0x{value:x}")
}

fn parse_quantity(value: &str) -> u64 {
    let digits = value.strip_prefix("0x").unwrap_or(value);
    u64::from_str_radix(digits, 16).unwrap_or(0)
}

fn data_hex(bytes: &[u8]) -> String {
    format!("0x{}", to_hex(bytes))
}

fn to_hex(bytes: &[u8]) -> String {
    let mut out = String::with_capacity(bytes.len() * 2);
    for byte in bytes {
        out.push_str(&format!("{byte:02x}"));
    }
    out
}

// =====================================================================
// Fixtures and config builders
// =====================================================================

fn claim_opid() -> [u8; 32] {
    std::array::from_fn(|index| index as u8 + 1)
}

fn claim_witness() -> [u8; 32] {
    std::array::from_fn(|index| (index as u8).wrapping_mul(3).wrapping_add(7))
}

fn u256_word(value: u64) -> [u8; 32] {
    let mut word = [0u8; 32];
    word[24..].copy_from_slice(&value.to_be_bytes());
    word
}

/// A lock event whose data stores the witness transaction reversed (as configured by
/// `byteOrder: "display"` in `logs_config`).
fn lock_log(
    opid: [u8; 32],
    amount: u64,
    witness_internal: [u8; 32],
    block_number: u64,
    block_hash: [u8; 32],
) -> Value {
    let mut data = Vec::new();
    data.extend_from_slice(&u256_word(amount));
    let mut stored_witness = witness_internal;
    stored_witness.reverse();
    data.extend_from_slice(&stored_witness);
    json!({
        "address": CONTRACT,
        "topics": [EVENT_TOPIC, data_hex(&opid)],
        "data": data_hex(&data),
        "blockNumber": quantity(block_number),
        "blockHash": data_hex(&block_hash),
    })
}

fn call_result(amount: u64, block_number: u64, witness: [u8; 32]) -> Vec<u8> {
    let mut output = Vec::new();
    output.extend_from_slice(&u256_word(amount));
    output.extend_from_slice(&u256_word(block_number));
    output.extend_from_slice(&witness);
    output
}

fn rpc_list(urls: &[String]) -> String {
    serde_json::to_string(urls).expect("serialize urls")
}

fn logs_config(urls: &[String], with_witness: bool, timeout_ms: u64) -> String {
    let witness = if with_witness {
        r#",
            "witnessId": {"source": "data", "offset": 32, "byteOrder": "display"}"#
    } else {
        ""
    };
    format!(
        r#"{{
          "chainId": {CHAIN_ID},
          "contractAddress": "{CONTRACT}",
          "rpcUrls": {},
          "confirmations": {CONFIRMATIONS},
          "timeoutMs": {timeout_ms},
          "query": {{
            "mode": "logs",
            "eventTopic": "{EVENT_TOPIC}",
            "fromBlock": 0,
            "opid": {{"source": "topic", "index": 1, "byteOrder": "internal"}},
            "amount": {{"source": "data", "offset": 0, "type": "uint256"}}{witness}
          }}
        }}"#,
        rpc_list(urls)
    )
}

fn call_config(urls: &[String], timeout_ms: u64) -> String {
    format!(
        r#"{{
          "chainId": {CHAIN_ID},
          "contractAddress": "{CONTRACT}",
          "rpcUrls": {},
          "confirmations": {CONFIRMATIONS},
          "timeoutMs": {timeout_ms},
          "query": {{
            "mode": "call",
            "selector": "0x11223344",
            "opidByteOrder": "internal",
            "amount": {{"source": "data", "offset": 0, "type": "uint256"}},
            "blockNumber": {{"source": "data", "offset": 32, "type": "uint256"}},
            "witnessId": {{"source": "data", "offset": 64, "byteOrder": "internal"}}
          }}
        }}"#,
        rpc_list(urls)
    )
}

fn resolver_from(raw: &str) -> EvmClaimResolver {
    let config = EvmClaimConfig::from_json_str(raw).expect("config parses");
    EvmClaimResolver::from_config(config).expect("resolver builds")
}

fn claim(opid: [u8; 32], amount: u64, before_block: u64, witness: [u8; 32]) -> Claim {
    Claim::Lock {
        opid: OpId::from(opid),
        witness_id: Txid::from_byte_array(witness),
        amount,
        before_block,
    }
}

fn matching_claim() -> Claim {
    claim(claim_opid(), AMOUNT, BEFORE_BLOCK, claim_witness())
}

fn location(chain_id: u64) -> BridgeLocation {
    BridgeLocation::Evm(EvmContract {
        chain_id,
        address: EvmAddress::from_str(CONTRACT).expect("valid contract address"),
    })
}

// =====================================================================
// Happy path
// =====================================================================

#[test]
fn logs_mode_confirms_a_matching_lock() {
    let log = lock_log(
        claim_opid(),
        AMOUNT,
        claim_witness(),
        RECORD_BLOCK,
        BLOCK_HASH,
    );
    let first = start_node(node_with_logs(vec![log.clone()]));
    let second = start_node(node_with_logs(vec![log]));
    let resolver = resolver_from(&logs_config(&[first, second], true, 500));

    let evaluation = resolver
        .evaluate_claim(&location(CHAIN_ID), &matching_claim())
        .expect("evaluation succeeds");
    assert!(evaluation.confirmed, "reason: {}", evaluation.reason);
    assert_eq!(evaluation.witness, WitnessVerification::Matched);
    assert!(resolver
        .is_confirmed(&location(CHAIN_ID), &matching_claim())
        .expect("is_confirmed succeeds"));
}

#[test]
fn call_mode_confirms_a_matching_record() {
    let first = start_node(node_with_call_result(call_result(
        AMOUNT,
        RECORD_BLOCK,
        claim_witness(),
    )));
    let second = start_node(node_with_call_result(call_result(
        AMOUNT,
        RECORD_BLOCK,
        claim_witness(),
    )));
    let resolver = resolver_from(&call_config(&[first, second], 500));

    let evaluation = resolver
        .evaluate_claim(&location(CHAIN_ID), &matching_claim())
        .expect("evaluation succeeds");
    assert!(evaluation.confirmed, "reason: {}", evaluation.reason);
    assert_eq!(evaluation.witness, WitnessVerification::Matched);
}

// =====================================================================
// Field checks: every mismatch makes the claim unconfirmed
// =====================================================================

#[test]
fn an_amount_mismatch_is_not_confirmed() {
    let log = lock_log(
        claim_opid(),
        AMOUNT + 1,
        claim_witness(),
        RECORD_BLOCK,
        BLOCK_HASH,
    );
    let first = start_node(node_with_logs(vec![log.clone()]));
    let second = start_node(node_with_logs(vec![log]));
    let resolver = resolver_from(&logs_config(&[first, second], true, 500));

    let evaluation = resolver
        .evaluate_claim(&location(CHAIN_ID), &matching_claim())
        .expect("evaluation completes");
    assert!(!evaluation.confirmed);
    assert!(
        evaluation.reason.contains("amount mismatch"),
        "reason: {}",
        evaluation.reason
    );
    assert_eq!(evaluation.witness, WitnessVerification::Matched);
}

#[test]
fn a_lock_not_recorded_before_before_block_is_not_confirmed() {
    let log = lock_log(
        claim_opid(),
        AMOUNT,
        claim_witness(),
        RECORD_BLOCK,
        BLOCK_HASH,
    );
    let first = start_node(node_with_logs(vec![log.clone()]));
    let second = start_node(node_with_logs(vec![log]));
    let resolver = resolver_from(&logs_config(&[first, second], true, 500));

    // The lock was recorded in block 100; a `beforeBlock` of 100 is exclusive, so it must fail.
    let claim = claim(claim_opid(), AMOUNT, RECORD_BLOCK, claim_witness());
    let evaluation = resolver
        .evaluate_claim(&location(CHAIN_ID), &claim)
        .expect("evaluation completes");
    assert!(!evaluation.confirmed);
    assert!(
        evaluation.reason.contains("not before beforeBlock"),
        "reason: {}",
        evaluation.reason
    );
}

#[test]
fn an_opid_mismatch_is_not_confirmed() {
    let mut other_opid = claim_opid();
    other_opid[0] ^= 0xff;
    let log = lock_log(
        other_opid,
        AMOUNT,
        claim_witness(),
        RECORD_BLOCK,
        BLOCK_HASH,
    );
    let first = start_node(node_with_logs(vec![log.clone()]));
    let second = start_node(node_with_logs(vec![log]));
    let resolver = resolver_from(&logs_config(&[first, second], true, 500));

    let evaluation = resolver
        .evaluate_claim(&location(CHAIN_ID), &matching_claim())
        .expect("evaluation completes");
    assert!(!evaluation.confirmed);
    assert!(
        evaluation.reason.contains("no lock record"),
        "reason: {}",
        evaluation.reason
    );
}

#[test]
fn a_witness_mismatch_is_not_confirmed() {
    let mut other_witness = claim_witness();
    other_witness[0] ^= 0xff;
    let log = lock_log(
        claim_opid(),
        AMOUNT,
        other_witness,
        RECORD_BLOCK,
        BLOCK_HASH,
    );
    let first = start_node(node_with_logs(vec![log.clone()]));
    let second = start_node(node_with_logs(vec![log]));
    let resolver = resolver_from(&logs_config(&[first, second], true, 500));

    let evaluation = resolver
        .evaluate_claim(&location(CHAIN_ID), &matching_claim())
        .expect("evaluation completes");
    assert!(!evaluation.confirmed);
    assert_eq!(evaluation.witness, WitnessVerification::Mismatched);
    assert!(
        evaluation.reason.contains("witness transaction mismatch"),
        "reason: {}",
        evaluation.reason
    );
}

#[test]
fn config_without_witness_id_is_rejected() {
    let config = EvmClaimConfig::from_json_str(&logs_config(
        &["http://a".into(), "http://b".into()],
        false,
        500,
    ))
    .expect("structurally valid");
    let error = EvmClaimResolver::from_config(config)
        .err()
        .expect("a resolver without witnessId must fail closed");
    assert!(
        format!("{error:#}").contains("witnessId"),
        "error: {error:#}"
    );
}

#[test]
fn config_requires_positive_confirmations() {
    let raw = logs_config(&["http://a".into(), "http://b".into()], true, 500).replace(
        &format!(r#""confirmations": {CONFIRMATIONS}"#),
        r#""confirmations": 0"#,
    );
    let config = EvmClaimConfig::from_json_str(&raw).expect("structurally valid");
    let error = EvmClaimResolver::from_config(config)
        .err()
        .expect("zero confirmations must fail at startup");
    assert!(
        format!("{error:#}").contains("confirmations"),
        "error: {error:#}"
    );
}

#[test]
fn config_rejects_malformed_rpc_urls() {
    for bad in [
        "ftp://example.com",
        "http://",
        "http://exa mple.com",
        "http://user:pass@example.com",
        "http://example.com:notaport",
        "http://example.com:99999",
        "http://example.com/#frag",
        "http://[::1",
    ] {
        let raw = logs_config(&[bad.into(), "http://ok.example".into()], true, 500);
        let config = EvmClaimConfig::from_json_str(&raw).expect("structurally valid");
        assert!(
            EvmClaimResolver::from_config(config).is_err(),
            "malformed URL {bad:?} must be rejected"
        );
    }
}

#[test]
fn redirects_are_not_followed() {
    let log = lock_log(
        claim_opid(),
        AMOUNT,
        claim_witness(),
        RECORD_BLOCK,
        BLOCK_HASH,
    );
    let target = start_node(node_with_logs(vec![log.clone()]));
    // A tiny endpoint that redirects every request to `target`.
    let listener = TcpListener::bind("127.0.0.1:0").expect("bind redirector");
    let address = listener.local_addr().expect("local addr").to_string();
    let target_url = target.clone();
    std::thread::spawn(move || {
        for stream in listener.incoming() {
            let Ok(mut stream) = stream else { continue };
            let mut reader = BufReader::new(stream.try_clone().expect("clone"));
            let mut line = String::new();
            let _ = reader.read_line(&mut line);
            loop {
                let mut header = String::new();
                if reader.read_line(&mut header).unwrap_or(0) == 0 || header == "\r\n" {
                    break;
                }
            }
            let response = format!(
                "HTTP/1.1 302 Found\r\nLocation: {target_url}\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
            );
            let _ = stream.write_all(response.as_bytes());
        }
    });
    let redirector = format!("http://{address}");
    let second = start_node(node_with_logs(vec![log]));
    let resolver = resolver_from(&logs_config(&[redirector, second], true, 500));
    let error = resolver
        .evaluate_claim(&location(CHAIN_ID), &matching_claim())
        .expect_err("a redirected endpoint must fail instead of following");
    assert!(!format!("{error}").is_empty());
}

// =====================================================================
// Trust model: chain identity, endpoint agreement, failures
// =====================================================================

#[test]
fn a_chain_id_mismatch_is_refused() {
    let mut first_node = node_with_logs(Vec::new());
    first_node.chain_id = 1;
    let mut second_node = node_with_logs(Vec::new());
    second_node.chain_id = 1;
    let first = start_node(first_node);
    let second = start_node(second_node);
    let resolver = resolver_from(&logs_config(&[first, second], true, 500));

    match resolver.evm_chain_id() {
        Err(ClaimResolverError::WrongChainId { expected, actual }) => {
            assert_eq!(expected, CHAIN_ID);
            assert_eq!(actual, 1);
        }
        other => panic!("expected WrongChainId, got {other:?}"),
    }
    assert!(resolver
        .is_confirmed(&location(1), &matching_claim())
        .is_err());
}

#[test]
fn endpoints_that_disagree_on_the_record_are_refused() {
    let agreeing = lock_log(
        claim_opid(),
        AMOUNT,
        claim_witness(),
        RECORD_BLOCK,
        BLOCK_HASH,
    );
    let disagreeing = lock_log(
        claim_opid(),
        AMOUNT + 1,
        claim_witness(),
        RECORD_BLOCK,
        BLOCK_HASH,
    );
    let first = start_node(node_with_logs(vec![agreeing]));
    let second = start_node(node_with_logs(vec![disagreeing]));
    let resolver = resolver_from(&logs_config(&[first, second], true, 500));

    let error = resolver
        .evaluate_claim(&location(CHAIN_ID), &matching_claim())
        .expect_err("endpoint disagreement must not confirm a claim");
    assert!(format!("{error}").contains("disagree"), "error: {error}");
}

#[test]
fn endpoints_that_disagree_on_the_pinned_block_are_refused_in_call_mode() {
    let first = start_node(node_with_call_result(call_result(
        AMOUNT,
        RECORD_BLOCK,
        claim_witness(),
    )));
    let mut second_node = node_with_call_result(call_result(AMOUNT, RECORD_BLOCK, claim_witness()));
    second_node.blocks = standard_blocks([0xcd; 32]);
    let second = start_node(second_node);
    let resolver = resolver_from(&call_config(&[first, second], 500));

    let error = resolver
        .evaluate_claim(&location(CHAIN_ID), &matching_claim())
        .expect_err("a diverged tip must not confirm a claim");
    assert!(format!("{error}").contains("disagree"), "error: {error}");
}

#[test]
fn a_timed_out_endpoint_is_an_error_not_a_pass() {
    let log = lock_log(
        claim_opid(),
        AMOUNT,
        claim_witness(),
        RECORD_BLOCK,
        BLOCK_HASH,
    );
    let first = start_node(node_with_logs(vec![log.clone()]));
    let mut slow_node = node_with_logs(vec![log]);
    slow_node.delay = Duration::from_secs(2);
    let second = start_node(slow_node);
    // The fast endpoint alone would confirm the claim; the slow one must make it an error.
    let resolver = resolver_from(&logs_config(&[first, second], true, 150));

    let error = resolver
        .evaluate_claim(&location(CHAIN_ID), &matching_claim())
        .expect_err("a timeout must never be downgraded to a confirmation");
    assert!(
        format!("{error}").to_lowercase().contains("timed out")
            || format!("{error}").to_lowercase().contains("timeout"),
        "error: {error}"
    );
}

// =====================================================================
// Configuration validation
// =====================================================================

#[test]
fn config_requires_two_distinct_rpc_endpoints() {
    let node = start_node(node_with_logs(Vec::new()));

    let config =
        EvmClaimConfig::from_json_str(&logs_config(std::slice::from_ref(&node), false, 500))
            .expect("config parses");
    let error = EvmClaimResolver::from_config(config)
        .err()
        .expect("one endpoint is not enough");
    assert!(
        format!("{error:#}").contains("at least two"),
        "error: {error:#}"
    );

    let config =
        EvmClaimConfig::from_json_str(&logs_config(&[node.clone(), node.clone()], false, 500))
            .expect("config parses");
    let error = EvmClaimResolver::from_config(config)
        .err()
        .expect("the same endpoint twice is not two independent sources");
    assert!(
        format!("{error:#}").contains("duplicate"),
        "error: {error:#}"
    );
}

#[test]
fn config_missing_required_fields_is_rejected() {
    // Missing `confirmations` at the top level.
    let mut value: Value = serde_json::from_str(&logs_config(
        &["http://a".into(), "http://b".into()],
        false,
        500,
    ))
    .expect("valid JSON");
    value.as_object_mut().unwrap().remove("confirmations");
    assert!(EvmClaimConfig::from_json_str(&value.to_string()).is_err());

    // Missing `eventTopic` in logs mode.
    let mut value: Value = serde_json::from_str(&logs_config(
        &["http://a".into(), "http://b".into()],
        false,
        500,
    ))
    .expect("valid JSON");
    value["query"].as_object_mut().unwrap().remove("eventTopic");
    assert!(EvmClaimConfig::from_json_str(&value.to_string()).is_err());

    // Missing the required `opid` field mapping.
    let mut value: Value = serde_json::from_str(&logs_config(
        &["http://a".into(), "http://b".into()],
        false,
        500,
    ))
    .expect("valid JSON");
    value["query"].as_object_mut().unwrap().remove("opid");
    assert!(EvmClaimConfig::from_json_str(&value.to_string()).is_err());

    // Missing `selector` in call mode.
    let mut value: Value =
        serde_json::from_str(&call_config(&["http://a".into(), "http://b".into()], 500))
            .expect("valid JSON");
    value["query"].as_object_mut().unwrap().remove("selector");
    assert!(EvmClaimConfig::from_json_str(&value.to_string()).is_err());
}

#[test]
fn config_ambiguous_or_guessing_field_layouts_are_rejected() {
    // A 32-byte field with no byte order is a guess, so it must not parse.
    let raw = logs_config(&["http://a".into(), "http://b".into()], false, 500)
        .replace(r#""byteOrder": "internal""#, r#""byteOrderX": "internal""#);
    assert!(
        EvmClaimConfig::from_json_str(&raw).is_err(),
        "a 32-byte field without byteOrder must not be accepted"
    );

    // A topic source needs an index, and a data source needs an offset.
    let mut value: Value = serde_json::from_str(&logs_config(
        &["http://a".into(), "http://b".into()],
        false,
        500,
    ))
    .expect("valid JSON");
    value["query"]["opid"]
        .as_object_mut()
        .unwrap()
        .remove("index");
    let config = EvmClaimConfig::from_json_str(&value.to_string()).expect("structurally valid");
    let error = EvmClaimResolver::from_config(config)
        .err()
        .expect("topic source without index");
    assert!(
        format!("{error:#}").contains("`index` is required"),
        "error: {error:#}"
    );

    // Call-mode fields are read from return data, not topics.
    let raw = call_config(&["http://a".into(), "http://b".into()], 500).replace(
        r#""amount": {"source": "data", "offset": 0, "type": "uint256"}"#,
        r#""amount": {"source": "topic", "index": 0, "type": "uint256"}"#,
    );
    let config = EvmClaimConfig::from_json_str(&raw).expect("structurally valid");
    let error = EvmClaimResolver::from_config(config)
        .err()
        .expect("topic source in call mode");
    assert!(
        format!("{error:#}").contains("call-mode fields must use source"),
        "error: {error:#}"
    );

    // A zero timeout would make every request fail; reject it as a config error.
    let config = EvmClaimConfig::from_json_str(&logs_config(
        &["http://a".into(), "http://b".into()],
        false,
        0,
    ))
    .expect("structurally valid");
    let error = EvmClaimResolver::from_config(config)
        .err()
        .expect("zero timeout");
    assert!(
        format!("{error:#}").contains("timeoutMs"),
        "error: {error:#}"
    );
}

#[test]
fn config_unknown_keys_are_rejected() {
    let raw = logs_config(&["http://a".into(), "http://b".into()], false, 500).replace(
        r#""chainId": 42161,"#,
        r#""chainId": 42161, "chainID": 42161,"#,
    );
    assert!(
        EvmClaimConfig::from_json_str(&raw).is_err(),
        "a typo'd key must be a config error, not silently ignored"
    );
}
