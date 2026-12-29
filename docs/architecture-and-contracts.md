# Architecture and Contracts

This document specifies the live wire contracts, storage schema, state machines, and module boundaries of `Hebi8/h8c-webchat`.

## 1. Daemon HTTP, WebSocket, and Long-Poll Routes

The daemon binds strictly to `127.0.0.1:PORT` (default `127.0.0.1:17890`). Unmatched `/api/*` paths return HTTP `404` JSON; other unmatched paths return `404` JSON noting that `h8c-webchat` is a headless capture daemon.

### Auth & Guard Levels

- **`guardOrigin`**: Enforces `Host` is `127.0.0.1[:PORT]`, blocks `Sec-Fetch-Site: cross-site` unless `Origin` is an allowed extension origin (`chrome-extension://`, `moz-extension://`, `safari-web-extension://`), blocks non-GET/HEAD `same-site` requests with empty `Origin`, and requires any non-empty `Origin` to be an allowed extension origin or `http://<Host>`.
- **`guardAuth`**: Runs `guardOrigin`, validates `Authorization: Bearer <token>` against the static `pairing.token` or a non-expired `swcs_` session token in `session_tokens`, and rejects requests carrying a revoked `X-Spine-Install-ID` with HTTP `401`.
- **`checkStaticPageRequest`**: Enforces `127.0.0.1[:PORT]` `Host` and matching loopback or extension `Origin` (used by `GET /ext/pair` and fallback handler).

### Route Table

| Method & Path | Guard | Purpose |
| --- | --- | --- |
| `GET /api/v1/health` | `guardOrigin` | Returns `{ok, service: "h8c-webchat", version, h8c_online}`. |
| `POST /api/v1/auth/nonce` | `guardAuth` | Issues a 60s single-use bootstrap nonce (`swcn_*`, max 64 in memory). |
| `POST /api/v1/auth/exchange` | `guardOrigin` | Exchanges `{nonce}` or `{token}` (pairing token) for a 30-day `{session_token: "swcs_*", endpoint}`. |
| `POST /api/v1/auth/logout` | `guardAuth` | Revokes the caller's `swcs_` session token and closes matching WS/poll clients. |
| `GET /api/v1/pairing` | `guardAuth` | Returns `{endpoint, token, ws_clients}`. |
| `GET /api/v1/ws` | `checkRequestOrigin` + 5s in-band auth frame | WebSocket control channel for paired extensions and workbenches. |
| `GET /ext/pair` | `checkStaticPageRequest` | Loopback HTML landing page for one-click pairing (`#ticket=swcp_*`), CSP-hardened with `no-store`. |
| `POST /api/v1/ext/pair/exchange` | `guardOrigin` | Exchanges a 180s single-use `swcp_` ticket + `install_id` for `{endpoint, token, install_id, browser_id, browser_label, enabled}`. |
| `POST /api/v1/ext/poll` | `guardOrigin` + bearer auth | HTTP long-poll control transport (max `wait_ms = 25000`, 90s presence lease) returning `{"events":[...]}` for Safari MV3 (used directly) and WebSocket-fallback clients; shares `wsHub` presence and event queues. |
| `GET /api/v1/browsers` | `guardAuth` | Returns `{managed_extension_dir, bundled_version, browsers, installs, safari_extension}` with live `online`/`needs_reload` flags and zero-TCC `H8CWebChat.app` `.appex` status. |
| `POST /api/v1/browsers/action` | `guardAuth` | Executes `reveal_ext` (syncs unpacked dir, optionally reveals in Finder/xdg-open) or `pair` (issues `swcp_` ticket & `pair_url`, optionally launches browser; for `browser_id: "safari"` returns `safari_extension`, best-effort syncs `lsregister -f` + `pluginkit -a`, and opens `H8CWebChat.app` when no Safari extension is online). |
| `PUT /api/v1/browsers/installs` | `guardAuth` | Updates `enabled` or `browser_label` for an `install_id`; pushes `install_state` over WS/long-poll. |
| `DELETE /api/v1/browsers/installs?install_id=...` | `guardAuth` | Marks `install_id` revoked in `extension_installs` and pushes `{"type":"unpair"}` to active clients. |
| `POST /api/v1/browsers/reload` | `guardAuth` | Re-syncs managed extension dir and sends `{"type":"reload_extension"}` to one or all extension installs. |
| `GET / POST /api/v1/spine/open` | `guardAuth` | Optional `<spine_context>` opening capsule hook via local `h8s open` (accepts URL query params and, on `POST`, an optional JSON body up to 64 KiB with `provider`, `account_key`, `scope`, `domain`, `mode`, `tier`, `query`, `preview`); returns empty payload when `h8s` is absent or `inject_mode == "off"`. |
| `GET /api/v1/spine/view` | `guardAuth` | Lightweight popup compatibility status `{ok, service, snapshot_rev: 0, h8c_online}`. |
| `GET /api/v1/h8c/status` | `guardAuth` | Proxies raw JSON from local `h8c` `GET /v1/status`. |
| `POST /api/v1/h8c/forget` | `guardAuth` | Forwards `{node, key}` to `h8c` `POST /v1/sessions/forget`; marks matching local session `purged_410` if targeting the local `h8c` node. |
| `GET /api/v1/accounts` | `guardAuth` | Lists local `web_accounts` merged in memory with optional `~/.config/hebi8-spine/config.json` `web_accounts` overrides. |
| `PUT /api/v1/accounts` | `guardAuth` | Upserts an account route or discovered account; non-discovered updates trigger background `h8c` sweep. Disabled installs sending `discovered: true` receive a read-only resolved route without DB mutation. |
| `DELETE /api/v1/accounts?provider=...&account_key=...` | `guardAuth` | Deletes a local account rule. |
| `GET /api/v1/sync/state` | `guardAuth` | Returns `{cursors, running_keys, running_sessions, ws_clients, pending_subsessions}` and triggers a background `h8c` sweep. |
| `PUT /api/v1/sync/cursors` | `guardAuth` | Upserts a `sync_cursors` row (monotonically advances `watermark_ms` unless `reset: true`). Disabled installs receive `{ok: true, paused: true}`. |
| `POST /api/v1/sync/pull` | `guardAuth` | Broadcasts `{"type":"pull","provider":...}` to enabled connected extension workers and triggers a background `h8c` sweep. |
| `GET /api/v1/sessions` | `guardAuth` | Lists staged sessions with optional `limit`, `after_rev`, `top_level`, `provider`, `account_key`, `tasks_only`, `triage_state`, and FTS query `q`. |
| `POST /api/v1/sessions` | `guardAuth` | Normalizes and upserts a `transcript.Conversation` (max 32 MiB), enqueues `children`, and immediately attempts auto-promotion to `h8c`. |
| `POST /api/v1/sessions/triage` | `guardAuth` | Batch triage actions: `promote_h8c`, `retry_h8c`, `local_only`, `skip`, `pending_triage`. |
| `GET /api/v1/session?key=...&tree=1` | `guardAuth` | Returns `{session, messages, children}` tree (default depth `2`; `tree=0` disables recursion). |
| `GET /api/v1/subsessions/pending` | `guardAuth` | Returns up to 50 pending `subsession_queue` items filtered by `provider` and `account_key`. Disabled installs receive `[]`. |
| `PUT /api/v1/subsessions/state` | `guardAuth` | Updates a queued child state to `pending`, `done`, or `not_found` and increments `attempts`. |

### Control Channel vs. Transcript Upload

- **Transcript & State Upload (HTTP)**: Captured conversations upload via `POST /api/v1/sessions`, cursors via `PUT /api/v1/sync/cursors`, accounts via `PUT /api/v1/accounts`, and subsession state via `PUT /api/v1/subsessions/state`.
- **Control Channel (WS & HTTP Long-Poll)**: `GET /api/v1/ws` (Chromium/WebSocket) and `POST /api/v1/ext/poll` (Safari MV3 directly, or fallback) carry daemon-to-client control frames only.
  - **Client -> Daemon (WS)**: First frame within 5s must be `{"type":"auth","token":"...","client":"...","install_id":"...","version":"...","browser_id":"...","browser_label":"..."}`. Subsequent keepalives use `{"type":"heartbeat"}` (90s idle read timeout).
  - **Daemon -> Client (WS frames; wrapped in `{"events":[...]}` on `/api/v1/ext/poll`)**:
    - `{"type":"ready","enabled":true|false}` for extension installs, or `{"type":"ready"}` (no `enabled` field) for workbench clients
    - `{"type":"pong"}` (WS-only reply to `heartbeat`)
    - `{"type":"pull","provider":""|"gemini"|"chatgpt"|"claude"}` (immediate sync trigger)
    - `{"type":"invalidate","topic":"sessions"|"accounts"|"sync"|"h8c"|"browsers"}` (cache invalidation)
    - `{"type":"install_state","enabled":true|false}` (pause/resume toggle)
    - `{"type":"reload_extension"}` (sent once per daemon lifetime on version mismatch for non-Safari installs, or on explicit reload)
    - `{"type":"unpair"}` (sent to revoked installs; extension clears `pair` from `storage.local` and disconnects)

## 2. Pairing and Authentication Lifecycle

1. **Pairing Token**: `config.EnsureToken` atomically creates a `0600` loopback token via temp file + `os.Link` so concurrent startups never observe an empty token or overwrite a winner.
2. **One-Click Browser Pairing**:
   - `h8c-webchat pair` (or `POST /api/v1/browsers/action` with `action: "pair"`) syncs the embedded extension directory, issues a 180s single-use `swcp_` ticket, and opens `http://127.0.0.1:17890/ext/pair?browser=<id>&exp=<ms>#ticket=<swcp_*>`.
   - The ticket lives in the URL fragment (`#ticket=...`) so it is never sent in HTTP Referer headers.
   - `extension/content/pair_bridge.js` reads the fragment, sends `auto_pair` to the service worker, which calls `POST /api/v1/ext/pair/exchange` with `install_id` (`swci_*`) in the JSON body (no `X-Spine-Install-ID` request header), stores `{endpoint, token}` in `storage.local`, and scrubs the fragment via `history.replaceState`.
3. **Workbench Session Tokens**: Local desktop clients exchange a 60s `swcn_` nonce or the static pairing token at `POST /api/v1/auth/exchange` for a 30-day `swcs_` session token (stored SHA-256 hashed in `session_tokens`).
4. **Per-Install Pause & Revocation**: Authenticated extension API calls send `X-Spine-Install-ID` (and `POST /api/v1/ext/poll` accepts `install_id` in the JSON body or header). Paused installs (`enabled = 0`) are excluded from `pull` broadcasts and intercepted on capture/write/opening paths (`POST /api/v1/sessions`, `PUT /api/v1/sync/cursors`, `PUT /api/v1/subsessions/state` return `{ok: true, paused: true}`; `PUT /api/v1/accounts` with `discovered: true` returns the resolved route without mutating `web_accounts`; `GET /api/v1/subsessions/pending` returns `[]`; non-preview `GET / POST /api/v1/spine/open` returns `{xml: "", characters: 0, sections: {}, paused: true}`), while read/status endpoints remain reachable. Deleted installs (`revoked = 1`) are rejected with `401` on `guardAuth` HTTP endpoints and `{"type":"unpair"}` on WS/long-poll so offline unpairs cannot resurrect.

## 3. SQLite Schema (`webchat.db`) & State Machines

`internal/store` opens `webchat.db` with `modernc.org/sqlite` (`WAL`, `busy_timeout(5000)`, `foreign_keys(1)`, `_txlock=immediate`). On its **offline** fallback path (when the daemon is stopped or unreachable), `h8c-webchat status` uses `OpenReadOnlyIfExists` (`mode=ro`, `query_only(1)`) so inspecting status never creates files or mutates the database; when the daemon is **online**, `status` queries `GET /api/v1/sync/state`, which triggers `runBackgroundSweep()` and may update triage/sync columns in `webchat.db`.

### Tables

- **`web_accounts`** `(provider, account_key)` PK: Route overrides (`label`, `scope`, `domain`, `inject_mode` in `''|'auto'|'manual'|'off'`, `compile_policy` in `''|'compile'|'archive_only'`, `discovered`, `updated_at_ms`). Seeded with wildcard fallback `('*', '*', scope='workspace:general', inject_mode='manual', compile_policy='compile')`.
- **`sessions`** `session_key` (`<provider>:<conv_id>`) PK: Monotonic `rev`, `provider`, `conv_id`, `account_key`, `parent_key`, `is_spawned`, `kind` (`chat|task|scheduled|subagent`), `status`, `title`, `model`, `scope_hint`, `domain_hint`, `compile_policy`, `message_count`, `tool_call_count`, `created_at_ms`, `updated_at_ms`, `raw_hash`, plus triage/h8c sync metadata (`triage_state`, `h8c_key`, `h8c_rev`, `h8c_synced_at`, `h8c_last_error`).
- **`messages`** `id` PK + `UNIQUE(session_key, turn_key)` + `UNIQUE(session_key, seq)`: Sanitized turns (`role` in `user|assistant|system|tool`, `is_approval_echo`, `text`, `thinking`, `calls_json`, `artifacts_json`, `model`, `created_at_ms`, `sidechain`). Indexed by **`messages_fts`** (`fts5` trigram index on `text`, `thinking` via insert/delete/update triggers).
- **`subsession_queue`** `(provider, child_id)` PK: Tracks child/subagent IDs discovered in parent transcripts (`parent_key`, `account_key`, `state` in `pending|done|not_found`, `attempts`, `updated_at_ms`).
- **`sync_cursors`** `(provider, account_key, stream)` PK: Incremental sync watermark (`watermark_ms`), rate-limit/challenge backoff (`cooldown_until_ms`), `status` (`idle`, `syncing`, or error code), `last_error`, `updated_at_ms`.
- **`session_tokens`** `token_hash` PK: Hashed `swcs_` tokens with `created_at_ms`, `expires_at_ms`, `last_seen_ms`.
- **`extension_installs`** `install_id` PK: Paired browser installs (`browser_id`, `browser_label`, `version`, `enabled`, `revoked`, `paired_at_ms`, `last_seen_ms`).

### Triage & Auto-Promotion State Machine

Sessions transition across five `triage_state` values:

- `pending_triage`: Newly staged session awaiting push to `h8c`.
- `promoted_h8c`: Successfully ingested into `h8c`; re-promoted automatically whenever `updated_at_ms > h8c_synced_at`, `h8c_synced_at == 0`, or `h8c_last_error != ''`.
- `local_only` / `skipped`: Explicit local tombstones that block automatic `h8c` push.
- `purged_410`: Tombstone recorded when `h8c` returns HTTP `410 Gone` or when `POST /api/v1/h8c/forget` forgets the session on the local `h8c` node.

`ShouldAutoPromote(route, existingState)` decouples raw transcript archiving from browser capsule `inject_mode` and `discovered` flags: all sessions auto-promote unless `route.CompilePolicy` is `skip`/`ignore` or `existingState` is `local_only`, `skipped`, or `purged_410`. `SweepAutoPromotableSessions` drains backlog sessions on daemon start, account updates, cursor idle transitions, and pull/state requests, serializing per-session pushes with `lockKey("h8c:" + canonicalKey)`.

## 4. `h8c` `control.sock` Wire Contract

`internal/h8c` communicates with local `hebi8XC` over Unix domain socket (`H8C_SOCKET` or platform default: `~/Library/Application Support/hebi8xc/control.sock` on macOS, `~/.config/hebi8xc/control.sock` on Linux, falling back to `~/.local/share/hebi8xc/control.sock`).

- **Canonical Key (`FormatWebchatKey`)**: `webchat:<escaped_provider>:<escaped_conv_id>` matching `^webchat:[A-Za-z0-9._:-]{1,248}$`. Characters outside `[A-Za-z0-9.:-]` are injectively hex-escaped (`_xx`), `..` and leading/trailing `.` are escaped as `_2e`, and keys over 248 bytes after `webchat:` are truncated with a 16-hex SHA-256 suffix.
- **Ingestion (`POST /v1/sessions/webchat`)**:
  - `mode`: `"snapshot"`
  - `key`: `FormatWebchatKey(provider, convID)`
  - `agent`: `"webchat:<provider>"`, `app`: `<provider>`
  - `project`: resolved route `scope` (or `session.ScopeHint`, fallback `"workspace:general"`)
  - `project_path`: plain `account_key` (aligned with `hebi8-spine` web lens resolution)
  - `parent`: `FormatWebchatKey(parentProvider, parentConvID)` when `parent_key` is present and distinct from `key`
  - `spawned`: `true` when `is_spawned` or `parent != ""`
  - `messages`: ordered array of `{seq, turn_key, role, text, thinking, calls, artifacts, sidechain, model, kind, time}` (`is_approval_echo` maps to `kind: "meta"`).
  - HTTP `410 Gone` maps to `ErrSessionPurged` and transitions the local session to `purged_410`.
- **Forget Propagation (`POST /v1/sessions/forget?node=...&key=...`)**: Verifies via `GET /v1/status` whether the forgotten `node` matches the local `h8c` node (`id`/`name`/`node_id`/`node_name`); only local-node forgets mark the local staged session `purged_410`.

## 5. Optional `h8s` Integration & Legacy Path Compatibility

- **Opening Capsule Hook (`GET / POST /api/v1/spine/open`)**: Resolves effective account route (merging local `web_accounts` with optional `~/.config/hebi8-spine/config.json` `web_accounts` purely in memory). Accepts parameters via URL query string on `GET`/`POST` and optional JSON body overrides (max 64 KiB) on `POST` (`provider`, `account_key`, `scope`, `domain`, `mode`, `tier`, `query`, `preview`). Sanitizes `query` (strips NUL bytes, scrubs invalid UTF-8, trims whitespace, caps at 8,192 runes). If `h8s` (`H8S_BIN`, `PATH`, or `~/.local/bin/h8s`) is present and `inject_mode != "off"` (or `preview=1` / `preview: true`), executes `h8s open --format json --scope <scope> --domain=<domain> [--mode ...] [--tier ...] [--query=<query>]` (omitting `--query` when empty) with an 850ms timeout. If `h8s` is absent, returns `{"xml":"","characters":0,"sections":{}}` with HTTP `200`.
- **Legacy Path Fallback (`internal/config/paths.go`)**:
  - **Environment overrides**: Checked in precedence order `H8C_WEBCHAT_*` -> `SPINE_CLIENT_*` -> `SWC_*` for `CONFIG_DIR`, `DATA_DIR`, `TOKEN_FILE`, and `DB_FILE`, plus `H8C_WEBCHAT_EXT_DIR` -> `SPINE_CLIENT_EXT_DIR` for the managed extension directory.
  - **Directory fallback**: Default directories are `~/.config/h8c-webchat` and `~/.local/share/h8c-webchat`. When explicit dir env vars are unset and the `h8c-webchat` directory does not exist, `ResolveWithOS` falls back to `spine-webchat` or `spine-client` if an existing token/DB file is found there (or to an existing `spine-webchat` directory).
  - **Per-file & extension dir fallback**: Token lookup checks `pairing.token`, `spine.token`, and `swc.token` in `ConfigDir` then legacy config dirs; DB lookup checks `webchat.db` in `DataDir`, `ConfigDir`, then legacy data/config dirs (unless `DATA_DIR` was explicitly set). On macOS (when `EXT_DIR`, `DATA_DIR`, and `XDG_DATA_HOME` are unset), `ManagedExtDir` defaults to `~/Applications/H8CWebChatExtension` and falls back to `~/Applications/SpineWebChatExtension` if it exists and the new directory does not.
- **Legacy LaunchAgent Migration (`cmd/h8c-webchat/service_launchd.go`)**: `h8c-webchat service install` installs `io.github.hebi8.h8c-webchat` and performs best-effort unloading and cleanup of legacy labels (`com.hebi8.swc`, `io.github.hebi8.swc`, `com.hebi8.spine-webchat`, `com.hebi8.spine-client`), with best-effort restore of the previous plist or legacy plists if `bootstrap`/`kickstart` fails (not a multi-service atomic transaction).

## 6. MV3 Extension Provider & Transport Boundaries

- **Embedded Materialization (`extension/embed.go`)**: Embeds runtime extension files (excluding `extension/test/`) and patches `manifest.json` `version` from `buildinfo` when stamped with a numeric SemVer. Synced on daemon start, `pair`, and `browsers/reload`.
- **Transport (`extension/background/ws_client.mjs`, `service_worker.js`)**: Uses loopback WebSocket (`ws://127.0.0.1:17890/api/v1/ws`) on Chromium, uses HTTP long-poll (`POST /api/v1/ext/poll`, `{"events":[...]}` envelope) directly on Safari MV3 (`safari-web-extension:`) where plaintext `ws://` can be blocked, and falls back to HTTP long-poll on other browsers if WebSocket fails before `ready`. Periodic alarms `swc_heal` (1 min) and `swc_incremental` (10 min) maintain connectivity and incremental pulls.
- **Provider Fetchers & Parsers (`extension/background/{fetchers,parsers}/`)**:
  - **Gemini** (`gemini.mjs`): Discovers multi-account slots (`history:u<slot>`), installs a session `declarativeNetRequest` rule setting `Origin`/`Referer` for `https://gemini.google.com/_/BardChatUi/data/`, fetches `MaZiqc` / `GS7W1` / `hNvQHb` batches, parses conversations, background task progress, thoughts, and child subsession IDs, and backfills queued children via `subsessions.mjs`.
  - **ChatGPT** (`chatgpt.mjs`): Reads `/api/auth/session` access token in the browser context, paginates `/backend-api/conversations` with 1-row overlap to avoid offset drift, and parses message trees from `/backend-api/conversation/<id>`.
  - **Claude** (`claude.mjs`): Enumerates chat-capable organizations via `/api/organizations` (`history` for primary org, `history:<org_uuid>` for additional orgs), paginates `/chat_conversations`, and parses message trees with `?tree=True&rendering_mode=messages&render_all_tools=true`.
- **Watermark & Backoff (`sync_scheduler.mjs`, `limiter.mjs`, `watermark.mjs`)**: Tracks safe per-stream watermarks (holding back if a `not_found` gap occurs), re-reads active `running` sessions even when older than the watermark, and applies per-site cooldowns on rate-limit, auth, or challenge errors (`waiting_cf_clearance`, `challenge`, `rate_limited`, etc.) without leaking browser credentials to the daemon.

## 7. macOS Safari Extension Host (`H8CWebChat.app`)

`Hebi8/h8c-webchat` distributes its Safari Web Extension as a standalone, headless, Developer-ID-signed, notarized macOS bundle archived as `H8CWebChat-<TAG>-darwin-<GOARCH>.zip` (built via `scripts/package-macos-safari-app.sh` and included in GitHub Releases `checksums.txt`):

- **Top-level bundle**: `H8CWebChat.app` (packed via `ditto --noqtn --norsrc --noextattr -c -k --keepParent` to avoid AppleDouble `._*` entries that break code signatures on standard zip extraction).
- **Host `Info.plist`**:
  - `CFBundleIdentifier`: `io.github.hebi8.h8c-webchat.app`
  - `CFBundleDisplayName` / `CFBundleName`: `H8C WebChat`
  - `CFBundleExecutable`: `H8CWebChat` (lightweight native Swift binary compiled via `xcrun swiftc` calling `SFSafariApplication.showPreferencesForExtension(withIdentifier: "io.github.hebi8.h8c-webchat.app.Extension")` with a 5s timeout)
  - `CFBundleShortVersionString` / `CFBundleVersion`: numeric `X.Y.Z` stripped of leading `v` and pre-release/build suffixes
  - `H8CReleaseVersion`: exact release tag string (e.g. `v0.1.2-rc.1`, `v0.1.2`, or `devel`) for accurate pre-release comparison by `Spine.app`
  - `LSMinimumSystemVersion`: `13.0`, `LSUIElement`: `true` (no Dock icon or window), `NSHighResolutionCapable`: `true`
- **Embedded extension**: `H8CWebChat.app/Contents/PlugIns/H8CWebChatExtension.appex`
  - `CFBundleIdentifier`: `io.github.hebi8.h8c-webchat.app.Extension`
  - `CFBundleDisplayName`: `H8C WebChat Bridge`
  - Signed inside-out with `com.apple.security.app-sandbox` and `com.apple.security.network.client` entitlements and hardened runtime.
- **Discovery & Pairing Contract (`safari_extension`)**:
  - `browsers.DiscoverSafariExtension()` scans `~/Applications` then `/Applications` reading only `H8CWebChat.app/Contents/Info.plist` and `Contents/PlugIns/*.appex/Contents/Info.plist` (zero TCC), exposing `{supported, installed, host_app_path?, appex_path?, bundle_id?, version?}` on `GET /api/v1/browsers`, `POST /api/v1/browsers/action` (`browser_id: "safari"`), `h8c-webchat status --json`, and `h8c-webchat pair --browser safari --json`.
  - When pairing Safari with opening enabled on macOS and `H8CWebChat.app` is installed, both the daemon and CLI best-effort register the bundle via `lsregister -f` and `pluginkit -a` and launch `H8CWebChat.app` (in the daemon, only when no Safari extension install is currently online) to open Safari's Extensions preferences alongside `/ext/pair`.
