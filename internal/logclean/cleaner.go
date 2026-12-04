// Package logclean condenses command output while keeping raw logs available.
package logclean

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

const DefaultMaxOutputBytes = 4096

type CleanResult struct {
	Summary         string
	ErrorHighlights []string
	RawBytes        uint64
	ReturnedBytes   uint64
	SavedBytes      uint64
	TotalLines      int
	Truncated       bool
}

func CleanAndSummarize(command string, raw []byte, maxBytes int) CleanResult {
	result, _ := CleanReader(command, bytes.NewReader(raw), maxBytes)
	return result
}

// CleanReader scans the entire log with bounded memory, including during long runs.
func CleanReader(command string, raw io.Reader, maxBytes int) (CleanResult, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxOutputBytes
	}
	result := CleanResult{}
	tools := strings.Fields(strings.ToLower(command))
	detect := func(line string) bool { return diagnostic(tools, line) }
	var full, head strings.Builder
	var tail []string
	var tailBytes int
	overflow := false
	var last string
	var count int
	var highlightBytes int

	emit := func(line string, repeat int) {
		if repeat > 1 {
			line += fmt.Sprintf(" (repeated %d times)", repeat)
		}
		if !overflow {
			separator := ""
			if full.Len() > 0 {
				separator = "\n"
			}
			if full.Len()+len(separator)+len(line) > maxBytes {
				overflow = true
			} else {
				full.WriteString(separator)
				full.WriteString(line)
			}
		}
		if head.Len() < maxBytes/3 {
			if head.Len() > 0 {
				head.WriteByte('\n')
			}
			head.WriteString(Limit(line, maxBytes/3-head.Len()))
		}
		if len(line) >= maxBytes {
			tail, tailBytes = nil, 0
			line = tailFor(line, maxBytes-1)
		}
		tail = append(tail, line)
		tailBytes += len(line) + 1
		for tailBytes > maxBytes {
			tailBytes -= len(tail[0]) + 1
			tail = tail[1:]
		}
	}
	onLine := func(line string) {
		result.TotalLines++
		line = strings.TrimRight(line, " \t")
		if len(result.ErrorHighlights) < 15 && detect(line) {
			highlight := Limit(strings.TrimSpace(line), min(240, maxBytes/3-highlightBytes))
			if highlight != "" && !slices.Contains(result.ErrorHighlights, highlight) {
				result.ErrorHighlights = append(result.ErrorHighlights, highlight)
				highlightBytes += len(highlight)
			}
		}
		if count > 0 && line != last {
			emit(last, count)
			count = 0
		}
		last, count = line, count+1
	}

	total, clipped, err := scanLog(raw, max(8192, min(maxBytes, 1<<20)), onLine)
	if count > 0 {
		emit(last, count)
	}
	result.RawBytes = total
	summaryBudget := maxBytes - highlightBytes
	if !overflow && !clipped && full.Len() <= summaryBudget {
		result.Summary = strings.TrimSpace(full.String())
	} else {
		result.Truncated = true
		const omission = "… log truncated …"
		if summaryBudget < len(omission)+3 {
			result.Summary = Limit(full.String(), summaryBudget)
			if result.Summary == "" {
				result.Summary = Limit(strings.Join(tail, "\n"), summaryBudget)
			}
		} else {
			contentBudget := summaryBudget - len(omission) - 3
			highlights := strings.Join(result.ErrorHighlights, "\n")
			errorsBudget := min(contentBudget/2, len(highlights))
			headPart := Limit(head.String(), (contentBudget-errorsBudget)/2)
			errorsPart := Limit(highlights, errorsBudget)
			tailPart := tailFor(strings.Join(tail, "\n"), contentBudget-len(headPart)-len(errorsPart))
			var sections []string
			if headPart != "" {
				sections = append(sections, strings.TrimSpace(headPart))
			}
			if errorsPart != "" && !strings.Contains(headPart, errorsPart) && !strings.Contains(tailPart, errorsPart) {
				sections = append(sections, strings.TrimSpace(errorsPart))
			}
			sections = append(sections, omission)
			if tailPart != "" {
				sections = append(sections, strings.TrimSpace(tailPart))
			}
			result.Summary = strings.Join(sections, "\n")
		}
	}
	result.ReturnedBytes = uint64(len(result.Summary) + highlightBytes)
	result.SavedBytes = result.RawBytes - min(result.RawBytes, result.ReturnedBytes)
	return result, err
}

// Limit takes a byte-bounded UTF-8 prefix.
func Limit(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(value) <= limit {
		return value
	}
	for limit > 0 && !utf8.RuneStart(value[limit]) {
		limit--
	}
	return value[:limit]
}

func tailFor(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(value) <= limit {
		return value
	}
	start := len(value) - limit
	for start < len(value) && !utf8.RuneStart(value[start]) {
		start++
	}
	return value[start:]
}

func scanLog(raw io.Reader, lineLimit int, onLine func(string)) (uint64, bool, error) {
	const (
		text = iota
		escape
		csi
		osc
		oscEscape
	)
	reader := bufio.NewReaderSize(raw, 64<<10)
	line := make([]byte, 0, min(lineLimit, 8192))
	state := text
	tailCursor, tailStart := 0, lineLimit/2
	var bytesRead uint64
	var carriageReturn, clipped, lineClipped bool
	emit := func() {
		preview := string(line)
		if lineClipped {
			preview = string(line[:tailStart]) + " … " + string(line[tailStart+tailCursor:]) + string(line[tailStart:tailStart+tailCursor])
		}
		onLine(strings.ToValidUTF8(preview, ""))
		clipped = clipped || lineClipped
		line = line[:0]
		tailCursor = 0
		carriageReturn, lineClipped = false, false
	}
	consume := func(chunk []byte) {
		for _, b := range chunk {
			switch state {
			case escape:
				switch b {
				case '[':
					state = csi
				case ']':
					state = osc
				default:
					state = text
				}
				continue
			case csi:
				if b >= 0x40 && b <= 0x7e {
					state = text
				}
				continue
			case osc:
				switch b {
				case 0x07:
					state = text
				case 0x1b:
					state = oscEscape
				}
				continue
			case oscEscape:
				if b == '\\' || b == 0x07 {
					state = text
				} else {
					state = osc
				}
				continue
			}
			switch b {
			case 0x1b:
				state = escape
			case '\r':
				carriageReturn = true
			case '\n':
				emit()
			default:
				if carriageReturn {
					line = line[:0]
					tailCursor = 0
					carriageReturn, lineClipped = false, false
				}
				if len(line) < lineLimit {
					line = append(line, b)
				} else {
					lineClipped = true
					line[tailStart+tailCursor] = b
					tailCursor = (tailCursor + 1) % (lineLimit - tailStart)
				}
			}
		}
	}
	for {
		chunk, err := reader.ReadSlice('\n')
		bytesRead += uint64(len(chunk))
		if state == text && !carriageReturn && len(line) == 0 && !lineClipped &&
			len(chunk) > 0 && (err == nil || err == io.EOF) {
			body := chunk
			if err == nil {
				body = chunk[:len(chunk)-1]
			}
			if len(body) <= lineLimit && bytes.IndexByte(body, 0x1b) < 0 && bytes.IndexByte(body, '\r') < 0 {
				onLine(strings.ToValidUTF8(string(body), ""))
				if err == io.EOF {
					return bytesRead, clipped, nil
				}
				continue
			}
		}
		consume(chunk)
		if err == nil || err == bufio.ErrBufferFull {
			continue
		}
		if len(line) != 0 || lineClipped {
			emit()
		}
		if err == io.EOF {
			err = nil
		}
		return bytesRead, clipped, err
	}
}

var sourceLocation = regexp.MustCompile(`:\d+:\d+:\s`)

func diagnostic(command []string, line string) bool {
	line = strings.ToLower(strings.TrimSpace(line))
	for _, prefix := range []string{"error", "fatal:", "panic:", "fail", "--- fail", "assertionerror", "traceback ", "npm err!", "npm error", "err_pnpm_", "test suite failed", "stderr:"} {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	if len(command) == 0 {
		return false
	}
	tool := commandName(command[0])
	switch tool {
	case "git":
		if len(command) < 2 || (command[1] != "status" && command[1] != "diff") {
			return false
		}
		return strings.HasPrefix(line, "diff --git ") || strings.HasPrefix(line, "unmerged paths") ||
			strings.HasPrefix(line, "both modified:") || strings.HasPrefix(line, "modified:") ||
			strings.HasPrefix(line, "deleted:") || strings.Contains(line, "conflict")
	case "go", "npm", "pnpm", "vitest", "jest", "pytest", "cargo", "tsc", "pipeline":
		return strings.Contains(line, "error ts") || strings.Contains(line, ": error") ||
			strings.Contains(line, " failed") || strings.Contains(line, "test result: failed") ||
			strings.Contains(line, "assert ") || strings.HasPrefix(line, "[build failed]") ||
			strings.Contains(line, "exception:") || strings.HasPrefix(line, "× ") ||
			((tool == "go" || tool == "pipeline") && sourceLocation.MatchString(line)) ||
			((tool == "pytest" || tool == "pipeline") && strings.HasPrefix(line, "e "))
	}
	return false
}

func commandName(path string) string {
	name := strings.ToLower(filepath.Base(path))
	for _, suffix := range []string{".exe", ".cmd", ".bat"} {
		name = strings.TrimSuffix(name, suffix)
	}
	return name
}

func MaybeWrapRTK(useRTK bool, command string, args []string) (string, []string) {
	if !useRTK {
		return command, args
	}
	name := commandName(command)
	switch name {
	case "go", "git", "cargo", "npm", "pnpm":
		if len(args) == 0 || !slices.Contains([]string{"test", "status", "diff", "build", "check", "lint"}, args[0]) {
			return command, args
		}
	case "vitest", "jest", "pytest", "tsc":
	default:
		return command, args
	}
	rtk, err := exec.LookPath("rtk")
	if err != nil {
		return command, args
	}
	return rtk, append([]string{name}, args...)
}
