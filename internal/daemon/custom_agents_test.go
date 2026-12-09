package daemon

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func TestCustomAgentSetValidates(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	store := &customAgentStore{path: filepath.Join(t.TempDir(), "custom-agents.json")}
	upsert := wire.CustomAgentSet{RequestID: "upsert", Op: "upsert",
		Agent: wire.CustomAgent{Display: "Local assistant", Argv: []string{bin, "one argument", ""}}}
	probe := upsert
	probe.ValidateOnly = true
	if got := store.handleCustomAgentSet(probe); !got.OK || got.Rev != 0 || got.ID != "" {
		t.Fatalf("validation of new agent = %#v", got)
	}
	if _, err := os.Stat(store.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("preflight created a file or could not check it: %v", err)
	}
	first := store.handleCustomAgentSet(upsert)
	if !first.OK || !wire.ValidCustomAgentID(first.ID) || first.Rev != 1 {
		t.Fatalf("create = %#v", first)
	}
	before, err := os.ReadFile(store.path)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.Stat(store.path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && file.Mode().Perm() != 0o600 {
		t.Fatalf("agent file mode = %o", file.Mode().Perm())
	}
	store = &customAgentStore{path: store.path}
	if replay := store.handleCustomAgentSet(upsert); replay != first {
		t.Fatalf("replay after restart = %#v, want %#v", replay, first)
	}
	upsert.Agent.Display = "Different"
	if got := store.handleCustomAgentSet(upsert); got.Code != "idempotency_conflict" {
		t.Fatalf("changed replay = %#v", got)
	}
	probe.ExpectedRev, probe.Agent.ID = 1, first.ID
	probe.Agent.Display = "Updated"
	if got := store.handleCustomAgentSet(probe); !got.OK || got.Rev != 1 || got.ID != first.ID {
		t.Fatalf("validation of update = %#v", got)
	}
	after, err := os.ReadFile(store.path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("validation changed stored bytes: %v", err)
	}
	for _, tc := range []struct {
		name string
		want string
		argv []string
	}{
		{"", "custom_agent_invalid", []string{bin}},
		{"Local assistant", "custom_agent_name_taken", []string{bin}},
		{"Codex", "custom_agent_name_taken", []string{bin}},
		{"Another assistant", "custom_agent_bin_not_found", []string{filepath.Join(t.TempDir(), "absent")}},
	} {
		got := store.handleCustomAgentSet(wire.CustomAgentSet{RequestID: "bad", Op: "upsert", ExpectedRev: 1,
			ValidateOnly: true, Agent: wire.CustomAgent{Display: tc.name, Argv: tc.argv}})
		if got.OK || got.Code != tc.want || got.Rev != 1 {
			t.Errorf("validate %q = %#v, want %s at rev 1", tc.name, got, tc.want)
		}
	}
	for rev := int64(1); rev < wire.CustomAgentLimit; rev++ {
		name := fmt.Sprintf("Local assistant %d", rev)
		got := store.handleCustomAgentSet(wire.CustomAgentSet{RequestID: name, Op: "upsert", ExpectedRev: rev,
			Agent: wire.CustomAgent{Display: name, Argv: []string{bin}}})
		if !got.OK || got.Rev != rev+1 {
			t.Fatalf("fill roster at rev %d = %#v", rev, got)
		}
	}
	overflow := wire.CustomAgentSet{RequestID: "overflow", Op: "upsert", ExpectedRev: wire.CustomAgentLimit,
		Agent: wire.CustomAgent{Display: "Overflow", Argv: []string{bin}}}
	if got := store.handleCustomAgentSet(overflow); got.OK || got.Code != "custom_agent_limit" {
		t.Fatalf("overflow = %#v", got)
	}
	remove := wire.CustomAgentSet{RequestID: "remove", Op: "remove", ExpectedRev: wire.CustomAgentLimit - 1,
		Agent: wire.CustomAgent{ID: first.ID}}
	if got := store.handleCustomAgentSet(remove); got.OK || got.Code != "rev_conflict" {
		t.Fatalf("remove at stale rev = %#v", got)
	}
	remove.ExpectedRev++
	remove.ValidateOnly = true
	if got := store.handleCustomAgentSet(remove); !got.OK || got.Rev != wire.CustomAgentLimit {
		t.Fatalf("validate removal = %#v", got)
	}
	remove.ValidateOnly = false
	if got := store.handleCustomAgentSet(remove); !got.OK || got.Rev != wire.CustomAgentLimit+1 || got.ID != first.ID {
		t.Fatalf("remove = %#v", got)
	}
}

func TestCustomAgentRowInjectsNothing(t *testing.T) {
	const marker = "custom-agent-fixture:"
	if i := slices.Index(os.Args, "--"); i >= 0 {
		envKeys := []string{}
		for _, entry := range os.Environ() {
			key, _, _ := strings.Cut(entry, "=")
			if strings.HasPrefix(key, "LUMENLAN_") || strings.HasPrefix(key, "MCP_") || strings.Contains(key, "HOOK") {
				envKeys = append(envKeys, key)
			}
		}
		b, err := json.Marshal([][]string{os.Args[i+1:], envKeys})
		if err != nil {
			t.Fatal(err)
		}
		fmt.Println(marker + string(b))
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	dir := t.TempDir()
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.conf"))
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "LUMENLAN_") || strings.HasPrefix(key, "MCP_") || strings.Contains(key, "HOOK") {
			old, existed := os.LookupEnv(key)
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if existed {
					if err := os.Setenv(key, old); err != nil {
						t.Error(err)
					}
				}
			})
		}
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"with spaces", "`literal`", "last"}
	argv := append([]string{bin, "-test.run=^TestCustomAgentRowInjectsNothing$", "--"}, want...)
	store := &customAgentStore{path: customAgentsPath()}
	create := store.handleCustomAgentSet(wire.CustomAgentSet{RequestID: "new", Op: "upsert",
		Agent: wire.CustomAgent{Display: "Fixture", Argv: argv}})
	if !create.OK {
		t.Fatal(create.Code)
	}
	output := make(chan []byte, 32)
	supervisor := NewProcSupervisor(t.Context(), &Config{Workspace: dir, AllowShell: true}, func(f wire.Frame) {
		if f.Type != wire.TypeTermOutput {
			return
		}
		var out wire.TermOutput
		if f.Decode(&out) != nil {
			return
		}
		b, _ := base64.StdEncoding.DecodeString(out.DataB64)
		output <- b
	}, nil, zap.NewNop())
	supervisor.SetMCPEndpoint(filepath.Join(dir, "mcp.sock"), bin)
	supervisor.SetDaemonExecutable(bin)
	t.Cleanup(supervisor.CloseAll)
	sid, err := supervisor.StartAgent(wire.SessionStart{Agent: "custom:" + create.ID, Workspace: dir,
		AppEnv: map[string]string{"LUMENLAN_KITE_TEST": "fixture"}, EphemeralEnv: map[string]string{"MCP_KITE_TEST": "fixture"}})
	if err != nil {
		t.Fatal(err)
	}
	var screen strings.Builder
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		select {
		case b := <-output:
			screen.Write(b)
			_, rest, ok := strings.Cut(screen.String(), marker)
			line, _, complete := strings.Cut(rest, "\n")
			if !ok || !complete {
				continue
			}
			var got [][]string
			if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &got); err != nil ||
				len(got) != 2 || !slices.Equal(got[0], want) || len(got[1]) != 0 {
				t.Fatalf("custom child argv and selected env names = %s, decode error = %v", line, err)
			}
			if _, ok := loadBaselineMeta(supervisor.baselineDir(sid)); !ok {
				t.Fatal("terminal session did not capture its worktree baseline")
			}
			return
		case <-timer.C:
			t.Fatalf("custom child output missing: %q", screen.String())
		}
	}
}
