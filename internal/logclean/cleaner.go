// Package logclean condenses command output while keeping raw logs available.
package logclean

import (
	"bytes"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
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
	cleaner := NewStreamCleaner(command, maxBytes)
	_, _ = cleaner.Write(raw)
	return cleaner.Finish()
}

var cleanReadBuffers = sync.Pool{New: func() any { return new([64 << 10]byte) }}

// CleanReader scans the entire log with bounded memory, including during long runs.
func CleanReader(command string, raw io.Reader, maxBytes int) (CleanResult, error) {
	cleaner := NewStreamCleaner(command, maxBytes)
	buffer := cleanReadBuffers.Get().(*[64 << 10]byte)
	defer cleanReadBuffers.Put(buffer)

	emptyReads := 0
	for {
		n, err := raw.Read(buffer[:])
		if n > 0 {
			_, _ = cleaner.Write(buffer[:n])
			emptyReads = 0
		} else {
			emptyReads++
		}
		switch {
		case err == io.EOF:
			return cleaner.Finish(), nil
		case err != nil:
			return cleaner.Finish(), err
		case emptyReads == 100:
			return cleaner.Finish(), io.ErrNoProgress
		}
	}
}

// StreamCleaner incrementally condenses a log with bounded memory.
// Calls to Write and Finish must be serialized.
type StreamCleaner struct {
	scanner        logScanner
	maxBytes       int
	tools          []string
	result         CleanResult
	full, head     strings.Builder
	tail           []string
	tailBytes      int
	overflow       bool
	last           string
	count          int
	highlightBytes int
	finished       bool
}

// NewStreamCleaner starts a log summary with the given command and byte budget.
func NewStreamCleaner(command string, maxBytes int) *StreamCleaner {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxOutputBytes
	}
	return &StreamCleaner{
		scanner:  logScanner{lineLimit: max(8192, min(maxBytes, 1<<20))},
		maxBytes: maxBytes,
		tools:    strings.Fields(strings.ToLower(command)),
	}
}

// Write accepts the entire chunk. Writes after Finish are discarded.
func (c *StreamCleaner) Write(p []byte) (int, error) {
	if !c.finished {
		c.scanner.write(p, c.onLine)
	}
	return len(p), nil
}

func (c *StreamCleaner) emit(line string, repeat int) {
	maxBytes := c.maxBytes
	if repeat > 1 {
		line += fmt.Sprintf(" (repeated %d times)", repeat)
	}
	if !c.overflow {
		separator := ""
		if c.full.Len() > 0 {
			separator = "\n"
		}
		if c.full.Len()+len(separator)+len(line) > maxBytes {
			c.overflow = true
		} else {
			c.full.WriteString(separator)
			c.full.WriteString(line)
		}
	}
	if c.head.Len() < maxBytes/3 {
		if c.head.Len() > 0 {
			c.head.WriteByte('\n')
		}
		c.head.WriteString(Limit(line, maxBytes/3-c.head.Len()))
	}
	if len(line) >= maxBytes {
		c.tail, c.tailBytes = nil, 0
		line = tailFor(line, maxBytes-1)
	}
	c.tail = append(c.tail, line)
	c.tailBytes += len(line) + 1
	for c.tailBytes > maxBytes {
		c.tailBytes -= len(c.tail[0]) + 1
		c.tail = c.tail[1:]
	}
}

func (c *StreamCleaner) onLine(line string) {
	c.result.TotalLines++
	line = strings.TrimRight(line, " \t")
	if len(c.result.ErrorHighlights) < 15 && diagnostic(c.tools, line) {
		highlight := Limit(strings.TrimSpace(line), min(240, c.maxBytes/3-c.highlightBytes))
		if highlight != "" && !slices.Contains(c.result.ErrorHighlights, highlight) {
			c.result.ErrorHighlights = append(c.result.ErrorHighlights, highlight)
			c.highlightBytes += len(highlight)
		}
	}
	if c.count > 0 && line != c.last {
		c.emit(c.last, c.count)
		c.count = 0
	}
	c.last, c.count = line, c.count+1
}

// Finish flushes a pending line and returns the same result on subsequent calls.
func (c *StreamCleaner) Finish() CleanResult {
	if c.finished {
		return c.result
	}
	c.scanner.finish(c.onLine)
	if c.count > 0 {
		c.emit(c.last, c.count)
	}
	c.finished = true

	result := &c.result
	result.RawBytes = c.scanner.bytesRead
	if len(result.ErrorHighlights) > 1 {
		slices.SortStableFunc(result.ErrorHighlights, func(a, b string) int {
			return cmpHighlightPriority(a, b)
		})
	}
	summaryBudget := c.maxBytes - c.highlightBytes
	if !c.overflow && !c.scanner.clipped && c.full.Len() <= summaryBudget {
		result.Summary = strings.TrimSpace(c.full.String())
	} else {
		result.Truncated = true
		const omission = "… log truncated …"
		if summaryBudget < len(omission)+3 {
			result.Summary = Limit(c.full.String(), summaryBudget)
			if result.Summary == "" {
				result.Summary = Limit(strings.Join(c.tail, "\n"), summaryBudget)
			}
		} else {
			contentBudget := summaryBudget - len(omission) - 3
			highlights := strings.Join(result.ErrorHighlights, "\n")
			errorsBudget := min(contentBudget/2, len(highlights))
			headPart := Limit(c.head.String(), (contentBudget-errorsBudget)/2)
			errorsPart := Limit(highlights, errorsBudget)
			tailPart := tailFor(strings.Join(c.tail, "\n"), contentBudget-len(headPart)-len(errorsPart))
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
	result.ReturnedBytes = uint64(len(result.Summary) + c.highlightBytes)
	result.SavedBytes = result.RawBytes - min(result.RawBytes, result.ReturnedBytes)
	return *result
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

const (
	scanText = iota
	scanEscape
	scanCSI
	scanOSC
	scanOSCEscape
)

const (
	maxCSILen = 256
	maxOSCLen = 128 << 10
)

type logScanner struct {
	state          int
	line           []byte
	lineLimit      int
	tailCursor     int
	csiBuf         [16]byte
	csiLen         int
	escLen         int
	bytesRead      uint64
	carriageReturn bool
	lineClipped    bool
	clipped        bool
}

func (s *logScanner) write(p []byte, onLine func(string)) {
	s.bytesRead += uint64(len(p))
	for len(p) > 0 {
		newline := bytes.IndexByte(p, '\n')
		if newline < 0 {
			s.consume(p, onLine)
			return
		}
		body := p[:newline]
		if s.state == scanText && !s.carriageReturn && len(s.line) == 0 && !s.lineClipped &&
			len(body) <= s.lineLimit && bytes.IndexByte(body, 0x1b) < 0 && bytes.IndexByte(body, '\r') < 0 {
			onLine(strings.ToValidUTF8(string(body), ""))
		} else {
			s.consume(p[:newline+1], onLine)
		}
		p = p[newline+1:]
	}
}

func (s *logScanner) consume(chunk []byte, onLine func(string)) {
	tailStart := s.lineLimit / 2
	for _, b := range chunk {
		switch s.state {
		case scanEscape:
			switch b {
			case '[':
				s.state = scanCSI
				s.csiLen = 0
				s.escLen = 0
			case ']':
				s.state = scanOSC
				s.escLen = 0
			default:
				s.state = scanText
			}
			continue
		case scanCSI:
			if b >= 0x40 && b <= 0x7e {
				param := string(s.csiBuf[:s.csiLen])
				if (b == 'G' && (param == "" || param == "0" || param == "1")) || (b == 'K' && param == "2") {
					s.carriageReturn = true
				}
				s.state = scanText
				continue
			}
			if b == '\n' || b == '\r' {
				s.state = scanText
				break
			}
			if s.csiLen < len(s.csiBuf) {
				s.csiBuf[s.csiLen] = b
				s.csiLen++
			}
			s.escLen++
			if s.escLen >= maxCSILen {
				s.state = scanText
			}
			continue
		case scanOSC:
			if b == 0x07 {
				s.state = scanText
				continue
			}
			if b == 0x1b {
				s.state = scanOSCEscape
				continue
			}
			s.escLen++
			if s.escLen >= maxOSCLen {
				s.state = scanText
			}
			continue
		case scanOSCEscape:
			if b == '\\' || b == 0x07 {
				s.state = scanText
				continue
			}
			s.escLen++
			if s.escLen >= maxOSCLen {
				s.state = scanText
			} else {
				s.state = scanOSC
			}
			continue
		}
		switch b {
		case 0x1b:
			s.state = scanEscape
		case '\r':
			s.carriageReturn = true
		case '\n':
			s.emit(onLine)
		default:
			if s.carriageReturn {
				s.resetLine()
			}
			if len(s.line) < s.lineLimit {
				s.line = append(s.line, b)
			} else {
				s.lineClipped = true
				s.line[tailStart+s.tailCursor] = b
				s.tailCursor = (s.tailCursor + 1) % (s.lineLimit - tailStart)
			}
		}
	}
}

func (s *logScanner) emit(onLine func(string)) {
	var preview string
	if s.lineClipped {
		tailStart := s.lineLimit / 2
		tailSplit := tailStart + s.tailCursor
		preview = string(s.line[:tailStart]) + " … " + string(s.line[tailSplit:]) + string(s.line[tailStart:tailSplit])
	} else {
		preview = string(s.line)
	}
	onLine(strings.ToValidUTF8(preview, ""))
	s.clipped = s.clipped || s.lineClipped
	s.resetLine()
}

func (s *logScanner) resetLine() {
	s.line = s.line[:0]
	s.tailCursor = 0
	s.carriageReturn, s.lineClipped = false, false
}

func (s *logScanner) finish(onLine func(string)) {
	if len(s.line) != 0 {
		s.emit(onLine)
	}
}

var (
	sourceLocation   = regexp.MustCompile(`:\d+:\d+:\s`)
	exceptionPattern = regexp.MustCompile(`(?i)^[a-z_][\w.]*(?:error|exception)(?::|\s|$)`)
)

func cmpHighlightPriority(a, b string) int {
	pa, pb := highlightPenalty(a), highlightPenalty(b)
	if pa < pb {
		return -1
	}
	if pa > pb {
		return 1
	}
	return 0
}

func highlightPenalty(line string) int {
	lower := strings.ToLower(strings.TrimSpace(line))
	if strings.HasPrefix(lower, "traceback (most recent call last)") {
		return 1
	}
	return 0
}

func diagnostic(command []string, line string) bool {
	line = strings.ToLower(strings.TrimSpace(line))
	for _, prefix := range []string{
		"error", "fatal:", "panic:", "fail", "--- fail", "[fail]", "failure:",
		"failed to solve:", "execution failed for task", "assertionerror", "traceback ",
		"npm err!", "npm error", "err_pnpm_", "test suite failed", "stderr:",
		"× ", "✖ ",
	} {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	if strings.Contains(line, "error ts") || exceptionPattern.MatchString(line) {
		return true
	}
	if len(command) == 0 {
		return false
	}
	tool := commandName(command[0])
	if tool == "git" {
		if len(command) < 2 || (command[1] != "status" && command[1] != "diff") {
			return false
		}
		return strings.HasPrefix(line, "diff --git ") || strings.HasPrefix(line, "unmerged paths") ||
			strings.HasPrefix(line, "both modified:") || strings.HasPrefix(line, "modified:") ||
			strings.HasPrefix(line, "deleted:") || strings.Contains(line, "conflict")
	}
	hasTool := func(names ...string) bool {
		for _, tok := range command {
			if slices.Contains(names, commandName(tok)) {
				return true
			}
		}
		return false
	}
	if hasTool("go", "npm", "pnpm", "vitest", "jest", "pytest", "cargo", "tsc", "pipeline") {
		return strings.Contains(line, ": error") ||
			strings.Contains(line, " failed") || strings.Contains(line, "test result: failed") ||
			strings.Contains(line, "assert ") || strings.HasPrefix(line, "[build failed]") ||
			strings.Contains(line, "exception:") ||
			(hasTool("go", "pipeline") && sourceLocation.MatchString(line)) ||
			(hasTool("pytest", "pipeline") && strings.HasPrefix(line, "e "))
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
