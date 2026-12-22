package protocol

import "testing"

func TestOutcomeClassification(t *testing.T) {
	for _, tc := range []struct {
		status, summary, want string
		plugin                bool
	}{
		{Failed, "command timed out after 6m0s", "timeout", false}, {Cancelled, "", "cancelled", false},
		{Failed, "page.fetch uses browser CORS", "browser_cors", true}, {Failed, "Stale ref: @2", "stale_reference", true},
		{Failed, "PageNavigationTimeoutError", "navigation_timeout", true}, {Failed, "ERR_CONNECTION_REFUSED", "connection_refused", true},
	} {
		r := JobResult{Status: tc.status, Summary: tc.summary}
		if tc.plugin {
			r.Plugin = &PluginOutput{}
		}
		r.NormalizeOutcome()
		r.NormalizeOutcome()
		if r.ExitCode == 0 || r.RawExitCode == nil || *r.RawExitCode != 0 || r.FailureReason != tc.want || tc.plugin && r.RecoveryHint == "" {
			t.Errorf("%+v", r)
		}
	}
}
