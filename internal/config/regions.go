package config

import (
	"errors"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type BridgeRegion struct {
	Name     string `json:"name"`
	Addr     string `json:"addr"`
	Priority int    `json:"priority,omitempty"`
}

const MaxRegions = 6

var regionName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,30}$`)

// Regions returns an independent, validated routing plan. An invitation
// includes the first address in bridge_addr for pre-region clients.
func (c Config) Regions() ([]BridgeRegion, error) {
	regions := slices.Clone(c.BridgeRegions)
	if c.BridgeAddr != "" && !slices.ContainsFunc(regions, func(r BridgeRegion) bool { return strings.EqualFold(c.BridgeAddr, r.Addr) }) {
		regions = append(regions, BridgeRegion{Name: "default", Addr: c.BridgeAddr})
	}
	if len(regions) > MaxRegions {
		return nil, errors.New("at most six bridge regions are supported")
	}
	names, addrs := map[string]bool{}, map[string]bool{}
	for _, r := range regions {
		host, port, err := net.SplitHostPort(r.Addr)
		p, e := strconv.Atoi(port)
		if err != nil || e != nil || p < 1 || p > 65535 || strconv.Itoa(p) != port || host == "" || len(host) > 253 || strings.ContainsAny(host, " /?#@\\\r\n\t") || !regionName.MatchString(r.Name) || r.Priority < 0 || r.Priority > 99 {
			return nil, errors.New("expected a region name, priority 0..99 and host:port")
		}
		name, addr := strings.ToLower(r.Name), strings.ToLower(r.Addr)
		if names[name] || addrs[addr] {
			return nil, errors.New("duplicate bridge name or address")
		}
		names[name], addrs[addr] = true, true
	}
	slices.SortStableFunc(regions, func(a, b BridgeRegion) int { return a.Priority - b.Priority })
	return regions, nil
}

func ParseRegions(input string) ([]BridgeRegion, error) {
	if strings.TrimSpace(input) == "" {
		return nil, nil
	}
	var list []BridgeRegion
	for token := range strings.SplitSeq(input, ",") {
		label, addr, ok := strings.Cut(strings.TrimSpace(token), "=")
		if !ok {
			return nil, errors.New("expected name[@priority]=host:port")
		}
		name, p, hasPriority := strings.Cut(label, "@")
		region := BridgeRegion{Name: name, Addr: addr}
		if hasPriority {
			var err error
			region.Priority, err = strconv.Atoi(p)
			if err != nil {
				return nil, errors.New("invalid bridge priority")
			}
		}
		list = append(list, region)
	}
	return (Config{BridgeRegions: list}).Regions()
}
func FormatRegions(regions []BridgeRegion) string {
	var values []string
	for _, entry := range regions {
		label := entry.Name
		if entry.Priority != 0 {
			label += "@" + strconv.Itoa(entry.Priority)
		}
		values = append(values, label+"="+entry.Addr)
	}
	return strings.Join(values, ",")
}
