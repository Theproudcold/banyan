package sshconn

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/user"
	"runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

type DialOptions struct {
	Host               string
	Port               int
	User               string
	AuthType           string
	KeyPath            string
	Passphrase         string
	Password           string
	ProxyJump          string
	SSHConfigPath      string
	SSHConfigAlias     string
	DataDir            string
	TrustedFingerprint string
	RequireFingerprint bool
	Timeout            time.Duration
	KeepaliveInterval  time.Duration
	KeepaliveMaxMisses int
}

type Client struct {
	raw         *ssh.Client
	jumps       []*ssh.Client
	transport   net.Conn
	remoteAddr  string
	fingerprint string
	authorized  string
	done        chan struct{}
	closeOnce   sync.Once
	closeErr    error
}

func (c *Client) HostKeyFingerprint() string { return c.fingerprint }
func (c *Client) HostKeyAuthorized() string  { return c.authorized }
func (c *Client) RawClient() *ssh.Client     { return c.raw }
func (c *Client) RemoteAddr() string         { return c.remoteAddr }

func (c *Client) NewSession() (*ssh.Session, error) {
	return c.raw.NewSession()
}

func (c *Client) RunCommand(ctx context.Context, cmd string) (stdout, stderr string, err error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	type result struct {
		stdout, stderr string
		err            error
	}
	finished := make(chan result, 1)
	go func() {
		session, err := c.NewSession()
		if err != nil {
			finished <- result{err: err}
			return
		}
		defer session.Close()
		if ctx.Err() != nil {
			return
		}
		stop := context.AfterFunc(ctx, func() { _ = session.Close() })
		defer stop()
		var stdout, stderr bytes.Buffer
		session.Stdout, session.Stderr = &stdout, &stderr
		err = session.Run(cmd)
		finished <- result{stdout.String(), stderr.String(), err}
	}()
	select {
	case result := <-finished:
		if err := ctx.Err(); err != nil {
			return "", "", err
		}
		return result.stdout, result.stderr, result.err
	case <-ctx.Done():
		return "", "", ctx.Err()
	}
}

func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		close(c.done)
		c.closeErr = c.raw.Close()
		for i := len(c.jumps) - 1; i >= 0; i-- {
			c.closeErr = errors.Join(c.closeErr, c.jumps[i].Close())
		}
	})
	return c.closeErr
}

type endpoint struct {
	addr           string
	user           string
	keys           []string
	identitiesOnly bool
}

func Dial(ctx context.Context, opts DialOptions) (*Client, error) {
	if opts.Timeout <= 0 {
		opts.Timeout = 15 * time.Second
	}
	if opts.KeepaliveInterval == 0 {
		opts.KeepaliveInterval = 15 * time.Second
	}
	if opts.KeepaliveMaxMisses <= 0 {
		opts.KeepaliveMaxMisses = 3
	}
	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	route, err := dialRoute(opts)
	if err != nil {
		return nil, err
	}

	var clients []*ssh.Client
	var transport net.Conn
	complete := false
	defer func() {
		if !complete {
			if transport != nil {
				_ = transport.Close()
			}
			for i := len(clients) - 1; i >= 0; i-- {
				_ = clients[i].Close()
			}
		}
	}()

	var presented ssh.PublicKey
	var capture sync.Once
	for i, target := range route {
		fingerprint := ""
		var onPresented func(ssh.PublicKey)
		if i == len(route)-1 {
			fingerprint = opts.TrustedFingerprint
			onPresented = func(key ssh.PublicKey) {
				capture.Do(func() { presented = key })
			}
		}
		var conn net.Conn
		if i == 0 {
			conn, err = (&net.Dialer{}).DialContext(ctx, "tcp", target.addr)
			transport = conn
		} else {
			conn, err = clients[i-1].DialContext(ctx, "tcp", target.addr)
		}
		if err != nil {
			return nil, fmt.Errorf("connect to SSH host %s: %w", target.addr, err)
		}
		callback := HostKeyCallback(opts.DataDir, fingerprint, onPresented)
		if opts.RequireFingerprint && fingerprint != "" {
			verify := callback
			callback = func(host string, remote net.Addr, key ssh.PublicKey) error {
				err := verify(host, remote, key)
				var unknown *UntrustedHostKeyError
				if (err == nil || errors.As(err, &unknown)) && fingerprint != ssh.FingerprintSHA256(key) {
					return fingerprintMismatch(host, fingerprint, key)
				}
				return err
			}
		}
		hopOpts := opts
		if i < len(route)-1 {
			hopOpts.Password, hopOpts.Passphrase, hopOpts.KeyPath = "", "", ""
			if hopOpts.AuthType != "agent" {
				hopOpts.AuthType = ""
			}
		}
		raw, err := handshake(ctx, transport, conn, target, hopOpts, callback)
		if err != nil {
			return nil, fmt.Errorf("SSH handshake with %s: %w", target.addr, err)
		}
		clients = append(clients, raw)
	}
	// A jump tunnel exposes the configured endpoint, while a direct socket
	// also provides the resolved peer IP.
	remoteAddr := route[len(route)-1].addr
	if len(route) == 1 {
		remoteAddr = transport.RemoteAddr().String()
	}
	client := &Client{
		raw: clients[len(clients)-1], jumps: clients[:len(clients)-1], transport: transport,
		remoteAddr:  remoteAddr,
		fingerprint: ssh.FingerprintSHA256(presented), authorized: authorizedHostKey(presented),
		done: make(chan struct{}),
	}
	complete = true
	if opts.KeepaliveInterval > 0 {
		go client.keepalive(opts.KeepaliveInterval, opts.KeepaliveMaxMisses)
	}
	go func() {
		_ = client.raw.Wait()
		_ = client.Close()
	}()
	return client, nil
}

func handshake(ctx context.Context, transport, conn net.Conn, target endpoint, opts DialOptions, callback ssh.HostKeyCallback) (*ssh.Client, error) {
	stop := context.AfterFunc(ctx, func() { _ = transport.Close() })
	defer stop()
	methods, closer, err := clientAuth(target, opts)
	if err != nil {
		return nil, err
	}
	if closer != nil {
		defer closer.Close()
		stopAgent := context.AfterFunc(ctx, func() { _ = closer.Close() })
		defer stopAgent()
	}
	config := &ssh.ClientConfig{User: target.user, Auth: methods, HostKeyCallback: callback}
	sshConn, channels, requests, err := ssh.NewClientConn(conn, target.addr, config)
	if !stop() || ctx.Err() != nil {
		if sshConn != nil {
			_ = transport.Close()
			_ = sshConn.Close()
		}
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	return ssh.NewClient(sshConn, channels, requests), nil
}

func clientAuth(target endpoint, opts DialOptions) ([]ssh.AuthMethod, io.Closer, error) {
	if opts.AuthType == "password" {
		answer := func(_, _ string, questions []string, _ []bool) ([]string, error) {
			answers := make([]string, len(questions))
			for i := range answers {
				answers[i] = opts.Password
			}
			return answers, nil
		}
		return []ssh.AuthMethod{ssh.Password(opts.Password), ssh.KeyboardInteractive(answer)}, nil, nil
	}
	if opts.AuthType != "" && opts.AuthType != "key" && opts.AuthType != "agent" {
		return nil, nil, fmt.Errorf("unknown SSH authentication type %q", opts.AuthType)
	}
	var signers []ssh.Signer
	var keyErr error
	if opts.AuthType != "agent" {
		for _, path := range target.keys {
			signer, err := readSigner(path, opts.Passphrase)
			if err != nil {
				keyErr = errors.Join(keyErr, fmt.Errorf("load SSH key %q: %w", path, err))
				continue
			}
			signers = append(signers, signer)
		}
	}
	if opts.AuthType == "key" || (opts.AuthType == "" && target.identitiesOnly) {
		if len(signers) == 0 {
			return nil, nil, errors.Join(errors.New("no usable SSH identity file"), keyErr)
		}
		return []ssh.AuthMethod{ssh.PublicKeys(signers...)}, nil, nil
	}
	agent, closer, err := dialSSHAgent()
	if err != nil {
		if len(signers) > 0 {
			return []ssh.AuthMethod{ssh.PublicKeys(signers...)}, nil, nil
		}
		return nil, nil, errors.Join(fmt.Errorf("open SSH agent: %w", err), keyErr)
	}
	var allowed map[string]bool
	if target.identitiesOnly {
		allowed = make(map[string]bool)
		for _, path := range target.keys {
			if key := identityPublicKey(path); key != nil {
				allowed[string(key.Marshal())] = true
			}
		}
	}
	auth := ssh.PublicKeysCallback(func() ([]ssh.Signer, error) {
		agentSigners, err := agent.Signers()
		if err != nil && len(signers) == 0 {
			return nil, err
		}
		keys := append([]ssh.Signer(nil), signers...)
		for _, signer := range agentSigners {
			if allowed == nil || allowed[string(signer.PublicKey().Marshal())] {
				keys = append(keys, signer)
			}
		}
		return keys, nil
	})
	return []ssh.AuthMethod{auth}, closer, nil
}

func readSigner(path, passphrase string) (ssh.Signer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	defer clear(data)
	signer, err := ssh.ParsePrivateKey(data)
	var encrypted *ssh.PassphraseMissingError
	if errors.As(err, &encrypted) && passphrase != "" {
		password := []byte(passphrase)
		defer clear(password)
		return ssh.ParsePrivateKeyWithPassphrase(data, password)
	}
	return signer, err
}

func identityPublicKey(path string) ssh.PublicKey {
	if data, err := os.ReadFile(path + ".pub"); err == nil {
		if key, _, _, _, err := ssh.ParseAuthorizedKey(data); err == nil {
			return key
		}
	}
	signer, err := readSigner(path, "")
	if err == nil {
		return signer.PublicKey()
	}
	var encrypted *ssh.PassphraseMissingError
	if errors.As(err, &encrypted) {
		return encrypted.PublicKey
	}
	return nil
}

func dialRoute(opts DialOptions) ([]endpoint, error) {
	var config []configOption
	if opts.SSHConfigAlias != "" || opts.SSHConfigPath != "" || opts.ProxyJump != "" {
		var err error
		config, err = readSSHConfig(opts.SSHConfigPath)
		if err != nil && !(errors.Is(err, os.ErrNotExist) && opts.SSHConfigPath == "") {
			return nil, err
		}
	}
	entry := SSHConfigEntry{}
	if opts.SSHConfigAlias != "" {
		var err error
		entry, _, err = resolveSSHConfig(config, opts.SSHConfigAlias)
		if err != nil {
			return nil, err
		}
	}
	host := opts.Host
	if host == "" {
		host = entry.HostName
	}
	port := opts.Port
	if port == 0 {
		port = entry.Port
	}
	jumps := opts.ProxyJump
	if jumps == "" {
		jumps = entry.ProxyJump
	}
	userName := opts.User
	if userName == "" {
		userName = entry.User
	}
	if userName == "" {
		if current, err := user.Current(); err == nil {
			userName = current.Username
			if runtime.GOOS == "windows" {
				if _, bare, ok := strings.Cut(userName, "\\"); ok && bare != "" {
					userName = bare
				}
			}
		}
	}
	target, err := newEndpoint(host, port, userName, entry, opts.KeyPath)
	if err != nil {
		return nil, err
	}
	var route []endpoint
	seen := map[string]bool{target.addr: true}
	var addJumps func(string) error
	addJumps = func(list string) error {
		if list == "" || strings.EqualFold(list, "none") {
			return nil
		}
		for _, spec := range strings.Split(list, ",") {
			jumpUser, jumpHost, jumpPort, err := parseJump(strings.TrimSpace(spec))
			if err != nil {
				return err
			}
			entry, _, err := resolveSSHConfig(config, jumpHost)
			if err != nil {
				return err
			}
			if jumpPort == 0 {
				jumpPort = entry.Port
			}
			if jumpUser == "" {
				jumpUser = entry.User
			}
			if jumpUser == "" {
				jumpUser = userName
			}
			jump, err := newEndpoint(entry.HostName, jumpPort, jumpUser, entry, "")
			if err != nil {
				return err
			}
			if seen[jump.addr] {
				return fmt.Errorf("SSH ProxyJump loop at %s", jump.addr)
			}
			if len(seen) > 5 {
				return errors.New("SSH ProxyJump exceeds 5 hops")
			}
			seen[jump.addr] = true
			if err := addJumps(entry.ProxyJump); err != nil {
				return err
			}
			route = append(route, jump)
		}
		return nil
	}
	if err := addJumps(jumps); err != nil {
		return nil, err
	}
	return append(route, target), nil
}

func newEndpoint(host string, port int, user string, entry SSHConfigEntry, keyPath string) (endpoint, error) {
	if port == 0 {
		port = 22
	}
	if user == "" {
		return endpoint{}, errors.New("missing SSH user")
	}
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	addr, err := knownHostAddress(net.JoinHostPort(host, fmt.Sprint(port)))
	if err != nil {
		return endpoint{}, err
	}
	keys := entry.IdentityFiles
	if keyPath != "" {
		keys = []string{expandHome(keyPath)}
	}
	return endpoint{addr: addr, user: user, keys: keys, identitiesOnly: entry.IdentitiesOnly}, nil
}

// ParseDestination splits [user@]host[:port]. A zero port leaves the SSH
// configuration and default port in effect. IPv6 ports require brackets.
func ParseDestination(spec string) (user, host string, port int, err error) {
	// Jump names may be aliases. Only a literal destination has to pass
	// the host checks here, before it can be saved in the desktop form.
	user, host, port, err = parseJump(spec)
	if err != nil || strings.ContainsAny(user, ": \t\r\n") || strings.ContainsAny(host, "/\\[]@ \t\r\n") ||
		strings.Count(spec, "[") != strings.Count(spec, "]") {
		return "", "", 0, errors.New("invalid SSH destination")
	}
	if strings.Contains(host, ":") {
		if ip, err := netip.ParseAddr(host); err != nil || !ip.Is6() {
			return "", "", 0, errors.New("invalid SSH IPv6 address")
		}
	} else if _, err := knownHostAddress(host); err != nil {
		return "", "", 0, err
	}
	return user, host, port, nil
}

func parseJump(spec string) (user, host string, port int, err error) {
	user, address, haveUser := strings.Cut(spec, "@")
	if !haveUser {
		user, address = "", spec
	} else if user == "" {
		return "", "", 0, fmt.Errorf("invalid SSH jump host %q", spec)
	}
	host, portString, splitErr := net.SplitHostPort(address)
	if splitErr == nil {
		port, err = parsePort(portString)
		return user, host, port, err
	}
	host = strings.TrimPrefix(strings.TrimSuffix(address, "]"), "[")
	if _, err := knownHostAddress(host); err != nil {
		return "", "", 0, err
	}
	return user, host, 0, nil
}

func (c *Client) keepalive(interval time.Duration, maxMisses int) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	misses := 0
	var pending <-chan error
	for {
		select {
		case <-c.done:
			return
		case <-ticker.C:
		}
		if pending != nil {
			select {
			case err := <-pending:
				pending = nil
				if err == nil {
					misses = 0
				} else {
					misses++
				}
			default:
				misses++
			}
		}
		if misses >= maxMisses {
			// Interrupt I/O on the first hop even if a forwarded channel is stalled.
			_ = c.transport.Close()
			_ = c.Close()
			return
		}
		if pending == nil {
			reply := make(chan error, 1)
			pending = reply
			go func() {
				// An SSH request-failure packet also confirms the peer is responding.
				_, _, err := c.raw.SendRequest("keepalive@openssh.com", true, nil)
				reply <- err
			}()
		}
	}
}
