//! Seal consolidation: spend N minted seals into one seal on the shared seal script, conserving
//! the asset amount.
//!
//! The tests drive a real engine against the mock btcd node from `tests/common`:
//!   * deposits create small minted seals (the per-user script path is exercised by the bridge;
//!     here the legacy TSS-script beneficiary is used so the carrier inputs are P2WPKH and can be
//!     signed locally);
//!   * a consolidation selects the smallest seals, pays one dust output to the shared seal script
//!     and BTC change back to the TSS pool;
//!   * amounts are conserved and the input seals end up `Consumed`;
//!   * below the threshold nothing is built, and fee inputs come only from the bridge-supplied
//!     candidates (never from a wallet-selected main-pool UTXO).

mod common;

use anyhow::{anyhow, Result};
use bitcoin::sighash::{EcdsaSighashType, SighashCache};
use bitcoin::{OutPoint, Psbt, ScriptBuf, Witness};
use common::{data_dir, funding_tx, open_engine, p2wpkh, pubkey_hex, start_mock_btcd, MockChain};
use rgb_sidecar::engine::{FeeInputCandidate, FeeInputsInsufficient, NotEnoughSeals, RgbEngine};
use rgb_sidecar::SealStatus;
use std::sync::{Arc, Mutex};

const TSS_SECRET: [u8; 32] = [0x11; 32];
const SYMBOL: &str = "USDT";
const ISSUED: i64 = 100_000_000;
const RECIPIENT_BTC: u64 = 546;
const FEE_RATE: u64 = 2;
const GENESIS_BTC: u64 = 200_000;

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
    let (genesis_funding, genesis) = funding_tx(&tss_script, GENESIS_BTC, 1);
    chain.lock().unwrap().add_tx(genesis_funding);

    let mut engine = open_engine(&data_dir(name), &rpc, &tss_pubkey)?;
    engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;
    Ok(Harness {
        engine,
        chain,
        tss_script,
        genesis,
    })
}

impl Harness {
    /// Build a deposit of `amount` from `input` to a receive, publish the carrier tx and settle.
    /// Returns the recipient seal outpoint and the deposit change outpoint.
    fn deposit(&mut self, input: OutPoint, amount: i64) -> Result<(OutPoint, OutPoint)> {
        let created = self.engine.create_receive(SYMBOL, amount, None, None)?;
        let pay = self.engine.build_transfer(
            SYMBOL,
            &[input],
            &created.invoice,
            &self.tss_script,
            FEE_RATE,
            RECIPIENT_BTC,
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

/// Three deposits -> three small minted seals plus the last change seal. Consolidating the three
/// smallest spends exactly the deposit seals and creates one seal carrying their sum.
fn three_seals(name: &str) -> Result<(Harness, Vec<OutPoint>)> {
    let mut h = harness(name)?;
    let (r1, c1) = h.deposit(h.genesis, 1_000)?;
    let (r2, c2) = h.deposit(c1, 2_000)?;
    let (r3, _c3) = h.deposit(c2, 3_000)?;
    h.engine.sync()?;
    for seal in [r1, r2, r3] {
        assert_eq!(
            h.engine.ledger.seal(&seal.to_string()).map(|s| s.status),
            Some(SealStatus::Minted),
            "deposit seal {seal} must be spendable"
        );
    }
    Ok((h, vec![r1, r2, r3]))
}

fn fee_candidate(outpoint: OutPoint, value: u64, script: &ScriptBuf) -> FeeInputCandidate {
    FeeInputCandidate {
        outpoint,
        value,
        script_pubkey: script.clone(),
    }
}

#[test]
fn n_seals_become_one_and_the_amount_is_conserved() -> Result<()> {
    let (mut h, seals) = three_seals("consolidate-conserve")?;
    let (fee_tx, fee_outpoint) = funding_tx(&h.tss_script, 100_000, 77);
    h.chain.lock().unwrap().add_tx(fee_tx);

    let built = h
        .engine
        .build_consolidation(
            SYMBOL,
            3,
            3,
            0,
            10,
            &[fee_candidate(fee_outpoint, 100_000, &h.tss_script)],
        )?
        .expect("threshold reached");

    let expected: Vec<String> = seals.iter().map(|o| o.to_string()).collect();
    assert_eq!(
        built.input_seals, expected,
        "smallest-first selection must pick exactly the three deposit seals"
    );
    assert_eq!(
        built.total_amount, 6_000,
        "amount conserved into the new seal"
    );
    assert_eq!(built.input_amounts.iter().sum::<i64>(), built.total_amount);
    assert_eq!(
        built.shared_seal_script,
        h.engine.shared_seal_script().to_bytes()
    );
    assert!(
        built
            .psbt
            .unsigned_tx
            .output
            .iter()
            .any(|o| o.script_pubkey == *h.engine.shared_seal_script() && o.value.to_sat() == 546),
        "the consolidated seal must be a 546-sat output on the shared seal script"
    );
    assert_eq!(built.used_fee_inputs, vec![fee_outpoint.to_string()]);
    assert!(built.fee > 0);

    // An unsigned PSBT must not finalize (no witness ⇒ extract_tx would still succeed).
    let err = h
        .engine
        .finalize_consolidation(&built.psbt)
        .expect_err("an unsigned consolidation PSBT must not finalize");
    assert!(
        format!("{err:#}").contains("unsigned") || format!("{err:#}").contains("final witness"),
        "unexpected error: {err:#}"
    );
    for seal in &seals {
        assert_eq!(
            h.engine.ledger.seal(&seal.to_string()).map(|s| s.status),
            Some(SealStatus::Minted),
            "a rejected finalize must not consume {seal}"
        );
    }

    let signed = sign_psbt(&built.psbt, &TSS_SECRET)?;
    let (txid, seal_outpoint, tx) = h.engine.finalize_consolidation(&signed)?;
    assert_eq!(txid.to_string(), built.txid.to_string());

    for seal in &seals {
        assert_eq!(
            h.engine.ledger.seal(&seal.to_string()).map(|s| s.status),
            Some(SealStatus::Consumed),
            "input seal {seal} must be consumed"
        );
    }
    let new_seal = h
        .engine
        .ledger
        .seal(&seal_outpoint)
        .expect("consolidated seal registered");
    assert_eq!(new_seal.amount, 6_000);
    assert_eq!(new_seal.status, SealStatus::PendingMint);
    assert_eq!(new_seal.btc_value, 546);
    assert_eq!(seal_outpoint, format!("{txid}:1"));
    assert_eq!(tx.output[1].script_pubkey, *h.engine.shared_seal_script());

    // The consolidated seal becomes spendable once its anchor is mined and `sync` sees it.
    h.chain.lock().unwrap().add_tx(tx);
    h.engine.sync()?;
    assert_eq!(
        h.engine.ledger.seal(&seal_outpoint).map(|s| s.status),
        Some(SealStatus::Minted)
    );
    Ok(())
}

#[test]
fn below_the_threshold_is_a_no_op() -> Result<()> {
    // Three deposits yield three recipient seals plus the last change seal (now ledger-tracked),
    // i.e. four minted seals. Ask for one more than that.
    let (mut h, _seals) = three_seals("consolidate-threshold")?;
    let built = h.engine.build_consolidation(SYMBOL, 5, 8, 0, 2, &[])?;
    assert!(built.is_none(), "five seals required, only four exist");
    Ok(())
}

#[test]
fn refuses_non_seal_inputs() -> Result<()> {
    let (mut h, seals) = three_seals("consolidate-refuse")?;
    // One seal is below the two-input minimum.
    let err = h
        .engine
        .build_consolidation_from_seals(SYMBOL, &[seals[0].to_string()], 2, &[])
        .unwrap_err();
    assert!(
        err.downcast_ref::<NotEnoughSeals>().is_some(),
        "single seal must be rejected, got: {err:#}"
    );

    // A plain TSS UTXO is not an RGB seal in the ledger.
    let (funding, funding_out) = funding_tx(&h.tss_script, 100_000, 5);
    h.chain.lock().unwrap().add_tx(funding);
    let err = h
        .engine
        .build_consolidation_from_seals(
            SYMBOL,
            &[seals[0].to_string(), funding_out.to_string()],
            2,
            &[],
        )
        .unwrap_err();
    assert!(
        err.downcast_ref::<NotEnoughSeals>().is_some(),
        "a non-seal outpoint must be refused, got: {err:#}"
    );
    Ok(())
}

#[test]
fn fee_inputs_come_only_from_the_candidates() -> Result<()> {
    let (mut h, _seals) = three_seals("consolidate-candidates")?;
    // A large, spendable main-pool UTXO exists in the wallet view, but the caller supplied no
    // candidates: the build must fail rather than select it itself.
    let (pool_funding, _pool_out) = funding_tx(&h.tss_script, 1_000_000, 9);
    h.chain.lock().unwrap().add_tx(pool_funding);
    let err = h
        .engine
        .build_consolidation(SYMBOL, 3, 3, 0, 10, &[])
        .unwrap_err();
    assert!(
        err.downcast_ref::<FeeInputsInsufficient>().is_some(),
        "the sidecar must not select a main-pool fee input on its own, got: {err:#}"
    );

    // With a candidate the same consolidation builds.
    let (fee_tx, fee_outpoint) = funding_tx(&h.tss_script, 100_000, 10);
    h.chain.lock().unwrap().add_tx(fee_tx);
    let built = h.engine.build_consolidation(
        SYMBOL,
        3,
        3,
        0,
        10,
        &[fee_candidate(fee_outpoint, 100_000, &h.tss_script)],
    )?;
    assert!(built.is_some());
    Ok(())
}

/// No RGB change (3-output model): a sub-dust plain-change leftover must pull another candidate
/// or fail — never emit a dust output.
#[test]
fn change_zero_never_emits_sub_dust_plain_change() -> Result<()> {
    let (mut h, _seals) = three_seals("consolidate-subdust")?;
    // 3 seal inputs carry 3 × 546 = 1,638 sat. At 10 sat/vB:
    //   n=4 with a 4,398 sat candidate -> fee 5,390, total 6,036, leftover 100 sat (< 294 dust).
    let (fee_tx1, fee_out1) = funding_tx(&h.tss_script, 4_398, 78);
    let (fee_tx2, fee_out2) = funding_tx(&h.tss_script, 4_300, 79);
    {
        let mut chain = h.chain.lock().unwrap();
        chain.add_tx(fee_tx1);
        chain.add_tx(fee_tx2);
    }

    let err = h
        .engine
        .build_consolidation(
            SYMBOL,
            3,
            3,
            0,
            10,
            &[fee_candidate(fee_out1, 4_398, &h.tss_script)],
        )
        .unwrap_err();
    assert!(
        err.downcast_ref::<FeeInputsInsufficient>().is_some(),
        "a sub-dust leftover with no more candidates must fail with the typed error, got: {err:#}"
    );

    // A second candidate lifts the plain change to 3,310 sat (>= 294).
    let built = h
        .engine
        .build_consolidation(
            SYMBOL,
            3,
            3,
            0,
            10,
            &[
                fee_candidate(fee_out1, 4_398, &h.tss_script),
                fee_candidate(fee_out2, 4_300, &h.tss_script),
            ],
        )?
        .expect("threshold reached");
    assert_eq!(built.used_fee_inputs.len(), 2, "both candidates are spent");
    assert_eq!(
        built.psbt.unsigned_tx.output.len(),
        3,
        "opreturn + consolidated seal + plain change (3-output model unchanged)"
    );
    assert_eq!(built.psbt.unsigned_tx.output[1].value.to_sat(), 546);
    assert_eq!(built.psbt.unsigned_tx.output[2].value.to_sat(), 3_310);
    assert!(built.psbt.unsigned_tx.output[2].value.to_sat() >= 294);
    Ok(())
}

/// The shared seal script must be a distinct program from the per-user scripts: otherwise a
/// consolidation output could collide with a user's RGB seal script.
#[test]
fn shared_seal_script_is_distinct_from_user_scripts() -> Result<()> {
    let h = harness("consolidate-distinct")?;
    assert_ne!(h.engine.shared_seal_script(), h.engine.tss_script());
    assert_eq!(
        h.engine.shared_seal_script().as_bytes().len(),
        34,
        "the shared seal script must be a 34-byte v0 P2WSH program"
    );
    assert_eq!(
        h.engine.shared_seal_script().as_bytes()[0..2],
        [0x00, 0x20],
        "P2WSH program shape"
    );
    Ok(())
}
