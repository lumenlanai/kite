package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/relay/dbpolicy"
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
	db       *sql.DB
	loadErr  error
	mu       sync.RWMutex
	claims   map[addonPrefixKey]addon.PrefixConflict
	prefixes map[string]int
}

var errAddonStoreLoading = errors.New("loading plugin installations")

func (a *App) initAddonStore(parent context.Context) {
	a.addons = addonStore{
		db: a.sqlDB(), claims: make(map[addonPrefixKey]addon.PrefixConflict), prefixes: make(map[string]int),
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
	delay := time.Second
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for attempt := 1; ; attempt++ {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		loadCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := a.addons.loadPrefixes(loadCtx)
		cancel()
		if err == nil {
			a.addons.mu.Lock()
			a.addons.loadErr = nil
			a.addons.mu.Unlock()
			a.log.Info("loaded plugin tool prefixes", zap.Int("attempt", attempt))
			return
		}
		if ctx.Err() != nil {
			return
		}
		delay = min(2*delay, 30*time.Second)
		a.addons.mu.Lock()
		a.addons.loadErr = err
		a.addons.mu.Unlock()
		a.log.Warn("unable to load plugin tool prefixes", zap.Int("attempt", attempt),
			zap.Error(err), zap.Int("retryAfterSec", int(delay/time.Second)))
		timer.Reset(delay)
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

const addonInstallColumns = `id, scope, scope_id, name, tool_prefix, version, source, origin, manifest_sha256,
	manifest_json, artifacts_json, run_kind, run_machine_id, state, code, missing_tools, ignored_tools,
	pending_version, pending_since_ms, prepare_id, available_version, available_diff, installed_by,
	created_at_ms, updated_at_ms`

func (s *addonStore) getInstall(ctx context.Context, id string) (addonInstall, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+addonInstallColumns+" FROM addon_installs WHERE id=?", id)
	var a addonInstall
	err := row.Scan(&a.ID, &a.Scope, &a.ScopeID, &a.Name, &a.ToolPrefix, &a.Version, &a.Source,
		&a.Origin, &a.ManifestSHA256, &a.ManifestJSON, &a.ArtifactsJSON, &a.RunKind, &a.RunMachineID,
		&a.State, &a.Code, &a.MissingTools, &a.IgnoredTools, &a.PendingVersion, &a.PendingSinceMS,
		&a.PrepareID, &a.AvailableVersion, &a.AvailableDiff, &a.InstalledBy, &a.CreatedAtMS, &a.UpdatedAtMS)
	return a, err
}

// insertInstall includes associated writes in the same transaction and exposes
// the prefix only after commit. linked returns the new service ID, if any.
func (s *addonStore) insertInstall(ctx context.Context, a addonInstall, linked func(*sql.Tx) (string, error)) error {
	if err := s.ready(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, "INSERT INTO addon_installs ("+addonInstallColumns+") VALUES ("+
		"?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		a.ID, a.Scope, a.ScopeID, a.Name, a.ToolPrefix, a.Version, a.Source, a.Origin, a.ManifestSHA256,
		a.ManifestJSON, a.ArtifactsJSON, a.RunKind, a.RunMachineID, a.State, a.Code, a.MissingTools, a.IgnoredTools,
		a.PendingVersion, a.PendingSinceMS, a.PrepareID, a.AvailableVersion, a.AvailableDiff, a.InstalledBy,
		a.CreatedAtMS, a.UpdatedAtMS)
	if err != nil {
		return err
	}
	var serviceID string
	if linked != nil {
		serviceID, err = linked(tx)
		if err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := tx.Commit(); err != nil {
		return err
	}
	key := addonPrefixKey{scope: a.Scope, scopeID: a.ScopeID, prefix: a.ToolPrefix}
	if _, ok := s.claims[key]; !ok {
		s.prefixes[a.ToolPrefix]++
	}
	s.claims[key] = addon.PrefixConflict{InstallID: a.ID, ServiceID: serviceID}
	return nil
}

var errAddonInstallChanged = errors.New("plugin installation changed")

// updateInstall updates mutable lifecycle fields and any linked rows atomically.
func (s *addonStore) updateInstall(ctx context.Context, a addonInstall, ifUpdatedAtMS int64, linked func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	a.UpdatedAtMS = max(a.UpdatedAtMS, ifUpdatedAtMS+1)
	res, err := tx.ExecContext(ctx, `UPDATE addon_installs SET
		version=?, manifest_sha256=?, manifest_json=?, artifacts_json=?, run_kind=?, run_machine_id=?,
		state=?, code=?, missing_tools=?, ignored_tools=?, pending_version=?, pending_since_ms=?,
		prepare_id=?, available_version=?, available_diff=?, updated_at_ms=? WHERE id=? AND updated_at_ms=?`,
		a.Version, a.ManifestSHA256, a.ManifestJSON, a.ArtifactsJSON, a.RunKind, a.RunMachineID,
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
	defer tx.Rollback()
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
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := tx.Commit(); err != nil {
		return err
	}
	key := addonPrefixKey{scope: a.Scope, scopeID: a.ScopeID, prefix: a.ToolPrefix}
	if current := s.claims[key]; current.InstallID == a.ID {
		delete(s.claims, key)
		s.prefixes[a.ToolPrefix]--
		if s.prefixes[a.ToolPrefix] == 0 {
			delete(s.prefixes, a.ToolPrefix)
		}
	}
	return nil
}

func (s *addonStore) getRevocation(ctx context.Context, name, version string) (addonRevocation, error) {
	r := addonRevocation{Name: name, Version: version}
	err := s.db.QueryRowContext(ctx, `SELECT reason_json, seen_at_ms FROM addon_revocations WHERE name=? AND version=?`,
		name, version).Scan(&r.Reason, &r.SeenAtMS)
	return r, err
}

func (s *addonStore) putRevocation(ctx context.Context, r addonRevocation) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO addon_revocations (name, version, reason_json, seen_at_ms) VALUES (?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE reason_json=IF(VALUES(seen_at_ms) >= seen_at_ms, VALUES(reason_json), reason_json),
			seen_at_ms=GREATEST(seen_at_ms, VALUES(seen_at_ms))`, r.Name, r.Version, r.Reason, r.SeenAtMS)
	return err
}
