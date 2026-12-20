package relay

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"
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
	if !restarted.reconcileDaemonSessions(machine, hello, restarted.helloStartingFor(machine, hello), false, 0) {
		t.Fatal("daemon hello reconciliation failed")
	}
	resumed, ok := restarted.sessions.Get(sid)
	if !ok || !resumed.Running || resumed.SuspendedAt != nil {
		t.Fatalf("daemon hello did not resume the session: found=%t running=%t suspended=%v", ok, resumed.Running, resumed.SuspendedAt)
	}
	if !isACPSession(resumed) || !acceptsDelivery(resumed) {
		t.Fatalf("resumed session transport=%q acceptsDelivery=%t", resumed.Transport, acceptsDelivery(resumed))
	}
	snapshot := restarted.buildFleetSnapshotForKeeping(nil, owner, fleetSnapshotRecentEnded, false)
	index := slices.IndexFunc(snapshot.Sessions, func(session Session) bool { return session.ID == sid })
	if index < 0 || snapshot.Sessions[index].Transport != wire.SessionTransportACP {
		t.Fatalf("web fleet snapshot lacks the ACP session: %+v", snapshot.Sessions)
	}
}

func TestUpdateHoldSurvivesRelayRestart(t *testing.T) {
	e, hello, advance := newUpdateWindowEnv(t)
	a := e.app
	ctx := context.Background()
	db, err := OpenMySQL(ctx, requireMySQLDSN(t), zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := NewMysqlSessionRepo(db)
	// Use a unique session because the relay package shares the MySQL fixture.
	sid := "window-reconnect-" + uuid.NewString()
	seedTUISession(t, a, windowMachine, sid, "claude-code")
	e.sid = sid
	s, _ := a.sessions.Get(sid)
	if err := repo.SaveSession(s); err != nil {
		t.Fatal(err)
	}
	defer func() {
		a.stagedSessionRemoved(sid)
		_, _ = db.db.ExecContext(ctx, "DELETE FROM session_deliveries WHERE session_id=?", sid)
		_ = repo.DeleteSession(sid)
	}()
	a.staged = newStagedStore(db.db)
	a.sessions.repo = repo
	advance(a.updatePolicy.WindowAfter)
	dispatchUpgradeAfterHello(a, windowMachine, hello)
	stageForUpdate(t, e, "restart")
	e.noDelivery("restart")

	restarted := newTestApp()
	restarted.sessions = NewSessionStore(200, NewMysqlSessionRepo(db))
	if err := restarted.sessions.Hydrate(); err != nil {
		t.Fatal(err)
	}
	restarted.staged = newStagedStore(db.db)
	restarted.deliveries = newSessionDeliveryStore(db.db)
	seedOwnedMachine(restarted, windowOwner, windowMachine, "")
	hello.RunningSessions, hello.HasRunningSessions = []string{sid}, true
	if !restarted.reconcileDaemonSessions(windowMachine, hello, restarted.helloStartingFor(windowMachine, hello), false, 0) {
		t.Fatal("daemon hello failed to reconcile")
	}
	sent, err := restarted.deliveries.lookup(ctx, windowOwner, sid, "restart")
	if err != nil || sent.State == "failed" {
		t.Fatalf("relay reconnect must release the persisted update queue: delivery=%+v err=%v", sent, err)
	}
	if !restarted.reconcileDaemonSessions(windowMachine, hello, restarted.helloStartingFor(windowMachine, hello), false, 0) {
		t.Fatal("replayed hello failed to reconcile")
	}
	list, err := restarted.staged.snapshot(ctx, sid)
	if err != nil || len(list.Items) != 0 || list.UpdateHold != "" || len(list.Sent) != 1 {
		t.Fatalf("duplicate hello changed recovered queue: %+v err=%v", list, err)
	}
}
