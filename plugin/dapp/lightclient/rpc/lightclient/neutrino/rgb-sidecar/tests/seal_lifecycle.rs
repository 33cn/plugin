//! Seal lifecycle and consignment-anchor regression tests:
//! * `PendingMint -> Minted` requires confirmation (0-conf never promotes);
//! * `CreateReceive.min_confirmations` is honoured per seal;
//! * a `gettxout` error never demotes a `Minted` seal to `Consumed`;
//! * a consignment whose anchor is only in the mempool does not settle and is reported retryable.

mod common;

use std::sync::Arc;

use anyhow::Result;
use bitcoin::{OutPoint, ScriptBuf};
use common::{data_dir, funding_tx, open_engine, p2wpkh, pubkey_hex, start_mock_btcd, MockChain};
use rgb_sidecar::engine::{AnchorPending, RgbEngine};
use rgb_sidecar::SealStatus;
use serde_json::json;
use std::sync::Mutex;

const TSS_SECRET: [u8; 32] = [0x11; 32];
const SYMBOL: &str = "USDT";
const ISSUED: i64 = 100_000_000;
const FEE_RATE: u64 = 2;
const RECIPIENT_BTC: u64 = 546;

struct Harness {
    engine: RgbEngine,
    chain: Arc<Mutex<MockChain>>,
    tss_script: ScriptBuf,
    genesis: OutPoint,
}

fn harness(name: &str) -> Result<Harness> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (genesis_funding, genesis) = funding_tx(&tss_script, 200_000, 1);
    // A second, non-seal main-pool UTXO so the wallet view is non-empty even if a seal vanishes.
    let (fee_funding, _fee) = funding_tx(&tss_script, 50_000, 2);
    {
        let mut c = chain.lock().unwrap();
        c.add_tx(genesis_funding);
        c.add_tx(fee_funding);
    }
    let mut engine = open_engine(&data_dir(name), &rpc, &tss_pubkey)?;
    engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;
    Ok(Harness {
        engine,
        chain,
        tss_script,
        genesis,
    })
}

/// Build a deposit from `input` and publish its carrier tx (not yet necessarily confirmed).
fn deposit_pending(
    h: &mut Harness,
    input: OutPoint,
    amount: i64,
    min_confirmations: u32,
) -> Result<(OutPoint, OutPoint)> {
    let created = h.engine.create_receive_with_min_confirmations(
        SYMBOL,
        amount,
        None,
        None,
        min_confirmations,
    )?;
    let pay = h.engine.build_transfer(
        SYMBOL,
        &[input],
        &created.invoice,
        &h.tss_script,
        FEE_RATE,
        RECIPIENT_BTC,
    )?;
    {
        let mut c = h.chain.lock().unwrap();
        c.add_tx(pay.psbt.unsigned_tx.clone());
        for txin in &pay.psbt.unsigned_tx.input {
            c.spend(txin.previous_output);
        }
    }
    h.engine
        .provide_consignment(&pay.consignment, Some(&created.receive_id))?;
    let recipient = OutPoint {
        txid: pay.txid,
        vout: pay.recipient_vout,
    };
    let change = OutPoint {
        txid: pay.txid,
        vout: pay.change_vout.expect("deposit leaves change"),
    };
    Ok((recipient, change))
}

fn status_of(h: &Harness, outpoint: OutPoint) -> Option<SealStatus> {
    h.engine
        .ledger
        .seal(&outpoint.to_string())
        .map(|s| s.status)
}

#[test]
fn zero_conf_does_not_promote_and_confirmation_does() -> Result<()> {
    let mut h = harness("lifecycle-zero-conf")?;
    h.chain.lock().unwrap().confirmations = 1;
    let genesis = h.genesis;
    let (recipient, _change) = deposit_pending(&mut h, genesis, 1_000, 0)?;

    // The seal was recorded PendingMint; with the wallet seeing 0 confirmations, sync must not
    // promote it (a mempool seal is not spendable yet).
    {
        let mut c = h.chain.lock().unwrap();
        c.confirmations = 0;
    }
    h.engine.sync()?;
    assert_eq!(status_of(&h, recipient), Some(SealStatus::PendingMint));

    // One confirmation promotes it when min_confirmations is 0.
    h.chain.lock().unwrap().confirmations = 1;
    h.engine.sync()?;
    assert_eq!(status_of(&h, recipient), Some(SealStatus::Minted));
    Ok(())
}

#[test]
fn min_confirmations_from_create_receive_is_honoured() -> Result<()> {
    let mut h = harness("lifecycle-min-conf")?;
    h.chain.lock().unwrap().confirmations = 2;
    let genesis = h.genesis;
    let (recipient, _change) = deposit_pending(&mut h, genesis, 1_000, 6)?;
    let seal = h
        .engine
        .ledger
        .seal(&recipient.to_string())
        .expect("recipient seal recorded");
    assert_eq!(
        seal.min_confirmations, 6,
        "threshold carried from CreateReceive"
    );

    h.engine.sync()?;
    assert_eq!(
        status_of(&h, recipient),
        Some(SealStatus::PendingMint),
        "2 confirmations is below min_confirmations=6"
    );

    h.chain.lock().unwrap().confirmations = 5;
    h.engine.sync()?;
    assert_eq!(status_of(&h, recipient), Some(SealStatus::PendingMint));

    h.chain.lock().unwrap().confirmations = 6;
    h.engine.sync()?;
    assert_eq!(status_of(&h, recipient), Some(SealStatus::Minted));
    Ok(())
}

#[test]
fn gettxout_error_does_not_demote_a_minted_seal() -> Result<()> {
    let mut h = harness("lifecycle-gettxout-error")?;
    h.chain.lock().unwrap().confirmations = 10;
    let genesis = h.genesis;
    let (recipient, _change) = deposit_pending(&mut h, genesis, 1_000, 0)?;
    h.engine.sync()?;
    assert_eq!(status_of(&h, recipient), Some(SealStatus::Minted));

    // The seal is spent on the mock chain, but the node errors on gettxout for it while another
    // live UTXO keeps the wallet view non-empty. The incomplete view must not retire the seal.
    {
        let mut c = h.chain.lock().unwrap();
        c.spend(recipient);
        c.fail_txout = Some(recipient);
    }
    h.engine.sync()?;
    assert_eq!(
        status_of(&h, recipient),
        Some(SealStatus::Minted),
        "a gettxout error must not be read as 'spent'"
    );

    // Once the node answers again (genuine null = spent), demotion proceeds.
    h.chain.lock().unwrap().fail_txout = None;
    h.engine.sync()?;
    assert_eq!(status_of(&h, recipient), Some(SealStatus::Consumed));
    Ok(())
}

#[test]
fn malformed_search_result_does_not_demote_a_minted_seal() -> Result<()> {
    let mut h = harness("lifecycle-malformed-search")?;
    h.chain.lock().unwrap().confirmations = 10;
    let genesis = h.genesis;
    let seal_script = h.engine.shared_seal_script().clone();
    let created = h.engine.create_receive_with_min_confirmations(
        SYMBOL,
        1_000,
        None,
        Some(&seal_script),
        0,
    )?;
    let pay = h.engine.build_transfer(
        SYMBOL,
        &[genesis],
        &created.invoice,
        &h.tss_script,
        FEE_RATE,
        RECIPIENT_BTC,
    )?;
    {
        let mut c = h.chain.lock().unwrap();
        c.add_tx(pay.psbt.unsigned_tx.clone());
        for txin in &pay.psbt.unsigned_tx.input {
            c.spend(txin.previous_output);
        }
    }
    h.engine
        .provide_consignment(&pay.consignment, Some(&created.receive_id))?;
    let recipient = OutPoint {
        txid: pay.txid,
        vout: pay.recipient_vout,
    };
    h.engine.sync()?;
    assert_eq!(status_of(&h, recipient), Some(SealStatus::Minted));

    // The seal is spent on the mock chain, but the address-index reply for its script is
    // malformed (entry without txid). The parser must error, the wallet view is incomplete, and
    // `sync` must not irreversibly demote the Minted seal. The main TSS script still answers
    // normally, so the sweep is not empty and reaches the demotion gate.
    {
        let mut c = h.chain.lock().unwrap();
        c.spend(recipient);
        let addr = bitcoin::Address::from_script(&seal_script, bitcoin::Network::Regtest)
            .unwrap()
            .to_string();
        c.malformed_search
            .insert(addr, json!([{"confirmations": 1, "vout": []}]));
    }
    h.engine.sync()?;
    assert_eq!(
        status_of(&h, recipient),
        Some(SealStatus::Minted),
        "a malformed searchrawtransactions reply must not be read as 'spent'"
    );

    // Once the node answers valid JSON again (genuine absence = spent), demotion proceeds.
    h.chain.lock().unwrap().malformed_search.clear();
    h.engine.sync()?;
    assert_eq!(status_of(&h, recipient), Some(SealStatus::Consumed));
    Ok(())
}

#[test]
fn mempool_anchored_consignment_does_not_settle_and_is_retryable() -> Result<()> {
    let mut h = harness("lifecycle-mempool-anchor")?;
    h.chain.lock().unwrap().confirmations = 0;
    let created = h.engine.create_receive(SYMBOL, 1_000, None, None)?;
    let pay = h.engine.build_transfer(
        SYMBOL,
        &[h.genesis],
        &created.invoice,
        &h.tss_script,
        FEE_RATE,
        RECIPIENT_BTC,
    )?;
    // Present in the mempool only (confirmations = 0).
    h.chain.lock().unwrap().add_tx(pay.psbt.unsigned_tx.clone());

    let err = h
        .engine
        .provide_consignment(&pay.consignment, Some(&created.receive_id))
        .expect_err("a mempool-only anchor must not settle");
    assert!(
        err.downcast_ref::<AnchorPending>().is_some(),
        "expected AnchorPending (retryable), got: {err:#}"
    );
    assert_eq!(
        h.engine
            .ledger
            .receive(&created.receive_id)
            .map(|r| r.status.clone()),
        Some("waiting-counterparty".to_string()),
        "the receive stays pending, not settled"
    );
    assert!(
        h.engine
            .ledger
            .seal(&format!("{}:{}", pay.txid, pay.recipient_vout))
            .is_none(),
        "no seal may be recorded for an unconfirmed anchor"
    );

    // Once mined, the same consignment settles normally.
    h.chain.lock().unwrap().confirmations = 1;
    let rec = h
        .engine
        .provide_consignment(&pay.consignment, Some(&created.receive_id))?;
    assert_eq!(rec.settled_amount, 1_000);
    Ok(())
}

#[test]
fn reorg_to_zero_conf_demotes_minted_and_reconfirmation_restores_it() -> Result<()> {
    let mut h = harness("lifecycle-reorg")?;
    h.chain.lock().unwrap().confirmations = 1;
    let genesis = h.genesis;
    let (recipient, _change) = deposit_pending(&mut h, genesis, 1_000, 0)?;
    h.engine.sync()?;
    assert_eq!(status_of(&h, recipient), Some(SealStatus::Minted));

    // Reorg: the carrier tx falls back to 0 confirmations (mempool). The seal must not stay
    // spendable; select_seals must skip it.
    h.chain.lock().unwrap().confirmations = 0;
    h.engine.sync()?;
    assert_eq!(
        status_of(&h, recipient),
        Some(SealStatus::PendingMint),
        "a reorged-out seal must drop back to PendingMint"
    );
    assert_eq!(
        h.engine
            .ledger
            .seal(&recipient.to_string())
            .map(|s| s.maturity_height),
        Some(0)
    );
    let selectable = h.engine.ledger.select_seals(SYMBOL, 1_000);
    match selectable {
        Ok((selected, _)) => assert!(
            !selected.iter().any(|s| s.outpoint == recipient.to_string()),
            "a 0-conf seal must not be selected: {:?}",
            selected.iter().map(|s| &s.outpoint).collect::<Vec<_>>()
        ),
        Err(e) => assert!(
            format!("{e:#}").contains("insufficient"),
            "unexpected error: {e:#}"
        ),
    }

    // One confirmation again promotes it back.
    h.chain.lock().unwrap().confirmations = 1;
    h.engine.sync()?;
    assert_eq!(status_of(&h, recipient), Some(SealStatus::Minted));
    // Ask for the full issued amount so selection must include both live seals (recipient+change).
    let (selected, _) = h.engine.ledger.select_seals(SYMBOL, ISSUED)?;
    assert!(
        selected.iter().any(|s| s.outpoint == recipient.to_string()),
        "re-confirmed seal must be selectable again"
    );
    Ok(())
}
