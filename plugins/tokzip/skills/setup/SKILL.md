---
name: setup
description: Deploy and configure TokZip (remote relay + local client + Name-Constrained CA + zero-intrusion launcher) for Antigravity, Claude Code, Codex, Gemini CLI, or custom AI API clients using verified prebuilt releases.
---

Guide the user through deploying **TokZip** (`https://github.com/wangwingzero/tokzip`) by following the authoritative repository playbook `AI_DEPLOY.md`. This plugin contains no proxy binary, login credentials, MCP server, or startup hooks.

## Mandatory Safety Red Lines (Never Violate)

1. **Never kill or restart existing local proxies or active IDEs**: Do NOT run `taskkill`, `Stop-Process`, `killall`, or restart `v2rayN`, `Clash`, `mihomo`, `xray`, `sing-box`, or active AI IDE windows — doing so cuts network access and kills the current AI session. If `tokzip-client` is already listening on `127.0.0.1:10828`, inspect or ask the user before stopping/replacing it.
2. **Zero secret leakage**: Never echo, print, or include `relay_psk`, `ca.key`, `server.key`, API keys, cookies, or auth tokens in terminal summaries or chat replies. Keep `psk.key`, `server.key`, `ca.key`, and `config.json` owner-only (`0600` on Unix).
3. **Never rewrite TokZip Go code from scratch**: Always download prebuilt static binaries from `https://github.com/wangwingzero/tokzip/releases/latest` and verify every binary against `SHA256SUMS.txt`. Only fall back to `git clone` + `CGO_ENABLED=0 go build` if the platform asset is unavailable or Releases cannot be reached.
4. **Strict X.509 Name Constraints**: Never add login/OAuth domains (e.g., `accounts.google.com`, `oauth2.googleapis.com`, `auth0.com`) or wildcards to `target_domains`. Only allowlisted AI inference API hosts may be intercepted.
5. **Zero-intrusion IDE launch**: Never patch AI IDE binaries, modify desktop vendor shortcuts, or overwrite third-party launcher executable paths. Always launch externally via `tokzip-launch` or `tokzip-launch --exec <tool>`. Never enable Windows experimental `bbr2` or run speedtests/`dd` on metered/satellite networks or 192 MB VPSes.

## Workflow

1. **Read `AI_DEPLOY.md` first**:
   - Read `AI_DEPLOY.md` in the local TokZip checkout (or fetch `https://raw.githubusercontent.com/wangwingzero/tokzip/main/AI_DEPLOY.md`) for exact platform commands, flags, and pitfalls.
2. **Ask the 5 mandatory pre-flight questions BEFORE editing any file, installing any CA, or running SSH writes** (infer only what is unambiguously known from the conversation; never guess or invent VPS hosts/ports):
   1. **Local OS/arch & existing proxy**: Windows/macOS/Linux + `amd64`/`arm64`, and whether an existing local SOCKS5 proxy is running (`127.0.0.1:10808`, `127.0.0.1:7890`, or standalone `"direct"`).
   2. **Target AI tools & API domains**: Antigravity Desktop / `agy` CLI / Claude Code / Codex / Gemini CLI / custom API client, and whether domains beyond the 3 default Google/Antigravity hosts (e.g., `api.openai.com`, `api.anthropic.com`) are needed.
   3. **Relay VPS specs & region**: `amd64`/`arm64`, `systemd` vs Alpine `OpenRC`, available RAM (`>= 512 MB` Tier A vs `192 MB` 0-swap NAT LXC Tier B), region (prefer Singapore / Tokyo / US-West; warn that Hong Kong IPs may get `403` from some official AI APIs), and SSH access.
   4. **Relay port access**: Tier A public TCP port (default `18443`) vs Tier B zero-public-port loopback (`127.0.0.1:18443` via existing `sing-box 1.12+` `route.rules` for `relay.internal.example`).
   5. **Network strategy**: `broadband-dedup` (lossless, `< 64 KB` direct), `metered`, or `auto` with optional `satellite` deterministic image slimming.
3. **Preview & back up before writing**:
   - Summarize the exact files and paths to be created or changed before applying.
   - If an existing `config.json` or server config exists, create a private timestamped backup (`0600`) before replacing. On Alpine Linux `sing-box`, store backups under `/root/` (`chmod 600`) — NEVER leave extra `.json` backup files inside `/etc/sing-box/` (Alpine loads all `*.json` files via `-C /etc/sing-box`). Always validate `sing-box check -c /etc/sing-box/config.json` before reloading.
4. **Deploy server (`tokzip-server`)**:
   - Use `scripts/install-server.sh` (with `--low-mem --listen 127.0.0.1:18443 --san relay.internal.example` for Tier B 192 MB NAT LXC, or `--listen 0.0.0.0:18443 --san <HOST>` for Tier A).
   - Confirm `SHA256SUMS.txt` verification, `0600` `psk.key` & `server.key`, TLS 1.3 cert fingerprint `CERT_SHA256`, and unauthenticated `/healthz` returning `HTTP 404`.
5. **Deploy local client (`tokzip-client` + `tokzip-launch`)**:
   - Install to `%LOCALAPPDATA%\tokzip\` (Windows) or `~/.local/share/tokzip/` (macOS/Linux) and verify `SHA256SUMS.txt` before moving into place.
   - Write `config.json` with pinned `relay_cert_sha256`, `relay_psk` (never printed in chat), `upstream_socks5`, and `target_domains`.
   - Generate Name-Constrained CA via `tokzip-client -gen-ca`, install `certs/ca.cer` into the user/OS trust store (`certutil -user -addstore Root` on Windows, login keychain on macOS, system CA store or `NODE_EXTRA_CA_CERTS` on Linux), and verify with `tokzip-client -verify-ca`.
   - Run `tokzip-launch --dry-run` to verify paths, proxy readiness, and `NODE_EXTRA_CA_CERTS`.
6. **Verify plumbing AND guide real multi-turn confirmation**:
   - Verify `GET http://127.0.0.1:10829/`, `GET http://127.0.0.1:10829/stats?limit=10`, and `GET http://127.0.0.1:10829/relay-health` (`ok: true`, zero PSK leakage).
   - Hand back `http://127.0.0.1:10829` and tell the user how to launch their next session via `tokzip-launch` (or `tokzip-launch --exec <tool>`, or CLI `HTTP_PROXY`/`HTTPS_PROXY`/`NODE_EXTRA_CA_CERTS`).
   - Explicitly remind the user: **plumbing checks alone do not verify AI routing, vendor login, or deduplication savings.** Have them send **2–3 real conversation turns** in the same session and confirm `chunk_hit_percent > 0` (typically `90%–99.6%` wire reduction on warm turns) and `fail_open_requests == 0` in the dashboard. Also note that TokZip saves wire bytes and upload time (byte-identical restoration), not LLM token counts.

## Rollback / Disconnect

Removing this plugin does not uninstall TokZip or its local CA. To temporarily bypass acceleration, launch the original AI tool directly or switch mode to `bypass` at `http://127.0.0.1:10829`. For clean removal of local CA, data directory, and server service, follow Section 8 of `AI_DEPLOY.md`.
