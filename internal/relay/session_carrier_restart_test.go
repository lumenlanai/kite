package relay

import (
	"slices"
	"testing"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func TestMysqlACPCarrierSurvivesRelayRestart(t *testing.T) {
	const sid, machine, owner = "s_acp_carrier_restart", "m-acp-carrier-restart", "acp-carrier-owner"
	pg, closeDB := openTestMySQL(t, requireMySQLDSN(t))
	defer closeDB()
	log := zap.NewNop()
	first := NewAppWithDeps(&Config{}, log, AppDeps{Repo: NewMysqlSessionRepo(pg)})
	seedOwnedMachine(first, owner, machine, "")
	first.handleDaemonFrame(machine, mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{
		SessionID: sid, Agent: "agy", Vendor: "antigravity", Workspace: "/work/demo",
		Transport: wire.SessionTransportACP, Model: "gemini-4-neon", StartedBy: owner,
	}))
	if started, ok := first.sessions.Get(sid); !ok || !started.Running || !isACPSession(started) {
		t.Fatalf("session.started did not register a running ACP session: %+v", started)
	}

	restarted := NewAppWithDeps(&Config{}, log, AppDeps{Repo: NewMysqlSessionRepo(pg)})
	if err := restarted.sessions.Hydrate(); err != nil {
		t.Fatal(err)
	}
	if suspended, ok := restarted.sessions.Get(sid); !ok || suspended.SuspendedAt == nil || suspended.Code != "relay_restart" {
		t.Fatalf("relay restart suspension: found=%t suspended=%v code=%q", ok, suspended.SuspendedAt, suspended.Code)
	}
	seedOwnedMachine(restarted, owner, machine, "")
	hello := wire.Hello{MachineID: machine, HasRunningSessions: true, RunningSessions: []string{sid}}
	if !restarted.reconcileDaemonSessions(machine, hello, false, 0) {
		t.Fatal("daemon hello reconciliation failed")
	}
	resumed, ok := restarted.sessions.Get(sid)
	if !ok || !resumed.Running || resumed.SuspendedAt != nil {
		t.Fatalf("daemon hello did not resume the session: found=%t running=%t suspended=%v", ok, resumed.Running, resumed.SuspendedAt)
	}
	if !isACPSession(resumed) || !acceptsDelivery(resumed) {
		t.Fatalf("resumed session transport=%q acceptsDelivery=%t", resumed.Transport, acceptsDelivery(resumed))
	}
	snapshot := restarted.buildWebFleetSnapshotFor(owner)
	index := slices.IndexFunc(snapshot.Sessions, func(session Session) bool { return session.ID == sid })
	if index < 0 || snapshot.Sessions[index].Transport != wire.SessionTransportACP {
		t.Fatalf("web fleet snapshot lacks the ACP session: %+v", snapshot.Sessions)
	}
}
