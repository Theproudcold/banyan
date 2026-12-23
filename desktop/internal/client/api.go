package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"banyan/internal/bridge"
	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/logclean"
	"banyan/internal/protocol"
	"banyan/internal/sshconn"
	"banyan/internal/sshhost"
	"banyan/internal/tlsutil"
)

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

var sharedTransport = func() *http.Transport {
	transport, ok := http.DefaultTransport.(*http.Transport)
	if ok {
		transport = transport.Clone()
	} else {
		transport = &http.Transport{}
	}
	transport.Proxy = proxyUnlessLocal
	return transport
}()

func proxyUnlessLocal(req *http.Request) (*url.URL, error) {
	if req == nil || req.URL == nil || isLocalOrLANHost(req.URL.Hostname()) {
		return nil, nil
	}
	return http.ProxyFromEnvironment(req)
}

func isLocalOrLANHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || cgnatPrefix.Contains(ip)
}

type API struct {
	base  *url.URL
	token string
	http  *http.Client
}

func New(address, token string) (*API, error) {
	return NewWithTLS(address, token, "")
}

func NewWithTLS(address, token, tlsCA string) (*API, error) {
	address = strings.TrimSpace(address)
	tlsCA = strings.TrimSpace(tlsCA)
	if address != "" && !strings.Contains(address, "://") {
		scheme := "http"
		if tlsCA != "" {
			scheme = "https"
		}
		address = scheme + "://" + address
	}
	base, err := url.Parse(address)
	if err != nil || base.Hostname() == "" || base.User != nil || base.Fragment != "" || base.RawQuery != "" {
		return nil, errors.New("请输入有效的主机地址，例如 192.168.1.50:7788")
	}
	switch base.Scheme {
	case "http", "https":
	case "ws":
		base.Scheme = "http"
	case "wss":
		base.Scheme = "https"
	default:
		return nil, errors.New("主机地址需要使用 HTTP 或 HTTPS")
	}
	if port := base.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return nil, errors.New("主机端口需要在 1 到 65535 之间")
		}
	}
	if path, ok := strings.CutSuffix(strings.TrimRight(base.Path, "/"), "/ws/worker"); ok {
		base.Path, base.RawPath = path, ""
	}
	transport := sharedTransport
	if tlsCA != "" {
		tlsConfig, err := tlsutil.ClientConfig(tlsCA)
		if err != nil {
			return nil, fmt.Errorf("无法加载自定义 TLS CA 证书：%w", err)
		}
		transport = sharedTransport.Clone()
		transport.TLSClientConfig = tlsConfig
	}
	return &API{base: base, token: strings.TrimSpace(token), http: &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (a *API) Address() string { return a.base.String() }

func NewWithConfig(cfg config.Config) (*API, error) {
	api, err := NewWithTLS(cfg.HubURL, cfg.Token, cfg.TLSCA)
	if err != nil {
		return nil, err
	}
	return api, bridge.Configure(api.http, cfg)
}

func (a *API) Maintenance(ctx context.Context, node, action string) error {
	_, err := a.request(ctx, "POST", "api/maintenance", nil, map[string]string{"action": action, "node_id": node}, nil, false)
	return err
}

func (a *API) UpdateDeviceGroup(ctx context.Context, change hub.DeviceGroupRequest) error {
	_, err := a.request(ctx, http.MethodPost, "api/devices/group", nil, change, nil, false)
	if e, ok := errors.AsType[*HTTPError](err); ok && e.Status == http.StatusConflict {
		return errors.New("设备身份或分组已变化，请刷新后重新确认")
	}
	return err
}

func (a *API) Invite(ctx context.Context, address, scope, target string) (hub.InviteResult, error) {
	var result hub.InviteResult
	_, err := a.request(ctx, "POST", "api/invites", nil, map[string]any{"scope": scope, "target": target, "hub": address}, &result, false)
	return result, err
}

type HTTPError struct {
	Status  int
	Message string
}

func (e *HTTPError) Error() string { return e.Message }

func (a *API) request(ctx context.Context, method, path string, query url.Values, payload, result any, public bool) (http.Header, error) {
	return a.requestWithin(ctx, 5*time.Second, method, path, query, payload, result, public)
}

type rawImage struct {
	data []byte
	mime string
}

func (a *API) requestWithin(ctx context.Context, timeout time.Duration, method, path string, query url.Values, payload, result any, public bool, headers ...http.Header) (http.Header, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(raw)
	}
	target := a.base.JoinPath(path)
	target.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, method, target.String(), body)
	if err != nil {
		return nil, errors.New("无法使用该主机地址")
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if !public {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	for _, header := range headers {
		for name, values := range header {
			for _, value := range values {
				req.Header.Add(name, value)
			}
		}
	}
	resp, err := a.http.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, context.Canceled
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("主机响应超时：%w", context.DeadlineExceeded)
		}
		return nil, errors.New("无法连接主机，请检查主机是否运行、地址和网络是否正确")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		message := fmt.Sprintf("主机返回 HTTP %d，请稍后重试", resp.StatusCode)
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			message = "主机拒绝了连接，请更新 Token 或重新配对"
			if public {
				message = "配对码错误、已过期或已使用，请在主机上生成新码"
			}
		case http.StatusTooManyRequests:
			message = "配对尝试次数过多，请等待 60 秒后再试"
		case http.StatusConflict:
			message = "当前任务或设备状态已变化，请刷新后重试"
		case http.StatusBadRequest:
			message = "主机拒绝了请求，请检查填写内容"
		case http.StatusBadGateway:
			message = "主机未能从执行设备取得有效结果"
		case http.StatusNotFound:
			message = "主机上找不到该接口或记录，请检查主机版本"
		case http.StatusServiceUnavailable:
			message = "设备暂时离线，请等待设备重新连接"
		}
		switch {
		case strings.HasPrefix(path, "api/nodes/") && strings.HasSuffix(path, "/config"),
			resp.StatusCode == http.StatusForbidden, resp.StatusCode == http.StatusBadRequest,
			resp.StatusCode == http.StatusConflict, resp.StatusCode == http.StatusBadGateway:
			var detail struct{ Error string }
			if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&detail) == nil && detail.Error != "" {
				if public && path == "api/pair/claim" && detail.Error == "this pairing code only permits worker access" {
					return nil, &HTTPError{resp.StatusCode, "该配对码仅用于副机接入，请在主机生成控制端配对码"}
				}
				message += "：" + a.redactError(detail.Error)
			}
		}
		return nil, &HTTPError{resp.StatusCode, message}
	}
	if raw, ok := result.(*rawImage); ok {
		if resp.ContentLength > logclean.MaxRawArtifactBytes {
			return nil, errors.New("原图超过 16 MiB")
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, logclean.MaxRawArtifactBytes+1))
		if ctx.Err() != nil {
			return nil, fmt.Errorf("读取原图中断：%w", ctx.Err())
		}
		if err != nil || len(data) == 0 || resp.ContentLength >= 0 && int64(len(data)) != resp.ContentLength {
			return nil, errors.New("原图内容不完整，请重新读取")
		}
		if len(data) > logclean.MaxRawArtifactBytes {
			return nil, errors.New("原图超过 16 MiB")
		}
		contentType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if err != nil {
			return nil, errors.New("主机未返回有效的原图类型")
		}
		raw.data, raw.mime = data, contentType
	} else if result != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(result); err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("读取主机响应中断：%w", ctx.Err())
			}
			return nil, errors.New("主机返回的数据无法读取，请检查主机版本")
		}
	} else {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	}
	return resp.Header, nil
}

func (a *API) FetchStatus(ctx context.Context) (hub.Status, error) {
	var status hub.Status
	_, err := a.request(ctx, http.MethodGet, "api/status", nil, nil, &status, false)
	return status, err
}

func (a *API) FetchWorkerSelf(ctx context.Context) (hub.WorkerSelf, error) {
	var self hub.WorkerSelf
	_, err := a.request(ctx, http.MethodGet, "api/worker/self", nil, nil, &self, false)
	return self, err
}

type SSHHostsResponse struct {
	Hosts    []sshhost.HostView `json:"hosts"`
	Settings sshhost.Settings   `json:"settings"`
}

const sshHostsPath = "api/ssh-hosts"
const sshOperationTimeout = 30 * time.Second

func (a *API) SSHHosts(ctx context.Context) (SSHHostsResponse, error) {
	var result SSHHostsResponse
	_, err := a.request(ctx, http.MethodGet, sshHostsPath, nil, nil, &result, false)
	return result, err
}

func (a *API) UpdateSSHSettings(ctx context.Context, defaultMirrorURL string) (sshhost.Settings, error) {
	payload := struct {
		URL string `json:"default_binary_mirror_url"`
	}{defaultMirrorURL}
	var result sshhost.Settings
	_, err := a.request(ctx, http.MethodPut, sshHostsPath+"/settings", nil, payload, &result, false)
	return result, err
}

func (a *API) SSHConfigEntries(ctx context.Context) ([]sshconn.SSHConfigEntry, error) {
	var result struct {
		Entries []sshconn.SSHConfigEntry `json:"entries"`
	}
	_, err := a.request(ctx, http.MethodGet, sshHostsPath+"/ssh-config", nil, nil, &result, false)
	return result.Entries, err
}

func (a *API) TestSSHHost(ctx context.Context, req sshhost.TestRequest) (sshhost.TestResult, error) {
	var result sshhost.TestResult
	_, err := a.requestWithin(ctx, sshOperationTimeout, http.MethodPost, sshHostsPath+"/test", nil, req, &result, false)
	return result, err
}

func (a *API) CreateSSHHost(ctx context.Context, req sshhost.HostMutationRequest) (sshhost.HostView, error) {
	var result sshhost.HostView
	_, err := a.requestWithin(ctx, sshOperationTimeout, http.MethodPost, sshHostsPath, nil, req, &result, false)
	return result, err
}

func (a *API) UpdateSSHHost(ctx context.Context, id string, req sshhost.HostMutationRequest) (sshhost.HostView, error) {
	var result sshhost.HostView
	_, err := a.requestWithin(ctx, sshOperationTimeout, http.MethodPut, sshHostPath(id), nil, req, &result, false)
	return result, err
}

func (a *API) DeleteSSHHost(ctx context.Context, id string, cleanupRemote bool) error {
	query := url.Values{"cleanup_remote": {strconv.FormatBool(cleanupRemote)}}
	_, err := a.requestWithin(ctx, sshOperationTimeout, http.MethodDelete, sshHostPath(id), query, nil, nil, false)
	return err
}

func (a *API) ConnectSSHHost(ctx context.Context, id string) error {
	_, err := a.request(ctx, http.MethodPost, sshHostPath(id)+"/connect", nil, nil, nil, false)
	return err
}

func (a *API) DisconnectSSHHost(ctx context.Context, id string) error {
	_, err := a.requestWithin(ctx, 20*time.Second, http.MethodPost, sshHostPath(id)+"/disconnect", nil, nil, nil, false)
	return err
}

func (a *API) RedeploySSHHost(ctx context.Context, id string) error {
	_, err := a.request(ctx, http.MethodPost, sshHostPath(id)+"/redeploy", nil, nil, nil, false)
	return err
}

func sshHostPath(id string) string {
	return sshHostsPath + "/" + url.PathEscape(id)
}

// IsBanyanHub checks the status endpoint without sending any credentials.
func IsBanyanHub(ctx context.Context, address string) bool {
	return IsBanyanHubWithTLS(ctx, address, "")
}

func IsBanyanHubWithTLS(ctx context.Context, address, tlsCA string) bool {
	api, err := NewWithTLS(address, "", tlsCA)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, api.base.JoinPath("api", "status").String(), nil)
	if err != nil {
		return false
	}
	resp, err := api.http.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return true
	}
	if resp.StatusCode != http.StatusUnauthorized ||
		!strings.Contains(strings.ToLower(strings.Join(resp.Header.Values("WWW-Authenticate"), ",")), "bearer") {
		return false
	}
	var detail struct{ Error string }
	return json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&detail) == nil && detail.Error == "valid bearer token required"
}

type JobPage struct {
	Items []protocol.JobRecord
	Total int
}

type JobFilter struct {
	NodeID, Status, SessionID string
	Offset, Limit             int
}

func (a *API) FetchJobs(ctx context.Context, filter JobFilter) (JobPage, error) {
	query := pageQuery(filter.NodeID, filter.Status, filter.Offset, filter.Limit)
	if filter.SessionID != "" {
		query.Set("session_id", filter.SessionID)
	}
	var page JobPage
	headers, err := a.request(ctx, http.MethodGet, "api/jobs", query, nil, &page.Items, false)
	page.Total, _ = strconv.Atoi(headers.Get("X-Total-Count"))
	page.Total = max(page.Total, len(page.Items))
	return page, err
}

type SessionPage struct {
	Items []protocol.SessionSummary
	Total int
}

type SessionFilter struct {
	NodeID, Status, Origin string
	Offset, Limit          int
}

func pageQuery(nodeID, status string, offset, limit int) url.Values {
	query := url.Values{"offset": {strconv.Itoa(offset)}}
	if limit != 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	if nodeID != "" {
		query.Set("node_id", nodeID)
	}
	if status != "" {
		query.Set("status", status)
	}
	return query
}

func (a *API) FetchSessions(ctx context.Context, filter SessionFilter) (SessionPage, error) {
	query := pageQuery(filter.NodeID, filter.Status, filter.Offset, filter.Limit)
	if filter.Origin != "" {
		query.Set("origin", filter.Origin)
	}
	var page SessionPage
	headers, err := a.request(ctx, http.MethodGet, "api/sessions", query, nil, &page.Items, false)
	page.Total, _ = strconv.Atoi(headers.Get("X-Total-Count"))
	page.Total = max(page.Total, len(page.Items))
	return page, err
}

func (a *API) GetSession(ctx context.Context, id string) (protocol.SessionDetail, error) {
	var detail protocol.SessionDetail
	if !protocol.ValidSessionID(id) {
		return detail, errors.New("会话编号无效")
	}
	_, err := a.request(ctx, http.MethodGet, "api/sessions/"+id, nil, nil, &detail, false)
	return detail, err
}

func (a *API) CancelSession(ctx context.Context, id string) (protocol.CancelSessionResponse, error) {
	var result protocol.CancelSessionResponse
	if !protocol.ValidSessionID(id) {
		return result, errors.New("会话编号无效")
	}
	_, err := a.request(ctx, http.MethodPost, "api/sessions/"+id+"/cancel", nil, nil, &result, false)
	return result, err
}

func (a *API) GetJob(ctx context.Context, id string) (protocol.JobRecord, error) {
	var job protocol.JobRecord
	if !protocol.ValidJobID(id) {
		return job, errors.New("任务编号无效")
	}
	_, err := a.request(ctx, http.MethodGet, "api/jobs/"+id, nil, nil, &job, false)
	return job, err
}

func (a *API) RunCommand(ctx context.Context, req protocol.JobRequest) (protocol.JobRecord, error) {
	return a.submit(ctx, 15*time.Second, "run", req)
}

func (a *API) RunPipeline(ctx context.Context, req protocol.PipelineRequest) (protocol.JobRecord, error) {
	return a.submit(ctx, 120*time.Second, "pipeline", req)
}

func (a *API) RunCodex(ctx context.Context, req protocol.RemoteCodexRequest) (protocol.JobRecord, error) {
	return a.submit(ctx, 120*time.Second, "codex", req)
}

func (a *API) RunAgent(ctx context.Context, req protocol.RemoteAgentRequest) (protocol.JobRecord, error) {
	return a.submit(ctx, 120*time.Second, "agent", req)
}

func (a *API) submit(ctx context.Context, timeout time.Duration, endpoint string, req any) (protocol.JobRecord, error) {
	var job protocol.JobRecord
	_, err := a.requestWithin(ctx, timeout, http.MethodPost, "api/jobs/"+endpoint, nil, req, &job, false, http.Header{
		"X-Banyan-Origin": {protocol.OriginDesktop},
		"X-Banyan-Client": {"banyan-desktop"},
	})
	if err == nil && !protocol.ValidJobID(job.JobID) {
		err = errors.New("主机未返回有效任务编号")
	}
	return job, err
}

func artifactPath(nodeID, artifactID string) (string, error) {
	if nodeID == "" || nodeID == "." || nodeID == ".." || !logclean.ValidArtifactID(artifactID) {
		return "", errors.New("设备或产物编号无效")
	}
	return "api/artifacts/" + url.PathEscape(nodeID) + "/" + artifactID, nil
}

func (a *API) ReadArtifact(ctx context.Context, nodeID string, req protocol.ReadArtifactRequest) (protocol.ReadArtifactResponse, error) {
	var result protocol.ReadArtifactResponse
	path, err := artifactPath(nodeID, req.ArtifactID)
	if err != nil {
		return result, err
	}
	query := url.Values{}
	if req.OffsetLine != 0 {
		query.Set("offset", strconv.Itoa(req.OffsetLine))
	}
	if req.LimitLines != 0 {
		query.Set("limit", strconv.Itoa(req.LimitLines))
	}
	if req.Grep != "" {
		query.Set("grep", req.Grep)
	}
	_, err = a.requestWithin(ctx, 20*time.Second, http.MethodGet, path, query, nil, &result, false)
	return result, readableArtifactError(err)
}

func (a *API) ReadRawImage(ctx context.Context, nodeID, artifactID string) ([]byte, string, error) {
	path, err := artifactPath(nodeID, artifactID)
	if err != nil {
		return nil, "", err
	}
	var result rawImage
	_, err = a.requestWithin(ctx, 35*time.Second, http.MethodGet, path+"/raw", nil, nil, &result, false)
	return result.data, result.mime, readableArtifactError(err)
}

func readableArtifactError(err error) error {
	var httpErr *HTTPError
	if errors.As(err, &httpErr) && httpErr.Status == http.StatusNotFound {
		return &HTTPError{http.StatusNotFound, "找不到该产物，可能已被清理"}
	}
	return err
}

func (a *API) SetPause(ctx context.Context, nodeID string, paused bool) error {
	request := struct {
		NodeID string `json:"node_id,omitempty"`
		Paused bool   `json:"paused"`
	}{nodeID, paused}
	_, err := a.request(ctx, http.MethodPost, "api/kill-switch", nil, request, nil, false)
	return err
}

func (a *API) RefreshNode(ctx context.Context, nodeID string, deep bool) (protocol.NodeInfo, error) {
	var node protocol.NodeInfo
	path, err := nodeAPIPath(nodeID)
	if err != nil {
		return node, err
	}
	body := struct {
		Deep bool `json:"deep"`
	}{Deep: deep}
	_, err = a.requestWithin(ctx, 30*time.Second, http.MethodPost, path+"/refresh", nil, body, &node, false)
	if err == nil && node.NodeID != nodeID {
		err = errors.New("主机返回的设备编号不匹配")
	}
	return node, err
}

func nodeAPIPath(nodeID string) (string, error) {
	if strings.TrimSpace(nodeID) == "" {
		return "", errors.New("请输入设备编号")
	}
	segment := url.PathEscape(nodeID)
	// JoinPath cleans literal dot segments. Keep them as node IDs.
	if nodeID == "." || nodeID == ".." {
		segment = strings.ReplaceAll(segment, ".", "%2E")
	}
	return "api/nodes/" + segment, nil
}

const nodeConfigTimeout = 35 * time.Second

func (a *API) GetNodeConfig(ctx context.Context, nodeID string, includeTools bool) (protocol.NodeConfigSnapshot, error) {
	var result protocol.NodeConfigSnapshot
	path, err := nodeAPIPath(nodeID)
	if err != nil {
		return result, err
	}
	tools := "0"
	if includeTools {
		tools = "1"
	}
	_, err = a.requestWithin(ctx, nodeConfigTimeout, http.MethodGet, path+"/config", url.Values{"tools": {tools}}, nil, &result, false)
	if err == nil {
		err = a.nodeConfigError(result.Error, result.NodeID, nodeID)
	}
	return result, err
}

func (a *API) UpdateNodeConfig(ctx context.Context, nodeID string, req protocol.UpdateNodeConfigRequest) (protocol.UpdateNodeConfigResponse, error) {
	var result protocol.UpdateNodeConfigResponse
	path, err := nodeAPIPath(nodeID)
	if err != nil {
		return result, err
	}
	_, err = a.requestWithin(ctx, nodeConfigTimeout, http.MethodPut, path+"/config", nil, req, &result, false)
	if err == nil {
		detail := result.Error
		if detail == "" && result.Config != nil {
			detail = result.Config.Error
		}
		err = a.nodeConfigError(detail, result.NodeID, nodeID)
		if err == nil && (result.Config != nil && result.Config.NodeID != nodeID || result.Node != nil && result.Node.NodeID != nodeID) {
			err = errors.New("主机返回的设备编号不匹配")
		}
	}
	return result, err
}

func (a *API) nodeConfigError(detail, actualID, expectedID string) error {
	if detail != "" {
		return errors.New(a.redactError(detail))
	}
	if actualID != expectedID {
		return errors.New("主机返回的设备编号不匹配")
	}
	return nil
}

func (a *API) redactError(detail string) string {
	if a.token != "" {
		return strings.ReplaceAll(detail, a.token, "［凭据已隐藏］")
	}
	return detail
}

func (a *API) CreatePairCode(ctx context.Context) (hub.PairCode, error) {
	return a.CreatePairCodeWithScope(ctx, "")
}

func (a *API) CreatePairCodeWithScope(ctx context.Context, scope string) (hub.PairCode, error) {
	var code hub.PairCode
	var payload any
	if scope != "" {
		payload = map[string]string{"scope": scope}
	}
	_, err := a.request(ctx, http.MethodPost, "api/pair/create", nil, payload, &code, false)
	return code, err
}

func (a *API) ClaimPairCode(ctx context.Context, code string) (hub.ClaimResult, error) {
	return a.ClaimPairCodeWithOptions(ctx, code, "", "")
}

func (a *API) ClaimPairCodeWithOptions(ctx context.Context, code, scope, nodeID string) (hub.ClaimResult, error) {
	var claim hub.ClaimResult
	code = strings.TrimSpace(code)
	if len(code) != 6 || strings.Trim(code, "0123456789") != "" {
		return claim, errors.New("请输入 6 位数字配对码")
	}
	payload := map[string]string{"code": code}
	if scope != "" {
		payload["scope"] = scope
	}
	if nodeID != "" {
		payload["node_id"] = nodeID
	}
	_, err := a.request(ctx, http.MethodPost, "api/pair/claim", nil, payload, &claim, true)
	if err == nil && claim.Token == "" {
		err = errors.New("主机未返回配对凭据，请生成新码")
	}
	return claim, err
}

func (a *API) CancelJob(ctx context.Context, id string) (protocol.JobRecord, error) {
	var job protocol.JobRecord
	if !protocol.ValidJobID(id) {
		return job, errors.New("任务编号无效")
	}
	_, err := a.request(ctx, http.MethodPost, "api/jobs/"+id+"/cancel", nil, nil, &job, false)
	return job, err
}

func DiscoverLAN(ctx context.Context, timeout time.Duration) ([]hub.DiscoveredHub, error) {
	return hub.DiscoverHubs(ctx, timeout, 0)
}
