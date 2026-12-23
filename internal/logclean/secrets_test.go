package logclean

import (
	"strings"
	"testing"
)

func TestRedactCredentials(t *testing.T) {
	for _, s := range []string{
		"POSTGRES_PASSWORD=hidden",
		"DB_PASS=hidden",
		"--passwd hidden",
		"$env:DATABASE_URL='postgres://user:hidden@localhost/db'",
		"--api-key hidden",
		"https://a:hidden@server/path",
		"Authorization: Bearer hidden",
		"token=\"hidden space\"",
		`{"password":"hidden"}`,
		"--password 'hidden value'",
	} {
		got := Redact(s)
		if strings.Contains(got, "hidden") || !strings.Contains(got, Mask) || Redact(got) != got || strings.Contains(got, "$1") {
			t.Errorf("%s -> %s", s, got)
		}
	}
	for _, s := range []string{
		"[01:19:09]   A1-01 ok=True pass=True ttft=0.922",
		`putString("ocrCheck", "pass=false count=3")`,
		"=== check non-secret vars in .env.staging.live ===",
		`C:\Users\claude\.config\magpie\self-secret 64 2026/12/14`,
		"--no-api-key serve on the network without an API key",
		"携带 x-api-key 访问 /v1/channels/http-sync/messages",
	} {
		if got := Redact(s); got != s {
			t.Errorf("false positive redaction: %q -> %q", s, got)
		}
	}
	a := []string{"--token", "hidden", "DB_PASSWORD=hidden value", "ok"}
	if got := SafeArgs(a); got[1] != Mask || got[2] != "DB_PASSWORD="+Mask || got[3] != "ok" || a[1] != "hidden" {
		t.Fatal(got)
	}
	b := []string{"--no-api-key", "serve", "--api-key", "hidden"}
	if got := SafeArgs(b); got[0] != "--no-api-key" || got[1] != "serve" || got[2] != "--api-key" || got[3] != Mask {
		t.Fatalf("SafeArgs false positive: %v", got)
	}
}
