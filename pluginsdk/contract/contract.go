// Package contract checks a built plugin's stdio protocol and tool declarations.
package contract

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lumenlanai/kite/pluginsdk/internal/hostfetch"
	"github.com/lumenlanai/kite/pluginsdk/manifest"
	"github.com/lumenlanai/kite/pluginsdk/server"
)

type Options struct {
	Root  string
	Calls []Call
	// Upstream stands in for the service of a plugin with proxy delivery: it
	// receives the requests with a fixture token added. Nothing reaches the
	// network, and without it every such request fails.
	Upstream http.RoundTripper
}

// fixtureToken is the only token the suite ever adds to a request.
const fixtureToken = "contract-fixture-token"

type Call struct {
	Server, Tool string
	Arguments    json.RawMessage
	Meta         map[string]json.RawMessage
	Check        func(t *testing.T, result json.RawMessage, err error)
}

const (
	protocolVersion = "2025-06-18"
	initializeTime  = 10 * time.Second
)

// Run validates the manifest, exercises each local server, and runs Calls in order.
func Run(t *testing.T, o Options) {
	t.Helper()
	root, err := filepath.EvalSymlinks(o.Root)
	if err != nil {
		t.Fatal(err)
	}
	root, err = filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	pluginJSON, err := os.ReadFile(filepath.Join(root, "plugin.json"))
	if err != nil {
		t.Fatal(err)
	}
	mcpJSON, err := os.ReadFile(filepath.Join(root, "mcp.json"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Parse(pluginJSON, mcpJSON)
	if err != nil {
		t.Fatalf("invalid plugin package: %v", err)
	}
	checkAppSection(t, root, m)

	data := t.TempDir()
	servers := make(map[string]*process)
	for _, name := range slices.Sorted(maps.Keys(m.Servers)) {
		spec := m.Servers[name]
		if spec.Command == "" {
			continue
		}
		p, err := start(root, data, spec)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		t.Cleanup(func() { p.close(t, name) })
		servers[name] = p
		if grant, ok := hostfetch.ForManifest(m); ok {
			p.answerFetch(grant, o.Upstream)
		}
		inspect(t, name, m, p)
	}
	for _, call := range o.Calls {
		p := servers[call.Server]
		if p == nil {
			t.Fatalf("call targets an unknown or remote server %q", call.Server)
		}
		budget := manifest.DefaultTimeoutSec
		if tool, ok := m.Tools[call.Tool]; ok {
			budget = tool.TimeoutSec
		}
		args := call.Arguments
		if len(args) == 0 {
			args = json.RawMessage(`{}`)
		}
		meta := call.Meta
		if p.fetch.Load() != nil {
			meta = maps.Clone(meta)
			if meta == nil {
				meta = map[string]json.RawMessage{}
			}
			meta[server.MetaFetch] = json.RawMessage(`{"ticket":"contract"}`)
		}
		result, err := p.rpc(time.Duration(budget)*time.Second, "tools/call", map[string]any{
			"name": call.Tool, "arguments": args, "_meta": meta,
		})
		if call.Check != nil {
			call.Check(t, result, err)
		} else if err != nil {
			t.Fatalf("%s/%s: %v", call.Server, call.Tool, err)
		}
	}
}

func inspect(t *testing.T, name string, m *manifest.Manifest, p *process) {
	t.Helper()
	raw, err := p.rpc(initializeTime, "initialize", map[string]any{
		"protocolVersion": protocolVersion, "capabilities": map[string]any{},
		"clientInfo": map[string]string{"name": "pluginsdk-contract", "version": "1"},
	})
	var welcome struct {
		Protocol string `json:"protocolVersion"`
	}
	if err != nil || json.Unmarshal(raw, &welcome) != nil || welcome.Protocol != protocolVersion {
		t.Fatalf("%s: initialize failed: %v", name, err)
	}
	if err := p.send(initializeTime, request{JSONRPC: "2.0", Method: "notifications/initialized"}); err != nil {
		t.Fatalf("%s: initialized notification: %v", name, err)
	}
	raw, err = p.rpc(initializeTime, "tools/list", nil)
	var list struct {
		Tools []struct {
			Name   string          `json:"name"`
			Schema json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
		NextCursor string `json:"nextCursor"`
	}
	if err != nil || json.Unmarshal(raw, &list) != nil || list.Tools == nil || list.NextCursor != "" {
		t.Fatalf("%s: invalid tools/list: %v", name, err)
	}
	expected := make(map[string]bool)
	for toolName, tool := range m.Tools {
		if tool.Server == name {
			expected[toolName] = true
		}
	}
	for _, tool := range list.Tools {
		if !expected[tool.Name] {
			t.Fatalf("%s: unexpected or duplicate tool %q", name, tool.Name)
		}
		delete(expected, tool.Name)
		var schema struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(tool.Schema, &schema) != nil || schema.Type != "object" {
			t.Fatalf("%s/%s: inputSchema must describe an object", name, tool.Name)
		}
	}
	if len(expected) != 0 {
		t.Fatalf("%s: missing tools %v", name, slices.Sorted(maps.Keys(expected)))
	}
	_, err = p.rpc(initializeTime, "tools/call", map[string]any{
		"name": "pluginsdk-contract.missing-tool", "arguments": map[string]any{},
	})
	var rejected *rpcError
	if !errors.As(err, &rejected) {
		t.Fatalf("%s: missing tool should yield a JSON-RPC error, got %v", name, err)
	}
	if _, err := p.rpc(initializeTime, "ping", nil); err != nil {
		t.Fatalf("%s: ping after tool rejection: %v", name, err)
	}
}

type request struct {
	JSONRPC string `json:"jsonrpc"`
	ID      uint64 `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      uint64          `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("JSON-RPC error %d", e.Code) }

type process struct {
	cancel    context.CancelFunc
	stdin     io.WriteCloser
	write     *json.Encoder
	responses chan response
	exited    chan error
	id        uint64
	// writing serialises calls and answers to the plugin's own requests.
	writing sync.Mutex
	fetch   atomic.Pointer[server.Fetcher]
}

func (p *process) encode(value any) error {
	p.writing.Lock()
	defer p.writing.Unlock()
	return p.write.Encode(value)
}

func (p *process) answerFetch(grant hostfetch.Grant, upstream http.RoundTripper) {
	fetch := server.Fetcher(func(ctx context.Context, request server.FetchRequest) (server.FetchResponse, error) {
		return hostfetch.Do(ctx, grant, fixtureToken, request, upstream)
	})
	p.fetch.Store(&fetch)
}

// serveFetch answers line when it is a request from the plugin to its host.
func (p *process) serveFetch(ctx context.Context, line []byte) bool {
	var in struct {
		ID     string              `json:"id"`
		Method string              `json:"method"`
		Params server.FetchRequest `json:"params"`
	}
	fetch := p.fetch.Load()
	if fetch == nil || json.Unmarshal(line, &in) != nil || in.Method != server.MetaFetch || in.ID == "" {
		return false
	}
	reply := map[string]any{"jsonrpc": "2.0", "id": in.ID}
	result, err := (*fetch)(ctx, in.Params)
	var failed *server.FetchError
	switch {
	case errors.As(err, &failed):
		reply["error"] = map[string]any{"code": -32050, "message": failed.Reason, "data": map[string]string{"code": failed.Reason}}
	default:
		reply["result"] = result
	}
	_ = p.encode(reply)
	return true
}

func start(root, data string, spec manifest.Server) (*process, error) {
	relative, ok := strings.CutPrefix(spec.Command, "./")
	if !ok {
		return nil, errors.New("invalid local plugin command")
	}
	executable, err := resolve(root, relative)
	if err != nil {
		return nil, err
	}
	cwd := root
	if spec.Cwd != "" && spec.Cwd != "${PLUGIN_ROOT}" {
		base, suffix := root, strings.TrimPrefix(spec.Cwd, "./")
		switch {
		case spec.Cwd == "${PLUGIN_DATA}":
			base, suffix = data, "."
		case strings.HasPrefix(spec.Cwd, "${PLUGIN_DATA}/"):
			base, suffix = data, strings.TrimPrefix(spec.Cwd, "${PLUGIN_DATA}/")
		case strings.HasPrefix(spec.Cwd, "${PLUGIN_ROOT}/"):
			suffix = strings.TrimPrefix(spec.Cwd, "${PLUGIN_ROOT}/")
		}
		cwd, err = resolve(base, suffix)
		if err != nil {
			return nil, err
		}
	}
	data, err = filepath.Abs(data)
	if err != nil {
		return nil, err
	}
	expand := strings.NewReplacer("${PLUGIN_ROOT}", root, "${PLUGIN_DATA}", data)
	args := make([]string, len(spec.Args))
	for i, arg := range spec.Args {
		args[i] = expand.Replace(arg)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Dir = cwd
	home, _ := os.UserHomeDir()
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "PLUGIN_ROOT=" + root, "PLUGIN_DATA=" + data}
	cmd.WaitDelay = time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	// A separate pipe lets Wait run concurrently with the read loop.
	stdout, writer, err := os.Pipe()
	if err != nil {
		cancel()
		_ = stdin.Close()
		return nil, err
	}
	cmd.Stdout = writer
	err = cmd.Start()
	_ = writer.Close()
	if err != nil {
		cancel()
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	p := &process{cancel: cancel, stdin: stdin, write: json.NewEncoder(stdin),
		responses: make(chan response), exited: make(chan error, 1)}
	go func() {
		defer close(p.responses)
		defer stdout.Close()
		stopClose := context.AfterFunc(ctx, func() { _ = stdout.Close() })
		defer stopClose()
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 4096), server.MaxFrameBytes)
		for scanner.Scan() {
			if p.serveFetch(ctx, scanner.Bytes()) {
				continue
			}
			var r response
			if json.Unmarshal(scanner.Bytes(), &r) != nil {
				return
			}
			if r.ID != 0 {
				select {
				case p.responses <- r:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	go func() { p.exited <- cmd.Wait() }()
	return p, nil
}

func resolve(root, relative string) (string, error) {
	name := filepath.FromSlash(relative)
	if !filepath.IsLocal(name) {
		return "", errors.New("plugin path escapes its root")
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(root, name))
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil || !filepath.IsLocal(rel) {
		return "", errors.New("plugin path escapes its root")
	}
	return resolved, nil
}

func (p *process) send(timeout time.Duration, req request) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return p.sendBefore(ctx, req)
}

func (p *process) sendBefore(ctx context.Context, req request) error {
	done := make(chan error, 1)
	go func() { done <- p.encode(req) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		p.cancel()
		_ = p.stdin.Close()
		<-done
		return ctx.Err()
	}
}

func (p *process) rpc(timeout time.Duration, method string, params any) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	p.id++
	if err := p.sendBefore(ctx, request{JSONRPC: "2.0", ID: p.id, Method: method, Params: params}); err != nil {
		return nil, err
	}
	select {
	case r, ok := <-p.responses:
		if !ok || r.JSONRPC != "2.0" || r.ID != p.id || (r.Error == nil) == (len(r.Result) == 0) {
			return nil, errors.New("invalid JSON-RPC response")
		}
		if r.Error != nil {
			return nil, r.Error
		}
		return r.Result, nil
	case <-ctx.Done():
		p.cancel()
		return nil, ctx.Err()
	}
}

func (p *process) close(t *testing.T, name string) {
	t.Helper()
	defer p.cancel()
	_ = p.stdin.Close()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case err := <-p.exited:
		if err != nil {
			t.Errorf("%s: plugin exit: %v", name, err)
		}
	case <-timer.C:
		p.cancel()
		<-p.exited
		t.Errorf("%s: plugin did not exit after closing stdin", name)
	}
}

const maxHardCodedColors = 20

var (
	// Token definitions (--k-bg: var(--color-background-primary, #fff)) and var() fallbacks are the
	// sanctioned way to carry a default, so they are not counted as hard-coded colors.
	colorTokenDeclaration = regexp.MustCompile(`--[\w-]+\s*:[^;}]*`)
	colorVarFallback      = regexp.MustCompile(`(?i)var\(\s*--[\w-]+\s*,[^)]*\)`)
	colorConstant         = regexp.MustCompile(`(?i)(?:^|[^\w&#])#(?:[0-9a-f]{8}|[0-9a-f]{6}|[0-9a-f]{4}|[0-9a-f]{3})\b|\b(?:rgba?|hsla?|hwb|lab|lch|oklab|oklch)\(`)
)

// hardCodedColors counts color literals in a view that bypass the theme tokens.
func hardCodedColors(body []byte) int {
	text := colorTokenDeclaration.ReplaceAllString(string(body), "")
	text = colorVarFallback.ReplaceAllString(text, "")
	return len(colorConstant.FindAllStringIndex(text, -1))
}

// appSelfSelectors only touch the application itself, so any publisher may
// declare them.
var appSelfSelectors = map[string]bool{
	"kite:kite_get_app_data": true, "kite:get_app_data": true,
	"kite:kite_set_app_data": true, "kite:set_app_data": true,
	"kite:kite_get_plugin": true, "kite:get_plugin": true,
}

func checkAppSection(t *testing.T, root string, m *manifest.Manifest) {
	t.Helper()
	if m.App == nil {
		return
	}
	for _, view := range m.App.Views {
		resolved, err := resolve(root, view.File)
		if err != nil {
			t.Fatalf("app view %s: %v", view.Name, err)
		}
		body, err := os.ReadFile(resolved)
		if err != nil {
			t.Fatalf("app view %s: %v", view.Name, err)
		}
		if err := manifest.CheckView(body); err != nil {
			t.Fatalf("app view %s: %v", view.Name, err)
		}
		if n := hardCodedColors(body); n > maxHardCodedColors {
			t.Logf("warning: app view %s has %d hard-coded color constants (more than %d); take colors from --k-* tokens or the standard host variables so both themes stay readable",
				view.Name, n, maxHardCodedColors)
		}
	}
	expanded := make(map[string]bool)
	self := 0
	for _, selector := range m.App.Uses {
		switch {
		case selector == "self:*":
			for name, tool := range m.Tools {
				if !tool.Internal {
					expanded[name] = true
				}
			}
		case appSelfSelectors[selector]:
			self++
		case strings.HasPrefix(selector, "kite:") || strings.HasPrefix(selector, "category:"):
			t.Fatalf("third-party app uses %q", selector)
		default:
			tool, found := m.Tools[selector]
			if !found || tool.Internal {
				t.Fatalf("app uses invalid tool %q", selector)
			}
			expanded[selector] = true
		}
	}
	if len(expanded) == 0 && self == 0 && len(m.Dependencies)+len(m.App.Permissions) == 0 {
		t.Fatalf("app uses expands to no tools")
	}
	for name := range expanded {
		tool := m.Tools[name]
		if tool.Risk == "" || tool.Risk == "unrated" || strings.TrimSpace(tool.Label.ZH) == "" || strings.TrimSpace(tool.Label.EN) == "" {
			t.Fatalf("app tool %s needs a risk and zh/en labels", name)
		}
	}
}
