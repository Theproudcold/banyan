package bridge

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	_ "image/jpeg"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"banyan/internal/config"
	"github.com/makiuchi-d/gozxing"
	"github.com/makiuchi-d/gozxing/qrcode"
)

const Prefix = "banyan://join#"

type Invite struct {
	Regions []config.BridgeRegion `json:"regions,omitempty"`
	Hub     string                `json:"hub"`
	Pin     string                `json:"pin"`
	Bridge  string                `json:"bridge,omitempty"`
	Scope   string                `json:"scope"`
	Target  string                `json:"target,omitempty"`
	Expires time.Time             `json:"expires_at"`
	Secret  string                `json:"invite"`
}

func (i Invite) Link() string {
	raw, _ := json.Marshal(i)
	return Prefix + base64.RawURLEncoding.EncodeToString(raw)
}

func ParseInvite(link string) (Invite, error) {
	var i Invite
	bad := errors.New("invalid Banyan invitation")
	s, ok := strings.CutPrefix(strings.TrimSpace(link), Prefix)
	if !ok || len(s) > 4096 {
		return i, bad
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || json.Unmarshal(raw, &i) != nil || !ValidPin(i.Pin) || len(i.Secret) < 20 {
		return Invite{}, bad
	}
	u, err := url.Parse(i.Hub)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || (u.Path != "" && u.Path != "/") || (u.Scheme != "http" && u.Scheme != "https") {
		return Invite{}, bad
	}
	if i.Bridge != "" {
		if _, _, err := net.SplitHostPort(i.Bridge); err != nil {
			return Invite{}, bad
		}
	}
	if _, err := (config.Config{BridgeAddr: i.Bridge, BridgeRegions: i.Regions}).Regions(); err != nil {
		return Invite{}, bad
	}
	if time.Now().After(i.Expires) {
		return Invite{}, errors.New("invitation expired")
	}
	return i, nil
}

func Redeem(ctx context.Context, cfg *config.Config, link string) (string, error) {
	i, err := ParseInvite(link)
	if err != nil {
		return "", err
	}
	candidate := *cfg
	candidate.BridgeRegions = i.Regions
	candidate.HubURL, candidate.HubPin, candidate.BridgeAddr = i.Hub, i.Pin, i.Bridge
	client, err := HTTPClient(candidate, 15*time.Second, true)
	if err != nil {
		return "", err
	}
	defer client.CloseIdleConnections()
	data, _ := json.Marshal(i)
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimSuffix(i.Hub, "/")+"/api/invites/claim", bytes.NewReader(data))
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
		Token  string
		NodeID string `json:"node_id"`
		Scope  string
	}
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 8192)).Decode(&reply) != nil || reply.Token == "" || reply.Scope != i.Scope {
		return "", errors.New("invitation rejected, expired or already used")
	}
	candidate.Token = reply.Token
	if reply.Scope == "worker" {
		candidate.NodeID = reply.NodeID
	}
	*cfg = candidate
	return reply.Scope, nil
}

func QR(link string) (image.Image, error) {
	return qrcode.NewQRCodeWriter().Encode(link, gozxing.BarcodeFormat_QR_CODE, 512, 512, nil)
}
func QRPNG(link string) ([]byte, error) {
	code, err := QR(link)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	err = png.Encode(&buf, code)
	return buf.Bytes(), err
}
func Scan(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	meta, _, err := image.DecodeConfig(io.LimitReader(file, 8<<20))
	if err != nil || meta.Width > 4096 || meta.Height > 4096 {
		return "", errors.New("invalid invitation image")
	}
	if _, err = file.Seek(0, 0); err != nil {
		return "", err
	}
	img, _, err := image.Decode(io.LimitReader(file, 8<<20))
	if err != nil {
		return "", err
	}
	bmp, err := gozxing.NewBinaryBitmapFromImage(img)
	if err != nil {
		return "", err
	}
	reader := qrcode.NewQRCodeReader()
	// Exported images have a clean quiet zone. Decode the module grid
	// directly first, then use the perspective detector for photographs.
	result, err := reader.Decode(bmp, map[gozxing.DecodeHintType]interface{}{gozxing.DecodeHintType_PURE_BARCODE: true})
	if err != nil {
		result, err = reader.Decode(bmp, map[gozxing.DecodeHintType]interface{}{gozxing.DecodeHintType_TRY_HARDER: true})
	}
	if err != nil {
		return "", errors.New("no readable QR code")
	}
	return result.GetText(), nil
}
