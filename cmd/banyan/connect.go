package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"banyan/internal/bridge"
	"banyan/internal/config"
	"banyan/internal/hub"
	"golang.org/x/crypto/acme/autocert"
)

func runBridge(ctx context.Context, f *flag.FlagSet, args []string) error {
	addr := f.String("listen", ":443", "TLS listen address")
	domain := f.String("domain", "", "public DNS name for ACME TLS-ALPN")
	cert := f.String("tls-cert", "", "TLS certificate chain")
	key := f.String("tls-key", "", "TLS private key")
	cache := f.String("cert-cache", ".banyan/bridge-certs", "ACME certificate cache")
	pins := f.String("allow-hub", "", "comma separated list of Hub fingerprints")
	mobile := f.String("mobile-listen", "", "optional phone TLS passthrough listen address")
	mobilePin := f.String("mobile-hub", "", "allowlisted Hub fingerprint for mobile passthrough")
	maxConn := f.Int("max-connections", 512, "maximum inbound connections")
	perIP := f.Int("per-ip", 64, "connections per address")
	perHub := f.Int("per-hub", 32, "concurrent clients per Hub")
	if err := parseFlags(f, args); err != nil {
		return err
	}
	relay, err := bridge.NewRelay(strings.Split(*pins, ","), *maxConn, *perIP, *perHub)
	if err != nil {
		return err
	}
	tc := &tls.Config{MinVersion: tls.VersionTLS13}
	if *domain != "" {
		if *cert != "" || *key != "" {
			return errors.New("choose --domain or an explicit TLS certificate")
		}
		manager := &autocert.Manager{Prompt: autocert.AcceptTOS, Cache: autocert.DirCache(*cache), HostPolicy: autocert.HostWhitelist(*domain)}
		tc = manager.TLSConfig()
		tc.MinVersion = tls.VersionTLS13
	} else {
		if *cert == "" || *key == "" {
			return errors.New("bridge requires --domain or --tls-cert and --tls-key")
		}
		pair, err := tls.LoadX509KeyPair(*cert, *key)
		if err != nil {
			return err
		}
		tc.Certificates = []tls.Certificate{pair}
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "bridge listening on", ln.Addr())
	if *mobile != "" || *mobilePin != "" {
		if *mobile == "" || !bridge.ValidPin(*mobilePin) {
			ln.Close()
			return errors.New("--mobile-listen and --mobile-hub must be used together")
		}
		second, err := net.Listen("tcp", *mobile)
		if err != nil {
			ln.Close()
			return err
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		result := make(chan error, 2)
		go func() { result <- relay.Serve(ctx, ln, tc) }()
		go func() { result <- relay.ServeMobile(ctx, second, *mobilePin) }()
		first := <-result
		cancel()
		return errors.Join(first, <-result)
	}
	return relay.Serve(ctx, ln, tc)
}

func runJoin(ctx context.Context, f *flag.FlagSet, args []string) error {
	out := f.String("out", defaultConfig, "new configuration file")
	preset := f.String("preset", "workstation", "workstation, win-runner or linux-server")
	qr := f.String("qr", "", "read an invitation QR image instead of stdin")
	ca := f.String("bridge-ca", "", "private relay CA file")
	tlsCA := f.String("tls-ca", "", "direct HTTPS CA file")
	if err := parseFlags(f, args); err != nil {
		return err
	}
	if _, err := os.Lstat(*out); !errors.Is(err, os.ErrNotExist) {
		return errors.New("choose a new configuration path with --out")
	}
	cfg, err := config.GeneratePreset(*preset, nil, "", "")
	if err != nil {
		return err
	}
	cfg.DataDir, err = filepath.Abs(*out + ".data")
	if err != nil {
		return err
	}
	cfg.BridgeCA, cfg.TLSCA = *ca, *tlsCA
	var link string
	if *qr != "" {
		link, err = bridge.Scan(*qr)
		if err != nil {
			return err
		}
	} else {
		input := bufio.NewScanner(os.Stdin)
		if !input.Scan() {
			return errors.New("provide one invitation on stdin or use --qr")
		}
		link = strings.TrimSpace(input.Text())
	}
	scope, err := bridge.Redeem(ctx, &cfg, link)
	if err != nil {
		return err
	}
	if err = cfg.SaveNew(*out); err != nil {
		return err
	}
	fmt.Fprintln(os.Stdout, "Joined as", scope, "using", *out)
	return nil
}

func runAccess(ctx context.Context, name string, args []string) error {
	cmd := newAdminCommand(name, os.Stderr)
	f := cmd.flags
	if name == "maintenance" {
		node := f.String("node", "", "node ID, omit for entire cluster")
		action := f.String("action", "", "drain, resume or stop (pause and cancel all jobs)")
		if err := parseFlags(f, args); err != nil {
			return err
		}
		if *action != "drain" && *action != "resume" && *action != "stop" {
			return errors.New("specify --action drain, resume or stop")
		}
		data, err := cmd.call(ctx, adminRequest{method: http.MethodPost, path: "api/maintenance", input: map[string]string{"node_id": *node, "action": *action}})
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(data)
	}
	scope := f.String("scope", "", "worker, viewer, operator or admin")
	mobile := f.Bool("mobile", false, "create a phone link (default viewer)")
	target := f.String("target", "", "operator target node ID or *")
	address := f.String("direct", "", "direct Hub URL for the joining device")
	ttl := f.Int("ttl", 180, "invitation lifetime in seconds")
	qr := f.String("qr", "", "create a private QR PNG")
	if err := parseFlags(f, args); err != nil {
		return err
	}
	data, err := cmd.call(ctx, adminRequest{method: http.MethodPost, path: "api/invites", input: map[string]any{"scope": *scope, "target": *target, "hub": *address, "ttl_sec": *ttl, "mobile": *mobile}})
	if err != nil {
		return err
	}
	var result hub.InviteResult
	if err = json.Unmarshal(data, &result); err != nil {
		return err
	}
	if *qr != "" {
		raw, err := base64.StdEncoding.DecodeString(result.QR)
		if err != nil {
			return err
		}
		file, err := os.OpenFile(*qr, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = file.Write(raw)
		if err = errors.Join(err, file.Close()); err != nil {
			return err
		}
		if !cmd.json {
			return nil
		}
	}
	if cmd.json {
		return json.NewEncoder(os.Stdout).Encode(result)
	}
	fmt.Fprintln(os.Stdout, result.Link)
	return nil
}
