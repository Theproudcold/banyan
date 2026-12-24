package ui

import (
	"fmt"

	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"banyan/internal/bridge"
	native "github.com/egoist/mygo/ui"
)

func diagnosticMessage(code string) string {
	switch code {
	case "probing":
		return "已连接中继，正在尝试局域网、IPv6 和打洞直连。"
	case "handover":
		return "直连切换未完成，正在使用中继，稍后自动重试。"
	case "no_relay":
		return "尚未配置中继，请先填写并保存 Bridge 地址。"
	case "disabled":
		return "连接的一端已关闭 NAT 自动打洞。"
	case "not_negotiated":
		return "本次连接没有启用打洞协商。请核对两端的版本和打洞开关。"
	case "relay_tls":
		return "无法建立中继 TLS 连接。请检查地址、TCP 端口和中继证书。"
	case "relay_unsupported":
		return "中继未提供打洞协商。请检查 Bridge 版本、启动选项和 UDP 监听状态。"
	case "relay_pair":
		return "中继未能配对。请确认主机在这个区域已注册，且指纹在允许列表中。"
	case "hub_tls":
		return "主机身份或加密握手验证失败。请核对主机指纹。"
	case "identity":
		return "无法加载本机身份。请检查设备数据目录。"
	case "old_hub":
		return "主机尚不支持网络诊断，请先升级主机。"
	case "unpaired":
		return "主机未识别设备公钥，请通过安全邀请重新配对。"
	case "udp_bind":
		return "本机无法创建 UDP 套接字，请检查网络接口。"
	case "udp_io":
		return "收发 UDP 探测包失败，请检查本机网络和防火墙。"
	case "udp_timeout":
		return "未收到中继的 UDP 映射应答。请检查两端的 UDP 访问，以及 TCP 和 UDP 是否从同一 IP 出口连接。"
	case "invalid_candidate":
		return "中继返回的对端地址不可用。请检查两端的 IP 协议版本和网络范围。"
	case "quic_timeout":
		return "已获得 UDP 映射，但对端 QUIC 握手超时。请检查两端之间的 UDP 通路。"
	case "quic_handshake":
		return "已获得 UDP 映射，但 QUIC 加密连接未能建立。"
	case "quic_stream":
		return "QUIC 已连接，但双向数据流未能建立。"
	case "session_binding":
		return "打洞会话验证失败，已放弃这条直连路径。"
	case "peer_failed":
		return "本机打洞成功，但对端未确认成功。"
	case "control":
		return "诊断连接中断，请重试。"
	default:
		return "未能确认打洞结果，请重新诊断。"
	}
}

func mappingLabel(d bridge.Diagnostic) string {
	switch d.MappingKind() {
	case "unchanged":
		return "未观察到地址转换"
	case "stable":
		return "两个目标的映射一致"
	case "varies":
		return "映射随目标变化"
	case "port_preserved":
		return "地址转换，端口保持"
	case "port_changed":
		return "端口已转换"
	default:
		return "观测不足"
	}
}

func (a *App) diagnostics(c *native.Context, snap state.AppSnapshot, f *networkForm) {
	configured := len(snap.Network.Regions) > 0
	dirty := f.changed(snap.Network)
	card(c.Key("network-diagnostics")).FillWidth().Children(func() {
		native.Row(c).FillWidth().Wrap().AlignItems(native.Center).Gap(theme.Space2).Children(func() {
			subheading(c, "网络诊断").Grow(1)
			if f.diagnosing {
				busyLine(c, "正在探测…")
			} else if !snap.DiagnosedAt.IsZero() {
				muted(c, "上次检测  "+snap.DiagnosedAt.Local().Format("15:04:05"))
			}
			if action(c, "运行诊断", iconNetwork, true, snap.Busy || snap.Submitting || !configured || dirty) {
				f.diagnosing = true
				a.store.DiagnoseNetwork(f.publicSTUN)
			}
		})
		if dirty {
			muted(c, "请先保存网络设置，再运行诊断。")
			return
		}
		if !configured {
			muted(c, "保存下方的 Bridge 地址后，可检测 UDP、NAT 映射和打洞。")
			return
		}
		native.Row(c).FillWidth().AlignItems(native.Center).Gap(theme.Space2).Children(func() {
			text(c, "公共 STUN 检测").FontWeight(550)
			native.Switch(c, &f.publicSTUN).Label("使用公共 STUN").Disabled(snap.Busy)
			muted(c, "可选 · 比较不同公网目标的映射").Grow(1).MinWidth(0)
		})
		if f.publicSTUN {
			muted(c, "运行时向 "+bridge.STUNCloudflare+" 和 "+bridge.STUNGoogle+" 发送探测包。服务器会看到出口 IP 和端口。")
		}
		if f.diagnosing || snap.DiagnosedAt.IsZero() {
			if snap.Prefs.Mode == host.Host {
				muted(c, "通过中继测试本机公网回环。两台设备间的打洞结果请在副机上检测。")
			} else {
				muted(c, "通过中继测试本机与主机的打洞能力，不影响当前连接。")
			}
			return
		}
		diagnosticResult(c, snap.Diagnostic)
		d := snap.Diagnostic
		if d.Trace != nil || d.PeerTrace != nil || len(d.STUN) > 0 {
			native.Collapsible(c, "打洞过程日志", &f.showTrace, func() { diagnosticLog(c, d) })
		}
	})
}

func diagnosticResult(c *native.Context, d bridge.Diagnostic) {
	subject := "本机与主机"
	if d.HubSelf {
		subject = "本机公网回环"
	}
	native.Row(c).FillWidth().Wrap().Gap(theme.Space2).AlignItems(native.Center).Children(func() {
		text(c, subject).FontWeight(550)
		if d.Failure == "" {
			if d.HubSelf {
				badge(c, "回环成功", good)
			} else {
				badge(c, "P2P 直连成功", good)
			}
		} else {
			badge(c, "未建立测试直连", caution)
		}
		muted(c, d.Address)
		if d.TLSMillis > 0 {
			muted(c, fmt.Sprintf("TLS %d ms", d.TLSMillis))
		}
	})
	if d.Failure != "" {
		banner(c, diagnosticMessage(d.Failure), caution)
		if d.PeerFailure != "" && d.PeerFailure != d.Failure {
			muted(c, "对端反馈  "+diagnosticMessage(d.PeerFailure))
		}
	}
	if d.Local.IsValid() {
		native.Row(c).FillWidth().Wrap().AlignItems(native.Center).Gap(theme.Space2).Children(func() {
			if d.UDP {
				badge(c, fmt.Sprintf("UDP 可达 · 映射耗时 %d ms", d.UDPMillis), good)
			} else {
				badge(c, "UDP 未确认", caution)
			}
			text(c, "NAT 类型  "+mappingLabel(d))
		})
		diagnosticAddress(c, "本机地址", d.Local.String())
		if d.Mapped.IsValid() {
			label := "公网映射"
			if d.Mapped.Addr().IsLoopback() || d.Mapped.Addr().IsPrivate() {
				label = "中继观测地址"
			}
			diagnosticAddress(c, label, d.Mapped.String())
			if d.OtherMapping.IsValid() {
				diagnosticAddress(c, "第二次观测", d.OtherMapping.String())
			} else if d.MappingKind() != "stable" && d.MappingKind() != "varies" && d.MappingKind() != "unchanged" {
				muted(c, "只有一个映射观测点，无法判断映射是否随目标变化。")
			}
		}
		if len(d.STUN) > 0 {
			for _, s := range d.STUN {
				if s.Mapped.IsValid() {
					muted(c, fmt.Sprintf("%s  ·  %s  ·  %d ms", s.Server, s.Mapped, s.Millis)).Selectable()
				} else {
					muted(c, s.Server+"  ·  "+stunFailure(s.Failure))
				}
			}
		}
		if d.Route.Interface != "" {
			diagnosticAddress(c, "出口网卡", d.Route.Interface)
		}
		if d.Route.Tunnel && d.Route.BenchmarkAddress {
			banner(c, "本次连接绑定了疑似 TUN 网卡，地址位于 198.18.0.0/15。建议对比关闭代理 TUN 前后的探测收发数。", caution)
		} else if d.Route.Tunnel || d.Route.BenchmarkAddress {
			banner(c, "本次连接使用了疑似隧道网卡或虚拟地址。可对比关闭代理 TUN 前后的结果，确认是否影响 UDP。", caution)
		} else if d.Route.OtherTunnel {
			muted(c, "其他隧道网卡处于启用状态，未检测到本次连接绑定在这些网卡上。")
		}
		if d.Trace != nil {
			text(c, "NAT 回环  ·  "+hairpinLabel(d.HairpinResult())).FontWeight(550)
		}
		if d.HubSelf {
			muted(c, "这是主机自测，不能代表副机的连接结果。")
		}
		if d.HairpinResult() == "both" && d.Failure == "quic_timeout" {
			muted(c, "双向小包已通过。请检查 QUIC、大包传输或链路丢包。")
		} else if d.SameExit && d.Failure == "quic_timeout" {
			muted(c, "两个端点使用同一出口，可能受 NAT 回环限制。可让副机换用手机热点后复测。")
		}
	}
}

func stunFailure(code string) string {
	switch code {
	case "dns":
		return "域名解析失败"
	case "non_public":
		return "解析到非公网地址，已跳过"
	case "write":
		return "发送失败"
	case "timeout":
		return "未收到有效应答"
	default:
		return "未完成检测"
	}
}

func hairpinLabel(kind string) string {
	switch kind {
	case "both":
		return "同出口双向 UDP 探测通过"
	case "inbound_only":
		return "仅本机收到对端探测包"
	case "outbound_only":
		return "仅对端收到本机探测包"
	case "no_reply":
		return "同出口两端都未收到探测包"
	case "different_exit":
		return "出口不同，无法判断回环能力"
	case "not_nat":
		return "未观察到可测试的公网转换"
	default:
		return "证据不足"
	}
}

func diagnosticLog(c *native.Context, d bridge.Diagnostic) {
	muted(c, fmt.Sprintf("测试总耗时 %d ms  ·  中继 TLS %d ms", d.TotalMillis, d.TLSMillis))
	for _, s := range d.STUN {
		muted(c, fmt.Sprintf("STUN  ·  %s  ·  发送 %d 次", s.Server, s.Sent))
	}
	peer := "主机"
	if d.HubSelf {
		peer = "本机另一端"
	}
	for _, side := range []struct {
		name string
		t    *bridge.PunchTrace
	}{{"本机", d.Trace}, {peer, d.PeerTrace}} {
		text(c, side.name).FontWeight(550)
		t := side.t
		if t == nil {
			muted(c, "未收到该端过程记录")
			continue
		}
		mapping := "未获映射"
		if t.MappingOK {
			mapping = "收到映射"
		}
		muted(c, fmt.Sprintf("中继登记  ·  发送 %d 次  ·  %s  ·  %d ms", t.DiscoverySent, mapping, t.DiscoveryMS))
		if t.ProbeMS > 0 {
			line := fmt.Sprintf("UDP 探测  ·  发送 %d 包  ·  收到 %d 包  ·  %d ms", t.Sent, t.Received, t.ProbeMS)
			if t.Received > 0 {
				line += fmt.Sprintf("  ·  首包 %d ms", t.FirstReceiveMS)
			}
			muted(c, line)
			if t.WriteErrors > 0 {
				muted(c, fmt.Sprintf("UDP 写入失败 %d 次", t.WriteErrors))
			}
			if t.SourceChanged {
				muted(c, "收到的探测包源地址与中继观测的映射不一致。")
			}
		}
		if t.QUICMS > 0 {
			outcome := "未通过"
			if t.QUICOK {
				outcome = "通过"
			}
			muted(c, fmt.Sprintf("QUIC 握手与会话验证  ·  %s  ·  %d ms", outcome, t.QUICMS))
		}
	}
}

func diagnosticAddress(c *native.Context, label, value string) {
	native.Row(c).FillWidth().Wrap().AlignItems(native.Center).Gap(theme.Space2).Children(func() {
		muted(c, label).Width(94)
		text(c, value).Font(theme.Mono).Selectable()
	})
}
