package ui

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"banyan/internal/protocol"
	native "github.com/egoist/mygo/ui"
)

const (
	overviewTab = iota
	sessionDiffTab
	sessionImagesTab
	executionTab
)

func sessionSource(session protocol.SessionSummary) string {
	switch session.Origin {
	case protocol.OriginDesktop:
		return "手动"
	case protocol.OriginWeb:
		return "网页"
	case protocol.OriginMCP:
		return cmp.Or(session.ClientName, "MCP")
	case protocol.OriginCLI:
		return cmp.Or(session.ClientName, "命令行")
	case protocol.OriginAPI:
		return cmp.Or(session.ClientName, "API")
	default:
		return cmp.Or(session.ClientName, "历史任务")
	}
}

func sessionTitle(session protocol.SessionSummary) string {
	title := session.Title
	if !session.Explicit && session.ClientName != "" {
		title = strings.TrimPrefix(title, session.ClientName+" · ")
	}
	if !session.Explicit && session.LatestKind != "" {
		kind := jobKind(session.LatestKind)
		if title == session.LatestKind {
			return kind
		}
		if rest, ok := strings.CutPrefix(title, session.LatestKind+" · "); ok {
			return kind + " · " + rest
		}
		if name, ok := strings.CutSuffix(title, " · "+session.LatestKind); ok {
			return name + " · " + kind
		}
	}
	return cmp.Or(title, jobTitle(session.LatestKind, session.LatestCommand))
}

func taskTime(t time.Time, format string) string {
	if t.IsZero() {
		return "—"
	}
	return t.Local().Format(format)
}

func (a *App) sessionList(c *native.Context, snap state.AppSnapshot, scroll bool) {
	sessions := snap.Sessions
	query := strings.ToLower(strings.TrimSpace(a.tasks.query))
	if query != "" {
		sessions = nil
		for _, session := range snap.Sessions {
			devices := make([]string, 0, len(session.NodeIDs)*2)
			for _, id := range session.NodeIDs {
				devices = append(devices, id, nodeName(snap, id))
			}
			fields := append([]string{sessionTitle(session), session.LatestCommand}, devices...)
			if strings.Contains(strings.ToLower(strings.Join(fields, "\n")), query) {
				sessions = append(sessions, session)
			}
		}
	}
	taskListRows(c, snap.SessionFilter, scroll, func() {
		if len(sessions) == 0 {
			switch {
			case snap.Connection == state.Connecting:
				busyLine(c, "正在连接主机…")
			case snap.SessionsTotal > snap.SessionsOffset && snap.SessionsError == "" && snap.Connection == state.Connected:
				busyLine(c, "正在读取会话…")
			case query != "" || snap.SessionFilter.NodeID != "" || snap.SessionFilter.Status != "":
				emptyState(c, iconSearch, "没有符合条件的会话", "试试其他关键词或调整筛选条件", "清除筛选", func() {
					a.tasks.query = ""
					a.tasks.narrowDetail = false
					a.store.FilterSessions("", "")
					c.Invalidate()
				})
			default:
				emptyState(c, iconTask, "还没有会话记录", "点击「新建任务」或通过 AI 客户端提交任务", "", nil)
			}
			return
		}
		entries := make([]native.Element, 0, len(sessions))
		focus := -1
		for i, session := range sessions {
			title := sessionTitle(session)
			label, colors := sessionOutcome(session)
			selected := session.SessionID == snap.SelectedSessionID
			entry := taskListEntry(c.Key(session.SessionID), title+"，"+label, selected)
			entry.Children(func() {
				native.Column(c).Grow(1).MinWidth(0).Children(func() {
					native.Row(c).Gap(5).AlignItems(native.Center).Children(func() {
						native.Text(c, title).TextColor(rowTitleColor(c, selected)).
							FontSize(theme.Small).FontWeight(650).Grow(1).MinWidth(0).MaxLines(1)
						statusDot(c, label, colors)
					})
					meta := fmt.Sprintf("%s · %d 次调用 · %s", sessionSource(session), session.JobCount, taskTime(session.UpdatedAt, "01-02 15:04"))
					if session.Status == protocol.Succeeded {
						if total := session.NonZeroCount + session.RemoteErrorCount; total > 0 {
							if session.RemoteErrorCount > 0 {
								meta += fmt.Sprintf(" · 含 %d 次远端异常", total)
							} else {
								meta += fmt.Sprintf(" · 含 %d 次非 0 退出", session.NonZeroCount)
							}
						}
					}
					muted(c, meta).MaxLines(1)
					var artifacts []string
					if session.DiffCount > 0 {
						artifacts = append(artifacts, fmt.Sprintf("%d 份变更", session.DiffCount))
					}
					if session.ImageCount > 0 {
						artifacts = append(artifacts, fmt.Sprintf("%d 张截图", session.ImageCount))
					}
					if len(artifacts) > 0 {
						muted(c, strings.Join(artifacts, " · ")).MaxLines(1)
					}
				})
			})
			entries = append(entries, entry)
			if entry.Shortcut(0, native.KeyUp) {
				focus = max(0, i-1)
			}
			if entry.Shortcut(0, native.KeyDown) {
				focus = min(len(sessions)-1, i+1)
			}
			if entry.Clicked() {
				a.tasks.narrowDetail = true
				a.store.SelectSession(session.SessionID)
				c.Invalidate()
			}
		}
		if focus >= 0 {
			entries[focus].Focus()
			a.store.SelectSession(sessions[focus].SessionID)
			c.Invalidate()
		}
	})
	taskPager(c, snap.SessionsOffset, snap.SessionsTotal, state.SessionsPerPage, snap.Connection == state.Connected, a.store.SessionPage)
}

func canStopCall(job protocol.JobRecord) bool {
	return !job.Terminal() && job.Status != protocol.Cancelling
}

func (a *App) sessionDetail(c *native.Context, snap state.AppSnapshot) {
	card(c.Key(snap.SelectedSessionID)).FillWidth().MinWidth(0).Gap(theme.Space2).Children(func() {
		session := snap.SelectedSession
		banner(c, snap.SelectedSessionError, caution)
		if session == nil {
			switch {
			case snap.SelectedSessionID == "":
				emptyState(c, iconTask, "选择一个会话", "按会话查看调用明细、变更 Diff 与截图", "", nil)
			case snap.SelectedSessionError == "":
				busyLine(c, "正在读取会话…")
			}
			return
		}
		label, colors := sessionOutcome(session.SessionSummary)
		native.Row(c).Gap(theme.Space2).Wrap().AlignItems(native.Center).Children(func() {
			subheading(c, sessionTitle(session.SessionSummary)).Grow(1).MinWidth(0)
			statusPill(c, label, colors)
			if slices.ContainsFunc(session.Jobs, canStopCall) && canManageCluster(snap) &&
				danger(c, "停止会话", snap.Busy || snap.Connection != state.Connected) {
				a.confirm("停止会话", "将取消会话中仍在进行的调用。", "停止会话", func() { a.store.CancelSession(session.SessionID) })
			}
		})
		devices := make([]string, 0, len(session.NodeIDs))
		for _, id := range session.NodeIDs {
			devices = append(devices, nodeName(snap, id))
		}
		subtitle := []string{sessionSource(session.SessionSummary)}
		if len(devices) > 0 {
			subtitle = append(subtitle, strings.Join(devices, "、"))
		}
		if session.Workspace != "" {
			subtitle = append(subtitle, "工作区 "+session.Workspace)
		}
		muted(c, strings.Join(subtitle, " · ")).Selectable()
		smoothTabs(c, "session-tabs", &a.tasks.sessionTab, "概览",
			countedTab("变更 Diff", session.DiffCount), countedTab("截图原图", session.ImageCount),
			fmt.Sprintf("执行明细 (%d)", session.JobCount)).FillWidth()
		native.Column(c.Key(a.tasks.sessionTab)).FillWidth().MinWidth(0).Gap(theme.Space2).Transition(tabContentTransition).Children(func() {
			switch a.tasks.sessionTab {
			case sessionDiffTab:
				a.sessionDiff(c, snap, session.Jobs)
			case sessionImagesTab:
				a.sessionImages(c, snap, session.Jobs)
			case executionTab:
				a.sessionExecution(c, snap, session.Jobs)
			default:
				a.sessionOverview(c, snap, session)
			}
		})
	})
}

func countedTab(label string, count int) string {
	if count > 0 {
		return fmt.Sprintf("%s (%d)", label, count)
	}
	return label
}

func sessionCallTitle(job protocol.JobRecord) string {
	if job.Request.Kind == protocol.RemoteAgent {
		return remoteAgentTitle(job.Agent, job.Model)
	}
	return cmp.Or(state.JobCommandSummary(job), jobTitle(job.Request.Kind, job.Request.Command))
}

func (a *App) sessionOverview(c *native.Context, snap state.AppSnapshot, session *protocol.SessionDetail) {
	const dateTime = "2006-01-02 15:04:05"
	endLabel := "结束时间"
	if session.ActiveCount > 0 {
		endLabel = "最近更新"
	}
	running, deliveryFailed, remoteFailed := 0, 0, 0
	for _, job := range session.Jobs {
		if job.Status == protocol.Running || job.Status == protocol.Dispatched {
			running++
		}
		switch job.NormalizedFailureKind() {
		case protocol.FailureTransport:
			deliveryFailed++
		case protocol.FailureTimeout, protocol.FailureExecError, protocol.FailureExitCode:
			remoteFailed++
		}
	}
	if len(session.Jobs) == 0 {
		deliveryFailed = session.DeliveryFailedCount
		remoteFailed = session.NonZeroCount + session.RemoteErrorCount
	}
	stats := []string{fmt.Sprintf("%d 次调用", session.JobCount)}
	if running > 0 {
		stats = append(stats, fmt.Sprintf("%d 运行中", running))
	}
	if deliveryFailed > 0 {
		stats = append(stats, fmt.Sprintf("%d 链路中断", deliveryFailed))
	}
	if remoteFailed > 0 {
		stats = append(stats, fmt.Sprintf("%d 远端异常", remoteFailed))
	}
	metaStrip(c,
		metaField{"开始时间", taskTime(session.CreatedAt, dateTime)},
		metaField{endLabel, taskTime(session.UpdatedAt, dateTime)},
		metaField{"调用统计", strings.Join(stats, " · ")},
		metaField{"输出与节省", fmt.Sprintf("%s · 节省 %s", bytesLabel(session.TotalRawBytes), bytesLabel(session.TotalSavedBytes))},
	)
	for _, job := range session.Jobs {
		if job.Status == protocol.Running || job.Status == protocol.Dispatched {
			label, colors := jobStatus(job.Status)
			banner(c.Key(job.JobID), label+" · "+nodeName(snap, job.NodeID)+" · "+sessionCallTitle(job), colors)
		}
	}
	if deliveryFailed > 0 {
		subheading(c, "链路中断")
		native.Column(c).FillWidth().MinWidth(0).Gap(theme.Space2).Padding(theme.Space2).
			Background(paletteOf(c).RedSurface).Radius(theme.Control).Children(func() {
			for _, job := range session.Jobs {
				if !job.TransportFailed() {
					continue
				}
				native.Column(c.Key(job.JobID)).FillWidth().Gap(theme.Space1).Children(func() {
					native.Row(c).Gap(theme.Space2).Wrap().AlignItems(native.Center).Children(func() {
						text(c, sessionCallTitle(job)+" · "+nodeName(snap, job.NodeID)).Grow(1).MinWidth(0)
						if ghostAction(c, "查看失败明细") {
							a.tasks.sessionTab, a.tasks.executionID = executionTab, job.JobID
							a.store.SelectSessionJob(job)
							c.Invalidate()
						}
					})
					if link := deliveryLinkLabel(job.DeliveryPath, job.DeliveryRegion); link != "" {
						muted(c, "传输链路："+link+" · 未收到回执")
					}
					if len(session.Jobs) > 1 && len(job.ErrorHighlights) == 0 && job.Summary != "" {
						text(c, job.Summary).TextColor(paletteOf(c).Red).Selectable()
					}
					for _, line := range job.ErrorHighlights {
						text(c, line).TextColor(paletteOf(c).Red).Selectable()
					}
				})
			}
		})
	}
	if remoteFailed > 0 {
		subheading(c, "远端执行异常")
		native.Column(c).FillWidth().MinWidth(0).Gap(theme.Space2).Padding(theme.Space2).
			Background(paletteOf(c).AmberSurface).Radius(theme.Control).Children(func() {
			for _, job := range session.Jobs {
				if job.Status != protocol.Failed || job.TransportFailed() {
					continue
				}
				label, colors := jobOutcome(job.Status, job.FailureKind, job.ExitCode)
				native.Column(c.Key(job.JobID)).FillWidth().Gap(theme.Space1).Children(func() {
					native.Row(c).Gap(theme.Space2).Wrap().AlignItems(native.Center).Children(func() {
						text(c, sessionCallTitle(job)+" · "+nodeName(snap, job.NodeID)).Grow(1).MinWidth(0)
						statusDot(c, label, colors)
						if ghostAction(c, "查看明细") {
							a.tasks.sessionTab, a.tasks.executionID = executionTab, job.JobID
							a.store.SelectSessionJob(job)
							c.Invalidate()
						}
					})
					if len(session.Jobs) > 1 && len(job.ErrorHighlights) == 0 && job.Summary != "" {
						text(c, job.Summary).TextColor(paletteOf(c).Amber).Selectable()
					}
					for _, line := range job.ErrorHighlights {
						text(c, line).TextColor(paletteOf(c).Amber).Selectable()
					}
				})
			}
		})
	}
	if len(session.Jobs) == 1 {
		jobSteps(c, session.Jobs[0])
		a.jobOutput(c, session.Jobs[0])
	}
}

func (a *App) sessionDiff(c *native.Context, snap state.AppSnapshot, jobs []protocol.JobRecord) {
	var options []choice
	for i, job := range jobs {
		if job.DiffPatch != "" || job.DiffArtifactID != "" || len(job.ChangedFiles) != 0 {
			options = append(options, choice{job.JobID, fmt.Sprintf("%d. %s", i+1, sessionCallTitle(job))})
		}
	}
	if len(options) == 0 {
		muted(c, "本会话暂无代码变更")
		return
	}
	current := &a.tasks.diffJobID
	if !slices.ContainsFunc(options, func(option choice) bool { return option.value == *current }) {
		*current = options[0].value
	}
	if len(options) > 1 {
		if id, changed := selectValue(c.Key("session-diff-selector"), "变更来源", *current, options, false); changed {
			*current = id
		}
	}
	for _, job := range jobs {
		if job.JobID == *current && a.useSessionJob(c, snap, job) {
			a.jobDiff(c.Key(job.JobID), snap, job)
		}
	}
}

type sessionImage struct {
	choice
	jobIndex int
	id       string
}

func (a *App) sessionImages(c *native.Context, snap state.AppSnapshot, jobs []protocol.JobRecord) {
	var images []sessionImage
	for i, job := range jobs {
		if job.Plugin == nil {
			continue
		}
		for j, id := range job.Plugin.ImageArtifacts {
			images = append(images, makeSessionImage(job, i, j, id))
		}
		for j := range job.Plugin.Images {
			images = append(images, makeSessionImage(job, i, len(job.Plugin.ImageArtifacts)+j, state.InlineImageID(j)))
		}
	}
	if len(images) == 0 {
		muted(c, "本会话暂无截图")
		return
	}
	options := make([]choice, 0, len(images))
	current := &a.tasks.sessionImageID
	for _, image := range images {
		options = append(options, image.choice)
	}
	if !slices.ContainsFunc(options, func(option choice) bool { return option.value == *current }) {
		*current = options[0].value
	}
	if id, changed := selectValue(c.Key("session-image-selector"), "截图来源", *current, options, false); changed {
		*current = id
	}
	for _, image := range images {
		if image.value == *current {
			job := jobs[image.jobIndex]
			if a.useSessionJob(c, snap, job) {
				a.jobImagePreview(c.Key(job.JobID), snap, job, image.id)
			}
			break
		}
	}
}

func makeSessionImage(job protocol.JobRecord, jobIndex, imageIndex int, id string) sessionImage {
	return sessionImage{
		choice:   choice{fmt.Sprintf("%s/%d", job.JobID, imageIndex), fmt.Sprintf("%d. %s · 截图 %d", jobIndex+1, sessionCallTitle(job), imageIndex+1)},
		jobIndex: jobIndex, id: id,
	}
}

func (a *App) useSessionJob(c *native.Context, snap state.AppSnapshot, job protocol.JobRecord) bool {
	if snap.SelectedJobID == job.JobID && snap.SelectedJob != nil {
		return true
	}
	a.store.SelectSessionJob(job)
	busyLine(c, "正在打开调用…")
	return false
}

func (a *App) sessionExecution(c *native.Context, snap state.AppSnapshot, jobs []protocol.JobRecord) {
	native.Checkbox(c, &a.tasks.activeAndFailedOnly, "仅看运行中与异常")
	shown := false
	for _, job := range jobs {
		if a.tasks.activeAndFailedOnly && job.Terminal() && job.Status != protocol.Failed {
			continue
		}
		shown = true
		native.Column(c.Key(job.JobID)).FillWidth().MinWidth(0).Gap(theme.Space2).Children(func() {
			title := sessionCallTitle(job)
			label, colors := jobOutcome(job.Status, job.FailureKind, job.ExitCode)
			expanded := a.tasks.executionID == job.JobID
			row := rowButton(c, title+"，"+label, false).Padding(theme.Space2).Gap(theme.Space2).Checked(expanded)
			background, ink := native.Color{}, rowTitleColor(c, expanded)
			switch {
			case expanded:
				background = paletteOf(c).SageTint
			case row.Hovered():
				background = paletteOf(c).SurfaceHover
			}
			row.Background(row.AnimateColor("background", background, interaction)).TextColor(ink)
			row.Children(func() {
				native.Column(c).Grow(1).MinWidth(0).Children(func() {
					text(c, title).TextColor(ink).FontWeight(600).MaxLines(1)
					timing := taskTime(job.CreatedAt, "01-02 15:04:05")
					if job.DurationMS > 0 {
						timing += " · " + (time.Duration(job.DurationMS) * time.Millisecond).String()
					}
					metadata := nodeName(snap, job.NodeID) + " · " + timing
					if job.Request.Kind != protocol.RemoteAgent {
						metadata = jobKind(job.Request.Kind) + " · " + metadata
					}
					muted(c, metadata).MaxLines(1)
				})
				statusDot(c, label, colors)
			})
			if row.Clicked() {
				if expanded {
					a.tasks.executionID = ""
				} else {
					a.tasks.executionID = job.JobID
				}
				c.Invalidate()
				return
			}
			if expanded && a.useSessionJob(c, snap, job) {
				job = *snap.SelectedJob
				native.Column(c.Key("call-detail")).Gap(theme.Space2).FillWidth().MinWidth(0).
					Padding(0, 0, theme.Space2, theme.Space3).Children(func() {
					a.jobSummary(c, job)
					if canStopCall(job) && canCancelJob(snap, job.NodeID) && danger(c, "取消调用", snap.Busy || snap.Connection != state.Connected) {
						a.confirm("取消调用", "将向执行设备发送取消请求。", "取消调用", func() { a.store.CancelJob(job.JobID) })
					}
					if job.Terminal() && job.ArtifactID != "" {
						subheading(c, "完整日志")
					}
					a.jobLog(c, snap, job)
				})
			}
			native.Divider(c).Background(paletteOf(c).Line)
		})
	}
	if !shown {
		muted(c, "没有符合条件的调用")
	}
}
