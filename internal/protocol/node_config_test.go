package protocol

import (
	"encoding/json"
	"testing"
)

func TestNodeAgentSettingArgumentPresence(t *testing.T) {
	for _, tc := range []struct {
		setting NodeAgentSetting
		want    string
	}{
		{NodeAgentSetting{}, `{}`},
		{NodeAgentSetting{Enabled: new(false), Args: []string{}}, `{"enabled":false,"args":[]}`},
		{NodeAgentSetting{Args: []string{"--flag"}}, `{"args":["--flag"]}`},
	} {
		raw, err := json.Marshal(tc.setting)
		if err != nil || string(raw) != tc.want {
			t.Fatalf("setting JSON = %s (%v), want %s", raw, err, tc.want)
		}
		var decoded NodeAgentSetting
		if err := json.Unmarshal(raw, &decoded); err != nil || (decoded.Args == nil) != (tc.setting.Args == nil) {
			t.Fatalf("decoded %#v (%v)", decoded, err)
		}
	}
}
