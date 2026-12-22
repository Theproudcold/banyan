package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"

	"banyan/internal/atomicfile"
	"banyan/internal/config"
	"banyan/internal/hub"
)

func cliManagement(path string, startup config.Config) hub.Option {
	configure := func(edit func(*hub.Settings) error) (hub.Settings, error) {
		var settings hub.Settings
		raw, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			settings = hub.SettingsFrom(startup)
			raw, err = []byte("{}"), nil
		}
		if err != nil {
			return settings, err
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil || fields == nil || json.Unmarshal(raw, &settings) != nil {
			return settings, errors.New("invalid Hub settings file")
		}
		if edit == nil {
			return settings, nil
		}
		before := settings
		if err := edit(&settings); err != nil {
			return settings, err
		}
		// Preserve unrelated fields, including future keys, and never persist CLI token overrides.
		original, _ := json.Marshal(before)
		updated, _ := json.Marshal(settings)
		var old, next map[string]json.RawMessage
		_ = json.Unmarshal(original, &old)
		_ = json.Unmarshal(updated, &next)
		for k, v := range next {
			if !bytes.Equal(v, old[k]) {
				for key := range fields {
					if strings.EqualFold(key, k) {
						delete(fields, key)
					}
				}
				fields[k] = v
			}
		}
		data, err := json.MarshalIndent(fields, "", "  ")
		if err != nil {
			return settings, err
		}
		return settings, atomicfile.WritePrivate(path, append(data, '\n'))
	}
	system := func(ctx context.Context, req hub.SystemRequest) (any, error) {
		switch req.Action {
		case "status":
			return map[string]any{"kind": "cli", "actions": []string{"service_render", "service_install", "service_uninstall"}}, nil
		case "service_render", "service_install", "service_uninstall":
			// Never accept an executable, config path or service name from a remote client.
			if req.Role != "" && req.Role != "hub" {
				return nil, errors.New("only the local Hub service is managed")
			}
			var output strings.Builder
			if err := runService(ctx, []string{strings.TrimPrefix(req.Action, "service_"), "--role", "hub", "--config", path}, &output); err != nil {
				return nil, err
			}
			return map[string]any{"action": req.Action, "output": output.String()}, nil
		default:
			return nil, errors.New("action unavailable on CLI Hub, see system status")
		}
	}
	return hub.WithManagement(configure, system)
}
