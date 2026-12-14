---
name: doctor
description: Use when TokZip needs read-only checks for Antigravity, Claude Code, Codex, DSH (DeepSeek Harness) or another agent, including shortcut issues, missing savings, trust failures, mixed instances and relay limits.
---

Diagnose **TokZip** using strictly **read-only** checks. Read the matching `AI_DEPLOY.md` (this release: [v1.1.0 playbook](https://github.com/wangwingzero/tokzip/blob/v1.1.0/AI_DEPLOY.md)). Do not run a shortcut, launch agents or clients, switch modes, edit configuration, install certificates, elevate, restart services or take over an active window, proxy or VPN. Never print `relay_psk`, `ca.key`, `server.key`, API keys, cookies, auth tokens, prompts, raw environment or unredacted logs. Do not publish private URLs, user paths or account details.

## Read-Only Diagnostic Sequence

Use the stated target and authorized evidence first. Ask only about unresolved choices, such as which of two instances to examine. Diagnose each Agent separately. If local-only or offline checks were requested, do not probe remote relays. Do not ask for credentials or send paid test traffic.

1. **Identify the actual target and instance**:
   - Distinguish GUI, CLI, extension, helper and remote backend. Antigravity's language service may use `generateContent`; Claude Code may use `/v1/messages`, Codex may use `/v1/responses` or a subscription transport, and DSH may select different `/chat/completions` providers. Confirm the effective API hostname, path family and transport from permitted, redacted evidence. The tool name does not identify the host. HTTP streaming success does not verify WebSocket, QUIC, pinned TLS or a separate backend. Never recommend adding an entire login or mixed-use domain.
   - Locate the actual `-DataDir` / `-data-dir` / `--client-dir` from the selected entry, not just `%LOCALAPPDATA%\tokzip` or `~/.local/share/tokzip`. Verify binary provenance and same-tag script pairing before running `tokzip-client -version` and `tokzip-launch --version` by absolute path. An installed binary is not necessarily the one running. Old versions may lack new flags; never pass unknown launcher flags through to an agent.
2. **Config Structural Check (Redacted)**:
   - Inspect effective config, certificate, log and override paths, including explicit `-config`, `-cert-dir`, `-log`, `-override-path`, `cert_dir` and `override_path`. These can override directory defaults. Check that instances do not share files unintentionally. Require distinct loopback `listen_addr` and `admin_addr` owned by the same expected process. Match executable, PID, start time and config before any local API request. A conflict, changed owner or unreadable command line is **unverified**; do not probe an arbitrary listener.
   - Check `upstream_socks5`, `target_domains`, `broadband_min_bytes`, `image_slim_enabled` and each relay's `name`, `match_hosts`, `direct_relay`, `broadband_dedup`, `default`. Validate URL structure and check secret fields for presence and placeholders without echoing values. Do not report URLs containing credentials or query strings.
3. **Name-Constrained CA Trust Check**:
   - For an existing verified instance only, run `tokzip-client -data-dir <dir> -verify-ca` with its actual path overrides. This checks `SystemCertPool` via a local handshake, normally for the first allowed domain; it does not prove trust in every runtime. Process-only trust is separate. Do not run `-gen-ca`.
   - Compare the public certificate fingerprint and critical `PermittedDNSDomains` to the approved minimum `target_domains`, the running client's `allowed_domains` and the relay's effective allowed hosts if known. Flag extra or missing hosts, wildcards and login/OAuth domains. Never weaken trust or expand scope as part of diagnosis.
4. **Launcher Dry-Run**:
   - Inspect Windows `.lnk` metadata without executing the link. Confirm it references the intended stable `monitor.ps1` and `-DataDir`. A CLI needs `-MonitorOnly` (no `A`) plus a separate terminal command. `-TargetExe` is GUI-only; neither option means default Antigravity in the regular monitor. `-OpenDashboard` is a separate web-only entry that can start the selected client, not a read-only check. `Q` closes only the monitor. `-LegacyAgy` is limited to same-directory legacy AGY compatibility, never a way to claim another instance.
   - On the matching version use only `scripts/monitor.ps1 -DataDir <dir> -Once` for a snapshot. Interactive monitoring can start a client. `tokzip-launch --client-dir <dir> --no-start --dry-run` reads the configured listener unless overridden with `--proxy`; include `--exec <gui>` or `--wait --exec <cli>` to inspect the real target. Keep `--dry-run` before `--`, never include secrets. Check `clientExists`, `exeExists`, `proxy ready`, `effective proxy` and `node extra CA` privately. Dry-run output does not establish routing.
5. **Local Proxy & Relay Health Endpoints (Read-Only)**:
   - Use the configured loopback `admin_addr` (default `http://127.0.0.1:10829`). Read `/stats?limit=20` (5s timeout): inspect `started_at`, `effective_mode`, `active_relay`, `image_slim_enabled`, `slimmed_images`, `circuit_open_rem_sec`, request counters, `recent[].error` and savings. `relay_healthy` alone is not a live connectivity probe.
   - Use bounded GETs without following redirects. Only when remote health checks are in scope read `/relay-health` (10s timeout); this makes the client contact its relays. Check nonempty `relays[]` by name, `ok`, `latency_ms`, `cache_bytes`, `cache_chunks` and `missing_reqs`. There is no top-level `ok`. If present, compare `cache_capacity_bytes`, `max_inner_bytes` and `downlink_gzip` with the target profile. Treat missing fields on older builds as unknown, not zero.
   - If errors increased, inspect only the last ~30 lines of the selected log (`tokzip-client.log` with `-data-dir`, otherwise verify overrides or legacy `client.log`). Report only redacted error categories.

## Separate "Plumbing Healthy" from "Real Inference Verified"

Always report your findings in **two distinct sections**:

1. **Observed Plumbing Checks** (binaries, redacted config validity, `-verify-ca`, `--dry-run`, `/stats`, `/relay-health`).
2. **Real Inference Verification Status**:
   - Plumbing does not prove routing, vendor authentication or deduplication. Capture a baseline before asking the user to send **two real long-context turns with repeated content** in one session. Do not submit paid requests yourself.
   - Compare the same process and `started_at`, with both turns above the selected broadband threshold. Require at least two new `accelerated_requests`, at least one new `warm_requests` hit, `chunk_hit_percent > 0`, no increase in `fail_open_requests`, `uncertain_requests` or `stream_errors`, and matching successful replies and recent records for the intended route. Use attributable byte deltas for savings, not lifetime percentages, promised targets or token estimates.
   - If only cumulative counters are available, traffic cannot be attributed, the client restarted, or evidence is missing, report **not yet verified**. Do not count old hits or assume zero for unavailable counters.

## Interpret Common Findings (Without Auto-Mutating)

- **`/stats` connection refused or timeout**: Confirm the configured admin address and report that readiness is unverified. Ask the user to confirm the correct instance or start it separately; do not start or stop anything.
- **`-verify-ca` fails or the agent rejects TLS**: Distinguish missing system trust, a different runtime trust store, stale `NODE_EXTRA_CA_CERTS`, mismatched instance paths and changed domain scope. Report the discrepancy; never turn off verification or regenerate trust in `doctor`.
- **Plumbing OK, but `accelerated_requests == 0` during chat**:
  - AI tool was started outside `tokzip-launch`, or Electron's single-instance lock attached to an already-open unproxied IDE window (user must close all windows of that IDE first, then launch via `tokzip-launch`).
  - On ordinary broadband `auto` requires a matching `match_hosts` entry with `broadband_dedup` enabled. Both examples leave `match_hosts` empty; `default: true` is not a match. Suggest the user select `broadband-dedup`, check `effective_mode` and `active_relay`, and reconnect. Requests below `broadband_min_bytes` (default `65536`) bypass that mode. Bodies over 64 MiB or with unsupported encodings go intact via the configured upstream.
  - Target API host is not listed in both `config.json` `target_domains` and `ca.cer` `PermittedDNSDomains`.
- **`relay-health` shows `ok: false` or `fail_open_requests > 0`**:
  - `HTTP 404`: `relay_psk` mismatch or wrong `relay_url` path (must end in `/v1/relay`).
  - `relay cert sha256 mismatch`: `relay_cert_sha256` does not match the server's `server.crt` leaf SHA-256.
  - On shared small hosts compare the effective resource profile: `--micro` has 8 MiB cache, 8 MiB decompressed inner-frame budget and extra downlink gzip off; `--low-mem` has 32 MiB cache and 24 MiB inner budget. Both use one reconstruction slot. These are not RSS or CPU guarantees. Do not load-test or change profiles.
  - Tier B loopback failure (`relay.internal.example`): check for correct internal forwarding and ask the operator to verify that duplicate backup JSON files are not being loaded.
- **Unknown outcome or interrupted stream**: `502` with uncertain submission must not be replayed. A 30-second breaker affects later requests only. Only pre-submission failures or explicit relay markers (`428` with `X-TokZip-Missing: 1`, `413` with `X-TokZip-Bypass: 1` and a matching `X-TokZip-Frame` receipt) permit repair/fallback. Ordinary provider `428`/`413` do not. Never auto-retry.
- **Mixed versions**: Older clients pass relay budget `413` errors to callers. Recommend upgrading the relay without changing its profile, then verifying all clients are updated before applying new `--micro` or `--low-mem` limits.
- **Image changed**: Only `satellite` with `image_slim_enabled: true` can perform lossy image conversion. Check `slimmed_images` changes; suggest opt-out or `satellite-lossless`, without changing settings.
- **Warm turn shows `chunk_hit_percent == 0`**: Normal on turn 1 (cold cache) or right after a `tokzip-server` restart (RAM-only LRU empties on restart). Verify on turn 2+ of the same conversation.
- **`HTTP 403`**: Distinguish the relay's domain policy from upstream account, permission or regional restrictions. Do not recommend circumventing provider policy.

Report what was observed, what was not tested, and the least disruptive next step. For immediate rollback the user can reopen the original entry in a clean session. `bypass` is a mode change, not disconnection. Hand any requested changes to `setup` with separate approval; never modify state in `doctor`.
