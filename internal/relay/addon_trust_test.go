package relay

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/internal/addonsig"
	"github.com/lumenlanai/kite/internal/relay/addon"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// C14 exercises the real directory verifier with a detached signature.
func TestAddonSignatureAndRevocation(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	mcpCheck.NoError(t, err)
	body := []byte(`{"reserved":[{"name":"retired-plugin","toolPrefix":"retired"},{"name":"no","toolPrefix":"*"}],
		"revoked":[{"name":"mosaic","versions":["1.0.0"],"reason":{"en":"Revoked"}}]}`)
	now := time.Now().UTC().Truncate(time.Second)
	directories := map[string][]byte{}
	for name, at := range map[string]time.Time{"/a.json": now.Add(-time.Hour), "/b.json": now.Add(-2 * time.Hour),
		"/same-time.json": now.Add(-time.Hour), "/future.json": now.Add(2 * time.Hour)} {
		reserved := ""
		if name == "/a.json" {
			reserved = `,"reserved":[{"name":"vellum-x","toolPrefix":"vx"}]`
		}
		directories[name] = []byte(`{"generatedAt":"` + at.Format(time.RFC3339) + `"` + reserved + `,"builtin":[{"name":"` + name + `"}]}`)
	}
	digest := strings.Repeat("ab", 32)
	directories["/origin.json"] = []byte(`{"plugins":[{"name":"mosaic","version":"1.0.0","protocol":"1.0","source":"official","manifestSha256":"` + digest +
		`","artifacts":[{"platform":"any","url":"https://plugins.lumenlan.com/v1/packages/mosaic/1.0.0/m.zip","sha256":"` + digest + `"}]}]}`)
	var privateHits atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/private.json" {
			privateHits.Add(1)
		}
		body := body
		if directory, ok := directories[strings.TrimSuffix(r.URL.Path, ".sig")]; ok {
			body = directory
		}
		if strings.HasSuffix(r.URL.Path, ".sig") {
			key := "current"
			if r.URL.Path == "/unknown.json.sig" {
				key = "unknown"
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"keyId": key, "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(private, body)),
			})
			return
		}
		if r.URL.Path == "/changed.json" {
			_, _ = w.Write(append(append([]byte(nil), body...), ' '))
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	keys := addonsig.KeySet{{ID: "current", Public: public}}
	index, err := addon.FetchIndex(t.Context(), server.Client(), server.URL+"/index.json", keys)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, []addon.ReservedName{{Name: "retired-plugin", ToolPrefix: "retired"}}, index.Reserved)
	_, revoked := index.Revoked("mosaic", "1.0.0")
	mcpCheck.True(t, revoked)
	_, err = addon.FetchIndex(t.Context(), server.Client(), server.URL+"/unknown.json", keys)
	mcpCheck.ErrorIs(t, err, addonsig.ErrInvalid)
	_, err = addon.FetchIndex(t.Context(), server.Client(), server.URL+"/changed.json", keys)
	mcpCheck.ErrorIs(t, err, addonsig.ErrInvalid)
	// An official entry whose package is not on the directory's own origin is dropped whole.
	foreign, err := addon.FetchIndex(t.Context(), server.Client(), server.URL+"/origin.json", keys)
	mcpCheck.NoError(t, err)
	mcpCheck.Len(t, foreign.Plugins, 0)

	app, router, daemon := setupMCP(t)
	// A third-party package whose bytes changed after publication is refused.
	tampered := serveAddonFixture(t, app, "1.0.0", "", nil)
	fixture := app.addons.download
	app.addons.download = &http.Client{Transport: opsTestTransport(func(r *http.Request) (*http.Response, error) {
		resp, err := fixture.Transport.RoundTrip(r)
		if err == nil && r.URL.Path == "/mosaic.zip" {
			data, _ := io.ReadAll(resp.Body)
			resp.Body = io.NopCloser(bytes.NewReader(append(data, 0)))
		}
		return resp, err
	})}
	_, err = app.inspectAddon(t.Context(), "user-alice", addonInstallInput{URL: tampered})
	mcpCheck.Equal(t, "plugin_package_mismatch", mcpFailureCode(err))

	var picture bytes.Buffer
	mcpCheck.NoError(t, png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 16, 16))))
	pngBody := picture.Bytes()
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><rect width="1" height="1"/></svg>`)
	svgSHA := fmt.Sprintf("%x", sha256.Sum256(svg))
	iconPath := "/v1/plugins/icons/"
	web := relaytestHTTP(router, "alice")
	assets := map[string][]byte{"assets/icon.svg": svg, "assets/icon.png": pngBody}
	daemon.addonHost = &wire.AddonHostHello{Platform: "linux-amd64"}
	serveSignedAddonFixture(t, app, "official", "1.0.0", "", addonFixtureOptions{
		platform: "linux-amd64", servers: `{"mosaic":{"type":"stdio","command":"./bin/server"}}`, assets: assets})
	input := addonInstallInput{Name: "mosaic", RunOn: wire.PluginRunOn{Kind: "machine", MachineID: "m-mcp-fixture"}, IdempotencyKey: "revocable"}
	preview, err := app.inspectAddon(t.Context(), "user-alice", input)
	mcpCheck.NoError(t, err)
	input.PreviewHash = preview.PreviewHash
	// A package whose bytes are not the ones published installs nothing.
	published := app.addons.download
	app.addons.download = &http.Client{Transport: opsTestTransport(func(r *http.Request) (*http.Response, error) {
		reply, err := published.Transport.RoundTrip(r)
		if err == nil && strings.HasSuffix(r.URL.Path, ".zip") {
			reply.Body = io.NopCloser(io.MultiReader(reply.Body, strings.NewReader("\x00")))
		}
		return reply, err
	})}
	_, err = app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, input)
	mcpCheck.Equal(t, "plugin_package_mismatch", mcpFailureCode(err))
	app.addons.download = published
	installed, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, input)
	if err != nil || installed.Plugin == nil {
		t.Fatalf("revocable fixture installation failed: %v", err)
	}
	id := installed.Plugin.InstallID
	var prepare wire.AddonPrepare
	mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonPrepare).Decode(&prepare))
	app.recordAddonPrepareReady("m-mcp-fixture", daemon, wire.AddonReady{InstallID: id, Version: "1.0.0", PrepareID: prepare.PrepareID,
		PackageSha256: prepare.Artifact.SHA256,
		Tools:         map[string]json.RawMessage{"mosaic": json.RawMessage(`{"tools":[{"name":"read","inputSchema":{}},{"name":"unrated","inputSchema":{}}]}`)}})
	awaitAddonActive(t, app, id)
	t.Run("C26 signed icon and preloaded package", func(t *testing.T) {
		signedClient := app.addonDownload()
		release := app.addons.catalog.index.Plugins[0]
		archive, err := downloadAddon(t.Context(), signedClient, release.Artifacts[0].URL, addonArchiveLimit, "user")
		mcpCheck.NoError(t, err)
		var packageMode int
		app.addons.download = &http.Client{Transport: opsTestTransport(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, ".zip") {
				if packageMode == 2 {
					return nil, errors.New("fixture package unavailable")
				}
			}
			return signedClient.Transport.RoundTrip(req)
		})}
		catalog := func() string {
			reply := web.Request(http.MethodGet, "/v1/plugins/catalog", nil)
			var page wire.PluginCatalogPage
			mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &page))
			mcpCheck.Len(t, page.Items, 1)
			return page.Items[0].IconSHA256
		}
		mcpCheck.Equal(t, svgSHA, catalog())
		icon := web.Request(http.MethodGet, iconPath+svgSHA, nil)
		mcpCheck.Equal(t, http.StatusOK, icon.Code)
		for key, value := range map[string]string{"Content-Type": "image/svg+xml", "X-Content-Type-Options": "nosniff",
			"Content-Security-Policy": "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data:"} {
			mcpCheck.Equal(t, value, icon.Header().Get(key))
		}
		mcpCheck.Equal(t, svg, icon.Body.Bytes())
		mcpCheck.Equal(t, http.StatusUnauthorized, relaytestHTTP(router, "").Request(http.MethodGet, iconPath+svgSHA, nil).Code)
		packageMode = 2
		app.cfg.addonDir = t.TempDir()
		mcpCheck.NoError(t, os.WriteFile(filepath.Join(app.cfg.addonDir, release.Artifacts[0].SHA256+".zip"), archive, 0600))
		mcpCheck.Equal(t, svgSHA, catalog())
		mcpCheck.Equal(t, http.StatusOK, web.Request(http.MethodGet, iconPath+svgSHA, nil).Code)
		// An installed official plugin stays downloadable when the directory is
		// gone; revocation is still enforced through the local cache.
		sha := release.Artifacts[0].SHA256
		catalogIndex := app.addons.catalog.index
		packageMode = 0
		app.cfg.addonDir = t.TempDir()
		app.addons.mu.Lock()
		app.addons.catalog.index = nil
		app.addons.mu.Unlock()
		token, err := issueOwnedMachineToken(app.authn, "m-pkg-cache", "user-alice", MachineScope{})
		mcpCheck.NoError(t, err)
		machine := relaytestHTTP(router, token.Token)
		reply := machine.Request(http.MethodGet, "/v1/plugins/packages/"+sha, nil)
		mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
		mcpCheck.True(t, bytes.Equal(reply.Body.Bytes(), archive))
		_, err = os.Stat(filepath.Join(app.cfg.addonDir, "cache", sha+".zip"))
		mcpCheck.NoError(t, err)
		_, err = os.Stat(filepath.Join(app.cfg.addonDir, sha+".zip"))
		mcpCheck.True(t, os.IsNotExist(err))
		app.addons.mu.Lock()
		app.addons.catalog.index = &addon.Index{}
		app.addons.mu.Unlock()
		packageMode = 2
		reply = machine.Request(http.MethodGet, "/v1/plugins/packages/"+sha, nil)
		mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
		mcpCheck.True(t, bytes.Equal(reply.Body.Bytes(), archive))
		mcpCheck.NoError(t, app.addons.putRevocation(t.Context(), addonRevocation{Name: release.Name, Version: release.Version, SeenAtMS: mcpNow()}))
		mcpCheck.Equal(t, http.StatusNotFound, machine.Request(http.MethodGet, "/v1/plugins/packages/"+sha, nil).Code)
		_, _ = app.addons.db.Exec("DELETE FROM addon_revocations WHERE name=? AND version=?", release.Name, release.Version)
		_, err = app.addons.db.Exec("UPDATE addon_installs SET state='revoked' WHERE id=?", id)
		mcpCheck.NoError(t, err)
		app.addons.mu.Lock()
		app.addons.catalog.index = nil
		app.addons.mu.Unlock()
		mcpCheck.Equal(t, http.StatusNotFound, machine.Request(http.MethodGet, "/v1/plugins/packages/"+sha, nil).Code)
		_, err = app.addons.db.Exec("UPDATE addon_installs SET state='active' WHERE id=?", id)
		mcpCheck.NoError(t, err)
		app.addons.mu.Lock()
		app.addons.catalog.index = catalogIndex
		app.addons.mu.Unlock()
	})
	_, err = app.setAddonState(t.Context(), "user-alice", id, "disabled", nil)
	mcpCheck.NoError(t, err)
	drain(daemon)
	mcpCheck.NoError(t, app.addons.putRevocation(t.Context(), addonRevocation{Name: "mosaic", Version: "1.0.0", SeenAtMS: mcpNow()}))
	defer func() {
		_, err := app.addons.db.Exec("DELETE FROM addon_revocations WHERE name='mosaic' AND version='1.0.0'")
		mcpCheck.NoError(t, err)
	}()
	app.sweepAddonRevocations(t.Context())
	// The computer it runs on is told to stop it, whatever state it was in.
	var stop wire.AddonStop
	mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonStop).Decode(&stop))
	mcpCheck.Equal(t, wire.AddonStop{InstallID: id}, stop)
	mcpCheck.Equal(t, "plugin_revoked", mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "mosaic_read"}).ErrorCode)
	restarted := NewAppWithDeps(&Config{WebAppBaseURL: "https://kite.example"}, app.log, AppDeps{DB: app.db, SecretBox: app.box, AddonContext: t.Context()})
	durable, err := restarted.addons.getInstall(t.Context(), id)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "plugin_revoked", mcpFailureCode(restarted.addonInvocationState(t.Context(), durable)))

	useTestWebAuthn(restarted, stubWebAuthn{})
	offlineRouter := gin.New()
	restarted.RegisterRoutes(offlineRouter)
	offlineWeb := relaytestHTTP(offlineRouter, "alice")
	// A server without a plugin directory address says so, on the page and to agents.
	mcpCheck.Contains(t, offlineWeb.Request(http.MethodGet, "/v1/plugins/catalog", nil).Body.String(), `"unconfigured":true`)
	searched, err := restarted.callAddonTool(t.Context(), mcpCaller{member: "user-alice"}, sessiontools.SearchPlugins, nil)
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, searched.(wire.PluginCatalogPage).Unconfigured)
	var view wire.PluginView
	mcpCheck.NoError(t, json.Unmarshal(offlineWeb.Request(http.MethodGet, "/v1/plugins/"+id, nil).Body.Bytes(), &view))
	mcpCheck.Equal(t, svgSHA, view.IconSHA256)
	mcpCheck.Equal(t, http.StatusOK, offlineWeb.Request(http.MethodGet, iconPath+svgSHA, nil).Code)
	mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", id, "web"))

	// v4.10: an older or conflicting signed directory never replaces the accepted one, also after a restart.
	clearFloor := func() { _, _ = app.addons.db.Exec("DELETE FROM addon_index_state") }
	clearFloor()
	t.Cleanup(clearFloor)
	refresh := func(target *App, name string) string {
		target.cfg.addonIndexURL = server.URL + name
		var rejected addonIndexRejected
		if err := target.refreshAddonIndex(t.Context(), server.Client(), keys); err != nil && !errors.As(err, &rejected) {
			t.Fatalf("%s: %v", name, err)
		}
		return rejected.Reason
	}
	mcpCheck.Equal(t, "", refresh(app, "/a.json"))
	mcpCheck.Equal(t, "index_rollback", refresh(app, "/b.json"))
	mcpCheck.Equal(t, "index_equivocation", refresh(app, "/same-time.json"))
	mcpCheck.Equal(t, "", refresh(app, "/a.json"))
	mcpCheck.Equal(t, "index_from_future", refresh(app, "/future.json"))
	mcpCheck.Equal(t, []addon.ReservedName{{Name: "vellum-x", ToolPrefix: "vx"}}, app.addons.catalog.index.Reserved)
	floor, _, _, err := app.addons.indexFloor(t.Context())
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, now.Add(-time.Hour).UnixMilli(), floor)
	mcpCheck.Equal(t, "index_rollback", refresh(restarted, "/b.json"))
	mcpCheck.True(t, restarted.addons.catalog.index == nil)

	// C27: check the same denial fields on the web and MCP entry points.
	for _, tc := range []struct{ edition, private, address, scope, reason string }{
		{"cloud", "", "https://10.1.2.3/release.json", "", "private"},
		{"solo", "", "http://1.1.1.1/release.json", "", "plaintext"},
		{"solo", "", server.URL + "/private.json", "", ""},
		{"solo", "", "http://169.254.169.254/release.json", "", ""},
		{"solo", "team", "https://10.1.2.3/release.json", "user", "private"},
	} {
		app.cfg.Edition = tc.edition
		mcpCheck.NoError(t, loadRelayMCPConfig(app.cfg, func(key, fallback string) string {
			if key == "KITE_RELAY_MCP_PRIVATE_UPSTREAMS" {
				return tc.private
			}
			return fallback
		}))
		guarded := app.addonDownloadClient()
		guarded.Transport.(*mcpScopeTransport).base["user"].TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig
		app.addons.download = guarded
		reply := web.Request(http.MethodPost, "/v1/plugins/inspect", gin.H{"url": tc.address, "scope": tc.scope})
		mcpCheck.Equal(t, http.StatusUnprocessableEntity, reply.Code, tc)
		args := addonInstallInput{URL: tc.address, Scope: wire.MCPSource(tc.scope), Reason: "Check the configured download policy"}
		mcp := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.InstallPlugin, args)
		mcpCheck.Equal(t, "mcp_upstream_denied", mcp.ErrorCode, tc)
		for _, raw := range [][]byte{reply.Body.Bytes(), mcp.Detail} {
			var detail MCPErrorResponse
			mcpCheck.NoError(t, json.Unmarshal(raw, &detail))
			mcpCheck.True(t, detail.Code == "mcp_upstream_denied" && detail.Field == "url" && detail.Reason == tc.reason, string(raw))
		}
	}
	mcpCheck.Equal(t, int32(0), privateHits.Load())
	// C27 ⑤: an allowed private download can fail at the transport layer.
	app.cfg.Edition = "solo"
	mcpCheck.NoError(t, loadRelayMCPConfig(app.cfg, func(_, fallback string) string { return fallback }))
	app.addons.download = app.addonDownloadClient()
	reply := web.Request(http.MethodPost, "/v1/plugins/inspect", gin.H{"url": "http://10.1.2.3:9/release.json"})
	var transportFailure MCPErrorResponse
	mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &transportFailure))
	mcpCheck.True(t, transportFailure.Code == "mcp_upstream_unreachable" || transportFailure.Code == "mcp_upstream_timeout", reply.Body.String())
	mcpCheck.Equal(t, "url", transportFailure.Field)
	mcpCheck.Equal(t, "", transportFailure.Reason)

	// An address that cannot be read says why, on the web and to an agent, without repeating its query.
	missing := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(missing.Close)
	closed := httptest.NewTLSServer(http.NotFoundHandler())
	closed.Close()
	for _, tc := range []struct {
		address, code, reason, says string
		client                      *http.Client
	}{
		{missing.URL, "mcp_upstream_cert_untrusted", "", "证书不受信任", &http.Client{Transport: &http.Transport{}}},
		{closed.URL, "mcp_upstream_unreachable", "", "打不开插件地址", closed.Client()},
		{missing.URL, "mcp_upstream_bad_status", "404", "返回了 404", missing.Client()},
	} {
		app.addons.download = tc.client
		address := tc.address + "/release.json?token=fixture-secret"
		reply := web.Request(http.MethodPost, "/v1/plugins/inspect", gin.H{"url": address})
		mcpCheck.Equal(t, http.StatusUnprocessableEntity, reply.Code, reply.Body.String())
		agent := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.InstallPlugin, addonInstallInput{URL: address, Reason: "Read the address"})
		for _, raw := range [][]byte{reply.Body.Bytes(), agent.Detail} {
			var detail MCPErrorResponse
			mcpCheck.NoError(t, json.Unmarshal(raw, &detail))
			mcpCheck.True(t, detail.Code == tc.code && detail.Field == "url" && detail.Reason == tc.reason, string(raw))
			mcpCheck.NotContains(t, string(raw), "fixture-secret")
		}
		mcpCheck.Contains(t, string(agent.Detail), tc.says)
	}
	// A manifest protocol this version cannot read names no version to update to.
	newer := serveAddonFixture(t, app, "1.0.0", "", nil, addonFixtureOptions{name: "later", prefix: "later", protocol: "9.0"})
	agent := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.InstallPlugin, addonInstallInput{URL: newer, Reason: "Read the address"})
	mcpCheck.Equal(t, "plugin_protocol_unsupported", agent.ErrorCode)
	mcpCheck.Contains(t, string(agent.Detail), "更新到最新版本")

	t.Run("C26 third-party icons and sweep", func(t *testing.T) {
		app.cfg.addonIndexURL, app.addons.catalog = "", addonCatalog{}
		pngSHA := fmt.Sprintf("%x", sha256.Sum256(pngBody))
		for _, tc := range []struct {
			key, sha string
			assets   map[string][]byte
		}{
			{"script", "", map[string][]byte{"assets/icon.svg": []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script/></svg>`)}},
			{"paths", "", map[string][]byte{"assets/Icon.png": pngBody, "assets/logo.png": pngBody}},
			{"fallback", pngSHA, map[string][]byte{"assets/icon.svg": []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload=""/>`), "assets/icon.png": pngBody}},
		} {
			origin := serveAddonFixture(t, app, "1.1.0", "", nil, addonFixtureOptions{assets: tc.assets})
			view := installAddonFixture(t, app, router, "alice", previewAddonFixture(t, router, origin, "icon-"+tc.key))
			mcpCheck.Equal(t, tc.sha, view.IconSHA256)
			if tc.sha == "" {
				mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", view.InstallID, "web"))
			}
		}
		mcpCheck.Equal(t, "image/png", web.Request(http.MethodGet, iconPath+pngSHA, nil).Header().Get("Content-Type"))
		var referenced []string
		defer func() {
			_, err := app.addons.db.Exec("DELETE FROM addon_installs WHERE scope_id='icon-sweep-fixture'")
			mcpCheck.NoError(t, err)
			for _, sha := range referenced {
				_, err := app.addons.db.Exec("DELETE FROM addon_icons WHERE sha256=?", sha)
				mcpCheck.NoError(t, err)
			}
		}()
		for i := range 100 {
			name := fmt.Sprintf("sweep-icon-%03d", i)
			body := fmt.Appendf(nil, `<svg xmlns="http://www.w3.org/2000/svg"><rect width="%d" height="3"/></svg>`, i+1)
			icon, ok := addon.SelectIcon(map[string][]byte{"assets/icon.svg": body})
			mcpCheck.True(t, ok)
			referenced = append(referenced, icon.SHA256)
			mcpCheck.NoError(t, app.addons.putIcon(t.Context(), icon, false, now.Add(-26*time.Hour)))
			manifest := fmt.Sprintf(`{"icon":{"sha256":%q,"type":"image/svg+xml"}}`, icon.SHA256)
			_, err := app.addons.db.ExecContext(t.Context(), `INSERT INTO addon_installs
				(id, scope, scope_id, name, tool_prefix, version, source, origin, manifest_sha256, manifest_json,
				 artifacts_json, run_kind, state, installed_by, created_at_ms, updated_at_ms)
				VALUES (?, 'user', 'icon-sweep-fixture', ?, ?, '1.0.0', 'third_party', '', ?, ?, '[]', 'remote', 'disabled', 'user-alice', 0, 0)`,
				name, name, name, digest, manifest)
			mcpCheck.NoError(t, err)
		}
		orphan, _ := addon.SelectIcon(map[string][]byte{"assets/icon.svg": bytes.Replace(svg, []byte(`height="1"`), []byte(`height="2"`), 1)})
		mcpCheck.NoError(t, app.addons.putIcon(t.Context(), orphan, false, now))
		_, err = app.addons.db.Exec("UPDATE addon_icons SET seen_at_ms=? WHERE sha256 IN (?,?,?)", now.Add(-25*time.Hour).UnixMilli(), svgSHA, pngSHA, orphan.SHA256)
		mcpCheck.NoError(t, err)
		app.sweepOpsCalls(t.Context(), time.Time{})
		mcpCheck.Equal(t, http.StatusNotFound, web.Request(http.MethodGet, iconPath+orphan.SHA256, nil).Code)
		for _, sha := range []string{svgSHA, pngSHA} {
			mcpCheck.Equal(t, http.StatusOK, web.Request(http.MethodGet, iconPath+sha, nil).Code)
		}
		for _, sha := range referenced {
			_, err := app.addons.getIcon(t.Context(), sha)
			mcpCheck.NoError(t, err)
		}
		_, err = app.addons.db.Exec("DELETE FROM addon_icons WHERE sha256 IN (?,?)", svgSHA, pngSHA)
		mcpCheck.NoError(t, err)
	})
	t.Run("C1 app manifest views and forbidden uses", func(t *testing.T) {
		goodView := []byte(`<!doctype html><html><body><p>ok</p></body></html>`)
		appDecl := `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"日历","en":"Calendar"}}],"entry":"main","uses":["self:*"],"nav":{"default":"shown"}},"requires":[]`
		badOrigin := serveAddonFixture(t, app, "1.0.0", "", nil, addonFixtureOptions{name: "badcal", prefix: "badcal", protocol: "1.1",
			app: strings.Replace(appDecl, `"self:*"`, `"kite:kite_read_conversation"`, 1), views: map[string][]byte{"com.lumenlan.kite/ui/main.html": goodView}})
		_, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{URL: badOrigin})
		mcpCheck.Equal(t, "plugin_app_uses_forbidden", mcpFailureCode(err))
		serveSignedAddonFixture(t, app, "official", "1.1.0", "", addonFixtureOptions{prefix: "relcal", protocol: "1.1",
			servers: `{}`, app: appDecl, views: map[string][]byte{"com.lumenlan.kite/ui/main.html": goodView},
			tools: `{}`})
		preview, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "mosaic"})
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, preview.Listing.App)
		installed, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, addonInstallInput{
			InspectID: preview.InspectID, PreviewHash: preview.PreviewHash, IdempotencyKey: "app-c1",
			RunOn: wire.PluginRunOn{Kind: "remote"},
		})
		mcpCheck.NoError(t, err)
		id := installed.Plugin.InstallID
		defer func() {
			mcpCheck.NoError(t, app.uninstallAddon(context.WithoutCancel(t.Context()), "user-alice", id, "web"))
		}()
		mcpCheck.True(t, installed.Plugin.App != nil)
		webOpen := relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/apps/"+id+"/views/main:open", nil)
		var ticket wire.AppViewTicket
		mcpCheck.NoError(t, json.Unmarshal(webOpen.Body.Bytes(), &ticket))
		if ticket.URL == "" {
			t.Fatalf("open view: %d %s views=%s", webOpen.Code, webOpen.Body.String(), installed.Plugin.State)
		}
		doc := relaytestHTTP(router, "").Request(http.MethodGet, ticket.URL, nil)
		mcpCheck.Equal(t, http.StatusOK, doc.Code)
		mcpCheck.Equal(t, string(goodView), doc.Body.String())
		loaded, err := app.addons.getInstall(t.Context(), id)
		mcpCheck.NoError(t, err)
		record, found := app.appViewRecord(loaded, "main")
		mcpCheck.True(t, found)
		tampered := bytes.Replace(goodView, []byte("ok"), []byte("no"), 1)
		_, err = app.addons.db.ExecContext(t.Context(), "UPDATE addon_ui_views SET body=? WHERE sha256=?", tampered, record.Sha256)
		mcpCheck.NoError(t, err)
		again := relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/apps/"+id+"/views/main:open", nil)
		mcpCheck.Equal(t, http.StatusConflict, again.Code)
		mcpCheck.Contains(t, again.Body.String(), "app_view_unavailable")
	})
	t.Run("J13 newer protocol releases", testAddonProtocolReleases)
	t.Run("C26 directory icons on demand", testDirectoryIcons)
}

// testDirectoryIcons: an icon is fetched when it is asked for, only when the
// directory names it, and only as the directory names it.
func testDirectoryIcons(t *testing.T) {
	app, router, _ := setupMCP(t)
	web := relaytestHTTP(router, "alice")
	icons := map[string]string{}
	for i, name := range []string{"kept", "altered", "away"} {
		svg := fmt.Appendf(nil, `<svg xmlns="http://www.w3.org/2000/svg"><rect width="%d" height="7"/></svg>`, i+7)
		icons[name] = fmt.Sprintf("%x", sha256.Sum256(svg))
		serveSignedAddonFixture(t, app, "official", "1.0.0", "", addonFixtureOptions{name: name, prefix: name,
			assets: map[string][]byte{"assets/icon.svg": svg}})
	}
	var broken, away atomic.Bool
	var asked atomic.Int32
	signed := app.addons.download.Transport
	app.addons.download = &http.Client{Transport: opsTestTransport(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/icons/") {
			asked.Add(1)
			if away.Load() {
				return nil, errors.New("fixture directory unavailable")
			}
			if broken.Load() {
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("<svg/>"))}, nil
			}
		}
		return signed.RoundTrip(req)
	})}
	get := func(digest, query string) int {
		return web.Request(http.MethodGet, "/v1/plugins/icons/"+digest+query, nil).Code
	}
	mcpCheck.Equal(t, http.StatusOK, web.Request(http.MethodGet, "/v1/plugins/catalog", nil).Code)
	mcpCheck.Equal(t, http.StatusNotFound, get(icons["kept"], ""))
	mcpCheck.Equal(t, http.StatusNotFound, get(strings.Repeat("a", 64), "?catalog=1"))
	mcpCheck.Equal(t, int32(0), asked.Load())
	mcpCheck.Equal(t, http.StatusOK, get(icons["kept"], "?catalog=1"))
	mcpCheck.Equal(t, http.StatusOK, get(icons["kept"], "?catalog=1"))
	mcpCheck.Equal(t, int32(1), asked.Load(), "a stored icon was fetched again")
	broken.Store(true)
	mcpCheck.Equal(t, http.StatusNotFound, get(icons["altered"], "?catalog=1"))
	broken.Store(false)
	away.Store(true)
	mcpCheck.Equal(t, http.StatusServiceUnavailable, get(icons["away"], "?catalog=1"))
	away.Store(false)
	mcpCheck.Equal(t, http.StatusOK, get(icons["away"], "?catalog=1"))
}

// One signed directory serves both: cores up to 0.51 read plugins alone, this
// core also reads protocolReleases and skips protocols it does not support.
func testAddonProtocolReleases(t *testing.T) {
	app, _, _ := setupMCP(t)
	for _, protocol := range []string{"1.1", "1.2", "1.9"} {
		serveSignedAddonFixture(t, app, "official", protocol+".0", "", addonFixtureOptions{protocol: protocol})
	}
	signed := app.addons.catalog.index.Plugins
	// Each variant differs from the installable 1.2.0 entry in the named respect only.
	variant := func(name, version string, change func(*addon.Release)) addon.Release {
		release := signed[1]
		release.Name, release.Version, release.Artifacts = name, version, slices.Clone(release.Artifacts)
		release.Artifacts[0].URL = strings.Replace(release.Artifacts[0].URL, "mosaic/1.2.0/", name+"/"+version+"/", 1)
		change(&release)
		return release
	}
	same := func(*addon.Release) {}
	body, err := json.Marshal(gin.H{
		"plugins": []addon.Release{signed[0], variant("twice", "1.0.0", func(r *addon.Release) { r.Protocol = "1.1" })},
		"protocolReleases": map[string][]addon.Release{
			"1.2": {signed[1], variant("twice", "1.0.0", same),
				variant("mosaic", "1.2.1", func(r *addon.Release) { r.Source = "third_party" }),
				variant("mosaic", "1.2.2", func(r *addon.Release) { r.Artifacts[0].URL = "https://fixture.example/mosaic.zip" }),
				variant("mosaic", "1.2.3", func(r *addon.Release) { r.ManifestSHA256 = "ab" }),
				variant("mosaic", "1.2.4", same)},
			"1.3": {variant("quill", "1.0.0", func(r *addon.Release) { r.Protocol = "1.3" })},
			"1.9": {signed[2]},
		},
		"revoked": []addon.Revocation{{Name: "mosaic", Versions: []string{"1.2.4"}}},
	})
	mcpCheck.NoError(t, err)
	public, private, err := ed25519.GenerateKey(rand.Reader)
	mcpCheck.NoError(t, err)
	signature, err := json.Marshal(map[string]string{"keyId": "directory", "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(private, body))})
	mcpCheck.NoError(t, err)
	client := &http.Client{Transport: opsTestTransport(func(r *http.Request) (*http.Response, error) {
		data := body
		if strings.HasSuffix(r.URL.Path, ".sig") {
			data = signature
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})}
	keys := addonsig.KeySet{{ID: "directory", Public: public}}

	// addon.Index has no protocolReleases field, so this is what an older core decodes.
	mcpCheck.NoError(t, keys.VerifyEnvelope(body, signature))
	var older addon.Index
	mcpCheck.NoError(t, json.Unmarshal(body, &older))
	current, err := addon.FetchIndex(t.Context(), client, "https://plugins.lumenlan.com/index.json", keys)
	mcpCheck.NoError(t, err)
	var listed []string
	for _, release := range current.Plugins {
		listed = append(listed, release.Name+"@"+release.Version)
	}
	mcpCheck.Equal(t, []string{"mosaic@1.1.0", "mosaic@1.2.0", "mosaic@1.2.4", "quill@1.0.0"}, listed)

	for _, core := range []struct {
		key, want string
		index     *addon.Index
	}{{"j13-older", "1.1.0", &older}, {"j13-current", "1.2.0", current}} {
		app.addons.catalog = addonCatalog{index: core.index, keys: app.addons.catalog.keys}
		preview, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "mosaic"})
		mcpCheck.NoError(t, err)
		installed, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, addonInstallInput{
			InspectID: preview.InspectID, PreviewHash: preview.PreviewHash, IdempotencyKey: core.key,
			RunOn: wire.PluginRunOn{Kind: "remote"},
		})
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, core.want, installed.Plugin.Version)
		awaitAddonActive(t, app, installed.Plugin.InstallID)
		mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", installed.Plugin.InstallID, "web"))
	}
}
