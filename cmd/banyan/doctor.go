package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"banyan/internal/agent"
	"banyan/internal/bridge"
	"banyan/internal/config"
	"banyan/internal/metrics"
	"banyan/internal/protocol"
	"banyan/internal/version"
)

type doctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

func runDoctor(ctx context.Context, flags *flag.FlagSet, args []string, out io.Writer) error {
	path := flags.String("config", defaultConfig, "configuration path")
	address := flags.String("hub-url", "", "hub URL")
	token := flags.String("token", "", "hub bearer token")
	tlsCA := flags.String("tls-ca", "", "custom TLS CA PEM path")
	asJSON := flags.Bool("json", false, "print checks as JSON")
	network := flags.Bool("network", false, "only diagnose the saved Bridge route, including UDP mapping addresses")
	publicSTUN := flags.Bool("stun", false, "with --network, compare mappings via "+bridge.STUNCloudflare+" and "+bridge.STUNGoogle)
	if err := parseFlags(flags, args); err != nil {
		return err
	}

	if *publicSTUN && !*network {
		return errors.New("--stun requires --network")
	}
	cfg, err := config.Load(*path)
	if *network {
		if err != nil {
			return err
		}
		d := bridge.DiagnoseNetwork(ctx, cfg, *publicSTUN)
		if *asJSON {
			return json.NewEncoder(out).Encode(struct {
				bridge.Diagnostic
				Mapping string
				Hairpin string
			}{d, d.MappingKind(), d.HairpinResult()})
		}
		_, err := fmt.Fprintf(out, "Bridge %s  TLS %d ms  UDP %t (%d ms)  Hub self-test %t\nLocal %v  Mapped %v  NAT %s\nPunch %s  Peer %s\n", d.Address, d.TLSMillis, d.UDP, d.UDPMillis, d.HubSelf, d.Local, d.Mapped, d.MappingKind(), cmp.Or(d.Failure, "ok"), cmp.Or(d.PeerFailure, "-"))
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "Interface %q tunnel=%t virtual_range=%t other_tunnel=%t  Hairpin %s\n", d.Route.Interface, d.Route.Tunnel, d.Route.BenchmarkAddress, d.Route.OtherTunnel, d.HairpinResult())
		if err != nil {
			return err
		}
		for _, r := range d.STUN {
			if _, err = fmt.Fprintf(out, "STUN %s  %v  %d ms  %s\n", r.Server, r.Mapped, r.Millis, cmp.Or(r.Failure, "ok")); err != nil {
				return err
			}
		}
		for i, t := range []*bridge.PunchTrace{d.Trace, d.PeerTrace} {
			if t != nil {
				if _, err = fmt.Fprintf(out, "%s: discovery sent=%d mapped=%t %dms, UDP sent=%d received=%d %dms, QUIC ok=%t %dms\n", []string{"Local", "Peer"}[i], t.DiscoverySent, t.MappingOK, t.DiscoveryMS, t.Sent, t.Received, t.ProbeMS, t.QUICOK, t.QUICMS); err != nil {
					return err
				}
			}
		}
		return nil
	}
	secrets := []string{*token, os.Getenv("BANYAN_TOKEN"), cfg.Token,
		cfg.Router.GitHubWebhookSecret, cfg.Router.IMWebhookSecret, os.Getenv(strings.TrimSpace(cfg.Router.LLMAPIKeyEnv))}
	secrets = append(secrets, slices.Collect(maps.Values(cfg.WorkerTokens))...)
	configCheck := doctorCheck{"config", "pass", "loaded " + *path}
	switch {
	case *path == defaultConfig && errors.Is(err, os.ErrNotExist):
		configCheck.Status, configCheck.Detail = "warn", "default configuration banyan.json is missing"
	case err != nil:
		configCheck.Status, configCheck.Detail = "fail", err.Error()
		cfg = config.Defaults()
	}
	applyHubConnection(&cfg, *address, *token, *tlsCA)

	info := version.Current()
	checks := []doctorCheck{
		{"runtime", "pass", fmt.Sprintf("%s/%s, %s, Banyan %s", info.OS, info.Arch, info.GoVersion, info.Version)},
		configCheck,
		doctorDesktop(cfg),
		doctorGit(ctx),
		doctorCodex(cfg.CodexBin),
		doctorAgents(cfg),
		doctorPlugins(cfg.Plugins),
		doctorHub(ctx, cfg),
		doctorTLS(cfg, time.Now()),
		doctorWatchdog(cfg.Watchdog),
		doctorRouter(cfg.Router),
	}
	redact := doctorRedactor(secrets...)
	for i := range checks {
		checks[i].Detail = redact.Replace(checks[i].Detail)
	}
	if *asJSON {
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(checks); err != nil {
			return err
		}
	} else {
		for _, check := range checks {
			if _, err := fmt.Fprintf(out, "[%s] %-8s %s\n", strings.ToUpper(check.Status), check.Name, check.Detail); err != nil {
				return err
			}
		}
	}
	if slices.ContainsFunc(checks, func(check doctorCheck) bool { return check.Status == "fail" }) {
		return errors.New("doctor found failed checks")
	}
	return nil
}

func doctorDesktop(cfg config.Config) doctorCheck {
	var collector metrics.Collector
	desktop := collector.Collect()
	if desktop.InteractiveDesktopOK {
		return doctorCheck{"desktop", "pass", "interactive desktop is ready"}
	}
	detail := cmp.Or(desktop.DesktopWarning, "interactive desktop is unavailable")
	if cfg.Role == protocol.Runner && slices.ContainsFunc(cfg.Plugins, func(plugin config.PluginConfig) bool {
		return plugin.Enabled && (plugin.GUIExclusive || protocol.RequiresGUI(plugin.Capabilities))
	}) {
		detail += ". Enabled GUI plugins require an unlocked desktop."
	}
	return doctorCheck{"desktop", "warn", detail}
}

func doctorGit(ctx context.Context) doctorCheck {
	git, err := exec.LookPath("git")
	if err != nil {
		return doctorCheck{"git", "fail", "Install Git and add it to PATH. Banyan requires it for sync and worktrees."}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, git, "--version").Output()
	if err != nil {
		return doctorCheck{"git", "fail", fmt.Sprintf("git --version failed: %v", err)}
	}
	return doctorCheck{"git", "pass", strings.TrimSpace(string(output))}
}

func doctorCodex(command string) doctorCheck {
	path, err := exec.LookPath(command)
	if err != nil {
		return doctorCheck{"codex", "warn", fmt.Sprintf("optional Codex command %q is unavailable: %v", command, err)}
	}
	return doctorCheck{"codex", "pass", path}
}

func doctorAgents(cfg config.Config) doctorCheck {
	agents := cfg.EffectiveAgents()
	var ready []string
	for _, name := range slices.Sorted(maps.Keys(agents)) {
		settings := agents[name]
		if settings.Enabled != nil && !*settings.Enabled {
			continue
		}
		adapter, ok := agent.Lookup(settings.Adapter)
		if !ok {
			continue
		}
		if _, found := agent.ResolveBin(cmp.Or(settings.Bin, adapter.DefaultBin())); found {
			auth, _ := agent.ProbeAuth(adapter.Name(), settings.Env)
			ready = append(ready, fmt.Sprintf("%s (auth %s)", name, auth))
		}
	}
	if len(ready) == 0 {
		return doctorCheck{"agents", "warn", "no enabled agent executables found"}
	}
	return doctorCheck{"agents", "pass", "ready " + strings.Join(ready, ", ")}
}

func doctorPlugins(plugins []config.PluginConfig) doctorCheck {
	var details []string
	status := "pass"
	for _, plugin := range plugins {
		if !plugin.Enabled {
			continue
		}
		var path string
		var err error
		if plugin.Command == "@self" {
			path, err = os.Executable()
		} else {
			path, err = exec.LookPath(plugin.Command)
		}
		if err != nil {
			status = "fail"
			details = append(details, fmt.Sprintf("%s: command %q unavailable (%v). Check plugins.command and PATH.", plugin.Name, plugin.Command, err))
			continue
		}
		details = append(details, fmt.Sprintf("%s: %s", plugin.Name, path))
	}
	return doctorCheck{"plugins", status, cmp.Or(strings.Join(details, " | "), "no enabled plugins")}
}

func doctorHub(ctx context.Context, cfg config.Config) doctorCheck {
	if cfg.Token == "" {
		return doctorCheck{"hub", "warn", "skipped hub check: no token configured"}
	}
	if cfg.HubURL == "" {
		return doctorCheck{"hub", "warn", "skipped hub check: no hub URL configured"}
	}
	request, err := hubStatusRequest(ctx, cfg)
	if err != nil {
		return doctorCheck{"hub", "fail", err.Error()}
	}
	client, err := bridge.HTTPClient(cfg, 10*time.Second, true)
	if err != nil {
		return doctorCheck{"hub", "fail", err.Error()}
	}
	defer client.CloseIdleConnections()
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		// The bearer token is only for the configured Hub origin.
		if next.URL.Scheme != request.URL.Scheme || next.URL.Host != request.URL.Host || len(via) >= 10 {
			return http.ErrUseLastResponse
		}
		return nil
	}
	started := time.Now()
	response, err := client.Do(request)
	if err != nil {
		var requestErr *url.Error
		if errors.As(err, &requestErr) {
			err = requestErr.Err
		}
		return doctorCheck{"hub", "fail", fmt.Sprintf("hub status request failed: %v", err)}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return doctorCheck{"hub", "fail", fmt.Sprintf("hub status request failed: HTTP %d %s", response.StatusCode, http.StatusText(response.StatusCode))}
	}
	var status struct {
		Nodes []struct {
			Online bool `json:"online"`
		} `json:"nodes"`
	}
	if err := json.NewDecoder(response.Body).Decode(&status); err != nil || status.Nodes == nil {
		return doctorCheck{"hub", "fail", "hub status response has no valid nodes list"}
	}
	online := 0
	for _, node := range status.Nodes {
		if node.Online {
			online++
		}
	}
	return doctorCheck{"hub", "pass", fmt.Sprintf("%d ms, %d online nodes", time.Since(started).Milliseconds(), online)}
}

func doctorRedactor(tokens ...string) *strings.Replacer {
	var matches []string
	for _, token := range tokens {
		if token == "" {
			continue
		}
		quoted := strconv.Quote(token)
		matches = append(matches, url.PathEscape(token), url.QueryEscape(token), quoted[1:len(quoted)-1], token)
	}
	slices.SortFunc(matches, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	replacements := make([]string, 0, 2*len(matches))
	for _, value := range matches {
		replacements = append(replacements, value, "[redacted]")
	}
	return strings.NewReplacer(replacements...)
}
