package relay

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

func TestAddonFileExtractSessionLocalAndPathB(t *testing.T) {
	app, _, daemon := setupMCP(t)
	installID := installReader(t, app, daemon, wire.PluginRunOn{Kind: "machine", MachineID: "m-mcp-fixture"})
	install, err := app.addons.getInstall(t.Context(), installID)
	mustNoErr(t, err)
	manifest, err := install.manifest()
	mustNoErr(t, err)
	app.archiveStore = &conversationFileStore{&localArchiveStore{base: t.TempDir()}}
	repo := newMemArchiveRepo()
	app.archiveRepo = repo
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	proj := convproj.New(convproj.Options{SessionID: "s-extract", Vendor: convproj.VendorDSH})
	proj.DSHUser("first", "attachment", 1000, "", "kite", nil, nil)
	rec := proj.Record(convproj.RecordOptions{MachineID: "m-mcp-fixture", EndedAt: 2000, Complete: true})
	rec.Workspace = "/w"
	rec.Items[0].Attachments = []wire.ConvAttachment{
		{Kind: "file", Path: "/w/.kite-uploads/report.xyz"}, {Kind: "file", Path: "/w/.kite-uploads/report.docx"},
		{Kind: "file", Path: "/w/.kite-uploads/report.pptx"}, {Kind: "file", Path: "/w/.kite-uploads/report.xlsx"},
		{Kind: "file", Path: "/w/.kite-uploads/unknown.txt"}, {Kind: "file", Path: "/w/.kite-uploads/secret.env"},
		{Kind: "file", Path: "/w/.kite-uploads/readme.md"},
	}
	row := SessionArchive{ID: "arch_extract", SessionID: "s-extract", AccountID: "user-alice", MachineID: "m-mcp-fixture", Workspace: "/w", Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: time.Now().UTC()}
	digest, err := app.putSessionRecord(ctx, row, rec)
	mustNoErr(t, err)
	mustNoErr(t, repo.Save(ctx, row))
	mustNoErr(t, repo.SetArchiveRecord(ctx, row, ArchiveRecordState{State: wire.ConvRecordStateReady, Source: wire.ConvRecordSourceNative, Version: 1, Items: len(rec.Items), Digest: digest, At: time.Now().UTC()}))
	if matches, err := app.addonFileHandlerMatches(ctx, "user-alice", "report.xyz", true); err != nil || len(matches) != 0 {
		t.Fatalf("unselected third-party candidate: %v %+v", err, matches)
	}
	for _, ext := range []string{".xyz", ".docx"} {
		mustNoErr(t, app.setFileHandlerSelected(ctx, "user-alice", installID, ext, true))
	}
	if matches, err := app.addonFileHandlerMatches(ctx, "user-alice", "report.xyz", true); err != nil || len(matches) != 1 || !matches[0].selected {
		t.Fatalf("selected candidate: %v %+v", err, matches)
	}
	_, err = app.addons.db.ExecContext(ctx, "UPDATE addon_installs SET state='disabled' WHERE id=?", installID)
	mustNoErr(t, err)
	if matches, err := app.addonFileHandlerMatches(ctx, "user-alice", "report.xyz", true); err != nil || len(matches) != 0 {
		t.Fatalf("disabled candidate: %v %+v", err, matches)
	}
	_, err = app.addons.db.ExecContext(ctx, "UPDATE addon_installs SET state='active' WHERE id=?", installID)
	mustNoErr(t, err)
	_, err = app.addons.db.ExecContext(ctx, "UPDATE addon_install_targets SET machine_id='m-other' WHERE install_id=?", installID)
	mustNoErr(t, err)
	docxArgs, _ := json.Marshal(map[string]any{"sessionId": "s-extract", "path": "/w/.kite-uploads/report.docx", "offset": 0})
	if v, err := app.readConversationFile(ctx, "user-alice", docxArgs); err != nil || v.(conversationFileRead).Reason != "handler_not_installed" {
		t.Fatalf("other-machine handler: %v %+v", err, v)
	}
	if frames := collectDaemonFrames(daemon); len(frames) != 0 {
		t.Fatalf("other-machine handler reached daemon: %d", len(frames))
	}
	_, err = app.addons.db.ExecContext(ctx, "UPDATE addon_install_targets SET machine_id='m-mcp-fixture' WHERE install_id=?", installID)
	mustNoErr(t, err)
	for _, path := range []string{"/w/.kite-uploads/secret.env", "/w/.kite-uploads/readme.md"} {
		badArgs, _ := json.Marshal(map[string]any{"source": "session_file", "sessionId": "s-extract", "path": path})
		dBad := addonDispatch{install: install, manifest: manifest, definition: manifest.Tools["extract_text"], tool: "extract_text", call: opsCall{ID: "call_bad", Member: "user-alice"}, args: badArgs}
		if _, matched, err := app.prepareAddonToolFile(withAddonExtractCaller(ctx, addonExtractCaller{Member: "user-alice"}), &dBad); !matched || mcpFailureCode(err) != "mcp_input_invalid" {
			t.Fatalf("undeclared extension %s: matched=%v err=%v", path, matched, err)
		}
	}
	if frames := collectDaemonFrames(daemon); len(frames) != 0 {
		t.Fatalf("rejected extract reached daemon: %d", len(frames))
	}
	secret := "sk-proj-" + strings.Repeat("a1", 12)
	readArgs, _ := json.Marshal(map[string]any{"sessionId": "s-extract", "path": "/w/.kite-uploads/report.xyz", "offset": 0})
	done := make(chan addonReadResult, 1)
	go func() {
		v, err := app.readConversationFile(ctx, "user-alice", readArgs)
		done <- addonReadResult{v, err}
	}()
	invoke := awaitAddonInvokeOrResult(t, daemon, done)
	if invoke.Tool != "extract_text" || invoke.File == nil || invoke.File.Root != "/w" || invoke.File.RelPath != ".kite-uploads/report.xyz" || invoke.File.MaxBytes != 64 || !strings.Contains(string(invoke.Arguments), `"source":"session_file"`) {
		t.Fatalf("path A invoke: %+v", invoke)
	}
	rawResult, _ := json.Marshal(map[string]any{
		"content":           []any{map[string]any{"type": "text", "text": "extracted body"}},
		"structuredContent": map[string]any{"content": "extracted body " + secret, "format": "text", "truncated": false, "textTruncated": false, "size": 100},
	})
	app.handleDaemonConnectionFrame("m-mcp-fixture", daemon, mustFrame(t, wire.TypeAddonResult, wire.AddonResult{ReqID: invoke.ReqID, Result: rawResult, FileSize: 100}))
	var got conversationFileRead
	select {
	case r := <-done:
		mustNoErr(t, r.err)
		var ok bool
		if got, ok = r.out.(conversationFileRead); !ok {
			t.Fatalf("path A result type %T", r.out)
		}
	case <-ctx.Done():
		t.Fatal("path A timeout")
	}
	if got.ContentType != "extracted_text" || !strings.Contains(got.Content, "extracted body") || strings.Contains(got.Content, secret) {
		t.Fatalf("path A result: %+v", got)
	}
	args, _ := json.Marshal(map[string]any{"source": "session_file", "sessionId": "s-extract", "path": "/w/.kite-uploads/report.xyz", "offset": 0, "limit": 4096})
	d := addonDispatch{install: install, manifest: manifest, definition: manifest.Tools["extract_text"], call: opsCall{ID: "call-path-b", Member: "user-alice", SessionID: "s-extract"}, tool: "extract_text", args: args, meta: map[string]any{"com.lumenlan.kite/callId": "call-path-b"}, timeout: 30}
	doneB := make(chan addonAttempt, 1)
	go func() {
		doneB <- app.dispatchAddonTool(withAddonExtractCaller(ctx, addonExtractCaller{Member: "user-alice"}), d, mcpCredential{}, mcpBinding{})
	}()
	invokeB := awaitAddonInvoke(t, daemon)
	if invokeB.File == nil || invokeB.File.Root != "/w" || invokeB.File.RelPath != ".kite-uploads/report.xyz" {
		t.Fatalf("path B invoke: %+v", invokeB.File)
	}
	big := strings.Repeat("文", 40000) + " " + secret
	bigResult, _ := json.Marshal(map[string]any{
		"content":           []any{map[string]any{"type": "text", "text": big}},
		"structuredContent": map[string]any{"content": big, "format": "text", "truncated": true, "nextOffset": 4096, "size": 100000},
	})
	app.handleDaemonConnectionFrame("m-mcp-fixture", daemon, mustFrame(t, wire.TypeAddonResult, wire.AddonResult{ReqID: invokeB.ReqID, Result: bigResult, FileSize: 100000}))
	select {
	case attempt := <-doneB:
		mustNoErr(t, attempt.err)
		if len(attempt.safe) > addonExtractResultMaxBytes || bytes.Contains(attempt.safe, []byte(secret)) || !bytes.Contains(attempt.safe, []byte("nextOffset")) {
			t.Fatalf("path B result budget/redaction: %s", attempt.safe[:min(len(attempt.safe), 200)])
		}
	case <-ctx.Done():
		t.Fatal("path B timeout")
	}
	other := d
	other.call.Member, other.file = "user-bob", nil
	if _, _, err := app.prepareAddonToolFile(withAddonExtractCaller(ctx, addonExtractCaller{Member: "user-bob"}), &other); mcpFailureCode(err) != "forbidden" {
		t.Fatalf("cross-owner extract: %v", err)
	}
	if frames := collectDaemonFrames(daemon); len(frames) != 0 {
		t.Fatalf("forbidden call reached daemon: %d", len(frames))
	}
	now := time.Now().UTC()
	task := AgentTask{ID: "tk_l2_app_neg", Owner: "user-alice", Codename: "应用负例", State: actionStateActive, CreatedAt: now, UpdatedAt: now}
	mustNoErr(t, app.tasks.CreateTask(ctx, task))
	t.Cleanup(func() {
		_, _ = app.addons.db.Exec("DELETE FROM agent_task_docs WHERE task_id=?", task.ID)
		_, _ = app.addons.db.Exec("DELETE FROM agent_tasks WHERE id=?", task.ID)
	})
	_, err = app.dossier.PutDoc(ctx, ActionDocPut{Owner: "user-alice", TaskID: task.ID, Path: "报告/secret.xyz", Kind: "report", Content: []byte("APP_BODY_SECRET"), WriterKind: "session", Now: now})
	mustNoErr(t, err)
	appCtx := withAddonExtractCaller(ctx, addonExtractCaller{Member: "user-alice", AppInstallID: installID})
	appCall := func(args string, choices map[string]string) {
		t.Helper()
		mustNoErr(t, app.setAppPermissions(ctx, "user-alice", installID, choices))
		ad := addonDispatch{install: install, manifest: manifest, definition: manifest.Tools["extract_text"], tool: "extract_text", call: opsCall{ID: "call_app_neg", Member: "user-alice", AppInstallID: installID}, args: json.RawMessage(args)}
		file, matched, err := app.prepareAddonToolFile(appCtx, &ad)
		if !matched || file != nil || mcpFailureCode(err) != "forbidden" {
			t.Fatalf("app extract %s: file=%+v matched=%v err=%v", args, file, matched, err)
		}
		if frames := collectDaemonFrames(daemon); len(frames) != 0 {
			t.Fatalf("app negative reached daemon: %d", len(frames))
		}
		app.addonFileHandoffs.mu.Lock()
		tickets := len(app.addonFileHandoffs.files)
		app.addonFileHandoffs.mu.Unlock()
		if tickets != 0 {
			t.Fatalf("app negative created ticket: %d", tickets)
		}
	}
	appCall(`{"source":"action_file","actionId":"tk_l2_app_neg","path":"报告/secret.xyz","version":0}`, map[string]string{"action_files": "allow", "conversations": "deny"})
	appCall(`{"source":"session_file","sessionId":"s-extract","path":"/w/.kite-uploads/report.docx"}`, map[string]string{"conversations": "allow", "action_files": "deny"})
	appCall(`{"source":"session_file","sessionId":"s-extract","path":"/w/.kite-uploads/report.docx"}`, map[string]string{"conversations": "deny", "action_files": "deny"})
	multi, limits := multiExtractManifest(t)
	for _, ext := range []string{".docx", ".pptx", ".xlsx"} {
		_, err := app.dossier.PutDoc(ctx, ActionDocPut{Owner: "user-alice", TaskID: task.ID, Path: "报告/a" + ext, Kind: "report", Content: []byte("body" + ext), WriterKind: "session", Now: now})
		mustNoErr(t, err)
	}
	_, err = app.dossier.PutDoc(ctx, ActionDocPut{Owner: "user-alice", TaskID: task.ID, Path: "报告/unknown.txt", Kind: "report", Content: []byte("unknown"), WriterKind: "session", Now: now})
	mustNoErr(t, err)
	caller := withAddonExtractCaller(ctx, addonExtractCaller{Member: "user-alice"})
	tryPrepare := func(source, path, session, action string) (*wire.AddonFile, bool, error) {
		t.Helper()
		args, _ := json.Marshal(map[string]any{"source": source, "sessionId": session, "actionId": action, "path": path, "version": 0})
		md := addonDispatch{install: install, manifest: multi, definition: multi.Tools["extract_text"], tool: "extract_text", call: opsCall{ID: "call_multi", Member: "user-alice", SessionID: session}, args: args}
		return app.prepareAddonToolFile(caller, &md)
	}
	for ext, want := range limits {
		if f, matched, err := tryPrepare("action_file", "报告/a"+ext, "", task.ID); err != nil || !matched || f == nil || f.MaxBytes != want {
			t.Fatalf("action_file %s: %+v matched=%v err=%v", ext, f, matched, err)
		}
		if f, matched, err := tryPrepare("session_file", "/w/.kite-uploads/report"+ext, "s-extract", ""); err != nil || !matched || f == nil || f.MaxBytes != want {
			t.Fatalf("session_file %s: %+v matched=%v err=%v", ext, f, matched, err)
		}
	}
	if _, matched, err := tryPrepare("action_file", "报告/unknown.txt", "", task.ID); !matched || mcpFailureCode(err) != "mcp_input_invalid" {
		t.Fatalf("action_file unknown suffix: %v %v", matched, err)
	}
	if _, matched, err := tryPrepare("session_file", "/w/.kite-uploads/unknown.txt", "s-extract", ""); !matched || mcpFailureCode(err) != "mcp_input_invalid" {
		t.Fatalf("session_file unknown suffix: %v %v", matched, err)
	}
	app.addonFileHandoffs.mu.Lock()
	app.addonFileHandoffs.files = map[string]addonFileHandoff{}
	app.addonFileHandoffs.mu.Unlock()
}
func TestCloudAddonFileStageCallIDMatchesInvoke(t *testing.T) {
	app, _, daemon := setupMCP(t)
	daemon.mcpServicesCap = true
	runner := newPluginRunner("fixture-runner-token", t.TempDir())
	t.Cleanup(func() { _ = runner.host.Close() })
	app.addonRunner.Store(&addonRunnerClient{url: "http://runner.invalid", token: "fixture-runner-token", http: &http.Client{Transport: opsTestTransport(func(r *http.Request) (*http.Response, error) {
		reply := httptest.NewRecorder()
		runner.routes().ServeHTTP(reply, r)
		return reply.Result(), nil
	})}})
	tools := `{"read":{"server":"mosaic","risk":"read","label":{"en":"Read","zh":"读"}}}`
	servers := `{"mosaic":{"type":"stdio","command":"./bin/server"}}`
	appDecl := `,"app":{"entry":"main","uses":["read"],"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"en":"Main","zh":"主"}},{"name":"doc","file":"com.lumenlan.kite/ui/doc.html","title":{"en":"Doc","zh":"文档"}}],"fileHandlers":[{"view":"doc","extensions":[".xyz"],"maxBytes":65536,"extractTool":"read"}]}`
	views := map[string][]byte{"com.lumenlan.kite/ui/main.html": []byte("<!doctype html><p>main</p>"), "com.lumenlan.kite/ui/doc.html": []byte("<!doctype html><p>doc</p>")}
	serveSignedAddonFixture(t, app, "official", "1.0.0", `,"description":{"en":"Cloud reader","zh":"云端读取器"}`, addonFixtureOptions{name: "cloudreader", prefix: "cloudreader", protocol: "1.5", tools: tools, servers: servers, platform: addonRunnerPlatform, native: cloudPackageServer, app: appDecl, views: views, zhName: "云端读取器", enName: "Cloud reader", assets: map[string][]byte{"skills/cloudreader/SKILL.md": []byte("# Reader")}})
	runner.app.addons.download = app.addons.download
	input := addonInstallInput{Name: "cloudreader", RunOn: wire.PluginRunOn{Kind: "cloud"}, IdempotencyKey: "cloudreader"}
	preview, err := app.inspectAddon(t.Context(), "user-alice", input)
	mustNoErr(t, err)
	input.PreviewHash = preview.PreviewHash
	installed, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, input)
	mustNoErr(t, err)
	if installed.Plugin == nil {
		t.Fatal("cloud install missing plugin")
	}
	drain(daemon)
	awaitAddonActive(t, app, installed.Plugin.InstallID)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	now := time.Now().UTC()
	task := AgentTask{ID: "tk_cloud_extract", Owner: "user-alice", Codename: "云端提取", State: actionStateActive, CreatedAt: now, UpdatedAt: now}
	mustNoErr(t, app.tasks.CreateTask(ctx, task))
	t.Cleanup(func() {
		_, _ = app.addons.db.Exec("DELETE FROM agent_task_docs WHERE task_id=?", task.ID)
		_, _ = app.addons.db.Exec("DELETE FROM agent_tasks WHERE id=?", task.ID)
	})
	for path, body := range map[string]string{"报告/a.xyz": "hello cloud file", "报告/notes.md": "must not reach the extractor"} {
		_, err := app.dossier.PutDoc(ctx, ActionDocPut{Owner: "user-alice", TaskID: task.ID, Path: path, Kind: "report", Content: []byte(body), WriterKind: "session", Now: now})
		mustNoErr(t, err)
	}
	install, err := app.addons.getInstall(ctx, installed.Plugin.InstallID)
	mustNoErr(t, err)
	manifest, err := install.manifest()
	mustNoErr(t, err)
	caller := withAddonExtractCaller(ctx, addonExtractCaller{Member: "user-alice"})
	mk := func(callID, path string) addonDispatch {
		return addonDispatch{install: install, manifest: manifest, definition: manifest.Tools["read"], call: opsCall{ID: callID, Member: "user-alice"}, tool: "read",
			args: json.RawMessage(`{"source":"action_file","actionId":"tk_cloud_extract","path":"` + path + `","version":0}`),
			meta: map[string]any{"com.lumenlan.kite/callId": callID}, timeout: 30}
	}
	bad := mk("ops-bad", "报告/notes.md")
	if _, matched, err := app.prepareAddonToolFile(caller, &bad); !matched || mcpFailureCode(err) != "mcp_input_invalid" {
		t.Fatalf("action-file .md extension should be rejected: %v %v", matched, err)
	}
	attempt := app.dispatchAddonTool(caller, mk("ops-call", "报告/a.xyz"), mcpCredential{}, mcpBinding{})
	mustNoErr(t, attempt.err)
	if !strings.Contains(string(attempt.safe), "from the platform package") {
		t.Fatalf("cloud extract result did not reach plugin: %s", attempt.safe)
	}
	runner.stagedMu.Lock()
	staged := len(runner.staged)
	runner.stagedMu.Unlock()
	if staged != 0 {
		t.Fatalf("staged file left after run: %d", staged)
	}
}

type addonReadResult struct {
	out any
	err error
}

func awaitAddonInvoke(t *testing.T, daemon *wsConn) wire.AddonInvoke {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case msg := <-daemon.send:
			if msg.json.Type != wire.TypeAddonInvoke {
				continue
			}
			var invoke wire.AddonInvoke
			if msg.json.Decode(&invoke) != nil {
				t.Fatal("bad addon invoke")
			}
			return invoke
		case <-deadline:
			t.Fatal("no addon.invoke reached daemon")
		}
	}
}
func awaitAddonInvokeOrResult(t *testing.T, daemon *wsConn, done <-chan addonReadResult) wire.AddonInvoke {
	t.Helper()
	found := make(chan wire.AddonInvoke, 1)
	go func() { found <- awaitAddonInvoke(t, daemon) }()
	select {
	case r := <-done:
		t.Fatalf("path A returned without invoking plugin: %+v err=%v", r.out, r.err)
	case invoke := <-found:
		return invoke
	}
	return wire.AddonInvoke{}
}

// readerHost makes a fixture daemon able to run plugins and take files.
func readerHost(daemon *wsConn, platform string) {
	daemon.addonHost = &wire.AddonHostHello{Platform: platform, RecipientPK: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))}
	daemon.addonBootID, daemon.addonFileCap, daemon.mcpServicesCap = "boot-fixture", true, true
}

func readerReady(prepare wire.AddonPrepare, tool string) wire.AddonReady {
	return wire.AddonReady{InstallID: prepare.InstallID, Version: prepare.Version, PrepareID: prepare.PrepareID, PackageSha256: prepare.Artifact.SHA256,
		Tools: map[string]json.RawMessage{"reader": json.RawMessage(`{"tools":[{"name":"` + tool + `","inputSchema":{"type":"object"}}]}`)}}
}

// installReader installs the file handler fixture on the computers runOn names
// and lets m-mcp-fixture finish preparing.
func installReader(t *testing.T, app *App, daemon *wsConn, runOn wire.PluginRunOn) string {
	t.Helper()
	platform := runtime.GOOS + "-" + runtime.GOARCH
	readerHost(daemon, platform)
	origin := serveReader(t, app, "1.0.0", platform)
	preview, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{URL: origin, RunOn: runOn, IdempotencyKey: "reader"})
	mustNoErr(t, err)
	installed, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, addonInstallInput{InspectID: preview.InspectID, PreviewHash: preview.PreviewHash, RunOn: runOn, IdempotencyKey: "reader"})
	mustNoErr(t, err)
	if installed.Plugin == nil {
		t.Fatal("reader install missing plugin")
	}
	installID := installed.Plugin.InstallID
	var prepare wire.AddonPrepare
	mustNoErr(t, groupAwaitFrame(t, daemon, wire.TypeAddonPrepare).Decode(&prepare))
	app.recordAddonPrepareReady("m-mcp-fixture", daemon, readerReady(prepare, "extract_text"))
	awaitAddonActive(t, app, installID)
	drain(daemon)
	return installID
}

// serveReader publishes a release of the file handler fixture.
func serveReader(t *testing.T, app *App, version, platform string, change ...func(*addonFixtureOptions)) string {
	t.Helper()
	tools := `{"extract_text":{"server":"reader","risk":"read","label":{"en":"Extract","zh":"提取"}}}`
	servers := `{"reader":{"type":"stdio","command":"./bin/server"}}`
	appDecl := `,"app":{"entry":"main","uses":["extract_text"],"permissions":["conversations","action_files"],"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"en":"Main","zh":"主"}},{"name":"doc","file":"com.lumenlan.kite/ui/doc.html","title":{"en":"Doc","zh":"文档"}}],"fileHandlers":[{"view":"doc","extensions":[".xyz",".docx"],"maxBytes":64,"extractTool":"extract_text"}]}`
	views := map[string][]byte{"com.lumenlan.kite/ui/main.html": []byte("<!doctype html><p>main</p>"), "com.lumenlan.kite/ui/doc.html": []byte("<!doctype html><p>doc</p>")}
	fixture := addonFixtureOptions{name: "reader", prefix: "reader", protocol: "1.5", tools: tools, servers: servers, platform: platform, native: "bin", app: appDecl, views: views, zhName: "读取器", enName: "Reader", assets: map[string][]byte{"skills/reader/SKILL.md": []byte("# Reader")}}
	for _, apply := range change {
		apply(&fixture)
	}
	return serveAddonFixture(t, app, version, `,"description":{"en":"Reader","zh":"读取器"}`, nil, fixture)
}
