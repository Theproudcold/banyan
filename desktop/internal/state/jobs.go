package state

import (
	"context"
	"errors"
	"maps"
	"net/http"

	"banyan/desktop/internal/client"
	"banyan/desktop/internal/host"
	"banyan/internal/hub"
	"banyan/internal/protocol"
)

type Submission struct {
	Revision     uint64
	JobID, Error string
	Uncertain    bool
}

func (s *AppStore) clonePhase2(snap *AppSnapshot) {
	snap.Settings = snap.Settings.Clone()
	snap.Doctor.Tools = copySlice(snap.Doctor.Tools)
	snap.Doctor.Agents = cloneAgentStatuses(snap.Doctor.Agents)
	snap.MCP = maps.Clone(snap.MCP)
	snap.MCPChannel.Args = copySlice(snap.MCPChannel.Args)
	snap.Sessions = copySlice(snap.Sessions)
	for i := range snap.Sessions {
		snap.Sessions[i].NodeIDs = copySlice(snap.Sessions[i].NodeIDs)
	}
	if snap.SelectedSession != nil {
		detail := *snap.SelectedSession
		detail.NodeIDs = copySlice(detail.NodeIDs)
		detail.Jobs = copySlice(detail.Jobs)
		for i := range detail.Jobs {
			detail.Jobs[i] = cloneJob(detail.Jobs[i])
		}
		snap.SelectedSession = &detail
	}
	if snap.SelectedJob != nil {
		job := cloneJob(*snap.SelectedJob)
		snap.SelectedJob = &job
	}
}

func cloneJob(job protocol.JobRecord) protocol.JobRecord {
	job.ChangedFiles = copySlice(job.ChangedFiles)
	job.ErrorHighlights = copySlice(job.ErrorHighlights)
	job.Steps = copySlice(job.Steps)
	job.Request.Args = copySlice(job.Request.Args)
	job.Request.Env = maps.Clone(job.Request.Env)
	job.Request.Selector.RequireCaps = copySlice(job.Request.Selector.RequireCaps)
	job.Request.Payload = copySlice(job.Request.Payload)
	if job.Plugin != nil {
		result := *job.Plugin
		result.Images = copySlice(result.Images)
		result.ImageArtifacts = copySlice(result.ImageArtifacts)
		job.Plugin = &result
	}
	if job.Sync != nil {
		result := *job.Sync
		result.KnownCommits = copySlice(result.KnownCommits)
		result.Warnings = copySlice(result.Warnings)
		job.Sync = &result
	}
	if job.Transfer != nil {
		result := *job.Transfer
		result.Files = copySlice(result.Files)
		result.Warnings = copySlice(result.Warnings)
		job.Transfer = &result
	}
	if job.Session != nil {
		session := *job.Session
		job.Session = &session
	}
	return job
}

func (s *AppStore) RefreshJobs() { s.refresh() }

// OpenDeviceJobs changes the filter and selection together. A prior session or
// page must never hide the job that the device or alert linked to.
func (s *AppStore) OpenDeviceJobs(nodeID, status, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.snap.WorkerOnly || id != "" && !protocol.ValidJobID(id) {
		return
	}
	s.snap.TaskViewMode = TaskViewJobs
	s.snap.SelectedSessionID, s.snap.SelectedSession, s.snap.SelectedSessionError = "", nil, ""
	if id == "" {
		s.clearSelectionLocked()
	} else {
		s.selectJobLocked(id, nil)
	}
	s.snap.JobsTotal = 0
	s.setJobFilterLocked(client.JobFilter{NodeID: nodeID, Status: status, Limit: JobsPerPage})
}

func (s *AppStore) FilterJobs(nodeID, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	filter := client.JobFilter{NodeID: nodeID, Status: status, SessionID: s.snap.JobFilter.SessionID, Limit: JobsPerPage}
	if filter.NodeID != s.snap.JobFilter.NodeID || filter.Status != s.snap.JobFilter.Status {
		s.snap.JobsTotal = 0
		s.setJobFilterLocked(filter)
	}
}

func (s *AppStore) invalidatePollLocked() {
	s.responseRevision++
	if s.cancelPoll != nil {
		s.cancelPoll()
	}
}

func (s *AppStore) setJobFilterLocked(filter client.JobFilter) {
	s.invalidatePollLocked()
	s.snap.JobFilter = filter
	s.snap.JobsOffset, s.snap.Jobs, s.snap.JobsError = filter.Offset, nil, ""
	s.changedLocked()
	s.refresh()
}

func (s *AppStore) clearSelectionLocked() {
	s.stopJobStreamLocked()
	s.snap.LiveLog = LiveJobLog{}
	if s.cancelSelection != nil {
		s.cancelSelection()
	}
	for i, cancel := range s.cancelArtifact {
		if cancel != nil {
			cancel()
			s.cancelArtifact[i] = nil
		}
		s.artifactRevision[i]++
	}
	s.snap.SelectedJobID, s.snap.SelectedJobError, s.snap.SelectedJob = "", "", nil
	s.snap.Log, s.snap.Diff, s.snap.Image = TextArtifact{}, TextArtifact{}, ImageArtifact{}
}

func (s *AppStore) selectJobLocked(id string, record *protocol.JobRecord) {
	s.clearSelectionLocked()
	s.selectionContext, s.cancelSelection = context.WithCancel(s.ctx)
	s.snap.SelectedJobID, s.snap.SelectedJob = id, record
}

func (s *AppStore) SelectJob(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || id == s.snap.SelectedJobID || !protocol.ValidJobID(id) {
		return
	}
	s.selectJobLocked(id, nil)
	s.invalidatePollLocked()
	s.changedLocked()
	s.refresh()
}

func (s *AppStore) SetTaskViewMode(mode string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.snap.TaskViewMode == mode ||
		(mode != TaskViewSessions && mode != TaskViewJobs && mode != TaskViewWorkflows) ||
		(mode == TaskViewWorkflows && s.snap.WorkerOnly) {
		return
	}
	if mode == TaskViewWorkflows {
		s.clearSelectionLocked()
	}
	s.snap.TaskViewMode = mode
	s.invalidatePollLocked()
	s.changedLocked()
	s.refresh()
}

func (s *AppStore) FilterSessions(nodeID, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	filter := s.snap.SessionFilter
	if s.closing || (filter.NodeID == nodeID && filter.Status == status) {
		return
	}
	filter.NodeID, filter.Status, filter.Offset, filter.Limit = nodeID, status, 0, SessionsPerPage
	s.snap.SessionsTotal = 0
	s.setSessionFilterLocked(filter)
}

func (s *AppStore) SessionPage(offset int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	offset = max(0, offset)
	if s.closing || offset == s.snap.SessionsOffset {
		return
	}
	filter := s.snap.SessionFilter
	filter.Offset, filter.Limit = offset, SessionsPerPage
	s.setSessionFilterLocked(filter)
}

func (s *AppStore) setSessionFilterLocked(filter client.SessionFilter) {
	s.snap.SessionFilter = filter
	s.snap.SessionsOffset, s.snap.Sessions, s.snap.SessionsError = filter.Offset, nil, ""
	s.invalidatePollLocked()
	s.changedLocked()
	s.refresh()
}

func (s *AppStore) selectSessionLocked(id string) {
	s.snap.SelectedSessionID, s.snap.SelectedSession, s.snap.SelectedSessionError = id, nil, ""
	s.clearSelectionLocked()
}

func (s *AppStore) SelectSession(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || id == s.snap.SelectedSessionID || !protocol.ValidSessionID(id) {
		return
	}
	s.selectSessionLocked(id)
	s.invalidatePollLocked()
	s.changedLocked()
	s.refresh()
}

func (s *AppStore) SelectSessionJob(job protocol.JobRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.snap.SelectedSession == nil || job.JobID == s.snap.SelectedJobID {
		return
	}
	for _, current := range s.snap.SelectedSession.Jobs {
		if current.JobID == job.JobID {
			s.selectJobLocked(current.JobID, &current)
			s.changedLocked()
			return
		}
	}
}

func sessionTerminal(status string) bool {
	return (protocol.JobResult{Status: status}).Terminal()
}

// Off-page sessions can change too, for example when a status filter hides a
// previously completed session as soon as it receives a new running job.
func sessionNeedsRefresh(selected protocol.SessionSummary, page []protocol.SessionSummary) bool {
	for _, item := range page {
		if item.SessionID == selected.SessionID {
			return item.JobCount != selected.JobCount || item.Status != selected.Status || !item.UpdatedAt.Equal(selected.UpdatedAt)
		}
	}
	return true
}

func (s *AppStore) applySessionPoll(revision uint64, status hub.Status, statusErr error, page client.SessionPage, listErr error,
	health host.LocalRuntimeStatus, id string, detail *protocol.SessionDetail, detailErr error,
	jobID string, job *protocol.JobRecord, jobErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if revision != s.responseRevision || s.closing {
		return
	}
	s.applyJobSelectionLocked(jobID, job, jobErr)
	s.applySessionSelectionLocked(id, detail, detailErr)
	if s.applyStatusLocked(status, statusErr, health) {
		s.snap.WorkerOnly = false
		s.applySessionPageLocked(page, listErr)
	}
	s.changedLocked()
}

func (s *AppStore) applySessionSelectionLocked(id string, detail *protocol.SessionDetail, detailErr error) {
	if id != "" && id == s.snap.SelectedSessionID {
		if detail != nil {
			s.snap.SelectedSession, s.snap.SelectedSessionError = detail, ""
			for _, child := range detail.Jobs {
				if child.JobID == s.snap.SelectedJobID {
					s.applyJobSelectionLocked(child.JobID, &child, nil)
					break
				}
			}
		} else if detailErr != nil {
			s.snap.SelectedSessionError = detailErr.Error()
		}
	}
}

func (s *AppStore) applySessionPageLocked(page client.SessionPage, err error) {
	if err != nil {
		s.snap.SessionsError = err.Error()
	} else {
		s.snap.Sessions, s.snap.SessionsTotal, s.snap.SessionsError = page.Items, page.Total, ""
	}
}

func (s *AppStore) CancelSession(id string) {
	s.run(func() error {
		if s.api == nil {
			return errors.New("请先连接主机")
		}
		result, err := s.api.CancelSession(s.ctx, id)
		if err == nil {
			s.mu.Lock()
			s.applyCancelledJobsLocked(result.Cancelled)
			s.mu.Unlock()
		}
		return err
	})
}

func (s *AppStore) applyCancelledJobsLocked(records []protocol.JobRecord) {
	if len(records) == 0 {
		return
	}
	updated := make(map[string]protocol.JobRecord, len(records))
	for _, job := range records {
		updated[job.JobID] = job
	}
	jobs := copySlice(s.snap.Jobs)
	for i := range jobs {
		if job, ok := updated[jobs[i].ID]; ok {
			jobs[i].Status, jobs[i].Terminal = job.Status, job.Terminal()
		}
	}
	s.snap.Jobs = jobs
	if job, ok := updated[s.snap.SelectedJobID]; ok {
		s.snap.SelectedJob, s.snap.SelectedJobError = &job, ""
	}
	if s.snap.SelectedSession != nil {
		detail := *s.snap.SelectedSession
		detail.Jobs = copySlice(detail.Jobs)
		for i := range detail.Jobs {
			if job, ok := updated[detail.Jobs[i].JobID]; ok {
				detail.Jobs[i] = job
			}
		}
		s.snap.SelectedSession = &detail
	}
}

func (s *AppStore) SubmitCommand(req protocol.JobRequest) {
	req.Args, req.Env = copySlice(req.Args), maps.Clone(req.Env)
	req.Payload, req.Selector.RequireCaps = copySlice(req.Payload), copySlice(req.Selector.RequireCaps)
	s.submit(func(ctx context.Context, api *client.API) (protocol.JobRecord, error) {
		return api.RunCommand(ctx, req)
	})
}

func (s *AppStore) SubmitPipeline(req protocol.PipelineRequest) {
	req.Steps, req.Selector.RequireCaps = copySlice(req.Steps), copySlice(req.Selector.RequireCaps)
	for i := range req.Steps {
		req.Steps[i].Args = copySlice(req.Steps[i].Args)
		req.Steps[i].Env = maps.Clone(req.Steps[i].Env)
	}
	req.Snapshot = nil // the host builds its own snapshot
	s.submit(func(ctx context.Context, api *client.API) (protocol.JobRecord, error) {
		return api.RunPipeline(ctx, req)
	})
}

func (s *AppStore) SubmitCodex(req protocol.RemoteCodexRequest) {
	req.ExtraArgs, req.Selector.RequireCaps = copySlice(req.ExtraArgs), copySlice(req.Selector.RequireCaps)
	req.Snapshot = nil
	s.submit(func(ctx context.Context, api *client.API) (protocol.JobRecord, error) { return api.RunCodex(ctx, req) })
}

func (s *AppStore) SubmitAgent(req protocol.RemoteAgentRequest) {
	req.ExtraArgs, req.Selector.RequireCaps = copySlice(req.ExtraArgs), copySlice(req.Selector.RequireCaps)
	req.Snapshot = nil
	s.submit(func(ctx context.Context, api *client.API) (protocol.JobRecord, error) { return api.RunAgent(ctx, req) })
}

func (s *AppStore) submit(run func(context.Context, *client.API) (protocol.JobRecord, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.snap.Submitting || s.snap.WorkerOnly {
		return
	}
	api, session := s.api, s.sessionRevision
	s.snap.Submitting = true
	s.snap.Submission = Submission{}
	s.changedLocked()
	s.wg.Go(func() {
		var job protocol.JobRecord
		var err error
		if api == nil {
			err = errors.New("请先连接主机")
		} else {
			job, err = run(s.ctx, api)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closing || session != s.sessionRevision {
			return
		}
		result := Submission{Revision: s.snap.Revision + 1, JobID: job.JobID}
		if err == nil {
			if s.snap.TaskViewMode == TaskViewWorkflows {
				s.snap.TaskViewMode = TaskViewSessions
			}
			if job.Session != nil && job.Session.ID != "" {
				s.selectSessionLocked(job.Session.ID)
				s.snap.SessionFilter.Offset, s.snap.SessionsOffset = 0, 0
				s.snap.Sessions = nil
			} else {
				s.snap.SelectedSessionID, s.snap.SelectedSession, s.snap.SelectedSessionError = "", nil, ""
			}
			s.selectJobLocked(job.JobID, &job)
			s.snap.JobFilter.Offset, s.snap.JobsOffset = 0, 0
			s.snap.Jobs = nil
			s.invalidatePollLocked()
		} else {
			result.Error = err.Error()
			var httpErr *client.HTTPError
			result.Uncertain = api != nil && (!errors.As(err, &httpErr) || httpErr.Status >= http.StatusInternalServerError)
			if result.Uncertain {
				result.Error += "。提交结果未确认，请先刷新任务列表，核对后再提交。"
			}
		}
		s.snap.Submitting, s.snap.Submission = false, result
		s.changedLocked()
		s.refresh()
	})
}
