// Package agent builds and probes commands for worker-side agent CLIs.
package agent

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"banyan/internal/config"
	"banyan/internal/protocol"
)

type CommandSpec struct {
	Bin   string
	Args  []string
	Stdin string
	Env   map[string]string
}

type Adapter interface {
	Name() string
	DefaultBin() string
	BuildCommand(config.AgentConfig, protocol.RemoteAgentRequest) (CommandSpec, error)
}

func Lookup(name string) (Adapter, bool) {
	if name == "custom" {
		return customAdapter{}, true
	}
	adapter, ok := builtins[name]
	if !ok {
		return nil, false
	}
	return adapter, true
}

func promptMode(cfg config.AgentConfig) error {
	switch cfg.PromptMode {
	case "", "arg", "stdin":
		return nil
	default:
		return fmt.Errorf("invalid prompt_mode %q", cfg.PromptMode)
	}
}

func hasFlag(args []string, flags ...string) bool {
	for _, arg := range args {
		if arg == "--" {
			break
		}
		flag, _, _ := strings.Cut(arg, "=")
		if slices.Contains(flags, flag) {
			return true
		}
	}
	return false
}

func appendModel(args, overrides []string, flag string, aliases []string, model string) []string {
	if model == "" || flag == "" || hasFlag(overrides, flag) || hasFlag(overrides, aliases...) {
		return args
	}
	return append(args, flag, model)
}

func positionalPrompt(args []string, prompt string) []string {
	if strings.HasPrefix(prompt, "-") && !slices.Contains(args, "--") {
		args = append(args, "--")
	}
	return append(args, prompt)
}

type customAdapter struct{}

func (customAdapter) Name() string       { return "custom" }
func (customAdapter) DefaultBin() string { return "" }

func (customAdapter) BuildCommand(cfg config.AgentConfig, req protocol.RemoteAgentRequest) (CommandSpec, error) {
	if strings.TrimSpace(cfg.Bin) == "" {
		return CommandSpec{}, fmt.Errorf("custom agent requires a bin")
	}
	if err := promptMode(cfg); err != nil {
		return CommandSpec{}, err
	}
	sandbox, err := req.SandboxMode()
	if err != nil {
		return CommandSpec{}, err
	}
	overrides := slices.Concat(cfg.Args, req.ExtraArgs)
	var sandboxFlags []string
	for _, args := range cfg.SandboxArgs {
		for _, arg := range args {
			if strings.HasPrefix(arg, "-") && arg != "-" && arg != "--" {
				flag, _, _ := strings.Cut(arg, "=")
				sandboxFlags = append(sandboxFlags, flag)
			}
		}
	}
	var args []string
	if !hasFlag(overrides, sandboxFlags...) {
		args = slices.Clone(cfg.SandboxArgs[sandbox])
	}
	args = appendModel(args, append(slices.Clone(args), overrides...), cfg.ModelFlag, nil, req.Model)
	args = append(args, overrides...)

	spec := CommandSpec{Bin: cfg.Bin, Env: maps.Clone(cfg.Env)}
	replace := strings.NewReplacer("{{prompt}}", req.Prompt, "{{model}}", req.Model, "{{sandbox}}", sandbox)
	hasPrompt := false
	for i, arg := range args {
		hasPrompt = hasPrompt || strings.Contains(arg, "{{prompt}}")
		args[i] = replace.Replace(arg)
	}
	if !hasPrompt {
		if cfg.PromptMode == "stdin" {
			spec.Stdin = req.Prompt
		} else {
			args = append(args, req.Prompt)
		}
	}
	spec.Args = args
	return spec, nil
}

type cliAdapter struct {
	name          string
	prefix        []string
	defaultFlags  []defaultFlag
	modelFlag     string
	modelAliases  []string
	modelFirst    bool
	sandboxArgs   map[string][]string
	sandboxFlags  []string
	promptFlag    string
	promptAliases []string
	stdinArgs     []string
	stdin         bool
	longStdin     bool
}

type defaultFlag struct {
	value   string
	aliases []string
}

func (adapter cliAdapter) Name() string       { return adapter.name }
func (adapter cliAdapter) DefaultBin() string { return adapter.name }

func (adapter cliAdapter) BuildCommand(cfg config.AgentConfig, req protocol.RemoteAgentRequest) (CommandSpec, error) {
	if err := promptMode(cfg); err != nil {
		return CommandSpec{}, err
	}
	sandbox, err := req.SandboxMode()
	if err != nil {
		return CommandSpec{}, err
	}
	overrides := slices.Concat(cfg.Args, req.ExtraArgs)
	args := slices.Clone(adapter.prefix)
	for _, flag := range adapter.defaultFlags {
		if !hasFlag(overrides, flag.aliases...) {
			args = append(args, flag.value)
		}
	}
	modelArgs := appendModel(nil, overrides, cmp.Or(cfg.ModelFlag, adapter.modelFlag), adapter.modelAliases, req.Model)
	var sandboxArgs []string
	if !hasFlag(overrides, adapter.sandboxFlags...) {
		sandboxArgs = adapter.sandboxArgs[sandbox]
	}
	if adapter.modelFirst {
		args = slices.Concat(args, modelArgs, sandboxArgs, overrides)
	} else {
		args = slices.Concat(args, sandboxArgs, modelArgs, overrides)
	}
	spec := CommandSpec{Bin: cmp.Or(cfg.Bin, adapter.DefaultBin()), Env: maps.Clone(cfg.Env)}
	switch {
	case cfg.PromptMode == "stdin" && (adapter.stdin || adapter.longStdin), adapter.longStdin && len(req.Prompt) > 16384:
		spec.Stdin = req.Prompt
		args = append(args, adapter.stdinArgs...)
	case adapter.promptFlag == "":
		args = positionalPrompt(args, req.Prompt)
	case !hasFlag(overrides, adapter.promptAliases...):
		args = append(args, adapter.promptFlag, req.Prompt)
	}
	spec.Args = args
	return spec, nil
}
