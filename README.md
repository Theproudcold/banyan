<div align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/brand/banyan-logo-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="assets/brand/banyan-logo-light.svg">
    <img alt="Banyan" src="assets/brand/banyan-logo-light.svg" width="360">
  </picture>
  <p><strong>独木成林。</strong> One trunk, many roots.</p>
  <p>Go 1.26 · Zero External Deps · MCP Stdio · Web Dashboard</p>
  <p>徽标、配色与命名见<a href="docs/brand-guidelines.md">品牌设计规范</a>。</p>
</div>

Banyan 是面向局域网的轻量 Go 调度内核。Hub 按节点负载和能力分配任务，Worker 主动通过 WebSocket 连接 Hub。你可以把构建、测试和 Codex 写任务分发到备用电脑或服务器，把浏览器、桌面和手机自动化留给专用节点。插件按需启动，通过 MCP stdio 接入。Go 1.26、标准库和 Git 足以构建并运行核心功能。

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

   `playwright` 和 `mobile-adb` 需要 Node.js 的 `npx`，`windows-gui` 需要 `uvx`。要接入手机，在 `--plugins` 中加入 `mobile-adb`，提前完成设备的 ADB 授权。多个 Worker 的 `node_id` 必须不同。面板可查看负载、暂停节点和筛选原始日志。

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

客户端机器需要能运行 `banyan` 并访问 Hub。示例使用 Windows 绝对路径。带 Token 的配置保存在本机，避免提交到 Git。`worker`、`status` 和 `mcp` 优先使用命令行参数，其次使用 `BANYAN_HUB_URL` 与 `BANYAN_TOKEN`，最后读取 `banyan.json` 或 `--config` 指定的文件。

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

客户端只加载七个固定工具。先用 `cluster_status` 查看节点，再用 `discover_plugins` 获取指定插件的工具参数。长日志可通过 `job_inspect` 按行读取。`repo_path` 填写 Hub 本机可访问的仓库路径。源仓库传输通过局域网 Git bundle 完成，工作区测试保留忽略的缓存，远程 Codex 写入独立分支并返回 diff。

`run_remote_codex` 默认使用 `codex exec -s workspace-write`。可用 `sandbox` 选择 `workspace-write`、`read-only` 或 `danger-full-access`。在 Worker 的配置文件中设置 `codex_args` 可提供默认参数，单次任务使用 `extra_args`。参数中已有 `-s`、`--sandbox`、`--approve-for-me` 或 `--dangerously-bypass-approvals-and-sandbox` 时，Worker 保留显式设置。

## Windows 图形节点

- 在专用 Runner 的已登录、已解锁桌面会话启动 `banyan worker`。Windows 服务的 Session 0、锁屏或断开的会话会显示桌面不可用。先看面板中的桌面状态，再提交 GUI 任务。
- 无头副机可用 HDMI dummy plug 保持显示器识别和分辨率。Windows 会话仍需解锁。
- RustDesk 适合登录和维护。可配 Sunshine 与 Moonlight 做低延迟画面预览。连接到同一桌面会话，GUI 任务运行时避免手动操作鼠标或键盘。
