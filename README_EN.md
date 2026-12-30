# TokZip

[简体中文](README.md) · **English**

## One Windows shortcut for multiple AI tools

Double-click the **TokZip Hub** shortcut to run multiple profiles in one client process. A single dashboard shows local traffic, relay totals, passthrough and live process connections for each profile. Each profile keeps its own configuration, local cache, ports and constrained CA. Hub writes a shared diagnostic log. **Build Hub from the main branch. The v1.1.0 release supports the standalone instructions only.**

You can ask an AI assistant with terminal access to handle setup.

```text
Install and configure TokZip for the AI tools I use. Follow this guide:
https://raw.githubusercontent.com/wangwingzero/tokzip/main/AI_DEPLOY.md
Ask only for essential details. Explain the changes and wait for my approval before proceeding.
Verify that acceleration works and explain how to revert. On Windows, prefer a Hub build and desktop shortcut from a single main-branch commit. Check separately whether I want it to start at sign-in.
```

TokZip reduces repeated uploads of long conversations, code and files, especially on slow or metered connections. **It saves network bytes, not model tokens or API charges.** You need a trusted Linux relay or access to a compatible one.

## After setup

1. **Open the dashboard.** The desktop shortcut starts or reuses the process for the same `hub.json` and opens the [local dashboard](http://127.0.0.1:10849/) at the example address. Closing the browser leaves the profiles running.
2. **Use your usual tools.** Claude, Codex and DSH can share Magpie's outbound route when they already use that gateway. Check other CLIs, extensions and remote workspaces separately. Keep Antigravity on its configured proxy or external launcher. Hub leaves the system proxy, IDE files and approved decryption scope unchanged.
3. **Check savings.** Send two long requests with repeated context in one conversation. Confirm successful replies, new accelerated requests and fresh chunk hits on the second turn. Live connections and cumulative relay counters alone cannot show which CLI used the gateway.
4. **Pause or resume.** `-hub <hub.json> -pause` writes a `hub.json.paused` marker, keeps local proxies available, forwards new connections unchanged and restores only the Magpie proxy setting still managed by Hub. Background startup respects the marker. Reopening the desktop shortcut (`-open`) resumes acceleration. The dashboard's pause-refresh control affects page updates only.

The dashboard separately counts established passthrough tunnels and live bytes in each direction. Encrypted passthrough produces no HTTP records and contributes nothing to reported savings. The relay dial setting describes the connection to the relay. Proxy detection helps select a relay by the configured upstream node.

In Windows auto mode, the detector polls every 10 seconds with a 4-second timeout and shares a 5-second OS probe cache across Hub profiles. Transient `netsh` timeouts preserve the last valid cost state and SSID for up to 30 seconds without flushing idle HTTP/2 pools; explicit metered (`Fixed`) grace stays at 20 seconds. A different Wi-Fi profile or an explicit new cost takes effect immediately. Direct relays can opt into a [SOCKS5 fallback](AI_DEPLOY.md#relay-fallback).

Optional `region_auto_direct` reads `network-region.json` written by an external network detector: on SSID-matched compliant overseas networks, relay, direct-small and passthrough traffic automatically dial direct with a pre-write SOCKS5 fallback and 3-minute cooldown. `satellite` mode and blocked regions (`CN/HK/MO/RU/BY/KP/IR/SY/CU`) always stay on upstream SOCKS5. Override at runtime via `POST /route?set=auto|direct|proxy` on the local admin port.

`imgslim` adds a base64-indexed `SlimCache` (isolated by `slim` mode and MIME type so warm hits skip base64 decoding) plus typed pixel fast paths for `RGBA`, `NRGBA` and `YCbCr`. `scripts/hub-watchdog.ps1` monitors every profile `listen_addr` port alongside the admin port and verifies `/api/status` JSON health before restarting a live Hub process.

In the standalone Windows monitor, press `A` to launch the target GUI or `Q` to close only the monitor. `-MonitorOnly` hides `A`. See the [standalone instructions](AI_DEPLOY.md#entrypoints) for CLIs, Store apps, macOS and Linux.

## Set up Windows Hub

Prepare a separate `config.json`, CA and pair of ports for each profile using the [deployment guide](AI_DEPLOY.md#windows-hub). Save the [example manifest](configs/hub.example.json) as `hub.json` in a new Hub directory, adjust paths and remove unused profiles. `data_dir` resolves relative to the manifest. Bind every listener to `127.0.0.1` and assign a unique port to each, including the Hub dashboard. Profile directories need no client executables.

From the repository root at the same main-branch commit, use Windows PowerShell and Go 1.24+ to build a GUI executable without a console. For terminal output, build a separate console executable by omitting `-ldflags="-H=windowsgui"`.

```powershell
$HubDir = Join-Path $env:LOCALAPPDATA 'tokzip-hub'
go build -trimpath -ldflags="-H=windowsgui" -o "$HubDir\tokzip-client.exe" ./cmd/tokzip-client
if ($LASTEXITCODE -ne 0) { throw 'Hub build failed' }
.\scripts\new-shortcut.ps1 -Name 'AI' -DataDir $HubDir -HubConfig "$HubDir\hub.json"
```

The desktop shortcut runs `tokzip-client.exe -hub <hub.json> -open`. For optional sign-in startup, create a second shortcut with `-Background` and a new `-OutputPath` in the current user's Startup folder. It omits `-open`. At most one profile can set `magpie_cli` to the absolute local path of a Magpie CLI supporting `settings get proxy` and `settings set proxy`. Hub sets its SOCKS5 address only if the setting is empty. Existing third-party proxies are preserved. `start_tray` is optional.

## Which agents work?

For Antigravity, Claude Code, Codex, DSH and other agents, configure the **actual launch method and inference API host**, not just the product name. GUI and CLI versions can use different proxy settings, trust stores and protocols.

- The target process must route HTTPS API calls through a local HTTP `CONNECT` or SOCKS5 proxy and trust the domain-constrained local CA. Allowlist only real inference hosts, never login or OAuth domains.
- TokZip targets ordinary HTTPS requests and streaming SSE replies. WebSockets, certificate pinning, clients that ignore proxies and separate trust stores are not universally supported. If a connection cannot be verified, keep the original route rather than disabling certificate checks.

## How it works

The client splits requests into content-defined chunks with FastCDC. The first turn sends mostly new chunks. Later turns use fingerprints and delta recipes to reference content cached in relay memory. The relay reconstructs the request and forwards it to the model. Less repetition and smaller caches generally mean lower savings. Use a trusted relay: it can read reconstructed requests. Examples preserve original images by default. Lossy conversion requires both `satellite` mode and explicit `image_slim_enabled` opt-in.

Suppose you edit one line at the start of a long file. Fixed-size chunks would shift throughout the file, but FastCDC can recover matching boundaries based on content. TokZip then references a whole run of unchanged chunks instead of resending every fingerprint. Small deltas and large uploads use separate connection pools, and streaming replies are forwarded as they arrive. Run `python3 scripts/bench.py` on a development machine to check reconstruction and bytes sent on synthetic inputs, not to predict savings for a particular agent.

**Duplicate submission protection is on by default.** TokZip can retry or fall back only before submission or when a marked relay `428` / `413` confirms no forwarding. If the outcome is unknown, it returns `502` without replaying the request. The 30-second breaker affects later requests only. Agent retries and manual retries can still incur duplicate charges, so check the original outcome first. Bodies over 64 MiB or with unsupported encodings go intact through the configured upstream.

<details>
<summary>For setup: launching, verification and small relays</summary>

- **Windows shortcut:** From the repository root run `.\scripts\new-shortcut.ps1 -Name 'Claude Code' -DataDir 'C:\Apps\tokzip-claude' -MonitorOnly` to create a desktop `.lnk`. `-MonitorOnly` skips desktop tracking for CLIs or Store apps. For a regular GUI use `-TargetExe 'C:\Apps\agent.exe'` instead. For the web dashboard choose `-OpenDashboard`, never together with `-TargetExe`. `.\scripts\monitor.ps1 -Once` gives a read-only snapshot. Do not mix TokZip and AGY monitors or instances.
- **Separate instances:** Point client `-data-dir` and launcher `--client-dir` at the same directory. The launcher reads `listen_addr` automatically. Use separate ports for different instances. `--exec` is non-blocking by default. For interactive CLIs use `tokzip-launch --wait --exec <program> -- <arguments>`. `--no-start` prevents client startup; `--dry-run` only previews the launch.
- **Broadband** defaults to bypass when `auto` finds no `match_hosts` match. On main, opt in with `auto_broadband` for the profile or `-auto-broadband` for a standalone client. Only an unmatched profile in `auto` can fall back to a relay explicitly marked `default: true` and `broadband_dedup: true`. Manual overrides take priority. For a first test, you can also select `broadband-dedup`, verify `effective_mode` and `active_relay` in `/stats`, then reconnect. The default minimum is 64 KiB per request.
- **Shared 128 MB / 15% CPU:** `--micro` limits the chunk cache and decompressed inner frame to 8 MiB each, allows one reconstruction at a time and disables extra downlink Gzip. The 32 MiB Go memory target is not an RSS cap or a CPU quota guarantee. Verify on the actual host.
- **Versions and upgrades** require checking [available release assets](https://github.com/wangwingzero/tokzip/releases) and checksums. Pair the [standalone v1.1.0 build](https://github.com/wangwingzero/tokzip/blob/v1.1.0/AI_DEPLOY.md) with scripts from its tag. Upgrade the relay first without changing its profile. Verify all clients are updated before enabling `--micro` or the new `--low-mem` limits. Older clients pass relay budget `413` errors through to callers.

</details>

[Setup and removal](AI_DEPLOY.md) · [Security boundaries](SECURITY.md) · [Example configs](configs/) · [AI plugins](plugins/tokzip/) · [Architecture diagram](docs/architecture.png) · [MIT license](LICENSE)

Community & Acknowledgements: [LINUX DO](https://linux.do/)
