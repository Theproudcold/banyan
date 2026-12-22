package hub

import (
	"cmp"
	"slices"
	"strings"

	"banyan/internal/logclean"
	"banyan/internal/protocol"
)

type healthBucket struct {
	protocol.HealthRow
	durations []int64
	failures  map[string]int
}

// Keep dashboard polling proportional to active work after the first aggregation.
// Compute outside the lock and discard a stale cache write if a job finished meanwhile.
func (s *JobStore) healthSnapshot() ([]protocol.JobRecord, []protocol.HealthRow) {
	s.mu.RLock()
	rev, rows := s.healthRevision, slices.Clone(s.healthCache)
	var active, terminal []protocol.JobRecord
	for _, j := range s.jobs {
		if !j.Terminal() {
			active = append(active, j.JobRecord)
		} else if rows == nil {
			terminal = append(terminal, j.JobRecord)
		}
	}
	s.mu.RUnlock()
	slices.SortFunc(active, compareJobs)
	if len(terminal) > 0 {
		rows = healthRows(terminal)
		s.mu.Lock()
		if rev == s.healthRevision {
			s.healthCache = slices.Clone(rows)
		}
		s.mu.Unlock()
	}
	return active, rows
}

func taskTool(j protocol.JobRecord) string {
	if j.Plugin != nil {
		return j.Plugin.Plugin + "/" + j.Plugin.Tool
	}
	if j.Agent != "" {
		return j.Agent
	}
	if j.Request.Shell != "" {
		return j.Request.Shell
	}
	if j.Request.Kind == protocol.Command && !strings.ContainsAny(j.Request.Command, " \n\r\t=@") {
		return workspaceName(j.Request.Command)
	}
	return j.Request.Kind
}

// Only report retained terminal tasks. Never group by command text, arguments or absolute paths.
func healthRows(jobs []protocol.JobRecord) []protocol.HealthRow {
	buckets := map[[2]string]*healthBucket{}
	for _, job := range jobs {
		if !job.Terminal() {
			continue
		}
		if job.Status == protocol.Failed && job.FailureReason == "" {
			job.Steps = slices.Clone(job.Steps)
			job.NormalizeOutcome()
		}
		project := workspaceName(job.Request.Dir)
		if job.Session != nil && job.Session.Workspace != "" {
			project = workspaceName(job.Session.Workspace)
		}
		for _, key := range [][2]string{{"all", "全部"}, {"node", job.NodeID}, {"tool", taskTool(job)}, {"project", project}} {
			key[1] = cmp.Or(protocol.CleanSessionText(logclean.Redact(key[1]), 80), "未标注")
			b := buckets[key]
			if b == nil {
				b = &healthBucket{HealthRow: protocol.HealthRow{Group: key[0], Name: key[1]}, failures: map[string]int{}}
				buckets[key] = b
			}
			b.Total++
			if job.Status == protocol.Cancelled {
				b.Cancelled++
				continue
			}
			b.durations = append(b.durations, job.DurationMS)
			if job.Status == protocol.Failed {
				b.Failed++
				r := job.FailureReason
				if r == "timeout" || r == "navigation_timeout" {
					b.Timeouts++
				}
				b.failures[r]++
				if b.failures[r] > b.failures[b.MainFailure] || b.failures[r] == b.failures[b.MainFailure] && r < b.MainFailure {
					b.MainFailure = r
				}
			}
		}
	}
	var rows []protocol.HealthRow
	for _, b := range buckets {
		if n := len(b.durations); n > 0 {
			slices.Sort(b.durations)
			b.P50MS = b.durations[(n-1)/2]
			b.P95MS = b.durations[(95*n-1)/100]
		}
		rows = append(rows, b.HealthRow)
	}
	slices.SortFunc(rows, func(a, b protocol.HealthRow) int {
		return cmp.Or(cmp.Compare(a.Group, b.Group), cmp.Compare(b.Total, a.Total), cmp.Compare(a.Name, b.Name))
	})
	return rows
}
