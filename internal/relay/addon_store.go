package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

func init() {
	dbpolicy.Register(dbpolicy.Table{
		Name: "addon_installs", Class: dbpolicy.Direct, Home: "addon", Reason: dbpolicy.StateMachine,
		Note: "Records installed package versions, scope and lifecycle state.", Retention: "Keep until the plugin is uninstalled.",
		CrossCut: []dbpolicy.CrossRef{{File: "addon_store.go", Kind: dbpolicy.CrossRead, Note: "Load plugin prefixes with their linked service IDs at startup."}},
	})
	dbpolicy.Register(dbpolicy.Table{
		Name: "addon_revocations", Class: dbpolicy.Direct, Home: "addon", Reason: dbpolicy.StateMachine,
		Note: "Retains signed revocations when the directory is offline.", Retention: "Keep observed name and version revocations.",
	})
}

type addonInstall struct {
	ID, ScopeID, Name, ToolPrefix, Version, Origin, ManifestSHA256 string
	Scope                                                          wire.MCPSource
	Source                                                         wire.PluginSource
	ManifestJSON, ArtifactsJSON                                    json.RawMessage
	RunKind, State, InstalledBy                                    string
	RunMachineID, Code, PendingVersion, PrepareID                  sql.NullString
	AvailableVersion                                               sql.NullString
	MissingTools, IgnoredTools, AvailableDiff                      json.RawMessage
	PendingSinceMS                                                 sql.NullInt64
	CreatedAtMS, UpdatedAtMS                                       int64
}

type addonRevocation struct {
	Name, Version string
	Reason        json.RawMessage
	SeenAtMS      int64
}

type addonPrefixKey struct {
	scope   wire.MCPSource
	scopeID string
	prefix  string
}

type addonStore struct {
	db              *sql.DB
	loadErr         error
	mu              sync.RWMutex
	claims          map[addonPrefixKey]addon.PrefixConflict
	prefixes        map[string]int
	catalog         addonCatalog
	download        *http.Client
	cards           map[addonCardCacheKey]addonCardCacheEntry
	pendingUpgrades cache.Pending[string, addonCandidate]
	defaultLoads    cache.Pending[string, struct{}]
}

var errAddonStoreLoading = errors.New("loading plugin installations")

func (a *App) initAddonStore(parent context.Context) {
	a.addons = addonStore{
		db: a.sqlDB(), claims: make(map[addonPrefixKey]addon.PrefixConflict), prefixes: make(map[string]int),
		download: addonDownloadClient(),
	}
	if a.addons.db == nil {
		return
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	if err := a.addons.loadPrefixes(ctx); err != nil {
		a.addons.mu.Lock()
		a.addons.loadErr = err
		a.addons.mu.Unlock()
		a.log.Error("unable to load plugin tool prefixes", zap.Error(err))
		go a.retryAddonPrefixLoad(parent)
	}
}

func (s *addonStore) ready() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.loadErr != nil {
		return errAddonStoreLoading
	}
	return nil
}

func (a *App) retryAddonPrefixLoad(ctx context.Context) {
	policy := schedule.RetryPolicy{InitialInterval: time.Second, Multiplier: 2, MaxInterval: 30 * time.Second, Budget: 24 * time.Hour}
	for ctx.Err() == nil {
		err := schedule.Retry(ctx, "addon.prefix.load", policy, func(attempt context.Context) (bool, error) {
			loadCtx, cancel := context.WithTimeout(attempt, 10*time.Second)
			defer cancel()
			err := a.addons.loadPrefixes(loadCtx)
			a.addons.mu.Lock()
			a.addons.loadErr = err
			a.addons.mu.Unlock()
			return err != nil, err
		})
		if err == nil {
			a.log.Info("loaded plugin tool prefixes")
			return
		}
	}
}

func (s *addonStore) loadPrefixes(ctx context.Context) error {
	ctx = dbpolicy.WithCrossCut(ctx, "addon_store.go", dbpolicy.CrossRead)
	rows, err := s.db.QueryContext(ctx, `
		SELECT a.scope, a.scope_id, a.tool_prefix, a.id,
		       COALESCE((SELECT MIN(m.id) FROM mcp_services m WHERE m.addon_install_id=a.id), '')
		FROM addon_installs a`)
	if err != nil {
		return err
	}
	defer rows.Close()
	claims := make(map[addonPrefixKey]addon.PrefixConflict)
	prefixes := make(map[string]int)
	for rows.Next() {
		var k addonPrefixKey
		var c addon.PrefixConflict
		if err := rows.Scan(&k.scope, &k.scopeID, &k.prefix, &c.InstallID, &c.ServiceID); err != nil {
			return err
		}
		claims[k] = c
		prefixes[k.prefix]++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.claims, s.prefixes = claims, prefixes
	s.mu.Unlock()
	return nil
}

func (a *App) addonPrefixOf(name string) string {
	prefix, tool, ok := strings.Cut(name, "_")
	if !ok || tool == "" || strings.HasPrefix(tool, "_") {
		return ""
	}
	a.addons.mu.RLock()
	defer a.addons.mu.RUnlock()
	if a.addons.loadErr != nil || a.addons.prefixes[prefix] == 0 {
		return ""
	}
	return prefix
}

func (s *addonStore) prefixConflict(scope wire.MCPSource, scopeID, prefix, exceptID string) *addon.PrefixConflict {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.claims[addonPrefixKey{scope: scope, scopeID: scopeID, prefix: prefix}]
	if !ok || c.InstallID == exceptID {
		return nil
	}
	return &c
}

func (s *addonStore) claim(key addonPrefixKey, conflict addon.PrefixConflict) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return errAddonStoreLoading
	}
	if current, exists := s.claims[key]; exists {
		if current.InstallID == conflict.InstallID {
			return nil
		}
		return &current
	}
	s.claims[key] = conflict
	s.prefixes[key.prefix]++
	return nil
}

func (s *addonStore) release(key addonPrefixKey, installID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if current, exists := s.claims[key]; exists && current.InstallID == installID {
		delete(s.claims, key)
		s.prefixes[key.prefix]--
		if s.prefixes[key.prefix] == 0 {
			delete(s.prefixes, key.prefix)
		}
	}
}

const addonInstallColumns = `id, scope, scope_id, name, tool_prefix, version, source, origin, manifest_sha256,
	manifest_json, artifacts_json, run_kind, run_machine_id, state, code, missing_tools, ignored_tools,
	pending_version, pending_since_ms, prepare_id, available_version, available_diff, installed_by,
	created_at_ms, updated_at_ms`

func (s *addonStore) getInstall(ctx context.Context, id string) (addonInstall, error) {
	return scanAddonInstall(s.db.QueryRowContext(ctx, "SELECT "+addonInstallColumns+" FROM addon_installs WHERE id=?", id))
}

func scanAddonInstall(row interface{ Scan(...any) error }) (addonInstall, error) {
	var a addonInstall
	var missingTools, ignoredTools, availableDiff []byte
	err := row.Scan(&a.ID, &a.Scope, &a.ScopeID, &a.Name, &a.ToolPrefix, &a.Version, &a.Source,
		&a.Origin, &a.ManifestSHA256, &a.ManifestJSON, &a.ArtifactsJSON, &a.RunKind, &a.RunMachineID,
		&a.State, &a.Code, &missingTools, &ignoredTools, &a.PendingVersion, &a.PendingSinceMS,
		&a.PrepareID, &a.AvailableVersion, &availableDiff, &a.InstalledBy, &a.CreatedAtMS, &a.UpdatedAtMS)
	a.MissingTools, a.IgnoredTools, a.AvailableDiff = missingTools, ignoredTools, availableDiff
	return a, err
}

// insertInstall includes associated writes in the same transaction. The caller
// holds the prefix claim and releases it on failure.
func (s *addonStore) insertInstall(ctx context.Context, a addonInstall, linked func(*sql.Tx) (string, error)) error {
	if err := s.ready(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, "INSERT INTO addon_installs ("+addonInstallColumns+") VALUES ("+
		"?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		a.ID, a.Scope, a.ScopeID, a.Name, a.ToolPrefix, a.Version, a.Source, a.Origin, a.ManifestSHA256,
		a.ManifestJSON, a.ArtifactsJSON, a.RunKind, a.RunMachineID, a.State, a.Code, a.MissingTools, a.IgnoredTools,
		a.PendingVersion, a.PendingSinceMS, a.PrepareID, a.AvailableVersion, a.AvailableDiff, a.InstalledBy,
		a.CreatedAtMS, a.UpdatedAtMS)
	if err != nil {
		return err
	}
	if linked != nil {
		_, err = linked(tx)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

var errAddonInstallChanged = errors.New("plugin installation changed")

// updateInstall updates mutable lifecycle fields and any linked rows atomically.
func (s *addonStore) updateInstall(ctx context.Context, a addonInstall, ifUpdatedAtMS int64, linked func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	a.UpdatedAtMS = max(a.UpdatedAtMS, ifUpdatedAtMS+1)
	res, err := tx.ExecContext(ctx, `UPDATE addon_installs SET
		tool_prefix=?, version=?, manifest_sha256=?, manifest_json=?, artifacts_json=?, run_kind=?, run_machine_id=?,
		state=?, code=?, missing_tools=?, ignored_tools=?, pending_version=?, pending_since_ms=?,
		prepare_id=?, available_version=?, available_diff=?, updated_at_ms=? WHERE id=? AND updated_at_ms=?`,
		a.ToolPrefix, a.Version, a.ManifestSHA256, a.ManifestJSON, a.ArtifactsJSON, a.RunKind, a.RunMachineID,
		a.State, a.Code, a.MissingTools, a.IgnoredTools, a.PendingVersion, a.PendingSinceMS,
		a.PrepareID, a.AvailableVersion, a.AvailableDiff, a.UpdatedAtMS, a.ID, ifUpdatedAtMS)
	if err != nil {
		return err
	}
	if affected, err := res.RowsAffected(); err != nil {
		return err
	} else if affected != 1 {
		return errAddonInstallChanged
	}
	if linked != nil {
		if err := linked(tx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *addonStore) deleteInstall(ctx context.Context, a addonInstall, linked func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `DELETE FROM addon_installs WHERE id=? AND scope=? AND scope_id=? AND tool_prefix=?`,
		a.ID, a.Scope, a.ScopeID, a.ToolPrefix)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return sql.ErrNoRows
	}
	if linked != nil {
		if err := linked(tx); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.release(addonPrefixKey{scope: a.Scope, scopeID: a.ScopeID, prefix: a.ToolPrefix}, a.ID)
	return nil
}

func (s *addonStore) getRevocation(ctx context.Context, name, version string) (addonRevocation, error) {
	r := addonRevocation{Name: name, Version: version}
	err := s.db.QueryRowContext(ctx, `SELECT reason_json, seen_at_ms FROM addon_revocations WHERE name=? AND version=?`,
		name, version).Scan(&r.Reason, &r.SeenAtMS)
	return r, err
}

func (s *addonStore) putRevocation(ctx context.Context, r addonRevocation) error {
	if len(r.Reason) == 0 {
		r.Reason = json.RawMessage(`null`)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO addon_revocations (name, version, reason_json, seen_at_ms) VALUES (?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE reason_json=IF(VALUES(seen_at_ms) >= seen_at_ms, VALUES(reason_json), reason_json),
			seen_at_ms=GREATEST(seen_at_ms, VALUES(seen_at_ms))`, r.Name, r.Version, r.Reason, r.SeenAtMS)
	return err
}

func deleteOwnerAddonInstalls(ctx context.Context, tx *sql.Tx, owner string) ([]addonInstall, error) {
	rows, err := tx.QueryContext(ctx, "SELECT "+addonInstallColumns+
		" FROM addon_installs WHERE scope='user' AND scope_id=? FOR UPDATE", owner)
	installs, err := mcpRows(rows, err, scanAddonInstall)
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM addon_installs WHERE scope='user' AND scope_id=?", owner)
	return installs, err
}

func (s *addonStore) installedNamed(ctx context.Context, scope wire.MCPSource, scopeID, name string) (addonInstall, error) {
	return scanAddonInstall(s.db.QueryRowContext(ctx, "SELECT "+addonInstallColumns+
		" FROM addon_installs WHERE scope=? AND scope_id=? AND name=?", scope, scopeID, name))
}

func (s *addonStore) listScope(ctx context.Context, scope wire.MCPSource, scopeID string) ([]addonInstall, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+addonInstallColumns+
		" FROM addon_installs WHERE scope=? AND scope_id=? ORDER BY name,id", scope, scopeID)
	return mcpRows(rows, err, scanAddonInstall)
}

func (s *addonStore) listRevoked(ctx context.Context) ([]addonInstall, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+addonInstallColumns+` FROM addon_installs i
		WHERE i.source IN ('official','builtin') AND i.state<>'revoked' AND EXISTS
		(SELECT 1 FROM addon_revocations r WHERE r.name=i.name AND r.version=i.version)
		ORDER BY i.updated_at_ms,i.id LIMIT 100`)
	return mcpRows(rows, err, scanAddonInstall)
}

func (s *addonStore) listTimedOut(ctx context.Context, cutoff int64) ([]addonInstall, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+addonInstallColumns+` FROM addon_installs
		WHERE (state='installing' AND (prepare_id IS NOT NULL OR COALESCE(code,'')<>'mcp_binding_required')
			AND updated_at_ms<=?) OR pending_since_ms<=?
		ORDER BY updated_at_ms,id LIMIT 100`, cutoff, cutoff)
	return mcpRows(rows, err, scanAddonInstall)
}

func (s *addonStore) listBoundRemoteAddons(ctx context.Context) ([]addonInstall, error) {
	ctx = dbpolicy.WithCrossCut(ctx, "addon_store.go", dbpolicy.CrossRead)
	rows, err := s.db.QueryContext(ctx, "SELECT "+addonInstallColumns+` FROM addon_installs i
		WHERE run_kind='remote' AND state='installing' AND code='mcp_binding_required' AND prepare_id IS NULL
		AND EXISTS (SELECT 1 FROM mcp_services m JOIN mcp_bindings b ON b.service_id=m.id
			WHERE m.addon_install_id=i.id AND b.member=i.installed_by AND b.state='authorized')
		ORDER BY updated_at_ms,id LIMIT 16`)
	return mcpRows(rows, err, scanAddonInstall)
}

func (s *addonStore) listUpdatable(ctx context.Context) ([]addonInstall, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+addonInstallColumns+` FROM addon_installs
		WHERE source IN ('official','builtin') AND state<>'installing' AND pending_version IS NULL ORDER BY id`)
	return mcpRows(rows, err, scanAddonInstall)
}

func (s *addonStore) listRunnerRecovery(ctx context.Context) ([]addonInstall, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+addonInstallColumns+` FROM addon_installs
		WHERE run_kind='cloud' AND state IN ('failed','broken') AND code='runner_unavailable' ORDER BY updated_at_ms,id LIMIT 16`)
	return mcpRows(rows, err, scanAddonInstall)
}

func (s *addonStore) listMachineRecovery(ctx context.Context, machine string) ([]addonInstall, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+addonInstallColumns+` FROM addon_installs
		WHERE run_kind='machine' AND run_machine_id=? AND state<>'revoked' AND
		(pending_version IS NOT NULL OR state IN ('installing','active') OR
		(state IN ('failed','broken') AND code IN ('prepare_timeout','package_missing','machine_outdated','machine_offline')))
		ORDER BY updated_at_ms,id`, machine)
	return mcpRows(rows, err, scanAddonInstall)
}
