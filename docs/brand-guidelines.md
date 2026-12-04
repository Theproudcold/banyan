# Banyan 品牌设计规范

Banyan 是面向局域网的轻量 Go 调度内核。Hub 汇集调度状态，Worker 提供各自的计算资源、工作区和插件能力。榕树的树干和气根对应 Hub 与 Worker 的关系。树冠下的气根接入地面后成为新的支点，呼应多台机器共同承担构建、测试与自动化任务的「独木成林」意象。

- 中文 Slogan 为「独木成林。」
- 英文 Slogan 为「One trunk, many roots.」

## Logo 家族

| 资产 | 使用场景 | 最小显示尺寸 |
| --- | --- | --- |
| `banyan-mark.svg` | 深色面板、集群身份标记 | 32 × 32 px |
| `banyan-mark-light.svg` | 浅色文档、浅色界面图标 | 32 × 32 px |
| `banyan-logo-dark.svg` | GitHub 暗色主题、深色横幅 | 224 px 宽 |
| `banyan-logo-light.svg` | GitHub 亮色主题、浅色横幅 | 224 px 宽 |

徽标使用透明的 64 × 64 画布。以 `(32, 34)` 为圆心，向上绘制半径为 24、16 和 8 的三层树冠。两侧水平枝架位于 `y=34`，范围为 `8–24` 和 `40–56`。五条气根以 `x=32` 为对称轴，分别落在 `(14, 48)`、`(20.5, 53.5)`、`(32, 57)`、`(43.5, 53.5)`、`(50, 48)`。横向锁合标志（lockup）在徽标右侧放置小写粗体 `banyan` 及细体英文副标。

以单个圆形节点的直径为 `1x`，从整枚标志可见轮廓向外保留至少 `2x` 的安全留白。按原始宽高比缩放。浅色背景使用深翠绿版本，深色背景使用薄荷绿版本。背景复杂时，选择有足够对比度的纯色区域。禁止拉伸、旋转、裁去树冠或气根、改变颜色顺序、描边加粗、添加阴影，或单独重排横向标志的文字和徽标。

## Graphite & Mint 色板

| 色名 | 色值 | 用途 |
| --- | --- | --- |
| Canopy Ink | `#111518` | 页面底色、亮色 Logo 字标 |
| Bark Surface | `#1A2024` | 卡片与面板底色 |
| Deep Slate | `#12171A` | 页眉、输入框、代码与日志底色 |
| Root Line | `#323E45` | 边框和分隔线 |
| Banyan Mint | `#A8EDCA` | 徽标渐变起点、焦点与主要操作 |
| Jade Canopy | `#34D399` | 徽标渐变终点 |
| Forest Core | `#142820` | 薄荷绿按钮文字 |
| Warm Amber | `#FFD497` | 警告文字 |
| Coral Alert | `#FFB5AA` | 错误和暂停等操作 |
| Mist White | `#F0F4F2` | 主要文字、暗色 Logo 字标 |
| Stone Muted | `#A6B6BA` | 次要文字、暗色 Logo 副标 |

浅色徽标的渐变从深翠绿 `#0F766E` 到翠绿 `#10B981`，浅色 Logo 的副标使用 `#475569`。面板辅助色包括浮起表面 `#232B30`、成功底色 `#213A33`、警告底色 `#3B3022` 和错误底色 `#402B2A`。状态同时使用文字与颜色。

## 字体与界面变量

Web 面板正文使用 `system-ui, "Segoe UI", sans-serif`，字号 `15px`，行高 `1.5`。命令、日志和标识符使用 `ui-monospace, "Cascadia Mono", monospace`。横向 Logo 使用系统无衬线字体，字标加粗，副标使用常规字重。

间距以 4 px 为基础，常用 4、8、12、16 和 20 px。卡片圆角为 12 px，表单控件为 7 px，代码区为 8 px，状态标签为 20 px，进度条为 6 px。更新 Design Tokens 时，同时维护 JSON、CSS 和 Web 面板内联的 `:root` 变量。

## CLI 与 MCP 命名

- 产品名用 `Banyan`，横向 Logo 的字标固定为小写 `banyan`。
- CLI、Go 模块和 MCP stdio 服务名均为 `banyan`。Windows 可执行文件为 `banyan.exe`，默认配置为 `banyan.json`，默认 Hub 数据目录为 `.banyan/`。
- MCP 客户端配置键分别为 `mcpServers.banyan` 和 `[mcp_servers.banyan]`，Worker 的插件客户端标识为 `banyan-worker`。
- 环境变量使用大写 `BANYAN_` 前缀，例如 `BANYAN_HUB_URL` 与 `BANYAN_TOKEN`。任务分支使用 `banyan/` 前缀。

## 资产目录

| 文件 | 内容 |
| --- | --- |
| [banyan-emblem.jpg](../assets/brand/banyan-emblem.jpg) | 高分辨率品牌徽章图 |
| [banyan-social-preview.jpg](../assets/brand/banyan-social-preview.jpg) | 高分辨率社交预览横幅 |
| [banyan-mark.svg](../assets/brand/banyan-mark.svg) | 薄荷绿独立徽标 |
| [banyan-mark-light.svg](../assets/brand/banyan-mark-light.svg) | 深翠绿独立徽标 |
| [banyan-logo-dark.svg](../assets/brand/banyan-logo-dark.svg) | 暗色背景横向锁合标志 |
| [banyan-logo-light.svg](../assets/brand/banyan-logo-light.svg) | 亮色背景横向锁合标志 |
| [design-tokens.json](../assets/brand/design-tokens.json) | 供工具读取的 Design Tokens |
| [design-tokens.css](../assets/brand/design-tokens.css) | 与嵌入式 Web 面板同值的 CSS 变量 |
