package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/logclean"
	"banyan/internal/protocol"
)

const streamCleanChildMode = "BANYAN_STREAM_CLEAN_TEST_CHILD"

func TestRunLoggedStreamMatchesArtifact(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	artifacts, err := logclean.NewArtifactStore(root)
	if err != nil {
		t.Fatal(err)
	}
	node := &Worker{
		cfg:       config.Config{WorkspaceRoot: root, MaxOutputBytes: logclean.DefaultMaxOutputBytes},
		artifacts: artifacts,
	}
	step := func(mode string) protocol.PipelineStep {
		return protocol.PipelineStep{
			Name:    mode,
			Command: executable,
			Args:    []string{"-test.run=^TestStreamCleanChild$"},
			Env:     map[string]string{streamCleanChildMode: mode},
		}
	}
	readArtifact := func(t *testing.T, id, command string) logclean.CleanResult {
		t.Helper()
		file, err := artifacts.OpenText(id)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		result, err := logclean.CleanReader(command, file, node.cfg.MaxOutputBytes)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}

	t.Run("pipeline output and timeout", func(t *testing.T) {
		wait := step("wait")
		wait.TimeoutSec = 1
		input, err := json.Marshal(protocol.PipelineRequest{
			Steps: []protocol.PipelineStep{step("compile"), step("diagnose"), wait},
		})
		if err != nil {
			t.Fatal(err)
		}
		request := protocol.JobRequest{JobID: "stream-pipeline", Kind: protocol.Pipeline, Payload: input}
		var result protocol.JobResult
		var timeout *jobTimeoutError
		if err := node.runLogged(t.Context(), request, &result); !errors.As(err, &timeout) {
			t.Fatalf("runLogged returned %v, want step timeout", err)
		}
		want := readArtifact(t, result.ArtifactID, request.Kind)
		if want.RawBytes < 256<<10 ||
			!strings.Contains(want.Summary, "[banyan] compile started") ||
			!slices.Contains(want.ErrorHighlights, "./build.go:4:2: undefined: compileTarget") ||
			!slices.Contains(want.ErrorHighlights, "error: "+timeout.Error()) {
			t.Fatalf("artifact is missing expected output, step markers, or diagnostics: %d bytes, summary %q, highlights %q",
				want.RawBytes, want.Summary, want.ErrorHighlights)
		}
		if result.RawBytes != want.RawBytes || result.Summary != want.Summary ||
			!slices.Equal(result.ErrorHighlights, want.ErrorHighlights) {
			t.Fatalf("stream result differs from the artifact:\nbytes: %d vs %d\nsummary: %q vs %q\nhighlights: %q vs %q",
				result.RawBytes, want.RawBytes, result.Summary, want.Summary, result.ErrorHighlights, want.ErrorHighlights)
		}
	})

	t.Run("stderr fallback", func(t *testing.T) {
		child := step("fallback")
		request := protocol.JobRequest{
			JobID: "stream-fallback", Kind: protocol.Command,
			Command: child.Command, Args: child.Args, Env: child.Env,
		}
		var result protocol.JobResult
		if err := node.runLogged(t.Context(), request, &result); err != nil {
			t.Fatal(err)
		}
		command := filepath.Base(request.Command) + " " + strings.Join(request.Args, " ")
		want := readArtifact(t, result.ArtifactID, command)
		if result.RawBytes != want.RawBytes || result.Summary != want.Summary || len(want.ErrorHighlights) != 0 ||
			!slices.Equal(result.ErrorHighlights, []string{"check the configuration"}) {
			t.Fatalf("unexpected stderr fallback: got %+v, artifact clean result %+v", result, want)
		}
	})
}

func TestStreamCleanChild(t *testing.T) {
	var dst io.Writer
	var output string
	switch os.Getenv(streamCleanChildMode) {
	case "compile":
		dst = os.Stdout
		output = strings.Repeat("compile package internal/worker\n\x1b[32m中文🙂\x1b[0m\n", 8000)
	case "diagnose":
		dst, output = os.Stderr, "./build.go:4:2: undefined: compileTarget\n"
	case "fallback":
		dst, output = os.Stderr, "\x1b[33mcheck the configuration\x1b[0m"
	case "wait":
		time.Sleep(time.Minute)
		t.Fatal("child was not stopped by the step timeout")
	default:
		return
	}
	if _, err := fmt.Fprint(dst, output); err != nil {
		t.Fatal(err)
	}
	os.Exit(0)
}
