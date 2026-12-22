package state

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"sync"

	"banyan/desktop/internal/client"
	"banyan/internal/hub"
	"banyan/internal/protocol"
)

const WorkflowsPerPage = 30

const (
	AdminWatchdog = "watchdog"
	AdminWorkflow = "workflow"
	AdminRouter   = "router"
	AdminTokens   = "tokens"
)

type ClusterFeatures struct {
	SSEConnected bool
	LiveLog      LiveJobLog

	Watchdog      *protocol.WatchdogStatus
	UnackedAlerts int
	WatchdogError string

	Workflows                       []WorkflowSummary
	WorkflowsOffset, WorkflowsTotal int
	WorkflowsError                  string
	SelectedWorkflow                *protocol.WorkflowRecord
	SelectedWorkflowID              string
	SelectedWorkflowError           string

	Router       *protocol.RouterStatus
	Threads      []protocol.ThreadSubscription
	Triggers     []protocol.TriggerRecord
	RouterError  string
	TriggerReply *protocol.TriggerRecord

	Tokens      []hub.TokenInfo
	TokensError string
	IssuedToken *hub.IssuedToken

	AdminBusy   string
	AdminNotice map[string]Notice
}

type WorkflowSummary struct {
	WorkflowID, Mode, Status, RepoPath string
	StageCount, ConflictCount          int
}

func cloneWorkflow(record protocol.WorkflowRecord) protocol.WorkflowRecord {
	record.Stages = copySlice(record.Stages)
	for i := range record.Stages {
		stage := &record.Stages[i]
		stage.ChangedFiles = copySlice(stage.ChangedFiles)
		stage.ErrorHighlights = copySlice(stage.ErrorHighlights)
	}
	record.FileOverlaps = copySlice(record.FileOverlaps)
	for i := range record.FileOverlaps {
		record.FileOverlaps[i].Stages = copySlice(record.FileOverlaps[i].Stages)
	}
	return record
}

func cloneTrigger(record protocol.TriggerRecord) protocol.TriggerRecord {
	record.Event.Labels = copySlice(record.Event.Labels)
	record.Event.Metadata = maps.Clone(record.Event.Metadata)
	return record
}

func (features ClusterFeatures) clone() ClusterFeatures {
	if features.Watchdog != nil {
		watchdog := *features.Watchdog
		watchdog.Health = copySlice(watchdog.Health)
		watchdog.ActiveJobs = copySlice(watchdog.ActiveJobs)
		for i := range watchdog.ActiveJobs {
			watchdog.ActiveJobs[i].Anomalies = copySlice(watchdog.ActiveJobs[i].Anomalies)
		}
		watchdog.Alerts = copySlice(watchdog.Alerts)
		features.Watchdog = &watchdog
	}
	features.Workflows = copySlice(features.Workflows)
	if features.SelectedWorkflow != nil {
		record := cloneWorkflow(*features.SelectedWorkflow)
		features.SelectedWorkflow = &record
	}
	if features.Router != nil {
		status := *features.Router
		features.Router = &status
	}
	features.Threads = copySlice(features.Threads)
	features.Triggers = copySlice(features.Triggers)
	for i := range features.Triggers {
		features.Triggers[i] = cloneTrigger(features.Triggers[i])
	}
	if features.TriggerReply != nil {
		record := cloneTrigger(*features.TriggerReply)
		features.TriggerReply = &record
	}
	features.Tokens = copySlice(features.Tokens)
	if features.IssuedToken != nil {
		token := *features.IssuedToken
		features.IssuedToken = &token
	}
	features.AdminNotice = maps.Clone(features.AdminNotice)
	return features
}

func (s *AppStore) setWatchdogLocked(status protocol.WatchdogStatus) {
	count := 0
	for _, alert := range status.Alerts {
		if !alert.Acknowledged && alert.ResolvedAt.IsZero() {
			count++
		}
	}
	s.snap.Watchdog, s.snap.UnackedAlerts, s.snap.WatchdogError = &status, count, ""
}

type clusterRead func() func()

func readCluster[T any](fetch func() (T, error), apply func(T, error)) clusterRead {
	return func() func() {
		result, err := fetch()
		return func() { apply(result, err) }
	}
}

func (s *AppStore) pollAdmin(ctx context.Context, api *client.API, revision uint64, topics refreshTopics) {
	topics &= topicAdmin | topicTokens
	if topics == 0 {
		return
	}
	s.mu.Lock()
	if !s.adminPollCurrentLocked(ctx, api, revision, topics) {
		s.mu.Unlock()
		return
	}
	mode, id, offset := s.snap.TaskViewMode, s.snap.SelectedWorkflowID, s.snap.WorkflowsOffset
	if s.snap.Access.Scope == "viewer" || s.snap.Access.Scope == "operator" {
		topics &^= topicRouter | topicTokens
	}
	s.mu.Unlock()

	var reads []clusterRead
	if topics&topicWatchdog != 0 {
		reads = append(reads, readCluster(func() (protocol.WatchdogStatus, error) { return api.FetchWatchdog(ctx) },
			func(status protocol.WatchdogStatus, err error) {
				if err != nil {
					s.snap.WatchdogError = err.Error()
				} else {
					s.setWatchdogLocked(status)
				}
			}))
	}
	if topics&topicWorkflows != 0 && mode == TaskViewWorkflows {
		reads = append(reads, readCluster(func() (client.WorkflowPage, error) {
			return api.FetchWorkflows(ctx, client.WorkflowFilter{Offset: offset, Limit: WorkflowsPerPage})
		}, func(page client.WorkflowPage, err error) {
			s.snap.WorkflowsError = errorText(err)
			if err == nil {
				summaries := make([]WorkflowSummary, len(page.Items))
				for i, flow := range page.Items {
					summaries[i] = WorkflowSummary{WorkflowID: flow.WorkflowID, Mode: flow.Mode, Status: flow.Status,
						RepoPath: flow.RepoPath, StageCount: len(flow.Stages), ConflictCount: len(flow.FileOverlaps)}
				}
				s.snap.Workflows, s.snap.WorkflowsTotal = summaries, page.Total
			}
		}))
		if id != "" {
			reads = append(reads, readCluster(func() (protocol.WorkflowRecord, error) { return api.GetWorkflow(ctx, id) },
				func(record protocol.WorkflowRecord, err error) {
					s.snap.SelectedWorkflowError = errorText(err)
					if err == nil {
						s.setWorkflowDetailsLocked(record)
					}
				}))
		}
	}
	if topics&topicRouter != 0 {
		var statusErr, threadsErr, triggersErr error
		reads = append(reads,
			readCluster(func() (protocol.RouterStatus, error) { return api.FetchRouterStatus(ctx) },
				func(status protocol.RouterStatus, err error) {
					statusErr = err
					if err == nil {
						s.snap.Router = &status
					}
				}),
			readCluster(func() ([]protocol.ThreadSubscription, error) { return api.FetchRouterThreads(ctx, "") },
				func(threads []protocol.ThreadSubscription, err error) {
					threadsErr = err
					if err == nil {
						s.snap.Threads = threads
					}
				}),
			readCluster(func() ([]protocol.TriggerRecord, error) { return api.FetchTriggers(ctx, 30) },
				func(triggers []protocol.TriggerRecord, err error) {
					triggersErr = err
					if err == nil {
						s.snap.Triggers = triggers
					}
				}),
			func() func() {
				return func() { s.snap.RouterError = errorText(errors.Join(statusErr, threadsErr, triggersErr)) }
			},
		)
	}
	if topics&topicTokens != 0 {
		reads = append(reads, readCluster(func() ([]hub.TokenInfo, error) { return api.ListTokens(ctx) },
			func(tokens []hub.TokenInfo, err error) {
				s.snap.TokensError = errorText(err)
				if err == nil {
					s.snap.Tokens = tokens
				}
			}))
	}
	if len(reads) == 0 {
		return
	}
	var wg sync.WaitGroup
	results := make([]func(), len(reads))
	for i, read := range reads {
		wg.Go(func() { results[i] = read() })
	}
	wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.adminPollCurrentLocked(ctx, api, revision, topics) {
		return
	}
	for _, apply := range results {
		apply()
	}
	s.changedLocked()
}

func (s *AppStore) adminPollCurrentLocked(ctx context.Context, api *client.API, revision uint64, topics refreshTopics) bool {
	if s.closing || s.snap.WorkerOnly || s.snap.Connection != Connected || s.api != api {
		return false
	}
	if s.responseRevision != revision || ctx.Err() != nil {
		if s.streams.ctx != nil {
			s.requestTopicsLocked(topics)
		}
		return false
	}
	return true
}

func (s *AppStore) setWorkflowDetailsLocked(record protocol.WorkflowRecord) {
	for i := range record.Stages {
		record.Stages[i].DiffPatch = ""
	}
	s.snap.SelectedWorkflow = &record
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (s *AppStore) SelectWorkflow(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.snap.WorkerOnly || id == "" || id == s.snap.SelectedWorkflowID {
		return
	}
	s.snap.SelectedWorkflowID, s.snap.SelectedWorkflow, s.snap.SelectedWorkflowError = id, nil, ""
	s.invalidatePollLocked()
	s.changedLocked()
	s.requestTopicsLocked(topicWorkflows)
}

func (s *AppStore) WorkflowPage(offset int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	offset = max(0, offset)
	if s.closing || s.snap.WorkerOnly || offset == s.snap.WorkflowsOffset {
		return
	}
	s.snap.WorkflowsOffset, s.snap.Workflows, s.snap.WorkflowsError = offset, nil, ""
	s.invalidatePollLocked()
	s.changedLocked()
	s.requestTopicsLocked(topicWorkflows)
}

func (s *AppStore) OpenWorkflowJob(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.snap.WorkerOnly || !protocol.ValidJobID(id) {
		return
	}
	s.snap.TaskViewMode = TaskViewJobs
	s.selectJobLocked(id, nil)
	s.invalidatePollLocked()
	s.changedLocked()
	s.refresh()
}

func (s *AppStore) SubmitWorkflow(req protocol.WorkflowRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.snap.WorkerOnly || s.snap.Submitting || s.streams.ctx == nil || s.snap.Busy {
		return
	}
	req.Stages = copySlice(req.Stages)
	for i := range req.Stages {
		req.Stages[i].ExtraArgs = copySlice(req.Stages[i].ExtraArgs)
		req.Stages[i].Selector.RequireCaps = copySlice(req.Stages[i].Selector.RequireCaps)
	}
	if req.StopOnFailure != nil {
		value := *req.StopOnFailure
		req.StopOnFailure = &value
	}
	if req.PassSummary != nil {
		value := *req.PassSummary
		req.PassSummary = &value
	}
	api, ctx, session := s.api, s.streams.ctx, s.sessionRevision
	s.snap.Submitting, s.snap.Submission = true, Submission{}
	s.changedLocked()
	s.wg.Go(func() {
		record, err := api.StartWorkflow(ctx, req)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closing || s.api != api || s.sessionRevision != session || s.snap.WorkerOnly {
			return
		}
		result := Submission{Revision: s.snap.Revision + 1}
		if err == nil {
			s.clearSelectionLocked()
			s.snap.TaskViewMode = TaskViewWorkflows
			s.snap.SelectedWorkflowID, s.snap.SelectedWorkflowError = record.WorkflowID, ""
			s.setWorkflowDetailsLocked(record)
			s.snap.WorkflowsOffset = 0
			s.invalidatePollLocked()
		} else {
			result.Error = err.Error()
			var httpErr *client.HTTPError
			result.Uncertain = !errors.As(err, &httpErr) || httpErr.Status >= http.StatusInternalServerError
			if result.Uncertain {
				result.Error += "。提交结果未确认，请先刷新工作流列表。"
			}
		}
		s.snap.Submitting, s.snap.Submission = false, result
		s.changedLocked()
		s.refresh()
	})
}

type clusterAction func(context.Context, *client.API) (func() Notice, error)

func (s *AppStore) actOnCluster(area string, topics refreshTopics, run clusterAction) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.snap.WorkerOnly || s.snap.Busy || s.snap.AdminBusy != "" || s.streams.ctx == nil {
		return
	}
	api, ctx := s.api, s.streams.ctx
	s.snap.AdminBusy = area
	s.setAdminNoticeLocked(area, Notice{})
	s.changedLocked()
	s.wg.Go(func() {
		apply, err := run(ctx, api)
		s.mu.Lock()
		defer s.mu.Unlock()
		if ctx.Err() != nil || s.closing || s.snap.WorkerOnly || s.api != api {
			return
		}
		s.snap.AdminBusy = ""
		notice := Notice{}
		if err != nil {
			notice = Notice{Message: err.Error(), Error: true}
		} else if apply != nil {
			notice = apply()
		}
		s.setAdminNoticeLocked(area, notice)
		s.invalidatePollLocked()
		s.requestTopicsLocked(topics)
		s.changedLocked()
	})
}

func (s *AppStore) setAdminNoticeLocked(area string, notice Notice) {
	s.snap.AdminNotice = maps.Clone(s.snap.AdminNotice)
	if s.snap.AdminNotice == nil {
		s.snap.AdminNotice = make(map[string]Notice)
	}
	s.snap.AdminNotice[area] = notice
}

func (s *AppStore) ScanWatchdog() {
	s.actOnCluster(AdminWatchdog, topicWatchdog, func(ctx context.Context, api *client.API) (func() Notice, error) {
		status, err := api.ScanWatchdog(ctx)
		return func() Notice {
			s.setWatchdogLocked(status)
			return Notice{Message: "扫描完成"}
		}, err
	})
}

func (s *AppStore) AckWatchdogAlert(id, action string) {
	s.actOnCluster(AdminWatchdog, topicWatchdog|topicJobs, func(ctx context.Context, api *client.API) (func() Notice, error) {
		alert, err := api.AckWatchdogAlert(ctx, id, action)
		return func() Notice {
			if action != "ack" && alert.ActionTaken != action {
				return Notice{Message: alert.Detail, Error: true}
			}
			return Notice{Message: "告警已处理"}
		}, err
	})
}

func (s *AppStore) CancelWorkflow(id string) {
	s.actOnCluster(AdminWorkflow, topicWorkflows|topicJobs, func(ctx context.Context, api *client.API) (func() Notice, error) {
		record, err := api.CancelWorkflow(ctx, id)
		return func() Notice {
			if s.snap.SelectedWorkflowID == id {
				s.setWorkflowDetailsLocked(record)
			}
			return Notice{Message: "工作流已停止"}
		}, err
	})
}

func (s *AppStore) SetRouterThreadState(ref, status string) {
	s.actOnCluster(AdminRouter, topicRouter, func(ctx context.Context, api *client.API) (func() Notice, error) {
		_, err := api.SetRouterThreadState(ctx, ref, status)
		return func() Notice { return Notice{Message: "线程状态已更新"} }, err
	})
}

func (s *AppStore) EmitTrigger(event protocol.TriggerEvent) {
	event.Labels = copySlice(event.Labels)
	event.Metadata = maps.Clone(event.Metadata)
	s.actOnCluster(AdminRouter, topicRouter|topicJobs|topicWorkflows, func(ctx context.Context, api *client.API) (func() Notice, error) {
		record, err := api.EmitTrigger(ctx, event)
		return func() Notice {
			s.snap.TriggerReply = &record
			return Notice{Message: "触发已发送"}
		}, err
	})
}

func (s *AppStore) RefreshTokens() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closing && !s.snap.WorkerOnly && s.streams.ctx != nil {
		s.requestTopicsLocked(topicTokens)
	}
}

func (s *AppStore) IssueToken(nodeID string) {
	s.mu.RLock()
	revision := s.tokenSecretRevision
	s.mu.RUnlock()
	s.actOnCluster(AdminTokens, topicTokens|topicNodes, func(ctx context.Context, api *client.API) (func() Notice, error) {
		token, err := api.IssueToken(ctx, nodeID)
		return func() Notice {
			s.logs.remember(token.Token)
			if revision == s.tokenSecretRevision {
				s.snap.IssuedToken = &token
			}
			return Notice{Message: "节点令牌已签发"}
		}, err
	})
}

func (s *AppStore) ClearIssuedToken() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokenSecretRevision++
	if s.snap.IssuedToken != nil {
		s.snap.IssuedToken = nil
		s.changedLocked()
	}
}

func (s *AppStore) RevokeToken(nodeID string) {
	s.actOnCluster(AdminTokens, topicTokens|topicNodes, func(ctx context.Context, api *client.API) (func() Notice, error) {
		err := api.RevokeToken(ctx, nodeID)
		return func() Notice {
			if s.snap.IssuedToken != nil && s.snap.IssuedToken.NodeID == nodeID {
				s.snap.IssuedToken = nil
			}
			return Notice{Message: "节点令牌已吊销"}
		}, err
	})
}
