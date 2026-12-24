package logclean

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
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

func TestLogScannerMatchesBytewiseReference(t *testing.T) {
	const bufferSize = 64 << 10
	for _, tc := range []struct {
		name, input string
		limit       int
	}{
		{name: "plain long log", input: strings.Repeat("compile package\n\nlink binary\n", 12000), limit: 8192},
		{name: "ANSI and carriage returns", input: "10%\r\x1b[32m100%\x1b[0m\r\n\x1b]title\nignored\x07text\n\x1b]link\x1bXignored\x1b\\last\nold\r", limit: 8192},
		{name: "split CSI", input: strings.Repeat("a", bufferSize-1) + "\x1b[31mred\x1b[0m\nplain\n", limit: bufferSize + 8},
		{name: "split CSI overwrite", input: "pulling 1%\x1b[1Gpulling 50%\x1b[2Kpulling 100%\nfinal\n", limit: 8192},
		{name: "split OSC terminator", input: "\x1b]" + strings.Repeat("x", bufferSize-3) + "\x1b\\text\n", limit: 8192},
		{name: "split CRLF", input: strings.Repeat("x", bufferSize-1) + "\r\nnew", limit: bufferSize},
		{name: "exact buffer with no newline", input: strings.Repeat("x", bufferSize), limit: bufferSize},
		{name: "no trailing newline and invalid UTF-8", input: "first\xff\n\nlast\xff\xfe界", limit: 8192},
		{name: "clipped head and tail", input: "HEAD界" + strings.Repeat("0123456789", 20000) + "界TAIL\nfinal", limit: 8193},
		{name: "clipped progress overwritten", input: strings.Repeat("x", bufferSize+1) + "\rfinished\n", limit: 8192},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, wantClipped := scanLogBytewiseReference(tc.input, tc.limit)
			input := []byte(tc.input)
			for _, size := range []int{1, 7, bufferSize, len(input)} {
				scanner := logScanner{lineLimit: tc.limit}
				var got []string
				onLine := func(line string) { got = append(got, line) }
				for chunk := range slices.Chunk(input, size) {
					scanner.write(chunk, onLine)
				}
				scanner.finish(onLine)
				if !slices.Equal(got, want) || scanner.bytesRead != uint64(len(input)) || scanner.clipped != wantClipped {
					t.Fatalf("chunk %d: scan returned %d lines, %d bytes, clipped=%t; want %d lines, %d bytes, clipped=%t",
						size, len(got), scanner.bytesRead, scanner.clipped, len(want), len(input), wantClipped)
				}
			}
		})
	}
}

func TestStreamCleanerChunkEquivalence(t *testing.T) {
	const command = "go test ./..."
	raw := []byte("plain line\n\nrepeat  \nrepeat\t\nrepeat\n" +
		"\x1b[32mcolor\x1b[0m\r\n\x1b]hidden title\nstill hidden\x07visible\n" +
		"\x1b]8;;url\x1b\\link\x1b]8;;\x1b\\\n" +
		"progress 1%\r\x1b[2Kprogress 100%\r\n" +
		"./main.go:4:2: undefined: missing\n中文🙂\xff\xfe尾\n" +
		"LONG HEAD " + strings.Repeat("界🙂", 11000) + " LONG TAIL\n" +
		"successful cleanup\n尾部🙂\n尾部🙂")

	for _, budget := range []int{0, 32, 4096, 128 << 10} {
		t.Run(fmt.Sprintf("budget_%d", budget), func(t *testing.T) {
			want, err := CleanReader(command, iotest.DataErrReader(bytes.NewReader(raw)), budget)
			if err != nil || want.RawBytes != uint64(len(raw)) {
				t.Fatalf("CleanReader returned %d bytes, err=%v", want.RawBytes, err)
			}
			if got := CleanAndSummarize(command, raw, budget); !reflect.DeepEqual(got, want) {
				t.Fatalf("CleanAndSummarize differs from CleanReader: got %+v, want %+v", got, want)
			}
			for _, size := range []int{1, 3, 7, 64, 4 << 10, 64 << 10, len(raw)} {
				t.Run(fmt.Sprintf("chunk_%d", size), func(t *testing.T) {
					cleaner := NewStreamCleaner(command, budget)
					for chunk := range slices.Chunk(raw, size) {
						if n, err := cleaner.Write(chunk); n != len(chunk) || err != nil {
							t.Fatalf("Write returned %d, %v for %d bytes", n, err, len(chunk))
						}
					}
					for range 2 {
						if got := cleaner.Finish(); !reflect.DeepEqual(got, want) {
							t.Fatalf("Finish differs from CleanReader: got %+v, want %+v", got, want)
						}
					}
				})
			}
		})
	}
}

func TestCleanReaderFinishesAfterReadError(t *testing.T) {
	const raw = "first\n\x1b[32mpartial"
	readErr := errors.New("build log interrupted")
	reader := io.MultiReader(strings.NewReader(raw), iotest.ErrReader(readErr))
	got, err := CleanReader("go test", reader, 0)
	if want := CleanAndSummarize("go test", []byte(raw), 0); err != readErr || !reflect.DeepEqual(got, want) {
		t.Fatalf("CleanReader returned %+v, %v; want %+v, %v", got, err, want, readErr)
	}
}

// The reference keeps whole lines so the expected clipping is independent of the scanner's ring buffer.
func scanLogBytewiseReference(input string, limit int) (lines []string, clipped bool) {
	const (
		text = iota
		escape
		csi
		osc
		oscEscape
	)
	state := text
	var line []byte
	var csiBuf []byte
	var overwrite bool
	emit := func() {
		var preview string
		if len(line) > limit {
			clipped = true
			head := limit / 2
			preview = string(line[:head]) + " … " + string(line[len(line)-(limit-head):])
		} else {
			preview = string(line)
		}
		lines = append(lines, strings.ToValidUTF8(preview, ""))
		line, overwrite = line[:0], false
	}
	for i := range len(input) {
		b := input[i]
		switch state {
		case escape:
			switch b {
			case '[':
				state = csi
				csiBuf = csiBuf[:0]
			case ']':
				state = osc
			default:
				state = text
			}
		case csi:
			if b >= '@' && b <= '~' {
				param := string(csiBuf)
				if (b == 'G' && (param == "" || param == "0" || param == "1")) || (b == 'K' && param == "2") {
					overwrite = true
				}
				state = text
			} else if len(csiBuf) < 16 {
				csiBuf = append(csiBuf, b)
			}
		case osc:
			if b == '\a' {
				state = text
			} else if b == '\x1b' {
				state = oscEscape
			}
		case oscEscape:
			state = osc
			if b == '\\' || b == '\a' {
				state = text
			}
		case text:
			switch b {
			case '\x1b':
				state = escape
			case '\r':
				overwrite = true
			case '\n':
				emit()
			default:
				if overwrite {
					line, overwrite = line[:0], false
				}
				line = append(line, b)
			}
		}
	}
	if len(line) > 0 {
		emit()
	}
	return lines, clipped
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
		{"pwsh", "[FAIL] 05 S9 gate failed"},
		{"pwsh tsc", "apps/server/src/app.ts(1,2): error TS2322: mismatch"},
		{"bash docker", "failed to solve: process exit code: 1"},
	} {
		t.Run(tt.command, func(t *testing.T) {
			result := CleanAndSummarize(tt.command, []byte(tt.output), 0)
			if !slices.Equal(result.ErrorHighlights, []string{strings.TrimSpace(tt.output)}) {
				t.Fatalf("expected %q, got %v", tt.output, result.ErrorHighlights)
			}
		})
	}
}

func TestCleanerCSIOverwriteAndTracebackPriority(t *testing.T) {
	progress := "pulling manifest ⠋\x1b[1Gpulling manifest ⠙\x1b[2Kdone\n"
	got := CleanAndSummarize("bash docker", []byte(progress), 0)
	if got.Summary != "done" || got.TotalLines != 1 {
		t.Fatalf("expected progress overwrite to collapse, got %+v", got)
	}
	tb := "Traceback (most recent call last):\n  File \"a.py\", line 1, in <module>\njinja2.exceptions.UndefinedError: 'x' is undefined\n"
	gotTB := CleanAndSummarize("pwsh python", []byte(tb), 0)
	if len(gotTB.ErrorHighlights) < 2 || !strings.HasPrefix(gotTB.ErrorHighlights[0], "jinja2.exceptions.UndefinedError") {
		t.Fatalf("expected root exception first in highlights, got %v", gotTB.ErrorHighlights)
	}
	longTB := "HEAD start\n" + strings.Repeat("build step output padding line\n", 200) + tb + strings.Repeat("tail padding line\n", 50)
	gotLongTB := CleanAndSummarize("pwsh python", []byte(longTB), 1024)
	if len(gotLongTB.ErrorHighlights) < 2 || !strings.HasPrefix(gotLongTB.ErrorHighlights[0], "jinja2.exceptions.UndefinedError") ||
		!strings.Contains(gotLongTB.Summary, "jinja2.exceptions.UndefinedError") {
		t.Fatalf("expected truncated summary and highlights to prioritize root exception, got %+v", gotLongTB)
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

func TestUnterminatedEscapeSequencesDoNotBlindCleaner(t *testing.T) {
	for _, tc := range []struct{ name, input string }{
		{"csi", "start\n\x1b[38;5\nERROR: boom after csi\n"},
		{"csi-long", "start\n\x1b[" + strings.Repeat("1;", 200) + "ERROR: boom after long csi\n"},
		{"osc", "start\n\x1b]" + strings.Repeat("a", maxOSCLen+16) + "\nERROR: boom after osc\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := CleanAndSummarize("cmd", []byte(tc.input), 4096)
			if !strings.Contains(res.Summary, "ERROR: boom") {
				t.Fatalf("cleaner blinded by %s: summary=%q", tc.name, res.Summary)
			}
		})
	}
}
