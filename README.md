<div align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/brand/banyan-logo-dark.svg">
    <img alt="Banyan" src="assets/brand/banyan-logo-light.svg" width="360">
  </picture>
  <p><strong>独木成林。</strong> One trunk, many roots.</p>
  <p>Go 1.26 · 零外部依赖核心 · MCP Stdio · Web 面板 · 桌面客户端</p>
  <p>徽标、配色与命名见<a href="docs/brand-guidelines.md">品牌设计规范</a>。</p>
</div>

Banyan 是面向局域网的轻量 Go 调度内核，支持 Windows、macOS 和 Linux，提供零外部依赖的命令行内核和独立桌面客户端。Hub 按节点负载和能力分配任务，Worker 主动通过 WebSocket 连接 Hub。你可以把构建、测试和 Codex 写任务分发到备用电脑或服务器，把浏览器、桌面和手机自动化留给专用节点。插件按需启动，通过 MCP stdio 接入。Go 1.26、标准库和 Git 足以构建并运行核心功能。

## 桌面客户端

首次打开 Banyan 时选择本机角色。

- **作为主机**在这台电脑调度任务，也可启用本机执行。
- **作为副机**加入已有主机，在这台电脑接单。局域网查找主机使用 UDP 7789，扫描不到时可检查防火墙或手动输入 Hub 地址。
- **仅连接控制**查看节点和任务、远程提交任务。

在主机的「节点 → 添加设备」生成一次性 6 位配对码，在另一台电脑输入地址和配对码。「插件与接入」可检查本机运行环境，备份并写入 Antigravity 或 Codex 配置，再测试连通性。「设置」可开启登录启动、关闭到托盘和导出脱敏诊断。关闭到托盘后，本机服务继续运行，可从托盘打开窗口或退出 Banyan。

桌面可执行文件也可带 `--mcp` 直接作为 MCP stdio 入口运行。该模式跳过单实例锁，可与桌面窗口并行运行。

桌面端是独立的 Go 子模块，使用 Go 1.27.4 工具链。以下命令在仓库根目录运行。

```powershell
.\scripts\build-desktop.ps1 -Target windows
```

```bash
bash scripts/build-desktop.sh darwin
bash scripts/build-desktop.sh linux
```

两个脚本都接受 `all`、`windows`、`darwin`、`linux` 或具体目标（如 `darwin/arm64`）。产物位于 `bin/`，Windows 为 `banyan-desktop.exe`，macOS 和 Linux 的文件名带操作系统及架构。详见[桌面客户端设计](docs/client-design.md#8-构建与验收)。

## 获取命令行内核

在仓库根目录运行 `go build ./cmd/banyan` 可构建当前平台的二进制。也可从 [GitHub Releases](https://github.com/Theproudcold/banyan/releases) 获取 `windows/amd64`、`linux/amd64`、`linux/arm64`、`darwin/amd64`、`darwin/arm64` 的预编译二进制和 `SHA256SUMS.txt`。下文 Windows 示例使用 `banyan.exe` 作为文件名。

## 双 Windows 快速上手

1. 在主电脑上放置 `banyan.exe`。将下例 IP 改成主电脑的局域网地址，在 PowerShell 执行。

   ```powershell
   .\banyan.exe init --preset workstation --hub-url http://192.168.1.50:7788
   .\banyan.exe hub
   ```

   `banyan.json` 的 `token` 由 `init` 随机生成。打开 `http://192.168.1.50:7788/`，用该 Token 解锁面板。主电脑也可在另一个终端运行 `.\banyan.exe worker`，作为普通命令的备用节点。

2. 在副电脑上放置同版本的 `banyan.exe`，填入同一个 Token。只选择需要的插件。

   ```powershell
   .\banyan.exe init --preset win-runner --plugins playwright,windows-gui --node-id win-runner-02 --node-name '副电脑' --hub-url http://192.168.1.50:7788 --token '替换为主电脑Token'
   .\banyan.exe worker
   ```

   `playwright` 和 `mobile-adb` 需要 Node.js 的 `npx`，`windows-gui` 需要 `uvx`。要接入手机，在 `--plugins` 中加入 `mobile-adb`，提前完成设备的 ADB 授权。要使用 Ego Lite，在 `--plugins` 中加入 `ego-lite`，并确保 Worker 能从 `PATH` 找到 `ego-browser`，或用 `BANYAN_EGO_BROWSER_BIN` 指定可执行文件。多个 Worker 的 `node_id` 必须不同。面板可查看负载、暂停节点和筛选原始日志。

   Hub 与 Worker 将监听地址、节点注册、连接失败和重试信息写到标准错误。首次发现插件可能需要下载依赖，默认最多等待两分钟。启动失败时会附上插件最近的错误输出。

## 扩展到 Linux 或 GPU 服务器

在 Linux 或 Bash 环境下构建。Windows PowerShell 可将同名变量设置为 `$env:CGO_ENABLED`、`$env:GOOS` 和 `$env:GOARCH` 后运行相同的 `go build` 命令。

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/banyan-linux ./cmd/banyan
```

将二进制复制到服务器，在服务器执行。

```bash
./banyan-linux init --preset linux-server --hub-url http://192.168.1.50:7788 --token '替换为主电脑Token'
./banyan-linux worker
```

需要 Docker MCP 网关时加 `--plugins docker`，并确保服务器的 Docker CLI 支持 `docker mcp gateway run`。GPU 节点可在 `capabilities` 添加 `gpu`，提交时用 `require_caps` 定向筛选。跨网段可使用 Tailscale，或自建 Headscale 控制面，再用 Hub 的组网 IP 连接。配置 `workspace_root` 可将持久仓库与构建缓存放到数据盘。远程 Codex 使用 Worker 上已配置登录的 `codex`，也可用 `codex_bin` 指定可执行文件。

## 接入 Antigravity 和 Codex

客户端机器需要能运行 `banyan` 并访问 Hub。示例使用 Windows 绝对路径。也可在桌面客户端的「插件与接入」直接备份并写入配置。带 Token 的配置保存在本机，避免提交到 Git。命令行的 `worker`、`status` 和 `mcp` 优先使用命令行参数，其次使用 `BANYAN_HUB_URL`、`BANYAN_TOKEN`、`BANYAN_TLS_CA`，最后使用 `banyan.json` 或 `--config` 指定文件中的值。

### Antigravity 的 `mcp_config.json`

在 Antigravity 的 MCP 设置中打开配置，将 `banyan` 条目合并到现有 `mcpServers`。

```json
{
  "mcpServers": {
    "banyan": {
      "command": "C:\\Banyan\\banyan.exe",
      "args": ["mcp"],
      "env": {
        "BANYAN_HUB_URL": "http://192.168.1.50:7788",
        "BANYAN_TOKEN": "替换为主电脑Token"
      }
    }
  }
}
```

### Codex 的 `config.toml`

```toml
[mcp_servers.banyan]
command = 'C:\Banyan\banyan.exe'
args = ["mcp"]
tool_timeout_sec = 900

[mcp_servers.banyan.env]
BANYAN_HUB_URL = "http://192.168.1.50:7788"
BANYAN_TOKEN = "替换为主电脑Token"
```

客户端加载 8 个固定工具。`cluster_status` 查看节点，`discover_plugins` 获取插件的工具参数，`call_plugin_tool` 调用插件。`run_command` 运行命令，`run_pipeline` 执行构建或测试步骤，`run_remote_codex` 在独立分支运行 Codex 并返回 diff，`transfer_files` 投递文件或补丁，`job_inspect` 查询任务和读取产物。`repo_path` 填写 Hub 本机可访问的仓库路径。源仓库通过局域网 Git bundle 同步，工作区测试保留已忽略的构建缓存。

### 长任务与日志

`run_command`、`run_pipeline` 和 `run_remote_codex` 支持 `timeout_sec`（1 到 86400 秒）和 `async`。预计运行超过 60 秒时，同时设置 `async: true` 和 `timeout_sec`，拿到 `job_id` 后反复调用 `job_inspect`，每次设置 `wait_sec: 30` 到 `120`，直到任务结束。卡住的任务可传 `cancel: true` 取消。

超时或出现 `… log truncated …` 时，用 `job_inspect` 配合 `job_id`、`tail: true` 和 `limit: 120` 读取日志尾部。分页用 `offset` 和 `limit`，按返回的 `next_offset` 续读。`grep` 可配合尾部或分页搜索，`start_offset` 表示首条结果在原日志中的行号。若要读取指定产物，传 `artifact_id` 和 `job_id` 或 `node_id`，完整 diff 和图片可加 `raw: true`（最大 16 MiB）。

### 文件与补丁投递

`transfer_files` 必填 `target_dir`，相对路径以 Worker 的 `workspace_root` 为基准。默认只允许写入该工作目录。可在 Worker 的 `banyan.json` 中设置 `"allowed_transfer_roots": ["D:/delivery", "D:/shared/project"]`，使允许写入的范围以这份列表为准。可用 `target_node` 指定接收节点。

- Hub 文件使用 `source_dir` 配合 `paths` 或 `git_dirty: true`。路径相对于 `source_dir`，未提交的新增、修改、删除和重命名可一并传输。
- 内联文件使用 `files`，每项提供 `path` 和 `data`，二进制内容设置 `encoding: "base64"`。删除文件时只需 `path` 和 `delete: true`。
- 补丁使用 `patch` 传入 unified diff，可设置 `patch_encoding: "base64"`。补丁与文件分开提交，Git 仓库和普通目录均可接收补丁。

Hub 为文件和补丁计算 SHA-256，Worker 在写入前复核。调用方也可以提供 `sha256` 或 `patch_sha256` 供 Hub 校验。文件单项最大 5 MiB，原始内容合计最大 32 MiB，补丁最大 16 MiB，HTTP 请求体最大 32 MiB。使用 `dry_run: true` 可在已存在的目标目录中预检，查看将写入、删除或打补丁的文件。文件投递的正式执行可创建白名单下的新子目录。

`run_remote_codex` 默认使用 `codex exec -s workspace-write`。可用 `sandbox` 选择 `workspace-write`、`read-only` 或 `danger-full-access`。在 Worker 的配置文件中设置 `codex_args` 可提供默认参数，单次任务使用 `extra_args`。参数中已有 `-s`、`--sandbox`、`--approve-for-me` 或 `--dangerously-bypass-approvals-and-sandbox` 时，Worker 保留显式设置。

## 诊断、后台服务与安全运维

- `banyan version` 显示版本及构建信息，支持 `--json`。`banyan doctor` 检查运行环境、配置、交互桌面、Git、Codex、已启用插件的命令和 Hub 连通性，自动脱敏输出中的 Token。支持 `--config`、`--hub-url`、`--token`、`--tls-ca` 和 `--json`。
- `banyan service <render|install|uninstall>` 支持 Linux systemd 用户服务、Windows 登录计划任务和 macOS LaunchAgent。`render` 和 `install` 需要 `--role hub|worker`，可用 `--config`、`--name` 和 `--binary` 指定配置、服务名和可执行文件。`uninstall` 用 `--name` 或 `--role` 定位服务。`render` 可用 `--os linux|windows|darwin` 指定目标平台，安装和卸载可用 `--dry-run` 预览。
- Hub 同时指定 `--tls-cert` 和 `--tls-key`，或在配置中设置 `tls_cert` 和 `tls_key`，即可启用 HTTPS/WSS。命令行的 `worker`、`status`、`mcp` 和 `doctor` 可通过 `--tls-ca`、`BANYAN_TLS_CA` 或 `tls_ca` 指定自定义 CA 的 PEM 文件，优先级依次降低。
- Hub 可在 `banyan.json` 的 `worker_tokens` 中按 `node_id` 配置独立 Worker Token。也可通过管理员接口 `POST /api/tokens` 动态签发，通过 `DELETE /api/tokens/{nodeID}` 吊销动态 Token。Worker 使用自己的 Token 接入，避免共享管理员 Token。当前配对码兑换的是 Hub 管理员 Token。
- Hub 用 `job_retention_days`、`max_stored_jobs` 控制已结束任务的保留期限和数量。Worker 用 `artifact_retention_days`、`artifact_max_bytes` 控制产物保留，用 `branch_retention_days`、`max_branches_per_repo` 控制分支保留，并通过 `max_concurrent_jobs`、`max_worktrees_per_repo` 限制并发任务数和单仓库 worktree 数。

## Windows 图形节点

- 在专用 Runner 的已登录、已解锁桌面会话启动 `banyan worker`。Windows 服务的 Session 0、锁屏或断开的会话会显示桌面不可用。先看面板中的桌面状态，再提交 GUI 任务。
- 无头副机可用 HDMI dummy plug 保持显示器识别和分辨率。Windows 会话仍需解锁。
- RustDesk 适合登录和维护。可配 Sunshine 与 Moonlight 做低延迟画面预览。连接到同一桌面会话，GUI 任务运行时避免手动操作鼠标或键盘。

## 许可证

本项目基于 [MIT License](LICENSE) 开源。
