//! EVM bridge claim resolver for BFA `mint` transitions.
//!
//! A BFA `mint` pushes a [`Claim::Lock`] that consensus cannot check: the lock lives on an EVM
//! chain the RGB node knows nothing about. The engine therefore refuses such a consignment unless
//! a [`ResolveClaim`] is configured (see `RgbEngine::set_claim_resolver`). This module supplies
//! one, driven entirely by a JSON file whose path is read from [`CONFIG_ENV`]:
//!
//! ```json
//! {
//!   "chainId": 42161,
//!   "contractAddress": "0x...",
//!   "rpcUrls": ["https://rpc-a.example", "https://rpc-b.example"],
//!   "confirmations": 12,
//!   "timeoutMs": 5000,
//!   "query": { "mode": "logs", "...": "..." }
//! }
//! ```
//!
//! Nothing about the bridge contract's ABI is hard-coded. The contract address, the event topic
//! (or read-method selector), which fields carry `opid`/`amount`/`blockNumber`/`witnessId`, and
//! how those fields are laid out are all configuration. The two query modes exist because the
//! contract shape was not published when this was written:
//!
//! * `logs` — `eth_getLogs` filtered by `contractAddress` + `eventTopic`, then each log's fields
//!   are read from the topics/data at the configured positions. The record's block height is the
//!   log's own `blockNumber`.
//! * `call` — a read-only `eth_call` to `contractAddress` with `selector` followed by the claim's
//!   `opid` as one 32-byte word, parsing the returned bytes at the configured offsets.
//!
//! Both modes produce the same [`LockRecord`], and [`EvmClaimResolver::evaluate_claim`] checks it
//! against the claim: `opid` equal, `amount` exactly equal, the record's block strictly below
//! `beforeBlock`, the configured confirmation depth reached, and the witness transaction equal.
//! `witnessId` is required: [`EvmClaimResolver::from_config`] refuses to start without it
//! (fail-closed). A `witnessId` that does not match makes the claim unconfirmed.
//!
//! # Trust model
//!
//! Every query goes to **all** configured endpoints, and at least two distinct endpoints are
//! required. A single endpoint is a single point of trust: it could invent a lock. Results are
//! compared after aligning on block hashes:
//!
//! * `logs`: the matching log's `blockHash` must be identical on every endpoint, and the parsed
//!   records must be identical.
//! * `call`: all endpoints must agree on the hash of the block the call is pinned to, and on the
//!   hash of the block named in the returned record (and on the record itself).
//!
//! Any disagreement is an error, never a silent pick. A transport failure, timeout or JSON-RPC
//! error from any endpoint is likewise an error: an unreachable endpoint cannot confirm a claim,
//! and failures are never downgraded to "confirmed".
//!
//! Chain identity is checked on every evaluation: all endpoints must report the same `eth_chainId`,
//! that value must equal the configured `chainId`, and it must equal the chain id the contract's
//! `bridgeLocation` commits to. The contract address in the `bridgeLocation` must equal the
//! configured `contractAddress` as well, so a claim for a different bridge cannot be confirmed by
//! this resolver.
//!
//! # Filling this in once the Utexo ABI is known
//!
//! The public Utexo documents state Arbitrum One (`chainId` 42161), the RGB network id 827166, and
//! that the deposit call returns a `bytes32` `opId`, but not the lock contract's address, event
//! signature or read method. When the ABI is available:
//!
//! * `contractAddress` — the deployed lock contract.
//! * `logs` mode: `eventTopic` is `topic0` (the 32-byte Keccak hash of the event signature).
//!   `opid` / `amount` / `witnessId` name where each value lives: `source: "topic"` + `index`
//!   (0 = `topic0`, 1 = first indexed argument) or `source: "data"` + byte `offset`.
//!   `type` is `"uint256"` (32-byte ABI word) or `"uint64"` (8-byte big-endian) for data fields.
//! * `call` mode: `selector` is the 4-byte read-method selector. `amount` / `blockNumber` /
//!   `witnessId` give the byte `offset` of each field in the returned bytes (ABI words unless the
//!   contract returns packed data). `opidByteOrder` says how the `opid` argument is encoded.
//! * Every 32-byte field (`opid`, `witnessId`, the `call` argument) needs an explicit
//!   `byteOrder`: `"internal"` uses the bytes as-is, `"display"` reverses them. This matters
//!   because a `bytes32` on the EVM side may store a Bitcoin txid / opid in either the internal
//!   order RGB uses or the reversed order explorers display. The resolver refuses to guess.
//! * `confirmations` is the depth required before a record counts as confirmed.
//!
//! Whatever the real ABI turns out to be, the configuration expresses it. A `witnessId` field is
//! mandatory: if the witness transaction cannot be obtained from the bridge contract, the resolver
//! refuses to start (fail closed) rather than confirming claims without binding the witness.

use std::collections::HashSet;
use std::path::Path;
use std::str::FromStr;
use std::time::Duration;

use anyhow::{anyhow, bail, Context, Result as AnyResult};
use bitcoin::hashes::Hash;
use rgbcore::validation::Claim;
use rgbstd::containers::{ClaimResolverError, ResolveClaim};
use rgbstd::stl::{BridgeLocation, EvmAddress, EvmContract};
use serde::Deserialize;
use serde_json::{json, Value};

/// Environment variable naming the resolver's JSON config file.
pub const CONFIG_ENV: &str = "RGB_SIDECAR_EVM_CLAIM_RESOLVER";

// =====================================================================
// Configuration
// =====================================================================

/// Top-level configuration of an EVM claim resolver (one bridge contract).
#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct EvmClaimConfig {
    /// EIP-155 chain id the bridge contract lives on.
    pub chain_id: u64,
    /// Address of the bridge contract that records locks.
    pub contract_address: String,
    /// JSON-RPC endpoints. At least two **distinct** endpoints are required; all are queried and
    /// their answers must agree.
    pub rpc_urls: Vec<String>,
    /// Number of confirmations a record needs before it counts as confirmed.
    pub confirmations: u64,
    /// Per-request timeout, in milliseconds, applied to every JSON-RPC call.
    pub timeout_ms: u64,
    /// How to obtain a lock record from the contract.
    pub query: QueryConfig,
}

/// The two ways a lock record can be read off the bridge contract.
#[derive(Clone, Debug, Deserialize)]
#[serde(
    tag = "mode",
    rename_all = "camelCase",
    rename_all_fields = "camelCase"
)]
pub enum QueryConfig {
    /// Read locks from contract events via `eth_getLogs`.
    Logs {
        /// `topic0` of the lock event (32-byte hex).
        event_topic: String,
        /// First block to query. Defaults to 0; set it to keep the block range within what the
        /// RPC providers allow.
        #[serde(default)]
        from_block: Option<u64>,
        /// Where the log carries the claim's `opid`.
        opid: Bytes32Field,
        /// Where the log carries the locked amount.
        amount: ScalarField,
        /// Where the log carries the witness transaction id, if it carries it at all.
        #[serde(default)]
        witness_id: Option<Bytes32Field>,
    },
    /// Read a single lock record via a read-only `eth_call`.
    Call {
        /// 4-byte function selector of the read method (hex).
        selector: String,
        /// Byte order of the `opid` argument.
        opid_byte_order: ByteOrder,
        /// Where the returned bytes carry the locked amount.
        amount: ScalarField,
        /// Where the returned bytes carry the block at which the lock was recorded.
        block_number: ScalarField,
        /// Where the returned bytes carry the witness transaction id, if they do at all.
        #[serde(default)]
        witness_id: Option<Bytes32Field>,
    },
}

/// Where a field is stored in a log or in `eth_call` return data.
#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub enum FieldSource {
    /// A 32-byte log topic (`index` into the `topics` array).
    Topic,
    /// A byte range in the log data or in the `eth_call` return data (`offset`).
    Data,
}

/// How a scalar field is encoded.
#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub enum ScalarType {
    /// A 32-byte big-endian ABI word.
    Uint256,
    /// An 8-byte big-endian value (packed data).
    Uint64,
}

/// Byte order of a 32-byte value read from, or sent to, the EVM side.
#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub enum ByteOrder {
    /// Use the bytes exactly as RGB stores them.
    Internal,
    /// Reverse them (the order block explorers display).
    Display,
}

/// A 32-byte field: `opid` or `witnessId`.
#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct Bytes32Field {
    /// Topic or data.
    pub source: FieldSource,
    /// Topic index, when `source` is `"topic"`.
    #[serde(default)]
    pub index: Option<usize>,
    /// Byte offset, when `source` is `"data"`.
    #[serde(default)]
    pub offset: Option<usize>,
    /// Byte order of the value. Required: the resolver does not guess.
    pub byte_order: ByteOrder,
}

/// A scalar field: `amount` or `blockNumber`.
#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct ScalarField {
    /// Topic or data. `call` mode only accepts `"data"`.
    pub source: FieldSource,
    /// Topic index, when `source` is `"topic"`.
    #[serde(default)]
    pub index: Option<usize>,
    /// Byte offset, when `source` is `"data"`.
    #[serde(default)]
    pub offset: Option<usize>,
    /// Scalar encoding.
    #[serde(rename = "type")]
    pub ty: ScalarType,
}

impl EvmClaimConfig {
    /// Parse and deserialize a config from JSON. Structural problems (missing keys, unknown keys,
    /// wrong types) are reported here; semantic checks happen in [`EvmClaimResolver::from_config`].
    pub fn from_json_str(raw: &str) -> AnyResult<Self> {
        serde_json::from_str(raw).context("parse EVM claim resolver config")
    }

    /// Read and deserialize the config file at `path`.
    pub fn from_file(path: &Path) -> AnyResult<Self> {
        let raw = std::fs::read_to_string(path)
            .with_context(|| format!("read EVM claim resolver config {}", path.display()))?;
        Self::from_json_str(&raw)
    }
}

// =====================================================================
// Resolver
// =====================================================================

/// A [`ResolveClaim`] backed by one or more EVM JSON-RPC endpoints.
///
/// Build it with [`EvmClaimResolver::from_config`], then either hand it to
/// `RgbEngine::set_claim_resolver` or call [`ResolveClaim::is_confirmed`] directly. The latter is
/// what the engine does; [`EvmClaimResolver::evaluate_claim`] additionally reports *how* the
/// witness transaction was (or was not) verified.
pub struct EvmClaimResolver {
    chain_id: u64,
    contract_address: EvmAddress,
    /// Lowercase `0x`-prefixed form, as the JSON-RPC and log payloads use.
    contract_address_hex: String,
    confirmations: u64,
    clients: Vec<RpcClient>,
    query: QueryPlan,
}

/// How the claim's witness transaction was checked against the bridge.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum WitnessVerification {
    /// A `witnessId` field is configured and the bridge's value matches the claim.
    Matched,
    /// A `witnessId` field is configured and the bridge's value differs.
    Mismatched,
    /// No `witnessId` field is configured, so the witness transaction cannot be verified. The
    /// claim may still be confirmed on the other fields, but this is reported, never hidden.
    NotConfigured,
}

/// The outcome of evaluating a claim, including the witness-verification detail.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ClaimEvaluation {
    /// Whether the bridge holds the lock the claim refers to.
    pub confirmed: bool,
    /// How the witness transaction was verified.
    pub witness: WitnessVerification,
    /// Human-readable explanation, for logs and errors.
    pub reason: String,
}

/// Validate an RPC endpoint URL strictly enough that the HTTP client and the JSON-RPC payload
/// target the same host the operator configured: http/https only, no whitespace/control chars,
/// no userinfo, a well-formed host (DNS/name or bracketed IPv6) and an optional numeric port.
fn validate_rpc_url(raw: &str) -> AnyResult<String> {
    let url = raw.trim();
    if url.is_empty() {
        bail!("EVM claim resolver rpcUrls contains an empty entry");
    }
    if url.chars().any(|c| c.is_whitespace() || c.is_control()) {
        bail!("EVM claim resolver rpcUrls entry {raw:?} must not contain whitespace or control characters");
    }
    let Some((scheme, rest)) = url.split_once("://") else {
        bail!("EVM claim resolver rpcUrls entry {url:?} must be an http:// or https:// URL");
    };
    if !(scheme.eq_ignore_ascii_case("http") || scheme.eq_ignore_ascii_case("https")) {
        bail!("EVM claim resolver rpcUrls entry {url:?} must use http:// or https://");
    }
    if rest.is_empty() {
        bail!("EVM claim resolver rpcUrls entry {url:?} is missing a host");
    }
    if rest.contains('\\') || rest.contains('#') {
        bail!("EVM claim resolver rpcUrls entry {url:?} contains an unsupported character");
    }
    let authority = rest.split(['/', '?']).next().unwrap_or("");
    if authority.is_empty() {
        bail!("EVM claim resolver rpcUrls entry {url:?} is missing a host");
    }
    if authority.contains('@') {
        bail!("EVM claim resolver rpcUrls entry {url:?} must not carry credentials/userinfo");
    }
    let validate_port = |port: &str| -> AnyResult<()> {
        if port.is_empty() || !port.chars().all(|c| c.is_ascii_digit()) {
            bail!("EVM claim resolver rpcUrls entry {url:?} has an invalid port {port:?}");
        }
        let parsed: u32 = port.parse().map_err(|_| {
            anyhow!("EVM claim resolver rpcUrls entry {url:?} has an invalid port {port:?}")
        })?;
        if parsed == 0 || parsed > 65_535 {
            bail!("EVM claim resolver rpcUrls entry {url:?} has an out-of-range port {port}");
        }
        Ok(())
    };
    if let Some(stripped) = authority.strip_prefix('[') {
        let (host, after) = stripped.split_once(']').ok_or_else(|| {
            anyhow!("EVM claim resolver rpcUrls entry {url:?} has an unterminated IPv6 host")
        })?;
        if host.is_empty()
            || !host
                .chars()
                .all(|c| c.is_ascii_hexdigit() || c == ':' || c == '.')
        {
            bail!("EVM claim resolver rpcUrls entry {url:?} has an invalid IPv6 host");
        }
        if !after.is_empty() {
            let port = after.strip_prefix(':').ok_or_else(|| {
                anyhow!(
                    "EVM claim resolver rpcUrls entry {url:?} has trailing characters after host"
                )
            })?;
            validate_port(port)?;
        }
    } else {
        let (host, port) = match authority.rsplit_once(':') {
            Some((host, port)) => (host, Some(port)),
            None => (authority, None),
        };
        if host.is_empty() {
            bail!("EVM claim resolver rpcUrls entry {url:?} is missing a host");
        }
        if !host
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || c == '-' || c == '.')
        {
            bail!("EVM claim resolver rpcUrls entry {url:?} has an invalid host {host:?}");
        }
        if let Some(port) = port {
            validate_port(port)?;
        }
    }
    Ok(url.to_string())
}

impl EvmClaimResolver {
    /// Validate the configuration and build a resolver. Every semantic requirement (at least two
    /// distinct HTTP(S) endpoints, a parseable address, field layouts that make sense for the
    /// selected mode, no zero timeout) is enforced here, so a broken config fails at startup
    /// rather than on the first mint.
    pub fn from_config(config: EvmClaimConfig) -> AnyResult<Self> {
        if config.rpc_urls.len() < 2 {
            bail!(
                "EVM claim resolver needs at least two RPC endpoints, got {}",
                config.rpc_urls.len()
            );
        }
        if config.timeout_ms == 0 {
            bail!("EVM claim resolver timeoutMs must be greater than zero");
        }
        if config.confirmations == 0 {
            bail!(
                "EVM claim resolver confirmations must be greater than zero (0 would accept an                  unconfirmed lock)"
            );
        }

        let contract_address = parse_evm_address(&config.contract_address)?;
        let contract_address_hex = contract_address.to_string();

        let timeout = Duration::from_millis(config.timeout_ms);
        let mut seen = HashSet::new();
        let mut clients = Vec::with_capacity(config.rpc_urls.len());
        for raw_url in &config.rpc_urls {
            let url = validate_rpc_url(raw_url)?;
            if !seen.insert(url.clone()) {
                bail!(
                    "EVM claim resolver rpcUrls contains duplicate endpoint {url:?}; endpoints must be distinct"
                );
            }
            // Redirects are never followed: a redirect could point one endpoint at an attacker's
            // server (or loop); an endpoint answering 3xx is treated as an RPC failure.
            let agent = ureq::AgentBuilder::new()
                .timeout(timeout)
                .redirects(0)
                .build();
            clients.push(RpcClient { url, agent });
        }

        let query = QueryPlan::from_config(config.query)?;
        if query.witness().is_none() {
            bail!(
                "EVM claim resolver requires a witnessId field in query config (fail closed: \
                 a claim must bind the witness transaction, not only opid/amount/confirmations)"
            );
        }
        Ok(Self {
            chain_id: config.chain_id,
            contract_address,
            contract_address_hex,
            confirmations: config.confirmations,
            clients,
            query,
        })
    }

    /// Evaluate a claim and report *how* the witness transaction was checked.
    ///
    /// `is_confirmed` is the trait-facing wrapper; this method exists so callers (and tests) can
    /// distinguish "verified against a bridge field" from "no bridge field was configured".
    pub fn evaluate_claim(
        &self,
        location: &BridgeLocation,
        claim: &Claim,
    ) -> Result<ClaimEvaluation, ClaimResolverError> {
        // Chain identity first: this is also what `CheckedClaimResolver` asks for.
        let node_chain_id = self.node_chain_id()?;
        match location {
            BridgeLocation::Evm(EvmContract { chain_id, address }) => {
                if *chain_id != node_chain_id {
                    return Err(ClaimResolverError::WrongChainId {
                        expected: *chain_id,
                        actual: node_chain_id,
                    });
                }
                if address != &self.contract_address {
                    return Err(resolver_issue(format!(
                        "claim is for bridge contract {address} on chain {chain_id}, but this resolver is configured for {} on chain {}",
                        self.contract_address, self.chain_id
                    )));
                }
            }
        }

        let Claim::Lock {
            opid,
            witness_id,
            amount,
            before_block,
        } = claim;
        let claim_opid = opid.to_byte_array();
        let claim_witness = witness_id.to_byte_array();

        let outcome = self.query(claim_opid)?;
        let Some(record) = outcome.record else {
            return Ok(ClaimEvaluation {
                confirmed: false,
                witness: WitnessVerification::NotConfigured,
                reason: format!(
                    "no lock record for opid {} on chain {}",
                    hex(&claim_opid),
                    self.chain_id
                ),
            });
        };

        let mut confirmed = true;
        let mut reasons = Vec::new();

        if record.opid != claim_opid {
            confirmed = false;
            reasons.push(format!(
                "opid mismatch: bridge {}, claim {}",
                hex(&record.opid),
                hex(&claim_opid)
            ));
        }
        if record.amount != *amount {
            confirmed = false;
            reasons.push(format!(
                "amount mismatch: bridge {}, claim {}",
                record.amount, amount
            ));
        }
        if record.block_number >= *before_block {
            confirmed = false;
            reasons.push(format!(
                "lock recorded at block {}, which is not before beforeBlock {}",
                record.block_number, before_block
            ));
        }
        if record.block_number > outcome.min_latest {
            return Err(resolver_issue(format!(
                "lock claims block {} but the least-advanced RPC reports latest block {}",
                record.block_number, outcome.min_latest
            )));
        }
        let confirmations = outcome.min_latest - record.block_number + 1;
        if confirmations < self.confirmations {
            confirmed = false;
            reasons.push(format!(
                "only {confirmations} confirmation(s), need {}",
                self.confirmations
            ));
        }

        let witness = if self.query.witness().is_some() {
            match record.witness_id {
                Some(bridge_witness) if bridge_witness == claim_witness => {
                    WitnessVerification::Matched
                }
                Some(bridge_witness) => {
                    confirmed = false;
                    reasons.push(format!(
                        "witness transaction mismatch: bridge {}, claim {}",
                        hex(&bridge_witness),
                        hex(&claim_witness)
                    ));
                    WitnessVerification::Mismatched
                }
                None => {
                    // A configured field is always parsed, so this would be a bug, not a config
                    // state. Refuse rather than accept an unverified witness.
                    return Err(resolver_issue(
                        "witnessId is configured but the lock record carries no witness value",
                    ));
                }
            }
        } else {
            eprintln!(
                "[evm-claim] witness transaction is NOT verifiable: no witnessId field is configured for chain {} (opid {}); confirming on opid/amount/beforeBlock/confirmations only",
                self.chain_id,
                hex(&claim_opid)
            );
            WitnessVerification::NotConfigured
        };

        let reason = if confirmed {
            match witness {
                WitnessVerification::NotConfigured => {
                    "confirmed; witness transaction unverifiable (no witnessId field configured)"
                        .to_string()
                }
                _ => "confirmed".to_string(),
            }
        } else {
            reasons.join("; ")
        };

        Ok(ClaimEvaluation {
            confirmed,
            witness,
            reason,
        })
    }

    /// Query every endpoint, enforce that they agree, and return the common record.
    fn query(&self, claim_opid: [u8; 32]) -> Result<QueryOutcome, ClaimResolverError> {
        match &self.query {
            QueryPlan::Logs { .. } => self.query_logs(claim_opid),
            QueryPlan::Call { .. } => self.query_call(claim_opid),
        }
    }

    fn query_logs(&self, claim_opid: [u8; 32]) -> Result<QueryOutcome, ClaimResolverError> {
        let (event_topic_hex, from_block, opid_spec, amount_spec, witness_spec) = match &self.query
        {
            QueryPlan::Logs {
                event_topic_hex,
                from_block,
                opid,
                amount,
                witness,
            } => (event_topic_hex, *from_block, *opid, *amount, *witness),
            _ => unreachable!("query_logs called for a non-logs plan"),
        };

        let mut latest = Vec::with_capacity(self.clients.len());
        for client in &self.clients {
            latest.push(client.block_number()?);
        }
        let aligned = *latest.iter().min().expect("at least one RPC endpoint");

        let mut outcomes = Vec::with_capacity(self.clients.len());
        for client in &self.clients {
            let outcome = if from_block > aligned {
                None
            } else {
                let logs = client.get_logs(
                    &self.contract_address_hex,
                    event_topic_hex,
                    from_block,
                    aligned,
                )?;
                let mut matches: Vec<(LockRecord, [u8; 32])> = Vec::new();
                for raw in &logs {
                    let log = EthLog::parse(raw).map_err(|e| {
                        rpc_issue(
                            &client.url,
                            "eth_getLogs",
                            format!("malformed log in response: {e}"),
                        )
                    })?;
                    // A conforming node applies the filter; check it anyway so a misbehaving node
                    // cannot substitute another contract's log for ours.
                    if !log.address.eq_ignore_ascii_case(&self.contract_address_hex) {
                        continue;
                    }
                    if !log
                        .topics
                        .first()
                        .is_some_and(|topic| topic.eq_ignore_ascii_case(event_topic_hex))
                    {
                        continue;
                    }
                    let opid = opid_spec.read(&log)?;
                    if opid != claim_opid {
                        continue;
                    }
                    let amount = amount_spec.read(&log)?;
                    let witness_id = witness_spec.map(|spec| spec.read(&log)).transpose()?;
                    let candidate = (
                        LockRecord {
                            opid,
                            amount,
                            block_number: log.block_number,
                            witness_id,
                        },
                        log.block_hash,
                    );
                    if !matches.contains(&candidate) {
                        matches.push(candidate);
                    }
                }
                match matches.len() {
                    0 => None,
                    1 => matches.pop(),
                    n => {
                        return Err(resolver_issue(format!(
                        "{}: {n} distinct lock records match opid {}; refusing an ambiguous record",
                        client.url,
                        hex(&claim_opid)
                    )))
                    }
                }
            };
            outcomes.push(outcome);
        }

        self.reconcile(&outcomes, aligned)
    }

    fn query_call(&self, claim_opid: [u8; 32]) -> Result<QueryOutcome, ClaimResolverError> {
        let (selector, opid_byte_order, amount_spec, block_spec, witness_spec) = match &self.query {
            QueryPlan::Call {
                selector,
                opid_byte_order,
                amount,
                block_number,
                witness,
            } => (
                *selector,
                *opid_byte_order,
                *amount,
                *block_number,
                *witness,
            ),
            _ => unreachable!("query_call called for a non-call plan"),
        };

        let mut latest = Vec::with_capacity(self.clients.len());
        for client in &self.clients {
            latest.push(client.block_number()?);
        }
        let aligned = *latest.iter().min().expect("at least one RPC endpoint");

        // Pin the call to a block every endpoint agrees on; a diverged tip cannot vote.
        let mut pinned_hashes = Vec::with_capacity(self.clients.len());
        for client in &self.clients {
            pinned_hashes.push(client.block_hash(aligned)?);
        }
        for (i, hash) in pinned_hashes.iter().enumerate().skip(1) {
            if hash != &pinned_hashes[0] {
                return Err(resolver_issue(format!(
                    "RPC endpoints disagree on block {aligned}: {} reports {}, {} reports {}",
                    self.clients[0].url,
                    hex(&pinned_hashes[0]),
                    self.clients[i].url,
                    hex(hash)
                )));
            }
        }

        let mut call_data = Vec::with_capacity(4 + 32);
        call_data.extend_from_slice(&selector);
        call_data.extend_from_slice(&apply_byte_order(claim_opid, opid_byte_order));
        let call_data_hex = format!("0x{}", to_hex(&call_data));

        let mut outcomes = Vec::with_capacity(self.clients.len());
        for client in &self.clients {
            let output = client.eth_call(&self.contract_address_hex, &call_data_hex, aligned)?;
            if output.is_empty() {
                outcomes.push(None);
                continue;
            }
            let amount = read_scalar_at(&output, amount_spec, "amount")?;
            let block_number = read_scalar_at(&output, block_spec, "blockNumber")?;
            let witness_id = witness_spec
                .map(|spec| read_bytes32_at(&output, spec, "witnessId"))
                .transpose()?;
            let record = LockRecord {
                opid: claim_opid,
                amount,
                block_number,
                witness_id,
            };
            // The record names the block it was recorded in; every endpoint must agree on that
            // block's hash too, otherwise the two answers are about different chains.
            let record_hash = client.block_hash(block_number)?;
            outcomes.push(Some((record, record_hash)));
        }

        self.reconcile(&outcomes, aligned)
    }

    /// Require every endpoint's answer to be identical and return it.
    fn reconcile(
        &self,
        outcomes: &[Option<(LockRecord, [u8; 32])>],
        min_latest: u64,
    ) -> Result<QueryOutcome, ClaimResolverError> {
        let first = &outcomes[0];
        for (i, other) in outcomes.iter().enumerate().skip(1) {
            if other != first {
                return Err(resolver_issue(format!(
                    "RPC endpoints disagree: {} reports {}, {} reports {}",
                    self.clients[0].url,
                    describe_outcome(first),
                    self.clients[i].url,
                    describe_outcome(other)
                )));
            }
        }
        Ok(QueryOutcome {
            record: first.as_ref().map(|(record, _)| record.clone()),
            min_latest,
        })
    }

    /// Query `eth_chainId` on every endpoint and require agreement with each other and the config.
    fn node_chain_id(&self) -> Result<u64, ClaimResolverError> {
        let mut ids = Vec::with_capacity(self.clients.len());
        for client in &self.clients {
            ids.push(client.chain_id()?);
        }
        let first = ids[0];
        for (i, id) in ids.iter().enumerate().skip(1) {
            if *id != first {
                return Err(resolver_issue(format!(
                    "RPC endpoints report different chain ids: {} reports {first}, {} reports {id}",
                    self.clients[0].url, self.clients[i].url
                )));
            }
        }
        if first != self.chain_id {
            return Err(ClaimResolverError::WrongChainId {
                expected: self.chain_id,
                actual: first,
            });
        }
        Ok(first)
    }
}

impl ResolveClaim for EvmClaimResolver {
    fn evm_chain_id(&self) -> Result<u64, ClaimResolverError> {
        self.node_chain_id()
    }

    fn is_confirmed(
        &self,
        location: &BridgeLocation,
        claim: &Claim,
    ) -> Result<bool, ClaimResolverError> {
        Ok(self.evaluate_claim(location, claim)?.confirmed)
    }
}

// =====================================================================
// Normalized query plan
// =====================================================================

#[derive(Clone, Copy, Debug)]
enum Locator {
    Topic(usize),
    Data(usize),
}

#[derive(Clone, Copy, Debug)]
struct Bytes32Spec {
    locator: Locator,
    byte_order: ByteOrder,
}

#[derive(Clone, Copy, Debug)]
struct ScalarSpec {
    locator: Locator,
    ty: ScalarType,
}

#[derive(Clone, Debug)]
enum QueryPlan {
    Logs {
        event_topic_hex: String,
        from_block: u64,
        opid: Bytes32Spec,
        amount: ScalarSpec,
        witness: Option<Bytes32Spec>,
    },
    Call {
        selector: [u8; 4],
        opid_byte_order: ByteOrder,
        amount: ScalarSpec,
        block_number: ScalarSpec,
        witness: Option<Bytes32Spec>,
    },
}

impl QueryPlan {
    fn from_config(config: QueryConfig) -> AnyResult<Self> {
        match config {
            QueryConfig::Logs {
                event_topic,
                from_block,
                opid,
                amount,
                witness_id,
            } => {
                let topic =
                    parse_fixed_hex::<32>(&event_topic, "eventTopic").map_err(|e| anyhow!(e))?;
                Ok(QueryPlan::Logs {
                    event_topic_hex: format!("0x{}", to_hex(&topic)),
                    from_block: from_block.unwrap_or(0),
                    opid: Bytes32Spec::from_field(opid, "opid", true)?,
                    amount: ScalarSpec::from_field(amount, "amount", true)?,
                    witness: witness_id
                        .map(|field| Bytes32Spec::from_field(field, "witnessId", true))
                        .transpose()?,
                })
            }
            QueryConfig::Call {
                selector,
                opid_byte_order,
                amount,
                block_number,
                witness_id,
            } => {
                let selector =
                    parse_fixed_hex::<4>(&selector, "selector").map_err(|e| anyhow!(e))?;
                Ok(QueryPlan::Call {
                    selector,
                    opid_byte_order,
                    amount: ScalarSpec::from_field(amount, "amount", false)?,
                    block_number: ScalarSpec::from_field(block_number, "blockNumber", false)?,
                    witness: witness_id
                        .map(|field| Bytes32Spec::from_field(field, "witnessId", false))
                        .transpose()?,
                })
            }
        }
    }

    fn witness(&self) -> Option<Bytes32Spec> {
        match self {
            QueryPlan::Logs { witness, .. } | QueryPlan::Call { witness, .. } => *witness,
        }
    }
}

impl Bytes32Spec {
    fn from_field(field: Bytes32Field, name: &str, allow_topic: bool) -> AnyResult<Self> {
        let locator = locator_from(field.source, field.index, field.offset, name)?;
        if !allow_topic && matches!(locator, Locator::Topic(_)) {
            bail!("{name}: call-mode fields must use source \"data\"");
        }
        Ok(Self {
            locator,
            byte_order: field.byte_order,
        })
    }

    fn read(&self, log: &EthLog) -> Result<[u8; 32], ClaimResolverError> {
        let raw = match self.locator {
            Locator::Topic(index) => {
                let topic = log.topics.get(index).ok_or_else(|| {
                    resolver_issue(format!(
                        "log has {} topic(s), need topic index {index}",
                        log.topics.len()
                    ))
                })?;
                parse_fixed_hex::<32>(topic, "log topic").map_err(resolver_issue)?
            }
            Locator::Data(offset) => {
                let slice = log.data.get(offset..offset + 32).ok_or_else(|| {
                    resolver_issue(format!(
                        "log data has {} byte(s), need 32 at offset {offset}",
                        log.data.len()
                    ))
                })?;
                slice.try_into().expect("slice length checked")
            }
        };
        Ok(apply_byte_order(raw, self.byte_order))
    }
}

impl ScalarSpec {
    fn from_field(field: ScalarField, name: &str, allow_topic: bool) -> AnyResult<Self> {
        if !allow_topic && field.source != FieldSource::Data {
            bail!("{name}: call-mode fields must use source \"data\"");
        }
        if field.source == FieldSource::Topic && field.ty == ScalarType::Uint64 {
            bail!("{name}: topics are 32-byte words; use type \"uint256\"");
        }
        let locator = locator_from(field.source, field.index, field.offset, name)?;
        Ok(Self {
            locator,
            ty: field.ty,
        })
    }

    fn read(&self, log: &EthLog) -> Result<u64, ClaimResolverError> {
        match self.locator {
            Locator::Topic(index) => {
                let topic = log.topics.get(index).ok_or_else(|| {
                    resolver_issue(format!(
                        "log has {} topic(s), need topic index {index}",
                        log.topics.len()
                    ))
                })?;
                let word = parse_fixed_hex::<32>(topic, "log topic").map_err(resolver_issue)?;
                u256_word_to_u64(&word).map_err(resolver_issue)
            }
            Locator::Data(offset) => match self.ty {
                ScalarType::Uint256 => {
                    let slice = log.data.get(offset..offset + 32).ok_or_else(|| {
                        resolver_issue(format!(
                            "log data has {} byte(s), need 32 at offset {offset}",
                            log.data.len()
                        ))
                    })?;
                    let word: [u8; 32] = slice.try_into().expect("slice length checked");
                    u256_word_to_u64(&word).map_err(resolver_issue)
                }
                ScalarType::Uint64 => {
                    let slice = log.data.get(offset..offset + 8).ok_or_else(|| {
                        resolver_issue(format!(
                            "log data has {} byte(s), need 8 at offset {offset}",
                            log.data.len()
                        ))
                    })?;
                    let bytes: [u8; 8] = slice.try_into().expect("slice length checked");
                    Ok(u64::from_be_bytes(bytes))
                }
            },
        }
    }
}

fn locator_from(
    source: FieldSource,
    index: Option<usize>,
    offset: Option<usize>,
    name: &str,
) -> AnyResult<Locator> {
    match source {
        FieldSource::Topic => {
            if offset.is_some() {
                bail!("{name}: `offset` is only valid with source \"data\"");
            }
            let index = index
                .ok_or_else(|| anyhow!("{name}: `index` is required with source \"topic\""))?;
            Ok(Locator::Topic(index))
        }
        FieldSource::Data => {
            if index.is_some() {
                bail!("{name}: `index` is only valid with source \"topic\"");
            }
            let offset = offset
                .ok_or_else(|| anyhow!("{name}: `offset` is required with source \"data\""))?;
            Ok(Locator::Data(offset))
        }
    }
}

// =====================================================================
// Records and read helpers
// =====================================================================

/// The lock a bridge records for a claim, normalized across query modes.
#[derive(Clone, Debug, PartialEq, Eq)]
struct LockRecord {
    /// Operation id, in internal byte order.
    opid: [u8; 32],
    /// Locked amount.
    amount: u64,
    /// Block at which the bridge recorded the lock.
    block_number: u64,
    /// Witness transaction id, in internal byte order, when the bridge stores it.
    witness_id: Option<[u8; 32]>,
}

struct QueryOutcome {
    record: Option<LockRecord>,
    /// Least-advanced endpoint's view of the chain tip, used for the confirmation depth.
    min_latest: u64,
}

/// One log as returned by `eth_getLogs`, reduced to the fields this resolver reads.
struct EthLog {
    address: String,
    topics: Vec<String>,
    data: Vec<u8>,
    block_number: u64,
    block_hash: [u8; 32],
}

impl EthLog {
    fn parse(value: &Value) -> Result<Self, String> {
        let address = value
            .get("address")
            .and_then(Value::as_str)
            .ok_or("log has no `address`")?
            .to_string();
        let mut topics = Vec::new();
        for topic in value
            .get("topics")
            .and_then(Value::as_array)
            .ok_or("log has no `topics`")?
        {
            topics.push(
                topic
                    .as_str()
                    .ok_or("log topic is not a string")?
                    .to_string(),
            );
        }
        let data = decode_hex(strip_0x(
            value
                .get("data")
                .and_then(Value::as_str)
                .ok_or("log has no `data`")?,
        ))?;
        let block_number = parse_u64_hex(
            value
                .get("blockNumber")
                .and_then(Value::as_str)
                .ok_or("log has no `blockNumber`")?,
        )?;
        let block_hash = parse_fixed_hex::<32>(
            value
                .get("blockHash")
                .and_then(Value::as_str)
                .ok_or("log has no `blockHash`")?,
            "log blockHash",
        )?;
        Ok(Self {
            address,
            topics,
            data,
            block_number,
            block_hash,
        })
    }
}

fn read_scalar_at(output: &[u8], spec: ScalarSpec, name: &str) -> Result<u64, ClaimResolverError> {
    let offset = match spec.locator {
        Locator::Data(offset) => offset,
        Locator::Topic(_) => {
            return Err(resolver_issue(format!(
                "{name}: call-mode fields cannot use a topic"
            )))
        }
    };
    match spec.ty {
        ScalarType::Uint256 => {
            let slice = output.get(offset..offset + 32).ok_or_else(|| {
                resolver_issue(format!(
                    "eth_call return data has {} byte(s), need 32 at offset {offset} for {name}",
                    output.len()
                ))
            })?;
            let word: [u8; 32] = slice.try_into().expect("slice length checked");
            u256_word_to_u64(&word).map_err(resolver_issue)
        }
        ScalarType::Uint64 => {
            let slice = output.get(offset..offset + 8).ok_or_else(|| {
                resolver_issue(format!(
                    "eth_call return data has {} byte(s), need 8 at offset {offset} for {name}",
                    output.len()
                ))
            })?;
            let bytes: [u8; 8] = slice.try_into().expect("slice length checked");
            Ok(u64::from_be_bytes(bytes))
        }
    }
}

fn read_bytes32_at(
    output: &[u8],
    spec: Bytes32Spec,
    name: &str,
) -> Result<[u8; 32], ClaimResolverError> {
    let offset = match spec.locator {
        Locator::Data(offset) => offset,
        Locator::Topic(_) => {
            return Err(resolver_issue(format!(
                "{name}: call-mode fields cannot use a topic"
            )))
        }
    };
    let slice = output.get(offset..offset + 32).ok_or_else(|| {
        resolver_issue(format!(
            "eth_call return data has {} byte(s), need 32 at offset {offset} for {name}",
            output.len()
        ))
    })?;
    let raw: [u8; 32] = slice.try_into().expect("slice length checked");
    Ok(apply_byte_order(raw, spec.byte_order))
}

fn apply_byte_order(mut bytes: [u8; 32], order: ByteOrder) -> [u8; 32] {
    if order == ByteOrder::Display {
        bytes.reverse();
    }
    bytes
}

fn u256_word_to_u64(word: &[u8; 32]) -> Result<u64, String> {
    if word[..24].iter().any(|byte| *byte != 0) {
        return Err(format!(
            "32-byte value does not fit in u64: 0x{}",
            to_hex(word)
        ));
    }
    let mut low = [0u8; 8];
    low.copy_from_slice(&word[24..]);
    Ok(u64::from_be_bytes(low))
}

// =====================================================================
// JSON-RPC client
// =====================================================================

#[derive(Clone)]
struct RpcClient {
    url: String,
    agent: ureq::Agent,
}

impl RpcClient {
    fn chain_id(&self) -> Result<u64, ClaimResolverError> {
        let value = self.call("eth_chainId", json!([]))?;
        let raw = value
            .as_str()
            .ok_or_else(|| rpc_issue(&self.url, "eth_chainId", "result is not a string".into()))?;
        parse_u64_hex(raw).map_err(|e| rpc_issue(&self.url, "eth_chainId", e))
    }

    fn block_number(&self) -> Result<u64, ClaimResolverError> {
        let value = self.call("eth_blockNumber", json!([]))?;
        let raw = value.as_str().ok_or_else(|| {
            rpc_issue(
                &self.url,
                "eth_blockNumber",
                "result is not a string".into(),
            )
        })?;
        parse_u64_hex(raw).map_err(|e| rpc_issue(&self.url, "eth_blockNumber", e))
    }

    fn block_hash(&self, number: u64) -> Result<[u8; 32], ClaimResolverError> {
        let value = self.call(
            "eth_getBlockByNumber",
            json!([format!("0x{number:x}"), false]),
        )?;
        if value.is_null() {
            return Err(rpc_issue(
                &self.url,
                "eth_getBlockByNumber",
                format!("block {number} not found"),
            ));
        }
        let hash = value.get("hash").and_then(Value::as_str).ok_or_else(|| {
            rpc_issue(
                &self.url,
                "eth_getBlockByNumber",
                format!("block {number} has no `hash`"),
            )
        })?;
        parse_fixed_hex::<32>(hash, "block hash")
            .map_err(|e| rpc_issue(&self.url, "eth_getBlockByNumber", e))
    }

    fn get_logs(
        &self,
        address: &str,
        topic: &str,
        from_block: u64,
        to_block: u64,
    ) -> Result<Vec<Value>, ClaimResolverError> {
        let filter = json!({
            "address": address,
            "topics": [topic],
            "fromBlock": format!("0x{from_block:x}"),
            "toBlock": format!("0x{to_block:x}"),
        });
        let value = self.call("eth_getLogs", json!([filter]))?;
        value
            .as_array()
            .cloned()
            .ok_or_else(|| rpc_issue(&self.url, "eth_getLogs", "result is not an array".into()))
    }

    fn eth_call(&self, to: &str, data: &str, block: u64) -> Result<Vec<u8>, ClaimResolverError> {
        let value = self.call(
            "eth_call",
            json!([{"to": to, "data": data}, format!("0x{block:x}")]),
        )?;
        let raw = value
            .as_str()
            .ok_or_else(|| rpc_issue(&self.url, "eth_call", "result is not a string".into()))?;
        decode_hex(strip_0x(raw)).map_err(|e| rpc_issue(&self.url, "eth_call", e))
    }

    fn call(&self, method: &str, params: Value) -> Result<Value, ClaimResolverError> {
        let body = json!({
            "jsonrpc": "2.0",
            "id": 1,
            "method": method,
            "params": params,
        });
        let response = self
            .agent
            .post(&self.url)
            .send_json(body)
            .map_err(|e| rpc_issue(&self.url, method, format!("request failed: {e}")))?;
        let value: Value = response
            .into_json()
            .map_err(|e| rpc_issue(&self.url, method, format!("invalid JSON response: {e}")))?;
        if let Some(error) = value.get("error") {
            if !error.is_null() {
                return Err(rpc_issue(
                    &self.url,
                    method,
                    format!("JSON-RPC error: {error}"),
                ));
            }
        }
        value
            .get("result")
            .cloned()
            .ok_or_else(|| rpc_issue(&self.url, method, "response has no `result`".into()))
    }
}

// =====================================================================
// Small helpers
// =====================================================================

fn resolver_issue(message: impl Into<String>) -> ClaimResolverError {
    ClaimResolverError::ResolverIssue(message.into())
}

fn rpc_issue(url: &str, method: &str, message: String) -> ClaimResolverError {
    resolver_issue(format!("{url} {method}: {message}"))
}

fn parse_evm_address(value: &str) -> AnyResult<EvmAddress> {
    EvmAddress::from_str(value.trim())
        .map_err(|e| anyhow!("invalid contractAddress {value:?}: {e}"))
}

fn describe_outcome(outcome: &Option<(LockRecord, [u8; 32])>) -> String {
    match outcome {
        None => "no matching lock".to_string(),
        Some((record, block_hash)) => format!(
            "lock {{ opid: {}, amount: {}, block: {}, witness: {}, blockHash: {} }}",
            hex(&record.opid),
            record.amount,
            record.block_number,
            record
                .witness_id
                .as_ref()
                .map(|witness| hex(witness))
                .unwrap_or_else(|| "unconfigured".to_string()),
            hex(block_hash),
        ),
    }
}

fn strip_0x(value: &str) -> &str {
    value
        .strip_prefix("0x")
        .or_else(|| value.strip_prefix("0X"))
        .unwrap_or(value)
}

fn parse_u64_hex(value: &str) -> Result<u64, String> {
    let digits = strip_0x(value.trim());
    if digits.is_empty() {
        return Err("empty hex quantity".to_string());
    }
    u64::from_str_radix(digits, 16).map_err(|e| format!("invalid hex quantity {value:?}: {e}"))
}

fn parse_fixed_hex<const N: usize>(value: &str, what: &str) -> Result<[u8; N], String> {
    let bytes =
        decode_hex(strip_0x(value.trim())).map_err(|e| format!("{what}: invalid hex: {e}"))?;
    bytes
        .as_slice()
        .try_into()
        .map_err(|_| format!("{what}: expected {N} bytes, got {}", bytes.len()))
}

fn decode_hex(value: &str) -> Result<Vec<u8>, String> {
    if !value.len().is_multiple_of(2) {
        return Err(format!("odd-length hex string ({} digits)", value.len()));
    }
    let mut out = Vec::with_capacity(value.len() / 2);
    let bytes = value.as_bytes();
    let mut i = 0;
    while i < bytes.len() {
        let high = hex_nibble(bytes[i])?;
        let low = hex_nibble(bytes[i + 1])?;
        out.push((high << 4) | low);
        i += 2;
    }
    Ok(out)
}

fn hex_nibble(byte: u8) -> Result<u8, String> {
    match byte {
        b'0'..=b'9' => Ok(byte - b'0'),
        b'a'..=b'f' => Ok(byte - b'a' + 10),
        b'A'..=b'F' => Ok(byte - b'A' + 10),
        _ => Err(format!("invalid hex digit {:?}", byte as char)),
    }
}

fn to_hex(bytes: &[u8]) -> String {
    use std::fmt::Write as _;
    let mut out = String::with_capacity(bytes.len() * 2);
    for byte in bytes {
        // Writing to a String cannot fail.
        let _ = write!(out, "{byte:02x}");
    }
    out
}

fn hex(bytes: &[u8]) -> String {
    format!("0x{}", to_hex(bytes))
}
