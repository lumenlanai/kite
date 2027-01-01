package relay

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"slices"
	"testing"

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
	t.Run("mixed 35 packages are listed, filtered and paged from summaries alone", func(t *testing.T) {
		app, router, _ := setupMCP(t)
		for i := 0; i < 29; i++ {
			publishCatalogApp(t, app, fmt.Sprintf("p%02d", i), "1.0.0", i == 6)
		}
		for i := 0; i < 6; i++ {
			publishCatalogPlugin(t, app, fmt.Sprintf("q%02d", i), "1.0.0", i == 3)
		}
		reads := countAddonReads(app)
		list := func(query addonCatalogQuery) wire.PluginCatalogPage {
			t.Helper()
			page, err := app.addonCatalogPage(t.Context(), "user-alice", query)
			mcpCheck.NoError(t, err)
			return page
		}
		first := list(addonCatalogQuery{Kind: "app"})
		mcpCheck.Len(t, first.Items, 20)
		mcpCheck.Equal(t, "p19", first.NextCursor)
		mcpCheck.Equal(t, wire.LocalText{ZH: "p00", EN: "Mosaic"}, first.Items[0].DisplayName)
		mcpCheck.Equal(t, wire.LocalText{ZH: "p00", EN: "p00"}, first.Items[0].Description)
		mcpCheck.True(t, first.Items[0].Connects != nil && *first.Items[0].Connects)
		mcpCheck.True(t, first.Items[6].Connects != nil && !*first.Items[6].Connects)
		rest := list(addonCatalogQuery{Kind: "app", Cursor: first.NextCursor})
		mcpCheck.Len(t, rest.Items, 9)
		mcpCheck.Equal(t, "", rest.NextCursor)
		web := relaytestHTTP(router, "alice")
		ok := web.Request(http.MethodGet, "/v1/plugins/catalog?kind=app&ext=.docx", nil)
		mcpCheck.Equal(t, http.StatusOK, ok.Code, ok.Body.String())
		var page wire.PluginCatalogPage
		mcpCheck.NoError(t, json.Unmarshal(ok.Body.Bytes(), &page))
		mcpCheck.Equal(t, []string{"p06"}, pageNames(page))
		mcpCheck.Equal(t, []string{".docx"}, page.Items[0].FileExtensions)

		plugins := list(addonCatalogQuery{Kind: "plugin"})
		mcpCheck.Equal(t, []string{"q00", "q01", "q02", "q03", "q04", "q05"}, pageNames(plugins))
		mcpCheck.Equal(t, []string{"authz_pending", "delegation_done"}, plugins.Items[3].NotifyEvents)
		mcpCheck.Len(t, list(addonCatalogQuery{Kind: "app", Ext: ".pdf"}).Items, 0)
		mcpCheck.Len(t, list(addonCatalogQuery{Category: "product"}).Items, 0)
		mcpCheck.Equal(t, []string{"q03"}, pageNames(list(addonCatalogQuery{Category: "other", Query: "q03"})))
		// Exactly twenty match and only others follow: there is no next page.
		last := list(addonCatalogQuery{Kind: "app", Cursor: "p08"})
		mcpCheck.Len(t, last.Items, 20)
		mcpCheck.Equal(t, "", last.NextCursor)
		mcpCheck.Equal(t, [4]int32{}, reads.counts(), "directory, details, icons, packages")

		for _, query := range []string{"kind=everything", "ext=DOCX", "ext=.toolongextension"} {
			bad := web.Request(http.MethodGet, "/v1/plugins/catalog?"+query, nil)
			mcpCheck.Equal(t, http.StatusBadRequest, bad.Code, query, bad.Body.String())
			mcpCheck.Contains(t, bad.Body.String(), `"code":"mcp_input_invalid"`)
		}
	})

	t.Run("legacy index without App lists registered names without reading packages", func(t *testing.T) {
		app, _, _ := setupMCP(t)
		bare := addonFixtureOptions{name: "ops", prefix: "ops", noSummary: true}
		serveSignedAddonFixture(t, app, "official", "1.0.0", "", bare)
		bare.name, bare.prefix = "docs", "docs"
		serveSignedAddonFixture(t, app, "official", "1.0.0", "", bare)
		yes := true
		setCatalogRelease(t, app, "docs", "1.0.0", &yes, []string{".docx"}, nil)
		reads := countAddonReads(app)
		for kind, want := range map[string]string{"app": "docs", "plugin": "ops"} {
			page, err := app.addonCatalogPage(t.Context(), "user-alice", addonCatalogQuery{Kind: kind})
			mcpCheck.NoError(t, err)
			mcpCheck.Equal(t, []string{want}, pageNames(page), kind)
			mcpCheck.Equal(t, wire.LocalText{ZH: want, EN: want}, page.Items[0].DisplayName)
		}
		mcpCheck.Equal(t, [4]int32{}, reads.counts())
	})

	t.Run("filter keeps the core-compatible release when a newer one needs more core", func(t *testing.T) {
		app, router, _ := setupMCP(t)
		product := buildVersion
		t.Cleanup(func() { buildVersion = product })
		buildVersion = "v0.56.0"
		app.readBuildInfo = func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{Main: debug.Module{Path: coreModulePath}}, true
		}
		publish := func(version, shown, minCore, extension string) {
			t.Helper()
			serveSignedAddonFixture(t, app, "official", version, "", addonFixtureOptions{
				name: "oldkind", prefix: "oldkind", protocol: "1.5", zhName: shown, minCore: minCore, tools: `{}`, servers: `{}`,
				app:   `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"en":"Main","zh":"主页"}}],"entry":"main","uses":[],"fileHandlers":[{"view":"main","extensions":["` + extension + `"],"maxBytes":1024}]}`,
				views: map[string][]byte{"com.lumenlan.kite/ui/main.html": []byte("<!doctype html><p>old</p>")},
			})
		}
		publish("1.0.0", "旧名", "", ".docx")
		publish("2.0.0", "新名", "0.57.0", ".pdf")
		ok := relaytestHTTP(router, "alice").Request(http.MethodGet, "/v1/plugins/catalog?kind=app&ext=.docx", nil)
		mcpCheck.Equal(t, http.StatusOK, ok.Code, ok.Body.String())
		var page wire.PluginCatalogPage
		mcpCheck.NoError(t, json.Unmarshal(ok.Body.Bytes(), &page))
		mcpCheck.Equal(t, []string{"oldkind"}, pageNames(page))
		mcpCheck.Equal(t, "1.0.0", page.Items[0].Version)
		mcpCheck.Equal(t, "旧名", page.Items[0].DisplayName.ZH)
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
