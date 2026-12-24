package state

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"banyan/desktop/internal/host"
	"banyan/internal/bridge"
	"banyan/internal/config"
	"banyan/internal/tlsutil"
)

type NetworkSettings struct {
	Regions      []config.BridgeRegion
	CA           string
	DisablePunch bool
}

type NetworkProbe struct {
	CA      string
	Results []RegionProbe
}

type RegionProbe struct {
	Address string
	Millis  int64
	Punch   bool
	Error   string
}

// Always test the active profile. A draft address must never silently
// become the recipient of a device identity or a registration request.
func (s *AppStore) DiagnoseNetwork(publicSTUN bool) {
	s.run(func() error {
		snap := s.Snapshot()
		if reason := snap.NetworkReadOnlyReason(); reason != "" {
			return errors.New(reason)
		}
		report := bridge.DiagnoseNetwork(s.ctx, s.core, publicSTUN)
		s.mu.Lock()
		s.snap.Diagnostic = report
		s.snap.DiagnosedAt = time.Now()
		s.mu.Unlock()
		return nil
	})
}

func networkSettings(core config.Config) NetworkSettings {
	regions, _ := core.Regions()
	return NetworkSettings{Regions: regions, CA: core.BridgeCA, DisablePunch: core.DisablePunch}
}

func (snap AppSnapshot) NetworkReadOnlyReason() string {
	if snap.Prefs.Mode == host.Host {
		if snap.Runtime.ExternalHub {
			return "主机由外部进程运行，请在该主机的配置中修改跨网设置。"
		}
		return ""
	}
	if !snap.PinnedHub {
		return "当前连接未绑定主机指纹。请通过主机的「安全邀请」重新加入，再启用跨网连接。"
	}
	return ""
}

func (n NetworkSettings) Validate() error {
	if len(n.Regions) > config.MaxRegions {
		return fmt.Errorf("最多可配置 %d 个中继区域", config.MaxRegions)
	}
	for i, r := range n.Regions {
		if _, err := (config.Config{BridgeRegions: []config.BridgeRegion{r}}).Regions(); err != nil {
			return fmt.Errorf("请检查第 %d 个区域。名称以字母或数字开头，地址使用 主机名:端口，优先级为 0–99", i+1)
		}
	}
	if _, err := (config.Config{BridgeRegions: n.Regions}).Regions(); err != nil {
		return errors.New("区域名称和中继地址不能重复")
	}
	return nil
}

func (n NetworkSettings) apply(core config.Config) (config.Config, error) {
	if err := n.Validate(); err != nil {
		return core, err
	}
	n.CA = strings.TrimSpace(n.CA)
	if _, err := tlsutil.ClientConfig(n.CA); err != nil {
		return core, fmt.Errorf("无法加载中继 CA 证书，请检查文件路径和 PEM 格式。%w", err)
	}
	// Keep the invitation's legacy address alias intact for unrelated edits.
	if !slices.Equal(networkSettings(core).Regions, n.Regions) {
		core.BridgeAddr = ""
		core.BridgeRegions = slices.Clone(n.Regions)
		if len(n.Regions) > 0 {
			ordered, _ := core.Regions()
			core.BridgeAddr = ordered[0].Addr
			if len(ordered) == 1 && ordered[0].Name == "default" && ordered[0].Priority == 0 {
				core.BridgeRegions = nil
			}
		}
	}
	core.BridgeCA, core.DisablePunch = n.CA, n.DisablePunch
	return core, nil
}

func (s *AppStore) SaveNetwork(n NetworkSettings) {
	n.Regions = slices.Clone(n.Regions)
	s.run(func() error {
		snap := s.Snapshot()
		if reason := snap.NetworkReadOnlyReason(); reason != "" {
			return errors.New(reason)
		}
		core, err := n.apply(s.core)
		if err != nil {
			return err
		}
		if err = s.reconfigure(core, snap.Prefs, snap.HubName, true); err != nil {
			return err
		}
		s.mu.Lock()
		s.snap.Notice = Notice{Message: "网络设置已保存"}
		s.mu.Unlock()
		return nil
	})
}

func (s *AppStore) TestBridges(n NetworkSettings) {
	n.Regions = slices.Clone(n.Regions)
	s.run(func() error {
		if err := n.Validate(); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
		defer cancel()
		probe := NetworkProbe{CA: strings.TrimSpace(n.CA), Results: make([]RegionProbe, len(n.Regions))}
		var wg sync.WaitGroup
		for i, region := range n.Regions {
			wg.Go(func() {
				start := time.Now()
				punch, err := bridge.Probe(ctx, region.Addr, probe.CA)
				result := RegionProbe{Address: region.Addr, Punch: punch, Millis: max(1, time.Since(start).Milliseconds())}
				if err != nil {
					result.Error = err.Error()
				}
				probe.Results[i] = result
			})
		}
		wg.Wait()
		s.mu.Lock()
		s.snap.NetworkProbe = probe
		s.mu.Unlock()
		return nil
	})
}
