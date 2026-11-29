#!/usr/bin/env bash
# Run the Grock gateway from the dist binary with the production defaults.
# Extra arguments are passed through to grock-gateway, e.g.
#   ./run-gateway.sh --token my-secret
set -euo pipefail

if [ -f /etc/profile.d/proxy.sh ]; then
  # shellcheck disable=SC1091
  . /etc/profile.d/proxy.sh
fi

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BIN="$ROOT/dist/grock-gateway"
mkdir -p "$ROOT/data"

if [ ! -x "$BIN" ]; then
  echo "grock-gateway not found at $BIN (run scripts/build-all.sh first)" >&2
  exit 1
fi

exec "$BIN" \
  --addr 0.0.0.0:8787 \
  --data-dir "$ROOT/data" \
  --allowed-root /root \
  --apk-path "$ROOT/dist/grock-android.apk" \
  --agy-sandbox=false \
  "$@"
