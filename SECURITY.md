# Security Policy

## Reporting a Vulnerability

If you discover a security vulnerability in TokZip, please report it **privately** rather than opening a public GitHub issue:

- Open the repository's **Security** tab on GitHub (`https://github.com/wangwingzero/tokzip/security/advisories`) and choose **Report a vulnerability**.
- Include the version (`tokzip-client -version` / `tokzip-server -version`), affected component (`tokzip-client`, `tokzip-server`, `tokzip-launch`, or `internal/protocol`), OS/architecture, and a minimal reproduction.

Fixes land on `main` and in the next tagged release.

---

## Threat Model & Security Boundaries

TokZip sits between your local AI coding tools and your own remote relay server (`tokzip-server`) to deduplicate repeated long-context payloads across WAN links. Below is the exact contract for what TokZip handles, isolates, and refuses.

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

- `tokzip-client` performs automatic missing-chunk self-heal retries (up to 3 attempts) **only** when `tokzip-server` rejects a frame before invoking the upstream API with both `HTTP 428 Precondition Required` and the explicit header `X-TokZip-Missing: 1`.
- `tokzip-server` strips `X-TokZip-Missing` and `X-Relay-Encoding` from upstream API responses before forwarding response headers back to the client, so an upstream service cannot trick the client into replaying a POST request or spoofing downlink decompression.
- Upstream 4xx/5xx application errors are returned as-is and never replayed.

### 4. RAM-Only Deduplication Storage & Privacy

- **Zero Disk Persistence of Payloads**: Server chunk cache (`ChunkCache`), recipe cache (`RecipeCache`), client known-hash index (`KnownSet`), and optional satellite image slimming cache (`SlimCache`) live exclusively in bounded in-memory LRU structures with TTL expiration. Payloads are never written to disk and vanish immediately on process restart or exit.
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
- **Fail-Open Availability**: If the relay is unreachable or fails, a 30-second circuit breaker automatically fails open to direct / upstream SOCKS5 forwarding so your AI tools stay usable.

### 7. Deployment Trust Boundary (Single-Owner Relay in v1.0)

- TokZip v1.0.0 uses a single shared in-memory chunk LRU per `tokzip-server` instance protected by a 256-bit PSK, intended for **single-owner / single-trust-boundary** personal deployments.
- **Do not share a single `tokzip-server` instance across mutually untrusted tenants.** If multiple independent users need relays, run separate `tokzip-server` processes with distinct PSKs and TLS certificates per trust boundary.

### 8. Honest Scope Reminder

TokZip saves **network wire bytes and upload time** by reconstructing the exact original HTTP request on the relay (except when opt-in `satellite` lossy image slimming is explicitly enabled). It does **not** reduce LLM input tokens or API billing; it complements provider-side prompt caching.
