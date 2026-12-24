package sshhost_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/protocol"
	"banyan/internal/secretstore"
	"banyan/internal/sshconn"
	"banyan/internal/sshhost"
	"banyan/internal/transport"
	"banyan/internal/version"
	"banyan/internal/worker"

	"golang.org/x/crypto/ssh"
)

const testPassword = "local-test-password-90"

type fakeSSH struct {
	listener       net.Listener
	key            string
	systemd        bool
	mu             sync.Mutex
	commands       []string
	conns          map[net.Conn]struct{}
	uploaded       config.Config
	ca             []byte
	binaryHash     string
	binaryUploaded bool
	sessionStarts  int
	workerErr      error
	onStdio        func(ssh.Channel, config.Config) error
	onDirectStart  func()
}

func newFakeSSH(t *testing.T, systemd bool) *fakeSSH {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	server := &fakeSSH{
		listener: listener, key: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))),
		systemd: systemd, conns: make(map[net.Conn]struct{}),
	}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(meta ssh.ConnMetadata, secret []byte) (*ssh.Permissions, error) {
			if meta.User() != "test" || string(secret) != testPassword {
				return nil, errors.New("authentication refused")
			}
			return nil, nil
		},
	}
	cfg.AddHostKey(signer)
	listenerDone := make(chan struct{})
	var connections sync.WaitGroup
	go func() {
		defer close(listenerDone)
		for {
			raw, err := listener.Accept()
			if err != nil {
				return
			}
			server.mu.Lock()
			server.conns[raw] = struct{}{}
			server.mu.Unlock()
			connections.Go(func() {
				defer func() {
					server.mu.Lock()
					delete(server.conns, raw)
					server.mu.Unlock()
					_ = raw.Close()
				}()
				server.serve(raw, cfg)
			})
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-listenerDone
		server.dropConnections()
		connections.Wait()
	})
	return server
}

func (s *fakeSSH) dropConnections() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for conn := range s.conns {
		_ = conn.Close()
	}
}

func (s *fakeSSH) serve(raw net.Conn, cfg *ssh.ServerConfig) {
	conn, channels, requests, err := ssh.NewServerConn(raw, cfg)
	if err != nil {
		return
	}
	defer conn.Close()
	go ssh.DiscardRequests(requests)
	var sessions sync.WaitGroup
	defer sessions.Wait()
	for incoming := range channels {
		if incoming.ChannelType() != "session" {
			_ = incoming.Reject(ssh.UnknownChannelType, "session required")
			continue
		}
		ch, requests, err := incoming.Accept()
		if err != nil {
			return
		}
		sessions.Go(func() {
			defer ch.Close()
			for req := range requests {
				if req.Type != "exec" {
					_ = req.Reply(false, nil)
					continue
				}
				var body struct{ Command string }
				if ssh.Unmarshal(req.Payload, &body) != nil {
					_ = req.Reply(false, nil)
					return
				}
				_ = req.Reply(true, nil)
				status := uint32(0)
				if s.command(ch, body.Command) != nil {
					status = 1
				}
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
				return
			}
		})
	}
}

func (s *fakeSSH) command(ch ssh.Channel, cmd string) error {
	s.mu.Lock()
	s.commands = append(s.commands, cmd)
	cfg := s.uploaded
	binaryUploaded := s.binaryUploaded
	expectedHash := s.binaryHash
	stdio, direct := s.onStdio, s.onDirectStart
	s.mu.Unlock()
	switch {
	case strings.Contains(cmd, "uname -s"):
		systemd := "no"
		if s.systemd {
			systemd = "yes"
		}
		_, _ = fmt.Fprintf(ch, "Linux\nx86_64\n/home/cloud\ngit go docker\n%s\n", systemd)
		if expectedHash == "" || binaryUploaded {
			return json.NewEncoder(ch).Encode(version.Current())
		}
		return nil
	case strings.Contains(cmd, "cat >"):
		raw, err := io.ReadAll(ch)
		if err != nil {
			return err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		switch {
		case strings.Contains(cmd, "chmod 700"):
			if expectedHash == "" || !strings.Contains(cmd, "sha256sum") || !strings.Contains(cmd, "shasum -a 256") ||
				!strings.Contains(cmd, expectedHash) || fmt.Sprintf("%x", sha256.Sum256(raw)) != expectedHash {
				return errors.New("unexpected binary or checksum command")
			}
			s.binaryUploaded = true
		case strings.Contains(cmd, ".json.ca.pem"):
			s.ca = raw
		case strings.Contains(cmd, "chmod 600"):
			if err := json.Unmarshal(raw, &s.uploaded); err != nil {
				return err
			}
		default:
			return errors.New("unexpected upload command")
		}
	case strings.HasPrefix(cmd, "exec ") && strings.Contains(cmd, " worker --stdio "):
		s.mu.Lock()
		s.sessionStarts++
		s.mu.Unlock()
		var diagnostics strings.Builder
		for i := range 205 {
			fmt.Fprintf(&diagnostics, "line %d\n", i)
		}
		fmt.Fprintln(&diagnostics, testPassword)
		if _, err := io.WriteString(ch.Stderr(), diagnostics.String()); err != nil {
			return err
		}
		err := stdio(ch, cfg)
		s.mu.Lock()
		s.workerErr = err
		s.mu.Unlock()
		return err
	case strings.Contains(cmd, " service install ") || strings.Contains(cmd, "nohup "):
		if direct != nil {
			direct()
		}
	}
	return nil
}

func (s *fakeSSH) host(id string) config.SSHHostConfig {
	addr := s.listener.Addr().(*net.TCPAddr)
	return config.SSHHostConfig{ID: id, Host: addr.IP.String(), Port: addr.Port, User: "test", AuthType: "password"}
}

func TestSSHTrustAndStoredSecret(t *testing.T) {
	remote := newFakeSSH(t, false)
	cfg := config.Config{DataDir: t.TempDir()}
	manager, err := sshhost.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	host := remote.host("cloud")
	result := manager.Test(t.Context(), sshhost.TestRequest{SSHHostConfig: host, Password: testPassword})
	if result.OK || result.HostKeyStatus != "untrusted" || result.HostKeyAuthorized != remote.key || result.HostKeyFingerprint == "" || result.HostKeyType != "ssh-ed25519" {
		t.Fatalf("unexpected trust result: %+v", result)
	}
	view, err := manager.Create(t.Context(), sshhost.HostMutationRequest{
		SSHHostConfig: host, Password: testPassword, TrustHostKey: true, HostKeyAuthorized: result.HostKeyAuthorized,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !view.HasSecret || view.Config.HostKeyFingerprint != result.HostKeyFingerprint || view.Config.Mode != "stdio" {
		t.Fatalf("unexpected host: %+v", view)
	}
	data, err := os.ReadFile(filepath.Join(cfg.DataDir, "ssh_hosts.json"))
	if err != nil || bytes.Contains(data, []byte(testPassword)) || bytes.Contains(data, []byte(`"password":`)) {
		t.Fatalf("invalid host file: %v", err)
	}
	store, err := secretstore.Open(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := store.Get(view.Config.SecretRef)
	if err != nil || !bytes.Contains(secret, []byte(testPassword)) {
		t.Fatalf("credential missing from secret store: %v", err)
	}
	reopened, err := sshhost.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if result := reopened.Test(t.Context(), sshhost.TestRequest{HostID: host.ID}); !result.OK || result.HostKeyStatus != "trusted" || result.RemoteArch != "amd64" {
		t.Fatalf("stored host retest: %+v", result)
	}
	host.HostKeyFingerprint = "SHA256:invalid"
	if result := reopened.Test(t.Context(), sshhost.TestRequest{SSHHostConfig: host, Password: testPassword}); result.OK || result.HostKeyStatus != "mismatch" {
		t.Fatalf("incorrect pin accepted: %+v", result)
	}
	if err := reopened.Delete(t.Context(), host.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(view.Config.SecretRef); !errors.Is(err, secretstore.ErrNotFound) {
		t.Fatalf("delete did not clear the SSH secret: %v", err)
	}
}

func TestSSHStdioEndToEnd(t *testing.T) {
	remote := newFakeSSH(t, false)
	local := t.TempDir()
	t.Setenv("HOME", local)
	t.Setenv("USERPROFILE", local)
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	remote.mu.Lock()
	remote.onStdio = func(ch ssh.Channel, cfg config.Config) error {
		cfg.DataDir, cfg.WorkspaceRoot = filepath.Join(local, "worker"), local
		cfg.AllowedTransferRoots = nil
		// Agent discovery is independent of SSH registration and shell jobs.
		disabled := false
		cfg.Agents = cfg.EffectiveAgents()
		for name, agent := range cfg.Agents {
			agent.Enabled = &disabled
			cfg.Agents[name] = agent
		}
		worker, err := worker.NewStdio(cfg, worker.WithCapabilityProbes(
			func(context.Context, string, []string, map[string]string) (string, error) { return "", nil },
			func(context.Context) protocol.DeviceCapabilities { return protocol.DeviceCapabilities{} },
		))
		if err != nil {
			return err
		}
		return worker.RunStdio(t.Context(), ch, ch)
	}
	remote.mu.Unlock()

	cfg := config.Config{DataDir: t.TempDir(), Token: "test-admin"}
	mesh, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	host := remote.host("cloud")
	host.Labels = map[string]string{"transport": "incorrect", "cloud": "false"}
	host.WorkspaceRoot = "~/work space"
	host.AllowedTransferRoots = []string{"~/work space"}
	host.Capabilities = []string{"shell"}
	host.Plugins = []string{"docker"}
	body := api(t, mesh, cfg.Token, http.MethodPost, "/api/ssh-hosts", sshhost.HostMutationRequest{
		SSHHostConfig: host, Password: testPassword, TrustHostKey: true, HostKeyAuthorized: remote.key, ConnectNow: true,
	}, http.StatusCreated)
	if bytes.Contains(body, []byte(testPassword)) {
		t.Fatal("API leaked password")
	}
	wantOnline := func(n int) {
		for until := time.Now().Add(20 * time.Second); time.Now().Before(until); time.Sleep(20 * time.Millisecond) {
			remote.mu.Lock()
			started := remote.sessionStarts
			remote.mu.Unlock()
			if started >= n && mesh.IsNodeOnline(host.ID) {
				return
			}
		}
		var status struct{ Hosts []sshhost.HostView }
		raw := api(t, mesh, cfg.Token, http.MethodGet, "/api/ssh-hosts", nil, http.StatusOK)
		if err := json.Unmarshal(raw, &status); err != nil {
			t.Fatal(err)
		}
		remote.mu.Lock()
		defer remote.mu.Unlock()
		t.Fatalf("worker registration %d did not complete. Starts=%d, state=%s, Hub error=%q, worker error=%v",
			n, remote.sessionStarts, status.Hosts[0].State, status.Hosts[0].LastError, remote.workerErr)
	}
	wantOnline(1)
	remote.mu.Lock()
	deployed := remote.uploaded
	remote.mu.Unlock()
	if deployed.Role != protocol.Server || deployed.Token != "" || deployed.WorkspaceRoot != "/home/cloud/work space" ||
		deployed.Labels["transport"] != "ssh-stdio" || deployed.Labels["cloud"] != "true" ||
		len(deployed.AllowedTransferRoots) != 1 {
		t.Fatalf("unexpected remote configuration: %+v", deployed)
	}
	if len(deployed.Plugins) != 2 || deployed.Plugins[0].Name != "docker" || !deployed.Plugins[0].Enabled ||
		deployed.Plugins[1].Name != "chrome-devtools" || deployed.Plugins[1].Enabled {
		t.Fatalf("unexpected remote plugins: %+v", deployed.Plugins)
	}
	var job protocol.JobRecord
	raw := api(t, mesh, cfg.Token, http.MethodPost, "/api/jobs/run", protocol.JobRequest{
		Command: program, Args: []string{"-test.run=^TestSSHStdioJobProcess$"},
		Selector: protocol.ScheduleSelector{TargetNode: host.ID},
	}, http.StatusAccepted)
	if err := json.Unmarshal(raw, &job); err != nil {
		t.Fatal(err)
	}
	raw = api(t, mesh, cfg.Token, http.MethodGet, "/api/jobs/"+job.JobID+"/wait?timeout_sec=10", nil, http.StatusOK)
	if err := json.Unmarshal(raw, &job); err != nil || job.Status != protocol.Succeeded {
		t.Fatalf("SSH job result: %s (%v)", raw, err)
	}
	remote.dropConnections()
	wantOnline(2)
	path := "/api/ssh-hosts/" + host.ID
	api(t, mesh, cfg.Token, http.MethodPost, path+"/disconnect", nil, http.StatusNoContent)
	await(t, "SSH worker to disconnect", func() bool { return !mesh.IsNodeOnline(host.ID) })
	api(t, mesh, cfg.Token, http.MethodPost, path+"/connect", nil, http.StatusAccepted)
	wantOnline(3)
	var summary struct{ Hosts []sshhost.HostView }
	await(t, "stderr ring to fill", func() bool {
		raw := api(t, mesh, cfg.Token, http.MethodGet, "/api/ssh-hosts", nil, http.StatusOK)
		if err := json.Unmarshal(raw, &summary); err != nil {
			t.Fatal(err)
		}
		return len(summary.Hosts) == 1 && summary.Hosts[0].State == sshhost.Running &&
			len(summary.Hosts[0].RecentStderr) == 200 && summary.Hosts[0].RecentStderr[199] == "[redacted]"
	})
	if summary.Hosts[0].RecentStderr[0] != "line 6" {
		t.Fatalf("stderr ring order: %q", summary.Hosts[0].RecentStderr[0])
	}
	api(t, mesh, cfg.Token, http.MethodDelete, path+"?cleanup_remote=true", nil, http.StatusNoContent)
	remote.mu.Lock()
	cleaned := remoteCleanupRecorded(remote.commands, "/home/cloud/.config/banyan/ssh-cloud.json")
	remote.mu.Unlock()
	if mesh.IsNodeOnline(host.ID) || !cleaned {
		t.Fatal("delete did not stop the worker and clean its remote files")
	}
}

func TestSSHStdioJobProcess(t *testing.T) {
	fmt.Println("hello from the SSH worker")
}

type directBridge struct {
	mu              sync.Mutex
	online          bool
	issued, revoked int
}

func (*directBridge) AttachTrustedWorker(context.Context, transport.Conn, string, string) error {
	return errors.New("unexpected stdio attach")
}
func (b *directBridge) IssueWorkerToken(string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.issued++
	return "direct-worker-token", nil
}
func (b *directBridge) RevokeWorkerToken(string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.revoked++
	b.online = false
	return nil
}
func (b *directBridge) IsNodeOnline(string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.online
}

func TestSSHDirectDeploymentAndDelete(t *testing.T) {
	for _, systemd := range []bool{true, false} {
		t.Run(fmt.Sprintf("systemd=%t", systemd), func(t *testing.T) {
			remote := newFakeSSH(t, systemd)
			bridge := &directBridge{}
			cfg := config.Config{DataDir: t.TempDir()}
			binary := []byte("test worker binary")
			binaryFile, caFile := filepath.Join(cfg.DataDir, "banyan-linux-amd64"), filepath.Join(cfg.DataDir, "ca.pem")
			for path, data := range map[string][]byte{binaryFile: binary, caFile: []byte("test CA contents")} {
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			remote.mu.Lock()
			remote.binaryHash = fmt.Sprintf("%x", sha256.Sum256(binary))
			remote.onDirectStart = func() {
				bridge.mu.Lock()
				defer bridge.mu.Unlock()
				bridge.online = true
			}
			remote.mu.Unlock()
			manager, err := sshhost.New(cfg, bridge)
			if err != nil {
				t.Fatal(err)
			}
			defer manager.Close()
			host := remote.host("direct")
			host.Mode, host.DirectHubURL, host.LocalBinaryPath, host.DirectTLSCA = "direct", "https://hub.example", binaryFile, caFile
			if _, err := manager.Create(t.Context(), sshhost.HostMutationRequest{
				SSHHostConfig: host, Password: testPassword, TrustHostKey: true, HostKeyAuthorized: remote.key, ConnectNow: true,
			}); err != nil {
				t.Fatal(err)
			}
			await(t, "direct worker running and SSH released", func() bool {
				view, _ := manager.Get(host.ID)
				remote.mu.Lock()
				defer remote.mu.Unlock()
				return view.State == sshhost.Running && len(remote.conns) == 0
			})
			remote.mu.Lock()
			deployed, ca := remote.uploaded, string(remote.ca)
			cmds := strings.Join(remote.commands, "\n")
			remote.mu.Unlock()
			if deployed.Token != "direct-worker-token" || deployed.HubURL != host.DirectHubURL || ca != "test CA contents" ||
				deployed.TLSCA != "/home/cloud/.config/banyan/ssh-direct.json.ca.pem" || deployed.Labels["transport"] != "ssh-direct" {
				t.Fatalf("unexpected direct config: %+v", deployed)
			}
			if systemd && !strings.Contains(cmds, " service install --role worker --name ") ||
				!systemd && (!strings.Contains(cmds, "nohup ") || !strings.Contains(cmds, "worker-direct.pid")) {
				t.Fatalf("wrong direct launch command: %s", cmds)
			}
			if err := manager.Delete(t.Context(), host.ID, true); err != nil {
				t.Fatal(err)
			}
			bridge.mu.Lock()
			issued, revoked := bridge.issued, bridge.revoked
			bridge.mu.Unlock()
			if issued != 1 || revoked != 1 || bridge.IsNodeOnline(host.ID) {
				t.Fatalf("token calls: issue=%d revoke=%d", issued, revoked)
			}
			remote.mu.Lock()
			cmds = strings.Join(remote.commands, "\n")
			cleaned := remoteCleanupRecorded(remote.commands, "/home/cloud/.config/banyan/ssh-direct.json")
			remote.mu.Unlock()
			if !strings.Contains(cmds, "service uninstall") || !strings.Contains(cmds, `kill "$pid"`) ||
				!cleaned {
				t.Fatal("missing direct process or file cleanup")
			}
		})
	}
}

func remoteCleanupRecorded(commands []string, configPath string) bool {
	for _, cmd := range commands {
		if strings.HasPrefix(cmd, "sh -c 'rm -f ") && strings.Contains(cmd, configPath) {
			return true
		}
	}
	return false
}

func api(t *testing.T, handler http.Handler, token, method, path string, body any, status int) []byte {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(t.Context(), method, path, bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer "+token)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != status {
		t.Fatalf("%s %s = %d, want %d: %s", method, path, res.Code, status, res.Body)
	}
	return res.Body.Bytes()
}

func await(t *testing.T, desc string, check func() bool) {
	t.Helper()
	for until := time.Now().Add(8 * time.Second); time.Now().Before(until); time.Sleep(10 * time.Millisecond) {
		if check() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestAdHocTestRejectsServerSecretsAndOfflineDirectRevokesToken(t *testing.T) {
	cfg := config.Config{DataDir: t.TempDir()}
	bridge := &directBridge{}
	manager, err := sshhost.New(cfg, bridge)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()

	for _, tc := range []struct {
		name string
		host config.SSHHostConfig
	}{
		{"password_env", config.SSHHostConfig{Host: "example.com", PasswordEnv: "BANYAN_TOKEN"}},
		{"passphrase_env", config.SSHHostConfig{Host: "example.com", PassphraseEnv: "SECRET_KEY"}},
		{"secret_ref", config.SSHHostConfig{Host: "example.com", SecretRef: "banyan-ssh-123"}},
		{"local_binary", config.SSHHostConfig{Host: "example.com", LocalBinaryPath: "/bin/sh"}},
		{"direct_tls_ca", config.SSHHostConfig{Host: "example.com", DirectTLSCA: "/etc/ssl/cert.pem"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := manager.Test(t.Context(), sshhost.TestRequest{SSHHostConfig: tc.host})
			if res.Error == "" || !strings.Contains(res.Error, "ad-hoc SSH tests") {
				t.Fatalf("expected rejection for %s, got %+v", tc.name, res)
			}
		})
	}

	// Offline direct host mutation must still revoke its bearer token.
	host := config.SSHHostConfig{
		ID: "offline-direct", Host: "192.0.2.1", Port: 22, User: "root",
		AuthType: "agent", Mode: "direct", DirectHubURL: "https://hub.example",
		HostKeyFingerprint: "SHA256:test",
	}
	if _, err := manager.Create(t.Context(), sshhost.HostMutationRequest{
		SSHHostConfig: host, SkipConnect: true,
	}); err != nil {
		t.Fatal(err)
	}
	updated := host
	updated.Mode, updated.DirectHubURL = "stdio", ""
	if _, err := manager.Update(t.Context(), host.ID, sshhost.HostMutationRequest{
		SSHHostConfig: updated, SkipConnect: true,
	}); err != nil {
		t.Fatal(err)
	}
	bridge.mu.Lock()
	revoked := bridge.revoked
	bridge.mu.Unlock()
	if revoked != 1 {
		t.Fatalf("expected token revocation on offline direct host update, got %d", revoked)
	}
}

func TestPerHostOperationsDoNotBlockOtherHosts(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	dial := func(ctx context.Context, opts sshconn.DialOptions) (*sshconn.Client, error) {
		if opts.Host == "slow.example" {
			close(firstStarted)
			select {
			case <-releaseFirst:
			case <-ctx.Done():
			}
			return nil, errors.New("slow host done")
		}
		return nil, errors.New("fast host reached")
	}
	manager, err := sshhost.New(config.Config{DataDir: t.TempDir()}, &directBridge{}, sshhost.WithDialer(dial))
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	for _, spec := range []config.SSHHostConfig{
		{ID: "slow", Host: "slow.example", Port: 22, User: "root", AuthType: "agent", Mode: "stdio", HostKeyFingerprint: "SHA256:a"},
		{ID: "fast", Host: "fast.example", Port: 22, User: "root", AuthType: "agent", Mode: "stdio", HostKeyFingerprint: "SHA256:b"},
	} {
		if _, err := manager.Create(t.Context(), sshhost.HostMutationRequest{SSHHostConfig: spec, SkipConnect: true}); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() {
		done <- manager.Delete(t.Context(), "slow", true)
	}()
	select {
	case <-firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("slow host cleanup did not start")
	}
	start := time.Now()
	if err := manager.Connect("fast"); err != nil {
		t.Fatalf("fast host connect blocked by slow host: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("fast host connect waited %v on slow host", time.Since(start))
	}
	close(releaseFirst)
	<-done
}
