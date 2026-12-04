package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/mcp"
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
		fmt.Fprintln(os.Stdout, "Usage: banyan <init|hub|worker|status|mcp> [flags]")
		return nil
	}
	flags := flag.NewFlagSet("banyan "+args[0], flag.ContinueOnError)
	switch args[0] {
	case "init":
		preset := flags.String("preset", "", "workstation, win-runner or linux-server")
		out := flags.String("out", defaultConfig, "path for the new configuration")
		address := flags.String("hub-url", "", "hub URL")
		token := flags.String("token", "", "shared bearer token (generated if omitted)")
		nodeID := flags.String("node-id", "", "unique worker ID (defaults to hostname)")
		nodeName := flags.String("node-name", "", "worker display name (defaults to hostname)")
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
		if err := cfg.SaveNew(*out); err != nil {
			return err
		}
		fmt.Fprintln(os.Stdout, "Wrote", *out)
		return nil
	case "hub":
		path := flags.String("config", defaultConfig, "configuration path")
		listen := flags.String("listen", "", "HTTP listen address")
		token := flags.String("token", "", "shared bearer token")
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
		return runHub(ctx, cfg)
	case "worker", "status", "mcp":
		path := flags.String("config", defaultConfig, "configuration path")
		address := flags.String("hub-url", "", "hub URL")
		token := flags.String("token", "", "shared bearer token")
		if err := parseFlags(flags, args[1:]); err != nil {
			return err
		}
		cfg, err := load(*path)
		if err != nil {
			return err
		}
		cfg.HubURL = cmp.Or(*address, os.Getenv("BANYAN_HUB_URL"), cfg.HubURL)
		cfg.Token = cmp.Or(*token, os.Getenv("BANYAN_TOKEN"), cfg.Token)
		if args[0] == "status" {
			return showStatus(ctx, cfg)
		}
		if args[0] == "mcp" {
			server, err := mcp.New(cfg.HubURL, cfg.Token, os.Stderr)
			if err != nil {
				return err
			}
			if err := server.Serve(ctx, os.Stdin, os.Stdout); !errors.Is(err, context.Canceled) {
				return err
			}
			return nil
		}
		node, err := worker.New(cfg, worker.WithLogger(log.New(os.Stderr, "worker: ", log.LstdFlags)))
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

func runHub(ctx context.Context, cfg config.Config) error {
	logger := log.New(os.Stderr, "hub: ", log.LstdFlags)
	mesh, err := hub.New(cfg, hub.WithLogger(logger))
	if err != nil {
		return err
	}
	defer mesh.Close()
	listener, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return err
	}
	defer listener.Close()
	host, port, _ := net.SplitHostPort(listener.Addr().String())
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	dashboard := url.URL{Scheme: "http", Host: net.JoinHostPort(host, port), Path: "/"}
	logger.Printf("listening on %s (dashboard %s)", listener.Addr(), dashboard.String())
	server := &http.Server{
		Addr: cfg.ListenAddr, Handler: mesh,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 150 * time.Second, IdleTimeout: 60 * time.Second,
	}
	stopped := make(chan error, 1)
	go func() { stopped <- server.Serve(listener) }()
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
	address, err := url.Parse(cfg.HubURL)
	if err != nil || address.Hostname() == "" || address.User != nil || address.Fragment != "" {
		return errors.New("invalid hub URL")
	}
	switch address.Scheme {
	case "http", "https":
	case "ws":
		address.Scheme = "http"
	case "wss":
		address.Scheme = "https"
	default:
		return errors.New("hub URL must use http, https, ws or wss")
	}
	if base, ok := strings.CutSuffix(address.Path, "/ws/worker"); ok {
		address.Path, address.RawPath = base, ""
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address.JoinPath("api", "status").String(), nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+cfg.Token)
	client := &http.Client{Timeout: 5 * time.Second}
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
