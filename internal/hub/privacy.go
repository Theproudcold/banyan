package hub

import (
	"net/http"
	"reflect"
	"slices"

	"banyan/internal/logclean"
	"banyan/internal/protocol"
)

// Always copy reference fields. Dispatch, reconnect and retry need the original arguments.
func cleanJob(j protocol.JobRecord) protocol.JobRecord {
	r := &j.Request
	r.Stdin, r.Payload, r.Env = "", nil, nil
	r.Command = logclean.Redact(r.Command)
	r.Args = logclean.SafeArgs(r.Args)
	r.SessionTitle = logclean.Redact(r.SessionTitle)
	if j.Session != nil {
		s := *j.Session
		s.Title = logclean.Redact(s.Title)
		j.Session = &s
	}
	j.Summary = logclean.Redact(j.Summary)
	j.LiveTail = logclean.Redact(j.LiveTail)
	j.MatchedLine = logclean.Redact(j.MatchedLine)
	j.ErrorHighlights = slices.Clone(j.ErrorHighlights)
	for i, s := range j.ErrorHighlights {
		j.ErrorHighlights[i] = logclean.Redact(s)
	}
	j.Steps = slices.Clone(j.Steps)
	for i, s := range j.Steps {
		j.Steps[i].Name = logclean.Redact(s.Name)
	}
	j.NormalizeOutcome()
	return j
}

func diskJob(record storedJob) storedJob {
	safe := cleanJob(record.JobRecord)
	record.ProtectedRequest = nil
	record.JobRecord = safe
	record.SessionTitleHint = logclean.Redact(record.SessionTitleHint)
	return record
}

// Serialize with both pruning and per-job writes. Never rewrite a live request.
func (store *JobStore) redactHistory(apply bool) (int, error) {
	store.pruneMu.Lock()
	defer store.pruneMu.Unlock()
	count := 0
	for _, j := range store.List() {
		if !j.Terminal() {
			continue
		}
		err := func() error {
			lock := store.jobLock(j.JobID)
			lock.Lock()
			defer lock.Unlock()
			store.mu.RLock()
			old, ok := store.jobs[j.JobID]
			store.mu.RUnlock()
			if !ok || !old.Terminal() {
				return nil
			}
			updated := diskJob(old)
			if reflect.DeepEqual(updated, old) {
				return nil
			}
			count++
			if apply {
				return store.persist(updated, old, true)
			}
			return nil
		}()
		if err != nil {
			return count, err
		}
	}
	return count, nil
}

func (h *Hub) serveRedactHistory(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Apply bool `json:"apply"`
	}
	if err := readJSON(w, r, &input); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	n, err := h.store.redactHistory(input.Apply)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"apply": input.Apply, "affected": n})
}
