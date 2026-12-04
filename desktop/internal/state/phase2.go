package state

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"banyan/desktop/internal/client"
	"banyan/desktop/internal/host"
	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/logclean"
	"banyan/internal/protocol"
)

type Submission struct {
	Revision     uint64
	JobID, Error string
	Uncertain    bool
}

type TextArtifact struct {
	Busy                             bool
	Error, ID, Grep, Text            string
	Offset, Limit, Total, NextOffset int
	Truncated, Inline                bool
}

type ImageArtifact struct {
	Busy            bool
	Error, ID, MIME string
	data            string
	Revision        uint64
}

func (i ImageArtifact) HasData() bool { return i.data != "" }
func (i ImageArtifact) Bytes() []byte { return []byte(i.data) }

type MCPState struct {
	host.MCPClientStatus
	Snippet      string
	CLI          string
	Busy         bool
	Removed      bool
	Install      host.MCPInstallResult
	InstallError string
	Test         host.MCPTestResult
	TestError    string
}

type MCPChannelState struct {
	Busy    bool
	Command string
	Args    []string
	Snippet string
	Test    host.MCPTestResult
	Error   string
}

type FullSettings struct {
	host.CoreSettings
	StartOnLogin, StartMinimized, CloseToTray bool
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
	if s.closing || s.snap.TaskViewMode == mode || (mode != TaskViewSessions && mode != TaskViewJobs) {
		return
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
	if id != "" && id == s.snap.SelectedSessionID {
		if detail != nil {
			s.snap.SelectedSession, s.snap.SelectedSessionError = detail, ""
			for _, child := range detail.Jobs {
				if child.JobID == s.snap.SelectedJobID {
					s.snap.SelectedJob, s.snap.SelectedJobError = &child, ""
					break
				}
			}
		} else if detailErr != nil {
			s.snap.SelectedSessionError = detailErr.Error()
		}
	}
	if s.applyStatusLocked(status, statusErr, health) {
		if listErr != nil {
			s.snap.SessionsError = listErr.Error()
		} else {
			s.snap.Sessions, s.snap.SessionsTotal, s.snap.SessionsError = page.Items, page.Total, ""
		}
	}
	s.changedLocked()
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

func (s *AppStore) RefreshNodeCapabilities(nodeID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.snap.RefreshingNodes[nodeID] {
		return
	}
	if s.api == nil {
		s.snap.Notice = Notice{Message: "请先连接主机", Error: true}
		s.changedLocked()
		return
	}
	api, session := s.api, s.sessionRevision
	refreshing := maps.Clone(s.snap.RefreshingNodes)
	if refreshing == nil {
		refreshing = make(map[string]bool)
	}
	refreshing[nodeID] = true
	s.snap.RefreshingNodes = refreshing
	s.changedLocked()
	s.wg.Go(func() {
		node, err := api.RefreshNode(s.ctx, nodeID, true)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closing || session != s.sessionRevision {
			return
		}
		refreshing := maps.Clone(s.snap.RefreshingNodes)
		delete(refreshing, nodeID)
		s.snap.RefreshingNodes = refreshing
		if err != nil {
			s.snap.Notice = Notice{Message: fmt.Sprintf("无法刷新设备能力：%v", err), Error: true}
		} else {
			index := slices.IndexFunc(s.snap.Nodes, func(entry Node) bool { return entry.ID == nodeID })
			next := copySlice(s.snap.Nodes)
			if index < 0 {
				next = append(next, nodeFromInfo(node))
			} else {
				next[index] = nodeFromInfo(node)
			}
			s.snap.Nodes = next
			s.snap.Notice = Notice{Message: "设备能力已刷新"}
			// A poll started before the refresh completed may still have the old capabilities.
			s.invalidatePollLocked()
		}
		s.changedLocked()
		s.refresh()
	})
}

func (s *AppStore) submit(run func(context.Context, *client.API) (protocol.JobRecord, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.snap.Submitting {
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

const (
	logSlot = iota
	diffSlot
	imageSlot
)

func (s *AppStore) artifact(slot int, start func(), read func(context.Context, *client.API, protocol.JobRecord) func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.snap.SelectedJob == nil {
		return
	}
	if cancel := s.cancelArtifact[slot]; cancel != nil {
		cancel()
	}
	ctx, cancel := context.WithCancel(s.selectionContext)
	s.cancelArtifact[slot] = cancel
	s.artifactRevision[slot]++
	version := s.artifactRevision[slot]
	start()
	if slot == imageSlot {
		s.snap.Image.Revision = version
	}
	s.changedLocked()
	api, job := s.api, *s.snap.SelectedJob
	s.wg.Go(func() {
		defer cancel()
		finish := read(ctx, api, job)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closing || s.artifactRevision[slot] != version {
			return
		}
		finish()
		if slot == imageSlot {
			s.snap.Image.Revision = version
		}
		s.cancelArtifact[slot] = nil
		s.changedLocked()
	})
}

func (s *AppStore) LoadLogArtifact(nodeID, artifactID string, offset, limit int, grep string) {
	s.loadText(logSlot, nodeID, artifactID, offset, limit, grep)
}

func (s *AppStore) LoadDiffArtifact(nodeID, artifactID string, offset, limit int) {
	s.loadText(diffSlot, nodeID, artifactID, offset, limit, "")
}

func (s *AppStore) loadText(slot int, nodeID, id string, offset, limit int, grep string) {
	initial := TextArtifact{ID: id, Offset: max(1, offset), Limit: min(200, max(1, limit)), Grep: grep}
	destination := &s.snap.Log
	if slot == diffSlot {
		destination = &s.snap.Diff
	}
	s.artifact(slot, func() {
		*destination = initial
		destination.Busy = true
	}, func(ctx context.Context, api *client.API, job protocol.JobRecord) func() {
		result := initial
		switch {
		case slot == diffSlot && job.DiffPatch != "":
			result.Inline = true
			text, err := inlineDiff(job)
			result.Text = text
			if err != nil {
				result.Error = err.Error()
			}
		case api == nil:
			result.Error = "请先连接主机"
		default:
			page, err := api.ReadArtifact(ctx, nodeID, protocol.ReadArtifactRequest{
				ArtifactID: id, OffsetLine: result.Offset, LimitLines: result.Limit, Grep: grep,
			})
			if err != nil {
				result.Error = err.Error()
			} else {
				result.Text = strings.Join(page.Lines, "\n")
				result.Total, result.NextOffset, result.Truncated = page.TotalLines, page.NextOffset, page.Truncated
				if result.NextOffset == 0 && len(page.Lines) == result.Limit && result.Offset+result.Limit <= page.TotalLines {
					result.NextOffset = result.Offset + result.Limit
				}
			}
		}
		return func() { *destination = result }
	})
}

func inlineDiff(job protocol.JobRecord) (string, error) {
	switch strings.ToLower(job.DiffPatchEncoding) {
	case "", "plain", "text", "utf-8":
		return job.DiffPatch, nil
	case "base64":
		raw, err := base64.StdEncoding.DecodeString(job.DiffPatch)
		if err == nil {
			return string(raw), nil
		}
		return "", errors.New("任务内的补丁编码有误")
	default:
		return "", errors.New("无法识别任务内补丁的编码")
	}
}

func InlineImageID(index int) string { return ":" + strconv.Itoa(index) }

func (s *AppStore) LoadImageArtifact(nodeID, artifactID string) {
	s.artifact(imageSlot, func() {
		s.snap.Image = ImageArtifact{ID: artifactID, Busy: true}
	}, func(ctx context.Context, api *client.API, job protocol.JobRecord) func() {
		result := ImageArtifact{ID: artifactID}
		var raw []byte
		var err error
		if indexText, ok := strings.CutPrefix(artifactID, ":"); ok {
			index, indexErr := strconv.Atoi(indexText)
			if indexErr != nil || job.Plugin == nil || index < 0 || index >= len(job.Plugin.Images) {
				err = errors.New("任务内找不到这张截图")
			} else {
				image := job.Plugin.Images[index]
				result.MIME = image.MIMEType
				if len(image.Data) > base64.StdEncoding.EncodedLen(logclean.MaxRawArtifactBytes) {
					err = errors.New("原图超过 16 MiB")
				} else {
					raw, err = base64.StdEncoding.DecodeString(image.Data)
					if err != nil || len(raw) == 0 || len(raw) > logclean.MaxRawArtifactBytes {
						err = errors.New("任务内的截图内容有误")
					}
				}
			}
		} else if api == nil {
			err = errors.New("请先连接主机")
		} else {
			raw, result.MIME, err = api.ReadRawImage(ctx, nodeID, artifactID)
		}
		if err != nil {
			result.Error = err.Error()
		} else {
			result.data = string(raw)
		}
		return func() { s.snap.Image = result }
	})
}

// ReadFullDiff fetches a complete patch for clipboard or export, independent of
// the detail page cursor. Switching tasks cancels the read before delivery.
func (s *AppStore) ReadFullDiff(done func(string, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.snap.SelectedJob == nil {
		return
	}
	ctx, api, job := s.selectionContext, s.api, *s.snap.SelectedJob
	s.wg.Go(func() {
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		var patch string
		var err error
		if job.DiffPatch != "" {
			patch, err = inlineDiff(job)
		} else if api == nil || job.DiffArtifactID == "" {
			err = errors.New("没有可导出的补丁")
		} else {
			var out strings.Builder
			for offset := 1; ; {
				page, readErr := api.ReadArtifact(ctx, job.NodeID, protocol.ReadArtifactRequest{
					ArtifactID: job.DiffArtifactID, OffsetLine: offset, LimitLines: logclean.MaxSliceLines,
				})
				if readErr != nil {
					err = readErr
					break
				}
				if page.LinesClipped || page.Truncated && offset+len(page.Lines) > page.TotalLines {
					err = errors.New("补丁包含被截断的行，无法导出完整补丁")
					break
				}
				for _, line := range page.Lines {
					out.WriteString(line)
					out.WriteByte('\n')
				}
				if out.Len() > logclean.MaxRawArtifactBytes {
					err = errors.New("补丁超过 16 MiB，无法一次导出")
					break
				}
				offset += len(page.Lines)
				if offset > page.TotalLines || len(page.Lines) == 0 {
					patch = out.String()
					break
				}
			}
		}
		done(patch, err)
	})
}

func (s *AppStore) CheckDoctor() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return
	}
	if s.cancelDoctor != nil {
		s.cancelDoctor()
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.cancelDoctor = cancel
	s.doctorRevision++
	revision, session := s.doctorRevision, s.sessionRevision
	s.snap.DoctorBusy = true
	s.changedLocked()
	s.wg.Go(func() {
		defer cancel()
		report := host.CheckEnvironment(ctx)
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.closing && revision == s.doctorRevision && session == s.sessionRevision {
			s.snap.Doctor, s.snap.DoctorBusy = report, false
			s.cancelDoctor = nil
			s.changedLocked()
		}
	})
}

func (s *AppStore) ApplyPlugins(enabled map[string]bool) {
	enabled = maps.Clone(enabled)
	s.run(func() error {
		if s.runtime == nil {
			return errors.New("请先启动本机执行")
		}
		snap := s.Snapshot()
		save := func(cfg config.Config) error {
			if snap.Runtime.HubRunning && !snap.Runtime.ExternalHub && !snap.LastSuccess.IsZero() {
				cfg.GlobalPaused = snap.Paused
			}
			return s.paths.SaveCore(cfg)
		}
		if err := s.runtime.ApplyPlugins(s.ctx, enabled, save); err != nil {
			return err
		}
		s.core = s.runtime.Config()
		health := s.runtime.LocalHealth()
		s.mu.Lock()
		s.snap.Plugins, s.snap.Runtime = host.ListLocalPlugins(s.core), health
		s.snap.Notice = Notice{Message: "本机插件已更新，正在重新连接"}
		s.mu.Unlock()
		return nil
	})
}

// SaveDesktopPrefs updates the desktop configuration without reloading local services.
func (s *AppStore) SaveDesktopPrefs(startOnLogin, startMinimized, closeToTray bool, login ...func(bool) error) {
	s.run(func() error {
		previous := s.Snapshot().Prefs
		prefs := previous
		prefs.StartOnLogin, prefs.StartMinimized, prefs.CloseToTray = startOnLogin, startMinimized, closeToTray
		if prefs == previous {
			return nil
		}
		loginChanged := len(login) > 0 && login[0] != nil && prefs.StartOnLogin != previous.StartOnLogin
		if loginChanged {
			if err := login[0](prefs.StartOnLogin); err != nil {
				return fmt.Errorf("无法更新登录启动设置：%w", err)
			}
		}
		if err := s.paths.SaveDesktop(prefs); err != nil {
			if loginChanged {
				err = errors.Join(err, login[0](previous.StartOnLogin))
			}
			return err
		}
		s.mu.Lock()
		s.snap.Prefs = s.preservePendingTheme(prefs)
		s.mu.Unlock()
		return nil
	})
}

func (s *AppStore) SaveSettings(settings FullSettings, login ...func(bool) error) {
	settings.CoreSettings = settings.CoreSettings.Clone()
	s.run(func() error {
		snap := s.Snapshot()
		prefs := snap.Prefs
		prefs.StartOnLogin, prefs.StartMinimized, prefs.CloseToTray = settings.StartOnLogin, settings.StartMinimized, settings.CloseToTray
		save := func(core config.Config) error {
			if snap.Runtime.HubRunning && !snap.Runtime.ExternalHub && !snap.LastSuccess.IsZero() {
				core.GlobalPaused = snap.Paused
			}
			loginChanged := len(login) > 0 && login[0] != nil && prefs.StartOnLogin != snap.Prefs.StartOnLogin
			if loginChanged {
				if err := login[0](prefs.StartOnLogin); err != nil {
					return fmt.Errorf("无法更新登录启动设置：%w", err)
				}
			}
			if err := s.paths.Save(core, prefs); err != nil {
				if loginChanged {
					err = errors.Join(err, login[0](snap.Prefs.StartOnLogin))
				}
				return err
			}
			return nil
		}
		if s.runtime != nil {
			if err := s.runtime.UpdateSettings(s.ctx, settings.CoreSettings, save); err != nil {
				return err
			}
			s.core = s.runtime.Config()
		} else {
			core, err := settings.CoreSettings.Apply(s.core)
			if err != nil {
				return err
			}
			if err := save(core); err != nil {
				return err
			}
			s.core = core
		}
		s.mu.Lock()
		s.snap.NodeName, s.snap.Prefs, s.snap.Settings = s.core.NodeName, s.preservePendingTheme(prefs), host.SettingsFrom(s.core)
		if prefs.Mode == host.Host && !snap.Runtime.ExternalHub {
			s.snap.HubName = s.core.NodeName
		}
		s.snap.Notice = Notice{Message: "设置已保存"}
		s.mu.Unlock()
		return nil
	})
}

func (s *AppStore) TestHubConnection() {
	s.run(func() error {
		s.mu.Lock()
		s.snap.HubTest = Notice{}
		s.mu.Unlock()
		var err error
		if s.api == nil {
			err = errors.New("请先连接主机")
		} else {
			_, err = s.api.FetchStatus(s.ctx)
		}
		result := Notice{Message: "主机已连通"}
		if err != nil {
			result = Notice{Message: err.Error(), Error: true}
		}
		s.mu.Lock()
		s.snap.HubTest = result
		if authFailed(err) {
			s.snap.Connection, s.snap.ConnectionError = Disconnected, err.Error()
			s.snap.AuthFailed = true
		}
		s.mu.Unlock()
		return nil
	})
}

func (s *AppStore) RefreshMCP() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return
	}
	if exe, err := os.Executable(); err == nil {
		s.setMCPChannelConfigLocked(exe)
		s.changedLocked()
	}
	for _, client := range host.AllMCPClients() {
		s.mcpActionLocked(client, "", inspectMCPClient)
	}
}

func (s *AppStore) ChooseMCPPath(client host.MCPClient, path string) {
	s.mcpAction(client, path, inspectMCPClient)
}

func inspectMCPClient(client host.MCPClient, target, core, exe string, current MCPState) MCPState {
	status := host.InspectMCP(client, target, core, exe)
	if current.Path != status.Path {
		return MCPState{MCPClientStatus: status}
	}
	current.MCPClientStatus = status
	return current
}

func (s *AppStore) InstallMCP(client host.MCPClient, path string) {
	s.mcpAction(client, path, installMCPClient)
}

func installMCPClient(client host.MCPClient, target, core, exe string, current MCPState) MCPState {
	result, err := host.InstallMCP(client, target, core, exe)
	current.Install, current.InstallError, current.Removed = result, "", false
	if err != nil {
		current.InstallError = err.Error()
	} else {
		current.MCPClientStatus = host.InspectMCP(client, cmp.Or(result.Path, target), core, exe)
	}
	return current
}

func (s *AppStore) InstallAllOutdatedMCP() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, client := range host.AllMCPClients() {
		if current := s.snap.MCP[client]; current.Configured && !current.Matches && !current.Busy {
			s.mcpActionLocked(client, "", installMCPClient)
		}
	}
}

func (s *AppStore) UninstallMCP(client host.MCPClient, path string) {
	s.mcpAction(client, path, func(client host.MCPClient, target, core, exe string, current MCPState) MCPState {
		result, err := s.paths.UninstallMCP(client, target)
		current.Install, current.InstallError, current.Removed = result, "", err == nil
		if err != nil {
			current.InstallError = err.Error()
		} else {
			current.MCPClientStatus = host.InspectMCP(client, cmp.Or(result.Path, target), core, exe)
		}
		return current
	})
}

func (s *AppStore) TestMCPChannel() {
	s.testMCPChannel("", "")
}

func (s *AppStore) TestMCP(client host.MCPClient, path string) {
	s.testMCPChannel(client, path)
}

func (s *AppStore) testMCPChannel(client host.MCPClient, path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.snap.MCP[client]
	if s.closing || s.snap.MCPChannel.Busy || current.Busy {
		return
	}
	session := s.sessionRevision
	channel := &s.snap.MCPChannel
	channel.Busy, channel.Test, channel.Error = true, host.MCPTestResult{}, ""
	if client != "" {
		current.Busy = true
		s.setMCPStateLocked(client, current)
	} else {
		s.changedLocked()
	}
	s.wg.Go(func() {
		exe, err := os.Executable()
		result := host.MCPTestResult{Stage: host.MCPStart}
		if err == nil {
			result, err = host.TestMCPConnection(s.ctx, exe, s.paths.Core)
			if client != "" {
				current = inspectMCPClient(client, cmp.Or(path, current.Path), s.paths.Core, exe, current)
				setMCPClientConfig(client, s.paths.Core, exe, &current)
			}
		}
		message := ""
		if err != nil {
			message = err.Error()
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if session != s.sessionRevision || s.closing {
			return
		}
		s.ensureMCPChannelConfigLocked(exe)
		s.snap.MCPChannel.Busy, s.snap.MCPChannel.Test, s.snap.MCPChannel.Error = false, result, message
		if client != "" {
			current.Busy, current.Test, current.TestError = false, result, message
			s.setMCPStateLocked(client, current)
		} else {
			s.changedLocked()
		}
	})
}

type mcpClientAction func(client host.MCPClient, target, core, exe string, current MCPState) MCPState

func (s *AppStore) mcpAction(client host.MCPClient, path string, action mcpClientAction) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mcpActionLocked(client, path, action)
}

func (s *AppStore) mcpActionLocked(client host.MCPClient, path string, action mcpClientAction) {
	current := s.snap.MCP[client]
	if s.closing || current.Busy {
		return
	}
	session := s.sessionRevision
	target := cmp.Or(path, current.Path)
	current.Busy = true
	s.setMCPStateLocked(client, current)
	s.wg.Go(func() {
		exe, err := os.Executable()
		result := current
		if err == nil {
			result = action(client, target, s.paths.Core, exe, current)
			setMCPClientConfig(client, s.paths.Core, exe, &result)
		} else {
			result.Error = "无法定位 Banyan 程序"
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if session == s.sessionRevision && !s.closing {
			s.ensureMCPChannelConfigLocked(exe)
			result.Busy = false
			s.setMCPStateLocked(client, result)
		}
	})
}

func setMCPClientConfig(client host.MCPClient, core, exe string, result *MCPState) {
	result.Snippet, _ = host.MCPConfigSnippet(client, core, exe)
	result.CLI = host.MCPCLICommand(client, core, exe)
}

func (s *AppStore) ensureMCPChannelConfigLocked(exe string) {
	channel := s.snap.MCPChannel
	if channel.Command == "" || len(channel.Args) == 0 || channel.Snippet == "" {
		s.setMCPChannelConfigLocked(exe)
	}
}

func (s *AppStore) setMCPChannelConfigLocked(exe string) {
	if config, err := host.BuildGenericMCPConfig(s.paths.Core, exe); err == nil {
		s.snap.MCPChannel.Command, s.snap.MCPChannel.Args, s.snap.MCPChannel.Snippet = config.Command, config.Args, config.Snippet
	}
}

func (s *AppStore) setMCPStateLocked(client host.MCPClient, value MCPState) {
	next := maps.Clone(s.snap.MCP)
	if next == nil {
		next = make(map[host.MCPClient]MCPState)
	}
	next[client] = value
	s.snap.MCP = next
	s.changedLocked()
}
