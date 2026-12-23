package logclean

import (
	"regexp"
	"slices"
	"strings"
)

const Mask = "[REDACTED]"
const keyCore = `(?:(?:[\w.-]+[_-])?pass(?:word|wd)|[\w.-]+[_-]pass|(?:[\w.-]+[_-])?(?:pwd|(?:access[_-]?|refresh[_-]?|auth[_-]?)?token|secret|api[_-]?key|authorization|database_url|connectionstring))`

var (
	sensitiveKey = regexp.MustCompile("(?i)^" + keyCore + "$")
	kvAssign     = regexp.MustCompile(`(?i)(\b` + keyCore + `\b)(["']?\s*[:=]\s*)(?:(?:bearer|basic)\s+)?(?:"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s;,'"}]+)`)
	flagAssign   = regexp.MustCompile(`(?i)(^|[\s([{"'])(--?)(` + keyCore + `)(\s+)(?:(?:bearer|basic)\s+)?(?:"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s;,'"}]+)`)
	urlLogin     = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^\s/@]+@[^\s/]+`)
	bearer       = regexp.MustCompile(`(?i)\bbearer\s+[\w+/=.-]+`)
)

func isNonSecretKey(key string) bool {
	lower := strings.ToLower(key)
	for _, prefix := range []string{"no-", "no_", "non-", "non_"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func Redact(s string) string {
	if s == "" {
		return s
	}
	if strings.ContainsAny(s, ":=") {
		s = kvAssign.ReplaceAllStringFunc(s, func(match string) string {
			sub := kvAssign.FindStringSubmatch(match)
			if len(sub) < 3 || isNonSecretKey(sub[1]) {
				return match
			}
			return sub[1] + sub[2] + Mask
		})
	}
	if strings.Contains(s, "-") {
		s = flagAssign.ReplaceAllStringFunc(s, func(match string) string {
			sub := flagAssign.FindStringSubmatch(match)
			if len(sub) < 5 || isNonSecretKey(sub[3]) {
				return match
			}
			return sub[1] + sub[2] + sub[3] + sub[4] + Mask
		})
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
		if k, _, ok := strings.Cut(v, "="); ok {
			clean := strings.TrimLeft(k, "-")
			if sensitiveKey.MatchString(clean) && !isNonSecretKey(clean) {
				out[i] = k + "=" + Mask
				continue
			}
		}
		out[i] = Redact(v)
		clean := strings.TrimLeft(v, "-")
		hide = strings.HasPrefix(v, "-") && sensitiveKey.MatchString(clean) && !isNonSecretKey(clean)
	}
	return out
}
