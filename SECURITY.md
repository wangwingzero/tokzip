# Security Policy

## Reporting a Vulnerability

If you discover a security vulnerability in TokZip, please report it **privately** rather than opening a public GitHub issue:

- Open the repository's **Security** tab on GitHub (`https://github.com/wangwingzero/tokzip/security/advisories`) and choose **Report a vulnerability**.
- Include the version (`tokzip-client -version` / `tokzip-server -version`), affected component (`tokzip-client`, `tokzip-server`, `tokzip-launch`, or `internal/protocol`), OS/architecture, and a minimal reproduction.

Fixes land on `main` and in the next tagged release.

---

## Threat Model & Security Boundaries

TokZip sits between your local AI coding tools and your own remote relay server (`tokzip-server`) to deduplicate repeated long-context payloads across WAN links. These behaviors describe the current source, not every published binary. Upgrade the relay without changing its resource profile, then upgrade **all clients** before applying new `--micro` or `--low-mem` limits. Older clients pass relay budget `413` errors to callers instead of recognizing the fallback marker.

### 1. Local X.509 Name-Constrained CA (Cryptographic Domain Lock)

Because desktop AI IDEs (such as Electron-based editors and their language servers) often cannot override API base URLs, `tokzip-client` operates as a local transparent HTTP `CONNECT` / SOCKS5 proxy (`127.0.0.1:10828`) backed by a locally generated root certificate (`TokZip Local WAN Accelerator CA`):

- **Cryptographic Name Constraints**: `tokzip-client -gen-ca` generates an ECDSA P-256 CA with `BasicConstraintsValid = true`, `MaxPathLenZero = true` (cannot mint intermediate CAs), and X.509 `PermittedDNSDomains` strictly set to the configured `target_domains` allowlist with `PermittedDNSDomainsCritical = true` by default.
- **No Wildcards, No IP Literals, No Auth Domains**: `NormalizeDomains` rejects wildcards (`*`), paths, ports, and IP literals. Never add identity/OAuth/login domains (such as `accounts.google.com`, `oauth2.googleapis.com`, or `auth0.com`) to `target_domains`.
- **Zero-MITM Passthrough**: Any host outside the active domain allowlist (intersection of `config.json` `target_domains` and `ca.cer` `PermittedDNSDomains`) and any port other than `443` is forwarded verbatim at the raw TCP layer without TLS termination.
- **Local Verification**: `tokzip-client -verify-ca` validates leaf certificates signed by the local CA against the operating system's `SystemCertPool` without `InsecureSkipVerify`.

### 2. Client-to-Relay Transport & Authentication

Every hop between `tokzip-client` and `tokzip-server` enforces four layers of defense:

- **TLS 1.3 Only**: Both `tokzip-server` and `tokzip-client` enforce `MinVersion: tls.VersionTLS13`.
- **Pinned Certificate Fingerprint**: `tokzip-client` verifies the relay's leaf certificate against the exact `relay_cert_sha256` configured in `config.json` (`VerifyPeerCertificate`), eliminating dependence on external CAs or public DNS hijacking.
- **256-bit Pre-Shared Key + 404 Stealth**: Every `/v1/relay` and `/healthz` request must carry `X-Relay-Auth` verified via constant-time comparison (`crypto/subtle.ConstantTimeCompare`). Unauthenticated requests and unknown paths return an identical silent `HTTP 404`.
- **Server-Side Upstream Allowlist (Anti-SSRF)**: `tokzip-server` only forwards reconstructed requests to `https://` hosts present in its explicit `-allowed-domains` allowlist; all other targets are rejected with `HTTP 403`. `X-Relay-Auth` is always stripped before dialing upstream APIs.

### 3. Replay & Header-Injection Safety

- A client may fall back to its configured upstream (SOCKS5 or direct) only before submission or after the relay explicitly confirms it has not forwarded the request. Bodies over 64 MiB and unsupported content encodings bypass deduplication intact, not as a truncated prefix.
- `428` plus `X-TokZip-Missing: 1` authorizes bounded missing-chunk repair. An unmarked `428` clears the client's cache hints for future requests without retrying the current one.
- `413` permits fallback only with `X-TokZip-Bypass: 1` and the matching per-attempt `X-TokZip-Frame` receipt. Old relays without this confirmation cannot authorize a retry. The relay strips both headers, `X-TokZip-Missing` and `X-Relay-Encoding` from provider responses.
- If submission may have occurred but no response is available, the client returns `502` without resending. This does **not** prove that the provider did not process or bill the request. Check the original outcome before any manual retry. A stream interrupted after response headers cannot be replaced by a fresh response; it is not replayed either.

### 4. RAM-Only Deduplication Storage & Privacy

- **In-memory caches**: The relay keeps chunks and recipes in bounded memory caches with expiration. The client's known-hash index and optional image cache also live in memory. TokZip does not persist these caches across restarts. The relay reconstructs the provider request in plaintext in memory; use a relay you trust.
- **Zero Body / Credential Logging**:
  - `tokzip-client` and `tokzip-server` logs record only operational metadata (sanitized URL path without query string, byte counts, chunk/recipe stats, HTTP status, elapsed latency, and error summaries).
  - Request bodies, response bodies, prompt text, `Authorization` headers, cookies, API keys, and `relay_psk` are **never** written to logs or returned by `GET /stats` or `GET /relay-health`.
  - Relay health error strings actively redact `relay_psk` and `relay_cert_sha256` before rendering in the local dashboard.
  - Note: URL paths (without query strings) are recorded in local in-memory history and logs; avoid embedding secrets inside URL paths.

### 5. Private File Permissions

Keep all private keys and PSK-bearing files restricted to owner-only access (`0600` on Unix / current-user ACL on Windows):

| File | Sensitivity | Expected Mode |
| --- | --- | --- |
| `<data-dir>/certs/` | Local CA directory | `0700` |
| `<data-dir>/certs/ca.key` | Local Name-Constrained CA private key | `0600` |
| `<data-dir>/config.json` | Contains `relay_psk` | `0600` (recommended) |
| `/opt/tokzip/psk.key` | Relay 256-bit pre-shared key | `0600` |
| `/opt/tokzip/server.key` | Relay TLS 1.3 private key | `0600` |

Never commit `config.json`, `psk.key`, `ca.key`, or `server.key` to version control or paste their contents into chats, issue trackers, or terminal recordings.

### 6. Local Zero-Intrusion Boundary & Fail-Open

- **Loopback-Only Local Listeners**: `tokzip-client` binds `127.0.0.1:10828` (proxy) and `127.0.0.1:10829` (dashboard/admin) by default. Do **not** bind `admin_addr` to `0.0.0.0` or a LAN interface, as the local admin API (`GET /stats`, `POST /mode`, `GET /relay-health`) has no inbound authentication.
- **Zero IDE Patching**: `tokzip-launch` injects proxy and `NODE_EXTRA_CA_CERTS` environment variables externally without altering IDE binaries or global OS proxy settings.
- **Circuit breaker**: When tripped, the 30-second breaker routes subsequent requests via the configured upstream. It never authorizes replay of a request whose outcome is unknown. `/stats` separates `fail_open_requests`, `uncertain_requests` and `stream_errors`; check the current session rather than a lifetime total alone.

### 7. Deployment Trust Boundary (Single-Owner Relay)

- A `tokzip-server` instance uses a shared in-memory chunk cache and PSK, intended for **single-owner / single-trust-boundary** personal deployments.
- **Do not share a single `tokzip-server` instance across mutually untrusted tenants.** If multiple independent users need relays, run separate `tokzip-server` processes with distinct PSKs and TLS certificates per trust boundary.

### 8. Honest Scope Reminder

TokZip targets **network wire bytes and upload time**, not token billing. The examples set `image_slim_enabled` to `false`. When explicitly enabled, effective `satellite` mode (including automatic selection) may resize or re-encode images as JPEG, changing provider input and possibly billing or cache behavior. Leave the option off or select `satellite-lossless` when original images matter.

The `--micro` and `--low-mem` profiles constrain cache, inner-frame size and reconstruction concurrency. `GOMEMLIMIT` is a Go runtime soft target, not an RSS cap; `GOMAXPROCS=1` is not a CPU quota. Account for shared services and check actual resource usage before increasing load. See [resource profiles](AI_DEPLOY.md#resources).
