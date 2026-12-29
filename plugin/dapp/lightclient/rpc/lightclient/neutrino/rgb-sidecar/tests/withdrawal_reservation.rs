//! B1: a built-but-unfinalized withdrawal reserves its RGB seals.
//!
//! Two different pending builds must never select the same seal; abandoning a pending entry
//! releases its reservations. (Archive overwrite refusal is covered by `build_store`'s
//! `put_refuses_to_overwrite_with_a_different_build`; idempotent replay by
//! `withdrawal_replay`.)

mod common;

use anyhow::{anyhow, Result};
use bitcoin::sighash::{EcdsaSighashType, SighashCache};
use bitcoin::{OutPoint, Psbt, ScriptBuf, Witness};
use common::{data_dir, funding_tx, open_engine, p2wpkh, pubkey_hex, start_mock_btcd, to_hex};
use rgb_sidecar::build_store::{key_digest, Pruned};
use rgb_sidecar::engine::{
    apply_expected_closed_seals, seal_set_key, FeeInputCandidate, RgbEngine, RollbackFailurePhase,
};
use rgb_sidecar::invoice::build_address_invoice;
use rgb_sidecar::pb::rgb_sidecar_server::RgbSidecar;
use rgb_sidecar::pb::{AbandonWithdrawalRequest, BuildWithdrawalRequest};
use rgb_sidecar::service::RgbSidecarService;
use rgb_sidecar::SealStatus;
use rgbcore::ContractId;
use rgbstd::contract::IssuerWrapper;
use schemata::InflatableFungibleAsset;
use std::str::FromStr;

const TSS_SECRET: [u8; 32] = [0x11; 32];
const USER_SECRET: [u8; 32] = [0x22; 32];
const SYMBOL: &str = "USDT";
const ISSUED: i64 = 100_000_000;
const FEE_RATE: u64 = 2;
const RECIPIENT_BTC: u64 = 546;

fn invoice(asset_id: &str, amount: i64) -> Result<String> {
    build_address_invoice(
        bitcoin::Network::Regtest,
        &p2wpkh(&USER_SECRET).1,
        asset_id.parse()?,
        InflatableFungibleAsset::schema().schema_id(),
        amount as u64,
        None,
    )
}

#[test]
fn pending_withdrawal_reserves_its_seals_and_abandon_releases_them() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (tss_addr, tss_script) = p2wpkh(&TSS_SECRET);
    // Dust-ish genesis seal BTC so the carrier tx really needs the supplied fee candidate.
    let (genesis_funding, genesis) = funding_tx(&tss_script, 700, 1);
    let (fee_funding, fee_outpoint) = funding_tx(&tss_script, 100_000, 2);
    {
        let mut c = chain.lock().unwrap();
        c.add_tx(genesis_funding);
        c.add_tx(fee_funding);
    }
    let mut engine = open_engine(&data_dir("reserve-single"), &rpc, &tss_pubkey)?;
    let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;
    let inv = invoice(&asset.asset_id, 40_000_000)?;
    let tss_addr = tss_addr.to_string();
    let fee = FeeInputCandidate {
        outpoint: fee_outpoint,
        value: 100_000,
        script_pubkey: tss_script.clone(),
    };

    // Single minted seal: the first build reserves it.
    let first = engine.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &[0x99u8; 32],
    )?;
    assert!(engine.ledger.is_seal_reserved(&genesis.to_string()));
    assert_eq!(first.used_fee_inputs, vec![fee_outpoint.to_string()]);

    // A second build for a different request with no input_seals must not pick the reserved seal.
    let other_inv = invoice(&asset.asset_id, 30_000_000)?;
    let err = engine
        .build_withdrawal_with_commitment(
            SYMBOL,
            30_000_000,
            &other_inv,
            &tss_addr,
            FEE_RATE,
            &[],
            std::slice::from_ref(&fee),
            &[0x99u8; 32],
        )
        .expect_err("a reserved seal must not be selected twice");
    assert!(
        format!("{err:#}").contains("insufficient"),
        "unexpected error: {err:#}"
    );

    // Abandoning the pending build releases the reservation.
    assert!(engine.abandon_withdrawal(&first.txid.to_string())?);
    assert!(!engine.ledger.is_seal_reserved(&genesis.to_string()));
    let (seals, _) = engine.ledger.select_seals(SYMBOL, 40_000_000)?;
    assert_eq!(seals.len(), 1);
    assert_eq!(seals[0].outpoint, genesis.to_string());

    // A fresh build over the released seal succeeds (the abandoned archive was dropped).
    let rebuilt = engine.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &[0x99u8; 32],
    )?;
    assert_ne!(rebuilt.txid, first.txid);
    Ok(())
}

#[test]
fn empty_input_seals_retry_replays_same_build_and_abandon_clears_index() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (tss_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (genesis_funding, genesis) = funding_tx(&tss_script, 200_000, 1);
    let (fee_funding, fee_outpoint) = funding_tx(&tss_script, 100_000, 2);
    {
        let mut c = chain.lock().unwrap();
        c.add_tx(genesis_funding);
        c.add_tx(fee_funding);
    }
    let dir = data_dir("reserve-request-retry");
    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;

    let deposit =
        |engine: &mut RgbEngine, input: OutPoint, amount: i64| -> Result<(OutPoint, OutPoint)> {
            let created = engine.create_receive(SYMBOL, amount, None, None)?;
            let pay = engine.build_transfer(
                SYMBOL,
                &[input],
                &created.invoice,
                &tss_script,
                FEE_RATE,
                RECIPIENT_BTC,
            )?;
            {
                let mut c = chain.lock().unwrap();
                c.add_tx(pay.psbt.unsigned_tx.clone());
                for txin in &pay.psbt.unsigned_tx.input {
                    c.spend(txin.previous_output);
                }
            }
            engine.provide_consignment(&pay.consignment, Some(&created.receive_id))?;
            Ok((
                OutPoint {
                    txid: pay.txid,
                    vout: pay.recipient_vout,
                },
                OutPoint {
                    txid: pay.txid,
                    vout: pay.change_vout.expect("deposit leaves change"),
                },
            ))
        };
    let (_r1, c1) = deposit(&mut engine, genesis, 10_000)?;
    let (_r2, _c2) = deposit(&mut engine, c1, 20_000)?;
    engine.sync()?;
    let minted = engine
        .list_seals(SYMBOL)
        .into_iter()
        .filter(|s| s.status == SealStatus::Minted)
        .count();
    assert!(minted >= 2, "fixture needs at least two minted seals");

    let inv = invoice(&asset.asset_id, 1_000)?;
    let tss_addr = tss_addr.to_string();
    let fee = FeeInputCandidate {
        outpoint: fee_outpoint,
        value: 100_000,
        script_pubkey: tss_script.clone(),
    };
    let first = engine.build_withdrawal_with_commitment(
        SYMBOL,
        1_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &[0x99u8; 32],
    )?;
    let reservations_before = engine.ledger.pending_seal_reservations.clone();
    assert!(!reservations_before.is_empty());
    assert_eq!(engine.ledger.withdrawal_requests.len(), 1);

    // Simulate a lost response + sidecar restart: the request index and reservation persist.
    drop(engine);
    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    let retried = engine.build_withdrawal_with_commitment(
        SYMBOL,
        1_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &[0x99u8; 32],
    )?;
    assert_eq!(retried.txid, first.txid, "retry must return the same txid");
    assert_eq!(
        retried.psbt.serialize(),
        first.psbt.serialize(),
        "retry must return the same PSBT"
    );
    assert_eq!(
        retried.consignment, first.consignment,
        "retry must return the same consignment"
    );
    assert_eq!(
        engine.ledger.pending_seal_reservations, reservations_before,
        "retry must not add or change reservations"
    );
    assert_eq!(engine.ledger.withdrawal_requests.len(), 1);

    // Abandon releases the reservation and removes the request index.
    assert!(engine.abandon_withdrawal(&first.txid.to_string())?);
    assert!(engine.ledger.pending_seal_reservations.is_empty());
    assert!(engine.ledger.withdrawal_requests.is_empty());
    let fresh = engine.build_withdrawal_with_commitment(
        SYMBOL,
        1_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &[0x99u8; 32],
    )?;
    assert_ne!(
        fresh.txid, first.txid,
        "after abandon a fresh build may create a new transaction"
    );
    Ok(())
}

#[test]
fn two_pending_withdrawals_select_disjoint_seals() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (tss_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (genesis_funding, genesis) = funding_tx(&tss_script, 200_000, 1);
    let (fee_funding, fee_outpoint) = funding_tx(&tss_script, 100_000, 2);
    {
        let mut c = chain.lock().unwrap();
        c.add_tx(genesis_funding);
        c.add_tx(fee_funding);
    }
    let mut engine = open_engine(&data_dir("reserve-disjoint"), &rpc, &tss_pubkey)?;
    let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;

    let deposit =
        |engine: &mut RgbEngine, input: OutPoint, amount: i64| -> Result<(OutPoint, OutPoint)> {
            let created = engine.create_receive(SYMBOL, amount, None, None)?;
            let pay = engine.build_transfer(
                SYMBOL,
                &[input],
                &created.invoice,
                &tss_script,
                FEE_RATE,
                RECIPIENT_BTC,
            )?;
            {
                let mut c = chain.lock().unwrap();
                c.add_tx(pay.psbt.unsigned_tx.clone());
                for txin in &pay.psbt.unsigned_tx.input {
                    c.spend(txin.previous_output);
                }
            }
            engine.provide_consignment(&pay.consignment, Some(&created.receive_id))?;
            let recipient = OutPoint {
                txid: pay.txid,
                vout: pay.recipient_vout,
            };
            let change = OutPoint {
                txid: pay.txid,
                vout: pay.change_vout.expect("deposit leaves change"),
            };
            Ok((recipient, change))
        };

    // Two deposits give two recipient seals plus the last change seal; all minted after sync.
    let (_r1, c1) = deposit(&mut engine, genesis, 10_000)?;
    let (_r2, _c2) = deposit(&mut engine, c1, 20_000)?;
    engine.sync()?;
    let minted = engine
        .list_seals(SYMBOL)
        .into_iter()
        .filter(|s| s.status == SealStatus::Minted)
        .count();
    assert!(
        minted >= 2,
        "fixture needs at least two minted seals, got {minted}"
    );

    let tss_addr = tss_addr.to_string();
    let fee = FeeInputCandidate {
        outpoint: fee_outpoint,
        value: 100_000,
        script_pubkey: tss_script.clone(),
    };
    let inv = invoice(&asset.asset_id, 1_000)?;
    let inv2 = invoice(&asset.asset_id, 2_000)?;
    let first = engine.build_withdrawal_with_commitment(
        SYMBOL,
        1_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &[0x99u8; 32],
    )?;
    let second = engine.build_withdrawal_with_commitment(
        SYMBOL,
        2_000,
        &inv2,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &[0x99u8; 32],
    )?;

    let seal_inputs = |psbt: &bitcoin::Psbt| -> std::collections::HashSet<String> {
        psbt.unsigned_tx
            .input
            .iter()
            .map(|i| i.previous_output.to_string())
            .filter(|op| engine.ledger.seal(op).is_some())
            .collect()
    };
    let first_inputs = seal_inputs(&first.psbt);
    let second_inputs = seal_inputs(&second.psbt);
    assert!(!first_inputs.is_empty());
    assert!(!second_inputs.is_empty());
    assert!(
        first_inputs.is_disjoint(&second_inputs),
        "two pending withdrawals must not share a seal: {first_inputs:?} vs {second_inputs:?}"
    );
    Ok(())
}

#[tokio::test]
async fn abandon_withdrawal_rpc_releases_seal_and_is_idempotent() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (tss_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (genesis_funding, genesis) = funding_tx(&tss_script, 700, 1);
    let (fee_funding, fee_outpoint) = funding_tx(&tss_script, 100_000, 2);
    {
        let mut c = chain.lock().unwrap();
        c.add_tx(genesis_funding);
        c.add_tx(fee_funding);
    }
    let mut engine = open_engine(&data_dir("reserve-rpc"), &rpc, &tss_pubkey)?;
    let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;
    let inv = invoice(&asset.asset_id, 40_000_000)?;
    let tss_addr = tss_addr.to_string();
    let fee = FeeInputCandidate {
        outpoint: fee_outpoint,
        value: 100_000,
        script_pubkey: tss_script.clone(),
    };
    let built = engine.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &[0x99u8; 32],
    )?;
    let psbt_bytes = built.psbt.serialize();
    let first_txid = built.txid;
    let service = RgbSidecarService::new(engine);

    // Invalid PSBT bytes are a caller error.
    let err = service
        .abandon_withdrawal(tonic::Request::new(AbandonWithdrawalRequest {
            psbt: b"not a psbt".to_vec(),
        }))
        .await
        .expect_err("malformed PSBT must be INVALID_ARGUMENT");
    assert_eq!(err.code(), tonic::Code::InvalidArgument);

    // First abandon releases the reservation; the second is idempotent (released = false).
    let first = service
        .abandon_withdrawal(tonic::Request::new(AbandonWithdrawalRequest {
            psbt: psbt_bytes.clone(),
        }))
        .await
        .expect("abandon must succeed")
        .into_inner();
    assert!(first.released);
    let second = service
        .abandon_withdrawal(tonic::Request::new(AbandonWithdrawalRequest {
            psbt: psbt_bytes,
        }))
        .await
        .expect("repeated abandon must stay idempotent")
        .into_inner();
    assert!(!second.released);

    // The released seal is selectable again and a fresh build succeeds.
    let handle = service.engine_handle();
    let mut engine = handle.lock().await;
    assert!(!engine.ledger.is_seal_reserved(&genesis.to_string()));
    let rebuilt = engine.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &[0x99u8; 32],
    )?;
    assert_ne!(rebuilt.txid, first_txid);
    Ok(())
}

#[test]
fn reservation_survives_restart_and_abandon_releases_it() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (tss_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (genesis_funding, genesis) = funding_tx(&tss_script, 700, 1);
    let (fee_funding, fee_outpoint) = funding_tx(&tss_script, 100_000, 2);
    {
        let mut c = chain.lock().unwrap();
        c.add_tx(genesis_funding);
        c.add_tx(fee_funding);
    }
    let dir = data_dir("reserve-restart");
    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;
    let inv = invoice(&asset.asset_id, 40_000_000)?;
    let fee = FeeInputCandidate {
        outpoint: fee_outpoint,
        value: 100_000,
        script_pubkey: tss_script.clone(),
    };
    let built = engine.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr.to_string(),
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &[0x99u8; 32],
    )?;
    let txid = built.txid.to_string();
    drop(engine);

    // A fresh process has no in-memory pending entry but loads the persisted reservation; the
    // abandon call keyed only by txid must release it and drop the archive.
    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    assert!(engine.ledger.is_seal_reserved(&genesis.to_string()));
    assert!(engine.ledger.select_seals(SYMBOL, 40_000_000).is_err());
    assert!(engine.abandon_withdrawal(&txid)?);
    assert!(!engine.ledger.is_seal_reserved(&genesis.to_string()));
    assert!(engine
        .ledger
        .select_seals(SYMBOL, 40_000_000)?
        .0
        .iter()
        .any(|s| s.outpoint == genesis.to_string()));
    // Idempotent second call.
    assert!(!engine.abandon_withdrawal(&txid)?);
    Ok(())
}

#[test]
fn abandon_is_atomic_when_archive_removal_fails_and_retries_cleanly() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (tss_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (genesis_funding, genesis) = funding_tx(&tss_script, 700, 1);
    let (fee_funding, fee_outpoint) = funding_tx(&tss_script, 100_000, 2);
    {
        let mut c = chain.lock().unwrap();
        c.add_tx(genesis_funding);
        c.add_tx(fee_funding);
    }
    let mut engine = open_engine(&data_dir("reserve-abandon-atomic"), &rpc, &tss_pubkey)?;
    let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;
    let inv = invoice(&asset.asset_id, 40_000_000)?;
    let fee = FeeInputCandidate {
        outpoint: fee_outpoint,
        value: 100_000,
        script_pubkey: tss_script.clone(),
    };
    let built = engine.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr.to_string(),
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &[0x99u8; 32],
    )?;
    let txid = built.txid.to_string();

    // Make removing the archive fail deterministically: replace the archive file with a
    // directory (remove_file fails with EISDIR even for root).
    let archive_path = engine.builds.path_for(&seal_set_key(&[genesis]));
    assert!(archive_path.exists());
    std::fs::remove_file(&archive_path)?;
    std::fs::create_dir(&archive_path)?;
    let err = engine
        .abandon_withdrawal(&txid)
        .expect_err("archive removal failure must surface");
    assert!(
        format!("{err:#}").contains("remove build archive"),
        "unexpected error: {err:#}"
    );
    // Nothing was mutated: reservation and pending entry are intact for the retry.
    assert!(engine.ledger.is_seal_reserved(&genesis.to_string()));
    assert!(engine.ledger.select_seals(SYMBOL, 40_000_000).is_err());

    std::fs::remove_dir(&archive_path)?;
    assert!(engine.abandon_withdrawal(&txid)?);
    assert!(!engine.ledger.is_seal_reserved(&genesis.to_string()));
    assert!(!engine.abandon_withdrawal(&txid)?);
    Ok(())
}

#[test]
fn abandon_rolls_back_memory_when_ledger_save_fails() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (tss_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (genesis_funding, genesis) = funding_tx(&tss_script, 700, 1);
    let (fee_funding, fee_outpoint) = funding_tx(&tss_script, 100_000, 2);
    {
        let mut c = chain.lock().unwrap();
        c.add_tx(genesis_funding);
        c.add_tx(fee_funding);
    }
    let dir = data_dir("reserve-abandon-savefail");
    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;
    let inv = invoice(&asset.asset_id, 40_000_000)?;
    let fee = FeeInputCandidate {
        outpoint: fee_outpoint,
        value: 100_000,
        script_pubkey: tss_script.clone(),
    };
    let built = engine.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr.to_string(),
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &[0x99u8; 32],
    )?;
    let txid = built.txid.to_string();

    // Block ledger.json with a directory so `write_atomic`'s rename fails.
    let ledger_path = dir.join("ledger.json");
    let saved = std::fs::read(&ledger_path)?;
    std::fs::remove_file(&ledger_path)?;
    std::fs::create_dir(&ledger_path)?;
    let err = engine
        .abandon_withdrawal(&txid)
        .expect_err("ledger save failure must surface");
    assert!(
        format!("{err:#}").contains("ledger.json"),
        "unexpected error: {err:#}"
    );
    // In-memory bookkeeping was rolled back (reservation still blocks selection), even though
    // the archive removal already happened.
    assert!(engine.ledger.is_seal_reserved(&genesis.to_string()));
    assert!(engine.ledger.select_seals(SYMBOL, 40_000_000).is_err());

    std::fs::remove_dir(&ledger_path)?;
    std::fs::write(&ledger_path, &saved)?;
    // Retry succeeds: the already-removed archive is an idempotent no-op and the release persists.
    assert!(engine.abandon_withdrawal(&txid)?);
    assert!(!engine.ledger.is_seal_reserved(&genesis.to_string()));
    let reopened = open_engine(&dir, &rpc, &tss_pubkey)?;
    assert!(
        !reopened.ledger.is_seal_reserved(&genesis.to_string()),
        "release must be persisted"
    );
    Ok(())
}

#[test]
fn withdrawal_commits_to_chain33_burn_hash() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (tss_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (genesis_funding, genesis) = funding_tx(&tss_script, 700, 1);
    let (fee_funding, fee_outpoint) = funding_tx(&tss_script, 100_000, 2);
    {
        let mut c = chain.lock().unwrap();
        c.add_tx(genesis_funding);
        c.add_tx(fee_funding);
    }
    let mut engine = open_engine(&data_dir("withdraw-commitment"), &rpc, &tss_pubkey)?;
    let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;
    let inv = invoice(&asset.asset_id, 40_000_000)?;
    let tss_addr = tss_addr.to_string();
    let fee = FeeInputCandidate {
        outpoint: fee_outpoint,
        value: 100_000,
        script_pubkey: tss_script.clone(),
    };
    // An invoice without a positive amount must be refused (S5).
    let zero_inv = invoice(&asset.asset_id, 0)?;
    let err = engine
        .build_withdrawal_with_commitment(
            SYMBOL,
            40_000_000,
            &zero_inv,
            &tss_addr,
            FEE_RATE,
            &[],
            std::slice::from_ref(&fee),
            &[0x99u8; 32],
        )
        .expect_err("a zero-amount invoice must not build");
    assert!(
        format!("{err:#}").contains("positive amount"),
        "unexpected error: {err:#}"
    );
    let burn = [0x42u8; 32];
    let built = engine.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &burn,
    )?;
    let mut data = b"rgbx:withdraw:".to_vec();
    data.extend_from_slice(&burn);
    let expected = bitcoin::ScriptBuf::new_op_return(
        bitcoin::script::PushBytesBuf::try_from(data).expect("commitment data fits"),
    );
    assert!(
        built
            .psbt
            .unsigned_tx
            .output
            .iter()
            .any(|o| o.script_pubkey == expected),
        "payout tx must carry the burn OP_RETURN commitment"
    );

    // The consignment anchored on the commitment-carrying tx must still validate.
    let insp = engine.validate_consignment(&built.consignment, None, None)?;
    assert!(
        insp.valid,
        "consignment validation failed: {:?}",
        insp.error
    );
    let mut wrong_closed = insp.clone();
    apply_expected_closed_seals(&mut wrong_closed, &["00".repeat(32) + ":0"]);
    assert!(
        !wrong_closed.valid,
        "expected_closed_seals mismatch must invalidate"
    );
    let mut right_closed = insp.clone();
    apply_expected_closed_seals(&mut right_closed, &insp.closed_seals);
    assert!(right_closed.valid, "matching closed seals stay valid");

    // Non-positive receive amounts are refused before they can become huge invoices.
    assert!(engine.create_receive(SYMBOL, 0, None, None).is_err());
    assert!(engine.create_receive(SYMBOL, -5, None, None).is_err());

    // Replaying the same seal set with the same burn hash returns the same build.
    let replay = engine.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[genesis.to_string()],
        std::slice::from_ref(&fee),
        &burn,
    )?;
    assert_eq!(replay.txid, built.txid);

    // Replaying with a different burn hash is refused (the recorded tx is bound to another burn).
    let err = engine
        .build_withdrawal_with_commitment(
            SYMBOL,
            40_000_000,
            &inv,
            &tss_addr,
            FEE_RATE,
            &[genesis.to_string()],
            std::slice::from_ref(&fee),
            &[0x43u8; 32],
        )
        .expect_err("a different burn hash must not replay the recorded payment");
    assert!(
        format!("{err:#}").contains("commitment"),
        "unexpected error: {err:#}"
    );
    Ok(())
}

/// Sign every input as P2WPKH with the TSS secret (stands in for the CGGMP group).
fn sign_psbt(psbt: &Psbt, secret: &[u8; 32]) -> Result<Psbt> {
    let secp = bitcoin::secp256k1::Secp256k1::new();
    let sk = bitcoin::secp256k1::SecretKey::from_slice(secret)?;
    let pk = bitcoin::secp256k1::PublicKey::from_secret_key(&secp, &sk);
    let mut psbt = psbt.clone();
    for i in 0..psbt.inputs.len() {
        let txout = psbt.inputs[i]
            .witness_utxo
            .clone()
            .ok_or_else(|| anyhow!("input {i}: no witness_utxo"))?;
        let mut cache = SighashCache::new(&psbt.unsigned_tx);
        let sh = cache.p2wpkh_signature_hash(
            i,
            &txout.script_pubkey,
            txout.value,
            EcdsaSighashType::All,
        )?;
        let msg = bitcoin::secp256k1::Message::from(sh);
        let sig = secp.sign_ecdsa(&msg, &sk);
        let btc_sig = bitcoin::ecdsa::Signature::sighash_all(sig);
        psbt.inputs[i]
            .partial_sigs
            .insert(bitcoin::PublicKey::new(pk), btc_sig);
        let mut w = Witness::new();
        w.push(btc_sig.to_vec());
        w.push(pk.serialize());
        psbt.inputs[i].final_script_witness = Some(w);
        psbt.inputs[i].final_script_sig = Some(ScriptBuf::new());
    }
    Ok(psbt)
}

/// Finalizing a withdrawal clears its request-index entry (it is no longer a pending build),
/// persists the terminal burn-hash mapping, and a stale index entry left by an older build is
/// removed by an idempotent re-finalize. Missing archives must report the finalized terminal
/// state, not "pending build" — both via the real terminal mapping and via a legacy stale index
/// entry (a ledger upgraded from before the terminal mapping).
#[test]
fn finalize_clears_withdrawal_request_index_and_rejects_missing_archives_as_finalized() -> Result<()>
{
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (tss_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (genesis_funding, genesis) = funding_tx(&tss_script, 700, 1);
    let (fee_funding, fee_outpoint) = funding_tx(&tss_script, 100_000, 2);
    {
        let mut c = chain.lock().unwrap();
        c.add_tx(genesis_funding);
        c.add_tx(fee_funding);
    }
    let dir = data_dir("withdraw-index-clear");
    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;
    let inv = invoice(&asset.asset_id, 40_000_000)?;
    let tss_addr = tss_addr.to_string();
    let fee = FeeInputCandidate {
        outpoint: fee_outpoint,
        value: 100_000,
        script_pubkey: tss_script.clone(),
    };
    let burn = [0x55u8; 32];
    let burn_key = "55".repeat(32);
    let built = engine.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &burn,
    )?;
    let request_key = engine
        .ledger
        .withdrawal_requests
        .keys()
        .next()
        .expect("build must index the request")
        .clone();
    let stale = engine.ledger.withdrawal_requests[&request_key].clone();
    let signed = sign_psbt(&built.psbt, &TSS_SECRET)?;

    let (txid, _, _) = engine.finalize_withdrawal(&signed)?;
    assert_eq!(txid, built.txid);
    assert!(
        engine.ledger.withdrawal_requests.is_empty(),
        "finalize must remove the request index entry"
    );
    assert_eq!(
        engine
            .ledger
            .finalized_withdrawal_requests
            .get(&burn_key)
            .cloned(),
        Some(txid.to_string()),
        "finalize must persist the terminal mapping for the chain33 burn hash"
    );

    // A retry for the finalized burn replays the exact archived build (idempotent), never
    // re-selects seals; it must not re-populate the request index either.
    let replay = engine.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &burn,
    )?;
    assert_eq!(replay.txid, built.txid);
    assert_eq!(replay.psbt.serialize(), built.psbt.serialize());
    assert!(
        engine.ledger.withdrawal_requests.is_empty(),
        "replaying a finalized build must not re-add a request index entry"
    );

    // Older builds left the index entry behind; an idempotent re-finalize cleans it up.
    engine
        .ledger
        .withdrawal_requests
        .insert(request_key.clone(), stale.clone());
    let (txid2, _, _) = engine.finalize_withdrawal(&signed)?;
    assert_eq!(txid2, txid);
    assert!(
        engine.ledger.withdrawal_requests.is_empty(),
        "idempotent re-finalize must clean a stale index entry"
    );

    // The cleared index and terminal mapping survive a restart.
    drop(engine);
    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    assert!(engine.ledger.withdrawal_requests.is_empty());
    assert_eq!(
        engine
            .ledger
            .finalized_withdrawal_requests
            .get(&burn_key)
            .cloned(),
        Some(txid.to_string()),
        "the terminal mapping must survive a restart"
    );

    // Missing archive with the real terminal mapping: already finalized, not a pending build.
    let archive = engine
        .builds
        .path_for_digest(&key_digest(&stale.seal_set_key));
    std::fs::remove_file(&archive)?;
    let err = engine
        .build_withdrawal_with_commitment(
            SYMBOL,
            40_000_000,
            &inv,
            &tss_addr,
            FEE_RATE,
            &[],
            std::slice::from_ref(&fee),
            &burn,
        )
        .expect_err("a finalized request with no archive must not replay or rebuild");
    let msg = format!("{err:#}");
    assert!(
        msg.contains("already finalized") && !msg.contains("pending build"),
        "unexpected error: {msg}"
    );

    // Legacy ledger upgraded without the terminal mapping: a stale index entry still reports
    // the finalized terminal state, not "pending build".
    engine.ledger.finalized_withdrawal_requests.clear();
    engine.ledger.withdrawal_requests.insert(request_key, stale);
    engine.save()?;
    let err = engine
        .build_withdrawal_with_commitment(
            SYMBOL,
            40_000_000,
            &inv,
            &tss_addr,
            FEE_RATE,
            &[],
            std::slice::from_ref(&fee),
            &burn,
        )
        .expect_err("a finalized request with no archive must not replay or rebuild");
    let msg = format!("{err:#}");
    assert!(
        msg.contains("already finalized") && !msg.contains("pending build"),
        "unexpected error: {msg}"
    );
    Ok(())
}

/// The real finalized state (no manually reinserted request index) must block every retry path
/// that could otherwise build a second payout for the same chain33 burn: empty-input retries,
/// same-seal replays, different-seal replays, and retries after the build archive is pruned.
#[test]
fn finalized_withdrawal_blocks_second_payout_before_and_after_prune() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (tss_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (genesis_funding, genesis) = funding_tx(&tss_script, 700, 11);
    let (fee_funding, fee_outpoint) = funding_tx(&tss_script, 100_000, 12);
    {
        let mut c = chain.lock().unwrap();
        c.add_tx(genesis_funding);
        c.add_tx(fee_funding);
    }
    let dir = data_dir("withdraw-finalized-burn");
    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;
    let inv = invoice(&asset.asset_id, 40_000_000)?;
    let tss_addr = tss_addr.to_string();
    let fee = FeeInputCandidate {
        outpoint: fee_outpoint,
        value: 100_000,
        script_pubkey: tss_script.clone(),
    };
    let burn = [0x66u8; 32];
    let burn_key = "66".repeat(32);
    engine.set_build_retain_confirmations(0);

    let built = engine.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &burn,
    )?;
    let seal_key = engine
        .ledger
        .withdrawal_requests
        .values()
        .next()
        .expect("build must index the request")
        .seal_set_key
        .clone();
    let stale = engine
        .ledger
        .withdrawal_requests
        .values()
        .next()
        .cloned()
        .expect("build must index the request");
    let signed = sign_psbt(&built.psbt, &TSS_SECRET)?;
    chain.lock().unwrap().add_tx(signed.clone().extract_tx()?);
    let (txid, _recipient, change_outpoint) = engine.finalize_withdrawal(&signed)?;
    assert_eq!(txid, built.txid);
    let change_outpoint = change_outpoint.expect("withdrawal leaves RGB change");
    assert_eq!(
        engine
            .ledger
            .finalized_withdrawal_requests
            .get(&burn_key)
            .cloned(),
        Some(txid.to_string())
    );

    // Same-seal explicit replay remains idempotent.
    let same_seal = engine.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        std::slice::from_ref(&seal_key),
        &[],
        &burn,
    )?;
    assert_eq!(same_seal.txid, built.txid);
    assert_eq!(same_seal.psbt.serialize(), built.psbt.serialize());

    // Explicit retry with a different seal set is a terminal error.
    let err = engine
        .build_withdrawal_with_commitment(
            SYMBOL,
            40_000_000,
            &inv,
            &tss_addr,
            FEE_RATE,
            std::slice::from_ref(&change_outpoint),
            &[],
            &burn,
        )
        .expect_err("a different-seal retry after finalize must be rejected");
    let msg = format!("{err:#}");
    assert!(msg.contains("already finalized"), "unexpected error: {msg}");

    // A legacy stale index entry is cleaned up when the archive is pruned, while the terminal
    // mapping (and finalized record) stay behind to block post-prune retries.
    engine
        .ledger
        .withdrawal_requests
        .insert("stale-request".to_string(), stale.clone());
    engine.save()?;
    {
        let mut c = chain.lock().unwrap();
        c.confirmations = 100;
        c.spend(genesis);
        c.spend(fee_outpoint);
    }
    engine.sync()?;
    assert_eq!(engine.prune_build_archives()?, 1);
    assert!(
        engine.ledger.withdrawal_requests.is_empty(),
        "pruning the archive must drop stale request-index entries"
    );
    assert_eq!(
        engine
            .ledger
            .finalized_withdrawal_requests
            .get(&burn_key)
            .cloned(),
        Some(txid.to_string()),
        "pruning must never drop the terminal burn mapping"
    );

    // After prune: both retry shapes return the finalized terminal error (with the prune reason)
    // instead of selecting new seals / rebuilding.
    for input_seals in [Vec::<String>::new(), vec![seal_key]] {
        let err = engine
            .build_withdrawal_with_commitment(
                SYMBOL,
                40_000_000,
                &inv,
                &tss_addr,
                FEE_RATE,
                &input_seals,
                &[],
                &burn,
            )
            .expect_err("a pruned finalized build must fail as already finalized");
        let msg = format!("{err:#}");
        assert!(
            msg.contains("already finalized")
                && msg.contains("was pruned")
                && msg.contains(&txid.to_string())
                && !msg.contains("pending build"),
            "unexpected error: {msg}"
        );
    }
    let err = engine
        .build_withdrawal_with_commitment(
            SYMBOL,
            40_000_000,
            &inv,
            &tss_addr,
            FEE_RATE,
            &[change_outpoint],
            &[],
            &burn,
        )
        .expect_err("a different-seal retry after prune must be rejected");
    assert!(
        format!("{err:#}").contains("already finalized"),
        "unexpected error: {err:#}"
    );

    // The terminal guard survives a restart.
    drop(engine);
    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    assert_eq!(
        engine
            .ledger
            .finalized_withdrawal_requests
            .get(&burn_key)
            .cloned(),
        Some(txid.to_string())
    );
    let err = engine
        .build_withdrawal_with_commitment(
            SYMBOL,
            40_000_000,
            &inv,
            &tss_addr,
            FEE_RATE,
            &[],
            &[],
            &burn,
        )
        .expect_err("the finalized terminal guard must survive a restart");
    assert!(
        format!("{err:#}").contains("already finalized"),
        "unexpected error: {err:#}"
    );
    Ok(())
}

/// A ledger write failure during finalize must roll back both the Stock merge and the ledger
/// changes, leaving the withdrawal retryable with the same signed PSBT.
#[test]
fn finalize_withdrawal_rolls_back_when_ledger_save_fails() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (tss_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (genesis_funding, genesis) = funding_tx(&tss_script, 700, 1);
    let (fee_funding, fee_outpoint) = funding_tx(&tss_script, 100_000, 2);
    {
        let mut c = chain.lock().unwrap();
        c.add_tx(genesis_funding);
        c.add_tx(fee_funding);
    }
    let dir = data_dir("withdraw-save-fail");
    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;
    let inv = invoice(&asset.asset_id, 40_000_000)?;
    let tss_addr = tss_addr.to_string();
    let fee = FeeInputCandidate {
        outpoint: fee_outpoint,
        value: 100_000,
        script_pubkey: tss_script.clone(),
    };
    let built = engine.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &[0x99u8; 32],
    )?;
    let signed = sign_psbt(&built.psbt, &TSS_SECRET)?;
    let tx = signed.clone().extract_tx()?;
    let txid = tx.compute_txid();
    let txid_str = txid.to_string();
    let change_vout = built.change_vout.expect("withdrawal leaves RGB change");
    let change_outpoint = format!("{txid}:{change_vout}");
    let contract_id = ContractId::from_str(&asset.asset_id)?;

    let blocker = dir.join("ledger.json.tmp");
    std::fs::create_dir(&blocker)?;
    let err = engine
        .finalize_withdrawal(&signed)
        .expect_err("a failed ledger save must fail finalize");
    assert!(
        format!("{err:#}").contains("ledger.json.tmp"),
        "unexpected error: {err:#}"
    );

    assert_eq!(
        engine.ledger.seal(&genesis.to_string()).map(|s| s.status),
        Some(SealStatus::Minted),
        "failed finalize must not consume the input seal"
    );
    assert!(engine.ledger.is_seal_reserved(&genesis.to_string()));
    assert_eq!(
        engine
            .ledger
            .pending_seal_reservations
            .get(&genesis.to_string())
            .map(String::as_str),
        Some(txid_str.as_str())
    );
    assert!(!engine.ledger.finalized_withdrawals.contains_key(&txid_str));
    assert!(!engine.ledger.seals.contains_key(&change_outpoint));

    let assignments = engine.stock()?.contract_assignments_for(
        contract_id,
        [bitcoin::OutPoint {
            txid,
            vout: change_vout,
        }],
    )?;
    let count: usize = assignments.values().map(|m| m.len()).sum();
    assert_eq!(
        count, 0,
        "failed finalize must roll back the Stock merge at {change_outpoint}"
    );

    std::fs::remove_dir(&blocker)?;
    let (retry_txid, recipient, change) = engine.finalize_withdrawal(&signed)?;
    assert_eq!(retry_txid.to_string(), txid_str);
    assert_eq!(recipient, format!("{txid}:1"));
    assert_eq!(change, Some(change_outpoint.clone()));
    assert_eq!(
        engine.ledger.seal(&genesis.to_string()).map(|s| s.status),
        Some(SealStatus::Consumed)
    );
    assert!(!engine.ledger.is_seal_reserved(&genesis.to_string()));
    assert!(engine.ledger.finalized_withdrawals.contains_key(&txid_str));
    assert_eq!(
        engine.ledger.seal(&change_outpoint).map(|s| s.status),
        Some(SealStatus::PendingMint)
    );
    let assignments = engine.stock()?.contract_assignments_for(
        contract_id,
        [bitcoin::OutPoint {
            txid,
            vout: change_vout,
        }],
    )?;
    let count: usize = assignments.values().map(|m| m.len()).sum();
    assert!(
        count > 0,
        "retried finalize must merge the transition into the Stock"
    );
    Ok(())
}

/// A failed restore inside rollback must fail closed: the engine is poisoned, the ledger is
/// unchanged, and every later stock-using operation — including a retry — is refused instead of
/// running on an empty placeholder Stock.
#[test]
fn finalize_withdrawal_rollback_restore_failure_poisons_engine() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (tss_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (genesis_funding, genesis) = funding_tx(&tss_script, 700, 1);
    let (fee_funding, fee_outpoint) = funding_tx(&tss_script, 100_000, 2);
    {
        let mut c = chain.lock().unwrap();
        c.add_tx(genesis_funding);
        c.add_tx(fee_funding);
    }
    let dir = data_dir("withdraw-save-fail-restore");
    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;
    let inv = invoice(&asset.asset_id, 40_000_000)?;
    let tss_addr = tss_addr.to_string();
    let fee = FeeInputCandidate {
        outpoint: fee_outpoint,
        value: 100_000,
        script_pubkey: tss_script.clone(),
    };
    let built = engine.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &[0x99u8; 32],
    )?;
    let signed = sign_psbt(&built.psbt, &TSS_SECRET)?;
    let txid_str = signed.clone().extract_tx()?.compute_txid().to_string();

    let blocker = dir.join("ledger.json.tmp");
    std::fs::create_dir(&blocker)?;
    engine.fail_next_rollback_for_test(RollbackFailurePhase::Restore);
    let err = engine
        .finalize_withdrawal(&signed)
        .expect_err("a failed restore during rollback must fail finalize");
    let msg = format!("{err:#}");
    assert!(
        msg.contains("ledger.json.tmp")
            && msg.contains("restore RGB stock snapshot failed")
            && msg.contains("poisoned"),
        "unexpected error: {msg}"
    );

    assert!(engine.is_stock_poisoned());
    assert!(
        engine.stock().is_err(),
        "a poisoned engine must not expose its stock"
    );
    assert_eq!(
        engine.ledger.seal(&genesis.to_string()).map(|s| s.status),
        Some(SealStatus::Minted),
        "failed finalize must not consume the input seal"
    );
    assert!(engine.ledger.is_seal_reserved(&genesis.to_string()));
    assert!(!engine.ledger.finalized_withdrawals.contains_key(&txid_str));

    std::fs::remove_dir(&blocker)?;
    for err in [
        engine
            .finalize_withdrawal(&signed)
            .expect_err("retrying finalize on a poisoned engine must be refused"),
        engine
            .create_receive(SYMBOL, 1_000, None, None)
            .expect_err("create_receive on a poisoned engine must be refused"),
        engine
            .save()
            .expect_err("ledger save on a poisoned engine must be refused"),
    ] {
        let msg = format!("{err:#}");
        assert!(
            msg.contains("RGB stock is unavailable")
                && msg.contains("poisoned")
                && msg.contains("Restart"),
            "unexpected poisoned error: {msg}"
        );
    }
    Ok(())
}

/// The RPC boundary rejects a withdrawal build whose `chain33_tx_hash` is not exactly 32 bytes
/// (empty or too-short included), so a local caller cannot omit the burn hash and bypass the
/// terminal guard.
#[tokio::test]
async fn rpc_build_withdrawal_rejects_missing_or_short_burn_hash() -> Result<()> {
    let (rpc, _chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let engine = open_engine(&data_dir("withdraw-rpc-bad-hash"), &rpc, &tss_pubkey)?;
    let service = RgbSidecarService::new(engine);
    for hash in [vec![], vec![0x11u8; 31], vec![0x11u8; 33]] {
        let err = service
            .build_withdrawal(tonic::Request::new(BuildWithdrawalRequest {
                asset_symbol: SYMBOL.to_string(),
                amount: 1_000,
                chain33_tx_hash: hash,
                ..Default::default()
            }))
            .await
            .expect_err("malformed chain33_tx_hash must be INVALID_ARGUMENT");
        assert_eq!(err.code(), tonic::Code::InvalidArgument);
        assert!(
            err.message().contains("32 bytes"),
            "unexpected error: {err:?}"
        );
    }
    Ok(())
}

/// A real pre-fix ledger shape: a finalized withdrawal with its build archive but no request
/// index and no terminal burn mapping. `RgbEngine::open` must backfill the mapping from the
/// archived commitment and persist it, after which retries replay or fail terminally.
#[test]
fn legacy_finalized_ledger_without_burn_mapping_is_backfilled_at_open() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (tss_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (genesis_funding, genesis) = funding_tx(&tss_script, 700, 41);
    let (fee_funding, fee_outpoint) = funding_tx(&tss_script, 100_000, 42);
    {
        let mut c = chain.lock().unwrap();
        c.add_tx(genesis_funding);
        c.add_tx(fee_funding);
    }
    let dir = data_dir("legacy-finalized-backfill");
    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;
    let inv = invoice(&asset.asset_id, 40_000_000)?;
    let tss_addr = tss_addr.to_string();
    let fee = FeeInputCandidate {
        outpoint: fee_outpoint,
        value: 100_000,
        script_pubkey: tss_script.clone(),
    };
    let burn = [0x77u8; 32];
    let burn_key = "77".repeat(32);
    let built = engine.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &burn,
    )?;
    let signed = sign_psbt(&built.psbt, &TSS_SECRET)?;
    let (txid, _recipient, change_outpoint) = engine.finalize_withdrawal(&signed)?;
    let txid = txid.to_string();

    // Simulate a pre-fix ledger: no terminal mapping and no request index, only the finalized
    // record plus its build archive.
    engine.ledger.finalized_withdrawal_requests.clear();
    engine.ledger.withdrawal_requests.clear();
    engine.save()?;
    drop(engine);

    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    assert_eq!(
        engine
            .ledger
            .finalized_withdrawal_requests
            .get(&burn_key)
            .cloned(),
        Some(txid.clone()),
        "open must backfill the terminal burn mapping from the archived commitment"
    );

    // Empty-`input_seals` retry replays the finalized archived build (idempotent, no new payout).
    let replay = engine.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &burn,
    )?;
    assert_eq!(replay.txid.to_string(), txid);
    assert_eq!(replay.psbt.serialize(), built.psbt.serialize());

    // Explicit retry over a different seal set is rejected terminally.
    let err = engine
        .build_withdrawal_with_commitment(
            SYMBOL,
            40_000_000,
            &inv,
            &tss_addr,
            FEE_RATE,
            &[change_outpoint
                .clone()
                .expect("withdrawal leaves RGB change")],
            &[],
            &burn,
        )
        .expect_err("a different-seal retry must be rejected as already finalized");
    assert!(
        format!("{err:#}").contains("already finalized"),
        "unexpected error: {err:#}"
    );
    assert!(!engine.ledger.withdrawal_requests.contains_key(&burn_key));

    // The backfilled mapping survives another restart.
    drop(engine);
    let engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    assert_eq!(
        engine
            .ledger
            .finalized_withdrawal_requests
            .get(&burn_key)
            .cloned(),
        Some(txid),
        "the backfilled mapping must be persisted"
    );
    Ok(())
}

/// A pre-fix finalized entry whose archive is missing, pruned or corrupt cannot be backfilled;
/// open must still succeed (leaving it unmapped), while withdrawal builds fail closed so no
/// second payout can be built.
#[test]
fn legacy_finalized_entry_with_missing_pruned_or_corrupt_archive_opens_unmapped_and_blocks_builds(
) -> Result<()> {
    for mode in ["missing", "pruned", "corrupt"] {
        let (rpc, chain) = start_mock_btcd();
        let tss_pubkey = pubkey_hex(&TSS_SECRET);
        let (tss_addr, tss_script) = p2wpkh(&TSS_SECRET);
        let (genesis_funding, genesis) = funding_tx(&tss_script, 700, 51);
        let (fee_funding, fee_outpoint) = funding_tx(&tss_script, 100_000, 52);
        {
            let mut c = chain.lock().unwrap();
            c.add_tx(genesis_funding);
            c.add_tx(fee_funding);
        }
        let dir = data_dir(&format!("legacy-finalized-{mode}"));
        let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
        let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;
        let inv = invoice(&asset.asset_id, 40_000_000)?;
        let tss_addr = tss_addr.to_string();
        let fee = FeeInputCandidate {
            outpoint: fee_outpoint,
            value: 100_000,
            script_pubkey: tss_script.clone(),
        };
        let burn = [0x78u8; 32];
        let built = engine.build_withdrawal_with_commitment(
            SYMBOL,
            40_000_000,
            &inv,
            &tss_addr,
            FEE_RATE,
            &[],
            std::slice::from_ref(&fee),
            &burn,
        )?;
        let signed = sign_psbt(&built.psbt, &TSS_SECRET)?;
        let (txid, _, _) = engine.finalize_withdrawal(&signed)?;
        let txid = txid.to_string();
        let digest = engine
            .ledger
            .finalized_withdrawals
            .get(&txid)
            .and_then(|f| f.seal_set_digest.clone())
            .expect("finalized record must point at its archive");
        let archive = engine.builds.path_for_digest(&digest);
        match mode {
            "pruned" => {
                assert!(engine.builds.prune_by_digest(
                    &digest,
                    Pruned {
                        btc_height: 100,
                        confirm_height: 100,
                        reason: "test prune".to_string(),
                    }
                )?);
            }
            "corrupt" => std::fs::write(&archive, b"not a build archive")?,
            _ => std::fs::remove_file(&archive)?,
        }
        engine.ledger.finalized_withdrawal_requests.clear();
        engine.save()?;
        drop(engine);

        let mut engine = open_engine(&dir, &rpc, &tss_pubkey).map_err(|e| {
            anyhow::anyhow!("open must not fail on an unbackfillable legacy entry ({mode}): {e:#}")
        })?;
        assert!(
            engine.ledger.finalized_withdrawal_requests.is_empty(),
            "{mode}: the entry must stay unmapped"
        );
        assert!(
            engine.ledger.has_unmapped_finalized_withdrawals(),
            "{mode}: the unmapped guard must see the entry"
        );
        let err = engine
            .build_withdrawal_with_commitment(
                SYMBOL,
                40_000_000,
                &inv,
                &tss_addr,
                FEE_RATE,
                &[],
                std::slice::from_ref(&fee),
                &burn,
            )
            .expect_err("an unmapped finalized entry must block withdrawal builds");
        let msg = format!("{err:#}");
        assert!(
            msg.contains("already finalized") && msg.contains("without a chain33 burn mapping"),
            "{mode}: unexpected build error: {msg}"
        );
    }
    Ok(())
}

/// A conflicting pre-existing burn mapping must not abort startup either: the conflicting
/// entry stays unmapped and withdrawal builds fail closed.
#[test]
fn legacy_finalized_mapping_conflict_opens_unmapped_and_blocks_builds() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (tss_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (genesis_funding, genesis) = funding_tx(&tss_script, 700, 71);
    let (fee_funding, fee_outpoint) = funding_tx(&tss_script, 100_000, 72);
    {
        let mut c = chain.lock().unwrap();
        c.add_tx(genesis_funding);
        c.add_tx(fee_funding);
    }
    let dir = data_dir("legacy-finalized-conflict");
    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;
    let inv = invoice(&asset.asset_id, 40_000_000)?;
    let tss_addr = tss_addr.to_string();
    let fee = FeeInputCandidate {
        outpoint: fee_outpoint,
        value: 100_000,
        script_pubkey: tss_script.clone(),
    };
    let burn = [0x7au8; 32];
    let burn_key = "7a".repeat(32);
    let built = engine.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &burn,
    )?;
    let signed = sign_psbt(&built.psbt, &TSS_SECRET)?;
    engine.finalize_withdrawal(&signed)?;
    engine.ledger.finalized_withdrawal_requests.clear();
    engine
        .ledger
        .finalized_withdrawal_requests
        .insert(burn_key.clone(), "ab".repeat(32));
    engine.save()?;
    drop(engine);

    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    assert_eq!(
        engine
            .ledger
            .finalized_withdrawal_requests
            .get(&burn_key)
            .cloned(),
        Some("ab".repeat(32)),
        "the pre-existing conflicting mapping must not be overwritten"
    );
    assert!(engine.ledger.has_unmapped_finalized_withdrawals());
    let err = engine
        .build_withdrawal_with_commitment(
            SYMBOL,
            40_000_000,
            &inv,
            &tss_addr,
            FEE_RATE,
            &[],
            std::slice::from_ref(&fee),
            &burn,
        )
        .expect_err("a conflicting mapping must still fail closed");
    let msg = format!("{err:#}");
    assert!(msg.contains("already finalized"), "unexpected error: {msg}");
    Ok(())
}

/// A finalized archive whose transaction carries no burn commitment cannot be mapped either;
/// open succeeds with the entry left unmapped, and withdrawal builds fail closed.
#[test]
fn legacy_finalized_entry_without_commitment_opens_unmapped_and_blocks_builds() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (tss_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (genesis_funding, genesis) = funding_tx(&tss_script, 700, 61);
    let (fee_funding, fee_outpoint) = funding_tx(&tss_script, 100_000, 62);
    {
        let mut c = chain.lock().unwrap();
        c.add_tx(genesis_funding);
        c.add_tx(fee_funding);
    }
    let dir = data_dir("legacy-finalized-no-commitment");
    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;
    let inv = invoice(&asset.asset_id, 40_000_000)?;
    let tss_addr = tss_addr.to_string();
    let fee = FeeInputCandidate {
        outpoint: fee_outpoint,
        value: 100_000,
        script_pubkey: tss_script.clone(),
    };
    let burn = [0x79u8; 32];
    let built = engine.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &burn,
    )?;
    let seal_key = engine
        .ledger
        .withdrawal_requests
        .values()
        .next()
        .expect("build must index the request")
        .seal_set_key
        .clone();
    let signed = sign_psbt(&built.psbt, &TSS_SECRET)?;
    let (old_txid, _, _) = engine.finalize_withdrawal(&signed)?;
    let old_txid = old_txid.to_string();

    // Replace the archived build with one whose unsigned tx has no OP_RETURN commitment, then
    // retarget the finalized record to that txid so the archive is self-consistent except for
    // the missing commitment.
    let mut commitment_less = built.psbt.clone();
    commitment_less
        .unsigned_tx
        .output
        .retain(|o| !o.script_pubkey.is_op_return());
    let new_txid = commitment_less.unsigned_tx.compute_txid().to_string();
    let mut rec = engine
        .builds
        .get(&seal_key)?
        .expect("archive must exist for the pending/finalized build");
    rec.txid = new_txid.clone();
    rec.psbt_hex = to_hex(&commitment_less.serialize());
    engine.builds.remove(&seal_key)?;
    engine.builds.put(&seal_key, &rec)?;
    let old_fin = engine
        .ledger
        .finalized_withdrawals
        .remove(&old_txid)
        .expect("finalized record must exist");
    engine
        .ledger
        .finalized_withdrawals
        .insert(new_txid.clone(), old_fin);
    engine.ledger.finalized_withdrawal_requests.clear();
    engine.ledger.withdrawal_requests.clear();
    engine.save()?;
    drop(engine);

    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    assert!(engine.ledger.finalized_withdrawal_requests.is_empty());
    assert!(engine.ledger.has_unmapped_finalized_withdrawals());
    let err = engine
        .build_withdrawal_with_commitment(
            SYMBOL,
            40_000_000,
            &inv,
            &tss_addr,
            FEE_RATE,
            &[],
            std::slice::from_ref(&fee),
            &burn,
        )
        .expect_err("a commitment-less unmapped finalized entry must block withdrawal builds");
    let msg = format!("{err:#}");
    assert!(
        msg.contains("already finalized") && msg.contains("without a chain33 burn mapping"),
        "unexpected build error: {msg}"
    );
    Ok(())
}
