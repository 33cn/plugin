# RGB consignment gateway

An HTTP JSON-RPC transport server implementing [RGB HTTP JSON-RPC protocol
v0.2](https://github.com/RGB-Tools/rgb-http-json-rpc/tree/ed5de7627cb4). It lets
standard RGB wallets exchange consignments through a public endpoint.

The gateway is transport-only: it holds no keys, performs no RGB validation,
talks to no chain, and treats consignment bytes as opaque. Clients remain
responsible for validating consignments and broadcasting transactions.

## Protocol

- Endpoint: `POST <path>` (default `/0.2/json-rpc`), one JSON-RPC 2.0 call per
  request.
- `Content-Type: application/json` for ordinary calls.
- `Content-Type: multipart/form-data` for uploads; the file is the `file` part.
  Request fields may be sent as `method`, `jsonrpc`, `id`, `params` (a JSON
  object or a JSON-encoded string), or as flattened `params[key]` fields.
- Batch requests are rejected with `-32600`.

| Method | Behaviour |
| --- | --- |
| `server.info` | Returns `protocol_version: "0.2"`, the server version, uptime in seconds and `chain_title` (the configured chain title; the bridge compares it at startup). |
| `consignment.post` | Stores the uploaded bytes. First upload returns `true`; the identical file returns `false`; a different file for an existing `(recipient_id, txid)` returns `-101`; a different `txid` is queued under the same `recipient_id`. |
| `consignment.get` | Returns the oldest not-yet-ACKed consignment for the recipient as `{consignment, txid, vout?}` (base64); `-400` if none. Several consignments may share one `recipient_id` (address-based invoices do); they are delivered in order. A positive ACK consumes the one returned; a NACK keeps it queued but defers it behind entries that were never rejected, because a NACK may come from a stale consumer that was not the intended recipient. |
| `ack.post` | Records an ACK/NACK. First post returns `true`; the same value returns `false`; a different value returns `-100`; no consignment returns `-300`. When `txid` is omitted, the target is the consignment `consignment.get` would return. A NACK is not final: it can later be changed to a positive ACK; changing a positive ACK back is a conflict. For a `recipient_id` issued by a bridge deposit invoice on this gateway, `ack.post` requires the bridge bearer token (`-bridge-token`) unless the targeted consignment was itself posted with valid bridge credentials (a bridge-delivered withdrawal consignment sharing the same `recipient_id`); the payer only needs `consignment.post`. |
| `ack.get` | Returns `true`, `false`, or `null` (no ACK yet); `-400` if the consignment is absent. |
| `media.post`, `media.get` | Not implemented: returns `-32601`. No media storage is provided. |

## Deposit requests

Besides the standard transport the gateway brokers signed deposit requests, so the bridge never
has to listen for inbound traffic. This API is outside the RGB v0.2 protocol.

| Endpoint | Auth | Behaviour |
| --- | --- | --- |
| `POST /deposit/requests` | public | Accepts `{request_id, chain33_addr, asset_symbol, amount, timestamp, pubkey, signature}`, verifies the signature over the canonical message (chain title, request id, address, asset, amount, timestamp) and stores it idempotently by `request_id`. |
| `GET /deposit/requests/{id}` | public | Returns the request; once the bridge has created it, `status` is `invoiced` and `invoice` / `receive_id` / `recipient_id` are filled in. |
| `GET /deposit/requests/{id}/status` | public | Convenience view: the stored status (`pending` / `invoiced`) upgraded to `minted` or `rejected` when the ledger holds the newest matching `deposit.minted` / `deposit.rejected` event for that `request_id`. Adds `btc_txid`, `amount` (minted) or `reason` (rejected). Chain balance and withdraw-status remain authoritative. |
| `GET /bridge/deposit/requests/stream` | bearer | Server-Sent Events stream (one `data:` JSON event per pending request). Replays every request that has no invoice yet on connect, then pushes new ones; `: ping` comments keep the connection alive. |
| `POST /bridge/deposit/invoices` | bearer | Attaches `{request_id, invoice, receive_id, recipient_id}` to the request. A different invoice for an already-invoiced request is a `409`. |

The bridge authenticates `/bridge/*` with `-bridge-token`. When the gateway terminates TLS with
`-client-ca`, those endpoints additionally require a verified client certificate (mTLS); the token
is still checked. `-chain-title` is required for the deposit API: it is part of the signed message
and must equal the bridge's chain title, which is also the rgbx executor's
`guardianParachainTitle` (the parachain title, not the title of the chain hosting the contract).

## Bridge event ledger

The bridge posts audit facts the chain does not carry directly (withdrawal-to-consignment
mapping, BTC miner fees the bridge paid, sweep funding) to an append-only ledger. The gateway
mirrors them; it is not the authoritative ledger and never feeds them back into protocol
decisions.

| Endpoint | Auth | Behaviour |
| --- | --- | --- |
| `POST /bridge/events` | bearer | Accepts `{id, type, payload}`. `id` is the bridge's idempotency key: posting the same id again returns the stored sequence and does not create a second row. `payload` must be a JSON object. |
| `GET /bridge/events?cursor=N&limit=M` (also `/bridge/events/query`) | bearer | Returns `{events, next_cursor, has_more}` with events whose `seq` is greater than `cursor`, oldest first. `limit` defaults to 200 and is capped at 1000. A read-only `--events-token` may call this endpoint; it cannot append. |

Accepted event types: `deposit.settled`, `deposit.minted`, `deposit.rejected`,
`withdraw.locked`, `withdraw.broadcast`, `withdraw.consignment`, `withdraw.settled`,
`withdraw.unlocked`, `withdraw.bumped`, `sweep.completed`, `treasury.snapshot`.

Events are stored in `<data-dir>/bridge-events/events.jsonl` and retained for
`--events-retention` (default 90 days). Pruning rewrites the file atomically; sequence numbers
are never reused, so a statistics backend's cursor stays valid across pruning.

Protocol errors use the JSON-RPC error object and the v0.2 codes:

| Code | Meaning |
| --- | --- |
| `-100` | Cannot change ACK |
| `-101` | Cannot change uploaded file |
| `-200` | Invalid ACK |
| `-202` | Invalid recipient ID |
| `-203` | Invalid TXID |
| `-204` | Invalid vout |
| `-300` | Missing ACK (also: no consignment for `ack.post`) |
| `-302` | Missing recipient ID |
| `-303` | Missing file |
| `-304` | Missing TXID |
| `-400` | Consignment file not found |

Bridge consumer note: when the bridge's sidecar reports `FAILED_PRECONDITION` (a consignment that
does not settle that receive), the bridge posts a NACK for that txid so the entry is deferred
behind fresh entries; it does not write a final ACK on the stale receive, which keeps polling.

Validation rules:

- `recipient_id` is a non-empty string of at most 256 bytes.
- `txid` is exactly 64 hexadecimal characters.
- `vout`, when present, is a non-negative JSON integer.
- The file must be non-empty and no larger than `--max-size`.

Requests that exceed the size limit return HTTP `413` with a `-32600` error
body. Rate-limited requests return HTTP `429`.

## Bridge metrics

The gateway aggregates runtime snapshots that bridge nodes push voluntarily. It is a read
mirror: the bridge never exposes an inbound port, and the gateway never feeds metrics back into
protocol decisions.

| Endpoint | Auth | Behaviour |
| --- | --- | --- |
| `POST /bridge/metrics` | bearer (`--bridge-token`) | Stores the latest snapshot for `node_id` and answers `{"accepted":true,"node_id":"..."}`. The body must be a JSON object of at most 64 KiB; `node_id` is 1..128 bytes. |
| `GET /bridge/metrics/latest` | bridge token or read-only `--events-token` (GET only) | Returns `{"nodes":[{...snapshot, "received_at":...}], "count":N}`, one entry per node, sorted by `node_id`. `received_at` is the gateway's Unix receive time. |
| `GET /metrics` | none | Prometheus text exposition (`text/plain; version=0.0.4`) of the aggregated view plus gateway counters. |

Snapshot contract (posted by the bridge every `gatewayMetricsInterval`, default 30s):

```json
{
  "node_id": "user.p.rgbx./host/rank-0",
  "timestamp": 1710000000,
  "uptime_seconds": 123,
  "chain": {"title": "user.p.rgbx.", "height": 0, "btc_header_tip": 0},
  "sidecar": {"reachable": true},
  "breaker": {"tripped": false, "reason": ""},
  "counters": {"deposit.settled": 0, "deposit.minted": 0, "deposit.rejected": 0,
               "withdraw.locked": 0, "withdraw.broadcast": 0, "withdraw.consignment": 0,
               "withdraw.settled": 0, "withdraw.unlocked": 0, "withdraw.bumped": 0,
               "sweep.completed": 0, "payout_mismatch": 0},
  "gauges": {"outbox_pending": 0}
}
```

Counters are **process-lifetime totals**: they reset to zero when the bridge restarts. Chain
heights are best-effort and become `0` when the bridge cannot read them. `outbox_pending` is the
number of audit events still queued for delivery.

Exposed series:

| Metric | Type | Meaning |
| --- | --- | --- |
| `rgbx_bridge_up{node}` | gauge | `1` when the latest snapshot is at most 120 seconds old, else `0`. |
| `rgbx_bridge_snapshot_age_seconds{node}` | gauge | Seconds since the gateway received the snapshot. |
| `rgbx_bridge_uptime_seconds{node}` | gauge | Bridge process/adapter uptime. |
| `rgbx_bridge_chain_height{node}`, `rgbx_bridge_btc_header_tip{node}` | gauge | Heights reported by the bridge (`0` when unavailable). |
| `rgbx_bridge_breaker_tripped{node}` | gauge | `1` when the withdrawal breaker is open. |
| `rgbx_bridge_sidecar_reachable{node}` | gauge | `1` when the bridge has an established sidecar connection. |
| `rgbx_bridge_events_total{node,type}` | counter | Events recorded by the bridge since process start. |
| `rgbx_bridge_outbox_pending{node}` | gauge | Undelivered audit events in the bridge's local outbox. |
| `rgb_gateway_events_retained`, `rgb_gateway_event_last_seq` | gauge / gauge | Retained audit-ledger size and highest sequence. |
| `rgb_gateway_uptime_seconds`, `rgb_gateway_data_dir_writable` | gauge | Gateway process state. |

Scraping advice:

- Scrape `GET /metrics` from the operations network only. The endpoint is unauthenticated by
  design; the gateway by default listens on loopback, and a reverse proxy should restrict or
  front it.
- Snapshots live in memory only. A gateway restart clears them; `rgbx_bridge_up` returns to `1`
  after the next push (at most one interval).
- The bridge stops pushing when `gatewayMetricsInterval` is `0s` or negative, or when
  `transportGateway`/`gatewayToken` are not configured. The bridge's own view is then absent,
  while the gateway's `rgb_gateway_*` series remain available.

## Health check

`GET /healthz` is unauthenticated and reports whether the process can serve its parts:

```json
{"status":"ok","deposit_api":true,"events":true,"metrics":true,"data_dir_writable":true}
```

- `deposit_api`: the deposit/bridge API is configured (`--chain-title` and `--bridge-token`).
- `events`: the event ledger is open.
- `metrics`: at least one bridge snapshot has arrived since this gateway started. It is `false`
  until the first push; it does not affect the status code.
- `data_dir_writable`: a probe file can be created and removed under `--data-dir`.

The response is `200` when `status` is `ok`, and `503` with `status: "degraded"` when the data
directory is not writable. No paths, tokens or counts are exposed.

## Incompatibility with protocol 1.0

This server implements **protocol 0.2 only**. It is not compatible with RGB
HTTP JSON-RPC 1.0: the method set, parameters, ACK authentication, sender
proxy, transfer IDs and encryption all differ. A 1.0 wallet cannot use this
endpoint, and no 0.2 data is migrated by an upgrade.

## Build and run

```sh
go build ./plugin/dapp/lightclient/rpc/lightclient/neutrino/cmd/rgb-consignment-gateway
./rgb-consignment-gateway \
  --listen 127.0.0.1:8080 \
  --data-dir /var/lib/rgb-consignment-gateway
```

The effective configuration is printed at startup.

## Configuration

Every option can be set by flag or environment variable. Flags take precedence.

| Flag | Environment | Default | Meaning |
| --- | --- | --- | --- |
| `--listen` | `RGB_GATEWAY_LISTEN` | `127.0.0.1:8080` | TCP listen address. Bind to loopback unless a reverse proxy fronts the service. |
| `--data-dir` | `RGB_GATEWAY_DATA_DIR` | `rgb-consignment-data` | Directory for blobs, index records and temporary files. Created with mode `0700`. |
| `--path` | `RGB_GATEWAY_PATH` | `/0.2/json-rpc` | HTTP path of the endpoint. Must start with `/`. |
| `--max-size` | `RGB_GATEWAY_MAX_SIZE` | `16777216` (16 MiB) | Maximum consignment size in bytes. |
| `--ttl` | `RGB_GATEWAY_TTL` | `168h` (7 days) | Consignment retention. Expired entries are removed on startup and periodically afterwards. |
| `--rate-limit` | `RGB_GATEWAY_RATE_LIMIT` | `60` | Requests per client IP per minute. `0` disables limiting. |
| `--trust-proxy` | `RGB_GATEWAY_TRUST_PROXY` | `false` | Take the client IP from `X-Forwarded-For`/`X-Real-IP`. Enable only when a trusted reverse proxy sets these headers. |
| `--chain-title` | `RGB_GATEWAY_CHAIN_TITLE` | empty | Chain title signed into deposit requests. Empty disables the deposit and bridge APIs. |
| `--bridge-token` | `RGB_GATEWAY_BRIDGE_TOKEN` | empty | Bearer token for `/bridge/*`. Must be at least 16 characters and configured together with `--chain-title`. |
| `--tls-cert` / `--tls-key` | `RGB_GATEWAY_TLS_CERT` / `RGB_GATEWAY_TLS_KEY` | empty | Serve TLS directly. Empty serves plain HTTP (put it behind a TLS-terminating proxy instead). |
| `--client-ca` | `RGB_GATEWAY_CLIENT_CA` | empty | CA bundle for client certificates. When set, `/bridge/*` requires mTLS in addition to the token. Requires `--tls-cert`. |
| `--events-token` | `RGB_GATEWAY_EVENTS_TOKEN` | empty | Optional read-only token for `GET /bridge/events*` (audit/statistics backends). Must be at least 16 characters and differ from `--bridge-token`; POST with it returns `403`. |
| `--events-retention` | `RGB_GATEWAY_EVENTS_RETENTION` | `2160h` (90 days) | How long bridge ledger events are kept. |

Durations use Go syntax (`168h`, `30m`); sizes are plain bytes.

## Deployment

The gateway can terminate TLS itself (`--tls-cert` / `--tls-key`), or run behind a reverse proxy
(nginx, Caddy, HAProxy) that forwards to the configured loopback address. Publish only the HTTPS
listener. Example nginx location:

```nginx
location /0.2/json-rpc {
    proxy_pass http://127.0.0.1:8080;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Real-IP $remote_addr;
    client_max_body_size 20m;
}
```

If the proxy sets those headers, start the gateway with `--trust-proxy`.
Without it, all proxied requests share the proxy's address for rate limiting.
The reverse proxy should also cap request bodies and concurrent connections;
the gateway limits each file to `--max-size` but buffers that file in memory.

The server handles `SIGINT`/`SIGTERM` with a graceful shutdown.

## Storage and retention

- Consignment bytes are stored once, addressed by their SHA-256 under
  `<data-dir>/blobs/`.
- `<data-dir>/index/<sha256(recipient_id + "\x00" + txid)>.json` holds one
  consignment's index record: recipient ID, `txid`, optional `vout`, blob hash,
  creation time and ACK state. One index file exists per `(recipient_id, txid)`.
- Files are written to `<data-dir>/tmp/`, fsynced, renamed into place, and the
  containing directory is fsynced. A crash leaves either the old state or the
  complete new state.
- Entries older than `--ttl` are ignored immediately and deleted by cleanup,
  which runs once at startup and then every `min(ttl/4, 1h)` (at least 1s).
  ACKs are deleted with their entry; blobs not referenced by any live entry
  are removed.
- The store is rebuilt from the index at startup, so restarts preserve
  consignments, ACK state and idempotency.
- A recipient ID may hold several consignments (address-based invoices share one).
  Each `(recipient_id, txid)` entry is immutable: a different file is rejected,
  and a positive ACK cannot be changed back to a NACK. A NACK may later become a
  positive ACK. After its TTL expires, an entry can be reused.

## Privacy and security

- No authentication: the protocol has none. Protection comes from per-IP rate
  limiting, the file size limit and the retention TTL.
- Consignment bytes are never logged. Access logs contain the method, the
  first eight characters of `recipient_id` (the rest is masked), the result and
  the duration. `txid` is not logged; when it is, remember that it is public
  chain data.
- The gateway does not inspect or validate consignment contents and does not
  publish them anywhere.
- Files are kept for at most `--ttl` and then deleted; deployments subject to
  data-protection rules should set a TTL that matches their retention policy.

## Tests

```sh
gofmt -l ./plugin/dapp/lightclient/rpc/lightclient/neutrino/cmd/rgb-consignment-gateway
go vet ./plugin/dapp/lightclient/rpc/lightclient/neutrino/cmd/rgb-consignment-gateway
go test -count=1 ./plugin/dapp/lightclient/rpc/lightclient/neutrino/cmd/rgb-consignment-gateway
```

The suite covers idempotent and conflicting uploads, get round-trips, the three
ACK states and their error codes, parameter validation, size limits, rate
limiting (including trusted-proxy mode), TTL expiry and cleanup, restart
recovery, content-addressed deduplication, batch rejection and log masking.
