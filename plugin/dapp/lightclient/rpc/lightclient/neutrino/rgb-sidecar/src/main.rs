//! RGB sidecar gRPC server (tonic).

use std::path::{Path, PathBuf};

use bitcoin::Network;
use rgb_sidecar::auth::{resolve_auth_token, BearerAuth, ALLOW_INSECURE_ENV, AUTH_TOKEN_ENV};
use rgb_sidecar::config::{Config, SidecarMode};
use rgb_sidecar::engine::RgbEngine;
use rgb_sidecar::evm_claim::{EvmClaimConfig, EvmClaimResolver, CONFIG_ENV};
use rgb_sidecar::pb::rgb_sidecar_server::RgbSidecarServer;
use rgb_sidecar::service::{RgbSidecarService, ValidatorSidecarService};
use rgb_sidecar::validator::ValidatorEngine;

fn env_or(key: &str, default: &str) -> String {
    std::env::var(key).unwrap_or_else(|_| default.to_string())
}

fn parse_network(s: &str) -> Network {
    match s.to_lowercase().as_str() {
        "mainnet" | "bitcoin" => Network::Bitcoin,
        "testnet" => Network::Testnet,
        "testnet4" => Network::Testnet4,
        "signet" => Network::Signet,
        _ => Network::Regtest,
    }
}

type ClaimResolver = Box<dyn rgbstd::containers::ResolveClaim + Send + Sync>;

/// The optional BFA claim resolver (`RGB_SIDECAR_EVM_CLAIM_RESOLVER`).
///
/// BFA mints push an external `Claim::Lock`; without a resolver both profiles refuse them. The
/// resolver is opt-in via a JSON config file so the chain/contract details never live in the
/// sidecar's `Config` (an operator can mount and rotate the file independently).
fn evm_claim_resolver() -> Result<Option<ClaimResolver>, Box<dyn std::error::Error>> {
    let Ok(path) = std::env::var(CONFIG_ENV) else {
        return Ok(None);
    };
    let path = path.trim();
    if path.is_empty() {
        return Ok(None);
    }
    let config = EvmClaimConfig::from_file(Path::new(path)).map_err(|e| e.to_string())?;
    let resolver = EvmClaimResolver::from_config(config).map_err(|e| e.to_string())?;
    println!("EVM claim resolver enabled from {path}");
    Ok(Some(Box::new(resolver)))
}

#[tokio::main]
async fn main() -> Result<(), Box<dyn std::error::Error>> {
    let mode = SidecarMode::from_env()?;
    let data_dir = PathBuf::from(env_or("RGB_SIDECAR_DATA_DIR", "./sidecar-data"));
    // btcd JSON-RPC endpoint (host:port). TLS is used when RGB_BITCOIND_CERT is set
    // (btcd self-signed cert path), mirroring the chain33 CLI disableTLS=false+rpcCertFile shape.
    let btc_rpc_host = env_or("RGB_BITCOIND_RPC", "btcd:18443");
    let btc_rpc_user = env_or("RGB_BITCOIND_USER", "root");
    let btc_rpc_pass = env_or("RGB_BITCOIND_PASS", "1314");
    let btc_rpc_cert = std::env::var("RGB_BITCOIND_CERT")
        .ok()
        .filter(|s| !s.is_empty())
        .map(PathBuf::from);
    let network = parse_network(&env_or("RGB_SIDECAR_NETWORK", "regtest"));
    let tss_pubkey_hex = std::env::var("RGB_SIDECAR_TSS_PUBKEY")
        .ok()
        .filter(|s| !s.is_empty())
        // Dev default = test key 0x11... (E2E key); production MUST set the real TSS pubkey.
        .unwrap_or_else(|| {
            "034f355bdcb7cc0af728ef3cceb9615d90684bb5b2ca5f859ab0f0b704075871aa".to_string()
        });
    let grpc_listen = env_or("RGB_SIDECAR_LISTEN", "0.0.0.0:50061");
    let allow_insecure = std::env::var(ALLOW_INSECURE_ENV)
        .ok()
        .is_some_and(|v| v.trim().eq_ignore_ascii_case("true"));
    let auth_token = resolve_auth_token(std::env::var(AUTH_TOKEN_ENV).ok(), allow_insecure)
        .map_err(|e| -> Box<dyn std::error::Error> { e.into() })?;
    if auth_token.is_none() {
        println!(
            "WARNING: {AUTH_TOKEN_ENV} is empty and {ALLOW_INSECURE_ENV}=true — gRPC and \
             test-sim are running WITHOUT authentication"
        );
    }
    let server_auth = BearerAuth::new(auth_token.clone());
    // Contracts this deployment declares (file, because a genesis consignment is ~12 KB of hex).
    // Unset/empty = none. Read failures abort the start here, and adoption failures abort it in
    // `RgbEngine::open` — a bad declaration must never look like "the asset is missing".
    let contracts = match std::env::var("RGB_SIDECAR_CONTRACTS") {
        Ok(path) if !path.trim().is_empty() => {
            let decls = rgb_sidecar::config::load_contract_declarations(Path::new(path.trim()))?;
            println!(
                "RGB_SIDECAR_CONTRACTS: {} contract(s) declared",
                decls.len()
            );
            decls
        }
        _ => Vec::new(),
    };

    let cfg = Config {
        data_dir,
        btc_rpc_host,
        btc_rpc_user,
        btc_rpc_pass,
        btc_rpc_cert,
        network,
        tss_pubkey_hex,
        grpc_listen: grpc_listen.clone(),
        contracts,
    };
    match mode {
        SidecarMode::Full => {
            let mut engine = RgbEngine::open(cfg)?;
            if let Some(resolver) = evm_claim_resolver()? {
                engine.set_claim_resolver(resolver);
            }
            let service = RgbSidecarService::new(engine);

            // Test-only simulation HTTP server (E2E driver), disabled unless
            // RGB_SIDECAR_TEST_LISTEN is set. Full mode only: validator mode mutates nothing.
            let test_listen = env_or("RGB_SIDECAR_TEST_LISTEN", "");
            if !test_listen.is_empty() {
                let sim_engine = service.engine_handle();
                rgb_sidecar::test_sim::spawn(sim_engine, &test_listen, auth_token.clone())?;
                println!("RGB test-sim HTTP enabled on {test_listen}");
            }

            println!("RGB sidecar listening on gRPC {grpc_listen} (full mode)");
            let auth = server_auth.clone();
            let svc = RgbSidecarServer::with_interceptor(service, move |req| {
                let mut auth = auth.clone();
                tonic::service::Interceptor::call(&mut auth, req)
            });
            tonic::transport::Server::builder()
                .add_service(svc)
                .serve(grpc_listen.parse()?)
                .await?;
        }
        SidecarMode::Validator => {
            let mut engine = ValidatorEngine::open(cfg)?;
            // Same external claim view as full mode: a BFA mint is only accepted once its lock is
            // confirmed, and a validator that cannot confirm it must refuse the consignment.
            if let Some(resolver) = evm_claim_resolver()? {
                engine.set_claim_resolver(resolver);
            }
            println!(
                "RGB sidecar listening on gRPC {grpc_listen} (validator mode: read-only validation \
                 surface; wallet/ledger not opened)"
            );
            let auth = server_auth.clone();
            let svc = RgbSidecarServer::with_interceptor(
                ValidatorSidecarService::new(engine),
                move |req| {
                    let mut auth = auth.clone();
                    tonic::service::Interceptor::call(&mut auth, req)
                },
            );
            tonic::transport::Server::builder()
                .add_service(svc)
                .serve(grpc_listen.parse()?)
                .await?;
        }
    }
    Ok(())
}
