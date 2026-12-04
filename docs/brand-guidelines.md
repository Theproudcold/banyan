# Banyan 品牌设计规范

Banyan 是面向局域网的轻量 Go 调度内核。Hub 汇集调度状态，Worker 提供各自的计算资源、工作区和插件能力。榕树的树干和气根对应 Hub 与 Worker 的关系。树冠下的气根接入地面后成为新的支点，呼应多台机器共同承担构建、测试与自动化任务的「独木成林」意象。

- 中文 Slogan 为「独木成林。」
- 英文 Slogan 为「One trunk, many roots.」

## Logo 家族

| 资产 | 使用场景 | 最小显示尺寸 |
| --- | --- | --- |
| `banyan-mark.svg` | 默认徽标，用于暖白面板和浅色文档 | 32 × 32 px |
| `banyan-mark-dark.svg` | 用于深色界面的独立徽标 | 32 × 32 px |
| `banyan-logo-dark.svg` | GitHub 暗色主题、深色横幅 | 224 px 宽 |
| `banyan-logo-light.svg` | GitHub 亮色主题、浅色横幅 | 224 px 宽 |

徽标使用透明的 64 × 64 画布。三层圆润的树冠由贝塞尔曲线勾出云朵般的边缘，由外围森林绿过渡到内层鼠尾草绿。微弯的主干与左右垂落的拱形气根在 `y=55` 的圆端地平线上汇合。横向锁合标志（lockup）在徽标右侧放置小写粗体 `banyan`，字标下方保留英文副标。

按原始宽高比缩放，以徽标画布边长的八分之一（原尺寸 8 个单位）作为可见轮廓外的最小安全留白。浅色背景优先使用默认徽标，深色背景使用暗底适配版。图片背景上应选用明暗均匀且对比清晰的区域。

禁止拉伸、旋转、裁切树冠或气根，或单独重排横向标志的构成。禁止使用霓虹发光、外发光滤镜、电路板式折线和端点圆点，禁止把气根改造成电路走线。

## 暖白纸感与森林树冠（Sunlit Paper & Forest Canopy）

| 色名 | 色值 | 用途 |
| --- | --- | --- |
| Paper Canvas | `#F8F7F2` | 页面底色 |
| Linen Surface | `#FFFFFF` | 卡片底色、主要和危险操作的反白文字 |
| Warm Mist | `#F1EFE6` | 顶栏、输入框、代码与日志底色 |
| Soft Pebble | `#E9E6DA` | 次级按钮与进度槽底色 |
| Twig Line | `#DDD9CB` | 卡片边框与分隔线 |
| Deep Bark | `#1C241E` | 主文字、浅色 Logo 字标 |
| Moss Gray | `#5C695F` | 次要文字、浅色 Logo 副标 |
| Canopy Forest | `#1F6B48` | 外层树冠、气根、主按钮、焦点和成功文字 |
| Canopy Forest Hover | `#175538` | 主按钮悬停底色 |
| New Leaf | `#3A9D6B` | 中层树冠与进度填充 |
| Soft Sage | `#8FD1AE` | 内层树冠高光 |
| Sage Tint | `#E3F2EA` | 成功标签底色 |
| Trunk Green | `#184E36` | 主干、地平线 |
| Sunlit Ochre | `#9A5B13` · `#FDF3E3` | 警告文字及其浅色底，桌面提示使用同一文字色 |
| Terracotta | `#B83B2A` · `#FCECE9` · `#E5B4AC` | 暂停与错误的文字、浅底和边框 |
| Control Line | `#7D8373` | 可操作表单控件的边界 |

卡片使用 1 px Twig Line 边框与 `0 1px 2px rgba(28, 36, 30, 0.04)` 投影。状态保留清晰的文字标签，进度条同时显示数值，并以森林绿勾边增强填充与轨道的区分。

### 暗色背景兼容色

| 元素 | 色值 |
| --- | --- |
| 外层树冠与气根 | `#2E8B5C` |
| 中层树冠 | `#58BC88` |
| 内层树冠 | `#A7E2C2` |
| 主干与地平线 | `#8BD6B0` |
| 暗色 Logo 字标 | `#F4F3EE` |
| 暗色 Logo 副标 | `#A5B5AA` |

暗底配色用于透明徽标和 GitHub 暗色主题的横向标志。Web 控制台统一使用暖白纸感主题。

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
| [banyan-mark.svg](../assets/brand/banyan-mark.svg) | 默认暖白背景有机榕树徽标 |
| [banyan-mark-dark.svg](../assets/brand/banyan-mark-dark.svg) | 暗色背景有机榕树徽标 |
| [banyan-logo-dark.svg](../assets/brand/banyan-logo-dark.svg) | 暗色背景横向锁合标志 |
| [banyan-logo-light.svg](../assets/brand/banyan-logo-light.svg) | 亮色背景横向锁合标志 |
| [design-tokens.json](../assets/brand/design-tokens.json) | 供工具读取的 Design Tokens |
| [design-tokens.css](../assets/brand/design-tokens.css) | 与嵌入式 Web 面板同值的 CSS 变量 |
