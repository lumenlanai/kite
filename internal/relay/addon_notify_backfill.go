package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/addonpins"
	"github.com/lumenlanai/kite/internal/addonsig"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

var (
	errNotifyBackfillDirectoryUnavailable = errors.New("notify backfill directory unavailable")
	errNotifyBackfillNoHost               = errors.New("notify backfill has no available host")
	errNotifyBackfillSecretUnsupported    = errors.New("notify backfill signing secret has no matching method")
	errNotifyBackfillBindingExists        = errors.New("notify backfill binding already exists")
)

// notifyBackfillCounts reports one pass of the startup backfill.
type notifyBackfillCounts struct {
	Migrated          int
	SkippedDuplicates int
	DecryptFailed     int
	ExternalVault     int
	NoHost            int
}

type notifyBackfillRow struct {
	id, owner, provider, events string
	webhookPlain                sql.NullString
	webhookEnc                  []byte
	secretPlain                 sql.NullString
	secretEnc                   []byte
	enabled                     bool
	createdAt                   time.Time
}

// backfillNotifyAddons runs the legacy channel backfill and the T-27 legacy
// credential sweep under the single startup backfill gate.
func (a *App) notifyBackfillEnabled() bool {
	return a != nil && a.cfg != nil && !a.cfg.soloRelay() && a.opsEnabled()
}

func (a *App) backfillNotifyAddons(parent context.Context) {
	if a.addons.db == nil || !a.notifyBackfillEnabled() {
		return
	}
	if !a.addonBackfill.acquire(parent, true) {
		return
	}
	defer a.addonBackfill.release()
	a.addonBackfill.notifyAttempts = 0
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	if _, err := a.sweepLegacyConnectSecrets(ctx); err != nil {
		a.log.Warn("legacy connection secret sweep failed", zap.Error(err))
	}
	if _, err := a.runNotifyAddonBackfill(ctx, time.Now()); err != nil {
		a.log.Warn("notification channel backfill failed", zap.Error(err))
	}
}

func (a *App) retryNotifyAddonBackfill(ctx context.Context, now time.Time) {
	if a.addons.db == nil || !a.notifyBackfillEnabled() {
		return
	}
	state := &a.addonBackfill
	if !state.acquire(ctx, false) {
		return
	}
	defer state.release()
	if state.notifyNext.IsZero() || now.Before(state.notifyNext) || state.notifyAttempts >= notifyBackfillRetryMax {
		return
	}
	if _, err := a.runNotifyAddonBackfill(ctx, now); err != nil {
		a.log.Warn("notification channel backfill retry failed", zap.Error(err))
	}
}

func (a *App) scheduleNotifyBackfillRetry(now time.Time, err error) {
	state := &a.addonBackfill
	delays := []time.Duration{30 * time.Second, 60 * time.Second, 180 * time.Second, 300 * time.Second}
	idx := min(state.notifyAttempts, len(delays)-1)
	delay := delays[idx]
	state.notifyNext = now.Add(delay)
	state.notifyAttempts++
	if a.metrics != nil {
		a.metrics.notifyBackfillRetries.Inc()
	}
	a.log.Warn("notification channel backfill deferred", zap.Error(err), zap.Duration("retryIn", delay), zap.Int("attempt", state.notifyAttempts))
}

func (a *App) loadNotifyBackfillRows(ctx context.Context) ([]notifyBackfillRow, error) {
	rows, err := a.addons.db.QueryContext(ctx, `SELECT id, owner, provider, webhook_url, webhook_url_enc,
		secret, secret_enc, events, enabled, created_at
		FROM notify_outbound_channel WHERE migrated_install_id IS NULL
		ORDER BY owner, provider, enabled DESC, created_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	return mcpRows(rows, err, func(row interface{ Scan(...any) error }) (notifyBackfillRow, error) {
		var v notifyBackfillRow
		err := row.Scan(&v.id, &v.owner, &v.provider, &v.webhookPlain, &v.webhookEnc,
			&v.secretPlain, &v.secretEnc, &v.events, &v.enabled, &v.createdAt)
		return v, err
	})
}

func (a *App) decryptNotifyBackfillValue(plain sql.NullString, enc []byte) (string, error) {
	if len(enc) > 0 {
		if a.box == nil {
			return "", errors.New("secret box unavailable")
		}
		opened, err := a.box.Open(enc)
		if err != nil {
			return "", err
		}
		defer clear(opened)
		return string(opened), nil
	}
	if plain.Valid {
		return plain.String, nil
	}
	return "", nil
}

func (a *App) notifyProviderPin(provider string) (addonpins.Pin, bool) {
	for _, pin := range a.addonPinsForTest {
		if pin.Name == provider {
			return pin, true
		}
	}
	return addonpins.NotifyProviderPin(provider)
}

func (a *App) runNotifyAddonBackfill(ctx context.Context, now time.Time) (notifyBackfillCounts, error) {
	var counts notifyBackfillCounts
	if a.addons.db == nil {
		return counts, nil
	}
	rows, err := a.loadNotifyBackfillRows(ctx)
	if err != nil {
		return counts, err
	}
	if len(rows) == 0 {
		a.addonBackfill.notifyNext = time.Time{}
		a.addonBackfill.notifyAttempts = 0
		return counts, nil
	}
	if a.mcpCredentialVault() != nil || (a.mcp != nil && a.mcp.store.externalItems) {
		counts.ExternalVault = len(rows)
		if a.metrics != nil {
			a.metrics.notifyBackfillRetries.Inc()
		}
		return counts, nil
	}
	type groupKey struct{ owner, provider string }
	groups := make(map[groupKey][]notifyBackfillRow)
	var order []groupKey
	for _, row := range rows {
		key := groupKey{row.owner, row.provider}
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], row)
	}
	var deferredErr error
	for _, key := range order {
		group := groups[key]
		primary := group[0]
		migrated, err := a.migrateNotifyBackfillRow(ctx, primary, now)
		switch {
		case err == nil && migrated:
			counts.Migrated++
			for _, extra := range group[1:] {
				if err := a.markNotifyBackfillRow(ctx, extra.id, "skipped:duplicate"); err == nil {
					counts.SkippedDuplicates++
				}
			}
		case errors.Is(err, errNotifyBackfillDirectoryUnavailable):
			a.scheduleNotifyBackfillRetry(now, err)
			return counts, err
		case errors.Is(err, errNotifyBackfillNoHost):
			counts.NoHost++
			deferredErr = err
			continue
		case errors.Is(err, errNotifyBackfillDecrypt):
			counts.DecryptFailed++
			a.log.Warn("notification channel row could not be decrypted", zap.String("id", primary.id))
		case err != nil:
			a.log.Warn("notification channel row skipped", zap.String("id", primary.id), zap.Error(err))
		}
	}
	if deferredErr != nil {
		a.scheduleNotifyBackfillRetry(now, deferredErr)
		return counts, deferredErr
	}
	a.addonBackfill.notifyNext = time.Time{}
	a.addonBackfill.notifyAttempts = 0
	return counts, nil
}

var errNotifyBackfillDecrypt = errors.New("notification channel row decrypt failed")

func (a *App) markNotifyBackfillRow(ctx context.Context, id, marker string) error {
	_, err := a.addons.db.ExecContext(ctx,
		"UPDATE notify_outbound_channel SET migrated_install_id=? WHERE id=? AND migrated_install_id IS NULL", marker, id)
	return err
}

func (a *App) notifyBackfillHost(ctx context.Context, owner string) (runKind, machine string, ok bool) {
	if a.addonRunner.Load() != nil {
		return "cloud", "", true
	}
	for _, id := range a.ownedMachineIDs(owner, "") {
		if a.addonMachineReady(id) {
			return "machine", id, true
		}
	}
	return "", "", false
}

func (a *App) readNotifyBackfillRelease(pin addonpins.Pin) (addon.Release, error) {
	if (a.cfg.addonDir == "" && a.cfg.addonPreloadDir == "") || !filepath.IsLocal(pin.Name) ||
		filepath.Base(pin.Name) != pin.Name || !filepath.IsLocal(pin.Version) || filepath.Base(pin.Version) != pin.Version {
		return addon.Release{}, errNotifyBackfillDirectoryUnavailable
	}
	roots := make([]string, 0, 2)
	if a.cfg.addonDir != "" {
		roots = append(roots, filepath.Join(a.cfg.addonDir, "preload"))
	}
	if a.cfg.addonPreloadDir != "" {
		roots = append(roots, a.cfg.addonPreloadDir)
	}
	var body, signature []byte
	var err error
	for _, root := range roots {
		dir := filepath.Join(root, "releases", pin.Name, pin.Version)
		if body, err = readBackfillFile(filepath.Join(dir, "release.json"), 1<<20); err != nil {
			continue
		}
		if signature, err = readBackfillFile(filepath.Join(dir, "release.json.sig"), 4096); err == nil {
			break
		}
	}
	if err != nil {
		return addon.Release{}, errNotifyBackfillDirectoryUnavailable
	}
	digest := pin.ReleaseSHA256
	if digest == "" {
		sum := sha256.Sum256(body)
		digest = hex.EncodeToString(sum[:])
	}
	keys := addonsig.Official()
	if a.addonKeysForTest != nil {
		keys = a.addonKeysForTest
	}
	release, err := addon.VerifyPinnedRelease(body, signature, pin.Name, pin.Version, digest, keys)
	if err != nil {
		return addon.Release{}, errors.New("official notify plugin release verification failed")
	}
	return release, nil
}

func (a *App) readNotifyBackfillPackage(pin addonpins.Pin) (addonCandidate, error) {
	release, err := a.readNotifyBackfillRelease(pin)
	if err != nil {
		return addonCandidate{}, err
	}
	target, found := addonArtifactFor(release.Artifacts, "any")
	if !found {
		target = release.Artifacts[0]
	}
	var archive []byte
	for _, artifact := range release.Artifacts {
		data, ok := a.readLocalAddonArtifact(artifact.SHA256)
		if !ok {
			return addonCandidate{}, errNotifyBackfillDirectoryUnavailable
		}
		if artifact == target {
			archive = data
		}
	}
	files, err := addonPackageFiles(archive)
	if err != nil || !addonMatchesDigest(files.PluginJSON, release.ManifestSHA256) {
		return addonCandidate{}, errors.New("preloaded notify plugin manifest digest mismatch")
	}
	manifest, err := addon.Parse(files.PluginJSON, files.MCPJSON)
	if err != nil {
		return addonCandidate{}, err
	}
	if manifest.Name != pin.Name || manifest.ToolPrefix != pin.Name || manifest.Version != pin.Version ||
		manifest.Protocol != release.Protocol || manifest.Notify == nil {
		return addonCandidate{}, errors.New("preloaded notify plugin manifest does not match the pin")
	}
	candidate := addonCandidate{Release: release, Manifest: manifest, Skill: files.Skill,
		Origin: addon.PackageOrigin + "/v1/packages/" + pin.Name + "/" + pin.Version + "/release.json"}
	if icon, ok := addon.SelectIcon(files.Icons); ok {
		candidate.Icon, manifest.Icon = &icon, &icon.IconRef
	}
	return candidate, nil
}

func (a *App) resolveNotifyBackfillCandidate(ctx context.Context, owner string, pin addonpins.Pin) (addonCandidate, error) {
	candidate, err := a.readNotifyBackfillPackage(pin)
	if err == nil {
		return candidate, nil
	}
	a.addons.mu.RLock()
	index := a.addons.catalog.index
	a.addons.mu.RUnlock()
	if index == nil {
		return addonCandidate{}, errNotifyBackfillDirectoryUnavailable
	}
	input := addonInstallInput{Name: pin.Name, Version: pin.Version, Scope: "user", actor: owner}
	candidate, err = a.resolveAddonCandidate(ctx, input)
	if err != nil {
		var problem addonProblem
		if errors.As(err, &problem) && problem.Code == "plugin_unavailable" {
			return addonCandidate{}, errNotifyBackfillDirectoryUnavailable
		}
		return addonCandidate{}, err
	}
	if candidate.Manifest.Notify == nil || candidate.Release.Source != "official" {
		return addonCandidate{}, errors.New("notify backfill requires an official notify plugin")
	}
	return candidate, nil
}

func pickNotifyBackfillMethod(manifest *addon.Manifest, hasSecret bool) (addon.ConnectMethod, bool) {
	var withSecret, plain []addon.ConnectMethod
	for _, method := range manifest.ConnectMethods() {
		if method.Type != "secret" {
			continue
		}
		hasURL := false
		hasExtra := false
		for _, field := range method.Fields {
			switch field.Key {
			case notifyWebhookURLField:
				hasURL = true
			default:
				hasExtra = true
			}
		}
		if !hasURL {
			continue
		}
		if hasExtra {
			withSecret = append(withSecret, method)
		} else {
			plain = append(plain, method)
		}
	}
	if hasSecret {
		if len(withSecret) > 0 {
			return withSecret[0], true
		}
		return addon.ConnectMethod{}, false
	}
	if len(plain) > 0 {
		return plain[0], true
	}
	return addon.ConnectMethod{}, false
}

func notifyBackfillFields(method addon.ConnectMethod, webhook, secret string) map[string][]byte {
	fields := make(map[string][]byte)
	for _, field := range method.Fields {
		switch field.Key {
		case notifyWebhookURLField:
			fields[field.Key] = []byte(webhook)
		case "secret":
			if secret != "" {
				fields[field.Key] = []byte(secret)
			}
		default:
			if field.Key != notifyWebhookURLField && secret != "" {
				fields[field.Key] = []byte(secret)
			}
		}
	}
	return fields
}

type notifyBackfillWrite struct {
	row       notifyBackfillRow
	install   addonInstall
	service   mcpService
	method    addon.ConnectMethod
	events    []notify.OutboundEvent
	fields    map[string][]byte
	staged    stagedSecret
	recipient []byte
	nowMS     int64
}

func (a *App) applyNotifyBackfillWrite(ctx context.Context, w notifyBackfillWrite, tx *sql.Tx) error {
	current, err := a.mcp.store.bindingForUpdate(ctx, tx, w.service.ID, w.row.owner)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		if current.Stored == "revoked" || current.Stored != "" || current.State != "" {
			return errNotifyBackfillBindingExists
		}
	}
	if err := connectBinding(ctx, tx, vaultBinding{
		ServiceID: w.service.ID, Member: w.row.owner, ItemID: w.staged.Ref,
		MethodID: w.method.ID, Recipient: string(w.recipient),
	}); err != nil {
		return err
	}
	if err := w.staged.Commit(tx); err != nil {
		return err
	}
	var ciphertext []byte
	if err := tx.QueryRowContext(ctx, "SELECT ciphertext FROM vault_items WHERE id=?", w.staged.Ref).Scan(&ciphertext); err != nil {
		return err
	}
	opened, err := (builtinConnectVault{app: a}).open(vaultItemAAD("member", w.row.owner, w.staged.Ref), ciphertext)
	if err != nil {
		return err
	}
	defer func() {
		for _, value := range opened.Fields {
			clear(value)
		}
	}()
	for key, want := range w.fields {
		if string(opened.Fields[key]) != string(want) {
			return errors.New("vault verify read mismatch")
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO addon_notify_subscriptions
		(owner, install_id, enabled, events_json, last_delivered_at_ms, last_error_code, last_error_at_ms, updated_at_ms)
		VALUES (?,?,?,?,0,'',0,?)
		ON DUPLICATE KEY UPDATE enabled=VALUES(enabled), events_json=VALUES(events_json),
		  updated_at_ms=GREATEST(updated_at_ms+1, VALUES(updated_at_ms))`,
		w.row.owner, w.install.ID, w.row.enabled, notify.MarshalOutboundEvents(w.events), w.nowMS); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx,
		"UPDATE notify_outbound_channel SET migrated_install_id=? WHERE id=? AND owner=? AND migrated_install_id IS NULL",
		w.install.ID, w.row.id, w.row.owner)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("notification channel row changed during backfill")
	}
	return nil
}

func (a *App) insertNotifyBackfillInstall(ctx context.Context, w notifyBackfillWrite, candidate addonCandidate, now time.Time) error {
	install, service := w.install, w.service
	err := a.addons.insertInstall(ctx, install, func(tx *sql.Tx) (string, error) {
		if err := storeAddonViews(ctx, tx, install, candidate, w.nowMS); err != nil {
			return "", err
		}
		if err := insertMCPService(ctx, tx, service, nil); err != nil {
			return "", err
		}
		if candidate.Skill != "" {
			if err := insertMCPSkill(ctx, tx, mcpSkill{
				ID: "skill_" + newOpsID(now)[3:], Name: install.Name, AddonInstallID: install.ID,
				Scope: "user", ScopeID: w.row.owner, Title: service.DisplayName,
				Summary: candidate.Manifest.Description, Body: candidate.Skill, ToolRefs: []string{},
				State: "disabled", Version: 1, CreatedBy: w.row.owner, UpdatedBy: w.row.owner,
				CreatedAt: w.nowMS, UpdatedAt: w.nowMS,
			}); err != nil {
				return "", err
			}
		}
		if err := a.applyNotifyBackfillWrite(ctx, w, tx); err != nil {
			return "", err
		}
		return service.ID, nil
	})
	if err != nil {
		a.addons.release(addonPrefixKey{scope: "user", scopeID: w.row.owner, prefix: install.ToolPrefix}, install.ID)
		return err
	}
	a.cacheAddonIcon(ctx, candidate)
	go a.prepareAddon(a.backgroundParent(), install, service, candidate.Manifest)
	return nil
}

func (a *App) notifyBackfillInstalledManifest(ctx context.Context, existing addonInstall, row notifyBackfillRow, webhook string, hasSecret bool) (*addon.Manifest, addon.ConnectMethod, bool, error) {
	if existing.Source != "official" || (existing.State != "active" && existing.State != "disabled" && existing.State != "installing") {
		return nil, addon.ConnectMethod{}, false, nil
	}
	if binding, readErr := a.mcpReadBinding(ctx, mustAddonServiceID(ctx, a, existing.ID), row.owner); readErr == nil && binding.Stored != "" {
		return nil, addon.ConnectMethod{}, false, nil
	}
	manifest, parseErr := existing.manifest()
	if parseErr != nil || manifest.Notify == nil {
		return nil, addon.ConnectMethod{}, false, nil
	}
	if err := validateNotifyWebhookURL(manifest, webhook); err != nil {
		return nil, addon.ConnectMethod{}, false, err
	}
	method, ok := pickNotifyBackfillMethod(manifest, hasSecret)
	if !ok {
		if hasSecret {
			a.log.Warn("notification channel row has a signing secret but the installed plugin has no signing method",
				zap.String("id", row.id), zap.String("provider", row.provider))
			return nil, addon.ConnectMethod{}, false, errNotifyBackfillSecretUnsupported
		}
		return nil, addon.ConnectMethod{}, false, errors.New("notify plugin has no webhook connect method")
	}
	return manifest, method, true, nil
}

func (a *App) migrateNotifyBackfillRow(ctx context.Context, row notifyBackfillRow, now time.Time) (bool, error) {
	webhook, err := a.decryptNotifyBackfillValue(row.webhookPlain, row.webhookEnc)
	if err != nil {
		return false, errNotifyBackfillDecrypt
	}
	secret, err := a.decryptNotifyBackfillValue(row.secretPlain, row.secretEnc)
	if err != nil {
		return false, errNotifyBackfillDecrypt
	}
	webhook = strings.TrimSpace(webhook)
	if webhook == "" {
		return false, nil
	}
	hasSecret := strings.TrimSpace(secret) != ""
	pin, ok := a.notifyProviderPin(row.provider)
	if !ok {
		return false, nil
	}
	candidate, err := a.resolveNotifyBackfillCandidate(ctx, row.owner, pin)
	if err != nil {
		return false, err
	}
	manifest := candidate.Manifest
	if err := validateNotifyWebhookURL(manifest, webhook); err != nil {
		return false, err
	}
	method, ok := pickNotifyBackfillMethod(manifest, hasSecret)
	if !ok {
		if hasSecret {
			a.log.Warn("notification channel row has a signing secret but the plugin has no signing method",
				zap.String("id", row.id), zap.String("provider", row.provider))
			return false, errNotifyBackfillSecretUnsupported
		}
		return false, errors.New("notify plugin has no webhook connect method")
	}
	existing, err := a.addons.installedNamed(ctx, "user", row.owner, pin.Name)
	hasInstall := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if hasInstall {
		var usable bool
		manifest, method, usable, err = a.notifyBackfillInstalledManifest(ctx, existing, row, webhook, hasSecret)
		if err != nil {
			return false, err
		}
		if !usable {
			return false, nil
		}
	}
	runKind, machine := existing.RunKind, existing.RunMachineID.String
	if !hasInstall {
		var hostOK bool
		runKind, machine, hostOK = a.notifyBackfillHost(ctx, row.owner)
		if !hostOK {
			return false, errNotifyBackfillNoHost
		}
	}
	nowMS := now.UnixMilli()
	installID := existing.ID
	if !hasInstall {
		installID = "ad_" + newOpsID(now)[3:]
	}
	serviceID := addonServiceID(row.owner, "notify-backfill:"+installID)
	service := mcpService{
		ID: serviceID, AddonInstallID: installID, Name: manifest.ToolPrefix,
		DisplayName: addOnLabel(manifest.DisplayName), Scope: "user", ScopeID: row.owner,
		State: "disabled", AuthKind: "none", Policy: defaultOpsPolicy(),
		CreatedBy: row.owner, CreatedAt: nowMS, UpdatedAt: nowMS,
	}
	install := addonInstall{
		ID: installID, Scope: "user", ScopeID: row.owner, Name: manifest.Name, ToolPrefix: manifest.ToolPrefix,
		Version: manifest.Version, Source: "official", Origin: candidate.Origin,
		ManifestSHA256: candidate.Release.ManifestSHA256, RunKind: runKind,
		RunMachineID: mcpNullableString(machine), State: "installing", InstalledBy: row.owner,
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS, PrepareID: mcpNullableString(newOpsID(now)[3:]),
	}
	if hasInstall {
		install = existing
	}
	service = addonServiceOf(service, install, manifest)
	if hasInstall {
		if service, err = a.addonService(ctx, install.ID); err != nil {
			return false, err
		}
		release, lockErr := a.mcp.bindingLocks.LockCtx(ctx, service.ID+"|"+row.owner)
		if lockErr != nil {
			return false, lockErr
		}
		defer release()
		if binding, readErr := a.mcpReadBinding(ctx, service.ID, row.owner); readErr == nil && binding.Stored != "" {
			return false, nil
		}
	}
	install.ManifestJSON, _ = json.Marshal(manifest)
	install.ArtifactsJSON, _ = json.Marshal(candidate.Release.Artifacts)
	install.AppViewsJSON = candidate.appViewsJSON()
	if !hasInstall {
		key := addonPrefixKey{scope: "user", scopeID: row.owner, prefix: install.ToolPrefix}
		if err := a.addons.claim(key, addon.PrefixConflict{InstallID: install.ID, ServiceID: service.ID}); err != nil {
			return false, err
		}
	}
	events := make([]notify.OutboundEvent, 0)
	for _, ev := range notify.ParseOutboundEvents(row.events) {
		if _, ok := validNotifyEventFor(manifest, string(ev)); ok {
			events = append(events, ev)
		}
	}
	kind := vaultType(manifest, method)
	fields := notifyBackfillFields(method, webhook, secret)
	defer clearFields(fields)
	labels := vaultLabels{Site: kind.Site, Type: kind.Type, Fields: kind.Fields}
	name := mcpTrimRunes(firstLocalText(kind.Site, manifest.Name), vaultNameRunes)
	staged, err := a.mcp.vault.Stage(ctx, vaultKey{Scope: "member", ScopeID: row.owner}, vaultMaterial{
		Fields: fields, Item: &vaultItemMeta{Name: name, TypeKey: kind.Key, Labels: labels},
	}, 0)
	if err != nil {
		if !hasInstall {
			a.addons.release(addonPrefixKey{scope: "user", scopeID: row.owner, prefix: install.ToolPrefix}, install.ID)
		}
		return false, err
	}
	recipient, _ := json.Marshal(recipientOf(install, manifest, method))
	write := notifyBackfillWrite{row: row, install: install, service: service, method: method, events: events,
		fields: fields, staged: staged, recipient: recipient, nowMS: nowMS}
	if hasInstall {
		err := a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
			var locked string
			if err := tx.QueryRowContext(ctx, "SELECT id FROM addon_installs WHERE id=? FOR UPDATE", install.ID).Scan(&locked); err != nil {
				return err
			}
			if err := lockAddonService(ctx, tx, service.ID, install.ID); err != nil {
				return err
			}
			return a.applyNotifyBackfillWrite(ctx, write, tx)
		})
		if errors.Is(err, errNotifyBackfillBindingExists) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	} else if err := a.insertNotifyBackfillInstall(ctx, write, candidate, now); err != nil {
		return false, err
	}
	a.notifyMCPChanged(ctx, []string{row.owner})
	return true, nil
}

func firstLocalText(text wire.LocalText, fallback string) string {
	if text.ZH != "" {
		return text.ZH
	}
	if text.EN != "" {
		return text.EN
	}
	return fallback
}

func mustAddonServiceID(ctx context.Context, a *App, installID string) string {
	service, err := a.addonService(ctx, installID)
	if err != nil {
		return ""
	}
	return service.ID
}
