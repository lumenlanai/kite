package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/wire"
)

// legacyConnectSweep is the classified output of one T-27 sweep.
type legacyConnectSweep struct {
	Scanned                   int
	Migrated                  int
	LegacySecretRemaining     int
	MissingRecipientRemaining int
	BadCiphertextRemaining    int
	ExternalVaultSkipped      int
}

type legacyConnectRow struct {
	serviceID, member, authKind, state, methodID, recipient string
	secretCT                                                []byte
	expiresAt, revokedAt, updatedAt                         sql.NullInt64
}

var errLegacyConnectRowMoved = errors.New("legacy connection row changed")

const legacyConnectBatch = 100

func (a *App) sweepLegacyConnectSecretsImpl(ctx context.Context) (legacyConnectSweep, error) {
	var out legacyConnectSweep
	if a.mcp == nil || a.mcp.store.db == nil || a.box == nil {
		return out, nil
	}
	if a.mcpCredentialVault() != nil || a.mcp.store.externalItems {
		var count int
		if err := a.mcp.store.db.QueryRowContext(ctx, legacyConnectRemainingSQL).Scan(&count); err != nil {
			return out, err
		}
		out.ExternalVaultSkipped = count
		return out, nil
	}
	var cursorService, cursorMember string
	for {
		rows, err := a.loadLegacyConnectBatch(ctx, cursorService, cursorMember)
		if err != nil {
			return out, err
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			cursorService, cursorMember = row.serviceID, row.member
			out.Scanned++
			migrated, bad, err := a.sweepLegacyConnectRow(ctx, row)
			if err != nil {
				return out, err
			}
			if migrated {
				out.Migrated++
			}
			if bad {
				out.BadCiphertextRemaining++
			}
		}
		if len(rows) < legacyConnectBatch {
			break
		}
	}
	if err := a.countLegacyConnectRemaining(ctx, &out); err != nil {
		return out, err
	}
	a.log.Info("legacy connection secret sweep finished",
		zap.Int("migrated", out.Migrated),
		zap.Int("legacy_secret_remaining", out.LegacySecretRemaining),
		zap.Int("missing_recipient_remaining", out.MissingRecipientRemaining),
		zap.Int("bad_ciphertext_remaining", out.BadCiphertextRemaining),
		zap.Int("external_vault_skipped", out.ExternalVaultSkipped))
	return out, nil
}

const legacyConnectRemainingSQL = `SELECT COUNT(*) FROM mcp_bindings
	WHERE COALESCE(auth_kind,'') <> 'oauth' AND secret_ct IS NOT NULL`

func (a *App) loadLegacyConnectBatch(ctx context.Context, service, member string) ([]legacyConnectRow, error) {
	rows, err := a.mcp.store.db.QueryContext(ctx, `SELECT service_id, member, COALESCE(auth_kind,''), state,
		secret_ct, expires_at_ms, revoked_at_ms, updated_at_ms, COALESCE(method_id,''), COALESCE(recipient_json,'')
		FROM mcp_bindings
		WHERE COALESCE(auth_kind,'') <> 'oauth'
		  AND (secret_ct IS NOT NULL OR method_id IS NULL OR recipient_json IS NULL)
		  AND (service_id, member) > (?, ?)
		ORDER BY service_id, member LIMIT ?`, service, member, legacyConnectBatch)
	if err != nil {
		return nil, err
	}
	return mcpRows(rows, err, func(row interface{ Scan(...any) error }) (legacyConnectRow, error) {
		var v legacyConnectRow
		err := row.Scan(&v.serviceID, &v.member, &v.authKind, &v.state, &v.secretCT,
			&v.expiresAt, &v.revokedAt, &v.updatedAt, &v.methodID, &v.recipient)
		return v, err
	})
}

func (a *App) countLegacyConnectRemaining(ctx context.Context, out *legacyConnectSweep) error {
	if err := a.mcp.store.db.QueryRowContext(ctx, legacyConnectRemainingSQL).Scan(&out.LegacySecretRemaining); err != nil {
		return err
	}
	return a.mcp.store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM mcp_bindings b
		JOIN mcp_services s ON s.id=b.service_id
		WHERE COALESCE(b.auth_kind,'') <> 'oauth' AND s.addon_install_id IS NOT NULL
		  AND (b.recipient_json IS NULL OR b.method_id IS NULL)`).Scan(&out.MissingRecipientRemaining)
}

func parseLegacyStoredCredential(text string) (map[string][]byte, bool) {
	var envelope struct {
		Version     int               `json:"v"`
		Fields      map[string]string `json:"fields"`
		Token       string            `json:"token"`
		AccessToken string            `json:"accessToken"`
		Refresh     string            `json:"refreshToken"`
	}
	if json.Unmarshal([]byte(text), &envelope) != nil {
		return nil, false
	}
	if envelope.Version == 2 && len(envelope.Fields) > 0 {
		fields := make(map[string][]byte, len(envelope.Fields))
		for key, value := range envelope.Fields {
			if !validMCPToken(value) {
				clearFields(fields)
				return nil, false
			}
			fields[key] = []byte(value)
		}
		return fields, true
	}
	token := envelope.AccessToken
	if token == "" {
		token = envelope.Token
	}
	if !validMCPToken(token) {
		return nil, false
	}
	fields := map[string][]byte{"token": []byte(token)}
	if validMCPToken(envelope.Refresh) {
		fields["refresh_token"] = []byte(envelope.Refresh)
	}
	return fields, true
}

func sortedFieldKeys(fields map[string][]byte) []string {
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func legacyMethodTokenField(manifest *addon.Manifest, method addon.ConnectMethod, fields map[string][]byte) {
	if len(fields) != 1 {
		return
	}
	if _, ok := fields["token"]; !ok || len(method.Fields) != 1 {
		return
	}
	if method.Fields[0].Key == "token" {
		return
	}
	fields[method.Fields[0].Key] = fields["token"]
	delete(fields, "token")
}

func (a *App) migrateDerivedMethod(ctx context.Context, service mcpService, row legacyConnectRow, fields map[string][]byte) (addonInstall, *addon.Manifest, addon.ConnectMethod, string, bool) {
	if service.AddonInstallID == "" {
		return addonInstall{}, nil, addon.ConnectMethod{}, "", true
	}
	install, err := a.addons.getInstall(ctx, service.AddonInstallID)
	if err != nil {
		return addonInstall{}, nil, addon.ConnectMethod{}, "", false
	}
	manifest, err := install.manifest()
	if err != nil || !manifest.TakesConnection() {
		return addonInstall{}, nil, addon.ConnectMethod{}, "", false
	}
	var method addon.ConnectMethod
	var ok bool
	if row.methodID != "" {
		method, ok = bindingMethod(manifest, row.methodID)
	} else {
		methods := manifest.ConnectMethods()
		if len(methods) == 1 {
			method, ok = methods[0], true
		} else {
			var matches []addon.ConnectMethod
			keys := sortedFieldKeys(fields)
			for _, candidate := range methods {
				if candidate.Type != "secret" {
					continue
				}
				methodKeys := make([]string, 0, len(candidate.Fields))
				for _, field := range candidate.Fields {
					methodKeys = append(methodKeys, field.Key)
				}
				slices.Sort(methodKeys)
				if slices.Equal(methodKeys, keys) {
					matches = append(matches, candidate)
				}
			}
			if len(matches) == 1 {
				method, ok = matches[0], true
			}
		}
	}
	if !ok {
		return addonInstall{}, manifest, addon.ConnectMethod{}, "", false
	}
	legacyMethodTokenField(manifest, method, fields)
	recipient := row.recipient
	if recipient == "" {
		raw, err := json.Marshal(recipientOf(install, manifest, method))
		if err != nil {
			return addonInstall{}, manifest, addon.ConnectMethod{}, "", false
		}
		recipient = string(raw)
	}
	return install, manifest, method, recipient, true
}

func (a *App) sweepLegacyConnectRow(ctx context.Context, row legacyConnectRow) (migrated, bad bool, err error) {
	if len(row.secretCT) == 0 {
		return false, false, nil
	}
	plain, ok, _ := a.openMCP(row.secretCT, bindingMCPAAD(row.serviceID, row.member))
	if !ok {
		return false, true, nil
	}
	defer clear([]byte(plain))
	fields, ok := parseLegacyStoredCredential(plain)
	if !ok {
		return false, true, nil
	}
	service, svcErr := a.mcp.store.getService(ctx, row.serviceID)
	if errors.Is(svcErr, sql.ErrNoRows) {
		clearFields(fields)
		return false, false, nil
	}
	if svcErr != nil {
		clearFields(fields)
		return false, false, svcErr
	}
	_, _, method, recipient, derivable := a.migrateDerivedMethod(ctx, service, row, fields)
	if !derivable {
		clearFields(fields)
		return false, false, nil
	}
	methodID := row.methodID
	if method.ID != "" {
		methodID = method.ID
	}
	name := mcpTrimRunes(strings.TrimSpace(service.DisplayName), vaultNameRunes)
	if name == "" {
		name = mcpTrimRunes(strings.TrimSpace(service.Name), vaultNameRunes)
	}
	labels, _ := json.Marshal(vaultLabels{
		Site: wire.LocalText{ZH: service.DisplayName, EN: service.DisplayName},
		Type: wire.LocalText{ZH: method.Label.ZH, EN: method.Label.EN},
	})
	staged, err := a.mcp.vault.Stage(ctx, vaultKey{Scope: "member", ScopeID: row.member}, vaultMaterial{
		Fields: fields,
		Item: &vaultItemMeta{Name: name, TypeKey: "legacy_connect", Labels: vaultLabels{
			Site: wire.LocalText{ZH: service.DisplayName, EN: service.DisplayName},
			Type: wire.LocalText{ZH: method.Label.ZH, EN: method.Label.EN},
		}},
	}, 0)
	_ = labels
	if err != nil {
		clearFields(fields)
		return false, false, err
	}
	release, err := a.mcp.bindingLocks.LockCtx(ctx, row.serviceID+"|"+row.member)
	if err != nil {
		clearFields(fields)
		return false, false, err
	}
	defer release()
	err = a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		var (
			currentUpdated sql.NullInt64
			currentKind    string
			currentSecret  []byte
		)
		err := tx.QueryRowContext(ctx, `SELECT updated_at_ms, COALESCE(auth_kind,''), secret_ct
			FROM mcp_bindings WHERE service_id=? AND member=? FOR UPDATE`,
			row.serviceID, row.member).Scan(&currentUpdated, &currentKind, &currentSecret)
		if errors.Is(err, sql.ErrNoRows) {
			return errLegacyConnectRowMoved
		}
		if err != nil {
			return err
		}
		if currentKind == "oauth" || len(currentSecret) == 0 || currentUpdated != row.updatedAt {
			return errLegacyConnectRowMoved
		}
		if err := staged.Commit(tx); err != nil {
			return err
		}
		var ciphertext []byte
		if err := tx.QueryRowContext(ctx, "SELECT ciphertext FROM vault_items WHERE id=?", staged.Ref).Scan(&ciphertext); err != nil {
			return err
		}
		opened, err := (builtinConnectVault{app: a}).open(vaultItemAAD("member", row.member, staged.Ref), ciphertext)
		if err != nil {
			return err
		}
		matches := len(opened.Fields) == len(fields)
		for key, want := range fields {
			if string(opened.Fields[key]) != string(want) {
				matches = false
			}
		}
		for _, value := range opened.Fields {
			clear(value)
		}
		if !matches {
			return errors.New("vault verify read mismatch")
		}
		authKind := row.authKind
		if authKind == "" {
			authKind = "token"
		}
		var methodValue, recipientValue any
		if methodID != "" {
			methodValue = methodID
		}
		if recipient != "" {
			recipientValue = recipient
		}
		result, err := tx.ExecContext(ctx, `UPDATE mcp_bindings
			SET vault_item_id=?, secret_ct=NULL, auth_kind=?, method_id=?, recipient_json=?,
			    updated_at_ms=GREATEST(updated_at_ms+1, ?)
			WHERE service_id=? AND member=? AND updated_at_ms=? AND COALESCE(auth_kind,'') <> 'oauth'`,
			staged.Ref, authKind, methodValue, recipientValue, time.Now().UnixMilli(),
			row.serviceID, row.member, row.updatedAt.Int64)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errLegacyConnectRowMoved
		}
		return nil
	})
	clearFields(fields)
	if errors.Is(err, errLegacyConnectRowMoved) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return true, false, nil
}
