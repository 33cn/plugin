# RgbxDepositScannerStalled

Alert: `max(delta(rgbx_bridge_btc_header_tip[1h])) == 0 and max(rgbx_bridge_up) == 1` for 15m.

## Symptom
The bridge reports itself up, but its BTC header tip has not advanced for an hour. The deposit scanner follows the header chain, so no new deposits are discovered.

## Impact
Deposits are not credited even though users are paying. The gap grows with every block.

## Diagnose
1. Confirm the metric is current: `rgbx_bridge_snapshot_age_seconds < 120` and `rgbx_bridge_up == 1`.
2. Check the BTC backend: reachability, peers, header sync progress, and `--txindex`.
3. Check bridge logs for header-sync or RPC errors.
4. Inspect the per-user deposit watermark in the bridge database; it should advance with the header tip.

## Remediate
- Restore the BTC backend (restart, peers, disk) first.
- Restart the bridge/neutrino client if the header subscription is wedged.
- After recovery, confirm the tip advances and pending deposits settle.

## Escalate
Bridge on-call and the Bitcoin node operator.
