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
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::{Duration, Instant};

use rgbstd::persistence::sqlite::SqliteStock;
use rusqlite::backup::{Backup, StepResult};
use rusqlite::{Connection, OpenFlags};

static SNAPSHOT_SEQ: AtomicU64 = AtomicU64::new(0);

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

fn run_backup(backup: &Backup<'_, '_>, path: &Path) -> Result<(), StoreError> {
    let deadline = Instant::now() + Duration::from_secs(10);
    loop {
        let step = backup
            .step(1024)
            .map_err(|e| StoreError::at(path, format!("stock snapshot step failed: {e}")))?;
        match step {
            StepResult::Done => return Ok(()),
            StepResult::More | StepResult::Busy | StepResult::Locked => {
                if Instant::now() >= deadline {
                    return Err(StoreError::at(
                        path,
                        "stock snapshot timed out while the database stayed busy",
                    ));
                }
                std::thread::sleep(Duration::from_millis(10));
            }
            other => {
                return Err(StoreError::at(
                    path,
                    format!("stock snapshot stopped unexpectedly: {other:?}"),
                ));
            }
        }
    }
}

/// A consistent snapshot of the RGB stock database, taken before a multi-store mutation so a
/// failed ledger write can restore the stock to its pre-mutation state.
///
/// The snapshot is an online SQLite backup (consistent even when the database is in WAL mode) in
/// a temporary file beside the database; it is removed on drop.
pub struct StockSnapshot {
    path: PathBuf,
    db_path: PathBuf,
    journal_mode: String,
}

impl StockSnapshot {
    /// Copy the database at `db_path` into a temporary snapshot file.
    pub fn take(db_path: &Path) -> Result<Self, StoreError> {
        let seq = SNAPSHOT_SEQ.fetch_add(1, Ordering::Relaxed);
        let dir = db_path.parent().unwrap_or_else(|| Path::new("."));
        let path = dir.join(format!(
            ".stock-snapshot-{}-{seq}.sqlite",
            std::process::id()
        ));
        let _ = std::fs::remove_file(&path);

        let take = (|| -> Result<Self, StoreError> {
            let mut opts = std::fs::OpenOptions::new();
            opts.write(true).create_new(true);
            #[cfg(unix)]
            {
                use std::os::unix::fs::OpenOptionsExt;
                opts.mode(0o600);
            }
            opts.open(&path)
                .map_err(|e| StoreError::at(&path, format!("create stock snapshot: {e}")))?;

            let src = Connection::open_with_flags(
                db_path,
                OpenFlags::SQLITE_OPEN_READ_ONLY | OpenFlags::SQLITE_OPEN_NO_MUTEX,
            )
            .map_err(|e| StoreError::at(db_path, format!("open stock for snapshot: {e}")))?;
            let journal_mode: String = src
                .query_row("PRAGMA journal_mode", [], |row| row.get(0))
                .map_err(|e| {
                StoreError::at(db_path, format!("read stock journal mode: {e}"))
            })?;
            let mut dst = Connection::open(&path)
                .map_err(|e| StoreError::at(&path, format!("open stock snapshot: {e}")))?;
            {
                let backup = Backup::new(&src, &mut dst)
                    .map_err(|e| StoreError::at(db_path, format!("snapshot stock: {e}")))?;
                run_backup(&backup, db_path)?;
            }
            drop(dst);
            drop(src);
            Ok(Self {
                path: path.clone(),
                db_path: db_path.to_path_buf(),
                journal_mode,
            })
        })();
        if take.is_err() {
            let _ = std::fs::remove_file(&path);
        }
        take
    }

    /// Overwrite the database at `db_path` with this snapshot. The caller must have closed every
    /// connection to the database before calling.
    ///
    /// The snapshot is copied into a temporary database beside `db_path` first and only renamed
    /// over the live file after the copy completed, so a failed restore (disk full, unreadable
    /// snapshot, ...) leaves the original database untouched instead of half-overwritten.
    pub fn restore(&self) -> Result<(), StoreError> {
        let seq = SNAPSHOT_SEQ.fetch_add(1, Ordering::Relaxed);
        let tmp = self.db_path.with_file_name(format!(
            ".stock-restore-{}-{seq}.sqlite",
            std::process::id()
        ));
        let _ = std::fs::remove_file(&tmp);
        let copy = (|| -> Result<(), StoreError> {
            let src = Connection::open(&self.path)
                .map_err(|e| StoreError::at(&self.path, format!("open stock snapshot: {e}")))?;
            let mut dst = Connection::open(&tmp)
                .map_err(|e| StoreError::at(&tmp, format!("open stock restore target: {e}")))?;
            {
                let backup = Backup::new(&src, &mut dst)
                    .map_err(|e| StoreError::at(&self.db_path, format!("restore stock: {e}")))?;
                run_backup(&backup, &self.db_path)?;
            }
            drop(dst);
            drop(src);
            Ok(())
        })();
        if let Err(e) = copy {
            let _ = std::fs::remove_file(&tmp);
            return Err(e);
        }

        for suffix in ["-wal", "-shm", "-journal"] {
            let mut sidecar = self.db_path.as_os_str().to_os_string();
            sidecar.push(suffix);
            let sidecar = PathBuf::from(sidecar);
            match std::fs::remove_file(&sidecar) {
                Ok(()) => {}
                Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
                Err(e) => {
                    let _ = std::fs::remove_file(&tmp);
                    return Err(StoreError::at(
                        &sidecar,
                        format!("remove stale stock sidecar before restore: {e}"),
                    ));
                }
            }
        }
        std::fs::rename(&tmp, &self.db_path).map_err(|e| {
            let _ = std::fs::remove_file(&tmp);
            StoreError::at(
                &self.db_path,
                format!("replace stock with restored snapshot: {e}"),
            )
        })?;

        let mode = match self.journal_mode.to_ascii_lowercase().as_str() {
            "delete" | "truncate" | "persist" | "memory" | "wal" | "off" => {
                self.journal_mode.to_ascii_lowercase()
            }
            _ => "delete".to_string(),
        };
        if mode != "delete" {
            let conn = Connection::open(&self.db_path).map_err(|e| {
                StoreError::at(&self.db_path, format!("reopen restored stock: {e}"))
            })?;
            let _: String = conn
                .query_row(&format!("PRAGMA journal_mode = {mode}"), [], |row| {
                    row.get(0)
                })
                .map_err(|e| {
                    StoreError::at(
                        &self.db_path,
                        format!("restore stock journal mode ({mode}): {e}"),
                    )
                })?;
        }
        Ok(())
    }
}

impl Drop for StockSnapshot {
    fn drop(&mut self) {
        let _ = std::fs::remove_file(&self.path);
    }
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

    /// A snapshot taken while the stock is in WAL mode restores the pre-mutation state and keeps
    /// the database usable afterwards.
    #[test]
    fn snapshot_restores_a_wal_mode_stock() {
        let dir = dir("snapshot-wal");
        std::fs::create_dir_all(&dir).unwrap();
        {
            let conn = Connection::open(stock_path(&dir)).unwrap();
            let mode: String = conn
                .query_row("PRAGMA journal_mode = WAL", [], |row| row.get(0))
                .unwrap();
            assert_eq!(mode.to_ascii_lowercase(), "wal");
        }
        let mut stock = open_stock(&dir).unwrap();
        stock
            .import_schema_definition(InflatableFungibleAsset::schema_definition())
            .unwrap();
        let snapshot = StockSnapshot::take(&stock_path(&dir)).unwrap();
        stock
            .import_schema_definition(BridgedFungibleAsset::schema_definition())
            .unwrap();
        drop(stock);

        snapshot.restore().unwrap();
        let stock = open_stock(&dir).unwrap();
        assert!(stock.schema(IFA_SCHEMA_ID).is_ok());
        assert!(stock.schema(BFA_SCHEMA_ID).is_err());
        let mode: String = Connection::open(stock_path(&dir))
            .unwrap()
            .query_row("PRAGMA journal_mode", [], |row| row.get(0))
            .unwrap();
        assert_eq!(mode.to_ascii_lowercase(), "wal");
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// A restore that fails partway must leave the live database exactly as it was before the
    /// attempt (no half-overwritten rows) and leave no temporary files behind.
    #[test]
    fn failed_restore_leaves_the_live_database_intact() {
        let dir = dir("restore-fail");
        std::fs::create_dir_all(&dir).unwrap();
        let mut stock = open_stock(&dir).unwrap();
        stock
            .import_schema_definition(InflatableFungibleAsset::schema_definition())
            .unwrap();
        let snapshot = StockSnapshot::take(&stock_path(&dir)).unwrap();
        stock
            .import_schema_definition(BridgedFungibleAsset::schema_definition())
            .unwrap();
        drop(stock);

        // Corrupt the snapshot so the copy step fails after the restore has started.
        std::fs::write(&snapshot.path, b"not a sqlite database").unwrap();
        snapshot
            .restore()
            .expect_err("a corrupt snapshot must fail to restore");

        let stock = open_stock(&dir).expect("the live database must still open");
        assert!(stock.schema(IFA_SCHEMA_ID).is_ok());
        assert!(
            stock.schema(BFA_SCHEMA_ID).is_ok(),
            "the live database must keep the rows written after the snapshot"
        );
        let names: Vec<String> = std::fs::read_dir(&dir)
            .unwrap()
            .filter_map(|e| e.ok())
            .map(|e| e.file_name().to_string_lossy().into_owned())
            .collect();
        assert!(
            names.iter().all(|n| !n.starts_with(".stock-restore-")),
            "failed restore must clean up its temporary file: {names:?}"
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
