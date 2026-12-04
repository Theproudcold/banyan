package ui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"banyan/internal/protocol"
	native "github.com/egoist/mygo/ui"
)

type taskStep struct {
	id                  int
	name, command, args string
}

type taskForm struct {
	open, overlay, uncertain, advanced                bool
	kind, target                                      string
	command, args, dir, capabilities                  string
	pipelineRepo, codexRepo, prompt, sandbox, timeout string
	steps                                             []taskStep
	nextStep                                          int
	submitted, reply                                  uint64
	error                                             string
}

func newTaskForm() taskForm {
	return taskForm{
		open: true, kind: protocol.RemoteCodex, sandbox: "workspace-write", timeout: "600",
		steps: []taskStep{{id: 1}}, nextStep: 2,
	}
}

func (view *tasksView) acceptSubmission(snap state.AppSnapshot) {
	form := &view.form
	if form.submitted == 0 || snap.Submission.Revision <= form.submitted || snap.Submission.Revision == form.reply {
		return
	}
	form.reply = snap.Submission.Revision
	if snap.Submission.Error != "" {
		form.error, form.uncertain = snap.Submission.Error, snap.Submission.Uncertain
		return
	}
	*form = taskForm{}
}

var sandboxes = []choice{
	{"workspace-write", "仅工作区可写"}, {"read-only", "只读"}, {"danger-full-access", "完全权限"},
}

var taskKinds = []string{protocol.RemoteCodex, protocol.Pipeline, protocol.Command}

func (a *App) newTaskDialog(c *native.Context, snap state.AppSnapshot) {
	form := &a.tasks.form
	width, height := c.Size()
	native.Modal(c.Key("new-task"), &form.open, func() {
		native.Column(c).Width(min(640, width-64)).Gap(theme.Space3).Children(func() {
			subheading(c, "新建任务")
			kind := max(0, slices.Index(taskKinds, form.kind))
			if native.Segmented(c.Key("task-kind"), &kind, "远程 Codex", "流水线", "单条命令（调试）").
				Label("任务类型").Disabled(snap.Submitting).Changed() {
				form.kind = taskKinds[kind]
			}
			banner(c, form.error, bad)
			native.Scroll(c).FillWidth().Height(min(620, max(0, height-230))).Children(func() {
				native.Column(c).FillWidth().Gap(theme.Space3).Padding(0, 8).Children(func() {
					text(c, "目标设备")
					if target, changed := selectValue(c, "目标设备", form.target, deviceChoices(snap, "自动选择设备", form.target, true), snap.Submitting); changed {
						form.target = target
					}
					native.Column(c.Key(form.kind)).FillWidth().Gap(theme.Space3).Children(func() {
						switch form.kind {
						case protocol.Pipeline:
							a.taskRepository(c, snap, &form.pipelineRepo)
							native.Checkbox(c, &form.overlay, "带上未提交改动").Disabled(snap.Submitting)
							a.pipelineSteps(c, snap)
						case protocol.RemoteCodex:
							a.taskRepository(c, snap, &form.codexRepo)
							formArea(c, "任务说明", &form.prompt, 124, snap.Submitting)
							text(c, "沙箱模式")
							if sandbox, changed := selectValue(c, "沙箱模式", form.sandbox, sandboxes, snap.Submitting); changed {
								form.sandbox = sandbox
							}
							formText(c, "超时秒数", &form.timeout, snap.Submitting)
						default:
							formText(c, "命令", &form.command, snap.Submitting)
							formArea(c, "参数（每行一项）", &form.args, 90, snap.Submitting)
							native.Collapsible(c, "更多选项", &form.advanced, func() {
								native.Column(c).FillWidth().Gap(theme.Space2).Children(func() {
									formText(c, "工作目录（可选）", &form.dir, snap.Submitting)
									formText(c, "设备标签（可选，逗号分隔）", &form.capabilities, snap.Submitting)
								})
							})
						}
					})
				})
			})
			native.Row(c).Justify(native.End).AlignItems(native.Center).Gap(theme.Space2).Wrap().Children(func() {
				if secondary(c, "关闭", snap.Submitting) {
					form.open = false
				}
				if form.uncertain {
					if secondary(c, "刷新并返回任务列表", false) {
						form.uncertain, form.open = false, false
						a.tasks.narrowDetail = false
						a.store.RefreshJobs()
					}
				}
				if snap.Submitting {
					busyLine(c, "正在提交…")
				}
				if action(c, "提交任务", iconArrow, true, snap.Submitting || form.uncertain || snap.Connection != state.Connected) {
					a.submitTask(snap)
				}
			})
		})
	})
}

func (a *App) taskRepository(c *native.Context, snap state.AppSnapshot, path *string) {
	a.pathField(c, "主机上的仓库路径", path, snap.Submitting, func() {
		form, revision := &a.tasks.form, a.tasks.formRevision
		kind := form.kind
		a.pickPath("选择仓库目录", *path, true, nil, func(selected string) {
			if a.tasks.formRevision == revision && form.open && form.kind == kind {
				*path = selected
			}
		})
	})
	if !snap.Runtime.HubRunning {
		muted(c, "请填写主机上可访问的路径")
	}
}

func (a *App) pipelineSteps(c *native.Context, snap state.AppSnapshot) {
	form := &a.tasks.form
	subheading(c, "步骤")
	index, move := -1, 0
	for i := range form.steps {
		step := &form.steps[i]
		card(c.Key(step.id)).FillWidth().Padding(theme.Space3).Children(func() {
			native.Row(c).Gap(theme.Space2).Wrap().AlignItems(native.Center).Children(func() {
				text(c, fmt.Sprintf("步骤 %d", i+1)).Grow(1)
				if secondary(c, "上移", snap.Submitting || i == 0) {
					index, move = i, -1
				}
				if secondary(c, "下移", snap.Submitting || i+1 == len(form.steps)) {
					index, move = i, 1
				}
				if secondary(c, "删除", snap.Submitting || len(form.steps) == 1) {
					index, move = i, 0
				}
			})
			formText(c, "名称", &step.name, snap.Submitting)
			formText(c, "命令", &step.command, snap.Submitting)
			formArea(c, "参数（每行一项）", &step.args, 72, snap.Submitting)
		})
	}
	if index >= 0 {
		if move == 0 {
			form.steps = slices.Delete(form.steps, index, index+1)
		} else {
			form.steps[index], form.steps[index+move] = form.steps[index+move], form.steps[index]
		}
	}
	if secondary(c, "+ 添加步骤", snap.Submitting || len(form.steps) >= 64) {
		form.steps = append(form.steps, taskStep{id: form.nextStep})
		form.nextStep++
	}
}

func (a *App) submitTask(snap state.AppSnapshot) {
	form := &a.tasks.form
	form.error = ""
	selector := protocol.ScheduleSelector{TargetNode: form.target}
	if form.target != "" && !slices.ContainsFunc(snap.Nodes, func(node state.Node) bool {
		return node.ID == form.target && node.Online
	}) {
		form.error = "所选设备已离线，请重新选择"
		return
	}
	switch form.kind {
	case protocol.Pipeline:
		repo := strings.TrimSpace(form.pipelineRepo)
		if repo == "" && form.overlay {
			form.error = "带上未提交改动时需要填写主机上的仓库路径"
			return
		}
		steps := make([]protocol.PipelineStep, len(form.steps))
		for i, step := range form.steps {
			command := strings.TrimSpace(step.command)
			if command == "" {
				form.error = fmt.Sprintf("请填写步骤 %d 的命令", i+1)
				return
			}
			steps[i] = protocol.PipelineStep{Name: strings.TrimSpace(step.name), Command: command, Args: argumentLines(step.args)}
		}
		a.store.SubmitPipeline(protocol.PipelineRequest{RepoPath: repo, IncludeOverlay: form.overlay, Selector: selector, Steps: steps})
	case protocol.RemoteCodex:
		repo, prompt := strings.TrimSpace(form.codexRepo), strings.TrimSpace(form.prompt)
		if repo == "" || prompt == "" {
			form.error = "请填写主机上的仓库路径和任务说明"
			return
		}
		timeout, err := strconv.Atoi(strings.TrimSpace(form.timeout))
		if err != nil || timeout < 1 || timeout > 86400 {
			form.error = "超时秒数须在 1 到 86400 之间"
			return
		}
		a.store.SubmitCodex(protocol.RemoteCodexRequest{RepoPath: repo, Prompt: prompt, TimeoutSec: timeout, Sandbox: form.sandbox, Selector: selector})
	default:
		command := strings.TrimSpace(form.command)
		if command == "" {
			form.error = "请填写命令"
			return
		}
		selector.RequireCaps = strings.FieldsFunc(form.capabilities, func(r rune) bool {
			return r == ',' || r == '，' || r == ' ' || r == '\t'
		})
		a.store.SubmitCommand(protocol.JobRequest{
			Kind: protocol.Command, Command: command, Args: argumentLines(form.args),
			Dir: strings.TrimSpace(form.dir), Selector: selector,
		})
	}
	form.submitted = snap.Revision
}
