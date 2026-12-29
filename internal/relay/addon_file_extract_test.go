package relay

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

func TestAddonFileExtractSessionLocalAndPathB(t *testing.T) {
	app, _, daemon := setupMCP(t)
	platform := runtime.GOOS + "-" + runtime.GOARCH
	daemon.addonHost = &wire.AddonHostHello{Platform: platform, RecipientPK: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))}
	daemon.addonBootID = "boot-fixture"
	daemon.addonFileCap, daemon.mcpServicesCap = true, true
	tools := `{"extract_text":{"server":"reader","risk":"read","label":{"en":"Extract","zh":"提取"}}}`
	servers := `{"reader":{"type":"stdio","command":"./bin/server"}}`
	appDecl := `,"app":{"entry":"main","uses":["extract_text"],` +
		`"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"en":"Main","zh":"主"}},` +
		`{"name":"doc","file":"com.lumenlan.kite/ui/doc.html","title":{"en":"Doc","zh":"文档"}}],` +
		`"fileHandlers":[{"view":"doc","extensions":[".xyz"],"maxBytes":64,"extractTool":"extract_text"}]}`
	views := map[string][]byte{
		"com.lumenlan.kite/ui/main.html": []byte("<!doctype html><p>main</p>"),
		"com.lumenlan.kite/ui/doc.html":  []byte("<!doctype html><p>doc</p>"),
	}
	origin := serveAddonFixture(t, app, "1.0.0", `,"description":{"en":"Reader","zh":"读取器"}`, nil,
		addonFixtureOptions{name: "reader", prefix: "reader", protocol: "1.5", tools: tools, servers: servers,
			platform: platform, native: "bin", app: appDecl, views: views, zhName: "读取器", enName: "Reader",
			assets: map[string][]byte{"skills/reader/SKILL.md": []byte("# Reader")}})
	runOn := wire.PluginRunOn{Kind: "machine", MachineID: "m-mcp-fixture"}
	input := addonInstallInput{URL: origin, RunOn: runOn, IdempotencyKey: "reader"}
	preview, err := app.inspectAddon(t.Context(), "user-alice", input)
	if err != nil {
		t.Fatal(err)
	}
	installed, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, addonInstallInput{
		InspectID: preview.InspectID, PreviewHash: preview.PreviewHash, RunOn: runOn, IdempotencyKey: "reader",
	})
	if err != nil || installed.Plugin == nil {
		t.Fatalf("install reader: %v %+v", err, installed)
	}
	installID := installed.Plugin.InstallID
	var prepare wire.AddonPrepare
	if err := groupAwaitFrame(t, daemon, wire.TypeAddonPrepare).Decode(&prepare); err != nil {
		t.Fatal(err)
	}
	app.recordAddonPrepareReady("m-mcp-fixture", daemon, wire.AddonReady{
		InstallID: prepare.InstallID, Version: prepare.Version, PrepareID: prepare.PrepareID,
		PackageSha256: prepare.Artifact.SHA256,
		Tools:         map[string]json.RawMessage{"reader": json.RawMessage(`{"tools":[{"name":"extract_text","inputSchema":{"type":"object"}}]}`)},
	})
	awaitAddonActive(t, app, installID)
	drain(daemon)

	app.archiveStore = &conversationFileStore{&localArchiveStore{base: t.TempDir()}}
	repo := newMemArchiveRepo()
	app.archiveRepo = repo
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	proj := convproj.New(convproj.Options{SessionID: "s-extract", Vendor: convproj.VendorDSH})
	proj.DSHUser("first", "attachment", 1000, "", "kite", nil, nil)
	rec := proj.Record(convproj.RecordOptions{MachineID: "m-mcp-fixture", EndedAt: 2000, Complete: true})
	rec.Workspace = "/w"
	rec.Items[0].Attachments = []wire.ConvAttachment{{Kind: "file", Path: "/w/.kite-uploads/report.xyz"}}
	row := SessionArchive{ID: "arch_extract", SessionID: "s-extract", AccountID: "user-alice", MachineID: "m-mcp-fixture",
		Workspace: "/w", Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: time.Now().UTC()}
	digest, err := app.putSessionRecord(ctx, row, rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Save(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetArchiveRecord(ctx, row, ArchiveRecordState{State: wire.ConvRecordStateReady, Source: wire.ConvRecordSourceNative,
		Version: 1, Items: len(rec.Items), Digest: digest, At: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	secret := "sk-proj-" + strings.Repeat("a1", 12)

	// Path A: kite_read_conversation_file transparently delegates to the same-machine extract tool.
	readArgs, _ := json.Marshal(map[string]any{"sessionId": "s-extract", "path": "/w/.kite-uploads/report.xyz", "offset": 0})
	done := make(chan addonReadResult, 1)
	go func() {
		v, err := app.readConversationFile(ctx, "user-alice", readArgs)
		done <- addonReadResult{v, err}
	}()
	invoke := awaitAddonInvokeOrResult(t, daemon, done)
	if invoke.Tool != "extract_text" || invoke.File == nil || invoke.File.Root != "/w" || invoke.File.RelPath != ".kite-uploads/report.xyz" ||
		invoke.File.MaxBytes != 64 || invoke.File.GetURL != "" || invoke.File.WorkspacePolicy == nil {
		t.Fatalf("path A invoke: %+v file=%+v", invoke, invoke.File)
	}
	if !strings.Contains(string(invoke.Arguments), `"source":"session_file"`) || !strings.Contains(string(invoke.Arguments), "s-extract") {
		t.Fatalf("path A args: %s", invoke.Arguments)
	}
	rawResult, _ := json.Marshal(map[string]any{
		"content": []any{map[string]any{"type": "text", "text": "extracted body"}},
		"structuredContent": map[string]any{"content": "extracted body " + secret, "format": "text", "truncated": false,
			"textTruncated": false, "size": 100},
	})
	app.handleDaemonConnectionFrame("m-mcp-fixture", daemon, mustFrame(t, wire.TypeAddonResult, wire.AddonResult{
		ReqID: invoke.ReqID, Result: rawResult, FileSize: 100,
	}))
	var got conversationFileRead
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("path A read: %v", r.err)
		}
		var ok bool
		got, ok = r.out.(conversationFileRead)
		if !ok {
			t.Fatalf("path A result type %T", r.out)
		}
	case <-ctx.Done():
		t.Fatal("path A did not finish")
	}
	if got.ContentType != "extracted_text" || got.Size != 100 || got.Reason != "" || !strings.Contains(got.Content, "extracted body") || strings.Contains(got.Content, secret) {
		t.Fatalf("path A result: %+v", got)
	}

	// Path B: direct extract tool call validates caller, uses local file and bounds the answer.
	install, err := app.addons.getInstall(ctx, installID)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := install.manifest()
	if err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]any{"source": "session_file", "sessionId": "s-extract", "path": "/w/.kite-uploads/report.xyz", "offset": 0, "limit": 4096})
	d := addonDispatch{install: install, manifest: manifest, definition: manifest.Tools["extract_text"],
		call: opsCall{ID: "call-path-b", Member: "user-alice", SessionID: "s-extract"}, tool: "extract_text",
		args: args, meta: map[string]any{"com.lumenlan.kite/callId": "call-path-b"}, timeout: 30}
	doneB := make(chan addonAttempt, 1)
	go func() {
		doneB <- app.dispatchAddonTool(withAddonExtractCaller(ctx, addonExtractCaller{Member: "user-alice"}), d, mcpCredential{}, mcpBinding{})
	}()
	invokeB := awaitAddonInvoke(t, daemon)
	if invokeB.File == nil || invokeB.File.Root != "/w" || invokeB.File.RelPath != ".kite-uploads/report.xyz" {
		t.Fatalf("path B invoke: %+v file=%+v", invokeB, invokeB.File)
	}
	big := strings.Repeat("文", 40000) + " " + secret
	bigResult, _ := json.Marshal(map[string]any{
		"content":           []any{map[string]any{"type": "text", "text": big}},
		"structuredContent": map[string]any{"content": big, "format": "text", "truncated": true, "nextOffset": 4096, "size": 100000},
	})
	app.handleDaemonConnectionFrame("m-mcp-fixture", daemon, mustFrame(t, wire.TypeAddonResult, wire.AddonResult{
		ReqID: invokeB.ReqID, Result: bigResult, FileSize: 100000,
	}))
	select {
	case attempt := <-doneB:
		if attempt.err != nil {
			t.Fatalf("path B: %v", attempt.err)
		}
		if len(attempt.safe) > addonExtractResultMaxBytes || bytes.Contains(attempt.safe, []byte(secret)) {
			t.Fatalf("path B result budget/redaction: len=%d", len(attempt.safe))
		}
		var parsed map[string]any
		if json.Unmarshal(attempt.safe, &parsed) != nil {
			t.Fatalf("path B result not JSON: %s", attempt.safe[:min(len(attempt.safe), 200)])
		}
		if !strings.Contains(string(attempt.safe), "nextOffset") {
			t.Fatalf("path B lost nextOffset: %s", attempt.safe[:min(len(attempt.safe), 300)])
		}
	case <-ctx.Done():
		t.Fatal("path B did not finish")
	}
	// A different caller is forbidden before any frame reaches the plugin host.
	other := d
	other.call.Member = "user-bob"
	other.file = nil
	if _, _, err := app.prepareAddonToolFile(withAddonExtractCaller(ctx, addonExtractCaller{Member: "user-bob"}), other); err == nil || mcpFailureCode(err) != "forbidden" {
		t.Fatalf("cross-owner extract tool call: %v", err)
	}
	if frames := collectDaemonFrames(daemon); len(frames) != 0 {
		t.Fatalf("forbidden call reached daemon: %d frames", len(frames))
	}
}

type addonReadResult = struct {
	out any
	err error
}

func awaitAddonInvokeOrResult(t *testing.T, daemon *wsConn, done <-chan addonReadResult) wire.AddonInvoke {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case r := <-done:
			t.Fatalf("path A returned without invoking the plugin: %+v err=%v", r.out, r.err)
		case msg := <-daemon.send:
			if msg.json.Type != wire.TypeAddonInvoke {
				continue
			}
			var invoke wire.AddonInvoke
			if err := msg.json.Decode(&invoke); err != nil {
				t.Fatal(err)
			}
			return invoke
		case <-deadline:
			t.Fatal("no addon.invoke reached the daemon")
		}
	}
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
			if err := msg.json.Decode(&invoke); err != nil {
				t.Fatal(err)
			}
			return invoke
		case <-deadline:
			t.Fatal("no addon.invoke reached the daemon")
		}
	}
}
