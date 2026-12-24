package ui

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"banyan/internal/hub"
	"github.com/egoist/mygo"
	native "github.com/egoist/mygo/ui"
)

type choice struct{ value, label string }

func selectValue(c *native.Context, title, current string, choices []choice, disabled bool) (string, bool) {
	labels := make([]string, len(choices))
	selected := ""
	for i, option := range choices {
		labels[i] = option.label
		if option.value == current {
			selected = option.label
		}
	}
	if selected == "" && len(labels) > 0 {
		selected = labels[0]
	}
	if native.Select(c, &selected, labels).FillWidth().MinHeight(36).Label(title).Disabled(disabled).Changed() {
		for _, option := range choices {
			if option.label == selected {
				return option.value, option.value != current
			}
		}
	}
	return current, false
}

func acceptingTasks(node state.Node) bool {
	return node.Online && !node.Paused && !node.Draining && (node.MaxConcurrentJobs <= 0 || node.Metrics.ActiveJobs < node.MaxConcurrentJobs)
}

func canDispatch(snap state.AppSnapshot) bool {
	return !snap.GlobalDrain && !snap.Paused && snap.Access.Scope != "viewer"
}

func canManageCluster(snap state.AppSnapshot) bool {
	return snap.Access.Scope == "" || snap.Access.Scope == hub.PairScopeAdmin
}

func canCancelJob(snap state.AppSnapshot, nodeID string) bool {
	return snap.Access.Scope != "viewer" && (snap.Access.Scope != "operator" || snap.Access.Target == "*" || snap.Access.Target == nodeID)
}

func canDispatchTo(snap state.AppSnapshot, id string) bool {
	return !snap.GlobalDrain && snap.Access.Scope != "viewer" && (snap.Access.Scope != "operator" || snap.Access.Target == "*" || snap.Access.Target == id)
}

func deviceChoices(snap state.AppSnapshot, label, selected string, onlineOnly bool) []choice {
	result := []choice{{"", label}}
	names := map[string]int{label: 1}
	// Job history is scoped by registration ID. Only collapse dispatch targets,
	// preserving an explicit selection from a retry or a registration's details.
	nodes := snap.Nodes
	if onlineOnly {
		nodes = make([]state.Node, 0, len(snap.Nodes))
		for _, group := range deviceGroups(snap) {
			var target *state.Node
			for _, n := range group {
				if acceptingTasks(*n) && canDispatchTo(snap, n.ID) && (target == nil || n.ID == selected) {
					target = n
				}
			}
			if target != nil {
				nodes = append(nodes, *target)
			}
		}
	}
	for _, node := range nodes {
		names[cmp.Or(node.Name, node.ID)]++
	}
	found := selected == ""
	for _, node := range nodes {
		name := cmp.Or(node.Name, node.ID)
		if names[name] > 1 {
			name += " · " + node.ID
		}
		result = append(result, choice{node.ID, name})
		found = found || node.ID == selected
	}
	if !found {
		result = append(result, choice{selected, selected + " · 当前不可用"})
	}
	return result
}

func formText(c *native.Context, label string, value *string, disabled bool) {
	formTextPlaceholder(c, label, "", value, disabled)
}

func formTextPlaceholder(c *native.Context, label, placeholder string, value *string, disabled bool) {
	native.Column(c).Gap(theme.Space1).Children(func() {
		text(c, label).FontWeight(550)
		input := native.TextInput(c, value).FillWidth().MinHeight(36).Label(label).Disabled(disabled)
		if placeholder != "" {
			input.Placeholder(placeholder)
		}
	})
}

func formArea(c *native.Context, label string, value *string, height float32, disabled bool) {
	formAreaPlaceholder(c, label, "", value, height, disabled)
}

func formAreaPlaceholder(c *native.Context, label, placeholder string, value *string, height float32, disabled bool) {
	native.Column(c).Gap(theme.Space1).Children(func() {
		text(c, label).FontWeight(550)
		input := native.TextArea(c, value).FillWidth().Height(height).Label(label).Disabled(disabled)
		if placeholder != "" {
			input.Placeholder(placeholder)
		}
	})
}

func argumentLines(text string) []string {
	var result []string
	for line := range strings.SplitSeq(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if line != "" {
			result = append(result, line)
		}
	}
	return result
}

func (a *App) pickPath(title, current string, folder bool, filters []mygo.FileFilter, selected func(string)) {
	if a.window == nil || a.picking {
		return
	}
	a.picking = true
	window := a.window
	go func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent: window, Title: title, DefaultPath: current, Directory: folder, Filters: filters,
			ButtonLabel: "选择",
		})
		window.Update(func() {
			a.picking = false
			if err != nil {
				a.toast = "无法打开文件选择窗口"
			} else if len(paths) > 0 {
				selected(paths[0])
			}
		})
	}()
}

func (a *App) pathField(c *native.Context, label string, value *string, disabled bool, choose func()) {
	a.pathFieldWith(c, label, "", "选择目录", value, disabled, choose)
}

func (a *App) fileField(c *native.Context, label, placeholder, buttonLabel string, value *string, disabled bool, choose func()) {
	a.pathFieldWith(c, label, placeholder, cmp.Or(buttonLabel, "选择文件"), value, disabled, choose)
}

func (a *App) pathFieldWith(c *native.Context, label, placeholder, buttonLabel string, value *string, disabled bool, choose func()) {
	native.Column(c).Gap(theme.Space1).Children(func() {
		text(c, label).FontWeight(550)
		native.Row(c).Gap(theme.Space2).Children(func() {
			input := native.TextInput(c, value).Grow(1).MinWidth(0).MinHeight(36).Label(label).Disabled(disabled)
			if placeholder != "" {
				input.Placeholder(placeholder)
			}
			if action(c, buttonLabel, iconFolder, false, disabled || a.picking) {
				choose()
			}
		})
	})
}

func (a *App) saveFile(title, filename string, data []byte) {
	a.saveFileWith(title, filename, "文件已保存", func() ([]byte, error) { return data, nil })
}

func (a *App) saveFileWith(title, filename, success string, content func() ([]byte, error)) {
	if a.window == nil || a.picking {
		return
	}
	a.picking = true
	window := a.window
	go func() {
		extension := strings.TrimPrefix(filepath.Ext(filename), ".")
		path, err := mygo.Dialog.Save(mygo.SaveDialogOptions{
			Parent: window, Title: title, DefaultPath: filename, ButtonLabel: "保存",
			Filters: []mygo.FileFilter{{Name: title, Extensions: []string{extension}}},
		})
		if err == nil && path != "" {
			var data []byte
			data, err = content()
			if err == nil {
				err = os.WriteFile(path, data, 0o600)
			}
		}
		window.Update(func() {
			a.picking = false
			switch {
			case err != nil:
				a.toast = fmt.Sprintf("保存失败：%v", err)
			case path != "":
				a.toast = success
			}
		})
	}()
}
