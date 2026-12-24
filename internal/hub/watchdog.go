package hub

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"banyan/internal/atomicfile"
	"banyan/internal/config"
	"banyan/internal/gitsync"
	"banyan/internal/logclean"
	"banyan/internal/protocol"
)

const (
	maxWatchdogAlerts  = 200
	maxRetrySpecs      = 512
	maxRetrySpecBytes  = 128 << 20
	retrySpecRetention = 15 * time.Minute
)

type watchdogKey struct{ jobID, kind string }

type watchdogState struct {
	ctx       context.Context
	cancel    context.CancelFunc
	control   chan struct{}
	path      string
	persistMu sync.Mutex

	// Hub.mu protects status, alerts, and retry descriptors.
	status      protocol.WatchdogStatus
	alerts      map[watchdogKey]protocol.WatchdogAlert
	alertsDirty bool
	activeKeys  map[watchdogKey]struct{}
	retries     map[string]retrySpec
	retryBytes  int
}

type retrySpec struct {
	request               protocol.JobRequest
	agent                 *protocol.RemoteAgentRequest
	session               sessionInput
	workflowCtx           context.Context
	relayHistory          []protocol.WorkflowStageResult
	pinnedNode            string
	lineageRetries        int
	attempt               *retryAttempt
	createdAt, terminalAt time.Time
	bytes                 int
}

type retryAttempt struct {
	done          chan struct{}
	replacementID string
}

func newWatchdog(cfg config.WatchdogConfig) (*watchdogState, error) {
	for _, seconds := range []int{cfg.ScanIntervalSec, cfg.StallTimeoutSec, cfg.DispatchTimeoutSec, cfg.OfflineGraceSec} {
		if seconds < 0 || int64(seconds) > int64(^uint64(0)>>1)/int64(time.Second) {
			return nil, errors.New("watchdog intervals must be non-negative and fit in time.Duration")
		}
	}
	if cfg.RepeatErrorThreshold < 0 || cfg.MaxRetries < 0 {
		return nil, errors.New("watchdog repeat_error_threshold and max_retries must be non-negative")
	}
	action := cmp.Or(cfg.Action, protocol.WatchdogActionAlert)
	switch action {
	case protocol.WatchdogActionAlert, protocol.WatchdogActionCancel, protocol.WatchdogActionRetry:
	default:
		return nil, errors.New("watchdog action must be alert, cancel or retry")
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &watchdogState{
		ctx: ctx, cancel: cancel, control: make(chan struct{}, 1),
		alerts: make(map[watchdogKey]protocol.WatchdogAlert), activeKeys: make(map[watchdogKey]struct{}),
		retries: make(map[string]retrySpec),
		status: protocol.WatchdogStatus{
			Enabled: cfg.Enabled == nil || *cfg.Enabled, Action: action,
			ScanIntervalSec: cmp.Or(cfg.ScanIntervalSec, 15), StallTimeoutSec: cmp.Or(cfg.StallTimeoutSec, 300),
			DispatchTimeoutSec: cmp.Or(cfg.DispatchTimeoutSec, 45), OfflineGraceSec: cmp.Or(cfg.OfflineGraceSec, 60),
			RepeatErrorThreshold: cmp.Or(cfg.RepeatErrorThreshold, 5), MaxRetries: cmp.Or(cfg.MaxRetries, 1),
		},
	}, nil
}

func openWatchdog(dataDir string, cfg config.WatchdogConfig) (*watchdogState, error) {
	watchdog, err := newWatchdog(cfg)
	if err != nil {
		return nil, err
	}
	watchdog.path = filepath.Join(dataDir, "watchdog", "alerts.json")
	raw, err := os.ReadFile(watchdog.path)
	if errors.Is(err, os.ErrNotExist) {
		return watchdog, nil
	}
	var alerts []protocol.WatchdogAlert
	if err == nil {
		err = json.Unmarshal(raw, &alerts)
	}
	if err != nil {
		watchdog.cancel()
		return nil, fmt.Errorf("load watchdog alerts: %w", err)
	}
	slices.SortFunc(alerts, compareWatchdogAlerts)
	seenIDs := make(map[string]struct{})
	for _, alert := range alerts {
		if !validStoredWatchdogAlert(alert) {
			continue
		}
		key := watchdogKey{alert.JobID, alert.Kind}
		_, duplicateKey := watchdog.alerts[key]
		_, duplicateID := seenIDs[alert.AlertID]
		if duplicateKey || duplicateID {
			continue
		}
		alert.Detail = logclean.Redact(alert.Detail)
		alert.SampleLine = logclean.Redact(alert.SampleLine)
		watchdog.alerts[key] = alert
		seenIDs[alert.AlertID] = struct{}{}
		if len(watchdog.alerts) == maxWatchdogAlerts {
			break
		}
	}
	return watchdog, nil
}

func validStoredWatchdogAlert(alert protocol.WatchdogAlert) bool {
	if !protocol.ValidJobID(alert.AlertID) || !protocol.ValidJobID(alert.JobID) ||
		alert.DetectedAt.IsZero() || alert.UpdatedAt.IsZero() ||
		(alert.ReplacementJobID != "" && !protocol.ValidJobID(alert.ReplacementJobID)) {
		return false
	}
	switch alert.ActionTaken {
	case protocol.WatchdogActionAlert, protocol.WatchdogActionCancel, protocol.WatchdogActionRetry:
	default:
		return false
	}
	switch alert.Kind {
	case protocol.WatchdogDispatchTimeout, protocol.WatchdogStalled, protocol.WatchdogNodeOffline, protocol.WatchdogErrorLoop:
		return true
	default:
		return false
	}
}

func (hub *Hub) persistWatchdogAlerts() error {
	watchdog := hub.watchdog
	watchdog.persistMu.Lock()
	defer watchdog.persistMu.Unlock()
	hub.mu.Lock()
	if !watchdog.alertsDirty {
		hub.mu.Unlock()
		return nil
	}
	alerts := slices.Collect(maps.Values(watchdog.alerts))
	watchdog.alertsDirty = false
	hub.mu.Unlock()

	slices.SortFunc(alerts, compareWatchdogAlerts)
	err := os.MkdirAll(filepath.Dir(watchdog.path), 0o700)
	if err == nil {
		var raw []byte
		raw, err = json.Marshal(alerts)
		if err == nil {
			err = atomicfile.WritePrivate(watchdog.path, append(raw, '\n'))
		}
	}
	if err != nil {
		hub.mu.Lock()
		watchdog.alertsDirty = true
		hub.mu.Unlock()
		return fmt.Errorf("persist watchdog alerts: %w", err)
	}
	return nil
}

func (hub *Hub) runWatchdog() {
	defer close(hub.watchdogDone)
	watchdog := hub.watchdog
	ticker := time.NewTicker(time.Duration(watchdog.status.ScanIntervalSec) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-watchdog.ctx.Done():
			return
		case <-ticker.C:
			if err := hub.scanWatchdog(watchdog.ctx); err != nil && watchdog.ctx.Err() == nil {
				hub.logger.Printf("watchdog scan failed: %v", err)
			}
		}
	}
}

// Manual scans and interventions share the controller with the periodic scan.
func (watchdog *watchdogState) enter(ctx context.Context) (context.Context, func(), error) {
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-watchdog.ctx.Done():
		return nil, nil, watchdog.ctx.Err()
	case watchdog.control <- struct{}{}:
	}
	operation, cancel := context.WithCancel(watchdog.ctx)
	stop := context.AfterFunc(ctx, cancel)
	leave := func() {
		stop()
		cancel()
		<-watchdog.control
	}
	if err := cmp.Or(ctx.Err(), operation.Err()); err != nil {
		leave()
		return nil, nil, err
	}
	return operation, leave, nil
}

func (hub *Hub) stopWatchdog() {
	if hub.watchdog == nil {
		return
	}
	watchdog := hub.watchdog
	watchdog.cancel()
	<-hub.watchdogDone
	watchdog.control <- struct{}{}
	<-watchdog.control
	if err := hub.persistWatchdogAlerts(); err != nil {
		hub.logger.Print(err)
	}
}

func (hub *Hub) rememberRetryLocked(job protocol.JobRecord, session sessionInput, spec retrySpec) {
	if hub.watchdog == nil || (job.Request.Kind != protocol.Command && spec.agent == nil) {
		return
	}
	watchdog := hub.watchdog
	spec.request, spec.session, spec.createdAt = job.Request, session, job.CreatedAt
	spec.bytes = len(job.Request.Stdin) + len(job.Request.Payload)
	for _, arg := range job.Request.Args {
		spec.bytes += len(arg)
	}
	for key, value := range job.Request.Env {
		spec.bytes += len(key) + len(value)
	}
	if spec.agent != nil {
		spec.request.Payload = nil
	}
	watchdog.retries[job.JobID] = spec
	watchdog.retryBytes += spec.bytes
	watchdog.pruneRetries(job.CreatedAt)
}

func (watchdog *watchdogState) pruneRetries(now time.Time) {
	remove := func(id string) {
		watchdog.retryBytes -= watchdog.retries[id].bytes
		delete(watchdog.retries, id)
	}
	for id, spec := range watchdog.retries {
		if !spec.retryPending() && !spec.terminalAt.IsZero() && now.Sub(spec.terminalAt) >= retrySpecRetention {
			remove(id)
		}
	}
	for len(watchdog.retries) > maxRetrySpecs || watchdog.retryBytes > maxRetrySpecBytes {
		var oldestID string
		var oldest retrySpec
		for id, spec := range watchdog.retries {
			if spec.retryPending() {
				continue
			}
			if oldestID == "" || (oldest.terminalAt.IsZero() && !spec.terminalAt.IsZero()) ||
				(oldest.terminalAt.IsZero() == spec.terminalAt.IsZero() && spec.createdAt.Before(oldest.createdAt)) {
				oldestID, oldest = id, spec
			}
		}
		if oldestID == "" {
			break
		}
		remove(oldestID)
	}
}

func (spec retrySpec) retryPending() bool {
	if spec.attempt != nil {
		select {
		case <-spec.attempt.done:
		default:
			return true
		}
	}
	return false
}

type watchdogAnomaly struct {
	kind, detail, sample string
}

func (hub *Hub) watchdogHealth(now time.Time, job protocol.JobRecord) (protocol.WatchdogJobHealth, []watchdogAnomaly) {
	watchdog := hub.watchdog
	hub.mu.Lock()
	job = hub.withJobTelemetryLocked(job)
	telemetry := hub.jobTelemetry[job.JobID]
	node := hub.annotateMaintenance(hub.nodes[job.NodeID])
	offline := hub.nodeOfflineAt[job.NodeID]
	agent := job.Agent
	if spec := watchdog.retries[job.JobID]; agent == "" && spec.agent != nil {
		agent = spec.agent.Agent
	}
	hub.mu.Unlock()
	if agent == "" && job.Request.Kind == protocol.RemoteAgent {
		for _, capability := range job.Request.Selector.RequireCaps {
			if name, ok := strings.CutPrefix(capability, "agent:"); ok {
				agent = name
			}
		}
	}

	lastActivity := cmp.Or(job.LastOutputAt, job.StartedAt, job.CreatedAt)
	if telemetry.progressAt.After(lastActivity) {
		lastActivity = telemetry.progressAt
	}
	limit := watchdog.status.StallTimeoutSec
	if job.Request.Workload == "build" || job.Request.Kind == protocol.Pipeline && job.Request.Workload == "" {
		limit = min(86400, limit*3)
	}
	if job.Request.StallTimeoutSec > 0 {
		limit = job.Request.StallTimeoutSec
	}
	ready := node.Online && telemetry.running && telemetry.portReady && job.Request.Workload == "service" && job.Request.HealthPort > 0
	// Omit arguments, prompts and output from the device overview.
	var title string
	if job.Session != nil {
		title = logclean.Redact(job.Session.Title)
	}
	if job.Plugin != nil {
		title = cmp.Or(title, job.Plugin.Tool)
	}
	if job.Request.Kind == protocol.Command {
		title = cmp.Or(title, logclean.Redact(job.Request.Command))
	}
	health := protocol.WatchdogJobHealth{
		ProcessRunning: node.Online && telemetry.running, PortReady: ready, StallTimeoutSec: limit,
		Title:         protocol.CleanSessionText(strings.Join(strings.Fields(title), " "), 80),
		CancelOnPause: (job.Request.GUIExclusive || job.Request.Kind == protocol.PluginJob) && !job.Terminal() && job.Status != protocol.Cancelling,
		JobID:         job.JobID, NodeID: job.NodeID, Kind: job.Request.Kind, Agent: agent, Status: job.Status,
		IdleSec: max(0, int64(now.Sub(lastActivity)/time.Second)), OutputBytes: job.OutputBytes, NodeOnline: node.Online,
	}
	var anomalies []watchdogAnomaly
	add := func(kind, detail, sample string) {
		health.Anomalies = append(health.Anomalies, kind)
		anomalies = append(anomalies, watchdogAnomaly{kind, detail, sample})
	}
	if job.Status != protocol.Dispatched && job.Status != protocol.Running {
		return health, nil
	}
	if job.Status == protocol.Dispatched {
		age := int64(now.Sub(job.CreatedAt) / time.Second)
		if age >= int64(watchdog.status.DispatchTimeoutSec) {
			add(protocol.WatchdogDispatchTimeout, fmt.Sprintf("worker has not acknowledged dispatch for %d seconds", age), "")
		}
	}
	if !node.Online && !offline.IsZero() && !node.Draining {
		age := int64(now.Sub(offline) / time.Second)
		if age >= int64(watchdog.status.OfflineGraceSec) {
			add(protocol.WatchdogNodeOffline, fmt.Sprintf("worker has been offline for %d seconds", age), "")
		}
	}
	if job.Status == protocol.Running {
		if !ready && health.IdleSec >= int64(limit) {
			add(protocol.WatchdogStalled, fmt.Sprintf("job has had no progress for %d seconds", health.IdleSec), "")
		}
		if line, count := repeatedWatchdogError(hub.liveLogTail(job.JobID, 120, 32<<10)); count >= watchdog.status.RepeatErrorThreshold {
			add(protocol.WatchdogErrorLoop, fmt.Sprintf("an error line repeated %d times in recent output", count), line)
		}
	}
	return health, anomalies
}

var (
	watchdogLinePrefix = regexp.MustCompile(`(?i)^(?:\[?(?:\d{4}[-/]\d\d[-/]\d\d(?:[T ]\d\d:\d\d:\d\d(?:[.,]\d+)?(?:Z|[+-]\d\d:?\d\d)?)?|\d\d:\d\d:\d\d(?:[.,]\d+)?|0x[0-9a-f]+|[0-9a-f]{8,}|\d+)\]?(?:[\s:|,;.-]+|$))+`)
	watchdogErrorText  = regexp.MustCompile(`\b(?:errors?|fail(?:ed|ure)|exception|panic|traceback|rate[ -]limit|429|timeout|timed out|retry(?:ing)?|econnrefused|enoent)\b`)
)

func repeatedWatchdogError(tail string) (string, int) {
	counts := make(map[string]int)
	var sample string
	var highest int
	for raw := range strings.SplitSeq(tail, "\n") {
		line := strings.ToLower(strings.TrimSpace(raw))
		if !watchdogErrorText.MatchString(line) {
			continue
		}
		normalized := strings.TrimSpace(watchdogLinePrefix.ReplaceAllString(line, ""))
		if !watchdogErrorText.MatchString(normalized) {
			// Keep a leading HTTP 429 distinguishable from an ordinary message.
			normalized = "429 " + normalized
		}
		counts[normalized]++
		if counts[normalized] > highest {
			highest, sample = counts[normalized], raw
		}
	}
	return clipWorkflowText(protocol.CleanSessionText(sample, 256), 256), highest
}

func (hub *Hub) scanWatchdog(ctx context.Context) (scanErr error) {
	watchdog := hub.watchdog
	ctx, leave, err := watchdog.enter(ctx)
	if err != nil {
		return err
	}
	defer leave()
	defer func() {
		scanErr = errors.Join(scanErr, hub.persistWatchdogAlerts())
	}()

	hub.mu.Lock()
	now := hub.now().UTC()
	watchdog.status.ScanCount++
	watchdog.status.LastScanAt = now
	watchdog.pruneRetries(now)
	action := watchdog.status.Action
	hub.mu.Unlock()

	detected := make(map[watchdogKey]struct{})
	for _, job := range hub.store.Active() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if job.Terminal() {
			continue
		}
		health, anomalies := hub.watchdogHealth(now, job)
		var raised []watchdogKey
		for _, anomaly := range anomalies {
			key, created := hub.recordWatchdogAlert(now, job, health.Agent, anomaly)
			detected[key] = struct{}{}
			if created {
				raised = append(raised, key)
			}
		}
		if len(raised) > 0 && action != protocol.WatchdogActionAlert {
			current, ok := hub.store.Get(job.JobID)
			if !ok || current.Terminal() {
				continue
			}
			currentHealth, _ := hub.watchdogHealth(now, current)
			if !slices.ContainsFunc(raised, func(key watchdogKey) bool { return slices.Contains(currentHealth.Anomalies, key.kind) }) {
				continue
			}
			// A job with several anomalies receives one intervention.
			taken, replacement, err := hub.interveneWatchdog(ctx, job.JobID, action, false)
			for _, key := range raised {
				hub.updateWatchdogAlert(key, false, taken, replacement, err)
			}
		}
	}
	hub.mu.Lock()
	watchdog.activeKeys = detected
	resolveCleared(watchdog, now, detected)
	hub.mu.Unlock()
	return ctx.Err()
}

func (hub *Hub) recordWatchdogAlert(now time.Time, job protocol.JobRecord, agent string, anomaly watchdogAnomaly) (watchdogKey, bool) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	watchdog := hub.watchdog
	alerts := watchdog.alerts
	key := watchdogKey{job.JobID, anomaly.kind}
	alert, exists := alerts[key]
	if !alert.ResolvedAt.IsZero() {
		exists = false
		delete(alerts, key)
	}
	_, active := watchdog.activeKeys[key]
	watchdog.activeKeys[key] = struct{}{}
	if !exists {
		if active {
			// An evicted alert stays deduplicated while the anomaly is present.
			return key, false
		}
		alert = protocol.WatchdogAlert{
			AlertID: requestID(), Kind: anomaly.kind, JobID: job.JobID, NodeID: job.NodeID, Agent: agent,
			SessionID: jobSessionID(job), Severity: "warning", DetectedAt: now, ActionTaken: protocol.WatchdogActionAlert,
		}
	}
	alert.UpdatedAt, alert.Detail, alert.SampleLine = now, logclean.Redact(anomaly.detail), logclean.Redact(anomaly.sample)
	alerts[key] = alert
	watchdog.alertsDirty = true
	if !exists {
		hub.publishEventLocked(protocol.ClusterEvent{
			Type: "watchdog.alert", AlertID: alert.AlertID, JobID: job.JobID, NodeID: job.NodeID,
			SessionID: alert.SessionID, Summary: alert.Detail,
		})
	}
	if len(alerts) > maxWatchdogAlerts {
		var oldestKey watchdogKey
		var oldest protocol.WatchdogAlert
		for key, candidate := range alerts {
			if candidate.AlertID == alert.AlertID {
				continue
			}
			if oldest.AlertID == "" || compareWatchdogAlerts(candidate, oldest) > 0 {
				oldestKey, oldest = key, candidate
			}
		}
		delete(alerts, oldestKey)
	}
	return key, !exists
}

func compareWatchdogAlerts(a, b protocol.WatchdogAlert) int {
	if order := b.UpdatedAt.Compare(a.UpdatedAt); order != 0 {
		return order
	}
	if order := b.DetectedAt.Compare(a.DetectedAt); order != 0 {
		return order
	}
	return strings.Compare(a.AlertID, b.AlertID)
}

func (hub *Hub) updateWatchdogAlert(key watchdogKey, ack bool, taken, replacement string, actionErr error) protocol.WatchdogAlert {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	alert, ok := hub.watchdog.alerts[key]
	if !ok {
		return alert
	}
	alert.Acknowledged = alert.Acknowledged || ack
	alert.UpdatedAt = hub.now().UTC()
	if taken != "" && alert.ReplacementJobID == "" {
		alert.ActionTaken, alert.ReplacementJobID = taken, replacement
	}
	if actionErr != nil {
		alert.Detail += "; " + actionErr.Error()
	}
	hub.watchdog.alerts[key] = alert
	hub.watchdog.alertsDirty = true
	return alert
}

func (hub *Hub) interveneWatchdog(ctx context.Context, jobID, action string, manual bool) (string, string, error) {
	job, ok := hub.store.Get(jobID)
	if !ok {
		return "", "", errors.New("job is no longer retained")
	}
	watchdog := hub.watchdog
	hub.mu.Lock()
	spec, hasSpec := watchdog.retries[jobID]
	hub.mu.Unlock()
	if spec.attempt != nil && spec.attempt.replacementID != "" && action == protocol.WatchdogActionRetry {
		return protocol.WatchdogActionRetry, spec.attempt.replacementID, nil
	}
	if err := ctx.Err(); err != nil {
		return "", "", err
	}

	canRetry := action == protocol.WatchdogActionRetry && hasSpec && spec.lineageRetries < watchdog.status.MaxRetries
	var attempt *retryAttempt
	if canRetry {
		if spec.workflowCtx != nil {
			operation, cancel := context.WithCancel(ctx)
			stop := context.AfterFunc(spec.workflowCtx, cancel)
			defer func() { stop(); cancel() }()
			if err := spec.workflowCtx.Err(); err != nil {
				return "", "", err
			}
			ctx = operation
		}
		attempt = &retryAttempt{done: make(chan struct{})}
		hub.mu.Lock()
		// Pin this descriptor until a workflow waiter can see the outcome.
		retained, ok := watchdog.retries[jobID]
		if ok {
			retained.attempt = attempt
			watchdog.retries[jobID] = retained
		}
		hub.mu.Unlock()
		defer func() {
			hub.mu.Lock()
			close(attempt.done)
			hub.notifyJobLocked(jobID)
			hub.mu.Unlock()
		}()
	}
	cancelled, ok, err := hub.cancel(jobID)
	if err != nil {
		return "", "", err
	}
	if !ok {
		return "", "", errors.New("job is no longer retained")
	}
	taken := protocol.WatchdogActionCancel
	if cancelled.Terminal() {
		taken = ""
		if !manual {
			return "", "", nil
		}
	}
	if action == protocol.WatchdogActionCancel {
		return taken, "", nil
	}
	if !hasSpec {
		return taken, "", errors.New("retry parameters are unavailable")
	}
	if !canRetry {
		return taken, "", errors.New("retry limit reached")
	}
	replacement, err := hub.retryWatchdogJob(ctx, job, spec, !manual)
	if err != nil {
		return taken, "", fmt.Errorf("retry failed: %w", err)
	}
	attempt.replacementID = replacement.JobID
	if spec.workflowCtx != nil && spec.workflowCtx.Err() != nil {
		_, _, _ = hub.cancel(replacement.JobID)
	}
	if !manual {
		if current, ok := hub.store.Get(job.JobID); ok && current.Terminal() && current.Status != protocol.Cancelled {
			_, _, _ = hub.cancel(replacement.JobID)
		}
	}
	return protocol.WatchdogActionRetry, replacement.JobID, nil
}

func (hub *Hub) retryWatchdogJob(ctx context.Context, original protocol.JobRecord, spec retrySpec, automatic bool) (protocol.JobRecord, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	request := spec.request
	request.ParentJobID = original.JobID
	selector := request.Selector
	if spec.pinnedNode != "" {
		selector.TargetNode = spec.pinnedNode
		if _, err := hub.selectJobNode(selector, request.GUIExclusive); err != nil {
			return protocol.JobRecord{}, fmt.Errorf("pinned node %q unavailable for retry: %w", spec.pinnedNode, err)
		}
	} else if (selector.TargetNode != "" && selector.TargetNode != protocol.Auto) || (spec.agent != nil && spec.agent.BaseBranch != "") {
		selector.TargetNode = original.NodeID
		if _, err := hub.selectJobNode(selector, request.GUIExclusive); err != nil {
			selector.TargetNode = ""
		}
	}
	request.Selector = selector
	next := retrySpec{lineageRetries: spec.lineageRetries + 1, workflowCtx: spec.workflowCtx, relayHistory: spec.relayHistory, pinnedNode: spec.pinnedNode}
	var nodeID string
	if spec.agent != nil {
		input := *spec.agent
		node, err := hub.selectJobNode(selector, request.GUIExclusive)
		if err != nil {
			return protocol.JobRecord{}, err
		}
		nodeID = node.NodeID
		base := *input.Snapshot
		base.Bundle = ""
		if input.BaseBranch != "" && nodeID != original.NodeID {
			history := spec.relayHistory
			if len(history) == 0 {
				return protocol.JobRecord{}, errors.New("continuation branch is only available on the original worker")
			}
			for len(history) != 0 && history[len(history)-1].DiffPatch == "" && history[len(history)-1].DiffArtifactID == "" {
				history = history[:len(history)-1]
			}
			var patch []byte
			if len(history) > 0 {
				patch, err = hub.relayDiff(ctx, input.RepoPath, &base, history)
				if err != nil {
					return protocol.JobRecord{}, err
				}
			}
			overlay, err := gitsync.WithDiffOverlay(&base, patch)
			if err != nil {
				return protocol.JobRecord{}, err
			}
			base = *overlay
			input.BaseBranch, input.ContinueJobID = "", ""
			input.IncludeOverlay = len(patch) != 0
			next.relayHistory = nil
		}
		input.Snapshot, _, err = hub.snapshotForNode(ctx, input.RepoPath, &base, nodeID)
		if err != nil {
			return protocol.JobRecord{}, err
		}
		input.Selector = selector
		next.agent = new(input)
		input.RepoPath = ""
		request.Payload, err = json.Marshal(input)
		if err != nil {
			return protocol.JobRecord{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return protocol.JobRecord{}, err
	}
	if current, ok := hub.store.Get(original.JobID); ok && current.Terminal() &&
		(current.Status == protocol.Succeeded || (automatic && current.Status != protocol.Cancelled)) {
		return protocol.JobRecord{}, fmt.Errorf("original job already completed with status %s", current.Status)
	}
	job, _, err := hub.dispatchWithRetry(request, nodeID, spec.session, next)
	return job, err
}

func (hub *Hub) waitWatchdogReplacement(jobID string) string {
	hub.mu.Lock()
	attempt := hub.watchdog.retries[jobID].attempt
	hub.mu.Unlock()
	if attempt == nil {
		return ""
	}
	<-attempt.done
	return attempt.replacementID
}

func (hub *Hub) watchdogReplacementLocked(jobID string) string {
	if attempt := hub.watchdog.retries[jobID].attempt; attempt != nil {
		select {
		case <-attempt.done:
			return attempt.replacementID
		default:
		}
	}
	return ""
}

func (hub *Hub) watchdogStatus() protocol.WatchdogStatus {
	hub.mu.Lock()
	now := hub.now().UTC()
	status := hub.watchdog.status
	aliases := nodeAliasesLocked(hub.nodes)
	status.Alerts = make([]protocol.WatchdogAlert, 0, len(hub.watchdog.alerts))
	for _, alert := range hub.watchdog.alerts {
		status.Alerts = append(status.Alerts, alert)
	}
	hub.mu.Unlock()
	slices.SortFunc(status.Alerts, compareWatchdogAlerts)
	status.ActiveJobs = []protocol.WatchdogJobHealth{}
	jobs, rows := hub.store.healthSnapshot(aliases)
	status.Health = rows
	for _, job := range jobs {
		health, _ := hub.watchdogHealth(now, job)
		status.ActiveJobs = append(status.ActiveJobs, health)
	}
	return status
}

func (hub *Hub) serveWatchdog(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, hub.watchdogStatus())
}

func (hub *Hub) serveWatchdogScan(w http.ResponseWriter, r *http.Request) {
	if err := hub.scanWatchdog(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, hub.watchdogStatus())
}

func (hub *Hub) serveWatchdogAck(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Action string `json:"action"`
	}
	if err := readJSON(w, r, &input); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	action := cmp.Or(input.Action, "ack")
	switch action {
	case "ack", protocol.WatchdogActionCancel, protocol.WatchdogActionRetry:
	default:
		writeError(w, http.StatusBadRequest, "action must be ack, cancel or retry")
		return
	}
	ctx, leave, err := hub.watchdog.enter(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	var key watchdogKey
	hub.mu.Lock()
	for candidate, alert := range hub.watchdog.alerts {
		if alert.AlertID == r.PathValue("id") {
			key = candidate
			break
		}
	}
	hub.mu.Unlock()
	if key.jobID == "" {
		leave()
		writeError(w, http.StatusNotFound, "watchdog alert not found")
		return
	}
	var taken, replacement string
	if action != "ack" {
		taken, replacement, err = hub.interveneWatchdog(ctx, key.jobID, action, true)
	}
	alert := hub.updateWatchdogAlert(key, true, taken, replacement, err)
	persistErr := hub.persistWatchdogAlerts()
	leave()
	if persistErr != nil {
		hub.logger.Print(persistErr)
		writeError(w, http.StatusInternalServerError, "could not persist watchdog alert")
		return
	}
	writeJSON(w, http.StatusOK, alert)
}
