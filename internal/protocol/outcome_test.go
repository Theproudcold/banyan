package protocol

import "testing"

func TestOutcomeClassification(t *testing.T) {
	for _, tc := range []struct {
		status, summary, want string
		plugin, wantHint      bool
	}{
		{Failed, "command timed out after 6m0s", "timeout", false, false},
		{Failed, "error: exec: WaitDelay expired before I/O complete", "dangling_stdio", false, true},
		{Cancelled, "", "cancelled", false, false},
		{Failed, "page.fetch uses browser CORS", "browser_cors", true, true},
		{Failed, "Stale ref: @2", "stale_reference", true, true},
		{Failed, "PageNavigationTimeoutError", "navigation_timeout", true, true},
		{Failed, "ERR_CONNECTION_REFUSED", "connection_refused", true, true},
	} {
		r := JobResult{Status: tc.status, Summary: tc.summary}
		if tc.plugin {
			r.Plugin = &PluginOutput{}
		}
		r.NormalizeOutcome()
		r.NormalizeOutcome()
		if r.ExitCode == 0 || r.RawExitCode == nil || *r.RawExitCode != 0 || r.FailureReason != tc.want || (tc.wantHint && r.RecoveryHint == "") {
			t.Errorf("%+v", r)
		}
	}
}

func TestOutcomeFailureKindSync(t *testing.T) {
	for _, tc := range []struct {
		name, reason, summary, wantKind, wantReason string
		kind                                        string
		plugin                                      bool
	}{
		{"timeout", "", "command timed out after 6m0s", FailureTimeout, "timeout", "", false},
		{"navigation_timeout", "", "PageNavigationTimeoutError", FailureTimeout, "navigation_timeout", "", true},
		{"dangling_stdio", "", "error: exec: WaitDelay expired before I/O complete", FailureExecError, "dangling_stdio", "", false},
		{"browser_cors", "", "page.fetch uses browser CORS", FailureExecError, "browser_cors", "", true},
		{"stale_reference", "", "Stale ref: @2", FailureExecError, "stale_reference", "", true},
		{"connection_refused", "", "ERR_CONNECTION_REFUSED", FailureExecError, "connection_refused", "", true},
		{"transport_kind", "", "", FailureTransport, "transport", FailureTransport, false},
		{"timeout_kind", "", "", FailureTimeout, "timeout", FailureTimeout, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := JobResult{Status: Failed, FailureReason: tc.reason, FailureKind: tc.kind, Summary: tc.summary}
			if tc.plugin {
				r.Plugin = &PluginOutput{}
			}
			r.NormalizeOutcome()
			if r.ExitCode != -1 || r.FailureKind != tc.wantKind || r.FailureReason != tc.wantReason {
				t.Fatalf("got ExitCode=%d FailureKind=%q FailureReason=%q, want -1 %q %q",
					r.ExitCode, r.FailureKind, r.FailureReason, tc.wantKind, tc.wantReason)
			}
		})
	}
}

func TestValidShellAcceptsZsh(t *testing.T) {
	for _, sh := range []string{"", "auto", "pwsh", "powershell", "cmd", "sh", "bash", "zsh"} {
		if !ValidShell(sh) {
			t.Errorf("ValidShell(%q) = false, want true", sh)
		}
	}
	if ValidShell("fish") {
		t.Error("ValidShell(\"fish\") = true, want false")
	}
}
