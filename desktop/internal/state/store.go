package state

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"banyan/desktop/internal/client"
	"banyan/desktop/internal/host"
	"banyan/internal/bridge"
	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/protocol"
	"banyan/internal/sshconn"
	"banyan/internal/sshhost"
)

const JobsPerPage = 30
const SessionsPerPage = 30

const (
	TaskViewSessions  = "sessions"
	TaskViewJobs      = "jobs"
	TaskViewWorkflows = "workflows"
)

const (
	hubProbeTimeout     = 1500 * time.Millisecond
	visiblePollInterval = 2 * time.Second
	hiddenPollInterval  = 10 * time.Second
)

type Connection string

const (
	Disconnected Connection = "disconnected"
	Connecting   Connection = "connecting"
	Connected    Connection = "connected"
)

type Notice struct {
	Message string
	Error   bool
}

type Job struct {
	ID, NodeID, Kind, Status, Command        string
	ExitCode                                 int
	FailureKind, DeliveryPath, DeliveryRegion string
	Agent, Model                             string
	CommandSummary                           string
	CreatedAt                                time.Time
	Terminal                                 bool
}

// JobCommandSummary formats a compact, single-line title for a job.
func JobCommandSummary(job protocol.JobRecord) string {
	const limit = 80
	var summary string
	switch {
	case (job.Request.Kind == protocol.Command || job.Request.Kind == protocol.RemoteAgent) && strings.TrimSpace(job.Request.Command) != "":
		summary = job.Request.Command + " " + strings.Join(job.Request.Args, " ")
	case job.Plugin != nil && job.Plugin.Tool != "":
		summary = job.Plugin.Tool
		if job.Plugin.Plugin != "" {
			summary = job.Plugin.Plugin + " · " + summary
		}
	case job.Request.Kind == protocol.RemoteAgent && strings.TrimSpace(job.Agent) != "":
		summary = job.Agent
		if model := strings.TrimSpace(job.Model); model != "" {
			summary += " · " + model
		}
	}
	runes := []rune(protocol.CleanSessionText(strings.Join(strings.Fields(summary), " "), limit+1))
	if len(runes) > limit {
		return strings.TrimSpace(string(runes[:limit-1])) + "…"
	}
	return string(runes)
}

type Node struct {
	Group                                  RegistrationGroup
	MaxConcurrentJobs                      int
	Draining, Drained, NodeDrain           bool
	Network                                protocol.NetworkMetrics
	ID, Name, OS, Arch, Role               string
	RemoteAddr                             string
	DeviceFingerprint, HardwareFingerprint string
	HardwareChanged                        bool
	Online, Paused                         bool
	Metrics                                protocol.NodeMetrics
	Plugins                                []string
	Capabilities                           []string
	Agents                                 []protocol.AgentStatus
	Devices                                *protocol.DeviceCapabilities
	CapabilityRev                          uint64
}

type RegistrationGroup struct {
	PrimaryID, Revision string
	Candidates          []string
	Confirmed           bool
}

func (n *Node) preserveIdentity(previous Node) {
	n.Group = previous.Group
	n.DeviceFingerprint, n.HardwareFingerprint, n.HardwareChanged = previous.DeviceFingerprint, previous.HardwareFingerprint, previous.HardwareChanged
}

func nodeFromInfo(node protocol.NodeInfo) Node {
	entry := Node{ID: node.NodeID, Name: node.Name, OS: node.OS, Arch: node.Arch, Role: node.Role,
		DeviceFingerprint: node.DeviceFingerprint, HardwareFingerprint: node.HardwareFingerprint, HardwareChanged: node.HardwareChanged,
		RemoteAddr: node.RemoteAddr, Online: node.Online, Paused: node.Paused, Metrics: node.Metrics, MaxConcurrentJobs: node.MaxConcurrentJobs,
		Network: node.Network, Draining: node.Draining, Drained: node.Drained, NodeDrain: node.NodeDrain,
		Capabilities: node.Capabilities, Agents: node.Agents, CapabilityRev: node.CapabilityRev}
	if node.Env != nil {
		entry.Devices = node.Env.Devices
	}
	for _, plugin := range node.Plugins {
		entry.Plugins = append(entry.Plugins, plugin.Name)
	}
	return entry
}

type AppSnapshot struct {
	Diagnostic           bridge.Diagnostic
	DiagnosedAt          time.Time
	Network              NetworkSettings
	NetworkProbe         NetworkProbe
	ConnectionPath       string
	PinnedHub            bool
	Update               UpdateStatus
	Regions              []bridge.RegionStatus
	RegionConfig         string
	BridgeReady          bool
	Access                                         hub.Access
	GlobalDrain, Drained                           bool
	HubPin, BridgeAddr, BridgeCA                   string
	Invite                                         hub.InviteResult
	Revision                                       uint64
	Ready, LoadFailed, Busy                        bool
	Prefs                                          host.DesktopConfig
	NodeName, ListenAddr                           string
	Connection                                     Connection
	HubURL, HubName, ConnectionError               string
	TLSCA                                          string
	AuthFailed, WorkerOnly                         bool
	LastSuccess                                    time.Time
	Runtime                                        host.LocalRuntimeStatus
	Nodes                                          []Node
	RefreshingNodes                                map[string]bool
	NodeConfig                                     RemoteNodeConfigState
	Paused                                         bool
	SavedBytes, ReturnedBytes                      uint64
	TaskViewMode                                   string
	Sessions                                       []protocol.SessionSummary
	SessionsOffset, SessionsTotal                  int
	SessionsError                                  string
	SessionFilter                                  client.SessionFilter
	SelectedSessionID                              string
	SelectedSession                                *protocol.SessionDetail
	SelectedSessionError                           string
	Jobs                                           []Job
	JobsOffset, JobsTotal                          int
	JobsError                                      string
	Plugins                                        []host.PluginState
	JobFilter                                      client.JobFilter
	SelectedJob                                    *protocol.JobRecord
	SelectedJobID, SelectedJobError                string
	Submitting                                     bool
	Submission                                     Submission
	Log, Diff                                      TextArtifact
	Image                                          ImageArtifact
	Doctor                                         host.DoctorReport
	DoctorBusy                                     bool
	MCP                                            map[host.MCPClient]MCPState
	MCPChannel                                     MCPChannelState
	Settings                                       host.CoreSettings
	RuntimeConfigRevision                          uint64
	HubTest                                        Notice
	HubTestMS                                      int64
	Discovering                                    bool
	Discovered                                     []hub.DiscoveredHub
	DiscoveryError                                 string
	Pair                                           hub.PairCode
	SSHHosts                                       []sshhost.HostView
	SSHSettings                                    sshhost.Settings
	SSHConfigEntries                               []sshconn.SSHConfigEntry
	SSHConfigError                                 string
	SSHBusy, SSHTestBusy                           bool
	SSHTestResult                                  *sshhost.TestResult
	SSHTestError                                   string
	Notice                                         Notice
	ClusterFeatures
}

type ConnectionInput struct {
	RegionConfig                                      string
	BridgeAddr, BridgeCA, InviteFile                  string
	Mode                                              host.Mode
	NodeName, ListenAddr, Address, Code, Token, TLSCA string
	LocalWorker, UseSaved                             bool
}

type claimedPair struct {
	hubPin                              string
	address, code, tlsCA, scope, nodeID string
	result                              hub.ClaimResult
}

type ViewInterest struct {
	Explicit   bool
	OnDevices  bool
	OnJobs     bool
	RouterOpen bool
	SSHOpen    bool
}

type AppStore struct {
	updates updateState
	mu      sync.RWMutex
	snap    AppSnapshot
	// responseRevision changes when an operation invalidates an in-flight poll.
	responseRevision  uint64
	discoveryRevision uint64
	cancelDiscovery   context.CancelFunc
	cancelPoll        context.CancelFunc
	closing           bool
	ctx               context.Context
	cancel            context.CancelFunc
	wg                sync.WaitGroup
	closeOnce         sync.Once
	changes           chan struct{}
	wake              chan struct{}
	visibilityChanged chan struct{}
	windowVisible     bool
	visibilitySet     bool
	viewInterest      ViewInterest
	pendingWindow     *host.WindowBounds
	pendingTheme      bool
	api               *client.API
	sessionRevision   uint64
	nodeConfigRequest uint64
	cancelNodeConfig  context.CancelFunc
	selectionContext  context.Context
	cancelSelection   context.CancelFunc
	artifactRevision  [3]uint64
	cancelArtifact    [3]context.CancelFunc
	doctorRevision    uint64
	cancelDoctor      context.CancelFunc
	sshRevision       uint64
	sshConfigRevision uint64
	sshTestRevision   uint64
	cancelSSHTest     context.CancelFunc

	// configMu 串行处理配置写入和客户端规则同步。
	configMu            sync.Mutex
	paths               host.Paths
	core                config.Config
	runtime             *host.Runtime
	logger              *log.Logger
	logs                diagnosticLog
	claimed             claimedPair
	offloadRuleSyncer   func(host.MCPClient, string, config.OffloadConfig) (host.OffloadRuleSyncResult, error)
	streams             liveStreams
	tokenSecretRevision uint64
}

func New(paths host.Paths, logger *log.Logger) *AppStore {
	if logger == nil {
		logger = log.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &AppStore{paths: paths, ctx: ctx, cancel: cancel, windowVisible: true, visibilitySet: true,
		snap:    AppSnapshot{TaskViewMode: TaskViewSessions, SessionFilter: client.SessionFilter{Limit: SessionsPerPage}},
		changes: make(chan struct{}, 1), wake: make(chan struct{}, 1), visibilityChanged: make(chan struct{}, 1),
		streams: liveStreams{events: make(chan struct{}, 1), cadence: make(chan struct{}, 1)}}
	s.logs.remember(os.Getenv("BANYAN_TOKEN"))
	s.logger = log.New(diagnosticWriter{&s.logs, logger}, "", 0)
	s.run(s.load)
	s.wg.Go(func() { s.pollLoop(s.poll) })
	return s
}

func (s *AppStore) Changes() <-chan struct{} { return s.changes }

func (s *AppStore) Snapshot() AppSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snap.Clone()
}

func copySlice[T any](items []T) []T { return append([]T(nil), items...) }

func cloneAgentStatuses(items []protocol.AgentStatus) []protocol.AgentStatus {
	items = copySlice(items)
	for i := range items {
		items[i].Models = copySlice(items[i].Models)
	}
	return items
}

func (s *AppStore) changedLocked() {
	s.reconcileStreamsLocked()
	s.snap.Revision++
	select {
	case s.changes <- struct{}{}:
	default:
	}
}

func (s *AppStore) refresh() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *AppStore) SetWindowVisible(visible bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || ((s.visibilitySet || s.windowVisible) && s.windowVisible == visible) {
		return
	}
	s.windowVisible, s.visibilitySet = visible, true
	select {
	case s.visibilityChanged <- struct{}{}:
	default:
	}
}

func (s *AppStore) SetViewInterest(interest ViewInterest) {
	interest.Explicit = true
	s.mu.Lock()
	if s.closing || s.viewInterest == interest {
		s.mu.Unlock()
		return
	}
	routerOpened := interest.RouterOpen && !s.viewInterest.RouterOpen
	s.viewInterest = interest
	if routerOpened && s.api != nil && s.snap.Connection == Connected && !s.snap.WorkerOnly {
		ctx, api, revision := s.ctx, s.api, s.responseRevision
		s.wg.Go(func() { s.pollAdmin(ctx, api, revision, topicRouter) })
	}
	s.mu.Unlock()
}

func (s *AppStore) SetWindowBounds(bounds host.WindowBounds) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return
	}
	if s.pendingWindow != nil {
		*s.pendingWindow = bounds
		return
	}
	s.pendingWindow = &bounds
	s.wg.Go(s.saveWindowBounds)
}

func (s *AppStore) saveWindowBounds() {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	s.mu.Lock()
	bounds := *s.pendingWindow
	s.pendingWindow = nil
	prefs := s.snap.Prefs
	canSave := s.snap.Ready && !s.snap.LoadFailed && prefs.Window != bounds
	s.mu.Unlock()
	if !canSave {
		return
	}
	prefs.Window = bounds
	if err := s.paths.SaveDesktop(prefs); err != nil {
		s.logger.Printf("无法保存窗口位置：%v", err)
		return
	}
	s.mu.Lock()
	s.snap.Prefs.Window = bounds
	s.changedLocked()
	s.mu.Unlock()
}

// SetTheme publishes the appearance immediately, independently of Hub operations.
func (s *AppStore) SetTheme(mode host.ThemeMode) {
	mode = host.NormalizeTheme(mode)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.snap.Prefs.Theme == mode {
		return
	}
	s.snap.Prefs.Theme = mode
	s.pendingTheme = true
	s.changedLocked()
	if s.paths.Desktop != "" {
		s.wg.Go(s.saveTheme)
	}
}

func (s *AppStore) saveTheme() {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	s.mu.RLock()
	prefs := s.snap.Prefs
	canSave := s.pendingTheme && s.snap.Ready && !s.snap.LoadFailed
	s.mu.RUnlock()
	if !canSave {
		return
	}
	if err := s.paths.SaveDesktop(prefs); err != nil {
		s.logger.Printf("无法保存外观主题：%v", err)
		return
	}
	s.mu.Lock()
	if s.snap.Prefs.Theme == prefs.Theme {
		s.pendingTheme = false
	}
	s.mu.Unlock()
}

// Config operations can publish preferences captured before an appearance change.
// Call with mu held when replacing the preferences snapshot.
func (s *AppStore) preservePendingTheme(prefs host.DesktopConfig) host.DesktopConfig {
	if s.pendingTheme {
		prefs.Theme = s.snap.Prefs.Theme
	}
	return prefs
}

func (s *AppStore) run(operation func() error) {
	s.tryRun(operation)
}

func (s *AppStore) tryRun(operation func() error) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.snap.Busy {
		return false
	}
	wasReady := s.snap.Ready
	s.responseRevision++
	if s.cancelPoll != nil {
		s.cancelPoll()
	}
	s.snap.Busy = true
	s.snap.Notice = Notice{}
	s.changedLocked()
	s.wg.Go(func() {
		s.configMu.Lock()
		err := operation()
		s.configMu.Unlock()
		s.mu.Lock()
		s.responseRevision++
		s.snap.Busy = false
		if err != nil && !s.closing {
			s.snap.Notice = Notice{Message: err.Error(), Error: true}
			s.logger.Print(err)
		}
		if !wasReady && s.snap.Ready && s.pendingTheme && !s.closing && s.paths.Desktop != "" {
			s.wg.Go(s.saveTheme)
		}
		s.changedLocked()
		s.requestTopicsLocked(s.streams.pending)
		s.mu.Unlock()
		s.refresh()
	})
	return true
}

func (s *AppStore) Close() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closing = true
		s.stopStreamsLocked()
		s.cancel()
		s.mu.Unlock()
		s.wg.Wait()
		if s.runtime != nil {
			s.runtime.StopLocalServices()
		}
	})
}

func (s *AppStore) RetryLoad() { s.run(s.load) }

func (s *AppStore) load() error {
	core, prefs, err := s.paths.Load()
	s.logs.rememberConfig(core)
	// 只保存过窗口边界时，下次启动仍可查找已有主机。
	firstLaunch := !prefs.Onboarded && (!s.paths.DesktopExists() || prefs.Mode == "" && prefs.Window.Width > 0)
	if err != nil {
		if !firstLaunch {
			s.mu.Lock()
			s.snap.Ready, s.snap.LoadFailed, s.snap.Prefs = true, true, s.preservePendingTheme(prefs)
			s.mu.Unlock()
			return err
		}
		s.logger.Printf("%v", err)
		core = config.Defaults()
		dir := filepath.Dir(s.paths.Core)
		core.DataDir, core.WorkspaceRoot = filepath.Join(dir, "data"), filepath.Join(dir, "workspace")
	}
	s.core = core
	if !prefs.Onboarded {
		if firstLaunch && s.connectOnFirstLaunch(prefs) {
			return nil
		}
		s.publish(core, prefs, nil, nil, "")
		return nil
	}
	runtime, api, err := s.start(core, prefs)
	if err == nil {
		active := runtime.Config()
		if prefs.Mode == host.Host && (active.HubURL != core.HubURL || active.Token != core.Token || active.TLSCA != core.TLSCA) {
			err = s.paths.SaveCore(active)
			if err != nil {
				runtime.StopLocalServices()
				runtime, api = nil, nil
			}
		}
		if err == nil {
			core = active
		}
		s.core = core
	}
	s.publish(core, prefs, runtime, api, "")
	if err != nil {
		s.mu.Lock()
		s.snap.Connection, s.snap.ConnectionError = Disconnected, err.Error()
		s.snap.AuthFailed = authFailed(err) || prefs.Mode != host.Host && strings.TrimSpace(core.Token) == ""
		s.mu.Unlock()
	}
	return err
}

func (s *AppStore) connectOnFirstLaunch(prefs host.DesktopConfig) bool {
	prefs.Onboarded, prefs.LocalWorker = true, false
	for cfg, sourcePath := range s.hubConfigs {
		if cfg.HubPin != "" {
			continue
		}
		address := s.probeHub(cfg.Token, cfg.TLSCA, cfg.HubURL, localHubURL(cfg.ListenAddr, cfg.TLSCert != "" || cfg.TLSCA != ""))
		if address == "" {
			continue
		}
		cfg.HubURL = address
		var runtime *host.Runtime
		var api *client.API
		var err error
		if host.IsLocalHubURL(address) {
			prefs.Mode = host.Host
			listenURL := host.LoopbackHubURL(cfg.ListenAddr)
			if !host.IsLocalHubURL(listenURL) || hubURLPort(listenURL) != hubURLPort(address) {
				base, _ := url.Parse(address)
				cfg.ListenAddr = net.JoinHostPort(base.Hostname(), strconv.Itoa(hubURLPort(address)))
			}
			runtime, api, err = s.startExternalHub(cfg, prefs)
		} else {
			prefs.Mode = host.Control
			runtime, api, err = s.start(cfg, prefs)
		}
		if err != nil {
			s.logger.Printf("无法连接检测到的主机：%v", err)
			continue
		}
		if sourcePath == s.paths.Core && cfg.HubURL == s.core.HubURL && cfg.ListenAddr == s.core.ListenAddr {
			err = s.paths.SaveDesktop(prefs)
		} else {
			err = s.paths.Save(cfg, prefs)
		}
		if err != nil {
			s.logger.Printf("无法保存自动连接配置：%v", err)
		}
		s.core = cfg
		s.publish(cfg, prefs, runtime, api, "")
		return true
	}
	return false
}

func (s *AppStore) hubConfigs(yield func(config.Config, string) bool) {
	for _, path := range s.paths.CandidateConfigs() {
		cfg, err := config.Load(path)
		if err != nil {
			s.logger.Printf("无法读取候选内核配置 %s：%v", path, err)
			continue
		}
		if strings.TrimSpace(cfg.Token) == "" {
			continue
		}
		s.logs.rememberConfig(cfg)
		if path != s.paths.Core {
			cfg.DataDir, cfg.WorkspaceRoot = s.core.DataDir, s.core.WorkspaceRoot
		}
		if !yield(cfg, path) {
			return
		}
	}
	if s.paths.AllowEnv {
		address := strings.TrimSpace(os.Getenv("BANYAN_HUB_URL"))
		token := strings.TrimSpace(os.Getenv("BANYAN_TOKEN"))
		if address != "" && token != "" {
			s.logs.remember(token)
			cfg := s.core
			cfg.HubURL, cfg.Token = address, token
			cfg.TLSCA = cmp.Or(strings.TrimSpace(os.Getenv("BANYAN_TLS_CA")), cfg.TLSCA)
			yield(cfg, "")
		}
	}
}

func (s *AppStore) probeHub(token, tlsCA string, addresses ...string) string {
	seen := make(map[string]bool, len(addresses))
	for _, address := range addresses {
		api, err := client.NewWithTLS(address, token, tlsCA)
		if err != nil {
			continue
		}
		key := strings.TrimRight(api.Address(), "/")
		if seen[key] {
			continue
		}
		seen[key] = true
		ctx, cancel := context.WithTimeout(s.ctx, hubProbeTimeout)
		_, err = api.FetchStatus(ctx)
		cancel()
		if err == nil {
			return api.Address()
		}
	}
	return ""
}

func localHubURL(listenAddr string, useTLS bool) string {
	address := host.LoopbackHubURL(listenAddr)
	if useTLS && address != "" {
		return "https://" + strings.TrimPrefix(address, "http://")
	}
	return address
}

func (s *AppStore) findExistingHubOnAddr(listenAddr string, cores ...*config.Config) (config.Config, string, bool) {
	loopback := host.LoopbackHubURL(listenAddr)
	if !host.IsLocalHubURL(loopback) {
		return config.Config{}, "", false
	}
	port := hubURLPort(loopback)
	probe := func(cfg config.Config) string {
		if cfg.HubPin != "" {
			return ""
		}
		local := localHubURL(listenAddr, cfg.TLSCert != "" || cfg.TLSCA != "")
		if api, err := client.NewWithTLS(cfg.HubURL, "", cfg.TLSCA); err == nil && host.IsLocalHubURL(api.Address()) && hubURLPort(api.Address()) == port {
			return s.probeHub(cfg.Token, cfg.TLSCA, api.Address(), local)
		}
		return s.probeHub(cfg.Token, cfg.TLSCA, local)
	}
	for _, core := range cores {
		if strings.TrimSpace(core.Token) != "" {
			if address := probe(*core); address != "" {
				return *core, address, true
			}
		}
	}
	for cfg := range s.hubConfigs {
		if address := probe(cfg); address != "" {
			return cfg, address, true
		}
	}
	return config.Config{}, "", false
}

func hubURLPort(address string) int {
	base, err := url.Parse(address)
	if err != nil {
		return 0
	}
	if port := base.Port(); port != "" {
		n, _ := strconv.Atoi(port)
		return n
	}
	if base.Scheme == "https" {
		return 443
	}
	return 80
}

func (s *AppStore) start(core config.Config, prefs host.DesktopConfig) (*host.Runtime, *client.API, error) {
	if prefs.Mode == host.Host && core.Token == "" {
		core.Token = config.GenerateToken()
	}
	s.logs.rememberConfig(core)
	runtime := s.newRuntime(core)
	var api *client.API
	var err error
	if prefs.Mode != host.Host {
		api, err = client.NewWithConfig(core)
		if err != nil {
			return nil, nil, err
		}
		core.HubURL = api.Address()
	}
	switch prefs.Mode {
	case host.Host:
		err = runtime.StartAsHub(s.ctx, core.NodeName, core.ListenAddr, prefs.LocalWorker)
		var portErr *host.PortInUseError
		if errors.As(err, &portErr) {
			return s.attachExistingHub(core, prefs, portErr)
		}
	case host.Worker:
		err = runtime.ConfigureWorker(s.ctx, core.HubURL, core.Token, core.NodeName, "", prefs.LocalWorker)
	case host.Control:
		err = runtime.ConnectRemoteOnly(s.ctx, core.HubURL, core.Token)
	default:
		err = errors.New("请选择本机角色")
	}
	if err == nil && api == nil {
		current := runtime.Config()
		api, err = client.NewWithConfig(current)
	}
	if err != nil {
		runtime.StopLocalServices()
		return nil, nil, err
	}
	return runtime, api, nil
}

func (s *AppStore) publish(core config.Config, prefs host.DesktopConfig, runtime *host.Runtime, api *client.API, hubName string) {
	var health host.LocalRuntimeStatus
	if runtime != nil {
		health = runtime.LocalHealth()
	}
	connection := Disconnected
	if api != nil {
		connection = Connecting
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopStreamsLocked()
	s.api, s.runtime = api, runtime
	s.clearNodeConfigLocked()
	s.clearSSHTestLocked()
	s.sshRevision++
	s.sshConfigRevision++
	s.stopDiscoveryLocked()
	s.sessionRevision++
	s.clearSelectionLocked()
	if s.cancelDoctor != nil {
		s.cancelDoctor()
	}
	snap := AppSnapshot{
		Update:   s.snap.Update,
		Revision: s.snap.Revision, Ready: true, Busy: s.snap.Busy, Prefs: s.preservePendingTheme(prefs),
		NodeName: core.NodeName, ListenAddr: core.ListenAddr, TLSCA: core.TLSCA,
		Connection: connection, HubURL: core.HubURL, HubName: hubName,
		Runtime: health, Plugins: host.ListLocalPlugins(core), Settings: host.SettingsFrom(core),
		NodeConfig:            s.snap.NodeConfig,
		RuntimeConfigRevision: s.snap.RuntimeConfigRevision,
		JobFilter:             client.JobFilter{Limit: JobsPerPage},
		TaskViewMode:          s.snap.TaskViewMode, SessionFilter: client.SessionFilter{Limit: SessionsPerPage},
	}
	snap.BridgeAddr, snap.BridgeCA, snap.HubPin = core.BridgeAddr, core.BridgeCA, core.HubPin
	snap.Network = networkSettings(core)
	snap.PinnedHub = bridge.ValidPin(core.HubPin)
	if prefs.Mode == host.Host {
		snap.RegionConfig = config.FormatRegions(core.BridgeRegions)
	}
	s.snap = snap
	s.changedLocked()
}

func (s *AppStore) Connect(input ConnectionInput) {
	s.run(func() error {
		core, prefs := s.core, s.Snapshot().Prefs
		core.NodeName = cmp.Or(strings.TrimSpace(input.NodeName), core.NodeName)
		hubName := ""
		if input.Mode == host.Host {
			regions, err := config.ParseRegions(input.RegionConfig)
			if err != nil {
				return err
			}
			core.BridgeRegions = regions
			core.HubPin, core.BridgeAddr, core.BridgeCA = "", strings.TrimSpace(input.BridgeAddr), strings.TrimSpace(input.BridgeCA)
			core.ListenAddr = cmp.Or(strings.TrimSpace(input.ListenAddr), core.ListenAddr)
			if prefs.Mode != "" && prefs.Mode != host.Host {
				core.Token = ""
			}
		} else {
			var err error
			hubName, err = s.verify(input, &core)
			if err != nil {
				return err
			}
		}
		prefs.Mode, prefs.Onboarded, prefs.LocalWorker = input.Mode, true, input.LocalWorker
		if prefs.Mode == host.Worker {
			prefs.LocalWorker = true
		}
		if err := s.reconfigure(core, prefs, hubName, true); err != nil {
			return err
		}
		s.claimed = claimedPair{}
		return nil
	})
}

func (s *AppStore) startExternalHub(core config.Config, prefs host.DesktopConfig) (*host.Runtime, *client.API, error) {
	s.logs.rememberConfig(core)
	api, err := client.NewWithConfig(core)
	if err != nil {
		return nil, nil, err
	}
	runtime := s.newRuntime(core)
	if err := runtime.AttachExternalHub(s.ctx, core.HubURL, core.Token, core.NodeName, core.ListenAddr, prefs.LocalWorker); err != nil {
		return nil, nil, err
	}
	return runtime, api, nil
}

func (s *AppStore) attachExistingHub(core config.Config, prefs host.DesktopConfig, portErr *host.PortInUseError) (*host.Runtime, *client.API, error) {
	if found, address, ok := s.findExistingHubOnAddr(core.ListenAddr, &core, &s.core); ok {
		core.HubURL, core.Token, core.TLSCA = address, found.Token, found.TLSCA
		return s.startExternalHub(core, prefs)
	}
	ctx, cancel := context.WithTimeout(s.ctx, hubProbeTimeout)
	defer cancel()
	if address := localHubURL(core.ListenAddr, core.TLSCert != "" || core.TLSCA != ""); host.IsLocalHubURL(address) &&
		client.IsBanyanHubWithTLS(ctx, address, core.TLSCA) {
		return nil, nil, fmt.Errorf("端口 %d 上已有运行中的 Banyan 主机，但未找到有效凭据。请检查本机 Banyan 配置，或使用配对码连接", portErr.Port)
	}
	return nil, nil, portErr
}

func (s *AppStore) verify(input ConnectionInput, core *config.Config) (string, error) {
	core.TLSCA = strings.TrimSpace(input.TLSCA)
	core.BridgeCA = strings.TrimSpace(input.BridgeCA)
	link := strings.TrimSpace(input.Address)
	if input.InviteFile != "" {
		value, err := bridge.Scan(input.InviteFile)
		if err != nil {
			return "", err
		}
		link = value
	}
	if strings.HasPrefix(link, bridge.Prefix) {
		s.logs.remember(link)
		invite, err := bridge.ParseInvite(link)
		if err != nil {
			return "", err
		}
		if (input.Mode == host.Worker) != (invite.Scope == hub.PairScopeWorker) {
			return "", errors.New("邀请权限与当前角色不匹配，请先切换副机或控制端")
		}
		if _, err = bridge.Redeem(s.ctx, core, link); err != nil {
			return "", err
		}
		s.logs.remember(core.Token)
		return "", nil
	}
	if !input.UseSaved || input.Code != "" || input.Token != "" {
		core.HubPin, core.BridgeAddr = "", ""
		core.BridgeRegions = nil
	}
	api, err := client.NewWithTLS(input.Address, "", core.TLSCA)
	if err != nil {
		return "", err
	}
	address := api.Address()
	code := strings.TrimSpace(input.Code)
	token := strings.TrimSpace(input.Token)
	name := ""
	if len(code) >= minDiagnosticSecretLen {
		s.logs.remember(code)
	}
	if len(token) >= minDiagnosticSecretLen {
		s.logs.remember(token)
	}
	switch {
	case code != "":
		scope, nodeID := hub.PairScopeAdmin, ""
		if input.Mode == host.Worker {
			scope, nodeID = hub.PairScopeWorker, core.NodeID
		}
		claim := s.claimed
		if claim.address != address || claim.code != code || claim.tlsCA != core.TLSCA || claim.scope != scope || claim.nodeID != nodeID {
			var result hub.ClaimResult
			if input.Mode == host.Worker {
				candidate := *core
				candidate.HubURL = address
				var previousID, previousToken string
				if s.Snapshot().Prefs.Mode == host.Worker && s.core.HubURL == address {
					candidate.HubPin = s.core.HubPin
					previousID, previousToken = s.core.NodeID, s.core.Token
				}
				result.HubName, err = bridge.PairWorker(s.ctx, &candidate, code, previousID, previousToken)
				result.Token, result.NodeID, result.Scope = candidate.Token, candidate.NodeID, scope
				core.HubPin = candidate.HubPin
			} else {
				result, err = api.ClaimPairCodeWithOptions(s.ctx, code, scope, nodeID)
			}
			if err != nil {
				return "", err
			}
			s.logs.remember(result.Token)
			claim = claimedPair{address: address, code: code, tlsCA: core.TLSCA, scope: scope, nodeID: nodeID, result: result, hubPin: core.HubPin}
			s.claimed = claim
		}
		if input.Mode == host.Control && claim.result.Scope == hub.PairScopeWorker {
			return "", errors.New("该配对码仅用于副机接入，请在主机生成控制端配对码")
		}
		if input.Mode == host.Worker && claim.result.Scope != hub.PairScopeWorker {
			return "", errors.New("主机未签发副机凭据，请升级主机并重新生成配对码")
		}
		token, name = claim.result.Token, claim.result.HubName
		core.HubPin = claim.hubPin
		if claim.result.NodeID != "" {
			core.NodeID = claim.result.NodeID
		}
	case token == "" && input.UseSaved:
		previous, err := client.NewWithTLS(s.core.HubURL, "", core.TLSCA)
		if err == nil && address == previous.Address() {
			token = s.core.Token
		}
	}
	if token == "" {
		return "", errors.New("请输入 6 位配对码或 Token")
	}
	core.HubURL, core.Token = address, token
	api, err = client.NewWithConfig(*core)
	if err != nil {
		return "", err
	}
	status, selfID, err := fetchConnectionStatus(s.ctx, api, input.Mode, false)
	if err != nil {
		if authFailed(err) && s.claimed.result.Token == token {
			s.claimed = claimedPair{}
		}
		return "", err
	}
	core.HubURL, core.Token = address, token
	if selfID != "" {
		core.NodeID = selfID
	}
	return cmp.Or(name, status.HubName), nil
}

func fetchConnectionStatus(ctx context.Context, api *client.API, mode host.Mode, workerOnly bool) (hub.Status, string, error) {
	if mode != host.Worker && !workerOnly {
		status, err := api.FetchStatus(ctx)
		return status, "", err
	}
	var status hub.Status
	var statusErr error
	if !workerOnly {
		status, statusErr = api.FetchStatus(ctx)
		if !authFailed(statusErr) {
			return status, "", statusErr
		}
	}
	self, err := api.FetchWorkerSelf(ctx)
	if err != nil {
		if denied, ok := errors.AsType[*client.HTTPError](err); ok && denied.Status == http.StatusNotFound && statusErr != nil {
			err = statusErr
		}
		return hub.Status{}, "", err
	}
	if self.NodeID == "" {
		if workerOnly {
			return hub.Status{}, "", errors.New("主机未返回本机设备标识")
		}
		status, err := api.FetchStatus(ctx)
		return status, "", err
	}
	status = hub.Status{HubName: self.HubName, GlobalPaused: self.GlobalPaused}
	if self.Node != nil && self.Node.NodeID == self.NodeID {
		status.Nodes = []protocol.NodeInfo{*self.Node}
	}
	return status, self.NodeID, nil
}

func (s *AppStore) reconfigure(core config.Config, prefs host.DesktopConfig, name string, save bool) error {
	s.mu.Lock()
	s.stopStreamsLocked()
	s.mu.Unlock()
	old := s.Snapshot()
	oldCore := s.core
	if s.runtime != nil {
		if old.Prefs.Mode == host.Host && old.Runtime.HubRunning && !old.Runtime.ExternalHub && !old.LastSuccess.IsZero() {
			oldCore.GlobalPaused = old.Paused
			if prefs.Mode == host.Host {
				core.GlobalPaused = old.Paused
			}
		}
		s.runtime.StopLocalServices()
	}
	runtime, api, err := s.start(core, prefs)
	if err == nil {
		core = runtime.Config()
		if save {
			err = s.verifyRuntime(core, prefs, api)
			if err == nil {
				err = s.paths.Save(core, prefs)
			}
		}
	}
	if err == nil {
		s.core = core
		s.publish(core, prefs, runtime, api, name)
		return nil
	}
	if runtime != nil {
		runtime.StopLocalServices()
	}
	if old.Prefs.Onboarded {
		restored, previous, restoreErr := s.start(oldCore, old.Prefs)
		if restoreErr == nil {
			s.core = restored.Config()
			s.publish(s.core, old.Prefs, restored, previous, old.HubName)
		} else {
			s.publish(oldCore, old.Prefs, nil, nil, old.HubName)
			err = errors.Join(err, fmt.Errorf("恢复原服务失败：%w", restoreErr))
		}
	}
	return err
}

func (s *AppStore) verifyRuntime(core config.Config, prefs host.DesktopConfig, api *client.API) error {
	ctx, cancel := context.WithTimeout(s.ctx, 8*time.Second)
	defer cancel()
	timer := time.NewTicker(150 * time.Millisecond)
	defer timer.Stop()
	workerOnly := false
	for {
		status, selfID, err := fetchConnectionStatus(ctx, api, prefs.Mode, workerOnly)
		workerOnly = selfID != ""
		if err != nil && ctx.Err() == nil {
			return err
		}
		if prefs.Mode == host.Control || !prefs.LocalWorker {
			return err
		}
		for _, node := range status.Registrations() {
			if node.NodeID == core.NodeID && node.Online && node.Name == core.NodeName {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("本机执行未能注册到主机，请检查连接和设备配置后重试")
		case <-timer.C:
		}
	}
}

func (s *AppStore) Reset() {
	s.run(func() error {
		prefs := s.Snapshot().Prefs
		prefs.Onboarded = false
		if err := s.paths.SaveDesktop(prefs); err != nil {
			return err
		}
		if s.runtime != nil {
			s.runtime.StopLocalServices()
		}
		s.claimed = claimedPair{}
		s.publish(s.core, prefs, nil, nil, "")
		return nil
	})
}

func (s *AppStore) RestartLocal() {
	s.restartLocal()
}

func (s *AppStore) restartLocal() bool {
	return s.tryRun(func() error {
		snap := s.Snapshot()
		if snap.Runtime.ExternalHub && s.runtime != nil {
			return s.runtime.AttachExternalHub(s.ctx, s.core.HubURL, s.core.Token, s.core.NodeName, s.core.ListenAddr, snap.Prefs.LocalWorker)
		}
		if snap.Prefs.Mode == host.Worker && snap.Prefs.LocalWorker && s.runtime != nil {
			return s.runtime.RestartWorker(s.ctx)
		}
		return s.reconfigure(s.core, snap.Prefs, snap.HubName, false)
	})
}

func (s *AppStore) SetLocalWorkerEnabled(enabled bool) {
	s.setLocalWorkerEnabled(enabled)
}

func (s *AppStore) setLocalWorkerEnabled(enabled bool) bool {
	return s.tryRun(func() error {
		snap := s.Snapshot()
		prefs := snap.Prefs
		prefs.LocalWorker = enabled
		if s.runtime == nil {
			return errors.New("请先启动本机服务")
		}
		if err := s.runtime.SetLocalWorkerEnabled(s.ctx, enabled); err != nil {
			return err
		}
		if err := s.paths.SaveDesktop(prefs); err != nil {
			return errors.Join(err, s.runtime.SetLocalWorkerEnabled(s.ctx, snap.Prefs.LocalWorker))
		}
		health := s.runtime.LocalHealth()
		s.mu.Lock()
		s.snap.Prefs, s.snap.Runtime = s.preservePendingTheme(prefs), health
		s.mu.Unlock()
		return nil
	})
}

func (s *AppStore) SetPause(nodeID string, paused bool) {
	s.run(func() error {
		if s.api == nil {
			return errors.New("请先连接主机")
		}
		return s.api.SetPause(s.ctx, nodeID, paused)
	})
}

func (s *AppStore) CancelJob(id string) {
	s.run(func() error {
		if s.api == nil {
			return errors.New("请先连接主机")
		}
		job, err := s.api.CancelJob(s.ctx, id)
		if err == nil {
			s.mu.Lock()
			s.applyCancelledJobsLocked([]protocol.JobRecord{job})
			s.mu.Unlock()
		}
		return err
	})
}

func (s *AppStore) CreatePair() {
	s.CreatePairWithScope("")
}

func (s *AppStore) Maintenance(id, action string) {
	s.run(func() error {
		if s.api == nil {
			return errors.New("请先连接主机")
		}
		return s.api.Maintenance(s.ctx, id, action)
	})
}

func (s *AppStore) UpdateDeviceGroup(change hub.DeviceGroupRequest) {
	s.run(func() error {
		if s.api == nil {
			return errors.New("请先连接主机")
		}
		return s.api.UpdateDeviceGroup(s.ctx, change)
	})
}
func (s *AppStore) CreateInvite(address, scope, target string) {
	s.run(func() error {
		if s.api == nil {
			return errors.New("请先连接主机")
		}
		s.mu.Lock()
		s.snap.Invite = hub.InviteResult{}
		s.changedLocked()
		s.mu.Unlock()
		result, err := s.api.Invite(s.ctx, address, scope, target)
		if err != nil {
			return err
		}
		s.logs.remember(result.Link)
		s.mu.Lock()
		s.snap.Invite = result
		s.mu.Unlock()
		return nil
	})
}

func (s *AppStore) CreatePairWithScope(scope string) {
	s.run(func() error {
		if s.api == nil {
			return errors.New("请先连接主机")
		}
		s.mu.Lock()
		s.snap.Pair = hub.PairCode{}
		s.changedLocked()
		s.mu.Unlock()
		pair, err := s.api.CreatePairCodeWithScope(s.ctx, scope)
		if err == nil && scope == hub.PairScopeWorker && pair.Scope != scope {
			return errors.New("主机版本不支持副机配对码，请先升级主机")
		}
		if err == nil {
			s.logs.remember(pair.Code)
			s.mu.Lock()
			s.snap.Pair = pair
			s.mu.Unlock()
		}
		return err
	})
}

func (s *AppStore) Discover() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return
	}
	s.stopDiscoveryLocked()
	version := s.discoveryRevision
	ctx, cancel := context.WithCancel(s.ctx)
	s.cancelDiscovery = cancel
	s.snap.Discovering, s.snap.DiscoveryError = true, ""
	s.snap.Discovered = nil
	s.changedLocked()
	s.wg.Go(func() {
		defer cancel()
		items, err := client.DiscoverLAN(ctx, 2*time.Second)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.discoveryRevision != version || s.closing {
			return
		}
		s.snap.Discovering = false
		s.snap.Discovered = items
		if err != nil {
			s.snap.DiscoveryError = "局域网查找失败，可重新查找或手动填写主机地址"
		}
		s.changedLocked()
	})
}

func (s *AppStore) StopDiscovery() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopDiscoveryLocked()
	s.changedLocked()
}

func (s *AppStore) stopDiscoveryLocked() {
	s.discoveryRevision++
	if s.cancelDiscovery != nil {
		s.cancelDiscovery()
		s.cancelDiscovery = nil
	}
	s.snap.Discovering = false
}

func (s *AppStore) JobPage(offset int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	offset = max(0, offset)
	if offset == s.snap.JobsOffset {
		return
	}
	filter := s.snap.JobFilter
	filter.Offset = offset
	s.setJobFilterLocked(filter)
}

func (s *AppStore) pollInterval() time.Duration {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.windowVisible {
		if s.snap.SSEConnected {
			return 30 * time.Second
		}
		return visiblePollInterval
	}
	if s.snap.SSEConnected {
		return 60 * time.Second
	}
	return hiddenPollInterval
}

func (s *AppStore) pollLoop(poll func()) {
	ticker := time.NewTicker(s.pollInterval())
	defer ticker.Stop()
	var debounce <-chan time.Time
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.streams.cadence:
			ticker.Reset(s.pollInterval())
			continue
		case <-s.streams.events:
			if debounce == nil {
				debounce = time.After(75 * time.Millisecond)
			}
			continue
		case <-debounce:
			debounce = nil
			s.pollEvents()
			continue
		case <-s.visibilityChanged:
			ticker.Reset(s.pollInterval())
			s.mu.RLock()
			visible := s.windowVisible
			s.mu.RUnlock()
			if !visible {
				continue
			}
			// 恢复显示时，已有刷新请求可合并到这一轮。
			select {
			case <-s.wake:
			default:
			}
		case <-s.wake:
		case <-ticker.C:
		}
		poll()
	}
}

func (s *AppStore) poll() {
	s.mu.Lock()
	api, runtime, revision, filter := s.api, s.runtime, s.responseRevision, s.snap.JobFilter
	if api == nil || s.snap.Busy || s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.cancelPoll = cancel
	id, selected := s.snap.SelectedJobID, s.snap.SelectedJob
	sessionMode, sessionFilter := s.snap.TaskViewMode == TaskViewSessions, s.snap.SessionFilter
	workflowMode := s.snap.TaskViewMode == TaskViewWorkflows
	sessionID, session := s.snap.SelectedSessionID, s.snap.SelectedSession
	sshRevision := s.sshRevision
	mode, workerOnly := s.snap.Prefs.Mode, s.snap.WorkerOnly
	hidden, interest := !s.windowVisible && s.visibilitySet, s.viewInterest
	s.mu.Unlock()
	defer cancel()
	var status hub.Status
	var err, jobsErr, selectionErr error
	if mode == host.Worker || workerOnly {
		var selfID string
		status, selfID, err = fetchConnectionStatus(ctx, api, mode, workerOnly)
		if selfID != "" || err != nil {
			var health host.LocalRuntimeStatus
			if runtime != nil {
				health = runtime.LocalHealth()
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if revision != s.responseRevision || s.closing {
				return
			}
			if selfID != "" && !s.snap.WorkerOnly {
				s.snap.WorkerOnly = true
				s.snap.Jobs, s.snap.Sessions, s.snap.SSHHosts = nil, nil, nil
				s.snap.JobsTotal, s.snap.SessionsTotal = 0, 0
				s.snap.JobsError, s.snap.SessionsError = "", ""
				s.snap.Pair = hub.PairCode{}
				s.clearNodeConfigLocked()
				s.stopStreamsLocked()
				s.snap.ClusterFeatures = ClusterFeatures{}
				s.snap.Submitting, s.snap.Submission = false, Submission{}
				if s.snap.TaskViewMode == TaskViewWorkflows {
					s.snap.TaskViewMode = TaskViewSessions
				}
				s.selectSessionLocked("")
			}
			if !s.applyStatusLocked(status, err, health) && s.snap.WorkerOnly {
				s.snap.Nodes = nil
			}
			s.changedLocked()
			return
		}
	}
	if hidden {
		if mode != host.Worker {
			status, err = api.FetchStatus(ctx)
		}
		var health host.LocalRuntimeStatus
		if runtime != nil {
			health = runtime.LocalHealth()
		}
		s.mu.Lock()
		if revision == s.responseRevision && !s.closing {
			if s.applyStatusLocked(status, err, health) {
				s.snap.WorkerOnly = false
			}
			s.changedLocked()
		}
		s.mu.Unlock()
		if err == nil {
			s.pollAdmin(ctx, api, revision, topicWatchdog)
		}
		return
	}
	fetchSSH := !interest.Explicit || interest.OnDevices || interest.SSHOpen
	fetchList := !interest.Explicit || interest.OnJobs
	fetchSelectedJob := !workflowMode && (!sessionMode || sessionID == "") && id != "" && (selected == nil || !selected.Terminal())
	adminTopics := topicAdmin
	if interest.Explicit {
		adminTopics = topicWatchdog
		if interest.OnJobs {
			adminTopics |= topicWorkflows
		}
		if interest.RouterOpen {
			adminTopics |= topicRouter
		}
	}
	var page client.JobPage
	var selection *protocol.JobRecord
	var sessions client.SessionPage
	var sessionsErr, sessionErr error
	var detail *protocol.SessionDetail
	fetchSession := func() {
		var result protocol.SessionDetail
		result, sessionErr = api.GetSession(ctx, sessionID)
		if sessionErr == nil {
			detail = &result
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		if mode != host.Worker {
			status, err = api.FetchStatus(ctx)
		}
		if err == nil && fetchSSH {
			s.pollSSHHosts(ctx, api, revision, sshRevision)
		}
	})
	if fetchList && sessionMode {
		wg.Go(func() { sessions, sessionsErr = api.FetchSessions(ctx, sessionFilter) })
	} else if fetchList && !workflowMode {
		wg.Go(func() { page, jobsErr = api.FetchJobs(ctx, filter) })
	}
	fetchSessionNow := fetchList && sessionMode && sessionID != "" && (session == nil || !sessionTerminal(session.Status))
	if fetchSessionNow {
		wg.Go(fetchSession)
	}
	if fetchSelectedJob {
		wg.Go(func() {
			job, err := api.GetJob(ctx, id)
			if err == nil {
				selection = &job
			}
			selectionErr = err
		})
	}
	wg.Wait()
	if fetchList && sessionMode && sessionID != "" && !fetchSessionNow && ctx.Err() == nil &&
		sessionNeedsRefresh(session.SessionSummary, sessions.Items) {
		fetchSession()
	}
	var health host.LocalRuntimeStatus
	if runtime != nil {
		health = runtime.LocalHealth()
	}
	if fetchList && sessionMode {
		s.applySessionPoll(revision, status, err, sessions, sessionsErr, health, sessionID, detail, sessionErr, id, selection, selectionErr)
	} else if fetchList && !workflowMode {
		s.applyPollResult(revision, status, err, page, jobsErr, health, id, selection, selectionErr)
	} else {
		s.mu.Lock()
		if revision == s.responseRevision && !s.closing {
			if s.applyStatusLocked(status, err, health) {
				s.snap.WorkerOnly = false
			}
			if fetchSelectedJob && err == nil {
				s.applyJobSelectionLocked(id, selection, selectionErr)
			}
			s.changedLocked()
		}
		s.mu.Unlock()
	}
	if err == nil {
		s.pollAdmin(ctx, api, revision, adminTopics)
	}
}

func (s *AppStore) applyPoll(revision uint64, status hub.Status, err error, page client.JobPage, jobsErr error, health host.LocalRuntimeStatus) {
	s.applyPollResult(revision, status, err, page, jobsErr, health, "", nil, nil)
}

func (s *AppStore) applyPollResult(revision uint64, status hub.Status, err error, page client.JobPage, jobsErr error, health host.LocalRuntimeStatus,
	id string, selected *protocol.JobRecord, selectionErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if revision != s.responseRevision || s.closing {
		return
	}
	s.applyJobSelectionLocked(id, selected, selectionErr)
	if s.applyStatusLocked(status, err, health) {
		s.snap.WorkerOnly = false
		s.applyJobPageLocked(page, jobsErr)
	}
	s.changedLocked()
}

func (s *AppStore) applyJobPageLocked(page client.JobPage, jobsErr error) {
	if jobsErr != nil {
		s.snap.JobsError = jobsErr.Error()
	} else {
		s.snap.JobsError = ""
		s.snap.JobsTotal = page.Total
		s.snap.Jobs = make([]Job, 0, len(page.Items))
		for _, job := range page.Items {
			s.snap.Jobs = append(s.snap.Jobs, Job{
				ID: job.JobID, NodeID: job.NodeID, Kind: job.Request.Kind, Status: job.Status, ExitCode: job.ExitCode,
				FailureKind: job.FailureKind, DeliveryPath: job.DeliveryPath, DeliveryRegion: job.DeliveryRegion,
				Agent: job.Agent, Model: job.Model,
				Command: job.Request.Command, CommandSummary: JobCommandSummary(job),
				CreatedAt: job.CreatedAt, Terminal: job.Terminal(),
			})
		}
	}
}

func (s *AppStore) applyJobSelectionLocked(id string, selected *protocol.JobRecord, selectionErr error) {
	if id != "" && id == s.snap.SelectedJobID {
		if selected != nil && newerJob(s.snap.SelectedJob, selected) {
			s.snap.SelectedJob, s.snap.SelectedJobError = selected, ""
		} else if selectionErr != nil {
			s.snap.SelectedJobError = selectionErr.Error()
		}
	}
}

func (s *AppStore) applyStatusLocked(status hub.Status, err error, health host.LocalRuntimeStatus) bool {
	s.snap.Runtime = health
	if err != nil {
		if s.logger != nil && s.snap.ConnectionError != err.Error() {
			s.logger.Print(err)
		}
		s.snap.Connection, s.snap.ConnectionError = Disconnected, err.Error()
		s.snap.AuthFailed = s.snap.AuthFailed || authFailed(err)
		return false
	}
	s.snap.Connection, s.snap.ConnectionError = Connected, ""
	s.snap.AuthFailed = false
	s.snap.LastSuccess = time.Now()
	if status.HubName != "" {
		s.snap.HubName = status.HubName
	}
	s.snap.Paused, s.snap.SavedBytes = status.GlobalPaused, status.Stats.TotalSavedBytes
	s.snap.Access, s.snap.GlobalDrain, s.snap.Drained = status.Access, status.GlobalDrain, status.Drained
	s.snap.BridgeReady = status.BridgeReady
	s.snap.ConnectionPath = status.ConnectionPath
	s.snap.Regions = status.BridgeRegions
	if status.HubPin != "" {
		s.snap.HubPin = status.HubPin
	}
	s.snap.ReturnedBytes = status.Stats.TotalReturnedBytes
	s.snap.Nodes = make([]Node, 0, len(status.Nodes))
	for _, node := range status.Nodes {
		primary := nodeFromInfo(node)
		group := status.DeviceGroups[node.NodeID]
		if status.DeviceGroups != nil || node.DeviceFingerprint != "" {
			primary.Group = RegistrationGroup{PrimaryID: node.NodeID, Revision: group.Revision, Candidates: group.Candidates, Confirmed: group.Confirmed}
		}
		s.snap.Nodes = append(s.snap.Nodes, primary)
		for _, member := range group.Aliases {
			alias := nodeFromInfo(member)
			alias.Group.PrimaryID = node.NodeID
			s.snap.Nodes = append(s.snap.Nodes, alias)
		}
	}
	return true
}

func authFailed(err error) bool {
	var denied *client.HTTPError
	return errors.As(err, &denied) && (denied.Status == http.StatusUnauthorized || denied.Status == http.StatusForbidden)
}

func (s AppSnapshot) LocalNode() (Node, bool) {
	for _, node := range s.Nodes {
		if node.ID == s.Runtime.NodeID && s.Runtime.WorkerRunning {
			return node, true
		}
	}
	return Node{}, false
}

func (s AppSnapshot) OnlineAndRunning() (online, running int) {
	for _, node := range s.Nodes {
		if node.Online {
			if node.Group.PrimaryID == "" || node.Group.PrimaryID == node.ID {
				online++
			}
			running += node.Metrics.ActiveJobs
		}
	}
	return online, running
}
