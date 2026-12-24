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
func (s *JobStore) healthSnapshot(nodeAliases map[string]string) ([]protocol.JobRecord, []protocol.HealthRow) {
	aliasKey := formatAliasKey(nodeAliases)
	s.mu.RLock()
	rev, rows, cachedAlias := s.healthRevision, slices.Clone(s.healthCache), s.healthAliasKey
	stale := rows == nil || cachedAlias != aliasKey
	var active, terminal []protocol.JobRecord
	if stale {
		for _, j := range s.jobs {
			if !j.Terminal() {
				active = append(active, j.JobRecord)
			} else {
				terminal = append(terminal, j.JobRecord)
			}
		}
	} else {
		for id := range s.active {
			if j, ok := s.jobs[id]; ok && !j.Terminal() {
				active = append(active, j.JobRecord)
			}
		}
	}
	s.mu.RUnlock()
	slices.SortFunc(active, compareJobs)
	if stale {
		rows = healthRowsWithAliases(terminal, nodeAliases)
		s.mu.Lock()
		if rev == s.healthRevision {
			s.healthCache = slices.Clone(rows)
			s.healthAliasKey = aliasKey
		}
		s.mu.Unlock()
	}
	return active, rows
}

func formatAliasKey(aliases map[string]string) string {
	if len(aliases) == 0 {
		return ""
	}
	pairs := make([]string, 0, len(aliases))
	for k, v := range aliases {
		pairs = append(pairs, k+"="+v)
	}
	slices.Sort(pairs)
	return strings.Join(pairs, ";")
}

func nodeAliasesLocked(nodes map[string]protocol.NodeInfo) map[string]string {
	groups := map[physicalKey][]protocol.NodeInfo{}
	for _, n := range nodes {
		if key, ok := registrationKey(n); ok {
			groups[key] = append(groups[key], n)
		}
	}
	var aliases map[string]string
	for _, group := range groups {
		if len(group) < 2 {
			continue
		}
		slices.SortFunc(group, func(a, b protocol.NodeInfo) int {
			if a.Online != b.Online {
				if a.Online {
					return -1
				}
				return 1
			}
			return strings.Compare(a.NodeID, b.NodeID)
		})
		canonical := group[0].NodeID
		for _, n := range group[1:] {
			if aliases == nil {
				aliases = map[string]string{}
			}
			aliases[n.NodeID] = canonical
		}
	}
	return aliases
}

func projectName(job protocol.JobRecord) string {
	if name := workspaceName(job.Request.Dir); name != "" && name != "." && name != "/" && !strings.EqualFold(name, "workspace") {
		return name
	}
	if job.Session != nil && job.Session.Workspace != "" {
		if name := workspaceName(job.Session.Workspace); name != "" && name != "." && name != "/" {
			return name
		}
	}
	return ""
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

func healthRows(jobs []protocol.JobRecord) []protocol.HealthRow {
	return healthRowsWithAliases(jobs, nil)
}

// Only report retained terminal tasks. Never group by command text, arguments or absolute paths.
func healthRowsWithAliases(jobs []protocol.JobRecord, nodeAliases map[string]string) []protocol.HealthRow {
	buckets := map[[2]string]*healthBucket{}
	for _, job := range jobs {
		if !job.Terminal() {
			continue
		}
		if job.Status == protocol.Failed && job.FailureReason == "" {
			job.Steps = slices.Clone(job.Steps)
			job.NormalizeOutcome()
		}
		project := projectName(job)
		nodeID := job.NodeID
		if canonical, ok := nodeAliases[nodeID]; ok && canonical != "" {
			nodeID = canonical
		}
		for _, key := range [][2]string{{"all", "全部"}, {"node", nodeID}, {"tool", taskTool(job)}, {"project", project}} {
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
