package relay

import (
	"bytes"
	"database/sql"
	"testing"

	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
)

func seedL4PlainService(t *testing.T, app *App, id, owner string) {
	t.Helper()
	err := app.mcp.store.transaction(t.Context(), func(tx *sql.Tx) error {
		return insertMCPService(t.Context(), tx, mcpService{
			ID: id, Name: id, DisplayName: id, Scope: "user", ScopeID: owner, State: "enabled",
			AuthKind: "token", Policy: defaultOpsPolicy(), CreatedBy: owner, CreatedAt: 1, UpdatedAt: 1,
		}, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func insertL4LegacyBinding(t *testing.T, app *App, serviceID, member, state string, secretCT []byte, authKind any, methodID any, recipient any, expires any, revoked any, updated int64) {
	t.Helper()
	if revoked == nil {
		revoked = int64(0)
	}
	_, err := app.mcp.store.db.ExecContext(dbpolicytest.FixtureContext(t.Context()), `INSERT INTO mcp_bindings
		(service_id, member, state, secret_ct, expires_at_ms, revoked_at_ms, created_at_ms, updated_at_ms, auth_kind, method_id, recipient_json)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		serviceID, member, state, secretCT, expires, revoked, updated, updated, authKind, methodID, recipient)
	if err != nil {
		t.Fatal(err)
	}
}

func TestL4SweepLegacyConnectSecretsSkipsOAuth(t *testing.T) {
	app, _, _, db := newL4NotifyApp(t)
	ctx := dbpolicytest.FixtureContext(t.Context())
	owner := "user-alice"
	install, pluginService := seedL4NotifyInstall(t, app, owner, "feishu", "active")
	seedL4PlainService(t, app, "mcp_000_bad", owner)
	seedL4PlainService(t, app, "mcp_001_oauth", owner)
	seedL4PlainService(t, app, "mcp_zzz_plain", owner)
	_ = install
	seal := func(service, member, plain string) []byte {
		out, err := app.sealMCP(bindingMCPAAD(service, member), plain)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	// Bad ciphertext row sorts first and must not block later rows.
	insertL4LegacyBinding(t, app, "mcp_000_bad", owner, "authorized", []byte("garbage"), nil, nil, nil, nil, nil, 10)
	// OAuth row must be left completely untouched.
	oauthSecret := seal("mcp_001_oauth", owner, `{"v":2,"fields":{"token":"keep-me"}}`)
	insertL4LegacyBinding(t, app, "mcp_001_oauth", owner, "authorized", oauthSecret, "oauth", "mcp_oauth", `{"kind":"kite_signs"}`, int64(777), int64(888), 20)
	// Plain non-plugin legacy token row migrates to a vault item.
	plainSecret := seal("mcp_zzz_plain", owner, `{"accessToken":"legacy-token"}`)
	insertL4LegacyBinding(t, app, "mcp_zzz_plain", owner, "authorized", plainSecret, nil, nil, nil, int64(123), int64(456), 30)
	// Plugin row: method present, recipient missing -> derived; state/expiry/revocation preserved.
	pluginSecret := seal(pluginService.ID, owner, `{"v":2,"fields":{"webhook_url":"https://open.feishu.cn/hook/sweep"}}`)
	insertL4LegacyBinding(t, app, pluginService.ID, owner, "authorized", pluginSecret, nil, "webhook_plain", nil, int64(321), int64(654), 40)
	// Plugin row missing method with two methods cannot safely derive a recipient.
	missingSecret := seal(pluginService.ID, "user-bob", `{"v":2,"fields":{"webhook_url":"https://open.feishu.cn/hook/missing","extra":"x"}}`)
	insertL4LegacyBinding(t, app, pluginService.ID, "user-bob", "authorized", missingSecret, nil, nil, nil, nil, nil, 50)
	// Row missing both method and recipient without any secret needs user reconnect.
	insertL4LegacyBinding(t, app, pluginService.ID, "user-carol", "authorized", nil, "token", nil, nil, nil, nil, 60)

	out, err := app.sweepLegacyConnectSecrets(ctx)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if out.Migrated < 2 || out.BadCiphertextRemaining < 1 || out.MissingRecipientRemaining < 2 {
		t.Fatalf("sweep counts = %+v", out)
	}
	// OAuth row exact snapshot.
	var secret []byte
	var method, recipient, authKind, state string
	var vaultItem sql.NullString
	var expires, revoked sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT secret_ct, auth_kind, method_id, recipient_json, state, vault_item_id, expires_at_ms, revoked_at_ms
		FROM mcp_bindings WHERE service_id=? AND member=?`, "mcp_001_oauth", owner).Scan(&secret, &authKind, &method, &recipient, &state, &vaultItem, &expires, &revoked); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(secret, oauthSecret) || authKind != "oauth" || method != "mcp_oauth" || recipient != `{"kind":"kite_signs"}` ||
		state != "authorized" || vaultItem.Valid || !expires.Valid || expires.Int64 != 777 || !revoked.Valid || revoked.Int64 != 888 {
		t.Fatalf("oauth row changed: auth=%s method=%s recipient=%s state=%s item=%v exp=%v rev=%v secretEq=%v",
			authKind, method, recipient, state, vaultItem, expires, revoked, bytes.Equal(secret, oauthSecret))
	}
	// Plain legacy row migrated and preserved its state/expiry/revocation.
	var itemID string
	var secretNull sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT vault_item_id, secret_ct, auth_kind, state, expires_at_ms, revoked_at_ms
		FROM mcp_bindings WHERE service_id=? AND member=?`, "mcp_zzz_plain", owner).Scan(&itemID, &secretNull, &authKind, &state, &expires, &revoked); err != nil {
		t.Fatal(err)
	}
	if itemID == "" || secretNull.Valid || authKind != "token" || state != "authorized" || expires.Int64 != 123 || revoked.Int64 != 456 {
		t.Fatalf("plain legacy row = item=%s secret=%v auth=%s state=%s exp=%v rev=%v", itemID, secretNull, authKind, state, expires, revoked)
	}
	held, err := app.mcp.vault.Open(ctx, vaultKey{Scope: "member", ScopeID: owner}, itemID)
	if err != nil || string(held.Fields["token"]) != "legacy-token" {
		t.Fatalf("plain vault fields = %v (%v)", held.Fields, err)
	}
	held.clear()
	// Plugin row migrated with derived recipient and preserved state/expiry/revocation.
	var pluginItem string
	if err := db.QueryRowContext(ctx, `SELECT vault_item_id, secret_ct, method_id, recipient_json, state, expires_at_ms, revoked_at_ms, auth_kind
		FROM mcp_bindings WHERE service_id=? AND member=?`, pluginService.ID, owner).Scan(&pluginItem, &secretNull, &method, &recipient, &state, &expires, &revoked, &authKind); err != nil {
		t.Fatal(err)
	}
	if pluginItem == "" || secretNull.Valid || method != "webhook_plain" || recipient == "" || state != "authorized" ||
		expires.Int64 != 321 || revoked.Int64 != 654 || authKind != "token" {
		t.Fatalf("plugin legacy row = item=%s secret=%v method=%s recipient=%s state=%s exp=%v rev=%v auth=%s",
			pluginItem, secretNull, method, recipient, state, expires, revoked, authKind)
	}
	held, err = app.mcp.vault.Open(ctx, vaultKey{Scope: "member", ScopeID: owner}, pluginItem)
	if err != nil || string(held.Fields["webhook_url"]) != "https://open.feishu.cn/hook/sweep" {
		t.Fatalf("plugin vault fields = %s (%v)", held.Fields["webhook_url"], err)
	}
	held.clear()
	// Bad ciphertext and missing-metadata rows remain for a later reconnect.
	var remaining int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM mcp_bindings WHERE service_id='mcp_000_bad' AND secret_ct IS NOT NULL AND vault_item_id IS NULL").Scan(&remaining); err != nil || remaining != 1 {
		t.Fatalf("bad row changed: %d (%v)", remaining, err)
	}
	var bobItem sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT vault_item_id FROM mcp_bindings WHERE member='user-bob' AND service_id=?", pluginService.ID).Scan(&bobItem); err != nil || bobItem.Valid {
		t.Fatalf("missing-method plugin row was guessed: %v (%v)", bobItem, err)
	}
	// External custodial vault skips all writes and reports the skipped class.
	app.mcp.store.externalItems = true
	skipped, err := app.sweepLegacyConnectSecrets(ctx)
	app.mcp.store.externalItems = false
	if err != nil || skipped.ExternalVaultSkipped == 0 || skipped.Migrated != 0 {
		t.Fatalf("external vault sweep = %+v (%v)", skipped, err)
	}
	var oauthAfter []byte
	if err := db.QueryRowContext(ctx, "SELECT secret_ct FROM mcp_bindings WHERE service_id='mcp_001_oauth' AND member=?", owner).Scan(&oauthAfter); err != nil || !bytes.Equal(oauthAfter, oauthSecret) {
		t.Fatalf("external sweep touched oauth: %v", err)
	}
}
