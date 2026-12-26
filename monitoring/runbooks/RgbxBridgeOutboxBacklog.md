# RgbxBridgeOutboxBacklog

Alert: `max(rgbx_bridge_outbox_pending) > 100` for 15m.

## Symptom
The bridge has more than 100 audit events waiting in its local outbox for delivery to the gateway.

## Impact
The gateway event ledger lags reality, so reconciliation ages and audit views are stale. The money path itself keeps working: event delivery is best effort.

## Diagnose
1. Check gateway reachability and `RgbxGatewayDown`.
2. Check the bridge token: a 401/403 leaves events queued indefinitely.
3. Check gateway event-store retention and disk.
4. Check for clock skew; events are idempotent by id, but retries can look noisy.

## Remediate
- Fix gateway connectivity or the shared token.
- Restart the gateway if its event store is unhealthy.
- Confirm the outbox drains after the next successful delivery.

## Escalate
Bridge on-call.
