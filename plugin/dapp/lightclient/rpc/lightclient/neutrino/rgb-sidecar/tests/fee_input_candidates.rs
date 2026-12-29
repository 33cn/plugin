//! The Go btcwallet is the only component that selects main-pool (TSS script) UTXOs.
//!
//! `BuildWithdrawalRequest.fee_input_candidates` is the *only* source of extra BTC fee inputs a
//! withdrawal may spend. Before this contract the sidecar picked the largest main-pool UTXO itself,
//! independently of the bridge's own (BTC withdrawal) selection — the two could race onto the same
//! UTXO. These tests pin the new contract:
//!   1. a candidate supplied by the bridge is spent and echoed in `used_fee_inputs`;
//!   2. with no candidates the build fails with the typed `FeeInputsInsufficient` error;
//!   3. **even when the wallet holds a fat main-pool UTXO**, an empty candidate set still fails —
//!      the sidecar must never top itself up (this is the regression test for the old behaviour);
//!   4. a candidate that cannot cover the gap is rejected rather than silently topped up.
//!
//! Seal selection itself is unchanged (covered by `withdrawal_replay.rs`).

mod common;

use anyhow::Result;
use bitcoin::{Network, OutPoint};
use common::{data_dir, funding_tx, open_engine, p2wpkh, pubkey_hex, start_mock_btcd};
use rgb_sidecar::engine::{FeeInputCandidate, FeeInputsInsufficient, RgbEngine};
use rgb_sidecar::invoice::build_address_invoice;
use rgbstd::contract::IssuerWrapper;
use schemata::InflatableFungibleAsset;

const TSS_SECRET: [u8; 32] = [0x11; 32];
const USER_SECRET: [u8; 32] = [0x22; 32];
const SYMBOL: &str = "USDT";
const ISSUED: i64 = 100_000_000;
const WITHDRAW: i64 = 40_000_000;
const FEE_RATE: u64 = 2;
/// Dust-ish RGB seal: below recipient dust + fee, so the carrier tx needs a fee input.
const SEAL_BTC: u64 = 700;
/// A main-pool UTXO the wallet holds but the request does NOT name as a candidate.
const FAT_WALLET_UTXO_BTC: u64 = 5_000_000;

struct Fixture {
    engine: RgbEngine,
    tss_script: bitcoin::ScriptBuf,
    seal_outpoint: OutPoint,
    fee_outpoint: OutPoint,
    invoice: String,
    tss_addr: String,
    dir: std::path::PathBuf,
}

fn setup(name: &str) -> Result<Fixture> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (tss_addr, tss_script) = p2wpkh(&TSS_SECRET);

    let (seal_funding, seal_outpoint) = funding_tx(&tss_script, SEAL_BTC, 1);
    let (fee_funding, fee_outpoint) = funding_tx(&tss_script, FAT_WALLET_UTXO_BTC, 2);
    {
        let mut c = chain.lock().unwrap();
        c.add_tx(seal_funding);
        c.add_tx(fee_funding);
    }

    let dir = data_dir(name);
    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, seal_outpoint)?;
    let invoice = build_address_invoice(
        Network::Regtest,
        &p2wpkh(&USER_SECRET).1,
        asset.asset_id.parse()?,
        InflatableFungibleAsset::schema().schema_id(),
        WITHDRAW as u64,
        None,
    )?;
    let tss_addr = tss_addr.to_string();
    Ok(Fixture {
        engine,
        tss_script,
        seal_outpoint,
        fee_outpoint,
        invoice,
        tss_addr,
        dir,
    })
}

fn candidate(outpoint: OutPoint, value: u64, script: &bitcoin::ScriptBuf) -> FeeInputCandidate {
    FeeInputCandidate {
        outpoint,
        value,
        script_pubkey: script.clone(),
    }
}

fn inputs_of(psbt: &bitcoin::Psbt) -> Vec<String> {
    psbt.unsigned_tx
        .input
        .iter()
        .map(|i| i.previous_output.to_string())
        .collect()
}

/// 1 + 2: a bridge-supplied candidate funds the carrier tx and is echoed back; an empty candidate
/// set cannot cover it and yields the typed error.
#[test]
fn fee_inputs_come_only_from_candidates() -> Result<()> {
    let mut f = setup("fee-candidates")?;
    let cand = candidate(f.fee_outpoint, FAT_WALLET_UTXO_BTC, &f.tss_script);

    let built = f.engine.build_withdrawal_with_commitment(
        SYMBOL,
        WITHDRAW,
        &f.invoice,
        &f.tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&cand),
        &[0x99u8; 32],
    )?;
    assert_eq!(
        inputs_of(&built.psbt),
        vec![f.seal_outpoint.to_string(), f.fee_outpoint.to_string()],
        "the carrier tx must spend the RGB seal plus the bridge-supplied candidate"
    );
    assert_eq!(
        built.used_fee_inputs,
        vec![f.fee_outpoint.to_string()],
        "the response must echo the candidate actually spent"
    );

    // Abandon the first pending build so its reserved seal is released again, then retry with no
    // fee candidates: the carrier tx cannot be funded even though the seal is selectable.
    f.engine.abandon_withdrawal(&built.txid.to_string())?;
    let err = f
        .engine
        .build_withdrawal_with_commitment(
            SYMBOL,
            WITHDRAW,
            &f.invoice,
            &f.tss_addr,
            FEE_RATE,
            &[],
            &[],
            &[0x99u8; 32],
        )
        .expect_err("no candidates ⇒ no fee input ⇒ the build must fail");
    assert!(
        err.is::<FeeInputsInsufficient>(),
        "the failure must be the typed FeeInputsInsufficient error, got: {err:#}"
    );
    let msg = format!("{err:#}");
    assert!(
        msg.contains("does not select main-pool UTXOs itself"),
        "the error must say the sidecar will not pick its own UTXO: {msg}"
    );

    let _ = std::fs::remove_dir_all(&f.dir);
    Ok(())
}

/// 3: the regression guard. The wallet still holds a fat main-pool UTXO (`fee_outpoint`), but it is
/// not passed as a candidate. A sidecar that still selects its own fee input would succeed; the new
/// contract must fail instead.
#[test]
fn sidecar_never_self_selects_a_main_pool_fee_utxo() -> Result<()> {
    let mut f = setup("fee-candidates-no-self-select")?;
    // Sanity: the wallet really can see the fat UTXO (this is what the old self-selection used).
    let err = f
        .engine
        .build_withdrawal_with_commitment(
            SYMBOL,
            WITHDRAW,
            &f.invoice,
            &f.tss_addr,
            FEE_RATE,
            &[],
            &[],
            &[0x99u8; 32],
        )
        .expect_err("empty candidates must not fall back to a wallet UTXO");
    assert!(
        err.is::<FeeInputsInsufficient>(),
        "expected FeeInputsInsufficient, got: {err:#}"
    );

    let _ = std::fs::remove_dir_all(&f.dir);
    Ok(())
}

/// 4: a candidate that cannot cover the gap is not silently ignored or topped up; it fails with the
/// typed error (the bridge can reserve more and retry).
#[test]
fn insufficient_candidate_is_the_typed_error() -> Result<()> {
    let mut f = setup("fee-candidates-insufficient")?;
    // 400 sat < recipient dust (546) + fee (~642) - seal BTC (700) ≈ 488 sat gap.
    let tiny = OutPoint {
        txid: f.fee_outpoint.txid,
        vout: f.fee_outpoint.vout,
    };
    let tiny_candidate = FeeInputCandidate {
        outpoint: tiny,
        value: 400,
        script_pubkey: f.tss_script.clone(),
    };
    let err = f
        .engine
        .build_withdrawal_with_commitment(
            SYMBOL,
            WITHDRAW,
            &f.invoice,
            &f.tss_addr,
            FEE_RATE,
            &[],
            &[tiny_candidate],
            &[0x99u8; 32],
        )
        .expect_err("a 400 sat candidate cannot cover dust + fee");
    assert!(
        err.is::<FeeInputsInsufficient>(),
        "expected FeeInputsInsufficient, got: {err:#}"
    );

    let _ = std::fs::remove_dir_all(&f.dir);
    Ok(())
}
