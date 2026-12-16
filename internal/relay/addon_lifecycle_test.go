package relay

import (
	"archive/zip"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/internal/addonsig"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/wire"
)

func serveAddonFixture(t *testing.T, a *App, version, extraManifest string, detail json.RawMessage) string {
	t.Helper()
	files := map[string]string{
		"plugin.json": `{"name":"mosaic","version":"` + version + `","extensions":{"com.lumenlan.kite":{
			"protocol":"1.0","toolPrefix":"mosaic","displayName":{"en":"Mosaic"},"category":"other",
			"tools":{"read":{"risk":"read","label":{"en":"Read"}},"unrated":{"label":{"en":"Unrated"}}}` + extraManifest + `
		}}}`,
		"mcp.json": `{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json",
			"mcpServers":{"mosaic":{"type":"streamable-http","url":"https://mosaic.example/mcp"}}}`,
	}
	var archive bytes.Buffer
	zipper := zip.NewWriter(&archive)
	for name, content := range files {
		writer, err := zipper.Create(name)
		mcpCheck.NoError(t, err)
		_, err = io.WriteString(writer, content)
		mcpCheck.NoError(t, err)
	}
	mcpCheck.NoError(t, zipper.Close())
	manifestSHA := sha256.Sum256([]byte(files["plugin.json"]))
	artifactSHA := sha256.Sum256(archive.Bytes())
	release, err := json.Marshal(addon.Release{
		Name: "mosaic", Version: version, Protocol: "1.0", Source: "third_party",
		ManifestSHA256: hex.EncodeToString(manifestSHA[:]),
		Artifacts:      []addon.Artifact{{Platform: "any", URL: "https://fixture.example/mosaic.zip", SHA256: hex.EncodeToString(artifactSHA[:])}},
	})
	mcpCheck.NoError(t, err)
	a.addons.download = &http.Client{Transport: opsTestTransport(func(request *http.Request) (*http.Response, error) {
		switch request.URL.Path {
		case "/release.json":
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(release))}, nil
		case "/mosaic.zip":
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(archive.Bytes()))}, nil
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
		}
	})}
	a.mcp.upstream.outbound.client.Transport = opsTestTransport(func(request *http.Request) (*http.Response, error) {
		var in struct{ Method string }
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
			result = gin.H{"tools": []gin.H{
				{"name": "read", "inputSchema": gin.H{"type": "object"}},
				{"name": "unrated", "inputSchema": gin.H{"type": "object"}, "annotations": gin.H{"readOnlyHint": true}},
			}}
		default:
			result = gin.H{"content": []gin.H{{"type": "text", "text": "fixture result"}}}
			if len(detail) > 0 {
				result.(gin.H)["structuredContent"] = detail
			}
		}
		body, err := json.Marshal(gin.H{"jsonrpc": "2.0", "id": 1, "result": result})
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)),
			Header: http.Header{"Content-Type": []string{"application/json"}}}, err
	})
	t.Cleanup(func() { _, _ = a.addons.db.Exec("DELETE FROM addon_installs WHERE name='mosaic'") })
	return "https://fixture.example/release.json"
}

func serveOfficialCredentialFixture(t *testing.T, app *App) {
	t.Helper()
	origin := serveAddonFixture(t, app, "1.0.0", `,"credentials":{"type":"token",
		"fields":[{"key":"token","label":{"en":"Token"},"secret":true,"vaultField":"token"}],
		"header":{"name":"Authorization","prefix":"Bearer ","field":"token"}}`, nil)
	client := app.addons.download
	record, err := downloadAddon(t.Context(), client, origin, 1<<20)
	mcpCheck.NoError(t, err)
	var release addon.Release
	mcpCheck.NoError(t, json.Unmarshal(record, &release))
	release.Source = "official"
	release.Artifacts[0].URL = "https://plugins.lumenlan.com/mosaic.zip"
	record, err = json.Marshal(release)
	mcpCheck.NoError(t, err)
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	mcpCheck.NoError(t, err)
	signature, err := json.Marshal(map[string]string{
		"keyId": "credential-fixture", "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(key, record)),
	})
	mcpCheck.NoError(t, err)
	app.addons.catalog = addonCatalog{
		index: &addon.Index{Plugins: []addon.Release{release}},
		keys:  addonsig.KeySet{{ID: "credential-fixture", Public: pub}},
	}
	app.addons.download = &http.Client{Transport: opsTestTransport(func(req *http.Request) (*http.Response, error) {
		var data []byte
		switch req.URL.Path {
		case "/release.json":
			data = record
		case "/release.json.sig":
			data = signature
		default:
			return client.Transport.RoundTrip(req)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})}
}

// C12/C13 exercise the web inspection and installation and normal state routes.
func TestAddonLifecycleStates(t *testing.T) {
	app, router, _ := setupMCP(t)
	origin := serveAddonFixture(t, app, "1.0.0", "", nil)
	web := relaytestHTTP(router, "alice")
	request := gin.H{"url": origin}
	app.cfg.addonIndexURL = "https://fixture.example/index.json"
	reply := web.Request(http.MethodPost, "/v1/plugins/inspect", request)
	mcpCheck.Equal(t, http.StatusServiceUnavailable, reply.Code, reply.Body.String())
	mcpCheck.Contains(t, reply.Body.String(), `"retryAfterSec":30`)
	app.addons.catalog = addonCatalog{index: &addon.Index{}, names: addonCatalogNames{"mosaic": {}}}
	reply = web.Request(http.MethodPost, "/v1/plugins/inspect", request)
	mcpCheck.Equal(t, http.StatusConflict, reply.Code, reply.Body.String())
	mcpCheck.Contains(t, reply.Body.String(), "plugin_prefix_taken")
	app.addons.catalog.names = addonCatalogNames{}
	reply = web.Request(http.MethodPost, "/v1/plugins/inspect", request)
	mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
	var preview wire.PluginInstallPreview
	mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &preview))
	input := addonInstallInput{InspectID: preview.InspectID, PreviewHash: preview.PreviewHash,
		RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "lifecycle-fixture"}
	app.addons.catalog.names = addonCatalogNames{"mosaic": {}}
	reply = web.Request(http.MethodPost, "/v1/plugins", input)
	mcpCheck.Equal(t, http.StatusConflict, reply.Code, reply.Body.String())
	app.addons.catalog.names = addonCatalogNames{}
	reply = web.Request(http.MethodPost, "/v1/plugins", input)
	mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
	var installed wire.PluginInstallResult
	mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &installed))
	if installed.Plugin == nil {
		t.Fatal("installation response has no plugin")
	}
	path := "/v1/plugins/" + installed.Plugin.InstallID
	awaitAddonActive(t, app, installed.Plugin.InstallID)
	for _, state := range []string{"disabled", "active"} {
		reply = web.Request(http.MethodPost, path+":set-state", gin.H{"state": state})
		mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
		mcpCheck.Contains(t, reply.Body.String(), `"state":"`+state+`"`)
	}
	reply = web.Request(http.MethodDelete, path, nil)
	mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
	reply = web.Request(http.MethodGet, path, nil)
	mcpCheck.Equal(t, http.StatusNotFound, reply.Code, reply.Body.String())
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
}

func awaitAddonActive(t *testing.T, app *App, id string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		current, err := app.addons.getInstall(t.Context(), id)
		mcpCheck.NoError(t, err)
		if current.State == "active" {
			return
		}
		if current.State != "installing" || time.Now().After(deadline) {
			t.Fatalf("plugin preparation did not activate: %s (%s)", current.State, current.Code.String)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
