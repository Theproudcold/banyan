package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"banyan/internal/version"
)

const (
	DiscoverPort  = 7789
	DiscoverMagic = "banyan-discover-v1"
)

type DiscoverRequest struct {
	Magic string `json:"magic"`
}

type DiscoverResponse struct {
	Magic       string `json:"magic"`
	HubName     string `json:"hub_name"`
	HTTPPort    int    `json:"http_port"`
	OnlineNodes int    `json:"online_nodes"`
	Version     string `json:"version"`
	TLS         bool   `json:"tls,omitempty"`
}

func (response DiscoverResponse) address(host string) string {
	scheme := "http"
	if response.TLS {
		scheme = "https"
	}
	return scheme + "://" + net.JoinHostPort(host, strconv.Itoa(response.HTTPPort))
}

type DiscoveredHub struct {
	HubName     string
	Address     string // Base URL built from the response's source IP and advertised port.
	Host        string
	HTTPPort    int
	OnlineNodes int
	Version     string
}

type DiscoveryResponder struct {
	conn   *net.UDPConn
	done   chan struct{}
	closed atomic.Bool
	name   atomic.Pointer[string]
}

// StartDiscoveryResponder listens for IPv4 probes and replies to each sender.
func StartDiscoveryResponder(listenAddr, hubName string, httpPort int, onlineCount func() int, logger *log.Logger) (*DiscoveryResponder, error) {
	return StartDiscoveryResponderWithTLS(listenAddr, hubName, httpPort, false, onlineCount, logger)
}

// StartDiscoveryResponderWithTLS also advertises whether the Hub uses HTTPS.
func StartDiscoveryResponderWithTLS(listenAddr, hubName string, httpPort int, useTLS bool, onlineCount func() int, logger *log.Logger) (*DiscoveryResponder, error) {
	if httpPort < 1 || httpPort > 65535 {
		return nil, errors.New("discovery requires a valid HTTP port")
	}
	addr, err := net.ResolveUDPAddr("udp4", listenAddr)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp4", addr)
	if err != nil {
		return nil, err
	}
	disableUDPConnReset(conn)
	responder := &DiscoveryResponder{conn: conn, done: make(chan struct{})}
	responder.SetHubName(hubName)
	go responder.serve(httpPort, useTLS, onlineCount, logger)
	return responder, nil
}

// Addr returns the bound UDP address, including the assigned port.
func (responder *DiscoveryResponder) Addr() net.Addr { return responder.conn.LocalAddr() }

// Close stops the responder and waits for its receive loop to exit.
func (responder *DiscoveryResponder) Close() error {
	responder.closed.Store(true)
	err := responder.conn.Close()
	<-responder.done
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func (responder *DiscoveryResponder) SetHubName(name string) { responder.name.Store(&name) }

func (responder *DiscoveryResponder) serve(httpPort int, useTLS bool, onlineCount func() int, logger *log.Logger) {
	defer close(responder.done)
	// A full-size receive buffer lets us ignore oversized datagrams on Windows too.
	var buffer [1 << 16]byte
	response := DiscoverResponse{Magic: DiscoverMagic, HTTPPort: httpPort, Version: version.Version, TLS: useTLS}
	var lastWarn time.Time
	for {
		n, sender, err := responder.conn.ReadFromUDPAddrPort(buffer[:])
		if err != nil {
			if responder.closed.Load() || errors.Is(err, net.ErrClosed) {
				return
			}
			if logger != nil && time.Since(lastWarn) >= 10*time.Second {
				lastWarn = time.Now()
				logger.Printf("warning: discovery receive failed: %v", err)
			}
			time.Sleep(50 * time.Millisecond)
			continue
		}
		var request DiscoverRequest
		if n > 1024 || json.Unmarshal(buffer[:n], &request) != nil || request.Magic != DiscoverMagic {
			continue
		}
		if onlineCount != nil {
			response.OnlineNodes = onlineCount()
		}
		response.HubName = *responder.name.Load()
		data, err := json.Marshal(response)
		if err == nil {
			_, _ = responder.conn.WriteToUDPAddrPort(data, sender)
		}
	}
}

// DiscoverHubs broadcasts an IPv4 probe and returns unique Hub endpoints.
// A zero port uses DiscoverPort and a nonpositive timeout uses two seconds.
func DiscoverHubs(ctx context.Context, timeout time.Duration, port int) ([]DiscoveredHub, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if port == 0 {
		port = DiscoverPort
	}
	if port < 1 || port > 65535 {
		return nil, errors.New("invalid discovery port")
	}
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()

	probe, err := json.Marshal(DiscoverRequest{Magic: DiscoverMagic})
	if err != nil {
		return nil, err
	}
	var sendErr error
	sent := false
	for _, target := range discoveryTargets() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, err := conn.WriteToUDPAddrPort(probe, netip.AddrPortFrom(target, uint16(port))); err != nil {
			sendErr = errors.Join(sendErr, err)
		} else {
			sent = true
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !sent {
		return nil, fmt.Errorf("send discovery probe: %w", sendErr)
	}

	seen := make(map[string]bool)
	found := make([]DiscoveredHub, 0)
	var buffer [1 << 16]byte
	var receiveErr error
	for {
		n, sender, err := conn.ReadFromUDPAddrPort(buffer[:])
		if err != nil {
			if netErr, ok := errors.AsType[net.Error](err); !ok || !netErr.Timeout() {
				receiveErr = err
			}
			break
		}
		var response DiscoverResponse
		if json.Unmarshal(buffer[:n], &response) != nil || response.Magic != DiscoverMagic ||
			response.HTTPPort < 1 || response.HTTPPort > 65535 || response.OnlineNodes < 0 {
			continue
		}
		host := sender.Addr().Unmap().String()
		address := response.address(host)
		if !seen[address] {
			seen[address] = true
			found = append(found, DiscoveredHub{
				HubName: response.HubName, Address: address, Host: host, HTTPPort: response.HTTPPort,
				OnlineNodes: response.OnlineNodes, Version: response.Version,
			})
		}
	}
	slices.SortFunc(found, func(a, b DiscoveredHub) int { return strings.Compare(a.Address, b.Address) })
	if err := ctx.Err(); err != nil {
		return found, err
	}
	return found, receiveErr
}

func discoveryTargets() []netip.Addr {
	limited := netip.AddrFrom4([4]byte{255, 255, 255, 255})
	targets := []netip.Addr{limited}
	seen := map[netip.Addr]bool{limited: true}
	interfaces, _ := net.Interfaces()
	for _, iface := range interfaces {
		if iface.Flags&(net.FlagUp|net.FlagBroadcast|net.FlagLoopback) != net.FlagUp|net.FlagBroadcast {
			continue
		}
		addresses, _ := iface.Addrs()
		for _, addr := range addresses {
			subnet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			ip := subnet.IP.To4()
			ones, bits := subnet.Mask.Size()
			if ip == nil || bits != 32 || ones >= 31 {
				continue
			}
			var broadcast [4]byte
			for i := range broadcast {
				broadcast[i] = ip[i] | ^subnet.Mask[i]
			}
			target := netip.AddrFrom4(broadcast)
			if !seen[target] {
				seen[target] = true
				targets = append(targets, target)
			}
		}
	}
	return targets
}
