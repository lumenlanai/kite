package relay

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/addonpins"
	"github.com/lumenlanai/kite/internal/addonsig"
	"github.com/lumenlanai/kite/internal/relay/addon"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func b7CatalogRelease(t *testing.T, app *App, name, version string) addon.Release {
	t.Helper()
	app.addons.mu.RLock()
	defer app.addons.mu.RUnlock()
	if app.addons.catalog.index != nil {
		for _, release := range app.addons.catalog.index.Plugins {
			if release.Name == name && release.Version == version {
				return release
			}
		}
	}
	t.Fatalf("fixture release %s@%s missing", name, version)
	return addon.Release{}
}

func b7OnlineBuiltinRelease(t *testing.T, app *App, name, prefix, version, protocol string) addon.Release {
	t.Helper()
	serveSignedAddonFixture(t, app, "builtin", version, `,"description":{"en":"Builtin","zh":"内置"}`,
		addonFixtureOptions{name: name, prefix: prefix, protocol: protocol, servers: "{}", tools: "{}"})
	return b7CatalogRelease(t, app, name, version)
}

// b7OnlineDirectory signs a directory document with an empty builtin list and
// parses it through addon.FetchIndex, the way a site reads the online index.
func b7OnlineDirectory(t *testing.T, app *App, plugins []addon.Release, slots map[string][]addon.Release, revoked []addon.Revocation) *addon.Index {
	t.Helper()
	if plugins == nil {
		plugins = []addon.Release{}
	}
	if slots == nil {
		slots = map[string][]addon.Release{}
	}
	if revoked == nil {
		revoked = []addon.Revocation{}
	}
	body, err := json.Marshal(gin.H{
		"generatedAt":      time.Now().UTC(),
		"plugins":          plugins,
		"protocolReleases": slots,
		"builtin":          []addon.Builtin{},
		"revoked":          revoked,
	})
	mcpCheck.NoError(t, err)
	public, private, err := ed25519.GenerateKey(rand.Reader)
	mcpCheck.NoError(t, err)
	signature, err := json.Marshal(map[string]string{
		"keyId": "online-directory", "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(private, body)),
	})
	mcpCheck.NoError(t, err)
	client := &http.Client{Transport: opsTestTransport(func(req *http.Request) (*http.Response, error) {
		data := body
		if strings.HasSuffix(req.URL.Path, ".sig") {
			data = signature
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})}
	index, err := addon.FetchIndex(t.Context(), client, "https://plugins.lumenlan.com/v1/index.json",
		addonsig.KeySet{{ID: "online-directory", Public: public}})
	mcpCheck.NoError(t, err)
	mcpCheck.Len(t, index.Builtin, 0)
	app.addons.mu.Lock()
	keys := app.addons.catalog.keys
	app.addons.catalog = addonCatalog{index: index, keys: keys}
	app.addons.mu.Unlock()
	return index
}

func b7BuiltinFixture(name, prefix string) addonFixtureOptions {
	return addonFixtureOptions{name: name, prefix: prefix, protocol: "1.0", servers: "{}", tools: "{}"}
}

func b7BuiltinAppFixture(name, prefix string, permissions ...string) addonFixtureOptions {
	return addonFixtureOptions{
		name: name, prefix: prefix, protocol: "1.6", servers: "{}", tools: "{}",
		app:    appWriteManifest(name, permissions...),
		views:  map[string][]byte{"com.lumenlan.kite/ui/main.html": []byte("<!doctype html><p>" + name + "</p>")},
		assets: map[string][]byte{"skills/" + name + "/SKILL.md": []byte("# " + name)},
	}
}

func b7Installed(app *App, name string) (addonInstall, bool) {
	install, err := app.addonInstallNamed(context.Background(), "user", "user-alice", name)
	return install, err == nil
}

func b7AwaitAddonVersion(t *testing.T, app *App, id, version string) addonInstall {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		current, err := app.addons.getInstall(t.Context(), id)
		mcpCheck.NoError(t, err)
		if current.Version == version && current.State == "active" {
			return current
		}
		if time.Now().After(deadline) {
			t.Fatalf("plugin %s did not reach %s: %s %s (%s)", id, version, current.Version, current.State, current.Code.String)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func b7HTTPGet(t *testing.T, client *http.Client, address string) []byte {
	t.Helper()
	response, err := client.Get(address)
	mcpCheck.NoError(t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, http.StatusOK, response.StatusCode, address)
	return body
}

// b7AddLocalPinnedApp writes one signed built-in app release into the local
// preload layout and returns its pin. The in-memory directory is cleared so the
// caller can exercise the offline path.
func b7AddLocalPinnedApp(t *testing.T, app *App, name, prefix, version string) addonpins.Pin {
	t.Helper()
	indexURL := app.cfg.addonIndexURL // what follows is a server with this app on disk only
	local := b7BuiltinAppFixture(name, prefix, "action_insights")
	local.assets["assets/icon.svg"] = []byte(b7LocalIcon)
	serveSignedAddonFixture(t, app, "builtin", version, `,"description":{"en":"Local","zh":"本地"}`, local)
	keys := slices.Clone(app.addons.catalog.keys)
	client := app.addons.download
	releaseURL := addon.PackageOrigin + "/v1/packages/" + name + "/" + version + "/release.json"
	body := b7HTTPGet(t, client, releaseURL)
	signature := b7HTTPGet(t, client, releaseURL+".sig")
	var release addon.Release
	mcpCheck.NoError(t, json.Unmarshal(body, &release))
	mcpCheck.True(t, len(release.Artifacts) > 0)
	archive := b7HTTPGet(t, client, release.Artifacts[0].URL)
	preloadDir := app.cfg.addonPreloadDir
	if preloadDir == "" {
		preloadDir = t.TempDir()
		app.cfg.addonPreloadDir = preloadDir
	}
	releaseDir := filepath.Join(preloadDir, "releases", name, version)
	mcpCheck.NoError(t, os.MkdirAll(releaseDir, 0o755))
	mcpCheck.NoError(t, os.WriteFile(filepath.Join(releaseDir, "release.json"), body, 0o600))
	mcpCheck.NoError(t, os.WriteFile(filepath.Join(releaseDir, "release.json.sig"), signature, 0o600))
	mcpCheck.NoError(t, os.WriteFile(filepath.Join(preloadDir, strings.ToLower(release.Artifacts[0].SHA256)+".zip"), archive, 0o600))
	app.addonKeysForTest = append(slices.Clone(app.addonKeysForTest), keys...)
	app.addons.mu.Lock()
	app.addons.catalog = addonCatalog{}
	app.addons.mu.Unlock()
	app.cfg.addonIndexURL = indexURL
	sum := sha256.Sum256(body)
	return addonpins.Pin{Name: name, Version: version, ReleaseSHA256: hex.EncodeToString(sum[:]), Source: "builtin"}
}

const b7LocalIcon = `<svg xmlns="http://www.w3.org/2000/svg"><circle r="7"/></svg>`

func b7NoNetworkClient(requests *int, mu *sync.Mutex) *http.Client {
	return &http.Client{Transport: opsTestTransport(func(*http.Request) (*http.Response, error) {
		mu.Lock()
		*requests++
		mu.Unlock()
		return nil, errors.New("network disabled")
	})}
}

// TestDefaultAppsFollowCapabilities covers A7: capability-gated defaults,
// uninstall memory, builtin-only trust, update permissions, and the offline
// preloaded directory.
func TestDefaultAppsFollowCapabilities(t *testing.T) {
	t.Run("capabilities gate each built-in app and uninstall is remembered", func(t *testing.T) {
		app, _, _ := setupMCP(t)
		if app.tunnelEdge != nil {
			app.tunnelEdge.domain, app.tunnelEdge.portHost = "", ""
		}
		app.containerProduct.CallTool = nil
		serveSignedAddonFixture(t, app, "builtin", "1.0.0", "", b7BuiltinFixture("action-insights", "actioninsights"))
		serveSignedAddonFixture(t, app, "builtin", "1.0.0", "", b7BuiltinFixture("debug-pages", "debugpages"))
		serveSignedAddonFixture(t, app, "builtin", "1.0.0", "", b7BuiltinFixture("cloud-computers", "cloudcomputers"))
		app.addons.mu.RLock()
		mcpCheck.Len(t, app.addons.catalog.index.Builtin, 0)
		app.addons.mu.RUnlock()
		app.installAddonDefaults(t.Context(), "user-alice")
		installed, ok := b7Installed(app, "action-insights")
		mcpCheck.True(t, ok)
		_, ok = b7Installed(app, "debug-pages")
		mcpCheck.True(t, !ok, "debug-pages installed without a tunnel domain")
		_, ok = b7Installed(app, "cloud-computers")
		mcpCheck.True(t, !ok, "cloud-computers installed without a container service")
		awaitAddonActive(t, app, installed.ID)

		if app.tunnelEdge == nil {
			app.tunnelEdge = &tunnelEdge{}
		}
		app.tunnelEdge.domain = "tunnel.example"
		app.containerProduct.CallTool = func(context.Context, ext.AgentCaller, string, json.RawMessage, ...string) (any, error) {
			return gin.H{}, nil
		}
		app.installAddonDefaults(t.Context(), "user-alice")
		debugInstall, ok := b7Installed(app, "debug-pages")
		mcpCheck.True(t, ok, "debug-pages did not install after enabling the tunnel")
		cloudInstall, ok := b7Installed(app, "cloud-computers")
		mcpCheck.True(t, ok, "cloud-computers did not install after enabling the container service")
		awaitAddonActive(t, app, debugInstall.ID)
		awaitAddonActive(t, app, cloudInstall.ID)
		_, again := b7Installed(app, "action-insights")
		mcpCheck.True(t, again)

		mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", installed.ID, "web"))
		app.installAddonDefaults(t.Context(), "user-alice")
		_, reinstalled := b7Installed(app, "action-insights")
		mcpCheck.True(t, !reinstalled, "an uninstalled default came back")
	})

	t.Run("a non-builtin release with the same name is not installed automatically", func(t *testing.T) {
		for _, source := range []string{"official", "third_party"} {
			t.Run(source, func(t *testing.T) {
				app, _, _ := setupMCP(t)
				serveSignedAddonFixture(t, app, source, "1.0.0", "", b7BuiltinFixture("action-insights", "actioninsights"))
				app.installAddonDefaults(t.Context(), "user-alice")
				_, installed := b7Installed(app, "action-insights")
				mcpCheck.True(t, !installed, "a %s release was installed as a builtin default", source)
			})
		}
	})

	t.Run("a builtin update installs and its new permission stays pending", func(t *testing.T) {
		app, _, _ := setupMCP(t)
		serveSignedAddonFixture(t, app, "builtin", "1.0.0", `,"description":{"en":"B7","zh":"B7"}`,
			b7BuiltinAppFixture("action-insights", "actioninsights", "action_insights"))
		app.installAddonDefaults(t.Context(), "user-alice")
		installed, ok := b7Installed(app, "action-insights")
		mcpCheck.True(t, ok)
		awaitAddonActive(t, app, installed.ID)

		serveSignedAddonFixture(t, app, "builtin", "1.1.0", `,"description":{"en":"B7","zh":"B7"}`,
			b7BuiltinAppFixture("action-insights", "actioninsights", "action_insights", "rules_manage"))
		app.refreshOfficialAddonUpdates(t.Context(), app.addons.catalog.index)
		updated := b7AwaitAddonVersion(t, app, installed.ID, "1.1.0")
		manifest, err := updated.manifest()
		mcpCheck.NoError(t, err)
		permissions, err := app.appPermissions(t.Context(), "user-alice", updated, manifest)
		mcpCheck.NoError(t, err)
		foundPending := false
		for _, permission := range permissions {
			if permission.ID == "rules_manage" {
				mcpCheck.Equal(t, wire.PluginPermissionPending, permission.State)
				foundPending = true
			}
		}
		mcpCheck.True(t, foundPending, "%+v", permissions)
		allowed, err := app.appPermissionAllowed(t.Context(), "user-alice", updated.ID, "rules_manage")
		mcpCheck.NoError(t, err)
		mcpCheck.False(t, allowed)
		asked := false
		for deadline := time.Now().Add(5 * time.Second); !asked && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			waiting, err := app.decisions.ListDecisions(t.Context(), "user-alice", true, 1000)
			mcpCheck.NoError(t, err)
			for _, card := range waiting {
				if strings.Contains(card.Context, updated.ID) && strings.Contains(card.Context, `"kind":"app_permission"`) {
					asked = true
				}
			}
		}
		mcpCheck.True(t, asked, "the update did not ask about its new permission")
	})

	t.Run("offline preload installs and updates without network, then the directory wins", func(t *testing.T) {
		app, router, _ := setupMCP(t)
		var networkMu sync.Mutex
		networkRequests := 0
		app.cfg.addonPreloadDir = t.TempDir()
		pinV1 := b7AddLocalPinnedApp(t, app, "action-insights", "actioninsights", "1.0.0")
		app.addonAppPinsForTest = []addonpins.Pin{pinV1}
		app.addons.download = b7NoNetworkClient(&networkRequests, &networkMu)
		index, local := app.addonDirectoryNow()
		mcpCheck.True(t, local && index != nil)
		// Before it is installed its icon comes out of the preloaded package.
		digest := sha256.Sum256([]byte(b7LocalIcon))
		_, err := app.addons.db.Exec("DELETE FROM addon_icons WHERE sha256=?", hex.EncodeToString(digest[:]))
		mcpCheck.NoError(t, err)
		icon := relaytestHTTP(router, "alice").Request(http.MethodGet, "/v1/plugins/icons/"+hex.EncodeToString(digest[:])+"?catalog=1", nil)
		mcpCheck.Equal(t, http.StatusOK, icon.Code, icon.Body.String())
		mcpCheck.Equal(t, b7LocalIcon, icon.Body.String())
		mcpCheck.Equal(t, http.StatusNotFound, relaytestHTTP(router, "alice").Request(http.MethodGet, "/v1/plugins/icons/"+strings.Repeat("0", 64)+"?catalog=1", nil).Code)
		app.installAddonDefaults(t.Context(), "user-alice")
		installed, ok := b7Installed(app, "action-insights")
		mcpCheck.True(t, ok)
		awaitAddonActive(t, app, installed.ID)
		networkMu.Lock()
		mcpCheck.Equal(t, 0, networkRequests)
		networkMu.Unlock()

		pinV2 := b7AddLocalPinnedApp(t, app, "action-insights", "actioninsights", "1.1.0")
		app.addonAppPinsForTest = []addonpins.Pin{pinV2}
		app.addons.download = b7NoNetworkClient(&networkRequests, &networkMu)
		app.runAddonIndex(t.Context())
		b7AwaitAddonVersion(t, app, installed.ID, "1.1.0")
		networkMu.Lock()
		mcpCheck.Equal(t, 0, networkRequests)
		networkMu.Unlock()

		// Once the real directory is read it replaces the local directory.
		serveSignedAddonFixture(t, app, "builtin", "1.2.0", `,"description":{"en":"B7","zh":"B7"}`,
			b7BuiltinAppFixture("action-insights", "actioninsights", "action_insights"))
		directory, local := app.addonDirectoryNow()
		mcpCheck.True(t, directory != nil && !local)
		release, found := latestAddonRelease(directory, "action-insights", "", func(string, string) bool { return false })
		mcpCheck.True(t, found)
		mcpCheck.Equal(t, "1.2.0", release.Version)
	})

	t.Run("catalog refresh rereads the directory once per shared window", func(t *testing.T) {
		app, _, _ := setupMCP(t)
		t.Cleanup(func() { _, _ = app.addons.db.Exec("DELETE FROM addon_index_state") })
		public, private, err := ed25519.GenerateKey(rand.Reader)
		mcpCheck.NoError(t, err)
		body, err := json.Marshal(addon.Index{GeneratedAt: time.Now().UTC()})
		mcpCheck.NoError(t, err)
		signature, err := json.Marshal(map[string]string{
			"keyId": "fixture", "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(private, body)),
		})
		mcpCheck.NoError(t, err)
		app.cfg.addonIndexURL = "https://directory.invalid/index.json"
		app.addons.mu.Lock()
		app.addons.catalog.keys = addonsig.KeySet{{ID: "fixture", Public: public}}
		app.addons.mu.Unlock()
		var readsMu sync.Mutex
		reads := 0
		app.addons.download = &http.Client{Transport: opsTestTransport(func(req *http.Request) (*http.Response, error) {
			reply := body
			if strings.HasSuffix(req.URL.Path, ".sig") {
				reply = signature
			} else {
				readsMu.Lock()
				reads++
				readsMu.Unlock()
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(reply))}, nil
		})}
		_, err = app.addonCatalogPage(t.Context(), "user-alice", addonCatalogQuery{Refresh: true})
		mcpCheck.NoError(t, err)
		readsMu.Lock()
		mcpCheck.Equal(t, 1, reads)
		readsMu.Unlock()
		_, err = app.addonCatalogPage(t.Context(), "user-alice", addonCatalogQuery{Refresh: true})
		mcpCheck.NoError(t, err)
		search, err := app.callAddonTool(t.Context(), mcpCaller{member: "user-alice"}, sessiontools.SearchPlugins, json.RawMessage(`{"refresh":true}`))
		mcpCheck.NoError(t, err)
		_, ok := search.(wire.PluginCatalogPage)
		mcpCheck.True(t, ok)
		readsMu.Lock()
		mcpCheck.Equal(t, 1, reads, "refresh within the shared window reread the directory")
		readsMu.Unlock()
		app.addons.directory.mu.Lock()
		app.addons.directory.at = time.Now().Add(-addonDirectoryEvery - time.Second)
		app.addons.directory.mu.Unlock()
		_, err = app.addonCatalogPage(t.Context(), "user-alice", addonCatalogQuery{Refresh: true})
		mcpCheck.NoError(t, err)
		readsMu.Lock()
		mcpCheck.Equal(t, 2, reads)
		readsMu.Unlock()
	})

	t.Run("KITE_OPS=off installs nothing even with a local preload", func(t *testing.T) {
		app, _, _ := setupMCP(t)
		var networkMu sync.Mutex
		networkRequests := 0
		app.cfg.addonPreloadDir = t.TempDir()
		pin := b7AddLocalPinnedApp(t, app, "action-insights", "actioninsights", "1.0.0")
		app.addonAppPinsForTest = []addonpins.Pin{pin}
		app.addons.download = b7NoNetworkClient(&networkRequests, &networkMu)
		app.cfg.opsOff = true
		index, local := app.addonDirectoryNow()
		mcpCheck.True(t, index == nil && !local)
		app.installAddonDefaults(t.Context(), "user-alice")
		_, installed := b7Installed(app, "action-insights")
		mcpCheck.False(t, installed)
		networkMu.Lock()
		mcpCheck.Equal(t, 0, networkRequests)
		networkMu.Unlock()
	})

	t.Run("online directory shape installs built-in defaults from protocolReleases 1.6", func(t *testing.T) {
		app, _, _ := setupMCP(t)
		if app.tunnelEdge == nil {
			app.tunnelEdge = &tunnelEdge{}
		}
		app.tunnelEdge.domain = "tunnel.example"
		app.containerProduct.CallTool = func(context.Context, ext.AgentCaller, string, json.RawMessage, ...string) (any, error) {
			return gin.H{}, nil
		}
		serveSignedAddonFixture(t, app, "official", "1.0.0", "", b7BuiltinFixture("aliyun", "aliyun"))
		aliyun := b7CatalogRelease(t, app, "aliyun", "1.0.0")
		opsOld := b7OnlineBuiltinRelease(t, app, "ops", "ops", "1.1.2", "1.4")
		opsNew := b7OnlineBuiltinRelease(t, app, "ops", "ops", "1.1.3", "1.4")
		insightsOld := b7OnlineBuiltinRelease(t, app, "action-insights", "actioninsights", "1.1.0", "1.6")
		insightsNew := b7OnlineBuiltinRelease(t, app, "action-insights", "actioninsights", "1.1.1", "1.6")
		debugOld := b7OnlineBuiltinRelease(t, app, "debug-pages", "debugpages", "1.0.0", "1.6")
		debugNew := b7OnlineBuiltinRelease(t, app, "debug-pages", "debugpages", "1.0.1", "1.6")
		cloudOld := b7OnlineBuiltinRelease(t, app, "cloud-computers", "cloudcomputers", "1.0.0", "1.6")
		cloudNew := b7OnlineBuiltinRelease(t, app, "cloud-computers", "cloudcomputers", "1.0.1", "1.6")
		index := b7OnlineDirectory(t, app, []addon.Release{aliyun}, map[string][]addon.Release{
			"1.4": {opsOld, opsNew},
			"1.6": {insightsOld, insightsNew, debugOld, debugNew, cloudOld, cloudNew},
		}, nil)
		for _, release := range []addon.Release{insightsOld, insightsNew, debugOld, debugNew, cloudOld, cloudNew} {
			_, parsed := index.Release(release.Name, release.Version)
			mcpCheck.True(t, parsed, "protocolReleases 1.6 release %s@%s missing", release.Name, release.Version)
		}
		app.installAddonDefaults(t.Context(), "user-alice")
		for _, want := range []struct{ name, version string }{
			{"ops", "1.1.3"}, {"action-insights", "1.1.1"}, {"debug-pages", "1.0.1"}, {"cloud-computers", "1.0.1"},
		} {
			installed, ok := b7Installed(app, want.name)
			mcpCheck.True(t, ok, "%s was not installed", want.name)
			mcpCheck.Equal(t, want.version, installed.Version, want.name)
			awaitAddonActive(t, app, installed.ID)
		}
		_, installed := b7Installed(app, "aliyun")
		mcpCheck.True(t, !installed, "an official plugin was installed as a default")
	})

	t.Run("a manually installed same-name app is remembered without resolving again", func(t *testing.T) {
		app, _, _ := setupMCP(t)
		oldRelease := b7OnlineBuiltinRelease(t, app, "action-insights", "actioninsights", "1.0.0", "1.6")
		newRelease := b7OnlineBuiltinRelease(t, app, "action-insights", "actioninsights", "1.1.0", "1.6")
		b7OnlineDirectory(t, app, nil, map[string][]addon.Release{"1.6": {oldRelease, newRelease}}, nil)
		preview, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "action-insights", Version: "1.0.0"})
		mcpCheck.NoError(t, err)
		manual, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice", via: "web"}, addonInstallInput{
			InspectID: preview.InspectID, PreviewHash: preview.PreviewHash,
			RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "manual-action-insights",
		})
		mcpCheck.NoError(t, err)
		if manual.Plugin == nil {
			t.Fatal("manual install returned no plugin")
		}
		awaitAddonActive(t, app, manual.Plugin.InstallID)
		_, err = app.setAddonState(t.Context(), "user-alice", manual.Plugin.InstallID, "disabled", nil)
		mcpCheck.NoError(t, err)
		// An older manual install predates the default-handled receipt.
		_, err = app.addons.db.ExecContext(t.Context(), "DELETE FROM ops_calls WHERE service_id=? AND member=? AND tool=?",
			addonServiceID("user-alice", addonDefaultKey("action-insights")), "user-alice", addonDefaultInstallOp)
		mcpCheck.NoError(t, err)
		var requestsMu sync.Mutex
		requests := 0
		served := app.addons.download
		app.addons.download = &http.Client{Transport: opsTestTransport(func(req *http.Request) (*http.Response, error) {
			requestsMu.Lock()
			requests++
			requestsMu.Unlock()
			return served.Transport.RoundTrip(req)
		})}
		app.installAddonDefaults(t.Context(), "user-alice")
		app.installAddonDefaults(t.Context(), "user-alice")
		requestsMu.Lock()
		mcpCheck.Equal(t, 0, requests, "default install resolved an already installed app")
		requestsMu.Unlock()
		install, ok := b7Installed(app, "action-insights")
		mcpCheck.True(t, ok)
		mcpCheck.Equal(t, manual.Plugin.InstallID, install.ID)
		mcpCheck.Equal(t, "1.0.0", install.Version)
		mcpCheck.Equal(t, "disabled", install.State)
		handled, err := app.opsCalls().addonDefaultInstalled(t.Context(), "user-alice",
			addonServiceID("user-alice", addonDefaultKey("action-insights")))
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, handled, "the manual install was not recorded as a handled default")
		var count int
		mcpCheck.NoError(t, app.addons.db.QueryRowContext(t.Context(),
			"SELECT COUNT(*) FROM addon_installs WHERE name=?", "action-insights").Scan(&count))
		mcpCheck.Equal(t, 1, count)
	})

	t.Run("a manually uninstalled default is not installed again", func(t *testing.T) {
		app, _, _ := setupMCP(t)
		release := b7OnlineBuiltinRelease(t, app, "action-insights", "actioninsights", "1.0.0", "1.6")
		b7OnlineDirectory(t, app, nil, map[string][]addon.Release{"1.6": {release}}, nil)
		preview, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "action-insights"})
		mcpCheck.NoError(t, err)
		manual, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice", via: "web"}, addonInstallInput{
			InspectID: preview.InspectID, PreviewHash: preview.PreviewHash,
			RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "manual-uninstall-action-insights",
		})
		mcpCheck.NoError(t, err)
		if manual.Plugin == nil {
			t.Fatal("manual install returned no plugin")
		}
		awaitAddonActive(t, app, manual.Plugin.InstallID)
		mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", manual.Plugin.InstallID, "web"))
		var requestsMu sync.Mutex
		requests := 0
		served := app.addons.download
		app.addons.download = &http.Client{Transport: opsTestTransport(func(req *http.Request) (*http.Response, error) {
			requestsMu.Lock()
			requests++
			requestsMu.Unlock()
			return served.Transport.RoundTrip(req)
		})}
		app.installAddonDefaults(t.Context(), "user-alice")
		_, installed := b7Installed(app, "action-insights")
		mcpCheck.True(t, !installed, "a manually uninstalled default came back")
		requestsMu.Lock()
		mcpCheck.Equal(t, 0, requests, "default install resolved a handled default")
		requestsMu.Unlock()
	})

	t.Run("a revoked built-in release is not installed automatically", func(t *testing.T) {
		app, _, _ := setupMCP(t)
		if app.tunnelEdge == nil {
			app.tunnelEdge = &tunnelEdge{}
		}
		app.tunnelEdge.domain = "tunnel.example"
		allowed := b7OnlineBuiltinRelease(t, app, "action-insights", "actioninsights", "1.0.0", "1.6")
		revokedLatest := b7OnlineBuiltinRelease(t, app, "action-insights", "actioninsights", "1.1.0", "1.6")
		revokedOnly := b7OnlineBuiltinRelease(t, app, "debug-pages", "debugpages", "1.0.0", "1.6")
		index := b7OnlineDirectory(t, app, nil, map[string][]addon.Release{
			"1.6": {allowed, revokedLatest, revokedOnly},
		}, []addon.Revocation{
			{Name: "action-insights", Versions: []string{"1.1.0"}, Reason: json.RawMessage(`{"en":"Revoked","zh":"已撤回"}`)},
			{Name: "debug-pages", Versions: []string{"1.0.0"}, Reason: json.RawMessage(`{"en":"Revoked","zh":"已撤回"}`)},
		})
		if _, ok := index.Revoked("action-insights", "1.1.0"); !ok {
			t.Fatal("directory revocation was not parsed")
		}
		app.installAddonDefaults(t.Context(), "user-alice")
		installed, ok := b7Installed(app, "action-insights")
		mcpCheck.True(t, ok)
		mcpCheck.Equal(t, "1.0.0", installed.Version)
		awaitAddonActive(t, app, installed.ID)
		_, debugInstalled := b7Installed(app, "debug-pages")
		mcpCheck.True(t, !debugInstalled, "a revoked release was installed automatically")
	})

	t.Run("core-compatible release is chosen for default and by-name installs", func(t *testing.T) {
		product := buildVersion
		t.Cleanup(func() { buildVersion = product })
		buildVersion = "v0.56.0"
		publish := func(t *testing.T, app *App, version, minCore string) {
			t.Helper()
			serveSignedAddonFixture(t, app, "builtin", version, `,"description":{"en":"Builtin","zh":"内置"}`, addonFixtureOptions{
				name: "action-insights", prefix: "actioninsights", protocol: "1.6",
				servers: "{}", tools: "{}", minCore: minCore,
			})
		}
		setCore := func(app *App) {
			app.readBuildInfo = func() (*debug.BuildInfo, bool) {
				return &debug.BuildInfo{Main: debug.Module{Path: coreModulePath}}, true
			}
		}
		t.Run("default install", func(t *testing.T) {
			app, _, _ := setupMCP(t)
			setCore(app)
			publish(t, app, "1.1.1", "0.56.0")
			publish(t, app, "1.2.0", "0.57.0")
			app.installAddonDefaults(t.Context(), "user-alice")
			installed, ok := b7Installed(app, "action-insights")
			mcpCheck.True(t, ok)
			mcpCheck.Equal(t, "1.1.1", installed.Version)
			awaitAddonActive(t, app, installed.ID)
		})
		t.Run("by-name install and explicit version", func(t *testing.T) {
			app, _, _ := setupMCP(t)
			setCore(app)
			publish(t, app, "1.1.1", "0.56.0")
			publish(t, app, "1.2.0", "0.57.0")
			_, err := app.resolveAddonCandidate(t.Context(), addonInstallInput{Name: "action-insights", Version: "1.2.0"})
			var problem addonProblem
			mcpCheck.True(t, errors.As(err, &problem), "%v", err)
			mcpCheck.Equal(t, "plugin_protocol_unsupported", problem.Code)
			mcpCheck.Equal(t, "0.57.0", problem.NeedCore)
			result, err := installByName(t, app, "action-insights", "by-name-compatible")
			mcpCheck.NoError(t, err)
			if result.Plugin == nil {
				t.Fatal("by-name install returned no plugin")
			}
			mcpCheck.Equal(t, "1.1.1", result.Plugin.Version)
			awaitAddonActive(t, app, result.Plugin.InstallID)
		})
		t.Run("higher-core-only directory is skipped quietly", func(t *testing.T) {
			app, router, _ := setupMCP(t)
			setCore(app)
			publish(t, app, "1.2.0", "0.57.0")
			var mu sync.Mutex
			requests := 0
			served := app.addons.download
			app.addons.download = &http.Client{Transport: opsTestTransport(func(req *http.Request) (*http.Response, error) {
				mu.Lock()
				requests++
				mu.Unlock()
				return served.Transport.RoundTrip(req)
			})}
			requestsOf := func() int {
				mu.Lock()
				defer mu.Unlock()
				return requests
			}
			for range 3 {
				app.installAddonDefaults(t.Context(), "user-alice")
			}
			_, installed := b7Installed(app, "action-insights")
			mcpCheck.False(t, installed)
			_, err := installByName(t, app, "action-insights", "only-newer-core")
			var problem addonProblem
			mcpCheck.True(t, errors.As(err, &problem), "%v", err)
			mcpCheck.Equal(t, "plugin_protocol_unsupported", problem.Code)
			mcpCheck.Equal(t, "0.57.0", problem.NeedCore)
			web := relaytestHTTP(router, "alice")
			for range 3 {
				listed := web.Request(http.MethodGet, "/v1/plugins?kind=app", nil)
				mcpCheck.Equal(t, http.StatusOK, listed.Code, listed.Body.String())
				catalog := web.Request(http.MethodGet, "/v1/plugins/catalog", nil)
				mcpCheck.Equal(t, http.StatusOK, catalog.Code, catalog.Body.String())
				var page wire.PluginCatalogPage
				mcpCheck.NoError(t, json.Unmarshal(catalog.Body.Bytes(), &page))
				mcpCheck.Len(t, page.Items, 0)
			}
			mcpCheck.Equal(t, 0, requestsOf(), "default installs and list pulls requested the directory again")
		})
	})

	t.Run("default install broadcasts apps.changed only when it installs", func(t *testing.T) {
		app, router, _ := setupMCP(t)
		server := httptest.NewServer(router)
		t.Cleanup(server.Close)
		page := dialAppEventWS(t, server, "alice")
		waitAppEventWS(t, app, "user-alice", false)
		serveSignedAddonFixture(t, app, "builtin", "1.0.0", `,"description":{"en":"Builtin","zh":"内置"}`,
			b7BuiltinAppFixture("action-insights", "actioninsights", "action_insights"))
		app.installAddonDefaults(t.Context(), "user-alice")
		installed, ok := b7Installed(app, "action-insights")
		mcpCheck.True(t, ok)
		awaitAddonActive(t, app, installed.ID)
		frame := page.wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeAppsChanged }, 5*time.Second)
		var payload map[string]any
		mcpCheck.NoError(t, frame.Decode(&payload))
		mcpCheck.Len(t, payload, 0)
		app.installAddonDefaults(t.Context(), "user-alice")
		time.Sleep(150 * time.Millisecond)
		page.mu.Lock()
		for _, seen := range page.frames {
			if seen.Type == wire.TypeAppsChanged {
				t.Fatal("repeated default install sent another apps.changed frame")
			}
		}
		page.mu.Unlock()
		_, err := app.setAddonState(t.Context(), "user-alice", installed.ID, "disabled", nil)
		mcpCheck.NoError(t, err)
		page.wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeAppsChanged }, 5*time.Second)
		mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", installed.ID, "web"))
		page.wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeAppsChanged }, 5*time.Second)
	})

	t.Run("a default app with a failing dependency does not broadcast apps.changed", func(t *testing.T) {
		app, router, _ := setupMCP(t)
		server := httptest.NewServer(router)
		t.Cleanup(server.Close)
		page := dialAppEventWS(t, server, "alice")
		waitAppEventWS(t, app, "user-alice", false)
		app.addonDefaults = []string{"loopapp"}
		serveSignedAddonFixture(t, app, "builtin", "1.0.0",
			`,"description":{"en":"Loop","zh":"循环"},"dependencies":[`+loopDependency("ghost", "1.0.0", false)+`]`,
			addonFixtureOptions{name: "loopapp", prefix: "loopapp", protocol: "1.3", zhName: "应用loopapp", servers: `{}`, tools: `{}`,
				app:    `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"主页","en":"Main"}}],"entry":"main","uses":[]}`,
				views:  map[string][]byte{"com.lumenlan.kite/ui/main.html": []byte(`<!doctype html><html><body>loop</body></html>`)},
				assets: map[string][]byte{"skills/loopapp/SKILL.md": []byte("# Loop")},
			})
		app.installAddonDefaults(t.Context(), "user-alice")
		_, installed := b7Installed(app, "loopapp")
		mcpCheck.False(t, installed)
		time.Sleep(150 * time.Millisecond)
		page.mu.Lock()
		for _, frame := range page.frames {
			if frame.Type == wire.TypeAppsChanged {
				page.mu.Unlock()
				t.Fatal("an incomplete default install sent apps.changed")
			}
		}
		page.mu.Unlock()
	})

	t.Run("an installed default is recorded when only a newer-core release exists", func(t *testing.T) {
		app, router, _ := setupMCP(t)
		product := buildVersion
		t.Cleanup(func() { buildVersion = product })
		buildVersion = "v0.56.0"
		app.readBuildInfo = func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{Main: debug.Module{Path: coreModulePath}}, true
		}
		fixture := b7BuiltinAppFixture("action-insights", "actioninsights", "action_insights")
		fixture.minCore = "0.56.0"
		serveSignedAddonFixture(t, app, "builtin", "1.1.1", `,"description":{"en":"Builtin","zh":"内置"}`, fixture)
		result, err := installByName(t, app, "action-insights", "manual-default")
		mcpCheck.NoError(t, err)
		if result.Plugin == nil {
			t.Fatal("action-insights 1.1.1 was not installed")
		}
		id := result.Plugin.InstallID
		awaitAddonActive(t, app, id)
		_, err = app.addons.db.ExecContext(t.Context(), "DELETE FROM ops_calls WHERE service_id=? AND member=? AND tool=?",
			addonServiceID("user-alice", addonDefaultKey("action-insights")), "user-alice", addonDefaultInstallOp)
		mcpCheck.NoError(t, err)
		newer := b7BuiltinAppFixture("action-insights", "actioninsights", "action_insights")
		newer.minCore = "0.57.0"
		serveSignedAddonFixture(t, app, "builtin", "1.2.0", `,"description":{"en":"Builtin","zh":"内置"}`, newer)
		app.addons.mu.Lock()
		filtered := *app.addons.catalog.index
		filtered.Plugins = slices.DeleteFunc(slices.Clone(filtered.Plugins), func(release addon.Release) bool {
			return release.Name == "action-insights" && release.Version == "1.1.1"
		})
		app.addons.catalog.index = &filtered
		app.addons.mu.Unlock()
		var requestsMu sync.Mutex
		requests := 0
		served := app.addons.download.Transport
		app.addons.download = &http.Client{Transport: opsTestTransport(func(req *http.Request) (*http.Response, error) {
			requestsMu.Lock()
			requests++
			requestsMu.Unlock()
			return served.RoundTrip(req)
		})}
		requestsOf := func() int {
			requestsMu.Lock()
			defer requestsMu.Unlock()
			return requests
		}
		web := relaytestHTTP(router, "alice")
		listed := web.Request(http.MethodGet, "/v1/plugins?kind=app", nil)
		mcpCheck.Equal(t, http.StatusOK, listed.Code, listed.Body.String())
		deadline := time.Now().Add(10 * time.Second)
		for {
			handled, err := app.opsCalls().addonDefaultInstalled(t.Context(), "user-alice",
				addonServiceID("user-alice", addonDefaultKey("action-insights")))
			mcpCheck.NoError(t, err)
			if handled {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the installed default was not recorded")
			}
			time.Sleep(20 * time.Millisecond)
		}
		mcpCheck.Equal(t, 0, requestsOf(), "recording an installed default downloaded a package")
		mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", id, "web"))
		buildVersion = "v0.57.0"
		listed = web.Request(http.MethodGet, "/v1/plugins?kind=app", nil)
		mcpCheck.Equal(t, http.StatusOK, listed.Code, listed.Body.String())
		app.installAddonDefaults(t.Context(), "user-alice")
		_, reinstalled := b7Installed(app, "action-insights")
		mcpCheck.False(t, reinstalled)
		mcpCheck.Equal(t, 0, requestsOf())
	})
}

func b7CoreToolNames() map[string]bool {
	names := map[string]bool{}
	add := func(tools []sessiontools.Tool) {
		for _, tool := range tools {
			names[tool.Name] = true
		}
	}
	for _, name := range (relayToolCatalog{}).descriptionNames() {
		names[name] = true
	}
	add(workbenchTools())
	add(sessiontools.AgentTools())
	add(sessiontools.DossierTools())
	add(sessiontools.ActionInsightTools())
	add(sessiontools.MCPManagementSurfaceTools())
	add(sessiontools.MCPServiceTools())
	add(sessiontools.OpsTools())
	add(sessiontools.PluginTools())
	add(sessiontools.FlowTools())
	add(sessiontools.NotifyTools())
	add(sessiontools.RuleTools())
	add(sessiontools.StorageTools())
	add(sessiontools.ReleaseTools())
	add(sessiontools.CloudServerTools())
	add(sessiontools.MemberEventTools(true))
	add(sessiontools.ContainerTools())
	add(sessiontools.GroupTools())
	add(sessiontools.BotTools())
	add(sessiontools.PlanTools())
	add(sessiontools.WorkspaceTools())
	add(sessiontools.CustomAgentTools())
	add(sessiontools.AgentInstallTools())
	add(sessiontools.AgentKeyTools())
	add(sessiontools.MachineEnrollTools())
	add(sessiontools.MachineUpdateTools())
	add(sessiontools.RestartTools())
	add(sessiontools.AdminRunTools())
	add(sessiontools.ProjectTools())
	add(sessiontools.SSHServerTools())
	add(sessiontools.SecretTools(true))
	add(sessiontools.LoopTools(true))
	add(sessiontools.Tools(true))
	add(sessiontools.MemoryTools(false))
	add(sessiontools.ReadinessTools())
	add(sessiontools.ATAttachmentTools(true))
	return names
}

// TestBuiltinAppSkillsNameRealTools checks every built-in app Skill only names
// core kite tools that exist. It globs the app directories so a newly added app
// is covered automatically.
func TestBuiltinAppSkillsNameRealTools(t *testing.T) {
	core := b7CoreToolNames()
	pattern := filepath.Join("..", "..", "web", "apps", "*", "plugin", "skills", "*", "SKILL.md")
	files, err := filepath.Glob(pattern)
	mcpCheck.NoError(t, err)
	if len(files) == 0 {
		t.Fatalf("no built-in app skills found at %s", pattern)
	}
	toolName := regexp.MustCompile(`\bkite_[a-z0-9_]+\b`)
	for _, file := range files {
		body, err := os.ReadFile(file)
		mcpCheck.NoError(t, err)
		for _, name := range toolName.FindAllString(string(body), -1) {
			mcpCheck.True(t, core[name], "%s mentions unknown tool %s", file, name)
		}
	}
}

// TestCloudComputersAppBridge covers E1 and E2: the container permission bridge,
// its direct/card write classes, card faces and the two-step remove ticket.
func TestCloudComputersAppBridge(t *testing.T) {
	app, router, _ := setupMCP(t)
	const token, actor = "b7box", "user-b7box"
	web := relaytestHTTP(router, token)
	seedOwnedMachine(app, actor, "m-b7-box", "")

	type callRecord struct {
		tool    string
		caller  ext.AgentCaller
		bearers []string
		args    map[string]any
	}
	var mu sync.Mutex
	var calls []callRecord
	states := map[string]*wire.ContainerState{
		"box-1":  {ContainerID: "box-1", Name: "写作助手", Agent: "claude", Channel: "byok", State: "stopped"},
		"box-2":  {ContainerID: "box-2", Name: "数据整理", Agent: "codex", Channel: "platform", State: "stopped"},
		"arch-1": {ContainerID: "arch-1", Name: "旧项目", Agent: "codex", Channel: "platform", State: "archived"},
	}
	const removeTicket = "b7-remove-ticket-secret"
	removePreviews, removeConfirms := 0, 0
	countTool := func(tool string) int {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for _, call := range calls {
			if call.tool == tool {
				n++
			}
		}
		return n
	}
	copyState := func(v *wire.ContainerState) wire.ContainerState {
		if v == nil {
			return wire.ContainerState{}
		}
		return *v
	}
	app.containerProduct.CallTool = func(_ context.Context, caller ext.AgentCaller, name string, raw json.RawMessage, bearers ...string) (any, error) {
		var args map[string]any
		_ = json.Unmarshal(raw, &args)
		mu.Lock()
		calls = append(calls, callRecord{tool: name, caller: caller, bearers: slices.Clone(bearers), args: args})
		mu.Unlock()
		id, _ := args["containerId"].(string)
		switch name {
		case containerToolList:
			mu.Lock()
			list := make([]wire.ContainerState, 0, len(states))
			for _, key := range []string{"box-1", "box-2", "arch-1"} {
				if v := states[key]; v != nil {
					list = append(list, *v)
				}
			}
			mu.Unlock()
			return gin.H{"containers": list}, nil
		case containerToolGet:
			mu.Lock()
			v := states[id]
			out := copyState(v)
			mu.Unlock()
			if v == nil {
				return nil, mcpFailure("not_found", "")
			}
			return out, nil
		case containerToolRename:
			mu.Lock()
			v := states[id]
			var out wire.ContainerState
			if v != nil {
				if value, ok := args["name"].(string); ok {
					v.Name = value
				}
				out = *v
			}
			mu.Unlock()
			if v == nil {
				return nil, mcpFailure("not_found", "")
			}
			return out, nil
		case containerToolExport:
			return gin.H{"url": "https://download.invalid/export"}, nil
		case containerToolRestore:
			mu.Lock()
			v := states[id]
			if v != nil {
				v.State = "stopped"
			}
			out := copyState(v)
			mu.Unlock()
			if v == nil {
				return nil, mcpFailure("not_found", "")
			}
			return out, nil
		case containerToolStart:
			mu.Lock()
			v := states[id]
			if v != nil {
				v.State = "starting"
			}
			out := copyState(v)
			mu.Unlock()
			if v == nil {
				return nil, mcpFailure("not_found", "")
			}
			return out, nil
		case containerToolStop, containerToolRestart:
			mu.Lock()
			v := states[id]
			if v != nil {
				v.State = "stopped"
			}
			out := copyState(v)
			mu.Unlock()
			if v == nil {
				return nil, mcpFailure("not_found", "")
			}
			return out, nil
		case containerToolCreate:
			nameArg, _ := args["name"].(string)
			agentArg, _ := args["agent"].(string)
			channelArg, _ := args["channel"].(string)
			created := &wire.ContainerState{ContainerID: "new-1", Name: nameArg, Agent: agentArg, Channel: channelArg, State: "stopped"}
			mu.Lock()
			states["new-1"] = created
			out := *created
			mu.Unlock()
			return out, nil
		case containerToolRemove:
			tokenArg, _ := args["confirmationToken"].(string)
			if tokenArg == "" {
				mu.Lock()
				removePreviews++
				mu.Unlock()
				return gin.H{"confirmationToken": removeTicket, "expiresAt": 123, "savedBytes": 10}, nil
			}
			if tokenArg != removeTicket {
				return nil, mcpFailure("invalid_confirmation", "")
			}
			mu.Lock()
			removeConfirms++
			delete(states, id)
			mu.Unlock()
			return gin.H{"container": wire.ContainerState{ContainerID: id, State: "released"}}, nil
		default:
			return nil, mcpFailure("mcp_tool_unknown", "")
		}
	}

	signed := installWriteTestApp(t, app, router, token, "b7signed", "official", "container_manage")
	third := installWriteTestApp(t, app, router, token, "b7third", "third_party", "container_manage")
	for _, id := range []string{signed, third} {
		chooseWritePermission(t, router, token, id, gin.H{"container_manage": "allow"})
	}

	// Read tools reach the downstream without conversion; the read credentials
	// are the owner's own bridge identity.
	listed := postAppWrite(t, web, signed, containerToolList, "read-list", gin.H{})
	mcpCheck.Equal(t, "done", listed.Status, listed.Code)
	mcpCheck.Contains(t, string(listed.Result), "写作助手")
	mcpCheck.Contains(t, string(listed.Result), "旧项目")
	fetched := postAppWrite(t, web, signed, containerToolGet, "read-get", gin.H{"containerId": "box-1"})
	mcpCheck.Equal(t, "done", fetched.Status, fetched.Code)
	mcpCheck.Contains(t, string(fetched.Result), "写作助手")
	machines := postAppWrite(t, web, signed, "kite_list_machines", "read-machines", gin.H{})
	mcpCheck.Equal(t, "done", machines.Status, machines.Code)
	mcpCheck.Contains(t, string(machines.Result), "m-b7-box")

	// Operations switches are never in the permission table.
	for _, tool := range []string{"kite_get_ops_switches", "kite_set_ops_switch"} {
		reply := postAppWrite(t, web, signed, tool, "ops-"+tool, gin.H{})
		mcpCheck.Equal(t, "failed", reply.Status, tool)
		mcpCheck.Equal(t, wire.AppErrToolUndeclared, reply.Code, tool)
	}

	// Signed apps write rename/export/restore directly.
	renamed := postAppWrite(t, web, signed, containerToolRename, "direct-rename",
		gin.H{"containerId": "box-2", "name": "改名后"})
	mcpCheck.Equal(t, "done", renamed.Status, renamed.Code)
	exported := postAppWrite(t, web, signed, containerToolExport, "direct-export", gin.H{"containerId": "box-2"})
	mcpCheck.Equal(t, "done", exported.Status, exported.Code)
	mcpCheck.Contains(t, string(exported.Result), "download.invalid")
	restoredSigned := postAppWrite(t, web, signed, containerToolRestore, "signed-restore", gin.H{"containerId": "arch-1"})
	mcpCheck.Equal(t, "done", restoredSigned.Status, restoredSigned.Code)
	mu.Lock()
	mcpCheck.Equal(t, "改名后", states["box-2"].Name)
	mcpCheck.Equal(t, "stopped", states["arch-1"].State)
	mu.Unlock()
	mcpCheck.Equal(t, 1, countTool(containerToolRename))
	mcpCheck.Equal(t, 1, countTool(containerToolExport))
	mcpCheck.Equal(t, 1, countTool(containerToolRestore))

	// A third-party direct write always gets an application card first.
	thirdRename := postAppWrite(t, web, third, containerToolRename, "third-rename",
		gin.H{"containerId": "box-2", "name": "第三方改名"})
	mcpCheck.Equal(t, "needs_confirmation", thirdRename.Status, thirdRename.Code)
	mcpCheck.Equal(t, 1, countTool(containerToolRename))
	renameCard := appCardFaceOfVariant(t, app, thirdRename.CallID)
	mcpCheck.Equal(t, approvalAppAction, renameCard.Kind)
	mcpCheck.Equal(t, appActionContainerRename, renameCard.Payload.Variant)
	mcpCheck.Equal(t, "改名后", renameCard.Payload.Subject)
	mcpCheck.True(t, renameCard.Payload.App != nil && renameCard.Payload.App.ThirdParty &&
		renameCard.Payload.App.InstallID == third && renameCard.Payload.App.Permission == "container_manage")
	mcpCheck.Len(t, renameCard.Payload.Facts, 1)
	mcpCheck.Equal(t, containerFactNewName, renameCard.Payload.Facts[0].Code)
	mcpCheck.Equal(t, "第三方改名", renameCard.Payload.Facts[0].Params["name"])
	mcpCheck.False(t, renameCard.Payload.Irreversible)
	mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, thirdRename.CallID, "approval.approve"))
	mu.Lock()
	mcpCheck.Equal(t, "第三方改名", states["box-2"].Name)
	mu.Unlock()
	mcpCheck.Equal(t, 2, countTool(containerToolRename))

	thirdExport := postAppWrite(t, web, third, containerToolExport, "third-export", gin.H{"containerId": "box-2"})
	mcpCheck.Equal(t, "needs_confirmation", thirdExport.Status, thirdExport.Code)
	mcpCheck.Equal(t, 1, countTool(containerToolExport))
	exportCard := appCardFaceOfVariant(t, app, thirdExport.CallID)
	mcpCheck.Equal(t, appActionContainerExport, exportCard.Payload.Variant)
	mcpCheck.Equal(t, "warn", exportCard.Payload.Facts[0].Tone)
	mcpCheck.Equal(t, containerFactExportLink, exportCard.Payload.Facts[0].Code)
	_ = web.Request(http.MethodPost, "/v1/decisions/"+thirdExport.CallID+"/dismiss", nil)
	mcpCheck.Equal(t, 1, countTool(containerToolExport))

	// A third-party restore gets a card and reaches the downstream only after
	// the owner agrees; a signed restore above reached it directly.
	mu.Lock()
	states["arch-1"].State = "archived"
	mu.Unlock()
	thirdRestore := postAppWrite(t, web, third, containerToolRestore, "third-restore", gin.H{"containerId": "arch-1"})
	mcpCheck.Equal(t, "needs_confirmation", thirdRestore.Status, thirdRestore.Code)
	mcpCheck.Equal(t, 1, countTool(containerToolRestore))
	restoreCard := appCardFaceOfVariant(t, app, thirdRestore.CallID)
	mcpCheck.Equal(t, appActionContainerRestore, restoreCard.Payload.Variant)
	mcpCheck.Equal(t, "旧项目", restoreCard.Payload.Subject)
	mcpCheck.Equal(t, containerFactRestoreStorage, restoreCard.Payload.Facts[0].Code)
	mcpCheck.True(t, restoreCard.Payload.App != nil && restoreCard.Payload.App.ThirdParty)
	mu.Lock()
	mcpCheck.Equal(t, "archived", states["arch-1"].State)
	mu.Unlock()
	mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, thirdRestore.CallID, "approval.approve"))
	mcpCheck.Equal(t, 2, countTool(containerToolRestore))
	mu.Lock()
	mcpCheck.Equal(t, "stopped", states["arch-1"].State)
	mu.Unlock()

	// A container reported missing by the pre-card read stops the card; no
	// decision is created and the start tool is never called.
	missingStart := postAppWrite(t, web, signed, containerToolStart, "start-missing", gin.H{"containerId": "missing"})
	mcpCheck.Equal(t, "failed", missingStart.Status, missingStart.Code)
	mcpCheck.Equal(t, "not_found", missingStart.Code)
	mcpCheck.Equal(t, "", missingStart.CallID)

	// Signed start still gets a card and the downstream start tool is not called
	// before approval; the card facts carry the fee warning.
	startBegan := countTool(containerToolStart)
	startReply := postAppWrite(t, web, signed, containerToolStart, "signed-start", gin.H{"containerId": "box-1"})
	mcpCheck.Equal(t, "needs_confirmation", startReply.Status, startReply.Code)
	mcpCheck.True(t, strings.HasPrefix(startReply.CallID, approvalIDPrefix))
	mcpCheck.Equal(t, startBegan, countTool(containerToolStart))
	startCard := appCardFaceOfVariant(t, app, startReply.CallID)
	mcpCheck.Equal(t, appActionContainerStart, startCard.Payload.Variant)
	mcpCheck.Equal(t, "写作助手", startCard.Payload.Subject)
	mcpCheck.True(t, startCard.Payload.App != nil && !startCard.Payload.App.ThirdParty)
	mcpCheck.True(t, slices.ContainsFunc(startCard.Payload.Facts, func(f ext.DecisionApprovalFact) bool {
		return f.Code == containerFactStartMayCharge && f.Tone == "warn"
	}), "%+v", startCard.Payload.Facts)
	mcpCheck.True(t, slices.ContainsFunc(startCard.Payload.Facts, func(f ext.DecisionApprovalFact) bool {
		return f.Code == containerFactAgent && f.Params["name"] == "claude"
	}), "%+v", startCard.Payload.Facts)
	replayStart := postAppWrite(t, web, signed, containerToolStart, "signed-start", gin.H{"containerId": "box-1"})
	mcpCheck.Equal(t, startReply.CallID, replayStart.CallID)
	mcpCheck.Equal(t, startBegan, countTool(containerToolStart))
	mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, startReply.CallID, "approval.approve"))
	mcpCheck.Equal(t, startBegan+1, countTool(containerToolStart))
	_, startDone := appGetCall(t, web, signed, startReply.CallID)
	mcpCheck.Equal(t, "done", startDone.Status, startDone.Code)

	// Remove never reaches the downstream before approval; the app bridge rejects
	// createIdempotencyKey and any ticket the application tries to supply, and
	// the server ticket never appears in any response.
	beforeRemove := countTool(containerToolRemove)
	tokenRemove := postAppWrite(t, web, signed, containerToolRemove, "remove-token",
		gin.H{"containerId": "box-1", "confirmationToken": "application-supplied"})
	mcpCheck.Equal(t, "failed", tokenRemove.Status, tokenRemove.Code)
	mcpCheck.Equal(t, "confirmation_moved", tokenRemove.Code)
	mcpCheck.Equal(t, "", tokenRemove.CallID)
	mcpCheck.Equal(t, beforeRemove, countTool(containerToolRemove))
	badRemove := postAppWrite(t, web, signed, containerToolRemove, "remove-bad",
		gin.H{"containerId": "box-1", "createIdempotencyKey": "create-1"})
	mcpCheck.Equal(t, "failed", badRemove.Status, badRemove.Code)
	mcpCheck.Equal(t, "mcp_input_invalid", badRemove.Code)
	mcpCheck.True(t, badRemove.Detail != nil && badRemove.Detail.Field == "createIdempotencyKey")
	mcpCheck.Equal(t, beforeRemove, countTool(containerToolRemove))
	removeReply := postAppWrite(t, web, signed, containerToolRemove, "remove-once", gin.H{"containerId": "box-1"})
	mcpCheck.Equal(t, "needs_confirmation", removeReply.Status, removeReply.Code)
	mcpCheck.Equal(t, beforeRemove, countTool(containerToolRemove))
	mcpCheck.NotContains(t, string(removeReply.Result), removeTicket)
	mcpCheck.True(t, removeReply.Detail == nil || !strings.Contains(removeReply.Detail.Message, removeTicket))
	removeCard := appCardFaceOfVariant(t, app, removeReply.CallID)
	mcpCheck.Equal(t, appActionContainerRemove, removeCard.Payload.Variant)
	mcpCheck.Equal(t, "写作助手", removeCard.Payload.Subject)
	mcpCheck.True(t, removeCard.Payload.Irreversible)
	mcpCheck.True(t, slices.ContainsFunc(removeCard.Payload.Facts, func(f ext.DecisionApprovalFact) bool {
		return f.Code == containerFactRemovesFiles && f.Tone == "warn"
	}), "%+v", removeCard.Payload.Facts)
	mu.Lock()
	mcpCheck.Equal(t, 0, removePreviews)
	mcpCheck.Equal(t, 0, removeConfirms)
	mu.Unlock()
	mcpCheck.Equal(t, http.StatusOK, answerAppApproval(t, web, removeReply.CallID, "approval.approve"))
	mu.Lock()
	mcpCheck.Equal(t, 1, removePreviews)
	mcpCheck.Equal(t, 1, removeConfirms)
	_, stillThere := states["box-1"]
	mu.Unlock()
	mcpCheck.False(t, stillThere)
	_, removeDone := appGetCall(t, web, signed, removeReply.CallID)
	mcpCheck.Equal(t, "done", removeDone.Status, removeDone.Code)
	mcpCheck.NotContains(t, string(removeDone.Result), removeTicket)

	// Every downstream call used the owner's own bridge identity and no account
	// bearer token; the audit trail also records the write without arguments.
	mu.Lock()
	mcpCheck.True(t, len(calls) > 0)
	for _, call := range calls {
		mcpCheck.Equal(t, "user:"+actor, call.caller.ID, call.tool)
		mcpCheck.Equal(t, actor, call.caller.Owner, call.tool)
		mcpCheck.Equal(t, "", call.caller.ClientID, call.tool)
		mcpCheck.Equal(t, 0, len(call.bearers), call.tool)
		mcpCheck.True(t, call.caller.App != nil, call.tool)
	}
	mu.Unlock()
	audits := app.audit.Query(AuditQuery{Kind: AuditAppWrite, Actor: actor, Limit: 200})
	foundRemoveOK := false
	for _, entry := range audits {
		mcpCheck.NotContains(t, entry.Detail, "createIdempotencyKey")
		if entry.Target == containerToolRemove && entry.Result == "ok" && strings.Contains(entry.Detail, signed) &&
			strings.Contains(entry.Detail, "container_manage") && strings.Contains(entry.Detail, "card") {
			foundRemoveOK = true
		}
	}
	mcpCheck.True(t, foundRemoveOK, "%+v", audits)

	// With no container service (personal edition), app write tools fail
	// directly without creating a doomed card, and read tools return
	// mcp_tool_unknown while the ordinary agent channel keeps unknown_tool.
	withService := app.containerProduct.CallTool
	app.containerProduct.CallTool = nil
	createOff := postAppWrite(t, web, signed, containerToolCreate, "no-service-create",
		gin.H{"agent": "claude", "channel": "byok", "name": "无服务"})
	mcpCheck.Equal(t, "failed", createOff.Status, createOff.Code)
	mcpCheck.Equal(t, "mcp_tool_unknown", createOff.Code)
	mcpCheck.Equal(t, "", createOff.CallID)
	startOff := postAppWrite(t, web, signed, containerToolStart, "no-service-start", gin.H{"containerId": "box-2"})
	mcpCheck.Equal(t, "failed", startOff.Status, startOff.Code)
	mcpCheck.Equal(t, "mcp_tool_unknown", startOff.Code)
	mcpCheck.Equal(t, "", startOff.CallID)
	listOff := postAppWrite(t, web, signed, containerToolList, "no-service-list", gin.H{})
	mcpCheck.Equal(t, "failed", listOff.Status, listOff.Code)
	mcpCheck.Equal(t, "mcp_tool_unknown", listOff.Code)
	getOff := postAppWrite(t, web, signed, containerToolGet, "no-service-get", gin.H{"containerId": "box-2"})
	mcpCheck.Equal(t, "failed", getOff.Status, getOff.Code)
	mcpCheck.Equal(t, "mcp_tool_unknown", getOff.Code)
	_, agentErr := app.agentToolCall(t.Context(), agentCredential{ID: "user:" + actor, Owner: actor, Scopes: agentScopes}, containerToolList, json.RawMessage(`{}`))
	mcpCheck.True(t, agentErr != nil && agentErr.Error() == "unknown_tool", "%v", agentErr)
	app.containerProduct.CallTool = withService
}
