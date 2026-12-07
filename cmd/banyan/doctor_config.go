package main

import (
	"cmp"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"text/template"
	"time"

	"banyan/internal/config"
	"banyan/internal/protocol"
	"banyan/internal/tlsutil"
)

func doctorTLS(cfg config.Config, now time.Time) doctorCheck {
	check := doctorCheck{"tls", "pass", ""}
	var details []string
	if cfg.TLSCert != "" || cfg.TLSKey != "" {
		status, detail := doctorTLSCertificate(cfg.TLSCert, cfg.TLSKey, now)
		check.Status = status
		details = append(details, detail)
	}
	if strings.TrimSpace(cfg.TLSCA) != "" {
		if _, err := tlsutil.ClientConfig(cfg.TLSCA); err != nil {
			check.Status = "fail"
			details = append(details, err.Error())
		} else {
			details = append(details, "custom TLS CA loaded")
		}
	}
	check.Detail = cmp.Or(strings.Join(details, " | "), "custom TLS is not configured")
	return check
}

func doctorTLSCertificate(certPath, keyPath string, now time.Time) (string, string) {
	if err := tlsutil.ValidateServerPair(certPath, keyPath); err != nil {
		return "fail", err.Error()
	}
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return "fail", fmt.Sprintf("load TLS certificate and key: %v", err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return "fail", fmt.Sprintf("parse TLS leaf certificate: %v", err)
	}
	switch {
	case now.Before(leaf.NotBefore):
		return "fail", "TLS certificate is not valid until " + adminTime(leaf.NotBefore)
	case now.After(leaf.NotAfter):
		return "fail", "TLS certificate expired on " + adminTime(leaf.NotAfter)
	case leaf.NotAfter.Sub(now) <= 30*24*time.Hour:
		return "warn", "TLS certificate expires within 30 days on " + adminTime(leaf.NotAfter)
	default:
		return "pass", "TLS certificate expires on " + adminTime(leaf.NotAfter)
	}
}

func doctorWatchdog(cfg config.WatchdogConfig) doctorCheck {
	var problems []string
	for _, field := range []struct {
		name    string
		seconds int
	}{
		{"scan_interval_sec", cfg.ScanIntervalSec},
		{"stall_timeout_sec", cfg.StallTimeoutSec},
		{"dispatch_timeout_sec", cfg.DispatchTimeoutSec},
		{"offline_grace_sec", cfg.OfflineGraceSec},
	} {
		if invalidDoctorDuration(field.seconds) {
			problems = append(problems, field.name+" must be a non-negative duration in seconds")
		}
	}
	action := cmp.Or(cfg.Action, protocol.WatchdogActionAlert)
	switch action {
	case protocol.WatchdogActionAlert, protocol.WatchdogActionCancel, protocol.WatchdogActionRetry:
	default:
		problems = append(problems, "action must be empty, alert, cancel, or retry")
	}
	if cfg.RepeatErrorThreshold < 0 {
		problems = append(problems, "repeat_error_threshold must be non-negative")
	}
	if cfg.MaxRetries < 0 {
		problems = append(problems, "max_retries must be non-negative")
	}
	if len(problems) > 0 {
		return doctorCheck{"watchdog", "fail", strings.Join(problems, " | ")}
	}
	return doctorCheck{"watchdog", "pass", fmt.Sprintf("enabled=%t, action=%s", cfg.Enabled == nil || *cfg.Enabled, action)}
}

func doctorRouter(cfg config.RouterConfig) doctorCheck {
	var problems, warnings []string
	names := make(map[string]bool, len(cfg.Rules))
	semanticFilter := false
	for i, rule := range cfg.Rules {
		name := cmp.Or(strings.TrimSpace(rule.Name), fmt.Sprintf("rule-%d", i+1))
		label := fmt.Sprintf("rule %q", name)
		if names[name] {
			problems = append(problems, "duplicate router "+label)
		}
		names[name] = true
		problems = append(problems, doctorRouterRule(label, rule)...)
		semanticFilter = semanticFilter || rule.SemanticFilter
	}
	for _, schedule := range cfg.Schedules {
		if invalidDoctorDuration(schedule.IntervalSec) {
			problems = append(problems, fmt.Sprintf("schedule %q interval_sec must be a non-negative duration in seconds", schedule.Name))
		}
	}
	if invalidDoctorDuration(cfg.LLMTimeoutSec) {
		problems = append(problems, "llm_timeout_sec must be a non-negative duration in seconds")
	}
	for _, repo := range slices.Sorted(maps.Keys(cfg.Repos)) {
		path := strings.TrimSpace(cfg.Repos[repo])
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			warnings = append(warnings, fmt.Sprintf("repos[%q] directory %q is unavailable", repo, path))
		}
	}
	if semanticFilter {
		if strings.TrimSpace(cfg.LLMBaseURL) == "" || strings.TrimSpace(cfg.LLMModel) == "" {
			warnings = append(warnings, "semantic_filter requires llm_base_url and llm_model")
		}
		if keyEnv := strings.TrimSpace(cfg.LLMAPIKeyEnv); keyEnv != "" && strings.TrimSpace(os.Getenv(keyEnv)) == "" {
			warnings = append(warnings, fmt.Sprintf("llm_api_key_env %q is empty or unset", keyEnv))
		}
	}
	switch {
	case len(problems) > 0:
		return doctorCheck{"router", "fail", strings.Join(append(problems, warnings...), " | ")}
	case len(warnings) > 0:
		return doctorCheck{"router", "warn", strings.Join(warnings, " | ")}
	default:
		return doctorCheck{"router", "pass", fmt.Sprintf("enabled=%t, %d rules, %d schedules, %d mapped repositories",
			cfg.Enabled == nil || *cfg.Enabled, len(cfg.Rules), len(cfg.Schedules), len(cfg.Repos))}
	}
}

func doctorRouterRule(label string, rule config.RouterRule) []string {
	var problems []string
	switch rule.WorkflowMode {
	case "", protocol.WorkflowRelay, protocol.WorkflowFanout:
	default:
		problems = append(problems, label+" workflow_mode must be empty, relay, or fanout")
	}
	for _, group := range []struct {
		field    string
		patterns []string
	}{
		{"include_patterns", rule.IncludePatterns},
		{"exclude_patterns", rule.ExcludePatterns},
	} {
		for i, pattern := range group.patterns {
			if _, err := regexp.Compile(pattern); err != nil {
				problems = append(problems, fmt.Sprintf("%s %s[%d] is an invalid regular expression", label, group.field, i))
			}
		}
	}
	if rule.PromptTemplate != "" {
		if _, err := template.New(label).Parse(rule.PromptTemplate); err != nil {
			problems = append(problems, label+" prompt_template is invalid")
		}
	}
	if invalidDoctorDuration(rule.CooldownSec) {
		problems = append(problems, label+" cooldown_sec must be a non-negative duration in seconds")
	}
	return problems
}

func invalidDoctorDuration(seconds int) bool {
	return seconds < 0 || int64(seconds) > (1<<63-1)/int64(time.Second)
}
