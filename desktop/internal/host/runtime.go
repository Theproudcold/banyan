package host

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/metrics"
	"banyan/internal/tlsutil"
	"banyan/internal/worker"
)

type PortInUseError struct {
	Port int
	Addr string
}

func (e *PortInUseError) Error() string {
	return fmt.Sprintf("端口 %d 已被占用，请关闭占用端口的程序或更换端口", e.Port)
}

type LocalRuntimeStatus struct {
	Mode                      Mode
	NodeID, NodeName          string
	HubRunning, WorkerRunning bool
	ExternalHub               bool
	ListenAddr, HubURL        string
	DesktopOK                 bool
	DesktopWarning            string
	Connection                worker.ConnectionStatus
	Addresses                 []string
}

type Runtime struct {
	mu         sync.Mutex
	cfg        config.Config
	status     LocalRuntimeStatus
	server     *http.Server
	mesh       *hub.Hub
	discovery  *hub.DiscoveryResponder
	httpDone   chan struct{}
	stopWorker context.CancelFunc
	workerDone chan struct{}
	executor   *worker.Worker
	collector  metrics.Collector
	logger     *log.Logger

	workerConfigLock sync.Locker
	saveWorkerConfig func(config.Config) error
	onWorkerConfig   func(config.Config)
	management       hub.Option
}

func NewRuntime(cfg config.Config, logger *log.Logger) *Runtime {
	if logger == nil {
		logger = log.Default()
	}
	cfg.Offload = cloneOffload(cfg.Offload)
	return &Runtime{cfg: cfg, logger: logger}
}

// SetWorkerConfigHooks installs persistence for subsequently launched workers.
// configLock, when supplied, covers both callbacks and precedes the runtime lock.
// onApplied runs after the runtime lock is released.
func (r *Runtime) SetWorkerConfigHooks(configLock sync.Locker, save func(config.Config) error, onApplied func(config.Config)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.workerConfigLock, r.saveWorkerConfig, r.onWorkerConfig = configLock, save, onApplied
}

func (r *Runtime) StartAsHub(ctx context.Context, nodeName, listenAddr string, enableLocalWorker bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopLocked()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := tlsutil.ValidateServerPair(r.cfg.TLSCert, r.cfg.TLSKey); err != nil {
		return err
	}
	scheme := "http"
	var tlsConfig *tls.Config
	if r.cfg.TLSCert != "" {
		cert, err := tls.LoadX509KeyPair(r.cfg.TLSCert, r.cfg.TLSKey)
		if err != nil {
			return fmt.Errorf("无法加载主机 TLS 证书和私钥：%w", err)
		}
		tlsConfig = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
		scheme = "https"
	}
	listenAddr = strings.TrimSpace(listenAddr)
	listenHost, _, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return errors.New("监听地址需要包含端口，例如 0.0.0.0:7788")
	}
	addr, err := net.ResolveTCPAddr("tcp", listenAddr)
	if err != nil {
		return errors.New("监听地址无效，例如 0.0.0.0:7788")
	}
	listener, err := net.ListenTCP("tcp", addr)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) || errors.Is(err, syscall.Errno(10048)) {
			return &PortInUseError{Port: addr.Port, Addr: listenAddr}
		}
		return fmt.Errorf("无法监听地址 %s，请检查本机网络和端口权限：%w", listenAddr, err)
	}
	bound := listener.Addr().(*net.TCPAddr)
	r.cfg.NodeName, r.cfg.ListenAddr = nodeName, listenAddr
	if r.cfg.Token == "" {
		r.cfg.Token = config.GenerateToken()
	}
	ip := bound.IP.String()
	if bound.IP.IsUnspecified() {
		ip = "127.0.0.1"
		if addr.IP != nil && addr.IP.To4() == nil && bound.IP.To4() == nil {
			ip = "::1"
		}
	}
	if tlsConfig != nil && listenHost != "" && net.ParseIP(listenHost) == nil && !strings.Contains(listenHost, ":") {
		ip = listenHost
	}
	port := strconv.Itoa(bound.Port)
	if addr.Port == 0 {
		r.cfg.ListenAddr = net.JoinHostPort(listenHost, port)
	}
	r.cfg.HubURL = scheme + "://" + net.JoinHostPort(ip, port)
	options := []hub.Option{hub.WithLogger(r.logger)}
	if r.management != nil {
		options = append(options, r.management)
	}
	mesh, err := hub.New(r.cfg, options...)
	if err != nil {
		_ = listener.Close()
		return fmt.Errorf("无法启动主机，请检查数据目录和配置：%w", err)
	}
	r.mesh = mesh
	r.server = &http.Server{
		Handler: mesh, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 15 * time.Second, WriteTimeout: 150 * time.Second, IdleTimeout: 60 * time.Second,
	}
	var servingListener net.Listener = listener
	if tlsConfig != nil {
		servingListener = tls.NewListener(listener, tlsConfig)
	}
	server := r.server
	done := make(chan struct{})
	r.httpDone = done
	go func() {
		defer close(done)
		if err := server.Serve(servingListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			r.logger.Printf("主机 HTTP 服务停止：%v", err)
		}
	}()
	r.discovery, err = hub.StartDiscoveryResponderWithTLS(net.JoinHostPort("0.0.0.0", strconv.Itoa(hub.DiscoverPort)),
		mesh.HubName(), bound.Port, tlsConfig != nil, mesh.OnlineNodeCount, r.logger)
	if err != nil {
		r.logger.Printf("局域网发现应答器启动失败，仍可使用主机地址连接：%v", err)
	}
	r.status = LocalRuntimeStatus{Mode: Host, NodeID: r.cfg.NodeID, NodeName: nodeName,
		HubRunning: true, ListenAddr: bound.String(), HubURL: r.cfg.HubURL}
	if bound.IP.IsUnspecified() {
		for _, address := range ListLocalAddresses() {
			r.status.Addresses = append(r.status.Addresses, scheme+"://"+net.JoinHostPort(address, port))
		}
	} else if !bound.IP.IsLoopback() {
		r.status.Addresses = []string{r.cfg.HubURL}
	}
	if enableLocalWorker {
		if err := r.startWorkerLocked(ctx); err != nil {
			r.stopLocked()
			return err
		}
	}
	return nil
}

// AttachExternalHub uses an existing Hub without taking ownership of its lifecycle.
func (r *Runtime) AttachExternalHub(ctx context.Context, hubURL, token, nodeName, listenAddr string, enableLocalWorker bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopLocked()
	if err := ctx.Err(); err != nil {
		return err
	}
	r.cfg.HubURL, r.cfg.Token, r.cfg.NodeName = hubURL, token, nodeName
	r.cfg.ListenAddr = cmp.Or(strings.TrimSpace(listenAddr), r.cfg.ListenAddr)
	r.status = LocalRuntimeStatus{Mode: Host, NodeID: r.cfg.NodeID, NodeName: nodeName,
		HubRunning: true, ExternalHub: true, ListenAddr: r.cfg.ListenAddr, HubURL: hubURL}
	if u, err := url.Parse(hubURL); err == nil && u.Hostname() != "" {
		port := u.Port()
		if port == "" {
			switch u.Scheme {
			case "http":
				port = "80"
			case "https":
				port = "443"
			default:
				port = "7788"
			}
		}
		scheme := cmp.Or(u.Scheme, "http")
		for _, address := range ListLocalAddresses() {
			r.status.Addresses = append(r.status.Addresses, scheme+"://"+net.JoinHostPort(address, port))
		}
	}
	if len(r.status.Addresses) == 0 {
		r.status.Addresses = []string{hubURL}
	}
	if enableLocalWorker {
		if err := r.startWorkerLocked(ctx); err != nil {
			r.stopLocked()
			return err
		}
	}
	return nil
}

// IsLocalHubURL reports whether the URL addresses loopback or a local interface.
func IsLocalHubURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	if strings.EqualFold(u.Hostname(), "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil {
		return false
	}
	ip = ip.WithZone("").Unmap()
	if ip.IsLoopback() {
		return true
	}
	addresses, _ := net.InterfaceAddrs()
	for _, address := range addresses {
		if prefix, err := netip.ParsePrefix(address.String()); err == nil && prefix.Addr().Unmap() == ip {
			return true
		}
	}
	return false
}

// LoopbackHubURL turns a listen address into a URL usable by a local client.
func LoopbackHubURL(listenAddr string) string {
	host, port, err := net.SplitHostPort(strings.TrimSpace(listenAddr))
	if err != nil || strings.ContainsAny(host, " \t\r\n/?#@\\") {
		return ""
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return ""
	}
	ip, err := netip.ParseAddr(host)
	if err != nil && strings.Contains(host, ":") {
		return ""
	}
	ip = ip.Unmap()
	if host == "" || ip.IsUnspecified() {
		if ip.Is6() {
			host = "::1"
		} else {
			host = "127.0.0.1"
		}
	}
	return (&url.URL{Scheme: "http", Host: net.JoinHostPort(host, strconv.FormatUint(n, 10))}).String()
}

func (r *Runtime) JoinAsWorker(ctx context.Context, hubURL, token, nodeName, preset string) error {
	return r.ConfigureWorker(ctx, hubURL, token, nodeName, preset, true)
}

func (r *Runtime) ConfigureWorker(ctx context.Context, hubURL, token, nodeName, preset string, enabled bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopLocked()
	r.cfg.HubURL, r.cfg.Token, r.cfg.NodeName = hubURL, token, nodeName
	if preset != "" {
		settings, err := config.GeneratePreset(preset, nil, hubURL, token)
		if err != nil {
			return errors.New("本机执行预设无效")
		}
		r.cfg.Role, r.cfg.Labels = settings.Role, settings.Labels
		if len(r.cfg.Plugins) == 0 {
			r.cfg.Plugins = settings.Plugins
		}
	}
	r.status = LocalRuntimeStatus{Mode: Worker, NodeID: r.cfg.NodeID, NodeName: nodeName, HubURL: hubURL}
	if !enabled {
		return ctx.Err()
	}
	if err := r.startWorkerLocked(ctx); err != nil {
		r.stopLocked()
		return err
	}
	return nil
}

func (r *Runtime) ConnectRemoteOnly(ctx context.Context, hubURL, token string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	r.stopLocked()
	r.cfg.HubURL, r.cfg.Token = hubURL, token
	r.status = LocalRuntimeStatus{Mode: Control, HubURL: hubURL}
	return nil
}

func (r *Runtime) ReserveRestart() (func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	busy := errors.New("还有任务正在执行或等待同步，请稍后重试")
	releaseHub, releaseWorker := func() {}, func() {}
	var ok bool
	if r.mesh != nil {
		if releaseHub, ok = r.mesh.ReserveRestart(); !ok {
			return nil, busy
		}
	}
	if r.executor != nil {
		if releaseWorker, ok = r.executor.ReserveRestart(); !ok {
			releaseHub()
			return nil, busy
		}
	}
	return func() { releaseWorker(); releaseHub() }, nil
}

func (r *Runtime) StopLocalServices() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopLocked()
}

func (r *Runtime) stopLocked() {
	r.stopWorkerLocked()
	if r.discovery != nil {
		_ = r.discovery.Close()
		r.discovery = nil
	}
	if r.server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		r.mesh.Close()
		if err := r.server.Shutdown(ctx); err != nil {
			_ = r.server.Close()
		}
		cancel()
		<-r.httpDone
		r.server, r.mesh, r.httpDone = nil, nil, nil
	}
	r.status = LocalRuntimeStatus{}
}

func (r *Runtime) startWorkerLocked(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	executor, err := r.newWorkerLocked(r.cfg)
	if err != nil {
		return fmt.Errorf("无法启动本机执行，请检查主机地址、凭据和工作目录：%w", err)
	}
	r.launchWorkerLocked(ctx, executor)
	return nil
}

func (r *Runtime) newWorkerLocked(cfg config.Config) (*worker.Worker, error) {
	options := []worker.Option{worker.WithLogger(r.logger)}
	var executor *worker.Worker
	if save := r.saveWorkerConfig; save != nil {
		configLock, onApplied := r.workerConfigLock, r.onWorkerConfig
		options = append(options, worker.WithConfigSaver(func(next config.Config) error {
			if configLock != nil {
				configLock.Lock()
				defer configLock.Unlock()
			}
			merged, err := r.persistWorkerConfig(executor, next, save)
			if err == nil && onApplied != nil {
				onApplied(merged)
			}
			return err
		}))
	}
	var err error
	executor, err = worker.New(cfg, options...)
	return executor, err
}

func (r *Runtime) persistWorkerConfig(executor *worker.Worker, next config.Config, save func(config.Config) error) (config.Config, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.executor != executor || !r.workerRunning() {
		return config.Config{}, errors.New("本机执行已更换，请刷新设备配置")
	}
	merged := r.cfg
	merged.NodeName, merged.WorkspaceRoot = next.NodeName, next.WorkspaceRoot
	merged.MaxConcurrentJobs = next.MaxConcurrentJobs
	merged.WorkstationMaxCPU, merged.WorkstationMinFreeMemMB = next.WorkstationMaxCPU, next.WorkstationMinFreeMemMB
	merged.CodexBin, merged.CodexArgs = next.CodexBin, next.CodexArgs
	merged.Agents, merged.Plugins = next.Agents, next.Plugins
	if err := save(merged); err != nil {
		return config.Config{}, err
	}
	r.publishConfigLocked(merged)
	return merged, nil
}

func (r *Runtime) launchWorkerLocked(ctx context.Context, executor *worker.Worker) {
	lifetime, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	r.stopWorker, r.workerDone, r.executor = stop, done, executor
	go func() {
		defer close(done)
		_ = executor.Run(lifetime)
	}()
}

func (r *Runtime) stopWorkerLocked() {
	if r.stopWorker != nil {
		r.stopWorker()
		<-r.workerDone
		r.stopWorker, r.workerDone, r.executor = nil, nil, nil
	}
}

func (r *Runtime) RestartWorker(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status.Mode != Host && r.status.Mode != Worker {
		return errors.New("当前角色无法启动本机执行")
	}
	r.stopWorkerLocked()
	return r.startWorkerLocked(ctx)
}

func (r *Runtime) SetLocalWorkerEnabled(ctx context.Context, enabled bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status.Mode != Host && r.status.Mode != Worker {
		return errors.New("当前角色无法切换本机执行")
	}
	if enabled && !r.workerRunning() {
		return r.startWorkerLocked(ctx)
	}
	if !enabled {
		r.stopWorkerLocked()
	}
	return nil
}

func (r *Runtime) workerRunning() bool {
	if r.workerDone == nil {
		return false
	}
	select {
	case <-r.workerDone:
		return false
	default:
		return true
	}
}

func (r *Runtime) LocalHealth() LocalRuntimeStatus {
	r.mu.Lock()
	status := r.status
	status.WorkerRunning = r.workerRunning()
	if r.executor != nil {
		status.Connection = r.executor.ConnectionStatus()
	}
	if r.httpDone != nil {
		select {
		case <-r.httpDone:
			status.HubRunning = false
		default:
		}
	}
	status.Addresses = slices.Clone(status.Addresses)
	r.mu.Unlock()
	if status.Mode == Host || status.Mode == Worker {
		sample := r.collector.Collect()
		status.DesktopOK, status.DesktopWarning = sample.InteractiveDesktopOK, sample.DesktopWarning
	}
	return status
}

func (r *Runtime) Config() config.Config {
	r.mu.Lock()
	defer r.mu.Unlock()
	cfg := r.cfg
	cfg.Offload = cloneOffload(cfg.Offload)
	return cfg
}

type CoreSettings struct {
	NodeName, WorkspaceRoot, CodexBin string
	MaxConcurrentJobs                 int
	WorkstationMaxCPU                 float64
	WorkstationMinFreeMemMB           uint64
	CodexArgs                         []string
	Agents                            map[string]config.AgentConfig
	Offload                           config.OffloadConfig
}

func SettingsFrom(cfg config.Config) CoreSettings {
	codex := cfg.Agents["codex"]
	args := codex.Args
	if args == nil {
		args = cfg.CodexArgs
	}
	return CoreSettings{
		NodeName: cfg.NodeName, WorkspaceRoot: cfg.WorkspaceRoot, CodexBin: cmp.Or(codex.Bin, cfg.CodexBin),
		MaxConcurrentJobs: cfg.MaxConcurrentJobs, WorkstationMaxCPU: cfg.WorkstationMaxCPU,
		WorkstationMinFreeMemMB: cfg.WorkstationMinFreeMemMB, CodexArgs: args, Agents: cfg.Agents, Offload: cfg.Offload,
	}.Clone()
}

func (settings CoreSettings) Clone() CoreSettings {
	settings.CodexArgs = slices.Clone(settings.CodexArgs)
	settings.Offload = cloneOffload(settings.Offload)
	settings.Agents = maps.Clone(settings.Agents)
	for name, entry := range settings.Agents {
		entry.Args = slices.Clone(entry.Args)
		entry.Env = maps.Clone(entry.Env)
		entry.HealthArgs = slices.Clone(entry.HealthArgs)
		entry.SandboxArgs = maps.Clone(entry.SandboxArgs)
		for mode, args := range entry.SandboxArgs {
			entry.SandboxArgs[mode] = slices.Clone(args)
		}
		if entry.Enabled != nil {
			enabled := *entry.Enabled
			entry.Enabled = &enabled
		}
		settings.Agents[name] = entry
	}
	return settings
}

func cloneOffload(offload config.OffloadConfig) config.OffloadConfig {
	if offload.SyncClientRules != nil {
		syncRules := *offload.SyncClientRules
		offload.SyncClientRules = &syncRules
	}
	return offload
}

func (settings CoreSettings) Apply(cfg config.Config) (config.Config, error) {
	cfg.NodeName = strings.TrimSpace(settings.NodeName)
	if cfg.NodeName == "" {
		return cfg, errors.New("请输入设备名称")
	}
	cfg.WorkspaceRoot = strings.TrimSpace(settings.WorkspaceRoot)
	if cfg.WorkspaceRoot == "" {
		return cfg, errors.New("请输入工作目录")
	}
	if settings.MaxConcurrentJobs < 0 {
		return cfg, errors.New("最大并发任务数须为非负整数")
	}
	if math.IsNaN(settings.WorkstationMaxCPU) || settings.WorkstationMaxCPU < 0 || settings.WorkstationMaxCPU > 100 {
		return cfg, errors.New("CPU 保护上限须在 0 到 100 之间")
	}
	if err := settings.Offload.Validate(); err != nil {
		return cfg, err
	}
	cfg.MaxConcurrentJobs, cfg.WorkstationMaxCPU = settings.MaxConcurrentJobs, settings.WorkstationMaxCPU
	cfg.WorkstationMinFreeMemMB = settings.WorkstationMinFreeMemMB
	previousCodex := cfg.Agents["codex"]
	// Legacy settings callers omit Agents. An explicit empty map clears the overrides.
	if settings.Agents == nil {
		settings.Agents = cfg.Agents
	}
	settings = settings.Clone()
	cfg.Agents = settings.Agents
	cfg.Offload = settings.Offload
	cfg.CodexBin, cfg.CodexArgs = strings.TrimSpace(settings.CodexBin), settings.CodexArgs
	if codex, ok := cfg.Agents["codex"]; ok {
		// An edited override takes precedence. Otherwise the legacy editor can
		// still change a value that had been supplied by the override.
		if codex.Bin != "" {
			if codex.Bin == previousCodex.Bin && cfg.CodexBin != strings.TrimSpace(previousCodex.Bin) {
				codex.Bin = cfg.CodexBin
			} else {
				cfg.CodexBin = codex.Bin
			}
		}
		if codex.Args != nil {
			if reflect.DeepEqual(codex.Args, previousCodex.Args) && !reflect.DeepEqual(cfg.CodexArgs, previousCodex.Args) {
				codex.Args = slices.Clone(cfg.CodexArgs)
			} else {
				cfg.CodexArgs = slices.Clone(codex.Args)
			}
		}
		cfg.Agents["codex"] = codex
	}
	return cfg, nil
}

// UpdateOffload persists the policy while the local services keep running.
func (r *Runtime) UpdateOffload(offload config.OffloadConfig, save func(config.Config) error) error {
	if err := offload.Validate(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	next := r.cfg
	next.Offload = cloneOffload(offload)
	if err := save(next); err != nil {
		return err
	}
	r.cfg.Offload = next.Offload
	return nil
}

// SetManagement is called before the runtime starts.
func (r *Runtime) SetManagement(option hub.Option) { r.management = option }

// ManageSettings runs with the AppStore configuration lock held.
func (r *Runtime) ManageSettings(edit func(*hub.Settings) error) (hub.Settings, error) {
	r.mu.Lock()
	settings := hub.SettingsFrom(r.cfg)
	if edit == nil {
		r.mu.Unlock()
		return settings, nil
	}
	if err := edit(&settings); err != nil {
		r.mu.Unlock()
		return settings, err
	}
	next := r.cfg
	settings.Apply(&next)
	if err := r.saveWorkerConfig(next); err != nil {
		r.mu.Unlock()
		return settings, err
	}
	r.cfg = next
	r.mu.Unlock()
	r.onWorkerConfig(next)
	return settings, nil
}

func (r *Runtime) UpdateSettings(ctx context.Context, settings CoreSettings, save func(config.Config) error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	next, err := settings.Apply(r.cfg)
	if err != nil {
		return err
	}
	before := r.cfg
	reload := !slices.Equal(before.CodexArgs, next.CodexArgs) || !reflect.DeepEqual(before.Agents, next.Agents) ||
		before.NodeName != next.NodeName || before.WorkspaceRoot != next.WorkspaceRoot ||
		before.CodexBin != next.CodexBin || before.MaxConcurrentJobs != next.MaxConcurrentJobs ||
		before.WorkstationMaxCPU != next.WorkstationMaxCPU || before.WorkstationMinFreeMemMB != next.WorkstationMinFreeMemMB
	return r.applyConfigLocked(ctx, next, reload, save)
}

func (r *Runtime) ApplyPlugins(ctx context.Context, enabled map[string]bool, save func(config.Config) error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.workerRunning() {
		return errors.New("请先启动本机执行")
	}
	pending := maps.Clone(enabled)
	next := r.cfg
	next.Plugins = slices.Clone(next.Plugins)
	changed := false
	for i, plugin := range next.Plugins {
		if value, ok := pending[plugin.Name]; ok {
			changed = changed || plugin.Enabled != value
			next.Plugins[i].Enabled = value
			delete(pending, plugin.Name)
		}
	}
	for _, plugin := range presetPlugins() {
		if value, ok := pending[plugin.Name]; ok {
			if value {
				plugin.Enabled = true
				next.Plugins = append(next.Plugins, plugin)
				changed = true
			}
			delete(pending, plugin.Name)
		}
	}
	if len(pending) != 0 {
		return errors.New("本机插件列表已变化，请刷新后重试")
	}
	return r.applyConfigLocked(ctx, next, changed, save)
}

func (r *Runtime) applyConfigLocked(ctx context.Context, next config.Config, reload bool, save func(config.Config) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var executor *worker.Worker
	if reload && r.workerRunning() {
		var err error
		executor, err = r.newWorkerLocked(next)
		if err != nil {
			return fmt.Errorf("无法重载本机执行，请检查工作目录及设备配置：%w", err)
		}
	}
	if err := save(next); err != nil {
		return err
	}
	if executor != nil {
		r.stopWorkerLocked()
	}
	r.publishConfigLocked(next)
	if executor != nil {
		r.launchWorkerLocked(ctx, executor)
	}
	return nil
}

func (r *Runtime) publishConfigLocked(next config.Config) {
	if next.NodeName != r.cfg.NodeName && r.mesh != nil {
		r.mesh.SetHubName(next.NodeName)
		if r.discovery != nil {
			r.discovery.SetHubName(next.NodeName)
		}
	}
	r.cfg = next
	if r.status.Mode == Host || r.status.Mode == Worker {
		r.status.NodeName = next.NodeName
	}
}

func ListLocalAddresses() []string {
	interfaces, _ := net.Interfaces()
	var result []string
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, _ := iface.Addrs()
		for _, address := range addresses {
			ip, _, err := net.ParseCIDR(address.String())
			if err == nil && ip.To4() != nil && !ip.IsLoopback() && ip.IsGlobalUnicast() {
				result = append(result, ip.String())
			}
		}
	}
	slices.Sort(result)
	return slices.Compact(result)
}
