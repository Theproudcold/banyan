package ui

import (
	"bytes"
	"cmp"
	"fmt"
	"image"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"banyan/internal/protocol"
	"github.com/egoist/mygo"
	native "github.com/egoist/mygo/ui"
	"golang.org/x/image/tiff"
)

const (
	summaryTab = iota
	diffTab
	logTab
	imageTab
)

type tasksView struct {
	form                                   taskForm
	formRevision                           uint64
	jobID, query                           string
	tab                                    int
	splitWidth                             float32
	narrowDetail                           bool
	fromDevices, fromAlerts                bool
	openLog                                string
	logGrep, logOffset, logLimit, logError string
	logRegex                               bool
	logHistory                             []int
	imageID                                string
	fullSize                               bool
	image                                  native.ImageSource
	imageRevision                          uint64
	imageError                             string
	summaryEditor, diffEditor, logEditor   codePane
	patchBusy                              bool
	pendingClipboard                       string
	sessionID, viewMode                    string
	workflowID                             string
	sessionTab                             int
	diffJobID, sessionImageID, executionID string
	activeAndFailedOnly                    bool
}

var quickTaskStatuses = []choice{
	{"", "全部"}, {protocol.Running, "运行中"}, {protocol.Succeeded, "已完成"}, {protocol.Failed, "异常"},
}

var sessionExtraStatuses = []choice{{protocol.Cancelling, "取消中"}, {protocol.Cancelled, "已取消"}}

var jobExtraStatuses = append(slices.Clone(sessionExtraStatuses), choice{protocol.Dispatched, "已分派"})

func taskStatusControls(c *native.Context, status string, extra []choice, change func(string)) {
	options := quickTaskStatuses
	for _, option := range extra {
		if option.value == status {
			options = append(slices.Clone(quickTaskStatuses), option)
			break
		}
	}
	labels := make([]string, len(options))
	selected := 0
	for i, option := range options {
		labels[i] = option.label
		if option.value == status {
			selected = i
		}
	}
	if smoothSegmented(c, "task-filter-status", &selected, "筛选状态", false, labels...).Changed() {
		change(options[selected].value)
	}
	more := native.PopoverMenuButton(c.Key("extra-task-status"), "更多状态", func(menu *native.Menu) {
		for _, option := range extra {
			if menu.Item(option.label).Radio(option.value == status).Chosen() {
				change(option.value)
			}
		}
	}).MinHeight(34).Padding(5, theme.Space2).Border(0, native.Color{})
	ghostHover(c, more)
}

func (a *App) jobs(c *native.Context, snap state.AppSnapshot) {
	tasks := &a.tasks
	tasks.acceptSubmission(snap)
	sessionMode := snap.TaskViewMode == state.TaskViewSessions
	workflowMode := snap.TaskViewMode == state.TaskViewWorkflows
	if tasks.viewMode != snap.TaskViewMode {
		tasks.viewMode = snap.TaskViewMode
		tasks.narrowDetail = false
	}
	if tasks.sessionID != snap.SelectedSessionID {
		tasks.sessionID, tasks.sessionTab = snap.SelectedSessionID, overviewTab
		tasks.diffJobID, tasks.sessionImageID, tasks.executionID = "", "", ""
		tasks.activeAndFailedOnly = false
		if sessionMode {
			tasks.narrowDetail = snap.SelectedSessionID != ""
		}
	}
	if tasks.jobID != snap.SelectedJobID {
		tasks.jobID, tasks.tab = snap.SelectedJobID, summaryTab
		if !sessionMode {
			tasks.narrowDetail = snap.SelectedJobID != ""
		}
		tasks.logGrep, tasks.logOffset, tasks.logLimit, tasks.logError = "", "1", "80", ""
		tasks.logRegex, tasks.logHistory = false, nil
		tasks.imageID, tasks.image, tasks.imageError, tasks.imageRevision = "", nil, "", 0
		tasks.fullSize = false
		tasks.summaryEditor, tasks.diffEditor, tasks.logEditor = codePane{}, codePane{}, codePane{}
		tasks.pendingClipboard, tasks.patchBusy = "", false
	}
	if tasks.openLog != "" && tasks.openLog == snap.SelectedJobID && !sessionMode && !workflowMode {
		tasks.tab, tasks.narrowDetail, tasks.openLog = logTab, true, ""
	}
	if tasks.workflowID != snap.SelectedWorkflowID {
		tasks.workflowID = snap.SelectedWorkflowID
		if workflowMode && tasks.workflowID != "" {
			tasks.narrowDetail = true
		}
	}
	if tasks.pendingClipboard != "" {
		a.copyText(c, "diff-copy", tasks.pendingClipboard, "补丁已复制")
		tasks.pendingClipboard = ""
	}
	width, _ := c.Size()
	narrow := width < 980
	filters := func() {
		nodeID, status, filter, extra := snap.JobFilter.NodeID, snap.JobFilter.Status, a.store.FilterJobs, jobExtraStatuses
		if sessionMode {
			nodeID, status, filter, extra = snap.SessionFilter.NodeID, snap.SessionFilter.Status, a.store.FilterSessions, sessionExtraStatuses
		}
		taskStatusControls(c, status, extra, func(value string) {
			tasks.narrowDetail = false
			filter(nodeID, value)
		})
		native.Column(c.Key("job-filter-device")).Width(144).Children(func() {
			if node, changed := selectValue(c, "筛选设备", nodeID, deviceChoices(snap, "全部设备", nodeID, false), false); changed {
				tasks.narrowDetail = false
				filter(node, status)
			}
		})
		native.SearchField(c.Key("job-search"), &tasks.query).Grow(1).MinWidth(148).MinHeight(36).
			Label("搜索任务").Placeholder("搜索任务或设备")
	}
	native.Column(c.Key("task-toolbar")).FillWidth().Shrink(0).Gap(theme.Space2).Children(func() {
		native.Row(c).Gap(theme.Space2).Wrap().AlignItems(native.Center).Children(func() {
			if tasks.fromDevices || tasks.fromAlerts {
				label := "返回设备"
				if tasks.fromAlerts {
					label = "返回告警"
				}
				if ghostAction(c, label) {
					if tasks.fromAlerts {
						a.cluster.watchdogOpen = true
						tasks.fromAlerts = false
					} else {
						a.navigate(nodesPage, snap)
					}
					c.Invalidate()
				}
			}
			heading(c, "任务")
			modes := []string{state.TaskViewSessions, state.TaskViewJobs, state.TaskViewWorkflows}
			mode := max(0, slices.Index(modes, snap.TaskViewMode))
			if smoothSegmented(c, "task-view-mode", &mode, "任务视图", false, "按会话", "全部调用", "工作流").Changed() {
				tasks.narrowDetail = false
				a.store.SetTaskViewMode(modes[mode])
			}
			if width >= 1540 && !workflowMode {
				filters()
			} else {
				native.Box(c).Grow(1)
			}
			if canManageCluster(snap) && secondary(c, "路由与触发", snap.Connection != state.Connected || snap.Busy) {
				a.openRouter()
			}
			if snap.Access.Scope != "viewer" && action(c, "新建任务", iconPlus, true, snap.Connection != state.Connected || snap.Submitting || !canDispatch(snap)) {
				a.openTask(snap, "")
			}
		})
		if width < 1540 && !workflowMode {
			native.Row(c).Gap(theme.Space2).Wrap().AlignItems(native.Center).Children(filters)
		}
	})
	list, detail, selectedID, listErr := a.jobList, a.jobDetail, snap.SelectedJobID, snap.JobsError
	if sessionMode {
		list, detail, selectedID, listErr = a.sessionList, a.sessionDetail, snap.SelectedSessionID, snap.SessionsError
	}
	if workflowMode {
		list, detail, selectedID, listErr = a.workflowList, a.workflowDetail, snap.SelectedWorkflowID, snap.WorkflowsError
	}
	if listErr != "" {
		native.Column(c).FillWidth().Shrink(0).Children(func() { banner(c, listErr, caution) })
	}
	if narrow {
		showDetail := tasks.narrowDetail && selectedID != ""
		scrollKey := "jobs-narrow"
		if showDetail {
			scrollKey = "jobs-narrow-detail"
			native.Row(c).FillWidth().Shrink(0).AlignItems(native.Center).Children(func() {
				if ghostAction(c, "返回列表") {
					tasks.narrowDetail = false
					c.Invalidate()
				}
			})
		}
		native.Scroll(c.Key(scrollKey)).Grow(1).FillWidth().MinHeight(0).
			Padding(2, 10, 2, 2).ScrollbarInsets(4, 0, 4, 0).Children(func() {
			native.Column(c).FillWidth().Gap(theme.Space2).Children(func() {
				if showDetail {
					detail(c, snap)
				} else {
					list(c, snap, false)
				}
			})
		})
		return
	}
	if tasks.splitWidth == 0 {
		tasks.splitWidth = 300
	}
	native.Split(c.Key("job-split"), &tasks.splitWidth, func() {
		native.Column(c.Key("task-list")).Fill().MinWidth(0).Padding(0, 6, 0, 0).Gap(theme.Space2).Children(func() {
			list(c, snap, true)
		})
	}, func() {
		native.Scroll(c.Key("task-detail")).Fill().MinWidth(0).Padding(2, 10, 2, 6).ScrollbarInsets(4, 0, 4, 0).Children(func() {
			detail(c, snap)
		})
	}).Grow(1).FillWidth().MinHeight(0).SplitGap(6).SplitLimits(native.SplitLimits{FirstMin: 240, FirstMax: 440}).SplitReset(300)
}

func (a *App) jobList(c *native.Context, snap state.AppSnapshot, scroll bool) {
	jobs := snap.Jobs
	if query := strings.ToLower(strings.TrimSpace(a.tasks.query)); query != "" {
		jobs = nil
		for _, job := range snap.Jobs {
			title := jobListTitle(job)
			searchable := strings.Join([]string{title, job.Command, job.Agent, job.Model, nodeName(snap, job.NodeID), job.NodeID}, "\n")
			if strings.Contains(strings.ToLower(searchable), query) {
				jobs = append(jobs, job)
			}
		}
	}
	taskListRows(c, snap.JobFilter, scroll, func() {
		if len(jobs) == 0 {
			switch {
			case snap.Connection == state.Connecting:
				busyLine(c, "正在连接主机…")
			case len(snap.Jobs) == 0 && snap.JobsTotal > snap.JobsOffset && snap.JobsError == "" && snap.Connection == state.Connected:
				busyLine(c, "正在读取任务列表…")
			case strings.TrimSpace(a.tasks.query) != "" || snap.JobFilter.NodeID != "" || snap.JobFilter.Status != "":
				emptyState(c, iconSearch, "没有符合条件的任务", "试试其他关键词或调整筛选条件", "清除筛选", func() {
					a.tasks.query = ""
					a.tasks.narrowDetail = false
					a.store.FilterJobs("", "")
					c.Invalidate()
				})
			default:
				emptyState(c, iconTask, "还没有任务记录", "点击「新建任务」派发第一项任务", "", nil)
			}
			return
		}
		var entries []native.Element
		focus := -1
		for i, job := range jobs {
			label, colors := jobOutcome(job.Status, job.FailureKind, job.ExitCode)
			title := jobListTitle(job)
			selected := job.ID == snap.SelectedJobID
			entry := taskListEntry(c.Key(job.ID), title+"，"+label, selected)
			entry.Children(func() {
				native.Column(c).Grow(1).MinWidth(0).Children(func() {
					native.Row(c).Gap(5).AlignItems(native.Center).Children(func() {
						native.Text(c, title).TextColor(rowTitleColor(c, selected)).
							FontSize(theme.Small).FontWeight(650).Grow(1).MinWidth(0).MaxLines(1)
						statusDot(c, label, colors)
					})
					muted(c, nodeName(snap, job.NodeID)+" · "+job.CreatedAt.Local().Format("01-02 15:04")).MaxLines(1)
				})
			})
			entries = append(entries, entry)
			if entry.Shortcut(0, native.KeyUp) {
				focus = max(0, i-1)
			}
			if entry.Shortcut(0, native.KeyDown) {
				focus = min(len(jobs)-1, i+1)
			}
			if entry.Clicked() {
				a.tasks.narrowDetail = true
				a.store.SelectJob(job.ID)
				c.Invalidate()
			}
		}
		if focus >= 0 {
			entries[focus].Focus()
			a.store.SelectJob(jobs[focus].ID)
			c.Invalidate()
		}
	})
	taskPager(c, snap.JobsOffset, snap.JobsTotal, state.JobsPerPage, snap.Connection == state.Connected, a.store.JobPage)
}

func jobTitle(kind, command string) string {
	if kind == protocol.Command && command != "" {
		return command
	}
	return jobKind(kind)
}

func jobListTitle(job state.Job) string {
	if job.Kind == protocol.RemoteAgent {
		return remoteAgentTitle(job.Agent, job.Model)
	}
	return cmp.Or(job.CommandSummary, jobTitle(job.Kind, job.Command))
}

func remoteAgentTitle(agent, model string) string {
	title := jobKind(protocol.RemoteAgent)
	if agent = strings.TrimSpace(agent); agent != "" {
		title += " · " + agent
		if model = strings.TrimSpace(model); model != "" {
			title += " · " + model
		}
	}
	return title
}

func nodeName(snap state.AppSnapshot, id string) string {
	for _, node := range snap.Nodes {
		if node.ID == id {
			return cmp.Or(node.Name, id)
		}
	}
	return cmp.Or(id, "未分配设备")
}

func (a *App) jobDetail(c *native.Context, snap state.AppSnapshot) {
	card(c.Key(snap.SelectedJobID)).FillWidth().MinWidth(0).Gap(theme.Space2).Children(func() {
		job := snap.SelectedJob
		banner(c, snap.SelectedJobError, caution)
		if job == nil {
			if snap.SelectedJobID == "" {
				emptyState(c, iconTask, "选择一项任务", "查看执行摘要、变更 Diff、日志与截图", "", nil)
			} else if snap.SelectedJobError == "" {
				busyLine(c, "正在读取任务…")
			}
			return
		}
		label, colors := jobOutcome(job.Status, job.FailureKind, job.ExitCode)
		native.Row(c).Gap(theme.Space2).Wrap().AlignItems(native.Center).Children(func() {
			title := jobTitle(job.Request.Kind, job.Request.Command)
			if job.Request.Kind == protocol.RemoteAgent {
				title = remoteAgentTitle(job.Agent, job.Model)
			}
			subheading(c, title).Grow(1).MinWidth(0)
			statusPill(c, label, colors)
			if draft, ok := retryCommand(*job); ok && canDispatchTo(snap, job.NodeID) &&
				secondary(c, "修改后重试", snap.Connection != state.Connected || snap.Submitting || snap.Paused || snap.GlobalDrain) {
				a.tasks.formRevision++
				a.tasks.form = draft
				c.Invalidate()
			}
			if !job.Terminal() && job.Status != protocol.Cancelling && canCancelJob(snap, job.NodeID) &&
				danger(c, "取消任务", snap.Busy || snap.Connection != state.Connected) {
				a.confirm("取消任务", "主机将向执行设备发送取消请求。", "取消任务", func() { a.store.CancelJob(job.JobID) })
			}
		})
		subtitle := []string{nodeName(snap, job.NodeID)}
		workspace := job.Request.Dir
		if job.Session != nil {
			source := sessionSource(protocol.SessionSummary{Origin: job.Session.Origin, ClientName: job.Session.ClientName})
			subtitle = append([]string{source}, subtitle...)
			workspace = cmp.Or(job.Session.Workspace, workspace)
		}
		if workspace != "" {
			subtitle = append(subtitle, "工作区 "+workspace)
		}
		muted(c, strings.Join(subtitle, " · ")).Selectable()
		logLabel := "完整日志"
		if !job.Terminal() {
			logLabel = "实时日志"
		}
		smoothTabs(c, "detail-tabs", &a.tasks.tab, "摘要", "变更 Diff", logLabel, "截图原图").FillWidth()
		native.Column(c.Key(a.tasks.tab)).FillWidth().MinWidth(0).Gap(theme.Space2).Transition(tabContentTransition).Children(func() {
			switch a.tasks.tab {
			case diffTab:
				a.jobDiff(c, snap, *job)
			case logTab:
				a.jobLog(c, snap, *job)
			case imageTab:
				a.jobImages(c, snap, *job)
			default:
				a.jobSummary(c, *job)
				if !job.Terminal() {
					a.liveJobLog(c, snap, *job)
				}
			}
		})
	})
}

func (a *App) jobSummary(c *native.Context, job protocol.JobRecord) {
	resultLabel, _ := jobOutcome(job.Status, job.FailureKind, job.ExitCode)
	kind := job.NormalizedFailureKind()
	if job.Status == protocol.Failed {
		switch kind {
		case protocol.FailureTransport:
			resultLabel = "未收到结果"
		case protocol.FailureExitCode:
			resultLabel = fmt.Sprintf("非 0 退出（退出码 %d）", job.ExitCode)
		}
	}
	start, duration := "—", "—"
	if !job.StartedAt.IsZero() {
		start = job.StartedAt.Local().Format("2006-01-02 15:04:05")
	}
	if job.Terminal() {
		duration = (time.Duration(job.DurationMS) * time.Millisecond).String()
	} else if !job.StartedAt.IsZero() {
		duration = time.Since(job.StartedAt).Round(time.Second).String()
	}
	muted(c, "任务编号  "+job.JobID).Font(theme.Mono).Selectable()
	fields := []metaField{
		{"传输回执", jobDeliverySummary(job)},
		{"执行结果", resultLabel},
		{"开始时间", start},
		{"耗时", duration},
	}
	if job.Terminal() && job.ExitCode >= 0 {
		fields = append(fields, metaField{"退出码", strconv.Itoa(job.ExitCode)})
	}
	metaStrip(c, fields...)
	switch kind {
	case protocol.FailureTransport:
		muted(c, "Banyan 通道或节点连接中断，未收到任务回执，请先检查桥接中继与设备在线状态。")
	case protocol.FailureTimeout:
		muted(c, "任务已送达并正常回传，但远端执行超出时限被终止。")
	case protocol.FailureExecError:
		muted(c, "任务已送达并收到回执，但远端环境或启动前检查未通过。")
	case protocol.FailureExitCode:
		muted(c, "任务已送达并回传结果，目标进程返回非 0 退出码。")
	}
	if job.Terminal() {
		muted(c, fmt.Sprintf("输出 %s · 返回 %s · 节省 %s", bytesLabel(job.RawBytes), bytesLabel(job.ReturnedBytes), bytesLabel(job.SavedBytes)))
	}
	jobSteps(c, job)
	if job.FailureReason != "" {
		muted(c, "结束原因  "+failureLabel(job.FailureReason))
	}
	if job.RawExitCode != nil {
		muted(c, fmt.Sprintf("原始进程退出码  %d", *job.RawExitCode))
	}
	if job.RecoveryHint != "" {
		banner(c, job.RecoveryHint, caution)
	}
	if len(job.ErrorHighlights) > 0 {
		subheading(c, "错误")
		highlightTone := bad
		if kind != protocol.FailureTransport {
			highlightTone = caution
		}
		for _, line := range job.ErrorHighlights {
			banner(c, line, highlightTone)
		}
	}
	a.jobOutput(c, job)
}

func jobSteps(c *native.Context, job protocol.JobRecord) {
	if len(job.Steps) > 0 {
		subheading(c, "步骤")
		native.Column(c).FillWidth().Gap(theme.Space1).Children(func() {
			for i, step := range job.Steps {
				insetRow(c.Key(i)).Wrap().Padding(theme.Space2, theme.Space3).Children(func() {
					text(c, step.Name).Grow(1).MinWidth(0)
					stepKind := ""
					if step.Status == protocol.Failed && step.ExitCode <= 0 {
						stepKind = protocol.FailureExecError
					}
					label, colors := jobOutcome(step.Status, stepKind, step.ExitCode)
					statusDot(c, label, colors)
					if step.ExitCode >= 0 {
						muted(c, fmt.Sprintf("退出码 %d", step.ExitCode)).Font(theme.Mono).FontSize(12)
					}
				})
			}
		})
	}
}

func (a *App) jobOutput(c *native.Context, job protocol.JobRecord) {
	if job.Summary != "" {
		a.codeBlock(c, &a.tasks.summaryEditor, job.Summary, codeBlockOptions{
			Title: "输出摘要", Badge: "output", MaxHeight: 240,
			CopyID: "summary-copy-" + job.JobID, CopyLabel: "复制输出", CopyToast: "输出摘要已复制",
		})
	}
}

func (a *App) jobDiff(c *native.Context, snap state.AppSnapshot, job protocol.JobRecord) {
	for _, file := range job.ChangedFiles {
		muted(c, file).Font(theme.Mono).Selectable()
	}
	if job.DiffPatch == "" && job.DiffArtifactID == "" {
		muted(c, "这项任务没有变更补丁")
		return
	}
	page := snap.Diff
	if page.Offset == 0 || page.ID != job.DiffArtifactID {
		busyLine(c, "正在读取补丁…")
		a.store.LoadDiffArtifact(job.NodeID, job.DiffArtifactID, 1, 200)
		return
	}
	banner(c, page.Error, caution)
	copyDisabled := page.Busy || a.tasks.patchBusy || page.Error != ""
	native.Row(c).Gap(theme.Space2).Wrap().Children(func() {
		if page.Error != "" && secondary(c, "重新读取", page.Busy) {
			a.store.LoadDiffArtifact(job.NodeID, job.DiffArtifactID, page.Offset, page.Limit)
		}
		if !page.Inline {
			if secondary(c, "上一页", page.Busy || page.Offset <= 1) {
				a.store.LoadDiffArtifact(job.NodeID, job.DiffArtifactID, max(1, page.Offset-page.Limit), page.Limit)
			}
			if secondary(c, "下一页", page.Busy || page.NextOffset == 0) {
				a.store.LoadDiffArtifact(job.NodeID, job.DiffArtifactID, page.NextOffset, page.Limit)
			}
		}
		if page.Text == "" && a.copyAction(c, "diff-copy", "复制补丁", copyDisabled) {
			a.readPatch(job.JobID, false)
		}
		if secondary(c, "导出 .patch", page.Busy || a.tasks.patchBusy || a.picking || page.Error != "") {
			a.readPatch(job.JobID, true)
		}
	})
	if page.Busy || a.tasks.patchBusy {
		busyLine(c, "正在读取补丁…")
	}
	if !page.Inline && page.Total > 0 {
		muted(c, fmt.Sprintf("从第 %d 行起 · 共 %d 行", page.Offset, page.Total))
	}
	if page.Text != "" {
		a.codeBlock(c, &a.tasks.diffEditor, page.Text, codeBlockOptions{
			Title: "变更补丁", Badge: "diff", Icon: iconCodex, Label: "补丁", Language: &patchLanguage,
			LineNumbers: true, Height: 340, CopyID: "diff-copy", CopyLabel: "复制补丁", CopyDisabled: copyDisabled,
			OnCopy: func() { a.readPatch(job.JobID, false) },
		})
	}
}

func (a *App) readPatch(jobID string, export bool) {
	if a.window == nil {
		return
	}
	a.tasks.patchBusy = true
	a.store.ReadFullDiff(func(patch string, err error) {
		a.window.Update(func() {
			if a.store.Snapshot().SelectedJobID != jobID || a.tasks.jobID != jobID {
				return
			}
			a.tasks.patchBusy = false
			switch {
			case err != nil:
				a.toast = err.Error()
			case patch == "":
				a.toast = "没有可导出的补丁"
			case export:
				a.saveFile("导出补丁", jobID+".patch", []byte(patch))
			default:
				a.tasks.pendingClipboard = patch
			}
		})
	})
}

func (a *App) jobLog(c *native.Context, snap state.AppSnapshot, job protocol.JobRecord) {
	if !job.Terminal() {
		a.liveJobLog(c, snap, job)
		return
	}
	if job.ArtifactID == "" {
		if snap.LiveLog.Text == "" {
			muted(c, "这项任务暂无完整日志")
		} else {
			a.liveJobLog(c, snap, job)
		}
		return
	}
	view, page := &a.tasks, snap.Log
	if page.ID != job.ArtifactID {
		busyLine(c, "正在读取日志…")
		if snap.LiveLog.Text != "" {
			a.liveJobLog(c, snap, job)
		}
		a.store.LoadLogArtifact(job.NodeID, job.ArtifactID, 1, 80, "")
		return
	}
	query, reset := false, false
	native.Row(c).Gap(theme.Space2).AlignItems(native.Center).Wrap().Children(func() {
		query = native.SearchField(c.Key("log-query"), &view.logGrep).MinWidth(132).Grow(1).MinHeight(34).
			Label("搜索日志").Placeholder("关键字或正则").Disabled(page.Busy).Submitted()
		native.Checkbox(c, &view.logRegex, "正则").Disabled(page.Busy)
		query = primary(c, "查询", page.Busy) || query
		reset = secondary(c, "重置", page.Busy)
	})
	native.Row(c).FillWidth().Gap(theme.Space2).AlignItems(native.Center).Wrap().Children(func() {
		muted(c, "起始行")
		native.TextInput(c.Key("log-offset"), &view.logOffset).Width(64).MinHeight(32).Label("起始行").Disabled(page.Busy)
		muted(c, "行数")
		native.TextInput(c.Key("log-limit"), &view.logLimit).Width(58).MinHeight(32).Label("行数").Disabled(page.Busy)
		if !page.Busy && page.Error == "" {
			muted(c, fmt.Sprintf("共 %d 行", page.Total))
		}
		native.Box(c).Grow(1).MinWidth(0)
		pageTo := func(offset int) {
			view.logOffset = strconv.Itoa(offset)
			view.logError = ""
			a.store.LoadLogArtifact(job.NodeID, job.ArtifactID, offset, page.Limit, page.Grep)
		}
		if secondary(c, "上一页", page.Busy || page.Offset <= 1 || page.Grep != "" && len(view.logHistory) == 0) {
			offset := max(1, page.Offset-page.Limit)
			if n := len(view.logHistory); n > 0 {
				offset, view.logHistory = view.logHistory[n-1], view.logHistory[:n-1]
			}
			pageTo(offset)
		}
		if secondary(c, "下一页", page.Busy || page.NextOffset == 0) {
			view.logHistory = append(view.logHistory, page.Offset)
			pageTo(page.NextOffset)
		}
	})
	if reset {
		view.logGrep, view.logOffset, view.logLimit, view.logError = "", "1", "80", ""
		view.logRegex, view.logHistory = false, nil
		a.store.LoadLogArtifact(job.NodeID, job.ArtifactID, 1, 80, "")
	} else if query && !page.Busy {
		view.logError = ""
		offset, offsetErr := strconv.Atoi(strings.TrimSpace(view.logOffset))
		limit, limitErr := strconv.Atoi(strings.TrimSpace(view.logLimit))
		grep := view.logGrep
		if !view.logRegex {
			grep = regexp.QuoteMeta(grep)
		}
		_, grepErr := regexp.Compile(grep)
		switch {
		case offsetErr != nil || offset < 1:
			view.logError = "起始行须为大于 0 的整数"
		case limitErr != nil || limit < 1 || limit > 200:
			view.logError = "行数须在 1 到 200 之间"
		case grepErr != nil:
			view.logError = "正则表达式有误：" + grepErr.Error()
		default:
			view.logHistory = nil
			a.store.LoadLogArtifact(job.NodeID, job.ArtifactID, offset, limit, grep)
		}
	}
	banner(c, view.logError, caution)
	banner(c, page.Error, caution)
	switch {
	case page.Busy:
		busyLine(c, "正在读取日志…")
		if snap.LiveLog.Text != "" {
			a.liveJobLog(c, snap, job)
		}
	case page.Error != "":
		if snap.LiveLog.Text != "" {
			a.liveJobLog(c, snap, job)
		}
	default:
		if page.Text != "" {
			count := strings.Count(page.Text, "\n") + 1
			if page.Grep == "" {
				muted(c, fmt.Sprintf("第 %d–%d 行", page.Offset, page.Offset+count-1)).Font(theme.Mono)
			} else {
				muted(c, fmt.Sprintf("从第 %d 行起 · 返回 %d 条匹配", page.Offset, count))
			}
		}
		if page.Truncated {
			muted(c, "当前返回有截断，后续内容可翻页查看")
		}
		if page.Text == "" {
			muted(c, "当前页没有匹配的日志")
		} else {
			a.codeBlock(c, &view.logEditor, page.Text, codeBlockOptions{
				Title: "日志输出", Badge: "log", Label: "日志", LineNumbers: true, Height: 340,
				CopyID: "log-copy-" + job.JobID, CopyLabel: "复制当前页", CopyToast: "当前页日志已复制",
			})
		}
	}
}

func (a *App) liveJobLog(c *native.Context, snap state.AppSnapshot, job protocol.JobRecord) {
	log := snap.LiveLog
	if log.Text == "" {
		if log.Connected {
			muted(c, "等待任务输出…")
		} else {
			muted(c, "正在连接实时日志…")
		}
		return
	}
	switch {
	case !job.Terminal() && !log.Connected:
		muted(c, "实时日志已断开，正在重连")
	case !job.Terminal() && (log.Gap || log.Clipped):
		muted(c, "仅显示近期输出，任务结束后可查看完整日志")
	case log.Gap || log.Clipped:
		muted(c, "仅保留近期输出")
	}
	title := "实时日志"
	if job.Terminal() {
		title = "最近输出"
	}
	a.codeBlock(c, &a.tasks.logEditor, log.Text, codeBlockOptions{
		Key: "live-log", Title: title, Height: 300, FollowEnd: true,
		CopyID: "live-log-copy-" + job.JobID, CopyLabel: "复制输出",
	})
}

func (a *App) jobImages(c *native.Context, snap state.AppSnapshot, job protocol.JobRecord) {
	if job.Plugin == nil || len(job.Plugin.Images)+len(job.Plugin.ImageArtifacts) == 0 {
		muted(c, "这项任务没有截图")
		return
	}
	var choices []choice
	for _, id := range job.Plugin.ImageArtifacts {
		choices = append(choices, choice{id, fmt.Sprintf("截图 %d", len(choices)+1)})
	}
	for i := range job.Plugin.Images {
		choices = append(choices, choice{state.InlineImageID(i), fmt.Sprintf("截图 %d", len(choices)+1)})
	}
	view := &a.tasks
	if !slices.ContainsFunc(choices, func(option choice) bool { return option.value == view.imageID }) {
		view.imageID = choices[0].value
	}
	native.Column(c.Key("image-selector")).Width(150).Children(func() {
		if id, changed := selectValue(c, "截图", view.imageID, choices, false); changed {
			view.imageID = id
		}
	})
	a.jobImagePreview(c, snap, job, view.imageID)
}

func (a *App) jobImagePreview(c *native.Context, snap state.AppSnapshot, job protocol.JobRecord, id string) {
	view, image := &a.tasks, snap.Image
	view.imageID = id
	if image.ID != id {
		a.store.LoadImageArtifact(job.NodeID, id)
		view.image, view.imageError = nil, ""
	}
	native.Row(c).Gap(theme.Space2).Wrap().Children(func() {
		label := "100%"
		if view.fullSize {
			label = "适应窗口"
		}
		if secondary(c, label, view.image == nil) {
			view.fullSize = !view.fullSize
		}
		if secondary(c, "另存为", image.ID != id || !image.HasData() || a.picking) {
			a.saveFile("另存为截图", "banyan-截图."+imageExtension(image.MIME), image.Bytes())
		}
	})
	if image.ID != id || image.Busy {
		view.image = nil
		busyLine(c, "正在读取原图…")
		return
	}
	banner(c, image.Error, caution)
	if image.Error != "" && secondary(c, "重新读取", false) {
		a.store.LoadImageArtifact(job.NodeID, id)
	}
	if image.HasData() && view.imageRevision != image.Revision {
		a.decodePreview(job.JobID, image)
	}
	banner(c, view.imageError, caution)
	if view.image == nil {
		if image.HasData() && view.imageError == "" && a.window != nil {
			busyLine(c, "正在预览原图…")
		}
		return
	}
	w, h := native.ImageSize(view.image)
	muted(c, fmt.Sprintf("%.0f × %.0f 像素 · %s", w, h, image.MIME))
	if view.fullSize {
		if a.window != nil {
			scale := float32(mygo.Screen.DisplayMatching(a.window.Bounds()).ScaleFactor) * c.Zoom()
			if scale > 0 {
				w, h = w/scale, h/scale
			}
		}
		native.ScrollBoth(c.Key(id)).FillWidth().Height(min(h+12, 420)).Children(func() {
			native.Image(c, view.image).Size(w, h).Shrink(0).Fit(native.Contain).Label("截图原图")
		})
	} else {
		native.Image(c, view.image).FillWidth().Height(min(h, 420)).Fit(native.Contain).Label("截图预览")
	}
}

func (a *App) decodePreview(jobID string, artifact state.ImageArtifact) {
	if a.window == nil {
		return
	}
	a.tasks.imageRevision, a.tasks.image, a.tasks.imageError = artifact.Revision, nil, ""
	window := a.window
	go func() {
		raw := artifact.Bytes()
		cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
		var src native.ImageSource
		switch {
		case err == nil && (cfg.Width < 1 || cfg.Height < 1 || int64(cfg.Width) > 32_000_000/int64(cfg.Height)):
			err = fmt.Errorf("图片像素过多")
		case err == nil && artifact.MIME == "image/tiff":
			var decoded image.Image
			decoded, err = tiff.Decode(bytes.NewReader(raw))
			if err == nil {
				src = native.NewBitmap(decoded)
			}
		case err == nil:
			src, err = native.DecodeBitmap(raw)
		}
		window.Update(func() {
			if a.tasks.jobID != jobID || a.tasks.imageID != artifact.ID || a.tasks.imageRevision != artifact.Revision {
				return
			}
			if err != nil {
				a.tasks.imageError = "无法预览这张截图，可另存为后查看"
				return
			}
			a.tasks.image = src
		})
	}()
}

func imageExtension(contentType string) string {
	switch contentType {
	case "image/png":
		return "png"
	case "image/jpeg":
		return "jpg"
	case "image/gif":
		return "gif"
	case "image/bmp":
		return "bmp"
	case "image/webp":
		return "webp"
	case "image/tiff":
		return "tiff"
	default:
		return "bin"
	}
}
