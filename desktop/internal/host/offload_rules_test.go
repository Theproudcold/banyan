package host

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"banyan/internal/config"
)

func TestClientOffloadRules(t *testing.T) {
	for _, tc := range []struct {
		client     MCPClient
		relative   string
		standalone bool
	}{
		{Antigravity, ".gemini/config/rules/banyan-offload.md", true},
		{Codex, ".codex/AGENTS.md", false},
		{ClaudeCode, ".claude/CLAUDE.md", false},
		{GeminiCLI, ".gemini/GEMINI.md", false},
		{Cursor, ".cursor/rules/banyan-offload.mdc", true},
	} {
		t.Run(string(tc.client), func(t *testing.T) {
			home := t.TempDir()
			path := defaultOffloadRulePath(tc.client, home)
			if want := filepath.Join(home, filepath.FromSlash(tc.relative)); path != want {
				t.Fatalf("rule path = %q, want %q", path, want)
			}
			cfg := config.OffloadConfig{}
			want := RenderClientOffloadRule(tc.client, cfg)
			if !strings.Contains(want, cfg.Effective().RenderPolicySummary()) ||
				!strings.HasSuffix(want, OffloadRuleEnd+"\n") ||
				(tc.client == Cursor) != strings.HasPrefix(want, cursorOffloadFrontmatter+"\n\n") {
				t.Fatalf("unexpected client rule: %q", want)
			}
			if res, err := RemoveClientOffloadRule(tc.client, path); err != nil || res.Changed {
				t.Fatalf("remove missing rule = %+v, %v", res, err)
			}
			if res, err := SyncClientOffloadRule(tc.client, path, cfg); err != nil || !res.Changed || res.Removed || res.Path != path {
				t.Fatalf("sync new rule = %+v, %v", res, err)
			}
			assertOffloadRuleFile(t, path, want)
			if res, err := SyncClientOffloadRule(tc.client, path, cfg); err != nil || res.Changed {
				t.Fatalf("repeat sync = %+v, %v", res, err)
			}
			manual := config.OffloadConfig{Mode: config.OffloadManual}
			if res, err := SyncClientOffloadRule(tc.client, path, manual); err != nil || !res.Changed || !res.Removed {
				t.Fatalf("switch to manual = %+v, %v", res, err)
			}
			if tc.standalone {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("managed-only file still exists: %v", err)
				}
			} else {
				assertOffloadRuleFile(t, path, "")
			}

			userPrefix := "\ufeff# 用户规则\r\n\r\n保留 ego-browser 和 CodeGraph 规则。\r\n"
			userSuffix := "\r\n## 自己追加的规则\r\n保留尾部空格  \r\n"
			if tc.client == Cursor {
				userPrefix = "\ufeff---\r\nalwaysApply: true\r\ndescription: 用户自己的规则\r\n---\r\n\r\n" +
					strings.TrimPrefix(userPrefix, "\ufeff")
			}
			if err := os.WriteFile(path, []byte(userPrefix), 0o600); err != nil {
				t.Fatal(err)
			}
			if res, err := SyncClientOffloadRule(tc.client, path, cfg); err != nil || !res.Changed {
				t.Fatalf("append to user's file = %+v, %v", res, err)
			}
			block := strings.ReplaceAll(want[strings.Index(want, OffloadRuleBegin):], "\n", "\r\n")
			assertOffloadRuleFile(t, path, userPrefix+"\r\n"+block)
			if err := os.WriteFile(path, []byte(userPrefix+"\r\n"+block+userSuffix), 0o600); err != nil {
				t.Fatal(err)
			}

			cfg.Mode, cfg.CustomRules = config.OffloadAggressive, "先检查副机可用性。\n记录任务链接。"
			if res, err := SyncClientOffloadRule(tc.client, path, cfg); err != nil || !res.Changed {
				t.Fatalf("update rule = %+v, %v", res, err)
			}
			want = RenderClientOffloadRule(tc.client, cfg)
			block = strings.ReplaceAll(want[strings.Index(want, OffloadRuleBegin):], "\n", "\r\n")
			assertOffloadRuleFile(t, path, userPrefix+"\r\n"+block+userSuffix)
			if res, err := SyncClientOffloadRule(tc.client, path, cfg); err != nil || res.Changed {
				t.Fatalf("repeat update = %+v, %v", res, err)
			}
			disabled := false
			cfg.SyncClientRules = &disabled
			if res, err := SyncClientOffloadRule(tc.client, path, cfg); err != nil || !res.Removed {
				t.Fatalf("disable sync = %+v, %v", res, err)
			}
			assertOffloadRuleFile(t, path, userPrefix+userSuffix)
			if res, err := RemoveClientOffloadRule(tc.client, path); err != nil || res.Changed {
				t.Fatalf("repeat removal = %+v, %v", res, err)
			}
		})
	}
}

func TestClientOffloadProtectsMalformedAnchors(t *testing.T) {
	for _, client := range AllMCPClients() {
		t.Run(string(client), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rules.md")
			rule := RenderClientOffloadRule(client, config.OffloadConfig{})
			for _, broken := range []string{
				OffloadRuleBegin,
				OffloadRuleEnd,
				OffloadRuleEnd + "\n" + OffloadRuleBegin,
				rule + rule,
				"用户内容 " + OffloadRuleBegin + "\n" + OffloadRuleEnd,
			} {
				original := "# 用户内容\n\n" + broken + "\n\n保留这段文字。\n"
				if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
					t.Fatal(err)
				}
				for _, mode := range []string{config.OffloadAuto, config.OffloadManual} {
					if res, err := SyncClientOffloadRule(client, path, config.OffloadConfig{Mode: mode}); err == nil ||
						!strings.Contains(err.Error(), "锚点") || res.Changed {
						t.Fatalf("malformed anchors were accepted: %+v, %v", res, err)
					}
					assertOffloadRuleFile(t, path, original)
				}
			}
		})
	}

	path := filepath.Join(t.TempDir(), "rules.md")
	if _, err := SyncClientOffloadRule(Codex, path, config.OffloadConfig{CustomRules: OffloadRuleEnd}); err == nil {
		t.Fatal("custom text was allowed to introduce another managed anchor")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected rules created a file: %v", err)
	}
}

func assertOffloadRuleFile(t *testing.T, path, want string) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Fatalf("rule file = %q, want %q (%v)", got, want, err)
	}
}
