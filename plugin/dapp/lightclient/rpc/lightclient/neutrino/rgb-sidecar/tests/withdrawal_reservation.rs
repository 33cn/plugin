//! B1: a built-but-unfinalized withdrawal reserves its RGB seals.
//!
//! Two different pending builds must never select the same seal; abandoning a pending entry
//! releases its reservations. (Archive overwrite refusal is covered by `build_store`'s
//! `put_refuses_to_overwrite_with_a_different_build`; idempotent replay by
//! `withdrawal_replay`.)

mod common;

use anyhow::Result;
use bitcoin::OutPoint;
use common::{data_dir, funding_tx, open_engine, p2wpkh, pubkey_hex, start_mock_btcd};
use rgb_sidecar::engine::{FeeInputCandidate, RgbEngine};
use rgb_sidecar::invoice::build_address_invoice;
use rgb_sidecar::pb::rgb_sidecar_server::RgbSidecar;
use rgb_sidecar::pb::AbandonWithdrawalRequest;
use rgb_sidecar::service::RgbSidecarService;
use rgb_sidecar::SealStatus;
use rgbstd::contract::IssuerWrapper;
use schemata::InflatableFungibleAsset;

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
    let first = engine.build_withdrawal(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
    )?;
    assert!(engine.ledger.is_seal_reserved(&genesis.to_string()));
    assert_eq!(first.used_fee_inputs, vec![fee_outpoint.to_string()]);

    // A second build with no input_seals must not pick the reserved seal.
    let err = engine
        .build_withdrawal(
            SYMBOL,
            40_000_000,
            &inv,
            &tss_addr,
            FEE_RATE,
            &[],
            std::slice::from_ref(&fee),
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
    let rebuilt = engine.build_withdrawal(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
    )?;
    assert_ne!(rebuilt.txid, first.txid);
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
    let first = engine.build_withdrawal(
        SYMBOL,
        1_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
    )?;
    let second = engine.build_withdrawal(
        SYMBOL,
        1_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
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
    let built = engine.build_withdrawal(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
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
    let rebuilt = engine.build_withdrawal(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
    )?;
    assert_ne!(rebuilt.txid, first_txid);
    Ok(())
}
