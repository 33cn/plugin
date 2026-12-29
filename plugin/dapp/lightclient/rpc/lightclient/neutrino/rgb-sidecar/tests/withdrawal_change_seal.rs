//! Withdrawal carrier funding with multiple RGB seal inputs and RGB change.
//!
//! Two dust-sized RGB seals (2 × 546 sat) already cover the old 3-output target
//! (`recipient dust + fee`), so the old builder picked no fee candidate and then failed on
//! `change_btc <= recipient_btc` forever. These tests pin the withdrawal funding model: the
//! target must also fund the tapret host, the 546-sat RGB change seal, the chain33 burn
//! OP_RETURN and a non-dust plain change output.

mod common;

use std::path::PathBuf;
use std::sync::{Arc, Mutex};

use anyhow::Result;
use bitcoin::{Network, OutPoint, ScriptBuf};
use common::{data_dir, funding_tx, open_engine, p2wpkh, pubkey_hex, start_mock_btcd, MockChain};
use rgb_sidecar::engine::{FeeInputCandidate, FeeInputsInsufficient, RgbEngine};
use rgb_sidecar::invoice::build_address_invoice;
use rgbstd::contract::IssuerWrapper;
use schemata::InflatableFungibleAsset;

const TSS_SECRET: [u8; 32] = [0x11; 32];
const USER_SECRET: [u8; 32] = [0x22; 32];
const SYMBOL: &str = "USDT";
const ISSUED: i64 = 100_000_000;
const FEE_RATE: u64 = 1;
const RECIPIENT_DUST: u64 = 546;
/// Same P2WPKH dust limit as the engine's SWEEP_DUST_LIMIT.
const PLAIN_CHANGE_DUST: u64 = 294;
const GENESIS_BTC: u64 = 200_000;

struct Fixture {
    engine: RgbEngine,
    chain: Arc<Mutex<MockChain>>,
    tss_script: ScriptBuf,
    tss_addr: String,
    asset_id: String,
    genesis: OutPoint,
    dir: PathBuf,
}

impl Fixture {
    /// Build a deposit from `input` to a receive, publish the carrier tx and settle.
    fn deposit(&mut self, input: OutPoint, amount: i64) -> Result<(OutPoint, OutPoint)> {
        let created = self.engine.create_receive(SYMBOL, amount, None, None)?;
        let pay = self.engine.build_transfer(
            SYMBOL,
            &[input],
            &created.invoice,
            &self.tss_script,
            FEE_RATE,
            RECIPIENT_DUST,
        )?;
        let tx = pay.psbt.unsigned_tx.clone();
        {
            let mut chain = self.chain.lock().unwrap();
            chain.add_tx(tx.clone());
            for txin in &tx.input {
                chain.spend(txin.previous_output);
            }
        }
        self.engine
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

    fn candidate(&mut self, value: u64, salt: u32) -> Result<FeeInputCandidate> {
        let (tx, outpoint) = funding_tx(&self.tss_script, value, salt);
        self.chain.lock().unwrap().add_tx(tx);
        Ok(FeeInputCandidate {
            outpoint,
            value,
            script_pubkey: self.tss_script.clone(),
        })
    }

    fn withdrawal_invoice(&self, amount: i64) -> Result<String> {
        build_address_invoice(
            Network::Regtest,
            &p2wpkh(&USER_SECRET).1,
            self.asset_id.parse()?,
            InflatableFungibleAsset::schema().schema_id(),
            amount as u64,
            None,
        )
    }
}

fn setup(name: &str) -> Result<Fixture> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (tss_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (genesis_funding, genesis) = funding_tx(&tss_script, GENESIS_BTC, 1);
    chain.lock().unwrap().add_tx(genesis_funding);

    let dir = data_dir(name);
    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;
    Ok(Fixture {
        engine,
        chain,
        tss_script,
        tss_addr: tss_addr.to_string(),
        asset_id: asset.asset_id,
        genesis,
        dir,
    })
}

/// Three minted seals exist after two deposits: `r1` (1,000, 546 sat), `r2` (2,000, 546 sat),
/// and the remaining change seal. Spending `r1 + r2` with a 1,500 withdrawal leaves RGB change
/// and gives 2 × 546 = 1,092 sat of seal BTC.
fn two_dust_seals(name: &str) -> Result<(Fixture, OutPoint, OutPoint)> {
    let mut f = setup(name)?;
    let (r1, c1) = f.deposit(f.genesis, 1_000)?;
    let (r2, _c2) = f.deposit(c1, 2_000)?;
    f.engine.sync()?;
    Ok((f, r1, r2))
}

#[test]
fn two_seal_inputs_with_change_pull_a_fee_candidate() -> Result<()> {
    let (mut f, r1, r2) = two_dust_seals("two-seal-change")?;
    let cand = f.candidate(25_000, 9)?;
    let invoice = f.withdrawal_invoice(1_500)?;

    let built = f.engine.build_withdrawal_with_commitment(
        SYMBOL,
        1_500,
        &invoice,
        &f.tss_addr,
        FEE_RATE,
        &[r1.to_string(), r2.to_string()],
        std::slice::from_ref(&cand),
        &[0x99u8; 32],
    )?;

    assert_eq!(
        built.used_fee_inputs,
        vec![cand.outpoint.to_string()],
        "2 × 546 sat seals do not cover change seal + plain change + fee; the candidate must be spent"
    );
    assert_eq!(built.change_amount, 1_500);
    assert_eq!(built.change_vout, Some(2));

    let tx = &built.psbt.unsigned_tx;
    assert_eq!(
        tx.output.len(),
        5,
        "tapret host + recipient + RGB change seal + plain change + burn OP_RETURN"
    );
    assert_eq!(
        tx.output[2].value.to_sat(),
        RECIPIENT_DUST,
        "change seal dust"
    );
    assert_eq!(tx.output[2].script_pubkey, f.tss_script);

    let total_in: u64 = built
        .psbt
        .inputs
        .iter()
        .map(|i| {
            i.witness_utxo
                .as_ref()
                .expect("witness_utxo")
                .value
                .to_sat()
        })
        .sum();
    assert_eq!(total_in, 2 * RECIPIENT_DUST + cand.value);
    let fee = (10 + 41 * 3 + 31 * 5 + 68 * 3 + 57) * FEE_RATE;
    let expected_plain = total_in - 3 * RECIPIENT_DUST - fee;
    assert!(expected_plain >= PLAIN_CHANGE_DUST);
    assert_eq!(tx.output[3].value.to_sat(), expected_plain);
    assert_eq!(
        total_in,
        tx.output.iter().map(|o| o.value.to_sat()).sum::<u64>() + fee
    );

    let _ = std::fs::remove_dir_all(&f.dir);
    Ok(())
}

#[test]
fn two_seal_inputs_with_change_fail_clearly_when_candidates_run_out() -> Result<()> {
    let (mut f, r1, r2) = two_dust_seals("two-seal-insufficient")?;
    let tiny = f.candidate(100, 10)?;
    let invoice = f.withdrawal_invoice(1_500)?;

    let err = f
        .engine
        .build_withdrawal_with_commitment(
            SYMBOL,
            1_500,
            &invoice,
            &f.tss_addr,
            FEE_RATE,
            &[r1.to_string(), r2.to_string()],
            &[tiny],
            &[0x99u8; 32],
        )
        .expect_err("2 × 546 sat seals + a 100 sat candidate still cannot fund 5 outputs");

    assert!(
        err.is::<FeeInputsInsufficient>(),
        "expected typed FeeInputsInsufficient, got: {err:#}"
    );
    let msg = format!("{err:#}");
    assert!(msg.contains("1192"), "error must report total BTC: {msg}");
    assert!(
        msg.contains("cannot cover") && msg.contains("2481"),
        "error must report the 5-output need: {msg}"
    );
    assert!(
        !msg.contains("sub-dust plain change"),
        "must not fail on the old 225-sat change check: {msg}"
    );

    let _ = std::fs::remove_dir_all(&f.dir);
    Ok(())
}

#[test]
fn single_seal_input_still_pulls_a_candidate_and_builds_valid_change() -> Result<()> {
    let mut f = setup("single-seal-change")?;
    let (r1, _c1) = f.deposit(f.genesis, 1_000)?;
    f.engine.sync()?;
    let cand = f.candidate(20_000, 11)?;
    let invoice = f.withdrawal_invoice(600)?;

    let built = f.engine.build_withdrawal_with_commitment(
        SYMBOL,
        600,
        &invoice,
        &f.tss_addr,
        FEE_RATE,
        &[r1.to_string()],
        std::slice::from_ref(&cand),
        &[0x99u8; 32],
    )?;

    assert_eq!(built.used_fee_inputs, vec![cand.outpoint.to_string()]);
    assert_eq!(built.change_amount, 400);
    let tx = &built.psbt.unsigned_tx;
    assert_eq!(tx.output.len(), 5);
    assert_eq!(tx.output[2].value.to_sat(), RECIPIENT_DUST);
    let total_in: u64 = built
        .psbt
        .inputs
        .iter()
        .map(|i| {
            i.witness_utxo
                .as_ref()
                .expect("witness_utxo")
                .value
                .to_sat()
        })
        .sum();
    let fee = (10 + 41 * 2 + 31 * 5 + 68 * 2 + 57) * FEE_RATE;
    let expected_plain = total_in - 3 * RECIPIENT_DUST - fee;
    assert!(expected_plain >= PLAIN_CHANGE_DUST);
    assert_eq!(tx.output[3].value.to_sat(), expected_plain);

    let _ = std::fs::remove_dir_all(&f.dir);
    Ok(())
}
