# 手机控制与多区域部署

Banyan 在 Hub 内置手机 Web 应用，入口为 `/mobile/`。手机可在 iOS 或 Android 浏览器中打开，也可以添加到主屏幕。仅需局域网手机控制时直接使用 Hub HTTPS。跨网络时可在 Bridge 上为手机单独开放一个 TCP 端口。只需要多区域调度时可以不启用手机入口。

## 一、最短接入流程

1. 配置手机浏览器信任的 HTTPS 证书。将 `mobile_url` 设置为手机实际访问的 HTTPS 源，只填协议、主机和可选端口。默认关闭，不接受 HTTP 地址、路径和查询参数。
2. 重启 Hub，通过桌面端「设备 → 添加设备 → 安全邀请」选择手机权限，或在 Web 面板的「节点令牌 → 创建安全邀请」选择手机浏览器。也可使用 CLI。
3. 用手机系统相机扫码，核对地址，点击「连接」。若需添加到主屏幕，建议先打开 `https://phone.example.com/mobile/`，添加后在主屏幕应用内粘贴完整邀请链接，避免浏览器和独立应用的 Cookie 隔离导致重复配对。

```mermaid
flowchart LR
  A[生成手机邀请] --> B[扫码或粘贴链接]
  B --> C[确认连接]
  C --> D[查看设备与任务]
  D --> E[查看实时日志]
  D --> F[按权限派发或取消]
  D --> G[查看告警与维护状态]
  C -->|过期或已使用| H[重新获取邀请]
  D -->|已撤销或过期| H
  H --> A
```

### 局域网或 VPN

直接使用 Hub HTTPS 时，证书需覆盖手机访问的域名。此模式与原有面板共用监听端口。避免直接将整个管理端口暴露到公网。

```sh
banyan hub --config hub.json --listen :7788 \
  --tls-cert /certs/fullchain.pem --tls-key /certs/privkey.pem \
  --mobile-url https://hub.example.com:7788
```

CLI 连接管理端需在 `hub.json` 中设置可达且证书名称匹配的 `hub_url`。命令行参数覆盖本次启动，不改写配置文件。

### 跨网络和多区域

在主机执行 `banyan identity --config hub.json` 获取指纹。按[中继部署指南](bridge.md)分别部署多个区域，各区域允许同一个 Hub 指纹。以下示例中，Bridge 对设备使用 TCP 8443，对手机使用独立的 TCP 443。两个入口的证书和域名用途不同。

```sh
banyan bridge --listen :8443 --allow-hub HUB_PIN \
  --tls-cert /certs/relay.pem --tls-key /certs/relay.key \
  --mobile-listen :443 --mobile-hub HUB_PIN
```

- `relay.pem` 对应当前区域中继域名，例如 `east.example.com`。此例的 443 端口由手机入口使用，区域中继使用已有证书。单个手机监听端口只绑定一个已授权 Hub。
- `phone.example.com` 的证书和私钥保留在 Hub。Bridge 仅转发手机 TLS 字节流。手机端口不能访问桌面管理面板、常规 API 或 Worker 注册接口。
- 如使用 Docker，映射 `-p 8443:8443 -p 443:9443`，启动参数改为 `--mobile-listen :9443`。仅将区域中继的证书挂载到容器。
- 仅需要设备跨区时省略两个手机参数，并移除下面的三个 `mobile_*` 字段。

在已有 Hub 配置中合并以下字段。此处仅展示新增字段。

```json
{
  "bridge_regions": [
    {"name": "east", "addr": "east.example.com:8443", "priority": 0},
    {"name": "west", "addr": "west.example.com:8443", "priority": 1}
  ],
  "mobile_url": "https://phone.example.com",
  "mobile_cert": "/certs/phone-fullchain.pem",
  "mobile_key": "/certs/phone-private.pem"
}
```

也可使用 `hub --regions "east=east.example.com:8443,west@1=west.example.com:8443"`。未填优先级时为 0。手机证书参数对应 `--mobile-cert` 和 `--mobile-key`。未提供独立的手机证书时使用 Hub 的 TLS 证书。若只设置手机证书，原有 Hub 监听地址仍按其独立的 TLS 配置运行，建议限制在受信网络内。

**手机跨区使用同一个 HTTPS 域名**。将该域名通过具备健康检查的 DNS 或四层负载均衡指向各区域手机端口。可对 `GET /mobile/manifest.webmanifest` 做端到端 HTTPS 检查。浏览器依赖该域名的可达性，设备协议的区域竞速不会替手机修改 DNS。切换到不同域名需要重新配对。

## 二、邀请与授权

```sh
banyan invite --config hub.json --mobile --qr phone.png
banyan invite --config hub.json --mobile --scope operator --target runner-01
banyan invite --config hub.json --mobile --scope admin --ttl 120
```

邀请默认 180 秒内一次有效，可设 30～600 秒。链接片段或二维码包含一次性秘密，请通过可信渠道分享。手机配对可独立吊销，不需要向手机输入管理员 Token。

| 角色 | 允许的手机操作 | 有效期 |
| --- | --- | --- |
| viewer，默认 | 查看设备、任务、实时日志、告警与中继状态 | 24 小时 |
| operator | 增加在授权设备上执行 Shell 命令及取消该节点任务，必须指定节点 ID 或明确授权 `*` | 24 小时 |
| admin | 增加节点及全局暂停、排空、恢复、紧急停止、告警确认 | 8 小时 |

命令使用目标设备的系统账户权限，日志与摘要可能包含敏感信息。手机 API 不提供签发凭据、SSH 配置、节点配置或任意文件访问接口。任务列表和日志状态帧不传递命令参数、环境变量、标准输入或补丁正文。

- 在手机「管理」退出并撤销授权，或从主机的节点令牌面板按 `phone-…` 标识吊销。吊销同时中断已打开的事件流。
- 浏览器使用 Secure、HttpOnly、SameSite=Strict 的主机 Cookie。Hub 保存凭据摘要和过期时间，并校验同源写入请求。手机 Cookie 和普通 Bearer 令牌不可互换。
- 主屏幕应用只缓存静态资源。断网时不排队执行命令。若提交后连接中断，先从任务记录核对结果，再决定是否重试。

## 三、设备端选路和兼容性

- Hub 并发向所有已配置区域注册。每个区域保留两条设备待接入链路，启用手机时另有两条。单区域连接限额需考虑这些预留连接。
- 新安全邀请携带区域列表及首选地址。旧客户端可继续使用首选地址。已经加入的旧设备可在本机增加 `bridge_regions`，或重新签发邀请。现有 `bridge_addr` 若未包含在区域列表中，按名为 `default` 的优先级 0 区域处理。
- 最多 6 个区域，名称和地址均不可重复。优先级范围 0～99，数字小者优先。需要自签 CA 时，使用包含各区域信任根的本地 `bridge_ca` PEM 文件。
- 设备优先直连。配置中继后直连尝试预算为 1.5 秒。直连失败后，同优先级区域并发完成外层握手和 Hub 指纹验证。上一级全部失败时立即尝试下一级，仍在等待时每隔 350 毫秒增加下一级。区域连接总预算 8 秒，受调用方更短的超时限制。
- 只在获选连接上发送业务请求。既有会话不会为了换区主动中断。链路故障后，按现有重连、任务对账和断点续传规则恢复。正常运行的副机进程可在切换区域时继续执行任务。进程重启和有外部副作用的命令仍需遵守[恢复边界](worker-transport.md)。
- `banyan status` 返回 `bridge_regions`，包括区域名、地址、优先级、是否有设备或手机待接入连接、握手耗时和累计失败次数。`nodes[].network.region` 显示实际设备路径。手机「管理」显示本次访问经过的区域。

## 四、界面验收路径

| 场景 | 原有路径 | 手机入口 |
| --- | --- | --- |
| 新手机接入 | 手工复制主机地址和访问凭据 | 扫码、确认连接 |
| 排查设备 | 分别打开状态及任务页并设置过滤 | 点设备上的「查看任务」自动过滤 |
| 查看任务 | 打开宽屏详情，再选择日志页 | 点任务直接查看状态和实时日志 |
| 恢复异常 | 重新配置连接或重复提交 | 只重试读取，授权失效时回到邀请入口 |

主界面仅保留设备、任务、告警和管理四项。令牌管理和 SSH 等功能留在主机端，避免在手机上增加多余的授权与敏感配置入口。
