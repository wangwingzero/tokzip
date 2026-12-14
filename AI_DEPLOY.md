# TokZip v1.1.0 — 给 AI 的部署手册

普通用户可以只说一句：

> 请按 https://github.com/wangwingzero/tokzip/blob/v1.1.0/AI_DEPLOY.md 给我常用的 AI 工具配置 TokZip，只问你无法确认的事项；Windows 请交付桌面快捷方式，并告诉我怎么验证和退回原入口。

也可以直接点名「只给 Claude Code CLI 配置」「检查 Codex 为什么没命中」。已有安装先用 [doctor](plugins/tokzip/skills/doctor/SKILL.md) 只读体检；需要安装或变更时再按 [setup](plugins/tokzip/skills/setup/SKILL.md) 执行。**不要把本手册转成问卷交还用户。**

**先讲清数据流。** 对用户同意的推理主机，本地代理用受限 CA 终止 TLS，按内容分块，经加密连接把新块和引用发送给可信中继。中继重建请求、连接实际 API，能接触该请求的正文和认证信息。只用用户有权使用且信任的中继。节省的是重复上传字节，不保证减少计费 Token、服务端计算或首轮延迟。默认保留原图；有损转换必须另获同意。详见 [安全边界](SECURITY.md)。

AI 执行顺序：[确认目标](#intake) → [核对实际接口](#agent-routing) → [选中继档位](#resources) → [校验同版文件](#download) → [交付入口](#entrypoints) → [验证](#verification) → [保留退路](#rollback)。

---

## 预编译产物清单（以目标 Release 的实际校验清单为准）

固定使用同一标签（此版为 `v1.1.0`）：[Release 二进制与 SHA256SUMS.txt](https://github.com/wangwingzero/tokzip/releases/tag/v1.1.0) 和[对应源码及脚本](https://github.com/wangwingzero/tokzip/tree/v1.1.0/scripts)。不要把滚动分支的脚本、其他版本的二进制或本机旧文件混在一起。核对标签、提交和实际参数；若该版本尚未发布，先说明缺口。只有缺少兼容产物或无法取得 Release 时，经用户同意才可从已核实的同版源码构建（Go 1.24+、`CGO_ENABLED=0`），不要另写代理。**校验缺失、重复或不符时立即停下，不跳过验证，不自动改走源码。**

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

<a id="intake"></a>

## 1. 先只读识别，只问缺口

优先使用用户已提供的信息。在授权范围内只读核对本机平台和架构、目标程序路径与版本、GUI 或 CLI、当前选用的供应商与 API 主机、代理和已有 TokZip 实例。只提取必要字段，不打印完整环境、命令行、配置或会话。多个候选无法判断时，请用户选一个；**执行部署的助手不一定是要加速的 Agent**。远程工作区、WSL 和容器要先确认真正发请求的进程在哪台机器，不能把 Windows 回环地址当作远端回环地址。

- 已有合适中继：核对使用许可、连接方式、指纹及目标域名范围，不要求用户再提供 VPS 规格或 SSH 权限。没有可信中继时，询问是否使用已有授权主机；不代租、购买或开放端口。
- 需要新中继：在获准的主机上核实架构、服务管理器、资源余量、可用接入方式及供应商允许的出口区域。优先复用已验证的上游 SOCKS5；没有代理时先确认允许直连，不要按端口号猜代理类型。
- 只合并询问影响方案或授权的未决项。例如：「我找到了 Claude Code 和 Codex。你要哪一个？现有中继是否允许处理该工具的推理请求？」已知的答案不重复问。证书信任、服务器写入、全机权限、增加可解密主机和有损图片转换没有明确许可时，分别说明影响并等确认，不把一句安装请求当成全部授权。
- 写入前给一段简短预告：目标 Agent、实际 API 主机与协议、独立目录与端口、受限 CA 作用域、受信中继、要创建的入口及回退方法。已有文件先做只限所有者的备份；不明确或不兼容的部分停在只读结果，继续其余已授权步骤。

---

## 2. 必须严格遵守的 5 条安全与操作红线

1. **绝对禁止自动杀掉或重启用户现有代理与工作窗口**：
   - **严禁**执行 `taskkill` / `Stop-Process` / `killall` 重启用户正在运行的本地代理进程（`v2rayN` / `Clash` / `mihomo` / `xray` / `sing-box`）或当前活跃的 AI IDE 窗口，否则会直接切断网络与当前 AI 会话。
   - 不自动接管运行中的窗口、代理、VPN、账号切换器或另一套 TokZip / AGY。仅复用已明确授权且身份、目录与配置一致的实例。升级需让用户自行退出对应实例；双端口归属不明就停下，不改路由、不静默提权。
2. **密钥与凭据零泄露**：
   - **严禁**在聊天回复、命令回显、提交记录或监控页面中打印 `relay_psk`、`ca.key`、`server.key` 或用户的 Authorization Token / Cookie / Prompt 内容。
   - Unix 的 `psk.key`、`server.key`、`ca.key`、`config.json` 设为 `0600`；Windows 用当前用户私有 ACL。不要把密钥放入命令参数、`.lnk` 或日志。不公开真实主机、用户名、私有路径、请求全文、查询参数或原始体检 JSON。
3. **最小白名单 + X.509 Name Constraints 密码学锁域**：
   - 本地根证书（CN=`TokZip Local WAN Accelerator CA`）默认启用 `PermittedDNSDomainsCritical = true`，将签发能力严格限定在白名单 AI 推理域名内。
   - **严禁**把登录/认证域名（如 `accounts.google.com`、`oauth2.googleapis.com`、`auth0.com`）或泛域名加入 `target_domains`。非白名单域名与非 443 端口流量必须 100% 零解密原字节透传。
4. **中继端强制 TLS 1.3 + 证书指纹钉扎 + 404 隐身**：
   - 服务端最低 TLS 1.3；客户端必须配置服务端叶子证书的 `relay_cert_sha256` 进行精确指纹钉扎校验。
   - 所有中继请求必须携带 256-bit 随机 `X-Relay-Auth`（服务端常量时间校验），鉴权失败或非法路径一律静默返回 `HTTP 404`。服务端块缓存与 Recipe 全部纯内存 LRU（零落盘）。
5. **零侵入 IDE 本体原则**：
   - **严禁**修改 AI IDE 安装目录内的可执行文件、补丁脚本、系统桌面官方快捷方式或第三方多账号切换器的“主程序路径”设置。
   - 使用独立启动器为新进程传递代理与证书环境，不改全局环境或永久代理。单实例程序可能复用旧窗口，不能把“启动成功”当成已经接入。

---

## 3. 服务端部署（资源档位与接入方式分别选择）

官方一键安装脚本 `scripts/install-server.sh` 已内置架构检测（`amd64`/`arm64`）、GitHub Releases 下载、`SHA256SUMS.txt` 校验、随机 256-bit `psk.key`（`0600`）生成、TLS 1.3 自签证书签发以及 `systemd` / Alpine `OpenRC` 双服务管理支持。

以下示例假定管理员已从 `v1.1.0` 标签取得并审阅 `scripts/install-server.sh`，工作目录为该版本仓库根目录。仅在获准的新主机上执行。`YOUR_APPROVED_API_HOST` 要替换为第 5 节确认的精确主机名，不是 URL。若已有匹配中继，跳过安装；不同信任主体不得共用一个中继的缓存、证书和密钥。

<a id="resources"></a>

### 资源档位与升级

新装未指定档位时，安装脚本取 `/proc/meminfo` 和 cgroup v2/v1 中可识别内存上限的最小值，**不是当前空闲内存**。若配额不可见或与其他服务共用主机，请按剩余预算显式选档。

| 新装可识别上限 | 档位 | Go 运行时 | 中继参数 |
| --- | --- | --- | --- |
| ≤160 MiB | `--micro` | `GOMEMLIMIT=32MiB GOGC=50 GOMAXPROCS=1` | `-cache-mb 8 -cache-ttl 4h -max-recipes 16 -max-reconstruct 1 -max-inner-mb 8 -no-downlink-gzip` |
| >160 至 224 MiB | `--low-mem` | `GOMEMLIMIT=68MiB GOGC=35 GOMAXPROCS=1` | `-cache-mb 32 -cache-ttl 4h -max-recipes 64 -max-reconstruct 1 -max-inner-mb 24` |
| >224 MiB | 标准 | Go 默认 | 使用服务端默认值 |

- **共用 128 MB RAM / 15% CPU**：优先显式 `--micro`，在其他机器构建和跑基准。该档缩小缓存、限制同时重构与上传的请求数，关闭中继额外的下行 Gzip，会牺牲部分命中率和下行省流。`-max-inner-mb` 限制解压后的协议内帧（含元数据、哈希和新块），不等于复用缓存还原后的原始请求体上限。
- `GOMEMLIMIT` 是 Go 运行时软目标，不是进程 RSS 硬上限；`GOMAXPROCS=1` 不保证 CPU ≤15%。用实际的低频负载观察 RSS、CPU 限流、同机服务及回退情况，余量不足则停止加压。不能据此宣称已在目标主机实测通过。
- **新装**：使用相互兼容的中继和客户端，可直接选择目标档位。以下 Tier A/B 命令是新装示例，旧版升级不要直接照抄。
- **旧版升级分三步**：① 仅指定 `--version v1.1.0` 升级中继代码，保留原资源档并验证服务，确认缺块响应带 `428` + `X-TokZip-Missing: 1`；② 升级并确认连接该中继的**所有客户端**均识别 `413` + `X-TokZip-Bypass: 1`；③ 再按需显式传 `--micro` 或重传 `--low-mem` 应用新限额，两者互斥。旧客户端不识别该协议标记，会把中继超限的 `413` 直接交给调用者。未确认全部客户端之前不要收紧限额。
- **覆盖边界**：脚本已生成的 `systemd`/`OpenRC` 服务默认保留参数、内存环境和目录；显式传 `--listen`、`--allowed-domains`、`--upstream-proxy` 或档位才覆盖对应设置。手工修改后无法识别的服务命令或证书、私钥、PSK 文件路径，或与现有服务不同的 `--install-dir`，都会导致安装器拒绝覆盖。目标二进制不支持所需参数时也会在替换前停止。
- **服务与回滚**：仅在用户主动在目标服务器执行安装脚本升级时，脚本才管理该机的 `tokzip-server`，不涉及本地代理、其他服务或 AGY。升级保留原开机启用状态；原本停用的服务只更新文件（systemd 重载单元），不自动启动；无法确认状态则拒绝替换。无支持的服务管理器时需手动启动并验证。
- **失败后核验**：升级启动或就绪检查失败时，脚本尝试还原旧文件并重载旧 systemd 单元。只有服务原本运行且本次已尝试重启时，才尝试恢复服务；旧单元重载失败则不重启。即使回滚成功，升级仍返回失败。请核对 init 状态、实际监听和健康检查，必要时由管理员手动重载或启动中继。

### Tier A：独立公网端口

```bash
sudo sh ./scripts/install-server.sh \
      --version v1.1.0 \
      --listen 0.0.0.0:18443 \
      --san YOUR_VPS_IP_OR_DOMAIN \
      --allowed-domains YOUR_APPROVED_API_HOST \
      --install-dir /opt/tokzip
```

- 新装资源档按上节选择。`--allowed-domains` 替换完整列表，不是追加；共享给同一所有者的多个实例时，不得意外删除其他已批准主机。
- 仅在获准范围内由管理员放行指定 TCP 端口，尽量限定来源；用户未同意公开监听时不要选此方案。
- 安装结束时脚本会输出 `CERT_SHA256` 指纹与 `psk.key` 路径（默认 `/opt/tokzip/psk.key`）。**读取并写入本地 `config.json` 时请勿在公共终端/聊天记录中明文贴出 PSK。**

### Tier B：NAT / LXC 内部回环（不新增公网端口）

适合共享 IPv4 的低配小鸡（常见 Debian/Ubuntu LXC 或 Alpine Linux `OpenRC`），且机器上已部署 `sing-box 1.12+`：

#### 步骤 B1：仅监听回环（以下按共享 128 MB 主机选 `--micro`）

```bash
sh ./scripts/install-server.sh \
      --version v1.1.0 \
      --listen 127.0.0.1:18443 \
      --san relay.internal.example \
      --allowed-domains YOUR_APPROVED_API_HOST \
      --micro \
      --install-dir /opt/tokzip
```

192 MB 主机有充足余量时可将 `--micro` 换为 `--low-mem`。是 `--listen 127.0.0.1:18443` 限制了监听范围；仅选择资源档位不会限制监听地址。

#### 步骤 B2：由管理员确认 VPS 已有回环接入

若管理员已提供内网入口，只验证路径，不重配代理。以下是供服务器管理员评估的独立变更，**不属于默认部署授权**，也不适用于用户本机代理。没有单独批准或没有安全的维护窗口时，到此停止并告知缺口。

1. **先备份原配置到 `/root/`（绝不要备份在 `/etc/sing-box/` 目录下！）**：
   ```bash
   cp /etc/sing-box/config.json /root/sing-box-config.bak.json && chmod 600 /root/sing-box-config.bak.json
   ```
2. 先确认同机服务仍有资源余量；不要把 TokZip 的运行参数套用到已有代理，也不要擅自修改其资源限制。
3. 在 `sing-box` 配置的 `route.rules` **最前面**插入如下规则：

```json
{
  "domain": ["relay.internal.example"],
  "override_address": "127.0.0.1",
  "override_port": 18443,
  "outbound": "direct"
}
```

4. 由管理员运行 `sing-box check -c /etc/sing-box/config.json`，自行安排变更生效和失败回退；部署助手不重载或重启现有代理。
5. 本地客户端 `config.json` 配置对应中继：
   - `"relay_url": "https://relay.internal.example:18443/v1/relay"`
   - `"direct_relay": false`（经本地上游代理接入这台 VPS 的 `sing-box` 隧道，再内部回环进 `tokzip-server`）。

### 服务端无 Release 时的源码编译回退

仅当没有兼容 Release 或无法下载时使用（需 Go 1.24+）。以下只演示**新装**编译和初始化；在开发机为目标架构构建，勿在共享小主机上编译。已有安装不得覆盖密钥和证书。

```bash
# 已核对源码版本的开发机仓库根目录；ARM64 将 amd64 改为 arm64
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w -X main.Version=custom" -o tokzip-server ./cmd/tokzip-server
```

将二进制传到目标机并比对两端 SHA-256 后，在目标机运行：

```bash
(
  set -eu
  umask 077
  mkdir /opt/tokzip
  install -m 755 ./tokzip-server /opt/tokzip/tokzip-server
  openssl rand -hex 32 > /opt/tokzip/psk.key
  /opt/tokzip/tokzip-server -gen-cert -cert /opt/tokzip/server.crt -key /opt/tokzip/server.key -san YOUR_VPS_IP_OR_DOMAIN
)
```

`-gen-cert` 生成证书后退出。还需单独按所选档位配置服务、指定监听地址与密钥文件并验证就绪；直接运行服务端不会执行安装脚本的自动选档。

---

## 4. 本地客户端部署（Windows / macOS / Linux）

<a id="download"></a>

### 4.1 下载并校验预编译二进制

**先确定实例目录。** 默认目录是 Windows `%LOCALAPPDATA%\tokzip` 或 macOS/Linux `~/.local/share/tokzip`。给不同目标或信任范围建独立目录，例如 `tokzip-claude`、`tokzip-codex`、`tokzip-dsh`。下文以 `tokzip-claude` 为例，实际操作时统一替换；每个目录内保存本实例的程序、配置、受限 CA、日志和模式覆盖。两个同时运行的实例还需要两对不同的回环端口，不能复用相同的代理或管理端口。

先确认旧客户端未运行且已备份。以下按新装示例下载到独立暂存目录，**所有所选产物验证成功后才安装**。Windows 监控和建快捷方式脚本来自同一标签的源码 `scripts/`，不假定它们列在二进制校验清单里。保留脚本的 UTF-8 BOM 并置于稳定的本地目录，不要让 `.lnk` 指向临时下载目录。任一命令失败即停，勿单独执行后面的移动步骤。

#### Windows（PowerShell）

```powershell
& {
    $ErrorActionPreference = 'Stop'
    $Dir = Join-Path $env:LOCALAPPDATA 'tokzip-claude'
    if (Test-Path -LiteralPath $Dir) { throw 'Instance directory exists; inspect and back up before upgrading.' }
    $Stage = Join-Path $Dir ([guid]::NewGuid().ToString())
    New-Item -ItemType Directory -Force -Path $Stage | Out-Null
    $Base = 'https://github.com/wangwingzero/tokzip/releases/download/v1.1.0'
    Invoke-WebRequest "$Base/SHA256SUMS.txt" -OutFile "$Stage\SHA256SUMS.txt"
    foreach ($Asset in 'tokzip-client-windows-amd64.exe', 'tokzip-launch-windows-amd64.exe') {
        $Pattern = '^([0-9a-fA-F]{64})  ' + [regex]::Escape($Asset) + '$'
        $Entries = @(Select-String -LiteralPath "$Stage\SHA256SUMS.txt" -Pattern $Pattern -CaseSensitive)
        if ($Entries.Count -ne 1) { throw "Expected one checksum for $Asset" }
        Invoke-WebRequest "$Base/$Asset" -OutFile "$Stage\$Asset"
        $Actual = (Get-FileHash -Algorithm SHA256 -LiteralPath "$Stage\$Asset").Hash
        if ($Actual -ne $Entries[0].Matches[0].Groups[1].Value) { throw "SHA256 mismatch for $Asset" }
    }
    Move-Item -LiteralPath "$Stage\tokzip-client-windows-amd64.exe" -Destination "$Dir\tokzip-client.exe"
    Move-Item -LiteralPath "$Stage\tokzip-launch-windows-amd64.exe" -Destination "$Dir\tokzip-launch.exe"
    Move-Item -LiteralPath "$Stage\SHA256SUMS.txt" -Destination "$Dir\SHA256SUMS.txt"
    Remove-Item -LiteralPath $Stage
}
```

#### macOS / Linux（Bash）

```bash
(
  set -euo pipefail
  umask 077
  DIR="$HOME/.local/share/tokzip-claude"
  mkdir -p "$HOME/.local/share"
  mkdir "$DIR"
  STAGE=$(mktemp -d "$DIR/.download.XXXXXXXX")
  OS=$(uname -s | tr '[:upper:]' '[:lower:]')
  case "$(uname -m)" in
    x86_64) ARCH=amd64 ;;
    arm64|aarch64) ARCH=arm64 ;;
    *) echo 'Unsupported architecture' >&2; exit 1 ;;
  esac
  BASE='https://github.com/wangwingzero/tokzip/releases/download/v1.1.0'
  curl -fsSL "$BASE/SHA256SUMS.txt" -o "$STAGE/SHA256SUMS.txt"
  cd "$STAGE"
  CHECK=(sha256sum)
  if ! command -v sha256sum >/dev/null 2>&1; then CHECK=(shasum -a 256); fi
  verify_asset() {
    local asset="$1" expected actual
    expected=$(awk -v file="$asset" '$2 == file {print $1; count++} END {if (count != 1) exit 1}' SHA256SUMS.txt)
    [[ "$expected" =~ ^[0-9a-fA-F]{64}$ ]] || { echo "Invalid checksum: $asset" >&2; exit 1; }
    curl -fsSL "$BASE/$asset" -o "$asset"
    actual=$("${CHECK[@]}" "$asset" | awk '{print $1}')
    [[ "$actual" == "$expected" ]] || { echo "SHA256 mismatch: $asset" >&2; exit 1; }
    chmod +x "$asset"
  }
  CLIENT="tokzip-client-$OS-$ARCH"
  LAUNCH="tokzip-launch-$OS-$ARCH"
  verify_asset "$CLIENT"
  if [[ "$OS-$ARCH" == linux-arm64 ]] && ! grep -Fq "  $LAUNCH" SHA256SUMS.txt; then
    echo 'Linux ARM64: build tokzip-launch separately before using it.' >&2
    LAUNCH=''
  else
    verify_asset "$LAUNCH"
  fi
  mv -f "$CLIENT" "$DIR/tokzip-client"
  if [[ -n "$LAUNCH" ]]; then mv -f "$LAUNCH" "$DIR/tokzip-launch"; fi
  mv -f SHA256SUMS.txt "$DIR/SHA256SUMS.txt"
  cd "$DIR"
  rmdir "$STAGE"
)
```

#### 本地无 Release 时的源码编译回退

在已核对版本的源码根目录操作。仅 Linux ARM64 缺启动器时，只执行对应的启动器构建，保留已校验的客户端。示例按 macOS/Linux 本地构建；Windows 使用 `.exe` 后缀和 Windows 安装目录。

```bash
(
  set -eu
  DIR="$HOME/.local/share/tokzip-claude"
  mkdir -p "$DIR"
  CGO_ENABLED=0 go build -ldflags="-s -w -X main.Version=custom" -o "$DIR/tokzip-client" ./cmd/tokzip-client
  CGO_ENABLED=0 go build -ldflags="-s -w -X main.Version=custom" -o "$DIR/tokzip-launch" ./cmd/tokzip-launch
)
```

### 4.2 编写 `config.json`

在该实例目录下创建 `config.json`（参考 [代理示例](configs/config.example.json) 与 [直连示例](configs/config.direct.example.json)）。`tokzip-client -data-dir <目录>` 为 `config.json`、`certs/`、`mode.override` 和 `tokzip-client.log` 提供默认路径；显式 `-config`、`-log`、`-cert-dir`、`-override-path` 优先，配置内的 `cert_dir`、`override_path` 也优先于目录默认值。**只改 `-config` 不等于实例隔离**。复用旧配置前检查这些路径，不能串用其他实例的证书、模式或日志。使用绝对路径，保证仅本用户可访问。

`listen_addr` 和 `admin_addr` 必须是本机回环上的两个不同空闲端口，管理接口没有独立登录保护。先核对端口所有者，已有实例或冲突时另选端口，不抢占。例如第一套用 `10828/10829`，第二套可在确认空闲后用 `11828/11829`。不要让 `upstream_socks5` 指向本实例自身。

- **模式 1：复用本地现有上游 SOCKS5 代理**（如 `v2rayN` `127.0.0.1:10808` 或 `Clash` `127.0.0.1:7890`）：
  - `upstream_socks5`: `"127.0.0.1:10808"`
  - 若走 Tier A 直连 VPS 且本地到 VPS 直连快：设 `"direct_relay": true`；若走 Tier B（`relay.internal.example`）或需经上游代理绕行优化线路：设 `"direct_relay": false`。
- **模式 2：无本地代理、纯直连海外中继**：
  - `upstream_socks5`: `"direct"`，并设 `"direct_relay": true`。此时非白名单流量与中继连接均直接由本机 TCP 拨号，无需本地 SOCKS5 代理。
- **多中继自动匹配（可选）**：
  - 在 `relays` 数组配置多个 `RelayProfile`（含 `name`、`match_hosts`、`relay_url`、`relay_psk`、`relay_cert_sha256`、`broadband_dedup`、`direct_relay`、`default`），并可选填写 `v2ray_config_path` 供 `tokzip-client` **只读解析**当前选中节点，实现本地→同地中继→API 同区就近匹配（绝不修改或重启上游代理）。
- **普通宽带首次使用**：`auto` 仅当上游节点主机名或 IP 命中 `match_hosts` 且该中继启用 `broadband_dedup` 时走中继，否则 `bypass`。两份示例均无节点匹配；`default: true`、`direct_relay: true` 都不会强制开启去重。首次验收请在看板选择 `broadband-dedup`，使用默认中继或匹配到的中继。只有 Windows 会自动探测网络状态；其他系统如需计费/卫星模式，请手动选择。
- **图片**：示例及未配置时均为 `image_slim_enabled: false`。仅当此项为 `true` 且生效模式为 `satellite`（包括自动进入）时，部分内嵌 PNG/JPEG 会被有损缩放或转码为 JPEG。需要保留原图时保持关闭或选择 `satellite-lossless`。

单一主机示例（仅适用于已确认通过 Anthropic 官方 API 的情形；其他 Agent 按第 5 节替换，不能照抄域名）。凭据和指纹占位符仅在本机私有文件内替换，不能粘贴进对话：

```json
{
  "listen_addr": "127.0.0.1:10828",
  "admin_addr": "127.0.0.1:10829",
  "upstream_socks5": "127.0.0.1:10808",
  "target_domains": ["api.anthropic.com"],
  "broadband_min_bytes": 65536,
  "image_slim_enabled": false,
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

1. **先核对范围再生成。** 只在全新实例或经明确批准的轮换中生成；已有 CA 匹配时复用。`-gen-ca` 若缺少配置或域名，可能使用内置默认域名，因此要先检查非空、合法的 `target_domains`，显式传入对应 `-config`。不为“先试试看”扩大白名单、改用 `-non-critical` 或关闭证书验证。示例假定 `cert_dir` 未另行指定。
   - Windows：`$Dir = Join-Path $env:LOCALAPPDATA 'tokzip-claude'`，然后 `& "$Dir\tokzip-client.exe" -data-dir $Dir -config "$Dir\config.json" -gen-ca`。
   - macOS / Linux：`DIR="$HOME/.local/share/tokzip-claude"`，然后 `"$DIR/tokzip-client" -data-dir "$DIR" -config "$DIR/config.json" -gen-ca`。
   - 生成后先核查公钥证书的 SHA-256、有效期、关键域名约束和主机列表。若与批准范围不同，停止，不导入。私钥不出本机。
2. **按批准的最小信任范围导入公钥证书。** 先确认目标运行时用哪个信任库，优先仅目标进程或当前用户；改为全机信任、使用管理员权限或更换证书都需单独授权。以下示例只选适用的一种：
   - **Windows（仅当前用户商店，免改全机）**：
     ```powershell
     certutil -user -addstore Root "$Dir\certs\ca.cer"
     ```
   - **macOS（当前用户登录钥匙串）**：
     ```bash
     security add-trusted-cert -r trustRoot -k ~/Library/Keychains/login.keychain-db "$DIR/certs/ca.cer"
     ```
   - **Linux**：
     - 系统级（Debian / Ubuntu）：
       ```bash
       sudo cp -n "$DIR/certs/ca.cer" /usr/local/share/ca-certificates/tokzip-claude.crt
       sudo update-ca-certificates
       ```
     - 系统级（RHEL / Fedora / Rocky）：
       ```bash
       sudo cp -n "$DIR/certs/ca.cer" /etc/pki/ca-trust/source/anchors/tokzip-claude.crt
       sudo update-ca-trust extract
       ```
      - 无 root 权限时可按目标运行时单独配置信任，例如 Node 的 `NODE_EXTRA_CA_CERTS`。这不等于安装到系统信任库，不能据此判定下面的系统验证已通过。
3. **验证所选信任范围**：Windows 用 `& "$Dir\tokzip-client.exe" -data-dir $Dir -verify-ca`，macOS / Linux 用 `"$DIR/tokzip-client" -data-dir "$DIR" -verify-ca`。它验证系统信任，默认测试首个允许主机；可按批准主机逐一加 `-domains <单一主机>`。系统信任失败时不能称其通过；如仅配置进程级信任，单独验证实际运行时，标明系统信任未配置。不要把一次系统握手成功当作所有 Agent 均信任。

<a id="entrypoints"></a>

### 4.4 零侵入启动与监控台

先确认是哪个目录里哪个进程在监听两个回环端口，并确认配置、证书、模式路径都属于该实例。未运行时，仅经授权启动该目录的 `tokzip-client -data-dir <目录>` 或交互监控台；已运行时只复用已确认的实例。**只有监听成功不代表就是 TokZip。**

**Windows：由 AI 建好并交付 `.lnk`，不要只发命令。** 在同标签的稳定源码目录中，使用同目录的 [new-shortcut.ps1](scripts/new-shortcut.ps1) 和 [monitor.ps1](scripts/monitor.ps1)，从下面各例按实际情况选用，不要全跑。`-Name` 是显示名，不会自动找到同名 Agent。需要启动的 GUI 用实际存在的 `.exe` 绝对路径，不能用 CLI 包装脚本、带参数字符串或旧快捷方式代替。商店应用没有可靠的可执行文件入口时使用 `-MonitorOnly`，不要据此声称已接入。

```powershell
$Dir = Join-Path $env:LOCALAPPDATA 'tokzip-claude'
.\scripts\monitor.ps1 -DataDir $Dir -Once
.\scripts\new-shortcut.ps1 -Name 'Claude Code' -DataDir $Dir -MonitorOnly
```

- `-Once` 是监控脚本的只读体检，不启动客户端、不切模式。上例第三行创建供 CLI 使用的常驻控制台快捷方式。`-MonitorOnly` 不显示 `A`、不启动桌面 Agent，**不等于**禁止启动 TokZip 客户端；交互监控可按需启动客户端。
- 默认 Antigravity 桌面入口：`.\scripts\new-shortcut.ps1 -Name 'Antigravity' -DataDir $AgyDir`。`$AgyDir` 是该工具的独立 TokZip 目录。未传 `-TargetExe` 且未指定 `-MonitorOnly` 时，常驻控制台的 `A` 默认指向 Antigravity。
- 其他桌面 GUI：`.\scripts\new-shortcut.ps1 -Name 'Codex Desktop' -DataDir $CodexDir -TargetExe $GuiExe`。先把两个变量设为已核实的实例目录和 GUI 可执行文件绝对路径。`A` 按需启动目标，不接管已运行窗口。`Q` 确认后仅关闭监控台，不停止客户端、代理或目标应用。
- 可选独立看板：`.\scripts\new-shortcut.ps1 -Name 'Claude Code 看板' -DataDir $Dir -OpenDashboard`。双击时可能先按需启动所选 TokZip 客户端，然后只打开网页看板，不常驻控制台、不启动目标应用。不要搭配 `-TargetExe` 或 `-MonitorOnly`。默认在当前用户桌面建 `<名称> - TokZip 加速监控台.lnk`，可用 `-OutputPath <完整路径.lnk>` 指定已有目录内的新位置；已存在时不覆盖，改名或请用户确认保留哪个。
- 交付前只读核实 `.lnk` 的实际路径、目标脚本、`-DataDir` 和选项；不要用双击验证来意外启动应用。`-LegacyAgy` 仅供监控脚本在**同一 `-DataDir`** 内识别旧版 AGY 过渡，不是自动迁移、跨目录接管或新装默认选项。

**交互 CLI：单独交付可在原项目终端运行的命令。** 确认该实例已就绪后，在 Windows 将 `$CliExe` 设置为实际可执行文件绝对路径，运行：

```powershell
& "$Dir\tokzip-launch.exe" --client-dir $Dir --no-start --fallback-proxy= --dry-run --wait --exec $CliExe
& "$Dir\tokzip-launch.exe" --client-dir $Dir --no-start --fallback-proxy= --wait --exec $CliExe
```

macOS/Linux 对应形式：`"$DIR/tokzip-launch" --client-dir "$DIR" --no-start --fallback-proxy= --wait --exec "$CLI_EXE"`。若入口是别名、`.ps1` 或 `.cmd`，先查明实际可执行文件和必要参数；Windows 优先原生 `.exe`，确认是 Node CLI 时可用 `--wait --exec $NodeExe -- $EntryScript`。不拼接 shell 命令，不绕过批处理参数限制，无法确认就停下。不要把交互 CLI 当作 GUI 隐藏启动。

- `--client-dir` 选择实例并读取 `listen_addr`，可用 `--proxy` 明确覆盖。`--no-start` 不代启 TokZip；`--fallback-proxy=` 禁止回退，避免把另一条链路误判成成功。仅用户允许时才配置其他回退代理或 `direct`。
- `--dry-run` 不启动客户端或目标。核对 `clientExists`、`exeExists`、计划代理、证书路径，别输出完整启动参数。`proxy ready: false` 表示尚未就绪；`true` 也不是归属证明。`--exec` 默认不等待，`--wait` 保留交互并返回退出码；在可执行文件后加 `--` 再传目标参数。`--version` 只能检查参数传递，不是推理验收。
- 管理地址用该目录 `admin_addr`，不要固定访问 `10829`。先核对 `/stats`，再按名称确认 `/relay-health` 的 `relays[].ok`。普通宽带首次测试可由用户选 `broadband-dedup`，确认 `effective_mode` 和 `active_relay` 后新建连接；旧连接可能仍在旁路。

---

<a id="agent-routing"></a>

## 5. 按实际 API 选择接入方式

先从目标进程的有效供应商设置、API 基址及已获准查看的脱敏记录，确认**谁在发请求、送到哪个主机与路径、使用什么传输**。下列只是候选线索，不是预设白名单，不要为几个产品一次勾选所有域名。

- **Antigravity**：桌面 GUI 与 `agy` CLI 分开判断。桌面端可用默认启动器；核对真正发请求的语言服务。`daily-cloudcode-pa.googleapis.com`、`cloudcode-pa.googleapis.com`、`generativelanguage.googleapis.com` 是内置候选，只选实际使用的 `generateContent` / `streamGenerateContent` 主机。
- **Claude Code**：终端用 `--wait --exec`。官方 API 常见 `api.anthropic.com` 的 `/v1/messages`；用户配置了网关或其他提供商时，以生效基址和真实请求路径为准，不自动添加官方主机。
- **Codex**：区分桌面应用、CLI、IDE 扩展及其后台进程。API 提供商可能使用 `api.openai.com` 的 `/v1/responses` 或自定义网关。订阅登录不等于 API 路由；若实际使用混合登录/会话站点、WebSocket 或不受该代理控制的后台服务，先报告不适用或待验证，不把整个站点纳入解密范围。
- **DSH（DeepSeek Harness）**：按实际 `dsh` 命令、当前提供商和路由配置识别。若实际使用 DeepSeek API，候选是 `api.deepseek.com` 的 `/chat/completions` 或 `/v1/chat/completions`；兼容网关也可能走 `/messages` 或 `/responses`。有回退路由时区分本轮真正命中的主机；不要为了覆盖备用服务自动增加域名。

**主机才是作用域，路径不是。** 只接受已授权、专用于推理的精确 DNS 主机，不加协议、端口、路径、IP、通配符、父域、登录或 OAuth 主机。`/messages`、`/responses`、`/chat/completions`、`generateContent` 和 `>= 4 KiB` 只是统计线索，并非按路径授权。一个主机兼有敏感非推理流量时，不靠 URL 路径隔离，改用用户认可的独立 API 域名或保持旁路。

核对中继实际允许列表覆盖所需主机，本机 `target_domains` 与受限 CA 的 `PermittedDNSDomains` 均为获批的最小集合，再对照 `/stats.allowed_domains`。内置中继默认含三个 Google 主机、`api.openai.com`、`api.anthropic.com`，不代表实际实例仍沿用默认值，也不自动包含 DeepSeek 或自建网关。变更范围时先获许可，再更新中继允许列表、准备独立配置和匹配 CA，按第 4.3 节验证；切换后按指纹保留或退役旧证书。不要为解决不匹配而无声扩大范围。

目标运行时必须实际走此代理、信任该 CA，并发出能处理的 HTTPS 请求。HTTP `CONNECT` / SOCKS5 是接入方式，**不是所有上层协议都能去重**。普通 HTTPS 请求及流式 HTTP 响应要逐一验证；不能把 SSE 成功推广到 WebSocket、QUIC/HTTP3、证书固定或自有传输。无法验证时保留原入口，不关闭安全校验。

---

## 6. 高频踩坑清单（执行前务必规避）

1. **`sing-box 1.12+` 规则位置陷阱**：
   - `override_address` 与 `override_port` **必须写在 `route.rules` 中**，绝对不要写在 `outbounds` 的 `direct` 节点上（1.12+ 会报错拒绝启动）。任何修改前必须备份，修改后必须先跑 `sing-box check -c <config.json>` 再重载。
2. **Alpine Linux OpenRC `/etc/sing-box/` 目录陷阱**：
   - Alpine 官方 `sing-box` 服务脚本使用 `-C /etc/sing-box` 参数，会自动合并加载该目录下**所有 `.json` 文件**！旧配置备份**绝对不能**留在 `/etc/sing-box/*.bak.json`，必须移到 `/root/` 并 `chmod 600`，否则双文件冲突导致服务起不来。
3. **不改系统网络策略**：
   - 部署 TokZip 不需要启用 Windows 实验性 `bbr2`，也不应改网卡、路由、DNS、全局代理或 VPN。
4. **Electron 单实例锁与第三方多账号切换器**：
   - **严禁**把第三方多账号切换器里的“IDE 可执行文件路径”改成 `tokzip-launch`。用独立入口启动目标工具；若它会复用旧实例，让用户保存工作后自行退出再试，不接管切换器。
5. **小型 VPS 资源与测速纪律**：
   - 参见[资源档位与升级](#resources)。共享小主机避免多窗口高并发、`dd`、压力测试和本机编译；手机计费热点与机上卫星网严禁跑大流量下载测速。
   - 请求体超过 64 MiB 或编码不支持时，完整走已配置上游（SOCKS5 或直连），不截断。只有未提交或协议 `428`/`413` 明确确认未转发时，才允许补块或回退。可能已经提交且结果未知时返回 `502`，不自动重发；30 秒熔断仅影响后续请求，不要盲目重复提交。详见 [SECURITY.md](SECURITY.md)。
6. **上游拒绝请求**：
   - `403` 可能来自中继白名单，也可能来自供应商账号、权限或服务区域限制。核对实际返回方及获准配置，不靠扩大域名或切换地区绕过限制。

---

<a id="verification"></a>

## 7. 验收与交付：连通和实际省流分开报告

> **`doctor` 验收铁律（严禁混为一谈）**：
> 必须区分 **管道健康（第 1–6 步）** 与 **真实推理生效（第 7–8 步）**。健康检查成功、历史累计命中或合成基准均不能替代本次真实对话。未取得两轮真实证据时报告“尚未验证”。`doctor` 技能只读，不负责启动、重配或代用户发起计费请求。

逐项记录「已验证 / 未验证 / 不适用」，不要为了补齐清单擅自联网、改系统或发起付费对话。多个 Agent 或实例分别给结论。

### 阶段一：管道健康（Plumbing Healthy）

1. **二进制完整性与版本核验**：
   - Release 产物必须通过对应 `SHA256SUMS.txt` 校验；自行编译的组件另记源码版本和构建校验值。用对应目录的程序执行 `tokzip-server -version`、`tokzip-client -version`、`tokzip-launch --version`，核对监控及快捷方式脚本来自同一标签，不把磁盘版本视为运行版本。
2. **源码编译/回归测试与本地基准（若从源码构建或需离线复现）**：
   - 在仓库根目录执行 `go vet ./...` 与 `go test -race -count=1 ./...`，确保 FastCDC 插字复用、Chunk #0 Recipe Δ `FindBestRun`、`428` 自愈补块、下行流式 Gzip 逐块 Flush、30 秒熔断 Fail-Open、X.509 Name Constraints 拒签、自定义域名与纯直连测试全部通过。
   - 可在开发机运行 `python3 scripts/bench.py`（Python 标准库 + Go 测试）检查合成负载。不得在共享小主机上运行，不能代替实机资源或真实对话验收。
3. **服务端 TLS 1.3 + PSK 鉴权 + 404 隐身验证**：
   - 不带 `X-Relay-Auth` 访问中继 `/healthz` 必须返回 **`HTTP 404`**；
   - 在第 4.4 节已启动或复用客户端后，从已确认归属的 `admin_addr` 检查 `/relay-health` 返回 HTTP 200，`relays` 数组非空且目标中继的 `ok` 为 `true`。此操作会让客户端访问配置的中继，离线任务跳过。逐项报告其他中继状态，响应不得含 PSK。
   - 对照中继 `/healthz` 经 `relays[]` 返回的 `cache_capacity_bytes`、`max_inner_bytes`、`downlink_gzip` 核对档位。微型档前两项都应为 8388608，第三项为 `false`；旧端缺字段记作未知，不要推断为零或已关闭。
4. **受限 CA 信任与作用域验证**：
   - 对对应实例运行 `tokzip-client -data-dir <目录> -verify-ca`；仅进程级信任时按第 4.3 节单独记录；
   - 确认 `ca.cer` 的 `PermittedDNSDomains` 仅包含预期白名单域名，绝不包含登录域名或通配符。
5. **启动器自检**：
   - 对实际目标执行 `tokzip-launch --client-dir <目录> --no-start --dry-run`，非默认目标加 `--exec <实际可执行文件>`，确认 `clientExists=true`、`exeExists=true`、代理和证书路径符合预期。不能用演练代替实际接入。
6. **本地看板与零密泄冒烟检查**：
   - 使用对应实例的回环管理地址，不跟随重定向。核对 `GET /`（200 HTML）、`GET /stats?limit=10`（200 JSON）与第 3 步的 `/relay-health`；
   - 断言三者响应体中**绝对不包含** `relay_psk` 或任何私钥片段。

### 阶段二：真实推理生效（Real Inference Verified）

7. **真实多轮 AI 对话端到端验证**：
   - 记录 `/stats` 的 `started_at`、`effective_mode`、`active_relay`、`image_slim_enabled` 和计数基线，确认模式不是 `bypass`。引导用户在同一会话发送至少两轮内容有重复的真实长上下文请求（宽带下每轮请求体至少 `broadband_min_bytes`，默认 65536 字节），确认收到正常回复。
   - 同一进程前后对照：`accelerated_requests` 增量 ≥2、`warm_requests` 增量 ≥1、`chunk_hit_percent > 0`，`fail_open_requests`、`uncertain_requests` 与 `stream_errors` 均未增加。从 `recent` 核对本次路径类别、成功状态、块复用与 `recent[].error`，仅报告脱敏摘要。用两次快照之间新增的原始和线上字节计算节省比例；无可归属增量时不报百分比。若有并发干扰、进程重启或无法对应本次会话，标记待验证。不能把历史样本的 90% 当成必达门槛。
8. **非白名单流量零 MITM 透传验证**：
   - 在许可范围内用非敏感、非白名单的样本核对未由 TokZip 签发证书，不发起登录，不查看 Cookie。一次样本只证明该样本，不能声称所有流量均已验证。

**交付物**：把已创建的 `.lnk` 位置、双击后的行为、实际看板地址和回退方式交给用户；CLI 另给一条填好路径的终端命令，非 Windows 交付等价的启动方式。若未能创建快捷方式，明确报告原因，不说“已配置”。随后分别列出各 Agent 的本地状态、中继状态、真实两轮验证与仍需用户完成的一步。公开记录一律使用占位符，不贴私有目录、真实服务地址或凭据。

---

<a id="rollback"></a>

## 8. 退回原入口与按实例卸载

- **暂时不用 TokZip**：用户保存工作后，自行退出需要切换的目标程序，从原厂图标或未注入代理的终端新开。不要强杀进程。`Q` 只退出监控台；删除 `.lnk` 或卸载插件也不会停止客户端或撤销证书信任。
- **保留代理、绕过中继**：用户在已确认实例的看板里选择 `bypass`，再新建连接、核对实际模式。这不是退出代理，也不保证已建立的连接立刻改变。只读诊断不代为切模式。
- **撤销一次升级**：先列出这次更改的文件、实例及备份。让用户选择维护时间并退出对应实例，再仅恢复其程序、配置和原信任关系；若中继已经收紧限额，先恢复原档位再退旧客户端。重新检查版本、监听归属、证书和连通性。
- **卸载需另外授权**：逐项确认本实例的 `.lnk`、私有目录、证书指纹和信任库，不按显示名批量删除根证书。不要移除其他实例仍依赖的文件或证书。服务端先确认没有其他使用者，由管理员单独撤销对应服务、入口和密钥。不要自动动现有代理、VPN、原厂快捷方式或其他实例。无法证明归属就保留并报告。

---

## 附录：Protocol v2 技术速查（供排障参考）

| 组件 / 参数 | 规格说明 |
| --- | --- |
| **本地双协议端口** | `127.0.0.1:10828`（单端口按首字节 `0x05` 自动区分 SOCKS5 / HTTP `CONNECT`，支持 IP 直连时的 3s TLS SNI Peek） |
| **本地管理与看板端口** | `127.0.0.1:10829`（`GET /`、`GET /stats?limit=200`、`POST /mode?set=...`、`GET /relay-health`） |
| **FastCDC 切块参数** | `Min = 2 KB` / `Avg = 8 KB` / `Max = 32 KB`，确定性 SplitMix64 Gear-Hash，SHA-256 寻址 |
| **Recipe Δ 差分** | `FindBestRun`（最小连续匹配 4 块，`deltaFlag = 2`），首块变动仍可复用中间全部连续块 |
| **二进制帧格式** | `Magic = "AGYW"` + `Version = 2` + `Codec = 1`（`compress/flate` Level 6） |
| **补块与限额** | 中继 `428` + `X-TokZip-Missing: 1` 允许有限补块；`413` 必须同时带 `X-TokZip-Bypass: 1` 和本次匹配的 `X-TokZip-Frame` 回执才能回退。普通 `428`/`413` 不重发；无标记的 `428` 只清空该中继的本地缓存索引。 |
| **双通道与阈值** | 帧 `<= 32 KiB` 走 Fast HTTP/2 池，更大的帧走 Bulk 池；宽带模式 `< 64 KiB`（`broadband_min_bytes`）小请求走已配置上游。 |
| **运行模式** | `auto`（普通宽带须同地匹配）/ `broadband-dedup`（按大小分流）/ `metered`（不设宽带门槛）/ `satellite`（可选有损图片转换）/ `satellite-lossless`（保留原图）/ `bypass`（旁路） |
