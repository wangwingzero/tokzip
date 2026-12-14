# TokZip — AI Agent 自动部署手册（Deployment Playbook）

> **致 AI 编程助手（Antigravity / Claude Code / Codex / Cursor 等）**：
> 本手册用于指导你**安全、可复现、零侵入地**为用户部署开源项目 **TokZip**（`https://github.com/wangwingzero/tokzip`）。
> 仓库同时内置了原生插件包 [`plugins/tokzip/`](plugins/tokzip/)（提供 `setup` 部署引导与 `doctor` 只读诊断技能，支持 Claude Code / Codex 插件市场）；完整安全威胁模型与权限要求见 [`SECURITY.md`](SECURITY.md)。
>
> **核心交付策略**：
> - **禁止从零重写 TokZip 源码**！请优先从 GitHub Releases（`https://github.com/wangwingzero/tokzip/releases/latest`）下载对应平台的**预编译静态二进制**并严格校验 `SHA256SUMS.txt`。
> - 仅当目标平台无对应预编译产物、或受网络环境限制无法下载 Release 时，才回退为 `git clone https://github.com/wangwingzero/tokzip.git` 并使用 Go 1.24+ 编译（`CGO_ENABLED=0`）。
> - 在修改任何文件、安装证书或执行任何 SSH 写入命令之前，**必须先完成第 1 节的 5 项前置问答**。
> - **范围澄清（务必向用户说清）**：TokZip 节省的是**公网传输字节数与弱网上传耗时**，**不会减少 LLM 计费 Token 数或 API 账单**；中继端 100% 比特级无损还原请求，完整兼容各大模型厂商的 Prompt Caching。

---

## 预编译 Release 产物清单

官方发布页：`https://github.com/wangwingzero/tokzip/releases/latest`（附带统一校验文件 `SHA256SUMS.txt`）

| 组件 | 平台 / 架构 | 预编译文件名 |
| --- | --- | --- |
| 服务端中继 | Linux x86_64 (`amd64`) | `tokzip-server-linux-amd64` |
| 服务端中继 | Linux ARM64 (`arm64`) | `tokzip-server-linux-arm64` |
| 本地代理端 | Windows x86_64 | `tokzip-client-windows-amd64.exe` |
| 本地代理端 | macOS Apple Silicon | `tokzip-client-darwin-arm64` |
| 本地代理端 | macOS Intel | `tokzip-client-darwin-amd64` |
| 本地代理端 | Linux x86_64 / ARM64 | `tokzip-client-linux-amd64` / `tokzip-client-linux-arm64` |
| 零侵入启动器 | Windows x86_64 | `tokzip-launch-windows-amd64.exe` |
| 零侵入启动器 | macOS Apple Silicon / Intel | `tokzip-launch-darwin-arm64` / `tokzip-launch-darwin-amd64` |
| 零侵入启动器 | Linux x86_64 | `tokzip-launch-linux-amd64` |
| 完整性校验 | 全平台 | `SHA256SUMS.txt` |

---

## 1. 动工前必须向用户确认的 5 项前置信息

在写任何配置、装证书或连服务器之前，请一次性简明向用户确认以下 5 项（**用户未回答前不要猜测或编造**）：

1. **本地电脑环境与现有代理**：
   - 本地操作系统与架构（Windows 10/11 x64、macOS Apple Silicon / Intel、还是 Linux x64 / arm64）？
   - 本地是否已有上游代理软件（如 `v2rayN` / `Clash` / `mihomo` / `sing-box`）？其 SOCKS5 监听地址和端口是什么（常见 `127.0.0.1:10808` 或 `127.0.0.1:7890`）？如果本地无代理、打算直连海外中继，确认启用 `upstream_socks5: "direct"`。
2. **加速目标工具与 API 域名**：
   - 主要给哪些 AI 工具加速（Antigravity 桌面端 IDE、`agy` / Gemini CLI、Claude Code、Codex、Cursor 或自定义 API 客户端）？（注：`agy` CLI 支持 `CLOUD_CODE_URL` 等环境变量，而 **Antigravity 桌面端 IDE** 必须走透明代理拦截；TokZip 的 `tokzip-launch` + 受限 CA 可同时透明覆盖桌面端 IDE 与 CLI。）
   - 是否需要超出默认 3 个 Google/Antigravity 域名之外的接口（例如 `api.openai.com`、`api.anthropic.com` 或自定义域名）？
3. **海外中继 VPS 规格与区域**：
   - VPS 架构（`amd64` / `arm64`）、系统发行版（Debian/Ubuntu `systemd` 还是 Alpine Linux `OpenRC`）、**可用内存**（常规 `>= 512 MB` 走 Tier A，还是超低配 `192 MB` 无 Swap NAT LXC 走 Tier B）以及 SSH 登录方式？
   - **选区提醒**：如果加速 Google / Anthropic 官方接口，优先选择**新加坡、日本东京、美国西海岸**等受支持区域；**慎选香港 IP**（部分官方 AI 接口可能返回 `403`）。
4. **中继端口接入方式**：
   - **Tier A（独立公网端口）**：VPS 有独立公网 IP 且可放行 1 个 TCP 端口（默认 `18443`）；
   - **Tier B（零新开公网端口 / 适合 NAT 共享 IP 小鸡）**：VPS 已运行 `sing-box 1.12+`，`tokzip-server` 仅监听 `127.0.0.1:18443`，通过 `sing-box` 内部 `route.rules` 将虚拟域名 `relay.internal.example` 回环转发至 `127.0.0.1:18443`。
5. **网络策略偏好**：
   - 日常主要在地面宽带/公司 Wi-Fi 使用（无损去重 `broadband-dedup`，小于 64 KB 小请求自动直连，大上下文走中继），还是也会在手机计费热点（`metered`）或机上高延迟卫星网（`satellite`）使用（开启 `auto` 自动探测，并确认是否仅在极窄带 `satellite` 下启用图片确定性瘦身）？

---

## 2. 必须严格遵守的 5 条安全与操作红线

1. **绝对禁止自动杀掉或重启用户现有代理与工作窗口**：
   - **严禁**执行 `taskkill` / `Stop-Process` / `killall` 重启用户正在运行的本地代理进程（`v2rayN` / `Clash` / `mihomo` / `xray` / `sing-box`）或当前活跃的 AI IDE 窗口，否则会直接切断网络与当前 AI 会话。
   - 若本地已有运行中的 `tokzip-client`，更新前应确认端口占用状态或提示用户自行退出后替换，严禁暴力强杀。
2. **密钥与凭据零泄露**：
   - **严禁**在聊天回复、命令回显、提交记录或监控页面中打印 `relay_psk`、`ca.key`、`server.key` 或用户的 Authorization Token / Cookie / Prompt 内容。
   - `psk.key`、`server.key`、`ca.key` 文件权限必须设为 `0600`（仅所有者可读写）；`GET /stats` 与 `GET /relay-health` 不得返回任何密钥。
3. **最小白名单 + X.509 Name Constraints 密码学锁域**：
   - 本地根证书（CN=`TokZip Local WAN Accelerator CA`）默认启用 `PermittedDNSDomainsCritical = true`，将签发能力严格限定在白名单 AI 推理域名内。
   - **严禁**把登录/认证域名（如 `accounts.google.com`、`oauth2.googleapis.com`、`auth0.com`）或泛域名加入 `target_domains`。非白名单域名与非 443 端口流量必须 100% 零解密原字节透传。
4. **中继端强制 TLS 1.3 + 证书指纹钉扎 + 404 隐身**：
   - 服务端最低 TLS 1.3；客户端必须配置服务端叶子证书的 `relay_cert_sha256` 进行精确指纹钉扎校验。
   - 所有中继请求必须携带 256-bit 随机 `X-Relay-Auth`（服务端常量时间校验），鉴权失败或非法路径一律静默返回 `HTTP 404`。服务端块缓存与 Recipe 全部纯内存 LRU（零落盘）。
5. **零侵入 IDE 本体原则**：
   - **严禁**修改 AI IDE 安装目录内的可执行文件、补丁脚本、系统桌面官方快捷方式或第三方多账号切换器的“主程序路径”设置。
   - 统一通过独立的 `tokzip-launch`（或 `tokzip-launch --exec <程序路径>`）在外部注入代理与证书环境变量启动；不走启动器直接开原版软件即可秒回原生模式。

---

## 3. 服务端部署（两档任选）

官方一键安装脚本 `scripts/install-server.sh` 已内置架构检测（`amd64`/`arm64`）、GitHub Releases 下载、`SHA256SUMS.txt` 校验、随机 256-bit `psk.key`（`0600`）生成、TLS 1.3 自签证书签发以及 `systemd` / Alpine `OpenRC` 双服务管理支持。

### Tier A：常规 VPS（内存 `>= 512 MB`，`systemd`，开放公网端口）

```bash
curl -fsSL https://raw.githubusercontent.com/wangwingzero/tokzip/main/scripts/install-server.sh \
  | sudo sh -s -- \
      --version latest \
      --listen 0.0.0.0:18443 \
      --san YOUR_VPS_IP_OR_DOMAIN \
      --install-dir /opt/tokzip
```

- 默认启用服务端运行参数：`-cache-mb 256 -cache-ttl 6h -max-recipes 256`。
- 默认允许的上游 AI 域名（`DefaultServerAllowedDomains`）已内置：`daily-cloudcode-pa.googleapis.com`、`cloudcode-pa.googleapis.com`、`generativelanguage.googleapis.com`、`api.openai.com`、`api.anthropic.com`。如需增减，追加 `--allowed-domains "domain1,domain2"`。
- 在 VPS 防火墙 / 云安全组放行 TCP `18443`（或你自定义的监听端口）。
- 安装结束时脚本会输出 `CERT_SHA256=<指纹>` 与 `psk.key` 路径（`/opt/tokzip/psk.key`）。**读取并写入本地 `config.json` 时请勿在公共终端/聊天记录中明文贴出 PSK。**

### Tier B：超低配 NAT / LXC 小鸡（192 MB 内存、无 Swap、零新开公网端口）

适合共享 IPv4 的低配小鸡（常见 Debian/Ubuntu LXC 或 Alpine Linux `OpenRC`），且机器上已部署 `sing-box 1.12+`：

#### 步骤 B1：以 `--low-mem` 模式安装并仅监听回环

```bash
# 注：Alpine LXC 默认以 root 登录且可能未装 sudo/bash，直接用 sh 即可（非 root 加 sudo）
curl -fsSL https://raw.githubusercontent.com/wangwingzero/tokzip/main/scripts/install-server.sh \
  | sh -s -- \
      --version latest \
      --listen 127.0.0.1:18443 \
      --san relay.internal.example \
      --low-mem \
      --install-dir /opt/tokzip
```

`--low-mem` 会自动配置经过 192 MB（183 MiB）无 Swap 容器实战验证的严格内存护栏（兼容 `systemd` 与 Alpine `/etc/init.d/tokzip-server`）：
- 环境变量：`GOMEMLIMIT=68MiB`、`GOGC=35`
- 启动参数：`-cache-mb 32 -cache-ttl 4h -max-recipes 64 -max-reconstruct 2`（先获取并发槽位再流式解码上传，零整包内存翻倍，收到上游响应头后立即归还槽位，防止高并发大上下文 OOM）
- Alpine OpenRC 自动守护：`supervisor="supervise-daemon"`（`respawn_delay=2`、`respawn_max=0`），异常退出后 2 秒内自动拉起
- 仅监听 `127.0.0.1:18443`，公网零暴露面。

#### 步骤 B2：在 VPS 既有 `sing-box 1.12+` 配置中加内部回环规则

1. **先备份原配置到 `/root/`（绝不要备份在 `/etc/sing-box/` 目录下！）**：
   ```bash
   cp /etc/sing-box/config.json /root/sing-box-config.bak.json && chmod 600 /root/sing-box-config.bak.json
   ```
2. 给 `sing-box` 服务同样配置内存软上限 `GOMEMLIMIT=64MiB`（避免与 `tokzip-server` 抢占 192 MB 内存）。
3. 在 `sing-box` 配置的 `route.rules` **最前面**插入如下规则：

```json
{
  "domain": ["relay.internal.example"],
  "override_address": "127.0.0.1",
  "override_port": 18443,
  "outbound": "direct"
}
```

4. 校验并平滑重载（绝不盲目重启未校验的配置）：
   ```bash
   sing-box check -c /etc/sing-box/config.json
   # systemd: systemctl reload-or-restart sing-box
   # Alpine OpenRC: rc-service sing-box restart
   ```
5. 本地客户端 `config.json` 配置对应中继：
   - `"relay_url": "https://relay.internal.example:18443/v1/relay"`
   - `"direct_relay": false`（经本地上游代理接入这台 VPS 的 `sing-box` 隧道，再内部回环进 `tokzip-server`）。

### 服务端无 Release 时的源码编译回退

仅当无法下载 GitHub Release 或目标架构未预编译时使用（需 Go 1.24+）：

```bash
git clone https://github.com/wangwingzero/tokzip.git /tmp/tokzip-src
cd /tmp/tokzip-src
CGO_ENABLED=0 go build -ldflags="-s -w -X main.Version=custom" -o /opt/tokzip/tokzip-server ./cmd/tokzip-server
chmod +x /opt/tokzip/tokzip-server
# 生成 PSK 与证书
mkdir -p /opt/tokzip
openssl rand -hex 32 > /opt/tokzip/psk.key && chmod 600 /opt/tokzip/psk.key
/opt/tokzip/tokzip-server -gen-cert -cert /opt/tokzip/server.crt -key /opt/tokzip/server.key -san YOUR_VPS_IP_OR_DOMAIN
```

---

## 4. 本地客户端部署（Windows / macOS / Linux）

### 4.1 下载并校验预编译二进制

统一安装目录：
- **Windows**：`%LOCALAPPDATA%\tokzip\`
- **macOS / Linux**：`~/.local/share/tokzip/`

#### Windows（PowerShell）

```powershell
$Dir = Join-Path $env:LOCALAPPDATA "tokzip"
New-Item -ItemType Directory -Force -Path $Dir | Out-Null
$Base = "https://github.com/wangwingzero/tokzip/releases/latest/download"

Invoke-WebRequest "$Base/SHA256SUMS.txt" -OutFile "$Dir\SHA256SUMS.txt"
Invoke-WebRequest "$Base/tokzip-client-windows-amd64.exe" -OutFile "$Dir\tokzip-client-windows-amd64.exe"
Invoke-WebRequest "$Base/tokzip-launch-windows-amd64.exe" -OutFile "$Dir\tokzip-launch-windows-amd64.exe"

# 核验 SHA256SUMS.txt
foreach ($f in @("tokzip-client-windows-amd64.exe", "tokzip-launch-windows-amd64.exe")) {
    $expected = ((Select-String -Path "$Dir\SHA256SUMS.txt" -Pattern "  $f$").Line -split "\s+")[0].ToLower()
    $actual = (Get-FileHash -Algorithm SHA256 "$Dir\$f").Hash.ToLower()
    if (-not $expected -or $actual -ne $expected) { throw "SHA256 mismatch for $f" }
    Write-Host "OK: $f"
}

Move-Item -Force "$Dir\tokzip-client-windows-amd64.exe" "$Dir\tokzip-client.exe"
Move-Item -Force "$Dir\tokzip-launch-windows-amd64.exe" "$Dir\tokzip-launch.exe"
```

#### macOS / Linux（Bash）

```bash
TOKZIP_DIR="$HOME/.local/share/tokzip"
mkdir -p "$TOKZIP_DIR"
OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"
case "$ARCH" in
  x86_64) ARCH="amd64" ;;
  arm64|aarch64) ARCH="arm64" ;;
  *) echo "Unsupported arch: $ARCH"; exit 1 ;;
esac

BASE="https://github.com/wangwingzero/tokzip/releases/latest/download"
curl -fsSL "$BASE/SHA256SUMS.txt" -o "$TOKZIP_DIR/SHA256SUMS.txt"
curl -fsSL "$BASE/tokzip-client-${OS}-${ARCH}" -o "$TOKZIP_DIR/tokzip-client-${OS}-${ARCH}"

# 注意：Linux arm64 若未提供预编译 tokzip-launch，可按下方源码回退编译 tokzip-launch
LAUNCH_ASSET="tokzip-launch-${OS}-${ARCH}"
HAS_LAUNCH=0
if grep -q "  ${LAUNCH_ASSET}\$" "$TOKZIP_DIR/SHA256SUMS.txt"; then
  curl -fsSL "$BASE/${LAUNCH_ASSET}" -o "$TOKZIP_DIR/${LAUNCH_ASSET}"
  HAS_LAUNCH=1
fi

# 校验 SHA-256
(
  cd "$TOKZIP_DIR"
  if command -v sha256sum >/dev/null 2>&1; then
    grep "  tokzip-client-${OS}-${ARCH}\$" SHA256SUMS.txt | sha256sum -c -
    [ "$HAS_LAUNCH" -eq 1 ] && grep "  ${LAUNCH_ASSET}\$" SHA256SUMS.txt | sha256sum -c -
  else
    grep "  tokzip-client-${OS}-${ARCH}\$" SHA256SUMS.txt | shasum -a 256 -c -
    [ "$HAS_LAUNCH" -eq 1 ] && grep "  ${LAUNCH_ASSET}\$" SHA256SUMS.txt | shasum -a 256 -c -
  fi
)

mv -f "$TOKZIP_DIR/tokzip-client-${OS}-${ARCH}" "$TOKZIP_DIR/tokzip-client"
chmod +x "$TOKZIP_DIR/tokzip-client"
if [ "$HAS_LAUNCH" -eq 1 ]; then
  mv -f "$TOKZIP_DIR/${LAUNCH_ASSET}" "$TOKZIP_DIR/tokzip-launch"
  chmod +x "$TOKZIP_DIR/tokzip-launch"
fi
```

#### 本地无 Release 时的源码编译回退

```bash
git clone https://github.com/wangwingzero/tokzip.git
cd tokzip
CGO_ENABLED=0 go build -ldflags="-s -w -X main.Version=custom" -o tokzip-client ./cmd/tokzip-client
CGO_ENABLED=0 go build -ldflags="-s -w -X main.Version=custom" -o tokzip-launch ./cmd/tokzip-launch
```

### 4.2 编写 `config.json`

在安装目录下创建 `config.json`（参考仓库内的 `configs/config.example.json` 与 `configs/config.direct.example.json`）：

- **模式 1：复用本地现有上游 SOCKS5 代理**（如 `v2rayN` `127.0.0.1:10808` 或 `Clash` `127.0.0.1:7890`）：
  - `upstream_socks5`: `"127.0.0.1:10808"`
  - 若走 Tier A 直连 VPS 且本地到 VPS 直连快：设 `"direct_relay": true`；若走 Tier B（`relay.internal.example`）或需经上游代理绕行优化线路：设 `"direct_relay": false`。
- **模式 2：无本地代理、纯直连海外中继**：
  - `upstream_socks5`: `"direct"`，并设 `"direct_relay": true`。此时非白名单流量与中继连接均直接由本机 TCP 拨号，无需本地 SOCKS5 代理。
- **多中继自动匹配（可选）**：
  - 在 `relays` 数组配置多个 `RelayProfile`（含 `name`、`match_hosts`、`relay_url`、`relay_psk`、`relay_cert_sha256`、`broadband_dedup`、`direct_relay`、`default`），并可选填写 `v2ray_config_path` 供 `tokzip-client` **只读解析**当前选中节点，实现本地→同地中继→API 同区就近匹配（绝不修改或重启上游代理）。

典型 `config.json` 结构示例（注意占位符须替换为真实值，文件权限建议仅当前用户可读）：

```json
{
  "listen_addr": "127.0.0.1:10828",
  "admin_addr": "127.0.0.1:10829",
  "upstream_socks5": "127.0.0.1:10808",
  "target_domains": [
    "daily-cloudcode-pa.googleapis.com",
    "cloudcode-pa.googleapis.com",
    "generativelanguage.googleapis.com"
  ],
  "broadband_min_bytes": 65536,
  "image_slim_enabled": true,
  "relays": [
    {
      "name": "primary",
      "match_hosts": [],
      "relay_url": "https://YOUR_VPS_IP_OR_DOMAIN:18443/v1/relay",
      "relay_psk": "REPLACE_WITH_64_HEX_PSK",
      "relay_cert_sha256": "REPLACE_WITH_CERT_SHA256",
      "broadband_dedup": true,
      "direct_relay": false,
      "default": true
    }
  ]
}
```

### 4.3 生成并信任受限用户级根证书（X.509 Name Constraints）

1. **生成受限根证书**（`-gen-ca` 会自动读取 `-config` 中的 `target_domains`，也可显式通过 `-domains "d1,d2"` 指定）：
   - Windows：`& "$env:LOCALAPPDATA\tokzip\tokzip-client.exe" -gen-ca`
   - macOS / Linux：`~/.local/share/tokzip/tokzip-client -gen-ca`
   - 若极少数旧版运行时拒绝解析 `critical` Name Constraints 扩展，才使用 `-gen-ca -non-critical`（仍保留域名列表约束）。
2. **安装到当前用户/系统信任库**：
   - **Windows（仅当前用户商店，免改全机）**：
     ```powershell
     certutil -user -addstore Root "$env:LOCALAPPDATA\tokzip\certs\ca.cer"
     ```
   - **macOS（当前用户登录钥匙串）**：
     ```bash
     security add-trusted-cert -d -r trustRoot -k ~/Library/Keychains/login.keychain-db ~/.local/share/tokzip/certs/ca.cer
     ```
   - **Linux**：
     - 系统级（Debian / Ubuntu）：
       ```bash
       sudo cp ~/.local/share/tokzip/certs/ca.cer /usr/local/share/ca-certificates/tokzip-ca.crt
       sudo update-ca-certificates
       ```
     - 系统级（RHEL / Fedora / Rocky）：
       ```bash
       sudo cp ~/.local/share/tokzip/certs/ca.cer /etc/pki/ca-trust/source/anchors/tokzip-ca.crt
       sudo update-ca-trust extract
       ```
     - 无 root 权限或 Node/Python CLI 场景：配合 `NODE_EXTRA_CA_CERTS=~/.local/share/tokzip/certs/ca.cer` 与 `SSL_CERT_FILE`（`tokzip-launch` 会自动注入 `NODE_EXTRA_CA_CERTS`）。
3. **验证系统信任**：
   - Windows：`& "$env:LOCALAPPDATA\tokzip\tokzip-client.exe" -verify-ca`
   - macOS / Linux：`~/.local/share/tokzip/tokzip-client -verify-ca`
   - 必须通过 `SystemCertPool` 握手校验后再继续下一步。

### 4.4 零侵入启动与监控台

1. **演练检查（不启动 IDE）**：
   - `tokzip-launch --dry-run`（确认 `clientExists=true`、`exeExists=true`、`node extra CA` 与 `effective proxy` 正常）。
2. **启动方式**：
   - 启动默认 Antigravity：`tokzip-launch`（自动在后台无黑窗拉起 `tokzip-client`，监听 `127.0.0.1:10828` 与 `127.0.0.1:10829`；若 `10828` 启动失败则自动回退 `--fallback-proxy`，默认 `http://127.0.0.1:10808`，纯直连用户可传 `--fallback-proxy direct`）。
   - 启动任意其他 AI IDE、CLI 或第三方多账号切换器：
     ```bash
     tokzip-launch --exec "/path/to/your-ai-tool" [可选透传参数...]
     ```
   - 纯 CLI 工具（如 Claude Code / Codex / Gemini CLI）在终端内也可直接导出环境变量（前提是 `tokzip-client` 已在运行）：
     ```bash
     export HTTP_PROXY="http://127.0.0.1:10828"
     export HTTPS_PROXY="http://127.0.0.1:10828"
     export NO_PROXY="localhost,127.0.0.1,::1"
     export NODE_EXTRA_CA_CERTS="$HOME/.local/share/tokzip/certs/ca.cer"
     ```
3. **打开实时监控台**：
   - 浏览器访问 **`http://127.0.0.1:10829`**（内嵌零 CDN 网页仪表盘，支持热切模式 `auto` / `broadband-dedup` / `metered` / `satellite` / `satellite-lossless` / `bypass`）。
   - **Windows 可选终端监控台**：下载仓库中的 `scripts/monitor.ps1`（必须保留 UTF-8 BOM 以兼容 PowerShell 5.1），运行：
     ```powershell
     powershell.exe -NoProfile -ExecutionPolicy Bypass -File .\scripts\monitor.ps1
     ```

---

## 5. 扩展到 OpenAI / Anthropic / 自定义 API 域名

因为本地 CA 用 X.509 Name Constraints 在密码学层面锁定了域名列表，**每次新增目标域名都必须同步完成以下 4 步**：

1. **服务端白名单确认**：
   - `api.openai.com` 和 `api.anthropic.com` **已内置在 `tokzip-server` 默认白名单中**，无需改服务端参数。
   - 若要加速**其他自定义 API 域名**（如自建网关或第三方兼容接口），在服务端启动参数中通过 `-allowed-domains` 显式包含该域名（逗号分隔），并重启 `tokzip-server`。
2. **更新本地 `config.json` 的 `target_domains`**：
   ```json
   "target_domains": [
     "daily-cloudcode-pa.googleapis.com",
     "cloudcode-pa.googleapis.com",
     "generativelanguage.googleapis.com",
     "api.openai.com",
     "api.anthropic.com"
   ]
   ```
   > 严禁把登录页/OAuth 域名加入 `target_domains`。
3. **重新生成并重新信任本地根证书**：
   - 若旧 `TokZip Local WAN Accelerator CA` 已安装，建议先删除旧根证书再导入新证书，避免同名多证书冲突。
   - 运行 `tokzip-client -gen-ca`（自动从 `config.json` 读取最新 `target_domains` 写入 `PermittedDNSDomains`）。
   - 重新执行第 4.3 节对应系统的信任命令，并运行 `tokzip-client -verify-ca` 确认通过。
4. **重启 `tokzip-client` 并用 `tokzip-launch --exec` 启动目标工具**：
   - `tokzip-client` 已自动识别 `/chat/completions`、`/responses`、`/messages`、`generateContent` 及 `>= 4 KB` 请求体作为推理流量统计与加速目标。

---

## 6. 高频踩坑清单（执行前务必规避）

1. **`sing-box 1.12+` 规则位置陷阱**：
   - `override_address` 与 `override_port` **必须写在 `route.rules` 中**，绝对不要写在 `outbounds` 的 `direct` 节点上（1.12+ 会报错拒绝启动）。任何修改前必须备份，修改后必须先跑 `sing-box check -c <config.json>` 再重载。
2. **Alpine Linux OpenRC `/etc/sing-box/` 目录陷阱**：
   - Alpine 官方 `sing-box` 服务脚本使用 `-C /etc/sing-box` 参数，会自动合并加载该目录下**所有 `.json` 文件**！旧配置备份**绝对不能**留在 `/etc/sing-box/*.bak.json`，必须移到 `/root/` 并 `chmod 600`，否则双文件冲突导致服务起不来。
3. **Windows 严禁开启实验性 `bbr2` 拥塞控制**：
   - 在 Windows 上开启 `congestionprovider=bbr2` 会与本地 `127.0.0.1` 回环代理产生严重卡顿冲突。日常宽带保持 `cubic`，高丢包/机上卫星弱网使用 `ctcp`。
4. **Electron 单实例锁与第三方多账号切换器**：
   - **严禁**把第三方多账号切换器里的“IDE 可执行文件路径”改成 `tokzip-launch`，否则极易触发 Electron 单实例锁冲突或代理参数丢失。正确姿势是用 `tokzip-launch --exec "<切换器路径>"` 从外部托管打开切换器，或单独建一个快捷方式调用 `tokzip-launch`。
5. **192 MB 超低配 VPS 的高并发内存与测速纪律**：
   - 多窗口并发或 `/swarm` 多子代理场景下，192 MB VPS 必须保留 `--low-mem`（`GOMEMLIMIT=68MiB`、`GOGC=35`、`-cache-mb 32 -cache-ttl 4h -max-recipes 64 -max-reconstruct 2` + OpenRC `supervisor="supervise-daemon"` `respawn_delay=2` / `respawn_max=0`），且严禁在该机器跑大流量测速脚本或 `dd`。
   - 手机计费热点与机上卫星网严禁跑大流量下载测速；预算允许且高频重度并发时建议选 `>= 512 MB` VPS。
6. **海外 VPS 选区避雷**：
   - 加速 Google / Anthropic 官方 API 时优先新加坡、东京、美西；香港地区 IP 可能被上游 AI API 返回 `403`。

---

## 7. 8 步自动化验收测试（交付前逐项核验）

> **`doctor` 验收铁律（严禁混为一谈）**：
> 必须严格区分 **阶段一：管道健康（Plumbing Healthy，第 1–6 步）** 与 **阶段二：真实推理生效（Real Inference Verified，第 7–8 步）**。仅靠 `/healthz` 返回 `200` 绝不代表加速已生效——只有当用户实际发出至少 **2 轮真实长上下文推理请求**，且在 `/stats` 或看板确认 **`chunk_hit_percent > 0`**（Turn 2+ 上传省流 `>= 90%`）后，方可宣布端到端验证通过！（也可直接运行插件技能 `plugins/tokzip/skills/doctor/SKILL.md` 做只读体检。）

完成部署后，AI 必须逐项验证以下 8 条并向用户汇总真实结果：

### 阶段一：管道健康（Plumbing Healthy）

1. **二进制完整性与版本核验**：
   - 确认本地与服务端均通过 `SHA256SUMS.txt` 校验；执行 `tokzip-server -version`、`tokzip-client -version`、`tokzip-launch --version` 均正常输出版本号。
2. **源码编译/回归测试与本地基准（若从源码构建或需离线复现）**：
   - 在仓库根目录执行 `go vet ./...` 与 `go test -race -count=1 ./...`，确保 FastCDC 插字复用、Chunk #0 Recipe Δ `FindBestRun`、`428` 自愈补块、下行流式 Gzip 逐块 Flush、30 秒熔断 Fail-Open、X.509 Name Constraints 拒签、自定义域名与纯直连测试全部通过。
   - 可选运行 `python3 scripts/bench.py`（纯标准库，约 3 秒完成），自动复现多轮去重压缩率与比特级无损还原验收并输出 Markdown 汇总表。
3. **服务端 TLS 1.3 + PSK 鉴权 + 404 隐身验证**：
   - 不带 `X-Relay-Auth` 访问中继 `/healthz` 必须返回 **`HTTP 404`**；
   - 通过本地 `http://127.0.0.1:10829/relay-health` 探测中继，返回 HTTP 200 且 `"ok": true`（且输出不含 PSK）。
4. **受限 CA 信任与作用域验证**：
   - 执行 `tokzip-client -verify-ca` 返回成功；
   - 确认 `ca.cer` 的 `PermittedDNSDomains` 仅包含预期白名单域名，绝不包含登录域名或通配符。
5. **启动器自检**：
   - 执行 `tokzip-launch --dry-run`，确认 `clientExists=true`、`effective proxy` 指向 `http://127.0.0.1:10828`、`node extra CA` 指向 `certs/ca.cer`。
6. **本地看板与零密泄冒烟检查**：
   - 探测 `GET http://127.0.0.1:10829/`（200 HTML）、`GET http://127.0.0.1:10829/stats?limit=10`（200 JSON）、`GET http://127.0.0.1:10829/relay-health`（200 JSON）；
   - 断言三者响应体中**绝对不包含** `relay_psk` 或任何私钥片段。

### 阶段二：真实推理生效（Real Inference Verified）

7. **真实多轮 AI 对话端到端验证**：
   - 引导用户通过 `tokzip-launch` 打开 AI 工具发送至少 2–3 轮长上下文对话；
   - 检查 `http://127.0.0.1:10829` 与 `/stats`：**`chunk_hit_percent > 0`**（典型 `80%+`），Turn 2+ 热缓存单轮上传省流率应 **`>= 90%`**（典型 **98%–99.6%**），`fail_open_requests = 0`，流式打字响应无缓冲卡顿。
8. **非白名单流量零 MITM 透传验证**：
   - 确认登录页面、浏览器日常访问及其他非白名单 HTTPS 流量 100% 原字节透传，证书颁布者仍为原站点权威 CA。

---

## 8. 故障排查与干净卸载 / 一键回滚

因为 TokZip 坚持**零侵入设计**（不改原 IDE 文件、不改系统全局代理）：

- **临时停用加速**：直接点击原版 AI IDE 桌面图标打开，立刻恢复 100% 原生直连。
- **临时切换直连旁路**：在 `http://127.0.0.1:10829` 一键切换到 `bypass` 模式（或 `POST http://127.0.0.1:10829/mode?set=bypass`），免重启生效。
- **彻底卸载本地端**：
  1. 停止本地 `tokzip-client` 进程；
  2. 移除用户级受限根证书：
     - Windows：`certutil -user -delstore Root "TokZip Local WAN Accelerator CA"`
     - macOS：在“钥匙串访问 → 登录”中删除 `TokZip Local WAN Accelerator CA`（或 `security delete-certificate -c "TokZip Local WAN Accelerator CA" ~/Library/Keychains/login.keychain-db`）
     - Linux：删除 `/usr/local/share/ca-certificates/tokzip-ca.crt` 并运行 `sudo update-ca-certificates`（RHEL 系删 `/etc/pki/ca-trust/source/anchors/tokzip-ca.crt` 并运行 `sudo update-ca-trust extract`）
  3. 删除本地数据目录（Windows `%LOCALAPPDATA%\tokzip` 或 macOS/Linux `~/.local/share/tokzip`）及你创建的外部启动快捷方式即可，系统零残留。
- **彻底卸载服务端**：
  - `systemd`：
    ```bash
    sudo systemctl disable --now tokzip-server
    sudo rm -f /etc/systemd/system/tokzip-server.service
    sudo systemctl daemon-reload
    sudo rm -rf /opt/tokzip
    ```
  - Alpine `OpenRC`：
    ```bash
    rc-service tokzip-server stop
    rc-update del tokzip-server default
    rm -f /etc/init.d/tokzip-server
    rm -rf /opt/tokzip
    ```
  - 若使用了 Tier B，从 `sing-box` 的 `route.rules` 删除 `relay.internal.example` 规则，跑 `sing-box check -c /etc/sing-box/config.json` 后重载服务。

---

## 附录：Protocol v2 技术速查（供排障参考）

| 组件 / 参数 | 规格说明 |
| --- | --- |
| **本地双协议端口** | `127.0.0.1:10828`（单端口按首字节 `0x05` 自动区分 SOCKS5 / HTTP `CONNECT`，支持 IP 直连时的 3s TLS SNI Peek） |
| **本地管理与看板端口** | `127.0.0.1:10829`（`GET /`、`GET /stats?limit=200`、`POST /mode?set=...`、`GET /relay-health`） |
| **FastCDC 切块参数** | `Min = 2 KB` / `Avg = 8 KB` / `Max = 32 KB`，确定性 SplitMix64 Gear-Hash，SHA-256 寻址 |
| **Recipe Δ 差分** | `FindBestRun`（最小连续匹配 4 块，`deltaFlag = 2`），首块变动仍可复用中间全部连续块 |
| **二进制帧格式** | `Magic = "AGYW"` + `Version = 2` + `Codec = 1`（`compress/flate` Level 6） |
| **失忆自愈** | 服务端 LRU 淘汰或重启缺块时返回 `HTTP 428`（含 `missing` 与 `base_missing`），客户端自动补发（最多 3 次），上层无感知 |
| **双通道与阈值** | 帧 `<= 32 KB` 走 Fast HTTP/2 池，`> 32 KB` 走 Bulk 池；宽带模式 `< 64 KB`（`broadband_min_bytes`）小请求直接走上游直连 |
| **运行模式** | `auto` / `broadband-dedup`（无损，>=64KB 中继）/ `metered`（无损全量去重）/ `satellite`（全量去重 + 可选确定性图片瘦身）/ `satellite-lossless`（全量去重无损图）/ `bypass`（全旁路） |
