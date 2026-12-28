# h8c-webchat

Standalone, headless browser WebChat capture sidecar for **[`Hebi8/hebi8XC`](https://github.com/Hebi8/hebi8XC) (`h8c`)**, and optional external plugin managed by **`Spine.app`** (**[`Hebi8/hebi8-spine`](https://github.com/Hebi8/hebi8-spine)**).

`h8c-webchat` pairs a zero-window MV3 browser extension (Chrome / Chromium / Safari) with a pure-Go (`CGO_ENABLED=0`) loopback daemon on `127.0.0.1:17890`. It captures ChatGPT, Claude, and Gemini web conversations (including background tasks and subagent trees) into a local SQLite staging store (`webchat.db`) and pushes transcripts directly into local `h8c`'s Unix `control.sock` (`POST /v1/sessions/webchat`).

When `h8s` (`hebi8-spine`) is also installed locally, `h8c-webchat` exposes an optional `GET /api/v1/spine/open` hook so the browser opening capsule can render `<spine_context>` seamlessly; if `h8s` is absent, capture continues normally and the hook returns an empty payload without error.

## Ecosystem & Companion Layers

- **[`Hebi8/hebi8XC`](https://github.com/Hebi8/hebi8XC) (`h8c`)**: Zero-server multi-node raw transcript archive & search mesh (`control.sock`). `h8c-webchat` feeds browser conversations directly into `h8c` as `webchat:<provider>:<conv_id>` sessions.
- **[`Hebi8/h8c-webchat`](https://github.com/Hebi8/h8c-webchat) (`h8c-webchat`)**: This repository — zero-UI loopback capture daemon + embedded MV3 browser extension.
- **[`Hebi8/hebi8-spine`](https://github.com/Hebi8/hebi8-spine) (`h8s` & `Spine.app`)**: Upper universal subject & continuity layer (`h8s` CLI/MCP) and unified macOS desktop workbench (`Spine.app`) that reads raw transcripts from `h8c` and can install, start, pair, and pull `h8c-webchat` as an optional external plugin.

## Architecture

- **`cmd/h8c-webchat`**: CLI for running the loopback daemon, managing the macOS LaunchAgent (`io.github.hebi8.h8c-webchat`), checking live/offline status, issuing one-click browser pairing tickets, and triggering background pulls.
- **`internal/daemon`**: Strict `127.0.0.1:17890` HTTP + WebSocket / Safari HTTP long-poll server with bearer/session authentication, origin/CSRF guards, direct `h8c` `control.sock` ingestion, and optional `h8s open` CLI hook.
- **`internal/store`**: Pure-Go SQLite staging database (`webchat.db`) for accounts, sync cursors, extension installs, subsession queue, and triage state.
- **`internal/h8c`**: Unix-socket HTTP client for `h8c` (`GET /v1/status`, `POST /v1/sessions/webchat`, `POST /v1/sessions/forget`).
- **`internal/browsers`**: Zero-TCC macOS browser discovery reading only `/Applications` and `~/Applications` `Info.plist`.
- **`extension/`**: Embedded zero-window MV3 browser extension for Gemini, ChatGPT, and Claude (materialized automatically into the managed unpacked extension directory).

## CLI Quickstart

```sh
# Build the pure-Go binary
CGO_ENABLED=0 go build -o bin/h8c-webchat ./cmd/h8c-webchat

# Check version
h8c-webchat version [--json]

# Run the loopback capture daemon in the foreground
h8c-webchat daemon [--listen 127.0.0.1:17890]

# Or install & manage the macOS LaunchAgent (io.github.hebi8.h8c-webchat)
h8c-webchat service install [--listen 127.0.0.1:17890] [--json]
h8c-webchat service status [--json]
h8c-webchat service stop [--json]
h8c-webchat service start [--json]
h8c-webchat service uninstall [--json]

# Inspect daemon, h8c socket, discovered browsers, paired extensions, and cursors
h8c-webchat status [--json]

# Extract unpacked extension and open one-click pairing in browser
h8c-webchat pair [--browser chrome] [--no-open] [--json]

# Trigger immediate background sync pull across paired extension workers
h8c-webchat pull [--provider gemini|chatgpt|claude] [--json]
```

## Browser Extension Setup

1. Start the daemon (`h8c-webchat daemon` or `h8c-webchat service install`). On startup (and on `h8c-webchat pair`), the unpacked MV3 extension is synced to `~/Applications/H8CWebChatExtension` on macOS (preserving `~/Applications/SpineWebChatExtension` if already present) or `~/.local/share/h8c-webchat/extension` on Linux.
2. Open your Chromium browser's extensions page (e.g., `chrome://extensions`), enable **Developer mode**, click **Load unpacked**, and select the managed extension directory.
3. Run `h8c-webchat pair --browser chrome` to complete one-click loopback pairing (or paste the token from `h8c-webchat daemon --print-token` into the extension popup).

## Data Paths & Seamless Upgrade Compatibility

By default, `h8c-webchat` stores configuration and state under standard XDG directories:

- Config / pairing token: `~/.config/h8c-webchat/pairing.token`
- SQLite database & logs: `~/.local/share/h8c-webchat/webchat.db`
- Unpacked extension (macOS): `~/Applications/H8CWebChatExtension`

If legacy `~/.config/spine-webchat`, `~/.local/share/spine-webchat`, or `~/Applications/SpineWebChatExtension` directories already exist on disk and the new `h8c-webchat` path does not, `h8c-webchat` transparently reuses the existing paths and `127.0.0.1:17890` listener so already-paired Chrome and Safari extensions continue working without re-pairing.

## Documentation

- [FOCUS.md](FOCUS.md) — Scope, active priorities, invariants, and non-goals.
- [docs/README.md](docs/README.md) — Architecture, wire contracts, SQLite schema, and contributor guide index.

## Development & Verification

```sh
make check
```

Runs the privacy gate (worktree, staged index, and full git history), test-health and file-size ratchets, `gofmt`, `CGO_ENABLED=0 go vet ./...`, `CGO_ENABLED=0 go build ./...`, Go unit and race tests, and Node extension tests (`node --test extension/test/*.test.mjs`). Run `make check-attribution` to verify commit attribution hygiene.

## License

Apache License 2.0 — see [LICENSE](LICENSE).
