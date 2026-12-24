package hub

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"
	"unicode"

	"banyan/internal/atomicfile"
	"banyan/internal/config"
	"banyan/internal/gitsync"
	"banyan/internal/logclean"
	"banyan/internal/protocol"
)

const (
	routerHistoryLimit = 200
	routerDedupeLimit  = 512
	routerSummaryLimit = 2000
	routerTextLimit    = 16 << 10
	maxRouterThreads   = 500
)

type routerState struct {
	Threads  map[string]protocol.ThreadSubscription `json:"threads"`
	Triggers []protocol.TriggerRecord               `json:"triggers"`
	Keys     []string                               `json:"dedupe_keys"`
	Stats    protocol.RouterStats                   `json:"stats"`
}

type residentRouter struct {
	persistMu sync.Mutex
	mu        sync.Mutex
	state     routerState
	dirty     bool
	persistCh chan struct{}
	path      string
	keys      map[string]struct{}
	pending   map[string]struct{}      // in-flight dedupe keys
	busy      map[string]chan struct{} // in-flight thread operations
	enabled   bool
	rules     []compiledRouterRule
	schedules []routerSchedule
	repos     map[string]string
	timeout   time.Duration
	decider   RouterDecider
	ctx       context.Context
	cancel    context.CancelFunc
	runs      sync.WaitGroup
}

type compiledRouterRule struct {
	config.RouterRule
	include  []*regexp.Regexp
	exclude  []*regexp.Regexp
	prompt   *template.Template
	cooldown time.Duration
}

type routerSchedule struct {
	config.ScheduleTriggerConfig
	interval time.Duration
}

func routerEnabled(value *bool) bool { return value == nil || *value }

func routerDuration(field string, seconds int) (time.Duration, error) {
	if seconds < 0 || int64(seconds) > (1<<63-1)/int64(time.Second) {
		return 0, fmt.Errorf("%s must be a non-negative duration in seconds", field)
	}
	return time.Duration(seconds) * time.Second, nil
}

func compileRouterRule(spec config.RouterRule) (compiledRouterRule, error) {
	rule := compiledRouterRule{RouterRule: spec}
	switch spec.WorkflowMode {
	case "", protocol.WorkflowRelay, protocol.WorkflowFanout:
	default:
		return rule, errors.New("workflow_mode must be empty, relay, or fanout")
	}
	for _, group := range []struct {
		field    string
		patterns []string
		dst      *[]*regexp.Regexp
	}{
		{"include_patterns", spec.IncludePatterns, &rule.include},
		{"exclude_patterns", spec.ExcludePatterns, &rule.exclude},
	} {
		for _, pattern := range group.patterns {
			re, err := regexp.Compile(pattern)
			if err != nil {
				return rule, fmt.Errorf("%s: %w", group.field, err)
			}
			*group.dst = append(*group.dst, re)
		}
	}
	var err error
	rule.cooldown, err = routerDuration("cooldown_sec", spec.CooldownSec)
	if err != nil {
		return rule, err
	}
	if spec.PromptTemplate != "" {
		rule.prompt, err = template.New(spec.Name).Parse(spec.PromptTemplate)
		if err != nil {
			return rule, fmt.Errorf("prompt_template: %w", err)
		}
	}
	return rule, nil
}

func openRouter(dataDir string, cfg config.RouterConfig) (*residentRouter, error) {
	router := &residentRouter{
		enabled: routerEnabled(cfg.Enabled), repos: maps.Clone(cfg.Repos),
		persistCh: make(chan struct{}, 1),
		path:      filepath.Join(dataDir, "router", "threads.json"),
		keys:      make(map[string]struct{}), pending: make(map[string]struct{}), busy: make(map[string]chan struct{}),
	}
	names := make(map[string]bool)
	for i, spec := range cfg.Rules {
		spec.Name = cmp.Or(strings.TrimSpace(spec.Name), fmt.Sprintf("rule-%d", i+1))
		if names[spec.Name] {
			return nil, fmt.Errorf("duplicate router rule name %q", spec.Name)
		}
		names[spec.Name] = true
		rule, err := compileRouterRule(spec)
		if err != nil {
			return nil, fmt.Errorf("rule %q: %w", spec.Name, err)
		}
		router.rules = append(router.rules, rule)
	}
	for _, schedule := range cfg.Schedules {
		interval, err := routerDuration("interval_sec", schedule.IntervalSec)
		if err != nil {
			return nil, fmt.Errorf("schedule %q: %w", schedule.Name, err)
		}
		if routerEnabled(schedule.Enabled) && interval > 0 {
			router.schedules = append(router.schedules, routerSchedule{schedule, interval})
		}
	}
	timeout, err := routerDuration("llm_timeout_sec", cfg.LLMTimeoutSec)
	if err != nil {
		return nil, err
	}
	router.timeout = cmp.Or(timeout, 20*time.Second)
	raw, err := os.ReadFile(router.path)
	if err == nil {
		if err := json.Unmarshal(raw, &router.state); err != nil {
			return nil, fmt.Errorf("load router state: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if router.state.Threads == nil {
		router.state.Threads = make(map[string]protocol.ThreadSubscription)
	}
	router.state.Triggers = slices.Clone(router.state.Triggers[max(0, len(router.state.Triggers)-routerHistoryLimit):])
	router.state.Keys = slices.Clone(router.state.Keys[max(0, len(router.state.Keys)-routerDedupeLimit):])
	for _, key := range router.state.Keys {
		router.keys[key] = struct{}{}
	}
	if strings.TrimSpace(cfg.LLMBaseURL) != "" && strings.TrimSpace(cfg.LLMModel) != "" {
		router.decider, err = newHTTPRouterDecider(cfg, router.timeout)
		if err != nil {
			return nil, err
		}
	}
	router.ctx, router.cancel = context.WithCancel(context.Background())
	router.runs.Go(router.persistLoop)
	return router, nil
}

// Lock hierarchy: hub.mu -> router.mu, and router.persistMu -> router.mu.
// Disk writes always execute under persistMu with router.mu released.
func (router *residentRouter) persist() error {
	router.persistMu.Lock()
	defer router.persistMu.Unlock()
	router.mu.Lock()
	if !router.dirty {
		router.mu.Unlock()
		return nil
	}
	raw, err := json.Marshal(router.state)
	if err != nil {
		router.mu.Unlock()
		return err
	}
	router.dirty = false
	router.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(router.path), 0o700); err != nil {
		router.mu.Lock()
		router.dirty = true
		router.mu.Unlock()
		return err
	}
	if err := atomicfile.WritePrivate(router.path, append(raw, '\n')); err != nil {
		router.mu.Lock()
		router.dirty = true
		router.mu.Unlock()
		return err
	}
	return nil
}

func (router *residentRouter) persistLoop() {
	for {
		select {
		case <-router.ctx.Done():
			return
		case <-router.persistCh:
			_ = router.persist()
		}
	}
}

func (router *residentRouter) close() {
	router.mu.Lock()
	router.cancel()
	router.mu.Unlock()
	router.runs.Wait()
	_ = router.persist()
	if decider, ok := router.decider.(*httpRouterDecider); ok {
		decider.client.CloseIdleConnections()
	}
}

// Only one trigger or state change per thread may make routing decisions at a time.
func (router *residentRouter) lockThread(ctx context.Context, ref string) (func(), error) {
	for ctx.Err() == nil {
		router.mu.Lock()
		if err := router.ctx.Err(); err != nil {
			router.mu.Unlock()
			return nil, err
		}
		wait, exists := router.busy[ref]
		if !exists {
			wait = make(chan struct{})
			router.busy[ref] = wait
			router.mu.Unlock()
			return func() {
				router.mu.Lock()
				delete(router.busy, ref)
				close(wait)
				router.mu.Unlock()
			}, nil
		}
		router.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
		case <-router.ctx.Done():
			return nil, router.ctx.Err()
		}
	}
	return nil, ctx.Err()
}

func cleanTriggerText(text string, limit int) string {
	var clean strings.Builder
	for _, r := range strings.TrimSpace(text) {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			continue
		}
		if limit == 0 {
			break
		}
		clean.WriteRune(r)
		limit--
	}
	return strings.TrimSpace(clean.String())
}

func normalizeTrigger(event protocol.TriggerEvent, id string) protocol.TriggerEvent {
	clean := protocol.CleanSessionText
	event.Source = strings.ToLower(clean(event.Source, 64))
	event.EventType = clean(event.EventType, 128)
	event.ThreadRef = cmp.Or(clean(event.ThreadRef, 128), event.Source+":"+id[:12])
	event.Repo = clean(event.Repo, 256)
	event.RepoPath = clean(event.RepoPath, 4096)
	event.Sender = clean(event.Sender, 256)
	event.Subject = clean(event.Subject, 512)
	event.Body = cleanTriggerText(event.Body, routerTextLimit)
	event.URL = clean(event.URL, 2048)
	event.DedupeKey = clean(event.DedupeKey, 512)
	event.Agent = clean(event.Agent, 128)
	event.Model = clean(event.Model, 256)
	event.Sandbox = clean(event.Sandbox, 64)
	event.Labels = slices.Clone(event.Labels)
	for i := range event.Labels {
		event.Labels[i] = clean(event.Labels[i], 256)
	}
	if len(event.Metadata) > 0 {
		metadata := make(map[string]string, len(event.Metadata))
		for key, value := range event.Metadata {
			if key = clean(key, 128); key != "" {
				metadata[key] = clean(value, 2048)
			}
		}
		event.Metadata = metadata
	}
	return event
}

func (rule compiledRouterRule) noise(event protocol.TriggerEvent, sub protocol.ThreadSubscription, now time.Time) string {
	for _, sender := range rule.IgnoreSenders {
		if strings.EqualFold(event.Sender, strings.TrimSpace(sender)) {
			return "ignored sender"
		}
	}
	for _, re := range rule.exclude {
		if re.MatchString(event.Subject) || re.MatchString(event.Body) {
			return "matched exclude pattern"
		}
	}
	if rule.cooldown > 0 && !sub.LastTriggerAt.IsZero() && now.Sub(sub.LastTriggerAt) < rule.cooldown {
		return "thread is in cooldown"
	}
	return ""
}

func (rule compiledRouterRule) matches(event protocol.TriggerEvent) bool {
	if !routerEnabled(rule.Enabled) ||
		(len(rule.Sources) > 0 && !slices.Contains(rule.Sources, event.Source)) ||
		(len(rule.EventTypes) > 0 && !slices.Contains(rule.EventTypes, event.EventType)) ||
		(len(rule.Repos) > 0 && !slices.Contains(rule.Repos, event.Repo)) {
		return false
	}
	if mention := strings.ToLower(strings.TrimSpace(rule.RequireMention)); mention != "" &&
		!strings.Contains(strings.ToLower(event.Subject), mention) && !strings.Contains(strings.ToLower(event.Body), mention) {
		return false
	}
	return len(rule.include) == 0 || slices.ContainsFunc(rule.include, func(re *regexp.Regexp) bool {
		return re.MatchString(event.Subject) || re.MatchString(event.Body)
	})
}

// IngestTrigger records the outcome of a trigger and dispatches eligible work.
func (hub *Hub) IngestTrigger(ctx context.Context, event protocol.TriggerEvent) (protocol.TriggerRecord, error) {
	router := hub.router
	router.mu.Lock()
	if err := router.ctx.Err(); err != nil {
		router.mu.Unlock()
		return protocol.TriggerRecord{}, err
	}
	router.runs.Add(1)
	router.mu.Unlock()
	defer router.runs.Done()

	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(router.ctx, cancel)
	defer stop()
	defer cancel()
	id := requestID()
	event = normalizeTrigger(event, id)
	record := protocol.TriggerRecord{TriggerID: id, Event: event, Path: "fast", ReceivedAt: hub.now().UTC()}
	var reservedKey string
	finish := func(decision, reason string, sub *protocol.ThreadSubscription, err error) (protocol.TriggerRecord, error) {
		record.Decision, record.Reason = decision, protocol.CleanSessionText(reason, 512)
		if err != nil {
			record.Decision, record.Reason = protocol.DecisionError, protocol.CleanSessionText(err.Error(), 512)
		}
		return hub.finishTrigger(record, sub, reservedKey, err)
	}
	if event.Source == "" || event.EventType == "" {
		return finish("", "", nil, errors.New("trigger source and event_type are required"))
	}
	if !router.enabled {
		return finish(protocol.DecisionPaused, "router is disabled", nil, nil)
	}
	if key := event.DedupeKey; key != "" {
		router.mu.Lock()
		_, seen := router.keys[key]
		_, pending := router.pending[key]
		if !seen && !pending {
			router.pending[key] = struct{}{}
		}
		router.mu.Unlock()
		if seen || pending {
			return finish(protocol.DecisionDeduped, "duplicate trigger", nil, nil)
		}
		reservedKey = key
		defer func() {
			router.mu.Lock()
			delete(router.pending, key)
			router.mu.Unlock()
		}()
	}
	unlock, err := router.lockThread(ctx, event.ThreadRef)
	if err != nil {
		return finish("", "", nil, err)
	}
	defer unlock()

	router.mu.Lock()
	sub, exists := router.state.Threads[event.ThreadRef]
	router.mu.Unlock()
	var bound compiledRouterRule
	if exists {
		for _, rule := range router.rules {
			if rule.Name == sub.Rule {
				bound = rule
				break
			}
		}
		record.Rule, record.SessionID = sub.Rule, sub.SessionID
		if sub.Status == protocol.ThreadPaused || sub.Status == protocol.ThreadClosed {
			return finish(protocol.DecisionPaused, "thread is paused/closed", nil, nil)
		}
		if !event.BypassFilter && ((sub.Source != "" && sub.Source != event.Source) ||
			(bound.Name != "" && len(bound.Sources) > 0 && !slices.Contains(bound.Sources, event.Source))) {
			return finish(protocol.DecisionDroppedFast, "thread source mismatch", nil, nil)
		}
		if reason := bound.noise(event, sub, hub.now()); reason != "" {
			return finish(protocol.DecisionDroppedFast, reason, nil, nil)
		}
		if sub.Status == protocol.ThreadActive && sub.Agent != "" && sub.RepoPath != "" {
			// The job store commits terminal results before the notification hook.
			hub.refreshRouterJob(&sub)
			job, err := hub.dispatchRouterAgent(ctx, sub, bound, directRouterPrompt(event, sub), true)
			if err != nil {
				return finish("", "", nil, err)
			}
			sub.LastJobID, sub.NodeID, sub.LastBranch = job.JobID, job.NodeID, ""
			record.JobID, record.NodeID, record.Agent = job.JobID, job.NodeID, sub.Agent
			return finish(protocol.DecisionDirectRouted, "", &sub, nil)
		}
	}

	var rule compiledRouterRule
	var rejected string
	for _, candidate := range router.rules {
		if !candidate.matches(event) {
			continue
		}
		if rejected = candidate.noise(event, sub, hub.now()); rejected != "" {
			continue
		}
		rule = candidate
		break
	}
	if rule.Name == "" && !(event.BypassFilter && event.Agent != "" && event.RepoPath != "") {
		return finish(protocol.DecisionDroppedFast, cmp.Or(rejected, "no matching rule"), nil, nil)
	}
	record.Rule = rule.Name
	decision := RouterDecision{}
	var availableAgents []string
	if rule.SemanticFilter && router.decider != nil {
		record.Path = "slow"
		availableAgents = hub.routerAgents(rule.Selector)
		filterCtx, stop := context.WithTimeout(ctx, router.timeout)
		decision, err = router.decider.Decide(filterCtx, event, rule.RouterRule, availableAgents)
		if err == nil {
			err = filterCtx.Err()
		}
		stop()
		if err == nil {
			err = decision.validate()
		}
		if err != nil {
			return finish("", "", nil, fmt.Errorf("semantic filter: %w", err))
		}
		if decision.Action == "ignore" {
			return finish(protocol.DecisionDroppedSlow, decision.Reason, nil, nil)
		}
	}
	repoPath := cmp.Or(event.RepoPath, strings.TrimSpace(rule.RepoPath), strings.TrimSpace(router.repos[event.Repo]))
	if repoPath == "" {
		return finish("", "", nil, errors.New("trigger repo_path could not be resolved"))
	}
	prompt, err := routerPrompt(event, rule, decision.Prompt)
	if err != nil {
		return finish("", "", nil, err)
	}
	if !exists {
		sub = protocol.ThreadSubscription{
			ThreadRef: event.ThreadRef, Source: event.Source, Status: protocol.ThreadActive, SessionID: "th-" + id[:16],
			CreatedAt: record.ReceivedAt,
		}
	}
	sub.Source = cmp.Or(sub.Source, event.Source)
	sub.Rule, sub.Repo, sub.RepoPath = rule.Name, event.Repo, repoPath
	validAgent := ""
	if rule.Agent == "" && slices.Contains(availableAgents, decision.Agent) {
		validAgent = decision.Agent
	}
	validModel := ""
	if rule.Model == "" && validRouterModel(decision.Model) {
		validModel = decision.Model
	}
	sub.Agent = cmp.Or(event.Agent, rule.Agent, validAgent)
	sub.Model = cmp.Or(event.Model, rule.Model, validModel)
	sub.Sandbox = cmp.Or(event.Sandbox, rule.Sandbox)
	record.SessionID = sub.SessionID
	if rule.WorkflowMode != "" && len(rule.Stages) > 0 {
		if err := ctx.Err(); err != nil {
			return finish("", "", nil, err)
		}
		workflow, _, err := hub.submitWorkflow(protocol.WorkflowRequest{
			Mode: rule.WorkflowMode, RepoPath: sub.RepoPath, Prompt: prompt, Stages: rule.Stages,
			IncludeOverlay: rule.IncludeOverlay, SessionID: sub.SessionID, ThreadRef: sub.ThreadRef,
		}, routerSession(sub, event.Subject))
		if err != nil {
			return finish("", "", nil, err)
		}
		sub.LastWorkflowID, record.WorkflowID = workflow.WorkflowID, workflow.WorkflowID
		return finish(protocol.DecisionWorkflowStarted, decision.Reason, &sub, nil)
	}
	if decision.Action == "workflow" {
		return finish("", "", nil, errors.New("semantic filter selected a workflow without configured stages and mode"))
	}
	if sub.Agent == "" {
		agents := hub.routerAgents(rule.Selector)
		if len(agents) == 0 {
			return finish("", "", nil, errors.New("no ready agent matches the router selector"))
		}
		sub.Agent = agents[0]
	}
	job, err := hub.dispatchRouterAgent(ctx, sub, rule, prompt, false)
	if err != nil {
		return finish("", "", nil, err)
	}
	sub.LastJobID, sub.NodeID, sub.LastBranch = job.JobID, job.NodeID, ""
	record.JobID, record.NodeID, record.Agent = job.JobID, job.NodeID, sub.Agent
	return finish(protocol.DecisionDispatched, decision.Reason, &sub, nil)
}

func triggerPrompt(event protocol.TriggerEvent) string {
	return fmt.Sprintf("[%s %s]\nSubject: %s\nSender: %s\nURL: %s\n\n%s",
		event.Source, event.EventType, event.Subject, event.Sender, event.URL, event.Body)
}

func directRouterPrompt(event protocol.TriggerEvent, sub protocol.ThreadSubscription) string {
	prompt := fmt.Sprintf("[Thread: %s | Session: %s | Prior Job: %s]\n%s",
		sub.ThreadRef, sub.SessionID, sub.LastJobID, triggerPrompt(event))
	if sub.Summary != "" {
		prompt += "\n\nPrior summary:\n" + sub.Summary
	}
	return prompt
}

func validRouterModel(model string) bool {
	if model == "" || len(model) > 128 || strings.HasPrefix(model, "-") {
		return false
	}
	for _, r := range model {
		if unicode.IsSpace(r) || !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

func routerPrompt(event protocol.TriggerEvent, rule compiledRouterRule, override string) (string, error) {
	if rule.prompt != nil {
		var out strings.Builder
		if err := rule.prompt.Execute(&out, event); err != nil {
			return "", fmt.Errorf("render router prompt: %w", err)
		}
		return cmp.Or(cleanTriggerText(out.String(), routerTextLimit), triggerPrompt(event)), nil
	}
	if override = cleanTriggerText(override, routerTextLimit); override != "" {
		return override, nil
	}
	return triggerPrompt(event), nil
}

func routerSession(sub protocol.ThreadSubscription, title string) sessionInput {
	session := sessionInput{JobSession: protocol.JobSession{
		ID: sub.SessionID, Explicit: true, Origin: protocol.OriginAPI, ThreadRef: sub.ThreadRef,
	}}
	session.setHints(sub.RepoPath, title)
	return session
}

func (hub *Hub) routerAgents(selector protocol.ScheduleSelector) []string {
	hub.mu.Lock()
	nodes := hub.schedulingNodes()
	hub.mu.Unlock()
	names := make(map[string]struct{})
	for _, node := range nodes {
		for _, capability := range node.Capabilities {
			if name, ok := strings.CutPrefix(capability, "agent:"); ok && agentNamePattern.MatchString(name) {
				names[name] = struct{}{}
			}
		}
	}
	agents := make([]string, 0, len(names))
	for _, name := range slices.Sorted(maps.Keys(names)) {
		withAgent := agentSelector(name, selector)
		if _, err := selectNode(nodes, withAgent, false); err == nil {
			agents = append(agents, name)
		}
	}
	return agents
}

func (hub *Hub) dispatchRouterAgent(ctx context.Context, sub protocol.ThreadSubscription, rule compiledRouterRule, prompt string, direct bool) (protocol.JobRecord, error) {
	input := protocol.RemoteAgentRequest{
		Agent: sub.Agent, Model: sub.Model, Sandbox: sub.Sandbox, RepoPath: sub.RepoPath,
		Prompt: prompt, TimeoutSec: rule.TimeoutSec, IncludeOverlay: rule.IncludeOverlay,
		Selector: agentSelector(sub.Agent, rule.Selector),
	}
	if err := validateAgentJob(input); err != nil {
		return protocol.JobRecord{}, err
	}
	preferred := input.Selector
	if direct && sub.LastBranch != "" && (preferred.TargetNode == "" || preferred.TargetNode == protocol.Auto) {
		preferred.TargetNode = sub.NodeID
	}
	canFallback := preferred.TargetNode != input.Selector.TargetNode
	node, err := hub.selectJobNode(preferred, false)
	if err != nil && canFallback {
		node, err = hub.selectJobNode(input.Selector, false)
		canFallback = false
	}
	if err != nil {
		return protocol.JobRecord{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	base, err := gitsync.PrepareSnapshotContext(ctx, input.RepoPath, input.IncludeOverlay)
	if err != nil {
		return protocol.JobRecord{}, err
	}
	if !canFallback {
		node, err = hub.selectSnapshotNode(input.Selector, false, base, protocol.RemoteAgent)
		if err != nil {
			return protocol.JobRecord{}, err
		}
	}
	title, _, _ := strings.Cut(prompt, "\n")
	session := routerSession(sub, title)
	for {
		req := input
		var status int
		req.Snapshot, status, err = hub.snapshotForNode(ctx, req.RepoPath, base, node.NodeID)
		var job protocol.JobRecord
		if err == nil {
			if err := ctx.Err(); err != nil {
				return protocol.JobRecord{}, err
			}
			if direct && node.NodeID == sub.NodeID && sub.LastBranch != "" {
				req.ContinueJobID, req.BaseBranch = sub.LastJobID, sub.LastBranch
				req.Selector.TargetNode = node.NodeID
			}
			job, status, err = hub.dispatchAgentJob(req, node.NodeID, sub.LastJobID, sub.ThreadRef, session, retrySpec{})
		}
		if !canFallback || (status != http.StatusConflict && !errors.Is(err, errWorkerUnavailable)) {
			return job, err
		}
		alternate, selectErr := hub.selectJobNode(input.Selector, false)
		if selectErr != nil || alternate.NodeID == node.NodeID {
			return job, err
		}
		node, canFallback = alternate, false
	}
}

func (hub *Hub) finishTrigger(record protocol.TriggerRecord, sub *protocol.ThreadSubscription, key string, routeErr error) (protocol.TriggerRecord, error) {
	// Redact stored event and reason fields after matching and prompting finish.
	record.Reason = protocol.CleanSessionText(logclean.Redact(record.Reason), 512)
	record.Event.Subject = cleanTriggerText(logclean.Redact(record.Event.Subject), 512)
	record.Event.Body = cleanTriggerText(logclean.Redact(record.Event.Body), routerTextLimit)
	router := hub.router
	router.mu.Lock()
	record.ProcessedAt = hub.now().UTC()
	keepRef := ""
	if sub != nil {
		keepRef = sub.ThreadRef
		current := router.state.Threads[sub.ThreadRef]
		hub.refreshRouterJob(&current)
		sub.Summary = cmp.Or(current.Summary, sub.Summary)
		sub.TriggerCount++
		sub.LastTriggerAt, sub.UpdatedAt = record.ProcessedAt, record.ProcessedAt
		hub.refreshRouterJob(sub)
		router.state.Threads[sub.ThreadRef] = *sub
	}
	router.evictThreadsLocked(keepRef)
	if key != "" {
		if len(router.state.Keys) == routerDedupeLimit {
			delete(router.keys, router.state.Keys[0])
			router.state.Keys = slices.Delete(router.state.Keys, 0, 1)
		}
		router.state.Keys = append(router.state.Keys, key)
		router.keys[key] = struct{}{}
	}
	if len(router.state.Triggers) == routerHistoryLimit {
		router.state.Triggers = slices.Delete(router.state.Triggers, 0, 1)
	}
	router.state.Triggers = append(router.state.Triggers, record)
	stats := &router.state.Stats
	stats.TotalTriggers++
	switch record.Decision {
	case protocol.DecisionDispatched:
		stats.Dispatched++
	case protocol.DecisionDirectRouted:
		stats.DirectRouted++
	case protocol.DecisionWorkflowStarted:
		stats.WorkflowStarted++
	case protocol.DecisionDroppedFast:
		stats.DroppedFast++
	case protocol.DecisionDroppedSlow:
		stats.DroppedSlow++
	case protocol.DecisionDeduped:
		stats.Deduped++
	case protocol.DecisionError:
		stats.Errors++
	}
	router.dirty = true
	router.mu.Unlock()
	saveErr := router.persist()

	hub.mu.Lock()
	hub.publishEventLocked(protocol.ClusterEvent{
		Type: "trigger.received", TriggerID: record.TriggerID, ThreadRef: record.Event.ThreadRef,
		SessionID: record.SessionID, JobID: record.JobID, WorkflowID: record.WorkflowID,
		NodeID: record.NodeID, Status: record.Decision, Summary: record.Reason,
	})
	if sub != nil {
		router.mu.Lock()
		latest := router.state.Threads[sub.ThreadRef]
		router.mu.Unlock()
		hub.publishThreadLocked(latest, record.TriggerID)
	}
	hub.mu.Unlock()
	if saveErr != nil {
		routeErr = errors.Join(routeErr, fmt.Errorf("persist router state: %w", saveErr))
	}
	// Callers may reuse or mutate the labels and metadata they receive.
	record.Event.Labels = slices.Clone(record.Event.Labels)
	record.Event.Metadata = maps.Clone(record.Event.Metadata)
	return record, routeErr
}

func (router *residentRouter) evictThreadsLocked(keepRef string) {
	for len(router.state.Threads) > maxRouterThreads {
		var victim string
		var victimRank int
		var victimTime time.Time
		for ref, sub := range router.state.Threads {
			if ref == keepRef {
				continue
			}
			rank := 2
			switch sub.Status {
			case protocol.ThreadClosed:
				rank = 0
			case protocol.ThreadPaused:
				rank = 1
			}
			if victim == "" || rank < victimRank ||
				(rank == victimRank && (sub.UpdatedAt.Before(victimTime) || (sub.UpdatedAt.Equal(victimTime) && ref < victim))) {
				victim, victimRank, victimTime = ref, rank, sub.UpdatedAt
			}
		}
		if victim == "" {
			return
		}
		delete(router.state.Threads, victim)
	}
}

func applyRouterJob(sub *protocol.ThreadSubscription, job protocol.JobRecord) {
	sub.LastJobID, sub.NodeID, sub.LastBranch = job.JobID, job.NodeID, ""
	if job.Sync != nil {
		sub.LastBranch = job.Sync.Branch
	}
	sub.Summary = cmp.Or(cleanTriggerText(logclean.Redact(job.Summary), routerSummaryLimit), sub.Summary)
	if job.UpdatedAt.After(sub.UpdatedAt) {
		sub.UpdatedAt = job.UpdatedAt
	}
}

func (hub *Hub) refreshRouterJob(sub *protocol.ThreadSubscription) {
	if sub.LastJobID != "" {
		if job, ok := hub.store.Get(sub.LastJobID); ok && job.Terminal() {
			applyRouterJob(sub, job)
		}
		return
	}
	if sub.LastWorkflowID != "" {
		for _, job := range hub.store.jobsBySession(sub.SessionID) {
			if job.Terminal() && job.Request.ThreadRef == sub.ThreadRef {
				applyRouterJob(sub, job.JobRecord)
				break
			}
		}
	}
}

func (hub *Hub) onJobTerminalLocked(job protocol.JobRecord) {
	router := hub.router
	ref := job.Request.ThreadRef
	if router == nil || ref == "" {
		return
	}
	router.mu.Lock()
	sub, exists := router.state.Threads[ref]
	if !exists {
		router.mu.Unlock()
		return
	}
	if sub.LastJobID != "" && sub.LastJobID != job.JobID {
		if newer, ok := hub.store.Get(sub.LastJobID); ok &&
			(newer.CreatedAt.After(job.CreatedAt) || newer.Request.ParentJobID == job.JobID) {
			router.mu.Unlock()
			return
		}
	}
	previous := sub
	applyRouterJob(&sub, job)
	if sub == previous {
		router.mu.Unlock()
		return
	}
	router.state.Threads[ref] = sub
	router.dirty = true
	router.mu.Unlock()
	select {
	case router.persistCh <- struct{}{}:
	default:
	}
	hub.publishThreadLocked(sub, "")
}

func (hub *Hub) publishThreadLocked(sub protocol.ThreadSubscription, triggerID string) {
	hub.publishEventLocked(protocol.ClusterEvent{
		Type: "thread.updated", ThreadRef: sub.ThreadRef, TriggerID: triggerID, SessionID: sub.SessionID,
		JobID: sub.LastJobID, WorkflowID: sub.LastWorkflowID, NodeID: sub.NodeID, Status: sub.Status,
	})
}

func (hub *Hub) runRouterSchedules() {
	router := hub.router
	now := hub.now()
	due := make([]time.Time, len(router.schedules))
	for i, schedule := range router.schedules {
		due[i] = now.Add(schedule.interval)
	}
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for router.ctx.Err() == nil {
		next := slices.MinFunc(due, time.Time.Compare)
		timer.Reset(next.Sub(hub.now()))
		select {
		case <-router.ctx.Done():
			return
		case <-timer.C:
		}
		now := hub.now()
		for i, schedule := range router.schedules {
			if now.Before(due[i]) || router.ctx.Err() != nil {
				continue
			}
			// Coalesce missed ticks and keep the original interval.
			due[i] = now.Add(schedule.interval - now.Sub(due[i])%schedule.interval)
			_, err := hub.IngestTrigger(router.ctx, protocol.TriggerEvent{
				Source: protocol.TriggerSchedule, EventType: "schedule.tick",
				ThreadRef: cmp.Or(schedule.ThreadRef, "schedule:"+schedule.Name),
				Repo:      schedule.Repo, RepoPath: schedule.RepoPath,
				Subject: cmp.Or(schedule.Subject, schedule.Name), Body: schedule.Body,
			})
			if err != nil && router.ctx.Err() == nil {
				hub.logger.Printf("router schedule %q: %v", schedule.Name, err)
			}
		}
	}
}

func (hub *Hub) serveRouterStatus(w http.ResponseWriter, _ *http.Request) {
	router := hub.router
	router.mu.Lock()
	status := protocol.RouterStatus{
		Enabled: router.enabled, RuleCount: len(router.rules), ScheduleCount: len(router.schedules),
		LLMConfigured: router.decider != nil, Stats: router.state.Stats, TotalThreads: len(router.state.Threads),
	}
	for _, sub := range router.state.Threads {
		if sub.Status == protocol.ThreadActive {
			status.ActiveThreads++
		}
	}
	router.mu.Unlock()
	writeJSON(w, http.StatusOK, status)
}

func (hub *Hub) serveRouterThreads(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	router := hub.router
	router.mu.Lock()
	threads := make([]protocol.ThreadSubscription, 0, len(router.state.Threads))
	for _, sub := range router.state.Threads {
		if status == "" || status == sub.Status {
			threads = append(threads, sub)
		}
	}
	router.mu.Unlock()
	slices.SortFunc(threads, func(a, b protocol.ThreadSubscription) int {
		return cmp.Or(b.UpdatedAt.Compare(a.UpdatedAt), strings.Compare(a.ThreadRef, b.ThreadRef))
	})
	writeJSON(w, http.StatusOK, threads)
}

func (hub *Hub) serveRouterThread(w http.ResponseWriter, r *http.Request) {
	ref := protocol.CleanSessionText(r.URL.Query().Get("ref"), 128)
	if ref == "" {
		writeError(w, http.StatusBadRequest, "ref is required")
		return
	}
	router := hub.router
	router.mu.Lock()
	sub, ok := router.state.Threads[ref]
	triggers := router.triggersLocked(ref, "", "", routerHistoryLimit)
	router.mu.Unlock()
	if !ok {
		writeError(w, http.StatusNotFound, "thread not found")
		return
	}
	writeJSON(w, http.StatusOK, protocol.ThreadDetail{
		ThreadSubscription: sub, Triggers: triggers, Session: hub.sessionDetail(sub.SessionID),
	})
}

func (hub *Hub) serveRouterThreadState(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ThreadRef string `json:"thread_ref"`
		Status    string `json:"status"`
	}
	if err := readJSON(w, r, &input); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ref := protocol.CleanSessionText(input.ThreadRef, 128)
	if ref == "" {
		writeError(w, http.StatusBadRequest, "thread_ref is required")
		return
	}
	switch input.Status {
	case protocol.ThreadActive, protocol.ThreadPaused, protocol.ThreadClosed:
	default:
		writeError(w, http.StatusBadRequest, "status must be active, paused, or closed")
		return
	}
	router := hub.router
	unlock, err := router.lockThread(r.Context(), ref)
	if err != nil {
		writeError(w, http.StatusRequestTimeout, err.Error())
		return
	}
	defer unlock()
	router.mu.Lock()
	sub, ok := router.state.Threads[ref]
	if !ok {
		router.mu.Unlock()
		writeError(w, http.StatusNotFound, "thread not found")
		return
	}
	previous := sub
	sub.Status, sub.UpdatedAt = input.Status, hub.now().UTC()
	router.state.Threads[ref] = sub
	router.dirty = true
	router.mu.Unlock()
	err = router.persist()
	if err != nil {
		router.mu.Lock()
		if router.state.Threads[ref] == sub {
			router.state.Threads[ref] = previous
		}
		router.mu.Unlock()
		hub.logger.Printf("could not persist thread %q: %v", ref, err)
		writeError(w, http.StatusInternalServerError, "could not persist thread state")
		return
	}
	hub.mu.Lock()
	hub.publishThreadLocked(sub, "")
	hub.mu.Unlock()
	writeJSON(w, http.StatusOK, sub)
}

func (hub *Hub) serveTriggers(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	limit := routerHistoryLimit
	if raw := query.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = min(n, routerHistoryLimit)
	}
	router := hub.router
	router.mu.Lock()
	triggers := router.triggersLocked(query.Get("thread_ref"), query.Get("source"), query.Get("decision"), limit)
	router.mu.Unlock()
	writeJSON(w, http.StatusOK, triggers)
}

func (router *residentRouter) triggersLocked(ref, source, decision string, limit int) []protocol.TriggerRecord {
	out := make([]protocol.TriggerRecord, 0, min(limit, len(router.state.Triggers)))
	for _, record := range slices.Backward(router.state.Triggers) {
		if (ref != "" && record.Event.ThreadRef != ref) || (source != "" && record.Event.Source != source) ||
			(decision != "" && record.Decision != decision) {
			continue
		}
		out = append(out, record)
		if len(out) == limit {
			break
		}
	}
	return out
}
