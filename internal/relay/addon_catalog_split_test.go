package relay

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"runtime/debug"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/internal/relay/addon"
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
		for i := 0; i < 5; i++ {
			publishCatalogPlugin(t, app, fmt.Sprintf("q%02d", i), "1.0.0", i == 3)
		}
		serveSignedAddonFixture(t, app, "official", "1.0.0", loopCredentialFixture, addonFixtureOptions{name: "q05", prefix: "q05"})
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
		mcpCheck.True(t, first.Items[0].Connects != nil && !*first.Items[0].Connects)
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
		mcpCheck.True(t, plugins.Items[5].Connects != nil && *plugins.Items[5].Connects)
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
			serveSignedAddonFixture(t, app, "official", version, `,"description":{"en":"old","zh":"旧"}`, addonFixtureOptions{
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

// TestPluginDetailReadsNoPackage: looking at a plugin reads one detail file and
// no package; installing reads the package, and the two have to agree.
func TestPluginDetailReadsNoPackage(t *testing.T) {
	app, router, _ := setupMCP(t)
	web := relaytestHTTP(router, "alice")
	publish := func(name, uses string, edit func(*addon.Detail)) {
		t.Helper()
		options := addonFixtureOptions{name: name, prefix: name, protocol: "1.3", zhName: name, publish: edit,
			tools:   `{"read":{"risk":"read","label":{"en":"Read","zh":"读取"}}}`,
			servers: `{"main":{"type":"streamable-http","url":"https://notes.example/mcp"}}`,
			assets: map[string][]byte{"skills/" + name + "/SKILL.md": []byte("# " + name),
				"assets/icon.svg": []byte(`<svg xmlns="http://www.w3.org/2000/svg"><rect width="2" height="2"/></svg>`)}}
		if uses != "" {
			options.app = `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"en":"Main","zh":"主页"}}],"entry":"main","uses":["` + uses + `"]}`
			options.views = map[string][]byte{"com.lumenlan.kite/ui/main.html": []byte("<!doctype html><p>notes</p>")}
		}
		serveSignedAddonFixture(t, app, "official", "1.0.0", `,"description":{"en":"Notes","zh":"笔记"},"hosts":["notes.example"]`, options)
	}
	publish("notes", "", nil)
	publish("mute", "", func(detail *addon.Detail) { detail.Skill = "" })
	publish("greedy", "kite:kite_read_conversation", nil)
	publish("edited", "", nil)
	publish("other", "", func(detail *addon.Detail) { detail.Skill += "\nnot what the package says" })
	reads := countAddonReads(app)
	inspect := func(name string) (wire.PluginInstallPreview, string) {
		t.Helper()
		reply := web.Request(http.MethodPost, "/v1/plugins/inspect", gin.H{"name": name})
		var preview wire.PluginInstallPreview
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &preview))
		return preview, reply.Body.String()
	}
	install := func(preview wire.PluginInstallPreview, key string) string {
		return web.Request(http.MethodPost, "/v1/plugins", addonInstallInput{InspectID: preview.InspectID, PreviewHash: preview.PreviewHash,
			RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: key}).Body.String()
	}
	preview, body := inspect("notes")
	mcpCheck.Equal(t, []string{"notes.example"}, preview.Permissions.Hosts, body)
	mcpCheck.Equal(t, []string{"remote"}, preview.Permissions.RunOptions)
	mcpCheck.True(t, len(preview.Permissions.Tools) == 1 && preview.Permissions.Tools[0].Name == "notes_read", body)
	mcpCheck.Equal(t, [4]int32{0, 1, 0, 0}, reads.counts(), "directory, details, icons, packages")
	mcpCheck.Contains(t, install(preview, "notes"), `"status":"installed"`)
	mcpCheck.Equal(t, int32(1), reads.packages.Load())
	awaitNamedAddon(t, app, "user-alice", "notes")

	_, body = inspect("mute")
	mcpCheck.Contains(t, body, "plugin_package_mismatch")
	_, body = inspect("greedy")
	mcpCheck.Contains(t, body, "plugin_app_uses_forbidden")
	// A detail file changed on the way no longer matches the signed summary.
	signed := app.addons.download.Transport
	app.addons.download = &http.Client{Transport: opsTestTransport(func(req *http.Request) (*http.Response, error) {
		reply, err := signed.RoundTrip(req)
		if err == nil && strings.Contains(req.URL.Path, "/details/") {
			reply.Body = io.NopCloser(io.MultiReader(reply.Body, strings.NewReader(" ")))
		}
		return reply, err
	})}
	_, body = inspect("edited")
	mcpCheck.Contains(t, body, "plugin_package_mismatch")
	mcpCheck.Equal(t, int32(1), reads.packages.Load(), "a refused look downloaded a package")
	app.addons.download = &http.Client{Transport: signed}
	// The directory says something its package does not: looking again cannot help.
	preview, _ = inspect("other")
	mcpCheck.Contains(t, install(preview, "other"), "plugin_package_mismatch")
	_, err := app.addonInstallNamed(t.Context(), "user", "user-alice", "other")
	mcpCheck.ErrorIs(t, err, sql.ErrNoRows)

	// The directory repository's rehearsal files open as they are.
	raw, err := os.ReadFile("addon/testdata/directory-summaries.json")
	mcpCheck.NoError(t, err)
	var sample struct {
		Summaries []json.RawMessage
		Details   map[string]string
	}
	mcpCheck.NoError(t, json.Unmarshal(raw, &sample))
	// The digests the directory has registered for these releases.
	registered := map[string]string{
		"aliyun":         "3086d23a3721b2c6bef7b538cc32d7b0902a87680970b68140da07a95c4f8bb7",
		"office-preview": "65ba43c3739d6778172fed3c4221d1c32bebd53d0ec50faf9dcb84cb9cb746b1",
		"postmark":       "fda85c1dc753dd5e812848d65bd356c8facd3937690edc5b40f2fbb568c1d966",
	}
	var index addon.Index
	for _, entry := range sample.Summaries {
		var said addon.Summary
		mcpCheck.NoError(t, json.Unmarshal(entry, &said))
		var detail addon.Detail
		mcpCheck.NoError(t, json.Unmarshal([]byte(sample.Details[said.DetailSHA256]), &detail))
		manifest, err := addon.Parse([]byte(detail.Plugin), []byte(detail.MCP))
		mcpCheck.NoError(t, err)
		index.Plugins = append(index.Plugins, addon.Release{Name: said.Name, Version: said.Version, Protocol: manifest.Protocol,
			Source: "official", ManifestSHA256: registered[said.Name]})
	}
	index.SetSummaries(sample.Summaries)
	app.addons.mu.Lock()
	app.addons.catalog.index = &index
	app.addons.mu.Unlock()
	app.addons.download = &http.Client{Transport: opsTestTransport(func(req *http.Request) (*http.Response, error) {
		file, found := sample.Details[strings.TrimSuffix(path.Base(req.URL.Path), ".json")]
		if !found {
			return nil, errors.New("only detail files are published here: " + req.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(file))}, nil
	})}
	for name, shown := range map[string]string{"aliyun": "阿里云", "office-preview": "文档预览", "postmark": "Postmark"} {
		preview, body := inspect(name)
		mcpCheck.Equal(t, shown, preview.Listing.DisplayName.ZH, body)
		mcpCheck.Equal(t, []string{"machine", "cloud"}, preview.Permissions.RunOptions, name)
		mcpCheck.Len(t, preview.PreviewHash, 64)
	}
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
	// Agents get light entries: a count of tools, not the tools.
	mcpCheck.NotContains(t, string(raw), `"permissions"`)
	var listed struct{ Plugins []wire.PluginListItem }
	mcpCheck.NoError(t, json.Unmarshal(raw, &listed))
	got := make([]string, 0, len(listed.Plugins))
	for _, p := range listed.Plugins {
		got = append(got, p.Name)
		if p.Name == "plugx" {
			mcpCheck.Equal(t, 2, p.ToolCount)
		}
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

	// Showing what is installed asks the directory nothing.
	publishInstallablePlugin(t, app, "helper")
	serveSignedAddonFixture(t, app, "official", "1.0.0", "", addonFixtureOptions{name: "iconic", prefix: "iconic", tools: loopToolsFixture,
		assets: map[string][]byte{"assets/icon.svg": []byte(`<svg xmlns="http://www.w3.org/2000/svg"><rect width="3" height="3"/></svg>`)}})
	publishLoopApp(t, app, "leanapp", "1.0.0", loopDependency("helper", "1.0.0", false))
	without := false
	installed := map[string]string{}
	var icon string
	for _, name := range []string{"iconic", "leanapp"} {
		preview, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: name})
		mcpCheck.NoError(t, err)
		_, err = app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, addonInstallInput{InspectID: preview.InspectID,
			PreviewHash: preview.PreviewHash, IdempotencyKey: "own-" + name, RunOn: wire.PluginRunOn{Kind: "remote"}, WithDependencies: &without})
		mcpCheck.NoError(t, err)
		installed[name] = awaitNamedAddon(t, app, "user-alice", name).ID
		icon = cmp.Or(icon, preview.Listing.IconSHA256)
	}
	reads := countAddonReads(app)
	mcpCheck.Equal(t, http.StatusOK, web.Request(http.MethodGet, "/v1/plugins", nil).Code)
	var lean wire.PluginView
	mcpCheck.NoError(t, json.Unmarshal(web.Request(http.MethodGet, "/v1/plugins/"+installed["leanapp"], nil).Body.Bytes(), &lean))
	mcpCheck.True(t, len(lean.Dependencies) == 1 && lean.Dependencies[0].Name.ZH == "插件helper", lean.Dependencies)
	_, err = app.addons.db.Exec("DELETE FROM addon_icons WHERE sha256=?", icon)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, http.StatusNotFound, web.Request(http.MethodGet, "/v1/plugins/icons/"+icon, nil).Code)
	mcpCheck.Equal(t, [4]int32{}, reads.counts(), "directory, details, icons, packages")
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
