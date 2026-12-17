package daemon

import (
	"archive/zip"
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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
	if slices.Contains(os.Args, reentry) {
		scanner := bufio.NewScanner(os.Stdin)
		write := json.NewEncoder(os.Stdout)
		for scanner.Scan() {
			var request struct {
				ID     uint64
				Method string
				Params struct {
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
	if err := errors.Join(err, os.MkdirAll(stale, 0o700)); err != nil {
		t.Fatal(err)
	}
	l := &RelayLink{ctx: t.Context(), cfg: &Config{}, secretPool: pool, secretGuard: guard, bootID: "fixture-boot",
		connectionGen: 1, tunDone: make(chan struct{}), send: make(chan wire.Frame, 16)}
	l.initAddonHost()
	if l.addonHost == nil {
		t.Fatal("plugin host did not start")
	}
	host := l.addonHost
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("leftover package directory survived start: %v", err)
	}
	host.dir = filepath.Join(root, "plugins")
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
			!slices.Equal(inventory.Held, []wire.AddonHeld{{InstallID: prep.InstallID, Version: prep.Version}}) ||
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
	key := addonhost.Key{InstallID: "ad_fixture", Version: "1.0.0"}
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
		ReqID: "req-fixture", InstallID: key.InstallID, Version: key.Version, Server: "fixture", Tool: "read",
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
	l.dispatch(invoke)
	select {
	case reply := <-l.send:
		var result wire.AddonResult
		if reply.Type != wire.TypeAddonResult || reply.Decode(&result) != nil || result.Code != "" ||
			bytes.Contains(reply.Payload, []byte(secret)) || !bytes.Contains(result.Result, []byte("received "+secretguard.Mask)) {
			t.Fatalf("expected a masked plugin result, got frame %s with code %q", reply.Type, result.Code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("plugin invocation did not complete")
	}
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || path == target {
			return err
		}
		body, err := os.ReadFile(path)
		if err == nil && bytes.Contains(body, []byte(secret)) {
			t.Fatalf("plugin credential was written to %s", path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	host.close()
	for len(host.jobs) < cap(host.jobs) {
		host.jobs <- daemonAddonJob{}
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
	l.dispatch(frameOf(wire.TypeAddonPrepare, wire.AddonPrepare{InstallID: "ad_busy", PrepareID: "busy", Name: "busy",
		Version: "1.0.0", ManifestSHA256: fmt.Sprintf("%x", sha256.Sum256(nil))}))
	var busy wire.AddonFailed
	if err := receiveResumeDaemonFrame(t, l, wire.TypeAddonFailed).Decode(&busy); err != nil ||
		busy != (wire.AddonFailed{InstallID: "ad_busy", PrepareID: "busy", Version: "1.0.0", Code: "host_busy", RetryAfterSec: 1}) {
		t.Fatalf("full queue preparation = %#v, %v", busy, err)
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
