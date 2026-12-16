# Grock

Grock is a self-hosted, multi-agent mobile gateway for coding agents. It bridges
ACP (Agent Client Protocol) agents running on a Linux workstation or server to a
mobile-first web app and a lightweight Android shell, so you can drive long-running
coding sessions from a phone.

Supported agents:

- **Antigravity** via `agy acp`
- **Codex CLI**
- **Qoder CLI** via `qodercli --acp`
- **Chat** — direct streaming chat with open-source models deployed on Colab GPUs or third-party OpenAI-compatible APIs (no agent CLI)

## Highlights

- **Multi-agent gateway** — one HTTP/WebSocket API in front of multiple ACP drivers,
  with session creation, resume, cancel, config and model/mode switching.
- **Obsidian Glass mobile PWA** — a dark, glassmorphic single-page app embedded in the
  gateway binary. Installable to the home screen, no separate frontend build step.
- **Android shell** — a dependency-free native WebView app with server settings,
  foreground monitoring and notification deep links.
- **Interactive permission approvals** — agent tool/permission requests surface as
  actionable cards in the UI; approve or deny from the phone.
- **Per-session YOLO mode** — optionally auto-approve every tool request for a single
  session, persisted across reconnects and gateway restarts.
- **Workspace file & Git diff viewer** — browse the allowed workspace, preview text and
  images, and inspect Git status/diffs without leaving the app.
- **Live usage & quota dashboard** — token/usage views plus external provider quota
  snapshots, refreshed live over WebSocket.
- **Durable sessions** — SQLite (pure Go, no CGO) persistence, reconnect replay,
  and stale-approval recovery after restarts.

## Quick start

Requirements: Go 1.26+, and at least one supported agent CLI on `PATH`
(`agy`, `codex`, or `qodercli`).

```bash
git clone <repository-url> grock
cd grock

# Build the gateway (the PWA is embedded).
cd gateway
go build -trimpath -o ../dist/grock-gateway ./cmd/grock-gateway

# Run it. Set a token whenever the port is reachable beyond localhost.
cd ..
GROCK_TOKEN="$(openssl rand -hex 32)" ./dist/grock-gateway \
  --addr 127.0.0.1:8787 \
  --allowed-root "$HOME"
```

Open <http://127.0.0.1:8787> and enter the token when prompted.
The server can also be reached over SSH port-forwarding or a VPN; put a TLS
reverse proxy in front of it if you expose it over the internet.

### Configuration

Flags and environment variables are interchangeable:

| Flag | Environment variable | Default |
| --- | --- | --- |
| `--addr` | `GROCK_ADDR` | `0.0.0.0:8787` |
| `--data-dir` | `GROCK_DATA_DIR` | `/root/grock/data` |
| `--allowed-root` | `GROCK_ALLOWED_ROOT` | `/root` |
| `--token` | `GROCK_TOKEN` | empty (authentication disabled) |
| `--agy-bin` | `GROCK_AGY_BIN` | `agy` |
| `--codex-bin` | `GROCK_CODEX_BIN` | `codex` |
| `--qoder-bin` | `GROCK_QODER_BIN` | `qodercli` |
| `--agy-sandbox` | `GROCK_AGY_SANDBOX` | `false` |
| `--apk-path` | `GROCK_APK_PATH` | `dist/grock-android.apk` |
| `--permission-timeout` | `GROCK_PERMISSION_TIMEOUT` | `10m` |
| `--permission-scan-interval` | `GROCK_PERMISSION_SCAN_INTERVAL` | `15s` |

The default `--data-dir` and `--allowed-root` assume a `/root/grock` install; override
them for your own layout. `--allowed-root` bounds session working directories and
file/attachment access.

## Android app

The `android/` project is a plain Java WebView shell (`minSdk 26`, `targetSdk 34`)
with no AndroidX or third-party runtime dependencies.

```bash
cd android
export GROCK_STORE_PASSWORD='<your-keystore-password>'
export GROCK_KEY_PASSWORD='<your-keystore-password>'
export GROCK_KEY_ALIAS='grock'   # optional, defaults to "grock"
gradle assembleRelease --no-daemon
```

Signing credentials can also be supplied as Gradle properties
(`grock.storePassword`, `grock.keyPassword`, `grock.keyAlias`), for example in
`~/.gradle/gradle.properties`. They are intentionally never committed.

The app defaults to `http://127.0.0.1:8787`. On a phone this is the phone itself, so
open **Settings** in the app and point it at your gateway's LAN/VPN address (or use
`adb reverse tcp:8787 tcp:8787`). The gateway serves the built APK at
`/download/grock.apk` when `--apk-path` points to it.

See [`android/README.md`](android/README.md) for signing, verification and the
`window.GrockNative` bridge details.

## Security notes

Grock spawns real coding agents with the privileges of the gateway process and can
read files under `--allowed-root`. Treat it as remote code execution by design:

- **Always set `--token`** unless the gateway is bound to loopback only. Prefer
  `--addr 127.0.0.1:8787` plus SSH forwarding, a VPN, or a TLS reverse proxy.
- **Run as an unprivileged user** and set `--allowed-root` to the smallest workspace
  tree the agents need. Avoid running the gateway as `root` over a broad root path.
- **Permission approvals are the security boundary.** YOLO mode bypasses them for the
  selected session; enable it only for trusted tasks.
- **The file API blocks known credential files and directories** (SSH/GPG/cloud
  credentials, GitHub CLI `hosts.yml`, gateway env/DB files, and similar). This is a
  defense-in-depth denylist, not a substitute for a restricted allowed root.
- **Protect the data directory.** It holds the SQLite database, session state and
  logs. It is git-ignored; back it up securely and never commit it.
- **Keep secrets in environment variables or Gradle properties**, never in source.
- The Android client uses cleartext HTTP for self-hosted setups; use a TLS-terminating
  proxy or a trusted VPN when traffic leaves your local network.

## Repository layout

```
grock/
├── gateway/              Go HTTP/WebSocket gateway, ACP drivers, embedded PWA
│   ├── cmd/grock-gateway/  entry point and flag wiring
│   ├── internal/acp/       ACP JSON-RPC client
│   ├── internal/driver/    agy, codex and qoder drivers
│   ├── internal/server/    REST + WebSocket handlers, file/git/usage APIs
│   ├── internal/store/     SQLite persistence
│   └── web/                Obsidian Glass PWA (embedded)
├── android/              Native Android WebView shell
├── scripts/              Build, run and systemd helpers
└── *.md                  Design and feature specifications
```

## Development

```bash
cd gateway
go test -race -count=1 ./...
go vet ./...
```

`scripts/build-all.sh` runs the test suite, builds a static `CGO_ENABLED=0` gateway
binary and produces a signed release APK in `dist/`.
