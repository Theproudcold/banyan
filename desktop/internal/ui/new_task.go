package ui

import (
	"fmt"
	"regexp"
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
	agentOverlay, agentChosen                         bool
	kind, target                                      string
	agent, model                                      string
	command, args, dir, capabilities                  string
	pipelineRepo, agentRepo, prompt, sandbox, timeout string
	steps                                             []taskStep
	nextStep                                          int
	submitted, reply                                  uint64
	error                                             string
	workflow                                          workflowForm
}

func newTaskForm() taskForm {
	return taskForm{
		open: true, kind: protocol.RemoteAgent, agent: "codex", sandbox: "workspace-write", timeout: "600",
		steps: []taskStep{{id: 1}}, nextStep: 2, workflow: newWorkflowForm(),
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

const taskKindWorkflow = "workflow"

var taskKinds = []string{protocol.RemoteAgent, taskKindWorkflow, protocol.Pipeline, protocol.Command}

var builtinAgentNames = []string{"codex", "claude", "gemini", "opencode", "aider", "qwen", "kimi"}

var taskAgentName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func taskAgentChoices(nodes []state.Node, target string) (options []choice, defaultAgent string) {
	statuses := make(map[string]string)
	for _, node := range nodes {
		if !acceptingTasks(node) || target != "" && node.ID != target {
			continue
		}
		for _, agent := range node.Agents {
			if agent.Name == "" || statuses[agent.Name] == protocol.AgentReady {
				continue
			}
			switch agent.Status {
			case protocol.AgentReady:
				options = append(options, choice{agent.Name, agent.Name})
				statuses[agent.Name] = protocol.AgentReady
			case protocol.AgentDegraded:
				statuses[agent.Name] = protocol.AgentDegraded
			}
		}
	}
	defaultAgent = "codex"
	if len(options) > 0 {
		defaultAgent = options[0].value
	}
	for _, name := range builtinAgentNames {
		switch statuses[name] {
		case protocol.AgentReady:
			continue
		case protocol.AgentDegraded:
			options = append(options, choice{name, name + " · 未就绪"})
		default:
			options = append(options, choice{name, name + " · 未检测到"})
		}
	}
	return options, defaultAgent
}

// Only offer a retry when the command editor can preserve the request.
func retryCommand(job protocol.JobRecord) (taskForm, bool) {
	r := job.Request
	if job.Status != protocol.Failed || r.Kind != protocol.Command || r.Command == "" || r.Shell != "" ||
		len(r.Env) > 0 || r.Stdin != "" || r.GUIExclusive || r.TimeoutSec != 0 || len(r.Payload) > 0 ||
		r.Selector.OS != "" || r.Selector.RequirePlugin != "" || r.Selector.Strategy != "" ||
		slices.ContainsFunc(r.Args, func(s string) bool { return s == "" || strings.ContainsAny(s, "\r\n") }) {
		return taskForm{}, false
	}
	form := newTaskForm()
	form.kind, form.target, form.command = protocol.Command, job.NodeID, r.Command
	form.dir, form.args, form.capabilities = r.Dir, strings.Join(r.Args, "\n"), strings.Join(r.Selector.RequireCaps, ", ")
	form.advanced = form.dir != "" || form.capabilities != ""
	return form, true
}

func taskAvailability(snap state.AppSnapshot, form *taskForm) (string, bool) {
	if snap.Paused {
		return "集群已暂停接单，请先恢复调度", false
	}
	ready, available := 0, 0
	for _, group := range deviceGroups(snap) {
		for _, node := range group {
			if !acceptingTasks(*node) || !canDispatchTo(snap, node.ID) || form.target != "" && node.ID != form.target {
				continue
			}
			available++
			if form.kind != protocol.RemoteAgent || slices.Contains(node.Capabilities, "agent:"+form.agent) ||
				slices.ContainsFunc(node.Agents, func(agent protocol.AgentStatus) bool {
					return agent.Name == form.agent && agent.Status == protocol.AgentReady
				}) {
				ready++
				break
			}
		}
	}
	if available == 0 {
		if form.target != "" {
			return "所选设备已离线、暂停或并发已满，请重新选择", false
		}
		return "没有可接单的设备，请检查连接、接单状态及并发上限", false
	}
	if ready == 0 {
		return "未检测到已就绪的 " + form.agent + "，请检查设备能力或切换 Agent", false
	}
	if form.target != "" {
		return "设备可接单", true
	}
	return fmt.Sprintf("%d 台设备可接单，主机将按负载选择", ready), true
}

func (a *App) newTaskDialog(c *native.Context, snap state.AppSnapshot) {
	form := &a.tasks.form
	modalDialog(c, "new-task", &form.open, func() {
		native.Column(c).Width(640).MaxWidthPercent(100).MinHeight(0).Gap(theme.Space3).Children(func() {
			subheading(c, "新建任务")
			kind := max(0, slices.Index(taskKinds, form.kind))
			if smoothSegmented(c, "task-kind", &kind, "任务类型", snap.Submitting, "远程 Agent", "工作流", "流水线", "单条命令").Changed() {
				form.kind = taskKinds[kind]
			}
			banner(c, form.error, bad)
			ready := !snap.Paused && !snap.GlobalDrain
			operatorBlocked := snap.Access.Scope == "operator" && form.kind != protocol.Command
			switch {
			case form.kind == taskKindWorkflow:
				switch {
				case snap.Paused:
					ready = false
					banner(c, "集群已暂停接单，请先恢复调度", caution)
				case snap.GlobalDrain:
					ready = false
					banner(c, "集群处于全局维护中，暂时无法派发", caution)
				case !canManageCluster(snap):
					ready = false
					banner(c, "当前权限仅支持提交单条命令", caution)
				}
			case operatorBlocked:
				ready = false
				banner(c, "当前权限仅支持提交单条命令", caution)
			}
			_, height := c.Size()
			scrollHeight := min(560, max(220, height-250))
			native.Scroll(c).FillWidth().Height(scrollHeight).MinHeight(0).Children(func() {
				native.Column(c).FillWidth().Gap(theme.Space3).Padding(0, 8, theme.Space2, 8).Children(func() {
					if form.kind != taskKindWorkflow {
						text(c, "目标设备")
						if target, changed := selectValue(c, "目标设备", form.target, deviceChoices(snap, "自动选择设备", form.target, true), snap.Submitting); changed {
							form.target = target
							form.agentChosen = false
						}
					}
					native.Column(c.Key(form.kind)).FillWidth().Gap(theme.Space3).Children(func() {
						switch form.kind {
						case taskKindWorkflow:
							a.workflowFields(c, snap)
						case protocol.Pipeline:
							a.taskRepository(c, snap, &form.pipelineRepo)
							native.Checkbox(c, &form.overlay, "带上未提交改动").Disabled(snap.Submitting)
							a.pipelineSteps(c, snap)
						case protocol.RemoteAgent:
							agents, defaultAgent := taskAgentChoices(snap.Nodes, form.target)
							if !form.agentChosen {
								form.agent = defaultAgent
							}
							if !slices.ContainsFunc(agents, func(option choice) bool { return option.value == form.agent }) {
								agents = append(agents, choice{form.agent, form.agent + " · 未检测到"})
							}
							text(c, "Agent")
							if agent, changed := selectValue(c, "Agent", form.agent, agents, snap.Submitting); changed {
								form.agent, form.agentChosen = agent, true
							}
							formAreaPlaceholder(c, "任务说明", "描述希望 Agent 完成的目标或改动范围…", &form.prompt, 112, snap.Submitting)
							a.taskRepository(c, snap, &form.agentRepo)
							native.Checkbox(c, &form.agentOverlay, "带上未提交改动").Disabled(snap.Submitting)
							native.Collapsible(c, "更多选项", &form.advanced, func() {
								formTextPlaceholder(c, "模型（可选）", "留空使用默认模型", &form.model, snap.Submitting)
								text(c, "沙箱模式")
								if sandbox, changed := selectValue(c, "沙箱模式", form.sandbox, sandboxes, snap.Submitting); changed {
									form.sandbox = sandbox
								}
								formTextPlaceholder(c, "超时秒数", "600", &form.timeout, snap.Submitting)
							})
							if !form.advanced {
								for _, mode := range sandboxes {
									if mode.value == form.sandbox {
										muted(c, mode.label+" · 超时 "+form.timeout+" 秒").FontSize(13)
									}
								}
							}
						default:
							formTextPlaceholder(c, "命令", "例如 go test ./...", &form.command, snap.Submitting)
							formAreaPlaceholder(c, "参数（每行一项）", "每行填写一个参数", &form.args, 90, snap.Submitting)
							native.Collapsible(c, "更多选项", &form.advanced, func() {
								native.Column(c).FillWidth().Gap(theme.Space2).Children(func() {
									formTextPlaceholder(c, "工作目录（可选）", "留空使用设备默认工作目录", &form.dir, snap.Submitting)
									formTextPlaceholder(c, "设备标签（可选，逗号分隔）", "例如 gpu, docker", &form.capabilities, snap.Submitting)
								})
							})
						}
					})
				})
			})
			native.Box(c).FillWidth().Height(1).Background(paletteOf(c).Line)
			if form.kind != taskKindWorkflow && !operatorBlocked {
				var hint string
				hint, ready = taskAvailability(snap, form)
				if ready {
					statusDot(c, hint, good)
				} else {
					banner(c, hint, caution)
				}
			}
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
				if action(c, "提交任务", iconArrow, true, !ready || snap.Submitting || form.uncertain || snap.Connection != state.Connected) {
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
	if form.kind == taskKindWorkflow {
		req, err := form.workflow.request(snap.Nodes)
		if err != nil {
			form.error = err.Error()
			return
		}
		a.store.SubmitWorkflow(req)
		form.submitted = snap.Revision
		return
	}
	selector := protocol.ScheduleSelector{TargetNode: form.target}
	if form.target != "" && !slices.ContainsFunc(snap.Nodes, func(node state.Node) bool {
		return node.ID == form.target && acceptingTasks(node)
	}) {
		form.error = "所选设备已离线、暂停或并发已满，请重新选择"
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
	case protocol.RemoteAgent:
		agent := strings.TrimSpace(form.agent)
		if agent == "" {
			form.error = "请选择 Agent"
			return
		}
		if !taskAgentName.MatchString(agent) || strings.Contains(agent, "..") {
			form.error = "Agent 名称无效"
			return
		}
		repo, prompt := strings.TrimSpace(form.agentRepo), strings.TrimSpace(form.prompt)
		if repo == "" || prompt == "" {
			form.error = "请填写主机上的仓库路径和任务说明"
			return
		}
		timeout, err := strconv.Atoi(strings.TrimSpace(form.timeout))
		if err != nil || timeout < 1 || timeout > 86400 {
			form.error = "超时秒数须在 1 到 86400 之间"
			return
		}
		a.store.SubmitAgent(protocol.RemoteAgentRequest{Agent: agent, RepoPath: repo, IncludeOverlay: form.agentOverlay, Prompt: prompt,
			Model: strings.TrimSpace(form.model), TimeoutSec: timeout, Sandbox: form.sandbox, Selector: selector})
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
