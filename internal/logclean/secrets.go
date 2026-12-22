package logclean

import (
	"regexp"
	"slices"
	"strings"
)

const Mask = "[REDACTED]"
const keyPattern = `(?i)(?:[\w.-]+[_-])?(?:pass(?:word|wd)?|pwd|(?:access[_-]?|refresh[_-]?|auth[_-]?)?token|secret|api[_-]?key|authorization|database_url|connectionstring)`

var (
	sensitiveKey = regexp.MustCompile("^" + keyPattern + "$")
	assignment   = regexp.MustCompile(`(?i)(\b` + keyPattern + `\b["']?\s*[:=]\s*|--?` + keyPattern + `\s+)(?:(?:bearer|basic)\s+)?(?:"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s;,'"}]+)`)
	urlLogin     = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^\s/@]+@[^\s/]+`)
	bearer       = regexp.MustCompile(`(?i)\bbearer\s+[\w+/=.-]+`)
)

func Redact(s string) string {
	if s == "" {
		return s
	}
	if strings.ContainsAny(s, ":=-") {
		s = assignment.ReplaceAllString(s, "$1"+Mask)
	}
	if strings.Contains(s, "://") && strings.Contains(s, "@") {
		s = urlLogin.ReplaceAllString(s, "$1"+Mask)
	}
	return bearer.ReplaceAllString(s, "Bearer "+Mask)
}

func SafeArgs(args []string) []string {
	out := slices.Clone(args)
	hide := false
	for i, v := range args {
		if hide {
			out[i] = Mask
			hide = false
			continue
		}
		if k, _, ok := strings.Cut(v, "="); ok && sensitiveKey.MatchString(strings.TrimLeft(k, "-")) {
			out[i] = k + "=" + Mask
			continue
		}
		out[i] = Redact(v)
		hide = strings.HasPrefix(v, "-") && sensitiveKey.MatchString(strings.TrimLeft(v, "-"))
	}
	return out
}
