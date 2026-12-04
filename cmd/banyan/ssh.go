package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"banyan/internal/config"
	"banyan/internal/sshconn"
	"banyan/internal/sshhost"
	"banyan/internal/tlsutil"
	"golang.org/x/term"
)

const sshAPIPath = "api/ssh-hosts"
const sshUsage = "Usage: banyan ssh <list|settings|ssh-config|test|add|update|connect|disconnect|redeploy|remove> [id] [flags]"

type sshCommand struct {
	flags                          *flag.FlagSet
	configPath, hubURL, token, ca  string
	id, mirror                     string
	json, clearMirror, cleanup     bool
	passwordStdin, passphraseStdin bool
	passwordEnv, passphraseEnv     string
	mutation                       sshhost.HostMutationRequest
}

func parseSSHCommand(action string, args []string, host config.SSHHostConfig, stderr io.Writer) (*sshCommand, error) {
	cmd := &sshCommand{flags: flag.NewFlagSet("banyan ssh "+action, flag.ContinueOnError)}
	f := cmd.flags
	f.SetOutput(stderr)
	f.StringVar(&cmd.configPath, "config", defaultConfig, "configuration path")
	f.StringVar(&cmd.hubURL, "hub-url", "", "Hub URL")
	f.StringVar(&cmd.token, "token", "", "Hub bearer token")
	f.StringVar(&cmd.ca, "tls-ca", "", "custom Hub TLS CA PEM path")
	f.BoolVar(&cmd.json, "json", false, "print the Hub JSON response")
	var needsID bool
	switch action {
	case "list", "ssh-config":
	case "settings":
		f.StringVar(&cmd.mirror, "default-mirror", "", "set the default remote binary mirror URL")
		f.BoolVar(&cmd.clearMirror, "clear-mirror", false, "clear the default mirror override")
	case "test", "add", "update":
		cmd.mutation.SSHHostConfig = host
		if action == "add" {
			cmd.mutation.AutoConnect = true
		}
		cmd.bindHostFlags(action)
		needsID = action == "update"
	case "connect", "disconnect", "redeploy", "remove":
		needsID = true
		if action == "remove" {
			f.BoolVar(&cmd.cleanup, "cleanup-remote", false, "uninstall the remote service and remove managed files")
		}
	default:
		return nil, fmt.Errorf("unknown SSH action %q\n%s", action, sshUsage)
	}
	if err := f.Parse(args); err != nil {
		return nil, err
	}
	if needsID {
		if f.NArg() == 0 {
			return nil, fmt.Errorf("banyan ssh %s requires a host ID", action)
		}
		cmd.id = f.Arg(0)
		if cmd.id == "" || cmd.id == "." || cmd.id == ".." {
			return nil, errors.New("invalid SSH host ID")
		}
		if err := parseFlags(f, f.Args()[1:]); err != nil {
			return nil, err
		}
	} else if f.NArg() != 0 {
		return nil, fmt.Errorf("unexpected argument %q", f.Arg(0))
	}
	return cmd, nil
}

func (cmd *sshCommand) bindHostFlags(action string) {
	f, req := cmd.flags, &cmd.mutation
	if action != "update" {
		f.StringVar(&req.ID, "id", req.ID, "node ID")
	}
	f.StringVar(&req.SSHConfigAlias, "alias", req.SSHConfigAlias, "Hub SSH config alias")
	f.StringVar(&req.Host, "host", req.Host, "SSH hostname or IP")
	f.IntVar(&req.Port, "port", req.Port, "SSH port (defaults to SSH config or 22)")
	f.StringVar(&req.User, "user", req.User, "SSH user")
	f.StringVar(&req.AuthType, "auth", req.AuthType, "agent, key or password")
	f.StringVar(&req.KeyPath, "key", req.KeyPath, "private key path on the Hub")
	f.StringVar(&req.ProxyJump, "proxy-jump", req.ProxyJump, "SSH jump host")
	f.BoolVar(&cmd.passwordStdin, "password-stdin", false, "read the SSH password from stdin")
	f.StringVar(&cmd.passwordEnv, "password-env", "", "read the SSH password from this local environment variable")
	f.BoolVar(&cmd.passphraseStdin, "passphrase-stdin", false, "read the private key passphrase from stdin")
	f.StringVar(&cmd.passphraseEnv, "passphrase-env", "", "read the private key passphrase from this local environment variable")
	if action == "test" {
		return
	}
	f.StringVar(&req.Name, "name", req.Name, "display name")
	f.StringVar(&req.Mode, "mode", req.Mode, "stdio or direct")
	f.StringVar(&req.DirectHubURL, "direct-hub-url", req.DirectHubURL, "Hub URL reachable from the remote host")
	f.StringVar(&req.DirectTLSCA, "direct-tls-ca", req.DirectTLSCA, "TLS CA PEM path on the Hub")
	f.BoolVar(&req.AutoConnect, "auto-connect", req.AutoConnect, "connect automatically when the Hub starts")
	f.StringVar(&req.WorkspaceRoot, "workspace-root", req.WorkspaceRoot, "remote workspace root")
	bindSSHList(f, "allowed-transfer-root", "allowed remote transfer root", &req.AllowedTransferRoots)
	f.StringVar(&req.RemoteBinaryPath, "remote-binary", req.RemoteBinaryPath, "remote banyan binary path")
	f.StringVar(&req.BinaryMirrorURL, "binary-mirror", req.BinaryMirrorURL, "binary mirror override for this host")
	f.StringVar(&req.LocalBinaryPath, "local-binary", req.LocalBinaryPath, "banyan binary path on the Hub")
	f.StringVar(&req.CodexBin, "codex-bin", req.CodexBin, "remote Codex binary path")
	bindSSHList(f, "cap", "worker capability", &req.Capabilities)
	bindSSHList(f, "plugin", "worker plugin", &req.Plugins)
	f.BoolVar(&req.TrustHostKey, "trust-host-key", false, "trust the supplied or presented SSH public host key")
	f.StringVar(&req.HostKeyAuthorized, "host-key-authorized", "", "trusted public host key in authorized_keys format")
	f.StringVar(&req.HostKeyFingerprint, "host-key-fingerprint", req.HostKeyFingerprint, "expected SHA-256 host key fingerprint")
	f.BoolVar(&req.ConnectNow, "connect", action == "add", "connect after saving")
	if action == "update" {
		f.BoolVar(&req.ClearSecret, "clear-secret", false, "remove the previously saved credentials")
	}
}

func bindSSHList(f *flag.FlagSet, name, help string, values *[]string) {
	first := true
	f.Func(name, help+" (repeatable, empty to clear)", func(value string) error {
		if first {
			*values = nil
			first = false
		}
		if value != "" {
			*values = append(*values, value)
		}
		return nil
	})
}

func (cmd *sshCommand) hasFlag(name string) bool {
	found := false
	cmd.flags.Visit(func(f *flag.Flag) { found = found || f.Name == name })
	return found
}

func runSSH(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		_, err := fmt.Fprintln(stdout, sshUsage)
		return err
	}
	action, args := args[0], args[1:]
	cmd, err := parseSSHCommand(action, args, config.SSHHostConfig{}, stderr)
	if err != nil {
		return err
	}
	cfg, err := load(cmd.configPath)
	if err != nil {
		return err
	}
	cfg.HubURL = cmp.Or(cmd.hubURL, os.Getenv("BANYAN_HUB_URL"), cfg.HubURL)
	cfg.Token = cmp.Or(cmd.token, os.Getenv("BANYAN_TOKEN"), cfg.Token)
	cfg.TLSCA = cmp.Or(cmd.ca, os.Getenv("BANYAN_TLS_CA"), cfg.TLSCA)
	if cfg.Token == "" {
		return errors.New("ssh requires a hub bearer token")
	}
	client, err := tlsutil.HTTPClient(150*time.Second, cfg.TLSCA, true)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	api := sshAPI{client, cfg}
	method, path := http.MethodGet, sshAPIPath
	var input any
	query := ""
	switch action {
	case "settings":
		path += "/settings"
		if cmd.hasFlag("default-mirror") && cmd.clearMirror {
			return errors.New("--default-mirror and --clear-mirror are mutually exclusive")
		}
		if cmd.hasFlag("default-mirror") || cmd.clearMirror {
			method, input = http.MethodPut, map[string]string{"default_binary_mirror_url": cmd.mirror}
		}
	case "ssh-config":
		path += "/ssh-config"
	case "test", "add", "update":
		method = http.MethodPost
		if action == "update" {
			previous, err := api.host(ctx, cmd.id)
			if err != nil {
				return err
			}
			cmd, err = parseSSHCommand(action, args, previous, stderr)
			if err != nil {
				return err
			}
			updated := &cmd.mutation.SSHHostConfig
			if !sameSSHTarget(previous, *updated) {
				if !cmd.hasFlag("host-key-fingerprint") {
					updated.HostKeyFingerprint = ""
				}
				updated.SecretRef = ""
			} else if previous.User != updated.User {
				updated.SecretRef = ""
			}
			method, path = http.MethodPut, path+"/"+url.PathEscape(cmd.id)
		}
		testSavedID := ""
		if draft := cmd.mutation; action == "test" && draft.ID != "" && draft.Host == "" && draft.SSHConfigAlias == "" {
			testSavedID = draft.ID
			if cmd.hasFlag("port") || cmd.hasFlag("user") || cmd.hasFlag("auth") || cmd.hasFlag("key") || cmd.hasFlag("proxy-jump") {
				previous, err := api.host(ctx, testSavedID)
				if err != nil {
					return err
				}
				cmd, err = parseSSHCommand(action, args, previous, stderr)
				if err != nil {
					return err
				}
				testSavedID = ""
			}
		}
		req := &cmd.mutation
		req.SkipConnect = cmd.hasFlag("connect") && !req.ConnectNow
		if req.ClearSecret {
			req.PasswordEnv, req.PassphraseEnv = "", ""
		}
		promptPassword := action != "update" && testSavedID == "" && req.SecretRef == "" && req.PasswordEnv == ""
		if err := cmd.readCredentials(stdin, stderr, promptPassword); err != nil {
			return err
		}
		probe := sshhost.TestRequest{SSHHostConfig: req.SSHHostConfig, Password: req.Password, Passphrase: req.Passphrase}
		switch {
		case action == "test":
			probe.HostID = testSavedID
			path, input = path+"/test", probe
		case req.TrustHostKey && req.HostKeyAuthorized == "":
			if req.ClearSecret {
				probe.SecretRef = ""
			}
			if err := api.probeHostKey(ctx, probe, req); err != nil {
				return err
			}
			input = req
		default:
			input = req
		}
	case "connect", "disconnect", "redeploy":
		method, path = http.MethodPost, path+"/"+url.PathEscape(cmd.id)+"/"+action
	case "remove":
		method, path = http.MethodDelete, path+"/"+url.PathEscape(cmd.id)
		query = "cleanup_remote=" + strconv.FormatBool(cmd.cleanup)
	}
	raw, err := api.call(ctx, method, path, query, input)
	if err != nil {
		return err
	}
	return printSSHResult(stdout, action, cmd.id, cmd.json, raw)
}

func sameSSHTarget(a, b config.SSHHostConfig) bool {
	return a.Host == b.Host && a.Port == b.Port && a.SSHConfigAlias == b.SSHConfigAlias && a.ProxyJump == b.ProxyJump
}

func (cmd *sshCommand) readCredentials(stdin io.Reader, stderr io.Writer, prompt bool) error {
	req := &cmd.mutation
	if req.ClearSecret && (cmd.passwordStdin || cmd.passwordEnv != "" || cmd.passphraseStdin || cmd.passphraseEnv != "") {
		return errors.New("--clear-secret cannot be combined with new credentials")
	}
	reader := bufio.NewReader(stdin)
	var err error
	req.Password, err = readSSHSecret(reader, "password", cmd.passwordStdin, cmd.passwordEnv)
	if err != nil {
		return err
	}
	req.Passphrase, err = readSSHSecret(reader, "passphrase", cmd.passphraseStdin, cmd.passphraseEnv)
	if err != nil {
		return err
	}
	if prompt && req.AuthType == "password" && !cmd.passwordStdin && cmd.passwordEnv == "" {
		if file, ok := stdin.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
			fmt.Fprint(stderr, "SSH password: ")
			password, err := term.ReadPassword(int(file.Fd()))
			fmt.Fprintln(stderr)
			if err != nil {
				return fmt.Errorf("read SSH password: %w", err)
			}
			req.Password = string(password)
			clear(password)
		}
	}
	return nil
}

func readSSHSecret(reader *bufio.Reader, name string, useStdin bool, env string) (string, error) {
	if env != "" {
		if useStdin {
			return "", fmt.Errorf("--%s-stdin and --%s-env are mutually exclusive", name, name)
		}
		if value := os.Getenv(env); value != "" {
			return value, nil
		}
		return "", fmt.Errorf("environment variable %s for SSH %s is empty or unset", env, name)
	}
	if !useStdin {
		return "", nil
	}
	value, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("read SSH %s from stdin: %w", name, err)
	}
	value = strings.TrimSuffix(strings.TrimSuffix(value, "\n"), "\r")
	if value == "" {
		return "", fmt.Errorf("SSH %s from stdin is empty", name)
	}
	return value, nil
}

type sshHostList struct {
	Hosts    []sshhost.HostView `json:"hosts"`
	Settings sshhost.Settings   `json:"settings"`
}

type sshAPI struct {
	client *http.Client
	cfg    config.Config
}

func (api sshAPI) call(ctx context.Context, method, path, query string, input any) (json.RawMessage, error) {
	var body io.Reader
	if input != nil {
		raw, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		defer clear(raw)
		body = bytes.NewReader(raw)
	}
	req, err := hubAPIRequest(ctx, api.cfg, method, path, body)
	if err != nil {
		return nil, err
	}
	if query != "" {
		req.URL.RawQuery = query
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := api.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		var failure struct{ Error string }
		_ = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&failure)
		if failure.Error != "" {
			return nil, fmt.Errorf("SSH Hub request failed (%s): %s", res.Status, failure.Error)
		}
		return nil, fmt.Errorf("SSH Hub request failed (%s)", res.Status)
	}
	var raw json.RawMessage
	if err := json.NewDecoder(res.Body).Decode(&raw); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return raw, nil
}

func (api sshAPI) host(ctx context.Context, id string) (config.SSHHostConfig, error) {
	raw, err := api.call(ctx, http.MethodGet, sshAPIPath, "", nil)
	if err != nil {
		return config.SSHHostConfig{}, err
	}
	var list sshHostList
	if err := json.Unmarshal(raw, &list); err != nil {
		return config.SSHHostConfig{}, err
	}
	for _, host := range list.Hosts {
		if host.Config.ID == id {
			return host.Config, nil
		}
	}
	return config.SSHHostConfig{}, fmt.Errorf("SSH host %q not found", id)
}

func (api sshAPI) probeHostKey(ctx context.Context, probe sshhost.TestRequest, req *sshhost.HostMutationRequest) error {
	raw, err := api.call(ctx, http.MethodPost, sshAPIPath+"/test", "", probe)
	if err != nil {
		return err
	}
	var result sshhost.TestResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return err
	}
	if result.HostKeyStatus == "mismatch" {
		return fmt.Errorf("SSH host key mismatch (%s): %s", result.HostKeyFingerprint, result.Error)
	}
	if result.HostKeyAuthorized == "" || result.HostKeyFingerprint == "" {
		return fmt.Errorf("could not obtain SSH host key: %s", result.Error)
	}
	if req.HostKeyFingerprint != "" && req.HostKeyFingerprint != result.HostKeyFingerprint {
		return fmt.Errorf("SSH host key fingerprint mismatch: expected %s, got %s", req.HostKeyFingerprint, result.HostKeyFingerprint)
	}
	req.HostKeyAuthorized, req.HostKeyFingerprint = result.HostKeyAuthorized, result.HostKeyFingerprint
	return nil
}

func printSSHResult(out io.Writer, action, id string, asJSON bool, raw json.RawMessage) error {
	var result sshhost.TestResult
	if action == "test" {
		if err := json.Unmarshal(raw, &result); err != nil {
			return err
		}
	}
	if asJSON {
		if len(raw) == 0 {
			raw = json.RawMessage("null")
		}
		if _, err := fmt.Fprintln(out, string(raw)); err != nil {
			return err
		}
	} else if err := printSSHText(out, action, id, raw, result); err != nil {
		return err
	}
	if action == "test" && !result.OK {
		return errors.New("SSH connection test failed")
	}
	return nil
}

func printSSHText(out io.Writer, action, id string, raw json.RawMessage, result sshhost.TestResult) error {
	switch action {
	case "list":
		var list sshHostList
		if err := json.Unmarshal(raw, &list); err != nil {
			return err
		}
		table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(table, "ID\tName\tTarget\tMode\tState\tOnline\tRemote\tMirror/Error")
		for _, host := range list.Hosts {
			cfg := host.Config
			remote := strings.TrimSpace(strings.Trim(strings.Join([]string{host.RemoteOS, host.RemoteArch}, "/"), "/") + " " + host.RemoteVersion)
			fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%t\t%s\t%s\n", cfg.ID, sshTableCell(cfg.Name),
				sshTableCell(sshTarget(cfg.SSHConfigAlias, cfg.User, cfg.Host, cfg.Port)), cfg.Mode, host.State, host.Online,
				sshTableCell(remote), sshTableCell(cmp.Or(host.LastError, cfg.BinaryMirrorURL, list.Settings.EffectiveBinaryMirrorURL)))
		}
		if err := table.Flush(); err != nil {
			return err
		}
		_, err := fmt.Fprintln(out, "Effective default binary mirror:", list.Settings.EffectiveBinaryMirrorURL)
		return err
	case "settings":
		var settings sshhost.Settings
		if err := json.Unmarshal(raw, &settings); err != nil {
			return err
		}
		_, err := fmt.Fprintf(out, "Default binary mirror override: %s\nEffective default binary mirror: %s\nSecret backend: %s\n",
			cmp.Or(settings.DefaultBinaryMirrorURL, "(unset)"), settings.EffectiveBinaryMirrorURL, settings.SecretBackend)
		return err
	case "ssh-config":
		var list struct{ Entries []sshconn.SSHConfigEntry }
		if err := json.Unmarshal(raw, &list); err != nil {
			return err
		}
		table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(table, "Alias\tTarget\tIdentity files\tProxyJump")
		for _, entry := range list.Entries {
			fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", sshTableCell(entry.Alias),
				sshTableCell(sshTarget("", entry.User, entry.HostName, entry.Port)),
				sshTableCell(strings.Join(entry.IdentityFiles, ", ")), sshTableCell(entry.ProxyJump))
		}
		return table.Flush()
	case "test":
		status := cmp.Or(result.HostKeyStatus, "(unknown)")
		switch status {
		case "untrusted":
			status += " (TOFU: verify the fingerprint before trusting this host)"
		case "mismatch":
			status += " (WARNING: presented host key differs from the trusted key)"
		}
		_, err := fmt.Fprintf(out, "OK: %t\nHost key: %s %s %s\nRemote OS: %s\nRemote architecture: %s\nRemote home: %s\nRemote Banyan: %s\nRemote tools: %s\nSystemd user service: %t\n",
			result.OK, status, result.HostKeyType, result.HostKeyFingerprint, cmp.Or(result.RemoteOS, "—"),
			cmp.Or(result.RemoteArch, "—"), cmp.Or(result.RemoteHome, "—"), cmp.Or(result.RemoteVersion, "—"),
			cmp.Or(strings.Join(result.RemoteTools, ", "), "—"), result.SystemdUserOK)
		if err == nil && result.HostKeyAuthorized != "" {
			_, err = fmt.Fprintln(out, "Host public key:", strings.TrimSpace(result.HostKeyAuthorized))
		}
		if err == nil && result.Error != "" {
			_, err = fmt.Fprintln(out, "Error:", result.Error)
		}
		return err
	case "add", "update":
		var host sshhost.HostView
		if err := json.Unmarshal(raw, &host); err != nil {
			return err
		}
		_, err := fmt.Fprintf(out, "Saved %s (%s)\n", host.Config.ID, host.State)
		return err
	default:
		_, err := fmt.Fprintf(out, "%s: %s\n", action, id)
		return err
	}
}

func sshTableCell(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func sshTarget(alias, user, host string, port int) string {
	if host == "" {
		return alias
	}
	target := net.JoinHostPort(host, strconv.Itoa(cmp.Or(port, 22)))
	if user != "" {
		target = user + "@" + target
	}
	return target
}
