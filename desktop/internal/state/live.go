package state

import (
	"context"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"banyan/desktop/internal/client"
	"banyan/desktop/internal/host"
	"banyan/internal/hub"
	"banyan/internal/protocol"
)

type refreshTopics uint8

const (
	topicNodes refreshTopics = 1 << iota
	topicJobs
	topicWatchdog
	topicWorkflows
	topicRouter
	topicTokens

	topicAdmin = topicWatchdog | topicWorkflows | topicRouter
	topicAll   = topicNodes | topicJobs | topicAdmin
)

type liveStreams struct {
	ctx       context.Context
	cancel    context.CancelFunc
	cancelJob context.CancelFunc
	jobID     string
	events    chan struct{}
	cadence   chan struct{}
	pending   refreshTopics
}

type LiveJobLog struct {
	Text      string
	Connected bool
	Clipped   bool
	Gap       bool
	sequence  uint64
}

const maxLiveLogBytes = 128 << 10

func (tail *LiveJobLog) append(log protocol.JobLogPayload) {
	if log.Seq != 0 {
		if log.Seq <= tail.sequence {
			return
		}
		tail.Gap = tail.Gap || log.Seq-tail.sequence > 1
		tail.sequence = log.Seq
	}
	if drop := len(tail.Text) + len(log.Chunk) - maxLiveLogBytes; drop > 0 {
		tail.Clipped = true
		if drop < len(tail.Text) {
			for drop < len(tail.Text) && !utf8.RuneStart(tail.Text[drop]) {
				drop++
			}
			tail.Text = tail.Text[drop:]
		} else {
			drop -= len(tail.Text)
			for drop < len(log.Chunk) && !utf8.RuneStart(log.Chunk[drop]) {
				drop++
			}
			tail.Text = ""
			log.Chunk = strings.Clone(log.Chunk[drop:])
		}
	}
	tail.Text += log.Chunk
}

func newerJob(current, incoming *protocol.JobRecord) bool {
	return current == nil || !(current.Terminal() && !incoming.Terminal()) && !incoming.UpdatedAt.Before(current.UpdatedAt)
}

func (s *AppStore) stopJobStreamLocked() {
	if s.streams.cancelJob != nil {
		s.streams.cancelJob()
		s.streams.cancelJob, s.streams.jobID = nil, ""
	}
	s.snap.LiveLog.Connected = false
}

func (s *AppStore) setSSEConnectedLocked(connected bool) {
	if s.snap.SSEConnected == connected {
		return
	}
	s.snap.SSEConnected = connected
	select {
	case s.streams.cadence <- struct{}{}:
	default:
	}
}

func (s *AppStore) stopStreamsLocked() {
	s.stopJobStreamLocked()
	if s.streams.cancel != nil {
		s.streams.cancel()
		s.streams.ctx, s.streams.cancel = nil, nil
	}
	s.streams.pending = 0
	s.snap.IssuedToken = nil
	s.snap.AdminBusy = ""
	s.setSSEConnectedLocked(false)
}

func (s *AppStore) reconcileStreamsLocked() {
	if s.closing || s.api == nil || s.snap.Connection != Connected || s.snap.WorkerOnly {
		s.stopStreamsLocked()
		return
	}
	if s.streams.events == nil || s.snap.Busy {
		return
	}
	if s.streams.ctx == nil {
		ctx, cancel := context.WithCancel(s.ctx)
		s.streams.ctx, s.streams.cancel = ctx, cancel
		api := s.api
		s.wg.Go(func() { s.runEvents(ctx, api) })
	}
	job := s.snap.SelectedJob
	if job == nil || job.Terminal() || s.snap.TaskViewMode == TaskViewWorkflows {
		s.stopJobStreamLocked()
		return
	}
	if s.streams.jobID != job.JobID {
		s.stopJobStreamLocked()
		ctx, cancel := context.WithCancel(s.streams.ctx)
		s.streams.cancelJob, s.streams.jobID = cancel, job.JobID
		api, id := s.api, job.JobID
		s.wg.Go(func() { s.runJobStream(ctx, api, id) })
	}
}

func retryStream(ctx context.Context, attempt func() bool) {
	delay := time.Second
	for ctx.Err() == nil {
		if attempt() {
			delay = time.Second
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(2*delay, 15*time.Second)
	}
}

func eventTopics(kind string) refreshTopics {
	switch family, _, _ := strings.Cut(kind, "."); family {
	case "ready":
		return topicAll
	case "node":
		return topicNodes
	case "job":
		return topicJobs | topicNodes | topicWatchdog
	case "workflow":
		return topicWorkflows | topicJobs
	case "watchdog":
		return topicWatchdog
	case "router", "thread", "trigger":
		return topicRouter
	}
	return 0
}

func (s *AppStore) requestTopicsLocked(topics refreshTopics) {
	if topics == 0 {
		return
	}
	s.streams.pending |= topics
	select {
	case s.streams.events <- struct{}{}:
	default:
	}
}

func (s *AppStore) runEvents(ctx context.Context, api *client.API) {
	retryStream(ctx, func() bool {
		var connectedAt time.Time
		_ = api.StreamEvents(ctx, func(event protocol.ClusterEvent) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if ctx.Err() != nil {
				return
			}
			topics := eventTopics(event.Type)
			if connectedAt.IsZero() {
				connectedAt = time.Now()
				topics |= topicAll
				s.setSSEConnectedLocked(true)
				s.changedLocked()
			}
			s.requestTopicsLocked(topics)
		})
		s.mu.Lock()
		defer s.mu.Unlock()
		if ctx.Err() == nil && !connectedAt.IsZero() {
			s.setSSEConnectedLocked(false)
			s.requestTopicsLocked(topicAll)
			s.changedLocked()
		}
		return !connectedAt.IsZero() && time.Since(connectedAt) >= 15*time.Second
	})
}

func (s *AppStore) runJobStream(ctx context.Context, api *client.API, id string) {
	retryStream(ctx, func() bool {
		var connectedAt time.Time
		_ = api.StreamJob(ctx, id, func(frame client.JobStreamFrame) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if ctx.Err() != nil || s.snap.SelectedJobID != id {
				return
			}
			switch frame.Type {
			case "status", "done":
				if frame.Job.JobID != id {
					return
				}
				// A terminal status can precede buffered logs. Drain through done.
				if frame.Type == "done" || !frame.Job.Terminal() {
					s.applyJobSelectionLocked(id, &frame.Job, nil)
				}
				if frame.Type == "done" {
					s.requestTopicsLocked(topicJobs | topicWatchdog)
				}
			case "log":
				if frame.Log.JobID != id {
					return
				}
				s.snap.LiveLog.append(frame.Log)
			}
			if connectedAt.IsZero() {
				connectedAt = time.Now()
			}
			s.snap.LiveLog.Connected = frame.Type != "done"
			s.changedLocked()
		})
		s.mu.Lock()
		defer s.mu.Unlock()
		if ctx.Err() == nil && s.snap.LiveLog.Connected {
			s.snap.LiveLog.Connected = false
			s.changedLocked()
		}
		return !connectedAt.IsZero() && time.Since(connectedAt) >= 15*time.Second
	})
}

func (s *AppStore) pollEvents() {
	s.mu.Lock()
	ctx, api, revision := s.streams.ctx, s.api, s.responseRevision
	topics := s.streams.pending
	if ctx == nil || topics == 0 || s.closing || s.snap.Busy {
		s.mu.Unlock()
		return
	}
	s.streams.pending = 0
	ctx, cancel := context.WithCancel(ctx)
	s.cancelPoll = cancel
	snap, runtime := s.snap, s.runtime
	s.mu.Unlock()
	defer cancel()

	var status hub.Status
	var health host.LocalRuntimeStatus
	var statusErr, listErr, sessionErr, jobErr error
	var jobs client.JobPage
	var sessions client.SessionPage
	var session *protocol.SessionDetail
	var job *protocol.JobRecord
	var wg sync.WaitGroup
	if topics&topicNodes != 0 {
		wg.Go(func() {
			status, statusErr = api.FetchStatus(ctx)
			if runtime != nil {
				health = runtime.LocalHealth()
			}
		})
	}
	if topics&topicJobs != 0 {
		switch snap.TaskViewMode {
		case TaskViewSessions:
			wg.Go(func() { sessions, listErr = api.FetchSessions(ctx, snap.SessionFilter) })
			if snap.SelectedSessionID != "" {
				wg.Go(func() {
					var result protocol.SessionDetail
					result, sessionErr = api.GetSession(ctx, snap.SelectedSessionID)
					if sessionErr == nil {
						session = &result
					}
				})
			}
		case TaskViewWorkflows:
		default:
			wg.Go(func() { jobs, listErr = api.FetchJobs(ctx, snap.JobFilter) })
		}
		if snap.SelectedJobID != "" && (snap.SelectedJob == nil || !snap.SelectedJob.Terminal()) {
			wg.Go(func() {
				var result protocol.JobRecord
				result, jobErr = api.GetJob(ctx, snap.SelectedJobID)
				if jobErr == nil {
					job = &result
				}
			})
		}
	}
	wg.Wait()
	s.mu.Lock()
	if ctx.Err() != nil || revision != s.responseRevision || s.closing {
		if s.streams.ctx != nil && api == s.api && !s.closing {
			s.requestTopicsLocked(topics)
		}
		s.mu.Unlock()
		return
	}
	if topics&topicNodes != 0 {
		s.applyStatusLocked(status, statusErr, health)
	}
	if topics&topicJobs != 0 && statusErr == nil {
		s.applyJobSelectionLocked(snap.SelectedJobID, job, jobErr)
		switch snap.TaskViewMode {
		case TaskViewSessions:
			s.applySessionPageLocked(sessions, listErr)
			s.applySessionSelectionLocked(snap.SelectedSessionID, session, sessionErr)
		case TaskViewWorkflows:
		default:
			s.applyJobPageLocked(jobs, listErr)
		}
	}
	if topics&(topicNodes|topicJobs) != 0 {
		s.changedLocked()
	}
	s.mu.Unlock()
	if statusErr == nil {
		s.pollAdmin(ctx, api, revision, topics)
	}
}
