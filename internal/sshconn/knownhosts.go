package sshconn

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"banyan/internal/atomicfile"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

type UntrustedHostKeyError struct {
	Host, KeyType, FingerprintSHA256, AuthorizedKey string
}

func (e *UntrustedHostKeyError) Error() string {
	return fmt.Sprintf("untrusted SSH host key for %s (%s %s)", e.Host, e.KeyType, e.FingerprintSHA256)
}

type HostKeyMismatchError struct {
	Host, ExpectedFingerprint, ActualFingerprint string
	KeyType, AuthorizedKey                       string
}

func (e *HostKeyMismatchError) Error() string {
	return fmt.Sprintf("SSH host key mismatch for %s (expected %s, got %s)", e.Host, e.ExpectedFingerprint, e.ActualFingerprint)
}

func KnownHostsPath(dataDir string) string {
	return filepath.Join(dataDir, "ssh_known_hosts")
}

var knownHostsMu sync.Mutex

func TrustHostKey(dataDir, hostAddr, authorizedKey string) error {
	addr, err := knownHostAddress(hostAddr)
	if err != nil {
		return err
	}
	authorizedKey = strings.TrimSpace(authorizedKey)
	if strings.ContainsAny(authorizedKey, "\r\n") {
		return errors.New("invalid SSH host public key")
	}
	key, _, options, _, err := ssh.ParseAuthorizedKey([]byte(authorizedKey))
	if err != nil || len(options) != 0 {
		return errors.New("invalid SSH host public key")
	}
	knownHostsMu.Lock()
	defer knownHostsMu.Unlock()

	path := KnownHostsPath(dataDir)
	content, err := os.ReadFile(path)
	switch {
	case err == nil:
		check, err := knownhosts.New(path)
		if err != nil {
			return err
		}
		err = check(addr, hostAddress(addr), key)
		if err == nil {
			return nil
		}
		var unknown *knownhosts.KeyError
		if !errors.As(err, &unknown) {
			return err
		}
		for _, stored := range unknown.Want {
			if stored.Key.Type() == key.Type() {
				return hostKeyMismatch(hostAddr, stored.Key, key)
			}
		}
	case !errors.Is(err, os.ErrNotExist):
		return err
	}

	if len(content) != 0 && content[len(content)-1] != '\n' {
		content = append(content, '\n')
	}
	content = append(content, knownhosts.Line([]string{addr}, key)+"\n"...)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return atomicfile.WritePrivate(path, content)
}

type hostAddress string

func (a hostAddress) Network() string { return "tcp" }
func (a hostAddress) String() string  { return string(a) }

func knownHostAddress(address string) (string, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		host, port = strings.TrimPrefix(strings.TrimSuffix(address, "]"), "["), "22"
		if strings.Contains(host, ":") {
			ip, _, _ := strings.Cut(host, "%")
			if net.ParseIP(ip) == nil {
				return "", fmt.Errorf("invalid SSH host address %q", address)
			}
		}
	}
	if host == "" || strings.ContainsAny(host, " \t\r\n,[]*!?#|@") {
		return "", fmt.Errorf("invalid SSH host address %q", address)
	}
	number, err := parsePort(port)
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(strings.ToLower(host), fmt.Sprint(number)), nil
}

func hostKeyMismatch(host string, expected, actual ssh.PublicKey) *HostKeyMismatchError {
	return fingerprintMismatch(host, ssh.FingerprintSHA256(expected), actual)
}

func fingerprintMismatch(host, expected string, actual ssh.PublicKey) *HostKeyMismatchError {
	return &HostKeyMismatchError{host, expected, ssh.FingerprintSHA256(actual), actual.Type(), authorizedHostKey(actual)}
}

func authorizedHostKey(key ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

func HostKeyCallback(dataDir, trustedFingerprint string, onPresented func(key ssh.PublicKey)) ssh.HostKeyCallback {
	return func(host string, remote net.Addr, key ssh.PublicKey) error {
		if onPresented != nil {
			onPresented(key)
		}
		addr, err := knownHostAddress(host)
		if err != nil {
			return err
		}
		knownHostsMu.Lock()
		defer knownHostsMu.Unlock()
		var paths []string
		if home, err := os.UserHomeDir(); err == nil {
			system := filepath.Join(home, ".ssh", "known_hosts")
			file, err := os.Open(system)
			if err == nil {
				file.Close()
				paths = append(paths, system)
			}
		}
		local := KnownHostsPath(dataDir)
		if _, err := os.Stat(local); err == nil {
			paths = append(paths, local)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		check, err := knownhosts.New(paths...)
		if err != nil {
			return err
		}
		if remote == nil {
			remote = hostAddress(addr)
		} else if _, _, err := net.SplitHostPort(remote.String()); err != nil {
			// The SSH forwarding channel can report an unspecified peer address.
			remote = hostAddress(addr)
		}
		err = check(addr, remote, key)
		if err == nil {
			return nil
		}
		var keyError *knownhosts.KeyError
		if !errors.As(err, &keyError) {
			return err
		}
		if len(keyError.Want) > 0 {
			expected := keyError.Want[0].Key
			for _, stored := range keyError.Want {
				if stored.Key.Type() == key.Type() {
					expected = stored.Key
					break
				}
			}
			return hostKeyMismatch(host, expected, key)
		}
		fingerprint := ssh.FingerprintSHA256(key)
		if trustedFingerprint == fingerprint {
			return nil
		}
		return &UntrustedHostKeyError{host, key.Type(), fingerprint, authorizedHostKey(key)}
	}
}
