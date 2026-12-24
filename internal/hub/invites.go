package hub

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"time"

	"banyan/internal/bridge"
	"banyan/internal/protocol"
)

type InviteResult struct {
	Scope   string    `json:"scope,omitempty"`
	Target  string    `json:"target,omitempty"`
	Link    string    `json:"link"`
	QR      string    `json:"qr_png"`
	Expires time.Time `json:"expires_at"`
}

func (h *Hub) createInvite(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var in struct {
		Scope  string
		Target string
		Hub    string
		TTL    int `json:"ttl_sec"`
	}
	if readJSON(w, r, &in) != nil {
		writeError(w, 400, "invalid invitation")
		return
	}
	access := Access{Scope: cmp.Or(in.Scope, PairScopeWorker), Target: in.Target}
	ttl := cmp.Or(in.TTL, 180)
	if !access.valid() || ttl < 30 || ttl > 600 {
		writeError(w, 400, "invalid role, operator target or TTL (30..600)")
		return
	}
	if in.Hub == "" {
		scheme := "http"
		if r.TLS != nil && bridge.Path(r) == "" {
			scheme = "https"
		}
		in.Hub = scheme + "://" + r.Host
	}
	i := bridge.Invite{Hub: strings.TrimRight(in.Hub, "/"), Pin: h.endpoint.Pin(), Bridge: h.bridgeAddr, Scope: access.Scope, Target: access.Target, Expires: time.Now().UTC().Add(time.Duration(ttl) * time.Second), Secret: rand.Text()}
	i.Regions = h.endpoint.Regions()
	if len(i.Regions) > 0 {
		i.Bridge = i.Regions[0].Addr
	}
	link := i.Link()
	if _, err := bridge.ParseInvite(link); err != nil {
		writeError(w, 400, "invalid direct Hub URL")
		return
	}
	png, err := bridge.QRPNG(link)
	if err != nil {
		writeError(w, 400, "invitation too long for QR code")
		return
	}
	h.mu.Lock()
	for key, inv := range h.invites {
		if time.Now().After(inv.Expires) {
			delete(h.invites, key)
		}
	}
	if len(h.invites) >= 64 {
		h.mu.Unlock()
		writeError(w, 429, "too many outstanding invitations")
		return
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(i.Secret)))
	i.Secret = ""
	h.invites[key] = i
	h.mu.Unlock()
	writeJSON(w, 201, InviteResult{Scope: i.Scope, Target: i.Target, Link: link, QR: base64.StdEncoding.EncodeToString(png), Expires: i.Expires})
}

func (h *Hub) claimInvite(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	pin := bridge.PeerPin(r.TLS)
	if bridge.Path(r) == "" || pin == "" {
		writeError(w, 403, "device TLS required")
		return
	}
	var i bridge.Invite
	if readJSONLimit(w, r, &i, 4096) != nil {
		writeError(w, 400, "invalid invitation")
		return
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(i.Secret)))
	i.Secret = ""
	h.tokensMu.Lock()
	defer h.tokensMu.Unlock()
	h.mu.Lock()
	entry, ok := h.invites[key]
	// Legacy clients only echo the first address and the immutable invitation.
	if len(i.Regions) == 0 {
		entry.Regions = nil
	}
	if !ok || !reflect.DeepEqual(entry, i) || !time.Now().Before(i.Expires) || h.closed {
		h.mu.Unlock()
		writeError(w, 401, "invalid or expired invitation")
		return
	}
	id := i.Scope + "-" + requestID()
	var issued IssuedToken
	var nextIssued map[string]storedToken
	var old storedToken
	var replaced bool
	var err error
	if i.Scope == PairScopeWorker {
		issued, nextIssued, old, replaced, err = h.preparePairDeviceLocked(pin, bridge.WorkerPairRequest{})
		id = issued.NodeID
	} else {
		issued, nextIssued, old, replaced, err = h.prepareIssueDeviceLocked(id, Access{Scope: i.Scope, Target: i.Target, DevicePin: pin})
	}
	h.mu.Unlock()
	if err != nil {
		writeError(w, 500, "could not save device")
		return
	}
	if err := h.tokens.writeFile(nextIssued); err != nil {
		writeError(w, 500, "could not save device")
		return
	}
	h.mu.Lock()
	h.tokens.issued = nextIssued
	if replaced {
		h.closeWorkerWithTokenLocked(id, old.digest)
	}
	delete(h.invites, key)
	h.mu.Unlock()
	writeJSON(w, 200, ClaimResult{Scope: i.Scope, Token: issued.Token, NodeID: id, HubName: h.hubName})
}

type accessKey struct{}

func (h *Hub) authorizeDevice(w http.ResponseWriter, r *http.Request, c workerCredential, next http.HandlerFunc) {
	if c.nodeID == "" {
		next(w, r)
		return
	}
	if c.Scope != PairScopeAdmin && !h.permitted(r, c.Access) {
		writeError(w, http.StatusForbidden, "device role does not permit this operation")
		return
	}
	ctx, cancel := context.WithCancel(context.WithValue(r.Context(), accessKey{}, c.Access))
	defer cancel()
	h.mu.Lock()
	if !h.tokens.accepts(c) {
		h.mu.Unlock()
		writeError(w, 401, "device revoked")
		return
	}
	if h.sessionsByDevice[c.nodeID] == nil {
		h.sessionsByDevice[c.nodeID] = make(map[*http.Request]context.CancelFunc)
	}
	h.sessionsByDevice[c.nodeID][r] = cancel
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.sessionsByDevice[c.nodeID], r)
		if len(h.sessionsByDevice[c.nodeID]) == 0 {
			delete(h.sessionsByDevice, c.nodeID)
		}
		h.mu.Unlock()
	}()
	next(w, r.WithContext(ctx))
}

// Evaluate restricted roles against an explicit list. Administrative and
// file APIs stay unavailable even when new routes are added to the mux.
func (h *Hub) permitted(r *http.Request, a Access) bool {
	path := r.URL.EscapedPath()
	if r.Method == http.MethodGet {
		switch path {
		case "/api/status", "/api/events", "/api/jobs", "/api/workflows", "/api/sessions", "/api/watchdog":
			return true
		}
		if id, ok := strings.CutPrefix(path, "/api/jobs/"); ok {
			id = strings.TrimSuffix(strings.TrimSuffix(id, "/wait"), "/stream")
			return protocol.ValidJobID(id)
		}
		if id, ok := strings.CutPrefix(path, "/api/sessions/"); ok {
			return protocol.ValidSessionID(id)
		}
		if id, ok := strings.CutPrefix(path, "/api/workflows/"); ok {
			id = strings.TrimSuffix(id, "/wait")
			return protocol.ValidJobID(id)
		}
		return false
	}
	if a.Scope != "operator" || r.Method != http.MethodPost {
		return false
	}
	if path == "/api/jobs/run" {
		return true
	}
	if tail, ok := strings.CutPrefix(path, "/api/jobs/"); ok {
		if id, ok := strings.CutSuffix(tail, "/cancel"); ok && protocol.ValidJobID(id) {
			job, found := h.store.Get(id)
			return found && (a.Target == "*" || a.Target == job.NodeID)
		}
	}
	return false
}
