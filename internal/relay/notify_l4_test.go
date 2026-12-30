package relay

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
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
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/addonpins"
	"github.com/lumenlanai/kite/internal/addonsig"
	"github.com/lumenlanai/kite/internal/relay/addon"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
	sessiontests "github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

func l4Require(t *testing.T, ok bool, format string, args ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(format, args...)
	}
}
func l4OK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func l4Eq[T comparable](t *testing.T, got, want T, label string) {
	t.Helper()
	l4Require(t, !(got != want), "%s: %v != %v", label, got, want)
}
func l4Contains(t *testing.T, got, want, label string) {
	t.Helper()
	l4Require(t, strings.Contains(got, want), "%s: %s", label, got)
}

type l4Env struct {
	app    *App
	router *gin.Engine
	daemon *wsConn
	db     *sql.DB
}

func newL4Env(t *testing.T, plugins ...ext.RelayPlugin) *l4Env {
	t.Helper()
	app, router, daemon := setupMCP(t, plugins...)
	env := &l4Env{app: app, router: router, daemon: daemon, db: app.mcp.store.db}
	ctx := dbpolicytest.FixtureContext(context.Background())
	clean := func() {
		for _, q := range []string{"DELETE FROM addon_notify_subscriptions", "DELETE FROM notify_outbound_channel",
			"DELETE FROM vault_items", "DELETE FROM mcp_bindings", "DELETE FROM mcp_service_tools", "DELETE FROM skills",
			"DELETE FROM mcp_services", "DELETE FROM addon_installs"} {
			_, _ = env.db.ExecContext(ctx, q)
		}
	}
	t.Cleanup(clean)
	clean()
	return env
}
func l4FixtureRaw(t *testing.T, provider string) ([]byte, []byte, *addon.Manifest, []byte) {
	t.Helper()
	dir := filepath.Join("addon", "testdata", "protocol-1.5")
	pluginRaw, err := os.ReadFile(filepath.Join(dir, provider+".plugin.json"))
	l4OK(t, err)
	mcpRaw, err := os.ReadFile(filepath.Join(dir, provider+".mcp.json"))
	l4OK(t, err)
	manifest, err := addon.Parse(pluginRaw, mcpRaw)
	l4OK(t, err)
	stored, err := json.Marshal(manifest)
	l4OK(t, err)
	return pluginRaw, mcpRaw, manifest, stored
}
func l4Schema(send bool) json.RawMessage {
	if send {
		return json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"title":{"type":"string"},"body":{"type":"string"},"deepLink":{"type":"string"}},"required":["body"]}`)
	}
	return json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{},"required":[]}`)
}
func l4SeedCatalog(t *testing.T, app *App, serviceID string, manifest *addon.Manifest) {
	t.Helper()
	var rows []mcpCatalogTool
	if manifest != nil && manifest.Notify != nil {
		notice := manifest.Notify
		rows = append(rows,
			mcpCatalogTool{Name: notice.SendTool, ExposedName: manifest.ToolPrefix + "_" + notice.SendTool, InputSchema: l4Schema(true), Risk: "write", Access: "open"},
			mcpCatalogTool{Name: notice.TestTool, ExposedName: manifest.ToolPrefix + "_" + notice.TestTool, InputSchema: l4Schema(false), Risk: "write", Access: "open"},
		)
	}
	if err := app.mcp.store.transaction(t.Context(), func(tx *sql.Tx) error {
		return writeMCPCatalog(t.Context(), tx, serviceID, rows)
	}); err != nil {
		t.Fatal(err)
	}
}
func l4Artifacts() []byte {
	raw, _ := json.Marshal([]addon.Artifact{{Platform: addonRunnerPlatform, URL: "https://plugins.lumenlan.com/x.zip", SHA256: strings.Repeat("a", 64)}})
	return raw
}
func l4SeedInstall(t *testing.T, app *App, owner, provider, state string, mutate func(*addon.Manifest)) (addonInstall, mcpService) {
	t.Helper()
	pluginRaw, _, manifest, stored := l4FixtureRaw(t, provider)
	if mutate != nil {
		mutate(manifest)
		stored, _ = json.Marshal(manifest)
	}
	if state == "" {
		state = "active"
	}
	now := time.Now().UTC()
	installID := "ad_" + newOpsID(now)[3:]
	sum := sha256.Sum256(pluginRaw)
	install := addonInstall{
		ID: installID, Scope: "user", ScopeID: owner, Name: provider, ToolPrefix: manifest.ToolPrefix,
		Version: manifest.Version, Source: "official", Origin: "https://plugins.lumenlan.com/v1/packages/" + provider + "/1.0.0/release.json",
		ManifestSHA256: hex.EncodeToString(sum[:]), ManifestJSON: stored, ArtifactsJSON: l4Artifacts(),
		RunKind: "cloud", State: state, InstalledBy: owner, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}
	service := mcpService{
		ID: addonServiceID(owner, installID), AddonInstallID: installID, Name: manifest.ToolPrefix,
		DisplayName: addOnLabel(manifest.DisplayName), Scope: "user", ScopeID: owner,
		State: "enabled", AuthKind: "none", Policy: defaultOpsPolicy(),
		CreatedBy: owner, CreatedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli(),
	}
	service = addonServiceOf(service, install, manifest)
	if err := app.addons.insertInstall(t.Context(), install, func(tx *sql.Tx) (string, error) {
		return service.ID, insertMCPService(t.Context(), tx, service, nil)
	}); err != nil {
		t.Fatal(err)
	}
	l4SeedCatalog(t, app, service.ID, manifest)
	return install, service
}
func l4Connect(t *testing.T, app *App, owner string, service mcpService, method, webhook, secret string) {
	t.Helper()
	fields := map[string]string{"webhook_url": webhook}
	if secret != "" {
		fields["secret"] = secret
	}
	if err := app.connectSecret(t.Context(), owner, service, connectInput{MethodID: method, Fields: fields, Name: "L4 notify", autoName: true}); err != nil {
		t.Fatalf("connect notify channel: %v", err)
	}
}
func l4LegacyRow(t *testing.T, app *App, id, owner, provider, webhook, secret, events string, enabled int) {
	t.Helper()
	var sec any
	if secret != "" {
		sec = secret
	}
	if _, err := app.mcp.store.db.ExecContext(dbpolicytest.FixtureContext(t.Context()), `INSERT INTO notify_outbound_channel
		(id, owner, provider, webhook_url, webhook_url_enc, secret, secret_enc, events, enabled, created_at)
		VALUES (?,?,?,?,NULL,?,NULL,?,?,?)`, id, owner, provider, webhook, sec, events, enabled, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
}

type l4ReleaseFixture struct {
	record, sig, zip []byte
	digest           string
	release          addon.Release
}

func l4Publish(t *testing.T, app *App, provider string) l4ReleaseFixture {
	t.Helper()
	pluginRaw, mcpRaw, _, _ := l4FixtureRaw(t, provider)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string][]byte{"plugin.json": pluginRaw, "mcp.json": mcpRaw, "skills/" + provider + "/SKILL.md": []byte("# " + provider + "\n")} {
		w, err := zw.Create(name)
		l4OK(t, err)
		if _, err := w.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	zipBytes := buf.Bytes()
	artifactSum, manifestSum := sha256.Sum256(zipBytes), sha256.Sum256(pluginRaw)
	release := addon.Release{Name: provider, Version: "1.0.0", Protocol: "1.5", Source: "official",
		ManifestSHA256: hex.EncodeToString(manifestSum[:]),
		Artifacts: []addon.Artifact{{Platform: "any",
			URL:    "https://plugins.lumenlan.com/v1/packages/" + provider + "/1.0.0/" + provider + ".zip",
			SHA256: hex.EncodeToString(artifactSum[:])}}}
	record, _ := json.Marshal(release)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	l4OK(t, err)
	keyID := provider + "-l4"
	sig, _ := json.Marshal(map[string]string{"keyId": keyID, "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(priv, record))})
	key := addonsig.Key{ID: keyID, Public: pub}
	app.addons.mu.Lock()
	var index addon.Index
	if app.addons.catalog.index != nil {
		index = *app.addons.catalog.index
	}
	index.Plugins = append(index.Plugins, release)
	app.addons.catalog = addonCatalog{index: &index, keys: append(append(addonsig.KeySet(nil), app.addons.catalog.keys...), key)}
	app.addons.mu.Unlock()
	app.addonKeysForTest = addonsig.KeySet{key}
	// The fixture stands in for the published package, so it is pinned by its
	// own digest.
	sum := sha256.Sum256(record)
	app.addonPinsForTest = append(slices.DeleteFunc(app.addonPinsForTest, func(p addonpins.Pin) bool { return p.Name == provider }),
		addonpins.Pin{Name: provider, Version: "1.0.0", ReleaseSHA256: hex.EncodeToString(sum[:])})
	app.cfg.addonIndexURL = "https://plugins.lumenlan.com/v1/index.json"
	app.addons.download = &http.Client{Transport: opsTestTransport(func(req *http.Request) (*http.Response, error) {
		body := zipBytes
		switch filepath.Base(req.URL.Path) {
		case "release.json":
			body = record
		case "release.json.sig":
			body = sig
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header)}, nil
	})}
	return l4ReleaseFixture{record: record, sig: sig, zip: zipBytes, digest: hex.EncodeToString(sum[:]), release: release}
}
func l4FakeRunner(app *App, url string) {
	app.addonRunner.Store(&addonRunnerClient{url: url, token: "runner-token", http: &http.Client{
		Transport: opsTestTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		}),
	}})
}
func l4Wait(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not reached")
}
func l4Sub(t *testing.T, app *App, owner, installID string, events ...notify.OutboundEvent) {
	t.Helper()
	if _, err := app.mcp.store.db.ExecContext(dbpolicytest.FixtureContext(t.Context()),
		`INSERT INTO addon_notify_subscriptions (owner, install_id, enabled, events_json, updated_at_ms) VALUES (?,?,1,?,?)
		ON DUPLICATE KEY UPDATE enabled=1, events_json=VALUES(events_json)`,
		owner, installID, notify.MarshalOutboundEvents(events), time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
}
func l4Audits(app *App, kind ext.AuditKind) []AuditEntry {
	return app.audit.Query(AuditQuery{Kind: kind, Limit: 1000})
}
func TestNotifyLegacyRemovalAndCompat(t *testing.T) {
	l4Require(t, !(len(notify.AllOutboundEvents) != 4 || !notify.EventAuthzPending.Valid() || !notify.ProviderFeishu.Valid() || notify.ProviderWecom == "" || notify.ProviderDingtalk == ""), "%v", "compat outbound contract broken")
	cfg := notify.OutboundChannelConfig{Enabled: true, Events: []notify.OutboundEvent{notify.EventMachineOffline}}
	l4Require(t, cfg.SubscribedTo(notify.EventMachineOffline) && !cfg.SubscribedTo(notify.EventAuthzPending), "%v", "compat subscription helper broken")
	_, _, manifest, _ := l4FixtureRaw(t, "feishu")
	next := *manifest
	notice := *manifest.Notify
	notice.Events = notice.Events[:1]
	next.Notify = &notice
	diff := addon.Diff(manifest, &next)
	l4Require(t, diff.NotifyChanged && diff.Widens() && diff.Wire().NotifyChanged, "%v", "notify manifest diff did not widen")
}
func TestNotifyMigrationCascadeAndOwnerPurge(t *testing.T) {
	pg, ctx := historyTestMySQL(t)
	ctx = dbpolicytest.FixtureContext(ctx)
	for i := 0; i < 2; i++ {
		if err := pg.migrateSequence(ctx); err != nil {
			t.Fatalf("0375 re-entry %d: %v", i, err)
		}
	}
	for _, idx := range []struct{ table, name string }{
		{"addon_notify_subscriptions", "idx_addon_notify_install"},
		{"notify_outbound_channel", "idx_notify_outbound_owner_migrated"},
	} {
		var n int
		if err := pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.STATISTICS WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=? AND INDEX_NAME=?`,
			idx.table, idx.name).Scan(&n); err != nil || n == 0 {
			t.Fatalf("missing index %s.%s: %d %v", idx.table, idx.name, n, err)
		}
	}
	env := newL4Env(t)
	install, _ := l4SeedInstall(t, env.app, "user-alice", "feishu", "active", nil)
	for _, owner := range []string{"user-alice", "user-bob"} {
		l4Sub(t, env.app, owner, install.ID, notify.EventAuthzPending)
		if _, err := env.db.ExecContext(ctx, `INSERT INTO notify_outbound_channel (id,owner,provider,webhook_url,events,enabled,migrated_install_id)
			VALUES (?,?,?,?,?,1,?)`, "nob_"+owner, owner, "feishu", "https://open.feishu.cn/hook", "authz_pending", install.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := env.app.uninstallAddon(t.Context(), "user-alice", install.ID, "web"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := env.app.notifySubs.get(ctx, "user-bob", install.ID); err != nil || !ok {
		t.Fatalf("other owner subscription removed: %v %v", ok, err)
	}
	if _, ok, _ := env.app.notifySubs.get(ctx, "user-alice", install.ID); ok {
		t.Fatal("uninstalled owner subscription remains")
	}
	var marker string
	if err := env.db.QueryRowContext(ctx, "SELECT migrated_install_id FROM notify_outbound_channel WHERE id='nob_user-alice'").Scan(&marker); err != nil || marker != "user:uninstalled" {
		t.Fatalf("uninstall marker %q %v", marker, err)
	}
	if err := env.db.QueryRowContext(ctx, "SELECT migrated_install_id FROM notify_outbound_channel WHERE id='nob_user-bob'").Scan(&marker); err != nil || marker != install.ID {
		t.Fatalf("other owner marker %q %v", marker, err)
	}
	owner := "user-purge"
	install2, _ := l4SeedInstall(t, env.app, owner, "feishu", "active", nil)
	l4Sub(t, env.app, owner, install2.ID, notify.EventAuthzPending)
	l4LegacyRow(t, env.app, "nob_purge", owner, "feishu", "https://open.feishu.cn/hook", "", "authz_pending", 1)
	if err := env.app.mcp.store.purgeOwner(ctx, owner); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"addon_notify_subscriptions", "notify_outbound_channel"} {
		var n int
		if err := env.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE owner=?", owner).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s rows survived purge: %d %v", table, n, err)
		}
	}
	if _, err := env.db.ExecContext(ctx, `INSERT INTO notify_outbound_channel (id,owner,provider,webhook_url,events,enabled,migrated_install_id)
		VALUES ('nob_dup','user-alice','feishu','https://open.feishu.cn/hook','authz_pending',1,'skipped:duplicate')`); err != nil {
		t.Fatal(err)
	}
	w := sessiontests.HTTP(env.router, "alice").Request(http.MethodPost, "/v1/notify/channels/confirm-duplicates", gin.H{})
	l4Require(t, !(w.Code != 200 || !strings.Contains(w.Body.String(), `"confirmed":1`)), "confirm duplicates: %d %s", w.Code, w.Body)
	if err := env.db.QueryRowContext(ctx, "SELECT migrated_install_id FROM notify_outbound_channel WHERE id='nob_dup'").Scan(&marker); err != nil || marker != "skipped:confirmed" {
		t.Fatalf("confirmed marker %q %v", marker, err)
	}
}

type l4HiddenChannels struct{ frameTestPlugin }

func (l4HiddenChannels) Caps() ext.Caps { return ext.Caps{NotifyChannelsHidden: true} }

func TestNotifyRESTMCPAndSoloGate(t *testing.T) {
	env := newL4Env(t)
	owner := "user-alice"
	install, service := l4SeedInstall(t, env.app, owner, "feishu", "active", nil)
	client := sessiontests.HTTP(env.router, "alice")
	w := client.Request(http.MethodGet, "/v1/notify/channels", nil)
	l4Require(t, !(w.Code != 200 || !strings.Contains(w.Body.String(), `"channels":[`) || !strings.Contains(w.Body.String(), `"events":[]`) || !strings.Contains(w.Body.String(), `"supportedEvents":[`)), "list channels: %d %s", w.Code, w.Body)
	if w = client.Request(http.MethodPatch, "/v1/notify/channels/"+install.ID, gin.H{"enabled": true, "events": []string{"authz_pending"}}); w.Code != 409 || !strings.Contains(w.Body.String(), "channel_not_connected") {
		t.Fatalf("unconnected enable: %d %s", w.Code, w.Body)
	}
	l4Connect(t, env.app, owner, service, "webhook_plain", "https://open.feishu.cn/open-apis/bot/v2/hook/l4", "")
	if w = client.Request(http.MethodPatch, "/v1/notify/channels/"+install.ID, gin.H{"enabled": true, "events": []string{"made_up"}}); w.Code != 400 {
		t.Fatalf("invalid event: %d %s", w.Code, w.Body)
	}
	key := "idem-secret-key"
	hdr := map[string]string{"Idempotency-Key": key}
	if w = l4RequestWithHeader(env.router, "alice", http.MethodPatch, "/v1/notify/channels/"+install.ID, gin.H{"enabled": true, "events": []string{"authz_pending"}}, hdr); w.Code != 200 {
		t.Fatalf("patch channel: %d %s", w.Code, w.Body)
	}
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = l4RequestWithHeader(env.router, "alice", http.MethodPatch, "/v1/notify/channels/"+install.ID,
				gin.H{"enabled": true, "events": []string{"authz_pending"}}, hdr).Code
		}(i)
	}
	wg.Wait()
	l4Require(t, !(codes[0] != 200 || codes[1] != 200), "concurrent patch codes = %v", codes)
	audits := l4Audits(env.app, AuditNotifySubscriptionSet)
	l4Require(t, !(len(audits) != 1 || strings.Contains(audits[0].Detail, key) || !strings.Contains(audits[0].Detail, "idempotencyKeyHash") || strings.Contains(audits[0].Detail, "open.feishu.cn")), "subscription audits = %+v", audits)
	if w = l4RequestWithHeader(env.router, "alice", http.MethodPatch, "/v1/notify/channels/"+install.ID,
		gin.H{"enabled": false, "events": []string{"authz_pending"}}, hdr); w.Code != 409 {
		t.Fatalf("idempotency conflict: %d %s", w.Code, w.Body)
	}
	var tested atomic.Int32
	env.app.notifyChannels.testFn = func(context.Context, string, string) error { tested.Add(1); return nil }
	if w = client.Request(http.MethodPost, "/v1/notify/channels/"+install.ID+"/test", gin.H{}); w.Code != 200 || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatalf("test channel: %d %s", w.Code, w.Body)
	}
	if w = client.Request(http.MethodPost, "/v1/notify/channels/"+install.ID+"/test", gin.H{}); w.Code != 429 {
		t.Fatalf("test rate limit: %d %s", w.Code, w.Body)
	}
	l4Require(t, !(tested.Load() != 1 || len(l4Audits(env.app, "mcp.tool.call")) == 0 || len(l4Audits(env.app, "mcp.egress")) == 0), "test invocation/audit mismatch: %d", tested.Load())
	if _, err := env.app.callNotifyChannelTool(t.Context(), mcpCaller{member: owner}, sessiontools.ListNotifyChannels, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := env.app.callNotifyChannelTool(t.Context(), mcpCaller{member: owner}, sessiontools.SetNotifySubscription,
		json.RawMessage(`{"installId":"`+install.ID+`","enabled":false,"events":["authz_pending"]}`)); err != nil {
		t.Fatal(err)
	}
	l4Require(t, !(len(l4Audits(env.app, AuditNotifySubscriptionSet)) != 2), "%v", "MCP subscription set did not audit once")
	hidden := newL4Env(t, l4HiddenChannels{frameTestPlugin{name: "hidden-channels"}})
	w = sessiontests.HTTP(hidden.router, "alice").Request(http.MethodGet, "/v1/notify/channels", nil)
	l4Require(t, w.Code == 404, "hidden edition served channels: %d %s", w.Code, w.Body)
	l4Require(t, hidden.app.pluginToolUnavailable(sessiontools.ListNotifyChannels) && hidden.app.pluginToolUnavailable(sessiontools.SetNotifySubscription) &&
		sessiontools.IsTeamHiddenTool("kite_list_notify_channels") && sessiontools.IsTeamHiddenTool("kite_set_notify_subscription"), "%v", "hidden edition offers notify tools")
	for _, tool := range append(sessiontools.PluginTools(), sessiontools.OpsTools()...) {
		if !sessiontools.IsNotifyTool(tool.Name) {
			l4Eq(t, hidden.app.pluginToolUnavailable(tool.Name), env.app.pluginToolUnavailable(tool.Name), tool.Name+" under a hidden edition")
		}
	}
	l4LegacyRow(t, hidden.app, "nob_hidden", owner, "feishu", "https://open.feishu.cn/open-apis/bot/v2/hook/hidden", "", "authz_pending", 1)
	seedPlainService(t, hidden.app, "mcp_hidden_sweep", owner)
	secretCT, err := hidden.app.sealMCP(bindingMCPAAD("mcp_hidden_sweep", owner), `{"accessToken":"old"}`)
	l4OK(t, err)
	insertRawBinding(t, hidden, "mcp_hidden_sweep", owner, "authorized", secretCT, nil, nil, nil, nil, nil, 1)
	hidden.app.backfillNotifyAddons(t.Context())
	var swept, carried int
	ctx := dbpolicytest.FixtureContext(t.Context())
	l4OK(t, hidden.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM mcp_bindings WHERE service_id='mcp_hidden_sweep' AND secret_ct IS NULL").Scan(&swept))
	l4OK(t, hidden.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM notify_outbound_channel WHERE id='nob_hidden' AND migrated_install_id IS NOT NULL").Scan(&carried))
	l4Require(t, swept == 1 && carried == 0, "hidden edition: swept=%d carried=%d", swept, carried)
	solo := NewAppWithDeps(&Config{Edition: "solo"}, zap.NewNop(), AppDeps{})
	l4Require(t, solo.pluginToolUnavailable(sessiontools.ListNotifyChannels) && solo.pluginToolUnavailable(sessiontools.SetNotifySubscription), "%v", "solo hid notify tools")
	if _, err := solo.callNotifyChannelTool(t.Context(), mcpCaller{member: "alice"}, sessiontools.ListNotifyChannels, json.RawMessage(`{}`)); err == nil {
		t.Fatal("solo allowed notify MCP call")
	}
	unavailable := map[string]bool{}
	for _, name := range solo.helloAckUnavailableTools() {
		unavailable[name] = true
	}
	soloRouter := gin.New()
	solo.RegisterRoutes(soloRouter)
	for _, route := range soloRouter.Routes() {
		l4Require(t, !(strings.HasPrefix(route.Path, "/v1/notify/channels")), "solo registered %s", route.Path)
	}
	l4Require(t, unavailable[sessiontools.ListNotifyChannels] && unavailable[sessiontools.SetNotifySubscription], "%v", "solo hello.ack did not hide notify tools")
}
func TestNotifyChannelHostAndVaultValidation(t *testing.T) {
	env := newL4Env(t)
	owner := "user-alice"
	install, service := l4SeedInstall(t, env.app, owner, "feishu", "active", nil)
	store := env.app.OutboundChannels()
	if _, err := store.ListByOwner(t.Context(), owner); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(t.Context(), notify.OutboundChannelConfig{}); !errors.Is(err, notify.ErrOutboundMigrated) {
		t.Fatalf("Add = %v", err)
	}
	if _, err := store.Update(t.Context(), owner, install.ID, notify.OutboundChannelPatch{}); !errors.Is(err, notify.ErrOutboundMigrated) {
		t.Fatalf("Update = %v", err)
	}
	if _, err := store.Delete(t.Context(), owner, install.ID); !errors.Is(err, notify.ErrOutboundMigrated) {
		t.Fatalf("Delete = %v", err)
	}
	l4Sub(t, env.app, owner, install.ID, notify.EventAuthzPending)
	l4Connect(t, env.app, owner, service, "webhook_plain", "https://open.feishu.cn/open-apis/bot/v2/hook/l4", "")
	enabled, err := store.EnabledForEvent(t.Context(), owner, notify.EventAuthzPending)
	l4Require(t, !(err != nil || len(enabled) != 1 || enabled[0].WebhookURL != "" || enabled[0].Secret != ""), "EnabledForEvent = %+v %v", enabled, err)
	cfg, ok, err := store.Get(t.Context(), owner, install.ID)
	l4Require(t, !(err != nil || !ok || cfg.Provider != "feishu"), "Get = %+v %v %v", cfg, ok, err)
	if _, ok, _ := store.Get(t.Context(), "user-bob", install.ID); ok {
		t.Fatal("Get crossed owner")
	}
	ctx := dbpolicytest.FixtureContext(t.Context())
	for id, migrated := range map[string]any{"nob_old_ok": install.ID, "nob_old_null": nil, "nob_old_dup": "skipped:duplicate", "nob_old_user": "user:disconnected"} {
		if _, err := env.db.ExecContext(ctx, `INSERT INTO notify_outbound_channel (id,owner,provider,webhook_url,events,enabled,migrated_install_id)
			VALUES (?,?,?,?,?,1,?)`, id, owner, "feishu", "https://open.feishu.cn/hook", "authz_pending", migrated); err != nil {
			t.Fatal(err)
		}
	}
	var called string
	env.app.notifyChannels.testFn = func(context.Context, string, string) error {
		return nil
	}
	called = ""
	env.app.notifyChannels.testFn = func(_ context.Context, gotOwner, installID string) error {
		if gotOwner != owner {
			t.Errorf("owner %s", gotOwner)
		}
		called = installID
		return nil
	}
	if err := env.app.OutboundTester().TestSend(t.Context(), owner, "nob_old_ok"); err != nil || called != install.ID {
		t.Fatalf("mapped TestSend = %v called=%q", err, called)
	}
	for _, id := range []string{"nob_old_null", "nob_old_dup", "nob_old_user", "missing"} {
		called = ""
		if err := env.app.OutboundTester().TestSend(t.Context(), owner, id); err == nil || called != "" {
			t.Fatalf("terminal TestSend %s = %v called=%q", id, err, called)
		}
	}
	badURLs := []string{"http://169.254.169.254/latest", "https://attacker.example/hook", "https://open.feishu.cn/open-apis/../secret", "https://open.feishu.cn/hook#frag", "https://open.feishu.cn/a%2fb", "https://open.feishu.cn/a\\b"}
	var item *wire.VaultItem
	for _, bad := range badURLs {
		w := sessiontests.HTTP(env.router, "alice").Request(http.MethodPost, "/v1/vault/items", gin.H{
			"typeKey": "feishu/webhook_url", "name": "Bad", "fields": map[string]string{"webhook_url": bad},
		})
		l4Require(t, !(w.Code < 400 || !strings.Contains(w.Body.String(), "webhook_invalid_host")), "unbound POST accepted %q: %d %s", bad, w.Code, w.Body)
	}
	if _, err := env.db.ExecContext(ctx, "DELETE FROM vault_items"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.ExecContext(ctx, "DELETE FROM mcp_bindings"); err != nil {
		t.Fatal(err)
	}
	w := sessiontests.HTTP(env.router, "alice").Request(http.MethodPost, "/v1/vault/items", gin.H{
		"typeKey": "feishu/webhook_url", "name": "Vault valid", "fields": map[string]string{"webhook_url": "https://open.feishu.cn/open-apis/bot/v2/hook/valid1"},
	})
	l4Require(t, !(w.Code != 200), "unbound POST valid: %d %s", w.Code, w.Body)
	if err := json.Unmarshal(w.Body.Bytes(), &item); err != nil || item == nil || item.ID == "" {
		t.Fatalf("item = %+v %v", item, err)
	}
	for _, bad := range badURLs {
		w = sessiontests.HTTP(env.router, "alice").Request(http.MethodPut, "/v1/vault/items/"+item.ID+"/value", gin.H{
			"fields": map[string]string{"webhook_url": bad}, "generation": item.Generation,
		})
		l4Require(t, !(w.Code < 400 || !strings.Contains(w.Body.String(), "webhook_invalid_host")), "unbound PUT accepted %q: %d %s", bad, w.Code, w.Body)
	}
	var cipher []byte
	if err := env.db.QueryRowContext(ctx, "SELECT ciphertext FROM vault_items WHERE id=?", item.ID).Scan(&cipher); err != nil {
		t.Fatal(err)
	}
	held, err := env.app.mcp.vault.Open(ctx, vaultKey{Scope: "member", ScopeID: owner}, item.ID)
	l4Require(t, !(err != nil || string(held.Fields["webhook_url"]) != "https://open.feishu.cn/open-apis/bot/v2/hook/valid1"), "vault value changed after rejections: %v", err)
	held.clear()
	if w = sessiontests.HTTP(env.router, "alice").Request(http.MethodPut, "/v1/vault/items/"+item.ID+"/value", gin.H{
		"fields": map[string]string{"webhook_url": "https://open.feishu.cn/open-apis/bot/v2/hook/valid2"}, "generation": item.Generation,
	}); w.Code != 200 {
		t.Fatalf("valid PUT failed: %d %s", w.Code, w.Body)
	}
	var boundID string
	var gen int64
	if err := env.db.QueryRowContext(ctx, "SELECT id, generation FROM vault_items WHERE id=?", item.ID).Scan(&boundID, &gen); err != nil {
		t.Fatal(err)
	}
	l4Connect(t, env.app, owner, service, "webhook_plain", "https://open.feishu.cn/open-apis/bot/v2/hook/bound", "")
	env2 := newL4Env(t)
	_, svc2 := l4SeedInstall(t, env2.app, owner, "feishu", "active", nil)
	badLegacy, err := env2.app.sealMCP(bindingMCPAAD(svc2.ID, owner), `{"v":2,"fields":{"webhook_url":"http://169.254.169.254/latest"}}`)
	l4OK(t, err)
	c2 := dbpolicytest.FixtureContext(t.Context())
	insertRawBinding(t, env2, svc2.ID, owner, "authorized", badLegacy, nil, "webhook_plain", nil, nil, nil, time.Now().UnixMilli())
	if out, err := env2.app.sweepLegacyConnectSecrets(c2); err != nil || out.Migrated != 0 {
		t.Fatalf("T-27 invalid URL migrated = %+v %v", out, err)
	}
	var nv int
	if err := env2.db.QueryRowContext(c2, "SELECT COUNT(*) FROM vault_items").Scan(&nv); err != nil || nv != 0 {
		t.Fatalf("T-27 invalid URL wrote vault: %d %v", nv, err)
	}
	var stillCT []byte
	if err := env2.db.QueryRowContext(c2, "SELECT secret_ct FROM mcp_bindings WHERE service_id=? AND member=?", svc2.ID, owner).Scan(&stillCT); err != nil || len(stillCT) == 0 {
		t.Fatalf("T-27 invalid row lost ciphertext: %v", err)
	}
}

type l4RoundTripFunc func(*http.Request) (*http.Response, error)

func (f l4RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func l4RequestWithHeader(router http.Handler, bearer, method, path string, body any, header map[string]string) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	sessiontests.HTTP(router, bearer).ServeHTTP(w, req)
	return w
}
func TestNotifyDispatcher(t *testing.T) {
	t.Run("core", testNotifyDispatchCore)
	t.Run("security", testNotifyDispatchSecurity)
}

func testNotifyDispatchCore(t *testing.T) {
	env := newL4Env(t)
	owner := "user-alice"
	install, service := l4SeedInstall(t, env.app, owner, "feishu", "active", nil)
	l4Connect(t, env.app, owner, service, "webhook_plain", "https://open.feishu.cn/open-apis/bot/v2/hook/l4", "")
	l4Sub(t, env.app, owner, install.ID, notify.EventAuthzPending, notify.EventDelegationDone, notify.EventDelegationFailed, notify.EventMachineOffline)
	d := newNotifyPluginDispatcher(env.app, env.app.notifySubs, env.app.cfg.WebAppBaseURL, zap.NewNop())
	env.app.notifyChannels = d
	var mu sync.Mutex
	var argsSeen []string
	d.deliverFn = func(_ context.Context, _ string, _ addonInstall, _ *addon.Manifest, tool string, args json.RawMessage) (json.RawMessage, error) {
		if tool != "send_message" {
			t.Errorf("send tool %q", tool)
		}
		mu.Lock()
		argsSeen = append(argsSeen, string(args))
		mu.Unlock()
		return json.RawMessage(`{}`), nil
	}
	d.DispatchAuthzPending(owner, &PendingEvent{Action: wire.RemoteActionExec, OriginMachine: "m1", TargetMachine: "m2", Command: "echo hi"})
	env.app.dispatchDelegationOutcome(owner, DelegatedTask{Status: DelegationDone, TargetMachine: "m2", Summary: "run", Result: "ok"})
	env.app.dispatchDelegationOutcome(owner, DelegatedTask{Status: DelegationFailed, TargetMachine: "m2", Summary: "run", Error: "boom"})
	d.DispatchMachineOffline(owner, "m1", "dev-box")
	l4Wait(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(argsSeen) == 4 })
	for _, raw := range argsSeen {
		var args map[string]any
		l4Require(t, !(json.Unmarshal([]byte(raw), &args) != nil || args["body"] == ""), "send args %s", raw)
		for key := range args {
			l4Require(t, !(key != "title" && key != "body" && key != "deepLink"), "forged send arg %q", key)
		}
		if link, _ := args["deepLink"].(string); !strings.HasPrefix(link, "https://kite.example/") {
			t.Fatalf("deep link %q", link)
		}
	}
	l4Wait(t, func() bool {
		sub, _, _ := env.app.notifySubs.get(t.Context(), owner, install.ID)
		return sub.LastDeliveredAtMS > 0
	})
	l4Require(t, !(len(l4Audits(env.app, "mcp.tool.call")) < 4 || len(l4Audits(env.app, "mcp.egress")) < 4), "%v", "delivery audits missing")
	for _, code := range []string{"credential_rejected", "plugin_revoked", "mcp_access_revoked", "mcp_binding_expired", "mcp_credential_gone", "webhook_invalid_host"} {
		if !notifyDeliveryPermanent(addonProblem{Code: code}) {
			t.Fatalf("%s should be permanent", code)
		}
	}
	for _, code := range []string{"ops_upstream_rejected", "runner_unavailable", "rate_limited", "mcp_upstream_error"} {
		if notifyDeliveryPermanent(addonProblem{Code: code}) {
			t.Fatalf("%s should be transient", code)
		}
	}
	clock := time.Unix(1000, 0)
	bd := newNotifyPluginDispatcher(nil, nil, "", zap.NewNop())
	bd.now = func() time.Time { return clock }
	key := notifyBackoffKey{owner: owner, installID: install.ID, version: 1}
	for i, want := range []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second} {
		bd.noteFailure(key, false)
		entry := bd.backoff[key]
		l4Require(t, !(entry.failures != i+1 || !entry.next.Equal(clock.Add(want))), "backoff %d = %+v want +%v", i, entry, want)
		clock = entry.next.Add(time.Second)
		if _, blocked := bd.backoffBlocked(key); blocked {
			t.Fatal("expired backoff stayed blocked")
		}
	}
	bd.clearBackoffKey(key)
	l4Require(t, !(len(bd.backoff) != 0), "%v", "success did not clear backoff")
	bd.noteFailure(key, notifyDeliveryPermanent(addonProblem{Code: "webhook_invalid_host"}))
	clock = clock.Add(24 * time.Hour)
	if _, blocked := bd.backoffBlocked(key); !blocked {
		t.Fatal("permanent backoff expired")
	}
	block := make(chan struct{})
	started := make(chan struct{})
	var active, maxActive atomic.Int32
	var once sync.Once
	pool := newNotifyPluginDispatcher(env.app, env.app.notifySubs, env.app.cfg.WebAppBaseURL, zap.NewNop())
	pool.deliverFn = func(ctx context.Context, _ string, _ addonInstall, _ *addon.Manifest, _ string, _ json.RawMessage) (json.RawMessage, error) {
		once.Do(func() { close(started) })
		n := active.Add(1)
		for {
			m := maxActive.Load()
			if n <= m || maxActive.CompareAndSwap(m, n) {
				break
			}
		}
		<-block
		active.Add(-1)
		return json.RawMessage(`{}`), nil
	}
	job := notifyDispatchJob{owner: owner, event: notify.EventAuthzPending, title: "t", body: "b", target: notify.Target{Kind: "security", Section: "pending"}, hasLink: true}
	l4Require(t, pool.enqueue(job), "%v", "first enqueue failed")
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery never started")
	}
	beforeDrop := pool.dropped.Load()
	for i := 0; i < 340; i++ {
		pool.enqueue(job)
	}
	l4Require(t, !(pool.dropped.Load() <= beforeDrop), "%v", "full queue did not count drops")
	l4Require(t, !(pool.InFlight() < 1), "inFlight = %d", pool.InFlight())
	close(block)
	pool.Stop()
	l4Require(t, !(pool.enqueue(job) || pool.dropped.Load() <= beforeDrop), "%v", "stopped dispatcher accepted work")
	drainCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := pool.Drain(drainCtx); err != nil || pool.InFlight() != 0 {
		t.Fatalf("drain = %v inFlight=%d", err, pool.InFlight())
	}
	l4Require(t, !(maxActive.Load() > notifyDispatchConcurrency), "active deliveries %d exceeded pool", maxActive.Load())
	waiter := newNotifyPluginDispatcher(env.app, env.app.notifySubs, env.app.cfg.WebAppBaseURL, zap.NewNop())
	waiter.timeout = 50 * time.Millisecond
	for i := 0; i < notifyDispatchConcurrency; i++ {
		waiter.sem <- struct{}{}
	}
	beforeDrop = waiter.dropped.Load()
	l4Require(t, waiter.enqueue(job), "%v", "waiter enqueue failed")
	l4Wait(t, func() bool { return waiter.dropped.Load() > beforeDrop && waiter.InFlight() == 0 })
	for i := 0; i < notifyDispatchConcurrency; i++ {
		<-waiter.sem
	}
}
func testNotifyDispatchSecurity(t *testing.T) {
	env := newL4Env(t)
	owner := "user-alice"
	install, service := l4SeedInstall(t, env.app, owner, "feishu", "active", nil)
	l4Connect(t, env.app, owner, service, "webhook_plain", "https://open.feishu.cn/open-apis/bot/v2/hook/l4", "")
	manifest, _ := install.manifest()
	l4Require(t, notifyToolFixed(manifest, "send_message") && notifyToolFixed(manifest, "test_webhook"), "%v", "notify tools must require confirmation")
	raw, _ := notifySendArgs("title", "body", "https://kite.example/x")
	var args map[string]any
	_ = json.Unmarshal(raw, &args)
	l4Require(t, !(len(args) != 3 || args["event"] != nil), "send args %s", raw)
	for _, tc := range []struct {
		schema string
		send   bool
		ok     bool
	}{
		{string(l4Schema(true)), true, true},
		{string(l4Schema(false)), false, true},
		{`{"type":"object","additionalProperties":true,"properties":{"body":{"type":"string"}},"required":["body"]}`, true, false},
		{`{"type":"object","additionalProperties":false,"properties":{"body":{"type":"string"},"event":{"type":"string"}},"required":["body"]}`, true, false},
		{`{"type":"object","additionalProperties":false,"properties":{},"required":[]}`, true, false},
		{`{"type":"object","additionalProperties":false,"properties":{"x":{"type":"string"}}}`, false, false},
	} {
		if got := notifyToolSchemaCompatible(json.RawMessage(tc.schema), tc.send); got != tc.ok {
			t.Fatalf("schema compatibility %s = %v", tc.schema, got)
		}
	}
	bad := *manifest
	bad.Notify = nil
	catalog := []mcpCatalogTool{{Name: "send_message", InputSchema: json.RawMessage(`{"type":"object","additionalProperties":true}`)}}
	l4Require(t, !(notifyCatalogCompatible(manifest, catalog)), "%v", "incompatible tool catalog accepted")
	l4Require(t, !(notifyCatalogCompatible(manifest, nil)), "%v", "notify manifest without actual tools accepted")
	_ = bad
	var storedInstall addonInstall
	storedInstall.storeToolCatalog(manifest, addonToolCatalog{tools: catalog})
	if stripped, _ := storedInstall.manifest(); stripped.Notify != nil {
		t.Fatal("storeToolCatalog did not disable incompatible notify capability")
	}
	storedInstall = addonInstall{}
	storedInstall.storeToolCatalog(manifest, addonToolCatalog{tools: []mcpCatalogTool{
		{Name: "send_message", InputSchema: l4Schema(true)}, {Name: "test_webhook", InputSchema: l4Schema(false)},
	}})
	if kept, _ := storedInstall.manifest(); kept.Notify == nil {
		t.Fatal("storeToolCatalog dropped compatible notify capability")
	}
	ctx := t.Context()
	if err := env.app.sessions.Start(wire.SessionStarted{SessionID: "s-mcp-fixture", MachineID: "m-mcp-fixture", Agent: "codex", StartedBy: owner, TUI: true}); err != nil {
		t.Fatal(err)
	}
	callRaw, denied, _ := env.app.mcpServicesCall(ctx, mcpSessionIdentity{member: owner, via: "session"}, "", "s-mcp-fixture",
		json.RawMessage(`{"name":"feishu_send_message","arguments":{"body":"hello"}}`))
	var pending struct {
		Structured wire.OpsNeedsConfirmation `json:"structuredContent"`
	}
	l4Require(t, !(denied != nil || json.Unmarshal(callRaw, &pending) != nil || pending.Structured.Status != "needs_confirmation"), "agent direct call bypassed OpsPolicy: denied=%+v raw=%s", denied, callRaw)
	if _, err := env.db.ExecContext(dbpolicytest.FixtureContext(ctx), "UPDATE mcp_service_tools SET input_schema=? WHERE service_id=? AND tool_name='send_message'",
		`{"type":"object","additionalProperties":true}`, service.ID); err != nil {
		t.Fatal(err)
	}
	dispatcher := newNotifyPluginDispatcher(env.app, env.app.notifySubs, env.app.cfg.WebAppBaseURL, zap.NewNop())
	var calls atomic.Int32
	dispatcher.deliverFn = func(context.Context, string, addonInstall, *addon.Manifest, string, json.RawMessage) (json.RawMessage, error) {
		calls.Add(1)
		return json.RawMessage(`{}`), nil
	}
	if !dispatcher.enqueue(notifyDispatchJob{owner: owner, event: notify.EventAuthzPending, title: "t", body: "b"}) {
		t.Fatal("enqueue failed")
	}
	time.Sleep(100 * time.Millisecond)
	l4Require(t, !(calls.Load() != 0), "%v", "incompatible tool schema still dispatched")
	if _, err := env.db.ExecContext(dbpolicytest.FixtureContext(ctx), "UPDATE mcp_service_tools SET input_schema=? WHERE service_id=? AND tool_name='send_message'",
		string(l4Schema(true)), service.ID); err != nil {
		t.Fatal(err)
	}
	binding, err := env.app.mcpReadBinding(ctx, service.ID, owner)
	l4OK(t, err)
	l4Connect(t, env.app, owner, service, "webhook_signed", "https://open.feishu.cn/open-apis/bot/v2/hook/new", "secret2")
	if _, err := env.app.notifyPluginInvoke(ctx, owner, install, manifest, service, binding, "send_message", raw, 1); !errors.Is(err, errNotifyBindingChanged) {
		t.Fatalf("stale binding generation not refused: %v", err)
	}
	var hits atomic.Int32
	client := &addonRunnerClient{url: "http://runner.example", token: "token", http: &http.Client{Transport: l4RoundTripFunc(func(*http.Request) (*http.Response, error) {
		hits.Add(1)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"result":{}}`)), Header: make(http.Header)}, nil
	})}}
	env.app.addonRunner.Store(client)
	art, _ := json.Marshal([]addon.Artifact{{Platform: runtime.GOOS + "-" + runtime.GOARCH, URL: "https://plugins.lumenlan.com/x.zip", SHA256: strings.Repeat("a", 64)}})
	inst := addonInstall{ID: "ad_cloud", Name: "feishu", Version: "1.0.0", Source: "official", ManifestSHA256: strings.Repeat("b", 64), ArtifactsJSON: art}
	if _, err := env.app.addonRunnerRequest(ctx, inst, &wire.AddonInvoke{ReqID: "r", InstallID: inst.ID, Tool: "send_message", TimeoutMs: 1000}, nil,
		&addonRunnerFetch{Hosts: []string{"x"}, Header: "Authorization", Prefix: "Bearer ", Value: json.RawMessage(`"tok"`)}); mcpFailureCode(err) != "runner_insecure" || hits.Load() != 0 {
		t.Fatalf("insecure fetch runner: %v hits=%d", err, hits.Load())
	}
	if _, err := env.app.prepareRunnerAddon(ctx, inst); mcpFailureCode(err) != "runner_insecure" || hits.Load() != 0 {
		t.Fatalf("insecure prepare runner: %v hits=%d", err, hits.Load())
	}
	l4Require(t, !(addonRunnerURL("http://runner.example") || addonRunnerURL("http://lumenlan-kite-plugins") || !addonRunnerURL("https://runner.example") || !addonRunnerURL("http://127.0.0.1:9000")), "%v", "runner URL policy wrong")
}
func TestNotifyBackfill(t *testing.T) {
	t.Run("groups and markers", testNotifyBackfillGroups)
	t.Run("pinned digests and compat", testNotifyBackfillPinned)
}

func testNotifyBackfillGroups(t *testing.T) {
	env := newL4Env(t)
	owner := "user-alice"
	l4Publish(t, env.app, "feishu")
	l4FakeRunner(env.app, "https://runner.example")
	install, service := l4SeedInstall(t, env.app, owner, "feishu", "active", nil)
	l4LegacyRow(t, env.app, "nob_dup", owner, "feishu", "https://open.feishu.cn/open-apis/bot/v2/hook/old", "", "authz_pending", 1)
	time.Sleep(2 * time.Millisecond)
	l4LegacyRow(t, env.app, "nob_main", owner, "feishu", "  https://open.feishu.cn/open-apis/bot/v2/hook/main  ", "sign", "authz_pending", 1)
	counts, err := env.app.runNotifyAddonBackfill(t.Context(), time.Now())
	l4Require(t, !(err != nil || counts.Migrated != 1 || counts.SkippedDuplicates != 1), "group backfill = %+v %v", counts, err)
	ctx := dbpolicytest.FixtureContext(t.Context())
	var mainMarker, dupMarker string
	if err := env.db.QueryRowContext(ctx, "SELECT migrated_install_id FROM notify_outbound_channel WHERE id='nob_main'").Scan(&mainMarker); err != nil || mainMarker != install.ID {
		t.Fatalf("main marker %q %v", mainMarker, err)
	}
	if err := env.db.QueryRowContext(ctx, "SELECT migrated_install_id FROM notify_outbound_channel WHERE id='nob_dup'").Scan(&dupMarker); err != nil || dupMarker != "skipped:duplicate" {
		t.Fatalf("dup marker %q %v", dupMarker, err)
	}
	var vaultItem string
	if err := env.db.QueryRowContext(ctx, "SELECT vault_item_id FROM mcp_bindings WHERE service_id=? AND member=?", service.ID, owner).Scan(&vaultItem); err != nil || vaultItem == "" {
		t.Fatalf("binding vault item %q %v", vaultItem, err)
	}
	held, err := env.app.mcp.vault.Open(ctx, vaultKey{Scope: "member", ScopeID: owner}, vaultItem)
	l4Require(t, !(err != nil || string(held.Fields["webhook_url"]) != "https://open.feishu.cn/open-apis/bot/v2/hook/main" || string(held.Fields["secret"]) != "sign"), "backfilled fields %v %v", held.Fields, err)
	held.clear()
	l4Require(t, !(len(l4Audits(env.app, AuditNotifySubscriptionSet)) == 0), "%v", "backfill did not audit subscription")
	if _, err := env.db.ExecContext(ctx, `INSERT INTO notify_outbound_channel (id,owner,provider,webhook_url,events,enabled)
		VALUES ('nob_late','user-alice','feishu','https://open.feishu.cn/open-apis/bot/v2/hook/late','authz_pending',1)`); err != nil {
		t.Fatal(err)
	}
	if counts, err = env.app.runNotifyAddonBackfill(t.Context(), time.Now()); err != nil || counts.Migrated != 0 {
		t.Fatalf("late duplicate run = %+v %v", counts, err)
	}
	var lateMarker string
	if err := env.db.QueryRowContext(ctx, "SELECT migrated_install_id FROM notify_outbound_channel WHERE id='nob_late'").Scan(&lateMarker); err != nil || lateMarker != "skipped:duplicate" {
		t.Fatalf("late marker %q %v", lateMarker, err)
	}
	if _, err := env.app.disconnect(t.Context(), service.ID, owner); err != nil {
		t.Fatal(err)
	}
	l4Connect(t, env.app, owner, service, "webhook_plain", "https://open.feishu.cn/open-apis/bot/v2/hook/connected", "")
	if _, err := env.db.ExecContext(ctx, `INSERT INTO notify_outbound_channel (id,owner,provider,webhook_url,events,enabled)
		VALUES ('nob_conflict','user-alice','feishu','https://open.feishu.cn/open-apis/bot/v2/hook/conflict','authz_pending',1)`); err != nil {
		t.Fatal(err)
	}
	before, err := env.app.mcpReadBinding(ctx, service.ID, owner)
	l4OK(t, err)
	if counts, err = env.app.runNotifyAddonBackfill(t.Context(), time.Now()); err != nil || counts.Migrated != 0 {
		t.Fatalf("conflict run = %+v %v", counts, err)
	}
	var conflictMarker string
	if err := env.db.QueryRowContext(ctx, "SELECT migrated_install_id FROM notify_outbound_channel WHERE id='nob_conflict'").Scan(&conflictMarker); err != nil || conflictMarker == "" {
		t.Fatalf("conflict marker %q %v", conflictMarker, err)
	}
	after, err := env.app.mcpReadBinding(ctx, service.ID, owner)
	l4Require(t, !(err != nil || before.UpdatedAt != after.UpdatedAt || before.ItemID != after.ItemID), "%v", "backfill overwrote existing connection")
	if err := env.app.uninstallAddon(t.Context(), owner, install.ID, "web"); err != nil {
		t.Fatal(err)
	}
	if err := env.db.QueryRowContext(ctx, "SELECT migrated_install_id FROM notify_outbound_channel WHERE id='nob_conflict'").Scan(&conflictMarker); err != nil || conflictMarker == "" {
		t.Fatalf("uninstall erased conflict marker: %q %v", conflictMarker, err)
	}
	env2 := newL4Env(t)
	l4Publish(t, env2.app, "feishu")
	l4FakeRunner(env2.app, "https://runner.example")
	l4SeedInstall(t, env2.app, owner, "feishu", "active", nil)
	l4LegacyRow(t, env2.app, "nob_disabled", owner, "feishu", "https://open.feishu.cn/open-apis/bot/v2/hook/disabled", "", "authz_pending", 0)
	if counts, err = env2.app.runNotifyAddonBackfill(t.Context(), time.Now()); err != nil || counts.Migrated != 0 {
		t.Fatalf("disabled group = %+v %v", counts, err)
	}
	var disabledMarker sql.NullString
	var bindings int
	if err := env2.db.QueryRowContext(ctx, "SELECT migrated_install_id FROM notify_outbound_channel WHERE id='nob_disabled'").Scan(&disabledMarker); err != nil || disabledMarker.Valid {
		t.Fatalf("disabled marker %v %v", disabledMarker, err)
	}
	if err := env2.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM mcp_bindings").Scan(&bindings); err != nil || bindings != 0 {
		t.Fatalf("disabled group created binding: %d %v", bindings, err)
	}
	env3 := newL4Env(t)
	l4Publish(t, env3.app, "feishu")
	l4SeedInstall(t, env3.app, owner, "feishu", "active", nil)
	l4LegacyRow(t, env3.app, "nob_nohost", owner, "feishu", "https://open.feishu.cn/open-apis/bot/v2/hook/nohost", "", "authz_pending", 1)
	if counts, err = env3.app.runNotifyAddonBackfill(t.Context(), time.Now()); !errors.Is(err, errNotifyBackfillNoHost) || counts.NoHost != 1 {
		t.Fatalf("existing nohost = %+v %v", counts, err)
	}
	l4FakeRunner(env3.app, "https://runner.example")
	if counts, err = env3.app.runNotifyAddonBackfill(t.Context(), time.Now()); err != nil || counts.Migrated != 1 {
		t.Fatalf("existing host-ready = %+v %v", counts, err)
	}
	env4 := newL4Env(t)
	l4Publish(t, env4.app, "feishu")
	env4.daemon.addonHost = &wire.AddonHostHello{Platform: runtime.GOOS + "-" + runtime.GOARCH}
	l4LegacyRow(t, env4.app, "nob_computer", owner, "feishu", "https://open.feishu.cn/open-apis/bot/v2/hook/computer", "", "authz_pending", 1)
	counts, err = env4.app.runNotifyAddonBackfill(t.Context(), time.Now())
	l4Require(t, errors.Is(err, errNotifyBackfillNoHost) && counts.NoHost == 1 && counts.Migrated == 0, "ready computer used without a cloud runner: %+v %v", counts, err)
	seeded, _ := l4SeedInstall(t, env4.app, owner, "feishu", "active", nil)
	moved := sessiontests.HTTP(env4.router, "alice").Request(http.MethodPost, "/v1/plugins/"+seeded.ID+":set-state",
		gin.H{"state": "active", "runOn": gin.H{"kind": "machine", "machineId": "m-mcp-fixture"}})
	l4Require(t, moved.Code == 422 && strings.Contains(moved.Body.String(), "plugin_run_location_not_allowed"), "moved to a computer: %d %s", moved.Code, moved.Body)
	_, err = env4.db.ExecContext(ctx, "UPDATE addon_installs SET run_kind='machine', run_machine_id='m-mcp-fixture' WHERE id=?", seeded.ID)
	l4OK(t, err)
	counts, err = env4.app.runNotifyAddonBackfill(t.Context(), time.Now())
	l4Require(t, errors.Is(err, errNotifyBackfillNoHost) && counts.Migrated == 0, "computer install carried over: %+v %v", counts, err)
	env5 := newL4Env(t)
	l4Publish(t, env5.app, "wecom")
	l4FakeRunner(env5.app, "https://runner.example")
	l4LegacyRow(t, env5.app, "nob_secret", owner, "wecom", "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=abc", "legacy-secret", "authz_pending", 1)
	if counts, err = env5.app.runNotifyAddonBackfill(t.Context(), time.Now()); err != nil || counts.Migrated != 0 {
		t.Fatalf("signed reject = %+v %v", counts, err)
	}
	var secret sql.NullString
	var marker sql.NullString
	if err := env5.db.QueryRowContext(ctx, "SELECT migrated_install_id, secret FROM notify_outbound_channel WHERE id='nob_secret'").Scan(&marker, &secret); err != nil || marker.Valid || secret.String != "legacy-secret" {
		t.Fatalf("secret row changed: %v %q %v", marker, secret.String, err)
	}
}
func testNotifyBackfillPinned(t *testing.T) {
	for _, pin := range addonpins.NotifyOfficial {
		l4Require(t, len(pin.ReleaseSHA256) == 64, "%s ships without a pinned digest", pin.Name)
	}
	env := newL4Env(t)
	provider := "feishu"
	fx := l4Publish(t, env.app, provider)
	pin := addonpins.Pin{Name: provider, Version: "1.0.0", ReleaseSHA256: fx.digest}
	env.app.addonPinsForTest = []addonpins.Pin{pin}
	dir := t.TempDir()
	releaseDir := filepath.Join(dir, "releases", provider, "1.0.0")
	if err := os.MkdirAll(releaseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(releaseDir, "release.json"), fx.record)
	write(filepath.Join(releaseDir, "release.json.sig"), fx.sig)
	artifactName := strings.ToLower(fx.release.Artifacts[0].SHA256) + ".zip"
	write(filepath.Join(dir, artifactName), fx.zip)
	env.app.cfg.addonPreloadDir = dir
	if cand, err := env.app.resolveNotifyBackfillCandidate(t.Context(), "user-alice", pin); err != nil || cand.Manifest.Name != provider {
		t.Fatalf("preloaded valid release = %+v %v", cand.Manifest, err)
	}
	env.app.addonPinsForTest = []addonpins.Pin{{Name: provider, Version: "1.0.0", ReleaseSHA256: strings.Repeat("0", 64)}}
	if _, err := env.app.resolveNotifyBackfillCandidate(t.Context(), "user-alice", env.app.addonPinsForTest[0]); !errors.Is(err, errNotifyBackfillPinFailed) {
		t.Fatalf("preloaded digest mismatch fell back or succeeded: %v", err)
	}
	env.app.addonPinsForTest = []addonpins.Pin{pin}
	write(filepath.Join(dir, artifactName), []byte("tampered zip"))
	if _, err := env.app.resolveNotifyBackfillCandidate(t.Context(), "user-alice", pin); !errors.Is(err, errNotifyBackfillPinFailed) {
		t.Fatalf("preloaded artifact tamper accepted: %v", err)
	}
	write(filepath.Join(dir, artifactName), fx.zip)
	env.app.cfg.addonPreloadDir = filepath.Join(dir, "missing")
	if cand, err := env.app.resolveNotifyBackfillCandidate(t.Context(), "user-alice", pin); err != nil || cand.Manifest.Name != provider {
		t.Fatalf("directory fallback failed: %+v %v", cand.Manifest, err)
	}
	env.app.cfg.addonPreloadDir = ""
	env.app.addonPinsForTest = []addonpins.Pin{{Name: provider, Version: "1.0.0", ReleaseSHA256: strings.Repeat("0", 64)}}
	if _, err := env.app.resolveNotifyBackfillCandidate(t.Context(), "user-alice", env.app.addonPinsForTest[0]); !errors.Is(err, errNotifyBackfillPinFailed) {
		t.Fatalf("directory digest mismatch accepted: %v", err)
	}
	env.app.addonPinsForTest = []addonpins.Pin{pin}
	if _, err := env.app.resolveNotifyBackfillCandidate(t.Context(), "user-alice", pin); err != nil {
		t.Fatalf("directory valid release: %v", err)
	}
	env2 := newL4Env(t)
	l4Publish(t, env2.app, provider)
	l4FakeRunner(env2.app, "https://runner.example")
	install, _ := l4SeedInstall(t, env2.app, "user-alice", provider, "active", nil)
	if _, err := env2.db.ExecContext(dbpolicytest.FixtureContext(t.Context()), "UPDATE addon_installs SET version='2.0.0' WHERE id=?", install.ID); err != nil {
		t.Fatal(err)
	}
	l4LegacyRow(t, env2.app, "nob_incompat", "user-alice", provider, "https://open.feishu.cn/open-apis/bot/v2/hook/x", "", "authz_pending", 1)
	if counts, err := env2.app.runNotifyAddonBackfill(t.Context(), time.Now()); err != nil || counts.Migrated != 0 {
		t.Fatalf("incompatible install migrated = %+v %v", counts, err)
	}
	var marker sql.NullString
	if err := env2.db.QueryRowContext(dbpolicytest.FixtureContext(t.Context()), "SELECT migrated_install_id FROM notify_outbound_channel WHERE id='nob_incompat'").Scan(&marker); err != nil || marker.Valid {
		t.Fatalf("incompatible install left marker %v %v", marker, err)
	}
}

// l4Custody refuses what the cloud edition's custody refuses: a read without an
// oc_ call id, a missing or different credential type, a reference without the
// stored-reference prefix, and a binding made for another service.
type l4Custody struct {
	frameTestPlugin
	mu      sync.Mutex
	keys    map[string]*l4Key // by binding id
	taken   map[string]bool
	known   bool
	down    error // what every verification fails with while custody is out
	queries []ext.OpsCredentialQuery
}

type l4Key struct {
	member, kind, service, value string
	expires                      int64
	revoked                      bool
	ended                        int64 // reported as the end date of a key that is still found
}

var l4CallID = regexp.MustCompile(`^oc_[0-9A-Z]{26}$`)

func newL4Custody() *l4Custody {
	return &l4Custody{frameTestPlugin: frameTestPlugin{name: "custody-strict"}, keys: map[string]*l4Key{}, known: true,
		taken: map[string]bool{"webhook_url": true, "webhook_signed": true}}
}
func (v *l4Custody) add(id, member, kind string, fields map[string]string) {
	raw, _ := json.Marshal(map[string]any{"v": 2, "fields": fields})
	v.mu.Lock()
	defer v.mu.Unlock()
	v.keys[id] = &l4Key{member: member, kind: kind, value: string(raw), expires: time.Now().Add(365 * 24 * time.Hour).UnixMilli()}
}
func (v *l4Custody) change(id string, edit func(*l4Key)) {
	v.mu.Lock()
	defer v.mu.Unlock()
	edit(v.keys[id])
}
func (v *l4Custody) live(id, member, service, kind string) (*l4Key, bool) {
	k := v.keys[id]
	ok := k != nil && !k.revoked && k.expires > time.Now().UnixMilli() && k.member == member &&
		kind != "" && k.kind == kind && (k.service == "" || k.service == service)
	return k, ok
}
func (v *l4Custody) UseMCPCredential(ctx context.Context, member, ref, service string) ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	use, _ := ext.OpsCredentialUseOf(ctx)
	id, prefixed := strings.CutPrefix(ref, custodyRefPrefix)
	k, ok := v.live(id, member, service, use.Spec.Type)
	if !ok || !prefixed || k.service != service || !l4CallID.MatchString(use.CallID) {
		return nil, ext.ErrMCPCredentialGone
	}
	return []byte(k.value), nil
}
func (v *l4Custody) VerifyOpsBinding(_ context.Context, member, service, id string, spec ext.OpsCredentialSpec, _ *ext.OpsServerKey) (int64, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.down != nil {
		return 0, v.down
	}
	k, ok := v.live(id, member, service, spec.Type)
	if !ok {
		return 0, ext.ErrMCPCredentialGone
	}
	k.service = service
	return cmp.Or(k.ended, k.expires), nil
}
func (*l4Custody) UnbindOps(context.Context, string, string, *ext.OpsServerKey) error { return nil }
func (v *l4Custody) TakesOpsCredential(_ context.Context, _, credentialType string) (bool, bool) {
	if !v.known {
		return false, false
	}
	return v.taken[credentialType], true
}
func (v *l4Custody) ListOpsCredentials(_ context.Context, _ string, q ext.OpsCredentialQuery) (ext.OpsCredentialPage, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.queries = append(v.queries, q)
	return ext.OpsCredentialPage{Counts: ext.OpsCredentialCounts{Matched: 1}}, nil
}

// l4Runner stands in for the cloud plugin runner and keeps what it was handed.
type l4Runner struct {
	mu    sync.Mutex
	calls []string // tool + " " + credentials
	given []int    // each call's timeout in milliseconds
}

func l4RunPlugins(app *App) *l4Runner {
	r := &l4Runner{}
	app.addonRunner.Store(&addonRunnerClient{url: "http://127.0.0.1:9000", token: "runner-token", http: &http.Client{
		Transport: l4RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			var in addonRunnerRequest
			if req.URL.Path == "/v1/run" && json.NewDecoder(req.Body).Decode(&in) == nil {
				r.mu.Lock()
				r.calls = append(r.calls, in.Invoke.Tool+" "+string(in.Credentials))
				r.given = append(r.given, in.Invoke.TimeoutMs)
				r.mu.Unlock()
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"result":{"result":{"content":[]}}}`)), Header: make(http.Header)}, nil
		}),
	}})
	return r
}
func (r *l4Runner) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

// l4AgentSend has the agent ask for a send and the member approve the card.
func l4AgentSend(t *testing.T, env *l4Env, provider string) (callID, previewHash string) {
	t.Helper()
	raw, denied, err := env.app.mcpServicesCall(t.Context(), mcpSessionIdentity{member: "user-alice", via: "session"}, "", "s-mcp-fixture",
		json.RawMessage(`{"name":"`+provider+`_send_message","arguments":{"body":"发布完成，请查看"}}`))
	var pending struct {
		Structured wire.OpsNeedsConfirmation `json:"structuredContent"`
	}
	l4Require(t, err == nil && denied == nil && json.Unmarshal(raw, &pending) == nil && pending.Structured.Preview != nil, "agent send: %+v %v %s", denied, err, raw)
	return pending.Structured.CallID, pending.Structured.Preview.PreviewHash
}
func l4Approve(env *l4Env, callID, previewHash string) string {
	return sessiontests.HTTP(env.router, "alice").Request(http.MethodPost, "/v1/ops/calls/"+callID+"/confirm", gin.H{"previewHash": previewHash}).Body.String()
}
func l4Binding(t *testing.T, env *l4Env, serviceID string) (state, ref string, expires, updated int64) {
	t.Helper()
	var r sql.NullString
	var e sql.NullInt64
	l4OK(t, env.db.QueryRowContext(dbpolicytest.FixtureContext(t.Context()),
		"SELECT state, credential_ref, expires_at_ms, updated_at_ms FROM mcp_bindings WHERE service_id=? AND member='user-alice'", serviceID).Scan(&state, &r, &e, &updated))
	return state, r.String, e.Int64, updated
}

func TestNotifyCustody(t *testing.T) {
	t.Run("connect send and renew", testNotifyCustodyRenew)
	t.Run("external vault", testNotifyExternalVaultCustody)
	t.Run("deadlines", testNotifyCustodyDeadlines)
}

func testNotifyCustodyRenew(t *testing.T) {
	custody := newL4Custody()
	env := newL4Env(t, custody)
	runner := l4RunPlugins(env.app)
	owner := "user-alice"
	client := sessiontests.HTTP(env.router, "alice")
	var clock atomic.Int64 // moves the dispatcher past its test-send rate limit
	env.app.notifyChannels.now = func() time.Time { return time.Now().Add(time.Duration(clock.Load())) }
	connect := func(installID, method, ref string) *httptest.ResponseRecorder {
		return client.Request(http.MethodPost, "/v1/plugins/"+installID+"/connection/secret", gin.H{"methodId": method, "credentialRef": ref})
	}
	test := func(installID string) *httptest.ResponseRecorder {
		clock.Add(int64(time.Minute))
		return client.Request(http.MethodPost, "/v1/notify/channels/"+installID+"/test", gin.H{})
	}
	cases := []struct{ provider, method, kind, url, ref string }{
		{"feishu", "webhook_signed", "webhook_signed", "https://open.feishu.cn/open-apis/bot/v2/hook/signed", "mb_feishusigned"},
		{"feishu", "webhook_plain", "webhook_url", "https://open.feishu.cn/open-apis/bot/v2/hook/plain", custodyRefPrefix + "mb_feishuplain"},
		{"dingtalk", "webhook_signed", "webhook_signed", "https://oapi.dingtalk.com/robot/send?access_token=s", "mb_dingsigned"},
		{"dingtalk", "webhook_plain", "webhook_url", "https://oapi.dingtalk.com/robot/send?access_token=p", "mb_dingplain"},
		{"wecom", "webhook_url", "webhook_url", "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=abc", "mb_wecom"},
	}
	var install addonInstall
	var service mcpService
	for _, tc := range cases {
		// One channel at a time: an event goes to every subscribed one.
		if install.ID != "" {
			l4OK(t, env.app.uninstallAddon(t.Context(), owner, install.ID, "web"))
		}
		install, service = l4SeedInstall(t, env.app, owner, tc.provider, "active", nil)
		id := strings.TrimPrefix(tc.ref, custodyRefPrefix)
		fields := map[string]string{"webhook_url": tc.url}
		if tc.kind == "webhook_signed" {
			fields["secret"] = "sign-" + id
		}
		custody.add(id, owner, tc.kind, fields)
		w := connect(install.ID, tc.method, tc.ref)
		l4Require(t, w.Code == 200, "%s %s connect: %d %s", tc.provider, tc.method, w.Code, w.Body)
		state, ref, expires, _ := l4Binding(t, env, service.ID)
		l4Require(t, state == "authorized" && ref == custodyRefPrefix+id && expires == custody.keys[id].expires, "%s binding %s %q %d", tc.provider, state, ref, expires)
		before := len(runner.seen())
		w = test(install.ID)
		l4Require(t, w.Code == 200, "%s test send: %d %s", tc.provider, w.Code, w.Body)
		l4Sub(t, env.app, owner, install.ID, notify.EventMachineOffline)
		env.app.notifyChannels.DispatchMachineOffline(owner, "m1", "开发机")
		l4Wait(t, func() bool { return env.app.notifyChannels.InFlight() == 0 })
		list, err := env.app.notifyChannelList(t.Context(), owner)
		l4Require(t, len(runner.seen()) == before+2, "%s %s system event never ran: %v %+v", tc.provider, tc.method, err, list.Channels)
		// The test send gets the whole ten seconds; an event's call has to fit
		// inside what is left of its delivery.
		runner.mu.Lock()
		given := append([]int(nil), runner.given[before:]...)
		runner.mu.Unlock()
		l4Require(t, given[0] == 10000 && given[1] >= 1000 && given[1] <= 7000, "%s call timeouts %v", tc.provider, given)
		callID, hash := l4AgentSend(t, env, tc.provider)
		approved := l4Approve(env, callID, hash)
		l4Require(t, len(runner.seen()) == before+3, "%s agent send never ran: %s", tc.provider, approved)
		for _, call := range runner.seen()[before:] {
			l4Contains(t, strings.ReplaceAll(call, `\u0026`, "&"), tc.url, tc.provider+" credentials")
		}
	}

	// A key of another shape, or one bound to another service, connects nothing.
	custody.add("mb_wrongshape", owner, "webhook_signed", map[string]string{"webhook_url": cases[4].url, "secret": "x"})
	custody.add("mb_elsewhere", owner, "webhook_url", map[string]string{"webhook_url": cases[4].url})
	custody.change("mb_elsewhere", func(k *l4Key) { k.service = "mcp_another" })
	for ref, code := range map[string]string{"mb_wrongshape": "mcp_credential_not_found", "mb_elsewhere": "mcp_credential_not_found", "not-a-binding": "mcp_input_invalid"} {
		w := connect(install.ID, "webhook_url", ref)
		l4Require(t, w.Code >= 400 && strings.Contains(w.Body.String(), code), "%s: %d %s", ref, w.Code, w.Body)
		_, stored, _, _ := l4Binding(t, env, service.ID)
		l4Eq(t, stored, custodyRefPrefix+"mb_wecom", ref+" changed the connection")
	}

	// The credential picker asks custody by site and shape.
	l4Publish(t, env.app, "wecom")
	w := client.Request(http.MethodPost, "/v1/ops/credentials", gin.H{"catalogId": "wecom", "methodId": "webhook_url"})
	l4Require(t, w.Code == 200, "picker: %d %s", w.Code, w.Body)
	l4Eq(t, custody.queries[len(custody.queries)-1], ext.OpsCredentialQuery{Service: "wecom", CredentialType: "webhook_url"}, "picker query")

	// Renewed in custody only, before it lapses: the new date arrives and the
	// connection keeps its version.
	_, _, _, version := l4Binding(t, env, service.ID)
	later := time.Now().Add(20 * 24 * time.Hour).UnixMilli()
	custody.change("mb_wecom", func(k *l4Key) { k.expires = later })
	_, err := env.db.ExecContext(dbpolicytest.FixtureContext(t.Context()), "UPDATE mcp_bindings SET expires_at_ms=? WHERE service_id=?", later-1, service.ID)
	l4OK(t, err)
	env.app.sweepConnections(t.Context(), time.Now().UnixMilli())
	_, _, expires, updated := l4Binding(t, env, service.ID)
	l4Require(t, expires == later && updated == version, "refresh: expires %d version %d -> %d", expires, version, updated)

	// Custody stops releasing it: 409, the reference stays, and while the
	// channel backs off what it misses is counted.
	custody.change("mb_wecom", func(k *l4Key) { k.revoked = true })
	w = test(install.ID)
	l4Require(t, w.Code == 409 && strings.Contains(w.Body.String(), "channel_not_connected"), "gone test send: %d %s", w.Code, w.Body)
	state, ref, _, _ := l4Binding(t, env, service.ID)
	l4Require(t, state == "expired" && ref == custodyRefPrefix+"mb_wecom", "gone binding %s %q", state, ref)
	skipped := func() int64 {
		list, err := env.app.notifyChannelList(t.Context(), owner)
		l4OK(t, err)
		for _, ch := range list.Channels {
			if ch.InstallID == install.ID {
				return ch.SkippedTotal
			}
		}
		t.Fatal("channel missing")
		return 0
	}
	for range 3 {
		env.app.notifyChannels.DispatchMachineOffline(owner, "m1", "开发机")
		l4Wait(t, func() bool { return env.app.notifyChannels.InFlight() == 0 })
	}
	l4Eq(t, skipped(), 2, "skipped while backing off")

	// Renewed there again: the next sweep restores it and messages go out. The
	// count is a running total.
	custody.change("mb_wecom", func(k *l4Key) { k.revoked = false })
	env.app.sweepConnections(t.Context(), time.Now().Add(7*time.Hour).UnixMilli())
	state, _, _, _ = l4Binding(t, env, service.ID)
	l4Eq(t, state, "authorized", "restored")
	before := len(runner.seen())
	env.app.notifyChannels.DispatchMachineOffline(owner, "m1", "开发机")
	l4Wait(t, func() bool { return len(runner.seen()) == before+1 && env.app.notifyChannels.InFlight() == 0 })
	l4Eq(t, skipped(), 2, "total after recovery")
	w = client.Request(http.MethodPatch, "/v1/notify/channels/"+install.ID, gin.H{"enabled": true, "events": []string{"machine_offline"}})
	l4Require(t, w.Code == 200, "save: %d %s", w.Code, w.Body)
	l4Contains(t, w.Body.String(), `"skippedTotal":2`, "saved view")
	l4Eq(t, skipped(), 2, "total after saving")
}

func TestNotifyOutboundStop(t *testing.T) {
	t.Run("deployment pause", testNotifyPause)
	t.Run("drain decides close result", testNotifyDrain)
}

func testNotifyPause(t *testing.T) {
	env := newL4Env(t)
	runner := l4RunPlugins(env.app)
	owner := "user-alice"
	install, service := l4SeedInstall(t, env.app, owner, "feishu", "active", nil)
	l4Connect(t, env.app, owner, service, "webhook_plain", "https://open.feishu.cn/open-apis/bot/v2/hook/pause", "")
	l4Sub(t, env.app, owner, install.ID, notify.EventMachineOffline)
	approvedEarlier, hash := l4AgentSend(t, env, "feishu")
	_, err := env.db.ExecContext(dbpolicytest.FixtureContext(t.Context()), `INSERT INTO notify_outbound_channel (id,owner,provider,webhook_url,events,enabled,migrated_install_id)
		VALUES ('nob_paused',?,'feishu','https://open.feishu.cn/hook','machine_offline',1,?)`, owner, install.ID)
	l4OK(t, err)

	for raw, want := range map[string]bool{"1": true, "TRUE": true, "on": true, "yes": true, "": false, "0": false, "off": false, "No": false} {
		cfg := &Config{}
		err := cfg.loadMCPConfig(func(key, def string) string {
			if key == "KITE_RELAY_NOTIFY_OUTBOUND_PAUSED" {
				return raw
			}
			return def
		}, mcpPrivateUpstreamPolicy{})
		l4Require(t, err == nil && cfg.notifyOutboundPaused == want, "pause %q = %v %v", raw, cfg.notifyOutboundPaused, err)
	}
	err = (&Config{}).loadMCPConfig(func(key, def string) string {
		if key == "KITE_RELAY_NOTIFY_OUTBOUND_PAUSED" {
			return "paused"
		}
		return def
	}, mcpPrivateUpstreamPolicy{})
	l4Require(t, err != nil && strings.Contains(err.Error(), "KITE_RELAY_NOTIFY_OUTBOUND_PAUSED"), "typo accepted: %v", err)

	env.app.cfg.notifyOutboundPaused = true
	client := sessiontests.HTTP(env.router, "alice")
	test := func() *httptest.ResponseRecorder {
		return client.Request(http.MethodPost, "/v1/notify/channels/"+install.ID+"/test", gin.H{})
	}
	env.app.notifyChannels.DispatchMachineOffline(owner, "m1", "开发机")
	l4Eq(t, env.app.notifyChannels.InFlight(), 0, "event accepted while paused")
	w := test()
	l4Require(t, w.Code == 503, "paused test send: %d %s", w.Code, w.Body)
	for _, part := range []string{`"ok":false`, `"code":"notify_paused"`, `"errorCode":"notify_paused"`} {
		l4Contains(t, w.Body.String(), part, "paused body")
	}
	err = env.app.OutboundTester().TestSend(t.Context(), owner, "nob_paused")
	l4Eq(t, mcpFailureCode(err), "notify_paused", "legacy test send")
	l4Contains(t, l4Approve(env, approvedEarlier, hash), "notify_paused", "card approved before the pause")
	l4Require(t, !env.app.notifyBackfillEnabled() && env.app.connectSweepEnabled(), "%v", "pause gates the wrong startup task")
	l4Eq(t, len(runner.seen()), 0, "sent while paused")

	// Refused attempts did not use up the test-send allowance.
	env.app.cfg.notifyOutboundPaused = false
	w = test()
	l4Require(t, w.Code == 200, "test send after pause: %d %s", w.Code, w.Body)
}

func testNotifyDrain(t *testing.T) {
	env := newL4Env(t)
	owner := "user-alice"
	install, service := l4SeedInstall(t, env.app, owner, "feishu", "active", nil)
	l4Connect(t, env.app, owner, service, "webhook_plain", "https://open.feishu.cn/open-apis/bot/v2/hook/drain", "")
	l4Sub(t, env.app, owner, install.ID, notify.EventMachineOffline)
	for _, stuck := range []bool{false, true} {
		core, logs := observer.New(zap.InfoLevel)
		d := newNotifyPluginDispatcher(env.app, env.app.notifySubs, env.app.cfg.WebAppBaseURL, zap.NewNop())
		release := make(chan struct{})
		if !stuck {
			close(release)
		}
		d.deliverFn = func(context.Context, string, addonInstall, *addon.Manifest, string, json.RawMessage) (json.RawMessage, error) {
			<-release
			return json.RawMessage(`{}`), nil
		}
		r := &Relay{}
		closed := false
		r.onClose(func() { closed = true })
		r.onClose(func() { r.drainNotifications(d, zap.New(core), 300*time.Millisecond) })
		d.DispatchMachineOffline(owner, "m1", "开发机")
		err := r.Close()
		l4Require(t, closed && errors.Is(err, errNotifyDrainIncomplete) == stuck && (err != nil) == stuck, "stuck=%v: closed=%v err=%v", stuck, closed, err)
		want := "kite-relay: notify_drain_status=ok inFlight=0"
		if stuck {
			want = "kite-relay: notify_drain_status=timeout inFlight=1"
		}
		l4Require(t, logs.FilterMessage(want).Len() == 1, "stuck=%v drain log: %+v", stuck, logs.All())
		if stuck {
			close(release)
			l4Wait(t, func() bool { return d.InFlight() == 0 })
		}
	}
}
func testNotifyExternalVaultCustody(t *testing.T) {
	owner := "user-alice"
	unsupported := newL4Custody()
	unsupported.taken = map[string]bool{}
	env := newL4Env(t, unsupported)
	install, _ := l4SeedInstall(t, env.app, owner, "feishu", "active", nil)
	viewResp := sessiontests.HTTP(env.router, "alice").Request(http.MethodGet, "/v1/plugins/"+install.ID, nil)
	l4Require(t, !(viewResp.Code != 200 || !strings.Contains(viewResp.Body.String(), "connect_method_unavailable")), "unsupported custody view: %d %s", viewResp.Code, viewResp.Body.String())
	w := sessiontests.HTTP(env.router, "alice").Request(http.MethodPost, "/v1/plugins/"+install.ID+"/connection/secret",
		gin.H{"methodId": "webhook_plain", "credentialRef": "ref"})
	l4Require(t, !(w.Code < 400 || !strings.Contains(w.Body.String(), "connect_method_unavailable")), "unsupported custody connect: %d %s", w.Code, w.Body)
	l4LegacyRow(t, env.app, "nob_ext", owner, "feishu", "https://open.feishu.cn/open-apis/bot/v2/hook/ext", "", "authz_pending", 1)
	if counts, err := env.app.runNotifyAddonBackfill(t.Context(), time.Now()); err != nil || counts.ExternalVault != 1 || counts.Migrated != 0 {
		t.Fatalf("external skip counts = %+v %v", counts, err)
	}
	var n int
	ctx := dbpolicytest.FixtureContext(t.Context())
	if err := env.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM vault_items").Scan(&n); err != nil || n != 0 {
		t.Fatalf("external skip wrote local vault: %d %v", n, err)
	}
	if err := env.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM mcp_bindings").Scan(&n); err != nil || n != 0 {
		t.Fatalf("external skip wrote binding: %d %v", n, err)
	}
	var marker sql.NullString
	if err := env.db.QueryRowContext(ctx, "SELECT migrated_install_id FROM notify_outbound_channel WHERE id='nob_ext'").Scan(&marker); err != nil || marker.Valid {
		t.Fatalf("external skip changed legacy row: %v %v", marker, err)
	}
	list := sessiontests.HTTP(env.router, "alice").Request(http.MethodGet, "/v1/notify/channels", nil)
	l4Require(t, !(list.Code != 200 || !strings.Contains(list.Body.String(), `"pendingMigration":true`) || !strings.Contains(list.Body.String(), `"pendingMigrationReason":"connect_method_unavailable"`)), "pending migration view: %d %s", list.Code, list.Body.String())
	supported := newL4Custody()
	env2 := newL4Env(t, supported)
	inst, svcRow := l4SeedInstall(t, env2.app, owner, "feishu", "active", nil)
	supported.add("mb_badvalue", owner, "webhook_url", map[string]string{"webhook_url": "http://169.254.169.254/latest"})
	w = sessiontests.HTTP(env2.router, "alice").Request(http.MethodPost, "/v1/plugins/"+inst.ID+"/connection/secret",
		gin.H{"methodId": "webhook_plain", "credentialRef": "mb_badvalue"})
	l4Require(t, w.Code >= 400 && strings.Contains(w.Body.String(), "webhook_invalid_host"), "external invalid value accepted: %d %s", w.Code, w.Body)
	for _, query := range []string{"SELECT COUNT(*) FROM mcp_bindings WHERE service_id='" + svcRow.ID + "'", "SELECT COUNT(*) FROM vault_items"} {
		if err := env2.db.QueryRowContext(ctx, query).Scan(&n); err != nil || n != 0 {
			t.Fatalf("external invalid value wrote rows: %d %v", n, err)
		}
	}
}
func TestNotifySweepAllowlistRecipientExpiryAndBatch(t *testing.T) {
	env := newL4Env(t)
	owner := "user-alice"
	ctx := dbpolicytest.FixtureContext(t.Context())
	seedPlainService(t, env.app, "mcp_self_oauth", owner)
	authJSON, _ := json.Marshal(mcpAuthConfig{TokenURL: "https://oauth.example/token"})
	if _, err := env.db.ExecContext(ctx, "UPDATE mcp_services SET auth_kind='oauth', auth_json=? WHERE id=?", authJSON, "mcp_self_oauth"); err != nil {
		t.Fatal(err)
	}
	secret, err := env.app.sealMCP(bindingMCPAAD("mcp_self_oauth", owner), `{"accessToken":"self-access","refreshToken":"self-refresh"}`)
	l4OK(t, err)
	insertRawBinding(t, env, "mcp_self_oauth", owner, "authorized", secret, nil, nil, nil, int64(time.Now().Add(time.Hour).UnixMilli()), 0, time.Now().UnixMilli()-5000)
	readBindingRaw := func(service, member string) ([]byte, sql.NullString, sql.NullString, sql.NullString, sql.NullString, sql.NullInt64) {
		t.Helper()
		var ct []byte
		var kind, method, recipient, item sql.NullString
		var expires sql.NullInt64
		if err := env.db.QueryRowContext(ctx, `SELECT secret_ct, auth_kind, method_id, recipient_json, vault_item_id, expires_at_ms
			FROM mcp_bindings WHERE service_id=? AND member=?`, service, member).Scan(&ct, &kind, &method, &recipient, &item, &expires); err != nil {
			t.Fatal(err)
		}
		return ct, kind, method, recipient, item, expires
	}
	beforeCT, beforeKind, _, _, _, _ := readBindingRaw("mcp_self_oauth", owner)
	out, err := env.app.sweepLegacyConnectSecrets(ctx)
	l4Require(t, !(err != nil || out.Migrated != 0 || out.LegacySecretRemaining != 0), "self-hosted OAuth sweep = %+v %v", out, err)
	afterCT, afterKind, afterMethod, afterRecipient, afterItem, _ := readBindingRaw("mcp_self_oauth", owner)
	l4Require(t, !(string(beforeCT) != string(afterCT) || beforeKind != afterKind || afterMethod.Valid || afterRecipient.Valid || afterItem.Valid), "self-hosted OAuth row changed: kind=%v method=%v item=%v", afterKind, afterMethod, afterItem)
	svc, err := env.app.mcp.store.getService(ctx, "mcp_self_oauth")
	l4OK(t, err)
	if !signedIn(svc, mcpBinding{SecretCT: afterCT, AuthKind: afterKind.String}) {
		t.Fatal("self-hosted OAuth no longer signed in after sweep")
	}
	install, pluginSvc := l4SeedInstall(t, env.app, owner, "feishu", "active", func(m *addon.Manifest) {
		for i := range m.Connect.Methods {
			m.Connect.Methods[i].Type = "oauth"
		}
	})
	_ = install
	pluginSecret, err := env.app.sealMCP(bindingMCPAAD(pluginSvc.ID, owner), `{"v":2,"fields":{"webhook_url":"https://open.feishu.cn/hook/oauth"}}`)
	l4OK(t, err)
	insertRawBinding(t, env, pluginSvc.ID, owner, "authorized", pluginSecret, nil, "webhook_plain", nil, nil, 0, time.Now().UnixMilli()-1000)
	if out, err = env.app.sweepLegacyConnectSecrets(ctx); err != nil || out.Migrated != 0 {
		t.Fatalf("plugin OAuth sweep = %+v %v", out, err)
	}
	if ct, kind, method, recipient, item, _ := readBindingRaw(pluginSvc.ID, owner); string(ct) != string(pluginSecret) || kind.Valid || method.String != "webhook_plain" || recipient.Valid || item.Valid {
		t.Fatal("plugin OAuth binding changed")
	}
	if _, err := env.db.ExecContext(ctx, "ALTER TABLE mcp_bindings MODIFY auth_kind VARCHAR(16) NULL"); err != nil {
		t.Fatal(err)
	}
	seedPlainService(t, env.app, "mcp_unknown", owner)
	unknownSecret, _ := env.app.sealMCP(bindingMCPAAD("mcp_unknown", owner), `{"accessToken":"unknown"}`)
	insertRawBinding(t, env, "mcp_unknown", owner, "authorized", unknownSecret, "future_kind", nil, nil, nil, 0, time.Now().UnixMilli())
	if _, err := env.app.sweepLegacyConnectSecrets(ctx); err != nil {
		t.Fatal(err)
	}
	if ct, _, _, _, _, _ := readBindingRaw("mcp_unknown", owner); string(ct) != string(unknownSecret) {
		t.Fatal("unknown auth kind was migrated")
	}
	if _, err := env.db.ExecContext(ctx, "DELETE FROM mcp_bindings WHERE service_id='mcp_unknown'"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.ExecContext(ctx, "ALTER TABLE mcp_bindings MODIFY auth_kind ENUM('token','oauth') NULL"); err != nil {
		t.Fatal(err)
	}
	seedPlainService(t, env.app, "mcp_recipient", owner)
	recSecret, _ := env.app.sealMCP(bindingMCPAAD("mcp_recipient", owner), `{"accessToken":"recipient-token"}`)
	expires := int64(time.Now().Add(2 * time.Hour).UnixMilli())
	insertRawBinding(t, env, "mcp_recipient", owner, "authorized", recSecret, nil, nil, `{"kind":"custom"}`, expires, 0, time.Now().UnixMilli())
	var batchIDs []string
	if err := env.app.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		for i := 0; i < 101; i++ {
			id := "mcp_batch_" + string(rune('a'+i/26)) + string(rune('a'+i%26))
			svc := mcpService{ID: id, Name: id, DisplayName: id, Scope: "user", ScopeID: owner, State: "enabled", AuthKind: "token", Policy: defaultOpsPolicy(), CreatedBy: owner, CreatedAt: 1, UpdatedAt: 1}
			if err := insertMCPService(ctx, tx, svc, nil); err != nil {
				return err
			}
			ct, err := env.app.sealMCP(bindingMCPAAD(id, owner), `{"accessToken":"tok"}`)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO mcp_bindings (service_id,member,state,secret_ct,revoked_at_ms,created_at_ms,updated_at_ms)
				VALUES (?,?,'authorized',?,0,?,?)`, id, owner, ct, 1, 1); err != nil {
				return err
			}
			batchIDs = append(batchIDs, id)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if out, err = env.app.sweepLegacyConnectSecrets(ctx); err != nil || out.Migrated < 102 {
		t.Fatalf("batch sweep = %+v %v", out, err)
	}
	_, _, _, recRecipient, recItem, _ := readBindingRaw("mcp_recipient", owner)
	if recRecipient.String != `{"kind":"custom"}` || !recItem.Valid {
		t.Fatalf("recipient/item changed: %q %v", recRecipient.String, recItem)
	}
	var vaultExpires sql.NullInt64
	if err := env.db.QueryRowContext(ctx, "SELECT expires_at_ms FROM vault_items WHERE id=?", recItem.String).Scan(&vaultExpires); err != nil || !vaultExpires.Valid || vaultExpires.Int64 != expires {
		t.Fatalf("vault expiry = %v want %d (%v)", vaultExpires, expires, err)
	}
	var migratedBatch int
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batchIDs)), ",")
	args := make([]any, len(batchIDs))
	for i, id := range batchIDs {
		args[i] = id
	}
	if err := env.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM mcp_bindings WHERE service_id IN ("+placeholders+") AND secret_ct IS NULL AND vault_item_id IS NOT NULL", args...).Scan(&migratedBatch); err != nil || migratedBatch != len(batchIDs) {
		t.Fatalf("batch migrated %d/%d %v", migratedBatch, len(batchIDs), err)
	}
	env.app.mcp.store.externalItems = true
	if out, err = env.app.sweepLegacyConnectSecrets(ctx); err != nil || out.Migrated != 0 || out.ExternalVaultSkipped < 1 || out.LegacySecretRemaining != out.ExternalVaultSkipped {
		t.Fatalf("external sweep = %+v %v", out, err)
	}
	env.app.mcp.store.externalItems = false
}
func TestNotifyDisconnectAndSubscriptionAtomicity(t *testing.T) {
	env := newL4Env(t)
	owner := "user-alice"
	ctx := dbpolicytest.FixtureContext(t.Context())
	install, service := l4SeedInstall(t, env.app, owner, "feishu", "active", nil)
	l4Connect(t, env.app, owner, service, "webhook_plain", "https://open.feishu.cn/open-apis/bot/v2/hook/l4", "")
	l4Sub(t, env.app, owner, install.ID, notify.EventAuthzPending)
	if _, err := env.db.ExecContext(ctx, `INSERT INTO notify_outbound_channel (id,owner,provider,webhook_url,events,enabled,migrated_install_id)
		VALUES ('nob_disc',?,?,?,?,1,?)`, owner, "feishu", "https://open.feishu.cn/hook", "authz_pending", install.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.ExecContext(ctx, "DROP TRIGGER IF EXISTS l4_fail_legacy_disconnect"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.ExecContext(ctx, "CREATE TRIGGER l4_fail_legacy_disconnect BEFORE UPDATE ON notify_outbound_channel FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='legacy update failed'"); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = env.db.ExecContext(ctx, "DROP TRIGGER IF EXISTS l4_fail_legacy_disconnect") }()
	if _, err := env.app.disconnect(t.Context(), service.ID, owner); err == nil {
		t.Fatal("disconnect succeeded despite marker failure")
	}
	binding, err := env.app.mcpReadBinding(ctx, service.ID, owner)
	l4Require(t, !(err != nil || binding.State != "authorized"), "binding rolled back? %+v %v", binding, err)
	if sub, ok, _ := env.app.notifySubs.get(ctx, owner, install.ID); !ok || !sub.Enabled {
		t.Fatalf("subscription rolled back? %+v %v", sub, ok)
	}
	if _, err := env.db.ExecContext(ctx, "DROP TRIGGER l4_fail_legacy_disconnect"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.app.disconnect(t.Context(), service.ID, owner); err != nil {
		t.Fatal(err)
	}
	if gone, err := env.app.mcpReadBinding(ctx, service.ID, owner); err != nil || gone.State != "" || len(gone.SecretCT) != 0 || gone.ItemID != "" {
		t.Fatalf("binding survived disconnect: %+v %v", gone, err)
	}
	if sub, ok, _ := env.app.notifySubs.get(ctx, owner, install.ID); !ok || sub.Enabled {
		t.Fatalf("subscription not disabled: %+v %v", sub, ok)
	}
	var marker string
	if err := env.db.QueryRowContext(ctx, "SELECT migrated_install_id FROM notify_outbound_channel WHERE id='nob_disc'").Scan(&marker); err != nil || marker != "user:disconnected" {
		t.Fatalf("disconnect marker %q %v", marker, err)
	}
	for _, order := range []string{"patch_then_uninstall", "uninstall_then_patch"} {
		env2 := newL4Env(t)
		inst, service2 := l4SeedInstall(t, env2.app, owner, "feishu", "active", nil)
		l4Connect(t, env2.app, owner, service2, "webhook_plain", "https://open.feishu.cn/open-apis/bot/v2/hook/l4", "")
		if order == "patch_then_uninstall" {
			w := sessiontests.HTTP(env2.router, "alice").Request(http.MethodPatch, "/v1/notify/channels/"+inst.ID, gin.H{"enabled": true, "events": []string{"authz_pending"}})
			l4Require(t, !(w.Code != 200), "patch before uninstall = %d %s", w.Code, w.Body)
			if err := env2.app.uninstallAddon(t.Context(), owner, inst.ID, "web"); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := env2.app.uninstallAddon(t.Context(), owner, inst.ID, "web"); err != nil {
				t.Fatal(err)
			}
			w := sessiontests.HTTP(env2.router, "alice").Request(http.MethodPatch, "/v1/notify/channels/"+inst.ID, gin.H{"enabled": true, "events": []string{"authz_pending"}})
			l4Require(t, !(w.Code != 404), "patch after uninstall = %d %s", w.Code, w.Body)
		}
		var n int
		if err := env2.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM addon_notify_subscriptions WHERE install_id=?", inst.ID).Scan(&n); err != nil || n != 0 {
			t.Fatalf("orphan subscription after %s: %d %v", order, n, err)
		}
	}
}
func seedPlainService(t *testing.T, app *App, id, owner string) {
	t.Helper()
	if err := app.mcp.store.transaction(t.Context(), func(tx *sql.Tx) error {
		return insertMCPService(t.Context(), tx, mcpService{ID: id, Name: id, DisplayName: id, Scope: "user", ScopeID: owner,
			State: "enabled", AuthKind: "token", Policy: defaultOpsPolicy(), CreatedBy: owner, CreatedAt: 1, UpdatedAt: 1}, nil)
	}); err != nil {
		t.Fatal(err)
	}
}
func insertRawBinding(t *testing.T, env *l4Env, serviceID, member, state string, secretCT []byte, authKind, methodID, recipient any, expires, revoked any, updated int64) {
	t.Helper()
	if revoked == nil {
		revoked = int64(0)
	}
	if _, err := env.db.ExecContext(dbpolicytest.FixtureContext(t.Context()), `INSERT INTO mcp_bindings
		(service_id,member,state,secret_ct,expires_at_ms,revoked_at_ms,created_at_ms,updated_at_ms,auth_kind,method_id,recipient_json)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`, serviceID, member, state, secretCT, expires, revoked, updated, updated, authKind, methodID, recipient); err != nil {
		t.Fatal(err)
	}
}

func testNotifyCustodyDeadlines(t *testing.T) {
	custody := newL4Custody()
	env := newL4Env(t, custody)
	owner := "user-alice"
	install, service := l4SeedInstall(t, env.app, owner, "feishu", "active", nil)
	custody.add("mb_deadline", owner, "webhook_url", map[string]string{"webhook_url": "https://open.feishu.cn/open-apis/bot/v2/hook/deadline"})
	client := sessiontests.HTTP(env.router, "alice")
	w := client.Request(http.MethodPost, "/v1/plugins/"+install.ID+"/connection/secret", gin.H{"methodId": "webhook_plain", "credentialRef": "mb_deadline"})
	l4Require(t, w.Code == 200, "connect: %d %s", w.Code, w.Body)

	ctx := dbpolicytest.FixtureContext(t.Context())
	now := time.Now().UnixMilli()
	minute, hour, day := time.Minute.Milliseconds(), time.Hour.Milliseconds(), 24*time.Hour.Milliseconds()
	ends := now + 20*day
	custody.change("mb_deadline", func(k *l4Key) { k.expires = ends })
	age := func() {
		_, err := env.db.ExecContext(ctx, "UPDATE mcp_bindings SET updated_at_ms=? WHERE service_id=?", now-8*day, service.ID)
		l4OK(t, err)
	}
	_, err := env.db.ExecContext(ctx, "UPDATE mcp_bindings SET expires_at_ms=? WHERE service_id=?", ends, service.ID)
	l4OK(t, err)
	age() // connected more than a week ago, with its end date still ahead
	sweep := func(at int64, wantState string, wantEnds, wantNext int64, what string) {
		t.Helper()
		env.app.sweepConnections(t.Context(), at)
		state, ref, expires, _ := l4Binding(t, env, service.ID)
		var next sql.NullInt64
		l4OK(t, env.db.QueryRowContext(ctx, "SELECT renew_after_ms FROM mcp_bindings WHERE service_id=?", service.ID).Scan(&next))
		l4Require(t, state == wantState && ref == custodyRefPrefix+"mb_deadline" && expires == wantEnds && next.Int64 == wantNext,
			"%s: %s %q ends %d next %d, want %s %d %d", what, state, ref, expires, next.Int64, wantState, wantEnds, wantNext)
	}
	custody.change("mb_deadline", func(k *l4Key) { k.revoked = true })
	sweep(now, "expired", ends, now+10*minute, "just unbound")
	sweep(now+11*minute, "expired", ends, now+21*minute, "still unbound")
	age()
	sweep(now+30*minute, "expired", ends, now+30*minute+6*hour, "unbound for over a week")
	custody.down = errors.New("custody unreachable")
	sweep(now+7*hour, "expired", ends, now+7*hour+5*minute, "first failure")
	sweep(now+8*hour, "expired", ends, now+8*hour+10*minute, "second failure")
	custody.down = nil
	custody.change("mb_deadline", func(k *l4Key) { k.revoked = false })
	sweep(now+9*hour, "authorized", ends, now+9*hour+6*hour, "bound again")
	past := now - hour
	custody.change("mb_deadline", func(k *l4Key) { k.ended = past })
	sweep(now+16*hour, "expired", past, now+16*hour+10*minute, "ended in custody")

	// Custody refuses a read that lacks any part of the contract.
	custody.change("mb_deadline", func(k *l4Key) { k.ended = 0 })
	spec := ext.OpsCredentialSpec{Type: "webhook_url"}
	call := newOpsID(time.Now())
	for what, c := range map[string]struct {
		use ext.OpsCredentialUse
		ref string
	}{
		"no call id":    {ext.OpsCredentialUse{Spec: spec}, custodyRefPrefix + "mb_deadline"},
		"no type":       {ext.OpsCredentialUse{CallID: call}, custodyRefPrefix + "mb_deadline"},
		"no ref prefix": {ext.OpsCredentialUse{CallID: call, Spec: spec}, "mb_deadline"},
	} {
		_, err := custody.UseMCPCredential(ext.WithOpsCredentialUse(t.Context(), c.use), owner, c.ref, service.ID)
		l4Require(t, errors.Is(err, ext.ErrMCPCredentialGone), "%s released: %v", what, err)
	}
	// The core does not make up a call id for a caller that named none.
	_, err = env.db.ExecContext(ctx, "UPDATE mcp_bindings SET state='authorized' WHERE service_id=?", service.ID)
	l4OK(t, err)
	binding, err := env.app.mcpReadBinding(t.Context(), service.ID, owner)
	l4OK(t, err)
	_, err = env.app.openAuthorizedMCP(t.Context(), binding)
	l4Require(t, err != nil, "%v", "read without a call id was released")
}

func TestNotifyPluginRunsOnlyInTheCloud(t *testing.T) {
	env := newL4Env(t)
	l4Publish(t, env.app, "feishu")
	l4RunPlugins(env.app)
	env.daemon.addonHost = &wire.AddonHostHello{Platform: runtime.GOOS + "-" + runtime.GOARCH}
	client := sessiontests.HTTP(env.router, "alice")
	install := func(input addonInstallInput) *httptest.ResponseRecorder {
		return client.Request(http.MethodPost, "/v1/plugins", input)
	}
	preview := func(body gin.H) wire.PluginInstallPreview {
		w := client.Request(http.MethodPost, "/v1/plugins/inspect", body)
		l4Require(t, w.Code == 200, "inspect: %d %s", w.Code, w.Body)
		var out wire.PluginInstallPreview
		l4OK(t, json.Unmarshal(w.Body.Bytes(), &out))
		return out
	}
	refused := func(w *httptest.ResponseRecorder, what string) {
		t.Helper()
		l4Require(t, w.Code == 422 && strings.Contains(w.Body.String(), "plugin_run_location_not_allowed"), "%s: %d %s", what, w.Code, w.Body)
		var n int
		l4OK(t, env.db.QueryRowContext(dbpolicytest.FixtureContext(t.Context()), "SELECT COUNT(*) FROM addon_installs").Scan(&n))
		l4Eq(t, n, 0, what+" left an install")
	}
	official := preview(gin.H{"name": "feishu"})
	l4Require(t, slices.Equal(official.Permissions.RunOptions, []string{"cloud"}), "official run options %v", official.Permissions.RunOptions)
	refused(install(addonInstallInput{InspectID: official.InspectID, PreviewHash: official.PreviewHash, IdempotencyKey: "on-computer",
		RunOn: wire.PluginRunOn{Kind: "machine", MachineID: "m-mcp-fixture"}}), "official on a computer")

	// The same declaration from anywhere else runs nowhere, remote server or not.
	tool := `{"risk":"write","confirmWrite":true,"label":{"en":"Send"}}`
	origin := serveAddonFixture(t, env.app, "1.0.0", `,"description":{"en":"Send","zh":"发送"},"notify":{"sendTool":"send_message","testTool":"test_webhook","events":["machine_offline"]}`, nil,
		addonFixtureOptions{protocol: "1.5", tools: `{"send_message":` + tool + `,"test_webhook":` + tool + `}`,
			assets: map[string][]byte{"skills/mosaic/SKILL.md": []byte("# Send\n")}})
	other := preview(gin.H{"url": origin})
	l4Eq(t, len(other.Permissions.RunOptions), 0, "third-party run options")
	for _, kind := range []string{"cloud", "remote"} {
		refused(install(addonInstallInput{InspectID: other.InspectID, PreviewHash: other.PreviewHash, IdempotencyKey: "third-" + kind,
			RunOn: wire.PluginRunOn{Kind: kind}}), "third-party "+kind)
	}
}
