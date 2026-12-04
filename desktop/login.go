package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"os"
	"strings"
	"unicode/utf8"

	"banyan/desktop/internal/host"
)

func loginFileSetter(configPath string, locate func() (string, error), render func(string, string) ([]byte, error)) func(bool) error {
	return func(enable bool) error {
		path, err := locate()
		if err != nil {
			return err
		}
		if !enable {
			return host.SaveLoginEntry(path, nil)
		}
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		data, err := render(exe, configPath)
		if err != nil {
			return err
		}
		return host.SaveLoginEntry(path, data)
	}
}

func launchAgentContents(exe, configPath string) ([]byte, error) {
	var out bytes.Buffer
	out.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>io.banyan.desktop</string>
  <key>ProgramArguments</key>
  <array>
`)
	for _, arg := range []string{exe, "--login", "--config", configPath} {
		if !utf8.ValidString(arg) || strings.ContainsFunc(arg, func(r rune) bool {
			return r < ' ' && r != '\t' && r != '\n' && r != '\r' || r == '\uFFFE' || r == '\uFFFF'
		}) {
			return nil, errors.New("登录项路径含有 XML 不支持的字符")
		}
		out.WriteString("    <string>")
		if err := xml.EscapeText(&out, []byte(arg)); err != nil {
			return nil, err
		}
		out.WriteString("</string>\n")
	}
	out.WriteString("  </array>\n  <key>RunAtLoad</key>\n  <true/>\n</dict>\n</plist>\n")
	return out.Bytes(), nil
}

var (
	execQuoting   = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`", "%", "%%")
	entryEscaping = strings.NewReplacer(`\`, `\\`, "\t", `\t`, "\r", `\r`, "\n", `\n`)
)

func desktopEntryContents(exe, configPath string) ([]byte, error) {
	if strings.Contains(exe, "=") {
		return nil, errors.New("登录项的可执行文件路径不能包含等号")
	}
	args := []string{exe, "--login", "--config", configPath}
	for i, arg := range args {
		if !utf8.ValidString(arg) || strings.ContainsRune(arg, 0) {
			return nil, errors.New("登录项路径含有无效字符")
		}
		args[i] = `"` + execQuoting.Replace(arg) + `"`
	}
	return []byte("[Desktop Entry]\nType=Application\nName=Banyan\nTerminal=false\nExec=" +
		entryEscaping.Replace(strings.Join(args, " ")) + "\n"), nil
}
