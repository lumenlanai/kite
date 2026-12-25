package contract_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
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
		p, err := server.New("vellumcloud", "1.0.0", []server.Tool{
			{
				Name: "read",
				Call: func(ctx context.Context, call server.Call) (server.Result, error) {
					if call.Meta[server.MetaFetch] != nil {
						return throughHost(ctx)
					}
					return server.Result{StructuredContent: map[string]json.RawMessage{
						"args": call.Arguments, "fixture": call.Meta["fixture"],
					}}, nil
				},
			},
			{Name: "internal", Call: func(context.Context, server.Call) (server.Result, error) { return server.Result{}, nil }},
			{Name: "confirm", Call: func(context.Context, server.Call) (server.Result, error) { return server.Result{}, nil }},
		})
		if err != nil || p.ServeStdio(context.Background(), os.Stdin, os.Stdout) != nil {
			os.Exit(2)
		}
		os.Exit(0)
	}
	if slices.Contains(os.Args, "invalid-contract-app") {
		contract.Run(t, contract.Options{Root: os.Args[len(os.Args)-1]})
		return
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
		"category":"other","tools":{"read":{"label":{"zh":"读取","en":"Read"},"risk":"read"},"internal":{"label":{"zh":"内部","en":"Internal"},"risk":"read","internal":true},"confirm":{"label":{"zh":"确认","en":"Confirm"},"risk":"write","confirmWrite":true}},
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
	checkProxyDelivery(t, root, plugin)
	// A 1.3 app may use only the tools of the plugins it depends on.
	composed := strings.NewReplacer(`"protocol":"1.1",`, `"protocol":"1.3","description":{"zh":"演示","en":"Demo"},
		"dependencies":[{"plugin":"tracker","minVersion":"1.0.0","tools":["read"],"purpose":{"zh":"读取","en":"Read"}}],`,
		`"uses":["self:*"]`, `"uses":[]`).Replace(plugin)
	if err := os.WriteFile(filepath.Join(root, "plugin.json"), []byte(composed), 0600); err != nil {
		t.Fatal(err)
	}
	contract.Run(t, contract.Options{Root: root})
	if err := os.WriteFile(filepath.Join(root, "plugin.json"), []byte(plugin), 0600); err != nil {
		t.Fatal(err)
	}
	if err := manifest.CheckView(view); err != nil {
		t.Fatalf("valid view rejected: %v", err)
	}
	if manifest.CheckView([]byte(`<!doctype html><html><body><script src="https://evil.example/x.js"></script></body></html>`)) == nil {
		t.Fatal("external script view accepted")
	}
	if manifest.CheckView(bytes.Repeat([]byte("a"), manifest.MaxViewBytes+1)) == nil {
		t.Fatal("oversized view accepted")
	}
	badRoot := t.TempDir()
	badPluginJSON := `{"name":"badapp","version":"1.0.0","extensions":{"com.lumenlan.kite":{
		"protocol":"1.1","toolPrefix":"badapp","displayName":{"en":"Bad App"},"category":"other","tools":{},
		"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"演示","en":"Demo"}}],"entry":"main","uses":["self:*"],"nav":{"default":"shown"}}
	}}}`
	if err := os.WriteFile(filepath.Join(badRoot, "plugin.json"), []byte(badPluginJSON), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badRoot, "mcp.json"), []byte(`{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(badRoot, "com.lumenlan.kite", "ui"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badRoot, "com.lumenlan.kite", "ui", "main.html"),
		[]byte(`<!doctype html><html><body><script src="https://evil.example/x.js"></script></body></html>`), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestContractSuiteAgainstFixture$", "--", "invalid-contract-app", badRoot)
	if err := cmd.Run(); err == nil {
		t.Fatal("contract suite accepted an app view with an external script")
	}
	viewPath := filepath.Join(root, "com.lumenlan.kite", "ui", "main.html")
	runWithView := func(html string) string {
		t.Helper()
		if err := os.WriteFile(viewPath, []byte(html), 0600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(os.Args[0], "-test.run=^TestContractSuiteAgainstFixture$", "-test.v", "--", "invalid-contract-app", root).CombinedOutput()
		if err != nil {
			t.Fatalf("contract suite rejected a valid color view: %v\n%s", err, out)
		}
		return string(out)
	}
	colored := func(n int) string {
		return "<!doctype html><html><head><style>:root{--k-bg:var(--color-background-primary,#fff);--k-fg:#000}" +
			strings.Repeat("a{color:#123456}", n) + "</style></head><body>ok</body></html>"
	}
	if out := runWithView(colored(21)); !strings.Contains(out, "21 hard-coded color constants") {
		t.Fatalf("21 color constants did not warn:\n%s", out)
	}
	if out := runWithView(colored(20)); strings.Contains(out, "hard-coded color constants") {
		t.Fatalf("20 color constants warned:\n%s", out)
	}
	if err := os.WriteFile(viewPath, view, 0600); err != nil {
		t.Fatal(err)
	}
	badPlugin := strings.Replace(plugin, `"uses":["self:*"]`, `"uses":["self:*","hidden"]`, 1)
	if _, err := manifest.Parse([]byte(badPlugin), []byte(mcp)); err == nil {
		t.Fatal("internal tool selector accepted")
	}
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := probe.Addr().String()
	_ = probe.Close()
	prior, _ := os.Getwd()
	_ = os.Chdir(root)
	defer func() { _ = os.Chdir(prior) }()
	toolCalls := map[string]int{}
	callTool := func(name string) func(context.Context, server.Call) (server.Result, error) {
		return func(context.Context, server.Call) (server.Result, error) {
			toolCalls[name]++
			return server.Result{}, nil
		}
	}
	srv, err := server.New("vellumcloud", "1.0.0", []server.Tool{
		{Name: "read", Call: callTool("read")}, {Name: "internal", Call: callTool("internal")},
		{Name: "confirm", Call: callTool("confirm")}, {Name: "undeclared", Call: callTool("undeclared")},
	})
	if err != nil {
		t.Fatal(err)
	}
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
	_, port, _ := net.SplitHostPort(address)
	for _, path := range []string{"/app/", "/app/view/main"} {
		for host, want := range map[string]int{address: http.StatusOK, "localhost:" + port: http.StatusOK,
			"other.example:" + port: http.StatusForbidden, "*": http.StatusForbidden} {
			request, err := http.NewRequest(http.MethodGet, "http://"+address+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			request.Host = host
			page, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			_ = page.Body.Close()
			if page.StatusCode != want {
				t.Fatalf("devhost %s for host %q = %d", path, host, page.StatusCode)
			}
			if got := page.Header.Get("Content-Security-Policy"); path == "/app/" && want == http.StatusOK && got != "frame-src 'self'" {
				t.Fatalf("devhost page lets its frame open %q", got)
			}
		}
	}
	devRPC := func(method, tool string) string {
		t.Helper()
		params := map[string]any{}
		if tool != "" {
			params = map[string]any{"name": tool, "arguments": map[string]any{}}
		}
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		request, err := http.NewRequest(http.MethodPost, "http://"+address+"/mcp", bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		reply, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer reply.Body.Close()
		out, _ := io.ReadAll(reply.Body)
		return string(out)
	}
	listed := devRPC("tools/list", "")
	if !strings.Contains(listed, `"name":"read"`) || !strings.Contains(listed, `"name":"confirm"`) ||
		strings.Contains(listed, `"name":"internal"`) || strings.Contains(listed, `"name":"undeclared"`) {
		t.Fatalf("devhost tools/list did not filter by manifest: %s", listed)
	}
	for _, name := range []string{"internal", "undeclared", "confirm"} {
		result := devRPC("tools/call", name)
		if !strings.Contains(result, `"error"`) || toolCalls[name] != 0 {
			t.Fatalf("devhost called %s before allowing it: %s", name, result)
		}
	}
	if result := devRPC("tools/call", "read"); !strings.Contains(result, `"result"`) || toolCalls["read"] != 1 {
		t.Fatalf("devhost read call: %s", result)
	}
}

// throughHost is the fixture's tool under proxy delivery: it reads one answer
// through the host and reports what it was told.
func throughHost(ctx context.Context) (server.Result, error) {
	client := &http.Client{Transport: server.Transport(ctx)}
	response, err := client.Get("https://api.example.com/user")
	if err != nil {
		return server.Result{}, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	_, denied := client.Get("https://other.example.com/user")
	var refused *server.FetchError
	if err != nil || !errors.As(denied, &refused) {
		return server.Result{}, errors.Join(err, errors.New("undeclared host was not refused"))
	}
	return server.Result{StructuredContent: map[string]any{"body": string(body), "refused": refused.Code()}}, nil
}

// checkProxyDelivery runs the contract with the fixture republished as 1.2.
func checkProxyDelivery(t *testing.T, root, plugin string) {
	t.Helper()
	proxied := strings.Replace(plugin, `"protocol":"1.1",`, `"protocol":"1.2","hosts":["api.example.com"],
		"connect":{"site":{"id":"vellum","name":{"en":"Vellum"}},"methods":[{"id":"token","type":"secret","label":{"en":"Token"},
		"credentialType":"api_token","fields":[{"key":"token","label":{"en":"Token"},"secret":true,"vaultField":"secret"}],
		"delivery":{"mode":"proxy","hosts":["api.example.com"],"header":{"name":"Authorization","prefix":"Bearer ","field":"token"}}}]},`, 1)
	file := filepath.Join(root, "plugin.json")
	if err := os.WriteFile(file, []byte(proxied), 0600); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.WriteFile(file, []byte(plugin), 0600) }()
	sent := 0
	contract.Run(t, contract.Options{Root: root, Upstream: roundTrip(func(r *http.Request) (*http.Response, error) {
		sent++
		echo := "for " + r.Header.Get("Authorization")
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(echo))}, nil
	}), Calls: []contract.Call{{Server: "vellumcloud", Tool: "read", Check: func(t *testing.T, result json.RawMessage, err error) {
		t.Helper()
		if err != nil || !strings.Contains(string(result), `"body":"for Bearer **********************"`) ||
			!strings.Contains(string(result), `"refused":"fetch_host_denied"`) {
			t.Fatalf("proxied call: %s %v", result, err)
		}
	}}}})
	if sent != 1 {
		t.Fatalf("upstream requests = %d", sent)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
