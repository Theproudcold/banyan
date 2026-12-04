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

func (a *App) sessionList(c *native.Context, snap state.AppSnapshot, height float32) {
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
	card(c).FillWidth().Padding(theme.Space2).Children(func() {
		if len(sessions) == 0 {
			switch {
			case query != "" && len(snap.Sessions) > 0:
				muted(c, "没有符合搜索条件的会话").Padding(theme.Space2)
			case snap.Connection == state.Connecting:
				busyLine(c, "正在连接主机…")
			case snap.SessionsTotal > snap.SessionsOffset && snap.SessionsError == "" && snap.Connection == state.Connected:
				busyLine(c, "正在读取会话…")
			default:
				muted(c, "没有符合条件的会话").Padding(theme.Space2)
			}
			return
		}
		native.Scroll(c.Key(snap.SessionFilter)).FillWidth().Height(min(height, float32(len(sessions))*80)).Children(func() {
			native.Column(c).FillWidth().Gap(theme.Space1).Children(func() {
				entries := make([]native.Element, 0, len(sessions))
				focus := -1
				for i, session := range sessions {
					title := sessionTitle(session)
					label, colors := jobStatus(session.Status)
					selected := session.SessionID == snap.SelectedSessionID
					entry := rowButton(c.Key(session.SessionID), title+"，"+label, false).
						Height(75).Padding(theme.Space2).Gap(theme.Space2).Selected(selected)
					hoverSurface(entry, theme.Surface, theme.Line, selected, false)
					entry.Children(func() {
						native.Box(c).Width(3).Height(41).Shrink(0).Radius(2).Background(colors.foreground)
						native.Column(c).Grow(1).MinWidth(0).Children(func() {
							native.Row(c).Gap(5).AlignItems(native.Center).Children(func() {
								native.Text(c, title).FontSize(theme.Small).FontWeight(650).Grow(1).MinWidth(0).MaxLines(1)
								statusPill(c, label, colors)
							})
							meta := fmt.Sprintf("%s · %d 次调用 · %s", sessionSource(session), session.JobCount, taskTime(session.UpdatedAt, "01-02 15:04"))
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
		})
	})
	taskPager(c, snap.SessionsOffset, snap.SessionsTotal, state.SessionsPerPage, snap.Connection == state.Connected, a.store.SessionPage)
}

func canStopCall(job protocol.JobRecord) bool {
	return !job.Terminal() && job.Status != protocol.Cancelling
}

func (a *App) sessionDetail(c *native.Context, snap state.AppSnapshot) {
	card(c.Key(snap.SelectedSessionID)).FillWidth().MinWidth(0).Children(func() {
		session := snap.SelectedSession
		banner(c, snap.SelectedSessionError, caution)
		if session == nil {
			switch {
			case snap.SelectedSessionID == "":
				muted(c, "选择一个会话查看详情")
			case snap.SelectedSessionError == "":
				busyLine(c, "正在读取会话…")
			}
			return
		}
		label, colors := jobStatus(session.Status)
		native.Row(c).Gap(theme.Space2).Wrap().AlignItems(native.Center).Children(func() {
			subheading(c, sessionTitle(session.SessionSummary)).Grow(1).MinWidth(0)
			statusPill(c, label, colors)
			if slices.ContainsFunc(session.Jobs, canStopCall) &&
				danger(c, "停止会话", snap.Busy || snap.Connection != state.Connected) {
				a.confirm("停止会话", "将取消会话中仍在进行的调用。", "停止会话", func() { a.store.CancelSession(session.SessionID) })
			}
		})
		devices := make([]string, 0, len(session.NodeIDs))
		for _, id := range session.NodeIDs {
			devices = append(devices, nodeName(snap, id))
		}
		if len(devices) != 0 {
			muted(c, sessionSource(session.SessionSummary)+" · "+strings.Join(devices, "、"))
		} else {
			muted(c, sessionSource(session.SessionSummary))
		}
		if session.Workspace != "" {
			muted(c, "工作区  "+session.Workspace).Selectable()
		}
		native.Tabs(c.Key("session-tabs"), &a.tasks.sessionTab, "概览",
			countedTab("变更 Diff", session.DiffCount), countedTab("截图原图", session.ImageCount),
			fmt.Sprintf("执行明细 (%d)", session.JobCount)).FillWidth()
		native.Column(c.Key(a.tasks.sessionTab)).FillWidth().MinWidth(0).Gap(theme.Space2).Children(func() {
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
	if job.Plugin != nil && job.Plugin.Tool != "" {
		return job.Plugin.Plugin + " · " + job.Plugin.Tool
	}
	return jobTitle(job.Request.Kind, job.Request.Command)
}

func (a *App) sessionOverview(c *native.Context, snap state.AppSnapshot, session *protocol.SessionDetail) {
	label, _ := jobStatus(session.Status)
	const dateTime = "2006-01-02 15:04:05"
	endLabel := "结束时间"
	if session.ActiveCount > 0 {
		endLabel = "最近更新"
	}
	running := 0
	for _, job := range session.Jobs {
		if job.Status == protocol.Running || job.Status == protocol.Dispatched {
			running++
		}
	}
	native.Grid(c).FillWidth().Columns(2).Gap(theme.Space2).Children(func() {
		for _, cell := range []struct{ label, value string }{
			{"状态", label}, {"来源", sessionSource(session.SessionSummary)},
			{"开始时间", taskTime(session.CreatedAt, dateTime)}, {endLabel, taskTime(session.UpdatedAt, dateTime)},
			{"调用统计", fmt.Sprintf("%d 次调用 · %d 运行中 · %d 失败", session.JobCount, running, session.FailedCount)},
			{"输出与节省", fmt.Sprintf("%s · 节省 %s", bytesLabel(session.TotalRawBytes), bytesLabel(session.TotalSavedBytes))},
		} {
			native.Column(c.Key(cell.label)).MinWidth(0).Gap(2).Padding(theme.Space2).
				Background(theme.Inset).Radius(theme.Control).Children(func() {
				muted(c, cell.label)
				text(c, cell.value).FontWeight(600).Selectable()
			})
		}
	})
	for _, job := range session.Jobs {
		if job.Status == protocol.Running || job.Status == protocol.Dispatched {
			label, colors := jobStatus(job.Status)
			banner(c.Key(job.JobID), label+" · "+nodeName(snap, job.NodeID)+" · "+sessionCallTitle(job), colors)
		}
	}
	if session.FailedCount > 0 {
		subheading(c, "失败调用")
		for _, job := range session.Jobs {
			if job.Status != protocol.Failed {
				continue
			}
			native.Column(c.Key(job.JobID)).FillWidth().Gap(theme.Space1).Children(func() {
				native.Row(c).Gap(theme.Space2).Wrap().AlignItems(native.Center).Children(func() {
					text(c, sessionCallTitle(job)+" · "+nodeName(snap, job.NodeID)).Grow(1)
					if secondary(c, "查看失败明细", false) {
						a.tasks.sessionTab, a.tasks.executionID = executionTab, job.JobID
						a.store.SelectSessionJob(job)
						c.Invalidate()
					}
				})
				if len(job.ErrorHighlights) == 0 {
					banner(c, job.Summary, bad)
				}
				for _, line := range job.ErrorHighlights {
					banner(c, line, bad)
				}
			})
		}
	}
	if len(session.Jobs) == 1 && session.Jobs[0].Request.Kind != protocol.Command {
		jobSteps(c, session.Jobs[0])
		jobOutput(c, session.Jobs[0])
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
	native.Checkbox(c, &a.tasks.activeAndFailedOnly, "仅看运行中与失败")
	shown := false
	for _, job := range jobs {
		if a.tasks.activeAndFailedOnly && job.Terminal() && job.Status != protocol.Failed {
			continue
		}
		shown = true
		native.Column(c.Key(job.JobID)).FillWidth().MinWidth(0).Gap(theme.Space2).Children(func() {
			title := sessionCallTitle(job)
			label, colors := jobStatus(job.Status)
			expanded := a.tasks.executionID == job.JobID
			row := rowButton(c, title+"，"+label, false).Padding(theme.Space2).Gap(theme.Space2).Selected(expanded)
			hoverSurface(row, theme.Surface, theme.Line, expanded, false)
			row.Children(func() {
				native.Column(c).Grow(1).MinWidth(0).Children(func() {
					text(c, title).FontWeight(600).MaxLines(1)
					timing := taskTime(job.CreatedAt, "01-02 15:04:05")
					if job.DurationMS > 0 {
						timing += " · " + (time.Duration(job.DurationMS) * time.Millisecond).String()
					}
					muted(c, jobKind(job.Request.Kind)+" · "+nodeName(snap, job.NodeID)+" · "+timing).MaxLines(1)
				})
				statusPill(c, label, colors)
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
				native.Column(c.Key("call-detail")).Gap(theme.Space2).FillWidth().MinWidth(0).Children(func() {
					jobSummary(c, job)
					if canStopCall(job) && danger(c, "取消调用", snap.Busy || snap.Connection != state.Connected) {
						a.confirm("取消调用", "将向执行设备发送取消请求。", "取消调用", func() { a.store.CancelJob(job.JobID) })
					}
					subheading(c, "完整日志")
					a.jobLog(c, snap, job)
				})
			}
		})
	}
	if !shown {
		muted(c, "没有符合条件的调用")
	}
}
