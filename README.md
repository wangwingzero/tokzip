# TokZip

[![MIT License](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Go 1.24+](https://img.shields.io/badge/Go-1.24%2B-00ADD8?logo=go&logoColor=white)](go.mod)
[![GitHub Release](https://img.shields.io/github/v/release/wangwingzero/tokzip?label=Release)](https://github.com/wangwingzero/tokzip/releases/latest)

**简体中文** | [English](README_EN.md)

**TokZip** 是一款专为 AI 编程助手与长上下文 Agent 打造的纯 Go 零依赖广域网去重加速器。它在本地对重复上传的对话上下文做 FastCDC 内容分块与增量差分，在海外中继端纯内存拼装还原，**将重复上传流量削减 92%–99.6%——同时保证送达大模型的每一个 Token 100% 比特级无损一致**。

> **重要说明（省的是公网流量与上传耗时，不是 API Token 账单）**：TokZip 只优化“你的电脑 ↔ 海外中继”之间的弱网/公网传输层，送到云端大模型的请求体 **100% 比特级无损还原**——因此**不会减少大模型计费 Token 数**，同时也**完整保留并兼容各大模型厂商的 Prompt Caching（提示词缓存）**。

![TokZip 原理图解](docs/architecture.png)

## 一键让 AI 自动部署（复制发给任意 AI 编程助手）

无需手动改配置或折腾脚本，直接复制下面这段指令发给 **Antigravity / Claude Code / Codex / Cursor**（任意具备终端/SSH 能力的 AI 编程助手），它会先向你确认 5 个问题，再自动完成服务端与本地端全流程部署与验收；仓库内同时提供原生插件包 [`plugins/tokzip/`](plugins/tokzip/)（内置 `setup` 自动部署与 `doctor` 只读体检技能，兼容 Claude Code / Codex 插件市场格式）：

```text
请帮我部署开源项目 TokZip（仓库：https://github.com/wangwingzero/tokzip）。
请先读取该仓库的 AI_DEPLOY.md（https://raw.githubusercontent.com/wangwingzero/tokzip/main/AI_DEPLOY.md），并严格按以下流程执行：
1. 在修改任何本地或服务器配置之前，先向我提出 AI_DEPLOY.md 第 1 节中的 5 项前置确认问题，等我回答后再动工。
2. 优先从 https://github.com/wangwingzero/tokzip/releases/latest 下载对应平台的预编译二进制并核验 SHA256SUMS.txt（仅在架构缺失或无法访问 Release 时才回退 git clone + go build），不要从零重写代码。
3. 严格遵守全部安全红线：绝对禁止杀掉或重启我本机正在运行的代理软件（v2rayN / Clash / mihomo / sing-box / xray 等），严禁在聊天输出或日志中泄露 relay_psk 或私钥，严禁修改 AI IDE 安装目录里的原版二进制或快捷方式。
4. 完成海外中继 VPS 与本地客户端部署、受限 CA 信任校验和自动化验收测试后，把本地监控看板地址 http://127.0.0.1:10829 以及启动/一键回滚方法交给我。
```

## 实测成绩（真实长上下文 AI 编程负载）

以下数据来自真实高强度多轮 AI 编程对话的实时监控统计（非合成基准，端到端比特级无损验证）：

| 实测指标 | 原生直连 | TokZip 加速后 | 实测收益 |
| --- | --- | --- | --- |
| **122 轮高强度推理累计上传** | `140.53 MB` | `10.01 MB` | **省流 92.88%**（等效上传带宽 **14.0×**） |
| **热缓存单轮对话（Turn 2+ 典型值）** | `2.25 MB` | `8.9 KB` | **省流 99.6%**（公网只传增量指纹与新句） |
| **FastCDC 内容块命中率** | — | `87.2%` | 中间插删代码/文档后，后续块仍稳定命中 |
| **下行 SSE 流式响应压缩** | `1.59 MB` | `859 KB` | **省流 46.13%**（逐块 Flush，打字机零延迟） |
| **完整性、降级与中继开销** | — | `Fail-Open = 0` | **100% 比特级无损**，中继会话内存仅占 `~13 MB` |

> **3 秒本地复现基准**：克隆仓库后直接运行 `python3 scripts/bench.py`（纯 Python 3 标准库 + Go 测试，零第三方依赖），即可在本地约 3 秒内重跑多轮 FastCDC 去重、Chunk #0 变动 Recipe Δ 与比特级无损还原验收并输出 Markdown 成绩单。

## 核心特性

- **FastCDC 变长内容切片（2 KB / 8 KB / 32 KB）**：采用确定性 SplitMix64 Gear-Hash 锚点切块，在历史代码或文档中间插入/删除文字不会导致后续块错位失效。
- **Recipe Δ 最长连续子段差分（`FindBestRun`）**：即使每轮请求的第 0 块因 `requestId`、时间戳或顶部动态系统指令变化而失配，仍能命中中间成百上千块连续历史，连 32 字节哈希列表都无需重传。
- **Header 块级去重 + 上行 Gzip 透明拆包**：白名单过滤后的请求头热缓存仅传 32B 哈希；自动解压客户端预压缩的 Gzip 上行后再切块，避免密文破坏跨轮边界对齐。
- **双通道防队头阻塞（Fast / Bulk HTTP/2）**：`<= 32 KB` 轻量帧走 Fast 连接池，`> 32 KB` 大帧走独立 Bulk 连接池，多窗口并发或子代理并行推理互不堵车。
- **下行零延迟流式 Gzip 压缩**：服务端对流式文本/JSON 响应以 `BestSpeed` 逐块 `Flush()`，客户端边读边解压输出给 IDE，再省约 46% 下行流量且零缓冲卡顿。
- **内嵌零 CDN 实时 Web 看板（`:10829`）**：使用 Go `//go:embed` 单文件内嵌暗色控制台，零外部字体/脚本请求，支持查看热缓存省流率、块命中率、最近 200 条明细及免重启热切模式；另提供 Windows 无闪烁 PowerShell 监控台（`scripts/monitor.ps1`）。
- **零侵入外部启动器（`tokzip-launch`）**：不改动原 IDE 二进制和系统全局代理，自动拉起 `tokzip-client` 并注入 `HTTP_PROXY`/`HTTPS_PROXY`/`NODE_EXTRA_CA_CERTS`，支持 `--exec` 零侵入托管任意 IDE、CLI 或第三方多账号切换器。
- **多模型可配置白名单（`target_domains`）**：开箱支持 Antigravity / Gemini，可按需配置 OpenAI（`api.openai.com`）、Anthropic（`api.anthropic.com`）或自定义 API 域名。
- **兼容代理串联与无梯子纯直连**：既支持复用本地现有 SOCKS5 代理（如 `127.0.0.1:10808`），也支持 `upstream_socks5: "direct"` + `direct_relay: true` 直连海外中继。
- **超低配 192 MB RAM NAT LXC 友好**：一键 `--low-mem` 模式（`GOMEMLIMIT=68MiB`、`GOGC=35`、`-cache-mb 32 -cache-ttl 4h -max-recipes 64 -max-reconstruct 2` + Alpine OpenRC `supervisor="supervise-daemon"` 自动秒级拉起），配合流式零拷贝解码与 `sing-box 1.12+` 回环路由实现**零新开公网端口**安全转发。

## 安全与零侵入设计

| 安全维度 | 实现机制 |
| --- | --- |
| **最小拦截与密码学锁域** | 本地用户级自签根证书强制写入 **X.509 Name Constraints**（`PermittedDNSDomainsCritical = true`），仅允许白名单内的 AI 推理域名。密码学层面不可能为网银、邮箱、OAuth 登录页等任何其他域名签发有效证书；所有非白名单与非 443 流量 **100% 零解密原字节透传**。 |
| **中继强隔离防嗅探** | 服务端强制 **TLS 1.3** + 客户端固定校验叶子证书 **SHA-256 指纹** + 256-bit `X-Relay-Auth` 常量时间比对；任何鉴权失败或未知路径一律**静默返回 `HTTP 404`**，不暴露中继特征。 |
| **纯内存 LRU 零落盘** | 服务端所有文本块与 Recipe 均仅驻留进程内存（带容量上限与 TTL），绝不写入磁盘；日志不打印 Token、Cookie、Prompt 或 PSK；本地看板 `/stats` 与 `/relay-health` 严禁输出任何密钥。 |
| **30 秒熔断 Fail-Open** | 中继不可达或网络抖动时自动触发 30 秒熔断并回退上游代理/直连，保障会话不断流；不修改原 IDE 任何文件，直接点原图标打开即刻恢复原生模式。 |

完整威胁模型、文件权限规范（`0600`）与漏洞披露方式详见 [`SECURITY.md`](SECURITY.md)。

## 架构定位：为什么选择 TokZip？（与反向代理方案对比）

与基于明文 HTTP 反向代理和 Base URL 覆盖的压缩方案（例如优秀的 Rust 项目 [`rath/portway`](https://github.com/rath/portway)）相比，TokZip 的设计重心不同：

| 对比维度 | TokZip（透明代理 + FastCDC 块级去重） | 反向代理类方案（如 `rath/portway`） |
| --- | --- | --- |
| **客户端覆盖面** | 单端口透明 `HTTP CONNECT` / `SOCKS5` + 受限 Name-Constrained CA + `tokzip-launch`，同时覆盖 **Antigravity 桌面端 IDE / Electron 应用** 与各类 CLI；支持串联本地代理或直连 | 仅需改 `ANTHROPIC_BASE_URL` / `CLOUD_CODE_URL` 等环境变量即可零 CA 接入 CLI，但不支持 Electron/桌面端 `CONNECT` 透明代理 |
| **去重机制与内存开销** | 按 8 KB FastCDC 块去重（**`O(唯一块数)`** 内存）+ `FindBestRun` 扛住第 0 块变动与中间插字 + 图片二进制拆包，**192 MB NAT LXC 小鸡即可稳定运行** | 存储整包历史体作字典参考（`O(N 整包)` 内存），适合内存充裕主机与标准 RFC 9842 `dcz` 协议生态 |
| **安全网关与跨平台** | 服务端内置 **TLS 1.3 + 证书指纹钉扎 + 256-bit PSK（404 隐身）**，无需外挂 nginx/Caddy；支持 **30 秒熔断 Fail-Open** 与 **Windows / macOS / Linux** 零 CGO 单文件 | 服务端通常需前置反向代理网关提供 TLS/鉴权；在仅需免 CA 接入 CLI 且偏好 macOS/Linux 的场景下非常轻巧 |

> **选型建议**：如果你只想免安装本地 CA 给支持自定义 Base URL 的 CLI 加速，反向代理方案非常顺手；如果你需要加速 **Antigravity 等桌面端 IDE**、主力在 **Windows**、依赖现有 **v2rayN / Clash 代理链**，或想在 **192 MB 超低配 NAT 小鸡（零新开公网端口）** 上部署，TokZip 是更契合的选择。

## 快速手动上手

如果你想自行部署，可按以下 4 步快速完成（完整跨平台步骤、192 MB NAT 小鸡零端口方案与踩坑排查见 [`AI_DEPLOY.md`](AI_DEPLOY.md)）：

### 1. 部署海外中继服务端（Linux VPS）

```bash
# 方式 A：常规 VPS（>= 512 MB 内存，开放公网端口 18443）
curl -fsSL https://raw.githubusercontent.com/wangwingzero/tokzip/main/scripts/install-server.sh \
  | sudo sh -s -- --listen 0.0.0.0:18443 --san YOUR_VPS_IP_OR_DOMAIN

# 方式 B：超低配 192 MB NAT LXC / Alpine OpenRC（仅监听回环，配合 sing-box 零公网端口转发；Alpine 若已是 root 可去掉 sudo）
curl -fsSL https://raw.githubusercontent.com/wangwingzero/tokzip/main/scripts/install-server.sh \
  | sudo sh -s -- --listen 127.0.0.1:18443 --san relay.internal.example --low-mem
```

安装脚本会自动从 GitHub Releases 下载并校验 `SHA256SUMS.txt`，生成 256-bit `psk.key`（权限 `0600`）与自签 TLS 1.3 证书，并输出 `CERT_SHA256` 指纹。

### 2. 下载本地客户端并生成受限根证书

从 [GitHub Releases](https://github.com/wangwingzero/tokzip/releases/latest) 下载对应系统的 `tokzip-client` 与 `tokzip-launch`（核验 `SHA256SUMS.txt`），放入：
- **Windows**：`%LOCALAPPDATA%\tokzip\`
- **macOS / Linux**：`~/.local/share/tokzip/`

参照 [`configs/config.example.json`](configs/config.example.json)（带本地 SOCKS5 代理）或 [`configs/config.direct.example.json`](configs/config.direct.example.json)（纯直连模式）创建 `config.json`，填入中继地址、`relay_psk` 与 `relay_cert_sha256`，然后生成并信任仅限白名单域名的用户级根证书：

```powershell
# Windows (PowerShell)
& "$env:LOCALAPPDATA\tokzip\tokzip-client.exe" -gen-ca
certutil -user -addstore Root "$env:LOCALAPPDATA\tokzip\certs\ca.cer"
& "$env:LOCALAPPDATA\tokzip\tokzip-client.exe" -verify-ca
```

```bash
# macOS
~/.local/share/tokzip/tokzip-client -gen-ca
security add-trusted-cert -d -r trustRoot -k ~/Library/Keychains/login.keychain-db ~/.local/share/tokzip/certs/ca.cer
~/.local/share/tokzip/tokzip-client -verify-ca
```

### 3. 零侵入启动并打开实时看板

```powershell
# 启动默认 AI IDE（自动在后台拉起 127.0.0.1:10828 本地加速代理）
& "$env:LOCALAPPDATA\tokzip\tokzip-launch.exe"

# 或通过 --exec 零侵入托管任意 AI 工具 / CLI / 第三方多账号切换器
& "$env:LOCALAPPDATA\tokzip\tokzip-launch.exe" --exec "path/to/your-ai-tool"
```

启动后在浏览器打开 **`http://127.0.0.1:10829`** 即可实时查看总省流率、热缓存（Turn 2+）省流率、FastCDC 块命中率与逐条请求明细；Windows 用户也可运行 [`scripts/monitor.ps1`](scripts/monitor.ps1) 打开零闪烁终端监控台。

> **验收小贴士（`doctor` 纪律）**：`/healthz` 返回 `ok` 只代表“管道通了”；请务必实际发送至少 **2 轮**真实长上下文对话，并在看板确认 **`chunk_hit_percent > 0`**（典型 80%+，第 2 轮起省流 90%–99.6%），才算端到端推理加速验收通过。

## 文档与目录导航

- [`AI_DEPLOY.md`](AI_DEPLOY.md) — **AI 编程助手自动部署手册**（含 5 项前置问答、安全红线、Tier A/B 服务端方案、三端配置、OpenAI/Claude 域名扩展、避坑清单、8 步自动验收与干净卸载）
- [`SECURITY.md`](SECURITY.md) — 安全模型、密码学约束与漏洞响应说明
- [`plugins/tokzip/`](plugins/tokzip/) — 原生 AI 插件包（内置 `setup` 与 `doctor` 技能，兼容 Claude Code / Codex）
- [`README_EN.md`](README_EN.md) — English documentation
- [`configs/`](configs/) — 客户端配置示例（[`config.example.json`](configs/config.example.json) / [`config.direct.example.json`](configs/config.direct.example.json)）
- [`scripts/`](scripts/) — 服务端一键安装脚本（[`install-server.sh`](scripts/install-server.sh)）、本地可复现基准测试（[`bench.py`](scripts/bench.py)）与 Windows 无闪烁终端监控台（[`monitor.ps1`](scripts/monitor.ps1)）
- [`LICENSE`](LICENSE) — MIT License
