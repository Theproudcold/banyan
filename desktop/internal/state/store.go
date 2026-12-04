package state

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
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
	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/protocol"
	"banyan/internal/sshconn"
	"banyan/internal/sshhost"
)

const JobsPerPage = 30
const SessionsPerPage = 30

const (
	TaskViewSessions = "sessions"
	TaskViewJobs     = "jobs"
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
	ID, NodeID, Kind, Status, Command string
	Agent, Model                      string
	CommandSummary                    string
	CreatedAt                         time.Time
	Terminal                          bool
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
	ID, Name, OS, Arch, Role string
	RemoteAddr               string
	Online, Paused           bool
	Metrics                  protocol.NodeMetrics
	Plugins                  []string
	Capabilities             []string
	Agents                   []protocol.AgentStatus
	Devices                  *protocol.DeviceCapabilities
	CapabilityRev            uint64
}

func nodeFromInfo(node protocol.NodeInfo) Node {
	entry := Node{ID: node.NodeID, Name: node.Name, OS: node.OS, Arch: node.Arch, Role: node.Role,
		RemoteAddr: node.RemoteAddr, Online: node.Online, Paused: node.Paused, Metrics: node.Metrics,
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
	Revision                         uint64
	Ready, LoadFailed, Busy          bool
	Prefs                            host.DesktopConfig
	NodeName, ListenAddr             string
	Connection                       Connection
	HubURL, HubName, ConnectionError string
	AuthFailed                       bool
	LastSuccess                      time.Time
	Runtime                          host.LocalRuntimeStatus
	Nodes                            []Node
	RefreshingNodes                  map[string]bool
	Paused                           bool
	SavedBytes, ReturnedBytes        uint64
	TaskViewMode                     string
	Sessions                         []protocol.SessionSummary
	SessionsOffset, SessionsTotal    int
	SessionsError                    string
	SessionFilter                    client.SessionFilter
	SelectedSessionID                string
	SelectedSession                  *protocol.SessionDetail
	SelectedSessionError             string
	Jobs                             []Job
	JobsOffset, JobsTotal            int
	JobsError                        string
	Plugins                          []host.PluginState
	JobFilter                        client.JobFilter
	SelectedJob                      *protocol.JobRecord
	SelectedJobID, SelectedJobError  string
	Submitting                       bool
	Submission                       Submission
	Log, Diff                        TextArtifact
	Image                            ImageArtifact
	Doctor                           host.DoctorReport
	DoctorBusy                       bool
	MCP                              map[host.MCPClient]MCPState
	MCPChannel                       MCPChannelState
	Settings                         host.CoreSettings
	HubTest                          Notice
	Discovering                      bool
	Discovered                       []hub.DiscoveredHub
	DiscoveryError                   string
	Pair                             hub.PairCode
	SSHHosts                         []sshhost.HostView
	SSHSettings                      sshhost.Settings
	SSHConfigEntries                 []sshconn.SSHConfigEntry
	SSHConfigError                   string
	SSHBusy, SSHTestBusy             bool
	SSHTestResult                    *sshhost.TestResult
	SSHTestError                     string
	Notice                           Notice
}

type ConnectionInput struct {
	Mode                                       host.Mode
	NodeName, ListenAddr, Address, Code, Token string
	LocalWorker, UseSaved                      bool
}

type AppStore struct {
	mu   sync.RWMutex
	snap AppSnapshot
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
	pendingWindow     *host.WindowBounds
	pendingTheme      bool
	api               *client.API
	sessionRevision   uint64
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

	// configMu 串行处理窗口偏好写入与其他配置操作。
	configMu sync.Mutex
	paths    host.Paths
	core     config.Config
	runtime  *host.Runtime
	logger   *log.Logger
	logs     diagnosticLog
	claimed  struct{ address, code, token, name string }
}

func New(paths host.Paths, logger *log.Logger) *AppStore {
	if logger == nil {
		logger = log.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &AppStore{paths: paths, ctx: ctx, cancel: cancel, windowVisible: true,
		snap:    AppSnapshot{TaskViewMode: TaskViewSessions, SessionFilter: client.SessionFilter{Limit: SessionsPerPage}},
		changes: make(chan struct{}, 1), wake: make(chan struct{}, 1), visibilityChanged: make(chan struct{}, 1)}
	s.logs.remember(os.Getenv("BANYAN_TOKEN"))
	s.logger = log.New(diagnosticWriter{&s.logs, logger}, "", 0)
	s.run(s.load)
	s.wg.Go(func() { s.pollLoop(s.poll) })
	return s
}

func (s *AppStore) Changes() <-chan struct{} { return s.changes }

func (s *AppStore) Snapshot() AppSnapshot {
	s.mu.RLock()
	snap := s.snap
	s.mu.RUnlock()
	snap.Runtime.Addresses = copySlice(snap.Runtime.Addresses)
	snap.Nodes = copySlice(snap.Nodes)
	for i, node := range snap.Nodes {
		node.Plugins = copySlice(node.Plugins)
		node.Capabilities = copySlice(node.Capabilities)
		node.Agents = cloneAgentStatuses(node.Agents)
		if node.Devices != nil {
			devices := *node.Devices
			devices.GPUs = copySlice(devices.GPUs)
			node.Devices = &devices
		}
		snap.Nodes[i] = node
	}
	snap.RefreshingNodes = maps.Clone(snap.RefreshingNodes)
	snap.Jobs = copySlice(snap.Jobs)
	snap.Plugins = copySlice(snap.Plugins)
	for i := range snap.Plugins {
		snap.Plugins[i].Tools = copySlice(snap.Plugins[i].Tools)
	}
	s.clonePhase2(&snap)
	snap.Discovered = copySlice(snap.Discovered)
	cloneSSH(&snap)
	return snap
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
	if s.closing || s.windowVisible == visible {
		return
	}
	s.windowVisible = visible
	select {
	case s.visibilityChanged <- struct{}{}:
	default:
	}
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
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.snap.Busy {
		return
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
		s.mu.Unlock()
		s.refresh()
	})
}

func (s *AppStore) Close() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closing = true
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
		if prefs.Mode == host.Host && (active.HubURL != core.HubURL || active.Token != core.Token) {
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
		address := s.probeHub(cfg.Token, cfg.HubURL, host.LoopbackHubURL(cfg.ListenAddr))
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
			yield(cfg, "")
		}
	}
}

func (s *AppStore) probeHub(token string, addresses ...string) string {
	seen := make(map[string]bool, len(addresses))
	for _, address := range addresses {
		api, err := client.New(address, token)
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

func (s *AppStore) findExistingHubOnAddr(listenAddr string, cores ...*config.Config) (config.Config, string, bool) {
	loopback := host.LoopbackHubURL(listenAddr)
	if !host.IsLocalHubURL(loopback) {
		return config.Config{}, "", false
	}
	port := hubURLPort(loopback)
	probe := func(cfg config.Config) string {
		if api, err := client.New(cfg.HubURL, ""); err == nil && host.IsLocalHubURL(api.Address()) && hubURLPort(api.Address()) == port {
			return s.probeHub(cfg.Token, api.Address(), loopback)
		}
		return s.probeHub(cfg.Token, loopback)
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
	runtime := host.NewRuntime(core, s.logger)
	var api *client.API
	var err error
	if prefs.Mode != host.Host {
		api, err = client.New(core.HubURL, core.Token)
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
		api, err = client.New(current.HubURL, current.Token)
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
	s.api, s.runtime = api, runtime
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
		Revision: s.snap.Revision, Ready: true, Busy: s.snap.Busy, Prefs: s.preservePendingTheme(prefs),
		NodeName: core.NodeName, ListenAddr: core.ListenAddr,
		Connection: connection, HubURL: core.HubURL, HubName: hubName,
		Runtime: health, Plugins: host.ListLocalPlugins(core), Settings: host.SettingsFrom(core),
		JobFilter:    client.JobFilter{Limit: JobsPerPage},
		TaskViewMode: s.snap.TaskViewMode, SessionFilter: client.SessionFilter{Limit: SessionsPerPage},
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
			core.ListenAddr = cmp.Or(strings.TrimSpace(input.ListenAddr), core.ListenAddr)
			if prefs.Mode != "" && prefs.Mode != host.Host {
				core.Token = ""
			}
		} else {
			var err error
			core.HubURL, core.Token, hubName, err = s.verify(input)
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
		s.claimed.address, s.claimed.code, s.claimed.token, s.claimed.name = "", "", "", ""
		return nil
	})
}

func (s *AppStore) startExternalHub(core config.Config, prefs host.DesktopConfig) (*host.Runtime, *client.API, error) {
	s.logs.rememberConfig(core)
	api, err := client.New(core.HubURL, core.Token)
	if err != nil {
		return nil, nil, err
	}
	runtime := host.NewRuntime(core, s.logger)
	if err := runtime.AttachExternalHub(s.ctx, core.HubURL, core.Token, core.NodeName, core.ListenAddr, prefs.LocalWorker); err != nil {
		return nil, nil, err
	}
	return runtime, api, nil
}

func (s *AppStore) attachExistingHub(core config.Config, prefs host.DesktopConfig, portErr *host.PortInUseError) (*host.Runtime, *client.API, error) {
	if found, address, ok := s.findExistingHubOnAddr(core.ListenAddr, &core, &s.core); ok {
		core.HubURL, core.Token = address, found.Token
		return s.startExternalHub(core, prefs)
	}
	ctx, cancel := context.WithTimeout(s.ctx, hubProbeTimeout)
	defer cancel()
	if address := host.LoopbackHubURL(core.ListenAddr); host.IsLocalHubURL(address) && client.IsBanyanHub(ctx, address) {
		return nil, nil, fmt.Errorf("端口 %d 上已有运行中的 Banyan 主机，但未找到有效凭据。请检查本机 Banyan 配置，或使用配对码连接", portErr.Port)
	}
	return nil, nil, portErr
}

func (s *AppStore) verify(input ConnectionInput) (address, token, name string, err error) {
	api, err := client.New(input.Address, "")
	if err != nil {
		return "", "", "", err
	}
	address = api.Address()
	code := strings.TrimSpace(input.Code)
	token = strings.TrimSpace(input.Token)
	s.logs.remember(code, token)
	switch {
	case code != "":
		if s.claimed.address == address && s.claimed.code == code {
			token, name = s.claimed.token, s.claimed.name
		} else {
			claim, err := api.ClaimPairCode(s.ctx, code)
			if err != nil {
				return "", "", "", err
			}
			token, name = claim.Token, claim.HubName
			s.logs.remember(token)
			s.claimed.address, s.claimed.code, s.claimed.token, s.claimed.name = address, code, token, name
		}
	case token == "" && input.UseSaved:
		previous, err := client.New(s.core.HubURL, "")
		if err == nil && address == previous.Address() {
			token = s.core.Token
		}
	}
	if token == "" {
		return "", "", "", errors.New("请输入 6 位配对码或 Token")
	}
	api, err = client.New(address, token)
	if err != nil {
		return "", "", "", err
	}
	_, err = api.FetchStatus(s.ctx)
	var denied *client.HTTPError
	if errors.As(err, &denied) && denied.Status == 401 && s.claimed.token == token {
		s.claimed.address, s.claimed.code, s.claimed.token, s.claimed.name = "", "", "", ""
	}
	return address, token, name, err
}

func (s *AppStore) reconfigure(core config.Config, prefs host.DesktopConfig, name string, save bool) error {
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
	for {
		status, err := api.FetchStatus(ctx)
		if err != nil && ctx.Err() == nil {
			return err
		}
		if prefs.Mode == host.Control || !prefs.LocalWorker {
			return err
		}
		for _, node := range status.Nodes {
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
		s.claimed.address, s.claimed.code, s.claimed.token, s.claimed.name = "", "", "", ""
		s.publish(s.core, prefs, nil, nil, "")
		return nil
	})
}

func (s *AppStore) RestartLocal() {
	s.run(func() error {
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
	s.run(func() error {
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
	s.run(func() error {
		if s.api == nil {
			return errors.New("请先连接主机")
		}
		s.mu.Lock()
		s.snap.Pair = hub.PairCode{}
		s.changedLocked()
		s.mu.Unlock()
		pair, err := s.api.CreatePairCode(s.ctx)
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
		return visiblePollInterval
	}
	return hiddenPollInterval
}

func (s *AppStore) pollLoop(poll func()) {
	ticker := time.NewTicker(s.pollInterval())
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.visibilityChanged:
			interval := s.pollInterval()
			ticker.Reset(interval)
			if interval == hiddenPollInterval {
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
	sessionID, session := s.snap.SelectedSessionID, s.snap.SelectedSession
	sshRevision := s.sshRevision
	s.mu.Unlock()
	defer cancel()
	var status hub.Status
	var err, jobsErr, selectionErr error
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
		status, err = api.FetchStatus(ctx)
		if err == nil {
			s.pollSSHHosts(ctx, api, revision, sshRevision)
		}
	})
	if sessionMode {
		wg.Go(func() { sessions, sessionsErr = api.FetchSessions(ctx, sessionFilter) })
	} else {
		wg.Go(func() { page, jobsErr = api.FetchJobs(ctx, filter) })
	}
	fetchSessionNow := sessionMode && sessionID != "" && (session == nil || !sessionTerminal(session.Status))
	if fetchSessionNow {
		wg.Go(fetchSession)
	}
	if (!sessionMode || sessionID == "") && id != "" && (selected == nil || !selected.Terminal()) {
		wg.Go(func() {
			job, err := api.GetJob(ctx, id)
			if err == nil {
				selection = &job
			}
			selectionErr = err
		})
	}
	wg.Wait()
	if sessionMode && sessionID != "" && !fetchSessionNow && ctx.Err() == nil &&
		sessionNeedsRefresh(session.SessionSummary, sessions.Items) {
		fetchSession()
	}
	var health host.LocalRuntimeStatus
	if runtime != nil {
		health = runtime.LocalHealth()
	}
	if sessionMode {
		s.applySessionPoll(revision, status, err, sessions, sessionsErr, health, sessionID, detail, sessionErr, id, selection, selectionErr)
	} else {
		s.applyPollResult(revision, status, err, page, jobsErr, health, id, selection, selectionErr)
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
		if jobsErr != nil {
			s.snap.JobsError = jobsErr.Error()
		} else {
			s.snap.JobsError = ""
			s.snap.JobsTotal = page.Total
			s.snap.Jobs = make([]Job, 0, len(page.Items))
			for _, job := range page.Items {
				s.snap.Jobs = append(s.snap.Jobs, Job{
					ID: job.JobID, NodeID: job.NodeID, Kind: job.Request.Kind, Status: job.Status,
					Agent: job.Agent, Model: job.Model,
					Command: job.Request.Command, CommandSummary: JobCommandSummary(job),
					CreatedAt: job.CreatedAt, Terminal: job.Terminal(),
				})
			}
		}
	}
	s.changedLocked()
}

func (s *AppStore) applyJobSelectionLocked(id string, selected *protocol.JobRecord, selectionErr error) {
	if id != "" && id == s.snap.SelectedJobID {
		if selected != nil {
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
	s.snap.ReturnedBytes = status.Stats.TotalReturnedBytes
	s.snap.Nodes = make([]Node, 0, len(status.Nodes))
	for _, node := range status.Nodes {
		s.snap.Nodes = append(s.snap.Nodes, nodeFromInfo(node))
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
			online++
			running += node.Metrics.ActiveJobs
		}
	}
	return online, running
}
