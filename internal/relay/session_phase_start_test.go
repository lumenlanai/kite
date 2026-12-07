package relay

import (
	"testing"

	"github.com/lumenlanai/kite/wire"
)

const phaseTestSID = "s_00000000-0000-4000-8000-0000000000a1"

// startNonLegacySession reaches a non-legacy lifecycle the way production does: the agent
// reports runIdEcho, the relay prepares the session as non-legacy, then session.started arrives.
func startNonLegacySession(t *testing.T, a *App, machineID, sid string) Session {
	t.Helper()
	a.registry.Connect(machineID, "host-"+machineID, "~/work", []AgentInfo{{Name: "deepseek", Installed: true, State: AgentIdle, RunIDEcho: true}}, MachineScope{})
	a.registry.SetDaemonVersion(machineID, startRunIDEchoDaemon, "")
	start := wire.SessionStart{RequestedSessionID: sid, MachineID: machineID, Agent: "deepseek", StartedBy: "u"}
	prepared, _, err := a.sessions.prepareSession(start, !a.agentEchoesRunID(machineID, start.Agent))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.sessions.Start(wire.SessionStarted{SessionID: sid, MachineID: machineID, Agent: "deepseek"}); err != nil {
		t.Fatal(err)
	}
	s, ok := a.sessions.Get(sid)
	if !ok || s.PhaseLegacy || s.RunID != prepared.RunID {
		t.Fatalf("session must be non-legacy with the prepared run: %+v", s)
	}
	return s
}
