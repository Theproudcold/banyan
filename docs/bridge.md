# 跨网连接、设备邀请与维护

需要多区域切换时，请同时阅读[多区域中继部署](regions.md)。以下为单区域基本部署方式。

原有局域网和 SSH Stdio 配置可继续使用。使用安全邀请加入的设备在直连和中继上均验证 Hub 指纹。Hub 和 Worker 使用同一套任务、日志、产物及断线恢复协议。

## 首次部署

1. 在 Hub 机器上运行 `banyan identity --config banyan.json`，保存输出的 64 位十六进制公钥指纹。主机和 CLI 应使用同一个数据目录。相对的 `data_dir` 以进程工作目录为准。
2. 如需跨网，在双方可访问的服务器上部署 Bridge。只需要在中继服务器开放一个 TCP 端口。将下面的 `HUB_PIN` 替换为上一步的指纹。多个 Hub 可以用逗号分隔。
3. 配置 Hub 的 `bridge_addr` 后重启 Hub，在设备页检查“中继就绪”。局域网专用部署可以跳过第 2、3 步。
4. 用桌面客户端「设备 → 添加设备 → 安全邀请」或下方 CLI 命令签发邀请。通过可信渠道将链接或二维码交给受邀设备。

可用已有证书启动中继。

```sh
banyan bridge --listen :443 --allow-hub HUB_PIN \
  --tls-cert /certs/fullchain.pem --tls-key /certs/privkey.pem
```

也可使用 `banyan bridge --domain bridge.example.com --allow-hub HUB_PIN`。此模式接受 ACME 服务条款，使用 TLS-ALPN 自动申请证书。域名应解析到中继并允许直接访问 TCP 443，证书目录 `--cert-cache` 应持久化。Bridge 使用专用 TLS 流协议，不能通过普通 HTTP 反向代理转发。

在主机配置中写入 `"bridge_addr": "bridge.example.com:443"`，也可以使用命令行覆盖。

```sh
banyan hub --config banyan.json --bridge bridge.example.com:443
```

桌面端主机角色可以在高级设置填写地址。使用私有 CA 时，在两端分别配置可信的 `bridge_ca` 文件，或为 `hub` 和 `join` 提供 `--bridge-ca`。直连外层 HTTPS 仍使用 `tls_ca`。邀请不分发 CA 文件或私钥。

### Docker

从仓库根目录构建。容器以 UID 65532 运行，证书目录需允许相应用户读写。

```sh
docker build -f deploy/bridge.Dockerfile -t banyan-bridge .
docker run -d --name banyan-bridge --restart unless-stopped \
  -p 443:8443 -v banyan-bridge-certs:/data banyan-bridge \
  --domain bridge.example.com --allow-hub HUB_PIN
```

默认总连接上限 512、单来源 IP 64、每个 Hub 同时最多 32 个中继客户端。可用 `--max-connections`、`--per-ip`、`--per-hub` 调整。每个会话消耗两条外层连接，Hub 另保留两个待接入连接。一个控制端可能同时使用多个 HTTP 请求和事件流。上限应留出余量。

## 加入与权限

```sh
# 在主机签发。直连地址填写目标设备能够访问的 Hub 地址。
banyan invite --config banyan.json --scope worker \
  --direct http://192.168.1.50:7788 --ttl 180 --qr worker.png

# 在副机从二维码创建新的配置。已存在的配置不会被覆盖。
banyan join --qr worker.png --preset linux-server --out worker.json
banyan worker --config worker.json
```

省略 `--qr` 时，`invite` 在标准输出打印邀请，`join` 从标准输入读取一行。CLI 也支持 `win-runner` 与默认的 `workstation`。使用控制端邀请生成的配置可以交给 `banyan status --config control.json` 或 `banyan mcp --config control.json`。不要把邀请作为公开日志或命令行参数分享。

| 权限 | 操作范围 |
| --- | --- |
| worker | 以独立节点 ID 注册、接收任务、读取本机状态 |
| viewer | 查看集群、任务、日志、会话、工作流和 Watchdog 状态。无法管理令牌、读取任意文件或执行命令 |
| operator | 包含查看权。可通过 `/api/jobs/run` 在授权节点执行命令、取消该节点的任务。签发时必须指定 `--target NODE_ID` 或明确指定 `--target '*'` |
| admin | 完整管理权限，可签发邀请、管理设备、提交各类任务 |

操作员可执行任意命令，应按该节点的系统账户权限评估授权。查看权限可接触任务内容和日志。桌面端选择“副机”或“仅连接控制”，然后粘贴邀请链接或打开 PNG/JPEG 二维码图片。

- 邀请有效期 30 至 600 秒，默认 180 秒，每个 Hub 最多同时保留 64 个未使用邀请。成功兑换即失效，重启 Hub 也会使未使用的邀请失效。
- Hub 在 `tokens.json` 保存凭据摘要、角色、设备指纹和目标范围。可通过桌面端「节点令牌」面板、`banyan token` CLI 或现有令牌 API 逐台撤销。设备的 `device.ed25519` 位于本地数据目录，CLI 加入时默认使用输出配置名加 `.data` 的绝对路径。保护配置和私钥，丢失密钥后需重新邀请。
- 旧六位配对码仍供局域网兼容使用。新签发的管理端配对凭据可独立撤销，旧配对方式不绑定密钥。如以前已把主管理员密钥分发给控制端，迁移后应自行轮换该密钥。

## 链路与信任边界

安全邀请的接入端先尝试直连 `GET /api/link` 升级（配置中继时直连预算为 1.5 秒），若直连 250 ms 内未就绪或提前失败，则错峰并发竞速已配置的 Bridge 区域，取先完成内层 TLS 握手的连接并取消其余尝试。每次新建连接重新选择，已有会话不强制迁移。SSH 云主机继续使用各自配置的 stdio 或 direct 路径。

Bridge 在外层 TLS 连接上用 Ed25519 签名验证 Hub 对 TLS 会话导出值的持有证明，再按指纹匹配双向连接。设备与 Hub 在已配对的字节流中建立内层 TLS 1.3，设备固定 Hub 公钥，Hub 将设备公钥与独立凭据绑定。Bridge 可见地址、路由指纹、连接时长和流量大小，不接收业务令牌、命令或文件明文。中继不可用时不会降级到明文传输。管理 API 的独立直连访问仍应使用可信网络或 HTTPS。

## 维护与紧急停止

```sh
banyan maintenance --action drain --node runner-01
banyan status
banyan maintenance --action resume --node runner-01
```

省略 `--node` 对全局生效。也可向 `POST /api/maintenance` 发送 `{"action":"drain","node_id":"runner-01"}`。全局和单节点排空状态分别持久化在 `maintenance.json`，退出全局维护不会清除单节点设置。

- `drain` 停止接纳新任务，保留已接纳任务及其恢复流程。确认 `drained=true` 后再升级或关机。未完成任务仍会阻止排空。维护期间 Watchdog 抑制该节点的离线告警。
- `resume` 仅退出维护。原有暂停开关继续独立生效。
- `stop` 是紧急操作，暂停目标范围并向所有未完成任务发送取消请求。取消异步完成，离线设备需重连后接收取消。恢复接单使用原有暂停开关。

## 网络感知调度

硬约束优先，包括维护、暂停、能力、桌面保护及并发槽位。指定节点仍需满足约束。`least_loaded` 沿用负载评分。自动选择保留 CPU、内存、活跃任务数和工作站惩罚，并考虑以下成本。

- 心跳往返延迟、发送队列字节数、分块确认测得的双向速率、最近 10 分钟重连次数。GUI 任务提高延迟权重。没有样本时，局域网、直连、SSH、Bridge 分别按 80、20、10、5 MiB/s 估算。
- 以最近半小时的 Git HEAD 记录估算缓存命中，叠加未跟踪文件和工作区补丁字节数。缺少历史样本时以 8 MiB 估算仓库同步量。最终仍向选定节点探测 HEAD，避免错误跳过同步。
- 对相同任务类型，参考最近一小时成功任务的平滑耗时和返回量。至少两台合格设备各有三次样本时才比较耗时。API 调用方可以通过选择器的 `estimated_input_bytes` 和 `estimated_output_bytes` 给出传输量提示。
- `GET /api/status` 展示 `hub_pin`、`bridge_ready`、`global_drain` 及各节点的 `network`。其中 `to_worker_bps` 和 `to_hub_bps` 的单位均为字节每秒。链路与历史耗时数据只存在本次 Hub 进程内，估值用于排序。
