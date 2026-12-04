package logclean

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCleanerStripsEscapesCollapsesProgressAndFolds(t *testing.T) {
	raw := "\x1b[31mstart\x1b[0m\r\n" +
		"10%\r70%\x1b[2K\r100% complete\r\n" +
		"\x1b]0;terminal title\x07\x1b]8;;https://example.invalid\x1b\\link\x1b]8;;\x1b\\\n" +
		"same\nsame\nsame\n--- FAIL: TestBroken (0.01s)\n"
	result := CleanAndSummarize("go test ./...", []byte(raw), 0)
	want := "start\n100% complete\nlink\nsame (repeated 3 times)\n--- FAIL: TestBroken (0.01s)"
	if result.Summary != want || result.TotalLines != 7 || result.RawBytes != uint64(len(raw)) {
		t.Fatalf("unexpected cleaning result: %+v", result)
	}
	if !slices.Equal(result.ErrorHighlights, []string{"--- FAIL: TestBroken (0.01s)"}) {
		t.Fatalf("highlight = %q", result.ErrorHighlights)
	}
}

func TestCommandAwareDiagnostics(t *testing.T) {
	for _, tt := range []struct{ command, output string }{
		{"go test", "./main.go:4:2: undefined: missing"},
		{"npm test", "npm error code ELIFECYCLE"},
		{"pnpm test", "ERR_PNPM_RECURSIVE_RUN_FIRST_FAIL"},
		{"vitest", " × renders without error"},
		{"jest", " FAIL  app.test.js"},
		{"pytest", "E       ValueError: invalid item"},
		{"cargo test", "test parse ... FAILED"},
		{"tsc", "main.ts(1,2): error TS2322: invalid assignment"},
		{"git status", "    both modified: main.go"},
		{"git diff", "diff --git a/main.go b/main.go"},
	} {
		t.Run(tt.command, func(t *testing.T) {
			result := CleanAndSummarize(tt.command, []byte(tt.output), 0)
			if !slices.Equal(result.ErrorHighlights, []string{strings.TrimSpace(tt.output)}) {
				t.Fatalf("expected %q, got %v", tt.output, result.ErrorHighlights)
			}
		})
	}
}

func TestHardOutputBudgetKeepsHeadFailureAndTail(t *testing.T) {
	var log strings.Builder
	log.WriteString("HEAD starting tests\n")
	for i := range 500 {
		if i == 250 {
			log.WriteString("fatal: important middle diagnostic\n")
		}
		fmt.Fprintf(&log, "building component %03d %s\n", i, strings.Repeat("界", 20))
	}
	log.WriteString("TAIL last completed action\n")
	result := CleanAndSummarize("go test", []byte(log.String()), 0)
	for _, wanted := range []string{"HEAD starting tests", "fatal: important middle diagnostic", "TAIL last completed action", "log truncated"} {
		if !strings.Contains(result.Summary, wanted) {
			t.Errorf("summary lacks %q", wanted)
		}
	}
	if !utf8.ValidString(result.Summary) || len(result.Summary) > 4096 || result.ReturnedBytes > 4096 ||
		result.RawBytes != uint64(log.Len()) || result.RawBytes != result.ReturnedBytes+result.SavedBytes || result.TotalLines != 503 {
		t.Fatalf("invalid result metrics: summary %d bytes, raw %d, returned %d, saved %d, lines %d",
			len(result.Summary), result.RawBytes, result.ReturnedBytes, result.SavedBytes, result.TotalLines)
	}
	for budget := 1; budget <= 50; budget++ {
		got := CleanAndSummarize("go test", []byte(log.String()), budget)
		if got.ReturnedBytes > uint64(budget) || !utf8.ValidString(got.Summary) {
			t.Fatalf("invalid UTF-8 or exceeded %d bytes", budget)
		}
	}
}

func TestArtifactSliceGrepAndLimit(t *testing.T) {
	dir := t.TempDir()
	store, err := NewArtifactStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte("initial\r\nWARN 12\nignore\nWARN 13 [\nWARN 14")
	if err := store.SaveText("output-1", raw); err != nil {
		t.Fatal(err)
	}
	got, err := store.ReadSlice("output-1", 3, 1, `WARN \d+`)
	if err != nil || !slices.Equal(got.Lines, []string{"WARN 13 ["}) || got.TotalLines != 5 || !got.Truncated {
		t.Fatalf("unexpected slice: %+v, %v", got, err)
	}
	got, err = store.ReadSlice("output-1", 1, 100, "[")
	if err != nil || !slices.Equal(got.Lines, []string{"WARN 13 ["}) || got.Truncated {
		t.Fatalf("invalid-regex literal fallback: %+v, %v", got, err)
	}
	if err := store.SaveText("many", []byte(strings.Repeat("line\n", 250)+strings.Repeat("x", 10<<10))); err != nil {
		t.Fatal(err)
	}
	got, err = store.ReadSlice("many", 1, 400, "")
	if err != nil || len(got.Lines) != 200 || got.TotalLines != 251 || !got.Truncated {
		t.Fatalf("caps not enforced: %d lines, %d total, truncated=%v, err=%v", len(got.Lines), got.TotalLines, got.Truncated, err)
	}
	got, err = store.ReadSlice("many", 251, 1, "")
	if err != nil || len(got.Lines) != 1 || len(got.Lines[0]) != maxSliceLineBytes || !got.Truncated {
		t.Fatalf("long line guard failed, err=%v", err)
	}
	for _, id := range []string{"../bad", `folder\bad`, "foo:stream", ".", "/absolute", "a.log"} {
		if err := store.SaveText(id, []byte("must not write")); err == nil {
			t.Fatalf("unsafe ID accepted: %q", id)
		}
	}
}

func TestHardBudgetKeepsEndOfLongLine(t *testing.T) {
	result := CleanAndSummarize("command", []byte("HEAD "+strings.Repeat("x", 100000)+" TAIL"), 4096)
	if !strings.HasPrefix(result.Summary, "HEAD ") || !strings.HasSuffix(result.Summary, " TAIL") ||
		result.ReturnedBytes > 4096 || result.TotalLines != 1 {
		t.Fatalf("long line lost head or tail (summary %d bytes)", len(result.Summary))
	}
}

func TestImageBudgetSpillsRawImage(t *testing.T) {
	dir := t.TempDir()
	store, err := NewArtifactStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte{0x89}, DefaultMaxImageBytes+1)
	small, err := store.GuardImage(data[:DefaultMaxImageBytes], "image/png", "small", 0)
	if err != nil || len(small.Data) != DefaultMaxImageBytes || small.ArtifactID != "" {
		t.Fatalf("image at budget should be inline, err=%v", err)
	}
	large, err := store.GuardImage(data, "image/png", "large", 0)
	if err != nil || large.ArtifactID != "large" || len(large.Data) != 0 || !strings.Contains(large.Notice, "large.png") {
		t.Fatalf("oversized image result: %+v, %v", large, err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "artifacts", "large.png"))
	if err != nil || !bytes.Equal(raw, data) {
		t.Fatalf("image artifact differs, err=%v", err)
	}
}
