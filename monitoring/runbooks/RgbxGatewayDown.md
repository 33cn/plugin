# RgbxGatewayDown

Alert: `up{job="rgb-consignment-gateway"} == 0 or absent(rgb_gateway_uptime_seconds)` for 3m.

## Symptom
Prometheus cannot scrape the consignment gateway, or the gateway stopped exposing its runtime metrics.

## Impact
Consignment delivery, deposit-request streaming and the bridge metric aggregation are unavailable. Users cannot receive RGB consignments through the gateway.

## Diagnose
1. Check the gateway process and its listen port.
2. Fetch `/healthz` directly.
3. Check the gateway data directory is writable and has free space (`rgb_gateway_data_dir_writable`).
4. Verify the Prometheus target address in `prometheus/prometheus.yml` still matches the deployment.

## Remediate
- Restart the gateway if the process is down.
- Free disk space or fix permissions if the data directory is not writable.
- Fix the scrape target after an intentional move.

## Escalate
Bridge on-call.
