package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/relay/addon"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
	sessiontests "github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

func notifyFixtureManifest(t *testing.T, provider string) (*addon.Manifest, []byte) {
	t.Helper()
	dir := filepath.Join("addon", "testdata", "protocol-1.5")
	pluginRaw, err := os.ReadFile(filepath.Join(dir, provider+".plugin.json"))
	if err != nil {
		t.Fatal(err)
	}
	mcpRaw, err := os.ReadFile(filepath.Join(dir, provider+".mcp.json"))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := addon.Parse(pluginRaw, mcpRaw)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	return manifest, stored
}

func seedL4NotifyInstall(t *testing.T, app *App, owner, provider, state string) (addonInstall, mcpService) {
	t.Helper()
	manifest, stored := notifyFixtureManifest(t, provider)
	if state == "" {
		state = "active"
	}
	now := time.Now().UTC()
	installID := "ad_" + newOpsID(now)[3:]
	idHash := sha256.Sum256(stored)
	install := addonInstall{
		ID: installID, Scope: "user", ScopeID: owner, Name: provider, ToolPrefix: provider,
		Version: "1.0.0", Source: "official", Origin: "https://plugins.lumenlan.com/v1/packages/" + provider + "/1.0.0/release.json",
		ManifestSHA256: hex.EncodeToString(idHash[:]), ManifestJSON: stored, ArtifactsJSON: []byte(`[]`),
		RunKind: "cloud", State: state, InstalledBy: owner, CreatedAtMS: now.UnixMilli(), UpdatedAtMS: now.UnixMilli(),
	}
	service := mcpService{
		ID: addonServiceID(owner, installID), AddonInstallID: installID, Name: provider,
		DisplayName: addOnLabel(manifest.DisplayName), Scope: "user", ScopeID: owner,
		State: "disabled", AuthKind: "none", Policy: defaultOpsPolicy(),
		CreatedBy: owner, CreatedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli(),
	}
	service = addonServiceOf(service, install, manifest)
	if err := app.addons.insertInstall(t.Context(), install, func(tx *sql.Tx) (string, error) {
		return service.ID, insertMCPService(t.Context(), tx, service, nil)
	}); err != nil {
		t.Fatal(err)
	}
	return install, service
}

func seedL4ConnectedChannel(t *testing.T, app *App, owner string, service mcpService, secret string) {
	t.Helper()
	fields := map[string]string{"webhook_url": "https://open.feishu.cn/open-apis/bot/v2/hook/l4-test"}
	_ = fields
	method := "webhook_plain"
	if secret != "" {
		fields["secret"] = secret
		method = "webhook_signed"
	}
	if err := app.connectSecret(t.Context(), owner, service, connectInput{MethodID: method, Fields: fields, Name: "L4 notify test", autoName: true}); err != nil {
		t.Fatalf("connect notify channel: %v", err)
	}
}

func newL4NotifyApp(t *testing.T) (*App, *gin.Engine, *wsConn, *sql.DB) {
	t.Helper()
	app, router, daemon := setupMCP(t)
	db := app.mcp.store.db
	cleanup := func() {
		ctx := dbpolicytest.FixtureContext(context.Background())
		for _, q := range []string{
			"DELETE FROM addon_notify_subscriptions", "DELETE FROM notify_outbound_channel",
			"DELETE FROM vault_items", "DELETE FROM mcp_bindings",
		} {
			_, _ = db.ExecContext(ctx, q)
		}
	}
	t.Cleanup(cleanup)
	cleanup()
	return app, router, daemon, db
}

func waitL4(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not reached in time")
}

func TestL4LegacyOutboundRemovedAndCompatCompiles(t *testing.T) {
	for _, path := range []string{
		"notify/webhook.go", "notify/webhook_test.go",
		"internal/relay/notify_outbound.go", "internal/relay/notify_outbound_store.go",
		"internal/relay/notify_outbound_store_mysql.go", "../web/src/api/notifyOutbound.ts",
	} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("legacy file still present: %s (%v)", path, err)
		}
	}
	if len(notify.AllOutboundEvents) != 4 || !notify.EventAuthzPending.Valid() || notify.EventAuthzPending == "" {
		t.Fatal("outbound events contract broken")
	}
	if !notify.ProviderFeishu.Valid() || notify.OutboundProvider("nope").Valid() {
		t.Fatal("compat provider validation broken")
	}
	cfg := notify.OutboundChannelConfig{Enabled: true, Events: []notify.OutboundEvent{notify.EventMachineOffline}}
	if !cfg.SubscribedTo(notify.EventMachineOffline) || cfg.SubscribedTo(notify.EventAuthzPending) {
		t.Fatal("compat channel subscription broken")
	}
	if !errors.Is(notify.ErrOutboundMigrated, notify.ErrOutboundMigrated) {
		t.Fatal("migrated sentinel missing")
	}
}

func TestL4NotifySubscriptionMigrationReentryAndCascade(t *testing.T) {
	pg, ctx := historyTestMySQL(t)
	ctx = dbpolicytest.FixtureContext(ctx)
	// 0375 is resumable after a partially applied run / missing ledger row.
	if _, err := pg.db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version=?", addonNotifySubscriptionsMigrationName); err != nil {
		t.Fatal(err)
	}
	if err := pg.migrateSequence(ctx); err != nil {
		t.Fatalf("re-enter 0375: %v", err)
	}
	if err := pg.migrateSequence(ctx); err != nil {
		t.Fatalf("second 0375 re-entry: %v", err)
	}
	var nullable string
	var length int
	if err := pg.db.QueryRowContext(ctx, `SELECT COLUMN_NAME, CHARACTER_MAXIMUM_LENGTH FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='addon_notify_subscriptions' AND COLUMN_NAME='owner'`).Scan(&nullable, &length); err != nil || length != 191 {
		t.Fatalf("owner column = %s/%d (%v)", nullable, length, err)
	}
	var migratedColumn int
	if err := pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME='notify_outbound_channel' AND COLUMN_NAME='migrated_install_id'`).Scan(&migratedColumn); err != nil || migratedColumn != 1 {
		t.Fatalf("migrated_install_id column missing: %d (%v)", migratedColumn, err)
	}
	app, _, _, db := newL4NotifyApp(t)
	owner := "user-l4-cascade"
	install, service := seedL4NotifyInstall(t, app, owner, "feishu", "active")
	if _, err := db.ExecContext(ctx, `INSERT INTO addon_notify_subscriptions
		(owner,install_id,enabled,events_json,last_delivered_at_ms,last_error_code,last_error_at_ms,updated_at_ms)
		VALUES (?,?,1,?,0,'',0,?)`, owner, install.ID, notify.MarshalOutboundEvents([]notify.OutboundEvent{notify.EventAuthzPending}), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO notify_outbound_channel (id,owner,provider,webhook_url,events,enabled,migrated_install_id)
		VALUES (?,?,?,?,?,1,?)`, "nob_cascade_"+install.ID[:6], owner, "feishu", "https://open.feishu.cn/hook", "authz_pending", install.ID); err != nil {
		t.Fatal(err)
	}
	if err := app.addons.deleteInstall(ctx, install, func(tx *sql.Tx) error {
		return deleteAddonService(ctx, tx, service.ID, install.ID)
	}); err != nil {
		t.Fatal(err)
	}
	var subs, marker int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM addon_notify_subscriptions WHERE install_id=?", install.ID).Scan(&subs); err != nil || subs != 0 {
		t.Fatalf("subscription not cascaded: %d (%v)", subs, err)
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM notify_outbound_channel WHERE owner=? AND migrated_install_id='user:uninstalled'", owner).Scan(&marker); err != nil || marker != 1 {
		t.Fatalf("legacy row not marked uninstalled: %d (%v)", marker, err)
	}
	// Account purge removes subscriptions and legacy rows for that owner.
	_, _ = db.ExecContext(ctx, `INSERT INTO addon_notify_subscriptions
		(owner,install_id,enabled,events_json,last_delivered_at_ms,last_error_code,last_error_at_ms,updated_at_ms)
		VALUES (?,?,0,'[]',0,'',0,?)`, owner, "ad_owner_purge_placeholder", 1)
	if err := app.notifySubs.deleteOwner(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM addon_notify_subscriptions WHERE owner=?", owner).Scan(&subs); err != nil || subs != 0 {
		t.Fatalf("owner purge left subscriptions: %d (%v)", subs, err)
	}
}

func TestL4AddonReconnectAndUninstallLockOrder(t *testing.T) {
	app, _, _, db := newL4NotifyApp(t)
	owner := "user-l4-lock"
	install, service := seedL4NotifyInstall(t, app, owner, "feishu", "active")
	_ = seedL4ConnectedChannel
	if err := app.connectSecret(t.Context(), owner, service, connectInput{MethodID: "webhook_plain", Fields: map[string]string{"webhook_url": "https://open.feishu.cn/hook/lock"}, Name: "L4 notify lock", autoName: true}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	done := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_ = app.connectSecret(t.Context(), owner, service, connectInput{MethodID: "webhook_plain", Fields: map[string]string{"webhook_url": "https://open.feishu.cn/hook/lock"}, Name: "L4 notify lock", autoName: true})
		}
	}()
	go func() {
		defer wg.Done()
		time.Sleep(2 * time.Millisecond)
		_ = app.addons.deleteInstall(t.Context(), install, func(tx *sql.Tx) error {
			return deleteAddonService(t.Context(), tx, service.ID, install.ID)
		})
	}()
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("reconnect and uninstall deadlocked")
	}
	var installed int
	_ = db.QueryRow("SELECT COUNT(*) FROM addon_installs WHERE id=?", install.ID).Scan(&installed)
	if installed != 0 {
		t.Fatal("uninstall did not finish")
	}
}

func TestL4NotifyChannelsRESTAndAudit(t *testing.T) {
	app, router, _, db := newL4NotifyApp(t)
	owner := "user-alice"
	install, service := seedL4NotifyInstall(t, app, owner, "feishu", "active")
	client := sessiontests.HTTP(router, "alice")
	w := client.Request(http.MethodGet, "/v1/notify/channels", nil)
	if w.Code != 200 {
		t.Fatalf("list channels: %d %s", w.Code, w.Body)
	}
	raw := w.Body.String()
	if !strings.Contains(raw, `"channels":[`) || !strings.Contains(raw, `"supportedEvents":[`) || !strings.Contains(raw, `"events":[]`) {
		t.Fatalf("channel list slices must be arrays: %s", raw)
	}
	var listed wire.NotifyChannelList
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil || len(listed.Channels) != 1 || listed.Channels[0].InstallID != install.ID {
		t.Fatalf("listed channels = %+v (%v)", listed, err)
	}
	// Enabling an unconnected channel is refused with 409.
	w = client.Request(http.MethodPatch, "/v1/notify/channels/"+install.ID, gin.H{"enabled": true, "events": []string{"authz_pending"}})
	if w.Code != 409 || !strings.Contains(w.Body.String(), "channel_not_connected") {
		t.Fatalf("unconnected enable: %d %s", w.Code, w.Body)
	}
	// Invalid event is a strict 400.
	seedL4ConnectedChannel(t, app, owner, service, "")
	_ = db
	w = client.Request(http.MethodPatch, "/v1/notify/channels/"+install.ID, gin.H{"enabled": true, "events": []string{"made_up"}})
	if w.Code != 400 || !strings.Contains(w.Body.String(), "mcp_input_invalid") {
		t.Fatalf("invalid event: %d %s", w.Code, w.Body)
	}
	w = client.Request(http.MethodPatch, "/v1/notify/channels/"+install.ID, gin.H{"enabled": true, "events": []string{"authz_pending", "machine_offline"}})
	if w.Code != 200 {
		t.Fatalf("patch channel: %d %s", w.Code, w.Body)
	}
	sub, ok, err := app.notifySubs.get(t.Context(), owner, install.ID)
	if err != nil || !ok || !sub.Enabled || !sub.SubscribedTo(notify.EventAuthzPending) || !sub.SubscribedTo(notify.EventMachineOffline) {
		t.Fatalf("subscription not stored: %+v %v %v", sub, ok, err)
	}
	audit := app.audit.Query(AuditQuery{Kind: "notify.subscription_set", Limit: 10})
	if len(audit) != 1 || strings.Contains(audit[0].Detail, "open.feishu.cn") || strings.Contains(audit[0].Detail, "hook/l4-test") {
		t.Fatalf("subscription audit = %+v", audit)
	}
	// Test endpoint: 5s rate limit and successful ok body through the dispatcher hook.
	var tested atomic.Int32
	app.notifyChannels.testFn = func(context.Context, string, string) error { tested.Add(1); return nil }
	w = client.Request(http.MethodPost, "/v1/notify/channels/"+install.ID+"/test", gin.H{})
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatalf("test channel: %d %s", w.Code, w.Body)
	}
	w = client.Request(http.MethodPost, "/v1/notify/channels/"+install.ID+"/test", gin.H{})
	if w.Code != 429 || !strings.Contains(w.Body.String(), "rate_limited") {
		t.Fatalf("test rate limit: %d %s", w.Code, w.Body)
	}
	if tested.Load() != 1 {
		t.Fatalf("test endpoint called delivery %d times", tested.Load())
	}
	if audit := app.audit.Query(AuditQuery{Kind: "mcp.tool.call", Limit: 10}); len(audit) == 0 {
		t.Fatal("test endpoint did not write mcp.tool.call audit")
	}
}

func TestL4NotifyToolsDaemonSnapshotAndSoloGate(t *testing.T) {
	raw, err := os.ReadFile("../../contracts/mcp-tools-daemon.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{sessiontools.ListNotifyChannels, sessiontools.SetNotifySubscription} {
		if !strings.Contains(string(raw), `"`+name+`"`) {
			t.Fatalf("daemon snapshot missing %s", name)
		}
	}
	// Solo hides both tools and rejects the call.
	solo := NewAppWithDeps(&Config{Edition: "solo"}, zap.NewNop(), AppDeps{})
	if !solo.pluginToolUnavailable(sessiontools.ListNotifyChannels) || !solo.pluginToolUnavailable(sessiontools.SetNotifySubscription) {
		t.Fatal("solo did not hide notify tools")
	}
	if _, err := solo.callNotifyChannelTool(t.Context(), mcpCaller{member: "alice"}, sessiontools.ListNotifyChannels, json.RawMessage(`{}`)); err == nil {
		t.Fatal("solo allowed notify MCP call")
	}
	unavailable := map[string]bool{}
	for _, name := range solo.helloAckUnavailableTools() {
		unavailable[name] = true
	}
	if !unavailable[sessiontools.ListNotifyChannels] || !unavailable[sessiontools.SetNotifySubscription] {
		t.Fatalf("solo hello.ack did not hide notify tools: %v", unavailable)
	}
	soloRouter := gin.New()
	solo.RegisterRoutes(soloRouter)
	for _, route := range soloRouter.Routes() {
		if strings.HasPrefix(route.Path, "/v1/notify/channels") {
			t.Fatalf("solo registered notify route %s %s", route.Method, route.Path)
		}
	}
	// Normal MCP surface exposes both tools and dispatches them.
	app2, router, _, _ := newL4NotifyApp(t)
	install2, _ := seedL4NotifyInstall(t, app2, "user-alice", "feishu", "active")
	tools, _ := sessiontests.ListMCPTools(t, sessiontests.HTTP(router, "alice"), func(*http.Request) {})
	found := map[string]bool{}
	for _, tool := range tools {
		found[tool.Name] = true
	}
	if !found[sessiontools.ListNotifyChannels] || !found[sessiontools.SetNotifySubscription] {
		t.Fatalf("notify tools missing from MCP list: %v", found)
	}
	listed, err := app2.callNotifyChannelTool(t.Context(), mcpCaller{member: "user-alice", attended: true}, sessiontools.ListNotifyChannels, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if list, ok := listed.(wire.NotifyChannelList); !ok || len(list.Channels) != 1 || list.Channels[0].InstallID != install2.ID {
		t.Fatalf("notify list tool = %#v", listed)
	}
	if _, err := app2.callNotifyChannelTool(t.Context(), mcpCaller{member: "user-alice", attended: true}, sessiontools.SetNotifySubscription,
		json.RawMessage(`{"installId":"`+install2.ID+`","enabled":false,"events":[]}`)); err != nil {
		t.Fatal(err)
	}
}

func appRouterForTest(t *testing.T, app *App) http.Handler {
	t.Helper()
	router := gin.New()
	app.RegisterRoutes(router)
	return router
}
