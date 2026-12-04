package hub

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"banyan/internal/protocol"
)

var errSessionNotFound = errors.New("session not found")

const (
	headerOrigin       = "X-Banyan-Origin"
	headerClient       = "X-Banyan-Client"
	headerConnectionID = "X-Banyan-Connection-Id"
	headerSessionID    = "X-Banyan-Session-Id"
	headerSessionTitle = "X-Banyan-Session-Title"

	sessionIdleWindow = 20 * time.Minute
)

// This metadata is stored alongside the job and is only used by the Hub.
type sessionMetadata struct {
	SessionOwner        string `json:"session_owner,omitempty"`
	SessionWorkspaceKey string `json:"session_workspace_key,omitempty"`
	SessionTitleHint    string `json:"session_title_hint,omitempty"`
	SessionOrder        uint64 `json:"session_order,omitempty"`
}

type sessionInput struct {
	protocol.JobSession
	sessionMetadata
}

func readJobSession(w http.ResponseWriter, r *http.Request, bodyID json.RawMessage, bodyTitle string) (sessionInput, bool) {
	var session sessionInput
	if bodyID != nil && (json.Unmarshal(bodyID, &session.ID) != nil || !protocol.ValidSessionID(session.ID)) {
		writeError(w, http.StatusBadRequest, "invalid session_id")
		return sessionInput{}, false
	}
	for _, id := range r.Header.Values(headerSessionID) {
		if !protocol.ValidSessionID(id) {
			writeError(w, http.StatusBadRequest, "invalid session_id")
			return sessionInput{}, false
		}
	}
	session.ID = cmp.Or(r.Header.Get(headerSessionID), session.ID)
	session.Explicit = session.ID != ""
	session.Title = protocol.CleanSessionText(cmp.Or(r.Header.Get(headerSessionTitle), bodyTitle), 120)
	session.Origin = strings.ToLower(strings.TrimSpace(r.Header.Get(headerOrigin)))
	switch session.Origin {
	case protocol.OriginMCP, protocol.OriginDesktop, protocol.OriginWeb, protocol.OriginCLI, protocol.OriginAPI:
	default:
		session.Origin = protocol.OriginAPI
	}
	session.ClientName = protocol.CleanSessionText(r.Header.Get(headerClient), 64)
	if connID := protocol.CleanSessionText(r.Header.Get(headerConnectionID), 128); connID != "" {
		session.SessionOwner = sessionFingerprint("connection:" + connID)
	} else {
		session.SessionOwner = sessionFingerprint("client:" + session.ClientName)
	}
	return session, true
}

func sessionFingerprint(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func (session *sessionInput) setHints(workspace, title string) {
	session.Workspace = protocol.CleanSessionText(workspace, 128)
	session.SessionTitleHint = protocol.CleanSessionText(title, 120)
	if session.Workspace != "" {
		session.SessionWorkspaceKey = sessionFingerprint(normalizeWorkspace(workspace))
	}
}

func normalizeWorkspace(workspace string) string {
	workspace = strings.ReplaceAll(strings.TrimSpace(workspace), "\\", "/")
	switch {
	case strings.HasPrefix(workspace, "//"):
		return "/" + strings.ToLower(path.Clean(workspace))
	case len(workspace) >= 2 && workspace[1] == ':':
		root, rest := workspace[:2], workspace[2:]
		if rest != "" {
			root += path.Clean(rest)
		}
		return strings.ToLower(root)
	default:
		return path.Clean(workspace)
	}
}

func workspaceName(workspace string) string {
	if strings.TrimSpace(workspace) == "" {
		return ""
	}
	return path.Base(strings.ReplaceAll(strings.TrimSpace(workspace), "\\", "/"))
}

func jobSessionID(job protocol.JobRecord) string {
	if job.Session != nil && job.Session.ID != "" {
		return job.Session.ID
	}
	return "legacy-" + job.JobID
}

// assignSessionLocked chooses the session while dispatch holds hub.mu, so
// concurrent submissions see the previously saved job before choosing a group.
func (hub *Hub) assignSessionLocked(jobID string, now time.Time, input sessionInput) sessionInput {
	switch {
	case input.Explicit:
		for _, job := range hub.jobsInSession(input.ID) {
			if job.Session != nil {
				input.Title = cmp.Or(input.Title, job.Session.Title)
				input.Workspace = cmp.Or(input.Workspace, job.Session.Workspace)
			}
			if input.Title != "" && input.Workspace != "" {
				break
			}
		}
		input.SessionOwner, input.SessionWorkspaceKey = "", ""
	case input.Origin == protocol.OriginDesktop || input.Origin == protocol.OriginWeb:
		input.ID = "task-" + jobID
		input.SessionOwner, input.SessionWorkspaceKey = "", ""
	default:
		if input.Origin == "" {
			input.Origin = protocol.OriginAPI
			input.SessionOwner = sessionFingerprint("client:")
		}
		hub.reuseAutomaticSessionLocked(now, &input)
		if input.ID == "" {
			input.ID = "auto-" + jobID[:16]
		}
	}
	return input
}

func (hub *Hub) reuseAutomaticSessionLocked(now time.Time, input *sessionInput) {
	jobs := hub.store.sessionJobs(func(job storedJob) bool {
		return job.Session != nil && job.Session.ID != "" && !job.Session.Explicit &&
			job.Session.Origin == input.Origin && job.SessionOwner == input.SessionOwner
	})
	if len(jobs) == 0 {
		return
	}
	last := jobs[0].Session.ID
	var active bool
	var updatedAt time.Time
	var workspace, workspaceKey, title string
	for _, job := range jobs {
		if job.Session.ID != last {
			continue
		}
		active = active || !job.Terminal()
		updatedAt = updatedAtFromJob(updatedAt, job.JobRecord)
		title = cmp.Or(title, job.Session.Title)
		if workspace == "" && job.Session.Workspace != "" {
			workspace, workspaceKey = job.Session.Workspace, job.SessionWorkspaceKey
		}
	}
	if !active && now.Sub(updatedAt) > sessionIdleWindow {
		return
	}
	if input.SessionWorkspaceKey != "" && workspaceKey != "" && input.SessionWorkspaceKey != workspaceKey {
		return
	}
	input.ID = last
	input.Workspace = cmp.Or(input.Workspace, workspace)
	input.SessionWorkspaceKey = cmp.Or(input.SessionWorkspaceKey, workspaceKey)
	input.Title = cmp.Or(input.Title, title)
}

func (hub *Hub) jobsInSession(id string) []storedJob {
	return hub.store.sessionJobs(func(job storedJob) bool { return jobSessionID(job.JobRecord) == id })
}

func updatedAtFromJob(updatedAt time.Time, job protocol.JobRecord) time.Time {
	if activity := cmp.Or(job.UpdatedAt, job.CreatedAt); activity.After(updatedAt) {
		return activity
	}
	return updatedAt
}

// Jobs arrive in descending creation order from the store.
func summarizeSession(id string, jobs []storedJob) protocol.SessionSummary {
	latest := jobs[0]
	summary := protocol.SessionSummary{
		SessionID: id, JobCount: len(jobs), LatestJobID: latest.JobID, LatestKind: latest.Request.Kind,
		LatestCommand: latest.Request.Command, LatestStatus: latest.Status, CreatedAt: jobs[len(jobs)-1].CreatedAt,
	}
	statuses := make(map[string]int)
	nodes := make(map[string]struct{})
	files := make(map[string]struct{})
	var codexTitle string
	for _, job := range jobs {
		if meta := job.Session; meta != nil {
			summary.Explicit = summary.Explicit || meta.Explicit
			summary.Origin = cmp.Or(summary.Origin, meta.Origin)
			summary.ClientName = cmp.Or(summary.ClientName, meta.ClientName)
			summary.Title = cmp.Or(summary.Title, meta.Title)
			summary.Workspace = cmp.Or(summary.Workspace, meta.Workspace)
		}
		if job.Request.Kind == protocol.RemoteCodex {
			codexTitle = cmp.Or(codexTitle, job.SessionTitleHint)
		}
		if job.NodeID != "" {
			nodes[job.NodeID] = struct{}{}
		}
		if !job.Terminal() {
			summary.ActiveCount++
		}
		if job.Status == protocol.Failed && statuses[protocol.Failed] == 0 {
			summary.ErrorSummary = job.Summary
			if len(job.ErrorHighlights) > 0 {
				summary.ErrorSummary = cmp.Or(job.ErrorHighlights[0], job.Summary)
			}
		}
		statuses[job.Status]++
		if job.DiffPatch != "" || job.DiffArtifactID != "" || len(job.ChangedFiles) > 0 {
			summary.DiffCount++
		}
		if job.Plugin != nil {
			summary.ImageCount += len(job.Plugin.Images) + len(job.Plugin.ImageArtifacts)
		}
		for _, file := range job.ChangedFiles {
			files[file] = struct{}{}
		}
		summary.TotalRawBytes += job.RawBytes
		summary.TotalSavedBytes += job.SavedBytes
		summary.UpdatedAt = updatedAtFromJob(summary.UpdatedAt, job.JobRecord)
	}
	for nodeID := range nodes {
		summary.NodeIDs = append(summary.NodeIDs, nodeID)
	}
	slices.Sort(summary.NodeIDs)
	summary.ChangedFileCount = len(files)
	summary.FailedCount = statuses[protocol.Failed]
	switch {
	case statuses[protocol.Dispatched]+statuses[protocol.Running] > 0:
		summary.Status = protocol.Running
	case statuses[protocol.Cancelling] > 0:
		summary.Status = protocol.Cancelling
	case summary.FailedCount > 0:
		summary.Status = protocol.Failed
	case statuses[protocol.Cancelled] > 0 && (latest.Status == protocol.Cancelled || statuses[protocol.Succeeded] == 0):
		summary.Status = protocol.Cancelled
	default:
		summary.Status = protocol.Succeeded
	}
	summary.Title = cmp.Or(summary.Title, codexTitle, fallbackSessionTitle(summary, latest.SessionTitleHint))
	return summary
}

func fallbackSessionTitle(summary protocol.SessionSummary, hint string) string {
	workspace := workspaceName(summary.Workspace)
	var parts []string
	switch {
	case summary.Origin == protocol.OriginDesktop || summary.Origin == protocol.OriginWeb:
		if hint != "" {
			return hint
		}
		parts = []string{summary.LatestKind, cmp.Or(summary.LatestCommand, workspace)}
	case summary.ClientName != "":
		parts = []string{summary.ClientName, cmp.Or(workspace, summary.LatestKind)}
	default:
		parts = []string{summary.LatestKind, cmp.Or(summary.LatestCommand, hint, workspace)}
	}
	parts = slices.DeleteFunc(parts, func(part string) bool { return part == "" })
	return protocol.CleanSessionText(strings.Join(parts, " · "), 120)
}

func readJobPage(w http.ResponseWriter, query url.Values) (offset, limit int, ok bool) {
	if query.Has("limit") {
		var err error
		limit, err = strconv.Atoi(query.Get("limit"))
		if err != nil || limit < 1 || limit > 500 {
			writeError(w, http.StatusBadRequest, "limit must be an integer between 1 and 500")
			return 0, 0, false
		}
	}
	if query.Has("offset") {
		var err error
		offset, err = strconv.Atoi(query.Get("offset"))
		if err != nil || offset < 0 {
			writeError(w, http.StatusBadRequest, "offset must be a non-negative integer")
			return 0, 0, false
		}
	}
	return offset, limit, true
}

func (hub *Hub) serveSessions(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid sessions query")
		return
	}
	offset, limit, ok := readJobPage(w, query)
	if !ok {
		return
	}
	groups := make(map[string][]storedJob)
	for _, job := range hub.store.sessionJobs(nil) {
		id := jobSessionID(job.JobRecord)
		groups[id] = append(groups[id], job)
	}
	sessions := make([]protocol.SessionSummary, 0, len(groups))
	for id, jobs := range groups {
		summary := summarizeSession(id, jobs)
		if (query.Has("node_id") && !slices.Contains(summary.NodeIDs, query.Get("node_id"))) ||
			(query.Has("status") && summary.Status != query.Get("status")) ||
			(query.Has("origin") && summary.Origin != query.Get("origin")) {
			continue
		}
		sessions = append(sessions, summary)
	}
	slices.SortFunc(sessions, func(a, b protocol.SessionSummary) int {
		if order := b.UpdatedAt.Compare(a.UpdatedAt); order != 0 {
			return order
		}
		return strings.Compare(a.SessionID, b.SessionID)
	})
	w.Header().Set("X-Total-Count", strconv.Itoa(len(sessions)))
	sessions = sessions[min(offset, len(sessions)):]
	if limit > 0 {
		sessions = sessions[:min(limit, len(sessions))]
	}
	writeJSON(w, http.StatusOK, sessions)
}

func (hub *Hub) serveSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !protocol.ValidSessionID(id) {
		writeError(w, http.StatusBadRequest, "invalid session_id")
		return
	}
	jobs := hub.jobsInSession(id)
	if len(jobs) == 0 {
		writeError(w, http.StatusNotFound, "session not found")
		return
	}
	detail := protocol.SessionDetail{SessionSummary: summarizeSession(id, jobs), Jobs: make([]protocol.JobRecord, 0, len(jobs))}
	for _, job := range jobs {
		detail.Jobs = append(detail.Jobs, publicJob(job.JobRecord))
	}
	writeJSON(w, http.StatusOK, detail)
}

func (hub *Hub) serveCancelSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !protocol.ValidSessionID(id) {
		writeError(w, http.StatusBadRequest, "invalid session_id")
		return
	}
	response, status, err := hub.cancelSession(id)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, status, response)
}

func (hub *Hub) cancelSession(id string) (protocol.CancelSessionResponse, int, error) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	jobs := hub.jobsInSession(id)
	if len(jobs) == 0 {
		return protocol.CancelSessionResponse{}, http.StatusNotFound, errSessionNotFound
	}
	result := protocol.CancelSessionResponse{SessionID: id}
	var saveErrors []error
	for _, job := range jobs {
		if job.Terminal() || job.Status == protocol.Cancelling {
			continue
		}
		cancelled, err := hub.cancelJobLocked(job.JobRecord)
		if err != nil {
			saveErrors = append(saveErrors, err)
			continue
		}
		result.Cancelled = append(result.Cancelled, publicJob(cancelled))
	}
	if err := errors.Join(saveErrors...); err != nil {
		return result, http.StatusInternalServerError, err
	}
	return result, http.StatusOK, nil
}
