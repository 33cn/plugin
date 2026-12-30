# RgbxPendingMintTimeout

Alert: `max(rgbx_pending_mint_age_seconds) > 1800` for 5m.

## Symptom
A deposit was settled by the sidecar (BTC received, seal `pending-mint`) but the wrapped asset has not been minted on chain for more than 30 minutes.

## Impact
The user's BTC is received but they cannot spend the wrapped asset. Repeated rejections may leave funds in `pending-mint` indefinitely.

## Diagnose
1. Look for the `receive_id` in gateway events: `deposit.settled` with no `deposit.minted` or `deposit.rejected`.
2. Check `deposit.rejected` payloads for the reason (validation, asset identity, precision, depth gate).
3. Verify the chain-side prerequisites: `crossChainAssetMeta` (precision, contractId, schemaId) is set for the RGB20 asset, and the executor accepts the mint.
4. Check TSS signing and the chain33 RPC for errors.

## Remediate
- If the depth gate is waiting, wait for confirmations.
- If the asset metadata is unset, run the metadata update before retrying.
- If the sidecar rejected the consignment, fix the consumer validation; do not force a mint.
- Restart the bridge adapter only after the cause is understood.

## Escalate
Bridge on-call, then the sidecar owner if the rejection is protocol-level.
