//! B4: finalize must reject an unsigned (or wrongly signed) PSBT instead of extracting a
//! witness-less transaction and mutating the Stock/ledger.

mod common;

use anyhow::{anyhow, Result};
use bitcoin::sighash::{EcdsaSighashType, SighashCache};
use bitcoin::{Network, Psbt, ScriptBuf, Witness};
use common::{data_dir, funding_tx, open_engine, p2wpkh, pubkey_hex, start_mock_btcd};
use rgb_sidecar::engine::{FeeInputCandidate, RgbEngine};
use rgb_sidecar::invoice::build_address_invoice;
use rgb_sidecar::SealStatus;
use rgbstd::contract::IssuerWrapper;
use schemata::InflatableFungibleAsset;

const TSS_SECRET: [u8; 32] = [0x11; 32];
const OTHER_SECRET: [u8; 32] = [0x22; 32];
const SYMBOL: &str = "USDT";
const ISSUED: i64 = 100_000_000;
const WITHDRAW: i64 = 40_000_000;
const FEE_RATE: u64 = 2;
const SEAL_BTC: u64 = 700;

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

#[test]
fn finalize_withdrawal_rejects_unsigned_and_bad_signature_psbts() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (tss_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (seal_funding, seal_outpoint) = funding_tx(&tss_script, SEAL_BTC, 1);
    let (fee_funding, fee_outpoint) = funding_tx(&tss_script, 200_000, 2);
    {
        let mut c = chain.lock().unwrap();
        c.add_tx(seal_funding);
        c.add_tx(fee_funding);
    }
    let mut engine: RgbEngine = open_engine(&data_dir("finalize-unsigned"), &rpc, &tss_pubkey)?;
    let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, seal_outpoint)?;
    let user_invoice = build_address_invoice(
        Network::Regtest,
        &p2wpkh(&OTHER_SECRET).1,
        asset.asset_id.parse()?,
        InflatableFungibleAsset::schema().schema_id(),
        WITHDRAW as u64,
        None,
    )?;
    let built = engine.build_withdrawal_with_commitment(
        SYMBOL,
        WITHDRAW,
        &user_invoice,
        &tss_addr.to_string(),
        FEE_RATE,
        &[],
        &[FeeInputCandidate {
            outpoint: fee_outpoint,
            value: 200_000,
            script_pubkey: tss_script.clone(),
        }],
        &[0x99u8; 32],
    )?;

    // Unsigned PSBT must be rejected and leave the ledger untouched.
    let err = engine
        .finalize_withdrawal(&built.psbt)
        .expect_err("an unsigned PSBT must not finalize");
    assert!(
        format!("{err:#}").contains("unsigned") || format!("{err:#}").contains("final witness"),
        "unexpected error: {err:#}"
    );
    assert!(engine.ledger.finalized_withdrawals.is_empty());
    assert_eq!(
        engine
            .ledger
            .seal(&seal_outpoint.to_string())
            .map(|s| s.status),
        Some(SealStatus::Minted),
        "a rejected finalize must not consume the seal"
    );

    // A witness signed by the wrong key (pubkey does not match prevout) is also rejected.
    let wrong = sign_psbt(&built.psbt, &OTHER_SECRET)?;
    let err = engine
        .finalize_withdrawal(&wrong)
        .expect_err("a wrongly signed PSBT must not finalize");
    assert!(
        format!("{err:#}").contains("does not match") || format!("{err:#}").contains("invalid"),
        "unexpected error: {err:#}"
    );
    assert!(engine.ledger.finalized_withdrawals.is_empty());

    // The valid signature finalizes normally.
    let signed = sign_psbt(&built.psbt, &TSS_SECRET)?;
    let (txid, _recipient, change) = engine.finalize_withdrawal(&signed)?;
    assert_eq!(txid, built.txid);
    assert!(change.is_some());
    Ok(())
}

#[test]
fn finalize_withdrawal_rejects_prevout_substitution() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (tss_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (seal_funding, seal_outpoint) = funding_tx(&tss_script, SEAL_BTC, 1);
    let (fee_funding, fee_outpoint) = funding_tx(&tss_script, 200_000, 2);
    {
        let mut c = chain.lock().unwrap();
        c.add_tx(seal_funding);
        c.add_tx(fee_funding);
    }
    let mut engine: RgbEngine = open_engine(&data_dir("finalize-prevout"), &rpc, &tss_pubkey)?;
    let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, seal_outpoint)?;
    let user_invoice = build_address_invoice(
        Network::Regtest,
        &p2wpkh(&OTHER_SECRET).1,
        asset.asset_id.parse()?,
        InflatableFungibleAsset::schema().schema_id(),
        WITHDRAW as u64,
        None,
    )?;
    let built = engine.build_withdrawal_with_commitment(
        SYMBOL,
        WITHDRAW,
        &user_invoice,
        &tss_addr.to_string(),
        FEE_RATE,
        &[],
        &[FeeInputCandidate {
            outpoint: fee_outpoint,
            value: 200_000,
            script_pubkey: tss_script.clone(),
        }],
        &[0x99u8; 32],
    )?;

    // Substitute the seal input's prevout value, then sign over the substituted prevout so the
    // signature itself is valid. Finalize must still reject: the prevout does not match the build.
    let mut tampered = built.psbt.clone();
    let prev = tampered.inputs[0]
        .witness_utxo
        .as_mut()
        .expect("witness utxo");
    prev.value = bitcoin::Amount::from_sat(SEAL_BTC + 1_000);
    let signed = sign_psbt(&tampered, &TSS_SECRET)?;
    let err = engine
        .finalize_withdrawal(&signed)
        .expect_err("a substituted prevout must not finalize");
    assert!(
        format!("{err:#}").contains("prevout") && format!("{err:#}").contains("does not match"),
        "unexpected error: {err:#}"
    );
    assert!(engine.ledger.finalized_withdrawals.is_empty());
    assert_eq!(
        engine
            .ledger
            .seal(&seal_outpoint.to_string())
            .map(|s| s.status),
        Some(SealStatus::Minted),
        "a rejected finalize must not consume the seal"
    );
    Ok(())
}
