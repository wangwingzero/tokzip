# TokZip v1.1.0

**简体中文** · [English](README_EN.md)

## AI 负责安装配置，你只管双击使用

**不用自己挑安装包，也不用改配置。** 看到 `amd64`、`arm64` 这些文件名，直接跳过就好。把下面这段话复制给能操作终端的 AI 助手，让它帮你选对版本、下载并校验。

```text
请按这份手册，为我常用的 AI 工具安装并配置 TokZip：
https://raw.githubusercontent.com/wangwingzero/tokzip/main/AI_DEPLOY.md
只问必要信息，说明改动并等我同意后再执行。帮我验证加速效果，告诉我怎么恢复原设置。
如果是 Windows，请在桌面创建能双击打开的监控台快捷方式。
```

配好后，**Windows 用户双击桌面上的 TokZip 监控台即可**，不用每次再找 AI。用命令行、macOS 或 Linux 的朋友，按 AI 给你的启动方式使用。

TokZip 减少 AI 编程助手反复上传长对话、代码和文件的流量，适合上传慢或按流量计费的网络。**省的是传输字节，不是模型 Token 或 API 账单。** 需要一台你信任的 Linux 中继，或已有的兼容中继。

## 配好后怎么用

1. **Windows 双击桌面的 TokZip 监控台**，它会启动或复用对应的本地客户端。窗口可以常开；按 `Q` 只退出监控，不停止后台客户端或 Agent。
2. **桌面应用**：按 `A` 启动配置好的 GUI，未指定目标时默认打开 Antigravity。**命令行或商店应用**：用 AI 配好的专用入口启动；仅监控模式不显示 `A`。已打开的应用不一定会采用新代理。
3. **看是否生效**：同一会话连续发两轮有重复内容的长请求，确认回复正常、加速请求数增加，第二轮出现新的块命中。看板能打开只能说明管理接口可用。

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
- **首次宽带验收**：两份示例的 `match_hosts` 为空，普通宽带下 `auto` 无同地匹配会旁路。先选 `broadband-dedup`，核对 `/stats` 的 `effective_mode`、`active_relay`，再新建连接。默认每轮请求体至少 64 KiB；对照两轮前后的 `accelerated_requests`、`warm_requests` 和错误计数，不用历史累计值代替本次验证。
- **共享 128 MB / 15% CPU**：可选 `--micro`，块缓存和解压内帧各限 8 MiB，单路重构，关闭额外下行 Gzip。32 MiB 是 Go 内存软目标，不是 RSS 上限，也不保证满足 CPU 配额；须实机验证。
- **版本与升级**：本文对应 v1.1.0 源码，安装前核对[实际发行产物](https://github.com/wangwingzero/tokzip/releases)与校验值。新装用匹配版本；升级先只更新中继、保留原资源档，确认所有客户端更新后再启用 `--micro` 或新版 `--low-mem`，否则旧客户端会把中继限额 `413` 交给调用者。

</details>

[部署与卸载](AI_DEPLOY.md) · [安全边界](SECURITY.md) · [配置示例](configs/) · [AI 插件](plugins/tokzip/) · [原理图](docs/architecture.png) · [MIT 许可](LICENSE)

社区交流与致谢：[LINUX DO](https://linux.do/)
