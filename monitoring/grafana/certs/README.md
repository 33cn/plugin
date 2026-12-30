# Grafana TLS certificates

`gen-cert.sh` writes `server.crt` and `server.key` here. Both are git-ignored.

Generate a self-signed pair for local use:

```bash
../scripts/gen-cert.sh
```

For a real deployment, replace them with a certificate issued by your CA (same file names).
Grafana mounts this directory read-only at `/etc/grafana/certs`.
