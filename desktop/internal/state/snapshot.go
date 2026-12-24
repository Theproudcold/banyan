package state

import (
	"maps"
	"slices"

	"banyan/internal/protocol"
)

// Clone returns a deep copy of the snapshot so UI readers never share mutable
// slices, maps, or pointers with background pollers and stream handlers.
func (snap AppSnapshot) Clone() AppSnapshot {
	snap.Regions = copySlice(snap.Regions)
	snap.Network.Regions = copySlice(snap.Network.Regions)
	snap.NetworkProbe.Results = copySlice(snap.NetworkProbe.Results)
	snap.Diagnostic.STUN = copySlice(snap.Diagnostic.STUN)
	if snap.Diagnostic.Trace != nil {
		t := *snap.Diagnostic.Trace
		snap.Diagnostic.Trace = &t
	}
	if snap.Diagnostic.PeerTrace != nil {
		t := *snap.Diagnostic.PeerTrace
		snap.Diagnostic.PeerTrace = &t
	}
	snap.Runtime.Addresses = copySlice(snap.Runtime.Addresses)
	snap.Nodes = copySlice(snap.Nodes)
	for i, node := range snap.Nodes {
		node.Group.Candidates = copySlice(node.Group.Candidates)
		node.Plugins = copySlice(node.Plugins)
		node.Capabilities = copySlice(node.Capabilities)
		node.Agents = cloneAgentStatuses(node.Agents)
		if node.Devices != nil {
			devices := *node.Devices
			devices.GPUs = copySlice(devices.GPUs)
			node.Devices = &devices
		}
		snap.Nodes[i] = node
	}
	snap.RefreshingNodes = maps.Clone(snap.RefreshingNodes)
	snap.NodeConfig.Snapshot = cloneNodeConfig(snap.NodeConfig.Snapshot)
	snap.Jobs = copySlice(snap.Jobs)
	snap.Plugins = copySlice(snap.Plugins)
	for i := range snap.Plugins {
		snap.Plugins[i].Tools = copySlice(snap.Plugins[i].Tools)
	}
	snap.Settings = snap.Settings.Clone()
	snap.Doctor.Tools = copySlice(snap.Doctor.Tools)
	snap.Doctor.Agents = cloneAgentStatuses(snap.Doctor.Agents)
	snap.MCP = maps.Clone(snap.MCP)
	snap.MCPChannel.Args = copySlice(snap.MCPChannel.Args)
	snap.Sessions = copySlice(snap.Sessions)
	for i := range snap.Sessions {
		snap.Sessions[i].NodeIDs = copySlice(snap.Sessions[i].NodeIDs)
	}
	if snap.SelectedSession != nil {
		detail := *snap.SelectedSession
		detail.NodeIDs = copySlice(detail.NodeIDs)
		detail.Jobs = copySlice(detail.Jobs)
		for i := range detail.Jobs {
			detail.Jobs[i] = cloneJob(detail.Jobs[i])
		}
		snap.SelectedSession = &detail
	}
	if snap.SelectedJob != nil {
		job := cloneJob(*snap.SelectedJob)
		snap.SelectedJob = &job
	}
	snap.Discovered = copySlice(snap.Discovered)
	snap.cloneSSHFields()
	snap.ClusterFeatures = snap.ClusterFeatures.clone()
	return snap
}

func (snap *AppSnapshot) cloneSSHFields() {
	snap.SSHHosts = copySlice(snap.SSHHosts)
	for i := range snap.SSHHosts {
		host := &snap.SSHHosts[i]
		host.Config.Capabilities = copySlice(host.Config.Capabilities)
		host.Config.Plugins = copySlice(host.Config.Plugins)
		host.Config.AllowedTransferRoots = copySlice(host.Config.AllowedTransferRoots)
		host.Config.Labels = maps.Clone(host.Config.Labels)
		host.RemoteTools = copySlice(host.RemoteTools)
		host.RecentStderr = copySlice(host.RecentStderr)
	}
	snap.SSHConfigEntries = copySlice(snap.SSHConfigEntries)
	for i := range snap.SSHConfigEntries {
		entry := &snap.SSHConfigEntries[i]
		entry.IdentityFiles = copySlice(entry.IdentityFiles)
	}
	if snap.SSHTestResult != nil {
		result := *snap.SSHTestResult
		result.RemoteTools = copySlice(result.RemoteTools)
		snap.SSHTestResult = &result
	}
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

func cloneJob(job protocol.JobRecord) protocol.JobRecord {
	job.ChangedFiles = copySlice(job.ChangedFiles)
	job.ErrorHighlights = copySlice(job.ErrorHighlights)
	job.Steps = copySlice(job.Steps)
	job.Request.Args = copySlice(job.Request.Args)
	job.Request.Env = maps.Clone(job.Request.Env)
	job.Request.Selector.RequireCaps = copySlice(job.Request.Selector.RequireCaps)
	job.Request.Payload = copySlice(job.Request.Payload)
	if job.Plugin != nil {
		result := *job.Plugin
		result.Images = copySlice(result.Images)
		result.ImageArtifacts = copySlice(result.ImageArtifacts)
		job.Plugin = &result
	}
	if job.Sync != nil {
		result := *job.Sync
		result.KnownCommits = copySlice(result.KnownCommits)
		result.Warnings = copySlice(result.Warnings)
		job.Sync = &result
	}
	if job.Transfer != nil {
		result := *job.Transfer
		result.Files = copySlice(result.Files)
		result.Warnings = copySlice(result.Warnings)
		job.Transfer = &result
	}
	if job.Session != nil {
		session := *job.Session
		job.Session = &session
	}
	return job
}

func cloneWorkflow(record protocol.WorkflowRecord) protocol.WorkflowRecord {
	record.Stages = copySlice(record.Stages)
	for i := range record.Stages {
		stage := &record.Stages[i]
		stage.ChangedFiles = copySlice(stage.ChangedFiles)
		stage.ErrorHighlights = copySlice(stage.ErrorHighlights)
	}
	record.FileOverlaps = copySlice(record.FileOverlaps)
	for i := range record.FileOverlaps {
		record.FileOverlaps[i].Stages = copySlice(record.FileOverlaps[i].Stages)
	}
	return record
}

func cloneTrigger(record protocol.TriggerRecord) protocol.TriggerRecord {
	record.Event.Labels = copySlice(record.Event.Labels)
	record.Event.Metadata = maps.Clone(record.Event.Metadata)
	return record
}

func (features ClusterFeatures) clone() ClusterFeatures {
	if features.Watchdog != nil {
		watchdog := *features.Watchdog
		watchdog.Health = copySlice(watchdog.Health)
		watchdog.ActiveJobs = copySlice(watchdog.ActiveJobs)
		for i := range watchdog.ActiveJobs {
			watchdog.ActiveJobs[i].Anomalies = copySlice(watchdog.ActiveJobs[i].Anomalies)
		}
		watchdog.Alerts = copySlice(watchdog.Alerts)
		features.Watchdog = &watchdog
	}
	features.Workflows = copySlice(features.Workflows)
	if features.SelectedWorkflow != nil {
		record := cloneWorkflow(*features.SelectedWorkflow)
		features.SelectedWorkflow = &record
	}
	if features.Router != nil {
		status := *features.Router
		features.Router = &status
	}
	features.Threads = copySlice(features.Threads)
	features.Triggers = copySlice(features.Triggers)
	for i := range features.Triggers {
		features.Triggers[i] = cloneTrigger(features.Triggers[i])
	}
	if features.TriggerReply != nil {
		record := cloneTrigger(*features.TriggerReply)
		features.TriggerReply = &record
	}
	features.Tokens = copySlice(features.Tokens)
	if features.IssuedToken != nil {
		token := *features.IssuedToken
		features.IssuedToken = &token
	}
	features.AdminNotice = maps.Clone(features.AdminNotice)
	return features
}
