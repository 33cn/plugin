//! Validator-only sidecar profile: it validates consignments from the RGB stock/schema rules and
//! a read-only btcd witness view, without opening the wallet or the application ledger.
//!
//! These tests drive a real validator engine against the mock btcd node from `tests/common` and a
//! consignment produced by the full engine's payer-side builder (the same bytes a deposit would
//! carry). They pin the surface (what is served, what is `UNIMPLEMENTED`) and the fail-closed
//! startup path.

mod common;

use std::path::Path;

use anyhow::Result;
use bitcoin::Network;
use common::{
    data_dir, engine_config, funding_tx, open_engine, p2wpkh, pubkey_hex, start_mock_btcd,
};
use rgb_sidecar::config::{Config, ContractDecl};
use rgb_sidecar::pb::rgb_sidecar_server::RgbSidecar;
use rgb_sidecar::pb::{
    AdoptContractRequest, BuildConsolidationRequest, BuildSweepRequest, BuildWithdrawalRequest,
    CreateReceiveRequest, FinalizeConsolidationRequest, FinalizeSweepRequest,
    FinalizeWithdrawalRequest, GetBalanceRequest, ListSealsRequest, ListTransfersRequest,
    ParseBtcTxRequest, ProvideConsignmentRequest, RegisterDepositScriptsRequest, SyncRequest,
    ValidateConsignmentRequest,
};
use rgb_sidecar::service::ValidatorSidecarService;
use rgb_sidecar::store::{stock_path, DB_FILE};
use rgb_sidecar::validator::ValidatorEngine;
use tonic::{Code, Request};

use rgb_sidecar::invoice::{consignment_from_bytes_with_resolver, consignment_to_bytes};

const TSS_SECRET: [u8; 32] = [0x11; 32];
const SYMBOL: &str = "USDT";
const ISSUED: i64 = 100_000_000;
const GENESIS_BTC: u64 = 200_000;
const AMOUNT: i64 = 1_000_000;
const RECIPIENT_BTC: u64 = 546;
const FEE_RATE: u64 = 2;

struct Fixture {
    rpc: String,
    tss_pubkey: String,
    asset_id: String,
    genesis_hex: String,
    tss_script: bitcoin::ScriptBuf,
    /// A valid deposit consignment built by the full engine.
    consignment: Vec<u8>,
}

/// A full engine that issues a contract and builds one deposit consignment, plus the declaration
/// a validator needs to describe that contract.
fn fixture(name: &str) -> Result<Fixture> {
    fixture_with_broadcast(name, true)
}

fn fixture_with_broadcast(name: &str, broadcast_anchor: bool) -> Result<Fixture> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (funding, genesis) = funding_tx(&tss_script, GENESIS_BTC, 1);
    chain.lock().unwrap().add_tx(funding);

    let mut issuer = open_engine(&data_dir(name), &rpc, &tss_pubkey)?;
    let asset = issuer.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;
    let created = issuer.create_receive(SYMBOL, AMOUNT, None, None)?;
    let pay = issuer.build_transfer(
        SYMBOL,
        &[genesis],
        &created.invoice,
        &tss_script,
        FEE_RATE,
        RECIPIENT_BTC,
    )?;
    // Most fixtures also publish the anchor so the validator's btcd view can serve it; the
    // unbroadcast case intentionally leaves it out (the consignment embeds it).
    if broadcast_anchor {
        chain.lock().unwrap().add_tx(pay.psbt.unsigned_tx.clone());
    }

    Ok(Fixture {
        rpc,
        tss_pubkey,
        asset_id: asset.asset_id,
        genesis_hex: asset.genesis_consignment_hex,
        tss_script,
        consignment: pay.consignment,
    })
}

fn validator_config(dir: &Path, fx: &Fixture, network: Network, declare: bool) -> Config {
    let mut cfg = engine_config(dir, &fx.rpc, &fx.tss_pubkey);
    cfg.network = network;
    if declare {
        cfg.contracts = vec![ContractDecl {
            symbol: SYMBOL.to_string(),
            asset_id: fx.asset_id.clone(),
            genesis_consignment: Some(fx.genesis_hex.clone()),
            genesis_consignment_file: None,
        }];
    }
    cfg
}

/// A fresh validator directory is a legitimate first start; declared contracts are described from
/// their genesis consignments (the precision the bridge gates on comes out of the contract).
#[test]
fn validator_boots_and_describes_declared_contracts() -> Result<()> {
    let fx = fixture("validator-boot-issuer")?;
    let dir = data_dir("validator-boot");
    let engine = ValidatorEngine::open(validator_config(&dir, &fx, Network::Regtest, true))?;

    let assets = engine.list_assets();
    assert_eq!(assets.len(), 1, "one declared contract");
    assert_eq!(assets[0].asset_id, fx.asset_id);
    assert_eq!(assets[0].symbol, SYMBOL);
    assert_eq!(
        assets[0].precision,
        Some(8),
        "the contract declares 8 decimals"
    );
    assert!(!assets[0].schema_id.is_empty(), "schema id is reported");
    assert!(
        !dir.join("ledger.json").exists(),
        "validator mode must not create the application ledger"
    );
    assert!(
        !dir.join("user_scripts.json").exists(),
        "validator mode must not create the wallet's script registry"
    );
    Ok(())
}

/// The signing-node path: validate a known deposit consignment. The recipient script is the
/// output script of the delivered transition — the signing node binds it to its own derivation.
#[test]
fn validator_validates_a_known_consignment() -> Result<()> {
    let fx = fixture("validator-valid-issuer")?;
    let engine = ValidatorEngine::open(validator_config(
        &data_dir("validator-valid"),
        &fx,
        Network::Regtest,
        true,
    ))?;

    let insp = engine.validate_consignment(&fx.consignment, Some(AMOUNT), None)?;
    assert!(
        insp.valid,
        "a well-formed deposit must validate: {:?}",
        insp.error
    );
    assert_eq!(insp.asset_id, fx.asset_id);
    assert_eq!(insp.recipient_amount, AMOUNT);
    assert_eq!(
        insp.recipient_seal_script.as_deref(),
        Some(fx.tss_script.as_bytes()),
        "the delivered recipient output script is reported back"
    );
    Ok(())
}

/// A consignment from another chain network must be refused, not accepted on the strength of its
/// bytes. This is the deterministic-check path; malformed bytes are refused outright.
#[test]
fn validator_rejects_an_invalid_consignment() -> Result<()> {
    let fx = fixture("validator-invalid-issuer")?;
    // No declarations: an empty ListAssets, but validation still uses the built-in schema rules.
    let engine = ValidatorEngine::open(validator_config(
        &data_dir("validator-invalid"),
        &fx,
        Network::Testnet,
        false,
    ))?;

    let insp = engine.validate_consignment(&fx.consignment, Some(AMOUNT), None)?;
    assert!(
        !insp.valid,
        "a regtest consignment must not validate under a testnet config"
    );
    assert!(
        insp.error.is_some(),
        "rejection carries an error message, never an empty success"
    );

    // Unparseable bytes are an error, not a silent `valid=false` with no cause.
    assert!(
        engine
            .validate_consignment(&[0xff; 64], None, None)
            .is_err(),
        "garbage bytes must be rejected"
    );
    Ok(())
}

/// The validator surface through the gRPC service: validation works, and every state-changing or
/// ledger-dependent RPC is `UNIMPLEMENTED` with a reason (never an empty success).
#[tokio::test]
async fn validator_service_serves_validation_and_refuses_the_rest() -> Result<()> {
    let fx = fixture("validator-service-issuer")?;
    let engine = ValidatorEngine::open(validator_config(
        &data_dir("validator-service"),
        &fx,
        Network::Regtest,
        false,
    ))?;
    let svc = ValidatorSidecarService::new(engine);

    let v = svc
        .validate_consignment(Request::new(ValidateConsignmentRequest {
            consignment: fx.consignment.clone(),
            expected_amount: AMOUNT,
            ..Default::default()
        }))
        .await
        .expect("validator service must validate a known consignment")
        .into_inner();
    assert!(v.valid, "valid consignment: {}", v.error_message);
    assert_eq!(v.amount, AMOUNT);

    let assets = svc
        .list_assets(Request::new(Default::default()))
        .await
        .expect("ListAssets is served")
        .into_inner();
    assert!(
        assets.assets.is_empty(),
        "no declared contracts in this fixture"
    );

    macro_rules! assert_unimplemented {
        ($call:expr, $name:literal) => {{
            let status = $call
                .await
                .expect_err(concat!($name, " must be UNIMPLEMENTED"));
            assert_eq!(status.code(), Code::Unimplemented, "{}: {status}", $name);
            assert!(
                status.message().contains("validator mode"),
                "{}: the refusal must explain why: {status}",
                $name
            );
        }};
    }

    assert_unimplemented!(
        svc.create_receive(Request::new(CreateReceiveRequest::default())),
        "CreateReceive"
    );
    assert_unimplemented!(
        svc.provide_consignment(Request::new(ProvideConsignmentRequest::default())),
        "ProvideConsignment"
    );
    assert_unimplemented!(
        svc.list_transfers(Request::new(ListTransfersRequest::default())),
        "ListTransfers"
    );
    assert_unimplemented!(svc.sync(Request::new(SyncRequest::default())), "Sync");
    assert_unimplemented!(
        svc.list_seals(Request::new(ListSealsRequest::default())),
        "ListSeals"
    );
    assert_unimplemented!(
        svc.get_balance(Request::new(GetBalanceRequest::default())),
        "GetBalance"
    );
    assert_unimplemented!(
        svc.adopt_contract(Request::new(AdoptContractRequest::default())),
        "AdoptContract"
    );
    assert_unimplemented!(
        svc.build_withdrawal(Request::new(BuildWithdrawalRequest::default())),
        "BuildWithdrawal"
    );
    assert_unimplemented!(
        svc.finalize_withdrawal(Request::new(FinalizeWithdrawalRequest::default())),
        "FinalizeWithdrawal"
    );
    assert_unimplemented!(
        svc.build_consolidation(Request::new(BuildConsolidationRequest::default())),
        "BuildConsolidation"
    );
    assert_unimplemented!(
        svc.finalize_consolidation(Request::new(FinalizeConsolidationRequest::default())),
        "FinalizeConsolidation"
    );
    assert_unimplemented!(
        svc.build_sweep(Request::new(BuildSweepRequest::default())),
        "BuildSweep"
    );
    assert_unimplemented!(
        svc.finalize_sweep(Request::new(FinalizeSweepRequest::default())),
        "FinalizeSweep"
    );
    assert_unimplemented!(
        svc.register_deposit_scripts(Request::new(RegisterDepositScriptsRequest::default())),
        "RegisterDepositScripts"
    );
    assert_unimplemented!(
        svc.parse_btc_tx(Request::new(ParseBtcTxRequest::default())),
        "ParseBtcTx"
    );
    Ok(())
}

/// A stock that cannot be opened aborts the start; it is never replaced by an empty stock.
#[test]
fn validator_fails_closed_with_a_broken_stock() -> Result<()> {
    let fx = fixture("validator-broken-issuer")?;
    let dir = data_dir("validator-broken");
    std::fs::create_dir_all(dir.join("stock"))?;
    std::fs::write(stock_path(&dir.join("stock")), vec![0xffu8; 512])?;

    let err = match ValidatorEngine::open(validator_config(&dir, &fx, Network::Regtest, false)) {
        Ok(_) => panic!("a corrupt stock database must fail the start"),
        Err(e) => e,
    };
    let msg = format!("{err:#}");
    assert!(
        msg.contains("refusing to start"),
        "must refuse explicitly: {msg}"
    );
    assert!(msg.contains(DB_FILE), "must name the stock file: {msg}");
    Ok(())
}

/// The validator profile must apply the same `expected_amount` delivery check as the full engine:
/// a consignment whose last bundle opens no seal with exactly the expected amount is invalid, and
/// the reported recipient fields are cleared rather than left pointing at a mismatched seal.
#[test]
fn validator_enforces_the_expected_delivery_amount() -> Result<()> {
    let fx = fixture("validator-expected-amount-issuer")?;
    let engine = ValidatorEngine::open(validator_config(
        &data_dir("validator-expected-amount"),
        &fx,
        Network::Regtest,
        false,
    ))?;

    let mismatched = engine.validate_consignment(&fx.consignment, Some(AMOUNT - 1), None)?;
    assert!(
        !mismatched.valid,
        "an expected amount that no opened seal carries must be rejected"
    );
    assert_eq!(mismatched.recipient_amount, 0);
    assert!(mismatched.recipient_seal.is_none());
    assert!(mismatched.recipient_seal_script.is_none());
    let err = mismatched.error.unwrap_or_default();
    assert!(
        err.contains("expected amount"),
        "the rejection must name the expected amount: {err}"
    );

    let matched = engine.validate_consignment(&fx.consignment, Some(AMOUNT), None)?;
    assert!(
        matched.valid,
        "a matching expected amount must validate: {:?}",
        matched.error
    );
    assert_eq!(matched.recipient_amount, AMOUNT);
    Ok(())
}

/// B1: a signing node validating an unbroadcast withdrawal/transfer anchor has neither the tx in
/// its local anchor cache nor on btcd; the consignment embeds it, and inspection must resolve the
/// witness from that same embedded bundle so the recipient seal (and expected amount) is found.
#[test]
fn validator_validates_an_embedded_unbroadcast_anchor() -> Result<()> {
    let fx = fixture_with_broadcast("validator-unbroadcast-issuer", false)?;
    let engine = ValidatorEngine::open(validator_config(
        &data_dir("validator-unbroadcast"),
        &fx,
        Network::Regtest,
        true,
    ))?;

    let insp = engine.validate_consignment(&fx.consignment, Some(AMOUNT), Some(&fx.tss_script))?;
    assert!(
        insp.valid,
        "an embedded unbroadcast anchor must validate: {:?}",
        insp.error
    );
    assert_eq!(insp.recipient_amount, AMOUNT);
    assert_eq!(
        insp.recipient_seal_script.as_deref(),
        Some(fx.tss_script.as_bytes()),
        "the recipient seal must be resolved from the embedded witness tx"
    );
    assert!(
        insp.recipient_seal.is_some(),
        "the recipient seal outpoint must be produced"
    );

    // A full engine that never built this tx (no local_anchors entry) takes the same path.
    let mut fresh = open_engine(
        &data_dir("validator-unbroadcast-fresh"),
        &fx.rpc,
        &fx.tss_pubkey,
    )?;
    let insp = fresh.validate_consignment(&fx.consignment, Some(AMOUNT), Some(&fx.tss_script))?;
    assert!(
        insp.valid,
        "a non-builder full engine must validate the embedded anchor: {:?}",
        insp.error
    );
    assert_eq!(
        insp.recipient_seal_script.as_deref(),
        Some(fx.tss_script.as_bytes())
    );
    Ok(())
}

/// A tampered embedded witness (its RGB commitment output is rewritten) must be rejected by the
/// consensus validation, never accepted on the strength of the embedded bytes alone.
#[test]
fn validator_rejects_a_tampered_embedded_witness() -> Result<()> {
    let fx = fixture_with_broadcast("validator-tampered-issuer", false)?;
    let engine = ValidatorEngine::open(validator_config(
        &data_dir("validator-tampered"),
        &fx,
        Network::Regtest,
        false,
    ))?;

    let mut consignment = consignment_from_bytes_with_resolver(&fx.consignment, None)?;
    let last = consignment
        .bundles
        .len()
        .checked_sub(1)
        .expect("consignment carries a terminal bundle");
    assert!(!consignment.bundles[last].tx.output.is_empty());
    // Rewrite the OP_RETURN commitment output: the anchor no longer commits to the bundle.
    consignment.bundles[last].tx.output[0].script_pubkey =
        bitcoin::ScriptBuf::new_op_return([0xde, 0xad]);
    let tampered = consignment_to_bytes(&consignment)?;

    let insp = engine.validate_consignment(&tampered, Some(AMOUNT), Some(&fx.tss_script))?;
    assert!(
        !insp.valid,
        "a tampered embedded witness tx must not validate"
    );
    assert!(
        insp.error.is_some(),
        "rejection carries an error message, never an empty success"
    );
    Ok(())
}
