package client

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"banyan/internal/protocol"
)

type JobStreamFrame struct {
	Type string
	Job  protocol.JobRecord
	Log  protocol.JobLogPayload
}

func (a *API) StreamEvents(ctx context.Context, onEvent func(protocol.ClusterEvent)) error {
	return a.stream(ctx, "api/events", func(kind, data string) (bool, error) {
		var event protocol.ClusterEvent
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			return false, err
		}
		if event.Type == "" {
			event.Type = cmp.Or(kind, "message")
		}
		onEvent(event)
		return false, nil
	})
}

func (a *API) StreamJob(ctx context.Context, jobID string, onFrame func(JobStreamFrame)) error {
	return a.stream(ctx, "api/jobs/"+url.PathEscape(jobID)+"/stream", func(kind, data string) (bool, error) {
		frame := JobStreamFrame{Type: kind}
		var target any
		switch kind {
		case "log":
			target = &frame.Log
		case "status", "done":
			target = &frame.Job
		default:
			return false, nil
		}
		if err := json.Unmarshal([]byte(data), target); err != nil {
			return false, err
		}
		onFrame(frame)
		return kind == "done", nil
	})
}

func (a *API) stream(ctx context.Context, path string, dispatch func(string, string) (bool, error)) error {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The Hub sends keepalives every 15 seconds. Reconnect if traffic stops.
	const idle = 45 * time.Second
	timer := time.AfterFunc(idle, cancel)
	defer timer.Stop()
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, a.base.JoinPath(path).String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := a.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("无法连接实时流")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &HTTPError{resp.StatusCode, fmt.Sprintf("实时流返回 HTTP %d", resp.StatusCode)}
	}
	contentType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if contentType != "text/event-stream" {
		return fmt.Errorf("主机未返回实时流")
	}
	const maxFrameBytes = 8 << 20
	scanner := bufio.NewScanner(resp.Body)
	scanner.Split(sseLines())
	scanner.Buffer(make([]byte, 4096), maxFrameBytes)
	var kind string
	var data strings.Builder
	first := true
	for scanner.Scan() {
		timer.Reset(idle)
		line := scanner.Text()
		if first {
			line = strings.TrimPrefix(line, "\uFEFF")
			first = false
		}
		if line == "" {
			if data.Len() > 0 {
				done, err := dispatch(kind, strings.TrimSuffix(data.String(), "\n"))
				if err != nil {
					return fmt.Errorf("无法读取实时事件：%w", err)
				}
				if done {
					return nil
				}
			}
			kind = ""
			data.Reset()
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			kind = value
		case "data":
			if data.Len()+len(value)+1 > maxFrameBytes {
				return fmt.Errorf("实时事件内容过长")
			}
			data.WriteString(value)
			data.WriteByte('\n')
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if streamCtx.Err() != nil {
		return fmt.Errorf("实时流长时间未响应")
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return io.EOF
}

func sseLines() bufio.SplitFunc {
	var afterCR bool
	return func(data []byte, eof bool) (int, []byte, error) {
		start := 0
		if afterCR && len(data) > 0 && data[0] == '\n' {
			start = 1
		}
		if i := bytes.IndexAny(data[start:], "\r\n"); i >= 0 {
			end := start + i
			afterCR = data[end] == '\r'
			return end + 1, data[start:end], nil
		}
		if eof && len(data) > start {
			afterCR = false
			return len(data), data[start:], nil
		}
		return 0, nil, nil
	}
}
