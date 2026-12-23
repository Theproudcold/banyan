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
