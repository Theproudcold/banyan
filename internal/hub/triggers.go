package hub

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"banyan/internal/protocol"
)

const maxTriggerBodyBytes = 1 << 20

func readTriggerBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxTriggerBodyBytes))
	if err == nil {
		return body, true
	}
	if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
		writeError(w, http.StatusRequestEntityTooLarge, "trigger body exceeds 1 MiB")
	} else {
		writeError(w, http.StatusBadRequest, "could not read trigger body")
	}
	return nil, false
}

func decodeTriggerObject[T any](w http.ResponseWriter, body []byte) (*T, bool) {
	var value *T
	if err := json.Unmarshal(body, &value); err != nil || value == nil {
		writeError(w, http.StatusBadRequest, "trigger body must be one valid JSON object")
		return nil, false
	}
	return value, true
}

func (hub *Hub) serveTrigger(w http.ResponseWriter, r *http.Request) {
	body, ok := readTriggerBody(w, r)
	if !ok {
		return
	}
	if event, ok := decodeTriggerObject[protocol.TriggerEvent](w, body); ok {
		hub.respondToTrigger(w, r, *event)
	}
}

func (hub *Hub) authenticateWebhook(secret, signatureHeader string, handle func(http.ResponseWriter, *http.Request, []byte)) http.HandlerFunc {
	withBearer := hub.authAdmin(func(w http.ResponseWriter, r *http.Request) {
		if body, ok := readTriggerBody(w, r); ok {
			handle(w, r, body)
		}
	})
	return func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Values("Authorization")) > 0 {
			withBearer(w, r)
			return
		}
		values := r.Header.Values(signatureHeader)
		if secret == "" || len(values) != 1 {
			writeError(w, http.StatusUnauthorized, "valid webhook signature or admin bearer token required")
			return
		}
		digest, ok := strings.CutPrefix(values[0], "sha256=")
		if !ok || len(digest) != sha256.Size*2 {
			writeError(w, http.StatusUnauthorized, "invalid webhook signature")
			return
		}
		signature, err := hex.DecodeString(digest)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "invalid webhook signature")
			return
		}
		body, ok := readTriggerBody(w, r)
		if !ok {
			return
		}
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		if !hmac.Equal(signature, mac.Sum(nil)) {
			writeError(w, http.StatusUnauthorized, "invalid webhook signature")
			return
		}
		handle(w, r, body)
	}
}

func (hub *Hub) respondToTrigger(w http.ResponseWriter, r *http.Request, event protocol.TriggerEvent) {
	record, err := hub.IngestTrigger(r.Context(), event)
	if err == nil {
		status := http.StatusOK
		switch record.Decision {
		case protocol.DecisionDispatched, protocol.DecisionDirectRouted, protocol.DecisionWorkflowStarted:
			status = http.StatusAccepted
		}
		writeJSON(w, status, record)
		return
	}
	status, message := http.StatusInternalServerError, "trigger routing failed"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		status, message = http.StatusGatewayTimeout, "trigger routing timed out"
	case errors.Is(err, context.Canceled), errors.Is(err, errWorkerUnavailable):
		status, message = http.StatusServiceUnavailable, "trigger routing is unavailable"
	case errors.Is(err, errPaused):
		status, message = http.StatusConflict, "hub is paused"
	case record.TriggerID != "" && (record.Event.Source == "" || record.Event.EventType == ""):
		status, message = http.StatusBadRequest, "trigger source and event_type are required"
	}
	if status >= 500 {
		hub.logger.Printf("trigger %q: %v", record.TriggerID, err)
		record.Reason = message
	}
	if record.TriggerID == "" {
		writeError(w, status, message)
		return
	}
	writeJSON(w, status, struct {
		Error string `json:"error"`
		protocol.TriggerRecord
	}{message, record})
}

type githubUser struct {
	Login string `json:"login"`
	Type  string `json:"type"`
}

type githubIssue struct {
	Number  int    `json:"number"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	HTMLURL string `json:"html_url"`
	Labels  []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

type githubComment struct {
	Body    string     `json:"body"`
	HTMLURL string     `json:"html_url"`
	User    githubUser `json:"user"`
	Path    string     `json:"path"`
	State   string     `json:"state"`
}

type githubBranch struct {
	Ref string `json:"ref"`
}

type githubRunTarget struct {
	HeadBranch   string `json:"head_branch"`
	PullRequests []struct {
		Number int `json:"number"`
	} `json:"pull_requests"`
}

type githubRun struct {
	githubRunTarget
	Conclusion string          `json:"conclusion"`
	Name       string          `json:"name"`
	HTMLURL    string          `json:"html_url"`
	CheckSuite githubRunTarget `json:"check_suite"`
}

type githubCommit struct {
	Message string `json:"message"`
	URL     string `json:"url"`
}

type githubDelivery struct {
	Action     string `json:"action"`
	Number     int    `json:"number"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	Sender      githubUser  `json:"sender"`
	Issue       githubIssue `json:"issue"`
	PullRequest struct {
		githubIssue
		Head githubBranch `json:"head"`
		Base githubBranch `json:"base"`
	} `json:"pull_request"`
	Comment     githubComment  `json:"comment"`
	Review      githubComment  `json:"review"`
	CheckRun    githubRun      `json:"check_run"`
	WorkflowRun githubRun      `json:"workflow_run"`
	Ref         string         `json:"ref"`
	Compare     string         `json:"compare"`
	HeadCommit  githubCommit   `json:"head_commit"`
	Commits     []githubCommit `json:"commits"`
}

func (hub *Hub) serveGitHubTrigger(w http.ResponseWriter, r *http.Request, body []byte) {
	payload, ok := decodeTriggerObject[githubDelivery](w, body)
	if !ok {
		return
	}
	kind := strings.ToLower(strings.TrimSpace(r.Header.Get("X-GitHub-Event")))
	if kind == "ping" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "event": "ping"})
		return
	}
	event, err := payload.trigger(kind, strings.TrimSpace(r.Header.Get("X-GitHub-Delivery")))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	hub.respondToTrigger(w, r, event)
}

func (p githubDelivery) trigger(kind, delivery string) (protocol.TriggerEvent, error) {
	event := protocol.TriggerEvent{
		Source: protocol.TriggerGitHub, EventType: kind,
		Repo: strings.TrimSpace(p.Repository.FullName), Sender: p.Sender.Login,
		Metadata: make(map[string]string),
	}
	if event.Repo == "" {
		return event, errors.New("GitHub repository.full_name is required")
	}
	if delivery != "" {
		event.DedupeKey = "github:" + delivery
	}
	if p.Sender.Type != "" {
		event.Metadata["sender_type"] = p.Sender.Type
	}
	var number int
	var branch string
	switch kind {
	case "issues", "issue_comment":
		number = cmp.Or(p.Issue.Number, p.Number)
		applyGitHubIssue(&event, p.Issue)
		if kind == "issue_comment" {
			event.Body, event.URL = p.Comment.Body, p.Comment.HTMLURL
			event.Sender = cmp.Or(p.Comment.User.Login, event.Sender)
		}
	case "pull_request", "pull_request_review", "pull_request_review_comment":
		number = cmp.Or(p.PullRequest.Number, p.Number)
		applyGitHubIssue(&event, p.PullRequest.githubIssue)
		switch kind {
		case "pull_request":
			event.Metadata["head_ref"], event.Metadata["base_ref"] = p.PullRequest.Head.Ref, p.PullRequest.Base.Ref
		default:
			comment := p.Review
			if kind == "pull_request_review_comment" {
				comment = p.Comment
			}
			event.Body, event.URL = comment.Body, cmp.Or(comment.HTMLURL, event.URL)
			event.Sender = cmp.Or(comment.User.Login, event.Sender)
			if path := cmp.Or(comment.Path, p.Comment.Path); path != "" {
				event.Metadata["path"] = path
			}
			if state := cmp.Or(comment.State, p.Review.State); state != "" {
				event.Metadata["state"] = state
			}
		}
	case "check_run", "workflow_run":
		run := p.CheckRun
		if kind == "workflow_run" {
			run = p.WorkflowRun
		}
		if len(run.PullRequests) > 0 {
			number = run.PullRequests[0].Number
		} else if len(run.CheckSuite.PullRequests) > 0 {
			number = run.CheckSuite.PullRequests[0].Number
		}
		branch = cmp.Or(run.HeadBranch, run.CheckSuite.HeadBranch)
		event.Subject, event.URL = run.Name, run.HTMLURL
		event.Metadata["conclusion"] = run.Conclusion
	case "push":
		branch = strings.TrimPrefix(strings.TrimSpace(p.Ref), "refs/heads/")
		event.Subject, event.URL = p.HeadCommit.Message, cmp.Or(p.Compare, p.HeadCommit.URL)
		event.Body = fmt.Sprintf("%d commit(s) pushed to %s", len(p.Commits), branch)
		for _, commit := range p.Commits[:min(len(p.Commits), 5)] {
			title, _, _ := strings.Cut(commit.Message, "\n")
			if title != "" {
				event.Body += "\n- " + protocol.CleanSessionText(title, 512)
			}
		}
	default:
		return event, errors.New("unsupported X-GitHub-Event")
	}
	if kind != "push" {
		action := strings.ToLower(strings.TrimSpace(p.Action))
		if action == "" {
			return event, errors.New("GitHub action is required")
		}
		event.EventType += "." + action
	}
	switch {
	case number > 0:
		event.ThreadRef = fmt.Sprintf("github:%s#%d", event.Repo, number)
	case strings.TrimSpace(branch) != "":
		event.ThreadRef = "github:" + event.Repo + "@" + strings.TrimSpace(branch)
	default:
		return event, errors.New("GitHub issue or pull request number or branch is required")
	}
	event.ThreadRef = boundedWebhookThread(event.ThreadRef)
	return event, nil
}

func applyGitHubIssue(event *protocol.TriggerEvent, issue githubIssue) {
	event.Subject, event.Body, event.URL = issue.Title, issue.Body, issue.HTMLURL
	for _, label := range issue.Labels {
		event.Labels = append(event.Labels, label.Name)
	}
}

type imDelivery struct {
	Platform  string          `json:"platform"`
	Channel   string          `json:"channel"`
	ThreadID  string          `json:"thread_id"`
	ThreadRef string          `json:"thread_ref"`
	MessageID string          `json:"message_id"`
	Sender    string          `json:"sender"`
	Subject   string          `json:"subject"`
	Text      json.RawMessage `json:"text"`
	Repo      string          `json:"repo"`
	RepoPath  string          `json:"repo_path"`
	URL       string          `json:"url"`
	EventType string          `json:"event_type"`

	Type      string `json:"type"`
	Challenge string `json:"challenge"`
	EventID   string `json:"event_id"`
	Header    *struct {
		EventID   string `json:"event_id"`
		EventType string `json:"event_type"`
	} `json:"header"`
	Event struct {
		Type      string `json:"type"`
		Channel   string `json:"channel"`
		ThreadTS  string `json:"thread_ts"`
		TS        string `json:"ts"`
		User      string `json:"user"`
		BotID     string `json:"bot_id"`
		Text      string `json:"text"`
		ClientMsg string `json:"client_msg_id"`
		Sender    struct {
			SenderID struct {
				OpenID string `json:"open_id"`
			} `json:"sender_id"`
		} `json:"sender"`
		Message struct {
			ChatID    string `json:"chat_id"`
			RootID    string `json:"root_id"`
			MessageID string `json:"message_id"`
			Content   string `json:"content"`
		} `json:"message"`
	} `json:"event"`

	DingMessageID string `json:"msgId"`
	Conversation  string `json:"conversationId"`
	SenderNick    string `json:"senderNick"`
}

func (hub *Hub) serveIMTrigger(w http.ResponseWriter, r *http.Request, body []byte) {
	payload, ok := decodeTriggerObject[imDelivery](w, body)
	if !ok {
		return
	}
	if payload.Type == "url_verification" {
		if strings.TrimSpace(payload.Challenge) == "" {
			writeError(w, http.StatusBadRequest, "Slack challenge is required")
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"challenge": payload.Challenge})
		return
	}
	event, err := payload.trigger()
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	hub.respondToTrigger(w, r, event)
}

func (p imDelivery) trigger() (protocol.TriggerEvent, error) {
	event := protocol.TriggerEvent{Source: protocol.TriggerIM, ThreadRef: p.ThreadRef}
	var platform, channel, thread, messageID string
	switch {
	case p.Type == "event_callback":
		if p.Event.Type != "app_mention" && p.Event.Type != "message" {
			return event, errors.New("unsupported Slack event type")
		}
		platform, channel, thread = "slack", p.Event.Channel, cmp.Or(p.Event.ThreadTS, p.Event.TS)
		messageID = cmp.Or(p.EventID, p.Event.ClientMsg, p.Event.TS)
		event.EventType, event.Body, event.Sender = p.Event.Type, p.Event.Text, cmp.Or(p.Event.User, p.Event.BotID)
	case p.Header != nil:
		message := p.Event.Message
		platform, channel, thread = "feishu", message.ChatID, cmp.Or(message.RootID, message.MessageID)
		messageID = cmp.Or(p.Header.EventID, message.MessageID)
		event.EventType, event.Sender = p.Header.EventType, p.Event.Sender.SenderID.OpenID
		var content struct {
			Text string `json:"text"`
		}
		if message.Content != "" && json.Unmarshal([]byte(message.Content), &content) != nil {
			return event, errors.New("invalid Feishu message content")
		}
		event.Body = content.Text
	case p.DingMessageID != "" || p.Conversation != "":
		platform, channel, thread, messageID = "dingtalk", p.Conversation, p.DingMessageID, p.DingMessageID
		event.EventType, event.Sender = "message", p.SenderNick
		var text struct {
			Content string `json:"content"`
		}
		if len(p.Text) > 0 && json.Unmarshal(p.Text, &text) != nil {
			return event, errors.New("invalid DingTalk text content")
		}
		event.Body = text.Content
	default:
		platform, channel, thread, messageID = p.Platform, p.Channel, p.ThreadID, p.MessageID
		event.Sender, event.Subject = p.Sender, p.Subject
		event.Repo, event.RepoPath, event.URL = p.Repo, p.RepoPath, p.URL
		event.EventType = cmp.Or(strings.TrimSpace(p.EventType), "message")
		if len(p.Text) > 0 && json.Unmarshal(p.Text, &event.Body) != nil {
			return event, errors.New("invalid IM text")
		}
	}
	platform = cmp.Or(strings.ToLower(strings.TrimSpace(platform)), "banyan")
	channel, messageID = strings.TrimSpace(channel), strings.TrimSpace(messageID)
	if strings.TrimSpace(event.ThreadRef) == "" {
		thread = cmp.Or(strings.TrimSpace(thread), messageID)
		if channel == "" || thread == "" {
			return event, errors.New("IM requires thread_ref or a channel and thread or message ID")
		}
		event.ThreadRef = boundedWebhookThread("im:" + platform + ":" + channel + ":" + thread)
	}
	if messageID != "" {
		event.DedupeKey = "im:" + messageID
	}
	event.Metadata = map[string]string{"platform": platform, "channel": channel}
	return event, nil
}

// Generated references must stay distinct under the router's 128-rune limit.
func boundedWebhookThread(ref string) string {
	ref = protocol.CleanSessionText(ref, len(ref))
	if utf8.RuneCountInString(ref) <= 128 {
		return ref
	}
	sum := sha256.Sum256([]byte(ref))
	return protocol.CleanSessionText(ref, 95) + ":" + hex.EncodeToString(sum[:16])
}
