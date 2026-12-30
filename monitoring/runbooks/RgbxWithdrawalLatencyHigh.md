# RgbxWithdrawalLatencyHigh

Alert: `max(rgbx_withdraw_sign_latency_seconds{quantile="0.95"}) > 600` for 15m.

## Symptom
The p95 time from `withdraw.locked` to `withdraw.broadcast` is above 10 minutes.

## Impact
Withdrawals are slow; users may retry and create confusion. Long gaps increase the chance of pending timeouts.

## Diagnose
1. Check `rgbx_bridge_breaker_tripped` and sidecar reachability.
2. Check TSS signer participation: one missing signer can stall every group signature.
3. Check fee-input reservation: `RESOURCE_EXHAUSTED` from the sidecar means the main pool has no spare BTC candidate.
4. Check the sidecar build path and chain33 confirmation latency for `Confirm`.

## Remediate
- Restore the missing TSS signer(s).
- Replenish fee inputs (sweep or treasury top-up).
- If the sidecar is slow but healthy, confirm host load and disk before restarting.

## Escalate
TSS operators and bridge on-call.
