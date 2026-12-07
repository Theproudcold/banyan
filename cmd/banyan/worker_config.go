package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"banyan/internal/atomicfile"
	"banyan/internal/config"
)

func saveWorkerNodeConfig(path string, fallback, next config.Config) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		raw, err = json.Marshal(fallback)
	}
	if err != nil {
		return err
	}
	// Keep fields from the disk document, including fields this release does not recognize.
	var document map[string]json.RawMessage
	if err := json.Unmarshal(raw, &document); err != nil {
		return fmt.Errorf("parse worker config: %w", err)
	}
	if document == nil {
		return errors.New("worker config must contain a JSON object")
	}
	fields := map[string]any{
		"node_name": next.NodeName, "workspace_root": next.WorkspaceRoot,
		"max_concurrent_jobs": next.MaxConcurrentJobs, "workstation_max_cpu": next.WorkstationMaxCPU,
		"workstation_min_free_mem_mb": next.WorkstationMinFreeMemMB,
		"codex_bin":                   next.CodexBin, "codex_args": next.CodexArgs,
		"agents": next.Agents, "plugins": next.Plugins,
	}
	for key := range document {
		if _, managed := fields[strings.ToLower(key)]; managed {
			delete(document, key)
		}
	}
	for key, value := range fields {
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		document[key] = raw
	}
	raw, err = json.MarshalIndent(document, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.WritePrivate(path, append(raw, '\n'))
}
