//! S7: the consignment settlement crash window. `provide_consignment` persists a pending
//! settlement before `Stock::accept_transfer`; on restart recovery checks whether the Stock
//! actually accepted the transfer and finishes or discards the ledger updates accordingly.

mod common;

use anyhow::Result;
use bitcoin::{OutPoint, ScriptBuf};
use common::{data_dir, funding_tx, open_engine, p2wpkh, pubkey_hex, start_mock_btcd};
use rgb_sidecar::engine::RgbEngine;
use rgb_sidecar::SealStatus;
use std::sync::{Arc, Mutex};

const TSS_SECRET: [u8; 32] = [0x11; 32];
const SYMBOL: &str = "USDT";
const ISSUED: i64 = 100_000_000;
const RECIPIENT_BTC: u64 = 546;
const FEE_RATE: u64 = 2;

struct Fixture {
    engine: RgbEngine,
    rpc: String,
    dir: std::path::PathBuf,
    tss_pubkey: String,
    chain: Arc<Mutex<common::MockChain>>,
    tss_script: ScriptBuf,
    genesis: OutPoint,
}

fn fixture(name: &str) -> Result<Fixture> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (genesis_funding, genesis) = funding_tx(&tss_script, 200_000, 1);
    let (fee_funding, _) = funding_tx(&tss_script, 100_000, 2);
    {
        let mut c = chain.lock().unwrap();
        c.add_tx(genesis_funding);
        c.add_tx(fee_funding);
    }
    let dir = data_dir(name);
    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;
    Ok(Fixture {
        engine,
        rpc,
        dir,
        tss_pubkey,
        chain,
        tss_script,
        genesis,
    })
}

/// Build and publish a deposit consignment without settling it.
fn draft_deposit(f: &mut Fixture, amount: i64) -> Result<(Vec<u8>, String, bitcoin::Txid)> {
    let created = f.engine.create_receive(SYMBOL, amount, None, None)?;
    let pay = f.engine.build_transfer(
        SYMBOL,
        &[f.genesis],
        &created.invoice,
        &f.tss_script,
        FEE_RATE,
        RECIPIENT_BTC,
    )?;
    let tx = pay.psbt.unsigned_tx.clone();
    {
        let mut chain = f.chain.lock().unwrap();
        chain.add_tx(tx.clone());
        for txin in &tx.input {
            chain.spend(txin.previous_output);
        }
    }
    Ok((pay.consignment, created.receive_id, pay.txid))
}

#[test]
fn crash_after_accept_recovers_spent_opouts_and_settlement() -> Result<()> {
    let mut f = fixture("recovery-after-accept")?;
    let (consignment, receive_id, txid) = draft_deposit(&mut f, 1_000_000)?;

    // Simulate the crash: the Stock accepted, the final ledger save never happened.
    let err = f
        .engine
        .provide_consignment_fail_after_accept_for_test(&consignment, Some(&receive_id))
        .expect_err("injected crash after accept");
    assert!(format!("{err:#}").contains("after accept_transfer"));
    assert_eq!(
        f.engine
            .ledger
            .receive(&receive_id)
            .map(|r| r.status.as_str()),
        Some("waiting-counterparty"),
        "pre-crash ledger still has the old receive status"
    );
    assert!(
        !f.engine.ledger.pending_settlements.is_empty(),
        "pending settlement must be persisted before accept"
    );

    // Restart: recovery sees the Stock assignment, applies ledger updates and marks opouts spent.
    drop(f.engine);
    let mut engine = open_engine(&f.dir, &f.rpc, &f.tss_pubkey)?;
    assert!(engine.ledger.pending_settlements.is_empty());
    let rec = engine
        .ledger
        .receive(&receive_id)
        .expect("receive retained")
        .clone();
    assert_eq!(rec.status, "settled");
    assert_eq!(rec.settled_amount, 1_000_000);
    assert_eq!(rec.txid, txid.to_string());
    assert!(
        !engine.ledger.spent_opouts.is_empty(),
        "recovery must restore the spent-opout single-use marks"
    );
    assert_eq!(
        engine.ledger.seal(&format!("{txid}:1")).map(|s| s.status),
        Some(SealStatus::PendingMint),
        "recipient seal must be recorded by recovery"
    );

    // The same terminal spend cannot settle a second receive after recovery.
    let created2 = engine.create_receive(SYMBOL, 1_000_000, None, None)?;
    let err = engine
        .provide_consignment(&consignment, Some(&created2.receive_id))
        .expect_err("a recovered spend must still be single-use");
    assert!(
        format!("{err:#}").contains("already spent"),
        "unexpected error: {err:#}"
    );
    Ok(())
}

#[test]
fn crash_before_accept_discards_pending_and_allows_retry() -> Result<()> {
    let mut f = fixture("recovery-before-accept")?;
    let (consignment, receive_id, _txid) = draft_deposit(&mut f, 2_000_000)?;

    let err = f
        .engine
        .provide_consignment_fail_before_accept_for_test(&consignment, Some(&receive_id))
        .expect_err("injected crash before accept");
    assert!(format!("{err:#}").contains("before accept_transfer"));
    assert!(!f.engine.ledger.pending_settlements.is_empty());

    drop(f.engine);
    let mut engine = open_engine(&f.dir, &f.rpc, &f.tss_pubkey)?;
    assert!(engine.ledger.pending_settlements.is_empty());
    assert_eq!(
        engine.ledger.receive(&receive_id).map(|r| r.status.clone()),
        Some("waiting-counterparty".to_string()),
        "an unaccepted pending settlement must leave the receive pending"
    );
    assert!(engine.ledger.spent_opouts.is_empty());

    // The delivery retries cleanly after recovery.
    let rec = engine.provide_consignment(&consignment, Some(&receive_id))?;
    assert_eq!(rec.status, "settled");
    assert_eq!(rec.settled_amount, 2_000_000);
    assert!(!engine.ledger.spent_opouts.is_empty());
    Ok(())
}
