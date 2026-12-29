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
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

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
    recover_interrupted_restore(dir)?;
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
    /// The snapshot is copied into a temporary database beside `db_path` and fsynced first. The
    /// live database and its SQLite sidecars are then **moved aside** (never deleted first), the
    /// temporary database is renamed into place and the parent directory is fsynced, and only
    /// then are the backups removed. Any failure before that commit point rolls the live files
    /// back from their backups, so a failed restore leaves the original database intact and
    /// usable instead of half-overwritten or missing.
    pub fn restore(&self) -> Result<(), StoreError> {
        self.restore_with_hook(|_| Ok(()))
    }

    fn restore_with_hook(
        &self,
        mut hook: impl FnMut(RestoreHookPoint) -> Result<(), StoreError>,
    ) -> Result<(), StoreError> {
        let seq = SNAPSHOT_SEQ.fetch_add(1, Ordering::Relaxed);
        let tmp = self.db_path.with_file_name(format!(
            ".stock-restore-{}-{seq}.sqlite",
            std::process::id()
        ));
        let created_nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        let backup_base =
            self.db_path
                .with_file_name(backup_file_name(created_nanos, std::process::id(), seq));
        let _ = std::fs::remove_file(&tmp);
        let _ = std::fs::remove_file(&backup_base);
        for suffix in SIDECAR_SUFFIXES {
            let _ = std::fs::remove_file(sidecar_path(&backup_base, suffix));
        }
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
            let file = std::fs::File::open(&tmp)
                .map_err(|e| StoreError::at(&tmp, format!("open restored stock for fsync: {e}")))?;
            file.sync_all()
                .map_err(|e| StoreError::at(&tmp, format!("fsync restored stock: {e}")))?;
            Ok(())
        })();
        if let Err(e) = copy {
            let _ = std::fs::remove_file(&tmp);
            return Err(e);
        }

        // Keep the original database and its sidecars intact under backup names until the new
        // database is durably in place. An error in between rolls back immediately; a crash in
        // between is recovered on the next start by `recover_interrupted_restore`.
        let mut moved: Vec<(PathBuf, PathBuf)> = Vec::new();
        let mut move_failed: Option<StoreError> = None;
        let mut pairs: Vec<(PathBuf, PathBuf)> = Vec::with_capacity(1 + SIDECAR_SUFFIXES.len());
        pairs.push((self.db_path.clone(), backup_base.clone()));
        for suffix in SIDECAR_SUFFIXES {
            pairs.push((
                sidecar_path(&self.db_path, suffix),
                sidecar_path(&backup_base, suffix),
            ));
        }
        for (src, backup) in pairs {
            match std::fs::rename(&src, &backup) {
                Ok(()) => {
                    moved.push((src, backup));
                    if let Err(e) = hook(RestoreHookPoint::FileMoved) {
                        let _ = rollback_backups(&moved);
                        let _ = std::fs::remove_file(&tmp);
                        return Err(e);
                    }
                }
                Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
                Err(e) => {
                    move_failed = Some(StoreError::at(
                        &src,
                        format!("move stock aside to backup before restore: {e}"),
                    ));
                    break;
                }
            }
        }
        if let Some(e) = move_failed {
            let _ = rollback_backups(&moved);
            let _ = std::fs::remove_file(&tmp);
            return Err(e);
        }
        if let Err(e) = hook(RestoreHookPoint::BackupsMoved) {
            return Err(self.rollback_after_failed_restore(&moved, &tmp, e));
        }

        if let Err(e) = std::fs::rename(&tmp, &self.db_path) {
            let e = StoreError::at(
                &self.db_path,
                format!("replace stock with restored snapshot: {e}"),
            );
            return Err(self.rollback_after_failed_restore(&moved, &tmp, e));
        }
        if let Err(e) = sync_parent_dir(&self.db_path) {
            return Err(self.rollback_after_failed_restore(&moved, &tmp, e));
        }
        if let Err(e) = hook(RestoreHookPoint::Renamed) {
            return Err(self.rollback_after_failed_restore(&moved, &tmp, e));
        }

        let mode = match self.journal_mode.to_ascii_lowercase().as_str() {
            "delete" | "truncate" | "persist" | "memory" | "wal" | "off" => {
                self.journal_mode.to_ascii_lowercase()
            }
            _ => "delete".to_string(),
        };
        if mode != "delete" {
            let pragma = (|| -> Result<(), StoreError> {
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
                Ok(())
            })();
            if let Err(e) = pragma {
                return Err(self.rollback_after_failed_restore(&moved, &tmp, e));
            }
        }
        if let Err(e) = hook(RestoreHookPoint::PragmaApplied) {
            return Err(self.rollback_after_failed_restore(&moved, &tmp, e));
        }

        // Committed: drop the backups. Cleanup failure does not undo a durable restore; the
        // backup files are inert and can be removed later.
        for (_, backup) in moved {
            if let Err(e) = std::fs::remove_file(&backup) {
                if e.kind() != std::io::ErrorKind::NotFound {
                    eprintln!(
                        "rgb-sidecar: could not remove stock restore backup {}: {e}",
                        backup.display()
                    );
                }
            }
        }
        let _ = sync_parent_dir(&self.db_path);
        Ok(())
    }

    /// Undo a restore that failed after moving the live files aside: remove the new database
    /// (and any sidecars it created) and move the backups back. If moving the backups back also
    /// fails the original error is returned with the rollback failure attached.
    fn rollback_after_failed_restore(
        &self,
        moved: &[(PathBuf, PathBuf)],
        tmp: &Path,
        cause: StoreError,
    ) -> StoreError {
        let _ = std::fs::remove_file(tmp);
        for suffix in [""].into_iter().chain(SIDECAR_SUFFIXES) {
            let path = if suffix.is_empty() {
                self.db_path.clone()
            } else {
                sidecar_path(&self.db_path, suffix)
            };
            let _ = std::fs::remove_file(&path);
        }
        match rollback_backups(moved) {
            Ok(()) => {
                let _ = sync_parent_dir(&self.db_path);
                cause
            }
            Err(rb) => StoreError::at(
                &self.db_path,
                format!("{cause}; rolling back stock restore backups also failed: {rb}"),
            ),
        }
    }
}

const SIDECAR_SUFFIXES: [&str; 3] = ["-wal", "-shm", "-journal"];

const BACKUP_PREFIX: &str = ".stock-backup-";

/// Restore-attempt backup name: `<created_nanos>-<pid>-<seq>`. The timestamp is taken when the
/// backup set is created and must not rely on the file mtime — `rename` preserves the old live
/// database's mtime, so a newer restore attempt can otherwise carry an older mtime than a
/// leftover backup from a committed restore. Recovery parses the timestamp and orders numerically
/// (not lexicographically).
fn backup_file_name(created_nanos: u128, pid: u32, seq: u64) -> String {
    format!(".stock-backup-{created_nanos}-{pid}-{seq}.sqlite")
}

/// Parse the creation timestamp out of a current-format backup file name. Legacy
/// `.stock-backup-<pid>-<seq>.sqlite` names return `None` (callers fall back to mtime).
fn backup_created_nanos(name: &str) -> Option<u128> {
    let rest = name.strip_prefix(BACKUP_PREFIX)?.strip_suffix(".sqlite")?;
    let mut parts = rest.split('-');
    let ts = parts.next()?;
    let pid = parts.next()?;
    let seq = parts.next()?;
    if parts.next().is_some() || pid.is_empty() || seq.is_empty() || ts.is_empty() {
        return None;
    }
    if !ts.bytes().all(|b| b.is_ascii_digit())
        || !pid.bytes().all(|b| b.is_ascii_digit())
        || !seq.bytes().all(|b| b.is_ascii_digit())
    {
        return None;
    }
    ts.parse().ok()
}

/// Recover the canonical stock database if a previous restore crashed after moving the live files
/// aside and before putting the new snapshot in place.
///
/// A crash during [`StockSnapshot::restore`] between the backup move and the final rename leaves
/// no canonical `rgb-stock.sqlite` but a backup set (main file plus whichever sidecars were moved)
/// named `.stock-backup-<created_nanos>-<pid>-<seq>.sqlite`. On the next start the newest such set
/// (by the timestamp embedded in the name, falling back to mtime for legacy
/// `.stock-backup-<pid>-<seq>.sqlite` names) is renamed back into place so the original database
/// and its sidecars are restored instead of starting empty beside a ledger that still references
/// the old state. If the canonical database exists the backup files are left alone (they belong
/// to a restore that already committed).
fn recover_interrupted_restore(dir: &Path) -> Result<(), StoreError> {
    let db_path = stock_path(dir);
    if db_path.exists() {
        return Ok(());
    }
    // (path, ordering timestamp in nanos, name for deterministic tie-break)
    let mut candidates: Vec<(PathBuf, u128, String)> = Vec::new();
    let entries = std::fs::read_dir(dir)
        .map_err(|e| StoreError::at(dir, format!("read the RGB stock directory: {e}")))?;
    for entry in entries {
        let entry =
            entry.map_err(|e| StoreError::at(dir, format!("read the RGB stock directory: {e}")))?;
        let name = entry.file_name();
        let name_str = name.to_string_lossy();
        if !name_str.starts_with(BACKUP_PREFIX) || !name_str.ends_with(".sqlite") {
            continue;
        }
        let path = entry.path();
        if !path.is_file() {
            continue;
        }
        let created_nanos = backup_created_nanos(&name_str).unwrap_or_else(|| {
            entry
                .metadata()
                .ok()
                .and_then(|m| m.modified().ok())
                .unwrap_or(SystemTime::UNIX_EPOCH)
                .duration_since(UNIX_EPOCH)
                .unwrap_or_default()
                .as_nanos()
        });
        candidates.push((path, created_nanos, name_str.into_owned()));
    }
    let Some((backup, _, _)) = candidates.into_iter().max_by(|(pa, ta, na), (pb, tb, nb)| {
        ta.cmp(tb).then_with(|| na.cmp(nb)).then_with(|| pa.cmp(pb))
    }) else {
        return Ok(());
    };

    // Move the sidecars first and the main database last: if a rename fails midway the canonical
    // main file is still absent, so the next start retries the recovery from the same backup.
    for suffix in SIDECAR_SUFFIXES {
        let src = sidecar_path(&backup, suffix);
        if !src.exists() {
            continue;
        }
        let dst = sidecar_path(&db_path, suffix);
        std::fs::rename(&src, &dst).map_err(|e| {
            StoreError::at(
                &src,
                format!("recover interrupted stock restore: move sidecar into place: {e}"),
            )
        })?;
    }
    std::fs::rename(&backup, &db_path).map_err(|e| {
        StoreError::at(
            &backup,
            format!("recover interrupted stock restore: move backup into place: {e}"),
        )
    })?;
    sync_parent_dir(&db_path)?;
    eprintln!(
        "rgb-sidecar: recovered RGB stock from interrupted restore backup {}",
        backup.display()
    );
    Ok(())
}

/// Test-only injection points inside [`StockSnapshot::restore_with_hook`].
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum RestoreHookPoint {
    /// Called after each successful rename of a live file to its backup name.
    FileMoved,
    BackupsMoved,
    Renamed,
    PragmaApplied,
}

fn sidecar_path(base: &Path, suffix: &str) -> PathBuf {
    let mut os = base.as_os_str().to_os_string();
    os.push(suffix);
    PathBuf::from(os)
}

fn rollback_backups(moved: &[(PathBuf, PathBuf)]) -> Result<(), StoreError> {
    let mut first_err: Option<StoreError> = None;
    for (original, backup) in moved.iter().rev() {
        match std::fs::rename(backup, original) {
            Ok(()) => {}
            Err(e) => {
                if first_err.is_none() {
                    first_err = Some(StoreError::at(
                        original,
                        format!("restore stock backup {}: {e}", backup.display()),
                    ));
                }
            }
        }
    }
    match first_err {
        Some(e) => Err(e),
        None => Ok(()),
    }
}

fn sync_parent_dir(path: &Path) -> Result<(), StoreError> {
    let dir = path.parent().unwrap_or_else(|| Path::new("."));
    let file = std::fs::File::open(dir)
        .map_err(|e| StoreError::at(dir, format!("open stock directory for fsync: {e}")))?;
    file.sync_all()
        .map_err(|e| StoreError::at(dir, format!("fsync stock directory: {e}")))?;
    Ok(())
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

    fn snapshot_with_post_snapshot_data(name: &str) -> (PathBuf, StockSnapshot) {
        let dir = dir(name);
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
        (dir, snapshot)
    }

    fn assert_restore_failed_intact(dir: &Path) {
        let stock =
            open_stock(dir).expect("the original database must still open after a failed restore");
        assert!(stock.schema(IFA_SCHEMA_ID).is_ok());
        assert!(
            stock.schema(BFA_SCHEMA_ID).is_ok(),
            "the live database must keep the rows written after the snapshot"
        );
        let mode: String = Connection::open(stock_path(dir))
            .unwrap()
            .query_row("PRAGMA journal_mode", [], |row| row.get(0))
            .unwrap();
        assert_eq!(mode.to_ascii_lowercase(), "wal");
        let names: Vec<String> = std::fs::read_dir(dir)
            .unwrap()
            .filter_map(|e| e.ok())
            .map(|e| e.file_name().to_string_lossy().into_owned())
            .collect();
        assert!(
            names
                .iter()
                .all(|n| !n.starts_with(".stock-restore-") && !n.starts_with(".stock-backup-")),
            "failed restore must clean up temporary and backup files: {names:?}"
        );
    }

    #[test]
    fn restore_failure_after_moving_sidecars_rolls_back_to_original() {
        let (dir, snapshot) = snapshot_with_post_snapshot_data("restore-fail-moved");
        let err = snapshot
            .restore_with_hook(|point| {
                if point == RestoreHookPoint::BackupsMoved {
                    Err(StoreError::at(
                        &snapshot.db_path,
                        "injected failure after backup move",
                    ))
                } else {
                    Ok(())
                }
            })
            .expect_err("injected failure must fail the restore");
        assert!(format!("{err}").contains("injected failure"));
        assert_restore_failed_intact(&dir);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn restore_failure_after_rename_rolls_back_to_original() {
        let (dir, snapshot) = snapshot_with_post_snapshot_data("restore-fail-rename");
        let err = snapshot
            .restore_with_hook(|point| {
                if point == RestoreHookPoint::Renamed {
                    Err(StoreError::at(
                        &snapshot.db_path,
                        "injected failure after rename",
                    ))
                } else {
                    Ok(())
                }
            })
            .expect_err("injected failure must fail the restore");
        assert!(format!("{err}").contains("injected failure"));
        assert_restore_failed_intact(&dir);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn restore_failure_after_pragma_rolls_back_to_original() {
        let (dir, snapshot) = snapshot_with_post_snapshot_data("restore-fail-pragma");
        let err = snapshot
            .restore_with_hook(|point| {
                if point == RestoreHookPoint::PragmaApplied {
                    Err(StoreError::at(
                        &snapshot.db_path,
                        "injected failure after pragma",
                    ))
                } else {
                    Ok(())
                }
            })
            .expect_err("injected failure must fail the restore");
        assert!(format!("{err}").contains("injected failure"));
        assert_restore_failed_intact(&dir);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn successful_restore_leaves_no_backup_or_temp_files() {
        let (dir, snapshot) = snapshot_with_post_snapshot_data("restore-clean");
        snapshot.restore().unwrap();
        let stock = open_stock(&dir).unwrap();
        assert!(stock.schema(IFA_SCHEMA_ID).is_ok());
        assert!(
            stock.schema(BFA_SCHEMA_ID).is_err(),
            "successful restore must return to the snapshot state"
        );
        drop(stock);
        let names: Vec<String> = std::fs::read_dir(&dir)
            .unwrap()
            .filter_map(|e| e.ok())
            .map(|e| e.file_name().to_string_lossy().into_owned())
            .collect();
        assert!(
            names
                .iter()
                .all(|n| !n.starts_with(".stock-restore-") && !n.starts_with(".stock-backup-")),
            "successful restore must clean up temporary and backup files: {names:?}"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    const SIDECAR_MARKERS: [(&str, &[u8]); 3] = [
        ("-wal", b"wal-marker"),
        ("-shm", b"shm-marker"),
        ("-journal", b"journal-marker"),
    ];

    fn write_sidecar_markers(dir: &Path) {
        for (suffix, bytes) in SIDECAR_MARKERS {
            std::fs::write(sidecar_path(&stock_path(dir), suffix), bytes).unwrap();
        }
    }

    fn assert_sidecar_markers(dir: &Path) {
        for (suffix, bytes) in SIDECAR_MARKERS {
            let path = sidecar_path(&stock_path(dir), suffix);
            assert_eq!(
                std::fs::read(&path).unwrap(),
                bytes,
                "sidecar {suffix} must be restored intact"
            );
        }
    }

    fn assert_no_stock_backup_or_temp(dir: &Path) {
        let names: Vec<String> = std::fs::read_dir(dir)
            .unwrap()
            .filter_map(|e| e.ok())
            .map(|e| e.file_name().to_string_lossy().into_owned())
            .collect();
        assert!(
            names
                .iter()
                .all(|n| !n.starts_with(".stock-restore-") && !n.starts_with(".stock-backup-")),
            "no temporary or backup files may remain: {names:?}"
        );
    }

    /// Regression: the sidecar backup path must be a distinct name, not collide with the main
    /// database backup. With `-wal`/`-shm`/`-journal` present, a failure at any point must restore
    /// the original database and every sidecar byte for byte.
    #[test]
    fn failed_restore_with_sidecars_restores_every_file_without_backup_collision() {
        #[derive(Clone, Copy)]
        enum FailAt {
            FirstMove,
            SecondMove,
            BackupsMoved,
            Renamed,
            PragmaApplied,
        }
        for fail_at in [
            FailAt::FirstMove,
            FailAt::SecondMove,
            FailAt::BackupsMoved,
            FailAt::Renamed,
            FailAt::PragmaApplied,
        ] {
            let name = match fail_at {
                FailAt::FirstMove => "sidecar-fail-move1",
                FailAt::SecondMove => "sidecar-fail-move2",
                FailAt::BackupsMoved => "sidecar-fail-backups",
                FailAt::Renamed => "sidecar-fail-renamed",
                FailAt::PragmaApplied => "sidecar-fail-pragma",
            };
            let (dir, snapshot) = snapshot_with_post_snapshot_data(name);
            write_sidecar_markers(&dir);
            let original_db = std::fs::read(stock_path(&dir)).unwrap();
            let mut moves = 0usize;
            let err = snapshot
                .restore_with_hook(|point| {
                    let fail = match fail_at {
                        FailAt::FirstMove => {
                            point == RestoreHookPoint::FileMoved && {
                                moves += 1;
                                moves == 1
                            }
                        }
                        FailAt::SecondMove => {
                            point == RestoreHookPoint::FileMoved && {
                                moves += 1;
                                moves == 2
                            }
                        }
                        FailAt::BackupsMoved => point == RestoreHookPoint::BackupsMoved,
                        FailAt::Renamed => point == RestoreHookPoint::Renamed,
                        FailAt::PragmaApplied => point == RestoreHookPoint::PragmaApplied,
                    };
                    if fail {
                        Err(StoreError::at(
                            &snapshot.db_path,
                            "injected failure during restore",
                        ))
                    } else {
                        Ok(())
                    }
                })
                .expect_err("injected failure must fail the restore");
            assert!(
                format!("{err}").contains("injected failure"),
                "unexpected error: {err}"
            );
            assert_eq!(
                std::fs::read(stock_path(&dir)).unwrap(),
                original_db,
                "{name}: the original database must be restored byte for byte"
            );
            assert_sidecar_markers(&dir);
            assert_no_stock_backup_or_temp(&dir);
            // Drop the marker sidecars (not valid WAL contents) and verify the database opens.
            for suffix in SIDECAR_SUFFIXES {
                std::fs::remove_file(sidecar_path(&stock_path(&dir), suffix)).unwrap();
            }
            let stock = open_stock(&dir).expect("original database must open after rollback");
            assert!(stock.schema(IFA_SCHEMA_ID).is_ok());
            assert!(stock.schema(BFA_SCHEMA_ID).is_ok());
            drop(stock);
            let _ = std::fs::remove_dir_all(&dir);
        }
    }

    /// With sidecars present a successful restore must not leave a backup name collision: every
    /// backup file is cleaned up and the restored database has the snapshot's content.
    #[test]
    fn successful_restore_with_sidecars_cleans_up_without_collision() {
        let (dir, snapshot) = snapshot_with_post_snapshot_data("sidecar-clean");
        write_sidecar_markers(&dir);
        snapshot.restore().expect("restore must succeed");
        assert_no_stock_backup_or_temp(&dir);
        for suffix in SIDECAR_SUFFIXES {
            // The restore renamed the marker sidecars away; anything left is SQLite's own.
            let path = sidecar_path(&stock_path(&dir), suffix);
            if suffix != "-journal" && path.exists() {
                let content = std::fs::read(&path).unwrap();
                assert_ne!(
                    content,
                    SIDECAR_MARKERS
                        .iter()
                        .find(|(s, _)| *s == suffix)
                        .unwrap()
                        .1,
                    "the old sidecar {suffix} must not survive the restore"
                );
            }
        }
        let stock = open_stock(&dir).unwrap();
        assert!(stock.schema(IFA_SCHEMA_ID).is_ok());
        assert!(
            stock.schema(BFA_SCHEMA_ID).is_err(),
            "successful restore must return to the snapshot state"
        );
        drop(stock);
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// Build a valid RGB stock database with a marker row, in WAL mode with live `-wal`/`-shm`
    /// sidecars, and place copies of all three files at the given backup base path in `target`.
    fn place_backup_set(target: &Path, backup_name: &str, marker: i64) {
        let staging = dir(&format!("staging-{backup_name}"));
        std::fs::create_dir_all(&staging).unwrap();
        {
            let mut stock = open_stock(&staging).unwrap();
            stock
                .import_schema_definition(InflatableFungibleAsset::schema_definition())
                .unwrap();
        }
        let conn = Connection::open(stock_path(&staging)).unwrap();
        let mode: String = conn
            .query_row("PRAGMA journal_mode = WAL", [], |row| row.get(0))
            .unwrap();
        assert_eq!(mode.to_ascii_lowercase(), "wal");
        conn.execute_batch("CREATE TABLE marker (v INTEGER); INSERT INTO marker VALUES (1);")
            .unwrap();
        conn.execute("UPDATE marker SET v = ?1", [marker]).unwrap();
        let base = target.join(backup_name);
        std::fs::copy(stock_path(&staging), &base).unwrap();
        for suffix in SIDECAR_SUFFIXES {
            let src = sidecar_path(&stock_path(&staging), suffix);
            if src.exists() {
                std::fs::copy(&src, sidecar_path(&base, suffix)).unwrap();
            }
        }
        drop(conn);
        let _ = std::fs::remove_dir_all(&staging);
    }

    fn marker_value(stock_path: &Path) -> i64 {
        Connection::open(stock_path)
            .unwrap()
            .query_row("SELECT v FROM marker", [], |row| row.get(0))
            .unwrap()
    }

    /// A crash after moving the live database and sidecars to backup names leaves no canonical
    /// file. The next start must recover the newest complete backup set (main + sidecars) instead
    /// of creating an empty stock beside a ledger that still references the old state.
    #[test]
    fn open_stock_recovers_an_interrupted_restore_from_backup_files() {
        let dir = dir("recover-moved");
        std::fs::create_dir_all(&dir).unwrap();
        place_backup_set(&dir, ".stock-backup-100-1.sqlite", 7);
        let backup_main = dir.join(".stock-backup-100-1.sqlite");
        assert!(backup_main.is_file());
        assert!(!stock_path(&dir).exists());

        let stock = open_stock(&dir).expect("interrupted restore must be recovered");
        assert!(
            stock.schema(IFA_SCHEMA_ID).is_ok(),
            "recovered database must hold the original stock state"
        );
        drop(stock);
        assert!(stock_path(&dir).is_file(), "canonical database restored");
        assert!(
            !backup_main.exists(),
            "the recovered backup must be renamed into place"
        );
        assert_eq!(marker_value(&stock_path(&dir)), 7);

        let names: Vec<String> = std::fs::read_dir(&dir)
            .unwrap()
            .filter_map(|e| e.ok())
            .map(|e| e.file_name().to_string_lossy().into_owned())
            .collect();
        assert!(
            names.iter().all(|n| !n.starts_with(".stock-backup-")),
            "recovered backup set must not leave residue: {names:?}"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// New-format backups embed the restore-attempt creation timestamp in the filename, so the
    /// newest attempt wins even when file mtimes are identical/stale (rename preserves the old
    /// live database's mtime) and even when the timestamp's decimal form would sort the other way
    /// lexicographically (`1000` > `900` numerically, but `"1000" < "900"`).
    #[test]
    fn open_stock_recovers_newest_backup_attempt_when_mtimes_tie() {
        let dir = dir("recover-timestamp");
        std::fs::create_dir_all(&dir).unwrap();
        let older_name = backup_file_name(900, 99, 9);
        let newer_name = backup_file_name(1000, 1, 1);
        place_backup_set(&dir, &older_name, 4);
        place_backup_set(&dir, &newer_name, 5);
        let older = dir.join(&older_name);
        let newer = dir.join(&newer_name);
        let old_time = std::time::SystemTime::now() - Duration::from_secs(3600);
        for base in [&older, &newer] {
            std::fs::File::open(base)
                .unwrap()
                .set_modified(old_time)
                .unwrap();
            for suffix in SIDECAR_SUFFIXES {
                if let Ok(file) = std::fs::File::open(sidecar_path(base, suffix)) {
                    file.set_modified(old_time).unwrap();
                }
            }
        }

        let stock = open_stock(&dir).expect("newest restore attempt must be recovered");
        drop(stock);
        assert_eq!(
            marker_value(&stock_path(&dir)),
            5,
            "the attempt with the newer embedded timestamp must win despite tied old mtimes"
        );
        assert!(older.exists(), "the older backup set is left alone");
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// Multiple leftover backup sets: the newest main backup wins, and its own sidecars are the
    /// ones restored (no cross-set mixing).
    #[test]
    fn open_stock_recovers_the_newest_backup_set() {
        let dir = dir("recover-newest");
        std::fs::create_dir_all(&dir).unwrap();
        place_backup_set(&dir, ".stock-backup-200-1.sqlite", 1);
        place_backup_set(&dir, ".stock-backup-50-9.sqlite", 2);
        let older = dir.join(".stock-backup-200-1.sqlite");
        let newer = dir.join(".stock-backup-50-9.sqlite");
        let now = std::time::SystemTime::now();
        std::fs::File::open(&older)
            .unwrap()
            .set_modified(now - Duration::from_secs(60))
            .unwrap();
        std::fs::File::open(&newer)
            .unwrap()
            .set_modified(now)
            .unwrap();
        for suffix in SIDECAR_SUFFIXES {
            if let Ok(file) = std::fs::File::open(sidecar_path(&older, suffix)) {
                file.set_modified(now - Duration::from_secs(60)).unwrap();
            }
            if let Ok(file) = std::fs::File::open(sidecar_path(&newer, suffix)) {
                file.set_modified(now).unwrap();
            }
        }

        let stock = open_stock(&dir).expect("newest backup set must be recovered");
        drop(stock);
        assert_eq!(
            marker_value(&stock_path(&dir)),
            2,
            "the newest backup set (by mtime) must win"
        );
        assert!(older.exists(), "the older backup set is left alone");
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// A crash after the restore renamed the new snapshot into place (backups not yet cleaned)
    /// leaves a canonical database: the next start uses it and does not resurrect the backup.
    #[test]
    fn open_stock_keeps_canonical_database_when_backups_are_left_behind() {
        let dir = dir("recover-after-rename");
        std::fs::create_dir_all(&dir).unwrap();
        place_backup_set(&dir, ".stock-backup-300-1.sqlite", 1);
        {
            let mut stock = open_stock(&dir).unwrap();
            // `open_stock` above recovered the backup; simulate a committed restore's leftover
            // backup beside a canonical database holding a different state.
            stock
                .import_schema_definition(BridgedFungibleAsset::schema_definition())
                .unwrap();
        }
        let leftover = dir.join(".stock-backup-999-9.sqlite");
        place_backup_set(&dir, ".stock-backup-999-9.sqlite", 3);

        let stock = open_stock(&dir).expect("canonical database must open");
        assert!(stock.schema(IFA_SCHEMA_ID).is_ok());
        assert!(
            stock.schema(BFA_SCHEMA_ID).is_ok(),
            "the canonical database must not be replaced by a leftover backup"
        );
        drop(stock);
        assert_eq!(marker_value(&stock_path(&dir)), 1);
        assert!(leftover.exists(), "leftover backup is left untouched");
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// No backup present: a new directory still starts as an empty stock (and stray sidecar
    /// backups without a main backup are not mistaken for a recoverable set).
    #[test]
    fn open_stock_without_backups_starts_empty() {
        let dir = dir("recover-none");
        std::fs::create_dir_all(&dir).unwrap();
        std::fs::write(dir.join(".stock-backup-1-1.sqlite-wal"), b"stray").unwrap();
        let stock = open_stock(&dir).expect("a fresh directory must open");
        assert!(stock.contracts().next().is_none());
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
