# RgbxWithdrawalPendingTimeout

Alert: `max(rgbx_pending_withdrawal_age_seconds) > 3600` for 5m.

## Symptom
A withdrawal has been locked on chain but not settled (or refunded) for more than an hour.

## Impact
The user is waiting on a payout or a refund, and the asset is locked in the bridge lock address.

## Diagnose
1. Find the `chain33_tx_hash`: `withdraw.locked` with no `withdraw.settled` or `withdraw.unlocked`.
2. Check `withdraw.broadcast`: was a BTC transaction broadcast? Look for `withdraw.bumped` and the btcd mempool.
3. Read `rgbx_bridge_breaker_tripped`; a tripped breaker stops new signatures.
4. Check the sidecar build result and fee-input availability (`RESOURCE_EXHAUSTED` means no BTC fee candidate).
5. Confirm whether the withdrawal is in the "permanently failed" class (sidecar says retrying cannot succeed).

## Remediate
- If under-fee: bump (see `withdraw.bumped`) or rebroadcast.
- If fee inputs are exhausted: replenish the main pool or wait for a sweep.
- If retrying can never succeed: drive the abandon/unlock path so the user is refunded.
- Verify the terminal state on chain (`GetWithdrawStatus`) before closing.

## Escalate
Bridge on-call; treasury if the payout cannot be funded.
