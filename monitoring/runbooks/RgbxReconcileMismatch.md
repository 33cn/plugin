# RgbxReconcileMismatch

Alert: `sum(rgbx_reconcile_diff_count) > 0` for 10m.

## Symptom
At least one comparison between chain supply, the sidecar ledger and the on-chain backing is outside tolerance.

## Impact
Potentially insolvent or mis-accounted. Until explained, do not assume the bridge can honor every withdrawal.

## Diagnose
Run the reconcile job with output and inspect each failed check:

```
rgbx-reconcile -asset RGB20_USDT -json \
  -chain33-rpc ... -sidecar-grpc ... -gateway-url ... -gateway-token ...
```

Liability checks are coverage checks (`relation=lte`): the backing may exceed the liability (normal float) but must never fall below it. `sidecar_vs_seals` is an equality (`relation=eq`).

- `chain_supply_vs_sidecar`: the sidecar balance (settled + pending) no longer covers chain outstanding minus pending withdrawals.
- `sidecar_vs_seals`: the sidecar's own balance and its seals disagree (ledger corruption, not float).
- `chain_supply_vs_minted_seals`: minted seals no longer cover chain outstanding minus pending withdrawals.
- `asset_total_vs_minted`: the asset record's issued total differs from the operation ledger.
- `chain_supply_vs_btc_float`: the main pool no longer covers wrapped BTC minus pending withdrawals.

Cross-check with `Query_GetOperationSupply`, `ListSeals`, and the gateway event ledger.

## Remediate
- Stop new withdrawals if the bridge is short.
- Identify whether the difference is work in flight (pending withdrawals, pending mints) or a real loss.
- Never adjust the chain ledger to match a sidecar view; the chain is authoritative.

## Escalate
Bridge on-call, treasury, and the sidecar owner. Preserve logs and the JSON report.
