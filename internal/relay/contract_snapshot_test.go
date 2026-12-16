package relay

import (
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/relay/relaytest/testfixture"
	"github.com/lumenlanai/kite/relay/schedule"
)

var writeSnapshot = relaytest.WriteSnapshot

func TestFrameHandlerSnapshot(t *testing.T) {
	entries := map[string]string{"handleDaemonFrame": "daemon_up", "handleDaemonConnectionFrame": "daemon_up", "handleWebCommandCtx": "web_down", "handleAdminWebFrame": "web_down"}
	writeSnapshot(t, "../../contracts/relay-core-frame-handlers.json", "UPDATE_FRAME_HANDLERS", relaytest.SnapshotFrameRows(t, ".", entries, nil))
}

func TestLoopRegistrySnapshot(t *testing.T) {
	loopRegistry.Lock()
	items := slices.Clone(loopRegistry.items)
	loopRegistry.Unlock()
	snapshot := testfixture.LoopSnapshot{Items: make([]testfixture.LoopRow, 0, len(items))}
	for _, item := range items {
		snapshot.Items = append(snapshot.Items, testfixture.LoopRow{Lane: item.lane, Name: item.name, Phase: string(item.phase)})
	}
	testfixture.SortLoops(snapshot.Items)
	testfixture.CheckStartedLoops(t, ".", "relay", &snapshot)
	type scheduledLoop struct {
		Name          string         `json:"name"`
		Every         time.Duration  `json:"every"`
		Scope         schedule.Scope `json:"scope"`
		FixedInterval bool           `json:"fixedInterval"`
	}
	app := newTestApp()
	app.cfg.SessionArchiveEnable = true
	app.db = &MySQLStore{db: new(sql.DB)}
	app.archiveStore = &localArchiveStore{base: t.TempDir()}
	got := make([]scheduledLoop, 0, 3)
	for _, spec := range newRelaySchedule(app, nil).Snapshot() {
		if spec.Name == "gr.bots.tick" || spec.Name == "conv.archive" || spec.Name == "conv.prune" {
			got = append(got, scheduledLoop{spec.Name, spec.Every, spec.Scope, spec.FixedInterval})
		}
	}
	want := []scheduledLoop{
		{"conv.archive", time.Minute, schedule.Global, true},
		{"conv.prune", 10 * time.Minute, schedule.Global, true},
		{"gr.bots.tick", 15 * time.Second, schedule.Global, true},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("automation schedule = %+v, want %+v", got, want)
	}
	writeSnapshot(t, "../../contracts/relay-core-loops.json", "UPDATE_RELAY_LOOPS", struct {
		testfixture.LoopSnapshot
		Scheduled []scheduledLoop `json:"scheduled"`
	}{snapshot, got})
}

func TestAuditKindSnapshot(t *testing.T) {
	kinds := relaytest.AuditKinds(t, "../..", []string{
		"ext/audit.go:ScanAuditRow",
		"internal/relay/api.go:getAudit",
		"internal/relay/audit_http.go:getAuditExport",
		"internal/relay/audit_alert.go:newAlertingAudit",
		"internal/relay/agent_auth_api.go:agentAudit",
	})
	// call.app classifies application calls in the audit view.
	kinds = slices.DeleteFunc(kinds, func(kind string) bool { return kind == "call.app" })
	for _, required := range []string{
		"action.launch.app", "admin.run.finished", "admin.run.requested", "admin.run.started",
		"machine.enroll_request", "mcp.egress", "mcp.limits.set", "mcp.tool.call", "memory.digest",
		"session.archive", "session.command", "session.queue.force", "session.queue.withdraw",
		"ssh.close", "ssh.credential.set", "ssh.denied", "ssh.exec", "ssh.hostkey.trust", "ssh.open",
		"ssh.server.create", "ssh.server.delete", "ssh.server.state", "ssh.server.update",
		"team.share.create", "team.share.update",
	} {
		if !slices.Contains(kinds, required) {
			t.Fatalf("audit kind %q is missing from the source inventory", required)
		}
	}
	writeSnapshot(t, "../../contracts/audit-kinds.json", "UPDATE_AUDIT_KINDS", struct {
		Kinds []string `json:"kinds"`
	}{Kinds: kinds})
}
