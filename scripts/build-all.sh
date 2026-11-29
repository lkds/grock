#!/usr/bin/env bash
# Build everything Grock needs into /root/grock/dist:
#   1. run the full Go test suite
#   2. build a static (CGO_ENABLED=0) grock-gateway binary with the PWA embedded
#   3. build + verify the signed Android release APK
set -euo pipefail

if [ -f /etc/profile.d/proxy.sh ]; then
  # shellcheck disable=SC1091
  . /etc/profile.d/proxy.sh
fi
export GOPROXY="https://goproxy.cn,direct"
export ANDROID_HOME="/opt/android-sdk"

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DIST="$ROOT/dist"
mkdir -p "$DIST"

log() { printf '\n\033[1;36m[build-all]\033[0m %s\n' "$*"; }

log "go test ./..."
( cd "$ROOT/gateway" && go test ./... )

log "build gateway (CGO disabled)"
( cd "$ROOT/gateway" && CGO_ENABLED=0 go build -trimpath -o "$DIST/grock-gateway" ./cmd/grock-gateway )
[ -x "$DIST/grock-gateway" ] || { echo "gateway binary missing" >&2; exit 1; }

log "gradle assembleRelease --no-daemon"
( cd "$ROOT/android" && gradle assembleRelease --no-daemon )

APK_SRC="$(find "$ROOT/android/app/build/outputs/apk/release" -maxdepth 1 -type f -name '*.apk' | head -n 1)"
[ -n "$APK_SRC" ] || { echo "no release APK produced under app/build/outputs/apk/release" >&2; exit 1; }
cp -f "$APK_SRC" "$DIST/grock-android.apk"
[ -s "$DIST/grock-android.apk" ] || { echo "dist APK is empty" >&2; exit 1; }

APKSIGNER="$(ls -1 "$ANDROID_HOME"/build-tools/*/apksigner 2>/dev/null | sort -V | tail -n 1 || true)"
if [ -n "$APKSIGNER" ]; then
  log "verify APK signature"
  "$APKSIGNER" verify --print-certs "$DIST/grock-android.apk" >/dev/null
else
  log "apksigner not found; verifying APK zip integrity"
  unzip -tq "$DIST/grock-android.apk" >/dev/null
fi

log "done"
ls -lh "$DIST/grock-gateway" "$DIST/grock-android.apk"
