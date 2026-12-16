package relay

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/addonsig"
	"github.com/lumenlanai/kite/internal/relay/addon"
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
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

	app, _, daemon := setupMCP(t)
	serveSignedAddonFixture(t, app, "official", "1.0.0", "")
	input := addonInstallInput{Name: "mosaic", RunOn: wire.PluginRunOn{Kind: "remote"}, IdempotencyKey: "revocable"}
	preview, err := app.inspectAddon(t.Context(), "user-alice", input)
	mcpCheck.NoError(t, err)
	input.PreviewHash = preview.PreviewHash
	installed, err := app.installAddon(t.Context(), mcpCaller{member: "user-alice"}, input)
	if err != nil || installed.Plugin == nil {
		t.Fatalf("revocable fixture installation failed: %v", err)
	}
	id := installed.Plugin.InstallID
	awaitAddonActive(t, app, id)
	_, err = app.setAddonState(t.Context(), "user-alice", id, "disabled", nil)
	mcpCheck.NoError(t, err)
	mcpCheck.NoError(t, app.addons.putRevocation(t.Context(), addonRevocation{Name: "mosaic", Version: "1.0.0", SeenAtMS: mcpNow()}))
	defer func() {
		_, err := app.addons.db.Exec("DELETE FROM addon_revocations WHERE name='mosaic' AND version='1.0.0'")
		mcpCheck.NoError(t, err)
	}()
	app.sweepAddonRevocations(t.Context())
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
}
