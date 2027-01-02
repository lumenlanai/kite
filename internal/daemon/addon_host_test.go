package daemon

import (
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/lumenlanai/kite/kit/addonhost"
	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/lib/secrethpke"
	"github.com/lumenlanai/kite/wire"
)

// C16 sends a sealed wire invocation to a real stdio fixture.
func TestLocalAddonCredentialStaysInMemory(t *testing.T) {
	const reentry = "addon-wire-fixture"
	const secret = "test-only-addon-credential-9151"
	if slices.Contains(os.Args, addonFetchFixture) {
		serveAddonFetchFixture()
	}
	if slices.Contains(os.Args, reentry) {
		scanner := bufio.NewScanner(os.Stdin)
		write := json.NewEncoder(os.Stdout)
		for scanner.Scan() {
			var request struct {
				ID     uint64
				Method string
				Params struct {
					Name string
					Meta map[string]json.RawMessage `json:"_meta"`
				}
			}
			if json.Unmarshal(scanner.Bytes(), &request) != nil {
				os.Exit(2)
			}
			var result any
			switch request.Method {
			case "initialize":
				result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}}
			case "tools/call":
				if request.Params.Name == "hang" {
					continue // never answered
				}
				var fields map[string]string
				if json.Unmarshal(request.Params.Meta["com.lumenlan.kite/credentials"], &fields) != nil || fields["apiKey"] != secret ||
					fields["pin"] != "123456" || fields["region"] != "cn" {
					os.Exit(2)
				}
				result = map[string]any{"content": []map[string]string{{"type": "text", "text": "received " + fields["apiKey"]}}}
			default:
				result = map[string]any{}
			}
			if request.ID != 0 {
				_ = write.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
			}
		}
		os.Exit(0)
	}
	pool := secretmem.NewUnlocked(1 << 20)
	t.Cleanup(func() { _ = pool.Close() })
	guard, err := secretguard.New(secretguard.Options{Pool: pool, Key: bytes.Repeat([]byte{11}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(guard.Close)
	previous := secretEgress.Load()
	t.Cleanup(func() { secretEgress.Store(previous) })
	installSecretEgress(guard, nil)
	synth := "SYNTHETIC-ADDON-FP-424242"
	entry, err := guard.Add("synth-session", "synth-req", []byte(synth))
	if err != nil {
		t.Fatal(err)
	}
	guard.DropValue(entry.RequestID)
	synthFrame, _ := wire.NewFrame(wire.TypeAddonResult, wire.AddonResult{ReqID: "synth", Result: json.RawMessage(`{"content":[{"type":"text","text":"` + synth + `"}]}`)})
	if masked := secretEgressFrame(synthFrame, secretExitOrdinaryJSON); bytes.Contains(masked.Payload, []byte(synth)) || !bytes.Contains(masked.Payload, []byte(secretguard.Mask)) {
		t.Fatalf("registered synthetic fingerprint not masked: %s", masked.Payload)
	}
	root := t.TempDir()
	for _, name := range []string{"XDG_CACHE_HOME", "HOME", "LocalAppData"} {
		t.Setenv(name, root)
	}
	frameOf := func(typ wire.Type, payload any) wire.Frame {
		frame, err := wire.NewFrame(typ, payload)
		if err != nil {
			t.Fatal(err)
		}
		return frame
	}
	cache, err := os.UserCacheDir()
	stale := filepath.Join(cache, "kite-daemon", "plugins", "packages", "package-stale")
	staleTmp := filepath.Join(cache, "kite-daemon", "plugins", "tmp", "stale-file")
	if err := errors.Join(err, os.MkdirAll(stale, 0o700), os.MkdirAll(filepath.Dir(staleTmp), 0o700), os.WriteFile(staleTmp, []byte("x"), 0o600)); err != nil {
		t.Fatal(err)
	}
	l := &RelayLink{ctx: t.Context(), cfg: &Config{}, secretPool: pool, secretGuard: guard, bootID: "fixture-boot",
		connectionGen: 1, tunDone: make(chan struct{}), send: make(chan linkItem, 16)}
	l.initAddonHost()
	if l.addonHost == nil {
		t.Fatal("plugin host did not start")
	}
	host := l.addonHost
	// Requests sent for plugins reach a local TLS upstream instead of the network.
	upstream := newAddonFetchUpstream(t)
	_ = host.host.Close()
	host.host = addonhost.New(addonhost.Options{Transport: upstream.transport})
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("leftover package directory survived start: %v", err)
	}
	if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
		t.Fatalf("leftover temp file survived start: %v", err)
	}
	host.dir = filepath.Join(root, "plugins")
	fixturePackage := fmt.Sprintf("%x", sha256.Sum256([]byte("fixture-package")))
	t.Cleanup(host.close)
	if runtime.GOOS != "windows" {
		plugin := `{"name":"fixture","version":"1.0.0"}`
		var archive bytes.Buffer
		zipper := zip.NewWriter(&archive)
		files := fstest.MapFS{
			"plugin.json": {Data: []byte(plugin)},
			"mcp.json":    {Data: []byte(`{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{"fixture":{"type":"stdio","command":"./bin/server","args":[]}}}`)},
			"bin/server":  {Data: []byte("#!/bin/sh\nif [ \"$1\" = fail ]; then echo fixture-stderr-marker >&2; exit 1; fi\ntouch \"$PLUGIN_DATA/started\"\nwhile IFS= read -r line; do\ncase \"$line\" in\n*tools/list*) echo '{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"tools\":[{\"name\":\"read\",\"inputSchema\":{}}]}}';;\n*notifications*) ;;\n*initialize*) echo '{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":\"2025-06-18\"}}';;\nesac\ndone\n"), Mode: 0700},
		}
		if err := errors.Join(zipper.AddFS(files), zipper.Close()); err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive.Bytes()) }))
		t.Cleanup(server.Close)
		l.httpBase, l.http = server.URL, server.Client()
		prep := wire.AddonPrepare{InstallID: "ad_prepare", PrepareID: "preview", Name: "fixture", Version: "1.0.0", Signed: true,
			Artifact: wire.AddonArtifact{SHA256: fmt.Sprintf("%x", sha256.Sum256(archive.Bytes()))}}
		for _, manifest := range []string{plugin + " ", plugin} {
			prep.ManifestSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(manifest)))
			frame, err := wire.NewFrame(wire.TypeAddonPrepare, prep)
			if err != nil {
				t.Fatal(err)
			}
			l.dispatch(frame)
			if manifest != plugin {
				reply := receiveResumeDaemonFrame(t, l, wire.TypeAddonFailed)
				_, started := os.Stat(filepath.Join(host.dir, "data", prep.InstallID, "started"))
				packages, _ := os.ReadDir(filepath.Join(host.dir, "packages"))
				if !bytes.Contains(reply.Payload, []byte("plugin_package_mismatch")) || !os.IsNotExist(started) || len(packages) != 0 {
					t.Fatalf("mismatched package reached the process: %s", reply.Payload)
				}
			} else if reply := receiveResumeDaemonFrame(t, l, wire.TypeAddonReady); !bytes.Contains(reply.Payload, []byte(`"fixture":{"tools":[{"name":"read","inputSchema":{}}]}`)) {
				t.Fatalf("valid package did not announce its tools: %s", reply.Payload)
			}
		}
		l.sendAddonInventory(l.connectionGen)
		var inventory wire.AddonInventory
		if err := receiveResumeDaemonFrame(t, l, wire.TypeAddonInventory).Decode(&inventory); err != nil ||
			!slices.Equal(inventory.Held, []wire.AddonHeld{{InstallID: prep.InstallID, Version: prep.Version, PackageSha256: prep.Artifact.SHA256}}) ||
			!slices.Equal(inventory.Data, []string{prep.InstallID}) {
			t.Fatalf("inventory = %#v, %v", inventory, err)
		}
		// C16: a process that exits before initialize returns a stable code without stderr.
		var failing bytes.Buffer
		files["mcp.json"].Data = bytes.Replace(files["mcp.json"].Data, []byte(`"args":[]`), []byte(`"args":["fail"]`), 1)
		zipper = zip.NewWriter(&failing)
		if err := errors.Join(zipper.AddFS(files), zipper.Close()); err != nil {
			t.Fatal(err)
		}
		failureServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(failing.Bytes()) }))
		t.Cleanup(failureServer.Close)
		l.httpBase, l.http = failureServer.URL, failureServer.Client()
		// The same valid preparation reuses its held copy instead of refetching.
		l.dispatch(frameOf(wire.TypeAddonPrepare, prep))
		if reply := receiveResumeDaemonFrame(t, l, wire.TypeAddonReady); !bytes.Contains(reply.Payload, []byte(`"fixture":{"tools":`)) {
			t.Fatalf("held package was not reused: %s", reply.Payload)
		}
		// The same package bytes with another manifest digest must be checked,
		// not read from the held copy.
		l.httpBase, l.http = server.URL, server.Client()
		manifest := prep.ManifestSHA256
		prep.ManifestSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(plugin+" ")))
		l.dispatch(frameOf(wire.TypeAddonPrepare, prep))
		mismatchReply := receiveResumeDaemonFrame(t, l, wire.TypeAddonFailed)
		var mismatch wire.AddonFailed
		if err := mismatchReply.Decode(&mismatch); err != nil || mismatch.Code != "plugin_package_mismatch" {
			t.Fatalf("changed manifest reused held package: %s (%v)", mismatchReply.Payload, err)
		}
		prep.ManifestSHA256 = manifest
		l.httpBase, l.http = failureServer.URL, failureServer.Client()
		prep.InstallID, prep.PrepareID = "ad_start_failure", "start_failure"
		prep.Artifact.SHA256 = fmt.Sprintf("%x", sha256.Sum256(failing.Bytes()))
		l.dispatch(frameOf(wire.TypeAddonPrepare, prep))
		reply := receiveResumeDaemonFrame(t, l, wire.TypeAddonFailed)
		var failure wire.AddonFailed
		if err := reply.Decode(&failure); err != nil || failure.Code != "plugin_start_failed" || bytes.Contains(reply.Payload, []byte("fixture-stderr-marker")) {
			t.Fatalf("startup failure: %s (%v)", reply.Payload, err)
		}
	}
	name := "fixture-plugin"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, name)
	if err := os.Link(exe, target); err != nil {
		program, err := os.ReadFile(exe)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, program, 0700); err != nil {
			t.Fatal(err)
		}
	}
	key := addonhost.Key{InstallID: "ad_fixture", Version: "1.0.0", PackageSHA256: fixturePackage}
	host.packages[key] = daemonAddonPackage{root: root, specs: map[string]addonhost.Spec{"fixture": {
		Root: root, Data: root, Command: "./" + name, Args: []string{"-test.run=^TestLocalAddonCredentialStaysInMemory$", "--", reentry},
	}}}
	public, err := base64.StdEncoding.DecodeString(l.addonHostHello().RecipientPK)
	if err != nil {
		t.Fatal(err)
	}
	plain := []byte(`{"apiKey":"` + secret + `","pin":"123456"}`)
	enc, ct, err := secrethpke.Seal(public, []byte("kite-addon-cred/v1"),
		[]byte("req-fixture|"+key.InstallID+"|"+l.bootID), plain)
	clear(plain)
	if err != nil {
		t.Fatal(err)
	}
	call := wire.AddonInvoke{
		ReqID: "req-fixture", InstallID: key.InstallID, Version: key.Version, PackageSha256: fixturePackage, Server: "fixture", Tool: "read",
		TimeoutMs: 3000, BudgetMs: 2999, Arguments: json.RawMessage(`{}`), Meta: json.RawMessage(`{"com.lumenlan.kite/credentials":{"region":"cn"}}`),
		SealedCredentials: &wire.AddonSealedCredentials{Suite: secrethpke.SuiteID,
			Enc: base64.StdEncoding.EncodeToString(enc), Ct: base64.StdEncoding.EncodeToString(ct)},
	}
	// A call whose remaining budget is shorter than its timeout never starts.
	l.dispatch(frameOf(wire.TypeAddonInvoke, call))
	var late wire.AddonResult
	if err := receiveResumeDaemonFrame(t, l, wire.TypeAddonResult).Decode(&late); err != nil ||
		late.ReqID != call.ReqID || late.Code != "plugin_unavailable" || late.RetryAfterSec != 1 || late.Result != nil {
		t.Fatalf("expired call result = %#v, %v", late, err)
	}
	call.BudgetMs = call.TimeoutMs + 5000
	invoke := frameOf(wire.TypeAddonInvoke, call)
	// Four calls another plugin never answers do not hold this one back.
	stuck := addonhost.Key{InstallID: "ad_hang", Version: "1.0.0", PackageSHA256: fixturePackage}
	host.packages[stuck] = host.packages[key]
	for i := range 4 {
		l.dispatch(frameOf(wire.TypeAddonInvoke, wire.AddonInvoke{ReqID: fmt.Sprint("hang-", i), InstallID: stuck.InstallID,
			Version: stuck.Version, PackageSha256: fixturePackage, Server: "fixture", Tool: "hang", TimeoutMs: 5000, BudgetMs: 30000}))
	}
	l.dispatch(invoke)
	select {
	case reply := <-l.send:
		var result wire.AddonResult
		if reply.Type != wire.TypeAddonResult || reply.Decode(&result) != nil || result.Code != "" || result.ReqID != call.ReqID ||
			bytes.Contains(reply.Payload, []byte(secret)) || !bytes.Contains(result.Result, []byte("received "+secretguard.Mask)) {
			t.Fatalf("expected a masked plugin result, got frame %s with code %q", reply.Type, result.Code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("plugin invocation did not complete")
	}
	for range 4 {
		select {
		case <-l.send:
		case <-time.After(15 * time.Second):
			t.Fatal("unanswered calls were not settled")
		}
	}
	checkAddonFetch(t, l, upstream, root, name)
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || path == target {
			return err
		}
		body, err := os.ReadFile(path)
		if err == nil && (bytes.Contains(body, []byte(secret)) || bytes.Contains(body, []byte(addonFetchToken))) {
			t.Fatalf("plugin credential was written to %s", path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(t.TempDir(), "local-app")
	mcpCheckNoErr := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	viewBody := []byte(`<!doctype html><html><body>local app</body></html>`)
	pluginJSON := `{"name":"localapp","version":"1.0.0","extensions":{"com.lumenlan.kite":{"protocol":"1.1","toolPrefix":"localapp","displayName":{"en":"Local App"},"category":"other","tools":{"read":{"risk":"read","label":{"en":"Read"}}},"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"本地","en":"Local"}}],"entry":"main","uses":["self:*"]}}}}`
	mcpJSON := `{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{}}`
	mcpCheckNoErr(os.MkdirAll(filepath.Join(folder, "com.lumenlan.kite", "ui"), 0700))
	mcpCheckNoErr(os.MkdirAll(filepath.Join(folder, ".git"), 0700))
	mcpCheckNoErr(os.WriteFile(filepath.Join(folder, "plugin.json"), []byte(pluginJSON), 0600))
	mcpCheckNoErr(os.WriteFile(filepath.Join(folder, "mcp.json"), []byte(mcpJSON), 0600))
	mcpCheckNoErr(os.WriteFile(filepath.Join(folder, "com.lumenlan.kite", "ui", "main.html"), viewBody, 0600))
	mcpCheckNoErr(os.WriteFile(filepath.Join(folder, ".git", "secret"), []byte("skip"), 0600))
	pack := func(reqID string) wire.AddonPacked {
		t.Helper()
		l.dispatch(frameOf(wire.TypeAddonPack, wire.AddonPack{ReqID: reqID, Path: folder}))
		var packed wire.AddonPacked
		if err := receiveResumeDaemonFrame(t, l, wire.TypeAddonPacked).Decode(&packed); err != nil {
			t.Fatal(err)
		}
		return packed
	}
	first := pack("pack-1")
	if first.Code != "" || len(first.Sha256) != 64 || first.Size <= 0 || first.PluginJSON == "" || len(first.Views) != 1 ||
		first.Views[0].File != "com.lumenlan.kite/ui/main.html" ||
		first.Views[0].Sha256 != fmt.Sprintf("%x", sha256.Sum256(viewBody)) || first.Views[0].Bytes != len(viewBody) {
		t.Fatalf("local pack = %+v", first)
	}
	if second := pack("pack-2"); second.Sha256 != first.Sha256 {
		t.Fatalf("local packing is not deterministic: %s vs %s", first.Sha256, second.Sha256)
	}
	localZip := filepath.Join(host.dir, "local", first.Sha256+".zip")
	archive, err := os.ReadFile(localZip)
	mcpCheckNoErr(err)
	zipReader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	mcpCheckNoErr(err)
	for _, entry := range zipReader.File {
		if strings.HasPrefix(entry.Name, ".git/") {
			t.Fatalf("packed .git entry: %s", entry.Name)
		}
	}
	viewReq := func(reqID, file, digest string) wire.AddonView {
		t.Helper()
		l.dispatch(frameOf(wire.TypeAddonViewGet, wire.AddonViewGet{ReqID: reqID, PkgSha256: first.Sha256, File: file, Sha256: digest}))
		var view wire.AddonView
		if err := receiveResumeDaemonFrame(t, l, wire.TypeAddonView).Decode(&view); err != nil {
			t.Fatal(err)
		}
		return view
	}
	served := viewReq("view-1", first.Views[0].File, first.Views[0].Sha256)
	decoded, err := base64.StdEncoding.DecodeString(served.BodyB64)
	mcpCheckNoErr(err)
	if !served.Ok || !bytes.Equal(decoded, viewBody) {
		t.Fatalf("local view = %+v", served)
	}
	if wrong := viewReq("view-2", first.Views[0].File, strings.Repeat("0", 64)); wrong.Code != "digest_mismatch" {
		t.Fatalf("wrong digest = %+v", wrong)
	}
	if missing := viewReq("view-3", "com.lumenlan.kite/ui/other.html", first.Views[0].Sha256); missing.Code != "file_missing" {
		t.Fatalf("missing view = %+v", missing)
	}
	l.dispatch(frameOf(wire.TypeAddonViewGet, wire.AddonViewGet{ReqID: "view-bad", PkgSha256: strings.Repeat("z", 64),
		File: first.Views[0].File, Sha256: first.Views[0].Sha256}))
	select {
	case frame := <-l.send:
		t.Fatalf("malformed digest view answered: %s", frame.Payload)
	default:
	}
	secondPackage := fmt.Sprintf("%x", sha256.Sum256([]byte("second-package")))
	secondKey := addonhost.Key{InstallID: key.InstallID, Version: key.Version, PackageSHA256: secondPackage}
	host.mu.Lock()
	host.packages[secondKey] = daemonAddonPackage{root: t.TempDir()}
	host.mu.Unlock()
	l.dispatch(frameOf(wire.TypeAddonStop, wire.AddonStop{InstallID: key.InstallID, Version: key.Version, PackageSha256: fixturePackage}))
	if _, present := host.packages[key]; present {
		t.Fatal("stop with old digest kept old package")
	}
	if _, present := host.packages[secondKey]; !present {
		t.Fatal("same-version stop removed a different package")
	}
	fetched, err := l.fetchAddonPackage(t.Context(), wire.AddonPrepare{Artifact: wire.AddonArtifact{URL: "kite-local:fixture", SHA256: first.Sha256}})
	if err != nil || !bytes.Equal(fetched, archive) {
		t.Fatalf("local fetch: %d bytes, %v", len(fetched), err)
	}
	mcpCheckNoErr(os.WriteFile(filepath.Join(folder, "com.lumenlan.kite", "ui", "main.html"), []byte(`<!doctype html><html><body><script src="https://evil.example/x.js"></script></body></html>`), 0600))
	if bad := pack("pack-bad"); bad.Code != "view_invalid" {
		t.Fatalf("invalid view pack = %+v", bad)
	}
	mcpCheckNoErr(os.WriteFile(filepath.Join(folder, "com.lumenlan.kite", "ui", "main.html"), viewBody, 0600))
	if runtime.GOOS != "windows" {
		link := filepath.Join(folder, "linked")
		mcpCheckNoErr(os.Symlink(filepath.Join(folder, "plugin.json"), link))
		if bad := pack("pack-link"); bad.Code != "unreadable" {
			t.Fatalf("symlink pack = %+v", bad)
		}
		mcpCheckNoErr(os.Remove(link))
	}
	localDir := filepath.Join(host.dir, "local")
	activeZip := filepath.Join(localDir, secondPackage+".zip")
	mcpCheckNoErr(os.WriteFile(activeZip, []byte("active"), 0600))
	mcpCheckNoErr(os.Chtimes(activeZip, time.Now().Add(-time.Hour), time.Now().Add(-time.Hour)))
	kept := fmt.Sprintf("%064x", 1)
	now := time.Now()
	for i := 0; i < 12; i++ {
		name := filepath.Join(localDir, fmt.Sprintf("%064x", i+10)+".zip")
		mcpCheckNoErr(os.WriteFile(name, []byte("zip"), 0600))
		mcpCheckNoErr(os.Chtimes(name, now.Add(-time.Duration(20-i)*time.Minute), now.Add(-time.Duration(20-i)*time.Minute)))
	}
	mcpCheckNoErr(os.WriteFile(filepath.Join(localDir, kept+".zip"), []byte("keep"), 0600))
	host.writeLocalKeep(wire.AddonLocalKeep{Packages: []string{kept}})
	if _, err := os.Stat(filepath.Join(localDir, kept+".zip")); err != nil {
		t.Fatalf("keep package removed: %v", err)
	}
	if _, err := os.Stat(activeZip); err != nil {
		t.Fatalf("active package removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(localDir, fmt.Sprintf("%064x", 10)+".zip")); !os.IsNotExist(err) {
		t.Fatalf("oldest unkept package survived: %v", err)
	}
	host.close()
	for _, queue := range []chan daemonAddonJob{host.jobs, host.invokes} {
		for len(queue) < cap(queue) {
			queue <- daemonAddonJob{}
		}
	}
	l.dispatch(invoke)
	select {
	case reply := <-l.send:
		var result wire.AddonResult
		if reply.Decode(&result) != nil || result.Code != "plugin_unavailable" || result.RetryAfterSec != 1 {
			t.Fatalf("full queue result: %#v", result)
		}
	default:
		t.Fatal("full queue blocked the reply")
	}
	busyPackage := fmt.Sprintf("%x", sha256.Sum256([]byte("busy")))
	l.dispatch(frameOf(wire.TypeAddonPrepare, wire.AddonPrepare{InstallID: "ad_busy", PrepareID: "busy", Name: "busy",
		Version: "1.0.0", ManifestSHA256: fmt.Sprintf("%x", sha256.Sum256(nil)), Artifact: wire.AddonArtifact{SHA256: busyPackage}}))
	var busy wire.AddonFailed
	if err := receiveResumeDaemonFrame(t, l, wire.TypeAddonFailed).Decode(&busy); err != nil ||
		busy != (wire.AddonFailed{InstallID: "ad_busy", PrepareID: "busy", Version: "1.0.0", PackageSha256: busyPackage, Code: "host_busy", RetryAfterSec: 1}) {
		t.Fatalf("full queue preparation = %#v, %v", busy, err)
	}
	l.dispatch(frameOf(wire.TypeAddonPack, wire.AddonPack{ReqID: "pack-busy", Path: folder}))
	var busyPack wire.AddonPacked
	if err := receiveResumeDaemonFrame(t, l, wire.TypeAddonPacked).Decode(&busyPack); err != nil || busyPack.Code != "busy" {
		t.Fatalf("full queue pack = %#v, %v", busyPack, err)
	}
	l.dispatch(frameOf(wire.TypeAddonViewGet, wire.AddonViewGet{ReqID: "view-busy", PkgSha256: first.Sha256,
		File: first.Views[0].File, Sha256: first.Views[0].Sha256}))
	var busyView wire.AddonView
	if err := receiveResumeDaemonFrame(t, l, wire.TypeAddonView).Decode(&busyView); err != nil || busyView.Code != "busy" {
		t.Fatalf("full queue view = %#v, %v", busyView, err)
	}
	stop, err := wire.NewFrame(wire.TypeAddonStop, wire.AddonStop{InstallID: key.InstallID, Version: key.Version})
	if err != nil {
		t.Fatal(err)
	}
	l.dispatch(stop)
	if _, present := host.packages[key]; present {
		t.Fatal("full queue blocked plugin stop")
	}
}

const (
	addonFetchFixture = "addon-fetch-fixture"
	// The slash and plus make the escaped forms differ from the raw token.
	addonFetchToken = "test-only-proxy/token+7730"
)

func addonTokenForms() []string {
	return []string{addonFetchToken, url.QueryEscape(addonFetchToken), strings.ReplaceAll(addonFetchToken, "/", `\/`),
		base64.StdEncoding.EncodeToString([]byte(addonFetchToken))}
}

type addonFetchAsk struct {
	Method  string              `json:"method,omitempty"`
	URL     string              `json:"url"`
	Headers map[string][]string `json:"headers,omitempty"`
	Old     bool                `json:"old,omitempty"` // use the ticket of the earlier call
}

type addonFetchScript struct {
	Ask      []addonFetchAsk `json:"ask"`
	Parallel bool            `json:"parallel,omitempty"`
	Leave    bool            `json:"leave,omitempty"` // return while the first request is in flight
	Late     bool            `json:"late,omitempty"`  // also report the request left behind
}

// addonFetchSeen is what the plugin itself observed, checked after decoding so
// that nothing between it and the test can hide a leak.
type addonFetchSeen struct {
	Code     string `json:"code"`
	Status   int    `json:"status"`
	Text     string `json:"text"`
	Location string `json:"location"`
	Leaked   bool   `json:"leaked"`
}

func serveAddonFetchFixture() {
	input := bufio.NewScanner(os.Stdin)
	input.Buffer(make([]byte, 4096), 8<<20)
	output := json.NewEncoder(os.Stdout)
	type message struct {
		ID     json.RawMessage
		Method string
		Params struct {
			Arguments addonFetchScript
			Meta      map[string]struct{ Ticket string } `json:"_meta"`
		}
		Result *struct {
			Status  int
			Headers map[string][]string
			Body    []byte `json:"bodyBase64"`
		}
		Error *struct{ Data struct{ Code string } }
	}
	leaks := func(text string) bool {
		return slices.ContainsFunc(addonTokenForms(), func(form string) bool { return strings.Contains(text, form) })
	}
	replies := map[string]addonFetchSeen{}
	var queued []message
	var previous, left string
	next := 0
	receive := func() (message, bool) {
		if input.Scan() {
			var in message
			if json.Unmarshal(input.Bytes(), &in) != nil {
				os.Exit(2)
			}
			if in.Method != "" {
				// A call must never carry the token.
				if leaks(input.Text()) {
					os.Exit(3)
				}
				return in, true
			}
			var id string
			_ = json.Unmarshal(in.ID, &id)
			var seen addonFetchSeen
			if in.Error != nil {
				seen.Code = in.Error.Data.Code
			} else if in.Result != nil {
				seen.Status, seen.Text = in.Result.Status, string(in.Result.Body)
				headers := fmt.Sprint(in.Result.Headers)
				seen.Location = strings.Join(in.Result.Headers["Location"], "")
				seen.Leaked = leaks(seen.Text) || leaks(headers) || len(in.Result.Headers["Set-Cookie"])+
					len(in.Result.Headers["Www-Authenticate"]) != 0
				if seen.Leaked {
					seen.Text = ""
				}
			}
			replies[id] = seen
			return in, false
		}
		os.Exit(0)
		return message{}, false
	}
	await := func(id string) addonFetchSeen {
		for {
			if seen, ok := replies[id]; ok {
				return seen
			}
			if in, request := receive(); request {
				queued = append(queued, in)
			}
		}
	}
	send := func(ticket string, ask addonFetchAsk) string {
		next++
		id := "ask-" + strconv.Itoa(next)
		if ask.Method == "" {
			ask.Method = http.MethodGet
		}
		_ = output.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": "com.lumenlan.kite/fetch",
			"params": map[string]any{"ticket": ticket, "method": ask.Method, "url": ask.URL, "headers": ask.Headers, "bodyBase64": ""}})
		return id
	}
	for {
		var in message
		if len(queued) > 0 {
			in, queued = queued[0], queued[1:]
		} else if request, ok := receive(); ok {
			in = request
		} else {
			continue
		}
		if in.ID == nil {
			continue
		}
		var result any = map[string]any{}
		switch in.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-06-18"}
		case "tools/call":
			script, ticket := in.Params.Arguments, in.Params.Meta["com.lumenlan.kite/fetch"].Ticket
			var ids []string
			var seen []addonFetchSeen
			for _, ask := range script.Ask {
				use := ticket
				if ask.Old {
					use = previous
				}
				ids = append(ids, send(use, ask))
				if !script.Parallel && !script.Leave {
					seen = append(seen, await(ids[len(ids)-1]))
				}
			}
			switch {
			case script.Leave:
				// The second request is answered once the first reached the service.
				left = ids[0]
				seen = append(seen, await(ids[1]))
			case script.Parallel:
				for _, id := range ids {
					seen = append(seen, await(id))
				}
			}
			if script.Late {
				seen = append(seen, await(left))
			}
			previous = ticket
			exposed := leaks(strings.Join(append(os.Environ(), os.Args...), " "))
			text, _ := json.Marshal(map[string]any{"seen": seen, "exposed": exposed})
			result = map[string]any{"content": []map[string]string{{"type": "text", "text": string(text)}}}
		}
		_ = output.Encode(map[string]any{"jsonrpc": "2.0", "id": in.ID, "result": result})
	}
}

type addonFetchUpstream struct {
	transport *http.Transport
	mu        sync.Mutex
	counts    map[string]int
	full      chan struct{} // closed once eight requests wait at /gate
	arrived   chan struct{} // one value per request reaching /slow
	cancelled chan struct{} // one value per /slow request the host gave up
}

func (u *addonFetchUpstream) count(path string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.counts[path]
}

func newAddonFetchUpstream(t *testing.T) *addonFetchUpstream {
	u := &addonFetchUpstream{counts: map[string]int{}, full: make(chan struct{}),
		arrived: make(chan struct{}, 8), cancelled: make(chan struct{}, 8)}
	echo := func(r *http.Request) string {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		return fmt.Sprintf("plain=hello-fixture custom=%s auth=%s url=%s json=%s b64=%s", r.Header.Get("X-Custom"), token,
			url.QueryEscape(token), strings.ReplaceAll(token, "/", `\/`), base64.StdEncoding.EncodeToString([]byte(token)))
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.counts[r.URL.Path]++
		if r.Host != "api.example.com" {
			u.counts["foreign"]++
		}
		if r.URL.Path == "/gate" && u.counts[r.URL.Path] == 8 {
			close(u.full)
		}
		u.mu.Unlock()
		switch r.URL.Path {
		case "/echo":
			w.Header().Set("X-Echo", r.Header.Get("Authorization"))
			w.Header().Set("Set-Cookie", "session=1")
			w.Header().Set("WWW-Authenticate", "Bearer")
			_, _ = io.WriteString(w, echo(r))
		case "/gzip", "/br":
			w.Header().Set("Content-Encoding", map[string]string{"/gzip": "gzip", "/br": "br"}[r.URL.Path])
			zipper := gzip.NewWriter(w)
			_, _ = io.WriteString(zipper, echo(r))
			_ = zipper.Close()
		case "/redirect":
			http.Redirect(w, r, "https://api.example.com/target", http.StatusFound)
		case "/denied":
			w.WriteHeader(http.StatusUnauthorized)
		case "/gate":
			select {
			case <-u.full:
			case <-r.Context().Done():
			}
		case "/slow":
			u.arrived <- struct{}{}
			<-r.Context().Done()
			u.cancelled <- struct{}{}
		case "/arrived":
			select {
			case <-u.arrived:
			case <-r.Context().Done():
			}
		}
	}))
	t.Cleanup(server.Close)
	u.transport = server.Client().Transport.(*http.Transport).Clone()
	u.transport.DisableCompression = true
	u.transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	return u
}

// checkAddonFetch drives a protocol 1.2 plugin process through the daemon's
// frames: what it may reach, what comes back, and when its ticket dies.
func checkAddonFetch(t *testing.T, l *RelayLink, upstream *addonFetchUpstream, root, name string) {
	t.Helper()
	// A package of any protocol from 1.2 on has its requests sent for it.
	for protocol, proxied := range map[string]bool{"1.1": false, "1.2": true, "1.3": true} {
		dir, plugin := t.TempDir(), []byte(`{"name":"p","version":"1.0.0","extensions":{"com.lumenlan.kite":{"protocol":"`+protocol+`"}}}`)
		if err := errors.Join(os.WriteFile(filepath.Join(dir, "plugin.json"), plugin, 0600),
			os.WriteFile(filepath.Join(dir, "mcp.json"), []byte(`{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{"p":{"type":"stdio","command":"./p"}}}`), 0600)); err != nil {
			t.Fatal(err)
		}
		specs, err := addonhost.PackageServers(dir, dir, "p", "1.0.0", fmt.Sprintf("%x", sha256.Sum256(plugin)))
		if err != nil || specs["p"].Proxy != proxied {
			t.Fatalf("protocol %s: proxy = %v, %v", protocol, specs["p"].Proxy, err)
		}
	}
	host := l.addonHost
	key := addonhost.Key{InstallID: "ad_proxy", Version: "1.0.0", PackageSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("proxy-package")))}
	host.mu.Lock()
	host.packages[key] = daemonAddonPackage{root: t.TempDir(), specs: map[string]addonhost.Spec{"fixture": {
		Root: root, Data: root, Command: "./" + name, Proxy: true,
		Args: []string{"-test.run=^TestLocalAddonCredentialStaysInMemory$", "--", addonFetchFixture},
	}}}
	host.mu.Unlock()
	public, err := base64.StdEncoding.DecodeString(l.addonHostHello().RecipientPK)
	if err != nil {
		t.Fatal(err)
	}
	seal := func(reqID, purpose string) wire.AddonSealedCredentials {
		t.Helper()
		enc, ct, err := secrethpke.Seal(public, []byte(purpose), []byte(reqID+"|"+key.InstallID+"|"+l.bootID), []byte(addonFetchToken))
		if err != nil {
			t.Fatal(err)
		}
		return wire.AddonSealedCredentials{Suite: secrethpke.SuiteID,
			Enc: base64.StdEncoding.EncodeToString(enc), Ct: base64.StdEncoding.EncodeToString(ct)}
	}
	calls := 0
	dispatch := func(script addonFetchScript, timeoutMs int, change func(*wire.AddonInvoke)) string {
		t.Helper()
		calls++
		reqID := "req-proxy-" + strconv.Itoa(calls)
		arguments, err := json.Marshal(script)
		if err != nil {
			t.Fatal(err)
		}
		call := wire.AddonInvoke{ReqID: reqID, InstallID: key.InstallID, Version: key.Version, PackageSha256: key.PackageSHA256,
			Server: "fixture", Tool: "read", Arguments: arguments, TimeoutMs: timeoutMs, BudgetMs: timeoutMs + 5000,
			Fetch: &wire.AddonFetch{Hosts: []string{"api.example.com"}, Header: "Authorization", Prefix: "Bearer ",
				Sealed: seal(reqID, wire.AddonFetchSealInfo)}}
		if change != nil {
			change(&call)
		}
		frame, err := wire.NewFrame(wire.TypeAddonInvoke, call)
		if err != nil {
			t.Fatal(err)
		}
		l.dispatch(frame)
		return reqID
	}
	answer := func(reqID string) (wire.AddonResult, []addonFetchSeen) {
		t.Helper()
		var result wire.AddonResult
		select {
		case frame := <-l.send:
			if frame.Type != wire.TypeAddonResult || frame.Decode(&result) != nil || result.ReqID != reqID {
				t.Fatalf("unexpected frame %s: %s", frame.Type, frame.Payload)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("call %s was not answered", reqID)
		}
		if result.Code != "" {
			return result, nil
		}
		var tool struct{ Content []struct{ Text string } }
		var report struct {
			Seen    []addonFetchSeen
			Exposed bool
		}
		if json.Unmarshal(result.Result, &tool) != nil || len(tool.Content) != 1 ||
			json.Unmarshal([]byte(tool.Content[0].Text), &report) != nil || report.Exposed {
			t.Fatalf("plugin report: %s", result.Result)
		}
		return result, report.Seen
	}
	signal := func(c chan struct{}, what string) {
		t.Helper()
		select {
		case <-c:
		case <-time.After(15 * time.Second):
			t.Fatal(what)
		}
	}
	at := func(path string) addonFetchAsk { return addonFetchAsk{URL: "https://api.example.com" + path} }

	echo := at("/echo")
	echo.Headers = map[string][]string{"X-Custom": {"kept"}}
	override := at("/echo")
	override.Headers = map[string][]string{"authorization": {"Bearer mine"}}
	result, seen := answer(dispatch(addonFetchScript{Ask: []addonFetchAsk{echo, at("/gzip"), at("/br"), at("/redirect"), at("/denied"),
		{URL: "https://other.example.com/echo"}, {URL: "http://api.example.com/echo"}, {URL: "https://api.example.com:8443/echo"},
		override}}, 20000, nil))
	codes := make([]string, len(seen))
	for i, one := range seen {
		codes[i] = one.Code
		if one.Leaked {
			t.Fatalf("request %d gave the plugin the token", i)
		}
	}
	if !slices.Equal(codes, []string{"", "", "fetch_encoding_unsupported", "", "", "fetch_host_denied", "fetch_host_denied",
		"fetch_host_denied", "fetch_request_invalid"}) || !result.CredentialRejected {
		t.Fatalf("codes = %q, rejected = %v", codes, result.CredentialRejected)
	}
	// The readable rest of an echo shows that masking, not loss, removed the token.
	masked := "auth=" + strings.Repeat("*", len(addonFetchToken))
	if !strings.Contains(seen[0].Text, "plain=hello-fixture custom=kept "+masked) || !strings.Contains(seen[1].Text, masked) {
		t.Fatalf("echo = %q, gzip = %q", seen[0].Text, seen[1].Text)
	}
	if seen[3].Status != http.StatusFound || seen[3].Location != "https://api.example.com/target" || seen[4].Status != http.StatusUnauthorized ||
		upstream.count("/echo") != 1 || upstream.count("/target") != 0 || upstream.count("foreign") != 0 {
		t.Fatalf("redirect = %+v, echo requests = %d", seen[3], upstream.count("/echo"))
	}

	burst := addonFetchScript{Parallel: true}
	for range 10 {
		burst.Ask = append(burst.Ask, at("/gate"))
	}
	result, seen = answer(dispatch(burst, 20000, nil))
	busy := 0
	for _, one := range seen {
		if one.Code == "fetch_busy" {
			busy++
		}
	}
	if len(seen) != 10 || busy != 2 || upstream.count("/gate") != 8 || result.CredentialRejected {
		t.Fatalf("burst: %d refused, %d sent", busy, upstream.count("/gate"))
	}

	// A call that returns takes its ticket and its request in flight with it.
	_, _ = answer(dispatch(addonFetchScript{Leave: true, Ask: []addonFetchAsk{at("/slow"), at("/arrived")}}, 20000, nil))
	signal(upstream.cancelled, "request outlived its call")
	old := at("/echo")
	old.Old = true
	_, seen = answer(dispatch(addonFetchScript{Late: true, Ask: []addonFetchAsk{old}}, 20000, nil))
	if len(seen) != 2 || seen[0].Code != "fetch_ticket_invalid" || seen[1].Code != "fetch_ticket_invalid" || upstream.count("/echo") != 1 {
		t.Fatalf("ended tickets: %+v", seen)
	}
	// A request ends before its call does, so the plugin still answers.
	_, seen = answer(dispatch(addonFetchScript{Ask: []addonFetchAsk{at("/slow")}}, 3000, nil))
	signal(upstream.arrived, "slow request never arrived")
	signal(upstream.cancelled, "request outlived its deadline")
	if len(seen) != 1 || seen[0].Code != "fetch_timeout" {
		t.Fatalf("deadline: %+v", seen)
	}

	// Delivered credentials and a host-held token never travel together, and one
	// purpose's envelope does not open as the other's.
	both := dispatch(addonFetchScript{Ask: []addonFetchAsk{at("/echo")}}, 3000, func(call *wire.AddonInvoke) {
		sealed := seal(call.ReqID, "kite-addon-cred/v1")
		call.SealedCredentials = &sealed
	})
	if result, _ = answer(both); result.Code != "mcp_input_invalid" {
		t.Fatalf("both envelopes: %+v", result)
	}
	crossed := dispatch(addonFetchScript{Ask: []addonFetchAsk{at("/echo")}}, 3000, func(call *wire.AddonInvoke) {
		call.Fetch.Sealed = seal(call.ReqID, "kite-addon-cred/v1")
	})
	if result, _ = answer(crossed); result.Code != "plugin_unavailable" || upstream.count("/echo") != 1 {
		t.Fatalf("crossed purpose: %+v", result)
	}

	// Stopping the plugin cancels what it had in flight.
	stopped := dispatch(addonFetchScript{Ask: []addonFetchAsk{at("/slow")}}, 20000, nil)
	signal(upstream.arrived, "slow request never arrived")
	stop, err := wire.NewFrame(wire.TypeAddonStop, wire.AddonStop{InstallID: key.InstallID})
	if err != nil {
		t.Fatal(err)
	}
	l.dispatch(stop)
	signal(upstream.cancelled, "request outlived its process")
	if result, _ = answer(stopped); result.Code != "ops_outcome_unknown" {
		t.Fatalf("stopped call: %+v", result)
	}
}
