package hub

import (
	"cmp"
	"crypto/rand"
	"crypto/subtle"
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
)

var (
	errPairTTL     = errors.New("pair code TTL must be between 30 and 600 seconds")
	errInvalidPair = errors.New("invalid or expired pair code")
	errPairLocked  = errors.New("too many pair attempts, try again later")
)

type PairCode struct {
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expires_at"`
}

type ClaimResult struct {
	Token   string `json:"token"`
	HubName string `json:"hub_name"`
	Version string `json:"version"`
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
		active := PairCode{Code: code, ExpiresAt: now.Add(ttl)}
		hub.pairing.active = active
		return active, nil
	}
}

// ClaimPairCode consumes the active code and returns the HTTP status for the result.
func (hub *Hub) ClaimPairCode(remoteAddr, code string) (ClaimResult, int, error) {
	ip := pairClientIP(remoteAddr)
	hub.mu.Lock()
	defer hub.mu.Unlock()
	now := time.Now()
	pair := &hub.pairing
	attempt := pair.failures[ip]
	if now.Before(attempt.lockedUntil) {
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
		return ClaimResult{}, http.StatusUnauthorized, errInvalidPair
	}
	if subtle.ConstantTimeCompare([]byte(pair.active.Code), []byte(code)) == 1 {
		pair.clear(now)
		return ClaimResult{Token: hub.rawToken, HubName: hub.hubName, Version: version.Version}, http.StatusOK, nil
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
	if !attempt.lockedUntil.IsZero() {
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
		TTLSec int64 `json:"ttl_sec"`
	}
	if err := readPairJSON(w, r, &request); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid pair creation request")
		return
	}
	if request.TTLSec != 0 && (request.TTLSec < int64(minPairTTL/time.Second) || request.TTLSec > int64(maxPairTTL/time.Second)) {
		writeError(w, http.StatusBadRequest, errPairTTL.Error())
		return
	}
	pair, err := hub.CreatePairCode(time.Duration(request.TTLSec) * time.Second)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not create pair code")
		return
	}
	writeJSON(w, http.StatusOK, pair)
}

func (hub *Hub) servePairClaim(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var request struct {
		Code string `json:"code"`
	}
	if err := readPairJSON(w, r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid pair claim request")
		return
	}
	result, status, err := hub.ClaimPairCode(r.RemoteAddr, request.Code)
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
