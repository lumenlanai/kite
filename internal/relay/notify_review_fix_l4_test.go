package relay

import (
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
	sessiontests "github.com/lumenlanai/kite/relay/relaytest"
)

func seedL4LegacyPlainRow(t *testing.T, app *App, id, owner, provider, webhook, secret, events string, enabled int, created time.Time) {
	t.Helper()
	var secretValue any
	if secret != "" {
		secretValue = secret
	}
	if _, err := app.mcp.store.db.ExecContext(dbpolicytest.FixtureContext(t.Context()), `INSERT INTO notify_outbound_channel
		(id, owner, provider, webhook_url, webhook_url_enc, secret, secret_enc, events, enabled, created_at)
		VALUES (?,?,?,?,NULL,?,NULL,?,?,?)`, id, owner, provider, webhook, secretValue, events, enabled, created); err != nil {
		t.Fatal(err)
	}
}

func TestL4ReviewSelfHostedAndPluginOAuthUntouched(t *testing.T) {
	app, _, _, db := newL4NotifyApp(t)
	ctx := dbpolicytest.FixtureContext(t.Context())
	owner := "user-alice"
	// Self-hosted OAuth service: mcp_services.auth_kind='oauth' and tokenUrl set;
	// mcp_bindings.auth_kind is NULL with the token ciphertext in secret_ct.
	seedL4PlainService(t, app, "mcp_self_oauth", owner)
	authJSON, _ := json.Marshal(mcpAuthConfig{TokenURL: "https://oauth.example/token", ClientID: "self-client"})
	if _, err := db.ExecContext(ctx, "UPDATE mcp_services SET auth_kind='oauth', auth_json=? WHERE id=?", authJSON, "mcp_self_oauth"); err != nil {
		t.Fatal(err)
	}
	secret, err := app.sealMCP(bindingMCPAAD("mcp_self_oauth", owner), `{"accessToken":"self-access","refreshToken":"self-refresh"}`)
	if err != nil {
		t.Fatal(err)
	}
	updated := time.Now().UnixMilli() - 5000
	insertL4LegacyBinding(t, app, "mcp_self_oauth", owner, "authorized", secret, nil, nil, nil, int64(time.Now().Add(time.Hour).UnixMilli()), 0, updated)
	readRaw := func(serviceID, member string) ([]byte, sql.NullString, sql.NullString, sql.NullString, sql.NullString, int64) {
		t.Helper()
		var ct []byte
		var kind, method, recipient, item sql.NullString
		var upd int64
		if err := db.QueryRowContext(ctx, `SELECT secret_ct, auth_kind, method_id, recipient_json, vault_item_id, updated_at_ms
			FROM mcp_bindings WHERE service_id=? AND member=?`, serviceID, member).Scan(&ct, &kind, &method, &recipient, &item, &upd); err != nil {
			t.Fatal(err)
		}
		return ct, kind, method, recipient, item, upd
	}
	beforeCT, beforeKind, beforeMethod, beforeRecipient, beforeItem, beforeUpd := readRaw("mcp_self_oauth", owner)
	var vaultBefore int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM vault_items WHERE scope='member' AND scope_id=?", owner).Scan(&vaultBefore); err != nil {
		t.Fatal(err)
	}
	out, err := app.sweepLegacyConnectSecrets(ctx)
	if err != nil {
		t.Fatalf("sweep self-hosted oauth: %v", err)
	}
	if out.Migrated != 0 || out.LegacySecretRemaining != 0 {
		t.Fatalf("self-hosted oauth was counted/migrated: %+v", out)
	}
	afterCT, afterKind, afterMethod, afterRecipient, afterItem, afterUpd := readRaw("mcp_self_oauth", owner)
	if string(beforeCT) != string(afterCT) || beforeKind != afterKind || beforeMethod != afterMethod ||
		beforeRecipient != afterRecipient || beforeItem != afterItem || beforeUpd != afterUpd || afterKind.Valid || afterMethod.Valid || afterRecipient.Valid || afterItem.Valid {
		t.Fatalf("self-hosted oauth binding changed: kind=%v method=%v recipient=%v item=%v upd=%d->%d",
			afterKind, afterMethod, afterRecipient, afterItem, beforeUpd, afterUpd)
	}
	var vaultAfter int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM vault_items WHERE scope='member' AND scope_id=?", owner).Scan(&vaultAfter); err != nil {
		t.Fatal(err)
	}
	if vaultAfter != vaultBefore {
		t.Fatalf("self-hosted oauth created vault items: %d->%d", vaultBefore, vaultAfter)
	}
	service, err := app.mcp.store.getService(ctx, "mcp_self_oauth")
	if err != nil {
		t.Fatal(err)
	}
	binding := mcpBinding{SecretCT: afterCT, AuthKind: afterKind.String, MethodID: afterMethod.String, Recipient: afterRecipient.String, ItemID: afterItem.String}
	if !signedIn(service, binding) {
		t.Fatal("self-hosted oauth no longer looks signed in after sweep")
	}
	// A plugin whose only matching connect method is an OAuth method must not
	// be treated as a secret method either.
	install, svc := seedL4NotifyInstall(t, app, owner, "feishu", "active")
	manifest, _ := notifyFixtureManifest(t, "feishu")
	for i := range manifest.Connect.Methods {
		manifest.Connect.Methods[i].Type = "oauth"
	}
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE addon_installs SET manifest_json=? WHERE id=?", manifestJSON, install.ID); err != nil {
		t.Fatal(err)
	}
	pluginSecret, err := app.sealMCP(bindingMCPAAD(svc.ID, owner), `{"v":2,"fields":{"webhook_url":"https://open.feishu.cn/hook/oauth-plugin"}}`)
	if err != nil {
		t.Fatal(err)
	}
	pluginUpdated := time.Now().UnixMilli() - 1000
	insertL4LegacyBinding(t, app, svc.ID, owner, "authorized", pluginSecret, nil, "webhook_plain", nil, nil, nil, pluginUpdated)
	pBeforeCT, pBeforeKind, pBeforeMethod, pBeforeRecipient, pBeforeItem, pBeforeUpd := readRaw(svc.ID, owner)
	out, err = app.sweepLegacyConnectSecrets(ctx)
	if err != nil {
		t.Fatalf("sweep plugin oauth: %v", err)
	}
	if out.Migrated != 0 {
		t.Fatalf("plugin oauth method was migrated: %+v", out)
	}
	pAfterCT, pAfterKind, pAfterMethod, pAfterRecipient, pAfterItem, pAfterUpd := readRaw(svc.ID, owner)
	if string(pBeforeCT) != string(pAfterCT) || pBeforeKind != pAfterKind || pBeforeMethod != pAfterMethod ||
		pBeforeRecipient != pAfterRecipient || pBeforeItem != pAfterItem || pBeforeUpd != pAfterUpd {
		t.Fatalf("plugin oauth binding changed: method=%v item=%v upd=%d->%d", pAfterMethod, pAfterItem, pBeforeUpd, pAfterUpd)
	}
}

func TestL4ReviewVaultReplaceRejectsInvalidNotifyURL(t *testing.T) {
	app, router, _, db := newL4NotifyApp(t)
	owner := "user-alice"
	_, service := seedL4NotifyInstall(t, app, owner, "feishu", "active")
	seedL4ConnectedChannel(t, app, owner, service, "")
	ctx := dbpolicytest.FixtureContext(t.Context())
	var itemID string
	var generation int64
	if err := db.QueryRowContext(ctx, `SELECT id, generation FROM vault_items
		WHERE scope='member' AND scope_id=? AND kind='secret' ORDER BY id LIMIT 1`, owner).Scan(&itemID, &generation); err != nil {
		t.Fatal(err)
	}
	var beforeCT []byte
	if err := db.QueryRowContext(ctx, "SELECT ciphertext FROM vault_items WHERE id=?", itemID).Scan(&beforeCT); err != nil {
		t.Fatal(err)
	}
	client := sessiontests.HTTP(router, "alice")
	for _, bad := range []string{
		"http://169.254.169.254/latest/meta-data",
		"https://attacker.example/hook",
		"https://open.feishu.cn/open-apis/../secret",
		"https://open.feishu.cn/hook#fragment",
		"http://open.feishu.cn/hook",
	} {
		w := client.Request(http.MethodPut, "/v1/vault/items/"+itemID+"/value", map[string]any{
			"fields": map[string]string{"webhook_url": bad}, "generation": generation,
		})
		if w.Code < 400 || !strings.Contains(w.Body.String(), "webhook_invalid_host") {
			t.Fatalf("replace with %q accepted: %d %s", bad, w.Code, w.Body.String())
		}
		var afterCT []byte
		var afterGen int64
		if err := db.QueryRowContext(ctx, "SELECT ciphertext, generation FROM vault_items WHERE id=?", itemID).Scan(&afterCT, &afterGen); err != nil {
			t.Fatal(err)
		}
		if hex.EncodeToString(beforeCT) != hex.EncodeToString(afterCT) || afterGen != generation {
			t.Fatalf("invalid replace %q changed stored vault item", bad)
		}
	}
	held, err := app.mcp.vault.Open(ctx, vaultKey{Scope: "member", ScopeID: owner}, itemID)
	if err != nil || string(held.Fields["webhook_url"]) != "https://open.feishu.cn/open-apis/bot/v2/hook/l4-test" {
		t.Fatalf("stored webhook changed after rejected replaces: %s (%v)", held.Fields["webhook_url"], err)
	}
	held.clear()
}

func TestL4ReviewBackfillBindingLockAndRecheck(t *testing.T) {
	app, _, _, db := newL4NotifyApp(t)
	ctx := dbpolicytest.FixtureContext(t.Context())
	owner := "user-alice"
	publishL4NotifyFixture(t, app, "feishu")
	install, service := seedL4NotifyInstall(t, app, owner, "feishu", "active")
	seedL4LegacyPlainRow(t, app, "nob_lock", owner, "feishu", "https://open.feishu.cn/open-apis/bot/v2/hook/lock", "", "authz_pending", 1, time.Now().UTC())
	// Holding the binding lock blocks the hasInstall backfill path before it can
	// write a connection.
	release, err := app.mcp.bindingLocks.LockCtx(t.Context(), service.ID+"|"+owner)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := app.runNotifyAddonBackfill(t.Context(), time.Now())
		done <- err
	}()
	select {
	case err := <-done:
		release()
		t.Fatalf("backfill finished without binding lock: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	var marker sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT migrated_install_id FROM notify_outbound_channel WHERE id='nob_lock'").Scan(&marker); err != nil || marker.Valid {
		release()
		t.Fatalf("backfill wrote channel while binding lock was held: %v (%v)", marker, err)
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("backfill after releasing lock: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("backfill did not finish after releasing binding lock")
	}
	if err := db.QueryRowContext(ctx, "SELECT migrated_install_id FROM notify_outbound_channel WHERE id='nob_lock'").Scan(&marker); err != nil || marker.String != install.ID {
		t.Fatalf("lock-release backfill marker = %v (%v)", marker, err)
	}
	// In-transaction bindingForUpdate guards a concurrent user reconnect or a
	// revoked state even after the outside check passed.
	manifest, _ := notifyFixtureManifest(t, "feishu")
	method := manifest.Connect.Methods[1]
	kind := vaultType(manifest, method)
	fields := map[string][]byte{"webhook_url": []byte("https://open.feishu.cn/open-apis/bot/v2/hook/race")}
	staged, err := app.mcp.vault.Stage(ctx, vaultKey{Scope: "member", ScopeID: owner}, vaultMaterial{
		Fields: fields, Item: &vaultItemMeta{Name: "race", TypeKey: kind.Key, Labels: vaultLabels{Site: kind.Site, Type: kind.Type, Fields: kind.Fields}},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	recipient, _ := json.Marshal(recipientOf(install, manifest, method))
	row := notifyBackfillRow{id: "nob_lock", owner: owner, provider: "feishu", events: "authz_pending", enabled: true}
	write := notifyBackfillWrite{row: row, install: install, service: service, method: method,
		events: []notify.OutboundEvent{notify.EventAuthzPending}, fields: fields, staged: staged, recipient: recipient, nowMS: time.Now().UnixMilli()}
	for _, state := range []string{"authorized", "revoked"} {
		revokedAt := int64(0)
		if state == "revoked" {
			revokedAt = time.Now().UnixMilli()
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO mcp_bindings
			(service_id,member,state,secret_ct,expires_at_ms,revoked_by,revoked_at_ms,created_at_ms,updated_at_ms,auth_kind)
			VALUES (?,?,?,NULL,NULL,'user',?,?,?,'token')
			ON DUPLICATE KEY UPDATE state=VALUES(state), revoked_by=VALUES(revoked_by), revoked_at_ms=VALUES(revoked_at_ms), updated_at_ms=VALUES(updated_at_ms)`,
			service.ID, owner, state, revokedAt, time.Now().UnixMilli(), time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
		err := app.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
			return app.applyNotifyBackfillWrite(ctx, write, tx)
		})
		if !errors.Is(err, errNotifyBackfillBindingExists) {
			t.Fatalf("apply with %s binding = %v, want binding-exists", state, err)
		}
		var gotState string
		var vaultCount int
		if err := db.QueryRowContext(ctx, "SELECT state FROM mcp_bindings WHERE service_id=? AND member=?", service.ID, owner).Scan(&gotState); err != nil || gotState != state {
			t.Fatalf("existing %s binding overwritten: %s (%v)", state, gotState, err)
		}
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM vault_items WHERE id=?", staged.Ref).Scan(&vaultCount); err != nil || vaultCount != 0 {
			t.Fatalf("rejected apply committed vault item: %d (%v)", vaultCount, err)
		}
	}
}

func TestL4ReviewBackfillOfflineUserDoesNotBlockOnline(t *testing.T) {
	app, _, _, db := newL4NotifyApp(t)
	ctx := dbpolicytest.FixtureContext(t.Context())
	publishL4NotifyFixture(t, app, "feishu")
	seedL4LegacyPlainRow(t, app, "nob_offline", "user-alice", "feishu", "https://open.feishu.cn/open-apis/bot/v2/hook/offline", "", "authz_pending", 1, time.Now().UTC())
	bobInstall, bobService := seedL4NotifyInstall(t, app, "user-bob", "feishu", "active")
	seedL4LegacyPlainRow(t, app, "nob_online", "user-bob", "feishu", "https://open.feishu.cn/open-apis/bot/v2/hook/online", "", "authz_pending", 1, time.Now().Add(-time.Second).UTC())
	now := time.Now()
	counts, err := app.runNotifyAddonBackfill(ctx, now)
	if !errors.Is(err, errNotifyBackfillNoHost) {
		t.Fatalf("backfill err = %v, want no-host", err)
	}
	if counts.NoHost != 1 || counts.Migrated != 1 {
		t.Fatalf("backfill counts = %+v", counts)
	}
	var offlineMarker, onlineMarker sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT migrated_install_id FROM notify_outbound_channel WHERE id='nob_offline'").Scan(&offlineMarker); err != nil || offlineMarker.Valid {
		t.Fatalf("offline marker = %v (%v)", offlineMarker, err)
	}
	if err := db.QueryRowContext(ctx, "SELECT migrated_install_id FROM notify_outbound_channel WHERE id='nob_online'").Scan(&onlineMarker); err != nil || onlineMarker.String != bobInstall.ID {
		t.Fatalf("online marker = %v (%v)", onlineMarker, err)
	}
	if _, ok, err := app.notifySubs.get(ctx, "user-bob", bobInstall.ID); err != nil || !ok {
		t.Fatalf("online subscription missing: %v %v", ok, err)
	}
	if _, err := app.mcpReadBinding(ctx, bobService.ID, "user-bob"); err != nil {
		t.Fatalf("online binding missing: %v", err)
	}
	if app.addonBackfill.notifyNext.IsZero() || app.addonBackfill.notifyAttempts != 1 {
		t.Fatalf("retry not scheduled once: next=%v attempts=%d", app.addonBackfill.notifyNext, app.addonBackfill.notifyAttempts)
	}
}

func TestL4ReviewBackfillRejectsDroppingSigningSecret(t *testing.T) {
	app, _, _, db := newL4NotifyApp(t)
	ctx := dbpolicytest.FixtureContext(t.Context())
	publishL4NotifyFixture(t, app, "wecom")
	seedL4LegacyPlainRow(t, app, "nob_signed", "user-alice", "wecom", "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=abc", "legacy-secret", "authz_pending", 1, time.Now().UTC())
	counts, err := app.runNotifyAddonBackfill(ctx, time.Now())
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if counts.Migrated != 0 {
		t.Fatalf("backfill dropped signing secret: %+v", counts)
	}
	var marker, secret sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT migrated_install_id, secret FROM notify_outbound_channel WHERE id='nob_signed'").Scan(&marker, &secret); err != nil {
		t.Fatal(err)
	}
	if marker.Valid || secret.String != "legacy-secret" {
		t.Fatalf("signed legacy row changed: marker=%v secret=%q", marker, secret.String)
	}
}

func TestL4ReviewDeleteInstallScopedAndIndices(t *testing.T) {
	app, _, _, db := newL4NotifyApp(t)
	ctx := dbpolicytest.FixtureContext(t.Context())
	install, _ := seedL4NotifyInstall(t, app, "user-alice", "feishu", "active")
	nowMS := time.Now().UnixMilli()
	for _, owner := range []string{"user-alice", "user-bob"} {
		if err := app.notifySubs.upsert(ctx, notify.ChannelSubscription{Owner: owner, InstallID: install.ID, Enabled: true, Events: []notify.OutboundEvent{notify.EventAuthzPending}, UpdatedAtMS: nowMS}); err != nil {
			t.Fatal(err)
		}
	}
	for _, owner := range []string{"user-alice", "user-bob"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO notify_outbound_channel (id,owner,provider,webhook_url,events,enabled,migrated_install_id)
			VALUES (?,?,?,?,?,1,?)`, "nob_"+owner, owner, "feishu", "https://open.feishu.cn/hook", "authz_pending", install.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.uninstallAddon(t.Context(), "user-alice", install.ID, "web"); err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	var count int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM addon_notify_subscriptions WHERE install_id=? AND owner='user-bob'", install.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("other owner subscription deleted: %d (%v)", count, err)
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM addon_notify_subscriptions WHERE install_id=? AND owner='user-alice'", install.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("owner subscription remained: %d (%v)", count, err)
	}
	var bobMarker string
	if err := db.QueryRowContext(ctx, "SELECT migrated_install_id FROM notify_outbound_channel WHERE id='nob_user-bob'").Scan(&bobMarker); err != nil || bobMarker != install.ID {
		t.Fatalf("other owner legacy row changed: %q (%v)", bobMarker, err)
	}
	if err := db.QueryRowContext(ctx, "SELECT migrated_install_id FROM notify_outbound_channel WHERE id='nob_user-alice'").Scan(&bobMarker); err != nil || bobMarker != "user:uninstalled" {
		t.Fatalf("uninstalled owner marker = %q (%v)", bobMarker, err)
	}
	for _, index := range []struct{ table, name string }{
		{"addon_notify_subscriptions", "idx_addon_notify_install"},
		{"notify_outbound_channel", "idx_notify_outbound_owner_migrated"},
	} {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.STATISTICS
			WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=? AND INDEX_NAME=?`, index.table, index.name).Scan(&n); err != nil || n == 0 {
			t.Fatalf("missing index %s.%s: %d (%v)", index.table, index.name, n, err)
		}
	}
}

func TestL4ReviewPurgeOwnerAtomicAndBackfillGates(t *testing.T) {
	app, _, _, db := newL4NotifyApp(t)
	ctx := dbpolicytest.FixtureContext(t.Context())
	owner := "user-alice"
	install, _ := seedL4NotifyInstall(t, app, owner, "feishu", "active")
	if err := app.notifySubs.upsert(ctx, notify.ChannelSubscription{Owner: owner, InstallID: install.ID, Enabled: true, Events: []notify.OutboundEvent{notify.EventAuthzPending}, UpdatedAtMS: time.Now().UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	seedL4LegacyPlainRow(t, app, "nob_purge", owner, "feishu", "https://open.feishu.cn/hook", "", "authz_pending", 1, time.Now().UTC())
	if err := app.mcp.store.purgeOwner(ctx, owner); err != nil {
		t.Fatalf("purgeOwner: %v", err)
	}
	for _, table := range []string{"addon_notify_subscriptions", "notify_outbound_channel"} {
		var n int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE owner=?", owner).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s rows survived purgeOwner: %d (%v)", table, n, err)
		}
	}
	// Solo and ops-off skip both startup and retry backfill.
	for _, configure := range []func(*Config){
		func(cfg *Config) { cfg.Edition = "solo" },
		func(cfg *Config) { cfg.opsOff = true },
	} {
		app, _, _, _ := newL4NotifyApp(t)
		seedL4LegacyPlainRow(t, app, "nob_gate", owner, "feishu", "https://open.feishu.cn/hook", "", "authz_pending", 1, time.Now().UTC())
		configure(app.cfg)
		app.backfillNotifyAddons(t.Context())
		app.addonBackfill.notifyNext = time.Now().Add(-time.Second)
		app.retryNotifyAddonBackfill(t.Context(), time.Now())
		var marker sql.NullString
		if err := app.mcp.store.db.QueryRowContext(ctx, "SELECT migrated_install_id FROM notify_outbound_channel WHERE id='nob_gate'").Scan(&marker); err != nil || marker.Valid {
			t.Fatalf("gated backfill mutated row: %v (%v)", marker, err)
		}
	}
}

func TestL4ReviewDeliveryPermanentWhitelist(t *testing.T) {
	for _, code := range []string{"credential_rejected", "plugin_revoked", "mcp_access_revoked", "mcp_binding_expired", "webhook_invalid_host"} {
		if !notifyDeliveryPermanent(addonProblem{Code: code}) {
			t.Fatalf("%s should be permanent", code)
		}
	}
	for _, code := range []string{"ops_upstream_rejected", "runner_unavailable", "connect_outcome_unknown", "ops_outcome_unknown", "rate_limited", "delivery_failed", "mcp_upstream_error"} {
		if notifyDeliveryPermanent(addonProblem{Code: code}) {
			t.Fatalf("%s should be transient", code)
		}
	}
	if notifyDeliveryPermanent(mcpError{code: "rate_limited"}) {
		t.Fatal("rate_limited should be transient")
	}
	d := newNotifyPluginDispatcher(nil, nil, "", zap.NewNop())
	now := time.Unix(1000, 0)
	d.now = func() time.Time { return now }
	key := notifyBackoffKey{owner: "user-alice", installID: "ad_x", version: 1}
	d.noteFailure(key, notifyDeliveryPermanent(addonProblem{Code: "ops_upstream_rejected"}))
	if entry := d.backoff[key]; entry.permanent {
		t.Fatal("transient error was marked permanent")
	}
	now = now.Add(time.Hour)
	if _, blocked := d.backoffBlocked(key); blocked {
		t.Fatal("transient backoff never expired")
	}
	d.noteFailure(key, notifyDeliveryPermanent(addonProblem{Code: "webhook_invalid_host"}))
	now = now.Add(24 * time.Hour)
	if _, blocked := d.backoffBlocked(key); !blocked {
		t.Fatal("permanent backoff expired")
	}
}
