package contract_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/pluginsdk/contract"
	"github.com/lumenlanai/kite/pluginsdk/devhost"
	"github.com/lumenlanai/kite/pluginsdk/manifest"
	"github.com/lumenlanai/kite/pluginsdk/server"
)

// C22 builds the package fixture in the test and runs the real stdio contract.
func TestContractSuiteAgainstFixture(t *testing.T) {
	const fixture = "vellumcloud-contract-fixture"
	if slices.Contains(os.Args, fixture) {
		wd, err := os.Getwd()
		data, dataErr := filepath.EvalSymlinks(os.Getenv("PLUGIN_DATA"))
		if err != nil || dataErr != nil || wd != data ||
			os.Args[len(os.Args)-1] != os.Getenv("PLUGIN_ROOT") {
			os.Exit(2)
		}
		p, err := server.New("vellumcloud", "1.0.0", []server.Tool{{
			Name: "read",
			Call: func(_ context.Context, call server.Call) (server.Result, error) {
				return server.Result{StructuredContent: map[string]json.RawMessage{
					"args": call.Arguments, "fixture": call.Meta["fixture"],
				}}, nil
			},
		}})
		if err != nil || p.ServeStdio(context.Background(), os.Stdin, os.Stdout) != nil {
			os.Exit(2)
		}
		os.Exit(0)
	}

	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	name := "server"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "bin", name)
	if err := os.Link(exe, destination); err != nil {
		data, err := os.ReadFile(exe)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(destination, data, 0700); err != nil {
			t.Fatal(err)
		}
	}
	plugin := `{"name":"vellumcloud","version":"1.0.0","extensions":{"com.lumenlan.kite":{
		"protocol":"1.1","toolPrefix":"vellumcloud","displayName":{"en":"Vellum Cloud"},
		"category":"other","tools":{"read":{"label":{"zh":"读取","en":"Read"},"risk":"read"}},
		"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"演示","en":"Demo"}}],"entry":"main","uses":["self:*"],"nav":{"default":"shown"}}
	}}}`
	if err := os.WriteFile(filepath.Join(root, "plugin.json"), []byte(plugin), 0600); err != nil {
		t.Fatal(err)
	}
	view := []byte(`<!doctype html><html><body>ok</body></html>`)
	if err := os.MkdirAll(filepath.Join(root, "com.lumenlan.kite", "ui"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "com.lumenlan.kite", "ui", "main.html"), view, 0600); err != nil {
		t.Fatal(err)
	}
	mcp := `{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{"vellumcloud":{"type":"stdio","command":"./bin/` + name + `",
		"args":["-test.run=^TestContractSuiteAgainstFixture$","--","` + fixture + `","${PLUGIN_ROOT}"],
		"cwd":"${PLUGIN_DATA}"
	}}}`
	if err := os.WriteFile(filepath.Join(root, "mcp.json"), []byte(mcp), 0600); err != nil {
		t.Fatal(err)
	}
	contract.Run(t, contract.Options{Root: root, Calls: []contract.Call{{
		Server: "vellumcloud", Tool: "read", Arguments: json.RawMessage(`{"ready":true}`),
		Meta: map[string]json.RawMessage{"fixture": json.RawMessage(`"fixture-only"`)},
		Check: func(t *testing.T, result json.RawMessage, err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			var observed struct {
				Structured struct {
					Args    struct{ Ready bool }
					Fixture string
				} `json:"structuredContent"`
			}
			if json.Unmarshal(result, &observed) != nil || !observed.Structured.Args.Ready || observed.Structured.Fixture != "fixture-only" {
				t.Fatalf("unexpected call result: %s", result)
			}
		},
	}}})
	if err := manifest.CheckView(view); err != nil {
		t.Fatalf("valid view rejected: %v", err)
	}
	if manifest.CheckView([]byte(`<!doctype html><html><body><script src="https://evil.example/x.js"></script></body></html>`)) == nil {
		t.Fatal("external script view accepted")
	}
	if manifest.CheckView(bytes.Repeat([]byte("a"), manifest.MaxViewBytes+1)) == nil {
		t.Fatal("oversized view accepted")
	}
	badPlugin := strings.Replace(plugin, `"tools":{"read":{"label":{"zh":"读取","en":"Read"},"risk":"read"}}`,
		`"tools":{"read":{"label":{"zh":"读取","en":"Read"},"risk":"read"},"hidden":{"label":{"zh":"内部","en":"Internal"},"risk":"read","internal":true}}`, 1)
	badPlugin = strings.Replace(badPlugin, `"uses":["self:*"]`, `"uses":["self:*","hidden"]`, 1)
	if _, err := manifest.Parse([]byte(badPlugin), []byte(mcp)); err == nil {
		t.Fatal("internal tool selector accepted")
	}
	// devhost serves the same headers as the host view route from the current package root.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := probe.Addr().String()
	_ = probe.Close()
	prior, _ := os.Getwd()
	_ = os.Chdir(root)
	defer func() { _ = os.Chdir(prior) }()
	srv, _ := server.New("vellumcloud", "1.0.0", nil)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = devhost.Serve(ctx, address, srv) }()
	deadline := time.Now().Add(3 * time.Second)
	var resp *http.Response
	for time.Now().Before(deadline) {
		resp, err = http.Get("http://" + address + "/app/view/main")
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	defer cancel()
	if err != nil || resp == nil {
		t.Fatalf("devhost did not start: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	wantHeaders := map[string]string{"Content-Type": "text/html; charset=utf-8", "X-Content-Type-Options": "nosniff",
		"Cache-Control": "no-store", "Referrer-Policy": "no-referrer", "Cross-Origin-Resource-Policy": "same-origin",
		"Permissions-Policy": "camera=(), microphone=(), geolocation=(), clipboard-read=(), payment=(), usb=()"}
	for key, want := range wantHeaders {
		if resp.Header.Get(key) != want {
			t.Fatalf("devhost %s = %q", key, resp.Header.Get(key))
		}
	}
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, view) ||
		!strings.Contains(resp.Header.Get("Content-Security-Policy"), "sandbox allow-scripts") {
		t.Fatalf("devhost app view response: %d %v", resp.StatusCode, resp.Header)
	}

}
