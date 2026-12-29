//! Minimal btcd JSON-RPC client (TLS-capable) — the sidecar's Bitcoin chain/indexer backend.
//!
//! Replaces the electrum-indexer dependency: the RGB sidecar reads the single btcd full node
//! directly (watch-only), matching production where BTC + RGB share one btcd chain.
//!
//! TLS semantics mirror the chain33 CLI's `btcDepositTx`: the node speaks TLS with a self-signed
//! cert (btcd auto-generates `rpc.cert`, SAN=hostname). The caller passes the cert path and it is
//! added as a trust root (btcd's cert is CA:TRUE), so no global TLS verification is disabled.

use std::path::Path;
use std::str::FromStr;
use std::sync::Arc;
use std::time::Duration;

use anyhow::{anyhow, Context, Result};
use base64::Engine;
use bitcoin::consensus::encode;
use bitcoin::hashes::hex::FromHex;
use bitcoin::{Address, Network, OutPoint, ScriptBuf, Transaction, Txid};
use rustls::client::danger::{HandshakeSignatureValid, ServerCertVerified, ServerCertVerifier};
use rustls::pki_types::pem::PemObject;
use rustls::pki_types::{CertificateDer, ServerName, UnixTime};
use rustls::{DigitallySignedStruct, SignatureScheme};

/// Pins the btcd RPC self-signed cert. btcd's `rpc.cert` has CA:TRUE, so webpki rejects it as an
/// end-entity (`CaUsedAsEndEntity`) when added to a root store; pinning the exact DER is the
/// standard way to trust a self-signed server cert.
#[derive(Debug)]
struct PinnedCertVerifier {
    pinned: CertificateDer<'static>,
    provider: Arc<rustls::crypto::CryptoProvider>,
}

impl ServerCertVerifier for PinnedCertVerifier {
    fn verify_server_cert(
        &self,
        end_entity: &CertificateDer<'_>,
        _intermediates: &[CertificateDer<'_>],
        _server_name: &ServerName<'_>,
        _ocsp_response: &[u8],
        _now: UnixTime,
    ) -> Result<ServerCertVerified, rustls::Error> {
        if end_entity.as_ref() == self.pinned.as_ref() {
            Ok(ServerCertVerified::assertion())
        } else {
            Err(rustls::Error::General(
                "btcd RPC cert does not match pinned rpc.cert".into(),
            ))
        }
    }

    fn verify_tls12_signature(
        &self,
        message: &[u8],
        cert: &CertificateDer<'_>,
        dss: &DigitallySignedStruct,
    ) -> Result<HandshakeSignatureValid, rustls::Error> {
        rustls::crypto::verify_tls12_signature(
            message,
            cert,
            dss,
            &self.provider.signature_verification_algorithms,
        )
    }

    fn verify_tls13_signature(
        &self,
        message: &[u8],
        cert: &CertificateDer<'_>,
        dss: &DigitallySignedStruct,
    ) -> Result<HandshakeSignatureValid, rustls::Error> {
        rustls::crypto::verify_tls13_signature(
            message,
            cert,
            dss,
            &self.provider.signature_verification_algorithms,
        )
    }

    fn supported_verify_schemes(&self) -> Vec<SignatureScheme> {
        self.provider
            .signature_verification_algorithms
            .supported_schemes()
    }
}

/// A JSON-RPC error object returned by the node (`{"code": .., "message": ..}`).
///
/// Kept structured (rather than folded into a string) so callers can act on the code: btcd uses
/// `-5` (`ErrRPCNoTxInfo`) for "this address has no indexed transactions", which for UTXO
/// discovery is an empty result, not a failure.
#[derive(Debug, Clone)]
struct RpcError {
    method: String,
    code: i64,
    message: String,
}

impl std::fmt::Display for RpcError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(
            f,
            "btcd rpc {} error {}: {}",
            self.method, self.code, self.message
        )
    }
}

impl std::error::Error for RpcError {}

/// btcd `ErrRPCNoTxInfo`: returned by `searchrawtransactions` when the address has never been
/// used, and also when `skip` is past the last indexed entry (so it doubles as "end of pages").
const RPC_ERR_NO_TX_INFO: i64 = -5;

fn rpc_error(method: &str, err: &serde_json::Value) -> RpcError {
    RpcError {
        method: method.to_string(),
        code: err.get("code").and_then(|v| v.as_i64()).unwrap_or(0),
        message: err
            .get("message")
            .and_then(|v| v.as_str())
            .unwrap_or("unknown error")
            .to_string(),
    }
}

/// Whether `err` is the node's "no transactions for this address" answer (-5). Any other error
/// (auth, timeout, method unavailable) must stay an error: treating it as "empty" would let a
/// broken node hide live UTXOs.
fn is_no_tx_info(err: &anyhow::Error) -> bool {
    err.downcast_ref::<RpcError>()
        .is_some_and(|e| e.code == RPC_ERR_NO_TX_INFO)
}

/// A btcd JSON-RPC connection. Cheap to clone (shares the underlying ureq agent).
#[derive(Clone)]
pub struct BtcdRpc {
    url: String,
    user: String,
    pass: String,
    network: Network,
    agent: ureq::Agent,
}

/// One output view returned by `gettxout` / an entry of `searchrawtransactions`.
#[derive(Debug, Clone)]
pub struct TxOutInfo {
    pub value: u64,
    pub script_pubkey: ScriptBuf,
    /// Confirmation count at query time (0 == mempool).
    pub confirmations: u64,
}

/// A transaction with the chain status the verbose `getrawtransaction` reply carries.
#[derive(Debug, Clone)]
pub struct TransactionConfirmation {
    pub tx: Transaction,
    /// Confirmation count at query time (`0` = mempool).
    pub confirmations: u64,
    /// True only when the tx is in the active chain (confirmations > 0 and a block hash present).
    pub confirmed: bool,
    pub blocktime: Option<i64>,
}

/// One transaction touching a script returned by `searchrawtransactions` (btcd `--addrindex`).
#[derive(Debug, Clone)]
pub struct AddrTx {
    pub txid: Txid,
    pub confirmations: i64,
    pub outputs: Vec<(u32, TxOutInfo)>,
}

impl BtcdRpc {
    /// `host` is `host:port` (e.g. `btcd:18443`). When `cert` is set the client speaks HTTPS and
    /// trusts that PEM cert as a root; otherwise plain HTTP is used (test-only convenience, not
    /// the production path).
    pub fn connect(
        host: &str,
        user: &str,
        pass: &str,
        cert: Option<&Path>,
        network: Network,
    ) -> Result<Self> {
        let scheme = if cert.is_some() { "https" } else { "http" };
        // Bounded RPC: an unreachable node (e.g. a dropped port-forward) must surface as an
        // error the caller can retry, not block the bridge/sidecar forever.
        let mut builder = ureq::AgentBuilder::new()
            .timeout_connect(Duration::from_secs(15))
            .timeout_read(Duration::from_secs(30))
            .timeout_write(Duration::from_secs(30));
        if let Some(cert_path) = cert {
            let pinned = CertificateDer::from_pem_file(cert_path)
                .with_context(|| format!("read btcd cert {}", cert_path.display()))?;
            let provider = Arc::new(rustls::crypto::aws_lc_rs::default_provider());
            let verifier = PinnedCertVerifier {
                pinned,
                provider: provider.clone(),
            };
            let tls = rustls::ClientConfig::builder_with_provider(provider)
                .with_safe_default_protocol_versions()
                .context("rustls protocol versions")?
                .dangerous()
                .with_custom_certificate_verifier(Arc::new(verifier))
                .with_no_client_auth();
            builder = builder.tls_config(Arc::new(tls));
        }
        let agent = builder.build();
        Ok(Self {
            url: format!("{scheme}://{host}"),
            user: user.to_string(),
            pass: pass.to_string(),
            network,
            agent,
        })
    }

    fn call(&self, method: &str, params: serde_json::Value) -> Result<serde_json::Value> {
        let body = serde_json::json!({
            "jsonrpc": "1.0",
            "id": "rgb-sidecar",
            "method": method,
            "params": params,
        });
        let auth = base64::engine::general_purpose::STANDARD
            .encode(format!("{}:{}", self.user, self.pass));
        let resp = self
            .agent
            .post(&self.url)
            .set("Content-Type", "application/json")
            .set("Authorization", &format!("Basic {auth}"))
            .send_string(&body.to_string())
            .with_context(|| format!("btcd rpc {method}"))?;
        let text = resp
            .into_string()
            .with_context(|| format!("btcd rpc {method} read"))?;
        let v: serde_json::Value = serde_json::from_str(&text).context("btcd rpc json parse")?;
        if let Some(err) = v.get("error") {
            if !err.is_null() {
                return Err(rpc_error(method, err).into());
            }
        }
        v.get("result")
            .cloned()
            .ok_or_else(|| anyhow!("btcd rpc {method}: no result"))
    }

    /// Send several calls in one HTTP request (JSON-RPC batch) and return their results in the
    /// request order.
    ///
    /// Each item keeps its own outcome: an item the node answers with a JSON-RPC error is
    /// `Err(RpcError)` for that slot only, so one bad item never discards the other items'
    /// results (btcd answers `-5` for every never-used address, which is the common case after
    /// bulk issuance). Only a batch the node cannot serve at all — transport failure, a
    /// non-array/duplicate reply, or a missing slot — fails the whole call, and then the callers
    /// fall back to the sequential path.
    fn call_batch(
        &self,
        calls: &[(&str, serde_json::Value)],
    ) -> Result<Vec<Result<serde_json::Value, RpcError>>> {
        if calls.is_empty() {
            return Ok(Vec::new());
        }
        let bodies: Vec<serde_json::Value> = calls
            .iter()
            .enumerate()
            .map(|(id, (method, params))| {
                serde_json::json!({
                    "jsonrpc": "1.0",
                    "id": id,
                    "method": method,
                    "params": params,
                })
            })
            .collect();
        let auth = base64::engine::general_purpose::STANDARD
            .encode(format!("{}:{}", self.user, self.pass));
        let resp = self
            .agent
            .post(&self.url)
            .set("Content-Type", "application/json")
            .set("Authorization", &format!("Basic {auth}"))
            .send_string(&serde_json::Value::Array(bodies).to_string())
            .context("btcd rpc batch")?;
        let text = resp.into_string().context("btcd rpc batch read")?;
        let v: serde_json::Value =
            serde_json::from_str(&text).context("btcd rpc batch json parse")?;
        let arr = v
            .as_array()
            .ok_or_else(|| anyhow!("btcd rpc batch: expected an array reply"))?;
        let mut out: Vec<Option<Result<serde_json::Value, RpcError>>> =
            (0..calls.len()).map(|_| None).collect();
        for item in arr {
            let id = item
                .get("id")
                .and_then(|v| v.as_u64())
                .ok_or_else(|| anyhow!("btcd rpc batch: response without a numeric id"))?
                as usize;
            let slot = out
                .get_mut(id)
                .ok_or_else(|| anyhow!("btcd rpc batch: unknown response id {id}"))?;
            if slot.is_some() {
                return Err(anyhow!("btcd rpc batch: duplicate response id {id}"));
            }
            let method = calls[id].0;
            *slot = Some(match item.get("error") {
                Some(err) if !err.is_null() => Err(rpc_error(method, err)),
                _ => item
                    .get("result")
                    .cloned()
                    .map(Ok)
                    .ok_or_else(|| anyhow!("btcd rpc batch item {id}: no result"))?,
            });
        }
        out.into_iter()
            .enumerate()
            .map(|(id, slot)| slot.ok_or_else(|| anyhow!("btcd rpc batch: no reply for id {id}")))
            .collect()
    }

    /// Best-chain height (`getblockcount`).
    pub fn get_block_count(&self) -> Result<u64> {
        self.call("getblockcount", serde_json::json!([]))?
            .as_u64()
            .ok_or_else(|| anyhow!("getblockcount not an int"))
    }

    /// Fetch a transaction by txid (btcd `--txindex` required). `Ok(None)` when unknown —
    /// mirrors electrum `transaction_get` semantics callers rely on for polling/optional lookups.
    pub fn get_transaction(&self, txid: &Txid) -> Result<Option<Transaction>> {
        let hex = match self.call(
            "getrawtransaction",
            serde_json::json!([txid.to_string(), 0]),
        ) {
            Ok(serde_json::Value::String(s)) => s,
            Ok(_) => return Err(anyhow!("getrawtransaction {}: unexpected reply", txid)),
            Err(e) => {
                let msg = format!("{e:#}");
                if msg.contains("-5") || msg.contains("No Tx") || msg.contains("not found") {
                    return Ok(None);
                }
                return Err(e);
            }
        };
        let bytes = Vec::<u8>::from_hex(&hex).context("getrawtransaction hex decode")?;
        let tx: Transaction = encode::deserialize(&bytes).context("getrawtransaction tx decode")?;
        Ok(Some(tx))
    }

    /// `getrawtransaction` with verbose metadata: `(tx, confirmations, blocktime)`.
    ///
    /// `Ok(None)` when unknown; a mempool transaction has `confirmations == 0` and no block hash.
    /// `confirmed` in the returned struct is true only for a transaction present in the active
    /// chain (`confirmations > 0` **and** a `blockhash` present).
    pub fn get_transaction_with_confirmation(
        &self,
        txid: &Txid,
    ) -> Result<Option<TransactionConfirmation>> {
        let res = match self.call(
            "getrawtransaction",
            serde_json::json!([txid.to_string(), 1]),
        ) {
            Ok(v) => v,
            Err(e) => {
                let msg = format!("{e:#}");
                if msg.contains("-5") || msg.contains("No Tx") || msg.contains("not found") {
                    return Ok(None);
                }
                return Err(e);
            }
        };
        if res.is_null() {
            return Ok(None);
        }
        let Some(obj) = res.as_object() else {
            return Err(anyhow!(
                "getrawtransaction verbose {}: unexpected reply",
                txid
            ));
        };
        let Some(hex) = obj.get("hex").and_then(|v| v.as_str()) else {
            return Err(anyhow!("getrawtransaction verbose {}: no hex", txid));
        };
        let bytes = Vec::<u8>::from_hex(hex).context("getrawtransaction hex decode")?;
        let tx: Transaction = encode::deserialize(&bytes).context("getrawtransaction tx decode")?;
        let confirmations = obj
            .get("confirmations")
            .and_then(|v| v.as_i64())
            .unwrap_or(0)
            .max(0) as u64;
        let blockhash = obj
            .get("blockhash")
            .and_then(|v| v.as_str())
            .map(|s| s.to_string());
        let blocktime = obj
            .get("blocktime")
            .or_else(|| obj.get("time"))
            .and_then(|v| v.as_i64());
        Ok(Some(TransactionConfirmation {
            tx,
            confirmations,
            confirmed: confirmations > 0 && blockhash.is_some(),
            blocktime,
        }))
    }

    /// Ask the node to mine `n` regtest blocks (btcd mines to `--miningaddr`, no wallet needed).
    pub fn mine_blocks(&self, n: u32) -> Result<()> {
        self.call("generate", serde_json::json!([n]))?;
        Ok(())
    }

    /// Broadcast a raw transaction, returning its txid.
    pub fn send_raw_transaction(&self, tx: &Transaction) -> Result<Txid> {
        let hex = encode::serialize_hex(tx);
        let res = self.call("sendrawtransaction", serde_json::json!([hex]))?;
        let s = res
            .as_str()
            .ok_or_else(|| anyhow!("sendrawtransaction: unexpected reply"))?;
        Txid::from_str(s).context("sendrawtransaction txid parse")
    }

    /// `gettxout` for a single outpoint; `Ok(None)` when spent or never existed.
    pub fn get_txout(&self, outpoint: &OutPoint) -> Result<Option<TxOutInfo>> {
        let res = self.call("gettxout", txout_params(outpoint))?;
        parse_txout(res)
    }

    /// `gettxout` for many outpoints in batched requests.
    ///
    /// The vector is index-aligned with `outpoints`, and the boolean says whether **every** slot
    /// was answered reliably: `Ok(None)` (the node answered `null`: spent or never existed) keeps
    /// it true, while a JSON-RPC error / unparsable reply / transport failure for any slot flips it
    /// to false. Callers must not treat the `None` of a failed slot as "spent": a transient node
    /// hiccup would otherwise retire a live seal forever.
    pub fn get_txouts(&self, outpoints: &[OutPoint]) -> (Vec<Option<TxOutInfo>>, bool) {
        let mut out = Vec::with_capacity(outpoints.len());
        let mut complete = true;
        for chunk in outpoints.chunks(TXOUT_BATCH) {
            let calls: Vec<(&str, serde_json::Value)> = chunk
                .iter()
                .map(|op| ("gettxout", txout_params(op)))
                .collect();
            match self.call_batch(&calls) {
                Ok(results) => {
                    for result in results {
                        match result {
                            Ok(res) => match parse_txout(res) {
                                Ok(info) => out.push(info),
                                Err(_) => {
                                    complete = false;
                                    out.push(None);
                                }
                            },
                            Err(_) => {
                                complete = false;
                                out.push(None);
                            }
                        }
                    }
                }
                Err(_) => {
                    // Batch unsupported or failed: fall back to per-outpoint calls, still
                    // distinguishing a genuine `null` from a query error.
                    for op in chunk {
                        match self.get_txout(op) {
                            Ok(info) => out.push(info),
                            Err(_) => {
                                complete = false;
                                out.push(None);
                            }
                        }
                    }
                }
            }
        }
        (out, complete)
    }

    /// `searchrawtransactions` (btcd + `--addrindex`): every confirmed/mempool tx paying to
    /// `script`, with the outputs that pay to `script`.
    ///
    /// btcd caps one reply at `count` entries (100 by default) and its default order is
    /// oldest-first, so a single call can omit the *newest* transactions — exactly the ones that
    /// carry the spendable UTXOs. The query is therefore explicit: newest-first with paging, until
    /// a short page ends the history (see [`collect_search_pages`]).
    pub fn search_txs_for_script(&self, script: &ScriptBuf) -> Result<Vec<AddrTx>> {
        let address = Address::from_script(script, self.network)
            .map_err(|_| anyhow!("script not an address for network"))?;
        let address = address.to_string();
        let first = self.call("searchrawtransactions", search_page_params(&address, 0));
        self.collect_search_pages(script, &address, first, SEARCH_MAX_PAGES)
    }

    /// Walk `searchrawtransactions` pages newest-first and return every matching tx.
    ///
    /// `first` is the already-issued first page (batched callers get it for free); the rest are
    /// fetched serially, which only happens for scripts with more than [`SEARCH_PAGE_SIZE`]
    /// transactions. `-5` is "never used" or "skip past the end", so it terminates the walk with
    /// whatever was collected. `max_pages` bounds the work; hitting it is an **error**, never a
    /// silent truncation — a partial history could hide a live UTXO and the caller would then
    /// believe a seal was consumed.
    fn collect_search_pages(
        &self,
        script: &ScriptBuf,
        address: &str,
        first: Result<serde_json::Value>,
        max_pages: usize,
    ) -> Result<Vec<AddrTx>> {
        let mut txs = Vec::new();
        // Entries consumed so far; also the `skip` of the next page. Counted from the raw reply
        // (not the parsed txs) so a single unparsable entry cannot shift the page window.
        let mut fetched = 0usize;
        let mut pages = 0usize;
        let mut next = Some(first);
        loop {
            let result = match next.take() {
                Some(result) => result,
                None => self.call(
                    "searchrawtransactions",
                    search_page_params(address, fetched),
                ),
            };
            let value = match result {
                Ok(value) => value,
                Err(e) if is_no_tx_info(&e) => return Ok(txs),
                Err(e) => return Err(e),
            };
            let returned = value
                .as_array()
                .ok_or_else(|| {
                    anyhow!(
                        "searchrawtransactions {address}: expected an array result, got {}",
                        json_kind(&value)
                    )
                })?
                .len();
            txs.extend(self.parse_search_result(script, value)?);
            fetched += returned;
            pages += 1;
            // btcd returns exactly `count` entries whenever more are available, so a short page
            // is the end of the address's history.
            if returned < SEARCH_PAGE_SIZE {
                return Ok(txs);
            }
            if pages >= max_pages {
                return Err(anyhow!(
                    "searchrawtransactions {address}: {max_pages} full pages / {fetched} transactions \
                     and possibly more; refusing to return a truncated UTXO view"
                ));
            }
        }
    }

    /// Batched [`Self::search_txs_for_script`]. Results are index-aligned with `scripts`; a script
    /// that cannot be encoded as an address, whose call fails, or whose batch failed to be served
    /// keeps the per-script error (callers treat that as an empty set, as before).
    ///
    /// The first page of every script travels in one batch; a never-used address answers `-5`
    /// inside that batch and becomes an empty result for its own slot, leaving the other slots
    /// untouched. Only scripts with a full first page are paged further, serially.
    pub fn search_txs_for_scripts(&self, scripts: &[ScriptBuf]) -> Vec<Result<Vec<AddrTx>>> {
        let mut slots: Vec<Option<Result<Vec<AddrTx>>>> = scripts.iter().map(|_| None).collect();
        let mut pending: Vec<(usize, String)> = Vec::with_capacity(scripts.len());
        for (i, script) in scripts.iter().enumerate() {
            match Address::from_script(script, self.network) {
                Ok(address) => pending.push((i, address.to_string())),
                Err(_) => {
                    slots[i] = Some(Err(anyhow!("script not an address for network")));
                }
            }
        }
        for chunk in pending.chunks(SEARCH_BATCH) {
            let calls: Vec<(&str, serde_json::Value)> = chunk
                .iter()
                .map(|(_, address)| ("searchrawtransactions", search_page_params(address, 0)))
                .collect();
            match self.call_batch(&calls) {
                Ok(results) => {
                    for ((index, address), result) in chunk.iter().zip(results) {
                        slots[*index] = Some(self.collect_search_pages(
                            &scripts[*index],
                            address,
                            result.map_err(anyhow::Error::new),
                            SEARCH_MAX_PAGES,
                        ));
                    }
                }
                Err(_) => {
                    for (index, _) in chunk {
                        slots[*index] = Some(self.search_txs_for_script(&scripts[*index]));
                    }
                }
            }
        }
        slots
            .into_iter()
            .map(|slot| {
                slot.unwrap_or_else(|| Err(anyhow!("searchrawtransactions: no reply for script")))
            })
            .collect()
    }

    /// Parse one `searchrawtransactions` reply page.
    ///
    /// Every structural field the UTXO view depends on is required: a missing or malformed txid,
    /// output index or scriptPubKey is an **error**, never skipped. Skipping an unparsable entry
    /// would silently drop a live UTXO, mark the reply complete, and let `sync` irreversibly
    /// demote a `Minted` seal to `Consumed`.
    fn parse_search_result(
        &self,
        script: &ScriptBuf,
        res: serde_json::Value,
    ) -> Result<Vec<AddrTx>> {
        let arr = res.as_array().ok_or_else(|| {
            anyhow!(
                "searchrawtransactions: expected an array result, got {}",
                json_kind(&res)
            )
        })?;
        let mut out = Vec::with_capacity(arr.len());
        for (idx, item) in arr.iter().enumerate() {
            if !item.is_object() {
                anyhow::bail!(
                    "searchrawtransactions: entry {idx} is {}, expected an object",
                    json_kind(item)
                );
            }
            let txid_str = item.get("txid").and_then(|v| v.as_str()).ok_or_else(|| {
                anyhow!("searchrawtransactions: entry {idx} is missing a string txid")
            })?;
            let txid = Txid::from_str(txid_str).map_err(|e| {
                anyhow!("searchrawtransactions: entry {idx} has an invalid txid {txid_str:?}: {e}")
            })?;
            let confirmations = match item.get("confirmations") {
                None | Some(serde_json::Value::Null) => 0,
                Some(v) => v.as_i64().ok_or_else(|| {
                    anyhow!(
                        "searchrawtransactions: entry {idx} ({txid}) has an invalid confirmations value"
                    )
                })?,
            };
            let vouts = item.get("vout").and_then(|v| v.as_array()).ok_or_else(|| {
                anyhow!("searchrawtransactions: entry {idx} ({txid}) is missing a vout array")
            })?;
            let mut outputs = Vec::new();
            for (vout_idx, vo) in vouts.iter().enumerate() {
                if !vo.is_object() {
                    anyhow::bail!(
                        "searchrawtransactions: entry {idx} ({txid}) vout[{vout_idx}] is {}, expected an object",
                        json_kind(vo)
                    );
                }
                let n_raw = vo.get("n").and_then(|v| v.as_u64()).ok_or_else(|| {
                    anyhow!(
                        "searchrawtransactions: entry {idx} ({txid}) vout[{vout_idx}] is missing a valid n"
                    )
                })?;
                let n = u32::try_from(n_raw).map_err(|_| {
                    anyhow!(
                        "searchrawtransactions: entry {idx} ({txid}) vout[{vout_idx}] has n={n_raw} out of u32 range"
                    )
                })?;
                let hex = vo
                    .pointer("/scriptPubKey/hex")
                    .and_then(|v| v.as_str())
                    .ok_or_else(|| {
                        anyhow!(
                            "searchrawtransactions: entry {idx} ({txid}) vout[{vout_idx}] is missing scriptPubKey.hex"
                        )
                    })?;
                let bytes = Vec::<u8>::from_hex(hex).map_err(|e| {
                    anyhow!(
                        "searchrawtransactions: entry {idx} ({txid}) vout[{vout_idx}] has invalid scriptPubKey.hex: {e}"
                    )
                })?;
                if bytes == script.as_bytes() {
                    let value_btc = match vo.get("value") {
                        None | Some(serde_json::Value::Null) => 0.0,
                        Some(v) => v.as_f64().ok_or_else(|| {
                            anyhow!(
                                "searchrawtransactions: entry {idx} ({txid}) vout[{vout_idx}] has an invalid value"
                            )
                        })?,
                    };
                    outputs.push((
                        n,
                        TxOutInfo {
                            value: (value_btc * 100_000_000.0).round() as u64,
                            script_pubkey: ScriptBuf::from_bytes(bytes),
                            confirmations: confirmations.max(0) as u64,
                        },
                    ));
                }
            }
            out.push(AddrTx {
                txid,
                confirmations,
                outputs,
            });
        }
        Ok(out)
    }
}

fn json_kind(value: &serde_json::Value) -> &'static str {
    match value {
        serde_json::Value::Null => "null",
        serde_json::Value::Bool(_) => "a boolean",
        serde_json::Value::Number(_) => "a number",
        serde_json::Value::String(_) => "a string",
        serde_json::Value::Array(_) => "an array",
        serde_json::Value::Object(_) => "an object",
    }
}

/// JSON-RPC batch size for `searchrawtransactions`. A response can carry `SEARCH_PAGE_SIZE` txs
/// per script, so the cap bounds peak memory (round-trips are already ~one per chunk).
const SEARCH_BATCH: usize = 64;
/// `gettxout` replies are tiny; the chunk cap only exists to bound request/response size.
const TXOUT_BATCH: usize = 1_000;
/// Entries per `searchrawtransactions` page (btcd's own default). A full page means "there may be
/// more"; a short page is the end of the address's history.
const SEARCH_PAGE_SIZE: usize = 100;
/// Paging bound: 500 pages = 50,000 txs for a single script. Reaching it is an error, not a
/// truncated result (see [`BtcdRpc::collect_search_pages`]).
const SEARCH_MAX_PAGES: usize = 500;

/// One page of `searchrawtransactions`, with **every** parameter explicit.
///
/// btcd (v0.24.3 `rpcserver.go`, `handleSearchRawTransactions`) defines the positional parameters
/// as `["address", verbose, skip, count, vinextra, reverse]` with defaults `1 / 0 / 100 / 0 / false`:
///
/// * `verbose = 1` — JSON tx objects (`txid`, `confirmations`, `vout[].n`, `scriptPubKey.hex`);
///   `verbose = 0` would return raw hex the parser cannot use.
/// * `skip` / `count` — paging offset and page size, applied in the selected order. `count = 0`
///   returns `null` (no results), so the page size is always positive.
/// * `vinextra = 0` — no `prevout` enrichment on inputs (smaller replies; needs no txindex).
/// * `reverse = true` — mempool txs first, then confirmed entries newest-first (btcd walks the
///   address-index levels from newest to oldest). With the default `false` btcd pages
///   oldest-first, so a count-limited reply can contain only ancient history and omit the newest
///   outputs that hold the spendable UTXOs.
///
/// `skip` is relative to that order; with `reverse = true` it counts from the newest entry. btcd
/// answers `-5` when `skip` is past the last entry, which is how the pager detects the end.
fn search_page_params(address: &str, skip: usize) -> serde_json::Value {
    serde_json::json!([address, 1, skip, SEARCH_PAGE_SIZE, 0, true])
}

fn txout_params(outpoint: &OutPoint) -> serde_json::Value {
    serde_json::json!([outpoint.txid.to_string(), outpoint.vout])
}

fn parse_txout(res: serde_json::Value) -> Result<Option<TxOutInfo>> {
    if res.is_null() {
        return Ok(None);
    }
    let value_btc = res
        .get("value")
        .and_then(|v| v.as_f64())
        .ok_or_else(|| anyhow!("gettxout: no value"))?;
    let script_hex = res
        .pointer("/scriptPubKey/hex")
        .and_then(|v| v.as_str())
        .ok_or_else(|| anyhow!("gettxout: no scriptPubKey.hex"))?;
    let confirmations = res
        .get("confirmations")
        .and_then(|v| v.as_u64())
        .unwrap_or(0);
    let script_bytes = Vec::<u8>::from_hex(script_hex).context("gettxout script hex")?;
    Ok(Some(TxOutInfo {
        value: (value_btc * 100_000_000.0).round() as u64,
        script_pubkey: ScriptBuf::from_bytes(script_bytes),
        confirmations,
    }))
}

#[cfg(test)]
mod tests {
    //! Unit tests for the two discovery defects (#122):
    //! * one `-5` ("no information about address") item must not poison a batch;
    //! * `searchrawtransactions` must page newest-first, so the newest UTXOs are always found.
    //!
    //! The crate's integration tests have a mock node in `tests/common`, which is not compiled
    //! into the library's unit tests. This is the smallest equivalent seam: a local HTTP listener
    //! speaking the same JSON-RPC shapes, pointed at through the public `BtcdRpc::connect`.

    use super::*;
    use bitcoin::hashes::Hash;
    use bitcoin::hex::{Case, DisplayHex};
    use serde_json::{json, Value};
    use std::collections::HashMap;
    use std::io::{BufRead, BufReader, Read, Write};
    use std::net::{TcpListener, TcpStream};
    use std::sync::{Arc, Mutex};

    struct MockState {
        /// address -> `searchrawtransactions` entries in btcd's `reverse=false` (oldest-first)
        /// order; the mock applies `reverse`/`skip`/`count` like btcd does.
        entries: HashMap<String, Vec<Value>>,
        /// address -> JSON-RPC error object served for it (any request).
        errors: HashMap<String, Value>,
        /// address -> raw `result` override (malformed replies for parser tests).
        raw_results: HashMap<String, Value>,
        /// Ignore `skip` and always return a full first page (drives the page cap).
        always_full: bool,
        http_requests: usize,
        calls: Vec<(String, Value)>,
    }

    impl MockState {
        fn new() -> Self {
            Self {
                entries: HashMap::new(),
                errors: HashMap::new(),
                raw_results: HashMap::new(),
                always_full: false,
                http_requests: 0,
                calls: Vec::new(),
            }
        }

        fn calls_of(&self, method: &str) -> Vec<&Value> {
            self.calls
                .iter()
                .filter(|(m, _)| m == method)
                .map(|(_, p)| p)
                .collect()
        }
    }

    fn test_script(seed: u8) -> ScriptBuf {
        let secp = bitcoin::secp256k1::Secp256k1::new();
        let sk = bitcoin::secp256k1::SecretKey::from_slice(&[seed; 32]).unwrap();
        let pk = bitcoin::CompressedPublicKey(bitcoin::secp256k1::PublicKey::from_secret_key(
            &secp, &sk,
        ));
        Address::p2wpkh(&pk, Network::Regtest).script_pubkey()
    }

    fn address_of(script: &ScriptBuf) -> String {
        Address::from_script(script, Network::Regtest)
            .unwrap()
            .to_string()
    }

    fn test_txid(i: u32) -> Txid {
        let mut bytes = [0u8; 32];
        bytes[..4].copy_from_slice(&i.to_le_bytes());
        Txid::from_byte_array(bytes)
    }

    fn tx_entry(txid: Txid, script: &ScriptBuf, value_sat: u64) -> Value {
        json!({
            "txid": txid.to_string(),
            "confirmations": 6,
            "vout": [{
                "n": 0,
                "value": value_sat as f64 / 100_000_000.0,
                "scriptPubKey": {"hex": script.as_bytes().to_hex_string(Case::Lower)},
            }],
        })
    }

    fn respond(state: &Arc<Mutex<MockState>>, req: &Value) -> Value {
        let method = req.get("method").and_then(|m| m.as_str()).unwrap_or("");
        let params = req.get("params").cloned().unwrap_or_else(|| json!([]));
        let id = req.get("id").cloned().unwrap_or_else(|| json!(1));
        let mut s = state.lock().unwrap();
        s.calls.push((method.to_string(), params.clone()));
        let (result, error) = if method != "searchrawtransactions" {
            (
                Value::Null,
                json!({"code": -32601, "message": "method not found"}),
            )
        } else {
            let address = params.get(0).and_then(|v| v.as_str()).unwrap_or("");
            if let Some(err) = s.errors.get(address) {
                (Value::Null, err.clone())
            } else if let Some(raw) = s.raw_results.get(address) {
                (raw.clone(), Value::Null)
            } else {
                let skip = params.get(2).and_then(|v| v.as_u64()).unwrap_or(0) as usize;
                let count = params.get(3).and_then(|v| v.as_u64()).unwrap_or(100) as usize;
                let reverse = params.get(5).and_then(|v| v.as_bool()).unwrap_or(false);
                let mut entries = s.entries.get(address).cloned().unwrap_or_default();
                if reverse {
                    entries.reverse();
                }
                let page: Vec<Value> = if s.always_full {
                    entries.iter().take(count).cloned().collect()
                } else {
                    entries.into_iter().skip(skip).take(count).collect()
                };
                if page.is_empty() {
                    // btcd `ErrRPCNoTxInfo`: never used, or `skip` past the last entry.
                    (
                        Value::Null,
                        json!({"code": -5, "message": "No information available about address"}),
                    )
                } else {
                    (Value::Array(page), Value::Null)
                }
            }
        };
        json!({"result": result, "error": error, "id": id})
    }

    fn serve(stream: TcpStream, state: Arc<Mutex<MockState>>) {
        let mut reader = BufReader::new(stream.try_clone().unwrap());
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
            if let Some(v) = header.strip_prefix("content-length:") {
                len = v.trim().parse().unwrap_or(0);
            }
        }
        let mut body = vec![0u8; len];
        if len > 0 && reader.read_exact(&mut body).is_err() {
            return;
        }
        let Ok(req) = serde_json::from_slice::<Value>(&body) else {
            return;
        };
        state.lock().unwrap().http_requests += 1;
        let response = match req.as_array() {
            Some(batch) => Value::Array(batch.iter().map(|r| respond(&state, r)).collect()),
            None => respond(&state, &req),
        };
        let text = response.to_string();
        let response = format!(
            "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{text}",
            text.len()
        );
        let mut stream = stream;
        let _ = stream.write_all(response.as_bytes());
        let _ = stream.flush();
    }

    fn mock_rpc(state: &Arc<Mutex<MockState>>) -> BtcdRpc {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let host = listener.local_addr().unwrap().to_string();
        let state = state.clone();
        std::thread::spawn(move || {
            for stream in listener.incoming() {
                let Ok(stream) = stream else { continue };
                let state = state.clone();
                std::thread::spawn(move || serve(stream, state));
            }
        });
        BtcdRpc::connect(&host, "", "", None, Network::Regtest).unwrap()
    }

    /// A batch with one never-used (-5) address and one genuinely failing address must still
    /// return the valid items from the same single round trip: no per-item serial fallback.
    #[test]
    fn batch_minus_five_is_empty_and_does_not_poison_other_items() {
        let script_a = test_script(0x11);
        let script_b = test_script(0x22);
        let script_unused = test_script(0x33);
        let script_bad = test_script(0x44);

        let mut state = MockState::new();
        state.entries.insert(
            address_of(&script_a),
            vec![tx_entry(test_txid(1), &script_a, 25_000)],
        );
        state.entries.insert(
            address_of(&script_b),
            vec![tx_entry(test_txid(2), &script_b, 30_000)],
        );
        state.errors.insert(
            address_of(&script_bad),
            json!({"code": -32601, "message": "boom"}),
        );
        let state = Arc::new(Mutex::new(state));
        let rpc = mock_rpc(&state);

        let results = rpc.search_txs_for_scripts(&[script_a, script_b, script_unused, script_bad]);

        assert_eq!(results.len(), 4);
        match &results[0] {
            Ok(txs) => {
                assert_eq!(txs.len(), 1);
                assert_eq!(txs[0].txid, test_txid(1));
            }
            Err(e) => panic!("valid item A failed: {e:#}"),
        }
        match &results[1] {
            Ok(txs) => {
                assert_eq!(txs.len(), 1);
                assert_eq!(txs[0].txid, test_txid(2));
            }
            Err(e) => panic!("valid item B failed: {e:#}"),
        }
        assert!(
            matches!(&results[2], Ok(txs) if txs.is_empty()),
            "-5 must be an empty result, not an error: {:?}",
            results[2]
        );
        assert!(
            results[3].is_err(),
            "a genuinely failed item must stay an error"
        );

        let s = state.lock().unwrap();
        assert_eq!(
            s.http_requests, 1,
            "all four items must travel in one batch round trip (no serial fallback): {:?}",
            s.calls
        );
        let searches = s.calls_of("searchrawtransactions");
        assert_eq!(searches.len(), 4);
        for params in searches {
            // Every batched search must ask for the newest-first page explicitly; the btcd
            // defaults (count=100, reverse=false) are what hid the newest UTXOs.
            assert_eq!(params[1], json!(1), "verbose");
            assert_eq!(params[2], json!(0), "skip");
            assert_eq!(params[3], json!(SEARCH_PAGE_SIZE), "count");
            assert_eq!(params[4], json!(0), "vinextra");
            assert_eq!(params[5], json!(true), "reverse");
        }
    }

    /// `-5` on a single-call (non-batched) search is an empty history, not an error.
    #[test]
    fn single_search_on_never_used_address_is_empty() {
        let script = test_script(0x55);
        let state = Arc::new(Mutex::new(MockState::new()));
        let rpc = mock_rpc(&state);

        let txs = rpc.search_txs_for_script(&script).unwrap();
        assert!(txs.is_empty());
        assert_eq!(state.lock().unwrap().calls.len(), 1);
    }

    /// More than one page of history: the newest tx (which carries the spendable output) is
    /// discovered, and the walk covers both pages newest-first.
    #[test]
    fn paging_discovers_the_newest_utxo_beyond_the_first_page() {
        const HISTORY: usize = SEARCH_PAGE_SIZE + 30;
        let script = test_script(0x66);
        let address = address_of(&script);

        // Oldest-first, like btcd's address index; the newest tx is last.
        let mut entries: Vec<Value> = (0..HISTORY)
            .map(|i| tx_entry(test_txid(i as u32 + 1), &script, 0))
            .collect();
        let newest = test_txid(HISTORY as u32);
        entries[HISTORY - 1] = tx_entry(newest, &script, 42_000);

        let mut state = MockState::new();
        state.entries.insert(address.clone(), entries);
        let state = Arc::new(Mutex::new(state));
        let rpc = mock_rpc(&state);

        let txs = rpc.search_txs_for_script(&script).unwrap();
        assert_eq!(
            txs.len(),
            HISTORY,
            "paging must return every historical tx, not just the first page"
        );
        assert_eq!(
            txs[0].txid, newest,
            "reverse=true must put the newest tx first"
        );
        let newest_outputs = &txs[0].outputs;
        assert_eq!(newest_outputs.len(), 1);
        assert_eq!(
            newest_outputs[0].1.value, 42_000,
            "the newest tx's spendable output must be discovered"
        );

        let s = state.lock().unwrap();
        assert_eq!(s.http_requests, 2, "two pages = two round trips");
        let searches = s.calls_of("searchrawtransactions");
        assert_eq!(searches.len(), 2);
        assert_eq!(searches[0][2], json!(0), "first page skip");
        assert_eq!(
            searches[1][2],
            json!(SEARCH_PAGE_SIZE),
            "second page skip advances by the first page size"
        );
        for params in searches {
            assert_eq!(params[3], json!(SEARCH_PAGE_SIZE));
            assert_eq!(params[5], json!(true));
        }
    }

    /// An exact page-size multiple of history ends with btcd's `-5` ("skip past the end"); that
    /// must terminate the walk normally rather than error.
    #[test]
    fn exact_page_multiple_terminates_on_minus_five() {
        const HISTORY: usize = SEARCH_PAGE_SIZE;
        let script = test_script(0x77);
        let address = address_of(&script);
        let entries: Vec<Value> = (0..HISTORY)
            .map(|i| tx_entry(test_txid(i as u32 + 1), &script, 1_000))
            .collect();

        let mut state = MockState::new();
        state.entries.insert(address, entries);
        let state = Arc::new(Mutex::new(state));
        let rpc = mock_rpc(&state);

        let txs = rpc.search_txs_for_script(&script).unwrap();
        assert_eq!(txs.len(), HISTORY);
        assert_eq!(
            state
                .lock()
                .unwrap()
                .calls_of("searchrawtransactions")
                .len(),
            2,
            "a full first page triggers one follow-up page, which answers -5"
        );
    }

    /// If the node keeps returning full pages past the bound, the walk fails loudly instead of
    /// returning a truncated (possibly UTXO-missing) view.
    #[test]
    fn paging_cap_is_a_clear_error_not_a_truncated_result() {
        let script = test_script(0x88);
        let address = address_of(&script);
        let entries: Vec<Value> = (0..SEARCH_PAGE_SIZE)
            .map(|i| tx_entry(test_txid(i as u32 + 1), &script, 0))
            .collect();

        let mut state = MockState::new();
        state.entries.insert(address.clone(), entries);
        state.always_full = true; // ignore `skip`: a node that never reaches the end
        let state = Arc::new(Mutex::new(state));
        let rpc = mock_rpc(&state);

        let first = rpc
            .call("searchrawtransactions", search_page_params(&address, 0))
            .unwrap();
        let err = rpc
            .collect_search_pages(&script, &address, Ok(first), 3)
            .unwrap_err();
        let msg = format!("{err:#}");
        assert!(
            msg.contains("3 full pages") && msg.contains("truncated"),
            "the cap must produce a clear error, got: {msg}"
        );
        assert_eq!(
            state
                .lock()
                .unwrap()
                .calls_of("searchrawtransactions")
                .len(),
            3,
            "the walk must stop at the bound instead of looping"
        );
    }
    fn assert_malformed_rejected(name: &str, result: Value) {
        let script = test_script(0x99);
        let address = address_of(&script);
        let mut state = MockState::new();
        state.raw_results.insert(address, result);
        let state = Arc::new(Mutex::new(state));
        let rpc = mock_rpc(&state);
        let err = rpc
            .search_txs_for_script(&script)
            .expect_err(&format!("{name}: malformed reply must fail"));
        assert!(
            !format!("{err:#}").is_empty(),
            "{name}: error must carry a reason"
        );
        let slots = rpc.search_txs_for_scripts(&[script]);
        assert!(
            matches!(slots.as_slice(), [Err(_)]),
            "{name}: batched path must surface the same error"
        );
    }

    #[test]
    fn malformed_search_results_are_errors_not_silently_skipped() {
        let script = test_script(0x99);
        let hex = script.as_bytes().to_hex_string(Case::Lower);
        let good_txid = test_txid(7).to_string();
        assert_malformed_rejected("non-array result", json!({"unexpected": "object"}));
        assert_malformed_rejected("null result", Value::Null);
        assert_malformed_rejected("entry not an object", json!(["not-an-object"]));
        assert_malformed_rejected(
            "missing txid",
            json!([{
                "confirmations": 1,
                "vout": [{"n": 0, "value": 0.00001, "scriptPubKey": {"hex": hex}}],
            }]),
        );
        assert_malformed_rejected(
            "invalid txid",
            json!([{
                "txid": "not-a-txid",
                "confirmations": 1,
                "vout": [{"n": 0, "value": 0.00001, "scriptPubKey": {"hex": hex}}],
            }]),
        );
        assert_malformed_rejected(
            "missing vout n",
            json!([{
                "txid": good_txid,
                "confirmations": 1,
                "vout": [{"value": 0.00001, "scriptPubKey": {"hex": hex}}],
            }]),
        );
        assert_malformed_rejected(
            "invalid vout n",
            json!([{
                "txid": good_txid,
                "confirmations": 1,
                "vout": [{"n": "0", "value": 0.00001, "scriptPubKey": {"hex": hex}}],
            }]),
        );
        assert_malformed_rejected(
            "vout n out of range",
            json!([{
                "txid": good_txid,
                "confirmations": 1,
                "vout": [{"n": u32::MAX as u64 + 1, "value": 0.00001, "scriptPubKey": {"hex": hex}}],
            }]),
        );
        assert_malformed_rejected(
            "missing scriptPubKey.hex",
            json!([{
                "txid": good_txid,
                "confirmations": 1,
                "vout": [{"n": 0, "value": 0.00001, "scriptPubKey": {}}],
            }]),
        );
        assert_malformed_rejected(
            "bad scriptPubKey hex",
            json!([{
                "txid": good_txid,
                "confirmations": 1,
                "vout": [{"n": 0, "value": 0.00001, "scriptPubKey": {"hex": "zz"}}],
            }]),
        );
        assert_malformed_rejected(
            "missing vout array",
            json!([{"txid": good_txid, "confirmations": 1}]),
        );
        assert_malformed_rejected(
            "malformed non-matching vout",
            json!([{
                "txid": good_txid,
                "confirmations": 1,
                "vout": [
                    {"n": 0, "value": 0.00001, "scriptPubKey": {"hex": hex}},
                    {"n": 1, "value": 0.00001, "scriptPubKey": {"hex": "not-hex"}},
                ],
            }]),
        );
    }
}
