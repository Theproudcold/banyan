package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"text/tabwriter"

	"banyan/internal/hub"
)

const tokenUsage = "Usage: banyan token <list|issue|revoke> [flags]"

func runToken(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if adminGroupHelp(args) {
		_, err := fmt.Fprintln(stdout, tokenUsage)
		return err
	}
	action := args[0]
	cmd := newAdminCommand("token "+action, stderr)
	var nodeID string
	switch action {
	case "list":
	case "issue", "revoke":
		cmd.flags.StringVar(&nodeID, "node-id", "", "worker node ID")
	default:
		return fmt.Errorf("unknown token action %q\n%s", action, tokenUsage)
	}
	if err := parseFlags(cmd.flags, args[1:]); err != nil {
		return err
	}
	if action != "list" && strings.TrimSpace(nodeID) == "" {
		return errors.New("--node-id is required")
	}
	request := adminRequest{method: http.MethodGet, path: "api/tokens"}
	switch action {
	case "issue":
		request.method = http.MethodPost
		request.input = map[string]string{"node_id": nodeID}
	case "revoke":
		request.method = http.MethodDelete
		request.path += "/" + escapeHubPathSegment(nodeID)
	}
	raw, err := cmd.call(ctx, request)
	if err != nil {
		return err
	}
	switch action {
	case "list":
		return printAdminResult(stdout, cmd.json, raw, printTokenList)
	case "issue":
		return printAdminResult(stdout, cmd.json, raw, printIssuedToken)
	default:
		if cmd.json {
			return json.NewEncoder(stdout).Encode(struct {
				NodeID  string `json:"node_id"`
				Revoked bool   `json:"revoked"`
			}{NodeID: nodeID, Revoked: true})
		}
		_, err := fmt.Fprintf(stdout, "Revoked token for %q\n", nodeID)
		return err
	}
}

func printTokenList(out io.Writer, tokens []hub.TokenInfo) error {
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "Node ID\tSource\tScope\tTarget\tCreated at (UTC)")
	for _, token := range tokens {
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", cliTableCell(token.NodeID), token.Source,
			cliTableCell(cmp.Or(token.Scope, "-")), cliTableCell(cmp.Or(token.Target, "-")), adminTime(token.CreatedAt))
	}
	return table.Flush()
}

func printIssuedToken(out io.Writer, token hub.IssuedToken) error {
	_, err := fmt.Fprintf(out, "Node ID: %q\nCreated at: %s\nToken (shown once): %s\n",
		token.NodeID, adminTime(token.CreatedAt), token.Token)
	return err
}
