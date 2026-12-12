# RgbxReconcileStale

Alert: `absent(rgbx_reconcile_last_run_timestamp_seconds) or time() - max(rgbx_reconcile_last_run_timestamp_seconds) > 93600` for 30m.

## Symptom
The reconcile job has not pushed a result for more than 26 hours (or never has). Solvency is currently unverified.

## Impact
No fresh three-way check. A silent mismatch could go unnoticed.

## Diagnose
1. Check the scheduler (cron / systemd timer) and its logs.
2. Run the job manually with the production flags and check the exit code:
   - `0` healthy, `1` mismatch, `2` source error.
3. Check Pushgateway reachability and the `-metrics-push` URL.
4. Check chain33 / sidecar / gateway credentials and timeouts.

## Remediate
- Fix the schedule or flags and run once manually.
- If a source is down, fix it; do not disable the job to silence the alert.
- Confirm `rgbx_reconcile_last_run_timestamp_seconds` updates.

## Escalate
Bridge on-call.
