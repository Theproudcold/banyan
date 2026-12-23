package state

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"banyan/desktop/internal/client"
	"banyan/internal/protocol"
)

type RemoteNodeConfigState struct {
	NodeID          string
	Loading, Saving bool
	Error           string
	Probing         bool
	ProbeError      string
	Snapshot        *protocol.NodeConfigSnapshot
	Revision        uint64
}

func cloneNodeConfig(snapshot *protocol.NodeConfigSnapshot) *protocol.NodeConfigSnapshot {
	if snapshot == nil {
		return nil
	}
	result := *snapshot
	result.CodexArgs = slices.Clone(result.CodexArgs)
	result.Agents = cloneNodeAgentSettings(result.Agents)
	result.Plugins = slices.Clone(result.Plugins)
	for i := range result.Plugins {
		result.Plugins[i].Tools = slices.Clone(result.Plugins[i].Tools)
		result.Plugins[i].Capabilities = slices.Clone(result.Plugins[i].Capabilities)
	}
	result.Tools = slices.Clone(result.Tools)
	result.AgentStatuses = cloneAgentStatuses(result.AgentStatuses)
	return &result
}

func cloneNodeAgentSettings(agents map[string]protocol.NodeAgentSetting) map[string]protocol.NodeAgentSetting {
	agents = maps.Clone(agents)
	for name, agent := range agents {
		if agent.Enabled != nil {
			agent.Enabled = new(*agent.Enabled)
		}
		agent.Args = slices.Clone(agent.Args)
		agents[name] = agent
	}
	return agents
}

func (s *AppStore) LoadNodeConfig(nodeID string, includeTools bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.snap.WorkerOnly || (s.snap.NodeConfig.Saving && s.snap.NodeConfig.NodeID == nodeID) {
		return
	}
	s.requestNodeConfigLocked(nodeID, nil, includeTools)
}

func (s *AppStore) SaveNodeConfig(nodeID string, req protocol.UpdateNodeConfigRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.snap.NodeConfig
	if s.closing || s.snap.WorkerOnly || current.NodeID != nodeID || current.Loading || current.Saving {
		return
	}
	req.Agents = cloneNodeAgentSettings(req.Agents)
	req.Plugins = maps.Clone(req.Plugins)
	s.requestNodeConfigLocked(nodeID, &req, false)
}

func (s *AppStore) ClearNodeConfig() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.snap.NodeConfig.NodeID != "" {
		s.clearNodeConfigLocked()
		s.changedLocked()
	}
}

func (s *AppStore) clearNodeConfigLocked() {
	s.cancelNodeConfigLocked()
	s.snap.NodeConfig = RemoteNodeConfigState{Revision: s.snap.NodeConfig.Revision}
}

func (s *AppStore) cancelNodeConfigLocked() {
	s.nodeConfigRequest++
	if s.cancelNodeConfig != nil {
		s.cancelNodeConfig()
		s.cancelNodeConfig = nil
	}
}

func (s *AppStore) requestNodeConfigLocked(nodeID string, update *protocol.UpdateNodeConfigRequest, includeTools bool) {
	saving := update != nil
	current := &s.snap.NodeConfig
	s.cancelNodeConfigLocked()
	current.Probing, current.ProbeError = false, ""
	if current.NodeID != nodeID {
		*current = RemoteNodeConfigState{NodeID: nodeID, Revision: current.Revision}
	}
	if s.api == nil {
		current.Error = "请先连接主机"
		s.changedLocked()
		return
	}
	current.Loading, current.Saving, current.Error = !saving, saving, ""
	ctx, cancel := context.WithCancel(s.ctx)
	s.cancelNodeConfig = cancel
	api, revision := s.api, s.nodeConfigRequest
	s.changedLocked()
	s.wg.Go(func() {
		defer cancel()
		var response protocol.UpdateNodeConfigResponse
		var err error
		if saving {
			response, err = api.UpdateNodeConfig(ctx, nodeID, *update)
		} else {
			// Read the editable fields without waiting for docker info, adb, etc.
			var config protocol.NodeConfigSnapshot
			config, err = api.GetNodeConfig(ctx, nodeID, false)
			response.Config = &config
		}
		if err == nil && response.Config == nil {
			err = errors.New("主机未返回设备配置")
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closing || revision != s.nodeConfigRequest {
			return
		}
		s.cancelNodeConfig = nil
		current := &s.snap.NodeConfig
		current.Loading, current.Saving = false, false
		if err != nil {
			action := "读取"
			if saving {
				action = "保存"
			}
			current.Error = fmt.Sprintf("无法%s设备配置：%v", action, err)
		} else {
			// Keep recent results for unchanged commands until the next probe.
			config := response.Config
			probe := includeTools && config.Tools == nil
			if previous := current.Snapshot; config.Tools == nil && previous != nil {
				config.Tools = previous.Tools
				if config.CodexBin != previous.CodexBin {
					config.Tools = slices.DeleteFunc(slices.Clone(config.Tools), func(tool protocol.NodeToolStatus) bool { return tool.Name == "codex" })
				}
			}
			current.Snapshot = config
			current.Revision++
			if saving {
				s.finishNodeConfigSaveLocked(response)
			} else if probe {
				s.probeNodeToolsLocked(api, nodeID, revision)
			}
		}
		s.changedLocked()
	})
}

// A save, reload, dialog close or connection change supersedes this probe.
// Publish only tool statuses, never the second copy of the editable fields.
func (s *AppStore) probeNodeToolsLocked(api *client.API, nodeID string, revision uint64) {
	ctx, cancel := context.WithCancel(s.ctx)
	s.cancelNodeConfig = cancel
	s.snap.NodeConfig.Probing = true
	s.wg.Go(func() {
		defer cancel()
		checked, err := api.GetNodeConfig(ctx, nodeID, true)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closing || revision != s.nodeConfigRequest {
			return
		}
		s.cancelNodeConfig = nil
		current := &s.snap.NodeConfig
		current.Probing = false
		switch {
		case err != nil:
			current.ProbeError = fmt.Sprintf("工具检测失败：%v", err)
		case checked.ConfigRevision != current.Snapshot.ConfigRevision:
			current.ProbeError = "副机配置已变更，请重新检测"
		default:
			current.Snapshot.Tools = checked.Tools
		}
		s.changedLocked()
	})
}

func (s *AppStore) finishNodeConfigSaveLocked(response protocol.UpdateNodeConfigResponse) {
	message := "设备配置已保存并生效"
	if !response.Changed {
		message = "配置无变化"
	} else if !response.Config.Writable {
		message += "（仅当前会话生效）"
	}
	s.snap.Notice = Notice{Message: message}
	if response.Node == nil {
		return
	}
	node := nodeFromInfo(*response.Node)
	node.Online = true
	next := slices.Clone(s.snap.Nodes)
	if index := slices.IndexFunc(next, func(entry Node) bool { return entry.ID == node.ID }); index >= 0 {
		// The worker registration does not carry the Hub's pause state or peer address.
		node.Paused, node.RemoteAddr = next[index].Paused, next[index].RemoteAddr
		node.preserveIdentity(next[index])
		node.Network, node.Draining, node.Drained, node.NodeDrain = next[index].Network, next[index].Draining, next[index].Drained, next[index].NodeDrain
		next[index] = node
	} else {
		next = append(next, node)
	}
	s.snap.Nodes = next
	s.invalidatePollLocked()
	s.refresh()
}
