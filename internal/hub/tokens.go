package hub

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"banyan/internal/atomicfile"
	"banyan/internal/bridge"
	"banyan/internal/config"
	"banyan/internal/protocol"
	"banyan/internal/ws"
)

// TokenStore holds configured and dynamically issued worker credentials.
// Lock hierarchy: Hub.tokensMu -> Hub.mu. Hub.mu guards reads and pointer swaps;
// Hub.tokensMu serializes atomic token store writes outside Hub.mu.
type TokenStore struct {
	path       string
	configured map[string][sha256.Size]byte
	issued     map[string]storedToken
}

type TokenInfo struct {
	Access
	NodeID    string    `json:"node_id"`
	Source    string    `json:"source"`
	CreatedAt time.Time `json:"created_at,omitempty,omitzero"`
}

type IssuedToken struct {
	NodeID    string    `json:"node_id"`
	Token     string    `json:"token"`
	CreatedAt time.Time `json:"created_at"`
}

type storedToken struct {
	Access
	hardware  string
	group     string
	digest    [sha256.Size]byte
	createdAt time.Time
}

type tokenRecord struct {
	Access
	MobileUntil int64     `json:"mobile_until,omitempty"` // Legacy phone sessions are ignored on load.
	Hardware    string    `json:"hardware_fingerprint,omitempty"`
	Group       string    `json:"device_group,omitempty"`
	NodeID      string    `json:"node_id"`
	Hash        string    `json:"hash"`
	CreatedAt   time.Time `json:"created_at"`
}

type workerCredential struct {
	Access
	nodeID  string
	digest  [sha256.Size]byte
	trusted bool
}

func openTokenStore(dataDir string, configured map[string]string, adminDigest [sha256.Size]byte) (*TokenStore, error) {
	store := &TokenStore{
		path:       filepath.Join(dataDir, "tokens.json"),
		configured: make(map[string][sha256.Size]byte, len(configured)),
		issued:     make(map[string]storedToken),
	}
	digests := map[[sha256.Size]byte]struct{}{adminDigest: {}}
	for nodeID, token := range configured {
		if strings.TrimSpace(nodeID) == "" || strings.TrimSpace(token) == "" {
			return nil, errors.New("worker_tokens requires non-blank node IDs and tokens")
		}
		digest := sha256.Sum256([]byte(token))
		if _, exists := digests[digest]; exists {
			return nil, fmt.Errorf("worker token for node %q is already assigned", nodeID)
		}
		digests[digest] = struct{}{}
		store.configured[nodeID] = digest
	}
	data, err := os.ReadFile(store.path)
	if errors.Is(err, os.ErrNotExist) {
		return store, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read worker token store: %w", err)
	}
	var records []tokenRecord
	if err := json.Unmarshal(data, &records); err != nil {
		return nil, fmt.Errorf("decode worker token store: %w", err)
	}
	// Serialize with store.issued checks and reject overlap with static worker_tokens.
	for _, record := range records {
		if record.MobileUntil != 0 {
			continue
		}
		_, duplicate := store.issued[record.NodeID]
		_, staticConflict := store.configured[record.NodeID]
		if duplicate || staticConflict || !validTokenNodeID(record.NodeID) || record.NodeID != strings.TrimSpace(record.NodeID) || record.CreatedAt.IsZero() {
			return nil, fmt.Errorf("invalid worker token record for node %q", record.NodeID)
		}
		var digest [sha256.Size]byte
		if len(record.Hash) != hex.EncodedLen(len(digest)) {
			return nil, fmt.Errorf("invalid worker token hash for node %q", record.NodeID)
		}
		if _, err := hex.Decode(digest[:], []byte(record.Hash)); err != nil {
			return nil, fmt.Errorf("invalid worker token hash for node %q", record.NodeID)
		}
		if _, exists := digests[digest]; exists {
			return nil, fmt.Errorf("worker token for node %q is already assigned", record.NodeID)
		}
		digests[digest] = struct{}{}
		if !record.Access.valid() {
			return nil, errors.New("invalid device permissions")
		}
		store.issued[record.NodeID] = storedToken{Access: record.Access, digest: digest, createdAt: record.CreatedAt, hardware: record.Hardware, group: record.Group}
	}
	return store, nil
}

// writeFile atomically writes issued records without mutating store.issued.
func (store *TokenStore) writeFile(issued map[string]storedToken) error {
	records := make([]tokenRecord, 0, len(issued))
	for _, nodeID := range slices.Sorted(maps.Keys(issued)) {
		token := issued[nodeID]
		records = append(records, tokenRecord{Access: token.Access, NodeID: nodeID, Hash: hex.EncodeToString(token.digest[:]), CreatedAt: token.createdAt, Hardware: token.hardware, Group: token.group})
	}
	data, err := json.Marshal(records)
	if err != nil {
		return err
	}
	return atomicfile.WritePrivate(store.path, append(data, '\n'))
}

// save replaces the in-memory records only after the new file is installed.
func (store *TokenStore) save(issued map[string]storedToken) error {
	if err := store.writeFile(issued); err != nil {
		return err
	}
	store.issued = issued
	return nil
}

func (store *TokenStore) match(digest [sha256.Size]byte) (workerCredential, bool) {
	var nodeID string
	var access Access
	for id, hash := range store.configured {
		if subtle.ConstantTimeCompare(digest[:], hash[:]) == 1 {
			nodeID = id
			access = Access{}
		}
	}
	for id, token := range store.issued {
		if subtle.ConstantTimeCompare(digest[:], token.digest[:]) == 1 {
			nodeID = id
			access = token.Access
		}
	}
	return workerCredential{Access: access, nodeID: nodeID, digest: digest}, nodeID != ""
}

func (store *TokenStore) accepts(credential workerCredential) bool {
	if credential.trusted {
		return credential.nodeID != ""
	}
	if credential.nodeID == "" {
		return true // Admin authentication is unbound.
	}
	configured, hasConfigured := store.configured[credential.nodeID]
	issued, hasIssued := store.issued[credential.nodeID]
	return (hasConfigured && subtle.ConstantTimeCompare(configured[:], credential.digest[:]) == 1) ||
		(hasIssued && subtle.ConstantTimeCompare(issued.digest[:], credential.digest[:]) == 1)
}

func validTokenNodeID(nodeID string) bool {
	trimmed := strings.TrimSpace(nodeID)
	return trimmed != "" && utf8.RuneCountInString(trimmed) <= 128 &&
		!strings.ContainsFunc(nodeID, func(r rune) bool { return r == '/' || unicode.IsControl(r) })
}

func (hub *Hub) listTokens(w http.ResponseWriter, _ *http.Request) {
	hub.mu.Lock()
	infos := make([]TokenInfo, 0, len(hub.tokens.configured)+len(hub.tokens.issued))
	for nodeID := range hub.tokens.configured {
		infos = append(infos, TokenInfo{NodeID: nodeID, Source: "config"})
	}
	for nodeID, token := range hub.tokens.issued {
		infos = append(infos, TokenInfo{Access: token.Access, NodeID: nodeID, Source: "store", CreatedAt: token.createdAt})
	}
	hub.mu.Unlock()
	slices.SortFunc(infos, func(a, b TokenInfo) int {
		if order := strings.Compare(a.NodeID, b.NodeID); order != 0 {
			return order
		}
		return strings.Compare(a.Source, b.Source)
	})
	writeJSON(w, http.StatusOK, infos)
}

func (hub *Hub) issueToken(w http.ResponseWriter, r *http.Request) {
	var request struct {
		NodeID string `json:"node_id"`
	}
	if err := readJSON(w, r, &request); err != nil || !validTokenNodeID(request.NodeID) {
		writeError(w, http.StatusBadRequest, "node_id must contain 1 to 128 characters and contain no slash or control characters")
		return
	}
	token, err := hub.issueWorkerToken(strings.TrimSpace(request.NodeID))
	if err != nil {
		if errors.Is(err, errConfiguredWorkerToken) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		hub.logger.Printf("could not save worker tokens: %v", err)
		writeError(w, http.StatusInternalServerError, "could not save worker token")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, token)
}

var (
	errConfiguredWorkerToken = errors.New("worker token is defined in config")
	errWorkerTokenNotFound   = errors.New("worker token not found")
)

func (hub *Hub) IssueWorkerToken(nodeID string) (string, error) {
	token, err := hub.issueWorkerToken(nodeID)
	return token.Token, err
}

func (hub *Hub) issueWorkerToken(nodeID string) (IssuedToken, error) {
	if !validTokenNodeID(nodeID) || strings.TrimSpace(nodeID) != nodeID {
		return IssuedToken{}, errors.New("invalid worker node ID")
	}
	hub.tokensMu.Lock()
	defer hub.tokensMu.Unlock()
	hub.mu.Lock()
	if previous, ok := hub.tokens.issued[nodeID]; ok && previous.Access != (Access{}) {
		hub.mu.Unlock()
		return IssuedToken{}, errConfiguredWorkerToken
	}
	token, nextIssued, old, replaced, err := hub.prepareIssueDeviceLocked(nodeID, Access{})
	hub.mu.Unlock()
	if err != nil {
		return IssuedToken{}, err
	}
	if err := hub.tokens.writeFile(nextIssued); err != nil {
		return IssuedToken{}, err
	}
	hub.mu.Lock()
	hub.tokens.issued = nextIssued
	if replaced {
		hub.closeWorkerWithTokenLocked(nodeID, old.digest)
	}
	hub.mu.Unlock()
	return token, nil
}

func (hub *Hub) prepareIssueDeviceLocked(nodeID string, access Access) (IssuedToken, map[string]storedToken, storedToken, bool, error) {
	if !validTokenNodeID(nodeID) || !access.valid() {
		return IssuedToken{}, nil, storedToken{}, false, errors.New("invalid device identity")
	}
	if _, exists := hub.tokens.configured[nodeID]; exists {
		return IssuedToken{}, nil, storedToken{}, false, errConfiguredWorkerToken
	}
	token := IssuedToken{NodeID: nodeID, Token: config.GenerateToken(), CreatedAt: time.Now().UTC()}
	digest := sha256.Sum256([]byte(token.Token))
	old, replaced := hub.tokens.issued[nodeID]
	issued := maps.Clone(hub.tokens.issued)
	issued[nodeID] = storedToken{Access: access, digest: digest, createdAt: token.CreatedAt, hardware: old.hardware, group: old.group}
	return token, issued, old, replaced, nil
}

type Access struct {
	Scope     string `json:"scope,omitempty"`
	DevicePin string `json:"device_pin,omitempty"`
	Target    string `json:"target,omitempty"`
}

func (a Access) valid() bool {
	if a.DevicePin != "" && !bridge.ValidPin(a.DevicePin) {
		return false
	}
	switch a.Scope {
	case "":
		return a == (Access{})
	case "operator":
		return validTokenNodeID(a.Target)
	case "viewer", PairScopeWorker, PairScopeAdmin:
		return a.Target == ""
	}
	return false
}
func (hub *Hub) issueDeviceLocked(nodeID string, access Access) (IssuedToken, error) {
	token, issued, old, replaced, err := hub.prepareIssueDeviceLocked(nodeID, access)
	if err != nil {
		return IssuedToken{}, err
	}
	err = hub.tokens.save(issued)
	if err == nil && replaced {
		hub.closeWorkerWithTokenLocked(nodeID, old.digest)
	}
	if err != nil {
		return IssuedToken{}, err
	}
	return token, nil
}

func (hub *Hub) revokeToken(w http.ResponseWriter, r *http.Request) {
	err := hub.revokeWorkerToken(r.PathValue("nodeID"))
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, errConfiguredWorkerToken):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, errWorkerTokenNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	default:
		hub.logger.Printf("could not save worker tokens: %v", err)
		writeError(w, http.StatusInternalServerError, "could not revoke worker token")
	}
}

func (hub *Hub) RevokeWorkerToken(nodeID string) error {
	err := hub.revokeWorkerToken(nodeID)
	if errors.Is(err, errWorkerTokenNotFound) || errors.Is(err, errConfiguredWorkerToken) {
		return nil
	}
	return err
}

func (hub *Hub) revokeWorkerToken(nodeID string) error {
	hub.tokensMu.Lock()
	defer hub.tokensMu.Unlock()
	hub.mu.Lock()
	token, exists := hub.tokens.issued[nodeID]
	if !exists {
		_, configured := hub.tokens.configured[nodeID]
		hub.mu.Unlock()
		if configured {
			return errConfiguredWorkerToken
		}
		return errWorkerTokenNotFound
	}
	issued := maps.Clone(hub.tokens.issued)
	delete(issued, nodeID)
	hub.mu.Unlock()
	if err := hub.tokens.writeFile(issued); err != nil {
		return err
	}
	hub.mu.Lock()
	hub.tokens.issued = issued
	hub.closeWorkerWithTokenLocked(nodeID, token.digest)
	hub.mu.Unlock()
	return nil
}

// Removing a paired node also retires its registration. Shared credentials,
// SSH supervisors and static grants must be managed at their source.
func (hub *Hub) removeNode(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := hub.sshHosts.Get(id); ok {
		writeError(w, 409, "use host_manage to remove SSH hosts")
		return
	}
	hub.tokensMu.Lock()
	defer hub.tokensMu.Unlock()
	hub.mu.Lock()
	node, known := hub.nodes[id]
	token, issued := hub.tokens.issued[id]
	_, configured := hub.tokens.configured[id]
	worker := hub.workers[id]
	switch {
	case configured || worker != nil && (worker.credential.trusted || worker.credential.nodeID != id):
		hub.mu.Unlock()
		writeError(w, 409, "cannot remove a configured or shared credential, disconnect it at its source")
		return
	case !known && !issued:
		hub.mu.Unlock()
		writeError(w, 404, "unknown node")
		return
	case len(hub.inflight[id]) != 0 || node.Online && node.Metrics.ActiveJobs > 0 || hub.maintenance.Nodes[id]:
		hub.mu.Unlock()
		writeError(w, 409, "finish active jobs and clear node drain before removal")
		return
	}
	var nextIssued map[string]storedToken
	if issued {
		nextIssued = maps.Clone(hub.tokens.issued)
		delete(nextIssued, id)
	}
	hub.mu.Unlock()
	if issued {
		if err := hub.tokens.writeFile(nextIssued); err != nil {
			writeError(w, 500, "could not revoke worker token")
			return
		}
	}
	hub.mu.Lock()
	if issued {
		hub.tokens.issued = nextIssued
		hub.closeWorkerWithTokenLocked(id, token.digest)
	}
	delete(hub.nodes, id)
	delete(hub.nodeOfflineAt, id)
	delete(hub.links, id)
	hub.nodeTransitions.Delete(id)
	hub.publishEventLocked(protocol.ClusterEvent{Type: "node.removed", NodeID: id})
	hub.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (hub *Hub) closeWorkerWithTokenLocked(nodeID string, digest [sha256.Size]byte) {
	for _, cancel := range hub.sessionsByDevice[nodeID] {
		cancel()
	}
	worker := hub.workers[nodeID]
	if worker != nil && !worker.credential.trusted && worker.credential.nodeID == nodeID && subtle.ConstantTimeCompare(worker.credential.digest[:], digest[:]) == 1 {
		hub.removeWorkerLocked(nodeID, worker)
	}
	for worker := range hub.connections {
		credential := worker.credential
		if !credential.trusted && credential.nodeID == nodeID && subtle.ConstantTimeCompare(credential.digest[:], digest[:]) == 1 {
			closeWithCode(worker.conn, ws.CloseRevoked)
		}
	}
}
