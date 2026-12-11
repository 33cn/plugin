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

- `chain_supply_vs_sidecar`: chain outstanding minus pending withdrawals differs from the sidecar's settled balance.
- `sidecar_vs_seals`: the sidecar's balance is not fully backed by its seals.
- `chain_supply_vs_minted_seals`: minted supply is not backed by minted seals.
- `asset_total_vs_minted`: the asset record's issued total differs from the operation ledger.
- `chain_supply_vs_btc_float`: wrapped BTC is not backed by the main pool.

Cross-check with `Query_GetOperationSupply`, `ListSeals`, and the gateway event ledger.

## Remediate
- Stop new withdrawals if the bridge is short.
- Identify whether the difference is work in flight (pending withdrawals, pending mints) or a real loss.
- Never adjust the chain ledger to match a sidecar view; the chain is authoritative.

## Escalate
Bridge on-call, treasury, and the sidecar owner. Preserve logs and the JSON report.
