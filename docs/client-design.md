# Banyan 桌面客户端详细设计文档（MyGo Native UI · 中文版）

## 1. 架构总览与模块边界

根模块声明 `module banyan` 和 `go 1.26.0`，以 `CGO_ENABLED=0` 静态构建（仅含少量纯 Go 依赖：`gozxing` 与 `golang.org/x/{crypto,sys,term}`），提供 Hub、Worker、HTTP 控制台与 MCP stdio。独立的 `banyan/desktop` 子模块通过 `replace banyan => ..` 直接导入 `banyan/internal/{hub,worker,config,protocol,mcp}`。依赖方向从桌面端指向内核。参见 [根模块](../go.mod) 和 [CLI 入口](../cmd/banyan/main.go)。

```go
module banyan/desktop

go 1.27.3

toolchain go1.27.4

require (
    banyan v0.0.0
    github.com/egoist/mygo v0.11.1
    golang.org/x/image v0.46.0
)

replace banyan => ..
```

桌面采用 MyGo Native UI `github.com/egoist/mygo v0.11.1`。桌面子模块最低要求 Go 1.27.3，使用 Go 1.27.4 工具链。Windows、macOS 和 Linux 均使用 `CGO_ENABLED=0` 构建，原生图形后端分别为 Direct3D 11、Metal 和 OpenGL。图形会话的渲染、字体回退和输入法兼容性以实机结果为准。

```mermaid
flowchart LR
    subgraph Desktop["Banyan 桌面进程 (banyan-desktop)"]
        UI["MyGo 窗口与托盘 (UI 主线程)"]
        App["应用服务与状态 (后台 goroutine)"]
        Hub["本机 Hub (主机模式)"]
        Worker["本机 Worker (主机或副机模式)"]
        UI -->|发起操作| App
        App -->|快照投递回主线程| UI
        App -->|托管生命周期| Hub
        App -->|托管生命周期| Worker
    end
    Remote[局域网 Hub]
    Peers[其他设备]
    MCP["独立 stdio 进程 (--mcp)"]
    App -->|本机 REST 与 SSE| Hub
    App -->|发现、远端 REST 与 SSE| Remote
    Worker -->|主机模式 WebSocket| Hub
    Worker -->|副机模式 WebSocket| Remote
    Peers -->|WebSocket 或 REST| Hub
    MCP -->|已配置的 Hub REST| Hub
    MCP -->|已配置的 Hub REST| Remote
```

- 进程启动后先分流 `--mcp`。此模式直接复用 [internal/mcp](../internal/mcp)，通过 stdin/stdout 服务 MCP 客户端，诊断输出走 stderr。它可与桌面进程及其他 stdio 实例并行运行，启动时跳过窗口、托盘、单实例锁和本地内核托管。现有 CLI 仍通过 `banyan mcp` 启动。
- 桌面进程使用 MyGo 的 `RequestSingleInstanceLock` 与 `OnSecondInstance`。重复启动唤起已有窗口，托盘隐藏时恢复显示。角色切换和配置写入由主实例串行处理。
- UI 事件循环在主 OS 线程运行，必要时用 `runtime.LockOSThread` 保证线程归属。REST、SSE、UDP、磁盘、插件检查和 Hub/Worker 由后台 goroutine 执行。服务汇总不可变快照并投递给 UI 线程，窗口和托盘操作也回到该线程。切换角色或选中任务时取消旧请求，丢弃上一代连接或选中项的迟到结果。
- 主机模式先启动进程内 Hub 和发现应答器，再按设置启动指向实际监听地址的本机 Worker。副机连接远端 Hub 并托管本机 Worker，仅连接控制通过远端 REST 与 SSE 工作。受管 Worker 通过 `/ws/worker` 复用 WebSocket 连接、心跳、重连和调度逻辑。退出时取消请求、实时流与发现，先停 Worker，再关闭 Hub、升级连接及桌面资源。参见 [桌面服务托管](../desktop/internal/host/runtime.go) 和 [Hub 路由](../internal/hub/hub.go)。
- 主机模式从 `banyan.json` 读取成对的 `tls_cert` 和 `tls_key`，启用原生 HTTPS/WSS。引导及「设置 → 高级连接设置」支持选择自定义 CA PEM（`tls_ca`），桌面 HTTP 客户端、SSE 和托管 Worker 使用配置的信任链。服务器证书需覆盖实际连接使用的主机名或 IP。
- Windows GUI 能力只在 `Session ID >= 1` 且交互桌面已解锁、可用时启用，沿用 [内核桌面检查](../internal/metrics/metrics_windows.go)。锁屏、会话断开或桌面探测失败时，节点卡显示原因并由调度规则限制 GUI 任务。三平台均以当前登录用户身份启动桌面进程和托管 Worker。

## 2. 视觉 Token 与中文排版规范

颜色、阴影、圆角和间距沿用品牌规范。下表为浅色色板。桌面同时提供深色色板，默认跟随系统，可在「设置 → 外观主题」选择跟随系统、浅色或深色。主题偏好保存在 `desktop.json`，应用时同步界面与原生窗口按钮。参见 [品牌设计规范](brand-guidelines.md) 和 [design-tokens.json](../assets/brand/design-tokens.json)。

| Token | 色值 | 界面用途 |
| --- | --- | --- |
| `surface.page` | `#F8F7F2` | Paper Canvas，窗口底色 |
| `surface.surface`、`semantic.action-ink` | `#FFFFFF` | Linen Surface，卡片底和主要、危险按钮反白文字 |
| `surface.inset` | `#F1EFE6` | Warm Mist，顶栏、输入框、代码和日志底色 |
| `surface.raised` | `#E9E6DA` | Soft Pebble，次级按钮、进度槽 |
| `surface.line` | `#DDD9CB` | Twig Line，1 px 卡片边框和分隔线 |
| `semantic.ink` | `#1C241E` | Deep Bark，正文和浅底字标 |
| `semantic.muted` | `#5C695F` | Moss Gray，次要文字 |
| `brand.forest` | `#1F6B48` | Canopy Forest，主操作、焦点、成功文字、外层树冠及气根 |
| `brand.forest-hover` | `#175538` | Canopy Forest Hover，主操作悬停 |
| `brand.leaf` | `#3A9D6B` | New Leaf，进度填充及中层树冠 |
| `brand.sage` | `#8FD1AE` | Soft Sage，内层树冠高光 |
| `semantic.sage-tint` | `#E3F2EA` | Sage Tint，成功状态底色 |
| `brand.trunk` | `#184E36` | Trunk Green，主干及地平线 |
| `semantic.amber`、`semantic.amber-surface` | `#9A5B13`、`#FDF3E3` | Sunlit Ochre，提醒文字和底色 |
| `semantic.red`、`semantic.red-surface`、`semantic.red-line` | `#B83B2A`、`#FCECE9`、`#E5B4AC` | Terracotta，暂停、错误与危险操作 |
| `surface.control-line` | `#7D8373` | Control Line，可操作控件边界 |

暗底标志沿用外层树冠 `#2E8B5C`、中层 `#58BC88`、内层 `#A7E2C2`、主干 `#8BD6B0`、字标 `#F4F3EE`、副标 `#A5B5AA`。窗口使用[浅底品牌徽标](../assets/brand/banyan-mark.svg)；在暗色系统托盘上用[暗底徽标](../assets/brand/banyan-mark-dark.svg)派生状态图标，保留树冠与气根轮廓。

正文基准为 15 逻辑像素，中文桌面正文行高 1.70，可在 1.65–1.75 内按内容密度调整。品牌 Token 中的 Web 正文行高仍为 1.5。Windows 用 Segoe UI 与 Microsoft YaHei UI 回退，macOS 用系统无衬线与苹方，Linux 用系统无衬线与 Noto Sans CJK SC。命令、日志、Diff、配对码及 ID 用 Cascadia Mono 或系统等宽字体，日志中的中文保持 CJK 回退。中文段落按标点禁则换行，代码和路径保留原始文本并支持横向滚动、复制。IME 合成时保留候选窗与插入点，按回车确认候选词时不会触发表单提交。

布局使用 4 px 基础栅格，常用 4、8、12、16、20 px，内容参考上限 1460 逻辑像素。卡片、控件、代码区、状态标签、进度条圆角分别为 12、7、8、20、6 px；卡片投影为 `0 1px 2px rgba(28, 36, 30, 0.04)`。触发焦点、停用和选中均有可辨控件状态。状态用文字搭配颜色，资源进度保留可读数值；窄窗口按栏折叠，DPI 变化时按逻辑像素重排。

## 3. 页面线框图与交互设计

### 首次启动

```text
Banyan
这台电脑如何使用？
  ○ 作为主机         在这台电脑调度任务，也可执行任务
  ○ 作为副机         连接已有主机，在这台电脑执行任务
      正在查找局域网中的主机…                   [重新查找]
      ○ 工作室 · 192.168.1.50:7788 · 2 台设备在线
      主机地址 [________________________________]  [手动填写]
      6 位配对码 [______]
  ○ 仅连接控制       查看设备和任务，远程提交任务
                                                [继续]
```

选中「作为副机」即展开局域网查找和配对输入，结果回填主机地址，也可手动填写。主机上的「设备 → 添加设备」提供配对码。配对输入保留前导零，支持粘贴六位数字。副机兑换 `worker` 权限并使用绑定节点 ID。「仅连接控制」使用同一连接表单，需要 `admin` 配对码或已有 Admin Token。「作为主机」填写设备名称，创建内核配置和 Token 后启动服务。连接或启动验证成功后保存角色并进入设备页。失败时保留地址和设备名称，重试时重新确认配对码有效性。

### 视图 1 · 设备（默认首页）

```text
设备     2 / 3 台在线 · 1 项任务运行中     [添加设备] [+ 新建任务] [集群管理]
全部 3   运行中 1   空闲 1   暂停接单 0   离线 1    [搜索设备或能力] [卡片 | 列表]
┌ 工作室 · 本机         … ┐   ┌ 构建机                 … ┐
│ Windows · amd64         │   │ Linux · amd64            │
│ CPU 28%       内存 42%  │   │ CPU 53%       内存 34%   │
│ Codex · 图形桌面         │   │ Docker · Codex           │
│ 空闲          [派发任务] │   │ 运行中   [构建安装包 →]   │
└─────────────────────────┘   └──────────────────────────┘
```

设备页按状态筛选，也能用名称、地址、平台或能力搜索。本机优先显示，同一台 SSH 主机只出现一次。设备名和「…」都打开详情，可查看地址、桌面状态和全部能力，以及刷新能力、暂停接单和管理本机服务。主机与本机执行服务分开显示状态。

空闲设备可直接派发任务。只有一项已知任务时，点击任务名进入实时日志。并行任务可在详情中逐项选择。返回设备页时保留筛选、搜索和视图。侧栏「告警」可以直达相关任务日志。

「集群管理」包含节点令牌和全部暂停。暂停前说明受影响的设备与任务。已有的普通构建可继续执行，因此同一台设备可以同时匹配「运行中」和「暂停接单」。已全局暂停时，使用顶部提示条的「恢复全部」。

「添加设备」可生成副机执行权限或控制端完整管理权限的配对码，默认选择副机执行权限。弹窗显示主机地址、6 位配对码和按 `expires_at` 计算的有效期，可复制地址和配对码。设备正式加入以 Worker 注册后列表更新为准。

- **受限副机**使用 Worker Token 读取 `GET /api/worker/self`，桌面进入 `WorkerOnly` 视图。设备页只显示本机与 Hub 全局暂停状态，任务导航、管理员操作、集群实时流和 MCP 接入配置入口隐藏。
- **Watchdog 告警**弹窗展示活跃任务健康、扫描状态和告警，可立即扫描、确认告警，并对适用任务发起取消或重试。未确认数同步到侧栏和托盘。
- **节点令牌**弹窗区分静态配置与动态签发，可签发、轮换或吊销动态 Worker Token。新令牌明文可复制，也可复制 Linux 初始化命令。关闭弹窗清除本次明文，轮换和吊销会断开持旧令牌的设备。
- **SSH 云主机**支持连接测试、核对首次连接的主机密钥指纹、录入连接配置、部署、连接或断开、重新部署及查看日志。支持 SSH stdio 穿透和直连 Hub，配置文件声明的主机由配置文件维护。参见 [SSH 云主机接入](../README.md#接入-ssh-云主机)。

### 视图 2 · 任务

```text
任务 [按会话 | 全部调用 | 工作流] [全部设备 ▾] [全部状态 ▾]  [+ 新建任务]
┌ 会话 ────────────────────────┬───────────────────────────────────────────────┐
│ 构建 Web  [运行中]           │ 构建 Web  [运行中]                 [停止会话] │
│ 手动 · 3 次调用 · 12-04 15:20 │ 手动 · 构建机 · 工作区                         │
│ 1 份变更 · 2 张截图           │ 概览  变更 Diff (1)  截图原图 (2)  执行明细 (3) │
│ [上一页] [下一页]             │ 当前执行、时间、调用统计、输出及错误           │
└───────────────────────────────┴───────────────────────────────────────────────┘
```

- 默认按会话查看。左栏显示会话标题、来源、状态、调用数、最近更新时间及产物数量，分页与设备、状态筛选随视图切换。搜索作用于当前页。窄窗从列表进入详情。全部调用视图保留平铺列表与单条调用的「摘要」「变更 Diff」「完整日志」「截图原图」。
- 「概览」显示设备、工作区、时间、调用统计、输出与节省量，并突出当前执行和失败原因。「查看失败明细」展开对应调用。「停止会话」经确认后取消仍可取消的调用。「取消中」持续到 Hub 返回终态。
- 「变更 Diff」汇总有文件变更或补丁的调用，按来源选择后显示文件列表、内联补丁或分页产物。「复制补丁」和「导出 .patch」读取完整补丁，上限 16 MiB。「截图原图」统一选择各调用的 `image_artifacts` 和 `images`，支持适应窗口、100% 与另存为。
- 「执行明细」按最近提交顺序列出调用，可筛选进行中与失败的项。展开调用可看摘要、退出码、取消单项或读取完整日志。日志按 `artifact_id` 加载，支持关键字或正则、跳行、翻页和复制。节点离线、产物已清理或不存在时，当前页签显示对应反馈。
- 「新建任务」提供远程 Agent、工作流、流水线和单条命令。远程 Agent 默认选用 Codex，沙箱默认为工作区可写，超时 600 秒。七个内置适配器为 `codex`、`claude`、`gemini`、`opencode`、`aider`、`qwen` 和 `kimi`。可结合在线设备的能力选择 Agent 和目标，提交失败时保留表单。请求结果未知时先刷新列表核对。
- 「工作流」分页显示模式和状态。详情可查看各阶段的执行设备、结果和关联任务，也可停止工作流。新建表单可逐阶段指定 Agent、模型、任务说明和设备。Relay（顺序接力）沿阶段传递 Git 改动，可设置失败即停和传递摘要。Fanout（并行对比）从同一快照派发，详情可查看各阶段结果及修改重叠的文件。
- 「路由与触发」弹窗展示常驻路由器状态、规则和定时触发统计、线程与近期触发结果。可暂停、恢复或关闭线程，也可手动发出测试事件。命中规则的事件会派发真实任务。
- 选中运行中任务时，「实时日志」展示通过 SSE 收到的日志尾部，最多保留 128 KiB，并标记缺失或截断。任务结束后可按任务记录读取已保存的完整日志产物。

### 视图 3 · 插件与接入

```text
插件与接入
本机插件        浏览器 [开]   Windows 桌面 [关]   手机 [关]
运行环境        npx · 可用    uvx · 未找到        adb · 无设备
                docker · 未运行                 codex · 可用
                                                [重新检查]
接入其他工具    Antigravity   [选择配置文件] [备份并写入] [测试连接]
                Codex         [选择配置文件] [备份并写入] [测试连接]
                Claude Code、Gemini CLI、Cursor
```

本机插件开关对应 `banyan.json` 的 `plugins[].enabled`，在本机托管 Worker 时可操作。启用前检查对应工具，由用户启动所需的安装或登录。关闭插件或改配置需要重载 Worker 时，提示当前执行状态并在用户确认后进行。环境检查在后台执行，检测 `npx`、`uvx`、`adb`、`docker`、`codex`，区分未安装、找到命令但运行失败及已可用；`adb` 同时显示设备连接状态，Docker 同时区分 CLI 与守护进程状态。检查自带超时和取消。

桌面可检测、备份并更新五种 MCP 客户端的配置。Antigravity、Claude Code、Gemini CLI 和 Cursor 使用 JSON 的 `mcpServers.banyan`，Codex 使用 TOML 的 `[mcp_servers.banyan]`。接入条目使用绝对可执行路径和 `--mcp --config <配置路径>`，复用 `banyan.json` 读取连接信息。写入前解析现有配置并备份，合并时保留已有工具，通过临时文件原子替换。连通性测试启动 stdio 子进程，完成 MCP 初始化并调用 `cluster_status`。配置写入结果和连通性结果分别显示。参见 [MCP 客户端配置](../README.md#mcp-客户端配置)。

### 视图 4 · 设置

```text
设置
角色与连接      本机角色 [作为主机 ▾]    设备名称 [工作室        ]
                主机地址 [_______________________] [测试连接]
执行限制        工作目录 [_______________________] [选择目录]
                并发任务 [  ]   CPU 保护 [  %]   最低可用内存 [  MB]
系统与托盘      [ ] 登录后启动     [ ] 启动时最小化到托盘
                [ ] 关闭窗口时留在托盘      [保存设置] [导出诊断信息]
```

角色和连接配置沿用引导页的有效性检查。更换主机或角色影响当前任务时，先提示并确认，再按受管服务的退出顺序重配。执行限制沿用 Worker 配置，按角色显示工作目录、并发和工作站 CPU、内存阈值，展示内核实际生效语义。登录自启与最小化开关影响当前用户，系统托盘不可用时保留窗口入口。退出和关闭窗口是不同动作，配置为托盘驻留时，关闭窗口仍保持受管服务运行。

主机返回 `401` 或 `403` 后，顶部连接横幅提供「重新连接」，直接打开已选角色的连接表单，带入原主机地址和设备名称。需要填写新配对码或 Token。短时间内出现限频时仍保留入口。

「导出诊断信息」通过系统保存对话框生成 JSON。报告含版本、平台、当前模式、两份配置路径、节点统计、本机健康、运行环境与 Agent 检测、五种 MCP 客户端的接入检测，以及最近 100 条脱敏宿主日志。首次导出可补做运行环境检查。报告隐藏已知 Token、配对码及常见鉴权字段，省去任务内容、完整配置和外部程序的原始输出。

### 系统托盘

使用 `mygo.NewTray`。绿 `#1F6B48` 表示运行或连接正常，黄 `#9A5B13` 表示待确认 Watchdog 告警、连接中、部分设备掉线或本机桌面不可用，红 `#B83B2A` 表示全部暂停、连接失败或服务停止。已连接的管理视图有待确认告警时，托盘优先显示黄标和告警数量。点击图标打开窗口，右键提供以下六项。

1. 当前运行状态
2. 打开 Banyan
3. 全部暂停（已暂停时为「恢复全部」）
4. 暂停本机接单（已暂停时为「恢复本机接单」）
5. 添加设备
6. 退出 Banyan

暂无连接时禁用依赖 Hub 的操作。涉及活动任务时，菜单内的暂停和退出遵循窗口内相同的确认规则。

登录启动项统一传入 `--login --config <内核配置路径>`。Windows 写入 `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`，macOS 写入 `~/Library/LaunchAgents/io.banyan.desktop.plist`，Linux 写入 `$XDG_CONFIG_HOME/autostart/banyan.desktop`（默认 `~/.config/autostart/banyan.desktop`）。关闭登录自启后移除当前用户的启动项。

### 功能取舍与术语

状态摘要、添加设备和集群管理入口集中在「设备」。仓库同步由流水线、远程 Agent 和工作流按需发起，日志、变更、截图归属各自任务。插件管理、环境健康检查和客户端接入集中在「插件与接入」。

| 避免的术语 | 界面用语 |
| --- | --- |
| Hub 编排中枢 | 主机 |
| Worker 执行单元 | 副机（角色）／设备（列表） |
| 拓扑视图 | 设备 |
| 任务编排控制台 | 任务 |
| 启动执行链路 | 新建任务 |
| 智能调度 | 自动选择设备 |
| 全局熔断 | 全部暂停 |
| 生态接入／环境诊断 | 插件与接入／检查运行环境 |
| 终端召回 | 唤起窗口 |
| 产物追溯 | 查看日志／变更／截图 |

## 4. API 定义

### Hub REST 与 SSE

控制接口和 SSE 使用 `Authorization: Bearer <Admin Token>`，`GET /api/worker/self` 另接受 Worker Token。参见 [Hub 路由](../internal/hub/hub.go)、[任务与产物](../internal/hub/jobs.go)、[插件路由](../internal/hub/plugins.go)和 [协议类型](../internal/protocol/types.go)。

| 方法与路径 | 桌面用途 |
| --- | --- |
| `GET /api/status` | 获取全局暂停、节点、指标和任务统计 |
| `GET /api/worker/self` | 获取主机名称、全局暂停、Worker Token 绑定的 `node_id` 及该节点记录，尚未注册时 `node` 为 `null` |
| `GET /api/events` | 集群 SSE，通知设备、能力、任务、工作流、告警、线程及触发变更 |
| `GET /api/sessions` | 按更新时间降序列出会话，支持 `node_id`、`status`、`origin`、`offset`、`limit`（1–500），总数取 `X-Total-Count` |
| `GET /api/sessions/{id}` | 获取会话汇总及按提交时间降序排列的调用记录 |
| `POST /api/sessions/{id}/cancel` | 取消会话中尚未完成且尚未处于取消中的调用，返回已发起取消的记录 |
| `GET /api/jobs` | 调用列表，支持 `node_id`、`status`、`session_id`、`offset`、`limit`（1–500），总数取 `X-Total-Count` |
| `GET /api/jobs/{id}` | 当前任务记录和结果 |
| `GET /api/jobs/{id}/wait` | 等待任务终态，`timeout_sec` 默认为 30，允许 1–120；等待超时返回 `202` 和当前记录，达到终态返回 `200` |
| `GET /api/jobs/{id}/stream` | 选中任务的 SSE，接收 `status`、`log` 和 `done` |
| `POST /api/jobs/run` | 提交命令任务 |
| `POST /api/sync` | 建立仓库同步任务 |
| `POST /api/jobs/pipeline` | 提交流水线 |
| `POST /api/jobs/agent`、`POST /api/jobs/codex` | 提交远程 Agent，兼容远程 Codex 入口 |
| `POST /api/jobs/{id}/cancel` | 请求取消任务，读取返回记录更新状态 |
| `GET /api/workflows`、`POST /api/workflows` | 分页列出或提交工作流 |
| `GET /api/workflows/{id}`、`POST /api/workflows/{id}/cancel` | 查看工作流详情或请求取消 |
| `GET /api/watchdog`、`POST /api/watchdog/scan`、`POST /api/watchdog/alerts/{id}/ack` | 读取健康与告警、扫描、确认告警或干预任务 |
| `GET /api/router`、`GET /api/router/threads`、`POST /api/router/thread/state` | 获取路由状态与线程列表，或设置线程状态 |
| `GET /api/triggers`、`POST /api/triggers` | 查看触发历史或投递事件 |
| `GET /api/tokens`、`POST /api/tokens`、`DELETE /api/tokens/{nodeID}` | 列出、签发或轮换、吊销 Worker Token |
| `POST /api/kill-switch` | 用 `paused` 暂停或恢复；省略 `node_id` 操作全部设备，传入 `node_id` 操作单设备 |
| `POST /api/plugins/discover` | 查询节点上的插件工具与参数 |
| `POST /api/plugins/call` | 调用插件工具；可传 `Prefer: respond-async` 得到 `202` 与任务位置 |
| `GET /api/artifacts/{nodeID}/{artifactID}` | 按 `offset`（从 1 起）、`limit`（最多 200 行）、`grep` 读取日志或 Diff 切片 |
| `GET /api/artifacts/{nodeID}/{artifactID}/raw` | 获取原始图片字节及 MIME 类型，当前上限 16 MiB |

桌面提交带上 `X-Banyan-Origin: desktop` 和 `X-Banyan-Client: banyan-desktop`。桌面和网页的手动提交默认各自建立会话。MCP、CLI 和 API 按来源、连接标识（缺省时用客户端名）及相容工作区归组。没有工作区的调用可附到当前会话。会话仍有未结束调用或距最后活动不超过 20 分钟时可继续归组。显式 `X-Banyan-Session-Id` 或命令请求体 `session_id` 优先于自动归组，标题可由 `X-Banyan-Session-Title` 或命令请求体 `session_title` 覆盖。同一字段同时提供时请求头优先。历史记录用 `legacy-<job_id>` 聚合。会话归组和标题规则见 [Hub 会话实现](../internal/hub/sessions.go)。

管理连接建立后订阅 `/api/events`。事件按涉及的数据合并，在 75 毫秒内收集变更，再读取相关 REST 数据。选中未终态任务时另开 `/api/jobs/{id}/stream`，切换任务或断开连接时取消旧流。实时日志按序号去重，`done` 触发终态刷新。参见 [SSE 客户端](../desktop/internal/client/sse.go) 和 [状态与实时流](../desktop/internal/state/live.go)。

| 集群 SSE 状态 | 窗口可见 | 最小化或隐藏到托盘 |
| --- | --- | --- |
| 已在线，保留定期校准 | 30 秒 | 60 秒 |
| 未连接或已断线，轮询兜底 | 2 秒 | 10 秒 |

实时流连续 45 秒无数据时断开，重连从 1 秒开始指数退避，最长 15 秒。集群流断线时触发一次刷新，恢复后重新同步。显示窗口、切换视图、筛选或选择仍可立即刷新。会话模式继续跟踪选中会话，包括筛选页之外的选中项，全部调用模式跟踪未完成的选中调用。

任务在设备确认接单时记录 `started_at`。文本切片的 `next_offset` 指向下一条匹配记录的原始行号，`lines_clipped` 表示有行被截断。

HTTP 请求按操作设置超时。常规状态、任务列表、详情、取消和配对为 5 秒，命令提交为 15 秒，流水线及远程 Agent 提交为 120 秒，工作流提交为 60 秒，文本切片为 20 秒，原图为 35 秒。`401` 提示重新连接，`429` 提示稍后重试，`503` 提示设备离线。`400`、`409` 与 `502` 同时显示主机返回的错误详情。

### 角色配对与凭据

| 接口 | 请求 | 响应与边界 |
| --- | --- | --- |
| `POST /api/pair/create` | Admin Token，可传 `{"ttl_sec":180,"scope":"worker"}`。API 省略 `scope` 时为 `admin`，桌面默认发 `worker` 码 | `200` 返回 `code`、`expires_at` 和 `scope`。有效期默认 180 秒，传 `0` 也使用默认值，允许 30–600 秒。新码替换当前活动码 |
| `POST /api/pair/claim` | 可仅凭配对码调用，传 `code` 及所需的 `scope`，可为 `worker` 指定 `node_id`。携带 `Authorization` 时同时校验 Admin Token | `200` 返回 `token`、`hub_name`、`version` 和有效 `scope`，Worker Token 另返回绑定的 `node_id`。副机码请求 `admin` 返回 `403`，静态令牌节点签发冲突返回 `409` |

Worker 配对成功时签发单节点动态 Worker Token，省略 `node_id` 时由 Hub 分配。管理员码也可以按 `worker` 兑换；控制端按 `admin` 兑换时会签发可独立撤销的 `admin-<id>` 凭据（以 SHA-256 哈希落盘于 `tokens.json`，而非下发 Hub 的静态 Admin Token）。副机使用绑定节点权限访问 `/ws/worker` 和 `GET /api/worker/self`，后者可在注册前验证凭据。动态令牌以 SHA-256 哈希随元数据落盘，轮换或吊销后持旧令牌的设备立即断开。参见 [配对实现](../internal/hub/pair.go) 和 [节点令牌](../internal/hub/tokens.go)。

Hub 使用 `crypto/rand` 生成单个六位活动码并以恒定时间比较。错误、过期或已用的配对码返回 `401`。核销成功立即作废当前码。每来源 IP 第 5 次错误会锁定 60 秒并返回 `429`，全局累计第 10 次错误作废当前码。已有 IP 锁定持续到期，新发码和成功核销重置失败计数。反向代理部署需考虑多名客户端共享同一来源 IP。配对响应设置 `Cache-Control: no-store`。Hub 显示名称依次取 `node_name`、`node_id`、系统主机名和 `Banyan Hub`。

### 局域网发现增量

UDP/IPv4 默认端口为 `7789`。客户端用临时端口向 `255.255.255.255` 和活跃 IPv4 接口的定向广播地址发送同一 JSON 数据报。应答器校验魔数，向请求来源的 IP 与端口单播回复。示例中的 `http_port` 是 Hub 实际监听的 TCP 端口。

```json
{"magic":"banyan-discover-v1"}
```

```json
{"magic":"banyan-discover-v1","hub_name":"工作室","http_port":7788,"online_nodes":2,"version":"1.0.0","tls":true}
```

探测包与应答都不含 Token 或配对码。客户端使用响应来源 IP 和 `http_port` 组合地址，`tls: true` 时使用 `https://`，其余使用 `http://`。默认等待 2 秒，支持取消。连接时仍需核对设备名称和地址，使用 HTTPS 时还需正常校验证书。若证书仅覆盖 DNS 名称，可手动填写对应域名。UDP 端口占用仅记录告警，Hub 继续通过已配置的协议监听。广播受防火墙、访客网络、交换机和不同子网影响，手动地址是同一表单的备用入口。

### 桌面内部 Go Service 接口

| 包 | 实现 |
| --- | --- |
| [client](../desktop/internal/client/api.go) | `FetchSessions`、`GetSession`、`CancelSession` 访问会话列表、详情和取消入口。任务、产物、配对、连接状态及 SSH 使用同一 API 类型。实时流由 [sse.go](../desktop/internal/client/sse.go) 提供，工作流、Watchdog、路由及令牌管理由 [admin.go](../desktop/internal/client/admin.go) 提供。 |
| [host](../desktop/internal/host/runtime.go) | `Runtime` 托管本机 Hub 与 Worker。`UpdateSettings` 与 `ApplyPlugins` 先验证并保存配置，再重载正在运行的本机执行。 |
| [运行环境](../desktop/internal/host/doctor.go) 与 [MCP 接入](../desktop/internal/host/mcpsetup.go) | `ListLocalPlugins`、`CheckEnvironment`、`DetectMCPClients`、`InstallMCP` 与 `TestMCPConnection`。写入结果和连通性结果由界面分别展示。 |
| [state](../desktop/internal/state/store.go) | `AppStore` 管理连接、轮询和快照。[jobs.go](../desktop/internal/state/jobs.go) 处理任务与会话，[artifacts.go](../desktop/internal/state/artifacts.go) 处理异步产物读取，[settings.go](../desktop/internal/state/settings.go) 处理本机设置、体检与 MCP 接入。[cluster.go](../desktop/internal/state/cluster.go) 处理集群管理操作，[diagnostics.go](../desktop/internal/state/diagnostics.go) 负责日志缓冲和脱敏导出。 |

同一 Hub 的 REST 和 SSE 请求共享同一个支持自定义 CA 的传输层。REST 按请求设置超时，SSE 有独立的空闲超时和取消机制。配对核销发送公开请求，核销成功后由配置与运行服务持有 Token。

## 5. 数据模型

### `banyan.json`

桌面版默认将内核配置放在 `os.UserConfigDir()/Banyan/`（Windows `%APPDATA%\Banyan\`）。用 `--config` 指定已有 CLI 配置时，桌面偏好文件位于同一目录。Hub 配置包括 `listen_addr`、`data_dir`、`global_paused`、`tls_cert`、`tls_key`、`worker_tokens`、`watchdog` 和 `router`。Worker 配置包括 `hub_url`、`node_id`、`node_name`、调度角色、能力、执行限制、`plugins` 和 Agent 设置。`token` 保存当前角色使用的 Admin 或 Worker 凭据，`tls_ca` 保存自定义 CA 路径。保存使用 0600 模式创建临时文件，再替换目标文件。Windows 默认目录使用用户配置目录继承的权限。Token 输入使用掩码，日志与导出诊断隐藏 Token。参见 [内核配置](../internal/config/config.go)。

### `desktop.json`

文件与 `banyan.json` 位于同一用户目录，记录桌面角色、窗口、托盘及主题偏好。桌面角色为 `host`、`worker`、`control`，调度角色由 `config.Config.Role` 的 `workstation`、`runner`、`server` 指定。主机地址和凭据随 `banyan.json` 存储。

```go
type DesktopConfig struct {
    SchemaVersion   int          `json:"schema_version"`
    Mode            DesktopMode  `json:"mode"`
    Onboarded       bool         `json:"onboarded"`
    StartOnLogin    bool         `json:"start_on_login"`
    StartMinimized  bool         `json:"start_minimized"`
    CloseToTray     bool         `json:"close_to_tray"`
    LocalWorker     bool         `json:"local_worker"`
    Theme           ThemeMode    `json:"theme,omitempty"`
    Window          WindowBounds `json:"window"`
}
```

`local_worker` 记录是否在桌面进程托管本机执行。`theme` 的可选值为 `system`、`light`、`dark`，缺省值为 `system`。首次连接和受管服务启动成功后设置 `onboarded`。配置文件解析失败时展示出错路径，保留原文件并支持重试。

`window` 包含 `x`、`y`、`width`、`height` 和 `maximized`。坐标及尺寸采用 MyGo 的逻辑像素，最大化时记录还原后的普通窗口边界。旧配置仍使用版本 1，缺少边界时以 1160 × 760 在主屏居中。窗口最小为 900 × 620。窗口跨出已有工作区或原显示器断开时，将窗口移到主屏工作区并居中，必要时缩小到工作区范围。若工作区小于最小窗口，以工作区左上角为准保留可操作的标题栏。隐藏、关闭到托盘和退出时只写 `desktop.json`。Linux Wayland 下顶层窗口的最终位置由合成器决定。

### 内存态 `AppSnapshot`

`TaskViewMode` 默认为 `sessions`，也可设为 `jobs` 或 `workflows`。`Sessions`、`SessionsOffset`、`SessionsTotal`、`SessionsError` 和 `SessionFilter` 记录会话列表与筛选。`SelectedSessionID`、`SelectedSession` 和 `SelectedSessionError` 记录会话选择与读取结果。全部调用分页使用独立的筛选和分页字段。`SSEConnected` 控制轮询频率，`WorkerOnly` 控制受限视图。工作流、告警、路由和令牌状态由 `ClusterFeatures` 汇总。实现见 [AppSnapshot](../desktop/internal/state/store.go)。

`SelectedJobID` 和 `SelectedJob` 指向全部调用中的一条记录，或当前会话中用于查看 Diff、截图或执行明细的子调用。会话刷新会同步该子调用。切换会话或子调用会取消旧产物请求及任务流，清空 `Log`、`Diff`、`Image` 和 `LiveLog`。快照复制会话的设备列表、子调用及其嵌套字段，图片字节按需复制。连接 Token 由服务持有。

终态工作流记录由 Hub GC 按任务留存配置清理。Watchdog 在 `data_dir/watchdog/alerts.json` 保存告警及确认状态，Hub 启动时恢复这些记录。参见 [工作流留存](../internal/hub/workflows.go) 和 [Watchdog 告警存储](../internal/hub/watchdog.go)。

## 6. 目录结构

```text
.
├── go.mod                         # 根模块 banyan（CGO_ENABLED=0，少量纯 Go 依赖）
├── cmd/banyan/main.go             # CLI、Hub UDP 应答器生命周期
├── docs/
│   ├── brand-guidelines.md
│   └── client-design.md
├── assets/brand/design-tokens.json
├── internal/
│   ├── config/                    # 复用 banyan.json
│   ├── hub/
│   │   ├── hub.go                 # 路由、鉴权、调度与 GC
│   │   ├── pair.go                # 角色配对
│   │   ├── tokens.go              # 单节点凭据
│   │   ├── discover.go            # UDP 发现与 HTTPS 标识
│   │   ├── events.go              # SSE 集群事件
│   │   ├── workflows.go           # Relay、Fanout 与终态清理
│   │   ├── watchdog.go            # 任务健康、告警与持久化
│   │   └── router.go              # 常驻路由、线程与触发历史
│   ├── mcp/                       # 复用 stdio 服务
│   └── worker/                    # 复用执行与注册
├── desktop/
│   ├── go.mod                     # banyan/desktop，replace banyan => ..
│   ├── main.go                    # 分流桌面和 --mcp
│   ├── window.go                  # 原生窗口事件与边界恢复
│   ├── login*.go                  # 各平台登录启动项及测试
│   ├── assets/                    # 嵌入的应用和托盘图标
│   └── internal/
│       ├── host/                  # 双配置、窗口边界、本机服务、运行环境和接入配置
│       ├── client/
│       │   ├── api.go             # REST、TLS 与局域网发现
│       │   ├── sse.go             # 集群与任务实时流
│       │   └── admin.go           # 工作流、Watchdog、路由与令牌 API
│       ├── state/
│       │   ├── store.go           # 连接、轮询和快照
│       │   ├── jobs.go            # 任务与会话筛选、选择、提交和取消
│       │   ├── artifacts.go       # 日志、Diff 与图像产物
│       │   ├── settings.go        # 插件、体检、MCP 和设置
│       │   ├── live.go            # 实时事件、日志与重连
│       │   ├── cluster.go         # 工作流、Watchdog、路由与令牌状态
│       │   ├── ssh_hosts.go       # SSH 云主机操作
│       │   └── diagnostics.go     # 脱敏日志与诊断
│       ├── theme/                 # 浅色、深色色板和中文排版
│       └── ui/                    # MyGo 页面与托盘，含工作流、集群面板和 SSH 管理
└── scripts/
    ├── build-desktop.ps1
    └── build-desktop.sh
```

## 7. 边界状态与实施进度

| 场景 | 状态与处理 |
| --- | --- |
| UDP 无结果或端口占用 | 显示「未找到主机」，保留手动地址与重试，HTTP 服务继续运行。限定 HTTP 监听地址时以实际连通性为准 |
| 配对码过期、已用或被替换 | 提示「请在主机上生成新码」，保留地址；IP 锁定时提示稍后再试 |
| 已核销但连接中断或写盘失败 | 已收到的凭据可留在服务内存中重试验证或保存；未收到成功响应时重新发码 |
| 明文 HTTP 配对 | 适用于可信局域网；跨信任边界使用已配置的 HTTPS 入口。UDP 发现信息本身未经认证，主机地址由用户确认 |
| 私有 CA 或连接地址与证书不匹配 | 在连接表单选择 CA PEM，使用证书覆盖的主机名或 IP，连接验证成功后保存 |
| SSE 中断或主机版本缺少实时流 | 按窗口可见状态恢复 2 秒或 10 秒轮询，流在后台退避重连 |
| HTTP 未授权、主机断开或 Worker 掉线 | 显示最后更新时间、当前连接阶段和重连进度；暂时不可用的操作禁用，授权失败引导重新连接 |
| 锁屏、断开的远程会话、Session 0 | 显示内核报告的原因；图形任务由调度规则限制，用户解锁后等待心跳更新 |
| 角色切换、退出和并发修改 | 先展示受影响的活动任务；串行停止托管进程、修改配置和重连；保留失败前可用的配置 |
| 大量日志、Diff、图片或过期产物 | 异步分页、按需解码、限制内存，节点离线允许重试，文件清理后说明不可用原因 |
| DPI、CJK、输入法及不同 GPU 后端 | 先做 Windows 兼容性验证，覆盖高 DPI、字形回退、中文合成与换行、渲染设备重建和托盘恢复 |
| MCP 配置被占用或格式损坏 | 保留原件、提示路径及具体原因。可写时先备份再合并，测试失败时分别显示 stdio 启动或 Hub 连接结果 |

| 阶段 | 已实现范围 | 回归验收 |
| --- | --- | --- |
| Phase 1 · 前半 | 设计落盘；根内核配对、UDP/IPv4 发现及测试 | 根 `go test ./...` 通过、`CGO_ENABLED=0` 可静态构建，UDP 端口占用不影响 HTTP，Token 不进入状态或发现报文 |
| Phase 1 · 后半 | 独立 MyGo 子模块；Windows 引导三角色、节点首页、添加设备、托盘、用户态自启和 `--mcp`、单实例 | 两台设备可完成发现、核销、注册、暂停与恢复；手动地址可用；登录自启、托盘和 MCP 可并行，共享内核行为 |
| Phase 2 | 任务详情与产物、创建任务抽屉、插件体检和接入配置、执行设置 | 三类任务可发起及追踪，Diff、完整日志和截图原图可读，插件体检及两种 MCP 配置均可验证 |
| Phase 3 | 窗口边界持久化、换屏保护、托盘降频、凭据失效快捷重连、脱敏诊断、macOS/Linux 用户态登录自启、跨平台构建脚本 | 单测覆盖窗口边界、轮询切换、鉴权失败、脱敏及启动项生成、替换和移除。四个构建目标见下节 |
| 第三批 · 内核与桌面联动 | 原生 HTTPS 与自定义 CA、角色配对、SSE 与轮询兜底、多 Agent 与工作流、Watchdog 告警、路由与触发、节点令牌、SSH 云主机、五种 MCP 客户端和主题设置 | Hub 测试覆盖角色配对、工作流清理和告警恢复。桌面测试覆盖实时刷新、告警与托盘、工作流提交及受限副机视图 |
| 第三批 · CLI 运维 | `banyan token`、`banyan watchdog`、`banyan router`，以及 `doctor` 的 TLS、Watchdog 和 Router 配置检查 | 命令参数和示例见 [CLI 命令与运维管理](../README.md#cli-命令与运维管理) |
| 第三批 · 状态层整理 | 任务与会话、产物、设置分别由 `jobs.go`、`artifacts.go`、`settings.go` 承载 | `desktop/` 的 `go vet ./...` 和 `go test -count=1 ./...` 通过 |

## 8. 构建与验收

在仓库根目录运行 `./scripts/build-desktop.ps1 -Target all`（PowerShell）或 `bash scripts/build-desktop.sh all`。两个脚本进入 `desktop/` 并为每个目标设置 `CGO_ENABLED=0`。

| 目标 | 产物 | 链接参数 |
| --- | --- | --- |
| `windows/amd64` | `bin/banyan-desktop.exe` | `-s -w -H=windowsgui` |
| `darwin/arm64` | `bin/banyan-desktop-darwin-arm64` | `-s -w` |
| `darwin/amd64` | `bin/banyan-desktop-darwin-amd64` | `-s -w` |
| `linux/amd64` | `bin/banyan-desktop-linux-amd64` | `-s -w` |
| `linux/arm64` | `bin/banyan-desktop-linux-arm64` | `-s -w` |

已在 Windows 上用 Go 1.27.4 验证表中五个 `CGO_ENABLED=0 go build` 目标（发布管道覆盖全部五个目标）。

回归命令为在仓库根目录与 `desktop/` 各运行一次 `go test -count=1 ./...`。其中登录启动项的文件格式及读写测试可在 Windows 上运行。发布前在对应系统验证启动、托盘恢复、拔掉副屏、登录自启、保存诊断、中文输入和渲染。Linux 分别检查 X11 和 Wayland 会话的窗口与托盘行为。
