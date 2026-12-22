package worker

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"banyan/internal/config"
	"banyan/internal/protocol"
)

func changePlugin(cfg config.Config, goos string, change protocol.PluginChange) (config.Config, error) {
	name := strings.TrimSpace(change.Name)
	if name == "" || name != change.Name {
		return cfg, errors.New("invalid plugin name")
	}
	match := func(p config.PluginConfig) bool { return p.Name == name }
	index := slices.IndexFunc(cfg.Plugins, match)
	var p config.PluginConfig
	switch change.Action {
	case "install":
		if index >= 0 {
			return cfg, fmt.Errorf("plugin %q already installed", name)
		}
		presets := config.PresetPlugins(goos)
		if i := slices.IndexFunc(presets, match); i >= 0 {
			p = presets[i]
		} else {
			p = config.PluginConfig{Name: name, TimeoutSec: 120}
		}
		p.Enabled = true
	case "update", "uninstall":
		if index < 0 {
			return cfg, fmt.Errorf("plugin %q is not installed", name)
		}
		if change.Action == "uninstall" {
			cfg.Plugins = slices.Delete(slices.Clone(cfg.Plugins), index, index+1)
			return cfg, nil
		}
		p = cfg.Plugins[index].Clone()
	default:
		return cfg, errors.New("invalid plugin change")
	}
	if change.Command != nil {
		p.Command = strings.TrimSpace(*change.Command)
	}
	if change.Args != nil {
		p.Args = slices.Clone(*change.Args)
	}
	if change.Capabilities != nil {
		p.Capabilities = slices.Clone(*change.Capabilities)
	}
	if change.Description != nil {
		p.Description = *change.Description
	}
	if change.GUIExclusive != nil {
		p.GUIExclusive = *change.GUIExclusive
	}
	if change.TimeoutSec != nil {
		p.TimeoutSec = *change.TimeoutSec
	}
	if p.Command == "" || p.TimeoutSec < 0 || p.TimeoutSec > 86400 {
		return cfg, errors.New("plugin requires a command and timeout_sec in 0..86400")
	}
	cfg.Plugins = slices.Clone(cfg.Plugins)
	if index < 0 {
		cfg.Plugins = append(cfg.Plugins, p)
	} else {
		cfg.Plugins[index] = p
	}
	return cfg, nil
}
