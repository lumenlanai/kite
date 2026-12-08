package relay

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// seedOwnedMachineScoped 同 seedOwnedMachine，但可指定 token scope。
func seedOwnedMachineScoped(app *App, owner, machineID string, scope MachineScope) *wsConn {
	app.authn.Issue(machineID, scope)
	app.authn.BindOwner(machineID, owner)
	app.registry.Connect(machineID, "host-"+machineID, "/home/u/work",
		[]AgentInfo{{Name: "claude", Installed: true, State: AgentIdle}}, scope)
	dc := fakeDaemonConn()
	if prev := app.hub.addDaemon(machineID, dc); prev != nil {
		prev.close()
	}
	return dc
}

func TestOpenDeviceShellUsesMemberAccess(t *testing.T) {
	a := newTestApp()
	const machine, sessionID = "denied", "device-shell"
	daemon := seedOwnedMachineScoped(a, "alice", machine, MachineScope{Agents: []string{"claude"}})
	bob := agentCredential{ID: "bob-agent", Owner: "bob", Scopes: []string{"sessions.write"}}
	raw := json.RawMessage(`{"machine":"denied"}`)
	if _, err := a.agentToolCall(context.Background(), bob, sessiontools.OpenDeviceShell, raw); err == nil || err.Error() != "not_found" {
		t.Fatalf("foreign device: %v", err)
	}
	alice := agentCredential{ID: "alice-agent", Owner: "alice", Scopes: []string{"sessions.write"}}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan struct {
		value any
		err   error
	}, 1)
	go func() {
		value, err := a.agentToolCall(ctx, alice, sessiontools.OpenDeviceShell, raw)
		done <- struct {
			value any
			err   error
		}{value, err}
	}()
	select {
	case outbound := <-daemon.send:
		var start wire.SessionStart
		if outbound.json.Type != wire.TypeSessionStart || outbound.json.Decode(&start) != nil ||
			start.StartedBy != "alice" || start.Kind != wire.SessionKindShell || start.RequestID == "" {
			t.Fatalf("unexpected daemon request: %+v", start)
		}
		a.handleDaemonFrame(machine, mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{
			SessionID: sessionID, StartedBy: "alice", RequestID: start.RequestID, Kind: wire.SessionKindShell, Workspace: start.Workspace, TUI: true,
		}))
	case result := <-done:
		t.Fatalf("tool finished before dispatch: %+v", result)
	case <-ctx.Done():
		t.Fatal("missing terminal start")
	}
	select {
	case result := <-done:
		row, _ := result.value.(map[string]any)
		if result.err != nil || row["sessionId"] != sessionID || row["machineName"] != "host-"+machine {
			t.Fatalf("unexpected shell result: %+v", result)
		}
	case <-ctx.Done():
		t.Fatal("missing terminal start result")
	}
	s, ok := a.sessions.Get(sessionID)
	if !ok || s.Target == nil || s.Target.Kind != "device" || s.Title != "host-"+machine {
		t.Fatalf("missing device target: %+v", s)
	}
	if allowed, err := a.sessionWithinEffectiveScope("alice", s); err != nil || !allowed {
		t.Fatalf("owner shell rejected by effective scope: allowed=%v err=%v", allowed, err)
	}
	if err := a.shares.SaveGrant(ctx, ShareGrant{
		ID: "device-terminal-share", MachineID: machine, SharerAccount: "alice", GranteeAccount: "bob", Status: ShareStatusActive,
		Scope: MachineScope{Agents: []string{wire.ScopeAgentShell}},
	}); err != nil {
		t.Fatal(err)
	}
	if a.sessionAccessibleTo("bob", sessionID) || a.activeSessionExecutionAllowed("bob", sessionID, "term.input") {
		t.Fatal("shared access exposed the owner's terminal session")
	}
	for _, method := range []string{sessiontools.Screen, sessiontools.Input} {
		args := json.RawMessage(`{"sessionId":"device-shell"}`)
		if method == sessiontools.Input {
			args = json.RawMessage(`{"sessionId":"device-shell","text":"terminal text","idempotencyKey":"device-shell-input"}`)
		}
		caller := alice
		caller.Scopes = []string{"sessions.write", "machines.read"}
		if _, err := a.agentToolCall(ctx, caller, method, args); err == nil || err.Error() != "shell_requires_user" {
			t.Fatalf("%s: %v", method, err)
		}
	}
}
