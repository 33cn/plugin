//! What a sidecar does with the state files it is handed at startup (task #60, the first step of
//! backup/restore).
//!
//! A backup is only worth taking if the state on disk cannot be *torn*, and if a torn one is
//! impossible to mistake for a healthy one. The stock is now a single SQLite database
//! (`stock/rgb-stock.sqlite`), so atomicity comes from SQL transactions; what remains this
//! module's job is to pin the open path:
//!
//! 1. a database that cannot be read fails the start — it is never swapped for an empty stock
//!    next to a `ledger.json` that still lists its assets;
//! 2. the pre-0.11.2 three-file store is refused by name, not silently ignored;
//! 3. a write that cannot complete reports the failure and leaves the ledger where it was.
//!
//! These tests drive the real files on disk: they adopt a contract so the state is non-trivial,
//! close the engine, then damage the directory the way a crash, a disk rollback or a partial
//! restore would, and pin what the next start does.

mod common;

use anyhow::Result;
use bitcoin::hex::FromHex;
use common::{
    data_dir, declarations_file, engine_config, funding_tx, open_engine, p2wpkh, pubkey_hex,
    start_mock_btcd,
};
use rgb_sidecar::engine::RgbEngine;
use rgb_sidecar::store::{stock_path, DB_FILE, LEGACY_FILES};
use rgbcore::ContractId;
use serde_json::json;
use std::str::FromStr;

const TSS_SECRET: [u8; 32] = [0x11; 32];
const SYMBOL: &str = "USDT";
const ISSUED: i64 = 100_000_000;
const GENESIS_BTC: u64 = 700;

/// An engine with one adopted contract and a non-empty stock, plus its contract's genesis bytes
/// and asset id. The engine is dropped so the caller starts from what is on disk.
struct Fixture {
    rpc: String,
    tss_pubkey: String,
    dir: std::path::PathBuf,
    asset_id: String,
    genesis_hex: String,
    /// A second contract, issued but **not** adopted: adopting it is a real Stock mutation.
    other_asset_id: String,
    other_genesis_hex: String,
}

fn fixture(name: &str) -> Result<Fixture> {
    let (rpc, chain) = start_mock_btcd();
    let tss_pubkey = pubkey_hex(&TSS_SECRET);
    let (_addr, tss_script) = p2wpkh(&TSS_SECRET);
    let (funding, outpoint) = funding_tx(&tss_script, GENESIS_BTC, 1);
    let (other_funding, other_outpoint) = funding_tx(&tss_script, GENESIS_BTC, 2);
    {
        let mut c = chain.lock().unwrap();
        c.add_tx(funding);
        c.add_tx(other_funding);
    }

    let dir = data_dir(name);
    let mut issuer = open_engine(&data_dir(&format!("{name}-issuer")), &rpc, &tss_pubkey)?;
    let published = issuer.issue_asset_at(SYMBOL, "Tether USD", 8, ISSUED as u64, outpoint)?;
    let other = issuer.issue_asset_at("USDT2", "Second USD", 8, ISSUED as u64, other_outpoint)?;

    // …and a sidecar that only *adopts* it, so its ledger and its stock are both populated.
    let mut engine = RgbEngine::open(engine_config(&dir, &rpc, &tss_pubkey))?;
    engine.adopt_contract(
        &Vec::<u8>::from_hex(&published.genesis_consignment_hex)?,
        SYMBOL,
        Some(&published.asset_id),
    )?;
    drop(engine);

    Ok(Fixture {
        rpc,
        tss_pubkey,
        dir,
        asset_id: published.asset_id,
        genesis_hex: published.genesis_consignment_hex,
        other_asset_id: other.asset_id,
        other_genesis_hex: other.genesis_consignment_hex,
    })
}

impl Fixture {
    fn open(&self) -> Result<RgbEngine> {
        RgbEngine::open(engine_config(&self.dir, &self.rpc, &self.tss_pubkey))
    }

    fn stock_file(&self, name: &str) -> std::path::PathBuf {
        self.dir.join("stock").join(name)
    }

    fn database(&self) -> std::path::PathBuf {
        stock_path(&self.dir.join("stock"))
    }
}

/// The control case: a brand-new data directory is not "damage", it is a first start.
#[test]
fn a_fresh_data_dir_starts() -> Result<()> {
    let (rpc, _chain) = start_mock_btcd();
    let dir = data_dir("startup-fresh");
    let engine = RgbEngine::open(engine_config(&dir, &rpc, &pubkey_hex(&TSS_SECRET)))?;
    assert!(
        engine.ledger.assets.is_empty(),
        "a fresh sidecar has no assets"
    );
    assert!(engine.list_seals(SYMBOL).is_empty(), "and no seals");
    eprintln!("[probe] fresh data dir {}: sidecar started", dir.display());
    Ok(())
}

/// A truncated database is the shape a crash-mid-write or a disk rollback leaves behind. The
/// start must fail, and the error must say which file and why.
#[test]
fn a_truncated_stock_database_fails_the_start() -> Result<()> {
    let fx = fixture("startup-truncated")?;
    let db = fx.database();
    let whole = std::fs::read(&db)?;
    std::fs::write(&db, &whole[..whole.len() / 2])?;

    let err = match fx.open() {
        Ok(_) => panic!("a truncated stock must not start"),
        Err(e) => e,
    };
    let msg = format!("{err:#}");
    eprintln!("[probe] startup with a truncated {DB_FILE} refused with:\n{msg}");
    assert!(msg.contains(DB_FILE), "must name the file: {msg}");
    assert!(
        msg.contains("refusing to start"),
        "must refuse, not degrade: {msg}"
    );
    assert!(
        msg.contains("cannot open") || msg.contains("database") || msg.contains("storage"),
        "must give a storage reason: {msg}"
    );
    Ok(())
}

/// The three files written by rgb-ops 0.11.1 are not readable by this build. They must be named
/// and refused: silently ignoring them would start an empty RGB state next to a populated ledger.
#[test]
fn legacy_0111_store_files_refuse_the_start() -> Result<()> {
    let fx = fixture("startup-legacy")?;
    for name in LEGACY_FILES {
        std::fs::write(fx.stock_file(name), b"rgb-ops 0.11.1 state")?;
    }

    let err = match fx.open() {
        Ok(_) => panic!("a legacy stock must not start"),
        Err(e) => e,
    };
    let msg = format!("{err:#}");
    eprintln!("[probe] startup with legacy 0.11.1 files refused with:\n{msg}");
    for name in LEGACY_FILES {
        assert!(msg.contains(name), "must name {name}: {msg}");
    }
    assert!(
        msg.contains("0.11.1"),
        "must say where they came from: {msg}"
    );
    assert!(
        msg.contains("cannot read the old format"),
        "must refuse explicitly: {msg}"
    );
    assert!(
        msg.contains(DB_FILE),
        "must name the replacement database: {msg}"
    );
    assert!(
        fx.database().is_file(),
        "the existing database must be left untouched"
    );
    Ok(())
}

/// The whole `stock/` directory gone while `ledger.json` survived — a restore that brought back
/// only part of the backup. Today nothing notices: the sidecar comes up with an empty RGB state
/// and a ledger that lists the asset, and only fails much later, at the first withdrawal.
#[test]
fn a_ledger_asset_without_its_stock_fails_the_start() -> Result<()> {
    let fx = fixture("startup-lost-stock")?;
    std::fs::remove_dir_all(fx.dir.join("stock"))?;

    let err = match fx.open() {
        Ok(_) => panic!("a ledger asset with no stock must not start"),
        Err(e) => e,
    };
    let msg = format!("{err:#}");
    eprintln!("[probe] startup with the stock/ directory gone refused with:\n{msg}");
    assert!(
        msg.contains(&format!("ledger asset {SYMBOL}")),
        "must name the asset: {msg}"
    );
    assert!(msg.contains(&fx.asset_id), "must name the contract: {msg}");
    assert!(
        msg.contains("not in the RGB stock"),
        "must say what is wrong: {msg}"
    );
    assert!(
        msg.contains("RGB_SIDECAR_CONTRACTS"),
        "must say how to repair it: {msg}"
    );
    Ok(())
}

/// …and the repair it points at works: the same damaged directory starts once the contract is
/// declared, because startup re-adopts it from its genesis consignment. This is the mechanism a
/// restore of "ledger + contract declarations" leans on.
#[test]
fn a_declared_contract_repairs_a_lost_stock() -> Result<()> {
    let fx = fixture("startup-repair")?;
    std::fs::remove_dir_all(fx.dir.join("stock"))?;
    assert!(
        fx.open().is_err(),
        "without the declaration the same directory must fail"
    );

    let decl_path = declarations_file(
        "startup-repair",
        json!([{ "symbol": SYMBOL, "assetId": fx.asset_id, "genesisConsignment": fx.genesis_hex }]),
    );
    let mut cfg = engine_config(&fx.dir, &fx.rpc, &fx.tss_pubkey);
    cfg.contracts = rgb_sidecar::config::load_contract_declarations(&decl_path)?;
    let repaired = RgbEngine::open(cfg)?;

    assert_eq!(
        repaired.ledger.asset(SYMBOL).map(|a| a.asset_id.clone()),
        Some(fx.asset_id.clone()),
        "the ledger asset is still there"
    );
    assert_eq!(
        repaired.get_balance(SYMBOL),
        (0, 0),
        "repairing the Stock must not invent a balance (adoption never writes a seal)"
    );
    repaired
        .stock()?
        .transition_builder(ContractId::from_str(&fx.asset_id)?, "transfer")
        .expect("the re-adopted contract must be usable again");
    Ok(())
}

/// The write path itself: a stock mutation runs in one SQL transaction, so one that cannot
/// complete is reported and rolled back — and the ledger, which is written only after the stock
/// operation succeeds, must not advance either.
///
/// SQLite needs to create its rollback journal in the stock directory for every write
/// transaction. Making that directory read-only after the engine is open leaves reads working and
/// makes the write fail deterministically, without touching the database file.
#[test]
fn a_failed_stock_write_is_reported_and_leaves_the_ledger_where_it_was() -> Result<()> {
    let fx = fixture("startup-write-failure")?;
    let ledger = fx.dir.join("ledger.json");
    let before_ledger = std::fs::read(&ledger)?;
    assert_eq!(
        fx.open()?.ledger.assets.len(),
        1,
        "the fixture starts with one asset"
    );

    let mut engine = fx.open()?;
    let stock_dir = fx.dir.join("stock");
    let writable = std::fs::metadata(&stock_dir)?.permissions();
    let mut read_only = writable.clone();
    read_only.set_readonly(true);
    std::fs::set_permissions(&stock_dir, read_only)?;

    // Adopting a second contract is a real stock mutation: it must fail as an ordinary error,
    // not a panic and not a silent success.
    let adopted = engine.adopt_contract(
        &Vec::<u8>::from_hex(&fx.other_genesis_hex)?,
        "USDT2",
        Some(&fx.other_asset_id),
    );
    std::fs::set_permissions(&stock_dir, writable)?;
    let err = match adopted {
        Ok(_) => panic!("a write to a read-only stock directory must not succeed"),
        Err(e) => e,
    };
    let msg = format!("{err:#}");
    eprintln!("[probe] a blocked write failed with:\n{msg}");
    assert!(
        msg.contains("import contract"),
        "the failure must come from the stock write: {msg}"
    );

    assert_eq!(
        std::fs::read(&ledger)?,
        before_ledger,
        "the ledger must not be advanced past a stock write that did not happen"
    );

    drop(engine);
    // The database it left behind still starts, with exactly the state it had before.
    let reopened = fx.open()?;
    assert_eq!(reopened.get_balance(SYMBOL), (0, 0));
    assert_eq!(
        reopened.ledger.assets.len(),
        1,
        "the failed write left no trace"
    );
    reopened
        .stock()?
        .transition_builder(ContractId::from_str(&fx.asset_id)?, "transfer")
        .expect("and the healthy state is still usable");
    Ok(())
}
