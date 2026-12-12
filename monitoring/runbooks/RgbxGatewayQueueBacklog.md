# RgbxGatewayQueueBacklog

Alert: `max(rgb_gateway_consignment_queue_pending) > 200` for 15m.

## Symptom
More than 200 consignments are waiting in the gateway queue for a consumer.

## Impact
Consignment delivery is behind. Depending on TTL, queued consignments may expire before delivery.

## Diagnose
1. Check that a consumer (bridge / signing nodes) is polling `consignment.get` and ACKing.
2. Look at `rgb_gateway_consignment_nacked`: a high NACK count means the consumer rejects entries and they stay queued.
3. Check gateway rate limits and logs for rejected requests.
4. Check the queue TTL relative to the drain rate.

## Remediate
- Restore the consumer; the queue drains oldest-first.
- If the consumer rejects entries, fix validation (see `RgbxGatewayNackAnomaly`) rather than deleting the queue.
- Increase queue capacity only after confirming the drain path is healthy.

## Escalate
Bridge on-call and the consumer owner.
