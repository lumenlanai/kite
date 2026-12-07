package daemon

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/ext/daemonext"
)

func TestHeadlessPhaseShape(t *testing.T) {
	for _, sample := range []struct {
		vendor string
		lines  []string
	}{
		{"codex", []string{
			`{"type":"thread.started","thread_id":"sample"}`,
			`{"type":"turn.started"}`,
			`{"type":"item.started","item":{"type":"file_change","changes":[]}}`,
			`{"type":"item.completed","item":{"type":"file_change","changes":[]}}`,
		}},
		{"claude-code", []string{
			`{"type":"system","subtype":"init"}`,
			`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Write"}]}}`,
			`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit"}]}}`,
			`{"type":"result","subtype":"success"}`,
		}},
	} {
		t.Run(sample.vendor, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "stream")
			script := "#!/bin/sh\ncat <<'STREAM_OUTPUT'\n" + strings.Join(sample.lines, "\n") + "\nSTREAM_OUTPUT\n"
			if runtime.GOOS == "windows" {
				bin += ".cmd"
				script = "@echo off\r\necho " + strings.Join(sample.lines, "\r\necho ") + "\r\n"
			}
			if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			host := daemonPluginHost{l: &RelayLink{cfg: &Config{
				AgentBins: map[string]AgentSpec{sample.vendor: {Bin: bin}},
			}}}
			var phases, lines []string
			if !host.RunHeadless(t.Context(), daemonext.HeadlessCall{
				Vendor: sample.vendor, Prompt: "fixture prompt", Dir: dir, Timeout: 5 * time.Second,
				OnLine:  func(line string) { lines = append(lines, line) },
				OnPhase: func(phase string) { phases = append(phases, phase) },
			}) {
				t.Fatal("headless fixture did not run")
			}
			if !slices.Equal(phases, []string{"thinking", "writing"}) {
				t.Errorf("phases = %v, want [thinking writing]", phases)
			}
			if !slices.Equal(lines, sample.lines) {
				t.Errorf("raw stream = %q, want %q", lines, sample.lines)
			}
		})
	}
}
