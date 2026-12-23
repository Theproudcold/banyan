package bridge

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"banyan/internal/config"
)

const PairIdentityPath = "/.well-known/banyan-pair"

type WorkerPairRequest struct {
	Code       string `json:"code"`
	Scope      string `json:"scope"`
	PreviousID string `json:"previous_id,omitempty"`
	Proof      string `json:"proof,omitempty"`
}

// MigrationProof binds a legacy credential to this exchange without sending
// the old bearer token to a newly discovered endpoint.
func MigrationProof(digest [sha256.Size]byte, hubPin, devicePin, code, id string) string {
	mac := hmac.New(sha256.New, digest[:])
	fmt.Fprintf(mac, "banyan/worker-migration/v1\x00%s\x00%s\x00%s\x00%s", hubPin, devicePin, code, id)
	return hex.EncodeToString(mac.Sum(nil))
}

// PairWorker uses the direct device TLS tunnel. Only an old Hub (404 on
// discovery) can use the legacy exchange, never a failed TLS handshake.
func PairWorker(ctx context.Context, cfg *config.Config, code, previousID, previousToken string) (string, error) {
	if len(code) != 6 || strings.Trim(code, "0123456789") != "" {
		return "", errors.New("请输入 6 位数字配对码")
	}
	u, err := url.Parse(cfg.HubURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", errors.New("invalid Hub URL")
	}
	candidate := *cfg
	candidate.BridgeAddr, candidate.BridgeRegions = "", nil
	if candidate.HubPin == "" {
		public, err := HTTPClient(candidate, 5*time.Second, true)
		if err != nil {
			return "", err
		}
		defer public.CloseIdleConnections()
		req, err := http.NewRequestWithContext(ctx, "GET", u.JoinPath(PairIdentityPath).String(), nil)
		if err != nil {
			return "", err
		}
		res, err := public.Do(req)
		if err != nil {
			return "", err
		}
		defer res.Body.Close()
		switch res.StatusCode {
		case http.StatusOK:
			var reply struct {
				Pin string `json:"hub_pin"`
			}
			if json.NewDecoder(io.LimitReader(res.Body, 1024)).Decode(&reply) != nil || !ValidPin(reply.Pin) {
				return "", errors.New("invalid Hub fingerprint")
			}
			candidate.HubPin = reply.Pin
		case http.StatusNotFound:
			// Older Hubs assign a random ID when node_id is omitted.
		default:
			return "", fmt.Errorf("Hub identity discovery: %s", res.Status)
		}
	}
	body := WorkerPairRequest{Code: code, Scope: "worker"}
	if candidate.HubPin != "" && previousID != "" && previousToken != "" {
		id, err := LoadIdentity(candidate.DataDir)
		if err != nil {
			return "", err
		}
		body.PreviousID = previousID
		body.Proof = MigrationProof(sha256.Sum256([]byte(previousToken)), candidate.HubPin, id.Pin, code, previousID)
	}
	client, err := HTTPClient(candidate, 15*time.Second, true)
	if err != nil {
		return "", err
	}
	defer client.CloseIdleConnections()
	data, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, "POST", u.JoinPath("api/pair/claim").String(), bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var reply struct {
		Token   string `json:"token"`
		NodeID  string `json:"node_id"`
		Scope   string `json:"scope"`
		HubName string `json:"hub_name"`
	}
	switch res.StatusCode {
	case http.StatusUnauthorized:
		return "", errors.New("配对码错误、已过期或已使用，请在主机上生成新码")
	case http.StatusConflict:
		return "", errors.New("设备身份冲突，请在主机核对原设备并确认是否吊销旧凭据")
	case http.StatusOK:
	default:
		return "", fmt.Errorf("worker pairing: %s", res.Status)
	}
	if json.NewDecoder(io.LimitReader(res.Body, 8192)).Decode(&reply) != nil || reply.Scope != "worker" || reply.NodeID == "" || reply.Token == "" {
		return "", errors.New("主机未签发副机凭据，请升级主机并重新生成配对码")
	}
	candidate.NodeID, candidate.Token = reply.NodeID, reply.Token
	*cfg = candidate
	return reply.HubName, nil
}
