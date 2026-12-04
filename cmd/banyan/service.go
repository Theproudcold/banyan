package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

var serviceNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

type serviceOptions struct {
	role, config, name, targetOS, binary string
	dryRun                               bool
}

func runService(ctx context.Context, args []string, out io.Writer) error {
	const usage = "Usage: banyan service <render|install|uninstall> [flags]"
	if len(args) == 0 {
		return errors.New(usage)
	}
	action := args[0]
	switch action {
	case "-h", "--help", "help":
		_, err := fmt.Fprintln(out, usage)
		return err
	case "render", "install", "uninstall":
	default:
		return fmt.Errorf("unknown service action %q\n%s", action, usage)
	}
	var opts serviceOptions
	flags := flag.NewFlagSet("banyan service "+action, flag.ContinueOnError)
	flags.StringVar(&opts.role, "role", "", "hub or worker (required for render and install)")
	flags.StringVar(&opts.config, "config", defaultConfig, "configuration path")
	flags.StringVar(&opts.name, "name", "", "service name (defaults to banyan-<role>)")
	flags.StringVar(&opts.targetOS, "os", runtime.GOOS, "render target (linux, windows or darwin)")
	flags.StringVar(&opts.binary, "binary", "", "executable path (defaults to the running Banyan executable)")
	flags.BoolVar(&opts.dryRun, "dry-run", false, "print planned install or uninstall actions")
	if err := parseFlags(flags, args[1:]); err != nil {
		return err
	}
	if opts.role != "hub" && opts.role != "worker" && (action != "uninstall" || opts.role != "") {
		return errors.New("--role must be hub or worker")
	}
	if opts.name == "" {
		if opts.role == "" {
			return errors.New("uninstall requires --name or --role")
		}
		opts.name = "banyan-" + opts.role
	}
	if !serviceNamePattern.MatchString(opts.name) {
		return errors.New("--name must match [a-zA-Z0-9][a-zA-Z0-9._-]{0,63}")
	}
	switch opts.targetOS {
	case "linux", "windows", "darwin":
	default:
		return errors.New("--os must be linux, windows or darwin")
	}
	if action != "render" && opts.targetOS != runtime.GOOS {
		return errors.New("--os can select a different platform only for render")
	}

	var home, content string
	var err error
	if opts.targetOS == "darwin" || (opts.targetOS == "linux" && action != "render") {
		home, err = os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("locate service home directory: %w", err)
		}
	}
	if action != "uninstall" {
		content, err = renderService(opts, home)
		if err != nil {
			return err
		}
	}
	if action == "render" {
		_, err := io.WriteString(out, content)
		return err
	}
	return changeService(ctx, out, action, opts, home, content)
}

func renderService(opts serviceOptions, home string) (string, error) {
	configPath, configDir, err := servicePath(opts.targetOS, opts.config)
	if err != nil {
		return "", fmt.Errorf("resolve --config: %w", err)
	}
	executable := opts.binary
	if executable == "" {
		executable, err = os.Executable()
		if err != nil {
			return "", err
		}
	}
	executable, _, err = servicePath(opts.targetOS, executable)
	if err != nil {
		return "", fmt.Errorf("resolve --binary: %w", err)
	}
	switch opts.targetOS {
	case "linux":
		return systemdService(opts.role, executable, configPath, configDir)
	case "windows":
		return windowsService(opts.name, opts.role, executable, configPath, configDir), nil
	case "darwin":
		return launchAgent(opts.name, opts.role, executable, configPath, configDir, launchAgentLog(home, opts.name)), nil
	default:
		return "", fmt.Errorf("unsupported service OS %q", opts.targetOS)
	}
}

func servicePath(targetOS, value string) (absolute, directory string, err error) {
	if value == "" || !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return "", "", errors.New("expected a non-empty UTF-8 path without NUL bytes")
	}
	// Preserve explicitly supplied target paths during cross-platform rendering.
	if targetOS != "windows" && path.IsAbs(value) {
		absolute = path.Clean(value)
		return absolute, path.Dir(absolute), nil
	}
	if targetOS == "windows" && runtime.GOOS != "windows" {
		windowsPath := strings.ReplaceAll(value, "/", `\`)
		driveRooted := len(windowsPath) >= 3 && windowsPath[1:3] == `:\`
		unc := strings.HasPrefix(value, `\\`)
		if driveRooted || unc {
			end := strings.LastIndex(windowsPath, `\`)
			if driveRooted && end == 2 {
				end++ // Keep the separator in a drive root such as C:\.
			}
			return windowsPath, windowsPath[:end], nil
		}
	}
	absolute, err = filepath.Abs(value)
	if err != nil {
		return "", "", err
	}
	return absolute, filepath.Dir(absolute), nil
}

func systemdService(role, executable, configPath, configDir string) (string, error) {
	if strings.ContainsAny(configDir, "\r\n") {
		return "", errors.New("systemd WorkingDirectory cannot contain line breaks")
	}
	if strings.HasSuffix(configDir, `\`) || strings.TrimSpace(configDir) != configDir {
		configDir += "/."
	}
	escapeSpecifier := func(value string) string { return strings.ReplaceAll(value, "%", "%%") }
	// The ':' command prefix disables systemd's environment-variable expansion.
	if strings.ContainsAny(executable+configPath, "$") {
		executable = ":" + executable
	}
	return fmt.Sprintf(`[Unit]
Description=Banyan %s

[Service]
Type=simple
WorkingDirectory=%s
ExecStart=%s %s --config %s
Restart=on-failure
RestartSec=3

[Install]
WantedBy=default.target
`, role, escapeSpecifier(configDir), strconv.Quote(escapeSpecifier(executable)), role, strconv.Quote(escapeSpecifier(configPath))), nil
}

const powershellStopOnError = "$ErrorActionPreference = 'Stop'\n"

func windowsService(name, role, executable, configPath, configDir string) string {
	arguments := role + " --config " + windowsArgument(configPath)
	return powershellStopOnError + fmt.Sprintf(`$user = [Security.Principal.WindowsIdentity]::GetCurrent().Name
$action = New-ScheduledTaskAction -Execute %s -Argument %s -WorkingDirectory %s
$trigger = New-ScheduledTaskTrigger -AtLogOn -User $user
$principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive
$settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit ([TimeSpan]::Zero)
Register-ScheduledTask -TaskName %s -Action $action -Trigger $trigger -Principal $principal -Settings $settings -Force
`, powershellLiteral(executable), powershellLiteral(arguments), powershellLiteral(configDir), powershellLiteral(name))
}

func powershellLiteral(value string) string {
	quotes := strings.NewReplacer("'", "''", "‘", "‘‘", "’", "’’", "‚", "‚‚", "‛", "‛‛")
	return "'" + quotes.Replace(value) + "'"
}

// windowsArgument quotes an argv element using the Windows command-line rules.
func windowsArgument(value string) string {
	var quoted strings.Builder
	quoted.WriteByte('"')
	slashes := 0
	for _, char := range value {
		if char == '\\' {
			slashes++
			continue
		}
		if char == '"' {
			slashes = slashes*2 + 1
		}
		quoted.WriteString(strings.Repeat(`\`, slashes))
		slashes = 0
		quoted.WriteRune(char)
	}
	quoted.WriteString(strings.Repeat(`\`, slashes*2))
	quoted.WriteByte('"')
	return quoted.String()
}

func launchAgentLog(home, name string) string {
	return path.Join(filepath.ToSlash(home), "Library", "Logs", name+".log")
}

func launchAgent(name, role, executable, configPath, configDir, logPath string) string {
	escape := func(value string) string {
		var escaped strings.Builder
		_ = xml.EscapeText(&escaped, []byte(value))
		return escaped.String()
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>io.banyan.%s</string>
  <key>ProgramArguments</key>
  <array>
    <string>%s</string>
    <string>%s</string>
    <string>--config</string>
    <string>%s</string>
  </array>
  <key>WorkingDirectory</key><string>%s</string>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>StandardErrorPath</key><string>%s</string>
</dict>
</plist>
`, name, escape(executable), role, escape(configPath), escape(configDir), escape(logPath))
}

func changeService(ctx context.Context, out io.Writer, action string, opts serviceOptions, home, content string) error {
	var file, logDirectory string
	var commands [][]string
	install := action == "install"
	switch opts.targetOS {
	case "linux":
		unit := opts.name + ".service"
		file = filepath.Join(home, ".config", "systemd", "user", unit)
		if install {
			commands = [][]string{{"systemctl", "--user", "daemon-reload"}, {"systemctl", "--user", "enable", "--now", unit}}
		} else {
			commands = [][]string{{"systemctl", "--user", "disable", "--now", unit}}
		}
	case "darwin":
		file = filepath.Join(home, "Library", "LaunchAgents", "io.banyan."+opts.name+".plist")
		if install {
			logDirectory = filepath.Dir(launchAgentLog(home, opts.name))
			commands = [][]string{{"launchctl", "load", "-w", file}}
		} else {
			commands = [][]string{{"launchctl", "unload", "-w", file}}
		}
	case "windows":
		if !install {
			content = powershellStopOnError + "Unregister-ScheduledTask -TaskName " + powershellLiteral(opts.name) + " -Confirm:$false\n"
		}
		script := utf16.Encode([]rune(content))
		encoded := make([]byte, 0, 2*len(script))
		for _, word := range script {
			encoded = binary.LittleEndian.AppendUint16(encoded, word)
		}
		commands = [][]string{{"powershell.exe", "-NoProfile", "-NonInteractive", "-EncodedCommand", base64.StdEncoding.EncodeToString(encoded)}}
	}

	if install && file != "" {
		if logDirectory != "" {
			if opts.dryRun {
				if _, err := fmt.Fprintf(out, "Create directory %q\n", logDirectory); err != nil {
					return err
				}
			} else if err := os.MkdirAll(logDirectory, 0o755); err != nil {
				return err
			}
		}
		if opts.dryRun {
			if _, err := fmt.Fprintf(out, "Create directory %q\nWrite %q\n%s", filepath.Dir(file), file, content); err != nil {
				return err
			}
		} else if err := writeServiceFile(file, content); err != nil {
			return err
		}
	} else if opts.dryRun && opts.targetOS == "windows" {
		if _, err := fmt.Fprintf(out, "Task %q\n%s", `\`+opts.name, content); err != nil {
			return err
		}
	}
	for _, command := range commands {
		if err := runServiceCommand(ctx, out, opts.dryRun, command...); err != nil {
			return err
		}
	}
	if !install && file != "" {
		if opts.dryRun {
			if _, err := fmt.Fprintf(out, "Remove %q\n", file); err != nil {
				return err
			}
		} else if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if opts.targetOS == "linux" {
			return runServiceCommand(ctx, out, opts.dryRun, "systemctl", "--user", "daemon-reload")
		}
	}
	return nil
}

func writeServiceFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, os.ErrExist) {
		existing, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if string(existing) == content {
			return nil
		}
		return fmt.Errorf("service file %q already exists with different content", path)
	}
	if err != nil {
		return err
	}
	_, writeErr := io.WriteString(file, content)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

func runServiceCommand(ctx context.Context, out io.Writer, dryRun bool, args ...string) error {
	if dryRun {
		quoted := make([]string, 0, len(args))
		for _, arg := range args {
			quoted = append(quoted, strconv.Quote(arg))
		}
		_, err := fmt.Fprintln(out, "Run", strings.Join(quoted, " "))
		return err
	}
	command := exec.CommandContext(ctx, args[0], args[1:]...)
	command.Stdout, command.Stderr = out, os.Stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("%s %s: %w", args[0], strings.Join(args[1:], " "), err)
	}
	return nil
}
