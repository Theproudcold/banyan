package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"text/tabwriter"

	"banyan/internal/protocol"
)

const watchdogUsage = "Usage: banyan watchdog <status|scan|ack> [flags]"

func runWatchdog(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if adminGroupHelp(args) {
		_, err := fmt.Fprintln(stdout, watchdogUsage)
		return err
	}
	action := args[0]
	cmd := newAdminCommand("watchdog "+action, stderr)
	request := adminRequest{method: http.MethodGet, path: "api/watchdog"}
	var alertID, intervention string
	switch action {
	case "status":
	case "scan":
		request.method, request.path = http.MethodPost, request.path+"/scan"
	case "ack":
		cmd.flags.StringVar(&alertID, "id", "", "watchdog alert ID")
		cmd.flags.StringVar(&intervention, "action", "", "cancel or retry (empty acknowledges the alert)")
	default:
		return fmt.Errorf("unknown watchdog action %q\n%s", action, watchdogUsage)
	}
	if err := parseFlags(cmd.flags, args[1:]); err != nil {
		return err
	}
	if action == "ack" {
		if strings.TrimSpace(alertID) == "" {
			return errors.New("--id is required")
		}
		switch intervention {
		case "", protocol.WatchdogActionCancel, protocol.WatchdogActionRetry:
		default:
			return errors.New("--action must be empty, cancel, or retry")
		}
		request.method, request.path = http.MethodPost, request.path+"/alerts/"+escapeHubPathSegment(alertID)+"/ack"
		request.input = map[string]string{"action": intervention}
	}
	raw, err := cmd.call(ctx, request)
	if err != nil {
		return err
	}
	if action == "ack" {
		return printAdminResult(stdout, cmd.json, raw, printWatchdogAck)
	}
	return printAdminResult(stdout, cmd.json, raw, printWatchdogStatus)
}

func printWatchdogStatus(out io.Writer, status protocol.WatchdogStatus) error {
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintf(table, "Enabled: %t\nAction: %s\nScans: %d\nLast scan: %s\nActive jobs: %d\n",
		status.Enabled, status.Action, status.ScanCount, adminTime(status.LastScanAt), len(status.ActiveJobs))
	if len(status.ActiveJobs) > 0 {
		fmt.Fprintln(table, "Job ID\tNode ID\tStatus\tNode online\tIdle (s)\tOutput (bytes)\tAnomalies")
		for _, job := range status.ActiveJobs {
			fmt.Fprintf(table, "%s\t%s\t%s\t%t\t%d\t%d\t%s\n", job.JobID, cliTableCell(job.NodeID), job.Status,
				job.NodeOnline, job.IdleSec, job.OutputBytes, cmp.Or(strings.Join(job.Anomalies, ", "), "-"))
		}
	}
	unacknowledged := 0
	for _, alert := range status.Alerts {
		if !alert.Acknowledged && alert.ResolvedAt.IsZero() {
			unacknowledged++
		}
	}
	fmt.Fprintf(table, "Alerts: %d (%d unacknowledged)\n", len(status.Alerts), unacknowledged)
	if len(status.Alerts) > 0 {
		fmt.Fprintln(table, "Alert ID\tJob ID\tKind\tSeverity\tAction\tAcknowledged\tResolved\tDetail")
		for _, alert := range status.Alerts {
			fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%t\t%t\t%s\n", alert.AlertID, alert.JobID, alert.Kind,
				alert.Severity, alert.ActionTaken, alert.Acknowledged, !alert.ResolvedAt.IsZero(), cliTableCell(alert.Detail))
		}
	}
	return table.Flush()
}

func printWatchdogAck(out io.Writer, alert protocol.WatchdogAlert) error {
	_, err := fmt.Fprintf(out, "Alert: %s (%s)\nJob: %s\nAcknowledged: %t\nAction: %s\nReplacement job: %s\nDetail: %s\n",
		alert.AlertID, alert.Kind, alert.JobID, alert.Acknowledged, alert.ActionTaken,
		cmp.Or(alert.ReplacementJobID, "-"), alert.Detail)
	return err
}
