// Package devhost exposes a developer's plugin tools on a loopback MCP URL.
package devhost

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lumenlanai/kite/pluginsdk/manifest"
	"github.com/lumenlanai/kite/pluginsdk/server"
)

// Serve runs a stateless streamable HTTP endpoint at /mcp on a loopback address.
func Serve(ctx context.Context, address string, plugin *server.Server) error {
	if address == "" {
		address = "127.0.0.1:18792"
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.IsLoopback() || plugin == nil {
		return errors.New("a loopback address and plugin server are required")
	}
	views, entry, rules := devHostViews()
	tokenBytes := make([]byte, 16)
	if _, err := rand.Read(tokenBytes); err != nil {
		return err
	}
	confirmToken := hex.EncodeToString(tokenBytes)
	confirmJSON, _ := json.Marshal(rules.confirm)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /app/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/app/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		// The frame opens addresses of this host only.
		w.Header().Set("Content-Security-Policy", "frame-src 'self'")
		_ = devHostPage.Execute(w, map[string]any{
			"Entry": entry, "ConfirmTools": template.JS(confirmJSON), "ConfirmToken": confirmToken,
		})
	})
	mux.HandleFunc("GET /app/view/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		body, found := views[name]
		if !found {
			http.NotFound(w, r)
			return
		}
		setDevHostViewHeaders(w)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})
	mux.HandleFunc("POST /mcp", func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" &&
			origin != "http://"+r.Host {
			http.Error(w, "Origin forbidden", http.StatusForbidden)
			return
		}
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "application/json" {
			http.Error(w, "Expected application/json", http.StatusUnsupportedMediaType)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, server.MaxRequestBytes))
		defer clear(body)
		if err != nil {
			http.Error(w, "Unable to read request", http.StatusBadRequest)
			return
		}
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if json.Unmarshal(body, &request) == nil && request.Method == "tools/call" {
			if !rules.allowed[request.Params.Name] {
				writeDevHostRPCError(w, request.ID, -32003, "app_tool_undeclared", "app_tool_undeclared")
				return
			}
			if rules.confirm[request.Params.Name] && r.Header.Get("X-Kite-Devhost-Confirm") != confirmToken {
				writeDevHostRPCError(w, request.ID, -32001, "Rejected", "ops_call_rejected")
				return
			}
		}
		response := plugin.Handle(devHostFetch(r.Context()), body)
		if response == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if request.Method == "tools/list" {
			response = filterDevHostTools(response, rules.allowed)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(response)
		clear(response)
	})
	svc := &http.Server{
		Addr: address, Handler: devHostOnly(ip, mux), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 30 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	defer listener.Close()
	stop := context.AfterFunc(ctx, func() { _ = svc.Close() })
	defer stop()
	if err := svc.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// devHostOnly serves requests addressed to the loopback address itself or to
// localhost, so a page on another name that resolves here gets nothing.
func devHostOnly(ip netip.Addr, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil { // no port
			host = strings.TrimSuffix(strings.TrimPrefix(r.Host, "["), "]")
		}
		if requested, err := netip.ParseAddr(host); (err != nil || requested != ip) && !strings.EqualFold(host, "localhost") {
			http.Error(w, "Host forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type devHostRules struct {
	allowed map[string]bool
	confirm map[string]bool
}

func devHostViews() (map[string][]byte, string, devHostRules) {
	views := make(map[string][]byte)
	entry := ""
	rules := devHostRules{allowed: make(map[string]bool), confirm: make(map[string]bool)}
	root, err := os.Getwd()
	if err != nil {
		return views, entry, rules
	}
	pluginJSON, err := os.ReadFile(filepath.Join(root, "plugin.json"))
	if err != nil {
		return views, entry, rules
	}
	mcpJSON, _ := os.ReadFile(filepath.Join(root, "mcp.json"))
	if len(mcpJSON) == 0 {
		mcpJSON = []byte(`{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{}}`)
	}
	m, err := manifest.Parse(pluginJSON, mcpJSON)
	if err != nil || m.App == nil {
		return views, entry, rules
	}
	entry = m.App.Entry
	for _, selector := range m.App.Uses {
		switch {
		case selector == "self:*":
			for name, definition := range m.Tools {
				if !definition.Internal {
					rules.allowed[name] = true
				}
			}
		case strings.HasPrefix(selector, "kite:"), strings.HasPrefix(selector, "category:"):
		default:
			if definition, ok := m.Tools[selector]; ok && !definition.Internal {
				rules.allowed[selector] = true
			}
		}
	}
	for name := range rules.allowed {
		definition := m.Tools[name]
		if definition.ConfirmWrite || definition.Risk != "read" {
			rules.confirm[name] = true
		}
	}
	for _, view := range m.App.Views {
		clean := filepath.Clean(filepath.FromSlash(view.File))
		if !filepath.IsLocal(clean) {
			continue
		}
		body, err := os.ReadFile(filepath.Join(root, clean))
		if err != nil || manifest.CheckView(body) != nil {
			continue
		}
		views[view.Name] = body
	}
	return views, entry, rules
}

func writeDevHostRPCError(w http.ResponseWriter, id json.RawMessage, code int, message, problem string) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": id,
		"error": map[string]any{"code": code, "message": message, "data": map[string]string{"code": problem}},
	})
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func filterDevHostTools(response []byte, allowed map[string]bool) []byte {
	var message map[string]json.RawMessage
	if json.Unmarshal(response, &message) != nil {
		return response
	}
	rawResult, ok := message["result"]
	if !ok {
		return response
	}
	var result map[string]json.RawMessage
	if json.Unmarshal(rawResult, &result) != nil {
		return response
	}
	rawTools, ok := result["tools"]
	if !ok {
		return response
	}
	var tools []json.RawMessage
	if json.Unmarshal(rawTools, &tools) != nil {
		return response
	}
	filtered := make([]json.RawMessage, 0, len(tools))
	for _, raw := range tools {
		var item struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(raw, &item) == nil && allowed[item.Name] {
			filtered = append(filtered, raw)
		}
	}
	encodedTools, err := json.Marshal(filtered)
	if err != nil {
		return response
	}
	result["tools"] = encodedTools
	message["result"], err = json.Marshal(result)
	if err != nil {
		return response
	}
	filteredResponse, err := json.Marshal(message)
	if err != nil {
		return response
	}
	return filteredResponse
}

func setDevHostViewHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; "+
		"img-src data: blob:; font-src data:; media-src data: blob:; connect-src 'none'; frame-src 'none'; worker-src 'none'; "+
		"object-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'self'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), clipboard-read=(), payment=(), usb=()")
}

var devHostPage = template.Must(template.New("app").Parse(`<!doctype html>
<html lang="zh-CN" data-theme="light">
<head><meta charset="utf-8"><title>Kite App Devhost</title>
<style>
:root{--k-bg:#f6f7f9;--k-ink:#17202a;--k-border:#d8dee6}
:root[data-theme=dark]{--k-bg:#11161c;--k-ink:#e6edf3;--k-border:#2a333d}
html,body{height:100%;margin:0;background:var(--k-bg);color:var(--k-ink);font-family:system-ui,sans-serif}
header{height:44px;display:flex;align-items:center;gap:10px;padding:0 14px;border-bottom:1px solid var(--k-border);box-sizing:border-box}
iframe{display:block;width:100%;height:calc(100% - 44px);border:0;background:transparent}
button{font:inherit;padding:4px 10px;border:1px solid var(--k-border);border-radius:6px;background:transparent;color:inherit;cursor:pointer}
</style></head>
<body>
<header><strong>Kite App Devhost</strong><span id="status">loading</span>
<button id="theme" type="button">切换主题 / Theme</button></header>
<iframe id="app" sandbox="allow-scripts" src="/app/view/{{.Entry}}"></iframe>
<script>
const confirmTools = {{.ConfirmTools}};
const confirmToken = '{{.ConfirmToken}}';
const frame = document.getElementById('app');
const status = document.getElementById('status');
let loads = 0, initialized = false, gaveUp = false, port = null, nextId = 1;
let route = { path: '/', query: {} };
const trail = []; // places the app navigated from, latest last
const pending = new Map();
const vars = {
  '--color-background-primary': '#ffffff',
  '--color-background-secondary': '#f6f7f9',
  '--color-background-tertiary': '#eef1f4',
  '--color-background-inverse': '#17202a',
  '--color-background-ghost': 'transparent',
  '--color-background-info': '#e8f2ff',
  '--color-background-danger': '#fdecec',
  '--color-background-success': '#e8f7f2',
  '--color-background-warning': '#fff6e0',
  '--color-background-disabled': '#f0f2f5',
  '--color-text-primary': '#17202a',
  '--color-text-secondary': '#556170',
  '--color-text-tertiary': '#7b8794',
  '--color-text-inverse': '#ffffff',
  '--color-text-info': '#1f6feb',
  '--color-text-danger': '#c62828',
  '--color-text-success': '#00796b',
  '--color-text-warning': '#8a5a00',
  '--color-text-ghost': '#7b8794',
  '--color-text-disabled': '#9aa4af',
  '--color-border-primary': '#d8dee6',
  '--color-border-secondary': '#e6ebf0',
  '--color-border-tertiary': '#eef1f4',
  '--color-border-inverse': '#2a333d',
  '--color-border-info': '#bcd7ff',
  '--color-border-danger': '#f2b8b5',
  '--color-border-success': '#a8dcd0',
  '--color-border-warning': '#f0d18a',
  '--color-ring-primary': '#1f6feb',
  '--color-ring-secondary': '#bcd7ff',
  '--color-ring-danger': '#c62828',
  '--font-sans': 'system-ui, -apple-system, Segoe UI, sans-serif',
  '--font-mono': 'ui-monospace, SFMono-Regular, Menlo, monospace',
  '--font-weight-regular': '400',
  '--font-weight-medium': '500',
  '--font-weight-semibold': '600',
  '--font-text-xs-size': '12px',
  '--font-text-sm-size': '13px',
  '--font-text-md-size': '15px',
  '--font-text-lg-size': '18px',
  '--border-radius-xs': '4px',
  '--border-radius-sm': '6px',
  '--border-radius-md': '8px',
  '--border-radius-lg': '12px',
  '--border-radius-full': '9999px',
  '--border-width-regular': '1px',
  '--shadow-hairline': '0 0 0 1px rgba(0,0,0,.06)',
  '--shadow-sm': '0 1px 2px rgba(0,0,0,.08)',
  '--shadow-md': '0 4px 12px rgba(0,0,0,.12)',
  '--shadow-lg': '0 12px 32px rgba(0,0,0,.18)'
};
function context() {
  const rect = frame.getBoundingClientRect();
  return {
    theme: document.documentElement.dataset.theme,
    locale: navigator.language.toLowerCase().startsWith('en') ? 'en-US' : 'zh-CN',
    timeZone: Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC',
    displayMode: 'fullscreen', availableDisplayModes: ['fullscreen'], platform: 'web',
    containerDimensions: { width: Math.round(rect.width), height: Math.round(rect.height) },
    styles: { variables: vars }, viewState: null,
    'com.lumenlan.kite/route': route
  };
}
function sendPort(msg) { if (port) port.postMessage(msg); }
function rpcResult(id, result) { sendPort({ jsonrpc: '2.0', id, result }); }
function rpcError(id, code, message, data) { sendPort({ jsonrpc: '2.0', id, error: { code, message, data } }); }
async function mcp(method, params, confirmed) {
  const headers = { 'Content-Type': 'application/json' };
  if (confirmed) headers['X-Kite-Devhost-Confirm'] = confirmToken;
  const res = await fetch('/mcp', { method: 'POST', headers,
    body: JSON.stringify({ jsonrpc: '2.0', id: nextId++, method, params }) });
  const text = await res.text();
  if (!text) return { result: {} };
  const msg = JSON.parse(text);
  if (msg.error) throw msg.error;
  return msg.result || {};
}
function showRoute(to, replace) {
  route = { path: to.path, query: to.query || {} };
  const query = to.query ? '?' + new URLSearchParams(to.query).toString() : '';
  history[replace ? 'replaceState' : 'pushState']({}, '', '/app/' + { entry: '{{.Entry}}' }.entry + to.path + query);
  sendPort({ jsonrpc: '2.0', method: 'ui/notifications/host-context-changed', params: context() });
}
function handlePort(event) {
  let msg; try { msg = typeof event.data === 'string' ? JSON.parse(event.data) : event.data; } catch { return; }
  if (!msg || typeof msg.method !== 'string') return;
  if (msg.method === 'tools/list') {
    mcp('tools/list', {}).then(r => rpcResult(msg.id, r)).catch(e => rpcError(msg.id, -32603, 'tools/list failed', e));
  } else if (msg.method === 'tools/call') {
    const p = msg.params || {};
    let confirmed = false;
    if (confirmTools[p.name]) {
      if (!window.confirm('Allow this action?')) { rpcError(msg.id, -32001, 'Rejected', { code: 'ops_call_rejected' }); return; }
      confirmed = true;
    }
    mcp('tools/call', { name: p.name, arguments: p.arguments || {} }, confirmed).then(r => {
      rpcResult(msg.id, r);
    }).catch(e => rpcError(msg.id, -32008, 'Tool failed', { code: 'mcp_tool_failed', error: e }));
  } else if (msg.method === 'ui/open-link') {
    const url = msg.params && msg.params.url;
    if (typeof url === 'string' && url.startsWith('https:') && window.confirm('Open ' + url + '?')) window.open(url, '_blank', 'noopener,noreferrer');
    rpcResult(msg.id, {});
  } else if (msg.method === 'ui/set-view-state') {
    rpcResult(msg.id, {});
  } else if (msg.method === 'kite/navigate') {
    const p = msg.params || {};
    if (typeof p.path === 'string' && p.path.startsWith('/')) {
      if (!p.replace) trail.push(route);
      showRoute(p, !!p.replace);
    }
    rpcResult(msg.id, {});
  } else if (msg.method === 'kite/back') {
    const p = (msg.params && msg.params.fallback) || {};
    if (typeof p.path === 'string' && p.path.startsWith('/')) showRoute(trail.pop() || p, true);
    rpcResult(msg.id, {});
  } else if (msg.method === 'ui/notifications/initialized') {
    status.textContent = 'ready'; initialized = true;
  } else if (msg.method === 'ui/notifications/size-changed') {
    // The app fills the host area; width changes are only recorded.
  } else if (msg.method === 'notifications/message') {
    console.debug('app:', msg.params);
  } else if (msg.method === 'kite/host.open') {
    rpcError(msg.id, -32004, 'app_not_allowed', { code: 'app_not_allowed' });
  } else if (msg.id !== undefined) {
    rpcError(msg.id, -32601, 'Method not found');
  }
}
window.addEventListener('message', (event) => {
  if (event.source !== frame.contentWindow || loads > 1 || initialized || gaveUp) return;
  let msg; try { msg = typeof event.data === 'string' ? JSON.parse(event.data) : event.data; } catch { return; }
  if (!msg || msg.jsonrpc !== '2.0' || msg.method !== 'ui/initialize' || msg.id === undefined) return;
  initialized = true;
  const channel = new MessageChannel();
  port = channel.port1;
  port.onmessage = handlePort;
  frame.contentWindow.postMessage({ jsonrpc: '2.0', method: 'kite/port' }, '*', [channel.port2]);
  rpcResult(msg.id, {
    protocolVersion: '2026-01-26',
    hostInfo: { name: 'kite-devhost', version: '1' },
    hostCapabilities: { serverTools: {}, openLinks: {}, logging: {}, viewState: { maxBytes: 65536 } },
    hostContext: context()
  });
});
frame.addEventListener('load', () => {
  loads++;
  if (loads >= 2) {
    if (port) { try { port.close(); } catch {} port = null; }
    frame.remove();
    pending.clear();
    status.textContent = 'app_left';
  } else {
    // A request sent before load can arrive just after it.
    setTimeout(() => {
      if (initialized || loads > 1) return;
      gaveUp = true;
      status.textContent = 'app_no_response';
    }, 1000);
  }
});
document.getElementById('theme').addEventListener('click', () => {
  const root = document.documentElement;
  root.dataset.theme = root.dataset.theme === 'dark' ? 'light' : 'dark';
  if (port) sendPort({ jsonrpc: '2.0', method: 'ui/notifications/host-context-changed', params: context() });
});
</script>
</body></html>`))
