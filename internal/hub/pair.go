package hub

import (
	"cmp"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"

	"banyan/internal/bridge"
	"banyan/internal/config"
	"banyan/internal/version"
)

const (
	defaultPairTTL   = 180 * time.Second
	minPairTTL       = 30 * time.Second
	maxPairTTL       = 600 * time.Second
	pairIPLimit      = 5
	pairGlobalLimit  = 10
	pairIPLockout    = 60 * time.Second
	maxPairBodyBytes = 1024
	PairScopeAdmin   = "admin"
	PairScopeWorker  = "worker"
)

var (
	errPairTTL     = errors.New("pair code TTL must be between 30 and 600 seconds")
	errInvalidPair = errors.New("invalid or expired pair code")
	errPairLocked  = errors.New("too many pair attempts, try again later")
	errPairScope   = errors.New("pair scope must be admin or worker")
)

type PairCode struct {
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expires_at"`
	Scope     string    `json:"scope,omitempty"`
}

type ClaimResult struct {
	Token   string `json:"token"`
	HubName string `json:"hub_name"`
	Version string `json:"version"`
	Scope   string `json:"scope,omitempty"`
	NodeID  string `json:"node_id,omitempty"`
}

// pairState is protected by Hub.mu.
type pairState struct {
	active        PairCode
	failures      map[string]pairAttempt
	totalFailures int
}

type pairAttempt struct {
	failures    int
	lockedUntil time.Time
}

func (pair *pairState) clear(now time.Time) {
	pair.active = PairCode{}
	pair.totalFailures = 0
	for ip, attempt := range pair.failures {
		if !now.Before(attempt.lockedUntil) {
			delete(pair.failures, ip)
		}
	}
}

func pairHubName(cfg config.Config) string {
	if name := cmp.Or(strings.TrimSpace(cfg.NodeName), strings.TrimSpace(cfg.NodeID)); name != "" {
		return name
	}
	hostname, _ := os.Hostname()
	return cmp.Or(strings.TrimSpace(hostname), "Banyan Hub")
}

// HubName returns the display name shared by pairing and discovery.
func (hub *Hub) HubName() string {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	return hub.hubName
}

// SetHubName updates the display name reported when a device pairs.
func (hub *Hub) SetHubName(name string) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	hub.hubName = name
}

// CreatePairCode replaces the active code. A zero TTL uses the default.
func (hub *Hub) CreatePairCode(ttl time.Duration) (PairCode, error) {
	return hub.createPairCode(ttl, PairScopeAdmin)
}

func (hub *Hub) createPairCode(ttl time.Duration, scope string) (PairCode, error) {
	if ttl == 0 {
		ttl = defaultPairTTL
	}
	if ttl < minPairTTL || ttl > maxPairTTL {
		return PairCode{}, errPairTTL
	}

	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.closed {
		return PairCode{}, errors.New("hub is closed")
	}
	for {
		number, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
		if err != nil {
			return PairCode{}, fmt.Errorf("generate pair code: %w", err)
		}
		code := fmt.Sprintf("%06d", number.Int64())
		if code == hub.pairing.active.Code {
			continue
		}
		now := time.Now().UTC()
		hub.pairing.clear(now)
		active := PairCode{Code: code, ExpiresAt: now.Add(ttl), Scope: scope}
		hub.pairing.active = active
		return active, nil
	}
}

// ClaimPairCode consumes the active code and returns the HTTP status for the result.
func (hub *Hub) ClaimPairCode(remoteAddr, code string) (ClaimResult, int, error) {
	return hub.claimPairCode(remoteAddr, "", pairRequest{WorkerPairRequest: bridge.WorkerPairRequest{Code: code}})
}

type pairRequest struct {
	bridge.WorkerPairRequest
	NodeID string `json:"node_id"`
}

func (hub *Hub) claimPairCode(remoteAddr, pin string, request pairRequest) (ClaimResult, int, error) {
	code, scope, nodeID := request.Code, request.Scope, request.NodeID
	if scope != "" && scope != PairScopeAdmin && scope != PairScopeWorker {
		return ClaimResult{}, http.StatusBadRequest, errPairScope
	}
	ip := pairClientIP(remoteAddr)
	hub.tokensMu.Lock()
	defer hub.tokensMu.Unlock()
	hub.mu.Lock()
	now := time.Now()
	pair := &hub.pairing
	attempt := pair.failures[ip]
	if now.Before(attempt.lockedUntil) {
		hub.mu.Unlock()
		return ClaimResult{}, http.StatusTooManyRequests, errPairLocked
	}
	if !attempt.lockedUntil.IsZero() {
		delete(pair.failures, ip)
		attempt = pairAttempt{}
	}
	if hub.closed || pair.active.Code == "" || !now.Before(pair.active.ExpiresAt) {
		if pair.active.Code != "" {
			pair.clear(now)
		}
		hub.mu.Unlock()
		return ClaimResult{}, http.StatusUnauthorized, errInvalidPair
	}
	if subtle.ConstantTimeCompare([]byte(pair.active.Code), []byte(code)) == 1 {
		if pair.active.Scope == PairScopeWorker && scope == PairScopeAdmin {
			hub.mu.Unlock()
			return ClaimResult{}, http.StatusForbidden, errors.New("this pairing code only permits worker access")
		}
		result := ClaimResult{HubName: hub.hubName, Version: version.Version}
		var issued IssuedToken
		var nextIssued map[string]storedToken
		var old storedToken
		var replaced bool
		var err error
		if pin != "" {
			issued, nextIssued, old, replaced, err = hub.preparePairDeviceLocked(pin, request.WorkerPairRequest)
			if errors.Is(err, errDeviceConflict) {
				hub.mu.Unlock()
				return ClaimResult{}, http.StatusConflict, err
			}
			if err != nil {
				hub.mu.Unlock()
				return ClaimResult{}, http.StatusInternalServerError, errors.New("could not save paired device")
			}
			result.Token, result.Scope, result.NodeID = issued.Token, PairScopeWorker, issued.NodeID
		} else if pair.active.Scope == PairScopeWorker || scope == PairScopeWorker {
			if nodeID != "" && !validTokenNodeID(nodeID) {
				hub.mu.Unlock()
				return ClaimResult{}, http.StatusBadRequest, errors.New("invalid worker node ID")
			}
			nodeID = strings.TrimSpace(nodeID)
			if _, exists := hub.tokens.issued[nodeID]; exists {
				hub.mu.Unlock()
				return ClaimResult{}, http.StatusConflict, errDeviceConflict
			}
			if _, exists := hub.nodes[nodeID]; exists {
				hub.mu.Unlock()
				return ClaimResult{}, http.StatusConflict, errDeviceConflict
			}
			if nodeID == "" {
				for {
					var random [4]byte
					if _, err := rand.Read(random[:]); err != nil {
						hub.mu.Unlock()
						return ClaimResult{}, http.StatusInternalServerError, errors.New("could not generate worker node ID")
					}
					nodeID = "node-" + hex.EncodeToString(random[:])
					_, configured := hub.tokens.configured[nodeID]
					_, issuedExists := hub.tokens.issued[nodeID]
					_, known := hub.nodes[nodeID]
					if !configured && !issuedExists && !known {
						break
					}
				}
			}
			if previous, ok := hub.tokens.issued[nodeID]; ok && previous.Access != (Access{}) {
				hub.mu.Unlock()
				return ClaimResult{}, http.StatusConflict, errConfiguredWorkerToken
			}
			issued, nextIssued, old, replaced, err = hub.prepareIssueDeviceLocked(nodeID, Access{})
			if errors.Is(err, errConfiguredWorkerToken) {
				hub.mu.Unlock()
				return ClaimResult{}, http.StatusConflict, err
			}
			if err != nil {
				hub.mu.Unlock()
				hub.logger.Printf("could not save paired worker token: %v", err)
				return ClaimResult{}, http.StatusInternalServerError, errors.New("could not save worker token")
			}
			result.Token, result.Scope, result.NodeID = issued.Token, PairScopeWorker, issued.NodeID
		} else {
			issued, nextIssued, old, replaced, err = hub.prepareIssueDeviceLocked("admin-"+requestID(), Access{Scope: PairScopeAdmin})
			if err != nil {
				hub.mu.Unlock()
				return ClaimResult{}, http.StatusInternalServerError, err
			}
			result.Token, result.Scope = issued.Token, PairScopeAdmin
		}
		hub.mu.Unlock()
		if err := hub.tokens.writeFile(nextIssued); err != nil {
			if pin != "" {
				return ClaimResult{}, http.StatusInternalServerError, errors.New("could not save paired device")
			}
			hub.logger.Printf("could not save paired worker token: %v", err)
			return ClaimResult{}, http.StatusInternalServerError, errors.New("could not save worker token")
		}
		hub.mu.Lock()
		hub.tokens.issued = nextIssued
		if replaced {
			hub.closeWorkerWithTokenLocked(issued.NodeID, old.digest)
		}
		hub.pairing.clear(now)
		hub.mu.Unlock()
		return result, http.StatusOK, nil
	}

	attempt.failures++
	if attempt.failures == pairIPLimit {
		attempt = pairAttempt{lockedUntil: now.Add(pairIPLockout)}
	}
	if pair.failures == nil {
		pair.failures = make(map[string]pairAttempt)
	}
	pair.failures[ip] = attempt
	pair.totalFailures++
	if pair.totalFailures == pairGlobalLimit {
		pair.clear(now)
	}
	locked := !attempt.lockedUntil.IsZero()
	hub.mu.Unlock()
	if locked {
		return ClaimResult{}, http.StatusTooManyRequests, errPairLocked
	}
	return ClaimResult{}, http.StatusUnauthorized, errInvalidPair
}

func pairClientIP(remoteAddr string) string {
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		remoteAddr = host
	}
	if ip, err := netip.ParseAddr(remoteAddr); err == nil {
		return ip.WithZone("").Unmap().String()
	}
	return remoteAddr
}

func (hub *Hub) servePairCreate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var request struct {
		TTLSec int64  `json:"ttl_sec"`
		Scope  string `json:"scope"`
	}
	if err := readPairJSON(w, r, &request); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid pair creation request")
		return
	}
	if request.TTLSec != 0 && (request.TTLSec < int64(minPairTTL/time.Second) || request.TTLSec > int64(maxPairTTL/time.Second)) {
		writeError(w, http.StatusBadRequest, errPairTTL.Error())
		return
	}
	scope := cmp.Or(request.Scope, PairScopeAdmin)
	if scope != PairScopeAdmin && scope != PairScopeWorker {
		writeError(w, http.StatusBadRequest, errPairScope.Error())
		return
	}
	pair, err := hub.createPairCode(time.Duration(request.TTLSec)*time.Second, scope)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not create pair code")
		return
	}
	writeJSON(w, http.StatusOK, pair)
}

func (hub *Hub) servePairClaim(w http.ResponseWriter, r *http.Request) {
	path := bridge.Path(r)
	if path != "" && path != "direct" {
		writeError(w, 403, "use a secure invitation")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	var request pairRequest
	if err := readPairJSON(w, r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid pair claim request")
		return
	}
	pin := ""
	if path == "direct" {
		pin = bridge.PeerPin(r.TLS)
		if pin == "" || request.Scope != PairScopeWorker || request.NodeID != "" {
			writeError(w, http.StatusForbidden, "device pairing requires a worker and an assigned ID")
			return
		}
	} else if request.PreviousID != "" || request.Proof != "" {
		writeError(w, http.StatusForbidden, "device TLS required")
		return
	}
	result, status, err := hub.claimPairCode(r.RemoteAddr, pin, request)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, status, result)
}

func readPairJSON(w http.ResponseWriter, r *http.Request, destination any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPairBodyBytes))
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	if decoder.Decode(new(json.RawMessage)) != io.EOF {
		return errors.New("expected one JSON value")
	}
	return nil
}
