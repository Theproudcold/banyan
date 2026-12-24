package sshconn

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const testPassword = "correct horse battery staple"

type testSSHServer struct {
	listener   net.Listener
	signer     atomic.Pointer[ssh.Signer]
	forwarded  atomic.Int32
	keepalives atomic.Int32
}

func newTestKey(t *testing.T) (ed25519.PrivateKey, ssh.Signer) {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return private, signer
}

func startSSHServer(t *testing.T, auth, keepalive string, userKey ssh.PublicKey) *testSSHServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	t.Cleanup(func() { _ = listener.Close() })
	server := &testSSHServer{listener: listener}
	_, signer := newTestKey(t)
	server.signer.Store(&signer)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go server.serve(ctx, conn, auth, keepalive, userKey)
		}
	}()
	return server
}

func (s *testSSHServer) serve(ctx context.Context, conn net.Conn, auth, keepalive string, userKey ssh.PublicKey) {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	config := &ssh.ServerConfig{}
	rejected := errors.New("incorrect credentials")
	switch auth {
	case "password":
		config.PasswordCallback = func(_ ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
			if string(password) != testPassword {
				return nil, rejected
			}
			return nil, nil
		}
	case "keyboard-interactive":
		config.KeyboardInteractiveCallback = func(_ ssh.ConnMetadata, challenge ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
			answers, err := challenge("", "", []string{"Password: "}, []bool{false})
			if err != nil || len(answers) != 1 || answers[0] != testPassword {
				return nil, rejected
			}
			return nil, nil
		}
	case "publickey":
		config.PublicKeyCallback = func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if !bytes.Equal(key.Marshal(), userKey.Marshal()) {
				return nil, rejected
			}
			return nil, nil
		}
	}
	config.AddHostKey(*s.signer.Load())
	_, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	go func() {
		for request := range requests {
			if request.Type == "keepalive@openssh.com" {
				s.keepalives.Add(1)
				if keepalive == "drop" {
					continue
				}
				_ = request.Reply(keepalive != "negative", nil)
			} else {
				_ = request.Reply(false, nil)
			}
		}
	}()
	for channel := range channels {
		switch channel.ChannelType() {
		case "session":
			go serveSession(channel)
		case "direct-tcpip":
			go s.serveForward(ctx, channel)
		default:
			_ = channel.Reject(ssh.UnknownChannelType, "unknown test channel")
		}
	}
}

func serveSession(channel ssh.NewChannel) {
	session, requests, err := channel.Accept()
	if err != nil {
		return
	}
	defer session.Close()
	for request := range requests {
		if request.Type != "exec" {
			_ = request.Reply(false, nil)
			continue
		}
		var exec struct{ Command string }
		if err := ssh.Unmarshal(request.Payload, &exec); err != nil {
			_ = request.Reply(false, nil)
			continue
		}
		_ = request.Reply(true, nil)
		if exec.Command == "block" {
			continue
		}
		_, _ = io.WriteString(session, exec.Command+"\n")
		_, _ = io.WriteString(session.Stderr(), "test stderr\n")
		_, _ = session.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
		return
	}
}

func (s *testSSHServer) serveForward(ctx context.Context, channel ssh.NewChannel) {
	var request struct {
		Host       string
		Port       uint32
		OriginHost string
		OriginPort uint32
	}
	if err := ssh.Unmarshal(channel.ExtraData(), &request); err != nil || request.Host != "127.0.0.1" {
		_ = channel.Reject(ssh.Prohibited, "test server forwards to loopback only")
		return
	}
	address := net.JoinHostPort(request.Host, strconv.FormatUint(uint64(request.Port), 10))
	target, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		_ = channel.Reject(ssh.ConnectionFailed, "test forward failed")
		return
	}
	defer target.Close()
	stream, requests, err := channel.Accept()
	if err != nil {
		return
	}
	defer stream.Close()
	go ssh.DiscardRequests(requests)
	s.forwarded.Add(1)
	go func() {
		_, _ = io.Copy(target, stream)
		_ = target.(*net.TCPConn).CloseWrite()
	}()
	_, _ = io.Copy(stream, target)
}

func (s *testSSHServer) options(t *testing.T) DialOptions {
	t.Helper()
	host, port, err := net.SplitHostPort(s.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	number, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	return DialOptions{
		Host: host, Port: number, User: "tester", AuthType: "password", Password: testPassword,
		DataDir: t.TempDir(), TrustedFingerprint: ssh.FingerprintSHA256((*s.signer.Load()).PublicKey()),
		Timeout: 5 * time.Second, KeepaliveInterval: -1,
	}
}

func assertCommand(t *testing.T, options DialOptions) {
	t.Helper()
	client, err := Dial(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if client.HostKeyFingerprint() != options.TrustedFingerprint || client.HostKeyAuthorized() == "" || client.RawClient() == nil {
		t.Fatal("wrong client host key or raw client")
	}
	stdout, stderr, err := client.RunCommand(t.Context(), "test command")
	if err != nil || stdout != "test command\n" || stderr != "test stderr\n" {
		t.Fatalf("RunCommand = (%q, %q, %v)", stdout, stderr, err)
	}
}

func TestPasswordAndKeyboardInteractive(t *testing.T) {
	for _, method := range []string{"password", "keyboard-interactive"} {
		t.Run(method, func(t *testing.T) {
			server := startSSHServer(t, method, "", nil)
			assertCommand(t, server.options(t))
		})
	}
}

func TestPrivateKeyAuth(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		t.Run(fmt.Sprintf("encrypted=%t", encrypted), func(t *testing.T) {
			private, signer := newTestKey(t)
			server := startSSHServer(t, "publickey", "", signer.PublicKey())
			opts := server.options(t)
			opts.AuthType, opts.KeyPath = "key", filepath.Join(t.TempDir(), "id_ed25519")
			var block *pem.Block
			var err error
			if encrypted {
				opts.Passphrase = "test key passphrase"
				block, err = ssh.MarshalPrivateKeyWithPassphrase(private, "test", []byte(opts.Passphrase))
			} else {
				block, err = ssh.MarshalPrivateKey(private, "test")
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(opts.KeyPath, pem.EncodeToMemory(block), 0600); err != nil {
				t.Fatal(err)
			}
			assertCommand(t, opts)
		})
	}
}

func useTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0700); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestSSHConfig(t *testing.T) {
	home := useTestHome(t)
	path := filepath.Join(home, ".ssh", "config")
	writeConfig(t, path, "Host dev DEV2\n"+
		"    HostName=dev.example\n    Port = 2200\n    IdentityFile \"~/.ssh/dev key\" # comment\n"+
		"    IdentitiesOnly yes\n    ProxyJump none\n"+
		"Host *.prod !blocked.prod\n    User deploy\n    ProxyJump bastion\n"+
		"Host *\n    User default\n    Port 2222\n    IdentityFile ~/.ssh/shared\n    IdentitiesOnly no\n")
	if got := DefaultSSHConfigPath(); got != path {
		t.Fatalf("DefaultSSHConfigPath = %q, want %q", got, path)
	}
	entries, err := ParseSSHConfig("")
	if err != nil || len(entries) != 2 {
		t.Fatalf("ParseSSHConfig = %+v, %v", entries, err)
	}
	dev := entries[0]
	if dev.Alias != "dev" || dev.HostName != "dev.example" || dev.User != "default" || dev.Port != 2200 ||
		!dev.IdentitiesOnly || dev.ProxyJump != "" || len(dev.IdentityFiles) != 2 ||
		dev.IdentityFiles[0] != filepath.Join(home, ".ssh", "dev key") {
		t.Fatalf("wrong dev config: %+v", dev)
	}
	wild, found, err := ResolveSSHConfig("~/.ssh/config", "api.PROD")
	if err != nil || !found || wild.HostName != "api.PROD" || wild.User != "deploy" || wild.ProxyJump != "bastion" || wild.Port != 2222 {
		t.Fatalf("wildcard resolution = %+v, %v, %v", wild, found, err)
	}
	blocked, _, err := ResolveSSHConfig(path, "blocked.prod")
	if err != nil || blocked.User != "default" || blocked.ProxyJump != "" {
		t.Fatalf("negated wildcard resolution = %+v, %v", blocked, err)
	}
}

func writeConfig(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestQuickDestinationAndProxyJump(t *testing.T) {
	// A jump alias is resolved through SSH config before dialing. It need
	// not be a literal hostname accepted by the quick-connect field.
	path := filepath.Join(t.TempDir(), "config")
	writeConfig(t, path, "Host team/gateway\n    HostName gateway.example\n")
	route, err := dialRoute(DialOptions{SSHConfigPath: path, Host: "build.example", User: "deploy", ProxyJump: "team/gateway"})
	if err != nil || len(route) != 2 || route[0].addr != "gateway.example:22" {
		t.Fatalf("could not resolve jump alias: %+v, %v", route, err)
	}
	if _, _, _, err := ParseDestination("team/gateway"); err == nil {
		t.Fatal("a path is not a quick-connect host")
	}
}

func TestProxyJump(t *testing.T) {
	jumpPrivate, jumpSigner := newTestKey(t)
	jumpKeyFile := filepath.Join(t.TempDir(), "jump_ed25519")
	block, err := ssh.MarshalPrivateKey(jumpPrivate, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jumpKeyFile, pem.EncodeToMemory(block), 0600); err != nil {
		t.Fatal(err)
	}
	first := startSSHServer(t, "publickey", "", jumpSigner.PublicKey())
	second := startSSHServer(t, "publickey", "", jumpSigner.PublicKey())
	target := startSSHServer(t, "password", "", nil)
	opts := target.options(t)
	opts.SSHConfigPath = filepath.Join(t.TempDir(), "config")
	opts.SSHConfigAlias = "target"
	opts.Host = ""
	for _, jump := range []*testSSHServer{first, second} {
		if err := TrustHostKey(opts.DataDir, jump.listener.Addr().String(), authorizedHostKey((*jump.signer.Load()).PublicKey())); err != nil {
			t.Fatal(err)
		}
	}
	entry := func(alias string, server *testSSHServer, withKey bool) string {
		host, port, _ := net.SplitHostPort(server.listener.Addr().String())
		cfg := fmt.Sprintf("Host %s\n    HostName %s\n    Port %s\n", alias, host, port)
		if withKey {
			cfg += fmt.Sprintf("    IdentityFile %q\n    IdentitiesOnly yes\n", jumpKeyFile)
		}
		return cfg
	}
	config := entry("target", target, false) + "    ProxyJump jump2\n" + entry("jump1", first, true) +
		entry("jump2", second, true) + "    ProxyJump jump1\n"
	writeConfig(t, opts.SSHConfigPath, config)
	assertCommand(t, opts)
	if first.forwarded.Load() != 1 || second.forwarded.Load() != 1 {
		t.Fatal("command did not reach the target through both jump hosts")
	}

	writeConfig(t, opts.SSHConfigPath, entry("jump1", first, true)+entry("jump2", second, true)+entry("target", target, false))
	opts.ProxyJump = "jump1,jump2"
	assertCommand(t, opts)
	if first.forwarded.Load() != 2 || second.forwarded.Load() != 2 {
		t.Fatal("explicit ProxyJump list did not use both hops")
	}
	// Jump host configured for password auth must never receive the target password.
	pwdJump := startSSHServer(t, "password", "", nil)
	if err := TrustHostKey(opts.DataDir, pwdJump.listener.Addr().String(), authorizedHostKey((*pwdJump.signer.Load()).PublicKey())); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, opts.SSHConfigPath, entry("pwdjump", pwdJump, false)+entry("target", target, false))
	opts.ProxyJump = "pwdjump"
	if client, err := Dial(t.Context(), opts); err == nil {
		client.Close()
		t.Fatal("target password was sent to jump host")
	}
	opts.ProxyJump = ""
	writeConfig(t, opts.SSHConfigPath, config+"Host jump1\n    ProxyJump jump2\n")
	if client, err := Dial(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "loop") {
		if client != nil {
			client.Close()
		}
		t.Fatalf("jump loop: %v", err)
	}
	opts.ProxyJump = "one,two,three,four,five,six"
	if _, err := dialRoute(opts); err == nil || !strings.Contains(err.Error(), "5 hops") {
		t.Fatalf("too many jump hosts: %v", err)
	}
}

func TestHostKeyTrustAndRotation(t *testing.T) {
	server := startSSHServer(t, "password", "", nil)
	opts := server.options(t)
	opts.TrustedFingerprint = ""
	addr := server.listener.Addr().String()
	_, err := Dial(t.Context(), opts)
	var untrusted *UntrustedHostKeyError
	if !errors.As(err, &untrusted) || untrusted.Host != addr || untrusted.KeyType != ssh.KeyAlgoED25519 {
		t.Fatalf("unknown host key: %v", err)
	}
	for range 2 {
		if err := TrustHostKey(opts.DataDir, addr, untrusted.AuthorizedKey); err != nil {
			t.Fatal(err)
		}
	}
	content, err := os.ReadFile(KnownHostsPath(opts.DataDir))
	if err != nil || bytes.Count(content, []byte("\n")) != 1 {
		t.Fatalf("trusted key entry was not deduplicated: %v", err)
	}
	opts.TrustedFingerprint = untrusted.FingerprintSHA256
	assertCommand(t, opts)
	_, rotated := newTestKey(t)
	server.signer.Store(&rotated)
	opts.TrustedFingerprint = ssh.FingerprintSHA256(rotated.PublicKey())
	_, err = Dial(t.Context(), opts)
	var mismatch *HostKeyMismatchError
	if !errors.As(err, &mismatch) || mismatch.ExpectedFingerprint != untrusted.FingerprintSHA256 ||
		mismatch.ActualFingerprint != opts.TrustedFingerprint {
		t.Fatalf("rotated host key was not rejected: %v", err)
	}
	if err := TrustHostKey(opts.DataDir, addr, authorizedHostKey(rotated.PublicKey())); !errors.As(err, &mismatch) {
		t.Fatalf("TrustHostKey replaced an existing key: %v", err)
	}
}

func TestSystemKnownHosts(t *testing.T) {
	home := useTestHome(t)
	_, local := newTestKey(t)
	_, system := newTestKey(t)
	addr := "server.example:2222"
	dir := t.TempDir()
	line := knownhosts.Line([]string{addr}, system.PublicKey())
	writeConfig(t, filepath.Join(home, ".ssh", "known_hosts"), line+"\n")
	check := HostKeyCallback(dir, ssh.FingerprintSHA256(local.PublicKey()), nil)
	var mismatch *HostKeyMismatchError
	if err := check(addr, nil, local.PublicKey()); !errors.As(err, &mismatch) {
		t.Fatalf("system host entry did not cause a hard mismatch: %v", err)
	}
	if err := TrustHostKey(dir, addr, authorizedHostKey(local.PublicKey())); err != nil {
		t.Fatal(err)
	}
	for _, key := range []ssh.PublicKey{system.PublicKey(), local.PublicKey()} {
		if err := check(addr, nil, key); err != nil {
			t.Fatalf("matching key in one of the files was rejected: %v", err)
		}
	}
	// A malformed line in ~/.ssh/known_hosts must not break valid entries.
	writeConfig(t, filepath.Join(home, ".ssh", "known_hosts"), "not a valid known_hosts line\n"+line+"\n")
	if err := check(addr, nil, system.PublicKey()); err != nil {
		t.Fatalf("malformed system known_hosts line broke valid entry: %v", err)
	}
}

func TestKeepalive(t *testing.T) {
	for _, mode := range []string{"drop", "negative", "reply"} {
		t.Run(mode, func(t *testing.T) {
			server := startSSHServer(t, "password", mode, nil)
			opts := server.options(t)
			opts.KeepaliveInterval, opts.KeepaliveMaxMisses = 30*time.Millisecond, 3
			client, err := Dial(t.Context(), opts)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			if mode == "drop" {
				select {
				case <-client.done:
					if server.keepalives.Load() != 1 {
						t.Fatal("keepalive queued extra requests behind an unanswered probe")
					}
				case <-time.After(3 * time.Second):
					t.Fatal("keepalive did not close the stalled client")
				}
				return
			}
			deadline := time.NewTimer(3 * time.Second)
			defer deadline.Stop()
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			for server.keepalives.Load() < 5 {
				select {
				case <-client.done:
					t.Fatal("keepalive closed a responsive connection")
				case <-deadline.C:
					t.Fatal("client did not send repeated keepalives")
				case <-tick.C:
				}
			}
		})
	}
}

func TestDialHandshakeCancellation(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var version [1]byte
		_, _ = conn.Read(version[:])
		cancel()
		_, _ = io.Copy(io.Discard, conn)
	}()
	server := testSSHServer{listener: listener}
	_, signer := newTestKey(t)
	server.signer.Store(&signer)
	_, err = Dial(ctx, server.options(t))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled handshake: %v", err)
	}
}

func TestRunCommandCancellation(t *testing.T) {
	server := startSSHServer(t, "password", "", nil)
	client, err := Dial(t.Context(), server.options(t))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := client.RunCommand(ctx, "block"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("canceled exec: %v", err)
	}
	stdout, _, err := client.RunCommand(t.Context(), "next")
	if err != nil || stdout != "next\n" {
		t.Fatalf("client failed after command cancellation: %q, %v", stdout, err)
	}
}
