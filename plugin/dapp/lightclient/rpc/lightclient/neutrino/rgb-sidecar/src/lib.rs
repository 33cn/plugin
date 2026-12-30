//! RGB sidecar — Phase 2a: gRPC service (tonic) + application layer.
//!
//! The sidecar provides RGB consensus to the Go bridge (chain33) in watch-only,
//! single-script mode. The TSS group holds the only signing key (a bare secp256k1
//! pubkey, no chain code); this crate never holds private keys.

/// Generated gRPC types + service trait from `proto/rgb_sidecar.proto`.
pub mod pb {
    tonic::include_proto!("rgb_sidecar");
}

pub mod auth;
pub mod build_store;
pub mod config;
pub mod engine;
pub mod evm_claim;
pub mod invoice;
pub mod ledger;
pub mod rpc;
pub mod service;
pub mod store;
pub mod test_sim;
pub mod types;
pub mod validator;
pub mod wallet;

pub use engine::RgbEngine;
pub use types::{SealStatus, SealTxOut};

#[cfg(test)]
mod tests {
    use rgbstd::contract::IssuerWrapper;

    /// The BFA (Bridged Fungible Asset) schema shipped by `rgb-schemas` must be usable as-is:
    /// its definition verifies, which is what makes it installable into the stock and therefore
    /// available for validation and contract reads.
    #[test]
    fn bfa_schema_is_available() {
        assert_eq!(
            schemata::BridgedFungibleAsset::schema().schema_id(),
            schemata::BFA_SCHEMA_ID
        );
        let rules = schemata::BridgedFungibleAsset::schema_rules();
        assert_eq!(rules.schema_id(), schemata::BFA_SCHEMA_ID);
    }
}
