package hub

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDiscoveryResponder(t *testing.T) {
	var online atomic.Int32
	online.Store(3)
	client := newDiscoveryTestClient(t, func() int { return int(online.Load()) })
	for _, count := range []int{3, 7} {
		online.Store(int32(count))
		payload := probeDiscoveryResponder(t, client)
		var response DiscoverResponse
		want := DiscoverResponse{Magic: DiscoverMagic, HubName: "工作室", HTTPPort: 17788, OnlineNodes: count, Version: "1.0.0"}
		if err := json.Unmarshal(payload, &response); err != nil || response != want {
			t.Fatalf("discovery response %s, want %+v, error %v", payload, want, err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(payload, &fields); err != nil || len(fields) != 5 || strings.Contains(strings.ToLower(string(payload)), "token") {
			t.Fatalf("unexpected fields in discovery response: %s", payload)
		}
	}
}

func TestDiscoveryResponderIgnoresInvalidPackets(t *testing.T) {
	client := newDiscoveryTestClient(t, nil)
	for _, invalid := range []string{
		"invalid JSON", `{}`, `{"magic":"another-service"}`, `{"magic":"banyan-discover-v1"}{}`,
		strings.Repeat(" ", 2048) + `{"magic":"banyan-discover-v1"}`,
	} {
		if _, err := client.Write([]byte(invalid)); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.SetReadDeadline(time.Now().Add(150 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var buffer [1024]byte
	if n, err := client.Read(buffer[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expected no reply to malformed probes: %q (%v)", buffer[:n], err)
	}
	probeDiscoveryResponder(t, client)
}

func TestDiscoveryResponderAdvertisesHTTPS(t *testing.T) {
	responder, err := StartDiscoveryResponderWithTLS("127.0.0.1:0", "TLS Hub", 17788, true, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer responder.Close()
	conn, err := net.DialUDP("udp4", nil, responder.Addr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var response DiscoverResponse
	if err := json.Unmarshal(probeDiscoveryResponder(t, conn), &response); err != nil {
		t.Fatal(err)
	}
	if !response.TLS || response.address("127.0.0.1") != "https://127.0.0.1:17788" {
		t.Fatalf("unexpected TLS discovery response: %+v", response)
	}
}

func newDiscoveryTestClient(t *testing.T, onlineCount func() int) *net.UDPConn {
	t.Helper()
	responder, err := StartDiscoveryResponder("127.0.0.1:0", "工作室", 17788, onlineCount, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := responder.Close(); err != nil {
			t.Error(err)
		}
	})
	client, err := net.DialUDP("udp4", nil, responder.Addr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func probeDiscoveryResponder(t *testing.T, client *net.UDPConn) []byte {
	t.Helper()
	if err := client.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	request, err := json.Marshal(DiscoverRequest{Magic: DiscoverMagic})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write(request); err != nil {
		t.Fatal(err)
	}
	var buffer [1024]byte
	n, err := client.Read(buffer[:])
	if err != nil {
		t.Fatal(err)
	}
	return buffer[:n]
}
