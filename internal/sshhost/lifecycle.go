package sshhost

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"time"

	"banyan/internal/config"
	"banyan/internal/sshconn"
	"banyan/internal/transport"
)

const (
	deployTimeout       = 3 * time.Minute
	registrationTimeout = 20 * time.Second
	stderrLines         = 200
)

func (m *Manager) Connect(id string) error {
	m.lifecycleMu.RLock()
	defer m.lifecycleMu.RUnlock()
	lock := m.hostLock(id)
	lock.Lock()
	defer lock.Unlock()
	host, err := m.host(id)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if host.cancel == nil {
		m.startLocked(host, false)
	}
	return nil
}

func (m *Manager) Disconnect(ctx context.Context, id string) error {
	m.lifecycleMu.RLock()
	defer m.lifecycleMu.RUnlock()
	lock := m.hostLock(id)
	lock.Lock()
	defer lock.Unlock()
	host, err := m.host(id)
	if err != nil {
		return err
	}
	return m.disconnect(ctx, host, true, false)
}

func (m *Manager) Redeploy(ctx context.Context, id string) error {
	m.lifecycleMu.RLock()
	defer m.lifecycleMu.RUnlock()
	lock := m.hostLock(id)
	lock.Lock()
	defer lock.Unlock()
	host, err := m.host(id)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.stopHost(host)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.startLocked(host, true)
	return nil
}

func (m *Manager) disconnect(ctx context.Context, host *managedHost, stopRemote, cleanup bool) error {
	m.stopHost(host)
	var err error
	if host.Config.Mode == "direct" && m.bridge != nil {
		err = m.bridge.RevokeWorkerToken(host.Config.ID)
	}
	if cleanup || (stopRemote && host.Config.Mode == "direct") {
		err = errors.Join(err, m.cleanup(ctx, host.Config, cleanup))
	}
	if err != nil {
		m.setState(host, Error, err.Error())
	}
	return err
}

func (m *Manager) startLocked(host *managedHost, force bool) {
	ctx, cancel := context.WithCancel(m.ctx)
	host.cancel, host.done = cancel, make(chan struct{})
	host.State, host.LastError = Connecting, ""
	m.wg.Add(1)
	go m.supervise(ctx, host, force)
}

func (m *Manager) stopHost(host *managedHost) {
	m.mu.Lock()
	cancel, done := host.cancel, host.done
	m.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
	m.mu.Lock()
	host.cancel, host.done = nil, nil
	host.State, host.LastError = Disconnected, ""
	m.mu.Unlock()
}

func (m *Manager) setState(host *managedHost, state HostState, lastError string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	host.State, host.LastError = state, lastError
	if state == Running {
		host.LastConnectedAt = time.Now().UTC()
	}
}

func (m *Manager) supervise(ctx context.Context, host *managedHost, force bool) {
	defer m.wg.Done()
	defer close(host.done)
	defer m.setState(host, Disconnected, "")
	delay := time.Second
	for ctx.Err() == nil {
		started := time.Now()
		deployed, err := m.runHost(ctx, host, force)
		if deployed {
			force = false
		}
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) >= 30*time.Second {
			delay = time.Second
		}
		message := "worker disconnected"
		if err != nil {
			message = err.Error()
		}
		m.setState(host, Reconnecting, message)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(2*delay, 30*time.Second)
	}
}

func (m *Manager) runHost(ctx context.Context, host *managedHost, force bool) (deployed bool, err error) {
	if m.bridge == nil {
		return false, errors.New("SSH host requires a Hub bridge")
	}
	setup, cancel := context.WithTimeout(ctx, deployTimeout)
	defer cancel()
	cfg := host.Config
	client, secret, err := m.dial(setup, cfg, credentials{})
	defer func() {
		if err != nil {
			err = errors.New(redact(err.Error(), secret))
		}
	}()
	if err != nil {
		return false, err
	}
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stop()
	stopSetup := context.AfterFunc(setup, func() { _ = client.Close() })
	defer stopSetup()

	m.setState(host, Probing, "")
	info, err := probe(setup, client, cfg)
	if err != nil {
		return false, err
	}
	m.mu.Lock()
	host.RemoteOS, host.RemoteArch, host.RemoteHome, host.RemoteVersion = info.os, info.arch, info.home, info.version
	host.RemoteTools, host.SystemdUserOK, host.DeployNote = info.tools, info.systemd, ""
	m.mu.Unlock()

	paths := makeRemotePaths(cfg, info.home)
	if cfg.Mode == "direct" {
		// The old service must exit before its executable or token is replaced.
		if err := stopDirect(setup, client, paths, cfg.ID); err != nil {
			return false, err
		}
	}
	m.setState(host, Deploying, "")
	note, err := m.deploy(setup, client, cfg, info, force)
	if err != nil {
		return false, err
	}
	m.mu.Lock()
	host.DeployNote = note
	m.mu.Unlock()
	if !strings.HasPrefix(note, "reused ") {
		deployedInfo, err := probe(setup, client, cfg)
		if err != nil {
			return false, err
		}
		m.mu.Lock()
		host.RemoteVersion = deployedInfo.version
		m.mu.Unlock()
	}
	if cfg.Mode == "direct" {
		if err := m.startDirect(setup, client, cfg, paths, info); err != nil {
			return true, err
		}
		_ = client.Close()
		m.setState(host, Running, "")
		return true, m.monitorDirect(ctx, cfg.ID)
	}
	if err := writeWorkerConfig(setup, client, cfg, paths, info.home, ""); err != nil {
		return true, err
	}
	stopSetup()
	return true, m.runStdio(ctx, host, client, paths, secret)
}

func (m *Manager) runStdio(ctx context.Context, host *managedHost, client *sshconn.Client, paths remotePaths, secret credentials) error {
	session, err := client.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()
	in, err := session.StdinPipe()
	if err != nil {
		return err
	}
	out, err := session.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := session.StderrPipe()
	if err != nil {
		return err
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		m.collectStderr(host, stderr, secret)
	}()
	defer func() {
		_ = client.Close()
		<-finished
	}()
	if err := session.Start("exec " + shellQuote(paths.binary) + " worker --stdio --config " + shellQuote(paths.config)); err != nil {
		return err
	}
	conn, err := transport.AcceptStdio(ctx, out, in, client.Close)
	if err != nil {
		return err
	}
	done := make(chan struct{})
	var attachedErr error
	go func() {
		defer close(done)
		attachedErr = m.bridge.AttachTrustedWorker(ctx, conn, host.Config.ID, client.RemoteAddr())
	}()
	defer func() {
		_ = conn.Close()
		<-done
	}()
	if err := m.waitOnline(ctx, host.Config.ID, done); err != nil {
		select {
		case <-done:
			return cmp.Or(attachedErr, err)
		default:
			return err
		}
	}
	m.setState(host, Running, "")
	<-done
	return attachedErr
}

func (m *Manager) collectStderr(host *managedHost, stderr io.Reader, secret credentials) {
	reader := bufio.NewReaderSize(stderr, 8192)
	truncated := false
	for {
		line, err := reader.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			truncated = true
			continue
		}
		if len(line) > 0 || truncated {
			message := "[long stderr line omitted]"
			if !truncated {
				message = redact(strings.TrimRight(string(line), "\r\n"), secret)
			}
			m.mu.Lock()
			if len(host.RecentStderr) < stderrLines {
				host.RecentStderr = append(host.RecentStderr, message)
			} else {
				host.RecentStderr[host.stderrNext] = message
				host.stderrNext = (host.stderrNext + 1) % stderrLines
			}
			m.mu.Unlock()
		}
		if err != nil {
			return
		}
		truncated = false
	}
}

type remotePaths struct {
	binary, config, data, ca, pid, log, unit string
}

func makeRemotePaths(cfg config.SSHHostConfig, home string) remotePaths {
	data := path.Join(home, ".local/share/banyan")
	configPath := path.Join(home, ".config/banyan", "ssh-"+cfg.ID+".json")
	return remotePaths{
		binary: remotePath(home, binaryPath(cfg)), config: configPath,
		data: path.Join(data, "ssh-"+cfg.ID), ca: configPath + ".ca.pem",
		pid: path.Join(data, "worker-"+cfg.ID+".pid"), log: path.Join(data, "worker-"+cfg.ID+".log"),
		unit: path.Join(home, ".config/systemd/user", serviceName(cfg.ID)+".service"),
	}
}

func serviceName(id string) string { return "banyan-worker-" + id }

func writeWorkerConfig(ctx context.Context, client *sshconn.Client, host config.SSHHostConfig, paths remotePaths, home, token string) error {
	cfg, err := config.GeneratePreset("linux-server", host.Plugins, host.DirectHubURL, "unused")
	if err != nil {
		return err
	}
	cfg.NodeID, cfg.NodeName = host.ID, host.Name
	cfg.DataDir = paths.data
	cfg.WorkspaceRoot = remotePath(home, cmp.Or(host.WorkspaceRoot, "~/banyan-work"))
	for _, root := range host.AllowedTransferRoots {
		cfg.AllowedTransferRoots = append(cfg.AllowedTransferRoots, remotePath(home, root))
	}
	for key, value := range host.Labels {
		cfg.Labels[key] = value
	}
	cfg.Labels["transport"], cfg.Labels["cloud"] = "ssh-"+host.Mode, "true"
	cfg.CodexBin = cmp.Or(host.CodexBin, cfg.CodexBin)
	if host.Capabilities != nil {
		cfg.Capabilities = host.Capabilities
	}
	cfg.Token, cfg.HubURL = token, host.DirectHubURL
	if host.Mode == "direct" && host.DirectTLSCA != "" {
		ca, err := os.ReadFile(host.DirectTLSCA)
		if err != nil {
			return fmt.Errorf("read direct TLS CA: %w", err)
		}
		if err := uploadFile(ctx, client, paths.ca, ca, "600", false); err != nil {
			return fmt.Errorf("write direct TLS CA: %w", err)
		}
		cfg.TLSCA = paths.ca
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	defer clear(raw)
	if err := uploadFile(ctx, client, paths.config, raw, "600", false); err != nil {
		return fmt.Errorf("write remote worker config: %w", err)
	}
	return nil
}

func (m *Manager) startDirect(ctx context.Context, client *sshconn.Client, host config.SSHHostConfig, paths remotePaths, info remoteInfo) (err error) {
	token, err := m.bridge.IssueWorkerToken(host.ID)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, m.bridge.RevokeWorkerToken(host.ID))
			if token != "" {
				err = errors.New(strings.ReplaceAll(err.Error(), token, "[redacted]"))
			}
		}
	}()
	if token == "" {
		return errors.New("Hub issued an empty direct worker token")
	}
	if err := writeWorkerConfig(ctx, client, host, paths, info.home, token); err != nil {
		return err
	}
	var cmd string
	if info.systemd && info.os == "linux" {
		cmd = shellQuote(paths.binary) + " service install --role worker --name " + shellQuote(serviceName(host.ID)) +
			" --config " + shellQuote(paths.config) + " --binary " + shellQuote(paths.binary)
	} else {
		cmd = "umask 077; mkdir -p " + shellQuote(path.Dir(paths.pid)) + " || exit 1; " +
			"nohup " + shellQuote(paths.binary) + " worker --config " + shellQuote(paths.config) +
			" > " + shellQuote(paths.log) + ` 2>&1 < /dev/null & echo $! > ` + shellQuote(paths.pid)
	}
	if _, _, err := client.RunCommand(ctx, "sh -c "+shellQuote(cmd)); err != nil {
		return fmt.Errorf("start direct worker: %w", err)
	}
	return m.waitOnline(ctx, host.ID, nil)
}

func stopDirect(ctx context.Context, client *sshconn.Client, paths remotePaths, id string) error {
	svc := shellQuote(serviceName(id))
	bin := shellQuote(paths.binary)
	script := "if [ -f " + shellQuote(paths.unit) + " ]; then if [ -x " + bin + " ]; then " + bin +
		" service uninstall --name " + svc + " || exit 1; else command -v systemctl >/dev/null 2>&1 && systemctl --user disable --now " +
		svc + " 2>/dev/null || true; rm -f " + shellQuote(paths.unit) + `; fi; fi
pidfile=` + shellQuote(paths.pid) + `
if [ -f "$pidfile" ]; then
  pid=$(cat "$pidfile") || exit 1
  case "$pid" in
    ''|0|1|*[!0-9]*) ;;
    *) args=$(ps -p "$pid" -o args= 2>/dev/null)
       if [ -z "$args" ] && [ -r "/proc/$pid/cmdline" ]; then
         args=$(tr '\0' ' ' < "/proc/$pid/cmdline" 2>/dev/null)
       fi
       case "$args" in
         *` + shellQuote(paths.config) + `*)
           kill "$pid" 2>/dev/null || true
           i=0
           while [ "$i" -lt 50 ] && kill -0 "$pid" 2>/dev/null; do
             sleep 0.1
             i=$((i + 1))
           done
           if kill -0 "$pid" 2>/dev/null; then
             kill -9 "$pid" 2>/dev/null || true
             sleep 0.1
           fi;;
       esac;;
  esac
  rm -f "$pidfile"
fi`
	if _, _, err := client.RunCommand(ctx, "sh -c "+shellQuote(script)); err != nil {
		return fmt.Errorf("stop direct worker: %w", err)
	}
	return nil
}

func (m *Manager) cleanup(ctx context.Context, host config.SSHHostConfig, removeFiles bool) (err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	stop := context.AfterFunc(m.ctx, cancel)
	defer stop()
	client, secret, err := m.dial(ctx, host, credentials{})
	defer func() {
		if err != nil {
			err = errors.New(redact(err.Error(), secret))
		}
	}()
	if err != nil {
		return err
	}
	defer client.Close()
	stopClient := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer stopClient()
	info, err := probe(ctx, client, host)
	if err != nil {
		return err
	}
	paths := makeRemotePaths(host, info.home)
	if host.Mode == "direct" {
		if err := stopDirect(ctx, client, paths, host.ID); err != nil {
			return err
		}
	}
	if removeFiles {
		cmd := "rm -f " + shellQuote(paths.config) + " " + shellQuote(paths.ca) + " " + shellQuote(paths.binary)
		if _, _, err := client.RunCommand(ctx, "sh -c "+shellQuote(cmd)); err != nil {
			return fmt.Errorf("remove remote SSH worker files: %w", err)
		}
	}
	return nil
}

func (m *Manager) waitOnline(ctx context.Context, id string, done <-chan struct{}) error {
	ctx, cancel := context.WithTimeout(ctx, registrationTimeout)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if m.bridge.IsNodeOnline(id) {
			return nil
		}
		select {
		case <-done:
			return errors.New("SSH worker disconnected before registering")
		case <-ctx.Done():
			return fmt.Errorf("waiting for SSH worker registration: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func (m *Manager) monitorDirect(ctx context.Context, id string) error {
	// Allow the persistent worker to reconnect independently after brief outages.
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	lastOnline := time.Now()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case now := <-ticker.C:
			if m.bridge.IsNodeOnline(id) {
				lastOnline = now
			} else if now.Sub(lastOnline) >= registrationTimeout {
				return errors.New("direct worker is offline")
			}
		}
	}
}
