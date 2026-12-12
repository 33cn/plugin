//! Fail-loud persistence for the RGB `Stock`.
//!
//! rgb-ops 0.11.2 persists through a single [`RgbStore`](rgbstd::persistence::RgbStore) backend
//! and ships one durable implementation, [`SqliteStore`](rgbstd::persistence::sqlite::SqliteStore).
//! The sidecar uses it directly rather than implementing the 55-method trait:
//!
//! - **Atomicity** is SQLite's: every stock operation runs inside one SQL transaction, and a
//!   failure rolls the whole unit of work back. There is no in-place truncate-then-write to
//!   interpose on (the reason the previous backend carried its own tmp → fsync → rename layer).
//! - **Reads fail loudly**: opening a database that is not a valid RGB stock returns an error.
//!   Nothing here ever degrades to an empty `Stock` next to a populated `ledger.json` — the
//!   engine's consistency check would then report the divergence, but the sooner the cause is
//!   named the better.
//! - **The state stays self-contained under the data directory**: one database file inside
//!   `stock/`, so copying the data directory is still a complete backup.
//!
//! The pre-0.11.2 backend wrote `stock/{stash,state,index}.dat`. Those files are read-only in
//! 0.11.2 and cannot be migrated automatically, so their presence is a hard error: silently
//! ignoring them would start an empty RGB state beside a ledger that still lists its assets.

use std::path::{Path, PathBuf};

use rgbstd::persistence::sqlite::SqliteStock;

/// File name of the RGB stock database inside [`crate::config::Config::stock_dir`].
pub const DB_FILE: &str = "rgb-stock.sqlite";

/// Files written by rgb-ops 0.11.1. They are not readable by this build.
pub const LEGACY_FILES: [&str; 3] = ["stash.dat", "state.dat", "index.dat"];

/// A stock file — or the directory itself — that cannot be used, with the reason.
///
/// The size is included because it is what makes a truncation self-evident in a log line ("0
/// bytes", or 40% of what the last healthy backup had).
#[derive(Debug)]
pub struct StoreError {
    path: PathBuf,
    size: Option<u64>,
    reason: String,
}

impl StoreError {
    fn at(path: &Path, reason: impl Into<String>) -> Self {
        Self {
            path: path.to_path_buf(),
            size: std::fs::metadata(path).map(|m| m.len()).ok(),
            reason: reason.into(),
        }
    }

    /// The path the error is about.
    pub fn path(&self) -> &Path {
        &self.path
    }
}

impl std::fmt::Display for StoreError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self.size {
            Some(n) => write!(f, "{} ({n} bytes): {}", self.path.display(), self.reason),
            None => write!(f, "{}: {}", self.path.display(), self.reason),
        }
    }
}

impl std::error::Error for StoreError {}

/// The database path for a stock directory.
pub fn stock_path(dir: &Path) -> PathBuf {
    dir.join(DB_FILE)
}

/// Open (creating and migrating when needed) the SQLite RGB stock in `dir`.
///
/// Refuses to start when any legacy 0.11.1 file is present, and propagates any open/decode
/// failure instead of falling back to a fresh stock. A brand-new directory is a legitimate first
/// start: it creates an empty database.
pub fn open_stock(dir: &Path) -> Result<SqliteStock, StoreError> {
    let legacy: Vec<&str> = LEGACY_FILES
        .iter()
        .copied()
        .filter(|name| dir.join(name).exists())
        .collect();
    if !legacy.is_empty() {
        return Err(StoreError::at(
            &dir.join(legacy[0]),
            format!(
                "found legacy RGB store file(s) {} written by rgb-ops 0.11.1; this build persists \
                 to {} and cannot read the old format — refusing to start rather than silently \
                 ignoring the old state. Move the files aside and re-adopt each contract from its \
                 genesis consignment (RGB_SIDECAR_CONTRACTS).",
                legacy.join(", "),
                DB_FILE
            ),
        ));
    }

    std::fs::create_dir_all(dir)
        .map_err(|e| StoreError::at(dir, format!("cannot create the RGB stock directory: {e}")))?;
    let path = stock_path(dir);
    SqliteStock::open(&path).map_err(|e| {
        StoreError::at(
            &path,
            format!(
                "cannot open the RGB stock database ({e}) — the file is corrupt, truncated, or not \
                 an RGB stock database"
            ),
        )
    })
}

#[cfg(test)]
mod test {
    use super::*;
    use rgbstd::contract::IssuerWrapper;
    use schemata::{BridgedFungibleAsset, InflatableFungibleAsset, BFA_SCHEMA_ID, IFA_SCHEMA_ID};

    fn dir(name: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!(
            "rgb-sidecar-store-test-{name}-{}-{:?}",
            std::process::id(),
            std::thread::current().id()
        ));
        let _ = std::fs::remove_dir_all(&dir);
        dir
    }

    /// A brand-new directory is a first start, and the state is one file under it.
    #[test]
    fn a_fresh_directory_creates_one_database() {
        let dir = dir("fresh");
        let stock = open_stock(&dir).expect("a fresh directory must open");
        assert!(
            stock.contracts().next().is_none(),
            "a fresh stock holds no contracts"
        );
        assert!(
            stock_path(&dir).is_file(),
            "the database must be a file in the stock directory"
        );

        let files: Vec<String> = std::fs::read_dir(&dir)
            .unwrap()
            .filter_map(|e| e.ok())
            .map(|e| e.file_name().to_string_lossy().into_owned())
            .collect();
        assert_eq!(
            files,
            vec![DB_FILE.to_string()],
            "the stock is self-contained: {files:?}"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// 0.11.1 state must be named and refused, never silently ignored — ignoring it would start
    /// an empty RGB state next to a ledger that still lists the assets.
    #[test]
    fn legacy_store_files_are_refused_by_name() {
        let dir = dir("legacy");
        std::fs::create_dir_all(&dir).unwrap();
        std::fs::write(dir.join("stash.dat"), b"old").unwrap();
        std::fs::write(dir.join("index.dat"), b"old").unwrap();

        let err = open_stock(&dir).expect_err("legacy files must not be read as an empty stock");
        let msg = format!("{err}");
        assert!(
            msg.contains("stash.dat"),
            "must name the legacy file: {msg}"
        );
        assert!(
            msg.contains("index.dat"),
            "must name every legacy file present: {msg}"
        );
        assert!(
            msg.contains("0.11.1"),
            "must say where they came from: {msg}"
        );
        assert!(
            msg.contains("cannot read the old format"),
            "must refuse explicitly: {msg}"
        );
        assert!(msg.contains(DB_FILE), "must name the replacement: {msg}");
        assert!(
            !stock_path(&dir).exists(),
            "no database may be created beside them"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// A file that is not a SQLite database is an error with the path and the reason — not an
    /// empty stock.
    #[test]
    fn an_unreadable_database_is_an_error_not_an_empty_stock() {
        let dir = dir("corrupt");
        std::fs::create_dir_all(&dir).unwrap();
        let path = stock_path(&dir);
        let garbage = vec![0xffu8; 512];
        std::fs::write(&path, &garbage).unwrap();

        let err = open_stock(&dir).expect_err("garbage must not open as an empty stock");
        let msg = format!("{err}");
        assert!(msg.contains(DB_FILE), "must name the file: {msg}");
        assert!(msg.contains("512 bytes"), "must report its size: {msg}");
        assert!(msg.contains("cannot open"), "must give the reason: {msg}");
        assert_eq!(
            std::fs::read(&path).unwrap(),
            garbage,
            "a failed open must not modify the file"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// What makes a backup meaningful: everything written by one process is readable by the next.
    #[test]
    fn state_written_before_a_restart_reads_back() {
        let dir = dir("roundtrip");
        {
            let mut stock = open_stock(&dir).unwrap();
            stock
                .import_schema_definition(InflatableFungibleAsset::schema_definition())
                .expect("import the IFA schema definition");
        }

        let stock = open_stock(&dir).expect("the database written above must reopen");
        let schema = stock
            .schema(IFA_SCHEMA_ID)
            .expect("the imported schema must still be there");
        assert_eq!(schema.schema_id(), IFA_SCHEMA_ID);
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// Importing the same definition again is a no-op, not a duplicate or a corruption: a restart
    /// runs the same install path every time.
    #[test]
    fn repeated_imports_are_idempotent() {
        let dir = dir("idempotent");
        let mut stock = open_stock(&dir).unwrap();
        for _ in 0..3 {
            stock
                .import_schema_definition(InflatableFungibleAsset::schema_definition())
                .expect("a repeated import must succeed");
        }
        let count = stock.schemata().filter_map(Result::ok).count();
        assert_eq!(
            count, 1,
            "one definition is stored once, however often it is imported"
        );
        drop(stock);

        let stock = open_stock(&dir).unwrap();
        assert_eq!(
            stock.schemata().filter_map(Result::ok).count(),
            1,
            "and the count survives a restart"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// Two handles on one database serialize their writes (SQLite's own lock) and neither loses
    /// the other's rows. This is the concurrency guarantee the old file backend did not have.
    #[test]
    fn two_handles_write_without_corrupting_the_database() {
        let dir = dir("concurrent");
        std::thread::scope(|scope| {
            let ifa = scope.spawn(|| {
                let mut stock = open_stock(&dir).unwrap();
                stock
                    .import_schema_definition(InflatableFungibleAsset::schema_definition())
                    .expect("IFA import");
            });
            let bfa = scope.spawn(|| {
                let mut stock = open_stock(&dir).unwrap();
                stock
                    .import_schema_definition(BridgedFungibleAsset::schema_definition())
                    .expect("BFA import");
            });
            ifa.join().unwrap();
            bfa.join().unwrap();
        });

        let stock = open_stock(&dir).unwrap();
        assert_eq!(
            stock.schema(IFA_SCHEMA_ID).unwrap().schema_id(),
            IFA_SCHEMA_ID
        );
        assert_eq!(
            stock.schema(BFA_SCHEMA_ID).unwrap().schema_id(),
            BFA_SCHEMA_ID
        );
        let _ = std::fs::remove_dir_all(&dir);
    }
}
