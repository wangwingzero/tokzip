---
name: doctor
description: Run read-only diagnostics on a TokZip setup when AI requests bypass acceleration, Fail-Open triggers, CA verification fails, or deduplication shows no wire savings.
---

Diagnose a **TokZip** deployment using strictly **read-only** checks. Do NOT modify configuration files, reinstall certificates, restart services, or kill any running proxy (`v2rayN`, `Clash`, `mihomo`, `xray`, `sing-box`), `tokzip-client`, or AI IDE process. Never print or dump `relay_psk`, `ca.key`, `server.key`, API keys, cookies, or auth tokens.

## Read-Only Diagnostic Sequence

Locate the local TokZip data directory (`%LOCALAPPDATA%\tokzip` on Windows or `~/.local/share/tokzip` on macOS/Linux) and run these bounded, read-only checks:

1. **Binary & Version Check**:
   - Run `tokzip-client -version` and `tokzip-launch --version` (using absolute paths in the data directory so stale PATH binaries do not mask the install).
2. **Config Structural Check (Redacted)**:
   - Parse `config.json` to confirm valid JSON and read **only non-secret fields**: `listen_addr`, `admin_addr`, `upstream_socks5`, `target_domains`, `broadband_min_bytes`, and each relay's `name`, `relay_url`, `direct_relay`, `broadband_dedup`, `default`, plus boolean presence checks that `relay_psk` and `relay_cert_sha256` are non-empty and not placeholder strings. **Never echo `relay_psk` or `relay_cert_sha256` values.**
3. **Name-Constrained CA Trust Check**:
   - Run `tokzip-client -verify-ca` (validates leaf cert signed by `certs/ca.cer` against `SystemCertPool` without altering OS stores).
   - Inspect `certs/ca.cer` subject & `PermittedDNSDomains` (read-only) to confirm they match `target_domains` and contain no login/OAuth domains or wildcards.
4. **Launcher Dry-Run**:
   - Run `tokzip-launch --dry-run` (or with `--exec <tool>` if the user launches a custom client) and check `clientExists`, `exeExists`, `proxy ready`, `effective proxy`, and `node extra CA`.
5. **Local Proxy & Relay Health Endpoints (Read-Only)**:
   - Query `GET http://127.0.0.1:10829/stats?limit=20` (5s timeout): inspect `effective_mode`, `active_relay`, `relay_healthy`, `circuit_open_rem_sec`, `total_requests`, `accelerated_requests`, `warm_requests`, `fail_open_requests`, `passthrough_conns`, `chunk_hit_percent`, `recipe_delta_hits`, `header_dedup_hits`, `saved_percent`, and `downlink_saved_percent`.
   - Query `GET http://127.0.0.1:10829/relay-health` (8s timeout): confirm each configured relay reports `ok: true`, reasonable `latency_ms`, and server `cache_chunks`/`cache_bytes`/`missing_reqs`. Confirm no secret strings appear in error fields.
   - If `fail_open_requests > 0` or `relay_healthy == false`, inspect only the tail (~30 lines) of `client.log` for `[RELAY-FAIL-OPEN]` or TLS/connect errors (never printing credentials).

## Separate "Plumbing Healthy" from "Real Inference Verified"

Always report your findings in **two distinct sections**:

1. **Observed Plumbing Checks** (binaries, redacted config validity, `-verify-ca`, `--dry-run`, `/stats`, `/relay-health`).
2. **Real Inference Verification Status**:
   - Passing `-verify-ca`, `/stats`, and `/relay-health` proves **plumbing only** — it does NOT establish that the user's AI client actually routed traffic through `127.0.0.1:10828`, that vendor authentication succeeded, or that deduplication is saving bandwidth.
   - **Verified end-to-end deduplication** requires **at least 2 real multi-turn inference requests** in the same conversation showing:
     - `accelerated_requests >= 2`
     - `warm_requests >= 1`
     - `chunk_hit_percent > 0` (typically `80%–99%` on warm long-context turns)
     - `fail_open_requests == 0`
   - If `accelerated_requests < 2` or `warm_requests == 0`, explicitly state that real multi-turn deduplication is **not yet verified** and ask the user to send 2 consecutive turns via `tokzip-launch`, then re-check `/stats`.

## Interpret Common Findings (Without Auto-Mutating)

- **`/stats` connection refused or timeout**: `tokzip-client` is not running on `127.0.0.1:10829` (or configured `admin_addr`). Do not kill unrelated processes; check whether another process holds `10828`/`10829` or start via `tokzip-launch`.
- **`-verify-ca` fails or client sees TLS untrusted**: `certs/ca.cer` is missing from the user/OS trust store, `NODE_EXTRA_CA_CERTS` is unset for Node/CLI clients, or `target_domains` changed without re-running `tokzip-client -gen-ca` and re-importing `ca.cer`.
- **Plumbing OK, but `accelerated_requests == 0` during chat**:
  - AI tool was started outside `tokzip-launch`, or Electron's single-instance lock attached to an already-open unproxied IDE window (user must close all windows of that IDE first, then launch via `tokzip-launch`).
  - `effective_mode` is `bypass`, or request bodies are below `broadband_min_bytes` (`65536` bytes) in `broadband-dedup` mode (small requests intentionally bypass the relay).
  - Target API host is not listed in both `config.json` `target_domains` and `ca.cer` `PermittedDNSDomains`.
- **`relay-health` shows `ok: false` or `fail_open_requests > 0`**:
  - `HTTP 404`: `relay_psk` mismatch or wrong `relay_url` path (must end in `/v1/relay`).
  - `relay cert sha256 mismatch`: `relay_cert_sha256` does not match the server's `server.crt` leaf SHA-256.
  - `EOF` / connection reset during multi-MB requests on a 192 MB VPS: check server memory limits (`--low-mem`, `GOMEMLIMIT`, `-max-reconstruct`) and OpenRC/systemd service status.
  - Tier B loopback failure (`relay.internal.example`): check VPS `sing-box 1.12+` `route.rules` (`override_address`/`override_port`) and verify no duplicate backup `.json` exists in `/etc/sing-box/`.
- **Warm turn shows `chunk_hit_percent == 0`**: Normal on turn 1 (cold cache) or right after a `tokzip-server` restart (RAM-only LRU empties on restart). Verify on turn 2+ of the same conversation.
- **Upstream `HTTP 403` from AI provider**: Relay VPS egress region may be unsupported by the upstream API (e.g., Hong Kong IP on some Google/Anthropic endpoints).

Report observed facts and next-step options clearly. Ask for confirmation before editing any files or offering the `setup` skill to reconfigure.
