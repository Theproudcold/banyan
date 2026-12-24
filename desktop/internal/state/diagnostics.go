package state

import (
	"encoding/json"
	"log"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"banyan/desktop/internal/host"
	"banyan/internal/config"
	"banyan/internal/logclean"
	"banyan/internal/protocol"
	"banyan/internal/version"
)

const (
	diagnosticLogLimit     = 100
	diagnosticLogBytes     = 2048
	maxDiagnosticSecrets   = 256
	minDiagnosticSecretLen = 6
	maxDiagnosticSecretLen = 4096
	redacted               = "［凭据已隐藏］"
)

var (
	credentialLabel = regexp.MustCompile(`(?i)([\w.-]*token|api[_-]?key|password|secret|配对码)["']?\s*[:=：]\s*(?:"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s"',;&<>]+)`)
	credentialFlag  = regexp.MustCompile(`(?i)(--(?:[\w.-]*token|api[_-]?key|password|secret))\s+(?:"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s"',;&<>]+)`)
	authHeader      = regexp.MustCompile(`(?i)(?:\bauthorization["']?\s*[:=]\s*(?:(?:bearer|basic)[ \t]+)?|\b(?:bearer|basic)[ \t]+)(?:"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s"',;&<>]+)`)
	generatedToken  = regexp.MustCompile(`(?i)[a-f0-9]{64,}`)
	urlUserinfo     = regexp.MustCompile(`(://)[^/\s"'<>]+@`)
)

type diagnosticEntry struct {
	At   time.Time `json:"时间"`
	Text string    `json:"内容"`
}

type diagnosticLog struct {
	mu          sync.Mutex
	entries     [diagnosticLogLimit]diagnosticEntry
	next, count int
	rawOrder    []string
	rawSet      map[string]struct{}
	secrets     map[string]struct{}
	replacer    *strings.Replacer
}

func (l *diagnosticLog) rememberConfig(cfg config.Config) {
	tokens := make([]string, 0, 1+len(cfg.WorkerTokens))
	tokens = append(tokens, cfg.Token)
	for _, token := range cfg.WorkerTokens {
		tokens = append(tokens, token)
	}
	l.remember(tokens...)
}

func (l *diagnosticLog) addVariantsLocked(value string) {
	quoted := strconv.Quote(value)
	ascii := strconv.QuoteToASCII(value)
	jsonValue, _ := json.Marshal(value)
	for _, variant := range []string{value, strings.TrimSpace(value), quoted[1 : len(quoted)-1],
		ascii[1 : len(ascii)-1], string(jsonValue[1 : len(jsonValue)-1]), url.QueryEscape(value), url.PathEscape(value)} {
		if variant == "" {
			continue
		}
		if l.secrets == nil {
			l.secrets = make(map[string]struct{})
		}
		l.secrets[variant] = struct{}{}
	}
}

func (l *diagnosticLog) remember(values ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, value := range values {
		trimmedLen := len(strings.TrimSpace(value))
		if trimmedLen < minDiagnosticSecretLen || len(value) > maxDiagnosticSecretLen {
			continue
		}
		if _, exists := l.rawSet[value]; exists {
			continue
		}
		if l.rawSet == nil {
			l.rawSet = make(map[string]struct{})
		}
		evicted := false
		for len(l.rawOrder) >= maxDiagnosticSecrets {
			oldest := l.rawOrder[0]
			l.rawOrder = l.rawOrder[1:]
			delete(l.rawSet, oldest)
			evicted = true
		}
		l.rawOrder = append(l.rawOrder, value)
		l.rawSet[value] = struct{}{}
		if evicted {
			l.secrets = make(map[string]struct{}, len(l.rawOrder)*3)
			for _, raw := range l.rawOrder {
				l.addVariantsLocked(raw)
			}
		} else {
			l.addVariantsLocked(value)
		}
		l.replacer = nil
	}
}

func (l *diagnosticLog) redactLocked(text string) string {
	if l.replacer == nil && len(l.secrets) > 0 {
		secrets := make([]string, 0, len(l.secrets))
		for secret := range l.secrets {
			secrets = append(secrets, secret)
		}
		slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })
		pairs := make([]string, 0, 2*len(secrets))
		for _, secret := range secrets {
			pairs = append(pairs, secret, redacted)
		}
		l.replacer = strings.NewReplacer(pairs...)
	}
	if l.replacer != nil {
		text = l.replacer.Replace(text)
	}
	text = urlUserinfo.ReplaceAllString(text, "${1}"+redacted+"@")
	text = authHeader.ReplaceAllString(text, redacted)
	text = credentialLabel.ReplaceAllString(text, "${1}="+redacted)
	text = credentialFlag.ReplaceAllString(text, "${1} "+redacted)
	return generatedToken.ReplaceAllString(text, redacted)
}

func (l *diagnosticLog) redact(text string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.redactLocked(text)
}

type diagnosticWriter struct {
	logs     *diagnosticLog
	upstream *log.Logger
}

func (w diagnosticWriter) Write(raw []byte) (int, error) {
	l := w.logs
	l.mu.Lock()
	clean := logclean.Limit(l.redactLocked(strings.TrimSpace(string(raw))), diagnosticLogBytes)
	l.entries[l.next] = diagnosticEntry{time.Now(), clean}
	l.next = (l.next + 1) % len(l.entries)
	l.count = min(l.count+1, len(l.entries))
	l.mu.Unlock()
	w.upstream.Print(clean)
	return len(raw), nil
}

func (l *diagnosticLog) recent() []diagnosticEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	entries := make([]diagnosticEntry, 0, l.count)
	start := l.next - l.count + len(l.entries)
	for i := range l.count {
		entry := l.entries[(start+i)%len(l.entries)]
		entry.Text = l.redactLocked(entry.Text)
		entries = append(entries, entry)
	}
	return entries
}

type diagnosticMCP struct {
	Client     string `json:"工具"`
	Path       string `json:"配置路径"`
	Exists     bool   `json:"配置存在"`
	Configured bool   `json:"已接入"`
	Matches    bool   `json:"匹配当前实例"`
	ReadFailed bool   `json:"读取失败"`
	Test       string `json:"连接测试"`
	Online     int    `json:"测试时在线节点"`
}

// ExportDiagnostics 仅导出运维摘要，不读取任务产物或输出完整配置。
func (s *AppStore) ExportDiagnostics() ([]byte, error) {
	s.mu.RLock()
	snap := s.snap
	s.mu.RUnlock()
	online, running := snap.OnlineAndRunning()
	mode := map[host.Mode]string{host.Host: "作为主机", host.Worker: "作为副机", host.Control: "仅连接控制"}[snap.Prefs.Mode]
	if mode == "" {
		mode = "尚未设置"
	}
	connection := map[Connection]string{Connecting: "连接中", Connected: "已连接", Disconnected: "未连接"}[snap.Connection]
	if snap.AuthFailed {
		connection = "凭据失效"
	}
	doctor := snap.Doctor
	if len(doctor.Tools) == 0 {
		doctor = host.CheckEnvironment(s.ctx)
	}
	tools := make([]map[string]any, 0, len(doctor.Tools))
	for _, tool := range doctor.Tools {
		status := map[host.ToolHealth]string{host.ToolReady: "可用", host.ToolMissing: "未找到", host.ToolError: "运行异常"}[tool.Status]
		tools = append(tools, map[string]any{"工具": s.logs.redact(tool.Name), "状态": status,
			"已授权设备": tool.Authorized, "未授权设备": tool.Unauthorized})
	}
	agents := make([]map[string]any, 0, len(doctor.Agents))
	for _, agent := range doctor.Agents {
		status := map[string]string{protocol.AgentReady: "可用", protocol.AgentDegraded: "运行异常",
			protocol.AgentUnavailable: "不可用"}[agent.Status]
		auth := map[string]string{protocol.AuthAuthenticated: "检测到凭据", protocol.AuthUnauthenticated: "尚未认证",
			protocol.AuthUnknown: "未能确认"}[agent.AuthStatus]
		agents = append(agents, map[string]any{"工具": s.logs.redact(agent.Name), "状态": status, "认证": auth})
	}
	exe, _ := os.Executable()
	clients := host.AllMCPClients()
	mcp := make([]diagnosticMCP, 0, len(clients))
	for _, name := range clients {
		cached := snap.MCP[name]
		status := host.InspectMCP(name, cached.Path, s.paths.Core, exe)
		test := cached.Test
		if test.Stage == "" {
			test = snap.MCPChannel.Test
		}
		if test.Stage == "" {
			test.Stage = "尚未测试"
		}
		mcp = append(mcp, diagnosticMCP{
			Client: string(name), Path: s.logs.redact(status.Path), Exists: status.Exists, Configured: status.Configured,
			Matches: status.Matches, ReadFailed: status.Error != "", Test: s.logs.redact(test.Stage), Online: test.OnlineNodes,
		})
	}
	info := version.Current()
	report := map[string]any{
		"生成时间": time.Now(), "版本": info.Version, "平台": info.OS + "/" + info.Arch, "Go 版本": info.GoVersion,
		"模式": mode, "连接": connection, "凭据": "已隐藏",
		"配置路径": map[string]string{"内核": s.logs.redact(s.paths.Core), "桌面": s.logs.redact(s.paths.Desktop)},
		"节点摘要": map[string]any{"总数": len(snap.Nodes), "在线": online, "运行中任务": running, "全部暂停": snap.Paused},
		"本机健康": map[string]any{"主机运行": snap.Runtime.HubRunning, "本机执行运行": snap.Runtime.WorkerRunning,
			"图形桌面可用": snap.Runtime.DesktopOK, "图形桌面提示": s.logs.redact(snap.Runtime.DesktopWarning)},
		"环境体检": tools, "Agent 检测": agents, "MCP 检测": mcp, "运行日志": s.logs.recent(),
	}
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}
