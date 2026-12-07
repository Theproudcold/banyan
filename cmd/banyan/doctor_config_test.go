package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/protocol"
)

func TestDoctorTLSConfig(t *testing.T) {
	now := time.Date(2026, time.December, 7, 8, 0, 0, 0, time.UTC)
	validCert, validKey := doctorTestKeyPair(t, now.Add(-time.Hour), now.AddDate(0, 3, 0))
	expiredCert, expiredKey := doctorTestKeyPair(t, now.AddDate(0, -2, 0), now.Add(-time.Hour))
	soonCert, soonKey := doctorTestKeyPair(t, now.Add(-time.Hour), now.AddDate(0, 0, 30))
	futureCert, futureKey := doctorTestKeyPair(t, now.Add(time.Hour), now.AddDate(0, 3, 0))
	invalidCA := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(invalidCA, []byte("invalid PEM"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, cert, key, ca, status, detail string
	}{
		{name: "none", status: "pass", detail: "custom TLS is not configured"},
		{name: "certificate only", cert: validCert, status: "fail", detail: "tls_cert and tls_key"},
		{name: "key only", key: validKey, status: "fail", detail: "tls_cert and tls_key"},
		{name: "mismatched key", cert: validCert, key: expiredKey, status: "fail", detail: "load TLS certificate and key"},
		{name: "valid", cert: validCert, key: validKey, ca: validCert, status: "pass", detail: "2027-03-07T08:00:00Z | custom TLS CA loaded"},
		{name: "valid CA only", ca: validCert, status: "pass", detail: "custom TLS CA loaded"},
		{name: "expired", cert: expiredCert, key: expiredKey, status: "fail", detail: "expired on 2026-12-07T07:00:00Z"},
		{name: "expires soon", cert: soonCert, key: soonKey, status: "warn", detail: "expires within 30 days on 2027-01-06T08:00:00Z"},
		{name: "future", cert: futureCert, key: futureKey, status: "fail", detail: "not valid until 2026-12-07T09:00:00Z"},
		{name: "invalid CA", cert: soonCert, key: soonKey, ca: invalidCA, status: "fail", detail: "contains no valid PEM certificates"},
	} {
		t.Run(test.name, func(t *testing.T) {
			check := doctorTLS(config.Config{TLSCert: test.cert, TLSKey: test.key, TLSCA: test.ca}, now)
			if check.Name != "tls" || check.Status != test.status || !strings.Contains(check.Detail, test.detail) {
				t.Fatalf("TLS check = %+v, want %s containing %q", check, test.status, test.detail)
			}
		})
	}
}

func TestDoctorWatchdogConfig(t *testing.T) {
	if check := doctorWatchdog(config.WatchdogConfig{}); check.Status != "pass" || check.Detail != "enabled=true, action=alert" {
		t.Fatalf("default watchdog = %+v", check)
	}
	if check := doctorWatchdog(config.WatchdogConfig{Enabled: new(false), Action: protocol.WatchdogActionRetry}); check.Status != "pass" || check.Detail != "enabled=false, action=retry" {
		t.Fatalf("configured watchdog = %+v", check)
	}
	check := doctorWatchdog(config.WatchdogConfig{
		ScanIntervalSec: -1, StallTimeoutSec: -2, DispatchTimeoutSec: -3, OfflineGraceSec: -4,
		RepeatErrorThreshold: -1, MaxRetries: -1, Action: "invalid",
	})
	assertDoctorCheck(t, check, "watchdog", "fail", "scan_interval_sec", "stall_timeout_sec", "dispatch_timeout_sec",
		"offline_grace_sec", "action", "repeat_error_threshold", "max_retries")
}

func TestDoctorRouterConfig(t *testing.T) {
	const keyEnv = "BANYAN_DOCTOR_ROUTER_TEST_KEY"
	t.Setenv(keyEnv, "")
	cfg := config.RouterConfig{
		Repos: map[string]string{"owner/repo": t.TempDir()}, LLMTimeoutSec: 4,
		Rules: []config.RouterRule{{Name: "review", WorkflowMode: protocol.WorkflowRelay, CooldownSec: 3,
			IncludePatterns: []string{"review.*"}, ExcludePatterns: []string{"^skip"}, PromptTemplate: "Review {{.Subject}}"}},
		Schedules: []config.ScheduleTriggerConfig{{Name: "daily", IntervalSec: 60}},
	}
	assertDoctorCheck(t, doctorRouter(cfg), "router", "pass", "1 rules", "1 schedules", "1 mapped repositories")

	cfg.Rules[0].SemanticFilter = true
	cfg.Repos["owner/missing"] = filepath.Join(t.TempDir(), "missing")
	cfg.LLMAPIKeyEnv = keyEnv
	assertDoctorCheck(t, doctorRouter(cfg), "router", "warn", `repos["owner/missing"]`, "llm_base_url", "llm_model", "llm_api_key_env", keyEnv)
	delete(cfg.Repos, "owner/missing")
	cfg.LLMBaseURL, cfg.LLMModel = "http://127.0.0.1/v1", "review-model"
	assertDoctorCheck(t, doctorRouter(cfg), "router", "warn", "llm_api_key_env")
	t.Setenv(keyEnv, "router-doctor-key-fixture")
	assertDoctorCheck(t, doctorRouter(cfg), "router", "pass", "enabled=true")

	cfg.Rules = append(cfg.Rules, config.RouterRule{Name: " review ", WorkflowMode: "bad-mode",
		IncludePatterns: []string{"["}, ExcludePatterns: []string{"("}, PromptTemplate: "{{ if }}", CooldownSec: -1})
	cfg.Schedules[0].IntervalSec, cfg.LLMTimeoutSec = -1, -1
	assertDoctorCheck(t, doctorRouter(cfg), "router", "fail", `duplicate router rule "review"`, "workflow_mode", "include_patterns",
		"exclude_patterns", "prompt_template", "cooldown_sec", "interval_sec", "llm_timeout_sec")

	cfg = config.RouterConfig{Rules: []config.RouterRule{{}, {Name: "rule-1"}}}
	assertDoctorCheck(t, doctorRouter(cfg), "router", "fail", `duplicate router rule "rule-1"`)
}

func TestDoctorConfigChecksRedactSecrets(t *testing.T) {
	const bearer = "doctor-token-fixture"
	const llmKey = bearer + "-llm-key"
	const keyEnv = "BANYAN_DOCTOR_REDACTION_FIXTURE"
	const webhook = "doctor-webhook-secret-fixture"
	cfg := config.Defaults()
	cfg.HubURL = ""
	cfg.Token = bearer
	cfg.TLSCA = filepath.Join(t.TempDir(), bearer+".pem")
	if err := os.WriteFile(cfg.TLSCA, []byte("invalid PEM"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Watchdog.ScanIntervalSec = -1
	cfg.Router = config.RouterConfig{LLMAPIKeyEnv: keyEnv, GitHubWebhookSecret: webhook,
		Rules: []config.RouterRule{{Name: llmKey, PromptTemplate: "{{ invalid }}"}},
		Repos: map[string]string{webhook: filepath.Join(t.TempDir(), "missing")}}
	data := opsCLI(t, "", []string{keyEnv + "=" + llmKey}, 1, "doctor", "--config", opsConfig(t, cfg), "--json")
	checks := opsChecks(t, data, bearer, llmKey, webhook, "-llm-key")
	assertDoctorCheck(t, checks["tls"], "tls", "fail", "[redacted]", "no valid PEM certificates")
	assertDoctorCheck(t, checks["watchdog"], "watchdog", "fail", "scan_interval_sec")
	assertDoctorCheck(t, checks["router"], "router", "fail", `rule "[redacted]"`, "prompt_template", `repos["[redacted]"]`)
}

func assertDoctorCheck(t *testing.T, check doctorCheck, name, status string, details ...string) {
	t.Helper()
	if check.Name != name || check.Status != status {
		t.Fatalf("doctor check = %+v, want %s %s", check, name, status)
	}
	for _, detail := range details {
		if !strings.Contains(check.Detail, detail) {
			t.Errorf("%s check missing %q: %s", name, detail, check.Detail)
		}
	}
}

func doctorTestKeyPair(t *testing.T, notBefore, notAfter time.Time) (string, string) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: notBefore, NotAfter: notAfter,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true}
	certDER, err := x509.CreateCertificate(rand.Reader, cert, cert, public, private)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "certificate.pem"), filepath.Join(dir, "private-key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}
