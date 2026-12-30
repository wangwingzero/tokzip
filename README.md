# TokZip

**简体中文** · [English](README_EN.md)

## Windows 用一个入口管理多个 AI 工具

双击桌面的 **TokZip 统一入口（Hub）**，一个客户端进程就能运行多个通道，并在同一页显示每个通道的本机流量、远端累计、透传和实际进程连接数。各通道的配置、本机缓存、端口和受限证书相互独立，诊断日志由 Hub 统一记录。**Hub 需要主线源码构建，v1.1.0 发布包只适用单实例教程。**

把这段话发给能操作终端的 AI 助手即可。

```text
请按这份手册，为我常用的 AI 工具安装并配置 TokZip：
https://raw.githubusercontent.com/wangwingzero/tokzip/main/AI_DEPLOY.md
只问必要信息，说明改动并等我同意后再执行。帮我验证加速效果，告诉我怎么恢复原设置。
如果是 Windows，优先用同一主线提交构建统一入口，给我一个桌面快捷方式。请单独确认是否需要登录自启。
```

TokZip 减少 AI 编程助手反复上传长对话、代码和文件的流量，适合上传慢或按流量计费的网络。**省的是传输字节，不是模型 Token 或 API 账单。** 需要一台你信任的 Linux 中继，或已有的兼容中继。

## 配好后怎么用

1. **打开看板。** 桌面入口会启动或复用同一份 `hub.json` 对应的进程，打开[本地看板](http://127.0.0.1:10849/)（示例地址）。关闭浏览器后通道继续运行。
2. **使用原有工具。** 通过 Magpie 上网的 Claude、Codex、DSH 可共用其出口。其他 CLI、扩展和远程工作区要分别确认实际路径。Antigravity 继续用已配代理或外部启动器。Hub 不改系统代理、IDE 文件或解密域名。
3. **验证省流。** 同一会话连续发两轮有重复内容的长请求，检查正常回复、加速请求增量和第二轮新增的块命中。进程连接数和远端累计都无法单独证明某个 CLI 的请求经过该网关。
4. **暂停与恢复。** `-hub <hub.json> -pause` 写入 `hub.json.paused` 标记，保留可用的本地代理，让各通道的新连接临时无损透传，并撤回仍由 Hub 管理的 Magpie 代理设置。登录后台启动保留暂停状态。再次双击桌面入口（`-open`）会恢复运行。看板的「暂停刷新」只暂停页面更新。

看板单列已建立的透传连接和实时上下行字节。透传保留原始加密，流量不计入 HTTP 请求明细或节省量。「中继拨号」显示连接中继时使用的路径。「节点识别」仅用于按已配置的上游节点选择中继。

Windows 自动模式默认每 10 秒检测网络状态（单次超时 4 秒，Hub 内多通道共享 5 秒探测缓存）。`netsh` 瞬时超时时最多保留最近一次有效计费状态与 SSID 30 秒，避免空闲 HTTP/2 连接池被误清空；`Fixed` 计费宽限保持 20 秒。确认切换 Wi-Fi 或读到明确的新费用类型后立即更新。直连中继可按需启用 [SOCKS5 备用路径](AI_DEPLOY.md#relay-fallback)。

可选的 `region_auto_direct` 会读取外部网络检测器写入的 `network-region.json`：当 `SSID` 匹配且处于合规海外地区时，中继、小请求和透传自动优先直连，并在请求字节发出前失败时回退上游 SOCKS5（冷却 3 分钟）；`satellite` 模式以及 `CN/HK/MO/RU/BY/KP/IR/SY/CU` 等受限地区始终强制走上游 SOCKS5。运行时可通过本机管理端口 `POST /route?set=auto|direct|proxy` 手动切换。

`imgslim` 现为 `SlimCache` 增加 Base64 索引快查（按 `slim` 开关与 MIME 隔离，热命中跳过 Base64 解码）并为 `RGBA`/`NRGBA`/`YCbCr` 提供直接像素缩放路径。`scripts/hub-watchdog.ps1` 默认监控 `hub.json` 中的全部通道监听端口与管理端口，强杀前先做 `/api/status` JSON 二次复核（避免误杀健康进程）。

使用单实例版时，Windows 监控台的 `A` 启动目标 GUI，`Q` 只退出监控，`-MonitorOnly` 隐藏 `A`。命令行、商店应用、macOS 和 Linux 按[独立启动说明](AI_DEPLOY.md#entrypoints)使用。

## 配置 Windows 统一入口

先按[部署手册](AI_DEPLOY.md#windows-hub)准备每个通道的 `config.json`、证书和独立端口。将[示例清单](configs/hub.example.json)另存为新建 Hub 目录下的 `hub.json`，改好路径并移除未用通道。`data_dir` 相对于清单解析。所有监听地址均使用 `127.0.0.1`，包括看板在内的端口互不重复。各通道目录不需要自己的客户端程序。

在同一主线提交的仓库根目录，用 Windows PowerShell 和 Go 1.24+ 构建无控制台窗口的客户端。需要查看命令行输出时另建普通版本，去掉 `-ldflags="-H=windowsgui"`。

```powershell
$HubDir = Join-Path $env:LOCALAPPDATA 'tokzip-hub'
go build -trimpath -ldflags="-H=windowsgui" -o "$HubDir\tokzip-client.exe" ./cmd/tokzip-client
if ($LASTEXITCODE -ne 0) { throw 'Hub build failed' }
.\scripts\new-shortcut.ps1 -Name 'AI' -DataDir $HubDir -HubConfig "$HubDir\hub.json"
```

桌面入口直接运行 `tokzip-client.exe -hub <hub.json> -open`。登录自启可另建一个带 `-Background` 的快捷方式，指定当前用户启动目录下的新 `-OutputPath`，不带 `-open`。可选的 `magpie_cli` 最多配置在一个通道，填写支持 `settings get proxy` 和 `settings set proxy` 的 Magpie 本地绝对路径。Hub 只在原值为空时设置该通道的 SOCKS5 地址，保留已有第三方代理。`start_tray` 可选。

## 哪些 Agent 能用

Antigravity、Claude Code、Codex、DSH 等都要按**实际启动方式和推理 API 主机**配置，不能只看产品名。GUI 和 CLI 可能使用不同的代理、证书库和协议。

- 目标进程须能通过本地 HTTP `CONNECT` 或 SOCKS5 代理访问 HTTPS API，并信任限定域名的本地 CA。只配置实际推理主机，不把登录、OAuth 域名加入白名单。
- 适合常规 HTTPS 请求和 SSE 流式回复。不保证所有 WebSocket、证书固定、忽略代理或使用独立信任库的连接都能加速。无法验证时保留原连接，不关闭证书校验。

## 为什么能省流

本地客户端用 FastCDC 把请求切成内容块。首轮主要发送新块；后续用指纹和增量清单引用中继内存里已有的内容，中继再还原请求并转交模型。重复越少、缓存越小，收益通常越低。中继能看到还原后的请求，请只使用可信服务器。示例默认保留原图；仅在 `satellite` 模式显式开启 `image_slim_enabled` 才可能有损转码。

例如，第二轮只在一份长文件开头改了一行。固定长度切块会让后面的边界整体错位；FastCDC 按内容找边界，通常能很快重新对齐。TokZip 再用一条引用表示连续复用的块，连那一长串指纹也不必逐个重传。小增量和大上传走独立连接池，流式回复不必等完整正文。可在开发机运行 `python scripts/bench.py` 验证合成样本的还原和传输字节；这不代表真实 Agent 的节省比例。

**默认避免重复提交**：仅在尚未提交、或中继用带协议标记的 `428` / `413` 确认未转发时，TokZip 才能补发或回退。提交结果不明时返回 `502`，不自动重发；30 秒熔断只影响后续请求。Agent 自身或人工重试仍可能重复计费，请先核对原请求。超出 64 MiB 或编码不受支持的请求体完整走已配置上游。

<details>
<summary>给配置者：启动、验收与小型中继</summary>

- **Windows 快捷方式**：在仓库根目录运行 `.\scripts\new-shortcut.ps1 -Name 'Claude Code' -DataDir 'C:\Apps\tokzip-claude' -MonitorOnly`，默认生成桌面 `.lnk`。`-MonitorOnly` 不追踪桌面应用，适合 CLI 或商店应用。普通 GUI 可改用 `-TargetExe 'C:\Apps\agent.exe'`；如只需网页看板可选 `-OpenDashboard`，不要与 `-TargetExe` 并用。`.\scripts\monitor.ps1 -Once` 仅读取一次状态。不要与 AGY 监控台或实例混用。
- **独立实例**：客户端 `-data-dir` 与启动器 `--client-dir` 指向同一目录，启动器自动读取 `listen_addr`。不同实例使用不同端口。`--exec` 默认非阻塞；交互式 CLI 用 `tokzip-launch --wait --exec <程序> -- <参数>`。`--no-start` 不拉起客户端，`--dry-run` 只演练。
- **普通宽带**默认在 `auto` 未匹配 `match_hosts` 时旁路。主线可在通道启用 `auto_broadband`，独立版可传 `-auto-broadband`。只有处于 `auto` 且未匹配时，才会回退到显式配置 `default: true` 和 `broadband_dedup: true` 的中继。手动模式优先。首次也可选 `broadband-dedup`，核对 `/stats` 的 `effective_mode` 和 `active_relay` 后新建连接。每轮默认至少 64 KiB。
- **共享 128 MB / 15% CPU**：可选 `--micro`，块缓存和解压内帧各限 8 MiB，单路重构，关闭额外下行 Gzip。32 MiB 是 Go 内存软目标，不是 RSS 上限，也不保证满足 CPU 配额；须实机验证。
- **版本与升级**请核对[实际发行产物](https://github.com/wangwingzero/tokzip/releases)与校验值。使用 [v1.1.0 单实例版](https://github.com/wangwingzero/tokzip/blob/v1.1.0/AI_DEPLOY.md)时配套同标签脚本。升级先只更新中继、保留原资源档，确认所有客户端更新后再启用 `--micro` 或新版 `--low-mem`，否则旧客户端会把中继限额 `413` 交给调用者。

</details>

[部署与卸载](AI_DEPLOY.md) · [安全边界](SECURITY.md) · [配置示例](configs/) · [AI 插件](plugins/tokzip/) · [原理图](docs/architecture.png) · [MIT 许可](LICENSE)

社区交流与致谢：[LINUX DO](https://linux.do/)
