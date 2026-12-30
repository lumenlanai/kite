package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/addonpins"
	"github.com/lumenlanai/kite/internal/addonsig"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/wire"
)

const (
	backfillPackageMissing = "backfill_package_missing"
	backfillConflict       = "backfill_conflict"
	backfillDB             = "backfill_db"
)

type addonBackfillState struct {
	// gate admits one migration run at a time; a waiter can give up when its
	// context ends instead of hanging behind a long startup scan.
	gateOnce sync.Once
	gate     chan struct{}
	next     time.Time
	attempts int
	failures cache.Pending[string, string] // service ID → stable failure code

	notifyNext     time.Time
	notifyAttempts int
}

func (s *addonBackfillState) acquire(ctx context.Context, wait bool) bool {
	s.gateOnce.Do(func() { s.gate = make(chan struct{}, 1) })
	if !wait {
		select {
		case s.gate <- struct{}{}:
			return true
		default:
			return false
		}
	}
	select {
	case s.gate <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *addonBackfillState) release() { <-s.gate }

func (a *App) opsPin(name string) (addonpins.Pin, bool) {
	for _, pin := range a.opsPins() {
		if pin.Name == name {
			return pin, true
		}
	}
	return addonpins.Pin{}, false
}

func (a *App) backfillOpsAddons(parent context.Context) {
	if a.addons.db == nil || !a.opsEnabled() {
		return
	}
	if !a.addonBackfill.acquire(parent, true) {
		return
	}
	defer a.addonBackfill.release()
	a.addonBackfill.attempts = 0
	a.runOpsAddonBackfill(parent, time.Now())
}

func (a *App) retryOpsAddonBackfill(ctx context.Context, now time.Time) {
	if a.addons.db == nil || !a.opsEnabled() {
		return
	}
	state := &a.addonBackfill
	if !state.acquire(ctx, false) {
		return
	}
	defer state.release()
	if state.next.IsZero() || now.Before(state.next) || state.attempts >= 6 {
		return
	}
	state.attempts++
	a.runOpsAddonBackfill(ctx, now)
}

func (a *App) runOpsAddonBackfill(parent context.Context, now time.Time) {
	ctx, cancel := context.WithTimeout(parent, time.Minute)
	defer cancel()
	state := &a.addonBackfill
	state.next = now.Add(10 * time.Minute)
	if err := a.cleanAddonBackfillLinks(ctx); err != nil {
		a.log.Warn("Unable to reconcile plugin links", zap.Error(err))
		return
	}
	pins := a.opsPins()
	if len(pins) == 0 {
		state.next = time.Time{}
		return
	}
	pinByName := make(map[string]addonpins.Pin, len(pins))
	names := make([]any, 0, len(pins))
	for _, pin := range pins {
		pinByName[pin.Name] = pin
		names = append(names, pin.Name)
	}
	readCtx := dbpolicy.WithCrossCut(ctx, "addon_backfill.go", dbpolicy.CrossRead)
	rows, err := a.addons.db.QueryContext(readCtx, "SELECT "+mcpServiceColumns+
		" FROM mcp_services WHERE addon_install_id IS NOT NULL AND catalog_id IN ("+mcpSQLSlots(len(names))+") ORDER BY id", names...)
	linked, err := mcpRows(rows, err, scanMCPService)
	if err != nil {
		a.log.Warn("Unable to read operations connections", zap.Error(err))
		return
	}
	failed := false
	for _, service := range linked {
		if ctx.Err() != nil {
			return
		}
		if err := a.syncBackfilledInstall(ctx, service.ID, service.AddonInstallID); err != nil {
			failed = true
			a.log.Warn("Unable to reconcile a migrated operations connection", zap.String("serviceId", service.ID), zap.Error(err))
		}
	}
	rows, err = a.addons.db.QueryContext(readCtx, "SELECT "+mcpServiceColumns+
		" FROM mcp_services WHERE addon_install_id IS NULL AND catalog_id IN ("+mcpSQLSlots(len(names))+") ORDER BY id", names...)
	services, err := mcpRows(rows, err, scanMCPService)
	if err != nil {
		a.log.Warn("Unable to read operations connections", zap.Error(err))
		return
	}
	type packageResult struct {
		candidate addonCandidate
		err       error
	}
	loaded := make(map[string]packageResult)
	for _, service := range services {
		if ctx.Err() != nil {
			return
		}
		pkg, seen := loaded[service.CatalogID]
		if !seen {
			pkg.candidate, pkg.err = a.readBackfillPackage(pinByName[service.CatalogID])
			loaded[service.CatalogID] = pkg
		}
		if _, err := a.backfillAddonRow(ctx, service, pkg.candidate, pkg.err, false); err != nil {
			failed = true
		}
	}
	if !failed {
		state.next = time.Time{}
	}
}

// syncBackfilledInstall carries over a connection that an older relay turned on
// or off while it served the same data.
//
// compat: T-30 (scripts/guards/transitions.md) — relays before 0.50 know no
// plugins and write only the connection row. This relay writes "active" and
// "disabled" to both rows in one transaction, so a pair that disagrees on those
// two can only come from an older relay. While a plugin is being prepared, waits
// for an account, failed or broke, the rows may differ here too: such a plugin is
// left alone. Where a plugin runs is never read from the connection row, which
// this relay does not update when the member moves the plugin.
func (a *App) syncBackfilledInstall(parent context.Context, id, installID string) error {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	ctx = dbpolicy.WithCrossCut(ctx, "addon_backfill.go", dbpolicy.CrossMigration)
	// The installation is read first: a change of both rows after this read
	// fails the version check below instead of passing for an older relay's.
	install, err := a.addons.getInstall(ctx, installID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || install.State != "active" && install.State != "disabled" {
		return err
	}
	service, err := a.mcp.store.getService(ctx, id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && service.AddonInstallID != installID {
		return nil
	}
	if err != nil {
		return err
	}
	enabled, guide := service.State != "disabled", "enabled"
	if !enabled {
		guide = "disabled"
	}
	syncGuides := func(tx interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}) (bool, error) {
		result, err := tx.ExecContext(ctx, "UPDATE skills SET state=?,updated_at_ms=GREATEST(updated_at_ms+1,?) WHERE addon_install_id=? AND state<>?",
			guide, mcpNow(), install.ID, guide)
		if err != nil {
			return false, err
		}
		n, err := result.RowsAffected()
		return n > 0, err
	}
	if enabled == (install.State == "active") {
		tx, err := a.addons.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		// The row stays locked while the guide follows it: one turned on or off
		// since it was read keeps the guide that change wrote. Other writes to
		// the row leave the guide to be carried over.
		var current string
		err = tx.QueryRowContext(ctx, "SELECT state FROM addon_installs WHERE id=? FOR UPDATE", install.ID).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) || err == nil && current != install.State {
			return nil
		}
		if err != nil {
			return err
		}
		touched, err := syncGuides(tx)
		if err == nil {
			err = tx.Commit()
		}
		if err == nil && touched {
			a.notifyMCPChanged(ctx, []string{install.InstalledBy})
		}
		return err
	}
	prior, next := install, install
	next.State, next.PrepareID, next.Code = "disabled", sql.NullString{}, sql.NullString{}
	if enabled {
		next.State = "active"
		if next.RunKind == "machine" {
			next.State = "installing"
			next.PrepareID = mcpNullableString(newOpsID(time.Now())[3:])
		}
	}
	next.PendingVersion, next.PendingSinceMS = sql.NullString{}, sql.NullInt64{}
	next.UpdatedAtMS = max(mcpNow(), install.UpdatedAtMS+1)
	err = a.addons.updateInstall(ctx, next, install.UpdatedAtMS, func(tx *sql.Tx) error {
		_, err := syncGuides(tx)
		return err
	})
	if errors.Is(err, errAddonInstallChanged) {
		return nil // this relay changed the plugin meanwhile
	}
	if err != nil {
		return err
	}
	a.log.Info("Reconciled a migrated operations connection", zap.String("serviceId", service.ID), zap.String("installId", install.ID))
	if next.State == "disabled" {
		a.addons.clearRetry(install.ID)
		a.stopAddon(prior, "", false)
		a.mcp.upstream.dropService(service.ID)
	}
	if next.State == "installing" {
		manifest, err := next.manifest()
		if err != nil {
			return err
		}
		go a.prepareAddon(a.backgroundParent(), next, service, manifest)
	}
	a.notifyMCPChanged(ctx, []string{install.InstalledBy})
	return nil
}

func (a *App) cleanAddonBackfillLinks(ctx context.Context) error {
	ctx = dbpolicy.WithCrossCut(ctx, "addon_backfill.go", dbpolicy.CrossMigration)
	tx, err := a.addons.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			a.log.Warn("Unable to roll back plugin link reconciliation", zap.Error(err))
		}
	}()
	rows, err := tx.QueryContext(ctx, `SELECT a.scope, a.scope_id, a.tool_prefix, a.id
		FROM addon_installs a WHERE NOT EXISTS (
			SELECT 1 FROM mcp_services m WHERE m.addon_install_id=a.id AND m.scope=a.scope AND m.scope_id=a.scope_id)
		FOR UPDATE`)
	type orphan struct {
		key addonPrefixKey
		id  string
	}
	orphans, err := mcpRows(rows, err, func(row interface{ Scan(...any) error }) (orphan, error) {
		var value orphan
		err := row.Scan(&value.key.scope, &value.key.scopeID, &value.key.prefix, &value.id)
		return value, err
	})
	if err != nil {
		return err
	}
	for _, value := range orphans {
		if _, err := tx.ExecContext(ctx, "DELETE FROM addon_installs WHERE id=?", value.id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE mcp_services m LEFT JOIN addon_installs a
		ON a.id=m.addon_install_id AND a.scope=m.scope AND a.scope_id=m.scope_id
		SET m.addon_install_id=NULL WHERE m.addon_install_id IS NOT NULL AND a.id IS NULL`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE s FROM skills s LEFT JOIN addon_installs a
		ON a.id=s.addon_install_id AND a.scope=s.scope AND a.scope_id=s.scope_id
		WHERE s.addon_install_id IS NOT NULL AND a.id IS NULL`); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, value := range orphans {
		a.addons.release(value.key, value.id)
		a.log.Info("Removed an unlinked plugin installation", zap.String("installId", value.id))
	}
	return nil
}

func readBackfillFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(body)) > limit {
		err = errors.New("preloaded release file too large")
	}
	return body, err
}

func (a *App) readBackfillRelease(pin addonpins.Pin) (addon.Release, error) {
	return a.readPinnedRelease(pin, "official")
}

func (a *App) readPinnedRelease(pin addonpins.Pin, source string) (addon.Release, error) {
	if (a.cfg.addonDir == "" && a.cfg.addonPreloadDir == "") || !filepath.IsLocal(pin.Name) || filepath.Base(pin.Name) != pin.Name ||
		!filepath.IsLocal(pin.Version) || filepath.Base(pin.Version) != pin.Version {
		return addon.Release{}, errors.New("preloaded release directory unavailable")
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
		return addon.Release{}, err
	}
	keys := addonsig.Official()
	if a.addonKeysForTest != nil {
		keys = a.addonKeysForTest
	}
	return addon.VerifyPinnedRelease(body, signature, pin.Name, pin.Version, pin.ReleaseSHA256, source, keys)
}

func (a *App) readBackfillPackage(pin addonpins.Pin) (addonCandidate, error) {
	release, err := a.readBackfillRelease(pin)
	if err != nil {
		return addonCandidate{}, err
	}
	target, found := addonArtifactFor(release.Artifacts, "any")
	if !found {
		target = release.Artifacts[0]
	}
	var archive []byte
	for _, artifact := range release.Artifacts {
		data, found := a.readLocalAddonArtifact(artifact.SHA256)
		if !found {
			return addonCandidate{}, errors.New("preloaded plugin artifact missing or invalid")
		}
		if artifact == target {
			archive = data
		}
	}
	files, err := addonPackageFiles(archive)
	if err != nil || !addonMatchesDigest(files.PluginJSON, release.ManifestSHA256) {
		return addonCandidate{}, errors.New("preloaded plugin manifest digest mismatch")
	}
	manifest, err := addon.Parse(files.PluginJSON, files.MCPJSON)
	if err != nil {
		return addonCandidate{}, err
	}
	if manifest.Name != pin.Name || manifest.ToolPrefix != pin.Name || manifest.Version != pin.Version || manifest.Protocol != release.Protocol {
		return addonCandidate{}, errors.New("preloaded plugin manifest does not match the pin")
	}
	candidate := addonCandidate{Release: release, Manifest: manifest, Skill: files.Skill,
		Origin: addon.PackageOrigin + "/v1/packages/" + pin.Name + "/" + pin.Version + "/release.json"}
	if icon, ok := addon.SelectIcon(files.Icons); ok {
		candidate.Icon, manifest.Icon = &icon, &icon.IconRef
	}
	return candidate, nil
}

// backfillRunOn is where a connection that is not a plugin yet runs; once it is
// one, only the installation says so.
func backfillRunOn(service mcpService) wire.PluginRunOn {
	if service.EgressMachineID != "" {
		return wire.PluginRunOn{Kind: "machine", MachineID: service.EgressMachineID}
	}
	return wire.PluginRunOn{Kind: "cloud"}
}

// backfillAddonRow links one connection to a new installation. With prepare,
// an active installation on a computer starts as installing so that computer
// is sent the package; the startup scan leaves that to the computer's next
// inventory when it reconnects.
func (a *App) backfillAddonRow(parent context.Context, service mcpService, candidate addonCandidate, packageErr error, prepare bool) (addonInstall, error) {
	fail := func(code string, err error) (addonInstall, error) {
		a.addonBackfill.failures.Store(service.ID, code)
		a.log.Warn("Unable to migrate operations connection", zap.String("serviceId", service.ID), zap.String("code", code), zap.Error(err))
		return addonInstall{}, addonProblem{Code: code, ServiceID: service.ID}
	}
	if packageErr != nil {
		return fail(backfillPackageMissing, packageErr)
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	ctx = dbpolicy.WithCrossCut(ctx, "addon_backfill.go", dbpolicy.CrossMigration)
	now := mcpNow()
	runOn := backfillRunOn(service)
	install := addonInstall{
		ID: "ad_" + newOpsID(time.Now())[3:], Scope: service.Scope, ScopeID: service.ScopeID,
		Name: service.CatalogID, ToolPrefix: service.CatalogID, Version: candidate.Release.Version,
		Source: "official", Origin: candidate.Origin, ManifestSHA256: candidate.Release.ManifestSHA256,
		RunKind: runOn.Kind, RunMachineID: mcpNullableString(runOn.MachineID), State: "active",
		InstalledBy: service.CreatedBy, CreatedAtMS: now, UpdatedAtMS: now,
	}
	if service.State == "disabled" {
		install.State = "disabled"
	} else if prepare && install.RunKind == "machine" {
		install.State = "installing"
		install.PrepareID = mcpNullableString(newOpsID(time.Now())[3:])
	}
	install.ManifestJSON, _ = json.Marshal(candidate.Manifest)
	install.ArtifactsJSON, _ = json.Marshal(candidate.Release.Artifacts)
	key := addonPrefixKey{scope: install.Scope, scopeID: install.ScopeID, prefix: install.ToolPrefix}
	if err := a.addons.claim(key, addon.PrefixConflict{InstallID: install.ID, ServiceID: service.ID}); err != nil {
		var conflict *addon.PrefixConflict
		if errors.As(err, &conflict) {
			return fail(backfillConflict, err)
		}
		return fail(backfillDB, err)
	}
	a.cacheAddonIcon(ctx, candidate)
	err := a.addons.insertInstall(ctx, install, func(tx *sql.Tx) (string, error) {
		result, err := tx.ExecContext(ctx, `UPDATE mcp_services SET addon_install_id=?
			WHERE id=? AND addon_install_id IS NULL AND catalog_id=? AND scope=? AND scope_id=? AND updated_at_ms=?`,
			install.ID, service.ID, service.CatalogID, service.Scope, service.ScopeID, service.UpdatedAt)
		if err != nil {
			return "", err
		}
		n, err := result.RowsAffected()
		if err != nil || n != 1 {
			return "", errors.New("operations connection changed during migration")
		}
		if candidate.Skill != "" {
			state := "enabled"
			if install.State == "disabled" {
				state = "disabled"
			}
			if err := replaceAddonSkill(ctx, tx, install, service, candidate, state); err != nil {
				if !mcpDuplicate(err) {
					return "", err
				}
				a.log.Warn("Plugin guide name is already in use", zap.String("serviceId", service.ID), zap.String("code", backfillConflict))
			}
		}
		return service.ID, nil
	})
	if err != nil {
		a.addons.release(key, install.ID)
		if mcpDuplicate(err) {
			return fail(backfillConflict, err)
		}
		return fail(backfillDB, err)
	}
	a.addonBackfill.failures.Delete(service.ID)
	return install, nil
}

func (a *App) backfillView(service mcpService, editable bool) (wire.PluginView, bool) {
	pin, known := a.opsPin(service.CatalogID)
	if !known || service.AddonInstallID != "" {
		return wire.PluginView{}, false
	}
	code := backfillPackageMissing
	if failed, ok := a.addonBackfill.failures.Load(service.ID); ok {
		code = failed
	}
	return wire.PluginView{
		InstallID: service.ID, ServiceID: service.ID, Kind: "package", Name: pin.Name, ToolPrefix: pin.Name,
		Version: pin.Version, Source: "official", Scope: service.Scope, State: "failed", Code: code,
		DisplayName: wire.LocalText{ZH: service.DisplayName, EN: service.DisplayName}, RunOn: backfillRunOn(service),
		Policy: &service.Policy, Cards: []wire.PluginCard{}, Editable: editable, Retryable: true,
	}, true
}

func (a *App) retryBackfillService(ctx context.Context, actor string, service mcpService) (wire.PluginView, error) {
	if !a.opsEnabled() {
		return wire.PluginView{}, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	if _, err := a.mcpAdminService(ctx, actor, service.ID); err != nil {
		return wire.PluginView{}, err
	}
	if !a.addonBackfill.acquire(ctx, true) {
		return wire.PluginView{}, ctx.Err()
	}
	defer a.addonBackfill.release()
	current, err := a.mcp.store.getService(ctx, service.ID)
	if err != nil {
		return wire.PluginView{}, err
	}
	if current.AddonInstallID != "" {
		install, linked, manifest, err := a.getAddon(ctx, actor, current.AddonInstallID, true)
		if err != nil {
			return wire.PluginView{}, err
		}
		return a.addonView(ctx, actor, install, linked, manifest), nil
	}
	pin, _ := a.opsPin(current.CatalogID)
	candidate, packageErr := a.readBackfillPackage(pin)
	install, err := a.backfillAddonRow(ctx, current, candidate, packageErr, true)
	if err != nil {
		view, _ := a.backfillView(current, true)
		return view, nil
	}
	current.AddonInstallID = install.ID
	if install.State == "installing" {
		go a.prepareAddon(a.backgroundParent(), install, current, candidate.Manifest)
	}
	a.notifyMCPChanged(ctx, []string{install.InstalledBy})
	return a.addonView(ctx, actor, install, current, candidate.Manifest), nil
}
