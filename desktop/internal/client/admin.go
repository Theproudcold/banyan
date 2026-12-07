package client

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"banyan/internal/hub"
	"banyan/internal/protocol"
)

func (a *API) FetchWatchdog(ctx context.Context) (protocol.WatchdogStatus, error) {
	var result protocol.WatchdogStatus
	_, err := a.request(ctx, http.MethodGet, "api/watchdog", nil, nil, &result, false)
	return result, err
}

func (a *API) ScanWatchdog(ctx context.Context) (protocol.WatchdogStatus, error) {
	var result protocol.WatchdogStatus
	_, err := a.requestWithin(ctx, 30*time.Second, http.MethodPost, "api/watchdog/scan", nil, nil, &result, false)
	return result, err
}

func (a *API) AckWatchdogAlert(ctx context.Context, alertID, action string) (protocol.WatchdogAlert, error) {
	var result protocol.WatchdogAlert
	payload := struct {
		Action string `json:"action"`
	}{action}
	_, err := a.requestWithin(ctx, 30*time.Second, http.MethodPost, "api/watchdog/alerts/"+url.PathEscape(alertID)+"/ack", nil, payload, &result, false)
	return result, err
}

type WorkflowFilter struct {
	SessionID, Status, Mode string
	Offset, Limit           int
}

type WorkflowPage struct {
	Items []protocol.WorkflowRecord
	Total int
}

func (a *API) FetchWorkflows(ctx context.Context, filter WorkflowFilter) (WorkflowPage, error) {
	query := pageQuery("", filter.Status, filter.Offset, filter.Limit)
	if filter.SessionID != "" {
		query.Set("session_id", filter.SessionID)
	}
	if filter.Mode != "" {
		query.Set("mode", filter.Mode)
	}
	var result WorkflowPage
	headers, err := a.request(ctx, http.MethodGet, "api/workflows", query, nil, &result.Items, false)
	total, _ := strconv.Atoi(headers.Get("X-Total-Count"))
	result.Total = max(total, len(result.Items))
	return result, err
}

func (a *API) GetWorkflow(ctx context.Context, id string) (protocol.WorkflowRecord, error) {
	var result protocol.WorkflowRecord
	_, err := a.request(ctx, http.MethodGet, "api/workflows/"+url.PathEscape(id), nil, nil, &result, false)
	return result, err
}

func (a *API) StartWorkflow(ctx context.Context, req protocol.WorkflowRequest) (protocol.WorkflowRecord, error) {
	var result protocol.WorkflowRecord
	_, err := a.requestWithin(ctx, 60*time.Second, http.MethodPost, "api/workflows", nil, req, &result, false)
	return result, err
}

func (a *API) CancelWorkflow(ctx context.Context, id string) (protocol.WorkflowRecord, error) {
	var result protocol.WorkflowRecord
	_, err := a.requestWithin(ctx, 30*time.Second, http.MethodPost, "api/workflows/"+url.PathEscape(id)+"/cancel", nil, nil, &result, false)
	return result, err
}

func (a *API) FetchRouterStatus(ctx context.Context) (protocol.RouterStatus, error) {
	var result protocol.RouterStatus
	_, err := a.request(ctx, http.MethodGet, "api/router", nil, nil, &result, false)
	return result, err
}

func (a *API) FetchRouterThreads(ctx context.Context, state string) ([]protocol.ThreadSubscription, error) {
	var result []protocol.ThreadSubscription
	query := url.Values{}
	if state != "" {
		query.Set("status", state)
	}
	_, err := a.request(ctx, http.MethodGet, "api/router/threads", query, nil, &result, false)
	return result, err
}

func (a *API) FetchRouterThread(ctx context.Context, threadRef string) (protocol.ThreadDetail, error) {
	var result protocol.ThreadDetail
	_, err := a.request(ctx, http.MethodGet, "api/router/thread", url.Values{"ref": {threadRef}}, nil, &result, false)
	return result, err
}

func (a *API) SetRouterThreadState(ctx context.Context, threadRef, state string) (protocol.ThreadSubscription, error) {
	var result protocol.ThreadSubscription
	payload := struct {
		ThreadRef string `json:"thread_ref"`
		Status    string `json:"status"`
	}{threadRef, state}
	_, err := a.request(ctx, http.MethodPost, "api/router/thread/state", nil, payload, &result, false)
	return result, err
}

func (a *API) FetchTriggers(ctx context.Context, limit int) ([]protocol.TriggerRecord, error) {
	var result []protocol.TriggerRecord
	query := url.Values{}
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	_, err := a.request(ctx, http.MethodGet, "api/triggers", query, nil, &result, false)
	return result, err
}

func (a *API) EmitTrigger(ctx context.Context, event protocol.TriggerEvent) (protocol.TriggerRecord, error) {
	var result protocol.TriggerRecord
	_, err := a.requestWithin(ctx, 30*time.Second, http.MethodPost, "api/triggers", nil, event, &result, false)
	return result, err
}

func (a *API) ListTokens(ctx context.Context) ([]hub.TokenInfo, error) {
	var result []hub.TokenInfo
	_, err := a.request(ctx, http.MethodGet, "api/tokens", nil, nil, &result, false)
	return result, err
}

func (a *API) IssueToken(ctx context.Context, nodeID string) (hub.IssuedToken, error) {
	var result hub.IssuedToken
	payload := struct {
		NodeID string `json:"node_id"`
	}{nodeID}
	_, err := a.request(ctx, http.MethodPost, "api/tokens", nil, payload, &result, false)
	return result, err
}

func (a *API) RevokeToken(ctx context.Context, nodeID string) error {
	// JoinPath cleans dot segments, so encode IDs of exactly "." or "..".
	id := url.PathEscape(nodeID)
	switch id {
	case ".":
		id = "%2E"
	case "..":
		id = "%2E%2E"
	}
	_, err := a.request(ctx, http.MethodDelete, "api/tokens/"+id, nil, nil, nil, false)
	return err
}
