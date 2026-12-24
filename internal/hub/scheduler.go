package hub

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"banyan/internal/protocol"
)

// SelectNode applies placement constraints before comparing load.
func SelectNode(nodes []protocol.NodeInfo, selector protocol.ScheduleSelector) (protocol.NodeInfo, error) {
	return selectNode(nodes, selector, false)
}

func nodeRequiresGUI(node protocol.NodeInfo, selector protocol.ScheduleSelector, explicit bool) bool {
	if explicit || protocol.RequiresGUI(selector.RequireCaps) {
		return true
	}
	if selector.RequirePlugin != "" {
		for _, plugin := range node.Plugins {
			if plugin.Name == selector.RequirePlugin && (plugin.GUIExclusive || protocol.RequiresGUI(plugin.Capabilities)) {
				return true
			}
		}
	}
	return false
}

func selectNode(nodes []protocol.NodeInfo, selector protocol.ScheduleSelector, gui bool) (protocol.NodeInfo, error) {
	return selectNodeWithGUI(nodes, selector, gui, true)
}

func selectNodeWithGUI(nodes []protocol.NodeInfo, selector protocol.ScheduleSelector, gui, checkPluginGUI bool) (protocol.NodeInfo, error) {
	baseGUI := gui || protocol.RequiresGUI(selector.RequireCaps)
	nodeGUI := func(n protocol.NodeInfo) bool {
		if !checkPluginGUI {
			return baseGUI
		}
		return nodeRequiresGUI(n, selector, baseGUI)
	}
	anyGUI := baseGUI
	if !anyGUI && checkPluginGUI && selector.RequirePlugin != "" {
		for _, node := range nodes {
			if nodeGUI(node) {
				anyGUI = true
				break
			}
		}
	}
	nodes = deviceLoad(nodes, anyGUI)
	switch selector.Strategy {
	case "", protocol.Auto, protocol.LeastLoaded, protocol.PreferNonWorkstation:
	default:
		return protocol.NodeInfo{}, fmt.Errorf("unknown scheduling strategy %q", selector.Strategy)
	}
	if target := selector.TargetNode; target != "" && target != protocol.Auto {
		var matches []protocol.NodeInfo
		for _, node := range nodes {
			if node.NodeID == target {
				matches = []protocol.NodeInfo{node}
				break
			}
			if node.Name == target {
				matches = append(matches, node)
			}
		}
		if len(matches) != 1 {
			return protocol.NodeInfo{}, fmt.Errorf("target node %q is missing or ambiguous", target)
		}
		if reason := ineligible(matches[0], selector, nodeGUI(matches[0])); reason != "" {
			var alternatives []string
			if len(selector.RequireTools) > 0 {
				for _, n := range nodes {
					if n.NodeID != matches[0].NodeID && ineligible(n, selector, nodeGUI(n)) == "" {
						alternatives = append(alternatives, n.NodeID)
					}
				}
			}
			if len(alternatives) > 0 {
				reason += "; available nodes: " + strings.Join(alternatives, ", ")
			}
			return protocol.NodeInfo{}, fmt.Errorf("target node %q is ineligible (%s)", target, reason)
		}
		return matches[0], nil
	}

	var eligible []protocol.NodeInfo
	var rejected []string
	hasRunner := false
	for _, node := range nodes {
		if reason := ineligible(node, selector, nodeGUI(node)); reason != "" {
			rejected = append(rejected, node.NodeID+": "+reason)
			continue
		}
		eligible = append(eligible, node)
		hasRunner = hasRunner || node.Role == protocol.Runner || node.Role == protocol.Server
	}
	var best protocol.NodeInfo
	var bestScore float64
	var bestGUI bool
	found := false
	for _, node := range eligible {
		var penalty float64
		if node.Role == protocol.Workstation {
			if hasRunner && workstationOverLimit(node) {
				continue
			}
			switch selector.Strategy {
			case protocol.LeastLoaded:
			case protocol.PreferNonWorkstation:
				if hasRunner {
					continue
				}
			default:
				penalty = 100
			}
		}
		candidateGUI := nodeGUI(node)
		score := loadScore(node.Metrics) + penalty
		if selector.Strategy != protocol.LeastLoaded {
			score += networkPenalty(node, selector, candidateGUI)
		}
		// Rank idle GUI runners first even when their general-purpose load is high.
		if found && candidateGUI && bestGUI && node.Metrics.GUIBusy != best.Metrics.GUIBusy {
			if !node.Metrics.GUIBusy {
				best, bestScore, bestGUI = node, score, candidateGUI
			}
			continue
		}
		if !found || score < bestScore || (score == bestScore && node.NodeID < best.NodeID) {
			best, bestScore, bestGUI, found = node, score, candidateGUI, true
		}
	}
	if found {
		return best, nil
	}
	message := "no eligible node"
	if anyGUI {
		message = "no eligible GUI node. GUI jobs require an unprotected runner or server with an interactive desktop"
	}
	if len(rejected) != 0 {
		slices.Sort(rejected)
		message += " (" + strings.Join(rejected, ", ") + ")"
	}
	return protocol.NodeInfo{}, fmt.Errorf("%s", message)
}

func ineligible(node protocol.NodeInfo, selector protocol.ScheduleSelector, gui bool) string {
	switch {
	case !node.Online:
		return "node is offline"
	case node.Draining:
		return "node is draining for maintenance"
	case node.Paused:
		return "node is paused"
	case gui && node.PeerGUIBusy:
		return "another registration on this device holds the GUI lock"
	case gui && (node.Role == protocol.Workstation || node.Labels["gui"] == "protected"):
		return "GUI jobs are blocked by workstation desktop protection"
	case gui && !node.Metrics.InteractiveDesktopOK:
		if node.Metrics.DesktopWarning != "" {
			return "no interactive desktop: " + node.Metrics.DesktopWarning
		}
		return "no interactive desktop"
	case selector.OS != "" && selector.OS != node.OS:
		return "OS does not match " + selector.OS
	case node.MaxConcurrentJobs > 0 && node.Metrics.ActiveJobs >= node.MaxConcurrentJobs:
		return fmt.Sprintf("at max concurrency (%d/%d)", node.Metrics.ActiveJobs, node.MaxConcurrentJobs)
	}
	if reason := missingTool(node.Env, selector.RequireTools); reason != "" {
		return reason
	}
	for _, capability := range selector.RequireCaps {
		if capability == "docker" && node.Env != nil && node.Env.Devices != nil && !node.Env.Devices.DockerReady {
			return "docker is unavailable: " + cmp.Or(node.Env.Devices.DockerDetail, "docker daemon is not ready")
		}
		if !slices.Contains(node.Capabilities, capability) {
			if name, ok := strings.CutPrefix(capability, "agent:"); ok {
				for _, agent := range node.Agents {
					if agent.Name != name {
						continue
					}
					switch {
					// Discovery also sets Enabled to false when auto-detection finds no executable.
					case !agent.Enabled && agent.Detail != "agent executable not found":
						return "agent " + name + " is disabled"
					case agent.Status == protocol.AgentDegraded || agent.AuthStatus == protocol.AuthUnauthenticated:
						detail := "readiness check failed"
						if agent.AuthStatus == protocol.AuthUnauthenticated {
							detail = "not authenticated"
						}
						return "agent " + name + " is degraded: " + cmp.Or(agent.Detail, detail)
					}
					break
				}
			}
			return "missing capability " + capability
		}
	}
	if selector.RequirePlugin != "" && !slices.ContainsFunc(node.Plugins, func(plugin protocol.PluginSummary) bool {
		return plugin.Name == selector.RequirePlugin
	}) {
		return "missing plugin " + selector.RequirePlugin
	}
	return ""
}

func workstationOverLimit(node protocol.NodeInfo) bool {
	maxCPU := node.WorkstationMaxCPU
	if maxCPU == 0 {
		maxCPU = 55
	}
	minFree := node.WorkstationMinFreeMemMB
	if minFree == 0 {
		minFree = 4096
	}
	return node.Metrics.CPUPercent > maxCPU || node.Metrics.MemFreeMB < minFree
}

func loadScore(metrics protocol.NodeMetrics) float64 {
	score := metrics.CPUPercent + float64(metrics.ActiveJobs)*15
	if metrics.MemTotalMB != 0 {
		score += 100 * float64(metrics.MemUsedMB) / float64(metrics.MemTotalMB)
	}
	return score
}
