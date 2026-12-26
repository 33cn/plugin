//! Sidecar configuration.

use std::path::{Path, PathBuf};
use std::str::FromStr;

use anyhow::{anyhow, bail, Context, Result};
use bitcoin::hex::FromHex;
use bitcoin::{Network, PublicKey};
use serde::Deserialize;

/// Which profile this sidecar process runs.
///
/// `Full` is the original sidecar: it owns the wallet, the ledger, and the receive/seal/withdraw
/// state and serves every RPC. `Validator` is a signing-node profile: it opens the RGB stock and
/// installs the trusted schema rules, resolves witnesses through btcd, and serves only the
/// stateless validation surface. It never opens the wallet or ledger, so it cannot build
/// transactions or answer ledger-derived queries (see `crate::service::ValidatorSidecarService`).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum SidecarMode {
    Full,
    Validator,
}

/// Environment variable selecting [`SidecarMode`].
pub const MODE_ENV: &str = "RGB_SIDECAR_MODE";

impl SidecarMode {
    /// Parse a mode name. Unset/empty is [`SidecarMode::Full`], preserving the previous behaviour
    /// for every existing deployment.
    pub fn parse(value: &str) -> Result<Self> {
        match value.trim().to_ascii_lowercase().as_str() {
            "" | "full" => Ok(Self::Full),
            "validator" | "validator-only" => Ok(Self::Validator),
            other => Err(anyhow!(
                "{MODE_ENV}={other:?} is not a sidecar mode (expected \"full\" or \"validator\")"
            )),
        }
    }

    /// The mode this process was started in.
    pub fn from_env() -> Result<Self> {
        Self::parse(&std::env::var(MODE_ENV).unwrap_or_default())
    }
}

/// One threshold-key generation known to the sidecar. The sidecar holds no private key; it only
/// needs each generation's compressed group pubkey to derive its P2WPKH pool script, shared seal
/// script and per-user P2WSH scripts.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct TssGeneration {
    pub generation: u64,
    pub pubkey: String,
}

/// Runtime configuration of the RGB sidecar.
///
/// The TSS group's *bare compressed* secp256k1 pubkey is the single descriptor key
/// (`wpkh(<pubkey>)`), so the sidecar never holds a private key.
#[derive(Clone, Debug)]
pub struct Config {
    /// Directory for persisted state (the SQLite stock + `ledger.json`).
    pub data_dir: PathBuf,
    /// btcd JSON-RPC endpoint, `host:port` (e.g. `btcd:18443`). TLS is used when
    /// `btc_rpc_cert` is set (btcd serves a self-signed cert, CA:TRUE).
    pub btc_rpc_host: String,
    /// btcd RPC user.
    pub btc_rpc_user: String,
    /// btcd RPC password.
    pub btc_rpc_pass: String,
    /// Optional path to btcd's `rpc.cert` (PEM) to trust for TLS. `None` => plain HTTP
    /// (test-only convenience; the production path always sets the cert).
    pub btc_rpc_cert: Option<PathBuf>,
    /// Bitcoin network (regtest/testnet/mainnet).
    pub network: Network,
    /// Compressed pubkey hex of the TSS key. `wpkh(<this>)` is the descriptor.
    pub tss_pubkey_hex: String,
    /// All known threshold-key generations (current and historical). Empty in tests/legacy
    /// deployments: treated as a single generation 0 carrying `tss_pubkey_hex`.
    pub tss_generations: Vec<TssGeneration>,
    /// Generation number of the current main pool (`tss_pubkey_hex`).
    pub current_generation: u64,
    /// gRPC listen address, e.g. `0.0.0.0:50061`.
    pub grpc_listen: String,
    /// Contracts this deployment declares. Adopted during `RgbEngine::open`, and a declaration
    /// that does not hold up **fails the start** (see `engine::apply_declared_contracts`).
    pub contracts: Vec<ContractDecl>,
}

/// One contract a deployment declares, from the file `RGB_SIDECAR_CONTRACTS` points at:
///
/// ```json
/// { "contracts": [
///     { "symbol": "USDT", "assetId": "rgb:...", "genesisConsignment": "<hex>" },
///     { "symbol": "USDT2", "assetId": "rgb:...", "genesisConsignmentFile": "/etc/rgb/usdt.genesis.hex" }
/// ] }
/// ```
///
/// The file (rather than an env list) because a genesis consignment is ~12 KB of hex per
/// contract — far past what an env var should carry, and a mounted file is the natural shape
/// for something an operator has to be able to diff and rotate.
#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct ContractDecl {
    /// The sidecar's own name for the asset — the `asset_symbol` every other RPC takes.
    pub symbol: String,
    /// The contract id the operator expects these bytes to be (`rgb:...`). Verified against the
    /// consignment at adopt time, so a stale or mixed-up declaration fails loudly instead of
    /// silently registering the wrong asset.
    pub asset_id: String,
    /// The genesis consignment, hex-encoded inline. Exclusive with `genesis_consignment_file`.
    #[serde(default)]
    pub genesis_consignment: Option<String>,
    /// Path to a file holding that same hex. Exclusive with `genesis_consignment`.
    #[serde(default)]
    pub genesis_consignment_file: Option<PathBuf>,
}

impl ContractDecl {
    /// The declared consignment bytes, from whichever source this declaration used.
    pub fn genesis_bytes(&self) -> Result<Vec<u8>> {
        let hex = match (&self.genesis_consignment, &self.genesis_consignment_file) {
            (Some(_), Some(_)) => {
                return Err(anyhow!(
                "contract {}: set either genesisConsignment or genesisConsignmentFile, not both",
                self.symbol
            ))
            }
            (None, None) => {
                return Err(anyhow!(
                    "contract {}: one of genesisConsignment or genesisConsignmentFile is required",
                    self.symbol
                ))
            }
            (Some(inline), None) => inline.clone(),
            (None, Some(path)) => std::fs::read_to_string(path).with_context(|| {
                format!(
                    "contract {}: read genesisConsignmentFile {}",
                    self.symbol,
                    path.display()
                )
            })?,
        };
        // Whitespace is stripped rather than only trimmed: a wrapped or newline-terminated hex
        // file is a normal thing for an operator to produce, and failing on it would be a
        // config puzzle, not a safety property.
        let compact: String = hex.chars().filter(|c| !c.is_whitespace()).collect();
        if compact.is_empty() {
            return Err(anyhow!(
                "contract {}: the genesis consignment is empty",
                self.symbol
            ));
        }
        Vec::<u8>::from_hex(&compact).map_err(|e| {
            anyhow!(
                "contract {}: genesis consignment is not valid hex: {e}",
                self.symbol
            )
        })
    }
}

/// Read the declarations file `RGB_SIDECAR_CONTRACTS` points at.
pub fn load_contract_declarations(path: &Path) -> Result<Vec<ContractDecl>> {
    #[derive(Deserialize)]
    #[serde(rename_all = "camelCase", deny_unknown_fields)]
    struct Declarations {
        #[serde(default)]
        contracts: Vec<ContractDecl>,
    }

    let raw = std::fs::read_to_string(path)
        .with_context(|| format!("read RGB_SIDECAR_CONTRACTS file {}", path.display()))?;
    let parsed: Declarations = serde_json::from_str(&raw)
        .with_context(|| format!("parse RGB_SIDECAR_CONTRACTS file {}", path.display()))?;
    for c in &parsed.contracts {
        if c.symbol.is_empty() {
            return Err(anyhow!(
                "{}: a contract entry has an empty symbol",
                path.display()
            ));
        }
        if c.asset_id.is_empty() {
            return Err(anyhow!(
                "{}: contract {} has an empty assetId",
                path.display(),
                c.symbol
            ));
        }
    }
    Ok(parsed.contracts)
}

/// Environment variable explicitly allowing development/test defaults (loopback-safe only:
/// regtest network, root/1314 btcd credentials, the fixed dev TSS pubkey). Production must not
/// set this; without it the sidecar refuses to start on any of those defaults.
pub const DEV_DEFAULTS_ENV: &str = "RGB_SIDECAR_ALLOW_DEV_DEFAULTS";

/// The fixed test TSS pubkey (compressed secp256k1 key of secret 0x11...). Only accepted when
/// [`DEV_DEFAULTS_ENV`] is explicitly enabled.
pub const DEV_TEST_TSS_PUBKEY_HEX: &str =
    "034f355bdcb7cc0af728ef3cceb9615d90684bb5b2ca5f859ab0f0b704075871aa";

/// Parse [`DEV_DEFAULTS_ENV`] (`true` / `1`, case-insensitive).
pub fn parse_allow_dev_defaults(value: Option<&str>) -> bool {
    value.is_some_and(|v| {
        let v = v.trim();
        v.eq_ignore_ascii_case("true") || v == "1"
    })
}

/// Strict network parser: unknown/empty values are errors (the old parser silently fell back
/// to regtest, which is dangerous for production defaults).
pub fn parse_network(value: &str) -> Result<Network> {
    match value.trim().to_ascii_lowercase().as_str() {
        "mainnet" | "bitcoin" => Ok(Network::Bitcoin),
        "testnet" => Ok(Network::Testnet),
        "testnet4" => Ok(Network::Testnet4),
        "signet" => Ok(Network::Signet),
        "regtest" => Ok(Network::Regtest),
        "" => bail!("RGB_SIDECAR_NETWORK is empty; set it explicitly"),
        other => bail!("RGB_SIDECAR_NETWORK={other:?} is not a supported network"),
    }
}

/// Startup settings resolved from the environment with production-safe defaults.
#[derive(Clone, Debug)]
pub struct StartupSettings {
    pub network: Network,
    pub btc_rpc_host: String,
    pub btc_rpc_user: String,
    pub btc_rpc_pass: String,
    pub btc_rpc_cert: Option<PathBuf>,
    pub tss_pubkey_hex: String,
    pub tss_generations: Vec<TssGeneration>,
    pub current_generation: u64,
    pub grpc_listen: String,
}

/// Resolve and validate startup settings. Production defaults are fail-closed: an explicit
/// network, non-default btcd credentials, and a non-test TSS pubkey are required unless
/// [`DEV_DEFAULTS_ENV`] is set to `true`/`1`. The default gRPC listen address is loopback.
pub fn resolve_startup_settings(
    getenv: impl Fn(&str) -> Option<String>,
) -> Result<StartupSettings> {
    let get = |key: &str| {
        getenv(key)
            .map(|v| v.trim().to_string())
            .filter(|v| !v.is_empty())
    };
    let allow_dev = parse_allow_dev_defaults(getenv(DEV_DEFAULTS_ENV).as_deref());

    let network = match get("RGB_SIDECAR_NETWORK") {
        Some(raw) => parse_network(&raw)?,
        None if allow_dev => Network::Regtest,
        None => bail!(
            "RGB_SIDECAR_NETWORK must be set explicitly (mainnet/bitcoin/testnet/testnet4/\
             signet/regtest); set {DEV_DEFAULTS_ENV}=true only for local dev/test"
        ),
    };

    let btc_rpc_host = match get("RGB_BITCOIND_RPC") {
        Some(host) => host,
        None if allow_dev => "btcd:18443".to_string(),
        None => bail!("RGB_BITCOIND_RPC must be set explicitly"),
    };
    let btc_rpc_user = match get("RGB_BITCOIND_USER") {
        Some(user) => user,
        None if allow_dev => "root".to_string(),
        None => bail!("RGB_BITCOIND_USER must be set explicitly"),
    };
    if !allow_dev && btc_rpc_user == "root" {
        bail!(
            "refusing default btcd RPC user \"root\"; set a non-default credential or set \
             {DEV_DEFAULTS_ENV}=true for dev/test"
        );
    }
    let btc_rpc_pass = match get("RGB_BITCOIND_PASS") {
        Some(pass) => pass,
        None if allow_dev => "1314".to_string(),
        None => bail!("RGB_BITCOIND_PASS must be set explicitly"),
    };
    if !allow_dev && btc_rpc_pass == "1314" {
        bail!(
            "refusing default btcd RPC password; set a strong credential or set \
             {DEV_DEFAULTS_ENV}=true for dev/test"
        );
    }
    let btc_rpc_cert = get("RGB_BITCOIND_CERT").map(PathBuf::from);

    let normalize_pubkey = |raw: &str, source: &str| -> Result<String> {
        let stripped = raw
            .trim()
            .strip_prefix("0x")
            .or_else(|| raw.trim().strip_prefix("0X"))
            .unwrap_or(raw.trim())
            .to_string();
        if !allow_dev && stripped.eq_ignore_ascii_case(DEV_TEST_TSS_PUBKEY_HEX) {
            bail!(
                "refusing the built-in test TSS pubkey in production; set the real group key or \
                 set {DEV_DEFAULTS_ENV}=true for dev/test"
            );
        }
        let parsed = PublicKey::from_str(&stripped)
            .map_err(|e| anyhow!("{source} is not a valid secp256k1 pubkey: {e}"))?;
        if !parsed.compressed {
            bail!("{source} must be a 33-byte compressed pubkey");
        }
        // Normalize to lowercase so hex pubkeys compare case-insensitively across
        // RGB_SIDECAR_TSS_PUBKEY and RGB_SIDECAR_TSS_GENERATIONS.
        Ok(stripped.to_ascii_lowercase())
    };

    let (tss_pubkey_hex, tss_generations, current_generation) = if let Some(raw_gens) =
        get("RGB_SIDECAR_TSS_GENERATIONS")
    {
        let mut gens: Vec<TssGeneration> = serde_json::from_str(&raw_gens)
            .map_err(|e| anyhow!("RGB_SIDECAR_TSS_GENERATIONS is not valid JSON: {e}"))?;
        if gens.is_empty() {
            bail!("RGB_SIDECAR_TSS_GENERATIONS must contain at least one generation");
        }
        let mut seen = std::collections::HashSet::new();
        let mut seen_pubkeys = std::collections::HashSet::new();
        for g in &mut gens {
            if !seen.insert(g.generation) {
                bail!(
                    "RGB_SIDECAR_TSS_GENERATIONS has duplicate generation {}",
                    g.generation
                );
            }
            g.pubkey = normalize_pubkey(&g.pubkey, "RGB_SIDECAR_TSS_GENERATIONS pubkey")?;
            if !seen_pubkeys.insert(g.pubkey.clone()) {
                bail!(
                    "RGB_SIDECAR_TSS_GENERATIONS has duplicate pubkey {}",
                    g.pubkey
                );
            }
        }
        gens.sort_by_key(|g| g.generation);
        let current = match get("RGB_SIDECAR_CURRENT_GENERATION") {
            Some(raw) => raw
                .parse::<u64>()
                .map_err(|e| anyhow!("RGB_SIDECAR_CURRENT_GENERATION={raw:?}: {e}"))?,
            None => gens.iter().map(|g| g.generation).max().unwrap_or(0),
        };
        let current_entry = gens
                .iter()
                .find(|g| g.generation == current)
                .ok_or_else(|| anyhow!(
                    "RGB_SIDECAR_CURRENT_GENERATION={current} is not listed in RGB_SIDECAR_TSS_GENERATIONS"
                ))?;
        let pubkey = current_entry.pubkey.clone();
        if let Some(explicit) = get("RGB_SIDECAR_TSS_PUBKEY") {
            let explicit = normalize_pubkey(&explicit, "RGB_SIDECAR_TSS_PUBKEY")?;
            if explicit != pubkey {
                bail!(
                        "RGB_SIDECAR_TSS_PUBKEY does not match the current generation in RGB_SIDECAR_TSS_GENERATIONS"
                    );
            }
        }
        (pubkey, gens, current)
    } else {
        let raw = match get("RGB_SIDECAR_TSS_PUBKEY") {
            Some(pubkey) => pubkey,
            None if allow_dev => DEV_TEST_TSS_PUBKEY_HEX.to_string(),
            None => bail!(
                "RGB_SIDECAR_TSS_PUBKEY (or RGB_SIDECAR_TSS_GENERATIONS) must be set explicitly; \
                     set {DEV_DEFAULTS_ENV}=true only for local dev/test"
            ),
        };
        let pubkey = normalize_pubkey(&raw, "RGB_SIDECAR_TSS_PUBKEY")?;
        let gens = vec![TssGeneration {
            generation: 0,
            pubkey: pubkey.clone(),
        }];
        (pubkey, gens, 0)
    };

    let grpc_listen = get("RGB_SIDECAR_LISTEN").unwrap_or_else(|| "127.0.0.1:50061".to_string());

    Ok(StartupSettings {
        network,
        btc_rpc_host,
        btc_rpc_user,
        btc_rpc_pass,
        btc_rpc_cert,
        tss_pubkey_hex,
        tss_generations,
        current_generation,
        grpc_listen,
    })
}

impl Config {
    pub fn tss_descriptor(&self) -> String {
        format!("wpkh({})", self.tss_pubkey_hex)
    }

    pub fn ledger_path(&self) -> PathBuf {
        self.data_dir.join("ledger.json")
    }

    /// 提现构建的冷层归档目录（O3）：`builds/<sha256(seal 集合)>.json`，每笔提现一个文件。
    /// 与热账本分开，好让热账本的每次全量重写不再拖着全部提现历史。
    pub fn builds_dir(&self) -> PathBuf {
        self.data_dir.join("builds")
    }

    /// 用户 P2WSH 充值脚本注册表（program → witnessScript + userID）。必须持久化：重启后
    /// watch 集一丢，已经打进用户充值地址的 BTC 就没有 witnessScript 可签（花不掉）。
    pub fn user_scripts_path(&self) -> PathBuf {
        self.data_dir.join("user_scripts.json")
    }

    pub fn stock_dir(&self) -> PathBuf {
        self.data_dir.join("stock")
    }
}

#[cfg(test)]
mod test {
    use super::*;

    fn decl_file(name: &str, body: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!(
            "rgb-sidecar-decl-test-{}-{:?}",
            std::process::id(),
            std::thread::current().id()
        ));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join(name);
        std::fs::write(&path, body).unwrap();
        path
    }

    #[test]
    fn sidecar_mode_defaults_to_full_and_refuses_typos() {
        for full in ["", "full", " FULL ", "Full"] {
            assert_eq!(
                SidecarMode::parse(full).unwrap(),
                SidecarMode::Full,
                "{full:?}"
            );
        }
        for validator in ["validator", "VALIDATOR", "validator-only"] {
            assert_eq!(
                SidecarMode::parse(validator).unwrap(),
                SidecarMode::Validator,
                "{validator:?}"
            );
        }
        let err = SidecarMode::parse("validat0r").unwrap_err();
        assert!(
            format!("{err:#}").contains("RGB_SIDECAR_MODE"),
            "got: {err:#}"
        );
    }

    #[test]
    fn declarations_load_from_inline_hex_and_from_a_file() {
        let path = decl_file(
            "inline.json",
            r#"{"contracts":[
                 {"symbol":"USDT","assetId":"rgb:v_TEST-1","genesisConsignment":"deadbeef"}
               ]}"#,
        );
        let decls = load_contract_declarations(&path).unwrap();
        assert_eq!(decls.len(), 1);
        assert_eq!(decls[0].symbol, "USDT");
        assert_eq!(decls[0].asset_id, "rgb:v_TEST-1");
        assert_eq!(
            decls[0].genesis_bytes().unwrap(),
            vec![0xde, 0xad, 0xbe, 0xef]
        );

        // A file source, with the newlines + indent a wrapped hex invites.
        let hex_path = decl_file("consignment.hex", "dead\n  beef\n");
        let path = decl_file(
            "file.json",
            &format!(
                r#"{{"contracts":[{{"symbol":"USDT","assetId":"rgb:v_TEST-1",
                   "genesisConsignmentFile":{}}}]}}"#,
                serde_json::to_string(&hex_path).unwrap()
            ),
        );
        let decls = load_contract_declarations(&path).unwrap();
        assert_eq!(
            decls[0].genesis_bytes().unwrap(),
            vec![0xde, 0xad, 0xbe, 0xef],
            "whitespace inside a hex file must not be a config puzzle"
        );
    }

    #[test]
    fn a_declaration_must_name_exactly_one_source() {
        let both = ContractDecl {
            symbol: "USDT".into(),
            asset_id: "rgb:v_X".into(),
            genesis_consignment: Some("deadbeef".into()),
            genesis_consignment_file: Some("/tmp/whatever".into()),
        };
        let err = both.genesis_bytes().unwrap_err();
        assert!(format!("{err:#}").contains("not both"), "got: {err:#}");

        let neither = ContractDecl {
            symbol: "USDT".into(),
            asset_id: "rgb:v_X".into(),
            genesis_consignment: None,
            genesis_consignment_file: None,
        };
        let err = neither.genesis_bytes().unwrap_err();
        assert!(format!("{err:#}").contains("is required"), "got: {err:#}");

        let missing = ContractDecl {
            symbol: "USDT".into(),
            asset_id: "rgb:v_X".into(),
            genesis_consignment: None,
            genesis_consignment_file: Some("/nonexistent/consignment.hex".into()),
        };
        let err = missing.genesis_bytes().unwrap_err();
        assert!(
            format!("{err:#}").contains("read genesisConsignmentFile"),
            "got: {err:#}"
        );
    }

    #[test]
    fn malformed_declarations_are_rejected() {
        // A typo'd key is a config error, not a silently ignored field.
        let path = decl_file(
            "typo.json",
            r#"{"contracts":[{"symbol":"USDT","assetID":"rgb:v_X","genesisConsignment":"00"}]}"#,
        );
        let err = load_contract_declarations(&path).unwrap_err();
        assert!(
            format!("{err:#}").contains("parse RGB_SIDECAR_CONTRACTS file"),
            "got: {err:#}"
        );

        let path = decl_file(
            "empty-symbol.json",
            r#"{"contracts":[{"symbol":"","assetId":"rgb:v_X","genesisConsignment":"00"}]}"#,
        );
        assert!(
            format!("{:#}", load_contract_declarations(&path).unwrap_err())
                .contains("empty symbol")
        );

        let path = decl_file(
            "empty-asset.json",
            r#"{"contracts":[{"symbol":"USDT","assetId":"","genesisConsignment":"00"}]}"#,
        );
        assert!(
            format!("{:#}", load_contract_declarations(&path).unwrap_err())
                .contains("empty assetId")
        );

        let path = decl_file(
            "not-hex.json",
            r#"{"contracts":[{"symbol":"USDT","assetId":"rgb:v_X","genesisConsignment":"zz"}]}"#,
        );
        assert!(format!(
            "{:#}",
            load_contract_declarations(&path).unwrap()[0]
                .genesis_bytes()
                .unwrap_err()
        )
        .contains("not valid hex"));
    }
}

#[cfg(test)]
mod startup_settings_tests {
    use super::*;
    use std::collections::HashMap;

    fn env(pairs: &[(&str, &str)]) -> impl Fn(&str) -> Option<String> {
        let map: HashMap<String, String> = pairs
            .iter()
            .map(|(k, v)| (k.to_string(), v.to_string()))
            .collect();
        move |key: &str| map.get(key).cloned()
    }

    #[test]
    fn production_settings_require_explicit_non_default_values() {
        // Everything unset: refuses before defaults can be used.
        assert!(resolve_startup_settings(env(&[])).is_err());
        // Default credentials / test key are refused without the dev flag.
        let err = resolve_startup_settings(env(&[
            ("RGB_SIDECAR_NETWORK", "mainnet"),
            ("RGB_BITCOIND_RPC", "node:8332"),
            ("RGB_BITCOIND_USER", "root"),
            ("RGB_BITCOIND_PASS", "1314"),
            ("RGB_SIDECAR_TSS_PUBKEY", DEV_TEST_TSS_PUBKEY_HEX),
        ]))
        .unwrap_err();
        assert!(format!("{err:#}").contains("root") || format!("{err:#}").contains("default"));
        let err = resolve_startup_settings(env(&[
            ("RGB_SIDECAR_NETWORK", "mainnet"),
            ("RGB_BITCOIND_RPC", "node:8332"),
            ("RGB_BITCOIND_USER", "bridge"),
            ("RGB_BITCOIND_PASS", "1314"),
            ("RGB_SIDECAR_TSS_PUBKEY", DEV_TEST_TSS_PUBKEY_HEX),
        ]))
        .unwrap_err();
        assert!(format!("{err:#}").contains("default"));
        let err = resolve_startup_settings(env(&[
            ("RGB_SIDECAR_NETWORK", "mainnet"),
            ("RGB_BITCOIND_RPC", "node:8332"),
            ("RGB_BITCOIND_USER", "bridge"),
            ("RGB_BITCOIND_PASS", "strong-secret"),
            ("RGB_SIDECAR_TSS_PUBKEY", DEV_TEST_TSS_PUBKEY_HEX),
        ]))
        .unwrap_err();
        assert!(format!("{err:#}").contains("test TSS pubkey"));

        // Explicit production values succeed; default listen stays loopback.
        let ok = resolve_startup_settings(env(&[
            ("RGB_SIDECAR_NETWORK", "mainnet"),
            ("RGB_BITCOIND_RPC", "node:8332"),
            ("RGB_BITCOIND_USER", "bridge"),
            ("RGB_BITCOIND_PASS", "strong-secret"),
            (
                "RGB_SIDECAR_TSS_PUBKEY",
                "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798",
            ),
        ]))
        .expect("production settings");
        assert_eq!(ok.network, Network::Bitcoin);
        assert_eq!(ok.grpc_listen, "127.0.0.1:50061");
    }

    #[test]
    fn dev_flag_allows_test_defaults_explicitly() {
        let ok = resolve_startup_settings(env(&[("RGB_SIDECAR_ALLOW_DEV_DEFAULTS", "true")]))
            .expect("dev defaults");
        assert_eq!(ok.network, Network::Regtest);
        assert_eq!(ok.btc_rpc_user, "root");
        assert_eq!(ok.btc_rpc_pass, "1314");
        assert_eq!(ok.tss_pubkey_hex, DEV_TEST_TSS_PUBKEY_HEX);
        assert_eq!(ok.grpc_listen, "127.0.0.1:50061");
    }

    #[test]
    fn hex_prefixed_pubkey_is_normalized() {
        let ok = resolve_startup_settings(env(&[
            ("RGB_SIDECAR_ALLOW_DEV_DEFAULTS", "true"),
            (
                "RGB_SIDECAR_TSS_PUBKEY",
                "0x034f355bdcb7cc0af728ef3cceb9615d90684bb5b2ca5f859ab0f0b704075871aa",
            ),
        ]))
        .expect("hex-prefixed pubkey");
        assert_eq!(ok.tss_pubkey_hex, DEV_TEST_TSS_PUBKEY_HEX);
    }

    #[test]
    fn multi_generation_settings_parse_and_validate() {
        const PUB0: &str = "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798";
        const PUB1: &str = "03d1ee32d73a68fe4cef8b5736a0ec96bd4cd3395b3dfee7d6423acc857b286ec2";
        let gens = format!(
            r#"[{{"generation":0,"pubkey":"0x{PUB0}"}},{{"generation":1,"pubkey":"{PUB1}"}}]"#
        );
        let ok = resolve_startup_settings(env(&[
            ("RGB_SIDECAR_ALLOW_DEV_DEFAULTS", "true"),
            ("RGB_SIDECAR_TSS_GENERATIONS", &gens),
            ("RGB_SIDECAR_CURRENT_GENERATION", "1"),
        ]))
        .expect("multi generation settings");
        assert_eq!(ok.current_generation, 1);
        assert_eq!(ok.tss_pubkey_hex, PUB1);
        assert_eq!(ok.tss_generations.len(), 2);
        assert_eq!(ok.tss_generations[0].pubkey, PUB0);

        // Default current generation is the highest listed one.
        let ok = resolve_startup_settings(env(&[
            ("RGB_SIDECAR_ALLOW_DEV_DEFAULTS", "true"),
            ("RGB_SIDECAR_TSS_GENERATIONS", &gens),
        ]))
        .unwrap();
        assert_eq!(ok.current_generation, 1);

        // Explicit legacy pubkey must agree with the current generation entry.
        let err = resolve_startup_settings(env(&[
            ("RGB_SIDECAR_ALLOW_DEV_DEFAULTS", "true"),
            ("RGB_SIDECAR_TSS_GENERATIONS", &gens),
            ("RGB_SIDECAR_TSS_PUBKEY", PUB0),
        ]))
        .unwrap_err();
        assert!(format!("{err:#}").contains("does not match"));

        // Current generation missing is rejected.
        let err = resolve_startup_settings(env(&[
            ("RGB_SIDECAR_ALLOW_DEV_DEFAULTS", "true"),
            ("RGB_SIDECAR_TSS_GENERATIONS", &gens),
            ("RGB_SIDECAR_CURRENT_GENERATION", "9"),
        ]))
        .unwrap_err();
        assert!(format!("{err:#}").contains("not listed"));
    }

    #[test]
    fn pubkey_hex_comparison_is_case_insensitive_and_duplicates_are_rejected() {
        const PUB0: &str = "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798";
        const PUB1: &str = "03d1ee32d73a68fe4cef8b5736a0ec96bd4cd3395b3dfee7d6423acc857b286ec2";
        // Mixed-case pubkeys in the generations list and an upper-case legacy pubkey must agree.
        let gens = format!(
            r#"[{{"generation":0,"pubkey":"{}"}},{{"generation":1,"pubkey":"{}"}}]"#,
            PUB0.to_uppercase(),
            PUB1.to_uppercase()
        );
        let ok = resolve_startup_settings(env(&[
            ("RGB_SIDECAR_ALLOW_DEV_DEFAULTS", "true"),
            ("RGB_SIDECAR_TSS_GENERATIONS", &gens),
            ("RGB_SIDECAR_CURRENT_GENERATION", "1"),
            (
                "RGB_SIDECAR_TSS_PUBKEY",
                &format!("0X{}", PUB1.to_uppercase()),
            ),
        ]))
        .expect("case-insensitive pubkey match");
        assert_eq!(ok.tss_pubkey_hex, PUB1);
        assert_eq!(ok.tss_generations[0].pubkey, PUB0);
        assert_eq!(ok.tss_generations[1].pubkey, PUB1);

        // Legacy explicit pubkey that differs only by case must still match.
        let ok = resolve_startup_settings(env(&[
            ("RGB_SIDECAR_ALLOW_DEV_DEFAULTS", "true"),
            ("RGB_SIDECAR_TSS_GENERATIONS", &gens),
            ("RGB_SIDECAR_CURRENT_GENERATION", "1"),
            ("RGB_SIDECAR_TSS_PUBKEY", PUB1),
        ]))
        .expect("lower-case explicit pubkey matches upper-case generation");
        assert_eq!(ok.tss_pubkey_hex, PUB1);

        // Duplicate pubkeys across generations are rejected even when their hex case differs.
        let dup = format!(
            r#"[{{"generation":0,"pubkey":"{}"}},{{"generation":1,"pubkey":"{}"}}]"#,
            PUB0,
            PUB0.to_uppercase()
        );
        let err = resolve_startup_settings(env(&[
            ("RGB_SIDECAR_ALLOW_DEV_DEFAULTS", "true"),
            ("RGB_SIDECAR_TSS_GENERATIONS", &dup),
        ]))
        .unwrap_err();
        assert!(format!("{err:#}").contains("duplicate pubkey"));
    }

    #[test]
    fn unknown_network_and_bad_pubkey_are_rejected() {
        assert!(parse_network("").is_err());
        assert!(parse_network("moonnet").is_err());
        assert_eq!(parse_network(" SIGNET ").unwrap(), Network::Signet);
        let err = resolve_startup_settings(env(&[
            ("RGB_SIDECAR_ALLOW_DEV_DEFAULTS", "true"),
            ("RGB_SIDECAR_NETWORK", "moonnet"),
        ]))
        .unwrap_err();
        assert!(format!("{err:#}").contains("network") || format!("{err:#}").contains("NETWORK"));
    }
}
