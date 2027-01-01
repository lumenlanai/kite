package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func publishCatalogApp(t *testing.T, app *App, name, version string, docx bool) {
	t.Helper()
	tools := `{"read":{"risk":"read","label":{"en":"Read","zh":"读取"}}}`
	servers := `{"main":{"type":"streamable-http","url":"https://` + name + `.example/mcp"}}`
	appField := `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"en":"Main","zh":"主页"}}],"entry":"main","uses":["read"]}`
	if docx {
		tools = `{}`
		servers = `{}`
		appField = `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"en":"Main","zh":"主页"}}],"entry":"main","uses":[],"fileHandlers":[{"view":"main","extensions":[".docx"],"maxBytes":20971520}]}`
	}
	serveSignedAddonFixture(t, app, "official", version, `,"description":{"en":"`+name+`","zh":"`+name+`"}`, addonFixtureOptions{
		name: name, prefix: name, protocol: "1.5", zhName: name, tools: tools, servers: servers, app: appField,
		views:  map[string][]byte{"com.lumenlan.kite/ui/main.html": []byte("<!doctype html><p>" + name + "</p>")},
		assets: map[string][]byte{"skills/" + name + "/SKILL.md": []byte("# " + name)},
	})
}

func publishCatalogPlugin(t *testing.T, app *App, name, version string, notify bool) {
	t.Helper()
	tools := `{"read":{"risk":"read","label":{"en":"Read","zh":"读取"}}}`
	extra := `,"description":{"en":"` + name + `","zh":"` + name + `"}`
	if notify {
		tools = `{"send":{"risk":"write","confirmWrite":true,"label":{"en":"Send","zh":"发送"}}}`
		extra += `,"notify":{"sendTool":"send","events":["authz_pending","delegation_done"]}`
	}
	serveSignedAddonFixture(t, app, "official", version, extra, addonFixtureOptions{
		name: name, prefix: name, protocol: "1.5", zhName: name, tools: tools,
		servers: `{"main":{"type":"streamable-http","url":"https://` + name + `.example/mcp"}}`,
		assets:  map[string][]byte{"skills/" + name + "/SKILL.md": []byte("# " + name)},
	})
}

func setCatalogRelease(t *testing.T, app *App, name, version string, isApp *bool, extensions, events []string) {
	t.Helper()
	app.addons.mu.Lock()
	defer app.addons.mu.Unlock()
	if app.addons.catalog.index == nil {
		t.Fatal("missing catalog index")
	}
	for i := range app.addons.catalog.index.Plugins {
		r := &app.addons.catalog.index.Plugins[i]
		if r.Name == name && r.Version == version {
			r.App, r.FileExtensions, r.NotifyEvents = isApp, extensions, events
			app.addons.catalog.listings = nil
			return
		}
	}
	t.Fatalf("release %s@%s not in index", name, version)
}

func pageNames(page wire.PluginCatalogPage) []string {
	out := make([]string, 0, len(page.Items))
	for _, item := range page.Items {
		out = append(out, item.Name)
	}
	return out
}

func publishInstallableApp(t *testing.T, app *App, name string) {
	t.Helper()
	serveSignedAddonFixture(t, app, "official", "1.0.0", `,"description":{"en":"App","zh":"应用"}`, addonFixtureOptions{
		name: name, prefix: name, protocol: "1.3", zhName: "应用" + name, tools: loopToolsFixture,
		servers: `{"main":{"type":"streamable-http","url":"https://` + name + `.example/mcp"}}`,
		app:     `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"en":"Main","zh":"主页"}}],"entry":"main","uses":["read"]}`,
		views:   map[string][]byte{"com.lumenlan.kite/ui/main.html": []byte("<!doctype html><p>app</p>")},
		assets:  map[string][]byte{"skills/" + name + "/SKILL.md": []byte("# " + name)},
	})
}

func publishInstallablePlugin(t *testing.T, app *App, name string) {
	t.Helper()
	serveSignedAddonFixture(t, app, "official", "1.0.0", `,"description":{"en":"Plugin","zh":"插件"}`, addonFixtureOptions{
		name: name, prefix: name, protocol: "1.0", zhName: "插件" + name, tools: loopToolsFixture,
		servers: `{"main":{"type":"streamable-http","url":"https://` + name + `.example/mcp"}}`,
	})
}

func TestCatalogEffectiveReleaseFilterAndCursor(t *testing.T) {
	t.Run("mixed 35 packages paginate by effective release after filtering", func(t *testing.T) {
		app, router, _ := setupMCP(t)
		yes, no := true, false
		for i := 0; i < 29; i++ {
			name := fmt.Sprintf("p%02d", i)
			docx := i == 6
			publishCatalogApp(t, app, name, "1.0.0", docx)
			// p05 is an old directory entry without the app flag: cold parsing must keep it.
			switch {
			case i == 5:
				setCatalogRelease(t, app, name, "1.0.0", nil, nil, nil)
			case docx:
				setCatalogRelease(t, app, name, "1.0.0", &yes, []string{".docx"}, nil)
			default:
				setCatalogRelease(t, app, name, "1.0.0", &yes, nil, nil)
			}
		}
		for i := 0; i < 6; i++ {
			name := fmt.Sprintf("q%02d", i)
			notify := i == 3
			publishCatalogPlugin(t, app, name, "1.0.0", notify)
			if notify {
				setCatalogRelease(t, app, name, "1.0.0", &no, nil, []string{"authz_pending", "delegation_done"})
			} else {
				setCatalogRelease(t, app, name, "1.0.0", &no, nil, nil)
			}
		}

		first, err := app.addonCatalogPage(t.Context(), "user-alice", addonCatalogQuery{Kind: "app"})
		mcpCheck.NoError(t, err)
		mcpCheck.Len(t, first.Items, 20)
		mcpCheck.Equal(t, "p19", first.NextCursor)
		for _, item := range first.Items {
			mcpCheck.True(t, item.App)
			mcpCheck.False(t, item.Name >= "q00")
		}
		rest, err := app.addonCatalogPage(t.Context(), "user-alice", addonCatalogQuery{Kind: "app", Cursor: first.NextCursor})
		mcpCheck.NoError(t, err)
		mcpCheck.Len(t, rest.Items, 9)
		mcpCheck.Equal(t, "", rest.NextCursor)
		names := append(pageNames(first), pageNames(rest)...)
		slices.Sort(names)
		mcpCheck.Equal(t, []string{"p00", "p01", "p02", "p03", "p04", "p05", "p06", "p07", "p08", "p09", "p10", "p11", "p12", "p13", "p14", "p15", "p16", "p17", "p18", "p19", "p20", "p21", "p22", "p23", "p24", "p25", "p26", "p27", "p28"}, names)

		plugins, err := app.addonCatalogPage(t.Context(), "user-alice", addonCatalogQuery{Kind: "plugin"})
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, []string{"q00", "q01", "q02", "q03", "q04", "q05"}, pageNames(plugins))
		mcpCheck.Equal(t, []string{"authz_pending", "delegation_done"}, plugins.Items[3].NotifyEvents)

		docs, err := app.addonCatalogPage(t.Context(), "user-alice", addonCatalogQuery{Kind: "app", Ext: ".docx"})
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, []string{"p06"}, pageNames(docs))
		mcpCheck.Equal(t, []string{".docx"}, docs.Items[0].FileExtensions)

		none, err := app.addonCatalogPage(t.Context(), "user-alice", addonCatalogQuery{Kind: "app", Ext: ".pdf"})
		mcpCheck.NoError(t, err)
		mcpCheck.Len(t, none.Items, 0)
		mcpCheck.Equal(t, "", none.NextCursor)

		// The old entry (App nil) is kept by cold parsing and carries no directory extensions.
		legacy, err := app.addonCatalogPage(t.Context(), "user-alice", addonCatalogQuery{Kind: "app", Cursor: "p00"})
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, slices.Contains(pageNames(legacy), "p05"))

		// Budget stops after 32 cold parses; the cursor names the last finished package, not the one that failed to finish.
		scanned, err := app.addonCatalogPage(t.Context(), "user-alice", addonCatalogQuery{Category: "missing"})
		mcpCheck.NoError(t, err)
		mcpCheck.Len(t, scanned.Items, 0)
		mcpCheck.Equal(t, "q02", scanned.NextCursor)
		remaining, err := app.addonCatalogPage(t.Context(), "user-alice", addonCatalogQuery{Category: "missing", Cursor: scanned.NextCursor})
		mcpCheck.NoError(t, err)
		mcpCheck.Len(t, remaining.Items, 0)
		mcpCheck.Equal(t, "", remaining.NextCursor)

		// Effective release: the newest compatible release says app=true even when an older release said app=false.
		publishCatalogApp(t, app, "p29", "1.1.0", false)
		publishCatalogPlugin(t, app, "p29", "0.9.0", false)
		setCatalogRelease(t, app, "p29", "1.1.0", &yes, nil, nil)
		setCatalogRelease(t, app, "p29", "0.9.0", &no, nil, nil)
		effective, err := app.addonCatalogPage(t.Context(), "user-alice", addonCatalogQuery{Kind: "app", Cursor: "p28"})
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, []string{"p29"}, pageNames(effective))
		mcpCheck.Equal(t, "1.1.0", effective.Items[0].Version)

		web := relaytestHTTP(router, "alice")
		ok := web.Request(http.MethodGet, "/v1/plugins/catalog?kind=app&ext=.docx", nil)
		mcpCheck.Equal(t, http.StatusOK, ok.Code, ok.Body.String())
		var page wire.PluginCatalogPage
		mcpCheck.NoError(t, json.Unmarshal(ok.Body.Bytes(), &page))
		mcpCheck.Equal(t, []string{"p06"}, pageNames(page))
		for _, query := range []string{"kind=everything", "ext=DOCX", "ext=.toolongextension"} {
			bad := web.Request(http.MethodGet, "/v1/plugins/catalog?"+query, nil)
			mcpCheck.Equal(t, http.StatusBadRequest, bad.Code, query, bad.Body.String())
			mcpCheck.Contains(t, bad.Body.String(), `"code":"mcp_input_invalid"`)
		}
	})

	t.Run("legacy index without App keeps ops by cold parsing", func(t *testing.T) {
		app, _, _ := setupMCP(t)
		publishCatalogApp(t, app, "ops", "1.0.0", false)
		// No metadata on the release: App is nil (not false) and FileExtensions/NotifyEvents are unknown.
		asApp, err := app.addonCatalogPage(t.Context(), "user-alice", addonCatalogQuery{Kind: "app"})
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, []string{"ops"}, pageNames(asApp))
		mcpCheck.True(t, asApp.Items[0].App)
		asPlugin, err := app.addonCatalogPage(t.Context(), "user-alice", addonCatalogQuery{Kind: "plugin"})
		mcpCheck.NoError(t, err)
		mcpCheck.Len(t, asPlugin.Items, 0)
	})

	t.Run("app entry without listed extensions is checked against its package", func(t *testing.T) {
		app, _, _ := setupMCP(t)
		yes := true
		publishCatalogApp(t, app, "docs", "1.0.0", true)
		setCatalogRelease(t, app, "docs", "1.0.0", &yes, nil, nil)
		for ext, want := range map[string][]string{".docx": {"docs"}, ".pdf": {}} {
			page, err := app.addonCatalogPage(t.Context(), "user-alice", addonCatalogQuery{Kind: "app", Ext: ext})
			mcpCheck.NoError(t, err)
			mcpCheck.Equal(t, want, pageNames(page), ext)
		}
	})

	t.Run("filter keeps the core-compatible release when a newer one needs more core", func(t *testing.T) {
		app, router, _ := setupMCP(t)
		product := buildVersion
		t.Cleanup(func() { buildVersion = product })
		buildVersion = "v0.56.0"
		app.readBuildInfo = func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{Main: debug.Module{Path: coreModulePath}}, true
		}
		yes, no := true, false
		publishCatalogApp(t, app, "oldkind", "1.0.0", true)
		setCatalogRelease(t, app, "oldkind", "1.0.0", &yes, []string{".docx"}, nil)
		serveSignedAddonFixture(t, app, "official", "2.0.0", `,"description":{"en":"oldkind","zh":"oldkind"}`, addonFixtureOptions{
			name: "oldkind", prefix: "oldkind", protocol: "1.5", zhName: "oldkind", minCore: "0.57.0",
			tools: `{"read":{"risk":"read","label":{"en":"Read"}}}`, servers: `{"main":{"type":"streamable-http","url":"https://oldkind.example/mcp"}}`,
			assets: map[string][]byte{"skills/oldkind/SKILL.md": []byte("# oldkind")},
		})
		setCatalogRelease(t, app, "oldkind", "2.0.0", &no, []string{".pdf"}, nil)
		page, err := app.addonCatalogPage(t.Context(), "user-alice", addonCatalogQuery{Kind: "app", Ext: ".docx"})
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, []string{"oldkind"}, pageNames(page))
		mcpCheck.Equal(t, "1.0.0", page.Items[0].Version)
		ok := relaytestHTTP(router, "alice").Request(http.MethodGet, "/v1/plugins/catalog?kind=app&ext=.docx", nil)
		mcpCheck.Equal(t, http.StatusOK, ok.Code, ok.Body.String())
		var httpPage wire.PluginCatalogPage
		mcpCheck.NoError(t, json.Unmarshal(ok.Body.Bytes(), &httpPage))
		mcpCheck.Equal(t, []string{"oldkind"}, pageNames(httpPage))
	})

	t.Run("timeout keeps cursor on the last completed item", func(t *testing.T) {
		app, _, _ := setupMCP(t)
		yes := true
		publishCatalogApp(t, app, "afast", "1.0.0", false)
		publishCatalogApp(t, app, "bslow", "1.0.0", false)
		publishCatalogApp(t, app, "cnext", "1.0.0", false)
		for _, name := range []string{"afast", "bslow", "cnext"} {
			setCatalogRelease(t, app, name, "1.0.0", &yes, nil, nil)
		}
		prior := app.addons.download
		app.addons.download = &http.Client{Transport: opsTestTransport(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "/bslow/") {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			return prior.Transport.RoundTrip(req)
		})}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		page, err := app.addonCatalogPage(ctx, "user-alice", addonCatalogQuery{Kind: "app"})
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, []string{"afast"}, pageNames(page))
		mcpCheck.Equal(t, "afast", page.NextCursor)
		app.addons.download = prior
		again, err := app.addonCatalogPage(t.Context(), "user-alice", addonCatalogQuery{Kind: "app", Cursor: page.NextCursor})
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, []string{"bslow", "cnext"}, pageNames(again))
	})
}

func TestListAddonsKindUnified(t *testing.T) {
	app, router, _ := setupMCP(t)
	publishInstallableApp(t, app, "appx")
	publishInstallablePlugin(t, app, "plugx")
	_, err := installByName(t, app, "appx", "list-appx")
	mcpCheck.NoError(t, err)
	awaitNamedAddon(t, app, "user-alice", "appx")
	_, err = installByName(t, app, "plugx", "list-plugx")
	mcpCheck.NoError(t, err)
	awaitNamedAddon(t, app, "user-alice", "plugx")

	now := mcpNow()
	mcpCheck.NoError(t, app.mcp.store.createService(t.Context(), mcpService{
		ID: "mcp_catalog_own", Scope: "user", ScopeID: "user-alice", Name: "ownsvc", DisplayName: "我的服务",
		Endpoint: "https://own.example/mcp", AuthKind: "none", State: "enabled", CreatedBy: "user-alice",
		CatalogAt: now, CreatedAt: now, UpdatedAt: now,
	}, nil))
	_, err = app.createMCPSkill(t.Context(), "user-alice", SkillInput{Scope: "user", Name: "ownguide", Title: "我的说明", Body: "按步骤做。"})
	mcpCheck.NoError(t, err)

	names := func(kind wire.PluginKind) []string {
		t.Helper()
		items, err := app.listAddons(t.Context(), "user-alice", "user", "user-alice", kind, false)
		mcpCheck.NoError(t, err)
		out := make([]string, 0, len(items))
		for _, item := range items {
			out = append(out, item.Name)
		}
		slices.Sort(out)
		return out
	}
	mcpCheck.Equal(t, []string{"appx", "ownguide", "ownsvc", "plugx"}, names(""))
	mcpCheck.Equal(t, []string{"appx"}, names("app"))
	mcpCheck.Equal(t, []string{"ownguide", "ownsvc", "plugx"}, names("plugin"))
	mcpCheck.Equal(t, []string{"appx", "plugx"}, names("package"))
	mcpCheck.Equal(t, []string{"ownsvc"}, names("custom_tools"))
	mcpCheck.Equal(t, []string{"ownguide"}, names("custom_guide"))

	// The MCP list tool uses the same unified kind semantics.
	res, err := app.callAddonTool(t.Context(), mcpCaller{member: "user-alice"}, sessiontools.ListPlugins,
		json.RawMessage(`{"kind":"plugin","scope":"user","scopeId":"user-alice"}`))
	mcpCheck.NoError(t, err)
	raw, err := json.Marshal(res)
	mcpCheck.NoError(t, err)
	var listed struct{ Plugins []wire.PluginView }
	mcpCheck.NoError(t, json.Unmarshal(raw, &listed))
	got := make([]string, 0, len(listed.Plugins))
	for _, p := range listed.Plugins {
		got = append(got, p.Name)
	}
	slices.Sort(got)
	mcpCheck.Equal(t, []string{"ownguide", "ownsvc", "plugx"}, got)

	web := relaytestHTTP(router, "alice")
	ok := web.Request(http.MethodGet, "/v1/plugins?kind=plugin", nil)
	mcpCheck.Equal(t, http.StatusOK, ok.Code, ok.Body.String())
	var httpPlugins []wire.PluginView
	mcpCheck.NoError(t, json.Unmarshal(ok.Body.Bytes(), &httpPlugins))
	got = got[:0]
	for _, p := range httpPlugins {
		got = append(got, p.Name)
	}
	slices.Sort(got)
	mcpCheck.Equal(t, []string{"ownguide", "ownsvc", "plugx"}, got)
	bad := web.Request(http.MethodGet, "/v1/plugins?kind=everything", nil)
	mcpCheck.Equal(t, http.StatusBadRequest, bad.Code, bad.Body.String())
	var invalid addonProblem
	_, err = app.listAddons(t.Context(), "user-alice", "user", "user-alice", "everything", false)
	mcpCheck.True(t, errors.As(err, &invalid) && invalid.Code == "mcp_input_invalid" && invalid.Field == "kind")
}

func TestSearchPluginsMCPKindExt(t *testing.T) {
	app, _, _ := setupMCP(t)
	yes, no := true, false
	publishCatalogApp(t, app, "docapp", "1.0.0", true)
	publishCatalogPlugin(t, app, "notifyplug", "1.0.0", true)
	setCatalogRelease(t, app, "docapp", "1.0.0", &yes, []string{".docx"}, nil)
	setCatalogRelease(t, app, "notifyplug", "1.0.0", &no, []string{".pdf"}, []string{"authz_pending"})

	search := func(args any) (wire.PluginCatalogPage, error) {
		t.Helper()
		raw, err := json.Marshal(args)
		mcpCheck.NoError(t, err)
		res, err := app.callAddonTool(t.Context(), mcpCaller{member: "user-alice"}, sessiontools.SearchPlugins, raw)
		if err != nil {
			return wire.PluginCatalogPage{}, err
		}
		out, ok := res.(wire.PluginCatalogPage)
		mcpCheck.True(t, ok)
		return out, nil
	}
	apps, err := search(map[string]any{"kind": "app"})
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, []string{"docapp"}, pageNames(apps))
	plugins, err := search(map[string]any{"kind": "plugin"})
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, []string{"notifyplug"}, pageNames(plugins))
	mcpCheck.Equal(t, []string{"authz_pending", "delegation_done"}, plugins.Items[0].NotifyEvents)
	// A directory annotation for an app-only field must not leak onto a non-app plugin.
	mcpCheck.Len(t, plugins.Items[0].FileExtensions, 0)
	docs, err := search(map[string]any{"kind": "app", "ext": ".docx"})
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, []string{"docapp"}, pageNames(docs))
	mcpCheck.Equal(t, []string{".docx"}, docs.Items[0].FileExtensions)
	var invalid addonProblem
	_, err = search(map[string]any{"kind": "everything"})
	mcpCheck.True(t, errors.As(err, &invalid) && invalid.Code == "mcp_input_invalid" && invalid.Field == "kind")
	_, err = search(map[string]any{"ext": "DOCX"})
	mcpCheck.True(t, errors.As(err, &invalid) && invalid.Code == "mcp_input_invalid" && invalid.Field == "ext")

	// The advertised tool schema carries the same kind / ext constraints for argument checking.
	tools := sessiontools.PluginTools()
	for _, tc := range []struct {
		tool string
		raw  string
		ok   bool
	}{
		{sessiontools.SearchPlugins, `{"kind":"app","ext":".docx"}`, true},
		{sessiontools.SearchPlugins, `{"kind":"everything"}`, false},
		{sessiontools.SearchPlugins, `{"ext":"DOCX"}`, false},
		{sessiontools.ListPlugins, `{"kind":"plugin"}`, true},
		{sessiontools.ListPlugins, `{"kind":"everything"}`, false},
	} {
		_, _, checkErr := sessiontools.CheckToolArguments(tools, tc.tool, "", json.RawMessage(tc.raw))
		mcpCheck.Equal(t, tc.ok, checkErr == nil, tc.tool, tc.raw)
	}
}
