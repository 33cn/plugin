# RgbxGatewayNackAnomaly

Alert: `max(rgb_gateway_consignment_nacked) > 10 or sum(increase(rgbx_bridge_events_total{type="deposit.rejected"}[15m])) > 5` for 15m.

## Symptom
Either more than 10 live consignments are NACKed, or more than 5 deposits were rejected in 15 minutes.

## Impact
Consignments are not being accepted by their consumer; deposits are failing validation. Users may not receive assets.

## Diagnose
1. Read the bridge/consumer logs for the NACK reason. Distinguish:
   - `INVALID_ARGUMENT`: the sidecar rejects the bytes (validation, double spend).
   - `FAILED_PRECONDITION`: the consignment is valid but belongs to a different receive; this is not an error.
2. Inspect `deposit.rejected` payloads for the rejection reason.
3. Check asset identity/precision configuration and the deposit depth gate.

## Remediate
- Fix the consumer's validation or configuration; do not ACK blindly.
- For `FAILED_PRECONDITION`, tune the consumer to ignore (not NACK) the mismatched receive.
- Re-drive affected deposits after the fix.

## Escalate
Bridge on-call and the sidecar owner.
