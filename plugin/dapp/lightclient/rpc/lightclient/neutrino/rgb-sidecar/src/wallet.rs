//! Watch-only Bitcoin wallet backed by the btcd JSON-RPC node.
//!
//! The main pool is the descriptor `wpkh(<TSS compressed pubkey>)` — zero BIP32 derivation, every
//! index resolves to the same P2WPKH script. On top of it the wallet keeps a registry of the
//! *per-user P2WSH deposit scripts* the bridge has handed out (C2): those UTXOs are spendable by
//! the same TSS group key (the script's `<pubkey>` is the group key) but they hang off their own
//! script, so each one needs its own `witnessScript` (the BIP143 scriptCode) to be signed.
//! The wallet holds NO private keys; it discovers UTXOs by querying btcd's
//! `searchrawtransactions` (address index) + `gettxout`. Those queries are the authoritative
//! liveness view: a per-script `O(outputs)` `gettxout` round is batched into one JSON-RPC request
//! per chunk, and `getblockcount` is read once per sweep instead of once per script (O4-lite).

use std::collections::{BTreeMap, HashMap};
use std::path::{Path, PathBuf};
use std::str::FromStr;
use std::sync::Arc;

use anyhow::{anyhow, Result};
use bitcoin::hashes::{sha256, Hash};
use bitcoin::opcodes::all::{OP_CHECKSIG, OP_DROP};
use bitcoin::script::{Builder, PushBytesBuf};
use bitcoin::{Address, CompressedPublicKey, Network, OutPoint, ScriptBuf};
use serde::{Deserialize, Serialize};

use crate::rpc::BtcdRpc;

/// 用户脚本类别：BTC 充值的 P2WSH 脚本（扫集对象）。
pub const DEPOSIT_SCRIPT_KIND_BTC: u32 = 0;
/// 用户脚本类别：每用户 RGB seal 的 P2WSH 脚本（承载 RGB 状态，**不得**参与扫集）。
pub const DEPOSIT_SCRIPT_KIND_RGB_SEAL: u32 = 1;
/// 伪类别：共享 seal 脚本（不在 `user_scripts` 注册表里）。只用于 [`BtcWallet`] 内部按类别
/// 过滤 scriptCode 查询，不会出现在注册/下发协议中。
const DEPOSIT_SCRIPT_KIND_SHARED_SEAL: u32 = 2;

/// RGB seal 脚本里 push 的域前缀，与 Go 侧 `rgbSealDomainPrefix` 逐字节一致。
const RGB_SEAL_DOMAIN_PREFIX: &str = "rgb-seal:";

/// Label of the **shared seal script**: the single bridge-owned P2WSH that consolidated seals are
/// paid to. It uses the same frozen template as the per-user RGB seal scripts
/// (`<push label> OP_DROP <push tssPub> OP_CHECKSIG`) with a fixed label instead of a user ID, so
/// it is a distinct program from every user's BTC deposit / RGB seal script. Must match Go's
/// `rgbx/types.RgbSharedSealLabel` byte for byte.
pub const SHARED_SEAL_LABEL: &str = "rgb-seal-pool";

/// 派生 `witnessScript = <push userID> OP_DROP <push tssPub> OP_CHECKSIG`（规格 §1.2 冻结形态）。
///
/// 与 Go 侧 `rgbx/types/p2wsh_deposit.go` 的那份实现必须**逐字节相同**（同一组冻结向量
/// `types/testdata/p2wsh_deposit_vectors.json` 是两边共同的判据）。push 必须是最小 push：
/// `Builder::push_slice` 对 ≤75 字节走 `OP_PUSHBYTES_n` —— 手工拼长度前缀一旦拼错，地址会静默
/// 指向一个没人能签的脚本。
///
/// userID 只影响 program（脚本自推后立刻 `OP_DROP`），花费时的 witness 栈只需
/// `[sig||sighashType, witnessScript]`，不需要花费方提供 userID。
pub fn deposit_witness_script(
    user_id: &str,
    tss_pubkey: &CompressedPublicKey,
) -> Result<ScriptBuf> {
    push_label_witness_script(user_id, tss_pubkey)
}

/// 派生每用户 **RGB seal** 的 witnessScript：
/// `push("rgb-seal:" || userID) OP_DROP push(tssPub) OP_CHECKSIG`。
///
/// 与 Go 侧 `DeriveRgbSealWitnessScript` 逐字节一致。域前缀让同一 `(userID, tssPub)` 的
/// RGB seal 脚本与 BTC 充值脚本必然不同，避免两类脚本/地址互相认领。
pub fn rgb_seal_witness_script(
    user_id: &str,
    tss_pubkey: &CompressedPublicKey,
) -> Result<ScriptBuf> {
    if user_id.is_empty() {
        return Err(anyhow!("rgb seal witness script: empty user id"));
    }
    if user_id.len() > 75 {
        return Err(anyhow!(
            "rgb seal witness script: user id is {} bytes (max 75)",
            user_id.len()
        ));
    }
    let label = format!("{RGB_SEAL_DOMAIN_PREFIX}{user_id}");
    push_label_witness_script(&label, tss_pubkey).map_err(|e| {
        anyhow!(
            "rgb seal witness script: user id is {} bytes, too long once the \"{RGB_SEAL_DOMAIN_PREFIX}\" \
             domain prefix is included: {e}",
            user_id.len()
        )
    })
}

/// 派生**共享 seal 脚本**的 witnessScript（合并后的 seal 只落在它上面）。
///
/// 模板与每用户 RGB seal 脚本完全相同（`<push label> OP_DROP <push tssPub> OP_CHECKSIG`），
/// 但 label 是固定的 [`SHARED_SEAL_LABEL`]，而不是 `"rgb-seal:" + userID`。因此：
///   - 它不是任何用户登记的 BTC 充值脚本（扫集不会碰它）；
///   - 它也不是任何用户登记的 RGB seal 脚本（用户脚本的花费路径不会选中它）；
///   - 它仍由同一个 TSS 群钥控制，桥可以用 CGGMP 组签名花掉它继续合并。
///
/// 与 Go 侧 `rgbx/types.DeriveSharedSealWitnessScript` 逐字节一致。
pub fn shared_seal_witness_script(tss_pubkey: &CompressedPublicKey) -> Result<ScriptBuf> {
    push_label_witness_script(SHARED_SEAL_LABEL, tss_pubkey)
}

/// 构造 `push(label) OP_DROP push(tssPub) OP_CHECKSIG`。`label` 必须落在最小 push 的
/// 单字节长度前缀范围内（≤75 字节），否则两边派生会分叉。
fn push_label_witness_script(label: &str, tss_pubkey: &CompressedPublicKey) -> Result<ScriptBuf> {
    if label.is_empty() {
        return Err(anyhow!("deposit witness script: empty label"));
    }
    // 与 Go 侧同界：>75 字节的 push 不再是单字节长度前缀的最小 push，两边对"超长 userID"
    // 必须同样拒绝（否则一方产出的脚本另一方重建不出来）。
    if label.len() > 75 {
        return Err(anyhow!(
            "deposit witness script: label is {} bytes (max 75)",
            label.len()
        ));
    }
    // push_slice 只接受 ≤75 字节的 PushBytes（正是上面那条界）；它负责最小 push 编码，
    // 手写长度前缀是被规格明令禁止的（错一个字节 = 地址静默指向无人能签的脚本）。
    let label_push = PushBytesBuf::try_from(label.as_bytes().to_vec())
        .map_err(|e| anyhow!("deposit witness script: label push: {e}"))?;
    Ok(Builder::new()
        .push_slice(label_push)
        .push_opcode(OP_DROP)
        .push_slice(tss_pubkey.to_bytes())
        .push_opcode(OP_CHECKSIG)
        .into_script())
}

/// Test-only: derive the E2E "user" P2WPKH address from a fixed test secret ([0x22;32]).
/// Used by the test-sim driver to build user-side RGB invoices; the sidecar still holds NO keys.
pub fn user_test_address(network: Network) -> Result<Address> {
    use bitcoin::secp256k1::Secp256k1;
    let secp = Secp256k1::new();
    let sk = bitcoin::secp256k1::SecretKey::from_slice(&[0x22u8; 32])?;
    let pk = bitcoin::secp256k1::PublicKey::from_secret_key(&secp, &sk);
    let compressed = CompressedPublicKey(pk);
    Ok(Address::p2wpkh(&compressed, network))
}

/// A confirmed/unconfirmed UTXO of a watched script.
#[derive(Clone, Debug)]
pub struct WalletUtxo {
    pub outpoint: OutPoint,
    pub value: u64,
    pub script_pubkey: ScriptBuf,
    pub height: Option<u32>,
}

/// A user's per-user P2WSH deposit script, as handed out by the bridge (`rgbx/types/p2wsh_deposit.go`).
///
/// Native P2WSH keeps the witnessScript **off-chain**: the chain only ever shows the 34-byte
/// `OP_0 <sha256(witnessScript)>` program, and the script itself only shows up in the witness of
/// the tx that *spends* it. So the original script has to be re-derived from `(userID, tssPub)`
/// and kept here — without it the UTXO cannot be spent (there is no scriptCode to sign against).
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct UserDepositScript {
    /// The chain33 address string that is the derivation's `userID` (the `OP_DROP` label in the script).
    pub user_id: String,
    /// [`DEPOSIT_SCRIPT_KIND_BTC`] or [`DEPOSIT_SCRIPT_KIND_RGB_SEAL`].
    pub kind: u32,
    /// `<push label> OP_DROP <push tssPub> OP_CHECKSIG`, byte for byte as the Go side derives it.
    /// `label` is the raw userID for BTC or `rgb-seal:<userID>` for the RGB seal.
    pub witness_script: ScriptBuf,
}

/// Legacy on-disk form of the registry: one JSON file holding every user script. Read at startup
/// and migrated to one file per user; no longer written (O5).
#[derive(Serialize, Deserialize, Default)]
struct UserScriptsFile {
    scripts: Vec<UserScriptRec>,
}

#[derive(Serialize, Deserialize)]
struct UserScriptRec {
    user_id: String,
    /// 0 = BTC deposit script, 1 = RGB seal script. Missing on records written before the
    /// distinction existed; those are BTC deposit scripts.
    #[serde(default)]
    kind: u32,
    pk_script: String,
    witness_script: String,
}

/// Per-(kind, userID, pkScript) registry file name. The pkScript is part of the hash so a user's
/// BTC and RGB seal scripts and the scripts of different key generations never overwrite each
/// other. `sha256` keeps the name fixed-size and independent of the user ID's length.
fn user_script_file_name_for(user_id: &str, kind: u32, pk_script_hex: &str) -> String {
    let normalized_pk = pk_script_hex.to_ascii_lowercase();
    let digest = sha256::Hash::hash(format!("{kind}:{user_id}:{normalized_pk}").as_bytes());
    format!("{}.json", hex_of(&digest.to_byte_array()))
}

/// Derived per-generation key material (public only): P2WPKH pool script plus the shared seal
/// script of that generation. Historical generations are kept so old deposits/seals can still
/// be recognised and swept after a rotation.
#[derive(Clone, Debug)]
struct GenerationKey {
    pubkey: CompressedPublicKey,
    address: Address,
    script: ScriptBuf,
    shared_seal_witness_script: ScriptBuf,
    shared_seal_script: ScriptBuf,
}

pub struct BtcWallet {
    rpc: Arc<BtcdRpc>,
    address: Address,
    script: ScriptBuf,
    /// All known generations keyed by generation number, including the current one.
    generation_keys: BTreeMap<u64, GenerationKey>,
    current_generation: u64,
    /// 该 symbol 的 TSS 群公钥（33 字节压缩）。用户充值脚本必须由它派生 —— 见
    /// [`deposit_witness_script`]，登记时用它把桥下发的条目重新推导一遍再比对。
    tss_pubkey: CompressedPublicKey,
    /// programme(pkScript) → 该用户充值脚本的原文与 userID（主池之外的 watch 集）。
    user_scripts: HashMap<ScriptBuf, UserDepositScript>,
    /// 共享 seal 脚本（合并后的 seal 收款脚本）及其 witnessScript。它不在 `user_scripts` 里：
    /// 既不是 BTC 充值脚本（不可扫），也不属于任何用户（不能被用户脚本的无花费路径选中）；
    /// 但它的 UTXO 必须被发现（`list_unspent_all`）以便侧车构造下一次合并。
    shared_seal_witness_script: ScriptBuf,
    shared_seal_script: ScriptBuf,
    /// Legacy registry file path (`data_dir/user_scripts.json`); `None` = purely in-memory.
    /// The registry must be persisted: losing the watch set on restart makes the `witnessScript`
    /// of already-handed-out addresses unrecoverable (it can only be re-derived from
    /// `(userID, tssPub)`, and the user ID is only in the bridge's registry).
    ///
    /// Entries are written as one small file per user under the sibling directory
    /// (`data_dir/user_scripts/`), so a registration is O(1) instead of rewriting the whole set.
    /// The legacy single file is still read at startup and migrated into that directory.
    user_scripts_path: Option<PathBuf>,
}

impl BtcWallet {
    pub fn new(rpc: Arc<BtcdRpc>, tss_pubkey_hex: &str, network: Network) -> Result<Self> {
        Self::new_multi(rpc, &[(0u64, tss_pubkey_hex)], 0, network)
    }

    /// Build a wallet that knows the current and historical threshold-key generations. `None`
    /// for generations is never allowed; callers derive the list from `Config`.
    pub fn new_multi(
        rpc: Arc<BtcdRpc>,
        generations: &[(u64, &str)],
        current_generation: u64,
        network: Network,
    ) -> Result<Self> {
        if generations.is_empty() {
            return Err(anyhow!("no TSS generations configured for wallet"));
        }
        let mut keys = BTreeMap::new();
        for (generation, raw_hex) in generations {
            // chain33 getCrossChainInfo returns pubkey with a "0x" prefix; strip it before hex parsing.
            let hex = raw_hex.strip_prefix("0x").unwrap_or(raw_hex);
            let pubkey = CompressedPublicKey::from_str(hex)
                .map_err(|e| anyhow!("invalid TSS pubkey {raw_hex}: {e}"))?;
            let address = Address::p2wpkh(&pubkey, network);
            let script = address.script_pubkey();
            let shared_seal_witness_script = shared_seal_witness_script(&pubkey)?;
            let shared_seal_script =
                ScriptBuf::new_p2wsh(&shared_seal_witness_script.wscript_hash());
            keys.insert(
                *generation,
                GenerationKey {
                    pubkey,
                    address,
                    script,
                    shared_seal_witness_script,
                    shared_seal_script,
                },
            );
        }
        let current = keys
            .get(&current_generation)
            .cloned()
            .ok_or_else(|| anyhow!(
                "current TSS generation {current_generation} is not among the configured generations"
            ))?;
        Ok(Self {
            rpc,
            address: current.address.clone(),
            script: current.script.clone(),
            tss_pubkey: current.pubkey,
            shared_seal_witness_script: current.shared_seal_witness_script.clone(),
            shared_seal_script: current.shared_seal_script.clone(),
            generation_keys: keys,
            current_generation,
            user_scripts: HashMap::new(),
            user_scripts_path: None,
        })
    }

    /// Current generation number of the main pool.
    pub fn current_generation(&self) -> u64 {
        self.current_generation
    }

    /// P2WPKH pool address of one generation.
    pub fn address_for_generation(&self, generation: u64) -> Option<&Address> {
        self.generation_keys.get(&generation).map(|k| &k.address)
    }

    /// P2WPKH pool script of one generation.
    pub fn script_for_generation(&self, generation: u64) -> Option<&ScriptBuf> {
        self.generation_keys.get(&generation).map(|k| &k.script)
    }

    /// 该 symbol 的 TSS 群公钥（33 字节压缩）。
    pub fn tss_pubkey(&self) -> &CompressedPublicKey {
        &self.tss_pubkey
    }

    /// 按 `(userID, 本侧车的 tssPub)` 重新派生某个 userID 的 BTC 充值脚本原文。
    pub fn derive_user_witness_script(&self, user_id: &str) -> Result<ScriptBuf> {
        deposit_witness_script(user_id, &self.tss_pubkey)
    }

    /// 按类别派生该 userID 的脚本原文（BTC 充值 / RGB seal）。
    pub fn derive_user_witness_script_kind(&self, user_id: &str, kind: u32) -> Result<ScriptBuf> {
        match kind {
            DEPOSIT_SCRIPT_KIND_BTC => deposit_witness_script(user_id, &self.tss_pubkey),
            DEPOSIT_SCRIPT_KIND_RGB_SEAL => rgb_seal_witness_script(user_id, &self.tss_pubkey),
            other => Err(anyhow!(
                "unknown deposit script kind {other} (expected 0 or 1)"
            )),
        }
    }

    /// 指定用户充值脚本注册表的落盘路径（`data_dir/user_scripts.json`）。
    pub fn with_user_scripts_path(mut self, path: PathBuf) -> Self {
        self.user_scripts_path = Some(path);
        self
    }

    pub fn address(&self) -> &Address {
        &self.address
    }

    pub fn script(&self) -> &ScriptBuf {
        &self.script
    }

    /// 共享 seal 脚本（合并后的 seal 收款脚本，34 字节 P2WSH program）。
    pub fn shared_seal_script(&self) -> &ScriptBuf {
        &self.shared_seal_script
    }

    /// 共享 seal 脚本的 witnessScript（BIP143 scriptCode）。
    pub fn shared_seal_witness_script(&self) -> &ScriptBuf {
        &self.shared_seal_witness_script
    }

    /// 该脚本是否为任一已配置代次的共享 seal 脚本。
    pub fn is_shared_seal_script(&self, script: &ScriptBuf) -> bool {
        self.generation_keys
            .values()
            .any(|k| &k.shared_seal_script == script)
    }

    /// btcd is queried live on `list_unspent`, so there is nothing to sync. Kept for API parity.
    pub fn sync(&mut self) -> Result<()> {
        Ok(())
    }

    // ------------------------------------------------------------------
    // 用户 P2WSH 充值脚本注册表
    // ------------------------------------------------------------------

    /// 登记一个用户的 P2WSH 充值脚本（幂等）。`pk_script` 必须**正好**是 `witness_script` 的
    /// P2WSH program —— 这条绑定校验是必须的：witnessScript 是 BIP143 的 scriptCode，一份
    /// 与 prevout 对不上的 witnessScript 会让签名者对着一个不属于这笔 UTXO 的脚本出签名
    /// （Go 侧 `resolvePsbtInputScriptCode` 有同一条校验，两边都不能少）。
    pub fn register_user_script(
        &mut self,
        pk_script: ScriptBuf,
        user_id: String,
        witness_script: ScriptBuf,
    ) -> Result<()> {
        self.register_user_script_kind(pk_script, user_id, DEPOSIT_SCRIPT_KIND_BTC, witness_script)
    }

    /// Kind-aware form of [`Self::register_user_script`] (BTC deposit or RGB seal).
    pub fn register_user_script_kind(
        &mut self,
        pk_script: ScriptBuf,
        user_id: String,
        kind: u32,
        witness_script: ScriptBuf,
    ) -> Result<()> {
        if user_id.is_empty() {
            return Err(anyhow!("user deposit script: empty user id"));
        }
        if kind != DEPOSIT_SCRIPT_KIND_BTC && kind != DEPOSIT_SCRIPT_KIND_RGB_SEAL {
            return Err(anyhow!("user deposit script: unknown kind {kind}"));
        }
        if pk_script != ScriptBuf::new_p2wsh(&witness_script.wscript_hash()) {
            return Err(anyhow!(
                "user deposit script for {user_id}: pkScript {} is not the p2wsh program of the given witnessScript",
                hex_of(pk_script.as_bytes())
            ));
        }
        let entry = UserDepositScript {
            user_id,
            kind,
            witness_script,
        };
        if self.user_scripts.get(&pk_script) == Some(&entry) {
            return Ok(()); // 幂等：同一条目不重复落盘
        }
        // Persist first, then update the in-memory set: a failed write leaves both unchanged.
        // Only this user's file is written, so the existing set is never rewritten (O5).
        self.save_user_script(&pk_script, &entry)?;
        self.user_scripts.insert(pk_script, entry);
        Ok(())
    }

    /// 登记桥下发的用户充值脚本条目：**不采信**下发的 witnessScript（根本没有这个字段），
    /// 而是按 `(user_id, 本侧车的 tssPub)` 自己重新派生，并要求它的 program 与桥给的
    /// `pk_script` 逐字节一致。
    ///
    /// 为什么必须核对而不是照收：桥与侧车各自持有一份群公钥（桥取运行时 `tssPublicKey`，侧车取
    /// 配置），两者不一致时桥发的是**另一个群**的地址 —— 侧车把它当"自己的充值脚本"收下，就会
    /// 对着一笔自己无权花费的 UTXO 出签名（签出来的必然无效），而故障要到提现时才暴露。这里
    /// 直接对不上就报错，把不一致顶到登记那一刻。
    ///
    /// 返回 `true` = 本次新增，`false` = 已在集合里（幂等）。
    pub fn register_deposit_script(
        &mut self,
        user_id: &str,
        pk_script: &ScriptBuf,
    ) -> Result<bool> {
        self.register_deposit_script_kind(user_id, DEPOSIT_SCRIPT_KIND_BTC, pk_script, None)
    }

    /// 登记桥下发的一条脚本（BTC 充值或 RGB seal）。`kind` 选择派生模板；`witness_script`
    /// 是桥随条目下发的原文，可选，但**只要非空就必须与侧车自己的派生逐字节一致**。
    ///
    /// 返回 `true` = 本次新增，`false` = 已在集合里（幂等）。
    pub fn register_deposit_script_kind(
        &mut self,
        user_id: &str,
        kind: u32,
        pk_script: &ScriptBuf,
        witness_script: Option<&[u8]>,
    ) -> Result<bool> {
        // Try every configured generation (current and historical): old-generation user scripts
        // stay valid inside the transition window and must remain sweepable/signable.
        let mut derived = None;
        for key in self.generation_keys.values() {
            let ws = match kind {
                DEPOSIT_SCRIPT_KIND_BTC => deposit_witness_script(user_id, &key.pubkey),
                DEPOSIT_SCRIPT_KIND_RGB_SEAL => rgb_seal_witness_script(user_id, &key.pubkey),
                other => {
                    return Err(anyhow!(
                        "unknown deposit script kind {other} (expected 0 or 1)"
                    ))
                }
            }?;
            if ScriptBuf::new_p2wsh(&ws.wscript_hash()) == *pk_script {
                derived = Some(ws);
                break;
            }
        }
        let derived = derived.ok_or_else(|| {
            let known: Vec<String> = self
                .generation_keys
                .values()
                .map(|k| hex_of(&k.pubkey.to_bytes()))
                .collect();
            anyhow!(
                "deposit script (kind {kind}) for {user_id}: bridge pkScript {} does not match the \
                 p2wsh program derived from (userID, any configured tss pubkey {:?}); the two \
                 derivations disagree (unknown group key, or the frozen template drifted on one side)",
                hex_of(pk_script.as_bytes()),
                known
            )
        })?;
        if let Some(provided) = witness_script.filter(|ws| !ws.is_empty()) {
            let provided = ScriptBuf::from_bytes(provided.to_vec());
            if provided != derived {
                return Err(anyhow!(
                    "deposit script (kind {kind}) for {user_id}: bridge witnessScript {} does not match \
                     the one this sidecar derives",
                    hex_of(provided.as_bytes())
                ));
            }
        }
        if let Some(existing) = self.user_scripts.get(pk_script) {
            if existing.user_id != user_id || existing.kind != kind {
                return Err(anyhow!(
                    "deposit script {} is already registered as user {} kind {}, refusing to \
                     re-register it as user {user_id} kind {kind}",
                    hex_of(pk_script.as_bytes()),
                    existing.user_id,
                    existing.kind
                ));
            }
            return Ok(false);
        }
        self.register_user_script_kind(pk_script.clone(), user_id.to_string(), kind, derived)?;
        Ok(true)
    }

    /// 该脚本是否为已登记的 **RGB seal** 脚本（收款输出识别用）。
    pub fn is_rgb_seal_script(&self, script: &ScriptBuf) -> bool {
        self.user_scripts
            .get(script)
            .map(|e| e.kind == DEPOSIT_SCRIPT_KIND_RGB_SEAL)
            .unwrap_or(false)
    }

    /// 该脚本是否为已登记的 **BTC 充值**脚本（扫集/充值归因用）。
    pub fn is_btc_deposit_script(&self, script: &ScriptBuf) -> bool {
        self.user_scripts
            .get(script)
            .map(|e| e.kind == DEPOSIT_SCRIPT_KIND_BTC)
            .unwrap_or(false)
    }

    /// 该脚本的 witnessScript（= BIP143 scriptCode）。非注册的用户脚本返回 `None`
    /// —— 调用方据此 fail-closed，绝不拿 prevout 的 output program 去顶替。
    pub fn witness_script_for(&self, script: &ScriptBuf) -> Option<ScriptBuf> {
        self.deposit_witness_script_for(script, |_| true)
    }

    /// 只有 **BTC 充值脚本**（kind=0）的 witnessScript。扫集用它判定输入归属：共享 seal 脚本
    /// 虽然也能解析出 scriptCode，但它承载 RGB 状态，绝不能当普通充值 UTXO 扫走。
    pub fn btc_deposit_witness_script_for(&self, script: &ScriptBuf) -> Option<ScriptBuf> {
        self.deposit_witness_script_for(script, |kind| kind == DEPOSIT_SCRIPT_KIND_BTC)
    }

    fn deposit_witness_script_for(
        &self,
        script: &ScriptBuf,
        accept: impl Fn(u32) -> bool,
    ) -> Option<ScriptBuf> {
        if let Some(k) = self
            .generation_keys
            .values()
            .find(|k| &k.shared_seal_script == script)
        {
            return accept(DEPOSIT_SCRIPT_KIND_SHARED_SEAL)
                .then(|| k.shared_seal_witness_script.clone());
        }
        self.user_scripts
            .get(script)
            .filter(|e| accept(e.kind))
            .map(|e| e.witness_script.clone())
    }

    /// 该脚本对应的 userID（充值归因/对账用）。非注册的用户脚本返回 `None`。
    pub fn user_id_for(&self, script: &ScriptBuf) -> Option<String> {
        self.user_scripts.get(script).map(|e| e.user_id.clone())
    }

    /// 该脚本是否在 watch 集里（主池脚本、已登记的用户充值脚本，或共享 seal 脚本）。
    pub fn is_watched(&self, script: &ScriptBuf) -> bool {
        self.generation_keys
            .values()
            .any(|k| &k.script == script || &k.shared_seal_script == script)
            || self.user_scripts.contains_key(script)
    }

    /// 已登记的用户充值脚本（program → 条目）。C4 的扫集/对账与未来的注册 RPC 用。
    pub fn user_scripts(&self) -> Vec<(ScriptBuf, UserDepositScript)> {
        let mut out: Vec<_> = self
            .user_scripts
            .iter()
            .map(|(k, v)| (k.clone(), v.clone()))
            .collect();
        out.sort_by(|a, b| a.1.user_id.cmp(&b.1.user_id));
        out
    }

    /// Load the registry from disk.
    ///
    /// Entries live in one JSON file per user under `user_scripts/`. A legacy single
    /// `user_scripts.json` (written by older sidecars) is read too, then migrated into that
    /// directory and retired to `user_scripts.json.migrated`. This is idempotent: a crash
    /// between the per-user writes and the rename leaves the legacy file in place and the next
    /// start simply writes the same files again.
    ///
    /// A malformed record or a pkScript/witnessScript pair that does not bind aborts startup
    /// (nothing is loaded). A missing watch entry means that deposit can never be spent, so
    /// silently dropping it would only defer the failure to withdrawal time.
    pub fn load_user_scripts(&mut self) -> Result<()> {
        let Some(legacy_path) = self.user_scripts_path.clone() else {
            return Ok(());
        };
        let dir = user_scripts_dir_for(&legacy_path);

        let mut recs: Vec<UserScriptRec> = Vec::new();
        if dir.exists() {
            for entry in std::fs::read_dir(&dir)
                .map_err(|e| anyhow!("read user scripts dir {}: {e}", dir.display()))?
            {
                let entry =
                    entry.map_err(|e| anyhow!("read user scripts dir {}: {e}", dir.display()))?;
                let path = entry.path();
                // Only `*.json`: `write_atomic` stages as `<name>.tmp`, which is not a record.
                if path.extension().and_then(|e| e.to_str()) != Some("json") {
                    continue;
                }
                let raw = std::fs::read_to_string(&path)
                    .map_err(|e| anyhow!("read user scripts {}: {e}", path.display()))?;
                let rec: UserScriptRec = serde_json::from_str(&raw)
                    .map_err(|e| anyhow!("user scripts {}: {e}", path.display()))?;
                recs.push(rec);
            }
        }
        let legacy_exists = legacy_path.exists();
        let legacy_recs = if legacy_exists {
            let raw = std::fs::read_to_string(&legacy_path)?;
            let file: UserScriptsFile = serde_json::from_str(&raw)
                .map_err(|e| anyhow!("user scripts {}: {e}", legacy_path.display()))?;
            file.scripts
        } else {
            Vec::new()
        };

        // Validate all records before touching disk or memory (fail-closed).
        let mut loaded: HashMap<ScriptBuf, UserDepositScript> = HashMap::new();
        for rec in recs.iter().chain(legacy_recs.iter()) {
            let pk_script = ScriptBuf::from_bytes(decode_hex(&rec.pk_script)?);
            let witness_script = ScriptBuf::from_bytes(decode_hex(&rec.witness_script)?);
            if pk_script != ScriptBuf::new_p2wsh(&witness_script.wscript_hash()) {
                return Err(anyhow!(
                    "user scripts {}: entry for {} does not bind (pkScript != p2wsh(witnessScript))",
                    dir.display(),
                    rec.user_id
                ));
            }
            if rec.kind != DEPOSIT_SCRIPT_KIND_BTC && rec.kind != DEPOSIT_SCRIPT_KIND_RGB_SEAL {
                return Err(anyhow!(
                    "user scripts {}: entry for {} has unknown kind {}",
                    dir.display(),
                    rec.user_id,
                    rec.kind
                ));
            }
            let deposit = UserDepositScript {
                user_id: rec.user_id.clone(),
                kind: rec.kind,
                witness_script,
            };
            if loaded
                .get(&pk_script)
                .is_some_and(|existing| existing != &deposit)
                || self
                    .user_scripts
                    .get(&pk_script)
                    .is_some_and(|existing| existing != &deposit)
            {
                return Err(anyhow!(
                    "user scripts {}: conflicting records for pkScript {}",
                    dir.display(),
                    rec.pk_script
                ));
            }
            loaded.insert(pk_script, deposit);
        }

        // Migrate the legacy file: write one file per entry, then retire it. A failed write keeps
        // the legacy file, and the next start retries the (idempotent) migration. A script that
        // already has a per-script file keeps it: that file is the newer source (the legacy file
        // may be a leftover from a migration that crashed before the rename).
        if legacy_exists {
            let per_script: std::collections::HashSet<(u32, String, String)> = recs
                .iter()
                .map(|r| (r.kind, r.user_id.clone(), r.pk_script.to_ascii_lowercase()))
                .collect();
            for rec in &legacy_recs {
                if per_script.contains(&(
                    rec.kind,
                    rec.user_id.clone(),
                    rec.pk_script.to_ascii_lowercase(),
                )) {
                    continue;
                }
                self.write_user_script_rec(rec)?;
            }
            let retired = legacy_path.with_file_name(format!(
                "{}.migrated",
                legacy_path
                    .file_name()
                    .map(|n| n.to_string_lossy().into_owned())
                    .unwrap_or_else(|| "user_scripts".to_string())
            ));
            std::fs::rename(&legacy_path, &retired).map_err(|e| {
                anyhow!("retire legacy user scripts {}: {e}", legacy_path.display())
            })?;
        }

        self.user_scripts.extend(loaded);
        Ok(())
    }

    /// Persist one entry as `user_scripts/<sha256(kind:userID:pkScript)>.json`, next to the legacy
    /// file path.
    fn save_user_script(&self, pk_script: &ScriptBuf, entry: &UserDepositScript) -> Result<()> {
        self.write_user_script_rec(&UserScriptRec {
            user_id: entry.user_id.clone(),
            kind: entry.kind,
            pk_script: hex_of(pk_script.as_bytes()),
            witness_script: hex_of(entry.witness_script.as_bytes()),
        })
    }

    fn write_user_script_rec(&self, rec: &UserScriptRec) -> Result<()> {
        let Some(path) = self.user_scripts_path.as_ref() else {
            return Ok(());
        };
        let file = user_scripts_dir_for(path).join(user_script_file_name_for(
            &rec.user_id,
            rec.kind,
            &rec.pk_script,
        ));
        // Atomic like the rest of the sidecar's state (tmp → fsync → rename): losing this registry
        // to a torn write means losing the `witnessScript` of every address already handed out,
        // i.e. BTC that can never be spent again.
        crate::ledger::write_atomic(&file, &serde_json::to_vec_pretty(rec)?)
            .map_err(|e| anyhow!("write user scripts {}: {e:#}", file.display()))
    }

    // ------------------------------------------------------------------
    // UTXO 发现
    // ------------------------------------------------------------------

    /// 主池（TSS P2WPKH）的 UTXO 集。**语义不变**：seal 生命周期推导（`RgbEngine::sync`）、
    /// 创世 seal 选择、`list_unspent_btc` 都只关心主池，用户 P2WSH 的余额不是 seal。
    pub fn list_unspent(&self) -> Vec<WalletUtxo> {
        self.list_unspent_many(std::slice::from_ref(&self.script))
    }

    /// 全部 watch 脚本的 UTXO 集（主池 ∪ 已登记的用户充值脚本）。
    ///
    /// 构造交易时用它来解析**每个输入自己的脚本与面额**：用户 P2WSH 的充值 UTXO 可能被当作
    /// RGB seal 花掉（C4 的扫集），那时输入脚本不再是主池脚本，PSBT 必须带上它自己的
    /// witnessScript。O4-lite 之后，这一轮的 RPC 次数与注册脚本数近似无关（分块批量）。
    ///
    /// Includes **both** kinds: RGB seal UTXOs are P2WSH inputs the TSS must sign, so PSBT input
    /// resolution (`witness_script_for`) has to know their witnessScript too.
    pub fn list_unspent_all(&self) -> Vec<WalletUtxo> {
        self.list_unspent_all_checked().0
    }

    /// [`Self::list_unspent_all`] plus whether **every** script's discovery query succeeded.
    ///
    /// The second value is what lets `RgbEngine::sync` tell "this seal is really gone" from
    /// "the node could not answer for this script right now": a `searchrawtransactions` failure is
    /// swallowed into an empty set, and demoting a seal to `Consumed` on that basis would be
    /// irreversible.
    pub fn list_unspent_all_checked(&self) -> (Vec<WalletUtxo>, bool) {
        let mut scripts =
            Vec::with_capacity(self.user_scripts.len() + 2 * self.generation_keys.len());
        for key in self.generation_keys.values() {
            scripts.push(key.script.clone());
            scripts.push(key.shared_seal_script.clone());
        }
        scripts.extend(self.user_scripts.keys().cloned());
        self.list_unspent_many_checked(&scripts)
    }

    /// **只有用户 P2WSH 充值脚本**的 UTXO 集（扫集器的输入候选）。
    ///
    /// 与 `list_unspent_all` 分开：扫集要把这些 UTXO 归集回主池，不能把主池自己的 UTXO 当成
    /// 待归集对象（那笔交易等于自己花自己，白付手续费）。
    ///
    /// **只取 kind = BTC 充值脚本**。RGB seal 脚本上的 UTXO 承载 RGB 状态，花它必须走 RGB
    /// 转移（consignment 关闭 seal）；把它的 BTC 当普通充值扫走会直接丢状态。
    pub fn list_unspent_user_deposits(&self) -> Vec<WalletUtxo> {
        self.list_unspent_many(&self.scripts_for_kind(DEPOSIT_SCRIPT_KIND_BTC))
    }

    /// Registered scripts of one kind (watch-set bookkeeping / tests).
    pub fn scripts_for_kind(&self, kind: u32) -> Vec<ScriptBuf> {
        self.user_scripts
            .iter()
            .filter(|(_, e)| e.kind == kind)
            .map(|(script, _)| script.clone())
            .collect()
    }

    /// 单个脚本的 UTXO 集，通过 btcd 的地址索引发现。
    pub fn list_unspent_for(&self, script: &ScriptBuf) -> Vec<WalletUtxo> {
        self.list_unspent_many(std::slice::from_ref(script))
    }

    /// Resolve the UTXO set of a set of scripts with a bounded number of RPC round-trips:
    ///
    ///   1. batched `searchrawtransactions` for the scripts (chunks of [`crate::rpc`]'s search
    ///      batch size),
    ///   2. **one** `getblockcount` for the whole round (pre-O4 it ran once per script),
    ///   3. batched `gettxout` for every candidate output (chunked).
    ///
    /// The result is the same set the pre-O4 per-script loop produced: the address index still
    /// decides which outputs pay each script, and `gettxout` still decides liveness. Only the
    /// transport is batched — no local UTXO state is introduced, so there is no cursor to persist,
    /// no reorg rollback and no startup rebuild to get wrong.
    fn list_unspent_many(&self, scripts: &[ScriptBuf]) -> Vec<WalletUtxo> {
        self.list_unspent_many_checked(scripts).0
    }

    /// [`Self::list_unspent_many`] plus "every discovery query answered reliably" (all
    /// `searchrawtransactions` calls, the tip height, and every `gettxout` slot).
    fn list_unspent_many_checked(&self, scripts: &[ScriptBuf]) -> (Vec<WalletUtxo>, bool) {
        let searches = self.rpc.search_txs_for_scripts(scripts);
        // A single tip read for the whole sweep: `gettxout` confirmations are relative to the tip
        // at query time, and the pre-O4 code re-read the same value once per script.
        // `None` = the tip could not be read, so a confirmed UTXO's absolute height is unknown
        // (it must not be fabricated as 0: `sync` would persist it as "unconfirmed").
        let (best, mut complete) = match self.rpc.get_block_count() {
            Ok(best) => (Some(best), true),
            Err(_) => (None, false),
        };

        let mut candidates: Vec<(OutPoint, ScriptBuf)> = Vec::new();
        for result in searches {
            // Per-script failure ⇒ empty set, matching the pre-O4 `let Ok(txs) = ... else return`.
            let Ok(txs) = result else {
                complete = false;
                continue;
            };
            for tx in txs {
                for (vout, txout) in tx.outputs {
                    candidates.push((
                        OutPoint {
                            txid: tx.txid,
                            vout,
                        },
                        txout.script_pubkey,
                    ));
                }
            }
        }

        let outpoints: Vec<OutPoint> = candidates.iter().map(|(outpoint, _)| *outpoint).collect();
        let (live, live_complete) = self.rpc.get_txouts(&outpoints);
        complete = complete && live_complete;
        let mut out = Vec::with_capacity(candidates.len());
        for ((outpoint, script_pubkey), live) in candidates.into_iter().zip(live) {
            // A genuine `null` (spent/never existed) or a failed query both land here; the failed
            // case already flipped `complete` to false, so `sync` will not demote on it.
            let Some(live) = live else { continue };
            let height = if live.confirmations == 0 {
                // Observed unconfirmed (mempool): height 0 is the ledger's "0-conf" marker.
                Some(0)
            } else {
                // gettxout confirmations is relative to the chain tip at query time.
                best.map(|best| best.saturating_sub(live.confirmations - 1) as u32)
            };
            out.push(WalletUtxo {
                outpoint,
                value: live.value,
                script_pubkey,
                height,
            });
        }
        (out, complete)
    }
}

fn hex_of(bytes: &[u8]) -> String {
    bitcoin::hex::DisplayHex::to_hex_string(bytes, bitcoin::hex::Case::Lower)
}

/// Per-user registry directory: the legacy file path with its extension removed
/// (`data_dir/user_scripts.json` → `data_dir/user_scripts`).
fn user_scripts_dir_for(legacy_path: &Path) -> PathBuf {
    legacy_path.with_extension("")
}

fn decode_hex(s: &str) -> Result<Vec<u8>> {
    use bitcoin::hashes::hex::FromHex;
    Vec::<u8>::from_hex(s).map_err(|e| anyhow!("bad hex: {e}"))
}

#[cfg(test)]
mod tests {
    use super::*;

    /// 一个与真实充值脚本同构的 (pkScript, witnessScript)：
    /// `<push userID> OP_DROP <push tssPub> OP_CHECKSIG`，program = sha256(witnessScript)。
    fn deposit_scripts(seed: u8) -> (ScriptBuf, ScriptBuf) {
        let mut ws = vec![0x22u8];
        ws.extend(b"1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u");
        ws.push(0x75); // OP_DROP
        let mut pk = vec![0x02u8];
        pk.extend(std::iter::repeat_n(seed, 32));
        ws.push(pk.len() as u8);
        ws.extend(&pk);
        ws.push(0xac); // OP_CHECKSIG
        let witness_script = ScriptBuf::from_bytes(ws);
        let pk_script = ScriptBuf::new_p2wsh(&witness_script.wscript_hash());
        (pk_script, witness_script)
    }

    /// 不联网的 BtcWallet（btcd agent 是惰性的；任何 RPC 调用失败时 list_unspent 返回空）。
    fn test_wallet_with(pubkey_hex: &str, user_scripts_path: Option<PathBuf>) -> BtcWallet {
        let rpc =
            Arc::new(BtcdRpc::connect("127.0.0.1:1", "", "", None, Network::Regtest).unwrap());
        let w = BtcWallet::new(rpc, pubkey_hex, Network::Regtest).unwrap();
        match user_scripts_path {
            Some(p) => w.with_user_scripts_path(p),
            None => w,
        }
    }

    fn test_wallet(user_scripts_path: Option<PathBuf>) -> BtcWallet {
        let hex = bitcoin::hex::DisplayHex::to_hex_string(&[0x02u8; 33], bitcoin::hex::Case::Lower);
        test_wallet_with(&hex, user_scripts_path)
    }

    /// 冻结向量（`plugin/dapp/rgbx/types/testdata/p2wsh_deposit_vectors.json` 的主向量，
    /// 由 `rgbx/types/p2wsh_deposit_test.go` 守着 Go 侧那一份）。三份实现（Go 桥 / Go 执行器 /
    /// Rust 侧车）必须对同一组输入产出同一串字节，这是唯一能防"三份实现漂移"的手段 —— 谁把
    /// 模板改坏了，这里就红。
    const VECTOR_USER_ID: &str = "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u";
    const VECTOR_TSS_PUB: &str =
        "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798";
    const VECTOR_WITNESS_SCRIPT: &str = "2231416d525963555266444778426869614a4176454764526b766b6f4d377a746e317575210279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798ac";
    const VECTOR_PK_SCRIPT: &str =
        "002078d9392c30b67443d288c548adde74e0eff45454048cf3e7cc2f82f43da70465";

    fn vector_pubkey() -> CompressedPublicKey {
        CompressedPublicKey::from_str(VECTOR_TSS_PUB).unwrap()
    }

    fn test_wallet_multi() -> BtcWallet {
        test_wallet_multi_with(Option::None)
    }

    fn test_wallet_multi_with(user_scripts_path: Option<PathBuf>) -> BtcWallet {
        const PUB1: &str = "03d1ee32d73a68fe4cef8b5736a0ec96bd4cd3395b3dfee7d6423acc857b286ec2";
        let rpc =
            Arc::new(BtcdRpc::connect("127.0.0.1:1", "", "", None, Network::Regtest).unwrap());
        let w = BtcWallet::new_multi(rpc, &[(0, VECTOR_TSS_PUB), (1, PUB1)], 1, Network::Regtest)
            .unwrap();
        match user_scripts_path {
            Some(p) => w.with_user_scripts_path(p),
            None => w,
        }
    }

    #[test]
    fn multi_generation_wallet_accepts_old_and_new_deposit_scripts() {
        let mut w = test_wallet_multi();
        assert_eq!(w.current_generation(), 1);
        assert_ne!(
            w.script_for_generation(0).unwrap(),
            w.script_for_generation(1).unwrap()
        );
        assert_eq!(w.script(), w.script_for_generation(1).unwrap());

        // Old-generation user BTC deposit script (generation 0) still registers and is watched.
        let old_pub = vector_pubkey();
        let old_ws =
            deposit_witness_script("1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u", &old_pub).unwrap();
        let old_pk = ScriptBuf::new_p2wsh(&old_ws.wscript_hash());
        assert!(w
            .register_deposit_script_kind(
                "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u",
                DEPOSIT_SCRIPT_KIND_BTC,
                &old_pk,
                Some(old_ws.as_bytes())
            )
            .unwrap());
        assert!(w.is_watched(&old_pk));
        assert_eq!(w.btc_deposit_witness_script_for(&old_pk), Some(old_ws));

        // New-generation RGB seal script registers too.
        let new_pub = *w.tss_pubkey();
        let new_ws =
            rgb_seal_witness_script("1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s", &new_pub).unwrap();
        let new_pk = ScriptBuf::new_p2wsh(&new_ws.wscript_hash());
        assert!(w
            .register_deposit_script_kind(
                "1MCurL8dSuJUWQKabUCGYXuM9Ypm5ftN9s",
                DEPOSIT_SCRIPT_KIND_RGB_SEAL,
                &new_pk,
                Some(new_ws.as_bytes())
            )
            .unwrap());

        // Old-generation shared seal script remains recognised for PSBT witness resolution.
        let old_shared_ws = shared_seal_witness_script(&old_pub).unwrap();
        let old_shared = ScriptBuf::new_p2wsh(&old_shared_ws.wscript_hash());
        assert!(w.is_shared_seal_script(&old_shared));
        assert_eq!(
            w.deposit_witness_script_for(&old_shared, |k| k == DEPOSIT_SCRIPT_KIND_SHARED_SEAL),
            Some(old_shared_ws)
        );

        // A script derived from an unknown key is still refused (fail-closed).
        let bad_priv = [0x5au8; 32];
        let bad_pub = bitcoin::secp256k1::PublicKey::from_secret_key(
            &bitcoin::secp256k1::Secp256k1::new(),
            &bitcoin::secp256k1::SecretKey::from_slice(&bad_priv).unwrap(),
        );
        let bad = CompressedPublicKey(bad_pub);
        let bad_ws = deposit_witness_script("1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u", &bad).unwrap();
        let bad_pk = ScriptBuf::new_p2wsh(&bad_ws.wscript_hash());
        assert!(w
            .register_deposit_script_kind(
                "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u",
                DEPOSIT_SCRIPT_KIND_BTC,
                &bad_pk,
                Some(bad_ws.as_bytes())
            )
            .is_err());
    }

    #[test]
    fn derivation_matches_the_frozen_vector() {
        let ws = deposit_witness_script(VECTOR_USER_ID, &vector_pubkey()).unwrap();
        assert_eq!(
            hex_of(ws.as_bytes()),
            VECTOR_WITNESS_SCRIPT,
            "witnessScript 漂移了"
        );
        assert_eq!(
            hex_of(ScriptBuf::new_p2wsh(&ws.wscript_hash()).as_bytes()),
            VECTOR_PK_SCRIPT,
            "program(pkScript) 漂移了"
        );
        // 形态自证：最小 push 的 34 字节 userID（0x22 = OP_PUSHBYTES_34）+ OP_DROP + 33 字节
        // 公钥（0x21）+ OP_CHECKSIG（0xac）。手工拼前缀拼错就会在这里露出来。
        let b = ws.as_bytes();
        assert_eq!(b[0], 0x22);
        assert_eq!(b[35], 0x75);
        assert_eq!(b[36], 0x21);
        assert_eq!(b[70], 0xac);
        assert_eq!(b.len(), 71);
    }

    #[test]
    fn derivation_rejects_an_empty_or_oversized_user_id() {
        assert!(deposit_witness_script("", &vector_pubkey()).is_err());
        // 76 字节：不再是单字节长度前缀的最小 push，与 Go 侧同界拒绝。
        assert!(deposit_witness_script(&"a".repeat(76), &vector_pubkey()).is_err());
        assert!(deposit_witness_script(&"a".repeat(75), &vector_pubkey()).is_ok());
    }

    /// CIP-002 address-length seam: a 38-byte v9 address is at most 52 base58 chars and fits
    /// both scripts; the optional bech32m form (HRP c33) is about 71 chars, which still fits the
    /// BTC deposit script but exceeds the RGB seal's effective 66-byte userID cap. Mirrors the
    /// Go test `TestDeriveUserIDLengthForPQAddresses`; this does not construct a real PQ address.
    #[test]
    fn derivation_accepts_base58_pq_length_but_rgb_seal_rejects_bech32m_length() {
        let pq_base58 = "a".repeat(52);
        assert!(deposit_witness_script(&pq_base58, &vector_pubkey()).is_ok());
        assert!(rgb_seal_witness_script(&pq_base58, &vector_pubkey()).is_ok());

        let bech32m = "q".repeat(71);
        assert!(deposit_witness_script(&bech32m, &vector_pubkey()).is_ok());
        assert!(rgb_seal_witness_script(&bech32m, &vector_pubkey()).is_err());
    }

    /// The shared seal script is the same frozen template with a fixed label. The literal below is
    /// also asserted by the Go test (`DeriveSharedSealWitnessScript`), so the two implementations
    /// cannot drift.
    #[test]
    fn shared_seal_derivation_matches_the_go_vector() {
        let ws = shared_seal_witness_script(&vector_pubkey()).unwrap();
        assert_eq!(
            hex_of(ws.as_bytes()),
            "0d7267622d7365616c2d706f6f6c75210279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798ac"
        );
        let pk = ScriptBuf::new_p2wsh(&ws.wscript_hash());
        assert_eq!(pk.as_bytes().len(), 34, "v0 P2WSH program");
        // "rgb-seal-pool" cannot be a chain33 address (base58 has no '-'), so this label cannot
        // collide with a per-user script's label.
        assert_ne!(
            ws,
            deposit_witness_script(VECTOR_USER_ID, &vector_pubkey()).unwrap()
        );
        let w = test_wallet_with(VECTOR_TSS_PUB, None);
        assert_eq!(w.shared_seal_script().as_bytes(), pk.as_bytes());
        assert_eq!(w.witness_script_for(&pk), Some(ws));
        assert!(w.is_shared_seal_script(&pk));
        assert!(w.is_watched(&pk));
    }

    #[test]
    fn register_deposit_script_derives_and_verifies() {
        // 侧车配的就是冻结向量里那把群公钥（真实部署里两边的群公钥必须一致，见下一条测试）。
        let mut w = test_wallet_with(VECTOR_TSS_PUB, None);
        let pk_script = ScriptBuf::from_bytes(decode_hex(VECTOR_PK_SCRIPT).unwrap());
        assert!(
            w.register_deposit_script(VECTOR_USER_ID, &pk_script)
                .unwrap(),
            "首次登记 = 新增"
        );
        assert_eq!(
            hex_of(w.witness_script_for(&pk_script).unwrap().as_bytes()),
            VECTOR_WITNESS_SCRIPT,
            "登记的原文必须是自己派生出来的那一份"
        );
        assert_eq!(w.user_id_for(&pk_script).as_deref(), Some(VECTOR_USER_ID));
        // 幂等：重复登记不新增、不报错。
        assert!(!w
            .register_deposit_script(VECTOR_USER_ID, &pk_script)
            .unwrap());
        assert_eq!(w.user_scripts().len(), 1);
    }

    /// RGB seal 脚本与 BTC 充值脚本同时登记：前者供 PSBT 解析 witnessScript，后者才是扫集对象。
    #[test]
    fn rgb_seal_scripts_are_registered_but_never_swept() {
        let mut w = test_wallet_with(VECTOR_TSS_PUB, None);
        let pubkey = *w.tss_pubkey();
        let btc_ws = deposit_witness_script(VECTOR_USER_ID, &pubkey).unwrap();
        let btc_pk = ScriptBuf::new_p2wsh(&btc_ws.wscript_hash());
        let rgb_ws = rgb_seal_witness_script(VECTOR_USER_ID, &pubkey).unwrap();
        let rgb_pk = ScriptBuf::new_p2wsh(&rgb_ws.wscript_hash());
        assert_ne!(btc_pk, rgb_pk, "域前缀必须让两类脚本不同");

        assert!(w
            .register_deposit_script_kind(
                VECTOR_USER_ID,
                DEPOSIT_SCRIPT_KIND_BTC,
                &btc_pk,
                Some(btc_ws.as_bytes()),
            )
            .unwrap());
        assert!(w
            .register_deposit_script_kind(
                VECTOR_USER_ID,
                DEPOSIT_SCRIPT_KIND_RGB_SEAL,
                &rgb_pk,
                Some(rgb_ws.as_bytes()),
            )
            .unwrap());

        // 扫集只取 BTC 脚本；RGB seal 绝不出现在候选里。
        assert_eq!(
            w.scripts_for_kind(DEPOSIT_SCRIPT_KIND_BTC),
            vec![btc_pk.clone()]
        );
        assert_eq!(
            w.scripts_for_kind(DEPOSIT_SCRIPT_KIND_RGB_SEAL),
            vec![rgb_pk.clone()]
        );
        assert!(w.is_rgb_seal_script(&rgb_pk));
        assert!(!w.is_rgb_seal_script(&btc_pk));

        // PSBT 输入解析对 RGB seal 同样给得出它自己的 witnessScript（BIP143 scriptCode）。
        assert_eq!(w.witness_script_for(&rgb_pk), Some(rgb_ws.clone()));
        assert_eq!(w.witness_script_for(&btc_pk), Some(btc_ws.clone()));

        // 随条目下发的 witnessScript 与派生不一致时整条拒绝。
        let mut wrong = rgb_ws.as_bytes().to_vec();
        wrong[0] ^= 0x01;
        let fresh_user = "1NLHPEcbTWWxxU3dGUZBhayjrCHD3psX7k";
        let fresh_ws = rgb_seal_witness_script(fresh_user, &pubkey).unwrap();
        let fresh_pk = ScriptBuf::new_p2wsh(&fresh_ws.wscript_hash());
        assert!(w
            .register_deposit_script_kind(
                fresh_user,
                DEPOSIT_SCRIPT_KIND_RGB_SEAL,
                &fresh_pk,
                Some(&wrong),
            )
            .is_err());
    }

    #[test]
    fn register_deposit_script_refuses_a_program_from_another_group_key() {
        let mut w = test_wallet_with(VECTOR_TSS_PUB, None);
        // 另一个群公钥派出来的 program（这里直接换一个 userID 派生，效果同"桥与侧车的群公钥不一致"）：
        let other = ScriptBuf::new_p2wsh(
            &deposit_witness_script("1AnotherUserAddressForTheSameGroupKey", &vector_pubkey())
                .unwrap()
                .wscript_hash(),
        );
        let err = w
            .register_deposit_script(VECTOR_USER_ID, &other)
            .unwrap_err();
        assert!(
            format!("{err}").contains("the two derivations disagree"),
            "{err}"
        );
        assert!(w.user_scripts().is_empty(), "对不上的条目一律不落地");
    }

    #[test]
    fn register_and_lookup() {
        let mut w = test_wallet(None);
        let (pk_script, ws) = deposit_scripts(2);
        assert!(w.witness_script_for(&pk_script).is_none(), "未登记时查不到");
        assert!(!w.is_watched(&pk_script));
        assert!(
            w.is_watched(&w.script().clone()),
            "主池脚本始终在 watch 集里"
        );

        w.register_user_script(
            pk_script.clone(),
            "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u".into(),
            ws.clone(),
        )
        .unwrap();
        assert_eq!(w.witness_script_for(&pk_script), Some(ws.clone()));
        assert!(w.is_watched(&pk_script));
        assert_eq!(w.user_scripts().len(), 1);
        assert_eq!(
            w.user_scripts()[0].1.user_id,
            "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u"
        );

        // 幂等：重复登记不增条目、不报错。
        w.register_user_script(
            pk_script.clone(),
            "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u".into(),
            ws,
        )
        .unwrap();
        assert_eq!(w.user_scripts().len(), 1);
    }

    #[test]
    fn register_rejects_a_witness_script_that_is_not_the_program_preimage() {
        let mut w = test_wallet(None);
        let (pk_a, _ws_a) = deposit_scripts(2);
        let (_pk_b, ws_b) = deposit_scripts(3);
        // B 的 witnessScript 配 A 的 program：绑定不成立 ⇒ 必须拒（签名者会对着不属于这笔
        // UTXO 的脚本出签名）。
        let err = w
            .register_user_script(pk_a, "user-a".into(), ws_b)
            .unwrap_err();
        assert!(format!("{err}").contains("not the p2wsh program"), "{err}");
        assert!(w.user_scripts().is_empty());
    }

    #[test]
    fn register_rejects_empty_user_id() {
        let mut w = test_wallet(None);
        let (pk, ws) = deposit_scripts(2);
        assert!(w.register_user_script(pk, String::new(), ws).is_err());
    }

    #[test]
    fn registry_survives_a_restart() {
        let dir =
            std::env::temp_dir().join(format!("rgb-sidecar-wallet-test-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        let path = dir.join("user_scripts.json");
        let (pk_script, ws) = deposit_scripts(2);

        {
            let mut w = test_wallet(Some(path.clone()));
            w.register_user_script(
                pk_script.clone(),
                "1AmRYcURfDGxBhiaJAvEGdRkvkoM7ztn1u".into(),
                ws.clone(),
            )
            .unwrap();
        }
        // 重启：新实例从同一份文件载入，witnessScript 必须逐字节回来（否则那笔充值花不掉）。
        let mut reloaded = test_wallet(Some(path));
        reloaded.load_user_scripts().unwrap();
        assert_eq!(reloaded.witness_script_for(&pk_script), Some(ws));

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// Two generations registered for the same user must write distinct files and both reload.
    #[test]
    fn same_user_multiple_generations_persist_and_reload() {
        let dir = std::env::temp_dir().join(format!(
            "rgb-sidecar-wallet-multigen-{}",
            std::process::id()
        ));
        let _ = std::fs::remove_dir_all(&dir);
        let path = dir.join("user_scripts.json");

        let old_pub = vector_pubkey();
        let old_ws = deposit_witness_script(VECTOR_USER_ID, &old_pub).unwrap();
        let old_pk = ScriptBuf::new_p2wsh(&old_ws.wscript_hash());
        let new_ws_expected;
        let new_pk;
        {
            let mut w = test_wallet_multi_with(Some(path.clone()));
            let new_pub = *w.tss_pubkey();
            assert_ne!(old_pub, new_pub);
            let new_ws = deposit_witness_script(VECTOR_USER_ID, &new_pub).unwrap();
            let new_pk_local = ScriptBuf::new_p2wsh(&new_ws.wscript_hash());
            assert_ne!(old_pk, new_pk_local);

            assert!(w
                .register_deposit_script_kind(
                    VECTOR_USER_ID,
                    DEPOSIT_SCRIPT_KIND_BTC,
                    &old_pk,
                    Some(old_ws.as_bytes()),
                )
                .unwrap());
            assert!(w
                .register_deposit_script_kind(
                    VECTOR_USER_ID,
                    DEPOSIT_SCRIPT_KIND_BTC,
                    &new_pk_local,
                    Some(new_ws.as_bytes()),
                )
                .unwrap());
            assert_eq!(w.scripts_for_kind(DEPOSIT_SCRIPT_KIND_BTC).len(), 2);
            assert_eq!(w.witness_script_for(&old_pk), Some(old_ws.clone()));
            assert_eq!(w.witness_script_for(&new_pk_local), Some(new_ws.clone()));
            new_ws_expected = new_ws;
            new_pk = new_pk_local;
        }

        // Restart: both generations' files load back and stay independently resolvable.
        let mut reloaded = test_wallet_multi_with(Some(path));
        reloaded.load_user_scripts().unwrap();
        assert_eq!(reloaded.user_scripts().len(), 2);
        assert_eq!(
            reloaded.scripts_for_kind(DEPOSIT_SCRIPT_KIND_BTC).len(),
            2,
            "both generations must remain in the BTC script registry"
        );
        assert_eq!(reloaded.witness_script_for(&old_pk), Some(old_ws));
        assert_eq!(reloaded.witness_script_for(&new_pk), Some(new_ws_expected));
        assert_eq!(
            reloaded.user_id_for(&old_pk).as_deref(),
            Some(VECTOR_USER_ID)
        );
        assert_eq!(
            reloaded.user_id_for(&new_pk).as_deref(),
            Some(VECTOR_USER_ID)
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn load_fails_closed_on_a_corrupted_entry() {
        let dir =
            std::env::temp_dir().join(format!("rgb-sidecar-wallet-bad-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("user_scripts.json");
        let (pk_script, _) = deposit_scripts(2);
        let (_other_pk, other_ws) = deposit_scripts(3);
        // 手工写一条"pkScript 与 witnessScript 不绑定"的记录（文件被改坏/被误写）。
        let bad = serde_json::json!({
            "scripts": [{
                "user_id": "user-a",
                "pk_script": bitcoin::hex::DisplayHex::to_hex_string(pk_script.as_bytes(), bitcoin::hex::Case::Lower),
                "witness_script": bitcoin::hex::DisplayHex::to_hex_string(other_ws.as_bytes(), bitcoin::hex::Case::Lower),
            }]
        });
        std::fs::write(&path, serde_json::to_vec(&bad).unwrap()).unwrap();

        let mut w = test_wallet(Some(path));
        let err = w.load_user_scripts().unwrap_err();
        assert!(format!("{err}").contains("does not bind"), "{err}");
        // 宁可启动失败，也不带着半份 watch 集跑（那会让充值无声地花不掉）。
        assert!(w.user_scripts().is_empty());

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// Legacy `user_scripts.json` (one array of every entry) is read, migrated to one file per
    /// user, and retired. A second start then loads from the per-user files alone.
    #[test]
    fn legacy_single_file_is_migrated_to_per_user_files() {
        let dir =
            std::env::temp_dir().join(format!("rgb-sidecar-wallet-legacy-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("user_scripts.json");
        let (pk_a, ws_a) = deposit_scripts(2);
        let (pk_b, ws_b) = deposit_scripts(3);
        let legacy = serde_json::json!({
            "scripts": [
                {
                    "user_id": "user-a",
                    "pk_script": hex_of(pk_a.as_bytes()),
                    "witness_script": hex_of(ws_a.as_bytes()),
                },
                {
                    "user_id": "user-b",
                    "pk_script": hex_of(pk_b.as_bytes()),
                    "witness_script": hex_of(ws_b.as_bytes()),
                },
            ]
        });
        std::fs::write(&path, serde_json::to_vec(&legacy).unwrap()).unwrap();

        let mut w = test_wallet(Some(path.clone()));
        w.load_user_scripts().unwrap();
        assert_eq!(
            w.user_scripts().len(),
            2,
            "legacy entries must be loaded before the format change drops them"
        );
        assert_eq!(w.witness_script_for(&pk_a), Some(ws_a));
        assert!(
            !path.exists(),
            "the legacy file must be retired after migration"
        );
        assert!(
            dir.join("user_scripts.json.migrated").exists(),
            "the legacy file is kept as a backup, not deleted"
        );
        for (user, pk) in [("user-a", &pk_a), ("user-b", &pk_b)] {
            assert!(
                dir.join("user_scripts")
                    .join(user_script_file_name_for(
                        user,
                        DEPOSIT_SCRIPT_KIND_BTC,
                        &hex_of(pk.as_bytes())
                    ))
                    .exists(),
                "each migrated entry needs its own file"
            );
        }

        // Second start: per-user files only, no legacy file involved.
        let mut again = test_wallet(Some(path));
        again.load_user_scripts().unwrap();
        assert_eq!(again.user_scripts().len(), 2);

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// A failed per-user write must leave the already-registered set intact (both in memory and
    /// on disk) instead of truncating or losing it.
    #[test]
    #[cfg(unix)]
    fn failed_write_does_not_touch_the_existing_set() {
        use std::os::unix::fs::PermissionsExt;

        let dir =
            std::env::temp_dir().join(format!("rgb-sidecar-wallet-ro-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        let path = dir.join("user_scripts.json");
        let (pk_a, ws_a) = deposit_scripts(2);
        let (pk_b, ws_b) = deposit_scripts(3);

        let mut w = test_wallet(Some(path.clone()));
        w.register_user_script(pk_a.clone(), "user-a".into(), ws_a.clone())
            .unwrap();

        let registry_dir = dir.join("user_scripts");
        let perms = std::fs::metadata(&registry_dir).unwrap().permissions();
        std::fs::set_permissions(&registry_dir, std::fs::Permissions::from_mode(0o555)).unwrap();
        let err = w
            .register_user_script(pk_b.clone(), "user-b".into(), ws_b)
            .unwrap_err();
        std::fs::set_permissions(&registry_dir, perms).unwrap();
        assert!(format!("{err}").contains("write user scripts"), "{err}");
        assert_eq!(
            w.user_scripts().len(),
            1,
            "the failed entry must not enter memory"
        );
        assert!(
            w.witness_script_for(&pk_b).is_none(),
            "the failed entry must not be readable"
        );

        // The first entry is still on disk and loads back.
        let mut reloaded = test_wallet(Some(path));
        reloaded.load_user_scripts().unwrap();
        assert_eq!(reloaded.witness_script_for(&pk_a), Some(ws_a));
        assert_eq!(reloaded.witness_script_for(&pk_b), None);

        let _ = std::fs::remove_dir_all(&dir);
    }

    /// Concurrent writers each own their user's file, so no entry is lost. This is the property
    /// the old single-file rewrite could not provide without a process-wide lock.
    #[test]
    fn concurrent_registrations_do_not_lose_entries() {
        let dir =
            std::env::temp_dir().join(format!("rgb-sidecar-wallet-conc-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        let path = dir.join("user_scripts.json");
        let pubkey = vector_pubkey();
        const N: usize = 16;

        let handles: Vec<_> = (0..N)
            .map(|i| {
                let path = path.clone();
                std::thread::spawn(move || {
                    let rpc = Arc::new(
                        BtcdRpc::connect("127.0.0.1:1", "", "", None, Network::Regtest).unwrap(),
                    );
                    let mut w = BtcWallet::new(rpc, VECTOR_TSS_PUB, Network::Regtest)
                        .unwrap()
                        .with_user_scripts_path(path);
                    let user_id = format!("1ConcurrentUser{i:0>20}");
                    let ws = deposit_witness_script(&user_id, &pubkey).unwrap();
                    let pk = ScriptBuf::new_p2wsh(&ws.wscript_hash());
                    w.register_user_script(pk, user_id, ws).unwrap();
                })
            })
            .collect();
        for h in handles {
            h.join().unwrap();
        }

        let mut w = test_wallet(Some(path));
        w.load_user_scripts().unwrap();
        assert_eq!(
            w.user_scripts().len(),
            N,
            "every concurrent registration must survive"
        );

        let _ = std::fs::remove_dir_all(&dir);
    }
}
