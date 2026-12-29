//! The sidecar's core: wraps the rgb-ops `Stock` (RGB consensus state) + the persistent
//! application ledger + the single-script Bitcoin wallet, and exposes the operations behind
//! the gRPC API.
//!
//! Watch-only / single-script: every seal UTXO lives under `wpkh(<TSS pubkey>)`; the engine
//! never holds a private key (signing is external — TSS in production, a test key in E2E).

use std::collections::HashMap;
use std::num::NonZeroU32;
use std::str::FromStr;
use std::sync::{Arc, Mutex};

use anyhow::{anyhow, bail, Context, Result};
use bitcoin::absolute::LockTime;
use bitcoin::hashes::{sha256, Hash as _};
use bitcoin::script::Instruction;
use bitcoin::sighash::SighashCache;
use bitcoin::Network;
use bitcoin::{Address, OutPoint, Psbt, ScriptBuf, Sequence, Transaction, TxIn, TxOut, Witness};
use psrgbt::{RgbOutExt, RgbPsbtExt};
use rand::Rng;
use rgbcore::prelude::Operation;
use rgbcore::validation::{
    Claim, ResolveWitness, SchemaRules, ValidationConfig, WitnessOrdProvider, WitnessResolverError,
    WitnessStatus,
};
use rgbcore::vm::{WitnessOrd, WitnessPos};
use rgbcore::{ChainNet, ContractId, OpId, Opout, SchemaId, Txid, TxoSeal};
use rgbinvoice::Precision;
use rgbstd::containers::{
    ClaimResolverError, Consignment, ConsignmentExt, Fascia, ResolveClaim, ValidConsignment,
    WitnessBundle,
};
use rgbstd::contract::{
    AllocatedState, ContractBuilder, ContractData, ContractStateRead, FilterIncludeAll,
    IssuerWrapper, TransitionBuilder,
};
use rgbstd::invoice::Amount;
use rgbstd::persistence::sqlite::SqliteStock;
use rgbstd::stl::{
    AssetSpec, BlockNumber, BridgeLocation, ContractTerms, Name, RicardianContract, UnicodeTicker,
};
use rgbstd::txout::{BlindSeal, CloseMethod, TxPtr};
use rgbstd::{Identity, OutputSeal};
use schemata::{BridgedFungibleAsset, InflatableFungibleAsset, BFA_SCHEMA_ID, IFA_SCHEMA_ID};
use strict_types::StrictVal;

use crate::build_store::{key_digest, BuildStore, Pruned};
use crate::config::Config;
use crate::invoice::{
    consignment_from_bytes_with_resolver, consignment_to_bytes, contract_from_bytes_with_resolver,
    network_to_chainnet, parse_invoice, recipient_id,
};
use crate::ledger::{
    AssetRec, FinalizedWithdrawalRec, Ledger, PendingConsolidationRec, PendingSettlementRec,
    PrevoutRec, ReceiveRec, RecordedWithdrawal, WithdrawalRequestRec,
};
use crate::rpc::{BtcdRpc, TransactionConfirmation};
use crate::store::{open_stock, stock_path, StockSnapshot};
use crate::types::{recv_status, SealStatus, SealTxOut};
use crate::wallet::{BtcWallet, WalletUtxo};

/// A `ResolveWitness` that resolves witness transactions from the btcd node.
///
/// Withdrawal consignments are validated *before* their anchor tx is broadcast (the signers need
/// to agree before the tx is sent), so the anchor is not yet on btcd. Such anchors are resolved
/// from `local_anchors` — a shared cache of the txs this engine just built — before falling back
/// to the node. Deposit/user-pay anchors are broadcast & mined first, so they resolve from btcd.
pub(crate) struct BtcdResolver {
    pub(crate) rpc: Arc<BtcdRpc>,
    pub(crate) chain_net: ChainNet,
    pub(crate) local_anchors: Arc<Mutex<HashMap<Txid, Transaction>>>,
}

impl BtcdResolver {
    /// A resolver with no locally built anchors: every witness is answered from the node. The
    /// validator-only engine never builds transactions, so it has nothing to cache locally.
    pub(crate) fn new(rpc: Arc<BtcdRpc>, chain_net: ChainNet) -> Self {
        Self {
            rpc,
            chain_net,
            local_anchors: Arc::new(Mutex::new(HashMap::new())),
        }
    }
}

impl ResolveWitness for BtcdResolver {
    fn resolve_witness(&self, witness_id: Txid) -> Result<WitnessStatus, WitnessResolverError> {
        // Locally built anchors are not broadcast yet: Tentative is exactly their status, and it
        // is *not* a final settlement (the caller must wait for the anchor to be mined).
        if let Ok(guard) = self.local_anchors.lock() {
            if let Some(tx) = guard.get(&witness_id) {
                return Ok(WitnessStatus::Resolved(tx.clone(), WitnessOrd::Tentative));
            }
        }
        match self.rpc.get_transaction_with_confirmation(&witness_id) {
            Ok(Some(tc)) => {
                // Only a transaction inside the active chain is final (`Mined`). A mempool tx
                // (confirmations 0, no block hash) stays `Tentative`: an RBF replacement must be
                // able to supersede it instead of the stock treating it as settled forever.
                let tip = if tc.confirmed {
                    self.rpc.get_block_count().unwrap_or(0)
                } else {
                    0
                };
                let ord = witness_ord_for(&tc, tip);
                Ok(WitnessStatus::Resolved(tc.tx, ord))
            }
            _ => Ok(WitnessStatus::Unresolved),
        }
    }
    fn check_chain_net(&self, chain_net: ChainNet) -> Result<(), WitnessResolverError> {
        if chain_net == self.chain_net {
            Ok(())
        } else {
            Err(WitnessResolverError::WrongChainNet)
        }
    }
}

/// Map a node-reported transaction status to RGB's witness ordering: only a tx in the active
/// chain (`confirmed` with a block hash) is `Mined`; a mempool or unknown tx is `Tentative`.
fn witness_ord_for(tc: &TransactionConfirmation, tip: u64) -> WitnessOrd {
    if !tc.confirmed {
        return WitnessOrd::Tentative;
    }
    let height = tip
        .saturating_sub(tc.confirmations.saturating_sub(1))
        .max(1) as u32;
    let timestamp = tc
        .blocktime
        .filter(|t| *t >= 1_231_006_505)
        .unwrap_or(1_231_006_505);
    NonZeroU32::new(height)
        .and_then(|h| WitnessPos::bitcoin(h, timestamp))
        .map(WitnessOrd::Mined)
        .unwrap_or(WitnessOrd::Tentative)
}

impl WitnessOrdProvider for BtcdResolver {
    /// Witness ordering view of the same resolver: used when merging a locally built fascia
    /// (`Stock::consume_fascia`), where the anchor tx is typically not yet mined and resolves
    /// from the `local_anchors` cache as [`WitnessOrd::Tentative`].
    fn witness_ord(&self, witness_id: Txid) -> Result<WitnessOrd, WitnessResolverError> {
        Ok(self.resolve_witness(witness_id)?.witness_ord())
    }
}

/// A witness resolver that serves the transactions **embedded in the consignment under
/// validation** before falling back to the chain.
///
/// A transfer's terminal witness may not be broadcast yet when the consignment is handed over
/// (the sender delivers first, broadcasts second), so a chain-only resolver reports it
/// `Unresolved` and validation fails on a perfectly valid transfer. RGB consignments bundle the
/// witness transactions for their terminal bundles; resolving those first (the same approach as
/// rgb-lib's `OffchainResolver`) makes pre-broadcast validation work.
///
/// This is not a shortcut around consensus: [`rgbcore::validation`]'s checked resolver compares
/// each returned transaction's id against the requested id, so an embedded transaction can only
/// answer for its own txid. Historical bundles without an embedded transaction still go to the
/// chain, and a tx neither embedded nor on chain stays `Unresolved` — never a fabricated proof.
pub(crate) struct OffchainResolver<'a, R: ResolveWitness> {
    embedded: HashMap<Txid, Transaction>,
    fallback: &'a R,
}

impl<'a, R: ResolveWitness> OffchainResolver<'a, R> {
    pub(crate) fn for_consignment<const TRANSFER: bool>(
        consignment: &Consignment<TRANSFER>,
        fallback: &'a R,
    ) -> Self {
        let embedded = consignment
            .bundles
            .iter()
            .map(|bundle| (bundle.witness_id(), bundle.tx.clone()))
            .collect();
        Self::from_embedded(embedded, fallback)
    }

    fn from_embedded(embedded: HashMap<Txid, Transaction>, fallback: &'a R) -> Self {
        Self { embedded, fallback }
    }
}

impl<R: ResolveWitness> ResolveWitness for OffchainResolver<'_, R> {
    fn resolve_witness(&self, witness_id: Txid) -> Result<WitnessStatus, WitnessResolverError> {
        if let Some(tx) = self.embedded.get(&witness_id) {
            return Ok(WitnessStatus::Resolved(tx.clone(), WitnessOrd::Tentative));
        }
        self.fallback.resolve_witness(witness_id)
    }

    fn check_chain_net(&self, chain_net: ChainNet) -> Result<(), WitnessResolverError> {
        self.fallback.check_chain_net(chain_net)
    }
}

/// An error that retrying can never turn into a success, because the request targets state this
/// sidecar does not hold any more (an asset that was re-issued, an invoice written for a contract
/// that no longer exists, ...). The gRPC layer reports it as `FAILED_PRECONDITION` so the bridge
/// stops retrying and surfaces it, instead of hammering the sidecar once per second forever.
#[derive(Debug)]
pub struct PermanentError(pub String);

impl std::fmt::Display for PermanentError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}", self.0)
    }
}

impl std::error::Error for PermanentError {}

/// A well-formed consignment that does not settle the receive the caller named.
///
/// Address-based invoices make every invoice share one `recipient_id` (the TSS script), so a
/// consumer polling for its own receive regularly fetches a consignment that belongs to a
/// *different* receive. That is a normal routing result, not a failure: the gRPC layer reports it
/// as `FAILED_PRECONDITION` so the bridge can leave the consignment for its real receive instead of
/// ACKing (and thereby consuming) it. It must never travel as `INTERNAL`: the bridge treats
/// `INTERNAL` as an infrastructure failure and keeps retrying, and it must not be able to mistake a
/// stale consumer's fetch for a verdict on the bytes.
#[derive(Debug)]
pub struct NotForReceive(pub String);

impl std::fmt::Display for NotForReceive {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}", self.0)
    }
}

impl std::error::Error for NotForReceive {}

/// A consignment the sidecar inspected and affirmatively refused (malformed, invalid, or a
/// double spend). The gRPC layer reports it as `INVALID_ARGUMENT`, which is the only signal that
/// lets the bridge ACK the delivery as rejected; infrastructure failures stay `INTERNAL` and are
/// retried without an ACK.
#[derive(Debug)]
pub struct ConsignmentRejected(pub String);

impl std::fmt::Display for ConsignmentRejected {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}", self.0)
    }
}

impl std::error::Error for ConsignmentRejected {}

/// A valid consignment whose anchor transaction is not confirmed yet (mempool or unknown).
///
/// Settling it would make a mempool-only (RBF-replaceable) anchor look final in the RGB Stock.
/// The gRPC layer reports this as `UNAVAILABLE`, which the bridge treats as transient: it does not
/// ACK the consignment and retries once the anchor is mined.
#[derive(Debug)]
pub struct AnchorPending(pub String);

impl std::fmt::Display for AnchorPending {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}", self.0)
    }
}

impl std::error::Error for AnchorPending {}

/// Result of a consignment inspection.
#[derive(Clone, Debug)]
pub struct ConsignmentInspection {
    pub asset_id: String,
    pub schema_id: String,
    pub valid: bool,
    pub error: Option<String>,
    /// seal outpoints closed by the consignment's transitions (its inputs, history included),
    /// resolved from the Stock or, when the Stock has no state for the contract (validator
    /// profile), from the consignment's own bundled genesis/transitions.
    pub closed_seals: Vec<String>,
    /// seal outpoints closed by the terminal (last bundle's) transition(s) — the seals this
    /// delivery actually spends. Used by `apply_expected_closed_seals` so the caller's expected
    /// input set is matched against this transition rather than against historical closes.
    pub terminal_closed_seals: Vec<String>,
    /// outpoints opened by the transition + amounts (witness-txid:vout).
    pub opened_seals: Vec<OpenedSealInfo>,
    /// the opened seal at the recipient's registered RGB seal script (or, for legacy
    /// TSS-script invoices, the shared TSS script), if any.
    pub recipient_seal: Option<String>,
    /// the pkScript paid by the recipient seal output (P2WSH program). The Go bridge
    /// reverse-looks this up to the user and re-derives it independently on the signer side.
    pub recipient_seal_script: Option<Vec<u8>>,
    pub recipient_amount: i64,
}

/// Enforce `ValidateConsignmentRequest::expected_closed_seals` when the caller supplied it:
/// the transition's closed (spent) seal outpoints must match the expected set (order-insensitive,
/// case-insensitive). Empty expected set keeps the legacy "no check" contract.
pub fn apply_expected_closed_seals(inspection: &mut ConsignmentInspection, expected: &[String]) {
    if !inspection.valid || expected.is_empty() {
        return;
    }
    let normalize = |items: &[String]| {
        let mut out: Vec<String> = items
            .iter()
            .map(|s| s.trim().to_ascii_lowercase())
            .filter(|s| !s.is_empty())
            .collect();
        out.sort();
        out.dedup();
        out
    };
    let got = normalize(&inspection.terminal_closed_seals);
    let want = normalize(expected);
    if got != want {
        inspection.valid = false;
        inspection.error = Some(format!(
            "closed seals {:?} do not match expected {:?}",
            inspection.terminal_closed_seals, expected
        ));
        inspection.opened_seals.clear();
    }
}

#[derive(Clone, Debug)]
pub struct OpenedSealInfo {
    pub outpoint: String,
    pub amount: i64,
    pub asset_id: String,
}

/// One script pushed by the bridge to the sidecar's watch/registry set.
///
/// `kind` selects the derivation: 0 = BTC deposit script (sweepable), 1 = per-user RGB seal
/// script (carries RGB state, never swept). `witness_script` is what the bridge derived; the
/// sidecar re-derives and requires an exact match.
#[derive(Clone, Debug)]
pub struct DepositScriptRequest {
    pub user_id: String,
    pub kind: u32,
    pub pk_script: Vec<u8>,
    pub witness_script: Vec<u8>,
}

/// A registered script as returned to the bridge (union of what every node pushed).
#[derive(Clone, Debug)]
pub struct DepositScriptReply {
    pub user_id: String,
    pub kind: u32,
    pub pk_script: Vec<u8>,
    pub witness_script: Vec<u8>,
}

/// Result of a BFA `mint` (see [`RgbEngine::mint_bfa`]).
///
/// `consignment` is the transfer an outside holder would receive; `psbt` is the unsigned carrier
/// transaction (TSS signs it), and `opid`/`txid`/`amount`/`before_block` are exactly the fields the
/// mint's lock claim commits to. They are exposed so a test (or a bridge) can confirm that claim
/// rather than trusting the mint blindly.
#[derive(Clone, Debug)]
pub struct MintOutcome {
    pub asset_id: String,
    pub txid: Txid,
    pub opid: OpId,
    pub amount: i64,
    pub before_block: u64,
    pub recipient_outpoint: String,
    pub consignment: Vec<u8>,
    pub psbt: Psbt,
}

/// Result of creating a deposit receive.
///
/// `recipient_id` is the invoice's beneficiary identifier used by the RGB HTTP JSON-RPC
/// transport; it is derived from the invoice bytes actually returned, so the bridge never
/// parses RGB.
#[derive(Clone, Debug)]
pub struct ReceiveCreated {
    pub invoice: String,
    pub receive_id: String,
    pub recipient_id: String,
    /// The P2WSH program this receive's invoice pays (the per-user RGB seal script).
    pub seal_script: Vec<u8>,
}

#[derive(Clone, Debug)]
pub struct BuildTransferOutcome {
    pub psbt: Psbt,
    pub input_amounts: Vec<i64>,
    pub input_btc_values: Vec<u64>,
    pub consignment: Vec<u8>,
    /// The RGB fascia exported from the PSBT: merging it into the Stock is what registers
    /// this transfer's output seals (incl. the change seal) as spendable RGB state.
    pub fascia: Fascia,
    pub txid: Txid,
    /// vout of the recipient output (always 1).
    pub recipient_vout: u32,
    /// vout of the change output, if any (always 2).
    pub change_vout: Option<u32>,
    pub change_amount: i64,
    /// Outpoints of the pure-BTC fee inputs actually spent, in input order. For a withdrawal these
    /// are the subset of the bridge-supplied candidates that were used; the bridge releases the
    /// rest of its reservations.
    pub used_fee_inputs: Vec<String>,
}

/// A main-pool (TSS script) BTC UTXO the bridge has reserved as a fee-input candidate for a
/// withdrawal.
///
/// `script_pubkey` / `value` are authoritative: BIP143 commits to the prevout value, so the
/// sidecar fills the PSBT from these instead of re-reading the wallet. The sidecar may spend
/// these as pure-BTC fee inputs and **nothing else** — it never picks extra main-pool UTXOs on
/// its own (see [`RgbEngine::build_withdrawal`]).
#[derive(Clone, Debug)]
pub struct FeeInputCandidate {
    pub outpoint: OutPoint,
    pub value: u64,
    pub script_pubkey: ScriptBuf,
}

/// The bridge-supplied fee-input candidates (plus the RGB seal's own BTC) cannot cover the
/// recipient dust output and miner fee.
///
/// The gRPC layer maps this to `RESOURCE_EXHAUSTED` (a stable, retryable code: the bridge can
/// reserve more candidates). Crucially the sidecar does **not** fall back to selecting a
/// main-pool UTXO itself: picking fee inputs is the bridge's job alone.
#[derive(Debug)]
pub struct FeeInputsInsufficient(pub String);

impl std::fmt::Display for FeeInputsInsufficient {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}", self.0)
    }
}

impl std::error::Error for FeeInputsInsufficient {}

/// A consolidation request that cannot be satisfied: fewer than two spendable seals (a one-seal
/// "consolidation" would just pay a miner fee to move dust), or an explicitly named seal that is
/// not a minted seal of this asset.
///
/// The threshold-driven entry point ([`RgbEngine::build_consolidation`]) reports "below threshold"
/// as `Ok(None)` instead of this error; this type is what the explicit-seal builder uses so a
/// caller that asked for a specific set cannot mistake "not possible" for "nothing to do".
#[derive(Debug)]
pub struct NotEnoughSeals(pub String);

impl std::fmt::Display for NotEnoughSeals {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}", self.0)
    }
}

impl std::error::Error for NotEnoughSeals {}

/// One consolidation build: spend `input_seals` into a single seal on the shared seal script.
#[derive(Clone, Debug)]
pub struct ConsolidationBuild {
    pub psbt: Psbt,
    pub txid: Txid,
    /// The RGB seals this build spends, in input order (the caller records them for the audit
    /// event and for the signer-side cross-check).
    pub input_seals: Vec<String>,
    pub input_amounts: Vec<i64>,
    /// Sum of `input_amounts`; the consolidated seal carries exactly this amount.
    pub total_amount: i64,
    /// Bridge-supplied fee-input candidates actually spent (the caller releases the rest).
    pub used_fee_inputs: Vec<String>,
    pub consignment: Vec<u8>,
    /// The shared seal script the consolidated seal is paid to (derived, never caller-supplied).
    pub shared_seal_script: Vec<u8>,
    pub fee: u64,
}

/// A consolidation build awaiting external signature (keyed by txid).
#[derive(Clone, Debug)]
struct PendingConsolidation {
    pub asset_id: String,
    pub asset_symbol: String,
    pub input_outpoints: Vec<OutPoint>,
    /// Every input of the built transaction (seals + bridge fee inputs), in order. The signed
    /// PSBT must spend exactly these — a different/extra input is not this consolidation.
    pub all_input_outpoints: Vec<OutPoint>,
    /// Prevouts corresponding to `all_input_outpoints` at build time (verified on finalize).
    pub all_input_prevouts: Vec<TxOut>,
    pub total_amount: i64,
    pub fascia: Fascia,
}

/// 一笔待签的扫集（未签 PSBT + 它的构成，供调用方判断/记账）。
#[derive(Clone, Debug)]
pub struct SweepBuild {
    pub psbt: Psbt,
    pub txid: Txid,
    /// 输入笔数（= 被归集的不同用户充值脚本数）。
    pub input_count: u32,
    /// 输入面额合计（sat）。
    pub input_value: u64,
    /// 手续费（sat）。
    pub fee: u64,
}

/// 费估算常数（扫集）：见 `build_sweep` 的注释。
const SWEEP_TX_OVERHEAD_VBYTES: u64 = 11;
const SWEEP_P2WSH_INPUT_VBYTES: u64 = 100;
const SWEEP_P2WPKH_OUTPUT_VBYTES: u64 = 31;
/// 单笔扫集最多合并几个输入。上万个输入的交易会超出标准交易大小上限（中继直接拒），
/// 且一次失败的爆炸半径过大；剩下的等下一轮再扫。
const SWEEP_MAX_INPUTS: u32 = 100;
/// P2WPKH 输出的 dust 门槛（btcd `txscript` 的 dustLimit 同值口径）：归集额减费后低于它，
/// 这笔扫集没有意义。
const SWEEP_DUST_LIMIT: u64 = 294;

/// 某 UTXO 相对链尖的确认数（`None` 高度 = 未知，`Some(0)` = 未确认，均按 0 确认计）。
fn confirmations_of(u: &WalletUtxo, best: u32) -> u32 {
    match u.height {
        Some(h) if h > 0 && best >= h => best - h + 1,
        _ => 0,
    }
}

/// 某个 seal 是否达到合并要求的确认数（`maturity_height` 由 `sync` 从钱包视图写入）。
fn consolidation_confirmed(seal: &SealTxOut, tip: u32, min_confirmations: u32) -> bool {
    if min_confirmations == 0 {
        return true;
    }
    if seal.maturity_height == 0 || tip < seal.maturity_height {
        return false;
    }
    tip - seal.maturity_height + 1 >= min_confirmations
}

/// Whether a pending seal has reached its confirmation depth at `tip`.
fn seal_confirmed(seal: &SealTxOut, tip: u32) -> bool {
    let need = seal.min_confirmations.max(1);
    if seal.maturity_height == 0 || tip < seal.maturity_height {
        return false;
    }
    tip - seal.maturity_height + 1 >= need
}

/// A built (unsigned) withdrawal awaiting external signature.
#[derive(Clone, Debug)]
struct PendingWithdrawal {
    pub txid: Txid,
    pub asset_id: String,
    pub asset_symbol: String,
    pub input_outpoints: Vec<OutPoint>,
    /// Every input of the built transaction (seals + bridge fee inputs), in order, and their
    /// built prevouts. Finalize verifies the signed PSBT spends the same outpoints with the same
    /// prevouts instead of trusting caller-supplied PSBT prevouts.
    pub all_input_outpoints: Vec<OutPoint>,
    pub all_input_prevouts: Vec<TxOut>,
    pub change_vout: Option<u32>,
    pub change_amount: i64,
    /// Kept until `finalize_withdrawal` so the transition can be merged into the Stock once the
    /// withdrawal is signed (and therefore certain to be broadcast).
    pub fascia: Fascia,
}

/// A genesis outpoint the TSS wallet holds (see [`RgbEngine::verify_genesis_seal_owned`]).
struct OwnedSeal {
    outpoint: OutPoint,
    btc_value: u64,
}

/// Result of a finalized withdrawal, kept so a repeated `finalize_withdrawal` is a no-op
/// returning the same values instead of failing with "no pending withdrawal".
///
/// The record lives in the (persisted) ledger, see [`ledger::FinalizedWithdrawalRec`].
/// Which step of [`RgbEngine::rollback_stock`] a test wants to fail.
#[doc(hidden)]
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum RollbackFailurePhase {
    Restore,
    Reopen,
}

pub struct RgbEngine {
    cfg: Config,
    /// `None` once a failed finalize rollback has poisoned the stock: the engine must never
    /// resume on an empty placeholder database (see [`Self::stock`]).
    stock: Option<SqliteStock>,
    /// Why the stock was poisoned; included in every subsequent stock error.
    stock_poisoned: Option<String>,
    /// Test-only fault injection for [`Self::rollback_stock`].
    rollback_fail_for_test: Option<RollbackFailurePhase>,
    pub ledger: Ledger,
    /// 冷层：提现构建的重放存档（O3）。热账本里只留 `finalized_withdrawals`，
    /// 构建正文每笔一个文件，只在重放/裁剪时碰。
    pub builds: BuildStore,
    /// 构建归档的保留窗口（确认数）：`finalized × N 确认`之前**绝不**裁剪。
    build_retain_confirmations: u32,
    /// 上一次跑归档裁剪的时间（节流：裁剪要列目录，不该跟着 `sync()` 每次都跑）。
    last_prune: Option<std::time::Instant>,
    wallet: BtcWallet,
    rpc: Arc<BtcdRpc>,
    chain_net: ChainNet,
    tss_script: ScriptBuf,
    tss_address: Address,
    /// The single bridge-owned P2WSH all consolidated seals are paid to. Derived from the TSS
    /// group key with a fixed label, so it is distinct from every per-user BTC deposit / RGB seal
    /// script and is never swept or spent as user BTC.
    shared_seal_script: ScriptBuf,
    shared_seal_witness_script: ScriptBuf,
    resolver: BtcdResolver,
    pending_withdrawals: HashMap<String, PendingWithdrawal>,
    /// Consolidation builds awaiting signature. Unlike withdrawals there is no external payment
    /// to make idempotent, so these need not be persisted: a restart drops the pending entry and
    /// the bridge's next tick rebuilds (a rebuilt tx spends the same still-minted seals; only one
    /// spend can ever confirm).
    pending_consolidations: HashMap<String, PendingConsolidation>,
    /// Txs built by `build_transfer` that are not yet broadcast (withdrawal anchors awaiting TSS
    /// signature). Shared with `resolver` so pre-broadcast consignment validation can resolve them.
    local_anchors: Arc<Mutex<HashMap<Txid, Transaction>>>,
    /// External confirmation for RGB [`Claim`]s.
    ///
    /// BFA (`BridgedFungibleAsset`) is the only schema this sidecar knows whose scripts push a
    /// claim: a `mint` transition is valid only once the bridge committed to in the contract's
    /// `bridgeLocation` confirms the lock. `None` means no such external view is configured, and
    /// a claim-bearing consignment is **refused with an explicit error** rather than accepted
    /// unverified (see [`Self::validate_consignment_checked`]). IFA never pushes a claim, so this
    /// has no effect on the existing asset path.
    claim_resolver: Option<Box<dyn ResolveClaim + Send + Sync>>,
}

/// Import the schema definitions this sidecar knows how to issue and validate against.
///
/// rgb-ops 0.11.2 no longer carries a schema inside a consignment: validation takes
/// [`SchemaRules`](rgbstd::validation::SchemaRules) from a trusted local source. Importing the
/// definitions here is what makes that source "the schemas this deployment supports", and it is
/// why an unknown schema is still rejected. Importing is idempotent, so a restart performs it
/// harmlessly.
pub(crate) fn install_builtin_schemas(stock: &mut SqliteStock) -> Result<()> {
    for definition in [
        InflatableFungibleAsset::schema_definition(),
        BridgedFungibleAsset::schema_definition(),
    ] {
        let schema_id = definition.schema_id();
        // Already installed: importing again would rewrite identical rows on every start. A read
        // that fails for a storage reason is not hidden — the import below raises it.
        if stock.schema(schema_id).is_ok() {
            continue;
        }
        stock
            .import_schema_definition(definition)
            .map_err(|e| anyhow!("schema {schema_id}: {e:?}"))?;
    }
    Ok(())
}

impl RgbEngine {
    pub fn open(cfg: Config) -> Result<Self> {
        std::fs::create_dir_all(&cfg.data_dir)?;
        std::fs::create_dir_all(cfg.stock_dir())?;

        // The RGB consensus state is the one thing that cannot be recomputed (see store.rs). A
        // database that cannot be opened must abort the start; only a genuinely absent one may be
        // created. 0.11.1's three-file store is refused rather than ignored.
        let mut stock = open_stock(&cfg.stock_dir()).map_err(|e| {
            anyhow!(
                "open RGB stock in {}: {e} — refusing to start",
                cfg.stock_dir().display()
            )
        })?;
        // The schemas this sidecar issues and validates against are installed up front, so later
        // validation reads their verified rules from the store instead of trusting the
        // consignment. Unknown schemas are therefore still rejected (see `schema_rules_for`).
        install_builtin_schemas(&mut stock).map_err(|e| {
            anyhow!(
                "install RGB schemas in {}: {e} — refusing to start",
                cfg.stock_dir().display()
            )
        })?;

        let mut ledger = Ledger::load(&cfg.ledger_path())?;
        // O3 迁移：pre-O3 的账本把提现构建存在热账本里（每次变更全量重写，W=1e4 时 204 MB/
        // 337 ms）。把存档搬到冷层，热账本随即瘦下来。顺序是"先把归档全部落盘（fsync），再保存
        // 瘦身后的热账本"——中途崩了下次启动会重跑（写同名文件是幂等的覆盖）。
        //
        // 顺手把 `finalized_withdrawals` 指向归档（pre-O3 的记录没有这个指针）——否则老部署升级
        // 后那些归档永远不会被裁剪。指针只是"去哪儿找"，裁剪仍要另有两道确认判据（见
        // `prune_build_archives`），给错也裁不掉东西。
        let builds = BuildStore::new(cfg.builds_dir());
        let legacy = ledger.take_legacy_builds();
        let mut ledger_dirty = !legacy.is_empty();
        if !legacy.is_empty() {
            for (key, rec) in &legacy {
                builds.put(key, rec)?;
                if let Some(fin) = ledger.finalized_withdrawals.get_mut(&rec.txid) {
                    if fin.seal_set_digest.is_none() {
                        fin.seal_set_digest = Some(key_digest(key));
                    }
                }
            }
        }
        // Legacy upgrade path: ledgers finalized before the terminal burn index existed have no
        // `finalized_withdrawal_requests` entry for their burns. Backfill it from the archived
        // build's OP_RETURN commitment; any finalized entry that cannot be backfilled fails
        // startup closed rather than silently reopening a duplicate-payout path.
        if Self::migrate_finalized_withdrawal_requests(&mut ledger, &builds) {
            ledger_dirty = true;
        }
        if ledger_dirty {
            ledger.save(&cfg.ledger_path())?;
        }
        let rpc = Arc::new(BtcdRpc::connect(
            &cfg.btc_rpc_host,
            &cfg.btc_rpc_user,
            &cfg.btc_rpc_pass,
            cfg.btc_rpc_cert.as_deref(),
            cfg.network,
        )?);
        // 载入用户 P2WSH 充值脚本注册表（不存在 = 空集，不报错）。载入失败必须**中止启动**：
        // 带着半份 watch 集跑起来，那些用户的充值会变成"看得见但花不掉"，而故障要等到提现
        // 时才暴露。
        let generation_entries: Vec<(u64, String)> = if cfg.tss_generations.is_empty() {
            vec![(0, cfg.tss_pubkey_hex.clone())]
        } else {
            cfg.tss_generations
                .iter()
                .map(|g| (g.generation, g.pubkey.clone()))
                .collect()
        };
        let generation_refs: Vec<(u64, &str)> = generation_entries
            .iter()
            .map(|(g, p)| (*g, p.as_str()))
            .collect();
        let current_generation = cfg.current_generation;
        if !generation_entries
            .iter()
            .any(|(g, _)| *g == current_generation)
        {
            return Err(anyhow!(
                "current TSS generation {current_generation} is not among the configured generations"
            ));
        }
        let mut wallet = BtcWallet::new_multi(
            rpc.clone(),
            &generation_refs,
            current_generation,
            cfg.network,
        )?
        .with_user_scripts_path(cfg.user_scripts_path());
        wallet.load_user_scripts()?;
        let tss_address = wallet.address().clone();
        let tss_script = wallet.script().clone();
        let shared_seal_script = wallet.shared_seal_script().clone();
        let shared_seal_witness_script = wallet.shared_seal_witness_script().clone();
        let chain_net = network_to_chainnet(cfg.network);
        let local_anchors = Arc::new(Mutex::new(HashMap::new()));
        let resolver = BtcdResolver {
            rpc: rpc.clone(),
            chain_net,
            local_anchors: local_anchors.clone(),
        };

        let mut engine = Self {
            cfg,
            stock: Some(stock),
            stock_poisoned: None,
            rollback_fail_for_test: None,
            ledger,
            builds,
            build_retain_confirmations: build_retain_confirmations_from_env(),
            last_prune: None,
            wallet,
            rpc,
            chain_net,
            tss_script,
            tss_address,
            shared_seal_script,
            shared_seal_witness_script,
            resolver,
            pending_withdrawals: HashMap::new(),
            pending_consolidations: HashMap::new(),
            local_anchors,
            claim_resolver: None,
        };
        // Declared contracts are part of startup, not of the first request that needs them: a
        // declaration that does not hold up must fail the start (see the method). They run before
        // the consistency check below on purpose — re-adopting is how a ledger whose Stock was lost
        // gets repaired, so a deployment that declares its contracts can heal itself.
        engine.apply_declared_contracts()?;
        engine.verify_stock_matches_ledger()?;
        engine.load_pending_consolidations()?;
        engine.recover_pending_settlements()?;
        Ok(engine)
    }

    /// Ensure every finalized withdrawal has a terminal chain33-burn mapping, backfilling from
    /// the archived build when the ledger predates `finalized_withdrawal_requests`. Returns
    /// `true` if the ledger was changed (the caller persists it atomically).
    ///
    /// Backfill failures (missing/pruned/corrupt archive, missing digest, txid mismatch,
    /// commitment-less archive, conflicting mapping) do **not** abort startup: they are logged
    /// as warnings and the entry is left unmapped, which makes the withdrawal build guard
    /// (`has_unmapped_finalized_withdrawals`) fail closed rather than bricking the whole sidecar.
    fn migrate_finalized_withdrawal_requests(ledger: &mut Ledger, builds: &BuildStore) -> bool {
        if ledger.finalized_withdrawals.is_empty() {
            return false;
        }
        let mut mapped: std::collections::BTreeSet<String> = ledger
            .finalized_withdrawal_requests
            .values()
            .cloned()
            .collect();
        let entries: Vec<(String, FinalizedWithdrawalRec)> = ledger
            .finalized_withdrawals
            .iter()
            .map(|(txid, fin)| (txid.clone(), fin.clone()))
            .collect();
        let mut changed = false;
        for (txid, fin) in entries {
            if mapped.contains(&txid) {
                continue;
            }
            let burn_key = match Self::recover_finalized_burn_key(&txid, &fin, builds) {
                Ok(key) => key,
                Err(e) => {
                    eprintln!(
                        "rgb-sidecar: ledger migration could not backfill the chain33 burn mapping \
                         for finalized withdrawal {txid} ({e:#}); leaving it unmapped — withdrawal \
                         builds that could create a new payout will fail closed until this is \
                         resolved (restore the build archive or reconcile the ledger manually)"
                    );
                    continue;
                }
            };
            if let Some(existing) = ledger.finalized_withdrawal_requests.get(&burn_key) {
                if existing != &txid {
                    eprintln!(
                        "rgb-sidecar: ledger migration found a conflicting chain33 burn mapping \
                         {burn_key} -> {existing} for finalized withdrawal {txid}; leaving it \
                         unmapped — withdrawal builds that could create a new payout will fail \
                         closed until this is resolved"
                    );
                    continue;
                }
            } else {
                ledger
                    .finalized_withdrawal_requests
                    .insert(burn_key, txid.clone());
                changed = true;
            }
            mapped.insert(txid);
        }
        changed
    }

    /// Recover the chain33 burn hash mapped to a finalized withdrawal from its archived build.
    fn recover_finalized_burn_key(
        txid: &str,
        fin: &FinalizedWithdrawalRec,
        builds: &BuildStore,
    ) -> Result<String> {
        let digest = fin
            .seal_set_digest
            .as_deref()
            .ok_or_else(|| anyhow!("the finalized record has no build archive digest"))?;
        let rec = builds
            .get_by_digest(digest)?
            .ok_or_else(|| anyhow!("build archive {digest} is missing"))?;
        if rec.txid != txid {
            bail!(
                "build archive {digest} holds txid {} instead of {txid}",
                rec.txid
            );
        }
        let psbt = Psbt::deserialize(&hex_decode(&rec.psbt_hex)?)
            .map_err(|e| anyhow!("build archive {digest}: bad psbt: {e}"))?;
        let archived_txid = psbt.unsigned_tx.compute_txid();
        if archived_txid.to_string() != txid {
            bail!(
                "build archive {digest}: archived PSBT txid {archived_txid} does not match \
                 finalized txid {txid}"
            );
        }
        let hash = Self::withdrawal_commitment_hash(&psbt.unsigned_tx).ok_or_else(|| {
            anyhow!("the archived withdrawal transaction has no valid rgbx:withdraw commitment")
        })?;
        Ok(hex_encode(&hash))
    }

    /// Restore persisted pending consolidation builds into memory and confirm their seal
    /// reservations are present (the ledger snapshot writes both atomically). A conflict means the
    /// ledger is inconsistent; fail startup rather than silently share or drop seals.
    fn load_pending_consolidations(&mut self) -> Result<()> {
        let records: Vec<(String, PendingConsolidationRec)> = self
            .ledger
            .pending_consolidations
            .iter()
            .map(|(k, v)| (k.clone(), v.clone()))
            .collect();
        for (txid, rec) in records {
            let input_outpoints = rec
                .input_outpoints
                .iter()
                .map(|s| {
                    OutPoint::from_str(s).map_err(|e| {
                        anyhow!("pending consolidation {txid}: bad input outpoint {s:?}: {e}")
                    })
                })
                .collect::<Result<Vec<_>>>()?;
            let all_input_outpoints = rec
                .all_input_outpoints
                .iter()
                .map(|s| {
                    OutPoint::from_str(s).map_err(|e| {
                        anyhow!("pending consolidation {txid}: bad input outpoint {s:?}: {e}")
                    })
                })
                .collect::<Result<Vec<_>>>()?;
            let all_input_prevouts = rec
                .all_input_prevouts
                .iter()
                .map(|p| {
                    Ok(TxOut {
                        value: bitcoin::Amount::from_sat(p.value_sat),
                        script_pubkey: ScriptBuf::from_bytes(hex_decode(&p.script_hex)?),
                    })
                })
                .collect::<Result<Vec<TxOut>>>()?;
            let fascia = fascia_from_bytes(&hex_decode(&rec.fascia_hex)?)
                .map_err(|e| anyhow!("pending consolidation {txid}: bad fascia: {e:#}"))?;
            self.ledger.reserve_seals(&txid, &rec.input_outpoints)?;
            self.pending_consolidations.insert(
                txid,
                PendingConsolidation {
                    asset_id: rec.asset_id,
                    asset_symbol: rec.asset_symbol,
                    input_outpoints,
                    all_input_outpoints,
                    all_input_prevouts,
                    total_amount: rec.total_amount,
                    fascia,
                },
            );
        }
        Ok(())
    }

    /// Reconcile pending settlements persisted before `accept_transfer`. If the Stock indexes an
    /// allocation at the recorded recipient outpoint, the transfer was accepted and the ledger
    /// updates are applied; otherwise the pending record is discarded (nothing was committed).
    fn recover_pending_settlements(&mut self) -> Result<()> {
        if self.ledger.pending_settlements.is_empty() {
            return Ok(());
        }
        let pending: Vec<PendingSettlementRec> =
            self.ledger.pending_settlements.values().cloned().collect();
        for p in pending {
            let accepted = self
                .stock_has_assignment(&p.asset_id, &p.recipient_outpoint)
                .with_context(|| {
                    format!(
                        "recover pending settlement {}: check Stock assignment at {}",
                        p.receive_id, p.recipient_outpoint
                    )
                })?;
            self.ledger.pending_settlements.remove(&p.receive_id);
            if accepted {
                for opout in &p.terminal_opouts {
                    self.ledger.mark_opout_spent(opout.clone());
                }
                let already_settled = self
                    .ledger
                    .receive(&p.receive_id)
                    .map(|r| r.status == recv_status::SETTLED)
                    .unwrap_or(false);
                if self.ledger.receive(&p.receive_id).is_some() && !already_settled {
                    self.ledger.mark_settled(
                        &p.receive_id,
                        p.recipient_amount,
                        &p.asset_id,
                        &p.txid,
                        p.vout,
                    )?;
                }
                self.ledger.upsert_seal(SealTxOut {
                    outpoint: p.recipient_outpoint.clone(),
                    asset_id: p.asset_id.clone(),
                    asset_symbol: p.asset_symbol.clone(),
                    amount: p.recipient_amount,
                    btc_value: p.btc_value,
                    maturity_height: 0,
                    status: SealStatus::PendingMint,
                    secret_seal_hex: None,
                    min_confirmations: p.min_confirmations,
                });
                for seal in p.additional_seals {
                    if !self.ledger.seals.contains_key(&seal.outpoint) {
                        self.ledger.upsert_seal(seal);
                    }
                }
                for closed in &p.closed_seals {
                    if let Some(s) = self.ledger.seals.get_mut(closed) {
                        s.status = SealStatus::Consumed;
                    }
                }
            } else {
                eprintln!(
                    "recovery: discarding pending settlement {} (Stock has no assignment at {})",
                    p.receive_id, p.recipient_outpoint
                );
            }
        }
        self.save()?;
        Ok(())
    }

    /// Access the RGB stock. Fails closed once a failed finalize rollback has poisoned the stock:
    /// every stock-using operation must report that error instead of running on an empty database.
    pub fn stock(&self) -> Result<&SqliteStock> {
        match self.stock.as_ref() {
            Some(stock) => Ok(stock),
            None => Err(self.stock_poisoned_error()),
        }
    }

    fn stock_mut(&mut self) -> Result<&mut SqliteStock> {
        if self.stock.is_none() {
            return Err(self.stock_poisoned_error());
        }
        Ok(self.stock.as_mut().expect("checked above"))
    }

    /// Whether the engine's stock has been poisoned by a failed rollback and now rejects every
    /// stock operation until the sidecar is restarted.
    pub fn is_stock_poisoned(&self) -> bool {
        self.stock.is_none()
    }

    /// Test-only fault injection: make the next `rollback_stock` fail at `phase`.
    #[doc(hidden)]
    pub fn fail_next_rollback_for_test(&mut self, phase: RollbackFailurePhase) {
        self.rollback_fail_for_test = Some(phase);
    }

    fn stock_poisoned_error(&self) -> anyhow::Error {
        let reason = self
            .stock_poisoned
            .as_deref()
            .unwrap_or("the stock was closed without a successful reopen");
        anyhow!(
            "RGB stock is unavailable: a failed finalize rollback left the stock poisoned \
             ({reason}). Refusing to serve on an empty placeholder Stock. Restart the sidecar \
             after verifying the RGB stock database {} (restore a consistent backup if the \
             rollback could not restore it).",
            stock_path(&self.cfg.stock_dir()).display()
        )
    }

    fn poison_stock(&mut self, reason: String) {
        self.stock = None;
        self.stock_poisoned = Some(reason);
    }

    fn injected_rollback_failure(&mut self, phase: RollbackFailurePhase) -> Result<()> {
        if self.rollback_fail_for_test == Some(phase) {
            self.rollback_fail_for_test = None;
            return Err(anyhow!("injected {phase:?} failure (test hook)"));
        }
        Ok(())
    }

    fn stock_has_assignment(&self, asset_id: &str, outpoint: &str) -> Result<bool> {
        let contract_id = ContractId::from_str(asset_id)
            .map_err(|e| anyhow!("bad contract id {asset_id:?}: {e}"))?;
        let (txid_str, vout) = split_outpoint(outpoint)?;
        let txid = bitcoin::Txid::from_str(&txid_str)
            .map_err(|e| anyhow!("bad outpoint txid {txid_str:?}: {e}"))?;
        let op = OutPoint { txid, vout };
        let assignments = self
            .stock()?
            .contract_assignments_for(contract_id, [op])
            .map_err(|e| anyhow!("query Stock assignments: {e:?}"))?;
        Ok(assignments.values().any(|assigns| !assigns.is_empty()))
    }

    /// Persist the sidecar's own bookkeeping.
    ///
    /// The RGB stock needs no flush: every stock operation commits its own SQL transaction and
    /// raises any write failure to its caller, so by the time the ledger is written the RGB state
    /// is already durable. A stock operation that failed never reaches this point. A poisoned
    /// stock also refuses ledger writes: with no usable RGB state the two stores are diverged.
    pub fn save(&mut self) -> Result<()> {
        self.stock()?;
        self.ledger.save(&self.cfg.ledger_path())?;
        Ok(())
    }

    /// Snapshot the RGB stock database before a finalize merges a fascia into it, so a failed
    /// ledger write can restore both stores together.
    fn snapshot_stock(&self) -> Result<StockSnapshot> {
        self.stock()?;
        StockSnapshot::take(&stock_path(&self.cfg.stock_dir()))
            .map_err(|e| anyhow!("snapshot RGB stock before finalize: {e}"))
    }

    /// Restore the RGB stock from a snapshot taken before a finalize's mutations. The database
    /// file can only be overwritten with no open connection, so the stock's SQLite handle is
    /// closed, the snapshot is restored (atomically, see [`StockSnapshot::restore`]) and the stock
    /// is reopened.
    ///
    /// Fail-closed: if either the restore or the reopen fails the engine has no trustworthy stock,
    /// so it is poisoned ([`Self::poison_stock`]) — every later stock operation returns an error
    /// naming the failure and requiring a restart/repair. It never falls back to an empty in-memory
    /// stock, which would silently diverge from the ledger.
    fn rollback_stock(&mut self, snapshot: StockSnapshot) -> Result<()> {
        let old = match self.stock.take() {
            Some(stock) => stock,
            None => return Err(self.stock_poisoned_error()),
        };
        drop(old);

        let restored = self
            .injected_rollback_failure(RollbackFailurePhase::Restore)
            .and_then(|()| {
                snapshot
                    .restore()
                    .map_err(|e| anyhow!("restore RGB stock snapshot: {e}"))
            });
        if let Err(e) = restored {
            let reason = format!("restore RGB stock snapshot failed: {e:#}");
            self.poison_stock(reason.clone());
            return Err(anyhow!(
                "{reason} — RGB stock poisoned; restart the sidecar after verifying/restoring the database"
            ));
        }

        let reopened = self
            .injected_rollback_failure(RollbackFailurePhase::Reopen)
            .and_then(|()| {
                open_stock(&self.cfg.stock_dir()).map_err(|e| anyhow!("reopen RGB stock: {e}"))
            });
        match reopened {
            Ok(stock) => {
                self.stock = Some(stock);
                Ok(())
            }
            Err(e) => {
                let reason = format!("reopen RGB stock after rollback failed: {e:#}");
                self.poison_stock(reason.clone());
                Err(anyhow!(
                    "{reason} — RGB stock poisoned; restart the sidecar after verifying the database"
                ))
            }
        }
    }

    /// 归档保留窗口（确认数）：构建在"已 finalize **且**锚定交易确认满 N 块"之后才可以裁剪。
    pub fn build_retain_confirmations(&self) -> u32 {
        self.build_retain_confirmations
    }

    /// 覆盖归档保留窗口（部署用 env，测试直接用这个）。
    pub fn set_build_retain_confirmations(&mut self, n: u32) {
        self.build_retain_confirmations = n;
    }

    /// 裁剪可以裁剪的提现构建归档（见 [`crate::build_store`] 的"归档窗口"）。
    ///
    /// 判据全部来自**本地已持久化的证据**，不做额外 RPC、不猜：
    /// 1. `finalized_withdrawals` 里有该 txid ⇒ 转账已并入 Stock、seal 状态已落盘；
    /// 2. 有 change outpoint，且它的 seal `maturity_height > 0` ⇒ 钱包见过其确认高度；
    /// 3. `tip - maturity_height >= build_retain_confirmations`。
    ///
    /// 三条缺一不可，缺了就**不裁**（宁可留着归档，也不让重放取不回）。裁剪是"瘦身"不是"删除"：
    /// 留下墓碑，重放会撞上指名道姓的错误（见 `BuildStore::prune`）。
    pub fn prune_build_archives(&mut self) -> Result<u32> {
        if self.build_retain_confirmations == u32::MAX {
            return Ok(0); // 显式关掉（运维用）
        }
        let tip = self.rpc.get_block_count().unwrap_or(0) as u32;
        if tip == 0 {
            return Ok(0); // 没有链视图，不裁
        }
        let mut candidates: Vec<(String, String, u32)> = Vec::new();
        for fin in self.ledger.finalized_withdrawals.values() {
            let Some(digest) = fin.seal_set_digest.as_deref() else {
                continue; // pre-O3 记录：没有指向归档的指针，保守留着
            };
            let Some(change_outpoint) = fin.change_outpoint.as_deref() else {
                continue; // 没有 change seal ⇒ 拿不到确认高度的证明
            };
            let Some(seal) = self.ledger.seal(change_outpoint) else {
                continue;
            };
            if seal.maturity_height == 0 {
                continue; // 未确认（或钱包还没见过确认高度）
            }
            if tip.saturating_sub(seal.maturity_height) < self.build_retain_confirmations {
                continue;
            }
            candidates.push((digest.to_string(), fin.txid.clone(), seal.maturity_height));
        }
        let mut pruned = 0u32;
        let mut pruned_txids: Vec<String> = Vec::new();
        for (digest, txid, confirm_height) in candidates {
            // 单次上限：升级到 O3 后第一次 `sync()` 时，"历史上一整天以前的提现"全都成了候选，
            // 一万笔就是一万次文件重写 —— 那会是一次几十秒级的全局锁停顿。分多次跑完即可，
            // 裁剪本来就不急。
            if pruned >= MAX_PRUNES_PER_PASS {
                break;
            }
            if self.builds.prune_by_digest(
                &digest,
                Pruned {
                    btc_height: tip,
                    confirm_height,
                    reason: format!(
                        "finalized and confirmed {} blocks ago (retain window {} blocks)",
                        tip - confirm_height,
                        self.build_retain_confirmations
                    ),
                },
            )? {
                pruned += 1;
                pruned_txids.push(txid);
            }
        }
        // A finalized request must not keep a stale replay-index entry after its archive is
        // pruned (or was already pruned by an older build): the entry can only ever hit a
        // tombstone now. Drop it in the same ledger save. Terminal duplicate-payout protection
        // does NOT depend on this index: `finalized_withdrawal_requests` keeps the burn-hash
        // mapping (and `finalized_withdrawals` the digest) for the life of the ledger.
        if !pruned_txids.is_empty() {
            let previous_requests = self.ledger.withdrawal_requests.clone();
            self.ledger
                .withdrawal_requests
                .retain(|_, rec| !pruned_txids.contains(&rec.txid));
            if self.ledger.withdrawal_requests != previous_requests {
                if let Err(e) = self.save() {
                    self.ledger.withdrawal_requests = previous_requests;
                    return Err(e);
                }
            }
        }
        Ok(pruned)
    }

    pub fn tss_address(&self) -> &Address {
        &self.tss_address
    }

    pub fn tss_script(&self) -> &ScriptBuf {
        &self.tss_script
    }

    /// The shared seal script (where consolidated seals live) and its witnessScript.
    pub fn shared_seal_script(&self) -> &ScriptBuf {
        &self.shared_seal_script
    }

    pub fn shared_seal_witness_script(&self) -> &ScriptBuf {
        &self.shared_seal_witness_script
    }

    /// Bitcoin network (regtest/testnet/mainnet).
    pub fn network(&self) -> Network {
        self.cfg.network
    }

    /// Height of the chain tip (btcd `getblockcount`).
    pub fn synced_height(&self) -> u64 {
        self.rpc.get_block_count().unwrap_or(0)
    }

    /// 登记桥下发的用户脚本（C4，跨节点 watch 集分发）。
    ///
    /// **不采信下发内容**：每条按 `kind + user_id + 本侧车的 tssPub` 自己重新派生，program（以及
    /// 非空时的 witnessScript）与桥给的字节对不上就整批报错（见
    /// `BtcWallet::register_deposit_script_kind`）。返回 `(本次新增数, 登记后的全部条目)` ——
    /// 后者是**并集**，节点据此补齐自己没发放过的那些条目。
    pub fn register_deposit_scripts(
        &mut self,
        entries: &[DepositScriptRequest],
    ) -> Result<(u32, Vec<DepositScriptReply>)> {
        let mut accepted = 0u32;
        for entry in entries {
            let pk = ScriptBuf::from_bytes(entry.pk_script.clone());
            if self.wallet.register_deposit_script_kind(
                &entry.user_id,
                entry.kind,
                &pk,
                Some(&entry.witness_script),
            )? {
                accepted += 1;
            }
        }
        Ok((accepted, self.deposit_scripts()))
    }

    /// 已登记的用户脚本（并集，供调用方回显/对账）。
    pub fn deposit_scripts(&self) -> Vec<DepositScriptReply> {
        self.wallet
            .user_scripts()
            .into_iter()
            .map(|(pk, e)| DepositScriptReply {
                user_id: e.user_id,
                kind: e.kind,
                pk_script: pk.as_bytes().to_vec(),
                witness_script: e.witness_script.as_bytes().to_vec(),
            })
            .collect()
    }

    /// 扫集：把散在**用户 P2WSH** 上的充值 UTXO 归集回主池。
    ///
    /// 触发与时序（规格 §6① 选项 A：扫集是纯 UTXO 整理，不影响账，可懒执行/批量/闲时执行）：
    /// 由调用方（Go 桥的闲时 ticker）决定何时来问；本函数只回答"现在值不值得扫"：
    ///   - 只取用户充值脚本的 UTXO，且**排除任何承载 RGB 状态的 outpoint**（那是 seal，花它必须
    ///     走 RGB 转移，不能当普通 BTC 扫走）；
    ///   - 确认数不足的不要；
    ///   - **逐个**丢掉不经济的 UTXO（花掉它自己的边际手续费已吃掉它的价值，见
    ///     `build_sweep_from_utxos` 的公式）：留在原地，等费率回落后下一轮再扫，不是错误；
    ///   - 过滤后少于 `min_utxos` 笔就返回 `None`（UTXO 太少时扫集的手续费不划算，等它攒够）。
    ///
    /// **【不变式·冻结】归集目标只有一个：主池 TSS 脚本**（规格 §2.3(b)：桥的任何自有付款都不得
    /// 落到用户 P2WSH —— 那笔付款会被该用户回头当成充值证明再认领一次）。因此本交易只有一个输出，
    /// 且一定是主池脚本：**没有"找零回原用户脚本"这种形态**。
    pub fn build_sweep(
        &mut self,
        fee_rate: u64,
        min_utxos: u32,
        min_confirmations: u32,
    ) -> Result<Option<SweepBuild>> {
        let best = self.rpc.get_block_count().unwrap_or(0) as u32;
        let utxos: Vec<WalletUtxo> = self
            .wallet
            .list_unspent_user_deposits()
            .into_iter()
            .filter(|u| !self.ledger.seals.contains_key(&u.outpoint.to_string()))
            .filter(|u| confirmations_of(u, best) >= min_confirmations)
            .collect();
        self.build_sweep_from_utxos(utxos, fee_rate, min_utxos)
    }

    /// `build_sweep` 的纯构造部分：给定候选 UTXO，决定值不值得扫并组装交易
    /// （与钱包/账本的发现过程分开，便于单测直接喂候选集）。
    fn build_sweep_from_utxos(
        &self,
        mut utxos: Vec<WalletUtxo>,
        fee_rate: u64,
        min_utxos: u32,
    ) -> Result<Option<SweepBuild>> {
        // Per-UTXO economics: sweeping the UTXO contributes one P2WSH input, whose marginal fee is
        // `SWEEP_P2WSH_INPUT_VBYTES * fee_rate`. The swept value also has to leave a non-dust output,
        // so an input that nets less than `SWEEP_DUST_LIMIT` after paying its own marginal fee is a
        // net loss for the pool:
        //
        //     value - SWEEP_P2WSH_INPUT_VBYTES * fee_rate <= SWEEP_DUST_LIMIT
        //     => value <= SWEEP_P2WSH_INPUT_VBYTES * fee_rate + SWEEP_DUST_LIMIT   (skip)
        //
        // These UTXOs are left untouched on the user deposit script (no error, no protocol change):
        // they do not block the economical ones, and they become sweepable again on their own once
        // the fee rate falls. Saturating arithmetic keeps a nonsensical fee rate from panicking.
        let uneconomical_below = SWEEP_P2WSH_INPUT_VBYTES
            .saturating_mul(fee_rate)
            .saturating_add(SWEEP_DUST_LIMIT);
        let candidate_count = utxos.len();
        utxos.retain(|u| u.value > uneconomical_below);
        let skipped = candidate_count - utxos.len();
        if skipped > 0 {
            eprintln!(
                "sweep: skipped {skipped} uneconomical user deposit utxo(s) with value <= \
                 {uneconomical_below} sat at fee_rate {fee_rate} sat/vB; they stay on the user \
                 scripts until the fee rate falls"
            );
        }
        // The filter runs before the `min_utxos` gate on purpose: if too few economical UTXOs are
        // left, the whole round waits for the next one instead of sweeping an under-sized batch.
        if (utxos.len() as u32) < min_utxos {
            return Ok(None);
        }
        // 单笔上限：一笔塞进上万个输入会超出标准交易的大小上限（中继直接拒），也把一次扫集的
        // 失败面放得过大。取面额最大的若干笔（合并的目的就是把零散 UTXO 变成一笔大额主池 UTXO，
        // 所以按面额取大是对的），再按 outpoint 排序得到确定性顺序
        // （同一批 UTXO ⇒ 同一笔未签交易 ⇒ 同一 txid，便于重试/排障）。
        utxos.sort_by(|a, b| {
            b.value
                .cmp(&a.value)
                .then_with(|| a.outpoint.to_string().cmp(&b.outpoint.to_string()))
        });
        utxos.truncate(SWEEP_MAX_INPUTS as usize);
        utxos.sort_by_key(|u| u.outpoint.to_string());

        let n = utxos.len() as u64;
        // 费估算：P2WSH(CHECKSIG, 71 字节 witnessScript) 输入 ≈ 79 vbytes（41 非见证字节 +
        // 147 字节见证），按 100 取上界（宁可略多付，也不让交易因低估费而永远不上链）；
        // 输出是一个 P2WPKH（8 + 1 + 22）。
        let est_vbytes =
            SWEEP_TX_OVERHEAD_VBYTES + SWEEP_P2WSH_INPUT_VBYTES * n + SWEEP_P2WPKH_OUTPUT_VBYTES;
        let fee = est_vbytes * fee_rate;
        let input_value: u64 = utxos.iter().map(|u| u.value).sum();
        if input_value <= fee + SWEEP_DUST_LIMIT {
            // 有可扫的 UTXO 却扫不动：费率高到把归集额吃光。响亮失败（调用方按 tick 重试），
            // 不静默地什么都不做 —— 否则"扫集一直没发生"没有任何线索。
            return Err(anyhow!(
                "sweep of {n} user deposit utxo(s) ({input_value} sat) cannot cover fee {fee} sat \
                 plus dust; fee_rate {fee_rate} sat/vB is too high for the amount being swept"
            ));
        }

        let all_inputs: Vec<OutPoint> = utxos.iter().map(|u| u.outpoint).collect();
        let tx = Transaction {
            version: bitcoin::transaction::Version::TWO,
            lock_time: LockTime::ZERO,
            input: all_inputs
                .iter()
                .map(|o| TxIn {
                    previous_output: *o,
                    script_sig: ScriptBuf::new(),
                    sequence: Sequence::MAX,
                    witness: Witness::new(),
                })
                .collect(),
            // 只有一个输出：主池。没有 OP_RETURN（本交易不带任何 RGB 承诺），也没有找零输出
            // （归集额减费后全部进主池）—— 输出集合小到不可能把币付给用户脚本。
            output: vec![TxOut {
                value: bitcoin::Amount::from_sat(input_value - fee),
                script_pubkey: self.tss_script.clone(),
            }],
        };
        let mut psbt = Psbt::from_unsigned_tx(tx)?;
        fill_psbt_inputs(
            &mut psbt,
            &all_inputs,
            &utxos,
            &self.tss_script,
            &|script| self.wallet.witness_script_for(script),
        )?;
        let txid = psbt.get_txid();
        Ok(Some(SweepBuild {
            psbt,
            txid,
            input_count: all_inputs.len() as u32,
            input_value,
            fee,
        }))
    }

    /// 定稿一笔扫集：解出交易并**重新核对不变式**，再交给调用方广播。
    ///
    /// 这里再核一遍不是多余的：签名方与构建方可能是不同的节点（签名节点只看得到 PSBT 字节），
    /// 而"桥的自有付款不得落到用户 P2WSH"是资金安全级的约束 —— 广播前的最后一道必须自己算，
    /// 不依赖构建方自称。
    ///   - **每个输出脚本都必须是主池脚本**（归集目标只有主池）；
    ///   - 每个输入都必须是**已登记的用户充值脚本**，且 PSBT 里带了它自己的 witnessScript
    ///     （否则那笔 UTXO 花不掉，等于签了一笔必然无效的交易）。
    pub fn finalize_sweep(&self, signed_psbt: &Psbt) -> Result<(Txid, Transaction)> {
        let tx = signed_psbt.clone().extract_tx()?;
        for (i, out) in tx.output.iter().enumerate() {
            if out.script_pubkey != self.tss_script {
                return Err(anyhow!(
                    "sweep output {i} pays {} which is not the main pool script: bridge-owned payments \
                     must never land on a user P2WSH deposit script",
                    hex_encode(out.script_pubkey.as_bytes())
                ));
            }
        }
        if tx.output.is_empty() {
            return Err(anyhow!("sweep tx has no output"));
        }
        if signed_psbt.inputs.len() != tx.input.len() {
            return Err(anyhow!("sweep psbt input count mismatch"));
        }
        for (i, input) in signed_psbt.inputs.iter().enumerate() {
            let prev = input
                .witness_utxo
                .as_ref()
                .ok_or_else(|| anyhow!("sweep input {i} has no witness utxo"))?
                .script_pubkey
                .clone();
            // 这里必须只认 **BTC 充值脚本**：`witness_script_for` 现在还认识共享 seal 脚本
            // （合并 output 的 scriptCode），但共享 seal 承载 RGB 状态，扫走它会直接丢状态。
            let registered = self
                .wallet
                .btc_deposit_witness_script_for(&prev)
                .ok_or_else(|| {
                    anyhow!(
                        "sweep input {i} pays {} which is not a registered BTC deposit script",
                        hex_encode(prev.as_bytes())
                    )
                })?;
            // 这一步判的是"**真正会被执行的那个脚本**就是登记的那份"。两种承载形态都要认：
            //
            //   - 未 finalize 的 PSBT：脚本在 `PSBT_IN_WITNESS_SCRIPT` 里（TSS 签名器拿它当
            //     BIP143 scriptCode）；
            //   - 已 finalize 的 PSBT：**线格式里没有 witness_script 了** —— btcd 的 PSBT
            //     序列化器（`partial_input.go`：`if FinalScriptSig == nil && FinalScriptWitness
            //     == nil { ... 写 partial_sigs/sighash/redeem/witness_script }`）在输入 finalize
            //     之后就不再写这些字段，脚本只活在 final witness 的栈顶。C3 的注释说"witnessScript
            //     保留"只对内存结构成立，序列化后并不成立（E2E 实测：签名节点交回来的已签 PSBT
            //     在这里被判成"没有 witness script"）。
            //
            // 判据取栈顶而不是重新从 (userID, tssPub) 派生：栈顶就是实际执行的那份脚本，
            // 与登记逐字节相等即"这笔 UTXO 花的正是我们登记过的充值脚本"。
            match input.final_script_witness.as_ref() {
                Some(witness) => {
                    let top = witness
                        .last()
                        .ok_or_else(|| anyhow!("sweep input {i}: empty final witness"))?;
                    if top != registered.as_bytes() {
                        return Err(anyhow!(
                            "sweep input {i}: the script the witness actually runs ({}) is not the \
                             registered deposit script ({})",
                            hex_encode(top),
                            hex_encode(registered.as_bytes())
                        ));
                    }
                }
                None => match input.witness_script.as_ref() {
                    Some(ws) if ws.as_bytes() == registered.as_bytes() => {}
                    Some(ws) => {
                        return Err(anyhow!(
                        "sweep input {i}: psbt witness script ({}) is not the registered deposit \
                             script ({})",
                        hex_encode(ws.as_bytes()),
                        hex_encode(registered.as_bytes())
                    ))
                    }
                    None => {
                        return Err(anyhow!(
                            "sweep input {i} carries neither a final witness nor a witness script \
                             (its BIP143 scriptCode), the input cannot be signed"
                        ))
                    }
                },
            }
        }
        Ok((tx.compute_txid(), tx))
    }

    /// Current BTC UTXO set of the single TSS script (watch-only), from btcd.
    pub fn list_unspent_btc(&self) -> Result<Vec<WalletUtxo>> {
        Ok(self.wallet.list_unspent())
    }

    // ===================================================================
    // Contract adoption + asset issuance
    //
    // A contract enters this sidecar in exactly one way: `adopt_contract`, fed with the
    // contract's **genesis consignment**. Issuance below goes through the same door — it
    // builds a contract, exports those very bytes and adopts them, so a contract this bridge
    // issued is learned exactly like one Tether issued. There is no privileged shortcut.
    //
    // Adopting is about *knowledge only*: it never writes a seal. The genesis seal of an
    // adopted contract belongs to its issuer (an outpoint this bridge has never owned), so
    // recording it would count somebody else's balance as ours. Balance is claimed separately
    // and only by the issuer path, which proves the outpoint against the TSS wallet first.
    // ===================================================================

    /// Adopt an externally produced contract from its genesis consignment bytes: parse →
    /// validate → import into the Stock → register the asset under `symbol`.
    ///
    /// `symbol` is this sidecar's own name for the asset (the gRPC `asset_symbol`); the rest of
    /// the record is read from the contract itself, so the caller cannot misdescribe it.
    ///
    /// `expected_asset_id`, when given, is the contract id the caller *declared* — a deployment
    /// states which contract it means, and the bytes must be that contract. Comparing them is
    /// what turns "the wrong consignment got mounted / the config drifted" into a startup
    /// failure instead of a silently wrong asset.
    ///
    /// Writes **no** seal: see the section comment above.
    pub fn adopt_contract(
        &mut self,
        genesis_bytes: &[u8],
        symbol: &str,
        expected_asset_id: Option<&str>,
    ) -> Result<AssetRec> {
        if symbol.is_empty() {
            return Err(anyhow!("adopt_contract: empty symbol"));
        }
        let consignment = contract_from_bytes_with_resolver(genesis_bytes, Some(&self.resolver))?;
        let contract_id = consignment.contract_id();
        let asset_id = contract_id.to_string();
        if let Some(expected) = expected_asset_id {
            if expected != asset_id {
                return Err(PermanentError(format!(
                    "the declared assetId {expected} is not the contract in the consignment \
                     ({asset_id})"
                ))
                .into());
            }
        }

        // One contract ⇔ one sidecar symbol. Both directions are refused explicitly: silently
        // re-pointing a symbol would strand every seal and receive already recorded under it,
        // and mapping one contract to two symbols would split the same balance in two.
        //
        // (Decided with short immutable borrows and acted on afterwards, because the idempotent
        // case below needs to mutate the Stock.)
        let already = self
            .ledger
            .assets
            .values()
            .find(|a| a.symbol == symbol && a.asset_id == asset_id)
            .cloned();
        if let Some(existing) = already {
            // Idempotent re-adopt — but not a no-op: the ledger knowing an asset does not mean the
            // Stock holds its contract. A ledger that outlived its Stock (a restore that brought
            // back `ledger.json` only) is repaired right here, from the genesis consignment the
            // caller handed us.
            if !self.stock_has_contract(contract_id)? {
                self.import_genesis(consignment)?;
            }
            return Ok(existing);
        }
        if let Some(clash) = self.ledger.assets.values().find(|a| a.symbol == symbol) {
            return Err(PermanentError(format!(
                "symbol {symbol} is already registered for contract {} (refusing to re-point it \
                 at {asset_id})",
                clash.asset_id
            ))
            .into());
        }
        if let Some(clash) = self.ledger.assets.values().find(|a| a.asset_id == asset_id) {
            return Err(PermanentError(format!(
                "contract {asset_id} is already registered as {} (one contract, one symbol)",
                clash.symbol
            ))
            .into());
        }

        let described = self.import_genesis(consignment)?;

        // "Adoptable, but it must be loud": a contract that does not state its precision is still
        // adopted (refusing it over a missing descriptive field would be worse — the same
        // reasoning as `describe_contract`), but the sidecar says so here, and the bridge refuses
        // to serve the asset instead of scaling amounts by a number nobody stated. The warning
        // fires on every adopt of such a contract, including the one at startup.
        if described.precision.is_none() {
            eprintln!(
                "WARNING: contract {asset_id} (symbol {symbol}) does not declare its precision \
                 (its schema has no `spec` global): adopted, but its amounts have no scale. The \
                 asset is reported with precision=unknown, and the bridge refuses to start for it \
                 until the deployment's rgb20.contracts[].precision is reconciled with the \
                 contract -- amounts must never be scaled by a guess."
            );
        }

        let asset = AssetRec {
            asset_id,
            symbol: symbol.to_string(),
            schema: described.schema,
            schema_id: described.schema_id,
            precision: described.precision,
            issued_supply: described.issued_supply,
            // Exactly the bytes we were handed: this is what a later Stock rebuild re-imports.
            genesis_consignment_hex: hex_encode(genesis_bytes),
        };
        self.ledger.upsert_asset(asset.clone());
        self.save()?;
        Ok(asset)
    }

    /// Validate a genesis consignment and put the contract into the Stock (and only that — no
    /// ledger record, no seal: see [`Self::adopt_contract`] and [`Self::claim_genesis_seal`]).
    ///
    /// Returns what the contract says about itself, read before the Stock takes ownership of it.
    fn import_genesis(
        &mut self,
        consignment: Consignment<false>,
    ) -> Result<ContractSelfDescription> {
        // The consignment carries only a schema id, so the rules must come from the schemas this
        // sidecar trusts. An unknown schema is an error, never a default.
        let valid = self
            .validate_consignment_checked(
                consignment,
                &self.resolver,
                self.claim_resolver.as_deref(),
            )
            .map_err(|e| anyhow!("genesis consignment invalid: {e}"))?;
        // Best effort: a schema without the standard `spec` global is still adopted, it just cannot
        // describe its own ticker/precision. The description is read from the validated bytes
        // under the same rules; the schema definition itself is already in the stock, which is
        // what `consignment_data` requires and why this does not change what is described.
        let data = self
            .stock()?
            .consignment_data(&valid)
            .map_err(|e| anyhow!("read genesis contract data: {e:?}"))?;
        let described = describe_contract(&data);
        let resolver = BtcdResolver {
            rpc: self.rpc.clone(),
            chain_net: self.chain_net,
            local_anchors: self.local_anchors.clone(),
        };
        self.stock_mut()?
            .import_contract(valid, resolver)
            .map_err(|e| anyhow!("import contract: {e:?}"))?;
        Ok(described)
    }

    /// Whether the Stock holds this contract (its genesis/state), i.e. whether anything can be
    /// spent or received for it. The ledger's `assets` and the Stock are two files that a restore
    /// can separate, which is what the two callers of this check are about.
    fn stock_has_contract(&self, contract_id: ContractId) -> Result<bool> {
        Ok(self.stock()?.contract_state(contract_id).is_ok())
    }

    /// Every asset the ledger carries must also be a contract the Stock holds.
    ///
    /// Checked at startup, and it **fails the start** rather than warning. The two files are
    /// written independently, so a backup/restore (or a disk-level rollback) can bring back a
    /// `ledger.json` that lists an asset whose RGB state is gone. Nothing detects that today: the
    /// sidecar comes up, reports a balance built from seals it can never spend, accepts deposits it
    /// cannot settle, and fails — much later, far from the cause, with errors about outpoints and
    /// transitions that read like consensus bugs. A warning would leave the bridge serving a lie,
    /// so the only honest options are "stop" or "repair", and repair is the job of
    /// `adopt_contract` (see `open`): a deployment that declares its contracts heals itself before
    /// this check runs. For an asset nobody declares, the operator gets this error and a decision
    /// to make, which is where that decision belongs.
    fn verify_stock_matches_ledger(&self) -> Result<()> {
        for asset in self.ledger.assets.values() {
            let contract_id = ContractId::from_str(&asset.asset_id).map_err(|e| {
                anyhow!(
                    "ledger asset {} has an unparsable contract id {:?}: {e}",
                    asset.symbol,
                    asset.asset_id
                )
            })?;
            if !self.stock_has_contract(contract_id)? {
                return Err(anyhow!(
                    "ledger asset {} ({}) is not in the RGB stock ({}): the sidecar state is \
                     inconsistent — a partial restore, or a stock lost/rolled back while \
                     ledger.json survived. Refusing to start: every deposit and withdrawal for \
                     this asset would fail later, nowhere near this cause. Restore a consistent \
                     backup, or declare the contract so it is re-adopted from its genesis \
                     consignment (see RGB_SIDECAR_CONTRACTS).",
                    asset.symbol,
                    asset.asset_id,
                    self.cfg.stock_dir().display()
                ));
            }
        }
        Ok(())
    }

    /// Configure the external bridge view used to confirm RGB `Claim`s.
    ///
    /// Only BFA `mint` transitions push one. Without this, a consignment carrying mint history is
    /// rejected with an error naming the unconfirmed claims — never accepted on the strength of
    /// its own bytes alone.
    pub fn set_claim_resolver(&mut self, resolver: Box<dyn ResolveClaim + Send + Sync>) {
        self.claim_resolver = Some(resolver);
    }

    /// Validate a consignment **including** the external claims its schema pushes.
    ///
    /// This is the single validation entry point for both genesis and transfer consignments. It
    /// runs the deterministic phase, resolves witnesses through `witness_resolver`, and only then
    /// handles claims:
    ///
    /// * IFA (and any schema whose scripts never call `plc`) has no claims, so this is exactly the
    ///   old `Consignment::validate` behaviour.
    /// * BFA `mint` pushes a [`Claim::Lock`]. The contract commits to its `bridgeLocation`, which is
    ///   what a claim resolver is checked against, and every field of the claim (opid, witness tx,
    ///   amount, `beforeBlock`) must be confirmed by it. With no resolver configured, the
    ///   consignment is refused — silently dropping the claim would accept a mint nobody verified.
    fn validate_consignment_checked<const TRANSFER: bool>(
        &self,
        consignment: Consignment<TRANSFER>,
        witness_resolver: &impl ResolveWitness,
        claim_resolver: Option<&(dyn ResolveClaim + Send + Sync)>,
    ) -> Result<ValidConsignment<TRANSFER>> {
        validate_consignment_with(
            self.stock()?,
            self.chain_net,
            consignment,
            witness_resolver,
            claim_resolver,
        )
    }

    /// The opouts spent by a transfer consignment's **terminal** transition.
    ///
    /// Bundles are topologically ordered and the delivered transition is the DAG's only maximal
    /// element (see [`Self::inspect_opened_seals`]), so it is the last bundle. Ancestor inputs are
    /// history: they were already accepted once and re-checking them would reject every later
    /// delivery of the same contract.
    fn terminal_opouts(consignment: &Consignment<true>) -> Vec<Opout> {
        consignment
            .bundles
            .last()
            .map(|bundle| {
                bundle
                    .bundle()
                    .known_transitions
                    .iter()
                    .flat_map(|known| known.transition.inputs().into_iter())
                    .collect()
            })
            .unwrap_or_default()
    }

    /// Refuse a delivery whose terminal transition re-spends an allocation already consumed.
    ///
    /// RGB consensus cannot do this: the Stock deliberately indexes conflicting spenders of one
    /// opout (a reorg may need either). The Bitcoin seal behind the allocation ultimately settles
    /// the conflict, but a consignment is validated *before* its anchor is mined, so accepting it
    /// on consensus alone would let the same mint right (or the same allocation) be delivered
    /// twice. This is the single-use check at the point the sidecar takes ownership.
    fn ensure_terminal_opouts_unspent(&self, consignment: &Consignment<true>) -> Result<()> {
        self.ensure_opouts_unspent(&Self::terminal_opouts(consignment))
    }

    fn ensure_opouts_unspent(&self, opouts: &[Opout]) -> Result<()> {
        for opout in opouts {
            if self.ledger.is_opout_spent(&opout.to_string()) {
                return Err(anyhow!(
                    "RGB allocation {opout} was already spent by an accepted delivery: refusing \
                     a second spend (double mint/transfer)"
                ));
            }
        }
        Ok(())
    }

    fn record_terminal_opouts_spent(&mut self, consignment: &Consignment<true>) {
        for opout in Self::terminal_opouts(consignment) {
            self.ledger.mark_opout_spent(opout.to_string());
        }
    }

    /// Issue an RGB20 (IFA) fungible asset. The genesis seal is a real TSS UTXO.
    pub fn issue_asset(
        &mut self,
        symbol: &str,
        name: &str,
        precision: u8,
        issued_supply: u64,
    ) -> Result<AssetRec> {
        if let Some(a) = self.ledger.asset(symbol) {
            return Ok(a.clone());
        }
        let genesis_utxo = self.pick_genesis_utxo()?;
        self.issue_asset_at(symbol, name, precision, issued_supply, genesis_utxo)
    }

    /// Issue an asset at an explicit genesis outpoint (used by E2E / tests).
    ///
    /// Issuance = build + export + adopt: the contract is exported to the very genesis
    /// consignment an outside issuer would hand us, and then adopted through the one public
    /// door. The only thing that stays issuer-specific is the *balance*: the genesis UTXO is
    /// ours here, so `claim_genesis_seal` claims it (and proves it against the TSS wallet).
    pub fn issue_asset_at(
        &mut self,
        symbol: &str,
        name: &str,
        precision: u8,
        issued_supply: u64,
        genesis_utxo: OutPoint,
    ) -> Result<AssetRec> {
        let chain_net = self.chain_net;
        let rules = InflatableFungibleAsset::schema_rules();

        let spec = AssetSpec::with(symbol, name, precision_of(precision)?, None)?;
        let terms = ContractTerms {
            text: RicardianContract::default(),
            media: None,
        };
        let genesis_seal = BlindSeal::<Txid>::new_random(genesis_utxo.txid, genesis_utxo.vout);

        let builder = ContractBuilder::with(Identity::default(), rules, chain_net)
            .add_global_state("spec", spec)?
            .add_global_state("terms", terms)?
            .add_global_state("issuedSupply", Amount::from(issued_supply))?
            .add_global_state("maxSupply", Amount::from(issued_supply))?
            .add_fungible_state("assetOwner", genesis_seal, Amount::from(issued_supply))?;

        let valid_contract = builder.issue_contract()?;
        // The published artifact: a genesis consignment, the same bytes an external issuer
        // would publish and the same bytes we then adopt (and record for a Stock rebuild).
        let contract: rgbstd::containers::Contract =
            valid_contract.clone().into_consignment().into_contract();
        let genesis_bytes = consignment_to_bytes(&contract)?;

        // Ownership comes FIRST, and it is a pure check: a refused issuance (an outpoint this
        // bridge does not hold) must leave the sidecar untouched instead of registering a
        // contract it can never fund, or a seal nobody can spend.
        let owned = self.verify_genesis_seal_owned(genesis_utxo)?;
        let asset = self.adopt_contract(&genesis_bytes, symbol, None)?;
        self.claim_genesis_seal(&asset, owned, issued_supply as i64)?;
        Ok(asset)
    }

    /// Issue a BFA (`BridgedFungibleAsset`) contract at an explicit genesis outpoint.
    ///
    /// A BFA genesis is structurally different from IFA and that difference is the whole point:
    ///
    /// * `ticker`, `name` and `precision` are top-level globals (there is no `AssetSpec`), so the
    ///   contract describes itself without an IFA-shaped `spec`;
    /// * it grants a single `mintRight` and **no** `assetOwner` allocation, so genesis supply is
    ///   zero — tokens exist only after `mint` transitions;
    /// * it commits to the external bridge it is minted against (`bridgeLocation`), which is what
    ///   a mint's lock claim must be confirmed at.
    ///
    /// Nothing is claimed into the balance here. The genesis outpoint becomes the seal of the
    /// `mintRight`, which [`Self::mint_bfa`] later spends. It is still verified to be a TSS wallet
    /// UTXO, exactly like IFA issuance, because the mint's carrier transaction spends it and must
    /// be signable by the group.
    pub fn issue_bfa_asset_at(
        &mut self,
        symbol: &str,
        ticker: &str,
        name: &str,
        precision: u8,
        bridge: BridgeLocation,
        genesis_utxo: OutPoint,
    ) -> Result<AssetRec> {
        if let Some(a) = self.ledger.asset(symbol) {
            return Ok(a.clone());
        }
        let chain_net = self.chain_net;
        let rules = BridgedFungibleAsset::schema_rules();
        let terms = ContractTerms {
            text: RicardianContract::default(),
            media: None,
        };
        let mint_right = BlindSeal::<Txid>::new_random(genesis_utxo.txid, genesis_utxo.vout);

        let builder = ContractBuilder::with(Identity::default(), rules, chain_net)
            .add_global_state("ticker", UnicodeTicker::from_str(ticker)?)?
            .add_global_state("name", Name::from_str(name)?)?
            .add_global_state("precision", precision_of_bfa(precision)?)?
            .add_global_state("terms", terms)?
            .add_global_state("bridgeLocation", bridge)?
            .add_rights("mintRight", mint_right)?;

        let valid_contract = builder.issue_contract()?;
        let contract: rgbstd::containers::Contract =
            valid_contract.clone().into_consignment().into_contract();
        let genesis_bytes = consignment_to_bytes(&contract)?;

        // Ownership is checked before anything is written; see `issue_asset_at`.
        self.verify_genesis_seal_owned(genesis_utxo)?;
        self.adopt_contract(&genesis_bytes, symbol, None)
    }

    /// Pick a TSS UTXO for a BFA genesis and issue there (see [`Self::issue_bfa_asset_at`]).
    pub fn issue_bfa_asset(
        &mut self,
        symbol: &str,
        ticker: &str,
        name: &str,
        precision: u8,
        bridge: BridgeLocation,
    ) -> Result<AssetRec> {
        if let Some(a) = self.ledger.asset(symbol) {
            return Ok(a.clone());
        }
        let genesis_utxo = self.pick_genesis_utxo()?;
        self.issue_bfa_asset_at(symbol, ticker, name, precision, bridge, genesis_utxo)
    }

    /// Mint `amount` of an adopted BFA into `recipient_script`.
    ///
    /// This is the test/issuer-side counterpart of receiving a mint: it builds the `mint`
    /// transition, commits it to a carrier transaction, validates the resulting consignment
    /// (including the lock claim the BFA script pushes) and lands it in the Stock.
    ///
    /// The mint right is an **input** of the transition, so consensus itself enforces "who may
    /// mint" (only a holder of that allocation) and "at most once" (the allocation is consumed;
    /// a second mint has no mint right to spend). The schema script enforces the **amount**: the
    /// sum of the fungible outputs must equal the `issuedSupply` global. Both are exercised before
    /// anything is merged.
    ///
    /// The carrier transaction is returned as an unsigned PSBT rather than broadcast: signing is
    /// TSS's job (the sidecar holds no keys), and on a public chain it must be broadcast before the
    /// minted seal can be spent. Until then the ledger records the seal as pending.
    pub fn mint_bfa(
        &mut self,
        symbol: &str,
        amount: u64,
        before_block: u64,
        recipient_script: &ScriptBuf,
    ) -> Result<MintOutcome> {
        if amount == 0 {
            return Err(anyhow!("mint amount must be non-zero"));
        }
        self.wallet.sync()?;
        let asset = self
            .ledger
            .asset(symbol)
            .cloned()
            .ok_or_else(|| anyhow!("asset {symbol} not issued"))?;
        let contract_id = ContractId::from_str(&asset.asset_id)?;

        // The live mint right and the bridge location the contract commits to.
        let (bridge, mint_opout, mint_outpoint) = {
            let wrapper = self
                .stock()?
                .contract_wrapper::<BridgedFungibleAsset>(contract_id)
                .map_err(|e| anyhow!("read BFA contract {}: {e:?}", asset.asset_id))?;
            let bridge = wrapper.bridge_location();
            let right = wrapper
                .mint_rights(&FilterIncludeAll)
                .next()
                .transpose()
                .map_err(|e| anyhow!("read mintRight: {e}"))?
                .ok_or_else(|| {
                    PermanentError(format!(
                        "asset {symbol} has no live mintRight: its genesis mint right has already \
                         been consumed, and a mint right is spendable exactly once"
                    ))
                })?;
            (bridge, right.opout, right.seal.to_outpoint())
        };

        // ---- the mint transition ----
        let mut builder = self
            .stock()?
            .transition_builder(contract_id, "mint")
            .map_err(|e| anyhow!("transition_builder (mint): {e:?}"))?;
        builder = builder
            .add_metadata("beforeBlock", BlockNumber::from(before_block))
            .map_err(|e| anyhow!("mint beforeBlock: {e}"))?;
        builder = builder
            .add_global_state("issuedSupply", Amount::from(amount))
            .map_err(|e| anyhow!("mint issuedSupply: {e}"))?;
        builder = builder.add_input(mint_opout, AllocatedState::Void)?;
        let recipient_seal = BlindSeal::<TxPtr>::new_random_vout(1);
        builder = builder.add_fungible_state("assetOwner", recipient_seal, Amount::from(amount))?;
        let transition = builder.complete_transition()?;
        let opid = transition.id();

        // ---- carrier transaction ----
        // The mint right's seal is spent by this tx. Its value funds the recipient dust output
        // and change back to the TSS pool, so the PSBT is signable by the group.
        let wallet_utxos = self.wallet.list_unspent();
        let mint_utxo = wallet_utxos
            .iter()
            .find(|u| u.outpoint == mint_outpoint)
            .cloned()
            .ok_or_else(|| {
                anyhow!(
                    "mintRight outpoint {mint_outpoint} is not a live TSS wallet UTXO: the mint \
                     carrier transaction spends it and must be signable by the group"
                )
            })?;
        const DUST_SAT: u64 = 546;
        if mint_utxo.value < DUST_SAT {
            return Err(anyhow!(
                "mintRight UTXO {mint_outpoint} holds {} sats, below the {DUST_SAT}-sat carrier dust output",
                mint_utxo.value
            ));
        }
        let change_btc = mint_utxo.value - DUST_SAT;
        let tx = Transaction {
            version: bitcoin::transaction::Version::TWO,
            lock_time: LockTime::ZERO,
            input: vec![TxIn {
                previous_output: mint_outpoint,
                script_sig: ScriptBuf::new(),
                sequence: Sequence::MAX,
                witness: Witness::new(),
            }],
            output: vec![
                TxOut {
                    value: bitcoin::Amount::from_sat(0),
                    script_pubkey: ScriptBuf::new_op_return([]),
                },
                TxOut {
                    value: bitcoin::Amount::from_sat(DUST_SAT),
                    script_pubkey: recipient_script.clone(),
                },
                TxOut {
                    value: bitcoin::Amount::from_sat(change_btc),
                    script_pubkey: self.tss_script.clone(),
                },
            ],
        };
        let mut psbt = Psbt::from_unsigned_tx(tx)?;
        fill_psbt_inputs(
            &mut psbt,
            &[mint_outpoint],
            &wallet_utxos,
            &self.tss_script,
            &|script| self.wallet.witness_script_for(script),
        )?;
        psbt.push_rgb_transition(transition)?;
        psbt.outputs[0].set_opret_host();
        psbt.outputs[0].set_mpc_entropy(rand::rng().random::<u64>())?;
        psbt.set_rgb_close_method(CloseMethod::OpretFirst);
        let fascia = psbt.rgb_commit()?;
        let txid = psbt.get_txid();
        self.local_anchors
            .lock()
            .unwrap()
            .insert(txid, psbt.unsigned_tx.clone());

        let outputs = vec![OutputSeal::with(txid, 1)];
        let transfer = self
            .stock()?
            .transfer_from_fascia(contract_id, outputs, [], [], &fascia, None)
            .map(|(consignment, _proofs)| consignment)
            .map_err(|e| anyhow!("transfer_from_fascia (mint): {e:?}"))?;
        let consignment_bytes = consignment_to_bytes(&transfer)?;
        let resolver = OffchainResolver::for_consignment(&transfer, &self.resolver);

        // The lock claim this very mint pushes. Confirming exactly this claim is what validates
        // the mint: opid, witness tx, amount and `beforeBlock` all have to match.
        let expected = Claim::Lock {
            opid,
            witness_id: txid,
            amount,
            before_block,
        };
        let claims = ExactClaimResolver {
            chain_id: bridge_chain_id(&bridge),
            expected,
        };
        // A mint right is single-use. The Stock alone would index a second spender of the same
        // opout, so the sidecar's own spent-allocation set is what refuses a duplicate mint here
        // (and in `provide_consignment` for a delivery received from outside).
        let terminal_opouts = Self::terminal_opouts(&transfer);
        self.ensure_opouts_unspent(&terminal_opouts)?;
        let valid = self.validate_consignment_checked(transfer, &resolver, Some(&claims))?;
        let resolver = BtcdResolver {
            rpc: self.rpc.clone(),
            chain_net: self.chain_net,
            local_anchors: self.local_anchors.clone(),
        };
        self.stock_mut()?
            .accept_transfer(valid, &resolver)
            .map_err(|e| anyhow!("accept_transfer (mint): {e:?}"))?;
        for opout in terminal_opouts {
            self.ledger.mark_opout_spent(opout.to_string());
        }
        self.local_anchors.lock().unwrap().remove(&txid);

        let recipient_outpoint = format!("{txid}:1");
        self.ledger.upsert_seal(SealTxOut {
            outpoint: recipient_outpoint.clone(),
            asset_id: asset.asset_id.clone(),
            asset_symbol: asset.symbol.clone(),
            amount: amount as i64,
            btc_value: DUST_SAT as i64,
            maturity_height: 0,
            // Pending until the carrier tx is signed and mined; `sync` promotes it when the
            // wallet sees the UTXO.
            status: SealStatus::PendingMint,
            secret_seal_hex: None,
            min_confirmations: 0,
        });
        self.save()?;

        Ok(MintOutcome {
            asset_id: asset.asset_id,
            txid,
            opid,
            amount: amount as i64,
            before_block,
            recipient_outpoint,
            consignment: consignment_bytes,
            psbt,
        })
    }

    /// Adopt every contract this deployment declared (`Config::contracts`). Runs once, as part
    /// of `open`, so a running sidecar always knows the contracts it was configured with.
    ///
    /// A declaration that does not hold up **fails the start**: the alternative — starting
    /// anyway — turns a configuration mistake (stale consignment, mismatched assetId, unreadable
    /// mounted file) into "the asset is simply not there", which is exactly the failure mode
    /// that gets misdiagnosed as a bridge bug.
    fn apply_declared_contracts(&mut self) -> Result<()> {
        // Taken (not cloned): the declarations are applied once and `self.cfg` is then free.
        for decl in std::mem::take(&mut self.cfg.contracts) {
            let bytes = decl
                .genesis_bytes()
                .map_err(|e| anyhow!("declared contract {}: {e:#}", decl.symbol))?;
            self.adopt_contract(&bytes, &decl.symbol, Some(&decl.asset_id))
                .map_err(|e| {
                    anyhow!(
                        "declared contract {} (assetId {}): {e:#}",
                        decl.symbol,
                        decl.asset_id
                    )
                })?;
        }
        Ok(())
    }

    /// A genesis outpoint the TSS wallet is known to hold, together with its BTC value.
    ///
    /// Only [`Self::verify_genesis_seal_owned`] builds one, so [`Self::claim_genesis_seal`] cannot
    /// be reached without the ownership check having run.
    fn verify_genesis_seal_owned(&mut self, outpoint: OutPoint) -> Result<OwnedSeal> {
        self.wallet.sync()?;
        let utxo = self
            .wallet
            .list_unspent()
            .into_iter()
            .find(|u| u.outpoint == outpoint)
            .ok_or_else(|| {
                anyhow!(
                    "genesis outpoint {outpoint} is not a TSS wallet UTXO: refusing to register it \
                     as this bridge's balance (an external contract's genesis seal is its issuer's, \
                     not ours)"
                )
            })?;
        Ok(OwnedSeal {
            outpoint,
            btc_value: utxo.value,
        })
    }

    /// Claim the genesis seal of a contract **this bridge issued itself**: register it as a
    /// minted seal so the issued supply shows up in the balance.
    ///
    /// This is the counterpart of [`Self::adopt_contract`] never writing a seal, and the only
    /// place a genesis seal can enter the ledger. The [`OwnedSeal`] argument is what makes that
    /// safe: an adopted contract's genesis seal is its issuer's UTXO, never ours, so it can never
    /// be passed here — nor claimed by mistake.
    fn claim_genesis_seal(
        &mut self,
        asset: &AssetRec,
        owned: OwnedSeal,
        amount: i64,
    ) -> Result<()> {
        self.ledger.upsert_seal(SealTxOut {
            outpoint: format!("{}", owned.outpoint),
            asset_id: asset.asset_id.clone(),
            asset_symbol: asset.symbol.clone(),
            amount,
            btc_value: owned.btc_value as i64,
            maturity_height: self.synced_height() as u32,
            status: SealStatus::Minted,
            secret_seal_hex: None,
            min_confirmations: 0,
        });
        self.save()?;
        Ok(())
    }

    fn pick_genesis_utxo(&mut self) -> Result<OutPoint> {
        self.wallet.sync()?;
        let unspents = self.wallet.list_unspent();
        unspents
            .iter()
            .filter(|u| u.outpoint != OutPoint::null())
            .max_by_key(|u| u.value)
            .map(|u| u.outpoint)
            .ok_or_else(|| {
                anyhow!("no TSS UTXO available for genesis seal; fund the TSS address first")
            })
    }

    // ===================================================================
    // Receives (deposits)
    // ===================================================================

    /// Create a WitnessVout receive: returns an address-based invoice plus its standard
    /// transport `recipient_id`.
    ///
    /// `transport_endpoint` (when non-empty) is embedded in the invoice so a standard wallet
    /// knows where to deliver the consignment.
    pub fn create_receive(
        &mut self,
        asset_symbol: &str,
        amount: i64,
        transport_endpoint: Option<&str>,
        seal_script: Option<&ScriptBuf>,
    ) -> Result<ReceiveCreated> {
        self.create_receive_with_min_confirmations(
            asset_symbol,
            amount,
            transport_endpoint,
            seal_script,
            0,
        )
    }

    /// [`Self::create_receive`] carrying the receive's confirmation requirement
    /// (`CreateReceiveRequest.min_confirmations`). Seals this receive creates stay `PendingMint`
    /// until their anchor reaches that depth (`0` = confirmed at least once).
    pub fn create_receive_with_min_confirmations(
        &mut self,
        asset_symbol: &str,
        amount: i64,
        transport_endpoint: Option<&str>,
        seal_script: Option<&ScriptBuf>,
        min_confirmations: u32,
    ) -> Result<ReceiveCreated> {
        if amount <= 0 {
            return Err(anyhow!(
                "create_receive: amount must be positive, got {amount}"
            ));
        }
        // `None` keeps the legacy shared-TSS-script behaviour for internal test drivers; the gRPC
        // entry point requires the per-user RGB seal script (see service.rs).
        let beneficiary = match seal_script {
            Some(script) => {
                validate_p2wsh_seal_script(script).map_err(|e| anyhow!("create_receive: {e}"))?;
                script.clone()
            }
            None => self.tss_script.clone(),
        };
        let asset = self
            .ledger
            .asset(asset_symbol)
            .ok_or_else(|| anyhow!("asset {asset_symbol} not issued"))?;
        let contract_id = ContractId::from_str(&asset.asset_id)?;
        // The invoice advertises the schema the **contract** commits to, not a hard-coded IFA id:
        // handing a BFA contract an IFA schema id would tell the payer to build the wrong kind of
        // transfer. Reading it from the Stock is also what keeps this correct for any future
        // schema a deployment adopts.
        let schema_id = self
            .stock()?
            .contract_data(contract_id)
            .map_err(|e| anyhow!("read contract schema for {}: {e:?}", asset.asset_id))?
            .schema()
            .schema_id();
        let invoice = crate::invoice::build_address_invoice(
            self.cfg.network,
            &beneficiary,
            contract_id,
            schema_id,
            amount as u64,
            transport_endpoint,
        )?;
        let recipient_id = recipient_id(&invoice)?;

        let receive_id = format!("rcv-{}", rand_hex(8));
        self.ledger.upsert_receive(ReceiveRec {
            receive_id: receive_id.clone(),
            invoice: invoice.clone(),
            asset_symbol: asset_symbol.to_string(),
            asset_id: asset.asset_id.clone(),
            amount_requested: amount,
            status: recv_status::WAITING_COUNTERPARTY.to_string(),
            settled_amount: 0,
            txid: String::new(),
            vout: 0,
            secret_seal_hex: None,
            seal_script_hex: Some(hex_encode(beneficiary.as_bytes())),
            min_confirmations,
        });
        self.save()?;
        Ok(ReceiveCreated {
            invoice,
            receive_id,
            recipient_id,
            seal_script: beneficiary.to_bytes(),
        })
    }

    // ===================================================================
    // Consignment validation / settlement
    // ===================================================================

    /// Deterministic consignment validation (no wallet / private-key state).
    ///
    /// `expected_amount` is the amount the caller expects this consignment to deliver (the
    /// bridge's `ValidateConsignmentRequest::expected_amount`); when given, an opened seal carrying
    /// exactly that amount is **required** — see [`Self::inspect_opened_seals`].
    ///
    /// `expected_seal_script`, when the caller knows the expected recipient output script (a
    /// receive's invoice script or a withdrawal's recipient script), pins the recipient output to
    /// that exact script instead of falling back to "any registered script of ours".
    pub fn validate_consignment(
        &mut self,
        bytes: &[u8],
        expected_amount: Option<i64>,
        expected_seal_script: Option<&ScriptBuf>,
    ) -> Result<ConsignmentInspection> {
        let consignment = consignment_from_bytes_with_resolver(bytes, Some(&self.resolver))?;
        let resolver = OffchainResolver::for_consignment(&consignment, &self.resolver);
        let mut inspection = self.inspect(&consignment, expected_amount, expected_seal_script)?;
        let validated = self.validate_consignment_checked(
            consignment,
            &resolver,
            self.claim_resolver.as_deref(),
        );
        apply_consignment_validation(&mut inspection, validated.map(|_| ()), expected_amount);
        Ok(inspection)
    }

    /// Validate + settle a consignment: accept it into the Stock (updating the RGB state),
    /// attribute it to a pending receive, update the ledger.
    pub fn provide_consignment(
        &mut self,
        bytes: &[u8],
        receive_id_hint: Option<&str>,
    ) -> Result<ReceiveRec> {
        self.provide_consignment_impl(bytes, receive_id_hint, 0)
    }

    /// Test hook: fail after persisting the pending settlement but BEFORE `accept_transfer`
    /// (simulates a crash before the Stock write).
    #[doc(hidden)]
    pub fn provide_consignment_fail_before_accept_for_test(
        &mut self,
        bytes: &[u8],
        receive_id_hint: Option<&str>,
    ) -> Result<ReceiveRec> {
        self.provide_consignment_impl(bytes, receive_id_hint, 1)
    }

    /// Test hook: fail AFTER `accept_transfer` succeeds but BEFORE the final ledger save
    /// (simulates a crash in the Stock-to-ledger window).
    #[doc(hidden)]
    pub fn provide_consignment_fail_after_accept_for_test(
        &mut self,
        bytes: &[u8],
        receive_id_hint: Option<&str>,
    ) -> Result<ReceiveRec> {
        self.provide_consignment_impl(bytes, receive_id_hint, 2)
    }

    fn provide_consignment_impl(
        &mut self,
        bytes: &[u8],
        receive_id_hint: Option<&str>,
        test_fail_mode: u8,
    ) -> Result<ReceiveRec> {
        let consignment = consignment_from_bytes_with_resolver(bytes, Some(&self.resolver))
            .map_err(|e| ConsignmentRejected(format!("consignment bytes: {e}")))?;

        // The hint is resolved *before* the inspection: it names the receive this consignment is
        // meant to settle, and its `amount_requested` is what tells the inspection which opened
        // seal is the delivery rather than a recipient output of the history it carries (#77).
        let hinted = match receive_id_hint {
            None => None,
            Some(h) => Some(self.ledger.receive(h).cloned().ok_or_else(|| {
                // The bridge polls this receive, so its id should exist locally; a miss means this
                // node no longer owns the receive (restore/rollover). Nothing to settle here.
                NotForReceive(format!("receive_id_hint names unknown receive {h}"))
            })?),
        };

        // When the hinted receive carries its invoice's seal script, require the delivery to pay
        // exactly that script; otherwise fall back to "any registered script of ours".
        let expected_seal_script = hinted.as_ref().and_then(|r| {
            r.seal_script_hex
                .as_deref()
                .and_then(|hex| hex_decode(hex).ok())
                .map(ScriptBuf::from_bytes)
        });
        let inspection = self.inspect(
            &consignment,
            hinted.as_ref().map(|r| r.amount_requested),
            expected_seal_script.as_ref(),
        )?;

        // ⚠️ The hint **narrows** which receive this consignment is for; it must never *skip* the
        // checking. The Go bridge always sends one (`rgb20/deposit.go:111`), so the un-hinted search
        // below never runs in production — anything only the search verified was, in practice,
        // verified nowhere. That was exactly the shape of the bug here: a hinted receive in
        // WAITING_COUNTERPARTY was taken as the candidate on its status alone, with no comparison
        // against what the consignment actually delivers. A consignment carrying a different asset,
        // or a different amount, settled whatever receive was named — and `mark_settled` then wrote
        // the *delivered* asset and amount into that receive.
        //
        // So: every path compares the consignment against the receive, and a hint that does not
        // line up is a skip rather than a silent fall-through to some other receive (which would
        // misattribute the consignment).
        let corresponds = |r: &ReceiveRec| {
            r.asset_id == inspection.asset_id && r.amount_requested == inspection.recipient_amount
        };

        // Decide "this is not the hinted receive" from the structural inspection *before* consensus
        // validation. Every address-based invoice shares one recipient_id, so the bytes may be a
        // delivery for a different receive; whether that delivery is valid is not this consumer's
        // verdict, and reporting it as rejected would freeze (and NACK) a receive it never targeted.
        if let Some(r) = &hinted {
            if r.status == recv_status::SETTLED {
                if !corresponds(r) {
                    return Err(NotForReceive(format!(
                        "consignment does not correspond to already-settled receive {}: consignment asset={} amount={}, receive asset={} amount_requested={} settled_amount={}",
                        r.receive_id,
                        inspection.asset_id,
                        inspection.recipient_amount,
                        r.asset_id,
                        r.amount_requested,
                        r.settled_amount
                    ))
                    .into());
                }
            } else if r.status != recv_status::WAITING_COUNTERPARTY {
                // A dead receive (failed/timeout) cannot be settled by any consignment; say so
                // instead of falling through, which would settle a *different* receive.
                return Err(NotForReceive(format!(
                    "hinted receive {} is in status {} and cannot be settled by a consignment",
                    r.receive_id, r.status
                ))
                .into());
            } else if !corresponds(r) {
                return Err(NotForReceive(format!(
                    "consignment does not correspond to hinted receive {}: consignment asset={} amount={}, receive asset={} amount_requested={}",
                    r.receive_id,
                    inspection.asset_id,
                    inspection.recipient_amount,
                    r.asset_id,
                    r.amount_requested
                ))
                .into());
            }
        }

        let valid = {
            let resolver = OffchainResolver::for_consignment(&consignment, &self.resolver);
            self.validate_consignment_checked(
                consignment.clone(),
                &resolver,
                self.claim_resolver.as_deref(),
            )?
        };

        // Idempotent re-settle: the Go bridge uploads the consignment AFTER the test-sim already
        // settled the receive. Return the existing settled record instead of erroring so the bridge
        // has a consistent view and can proceed to pollTransfers -> submitDeposit. Only for a
        // consignment that actually corresponds to that receive — otherwise this is an unrelated
        // consignment claiming to have settled it.
        if let Some(r) = &hinted {
            if r.status == recv_status::SETTLED {
                return Ok(r.clone());
            }
        }

        let candidate = match &hinted {
            Some(r) => Some(r.clone()),
            None => self
                .ledger
                .receives
                .values()
                .find(|r| r.status == recv_status::WAITING_COUNTERPARTY && corresponds(r))
                .cloned(),
        };
        let rec = candidate.ok_or_else(|| {
            NotForReceive(format!(
                "no pending receive matches asset {} amount {}",
                inspection.asset_id, inspection.recipient_amount
            ))
        })?;

        let recipient_outpoint = inspection.recipient_seal.clone().ok_or_else(|| {
            NotForReceive("consignment opens no seal at the receive's seal script".to_string())
        })?;
        let (txid, vout) = split_outpoint(&recipient_outpoint)?;

        // The anchor must be confirmed in the active chain before a consignment can settle.
        // Accepting a mempool-only anchor would mark the delivery SETTLED forever even though an
        // RBF replacement can invalidate it; return a retryable `UNAVAILABLE` instead.
        let anchor_txid = Txid::from_str(&txid)?;
        let anchor = self.rpc.get_transaction_with_confirmation(&anchor_txid)?;
        if !anchor.as_ref().is_some_and(|c| c.confirmed) {
            return Err(AnchorPending(format!(
                "consignment anchor tx {anchor_txid} is not confirmed in the active chain yet                  (mempool or unknown); retry once it is mined"
            ))
            .into());
        }

        // Single-use is checked here, before anything is written: the Stock allows conflicting
        // spenders by design, and a delivery is validated before its anchor is mined.
        self.ensure_terminal_opouts_unspent(&consignment)
            .map_err(|e| ConsignmentRejected(format!("{e}")))?;
        let terminal_opouts: Vec<String> = Self::terminal_opouts(&consignment)
            .iter()
            .map(|o| o.to_string())
            .collect();

        // BTC value of the receive output, from the witness tx (when available).
        let btc_value = Txid::from_str(&txid)
            .ok()
            .and_then(|tid| self.rpc.get_transaction(&tid).ok().flatten())
            .and_then(|tx| tx.output.get(vout as usize).cloned())
            .map(|o| o.value.to_sat() as i64)
            .unwrap_or(0);
        // Other opened outputs that pay a **bridge-controlled** script are ours too. The common
        // case is the payer's change (e.g. back to the TSS script): the transition closes the old
        // seal that carried it, so unless the new outpoint is recorded here its value vanishes from
        // the ledger and later cycles report "0 minted seals". A real user's change pays their own
        // wallet script and must not be tracked.
        //
        // The predicate matches the deposit inspection: the TSS script, the shared seal script, or
        // a registered per-user RGB seal. Skip the recipient (just recorded), non-positive amounts,
        // outpoints already in the ledger, and any output we cannot resolve from its witness tx.
        let mut additional_seals = Vec::new();
        for opened in &inspection.opened_seals {
            if opened.outpoint == recipient_outpoint || opened.amount <= 0 {
                continue;
            }
            if self.ledger.seals.contains_key(&opened.outpoint) {
                continue;
            }
            let Ok((wtxid, vout)) = split_outpoint(&opened.outpoint) else {
                continue;
            };
            let Ok(wtxid) = Txid::from_str(&wtxid) else {
                continue;
            };
            let Some(tx) = self.witness_tx(&wtxid) else {
                continue;
            };
            let Some(output) = tx.output.get(vout as usize) else {
                continue;
            };
            let script = &output.script_pubkey;
            let bridge_controlled = script == &self.tss_script
                || script == &self.shared_seal_script
                || self.is_registered_rgb_seal(script);
            if !bridge_controlled {
                continue;
            }
            additional_seals.push(SealTxOut {
                outpoint: opened.outpoint.clone(),
                asset_id: opened.asset_id.clone(),
                asset_symbol: rec.asset_symbol.clone(),
                amount: opened.amount,
                btc_value: output.value.to_sat() as i64,
                maturity_height: 0,
                status: SealStatus::PendingMint,
                secret_seal_hex: None,
                min_confirmations: rec.min_confirmations,
            });
        }

        // Persist the full pending settlement (and the spent-opout marks) BEFORE touching the
        // Stock: a crash after accept_transfer can then be recovered on startup by checking
        // whether the Stock actually accepted the transfer at recipient_outpoint.
        let settlement = PendingSettlementRec {
            receive_id: rec.receive_id.clone(),
            recipient_outpoint: recipient_outpoint.clone(),
            recipient_amount: inspection.recipient_amount,
            asset_id: inspection.asset_id.clone(),
            asset_symbol: rec.asset_symbol.clone(),
            txid: txid.clone(),
            vout,
            btc_value,
            min_confirmations: rec.min_confirmations,
            additional_seals: additional_seals.clone(),
            closed_seals: inspection.closed_seals.clone(),
            terminal_opouts,
        };
        self.ledger
            .pending_settlements
            .insert(rec.receive_id.clone(), settlement);
        self.save()?;
        if test_fail_mode == 1 {
            return Err(anyhow!("injected failure before accept_transfer"));
        }

        // Accept into the RGB consensus state BEFORE updating the ledger, so the new seal's
        // assignment (opout) is queryable by later transfers/withdrawals.
        let accepted = {
            let base_resolver = BtcdResolver {
                rpc: self.rpc.clone(),
                chain_net: self.chain_net,
                local_anchors: self.local_anchors.clone(),
            };
            let resolver = OffchainResolver::for_consignment(&consignment, &base_resolver);
            self.stock_mut()?.accept_transfer(valid, &resolver)
        };
        if let Err(e) = accepted {
            self.ledger.pending_settlements.remove(&rec.receive_id);
            let _ = self.save();
            return Err(anyhow!("accept_transfer: {e:?}"));
        }
        if test_fail_mode == 2 {
            return Err(anyhow!("injected failure after accept_transfer"));
        }

        self.record_terminal_opouts_spent(&consignment);
        self.ledger.mark_settled(
            &rec.receive_id,
            inspection.recipient_amount,
            &inspection.asset_id,
            &txid,
            vout,
        )?;
        self.ledger.upsert_seal(SealTxOut {
            outpoint: recipient_outpoint.clone(),
            asset_id: inspection.asset_id.clone(),
            asset_symbol: rec.asset_symbol.clone(),
            amount: inspection.recipient_amount,
            btc_value,
            maturity_height: 0,
            status: SealStatus::PendingMint,
            secret_seal_hex: None,
            min_confirmations: rec.min_confirmations,
        });
        for seal in additional_seals {
            self.ledger.upsert_seal(seal);
        }
        for closed in &inspection.closed_seals {
            if let Some(s) = self.ledger.seals.get_mut(closed) {
                s.status = SealStatus::Consumed;
            }
        }
        self.ledger.pending_settlements.remove(&rec.receive_id);
        self.save()?;
        Ok(self
            .ledger
            .receive(&rec.receive_id)
            .cloned()
            .expect("just settled"))
    }

    /// Extract the structural inspection of a consignment (no consensus check).
    ///
    /// `expected_amount` is the amount the caller expects this consignment to deliver, when it
    /// knows one (see [`Self::inspect_opened_seals`]).
    fn inspect(
        &self,
        consignment: &Consignment<true>,
        expected_amount: Option<i64>,
        expected_seal_script: Option<&ScriptBuf>,
    ) -> Result<ConsignmentInspection> {
        Ok(inspect_consignment(
            self,
            self.stock()?,
            consignment,
            expected_amount,
            expected_seal_script,
        ))
    }

    /// Update seal lifecycles from the wallet's UTXO set (main pool + every watched user script
    /// + the shared seal script).
    ///
    /// Seals no longer live only under the TSS script: deposits pay the user's per-user RGB seal
    /// script and consolidated seals live on the shared seal script. Both must be watched here or
    /// a `PendingMint` seal could never become spendable.
    pub fn sync(&mut self) -> Result<(bool, Vec<String>)> {
        self.wallet.sync()?;
        let (unspents, mut complete) = self.wallet.list_unspent_all_checked();
        // Some scripts / `gettxout` slots can fail to answer while others succeed. Treating that
        // as "these seals are gone" would mark them `Consumed` irreversibly, so demotion is gated
        // on `complete`. Promotion is always safe.
        // Without a reliable tip we neither promote nor demote on confirmation depth, and we do
        // not overwrite the last known height with a fabricated 0.
        let (tip, tip_known) = match self.rpc.get_block_count() {
            Ok(tip) => (tip as u32, true),
            Err(_) => {
                complete = false;
                (0, false)
            }
        };
        // An entirely empty view while the ledger still holds live seals is treated as "no
        // information" and skipped (as before): most often a btcd RPC outage.
        let has_live_seals = self
            .ledger
            .seals
            .values()
            .any(|s| matches!(s.status, SealStatus::Minted | SealStatus::PendingMint));
        if unspents.is_empty() && has_live_seals {
            eprintln!(
                "rgb-sidecar: sync skipped: empty wallet view while live seals exist (btcd RPC failure?)"
            );
            return Ok((false, Vec::new()));
        }
        let unspent_outpoints: std::collections::BTreeSet<String> =
            unspents.iter().map(|u| u.outpoint.to_string()).collect();
        let by_outpoint: HashMap<String, &WalletUtxo> = unspents
            .iter()
            .map(|u| (u.outpoint.to_string(), u))
            .collect();

        let mut changed = false;
        for seal in self.ledger.seals.values_mut() {
            // Refresh btc_value / maturity from the wallet's view first: the promotion/demotion
            // decisions below need the freshly observed confirmation height, not last round's.
            // `height == None` means the node could not relate `gettxout` confirmations to a tip;
            // keep the previously persisted height instead of flattening it to 0.
            let observed = by_outpoint.get(&seal.outpoint);
            if let Some(utxo) = observed {
                let btc = utxo.value as i64;
                if btc != seal.btc_value {
                    seal.btc_value = btc;
                    changed = true;
                }
                if let Some(height) = utxo.height {
                    if height != seal.maturity_height {
                        seal.maturity_height = height;
                        changed = true;
                    }
                }
            }
            let is_unspent = unspent_outpoints.contains(&seal.outpoint);
            match seal.status {
                // Spendable only once confirmed to the receipt's requested depth (at least 1
                // confirmation: a 0-conf / mempool seal is never promoted).
                SealStatus::PendingMint if is_unspent && seal_confirmed(seal, tip) => {
                    seal.status = SealStatus::Minted;
                    changed = true;
                }
                // Irreversible demotion only from a complete, error-free UTXO view.
                SealStatus::Minted if complete && !is_unspent => {
                    seal.status = SealStatus::Consumed;
                    changed = true;
                }
                // Reorg rollback: the UTXO is still live but no longer confirmed to the required
                // depth (e.g. its carrier tx fell back to the mempool). A Minted seal must never
                // stay spendable at 0 confirmations.
                SealStatus::Minted
                    if tip_known && observed.is_some() && !seal_confirmed(seal, tip) =>
                {
                    seal.status = SealStatus::PendingMint;
                    changed = true;
                }
                _ => {}
            }
        }

        let new_seals: Vec<String> = unspent_outpoints
            .iter()
            .filter(|o| !self.ledger.seals.contains_key(*o))
            .cloned()
            .collect();
        if !new_seals.is_empty() {
            changed = true;
        }
        if changed {
            self.save()?;
        }
        // O3：顺手裁剪已定稿且早已确认的提现构建归档。节流到 `PRUNE_INTERVAL`，因为它要列
        // `builds/` 目录（上万个文件时是几十毫秒量级），不能跟着每次 `sync()` 跑。裁剪失败不该
        // 让 `sync()` 失败——归档只是重放旁路，裁不掉顶多是多占点盘。
        if self
            .last_prune
            .map(|t| t.elapsed() >= PRUNE_INTERVAL)
            .unwrap_or(true)
        {
            self.last_prune = Some(std::time::Instant::now());
            if let Err(e) = self.prune_build_archives() {
                eprintln!(
                    "rgb-sidecar: pruning withdrawal build archives failed (archive keeps growing, \
                     replay still works): {e:#}"
                );
            }
        }
        Ok((changed, new_seals))
    }

    pub fn list_seals(&self, symbol: &str) -> Vec<SealTxOut> {
        self.ledger.seals_for(symbol).cloned().collect()
    }

    pub fn get_balance(&self, symbol: &str) -> (i64, i64) {
        let mut settled = 0i64;
        let mut pending = 0i64;
        for s in self.ledger.seals_for(symbol) {
            match s.status {
                SealStatus::Minted => settled += s.amount,
                SealStatus::PendingMint => pending += s.amount,
                SealStatus::Consumed => {}
            }
        }
        (settled, pending)
    }

    pub fn list_assets(&self) -> Vec<AssetRec> {
        self.ledger.assets.values().cloned().collect()
    }

    // ===================================================================
    // Transfers (BuildWithdrawal and E2E "user" simulation share this)
    // ===================================================================

    /// Build an unsigned PSBT + consignment spending `input_outpoints` (carrying `symbol`
    /// state) to the `recipient_invoice` beneficiary, with change to `change_script`.
    const WITHDRAW_COMMITMENT_PREFIX: &[u8] = b"rgbx:withdraw:";

    /// Length of the chain33 transaction hash embedded in a withdrawal commitment.
    const CHAIN33_TX_HASH_LEN: usize = 32;

    /// Dust paid to the tapret host output of a withdrawal carrier transaction. The host is a
    /// P2TR key-path output under the BIP341 NUMS key (no known private key), so its dust is
    /// unspendable: the output exists only to carry the RGB tapret commitment.
    const TAPRET_HOST_DUST: u64 = 546;

    /// BIP341 NUMS x-only internal key (`H = lift_x(sha256(uncompressed G))`).
    const TAPRET_HOST_INTERNAL_KEY: [u8; 32] = [
        0x50, 0x92, 0x9b, 0x74, 0xc1, 0xa0, 0x49, 0x54, 0xb7, 0x8b, 0x4b, 0x60, 0x35, 0xe9, 0x7a,
        0x5e, 0x07, 0x8a, 0x5a, 0x0f, 0x28, 0xec, 0x96, 0xd5, 0x47, 0xbf, 0xee, 0x9a, 0xce, 0x80,
        0x3a, 0xc0,
    ];

    fn tapret_host_key() -> Result<bitcoin::secp256k1::XOnlyPublicKey> {
        bitcoin::secp256k1::XOnlyPublicKey::from_slice(&Self::TAPRET_HOST_INTERNAL_KEY)
            .map_err(|e| anyhow!("tapret host internal key: {e}"))
    }

    /// Initial (untweaked) P2TR script of the withdrawal tapret host. `rgb_commit` replaces it
    /// with the tweaked script committing to the RGB tapret leaf.
    fn tapret_host_script() -> Result<ScriptBuf> {
        let secp = bitcoin::secp256k1::Secp256k1::verification_only();
        Ok(ScriptBuf::new_p2tr(&secp, Self::tapret_host_key()?, None))
    }

    /// Build the OP_RETURN script tying a BTC payout transaction to a chain33 withdrawal burn:
    /// `OP_RETURN <"rgbx:withdraw:" || chain33TxHash>`. It matches the BTC withdrawal commitment
    /// format so the chain validates RGB20 confirmations with the same predicate.
    fn withdrawal_commitment_script(chain33_tx_hash: &[u8]) -> Result<ScriptBuf> {
        if chain33_tx_hash.len() != Self::CHAIN33_TX_HASH_LEN {
            return Err(anyhow!(
                "invalid chain33 withdrawal hash length: expected {} bytes, got {}",
                Self::CHAIN33_TX_HASH_LEN,
                chain33_tx_hash.len()
            ));
        }
        let mut data =
            Vec::with_capacity(Self::WITHDRAW_COMMITMENT_PREFIX.len() + chain33_tx_hash.len());
        data.extend_from_slice(Self::WITHDRAW_COMMITMENT_PREFIX);
        data.extend_from_slice(chain33_tx_hash);
        let data = bitcoin::script::PushBytesBuf::try_from(data)
            .map_err(|_| anyhow!("withdrawal commitment exceeds push size limit"))?;
        Ok(ScriptBuf::new_op_return(data))
    }

    /// Recover the chain33 burn hash from a withdrawal carrier transaction's OP_RETURN
    /// commitment (`OP_RETURN <"rgbx:withdraw:" || hash>`). `None` for legacy builds without
    /// a commitment or a malformed OP_RETURN.
    fn withdrawal_commitment_hash(tx: &Transaction) -> Option<Vec<u8>> {
        for out in &tx.output {
            if !out.script_pubkey.is_op_return() {
                continue;
            }
            let Ok(insns) = out
                .script_pubkey
                .instructions()
                .collect::<std::result::Result<Vec<_>, _>>()
            else {
                continue;
            };
            if let [Instruction::Op(_), Instruction::PushBytes(data)] = insns.as_slice() {
                if let Some(hash) = data
                    .as_bytes()
                    .strip_prefix(Self::WITHDRAW_COMMITMENT_PREFIX)
                {
                    if hash.len() == Self::CHAIN33_TX_HASH_LEN {
                        return Some(hash.to_vec());
                    }
                }
            }
        }
        None
    }

    pub fn build_transfer(
        &mut self,
        symbol: &str,
        input_outpoints: &[OutPoint],
        recipient_invoice: &str,
        change_script: &ScriptBuf,
        fee_rate: u64,
        recipient_btc: u64,
    ) -> Result<BuildTransferOutcome> {
        // Test-sim / E2E user payments still fund themselves from the wallet. Withdrawals never
        // take this path: `build_withdrawal` passes the bridge-reserved candidates explicitly
        // (see `build_transfer_inner`).
        self.build_transfer_inner(
            symbol,
            input_outpoints,
            recipient_invoice,
            change_script,
            fee_rate,
            recipient_btc,
            None,
            None,
        )
    }

    /// Build an unsigned transfer. `fee_candidates = Some(..)` restricts the extra BTC fee inputs
    /// to exactly those outpoints (the withdrawal path, where the Go btcwallet is the only
    /// selector); `None` keeps the legacy self-selection used by test-sim / E2E user payments.
    #[allow(clippy::too_many_arguments)] // Mirrors the fields of the transfer parameters without churn.
    fn build_transfer_inner(
        &mut self,
        symbol: &str,
        input_outpoints: &[OutPoint],
        recipient_invoice: &str,
        change_script: &ScriptBuf,
        fee_rate: u64,
        recipient_btc: u64,
        fee_candidates: Option<&[FeeInputCandidate]>,
        withdraw_commitment: Option<&[u8]>,
    ) -> Result<BuildTransferOutcome> {
        // 同步 TSS watch-only 钱包：否则 bdk list_unspent 看不到 TSS 地址的 BTC UTXO，
        // 构造 PSBT 时 BTC 输入为 0，报 "BTC inputs (0) cannot cover output+fee"。
        self.wallet.sync()?;
        let asset = self
            .ledger
            .asset(symbol)
            .ok_or_else(|| PermanentError(format!("asset {symbol} not issued")))?;
        let contract_id = ContractId::from_str(&asset.asset_id)?;
        let invoice = parse_invoice(recipient_invoice)?;
        let cid = invoice.contract_id.ok_or_else(|| {
            anyhow!("invoice must specify a contract id; refusing an invoice without one")
        })?;
        if cid != contract_id {
            // The invoice names the contract the payer must be holding. A mismatch means this
            // sidecar's asset was re-issued (its ledger was rebuilt), so the invoice can never
            // be honoured by this sidecar — no amount of retrying changes that.
            return Err(PermanentError(format!(
                "invoice contract {cid} != asset contract {contract_id}"
            ))
            .into());
        }
        let recipient_script = invoice
            .witness_script
            .clone()
            .ok_or_else(|| anyhow!("blinded-receive invoices not supported for transfers (v1)"))?;
        let invoice_amount = invoice
            .amount
            .map(|a| a.value() as i64)
            .filter(|amount| *amount > 0)
            .ok_or_else(|| {
                anyhow!("invoice must specify a positive amount; refusing an invoice without one")
            })?;

        // `Some(x)` = the invoice amount. `None` (send-all) is only reachable internally via
        // `build_transfer_to_script` (consolidation); user-facing transfers always name an amount.
        self.build_transfer_to_script(
            symbol,
            input_outpoints,
            &recipient_script,
            Some(invoice_amount),
            change_script,
            fee_rate,
            recipient_btc,
            fee_candidates,
            withdraw_commitment,
        )
    }

    /// Core transfer builder: spend `input_outpoints` (carrying `symbol` state) to
    /// `recipient_script`, with `send_amount = None` meaning "all input amount" and the rest
    /// returned as an RGB change seal. The caller has already validated the target (an invoice
    /// beneficiary for withdrawals, the shared seal script for consolidation).
    #[allow(clippy::too_many_arguments)]
    fn build_transfer_to_script(
        &mut self,
        symbol: &str,
        input_outpoints: &[OutPoint],
        recipient_script: &ScriptBuf,
        send_amount: Option<i64>,
        change_script: &ScriptBuf,
        fee_rate: u64,
        recipient_btc: u64,
        fee_candidates: Option<&[FeeInputCandidate]>,
        withdraw_commitment: Option<&[u8]>,
    ) -> Result<BuildTransferOutcome> {
        let commitment_script = match withdraw_commitment {
            Some(hash) if !hash.is_empty() => Some(Self::withdrawal_commitment_script(hash)?),
            _ => None,
        };
        // A withdrawal carries the RGB commitment in the vout-0 tapret host output and the burn
        // binding in a trailing OP_RETURN. Bitcoin standardness allows at most one OP_RETURN
        // output, so the RGB commitment must use the tapret (P2TR) close method instead of
        // OpretFirst; the burn OP_RETURN is then the only OP_RETURN in the transaction.
        let tapret_host = commitment_script.is_some();
        let host_dust: u64 = if tapret_host {
            Self::TAPRET_HOST_DUST
        } else {
            0
        };
        // Extra OP_RETURN output bytes (value + varint + script) so the fee estimate covers it.
        let extra_output_bytes: u64 = commitment_script
            .as_ref()
            .map(|s| 8 + 1 + s.as_bytes().len() as u64)
            .unwrap_or(0);
        let asset = self
            .ledger
            .asset(symbol)
            .ok_or_else(|| PermanentError(format!("asset {symbol} not issued")))?;
        let contract_id = ContractId::from_str(&asset.asset_id)?;

        // Gather input opouts + states from the Stock.
        let mut builder: TransitionBuilder = self
            .stock()?
            .transition_builder(contract_id, "transfer")
            .map_err(|e| anyhow!("transition_builder: {e:?}"))?;
        // watch 集全集（主池 ∪ 已登记的用户充值脚本）：既要按 outpoint 解析**每个输入自己的
        // 脚本与面额**（用户 P2WSH 的 seal 输入不再是主池脚本），也不能把用户充值 UTXO 的
        // BTC 当成不存在。注意下面的费输入选择仍然只从主池取（见那里的注释）。
        let wallet_utxos = self.wallet.list_unspent_all();
        let mut input_amounts: Vec<i64> = Vec::new();
        let mut input_btc: Vec<u64> = Vec::new();
        for outpoint in input_outpoints {
            let assignments = self
                .stock()?
                .contract_assignments_for(contract_id, [*outpoint])
                .map_err(|e| anyhow!("assignments: {e:?}"))?;
            let entry = assignments
                .get(&OutputSeal::new(*outpoint))
                .ok_or_else(|| anyhow!("outpoint {outpoint} has no {} state", asset.asset_id))?;
            let (opout, state) = entry
                .iter()
                .next()
                .ok_or_else(|| anyhow!("outpoint {outpoint} has no assignment"))?;
            builder = builder.add_input(*opout, state.clone())?;
            let amount: Amount = match state {
                AllocatedState::Amount(rv) => (*rv).into(),
                _ => return Err(anyhow!("input {outpoint} not fungible")),
            };
            input_amounts.push(amount.value() as i64);
            let btc = wallet_utxos
                .iter()
                .find(|u| u.outpoint == *outpoint)
                .map(|u| u.value)
                .unwrap_or(0);
            input_btc.push(btc);
        }

        let total_input = input_amounts.iter().sum::<i64>();
        let send_amount = send_amount.unwrap_or(total_input);
        if send_amount > total_input {
            return Err(anyhow!(
                "invoice amount {send_amount} exceeds input total {total_input}"
            ));
        }
        let change_amount = total_input - send_amount;

        let recipient_seal = BlindSeal::<TxPtr>::new_random_vout(1);
        builder = builder.add_fungible_state(
            "assetOwner",
            recipient_seal,
            Amount::from(send_amount as u64),
        )?;
        if change_amount > 0 {
            let change_seal = BlindSeal::<TxPtr>::new_random_vout(2);
            builder = builder.add_fungible_state(
                "assetOwner",
                change_seal,
                Amount::from(change_amount as u64),
            )?;
        }
        let transition = builder.complete_transition()?;

        // ---- BTC funding ----
        // RGB receive outputs are dust (546 sats) so a single seal usually cannot cover the
        // recipient dust output + miner fee. When the seal BTC is insufficient, pull additional
        // bridge-owned BTC UTXOs (TSS script, e.g. the deposit change output) as pure-BTC fee
        // inputs. They carry no RGB state and are not part of the transition — they only fund
        // the carrier transaction, and their excess returns to the TSS change output.
        let seal_btc_total = input_btc.iter().sum::<u64>();
        // (outpoint, btc value, script). The script comes from the candidate / wallet view so the
        // PSBT can be filled without a second lookup.
        let mut extra_fee_inputs: Vec<(OutPoint, u64, ScriptBuf)> = Vec::new();
        let mut total_btc = seal_btc_total;
        let mut n_inputs = input_outpoints.len();
        // Largest candidate first, so the fewest inputs cover the gap.
        let mut ordered_candidates: Vec<&FeeInputCandidate> = match fee_candidates {
            Some(c) => c.iter().collect(),
            None => Vec::new(),
        };
        ordered_candidates.sort_by_key(|c| std::cmp::Reverse(c.value));
        // Output model: with RGB change (change_amount > 0) the tx carries 4 outputs —
        // commitment host (OP_RETURN or tapret P2TR), recipient, RGB change seal (dust), plain
        // change — so the funding target must include both the change-seal dust and a non-dust
        // plain change (P2WPKH dust limit, the same threshold as SWEEP_DUST_LIMIT). Without RGB
        // change it stays at 3 outputs. A withdrawal (`withdraw_commitment` present) adds the
        // trailing burn OP_RETURN and pays dust to the tapret host, so its model is 5 outputs
        // (with RGB change) or 4 (without) plus `extra_output_bytes`.
        let n_outputs: usize = (if change_amount > 0 { 4 } else { 3 }) + usize::from(tapret_host);
        loop {
            let est_vbytes =
                (10 + 41 * n_inputs + 31 * n_outputs + 68 * n_inputs) as u64 + extra_output_bytes;
            let fee = est_vbytes * fee_rate;
            let base_need = recipient_btc + host_dust + fee;
            let leftover = total_btc.saturating_sub(base_need);
            // change_amount == 0 with a leftover in (0, dust) must not emit a dust plain output:
            // keep pulling candidates until it clears the dust limit, or fail below.
            let need = if change_amount > 0 {
                base_need + recipient_btc + SWEEP_DUST_LIMIT
            } else if total_btc >= base_need && leftover > 0 && leftover < SWEEP_DUST_LIMIT {
                base_need + SWEEP_DUST_LIMIT
            } else {
                base_need
            };
            if total_btc >= need {
                break;
            }
            let next: Option<(OutPoint, u64, ScriptBuf)> = match fee_candidates {
                // 提现路径：**只能**从桥预留的候选里取。绝不回读钱包另挑主池 UTXO —— 选池、
                // 锁池、排除 RGB seal 全部收敛在 Go 侧 btcwallet 一处（消除跨进程重复选择）。
                Some(_) => ordered_candidates
                    .iter()
                    .copied()
                    .find(|c| {
                        !input_outpoints.contains(&c.outpoint)
                            && !extra_fee_inputs.iter().any(|(o, _, _)| o == &c.outpoint)
                    })
                    .map(|c| (c.outpoint, c.value, c.script_pubkey.clone())),
                // Test-sim / E2E 用户付款：模拟用户自己出费，保持既有的钱包自选行为。
                None => wallet_utxos
                    .iter()
                    .filter(|u| u.script_pubkey == self.tss_script)
                    .filter(|u| !self.ledger.seals.contains_key(&u.outpoint.to_string()))
                    .filter(|u| !input_outpoints.contains(&u.outpoint))
                    .filter(|u| !extra_fee_inputs.iter().any(|(o, _, _)| o == &u.outpoint))
                    .max_by_key(|u| u.value)
                    .map(|u| (u.outpoint, u.value, u.script_pubkey.clone())),
            };
            match next {
                Some((outpoint, value, script)) => {
                    total_btc += value;
                    extra_fee_inputs.push((outpoint, value, script));
                    n_inputs += 1;
                }
                None => {
                    let host_part = if host_dust > 0 {
                        format!("{host_dust} tapret host dust + ")
                    } else {
                        String::new()
                    };
                    let need_desc = if change_amount > 0 {
                        format!(
                            "{recipient_btc} recipient dust + {host_part}{fee} fee + \
                             {recipient_btc} RGB change-seal dust + {SWEEP_DUST_LIMIT} min plain \
                             change = {need}"
                        )
                    } else if need > base_need {
                        format!(
                            "{recipient_btc} recipient dust + {host_part}{fee} fee + \
                             {SWEEP_DUST_LIMIT} min plain change = {need}"
                        )
                    } else {
                        format!("{recipient_btc} + {host_part}{fee} = {need}")
                    };
                    let msg = format!(
                        "BTC inputs ({total_btc}) cannot cover output+fee ({need_desc}); {}",
                        if fee_candidates.is_some() {
                            "no remaining bridge-supplied fee-input candidate covers the gap \
                             (the sidecar does not select main-pool UTXOs itself)"
                        } else {
                            "no bridge-owned BTC fee UTXO available"
                        }
                    );
                    // 提现路径用独立、可识别的错误：桥据此补充候选后重试（gRPC RESOURCE_EXHAUSTED）。
                    return if fee_candidates.is_some() {
                        Err(FeeInputsInsufficient(msg).into())
                    } else {
                        Err(anyhow!(msg))
                    };
                }
            }
        }
        let est_vbytes =
            (10 + 41 * n_inputs + 31 * n_outputs + 68 * n_inputs) as u64 + extra_output_bytes;
        let fee = est_vbytes * fee_rate;
        let change_btc = total_btc - recipient_btc - host_dust - fee;

        // 交易输入 = RGB seal 输入 + 桥自有费输入。
        let mut all_inputs: Vec<OutPoint> = input_outpoints.to_vec();
        let mut all_input_btc: Vec<u64> = input_btc.clone();
        for (o, v, _) in &extra_fee_inputs {
            all_inputs.push(*o);
            all_input_btc.push(*v);
        }
        let mut tx = Transaction {
            version: bitcoin::transaction::Version::TWO,
            lock_time: LockTime::ZERO,
            input: all_inputs
                .iter()
                .map(|o| TxIn {
                    previous_output: *o,
                    script_sig: ScriptBuf::new(),
                    sequence: Sequence::MAX,
                    witness: Witness::new(),
                })
                .collect(),
            output: vec![
                if tapret_host {
                    TxOut {
                        value: bitcoin::Amount::from_sat(Self::TAPRET_HOST_DUST),
                        script_pubkey: Self::tapret_host_script()?,
                    }
                } else {
                    TxOut {
                        value: bitcoin::Amount::from_sat(0),
                        script_pubkey: ScriptBuf::new_op_return([]),
                    }
                },
                TxOut {
                    value: bitcoin::Amount::from_sat(recipient_btc),
                    script_pubkey: recipient_script.clone(),
                },
            ],
        };
        if change_amount > 0 {
            // The RGB change seal (always vout 2, the outpoint the transition commits to) carries
            // only dust. The rest of the BTC change goes to a **separate plain** output (vout 3) on
            // the same script: merging it into the RGB seal would convert the entire fee input into
            // an RGB seal and drain the bridge's plain pool, so the next withdrawal could not pay
            // its carrier fee.
            if change_btc <= recipient_btc {
                return Err(anyhow!(
                    "BTC change {change_btc} cannot fund the {recipient_btc}-sat RGB change seal \
                     without leaving a sub-dust plain change"
                ));
            }
            tx.output.push(TxOut {
                value: bitcoin::Amount::from_sat(recipient_btc),
                script_pubkey: change_script.clone(),
            });
            tx.output.push(TxOut {
                value: bitcoin::Amount::from_sat(change_btc - recipient_btc),
                script_pubkey: change_script.clone(),
            });
        } else if change_btc > 0 {
            // No RGB change (send-all / consolidation): the leftover fee-input BTC is plain change
            // back to the pool, as before. The loop above already avoids sub-dust leftovers; this
            // is a defensive guard against ever emitting a dust plain-change output.
            if change_btc < SWEEP_DUST_LIMIT {
                return Err(anyhow!(
                    "BTC plain change {change_btc} is below the {SWEEP_DUST_LIMIT}-sat dust limit"
                ));
            }
            tx.output.push(TxOut {
                value: bitcoin::Amount::from_sat(change_btc),
                script_pubkey: change_script.clone(),
            });
        }
        if let Some(script) = commitment_script {
            tx.output.push(TxOut {
                value: bitcoin::Amount::from_sat(0),
                script_pubkey: script,
            });
        }
        let mut psbt = Psbt::from_unsigned_tx(tx)?;
        // The wallet view resolves the RGB seal inputs (their script/value); the fee candidates
        // carry their own script/value, so add any the wallet does not already know to the lookup
        // used for PSBT filling. This is a read of the candidate data, never a selection.
        let mut fill_utxos = wallet_utxos.clone();
        for (outpoint, value, script) in &extra_fee_inputs {
            if !fill_utxos.iter().any(|u| u.outpoint == *outpoint) {
                fill_utxos.push(WalletUtxo {
                    outpoint: *outpoint,
                    value: *value,
                    script_pubkey: script.clone(),
                    height: None,
                });
            }
        }
        fill_psbt_inputs(
            &mut psbt,
            &all_inputs,
            &fill_utxos,
            &self.tss_script,
            &|script| self.wallet.witness_script_for(script),
        )?;

        psbt.push_rgb_transition(transition.clone())?;
        if tapret_host {
            psbt.outputs[0].tap_internal_key = Some(Self::tapret_host_key()?);
            psbt.outputs[0].set_mpc_entropy(rand::rng().random::<u64>())?;
            psbt.outputs[0].set_tapret_host();
            psbt.set_rgb_close_method(CloseMethod::TapretFirst);
        } else {
            psbt.outputs[0].set_opret_host();
            psbt.outputs[0].set_mpc_entropy(rand::rng().random::<u64>())?;
            psbt.set_rgb_close_method(CloseMethod::OpretFirst);
        }
        let fascia = psbt.rgb_commit()?;
        let txid = psbt.get_txid();
        // Cache the un-broadcast anchor so the withdrawal consignment can be validated (locally by
        // the official node AND by signing nodes via the shared sidecar) before the tx is signed &
        // broadcast. rgb_commit wrote the commitment into unsigned_tx, so its txid == `txid`.
        self.local_anchors
            .lock()
            .unwrap()
            .insert(txid, psbt.unsigned_tx.clone());

        let recipient_out = OutputSeal::with(txid, 1);
        let mut outputs = vec![recipient_out];
        if change_amount > 0 {
            outputs.push(OutputSeal::with(txid, 2));
        }
        let transfer: Consignment<true> = self
            .stock()?
            .transfer_from_fascia(contract_id, outputs, [], [], &fascia, None)
            .map(|(consignment, _proofs)| consignment)
            .map_err(|e| anyhow!("transfer_from_fascia: {e:?}"))?;
        let consignment = consignment_to_bytes(&transfer)?;

        Ok(BuildTransferOutcome {
            psbt,
            input_amounts,
            input_btc_values: all_input_btc,
            consignment,
            fascia,
            txid,
            recipient_vout: 1,
            change_vout: if change_amount > 0 { Some(2) } else { None },
            change_amount,
            used_fee_inputs: extra_fee_inputs
                .iter()
                .map(|(o, _, _)| o.to_string())
                .collect(),
        })
    }

    pub fn broadcast(&self, tx: &Transaction) -> Result<Txid> {
        self.rpc
            .send_raw_transaction(tx)
            .map_err(|e| anyhow!("broadcast: {e}"))
    }

    /// Wait until the tx is visible to the indexer (electrs polls every few seconds).
    pub fn wait_tx(&self, txid: Txid, timeout: std::time::Duration) -> Result<()> {
        let start = std::time::Instant::now();
        while start.elapsed() < timeout {
            if self
                .rpc
                .get_transaction(&txid)
                .map(|o| o.is_some())
                .unwrap_or(false)
            {
                return Ok(());
            }
            std::thread::sleep(std::time::Duration::from_millis(250));
        }
        anyhow::bail!("tx {txid} not visible to btcd within {timeout:?}")
    }

    // ===================================================================
    // Withdrawals
    // ===================================================================

    /// Build an unsigned withdrawal.
    ///
    /// `input_seals` empty ⇒ the usual path: pick spendable (minted) seals covering `amount`, and
    /// record the resulting build.
    ///
    /// `input_seals` non-empty ⇒ **replay** (E9-A): spend exactly these outpoints, ignoring their
    /// lifecycle status, and re-issue the recorded build for them (same PSBT ⇒ same txid). The
    /// bridge uses it to retry a withdrawal whose first attempt already advanced the ledger (spent
    /// seal → `Consumed`, change seal → `Minted`): selecting by status then picks a *different*
    /// seal set, which yields a second, independently valid transfer — the user is paid twice for a
    /// single on-chain burn. If no build is recorded for the given seals (the record is gone), the
    /// build is made from them directly: same seals, but a different transaction.
    ///
    /// The caller is not trusted: each outpoint must actually carry `symbol`'s contract state in
    /// the Stock (the same check `build_transfer` performs per input, made explicit here so the
    /// failure names the seal).
    ///
    /// `fee_candidates` are the **only** source of extra BTC fee inputs. They come from the Go
    /// btcwallet, which reserves and leases them and already excludes RGB seals; the sidecar must
    /// never select a main-pool UTXO itself (that would race the BTC withdrawal path). If the seal
    /// BTC plus these candidates cannot cover recipient dust + fee, the build fails with
    /// [`FeeInputsInsufficient`].
    ///
    /// A withdrawal always carries its chain33 burn commitment
    /// (`rgbx:withdraw:<chain33_tx_hash>` OP_RETURN), so on-chain Confirm can bind the BTC
    /// transaction to this burn and the terminal guard can key on it. `chain33_tx_hash` must be
    /// the 32-byte chain33 withdrawal transaction hash; empty or malformed hashes are rejected.
    #[allow(clippy::too_many_arguments)]
    pub fn build_withdrawal_with_commitment(
        &mut self,
        symbol: &str,
        amount: i64,
        recipient_invoice: &str,
        change_address: &str,
        fee_rate: u64,
        input_seals: &[String],
        fee_candidates: &[FeeInputCandidate],
        chain33_tx_hash: &[u8],
    ) -> Result<BuildTransferOutcome> {
        if amount <= 0 {
            return Err(anyhow!("withdrawal amount must be positive, got {amount}"));
        }
        if chain33_tx_hash.len() != Self::CHAIN33_TX_HASH_LEN {
            return Err(PermanentError(format!(
                "chain33 withdrawal hash must be exactly {} bytes, got {}",
                Self::CHAIN33_TX_HASH_LEN,
                chain33_tx_hash.len()
            ))
            .into());
        }
        // 先从链上对账 seal 生命周期：上一笔提现的 change seal 只有在其锚定 tx 上链后
        // （PendingMint -> Minted，sync 依据 TSS UTXO 集合推导）才可花。否则紧接的下一笔
        // 提现在 select_seals 阶段会报 "0 minted seals"（充值 settle 路径在 test_sim 里
        // 会显式 sync，提现路径漏了这步）。
        self.sync()?;
        let request_key = withdrawal_request_key(
            symbol,
            amount,
            recipient_invoice,
            change_address,
            chain33_tx_hash,
        );
        // Terminal guard: a chain33 burn that already has a finalized withdrawal must never fall
        // through to `select_seals` and build/sign/broadcast a second payout (unbacked loss).
        // The only allowed outcome is an idempotent replay of the exact archived finalized build
        // (same seal set ⇒ same txid); everything else — archive pruned, different seals, a
        // different request for the same burn — is a terminal error.
        if let Some(burn_key) = (!chain33_tx_hash.is_empty()).then(|| hex_encode(chain33_tx_hash)) {
            if let Some(finalized_txid) = self
                .ledger
                .finalized_withdrawal_requests
                .get(&burn_key)
                .cloned()
            {
                if !input_seals.is_empty() {
                    let mut outpoints: Vec<OutPoint> = Vec::with_capacity(input_seals.len());
                    for s in input_seals {
                        let outpoint = OutPoint::from_str(s)
                            .map_err(|e| anyhow!("invalid input seal {s:?}: {e}"))?;
                        if !outpoints.contains(&outpoint) {
                            outpoints.push(outpoint);
                        }
                    }
                    let digest = key_digest(&seal_set_key(&outpoints));
                    let matches = self
                        .ledger
                        .finalized_withdrawals
                        .get(&finalized_txid)
                        .and_then(|fin| fin.seal_set_digest.as_deref())
                        .is_some_and(|expected| expected == digest);
                    if !matches {
                        return Err(PermanentError(format!(
                            "withdrawal request was already finalized (txid {finalized_txid}) \
                             and cannot be rebuilt over a different seal set"
                        ))
                        .into());
                    }
                }
                return self.replay_finalized_withdrawal(
                    &finalized_txid,
                    symbol,
                    recipient_invoice,
                    change_address,
                    chain33_tx_hash,
                    &request_key,
                );
            }
        }
        // Fail closed if a finalized withdrawal somehow has no burn mapping (e.g. a ledger
        // tampered with after open): never let an unmapped legacy entry reach `select_seals`.
        if self.ledger.has_unmapped_finalized_withdrawals() {
            return Err(PermanentError(
                "ledger has already finalized withdrawals without a chain33 burn mapping; \
                 refusing to select seals for a possible second payout"
                    .to_string(),
            )
            .into());
        }
        let input_outpoints: Vec<OutPoint> = if input_seals.is_empty() {
            // An empty-`input_seals` retry of a build already made for this request must return
            // that build, not re-select seals: the first build reserved its seals, so selection
            // would skip them and pick a different set (or fail), building a second, conflicting
            // payment for the same burn.
            if let Some(indexed) = self.ledger.withdrawal_requests.get(&request_key).cloned() {
                match self.builds.get(&indexed.seal_set_key)? {
                    Some(rec) => {
                        return self.replay_recorded_withdrawal(
                            rec,
                            symbol,
                            recipient_invoice,
                            change_address,
                            chain33_tx_hash,
                            &request_key,
                        );
                    }
                    None => {
                        if self
                            .ledger
                            .finalized_withdrawals
                            .contains_key(&indexed.txid)
                        {
                            bail!(
                                "withdrawal request was already finalized (txid {}) and its build archive ({}) is no longer available",
                                indexed.txid,
                                indexed.seal_set_key
                            );
                        }
                        bail!(
                            "withdrawal request already has pending build {} but its build archive ({}) is missing",
                            indexed.txid,
                            indexed.seal_set_key
                        );
                    }
                }
            }
            let (seals, _total) = self.ledger.select_seals(symbol, amount)?;
            seals
                .iter()
                .map(|s| OutPoint::from_str(&s.outpoint))
                .collect::<Result<_, _>>()?
        } else {
            let outpoints = self.replay_input_seals(symbol, input_seals)?;
            let key = seal_set_key(&outpoints);
            if let Some(indexed) = self.ledger.withdrawal_requests.get(&request_key) {
                if indexed.seal_set_key != key {
                    if self
                        .ledger
                        .finalized_withdrawals
                        .contains_key(&indexed.txid)
                    {
                        bail!(
                            "withdrawal request was already finalized as build {} over different seals",
                            indexed.txid
                        );
                    }
                    bail!(
                        "withdrawal request already has pending build {} over different seals",
                        indexed.txid
                    );
                }
            }
            outpoints
        };
        let change_script = Address::from_str(change_address)?
            .require_network(self.cfg.network)
            .map_err(|e| anyhow!("change address network: {e}"))?
            .script_pubkey();
        // Replay: hand back the recorded build of this seal set verbatim. Rebuilding instead would
        // produce a *different* transaction — the build draws fresh random blinding factors for the
        // recipient/change seals on every run, so even identical inputs give a different RGB
        // commitment (and txid), i.e. a second, conflicting spend of the same seal rather than a
        // replay. Only a recorded PSBT can be replayed byte for byte.
        //
        // O3：记录在冷层归档里（`builds/<digest>.json`）。取不回来时**一律报错**，绝不静默重建
        // ——`BuildStore::get` 对"归档损坏/已裁剪"返回 Err，对"从没建过"才返回 Ok(None)，后者落到
        // 下面 fail-closed 的重建路径（C4：重放要花的 seal 早被花掉，钱包里查不到它的脚本与面额，
        // 重建必然报错而不是造出第二笔支付）。
        //
        // The lookup is unconditional, including when `input_seals` is empty: the archive is
        // written before the ledger save, so a crash in between leaves the archive with no
        // persisted reservation/pending record. A retry with empty `input_seals` deterministically
        // re-selects the same seal set; replaying the archived build makes that retry idempotent
        // instead of rebuilding a different txid that `BuildStore::put` refuses to overwrite.
        let seal_key = seal_set_key(&input_outpoints);
        if let Some(rec) = self.builds.get(&seal_key)? {
            return self.replay_recorded_withdrawal(
                rec,
                symbol,
                recipient_invoice,
                change_address,
                chain33_tx_hash,
                &request_key,
            );
        }
        let outcome = self.build_transfer_inner(
            symbol,
            &input_outpoints,
            recipient_invoice,
            &change_script,
            fee_rate,
            546, // dust to the withdrawal recipient
            Some(fee_candidates),
            (!chain33_tx_hash.is_empty()).then_some(chain33_tx_hash),
        )?;
        let asset_id = self
            .ledger
            .asset(symbol)
            .map(|a| a.asset_id.clone())
            .unwrap_or_default();
        // Record the build so a retry of this withdrawal (same seals) can replay it verbatim.
        //
        // O3：写进**冷层归档**（一次写、永不重写），**先于** `save()` 并且对 IO 错误硬失败 ——
        // 归档的契约是"返回给调用方之前已在盘上"，否则桥拿着这份 PSBT 重试时会取不回来。
        // Check the seal reservation BEFORE writing the one-shot archive: a conflict must not
        // leave an orphan archive behind (the archive is never overwritten and would block a
        // later legitimate build over the same seals).
        let input_seal_strings: Vec<String> =
            input_outpoints.iter().map(|o| o.to_string()).collect();
        let txid_str = outcome.txid.to_string();
        self.ledger
            .check_seal_reservation_conflicts(&txid_str, &input_seal_strings)?;
        self.builds.put(
            &seal_key,
            &RecordedWithdrawal {
                txid: txid_str.clone(),
                asset_id: asset_id.clone(),
                asset_symbol: symbol.to_string(),
                input_outpoints: input_seal_strings.clone(),
                change_vout: outcome.change_vout,
                change_amount: outcome.change_amount,
                psbt_hex: hex_encode(&outcome.psbt.serialize()),
                consignment_hex: hex_encode(&outcome.consignment),
                input_amounts: outcome.input_amounts.clone(),
                fascia_hex: hex_encode(&fascia_to_bytes(&outcome.fascia)?),
            },
        )?;
        // Reserve the spent seals for this pending build before persisting the ledger: a second
        // withdrawal/consolidation must not select the same seals while this build is in flight.
        self.ledger.reserve_seals(&txid_str, &input_seal_strings)?;
        self.ledger.withdrawal_requests.insert(
            request_key.clone(),
            WithdrawalRequestRec {
                txid: txid_str.clone(),
                seal_set_key: seal_key.clone(),
            },
        );
        if let Err(e) = self.save() {
            // The archive stays on disk so a retry replays it, but the in-memory reservation and
            // request index must not outlive the failed save.
            self.ledger.release_seal_reservations(&txid_str);
            self.ledger.withdrawal_requests.remove(&request_key);
            return Err(e);
        }
        let all_input_outpoints = outcome
            .psbt
            .unsigned_tx
            .input
            .iter()
            .map(|i| i.previous_output)
            .collect();
        let all_input_prevouts = psbt_input_prevouts(&outcome.psbt)?;
        self.pending_withdrawals.insert(
            outcome.txid.to_string(),
            PendingWithdrawal {
                txid: outcome.txid,
                asset_id,
                asset_symbol: symbol.to_string(),
                input_outpoints,
                all_input_outpoints,
                all_input_prevouts,
                change_vout: outcome.change_vout,
                change_amount: outcome.change_amount,
                fascia: outcome.fascia.clone(),
            },
        );
        Ok(outcome)
    }

    /// Handle a retry for a chain33 burn hash that already has a finalized withdrawal.
    ///
    /// Only an idempotent replay of the archived finalized build is allowed. The archive is
    /// located from `finalized_withdrawals[txid].seal_set_digest` (persisted), so the guard
    /// holds after a restart and after `withdrawal_requests` entries are dropped; when the
    /// archive is missing or pruned — or the archived build does not match the request — this
    /// returns a terminal error naming the finalized txid instead of ever building a new payout.
    #[allow(clippy::too_many_arguments)]
    fn replay_finalized_withdrawal(
        &mut self,
        finalized_txid: &str,
        symbol: &str,
        recipient_invoice: &str,
        change_address: &str,
        chain33_tx_hash: &[u8],
        request_key: &str,
    ) -> Result<BuildTransferOutcome> {
        let terminal = |detail: String| -> anyhow::Error {
            PermanentError(format!(
                "withdrawal request was already finalized (txid {finalized_txid}): {detail}"
            ))
            .into()
        };
        let Some(digest) = self
            .ledger
            .finalized_withdrawals
            .get(finalized_txid)
            .and_then(|fin| fin.seal_set_digest.clone())
        else {
            return Err(terminal(
                "its finalized record has no build archive reference".to_string(),
            ));
        };
        let rec = match self.builds.get_by_digest(&digest) {
            Ok(Some(rec)) => rec,
            Ok(None) => {
                return Err(terminal(
                    "its build archive is no longer available".to_string(),
                ))
            }
            Err(e) => {
                return Err(terminal(format!(
                    "its build archive cannot be replayed: {e:#}"
                )))
            }
        };
        if rec.txid != finalized_txid {
            return Err(terminal(format!(
                "its build archive holds txid {}",
                rec.txid
            )));
        }
        match self.replay_recorded_withdrawal(
            rec,
            symbol,
            recipient_invoice,
            change_address,
            chain33_tx_hash,
            request_key,
        ) {
            Ok(outcome) => Ok(outcome),
            Err(e) => Err(terminal(format!("{e:#}"))),
        }
    }

    /// Re-issue the withdrawal build recorded for a seal set (`RecordedWithdrawal`): the same
    /// unsigned PSBT, consignment and fascia, hence the same txid — an idempotent replay of the
    /// first attempt instead of a second payment for the same on-chain burn.
    ///
    /// The record is keyed by the seal set, so a request that happens to name the same seals but is
    /// a *different* withdrawal would otherwise be handed someone else's build. It is therefore
    /// checked against the request (asset, recipient, change script, sent amount) before it is
    /// re-issued; a mismatch is an error, never a quiet substitution.
    fn replay_recorded_withdrawal(
        &mut self,
        rec: RecordedWithdrawal,
        symbol: &str,
        recipient_invoice: &str,
        change_address: &str,
        chain33_tx_hash: &[u8],
        request_key: &str,
    ) -> Result<BuildTransferOutcome> {
        if rec.asset_symbol != symbol {
            return Err(anyhow!(
                "recorded withdrawal {} is for asset {}, not {symbol}",
                rec.txid,
                rec.asset_symbol
            ));
        }
        let psbt = Psbt::deserialize(&hex_decode(&rec.psbt_hex)?)
            .map_err(|e| anyhow!("recorded withdrawal {}: bad psbt: {e}", rec.txid))?;
        if !chain33_tx_hash.is_empty() {
            let expected = Self::withdrawal_commitment_script(chain33_tx_hash)?;
            if !psbt
                .unsigned_tx
                .output
                .iter()
                .any(|o| o.script_pubkey == expected)
            {
                return Err(anyhow!(
                    "recorded withdrawal {}: withdraw commitment differs from the request",
                    rec.txid
                ));
            }
        }
        let invoice = parse_invoice(recipient_invoice)?;
        let recipient_script = invoice
            .witness_script
            .clone()
            .ok_or_else(|| anyhow!("blinded-receive invoices not supported for transfers (v1)"))?;
        let change_script = Address::from_str(change_address)?
            .require_network(self.cfg.network)
            .map_err(|e| anyhow!("change address network: {e}"))?
            .script_pubkey();
        let mismatch = |what: &str| {
            anyhow!(
                "recorded withdrawal {}: {what} differs from the request",
                rec.txid
            )
        };
        let recipient_out = psbt
            .unsigned_tx
            .output
            .get(1)
            .ok_or_else(|| mismatch("no recipient output"))?;
        if recipient_out.script_pubkey != recipient_script {
            return Err(mismatch("recipient script"));
        }
        if let Some(vout) = rec.change_vout {
            let change_out = psbt
                .unsigned_tx
                .output
                .get(vout as usize)
                .ok_or_else(|| mismatch("no change output"))?;
            if change_out.script_pubkey != change_script {
                return Err(mismatch("change script"));
            }
        }
        let sent: i64 = rec.input_amounts.iter().sum::<i64>() - rec.change_amount;
        if let Some(amount) = invoice.amount {
            if sent != amount.value() as i64 {
                return Err(mismatch("sent amount"));
            }
        }
        let fascia = fascia_from_bytes(&hex_decode(&rec.fascia_hex)?)?;
        let input_outpoints = rec
            .input_outpoints
            .iter()
            .map(|s| OutPoint::from_str(s))
            .collect::<Result<Vec<_>, _>>()?;
        // The recorded PSBT pins its own fee inputs; report the ones that are not RGB seal inputs
        // so the bridge releases only the reservations this replay did not consume.
        let seal_set: std::collections::HashSet<String> =
            input_outpoints.iter().map(|o| o.to_string()).collect();
        let used_fee_inputs: Vec<String> = psbt
            .unsigned_tx
            .input
            .iter()
            .map(|i| i.previous_output.to_string())
            .filter(|op| !seal_set.contains(op))
            .collect();
        let finalized = self.ledger.finalized_withdrawals.contains_key(&rec.txid);
        // Re-arm the reservation for an unfinalized build (sticky replay of the same txid is
        // allowed to keep it). Finalized builds already consumed their seals.
        if !finalized {
            self.ledger.reserve_seals(&rec.txid, &rec.input_outpoints)?;
        }
        let prior_index = self.ledger.withdrawal_requests.get(request_key).cloned();
        let rec_seal_key = seal_set_key_of_strs(&rec.input_outpoints);
        // A finalized build is tracked by `finalized_withdrawal_requests`; re-indexing its
        // request here would just grow `withdrawal_requests` with entries prune has to clean up.
        let index_changed = !finalized
            && prior_index
                .as_ref()
                .is_none_or(|r| r.txid != rec.txid || r.seal_set_key != rec_seal_key);
        if index_changed {
            self.ledger.withdrawal_requests.insert(
                request_key.to_string(),
                WithdrawalRequestRec {
                    txid: rec.txid.clone(),
                    seal_set_key: rec_seal_key,
                },
            );
        }
        if !finalized || index_changed {
            if let Err(e) = self.save() {
                // Match the fresh-build path: a failed ledger save must not leave the
                // in-memory reservation/index behind, otherwise an in-process retry wouldn't see
                // the same state.
                if !finalized {
                    self.ledger.release_seal_reservations(&rec.txid);
                }
                match prior_index {
                    Some(prev) => {
                        self.ledger
                            .withdrawal_requests
                            .insert(request_key.to_string(), prev);
                    }
                    None => {
                        self.ledger.withdrawal_requests.remove(request_key);
                    }
                }
                return Err(e);
            }
        }
        // Re-cache the recorded anchor as a local (tentative) witness: `finalize_withdrawal`
        // dropped it from `local_anchors` after the first attempt, and the retry's consignment
        // validation must still resolve the not-yet-broadcast anchor transaction.
        self.local_anchors
            .lock()
            .unwrap()
            .insert(psbt.unsigned_tx.compute_txid(), psbt.unsigned_tx.clone());
        // Re-arm the in-memory pending entry: after a sidecar restart it is empty, and
        // `finalize_withdrawal` needs it to merge the transition. (When the first attempt already
        // finalized, the persisted `finalized_withdrawals` record short-circuits that instead.)
        let all_input_outpoints = psbt
            .unsigned_tx
            .input
            .iter()
            .map(|i| i.previous_output)
            .collect();
        let all_input_prevouts = psbt_input_prevouts(&psbt)?;
        self.pending_withdrawals.insert(
            rec.txid.clone(),
            PendingWithdrawal {
                txid: psbt.unsigned_tx.compute_txid(),
                asset_id: rec.asset_id,
                asset_symbol: rec.asset_symbol,
                input_outpoints,
                all_input_outpoints,
                all_input_prevouts,
                change_vout: rec.change_vout,
                change_amount: rec.change_amount,
                fascia: fascia.clone(),
            },
        );
        let input_btc_values = psbt
            .inputs
            .iter()
            .map(|i| {
                i.witness_utxo
                    .as_ref()
                    .map(|u| u.value.to_sat())
                    .unwrap_or(0)
            })
            .collect();
        Ok(BuildTransferOutcome {
            txid: psbt.unsigned_tx.compute_txid(),
            input_amounts: rec.input_amounts,
            input_btc_values,
            consignment: hex_decode(&rec.consignment_hex)?,
            fascia,
            psbt,
            recipient_vout: 1,
            change_vout: rec.change_vout,
            change_amount: rec.change_amount,
            used_fee_inputs,
        })
    }

    /// Abandon a pending withdrawal build: drop its in-memory entry and release the seal
    /// reservations it held so the seals become selectable again, and remove its replay archive
    /// (the build was never signed/broadcast, so it must never be replayed). Idempotent: an
    /// unknown or already-abandoned txid returns `false` without touching anything. The gRPC
    /// `AbandonWithdrawal` RPC and the Go bridge's release path drive this.
    ///
    /// Ordering: the archive is removed BEFORE any bookkeeping mutation, and an in-memory change
    /// is rolled back if `save()` fails, so a retry after an I/O error sees the same state and
    /// completes the cleanup instead of leaving a persistent reservation with no client handle.
    pub fn abandon_withdrawal(&mut self, txid: &str) -> Result<bool> {
        let has_pending = self.pending_withdrawals.contains_key(txid);
        let reserved: Vec<String> = self
            .ledger
            .pending_seal_reservations
            .iter()
            .filter(|(_, holder)| holder.as_str() == txid)
            .map(|(outpoint, _)| outpoint.clone())
            .collect();
        let had_reservation = !reserved.is_empty();
        if !has_pending && !had_reservation {
            return Ok(false);
        }
        // The abandoned build will never be replayed (it was never signed/broadcast); drop its
        // archive so the released seals can be built into a fresh withdrawal later.
        let archive_key = self
            .pending_withdrawals
            .get(txid)
            .map(|p| seal_set_key(&p.input_outpoints))
            .or_else(|| (!reserved.is_empty()).then(|| seal_set_key_of_strs(&reserved)));
        if let Some(key) = archive_key {
            // If this fails, nothing below runs: the pending entry / reservation stays intact
            // (memory and disk), so the caller's retry sees the exact same state.
            self.builds.remove(&key)?;
        }
        let previous_reservations = self.ledger.pending_seal_reservations.clone();
        let previous_requests = self.ledger.withdrawal_requests.clone();
        let removed_pending = self.pending_withdrawals.remove(txid);
        self.ledger.release_seal_reservations(txid);
        self.ledger
            .withdrawal_requests
            .retain(|_, rec| rec.txid != txid);
        if let Err(e) = self.save() {
            // Roll back the in-memory bookkeeping; the archive is already gone, and the retry
            // will treat the missing archive as an idempotent remove and persist the release.
            if let Some(p) = removed_pending {
                self.pending_withdrawals.insert(txid.to_string(), p);
            }
            self.ledger.pending_seal_reservations = previous_reservations;
            self.ledger.withdrawal_requests = previous_requests;
            return Err(e);
        }
        Ok(true)
    }

    /// Resolve caller-given replay input seals (see `build_withdrawal`).
    ///
    /// The seal *status* is deliberately **not** filtered — a replay spends seals the first
    /// attempt already marked `Consumed`, which is the whole point. What is enforced instead is
    /// that every outpoint really carries this contract's state in the Stock: without that check
    /// a caller could make the sidecar build a transfer out of arbitrary UTXOs.
    fn replay_input_seals(&self, symbol: &str, input_seals: &[String]) -> Result<Vec<OutPoint>> {
        let asset = self
            .ledger
            .asset(symbol)
            .ok_or_else(|| PermanentError(format!("asset {symbol} not issued")))?;
        let contract_id = ContractId::from_str(&asset.asset_id)?;
        let mut out: Vec<OutPoint> = Vec::with_capacity(input_seals.len());
        for s in input_seals {
            let outpoint =
                OutPoint::from_str(s).map_err(|e| anyhow!("invalid input seal {s:?}: {e}"))?;
            let assignments = self
                .stock()?
                .contract_assignments_for(contract_id, [outpoint])
                .map_err(|e| anyhow!("assignments: {e:?}"))?;
            if !assignments.contains_key(&OutputSeal::new(outpoint)) {
                return Err(anyhow!(
                    "requested input seal {outpoint} has no {} state",
                    asset.asset_id
                ));
            }
            if !out.contains(&outpoint) {
                out.push(outpoint);
            }
        }
        if out.is_empty() {
            return Err(anyhow!("empty input seal list"));
        }
        Ok(out)
    }

    /// Complete a withdrawal: verify the signed PSBT (segwit signing keeps the txid),
    /// mark input seals consumed, record the change seal, return (txid, recipient, change).
    pub fn finalize_withdrawal(
        &mut self,
        signed_psbt: &Psbt,
    ) -> Result<(Txid, String, Option<String>)> {
        let tx = signed_psbt.clone().extract_tx()?;
        let txid = tx.compute_txid();
        verify_signed_psbt(signed_psbt, &tx, "finalize_withdrawal")?;
        let burn_key = Self::withdrawal_commitment_hash(&tx).map(|h| hex_encode(&h));

        // Idempotent re-finalize (e.g. the bridge retrying after its broadcast failed): return the
        // values recorded by the first call instead of double-applying the transition.
        //
        // The record lives in the *persisted* ledger, so it survives a sidecar restart — a retry
        // that rebuilds the very same transaction (same seals ⇒ same txid, see `build_withdrawal`)
        // finds it and returns, instead of failing with "no pending withdrawal" or merging the
        // same fascia into the Stock twice. Either way the on-chain burn would never settle.
        if let Some(fin) = self
            .ledger
            .finalized_withdrawals
            .get(&txid.to_string())
            .cloned()
        {
            self.pending_withdrawals.remove(&txid.to_string());
            self.ledger.release_seal_reservations(&txid.to_string());
            // Clean up a replay-index entry left by an older build that did not remove it on
            // finalize; the finalized record itself is already persisted. Backfill the terminal
            // burn mapping for withdrawals finalized by an older build.
            let previous_requests = self.ledger.withdrawal_requests.clone();
            let previous_finalized_requests = self.ledger.finalized_withdrawal_requests.clone();
            self.ledger
                .withdrawal_requests
                .retain(|_, rec| rec.txid != txid.to_string());
            if let Some(burn_key) = burn_key {
                self.ledger
                    .finalized_withdrawal_requests
                    .entry(burn_key)
                    .or_insert_with(|| txid.to_string());
            }
            if self.ledger.withdrawal_requests != previous_requests
                || self.ledger.finalized_withdrawal_requests != previous_finalized_requests
            {
                if let Err(e) = self.save() {
                    self.ledger.withdrawal_requests = previous_requests;
                    self.ledger.finalized_withdrawal_requests = previous_finalized_requests;
                    return Err(e);
                }
            }
            return Ok((txid, fin.recipient_outpoint, fin.change_outpoint));
        }

        // One chain33 burn can back exactly one payout: refuse to finalize a second,
        // differently-built transaction carrying the same burn commitment.
        if let Some(burn_key) = burn_key.as_deref() {
            if let Some(prior) = self.ledger.finalized_withdrawal_requests.get(burn_key) {
                if prior != &txid.to_string() {
                    return Err(PermanentError(format!(
                        "withdrawal burn {burn_key} was already finalized as txid {prior}; \
                         refusing to finalize a second payout {txid}"
                    ))
                    .into());
                }
            }
        }

        // Keep the pending entry until the Stock merge succeeded, so a failure here leaves the
        // withdrawal retryable instead of dropping it.
        let pending = self
            .pending_withdrawals
            .get(&txid.to_string())
            .cloned()
            .ok_or_else(|| anyhow!("no pending withdrawal for txid {txid}"))?;
        assert_eq!(pending.txid, txid, "pending withdrawal txid mismatch");
        verify_psbt_prevouts(
            signed_psbt,
            &pending.all_input_outpoints,
            &pending.all_input_prevouts,
            "finalize_withdrawal",
        )?;

        // Merge our own transfer into the Stock. The bridge builds the withdrawal transition
        // itself, so - unlike the deposit path, where `provide_consignment` -> `accept_transfer`
        // records the received seal - nothing else would ever register this transition's output
        // seals. Without it the RGB state of the change seal is missing and the next withdrawal
        // fails with "outpoint <txid>:<vout> has no <contract> state".
        //
        // Done here (the PSBT is signed, broadcast is imminent) rather than at build time: a
        // built-but-never-signed withdrawal must not leave a tentative transition in the Stock,
        // since tentative witnesses take priority over mined ones. The anchor is still in
        // `local_anchors` (resolved as tentative) because the tx is broadcast only after this
        // call returns.
        //
        // The Stock commits its own SQL transaction, so snapshot both stores first: if the
        // ledger write below fails, the Stock is restored from this snapshot and the ledger from
        // the clone, leaving the withdrawal retryable instead of half-applied.
        let prev_ledger = self.ledger.clone();
        let stock_snapshot = self.snapshot_stock()?;
        let resolver = BtcdResolver {
            rpc: self.rpc.clone(),
            chain_net: self.chain_net,
            local_anchors: self.local_anchors.clone(),
        };
        self.stock_mut()?
            .consume_fascia(pending.fascia.clone(), resolver)
            .map_err(|e| anyhow!("consume_fascia: {e:?}"))?;

        for o in &pending.input_outpoints {
            let key = o.to_string();
            if let Some(s) = self.ledger.seals.get_mut(&key) {
                s.status = SealStatus::Consumed;
            }
        }
        if let Some(vout) = pending.change_vout {
            let outpoint = format!("{txid}:{vout}");
            self.ledger.upsert_seal(SealTxOut {
                outpoint: outpoint.clone(),
                asset_id: pending.asset_id.clone(),
                asset_symbol: pending.asset_symbol.clone(),
                amount: pending.change_amount,
                btc_value: tx
                    .output
                    .get(vout as usize)
                    .map(|o| o.value.to_sat() as i64)
                    .unwrap_or(0),
                maturity_height: 0,
                status: SealStatus::PendingMint,
                secret_seal_hex: None,
                min_confirmations: 0,
            });
        }
        let recipient_outpoint = format!("{txid}:1");
        let change_outpoint = pending.change_vout.map(|v| format!("{txid}:{v}"));
        // O3：把冷层归档的指针一并记下（摘要 = seal 集合的 sha256）。裁剪归档时只凭这条记录就能
        // 直接定位文件，不必扫描 `builds/`（目录里可能有上万个文件）。
        let seal_set_digest = Some(key_digest(&seal_set_key(&pending.input_outpoints)));
        // Recorded before `save()` so the "already finalized" marker is persisted in the same
        // write as the seal statuses it stands for — a crash in between must not leave the
        // transition applied in the Stock without the record that makes the retry a no-op.
        self.ledger.release_seal_reservations(&txid.to_string());
        // The request index only exists to route retries to the pending build's replay archive.
        // Once finalized there is no pending build anymore; keeping the entry would make the
        // index grow forever and misroute post-prune retries.
        self.ledger
            .withdrawal_requests
            .retain(|_, rec| rec.txid != txid.to_string());
        if let Some(burn_key) = burn_key {
            self.ledger
                .finalized_withdrawal_requests
                .insert(burn_key, txid.to_string());
        }
        self.ledger.finalized_withdrawals.insert(
            txid.to_string(),
            FinalizedWithdrawalRec {
                txid: txid.to_string(),
                recipient_outpoint: recipient_outpoint.clone(),
                change_outpoint: change_outpoint.clone(),
                seal_set_digest,
            },
        );
        if let Err(e) = self.save() {
            self.ledger = prev_ledger;
            return match self.rollback_stock(stock_snapshot) {
                Ok(()) => Err(e),
                Err(rb) => Err(anyhow!(
                    "{e:#} (rolling back the RGB stock after the failed ledger save also failed: {rb:#})"
                )),
            };
        }
        // Anchor is being broadcast; drop it from the local resolver cache now that the transition
        // is durably recorded (btcd will own it).
        self.local_anchors.lock().unwrap().remove(&txid);
        self.pending_withdrawals.remove(&txid.to_string());
        Ok((txid, recipient_outpoint, change_outpoint))
    }

    // ===================================================================
    // Seal consolidation
    // ===================================================================

    /// Dust paid to the consolidated output (same value as a receive seal).
    const CONSOLIDATION_DUST_SAT: u64 = 546;

    /// Threshold-driven consolidation: select up to `max_inputs` minted seals of `symbol` and merge
    /// them into one seal on the shared seal script.
    ///
    /// Returns `Ok(None)` when fewer than `min_seals` spendable seals exist — "nothing to do" is a
    /// normal tick result, not an error. The caller (the bridge's idle worker) then simply waits for
    /// the next tick.
    ///
    /// `min_confirmations` is applied to the seal's confirmation height as recorded by `sync`; a
    /// seal without a known height is not eligible while a non-zero requirement is configured.
    pub fn build_consolidation(
        &mut self,
        symbol: &str,
        min_seals: u32,
        max_inputs: u32,
        min_confirmations: u32,
        fee_rate: u64,
        fee_candidates: &[FeeInputCandidate],
    ) -> Result<Option<ConsolidationBuild>> {
        if max_inputs < 2 {
            return Err(NotEnoughSeals(format!(
                "consolidation needs at least two seal inputs, got max_inputs={max_inputs}"
            ))
            .into());
        }
        self.sync()?;
        let tip = self.synced_height() as u32;
        let mut minted: Vec<SealTxOut> = self
            .ledger
            .seals_for(symbol)
            .filter(|s| s.status == SealStatus::Minted)
            .filter(|s| !self.seal_in_flight(&s.outpoint))
            .filter(|s| consolidation_confirmed(s, tip, min_confirmations))
            .cloned()
            .collect();
        // Smallest first: merging the dustiest seals is what actually shrinks the withdrawal
        // input count; larger seals are also fine but no more useful as consolidation inputs.
        minted.sort_by(|a, b| {
            a.amount
                .cmp(&b.amount)
                .then_with(|| a.outpoint.cmp(&b.outpoint))
        });
        minted.truncate(max_inputs as usize);
        let threshold = std::cmp::max(min_seals, 2) as usize;
        if minted.len() < threshold {
            return Ok(None);
        }
        let input_seals: Vec<String> = minted.iter().map(|s| s.outpoint.clone()).collect();
        self.build_consolidation_from_seals(symbol, &input_seals, fee_rate, fee_candidates)
            .map(Some)
    }

    /// Build a consolidation from an explicit seal set (used by the threshold path and by tests).
    ///
    /// Every named outpoint must be a `Minted` seal of `symbol` in this sidecar's ledger: the
    /// caller cannot make a consolidation spend arbitrary UTXOs, a user's BTC deposit script, or
    /// the main pool as an RGB input. The output seal is always paid to the shared seal script;
    /// the whole input amount moves there (no RGB change).
    pub fn build_consolidation_from_seals(
        &mut self,
        symbol: &str,
        input_seals: &[String],
        fee_rate: u64,
        fee_candidates: &[FeeInputCandidate],
    ) -> Result<ConsolidationBuild> {
        if input_seals.len() < 2 {
            return Err(NotEnoughSeals(format!(
                "a consolidation needs at least two seals, got {}",
                input_seals.len()
            ))
            .into());
        }
        let asset_id = self
            .ledger
            .asset(symbol)
            .map(|a| a.asset_id.clone())
            .ok_or_else(|| PermanentError(format!("asset {symbol} not issued")))?;
        let mut outpoints: Vec<OutPoint> = Vec::with_capacity(input_seals.len());
        let mut total_amount: i64 = 0;
        for s in input_seals {
            let outpoint = OutPoint::from_str(s).map_err(|e| anyhow!("invalid seal {s:?}: {e}"))?;
            if outpoints.contains(&outpoint) {
                continue;
            }
            let seal = self.ledger.seal(s).ok_or_else(|| {
                NotEnoughSeals(format!("{s} is not a tracked RGB seal of {symbol}"))
            })?;
            if seal.asset_symbol != symbol {
                return Err(NotEnoughSeals(format!(
                    "{s} carries {}, not {symbol}",
                    seal.asset_symbol
                ))
                .into());
            }
            if seal.status != SealStatus::Minted {
                return Err(NotEnoughSeals(format!(
                    "{s} is {} and cannot be consolidated",
                    seal.status.as_str()
                ))
                .into());
            }
            if self.seal_in_flight(s) {
                return Err(NotEnoughSeals(format!(
                    "{s} is already reserved by an in-flight build"
                ))
                .into());
            }
            total_amount = total_amount
                .checked_add(seal.amount)
                .ok_or_else(|| NotEnoughSeals(format!("consolidation amount overflow at {s}")))?;
            outpoints.push(outpoint);
        }
        if outpoints.len() < 2 {
            return Err(
                NotEnoughSeals("a consolidation needs at least two distinct seals".into()).into(),
            );
        }

        // Everything the input seals carry moves to the shared seal script: no recipient invoice,
        // no RGB change. BTC change (fee-input excess) returns to the main pool as usual.
        let shared_seal_script = self.shared_seal_script.clone();
        let change_script = self.tss_script.clone();
        let outcome = self.build_transfer_to_script(
            symbol,
            &outpoints,
            &shared_seal_script,
            None,
            &change_script,
            fee_rate,
            Self::CONSOLIDATION_DUST_SAT,
            Some(fee_candidates),
            None,
        )?;
        if outcome.change_amount != 0 {
            return Err(anyhow!(
                "consolidation built an unexpected RGB change of {}",
                outcome.change_amount
            ));
        }
        let total_output: u64 = outcome
            .psbt
            .unsigned_tx
            .output
            .iter()
            .map(|o| o.value.to_sat())
            .sum();
        let total_btc: u64 = outcome.input_btc_values.iter().sum();
        let fee = total_btc.saturating_sub(total_output);
        let input_outpoints = outpoints.clone();
        let all_input_outpoints: Vec<OutPoint> = outcome
            .psbt
            .unsigned_tx
            .input
            .iter()
            .map(|i| i.previous_output)
            .collect();
        let input_seals: Vec<String> = outpoints.iter().map(|o| o.to_string()).collect();
        let used_fee_inputs = outcome.used_fee_inputs.clone();
        let input_amounts = outcome.input_amounts.clone();
        let consignment = outcome.consignment.clone();
        let txid = outcome.txid;
        let all_input_prevouts = psbt_input_prevouts(&outcome.psbt)?;
        let txid_str = txid.to_string();
        self.ledger
            .check_seal_reservation_conflicts(&txid_str, &input_seals)?;
        self.ledger.reserve_seals(&txid_str, &input_seals)?;
        let rec = PendingConsolidationRec {
            txid: txid_str.clone(),
            asset_id: asset_id.clone(),
            asset_symbol: symbol.to_string(),
            input_outpoints: input_outpoints.iter().map(|o| o.to_string()).collect(),
            all_input_outpoints: all_input_outpoints.iter().map(|o| o.to_string()).collect(),
            all_input_prevouts: all_input_prevouts
                .iter()
                .map(|p| PrevoutRec {
                    value_sat: p.value.to_sat(),
                    script_hex: hex_encode(p.script_pubkey.as_bytes()),
                })
                .collect(),
            total_amount,
            fascia_hex: hex_encode(&fascia_to_bytes(&outcome.fascia)?),
        };
        self.ledger
            .pending_consolidations
            .insert(txid_str.clone(), rec);
        self.pending_consolidations.insert(
            txid_str.clone(),
            PendingConsolidation {
                asset_id,
                asset_symbol: symbol.to_string(),
                input_outpoints,
                all_input_outpoints,
                all_input_prevouts,
                total_amount,
                fascia: outcome.fascia.clone(),
            },
        );
        if let Err(e) = self.save() {
            self.pending_consolidations.remove(&txid_str);
            self.ledger.pending_consolidations.remove(&txid_str);
            self.ledger.release_seal_reservations(&txid_str);
            return Err(e);
        }
        Ok(ConsolidationBuild {
            psbt: outcome.psbt,
            txid,
            input_seals,
            input_amounts,
            total_amount,
            used_fee_inputs,
            consignment,
            shared_seal_script: shared_seal_script.to_bytes(),
            fee,
        })
    }

    /// Abandon a pending (never finalized) consolidation: release its persisted seal
    /// reservations and drop the pending build. Idempotent; returns whether anything was released.
    pub fn abandon_consolidation(&mut self, txid: &str) -> Result<bool> {
        let had_mem = self.pending_consolidations.contains_key(txid);
        let had_ledger_pending = self.ledger.pending_consolidations.contains_key(txid);
        let had_reservation = self
            .ledger
            .pending_seal_reservations
            .values()
            .any(|holder| holder == txid);
        if !had_mem && !had_ledger_pending && !had_reservation {
            return Ok(false);
        }
        let prev_reservations = self.ledger.pending_seal_reservations.clone();
        let prev_pending = self.ledger.pending_consolidations.remove(txid);
        self.ledger.release_seal_reservations(txid);
        if let Err(e) = self.save() {
            self.ledger.pending_seal_reservations = prev_reservations;
            if let Some(p) = prev_pending {
                self.ledger
                    .pending_consolidations
                    .insert(txid.to_string(), p);
            }
            return Err(e);
        }
        self.pending_consolidations.remove(txid);
        Ok(true)
    }

    /// Complete a consolidation: verify the signed PSBT spends exactly the built seal set and pays
    /// one output to the shared seal script (the rest may only be the main pool / OP_RETURN),
    /// merge the transition into the Stock, mark the input seals consumed, and register the
    /// consolidated seal as `PendingMint`.
    ///
    /// Returns `(txid, consolidated_outpoint, raw tx)`.
    pub fn finalize_consolidation(
        &mut self,
        signed_psbt: &Psbt,
    ) -> Result<(Txid, String, Transaction)> {
        let tx = signed_psbt.clone().extract_tx()?;
        let txid = tx.compute_txid();
        verify_signed_psbt(signed_psbt, &tx, "finalize_consolidation")?;
        let pending = self
            .pending_consolidations
            .get(&txid.to_string())
            .cloned()
            .ok_or_else(|| anyhow!("no pending consolidation for txid {txid}"))?;
        verify_psbt_prevouts(
            signed_psbt,
            &pending.all_input_outpoints,
            &pending.all_input_prevouts,
            "finalize_consolidation",
        )?;

        // The signed PSBT must spend exactly the seal set the build spent (plus the fee inputs it
        // selected). A PSBT with different/extra inputs is a different transaction, never a
        // signature for this consolidation.
        let psbt_inputs: Vec<OutPoint> = signed_psbt
            .unsigned_tx
            .input
            .iter()
            .map(|i| i.previous_output)
            .collect();
        if psbt_inputs != pending.all_input_outpoints {
            return Err(anyhow!(
                "consolidation inputs differ from the built transaction: refusing to finalize"
            ));
        }

        // Output invariants: exactly one shared-seal output, everything else OP_RETURN or main
        // pool. This is what keeps a consolidation from paying any user/foreign script.
        let mut seal_output: Option<(usize, u64)> = None;
        for (i, out) in tx.output.iter().enumerate() {
            if out.script_pubkey.is_op_return() {
                continue;
            }
            if out.script_pubkey == self.shared_seal_script {
                if seal_output.is_some() {
                    return Err(anyhow!(
                        "consolidation has more than one shared-seal output"
                    ));
                }
                seal_output = Some((i, out.value.to_sat()));
                continue;
            }
            if out.script_pubkey == self.tss_script {
                continue;
            }
            return Err(anyhow!(
                "consolidation output {i} pays {} which is neither the shared seal script nor \
                 the main pool",
                hex_encode(out.script_pubkey.as_bytes())
            ));
        }
        let (seal_vout, seal_btc) =
            seal_output.ok_or_else(|| anyhow!("consolidation has no shared-seal output"))?;

        // Merge the transition before mutating the ledger, exactly like withdrawals. The Stock
        // commits its own SQL transaction, so snapshot both stores before the merge: if the
        // ledger write below fails, the Stock is restored from this snapshot and the ledger from
        // the clone, leaving the consolidation retryable rather than half-applied.
        let prev_ledger = self.ledger.clone();
        let stock_snapshot = self.snapshot_stock()?;
        let resolver = BtcdResolver {
            rpc: self.rpc.clone(),
            chain_net: self.chain_net,
            local_anchors: self.local_anchors.clone(),
        };
        self.stock_mut()?
            .consume_fascia(pending.fascia.clone(), resolver)
            .map_err(|e| anyhow!("consume_fascia (consolidation): {e:?}"))?;

        for o in &pending.input_outpoints {
            if let Some(s) = self.ledger.seals.get_mut(&o.to_string()) {
                s.status = SealStatus::Consumed;
            }
        }
        let outpoint = format!("{txid}:{seal_vout}");
        self.ledger.upsert_seal(SealTxOut {
            outpoint: outpoint.clone(),
            asset_id: pending.asset_id,
            asset_symbol: pending.asset_symbol,
            amount: pending.total_amount,
            btc_value: seal_btc as i64,
            maturity_height: 0,
            status: SealStatus::PendingMint,
            secret_seal_hex: None,
            min_confirmations: 0,
        });
        let txid_str = txid.to_string();
        self.ledger.pending_consolidations.remove(&txid_str);
        self.ledger.release_seal_reservations(&txid_str);
        if let Err(e) = self.save() {
            self.ledger = prev_ledger;
            return match self.rollback_stock(stock_snapshot) {
                Ok(()) => Err(e),
                Err(rb) => Err(anyhow!(
                    "{e:#} (rolling back the RGB stock after the failed ledger save also failed: {rb:#})"
                )),
            };
        }
        self.local_anchors.lock().unwrap().remove(&txid);
        self.pending_consolidations.remove(&txid_str);
        Ok((txid, outpoint, tx))
    }

    // ===================================================================
    // Helpers
    // ===================================================================

    /// The witness transaction behind `wtxid`: this engine's own un-broadcast anchor first (see
    /// `local_anchors`), then the node.
    ///
    /// Withdrawals are validated *before* their anchor tx is broadcast, so btcd cannot resolve it
    /// yet — only the tx this engine just built can. The cache is local construction, never an
    /// external claim: it is filled by `build_transfer` (the anchor whose txid the caller holds as
    /// the PSBT's own txid), so resolving through it cannot vouch for anything the engine did not
    /// build itself.
    /// Whether `outpoint` is reserved by an in-flight withdrawal (persisted) or consolidation
    /// (in-memory).
    fn seal_in_flight(&self, outpoint: &str) -> bool {
        self.ledger.is_seal_reserved(outpoint)
            || self
                .pending_consolidations
                .values()
                .any(|p| p.input_outpoints.iter().any(|o| o.to_string() == outpoint))
    }

    fn witness_tx(&self, wtxid: &Txid) -> Option<Transaction> {
        if let Ok(guard) = self.local_anchors.lock() {
            if let Some(tx) = guard.get(wtxid) {
                return Some(tx.clone());
            }
        }
        self.rpc.get_transaction(wtxid).ok().flatten()
    }
}

/// The script/witness view the structural consignment inspection needs.
///
/// The full engine knows the bridge's watch set (which scripts are registered per-user RGB seal
/// scripts) and can therefore decide which opened output is the bridge's recipient. A
/// validator-only engine has no watch set, so it may accept any opened output script and leaves
/// the ownership binding to the signing node (which re-derives the expected seal script from the
/// deposit address and compares it against the reported one).
pub(crate) trait SealScriptView {
    fn is_registered_rgb_seal(&self, script: &ScriptBuf) -> bool;
    fn tss_script(&self) -> &ScriptBuf;
    /// `true` = an opened output script need not be one this sidecar knows. Only the validator
    /// profile answers `true`; the full engine keeps the original "ours only" selection.
    fn accepts_unknown_recipient_scripts(&self) -> bool;
    fn witness_tx(&self, wtxid: &Txid) -> Option<Transaction>;
}

impl SealScriptView for RgbEngine {
    fn is_registered_rgb_seal(&self, script: &ScriptBuf) -> bool {
        self.wallet.is_rgb_seal_script(script)
    }
    fn tss_script(&self) -> &ScriptBuf {
        &self.tss_script
    }
    fn accepts_unknown_recipient_scripts(&self) -> bool {
        false
    }
    fn witness_tx(&self, wtxid: &Txid) -> Option<Transaction> {
        RgbEngine::witness_tx(self, wtxid)
    }
}

/// The trusted schema rules for a schema this deployment supports.
///
/// The rules come from the store, which only holds definitions installed at startup
/// ([`install_builtin_schemas`]) — so a consignment naming a schema outside that set is rejected
/// instead of being validated against rules it supplied itself.
pub(crate) fn schema_rules_for(stock: &SqliteStock, schema_id: SchemaId) -> Result<SchemaRules> {
    stock.schema_rules(schema_id).map_err(|e| {
        anyhow!(
            "schema {schema_id} is not one this sidecar supports (its definition is not \
             imported): {e:?}"
        )
    })
}

/// The RGB validation context for a chain network.
pub(crate) fn validation_config(chain_net: ChainNet) -> ValidationConfig {
    ValidationConfig {
        chain_net,
        ..Default::default()
    }
}

/// Validate a consignment (genesis or transfer) against this sidecar's trusted schema rules and
/// external claim resolver. Shared by the full and validator profiles so both take exactly the
/// same validation path.
///
/// Typed wrappers let callers separate a consignment the sidecar can never accept from failures
/// of the local infrastructure (btcd, the claim RPC). The witness/claim resolvers talk to external
/// services, so their errors stay plain (the gRPC layer maps those to `INTERNAL` and the bridge
/// retries); the schema and deterministic checks are decided from bytes alone and are therefore
/// explicit verdicts.
pub(crate) fn validate_consignment_with<const TRANSFER: bool>(
    stock: &SqliteStock,
    chain_net: ChainNet,
    consignment: Consignment<TRANSFER>,
    witness_resolver: &impl ResolveWitness,
    claim_resolver: Option<&(dyn ResolveClaim + Send + Sync)>,
) -> Result<ValidConsignment<TRANSFER>> {
    let rules = schema_rules_for(stock, consignment.schema_id())
        .map_err(|e| NotForReceive(format!("this sidecar cannot validate the schema: {e}")))?;
    let config = validation_config(chain_net);
    let mut pending = consignment
        .validate_deterministic(&rules, &config)
        .map_err(|e| ConsignmentRejected(format!("consignment invalid: {e}")))?;
    pending
        .pending()
        .resolve_all(witness_resolver)
        .map_err(|e| anyhow!("consignment witness resolution: {e}"))?;

    let unresolved = pending.pending().unresolved_claims().count();
    if unresolved > 0 {
        let location = BridgedFungibleAsset::bridge_location(&pending.consignment().genesis)
            .map_err(|e| {
                anyhow!(
                    "consignment requires {unresolved} external bridge claim(s), but its \
                     schema does not declare a BFA `bridgeLocation`: {e}"
                )
            })?;
        let resolver = claim_resolver.ok_or_else(|| {
            anyhow!(
                "consignment requires {unresolved} external bridge claim(s) (a BFA `mint`); \
                 no claim resolver is configured for this deployment, refusing to accept it \
                 unverified"
            )
        })?;
        pending
            .resolve_all_claims(location, &DynClaimResolver(resolver))
            .map_err(|e| anyhow!("consignment claim confirmation: {e}"))?;
    }
    Ok(pending.finalize())
}

/// Apply the consensus-validation outcome and the caller's expected delivery amount to a
/// structural inspection. Shared by the full engine and the validator profile so both report
/// identical `valid` / `error` semantics (an expected amount that no opened seal in the last
/// bundle matches always invalidates the consignment).
pub(crate) fn apply_consignment_validation(
    inspection: &mut ConsignmentInspection,
    validated: Result<(), anyhow::Error>,
    expected_amount: Option<i64>,
) {
    match validated {
        Ok(()) => {
            // An explicitly expected delivery amount must be matched by an opened seal; the
            // inspection no longer falls back to an arbitrary script match.
            if let Some(expected) = expected_amount {
                if inspection.recipient_seal.is_none() || inspection.recipient_amount != expected {
                    inspection.valid = false;
                    inspection.recipient_amount = 0;
                    inspection.recipient_seal = None;
                    inspection.recipient_seal_script = None;
                    inspection.error = Some(format!(
                        "no opened seal in the last bundle matches expected amount {expected}"
                    ));
                    return;
                }
            }
            inspection.valid = true;
        }
        Err(e) => {
            inspection.valid = false;
            inspection.error = Some(format!("{e}"));
            inspection.opened_seals.clear();
        }
    }
}

/// Extract the structural inspection of a consignment (no consensus check).
pub(crate) fn inspect_consignment<V: SealScriptView + ?Sized>(
    view: &V,
    stock: &SqliteStock,
    consignment: &Consignment<true>,
    expected_amount: Option<i64>,
    expected_seal_script: Option<&ScriptBuf>,
) -> ConsignmentInspection {
    let asset_id = consignment.contract_id().to_string();
    let schema_id = consignment.schema_id().to_string();
    let closed_seals = resolve_closed_seals(stock, consignment);
    let terminal_closed_seals = resolve_terminal_closed_seals(stock, consignment);
    let (opened, recipient, recipient_script, recipient_amount) =
        inspect_opened_seals(view, consignment, expected_amount, expected_seal_script);
    ConsignmentInspection {
        asset_id,
        schema_id,
        valid: false,
        error: None,
        closed_seals,
        terminal_closed_seals,
        opened_seals: opened,
        recipient_seal: recipient,
        recipient_seal_script: recipient_script,
        recipient_amount,
    }
}

/// Resolve the Bitcoin outpoints closed by a consignment's transition inputs, using the Stock's
/// assignment state (opout -> seal) when it has the contract, otherwise the consignment's own
/// bundled genesis/transitions (the validator profile never imports contract state).
fn opout_seal_map(
    stock: &SqliteStock,
    consignment: &Consignment<true>,
) -> HashMap<Opout, OutPoint> {
    let mut opout_to_seal = consignment_opout_seals(consignment);
    let contract_id = consignment.contract_id();
    if let Ok(state) = stock.contract_state(contract_id) {
        for a in state.fungible_all(None).filter_map(Result::ok) {
            opout_to_seal.insert(a.opout, a.seal.to_outpoint());
        }
        for a in state.data_all(None).filter_map(Result::ok) {
            opout_to_seal.insert(a.opout, a.seal.to_outpoint());
        }
        for a in state.rights_all(None).filter_map(Result::ok) {
            opout_to_seal.insert(a.opout, a.seal.to_outpoint());
        }
    }
    opout_to_seal
}

/// Build `opout -> seal outpoint` from the consignment alone: genesis allocations plus every
/// transition's opened allocations, resolving `WitnessTx` seals against the bundle's witness
/// transaction (the same anchor the Stock records when it accepts the bundle).
fn consignment_opout_seals(consignment: &Consignment<true>) -> HashMap<Opout, OutPoint> {
    let mut opout_to_seal = HashMap::new();
    let genesis_id = consignment.genesis.id();
    for (ty, assigns) in consignment.genesis.assignments.iter() {
        for idx in 0..assigns.len_u16() {
            if let Ok(Some(seal)) = assigns.revealed_seal_at(idx) {
                opout_to_seal.insert(Opout::new(genesis_id, *ty, idx), seal.to_outpoint());
            }
        }
    }
    for bundle in consignment.bundled_witnesses() {
        let witness_id = bundle.witness_id();
        for kt in bundle.bundle().known_transitions.iter() {
            for (ty, assigns) in kt.transition.assignments.iter() {
                for idx in 0..assigns.len_u16() {
                    if let Ok(Some(seal)) = assigns.revealed_seal_at(idx) {
                        let outpoint = seal.resolve(witness_id).to_outpoint();
                        opout_to_seal.insert(Opout::new(kt.opid, *ty, idx), outpoint);
                    }
                }
            }
        }
    }
    opout_to_seal
}

/// Resolve the Bitcoin outpoints closed by a consignment's transition inputs (history included).
pub(crate) fn resolve_closed_seals(
    stock: &SqliteStock,
    consignment: &Consignment<true>,
) -> Vec<String> {
    let opout_to_seal = opout_seal_map(stock, consignment);
    let mut out = Vec::new();
    for bundle in consignment.bundled_witnesses() {
        for kt in bundle.bundle().known_transitions.iter() {
            for opout in kt.transition.inputs().into_iter() {
                if let Some(o) = opout_to_seal.get(&opout) {
                    out.push(o.to_string());
                }
            }
        }
    }
    out
}

/// Resolve the Bitcoin outpoints closed by the terminal (last bundle's) transition(s) — the
/// seals this delivery actually spends, without historical closes from ancestor bundles.
fn resolve_terminal_closed_seals(
    stock: &SqliteStock,
    consignment: &Consignment<true>,
) -> Vec<String> {
    let Some(bundle) = consignment.bundles.last() else {
        return vec![];
    };
    let opout_to_seal = opout_seal_map(stock, consignment);
    let mut out = Vec::new();
    for kt in bundle.bundle().known_transitions.iter() {
        for opout in kt.transition.inputs().into_iter() {
            if let Some(o) = opout_to_seal.get(&opout) {
                out.push(o.to_string());
            }
        }
    }
    out
}

/// Inspect opened seals and identify the recipient: the opened seal of the transition this
/// consignment **delivers**.
///
/// The delivered transition can only be in the **last bundle**: validation consumes every
/// transition input from the state built by earlier bundles (so bundle order is topological), and
/// the consigning side sorts ancestors before the requested transition, which is the DAG's only
/// maximal element. Scanning all bundles would report a historical deposit (same contract, same
/// TSS script) as this delivery's amount.
///
/// When `expected_amount` is known, only an opened seal carrying exactly that amount is accepted
/// as the delivery (so history/change cannot answer for it); if none matches, no recipient is
/// reported and validation fails the expected-amount check.
///
/// Without `expected_amount`, only the last bundle is considered; a consignment that opens no seal
/// there is reported as having no recipient rather than silently falling back to a historical one.
fn inspect_opened_seals<V: SealScriptView + ?Sized>(
    view: &V,
    consignment: &Consignment<true>,
    expected_amount: Option<i64>,
    expected_seal_script: Option<&ScriptBuf>,
) -> (Vec<OpenedSealInfo>, Option<String>, Option<Vec<u8>>, i64) {
    let asset_id = consignment.contract_id().to_string();
    let mut opened = Vec::new();
    // Reporting covers the whole consignment (history included): the bridge cross-checks these
    // outpoints against its own anchor tx and the withdrawal coverage computation filters them
    // by txid, so dropping historical entries would hide spend evidence it relies on.
    let bundles = consignment.bundled_witnesses().collect::<Vec<_>>();
    for bundle in &bundles {
        let wtxid = bundle.witness_id();
        for kt in bundle.bundle().known_transitions.iter() {
            for assigns in kt.transition.assignments.values() {
                for a in assigns.as_fungible() {
                    if let Some((seal, state)) = a.as_revealed() {
                        let vout = seal.vout();
                        let amount: Amount = (*state).into();
                        opened.push(OpenedSealInfo {
                            outpoint: format!("{wtxid}:{vout}"),
                            amount: amount.value() as i64,
                            asset_id: asset_id.clone(),
                        });
                    }
                }
            }
        }
    }

    let mut recipient: Option<String> = None;
    let mut recipient_script: Option<Vec<u8>> = None;
    let mut recipient_amount = 0i64;
    if let Some(bundle) = bundles.last() {
        // When the caller specifies an expected amount, only an opened seal with exactly that
        // amount may answer for the delivery. Falling back to an arbitrary script match would
        // let historical/handover outputs (e.g. a change seal) masquerade as the delivery.
        let delivery = match expected_amount {
            Some(expected) => receipt_in_bundle(
                view,
                bundle,
                |amount| amount == expected,
                expected_seal_script,
            ),
            None => receipt_in_bundle(view, bundle, |_| true, expected_seal_script),
        };
        if let Some((outpoint, amount, script)) = delivery {
            recipient = Some(outpoint);
            recipient_amount = amount;
            recipient_script = Some(script.to_bytes());
        }
    }
    (opened, recipient, recipient_script, recipient_amount)
}

/// The first opened assignment in `bundle` whose fungible amount satisfies `accept`, as
/// `(outpoint, amount, script_pubkey)`.
///
/// When `expected_seal_script` is given (the receive's own invoice script, or a withdrawal's
/// recipient invoice script) only that script matches. Otherwise an implementation that knows its
/// own scripts (`SealScriptView::accepts_unknown_recipient_scripts() == false`) requires a
/// registered RGB seal script (preferred) or the legacy shared TSS script; the validator profile
/// accepts any script, and the signing node binds the reported script to its own derivation.
///
/// The witness transaction is the one embedded in the consignment's witness bundle — the same
/// source `OffchainResolver` serves to consensus validation. An unbroadcast anchor (withdrawal /
/// consolidation) is neither on the node nor in another node's local anchor cache, so resolving
/// from the chain-only view would hide the recipient seal on validator profiles and non-builder
/// full engines. Fall back to the view only for a placeholder bundle without a transaction.
fn receipt_in_bundle<V: SealScriptView + ?Sized>(
    view: &V,
    bundle: &WitnessBundle,
    accept: impl Fn(i64) -> bool,
    expected_seal_script: Option<&ScriptBuf>,
) -> Option<(String, i64, ScriptBuf)> {
    let wtxid = bundle.witness_id();
    let tx = if bundle.tx.input.is_empty() && bundle.tx.output.is_empty() {
        view.witness_tx(&wtxid)?
    } else {
        bundle.tx.clone()
    };
    let mut best: Option<(String, i64, ScriptBuf, bool)> = None;
    for kt in bundle.bundle().known_transitions.iter() {
        for assigns in kt.transition.assignments.values() {
            for a in assigns.as_fungible() {
                let Some((seal, state)) = a.as_revealed() else {
                    continue;
                };
                let amount: Amount = (*state).into();
                let amount = amount.value() as i64;
                if !accept(amount) {
                    continue;
                }
                let vout = seal.vout();
                let Some(output) = tx.output.get(vout.to_u32() as usize) else {
                    continue;
                };
                let script = output.script_pubkey.clone();
                let is_rgb_seal = view.is_registered_rgb_seal(&script);
                let is_tss = &script == view.tss_script();
                match expected_seal_script {
                    Some(expected) if &script != expected => continue,
                    Some(_) => {}
                    None if !view.accepts_unknown_recipient_scripts()
                        && !is_rgb_seal
                        && !is_tss =>
                    {
                        continue
                    }
                    None => {}
                }
                // Prefer a registered RGB seal over the shared TSS script unless the caller
                // named an exact expected script.
                let replace = match &best {
                    None => true,
                    Some((_, _, _, best_is_rgb)) => is_rgb_seal && !best_is_rgb,
                };
                if replace {
                    best = Some((format!("{wtxid}:{vout}"), amount, script, is_rgb_seal));
                }
            }
        }
    }
    best.map(|(outpoint, amount, script, _)| (outpoint, amount, script))
}

/// A receive's seal script must be a native v0 P2WSH program:
/// `OP_0 0x20 <32-byte sha256(witnessScript)>` (34 bytes). Anything else would build an invoice
/// the bridge cannot bind to `DeriveRgbSealPkScript`.
fn validate_p2wsh_seal_script(script: &ScriptBuf) -> Result<()> {
    let bytes = script.as_bytes();
    if bytes.len() != 34 || bytes[0] != 0x00 || bytes[1] != 0x20 {
        return Err(anyhow!(
            "seal script must be a 34-byte v0 P2WSH program (OP_0 <32-byte sha256>), got {} bytes",
            bytes.len()
        ));
    }
    Ok(())
}

fn precision_of(p: u8) -> Result<Precision> {
    match p {
        0 => Ok(Precision::Indivisible),
        2 => Ok(Precision::Centi),
        8 => Ok(Precision::CentiMicro),
        _ => Err(anyhow!("unsupported precision {p} (supported: 0, 2, 8)")),
    }
}

/// Map a decimal count to [`Precision`] for a BFA contract.
///
/// BFA declares `precision` as its own global, and an issuer may choose any value RGB supports
/// (Tether's USDT is 6). Unlike [`precision_of`], which is the IFA issuance path and deliberately
/// keeps its existing 0/2/8 restriction, this accepts the whole `Precision` range.
fn precision_of_bfa(p: u8) -> Result<Precision> {
    Precision::try_from(p).map_err(|_| anyhow!("unsupported BFA precision {p} (must be 0..=18)"))
}

/// The EIP-155 chain id a BFA `bridgeLocation` commits to.
fn bridge_chain_id(location: &BridgeLocation) -> u64 {
    match location {
        BridgeLocation::Evm(contract) => contract.chain_id,
    }
}

/// A claim resolver that confirms exactly one known claim and nothing else.
///
/// Used by [`RgbEngine::mint_bfa`] to validate the mint it just built: the expected
/// [`Claim::Lock`] is derived from the transition itself (opid, carrier txid, amount,
/// `beforeBlock`), so confirming it proves that validation read every field rather than waving the
/// mint through.
/// Adapter that lets a `&dyn ResolveClaim` be passed where `Sized` is required.
struct DynClaimResolver<'a>(&'a (dyn ResolveClaim + Send + Sync));

impl ResolveClaim for DynClaimResolver<'_> {
    fn evm_chain_id(&self) -> Result<u64, ClaimResolverError> {
        self.0.evm_chain_id()
    }

    fn is_confirmed(
        &self,
        location: &BridgeLocation,
        claim: &Claim,
    ) -> Result<bool, ClaimResolverError> {
        self.0.is_confirmed(location, claim)
    }
}

struct ExactClaimResolver {
    chain_id: u64,
    expected: Claim,
}

impl ResolveClaim for ExactClaimResolver {
    fn evm_chain_id(&self) -> Result<u64, ClaimResolverError> {
        Ok(self.chain_id)
    }

    fn is_confirmed(
        &self,
        _location: &BridgeLocation,
        claim: &Claim,
    ) -> Result<bool, ClaimResolverError> {
        Ok(claim == &self.expected)
    }
}

/// What a contract says about itself, read off its own genesis state (see [`describe_contract`]).
pub(crate) struct ContractSelfDescription {
    /// The schema's own name, e.g. `InflatableFungibleAsset`.
    pub(crate) schema: String,
    /// The schema id (`rgb:sch:...`). The RGB20 deposit path requires it on chain.
    pub(crate) schema_id: String,
    /// The contract's own precision, or `None` when it does not declare one.
    ///
    /// **`None` is not `0`.** `0` is a real precision (an indivisible asset); `None` means the
    /// contract's schema declares no precision of its own, so the contract has said nothing about
    /// how its amounts are scaled. Collapsing the two (as this code used to, via `unwrap_or(0)`) makes
    /// "we don't know" indistinguishable from "the issuer told us it is indivisible" — and the
    /// bridge then scales a user's decimal input by a number nobody ever stated.
    pub(crate) precision: Option<u8>,
    pub(crate) issued_supply: i64,
}

/// Read a contract's self-description from its genesis state.
///
/// Deliberately *not* taken from the caller: whoever adopts a contract should not be able to
/// misdescribe it, and the same code path has to serve a contract we issued ourselves and one
/// somebody else did. Best effort by design — a schema without a precision of its own is
/// still adoptable, because refusing a contract over a missing descriptive field would be worse
/// than accepting it. But "accepted" is not "silent": the missing precision comes back as `None`,
/// [`RgbEngine::adopt_contract`] warns about it, and it is reported over the wire as
/// [`crate::service::PRECISION_UNKNOWN`] so the bridge can refuse to serve the asset rather than
/// guess its scale (see `CONFIG.md` §4.4.3).
pub(crate) fn describe_contract<S: ContractStateRead>(
    data: &ContractData<S>,
) -> ContractSelfDescription {
    // Dispatch on the schema id, never on the presence of a field name. The two schemas say the
    // same thing in different places, and reading a field that merely *looks* right would let an
    // outside schema be described by whichever name we happened to try.
    let schema_id = data.schema().schema_id();
    let precision = if schema_id == IFA_SCHEMA_ID {
        // InflatableFungibleAsset keeps ticker/name/precision together in the standard `spec`
        // global (`RGBContract.AssetSpec`); this is the behaviour adoption has always had.
        global_by_name(data, "spec").map(|v| {
            AssetSpec::from_strict_val_unchecked(&v)
                .precision
                .decimals()
        })
    } else if schema_id == BFA_SCHEMA_ID {
        // BridgedFungibleAsset has no `spec`: `ticker`, `name` and `precision` are top-level
        // globals of their own, so its precision is read from `precision` directly.
        global_by_name(data, "precision")
            .map(|v| Precision::from_strict_val_unchecked(&v).decimals())
    } else {
        // Unknown schema, unknown precision. A contract cannot reach here today (validation only
        // accepts schemas installed at startup — see `schema_rules_for`), and a future schema has
        // to opt in above rather than be described by a guessed field name.
        None
    };
    // The genesis fungible allocation *is* the issued supply for an IFA contract (issue builds
    // exactly one assignment of `issuedSupply`), and it needs no schema-specific field name.
    //
    // For a BFA contract this sum is 0 by construction, and that is the correct answer: BFA
    // genesis grants only a `mintRight`, never an `assetOwner` allocation — tokens exist only
    // after a `mint` transition. The bridge tracks the circulating supply from its own ledger
    // (mint/burn), so the "issued at genesis" reading here is intentionally 0 rather than a
    // claim to know how much will be minted later.
    let issued_supply = data
        .state
        .fungible_all(None)
        .filter_map(Result::ok)
        .map(|a| Amount::from(a.state).value() as i64)
        .sum();
    ContractSelfDescription {
        schema: data.schema().name.to_string(),
        schema_id: schema_id.to_string(),
        precision,
        issued_supply,
    }
}

/// A global-state value by its field name, or `None` when the contract's schema does not declare
/// that field. `ContractData::global` panics on an unknown name, and an outside issuer's schema
/// is not ours to trust, so the name is checked against the schema first.
fn global_by_name<S: ContractStateRead>(
    data: &ContractData<S>,
    name: &'static str,
) -> Option<StrictVal> {
    let declared = data
        .schema()
        .global_types
        .iter()
        .any(|(_, details)| details.name.as_str() == name);
    if !declared {
        return None;
    }
    data.global(name).next()
}

fn rand_hex(n: usize) -> String {
    use rand::RngCore;
    let mut buf = vec![0u8; n];
    rand::rng().fill_bytes(&mut buf);
    bitcoin::hex::DisplayHex::to_hex_string(&buf, bitcoin::hex::Case::Lower)
}

/// 逐输入写 PSBT 的 prevout 与 **scriptCode 载体**（BIP143 是逐输入定义的：一笔交易可以同时
/// 花主池 P2WPKH 与用户 P2WSH 的 UTXO，每个输入有自己的 scriptCode 与自己的一条签名轮次）。
///
///   - `witness_utxo.script_pubkey` 必须是**该输入自己的脚本**，不能再统一填主池脚本
///     （统一填的后果：签名者按主池脚本算 sighash，签出来的签名对这笔 UTXO 无效）；
///   - 原生 P2WSH 输入必须带 `PSBT_IN_WITNESS_SCRIPT` = 该输入的 witnessScript，Go 侧 TSS
///     签名器拿它当 BIP143 scriptCode。**不是** output program：34 字节的
///     `OP_0 <sha256(witnessScript)>` 会算出另一个 sighash（见 C1 的可复现证明
///     `rgbx/types/p2wsh_deposit_spend_test.go`）；
///   - P2WPKH 输入**不得**带 witness_script：上游 finalizer 对"带 witness_script 的 P2WPKH"
///     判为不可 finalize（`isFinalizableWitnessInput`），主池输入会因此签不出来。
///
/// 脚本来源是钱包的 watch 集（主池 ∪ 已登记的用户充值脚本）：用户 P2WSH 的 witnessScript 链上
/// 不可见，只能由 `(userID, tssPub)` 重派生后登记到钱包里。**解析不出 witnessScript 的非主池
/// 输入一律失败** —— 猜一个脚本去签等于让 TSS 对不属于这笔 UTXO 的脚本出签名。
///
/// **钱包里查不到该 outpoint 也一律失败（C4 收紧，fail-closed）**：改动前的退化路径是"退回
/// (主池脚本, 调用方给的 fallback 面额)"，而 BIP143 的 sighash **把 prevout 面额算进被签的消息**
/// —— 面额猜错（或调用方根本给不出来、按 0 填）签出来的签名对这笔 UTXO 无效，交易广播后被全网
/// 拒收。失败形态还是最坏的一种：交易看起来构造成功、PSBT 也能过签名流程，直到广播才发现。
/// 查不到就是查不到（btcd 索引滞后、UTXO 已花、脚本不属于本钱包），报错让调用方重试。
fn fill_psbt_inputs(
    psbt: &mut Psbt,
    inputs: &[OutPoint],
    wallet_utxos: &[WalletUtxo],
    tss_script: &ScriptBuf,
    witness_script_for: &dyn Fn(&ScriptBuf) -> Option<ScriptBuf>,
) -> Result<()> {
    // 先把每个输入解析完再写 PSBT：中途失败不留半份填好的 PSBT（调用方拿到错误就该整体放弃）。
    let mut resolved: Vec<(ScriptBuf, u64, Option<ScriptBuf>)> = Vec::with_capacity(inputs.len());
    for outpoint in inputs {
        let utxo = wallet_utxos.iter().find(|u| u.outpoint == *outpoint).ok_or_else(|| {
            anyhow!(
                "input {outpoint} is not in the wallet's watch set (unknown utxo, or btcd has not \
                 seen it yet): its script and value are unknown, and BIP143 commits to the value, so \
                 guessing either would produce an input that cannot be signed"
            )
        })?;
        let script = utxo.script_pubkey.clone();
        let witness_script = if script != *tss_script {
            Some(witness_script_for(&script).ok_or_else(|| {
                anyhow!(
                    "input {outpoint} pays script {} which is neither the main pool script nor a \
                     registered user deposit script: its witnessScript (the BIP143 scriptCode) is \
                     unknown, refusing to build an input that cannot be signed",
                    hex_encode(script.as_bytes())
                )
            })?)
        } else {
            None
        };
        resolved.push((script, utxo.value, witness_script));
    }
    for (i, (script, value, witness_script)) in resolved.into_iter().enumerate() {
        // 原生 P2WSH 输入带自己的 witnessScript（BIP143 scriptCode）；主池 P2WPKH 输入不带
        // （带上会被上游 finalizer 判为不可 finalize，主池输入会因此签不出来）。
        psbt.inputs[i].witness_script = witness_script;
        psbt.inputs[i].witness_utxo = Some(TxOut {
            value: bitcoin::Amount::from_sat(value),
            script_pubkey: script,
        });
    }
    Ok(())
}

pub(crate) fn hex_encode(bytes: &[u8]) -> String {
    bitcoin::hex::DisplayHex::to_hex_string(bytes, bitcoin::hex::Case::Lower)
}

#[cfg(test)]
mod sweep_tests {
    use super::*;
    use crate::wallet::deposit_witness_script;
    use bitcoin::CompressedPublicKey;

    /// 冻结向量里的那把群公钥（`types/testdata/p2wsh_deposit_vectors.json`）。
    const VECTOR_TSS_PUB: &str =
        "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798";

    /// 不联网的引擎（btcd RPC 指向一个必然连不上的地址；`list_unspent*` 失败即返回空集）。
    fn test_engine() -> RgbEngine {
        let dir = std::env::temp_dir().join(format!(
            "rgb-sidecar-sweep-test-{}-{:?}",
            std::process::id(),
            std::thread::current().id()
        ));
        let _ = std::fs::remove_dir_all(&dir);
        RgbEngine::open(Config {
            data_dir: dir.clone(),
            btc_rpc_host: "127.0.0.1:1".into(),
            btc_rpc_user: String::new(),
            btc_rpc_pass: String::new(),
            btc_rpc_cert: None,
            network: Network::Regtest,
            tss_pubkey_hex: VECTOR_TSS_PUB.into(),
            tss_generations: Vec::new(),
            current_generation: 0,
            grpc_listen: "0.0.0.0:0".into(),
            contracts: Vec::new(),
        })
        .unwrap()
    }

    /// 登记一个用户并返回 (userID, 该用户的 P2WSH program)。
    fn register(engine: &mut RgbEngine, user_id: &str) -> (String, ScriptBuf) {
        let pubkey = CompressedPublicKey::from_str(VECTOR_TSS_PUB).unwrap();
        let ws = deposit_witness_script(user_id, &pubkey).unwrap();
        let pk = ScriptBuf::new_p2wsh(&ws.wscript_hash());
        let (accepted, all) = engine
            .register_deposit_scripts(&[DepositScriptRequest {
                user_id: user_id.to_string(),
                kind: crate::wallet::DEPOSIT_SCRIPT_KIND_BTC,
                pk_script: pk.as_bytes().to_vec(),
                witness_script: ws.as_bytes().to_vec(),
            }])
            .unwrap();
        assert_eq!(accepted, 1);
        assert_eq!(all.len(), engine.deposit_scripts().len());
        (user_id.to_string(), pk)
    }

    fn utxo(n: u32, value: u64, script: ScriptBuf) -> WalletUtxo {
        use bitcoin::hashes::Hash;
        WalletUtxo {
            outpoint: OutPoint {
                txid: Txid::from_byte_array([n as u8; 32]),
                vout: n,
            },
            value,
            script_pubkey: script,
            height: Some(10),
        }
    }

    /// 一个 userID 必须能被桥、执行器、侧车三方派生到同一个 program；两个不同用户 ⇒ 两个不同的
    /// 脚本 ⇒ 一笔扫集里**多条不同 witnessScript 的输入**（C3 的能力，这里复用）。
    fn two_users(engine: &mut RgbEngine) -> (ScriptBuf, ScriptBuf) {
        let (_, a) = register(engine, "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u");
        let (_, b) = register(engine, "1KSBd17H7ZK8iT37aJztFB22XGwsPTdwE4");
        assert_ne!(a, b, "不同 userID 必须派生到不同脚本");
        (a, b)
    }

    #[test]
    fn sweep_spends_several_user_scripts_into_the_main_pool() {
        let mut engine = test_engine();
        let (a, b) = two_users(&mut engine);
        let tss = engine.tss_script().clone();
        let utxos = vec![utxo(0, 20_000, a.clone()), utxo(1, 30_000, b.clone())];

        let build = engine
            .build_sweep_from_utxos(utxos, 2, 2)
            .unwrap()
            .expect("应该可扫");
        assert_eq!(build.input_count, 2);
        assert_eq!(build.input_value, 50_000);
        // 只有一个输出，且**必须是主池脚本**（不变式：桥的自有付款不得落到用户 P2WSH）。
        let tx = &build.psbt.unsigned_tx;
        assert_eq!(tx.output.len(), 1);
        assert_eq!(tx.output[0].script_pubkey, tss);
        assert_ne!(tx.output[0].script_pubkey, a);
        assert_ne!(tx.output[0].script_pubkey, b);
        assert_eq!(tx.output[0].value.to_sat(), 50_000 - build.fee);

        // 每个输入带**自己的** witnessScript（BIP143 scriptCode 逐输入定义），且真的编进线格式。
        let back = Psbt::deserialize(&build.psbt.serialize()).unwrap();
        let ws_of =
            |engine: &RgbEngine, s: &ScriptBuf| engine.wallet.witness_script_for(s).unwrap();
        assert_eq!(back.inputs[0].witness_script, Some(ws_of(&engine, &a)));
        assert_eq!(back.inputs[1].witness_script, Some(ws_of(&engine, &b)));
        assert_ne!(back.inputs[0].witness_script, back.inputs[1].witness_script);
        assert_eq!(
            back.inputs[0].witness_utxo.as_ref().unwrap().script_pubkey,
            a
        );

        // 定稿：不变式复核通过，txid 与构建时一致。
        let (txid, _raw) = engine.finalize_sweep(&build.psbt).unwrap();
        assert_eq!(txid, build.txid);

        let _ = std::fs::remove_dir_all(&engine.cfg.data_dir);
    }

    /// 代次切换后旧代用户充值脚本上的余额仍然可扫：旧代脚本按旧公钥登记、新代脚本按当前公钥
    /// 登记，一笔扫集同时花掉两代输入，输出只认当前代主池脚本。
    #[test]
    fn sweep_spends_old_and_new_generation_scripts_into_the_current_pool() {
        const OLD_PUB: &str = "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798";
        const NEW_PUB: &str = "03d1ee32d73a68fe4cef8b5736a0ec96bd4cd3395b3dfee7d6423acc857b286ec2";
        let dir = std::env::temp_dir().join(format!(
            "rgb-sidecar-sweep-multigen-test-{}-{:?}",
            std::process::id(),
            std::thread::current().id()
        ));
        let _ = std::fs::remove_dir_all(&dir);
        let mut engine = RgbEngine::open(Config {
            data_dir: dir.clone(),
            btc_rpc_host: "127.0.0.1:1".into(),
            btc_rpc_user: String::new(),
            btc_rpc_pass: String::new(),
            btc_rpc_cert: None,
            network: Network::Regtest,
            tss_pubkey_hex: NEW_PUB.into(),
            tss_generations: vec![
                crate::config::TssGeneration {
                    generation: 0,
                    pubkey: OLD_PUB.into(),
                },
                crate::config::TssGeneration {
                    generation: 1,
                    pubkey: NEW_PUB.into(),
                },
            ],
            current_generation: 1,
            grpc_listen: "0.0.0.0:0".into(),
            contracts: Vec::new(),
        })
        .unwrap();
        let old_pub = CompressedPublicKey::from_str(OLD_PUB).unwrap();
        let new_pub = CompressedPublicKey::from_str(NEW_PUB).unwrap();
        let old_user = "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u";
        let new_user = "1KSBd17H7ZK8iT37aJztFB22XGwsPTdwE4";
        let old_ws = deposit_witness_script(old_user, &old_pub).unwrap();
        let old_pk = ScriptBuf::new_p2wsh(&old_ws.wscript_hash());
        let new_ws = deposit_witness_script(new_user, &new_pub).unwrap();
        let new_pk = ScriptBuf::new_p2wsh(&new_ws.wscript_hash());
        let (accepted, _) = engine
            .register_deposit_scripts(&[
                DepositScriptRequest {
                    user_id: old_user.to_string(),
                    kind: crate::wallet::DEPOSIT_SCRIPT_KIND_BTC,
                    pk_script: old_pk.as_bytes().to_vec(),
                    witness_script: old_ws.as_bytes().to_vec(),
                },
                DepositScriptRequest {
                    user_id: new_user.to_string(),
                    kind: crate::wallet::DEPOSIT_SCRIPT_KIND_BTC,
                    pk_script: new_pk.as_bytes().to_vec(),
                    witness_script: new_ws.as_bytes().to_vec(),
                },
            ])
            .unwrap();
        assert_eq!(
            accepted, 2,
            "old- and new-generation deposit scripts must both register"
        );

        let current_pool = engine.tss_script().clone();
        let old_pool = engine.wallet.script_for_generation(0).unwrap().clone();
        assert_ne!(current_pool, old_pool);
        let utxos = vec![
            utxo(0, 20_000, old_pk.clone()),
            utxo(1, 30_000, new_pk.clone()),
        ];
        let build = engine
            .build_sweep_from_utxos(utxos, 2, 2)
            .unwrap()
            .expect("old and new generation deposits must both be sweepable");
        assert_eq!(build.input_count, 2);
        let tx = &build.psbt.unsigned_tx;
        assert_eq!(tx.output.len(), 1);
        assert_eq!(
            tx.output[0].script_pubkey, current_pool,
            "sweep must pay into the current generation main pool"
        );
        // Each P2WSH input keeps its own generation's witnessScript (with embedded tssPub).
        let ws0 = build.psbt.inputs[0].witness_script.clone().unwrap();
        let ws1 = build.psbt.inputs[1].witness_script.clone().unwrap();
        assert_eq!(ws0, old_ws);
        assert_eq!(ws1, new_ws);
    }

    #[test]
    fn sweep_below_the_threshold_does_nothing() {
        let mut engine = test_engine();
        let (a, _b) = two_users(&mut engine);
        // 只有 1 笔、阈值 2 ⇒ 不构建（闲时攒够再扫），且**不是错误**。
        let one = engine
            .build_sweep_from_utxos(vec![utxo(0, 20_000, a)], 2, 2)
            .unwrap();
        assert!(one.is_none());
        let _ = std::fs::remove_dir_all(&engine.cfg.data_dir);
    }

    /// At fee_rate 2 the per-UTXO threshold is `100 * 2 + 294 = 494` sat: an input at or below it
    /// does not pay for its own marginal fee plus dust, so it must be left behind while the
    /// economical UTXOs are still swept.
    #[test]
    fn sweep_skips_uneconomical_utxos() {
        let mut engine = test_engine();
        let (a, b) = two_users(&mut engine);
        let uneconomical = utxo(0, 494, a);
        let uneconomical_outpoint = uneconomical.outpoint;
        let build = engine
            .build_sweep_from_utxos(vec![uneconomical, utxo(1, 20_000, b)], 2, 1)
            .unwrap()
            .expect("仍有可扫的 UTXO");

        assert_eq!(build.input_count, 1, "不经济的 UTXO 必须被跳过");
        assert_eq!(build.input_value, 20_000);
        assert!(
            !build
                .psbt
                .unsigned_tx
                .input
                .iter()
                .any(|i| i.previous_output == uneconomical_outpoint),
            "被过滤的 outpoint 不得进入交易"
        );
        let _ = std::fs::remove_dir_all(&engine.cfg.data_dir);
    }

    /// Filtering happens **before** the `min_utxos` gate: one economical UTXO is not enough to make
    /// a batch of two, so the round returns `None` (wait for the next tick) rather than sweeping the
    /// under-sized, uneconomical remainder.
    #[test]
    fn sweep_returns_none_when_filtering_drops_below_min_utxos() {
        let mut engine = test_engine();
        let (a, b) = two_users(&mut engine);
        let candidates = vec![
            utxo(0, 100, a.clone()), // below 494 at fee_rate 2
            utxo(1, 200, a),         // below 494 at fee_rate 2
            utxo(2, 20_000, b),      // economical, but only one
        ];
        let build = engine.build_sweep_from_utxos(candidates, 2, 2).unwrap();
        assert!(build.is_none(), "过滤后只剩 1 笔，不足 min_utxos=2");
        let _ = std::fs::remove_dir_all(&engine.cfg.data_dir);
    }

    /// The filter must not touch UTXOs that sit just above the threshold: filtering one loss-making
    /// input out is fine, dropping profitable ones would silently stop the sweep.
    #[test]
    fn sweep_keeps_economical_utxos() {
        let mut engine = test_engine();
        let (a, b) = two_users(&mut engine);
        // 495 and 20_000 are both > 494, so both must be swept.
        let build = engine
            .build_sweep_from_utxos(vec![utxo(0, 495, a), utxo(1, 20_000, b)], 2, 2)
            .unwrap()
            .expect("两笔都经济，应该可扫");
        assert_eq!(build.input_count, 2);
        assert_eq!(build.input_value, 20_495);
        let _ = std::fs::remove_dir_all(&engine.cfg.data_dir);
    }

    /// The threshold moves with the fee rate: the same 600 sat UTXO is economical at 1 sat/vB
    /// (threshold 394) and uneconomical at 4 sat/vB (threshold 694), which is how these UTXOs
    /// come back on their own once fees fall.
    #[test]
    fn sweep_threshold_tracks_the_fee_rate() {
        let mut engine = test_engine();
        let (a, b) = two_users(&mut engine);
        let candidates = || vec![utxo(0, 600, a.clone()), utxo(1, 100_000, b.clone())];

        let low = engine
            .build_sweep_from_utxos(candidates(), 1, 1)
            .unwrap()
            .expect("低费率下两笔都经济");
        assert_eq!(low.input_count, 2);
        assert_eq!(low.input_value, 100_600);

        let high = engine
            .build_sweep_from_utxos(candidates(), 4, 1)
            .unwrap()
            .expect("高费率下大额 UTXO 仍可扫");
        assert_eq!(high.input_count, 1, "600 sat 在 4 sat/vB 下被过滤");
        assert_eq!(high.input_value, 100_000);
        let _ = std::fs::remove_dir_all(&engine.cfg.data_dir);
    }

    /// The existing loud failure is preserved: filtering is per-input economics, not a promise that
    /// the survivors cover the whole transaction. A 400 sat UTXO passes the per-input threshold at
    /// 1 sat/vB (394) yet cannot pay the 142 vbyte fee plus dust, so this must still be an `Err`
    /// (the caller retries) rather than a silent `None`.
    #[test]
    fn sweep_still_fails_loudly_when_survivors_cannot_cover_the_fee() {
        let mut engine = test_engine();
        let (a, _b) = two_users(&mut engine);
        let err = engine
            .build_sweep_from_utxos(vec![utxo(0, 400, a)], 1, 1)
            .unwrap_err();
        assert!(
            format!("{err}").contains("cannot cover fee"),
            "unexpected error: {err}"
        );
        let _ = std::fs::remove_dir_all(&engine.cfg.data_dir);
    }

    #[test]
    fn sweep_refuses_to_pay_a_user_script() {
        // 反向验证：把那一笔扫集的输出改成用户充值脚本（= 桥的自有付款落到用户 P2WSH，
        // 规格 §2.3(b) 明令禁止：那笔付款会被该用户回头当充值证明再认领一次），
        // finalize_sweep 必须拒。
        let mut engine = test_engine();
        let (a, b) = two_users(&mut engine);
        let build = engine
            .build_sweep_from_utxos(vec![utxo(0, 20_000, a.clone()), utxo(1, 30_000, b)], 1, 1)
            .unwrap()
            .unwrap();
        let mut bad = build.psbt.clone();
        bad.unsigned_tx.output[0].script_pubkey = a.clone();
        let err = engine.finalize_sweep(&bad).unwrap_err();
        let msg = format!("{err}");
        assert!(
            msg.contains("must never land on a user P2WSH"),
            "unexpected error: {msg}"
        );

        // 同一笔交易，只要输出回到主池就通过 —— 证明上面拒的是"付给用户脚本"这件事本身，
        // 不是别的偶发原因。
        assert!(engine.finalize_sweep(&build.psbt).is_ok());
        let _ = std::fs::remove_dir_all(&engine.cfg.data_dir);
    }

    /// 模拟 Go 签名器交回来的**已签** PSBT：每个输入填上 final witness，并且**抹掉
    /// `witness_script`** —— 这正是它在线上格式里的样子（btcd 的 PSBT 序列化器只在输入
    /// 未 finalize 时写 witness_script/sighash/redeem 那几个字段，见 `finalize_sweep` 的注释）。
    fn as_signed_like_the_go_signer(psbt: &Psbt) -> Psbt {
        let mut signed = psbt.clone();
        for input in signed.inputs.iter_mut() {
            let ws = input
                .witness_script
                .clone()
                .expect("测试夹具里每个输入都带 witnessScript");
            input.witness_script = None;
            input.final_script_witness =
                Some(Witness::from_slice(&[vec![0x30; 71], ws.to_bytes()]));
        }
        signed
    }

    #[test]
    fn finalize_sweep_accepts_the_signed_wire_form() {
        // E2E 实测踩过的坑：签名节点交回来的是**已 finalize** 的 PSBT，线格式里没有
        // witness_script，于是"必须带 witness script"这条判据把一笔完全合法的扫集判成了非法
        // （sweepOnce ... "carries no witness script"），钱永远归集不回来。
        // 现在判据落在"final witness 栈顶 = 登记的那份脚本"，两形态都认。
        let mut engine = test_engine();
        let (a, b) = two_users(&mut engine);
        let build = engine
            .build_sweep_from_utxos(vec![utxo(0, 20_000, a), utxo(1, 30_000, b)], 1, 1)
            .unwrap()
            .unwrap();
        let signed = as_signed_like_the_go_signer(&build.psbt);
        let (txid, tx) = engine.finalize_sweep(&signed).expect("已签形态必须能定稿");
        assert_eq!(txid, build.txid);
        assert_eq!(tx.output[0].script_pubkey, *engine.tss_script());
        let _ = std::fs::remove_dir_all(&engine.cfg.data_dir);
    }

    #[test]
    fn finalize_sweep_refuses_a_witness_running_another_script() {
        // 反向验证：final witness 的栈顶换成**别的脚本**（= 真正会被执行的不是登记的那份），
        // 必须拒 —— 否则"这笔 UTXO 花的是我们登记过的充值脚本"这句话就没有依据了。
        let mut engine = test_engine();
        let (a, b) = two_users(&mut engine);
        let build = engine
            .build_sweep_from_utxos(
                vec![utxo(0, 20_000, a.clone()), utxo(1, 30_000, b.clone())],
                1,
                1,
            )
            .unwrap()
            .unwrap();
        let mut bad = as_signed_like_the_go_signer(&build.psbt);
        // 把 0 号输入的栈顶换成 1 号用户的脚本（形态完全一致、只是不是这个 prevout 的那份）。
        let other = engine.wallet.witness_script_for(&b).unwrap();
        bad.inputs[0].final_script_witness =
            Some(Witness::from_slice(&[vec![0x30; 71], other.to_bytes()]));
        let err = engine.finalize_sweep(&bad).unwrap_err();
        assert!(
            format!("{err}").contains("is not the registered deposit script"),
            "unexpected error: {err}"
        );

        // 同一笔交易、只要栈顶是对的就能过（证明上面拒的是"脚本不对"这件事本身）。
        assert!(engine
            .finalize_sweep(&as_signed_like_the_go_signer(&build.psbt))
            .is_ok());
        let _ = std::fs::remove_dir_all(&engine.cfg.data_dir);
    }

    #[test]
    fn sweep_refuses_an_input_that_is_not_a_registered_deposit_script() {
        let mut engine = test_engine();
        let (a, b) = two_users(&mut engine);
        let build = engine
            .build_sweep_from_utxos(vec![utxo(0, 20_000, a.clone()), utxo(1, 30_000, b)], 1, 1)
            .unwrap()
            .unwrap();
        // 把一个输入的 prevout 换成"没登记过的脚本"（比如主池自己）：那不是待归集的充值，
        // 而且它的 witnessScript 也解析不出来 ⇒ 拒。
        let mut bad = build.psbt.clone();
        let tss = engine.tss_script().clone();
        bad.inputs[0].witness_utxo.as_mut().unwrap().script_pubkey = tss;
        let err = engine.finalize_sweep(&bad).unwrap_err();
        assert!(
            format!("{err}").contains("not a registered BTC deposit script"),
            "{err}"
        );
        let _ = std::fs::remove_dir_all(&engine.cfg.data_dir);
    }

    /// The shared seal script now resolves to a scriptCode (consolidation outputs are P2WSH), so
    /// the sweep's "registered deposit script" check must not be satisfied by it: sweeping an RGB
    /// seal would destroy its state.
    #[test]
    fn sweep_refuses_the_shared_seal_script() {
        let mut engine = test_engine();
        let (a, b) = two_users(&mut engine);
        let build = engine
            .build_sweep_from_utxos(vec![utxo(0, 20_000, a), utxo(1, 30_000, b)], 1, 1)
            .unwrap()
            .unwrap();
        let mut bad = build.psbt.clone();
        let shared = engine.shared_seal_script().clone();
        bad.inputs[0].witness_utxo.as_mut().unwrap().script_pubkey = shared;
        bad.inputs[0].witness_script = Some(engine.shared_seal_witness_script().clone());
        let err = engine.finalize_sweep(&bad).unwrap_err();
        assert!(
            format!("{err}").contains("not a registered BTC deposit script"),
            "{err}"
        );
        let _ = std::fs::remove_dir_all(&engine.cfg.data_dir);
    }

    #[test]
    fn sweep_caps_the_input_count_and_keeps_the_largest() {
        // 一笔塞进上万个输入会超出标准交易大小上限（中继直接拒），所以单笔有上限；
        // 截断时保留**面额最大**的那些（合并的目的就是把零散 UTXO 变成一笔大额主池 UTXO）。
        let mut engine = test_engine();
        let (a, _b) = two_users(&mut engine);
        let n = SWEEP_MAX_INPUTS + 5;
        let utxos: Vec<WalletUtxo> = (0..n)
            .map(|i| utxo(i, 1_000 + i as u64, a.clone()))
            .collect();
        let build = engine
            .build_sweep_from_utxos(utxos, 2, 1)
            .unwrap()
            .expect("应该可扫");
        assert_eq!(
            build.input_count, SWEEP_MAX_INPUTS,
            "单笔输入数必须被截断到上限"
        );

        // 被选中的是面额最大的那批：最小的一笔（1000）必须落选，最大的一笔必须在。
        let chosen: Vec<u64> = build
            .psbt
            .inputs
            .iter()
            .map(|i| i.witness_utxo.as_ref().unwrap().value.to_sat())
            .collect();
        assert!(chosen.contains(&(1_000 + n as u64 - 1)), "面额最大的必须在");
        assert!(!chosen.contains(&1_000), "面额最小的必须落选");
        assert_eq!(build.input_value, chosen.iter().sum::<u64>());

        let _ = std::fs::remove_dir_all(&engine.cfg.data_dir);
    }

    #[test]
    fn register_deposit_scripts_returns_the_union() {
        // 跨节点分发的核心契约：节点推上自己那份，拿回**并集** —— 于是没发放过某地址的节点也能
        // 收敛到同一份登记（响应里的条目可能不是自己推的）。
        let mut engine = test_engine();
        let (_, a) = register(&mut engine, "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u");
        // 模拟"另一个节点推来的"条目：引擎侧同样自己派生核对，不采信推送内容。
        let user_b = "1NLHPEcbTWWxxU3dGUZBhayjrCHD3psX7k";
        let pubkey = CompressedPublicKey::from_str(VECTOR_TSS_PUB).unwrap();
        let ws_b = deposit_witness_script(user_b, &pubkey).unwrap();
        let pk_b = ScriptBuf::new_p2wsh(&ws_b.wscript_hash());

        let push_b = || DepositScriptRequest {
            user_id: user_b.to_string(),
            kind: crate::wallet::DEPOSIT_SCRIPT_KIND_BTC,
            pk_script: pk_b.as_bytes().to_vec(),
            witness_script: ws_b.as_bytes().to_vec(),
        };
        let (accepted, all) = engine.register_deposit_scripts(&[push_b()]).unwrap();
        assert_eq!(accepted, 1);
        assert_eq!(all.len(), 2, "并集里既有自己先登记的，也有本次推来的");
        assert!(all
            .iter()
            .any(|e| e.user_id == "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u"));
        assert_eq!(engine.deposit_scripts().len(), 2);
        assert!(all.iter().any(|e| e.user_id == user_b));
        assert!(all.iter().any(|e| e.pk_script == a.as_bytes()));
        // 重复推同一条：accepted=0，集合不变（幂等，重试安全）。
        let (accepted, all) = engine.register_deposit_scripts(&[push_b()]).unwrap();
        assert_eq!(accepted, 0);
        assert_eq!(all.len(), 2);

        let _ = std::fs::remove_dir_all(&engine.cfg.data_dir);
    }

    #[test]
    fn seal_script_must_be_a_34_byte_p2wsh_program() {
        let mut p2wsh = vec![0x00u8, 0x20];
        p2wsh.extend([7u8; 32]);
        assert!(validate_p2wsh_seal_script(&ScriptBuf::from_bytes(p2wsh)).is_ok());
        // 共享 TSS 脚本是 P2WPKH（22 字节），不能当 RGB seal beneficiary。
        let p2wpkh = {
            let mut b = vec![0x00u8, 0x14];
            b.extend([7u8; 20]);
            ScriptBuf::from_bytes(b)
        };
        assert!(validate_p2wsh_seal_script(&p2wpkh).is_err());
        // 空 / 长度不对同样拒绝。
        assert!(validate_p2wsh_seal_script(&ScriptBuf::new()).is_err());
        let mut long = vec![0x00u8, 0x20];
        long.extend([7u8; 33]);
        assert!(validate_p2wsh_seal_script(&ScriptBuf::from_bytes(long)).is_err());
    }

    /// 两类脚本各自登记：BTC 充值脚本进扫集候选，RGB seal 脚本只用于 PSBT 的 witnessScript。
    #[test]
    fn register_deposit_scripts_accepts_btc_and_rgb_seal_kinds() {
        use crate::wallet::{
            rgb_seal_witness_script, DEPOSIT_SCRIPT_KIND_BTC, DEPOSIT_SCRIPT_KIND_RGB_SEAL,
        };

        let mut engine = test_engine();
        let pubkey = CompressedPublicKey::from_str(VECTOR_TSS_PUB).unwrap();
        let user = "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u";
        let btc_ws = deposit_witness_script(user, &pubkey).unwrap();
        let btc_pk = ScriptBuf::new_p2wsh(&btc_ws.wscript_hash());
        let rgb_ws = rgb_seal_witness_script(user, &pubkey).unwrap();
        let rgb_pk = ScriptBuf::new_p2wsh(&rgb_ws.wscript_hash());
        assert_ne!(btc_pk, rgb_pk);

        let (accepted, all) = engine
            .register_deposit_scripts(&[
                DepositScriptRequest {
                    user_id: user.to_string(),
                    kind: DEPOSIT_SCRIPT_KIND_BTC,
                    pk_script: btc_pk.as_bytes().to_vec(),
                    witness_script: btc_ws.as_bytes().to_vec(),
                },
                DepositScriptRequest {
                    user_id: user.to_string(),
                    kind: DEPOSIT_SCRIPT_KIND_RGB_SEAL,
                    pk_script: rgb_pk.as_bytes().to_vec(),
                    witness_script: rgb_ws.as_bytes().to_vec(),
                },
            ])
            .unwrap();
        assert_eq!(accepted, 2);
        assert_eq!(all.len(), 2);
        assert!(all
            .iter()
            .any(|e| e.kind == DEPOSIT_SCRIPT_KIND_RGB_SEAL && e.pk_script == rgb_pk.as_bytes()));

        // 扫集候选只含 BTC 充值脚本。
        let sweep_scripts = engine.wallet.scripts_for_kind(DEPOSIT_SCRIPT_KIND_BTC);
        assert_eq!(sweep_scripts, vec![btc_pk]);
        assert!(!sweep_scripts.contains(&rgb_pk));
        // PSBT 输入解析对 RGB seal 给得出它的 witnessScript。
        assert_eq!(engine.wallet.witness_script_for(&rgb_pk), Some(rgb_ws));

        let _ = std::fs::remove_dir_all(&engine.cfg.data_dir);
    }
}

#[cfg(test)]
mod fill_psbt_inputs_tests {
    use super::*;

    const USER_ID: &str = "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u";

    /// 与真实充值脚本同构：`<push userID> OP_DROP <push tssPub> OP_CHECKSIG`，
    /// program = sha256(witnessScript)（`rgbx/types/p2wsh_deposit.go` 的形态）。
    fn deposit_scripts(seed: u8) -> (ScriptBuf, ScriptBuf) {
        let mut ws = vec![0x22u8];
        ws.extend(USER_ID.as_bytes());
        ws.push(0x75); // OP_DROP
        let mut pk = vec![0x02u8];
        pk.extend(vec![seed; 32]);
        ws.push(pk.len() as u8);
        ws.extend(&pk);
        ws.push(0xac); // OP_CHECKSIG
        let witness_script = ScriptBuf::from_bytes(ws);
        let pk_script = ScriptBuf::new_p2wsh(&witness_script.wscript_hash());
        (pk_script, witness_script)
    }

    /// 主池 P2WPKH 形态的脚本（`OP_0 <20 字节>`）。这里只按字节比较脚本，不要求它是真实哈希。
    fn pool_script(seed: u8) -> ScriptBuf {
        let mut b = vec![0x00u8, 0x14];
        b.extend(vec![seed; 20]);
        ScriptBuf::from_bytes(b)
    }

    fn utxo(outpoint: OutPoint, value: u64, script: ScriptBuf) -> WalletUtxo {
        WalletUtxo {
            outpoint,
            value,
            script_pubkey: script,
            height: Some(1),
        }
    }

    fn op(n: u32) -> OutPoint {
        use bitcoin::hashes::Hash;
        OutPoint {
            txid: bitcoin::Txid::from_byte_array([n as u8; 32]),
            vout: n,
        }
    }

    fn unsigned_psbt(inputs: &[OutPoint]) -> Psbt {
        let tx = Transaction {
            version: bitcoin::transaction::Version::TWO,
            lock_time: LockTime::ZERO,
            input: inputs
                .iter()
                .map(|o| TxIn {
                    previous_output: *o,
                    script_sig: ScriptBuf::new(),
                    sequence: Sequence::MAX,
                    witness: Witness::new(),
                })
                .collect(),
            output: vec![TxOut {
                value: bitcoin::Amount::from_sat(1000),
                script_pubkey: ScriptBuf::new_op_return([]),
            }],
        };
        Psbt::from_unsigned_tx(tx).unwrap()
    }

    #[test]
    fn p2wsh_input_carries_its_own_witness_script() {
        let tss = pool_script(1);
        let (user_pk_script, user_ws) = deposit_scripts(2);
        let (o0, o1) = (op(0), op(1));
        let utxos = vec![
            utxo(o0, 5000, user_pk_script.clone()),
            utxo(o1, 7000, tss.clone()),
        ];
        let mut psbt = unsigned_psbt(&[o0, o1]);

        let known: HashMap<ScriptBuf, ScriptBuf> = [(user_pk_script.clone(), user_ws.clone())]
            .into_iter()
            .collect();
        fill_psbt_inputs(&mut psbt, &[o0, o1], &utxos, &tss, &|s| {
            known.get(s).cloned()
        })
        .unwrap();

        // 每个输入带**自己的**脚本与面额（不再统一填主池脚本）。
        let in0 = psbt.inputs[0].witness_utxo.as_ref().unwrap();
        assert_eq!(in0.value.to_sat(), 5000);
        assert_eq!(in0.script_pubkey, user_pk_script);
        assert_eq!(
            psbt.inputs[0].witness_script.as_deref(),
            Some(user_ws.as_script())
        );
        let in1 = psbt.inputs[1].witness_utxo.as_ref().unwrap();
        assert_eq!(in1.value.to_sat(), 7000);
        assert_eq!(in1.script_pubkey, tss);
        // 主池输入不得带 witness_script（带了上游 finalizer 会把 P2WPKH 判为不可 finalize）。
        assert!(psbt.inputs[1].witness_script.is_none());

        // 线格式往返：witness_script 必须真的编码进 PSBT（签名节点拿到的是字节）。
        let back = Psbt::deserialize(&psbt.serialize()).unwrap();
        assert_eq!(
            back.inputs[0].witness_script.as_deref(),
            Some(user_ws.as_script())
        );
        assert!(back.inputs[1].witness_script.is_none());
    }

    #[test]
    fn unknown_non_pool_script_is_refused() {
        let tss = pool_script(1);
        let unknown = pool_script(9);
        let o0 = op(0);
        let utxos = vec![utxo(o0, 5000, unknown)];
        let mut psbt = unsigned_psbt(&[o0]);

        // 既不是主池脚本、也没有登记过 witnessScript ⇒ 必须失败：
        // 绝不拿 output program（或任何猜的脚本）去顶替 scriptCode。
        let err = fill_psbt_inputs(&mut psbt, &[o0], &utxos, &tss, &|_| None).unwrap_err();
        let msg = format!("{err}");
        assert!(msg.contains("cannot be signed"), "unexpected error: {msg}");
    }

    #[test]
    fn unknown_utxo_is_refused_instead_of_guessed() {
        // C4 收紧后的 fail-closed：钱包里查不到该 outpoint 就报错。
        //
        // 退化路径（改前：按"主池脚本 + 调用方给的面额"填）产出的输入**签名必然无效**：
        // BIP143 的 sighash 把 prevout 面额算进被签的消息，面额猜错（或按 0 填）签出来的签名
        // 广播后会被全网拒收 —— 而失败形态是最坏的一种：交易看起来构造成功、PSBT 也能过签名
        // 流程，直到广播才发现。这里连同反向验证一起钉住：只要还"猜"，本用例就红。
        let tss = pool_script(1);
        let o0 = op(0);
        let mut psbt = unsigned_psbt(&[o0]);
        let err = fill_psbt_inputs(&mut psbt, &[o0], &[], &tss, &|_| None).unwrap_err();
        let msg = format!("{err}");
        assert!(
            msg.contains("not in the wallet's watch set"),
            "unexpected error: {msg}"
        );
        assert!(
            psbt.inputs[0].witness_utxo.is_none(),
            "不得留下任何猜出来的 prevout"
        );
    }
}

fn hex_decode(s: &str) -> Result<Vec<u8>> {
    use bitcoin::hashes::hex::FromHex;
    Vec::<u8>::from_hex(s).map_err(|e| anyhow!("bad hex: {e}"))
}

/// Serialize an RGB fascia for the ledger (same strict encoding the consignment helpers use).
fn fascia_to_bytes(fascia: &Fascia) -> Result<Vec<u8>> {
    use amplify::confinement::U24;
    use strict_encoding::StrictSerialize;
    Ok(fascia.to_strict_serialized::<U24>()?.release())
}

fn fascia_from_bytes(bytes: &[u8]) -> Result<Fascia> {
    use amplify::confinement::{Confined, U24};
    use strict_encoding::StrictDeserialize;
    let confined: Confined<Vec<u8>, 0, U24> =
        Confined::try_from(bytes.to_vec()).map_err(|e| anyhow!("fascia too large: {e}"))?;
    Fascia::from_strict_serialized::<U24>(confined).map_err(|e| anyhow!("deserialize fascia: {e}"))
}

fn split_outpoint(s: &str) -> Result<(String, u32)> {
    let (txid, vout) = s
        .rsplit_once(':')
        .ok_or_else(|| anyhow!("bad outpoint {s}"))?;
    Ok((txid.to_string(), vout.parse::<u32>()?))
}

/// Canonical key of a set of RGB seals: stringified, **sorted as strings**, comma-joined. Matches
/// the bridge's own encoding of its sticky-seal record (`rgb20.encodeStickySeals`), so a replay
/// request and the build it replays resolve to the same key.
///
/// 公开给 [`crate::build_store`] 交叉校验：归档的键必须与它逐字节一致（字符串序，**不是**
/// `OutPoint` 的数值序 —— vout 10 与 2 在两种序下相反）。
/// Verify that every input of a signed PSBT carries a final witness whose signature commits to
/// this transaction and satisfies the prevout script.
///
/// `Psbt::extract_tx()` happily accepts an *unsigned* PSBT (it fills missing witnesses with the
/// default empty value), so the finalize handlers cannot trust that the bridge actually signed:
/// an unauthenticated caller could otherwise finalize an unsigned build and corrupt the Stock.
/// Only the two script types this bridge owns are supported: P2WPKH (TSS main pool) and our
/// single-key P2WSH template (`<label> OP_DROP <pubkey> OP_CHECKSIG` — per-user deposit/RGB seal
/// scripts and the shared seal script).
/// Extract the prevout (witness_utxo, or non_witness_utxo at the spent vout) for input `i`.
fn psbt_input_prevout(input: &bitcoin::psbt::Input, tx: &Transaction, i: usize) -> Option<TxOut> {
    match input.witness_utxo.as_ref() {
        Some(u) => Some(u.clone()),
        None => {
            let outpoint = tx.input.get(i)?.previous_output;
            input
                .non_witness_utxo
                .as_ref()
                .and_then(|t| t.output.get(outpoint.vout as usize))
                .cloned()
        }
    }
}

fn psbt_input_prevouts(psbt: &Psbt) -> Result<Vec<TxOut>> {
    let tx = &psbt.unsigned_tx;
    if psbt.inputs.len() != tx.input.len() {
        return Err(anyhow!(
            "PSBT has {} inputs but the transaction has {}",
            psbt.inputs.len(),
            tx.input.len()
        ));
    }
    (0..psbt.inputs.len())
        .map(|i| {
            psbt_input_prevout(&psbt.inputs[i], tx, i)
                .ok_or_else(|| anyhow!("input {i} carries no witness utxo / prevout tx"))
        })
        .collect()
}

/// Verify that the signed PSBT spends exactly `expected_outpoints` and that each input's
/// caller-supplied prevout (value + script) equals the prevout recorded at build time.
fn verify_psbt_prevouts(
    psbt: &Psbt,
    expected_outpoints: &[OutPoint],
    expected_prevouts: &[TxOut],
    context: &str,
) -> Result<()> {
    let tx = &psbt.unsigned_tx;
    if psbt.inputs.len() != tx.input.len()
        || tx.input.len() != expected_outpoints.len()
        || expected_prevouts.len() != expected_outpoints.len()
    {
        return Err(anyhow!(
            "{context}: PSBT input count {} does not match the built transaction ({} sealed inputs)",
            psbt.inputs.len(),
            expected_outpoints.len()
        ));
    }
    for i in 0..tx.input.len() {
        let opout = tx.input[i].previous_output;
        if opout != expected_outpoints[i] {
            return Err(anyhow!(
                "{context}: input {i} spends {opout}, but the build spent {}",
                expected_outpoints[i]
            ));
        }
        let got = psbt_input_prevout(&psbt.inputs[i], tx, i)
            .ok_or_else(|| anyhow!("{context}: input {i} carries no witness utxo / prevout tx"))?;
        let want = &expected_prevouts[i];
        if got.value != want.value || got.script_pubkey != want.script_pubkey {
            return Err(anyhow!(
                "{context}: input {i} prevout (value={}, script={}) does not match the build                  (value={}, script={})",
                got.value.to_sat(),
                hex_encode(got.script_pubkey.as_bytes()),
                want.value.to_sat(),
                hex_encode(want.script_pubkey.as_bytes())
            ));
        }
    }
    Ok(())
}

pub(crate) fn verify_signed_psbt(psbt: &Psbt, tx: &Transaction, context: &str) -> Result<()> {
    if psbt.inputs.len() != tx.input.len() {
        return Err(anyhow!(
            "{context}: PSBT has {} inputs but the transaction has {}",
            psbt.inputs.len(),
            tx.input.len()
        ));
    }
    let secp = bitcoin::secp256k1::Secp256k1::verification_only();
    for (i, input) in psbt.inputs.iter().enumerate() {
        let witness = input
            .final_script_witness
            .as_ref()
            .filter(|w| !w.is_empty())
            .ok_or_else(|| {
                anyhow!("{context}: input {i} is unsigned (no final witness); refusing to finalize")
            })?;
        if input
            .final_script_sig
            .as_ref()
            .is_some_and(|s| !s.is_empty())
        {
            return Err(anyhow!(
                "{context}: input {i} carries a non-empty final scriptSig, which native segwit \
                 inputs must not have"
            ));
        }
        let prevout = psbt_input_prevout(input, tx, i)
            .ok_or_else(|| anyhow!("{context}: input {i} carries no witness utxo / prevout tx"))?;
        let script = &prevout.script_pubkey;
        let value = prevout.value;
        let stack: Vec<&[u8]> = witness.iter().collect();
        if let Some(program) = p2wpkh_program(script) {
            if stack.len() != 2 {
                return Err(anyhow!(
                    "{context}: input {i} P2WPKH witness stack must be [signature, pubkey], got {} item(s)",
                    stack.len()
                ));
            }
            let (sig_bytes, pubkey_bytes) = (stack[0], stack[1]);
            let key_hash = bitcoin::hashes::hash160::Hash::hash(pubkey_bytes);
            if key_hash.as_byte_array() != program {
                return Err(anyhow!(
                    "{context}: input {i} P2WPKH pubkey does not match the prevout script"
                ));
            }
            let sig = bitcoin::ecdsa::Signature::from_slice(sig_bytes)
                .map_err(|e| anyhow!("{context}: input {i} invalid ECDSA signature: {e}"))?;
            let mut cache = SighashCache::new(tx);
            let sighash = cache
                .p2wpkh_signature_hash(i, script, value, sig.sighash_type)
                .map_err(|e| anyhow!("{context}: input {i} P2WPKH sighash: {e}"))?;
            let msg = bitcoin::secp256k1::Message::from(sighash);
            let pk = bitcoin::PublicKey::from_slice(pubkey_bytes)
                .map_err(|e| anyhow!("{context}: input {i} invalid pubkey: {e}"))?;
            pk.verify(&secp, &msg, &sig)
                .map_err(|e| anyhow!("{context}: input {i} P2WPKH signature invalid: {e}"))?;
        } else if let Some(program) = p2wsh_program(script) {
            let Some(ws_bytes) = stack.last().copied() else {
                return Err(anyhow!("{context}: input {i} P2WSH witness is empty"));
            };
            let ws_hash = bitcoin::hashes::sha256::Hash::hash(ws_bytes);
            if ws_hash.as_byte_array() != program {
                return Err(anyhow!(
                    "{context}: input {i} P2WSH witness script does not match the prevout program"
                ));
            }
            let ws = ScriptBuf::from_bytes(ws_bytes.to_vec());
            let pubkey_bytes = single_key_witness_script_pubkey(&ws).ok_or_else(|| {
                anyhow!(
                    "{context}: input {i} P2WSH witness script is not a supported single-key \
                     CHECKSIG template"
                )
            })?;
            if stack.len() != 2 {
                return Err(anyhow!(
                    "{context}: input {i} P2WSH witness stack must be [signature, witness_script], got {} item(s)",
                    stack.len()
                ));
            }
            let sig = bitcoin::ecdsa::Signature::from_slice(stack[0])
                .map_err(|e| anyhow!("{context}: input {i} invalid ECDSA signature: {e}"))?;
            let mut cache = SighashCache::new(tx);
            let sighash = cache
                .p2wsh_signature_hash(i, &ws, value, sig.sighash_type)
                .map_err(|e| anyhow!("{context}: input {i} P2WSH sighash: {e}"))?;
            let msg = bitcoin::secp256k1::Message::from(sighash);
            let pk = bitcoin::PublicKey::from_slice(pubkey_bytes)
                .map_err(|e| anyhow!("{context}: input {i} invalid pubkey: {e}"))?;
            pk.verify(&secp, &msg, &sig)
                .map_err(|e| anyhow!("{context}: input {i} P2WSH signature invalid: {e}"))?;
        } else {
            return Err(anyhow!(
                "{context}: input {i} pays an unsupported script type (expected P2WPKH or P2WSH)"
            ));
        }
    }
    Ok(())
}

fn p2wpkh_program(script: &ScriptBuf) -> Option<&[u8]> {
    let bytes = script.as_bytes();
    if bytes.len() == 22 && bytes[0] == 0x00 && bytes[1] == 0x14 {
        Some(&bytes[2..])
    } else {
        None
    }
}

fn p2wsh_program(script: &ScriptBuf) -> Option<&[u8]> {
    let bytes = script.as_bytes();
    if bytes.len() == 34 && bytes[0] == 0x00 && bytes[1] == 0x20 {
        Some(&bytes[2..])
    } else {
        None
    }
}

/// Extract the signing pubkey from our single-key P2WSH template
/// (`<label> OP_DROP <pubkey> OP_CHECKSIG`, or the bare `<pubkey> OP_CHECKSIG`).
fn single_key_witness_script_pubkey(ws: &ScriptBuf) -> Option<&[u8]> {
    use bitcoin::opcodes::all::{OP_CHECKSIG, OP_DROP};
    let insns: Vec<Instruction> = ws
        .instructions()
        .collect::<std::result::Result<_, _>>()
        .ok()?;
    let pk = match insns.as_slice() {
        [Instruction::PushBytes(_), Instruction::Op(op), Instruction::PushBytes(pk), Instruction::Op(chk)]
            if *op == OP_DROP && *chk == OP_CHECKSIG =>
        {
            pk.as_bytes()
        }
        [Instruction::PushBytes(pk), Instruction::Op(chk)] if *chk == OP_CHECKSIG => pk.as_bytes(),
        _ => return None,
    };
    (pk.len() == 33 || pk.len() == 65).then_some(pk)
}

/// Stable identity of one withdrawal request (everything that stays the same across retries of
/// the same chain33 burn), used to find an already-built withdrawal when `input_seals` is empty.
fn withdrawal_request_key(
    symbol: &str,
    amount: i64,
    recipient_invoice: &str,
    change_address: &str,
    chain33_tx_hash: &[u8],
) -> String {
    let mut buf = Vec::new();
    for part in [
        b"rgb-sidecar-withdrawal-request-v1".as_slice(),
        symbol.as_bytes(),
        &amount.to_le_bytes(),
        recipient_invoice.as_bytes(),
        change_address.as_bytes(),
        chain33_tx_hash,
    ] {
        buf.extend_from_slice(&(part.len() as u64).to_le_bytes());
        buf.extend_from_slice(part);
    }
    format!("sha256:{}", sha256::Hash::hash(&buf))
}

pub fn seal_set_key(seals: &[OutPoint]) -> String {
    let mut v: Vec<String> = seals.iter().map(|o| o.to_string()).collect();
    v.sort();
    v.dedup();
    v.join(",")
}

/// [`seal_set_key`] over already-stringified outpoints (the form the build archive stores).
///
/// Public because [`crate::build_store`] re-derives the key from a file's contents to check that the
/// archive it just read really belongs to the seal set it was looked up by.
///
/// **必须与 [`seal_set_key`] 逐字节一致**，所以这里复刻的是它的**字符串序**（`seal_set_key` 先
/// `to_string()` 再 `sort()`），而不是 `OutPoint` 的数值序：同一笔 tx 的多个 seal（vout 2 与
/// vout 10）下两者顺序相反（字符串序 `:10` 在前），写成归档的键与读回重算的键就会对不上。
pub fn seal_set_key_of_strs(seals: &[String]) -> String {
    let mut v: Vec<&str> = seals.iter().map(String::as_str).collect();
    v.sort_unstable();
    v.dedup();
    v.join(",")
}

/// 归档裁剪的节流间隔：`sync()` 里最多每 5 分钟扫一次 `builds/`。
const PRUNE_INTERVAL: std::time::Duration = std::time::Duration::from_secs(300);

/// 单次裁剪最多重写多少个归档文件：升级后的第一次裁剪可能一口气攒下全部历史提现，给个上限
/// 免得在全局锁里卡几十秒（剩下的下一轮继续）。
const MAX_PRUNES_PER_PASS: u32 = 200;

/// 默认归档保留窗口（确认数）：144 ≈ 1 天。见 [`crate::build_store`] 的"归档窗口"——
/// 已 finalize + 已确认 ⇒ 广播没失败 ⇒ 不需要重放；一天确认深度远超任何合理的重试窗口。
/// 保守取的代价只是归档多留一天（~6 KB/笔，写一次不再重写）。
/// `RGB_SIDECAR_BUILD_RETAIN_CONFIRMATIONS=0` 表示"确认即可裁"；`=4294967295` 表示永不裁。
const DEFAULT_BUILD_RETAIN_CONFIRMATIONS: u32 = 144;

fn build_retain_confirmations_from_env() -> u32 {
    std::env::var("RGB_SIDECAR_BUILD_RETAIN_CONFIRMATIONS")
        .ok()
        .and_then(|s| s.trim().parse::<u32>().ok())
        .unwrap_or(DEFAULT_BUILD_RETAIN_CONFIRMATIONS)
}

#[cfg(test)]
mod offchain_resolver_tests {
    use super::*;
    use bitcoin::absolute::LockTime;
    use bitcoin::transaction::Version;
    use bitcoin::{Amount, Transaction, TxOut};

    /// A chain view with nothing in it.
    struct EmptyChain;
    impl ResolveWitness for EmptyChain {
        fn resolve_witness(&self, _: Txid) -> Result<WitnessStatus, WitnessResolverError> {
            Ok(WitnessStatus::Unresolved)
        }
        fn check_chain_net(&self, _: ChainNet) -> Result<(), WitnessResolverError> {
            Ok(())
        }
    }

    /// A chain view that answers everything with a different (wrong) transaction. The embedded
    /// transaction must win over it.
    struct WrongChainTx(Transaction);
    impl ResolveWitness for WrongChainTx {
        fn resolve_witness(&self, _: Txid) -> Result<WitnessStatus, WitnessResolverError> {
            Ok(WitnessStatus::Resolved(
                self.0.clone(),
                WitnessOrd::Archived,
            ))
        }
        fn check_chain_net(&self, _: ChainNet) -> Result<(), WitnessResolverError> {
            Ok(())
        }
    }

    struct WrongNet;
    impl ResolveWitness for WrongNet {
        fn resolve_witness(&self, _: Txid) -> Result<WitnessStatus, WitnessResolverError> {
            Ok(WitnessStatus::Unresolved)
        }
        fn check_chain_net(&self, _: ChainNet) -> Result<(), WitnessResolverError> {
            Err(WitnessResolverError::WrongChainNet)
        }
    }

    fn tx(seed: u8) -> Transaction {
        Transaction {
            version: Version::TWO,
            lock_time: LockTime::ZERO,
            input: Vec::new(),
            output: vec![TxOut {
                value: Amount::from_sat(seed as u64),
                script_pubkey: ScriptBuf::new(),
            }],
        }
    }

    fn embedded(tx: Transaction) -> HashMap<Txid, Transaction> {
        HashMap::from([(tx.compute_txid(), tx)])
    }

    /// A terminal witness that is not on chain still resolves from the consignment's embedded
    /// transaction (pre-broadcast deposit validation).
    #[test]
    fn embedded_unbroadcast_witness_resolves_without_the_chain() {
        let tx = tx(1);
        let resolver = OffchainResolver::from_embedded(embedded(tx.clone()), &EmptyChain);
        match resolver.resolve_witness(tx.compute_txid()).unwrap() {
            WitnessStatus::Resolved(actual, ord) => {
                assert_eq!(actual, tx);
                assert_eq!(ord, WitnessOrd::Tentative);
            }
            WitnessStatus::Unresolved => panic!("embedded witness must resolve"),
        }
    }

    /// The embedded map really is built from the consignment's bundled witness transactions.
    #[test]
    fn bundled_witness_transactions_are_extracted() {
        use strict_encoding::StrictDumb;

        let tx = tx(5);
        let mut consignment = Consignment::<true>::strict_dumb();
        let mut bundle = WitnessBundle::strict_dumb();
        bundle.tx = tx.clone();
        consignment.bundles.push(bundle).ok();

        let resolver = OffchainResolver::for_consignment(&consignment, &EmptyChain);
        match resolver.resolve_witness(tx.compute_txid()).unwrap() {
            WitnessStatus::Resolved(actual, _) => assert_eq!(actual, tx),
            WitnessStatus::Unresolved => panic!("a bundled witness transaction must be extracted"),
        }
    }

    /// Embedded data takes precedence over a (possibly stale/reorged) chain view.
    #[test]
    fn embedded_witness_wins_over_chain() {
        let embedded_tx = tx(2);
        let chain_tx = tx(9);
        let chain = WrongChainTx(chain_tx);
        let resolver = OffchainResolver::from_embedded(embedded(embedded_tx.clone()), &chain);
        match resolver
            .resolve_witness(embedded_tx.compute_txid())
            .unwrap()
        {
            WitnessStatus::Resolved(actual, _) => assert_eq!(actual, embedded_tx),
            WitnessStatus::Unresolved => panic!("embedded witness must resolve"),
        }
    }

    /// A witness neither embedded nor on chain stays unresolved: the resolver never fabricates a
    /// proof for a transaction it does not have.
    #[test]
    fn missing_witness_is_not_fabricated() {
        let resolver = OffchainResolver::from_embedded(HashMap::new(), &EmptyChain);
        let unknown = tx(3).compute_txid();
        assert_eq!(
            resolver.resolve_witness(unknown).unwrap(),
            WitnessStatus::Unresolved
        );
    }

    /// Historical bundles without an embedded tx fall back to the existing chain resolver, and the
    /// chain-net check is delegated too.
    #[test]
    fn falls_back_to_the_chain_resolver() {
        let chain_tx = tx(4);
        let chain = WrongChainTx(chain_tx.clone());
        let resolver = OffchainResolver::from_embedded(HashMap::new(), &chain);
        match resolver.resolve_witness(chain_tx.compute_txid()).unwrap() {
            WitnessStatus::Resolved(actual, ord) => {
                assert_eq!(actual, chain_tx);
                assert_eq!(ord, WitnessOrd::Archived);
            }
            WitnessStatus::Unresolved => panic!("chain fallback must answer"),
        }
        let wrong_net = OffchainResolver::from_embedded(HashMap::new(), &WrongNet);
        assert_eq!(
            wrong_net.check_chain_net(ChainNet::BitcoinRegtest),
            Err(WitnessResolverError::WrongChainNet)
        );
    }
}

#[cfg(test)]
mod witness_order_tests {
    use super::*;
    use bitcoin::absolute::LockTime;
    use bitcoin::transaction::Version;

    fn tc(confirmations: u64, confirmed: bool) -> TransactionConfirmation {
        TransactionConfirmation {
            tx: Transaction {
                version: Version::TWO,
                lock_time: LockTime::ZERO,
                input: Vec::new(),
                output: Vec::new(),
            },
            confirmations,
            confirmed,
            blocktime: None,
        }
    }

    #[test]
    fn mempool_witness_is_not_final_but_confirmed_is_mined() {
        assert_eq!(
            witness_ord_for(&tc(0, false), 100),
            WitnessOrd::Tentative,
            "a mempool tx must remain non-final (RBF can replace it)"
        );
        match witness_ord_for(&tc(3, true), 100) {
            WitnessOrd::Mined(pos) => assert_eq!(pos.height().get(), 98),
            other => panic!("confirmed witness must be Mined, got {other:?}"),
        }
    }
}

#[cfg(test)]
mod signed_psbt_tests {
    use super::*;
    use crate::wallet::{rgb_seal_witness_script, shared_seal_witness_script};
    use bitcoin::absolute::LockTime;
    use bitcoin::hashes::Hash;
    use bitcoin::secp256k1::{Message, Secp256k1, SecretKey};
    use bitcoin::sighash::{EcdsaSighashType, SighashCache};
    use bitcoin::transaction::Version;
    use bitcoin::{CompressedPublicKey, TxIn, TxOut, Witness};

    const SCRIPT_SECRET: [u8; 32] = [0x11; 32];
    const OTHER_SECRET: [u8; 32] = [0x22; 32];
    const PREV_VALUE: u64 = 10_000;

    fn key(secret: &[u8; 32]) -> (Secp256k1<bitcoin::secp256k1::All>, SecretKey) {
        let secp = Secp256k1::new();
        let sk = SecretKey::from_slice(secret).unwrap();
        (secp, sk)
    }

    fn unsigned_psbt(prev_script: &ScriptBuf) -> Psbt {
        let tx = Transaction {
            version: Version::TWO,
            lock_time: LockTime::ZERO,
            input: vec![TxIn {
                previous_output: OutPoint {
                    txid: Txid::from_byte_array([7u8; 32]),
                    vout: 0,
                },
                script_sig: ScriptBuf::new(),
                sequence: Sequence::MAX,
                witness: Witness::new(),
            }],
            output: vec![TxOut {
                value: bitcoin::Amount::from_sat(PREV_VALUE - 300),
                script_pubkey: ScriptBuf::new_op_return([]),
            }],
        };
        let mut psbt = Psbt::from_unsigned_tx(tx).unwrap();
        psbt.inputs[0].witness_utxo = Some(TxOut {
            value: bitcoin::Amount::from_sat(PREV_VALUE),
            script_pubkey: prev_script.clone(),
        });
        psbt
    }

    fn p2wsh_fixture(script_secret: &[u8; 32], sign_secret: &[u8; 32]) -> (Psbt, ScriptBuf) {
        let (_, script_sk) = key(script_secret);
        let script_pk =
            bitcoin::secp256k1::PublicKey::from_secret_key(&Secp256k1::new(), &script_sk);
        let cpub = CompressedPublicKey(script_pk);
        let ws = rgb_seal_witness_script("user-reorg-test", &cpub).unwrap();
        let prev_script = ScriptBuf::new_p2wsh(&ws.wscript_hash());
        let mut psbt = unsigned_psbt(&prev_script);
        let (secp, sign_sk) = key(sign_secret);
        let mut cache = SighashCache::new(&psbt.unsigned_tx);
        let sighash = cache
            .p2wsh_signature_hash(
                0,
                &ws,
                bitcoin::Amount::from_sat(PREV_VALUE),
                EcdsaSighashType::All,
            )
            .unwrap();
        let msg = Message::from(sighash);
        let sig = secp.sign_ecdsa(&msg, &sign_sk);
        let btc_sig = bitcoin::ecdsa::Signature::sighash_all(sig);
        let mut w = Witness::new();
        w.push(btc_sig.to_vec());
        w.push(ws.as_bytes());
        psbt.inputs[0].final_script_witness = Some(w);
        (psbt, ws)
    }

    fn verify(psbt: &Psbt) -> Result<()> {
        let tx = psbt.clone().extract_tx()?;
        verify_signed_psbt(psbt, &tx, "test")
    }

    #[test]
    fn p2wsh_single_key_template_verifies() {
        let (psbt, _ws) = p2wsh_fixture(&SCRIPT_SECRET, &SCRIPT_SECRET);
        verify(&psbt).expect("a valid P2WSH single-key CHECKSIG witness must verify");
    }

    #[test]
    fn p2wsh_wrong_key_and_wrong_script_are_rejected() {
        let (wrong_key, _) = p2wsh_fixture(&SCRIPT_SECRET, &OTHER_SECRET);
        let err = verify(&wrong_key).expect_err("signature by another key must fail");
        assert!(
            format!("{err:#}").contains("signature invalid"),
            "unexpected: {err:#}"
        );

        let (mut wrong_script, _) = p2wsh_fixture(&SCRIPT_SECRET, &SCRIPT_SECRET);
        let (secp, sk) = key(&SCRIPT_SECRET);
        let cpub = CompressedPublicKey(bitcoin::secp256k1::PublicKey::from_secret_key(&secp, &sk));
        let other_ws = shared_seal_witness_script(&cpub).unwrap();
        let mut w = Witness::new();
        let existing = wrong_script.inputs[0].final_script_witness.clone().unwrap();
        w.push(existing.iter().next().unwrap());
        w.push(other_ws.as_bytes());
        wrong_script.inputs[0].final_script_witness = Some(w);
        let err = verify(&wrong_script).expect_err("mismatched witness script must fail");
        assert!(
            format!("{err:#}").contains("does not match the prevout program"),
            "unexpected: {err:#}"
        );
    }

    #[test]
    fn p2wsh_unsigned_extra_stack_and_unsupported_script_are_rejected() {
        let (unsigned, ws) = p2wsh_fixture(&SCRIPT_SECRET, &SCRIPT_SECRET);
        let mut u = unsigned.clone();
        u.inputs[0].final_script_witness = None;
        let err = verify(&u).expect_err("unsigned P2WSH must fail");
        assert!(
            format!("{err:#}").contains("unsigned"),
            "unexpected: {err:#}"
        );

        let mut extra = unsigned.clone();
        let original = extra.inputs[0].final_script_witness.clone().unwrap();
        let mut w = Witness::new();
        w.push(Vec::<u8>::new());
        for item in original.iter() {
            w.push(item);
        }
        extra.inputs[0].final_script_witness = Some(w);
        let err = verify(&extra).expect_err("3-item P2WSH stack must fail");
        assert!(
            format!("{err:#}").contains("must be [signature, witness_script]"),
            "unexpected: {err:#}"
        );

        // A P2WSH whose witness script is not our single-key CHECKSIG template.
        let arbitrary = ScriptBuf::from_bytes(vec![0x51]); // OP_TRUE
        let prev = ScriptBuf::new_p2wsh(&arbitrary.wscript_hash());
        let mut unsupported = unsigned_psbt(&prev);
        let mut w = Witness::new();
        w.push(vec![0u8; 71]);
        w.push(arbitrary.as_bytes());
        unsupported.inputs[0].final_script_witness = Some(w);
        let err = verify(&unsupported).expect_err("non-template P2WSH must fail");
        assert!(
            format!("{err:#}").contains("not a supported single-key"),
            "unexpected: {err:#}"
        );
        let _ = ws;
    }
}
