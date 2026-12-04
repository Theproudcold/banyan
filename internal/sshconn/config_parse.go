package sshconn

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

type SSHConfigEntry struct {
	Alias          string   `json:"alias"`
	HostName       string   `json:"host_name"`
	User           string   `json:"user,omitempty"`
	Port           int      `json:"port,omitempty"`
	IdentityFiles  []string `json:"identity_files,omitempty"`
	ProxyJump      string   `json:"proxy_jump,omitempty"`
	IdentitiesOnly bool     `json:"identities_only,omitempty"`
}

type configOption struct {
	name   string
	values []string
	line   int
}

func DefaultSSHConfigPath() string {
	return expandHome("~/.ssh/config")
}

func expandHome(path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, "~\\") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimLeft(path[1:], "/\\"))
		}
	}
	return path
}

func ParseSSHConfig(path string) ([]SSHConfigEntry, error) {
	options, err := readSSHConfig(path)
	if err != nil {
		return nil, err
	}
	var entries []SSHConfigEntry
	seen := make(map[string]bool)
	for _, option := range options {
		if option.name != "host" {
			continue
		}
		for _, alias := range option.values {
			name := strings.ToLower(alias)
			if strings.ContainsAny(alias, "*?!") || seen[name] {
				continue
			}
			seen[name] = true
			entry, _, err := resolveSSHConfig(options, alias)
			if err != nil {
				return nil, err
			}
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

func ResolveSSHConfig(path, alias string) (SSHConfigEntry, bool, error) {
	options, err := readSSHConfig(path)
	if err != nil {
		return SSHConfigEntry{}, false, err
	}
	return resolveSSHConfig(options, alias)
}

func readSSHConfig(path string) ([]configOption, error) {
	if path == "" {
		path = DefaultSSHConfigPath()
	}
	file, err := os.Open(expandHome(path))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var options []configOption
	scanner := bufio.NewScanner(file)
	for line := 1; scanner.Scan(); line++ {
		words, err := configWords(scanner.Text())
		if err != nil {
			return nil, fmt.Errorf("SSH config line %d: %w", line, err)
		}
		if len(words) == 0 {
			continue
		}
		name := strings.ToLower(words[0])
		switch name {
		case "host", "match":
			if len(words) < 2 {
				return nil, fmt.Errorf("SSH config line %d: missing %s arguments", line, name)
			}
		case "hostname", "user", "port", "identityfile", "proxyjump", "identitiesonly":
			if len(words) != 2 {
				return nil, fmt.Errorf("SSH config line %d: expected one %s argument", line, name)
			}
		default:
			continue
		}
		options = append(options, configOption{name, words[1:], line})
	}
	return options, scanner.Err()
}

func resolveSSHConfig(options []configOption, alias string) (SSHConfigEntry, bool, error) {
	entry := SSHConfigEntry{Alias: alias}
	active, matched := true, false
	set := make(map[string]bool)
	for _, option := range options {
		switch option.name {
		case "host":
			active = matchesHost(option.values, alias)
			matched = matched || active
			continue
		case "match":
			active = false
			continue
		}
		if !active || set[option.name] {
			continue
		}
		matched = true
		value := option.values[0]
		switch option.name {
		case "hostname":
			entry.HostName = strings.ReplaceAll(value, "%h", alias)
		case "user":
			entry.User = value
		case "port":
			port, err := parsePort(value)
			if err != nil {
				return SSHConfigEntry{}, false, fmt.Errorf("SSH config line %d: %w", option.line, err)
			}
			entry.Port = port
		case "identityfile":
			if !strings.EqualFold(value, "none") {
				path := expandHome(value)
				if !slices.Contains(entry.IdentityFiles, path) {
					entry.IdentityFiles = append(entry.IdentityFiles, path)
				}
			}
			// OpenSSH accumulates distinct IdentityFile values across matching blocks.
			continue
		case "proxyjump":
			if !strings.EqualFold(value, "none") {
				entry.ProxyJump = value
			}
		case "identitiesonly":
			switch strings.ToLower(value) {
			case "yes":
				entry.IdentitiesOnly = true
			case "no":
			default:
				return SSHConfigEntry{}, false, fmt.Errorf("SSH config line %d: IdentitiesOnly expects yes or no", option.line)
			}
		}
		set[option.name] = true
	}
	if entry.HostName == "" {
		entry.HostName = alias
	}
	if entry.Port == 0 {
		entry.Port = 22
	}
	return entry, matched, nil
}

func parsePort(value string) (int, error) {
	port, err := strconv.Atoi(value)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("invalid SSH port %q", value)
	}
	return port, nil
}

func matchesHost(patterns []string, host string) bool {
	host = strings.ToLower(host)
	matched := false
	for _, pattern := range patterns {
		pattern, negated := strings.CutPrefix(pattern, "!")
		if matchHostPattern(strings.ToLower(pattern), host) {
			if negated {
				return false
			}
			matched = true
		}
	}
	return matched
}

// OpenSSH host patterns use only '*' and '?' as wildcards.
func matchHostPattern(pattern, host string) bool {
	star := -1
	retry := 0
	p, h := 0, 0
	for h < len(host) {
		switch {
		case p < len(pattern) && pattern[p] == '*':
			star, retry = p, h
			p++
		case p < len(pattern) && (pattern[p] == '?' || pattern[p] == host[h]):
			p++
			h++
		case star >= 0:
			retry++
			p, h = star+1, retry
		default:
			return false
		}
	}
	return strings.Trim(pattern[p:], "*") == ""
}

// configWords handles comments, quoted arguments and the optional keyword '='.
func configWords(line string) ([]string, error) {
	var words []string
	var word strings.Builder
	var quote byte
	inWord := false
	flush := func() {
		if inWord {
			words = append(words, word.String())
			word.Reset()
			inWord = false
		}
	}
	for i := 0; i < len(line); i++ {
		ch := line[i]
		switch {
		case ch == '\\' && i+1 < len(line) && strings.ContainsRune(" \t#\"'\\", rune(line[i+1])):
			i++
			word.WriteByte(line[i])
			inWord = true
		case quote != 0:
			if ch == quote {
				quote = 0
			} else {
				word.WriteByte(ch)
			}
		case ch == '"' || ch == '\'':
			quote, inWord = ch, true
		case ch == '#':
			flush()
			return words, nil
		case ch == ' ' || ch == '\t' || ch == '\r':
			flush()
		case ch == '=' && (len(words) == 0 || len(words) == 1 && !inWord):
			flush()
		default:
			word.WriteByte(ch)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quoted argument")
	}
	flush()
	return words, nil
}
