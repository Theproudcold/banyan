package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"

	"banyan/internal/config"
	"banyan/internal/version"
)

// Only these fields may cross the management boundary. Never marshal Config here.
type Settings struct {
	JobRetentionDays int                   `json:"job_retention_days"`
	MaxStoredJobs    int                   `json:"max_stored_jobs"`
	Watchdog         config.WatchdogConfig `json:"watchdog"`
	Offload          config.OffloadConfig  `json:"offload"`
}

func SettingsFrom(c config.Config) Settings {
	return Settings{c.JobRetentionDays, c.MaxStoredJobs, c.Watchdog, c.Offload}
}

func (s Settings) Apply(c *config.Config) {
	c.JobRetentionDays, c.MaxStoredJobs, c.Watchdog, c.Offload = s.JobRetentionDays, s.MaxStoredJobs, s.Watchdog, s.Offload
}

type SystemRequest struct {
	Action  string `json:"action"`
	Version string `json:"version,omitempty"`
	Role    string `json:"role,omitempty"`
}

// Configure runs a partial edit under the owner's configuration lock.
// A nil edit requests the current persisted settings.
type Management struct {
	Defaults  Settings
	Configure func(edit func(*Settings) error) (Settings, error)
	System    func(context.Context, SystemRequest) (any, error)
	mu        sync.Mutex
}

func WithManagement(configure func(func(*Settings) error) (Settings, error), system func(context.Context, SystemRequest) (any, error)) Option {
	return func(h *Hub) { h.management.Configure, h.management.System = configure, system }
}

func (h *Hub) manageConfig(w http.ResponseWriter, r *http.Request) {
	m := &h.management
	w.Header().Set("Cache-Control", "no-store")
	var edit func(*Settings) error
	if r.Method == http.MethodPatch {
		if m.Configure == nil {
			writeError(w, 501, "Hub settings are read-only")
			return
		}
		var patch map[string]json.RawMessage
		if readJSON(w, r, &patch) != nil || len(patch) == 0 {
			writeError(w, 400, "expected settings patch")
			return
		}
		raw, _ := json.Marshal(patch)
		edit = func(next *Settings) error {
			// Copy pointer fields before decoding so rejected edits cannot change live settings.
			if v := next.Offload.SyncClientRules; v != nil {
				b := *v
				next.Offload.SyncClientRules = &b
			}
			if v := next.Watchdog.Enabled; v != nil {
				b := *v
				next.Watchdog.Enabled = &b
			}
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(next); err != nil {
				return err
			}
			if next.JobRetentionDays < 0 || next.MaxStoredJobs < 0 {
				return errors.New("retention must be non-negative")
			}
			if err := next.Offload.Validate(); err != nil {
				return err
			}
			watchdog, err := newWatchdog(next.Watchdog)
			if err != nil {
				return err
			}
			watchdog.cancel()
			return nil
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	settings := m.Defaults
	if m.Configure != nil {
		var err error
		settings, err = m.Configure(edit)
		if err != nil {
			writeError(w, 400, err.Error())
			return
		}
	}
	pending := settings.JobRetentionDays != m.Defaults.JobRetentionDays || settings.MaxStoredJobs != m.Defaults.MaxStoredJobs || !sameWatchdog(settings.Watchdog, m.Defaults.Watchdog)
	settings.Offload = settings.Offload.Effective()
	writeJSON(w, 200, map[string]any{"settings": settings, "writable": m.Configure != nil, "restart_required": pending})
}

func sameWatchdog(a, b config.WatchdogConfig) bool {
	enabled := func(v *bool) bool { return v == nil || *v }
	if enabled(a.Enabled) != enabled(b.Enabled) {
		return false
	}
	a.Enabled, b.Enabled = nil, nil
	return a == b
}

func (h *Hub) manageSystem(w http.ResponseWriter, r *http.Request) {
	req := SystemRequest{Action: "status"}
	if r.Method == http.MethodPost {
		if readJSON(w, r, &req) != nil || req.Action == "" {
			writeError(w, 400, "invalid system request")
			return
		}
	}
	response := map[string]any{"hub": version.Current()}
	if h.management.System != nil {
		result, err := h.management.System(r.Context(), req)
		if err != nil {
			writeError(w, 409, err.Error())
			return
		}
		response["system"] = result
	} else if req.Action != "status" {
		writeError(w, 501, "system actions unavailable on this Hub")
		return
	}
	writeJSON(w, 200, response)
}
