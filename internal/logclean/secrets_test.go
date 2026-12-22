package logclean

import (
	"strings"
	"testing"
)

func TestRedactCredentials(t *testing.T) {
	for _, s := range []string{"POSTGRES_PASSWORD=hidden", "$env:DATABASE_URL='postgres://user:hidden@localhost/db'", "--api-key hidden", "https://a:hidden@server/path", "Authorization: Bearer hidden", "token=\"hidden space\"", `{"password":"hidden"}`, "--password 'hidden value'"} {
		got := Redact(s)
		if strings.Contains(got, "hidden") || !strings.Contains(got, Mask) || Redact(got) != got || strings.Contains(got, "$1") {
			t.Errorf("%s -> %s", s, got)
		}
	}
	a := []string{"--token", "hidden", "DB_PASSWORD=hidden value", "ok"}
	if got := SafeArgs(a); got[1] != Mask || got[2] != "DB_PASSWORD="+Mask || got[3] != "ok" || a[1] != "hidden" {
		t.Fatal(got)
	}
}
