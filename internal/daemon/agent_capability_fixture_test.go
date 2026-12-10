package daemon

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

const daemonAgentFixture = "../../web/src/test/fixtures/agentInfos.daemon.json"

var updateDaemonAgentFixture = flag.Bool("update", false, "update the daemon agent capability fixture")

func TestAgentCapabilityFixture(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("fixture records Linux CLI discovery")
	}
	dir := t.TempDir()
	for bin, version := range map[string]string{"claude": "2.1.318 (Claude Code)", "codex": "codex-cli 0.168.0", "opencode": "2.2.6", "qwen": "0.16.2"} {
		if err := os.WriteFile(filepath.Join(dir, bin), []byte("#!/bin/sh\nprintf '%s\\n' '"+version+"'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	t.Setenv("KITE_DAEMON_AGENTS_DIR", filepath.Join(dir, "managed"))
	rows := ProbeAgents(context.Background(), []string{"claude", "codex", "opencode", "qwen-code", "deepseek"}, probeOneAgent)
	for i := range rows {
		if rows[i].Name == "deepseek" && !rows[i].Installed {
			continue
		}
		if !rows[i].Installed || rows[i].Conversation == nil {
			t.Fatalf("failed to probe fixture agent %s: %+v", rows[i].Name, rows[i])
		}
		rows[i].Path = "/fixture/bin/" + filepath.Base(rows[i].Path)
		if rows[i].Diagnostic != nil {
			rows[i].Diagnostic.DurationMS = 0
		}
	}
	payload, err := json.MarshalIndent(rows, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	payload = append(payload, '\n')
	if *updateDaemonAgentFixture {
		if err := os.WriteFile(daemonAgentFixture, payload, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(daemonAgentFixture)
	if err != nil || !bytes.Equal(want, payload) {
		encoded := base64.StdEncoding.EncodeToString(payload)
		for i := 0; i < len(encoded); i += 1000 {
			t.Logf("CAP_DAEMON_FIXTURE %d %s", i, encoded[i:min(i+1000, len(encoded))])
		}
		t.Fatal("daemon fixture differs from actual discovery")
	}
}

func daemonCapabilityRows(t *testing.T) []wire.AgentInfo {
	t.Helper()
	raw, err := os.ReadFile(daemonAgentFixture)
	var rows []wire.AgentInfo
	if err != nil || json.Unmarshal(raw, &rows) != nil {
		t.Fatalf("could not read daemon fixture: %v", err)
	}
	return rows
}
