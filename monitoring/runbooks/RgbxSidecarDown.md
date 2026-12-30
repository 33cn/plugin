# RgbxSidecarDown

Alert: `min(rgbx_bridge_sidecar_reachable) == 0` for 5m.

## Symptom
At least one bridge reports that its RGB sidecar connection is not established.

## Impact
RGB deposits and withdrawals cannot settle. BTC-only operations may continue.

## Diagnose
1. Confirm the sidecar process and gRPC port are up.
2. Check the bridge logs for gRPC errors (`Unavailable`, `DeadlineExceeded`).
3. Check the sidecar's own logs and database/disk health.
4. Verify the asset is registered (`ListAssets`) and the precision is not the unknown sentinel, which fails closed.

## Remediate
- Restart the sidecar if the process is down.
- Fix connectivity (address, firewall) if the process is up.
- If the sidecar lost state, restore it from backup before resuming; do not re-adopt blindly.

## Escalate
Bridge on-call, then the sidecar owner.
