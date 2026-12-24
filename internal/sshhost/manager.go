package sshhost

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"banyan/internal/config"
	"banyan/internal/secretstore"
	"banyan/internal/sshconn"
	"banyan/internal/version"

	"golang.org/x/crypto/ssh"
)

type Manager struct {
	dataDir      string
	configMirror string
	version      string
	bridge       HubBridge
	secrets      secretstore.Store
	dialer       func(context.Context, sshconn.DialOptions) (*sshconn.Client, error)
	httpClient   *http.Client

	ctx           context.Context
	cancel        context.CancelFunc
	lifecycleMu   sync.RWMutex // RLock for per-host ops; Lock for Start/Close/UpdateSettings.
	hostOps       sync.Map     // host ID -> *sync.Mutex
	mu            sync.Mutex   // Protects host snapshots, hosts.json writes, and the mirror setting.
	hosts         map[string]*managedHost
	defaultMirror string
	started       bool
	wg            sync.WaitGroup
}

func (m *Manager) hostLock(id string) *sync.Mutex {
	if lock, ok := m.hostOps.Load(id); ok {
		return lock.(*sync.Mutex)
	}
	lock, _ := m.hostOps.LoadOrStore(id, new(sync.Mutex))
	return lock.(*sync.Mutex)
}

type managedHost struct {
	HostView
	cancel     context.CancelFunc
	done       chan struct{}
	stderrNext int
}

type Option func(*Manager)

func WithDialer(dial func(context.Context, sshconn.DialOptions) (*sshconn.Client, error)) Option {
	return func(m *Manager) { m.dialer = dial }
}

func WithHTTPClient(client *http.Client) Option {
	return func(m *Manager) { m.httpClient = client }
}

func WithSecretStore(store secretstore.Store) Option {
	return func(m *Manager) { m.secrets = store }
}

func New(cfg config.Config, bridge HubBridge, opts ...Option) (*Manager, error) {
	dataDir := cmp.Or(cfg.DataDir, ".")
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return nil, err
	}
	store, err := readStore(dataDir)
	if err != nil {
		return nil, fmt.Errorf("read SSH host store: %w", err)
	}
	for _, mirror := range []string{store.DefaultBinaryMirrorURL, cfg.SSHBinaryMirrorURL} {
		if err := validateMirror(mirror); err != nil {
			return nil, err
		}
	}
	m := &Manager{
		dataDir: dataDir, configMirror: strings.TrimSpace(cfg.SSHBinaryMirrorURL),
		defaultMirror: strings.TrimSpace(store.DefaultBinaryMirrorURL), version: version.Version,
		hosts: make(map[string]*managedHost), bridge: bridge,
		dialer: sshconn.Dial,
		httpClient: &http.Client{
			Timeout: 90 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many mirror redirects")
				}
				if len(via) > 0 && via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
					return errors.New("refusing HTTPS to HTTP mirror redirect")
				}
				return nil
			},
		},
	}
	for _, entry := range []struct {
		source string
		hosts  []config.SSHHostConfig
	}{
		{"config", cfg.SSHHosts}, {"managed", store.Hosts},
	} {
		for _, cfg := range entry.hosts {
			host, err := normalizeHost(cfg)
			if err != nil {
				return nil, fmt.Errorf("SSH host %q: %w", cfg.ID, err)
			}
			if m.hosts[host.ID] != nil {
				return nil, fmt.Errorf("%w: %q", ErrConflict, host.ID)
			}
			m.hosts[host.ID] = &managedHost{HostView: HostView{Config: host, Source: entry.source, State: Disconnected}}
		}
	}
	for _, opt := range opts {
		opt(m)
	}
	if m.secrets == nil {
		m.secrets, err = secretstore.Open(dataDir)
		if err != nil {
			return nil, fmt.Errorf("open SSH secret store: %w", err)
		}
	}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	return m, nil
}

func (m *Manager) Start() {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	if m.started || m.ctx.Err() != nil {
		return
	}
	m.started = true
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, host := range m.hosts {
		if host.Config.AutoConnect && host.cancel == nil {
			m.startLocked(host, false)
		}
	}
}

func (m *Manager) Close() {
	m.cancel()
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	m.wg.Wait()
}

func (m *Manager) Settings() Settings {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.settingsLocked()
}

func (m *Manager) settingsLocked() Settings {
	return Settings{m.defaultMirror, cmp.Or(m.defaultMirror, m.configMirror, DefaultBinaryMirrorURL), m.secrets.Backend()}
}

func (m *Manager) UpdateSettings(defaultMirrorURL string) (Settings, error) {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	if m.ctx.Err() != nil {
		return Settings{}, ErrClosed
	}
	mirror := strings.TrimSpace(defaultMirrorURL)
	if err := validateMirror(mirror); err != nil {
		return Settings{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.saveLocked(mirror, "", nil); err != nil {
		return Settings{}, err
	}
	m.defaultMirror = mirror
	return m.settingsLocked(), nil
}

func (m *Manager) snapshotLocked(host *managedHost) HostView {
	view := host.HostView
	view.Config = cloneConfig(view.Config)
	view.RemoteTools = slices.Clone(view.RemoteTools)
	view.RecentStderr = slices.Concat(view.RecentStderr[host.stderrNext:], view.RecentStderr[:host.stderrNext])
	return view
}

func (m *Manager) enrichView(view HostView) HostView {
	if view.Config.SecretRef != "" {
		data, err := m.secrets.Get(view.Config.SecretRef)
		view.HasSecret = err == nil
		clear(data)
	}
	view.HasSecret = view.HasSecret || envSecret(view.Config.PasswordEnv) != "" || envSecret(view.Config.PassphraseEnv) != ""
	view.Online = m.bridge != nil && m.bridge.IsNodeOnline(view.Config.ID)
	return view
}

func (m *Manager) List() []HostView {
	m.mu.Lock()
	views := make([]HostView, 0, len(m.hosts))
	for _, host := range m.hosts {
		views = append(views, m.snapshotLocked(host))
	}
	m.mu.Unlock()
	for i := range views {
		views[i] = m.enrichView(views[i])
	}
	slices.SortFunc(views, func(a, b HostView) int { return strings.Compare(a.Config.ID, b.Config.ID) })
	return views
}

func (m *Manager) Get(id string) (HostView, bool) {
	m.mu.Lock()
	host := m.hosts[id]
	if host == nil {
		m.mu.Unlock()
		return HostView{}, false
	}
	view := m.snapshotLocked(host)
	m.mu.Unlock()
	return m.enrichView(view), true
}

func (m *Manager) ListSSHConfig() ([]sshconn.SSHConfigEntry, error) {
	entries, err := sshconn.ParseSSHConfig("")
	if errors.Is(err, os.ErrNotExist) || (err == nil && entries == nil) {
		return []sshconn.SSHConfigEntry{}, nil
	}
	return entries, err
}

type credentials struct {
	Password   string `json:"password,omitempty"`
	Passphrase string `json:"passphrase,omitempty"`
}

func envSecret(name string) string {
	if name == "" {
		return ""
	}
	return os.Getenv(name)
}

func (m *Manager) credentials(ref string, override credentials) (credentials, error) {
	if ref != "" && (override.Password == "" || override.Passphrase == "") {
		data, err := m.secrets.Get(ref)
		if err != nil {
			return credentials{}, fmt.Errorf("load SSH credentials: %w", err)
		}
		defer clear(data)
		var secret credentials
		if json.Unmarshal(data, &secret) != nil {
			return credentials{}, errors.New("invalid stored SSH credentials")
		}
		override.Password = cmp.Or(override.Password, secret.Password)
		override.Passphrase = cmp.Or(override.Passphrase, secret.Passphrase)
	}
	return override, nil
}

func (m *Manager) dial(ctx context.Context, host config.SSHHostConfig, override credentials) (*sshconn.Client, credentials, error) {
	secret, err := m.credentials(host.SecretRef, override)
	if err != nil {
		return nil, credentials{}, err
	}
	secret.Password = cmp.Or(secret.Password, envSecret(host.PasswordEnv))
	secret.Passphrase = cmp.Or(secret.Passphrase, envSecret(host.PassphraseEnv))
	auth := host.AuthType
	if auth == "" {
		switch {
		case secret.Password != "" || host.PasswordEnv != "":
			auth = "password"
		case host.KeyPath != "" || secret.Passphrase != "" || host.PassphraseEnv != "":
			auth = "key"
		}
	}
	client, err := m.dialer(ctx, sshconn.DialOptions{
		Host: host.Host, Port: host.Port, User: host.User, AuthType: auth, KeyPath: host.KeyPath,
		Passphrase: secret.Passphrase, Password: secret.Password, ProxyJump: host.ProxyJump, SSHConfigAlias: host.SSHConfigAlias,
		DataDir: m.dataDir, TrustedFingerprint: host.HostKeyFingerprint, RequireFingerprint: true,
	})
	return client, secret, err
}

func (m *Manager) Test(ctx context.Context, req TestRequest) TestResult {
	host := req.SSHHostConfig
	if req.HostID != "" {
		view, ok := m.Get(req.HostID)
		if !ok {
			return TestResult{Error: ErrNotFound.Error()}
		}
		host = view.Config
	} else {
		if host.SecretRef != "" || host.PasswordEnv != "" || host.PassphraseEnv != "" ||
			host.LocalBinaryPath != "" || host.DirectTLSCA != "" {
			return TestResult{Error: "ad-hoc SSH tests cannot reference Hub secrets, environment variables, or local files"}
		}
		if err := validateEndpoint(host); err != nil {
			return TestResult{Error: err.Error()}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	stop := context.AfterFunc(m.ctx, cancel)
	defer stop()
	client, secret, err := m.dial(ctx, host, credentials{req.Password, req.Passphrase})
	if err != nil {
		result := TestResult{Error: redact(err.Error(), secret)}
		var untrusted *sshconn.UntrustedHostKeyError
		var mismatch *sshconn.HostKeyMismatchError
		switch {
		case errors.As(err, &untrusted):
			result.HostKeyStatus = "untrusted"
			result.HostKeyType, result.HostKeyFingerprint, result.HostKeyAuthorized = untrusted.KeyType, untrusted.FingerprintSHA256, untrusted.AuthorizedKey
		case errors.As(err, &mismatch):
			result.HostKeyStatus = "mismatch"
			result.HostKeyType, result.HostKeyFingerprint, result.HostKeyAuthorized = mismatch.KeyType, mismatch.ActualFingerprint, mismatch.AuthorizedKey
		}
		return result
	}
	defer client.Close()
	stopClient := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stopClient()
	result := TestResult{HostKeyStatus: "trusted", HostKeyFingerprint: client.HostKeyFingerprint(), HostKeyAuthorized: client.HostKeyAuthorized()}
	result.HostKeyType, _, _ = strings.Cut(result.HostKeyAuthorized, " ")
	info, err := probe(ctx, client, host)
	if err != nil {
		result.Error = redact(err.Error(), secret)
		return result
	}
	result.OK = true
	result.RemoteOS, result.RemoteArch, result.RemoteHome, result.RemoteVersion = info.os, info.arch, info.home, info.version
	result.RemoteTools, result.SystemdUserOK = info.tools, info.systemd
	return result
}

func redact(message string, secret credentials) string {
	for _, value := range []string{secret.Password, secret.Passphrase} {
		if value != "" {
			message = strings.ReplaceAll(message, value, "[redacted]")
		}
	}
	return message
}

func (m *Manager) Create(ctx context.Context, req HostMutationRequest) (HostView, error) {
	return m.mutate(ctx, req.ID, req, false)
}

func (m *Manager) Update(ctx context.Context, id string, req HostMutationRequest) (HostView, error) {
	return m.mutate(ctx, id, req, true)
}

func (m *Manager) mutate(ctx context.Context, id string, req HostMutationRequest, update bool) (HostView, error) {
	m.lifecycleMu.RLock()
	defer m.lifecycleMu.RUnlock()
	lock := m.hostLock(id)
	lock.Lock()
	defer lock.Unlock()
	if m.ctx.Err() != nil {
		return HostView{}, ErrClosed
	}
	if req.ID != "" && req.ID != id {
		return HostView{}, invalid("id cannot be changed")
	}
	req.ID = id
	m.mu.Lock()
	old := m.hosts[id]
	var previous config.SSHHostConfig
	var active bool
	if old != nil {
		previous, active = old.Config, old.cancel != nil
	}
	m.mu.Unlock()
	switch {
	case old != nil && !update:
		return HostView{}, ErrConflict
	case old == nil && update:
		return HostView{}, ErrNotFound
	case old != nil && old.Source == "config":
		return HostView{}, ErrReadOnly
	}
	cfg, err := normalizeHost(req.SSHHostConfig)
	if err != nil {
		return HostView{}, err
	}
	sameTarget := cfg.Host == previous.Host && cfg.Port == previous.Port && cfg.SSHConfigAlias == previous.SSHConfigAlias && cfg.ProxyJump == previous.ProxyJump
	if sameTarget && cfg.HostKeyFingerprint == "" {
		cfg.HostKeyFingerprint = previous.HostKeyFingerprint
	}
	if req.TrustHostKey {
		key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(req.HostKeyAuthorized))
		if err != nil || len(options) != 0 || len(rest) != 0 {
			return HostView{}, invalid("a valid host_key_authorized is required to trust an SSH host")
		}
		fingerprint := ssh.FingerprintSHA256(key)
		if cfg.HostKeyFingerprint != "" && cfg.HostKeyFingerprint != fingerprint &&
			(req.HostKeyFingerprint != "" || cfg.HostKeyFingerprint != previous.HostKeyFingerprint) {
			return HostView{}, invalid("host key does not match host_key_fingerprint")
		}
		cfg.HostKeyFingerprint = fingerprint
	}
	provided := req.Password != "" || req.Passphrase != ""
	if req.ClearSecret && (provided || cfg.SecretRef != "") {
		// A PUT round-trip may include the previous reference when clearing it.
		if provided || cfg.SecretRef != previous.SecretRef {
			return HostView{}, invalid("clear_secret cannot be combined with new credentials")
		}
	}
	if req.ClearSecret {
		cfg.SecretRef = ""
	} else if cfg.SecretRef == "" && sameTarget && cfg.User == previous.User {
		cfg.SecretRef = previous.SecretRef
	}
	newRef := ""
	if provided {
		secret, err := m.credentials(cfg.SecretRef, credentials{req.Password, req.Passphrase})
		if err != nil {
			return HostView{}, err
		}
		newRef, err = secretstore.NewRef("banyan-ssh")
		if err != nil {
			return HostView{}, err
		}
		raw, err := json.Marshal(secret)
		if err != nil {
			return HostView{}, err
		}
		err = m.secrets.Put(newRef, raw)
		clear(raw)
		if err != nil {
			return HostView{}, err
		}
		cfg.SecretRef = newRef
		defer func() {
			if newRef != "" {
				_ = m.secrets.Delete(newRef)
			}
		}()
	}
	// Keep credentials available until any previous direct worker has stopped.
	stoppedDirect := false
	if old != nil && previous.Mode == "direct" && m.bridge != nil {
		if m.bridge.IsNodeOnline(id) {
			stoppedDirect = true
			if err := m.disconnect(ctx, old, true, false); err != nil {
				return HostView{}, err
			}
		} else if err := m.bridge.RevokeWorkerToken(id); err != nil {
			return HostView{}, err
		}
	}
	m.mu.Lock()
	err = m.saveLocked(m.defaultMirror, id, &cfg)
	m.mu.Unlock()
	if err != nil {
		if active && stoppedDirect {
			m.mu.Lock()
			m.startLocked(old, false)
			m.mu.Unlock()
		}
		return HostView{}, err
	}
	newRef = ""
	if old != nil {
		m.stopHost(old)
	}
	m.mu.Lock()
	host := &managedHost{HostView: HostView{Config: cfg, Source: "managed", State: Disconnected}}
	m.hosts[id] = host
	if req.ConnectNow || (!req.SkipConnect && (cfg.AutoConnect || active)) {
		m.startLocked(host, false)
	}
	m.mu.Unlock()
	view, _ := m.Get(id)
	if previous.SecretRef != cfg.SecretRef {
		return view, m.removeUnusedSecret(previous.SecretRef)
	}
	return view, nil
}

func (m *Manager) removeUnusedSecret(ref string) error {
	if !strings.HasPrefix(ref, "banyan-ssh-") {
		return nil
	}
	m.mu.Lock()
	for _, host := range m.hosts {
		if host.Config.SecretRef == ref {
			m.mu.Unlock()
			return nil
		}
	}
	m.mu.Unlock()
	err := m.secrets.Delete(ref)
	if errors.Is(err, secretstore.ErrNotFound) {
		return nil
	}
	return err
}

func (m *Manager) Delete(ctx context.Context, id string, cleanupRemote bool) error {
	m.lifecycleMu.RLock()
	defer m.lifecycleMu.RUnlock()
	lock := m.hostLock(id)
	lock.Lock()
	defer lock.Unlock()
	host, err := m.host(id)
	if err != nil {
		return err
	}
	if host.Source == "config" {
		return ErrReadOnly
	}
	if err := m.disconnect(ctx, host, cleanupRemote, cleanupRemote); err != nil {
		return err
	}
	m.mu.Lock()
	err = m.saveLocked(m.defaultMirror, id, nil)
	if err == nil {
		delete(m.hosts, id)
	}
	m.mu.Unlock()
	if err != nil {
		return err
	}
	return m.removeUnusedSecret(host.Config.SecretRef)
}

func (m *Manager) host(id string) (*managedHost, error) {
	if m.ctx.Err() != nil {
		return nil, ErrClosed
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if host := m.hosts[id]; host != nil {
		return host, nil
	}
	return nil, ErrNotFound
}
