package relay

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// twoReaders installs the file handler on m-mcp-fixture (ready) and on a second
// computer of the same account that is not connected yet.
func twoReaders(t *testing.T) (*App, *wsConn, *wsConn, string) {
	t.Helper()
	app, _, first := setupMCP(t)
	second := seedOwnedMachine(app, "user-alice", "m-second", "")
	app.hub.removeDaemon("m-second", second)
	id := installReader(t, app, first, wire.PluginRunOn{Kind: "machine", MachineIDs: []string{"m-mcp-fixture", "m-second"}})
	readerHost(second, runtime.GOOS+"-"+runtime.GOARCH)
	return app, first, second, id
}

// bringOnline connects a computer and hands it whatever it is waiting for.
func bringOnline(t *testing.T, app *App, machine string, conn *wsConn) wire.AddonPrepare {
	t.Helper()
	app.hub.addDaemon(machine, conn)
	app.dispatchWaitingTargets(t.Context(), machine)
	var prepare wire.AddonPrepare
	mustNoErr(t, groupAwaitFrame(t, conn, wire.TypeAddonPrepare).Decode(&prepare))
	return prepare
}

func targetStates(t *testing.T, app *App, id string) map[string]string {
	t.Helper()
	targets, err := app.addonTargets(t.Context(), id)
	mustNoErr(t, err)
	out := map[string]string{}
	for _, target := range targets {
		out[target.MachineID] = target.State
	}
	return out
}

func stops(t *testing.T, conn *wsConn) (removed, kept int) {
	t.Helper()
	for _, frame := range collectDaemonFrames(conn) {
		if frame.Type != wire.TypeAddonStop {
			continue
		}
		var stop wire.AddonStop
		mustNoErr(t, frame.Decode(&stop))
		if stop.Remove {
			removed++
		} else {
			kept++
		}
	}
	return removed, kept
}

// B-02: no computer at all refuses the install and leaves nothing behind.
func TestAddonTargetsNeedAComputer(t *testing.T) {
	app, _, _ := setupMCP(t)
	manifest, _ := multiExtractManifest(t)
	_, err := app.addonRunMachines("user-nobody", wire.PluginRunOn{Kind: "machine", AllMachines: true}, manifest, "official", "user", "")
	if mcpFailureCode(err) != "plugin_run_location_not_allowed" {
		t.Fatalf("no computer: %v", err)
	}
	for name, tc := range map[string]struct {
		source wire.PluginSource
		scope  wire.MCPSource
	}{"third party": {"third_party", "user"}, "team": {"official", "team"}} {
		if _, err := app.addonRunMachines("user-alice", wire.PluginRunOn{Kind: "machine", AllMachines: true}, manifest, tc.source, tc.scope, ""); err == nil {
			t.Fatalf("%s may not follow every computer", name)
		}
	}
}

// B-04, B-10, B-11: the second computer waits, gets its own preparation, times
// out alone, survives reconnects and disabling, and is removed on uninstall.
func TestAddonTargetsLifecyclePerComputer(t *testing.T) {
	app, first, second, id := twoReaders(t)
	if got := targetStates(t, app, id); got["m-mcp-fixture"] != "active" || got["m-second"] != "waiting" {
		t.Fatalf("after install: %v", got)
	}
	// Waiting never expires.
	app.sweepAddonPreparations(t.Context(), time.Now().Add(time.Hour))
	if got := targetStates(t, app, id); got["m-second"] != "waiting" {
		t.Fatalf("waiting expired: %v", got)
	}
	bringOnline(t, app, "m-second", second)
	app.sweepAddonPreparations(t.Context(), time.Now().Add(time.Hour))
	install, err := app.addons.getInstall(t.Context(), id)
	mustNoErr(t, err)
	if got := targetStates(t, app, id); got["m-mcp-fixture"] != "active" || got["m-second"] != "failed" || install.State != "active" {
		t.Fatalf("one computer timed out: %v install=%s", got, install.State)
	}
	drain(first)
	drain(second)
	for range 2 {
		app.reconcileMachineAddons("m-second", second, wire.AddonInventory{})
	}
	if removed, _ := stops(t, second); removed != 0 {
		t.Fatalf("reconnect removed the package %d times", removed)
	}
	_, err = app.setAddonState(t.Context(), "user-alice", id, "disabled", nil)
	mustNoErr(t, err)
	for machine, conn := range map[string]*wsConn{"m-mcp-fixture": first, "m-second": second} {
		if removed, kept := stops(t, conn); removed != 0 || kept == 0 {
			t.Fatalf("disable %s: removed=%d kept=%d", machine, removed, kept)
		}
	}
	if got := targetStates(t, app, id); len(got) != 2 {
		t.Fatalf("disable dropped computers: %v", got)
	}
	mustNoErr(t, app.uninstallAddon(t.Context(), "user-alice", id, "web"))
	for machine, conn := range map[string]*wsConn{"m-mcp-fixture": first, "m-second": second} {
		if removed, _ := stops(t, conn); removed == 0 {
			t.Fatalf("uninstall did not remove from %s", machine)
		}
	}
	if got := targetStates(t, app, id); len(got) != 0 {
		t.Fatalf("uninstall left rows: %v", got)
	}
}

// B-05, B-14: a computer whose tools differ is refused alone, and a ready one
// serves while the primary is away.
func TestAddonTargetsSecondaryCatalogAndFailover(t *testing.T) {
	app, _, second, id := twoReaders(t)
	prepare := bringOnline(t, app, "m-second", second)
	app.recordAddonPrepareReady("m-second", second, readerReady(prepare, "something_else"))
	if got := targetStates(t, app, id); got["m-mcp-fixture"] != "active" || got["m-second"] == "active" {
		t.Fatalf("mismatched tools accepted: %v", got)
	}
	app.dispatchAddonTargets(t.Context(), id, func(target addonTarget) bool { return target.MachineID == "m-second" })
	mustNoErr(t, groupAwaitFrame(t, second, wire.TypeAddonPrepare).Decode(&prepare))
	app.recordAddonPrepareReady("m-second", second, readerReady(prepare, "extract_text"))
	conn, _ := app.hub.DaemonConn("m-mcp-fixture")
	app.hub.removeDaemon("m-mcp-fixture", conn)
	install, err := app.addons.getInstall(t.Context(), id)
	mustNoErr(t, err)
	if got, err := app.resolveAddonTarget(t.Context(), install, "", true); err != nil || got != "m-second" {
		t.Fatalf("failover: %q %v", got, err)
	}
	if _, err := app.resolveAddonTarget(t.Context(), install, "m-mcp-fixture", true); err == nil {
		t.Fatal("a session file must stay on its own computer")
	}
}

// B-03, B-12, B-13: following every computer survives losing the only one, and
// a merge moves the computer instead of leaving it behind.
func TestAddonTargetsFollowComputers(t *testing.T) {
	app, _, daemon := setupMCP(t)
	id := installReader(t, app, daemon, wire.PluginRunOn{Kind: "machine", MachineIDs: []string{"m-mcp-fixture"}})
	_, err := app.addons.db.ExecContext(t.Context(), "UPDATE addon_installs SET run_all_machines=1 WHERE id=?", id)
	mustNoErr(t, err)
	app.dropRemovedMachineTargets("m-mcp-fixture")
	install, err := app.addons.getInstall(t.Context(), id)
	mustNoErr(t, err)
	if len(targetStates(t, app, id)) != 0 || install.RunMachineID.Valid || !install.RunAllMachines {
		t.Fatalf("after removal: %+v", install)
	}
	next := seedOwnedMachine(app, "user-alice", "m-next", "")
	readerHost(next, runtime.GOOS+"-"+runtime.GOARCH)
	for range 2 {
		app.reconcileMachineAddons("m-next", next, wire.AddonInventory{})
	}
	var prepares []string
	for _, frame := range collectDaemonFrames(next) {
		if frame.Type == wire.TypeAddonPrepare {
			var prepare wire.AddonPrepare
			mustNoErr(t, frame.Decode(&prepare))
			prepares = append(prepares, prepare.PrepareID)
		}
	}
	if len(prepares) == 0 || len(slices.Compact(prepares)) != 1 {
		t.Fatalf("new computer prepares: %v", prepares)
	}
	tx, err := app.addons.db.BeginTx(t.Context(), nil)
	mustNoErr(t, err)
	mustNoErr(t, mergeAddonTargetsTx(t.Context(), tx, "m-next", "m-merged"))
	mustNoErr(t, tx.Commit())
	if got := targetStates(t, app, id); len(got) != 1 || got["m-merged"] != "waiting" {
		t.Fatalf("merge: %v", got)
	}
}

// D: a choice is per extension, replaces the previous one, is refused for what
// the app does not open, and goes away with the app only.
func TestAddonFileHandlerPreference(t *testing.T) {
	app, router, daemon := setupMCP(t)
	id := installReader(t, app, daemon, wire.PluginRunOn{Kind: "machine", MachineID: "m-mcp-fixture"})
	alice := relaytestHTTP(router, "alice")
	set := func(user, ext string, selected bool) int {
		response := relaytestHTTP(router, user).Request("POST", "/v1/plugins/"+id+":set-file-handler",
			map[string]any{"extension": ext, "selected": selected})
		return response.Code
	}
	for name, tc := range map[string]struct {
		user, ext string
		want      int
	}{"upper case": {"alice", " .XYZ ", 200}, "not declared": {"alice", ".pdf", 400}, "no dot": {"alice", "xyz", 400}, "someone else": {"bob", ".xyz", 404}} {
		if got := set(tc.user, tc.ext, true); got != tc.want {
			t.Fatalf("%s: %d", name, got)
		}
	}
	listed := func() []wire.FileHandlerPreference {
		t.Helper()
		var out struct{ Preferences []wire.FileHandlerPreference }
		mustNoErr(t, json.Unmarshal(alice.Request("GET", "/v1/plugins/file-handler-preferences", nil).Body.Bytes(), &out))
		return out.Preferences
	}
	_, err := app.setAddonState(t.Context(), "user-alice", id, "disabled", nil)
	mustNoErr(t, err)
	if got := listed(); len(got) != 1 || got[0] != (wire.FileHandlerPreference{Extension: ".xyz", InstallID: id}) {
		t.Fatalf("disabling dropped the choice: %v", got)
	}
	if set("alice", ".docx", true) != 400 {
		t.Fatal("a disabled app was chosen")
	}
	mustNoErr(t, app.uninstallAddon(t.Context(), "user-alice", id, "web"))
	if got := listed(); len(got) != 0 {
		t.Fatalf("uninstall kept the choice: %v", got)
	}
}

// B-07, B-08, B-09: during an update a failing computer keeps the old version,
// the first ready one takes the new one over and the rest follow from what the
// installation row keeps.
func TestAddonTargetsUpgradePerComputer(t *testing.T) {
	app, first, second, id := twoReaders(t)
	app.recordAddonPrepareReady("m-second", second, readerReady(bringOnline(t, app, "m-second", second), "extract_text"))
	serveReader(t, app, "1.1.0", runtime.GOOS+"-"+runtime.GOARCH)
	start := func() (one, two wire.AddonPrepare) {
		t.Helper()
		drain(first)
		drain(second)
		_, err := app.upgradeAddon(t.Context(), "user-alice", id, "1.1.0", "", true)
		mustNoErr(t, err)
		mustNoErr(t, groupAwaitFrame(t, first, wire.TypeAddonPrepare).Decode(&one))
		mustNoErr(t, groupAwaitFrame(t, second, wire.TypeAddonPrepare).Decode(&two))
		return one, two
	}
	version := func() (string, string) {
		t.Helper()
		install, err := app.addons.getInstall(t.Context(), id)
		mustNoErr(t, err)
		return install.Version, install.PendingVersion.String
	}
	one, two := start()
	for machine, prepare := range map[string]wire.AddonPrepare{"m-mcp-fixture": one, "m-second": two} {
		app.failAddonTarget(t.Context(), id, machine, prepare.PrepareID, "plugin_package_mismatch", 0)
	}
	if now, pending := version(); now != "1.0.0" || pending != "" {
		t.Fatalf("failed update: %s pending %q", now, pending)
	}
	if got := targetStates(t, app, id); got["m-mcp-fixture"] != "active" || got["m-second"] != "active" {
		t.Fatalf("failed update stopped a computer: %v", got)
	}
	one, _ = start()
	app.recordAddonPrepareReady("m-mcp-fixture", first, readerReady(one, "extract_text"))
	if now, _ := version(); now != "1.1.0" {
		t.Fatalf("first ready did not take over: %s", now)
	}
	// The second computer is asked again after a reconnect and catches up.
	app.reconcileMachineAddons("m-second", second, wire.AddonInventory{})
	var again wire.AddonPrepare
	mustNoErr(t, groupAwaitFrame(t, second, wire.TypeAddonPrepare).Decode(&again))
	if again.Version != "1.1.0" {
		t.Fatalf("second computer prepares %s", again.Version)
	}
	app.recordAddonPrepareReady("m-second", second, readerReady(again, "extract_text"))
	install, err := app.addons.getInstall(t.Context(), id)
	mustNoErr(t, err)
	if machines, err := app.eligibleAddonMachines(t.Context(), install, true); err != nil || len(machines) != 2 {
		t.Fatalf("both on the new version: %v %v", machines, err)
	}
}

// C: an app may not extract file text; the refusal is answered and audited.
func TestAddonExtractByAppIsRefused(t *testing.T) {
	app, router, daemon := setupMCP(t)
	id := installReader(t, app, daemon, wire.PluginRunOn{Kind: "machine", MachineID: "m-mcp-fixture"})
	app.audit = NewMemAudit(64)
	denied := func() (n int) {
		for _, event := range app.audit.Query(AuditQuery{Kind: "mcp.tool.call", Limit: 16}) {
			var detail struct{ Code, App, Tool string }
			if event.Result == "denied" && event.Actor == "user-alice" && json.Unmarshal([]byte(event.Detail), &detail) == nil &&
				detail.Code == "forbidden" && detail.App != "" {
				n++
			}
		}
		return n
	}
	before := denied()
	for _, args := range []string{`{"source":"session_file","sessionId":"s-extract","path":"/w/a.xyz"}`, `{"source":"nonsense"}`} {
		response := relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/apps/"+id+"/calls",
			map[string]any{"view": "main", "name": "reader_extract_text", "arguments": json.RawMessage(args), "idempotencyKey": ""})
		var reply wire.AppCallReply
		mustNoErr(t, json.Unmarshal(response.Body.Bytes(), &reply))
		if response.Code != http.StatusOK || reply.Code != "forbidden" {
			t.Fatalf("app extract %s: %d %s", args, response.Code, response.Body.String())
		}
	}
	if got := denied() - before; got != 2 {
		t.Fatalf("audit rows: %d %+v", got, app.audit.Query(AuditQuery{Limit: 4}))
	}
	if frames := collectDaemonFrames(daemon); len(frames) != 0 {
		t.Fatalf("refused call reached the computer: %d", len(frames))
	}
}

// D: an agent chooses a handler only through a confirmation by the person.
func TestAddonFileHandlerChosenByAgent(t *testing.T) {
	app, router, daemon := setupMCP(t)
	id := installReader(t, app, daemon, wire.PluginRunOn{Kind: "machine", MachineID: "m-mcp-fixture"})
	response := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.SetFileHandler,
		map[string]any{"installId": id, "extension": ".xyz", "selected": true, "reason": "Open these files"})
	var asked wire.PluginInstallResult
	if response.ErrorCode != "" || json.Unmarshal(response.Data, &asked) != nil || asked.Status != "needs_confirmation" || asked.Preview == nil {
		t.Fatalf("no confirmation: %s %s", response.ErrorCode, response.Data)
	}
	if choices, err := app.fileHandlerChoices(t.Context(), "user-alice"); err != nil || len(choices) != 0 {
		t.Fatalf("chosen before confirmation: %v %v", choices, err)
	}
	confirmed := relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/ops/calls/"+asked.CallID+"/confirm",
		map[string]any{"previewHash": asked.Preview.PreviewHash})
	if choices, err := app.fileHandlerChoices(t.Context(), "user-alice"); err != nil || choices[".xyz"] != id {
		t.Fatalf("not chosen after confirmation: %v %v %s", choices, err, confirmed.Body.String())
	}
}

// restartRelay is a second process over the same database with empty memory.
func restartRelay(t *testing.T) (*App, *wsConn, *wsConn) {
	t.Helper()
	pg, _ := historyTestMySQL(t)
	seed := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	box, err := NewSecretBox(seed, seed)
	mustNoErr(t, err)
	app := NewAppWithDeps(&Config{WebAppBaseURL: "https://kite.example"}, zap.NewNop(),
		AppDeps{DB: pg, SecretBox: box, AgentDecisions: NewMysqlAgentDecisionStore(pg)})
	conns := [2]*wsConn{}
	for i, machine := range []string{"m-mcp-fixture", "m-second"} {
		conns[i] = seedOwnedMachine(app, "user-alice", machine, "")
		readerHost(conns[i], runtime.GOOS+"-"+runtime.GOARCH)
	}
	return app, conns[0], conns[1]
}

func awaitPrepare(t *testing.T, conn *wsConn) wire.AddonPrepare {
	t.Helper()
	var prepare wire.AddonPrepare
	mustNoErr(t, groupAwaitFrame(t, conn, wire.TypeAddonPrepare).Decode(&prepare))
	return prepare
}

func installRow(t *testing.T, app *App, id string) addonInstall {
	t.Helper()
	install, err := app.addons.getInstall(t.Context(), id)
	mustNoErr(t, err)
	return install
}

// stoppedVersions are the versions a computer was told to stop.
func stoppedVersions(t *testing.T, conn *wsConn) (versions []string) {
	t.Helper()
	for _, frame := range collectDaemonFrames(conn) {
		if frame.Type != wire.TypeAddonStop {
			continue
		}
		var stop wire.AddonStop
		mustNoErr(t, frame.Decode(&stop))
		versions = append(versions, stop.Version)
	}
	return versions
}

func bothReaders(t *testing.T) (*App, *gin.Engine, *wsConn, *wsConn, string) {
	t.Helper()
	app, router, first := setupMCP(t)
	second := seedOwnedMachine(app, "user-alice", "m-second", "")
	readerHost(second, runtime.GOOS+"-"+runtime.GOARCH)
	id := installReader(t, app, first, wire.PluginRunOn{Kind: "machine", MachineIDs: []string{"m-mcp-fixture", "m-second"}})
	app.recordAddonPrepareReady("m-second", second, readerReady(awaitPrepare(t, second), "extract_text"))
	drain(second)
	return app, router, first, second, id
}

// reportAcross holds the installation row, lets a report run into the lock and
// commits change before the report goes on.
func reportAcross(t *testing.T, app *App, id string, report func(), change string) {
	t.Helper()
	hold, err := app.addons.db.BeginTx(t.Context(), nil)
	mustNoErr(t, err)
	defer func() { _ = hold.Rollback() }()
	var locked string
	mustNoErr(t, hold.QueryRowContext(t.Context(), "SELECT id FROM addon_installs WHERE id=? FOR UPDATE", id).Scan(&locked))
	done := make(chan struct{})
	go func() {
		defer close(done)
		report()
	}()
	for waiting, deadline := 0, time.Now().Add(10*time.Second); waiting == 0; time.Sleep(20 * time.Millisecond) { // poll-ok: a lock wait has no event
		mustNoErr(t, hold.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM performance_schema.data_lock_waits").Scan(&waiting))
		if time.Now().After(deadline) {
			t.Fatal("the report never reached the row")
		}
	}
	_, err = hold.ExecContext(t.Context(), change, id)
	mustNoErr(t, err)
	mustNoErr(t, hold.Commit())
	<-done
}

// A computer taken off the list, or timed out, while its report is being read
// does not activate anything.
func TestAddonTargetsReportAfterRemoval(t *testing.T) {
	const removed = "DELETE FROM addon_install_targets WHERE install_id=? AND machine_id="
	t.Run("removed during an update", func(t *testing.T) {
		app, _, first, _, id := bothReaders(t)
		serveReader(t, app, "1.1.0", runtime.GOOS+"-"+runtime.GOARCH)
		_, err := app.upgradeAddon(t.Context(), "user-alice", id, "1.1.0", "", true)
		mustNoErr(t, err)
		prepare := awaitPrepare(t, first)
		reportAcross(t, app, id, func() {
			app.recordAddonPrepareReady("m-mcp-fixture", first, readerReady(prepare, "extract_text"))
		}, removed+"'m-mcp-fixture'")
		if install := installRow(t, app, id); install.Version != "1.0.0" {
			t.Fatalf("a removed computer took the update over: %s", install.Version)
		}
	})
	t.Run("timed out while following", func(t *testing.T) {
		app, _, second, id := twoReaders(t)
		prepare := bringOnline(t, app, "m-second", second)
		reportAcross(t, app, id, func() {
			app.recordAddonPrepareReady("m-second", second, readerReady(prepare, "extract_text"))
		}, "UPDATE addon_install_targets SET state='failed', prepare_id=NULL WHERE install_id=? AND machine_id='m-second'")
		if got := targetStates(t, app, id); got["m-second"] != "failed" {
			t.Fatalf("a timed out computer came back: %v", got)
		}
	})
}

// B-09 and review items 2, 3: a timed out update keeps the old version usable,
// a restarted relay goes on from the stored candidate, and a row changed while a
// computer reports does not lose the report.
func TestAddonTargetsUpgradeTimeoutRestartAndRace(t *testing.T) {
	app, _, first, second, id := bothReaders(t)
	serveReader(t, app, "1.1.0", runtime.GOOS+"-"+runtime.GOARCH)
	upgrade := func() {
		t.Helper()
		_, err := app.upgradeAddon(t.Context(), "user-alice", id, "1.1.0", "", true)
		mustNoErr(t, err)
		awaitPrepare(t, first)
		awaitPrepare(t, second)
	}
	upgrade()
	app.sweepAddonPreparations(t.Context(), time.Now().Add(time.Hour))
	for _, conn := range []*wsConn{first, second} {
		if stopped := stoppedVersions(t, conn); slices.Contains(stopped, "1.0.0") {
			t.Fatalf("a timed out update stopped the old version: %v", stopped)
		}
	}
	install := installRow(t, app, id)
	if _, err := app.resolveAddonTarget(t.Context(), install, "", true); err != nil || install.PendingVersion.Valid || install.PendingSinceMS.Valid {
		t.Fatalf("old version after timeout: %v %+v", err, install)
	}
	upgrade()

	restarted, one, two := restartRelay(t)
	restarted.reconcileMachineAddons("m-mcp-fixture", one, wire.AddonInventory{})
	prepare := awaitPrepare(t, one)
	if prepare.Version != "1.1.0" {
		t.Fatalf("restart prepares %s", prepare.Version)
	}
	reportAcross(t, restarted, id, func() {
		restarted.recordAddonPrepareReady("m-mcp-fixture", one, readerReady(prepare, "extract_text"))
	}, "UPDATE addon_installs SET updated_at_ms=updated_at_ms+1000 WHERE id=?")
	if install := installRow(t, restarted, id); install.Version != "1.1.0" || install.PendingVersion.Valid {
		t.Fatalf("report lost: %s pending=%v code=%v", install.Version, install.PendingVersion, install.Code)
	}
	restarted.reconcileMachineAddons("m-second", two, wire.AddonInventory{})
	restarted.recordAddonPrepareReady("m-second", two, readerReady(awaitPrepare(t, two), "extract_text"))
	if got := targetStates(t, restarted, id); got["m-mcp-fixture"] != "active" || got["m-second"] != "active" {
		t.Fatalf("both follow: %v", got)
	}
}

// Review items 8 and 9: changing computers leaves healthy ones running, and a
// broken or disabled plugin still updates where a computer is online.
func TestAddonTargetsChangeAndUpgradeStates(t *testing.T) {
	app, router, first, second, id := bothReaders(t)
	third := seedOwnedMachine(app, "user-alice", "m-third", "")
	readerHost(third, runtime.GOOS+"-"+runtime.GOARCH)
	_, err := app.setAddonState(t.Context(), "user-alice", id, "active",
		&wire.PluginRunOn{Kind: "machine", MachineIDs: []string{"m-mcp-fixture", "m-second", "m-third"}})
	mustNoErr(t, err)
	awaitPrepare(t, third)
	if got := targetStates(t, app, id); got["m-mcp-fixture"] != "active" || got["m-second"] != "active" || got["m-third"] != "installing" {
		t.Fatalf("adding a computer disturbed the others: %v", got)
	}

	// The primary is online and current but not ready: not an outdated computer.
	_, err = app.addons.db.ExecContext(t.Context(), "UPDATE addon_install_targets SET state='installing' WHERE install_id=? AND machine_id='m-mcp-fixture'", id)
	mustNoErr(t, err)
	app.hub.removeDaemon("m-second", second)
	response := relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/apps/"+id+"/calls",
		map[string]any{"view": "main", "name": "reader_extract_text", "arguments": json.RawMessage(`{}`), "idempotencyKey": ""})
	var reply wire.AppCallReply
	mustNoErr(t, json.Unmarshal(response.Body.Bytes(), &reply))
	if reply.Code != "plugin_unavailable" {
		t.Fatalf("no ready computer: %s", response.Body.String())
	}
	app.hub.addDaemon("m-second", second)

	// An old desktop client is waited for, not counted as a failure.
	app.dispatchAddonTargets(t.Context(), id, func(target addonTarget) bool { return target.MachineID == "m-third" })
	app.failAddonTarget(t.Context(), id, "m-third", awaitPrepare(t, third).PrepareID, addonMachineOutdated, 0)
	if got := targetStates(t, app, id); got["m-third"] != "waiting" {
		t.Fatalf("outdated computer: %v", got)
	}

	serveReader(t, app, "1.1.0", runtime.GOOS+"-"+runtime.GOARCH)
	app.hub.removeDaemon("m-third", third)
	_, err = app.setAddonState(t.Context(), "user-alice", id, "disabled", nil)
	mustNoErr(t, err)
	drain(first)
	drain(second)
	_, err = app.upgradeAddon(t.Context(), "user-alice", id, "1.1.0", "", true)
	mustNoErr(t, err)
	for machine, conn := range map[string]*wsConn{"m-mcp-fixture": first, "m-second": second} {
		app.recordAddonPrepareReady(machine, conn, readerReady(awaitPrepare(t, conn), "extract_text"))
	}
	install := installRow(t, app, id)
	if got := targetStates(t, app, id); install.State != "disabled" || install.Version != "1.1.0" || got["m-mcp-fixture"] != "disabled" || got["m-second"] != "disabled" {
		t.Fatalf("disabled update: %s %s %v", install.State, install.Version, got)
	}

	_, err = app.addons.db.ExecContext(t.Context(), "UPDATE addon_install_targets SET state='failed' WHERE install_id=?", id)
	mustNoErr(t, err)
	_, err = app.addons.db.ExecContext(t.Context(), "UPDATE addon_installs SET state='failed' WHERE id=?", id)
	mustNoErr(t, err)
	serveReader(t, app, "1.2.0", runtime.GOOS+"-"+runtime.GOARCH)
	if _, err := app.upgradeAddon(t.Context(), "user-alice", id, "1.2.0", "", true); err != nil {
		t.Fatalf("broken plugin cannot update: %v", err)
	}
}

// B-01: the migration can run twice and the previous release still reads and
// writes the installation table. B-06: each system gets its own package.
func TestAddonTargetsMigrationAndPlatforms(t *testing.T) {
	app, _, first := setupMCP(t)
	second := seedOwnedMachine(app, "user-alice", "m-second", "")
	readerHost(first, "linux-amd64")
	readerHost(second, "darwin-arm64")
	serveReader(t, app, "1.0.0", "linux-amd64", func(f *addonFixtureOptions) { f.also, f.native = "darwin-arm64", "" })
	runOn := wire.PluginRunOn{Kind: "machine", MachineIDs: []string{"m-mcp-fixture", "m-second"}}
	input := addonInstallInput{URL: "https://fixture.example/release.json", RunOn: runOn, IdempotencyKey: "two-systems"}
	preview, err := app.inspectAddon(t.Context(), "user-alice", input)
	mustNoErr(t, err)
	_, err = app.installAddon(t.Context(), mcpCaller{member: "user-alice"},
		addonInstallInput{InspectID: preview.InspectID, PreviewHash: preview.PreviewHash, RunOn: runOn, IdempotencyKey: "two-systems"})
	mustNoErr(t, err)
	one, two := awaitPrepare(t, first), awaitPrepare(t, second)
	if !strings.Contains(one.Artifact.URL, "linux-amd64") || !strings.Contains(two.Artifact.URL, "darwin-arm64") || one.Artifact.SHA256 == two.Artifact.SHA256 {
		t.Fatalf("packages: %+v %+v", one.Artifact, two.Artifact)
	}

	pg, ctx := historyTestMySQL(t)
	const name = "0376_addon_install_targets.sql"
	body, err := os.ReadFile("migrations/" + name)
	mustNoErr(t, err)
	for range 2 {
		// As after a crash between the statements and the ledger entry.
		_, err := pg.db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version=?", name)
		mustNoErr(t, err)
		mustNoErr(t, pg.migrateAddingColumns(ctx, name, string(body), false))
	}
	old := strings.NewReplacer(", run_all_machines", "", ", pending_candidate_json", "").Replace(addonInstallColumns)
	if old == addonInstallColumns {
		t.Fatal("old column list")
	}
	copied := strings.Replace(strings.Replace(old, "id,", "REVERSE(id),", 1), "scope_id,", "'user-old',", 1)
	_, err = app.addons.db.ExecContext(t.Context(), "INSERT INTO addon_installs ("+old+") SELECT "+copied+" FROM addon_installs WHERE id=?", one.InstallID)
	mustNoErr(t, err)
	_, err = app.addons.db.ExecContext(t.Context(), "DELETE FROM addon_installs WHERE scope_id='user-old'")
	mustNoErr(t, err)
}

// B-13: every way a computer goes away, merges with two targets, a folder left
// behind, and the startup repair after a rollback.
func TestAddonTargetsRemovalMergeAndRepair(t *testing.T) {
	for name, remove := range map[string]func(t *testing.T, app *App, router *gin.Engine){
		"zombie": func(t *testing.T, app *App, _ *gin.Engine) {
			if !app.reapZombie("m-mcp-fixture", "user-alice", "test") {
				t.Fatal("not reaped")
			}
		},
		"delete": func(t *testing.T, app *App, router *gin.Engine) {
			app.opPassword.Grant("user-alice")
			response := relaytestHTTP(router, "alice").Request(http.MethodDelete, "/v1/machines/m-mcp-fixture", nil)
			if response.Code != http.StatusOK {
				t.Fatalf("delete: %d %s", response.Code, response.Body.String())
			}
		},
		"remove": func(t *testing.T, app *App, _ *gin.Engine) {
			_, err := app.addons.db.ExecContext(t.Context(), "REPLACE INTO machines (id, workspace) VALUES ('m-mcp-fixture','~/work')")
			mustNoErr(t, err)
			tx, err := app.addons.db.BeginTx(t.Context(), nil)
			mustNoErr(t, err)
			mustNoErr(t, app.removeMachineTx(t.Context(), tx, machineRemovalRequest{Owner: "user-alice", MachineID: "m-mcp-fixture"}, ""))
			mustNoErr(t, tx.Commit())
		},
	} {
		t.Run(name, func(t *testing.T) {
			app, router, daemon := setupMCP(t)
			id := installReader(t, app, daemon, wire.PluginRunOn{Kind: "machine", MachineIDs: []string{"m-mcp-fixture"}})
			remove(t, app, router)
			install := installRow(t, app, id)
			if len(targetStates(t, app, id)) != 0 || install.RunMachineID.Valid || install.Code.String != addonWaitingMachine {
				t.Fatalf("after %s: %v %+v", name, targetStates(t, app, id), install.Code)
			}
		})
	}
	app, _, _, _, id := bothReaders(t)
	merge := func(from, into string) {
		t.Helper()
		tx, err := app.addons.db.BeginTx(t.Context(), nil)
		mustNoErr(t, err)
		mustNoErr(t, mergeAddonTargetsTx(t.Context(), tx, from, into))
		mustNoErr(t, tx.Commit())
	}
	merge("m-second", "m-mcp-fixture")
	if got := targetStates(t, app, id); len(got) != 1 || got["m-mcp-fixture"] != "active" {
		t.Fatalf("merge of two targets: %v", got)
	}
	repair := func() {
		t.Helper()
		app.addons.targetsStarted.Store(false)
		cancelled, cancel := context.WithCancel(t.Context())
		cancel()
		app.startAddonTargets(cancelled)
		if app.addons.targetsStarted.Load() {
			t.Fatal("a failed repair counted as done")
		}
		app.startAddonTargets(t.Context())
	}
	// What the previous release leaves after its sweeper met a waiting plugin.
	_, err := app.addons.db.ExecContext(t.Context(), "DELETE FROM addon_install_targets WHERE install_id=?", id)
	mustNoErr(t, err)
	_, err = app.addons.db.ExecContext(t.Context(), `UPDATE addon_installs SET state='failed', code='prepare_timeout',
		run_machine_id=NULL, run_all_machines=1 WHERE id=?`, id)
	mustNoErr(t, err)
	repair()
	if install := installRow(t, app, id); install.State != "installing" || install.Code.String != addonWaitingMachine {
		t.Fatalf("repair: %s %s", install.State, install.Code.String)
	}
	_, err = app.addons.db.ExecContext(t.Context(), `UPDATE addon_installs SET run_machine_id='m-mcp-fixture', run_all_machines=0,
		origin='kite-local://m-mcp-fixture/reader' WHERE id=?`, id)
	mustNoErr(t, err)
	merge("m-mcp-fixture", "m-merged")
	repair()
	if install := installRow(t, app, id); len(targetStates(t, app, id)) != 0 || install.RunMachineID.Valid || install.State != "failed" {
		t.Fatalf("folder left behind: %v %s %v", targetStates(t, app, id), install.State, install.RunMachineID)
	}
}

// Review item 5: the sweeps and merges stay inside their declared access.
func TestAddonTargetsUnderStrictPolicy(t *testing.T) {
	t.Setenv("KITE_RELAY_DB_POLICY", "strict")
	app, _, second, id := twoReaders(t)
	bringOnline(t, app, "m-second", second)
	app.sweepAddonPreparations(t.Context(), time.Now().Add(time.Hour))
	if got := targetStates(t, app, id); got["m-second"] != "failed" {
		t.Fatalf("timeout not recorded: %v", got)
	}
	app.retryAddonTargets(t.Context(), time.Now().Add(time.Hour))
	awaitPrepare(t, second)
	tx, err := app.addons.db.BeginTx(t.Context(), nil)
	mustNoErr(t, err)
	mustNoErr(t, mergeAddonTargetsTx(t.Context(), tx, "m-second", "m-merged"))
	mustNoErr(t, tx.Commit())
	merged := seedOwnedMachine(app, "user-alice", "m-merged", "")
	readerHost(merged, runtime.GOOS+"-"+runtime.GOARCH)
	app.dispatchWaitingTargets(t.Context(), "m-merged")
	awaitPrepare(t, merged)
}

// D: deleting the account clears both tables, an update drops choices for types
// it no longer opens, and undoing a choice works on a disabled app.
func TestAddonFileHandlerChoiceCleanup(t *testing.T) {
	app, router, daemon := setupMCP(t)
	platform := runtime.GOOS + "-" + runtime.GOARCH
	id := installReader(t, app, daemon, wire.PluginRunOn{Kind: "machine", MachineIDs: []string{"m-mcp-fixture"}})
	count := func(table string) (n int) {
		t.Helper()
		mustNoErr(t, app.addons.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table+" WHERE install_id=?", id).Scan(&n))
		return n
	}
	for _, ext := range []string{".xyz", ".docx"} {
		mustNoErr(t, app.setFileHandlerSelected(t.Context(), "user-alice", id, ext, true))
	}
	serveReader(t, app, "1.1.0", platform, func(f *addonFixtureOptions) { f.app = strings.Replace(f.app, `,".docx"`, "", 1) })
	_, err := app.upgradeAddon(t.Context(), "user-alice", id, "1.1.0", "", true)
	mustNoErr(t, err)
	app.recordAddonPrepareReady("m-mcp-fixture", daemon, readerReady(awaitPrepare(t, daemon), "extract_text"))
	if choices, err := app.fileHandlerChoices(t.Context(), "user-alice"); err != nil || len(choices) != 1 || choices[".xyz"] != id {
		t.Fatalf("after update: %v %v", choices, err)
	}
	disabled := relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/plugins/"+id+":set-state", map[string]any{"state": "disabled"})
	if disabled.Code != http.StatusOK {
		t.Fatalf("disable: %s", disabled.Body.String())
	}
	mustNoErr(t, app.setFileHandlerSelected(t.Context(), "user-alice", id, ".docx", false))
	mustNoErr(t, app.setFileHandlerSelected(t.Context(), "user-alice", id, ".xyz", false))
	if count("addon_file_handler_prefs") != 0 {
		t.Fatal("undo left a choice")
	}
	_, err = app.addons.db.ExecContext(t.Context(), "INSERT INTO addon_file_handler_prefs (owner, ext, install_id, updated_at_ms) VALUES ('user-alice','.xyz',?,1)", id)
	mustNoErr(t, err)
	mustNoErr(t, app.mcp.store.purgeOwner(t.Context(), "user-alice"))
	if count("addon_file_handler_prefs") != 0 || count("addon_install_targets") != 0 {
		t.Fatal("account deletion left rows")
	}
}
