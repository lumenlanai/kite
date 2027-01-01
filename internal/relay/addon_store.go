package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
		Name: "addon_icons", Class: dbpolicy.Direct, Home: "addon", Reason: dbpolicy.StateMachine,
		Note:      "Stores content-addressed icons from verified plugin packages.",
		Retention: "Keep signed or installed icons; sweep unreferenced third-party icons after 24 hours.",
		CrossCut: []dbpolicy.CrossRef{
			{File: "addon_backfill.go", Kind: dbpolicy.CrossMigration, Note: "Store the icon of each preloaded package resolved while migrating connections."},
		},
	})
	dbpolicy.Register(dbpolicy.Table{
		Name: "addon_installs", Class: dbpolicy.Direct, Home: "addon", Reason: dbpolicy.StateMachine,
		Note: "Records installed package versions, scope and lifecycle state.", Retention: "Keep until the plugin is uninstalled.",
		CrossCut: []dbpolicy.CrossRef{
			{File: "addon_store.go", Kind: dbpolicy.CrossRead, Note: "Load plugin prefixes with their linked service IDs at startup."},
			{File: "addon_backfill.go", Kind: dbpolicy.CrossMigration, Note: "Insert migrated installations and remove orphaned installations during link repair."},
			{File: "addon_targets.go", Kind: dbpolicy.CrossMerge, Note: "Installations follow their computers when targets change, merge or are removed."},
			{File: "connect_release.go", Kind: dbpolicy.CrossRead, Note: "Disconnect locks the installing row before disabling its notification subscription."},
		},
	})
	dbpolicy.Register(dbpolicy.Table{
		Name: "addon_index_state", Class: dbpolicy.Direct, Home: "addon", Reason: dbpolicy.StateMachine,
		Note:      "Keeps the newest accepted signed directory so an older one is never accepted again.",
		Retention: "Keep the single row; replace it when a newer directory is accepted.",
	})
	dbpolicy.Register(dbpolicy.Table{
		Name: "addon_revocations", Class: dbpolicy.Direct, Home: "addon", Reason: dbpolicy.StateMachine,
		Note: "Retains signed revocations when the directory is offline.", Retention: "Keep observed name and version revocations.",
	})
	dbpolicy.Register(dbpolicy.Table{
		Name: "addon_ui_views", Class: dbpolicy.Direct, Home: "addon", Reason: dbpolicy.StateMachine,
		Note:      "Content-addressed application view files served by one-time tickets.",
		Retention: "Keep views referenced by an installation; sweep unreferenced views after 24 hours.",
		CrossCut: []dbpolicy.CrossRef{
			{File: "addon_store.go", Kind: dbpolicy.CrossMerge, Note: "Application view files are added or refreshed in the installation transaction."},
		},
	})
	dbpolicy.Register(dbpolicy.Table{
		Name: "addon_install_targets", Class: dbpolicy.Direct, Home: "addon", Reason: dbpolicy.StateMachine,
		Note:      "One row per computer an installation runs on, with that computer's preparation state.",
		Retention: "Delete with the installation, the computer and on account purge.",
		CrossCut: []dbpolicy.CrossRef{
			{File: "addon_targets.go", Kind: dbpolicy.CrossMerge, Note: "Merging or removing a computer moves or deletes its targets."},
			{File: "addon_targets.go", Kind: dbpolicy.CrossRead, Note: "Sweeps find stale, failed and waiting computers across installations."},
			{File: "addon_exec.go", Kind: dbpolicy.CrossMerge, Note: "A computer that lost its package is marked for that installation."},
			{File: "addon_lifecycle.go", Kind: dbpolicy.CrossMerge, Note: "Revocation and location changes update targets with the installation."},
		},
	})
	dbpolicy.Register(dbpolicy.Table{
		Name: "addon_file_handler_prefs", Class: dbpolicy.Direct, Home: "addon", Reason: dbpolicy.StateMachine,
		Note:      "The installation a person chose to open one file extension.",
		Retention: "Delete on uninstall, when an update drops the extension and on account purge.",
		CrossCut: []dbpolicy.CrossRef{
			{File: "addon_targets.go", Kind: dbpolicy.CrossMerge, Note: "Startup removes choices whose installation is gone."},
			{File: "addon_file_handoff.go", Kind: dbpolicy.CrossMerge, Note: "The person choosing an app reads, sets and clears their own choices."},
			{File: "addon_upgrade.go", Kind: dbpolicy.CrossMerge, Note: "An update drops choices for extensions it no longer opens."},
			{File: "mcp_store.go", Kind: dbpolicy.CrossMerge, Note: "Account purge locks the choices with the other member rows."},
		},
	})
	dbpolicy.Register(dbpolicy.Table{
		Name: "addon_app_state", Class: dbpolicy.Direct, Home: "addon", Reason: dbpolicy.StateMachine,
		Note:      "Per-owner application view state, scoped by installation and view.",
		Retention: "Keep while installed; delete with the installation and on account purge.",
		CrossCut: []dbpolicy.CrossRef{
			{File: "addon_store.go", Kind: dbpolicy.CrossMerge, Note: "Application state is deleted with its installation or owner."},
		},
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
	AppViewsJSON                                                   json.RawMessage
	PendingSinceMS                                                 sql.NullInt64
	RunAllMachines                                                 bool
	PendingCandidateJSON                                           []byte
	CreatedAtMS, UpdatedAtMS                                       int64
}

type appViewRecord struct {
	Name   string `json:"name"`
	File   string `json:"file"`
	Sha256 string `json:"sha256"`
	Bytes  int    `json:"bytes"`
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
	db           *sql.DB
	loadErr      error
	mu           sync.RWMutex
	claims       map[addonPrefixKey]addon.PrefixConflict
	prefixes     map[string]int
	catalog      addonCatalog
	download     *http.Client
	directory    addonDirectoryCheck
	details      addonDetails
	cards        map[addonCardCacheKey]addonCardCacheEntry
	defaultLoads cache.Pending[string, struct{}]
	// cloudPreparing marks update requests to the runner that are under way.
	cloudPreparing cache.Pending[string, struct{}]
	// targetsStarted is set once the startup reconciliation of targets succeeded.
	targetsStarted atomic.Bool
	targetsMu      sync.Mutex
	installLocks   cache.Pending[string, *sync.Mutex] // by install id

	// retries holds the automatic retry backoff per install. It lives only in
	// memory: after a restart every recoverable install is due at once.
	retryMu sync.Mutex
	retries map[string]addonRetry
	// runner remembers the last runner health and inventory check.
	runnerHealthy   bool
	runnerCheckedAt time.Time
}

type addonRetry struct {
	failures int
	next     time.Time
}

// addonRetryInterval is the wait after the nth consecutive failure.
func addonRetryInterval(failures int) time.Duration {
	switch failures {
	case 1:
		return time.Minute
	case 2:
		return 5 * time.Minute
	default:
		return 30 * time.Minute
	}
}

// noteRetryFailure counts one more failed preparation and schedules the next
// attempt no earlier than the backoff or the host's retry hint.
func (s *addonStore) noteRetryFailure(id string, retryAfterSec int, now time.Time) time.Time {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	if s.retries == nil {
		s.retries = make(map[string]addonRetry)
	}
	retry := s.retries[id]
	retry.failures++
	retry.next = now.Add(max(addonRetryInterval(retry.failures), time.Duration(retryAfterSec)*time.Second))
	s.retries[id] = retry
	return retry.next
}

func (s *addonStore) retryAt(id string) (time.Time, bool) {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	retry, ok := s.retries[id]
	return retry.next, ok
}

func (s *addonStore) clearRetry(id string) {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	delete(s.retries, id)
}

var errAddonStoreLoading = errors.New("loading plugin installations")

func (a *App) initAddonStore(parent context.Context) {
	a.addons = addonStore{
		db: a.sqlDB(), claims: make(map[addonPrefixKey]addon.PrefixConflict), prefixes: make(map[string]int),
		download: a.addonDownloadClient(),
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

func (a *App) addonPrefixOf(name string) (string, error) {
	a.addons.mu.RLock()
	defer a.addons.mu.RUnlock()
	if a.addons.loadErr != nil {
		return "", a.addons.loadErr
	}
	prefix, tool, ok := strings.Cut(name, "_")
	if !ok || tool == "" || strings.HasPrefix(tool, "_") || a.addons.prefixes[prefix] == 0 {
		return "", nil
	}
	return prefix, nil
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
	created_at_ms, updated_at_ms, app_views_json, run_all_machines, pending_candidate_json`

func (s *addonStore) getInstall(ctx context.Context, id string) (addonInstall, error) {
	return scanAddonInstall(s.db.QueryRowContext(ctx, "SELECT "+addonInstallColumns+" FROM addon_installs WHERE id=?", id))
}

func scanAddonInstall(row interface{ Scan(...any) error }) (addonInstall, error) {
	var a addonInstall
	var missingTools, ignoredTools, availableDiff, appViews []byte
	err := row.Scan(&a.ID, &a.Scope, &a.ScopeID, &a.Name, &a.ToolPrefix, &a.Version, &a.Source,
		&a.Origin, &a.ManifestSHA256, &a.ManifestJSON, &a.ArtifactsJSON, &a.RunKind, &a.RunMachineID,
		&a.State, &a.Code, &missingTools, &ignoredTools, &a.PendingVersion, &a.PendingSinceMS,
		&a.PrepareID, &a.AvailableVersion, &availableDiff, &a.InstalledBy, &a.CreatedAtMS, &a.UpdatedAtMS, &appViews,
		&a.RunAllMachines, &a.PendingCandidateJSON)
	a.MissingTools, a.IgnoredTools, a.AvailableDiff, a.AppViewsJSON = missingTools, ignoredTools, availableDiff, appViews
	return a, err
}

func insertAddonInstallRow(ctx context.Context, tx *sql.Tx, a addonInstall) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO addon_installs ("+addonInstallColumns+") VALUES ("+
		"?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		a.ID, a.Scope, a.ScopeID, a.Name, a.ToolPrefix, a.Version, a.Source, a.Origin, a.ManifestSHA256,
		a.ManifestJSON, a.ArtifactsJSON, a.RunKind, a.RunMachineID, a.State, a.Code, a.MissingTools, a.IgnoredTools,
		a.PendingVersion, a.PendingSinceMS, a.PrepareID, a.AvailableVersion, a.AvailableDiff, a.InstalledBy,
		a.CreatedAtMS, a.UpdatedAtMS, a.AppViewsJSON, a.RunAllMachines, nullableJSON(a.PendingCandidateJSON))
	return err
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
	if err := insertAddonInstallRow(ctx, tx, a); err != nil {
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

var (
	errAddonInstallChanged = errors.New("plugin installation changed")
	errAddonInstallFlipped = errors.New("plugin version already took over")
)

// updateInstall updates mutable lifecycle fields and any linked rows atomically.
func (s *addonStore) updateInstall(ctx context.Context, a addonInstall, ifUpdatedAtMS int64, linked func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := writeAddonInstall(ctx, tx, a, ifUpdatedAtMS, linked); err != nil {
		return err
	}
	return tx.Commit()
}

// updateLockedInstall writes next over the row as it is once locked. merge sees
// that row, refuses a write it no longer wants and carries over what others
// changed.
func (s *addonStore) updateLockedInstall(ctx context.Context, next addonInstall,
	merge func(current addonInstall, next *addonInstall) error, linked func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := scanAddonInstall(tx.QueryRowContext(ctx,
		"SELECT "+addonInstallColumns+" FROM addon_installs WHERE id=? FOR UPDATE", next.ID))
	if err != nil {
		return err
	}
	if err := merge(current, &next); err != nil {
		return err
	}
	if err := writeAddonInstall(ctx, tx, next, current.UpdatedAtMS, linked); err != nil {
		return err
	}
	return tx.Commit()
}

func writeAddonInstall(ctx context.Context, tx *sql.Tx, a addonInstall, ifUpdatedAtMS int64, linked func(*sql.Tx) error) error {
	a.UpdatedAtMS = max(a.UpdatedAtMS, ifUpdatedAtMS+1)
	if !a.PendingVersion.Valid {
		// A candidate and its clock live only while their update does.
		a.PendingCandidateJSON, a.PendingSinceMS = nil, sql.NullInt64{}
	}
	res, err := tx.ExecContext(ctx, `UPDATE addon_installs SET
		tool_prefix=?, version=?, manifest_sha256=?, manifest_json=?, artifacts_json=?, run_kind=?, run_machine_id=?,
		state=?, code=?, missing_tools=?, ignored_tools=?, pending_version=?, pending_since_ms=?,
		prepare_id=?, available_version=?, available_diff=?, updated_at_ms=?, app_views_json=?,
		run_all_machines=?, pending_candidate_json=? WHERE id=? AND updated_at_ms=?`,
		a.ToolPrefix, a.Version, a.ManifestSHA256, a.ManifestJSON, a.ArtifactsJSON, a.RunKind, a.RunMachineID,
		a.State, a.Code, a.MissingTools, a.IgnoredTools, a.PendingVersion, a.PendingSinceMS,
		a.PrepareID, a.AvailableVersion, a.AvailableDiff, a.UpdatedAtMS, a.AppViewsJSON,
		a.RunAllMachines, nullableJSON(a.PendingCandidateJSON), a.ID, ifUpdatedAtMS)
	if err != nil {
		return err
	}
	if affected, err := res.RowsAffected(); err != nil {
		return err
	} else if affected != 1 {
		return errAddonInstallChanged
	}
	if linked != nil {
		return linked(tx)
	}
	return nil
}

// deleteInstall also removes the installation's targets and file choices and
// returns the computers that held one.
func (s *addonStore) deleteInstall(ctx context.Context, a addonInstall, linked func(*sql.Tx) error) ([]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `DELETE FROM addon_installs WHERE id=? AND scope=? AND scope_id=? AND tool_prefix=?`,
		a.ID, a.Scope, a.ScopeID, a.ToolPrefix)
	if err != nil {
		return nil, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if affected == 0 {
		return nil, sql.ErrNoRows
	}
	machines, err := targetMachinesTx(ctx, tx, a.ID)
	if err != nil {
		return nil, err
	}
	for _, query := range []string{"DELETE FROM addon_install_targets WHERE install_id=?", "DELETE FROM addon_file_handler_prefs WHERE install_id=?"} {
		if _, err := tx.ExecContext(ctx, query, a.ID); err != nil {
			return nil, err
		}
	}
	if linked != nil {
		if err := linked(tx); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM addon_app_state WHERE install_id=?", a.ID); err != nil {
		return nil, err
	}
	// Notify channel cascade follows the fixed transaction table order and keeps
	// the legacy table from re-creating an uninstalled channel on next startup.
	if a.Scope == "user" {
		if _, err := tx.ExecContext(ctx, "DELETE FROM addon_notify_subscriptions WHERE owner=? AND install_id=?", a.ScopeID, a.ID); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE notify_outbound_channel SET migrated_install_id='user:uninstalled' WHERE owner=? AND migrated_install_id=?", a.ScopeID, a.ID); err != nil {
			return nil, err
		}
	} else {
		if _, err := tx.ExecContext(ctx, "DELETE FROM addon_notify_subscriptions WHERE install_id=?", a.ID); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE notify_outbound_channel SET migrated_install_id='user:uninstalled' WHERE migrated_install_id=?", a.ID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.release(addonPrefixKey{scope: a.Scope, scopeID: a.ScopeID, prefix: a.ToolPrefix}, a.ID)
	return machines, nil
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

func (s *addonStore) putIcon(ctx context.Context, icon addon.Icon, signed bool, now time.Time) error {
	seen := now.UnixMilli()
	_, err := s.db.ExecContext(ctx, `INSERT INTO addon_icons (sha256, content_type, body, signed, seen_at_ms)
		VALUES (?, ?, ?, ?, ?) ON DUPLICATE KEY UPDATE signed=GREATEST(signed, ?), seen_at_ms=GREATEST(seen_at_ms, ?)`,
		icon.SHA256, icon.Type, icon.Body, signed, seen, signed, seen)
	return err
}

func (s *addonStore) getIcon(ctx context.Context, sha string) (addon.Icon, error) {
	icon := addon.Icon{IconRef: addon.IconRef{SHA256: sha}}
	err := s.db.QueryRowContext(ctx, "SELECT content_type, body FROM addon_icons WHERE sha256=?", sha).
		Scan(&icon.Type, &icon.Body)
	return icon, err
}

func (s *addonStore) sweepIcons(ctx context.Context, now time.Time) error {
	cutoff := now.Add(-24 * time.Hour).UnixMilli()
	const unreferenced = `NOT EXISTS (
		SELECT 1 FROM addon_installs AS i WHERE i.source='third_party'
		AND JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(i.manifest_json), i.manifest_json, '{}'), '$.icon.sha256')) = addon_icons.sha256
	)`
	rows, err := s.db.QueryContext(ctx, `SELECT sha256 FROM addon_icons
		WHERE signed=0 AND seen_at_ms<? AND `+unreferenced+` ORDER BY seen_at_ms, sha256 LIMIT 100`, cutoff)
	candidates, err := mcpRows(rows, err, func(row interface{ Scan(...any) error }) (string, error) {
		var sha string
		err := row.Scan(&sha)
		return sha, err
	})
	if err != nil {
		return err
	}
	for _, sha := range candidates {
		// Recheck eligibility in case an install referenced or refreshed the icon after selection.
		_, err := s.db.ExecContext(ctx, "DELETE FROM addon_icons WHERE sha256=? AND signed=0 AND seen_at_ms<? AND "+unreferenced, sha, cutoff)
		if err != nil {
			return err
		}
	}
	return nil
}

func deleteOwnerAddonInstalls(ctx context.Context, tx *sql.Tx, owner string) ([]addonInstall, error) {
	rows, err := tx.QueryContext(ctx, "SELECT "+addonInstallColumns+
		" FROM addon_installs WHERE scope='user' AND scope_id=? ORDER BY id FOR UPDATE", owner)
	installs, err := mcpRows(rows, err, scanAddonInstall)
	if err != nil {
		return nil, err
	}
	for _, query := range []string{
		"DELETE t FROM addon_install_targets t JOIN addon_installs i ON i.id=t.install_id WHERE i.scope='user' AND i.scope_id=?",
		"DELETE FROM addon_file_handler_prefs WHERE owner=?",
		"DELETE FROM addon_app_state WHERE owner=?",
	} {
		if _, err = tx.ExecContext(ctx, query, owner); err != nil {
			return nil, err
		}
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

// listActiveFileHandlers returns active installations a member may use as file
// processors: official packages and packages the member explicitly installed.
func (s *addonStore) listActiveFileHandlers(ctx context.Context, owner string) ([]addonInstall, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+addonInstallColumns+
		" FROM addon_installs WHERE state='active' AND scope='user' AND scope_id=?"+
		" ORDER BY created_at_ms DESC, id ASC", owner)
	return mcpRows(rows, err, scanAddonInstall)
}

// installedArtifact finds a package digest still referenced by an installed
// official or builtin plugin. It lets a reconnecting computer get its package
// even when the plugin directory is unreachable or emptied.
func (s *addonStore) installedArtifact(ctx context.Context, digest string) (addon.Artifact, addon.Release, bool, error) {
	if s.db == nil || !addonDigest(digest) {
		return addon.Artifact{}, addon.Release{}, false, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT name, version, artifacts_json FROM addon_installs
		WHERE source IN ('official','builtin') AND state <> 'revoked' ORDER BY id`)
	if err != nil {
		return addon.Artifact{}, addon.Release{}, false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name, version string
		var raw []byte
		if err := rows.Scan(&name, &version, &raw); err != nil {
			return addon.Artifact{}, addon.Release{}, false, err
		}
		var artifacts []addon.Artifact
		if json.Unmarshal(raw, &artifacts) != nil {
			continue
		}
		for _, artifact := range artifacts {
			if strings.EqualFold(artifact.SHA256, digest) {
				return artifact, addon.Release{Name: name, Version: version, Artifacts: artifacts}, true, nil
			}
		}
	}
	return addon.Artifact{}, addon.Release{}, false, rows.Err()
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
		WHERE ((state='installing' AND (prepare_id IS NOT NULL OR COALESCE(code,'') NOT IN ('mcp_binding_required','waiting_machine'))
			AND updated_at_ms<=?) OR pending_since_ms<=?)
			AND NOT EXISTS (SELECT 1 FROM addon_install_targets t WHERE t.install_id=addon_installs.id)
		ORDER BY updated_at_ms,id LIMIT 100`, cutoff, cutoff)
	return mcpRows(rows, err, scanAddonInstall)
}

func (s *addonStore) listBoundRemoteAddons(ctx context.Context) ([]addonInstall, error) {
	ctx = dbpolicy.WithCrossCut(ctx, "addon_store.go", dbpolicy.CrossRead)
	rows, err := s.db.QueryContext(ctx, "SELECT "+addonInstallColumns+` FROM addon_installs i
		WHERE state='installing' AND code='mcp_binding_required' AND prepare_id IS NULL
		AND EXISTS (SELECT 1 FROM mcp_services m JOIN mcp_bindings b ON b.service_id=m.id
			WHERE m.addon_install_id=i.id AND b.member=i.installed_by AND b.state='authorized'
			AND (b.secret_ct IS NOT NULL OR b.credential_ref IS NOT NULL OR (b.auth_kind='oauth' AND b.vault_item_id IS NOT NULL) OR EXISTS
				(SELECT 1 FROM vault_items v WHERE v.id=b.vault_item_id AND v.scope='member' AND v.scope_id=b.member)))
		ORDER BY updated_at_ms,id LIMIT 16`)
	return mcpRows(rows, err, scanAddonInstall)
}

func (s *addonStore) listUpdatable(ctx context.Context) ([]addonInstall, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+addonInstallColumns+` FROM addon_installs
		WHERE source IN ('official','builtin') AND state<>'installing' AND pending_version IS NULL ORDER BY id`)
	return mcpRows(rows, err, scanAddonInstall)
}

// listFirstPartyIDs lists every official and built-in install.
func (s *addonStore) listFirstPartyIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id FROM addon_installs WHERE source IN ('official','builtin') ORDER BY id")
	return mcpRows(rows, err, func(row interface{ Scan(...any) error }) (string, error) {
		var id string
		return id, row.Scan(&id)
	})
}

// listRecoverable returns failed or broken installs whose code can recover,
// oldest change first. Backfill codes keep their own retry.
func (s *addonStore) listRecoverable(ctx context.Context, limit int) ([]addonInstall, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+addonInstallColumns+` FROM addon_installs
		WHERE state IN ('failed','broken') AND COALESCE(code,'') NOT IN
			('plugin_package_mismatch','plugin_signature_invalid','plugin_protocol_unsupported','plugin_run_location_not_allowed')
		AND COALESCE(code,'') NOT LIKE 'backfill!_%' ESCAPE '!'
		ORDER BY updated_at_ms,id LIMIT ?`, limit)
	return mcpRows(rows, err, scanAddonInstall)
}

// listHeldInstalls returns every install that runs on one holder: a machine
// id, or the cloud runner when machine is empty.
func (s *addonStore) listHeldInstalls(ctx context.Context, machine string) ([]addonInstall, error) {
	if machine == "" {
		rows, err := s.db.QueryContext(ctx, "SELECT "+addonInstallColumns+
			" FROM addon_installs WHERE run_kind='cloud' ORDER BY updated_at_ms,id")
		return mcpRows(rows, err, scanAddonInstall)
	}
	// Installs with targets are held where a target says; the rest where their row says.
	rows, err := s.db.QueryContext(ctx, "SELECT "+addonInstallColumns+` FROM addon_installs i WHERE i.run_kind='machine' AND
		(EXISTS (SELECT 1 FROM addon_install_targets t WHERE t.install_id=i.id AND t.machine_id=?)
		 OR i.run_machine_id=? AND NOT EXISTS (SELECT 1 FROM addon_install_targets t WHERE t.install_id=i.id))
		ORDER BY i.updated_at_ms,i.id`, machine, machine)
	return mcpRows(rows, err, scanAddonInstall)
}

// indexFloor reads the generatedAt and digest of the newest accepted directory.
func (s *addonStore) indexFloor(ctx context.Context) (generatedAtMS int64, digest string, found bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT generated_at_ms, index_sha256 FROM addon_index_state WHERE id=1`).
		Scan(&generatedAtMS, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, nil
	}
	return generatedAtMS, digest, err == nil, err
}

// acceptIndexFloor records a directory as the newest accepted one. It reports
// false when another relay changed the floor first; the caller reads it again.
func (s *addonStore) acceptIndexFloor(ctx context.Context, generatedAtMS int64, digest string, first bool) (bool, error) {
	now := time.Now().UnixMilli()
	var res sql.Result
	var err error
	if first {
		res, err = s.db.ExecContext(ctx, `INSERT IGNORE INTO addon_index_state (id, generated_at_ms, index_sha256, accepted_at_ms)
			VALUES (1, ?, ?, ?)`, generatedAtMS, digest, now)
	} else {
		res, err = s.db.ExecContext(ctx, `UPDATE addon_index_state SET generated_at_ms=?, index_sha256=?, accepted_at_ms=?
			WHERE id=1 AND generated_at_ms<?`, generatedAtMS, digest, now, generatedAtMS)
	}
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	return affected == 1, err
}

// nullableJSON stores an absent document as NULL, not as an empty one.
func nullableJSON(raw []byte) any {
	if len(raw) == 0 {
		return nil
	}
	return raw
}

func (install addonInstall) appViews() []appViewRecord {
	if len(install.AppViewsJSON) == 0 {
		return nil
	}
	var views []appViewRecord
	if json.Unmarshal(install.AppViewsJSON, &views) != nil {
		return nil
	}
	return views
}

// putUIViewsTx stores content-addressed view bodies in the installation transaction.
func putUIViewsTx(ctx context.Context, tx mcpSQLWriter, bodies map[string][]byte, now int64) error {
	for file, body := range bodies {
		sum := sha256.Sum256(body)
		digest := hex.EncodeToString(sum[:])
		if _, err := tx.ExecContext(ctx, `INSERT INTO addon_ui_views (sha256, body, bytes, seen_at_ms)
			VALUES (?, ?, ?, ?) ON DUPLICATE KEY UPDATE seen_at_ms=GREATEST(seen_at_ms, VALUES(seen_at_ms))`,
			digest, body, len(body), now); err != nil {
			return err
		}
		_ = file
	}
	return nil
}

func (s *addonStore) getUIView(ctx context.Context, digest string) ([]byte, error) {
	var body []byte
	err := s.db.QueryRowContext(ctx, "SELECT body FROM addon_ui_views WHERE sha256=?", strings.ToLower(digest)).Scan(&body)
	return body, err
}

func (s *addonStore) sweepUIViews(ctx context.Context, now time.Time) error {
	cutoff := now.Add(-24 * time.Hour).UnixMilli()
	rows, err := s.db.QueryContext(ctx, "SELECT app_views_json FROM addon_installs WHERE app_views_json IS NOT NULL")
	installs, err := mcpRows(rows, err, func(row interface{ Scan(...any) error }) (string, error) {
		var raw []byte
		err := row.Scan(&raw)
		return string(raw), err
	})
	if err != nil {
		return err
	}
	referenced := make(map[string]bool)
	for _, raw := range installs {
		var views []appViewRecord
		if json.Unmarshal([]byte(raw), &views) != nil {
			continue
		}
		for _, view := range views {
			referenced[strings.ToLower(view.Sha256)] = true
		}
	}
	rows, err = s.db.QueryContext(ctx, `SELECT sha256 FROM addon_ui_views
		WHERE seen_at_ms<? ORDER BY seen_at_ms, sha256 LIMIT 100`, cutoff)
	candidates, err := mcpRows(rows, err, func(row interface{ Scan(...any) error }) (string, error) {
		var digest string
		err := row.Scan(&digest)
		return digest, err
	})
	if err != nil {
		return err
	}
	for _, digest := range candidates {
		if referenced[strings.ToLower(digest)] {
			continue
		}
		if _, err := s.db.ExecContext(ctx, "DELETE FROM addon_ui_views WHERE sha256=? AND seen_at_ms<?", digest, cutoff); err != nil {
			return err
		}
	}
	return nil
}

func (s *addonStore) getAppState(ctx context.Context, owner, installID, view string) (json.RawMessage, error) {
	var body []byte
	err := s.db.QueryRowContext(ctx, "SELECT body FROM addon_app_state WHERE owner=? AND install_id=? AND view=?",
		owner, installID, view).Scan(&body)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(body), nil
}

func lockAddonInstallForUpdate(ctx context.Context, tx *sql.Tx, id string) error {
	var found string
	return tx.QueryRowContext(ctx, "SELECT id FROM addon_installs WHERE id=? FOR UPDATE", id).Scan(&found)
}

func (s *addonStore) putAppState(ctx context.Context, owner, installID, view string, body json.RawMessage, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var id string
	if err := tx.QueryRowContext(ctx, "SELECT id FROM addon_installs WHERE id=? FOR UPDATE", installID).Scan(&id); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO addon_app_state (owner, install_id, view, body, bytes, updated_at_ms)
		VALUES (?, ?, ?, ?, ?, ?) ON DUPLICATE KEY UPDATE body=VALUES(body), bytes=VALUES(bytes), updated_at_ms=VALUES(updated_at_ms)`,
		owner, installID, view, []byte(body), len(body), now.UnixMilli())
	if err != nil {
		return err
	}
	return tx.Commit()
}

// updateAppState rewrites one state row from what it holds now; next receives
// nil when there is none. Locking the install row first keeps two first writes
// from both landing.
func (s *addonStore) updateAppState(ctx context.Context, owner, installID, view string, now time.Time,
	next func(body []byte) ([]byte, error)) error {
	return s.updateAppStateFor(ctx, owner, installID, view, now, func(_, body []byte) ([]byte, error) { return next(body) })
}

// updateAppStateFor also hands next the manifest as it is under the lock, so an
// upgrade cannot change what the row is checked against.
func (s *addonStore) updateAppStateFor(ctx context.Context, owner, installID, view string, now time.Time,
	next func(manifest, body []byte) ([]byte, error)) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var manifest []byte
	if err := tx.QueryRowContext(ctx, "SELECT manifest_json FROM addon_installs WHERE id=? FOR UPDATE", installID).
		Scan(&manifest); err != nil {
		return err
	}
	var body []byte
	err = tx.QueryRowContext(ctx, "SELECT body FROM addon_app_state WHERE owner=? AND install_id=? AND view=?",
		owner, installID, view).Scan(&body)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	updated, err := next(manifest, body)
	if err != nil {
		return err
	}
	if err := writeAppState(ctx, tx, owner, installID, view, updated, now.UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

func writeAppState(ctx context.Context, tx mcpSQLWriter, owner, installID, view string, body []byte, at int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO addon_app_state (owner, install_id, view, body, bytes, updated_at_ms)
		VALUES (?, ?, ?, ?, ?, ?) ON DUPLICATE KEY UPDATE body=VALUES(body), bytes=VALUES(bytes), updated_at_ms=VALUES(updated_at_ms)`,
		owner, installID, view, body, len(body), at)
	return err
}

// pruneAppGrants removes, from every member's choices for an install, what the
// version taking over no longer asks for: asking again later asks the person again.
func pruneAppGrants(ctx context.Context, tx *sql.Tx, installID string, asked []string, at int64) error {
	rows, err := tx.QueryContext(ctx, "SELECT owner, body FROM addon_app_state WHERE install_id=? AND view=? FOR UPDATE",
		installID, appGrantsView)
	type row struct {
		owner string
		body  []byte
	}
	stored, err := mcpRows(rows, err, func(r interface{ Scan(...any) error }) (row, error) {
		var out row
		err := r.Scan(&out.owner, &out.body)
		return out, err
	})
	if err != nil {
		return err
	}
	for _, member := range stored {
		grants, err := parseAppGrants(member.body)
		if err != nil {
			return err
		}
		before := len(grants)
		maps.DeleteFunc(grants, func(id string, _ appGrant) bool { return !slices.Contains(asked, id) })
		if len(grants) == before {
			continue
		}
		body, err := json.Marshal(grants)
		if err != nil {
			return err
		}
		if err := writeAppState(ctx, tx, member.owner, installID, appGrantsView, body, at); err != nil {
			return err
		}
	}
	return nil
}

func (s *addonStore) localAddonPackages(ctx context.Context, machine string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT artifacts_json FROM addon_installs
		WHERE origin LIKE ? AND state<>'revoked' ORDER BY id`, "kite-local://"+machine+"/%")
	records, err := mcpRows(rows, err, func(row interface{ Scan(...any) error }) (string, error) {
		var raw []byte
		err := row.Scan(&raw)
		return string(raw), err
	})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(records))
	for _, raw := range records {
		// Only packed folders are listed here, each with its one package.
		if sha := installPackageSHA(addonInstall{ArtifactsJSON: json.RawMessage(raw)}, ""); sha != "" {
			out = append(out, sha)
		}
	}
	return out, nil
}

// chooseFileHandler records owner's handler for ext.
func (s *addonStore) chooseFileHandler(ctx context.Context, owner, installID, ext string) error {
	// The row is locked and judged again, so an uninstall, a pause or an update
	// in between cannot leave a choice it no longer allows.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := scanAddonInstall(tx.QueryRowContext(ctx,
		"SELECT "+addonInstallColumns+" FROM addon_installs WHERE id=? FOR UPDATE", installID))
	if errors.Is(err, sql.ErrNoRows) {
		return addonProblem{Code: "not_found"}
	} else if err != nil {
		return err
	}
	if !addonOpensExtension(current, ext) {
		return addonProblem{Code: "mcp_input_invalid", Field: "extension"}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO addon_file_handler_prefs (owner, ext, install_id, updated_at_ms) VALUES (?,?,?,?)
		ON DUPLICATE KEY UPDATE install_id=VALUES(install_id), updated_at_ms=VALUES(updated_at_ms)`,
		owner, ext, installID, mcpNow()); err != nil {
		return err
	}
	return tx.Commit()
}

// addonOwnerTargetsLock is the per-computer step of purging an account, taken in
// that transaction's lock order.
const addonOwnerTargetsLock = `SELECT t.machine_id FROM addon_install_targets t JOIN addon_installs i ON i.id=t.install_id
	WHERE i.scope='user' AND i.scope_id=? ORDER BY t.install_id,t.machine_id FOR UPDATE`
