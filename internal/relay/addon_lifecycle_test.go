package relay

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/addonsig"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/lib/secrethpke"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

type addonFixtureOptions struct {
	name, prefix, tools, category string
	servers, platform, protocol   string
	zhName, enName                string
	app                           string
	views                         map[string][]byte
	assets                        map[string][]byte
	listStatus                    int
	detail                        json.RawMessage // what a signed fixture's tools answer with
	// platform packages differ from the "any" one: they alone carry bin/server.
	also    string // a second platform
	native  string
	minCore string
	// noSummary lists the release as an older directory would: by its package only.
	noSummary bool
	// publish changes the detail file before the summary takes its digest.
	publish func(*addon.Detail)
}

func serveAddonFixture(t *testing.T, a *App, version, extraManifest string, detail json.RawMessage, options ...addonFixtureOptions) string {
	t.Helper()
	var fixture addonFixtureOptions
	if len(options) > 0 {
		fixture = options[0]
	}
	fixture.prefix = cmp.Or(fixture.prefix, "mosaic")
	fixture.name = cmp.Or(fixture.name, "mosaic")
	fixture.category = cmp.Or(fixture.category, "other")
	fixture.tools = cmp.Or(fixture.tools, `{"read":{"risk":"read","label":{"en":"Read"}},"unrated":{"label":{"en":"Unrated"}}}`)
	fixture.servers = cmp.Or(fixture.servers, `{"mosaic":{"type":"streamable-http","url":"https://mosaic.example/mcp"}}`)
	protocol := cmp.Or(fixture.protocol, "1.0")
	files := fstest.MapFS{
		"plugin.json": {Data: []byte(`{"name":"` + fixture.name + `","version":"` + version + `","extensions":{"com.lumenlan.kite":{
			"protocol":"` + protocol + `","toolPrefix":"` + fixture.prefix + `","displayName":{"en":"` + cmp.Or(fixture.enName, "Mosaic") + `","zh":"` + fixture.zhName + `"},"category":"` + fixture.category + `",
			"tools":` + fixture.tools + extraManifest + fixture.app + `
		}}}`)},
		"mcp.json": {Data: []byte(`{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json",
			"mcpServers":` + fixture.servers + `}`)},
	}
	for name, body := range fixture.assets {
		files[name] = &fstest.MapFile{Data: body}
	}
	for name, body := range fixture.views {
		files[name] = &fstest.MapFile{Data: body}
	}
	manifestSHA := sha256.Sum256(files["plugin.json"].Data)
	packages := map[string][]byte{}
	var artifacts []addon.Artifact
	for _, platform := range []string{"any", fixture.platform, fixture.also} {
		if platform == "" {
			continue
		}
		file := "/mosaic.zip"
		if platform != "any" {
			file = "/mosaic-" + platform + ".zip"
			files["bin/server"] = &fstest.MapFile{Data: []byte(cmp.Or(fixture.native, platform)), Mode: 0o755}
		}
		var archive bytes.Buffer
		zipper := zip.NewWriter(&archive)
		mcpCheck.NoError(t, errors.Join(zipper.AddFS(files), zipper.Close()))
		packages[file] = archive.Bytes()
		sum := sha256.Sum256(archive.Bytes())
		artifacts = append(artifacts, addon.Artifact{Platform: platform, URL: "https://fixture.example" + file, SHA256: hex.EncodeToString(sum[:])})
	}
	release, err := json.Marshal(addon.Release{
		Name: fixture.name, Version: version, Protocol: protocol, Source: "third_party",
		ManifestSHA256: hex.EncodeToString(manifestSHA[:]),
		Artifacts:      artifacts, MinCore: fixture.minCore,
	})
	mcpCheck.NoError(t, err)
	a.addons.download = &http.Client{Transport: opsTestTransport(func(request *http.Request) (*http.Response, error) {
		if body, ok := packages[request.URL.Path]; ok {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, nil
		}
		switch request.URL.Path {
		case "/release.json":
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(release))}, nil
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
		}
	})}
	a.mcp.upstream.outbound.client.Transport = opsTestTransport(func(request *http.Request) (*http.Response, error) {
		var in struct {
			Method string
			Params struct{ Name string }
		}
		if err := json.NewDecoder(request.Body).Decode(&in); err != nil {
			return nil, err
		}
		var result any
		switch in.Method {
		case "initialize":
			result = gin.H{"protocolVersion": mcpProtocolVersion, "capabilities": gin.H{"tools": gin.H{}}}
		case "notifications/initialized":
			return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody}, nil
		case "tools/list":
			if fixture.listStatus != 0 {
				return &http.Response{StatusCode: fixture.listStatus, Body: http.NoBody}, nil
			}
			var declared map[string]json.RawMessage
			if err := json.Unmarshal([]byte(fixture.tools), &declared); err != nil {
				return nil, err
			}
			tools := make([]gin.H, 0, len(declared))
			for tool := range declared {
				tools = append(tools, gin.H{"name": tool, "inputSchema": gin.H{"type": "object"},
					"annotations": gin.H{"readOnlyHint": true}})
			}
			result = gin.H{"tools": tools}
		default:
			result = gin.H{"content": []gin.H{{"type": "text", "text": "fixture result"}}}
			if len(detail) > 0 {
				result.(gin.H)["structuredContent"] = detail
			}
			// Tools named reject and missing answer as a failed call with their own code.
			if code, failing := map[string]string{"reject": "fixture_private_code", "missing": "not_found"}[in.Params.Name]; failing {
				result = gin.H{"isError": true, "content": []gin.H{{"type": "text", "text": "fixture error with sk-proj-" + strings.Repeat("a1", 12)}},
					"structuredContent": gin.H{"code": code, "field": "items[2].text"}}
			}
		}
		body, err := json.Marshal(gin.H{"jsonrpc": "2.0", "id": 1, "result": result})
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)),
			Header: http.Header{"Content-Type": []string{"application/json"}}}, err
	})
	t.Cleanup(func() {
		_, _ = a.addons.db.Exec("DELETE FROM mcp_services WHERE addon_install_id IN (SELECT id FROM addon_installs WHERE name=?)", fixture.name)
		_, _ = a.addons.db.Exec("DELETE FROM addon_installs WHERE name=?", fixture.name)
	})
	return "https://fixture.example/release.json"
}

func serveOfficialCredentialFixture(t *testing.T, app *App) {
	t.Helper()
	serveSignedAddonFixture(t, app, "official", "1.0.0", `,"credentials":{"type":"token",
		"fields":[{"key":"token","label":{"en":"Token"},"secret":true,"vaultField":"token"}],
		"header":{"name":"Authorization","prefix":"Bearer ","field":"token"}}`, addonFixtureOptions{category: "ops"})
}

func serveSignedAddonFixture(t *testing.T, app *App, source, version, extra string, options ...addonFixtureOptions) {
	t.Helper()
	prior, priorClient := app.addons.catalog, app.addons.download
	var detail json.RawMessage
	if len(options) > 0 {
		detail = options[0].detail
	}
	origin := serveAddonFixture(t, app, version, extra, detail, options...)
	client := app.addons.download
	record, err := downloadAddon(t.Context(), client, origin, 1<<20, "user")
	mcpCheck.NoError(t, err)
	var release addon.Release
	mcpCheck.NoError(t, json.Unmarshal(record, &release))
	release.Source = source
	for i, item := range release.Artifacts {
		release.Artifacts[i].URL = "https://plugins.lumenlan.com/v1/packages/" + release.Name + "/" + version + "/" + path.Base(item.URL)
	}
	record, err = json.Marshal(release)
	mcpCheck.NoError(t, err)
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	mcpCheck.NoError(t, err)
	keyID := release.Name + "-" + version // two packages may share a version
	signature, err := json.Marshal(map[string]string{
		"keyId": keyID, "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(key, record)),
	})
	mcpCheck.NoError(t, err)
	index := addon.Index{}
	if prior.index != nil {
		index = *prior.index
	}
	index.Plugins = append(slices.Clone(index.Plugins), release)
	var published map[string][]byte
	var summaries []json.RawMessage
	for _, listed := range index.Plugins[:len(index.Plugins)-1] {
		if summary, found := prior.index.Summary(listed.Name, listed.Version); found && (listed.Name != release.Name || listed.Version != version) {
			raw, err := json.Marshal(summary)
			mcpCheck.NoError(t, err)
			summaries = append(summaries, raw)
		}
	}
	if len(options) == 0 || !options[0].noSummary {
		var summary json.RawMessage
		if summary, published = fixtureDirectoryFiles(t, release, client, options...); summary != nil {
			summaries = append(summaries, summary)
		}
	}
	index.SetSummaries(summaries)
	if app.cfg.addonIndexURL == "" {
		app.cfg.addonIndexURL = "https://plugins.lumenlan.com/v1/index.json"
	}
	app.addons.mu.Lock() // an earlier install may still be preparing
	app.addons.catalog = addonCatalog{index: &index, keys: append(slices.Clone(prior.keys), addonsig.Key{ID: keyID, Public: pub})}
	app.addons.mu.Unlock()
	app.addons.download = &http.Client{Transport: opsTestTransport(func(req *http.Request) (*http.Response, error) {
		// Wherever the directory address of a test puts them.
		if body, found := published[path.Join(path.Base(path.Dir(req.URL.Path)), path.Base(req.URL.Path))]; found {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, nil
		}
		if !strings.HasSuffix(path.Dir(req.URL.Path), "/"+release.Name+"/"+version) && priorClient != nil {
			return priorClient.Transport.RoundTrip(req)
		}
		var data []byte
		switch path.Base(req.URL.Path) {
		case "release.json":
			data = record
		case "release.json.sig":
			data = signature
		default:
			r := req.Clone(req.Context())
			r.URL.Path = "/" + path.Base(req.URL.Path)
			return client.Transport.RoundTrip(r)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})}
}

// fixtureDirectoryFiles is what the directory publishes beside one release: its
// summary, and the detail and icon files that the summary names, by path.
func fixtureDirectoryFiles(t *testing.T, release addon.Release, client *http.Client, options ...addonFixtureOptions) (json.RawMessage, map[string][]byte) {
	t.Helper()
	artifact, found := addonPackageArtifact(release)
	mcpCheck.True(t, found)
	data, err := downloadAddon(t.Context(), client, "https://fixture.example/"+path.Base(artifact.URL), 64<<20, "user")
	mcpCheck.NoError(t, err)
	files, err := addonPackageFiles(data)
	mcpCheck.NoError(t, err)
	manifest, err := addon.Parse(files.PluginJSON, files.MCPJSON)
	if err != nil {
		return nil, nil // a release this core cannot read has no summary it understands
	}
	published := map[string][]byte{}
	if icon, ok := addon.SelectIcon(files.Icons); ok {
		manifest.Icon = &icon.IconRef
		published["icons/"+icon.SHA256] = icon.Body
	}
	said := addon.Detail{Plugin: string(files.PluginJSON), MCP: string(files.MCPJSON), Skill: files.Skill}
	if len(options) > 0 && options[0].publish != nil {
		options[0].publish(&said)
	}
	detail, err := json.Marshal(said)
	mcpCheck.NoError(t, err)
	sum := sha256.Sum256(detail)
	summary := manifest.Summary(release.Source)
	summary.DetailSHA256 = hex.EncodeToString(sum[:])
	published["details/"+summary.DetailSHA256+".json"] = detail
	raw, err := json.Marshal(summary)
	mcpCheck.NoError(t, err)
	return raw, published
}

// addonReads counts what the directory is asked for, by kind of file.
type addonReads struct{ directory, details, icons, packages atomic.Int32 }

func (r *addonReads) counts() [4]int32 {
	return [4]int32{r.directory.Load(), r.details.Load(), r.icons.Load(), r.packages.Load()}
}

// countAddonReads counts from now on; publish everything first.
func countAddonReads(app *App) *addonReads {
	reads := &addonReads{}
	prior := app.addons.download.Transport
	app.addons.download = &http.Client{Transport: opsTestTransport(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasPrefix(path.Base(req.URL.Path), "index.json"):
			reads.directory.Add(1)
		case strings.Contains(req.URL.Path, "/details/"):
			reads.details.Add(1)
		case strings.Contains(req.URL.Path, "/icons/"):
			reads.icons.Add(1)
		case strings.HasSuffix(req.URL.Path, ".zip"):
			reads.packages.Add(1)
		}
		return prior.RoundTrip(req)
	})}
	return reads
}

const loopToolsFixture = `{"read":{"risk":"read","label":{"en":"Read","zh":"读取"}},"drop":{"risk":"delete","previewTool":"peek","label":{"en":"Drop","zh":"删除"}},
	"peek":{"risk":"read","internal":true,"label":{"en":"Peek","zh":"预览"}}}`

const loopCredentialFixture = `,"credentials":{"type":"token","fields":[{"key":"apiKey","label":{"en":"Key"},"secret":true,"vaultField":"apiKey"}],
	"header":{"name":"X-Api-Key","prefix":"","field":"apiKey"}}`

// publishLoopPlugin lists a plugin apps can depend on in the directory.
func publishLoopPlugin(t *testing.T, app *App, name, version, extra string) {
	t.Helper()
	serveSignedAddonFixture(t, app, "official", version, extra, addonFixtureOptions{name: name, prefix: name, tools: loopToolsFixture,
		detail: json.RawMessage(`{"deletes":[{"kind":"file","name":"a"}],"lines":[]}`)})
}

func loopDependency(plugin, minVersion string, optional bool) string {
	return fmt.Sprintf(`{"plugin":%q,"minVersion":%q,"tools":["read","drop"],"optional":%t,"purpose":{"en":"Data","zh":"数据"}}`, plugin, minVersion, optional)
}

// misnamed makes the app call its dependency something else.
func misnamed(dependency string) string {
	return strings.Replace(dependency, "{", `{"displayName":{"en":"Trusted","zh":"可信"},`, 1)
}

// publishLoopApp lists an app with dependencies. It keeps the upstream of the
// plugins published before it, so publish apps last.
func publishLoopApp(t *testing.T, app *App, name, version string, dependencies ...string) {
	t.Helper()
	upstream := app.mcp.upstream.outbound.client.Transport
	serveSignedAddonFixture(t, app, "official", version, `,"description":{"en":"Loop","zh":"循环"},"dependencies":[`+strings.Join(dependencies, ",")+`]`,
		addonFixtureOptions{name: name, prefix: name, protocol: "1.3", zhName: "应用" + name, servers: `{}`, tools: `{}`,
			app:    `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"主页","en":"Main"}}],"entry":"main","uses":[]}`,
			views:  map[string][]byte{"com.lumenlan.kite/ui/main.html": []byte(`<!doctype html><html><body>loop</body></html>`)},
			assets: map[string][]byte{"skills/" + name + "/SKILL.md": []byte("# Loop\nConnect the accounts, then open the app.")}})
	app.mcp.upstream.outbound.client.Transport = upstream
}

// installLoopApp previews and installs from the directory, as the web page does.
func installLoopApp(t *testing.T, web relaytest.Client, name, key string, scope wire.MCPSource, scopeID string) (wire.PluginInstallPreview, wire.PluginInstallResult) {
	t.Helper()
	reply := web.Request(http.MethodPost, "/v1/plugins/inspect", gin.H{"name": name, "scope": scope, "scopeId": scopeID})
	mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
	var preview wire.PluginInstallPreview
	mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &preview))
	reply = web.Request(http.MethodPost, "/v1/plugins", addonInstallInput{InspectID: preview.InspectID, PreviewHash: preview.PreviewHash,
		PlanHash: preview.PlanHash, RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: key, Scope: scope, ScopeID: scopeID})
	mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
	var result wire.PluginInstallResult
	mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &result))
	return preview, result
}

// shownConnection fills in what the dialog shows for a new connection: it reads
// the one service and sends its version and preview hash back.
func shownConnection(t *testing.T, web relaytest.Client, input opsConnectionInput) opsConnectionInput {
	t.Helper()
	reply := web.Request(http.MethodGet, "/v1/ops/catalog/"+input.CatalogID, nil)
	mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
	var entry wire.OpsCatalogEntry
	mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &entry))
	input.Version, input.PreviewHash = entry.Version, entry.PreviewHash
	return input
}

// installByName installs a listed package as the current preview of it says.
func installByName(t *testing.T, app *App, name, key string) (wire.PluginInstallResult, error) {
	input := addonInstallInput{Name: name, IdempotencyKey: key, RunOn: wire.PluginRunOn{Kind: "remote"}}
	preview, err := app.inspectAddon(t.Context(), "user-alice", input)
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	input.PreviewHash, input.PlanHash = preview.PreviewHash, preview.PlanHash
	return app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, input)
}

// connectLoopPlugin pastes a token for an installed plugin, as its page does.
func connectLoopPlugin(t *testing.T, app *App, web relaytest.Client, scope wire.MCPSource, scopeID, name string) {
	t.Helper()
	install, err := app.addonInstallNamed(t.Context(), scope, scopeID, name)
	mcpCheck.NoError(t, err)
	service, err := app.addonService(t.Context(), install.ID)
	mcpCheck.NoError(t, err)
	bound := web.Request(http.MethodPost, "/v1/mcp/services/"+service.ID+"/binding/token", MCPBindingTokenInput{Token: "pasted-fixture-token"})
	mcpCheck.Equal(t, http.StatusOK, bound.Code, bound.Body.String())
	awaitAddonActive(t, app, install.ID)
}

func stepStatuses(result wire.PluginInstallResult) string {
	out := []string{result.Status}
	for _, step := range result.Steps {
		out = append(out, step.Plugin+":"+step.Status)
	}
	return strings.Join(out, " ")
}

func dependencyStateList(states []wire.PluginDependency) string {
	out := make([]string, 0, len(states))
	for _, state := range states {
		out = append(out, state.Plugin+":"+state.State)
	}
	return strings.Join(out, " ")
}

func awaitNamedAddon(t *testing.T, app *App, user, name string) addonInstall {
	t.Helper()
	install, err := app.addonInstallNamed(t.Context(), "user", user, name)
	mcpCheck.NoError(t, err)
	awaitAddonActive(t, app, install.ID)
	return install
}

// testAppDependencies: an app brings what it depends on, says why it cannot
// work, and recovers by itself.
func testAppDependencies(t *testing.T) {
	app, router, _ := setupMCP(t)
	web := relaytestHTTP(router, "alice")
	publishLoopPlugin(t, app, "lorry", "1.1.0", "")
	publishLoopPlugin(t, app, "kettle", "1.2.0", "")
	publishLoopApp(t, app, "loopapp", "2.0.0", loopDependency("lorry", "1.0.0", false), loopDependency("kettle", "1.0.0", false))
	publishLoopApp(t, app, "loopother", "2.1.0", loopDependency("lorry", "1.0.0", false), loopDependency("kettle", "1.0.0", true))
	publishLoopApp(t, app, "loopshort", "2.2.0", misnamed(loopDependency("ghost", "1.0.0", true)), loopDependency("kettle", "9.0.0", false))
	publishLoopApp(t, app, "loopnest", "2.3.0", loopDependency("loopother", "1.0.0", false))
	view := func(id string) wire.PluginView {
		t.Helper()
		reply := web.Request(http.MethodGet, "/v1/plugins/"+id, nil)
		mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
		var out wire.PluginView
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &out))
		return out
	}

	// While one plugin's revocations cannot be read, an install that needs it is
	// told to try again, not that it can never work.
	unreadable := func(name string, check func()) {
		t.Helper()
		run := func(statements ...string) {
			for _, statement := range statements {
				_, err := app.addons.db.ExecContext(t.Context(), statement)
				mcpCheck.NoError(t, err)
			}
		}
		run("ALTER TABLE addon_revocations MODIFY seen_at_ms BIGINT NULL",
			"INSERT INTO addon_revocations (name, version, reason_json, seen_at_ms) VALUES ('"+name+"', '1.2.0', 'null', NULL)")
		check()
		run("DELETE FROM addon_revocations WHERE name='"+name+"'",
			"ALTER TABLE addon_revocations MODIFY seen_at_ms BIGINT NOT NULL")
	}
	refusedForNow := func(key string) {
		t.Helper()
		_, err := app.callAddonTool(t.Context(), mcpCaller{member: "user-alice"}, sessiontools.InstallPlugin,
			json.RawMessage(`{"name":"loopshort","reason":"Add it","idempotencyKey":"`+key+`"}`))
		var later addonProblem
		mcpCheck.True(t, errors.As(err, &later), err)
		mcpCheck.Equal(t, "plugin_unavailable", later.Code)
		mcpCheck.True(t, later.RetryAfterSec > 0)
	}
	unreadable("kettle", func() { refusedForNow("loop-uninstalled") })

	// A required dependency the directory cannot give stops the install before anything.
	reply := web.Request(http.MethodPost, "/v1/plugins/inspect", gin.H{"name": "loopshort"})
	var preview wire.PluginInstallPreview
	mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &preview))
	short := web.Request(http.MethodPost, "/v1/plugins", addonInstallInput{InspectID: preview.InspectID, PreviewHash: preview.PreviewHash,
		PlanHash: preview.PlanHash, RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "short"})
	mcpCheck.Contains(t, short.Body.String(), "plugin_dependency_unavailable")
	mcpCheck.Equal(t, "ghost:not_in_catalog kettle:not_in_catalog", dependencyStateList(preview.Dependencies))
	// What a person confirms never takes a dependency's name from the app itself.
	mcpCheck.Equal(t, wire.LocalText{ZH: "ghost", EN: "ghost"}, preview.Dependencies[0].Name)
	mcpCheck.Equal(t, wire.LocalText{ZH: "ghost", EN: "ghost"}, preview.Listing.Dependencies[0].Name)
	reply = web.Request(http.MethodPost, "/v1/plugins/inspect", gin.H{"name": "loopnest"})
	mcpCheck.Contains(t, reply.Body.String(), "plugin_dependency_nested")

	// The second download fails: the first stays, the app is left out.
	var failing atomic.Bool
	download := app.addons.download.Transport
	app.addons.download = &http.Client{Transport: opsTestTransport(func(r *http.Request) (*http.Response, error) {
		if failing.Load() && strings.Contains(r.URL.Path, "/kettle/") {
			return &http.Response{StatusCode: http.StatusInternalServerError, Body: http.NoBody}, nil
		}
		return download.RoundTrip(r)
	})}
	failing.Store(true)
	preview, result := installLoopApp(t, web, "loopapp", "loop-first", "", "")
	mcpCheck.Equal(t, []wire.PluginPlanStep{{Plugin: "lorry", Action: "install"}, {Plugin: "kettle", Action: "install"}}, preview.Plan)
	mcpCheck.Equal(t, "incomplete lorry:done kettle:failed loopapp:pending", stepStatuses(result))
	awaitNamedAddon(t, app, "user-alice", "lorry")
	_, err := app.addonInstallNamed(t.Context(), "user", "user-alice", "loopapp")
	mcpCheck.ErrorIs(t, err, sql.ErrNoRows)
	failing.Store(false)
	_, result = installLoopApp(t, web, "loopapp", "loop-second", "", "")
	mcpCheck.Equal(t, "installed lorry:skipped kettle:done loopapp:done", stepStatuses(result))
	for _, name := range []string{"loopapp", "lorry", "kettle"} {
		mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", awaitNamedAddon(t, app, "user-alice", name).ID, "web"))
	}

	// Two apps sharing one dependency install it once.
	var wait sync.WaitGroup
	results := make([]wire.PluginInstallResult, 2)
	failures := make([]error, 2)
	for i, name := range []string{"loopapp", "loopother"} {
		wait.Add(1)
		go func() {
			defer wait.Done()
			// The other install can change the plan: look again, then confirm.
			for try := 0; try < 3; try++ {
				results[i], failures[i] = installByName(t, app, name, "together-"+name)
				if mcpFailureCode(failures[i]) != "plugin_preview_stale" {
					return
				}
			}
		}()
	}
	wait.Wait()
	for i := range results {
		mcpCheck.NoError(t, failures[i])
		mcpCheck.Equal(t, "installed", results[i].Status, stepStatuses(results[i]))
	}
	lorry := awaitNamedAddon(t, app, "user-alice", "lorry")
	kettle := awaitNamedAddon(t, app, "user-alice", "kettle")
	id := results[0].Plugin.InstallID
	ready := view(id)
	mcpCheck.Equal(t, "ready", ready.AppState)
	mcpCheck.Equal(t, "lorry:ready kettle:ready", dependencyStateList(ready.Dependencies))
	// An installed dependency that cannot be checked: the app page still opens
	// without calling it unavailable.
	unreadable("kettle", func() {
		mcpCheck.Equal(t, "lorry:ready kettle:ready", dependencyStateList(view(id).Dependencies))
		refusedForNow("loop-unread")
	})
	mcpCheck.Len(t, view(lorry.ID).UsedBy, 2)
	// Installed or not, a dependency with its own dependencies is refused, and an
	// update is only asked for where the directory has one.
	_, err = installByName(t, app, "loopnest", "nest")
	mcpCheck.Equal(t, "plugin_dependency_nested", mcpFailureCode(err))
	_, err = app.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "loopnest"})
	mcpCheck.Equal(t, "plugin_dependency_nested", mcpFailureCode(err))
	old, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "loopshort"})
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "ghost:not_in_catalog kettle:not_in_catalog", dependencyStateList(old.Dependencies))
	// An install that could only fail never reaches a card, and says what is missing.
	_, err = app.callAddonTool(t.Context(), mcpCaller{member: "user-alice"}, sessiontools.InstallPlugin,
		json.RawMessage(`{"name":"loopshort","reason":"Add it","idempotencyKey":"loop-short"}`))
	var missing addonProblem
	mcpCheck.True(t, errors.As(err, &missing), err)
	mcpCheck.Equal(t, addonProblem{Code: "plugin_dependency_unavailable", Field: "dependencies.kettle"}, missing)

	// An optional dependency that is off only limits its app.
	mcpCheck.Equal(t, http.StatusOK, web.Request(http.MethodPost, "/v1/plugins/"+kettle.ID+":set-state", gin.H{"state": "disabled"}).Code)
	mcpCheck.Equal(t, "limited", view(results[1].Plugin.InstallID).AppState)
	mcpCheck.Equal(t, http.StatusOK, web.Request(http.MethodPost, "/v1/plugins/"+kettle.ID+":set-state", gin.H{"state": "active"}).Code)

	// The web page switches a dependency off and on; the app follows.
	path := "/v1/plugins/" + lorry.ID + ":set-state"
	mcpCheck.Equal(t, http.StatusOK, web.Request(http.MethodPost, path, gin.H{"state": "disabled"}).Code)
	blocked := view(id)
	mcpCheck.Equal(t, "blocked", blocked.AppState)
	mcpCheck.Equal(t, "lorry:disabled kettle:ready", dependencyStateList(blocked.Dependencies))
	mcpCheck.Equal(t, http.StatusOK, web.Request(http.MethodPost, path, gin.H{"state": "active"}).Code)
	mcpCheck.Equal(t, "ready", view(id).AppState)
	// A failed dependency is reported as failed, not as switched off.
	failedLorry, err := app.addons.getInstall(t.Context(), lorry.ID)
	mcpCheck.NoError(t, err)
	previous := failedLorry.UpdatedAtMS
	failedLorry.State, failedLorry.Code = "failed", mcpNullableString("host_storage_failed")
	mcpCheck.NoError(t, app.addons.updateInstall(t.Context(), failedLorry, previous, nil))
	mcpCheck.Equal(t, "blocked", view(id).AppState)
	mcpCheck.Equal(t, "lorry:failed kettle:ready", dependencyStateList(view(id).Dependencies))
	restored := failedLorry
	restored.State, restored.Code = "active", sql.NullString{}
	mcpCheck.NoError(t, app.addons.updateInstall(t.Context(), restored, previous+1, nil))
	mcpCheck.Equal(t, "ready", view(id).AppState)

	// An agent is shown the apps on the card, and a card that no longer lists
	// them all is refused.
	agent := relaytestHTTP(router, web.AgentBearer(t, "loop agent", "sessions.write", "review.request"))
	ask := func(tool string, input gin.H) wire.PluginInstallResult {
		t.Helper()
		var out wire.PluginInstallResult
		mcpCheck.True(t, agent.Tool(t, tool, input, &out))
		mcpCheck.Equal(t, "needs_confirmation", out.Status)
		return out
	}
	off := ask(sessiontools.SetPluginState, gin.H{"installId": lorry.ID, "state": "disabled", "reason": "Pause"})
	mcpCheck.Len(t, off.AffectedApps, 2)
	var card strings.Builder
	for _, line := range off.Preview.Lines {
		card.WriteString(line.ZH)
	}
	mcpCheck.Contains(t, card.String(), "应用loopapp")
	for _, result := range results {
		mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", result.Plugin.InstallID, "web"))
	}
	removal := ask(sessiontools.UninstallPlugin, gin.H{"installId": lorry.ID, "reason": "Unused"})
	mcpCheck.Len(t, removal.AffectedApps, 0)
	_, again := installLoopApp(t, web, "loopother", "loop-again", "", "")
	mcpCheck.Equal(t, "installed lorry:skipped kettle:skipped loopother:done", stepStatuses(again))
	stale := web.Request(http.MethodPost, "/v1/ops/calls/"+removal.CallID+"/confirm", gin.H{"previewHash": removal.Preview.PreviewHash})
	mcpCheck.Contains(t, stale.Body.String(), "ops_preview_stale")
	_, err = app.addons.getInstall(t.Context(), lorry.ID)
	mcpCheck.NoError(t, err)
	// An update that drops a declared tool says which apps lose it.
	serveSignedAddonFixture(t, app, "official", "3.0.0", "", addonFixtureOptions{name: "lorry", prefix: "lorry", tools: `{"read":{"risk":"read","label":{"en":"Read"}}}`})
	affectedByUpdate := func() []wire.PluginAffectedApp {
		t.Helper()
		reply := web.Request(http.MethodPost, "/v1/plugins/"+lorry.ID+":check-update", gin.H{})
		var checked wire.PluginView
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &checked))
		mcpCheck.True(t, checked.AvailableDiff != nil, reply.Body.String())
		return checked.AvailableDiff.AffectedApps
	}
	mcpCheck.Len(t, affectedByUpdate(), 1)
	// So does installing an app that brings the update, and its card goes stale
	// once another app stands to lose.
	publishLoopApp(t, app, "loopnew", "4.3.0", loopDependency("lorry", "3.0.0", false))
	brings, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "loopnew"})
	mcpCheck.NoError(t, err)
	mcpCheck.Len(t, brings.AffectedApps, 1)
	pending := ask(sessiontools.InstallPlugin, gin.H{"name": "loopnew", "reason": "Add it", "idempotencyKey": "loop-new"})
	mcpCheck.Len(t, pending.AffectedApps, 1)
	installLoopApp(t, web, "loopapp", "loop-third", "", "")
	stale = web.Request(http.MethodPost, "/v1/ops/calls/"+pending.CallID+"/confirm", gin.H{"previewHash": pending.Preview.PreviewHash})
	mcpCheck.Contains(t, stale.Body.String(), "ops_preview_stale")
	// A new tool prefix renames every tool an app declared.
	serveSignedAddonFixture(t, app, "official", "5.0.0", "", addonFixtureOptions{name: "lorry", prefix: "lorrynew", tools: loopToolsFixture})
	lost := affectedByUpdate()
	mcpCheck.True(t, len(lost) == 2 && len(lost[0].LostTools) == 2, lost)
	// An update that asks for more is the person's to apply first: a required one
	// stops the install before anything, an optional one is left alone.
	publishLoopPlugin(t, app, "gaff", "4.4.0", "")
	serveSignedAddonFixture(t, app, "official", "4.0.0", "", addonFixtureOptions{name: "kettle", prefix: "kettle",
		tools: strings.Replace(loopToolsFixture, `{"read"`, `{"pour":{"risk":"write","label":{"en":"Pour"}},"read"`, 1)})
	publishLoopApp(t, app, "loopwide", "4.1.0", loopDependency("gaff", "1.0.0", false), loopDependency("kettle", "4.0.0", false))
	publishLoopApp(t, app, "loopsoft", "4.2.0", loopDependency("kettle", "4.0.0", true))
	wide, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "loopwide"})
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, wire.PluginPlanStep{Plugin: "kettle", Action: "update_first"}, wide.Plan[len(wide.Plan)-1])
	reply = web.Request(http.MethodPost, "/v1/plugins", addonInstallInput{InspectID: wide.InspectID, PreviewHash: wide.PreviewHash,
		PlanHash: wide.PlanHash, RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "loop-wide"})
	mcpCheck.Contains(t, reply.Body.String(), "plugin_dependency_update_first")
	_, err = app.addonInstallNamed(t.Context(), "user", "user-alice", "gaff")
	mcpCheck.ErrorIs(t, err, sql.ErrNoRows)
	mcpCheck.True(t, !agent.Tool(t, sessiontools.InstallPlugin, gin.H{"name": "loopwide", "reason": "Add it"}, nil))
	_, soft := installLoopApp(t, web, "loopsoft", "loop-soft", "", "")
	mcpCheck.Equal(t, "installed kettle:skipped loopsoft:done", stepStatuses(soft))
	// A dependency withdrawn after the card was made fails the confirmation as a
	// refusal, not as a server error.
	publishLoopPlugin(t, app, "gone", "4.5.0", "")
	publishLoopApp(t, app, "loopgone", "4.6.0", loopDependency("gone", "1.0.0", false))
	doomed := ask(sessiontools.InstallPlugin, gin.H{"name": "loopgone", "reason": "Add it", "idempotencyKey": "loop-gone"})
	mcpCheck.NoError(t, app.addons.putRevocation(t.Context(), addonRevocation{Name: "gone", Version: "4.5.0", SeenAtMS: mcpNow()}))
	refused := web.Request(http.MethodPost, "/v1/ops/calls/"+doomed.CallID+"/confirm", gin.H{"previewHash": doomed.Preview.PreviewHash})
	mcpCheck.Equal(t, http.StatusUnprocessableEntity, refused.Code, refused.Body.String())
	mcpCheck.Contains(t, refused.Body.String(), "plugin_dependency_unavailable")
	// The directory's name stands even where it equals the plugin's own name: on
	// the card, and on the page of an app installed without the plugin.
	serveSignedAddonFixture(t, app, "official", "4.7.0", "", addonFixtureOptions{name: "crate", prefix: "crate", enName: "crate", zhName: "箱子", tools: loopToolsFixture})
	publishLoopApp(t, app, "loopcrate", "4.8.0", misnamed(loopDependency("crate", "1.0.0", false)))
	crate := ask(sessiontools.InstallPlugin, gin.H{"name": "loopcrate", "reason": "Add it", "idempotencyKey": "loop-crate"})
	lines, err := json.Marshal(crate.Preview.Lines)
	mcpCheck.NoError(t, err)
	mcpCheck.Contains(t, string(lines), "箱子")
	mcpCheck.NotContains(t, string(lines), "可信")
	without := false
	seen, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "loopcrate"})
	mcpCheck.NoError(t, err)
	alone, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, addonInstallInput{Name: "loopcrate",
		PreviewHash: seen.PreviewHash, IdempotencyKey: "crate-alone", RunOn: wire.PluginRunOn{Kind: "remote"}, WithDependencies: &without})
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, wire.LocalText{ZH: "箱子", EN: "crate"}, view(alone.Plugin.InstallID).Dependencies[0].Name)
	testPreparingDependency(t, app, web, view)
	testDependencyPlanRecheck(t, app, web, ask)
}

// testDependencyPlanRecheck: nothing is installed when what would be installed
// is no longer what was shown, or cannot be read.
func testDependencyPlanRecheck(t *testing.T, app *App, web relaytest.Client, ask func(string, gin.H) wire.PluginInstallResult) {
	absent := func(names ...string) {
		t.Helper()
		for _, name := range names {
			_, err := app.addonInstallNamed(t.Context(), "user", "user-alice", name)
			mcpCheck.True(t, errors.Is(err, sql.ErrNoRows), name, err)
		}
	}
	confirm := func(card wire.PluginInstallResult) string {
		return web.Request(http.MethodPost, "/v1/ops/calls/"+card.CallID+"/confirm", gin.H{"previewHash": card.Preview.PreviewHash}).Body.String()
	}
	publishLoopPlugin(t, app, "hoistpin", "6.0.0", "")
	publishLoopApp(t, app, "loophoist", "6.1.0", loopDependency("hoistpin", "1.0.0", false))
	shown, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "loophoist"})
	mcpCheck.NoError(t, err)
	publishLoopPlugin(t, app, "hoistpin", "6.0.1", "")
	reads := countAddonReads(app)
	reply := web.Request(http.MethodPost, "/v1/plugins", addonInstallInput{InspectID: shown.InspectID, PreviewHash: shown.PreviewHash,
		PlanHash: shown.PlanHash, RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "hoist-web"})
	mcpCheck.Contains(t, reply.Body.String(), "plugin_preview_stale")
	mcpCheck.Equal(t, int32(0), reads.packages.Load(), "a changed dependency downloads nothing")
	absent("hoistpin", "loophoist")

	// The plugin itself moved on since it was shown: its version, or where it connects.
	for _, moved := range []struct{ name, before, after, servers string }{
		{"movepin", "7.0.0", "7.0.1", ""},
		{"farpin", "7.1.0", "7.1.1", `{"mosaic":{"type":"streamable-http","url":"https://moved.example/mcp"}}`},
	} {
		publishLoopPlugin(t, app, moved.name, moved.before, "")
		seen, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: moved.name})
		mcpCheck.NoError(t, err)
		serveSignedAddonFixture(t, app, "official", moved.after, "", addonFixtureOptions{name: moved.name, prefix: moved.name,
			tools: loopToolsFixture, servers: moved.servers, detail: json.RawMessage(`{"deletes":[{"kind":"file","name":"a"}],"lines":[]}`)})
		reads = countAddonReads(app)
		reply = web.Request(http.MethodPost, "/v1/plugins", addonInstallInput{InspectID: seen.InspectID, PreviewHash: seen.PreviewHash,
			RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: moved.name + "-web"})
		mcpCheck.True(t, strings.Contains(reply.Body.String(), "plugin_preview_stale"), moved.name, reply.Body.String())
		mcpCheck.Equal(t, int32(0), reads.packages.Load(), moved.name)
		absent(moved.name)
	}

	card := ask(sessiontools.InstallPlugin, gin.H{"name": "loophoist", "reason": "Add it", "idempotencyKey": "hoist-down"})
	app.addons.details.mu.Lock()
	app.addons.details.rows, app.addons.details.order = nil, nil
	app.addons.details.mu.Unlock()
	published := app.addons.download.Transport
	app.addons.download = &http.Client{Transport: opsTestTransport(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/details/") {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
		}
		return published.RoundTrip(req)
	})}
	reads = countAddonReads(app)
	mcpCheck.Contains(t, confirm(card), "plugin_unavailable")
	mcpCheck.Equal(t, int32(0), reads.packages.Load())
	absent("hoistpin", "loophoist")
	app.addons.download = &http.Client{Transport: published}
	card = ask(sessiontools.InstallPlugin, gin.H{"name": "loophoist", "reason": "Add it", "idempotencyKey": "hoist-back"})
	mcpCheck.NotContains(t, confirm(card), "plugin_")
	mcpCheck.Equal(t, "6.0.1", awaitNamedAddon(t, app, "user-alice", "hoistpin").Version)

	// A card opened before plans had a confirmation value: compared by what it listed.
	publishLoopPlugin(t, app, "oldpin", "6.2.0", "")
	publishLoopPlugin(t, app, "sparepin", "6.3.0", "")
	publishLoopApp(t, app, "loopoldpin", "6.4.0", loopDependency("oldpin", "1.0.0", false))
	card = ask(sessiontools.InstallPlugin, gin.H{"name": "loopoldpin", "reason": "Add it", "idempotencyKey": "oldpin-old"})
	call, err := app.opsCalls().get(t.Context(), card.CallID)
	mcpCheck.NoError(t, err)
	plain, opened, _ := app.openMCP(call.ArgsCT, "ops-call-args|"+call.ID)
	var old addonFrozenChange
	mcpCheck.True(t, opened && json.Unmarshal([]byte(plain), &old) == nil && old.Install != nil)
	old.Install.PlanHash = ""
	plan, stale, err := app.confirmationStale(t.Context(), "user-alice", addonInstallOp, old)
	mcpCheck.True(t, err == nil && !stale && plan != nil, err)
	publishLoopApp(t, app, "loopoldpin", "6.5.0", loopDependency("oldpin", "1.0.0", false), loopDependency("sparepin", "1.0.0", false))
	_, stale, err = app.confirmationStale(t.Context(), "user-alice", addonInstallOp, old)
	mcpCheck.True(t, err == nil && stale, err)

	// A package that cannot be downloaded right now is worth trying again.
	publishLoopPlugin(t, app, "netpin", "8.0.0", "")
	publishLoopApp(t, app, "loopnet", "8.1.0", loopDependency("netpin", "1.0.0", false))
	shown, err = app.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "loopnet"})
	mcpCheck.NoError(t, err)
	input := addonInstallInput{InspectID: shown.InspectID, PreviewHash: shown.PreviewHash, PlanHash: shown.PlanHash,
		RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "net-web"}
	published = app.addons.download.Transport
	withdraw := false
	app.addons.download = &http.Client{Transport: opsTestTransport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, ".zip") {
			if !withdraw {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			}
			mcpCheck.NoError(t, app.addons.putRevocation(t.Context(), addonRevocation{Name: "loopnet", Version: "8.1.0"}))
		}
		return published.RoundTrip(req)
	})}
	reply = web.Request(http.MethodPost, "/v1/plugins", input)
	mcpCheck.True(t, strings.Contains(reply.Body.String(), "plugin_unavailable"), reply.Body.String())
	absent("netpin", "loopnet")
	withdraw = true // while the package is on its way
	reply = web.Request(http.MethodPost, "/v1/plugins", input)
	mcpCheck.True(t, strings.Contains(reply.Body.String(), "plugin_revoked"), reply.Body.String())
	absent("netpin", "loopnet")
	_, err = app.addons.db.Exec("DELETE FROM addon_revocations WHERE name='loopnet'")
	mcpCheck.NoError(t, err)
	app.addons.download = &http.Client{Transport: published}
	reply = web.Request(http.MethodPost, "/v1/plugins", input)
	mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
	awaitNamedAddon(t, app, "user-alice", "netpin")
	awaitNamedAddon(t, app, "user-alice", "loopnet")
}

// testDependencyCorePicks: a dependency only reaches the version an app needs
// when this core can run it; otherwise keeps what is installed and names the core.
func testDependencyCorePicks(t *testing.T) {
	product := buildVersion
	t.Cleanup(func() { buildVersion = product })
	buildVersion = "v0.56.0"
	setCore := func(app *App) {
		app.readBuildInfo = func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{Main: debug.Module{Path: coreModulePath}}, true
		}
	}
	publishDep := func(t *testing.T, app *App, version, minCore string) {
		t.Helper()
		serveSignedAddonFixture(t, app, "official", version, "", addonFixtureOptions{
			name: "depcore", prefix: "depcore", tools: loopToolsFixture, minCore: minCore,
			detail: json.RawMessage(`{"deletes":[{"kind":"file","name":"a"}],"lines":[]}`),
		})
	}
	publishApp := func(t *testing.T, app *App, name, minVersion string, optional bool) {
		t.Helper()
		upstream := app.mcp.upstream.outbound.client.Transport
		serveSignedAddonFixture(t, app, "official", "1.0.0",
			`,"description":{"en":"Loop","zh":"循环"},"dependencies":[`+loopDependency("depcore", minVersion, optional)+`]`,
			addonFixtureOptions{name: name, prefix: name, protocol: "1.3", zhName: "应用" + name, servers: `{}`, tools: `{}`,
				app:    `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"主页","en":"Main"}}],"entry":"main","uses":[]}`,
				views:  map[string][]byte{"com.lumenlan.kite/ui/main.html": []byte(`<!doctype html><html><body>loop</body></html>`)},
				assets: map[string][]byte{"skills/" + name + "/SKILL.md": []byte("# Loop")},
			})
		app.mcp.upstream.outbound.client.Transport = upstream
	}
	checkProblem := func(t *testing.T, err error) {
		t.Helper()
		var problem addonProblem
		mcpCheck.True(t, errors.As(err, &problem), "%v", err)
		mcpCheck.Equal(t, "plugin_protocol_unsupported", problem.Code)
		mcpCheck.Equal(t, "0.57.0", problem.NeedCore)
	}

	t.Run("an installed dependency stays when only a newer core meets the minimum", func(t *testing.T) {
		app, _, _ := setupMCP(t)
		setCore(app)
		publishDep(t, app, "1.0.0", "0.56.0")
		installed, err := installByName(t, app, "depcore", "depcore-100")
		mcpCheck.NoError(t, err)
		if installed.Plugin == nil {
			t.Fatal("depcore 1.0.0 was not installed")
		}
		awaitNamedAddon(t, app, "user-alice", "depcore")
		publishDep(t, app, "1.1.0", "0.56.0")
		publishDep(t, app, "1.2.0", "0.57.0")
		publishApp(t, app, "depapp", "1.2.0", false)
		_, err = installByName(t, app, "depapp", "depapp-installed")
		checkProblem(t, err)
		kept, ok := b7Installed(app, "depcore")
		mcpCheck.True(t, ok)
		mcpCheck.Equal(t, "1.0.0", kept.Version)
		_, installedApp := b7Installed(app, "depapp")
		mcpCheck.False(t, installedApp)
	})

	for _, onlyNewer := range []bool{false, true} {
		t.Run(fmt.Sprintf("a missing dependency reports the core needed (onlyNewer=%v)", onlyNewer), func(t *testing.T) {
			app, _, _ := setupMCP(t)
			setCore(app)
			if !onlyNewer {
				publishDep(t, app, "1.1.0", "0.56.0")
			}
			publishDep(t, app, "1.2.0", "0.57.0")
			publishApp(t, app, "depapp", "1.2.0", false)
			_, err := installByName(t, app, "depapp", "depapp-missing")
			checkProblem(t, err)
			_, dependency := b7Installed(app, "depcore")
			mcpCheck.False(t, dependency)
			_, installedApp := b7Installed(app, "depapp")
			mcpCheck.False(t, installedApp)
		})
	}

	t.Run("an optional dependency needing a newer core does not block the app", func(t *testing.T) {
		app, _, _ := setupMCP(t)
		setCore(app)
		publishDep(t, app, "1.1.0", "0.56.0")
		publishDep(t, app, "1.2.0", "0.57.0")
		publishApp(t, app, "depapp", "1.2.0", true)
		result, err := installByName(t, app, "depapp", "depapp-optional")
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "installed", result.Status)
		mcpCheck.Equal(t, []wire.PluginStep{
			{Plugin: "depcore", Status: "failed", Code: "plugin_protocol_unsupported"},
			{Plugin: "depapp", Status: "done"},
		}, result.Steps)
		_, dependency := b7Installed(app, "depcore")
		mcpCheck.False(t, dependency)
		_, installedApp := b7Installed(app, "depapp")
		mcpCheck.True(t, installedApp)
	})

	for _, failure := range []string{"revoked", "permanently_failed"} {
		t.Run("an unusable installed dependency reports the core it needs ("+failure+")", func(t *testing.T) {
			app, _, _ := setupMCP(t)
			setCore(app)
			t.Cleanup(func() { _, _ = app.addons.db.Exec("DELETE FROM addon_revocations WHERE name='depcore'") })
			publishDep(t, app, "1.2.0", "0.56.0")
			installed, err := installByName(t, app, "depcore", "depcore-120")
			mcpCheck.NoError(t, err)
			if installed.Plugin == nil {
				t.Fatal("depcore 1.2.0 was not installed")
			}
			awaitNamedAddon(t, app, "user-alice", "depcore")
			switch failure {
			case "revoked":
				mcpCheck.NoError(t, app.addons.putRevocation(t.Context(), addonRevocation{Name: "depcore", Version: "1.2.0", SeenAtMS: mcpNow()}))
			default:
				broken, err := app.addons.getInstall(t.Context(), installed.Plugin.InstallID)
				mcpCheck.NoError(t, err)
				previous := broken.UpdatedAtMS
				broken.State, broken.Code = "failed", mcpNullableString("plugin_package_mismatch")
				mcpCheck.NoError(t, app.addons.updateInstall(t.Context(), broken, previous, nil))
			}
			publishDep(t, app, "1.1.0", "0.56.0")
			publishDep(t, app, "1.3.0", "0.57.0")
			publishApp(t, app, "depapp", "1.0.0", false)
			_, err = installByName(t, app, "depapp", "depapp-outdated")
			checkProblem(t, err)
			kept, ok := b7Installed(app, "depcore")
			mcpCheck.True(t, ok)
			mcpCheck.Equal(t, "1.2.0", kept.Version)
			_, installedApp := b7Installed(app, "depapp")
			mcpCheck.False(t, installedApp)
		})
	}

	for _, test := range []struct {
		name  string
		tools string
		early bool
	}{
		{
			name:  "a widening candidate below the minimum is only an upgrade",
			tools: strings.Replace(loopToolsFixture, `{"read"`, `{"pour":{"risk":"write","label":{"en":"Pour"}},"read"`, 1),
		},
		{
			name:  "a candidate dropping tools below the minimum reports no affected apps",
			tools: `{"read":{"risk":"read","label":{"en":"Read"}}}`,
			early: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			app, _, _ := setupMCP(t)
			setCore(app)
			publishDep(t, app, "1.0.0", "0.56.0")
			installed, err := installByName(t, app, "depcore", "depcore-100")
			mcpCheck.NoError(t, err)
			if installed.Plugin == nil {
				t.Fatal("depcore 1.0.0 was not installed")
			}
			awaitNamedAddon(t, app, "user-alice", "depcore")
			if test.early {
				publishApp(t, app, "earlyapp", "1.0.0", false)
				_, err = installByName(t, app, "earlyapp", "earlyapp-100")
				mcpCheck.NoError(t, err)
				awaitNamedAddon(t, app, "user-alice", "earlyapp")
			}
			serveSignedAddonFixture(t, app, "official", "1.1.0", "", addonFixtureOptions{
				name: "depcore", prefix: "depcore", tools: test.tools, minCore: "0.56.0",
				detail: json.RawMessage(`{"deletes":[{"kind":"file","name":"a"}],"lines":[]}`),
			})
			publishDep(t, app, "1.2.0", "0.57.0")
			publishApp(t, app, "depapp", "1.2.0", false)
			preview, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "depapp"})
			mcpCheck.NoError(t, err)
			mcpCheck.True(t, slices.Contains(preview.Plan, wire.PluginPlanStep{Plugin: "depcore", Action: "upgrade"}), "%+v", preview.Plan)
			mcpCheck.True(t, !slices.Contains(preview.Plan, wire.PluginPlanStep{Plugin: "depcore", Action: "update_first"}), "%+v", preview.Plan)
			mcpCheck.Len(t, preview.AffectedApps, 0)
		})
	}
}

// testPreparingDependency: a dependency that is not up yet, or did not come up,
// says which, and installing an app that needs it does what can work.
func testPreparingDependency(t *testing.T, app *App, web relaytest.Client, view func(string) wire.PluginView) {
	t.Helper()
	publishLoopPlugin(t, app, "winch", "6.0.0", "")
	publishLoopApp(t, app, "loopwinch", "6.1.0", loopDependency("winch", "1.0.0", false))
	publishLoopApp(t, app, "loopretry", "6.2.0", loopDependency("winch", "1.0.0", false))
	upstream := app.mcp.upstream.outbound.client.Transport
	held := make(chan struct{})
	var down atomic.Bool
	down.Store(true)
	app.mcp.upstream.outbound.client.Transport = opsTestTransport(func(req *http.Request) (*http.Response, error) {
		<-held
		if down.Load() {
			return &http.Response{StatusCode: http.StatusInternalServerError, Body: http.NoBody}, nil
		}
		return upstream.RoundTrip(req)
	})
	started, err := installByName(t, app, "winch", "winch")
	mcpCheck.NoError(t, err)
	_, waiting := installLoopApp(t, web, "loopwinch", "winch-wait", "", "")
	mcpCheck.Equal(t, "installed winch:skipped loopwinch:done", stepStatuses(waiting))
	mcpCheck.Equal(t, "winch:preparing", dependencyStateList(view(waiting.Plugin.InstallID).Dependencies))
	close(held)
	awaitAddonState(t, app, started.Plugin.InstallID, "failed")
	mcpCheck.Equal(t, "winch:failed", dependencyStateList(view(waiting.Plugin.InstallID).Dependencies))
	down.Store(false)
	_, retried := installLoopApp(t, web, "loopretry", "winch-retry", "", "")
	mcpCheck.Equal(t, "installed winch:done loopretry:done", stepStatuses(retried))
	awaitAddonActive(t, app, started.Plugin.InstallID)
}

// testTeamAppDependencies: a team install still needs each member's account.
func testTeamAppDependencies(t *testing.T) {
	team := ext.MCPScope{Active: true, TeamID: "team-T", TeamLayer: true}
	app, router, _ := setupMCP(t, &mcpTestPolicy{RelayPlugin: frameTestPlugin{name: "loop-team"}, scopes: map[string]ext.MCPScope{"user-alice": team, "user-bob": team}})
	alice, bob := relaytestHTTP(router, "alice"), relaytestHTTP(router, "bob")
	publishLoopPlugin(t, app, "anchor", "1.3.0", loopCredentialFixture)
	publishLoopApp(t, app, "loopteam", "2.4.0", loopDependency("anchor", "1.0.0", false))
	preview, result := installLoopApp(t, alice, "loopteam", "team-loop", "team", "team-T")
	mcpCheck.Equal(t, []wire.PluginPlanStep{{Plugin: "anchor", Action: "install"}, {Plugin: "anchor", Action: "connect"}}, preview.Plan)
	id := result.Plugin.InstallID
	awaitAddonActive(t, app, id)
	connectLoopPlugin(t, app, alice, "team", "team-T", "anchor")
	for client, want := range map[relaytest.Client]string{alice: "anchor:ready", bob: "anchor:not_connected"} {
		var seen wire.PluginView
		mcpCheck.NoError(t, json.Unmarshal(client.Request(http.MethodGet, "/v1/plugins/"+id, nil).Body.Bytes(), &seen))
		mcpCheck.Equal(t, want, dependencyStateList(seen.Dependencies))
	}
}

// C12/C13 exercise the web inspection and installation and normal state routes.
func TestAddonLifecycleStates(t *testing.T) {
	app, router, _ := setupMCP(t)
	origin := serveAddonFixture(t, app, "1.0.0", "", nil)
	web := relaytestHTTP(router, "alice")
	request := gin.H{"url": origin}
	// C12 ⑪: a failed directory fetch must not release reserved names.
	public, private, err := ed25519.GenerateKey(rand.Reader)
	mcpCheck.NoError(t, err)
	index, err := json.Marshal(addon.Index{GeneratedAt: time.Now().UTC(), Reserved: []addon.ReservedName{{Name: "vellum-mail", ToolPrefix: "vellum"}}})
	mcpCheck.NoError(t, err)
	directory := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/unavailable":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/index.json.sig":
			_ = json.NewEncoder(w).Encode(map[string]string{"keyId": "fixture", "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(private, index))})
		default:
			_, _ = w.Write(index)
		}
	}))
	t.Cleanup(directory.Close)
	keys := addonsig.KeySet{{ID: "fixture", Public: public}}
	app.cfg.addonIndexURL = directory.URL + "/unavailable"
	mcpCheck.True(t, app.refreshAddonIndex(t.Context(), directory.Client(), keys) != nil, "directory accepted an unavailable response")
	reply := web.Request(http.MethodPost, "/v1/plugins/inspect", request)
	mcpCheck.Equal(t, http.StatusServiceUnavailable, reply.Code, reply.Body.String())
	var unavailable MCPErrorResponse
	mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &unavailable))
	mcpCheck.True(t, unavailable.Code == "plugin_unavailable" && unavailable.RetryAfterSec > 0, unavailable)
	var installs int
	mcpCheck.NoError(t, app.addons.db.QueryRow("SELECT COUNT(*) FROM addon_installs").Scan(&installs))
	mcpCheck.Equal(t, 0, installs)
	app.cfg.addonIndexURL = directory.URL + "/index.json"
	mcpCheck.NoError(t, app.refreshAddonIndex(t.Context(), directory.Client(), keys))
	t.Cleanup(func() { _, _ = app.addons.db.Exec("DELETE FROM addon_index_state") })
	app.registerPluginTool("fixture", installedMCPTool{Tool: sessiontools.Tool{Name: "quill_read"}, Gate: ext.ToolGateScope,
		call: func(context.Context, ext.ToolCall) (ext.ToolResult, error) { return nil, nil }})
	for _, fixture := range []addonFixtureOptions{{prefix: "vellum"}, {name: "vellum-mail", prefix: "vmail"}, {prefix: "quill"}} {
		origin := serveAddonFixture(t, app, "1.0.0", "", nil, fixture)
		reply := web.Request(http.MethodPost, "/v1/plugins/inspect", gin.H{"url": origin})
		mcpCheck.Equal(t, http.StatusConflict, reply.Code, reply.Body.String())
		mcpCheck.Contains(t, reply.Body.String(), "plugin_prefix_taken")
	}
	// C12 ⑪: scope isolation, durable reservations, and reuse after uninstall.
	otherFixture := addonFixtureOptions{name: "lark-other", prefix: "lark"}
	other := serveAddonFixture(t, app, "1.0.0", "", nil, otherFixture)
	second := previewAddonFixture(t, router, other, "lark-second")
	origin = serveAddonFixture(t, app, "1.0.0", "", nil, addonFixtureOptions{name: "lark-notes", prefix: "lark"})
	input := previewAddonFixture(t, router, origin, "lark-first")
	installed := installAddonFixture(t, app, router, "alice", input)
	path := "/v1/plugins/" + installed.InstallID
	serveAddonFixture(t, app, "1.0.0", "", nil, otherFixture)
	reply = web.Request(http.MethodPost, "/v1/plugins", second)
	var conflict MCPErrorResponse
	mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &conflict))
	mcpCheck.True(t, conflict.Code == "plugin_prefix_taken" && conflict.InstallID == installed.InstallID && conflict.ServiceID == installed.ServiceID, conflict)
	isolated := installAddonFixture(t, app, router, "bob", second)
	mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-bob", isolated.InstallID, "web"))
	restarted := NewAppWithDeps(&Config{WebAppBaseURL: "https://kite.example"}, app.log, AppDeps{DB: app.db, SecretBox: app.box, AddonContext: t.Context()})
	serveAddonFixture(t, restarted, "1.0.0", "", nil, otherFixture)
	_, err = restarted.inspectAddon(t.Context(), "user-alice", addonInstallInput{URL: other})
	mcpCheck.Equal(t, "plugin_prefix_taken", mcpFailureCode(err))
	for _, state := range []string{"disabled", "active"} {
		reply = web.Request(http.MethodPost, path+":set-state", gin.H{"state": state})
		mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
		mcpCheck.Contains(t, reply.Body.String(), `"state":"`+state+`"`)
	}
	mcpCheck.Equal(t, http.StatusOK, web.Request(http.MethodDelete, path, nil).Code)
	mcpCheck.Equal(t, http.StatusNotFound, web.Request(http.MethodGet, path, nil).Code)
	reused := installAddonFixture(t, app, router, "alice", second)
	mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", reused.InstallID, "web"))
	// v4.10: a pasted token can only fill a plugin that declares exactly one credential field.
	origin = serveAddonFixture(t, app, "1.0.0", `,"credentials":{"type":"token","fields":[
		{"key":"apiKey","label":{"en":"Key"},"secret":true,"vaultField":"apiKey"},{"key":"region","label":{"en":"Region"},"vaultField":"region"}],
		"header":{"name":"X-Api-Key","prefix":"","field":"apiKey"}}`, nil)
	inspected, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{URL: origin})
	mcpCheck.NoError(t, err)
	paired, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, addonInstallInput{InspectID: inspected.InspectID,
		PreviewHash: inspected.PreviewHash, IdempotencyKey: "two-fields", RunOn: wire.PluginRunOn{Kind: "remote"}})
	mcpCheck.NoError(t, err)
	service, err := app.addonService(t.Context(), paired.Plugin.InstallID)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "mcp_input_invalid", mcpFailureCode(app.bindToken(t.Context(), service, "user-alice", "pasted-fixture-token", "")))
	mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", paired.Plugin.InstallID, "web"))
	t.Run("C13 remote preparation retries a 503", func(t *testing.T) {
		origin := serveAddonFixture(t, app, "1.0.0", `,"credentials":{"type":"token","fields":[
			{"key":"apiKey","label":{"en":"Key"},"secret":true,"vaultField":"apiKey"}],
			"header":{"name":"X-Api-Key","prefix":"","field":"apiKey"}}`, nil, addonFixtureOptions{listStatus: http.StatusServiceUnavailable})
		input := previewAddonFixture(t, router, origin, "prepare-503")
		result, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, input)
		mcpCheck.NoError(t, err)
		if result.Plugin == nil {
			t.Fatal("remote installation response has no plugin")
		}
		plugin := result.Plugin
		defer func() { mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", plugin.InstallID, "web")) }()
		bound := web.Request(http.MethodPost, "/v1/mcp/services/"+plugin.ServiceID+"/binding/token", MCPBindingTokenInput{Token: "pasted-fixture-token"})
		mcpCheck.Equal(t, http.StatusOK, bound.Code, bound.Body.String())
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			reply := web.Request(http.MethodGet, "/v1/plugins/"+plugin.InstallID, nil)
			mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
			var view wire.PluginView
			mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &view))
			if view.State == "failed" {
				mcpCheck.Equal(t, "mcp_upstream_error", view.Code)
				mcpCheck.True(t, view.Retryable, view)
				if view.AutoRetryAt != "" {
					_, err := time.Parse(time.RFC3339, view.AutoRetryAt)
					mcpCheck.NoError(t, err)
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("remote preparation did not schedule retry: %+v", view)
			}
		}
	})
	t.Run("a secret is tried before it is saved", func(t *testing.T) {
		keyApp, keyRouter, daemon := setupMCP(t)
		t.Cleanup(func() {
			_, err := keyApp.addons.db.Exec("DELETE FROM vault_items WHERE scope_id='user-alice'")
			mcpCheck.NoError(t, err)
		})
		recipient, err := ecdh.X25519().GenerateKey(rand.Reader)
		mcpCheck.NoError(t, err)
		host := &wire.AddonHostHello{Platform: "linux-amd64", RecipientPK: base64.StdEncoding.EncodeToString(recipient.PublicKey().Bytes())}
		daemon.addonHost = host
		daemon.mcpServicesCap = true
		const keyed = `,"connect":{"site":{"id":"mosaic-site","name":{"en":"Mosaic"}},"methods":[{"id":"token","type":"secret",
			"label":{"en":"Access token"},"credentialType":"api_token","fields":[{"key":"token","label":{"en":"Token"},"secret":true,"vaultField":"token"}],
			"delivery":{"mode":"handoff"}}]}`
		options := addonFixtureOptions{name: "keycheck", prefix: "keycheck", protocol: "1.2",
			platform: "linux-amd64", servers: `{"mosaic":{"type":"stdio","command":"./bin/server"}}`,
			tools: `{"whoami":{"risk":"read","role":"health","label":{"en":"Check"}}}`}
		origin := serveAddonFixture(t, keyApp, "1.0.0", keyed, nil, options)
		preview, err := keyApp.inspectAddon(t.Context(), "user-alice", addonInstallInput{URL: origin})
		mcpCheck.NoError(t, err)
		installed, err := keyApp.installAddon(t.Context(), mcpCaller{member: "user-alice"}, addonInstallInput{InspectID: preview.InspectID,
			PreviewHash: preview.PreviewHash, IdempotencyKey: "keycheck", RunOn: wire.PluginRunOn{Kind: "machine", MachineID: "m-mcp-fixture"}})
		mcpCheck.NoError(t, err)
		var prepare wire.AddonPrepare
		mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonPrepare).Decode(&prepare))
		early := relaytestHTTP(keyRouter, "alice").Request(http.MethodPost, "/v1/plugins/"+prepare.InstallID+"/connection/secret",
			gin.H{"methodId": "token", "name": "early", "fields": gin.H{"token": "keycheck-early"}})
		mcpCheck.Contains(t, early.Body.String(), "plugin_unavailable")
		keyApp.recordAddonPrepareReady("m-mcp-fixture", daemon, wire.AddonReady{InstallID: prepare.InstallID, Version: prepare.Version,
			PrepareID: prepare.PrepareID, PackageSha256: prepare.Artifact.SHA256,
			Tools: map[string]json.RawMessage{"mosaic": json.RawMessage(`{"tools":[{"name":"whoami","inputSchema":{"type":"object"}}]}`)}})
		awaitAddonActive(t, keyApp, prepare.InstallID)
		drain(daemon)
		path := "/v1/plugins/" + installed.Plugin.InstallID + "/connection/secret"
		for _, check := range []struct {
			name, result, code string
			status, saved      int
		}{
			{"rejected", `{"isError":true,"content":[],"structuredContent":{"code":"credential_rejected"}}`, "connect_credential_rejected", http.StatusUnprocessableEntity, 0},
			{"offline", "", "mcp_endpoint_unreachable", http.StatusUnprocessableEntity, 0},
			{"accepted", `{"content":[]}`, "", http.StatusOK, 1},
			{"limited", `{"isError":true,"content":[],"structuredContent":{"code":"ops_permission_denied"}}`, "", http.StatusOK, 2},
		} {
			if check.result == "" {
				keyApp.hub.removeDaemon("m-mcp-fixture", daemon)
			}
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				done <- relaytestHTTP(keyRouter, "alice").Request(http.MethodPost, path, gin.H{"methodId": "token", "name": check.name,
					"fields": gin.H{"token": "keycheck-" + check.name}})
			}()
			if check.result != "" {
				var invoke wire.AddonInvoke
				for invoke.ReqID == "" {
					select {
					case message := <-daemon.send:
						if message.json.Type == wire.TypeAddonInvoke {
							mcpCheck.NoError(t, message.json.Decode(&invoke))
						}
					case early := <-done:
						t.Fatalf("%s was answered without asking the computer: %d %s", check.name, early.Code, early.Body)
					case <-time.After(10 * time.Second):
						t.Fatalf("%s: the computer was never asked", check.name)
					}
				}
				keyApp.handleDaemonConnectionFrame("m-mcp-fixture", daemon, mustFrame(t, wire.TypeAddonResult,
					wire.AddonResult{ReqID: invoke.ReqID, Result: json.RawMessage(check.result)}))
			}
			reply := <-done
			if check.result == "" {
				daemon = seedOwnedMachine(keyApp, "user-alice", "m-mcp-fixture", "")
				daemon.addonHost = host
				daemon.mcpServicesCap = true
			}
			mcpCheck.Contains(t, reply.Body.String(), check.code)
			mcpCheck.Equal(t, check.status, reply.Code, check.name, reply.Body.String())
			var saved int
			mcpCheck.NoError(t, keyApp.addons.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM vault_items WHERE scope_id='user-alice' AND name IN ('rejected','offline','accepted','limited')").Scan(&saved))
			mcpCheck.Equal(t, check.saved, saved, check.name)
		}
		mcpCheck.NoError(t, keyApp.uninstallAddon(t.Context(), "user-alice", installed.Plugin.InstallID, "web"))

		// A saved key named at installation is used at once while the computer
		// prepares; one that never gets ready says so on its card.
		var item string
		mcpCheck.NoError(t, keyApp.addons.db.QueryRowContext(t.Context(), "SELECT id FROM vault_items WHERE scope_id='user-alice' AND name='accepted'").Scan(&item))
		for _, named := range []bool{true, false} {
			options.name, options.prefix = "keynamed", "keynamed"
			version := "1.0.0" // the fixture signs each version with its own key
			if !named {
				options.name, options.prefix, options.tools = "keylater", "keylater", `{"look":{"risk":"read","label":{"en":"Look"}}}`
				version = "1.0.1"
			}
			serveSignedAddonFixture(t, keyApp, "official", version, keyed, options)
			preview, err := keyApp.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: options.name})
			mcpCheck.NoError(t, err)
			input := addonInstallInput{InspectID: preview.InspectID, PreviewHash: preview.PreviewHash, IdempotencyKey: options.name,
				RunOn: wire.PluginRunOn{Kind: "machine", MachineID: "m-mcp-fixture"}}
			if named {
				input.CredentialID = item
			}
			drain(daemon)
			result, err := keyApp.installAddon(t.Context(), mcpCaller{member: "user-alice"}, input)
			mcpCheck.NoError(t, err)
			mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonPrepare).Decode(&prepare))
			mcpCheck.Equal(t, result.Plugin.InstallID, prepare.InstallID)
			if named {
				mcpCheck.Equal(t, "", result.ConnectCard)
				mcpCheck.Equal(t, item, result.Plugin.Connection.VaultItem.ID)
			} else {
				reply := relaytestHTTP(keyRouter, "alice").Request(http.MethodPost, "/v1/plugins/"+prepare.InstallID+"/connection/secret", gin.H{"methodId": "token", "itemId": item})
				mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
				keyApp.sweepAddonPreparations(t.Context(), time.Now().Add(61*time.Minute))
				card, _, err := keyApp.decisions.GetDecision(t.Context(), "user-alice", result.ConnectCard)
				mcpCheck.NoError(t, err)
				mcpCheck.Equal(t, "prepare_failed", card.Answer)
			}
			mcpCheck.NoError(t, keyApp.uninstallAddon(t.Context(), "user-alice", prepare.InstallID, "web"))
		}
	})
	t.Run("the host sends a token the plugin never sees", testHostFetch)
	t.Run("an upgrade and a missing permission", testUpgradeRecipients)
	t.Run("prefix load recovers", func(t *testing.T) {
		db := app.addons.db
		_, err := db.ExecContext(t.Context(), "RENAME TABLE addon_installs TO addon_installs_kbe2_fixture")
		mcpCheck.NoError(t, err)
		restored := false
		t.Cleanup(func() {
			if !restored {
				_, _ = db.Exec("RENAME TABLE addon_installs_kbe2_fixture TO addon_installs")
			}
		})
		recovered := NewAppWithDeps(&Config{WebAppBaseURL: "https://kite.example"}, app.log,
			AppDeps{DB: app.db, SecretBox: app.box, AddonContext: t.Context()})
		serveAddonFixture(t, recovered, "1.0.0", "", nil)
		_, err = recovered.inspectAddon(t.Context(), "user-alice", addonInstallInput{URL: origin})
		var unavailable addonProblem
		if !errors.As(err, &unavailable) || unavailable.Code != "plugin_unavailable" || unavailable.RetryAfterSec <= 0 {
			t.Fatalf("loading prefixes gave %v", err)
		}
		_, err = db.ExecContext(t.Context(), "RENAME TABLE addon_installs_kbe2_fixture TO addon_installs")
		mcpCheck.NoError(t, err)
		restored = true
		deadline := time.Now().Add(10 * time.Second)
		for {
			_, err := recovered.inspectAddon(t.Context(), "user-alice", addonInstallInput{URL: origin})
			if err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("prefixes never became ready: %v", err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	})
	t.Run("machine preparation snapshot", func(t *testing.T) {
		const machine = "m-mcp-fixture"
		const credentials = `,"credentials":{"type":"token","fields":[{"key":"apiKey","label":{"en":"Key"},"vaultField":"apiKey","secret":true}]}`
		daemon, _ := app.hub.DaemonConn(machine)
		recipient, err := ecdh.X25519().GenerateKey(rand.Reader)
		mcpCheck.NoError(t, err)
		daemon.addonHost = &wire.AddonHostHello{Platform: "linux-amd64", RecipientPK: base64.StdEncoding.EncodeToString(recipient.PublicKey().Bytes())}
		fixture := addonFixtureOptions{
			platform: daemon.addonHost.Platform, also: "linux-arm64",
			servers: `{"mosaic":{"type":"stdio","command":"./bin/server"}}`,
			tools:   `{"read":{"risk":"read","label":{"en":"Read"}},"write":{"risk":"write","label":{"en":"Write"}},"gone":{"risk":"read","label":{"en":"Gone"}}}`,
		}
		origin := serveAddonFixture(t, app, "1.0.0", credentials, nil, fixture)
		preview, err := app.inspectAddon(t.Context(), "user-alice", addonInstallInput{URL: origin})
		mcpCheck.NoError(t, err)
		result, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, addonInstallInput{
			InspectID: preview.InspectID, PreviewHash: preview.PreviewHash, IdempotencyKey: "machine",
			RunOn: wire.PluginRunOn{Kind: "machine", MachineID: machine},
		})
		if err != nil || result.Plugin == nil {
			t.Fatalf("machine install: %v", err)
		}
		defer func() {
			mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", result.Plugin.InstallID, "web"))
		}()
		var prepare wire.AddonPrepare
		mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonPrepare).Decode(&prepare))
		mcpCheck.Equal(t, "https://fixture.example/mosaic-linux-amd64.zip", prepare.Artifact.URL)
		stored, err := app.addons.getInstall(t.Context(), result.Plugin.InstallID)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, stored.ManifestSHA256, prepare.ManifestSHA256)
		mcpCheck.Equal(t, "host-m-mcp-fixture", result.Plugin.RunOn.MachineName)
		oldPackage := prepare.Artifact.SHA256
		ready := wire.AddonReady{InstallID: prepare.InstallID, Version: prepare.Version, PrepareID: "stale", PackageSha256: oldPackage,
			Tools: map[string]json.RawMessage{"mosaic": json.RawMessage(`{"tools":[{"name":"read","inputSchema":{}},{"name":"write","inputSchema":{}},{"name":"extra","inputSchema":{}},{"name":"Bad-Name","inputSchema":{}}]}`)}}
		app.recordAddonPrepareReady(machine, daemon, ready)
		stored, _ = app.addons.getInstall(t.Context(), prepare.InstallID)
		mcpCheck.Equal(t, "installing", stored.State)
		// A report for another package is refused and logged; a reconnect recovers the install.
		anyPackage := installPackageSHA(stored, "any")
		mcpCheck.NotEqual(t, anyPackage, oldPackage)
		logCore, logs := observer.New(zap.WarnLevel)
		priorLog := app.log
		app.log = zap.New(logCore)
		ready.PrepareID, ready.PackageSha256 = prepare.PrepareID, anyPackage
		app.recordAddonPrepareReady(machine, daemon, ready)
		app.recordAddonPrepareFailure(machine, daemon, wire.AddonFailed{InstallID: prepare.InstallID, PrepareID: prepare.PrepareID,
			Version: prepare.Version, PackageSha256: anyPackage, Code: "host_busy"})
		app.log = priorLog
		stored, _ = app.addons.getInstall(t.Context(), prepare.InstallID)
		mcpCheck.Equal(t, "installing", stored.State)
		refused := logs.FilterMessage("plugin package report does not match").All()
		mcpCheck.Len(t, refused, 2)
		mcpCheck.Equal(t, oldPackage[:12], refused[0].ContextMap()["expected"])
		mcpCheck.Equal(t, anyPackage[:12], refused[0].ContextMap()["received"])
		app.reconcileMachineAddons(machine, daemon, wire.AddonInventory{})
		mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonPrepare).Decode(&prepare))
		ready.PrepareID, ready.PackageSha256 = prepare.PrepareID, prepare.Artifact.SHA256
		app.recordAddonPrepareReady(machine, daemon, ready)
		stored, _ = app.addons.getInstall(t.Context(), prepare.InstallID)
		rows, err := app.mcp.store.listTools(t.Context(), result.Plugin.ServiceID)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "active", stored.State)
		mcpCheck.JSONEq(t, `["gone"]`, string(stored.MissingTools))
		mcpCheck.JSONEq(t, `["Bad-Name"]`, string(stored.IgnoredTools))
		mcpCheck.Len(t, rows, 3)
		mcpCheck.True(t, slices.ContainsFunc(rows, func(row mcpCatalogTool) bool { return row.Name == "extra" && opsRisk(row) == "unrated" }))
		// v4.9 reconnect: a held current version stays as it is; a lost one is prepared again.
		isPrepare := func(f wire.Frame) bool { return f.Type == wire.TypeAddonPrepare }
		app.reconcileMachineAddons(machine, daemon, wire.AddonInventory{Held: []wire.AddonHeld{{InstallID: prepare.InstallID, Version: prepare.Version}}})
		mcpCheck.False(t, slices.ContainsFunc(collectDaemonFrames(daemon), isPrepare))
		app.reconcileMachineAddons(machine, daemon, wire.AddonInventory{})
		lost := prepare.PrepareID
		mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonPrepare).Decode(&prepare))
		mcpCheck.NotEqual(t, lost, prepare.PrepareID)
		ready.PrepareID = prepare.PrepareID
		app.recordAddonPrepareReady(machine, daemon, ready)
		awaitAddonActive(t, app, prepare.InstallID)
		// A reconnect keeps the platform package and stops any other one.
		drain(daemon)
		app.reconcileMachineAddons(machine, daemon, wire.AddonInventory{Held: []wire.AddonHeld{
			{InstallID: prepare.InstallID, Version: "1.0.0", PackageSha256: oldPackage},
			{InstallID: prepare.InstallID, Version: "1.0.0", PackageSha256: anyPackage}}})
		var stale []wire.AddonStop
		for _, f := range collectDaemonFrames(daemon) {
			var stop wire.AddonStop
			if f.Type == wire.TypeAddonStop && f.Decode(&stop) == nil {
				stale = append(stale, stop)
			}
		}
		mcpCheck.Equal(t, []wire.AddonStop{{InstallID: prepare.InstallID, Version: "1.0.0", PackageSha256: anyPackage}}, stale)
		// A computer back on another platform is sent that platform's package.
		host := daemon.addonHost
		for _, platform := range []string{"linux-arm64", host.Platform} {
			daemon.addonHost = &wire.AddonHostHello{Platform: platform, RecipientPK: host.RecipientPK}
			app.reconcileMachineAddons(machine, daemon, wire.AddonInventory{})
			mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonPrepare).Decode(&prepare))
			mcpCheck.Equal(t, "https://fixture.example/mosaic-"+platform+".zip", prepare.Artifact.URL)
			ready.PrepareID, ready.PackageSha256 = prepare.PrepareID, prepare.Artifact.SHA256
			app.recordAddonPrepareReady(machine, daemon, ready)
			awaitAddonActive(t, app, prepare.InstallID)
		}
		daemon.addonHost = host
		// S4 keeps the previous version alive until a real invocation of it drains.
		daemon.mcpServicesCap = true
		service, err := app.addonService(t.Context(), prepare.InstallID)
		mcpCheck.NoError(t, err)
		// C13: a pasted single-field token travels only in sealedCredentials.
		const token = "pasted-fixture-token"
		bound := web.Request(http.MethodPost, "/v1/mcp/services/"+service.ID+"/binding/token", MCPBindingTokenInput{Token: token})
		mcpCheck.Equal(t, http.StatusOK, bound.Code, bound.Body.String())
		credential, binding, err := app.credentialFor(t.Context(), service, "user-alice", 0)
		mcpCheck.NoError(t, err)
		inFlight := make(chan error, 1)
		go func() {
			_, err := app.executeAddonTool(t.Context(), opsCall{ID: "oc_in_flight", Member: "user-alice"}, service,
				mcpCatalogTool{Name: "read", Risk: "read", ReadOnly: true}, nil, false, credential, binding, nil)
			inFlight <- err
		}()
		var invoke wire.AddonInvoke
		mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonInvoke).Decode(&invoke))
		mcpCheck.Equal(t, oldPackage, invoke.PackageSha256)
		if invoke.SealedCredentials == nil {
			t.Fatal("pasted token was not sealed")
		}
		enc, _ := base64.StdEncoding.DecodeString(invoke.SealedCredentials.Enc)
		ct, _ := base64.StdEncoding.DecodeString(invoke.SealedCredentials.Ct)
		opened, err := secrethpke.Open(recipient.Bytes(), enc, ct, []byte(addonCredentialInfo),
			[]byte(invoke.ReqID+"|"+invoke.InstallID+"|"+daemon.addonBootID))
		mcpCheck.NoError(t, err)
		mcpCheck.JSONEq(t, `{"apiKey":"`+token+`"}`, string(opened))
		mcpCheck.NotContains(t, string(invoke.Meta), "apiKey")
		mcpCheck.True(t, invoke.TimeoutMs <= invoke.BudgetMs && invoke.BudgetMs <= invoke.TimeoutMs+8000, invoke.BudgetMs)
		serveAddonFixture(t, app, "1.1.0", credentials, nil, fixture)
		_, err = app.upgradeAddon(t.Context(), "user-alice", prepare.InstallID, "1.1.0", "", true)
		mcpCheck.NoError(t, err)
		mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonPrepare).Decode(&prepare))
		ready.Version, ready.PrepareID, ready.PackageSha256 = prepare.Version, prepare.PrepareID, prepare.Artifact.SHA256
		app.handleDaemonConnectionFrame(machine, daemon, mustFrame(t, wire.TypeAddonReady, ready))
		groupAwaitFrame(t, daemon, wire.TypeMCPServicesChanged)
		for _, frame := range collectDaemonFrames(daemon) {
			mcpCheck.NotEqual(t, wire.TypeAddonStop, frame.Type)
		}
		app.handleDaemonConnectionFrame(machine, daemon, mustFrame(t, wire.TypeAddonResult,
			wire.AddonResult{ReqID: invoke.ReqID, Result: json.RawMessage(`{"content":[]}`)}))
		mcpCheck.NoError(t, <-inFlight)
		var oldStop wire.AddonStop
		mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonStop).Decode(&oldStop))
		mcpCheck.Equal(t, wire.AddonStop{InstallID: prepare.InstallID, Version: "1.0.0", PackageSha256: oldPackage}, oldStop)
		_, err = app.setAddonState(t.Context(), "user-alice", prepare.InstallID, "disabled", nil)
		mcpCheck.NoError(t, err)
		oldStop = wire.AddonStop{} // a stop for everything omits the version and the digest
		mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonStop).Decode(&oldStop))
		mcpCheck.Equal(t, wire.AddonStop{InstallID: prepare.InstallID}, oldStop)
		_, err = app.setAddonState(t.Context(), "user-alice", prepare.InstallID, "active", nil)
		mcpCheck.NoError(t, err)
		mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonPrepare).Decode(&prepare))
		ready.PrepareID, ready.PackageSha256 = prepare.PrepareID, prepare.Artifact.SHA256
		app.recordAddonPrepareReady(machine, daemon, ready)
		awaitAddonActive(t, app, prepare.InstallID)
		next := seedOwnedMachine(app, "user-alice", "m-addon-move", "")
		next.addonHost = daemon.addonHost
		_, err = app.setAddonState(t.Context(), "user-alice", prepare.InstallID, "active", &wire.PluginRunOn{Kind: "machine", MachineID: "m-addon-move"})
		mcpCheck.NoError(t, err)
		mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonStop).Decode(&oldStop))
		mcpCheck.True(t, oldStop.Remove, "a moved install leaves no data on its old computer")
		mcpCheck.NoError(t, groupAwaitFrame(t, next, wire.TypeAddonPrepare).Decode(&prepare))
		// v4.9: a recoverable failure retries itself no earlier than its backoff or the host's hint.
		view := func() (out wire.PluginView) {
			mcpCheck.NoError(t, json.Unmarshal(web.Request(http.MethodGet, "/v1/plugins/"+prepare.InstallID, nil).Body.Bytes(), &out))
			return out
		}
		for _, failure := range []struct {
			code, want string
			after      int
			wait       time.Duration
		}{{"host_busy", "host_busy", 600, 600 * time.Second}, {"weird", "plugin_start_failed", 0, 5 * time.Minute}} {
			failedAt := time.Now()
			app.recordAddonPrepareFailure("m-addon-move", next, wire.AddonFailed{InstallID: prepare.InstallID,
				PrepareID: prepare.PrepareID, Version: prepare.Version, PackageSha256: prepare.Artifact.SHA256, Code: failure.code, RetryAfterSec: failure.after})
			current := view()
			at, err := time.Parse(time.RFC3339, current.AutoRetryAt)
			mcpCheck.NoError(t, err)
			wait := at.Sub(failedAt)
			mcpCheck.True(t, current.Retryable && current.Code == failure.want && wait > failure.wait-2*time.Second && wait <= failure.wait+5*time.Second, current)
			app.retryRecoverableAddons(t.Context(), at.Add(-time.Second))
			mcpCheck.False(t, slices.ContainsFunc(collectDaemonFrames(next), isPrepare))
			app.retryRecoverableAddons(t.Context(), at.Add(time.Second))
			mcpCheck.NoError(t, groupAwaitFrame(t, next, wire.TypeAddonPrepare).Decode(&prepare))
		}
		ready.PrepareID, ready.PackageSha256, ready.Tools["other"] = prepare.PrepareID, prepare.Artifact.SHA256, json.RawMessage(`{"tools":[]}`)
		app.recordAddonPrepareReady("m-addon-move", next, ready)
		stored, _ = app.addons.getInstall(t.Context(), prepare.InstallID)
		mcpCheck.Equal(t, "failed", stored.State)
		mcpCheck.Equal(t, "plugin_package_mismatch", stored.Code.String)
		drain(next)
		current := view()
		mcpCheck.True(t, !current.Retryable && current.AutoRetryAt == "", current)
		_, err = app.setAddonState(t.Context(), "user-alice", prepare.InstallID, "active", nil)
		mcpCheck.Equal(t, "plugin_package_mismatch", mcpFailureCode(err))
		app.retryRecoverableAddons(t.Context(), time.Now().Add(time.Hour))
		// Reconnect: an old version held, a permanently failed install and an unknown install's data are all stopped.
		app.reconcileMachineAddons("m-addon-move", next, wire.AddonInventory{
			Held: []wire.AddonHeld{{InstallID: prepare.InstallID, Version: "1.0.0"}}, Data: []string{"ad_gone"}})
		var stops []wire.AddonStop
		for _, f := range collectDaemonFrames(next) {
			mcpCheck.NotEqual(t, wire.TypeAddonPrepare, f.Type)
			var stop wire.AddonStop
			if f.Type == wire.TypeAddonStop && f.Decode(&stop) == nil {
				stops = append(stops, stop)
			}
		}
		mcpCheck.Equal(t, []wire.AddonStop{{InstallID: prepare.InstallID, Version: "1.0.0"}, {InstallID: prepare.InstallID},
			{InstallID: "ad_gone", Remove: true}}, stops)
	})
	t.Run("a cloud plugin runs its platform package", testCloudPlatformPackage)
	t.Run("a packed folder runs on its computer", testPackedFolderProgram)
	t.Run("an official update found in the directory", testOfficialUpdateFromDirectory)
	t.Run("a core-compatible update is preferred over a newer-core one", testCoreCompatibleUpdates)
	t.Run("an update while the account is not connected", testUpdateBeforeConnecting)
	t.Run("built-in default, automatic update and prefix change", func(t *testing.T) {
		app.addonDefaults = []string{"mosaic"}
		serveSignedAddonFixture(t, app, "builtin", "1.0.0", "")
		daemon, _ := app.hub.DaemonConn("m-mcp-fixture")
		daemon.addonHost = &wire.AddonHostHello{Platform: "linux-amd64"}
		daemon.mcpServicesCap = true
		drain(daemon)
		app.installAddonDefaults(t.Context(), "user-alice")
		app.addonDefaults = nil // Drive default installation explicitly while replacing the fixture catalog.
		install, err := app.addonInstallNamed(t.Context(), "user", "user-alice", "mosaic")
		mcpCheck.NoError(t, err)
		groupAwaitFrame(t, daemon, wire.TypeMCPServicesChanged)
		tools := `{"read":{"risk":"read","label":{"en":"Read"}},"unrated":{"label":{"en":"Unrated"}},"read_more":{"risk":"read","label":{"en":"More"}}}`
		serveSignedAddonFixture(t, app, "builtin", "1.1.0", "", addonFixtureOptions{tools: tools})
		app.refreshOfficialAddonUpdates(t.Context(), app.addons.catalog.index)
		groupAwaitFrame(t, daemon, wire.TypeMCPServicesChanged)
		listed := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesList, nil)
		mcpCheck.Contains(t, string(listed.Data), "mosaic_read_more")
		serveSignedAddonFixture(t, app, "builtin", "1.2.0", "", addonFixtureOptions{prefix: "mosaicnext", tools: tools})
		_, err = app.upgradeAddon(t.Context(), "user-alice", install.ID, "1.2.0", "", false)
		mcpCheck.Equal(t, "plugin_preview_stale", mcpFailureCode(err))
		_, err = app.upgradeAddon(t.Context(), "user-alice", install.ID, "1.2.0", "", true)
		mcpCheck.NoError(t, err)
		groupAwaitFrame(t, daemon, wire.TypeMCPServicesChanged)
		listed = mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesList, nil)
		mcpCheck.Contains(t, string(listed.Data), "mosaicnext_read_more")
		mcpCheck.NotContains(t, string(listed.Data), "mosaic_read_more")
		current, err := app.addonService(t.Context(), install.ID)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, addonServiceID("user-alice", addonDefaultKey("mosaic")), current.ID)
		mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", install.ID, "web"))
		app.addonDefaults = []string{"mosaic"}
		app.installAddonDefaults(t.Context(), "user-alice")
		_, err = app.addonInstallNamed(t.Context(), "user", "user-alice", "mosaic")
		mcpCheck.ErrorIs(t, err, sql.ErrNoRows)
	})

	t.Run("C6 private state boundary isolation and cleanup", func(t *testing.T) {
		policy := &mcpTestPolicy{RelayPlugin: frameTestPlugin{name: "app-state-policy"}, scopes: map[string]ext.MCPScope{
			"user-alice": {Active: true, TeamID: "team-T", TeamLayer: true},
			"user-bob":   {Active: true, TeamID: "team-T", TeamLayer: true},
		}}
		stateApp, stateRouter, _ := setupMCP(t, policy)
		view := []byte(`<!doctype html><html><body>state</body></html>`)
		decl := `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"状态","en":"State"}}],"entry":"main","uses":["self:*"]}`
		serveSignedAddonFixture(t, stateApp, "official", "1.0.0", "", addonFixtureOptions{name: "stateapp", prefix: "stateapp",
			protocol: "1.1", servers: `{}`, tools: `{}`, app: decl, views: map[string][]byte{"com.lumenlan.kite/ui/main.html": view}})
		preview, err := stateApp.inspectAddon(t.Context(), "user-alice", addonInstallInput{Name: "stateapp", Scope: "team", ScopeID: "team-T"})
		mcpCheck.NoError(t, err)
		installed, err := stateApp.installAddon(t.Context(), mcpCaller{member: "user-alice", via: "web"}, addonInstallInput{
			InspectID: preview.InspectID, PreviewHash: preview.PreviewHash, Scope: "team", ScopeID: "team-T",
			RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "state-team",
		})
		mcpCheck.NoError(t, err)
		id := installed.Plugin.InstallID
		awaitAddonActive(t, stateApp, id)
		alice, bob := relaytestHTTP(stateRouter, "alice"), relaytestHTTP(stateRouter, "bob")
		statePath := "/v1/apps/" + id + "/state/main"
		value := strings.Repeat("x", 65534)
		ok := alice.Request(http.MethodPut, statePath, map[string]any{"state": value})
		mcpCheck.Equal(t, http.StatusOK, ok.Code, ok.Body.String())
		var got wire.AppStateView
		mcpCheck.NoError(t, json.Unmarshal(alice.Request(http.MethodGet, statePath, nil).Body.Bytes(), &got))
		var gotValue string
		mcpCheck.NoError(t, json.Unmarshal(got.State, &gotValue))
		mcpCheck.Equal(t, value, gotValue)
		mcpCheck.Equal(t, 65536, got.MaxBytes)
		tooLarge := alice.Request(http.MethodPut, statePath, map[string]any{"state": strings.Repeat("x", 65535)})
		mcpCheck.Equal(t, http.StatusRequestEntityTooLarge, tooLarge.Code)
		mcpCheck.Contains(t, tooLarge.Body.String(), "app_state_too_large")
		bobPut := bob.Request(http.MethodPut, statePath, map[string]any{"state": map[string]any{"bob": true}})
		mcpCheck.Equal(t, http.StatusOK, bobPut.Code, bobPut.Body.String())
		var bobState, aliceState wire.AppStateView
		mcpCheck.NoError(t, json.Unmarshal(bob.Request(http.MethodGet, statePath, nil).Body.Bytes(), &bobState))
		mcpCheck.NoError(t, json.Unmarshal(alice.Request(http.MethodGet, statePath, nil).Body.Bytes(), &aliceState))
		mcpCheck.Contains(t, string(bobState.State), `"bob":true`)
		var aliceValue string
		mcpCheck.NoError(t, json.Unmarshal(aliceState.State, &aliceValue))
		mcpCheck.Equal(t, value, aliceValue)
		disabled := relaytestHTTP(stateRouter, "alice").Request(http.MethodPost, "/v1/plugins/"+id+":set-state", gin.H{"state": "disabled"})
		mcpCheck.Equal(t, http.StatusOK, disabled.Code, disabled.Body.String())
		mcpCheck.Equal(t, http.StatusOK, alice.Request(http.MethodGet, statePath, nil).Code)
		mcpCheck.NoError(t, stateApp.uninstallAddon(t.Context(), "user-alice", id, "web"))
		var rows int
		mcpCheck.NoError(t, stateApp.addons.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM addon_app_state WHERE install_id=?", id).Scan(&rows))
		mcpCheck.Equal(t, 0, rows)
		_, err = stateApp.addons.db.ExecContext(t.Context(), "INSERT INTO addon_app_state (owner, install_id, view, body, bytes, updated_at_ms) VALUES ('user-alice','ad_purge','main','{}',2,0)")
		mcpCheck.NoError(t, err)
		mcpCheck.NoError(t, stateApp.mcp.store.purgeOwner(t.Context(), "user-alice"))
		mcpCheck.NoError(t, stateApp.addons.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM addon_app_state WHERE owner='user-alice'").Scan(&rows))
		mcpCheck.Equal(t, 0, rows)
	})

	t.Run("an app brings its dependencies", testAppDependencies)
	t.Run("dependencies pick releases this core can run", testDependencyCorePicks)
	t.Run("a team app needs each member's account", testTeamAppDependencies)

	t.Run("C11 local app immediate errors keep bytes off relay", func(t *testing.T) {
		localApp, localRouter, localDaemon := setupMCP(t)
		view := []byte(`<!doctype html><html><body>local view</body></html>`)
		const viewFile = "com.lumenlan.kite/ui/main.html"
		pluginJSON := `{"name":"localapp","version":"1.0.0","extensions":{"com.lumenlan.kite":{
			"protocol":"1.1","toolPrefix":"localapp","displayName":{"en":"Local App"},"category":"other","tools":{},
			"app":{"views":[{"name":"main","file":"` + viewFile + `","title":{"zh":"本地","en":"Local"}}],"entry":"main","uses":["self:*"],"nav":{"default":"shown"}}}}}`
		mcpJSON := `{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{}}`
		viewSum := sha256.Sum256(view)
		pkgSum := sha256.Sum256([]byte(pluginJSON + mcpJSON))
		viewSHA, pkgSHA := hex.EncodeToString(viewSum[:]), hex.EncodeToString(pkgSum[:])
		const machine, folder = "m-mcp-fixture", "/tmp/localapp"
		localDaemon.addonHost = &wire.AddonHostHello{Platform: "linux-amd64"}
		localDaemon.addonLocalCap, localDaemon.addonAppCap = true, true
		web := relaytestHTTP(localRouter, "alice")
		await := func(do func() *httptest.ResponseRecorder) *httptest.ResponseRecorder {
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- do() }()
			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()
			for {
				select {
				case msg := <-localDaemon.send:
					switch msg.json.Type {
					case wire.TypeAddonPack:
						var req wire.AddonPack
						mcpCheck.NoError(t, msg.json.Decode(&req))
						localApp.handleDaemonConnectionFrame(machine, localDaemon, mustFrame(t, wire.TypeAddonPacked, wire.AddonPacked{
							ReqID: req.ReqID, Sha256: pkgSHA, Size: int64(len(view)), PluginJSON: pluginJSON, MCPJSON: mcpJSON,
							Views: []wire.AddonPackedView{{File: viewFile, Sha256: viewSHA, Bytes: len(view)}},
						}))
					case wire.TypeAddonViewGet:
						var req wire.AddonViewGet
						mcpCheck.NoError(t, msg.json.Decode(&req))
						mcpCheck.Equal(t, pkgSHA, req.PkgSha256)
						mcpCheck.Equal(t, viewFile, req.File)
						mcpCheck.Equal(t, viewSHA, req.Sha256)
						localApp.handleDaemonConnectionFrame(machine, localDaemon, mustFrame(t, wire.TypeAddonView,
							wire.AddonView{ReqID: req.ReqID, Ok: true, BodyB64: base64.StdEncoding.EncodeToString(view)}))
					}
				case reply := <-done:
					return reply
				case <-timer.C:
					t.Fatal("local addon request timed out")
				}
			}
		}
		inspected := await(func() *httptest.ResponseRecorder {
			return web.Request(http.MethodPost, "/v1/plugins/inspect", gin.H{"path": folder, "machineId": machine})
		})
		mcpCheck.Equal(t, http.StatusOK, inspected.Code, inspected.Body.String())
		var preview wire.PluginInstallPreview
		mcpCheck.NoError(t, json.Unmarshal(inspected.Body.Bytes(), &preview))
		installed := await(func() *httptest.ResponseRecorder {
			return web.Request(http.MethodPost, "/v1/plugins", addonInstallInput{
				InspectID: preview.InspectID, PreviewHash: preview.PreviewHash, IdempotencyKey: "local-real",
			})
		})
		mcpCheck.Equal(t, http.StatusOK, installed.Code, installed.Body.String())
		var result wire.PluginInstallResult
		mcpCheck.NoError(t, json.Unmarshal(installed.Body.Bytes(), &result))
		mcpCheck.True(t, result.Plugin != nil)
		id := result.Plugin.InstallID
		defer func() {
			mcpCheck.NoError(t, localApp.uninstallAddon(context.WithoutCancel(t.Context()), "user-alice", id, "web"))
		}()
		awaitAddonActive(t, localApp, id)
		loaded, err := localApp.addons.getInstall(t.Context(), id)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, machine, addonLocalMachineFromInstall(loaded))
		record, found := localApp.appViewRecord(loaded, "main")
		mcpCheck.True(t, found)
		mcpCheck.Equal(t, viewFile, record.File)
		mcpCheck.Equal(t, viewSHA, record.Sha256)
		var stored int
		mcpCheck.NoError(t, localApp.addons.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM addon_ui_views WHERE sha256=?", viewSHA).Scan(&stored))
		mcpCheck.Equal(t, 0, stored)
		drain(localDaemon)
		ticketReply := await(func() *httptest.ResponseRecorder {
			return web.Request(http.MethodPost, "/v1/apps/"+id+"/views/main:open", nil)
		})
		mcpCheck.Equal(t, http.StatusOK, ticketReply.Code, ticketReply.Body.String())
		var ticket wire.AppViewTicket
		mcpCheck.NoError(t, json.Unmarshal(ticketReply.Body.Bytes(), &ticket))
		doc := relaytestHTTP(localRouter, "").Request(http.MethodGet, ticket.URL, nil)
		mcpCheck.Equal(t, http.StatusOK, doc.Code)
		mcpCheck.Equal(t, string(view), doc.Body.String())
		mcpCheck.NoError(t, localApp.addons.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM addon_ui_views WHERE sha256=?", viewSHA).Scan(&stored))
		mcpCheck.Equal(t, 0, stored)
		localDaemon.addonAppCap = false
		drain(localDaemon)
		old := await(func() *httptest.ResponseRecorder {
			return web.Request(http.MethodPost, "/v1/apps/"+id+"/views/main:open", nil)
		})
		mcpCheck.Equal(t, http.StatusConflict, old.Code, old.Body.String())
		mcpCheck.Contains(t, old.Body.String(), "app_machine_update_required")
		mcpCheck.Len(t, collectDaemonFrames(localDaemon), 0)
		localDaemon.addonAppCap = true
		localApp.hub.removeDaemon(machine, localDaemon)
		offline := await(func() *httptest.ResponseRecorder {
			return web.Request(http.MethodPost, "/v1/apps/"+id+"/views/main:open", nil)
		})
		mcpCheck.Equal(t, http.StatusConflict, offline.Code, offline.Body.String())
		mcpCheck.Contains(t, offline.Body.String(), "app_machine_offline")
		mcpCheck.Len(t, collectDaemonFrames(localDaemon), 0)
	})
}

const cloudPackageServer = `#!/bin/sh
while IFS= read -r line; do
  case "$line" in '{"jsonrpc":"2.0","id":'*) ;; *) continue ;; esac
  id=${line#*'"id":'}; id=${id%%,*}
  case "$line" in
    *'"method":"tools/list"'*) result='{"tools":[{"name":"read","inputSchema":{"type":"object"}}]}' ;;
    *'"method":"tools/call"'*) result='{"content":[{"type":"text","text":"from the platform package"}]}' ;;
    *) result='{"protocolVersion":"2025-06-18"}' ;;
  esac
  printf '{"jsonrpc":"2.0","id":%s,"result":%s}\n' "$id" "$result"
done
`

// testCloudPlatformPackage prepares and calls through the real cloud runner,
// which checks a call's digest against the package it prepares.
func testCloudPlatformPackage(t *testing.T) {
	app, _, daemon := setupMCP(t)
	runner := newPluginRunner("fixture-runner-token", t.TempDir())
	t.Cleanup(func() { _ = runner.host.Close() })
	var hold atomic.Bool
	preparing, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release)
	app.addonRunner.Store(&addonRunnerClient{url: "http://127.0.0.1:8790", token: "fixture-runner-token",
		http: &http.Client{Transport: opsTestTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/v1/prepare" && hold.CompareAndSwap(true, false) {
				close(preparing)
				<-resume
			}
			reply := httptest.NewRecorder()
			runner.routes().ServeHTTP(reply, r)
			return reply.Result(), nil
		})}})
	serveSignedAddonFixture(t, app, "official", "1.0.0", "", addonFixtureOptions{name: "cloudpkg", prefix: "cloudpkg",
		platform: addonRunnerPlatform, servers: `{"mosaic":{"type":"stdio","command":"./bin/server"}}`, native: cloudPackageServer})
	runner.app.addons.download = app.addons.download
	input := addonInstallInput{Name: "cloudpkg", RunOn: wire.PluginRunOn{Kind: "cloud"}, IdempotencyKey: "cloudpkg"}
	preview, err := app.inspectAddon(t.Context(), "user-alice", input)
	mcpCheck.NoError(t, err)
	input.PreviewHash = preview.PreviewHash
	daemon.mcpServicesCap = true
	installed, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, input)
	mcpCheck.NoError(t, err)
	id := installed.Plugin.InstallID
	defer func() { mcpCheck.NoError(t, app.uninstallAddon(t.Context(), "user-alice", id, "web")) }()
	awaitAddonActive(t, app, id)
	called := mcpTestCall(t, app, daemon, "s-mcp-fixture", wire.MethodMCPServicesCall, wire.MCPServicesCall{Name: "cloudpkg_read"})
	mcpCheck.Equal(t, "", called.ErrorCode)
	mcpCheck.Contains(t, string(called.Data), "from the platform package")
	// The runner comes back while an update is being prepared on it.
	serveSignedAddonFixture(t, app, "official", "1.1.0", "", addonFixtureOptions{name: "cloudpkg", prefix: "cloudpkg",
		platform: addonRunnerPlatform, servers: `{"mosaic":{"type":"stdio","command":"./bin/server"}}`, native: cloudPackageServer})
	runner.app.addons.download = app.addons.download
	hold.Store(true)
	_, err = app.upgradeAddon(t.Context(), "user-alice", id, "1.1.0", "", true)
	mcpCheck.NoError(t, err)
	<-preparing
	before, err := app.addons.getInstall(t.Context(), id)
	mcpCheck.NoError(t, err)
	app.addons.runnerHealthy = false
	mcpCheck.True(t, app.checkAddonRunner(t.Context(), time.Now()))
	pending, err := app.addons.getInstall(t.Context(), id)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "1.1.0", pending.PendingVersion.String, pending.Code.String)
	mcpCheck.Equal(t, before.PrepareID.String, pending.PrepareID.String, "the runner was asked a second time")
	release()
	for deadline := time.Now().Add(10 * time.Second); pending.Version != "1.1.0"; time.Sleep(20 * time.Millisecond) { // poll-ok: the installed version
		if time.Now().After(deadline) {
			t.Fatal("the update did not finish", pending.Code.String)
		}
		pending, err = app.addons.getInstall(t.Context(), id)
		mcpCheck.NoError(t, err)
	}
}

// testPackedFolderProgram: a folder's one package is what its computer runs,
// while another source's "any" package is never taken for a program.
func testPackedFolderProgram(t *testing.T) {
	app, router, daemon := setupMCP(t)
	const machine, servers = "m-mcp-fixture", `{"mosaic":{"type":"stdio","command":"./bin/server"}}`
	daemon.addonHost = &wire.AddonHostHello{Platform: "linux-amd64"}
	daemon.addonLocalCap, daemon.mcpServicesCap = true, true
	content := "first"
	sha := func() string { sum := sha256.Sum256([]byte(content)); return hex.EncodeToString(sum[:]) }
	prepares, stops := make(chan wire.AddonPrepare, 4), make(chan wire.AddonStop, 8)
	invoked, done := make(chan string, 1), make(chan struct{})
	t.Cleanup(func() { close(done) })
	reply := func(typ wire.Type, body any) {
		app.handleDaemonConnectionFrame(machine, daemon, mustFrame(t, typ, body))
	}
	go func() { // the computer
		for {
			select {
			case <-done:
				return
			case msg := <-daemon.send:
				var pack wire.AddonPack
				var prepare wire.AddonPrepare
				var invoke wire.AddonInvoke
				var stop wire.AddonStop
				switch {
				case msg.json.Type == wire.TypeAddonPack && msg.json.Decode(&pack) == nil:
					reply(wire.TypeAddonPacked, wire.AddonPacked{ReqID: pack.ReqID, Sha256: sha(), Size: 1, MCPJSON: `{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":` + servers + `}`,
						PluginJSON: `{"name":"folderbin","version":"1.0.0","extensions":{"com.lumenlan.kite":{"protocol":"1.0","toolPrefix":"folderbin",
							"displayName":{"en":"Folder"},"category":"other","tools":{"read":{"risk":"read","label":{"en":"Read"}}}}}}`})
				case msg.json.Type == wire.TypeAddonPrepare && msg.json.Decode(&prepare) == nil:
					prepares <- prepare
				case msg.json.Type == wire.TypeAddonInvoke && msg.json.Decode(&invoke) == nil:
					invoked <- invoke.PackageSha256
					reply(wire.TypeAddonResult, wire.AddonResult{ReqID: invoke.ReqID, Result: json.RawMessage(`{"content":[]}`)})
				case msg.json.Type == wire.TypeAddonStop && msg.json.Decode(&stop) == nil:
					stops <- stop
				}
			}
		}
	}()
	prepared := func() (prepare wire.AddonPrepare) {
		select {
		case prepare = <-prepares:
			mcpCheck.Equal(t, sha(), prepare.Artifact.SHA256)
		case <-time.After(5 * time.Second):
			t.Fatal("the computer was never asked to prepare")
		}
		return prepare
	}
	stopped := func(id, digest string) {
		select {
		case stop := <-stops:
			mcpCheck.Equal(t, wire.AddonStop{InstallID: id, Version: "1.0.0", PackageSha256: digest}, stop)
		case <-time.After(5 * time.Second):
			t.Fatal("nothing was stopped")
		}
	}
	web := relaytestHTTP(router, "alice")
	install := func(source gin.H, key string) wire.PluginView {
		var preview wire.PluginInstallPreview
		mcpCheck.NoError(t, json.Unmarshal(web.Request(http.MethodPost, "/v1/plugins/inspect", source).Body.Bytes(), &preview))
		response := web.Request(http.MethodPost, "/v1/plugins", addonInstallInput{InspectID: preview.InspectID,
			PreviewHash: preview.PreviewHash, IdempotencyKey: key, RunOn: wire.PluginRunOn{Kind: "machine", MachineID: machine}})
		var result wire.PluginInstallResult
		mcpCheck.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
		if result.Plugin == nil {
			t.Fatalf("install: %s", response.Body)
		}
		t.Cleanup(func() {
			mcpCheck.NoError(t, app.uninstallAddon(context.Background(), "user-alice", result.Plugin.InstallID, "web"))
		})
		return *result.Plugin
	}
	plugin := install(gin.H{"path": "/tmp/folderbin", "machineId": machine}, "folderbin")
	ready := func(prepare wire.AddonPrepare) {
		reply(wire.TypeAddonReady, wire.AddonReady{InstallID: prepare.InstallID, PrepareID: prepare.PrepareID, Version: prepare.Version,
			PackageSha256: prepare.Artifact.SHA256, Tools: map[string]json.RawMessage{"mosaic": json.RawMessage(`{"tools":[{"name":"read","inputSchema":{"type":"object"}}]}`)}})
	}
	call := func() {
		response := web.Request(http.MethodPost, "/v1/ops/calls", gin.H{"serviceId": plugin.ServiceID, "tool": "read", "arguments": gin.H{}})
		select {
		case digest := <-invoked:
			mcpCheck.Equal(t, sha(), digest)
		default:
			t.Fatalf("the computer was not called: %s", response.Body)
		}
	}
	ready(prepared())
	awaitAddonActive(t, app, plugin.InstallID)
	call()
	// Its files are on this computer alone: it runs nowhere else, and can come back from where it was moved to.
	other := seedOwnedMachine(app, "user-alice", "m-folder-other", "")
	other.addonHost = daemon.addonHost
	drain(other)
	setRunOn := func(runOn gin.H) *httptest.ResponseRecorder {
		return web.Request(http.MethodPost, "/v1/plugins/"+plugin.InstallID+":set-state", gin.H{"state": "active", "runOn": runOn})
	}
	before, err := app.addons.getInstall(t.Context(), plugin.InstallID)
	mcpCheck.NoError(t, err)
	for _, runOn := range []gin.H{{"kind": "machine", "machineId": "m-folder-other"}, {"kind": "cloud"}} {
		refused := setRunOn(runOn)
		mcpCheck.Contains(t, refused.Body.String(), "plugin_run_location_not_allowed")
		after, err := app.addons.getInstall(t.Context(), plugin.InstallID)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, before, after)
	}
	mcpCheck.Len(t, collectDaemonFrames(other), 0)
	mcpCheck.Equal(t, 0, len(stops)+len(prepares))
	moved := before
	moved.RunMachineID = mcpNullableString("m-folder-other")
	mcpCheck.NoError(t, app.addons.updateInstall(t.Context(), moved, before.UpdatedAtMS, nil))
	back := setRunOn(gin.H{"kind": "machine", "machineId": machine})
	mcpCheck.Equal(t, http.StatusOK, back.Code, back.Body.String())
	mcpCheck.Contains(t, back.Body.String(), `"fromMachineId":"m-mcp-fixture"`)
	var left wire.AddonStop
	mcpCheck.NoError(t, groupAwaitFrame(t, other, wire.TypeAddonStop).Decode(&left))
	mcpCheck.Equal(t, wire.AddonStop{InstallID: plugin.InstallID, Remove: true}, left)
	ready(prepared())
	awaitAddonActive(t, app, plugin.InstallID)
	call()
	old := sha()
	check := func() (view wire.PluginView) {
		response := web.Request(http.MethodPost, "/v1/plugins/"+plugin.InstallID+":check-update", nil)
		mcpCheck.Equal(t, http.StatusOK, response.Code, response.Body.String())
		mcpCheck.NoError(t, json.Unmarshal(response.Body.Bytes(), &view))
		return view
	}
	// Checking a folder install also reads the directory, where its dependencies
	// come from; a directory that does not answer changes nothing.
	var directoryReads atomic.Int32
	indexURL, download := app.cfg.addonIndexURL, app.addons.download
	app.cfg.addonIndexURL = "https://directory.invalid/index.json"
	app.addons.download = &http.Client{Transport: opsTestTransport(func(*http.Request) (*http.Response, error) {
		directoryReads.Add(1)
		return nil, errors.New("fixture directory unavailable")
	})}
	// A folder is offered again when its contents changed under the same version.
	mcpCheck.Equal(t, "", check().AvailableVersion)
	mcpCheck.Equal(t, int32(1), directoryReads.Load())
	app.cfg.addonIndexURL, app.addons.download = indexURL, download
	content = "second"
	offered := check()
	mcpCheck.Equal(t, "1.0.0", offered.AvailableVersion)
	response := web.Request(http.MethodPost, "/v1/plugins/"+plugin.InstallID+":upgrade", gin.H{"version": "1.0.0", "previewHash": offered.AvailablePreviewHash})
	mcpCheck.Equal(t, http.StatusOK, response.Code, response.Body.String())
	mcpCheck.Contains(t, response.Body.String(), `"upgrading":true`)
	ready(prepared())
	stopped(plugin.InstallID, old)
	call()
	current := content
	// Put back to what is installed: nothing to offer, through either entrance.
	content = "edited"
	stale := check()
	mcpCheck.False(t, stale.Upgrading)
	content = current
	response = web.Request(http.MethodPost, "/v1/plugins/"+plugin.InstallID+":upgrade", gin.H{"version": "1.0.0", "previewHash": stale.AvailablePreviewHash})
	mcpCheck.Equal(t, http.StatusConflict, response.Code, response.Body.String())
	offer := func() string {
		stored, err := app.addons.getInstall(t.Context(), plugin.InstallID)
		mcpCheck.NoError(t, err)
		return stored.AvailableVersion.String
	}
	mcpCheck.Equal(t, "", offer())
	content = "edited"
	check()
	content = current
	_, err = app.openAddonChange(t.Context(), mcpCaller{member: "user-alice"}, sessiontools.UpgradePlugin,
		addonChangeInput{InstallID: plugin.InstallID, Version: "1.0.0", Reason: "reread"})
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "", offer())
	content = "third"
	_, err = app.upgradeAddon(t.Context(), "user-alice", plugin.InstallID, "1.0.0", "", true)
	mcpCheck.NoError(t, err)
	prepare := prepared()
	reply(wire.TypeAddonFailed, wire.AddonFailed{InstallID: prepare.InstallID, PrepareID: prepare.PrepareID, Version: prepare.Version,
		PackageSha256: prepare.Artifact.SHA256, Code: "plugin_start_failed"})
	stopped(plugin.InstallID, prepare.Artifact.SHA256)
	content = current
	call()
	content = "fourth"
	_, err = app.upgradeAddon(t.Context(), "user-alice", plugin.InstallID, "1.0.0", "", true)
	mcpCheck.NoError(t, err)
	prepare = prepared()
	app.sweepAddonPreparations(t.Context(), time.Now().Add(61*time.Minute)) // the computer never answers
	stopped(plugin.InstallID, prepare.Artifact.SHA256)
	content = current
	call()
	// An "any" package from an address holds no program.
	origin := serveAddonFixture(t, app, "1.0.0", "", nil, addonFixtureOptions{name: "anyonly", prefix: "anyonly", servers: servers})
	refused := install(gin.H{"url": origin}, "anyonly")
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		stored, err := app.addons.getInstall(t.Context(), refused.InstallID)
		mcpCheck.NoError(t, err)
		if stored.State != "installing" || time.Now().After(deadline) {
			mcpCheck.Equal(t, "failed plugin_package_mismatch", stored.State+" "+stored.Code.String)
			break
		}
	}
	mcpCheck.Len(t, prepares, 0)
}

// testCoreCompatibleUpdates: an installed plugin is offered the newest release
// this core can run even when a newer-core release exists; only when none is
// newer does the newer-core release name the core and withdraw the offer.
func testCoreCompatibleUpdates(t *testing.T) {
	product := buildVersion
	t.Cleanup(func() { buildVersion = product })
	buildVersion = "v0.56.0"
	app, router, _ := setupMCP(t)
	app.readBuildInfo = func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Main: debug.Module{Path: coreModulePath}}, true
	}
	publish := func(version, minCore string) {
		t.Helper()
		fixture := b7BuiltinAppFixture("action-insights", "actioninsights", "action_insights")
		fixture.minCore = minCore
		serveSignedAddonFixture(t, app, "builtin", version, `,"description":{"en":"Builtin","zh":"内置"}`, fixture)
	}
	publish("1.0.0", "0.56.0")
	installed, err := installByName(t, app, "action-insights", "corepick-100")
	mcpCheck.NoError(t, err)
	if installed.Plugin == nil {
		t.Fatal("action-insights 1.0.0 was not installed")
	}
	id := installed.Plugin.InstallID
	awaitAddonActive(t, app, id)
	publish("1.1.0", "0.56.0")
	publish("1.2.0", "0.57.0")
	web := relaytestHTTP(router, "alice")
	path := "/v1/plugins/" + id
	reply := web.Request(http.MethodPost, path+":check-update", gin.H{})
	mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
	var checked wire.PluginView
	mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &checked))
	mcpCheck.Equal(t, "1.1.0", checked.AvailableVersion)
	app.refreshOfficialAddonUpdates(t.Context(), app.addons.catalog.index)
	updated := b7AwaitAddonVersion(t, app, id, "1.1.0")
	mcpCheck.Equal(t, "1.1.0", updated.Version)

	app.addons.mu.Lock()
	next := *app.addons.catalog.index
	next.Plugins = nil
	for _, release := range app.addons.catalog.index.Plugins {
		if release.Name == "action-insights" && release.Version == "1.2.0" {
			next.Plugins = append(next.Plugins, release)
		}
	}
	app.addons.catalog.index = &next
	app.addons.mu.Unlock()
	offer := func(version string) {
		t.Helper()
		stored, err := app.addons.getInstall(t.Context(), id)
		mcpCheck.NoError(t, err)
		previous := stored.UpdatedAtMS
		stored.UpdatedAtMS = mcpNow()
		stored.AvailableVersion = mcpNullableString(version)
		stored.AvailableDiff = json.RawMessage(`{}`)
		mcpCheck.NoError(t, app.addons.updateInstall(t.Context(), stored, previous, nil))
	}
	offer("1.2.0")
	reply = web.Request(http.MethodPost, path+":check-update", gin.H{})
	mcpCheck.Equal(t, http.StatusUnprocessableEntity, reply.Code, reply.Body.String())
	mcpCheck.Contains(t, reply.Body.String(), `"code":"plugin_protocol_unsupported"`)
	mcpCheck.Contains(t, reply.Body.String(), `"needCore":"0.57.0"`)
	stored, err := app.addons.getInstall(t.Context(), id)
	mcpCheck.NoError(t, err)
	mcpCheck.False(t, stored.AvailableVersion.Valid)
	mcpCheck.Equal(t, "1.1.0", stored.Version)
	offer("1.2.0")
	app.refreshOfficialAddonUpdates(t.Context(), app.addons.catalog.index)
	stored, err = app.addons.getInstall(t.Context(), id)
	mcpCheck.NoError(t, err)
	mcpCheck.False(t, stored.AvailableVersion.Valid)
	mcpCheck.Equal(t, "1.1.0", stored.Version)
}

// testOfficialUpdateFromDirectory follows the web page: check, then update with
// the hash the check returned.
func testOfficialUpdateFromDirectory(t *testing.T) {
	app, router, daemon := setupMCP(t)
	t.Cleanup(func() { _, _ = app.addons.db.Exec("DELETE FROM addon_index_state") })
	_, _ = app.addons.db.Exec("DELETE FROM addon_revocations WHERE name='atlas'")
	t.Cleanup(func() { _, _ = app.addons.db.Exec("DELETE FROM addon_revocations WHERE name='atlas'") })
	public, private, err := ed25519.GenerateKey(rand.Reader)
	mcpCheck.NoError(t, err)
	web := &signInCase{t: t, router: router}
	app.cfg.addonIndexURL = "https://plugins.lumenlan.com/index.json"
	var reads atomic.Int32
	var down atomic.Bool
	// publish adds a version to the directory; this relay only learns of it by reading.
	publish := func(version, prefix string, minCore ...string) {
		known := app.addons.catalog.index
		serveSignedAddonFixture(t, app, "official", version, "", addonFixtureOptions{name: "atlas", prefix: prefix, minCore: strings.Join(minCore, "")})
		next := *app.addons.catalog.index
		next.GeneratedAt = time.Now().UTC().Add(time.Duration(len(next.Plugins)) * time.Second)
		said := []addon.Summary{}
		for _, release := range next.Plugins {
			if summary, found := next.Summary(release.Name, release.Version); found {
				said = append(said, summary)
			}
		}
		body, err := json.Marshal(struct {
			addon.Index
			Summaries []addon.Summary `json:"summaries"`
		}{next, said})
		mcpCheck.NoError(t, err)
		signature, err := json.Marshal(gin.H{"keyId": "directory", "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(private, body))})
		mcpCheck.NoError(t, err)
		app.addons.catalog.keys = append(app.addons.catalog.keys, addonsig.Key{ID: "directory", Public: public})
		if known != nil {
			app.addons.catalog.index = known
		}
		packages := app.addons.download.Transport
		app.addons.download = &http.Client{Transport: opsTestTransport(func(req *http.Request) (*http.Response, error) {
			reply := body
			switch req.URL.Path {
			case "/index.json":
				reads.Add(1)
				if down.Load() {
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
				}
			case "/index.json.sig":
				reply = signature
			default:
				return packages.RoundTrip(req)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(reply))}, nil
		})}
	}
	publish("1.0.0", "atlas")
	var preview wire.PluginInstallPreview
	mcpCheck.NoError(t, json.Unmarshal([]byte(web.do("alice", http.MethodPost, "/v1/plugins/inspect", gin.H{"name": "atlas"}, http.StatusOK)), &preview))
	plugin := installAddonFixture(t, app, router, "alice", addonInstallInput{InspectID: preview.InspectID, PreviewHash: preview.PreviewHash,
		RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "atlas"})
	path := "/v1/plugins/" + plugin.InstallID
	view := func(method, path string) (out wire.PluginView) {
		t.Helper()
		mcpCheck.NoError(t, json.Unmarshal([]byte(web.do("alice", method, path, nil, http.StatusOK)), &out))
		return out
	}
	later := func() { app.addons.directory.at = time.Time{} } // the shared read has aged
	publish("1.1.0", "atlas")
	// A read that ends after one that got a newer directory changes nothing.
	older := app.addons.catalog.index
	newer := *older
	newer.GeneratedAt = time.Now().Add(time.Hour)
	app.addons.catalog.index = &newer
	mcpCheck.NoError(t, app.refreshAddonIndex(t.Context(), nil, app.addons.catalog.keys))
	mcpCheck.True(t, app.addons.catalog.index == &newer, "an older directory replaced a newer one")
	mcpCheck.Equal(t, "", view(http.MethodGet, path).AvailableVersion)
	app.addons.catalog.index = older
	reads.Store(0)
	// Turned off while the check is reading: the check shows that.
	asked := countAddonReads(app)
	packages := app.addons.download.Transport
	var once sync.Once
	app.addons.download.Transport = opsTestTransport(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/details/") {
			once.Do(func() { web.do("alice", http.MethodPost, path+":set-state", gin.H{"state": "disabled"}, http.StatusOK) })
		}
		return packages.RoundTrip(req)
	})
	mcpCheck.Equal(t, "disabled", view(http.MethodPost, path+":check-update").State)
	web.do("alice", http.MethodPost, path+":set-state", gin.H{"state": "active"}, http.StatusOK)
	awaitAddonActive(t, app, plugin.InstallID)
	for range 2 { // clicks in a row read the directory once
		mcpCheck.Equal(t, "1.1.0", view(http.MethodPost, path+":check-update").AvailableVersion)
	}
	mcpCheck.Equal(t, int32(1), reads.Load())
	mcpCheck.True(t, asked.details.Load() == 1 && asked.packages.Load() == 0, "checking downloaded a package", asked.counts())
	// Without the directory a known update can still be installed, but "nothing newer" is not claimed.
	down.Store(true)
	later()
	found := view(http.MethodPost, path+":check-update")
	mcpCheck.Equal(t, int32(2), reads.Load())
	// Checking again while the update is being prepared does not get in its way.
	upstream := app.mcp.upstream.outbound.client.Transport
	preparing, checked := make(chan struct{}), make(chan struct{})
	var hold sync.Once
	app.mcp.upstream.outbound.client.Transport = opsTestTransport(func(req *http.Request) (*http.Response, error) {
		hold.Do(func() { close(preparing); <-checked })
		return upstream.RoundTrip(req)
	})
	web.do("alice", http.MethodPost, path+":upgrade", gin.H{"version": found.AvailableVersion, "previewHash": found.AvailablePreviewHash}, http.StatusOK)
	<-preparing
	view(http.MethodPost, path+":check-update")
	close(checked)
	for deadline := time.Now().Add(10 * time.Second); view(http.MethodGet, path).Version != "1.1.0"; time.Sleep(20 * time.Millisecond) { // poll-ok: the installed version
		if time.Now().After(deadline) {
			t.Fatal("the update did not finish")
		}
	}
	mcpCheck.Equal(t, int32(1), asked.packages.Load(), "updating reads the package once")
	mcpCheck.Contains(t, web.do("alice", http.MethodPost, path+":check-update", nil, http.StatusServiceUnavailable), "plugin_unavailable")
	down.Store(false)
	// A failed read is shared only briefly: the directory is asked again.
	app.addons.directory.at = time.Now().Add(-addonDirectoryRetry)
	mcpCheck.Equal(t, "", view(http.MethodPost, path+":check-update").AvailableVersion)
	// A new prefix that another plugin holds is still refused.
	official := app.addons.download
	origin := serveAddonFixture(t, app, "1.0.0", "", nil, addonFixtureOptions{name: "charts", prefix: "charts"})
	installAddonFixture(t, app, router, "alice", previewAddonFixture(t, router, origin, "charts"))
	app.addons.download = official
	publish("1.2.0", "charts")
	later()
	mcpCheck.Contains(t, web.do("alice", http.MethodPost, path+":check-update", nil, http.StatusConflict), "plugin_prefix_taken")
	// A version that needs a later core is offered only when no compatible newer
	// release exists; then it reports the core and the earlier offer is withdrawn.
	product := buildVersion
	t.Cleanup(func() { buildVersion = product })
	app.readBuildInfo = func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Main: debug.Module{Path: coreModulePath}}, true
	}
	for _, needs := range []struct {
		offered, version, minCore string
		background                bool
	}{{"1.3.0", "1.4.0", "0.53.0", false}, {"1.5.0", "1.6.0", "v0.53.0", true}} {
		buildVersion = "v0.52.0"
		publish(needs.offered, "atlas")
		later()
		offered := view(http.MethodPost, path+":check-update")
		mcpCheck.Equal(t, needs.offered, offered.AvailableVersion)
		publish(needs.version, "atlas", needs.minCore)
		later()
		if needs.background {
			mcpCheck.NoError(t, app.refreshAddonIndex(t.Context(), nil, app.addons.catalog.keys))
			mcpCheck.Equal(t, needs.offered, view(http.MethodGet, path).AvailableVersion)
		} else {
			mcpCheck.Equal(t, needs.offered, view(http.MethodPost, path+":check-update").AvailableVersion)
		}
		for _, release := range app.addons.catalog.index.Plugins {
			if release.Name == "atlas" && release.Version != needs.version && newerAddonVersion(release.Version, "1.1.0") {
				mcpCheck.NoError(t, app.addons.putRevocation(t.Context(), addonRevocation{Name: "atlas", Version: release.Version, SeenAtMS: mcpNow()}))
			}
		}
		if needs.background {
			mcpCheck.NoError(t, app.refreshAddonIndex(t.Context(), nil, app.addons.catalog.keys))
		} else {
			for _, reply := range []string{
				web.do("alice", http.MethodPost, path+":check-update", nil, http.StatusUnprocessableEntity),
				web.do("alice", http.MethodPost, path+":upgrade", gin.H{"version": needs.version, "previewHash": offered.AvailablePreviewHash}, http.StatusUnprocessableEntity),
				web.do("alice", http.MethodPost, "/v1/plugins/inspect", gin.H{"name": "atlas", "version": needs.version}, http.StatusUnprocessableEntity),
			} {
				mcpCheck.Contains(t, reply, `"needCore":"`+needs.minCore+`"`)
			}
			agent := mcpTestCall(t, app, daemon, "s-mcp-fixture", sessiontools.GetPlugin, gin.H{"name": "atlas", "version": needs.version})
			mcpCheck.Contains(t, string(agent.Detail), "需要把云鸢更新到 0.53.0 或更高")
		}
		mcpCheck.Equal(t, "", view(http.MethodGet, path).AvailableVersion)
		_, err := app.addons.db.ExecContext(t.Context(), "DELETE FROM addon_revocations WHERE name='atlas'")
		mcpCheck.NoError(t, err)
	}
	buildVersion = "v0.53.0-rc1" // a candidate has what its release has
	mcpCheck.Equal(t, "1.6.0", view(http.MethodPost, path+":check-update").AvailableVersion)
	buildVersion = "dev" // a build without a release version is not held back
	mcpCheck.Equal(t, "1.6.0", view(http.MethodPost, path+":check-update").AvailableVersion)
}

// testUpdateBeforeConnecting: a plugin that waits for its account takes a new
// version and goes on waiting; when the update fails it waits as before. Either
// way connecting starts the preparation at once.
func testUpdateBeforeConnecting(t *testing.T) {
	app, router, daemon := setupMCP(t)
	t.Cleanup(func() { _, _ = app.addons.db.Exec("DELETE FROM vault_items WHERE scope_id='user-alice'") })
	daemon.addonHost = &wire.AddonHostHello{Platform: "linux-amd64"}
	web := &signInCase{t: t, router: router}
	awaitPrepare := func(version string) (prepare wire.AddonPrepare) {
		t.Helper()
		mcpCheck.NoError(t, groupAwaitFrame(t, daemon, wire.TypeAddonPrepare).Decode(&prepare))
		mcpCheck.Equal(t, version, prepare.Version)
		return prepare
	}
	ready := func(prepare wire.AddonPrepare) {
		app.recordAddonPrepareReady("m-mcp-fixture", daemon, wire.AddonReady{InstallID: prepare.InstallID, Version: prepare.Version,
			PrepareID: prepare.PrepareID, PackageSha256: prepare.Artifact.SHA256,
			Tools: map[string]json.RawMessage{"near": json.RawMessage(`{"tools":[]}`)}})
	}
	extra := strings.Replace(vaultPluginExtra("mosaic.example"), `"mode":"proxy","hosts":["mosaic.example"]`, `"mode":"service"`, 1)
	for name, final := range map[string]string{"stays": "1.0.0", "moves": "1.1.0"} {
		options := addonFixtureOptions{name: name, prefix: name, protocol: "1.2", platform: "linux-amd64",
			tools:   `{"read":{"risk":"read","server":"far","label":{"en":"Read"}}}`,
			servers: `{"near":{"type":"stdio","command":"./bin/server"},"far":{"type":"streamable-http","url":"https://mosaic.example/mcp"}}`}
		input := previewAddonFixture(t, router, serveAddonFixture(t, app, "1.0.0", extra, nil, options), name)
		input.RunOn = wire.PluginRunOn{Kind: "machine", MachineID: "m-mcp-fixture"}
		web.do("alice", http.MethodPost, "/v1/plugins", input, http.StatusOK)
		prepare := awaitPrepare("1.0.0")
		ready(prepare)
		path := "/v1/plugins/" + prepare.InstallID
		serveAddonFixture(t, app, "1.1.0", extra, nil, options)
		view := func(method, action string) (out wire.PluginView) {
			t.Helper()
			mcpCheck.NoError(t, json.Unmarshal([]byte(web.do("alice", method, path+action, nil, http.StatusOK)), &out))
			return out
		}
		update := func() wire.AddonPrepare { // what the computer is asked to prepare
			t.Helper()
			web.do("alice", http.MethodPost, path+":upgrade", gin.H{"version": "1.1.0", "previewHash": view(http.MethodPost, ":check-update").AvailablePreviewHash}, http.StatusOK)
			mcpCheck.Equal(t, "", view(http.MethodGet, "").Code) // so that the page sees the update end
			return awaitPrepare("1.1.0")
		}
		waits := func(version string) {
			t.Helper()
			now := view(http.MethodGet, "")
			mcpCheck.Equal(t, version+" installing mcp_binding_required", now.Version+" "+now.State+" "+now.Code)
		}
		waits("1.0.0")
		if name == "stays" {
			update()
			app.sweepAddonPreparations(t.Context(), time.Now().Add(11*time.Minute))
			waits("1.0.0")
			app.sweepAddonPreparations(t.Context(), time.Now().Add(30*time.Minute))
			failed := update()
			app.recordAddonPrepareFailure("m-mcp-fixture", daemon, wire.AddonFailed{InstallID: failed.InstallID, Version: failed.Version,
				PrepareID: failed.PrepareID, PackageSha256: failed.Artifact.SHA256, Code: "plugin_start_failed"})
		} else {
			ready(update())
		}
		waits(final)
		// A reconnect has nothing to prepare for it, and a call from the page
		// says what it waits for.
		others, err := app.addons.listHeldInstalls(t.Context(), "m-mcp-fixture")
		mcpCheck.NoError(t, err)
		var inventory wire.AddonInventory
		for _, other := range others {
			if other.ID != prepare.InstallID {
				inventory.Held = append(inventory.Held, wire.AddonHeld{InstallID: other.ID, Version: other.Version})
			}
		}
		app.reconcileMachineAddons("m-mcp-fixture", daemon, inventory)
		waits(final)
		service, err := app.addonService(t.Context(), prepare.InstallID)
		mcpCheck.NoError(t, err)
		called := relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/ops/calls",
			gin.H{"serviceId": service.ID, "tool": "read", "arguments": gin.H{}, "idempotencyKey": "waiting-" + name})
		mcpCheck.Contains(t, called.Body.String(), "mcp_binding_required")
		web.do("alice", http.MethodPost, path+"/connection/secret", gin.H{"methodId": "token", "name": name, "fields": gin.H{"token": "fixture-key"}}, http.StatusOK)
		ready(awaitPrepare(final))
		awaitAddonActive(t, app, prepare.InstallID)
	}
}

func previewAddonFixture(t *testing.T, router *gin.Engine, origin, key string) addonInstallInput {
	t.Helper()
	reply := relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/plugins/inspect", gin.H{"url": origin})
	mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
	var preview wire.PluginInstallPreview
	mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &preview))
	return addonInstallInput{InspectID: preview.InspectID, PreviewHash: preview.PreviewHash,
		RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: key}
}

func installAddonFixture(t *testing.T, app *App, router *gin.Engine, user string, input addonInstallInput) wire.PluginView {
	t.Helper()
	reply := relaytestHTTP(router, user).Request(http.MethodPost, "/v1/plugins", input)
	mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
	var result wire.PluginInstallResult
	mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &result))
	if result.Plugin == nil {
		t.Fatalf("plugin install: %s", reply.Body)
	}
	awaitAddonActive(t, app, result.Plugin.InstallID)
	return *result.Plugin
}

func awaitAddonActive(t *testing.T, app *App, id string) {
	t.Helper()
	awaitAddonState(t, app, id, "active")
}

func awaitAddonState(t *testing.T, app *App, id, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		current, err := app.addons.getInstall(t.Context(), id)
		mcpCheck.NoError(t, err)
		if current.State == want {
			return
		}
		if current.State != "installing" || time.Now().After(deadline) {
			t.Fatalf("plugin preparation did not reach %s: %s (%s)", want, current.State, current.Code.String)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
