# TokZip

[![MIT License](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Go 1.24+](https://img.shields.io/badge/Go-1.24%2B-00ADD8?logo=go&logoColor=white)](go.mod)
[![GitHub Release](https://img.shields.io/github/v/release/wangwingzero/tokzip?label=Release)](https://github.com/wangwingzero/tokzip/releases/latest)

[简体中文](README.md) | **English**

**TokZip** is a zero-dependency Go WAN deduplication accelerator built for AI coding assistants and long-context agents. By running FastCDC content-defined chunking and Recipe Δ diffing locally and reconstructing full requests in RAM on a nearby relay VPS, it cuts repeat context uploads by **92%–99.6%** without changing a single token sent to the LLM.

> **Important Note (Saves Wire Bytes & Upload Time, NOT LLM Tokens or API Bills)**: TokZip optimizes only the WAN transport between your machine and your relay. The upstream LLM receives a **100% byte-identical request**, so token billing is unchanged and provider **prompt caching** stays completely intact.

![TokZip Architecture](docs/architecture.png)

> *The infographic above (in Chinese) illustrates how TokZip replaces repeated multi-megabyte context uploads with 32-byte chunk fingerprints and delta recipes over slow or high-latency networks, while reconstructing byte-identical HTTPS requests at the relay.*

## One-Paste AI Auto-Deploy (Send to Any AI Coding Agent)

Paste the prompt below into **Antigravity, Claude Code, Codex, or Cursor** (any AI coding agent with terminal/SSH access). It will ask 5 pre-flight questions, download and verify official Release binaries, configure both relay and local proxy safely, run automated acceptance tests, and hand back your live dashboard. This repo also ships a native plugin bundle under [`plugins/tokzip/`](plugins/tokzip/) (`setup` and `doctor` skills, compatible with Claude Code & Codex plugin marketplaces):

```text
Please deploy TokZip from https://github.com/wangwingzero/tokzip.
First read AI_DEPLOY.md (https://raw.githubusercontent.com/wangwingzero/tokzip/main/AI_DEPLOY.md) and follow it strictly:
1. Before changing any local or server configuration, ask me the 5 mandatory pre-flight questions in Section 1 and wait for my answers.
2. Download prebuilt binaries from https://github.com/wangwingzero/tokzip/releases/latest and verify SHA256SUMS.txt (only fall back to git clone + go build if the target platform is unavailable or GitHub Releases is unreachable). Do NOT rewrite the codebase from scratch.
3. Obey all 5 safety red lines: NEVER kill or restart my running local proxy (v2rayN / Clash / mihomo / sing-box / xray), NEVER print or leak relay_psk or private keys, and NEVER patch AI IDE binaries or shortcuts.
4. Complete the VPS relay setup, local client + Name-Constrained CA setup, and the 8-step acceptance checks, then hand back the Web Dashboard URL http://127.0.0.1:10829 along with launch and rollback instructions.
```

## Real-World Benchmarks

Measured on real multi-turn long-context AI coding sessions (byte-for-byte lossless end-to-end):

| Metric | Direct Upstream | With TokZip | Observed Gain |
| --- | --- | --- | --- |
| **122-turn cumulative inference upload** | `140.53 MB` | `10.01 MB` | **-92.88%** (**14.0×** effective upload bandwidth) |
| **Warm turn upload (Turn 2+ typical)** | `2.25 MB` | `8.9 KB` | **-99.6%** (delta hashes + new text only) |
| **FastCDC chunk cache hit rate** | — | `87.2%` | Survives mid-file edits without boundary shift |
| **Downlink streaming Gzip (SSE)** | `1.59 MB` | `859 KB` | **-46.13%** (chunk-level Flush, zero typing lag) |
| **Reliability & relay footprint** | — | `Fail-Open = 0` | **100% lossless**, `~13 MB` relay RAM for the session |

> **Reproduce Locally in ~3 Seconds**: Run `python3 scripts/bench.py` (stdlib-only Python 3 + Go tests, zero third-party deps) to verify multi-turn FastCDC dedup, mutated chunk #0 Recipe Δ, and byte-for-byte lossless restoration locally.

## Core Features

- **FastCDC Content-Defined Chunking (2 KB / 8 KB / 32 KB)**: Deterministic SplitMix64 Gear-Hash cut points keep downstream chunk hashes intact even when code or text is inserted in the middle of a prompt.
- **Recipe Δ Longest-Contiguous-Run Diff (`FindBestRun`)**: Survives per-turn changes to chunk #0 (`requestId`, timestamps, dynamic headers) by matching the longest unchanged interior block run—avoiding retransmission of hundreds of 32-byte hashes.
- **Header Chunk Dedup & Transparent Gzip Unpack**: Filtered request headers deduplicate to a 32-byte hash when warm; pre-gzipped client uploads are decompressed before FastCDC chunking so compression ciphertext never breaks cross-turn alignment.
- **Dual-Lane HTTP/2 (Fast / Bulk)**: Frames `<= 32 KB` use a dedicated fast HTTP/2 pool while larger payloads use a separate bulk pool, preventing head-of-line blocking across concurrent IDE windows or subagents.
- **Zero-Lag Streaming Gzip Downlink**: The relay streams compressible SSE/JSON responses with `gzip.BestSpeed` and flushes every read buffer immediately, saving ~46% downlink bytes without buffering tokens.
- **Embedded Zero-CDN Web Dashboard (`:10829`)**: Single-file dark dashboard embedded via Go `//go:embed` (zero external fonts/CDNs) displaying cumulative & warm-turn savings, chunk hit rate, last 200 requests, and live mode switching—plus an optional flicker-free Windows PowerShell TUI (`scripts/monitor.ps1`).
- **Zero-Intrusion Launcher (`tokzip-launch`)**: Never touches IDE binaries or system-wide proxy settings; auto-starts `tokzip-client`, injects `HTTP_PROXY`/`HTTPS_PROXY`/`NODE_EXTRA_CA_CERTS`, and supports `--exec` for any IDE, CLI, or third-party account switcher.
- **Configurable Multi-Provider Domains (`target_domains`)**: Ready for Antigravity / Gemini out of the box and easily extended to OpenAI (`api.openai.com`), Anthropic (`api.anthropic.com`), or custom API endpoints.
- **Upstream Proxy or Direct Mode**: Chains cleanly with an existing local SOCKS5 proxy (`127.0.0.1:10808`) or runs standalone with `upstream_socks5: "direct"` and `direct_relay: true`.
- **192 MB RAM NAT LXC Ready**: `--low-mem` mode (`GOMEMLIMIT=68MiB`, `GOGC=35`, `-cache-mb 32 -cache-ttl 4h -max-recipes 64 -max-reconstruct 2` + Alpine OpenRC `supervisor="supervise-daemon"` auto-respawn) with streaming low-memory reconstruction pairs with `sing-box 1.12+` loopback routing for **zero exposed public ports**.

## Security & Zero-Intrusion Model

- **Cryptographically Scoped Local CA**: The user-store root CA enforces **X.509 Name Constraints** (`PermittedDNSDomainsCritical = true`) restricted strictly to your allowlisted AI API domains. It cannot issue valid certificates for banking, email, or OAuth login hosts; all non-allowlisted and non-443 traffic passes through untouched with zero MITM.
- **Hardened Stealth Relay**: Enforces **TLS 1.3**, mandatory leaf certificate **SHA-256 pinning** on the client, and a 256-bit `X-Relay-Auth` PSK verified in constant time. Unauthenticated requests or unknown paths silently return **`HTTP 404`**.
- **RAM-Only Cache & Secret Redaction**: Chunks and recipes live solely in bounded in-memory LRU caches with TTL—never written to disk. Request logs strip query strings and never print tokens, prompts, or keys; dashboard endpoints (`/stats`, `/relay-health`) never expose `relay_psk` or private keys.
- **30-Second Circuit Breaker Fail-Open**: If the relay becomes unreachable, TokZip trips a 30-second circuit breaker and fails open to your upstream proxy or direct connection automatically. Launching your original IDE shortcut bypasses TokZip instantly.

See [`SECURITY.md`](SECURITY.md) for the full threat model, `0600` file permission requirements, and vulnerability reporting policy.

## Positioning: TokZip vs. Reverse-Proxy Tools

Compared with plain HTTP reverse-proxy compressors such as the excellent Rust project [`rath/portway`](https://github.com/rath/portway), TokZip targets a complementary sweet spot:

| Dimension | TokZip (Transparent Proxy + FastCDC Chunks) | Reverse-Proxy Approaches (e.g. `rath/portway`) |
| --- | --- | --- |
| **Client Coverage** | Transparent `HTTP CONNECT` / `SOCKS5` + Name-Constrained CA + `tokzip-launch` covers **Antigravity Desktop IDE / Electron apps** and CLIs alike; chains local SOCKS5 proxies or runs direct | Zero-CA setup for CLIs supporting base-URL overrides (`ANTHROPIC_BASE_URL`, `CLOUD_CODE_URL`), without transparent `CONNECT` proxying for desktop IDEs |
| **Dedup & RAM Footprint** | **O(unique 8 KB chunks)** RAM + `FindBestRun` surviving mutating chunk #0 & mid-history edits + binary-unpacked inline images; runs smoothly on **192 MB NAT LXC** hosts | Stores full prior bodies as reference dictionaries (`O(N full bodies)` RAM) using standard RFC 9842 `dcz` |
| **Security & Platforms** | Built-in **TLS 1.3 + pinned SHA-256 + 256-bit PSK (404 stealth)** (no external nginx/Caddy needed), **30s Fail-Open**, zero-CGO **Windows / macOS / Linux** binaries | Typically pairs with an external TLS/auth gateway; shines on macOS/Linux when zero-CA CLI base-URL overrides are all you need |

## Quick Manual Start

For full cross-platform steps, 192 MB NAT LXC zero-port routing, custom domains, and troubleshooting, see [`AI_DEPLOY.md`](AI_DEPLOY.md).

### 1. Install the Relay Server (Linux VPS)

```bash
# Tier A: Standard VPS (>= 512 MB RAM, public TCP port 18443)
curl -fsSL https://raw.githubusercontent.com/wangwingzero/tokzip/main/scripts/install-server.sh \
  | sudo sh -s -- --listen 0.0.0.0:18443 --san YOUR_VPS_IP_OR_DOMAIN

# Tier B: 192 MB RAM NAT LXC / Alpine OpenRC (loopback-only for sing-box forwarding; omit sudo if already root on Alpine)
curl -fsSL https://raw.githubusercontent.com/wangwingzero/tokzip/main/scripts/install-server.sh \
  | sudo sh -s -- --listen 127.0.0.1:18443 --san relay.internal.example --low-mem
```

The installer downloads `tokzip-server` from GitHub Releases, verifies `SHA256SUMS.txt`, creates a `0600` 256-bit `psk.key`, generates a self-signed TLS 1.3 cert, starts the service (`systemd` or Alpine `OpenRC`), and prints `CERT_SHA256`.

### 2. Configure the Local Client & Scoped Root CA

Download `tokzip-client` and `tokzip-launch` from [GitHub Releases](https://github.com/wangwingzero/tokzip/releases/latest), verify `SHA256SUMS.txt`, and place them in `%LOCALAPPDATA%\tokzip\` (Windows) or `~/.local/share/tokzip/` (macOS/Linux).

Copy [`configs/config.example.json`](configs/config.example.json) (upstream SOCKS5) or [`configs/config.direct.example.json`](configs/config.direct.example.json) (standalone direct mode) to `config.json`, fill in your relay URL, `relay_psk`, and `relay_cert_sha256`, then generate and trust the Name-Constrained CA:

```bash
# macOS example (see AI_DEPLOY.md for Windows certutil and Linux trust commands)
~/.local/share/tokzip/tokzip-client -gen-ca
security add-trusted-cert -d -r trustRoot -k ~/Library/Keychains/login.keychain-db ~/.local/share/tokzip/certs/ca.cer
~/.local/share/tokzip/tokzip-client -verify-ca
```

### 3. Launch Without Modifying Your IDE

```bash
# Launch default IDE (auto-starts tokzip-client on 127.0.0.1:10828)
~/.local/share/tokzip/tokzip-launch

# Or wrap any AI IDE, CLI, or third-party account switcher via --exec
~/.local/share/tokzip/tokzip-launch --exec /path/to/your-ai-tool
```

Open **`http://127.0.0.1:10829`** in your browser for live savings, chunk hit rates, and request logs.

> **Verification Discipline (`doctor` Rule)**: A green `/healthz` only proves the plumbing is up. Always send at least **2 real long-context turns** and verify **`chunk_hit_percent > 0`** (typically 80%+, with Turn 2+ upload savings of 90%–99.6%) before declaring deployment complete.

## Documentation & Links

- [`AI_DEPLOY.md`](AI_DEPLOY.md) — Structured AI Agent Deployment Playbook (pre-flight Q&A, safety red lines, Tier A/B VPS setup, Windows/macOS/Linux setup, custom domains, pitfalls, 8-step acceptance tests, uninstall)
- [`SECURITY.md`](SECURITY.md) — Threat model, cryptographic constraints & vulnerability reporting
- [`plugins/tokzip/`](plugins/tokzip/) — Native AI plugin bundle (`setup` & `doctor` skills for Claude Code / Codex)
- [`README.md`](README.md) — 简体中文文档
- [`configs/`](configs/) — Example client configs ([`config.example.json`](configs/config.example.json), [`config.direct.example.json`](configs/config.direct.example.json))
- [`scripts/`](scripts/) — Server installer ([`install-server.sh`](scripts/install-server.sh)), reproducible local benchmark ([`bench.py`](scripts/bench.py)) & Windows TUI monitor ([`monitor.ps1`](scripts/monitor.ps1))
- [`LICENSE`](LICENSE) — MIT License
