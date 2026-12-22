package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"

	"banyan/internal/config"
	"banyan/internal/sshhost"
)

const hostPath = "api/ssh-hosts"

func sanitizedHost(view sshhost.HostView) sshhost.HostView {
	view.Config.SecretRef = ""
	view.RecentStderr = nil
	return view
}

func (s *Server) hosts(ctx context.Context) ([]sshhost.HostView, error) {
	var list struct {
		Hosts []sshhost.HostView `json:"hosts"`
	}
	if err := s.do(ctx, "GET", hostPath, nil, nil, &list); err != nil {
		return nil, err
	}
	for i, view := range list.Hosts {
		list.Hosts[i] = sanitizedHost(view)
	}
	return list.Hosts, nil
}

func (s *Server) host(ctx context.Context, a managementArgs) (json.RawMessage, error) {
	switch a.Action {
	case "list":
		hosts, err := s.hosts(ctx)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"hosts": hosts})
	case "settings":
		return s.admin(ctx, "GET", hostPath+"/settings", nil)
	case "ssh_config":
		return s.admin(ctx, "GET", hostPath+"/ssh-config", nil)
	case "set_mirror":
		if a.Mirror == nil {
			return nil, errors.New("default_binary_mirror_url required (empty resets)")
		}
		return s.admin(ctx, "PUT", hostPath+"/settings", map[string]string{"default_binary_mirror_url": *a.Mirror})
	}
	if !validTarget(a.Host) && !(a.Action == "test" && a.Host == "" && a.Settings != nil) {
		return nil, errors.New("host_id required")
	}
	path := hostPath + "/" + url.PathEscape(a.Host)
	switch a.Action {
	case "connect", "disconnect", "redeploy":
		return s.admin(ctx, "POST", path+"/"+a.Action, nil)
	case "remove":
		if a.Cleanup {
			path += "?cleanup_remote=true"
		}
		return s.admin(ctx, "DELETE", path, nil)
	}
	var previous config.SSHHostConfig
	if a.Action == "get" || a.Action == "update" {
		hosts, err := s.hosts(ctx)
		if err != nil {
			return nil, err
		}
		for _, view := range hosts {
			if view.Config.ID == a.Host {
				if a.Action == "get" {
					return json.Marshal(view)
				}
				previous = view.Config
				break
			}
		}
		if previous.ID == "" {
			return nil, errors.New("SSH host not found")
		}
	}
	// Decode through a plain type so unknown credentials and control fields are rejected.
	type fields config.SSHHostConfig
	cfg := previous
	if a.Settings != nil {
		var patch map[string]json.RawMessage
		if err := json.Unmarshal(a.Settings, &patch); err != nil {
			return nil, err
		}
		for _, k := range []string{"id", "secret_ref", "host_key_fingerprint"} {
			if patch[k] != nil {
				return nil, errors.New("use host_id, password_env/passphrase_env and the verified fingerprint parameter")
			}
		}
		if patch["labels"] != nil {
			cfg.Labels = nil
		}
		if err := strict(a.Settings, (*fields)(&cfg)); err != nil {
			return nil, err
		}
		if cfg.Host != previous.Host || cfg.Port != previous.Port || cfg.SSHConfigAlias != previous.SSHConfigAlias || cfg.ProxyJump != previous.ProxyJump || cfg.User != previous.User {
			cfg.HostKeyFingerprint = ""
			if patch["password_env"] == nil {
				cfg.PasswordEnv = ""
			}
			if patch["passphrase_env"] == nil {
				cfg.PassphraseEnv = ""
			}
		}
	}
	cfg.ID = a.Host
	if a.Action == "test" {
		probe := sshhost.TestRequest{SSHHostConfig: cfg}
		if a.Settings == nil {
			probe.HostID = a.Host
		}
		return s.admin(ctx, "POST", hostPath+"/test", probe)
	}
	if a.Action == "add" && a.Settings == nil {
		return nil, errors.New("SSH settings required")
	}
	req := sshhost.HostMutationRequest{SSHHostConfig: cfg, ConnectNow: a.Connect, ClearSecret: a.Clear}
	if a.Fingerprint != "" {
		var probe sshhost.TestResult
		if err := s.do(ctx, "POST", hostPath+"/test", nil, sshhost.TestRequest{SSHHostConfig: cfg}, &probe); err != nil {
			return nil, err
		}
		if probe.HostKeyFingerprint != a.Fingerprint || probe.HostKeyAuthorized == "" {
			return nil, errors.New("host fingerprint does not match fresh SSH probe")
		}
		req.TrustHostKey = true
		req.HostKeyFingerprint = a.Fingerprint
		req.HostKeyAuthorized = probe.HostKeyAuthorized
	}
	method := "PUT"
	if a.Action == "add" {
		method, path = "POST", hostPath
	}
	var updated sshhost.HostView
	if err := s.do(ctx, method, path, nil, req, &updated); err != nil {
		return nil, err
	}
	return json.Marshal(sanitizedHost(updated))
}
