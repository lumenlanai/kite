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
				if json.Unmarshal(request.Params.Meta["com.lumenlan.kite/credentials"], &fields) != nil || fields["token"] != secret {
					os.Exit(2)
				}
				result = map[string]any{"content": []map[string]string{{"type": "text", "text": "received " + fields["token"]}}}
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
	l := &RelayLink{ctx: t.Context(), cfg: &Config{}, secretPool: pool, secretGuard: guard, bootID: "fixture-boot",
		connectionGen: 1, tunDone: make(chan struct{}), send: make(chan wire.Frame, 16)}
	l.initAddonHost()
	if l.addonHost == nil {
		t.Fatal("plugin host did not start")
	}
	host := l.addonHost
	host.dir = filepath.Join(root, "plugins")
	t.Cleanup(host.close)
	if runtime.GOOS != "windows" {
		plugin := `{"name":"fixture","version":"1.0.0"}`
		var archive bytes.Buffer
		zipper := zip.NewWriter(&archive)
		files := fstest.MapFS{
			"plugin.json": {Data: []byte(plugin)},
			"mcp.json":    {Data: []byte(`{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{"fixture":{"type":"stdio","command":"./bin/server"}}}`)},
			"bin/server":  {Data: []byte("#!/bin/sh\ntouch \"$PLUGIN_DATA/started\"\nwhile IFS= read -r line; do\ncase \"$line\" in\n*tools/list*) echo '{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"tools\":[{\"name\":\"read\",\"inputSchema\":{}}]}}';;\n*notifications*) ;;\n*initialize*) echo '{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":\"2025-06-18\"}}';;\nesac\ndone\n"), Mode: 0700},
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
	plain := []byte(`{"token":"` + secret + `"}`)
	enc, ct, err := secrethpke.Seal(public, []byte("kite-addon-cred/v1"),
		[]byte("req-fixture|"+key.InstallID+"|"+l.bootID), plain)
	clear(plain)
	if err != nil {
		t.Fatal(err)
	}
	invoke, err := wire.NewFrame(wire.TypeAddonInvoke, wire.AddonInvoke{
		ReqID: "req-fixture", InstallID: key.InstallID, Version: key.Version, Server: "fixture", Tool: "read",
		TimeoutMs: 3000, Arguments: json.RawMessage(`{}`),
		SealedCredentials: &wire.AddonSealedCredentials{Suite: secrethpke.SuiteID,
			Enc: base64.StdEncoding.EncodeToString(enc), Ct: base64.StdEncoding.EncodeToString(ct)},
	})
	if err != nil {
		t.Fatal(err)
	}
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
	stop, err := wire.NewFrame(wire.TypeAddonStop, wire.AddonStop{InstallID: key.InstallID, Version: key.Version})
	if err != nil {
		t.Fatal(err)
	}
	l.dispatch(stop)
	if _, present := host.packages[key]; present {
		t.Fatal("full queue blocked plugin stop")
	}
}
