//! BFA (`BridgedFungibleAsset`) issuance, minting and — the point of this file — mint-event
//! validation.
//!
//! IFA is minted once, at genesis: `issuedSupply` and the `assetOwner` allocation are fixed there.
//! BFA is the opposite: genesis declares ticker/name/precision and grants only a `mintRight`,
//! supply starts at 0, and every token comes from a later `mint` transition. Two things therefore
//! must be true of the validation path:
//!
//! * it must read the BFA schema (precision/ticker from the top-level globals, supply 0 at
//!   genesis), not treat the contract as an IFA with a missing `spec`; and
//! * it must actually validate a `mint` — the mint right is an input (so only its holder can mint
//!   it, and only once), the outputs must equal `issuedSupply`, and the bridge lock the script
//!   pushes as a claim must be confirmed. A deployment with no claim resolver must refuse, never
//!   silently accept.

mod common;

use std::str::FromStr;

use anyhow::{anyhow, Result};
use bitcoin::absolute::LockTime;
use bitcoin::{OutPoint, Psbt, ScriptBuf, Sequence, Transaction, TxIn, TxOut, Witness};
use common::{data_dir, funding_tx, open_engine, p2wpkh, pubkey_hex, start_mock_btcd};
use psrgbt::{RgbOutExt, RgbPsbtExt};
use rgb_sidecar::engine::RgbEngine;
use rgbcore::prelude::Operation;
use rgbcore::validation::Claim;
use rgbcore::{ContractId, Opout};
use rgbstd::containers::{ClaimResolverError, ResolveClaim};
use rgbstd::contract::{AllocatedState, ContractBuilder, FilterIncludeAll, IssuerWrapper};
use rgbstd::invoice::{Amount, Precision};
use rgbstd::stl::{
    BlockNumber, BridgeLocation, ContractTerms, EvmAddress, EvmContract, Name, RicardianContract,
    UnicodeTicker,
};
use rgbstd::txout::{BlindSeal, CloseMethod, TxPtr};
use rgbstd::Identity;
use rgbstd::OutputSeal;
use schemata::BridgedFungibleAsset;

const TSS_SECRET: [u8; 32] = [0x11; 32];
const SYMBOL: &str = "USDT";
const TICKER: &str = "USDT";
const NAME: &str = "Bridged Test USD";
const PRECISION: Precision = Precision::Micro; // 6, the real USDT case
const MINTED: u64 = 250_000_000; // 250 USDT at precision 6
const BEFORE_BLOCK: u64 = 42;
const GENESIS_BTC: u64 = 100_000;

fn test_bridge() -> BridgeLocation {
    BridgeLocation::Evm(EvmContract {
        chain_id: 1,
        address: EvmAddress::from_str("0xdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
            .expect("invalid EVM address"),
    })
}

/// Build a BFA genesis consignment: descriptive globals plus a single `mintRight`, no allocation.
fn bfa_genesis(outpoint: OutPoint) -> Result<Vec<u8>> {
    let mint_right = BlindSeal::<bitcoin::Txid>::new_random(outpoint.txid, outpoint.vout);
    let terms = ContractTerms {
        text: RicardianContract::default(),
        media: None,
    };
    let builder = ContractBuilder::with(
        Identity::default(),
        BridgedFungibleAsset::schema_rules(),
        rgb_sidecar::invoice::network_to_chainnet(bitcoin::Network::Regtest),
    )
    .add_global_state("ticker", UnicodeTicker::from_str(TICKER)?)?
    .add_global_state("name", Name::from_str(NAME)?)?
    .add_global_state("precision", PRECISION)?
    .add_global_state("terms", terms)?
    .add_global_state("bridgeLocation", test_bridge())?
    .add_rights("mintRight", mint_right)?;
    let contract: rgbstd::containers::Contract =
        builder.issue_contract()?.into_consignment().into_contract();
    rgb_sidecar::invoice::consignment_to_bytes(&contract)
}

struct MintInputs {
    /// The opout of the mint right this transition spends.
    mint_opout: Opout,
    /// The outpoint that seal lives at (spent by the carrier transaction).
    mint_outpoint: OutPoint,
}

fn mint_right(engine: &RgbEngine, contract_id: ContractId) -> Result<MintInputs> {
    let wrapper = engine
        .stock()?
        .contract_wrapper::<BridgedFungibleAsset>(contract_id)
        .map_err(|e| anyhow!("read BFA contract: {e:?}"))?;
    let right = wrapper
        .mint_rights(&FilterIncludeAll)
        .next()
        .transpose()
        .map_err(|e| anyhow!("read mintRight: {e}"))?
        .ok_or_else(|| anyhow!("no live mintRight"))?;
    Ok(MintInputs {
        mint_opout: right.opout,
        mint_outpoint: right.seal.to_outpoint(),
    })
}

struct BuiltMint {
    consignment: Vec<u8>,
    expected: Claim,
}

/// Build a `mint` transition and commit it to a carrier transaction.
///
/// `issued_supply` is separate from `output_amount` on purpose: a valid mint has them equal (the
/// schema script enforces it), and the wrong-amount test needs to build the mismatch.
#[allow(clippy::too_many_arguments)]
fn build_mint(
    engine: &RgbEngine,
    chain: &std::sync::Arc<std::sync::Mutex<common::MockChain>>,
    contract_id: ContractId,
    spend_outpoint: OutPoint,
    input_opout: Opout,
    issued_supply: u64,
    output_amount: u64,
    before_block: u64,
    recipient_script: &ScriptBuf,
) -> Result<BuiltMint> {
    let mut builder = engine
        .stock()?
        .transition_builder(contract_id, "mint")
        .map_err(|e| anyhow!("transition_builder: {e:?}"))?;
    builder = builder.add_metadata("beforeBlock", BlockNumber::from(before_block))?;
    builder = builder.add_global_state("issuedSupply", Amount::from(issued_supply))?;
    builder = builder.add_input(input_opout, AllocatedState::Void)?;
    let recipient_seal = BlindSeal::<TxPtr>::new_random_vout(1);
    builder =
        builder.add_fungible_state("assetOwner", recipient_seal, Amount::from(output_amount))?;
    let transition = builder.complete_transition()?;
    let opid = transition.id();

    // The mint right's seal is the carrier input; a fresh OP_RETURN output hosts the commitment.
    let tx = Transaction {
        version: bitcoin::transaction::Version::TWO,
        lock_time: LockTime::ZERO,
        input: vec![TxIn {
            previous_output: spend_outpoint,
            script_sig: ScriptBuf::new(),
            sequence: Sequence::MAX,
            witness: Witness::new(),
        }],
        output: vec![
            TxOut {
                value: bitcoin::Amount::from_sat(0),
                script_pubkey: ScriptBuf::new_op_return([]),
            },
            TxOut {
                value: bitcoin::Amount::from_sat(546),
                script_pubkey: recipient_script.clone(),
            },
        ],
    };
    let mut psbt = Psbt::from_unsigned_tx(tx)?;
    psbt.push_rgb_transition(transition)?;
    psbt.outputs[0].set_opret_host();
    psbt.outputs[0].set_mpc_entropy(7)?;
    psbt.set_rgb_close_method(CloseMethod::OpretFirst);
    let fascia = psbt.rgb_commit()?;
    let txid = psbt.get_txid();
    // The chain resolver needs the carrier transaction to look the witness up. On a real chain it
    // is broadcast; here the mock node plays that role.
    chain.lock().unwrap().add_tx(psbt.unsigned_tx.clone());

    let outputs = vec![OutputSeal::with(txid, 1)];
    let (consignment, _proofs) = engine
        .stock()?
        .transfer_from_fascia(contract_id, outputs, [], [], &fascia, None)
        .map_err(|e| anyhow!("transfer_from_fascia: {e:?}"))?;
    Ok(BuiltMint {
        consignment: rgb_sidecar::invoice::consignment_to_bytes(&consignment)?,
        expected: Claim::Lock {
            opid,
            witness_id: txid,
            amount: issued_supply,
            before_block,
        },
    })
}

/// A resolver that confirms exactly one claim — the one the mint under test is expected to push.
struct ConfirmClaim(Claim);

impl ResolveClaim for ConfirmClaim {
    fn evm_chain_id(&self) -> Result<u64, ClaimResolverError> {
        Ok(1)
    }

    fn is_confirmed(
        &self,
        _location: &BridgeLocation,
        claim: &Claim,
    ) -> Result<bool, ClaimResolverError> {
        Ok(claim == &self.0)
    }
}

fn open_no_rpc(name: &str, rpc: &str, tss_pubkey: &str) -> Result<RgbEngine> {
    open_engine(&data_dir(name), rpc, tss_pubkey)
}

fn engine_with_bfa(
    name: &str,
    rpc: &str,
    chain: &std::sync::Arc<std::sync::Mutex<common::MockChain>>,
) -> Result<(RgbEngine, ContractId, OutPoint)> {
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (funding, outpoint) = funding_tx(&tss_script, GENESIS_BTC, 1);
    chain.lock().unwrap().add_tx(funding);
    let bytes = bfa_genesis(outpoint)?;
    let mut engine = open_no_rpc(name, rpc, &tss_pubkey)?;
    let asset = engine.adopt_contract(&bytes, SYMBOL, None)?;
    Ok((engine, ContractId::from_str(&asset.asset_id)?, outpoint))
}

// =====================================================================
// Reading a BFA contract: precision and ticker come from its own globals
// =====================================================================

#[test]
fn a_bfa_genesis_describes_itself_and_has_zero_supply() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let (engine, contract_id, _outpoint) = engine_with_bfa("bfa-describe", &rpc, &chain)?;

    let asset = engine
        .ledger
        .asset(SYMBOL)
        .cloned()
        .ok_or_else(|| anyhow!("asset not adopted"))?;
    assert_eq!(asset.schema, "BridgedFungibleAsset");
    assert_eq!(
        asset.precision,
        Some(6),
        "BFA precision is its top-level `precision` global, not an IFA `spec`"
    );
    assert_eq!(
        asset.issued_supply, 0,
        "BFA genesis mints nothing; supply exists only after a mint transition"
    );

    // The ticker/name are globals too, readable from the contract the Stock holds.
    let wrapper = engine
        .stock()?
        .contract_wrapper::<BridgedFungibleAsset>(contract_id)
        .map_err(|e| anyhow!("contract_wrapper: {e:?}"))?;
    assert_eq!(wrapper.ticker().to_string(), TICKER);
    assert_eq!(wrapper.name().to_string(), NAME);
    assert_eq!(wrapper.precision(), PRECISION);
    assert!(
        wrapper.mint_rights(&FilterIncludeAll).next().is_some(),
        "genesis grants a mint right"
    );

    Ok(())
}

/// Receiving a BFA must advertise the **BFA** schema in its invoice. The receive path used to
/// hard-code the IFA schema id, which would hand a payer instructions for the wrong contract kind.
#[test]
fn a_bfa_receive_invoice_advertises_the_bfa_schema() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let (mut engine, _contract_id, _outpoint) = engine_with_bfa("bfa-invoice", &rpc, &chain)?;
    let created = engine.create_receive(SYMBOL, 1, None, None)?;
    let parsed = rgb_sidecar::invoice::parse_invoice(&created.invoice)?;
    assert_eq!(
        parsed.schema_id,
        Some(schemata::BFA_SCHEMA_ID),
        "the invoice must name the schema the adopted contract commits to"
    );
    Ok(())
}

// =====================================================================
// A valid mint is validated (not skipped) and its event lands in the Stock
// =====================================================================

#[test]
fn a_valid_mint_is_validated_against_its_lock_claim() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let (engine, contract_id, _outpoint) = engine_with_bfa("bfa-valid-mint", &rpc, &chain)?;
    let mint = mint_right(&engine, contract_id)?;
    let (_addr, recipient_script) = p2wpkh(&[0x22; 32]);
    let built = build_mint(
        &engine,
        &chain,
        contract_id,
        mint.mint_outpoint,
        mint.mint_opout,
        MINTED,
        MINTED,
        BEFORE_BLOCK,
        &recipient_script,
    )?;

    let mut engine = engine;
    engine.set_claim_resolver(Box::new(ConfirmClaim(built.expected.clone())));
    let insp = engine.validate_consignment(&built.consignment, None, None)?;
    assert!(
        insp.valid,
        "a well-formed mint must validate: {:?}",
        insp.error
    );

    // The mint's own claim is part of what was validated: a resolver confirming a *different*
    // amount must make the same consignment fail. Validation is pure, so re-running it against a
    // deliberately wrong bridge view is conclusive.
    let wrong = match &built.expected {
        Claim::Lock {
            opid,
            witness_id,
            before_block,
            ..
        } => Claim::Lock {
            opid: *opid,
            witness_id: *witness_id,
            amount: MINTED + 1,
            before_block: *before_block,
        },
    };
    engine.set_claim_resolver(Box::new(ConfirmClaim(wrong)));
    let insp = engine.validate_consignment(&built.consignment, None, None)?;
    assert!(
        !insp.valid,
        "a claim the bridge did not confirm must not validate"
    );

    Ok(())
}

// =====================================================================
// Invalid mints are refused
// =====================================================================

#[test]
fn a_mint_whose_outputs_do_not_equal_issued_supply_is_refused() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let (engine, contract_id, _outpoint) = engine_with_bfa("bfa-wrong-amount", &rpc, &chain)?;
    let mint = mint_right(&engine, contract_id)?;
    let (_addr, recipient_script) = p2wpkh(&[0x22; 32]);
    let built = build_mint(
        &engine,
        &chain,
        contract_id,
        mint.mint_outpoint,
        mint.mint_opout,
        MINTED,
        MINTED - 1, // outputs say less than the declared issuedSupply
        BEFORE_BLOCK,
        &recipient_script,
    )?;

    let mut engine = engine;
    engine.set_claim_resolver(Box::new(ConfirmClaim(built.expected.clone())));
    let insp = engine.validate_consignment(&built.consignment, None, None)?;
    assert!(
        !insp.valid,
        "a mint whose output sum differs from issuedSupply must be rejected"
    );
    let msg = insp.error.unwrap_or_default();
    assert!(
        !msg.is_empty(),
        "the refusal must carry the consensus failure, not be silent"
    );
    Ok(())
}

#[test]
fn a_mint_spending_something_other_than_a_mint_right_is_refused() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let (mut engine, contract_id, _outpoint) = engine_with_bfa("bfa-unauthorized", &rpc, &chain)?;
    let (_addr, recipient_script) = p2wpkh(&[0x22; 32]);

    // Give the contract a real asset allocation by minting once...
    engine.mint_bfa(SYMBOL, MINTED, BEFORE_BLOCK, &recipient_script)?;
    let allocation = {
        let wrapper = engine
            .stock()?
            .contract_wrapper::<BridgedFungibleAsset>(contract_id)
            .map_err(|e| anyhow!("contract_wrapper: {e:?}"))?;
        let next = wrapper
            .allocations(&FilterIncludeAll)
            .next()
            .transpose()
            .map_err(|e| anyhow!("read allocation: {e}"))?;
        next.ok_or_else(|| anyhow!("no minted allocation"))?
    };

    // ...then build a second "mint" that spends that asset allocation instead of a mint right.
    // The transition is well-formed enough for the consignment builder, and the schema must
    // reject it: only `mintRight` may be an input of a `mint`.
    let built = build_mint(
        &engine,
        &chain,
        contract_id,
        allocation.seal.to_outpoint(),
        allocation.opout,
        MINTED,
        MINTED,
        BEFORE_BLOCK + 1,
        &recipient_script,
    )?;

    engine.set_claim_resolver(Box::new(ConfirmClaim(built.expected.clone())));
    let insp = engine.validate_consignment(&built.consignment, None, None)?;
    assert!(
        !insp.valid,
        "a mint that spends an asset allocation instead of a mint right must be rejected"
    );
    Ok(())
}

#[test]
fn a_mint_without_a_configured_claim_resolver_is_refused() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let (engine, contract_id, _outpoint) = engine_with_bfa("bfa-no-resolver", &rpc, &chain)?;
    let mint = mint_right(&engine, contract_id)?;
    let (_addr, recipient_script) = p2wpkh(&[0x22; 32]);
    let built = build_mint(
        &engine,
        &chain,
        contract_id,
        mint.mint_outpoint,
        mint.mint_opout,
        MINTED,
        MINTED,
        BEFORE_BLOCK,
        &recipient_script,
    )?;

    let mut engine = engine;
    // No `set_claim_resolver`: the mint's lock claim cannot be confirmed.
    let insp = engine.validate_consignment(&built.consignment, None, None)?;
    assert!(
        !insp.valid,
        "an unconfirmed claim must never be accepted as valid"
    );
    let msg = insp.error.unwrap_or_default();
    assert!(
        msg.contains("claim resolver"),
        "the refusal must name the missing claim resolver, got: {msg}"
    );
    Ok(())
}

// =====================================================================
// The issuer-side tool path: issue + mint + land it in the sidecar state
// =====================================================================

#[test]
fn mint_bfa_issues_lands_the_event_and_consumes_the_mint_right() -> Result<()> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (funding, _outpoint) = funding_tx(&tss_script, GENESIS_BTC, 1);
    chain.lock().unwrap().add_tx(funding);

    let mut engine = open_engine(&data_dir("bfa-mint-tool"), &rpc, &tss_pubkey)?;
    let asset = engine.issue_bfa_asset(SYMBOL, TICKER, NAME, 6, test_bridge())?;
    assert_eq!(asset.schema, "BridgedFungibleAsset");
    assert_eq!(asset.precision, Some(6));
    assert_eq!(asset.issued_supply, 0);

    let (_recipient_addr, recipient_script) = p2wpkh(&[0x22; 32]);
    let outcome = engine.mint_bfa(SYMBOL, MINTED, BEFORE_BLOCK, &recipient_script)?;
    assert_eq!(outcome.amount, MINTED as i64);

    // The event is in the Stock: the contract now reports the minted supply, and the mint right
    // has been consumed.
    let contract_id = ContractId::from_str(&asset.asset_id)?;
    let wrapper = engine
        .stock()?
        .contract_wrapper::<BridgedFungibleAsset>(contract_id)
        .map_err(|e| anyhow!("contract_wrapper: {e:?}"))?;
    assert_eq!(wrapper.total_issued_supply().value(), MINTED);

    // ...and in the ledger: the minted output is a pending seal.
    let seal = engine
        .ledger
        .seal(&outcome.recipient_outpoint)
        .ok_or_else(|| anyhow!("minted seal not recorded in the ledger"))?;
    assert_eq!(seal.amount, MINTED as i64);
    assert_eq!(seal.asset_symbol, SYMBOL);
    assert_eq!(engine.get_balance(SYMBOL), (0, MINTED as i64));

    // A second mint re-spends the same mint right. RGB consensus alone would let the Stock index
    // a second spender (it keeps conflicting spenders for reorg handling); the sidecar's
    // single-use check is what refuses the duplicate.
    let err = engine
        .mint_bfa(SYMBOL, MINTED, BEFORE_BLOCK + 1, &recipient_script)
        .expect_err("a consumed mint right must not allow a second mint");
    assert!(
        format!("{err:#}").contains("already spent"),
        "the duplicate mint must be refused as a double spend, got: {err:#}"
    );

    Ok(())
}
