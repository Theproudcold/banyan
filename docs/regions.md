# 多区域中继部署

Banyan Hub 可同时连接最多六个加密中继（Bridge）区域，用于设备跨网络接入与故障切换。单区域部署见[跨网连接、设备邀请和维护指南](bridge.md)。

## 一、部署多个区域

在主机执行 `banyan identity --config hub.json` 获取指纹。按[中继部署指南](bridge.md)在各区域分别启动 Bridge，各区域允许同一个 Hub 指纹。

```sh
banyan bridge --listen :8443 --allow-hub HUB_PIN \
  --tls-cert /certs/relay.pem --tls-key /certs/relay.key
```

在已有 Hub 配置中合并 `bridge_regions` 字段（仅展示新增字段）：

```json
{
  "bridge_regions": [
    {"name": "east", "addr": "east.example.com:8443", "priority": 0},
    {"name": "west", "addr": "west.example.com:8443", "priority": 1}
  ]
}
```

也可使用命令行覆盖：`banyan hub --regions "east=east.example.com:8443,west@1=west.example.com:8443"`。未填优先级时为 `0`。

## 二、设备端选路与兼容性

- Hub 并发向所有已配置区域注册，每个区域保留两条设备待接入链路。单区域连接限额需考虑这些预留连接。
- 新安全邀请携带区域列表及首选地址；旧客户端可继续使用首选地址。已加入的旧设备可在本机增加 `bridge_regions`，或重新签发邀请。现有 `bridge_addr` 若未包含在区域列表中，按名为 `default`、优先级 `0` 的区域处理。
- 最多 6 个区域，名称和地址均不可重复，优先级范围 `0～99`，数字小者优先。需要自签 CA 时，使用包含各区域信任根的本地 `bridge_ca` PEM 文件。
- 设备优先直连。配置中继后直连尝试预算为 1.5 秒；直连失败后，同优先级区域并发完成外层握手和 Hub 指纹验证。新版 Worker 先通过中转上线，再在后台执行[路径选择与切换](bridge.md#路径选择与切换)；启用打洞时 Bridge 需在同一端口额外放行 UDP。上一级全部失败时立即尝试下一级，仍在等待时每隔 350 毫秒增加下一级。区域连接总预算 8 秒，受调用方更短的超时限制。
- 只在获选连接上发送业务请求。既有会话不会为了换区主动中断。链路故障后，按现有重连、任务对账和断点续传规则恢复，详见[连接协议与故障恢复](worker-transport.md)。
- `banyan status` 返回 `bridge_regions`，包含区域名、地址、优先级、是否就绪、握手耗时和累计失败次数。`nodes[].network.region` 显示实际设备路径。
