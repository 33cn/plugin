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
use common::{
    data_dir, engine_config, funding_tx, open_engine, p2wpkh, pubkey_hex, start_mock_btcd,
    MockChain,
};
use rgb_sidecar::config::ContractDecl;
use rgb_sidecar::engine::{
    apply_expected_closed_seals, FeeInputCandidate, FeeInputsInsufficient, NotEnoughSeals,
    RgbEngine, RollbackFailurePhase,
};
use rgb_sidecar::validator::ValidatorEngine;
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
    rpc: String,
    dir: std::path::PathBuf,
    tss_pubkey: String,
    asset_id: String,
    genesis_hex: String,
}

fn harness(name: &str) -> Result<Harness> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (genesis_funding, genesis) = funding_tx(&tss_script, GENESIS_BTC, 1);
    chain.lock().unwrap().add_tx(genesis_funding);

    let dir = data_dir(name);
    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    let asset = engine.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, genesis)?;
    Ok(Harness {
        engine,
        chain,
        tss_script,
        genesis,
        rpc,
        dir,
        tss_pubkey,
        asset_id: asset.asset_id,
        genesis_hex: asset.genesis_consignment_hex,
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

/// S4: a consolidation build persists its seal reservations; a direct concurrent build cannot
/// reuse the seals, the reservation survives a sidecar restart, and finalize consumes/releases it.
#[test]
fn consolidation_reservation_survives_restart_and_finalize_releases_it() -> Result<()> {
    let (mut h, seals) = three_seals("consolidate-reservation")?;
    let (fee_tx, fee_out) = funding_tx(&h.tss_script, 100_000, 81);
    h.chain.lock().unwrap().add_tx(fee_tx);
    let fee = fee_candidate(fee_out, 100_000, &h.tss_script);
    let built = h
        .engine
        .build_consolidation(SYMBOL, 3, 3, 0, 10, std::slice::from_ref(&fee))?
        .expect("threshold reached");
    let input_seals = built.input_seals.clone();
    for s in &input_seals {
        assert!(
            h.engine.ledger.is_seal_reserved(s),
            "consolidation must persist a reservation for {s}"
        );
    }
    let err = h
        .engine
        .build_consolidation_from_seals(SYMBOL, &input_seals, 10, std::slice::from_ref(&fee))
        .expect_err("a second build must not reuse reserved consolidation seals");
    assert!(
        format!("{err:#}").contains("reserved"),
        "unexpected error: {err:#}"
    );

    // Restart: reservation and pending consolidation survive and finalize still works.
    let Harness {
        engine,
        chain,
        tss_script,
        rpc,
        dir,
        tss_pubkey,
        ..
    } = h;
    drop(engine);
    let mut engine = open_engine(&dir, &rpc, &tss_pubkey)?;
    for s in &input_seals {
        assert!(
            engine.ledger.is_seal_reserved(s),
            "reservation for {s} must survive restart"
        );
    }
    let err = engine
        .build_consolidation_from_seals(SYMBOL, &input_seals, 10, std::slice::from_ref(&fee))
        .expect_err("a build after restart must not reuse reserved seals");
    assert!(
        format!("{err:#}").contains("reserved"),
        "unexpected error: {err:#}"
    );

    let signed = sign_psbt(&built.psbt, &TSS_SECRET)?;
    let (_txid, seal_outpoint, tx) = engine.finalize_consolidation(&signed)?;
    for s in &input_seals {
        assert!(
            !engine.ledger.is_seal_reserved(s),
            "finalize must release reservation for {s}"
        );
        assert_eq!(
            engine.ledger.seal(s).map(|x| x.status),
            Some(SealStatus::Consumed)
        );
    }
    assert!(!engine
        .ledger
        .pending_consolidations
        .contains_key(&built.txid.to_string()));
    assert_eq!(tx.output[1].script_pubkey, *engine.shared_seal_script());
    assert_eq!(
        engine.ledger.seal(&seal_outpoint).map(|x| x.amount),
        Some(6_000)
    );
    // The fee candidate still needs to be spendable for the test's own bookkeeping only.
    let _ = (chain, tss_script, seals);
    Ok(())
}

/// S4: abandoning a pending consolidation releases its reservations so the same seals can be
/// built again immediately.
#[test]
fn abandon_consolidation_releases_reservations() -> Result<()> {
    let (mut h, seals) = three_seals("consolidate-abandon")?;
    let (fee_tx, fee_out) = funding_tx(&h.tss_script, 100_000, 82);
    h.chain.lock().unwrap().add_tx(fee_tx);
    let fee = fee_candidate(fee_out, 100_000, &h.tss_script);
    let built = h
        .engine
        .build_consolidation(SYMBOL, 3, 3, 0, 10, std::slice::from_ref(&fee))?
        .expect("threshold reached");
    let input_seals = built.input_seals.clone();
    assert!(h.engine.abandon_consolidation(&built.txid.to_string())?);
    assert!(!h.engine.abandon_consolidation(&built.txid.to_string())?);
    for s in &input_seals {
        assert!(!h.engine.ledger.is_seal_reserved(s));
        assert_eq!(
            h.engine.ledger.seal(s).map(|x| x.status),
            Some(SealStatus::Minted)
        );
    }
    let rebuilt = h.engine.build_consolidation_from_seals(
        SYMBOL,
        &input_seals,
        10,
        std::slice::from_ref(&fee),
    )?;
    assert_ne!(rebuilt.txid, built.txid);
    let _ = seals;
    Ok(())
}

/// S3: finalize_consolidation must also reject a signed PSBT whose caller-supplied prevouts
/// differ from the ones recorded at build time.
#[test]
fn finalize_consolidation_rejects_prevout_substitution() -> Result<()> {
    let (mut h, _seals) = three_seals("consolidate-prevout-substitution")?;
    let (fee_tx, fee_out) = funding_tx(&h.tss_script, 100_000, 83);
    h.chain.lock().unwrap().add_tx(fee_tx);
    let built = h
        .engine
        .build_consolidation(
            SYMBOL,
            3,
            3,
            0,
            10,
            &[fee_candidate(fee_out, 100_000, &h.tss_script)],
        )?
        .expect("threshold reached");
    let mut tampered = built.psbt.clone();
    // Tamper the fee input's prevout value, sign over it, and expect finalize to reject.
    let last = tampered.inputs.len() - 1;
    tampered.inputs[last]
        .witness_utxo
        .as_mut()
        .expect("fee witness utxo")
        .value = bitcoin::Amount::from_sat(99_999);
    let signed = sign_psbt(&tampered, &TSS_SECRET)?;
    let err = h
        .engine
        .finalize_consolidation(&signed)
        .expect_err("a substituted prevout must not finalize");
    assert!(
        format!("{err:#}").contains("prevout") && format!("{err:#}").contains("does not match"),
        "unexpected error: {err:#}"
    );
    for s in &built.input_seals {
        assert_eq!(
            h.engine.ledger.seal(s).map(|x| x.status),
            Some(SealStatus::Minted)
        );
        assert!(h.engine.ledger.is_seal_reserved(s));
    }
    Ok(())
}

/// A ledger write failure during finalize must roll back the Stock and ledger together: input
/// seals stay Minted/reserved, the pending build survives, the Stock has no state for the new
/// consolidated seal, and retrying the same signed PSBT succeeds once the ledger is writable.
#[test]
fn finalize_consolidation_rolls_back_when_ledger_save_fails() -> Result<()> {
    use rgbcore::ContractId;
    use std::str::FromStr;

    let (mut h, _seals) = three_seals("consolidate-save-fail")?;
    let (fee_tx, fee_out) = funding_tx(&h.tss_script, 100_000, 84);
    h.chain.lock().unwrap().add_tx(fee_tx);
    let built = h
        .engine
        .build_consolidation(
            SYMBOL,
            3,
            3,
            0,
            10,
            &[fee_candidate(fee_out, 100_000, &h.tss_script)],
        )?
        .expect("threshold reached");
    let signed = sign_psbt(&built.psbt, &TSS_SECRET)?;
    let tx = signed.clone().extract_tx()?;
    let txid = tx.compute_txid();
    let txid_str = txid.to_string();
    let seal_vout = tx
        .output
        .iter()
        .position(|o| o.script_pubkey == *h.engine.shared_seal_script())
        .expect("consolidation pays the shared seal script");
    let consolidated_outpoint = format!("{txid}:{seal_vout}");
    let asset_id = h.engine.ledger.asset(SYMBOL).unwrap().asset_id.clone();
    let contract_id = ContractId::from_str(&asset_id)?;

    // Make the ledger's atomic stage file uncreatable (it is a directory).
    let blocker = h.dir.join("ledger.json.tmp");
    std::fs::create_dir(&blocker)?;
    let err = h
        .engine
        .finalize_consolidation(&signed)
        .expect_err("a failed ledger save must fail finalize");
    assert!(
        format!("{err:#}").contains("ledger.json.tmp"),
        "unexpected error: {err:#}"
    );

    for s in &built.input_seals {
        assert_eq!(
            h.engine.ledger.seal(s).map(|x| x.status),
            Some(SealStatus::Minted),
            "failed finalize must not consume {s}"
        );
        assert!(
            h.engine.ledger.is_seal_reserved(s),
            "failed finalize must restore the reservation for {s}"
        );
        assert_eq!(
            h.engine
                .ledger
                .pending_seal_reservations
                .get(s)
                .map(String::as_str),
            Some(txid_str.as_str())
        );
    }
    assert!(h
        .engine
        .ledger
        .pending_consolidations
        .contains_key(&txid_str));
    assert!(!h.engine.ledger.seals.contains_key(&consolidated_outpoint));

    let assignments = h.engine.stock()?.contract_assignments_for(
        contract_id,
        [bitcoin::OutPoint {
            txid,
            vout: seal_vout as u32,
        }],
    )?;
    let count: usize = assignments.values().map(|m| m.len()).sum();
    assert_eq!(
        count, 0,
        "failed finalize must roll back the Stock merge at {consolidated_outpoint}"
    );

    std::fs::remove_dir(&blocker)?;
    let (retry_txid, seal_outpoint, _tx) = h.engine.finalize_consolidation(&signed)?;
    assert_eq!(retry_txid.to_string(), txid_str);
    assert_eq!(seal_outpoint, consolidated_outpoint);
    for s in &built.input_seals {
        assert_eq!(
            h.engine.ledger.seal(s).map(|x| x.status),
            Some(SealStatus::Consumed)
        );
        assert!(!h.engine.ledger.is_seal_reserved(s));
    }
    assert!(!h
        .engine
        .ledger
        .pending_consolidations
        .contains_key(&txid_str));
    assert_eq!(
        h.engine
            .ledger
            .seal(&consolidated_outpoint)
            .map(|x| x.status),
        Some(SealStatus::PendingMint)
    );
    let assignments = h.engine.stock()?.contract_assignments_for(
        contract_id,
        [bitcoin::OutPoint {
            txid,
            vout: seal_vout as u32,
        }],
    )?;
    let count: usize = assignments.values().map(|m| m.len()).sum();
    assert!(
        count > 0,
        "retried finalize must merge the transition into the Stock"
    );
    Ok(())
}

/// A failed reopen inside rollback must fail closed: the engine is poisoned, the ledger is
/// unchanged, and every later stock-using operation — including a retry — is refused instead of
/// running on an empty placeholder Stock.
#[test]
fn finalize_consolidation_rollback_reopen_failure_poisons_engine() -> Result<()> {
    let (mut h, _seals) = three_seals("consolidate-reopen-fail")?;
    let (fee_tx, fee_out) = funding_tx(&h.tss_script, 100_000, 84);
    h.chain.lock().unwrap().add_tx(fee_tx);
    let built = h
        .engine
        .build_consolidation(
            SYMBOL,
            3,
            3,
            0,
            10,
            &[fee_candidate(fee_out, 100_000, &h.tss_script)],
        )?
        .expect("threshold reached");
    let signed = sign_psbt(&built.psbt, &TSS_SECRET)?;
    let tx = signed.clone().extract_tx()?;
    let txid = tx.compute_txid();
    let txid_str = txid.to_string();
    let seal_vout = tx
        .output
        .iter()
        .position(|o| o.script_pubkey == *h.engine.shared_seal_script())
        .expect("consolidation pays the shared seal script");
    let consolidated_outpoint = format!("{txid}:{seal_vout}");

    let blocker = h.dir.join("ledger.json.tmp");
    std::fs::create_dir(&blocker)?;
    h.engine
        .fail_next_rollback_for_test(RollbackFailurePhase::Reopen);
    let err = h
        .engine
        .finalize_consolidation(&signed)
        .expect_err("a failed reopen during rollback must fail finalize");
    let msg = format!("{err:#}");
    assert!(
        msg.contains("ledger.json.tmp")
            && msg.contains("reopen RGB stock after rollback failed")
            && msg.contains("poisoned"),
        "unexpected error: {msg}"
    );

    assert!(h.engine.is_stock_poisoned());
    assert!(
        h.engine.stock().is_err(),
        "a poisoned engine must not expose its stock"
    );
    for s in &built.input_seals {
        assert_eq!(
            h.engine.ledger.seal(s).map(|x| x.status),
            Some(SealStatus::Minted),
            "failed finalize must not consume {s}"
        );
        assert!(h.engine.ledger.is_seal_reserved(s));
    }
    assert!(h
        .engine
        .ledger
        .pending_consolidations
        .contains_key(&txid_str));
    assert!(!h.engine.ledger.seals.contains_key(&consolidated_outpoint));

    std::fs::remove_dir(&blocker)?;
    let retry = h
        .engine
        .finalize_consolidation(&signed)
        .expect_err("retrying finalize on a poisoned engine must be refused");
    let receive = h
        .engine
        .create_receive(SYMBOL, 1_000, None, None)
        .expect_err("create_receive on a poisoned engine must be refused");
    let save = h
        .engine
        .save()
        .expect_err("ledger save on a poisoned engine must be refused");
    let stock = h.engine.stock().expect_err("stock access must be refused");
    for msg in [
        format!("{retry:#}"),
        format!("{receive:#}"),
        format!("{save:#}"),
        format!("{stock:#}"),
    ] {
        assert!(
            msg.contains("RGB stock is unavailable")
                && msg.contains("poisoned")
                && msg.contains("Restart"),
            "unexpected poisoned error: {msg}"
        );
    }
    // The contract is still in the live ledger; only stock access is refused.
    assert!(h.engine.ledger.asset(SYMBOL).is_some());
    Ok(())
}

/// The consolidation consignment is the RGB transition carried to signing nodes: it must close
/// exactly the PSBT seal inputs, open the total amount on the shared seal script anchored at the
/// PSBT txid, and validate on a validator-profile sidecar that holds no local anchor cache and
/// no Stock contract state (expected_closed_seals resolves from the consignment itself).
#[test]
fn consolidation_consignment_binds_inputs_and_validates_on_a_validator() -> Result<()> {
    let (mut h, seals) = three_seals("consolidate-consignment")?;
    let (fee_tx, fee_outpoint) = funding_tx(&h.tss_script, 100_000, 82);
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
    let input_seals: Vec<String> = seals.iter().map(|o| o.to_string()).collect();
    let mut sorted_input_seals = input_seals.clone();
    sorted_input_seals.sort();
    let shared = h.engine.shared_seal_script().clone();

    let insp = h.engine.validate_consignment(
        &built.consignment,
        Some(built.total_amount),
        Some(&shared),
    )?;
    assert!(
        insp.valid,
        "consolidation consignment must validate: {:?}",
        insp.error
    );
    let mut terminal = insp.terminal_closed_seals.clone();
    terminal.sort();
    assert_eq!(
        terminal, sorted_input_seals,
        "the terminal transition must close exactly the PSBT seal inputs"
    );
    assert_eq!(
        insp.recipient_seal.as_deref(),
        Some(format!("{}:1", built.txid).as_str()),
        "the opened seal must be anchored at the consolidation txid"
    );
    assert_eq!(
        insp.recipient_seal_script.as_deref(),
        Some(shared.as_bytes()),
        "the opened seal must pay the shared seal script"
    );
    let mut checked = insp.clone();
    apply_expected_closed_seals(&mut checked, &input_seals);
    assert!(checked.valid, "expected input seals must match");
    let mut wrong = insp.clone();
    apply_expected_closed_seals(&mut wrong, &["00".repeat(32) + ":0"]);
    assert!(!wrong.valid, "a mismatched expected seal set must fail");

    // Validator profile: no local_anchors, no contract state in the stock, and the anchor is not
    // on btcd; validation + closed-seal resolution must still work from the consignment.
    let vcfg = || {
        let mut cfg = engine_config(
            &data_dir("consolidate-consignment-validator"),
            &h.rpc,
            &h.tss_pubkey,
        );
        cfg.contracts = vec![ContractDecl {
            symbol: SYMBOL.to_string(),
            asset_id: h.asset_id.clone(),
            genesis_consignment: Some(h.genesis_hex.clone()),
            genesis_consignment_file: None,
        }];
        cfg
    };
    let validator = ValidatorEngine::open(vcfg())?;
    let vinsp = validator.validate_consignment(
        &built.consignment,
        Some(built.total_amount),
        Some(&shared),
    )?;
    assert!(
        vinsp.valid,
        "validator must validate the unbroadcast consolidation consignment: {:?}",
        vinsp.error
    );
    assert_eq!(
        vinsp.terminal_closed_seals.len(),
        input_seals.len(),
        "validator must resolve every closed seal from the consignment"
    );
    assert!(
        vinsp
            .terminal_closed_seals
            .iter()
            .all(|s| input_seals.contains(s)),
        "validator closed seals must equal the PSBT input seals: {:?}",
        vinsp.terminal_closed_seals
    );
    assert_eq!(
        vinsp.recipient_seal_script.as_deref(),
        Some(shared.as_bytes())
    );
    let mut vchecked = vinsp.clone();
    apply_expected_closed_seals(&mut vchecked, &input_seals);
    assert!(
        vchecked.valid,
        "validator must enforce the expected input seals"
    );
    Ok(())
}
