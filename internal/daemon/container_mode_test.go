package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/daemon/adapter"
	"github.com/lumenlanai/kite/wire"
)

func TestContainerModeRefusesShell(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SHELL", "/bin/sh")
	conf := filepath.Join(t.TempDir(), "daemon.env")
	if err := os.WriteFile(conf, nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KITE_DAEMON_CONF_FILE", conf)
	workdir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("KITE_DAEMON_BUILD_CACHE_DIR", filepath.Join(workdir, ".test-build-cache"))
	t.Setenv("KITE_DAEMON_RELAY_URL", "ws://127.0.0.1")
	t.Setenv("KITE_DAEMON_CONTAINER", "0")
	t.Setenv("KITE_DAEMON_ALLOW_SHELL", "")
	if err := os.Unsetenv("KITE_DAEMON_ALLOW_SHELL"); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(false)
	if err != nil || !cfg.AllowShell {
		t.Fatalf("ordinary terminal should default to available: config=%v err=%v", cfg, err)
	}
	t.Setenv("KITE_DAEMON_ALLOW_SHELL", "0")
	cfg, err = loadConfig(false)
	if err != nil || cfg.AllowShell {
		t.Fatalf("local hard-off should disable the terminal: config=%v err=%v", cfg, err)
	}
	cfg.BuildCacheDir = t.TempDir()
	var frame wire.Frame
	sup := NewProcSupervisor(t.Context(), cfg, func(f wire.Frame) { frame = f }, nil, zap.NewNop())
	defer sup.CloseAll()
	var denied wire.SessionError
	if id, err := sup.startShell(wire.SessionStart{RequestID: "local-off"}); err == nil || id != "" ||
		frame.Type != wire.TypeSessionError || frame.Decode(&denied) != nil || denied.Code != "shell_disabled" {
		t.Fatalf("local terminal start: id=%q err=%v rejection=%+v", id, err, denied)
	}
	link := &RelayLink{cfg: cfg, log: zap.NewNop(), ctx: t.Context()}
	if response := link.runRemoteExec(wire.RemoteExecRequest{ReqID: "local-off", Command: "must not execute"}); response.Error != "shell_disabled" {
		t.Fatalf("local hard-off accepted remote command: %+v", response)
	}
	t.Cleanup(func() { containerImageAgents.Store(false) })
	for _, agent := range []string{"deepseek-harness", "opencode"} {
		t.Run(agent, func(t *testing.T) {
			cfg := &Config{ContainerMode: true, Agents: []string{agent}, AllowShell: true, Workspace: t.TempDir()}
			if err := configureContainerMode(cfg); err != nil {
				t.Fatal(err)
			}
			if agent == "deepseek-harness" {
				info := wire.AgentInfo{Name: "deepseek", Vendor: agent, Installed: true}
				applyManagedInstallState(&info)
				if info.InstallState != "" || info.SelfInstall {
					t.Fatalf("container DeepSeek reported managed installation: %+v", info)
				}
			}
			if cfg.AllowShell || cfg.Workspace != "/workspace" {
				t.Fatalf("container configuration=%+v", cfg)
			}
			// Exercise the admission invariant even if a caller supplies an inconsistent shell flag.
			cfg.AllowShell = true
			var frame wire.Frame
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			sup := NewProcSupervisor(ctx, cfg, adapter.Emit(func(f wire.Frame) { frame = f }), nil, zap.NewNop())
			defer sup.CloseAll()
			id, err := sup.startAgentAt(wire.SessionStart{RequestID: "container-shell", Kind: wire.SessionKindShell, Agent: agent, Workspace: t.TempDir()}, time.Now())
			if err == nil || err.Error() != "shell_disabled" || id != "" {
				t.Fatalf("shell started: %q %v", id, err)
			}
			if frame.Type != wire.TypeSessionError {
				t.Fatalf("missing rejected-start event: %+v", frame)
			}
			cmd, err := containerSessionStart(cfg, wire.SessionStart{Agent: agent, Workspace: "/outside"})
			if err != nil || cmd.Workspace != "/workspace" {
				t.Fatalf("workspace=%+v %v", cmd, err)
			}
			if _, err := containerSessionStart(cfg, wire.SessionStart{Agent: "codex"}); err == nil {
				t.Fatal("other agent admitted")
			}
			link := &RelayLink{cfg: cfg, log: zap.NewNop(), ctx: ctx}
			response := link.runRemoteExec(wire.RemoteExecRequest{ReqID: "container-command", Command: "must not execute"})
			if response.Error != "shell_disabled" || response.Status != wire.RemoteStatusError {
				t.Fatalf("remote command admitted: %+v", response)
			}
			agentResponse := link.runRemoteAgent(wire.RemoteAgentRequest{ReqID: "container-agent", Agent: agent, Prompt: "must not execute"})
			if agentResponse.Error != "shell_disabled" {
				t.Fatalf("interactive container accepted remote agent: %+v", agentResponse)
			}

		})
	}
	runConfig := &Config{ContainerMode: true, ContainerPurpose: "run", Agents: []string{"deepseek-harness"}}
	if err := configureContainerMode(runConfig); err != nil {
		t.Fatal(err)
	}
	headless, err := containerHeadlessRequest(runConfig, wire.RemoteAgentRequest{Agent: "deepseek-harness", Workdir: "/outside"})
	if err != nil || headless.Workdir != "/workspace" {
		t.Fatalf("hosted execution workspace: %+v %v", headless, err)
	}
	if _, err := containerHeadlessRequest(runConfig, wire.RemoteAgentRequest{Agent: "opencode"}); err == nil {
		t.Fatal("hosted container admitted other vendor")
	}

	for _, row := range []struct {
		container bool
		seconds   int64
		want      string
	}{{true, 7200, "unsupported context policy"}, {true, 7201, "maxRuntimeSeconds out of range"}, {false, 3600, "unsupported context policy"}, {false, 3601, "maxRuntimeSeconds out of range"}} {
		cfg := &Config{ContainerMode: row.container, ContainerPurpose: "run", Agents: []string{"deepseek-harness"}}
		link := &RelayLink{cfg: cfg, ctx: context.Background(), log: zap.NewNop()}
		response := link.runRemoteAgent(wire.RemoteAgentRequest{Agent: "deepseek-harness", Prompt: "boundary probe", MaxRuntimeSeconds: row.seconds, ContextPolicy: "boundary-probe"})
		if response.Error != row.want {
			t.Fatalf("runtime admission %v/%d: %s", row.container, row.seconds, response.Error)
		}
	}
	if _, err := containerSessionStart(&Config{ContainerMode: true, ContainerID: "dc_a", Agents: []string{"opencode"}}, wire.SessionStart{ContainerID: "dc_b", Agent: "opencode"}); err == nil {
		t.Fatal("another container's session admitted")
	}

	ordinary := &Config{Workspace: "/normal", AllowShell: true}
	original := wire.SessionStart{Kind: wire.SessionKindShell, Workspace: "/normal"}
	if got, err := containerSessionStart(ordinary, original); err != nil || got.Workspace != original.Workspace || got.Kind != original.Kind {
		t.Fatalf("ordinary machine changed: %+v %v", got, err)
	}
	for _, agents := range [][]string{nil, {"codex"}, {"deepseek-harness", "opencode"}} {
		if err := configureContainerMode(&Config{ContainerMode: true, Agents: agents}); err == nil {
			t.Fatalf("invalid container agents admitted: %v", agents)
		}
	}
}
