# AGENTS.md

Repository instructions for agents and contributors working in `Hebi8/h8c-webchat`.

Read [FOCUS.md](FOCUS.md) first for scope and non-goals, and [docs/README.md](docs/README.md) for the architecture and wire-contract index.

## 3-Repo Companion Seam Table

| Repository | Role & Endpoint | Inbound / Outbound Seam |
| --- | --- | --- |
| **`Hebi8/h8c-webchat`** (this repo) | Headless capture daemon (`http://127.0.0.1:17890`) + embedded MV3 browser extension + macOS Safari extension host (`H8CWebChat.app`) | Receives browser transcript uploads over loopback HTTP (`POST /api/v1/sessions`), coordinates control events over WebSocket / Safari HTTP long-poll, stages in `webchat.db`, publishes signed/notarized `H8CWebChat.app` (`H8CWebChatExtension.appex`) for Safari, and pushes canonical snapshots to local `h8c`. |
| **`Hebi8/hebi8XC` (`h8c`)** | Multi-node raw transcript archive & search mesh (local Unix `control.sock`) | Consumes `POST /v1/sessions/webchat` (`webchat:<provider>:<conv_id>`), handles `POST /v1/sessions/forget`, and reports node identity via `GET /v1/status`. |
| **`Hebi8/hebi8-spine` (`h8s` & `Spine.app`)** | Continuity CLI/MCP (`h8s`) and macOS desktop workbench (`Spine.app`, `http://127.0.0.1:17880`) | Optional: `h8c-webchat` calls `h8s open --format json` for `GET /api/v1/spine/open` and reads `web_accounts` overrides in memory from `~/.config/hebi8-spine/config.json`. `Spine.app` installs, starts, pairs, and pulls `h8c-webchat` as an optional external plugin. |

## Commands

Run from repository root:

```sh
make check              # Full gate: privacy, test-health, shell syntax, fmt, vet, build, Go tests (+race), extension tests
make test               # Go tests (CGO_ENABLED=0 + -race) and Node extension tests
make check-privacy      # Scan worktree, staged index, and full git history for leaked paths/tokens/hosts
make check-test-health  # Enforce production/test line ceilings, Go test hygiene, and ratchets
make check-attribution  # Verify commit metadata and trailers contain no AI assistant attribution
```

## Canonical Primitives & Module Map

- **`cmd/h8c-webchat/`**: CLI entrypoint (`version`, `daemon`/`serve`, `service`, `status`, `pair`, `pull`) and macOS LaunchAgent management (`io.github.hebi8.h8c-webchat`).
- **`internal/daemon/`**: Strict `127.0.0.1:17890` HTTP server, WebSocket hub (`ws.go`, `ws_hub.go`), Safari HTTP long-poll (`POST /api/v1/ext/poll`), auth/CSRF guards (`auth.go`), session/account/triage/browser handlers, and optional `h8s open` hook (`h8s_hook.go`).
- **`internal/store/`**: Pure-Go SQLite (`modernc.org/sqlite`) staging database (`webchat.db`) for `web_accounts`, `sessions`, `messages` + `messages_fts`, `subsession_queue`, `sync_cursors`, `session_tokens`, and `extension_installs`.
- **`internal/h8c/`**: Pure-Go Unix-socket HTTP client for `h8c` `control.sock` (`Status`, `IngestWebchat`, `Forget`) and injective `webchat:<provider>:<conv_id>` key formatting (`keys.go`, `types.go`).
- **`internal/browsers/`**: Zero-TCC macOS browser and `H8CWebChat.app` Safari `.appex` discovery reading only `/Applications` and `~/Applications` `Info.plist`, plus best-effort LaunchServices/PlugInKit registration (`safari.go`).
- **`scripts/package-macos-safari-app.sh`**: Builds, inside-out Developer-ID signs, optionally notarizes/staples, and archives the headless macOS `H8CWebChat.app` host embedding `H8CWebChatExtension.appex` (`H8CWebChat-<TAG>-darwin-<GOARCH>.zip`).
- **`internal/config/`**: XDG path resolution, transparent legacy `spine-webchat` / `spine-client` fallback, `h8c` socket discovery, and atomic `0600` pairing token creation (`EnsureToken`).
- **`internal/transcript/`**: Sanitized conversation/message/call/artifact wire model and strict identifier validation (`Normalize`).
- **`internal/buildinfo/`**: Stamped release version and commit metadata reader.
- **`extension/`**: Embedded zero-window MV3 browser extension (`embed.go` materializes to managed unpacked dir; `background/` fetchers, parsers, scheduler, WS/long-poll client; `content/` provider hooks & one-click `pair_bridge.js`; `popup/`).

## Engineering, Security & Privacy Rules

- **Pure Go (`CGO_ENABLED=0`)**: All production builds and standard Go tests must succeed with `CGO_ENABLED=0`. Keep SQLite pure-Go (`modernc.org/sqlite`).
- **Loopback & CSRF Invariants**: Never relax `VerifyLoopbackListen` (`127.0.0.1:PORT`), `checkRequestOrigin` (`Host`, `Origin`, `Sec-Fetch-Site`), constant-time token checks, or `X-Spine-Install-ID` revocation enforcement. Browser cookies, site session tokens, and raw site headers must never cross from `extension/` into `internal/transcript` or `webchat.db`.
- **Zero-TCC Boundary**: `internal/browsers` must only read `<App>.app/Contents/Info.plist` under `/Applications` and `~/Applications`. Never touch `~/Library/Application Support` or browser profile directories.
- **Depersonalized Public Repo**: Keep all code, docs, tests, fixtures, and commits strictly in English and free of personal usernames, machine names, private IPs, or emails (use placeholders like `alice` and `/Users/alice/...`). Never add AI assistant names in git author/committer fields or `Co-authored-by` trailers.
- **Outcome-Complete Verification**: Run `make check` and `make check-attribution` before committing. Do not `git push` unless explicitly instructed. When a change touches wire contracts, CLI flags, or schema, update `docs/architecture-and-contracts.md` in the same commit.

## Testing Architecture

- **Go unit & integration tests (`*_test.go`)**: Run under both `CGO_ENABLED=0 go test ./...` and `go test -race ./...`. Prefer in-process `httptest` / `net.Listen("tcp", "127.0.0.1:0")` and `t.TempDir()` isolation over real filesystem or timer sleeps.
- **Extension tests (`extension/test/*.test.mjs`)**: Run via `node --test extension/test/*.test.mjs` against real ESM parser/scheduler/transport modules with injected fake `fetch`/`WebSocket`/`storage` boundaries — never scan `.js`/`.mjs` source text with `readFileSync` (reading static `manifest.json` is allowed).
- **Health ratchets (`scripts/check-test-health.sh`)**: Production files `<= 1000` lines, test files `<= 850` lines, Go test functions `<= 220` lines (zero legacy exceptions), no ticket-named tests (`TestB1`, `TestIssue*`), no `t.Parallel()` mixed with `Setenv`/`Unsetenv`/`Chdir`, no `readFileSync` scans of `.js`/`.mjs` sources in `extension/test/` (`manifest.json` allowed), and `0` ceiling on `time.Sleep` (`<= 0`) and raw `net.Listen("unix", ...)` (`<= 0`) in `*_test.go` (use `internal/h8c/h8ctest`).
