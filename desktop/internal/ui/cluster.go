package ui

import (
	"cmp"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"banyan/internal/hub"
	"banyan/internal/protocol"
	native "github.com/egoist/mygo/ui"
)

type clusterView struct {
	healthTab, healthLimit               int
	watchdogOpen, routerOpen, tokensOpen bool
	triggerOpen                          bool
	trigger                              triggerForm
	tokenNode, tokenError                string
	tokenPane                            codePane
}

func clusterDisabled(snap state.AppSnapshot) bool {
	return snap.WorkerOnly || snap.Connection != state.Connected || snap.Busy || snap.AdminBusy != ""
}

func clusterNotice(c *native.Context, snap state.AppSnapshot, area string) {
	notice := snap.AdminNotice[area]
	colors := good
	if notice.Error {
		colors = bad
	}
	banner(c, notice.Message, colors)
	if snap.AdminBusy == area {
		busyLine(c, "正在处理…")
	}
}

func (a *App) clusterDialogs(c *native.Context, snap state.AppSnapshot) {
	if snap.WorkerOnly {
		a.cluster = clusterView{}
		return
	}
	view := &a.cluster
	clusterDialog(c, "watchdog", "告警", &view.watchdogOpen, func() { a.watchdogPanel(c, snap) })
	clusterDialog(c, "router", "路由与触发", &view.routerOpen, func() { a.routerPanel(c, snap) })
	wasOpen := view.tokensOpen
	clusterDialog(c, "node-tokens", "节点令牌", &view.tokensOpen, func() { a.tokensPanel(c, snap) })
	if wasOpen && !view.tokensOpen {
		a.store.ClearIssuedToken()
		view.tokenPane = codePane{}
	}
}

func clusterDialog(c *native.Context, key, title string, open *bool, content func()) {
	modalDialog(c, key, open, func() {
		width, height := c.Size()
		native.Column(c).Width(min(660, width-64)).Gap(theme.Space3).Children(func() {
			subheading(c, title)
			native.Scroll(c).FillWidth().MaxHeight(min(620, max(160, height-220))).Children(func() {
				native.Column(c).FillWidth().Gap(theme.Space3).Padding(0, 8).Children(content)
			})
			native.Row(c).FillWidth().Justify(native.End).Children(func() {
				if secondary(c, "关闭", false) {
					*open = false
					c.Invalidate()
				}
			})
		})
	})
}

func watchdogKind(kind string) string {
	switch kind {
	case protocol.WatchdogStalled:
		return "长时间无输出"
	case protocol.WatchdogDispatchTimeout:
		return "派发超时"
	case protocol.WatchdogErrorLoop:
		return "错误反复出现"
	case protocol.WatchdogNodeOffline:
		return "执行设备离线"
	default:
		return kind
	}
}

func (a *App) watchdogPanel(c *native.Context, snap state.AppSnapshot) {
	disabled := clusterDisabled(snap)
	writeDisabled := disabled || !canManageCluster(snap)
	clusterNotice(c, snap, state.AdminWatchdog)
	banner(c, snap.WatchdogError, caution)
	status := snap.Watchdog
	native.Row(c).FillWidth().Gap(theme.Space2).AlignItems(native.Center).Wrap().Children(func() {
		if status != nil {
			label, colors := "自动扫描已关闭", neutral
			if status.Enabled {
				label, colors = "自动扫描已开启", good
			}
			statusPill(c, label, colors)
			muted(c, fmt.Sprintf("已扫描 %d 次", status.ScanCount)).Grow(1)
		}
		if primary(c, "立即扫描", writeDisabled) {
			a.store.ScanWatchdog()
		}
	})
	if status == nil {
		if snap.WatchdogError == "" {
			muted(c, "正在读取扫描状态…")
		}
		return
	}
	if !status.LastScanAt.IsZero() {
		muted(c, "上次扫描 "+status.LastScanAt.Local().Format("01-02 15:04:05"))
	}
	a.healthPanel(c, status.Health)
	active := make(map[string]bool, len(status.ActiveJobs))
	if len(status.ActiveJobs) > 0 {
		subheading(c, fmt.Sprintf("活跃任务（%d）", len(status.ActiveJobs)))
		for _, job := range status.ActiveJobs {
			active[job.JobID] = true
			insetRow(c.Key(job.JobID)).Wrap().Children(func() {
				native.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
					native.Row(c).Gap(theme.Space2).AlignItems(native.Center).Wrap().Children(func() {
						label, colors := jobStatus(job.Status)
						statusDot(c, label, colors)
						text(c, fmt.Sprintf("%s · %s", nodeName(snap, job.NodeID), activityTitle(job))).FontWeight(550).MaxLines(1)
					})
					muted(c, fmt.Sprintf("空闲 %d 秒 · 已输出 %s", job.IdleSec, bytesLabel(uint64(max(0, job.OutputBytes)))))
					if job.PortReady {
						muted(c, "服务端口可连接")
					} else if job.ProcessRunning {
						muted(c, fmt.Sprintf("进程运行中 · 静默阈值 %d 秒", job.StallTimeoutSec))
					}
					for _, anomaly := range job.Anomalies {
						muted(c, watchdogKind(anomaly)).TextColor(paletteOf(c).Amber)
					}
				})
				if secondary(c, "查看日志", disabled || !protocol.ValidJobID(job.JobID)) {
					a.deviceJobs(snap, job.NodeID, "", job.JobID)
				}
			})
		}
	}
	subheading(c, fmt.Sprintf("告警（%d 条未确认）", snap.UnackedAlerts))
	if len(status.Alerts) == 0 {
		emptyState(c, iconCheck, "一切正常", "当前没有待处理的运行告警", "", nil)
	}
	for _, alert := range status.Alerts {
		card(c.Key(alert.AlertID)).FillWidth().MinWidth(0).Gap(theme.Space2).Children(func() {
			native.Row(c).Gap(theme.Space2).AlignItems(native.Center).Wrap().Children(func() {
				subheading(c, watchdogKind(alert.Kind)).Grow(1)
				if !alert.ResolvedAt.IsZero() {
					badge(c, "已恢复", good)
				} else if alert.Acknowledged {
					badge(c, "已确认", neutral)
				} else {
					badge(c, "待确认", caution)
				}
			})
			muted(c, nodeName(snap, alert.NodeID)+" · "+alert.JobID).Selectable()
			if alert.Detail != "" {
				text(c, alert.Detail).Selectable()
			}
			if alert.SampleLine != "" {
				muted(c, alert.SampleLine).Font(theme.Mono).Selectable()
			}
			if alert.ReplacementJobID != "" {
				muted(c, "重试任务 "+alert.ReplacementJobID).Selectable()
			}
			native.Row(c).Gap(theme.Space2).Wrap().Children(func() {
				if secondary(c, "查看日志", disabled || !protocol.ValidJobID(alert.JobID)) {
					a.deviceJobs(snap, alert.NodeID, "", alert.JobID)
				}
				if alert.ResolvedAt.IsZero() && !alert.Acknowledged && secondary(c, "确认", writeDisabled) {
					a.store.AckWatchdogAlert(alert.AlertID, "ack")
				}
				if active[alert.JobID] && danger(c, "取消任务", writeDisabled) {
					a.confirm("取消任务", "将向执行设备发送取消请求。", "取消任务", func() {
						a.store.AckWatchdogAlert(alert.AlertID, protocol.WatchdogActionCancel)
					})
				}
				if alert.ReplacementJobID == "" && secondary(c, "重试任务", writeDisabled) {
					a.confirm("重试任务", "将停止原任务并尝试重新派发。", "重试任务", func() {
						a.store.AckWatchdogAlert(alert.AlertID, protocol.WatchdogActionRetry)
					})
				}
			})
		})
	}
}

type triggerForm struct {
	source, eventType, thread, notes string
	error                            string
}

func (f triggerForm) request() (protocol.TriggerEvent, error) {
	event := protocol.TriggerEvent{
		Source: strings.TrimSpace(f.source), EventType: strings.TrimSpace(f.eventType),
		ThreadRef: strings.TrimSpace(f.thread), Body: strings.TrimSpace(f.notes),
	}
	if event.Source == "" || event.EventType == "" {
		return event, errors.New("请填写来源与事件")
	}
	if utf8.RuneCountInString(event.ThreadRef) > 128 || strings.ContainsFunc(event.ThreadRef, unicode.IsControl) {
		return event, errors.New("线程标识最多 128 字符，且不能包含控制字符")
	}
	return event, nil
}

func (a *App) openRouter() {
	a.cluster.routerOpen = true
	if a.cluster.trigger.source == "" {
		a.cluster.trigger.source = protocol.TriggerCustom
	}
}

func triggerDecisionLabel(decision string) string {
	switch decision {
	case protocol.DecisionDispatched:
		return "已派发"
	case protocol.DecisionDirectRouted:
		return "已直达"
	case protocol.DecisionWorkflowStarted:
		return "已启动工作流"
	case protocol.DecisionDroppedFast, protocol.DecisionDroppedSlow:
		return "已过滤"
	case protocol.DecisionDeduped:
		return "已去重"
	case protocol.DecisionPaused:
		return "已暂停"
	case protocol.DecisionError:
		return "处理失败"
	default:
		return decision
	}
}

func (a *App) routerPanel(c *native.Context, snap state.AppSnapshot) {
	disabled := clusterDisabled(snap)
	clusterNotice(c, snap, state.AdminRouter)
	banner(c, snap.RouterError, caution)
	if status := snap.Router; status != nil {
		label, colors := "路由器已关闭", neutral
		if status.Enabled {
			label, colors = "路由器已启用", good
		}
		statusPill(c, label, colors)
		stats := status.Stats
		metaStrip(c,
			metaField{"规则与定时", fmt.Sprintf("%d 条规则 · %d 项定时", status.RuleCount, status.ScheduleCount)},
			metaField{"活跃线程", fmt.Sprintf("%d / %d", status.ActiveThreads, status.TotalThreads)},
			metaField{"触发与派发", fmt.Sprintf("%d 次触发 · %d 次派发", stats.TotalTriggers, stats.Dispatched)},
			metaField{"直达 / 过滤 / 去重", fmt.Sprintf("%d · %d · %d", stats.DirectRouted, stats.DroppedFast+stats.DroppedSlow, stats.Deduped)},
		)
	} else if snap.RouterError == "" {
		muted(c, "正在读取路由状态…")
	}

	form := &a.cluster.trigger
	native.Collapsible(c.Key("router-test-trigger"), "发送测试触发", &a.cluster.triggerOpen, func() {
		native.Column(c).FillWidth().Gap(theme.Space2).Padding(theme.Space2, 0).Children(func() {
			banner(c, form.error, caution)
			native.Row(c).FillWidth().Gap(theme.Space2).Wrap().Children(func() {
				native.Column(c).Grow(1).MinWidth(132).Children(func() { formText(c, "来源", &form.source, disabled) })
				native.Column(c).Grow(1).MinWidth(132).Children(func() { formText(c, "事件", &form.eventType, disabled) })
			})
			formText(c, "线程标识（可选）", &form.thread, disabled)
			formArea(c, "事件内容（可选）", &form.notes, 72, disabled)
			muted(c, "匹配规则后会派发真实任务。")
			if primary(c, "发送测试触发", disabled) {
				event, err := form.request()
				form.error = ""
				if err != nil {
					form.error = err.Error()
					c.Invalidate()
				} else {
					a.store.EmitTrigger(event)
				}
			}
			if reply := snap.TriggerReply; reply != nil {
				muted(c, "发送结果 · "+triggerDecisionLabel(reply.Decision)+" "+reply.Reason)
			}
		})
	}).FillWidth()
	subheading(c, "线程")
	if snap.Router != nil && len(snap.Threads) == 0 {
		muted(c, "暂无线程")
	}
	for _, thread := range snap.Threads {
		insetRow(c.Key(thread.ThreadRef)).Children(func() {
			native.Column(c).FillWidth().Gap(theme.Space1).Children(func() {
				native.Row(c).FillWidth().Gap(theme.Space2).AlignItems(native.Center).Wrap().Children(func() {
					text(c, thread.ThreadRef).Grow(1).MinWidth(0).Selectable()
					switch thread.Status {
					case protocol.ThreadActive:
						badge(c, "运行中", good)
						if secondary(c, "暂停", disabled) {
							a.store.SetRouterThreadState(thread.ThreadRef, protocol.ThreadPaused)
						}
					case protocol.ThreadPaused:
						badge(c, "已暂停", caution)
						if secondary(c, "恢复", disabled) {
							a.store.SetRouterThreadState(thread.ThreadRef, protocol.ThreadActive)
						}
					case protocol.ThreadClosed:
						badge(c, "已关闭", neutral)
					}
					if thread.Status != protocol.ThreadClosed && secondary(c, "关闭线程", disabled) {
						a.store.SetRouterThreadState(thread.ThreadRef, protocol.ThreadClosed)
					}
				})
				if thread.Rule != "" || thread.Repo != "" {
					muted(c, strings.TrimSpace(thread.Rule+" "+thread.Repo))
				}
			})
		})
	}
	subheading(c, "最近触发")
	if snap.Router != nil && len(snap.Triggers) == 0 {
		muted(c, "暂无触发记录")
	}
	for _, record := range snap.Triggers {
		insetRow(c.Key(record.TriggerID)).Children(func() {
			native.Column(c).FillWidth().Gap(theme.Space1).Children(func() {
				native.Row(c).FillWidth().Gap(theme.Space2).Wrap().Children(func() {
					text(c, record.Event.Source+" · "+record.Event.EventType).Grow(1)
					badge(c, triggerDecisionLabel(record.Decision), neutral)
				})
				if record.Reason != "" {
					muted(c, record.Reason).Selectable()
				}
			})
		})
	}
}

func (a *App) openNodeTokens() {
	view := &a.cluster
	view.tokensOpen, view.tokenNode, view.tokenError = true, "", ""
	a.store.ClearIssuedToken()
	a.store.RefreshTokens()
}

func validateTokenNode(raw string) (string, error) {
	node := strings.TrimSpace(raw)
	if node == "" || utf8.RuneCountInString(node) > 128 ||
		strings.ContainsFunc(raw, func(r rune) bool { return r == '/' || unicode.IsControl(r) }) {
		return "", errors.New("节点 ID 须为 1 到 128 个字符，且不能包含斜杠或控制字符")
	}
	return node, nil
}

func tokenInitCommand(address string, token hub.IssuedToken) string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	command := fmt.Sprintf("banyan init --preset linux-server --hub-url %s --node-id %s --token %s",
		quote(address), quote(token.NodeID), quote(token.Token))
	if strings.HasPrefix(address, "https://") {
		command += " --tls-ca \"${BANYAN_TLS_CA:-}\""
	}
	return command
}

func (a *App) tokensPanel(c *native.Context, snap state.AppSnapshot) {
	view, disabled := &a.cluster, clusterDisabled(snap)
	clusterNotice(c, snap, state.AdminTokens)
	banner(c, snap.TokensError, caution)
	banner(c, view.tokenError, caution)
	native.Row(c).FillWidth().Gap(theme.Space2).AlignItems(native.End).Children(func() {
		native.Box(c).Grow(1).MinWidth(0).Children(func() {
			formTextPlaceholder(c, "节点 ID", "例如 linux-build-01", &view.tokenNode, disabled)
		})
		if primary(c, "签发或轮换令牌", disabled) {
			id, err := validateTokenNode(view.tokenNode)
			view.tokenError = ""
			switch {
			case err != nil:
				view.tokenError = err.Error()
			default:
				source := ""
				for _, info := range snap.Tokens {
					if info.NodeID == id {
						source = info.Source
						break
					}
				}
				switch source {
				case "config":
					view.tokenError = "该节点的令牌由主机配置管理"
				case "store":
					a.confirm("轮换节点令牌", "旧令牌会立即失效，对应设备将断开连接。", "轮换令牌", func() { a.store.IssueToken(id) })
				default:
					a.store.IssueToken(id)
				}
			}
		}
	})
	if token := snap.IssuedToken; token != nil {
		p := paletteOf(c)
		native.Column(c.Key("issued-token-box")).FillWidth().Gap(theme.Space2).Padding(theme.Space3).
			Background(p.SageTint).Border(1, p.Sage).Radius(theme.Card).Children(func() {
			text(c, "请立即保存新令牌，关闭此弹窗后无法再次查看明文。").FontSize(13).FontWeight(550).TextColor(p.Trunk)
			a.codeBlock(c, &view.tokenPane, token.Token, codeBlockOptions{
				Key: "issued-token", Title: token.NodeID, Label: "节点令牌明文",
				CopyID: "node-token", CopyLabel: "复制 Token", CopyToast: "令牌已复制",
			})
			address := snap.HubURL
			if len(snap.Runtime.Addresses) > 0 {
				address = cmp.Or(snap.Runtime.Addresses[0], address)
			}
			native.Row(c).Gap(theme.Space2).Wrap().AlignItems(native.Center).Children(func() {
				if secondary(c, "复制初始化命令", address == "") {
					a.copyText(c, "node-token-init", tokenInitCommand(address, *token), "Linux 初始化命令已复制")
				}
				if strings.HasPrefix(address, "https://") {
					muted(c, "自定义 CA 请设置 BANYAN_TLS_CA").FontSize(12)
				}
			})
		})
	}
	subheading(c, "已配置令牌")
	if len(snap.Tokens) == 0 && snap.TokensError == "" {
		muted(c, "暂无节点令牌")
	}
	for _, token := range snap.Tokens {
		insetRow(c.Key(token.NodeID + "/" + token.Source)).Wrap().Children(func() {
			text(c, token.NodeID).Font(theme.Mono).FontSize(13).Grow(1).MinWidth(0).Selectable()
			if token.Source == "store" {
				role := token.Scope
				if role == "" {
					role = "动态签发"
				}
				badge(c, role, good)
				if token.Target != "" {
					muted(c, "限 "+token.Target)
				}
				if len(token.DevicePin) >= 12 {
					muted(c, token.DevicePin[:12]+"…").Font(theme.Mono).Selectable()
				}
				if !token.CreatedAt.IsZero() {
					muted(c, token.CreatedAt.Local().Format("01-02 15:04"))
				}
				if danger(c, "吊销", disabled) {
					a.confirm("吊销节点令牌", "令牌会立即失效，对应设备将断开连接。", "吊销令牌", func() {
						a.store.RevokeToken(token.NodeID)
					})
				}
			} else {
				badge(c, "静态配置", neutral)
			}
		})
	}
}
