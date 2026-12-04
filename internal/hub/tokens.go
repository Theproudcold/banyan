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

	"banyan/internal/config"
)

// TokenStore holds configured and dynamically issued worker credentials. Hub.mu
// protects access to the store after startup.
type TokenStore struct {
	path       string
	configured map[string][sha256.Size]byte
	issued     map[string]storedToken
}

type TokenInfo struct {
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
	digest    [sha256.Size]byte
	createdAt time.Time
}

type tokenRecord struct {
	NodeID    string    `json:"node_id"`
	Hash      string    `json:"hash"`
	CreatedAt time.Time `json:"created_at"`
}

type workerCredential struct {
	nodeID string
	digest [sha256.Size]byte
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
	for _, record := range records {
		_, duplicate := store.issued[record.NodeID]
		if duplicate || !validTokenNodeID(record.NodeID) || record.NodeID != strings.TrimSpace(record.NodeID) || record.CreatedAt.IsZero() {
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
		store.issued[record.NodeID] = storedToken{digest: digest, createdAt: record.CreatedAt}
	}
	return store, nil
}

// save replaces the in-memory records only after the new file is installed.
func (store *TokenStore) save(issued map[string]storedToken) error {
	records := make([]tokenRecord, 0, len(issued))
	for _, nodeID := range slices.Sorted(maps.Keys(issued)) {
		token := issued[nodeID]
		records = append(records, tokenRecord{NodeID: nodeID, Hash: hex.EncodeToString(token.digest[:]), CreatedAt: token.createdAt})
	}
	file, err := os.CreateTemp(filepath.Dir(store.path), ".tokens-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(records)
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	if err := os.Rename(file.Name(), store.path); err != nil {
		return err
	}
	store.issued = issued
	return nil
}

func (store *TokenStore) match(digest [sha256.Size]byte) (workerCredential, bool) {
	var nodeID string
	for id, hash := range store.configured {
		if subtle.ConstantTimeCompare(digest[:], hash[:]) == 1 {
			nodeID = id
		}
	}
	for id, token := range store.issued {
		if subtle.ConstantTimeCompare(digest[:], token.digest[:]) == 1 {
			nodeID = id
		}
	}
	return workerCredential{nodeID: nodeID, digest: digest}, nodeID != ""
}

func (store *TokenStore) accepts(credential workerCredential) bool {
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
		infos = append(infos, TokenInfo{NodeID: nodeID, Source: "store", CreatedAt: token.createdAt})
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
	nodeID := strings.TrimSpace(request.NodeID)
	token := IssuedToken{NodeID: nodeID, Token: config.GenerateToken(), CreatedAt: time.Now().UTC()}
	digest := sha256.Sum256([]byte(token.Token))
	hub.mu.Lock()
	if _, exists := hub.tokens.configured[nodeID]; exists {
		hub.mu.Unlock()
		writeError(w, http.StatusConflict, "worker token is defined in config")
		return
	}
	old, replaced := hub.tokens.issued[nodeID]
	issued := maps.Clone(hub.tokens.issued)
	issued[nodeID] = storedToken{digest: digest, createdAt: token.CreatedAt}
	err := hub.tokens.save(issued)
	if err == nil && replaced {
		hub.closeWorkerWithTokenLocked(nodeID, old.digest)
	}
	hub.mu.Unlock()
	if err != nil {
		hub.logger.Printf("could not save worker tokens: %v", err)
		writeError(w, http.StatusInternalServerError, "could not save worker token")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, token)
}

func (hub *Hub) revokeToken(w http.ResponseWriter, r *http.Request) {
	nodeID := r.PathValue("nodeID")
	hub.mu.Lock()
	token, exists := hub.tokens.issued[nodeID]
	if !exists {
		_, configured := hub.tokens.configured[nodeID]
		hub.mu.Unlock()
		if configured {
			writeError(w, http.StatusConflict, "worker token is defined in config")
		} else {
			writeError(w, http.StatusNotFound, "worker token not found")
		}
		return
	}
	issued := maps.Clone(hub.tokens.issued)
	delete(issued, nodeID)
	err := hub.tokens.save(issued)
	if err == nil {
		hub.closeWorkerWithTokenLocked(nodeID, token.digest)
	}
	hub.mu.Unlock()
	if err != nil {
		hub.logger.Printf("could not save worker tokens: %v", err)
		writeError(w, http.StatusInternalServerError, "could not revoke worker token")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (hub *Hub) closeWorkerWithTokenLocked(nodeID string, digest [sha256.Size]byte) {
	worker := hub.workers[nodeID]
	if worker != nil && worker.credential.nodeID == nodeID && subtle.ConstantTimeCompare(worker.credential.digest[:], digest[:]) == 1 {
		hub.removeWorkerLocked(nodeID, worker)
	}
	for conn, credential := range hub.connections {
		if credential.nodeID == nodeID && subtle.ConstantTimeCompare(credential.digest[:], digest[:]) == 1 {
			_ = conn.Close()
		}
	}
}
