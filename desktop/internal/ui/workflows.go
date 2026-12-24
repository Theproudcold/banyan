package ui

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"banyan/internal/protocol"
	native "github.com/egoist/mygo/ui"
)

type workflowStageForm struct {
	id                              int
	name, agent, model, node, notes string
}

type workflowForm struct {
	mode, repo, notes            string
	overlay, stopOnFailure, pass bool
	stages                       []workflowStageForm
	nextStage                    int
}

func newWorkflowForm() workflowForm {
	return workflowForm{
		mode: protocol.WorkflowRelay, stopOnFailure: true, pass: true,
		stages: []workflowStageForm{{id: 1}}, nextStage: 2,
	}
}

func (form workflowForm) request(nodes []state.Node) (protocol.WorkflowRequest, error) {
	req := protocol.WorkflowRequest{
		Mode: form.mode, RepoPath: strings.TrimSpace(form.repo), Prompt: strings.TrimSpace(form.notes),
		IncludeOverlay: form.overlay, StopOnFailure: &form.stopOnFailure, PassSummary: &form.pass,
	}
	switch {
	case req.Mode != protocol.WorkflowRelay && req.Mode != protocol.WorkflowFanout:
		return req, errors.New("请选择工作流模式")
	case req.RepoPath == "":
		return req, errors.New("请填写主机上的仓库路径")
	case len(form.stages) == 0 || len(form.stages) > 64:
		return req, errors.New("请添加 1 到 64 个阶段")
	}
	for i, stage := range form.stages {
		agent := strings.TrimSpace(stage.agent)
		if !taskAgentName.MatchString(agent) || strings.Contains(agent, "..") {
			return req, fmt.Errorf("请选择第 %d 个阶段的 Agent", i+1)
		}
		notes := strings.TrimSpace(stage.notes)
		if req.Prompt == "" && notes == "" {
			return req, fmt.Errorf("请填写共享任务说明或第 %d 个阶段的说明", i+1)
		}
		if stage.node != "" && !slices.ContainsFunc(nodes, func(node state.Node) bool {
			return node.ID == stage.node && acceptingTasks(node)
		}) {
			return req, fmt.Errorf("第 %d 个阶段的设备已离线、暂停或并发已满，请重新选择", i+1)
		}
		req.Stages = append(req.Stages, protocol.WorkflowStageSpec{
			Name: strings.TrimSpace(stage.name), Agent: agent, Model: strings.TrimSpace(stage.model), Prompt: notes,
			Selector: protocol.ScheduleSelector{TargetNode: stage.node},
		})
	}
	return req, nil
}

func workflowModeLabel(mode string) string {
	switch mode {
	case protocol.WorkflowRelay:
		return "顺序接力"
	case protocol.WorkflowFanout:
		return "并行对比"
	default:
		return mode
	}
}

func (a *App) workflowFields(c *native.Context, snap state.AppSnapshot) {
	form, busy := &a.tasks.form.workflow, snap.Submitting
	modes := []string{protocol.WorkflowRelay, protocol.WorkflowFanout}
	mode := max(0, slices.Index(modes, form.mode))
	if smoothSegmented(c, "workflow-mode", &mode, "工作流模式", busy, workflowModeLabel(modes[0]), workflowModeLabel(modes[1])).Changed() {
		form.mode = modes[mode]
	}
	a.taskRepository(c, snap, &form.repo)
	native.Checkbox(c, &form.overlay, "带上未提交改动").Disabled(busy)
	formArea(c, "共享任务说明", &form.notes, 92, busy)
	if form.mode == protocol.WorkflowRelay {
		native.Row(c).Gap(theme.Space3).Wrap().Children(func() {
			native.Checkbox(c, &form.stopOnFailure, "失败即停").Disabled(busy)
			native.Checkbox(c, &form.pass, "传递摘要").Disabled(busy)
		})
	}
	subheading(c, "阶段")
	edited, delta := -1, 0
	for i := range form.stages {
		stage := &form.stages[i]
		card(c.Key(stage.id)).FillWidth().Padding(theme.Space3).Children(func() {
			native.Row(c).Gap(theme.Space2).AlignItems(native.Center).Wrap().Children(func() {
				text(c, fmt.Sprintf("阶段 %d", i+1)).Grow(1)
				if secondary(c, "上移", busy || i == 0) {
					edited, delta = i, -1
				}
				if secondary(c, "下移", busy || i+1 == len(form.stages)) {
					edited, delta = i, 1
				}
				if secondary(c, "删除", busy || len(form.stages) == 1) {
					edited, delta = i, 0
				}
			})
			formText(c, "阶段名称（可选）", &stage.name, busy)
			text(c, "目标设备")
			if node, changed := selectValue(c, "目标设备", stage.node, deviceChoices(snap, "自动选择设备", stage.node, true), busy); changed {
				stage.node = node
			}
			options, fallback := taskAgentChoices(snap.Nodes, stage.node)
			if stage.agent == "" {
				stage.agent = fallback
			}
			if !slices.ContainsFunc(options, func(agent choice) bool { return agent.value == stage.agent }) {
				options = append(options, choice{stage.agent, stage.agent + " · 未检测到"})
			}
			text(c, "Agent")
			if agent, changed := selectValue(c, "Agent", stage.agent, options, busy); changed {
				stage.agent = agent
			}
			formText(c, "模型（可选）", &stage.model, busy)
			formArea(c, "阶段说明（可选，覆盖共享说明）", &stage.notes, 72, busy)
		})
	}
	if edited >= 0 {
		if delta == 0 {
			form.stages = slices.Delete(form.stages, edited, edited+1)
		} else {
			form.stages[edited], form.stages[edited+delta] = form.stages[edited+delta], form.stages[edited]
		}
	}
	if secondary(c, "+ 添加阶段", busy || len(form.stages) >= 64) {
		form.stages = append(form.stages, workflowStageForm{id: form.nextStage})
		form.nextStage++
	}
}

func (a *App) workflowList(c *native.Context, snap state.AppSnapshot, scroll bool) {
	taskListRows(c, "workflow-list", scroll, func() {
		if len(snap.Workflows) == 0 && snap.WorkflowsError == "" {
			emptyState(c, iconPipeline, "暂无工作流", "新建顺序接力或并行对比任务后会显示在这里", "", nil)
			return
		}
		for _, flow := range snap.Workflows {
			label, colors := jobStatus(flow.Status)
			selected := snap.SelectedWorkflowID == flow.WorkflowID
			modeLabel := workflowModeLabel(flow.Mode)
			entry := taskListEntry(c.Key(flow.WorkflowID), modeLabel+"，"+label, selected)
			entry.Children(func() {
				native.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
					native.Row(c).Gap(5).AlignItems(native.Center).Children(func() {
						native.Text(c, modeLabel).TextColor(rowTitleColor(c, selected)).
							FontSize(theme.Small).FontWeight(650).Grow(1).MinWidth(0).MaxLines(1)
						statusDot(c, label, colors)
					})
					muted(c, flow.RepoPath).MaxLines(1)
					muted(c, fmt.Sprintf("%d 个阶段 · %d 个冲突文件", flow.StageCount, flow.ConflictCount)).MaxLines(1)
				})
			})
			if entry.Clicked() {
				a.tasks.narrowDetail = true
				a.store.SelectWorkflow(flow.WorkflowID)
				c.Invalidate()
			}
		}
	})
	taskPager(c, snap.WorkflowsOffset, snap.WorkflowsTotal, state.WorkflowsPerPage, snap.Connection == state.Connected, a.store.WorkflowPage)
}

func (a *App) workflowDetail(c *native.Context, snap state.AppSnapshot) {
	card(c.Key(snap.SelectedWorkflowID)).FillWidth().MinWidth(0).Gap(theme.Space2).Children(func() {
		banner(c, snap.SelectedWorkflowError, caution)
		flow := snap.SelectedWorkflow
		if flow == nil {
			if snap.SelectedWorkflowID == "" {
				emptyState(c, iconPipeline, "选择一个工作流", "查看各阶段执行设备、改动文件与冲突情况", "", nil)
			} else if snap.SelectedWorkflowError == "" {
				busyLine(c, "正在读取工作流…")
			}
			return
		}
		label, colors := jobStatus(flow.Status)
		native.Row(c).FillWidth().Gap(theme.Space2).AlignItems(native.Center).Wrap().Children(func() {
			subheading(c, workflowModeLabel(flow.Mode)).Grow(1)
			statusPill(c, label, colors)
			if !flow.Terminal() && flow.Status != protocol.Cancelling && canManageCluster(snap) &&
				danger(c, "停止工作流", clusterDisabled(snap)) {
				a.confirm("停止工作流", "将取消正在运行的阶段并停止派发。", "停止工作流", func() {
					a.store.CancelWorkflow(flow.WorkflowID)
				})
			}
		})
		muted(c, flow.RepoPath).Selectable()
		clusterNotice(c, snap, state.AdminWorkflow)
		banner(c, flow.Error, bad)
		for _, stage := range flow.Stages {
			insetRow(c.Key(stage.Index)).FillWidth().Padding(theme.Space3).Children(func() {
				native.Column(c).FillWidth().MinWidth(0).Gap(theme.Space2).Children(func() {
					native.Row(c).FillWidth().Gap(theme.Space2).AlignItems(native.Center).Wrap().Children(func() {
						subheading(c, cmp.Or(stage.Name, fmt.Sprintf("阶段 %d", stage.Index+1))).Grow(1)
						label, colors := jobStatus(stage.Status)
						statusDot(c, label, colors)
						if stage.JobID != "" && secondary(c, "查看调用", false) {
							a.store.OpenWorkflowJob(stage.JobID)
						}
					})
					meta := []string{remoteAgentTitle(stage.Agent, stage.Model)}
					if stage.NodeID != "" {
						meta = append(meta, nodeName(snap, stage.NodeID))
					}
					if stage.DurationMS > 0 {
						meta = append(meta, (time.Duration(stage.DurationMS) * time.Millisecond).String())
					}
					muted(c, strings.Join(meta, " · "))
					if stage.Summary != "" {
						text(c, stage.Summary).Selectable()
					}
					banner(c, stage.Error, bad)
					for _, line := range stage.ErrorHighlights {
						muted(c, line).Selectable()
					}
					if len(stage.ChangedFiles) > 0 {
						text(c, fmt.Sprintf("变更文件（%d）", len(stage.ChangedFiles))).FontWeight(550)
						for _, file := range stage.ChangedFiles {
							muted(c, file).Font(theme.Mono).Selectable()
						}
					}
				})
			})
		}
		if len(flow.FileOverlaps) > 0 {
			subheading(c, fmt.Sprintf("冲突文件（%d）", len(flow.FileOverlaps)))
			for _, overlap := range flow.FileOverlaps {
				insetRow(c.Key(overlap.Path)).Padding(theme.Space2, theme.Space3).Children(func() {
					native.Column(c).FillWidth().Gap(2).Children(func() {
						text(c, overlap.Path).Font(theme.Mono).Selectable()
						muted(c, strings.Join(overlap.Stages, "、"))
					})
				})
			}
		}
	})
}
