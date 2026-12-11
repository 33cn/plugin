# RgbxBridgeSnapshotStale

Alert: `max(rgbx_bridge_snapshot_age_seconds) > 300` for 5m.

## Symptom
The gateway has not received a bridge metrics snapshot for five minutes.

## Impact
Bridge health and queue metrics are stale. `rgbx_bridge_up` may still be 1 until the 120-second window is evaluated; do not trust it once this alert fires.

## Diagnose
1. Check the bridge process is running and pushing (`rgbx_bridge_uptime_seconds`, bridge logs).
2. Check the gateway is up and reachable from the bridge (`RgbxGatewayDown`).
3. Check the bridge token used for `POST /bridge/metrics`.
4. Check host clock and network.

## Remediate
- Restart the bridge if it is down.
- Fix connectivity or the token.
- Confirm `rgbx_bridge_snapshot_age_seconds` falls below 120.

## Escalate
Bridge on-call.
