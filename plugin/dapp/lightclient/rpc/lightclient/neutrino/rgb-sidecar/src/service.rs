//! tonic gRPC service — implements every RPC of `proto/rgb_sidecar.proto`.
//!
//! All state mutations are serialised through a single `tokio::sync::Mutex<RgbEngine>`; the
//! engine holds no private keys (TSS signs externally).

use std::str::FromStr;
use std::sync::Arc;

use bitcoin::consensus::Decodable;
use bitcoin::psbt::Psbt;
use bitcoin::{OutPoint, ScriptBuf};
use tokio::sync::Mutex;
use tonic::{Request, Response, Status};

use crate::engine::{
    AnchorPending, ConsignmentInspection, ConsignmentRejected, DepositScriptRequest,
    FeeInputCandidate, FeeInputsInsufficient, NotEnoughSeals, NotForReceive, PermanentError,
    RgbEngine,
};
use crate::pb::rgb_sidecar_server::RgbSidecar;
use crate::pb::*;
use crate::validator::ValidatorEngine;

pub struct RgbSidecarService {
    engine: Arc<Mutex<RgbEngine>>,
}

impl RgbSidecarService {
    /// Shared engine handle (used by the test-sim HTTP driver in the same process).
    pub fn engine_handle(&self) -> Arc<Mutex<RgbEngine>> {
        self.engine.clone()
    }

    pub fn new(engine: RgbEngine) -> Self {
        Self {
            engine: Arc::new(Mutex::new(engine)),
        }
    }
}

/// Map an engine error to a gRPC status. Errors that no retry can fix are reported as
/// `FAILED_PRECONDITION` — the Go bridge keys on that code to stop retrying a withdrawal that can
/// never succeed (see `engine::PermanentError`) instead of retrying it once per second forever.
fn err(e: anyhow::Error) -> Status {
    match e.downcast::<PermanentError>() {
        Ok(p) => Status::failed_precondition(p.0),
        Err(e) => Status::internal(format!("{e}")),
    }
}

/// The status-code contract of `BuildWithdrawal`.
///
/// A stable mapping the Go bridge keys on:
///   - `FAILED_PRECONDITION`: [`PermanentError`] — retrying can never succeed (asset gone, contract
///     re-issued, ...). The bridge stops retrying the withdrawal.
///   - `RESOURCE_EXHAUSTED`: [`FeeInputsInsufficient`] — the seal's BTC plus the bridge-supplied
///     fee-input candidates cannot cover recipient dust + fee. **Retryable**: the bridge reserves
///     more candidates and tries again. The sidecar never fills the gap by selecting a main-pool
///     UTXO itself, so this is the only signal that the reservation was too small.
///   - anything else: `INTERNAL` (infrastructure / unexpected), retryable.
fn build_withdrawal_status(e: anyhow::Error) -> Status {
    match e.downcast::<FeeInputsInsufficient>() {
        Ok(p) => Status::resource_exhausted(p.0),
        Err(e) => err(e),
    }
}

/// The status-code contract of `BuildConsolidation`.
///
/// `NotEnoughSeals` means the request cannot be satisfied (an explicit seal set with fewer than
/// two minted seals, or a seal that does not belong to the asset) — retrying the same request can
/// never succeed, so it maps to `FAILED_PRECONDITION` like other permanent errors. A fee-input
/// gap stays retryable (`RESOURCE_EXHAUSTED`). The threshold path itself does not use this error:
/// "below threshold" is an empty response.
fn consolidation_status(e: anyhow::Error) -> Status {
    match e.downcast::<NotEnoughSeals>() {
        Ok(n) => Status::failed_precondition(n.0),
        Err(e) => build_withdrawal_status(e),
    }
}

/// Parse the wire fee-input candidates (authoritative outpoint/script/value).
fn parse_fee_candidates(
    candidates: &[crate::pb::FeeInputCandidate],
) -> Result<Vec<FeeInputCandidate>, Status> {
    let mut out = Vec::with_capacity(candidates.len());
    for c in candidates {
        let outpoint = OutPoint::from_str(&c.outpoint).map_err(|e| {
            Status::invalid_argument(format!(
                "bad fee-input candidate outpoint {:?}: {e}",
                c.outpoint
            ))
        })?;
        out.push(FeeInputCandidate {
            outpoint,
            value: c.amount,
            script_pubkey: ScriptBuf::from_bytes(c.script_pub_key.clone()),
        });
    }
    Ok(out)
}

/// The status-code contract of `ProvideConsignment` (see `proto/rgb_sidecar.proto`).
///
/// The bridge keys its ACK decision on the code alone, so this mapping is the protocol:
///   - `FAILED_PRECONDITION`: the bytes do not settle the hinted receive. Address-based invoices
///     share one `recipient_id`, so this is a normal result for a stale consumer — skip, no ACK.
///   - `INVALID_ARGUMENT`: the sidecar affirmatively rejected the bytes — ACK false.
///   - `UNAVAILABLE`: the consignment's anchor transaction is not confirmed in the active chain
///     yet (mempool/unknown). Retryable — the bridge does not ACK and polls again.
///   - anything else (`INTERNAL`, transport codes): infrastructure, retry without an ACK.
///
/// `PermanentError` also maps to `FAILED_PRECONDITION` through [`err`]; `provide_consignment`
/// never produces it today (it is an `adopt`/`build_withdrawal` error), and the bridge's
/// no-ACK-on-`FAILED_PRECONDITION` handling is harmless if that ever changes.
fn provide_consignment_status(e: anyhow::Error) -> Status {
    let e = match e.downcast::<NotForReceive>() {
        Ok(r) => return Status::failed_precondition(r.0),
        Err(e) => e,
    };
    let e = match e.downcast::<AnchorPending>() {
        Ok(p) => return Status::unavailable(p.0),
        Err(e) => e,
    };
    match e.downcast::<ConsignmentRejected>() {
        Ok(r) => Status::invalid_argument(r.0),
        Err(e) => err(e),
    }
}

/// Sentinel for "this contract does not declare its precision" in `AssetInfo.precision`.
///
/// `AssetInfo.precision` is a proto3 `uint32`, which has **no field presence**: an omitted field
/// and an explicit `0` are the same bytes on the wire. `0` is a legitimate precision (an
/// indivisible asset), so absent-with-a-zero cannot be used to mean "unknown" — hence a sentinel
/// outside the precision space. Any decimal count a real contract can declare is well below this
/// (RGB's `Precision` tops out at `Atto` = 18, and the bridge's own `MaxPrecision` is 8), so the
/// value cannot be mistaken for a precision.
///
/// **This is a shared convention, not a local one**: the Go bridge's `rgb20.PrecisionUnknown`
/// must be the same value (`math.MaxUint32`), and `proto/rgb_sidecar.proto` documents it on
/// `AssetInfo.precision`. `unknown_precision_cannot_collide_with_a_real_one` pins the invariant
/// that the sentinel is outside the real range — if RGB ever grows past it, that test fails
/// instead of a contract silently reporting "unknown".
pub const PRECISION_UNKNOWN: u32 = u32::MAX;

/// The wire view of a registered asset.
///
/// A `None` precision (the contract declares none — see `RgbEngine::describe_contract`) travels
/// as [`PRECISION_UNKNOWN`], never as `0`: the bridge fails closed on the sentinel and would
/// silently scale amounts by `10^0` on a zero.
fn asset_info(a: crate::ledger::AssetRec) -> AssetInfo {
    AssetInfo {
        asset_id: a.asset_id,
        asset_symbol: a.symbol,
        schema: a.schema,
        schema_id: a.schema_id,
        precision: a.precision.map(u32::from).unwrap_or(PRECISION_UNKNOWN),
    }
}

/// Wire form of a PSBT (C3).
///
/// The per-input **scriptCode rides inside these bytes**: `build_transfer` writes each input's own
/// `witness_utxo.script_pubkey` plus, for native P2WSH inputs, `PSBT_IN_WITNESS_SCRIPT` with that
/// input's witnessScript. That is why the gRPC contract needs no per-input script field — the
/// sidecar hands the TSS signers one opaque PSBT and the signers read each input's scriptCode from
/// it (BIP143 is defined per input, so a tx may mix main-pool P2WPKH and user P2WSH inputs).
/// The same holds in reverse: `finalize_withdrawal` consumes the signed PSBT unchanged and only
/// calls `extract_tx()` on it.
fn psbt_to_bytes(psbt: &Psbt) -> Vec<u8> {
    psbt.serialize()
}

/// watch 集登记的可观测性：只打"变了多少"，不打全量（1e4 条会把日志淹掉）。
fn log_registered(entries: &[DepositScriptRequest], accepted: u32, total: usize) {
    if accepted > 0 || entries.is_empty() {
        eprintln!(
            "deposit scripts registered: pushed={} accepted={} total={}",
            entries.len(),
            accepted,
            total
        );
    }
}

fn psbt_from_bytes(bytes: &[u8]) -> Result<Psbt, Status> {
    bitcoin::psbt::Psbt::deserialize(bytes)
        .map_err(|e| Status::invalid_argument(format!("bad PSBT: {e}")))
}

/// The wire form of a parsed invoice. Stateless, shared by both sidecar profiles.
fn parsed_invoice_response(invoice: &str) -> Result<ParsedInvoiceResponse, Status> {
    let parsed = crate::invoice::parse_invoice(invoice)
        .map_err(|e| Status::invalid_argument(format!("{e}")))?;
    Ok(ParsedInvoiceResponse {
        contract_id: parsed
            .contract_id
            .map(|id| id.to_string())
            .unwrap_or_default(),
        schema_id: parsed
            .schema_id
            .map(|id| id.to_string())
            .unwrap_or_default(),
        amount: parsed.amount.map(|a| a.value() as i64).unwrap_or_default(),
        witness_script: parsed
            .witness_script
            .map(|script| script.to_bytes())
            .unwrap_or_default(),
        secret_seal: parsed
            .secret_seal
            .map(|seal| seal.to_string())
            .unwrap_or_default(),
        transports: parsed.transports,
        expiry: parsed.expiry.unwrap_or_default(),
        assignment_name: parsed.assignment_name.unwrap_or_default(),
        recipient_id: crate::invoice::recipient_id(invoice)
            .map_err(|e| Status::invalid_argument(format!("{e}")))?,
    })
}

/// The wire form of a consignment inspection. Shared by both sidecar profiles so the two cannot
/// diverge in what they report.
fn validation_response(insp: ConsignmentInspection, synced_height: u64) -> ConsignmentValidation {
    ConsignmentValidation {
        valid: insp.valid,
        error_message: insp.error.unwrap_or_default(),
        amount: insp.recipient_amount,
        asset_id: insp.asset_id,
        closed_seals: insp.closed_seals,
        opened_seals: insp
            .opened_seals
            .into_iter()
            .map(|o| OpenedSeal {
                outpoint: o.outpoint,
                amount: o.amount,
                asset_id: o.asset_id,
            })
            .collect(),
        recipient_seal: insp.recipient_seal.unwrap_or_default(),
        synced_height,
        recipient_seal_script: insp.recipient_seal_script.unwrap_or_default(),
    }
}

#[tonic::async_trait]
impl RgbSidecar for RgbSidecarService {
    async fn create_receive(
        &self,
        request: Request<CreateReceiveRequest>,
    ) -> Result<Response<ReceiveData>, Status> {
        let req = request.into_inner();
        if req.amount <= 0 {
            return Err(Status::invalid_argument(format!(
                "create_receive: amount must be positive, got {}",
                req.amount
            )));
        }
        // RGB20 deposits must name the user's per-user RGB seal script. The invoice's beneficiary
        // is exactly this script; accepting an empty or non-P2WSH value would hand out an invoice
        // the chain can never bind to DeriveRgbSealPkScript, so fail closed here.
        if req.seal_script.is_empty() {
            return Err(Status::invalid_argument(
                "create_receive: seal_script is required for RGB20 receives (the per-user RGB seal \
                 P2WSH program, 34 bytes); refusing to fall back to the shared TSS script",
            ));
        }
        let seal_script = ScriptBuf::from_bytes(req.seal_script);
        let bytes = seal_script.as_bytes();
        if bytes.len() != 34 || bytes[0] != 0x00 || bytes[1] != 0x20 {
            return Err(Status::invalid_argument(format!(
                "create_receive: seal_script must be a 34-byte v0 P2WSH program (OP_0 <32-byte sha256>), \
                 got {} bytes",
                bytes.len()
            )));
        }
        let mut engine = self.engine.lock().await;
        let endpoint =
            (!req.transport_endpoint.is_empty()).then_some(req.transport_endpoint.as_str());
        let created = engine
            .create_receive_with_min_confirmations(
                &req.asset_symbol,
                req.amount,
                endpoint,
                Some(&seal_script),
                req.min_confirmations,
            )
            .map_err(err)?;
        Ok(Response::new(ReceiveData {
            invoice: created.invoice,
            receive_id: created.receive_id,
            seal_script: created.seal_script,
            recipient_id: created.recipient_id,
        }))
    }

    async fn provide_consignment(
        &self,
        request: Request<ProvideConsignmentRequest>,
    ) -> Result<Response<TransferState>, Status> {
        let req = request.into_inner();
        let mut engine = self.engine.lock().await;
        let hint = if req.receive_id_hint.is_empty() {
            None
        } else {
            Some(req.receive_id_hint.as_str())
        };
        let rec = engine
            .provide_consignment(&req.consignment, hint)
            .map_err(provide_consignment_status)?;
        Ok(Response::new(TransferState {
            receive_id: rec.receive_id,
            status: rec.status,
            amount: rec.settled_amount,
            asset_id: rec.asset_id,
            txid: rec.txid,
            vout: rec.vout,
        }))
    }

    async fn list_transfers(
        &self,
        request: Request<ListTransfersRequest>,
    ) -> Result<Response<ListTransfersResponse>, Status> {
        let req = request.into_inner();
        let engine = self.engine.lock().await;
        let transfers = engine
            .ledger
            .receives
            .values()
            .filter(|r| req.asset_symbol.is_empty() || r.asset_symbol == req.asset_symbol)
            .filter(|r| req.status_filter.is_empty() || r.status == req.status_filter)
            .map(|r| TransferState {
                receive_id: r.receive_id.clone(),
                status: r.status.clone(),
                amount: r.settled_amount,
                asset_id: r.asset_id.clone(),
                txid: r.txid.clone(),
                vout: r.vout,
            })
            .collect();
        Ok(Response::new(ListTransfersResponse { transfers }))
    }

    async fn validate_consignment(
        &self,
        request: Request<ValidateConsignmentRequest>,
    ) -> Result<Response<ConsignmentValidation>, Status> {
        let req = request.into_inner();
        let mut engine = self.engine.lock().await;
        // 0 means "not provided" on the wire; when the bridge does provide it, the recipient is
        // matched against this exact amount so a historical bundle cannot answer for the delivery.
        let expected_amount = (req.expected_amount > 0).then_some(req.expected_amount);
        // When the bridge names the expected recipient pkScript (the receive's per-user RGB seal
        // script), pin the opening to it instead of trusting "any registered script of ours".
        let expected_seal_script = (!req.expected_recipient_seal.is_empty())
            .then(|| ScriptBuf::from_bytes(req.expected_recipient_seal));
        let mut insp: ConsignmentInspection = engine
            .validate_consignment(
                &req.consignment,
                expected_amount,
                expected_seal_script.as_ref(),
            )
            .map_err(err)?;
        crate::engine::apply_expected_closed_seals(&mut insp, &req.expected_closed_seals);
        let synced_height = engine.synced_height();
        Ok(Response::new(validation_response(insp, synced_height)))
    }

    async fn sync(&self, request: Request<SyncRequest>) -> Result<Response<SyncResponse>, Status> {
        let _req = request.into_inner();
        let mut engine = self.engine.lock().await;
        let (changed, new_seals) = engine.sync().map_err(err)?;
        Ok(Response::new(SyncResponse { changed, new_seals }))
    }

    async fn list_seals(
        &self,
        request: Request<ListSealsRequest>,
    ) -> Result<Response<ListSealsResponse>, Status> {
        let req = request.into_inner();
        let engine = self.engine.lock().await;
        let seals = engine
            .list_seals(&req.asset_symbol)
            .into_iter()
            .map(|s| SealInfo {
                outpoint: s.outpoint,
                asset_id: s.asset_id,
                asset_symbol: s.asset_symbol,
                amount: s.amount,
                btc_value: s.btc_value,
                maturity_height: s.maturity_height,
                status: s.status.as_str().to_string(),
            })
            .collect();
        Ok(Response::new(ListSealsResponse { seals }))
    }

    async fn get_balance(
        &self,
        request: Request<GetBalanceRequest>,
    ) -> Result<Response<Balance>, Status> {
        let req = request.into_inner();
        let engine = self.engine.lock().await;
        let (settled, pending) = engine.get_balance(&req.asset_symbol);
        Ok(Response::new(Balance { settled, pending }))
    }

    async fn list_assets(
        &self,
        _request: Request<ListAssetsRequest>,
    ) -> Result<Response<ListAssetsResponse>, Status> {
        let engine = self.engine.lock().await;
        let assets = engine.list_assets().into_iter().map(asset_info).collect();
        Ok(Response::new(ListAssetsResponse { assets }))
    }

    async fn adopt_contract(
        &self,
        request: Request<AdoptContractRequest>,
    ) -> Result<Response<AdoptContractResponse>, Status> {
        let req = request.into_inner();
        let mut engine = self.engine.lock().await;
        // Empty string = "no expectation declared"; the same RPC serves a caller that only has
        // the bytes and a caller that knows which contract it means.
        let expected =
            (!req.expected_asset_id.is_empty()).then_some(req.expected_asset_id.as_str());
        let asset = engine
            .adopt_contract(&req.genesis_consignment, &req.symbol, expected)
            .map_err(err)?;
        Ok(Response::new(AdoptContractResponse {
            asset: Some(asset_info(asset)),
        }))
    }

    async fn build_withdrawal(
        &self,
        request: Request<BuildWithdrawalRequest>,
    ) -> Result<Response<BuildWithdrawalResponse>, Status> {
        let req = request.into_inner();
        if req.amount <= 0 {
            return Err(Status::invalid_argument(format!(
                "withdrawal amount must be positive, got {}",
                req.amount
            )));
        }
        if req.chain33_tx_hash.len() != 32 {
            return Err(Status::invalid_argument(format!(
                "chain33_tx_hash must be exactly 32 bytes, got {}",
                req.chain33_tx_hash.len()
            )));
        }
        // The candidate outpoint/script/value are authoritative (BIP143 commits to the prevout
        // value). A malformed outpoint is a caller error, not an internal failure.
        let fee_candidates = parse_fee_candidates(&req.fee_input_candidates)?;
        let mut engine = self.engine.lock().await;
        let outcome = engine
            .build_withdrawal_with_commitment(
                &req.asset_symbol,
                req.amount,
                &req.recipient_invoice,
                &req.change_address,
                req.fee_rate as u64,
                &req.input_seals,
                &fee_candidates,
                &req.chain33_tx_hash,
            )
            .map_err(build_withdrawal_status)?;
        Ok(Response::new(BuildWithdrawalResponse {
            psbt: psbt_to_bytes(&outcome.psbt),
            input_amounts: outcome.input_amounts,
            consignment: outcome.consignment,
            used_fee_inputs: outcome.used_fee_inputs,
        }))
    }

    async fn finalize_withdrawal(
        &self,
        request: Request<FinalizeWithdrawalRequest>,
    ) -> Result<Response<FinalizeWithdrawalResponse>, Status> {
        let req = request.into_inner();
        let mut engine = self.engine.lock().await;
        let psbt = psbt_from_bytes(&req.psbt_signed)?;
        let (txid, recipient_outpoint, change_outpoint) =
            engine.finalize_withdrawal(&psbt).map_err(err)?;
        Ok(Response::new(FinalizeWithdrawalResponse {
            txid: txid.to_string(),
            recipient_seal_outpoint: recipient_outpoint,
            change_seal_outpoint: change_outpoint.unwrap_or_default(),
        }))
    }

    async fn abandon_withdrawal(
        &self,
        request: Request<AbandonWithdrawalRequest>,
    ) -> Result<Response<AbandonWithdrawalResponse>, Status> {
        let req = request.into_inner();
        let psbt = psbt_from_bytes(&req.psbt)?;
        let tx = psbt
            .extract_tx()
            .map_err(|e| Status::invalid_argument(format!("bad PSBT: {e}")))?;
        let txid = tx.compute_txid();
        let mut engine = self.engine.lock().await;
        let released = engine.abandon_withdrawal(&txid.to_string()).map_err(err)?;
        Ok(Response::new(AbandonWithdrawalResponse { released }))
    }

    async fn abandon_consolidation(
        &self,
        request: Request<AbandonWithdrawalRequest>,
    ) -> Result<Response<AbandonWithdrawalResponse>, Status> {
        let req = request.into_inner();
        let psbt = psbt_from_bytes(&req.psbt)?;
        let tx = psbt
            .extract_tx()
            .map_err(|e| Status::invalid_argument(format!("bad PSBT: {e}")))?;
        let txid = tx.compute_txid();
        let mut engine = self.engine.lock().await;
        let released = engine
            .abandon_consolidation(&txid.to_string())
            .map_err(err)?;
        Ok(Response::new(AbandonWithdrawalResponse { released }))
    }

    async fn build_consolidation(
        &self,
        request: Request<BuildConsolidationRequest>,
    ) -> Result<Response<BuildConsolidationResponse>, Status> {
        let req = request.into_inner();
        let fee_candidates = parse_fee_candidates(&req.fee_input_candidates)?;
        let mut engine = self.engine.lock().await;
        let built = engine
            .build_consolidation(
                &req.asset_symbol,
                req.min_seals,
                req.max_inputs,
                req.min_confirmations,
                req.fee_rate as u64,
                &fee_candidates,
            )
            .map_err(consolidation_status)?;
        match built {
            // Below threshold: a normal "nothing to do" tick, not an error.
            None => Ok(Response::new(BuildConsolidationResponse::default())),
            Some(b) => {
                eprintln!(
                    "consolidation built: txid={} seals={} amount={} fee={} fee_inputs={}",
                    b.txid,
                    b.input_seals.len(),
                    b.total_amount,
                    b.fee,
                    b.used_fee_inputs.len()
                );
                Ok(Response::new(BuildConsolidationResponse {
                    psbt: psbt_to_bytes(&b.psbt),
                    input_amounts: b.input_amounts,
                    input_seals: b.input_seals,
                    used_fee_inputs: b.used_fee_inputs,
                    consignment: b.consignment,
                    txid: b.txid.to_string(),
                    fee: b.fee,
                    shared_seal_script: b.shared_seal_script,
                    total_amount: b.total_amount,
                }))
            }
        }
    }

    async fn finalize_consolidation(
        &self,
        request: Request<FinalizeConsolidationRequest>,
    ) -> Result<Response<FinalizeConsolidationResponse>, Status> {
        let req = request.into_inner();
        let psbt = psbt_from_bytes(&req.psbt_signed)?;
        let mut engine = self.engine.lock().await;
        let (txid, seal_outpoint, tx) = engine.finalize_consolidation(&psbt).map_err(err)?;
        use bitcoin::consensus::Encodable;
        let mut raw = Vec::new();
        tx.consensus_encode(&mut raw)
            .map_err(|e| Status::internal(format!("encode consolidation tx: {e}")))?;
        Ok(Response::new(FinalizeConsolidationResponse {
            txid: txid.to_string(),
            seal_outpoint,
            raw_tx: raw,
        }))
    }

    async fn register_deposit_scripts(
        &self,
        request: Request<RegisterDepositScriptsRequest>,
    ) -> Result<Response<RegisterDepositScriptsResponse>, Status> {
        let req = request.into_inner();
        let mut engine = self.engine.lock().await;
        let entries: Vec<DepositScriptRequest> = req
            .scripts
            .iter()
            .map(|e| DepositScriptRequest {
                user_id: e.user_id.clone(),
                kind: e.kind,
                pk_script: e.pk_script.clone(),
                witness_script: e.witness_script.clone(),
            })
            .collect();
        let (accepted, all) = engine.register_deposit_scripts(&entries).map_err(err)?;
        log_registered(&entries, accepted, all.len());
        Ok(Response::new(RegisterDepositScriptsResponse {
            accepted,
            total: all.len() as u32,
            scripts: all
                .into_iter()
                .map(|e| DepositScriptEntry {
                    user_id: e.user_id,
                    kind: e.kind,
                    pk_script: e.pk_script,
                    witness_script: e.witness_script,
                })
                .collect(),
        }))
    }

    async fn build_sweep(
        &self,
        request: Request<BuildSweepRequest>,
    ) -> Result<Response<BuildSweepResponse>, Status> {
        let req = request.into_inner();
        let mut engine = self.engine.lock().await;
        match engine
            .build_sweep(req.fee_rate as u64, req.min_utxos, req.min_confirmations)
            .map_err(err)?
        {
            // 没有值得扫的 UTXO **不是错误**：调用方（闲时 ticker）按这个分支静默跳过。
            None => Ok(Response::new(BuildSweepResponse::default())),
            Some(b) => {
                eprintln!(
                    "sweep built: txid={} inputs={} value={} fee={}",
                    b.txid, b.input_count, b.input_value, b.fee
                );
                Ok(Response::new(BuildSweepResponse {
                    psbt: psbt_to_bytes(&b.psbt),
                    input_count: b.input_count,
                    input_value: b.input_value,
                    fee: b.fee,
                    txid: b.txid.to_string(),
                }))
            }
        }
    }

    async fn finalize_sweep(
        &self,
        request: Request<FinalizeSweepRequest>,
    ) -> Result<Response<FinalizeSweepResponse>, Status> {
        let req = request.into_inner();
        let engine = self.engine.lock().await;
        let psbt = psbt_from_bytes(&req.psbt_signed)?;
        let (txid, tx) = engine.finalize_sweep(&psbt).map_err(err)?;
        use bitcoin::consensus::Encodable;
        let mut raw = Vec::new();
        tx.consensus_encode(&mut raw)
            .map_err(|e| Status::internal(format!("encode sweep tx: {e}")))?;
        Ok(Response::new(FinalizeSweepResponse {
            txid: txid.to_string(),
            raw_tx: raw,
        }))
    }

    async fn parse_btc_tx(
        &self,
        request: Request<ParseBtcTxRequest>,
    ) -> Result<Response<ParseBtcTxResponse>, Status> {
        let req = request.into_inner();
        let tx = bitcoin::Transaction::consensus_decode(&mut &req.btc_tx[..])
            .map_err(|e| Status::invalid_argument(format!("bad tx: {e}")))?;
        let tss_script = bitcoin::ScriptBuf::from_bytes(req.tss_pk_script);

        let mut has_opret = false;
        let mut seal_output_index = u32::MAX;
        for (i, out) in tx.output.iter().enumerate() {
            if out.script_pubkey.is_op_return() && !out.script_pubkey.is_empty() {
                has_opret = true;
            }
            if out.script_pubkey == tss_script && seal_output_index == u32::MAX {
                seal_output_index = i as u32;
            }
        }
        Ok(Response::new(ParseBtcTxResponse {
            has_rgb_commitment: has_opret,
            commitment_type: if has_opret {
                "opret".to_string()
            } else {
                String::new()
            },
            asset_id: String::new(),
            seal_output_index: if seal_output_index == u32::MAX {
                0
            } else {
                seal_output_index
            },
        }))
    }

    async fn parse_invoice(
        &self,
        request: Request<ParseInvoiceRequest>,
    ) -> Result<Response<ParsedInvoiceResponse>, Status> {
        let req = request.into_inner();
        Ok(Response::new(parsed_invoice_response(&req.invoice)?))
    }
}

/// Validator-mode gRPC service.
///
/// Serves only the stateless validation surface — `ParseInvoice`, `ListAssets` (from the declared
/// contracts described at startup) and `ValidateConsignment` — and reports `UNIMPLEMENTED` for
/// everything that needs the wallet/ledger. It deliberately does not answer a ledger-free-looking
/// call with an empty success: an empty `ListSeals`/`GetBalance` would be indistinguishable from
/// "this sidecar holds nothing", which is exactly the trust mistake this profile avoids.
pub struct ValidatorSidecarService {
    engine: Arc<Mutex<ValidatorEngine>>,
}

impl ValidatorSidecarService {
    pub fn new(engine: ValidatorEngine) -> Self {
        Self {
            engine: Arc::new(Mutex::new(engine)),
        }
    }

    /// Shared validator engine handle (tests).
    pub fn engine_handle(&self) -> Arc<Mutex<ValidatorEngine>> {
        self.engine.clone()
    }
}

/// Why a validator-only sidecar refuses an RPC: the ledger/wallet were never opened.
const NO_LEDGER: &str = "validator mode does not open the wallet or ledger (no receive, seal, \
                         transfer or balance state), so this RPC has nothing to answer from";

/// Why a validator-only sidecar refuses to build or finalize transactions.
const NO_PSBT: &str = "validator mode never builds or finalizes PSBTs or transactions (it holds \
                       no wallet/ledger and never sweeps, withdraws or consolidates)";

fn unimplemented_rpc(method: &str, reason: &str) -> Status {
    Status::unimplemented(format!(
        "{method} is unavailable in validator mode: {reason}"
    ))
}

#[tonic::async_trait]
impl RgbSidecar for ValidatorSidecarService {
    async fn create_receive(
        &self,
        _request: Request<CreateReceiveRequest>,
    ) -> Result<Response<ReceiveData>, Status> {
        Err(unimplemented_rpc("CreateReceive", NO_LEDGER))
    }

    async fn provide_consignment(
        &self,
        _request: Request<ProvideConsignmentRequest>,
    ) -> Result<Response<TransferState>, Status> {
        Err(unimplemented_rpc("ProvideConsignment", NO_LEDGER))
    }

    async fn list_transfers(
        &self,
        _request: Request<ListTransfersRequest>,
    ) -> Result<Response<ListTransfersResponse>, Status> {
        Err(unimplemented_rpc("ListTransfers", NO_LEDGER))
    }

    async fn validate_consignment(
        &self,
        request: Request<ValidateConsignmentRequest>,
    ) -> Result<Response<ConsignmentValidation>, Status> {
        let req = request.into_inner();
        // 0 means "not provided" on the wire, matching the full service.
        let expected_amount = (req.expected_amount > 0).then_some(req.expected_amount);
        let expected_seal_script = (!req.expected_recipient_seal.is_empty())
            .then(|| ScriptBuf::from_bytes(req.expected_recipient_seal));
        let engine = self.engine.lock().await;
        let mut insp = engine
            .validate_consignment(
                &req.consignment,
                expected_amount,
                expected_seal_script.as_ref(),
            )
            .map_err(err)?;
        crate::engine::apply_expected_closed_seals(&mut insp, &req.expected_closed_seals);
        let synced_height = engine.synced_height();
        Ok(Response::new(validation_response(insp, synced_height)))
    }

    async fn sync(&self, _request: Request<SyncRequest>) -> Result<Response<SyncResponse>, Status> {
        Err(unimplemented_rpc("Sync", NO_LEDGER))
    }

    async fn list_seals(
        &self,
        _request: Request<ListSealsRequest>,
    ) -> Result<Response<ListSealsResponse>, Status> {
        // Seals live in the application ledger (lifecycle state updated by sync/withdrawals), not
        // in the stock. Answering with an empty list would claim "no seals" rather than "unknown".
        Err(unimplemented_rpc(
            "ListSeals",
            "seal lifecycle is ledger state, which validator mode does not open",
        ))
    }

    async fn get_balance(
        &self,
        _request: Request<GetBalanceRequest>,
    ) -> Result<Response<Balance>, Status> {
        Err(unimplemented_rpc("GetBalance", NO_LEDGER))
    }

    async fn list_assets(
        &self,
        _request: Request<ListAssetsRequest>,
    ) -> Result<Response<ListAssetsResponse>, Status> {
        let engine = self.engine.lock().await;
        let assets = engine.list_assets().into_iter().map(asset_info).collect();
        Ok(Response::new(ListAssetsResponse { assets }))
    }

    async fn adopt_contract(
        &self,
        _request: Request<AdoptContractRequest>,
    ) -> Result<Response<AdoptContractResponse>, Status> {
        Err(unimplemented_rpc(
            "AdoptContract",
            "adoption writes the RGB stock and the ledger; validator mode does neither",
        ))
    }

    async fn build_withdrawal(
        &self,
        _request: Request<BuildWithdrawalRequest>,
    ) -> Result<Response<BuildWithdrawalResponse>, Status> {
        Err(unimplemented_rpc("BuildWithdrawal", NO_PSBT))
    }

    async fn finalize_withdrawal(
        &self,
        _request: Request<FinalizeWithdrawalRequest>,
    ) -> Result<Response<FinalizeWithdrawalResponse>, Status> {
        Err(unimplemented_rpc("FinalizeWithdrawal", NO_PSBT))
    }

    async fn abandon_withdrawal(
        &self,
        _request: Request<AbandonWithdrawalRequest>,
    ) -> Result<Response<AbandonWithdrawalResponse>, Status> {
        Err(unimplemented_rpc("AbandonWithdrawal", NO_PSBT))
    }

    async fn abandon_consolidation(
        &self,
        _request: Request<AbandonWithdrawalRequest>,
    ) -> Result<Response<AbandonWithdrawalResponse>, Status> {
        Err(unimplemented_rpc("AbandonConsolidation", NO_PSBT))
    }

    async fn build_consolidation(
        &self,
        _request: Request<BuildConsolidationRequest>,
    ) -> Result<Response<BuildConsolidationResponse>, Status> {
        Err(unimplemented_rpc("BuildConsolidation", NO_PSBT))
    }

    async fn finalize_consolidation(
        &self,
        _request: Request<FinalizeConsolidationRequest>,
    ) -> Result<Response<FinalizeConsolidationResponse>, Status> {
        Err(unimplemented_rpc("FinalizeConsolidation", NO_PSBT))
    }

    async fn register_deposit_scripts(
        &self,
        _request: Request<RegisterDepositScriptsRequest>,
    ) -> Result<Response<RegisterDepositScriptsResponse>, Status> {
        Err(unimplemented_rpc(
            "RegisterDepositScripts",
            "the deposit-script watch set belongs to the wallet, which validator mode does not open",
        ))
    }

    async fn build_sweep(
        &self,
        _request: Request<BuildSweepRequest>,
    ) -> Result<Response<BuildSweepResponse>, Status> {
        Err(unimplemented_rpc("BuildSweep", NO_PSBT))
    }

    async fn finalize_sweep(
        &self,
        _request: Request<FinalizeSweepRequest>,
    ) -> Result<Response<FinalizeSweepResponse>, Status> {
        Err(unimplemented_rpc("FinalizeSweep", NO_PSBT))
    }

    async fn parse_btc_tx(
        &self,
        _request: Request<ParseBtcTxRequest>,
    ) -> Result<Response<ParseBtcTxResponse>, Status> {
        Err(unimplemented_rpc(
            "ParseBtcTx",
            "not part of the validator surface (it is a full-node transaction helper)",
        ))
    }

    async fn parse_invoice(
        &self,
        request: Request<ParseInvoiceRequest>,
    ) -> Result<Response<ParsedInvoiceResponse>, Status> {
        let req = request.into_inner();
        Ok(Response::new(parsed_invoice_response(&req.invoice)?))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::ledger::AssetRec;

    fn asset(precision: Option<u8>) -> AssetRec {
        AssetRec {
            asset_id: "rgb:test-contract".to_string(),
            symbol: "USDT".to_string(),
            schema: "InflatableFungibleAsset".to_string(),
            schema_id: "rgb:sch:test-ifa".to_string(),
            precision,
            issued_supply: 1,
            genesis_consignment_hex: "00".to_string(),
        }
    }

    /// The sentinel is the whole reason "unknown" survives a proto3 `uint32` field, so it must
    /// sit outside the precision space rather than inside it.
    #[test]
    fn unknown_precision_cannot_collide_with_a_real_one() {
        // Every decimal count rgbinvoice's `Precision` can report (Indivisible .. Atto).
        let real: Vec<u32> = (0..=18).collect();
        assert!(
            !real.contains(&PRECISION_UNKNOWN),
            "PRECISION_UNKNOWN must not be a precision any contract can declare"
        );
        // The precisions this sidecar issues itself, and the ceiling the Go bridge accepts.
        for issued in [0u32, 2, 8] {
            assert_ne!(PRECISION_UNKNOWN, issued);
        }
        const {
            assert!(
                PRECISION_UNKNOWN > 8,
                "must be above the bridge's MaxPrecision"
            );
        }
    }

    /// A contract that declares a precision must report exactly that precision — the non-8 case
    /// (a USDT at 6, say) must not be coerced to 8 or to 0 anywhere on the way out.
    #[test]
    fn declared_precision_is_reported_verbatim() {
        for p in [0u8, 1, 2, 3, 6, 8, 18] {
            assert_eq!(
                asset_info(asset(Some(p))).precision,
                u32::from(p),
                "precision {p}"
            );
        }
    }

    /// The bug this whole distinction exists for: "the contract says nothing" must not leave the
    /// wire reporting a plausible-looking number.
    #[test]
    fn undeclared_precision_is_unknown_and_never_zero() {
        let info = asset_info(asset(None));
        assert_eq!(info.precision, PRECISION_UNKNOWN);
        assert_ne!(
            info.precision, 0,
            "unknown must not look like an indivisible asset"
        );
        // And the record's other fields still travel as usual.
        assert_eq!(info.asset_symbol, "USDT");
        assert_eq!(info.asset_id, "rgb:test-contract");
    }

    /// `BuildWithdrawal` keys its retry decision on the gRPC code (see `build_withdrawal_status`):
    /// insufficient bridge-supplied fee inputs must stay retryable (`RESOURCE_EXHAUSTED`), never be
    /// mistaken for the unrecoverable `FAILED_PRECONDITION` that stops the withdrawal for good.
    #[test]
    fn build_withdrawal_status_separates_retryable_fee_gap_from_permanent_errors() {
        let insufficient: anyhow::Error = FeeInputsInsufficient("no candidates left".into()).into();
        assert_eq!(
            build_withdrawal_status(insufficient).code(),
            tonic::Code::ResourceExhausted,
            "a fee-input gap is retryable: the bridge can reserve more candidates"
        );

        let permanent: anyhow::Error = PermanentError("asset gone".into()).into();
        assert_eq!(
            build_withdrawal_status(permanent).code(),
            tonic::Code::FailedPrecondition
        );

        let infrastructure: anyhow::Error = anyhow::anyhow!("btcd unavailable");
        assert_eq!(
            build_withdrawal_status(infrastructure).code(),
            tonic::Code::Internal
        );
    }

    /// `ProvideConsignment` separates the two business outcomes from infrastructure failures by
    /// status code; the bridge keys its ACK decision on exactly this mapping.
    #[test]
    fn provide_consignment_status_separates_business_outcomes_from_infrastructure() {
        let not_for_receive: anyhow::Error =
            NotForReceive("belongs to another receive".into()).into();
        assert_eq!(
            provide_consignment_status(not_for_receive).code(),
            tonic::Code::FailedPrecondition,
            "a non-matching consignment must be skippable, not a rejection"
        );

        let rejected: anyhow::Error = ConsignmentRejected("bad signature".into()).into();
        assert_eq!(
            provide_consignment_status(rejected).code(),
            tonic::Code::InvalidArgument,
            "only an explicit refusal becomes a NACK"
        );

        let infrastructure: anyhow::Error = anyhow::anyhow!("btcd unavailable");
        assert_eq!(
            provide_consignment_status(infrastructure).code(),
            tonic::Code::Internal,
            "an infrastructure failure must stay retryable"
        );

        let pending: anyhow::Error = AnchorPending("anchor not mined yet".into()).into();
        assert_eq!(
            provide_consignment_status(pending).code(),
            tonic::Code::Unavailable,
            "a mempool anchor must be a retryable transient, never an ACK-bearing success"
        );
    }
}
