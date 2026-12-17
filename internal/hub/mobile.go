package hub

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"banyan/internal/bridge"
	"banyan/internal/protocol"
	"banyan/internal/web"
)

const mobileCookie = "__Host-banyan-mobile"

func mobileOrigin(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery || u.Path != "" && u.Path != "/" {
		return "", errors.New("mobile_url must be an HTTPS origin without a path")
	}
	host := strings.ToLower(u.Host)
	if u.Port() == "443" {
		host = strings.TrimSuffix(host, ":443")
	}
	return "https://" + host, nil
}

func mobileSession(token string, age int) *http.Cookie {
	return &http.Cookie{Name: mobileCookie, Value: token, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: age}
}

// Never accept an ordinary admin bearer on the phone listener, nor a phone
// cookie on the normal API. Keep a separate positive list of control routes.
func (h *Hub) mobileHandler() http.Handler {
	api := http.NewServeMux()
	api.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		if region := bridge.Region(r.Context()); region != "" {
			w.Header().Set("X-Banyan-Region", region)
		}
		h.serveStatus(w, r)
	})
	api.HandleFunc("GET /api/jobs", h.serveJobs)
	api.HandleFunc("GET /api/jobs/{id}", h.serveJob)
	api.HandleFunc("GET /api/jobs/{id}/stream", h.serveJobStream)
	api.HandleFunc("GET /api/events", h.serveEvents)
	api.HandleFunc("GET /api/watchdog", h.serveWatchdog)
	api.HandleFunc("POST /api/watchdog/alerts/{id}/ack", h.serveWatchdogAck)
	api.HandleFunc("POST /api/jobs/run", h.serveRun)
	api.HandleFunc("POST /api/jobs/{id}/cancel", h.serveCancel)
	api.HandleFunc("POST /api/maintenance", h.serveMaintenance)
	api.HandleFunc("POST /api/kill-switch", h.serveKillSwitch)
	assets := web.Mobile()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		if r.TLS == nil || !strings.EqualFold("https://"+r.Host, h.mobileURL) || (bridge.Path(r) != "" && bridge.Path(r) != "mobile") {
			http.NotFound(w, r)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/mobile/api/") {
			assets.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodGet && (r.Method != http.MethodPost || r.Header.Get("Origin") != h.mobileURL || r.Header.Get("X-Banyan-Mobile") != "1") {
			writeError(w, 403, "same-origin mobile request required")
			return
		}
		if r.URL.RawPath != "" || r.Header.Get("Authorization") != "" {
			writeError(w, 403, "invalid mobile request")
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/mobile/api/claim" {
			h.claimMobile(w, r)
			return
		}
		cookie, err := r.Cookie(mobileCookie)
		if err != nil || len(cookie.Value) != 64 {
			writeError(w, 401, "mobile sign-in required")
			return
		}
		h.mu.Lock()
		c, ok := h.tokens.match(sha256.Sum256([]byte(cookie.Value)))
		h.mu.Unlock()
		if !ok || c.MobileUntil <= time.Now().Unix() {
			http.SetCookie(w, mobileSession("", -1))
			writeError(w, 401, "mobile session expired")
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/mobile/api/logout" {
			if err := h.RevokeWorkerToken(c.nodeID); err != nil {
				writeError(w, 500, "could not revoke session")
				return
			}
			http.SetCookie(w, mobileSession("", -1))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		ctx, cancel := context.WithDeadline(r.Context(), time.Unix(c.MobileUntil, 0))
		defer cancel()
		req := r.Clone(ctx)
		req.URL.Path = strings.TrimPrefix(r.URL.Path, "/mobile")
		h.authorizeDevice(w, req, c, api.ServeHTTP)
	})
}

func (h *Hub) claimMobile(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Invite string `json:"invite"`
	}
	if readJSONLimit(w, r, &input, 512) != nil || len(input.Invite) < 20 {
		writeError(w, 400, "invalid invitation")
		return
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(input.Invite)))
	h.mu.Lock()
	entry, ok := h.invites[key]
	if !ok || !entry.mobile || !time.Now().Before(entry.Expires) || h.closed {
		h.mu.Unlock()
		writeError(w, 401, "invalid or expired invitation")
		return
	}
	lifetime := 24 * time.Hour
	if entry.Scope == PairScopeAdmin {
		lifetime = 8 * time.Hour
	}
	access := Access{Scope: entry.Scope, Target: entry.Target, MobileUntil: time.Now().Add(lifetime).Unix()}
	issued, err := h.issueDeviceLocked("phone-"+requestID(), access)
	if err == nil {
		delete(h.invites, key)
	}
	h.mu.Unlock()
	if err != nil {
		writeError(w, 500, "could not register phone")
		return
	}
	http.SetCookie(w, mobileSession(issued.Token, int(lifetime/time.Second)))
	writeJSON(w, 200, access)
}

// Do not return command arguments, environment, patches, plugin payloads or
// repository metadata to mobile job lists and live status streams.
func jobView(r *http.Request, job protocol.JobRecord) protocol.JobRecord {
	job = publicJob(job)
	if access, _ := r.Context().Value(accessKey{}).(Access); access.MobileUntil != 0 {
		if job.Request.Shell != "" {
			job.Request.Command = job.Request.Shell
		}
		job.Request = protocol.JobRequest{Kind: job.Request.Kind, Command: job.Request.Command}
		job.Session = nil
		job.DiffPatch, job.Plugin, job.Sync, job.Transfer, job.Steps, job.ChangedFiles = "", nil, nil, nil, nil, nil
	}
	return job
}
