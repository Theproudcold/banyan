package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"banyan/internal/bridge"
	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/mcp"
	"banyan/internal/plugin"
	"banyan/internal/tlsutil"
	"banyan/internal/version"
	"banyan/internal/worker"
)

const defaultConfig = "banyan.json"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprintln(os.Stdout, "Usage: banyan <init|hub|worker|status|ssh|token|watchdog|router|mcp|version|doctor|service|identity|bridge|invite|join|maintenance> [flags]\n       banyan plugin ego-lite")
		return nil
	}
	flags := flag.NewFlagSet("banyan "+args[0], flag.ContinueOnError)
	switch args[0] {
	case "bridge":
		return runBridge(ctx, flags, args[1:])
	case "join":
		return runJoin(ctx, flags, args[1:])
	case "maintenance", "invite":
		return runAccess(ctx, args[0], args[1:])
	case "identity":
		path := flags.String("config", defaultConfig, "configuration path")
		if err := parseFlags(flags, args[1:]); err != nil {
			return err
		}
		cfg, err := load(*path)
		if err != nil {
			return err
		}
		id, err := bridge.LoadIdentity(cfg.DataDir)
		if err != nil {
			return err
		}
		fmt.Fprintln(os.Stdout, id.Pin)
		return nil
	case "version":
		asJSON := flags.Bool("json", false, "print build metadata as JSON")
		if err := parseFlags(flags, args[1:]); err != nil {
			return err
		}
		info := version.Current()
		if *asJSON {
			encoder := json.NewEncoder(os.Stdout)
			encoder.SetIndent("", "  ")
			return encoder.Encode(info)
		}
		_, err := fmt.Fprintf(os.Stdout, "banyan %s (commit %s, built %s, %s, %s/%s)\n",
			info.Version, info.Commit, info.BuildDate, info.GoVersion, info.OS, info.Arch)
		return err
	case "doctor":
		return runDoctor(ctx, flags, args[1:], os.Stdout)
	case "service":
		return runService(ctx, args[1:], os.Stdout)
	case "ssh":
		return runSSH(ctx, args[1:], os.Stdin, os.Stdout, os.Stderr)
	case "token":
		return runToken(ctx, args[1:], os.Stdout, os.Stderr)
	case "watchdog":
		return runWatchdog(ctx, args[1:], os.Stdout, os.Stderr)
	case "router":
		return runRouter(ctx, args[1:], os.Stdout, os.Stderr)
	case "plugin":
		if len(args) == 2 && (args[1] == "-h" || args[1] == "--help") {
			fmt.Fprintln(os.Stdout, "Usage: banyan plugin ego-lite")
			return nil
		}
		if len(args) != 2 || args[1] != "ego-lite" {
			return errors.New("usage: banyan plugin ego-lite")
		}
		if err := plugin.ServeEgoLite(ctx, os.Stdin, os.Stdout); !errors.Is(err, context.Canceled) {
			return err
		}
		return nil
	case "init":
		preset := flags.String("preset", "", "workstation, win-runner or linux-server")
		out := flags.String("out", defaultConfig, "path for the new configuration")
		address := flags.String("hub-url", "", "hub URL")
		token := flags.String("token", "", "shared bearer token (generated if omitted)")
		pairCode := flags.String("pair-code", "", "one-time worker pairing code (requires --hub-url)")
		nodeID := flags.String("node-id", "", "unique worker ID (random by default, specify the ID for a bound token)")
		nodeName := flags.String("node-name", "", "worker display name (defaults to hostname)")
		tlsCA := flags.String("tls-ca", "", "custom TLS CA PEM path")
		var plugins []string
		flags.Func("plugins", "comma-separated plugin names (may be repeated)", func(value string) error {
			for name := range strings.SplitSeq(value, ",") {
				if name = strings.TrimSpace(name); name != "" {
					plugins = append(plugins, name)
				}
			}
			return nil
		})
		if err := parseFlags(flags, args[1:]); err != nil {
			return err
		}
		if *preset == "" {
			return errors.New("--preset is required")
		}
		cfg, err := config.GeneratePreset(*preset, plugins, *address, *token)
		if err != nil {
			return err
		}
		if *nodeID != "" {
			cfg.NodeID = strings.TrimSpace(*nodeID)
			if cfg.NodeID == "" {
				return errors.New("--node-id must not be blank")
			}
		}
		if *nodeName != "" {
			cfg.NodeName = *nodeName
		}
		cfg.TLSCA = *tlsCA
		if *pairCode != "" {
			if *address == "" || *token != "" || *nodeID != "" {
				return errors.New("--pair-code requires --hub-url and cannot be combined with --token or --node-id")
			}
			if _, err := os.Lstat(*out); !errors.Is(err, os.ErrNotExist) {
				if err != nil {
					return err
				}
				return fmt.Errorf("%s: %w", *out, os.ErrExist)
			}
			dataDir, err := filepath.Abs(*out + ".data")
			if err != nil {
				return err
			}
			cfg.DataDir = dataDir
			if _, err := bridge.PairWorker(ctx, &cfg, *pairCode, "", ""); err != nil {
				return err
			}
		}
		if err := cfg.SaveNew(*out); err != nil {
			return err
		}
		fmt.Fprintln(os.Stdout, "Wrote", *out)
		return nil
	case "hub":
		regions := flags.String("regions", "", "comma-separated name[@priority]=host:port relay regions")
		relay := flags.String("bridge", "", "outbound Bridge address (host:port)")
		relayCA := flags.String("bridge-ca", "", "private relay CA PEM path")
		path := flags.String("config", defaultConfig, "configuration path")
		listen := flags.String("listen", "", "HTTP listen address")
		token := flags.String("token", "", "shared bearer token")
		tlsCert := flags.String("tls-cert", "", "Hub TLS certificate PEM path")
		tlsKey := flags.String("tls-key", "", "Hub TLS private key PEM path")
		if err := parseFlags(flags, args[1:]); err != nil {
			return err
		}
		cfg, err := load(*path)
		if err != nil {
			return err
		}
		if *listen != "" {
			cfg.ListenAddr = *listen
		}
		if *token != "" {
			cfg.Token = *token
		}
		cfg.TLSCert = cmp.Or(*tlsCert, cfg.TLSCert)
		cfg.TLSKey = cmp.Or(*tlsKey, cfg.TLSKey)
		cfg.BridgeAddr = cmp.Or(*relay, cfg.BridgeAddr)
		if *regions != "" {
			cfg.BridgeRegions, err = config.ParseRegions(*regions)
			if err != nil {
				return err
			}
			cfg.BridgeAddr = *relay
		}
		cfg.BridgeCA = cmp.Or(*relayCA, cfg.BridgeCA)
		return runHub(ctx, cfg, *path)
	case "worker", "status", "mcp":
		path := flags.String("config", defaultConfig, "configuration path")
		address := flags.String("hub-url", "", "hub URL")
		token := flags.String("token", "", "shared bearer token")
		tlsCA := flags.String("tls-ca", "", "custom TLS CA PEM path")
		var stdio bool
		if args[0] == "worker" {
			flags.BoolVar(&stdio, "stdio", false, "serve the worker protocol over stdin and stdout")
		}
		if err := parseFlags(flags, args[1:]); err != nil {
			return err
		}
		cfg, err := load(*path)
		if err != nil {
			return err
		}
		applyHubConnection(&cfg, *address, *token, *tlsCA)
		if args[0] == "status" {
			return showStatus(ctx, cfg)
		}
		if args[0] == "mcp" {
			server, err := mcp.NewWithConfig(cfg, os.Stderr)
			if err != nil {
				return err
			}
			server.SetOffload(cfg.Offload)
			if err := server.Serve(ctx, os.Stdin, os.Stdout); !errors.Is(err, context.Canceled) {
				return err
			}
			return nil
		}
		logger := worker.WithLogger(log.New(os.Stderr, "worker: ", log.LstdFlags))
		if stdio {
			node, err := worker.NewStdio(cfg, logger)
			if err != nil {
				return err
			}
			if err := runStdioWorker(ctx, node); !errors.Is(err, context.Canceled) {
				return err
			}
			return nil
		}
		node, err := worker.New(cfg, logger, worker.WithConfigSaver(func(next config.Config) error {
			return saveWorkerNodeConfig(*path, cfg, next)
		}))
		if err != nil {
			return err
		}
		if err := node.Run(ctx); !errors.Is(err, context.Canceled) {
			return err
		}
		return nil
	default:
		return fmt.Errorf("unknown subcommand %q (use banyan --help)", args[0])
	}
}

func parseFlags(flags *flag.FlagSet, args []string) error {
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	return nil
}

func load(path string) (config.Config, error) {
	cfg, err := config.Load(path)
	if path == defaultConfig && errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	return cfg, err
}

func applyHubConnection(cfg *config.Config, address, token, tlsCA string) {
	cfg.HubURL = cmp.Or(address, os.Getenv("BANYAN_HUB_URL"), cfg.HubURL)
	cfg.Token = cmp.Or(token, os.Getenv("BANYAN_TOKEN"), cfg.Token)
	cfg.TLSCA = cmp.Or(tlsCA, os.Getenv("BANYAN_TLS_CA"), cfg.TLSCA)
}

func runHub(ctx context.Context, cfg config.Config, configPath string) error {
	if err := tlsutil.ValidateServerPair(cfg.TLSCert, cfg.TLSKey); err != nil {
		return err
	}
	logger := log.New(os.Stderr, "hub: ", log.LstdFlags)
	mesh, err := hub.New(cfg, hub.WithLogger(logger), cliManagement(configPath, cfg))
	if err != nil {
		return err
	}
	defer mesh.Close()
	listener, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return err
	}
	defer listener.Close()
	discoveryAddr := net.JoinHostPort("0.0.0.0", strconv.Itoa(hub.DiscoverPort))
	responder, err := hub.StartDiscoveryResponderWithTLS(discoveryAddr, mesh.HubName(), listener.Addr().(*net.TCPAddr).Port,
		cfg.TLSCert != "", mesh.OnlineNodeCount, logger)
	if err != nil {
		logger.Printf("warning: could not start LAN discovery: %v", err)
	} else {
		defer responder.Close()
	}
	host, port, _ := net.SplitHostPort(listener.Addr().String())
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	dashboard := url.URL{Scheme: "http", Host: net.JoinHostPort(host, port), Path: "/"}
	if cfg.TLSCert != "" {
		dashboard.Scheme = "https"
	}
	logger.Printf("listening on %s (dashboard %s)", listener.Addr(), dashboard.String())
	server := &http.Server{
		Addr: cfg.ListenAddr, Handler: mesh,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 150 * time.Second, IdleTimeout: 60 * time.Second,
	}
	stopped := make(chan error, 1)
	go func() {
		if cfg.TLSCert != "" {
			stopped <- server.ServeTLS(listener, cfg.TLSCert, cfg.TLSKey)
			return
		}
		stopped <- server.Serve(listener)
	}()
	select {
	case err := <-stopped:
		return err
	case <-ctx.Done():
		mesh.Close()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return server.Shutdown(shutdownCtx)
	}
}

func showStatus(ctx context.Context, cfg config.Config) error {
	if cfg.Token == "" {
		return errors.New("status requires a hub bearer token")
	}
	request, err := hubStatusRequest(ctx, cfg)
	if err != nil {
		return err
	}
	client, err := bridge.HTTPClient(cfg, 10*time.Second, true)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("hub status request failed: %s", response.Status)
	}
	var status json.RawMessage
	if err := json.NewDecoder(response.Body).Decode(&status); err != nil {
		return err
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(status)
}

func hubStatusRequest(ctx context.Context, cfg config.Config) (*http.Request, error) {
	return hubAPIRequest(ctx, cfg, http.MethodGet, "api/status", nil)
}

func hubAPIRequest(ctx context.Context, cfg config.Config, method, path string, body io.Reader) (*http.Request, error) {
	address, err := url.Parse(cfg.HubURL)
	if err != nil || address.Hostname() == "" || address.User != nil || address.Fragment != "" {
		return nil, errors.New("invalid hub URL")
	}
	switch address.Scheme {
	case "http", "https":
	case "ws":
		address.Scheme = "http"
	case "wss":
		address.Scheme = "https"
	default:
		return nil, errors.New("hub URL must use http, https, ws or wss")
	}
	if base, ok := strings.CutSuffix(address.Path, "/ws/worker"); ok {
		address.Path, address.RawPath = base, ""
	}
	request, err := http.NewRequestWithContext(ctx, method, address.JoinPath(path).String(), body)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+cfg.Token)
	return request, nil
}
