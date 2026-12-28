# Focus

`Hebi8/h8c-webchat` is the standalone, headless browser WebChat capture sidecar for `Hebi8/hebi8XC` (`h8c`) and an optional external plugin managed by `Spine.app` (`Hebi8/hebi8-spine`).

## Now

- Zero-UI pure-Go (`CGO_ENABLED=0`) loopback capture daemon on `127.0.0.1:17890` paired with an embedded zero-window MV3 browser extension (Chrome, Chromium, Safari) for Gemini, ChatGPT, and Claude.
- Reliable incremental capture into local pure-Go SQLite staging (`webchat.db`) with watermark cursors, subsession backfill queues, and direct snapshot push into local `h8c` `control.sock` as canonical `webchat:<provider>:<conv_id>` transcripts.
- Crisp CLI lifecycle (`daemon`, `service`, `status`, `pair`, `pull`, `version`) with JSON output for headless operation and external desktop plugin management.

## Keep

- **Strict Loopback & CSRF Boundary**: Bind `127.0.0.1:PORT` only; enforce `Host`, `Origin`, and `Sec-Fetch-Site` checks, bearer/session token auth, and per-install revocation (`X-Spine-Install-ID`).
- **Zero-TCC Browser Discovery**: Scan only `/Applications` and `~/Applications` `Info.plist` metadata; never read browser profile directories or `~/Library/Application Support`.
- **Transparent Legacy Compatibility**: Preserve existing `~/.config/spine-webchat`, `~/.local/share/spine-webchat`, and `~/Applications/SpineWebChatExtension` paths and migrate legacy LaunchAgent labels seamlessly when upgrading.
- **Decoupled Optional `h8s` Hook**: `GET /api/v1/spine/open` invokes local `h8s open` when present and degrades gracefully to an empty payload when `h8s` is absent; raw capture to `h8c` never depends on `h8s`.

## Parked

- Standalone desktop GUI or web workbench inside `h8c-webchat` (UI belongs in `Spine.app` or external consumers).
- LLM summarization, memory compilation, or semantic indexing inside this capture sidecar (belongs in `hebi8-spine`).
- Remote or non-loopback daemon exposure (`0.0.0.0`, LAN, or public network listeners).

## Conflict Precedence

When guidance conflicts across repository documents, resolve in strict order:

1. `FOCUS.md` (this file — scope, non-goals, and architectural invariants)
2. `AGENTS.md` (engineering rules, companion seams, and verification gates)
3. `docs/architecture-and-contracts.md` (wire protocols, schemas, and module contracts)
