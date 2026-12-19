//! Validator-only sidecar profile.
//!
//! A signing node can run this profile to validate consignments on its own, instead of trusting
//! the official node's sidecar. It opens the RGB stock and installs the trusted schema rules
//! (read-only), resolves witnesses through the Bitcoin node, and **never opens the wallet or the
//! application ledger** — so it cannot create receives, settle transfers, build PSBTs, sweep,
//! withdraw or consolidate. Those RPCs are reported as `UNIMPLEMENTED` by
//! [`crate::service::ValidatorSidecarService`].
//!
//! The validation code path is shared with the full engine
//! ([`validate_consignment_with`](crate::engine::validate_consignment_with),
//! [`inspect_consignment`](crate::engine::inspect_consignment)); this module only supplies the
//! missing pieces (a btcd-backed witness resolver and a "no watch set" script view).

use std::str::FromStr;
use std::sync::Arc;

use anyhow::{anyhow, Result};
use bitcoin::{CompressedPublicKey, ScriptBuf, Transaction, Txid};
use rgbcore::ChainNet;
use rgbstd::containers::{ConsignmentExt, ResolveClaim};
use rgbstd::persistence::sqlite::SqliteStock;

use crate::config::Config;
use crate::engine::{
    describe_contract, hex_encode, inspect_consignment, install_builtin_schemas,
    validate_consignment_with, BtcdResolver, ConsignmentInspection, OffchainResolver,
    SealScriptView,
};
use crate::invoice::{
    consignment_from_bytes_with_resolver, contract_from_bytes_with_resolver, network_to_chainnet,
};
use crate::ledger::AssetRec;
use crate::rpc::BtcdRpc;
use crate::store::open_stock;

/// A validator-only engine: RGB stock + schema rules + a read-only witness resolver.
///
/// It holds no wallet, no ledger, no receive/seal state and never writes stock state. The only
/// state it owns is the list of contracts declared through `RGB_SIDECAR_CONTRACTS`, described
/// (not adopted) at startup so `ListAssets` can report their precision.
pub struct ValidatorEngine {
    cfg: Config,
    stock: SqliteStock,
    rpc: Arc<BtcdRpc>,
    chain_net: ChainNet,
    tss_script: ScriptBuf,
    resolver: BtcdResolver,
    assets: Vec<AssetRec>,
    claim_resolver: Option<Box<dyn ResolveClaim + Send + Sync>>,
}

impl ValidatorEngine {
    /// Open the validator profile.
    ///
    /// Fails the start when the stock cannot be opened, when the trusted schemas cannot be
    /// installed, or when a declared contract's genesis cannot be validated/described (a missing
    /// schema, a malformed consignment, a declared id that does not match the bytes). It never
    /// substitutes an empty stock for a broken one.
    pub fn open(cfg: Config) -> Result<Self> {
        std::fs::create_dir_all(&cfg.data_dir)?;
        std::fs::create_dir_all(cfg.stock_dir())?;

        let mut stock = open_stock(&cfg.stock_dir()).map_err(|e| {
            anyhow!(
                "validator mode: open RGB stock in {}: {e} — refusing to start",
                cfg.stock_dir().display()
            )
        })?;
        // Schema rules are the trusted validation input; an installation failure must abort.
        install_builtin_schemas(&mut stock).map_err(|e| {
            anyhow!(
                "validator mode: install RGB schemas in {}: {e} — refusing to start",
                cfg.stock_dir().display()
            )
        })?;

        let rpc = Arc::new(BtcdRpc::connect(
            &cfg.btc_rpc_host,
            &cfg.btc_rpc_user,
            &cfg.btc_rpc_pass,
            cfg.btc_rpc_cert.as_deref(),
            cfg.network,
        )?);
        let chain_net = network_to_chainnet(cfg.network);
        let tss_script = derive_tss_script(&cfg)?;
        let resolver = BtcdResolver::new(rpc.clone(), chain_net);

        let mut engine = Self {
            cfg,
            stock,
            rpc,
            chain_net,
            tss_script,
            resolver,
            assets: Vec::new(),
            claim_resolver: None,
        };
        engine.load_declared_assets()?;
        Ok(engine)
    }

    /// Configure the external bridge view used to confirm RGB `Claim`s (BFA mints). Without one a
    /// claim-bearing consignment is refused, exactly as in the full engine.
    pub fn set_claim_resolver(&mut self, resolver: Box<dyn ResolveClaim + Send + Sync>) {
        self.claim_resolver = Some(resolver);
    }

    /// The contracts this deployment declared, described from their genesis consignments.
    pub fn list_assets(&self) -> Vec<AssetRec> {
        self.assets.clone()
    }

    /// Current chain height (`getblockcount`) — the same `synced_height` the bridge gates on.
    pub fn synced_height(&self) -> u64 {
        self.rpc.get_block_count().unwrap_or(0)
    }

    pub fn network(&self) -> bitcoin::Network {
        self.cfg.network
    }

    /// Stateless consignment validation: the exact shared path the full engine uses, minus the
    /// wallet/ledger. `expected_seal_script`, when the caller knows the expected beneficiary
    /// script (a receive's invoice script or a withdrawal's recipient script), pins the recipient
    /// output to that script.
    pub fn validate_consignment(
        &self,
        bytes: &[u8],
        expected_amount: Option<i64>,
        expected_seal_script: Option<&ScriptBuf>,
    ) -> Result<ConsignmentInspection> {
        let consignment = consignment_from_bytes_with_resolver(bytes, Some(&self.resolver))?;
        let resolver = OffchainResolver::for_consignment(&consignment, &self.resolver);
        let mut inspection = inspect_consignment(
            self,
            &self.stock,
            &consignment,
            expected_amount,
            expected_seal_script,
        );
        let validated = validate_consignment_with(
            &self.stock,
            self.chain_net,
            consignment,
            &resolver,
            self.claim_resolver.as_deref(),
        );
        match validated {
            Ok(_) => inspection.valid = true,
            Err(e) => {
                inspection.valid = false;
                inspection.error = Some(format!("{e}"));
                inspection.opened_seals.clear();
            }
        }
        Ok(inspection)
    }

    /// Describe every declared contract from its genesis consignment, without importing it into
    /// the stock (validator mode never mutates RGB state).
    fn load_declared_assets(&mut self) -> Result<()> {
        let mut assets = Vec::with_capacity(self.cfg.contracts.len());
        for decl in &self.cfg.contracts {
            let bytes = decl
                .genesis_bytes()
                .map_err(|e| anyhow!("contract {}: {e}", decl.symbol))?;
            let consignment = contract_from_bytes_with_resolver(&bytes, Some(&self.resolver))
                .map_err(|e| anyhow!("contract {}: genesis consignment: {e}", decl.symbol))?;
            let contract_id = consignment.contract_id().to_string();
            if contract_id != decl.asset_id {
                return Err(anyhow!(
                    "contract {}: declared assetId {} is not the contract in the genesis \
                     consignment ({contract_id}) — refusing to start",
                    decl.symbol,
                    decl.asset_id
                ));
            }
            let valid = validate_consignment_with(
                &self.stock,
                self.chain_net,
                consignment,
                &self.resolver,
                self.claim_resolver.as_deref(),
            )
            .map_err(|e| {
                anyhow!(
                    "contract {}: genesis consignment invalid ({e}) — refusing to start; the \
                     schema it names must be one this build installs",
                    decl.symbol
                )
            })?;
            let data = self
                .stock
                .consignment_data(&valid)
                .map_err(|e| anyhow!("contract {}: read contract data: {e:?}", decl.symbol))?;
            let described = describe_contract(&data);
            assets.push(AssetRec {
                asset_id: contract_id,
                symbol: decl.symbol.clone(),
                schema: described.schema,
                schema_id: described.schema_id,
                precision: described.precision,
                issued_supply: described.issued_supply,
                genesis_consignment_hex: hex_encode(&bytes),
            });
        }
        self.assets = assets;
        Ok(())
    }
}

impl SealScriptView for ValidatorEngine {
    fn is_registered_rgb_seal(&self, _script: &ScriptBuf) -> bool {
        // No wallet, no watch set. The signing node binds the reported script to its own
        // derivation (see the trait docs).
        false
    }

    fn tss_script(&self) -> &ScriptBuf {
        &self.tss_script
    }

    fn accepts_unknown_recipient_scripts(&self) -> bool {
        true
    }

    fn witness_tx(&self, wtxid: &Txid) -> Option<Transaction> {
        self.rpc.get_transaction(wtxid).ok().flatten()
    }
}

/// The legacy shared TSS script (`wpkh(<group pubkey>)`), derived without a wallet.
fn derive_tss_script(cfg: &Config) -> Result<ScriptBuf> {
    let hex = cfg
        .tss_pubkey_hex
        .strip_prefix("0x")
        .unwrap_or(&cfg.tss_pubkey_hex);
    let pubkey = CompressedPublicKey::from_str(hex)
        .map_err(|e| anyhow!("invalid TSS pubkey {}: {e}", cfg.tss_pubkey_hex))?;
    Ok(bitcoin::Address::p2wpkh(&pubkey, cfg.network).script_pubkey())
}
