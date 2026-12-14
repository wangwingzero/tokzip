# TokZip v1.1.0

[简体中文](README.md) · **English**

## Let AI set it up. Double-click to open it on Windows.

**No need to pick a download or edit configuration files.** Skip the `amd64` and `arm64` filenames. Copy the text below to an AI assistant with terminal access so it can select, download and verify the right files.

```text
Install and configure TokZip for the AI tools I use. Follow this guide:
https://raw.githubusercontent.com/wangwingzero/tokzip/main/AI_DEPLOY.md
Ask only for essential details. Explain the changes and wait for my approval before proceeding.
Verify that acceleration works, explain how to revert, and create a desktop monitor shortcut on Windows.
```

After setup, **double-click the TokZip monitor shortcut on your Windows desktop**. You don't need the assistant each time. For a CLI, macOS or Linux, use the launch instructions it provides.

TokZip reduces repeated uploads of long conversations, code and files, especially on slow or metered connections. **It saves network bytes, not model tokens or API charges.** You need a trusted Linux relay or access to a compatible one.

## After setup

1. **On Windows, double-click the TokZip desktop monitor.** It starts or reuses the configured local client. Leave the window open if you like. Press `Q` to quit only the monitor, not the background client or agent.
2. **Desktop app:** Press `A` to launch the configured GUI, or Antigravity if no target was set. **CLI or Store app:** Use the separate launch method your assistant provided. Monitor-only mode hides `A`. An already running app may not pick up new proxy settings.
3. **Check the result:** Send two long requests with repeated context in the same conversation. Confirm successful replies, new accelerated requests and new chunk hits on the second turn. Opening the dashboard only proves the admin interface is reachable.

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
- **First broadband check:** Both examples have empty `match_hosts`. On ordinary broadband, `auto` bypasses the relay without a matching co-located node. Select `broadband-dedup`, verify `effective_mode` and `active_relay` in `/stats`, then reconnect. Use at least 64 KiB per request by default. Compare `accelerated_requests`, `warm_requests` and errors before and after both turns, not just historical totals.
- **Shared 128 MB / 15% CPU:** `--micro` limits the chunk cache and decompressed inner frame to 8 MiB each, allows one reconstruction at a time and disables extra downlink Gzip. The 32 MiB Go memory target is not an RSS cap or a CPU quota guarantee. Verify on the actual host.
- **Versions and upgrades:** This page describes the v1.1.0 source. Check [available release assets](https://github.com/wangwingzero/tokzip/releases) and checksums before installing. Use matching versions for fresh installs. For upgrades, update the relay first without changing its profile. Verify all clients are updated before enabling `--micro` or the new `--low-mem` limits; older clients pass relay budget `413` errors through to callers.

</details>

[Setup and removal](AI_DEPLOY.md) · [Security boundaries](SECURITY.md) · [Example configs](configs/) · [AI plugins](plugins/tokzip/) · [Architecture diagram](docs/architecture.png) · [MIT license](LICENSE)

Community & Acknowledgements: [LINUX DO](https://linux.do/)
