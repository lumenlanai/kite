package relay

import (
	"encoding/json"
	"net/http"
	"runtime"
	"slices"
	"testing"
	"time"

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
