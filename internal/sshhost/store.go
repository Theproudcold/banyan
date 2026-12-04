package sshhost

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"banyan/internal/atomicfile"
	"banyan/internal/config"
	"banyan/internal/secretstore"
)

var (
	ErrNotFound = errors.New("SSH host not found")
	ErrReadOnly = errors.New("SSH host is defined in config")
	ErrConflict = errors.New("SSH host ID already exists")
	ErrInvalid  = errors.New("invalid SSH host request")
	ErrClosed   = errors.New("SSH host manager is closed")
)

type diskStore struct {
	DefaultBinaryMirrorURL string                 `json:"default_binary_mirror_url"`
	Hosts                  []config.SSHHostConfig `json:"hosts"`
}

func readStore(dataDir string) (diskStore, error) {
	var store diskStore
	raw, err := os.ReadFile(filepath.Join(dataDir, "ssh_hosts.json"))
	if errors.Is(err, os.ErrNotExist) {
		return store, nil
	}
	if err != nil {
		return store, err
	}
	err = json.Unmarshal(raw, &store)
	return store, err
}

// saveLocked snapshots managed hosts, substituting or removing one host if requested.
func (m *Manager) saveLocked(mirror, id string, replacement *config.SSHHostConfig) error {
	store := diskStore{DefaultBinaryMirrorURL: mirror, Hosts: []config.SSHHostConfig{}}
	for key, host := range m.hosts {
		if host.Source == "managed" && key != id {
			store.Hosts = append(store.Hosts, host.Config)
		}
	}
	if replacement != nil {
		store.Hosts = append(store.Hosts, *replacement)
	}
	slices.SortFunc(store.Hosts, func(a, b config.SSHHostConfig) int { return strings.Compare(a.ID, b.ID) })
	raw, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.WritePrivate(filepath.Join(m.dataDir, "ssh_hosts.json"), append(raw, '\n'))
}

var nodeIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

func normalizeHost(host config.SSHHostConfig) (config.SSHHostConfig, error) {
	if !nodeIDPattern.MatchString(host.ID) {
		return host, invalid("id must be 1 to 128 letters, digits, dots, underscores or hyphens and start with a letter or digit")
	}
	if host.ID == "settings" {
		return host, invalid("id is reserved for SSH host settings")
	}
	if host.Name == "" {
		host.Name = host.ID
	}
	if host.Mode == "" {
		host.Mode = "stdio"
	}
	switch host.Mode {
	case "stdio":
	case "direct":
		if len(serviceName(host.ID)) > 64 {
			return host, invalid("direct mode id is too long for a service name")
		}
		u, err := url.Parse(host.DirectHubURL)
		if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" ||
			(u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "ws" && u.Scheme != "wss") {
			return host, invalid("direct_hub_url must be a valid HTTP(S) or WS(S) URL")
		}
	default:
		return host, invalid("mode must be stdio or direct")
	}
	if err := validateEndpoint(host); err != nil {
		return host, err
	}
	if host.SecretRef != "" && secretstore.ValidateRef(host.SecretRef) != nil {
		return host, invalid("invalid secret_ref")
	}
	if err := validateMirror(host.BinaryMirrorURL); err != nil {
		return host, err
	}
	if _, err := config.GeneratePreset("linux-server", host.Plugins, "", "unused"); err != nil {
		return host, invalid(err.Error())
	}
	for _, root := range host.AllowedTransferRoots {
		if strings.TrimSpace(root) == "" {
			return host, invalid("allowed_transfer_roots must not contain a blank path")
		}
	}
	if strings.ContainsAny(host.RemoteBinaryPath, "\x00\r\n") || host.RemoteBinaryPath == "~" {
		return host, invalid("invalid remote_binary_path")
	}
	return cloneConfig(host), nil
}

func validateEndpoint(host config.SSHHostConfig) error {
	if strings.TrimSpace(host.Host) == "" && strings.TrimSpace(host.SSHConfigAlias) == "" {
		return invalid("host or ssh_config_alias is required")
	}
	if host.Port < 0 || host.Port > 65535 {
		return invalid("port must be between 1 and 65535 when set")
	}
	switch host.AuthType {
	case "", "agent", "key", "password":
	default:
		return invalid("auth_type must be agent, key or password")
	}
	return nil
}

func validateMirror(value string) error {
	if value == "" {
		return nil
	}
	if _, _, err := ResolveMirrorURL(value, "v1.0.0", "linux", "amd64"); err != nil {
		return invalid(err.Error())
	}
	return nil
}

func invalid(message string) error {
	return fmt.Errorf("%w: %s", ErrInvalid, message)
}

func cloneConfig(cfg config.SSHHostConfig) config.SSHHostConfig {
	cfg.Labels = maps.Clone(cfg.Labels)
	cfg.Plugins = slices.Clone(cfg.Plugins)
	cfg.AllowedTransferRoots = slices.Clone(cfg.AllowedTransferRoots)
	cfg.Capabilities = slices.Clone(cfg.Capabilities)
	return cfg
}
