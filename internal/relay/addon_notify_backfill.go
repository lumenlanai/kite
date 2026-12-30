package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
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
	errNotifyBackfillPinFailed            = errors.New("notify backfill pinned release verification failed")
	errNotifyBackfillLocalMissing         = fmt.Errorf("notify backfill local file missing: %w", os.ErrNotExist)
)

// notifyBackfillCounts reports one pass of the startup backfill.
type notifyBackfillCounts struct {
	Migrated          int
	SkippedDuplicates int
	DecryptFailed     int
	ExternalVault     int
	NoHost            int
	Conflicts         int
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

// notifyBackfillEnabled gates only the carrying over of older group-bot
// channels.
func (a *App) notifyBackfillEnabled() bool {
	return !a.notifyChannelsDisabled() && a.opsEnabled() && !a.notifyOutboundPaused()
}

// connectSweepEnabled gates the T-27 legacy credential sweep, which every
// edition needs whatever its notification settings.
func (a *App) connectSweepEnabled() bool {
	return a != nil && a.addons.db != nil && a.opsEnabled()
}

// backfillNotifyAddons runs the T-27 legacy credential sweep and then the legacy
// channel backfill, each behind its own gate.
func (a *App) backfillNotifyAddons(parent context.Context) {
	if !a.connectSweepEnabled() {
		return
	}
	if !a.addonBackfill.acquire(parent, true) {
		return
	}
	defer a.addonBackfill.release()
	a.addonBackfill.notifyAttempts = 0
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	if sweep, err := a.sweepLegacyConnectSecrets(ctx); err != nil {
		a.log.Warn("legacy connection secret sweep failed", zap.Error(err), zap.Int("scanned", sweep.Scanned),
			zap.Int("migrated", sweep.Migrated), zap.Int("legacy_secret_remaining", sweep.LegacySecretRemaining),
			zap.Int("external_vault_skipped", sweep.ExternalVaultSkipped))
	}
	if !a.notifyBackfillEnabled() {
		return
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
		res, err := a.migrateNotifyBackfillGroup(ctx, group, now)
		switch {
		case err == nil:
			if res.Migrated {
				counts.Migrated++
			}
			counts.SkippedDuplicates += res.Duplicates
			if res.Conflict {
				counts.Conflicts++
			}
		case errors.Is(err, errNotifyBackfillDirectoryUnavailable):
			a.scheduleNotifyBackfillRetry(now, err)
			return counts, err
		case errors.Is(err, errNotifyBackfillNoHost):
			counts.NoHost++
			deferredErr = err
			continue
		case errors.Is(err, errNotifyBackfillPinFailed):
			return counts, err
		case errors.Is(err, errNotifyBackfillDecrypt):
			counts.DecryptFailed++
			primary := group[0]
			for _, row := range group {
				if row.enabled {
					primary = row
					break
				}
			}
			a.log.Warn("notification channel row could not be decrypted", zap.String("id", primary.id))
		case err != nil:
			a.log.Warn("notification channel group skipped", zap.String("owner", key.owner), zap.String("provider", key.provider), zap.Error(err))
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

func (a *App) notifyBackfillHost(context.Context, string) (runKind, machine string, ok bool) {
	// Notification plugins run only in the cloud: a computer may be off when
	// there is something to tell.
	if runner := a.addonRunner.Load(); runner != nil && addonRunnerURL(runner.url) {
		return "cloud", "", true
	}
	return "", "", false
}

func (a *App) readNotifyBackfillRelease(pin addonpins.Pin) (addon.Release, error) {
	if (a.cfg.addonDir == "" && a.cfg.addonPreloadDir == "") || !filepath.IsLocal(pin.Name) ||
		filepath.Base(pin.Name) != pin.Name || !filepath.IsLocal(pin.Version) || filepath.Base(pin.Version) != pin.Version {
		return addon.Release{}, errNotifyBackfillLocalMissing
	}
	roots := make([]string, 0, 2)
	if a.cfg.addonDir != "" {
		roots = append(roots, filepath.Join(a.cfg.addonDir, "preload"))
	}
	if a.cfg.addonPreloadDir != "" {
		roots = append(roots, a.cfg.addonPreloadDir)
	}
	var body, signature []byte
	found := false
	for _, root := range roots {
		dir := filepath.Join(root, "releases", pin.Name, pin.Version)
		releasePath := filepath.Join(dir, "release.json")
		data, err := readBackfillFile(releasePath, 1<<20)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return addon.Release{}, fmt.Errorf("%w: read release: %v", errNotifyBackfillPinFailed, err)
		}
		body = data
		sig, err := readBackfillFile(filepath.Join(dir, "release.json.sig"), 4096)
		if err != nil {
			return addon.Release{}, fmt.Errorf("%w: read signature: %v", errNotifyBackfillPinFailed, err)
		}
		signature, found = sig, true
		break
	}
	if !found {
		return addon.Release{}, errNotifyBackfillLocalMissing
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
		return addon.Release{}, fmt.Errorf("%w: %v", errNotifyBackfillPinFailed, err)
	}
	return release, nil
}

func (a *App) readNotifyBackfillLocalArtifact(digest string) ([]byte, bool, error) {
	if (a.cfg.addonDir == "" && a.cfg.addonPreloadDir == "") || !addonDigest(digest) {
		return nil, false, nil
	}
	file := strings.ToLower(digest) + ".zip"
	paths := make([]string, 0, 3)
	if a.cfg.addonDir != "" {
		paths = append(paths, filepath.Join(a.cfg.addonDir, file), filepath.Join(a.cfg.addonDir, "preload", file))
	}
	if a.cfg.addonPreloadDir != "" {
		paths = append(paths, filepath.Join(a.cfg.addonPreloadDir, file))
	}
	for _, path := range paths {
		handle, err := os.Open(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, false, fmt.Errorf("%w: read artifact: %v", errNotifyBackfillPinFailed, err)
		}
		data, err := io.ReadAll(io.LimitReader(handle, addonArchiveLimit+1))
		_ = handle.Close()
		if err != nil || len(data) > addonArchiveLimit || !addonMatchesDigest(data, digest) {
			return nil, false, fmt.Errorf("%w: artifact digest mismatch", errNotifyBackfillPinFailed)
		}
		return data, true, nil
	}
	return nil, false, nil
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
		data, found, err := a.readNotifyBackfillLocalArtifact(artifact.SHA256)
		if err != nil {
			return addonCandidate{}, err
		}
		if !found {
			return addonCandidate{}, errNotifyBackfillLocalMissing
		}
		if artifact == target {
			archive = data
		}
	}
	files, err := addonPackageFiles(archive)
	if err != nil || !addonMatchesDigest(files.PluginJSON, release.ManifestSHA256) {
		return addonCandidate{}, fmt.Errorf("%w: preloaded notify plugin manifest digest mismatch", errNotifyBackfillPinFailed)
	}
	manifest, err := addon.Parse(files.PluginJSON, files.MCPJSON)
	if err != nil {
		return addonCandidate{}, fmt.Errorf("%w: %v", errNotifyBackfillPinFailed, err)
	}
	if manifest.Name != pin.Name || manifest.ToolPrefix != pin.Name || manifest.Version != pin.Version ||
		manifest.Protocol != release.Protocol || manifest.Notify == nil {
		return addonCandidate{}, fmt.Errorf("%w: preloaded notify plugin manifest does not match the pin", errNotifyBackfillPinFailed)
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
	if !errors.Is(err, os.ErrNotExist) {
		return addonCandidate{}, err
	}
	a.addons.mu.RLock()
	index := a.addons.catalog.index
	a.addons.mu.RUnlock()
	if index == nil {
		return addonCandidate{}, errNotifyBackfillDirectoryUnavailable
	}
	input := addonInstallInput{Name: pin.Name, Version: pin.Version, Scope: "user", actor: owner, releaseDigest: pin.ReleaseSHA256}
	candidate, err = a.resolveAddonCandidate(ctx, input)
	if err != nil {
		var problem addonProblem
		if errors.As(err, &problem) {
			switch problem.Code {
			case "plugin_unavailable":
				return addonCandidate{}, errNotifyBackfillDirectoryUnavailable
			case "plugin_signature_invalid", "plugin_package_mismatch":
				return addonCandidate{}, fmt.Errorf("%w: %v", errNotifyBackfillPinFailed, err)
			}
		}
		return addonCandidate{}, err
	}
	if candidate.Manifest.Notify == nil || candidate.Release.Source != "official" {
		return addonCandidate{}, fmt.Errorf("%w: notify backfill requires an official notify plugin", errNotifyBackfillPinFailed)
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

type notifyBackfillResult struct {
	Migrated   bool
	Duplicates int
	Conflict   bool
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

type notifyBackfillMarker struct{ id, marker string }

func (a *App) notifyBackfillGroupMarkers(ctx context.Context, tx *sql.Tx, owner, provider string) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, COALESCE(migrated_install_id,'') FROM notify_outbound_channel
		WHERE owner=? AND provider=? ORDER BY id`, owner, provider)
	list, err := mcpRows(rows, err, func(row interface{ Scan(...any) error }) (notifyBackfillMarker, error) {
		var m notifyBackfillMarker
		return m, row.Scan(&m.id, &m.marker)
	})
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(list))
	for _, row := range list {
		out[row.id] = row.marker
	}
	return out, nil
}

func notifyBackfillExistingMarker(markers map[string]string) string {
	terminal := ""
	for _, marker := range markers {
		if marker == "" {
			continue
		}
		if strings.HasPrefix(marker, "user:") || marker == "skipped:confirmed" {
			return marker
		}
		switch {
		case strings.HasPrefix(marker, "skipped:"):
			if terminal == "" {
				terminal = marker
			}
		default:
			return "skipped:duplicate"
		}
	}
	if terminal != "" {
		return terminal
	}
	return ""
}

func (a *App) markNotifyBackfillRowsTx(ctx context.Context, tx *sql.Tx, rows []notifyBackfillRow, markers map[string]string, marker string) (int, error) {
	marked := 0
	for _, row := range rows {
		if markers[row.id] != "" {
			continue
		}
		result, err := tx.ExecContext(ctx,
			"UPDATE notify_outbound_channel SET migrated_install_id=? WHERE id=? AND owner=? AND provider=? AND migrated_install_id IS NULL",
			marker, row.id, row.owner, row.provider)
		if err != nil {
			return 0, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		if n != 1 {
			return 0, errors.New("notification channel row changed during backfill")
		}
		marked++
	}
	return marked, nil
}

func (a *App) notifyBackfillExistingHostReady(install addonInstall) bool {
	switch install.RunKind {
	case "cloud":
		runner := a.addonRunner.Load()
		return runner != nil && addonRunnerURL(runner.url)
	case "machine":
		id := install.RunMachineID.String
		return id != "" && a.addonMachineReady(id)
	default:
		return false
	}
}

func (a *App) notifyBackfillInstalledManifest(ctx context.Context, existing addonInstall, pin addonpins.Pin, candidate addonCandidate, row notifyBackfillRow, webhook string, hasSecret bool) (*addon.Manifest, addon.ConnectMethod, bool, error) {
	if existing.Source != "official" || (existing.State != "active" && existing.State != "disabled" && existing.State != "installing") {
		return nil, addon.ConnectMethod{}, false, nil
	}
	if existing.Version != pin.Version || (existing.ManifestSHA256 != "" && candidate.Release.ManifestSHA256 != "" &&
		!strings.EqualFold(existing.ManifestSHA256, candidate.Release.ManifestSHA256)) {
		a.log.Warn("installed notification plugin is not compatible with the pinned release",
			zap.String("installId", existing.ID), zap.String("installedVersion", existing.Version), zap.String("pinVersion", pin.Version))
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

func (a *App) migrateNotifyBackfillGroup(ctx context.Context, group []notifyBackfillRow, now time.Time) (notifyBackfillResult, error) {
	var result notifyBackfillResult
	if len(group) == 0 {
		return result, nil
	}
	var primary notifyBackfillRow
	hasPrimary := false
	for _, row := range group {
		if row.enabled {
			primary, hasPrimary = row, true
			break
		}
	}
	if !hasPrimary {
		return result, nil
	}
	webhook, err := a.decryptNotifyBackfillValue(primary.webhookPlain, primary.webhookEnc)
	if err != nil {
		return result, errNotifyBackfillDecrypt
	}
	secret, err := a.decryptNotifyBackfillValue(primary.secretPlain, primary.secretEnc)
	if err != nil {
		return result, errNotifyBackfillDecrypt
	}
	webhook = strings.TrimSpace(webhook)
	if webhook == "" {
		return result, nil
	}
	hasSecret := strings.TrimSpace(secret) != ""
	pin, ok := a.notifyProviderPin(primary.provider)
	if !ok {
		return result, nil
	}
	candidate, err := a.resolveNotifyBackfillCandidate(ctx, primary.owner, pin)
	if err != nil {
		return result, err
	}
	manifest := candidate.Manifest
	if err := validateNotifyWebhookURL(manifest, webhook); err != nil {
		return result, err
	}
	method, ok := pickNotifyBackfillMethod(manifest, hasSecret)
	if !ok {
		if hasSecret {
			a.log.Warn("notification channel row has a signing secret but the plugin has no signing method",
				zap.String("id", primary.id), zap.String("provider", primary.provider))
			return result, errNotifyBackfillSecretUnsupported
		}
		return result, errors.New("notify plugin has no webhook connect method")
	}
	existing, err := a.addons.installedNamed(ctx, "user", primary.owner, pin.Name)
	hasInstall := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	if hasInstall {
		var usable bool
		manifest, method, usable, err = a.notifyBackfillInstalledManifest(ctx, existing, pin, candidate, primary, webhook, hasSecret)
		if err != nil {
			return result, err
		}
		if !usable {
			return result, nil
		}
	}
	runKind, machine := existing.RunKind, existing.RunMachineID.String
	if hasInstall {
		if !a.notifyBackfillExistingHostReady(existing) {
			return result, errNotifyBackfillNoHost
		}
	} else {
		var hostOK bool
		runKind, machine, hostOK = a.notifyBackfillHost(ctx, primary.owner)
		if !hostOK {
			return result, errNotifyBackfillNoHost
		}
	}
	nowMS := now.UnixMilli()
	installID := existing.ID
	if !hasInstall {
		installID = "ad_" + newOpsID(now)[3:]
	}
	serviceID := addonServiceID(primary.owner, "notify-backfill:"+installID)
	service := mcpService{
		ID: serviceID, AddonInstallID: installID, Name: manifest.ToolPrefix,
		DisplayName: addOnLabel(manifest.DisplayName), Scope: "user", ScopeID: primary.owner,
		State: "disabled", AuthKind: "none", Policy: defaultOpsPolicy(),
		CreatedBy: primary.owner, CreatedAt: nowMS, UpdatedAt: nowMS,
	}
	install := addonInstall{
		ID: installID, Scope: "user", ScopeID: primary.owner, Name: manifest.Name, ToolPrefix: manifest.ToolPrefix,
		Version: manifest.Version, Source: "official", Origin: candidate.Origin,
		ManifestSHA256: candidate.Release.ManifestSHA256, RunKind: runKind,
		RunMachineID: mcpNullableString(machine), State: "installing", InstalledBy: primary.owner,
		CreatedAtMS: nowMS, UpdatedAtMS: nowMS, PrepareID: mcpNullableString(newOpsID(now)[3:]),
	}
	if hasInstall {
		install = existing
	}
	service = addonServiceOf(service, install, manifest)
	if hasInstall {
		if service, err = a.addonService(ctx, install.ID); err != nil {
			return result, err
		}
		release, lockErr := a.mcp.bindingLocks.LockCtx(ctx, service.ID+"|"+primary.owner)
		if lockErr != nil {
			return result, lockErr
		}
		defer release()
	}
	install.ManifestJSON, _ = json.Marshal(manifest)
	install.ArtifactsJSON, _ = json.Marshal(candidate.Release.Artifacts)
	install.AppViewsJSON = candidate.appViewsJSON()
	claimed := false
	if !hasInstall {
		key := addonPrefixKey{scope: "user", scopeID: primary.owner, prefix: install.ToolPrefix}
		if err := a.addons.claim(key, addon.PrefixConflict{InstallID: install.ID, ServiceID: service.ID}); err != nil {
			return result, err
		}
		claimed = true
		defer func() {
			if claimed {
				a.addons.release(addonPrefixKey{scope: "user", scopeID: primary.owner, prefix: install.ToolPrefix}, install.ID)
			}
		}()
	}
	events := make([]notify.OutboundEvent, 0)
	for _, ev := range notify.ParseOutboundEvents(primary.events) {
		if _, ok := validNotifyEventFor(manifest, string(ev)); ok {
			events = append(events, ev)
		}
	}
	kind := vaultType(manifest, method)
	fields := notifyBackfillFields(method, webhook, secret)
	defer clearFields(fields)
	labels := vaultLabels{Site: kind.Site, Type: kind.Type, Fields: kind.Fields}
	name := mcpTrimRunes(firstLocalText(kind.Site, manifest.Name), vaultNameRunes)
	staged, err := a.mcp.vault.Stage(ctx, vaultKey{Scope: "member", ScopeID: primary.owner}, vaultMaterial{
		Fields: fields, Item: &vaultItemMeta{Name: name, TypeKey: kind.Key, Labels: labels},
	}, 0)
	if err != nil {
		return result, err
	}
	recipient, _ := json.Marshal(recipientOf(install, manifest, method))
	write := notifyBackfillWrite{row: primary, install: install, service: service, method: method, events: events,
		fields: fields, staged: staged, recipient: recipient, nowMS: nowMS}

	res, err := a.commitNotifyBackfillGroup(ctx, primary, group, install, service, write, candidate, hasInstall, events, &claimed, nowMS, now)
	return res, err
}

func (a *App) commitNotifyBackfillGroup(ctx context.Context, primary notifyBackfillRow, group []notifyBackfillRow, install addonInstall, service mcpService,
	write notifyBackfillWrite, candidate addonCandidate, hasInstall bool, events []notify.OutboundEvent, claimed *bool, nowMS int64, now time.Time) (notifyBackfillResult, error) {
	var result notifyBackfillResult
	tx, err := a.addons.db.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback() }()
	if hasInstall {
		var locked string
		if err := tx.QueryRowContext(ctx, "SELECT id FROM addon_installs WHERE id=? FOR UPDATE", install.ID).Scan(&locked); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return result, nil
			}
			return result, err
		}
		if err := lockAddonService(ctx, tx, service.ID, install.ID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return result, nil
			}
			return result, err
		}
	}
	markers, err := a.notifyBackfillGroupMarkers(ctx, tx, primary.owner, primary.provider)
	if err != nil {
		return result, err
	}
	if existingMarker := notifyBackfillExistingMarker(markers); existingMarker != "" {
		marked, err := a.markNotifyBackfillRowsTx(ctx, tx, group, markers, existingMarker)
		if err != nil {
			return result, err
		}
		if err := tx.Commit(); err != nil {
			return result, err
		}
		if strings.HasPrefix(existingMarker, "user:") || existingMarker == "skipped:confirmed" {
			result.Conflict = strings.HasPrefix(existingMarker, "user:")
		} else {
			result.Duplicates = marked
		}
		return result, nil
	}
	if !hasInstall {
		if err := insertAddonInstallRow(ctx, tx, install); err != nil {
			return result, err
		}
		if err := storeAddonViews(ctx, tx, install, candidate, nowMS); err != nil {
			return result, err
		}
		if err := insertMCPService(ctx, tx, service, nil); err != nil {
			return result, err
		}
		if candidate.Skill != "" {
			if err := insertMCPSkill(ctx, tx, mcpSkill{
				ID: "skill_" + newOpsID(now)[3:], Name: install.Name, AddonInstallID: install.ID,
				Scope: "user", ScopeID: primary.owner, Title: service.DisplayName,
				Summary: candidate.Manifest.Description, Body: candidate.Skill, ToolRefs: []string{},
				State: "disabled", Version: 1, CreatedBy: primary.owner, UpdatedBy: primary.owner,
				CreatedAt: nowMS, UpdatedAt: nowMS,
			}); err != nil {
				return result, err
			}
		}
	}
	applyErr := a.applyNotifyBackfillWrite(ctx, write, tx)
	if errors.Is(applyErr, errNotifyBackfillBindingExists) {
		marked, err := a.markNotifyBackfillRowsTx(ctx, tx, group, markers, "skipped:conflict")
		if err != nil {
			return result, err
		}
		if err := tx.Commit(); err != nil {
			return result, err
		}
		result.Conflict = true
		if marked > 0 {
			result.Duplicates = 0
		}
		return result, nil
	}
	if applyErr != nil {
		return result, applyErr
	}
	duplicates := 0
	for _, row := range group {
		if row.id == primary.id || markers[row.id] != "" {
			continue
		}
		res, err := tx.ExecContext(ctx,
			"UPDATE notify_outbound_channel SET migrated_install_id='skipped:duplicate' WHERE id=? AND owner=? AND provider=? AND migrated_install_id IS NULL",
			row.id, row.owner, row.provider)
		if err != nil {
			return result, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return result, err
		}
		if n != 1 {
			return result, errors.New("notification channel duplicate row changed during backfill")
		}
		duplicates++
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	result.Migrated = true
	result.Duplicates = duplicates
	if *claimed {
		*claimed = false
	}
	if !hasInstall {
		a.cacheAddonIcon(ctx, candidate)
		go a.prepareAddon(a.backgroundParent(), install, service, candidate.Manifest)
	}
	a.notifyMCPChanged(ctx, []string{primary.owner})
	if a.audit != nil {
		detail, _ := json.Marshal(map[string]any{
			"installId": install.ID, "enabled": primary.enabled, "events": notifyEventStrings(events), "source": "backfill",
		})
		a.audit.Log(AuditEntry{Kind: AuditNotifySubscriptionSet, Actor: primary.owner, Target: install.ID, Result: "ok", Detail: string(detail)})
	}
	return result, nil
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
