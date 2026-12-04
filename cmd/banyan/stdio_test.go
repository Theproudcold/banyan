package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/protocol"
	"banyan/internal/transport"
)

func TestWorkerStdioCLI(t *testing.T) {
	cfg := config.Defaults()
	cfg.NodeID, cfg.Role, cfg.HeartbeatIntervalMS = "stdio-cli", protocol.Server, 50
	cfg.HubURL, cfg.Token = "", ""
	cfg.DataDir, cfg.WorkspaceRoot = t.TempDir(), t.TempDir()
	path := filepath.Join(t.TempDir(), "stdio.json")
	if err := cfg.SaveNew(path); err != nil {
		t.Fatal(err)
	}
	args := []string{"worker", "--stdio", "--config", path}

	for _, cancelBeforeAck := range []bool{false, true} {
		name := "EOF after registration"
		if cancelBeforeAck {
			name = "cancel while waiting for registration acknowledgement"
		}
		t.Run(name, func(t *testing.T) {
			cmd := cliProcess(t, args)
			if cancelBeforeAck {
				cmd.Env = append(cmd.Env, "AUDIT_CLI_CANCEL=1")
			}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			in, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			}()

			reader := bufio.NewReader(out)
			preamble, err := reader.ReadString('\n')
			if err != nil || preamble != transport.StdioMagic+"\n" {
				t.Fatalf("stdout preamble = %q, err = %v", preamble, err)
			}
			conn, err := transport.NewStdioServerConn(io.MultiReader(strings.NewReader(preamble), reader), in,
				func() error { return errors.Join(in.Close(), out.Close()) })
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
			registration := readStdioCLIFrame(t, conn)
			if registration.Type != protocol.Register || registration.NodeID != cfg.NodeID {
				t.Fatalf("unexpected registration: %+v", registration)
			}
			if !cancelBeforeAck {
				ack, err := protocol.NewEnvelope(protocol.RegisterAck, "", cfg.NodeID, protocol.PauseState{})
				if err != nil {
					t.Fatal(err)
				}
				data, err := json.Marshal(ack)
				if err != nil {
					t.Fatal(err)
				}
				if err := conn.WriteText(data); err != nil {
					t.Fatal(err)
				}
				for {
					if readStdioCLIFrame(t, conn).Type == protocol.Heartbeat {
						break
					}
				}
				if err := in.Close(); err != nil {
					t.Fatal(err)
				}
			}
			for {
				_, err := conn.ReadText()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("worker stdout failed to close with EOF: %v", err)
				}
			}
			if err := cmd.Wait(); err != nil {
				t.Fatalf("worker exited with %v, stderr = %q", err, &stderr)
			}
			if !cancelBeforeAck && !strings.Contains(stderr.String(), `registered node "stdio-cli"`) {
				t.Fatalf("registration log missing from stderr: %q", &stderr)
			}
		})
	}

	cfg.NodeID = ""
	invalid := filepath.Join(t.TempDir(), "invalid.json")
	if err := cfg.SaveNew(invalid); err != nil {
		t.Fatal(err)
	}
	cmd := cliProcess(t, []string{"worker", "--stdio", "--config", invalid})
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || len(out) != 0 || !strings.Contains(stderr.String(), "worker node ID is required") {
		t.Fatalf("invalid stdio startup exit = %v, stdout = %q, stderr = %q", err, out, &stderr)
	}
}

func readStdioCLIFrame(t *testing.T, conn transport.Conn) protocol.Envelope {
	t.Helper()
	var frame protocol.Envelope
	data, err := conn.ReadText()
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &frame); err != nil {
		t.Fatalf("non-protocol data on stdout: %q (%v)", data, err)
	}
	return frame
}
