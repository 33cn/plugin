# RgbxBridgeFloatLow

Alert: `max(rgbx_bridge_float_sats) < 5000000` for 10m.

## Symptom
The BTC main pool at the asset's TSS address holds less than 0.05 BTC.

## Impact
New BTC withdrawals and RGB anchor fees may be unpayable. Withdrawals already broadcast are unaffected.

## Diagnose
1. Run the reconcile job and inspect the `btc main pool` line.
2. Compare the pool with money owed: `rgbx_pending_withdrawal_units`, and `withdraw.locked` events without a terminal event.
3. Check sweeps: `sweep.completed` events and the sidecar seal index. A stuck sweep leaves funds on user deposit scripts instead of the main pool.

## Remediate
- Confirm the expected balance with the treasury owner and top up the TSS address.
- If a sweep is stuck, fix the sweep (fee rate, btcwallet, confirmations) and retry before concluding the balance is lost.
- Do not lower the threshold without treasury sign-off.

## Escalate
Treasury owner and bridge on-call. An unexplained shortfall is a `RgbxReconcileMismatch` incident.
