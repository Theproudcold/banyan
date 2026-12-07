package host

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"banyan/internal/config"
)

const (
	OffloadRuleBegin = "<!-- banyan:offload:begin -->"
	OffloadRuleEnd   = "<!-- banyan:offload:end -->"

	cursorOffloadFrontmatter = "---\nalwaysApply: true\n---"
)

type OffloadRuleSyncResult struct {
	Path    string
	Changed bool
	Removed bool
}

func DefaultOffloadRulePath(client MCPClient) string {
	homeDir, _ := os.UserHomeDir()
	return defaultOffloadRulePath(client, homeDir)
}

func defaultOffloadRulePath(client MCPClient, homeDir string) string {
	if homeDir == "" {
		return ""
	}
	switch client {
	case Antigravity:
		return filepath.Join(homeDir, ".gemini", "config", "rules", "banyan-offload.md")
	case Codex:
		return filepath.Join(homeDir, ".codex", "AGENTS.md")
	case ClaudeCode:
		return filepath.Join(homeDir, ".claude", "CLAUDE.md")
	case GeminiCLI:
		return filepath.Join(homeDir, ".gemini", "GEMINI.md")
	case Cursor:
		return filepath.Join(homeDir, ".cursor", "rules", "banyan-offload.mdc")
	default:
		return ""
	}
}

func RenderClientOffloadRule(client MCPClient, cfg config.OffloadConfig) string {
	block := OffloadRuleBegin + "\n\n" + cfg.Effective().RenderPolicySummary() + "\n\n" + OffloadRuleEnd + "\n"
	if client == Cursor {
		return cursorOffloadFrontmatter + "\n\n" + block
	}
	return block
}

var offloadRulesMu sync.Mutex

func SyncClientOffloadRule(client MCPClient, rulePath string, cfg config.OffloadConfig) (OffloadRuleSyncResult, error) {
	if !cfg.ShouldSyncClientRules() || cfg.Effective().Mode == config.OffloadManual {
		return RemoveClientOffloadRule(client, rulePath)
	}
	if err := cfg.Validate(); err != nil {
		return OffloadRuleSyncResult{Path: rulePath}, err
	}
	rule := RenderClientOffloadRule(client, cfg)
	if strings.Count(rule, OffloadRuleBegin) != 1 || strings.Count(rule, OffloadRuleEnd) != 1 {
		return OffloadRuleSyncResult{Path: rulePath}, errors.New("自定义规则包含 Banyan 分流规则锚点")
	}
	return editClientOffloadRule(client, rulePath, rule)
}

func RemoveClientOffloadRule(client MCPClient, rulePath string) (OffloadRuleSyncResult, error) {
	return editClientOffloadRule(client, rulePath, "")
}

func editClientOffloadRule(client MCPClient, rulePath, rule string) (OffloadRuleSyncResult, error) {
	result := OffloadRuleSyncResult{Path: rulePath}
	if rulePath == "" {
		return result, errors.New("无法定位客户端分流规则文件")
	}
	offloadRulesMu.Lock()
	defer offloadRulesMu.Unlock()

	info, err := os.Lstat(rulePath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if rule == "" {
			return result, nil
		}
	case err != nil:
		return result, err
	case !info.Mode().IsRegular():
		return result, fmt.Errorf("分流规则路径 %s 须指向普通文件", rulePath)
	}

	var raw []byte
	if info != nil {
		raw, err = os.ReadFile(rulePath)
		if err != nil {
			return result, err
		}
	}
	original := string(raw)
	content, bom := original, ""
	if withoutBOM, ok := strings.CutPrefix(content, "\ufeff"); ok {
		content, bom = withoutBOM, "\ufeff"
	}
	begin, end, err := offloadBlockBounds(content)
	if err != nil {
		return result, fmt.Errorf("分流规则文件 %s：%w", rulePath, err)
	}

	newline := "\n"
	if index := strings.IndexByte(content, '\n'); index > 0 && content[index-1] == '\r' {
		newline = "\r\n"
	}
	var updated string
	var removeFile bool
	if rule == "" {
		if begin < 0 {
			return result, nil
		}
		before, after := content[:begin], content[end:]
		prefix := strings.TrimSpace(strings.ReplaceAll(before, "\r\n", "\n"))
		onlyManaged := strings.TrimSpace(after) == "" &&
			(prefix == "" || client == Cursor && prefix == cursorOffloadFrontmatter)
		removeFile = (client == Antigravity || client == Cursor) && onlyManaged
		updated = withoutOffloadBlock(before, after, newline)
	} else {
		rule = strings.ReplaceAll(strings.ReplaceAll(rule, "\r\n", "\n"), "\n", newline)
		block := rule[strings.Index(rule, OffloadRuleBegin):]
		switch {
		case begin >= 0:
			updated = content[:begin] + strings.TrimSuffix(block, newline) + content[end:]
		case strings.TrimSpace(content) == "":
			updated = rule
		default:
			separator := ""
			if !strings.HasSuffix(content, newline+newline) {
				separator = newline
				if !strings.HasSuffix(content, newline) {
					separator += newline
				}
			}
			updated = content + separator + block
		}
	}
	updated = bom + updated
	if !removeFile && updated == original {
		return result, nil
	}
	current, err := os.ReadFile(rulePath)
	if info == nil && !errors.Is(err, os.ErrNotExist) || info != nil && (err != nil || string(current) != original) {
		return result, errors.New("分流规则文件已在其他程序中更改，请重试")
	}
	if removeFile {
		err = os.Remove(rulePath)
	} else {
		err = replaceFile(rulePath, []byte(updated))
	}
	if err != nil {
		return result, err
	}
	result.Changed, result.Removed = true, rule == ""
	return result, nil
}

// offloadBlockBounds leaves the end marker's line ending outside the block.
func offloadBlockBounds(content string) (begin, end int, err error) {
	begin, endMarker := strings.Index(content, OffloadRuleBegin), strings.Index(content, OffloadRuleEnd)
	if begin < 0 && endMarker < 0 {
		return -1, -1, nil
	}
	if begin >= 0 && endMarker > begin &&
		strings.Count(content, OffloadRuleBegin) == 1 && strings.Count(content, OffloadRuleEnd) == 1 &&
		offloadMarkerLine(content, begin, OffloadRuleBegin) && offloadMarkerLine(content, endMarker, OffloadRuleEnd) {
		return begin, endMarker + len(OffloadRuleEnd), nil
	}
	return -1, -1, errors.New("Banyan 分流规则锚点缺失、重复或位置无效")
}

func offloadMarkerLine(content string, start int, marker string) bool {
	after := content[start+len(marker):]
	return (start == 0 || content[start-1] == '\n') &&
		(after == "" || strings.HasPrefix(after, "\n") || strings.HasPrefix(after, "\r\n"))
}

func withoutOffloadBlock(before, after, newline string) string {
	after = strings.TrimPrefix(strings.TrimPrefix(after, "\r"), "\n")
	switch {
	case strings.TrimSpace(before) == "":
		return strings.TrimLeft(after, "\r\n")
	case strings.TrimSpace(after) == "":
		trimmed := strings.TrimRight(before, "\r\n")
		ending := before[len(trimmed):]
		// Keep the line ending of the last remaining line.
		return trimmed + ending[:strings.IndexByte(ending, '\n')+1]
	case strings.HasSuffix(before, newline+newline):
		after = strings.TrimLeft(after, "\r\n")
	}
	return before + after
}
