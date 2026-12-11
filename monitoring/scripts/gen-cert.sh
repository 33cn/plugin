#!/usr/bin/env bash
# gen-cert.sh — create the self-signed TLS certificate Grafana serves over HTTPS.
#
# Usage:
#   ./scripts/gen-cert.sh [CN]
#
# Writes grafana/certs/server.crt and grafana/certs/server.key. For a real deployment,
# replace these with a certificate issued by your CA (same paths).
set -euo pipefail

dir="$(cd "$(dirname "$0")/.." && pwd)/grafana/certs"
cn="${1:-rgbx-monitoring.local}"
mkdir -p "$dir"

if [[ -f "$dir/server.crt" && -f "$dir/server.key" ]]; then
  echo "certificate already exists in $dir; remove it first to regenerate" >&2
  exit 1
fi

openssl req -x509 -nodes -newkey rsa:2048 -days 825 \
  -keyout "$dir/server.key" -out "$dir/server.crt" \
  -subj "/CN=$cn" \
  -addext "subjectAltName=DNS:$cn,IP:127.0.0.1"

chmod 600 "$dir/server.key"
echo "wrote $dir/server.crt and $dir/server.key (CN=$cn)"
