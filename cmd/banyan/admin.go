package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"banyan/internal/config"
	"banyan/internal/tlsutil"
)

type adminCommand struct {
	flags                         *flag.FlagSet
	configPath, hubURL, token, ca string
	json                          bool
}

func newAdminCommand(name string, stderr io.Writer) *adminCommand {
	cmd := &adminCommand{flags: flag.NewFlagSet("banyan "+name, flag.ContinueOnError)}
	f := cmd.flags
	f.SetOutput(stderr)
	f.StringVar(&cmd.configPath, "config", defaultConfig, "configuration path")
	f.StringVar(&cmd.hubURL, "hub-url", "", "Hub URL")
	f.StringVar(&cmd.token, "token", "", "Hub bearer token")
	f.StringVar(&cmd.ca, "tls-ca", "", "custom Hub TLS CA PEM path")
	f.BoolVar(&cmd.json, "json", false, "print the result as JSON")
	return cmd
}

func adminGroupHelp(args []string) bool {
	return len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help"
}

type adminRequest struct {
	method string
	path   string
	query  url.Values
	input  any
}

func (cmd *adminCommand) call(ctx context.Context, req adminRequest) (json.RawMessage, error) {
	cfg, err := load(cmd.configPath)
	if err != nil {
		return nil, err
	}
	applyHubConnection(&cfg, cmd.hubURL, cmd.token, cmd.ca)
	if cfg.Token == "" {
		return nil, errors.New("a Hub bearer token is required")
	}
	client, err := tlsutil.HTTPClient(150*time.Second, cfg.TLSCA, true)
	if err != nil {
		return nil, err
	}
	defer client.CloseIdleConnections()
	api := hubAPI{client: client, cfg: cfg, name: "Hub"}
	return api.call(ctx, req.method, req.path, req.query.Encode(), req.input)
}

type hubAPI struct {
	client *http.Client
	cfg    config.Config
	name   string
}

func (api hubAPI) call(ctx context.Context, method, path, query string, input any) (json.RawMessage, error) {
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
		var raw json.RawMessage
		_ = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&raw)
		var failure struct{ Error string }
		_ = json.Unmarshal(raw, &failure)
		if failure.Error != "" {
			return raw, fmt.Errorf("%s request failed (%s): %s", api.name, res.Status, failure.Error)
		}
		return raw, fmt.Errorf("%s request failed (%s)", api.name, res.Status)
	}
	var raw json.RawMessage
	if err := json.NewDecoder(res.Body).Decode(&raw); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return raw, nil
}

func escapeHubPathSegment(segment string) string {
	// ServeMux cleans literal dot segments before matching the route.
	switch segment {
	case ".":
		return "%2E"
	case "..":
		return "%2E%2E"
	default:
		return url.PathEscape(segment)
	}
}

func printAdminResult[T any](out io.Writer, asJSON bool, raw json.RawMessage, printText func(io.Writer, T) error) error {
	var result T
	if err := json.Unmarshal(raw, &result); err != nil {
		return fmt.Errorf("decode Hub response: %w", err)
	}
	if asJSON {
		return json.NewEncoder(out).Encode(result)
	}
	return printText(out, result)
}

func adminTime(value time.Time) string {
	if value.IsZero() {
		return "-"
	}
	return value.UTC().Format(time.RFC3339)
}
