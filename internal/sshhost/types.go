package sshhost

import (
	"context"
	"encoding/json"
	"time"

	"banyan/internal/config"
	"banyan/internal/transport"
)

type HubBridge interface {
	AttachTrustedWorker(ctx context.Context, conn transport.Conn, expectedNodeID, remoteAddr string) error
	IssueWorkerToken(nodeID string) (string, error)
	RevokeWorkerToken(nodeID string) error
	IsNodeOnline(nodeID string) bool
}

type Settings struct {
	DefaultBinaryMirrorURL   string `json:"default_binary_mirror_url"`
	EffectiveBinaryMirrorURL string `json:"effective_binary_mirror_url"`
	SecretBackend            string `json:"secret_backend"`
}

type HostState string

const (
	Disconnected HostState = "disconnected"
	Connecting   HostState = "connecting"
	Probing      HostState = "probing"
	Deploying    HostState = "deploying"
	Running      HostState = "running"
	Reconnecting HostState = "reconnecting"
	Error        HostState = "error"
)

type HostView struct {
	Config          config.SSHHostConfig `json:"config"`
	Source          string               `json:"source"`
	HasSecret       bool                 `json:"has_secret"`
	State           HostState            `json:"state"`
	Online          bool                 `json:"online"`
	LastError       string               `json:"last_error,omitempty"`
	LastConnectedAt time.Time            `json:"last_connected_at,omitzero"`
	RemoteOS        string               `json:"remote_os,omitempty"`
	RemoteArch      string               `json:"remote_arch,omitempty"`
	RemoteVersion   string               `json:"remote_version,omitempty"`
	RemoteHome      string               `json:"remote_home,omitempty"`
	RemoteTools     []string             `json:"remote_tools,omitempty"`
	SystemdUserOK   bool                 `json:"systemd_user_ok"`
	DeployNote      string               `json:"deploy_note,omitempty"`
	RecentStderr    []string             `json:"recent_stderr,omitempty"`
}

type TestRequest struct {
	config.SSHHostConfig
	HostID     string `json:"host_id,omitempty"`
	Password   string `json:"password,omitempty"`
	Passphrase string `json:"passphrase,omitempty"`
}

type TestResult struct {
	OK                 bool     `json:"ok"`
	HostKeyStatus      string   `json:"host_key_status,omitempty"`
	HostKeyType        string   `json:"host_key_type,omitempty"`
	HostKeyFingerprint string   `json:"host_key_fingerprint,omitempty"`
	HostKeyAuthorized  string   `json:"host_key_authorized,omitempty"`
	RemoteOS           string   `json:"remote_os,omitempty"`
	RemoteArch         string   `json:"remote_arch,omitempty"`
	RemoteHome         string   `json:"remote_home,omitempty"`
	RemoteVersion      string   `json:"remote_version,omitempty"`
	RemoteTools        []string `json:"remote_tools,omitempty"`
	SystemdUserOK      bool     `json:"systemd_user_ok"`
	Error              string   `json:"error,omitempty"`
}

type HostMutationRequest struct {
	config.SSHHostConfig
	Password          string `json:"password,omitempty"`
	Passphrase        string `json:"passphrase,omitempty"`
	ClearSecret       bool   `json:"clear_secret,omitempty"`
	TrustHostKey      bool   `json:"trust_host_key,omitempty"`
	HostKeyAuthorized string `json:"host_key_authorized,omitempty"`
	ConnectNow        bool   `json:"connect_now,omitempty"`
	// SkipConnect suppresses the restart after this save without changing AutoConnect.
	SkipConnect bool `json:"skip_connect,omitempty"`
}

// API inputs permit transient credentials. Decode their embedded fields without
// the config file's credential rejection hook.
type hostFields config.SSHHostConfig

func (r *TestRequest) UnmarshalJSON(data []byte) error {
	fields := struct {
		*hostFields
		HostID     string `json:"host_id"`
		Password   string `json:"password"`
		Passphrase string `json:"passphrase"`
	}{hostFields: (*hostFields)(&r.SSHHostConfig)}
	err := json.Unmarshal(data, &fields)
	r.HostID, r.Password, r.Passphrase = fields.HostID, fields.Password, fields.Passphrase
	return err
}

func (r *HostMutationRequest) UnmarshalJSON(data []byte) error {
	fields := struct {
		*hostFields
		Password          string `json:"password"`
		Passphrase        string `json:"passphrase"`
		ClearSecret       bool   `json:"clear_secret"`
		TrustHostKey      bool   `json:"trust_host_key"`
		HostKeyAuthorized string `json:"host_key_authorized"`
		ConnectNow        bool   `json:"connect_now"`
		SkipConnect       bool   `json:"skip_connect"`
	}{hostFields: (*hostFields)(&r.SSHHostConfig)}
	err := json.Unmarshal(data, &fields)
	r.Password, r.Passphrase, r.ClearSecret = fields.Password, fields.Passphrase, fields.ClearSecret
	r.TrustHostKey, r.HostKeyAuthorized, r.ConnectNow = fields.TrustHostKey, fields.HostKeyAuthorized, fields.ConnectNow
	r.SkipConnect = fields.SkipConnect
	return err
}
