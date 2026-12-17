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
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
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
	directories["/origin.json"] = []byte(`{"plugins":[{"name":"mosaic","version":"1.0.0","source":"official","manifestSha256":"` + digest +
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
	// inspect dials through the outbound policy: a private address is never reached.
	guarded := app.addonDownloadClient()
	guarded.Transport.(*mcpScopeTransport).base["user"].TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig
	app.addons.download = guarded
	_, err = app.inspectAddon(t.Context(), "user-alice", addonInstallInput{URL: server.URL + "/private.json"})
	mcpCheck.Equal(t, "mcp_upstream_denied", mcpFailureCode(err))
	mcpCheck.Equal(t, int32(0), privateHits.Load())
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

	daemon.addonHost = &wire.AddonHostHello{Platform: "linux-amd64"}
	serveSignedAddonFixture(t, app, "official", "1.0.0", "", addonFixtureOptions{
		platform: "linux-amd64", servers: `{"mosaic":{"type":"stdio","command":"./bin/server"}}`})
	input := addonInstallInput{Name: "mosaic", RunOn: wire.PluginRunOn{Kind: "machine", MachineID: "m-mcp-fixture"}, IdempotencyKey: "revocable"}
	preview, err := app.inspectAddon(t.Context(), "user-alice", input)
	mcpCheck.NoError(t, err)
	input.PreviewHash = preview.PreviewHash
	installed, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, input)
	if err != nil || installed.Plugin == nil {
		t.Fatalf("revocable fixture installation failed: %v", err)
	}
	id := installed.Plugin.InstallID
	var prepare wire.AddonPrepare
	mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonPrepare).Decode(&prepare))
	app.recordAddonPrepareReady("m-mcp-fixture", daemon, wire.AddonReady{InstallID: id, Version: "1.0.0", PrepareID: prepare.PrepareID,
		Tools: map[string]json.RawMessage{"mosaic": json.RawMessage(`{"tools":[{"name":"read","inputSchema":{}},{"name":"unrated","inputSchema":{}}]}`)}})
	awaitAddonActive(t, app, id)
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

	t.Run("C27 download policy", func(t *testing.T) {
		web := relaytestHTTP(router, "alice")
		for _, tc := range []struct{ edition, private, address, scope, reason string }{
			{"cloud", "", "https://10.1.2.3/release.json", "", "private"},
			{"solo", "", "http://1.1.1.1/release.json", "", "plaintext"},
			{"solo", "", "https://127.0.0.1:9/release.json", "", ""},
			{"solo", "", "http://169.254.169.254/release.json", "", ""},
			{"solo", "team", "https://10.1.2.3/release.json", "user", "private"},
		} {
			app.cfg.Edition = tc.edition
			mcpCheck.NoError(t, app.cfg.loadMCPConfig(func(key, fallback string) string {
				if key == "KITE_RELAY_MCP_PRIVATE_UPSTREAMS" {
					return tc.private
				}
				return fallback
			}))
			app.addons.download = app.addonDownloadClient()
			input := addonInstallInput{URL: tc.address, Scope: wire.MCPSource(tc.scope)}
			reply := web.Request(http.MethodPost, "/v1/plugins/inspect", input)
			var detail MCPErrorResponse
			mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &detail))
			mcpCheck.Equal(t, "mcp_upstream_denied", detail.Code, tc)
			mcpCheck.Equal(t, "url", detail.Field, tc)
			mcpCheck.Equal(t, tc.reason, detail.Reason, tc)
			input.Reason = "Check the configured download policy"
			result := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.InstallPlugin, input)
			mcpCheck.Equal(t, detail.Code, result.ErrorCode, tc)
			detail = MCPErrorResponse{}
			mcpCheck.NoError(t, json.Unmarshal(result.Detail, &detail))
			mcpCheck.Equal(t, tc.reason, detail.Reason, tc)
		}
		cfg := Config{Edition: "solo"}
		mcpCheck.NoError(t, cfg.loadMCPConfig(func(_, fallback string) string { return fallback }))
		ctx := context.WithValue(t.Context(), mcpOutboundRouteKey{}, mcpOutboundRoute{scope: "user", addon: true, privateOnly: true})
		mcpCheck.NoError(t, checkMCPDialIP(ctx, "user", netip.MustParseAddr("10.1.2.3"), cfg.mcpOutboundPolicy("user"), nil))
	})

	t.Run("C26 icons", func(t *testing.T) {
		mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", id, "web"))
		var picture bytes.Buffer
		mcpCheck.NoError(t, png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 16, 16))))
		pngBody := picture.Bytes()
		svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><rect width="1" height="1"/></svg>`)
		svgSHA := fmt.Sprintf("%x", sha256.Sum256(svg))
		iconPath := "/v1/plugins/icons/"
		web := relaytestHTTP(router, "alice")
		makePackage := func(svg []byte) ([]byte, addon.Release) {
			origin := serveAddonFixture(t, app, "1.1.0", "", nil, addonFixtureOptions{
				assets: map[string][]byte{"assets/icon.svg": svg, "assets/icon.png": pngBody},
			})
			record, err := downloadAddon(t.Context(), app.addonDownload(), origin, 1<<20, "user")
			mcpCheck.NoError(t, err)
			var release addon.Release
			mcpCheck.NoError(t, json.Unmarshal(record, &release))
			body, err := downloadAddon(t.Context(), app.addonDownload(), release.Artifacts[0].URL, addonArchiveLimit, "user")
			mcpCheck.NoError(t, err)
			release.Source = "official"
			release.Artifacts[0].URL = "https://plugins.lumenlan.com/v1/packages/mosaic/1.1.0/mosaic.zip"
			return body, release
		}
		archive, release := makePackage(svg)
		tampered, _ := makePackage(bytes.Replace(svg, []byte(`width="1"`), []byte(`width="2"`), 1))
		indexBody, err := json.Marshal(addon.Index{Plugins: []addon.Release{release}, GeneratedAt: now})
		mcpCheck.NoError(t, err)
		releaseBody, err := json.Marshal(release)
		mcpCheck.NoError(t, err)
		var packageMode atomic.Int32
		directory := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body []byte
			switch filepath.Base(r.URL.Path) {
			case "index.json", "index.json.sig":
				body = indexBody
			case "release.json", "release.json.sig":
				body = releaseBody
			case "mosaic.zip":
				switch packageMode.Load() {
				case 0:
					body = archive
				case 1:
					body = tampered
				default:
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
			}
			if strings.HasSuffix(r.URL.Path, ".sig") {
				_ = json.NewEncoder(w).Encode(map[string]string{"keyId": "current", "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(private, body))})
				return
			}
			_, _ = w.Write(body)
		}))
		t.Cleanup(directory.Close)
		local, err := url.Parse(directory.URL)
		mcpCheck.NoError(t, err)
		client := &http.Client{Transport: opsTestTransport(func(req *http.Request) (*http.Response, error) {
			req = req.Clone(req.Context())
			req.URL.Host = local.Host
			return directory.Client().Transport.RoundTrip(req)
		})}
		app.cfg.addonIndexURL, app.addons.download = "https://plugins.lumenlan.com/index.json", client
		mcpCheck.NoError(t, app.refreshAddonIndex(t.Context(), client, keys))
		catalog := func() string {
			reply := web.Request(http.MethodGet, "/v1/plugins/catalog", nil)
			var page wire.PluginCatalogPage
			mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &page))
			if len(page.Items) != 1 {
				t.Fatalf("icon directory: %s", reply.Body)
			}
			return page.Items[0].IconSHA256
		}
		mcpCheck.Equal(t, svgSHA, catalog())
		icon := web.Request(http.MethodGet, iconPath+svgSHA, nil)
		mcpCheck.Equal(t, http.StatusOK, icon.Code)
		mcpCheck.Equal(t, "image/svg+xml", icon.Header().Get("Content-Type"))
		mcpCheck.Equal(t, "nosniff", icon.Header().Get("X-Content-Type-Options"))
		mcpCheck.Contains(t, icon.Header().Get("Content-Security-Policy"), "sandbox")
		mcpCheck.Contains(t, icon.Header().Get("Content-Security-Policy"), "default-src 'none'")
		mcpCheck.Equal(t, svg, icon.Body.Bytes())
		anonymous := httptest.NewRecorder()
		router.ServeHTTP(anonymous, httptest.NewRequest(http.MethodGet, iconPath+svgSHA, nil))
		mcpCheck.Equal(t, http.StatusUnauthorized, anonymous.Code)

		install := func(input addonInstallInput, key string) wire.PluginView {
			reply := web.Request(http.MethodPost, "/v1/plugins/inspect", input)
			mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
			var preview wire.PluginInstallPreview
			mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &preview))
			reply = web.Request(http.MethodPost, "/v1/plugins", addonInstallInput{InspectID: preview.InspectID,
				PreviewHash: preview.PreviewHash, RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: key})
			var result wire.PluginInstallResult
			mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &result))
			if result.Plugin == nil {
				t.Fatalf("icon install: %s", reply.Body)
			}
			awaitAddonActive(t, app, result.Plugin.InstallID)
			return *result.Plugin
		}
		official := install(addonInstallInput{Name: "mosaic"}, "icon-official")
		packageMode.Store(1)
		mcpCheck.Contains(t, web.Request(http.MethodPost, "/v1/plugins/inspect", addonInstallInput{Name: "mosaic"}).Body.String(), "plugin_package_mismatch")
		packageMode.Store(2)
		app.cfg.addonDir = t.TempDir()
		mcpCheck.NoError(t, os.WriteFile(filepath.Join(app.cfg.addonDir, release.Artifacts[0].SHA256+".zip"), archive, 0600))
		_, err = app.addons.db.Exec("DELETE FROM addon_icons WHERE sha256=?", svgSHA)
		mcpCheck.NoError(t, err)
		app.addons.catalog.listings = nil
		mcpCheck.Equal(t, svgSHA, catalog())
		mcpCheck.Equal(t, http.StatusOK, web.Request(http.MethodGet, iconPath+svgSHA, nil).Code)
		directory.Close()

		offline := NewAppWithDeps(&Config{WebAppBaseURL: "https://kite.example"}, app.log, AppDeps{DB: app.db, SecretBox: app.box, AddonContext: t.Context()})
		useTestWebAuthn(offline, stubWebAuthn{})
		offlineRouter := gin.New()
		offline.RegisterRoutes(offlineRouter)
		offlineWeb := relaytestHTTP(offlineRouter, "alice")
		var view wire.PluginView
		mcpCheck.NoError(t, json.Unmarshal(offlineWeb.Request(http.MethodGet, "/v1/plugins/"+official.InstallID, nil).Body.Bytes(), &view))
		mcpCheck.Equal(t, svgSHA, view.IconSHA256)
		mcpCheck.Equal(t, http.StatusOK, offlineWeb.Request(http.MethodGet, iconPath+svgSHA, nil).Code)
		mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", official.InstallID, "web"))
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
			view = install(addonInstallInput{URL: origin}, "icon-"+tc.key)
			mcpCheck.Equal(t, tc.sha, view.IconSHA256)
			if tc.sha == "" {
				mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", view.InstallID, "web"))
			}
		}
		mcpCheck.Equal(t, "image/png", web.Request(http.MethodGet, iconPath+pngSHA, nil).Header().Get("Content-Type"))
		orphan, _ := addon.SelectIcon(map[string][]byte{"assets/icon.svg": bytes.Replace(svg, []byte(`height="1"`), []byte(`height="2"`), 1)})
		old := now.Add(-25 * time.Hour)
		mcpCheck.NoError(t, app.addons.putIcon(t.Context(), orphan, false, old))
		_, err = app.addons.db.Exec("UPDATE addon_icons SET seen_at_ms=? WHERE sha256 IN (?,?)", old.UnixMilli(), svgSHA, pngSHA)
		mcpCheck.NoError(t, err)
		app.sweepOpsCalls(t.Context(), time.Time{})
		mcpCheck.Equal(t, http.StatusNotFound, web.Request(http.MethodGet, iconPath+orphan.SHA256, nil).Code)
		for _, sha := range []string{svgSHA, pngSHA} {
			mcpCheck.Equal(t, http.StatusOK, web.Request(http.MethodGet, iconPath+sha, nil).Code)
		}
		_, err = app.addons.db.Exec("DELETE FROM addon_icons WHERE sha256 IN (?,?)", svgSHA, pngSHA)
		mcpCheck.NoError(t, err)
	})
}
