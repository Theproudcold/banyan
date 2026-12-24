<div align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/brand/banyan-logo-dark.svg">
    <img alt="Banyan" src="assets/brand/banyan-logo-light.svg" width="360">
  </picture>
  <p><strong>独木成林。</strong> One trunk, many roots.</p>
  <p>Go 1.26 · 可选加密中继 · MCP Stdio · Web 面板 · 桌面客户端</p>
  <p>徽标、配色与命名见<a href="docs/brand-guidelines.md">品牌设计规范</a>。</p>
</div>

Banyan 把 Windows、Linux 和 macOS 设备组成任务集群，分发构建、测试、远程 Agent 和图形自动化任务。Hub 按负载、能力和网络成本调度，Worker 主动连接。支持局域网直连、SSH 云主机和可选的自托管加密中继。可通过桌面端或 MCP 客户端提交任务，并在 Web 面板查看设备、跟踪日志和取回产物。

[多区域中继部署](docs/regions.md) · [跨网连接、设备邀请和维护指南](docs/bridge.md) · [连接协议与故障恢复](docs/worker-transport.md)

**快速导航**

[核心特性](#核心特性) · [获取与构建](#获取与构建) · [快速上手](#快速上手) · [接入 AI 客户端](#接入-ai-客户端) · [CLI 命令与运维管理](#cli-命令与运维管理) · [安全加固、TLS 与配置参考](#安全加固tls-与配置参考) · [Windows 图形节点建议](#windows-图形节点建议) · [许可证](#许可证)

## 核心特性

### 跨区域中继连接

- Hub 可同时连接最多六个中继区域。已配对的 Worker 首先尝试已有直连地址，失败后先用 Bridge 接收任务，再在后台尝试各网卡的同网段地址、IPv6 直连和 QUIC 打洞。中转期间约每 30 秒重试一次，成功后沿用当前任务会话切到直连。详见[路径选择与切换](docs/bridge.md#路径选择与切换)。

### 调度与容错（Phase 1）

- 按 CPU、可用内存、运行任务数和节点能力调度。工作站保护限制图形任务，并在有合适的 Runner 或 Server 时避开超出 CPU 或内存阈值的工作站。
- 自动调度同时考虑网络往返延迟、双向传输速率、重连次数、Git 缓存和同类任务耗时。设备页显示链路状态。支持单节点或全局排空维护、恢复及紧急停止。
- GUI 任务优先分流到 `GUIBusy` 为假的节点。Hub 派单即乐观计入并发数，`max_concurrent_jobs` 限制每节点并发。
- Worker 重启后，Hub 对账并回收遗留的运行中或取消中任务。`/api/jobs/{id}/wait` 由任务状态变更唤醒，支持长轮询。
- Worker 按故障类型退避重连，遵循 Hub 的 `Retry-After`。桌面端本机设备卡片显示最近断线原因、累计重试次数和下次重试时间。收到凭据吊销、身份冲突或协议不兼容通知后会停止自动重连。
- 注册恢复仅查询该节点的未完成任务。新旧版本混用时自动回退到文本消息。支持分块的节点为心跳、取消和暂停预留发送容量，详见[连接协议与恢复边界](docs/worker-transport.md)。
- 自动清理已结束的任务、Worker 产物和闲置的任务分支。任务清理后仍保留累计节省字节统计。

### 高效同步与并发执行（Phase 2）

- Git Bundle 按 Worker 已有提交增量同步。主工作区保留已忽略的构建缓存，同仓并发执行通过 `git worktree` 隔离，默认另有 4 个槽位。
- 命令、流水线、远程 Agent 和远程 Codex 支持任务级 `timeout_sec`，流水线可为每步设置超时。长任务通过 `async` 提交。
- Worker 定期探测 Agent、GPU、Docker 和已授权的 ADB 设备。桌面端和 Web 面板的「刷新能力」可立即重查单台在线设备。
- MCP 插件按需拉起，按 `idle_timeout_sec` 回收空闲进程。工具清单有缓存，可用 `refresh: true` 强制重新发现。
- `transfer_files` 将文件或补丁投递到 Worker 的允许目录，Hub 和 Worker 两端校验 SHA-256。
- WebSocket 和 SSH Stdio 支持双向二进制分块。接收进程仍在运行且缓存命中时，重发的相同大消息可从中断位置继续。文件、产物和任务的大小限制保持不变。

### 实时可观测与 Web 面板

- `GET /api/jobs/{id}/stream` 以 SSE 推送实时日志和状态。面板支持单任务取消，详情包含摘要、错误高亮、执行步骤和 Diff。
- 文本产物支持分页与 Grep。超过内联限制的图片可取回原图并预览，单个原始产物上限 16 MiB。
- `GET /api/jobs` 支持分页和筛选。Web 面板通过 `GET /api/events` 接收节点、能力和任务状态变更。选择「设备」按状态筛选、搜索能力，或切换到列表对照负载。点击运行中的任务名直接看日志。点击设备名管理单台设备。
- Web 面板聚焦实时监控、设备筛选与详情、告警处理及全局暂停/维护/急停；「添加设备」、节点令牌、SSH 云主机与 MCP 接入通过桌面端或 CLI 管理。暂停接单后普通构建可以继续运行。

### 跨平台与安全运维（Phase 3）

- Go 内核可在 Windows、Linux 和 macOS 上以零 CGO 运行，采集原生 CPU、内存指标。macOS 可检测 Aqua 桌面会话。
- Admin Token 与单节点 Worker Token 分层鉴权。动态签发的 Token 仅以 SHA-256 哈希落盘，支持轮换、吊销即时断连和认证失败限流。
- Hub 原生支持 HTTPS/WSS，CLI 支持自定义 CA。`version`、`doctor` 和 `service` 用于版本检查、诊断和后台服务管理。
- 命令行内核与桌面客户端均由 GitHub Actions 跨平台打包并发布 `SHA256SUMS.txt` 校验和，同时保留本地桌面构建脚本。

## 获取与构建

### 预编译发布包

在 [GitHub Releases](https://github.com/Theproudcold/banyan/releases/latest) 的下载表中选择系统和架构。日常使用选「桌面客户端」，在终端运行或部署无界面副机选「命令行 CLI」。每版附带 `SHA256SUMS.txt` 校验清单。

| 系统 | 桌面客户端 | 命令行 CLI |
| --- | --- | --- |
| Windows x64 | [安装版（推荐）](https://github.com/Theproudcold/banyan/releases/latest/download/Banyan-Setup.exe) · [免安装版](https://github.com/Theproudcold/banyan/releases/latest/download/Banyan-Portable.exe) | [下载 CLI](https://github.com/Theproudcold/banyan/releases/latest/download/banyan-windows-amd64.exe) |
| macOS Apple 芯片 | [下载桌面版](https://github.com/Theproudcold/banyan/releases/latest/download/banyan-desktop-darwin-arm64) | [下载 CLI](https://github.com/Theproudcold/banyan/releases/latest/download/banyan-darwin-arm64) |
| macOS Intel | [下载桌面版](https://github.com/Theproudcold/banyan/releases/latest/download/banyan-desktop-darwin-amd64) | [下载 CLI](https://github.com/Theproudcold/banyan/releases/latest/download/banyan-darwin-amd64) |
| Linux x64 | [下载桌面版](https://github.com/Theproudcold/banyan/releases/latest/download/banyan-desktop-linux-amd64) | [下载 CLI](https://github.com/Theproudcold/banyan/releases/latest/download/banyan-linux-amd64) |
| Linux ARM64 | [下载桌面版](https://github.com/Theproudcold/banyan/releases/latest/download/banyan-desktop-linux-arm64) | [下载 CLI](https://github.com/Theproudcold/banyan/releases/latest/download/banyan-linux-arm64) |

### 桌面客户端自动更新

正式版启动后及每 12 小时检查一次 GitHub Releases。发现新版本后自动下载与本机平台匹配的桌面程序，并核对发布资产的 SHA-256 摘要和校验清单。在「设置 → 软件更新」可手动检查，或关闭自动检查和下载。开发版和预发布版不自动替换程序。

下载并校验通过后，Banyan 会弹窗展示新版本的更新说明。保存正在编辑的内容后，点击「安装并重启」。选择「稍后」或关闭弹窗，本次运行中同一版本不会再次主动提醒，仍可从「设置 → 软件更新 → 重启更新」查看说明并安装。

若本机托管的主机或执行端仍有任务在运行或等待同步，请完成后重试。更新会保留原程序路径、配置和配对信息。已启动的 MCP 进程需在客户端重连后才使用新版。程序目录不可写时请手动升级。

v1.3.0 及更早的版本需手动升级一次，安装带自动更新功能的版本后即可使用。

### Windows 安装与升级

下载 `Banyan-Setup.exe`，按向导选择安装目录和桌面快捷方式。默认安装到当前用户的 `%LOCALAPPDATA%\Programs\Banyan`，无需管理员权限。安装完成后可从开始菜单启动。临时使用可直接运行 `Banyan-Portable.exe`。引用旧文件名 `banyan-desktop-windows-amd64.exe` 的下载脚本请改用 `Banyan-Portable.exe`。

- 手动升级前先从托盘退出 Banyan，并关闭使用该程序的 MCP 客户端，再运行新版安装包。安装程序复用上次的安装目录。两种版本共用 `%APPDATA%\Banyan` 下的默认配置和设备配对信息。
- **从免安装版迁移**：安装程序会更新使用标准免安装文件名的 Banyan 登录启动项，并保留原来的 `--config` 参数。手动改名过的程序需在设置中重新开关登录启动。若 MCP 客户端仍指向旧文件，请在「插件与接入」更新配置后再移除旧文件。
- **卸载**：在 Windows「设置 → 应用 → 已安装的应用」中卸载。默认保留配置，选择删除会移除默认目录中的 `banyan.json` 和 `desktop.json`，也会影响免安装版。工作区、任务数据和自定义路径的配置始终保留。静默卸载保留配置。

### 源码构建命令行内核

在仓库根目录执行。构建需 Go 1.26 或更新版本，仓库同步功能还需 Git。

```powershell
go build -o bin/banyan.exe ./cmd/banyan
```

在 Linux 或 macOS 上构建当前平台时使用 `go build ./cmd/banyan`。跨平台构建可在 Bash 中为单条命令设置环境变量。

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/banyan-linux-amd64 ./cmd/banyan
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o bin/banyan-darwin-arm64 ./cmd/banyan
```

PowerShell 用 `$env:` 设置同名变量。下面以单独的 PowerShell 进程交叉编译 macOS 为例，变量随进程退出。

```powershell
$env:CGO_ENABLED = '0'
$env:GOOS = 'darwin'
$env:GOARCH = 'arm64'
go build -o bin/banyan-darwin-arm64 ./cmd/banyan
```

### 桌面客户端（独立子模块）

| 首次启动角色 | 本机用途 |
| --- | --- |
| 作为主机 | 托管 Hub，可启用本机 Worker。 |
| 作为副机 | 加入已有 Hub，在本机执行任务。 |
| 仅连接控制 | 查看节点和任务，远程提交任务。 |

- 主机通过 UDP 7789 响应局域网发现。在「设备 → 添加设备」生成 6 位一次性配对码，默认选择副机执行权限，也可选择完整管理权限。加入时可使用发现结果或手动输入 Hub 地址。
- 在「设备 → 添加设备 → 安全邀请」选择权限，分享一次性链接或二维码。加入端选择「使用邀请链接或二维码」。安全邀请绑定设备公钥，管理端可逐台吊销。
- 桌面托管的 Hub 在 `banyan.json` 配置 `tls_cert` 和 `tls_key` 后原生提供 HTTPS/WSS。连接使用私有 CA 的 Hub 时，可在引导或设置中选择 CA PEM 文件。证书需匹配连接地址。
- 桌面通过 `GET /api/events` 接收集群变化，并通过 `GET /api/jobs/{id}/stream` 查看选中运行中任务的实时日志。SSE 在线时降低轮询频率，断线后退避重连，期间由轮询继续刷新状态。
- 在「设备」或「任务」中选择「新建任务」，可以派发单条命令、流水线、远程 Agent 或多 Agent 工作流。工作流支持顺序接力（Relay）和并行对比（Fanout）。从「任务」打开「路由与触发」，从侧栏「告警」检查异常任务。待确认告警会联动托盘黄标。
- 「插件与接入」可检查运行环境、备份并写入 Antigravity、Codex、Claude Code、Gemini CLI 或 Cursor 配置及测试连接。「设置」支持浅色、深色与跟随系统主题、登录启动、关闭到托盘和导出脱敏诊断。托盘驻留期间，托管的 Hub 和 Worker 继续运行。
- 桌面可执行文件支持 `--mcp` 模式，可用 `--config` 指定内核配置路径。stdio 模式跳过窗口、托盘和单实例锁，可与桌面窗口并行。

桌面端使用 Go 1.27.4 工具链。从仓库根目录运行 [PowerShell 构建脚本](scripts/build-desktop.ps1) 或 [Bash 构建脚本](scripts/build-desktop.sh)。

```powershell
.\scripts\build-desktop.ps1 -Target windows
```

```bash
bash scripts/build-desktop.sh darwin
bash scripts/build-desktop.sh linux
```

两个脚本都接受 `all`、`windows`、`darwin`、`linux` 或具体架构。输出到 `bin/`，支持 Windows amd64、Linux amd64/arm64 和 macOS amd64/arm64。详见 [桌面客户端构建与验收](docs/client-design.md#8-构建与验收)。

在 Windows 上安装 Inno Setup 6.3 或更新的 6.x 版本后，可用 PowerShell 7 一次生成 `bin\Banyan-Setup.exe` 和 `bin\Banyan-Portable.exe`。可通过 `-Compiler` 指定 `ISCC.exe` 路径。发布工作流使用 `-DesktopBinary` 复用已编译的 Windows 桌面程序。

```powershell
./scripts/package-windows.ps1 -Version dev

# 可选：用独立的应用标识、快捷方式和配置目录测试安装、覆盖升级及卸载
./scripts/package-windows.ps1 -Version dev -DesktopBinary ./bin/banyan-desktop.exe -SmokeTest
./scripts/test-windows-installer.ps1 -Version dev
```

## 快速上手

以下示例在放置可执行文件的目录运行。将 `192.168.1.50` 换成主电脑的局域网地址。

### 1. 启动主电脑 Hub

```powershell
.\banyan.exe init --preset workstation --hub-url http://192.168.1.50:7788
.\banyan.exe hub
```

打开 `http://192.168.1.50:7788/`，使用 `banyan.json` 中由 `init` 随机生成的 Admin Token 解锁面板。主电脑也可在另一个终端运行 `.\banyan.exe worker`，作为普通任务的备用节点。

### 2. 接入副电脑（Windows 图形节点）

只选择需要的插件。新建配置默认生成随机 `node_id`，计算机名用作显示名称。使用已签发的 Worker Token 时，请用 `--node-id` 指定令牌绑定的 ID。旧配置省略 `node_id` 时仍沿用原来的计算机名规则。

```powershell
.\banyan.exe init --preset win-runner --plugins playwright,windows-gui,mobile-adb,ego-lite --node-id win-runner-02 --node-name '副电脑' --hub-url http://192.168.1.50:7788 --token '替换为节点Token'
.\banyan.exe worker
```

### 3. 接入 Linux、macOS 或 GPU 服务器

将对应平台的可执行文件放在当前目录并命名为 `banyan`。将示例中的 `123456` 替换为主机生成的副机配对码。不需要 Docker MCP Gateway 时可省略 `--plugins docker`。

```bash
./banyan init --preset linux-server --plugins docker --hub-url http://192.168.1.50:7788 --pair-code 123456
./banyan worker
```

- 探测到 GPU 后会发布 `gpu` 能力，也可在 `capabilities` 中显式配置。任务可用 `require_caps` 定向调度。
- 用 `workspace_root` 把持久仓库和构建缓存放到数据盘。请在 Worker 安装并配置需要的 Agent CLI，可在桌面端「设置 → 高级执行设置 → 多 Agent 配置」指定路径和默认参数。
- 跨网段可用 Tailscale 或自建 Headscale 控制面组网，再使用 Hub 的组网地址。
- 桌面端点击左侧「网络设置」（Windows 可按 `Ctrl+5`），可配置 Bridge、多区域优先级和 NAT 自动打洞，查看连接方式及延迟。「运行诊断」可检查出口网卡、NAT 回环、双向 UDP 探测和 QUIC 握手。可选的公共 STUN 检测用于比较不同目标的映射。使用自托管 Bridge 时，升级 Bridge、Hub 和设备，在服务器放行同一端口的 TCP 和 UDP。详见[网络诊断](docs/bridge.md#网络诊断)。

### 接入 SSH 云主机

在桌面端打开「设备 → 添加设备 → SSH 云主机」，或使用 `banyan ssh` CLI。Hub 通过 SSH 探测远端环境并部署 Banyan Worker。先测试连接，首次遇到未知主机密钥时，请从可信渠道核对 SHA-256 指纹，再确认信任。

- **SSH 穿透（`stdio`，默认）**：Hub 通过 SSH 会话的标准输入输出与 Worker 通信，远端无需访问 Hub 的 HTTP 端口。
- **直连 Hub（`direct`）**：Hub 通过 SSH 部署 Worker 并签发节点 Token。远端 Worker 主动连接可从远端访问的 `direct_hub_url`，可指定 Hub 本机的 `direct_tls_ca` PEM 路径。支持 systemd 用户服务时使用该服务，否则使用后台进程。
- **认证与跳板**：支持 SSH Agent、私钥文件（可带口令）和账号密码。SSH Agent、私钥和 `~/.ssh/config` 均由运行 Hub 的账号访问。可导入 Host 别名并使用 `ProxyJump`。保存的密码和口令由 Hub 的 SecretStore 管理，配置中只保存引用。桌面端可查看当前凭据后端。
- **下载镜像**：Hub 下载并校验远端平台对应的 `banyan`，镜像需在二进制同目录提供 `SHA256SUMS.txt`。配置优先级为单机 `binary_mirror_url`、桌面端或 `banyan ssh settings` 保存的全局覆盖、Hub `banyan.json` 中的 `ssh_binary_mirror_url`、内置 GitHub Releases。镜像接受基础 URL 或含 `{version}`、`{os}`、`{arch}` 的 URL 模板。恢复默认会清除全局覆盖。
- **声明式配置**：在 Hub 的 `banyan.json` 中设置 `ssh_hosts`，例如 `{"ssh_hosts":[{"id":"cloud-build","ssh_config_alias":"cloud-build","auth_type":"agent","mode":"stdio","auto_connect":true}]}`。此类主机从配置文件维护，可在界面中连接、断开和查看状态。密码与私钥口令可通过 `password_env`、`passphrase_env` 或 `secret_ref` 引用。

CLI 使用 Hub Admin Token，可通过 `--hub-url`、`--token` 或相应的 `BANYAN_HUB_URL`、`BANYAN_TOKEN` 环境变量连接 Hub。

```bash
banyan ssh ssh-config
banyan ssh test --alias cloud-build --auth agent
banyan ssh add --id cloud-build --alias cloud-build --auth agent --trust-host-key --host-key-fingerprint 'SHA256:替换为已核对的指纹'
banyan ssh list
banyan ssh settings --default-mirror 'https://mirror.example.com/banyan'
banyan ssh settings --clear-mirror
```

核对测试输出的指纹后再传入 `--trust-host-key`。已有主机可用 `banyan ssh update`、`connect`、`disconnect`、`redeploy` 或 `remove` 加节点 ID 管理。需要同时清理远端托管文件时，在 `remove` 后加 `--cleanup-remote`。

### 内置插件前置依赖

| 插件 | 适用 preset | 依赖与说明 |
| --- | --- | --- |
| `playwright` | `win-runner` | Node.js 的 `npx`、Microsoft Edge。预设使用 Edge 执行浏览器自动化。 |
| `chrome-devtools` | `win-runner`、`linux-server` | Node.js 的 `npx`、Chrome。`linux-server` 默认启用 `--headless`。 |
| `windows-gui` | `win-runner` | `uvx`、已登录且解锁的 Windows 桌面。 |
| `mobile-adb` | `win-runner` | Node.js 的 `npx`、ADB 和已授权的 Android 设备。 |
| `ego-lite` | `win-runner` | 已安装 Ego Lite。Worker 从 `PATH` 查找 `ego-browser`，也可通过 `BANYAN_EGO_BROWSER_BIN` 指定路径。 |
| `docker` | `linux-server` | 支持 MCP Gateway 的 Docker CLI 及可用的 Docker 环境。 |

通过 `discover_plugins` 查看 `ego-lite` 的工具清单。`ego_run_script` 运行 Ego Lite 浏览器脚本，`ego_version` 检查路径和版本，`ego_skill` 读取已安装的使用指南，`ego_import_list` 列出可导入的浏览器配置。首次发现外部插件可能需要下载依赖，默认超时 120 秒。

<a name="接入-antigravity-和-codex"></a>

## 接入 AI 客户端

CLI 的 `worker`、`status`、`mcp`、`doctor` 连接配置优先级为 **命令行参数 > 环境变量（`BANYAN_HUB_URL` / `BANYAN_TOKEN` / `BANYAN_TLS_CA`）> `banyan.json`（可用 `--config` 指定）**。

### MCP 客户端配置

桌面端「插件与接入」可一键备份并写入配置，也可复制对应的配置片段或手动合并到客户端配置。

| 客户端 | 用户配置路径 |
| --- | --- |
| Antigravity | `~/.gemini/antigravity/mcp_config.json` |
| Codex | `~/.codex/config.toml` |
| Claude Code | `~/.claude.json` |
| Gemini CLI | `~/.gemini/settings.json` |
| Cursor | `~/.cursor/mcp.json` |

手动配置 Antigravity、Claude Code、Gemini CLI 或 Cursor 时，将 `banyan` 条目合并到现有的 `mcpServers`。

```json
{
  "mcpServers": {
    "banyan": {
      "command": "C:\\Banyan\\banyan.exe",
      "args": ["mcp"],
      "env": {
        "BANYAN_HUB_URL": "http://192.168.1.50:7788",
        "BANYAN_TOKEN": "替换为主机AdminToken"
      }
    }
  }
}
```

在 Codex 的 `config.toml` 中添加以下内容。

```toml
[mcp_servers.banyan]
command = 'C:\Banyan\banyan.exe'
args = ["mcp"]
tool_timeout_sec = 900

[mcp_servers.banyan.env]
BANYAN_HUB_URL = "http://192.168.1.50:7788"
BANYAN_TOKEN = "替换为主机AdminToken"
# BANYAN_TLS_CA = 'C:\Banyan\tls\ca.pem'
```

连接使用私有 CA 的 HTTPS Hub 时，改用 `https://`，并在相应的 `env` 表设置 `BANYAN_TLS_CA`。令牌配置仅保存在本机。

### MCP 工具

| 工具 | 用途 |
| --- | --- |
| `cluster_status` | 查看节点、Agent 和设备能力，以及工作目录、传输白名单、可用 Shell 与工具链。用 `refresh: true` 刷新在线节点，可加 `node_id` 指定一台。 |
| `discover_plugins` | 使用 `plugin` 查询该插件的工具与参数，支持 `target_node` 和 `refresh`。 |
| `call_plugin_tool` | 在符合条件的节点上调用插件工具，可传 `arguments`，用 `timeout_sec` 设置调用超时。 |
| `run_command` | 运行命令。用 `shell` 执行脚本，用 `stdin` 传入标准输入，用 `gui_exclusive` 独占图形会话。 |
| `run_pipeline` | 按顺序执行 `steps`，遇到失败即停止，可先同步仓库。每步支持 `shell` 和 `stdin`，整条流水线支持 `gui_exclusive`。 |
| `run_remote_agent` | 用 `agent` 指定执行工具，在隔离分支执行 `prompt` 并返回 Diff。 |
| `run_agent_workflow` | 按顺序交接多个 Agent，或并行运行并对比各分支的 Diff。 |
| `run_remote_codex` | 在 `repo_path` 对应的隔离分支执行 `prompt`，返回变更 Diff。 |
| `job_inspect` | 列出、查看或取消任务、会话和工作流，读取日志和产物，等待任务结束或后台服务就绪。 |
| `watchdog_inspect` | 查看任务健康状况和告警，可立即扫描、确认告警、取消任务或重试。 |
| `router_control` | 查看路由状态、追溯线程与触发历史、手动发出事件，或暂停、恢复和关闭线程。 |
| `transfer_files` | 向 Worker 的 `target_dir` 投递 Hub 文件、内联文件或补丁，可预检。 |
| `fetch_files` | 浏览 Worker 目录（`list`）、读取文件（`read`，图片可原样返回）或拉取到 Hub 主机（`pull`）。 |
| `host_manage` | 管理 SSH 主机、核对指纹、连接、部署和设置下载镜像。 |
| `node_manage` | 创建 Worker 配对码、查看授权、暂停、排空、急停、恢复和移除节点。 |
| `plugin_manage` | 管理指定 Worker 上的插件注册和启用状态。 |
| `config_manage` | 查看或部分更新 Hub 的任务保留和 Watchdog 设置，也可指定 Worker。 |
| `policy_manage` | 查看、修改或重置分流策略，更新当前 MCP 会话的默认调度策略。 |
| `system_manage` | 查看运行版本和支持的操作，管理桌面更新、本机服务或 CLI Hub 服务。 |

插件会话按需启动并在多次调用间复用，空闲达到 `idle_timeout_sec` 后回收。

### 通过 MCP 管理集群

更新 MCP 可执行文件和 Hub 后重新连接客户端。增删和更新插件注册还需要新版 Worker。六个管理工具均使用现有 Hub 连接及身份认证。先用 `system_manage` 的 `status` 查询 Hub 类型、版本和可用操作。

在 MCP 进程的环境中设置 `BANYAN_MCP_ACCESS`。`read` 仅开放集群快照和管理查询，`execute` 同时保留原有执行工具，`admin`（默认）还开放管理写操作。Hub 会独立检查令牌权限。该选项限制 MCP 工具入口，允许任意命令的执行环境仍需另行隔离。获得用户授权后才传 `confirm: true`，它用于防止误调用，不提供独立的人机审批。

**添加 SSH 主机**。先用 `ssh_config` 查看 Hub 账号的别名，再用 `test` 探测。`test` 可以接收一组新 `settings` 或一个已保存的 `host_id`。查看返回的 `ok`、`host_key_status` 和 `host_key_fingerprint`。首次信任或更换密钥前，从独立可信渠道核对指纹。只有指纹与再次探测得到的公钥匹配才能写入信任。

```json
{"action":"test","settings":{"ssh_config_alias":"cloud-build","auth_type":"agent"},"confirm":true}
```

```json
{"action":"add","host_id":"cloud-build","settings":{"ssh_config_alias":"cloud-build","auth_type":"agent","mode":"stdio","auto_connect":true},"fingerprint":"SHA256:替换为已核对的指纹","connect_now":true,"confirm":true}
```

已信任的主机可省略 `fingerprint`。用 `get` 查看部署状态，`list` 查询全部主机。`update` 按字段合并，`connect`、`disconnect`、`redeploy`、`remove` 使用 `host_id`。仅在需要清理远端托管文件时设置 `cleanup_remote: true`。可使用 `key_path`、`password_env`、`passphrase_env` 引用 Hub 上的凭据，不要向模型发送密码、私钥或口令。`clear_secret` 用于清除已保存凭据。`settings` 查看镜像，`set_mirror` 接收 `default_binary_mirror_url`，空字符串恢复默认。

**节点管理**。`list` 查看节点，`tokens` 查看授权元数据。`pair` 创建一次性 Worker 配对码，`ttl_sec` 可为 30 至 600 秒。配对码仅交给目标设备。`refresh` 和 `remove` 必须指定 `node_id`。移除会撤销已签发的凭据并清理节点记录。SSH 主机从 `host_manage` 移除，静态授权从配置文件维护。`pause` 与 `resume` 控制暂停，`drain` 与 `undrain` 控制排空，`stop` 暂停并尝试取消运行中的任务。以上五个操作必须指定 `node_id` 或显式传入 `global: true`。

**插件管理**。用 `list` 和 `node_id` 查看 `installed`、`enabled` 和持久化能力。`install` 使用 `plugin` 指定预设，或在 `settings` 中提供自定义 `command`、`args`、`capabilities`、`gui_exclusive`、`timeout_sec`、`description`。`update` 只修改指定字段，更新包版本可修改启动参数。`enable` 和 `disable` 控制启停。`uninstall` 删除注册并回收会话，保留系统依赖。插件所需的工具链须在 Worker 上可用。

**配置和策略**。`config_manage` 和 `policy_manage` 均支持 `get` 和 `update`。配置写入后检查 `restart_required`，任务保留与 Watchdog 参数在 Hub 重启后生效。指定 `node_id` 可修改节点工作目录、并发限制、工作站保护阈值和 Agent 设置。`policy_manage` 还支持 `reset`。`policy` 表示 Hub 保存的策略，`active` 表示当前 MCP 进程使用的策略。其他已连接进程需要重新加载各自的配置。

```json
{"action":"update","settings":{"job_retention_days":30,"max_stored_jobs":1000,"watchdog":{"action":"alert"}},"confirm":true}
```

```json
{"action":"update","node_id":"build-01","settings":{"max_concurrent_jobs":4},"confirm":true}
```

```json
{"action":"update","settings":{"default_strategy":"least_loaded","categories":{"docker":"offload","light_shell":"local"}},"confirm":true}
```

**系统管理**。桌面 Hub 支持 `start_worker`、`stop_worker`、`restart`（重启本机服务）、`check_update` 和 `upgrade`。检查更新会下载并校验正式版，升级必须传入状态中已校验的 `version`。开发版沿用桌面端的更新限制。`accepted: true` 表示异步操作已受理，完成后再次查询 `status`。CLI Hub 支持 `service_render`、`service_install` 和 `service_uninstall`，只管理当前 Hub 的默认服务，沿用当前程序和配置路径。

### 长任务、会话与日志/图片产物

- 如果 MCP 初始化时未获取 Hub 状态，先用 `cluster_status` 复查。连接本机失败时，确认 Hub 已启动，且 MCP 使用的地址和端口与 Hub 一致。
- Hub 已返回编号后，MCP 同步等待任务或工作流时若遇到断线或响应截断，会在 500 毫秒后重试一次状态查询。仍失败时，按错误提示用 `job_inspect` 传入原 `job_id` 或 `workflow_id` 查询，避免重复提交。若提交时就断线、尚未取得编号，先查 `list: "jobs"` 或 `list: "workflows"` 确认是否已受理。
- `run_command`、`run_pipeline`、`run_remote_agent` 和 `run_remote_codex` 支持 `timeout_sec`（1–86400 秒）。长任务可设置 `async: true`，取得 `job_id` 后用 `job_inspect` 和 `wait_sec`（1–120 秒）等待任务结束。任务仍在运行且已有日志时，返回 `live_tail`。
- 相关调用可通过 `session_id`、`session_title` 归组，省略时由 Hub 自动归组。`job_inspect` 支持 `list: "jobs"`、`list: "sessions"` 和 `list: "workflows"`。按 `job_id`、`session_id` 或 `workflow_id` 查看详情，附加 `cancel: true` 可取消。
- 运行中即可用 `tail: true` 和 `limit` 读取日志尾部。分页用 `offset` 和 `limit`，按 `next_offset` 续读。`grep` 可用于尾部或分页搜索。
- 后台服务可通过 `async: true` 交给 Worker 运行，再用 `job_inspect` 传入 `job_id` 和 `wait_for_log` 或 `wait_for_port`（二选一）。前者按行匹配日志，支持正则，无效正则按原文搜索。后者探测 Worker 本机的 TCP 端口。默认等待 30 秒，就绪时返回 `ready: true` 及匹配行或端口，任务先结束或等到超时时返回 `ready: false`。
- 指定产物时传 `artifact_id`，并提供 `job_id` 或 `node_id`。加 `raw: true` 取回完整 Diff 或图片，单个原始产物最大 16 MiB。

### 远程 Agent 参数与沙箱

- 先用 `cluster_status` 查看在线 Worker 上可用的 Agent。内置适配器包括 `codex`、`claude`、`gemini`、`opencode`、`aider`、`qwen`、`kimi`。Hub 按 `agent:<名称>` 能力分派。
- `run_remote_agent` 需要 `agent`、`repo_path` 和 `prompt`。可传 `model` 指定模型，或用 `include_overlay: true` 带上未提交改动。认证由 Worker 上的 Agent CLI 提供。

- `repo_path` 是 Hub 本机可访问的 Git 仓库路径。Worker 在独立分支执行，同仓并发时可使用额外的 worktree。沙箱默认为 `workspace-write`，也可选 `read-only` 或 `danger-full-access`，由所选适配器映射为 CLI 参数。
- 原有 `run_remote_codex`、`codex_bin` 和 `codex_args` 仍可使用。

### Agent 工作流与 Watchdog

- `run_agent_workflow` 接收 `mode`、`repo_path` 和 `stages`。每步指定 `agent`，可覆盖工作流的 `prompt`，并指定模型和节点筛选条件。`relay` 按顺序传递 Git 改动，默认附上前一步摘要并在失败时停止。`fanout` 从同一快照并行执行，返回各分支结果以及多个分支都修改过的 `file_overlaps`。`max_parallel` 默认为阶段数，上限为 16。
- 设置 `async: true` 可立即取得 `workflow_id`，再通过 `job_inspect` 的 `wait_sec` 等待结果。工作流的所有任务共享一个会话，可通过 `session_id` 指定。
- Hub 在启动及定期 GC 时按 `job_retention_days` 和 `max_stored_jobs` 清理终态工作流记录。
- Hub 的 `watchdog` 默认启用 `alert` 模式，`scan_interval_sec` 默认为 15 秒。`stall_timeout_sec`、`dispatch_timeout_sec` 和 `offline_grace_sec` 分别默认为 300、45 和 60 秒。`repeat_error_threshold` 默认是同一错误重复 5 次。用 `enabled: false` 停止定期扫描。可将 `action` 设置为 `cancel` 或 `retry`，重试受 `max_retries` 限制，每条任务链默认重试一次。
- `watchdog_inspect` 默认读取状态和告警。传入 `scan: true` 立即扫描，或传入 `ack_alert_id` 确认告警。可同时传入 `action: "cancel"` 或 `action: "retry"` 干预对应任务。重试适用于 Hub 内存中仍保留提交参数的命令和远程 Agent 任务。
- Watchdog 将告警及其确认状态写入 `data_dir/watchdog/alerts.json`，Hub 重启后会恢复这些记录。

### 常驻路由器

Hub 的 `router` 默认启用，可用 `enabled: false` 暂停。用 `repos` 将 `owner/repo` 映射到 Hub 上的 Git 仓库路径，用 `rules` 匹配来源、事件、仓库或提及，并配置 Agent 或 `relay`、`fanout` 工作流。`schedules` 中的正值 `interval_sec` 会定时发出 `schedule.tick`。

快路径会去重并按规则过滤发件人、正则和线程冷却时间。活跃线程的后续事件直接交给原会话，在原节点可用时延续上一次任务的分支。新线程匹配规则后，可用 `semantic_filter: true` 启用慢路径语义判断。通过 `llm_base_url`、`llm_model` 和 `llm_api_key_env` 连接 OpenAI 兼容服务。

| 触发入口 | 请求与认证 |
| --- | --- |
| `POST /api/triggers` | 使用 Hub Admin Bearer Token，提交包含 `source` 和 `event_type` 的 JSON，可用 `thread_ref` 关联上下文。 |
| `POST /api/triggers/github` | 配置 `github_webhook_secret`，由 GitHub 通过 `X-Hub-Signature-256` 签名。Issue、PR、评论和关联的检查共用线程。 |
| `POST /api/triggers/im` | 支持 Banyan、Slack Events、飞书/Lark v2 和钉钉 JSON。配置 `im_webhook_secret`，由转发端对原始请求体签名，并发送 `X-Banyan-Signature-256`。 |

两个 Webhook 也接受 Admin Bearer Token。HMAC 签名格式为 `sha256=<hex>`。未配置密钥时，必须使用 Admin Bearer Token。请求体上限为 1 MiB，成功派发返回 HTTP 202，过滤、去重和暂停返回 HTTP 200。

`router_control` 的 `status` 查看状态，`threads` 和 `triggers` 支持筛选，`thread` 按 `thread_ref` 追溯触发、会话、任务和产物。`emit` 接收 `event`，`set_thread_state` 可将指定线程设为 `active`、`paused` 或 `closed`。

### 文件与补丁投递（`transfer_files`）

必填 `target_dir`。相对路径以 Worker 的 `workspace_root` 为基准。默认只允许写入该工作目录，配置非空的 `allowed_transfer_roots` 后以该列表为准。可用 `target_node` 指定接收节点。

| 来源 | 参数与行为 |
| --- | --- |
| Hub 文件 | `source_dir` 配合 `paths` 或 `git_dirty: true`。路径相对于 `source_dir`，Git 工作区模式涵盖新增、修改、删除与重命名。 |
| 内联文件 | `files` 项使用 `path`、`data`，二进制内容设置 `encoding: "base64"`。删除项使用 `path` 和 `delete: true`。 |
| 补丁 | `patch` 接收 unified diff，可用 `patch_encoding: "base64"`。补丁单独提交，可应用到 Git 仓库或普通目录。 |

Hub 计算文件和补丁的 SHA-256，Worker 写入前复核。调用方可用 `sha256` 或 `patch_sha256` 提供预期值。单文件上限 5 MiB，文件内容合计上限 32 MiB，补丁上限 16 MiB，HTTP 请求体上限 32 MiB。

`dry_run: true` 在已存在的目标目录预检将写入、删除或打补丁的路径。正式的文件投递可在允许的根目录下创建子目录。

### 任务调度与运行诊断

同一物理机上有多个 Worker 时，建议给这些注册配置相同的 `labels.device_id`，每台机器用不同的值。未配置时，Hub 只在局域网私有地址、主机名、系统和架构均一致时合计负载。并发上限取在线注册中最小的正数，全部为零时沿用不限额设置。显式派发和自动调度都检查共享额度。同机已有 GUI 任务时，其他注册不能同时占用该桌面。各注册独立校验权限、暂停状态、插件和工具。

MCP 的 `run_command`、`run_pipeline` 可声明 `require_tools`。HTTP 请求将该字段放入 `selector`。先用 `cluster_status(refresh: true)` 深度刷新 PATH 和版本。支持工具名、最低版本和精确版本，例如 `go>=1.26`、`node=22.14.0`、`pnpm`、`jdk>=17`（检查 javac）。版本未知时不满足版本约束。显式目标缺少工具时会列出符合条件的其他注册，调用方自行决定是否改派。

```json
{
  "command": "go",
  "args": ["test", "./..."],
  "require_tools": ["go>=1.26"],
  "workload": "build",
  "stall_timeout_sec": 900,
  "timeout_sec": 1800
}
```

- 普通命令按全局静默阈值检查。构建任务和未指定类别的流水线默认使用三倍阈值，在 Windows 和 Linux 上还会参考当前步骤主进程的 CPU 时间变化。子进程单独工作时可显式增加静默阈值。
- 常驻服务使用 `workload: "service"` 和 `health_port`。Worker 每 10 秒检查本机回环 TCP 端口，进程存活且端口可连接时抑制静默告警。TCP 连通只代表监听可用。任务级 `stall_timeout_sec` 可覆盖默认阈值，不延长 `timeout_sec`。
- 告警在恢复或任务成功后的扫描中标记 `resolved_at`，与人工确认分开。桌面端「告警 → 任务健康」和 `watchdog_inspect` 的 `health` 按保留的终态任务汇总。工具维度使用插件工具、Agent、Shell 或可执行文件名，项目维度按工作目录末级名称分组。失败率、超时率和耗时分位数排除取消任务。
- 失败或取消时，原始退出码为零的结果会返回 `exit_code: -1` 和 `raw_exit_code: 0`。优先检查 `status`、`failure_reason` 和可选的 `recovery_hint`。
- MCP 在初始化时检测 Hub 版本差异并写入标准错误。支持自动重连的客户端可设置环境变量 `BANYAN_MCP_IDLE_TIMEOUT=30m`。默认不回收，启用后仅在空闲且无待处理调用时退出当前 MCP 进程。

### 日志与历史记录

桌面运行日志位于配置目录的 `logs/runtime.log`，每份约 2 MiB，保留三份轮转备份。Hub 会对任务命令、参数、摘要、错误提示及日志展示中的常见密码、令牌、连接串和认证头进行模式脱敏，隐藏请求环境变量、标准输入和载荷。需要恢复的非终态原始请求使用加密副本，终态写入时移除。妥善保管数据目录下的 `jobs/private` 及既有 `BANYAN_SECRET_KEY` 设置。

管理员可向 `POST /api/history/redact` 发送 `{}` 预览涉及的终态记录数，审核后发送 `{"apply":true}` 原地更新。历史清理还会补齐旧记录的失败分类。保留期限沿用 `job_retention_days` 与 `max_stored_jobs`。清理不改动 Worker 原始产物、补丁和历史导出文件。模式匹配无法识别所有不带标签或跨日志分块的秘密，请避免把凭据直接写入命令或输出。

## CLI 命令与运维管理

| 子命令 | 用途 |
| --- | --- |
| `init` | 从 `--preset` 生成配置。`--out` 默认是 `banyan.json`，已有文件会保留。 |
| `hub` | 启动调度、HTTP API 和 Web 面板。 |
| `worker` | 连接 Hub，注册能力并执行任务。 |
| `status` | 使用 Admin Token 读取集群状态。 |
| `identity` | 读取或创建设备身份，输出公钥指纹。 |
| `bridge` | 启动自托管 TLS 中继，使用 `--allow-hub` 指定允许的 Hub。 |
| `invite` / `join` | 生成安全邀请，或从标准输入、二维码图片加入。 |
| `maintenance` | 通过 `--action drain\|resume\|stop` 管理维护和紧急停止。 |
| `mcp` | 启动连接 Hub 的 MCP stdio 服务。 |
| `version` | 显示版本及构建信息。 |
| `doctor` | 检查配置、运行环境与 Hub 连通性。 |
| `service` | 生成、安装或卸载后台服务定义。 |
| `ssh` | 测试、添加和管理 SSH 云主机及默认下载镜像。 |
| `token` | 用 `list`、`issue`、`revoke` 列出、签发或轮换、吊销节点令牌。 |
| `watchdog` | 用 `status`、`scan`、`ack` 查看健康状态、立即扫描或确认告警。 |
| `router` | 用 `status`、`threads`、`thread`、`thread-state`、`triggers`、`emit` 查看路由、管理线程和处理触发。 |
| `plugin ego-lite` | 启动内置 Ego Lite MCP stdio 插件，由 Worker 按需调用。 |

运行 `.\bin\banyan.exe --help` 查看入口，运行 `.\bin\banyan.exe worker --help` 等命令查看参数。插件入口由 `.\bin\banyan.exe plugin --help` 列出。

### 版本查看与环境自检

在仓库根目录执行。

```powershell
.\bin\banyan.exe version
.\bin\banyan.exe version --json
.\bin\banyan.exe doctor
.\bin\banyan.exe doctor --json
```

`doctor` 检查运行时、配置、交互桌面、Git、Codex、可选 Agent CLI、已启用插件的命令和 Hub 连通性，输出会脱敏 Token。它接受 `--config`、`--hub-url`、`--token` 和 `--tls-ca`，Hub 连通性检查使用 Admin Token。

- `tls` 检查 Hub 证书与私钥是否成对且可加载、证书有效期，以及自定义 CA PEM 能否加载。证书距过期 30 天以内时发出警告。
- `watchdog` 校验扫描间隔、超时、离线宽限、重复错误阈值、重试次数和处理动作。
- `router` 校验规则名称、正则、提示模板、工作流模式和时间参数，并提示仓库目录或语义过滤配置缺失。

### 节点令牌、Watchdog 与 Router

这些命令使用 Hub Admin Token。支持 `--config`、`--hub-url`、`--token`、`--tls-ca` 和 `--json`，连接参数可由对应环境变量或配置文件提供。

```bash
banyan token list
banyan token issue --node-id build-runner
banyan token revoke --node-id build-runner
banyan watchdog status
banyan watchdog scan
banyan watchdog ack --id '<告警 ID>'
banyan router status
banyan router threads --status active
banyan router thread --ref '<线程标识>'
banyan router thread-state --ref '<线程标识>' --status paused
banyan router triggers --limit 20
banyan router emit --source custom --event manual.check --body '检查构建状态'
```

`token issue` 仅在该次输出显示新令牌明文。同一节点再次签发会轮换令牌，`token revoke` 会使动态令牌失效。`watchdog ack` 可额外传 `--action cancel` 或 `--action retry` 干预任务。`router thread-state` 接受 `active`、`paused`、`closed`，`router emit` 匹配规则时会派发真实任务。

### 后台服务与开机自启

`service render` 可用 `--os` 选择 Windows 登录计划任务（`windows`）、Linux systemd 用户服务（`linux`）或 macOS LaunchAgent（`darwin`）。

```powershell
.\bin\banyan.exe service render --role worker --os windows
.\bin\banyan.exe service render --role hub --os linux
.\bin\banyan.exe service render --role worker --os darwin
.\bin\banyan.exe service install --role worker --dry-run
.\bin\banyan.exe service uninstall --role worker --dry-run
```

生成和安装时用 `--role` 选择 `hub` 或 `worker`。可用 `--binary`、`--config` 和 `--name` 指定路径和服务名，卸载可用 `--name` 或 `--role` 定位。跨系统生成时请填目标系统使用的路径。Windows 默认生成 `-LogonType Interactive` 的登录任务，在交互式会话运行，避免落入 Session 0。

## 安全加固、TLS 与配置参考

### 原生 HTTPS/WSS 与自定义 CA

Hub 同时提供证书和私钥即启用 HTTPS/WSS。替换下例主机地址和 PEM 路径，并在各命令使用的配置中填入相应 Token。

```powershell
.\bin\banyan.exe hub --tls-cert C:\Banyan\tls\hub.pem --tls-key C:\Banyan\tls\hub-key.pem
.\bin\banyan.exe worker --hub-url https://192.168.1.50:7788 --tls-ca C:\Banyan\tls\ca.pem
.\bin\banyan.exe status --hub-url https://192.168.1.50:7788 --tls-ca C:\Banyan\tls\ca.pem
.\bin\banyan.exe mcp --hub-url https://192.168.1.50:7788 --tls-ca C:\Banyan\tls\ca.pem
.\bin\banyan.exe doctor --hub-url https://192.168.1.50:7788 --tls-ca C:\Banyan\tls\ca.pem
```

证书需覆盖连接所用的主机名或 IP。Worker 使用 HTTPS 地址时会以 WSS 连接 `/ws/worker`。

### 分层鉴权与单节点 Worker Token

- **Admin Token** 可访问 Web 面板、MCP、任务及令牌管理等控制 API，也可接入 `/ws/worker`。
- **Worker Token** 可接入 `/ws/worker`，注册时校验绑定的 `node_id`。调用 `GET /api/worker/self` 可获取主机名称、全局暂停状态、绑定节点 ID 及该节点已知的状态。静态 Token 在 Hub 的 `worker_tokens` 中按 `node_id` 配置，例如 `{"worker_tokens":{"win-runner-02":"替换为节点Token"}}`。Worker 将自己的 Token 配入 `token`，桌面副机使用这类凭据时进入受限视图。
- **按角色配对**由管理员调用 `POST /api/pair/create` 发放一次性配对码。API 默认发放控制端码，桌面默认发放副机码。控制端码也能用于副机，副机码不能申请控制权限。
- **副机身份**使用桌面配对或 `banyan init --preset linux-server --hub-url http://主机地址:7788 --pair-code 123456`。客户端通过 `GET /.well-known/banyan-pair` 获取主机公钥指纹，再通过设备 TLS 直连提交 `POST /api/pair/claim`。首次使用 HTTP 地址时只在可信网络操作，跨网请用安全邀请。Hub 分配随机 ID，将令牌绑定到设备公钥。同一密钥重新配对或兑换副机邀请会沿用有效绑定并轮换令牌。请保留 `data_dir/device.ed25519`，不要把它复制给另一台设备。
- **旧设备**可继续用原配置连接。桌面副机在同一主机地址用配对码重新配对，可用已保存的动态副机凭据证明原 ID 归属并升级绑定。密钥冲突时请先核对设备，确认换机后吊销旧凭据，再重新配对为新节点。静态令牌仍由配置管理。旧版客户端的普通配对只能申请未占用的 ID。新版首次配对遇到不支持指纹发现的旧 Hub（404）时沿用令牌模式。已保存主机指纹或设备 TLS 失败时不会自动降级。
- **硬件指纹**仅用于辅助核对。绑定公钥的副机在系统允许时读取固件 UUID，仅上报按主机公钥指纹区分的 SHA-256 摘要。Hub 保存首次有效摘要，变化时提示核对，缺失或变化均不会阻止连接。虚拟机克隆可能保留相同 UUID，不能据此判定两台设备相同。
- **重复注册**在桌面端、Web 和 MCP 中共享同一份设备列表。已验证公钥相同且硬件信息无冲突时自动合并显示，优先展示在线并有未完成任务的注册。若公钥不同但硬件指纹相同，管理员可打开「设备详情 → 核对并合并」，核实两组注册属于同一台设备后确认。合并决定随凭据保存，使用「撤销手动合并」可将整组恢复为按公钥分组。
- **旧版注册**只有在局域网私有 IP、名称、系统和架构都一致，且仅一条在线时，才临时折叠没有未完成任务的离线记录。界面标记「身份未验证」。两条同时在线时分开展示，不写入永久关联。
- **任务和旧 ID**保持原有归属。合并不轮换令牌、不关闭连接，不迁移、重试或取消任务。调度、暂停、维护、日志和产物访问仍按各自的注册 ID 处理。打开设备详情可查看各条注册。`GET /api/status` 和 `cluster_status` 的 `nodes` 返回每组主记录，`device_groups[主记录 ID].aliases` 保留其余注册，`candidates` 列出待核对的其他主记录 ID。管理员通过 `POST /api/devices/group` 提交 `action`（`merge` 或 `split`）、`node_id` 和该组 `revision`，合并时还要提供 `other_id`、`other_revision`。若分组已变化，刷新后重新确认。
- **动态签发**仅在 Hub 的 `data_dir/tokens.json` 落盘 SHA-256 哈希及节点、时间元数据，明文仅在签发响应中返回。吊销或轮换即时断开使用旧 Token 的连接。静态 Token 由配置文件管理。
- Bearer 鉴权按来源 IP 计数，累计 20 次失败后锁定 60 秒并返回 `429`，成功鉴权会清零。配对码另有限流。

管理接口使用 `Authorization: Bearer <Admin Token>`。

| 接口 | 用途 |
| --- | --- |
| `GET /api/tokens` | 列出节点 Token 的来源和可用元数据。 |
| `POST /api/tokens` | 提交 `{"node_id":"win-runner-02"}` 签发或轮换动态 Token，`201` 返回该次明文。静态配置已有同名节点时返回 `409`。 |
| `DELETE /api/tokens/{nodeID}` | 吊销动态 Token 并断开连接，成功返回 `204`。 |

### `banyan.json` 常用配置

| 范围 | 配置项 | 默认值与含义 |
| --- | --- | --- |
| Hub 任务 GC | `job_retention_days` | 30 天，已结束任务保留时长。 |
| Hub 任务 GC | `max_stored_jobs` | 1000，保留的已结束任务数上限。 |
| Worker 产物 GC | `artifact_retention_days` | 14 天，产物保留时长。 |
| Worker 产物 GC | `artifact_max_bytes` | 512 MiB（536870912 字节），产物总量预算。 |
| Worker 分支 GC | `branch_retention_days` | 14 天，任务分支保留时长。 |
| Worker 分支 GC | `max_branches_per_repo` | 20，每仓库保留的任务分支数上限。 |
| 调度与并发 | `max_concurrent_jobs` | `0`，节点并发数不设上限。 |
| 调度与并发 | `max_worktrees_per_repo` | 4，每仓库在主工作区之外的并发槽位数。 |
| 工作站保护 | `workstation_max_cpu` | 55%，工作站 CPU 使用率阈值。 |
| 工作站保护 | `workstation_min_free_mem_mb` | 4096 MiB，工作站最低可用内存。 |
| 安全 | `tls_cert`、`tls_key` | 均为空，Hub 的证书与私钥 PEM 路径，成对设置。 |
| 安全 | `tls_ca` | 空，CLI 连接使用系统信任的 CA，可提供自定义 CA PEM。 |
| 安全 | `worker_tokens` | 空，Hub 静态 `node_id` 到 Worker Token 的映射。 |
| 传输 | `allowed_transfer_roots` | 空列表时仅允许 `workspace_root`，非空时使用所配置的目录。 |
| 插件 | `plugins[].timeout_sec` | 120 秒，单次插件发现或调用的超时。 |
| 插件 | `plugins[].idle_timeout_sec` | 600 秒，插件进程空闲回收时间。 |

<details>
<summary>核心 HTTP API 速查</summary>

除标明 Worker Token 或 Webhook 签名的入口外，下表使用 Admin Token。

| 方法与路径 | 用途 |
| --- | --- |
| `GET /api/status` | 读取节点、暂停状态和累计任务统计。 |
| `GET /api/worker/self` | Worker Token 可读取绑定节点及主机暂停状态。 |
| `GET /api/events` | SSE 集群事件流，包含节点、任务、工作流、Watchdog 和路由事件。 |
| `GET /api/jobs` | 按 `node_id`、`status`、`session_id` 筛选。`offset` 从 0 起，`limit` 为 1–500，响应头 `X-Total-Count` 给出筛选后的总数。 |
| `GET /api/jobs/{id}/wait` | 事件驱动等待终态。`timeout_sec` 默认 30 秒，可设 1–120 秒。终态返回 `200`，等待超时返回 `202` 和当前记录。 |
| `GET /api/jobs/{id}/stream` | SSE 实时流，包含 `status`、`log`、`done` 事件。 |
| `POST /api/jobs/{id}/cancel` | 取消指定任务。 |
| `GET /api/artifacts/{nodeID}/{artifactID}` | 文本分页，`offset` 从 1 起，`limit` 最多 200 行，可用 `tail` 或 `grep`。 |
| `GET /api/artifacts/{nodeID}/{artifactID}/raw` | 获取原始文本或图片，最大 16 MiB。 |
| `GET /api/tokens`、`POST /api/tokens`、`DELETE /api/tokens/{nodeID}` | 列出、签发或轮换、吊销 Worker Token。 |
| `GET /api/workflows`、`POST /api/workflows` | 列出或提交 Agent 工作流。列表支持按会话、状态和模式筛选。 |
| `GET /api/workflows/{id}`、`GET /api/workflows/{id}/wait`、`POST /api/workflows/{id}/cancel` | 查看详情、等待终态或取消工作流。 |
| `GET /api/watchdog`、`POST /api/watchdog/scan`、`POST /api/watchdog/alerts/{id}/ack` | 查看健康与告警、立即扫描、确认告警或干预任务。 |
| `GET /api/router`、`GET /api/router/threads`、`GET /api/router/thread?ref=…` | 查看路由统计、线程列表和指定线程详情。 |
| `POST /api/router/thread/state` | 按 `thread_ref` 和 `status` 暂停、恢复或关闭线程。 |
| `GET /api/triggers`、`POST /api/triggers` | 查询触发历史或投递事件。 |
| `POST /api/triggers/github`、`POST /api/triggers/im` | 接收 GitHub 或 IM Webhook，接受对应的 HMAC 签名或 Admin Token。 |

</details>

## Windows 图形节点建议

- 在专用 Runner 的已登录、已解锁桌面会话启动 `banyan worker`。Windows 服务的 Session 0、锁屏或断开的会话会显示桌面不可用。先看面板中的桌面状态，再提交 GUI 任务。
- 无头副机可用 HDMI dummy plug 保持显示器识别和分辨率。Windows 会话仍需解锁。
- RustDesk 适合登录和维护。可配 Sunshine 与 Moonlight 做低延迟画面预览。连接到同一桌面会话，GUI 任务运行时避免手动操作鼠标或键盘。

## 许可证

本项目基于 [MIT License](LICENSE) 开源。
