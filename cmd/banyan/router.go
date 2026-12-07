package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"text/tabwriter"

	"banyan/internal/protocol"
)

const routerUsage = "Usage: banyan router <status|threads|thread|thread-state|triggers|emit> [flags]"

func runRouter(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if adminGroupHelp(args) {
		_, err := fmt.Fprintln(stdout, routerUsage)
		return err
	}
	action := args[0]
	cmd := newAdminCommand("router "+action, stderr)
	f := cmd.flags
	request := adminRequest{method: http.MethodGet, path: "api/router", query: make(url.Values)}
	var thread struct {
		Ref    string `json:"thread_ref"`
		Status string `json:"status"`
	}
	var event protocol.TriggerEvent
	switch action {
	case "status":
	case "threads":
		f.StringVar(&thread.Status, "status", "", "filter by active, paused, or closed")
		request.path += "/threads"
	case "thread":
		f.StringVar(&thread.Ref, "ref", "", "thread reference")
		request.path += "/thread"
	case "thread-state":
		f.StringVar(&thread.Ref, "ref", "", "thread reference")
		f.StringVar(&thread.Status, "status", "", "new state: active, paused, or closed")
		request.method, request.path, request.input = http.MethodPost, request.path+"/thread/state", &thread
	case "triggers":
		request.path = "api/triggers"
		f.Func("limit", "maximum number of trigger records", func(value string) error {
			limit, err := strconv.Atoi(value)
			if err != nil || limit < 1 {
				return errors.New("must be a positive integer")
			}
			request.query.Set("limit", strconv.Itoa(limit))
			return nil
		})
	case "emit":
		request.method, request.path, request.input = http.MethodPost, "api/triggers", &event
		f.StringVar(&event.Source, "source", "", "trigger source")
		f.StringVar(&event.EventType, "event", "", "event type")
		f.StringVar(&event.Repo, "repo", "", "repository (owner/repo)")
		f.StringVar(&event.ThreadRef, "ref", "", "thread reference")
		f.StringVar(&event.Subject, "subject", "", "event title")
		f.StringVar(&event.Body, "body", "", "event body")
		f.StringVar(&event.Sender, "sender", "", "event sender")
		f.StringVar(&event.DedupeKey, "dedupe-key", "", "event deduplication key")
	default:
		return fmt.Errorf("unknown router action %q\n%s", action, routerUsage)
	}
	if err := parseFlags(f, args[1:]); err != nil {
		return err
	}
	if action == "thread" || action == "thread-state" {
		if strings.TrimSpace(thread.Ref) == "" {
			return errors.New("--ref is required")
		}
	}
	if action == "thread-state" || (action == "threads" && thread.Status != "") {
		switch thread.Status {
		case protocol.ThreadActive, protocol.ThreadPaused, protocol.ThreadClosed:
		default:
			return errors.New("--status must be active, paused, or closed")
		}
	}
	switch action {
	case "threads":
		if thread.Status != "" {
			request.query.Set("status", thread.Status)
		}
	case "thread":
		request.query.Set("ref", thread.Ref)
	case "emit":
		if strings.TrimSpace(event.Source) == "" || strings.TrimSpace(event.EventType) == "" {
			return errors.New("--source and --event are required")
		}
	}
	raw, err := cmd.call(ctx, request)
	if err != nil {
		// A failed emission can still have a recorded routing decision.
		var record protocol.TriggerRecord
		if action != "emit" || json.Unmarshal(raw, &record) != nil || record.Decision == "" {
			return err
		}
	}
	switch action {
	case "status":
		return printAdminResult(stdout, cmd.json, raw, printRouterStatus)
	case "threads":
		return printAdminResult(stdout, cmd.json, raw, printRouterThreads)
	case "thread":
		return printAdminResult(stdout, cmd.json, raw, printRouterThreadDetail)
	case "thread-state":
		return printAdminResult(stdout, cmd.json, raw, printRouterThread)
	case "triggers":
		return printAdminResult(stdout, cmd.json, raw, printRouterTriggers)
	default:
		return errors.Join(err, printAdminResult(stdout, cmd.json, raw, printRouterTrigger))
	}
}

func printRouterStatus(out io.Writer, status protocol.RouterStatus) error {
	stats := status.Stats
	_, err := fmt.Fprintf(out, "Enabled: %t\nRules: %d\nSchedules: %d\nActive threads: %d of %d\nLLM configured: %t\nTriggers: %d total, %d dispatched, %d direct, %d workflows, %d dropped fast, %d dropped slow, %d deduped, %d errors\n",
		status.Enabled, status.RuleCount, status.ScheduleCount, status.ActiveThreads, status.TotalThreads, status.LLMConfigured,
		stats.TotalTriggers, stats.Dispatched, stats.DirectRouted, stats.WorkflowStarted, stats.DroppedFast, stats.DroppedSlow, stats.Deduped, stats.Errors)
	return err
}

func printRouterThreads(out io.Writer, threads []protocol.ThreadSubscription) error {
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "Thread\tStatus\tRepo\tSession\tTriggers\tUpdated at (UTC)")
	for _, thread := range threads {
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%d\t%s\n", cliTableCell(thread.ThreadRef), thread.Status, cliTableCell(thread.Repo),
			thread.SessionID, thread.TriggerCount, adminTime(thread.UpdatedAt))
	}
	return table.Flush()
}

func printRouterThread(out io.Writer, thread protocol.ThreadSubscription) error {
	_, err := fmt.Fprintf(out, "Thread: %s\nStatus: %s\nRepo: %s\nSession: %s\nRule: %s\nTriggers: %d\nUpdated at: %s\n",
		thread.ThreadRef, thread.Status, cmp.Or(thread.Repo, "-"), cmp.Or(thread.SessionID, "-"),
		cmp.Or(thread.Rule, "-"), thread.TriggerCount, adminTime(thread.UpdatedAt))
	return err
}

func printRouterThreadDetail(out io.Writer, thread protocol.ThreadDetail) error {
	if err := printRouterThread(out, thread.ThreadSubscription); err != nil {
		return err
	}
	return printRouterTriggers(out, thread.Triggers)
}

func printRouterTriggers(out io.Writer, records []protocol.TriggerRecord) error {
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "Trigger ID\tSource\tEvent\tThread\tDecision\tReason")
	for _, record := range records {
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\n", record.TriggerID, cliTableCell(record.Event.Source),
			cliTableCell(record.Event.EventType), cliTableCell(record.Event.ThreadRef), record.Decision, cliTableCell(record.Reason))
	}
	return table.Flush()
}

func printRouterTrigger(out io.Writer, record protocol.TriggerRecord) error {
	_, err := fmt.Fprintf(out, "Trigger: %s\nThread: %s\nDecision: %s\nPath: %s\nReason: %s\nRule: %s\nSession: %s\nJob: %s\nWorkflow: %s\n",
		record.TriggerID, record.Event.ThreadRef, record.Decision, record.Path, cmp.Or(record.Reason, "-"), cmp.Or(record.Rule, "-"),
		cmp.Or(record.SessionID, "-"), cmp.Or(record.JobID, "-"), cmp.Or(record.WorkflowID, "-"))
	return err
}
