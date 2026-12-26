//! A withdrawal carrier transaction must satisfy Bitcoin standardness: at most one OP_RETURN
//! output. The RGB commitment therefore uses the tapret (P2TR) close method in vout 0, and the
//! trailing `rgbx:withdraw:<burn>` OP_RETURN is the only OP_RETURN. These tests pin the output
//! layout, the fee/amount model and the replay path after `finalize_withdrawal` drops the local
//! anchor.

mod common;

use anyhow::{anyhow, Result};
use bitcoin::sighash::{EcdsaSighashType, SighashCache};
use bitcoin::{OutPoint, Psbt, ScriptBuf, Witness};
use common::{data_dir, funding_tx, open_engine, p2wpkh, pubkey_hex, start_mock_btcd};
use rgb_sidecar::engine::{FeeInputCandidate, RgbEngine};
use rgb_sidecar::invoice::build_address_invoice;
use rgbstd::contract::IssuerWrapper;
use schemata::InflatableFungibleAsset;

const TSS_SECRET: [u8; 32] = [0x31; 32];
const USER_SECRET: [u8; 32] = [0x32; 32];
const SYMBOL: &str = "USDT";
const ISSUED: i64 = 100_000_000;
const FEE_RATE: u64 = 2;
const RECIPIENT_BTC: u64 = 546;
const HOST_DUST: u64 = 546;
const BURN: [u8; 32] = [0x42; 32];
const NUMS_KEY: [u8; 32] = [
    0x50, 0x92, 0x9b, 0x74, 0xc1, 0xa0, 0x49, 0x54, 0xb7, 0x8b, 0x4b, 0x60, 0x35, 0xe9, 0x7a, 0x5e,
    0x07, 0x8a, 0x5a, 0x0f, 0x28, 0xec, 0x96, 0xd5, 0x47, 0xbf, 0xee, 0x9a, 0xce, 0x80, 0x3a, 0xc0,
];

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

fn burn_script() -> ScriptBuf {
    let mut data = b"rgbx:withdraw:".to_vec();
    data.extend_from_slice(&BURN);
    ScriptBuf::new_op_return(bitcoin::script::PushBytesBuf::try_from(data).expect("fits"))
}

fn is_p2tr(script: &ScriptBuf) -> bool {
    script.as_bytes().len() == 34 && script.as_bytes()[0] == 0x51 && script.as_bytes()[1] == 0x20
}

fn setup(
    name: &str,
) -> Result<(
    RgbEngine,
    std::path::PathBuf,
    String,
    OutPoint,
    FeeInputCandidate,
    String,
)> {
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
    let dir = data_dir(name);
    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;
    let fee = FeeInputCandidate {
        outpoint: fee_outpoint,
        value: 100_000,
        script_pubkey: tss_script,
    };
    Ok((
        engine,
        dir,
        tss_addr.to_string(),
        genesis,
        fee,
        asset.asset_id,
    ))
}

fn assert_commitment_layout(
    built: &rgb_sidecar::engine::BuildTransferOutcome,
    recipient_script: &ScriptBuf,
    tss_script: &ScriptBuf,
    has_rgb_change: bool,
    n_inputs: usize,
) -> Result<()> {
    let tx = &built.psbt.unsigned_tx;
    let expected_outputs = if has_rgb_change { 5 } else { 4 };
    assert_eq!(
        tx.output.len(),
        expected_outputs,
        "tapret host + recipient (+ RGB change seal + plain change) + burn OP_RETURN"
    );
    // Exactly one OP_RETURN: the trailing burn commitment.
    let op_returns: Vec<_> = tx
        .output
        .iter()
        .enumerate()
        .filter(|(_, o)| o.script_pubkey.is_op_return())
        .collect();
    assert_eq!(op_returns.len(), 1, "standardness: at most one OP_RETURN");
    assert_eq!(
        op_returns[0].0,
        expected_outputs - 1,
        "burn OP_RETURN is last"
    );
    assert_eq!(op_returns[0].1.script_pubkey, burn_script());
    assert_eq!(op_returns[0].1.value.to_sat(), 0);

    // vout 0 is the tapret host: a P2TR output carrying dust, not the recipient script.
    let host = &tx.output[0];
    assert!(is_p2tr(&host.script_pubkey), "vout 0 must be P2TR");
    assert_eq!(host.value.to_sat(), HOST_DUST, "tapret host carries dust");
    let secp = bitcoin::secp256k1::Secp256k1::verification_only();
    let nums = bitcoin::secp256k1::XOnlyPublicKey::from_slice(&NUMS_KEY)?;
    let untweaked = ScriptBuf::new_p2tr(&secp, nums, None);
    assert_ne!(
        host.script_pubkey, untweaked,
        "rgb_commit must replace the initial script with the tweaked tapret commitment"
    );

    let mut expected_vout = 1;
    assert_eq!(tx.output[expected_vout].value.to_sat(), RECIPIENT_BTC);
    assert_eq!(tx.output[expected_vout].script_pubkey, *recipient_script);
    expected_vout += 1;
    if has_rgb_change {
        assert_eq!(tx.output[expected_vout].value.to_sat(), RECIPIENT_BTC);
        assert_eq!(tx.output[expected_vout].script_pubkey, *tss_script);
        expected_vout += 1;
        assert_eq!(tx.output[expected_vout].script_pubkey, *tss_script);
        assert!(tx.output[expected_vout].value.to_sat() >= 297);
        expected_vout += 1;
    } else {
        assert_eq!(tx.output[expected_vout].script_pubkey, *tss_script);
        expected_vout += 1;
    }
    assert_eq!(expected_vout, expected_outputs - 1);

    // Fee model: withdrawal carriers have one more modelled output (the host) than plain
    // transfers, plus the burn OP_RETURN's actual output bytes (57).
    let n_outputs = if has_rgb_change { 5 } else { 4 };
    let expected_fee =
        ((10 + 41 * n_inputs + 31 * n_outputs + 68 * n_inputs + 57) as u64) * FEE_RATE;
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
    let total_out: u64 = tx.output.iter().map(|o| o.value.to_sat()).sum();
    assert_eq!(total_in, total_out + expected_fee, "amounts are conserved");
    Ok(())
}

#[test]
fn commitment_withdrawal_uses_single_op_return_and_tapret_host() -> Result<()> {
    let (mut engine, dir, tss_addr, _genesis, fee, asset_id) = setup("tapret-change")?;
    let recipient_script = p2wpkh(&USER_SECRET).1;
    let tss_script = p2wpkh(&TSS_SECRET).1;
    let inv = invoice(&asset_id, 40_000_000)?;

    // 40M out of 100M leaves RGB change: 5 outputs.
    let built = engine.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &BURN,
    )?;
    assert_eq!(built.change_amount, 60_000_000);
    assert_eq!(built.change_vout, Some(2));
    assert_commitment_layout(&built, &recipient_script, &tss_script, true, 2)?;

    // The TapretFirst consignment validates against the locally cached anchor.
    let insp = engine.validate_consignment(
        &built.consignment,
        Some(40_000_000),
        Some(&recipient_script),
    )?;
    assert!(
        insp.valid,
        "consignment validation failed: {:?}",
        insp.error
    );

    let _ = std::fs::remove_dir_all(&dir);
    Ok(())
}

#[test]
fn commitment_withdrawal_without_rgb_change_has_four_outputs() -> Result<()> {
    let (mut engine, dir, tss_addr, _genesis, fee, asset_id) = setup("tapret-send-all")?;
    let recipient_script = p2wpkh(&USER_SECRET).1;
    let tss_script = p2wpkh(&TSS_SECRET).1;
    let inv = invoice(&asset_id, ISSUED)?;

    let built = engine.build_withdrawal_with_commitment(
        SYMBOL,
        ISSUED,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &BURN,
    )?;
    assert_eq!(built.change_amount, 0);
    assert_eq!(built.change_vout, None);
    assert_commitment_layout(&built, &recipient_script, &tss_script, false, 2)?;

    let insp =
        engine.validate_consignment(&built.consignment, Some(ISSUED), Some(&recipient_script))?;
    assert!(
        insp.valid,
        "consignment validation failed: {:?}",
        insp.error
    );

    let _ = std::fs::remove_dir_all(&dir);
    Ok(())
}

/// Withdrawals without a burn commitment (legacy tests only) keep the OpretFirst layout: vout 0
/// remains an OP_RETURN commitment host and no P2TR tapret host is added.
#[test]
fn withdrawal_without_commitment_keeps_opret_host() -> Result<()> {
    let (mut engine, dir, tss_addr, _genesis, fee, asset_id) = setup("opret-legacy")?;
    let recipient_script = p2wpkh(&USER_SECRET).1;
    let inv = invoice(&asset_id, 40_000_000)?;
    let built = engine.build_withdrawal(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
    )?;
    let tx = &built.psbt.unsigned_tx;
    assert_eq!(
        tx.output.len(),
        4,
        "OP_RETURN host + recipient + RGB change seal + plain change"
    );
    assert!(
        tx.output[0].script_pubkey.is_op_return(),
        "legacy withdrawal without commitment keeps the OpretFirst host"
    );
    assert_eq!(tx.output[0].value.to_sat(), 0);
    assert!(
        !tx.output.iter().any(|o| is_p2tr(&o.script_pubkey)),
        "no tapret P2TR output in the legacy OpretFirst layout"
    );
    let insp = engine.validate_consignment(
        &built.consignment,
        Some(40_000_000),
        Some(&recipient_script),
    )?;
    assert!(
        insp.valid,
        "legacy consignment validation failed: {:?}",
        insp.error
    );

    let _ = std::fs::remove_dir_all(&dir);
    Ok(())
}

/// `finalize_withdrawal` drops the anchor from `local_anchors`; a retry's recorded replay must
/// put it back so `validate_consignment` can resolve the (still unbroadcast) witness.
#[test]
fn replay_after_finalize_restores_local_anchor_for_validation() -> Result<()> {
    let (mut engine, dir, tss_addr, genesis, fee, asset_id) = setup("tapret-replay")?;
    let recipient_script = p2wpkh(&USER_SECRET).1;
    let inv = invoice(&asset_id, 40_000_000)?;

    let built = engine.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &BURN,
    )?;
    let signed = sign_psbt(&built.psbt, &TSS_SECRET)?;
    let (txid, _recipient, _change) = engine.finalize_withdrawal(&signed)?;
    assert_eq!(txid, built.txid);
    // finalize clears the local anchor; the tx is never broadcast. Simulate a sidecar restart,
    // then replay the recorded build by input seals.
    drop(engine);
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (rpc, _chain) = start_mock_btcd();
    let (tss_addr2, tss_script) = p2wpkh(&TSS_SECRET);
    let mut reopened = open_engine(&dir, &rpc, &tss_pubkey)?;
    let replay = reopened.build_withdrawal_with_commitment(
        SYMBOL,
        40_000_000,
        &inv,
        &tss_addr2.to_string(),
        FEE_RATE,
        &[genesis.to_string()],
        std::slice::from_ref(&FeeInputCandidate {
            outpoint: fee.outpoint,
            value: fee.value,
            script_pubkey: tss_script,
        }),
        &BURN,
    )?;
    assert_eq!(replay.txid, built.txid, "replay returns the recorded txid");
    assert_eq!(replay.psbt.unsigned_tx, built.psbt.unsigned_tx);
    let insp = reopened.validate_consignment(
        &replay.consignment,
        Some(40_000_000),
        Some(&recipient_script),
    )?;
    assert!(
        insp.valid,
        "replayed consignment must validate against the re-cached anchor: {:?}",
        insp.error
    );

    let _ = tss_addr;
    let _ = std::fs::remove_dir_all(&dir);
    Ok(())
}

/// A withdrawal whose asset fee is nonzero: the chain33 pending amount is `payout + fee`, while
/// the consignment's recipient opened seal carries only the payout. Validation must match the
/// recipient payout exactly (the old pending-amount expectation rejected every fee-bearing
/// withdrawal), and a mismatched expectation must still be rejected.
#[test]
fn withdrawal_validation_matches_the_recipient_payout_not_the_pending_amount() -> Result<()> {
    let (mut engine, dir, tss_addr, _genesis, fee, asset_id) = setup("tapret-withdraw-fee")?;
    let recipient_script = p2wpkh(&USER_SECRET).1;
    let payout: i64 = 40_000_000;
    let asset_fee: i64 = 25_000;
    let pending = payout + asset_fee;
    let inv = invoice(&asset_id, payout)?;

    let built = engine.build_withdrawal_with_commitment(
        SYMBOL,
        pending,
        &inv,
        &tss_addr,
        FEE_RATE,
        &[],
        std::slice::from_ref(&fee),
        &BURN,
    )?;
    // The build sends the invoice amount (payout) to the recipient and returns the rest as change.
    assert!(built.change_amount > asset_fee);

    let accepted =
        engine.validate_consignment(&built.consignment, Some(payout), Some(&recipient_script))?;
    assert!(
        accepted.valid,
        "the recipient payout is the delivered amount: {:?}",
        accepted.error
    );
    assert_eq!(accepted.recipient_amount, payout);

    let rejected =
        engine.validate_consignment(&built.consignment, Some(pending), Some(&recipient_script))?;
    assert!(
        !rejected.valid,
        "the pending amount includes the fee and no opened seal carries it"
    );
    assert_eq!(rejected.recipient_amount, 0);
    assert!(rejected.recipient_seal.is_none());
    assert!(rejected.recipient_seal_script.is_none());
    assert!(rejected
        .error
        .as_deref()
        .unwrap_or("")
        .contains("expected amount"));

    let _ = std::fs::remove_dir_all(&dir);
    Ok(())
}

/// Non-positive withdrawal amounts must be rejected at the sidecar entry point before any ledger
/// state is touched, so a bad request can never produce a zero/negative payout PSBT.
#[test]
fn withdrawal_rejects_non_positive_amount() -> Result<()> {
    let (mut engine, dir, tss_addr, _genesis, fee, asset_id) = setup("tapret-non-positive")?;
    let inv = invoice(&asset_id, 40_000_000)?;
    for amount in [0i64, -1, i64::MIN] {
        let err = engine
            .build_withdrawal_with_commitment(
                SYMBOL,
                amount,
                &inv,
                &tss_addr,
                FEE_RATE,
                &[],
                std::slice::from_ref(&fee),
                &BURN,
            )
            .expect_err("non-positive withdrawal amount must be rejected");
        assert!(
            err.to_string()
                .contains("withdrawal amount must be positive"),
            "unexpected error for amount {amount}: {err}"
        );
    }
    let _ = std::fs::remove_dir_all(&dir);
    Ok(())
}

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
