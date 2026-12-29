package relay

import (
	"archive/zip"
	"bytes"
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
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/addonsig"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
)

func publishL4NotifyFixture(t *testing.T, app *App, provider string) {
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
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string][]byte{
		"plugin.json":                      pluginRaw,
		"mcp.json":                         mcpRaw,
		"skills/" + provider + "/SKILL.md": []byte("# " + provider + "\n"),
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	artifactSum := sha256.Sum256(buf.Bytes())
	manifestSum := sha256.Sum256(pluginRaw)
	release := addon.Release{
		Name: provider, Version: "1.0.0", Protocol: "1.5", Source: "official",
		ManifestSHA256: hex.EncodeToString(manifestSum[:]),
		Artifacts: []addon.Artifact{{
			Platform: "any",
			URL:      "https://plugins.lumenlan.com/v1/packages/" + provider + "/1.0.0/" + provider + ".zip",
			SHA256:   hex.EncodeToString(artifactSum[:]),
		}},
	}
	record, err := json.Marshal(release)
	if err != nil {
		t.Fatal(err)
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyID := provider + "-1.0.0-l4"
	signature, err := json.Marshal(map[string]string{
		"keyId": keyID, "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(key, record)),
	})
	if err != nil {
		t.Fatal(err)
	}
	app.addons.mu.Lock()
	prior := app.addons.catalog
	index := addon.Index{}
	if prior.index != nil {
		index = *prior.index
	}
	index.Plugins = append(index.Plugins, release)
	app.addons.catalog = addonCatalog{index: &index, keys: append(append(addonsig.KeySet(nil), prior.keys...), addonsig.Key{ID: keyID, Public: pub})}
	app.addons.mu.Unlock()
	app.cfg.addonIndexURL = "https://plugins.lumenlan.com/v1/index.json"
	app.addons.download = &http.Client{Transport: opsTestTransport(func(req *http.Request) (*http.Response, error) {
		var body []byte
		switch path.Base(req.URL.Path) {
		case "release.json":
			body = record
		case "release.json.sig":
			body = signature
		default:
			body = buf.Bytes()
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header)}, nil
	})}
}

func TestL4BackfillNotifyAddonsAndDisconnectMemory(t *testing.T) {
	app, _, _, db := newL4NotifyApp(t)
	ctx := t.Context()
	publishL4NotifyFixture(t, app, "feishu")
	owner := "user-alice"
	install, service := seedL4NotifyInstall(t, app, owner, "feishu", "active")
	seal := func(raw string) []byte {
		out, err := app.box.Seal([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	now := time.Now().UTC()
	insertLegacy := func(id, owner, provider string, webhookEnc, secretEnc []byte, events string, enabled int, created time.Time, migrated any) {
		t.Helper()
		if _, err := db.ExecContext(dbpolicytest.FixtureContext(ctx), `INSERT INTO notify_outbound_channel
			(id, owner, provider, webhook_url, webhook_url_enc, secret, secret_enc, events, enabled, created_at, migrated_install_id)
			VALUES (?,?,?,NULL,?,NULL,?,?,?,?,?)`, id, owner, provider, webhookEnc, secretEnc, events, enabled, created, migrated); err != nil {
			t.Fatal(err)
		}
	}
	insertLegacy("nob_bf_primary", owner, "feishu", seal("https://open.feishu.cn/open-apis/bot/v2/hook/backfill"), seal("signing-secret"), "authz_pending,machine_offline", 1, now, nil)
	insertLegacy("nob_bf_dup", owner, "feishu", seal("https://open.feishu.cn/open-apis/bot/v2/hook/old"), nil, "authz_pending", 1, now.Add(-time.Hour), nil)
	insertLegacy("nob_bf_bad", owner, "dingtalk", []byte("not-ciphertext"), nil, "authz_pending", 1, now, nil)
	insertLegacy("nob_bf_terminal", owner, "wecom", nil, nil, "authz_pending", 1, now, "user:disconnected")
	counts, err := app.runNotifyAddonBackfill(ctx, now)
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if counts.Migrated != 1 || counts.SkippedDuplicates != 1 || counts.DecryptFailed != 1 {
		t.Fatalf("backfill counts = %+v", counts)
	}
	markers := map[string]sql.NullString{}
	for _, id := range []string{"nob_bf_primary", "nob_bf_dup", "nob_bf_bad", "nob_bf_terminal"} {
		var m sql.NullString
		if err := db.QueryRowContext(ctx, "SELECT migrated_install_id FROM notify_outbound_channel WHERE id=?", id).Scan(&m); err != nil {
			t.Fatal(err)
		}
		markers[id] = m
	}
	if markers["nob_bf_primary"].String != install.ID || markers["nob_bf_dup"].String != "skipped:duplicate" ||
		markers["nob_bf_bad"].Valid || markers["nob_bf_terminal"].String != "user:disconnected" {
		t.Fatalf("markers = %+v", markers)
	}
	sub, ok, err := app.notifySubs.get(ctx, owner, install.ID)
	if err != nil || !ok || !sub.Enabled || !sub.SubscribedTo(notify.EventAuthzPending) || !sub.SubscribedTo(notify.EventMachineOffline) || sub.SubscribedTo(notify.EventDelegationDone) {
		t.Fatalf("backfilled subscription = %+v %v %v", sub, ok, err)
	}
	var methodID, recipient, vaultItem string
	var secretNull sql.NullString
	var state string
	var expires, revoked sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT method_id, recipient_json, vault_item_id, secret_ct, state, expires_at_ms, revoked_at_ms
		FROM mcp_bindings WHERE service_id=? AND member=?`, service.ID, owner).Scan(&methodID, &recipient, &vaultItem, &secretNull, &state, &expires, &revoked); err != nil {
		t.Fatal(err)
	}
	if methodID != "webhook_signed" || recipient == "" || vaultItem == "" || secretNull.Valid || state != "authorized" {
		t.Fatalf("backfilled binding = %s/%s/%s secret=%v state=%s", methodID, recipient, vaultItem, secretNull, state)
	}
	held, err := app.mcp.vault.Open(ctx, vaultKey{Scope: "member", ScopeID: owner}, vaultItem)
	if err != nil {
		t.Fatal(err)
	}
	if string(held.Fields["webhook_url"]) != "https://open.feishu.cn/open-apis/bot/v2/hook/backfill" || string(held.Fields["secret"]) != "signing-secret" {
		t.Fatalf("vault fields = %s / %s", held.Fields["webhook_url"], held.Fields["secret"])
	}
	held.clear()

	// User disconnect writes the terminal marker; a restart/backfill never revives it.
	if _, err := app.disconnect(ctx, service.ID, owner); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	var marker sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT migrated_install_id FROM notify_outbound_channel WHERE id='nob_bf_primary'").Scan(&marker); err != nil || marker.String != "user:disconnected" {
		t.Fatalf("disconnect marker = %v (%v)", marker, err)
	}
	if _, err := app.runNotifyAddonBackfill(ctx, now.Add(time.Minute)); err != nil {
		t.Fatalf("second backfill: %v", err)
	}
	var bindings int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM mcp_bindings WHERE service_id=? AND member=?", service.ID, owner).Scan(&bindings); err != nil || bindings != 0 {
		t.Fatalf("disconnected channel revived: %d (%v)", bindings, err)
	}
	if err := db.QueryRowContext(ctx, "SELECT migrated_install_id FROM notify_outbound_channel WHERE id='nob_bf_primary'").Scan(&marker); err != nil || marker.String != "user:disconnected" {
		t.Fatalf("terminal marker changed: %v (%v)", marker, err)
	}
}

func TestL4NotifyConnectRejectsInvalidURLBeforeStoring(t *testing.T) {
	app, _, _, db := newL4NotifyApp(t)
	ctx := dbpolicytest.FixtureContext(t.Context())
	owner := "user-bob"
	_, service := seedL4NotifyInstall(t, app, owner, "feishu", "active")
	for _, bad := range []string{
		"http://open.feishu.cn/hook/x",
		"https://evil.example/hook/x",
		"https://open.feishu.cn.evil.example/hook/x",
		"https://open.feishu.cn:8443/hook/x",
	} {
		err := app.connectSecret(t.Context(), owner, service, connectInput{MethodID: "webhook_plain", Fields: map[string]string{"webhook_url": bad}, Name: "bad", autoName: true})
		if err == nil || mcpFailureCode(err) != "webhook_invalid_host" {
			t.Fatalf("invalid url %q accepted or wrong code: %v", bad, err)
		}
	}
	var bindings, items int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM mcp_bindings WHERE member=?", owner).Scan(&bindings); err != nil || bindings != 0 {
		t.Fatalf("invalid url stored binding: %d (%v)", bindings, err)
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM vault_items WHERE scope_id=?", owner).Scan(&items); err != nil || items != 0 {
		t.Fatalf("invalid url stored vault item: %d (%v)", items, err)
	}
}

func TestL4ChannelHostCompatSixMethodsAndTestSend(t *testing.T) {
	app, _, _, db := newL4NotifyApp(t)
	ctx := t.Context()
	owner := "user-alice"
	install, service := seedL4NotifyInstall(t, app, owner, "feishu", "active")
	if err := app.notifySubs.upsert(ctx, notify.ChannelSubscription{Owner: owner, InstallID: install.ID, Enabled: true,
		Events: []notify.OutboundEvent{notify.EventAuthzPending}, UpdatedAtMS: time.Now().UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	store := app.OutboundChannels()
	list, err := store.ListByOwner(ctx, owner)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListByOwner = %+v (%v)", list, err)
	}
	cfg := list[0]
	if cfg.ID != install.ID || cfg.Provider != "feishu" || cfg.WebhookURL != "" || cfg.Secret != "" || !cfg.Enabled || len(cfg.Events) != 1 {
		t.Fatalf("mapped config = %+v", cfg)
	}
	if got, ok, err := store.Get(ctx, owner, install.ID); err != nil || !ok || got.ID != install.ID || got.WebhookURL != "" {
		t.Fatalf("Get = %+v %v %v", got, ok, err)
	}
	if _, ok, _ := store.Get(ctx, "user-other", install.ID); ok {
		t.Fatal("Get crossed owner boundary")
	}
	if enabled, _ := store.EnabledForEvent(ctx, owner, notify.EventAuthzPending); len(enabled) != 1 {
		t.Fatalf("EnabledForEvent = %+v", enabled)
	}
	if enabled, _ := store.EnabledForEvent(ctx, owner, notify.EventMachineOffline); len(enabled) != 0 {
		t.Fatalf("EnabledForEvent unrelated = %+v", enabled)
	}
	if err := store.Add(ctx, notify.OutboundChannelConfig{}); !errors.Is(err, notify.ErrOutboundMigrated) {
		t.Fatalf("Add err = %v", err)
	}
	if _, err := store.Update(ctx, owner, install.ID, notify.OutboundChannelPatch{}); !errors.Is(err, notify.ErrOutboundMigrated) {
		t.Fatalf("Update err = %v", err)
	}
	if _, err := store.Delete(ctx, owner, install.ID); !errors.Is(err, notify.ErrOutboundMigrated) {
		t.Fatalf("Delete err = %v", err)
	}
	// TestSend maps old id -> migrated_install_id and delegates to the new dispatcher.
	seedL4ConnectedChannel(t, app, owner, service, "")
	insertOld := func(id string, migrated any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `INSERT INTO notify_outbound_channel (id,owner,provider,webhook_url,events,enabled,migrated_install_id)
			VALUES (?,?,?,?,?,1,?)`, id, owner, "feishu", "https://open.feishu.cn/hook", "authz_pending", migrated); err != nil {
			t.Fatal(err)
		}
	}
	insertOld("nob_old_migrated", install.ID)
	insertOld("nob_old_unmigrated", nil)
	insertOld("nob_old_skipped", "skipped:duplicate")
	insertOld("nob_old_disconnected", "user:disconnected")
	var called string
	app.notifyChannels.testFn = func(ctx context.Context, gotOwner, installID string) error {
		if gotOwner != owner {
			t.Errorf("owner = %s", gotOwner)
		}
		called = installID
		return nil
	}
	if err := app.OutboundTester().TestSend(ctx, owner, "nob_old_migrated"); err != nil {
		t.Fatalf("mapped TestSend: %v", err)
	}
	if called != install.ID {
		t.Fatalf("TestSend delegated with %q, want %q", called, install.ID)
	}
	for _, id := range []string{"nob_old_unmigrated", "nob_old_skipped", "nob_old_disconnected", "missing"} {
		called = ""
		if err := app.OutboundTester().TestSend(ctx, owner, id); err == nil {
			t.Fatalf("TestSend %s unexpectedly succeeded", id)
		}
		if called != "" {
			t.Fatalf("TestSend %s delegated despite terminal/unmigrated state", id)
		}
	}
}
