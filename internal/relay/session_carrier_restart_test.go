package relay

import (
	"slices"
	"testing"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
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

func TestMysqlTransportBackfillOnlyTouchesLiveACP(t *testing.T) {
	pg, closeDB := openTestMySQL(t, requireMySQLDSN(t))
	defer closeDB()
	ctx := dbpolicytest.FixtureContext(t.Context())
	rows := []struct {
		id, agent, vendor, phase string
		serverID                 any
		tui, running, ended      bool
		want                     wire.SessionTransport
	}{
		{id: "s_live_agy", agent: "agy", vendor: "antigravity", phase: "ready", serverID: "", running: true, want: wire.SessionTransportACP},
		{id: "s_legacy_deepseek", agent: "deepseek", vendor: "deepseek-harness", phase: "ready", running: true},
		{id: "s_terminal", agent: "claude", vendor: "claude-code", phase: "ready", tui: true, running: true},
		{id: "s_ended_agy", agent: "agy", vendor: "antigravity", phase: "ended", ended: true},
		{id: "s_live_agy_null_server", agent: "agy", vendor: "antigravity", phase: "ready", running: true, want: wire.SessionTransportACP},
		{id: "s_preparing_terminal", agent: "codex", vendor: "codex", phase: "preparing"},
	}
	for _, row := range rows {
		_, err := pg.db.ExecContext(ctx, `INSERT INTO sessions
			(id, machine_id, agent, vendor, workspace, kind, tui, running, phase, server_id, transport, started_at, updated_at, ended_at)
			VALUES (?, 'm-transport-backfill', ?, ?, '/work/demo', 'agent', ?, ?, ?, ?, '', NOW(6), NOW(6), IF(?, NOW(6), NULL))`,
			row.id, row.agent, row.vendor, row.tui, row.running, row.phase, row.serverID, row.ended)
		if err != nil {
			t.Fatalf("insert %s: %v", row.id, err)
		}
	}
	const migration = "0335_session_transport_backfill.sql"
	data, err := migrationFS.ReadFile("migrations/" + migration)
	if err != nil {
		t.Fatal(err)
	}
	for pass := 1; pass <= 2; pass++ {
		for _, stmt := range splitSQLStatements(string(data)) {
			result, err := pg.execSchemaMigrationStatement(t.Context(), migration, stmt)
			if err != nil {
				t.Fatal(err)
			}
			if pass == 2 {
				if changed, err := result.RowsAffected(); err != nil || changed != 0 {
					t.Fatalf("second application changed %d rows: %v", changed, err)
				}
			}
		}
		for _, row := range rows {
			var got wire.SessionTransport
			err := pg.db.QueryRowContext(ctx, `SELECT transport FROM sessions WHERE id=?`, row.id).Scan(&got)
			if err != nil || got != row.want {
				t.Fatalf("pass %d %s transport=%q want=%q: %v", pass, row.id, got, row.want, err)
			}
		}
	}
}
