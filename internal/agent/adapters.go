package agent

var approvalModeArgs = map[string][]string{
	"read-only":          {"--approval-mode", "plan"},
	"workspace-write":    {"--approval-mode", "auto_edit"},
	"danger-full-access": {"--approval-mode", "yolo"},
}

var builtins = map[string]cliAdapter{
	"codex": {
		name: "codex", prefix: []string{"exec"}, modelFlag: "-m",
		modelAliases: []string{"-m", "--model"},
		sandboxFlags: []string{"-s", "--sandbox", "--approve-for-me", "--dangerously-bypass-approvals-and-sandbox"},
		sandboxArgs: map[string][]string{
			"read-only":          {"-s", "read-only"},
			"workspace-write":    {"-s", "workspace-write"},
			"danger-full-access": {"-s", "danger-full-access"},
		},
		stdinArgs: []string{"-"}, longStdin: true,
	},
	"claude": {
		name: "claude", prefix: []string{"-p"}, modelFlag: "--model",
		sandboxFlags: []string{"--permission-mode", "--dangerously-skip-permissions", "--allow-dangerously-skip-permissions"},
		sandboxArgs: map[string][]string{
			"read-only":          {"--permission-mode", "plan"},
			"workspace-write":    {"--permission-mode", "acceptEdits"},
			"danger-full-access": {"--dangerously-skip-permissions"},
		},
		longStdin: true,
	},
	"gemini": {
		name: "gemini", modelFlag: "-m", modelAliases: []string{"-m", "--model"},
		sandboxFlags: []string{"--approval-mode", "-y", "--yolo", "-s", "--sandbox"},
		sandboxArgs:  approvalModeArgs, promptFlag: "-p", stdinArgs: []string{"-p", ""}, longStdin: true,
	},
	"opencode": {
		name: "opencode", prefix: []string{"run"}, modelFlag: "-m", modelAliases: []string{"-m", "--model"}, modelFirst: true,
		sandboxFlags: []string{"--auto"}, sandboxArgs: map[string][]string{"danger-full-access": {"--auto"}},
		stdin: true,
	},
	"aider": {
		name: "aider", modelFlag: "--model", sandboxFlags: []string{"--dry-run", "--no-dry-run", "--yes", "--yes-always", "--no-yes-always"},
		defaultFlags: []defaultFlag{
			{"--no-stream", []string{"--stream", "--no-stream"}},
			{"--no-auto-commits", []string{"--auto-commits", "--no-auto-commits"}},
		},
		sandboxArgs: map[string][]string{
			"read-only":          {"--dry-run"},
			"workspace-write":    {"--yes-always"},
			"danger-full-access": {"--yes-always"},
		},
		promptFlag: "--message", promptAliases: []string{"--message", "--message-file"},
	},
	"qwen": {
		name: "qwen", modelFlag: "-m", modelAliases: []string{"-m", "--model"},
		sandboxFlags: []string{"--approval-mode", "-y", "--yolo", "-s", "--sandbox"},
		sandboxArgs:  approvalModeArgs, promptFlag: "-p", longStdin: true,
	},
	"kimi": {
		name: "kimi", prefix: []string{"--print"}, modelFlag: "--model", modelAliases: []string{"-m", "--model"},
		sandboxFlags: []string{"--yolo", "--no-yolo", "--yes", "--auto-approve"},
		sandboxArgs: map[string][]string{
			"workspace-write":    {"--yolo"},
			"danger-full-access": {"--yolo"},
		},
		promptFlag: "-p", longStdin: true,
	},
}
