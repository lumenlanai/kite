package relay

// A stateless file handler is one installation on several computers: the
// installation row holds the version and catalog, addon_install_targets holds
// each computer's preparation. Every transaction that writes a target locks
// the installation row first (machines, then addon_installs by id, then
// addon_install_targets by machine_id); frames are sent outside transactions.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/wire"
)

const (
	addonWaitingMachine  = "waiting_machine"
	addonMachineOutdated = "machine_outdated"
	addonTargetTimeout   = 10 * time.Minute
)

type addonTarget struct {
	InstallID, MachineID, State, Version, ManifestSHA256 string
	Code, PrepareID, PendingVersion, PackageSHA256       sql.NullString
	PrepareStartedMS                                     sql.NullInt64
	UpdatedAtMS                                          int64
}

// addonMultiCapable reports a stateless file handler: it opens files, keeps
// no account or notification state and runs only local programs.
func addonMultiCapable(manifest *addon.Manifest) bool {
	if manifest == nil || manifest.App == nil || len(manifest.App.FileHandlers) == 0 ||
		manifest.Connect != nil || manifest.Notify != nil || len(manifest.Hosts) != 0 || len(manifest.Servers) == 0 {
		return false
	}
	for _, server := range manifest.Servers {
		if server.Command == "" || server.URL != "" {
			return false
		}
	}
	return true
}

// multiTarget reports that the computers of this installation are its targets.
func (install addonInstall) multiTarget() bool {
	if install.RunKind != "machine" {
		return false
	}
	manifest, err := install.manifest()
	return err == nil && addonMultiCapable(manifest)
}

type addonSQL interface {
	mcpSQLWriter
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

const addonTargetColumns = `install_id, machine_id, state, code, version, manifest_sha256, prepare_id,
	prepare_started_at_ms, pending_version, package_sha256, updated_at_ms`

func scanAddonTarget(row interface{ Scan(...any) error }) (addonTarget, error) {
	var t addonTarget
	err := row.Scan(&t.InstallID, &t.MachineID, &t.State, &t.Code, &t.Version, &t.ManifestSHA256, &t.PrepareID,
		&t.PrepareStartedMS, &t.PendingVersion, &t.PackageSHA256, &t.UpdatedAtMS)
	return t, err
}

func queryAddonTargets(ctx context.Context, q addonSQL, where string, args ...any) ([]addonTarget, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+addonTargetColumns+" FROM addon_install_targets "+where, args...)
	return mcpRows(rows, err, scanAddonTarget)
}

func (a *App) addonTargets(ctx context.Context, installID string) ([]addonTarget, error) {
	return queryAddonTargets(ctx, a.addons.db, "WHERE install_id=? ORDER BY machine_id", installID)
}

func (a *App) addonTargetOn(ctx context.Context, installID, machine string) (addonTarget, bool, error) {
	targets, err := queryAddonTargets(ctx, a.addons.db, "WHERE install_id=? AND machine_id=?", installID, machine)
	if err != nil || len(targets) == 0 {
		return addonTarget{}, false, err
	}
	return targets[0], true, nil
}

func targetMachinesTx(ctx context.Context, tx *sql.Tx, installID string) ([]string, error) {
	targets, err := queryAddonTargets(ctx, tx, "WHERE install_id=? ORDER BY machine_id FOR UPDATE", installID)
	machines := make([]string, len(targets))
	for i, t := range targets {
		machines[i] = t.MachineID
	}
	return machines, err
}

func saveAddonTarget(ctx context.Context, tx mcpSQLWriter, t addonTarget) error {
	t.UpdatedAtMS = mcpNow()
	_, err := tx.ExecContext(ctx, "INSERT INTO addon_install_targets ("+addonTargetColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE state=VALUES(state), code=VALUES(code), version=VALUES(version),
		manifest_sha256=VALUES(manifest_sha256), prepare_id=VALUES(prepare_id), prepare_started_at_ms=VALUES(prepare_started_at_ms),
		pending_version=VALUES(pending_version), package_sha256=VALUES(package_sha256), updated_at_ms=VALUES(updated_at_ms)`,
		t.InstallID, t.MachineID, t.State, t.Code, t.Version, t.ManifestSHA256, t.PrepareID,
		t.PrepareStartedMS, t.PendingVersion, t.PackageSHA256, t.UpdatedAtMS)
	return err
}

func newAddonTarget(install addonInstall, machine string) addonTarget {
	return addonTarget{InstallID: install.ID, MachineID: machine, State: "waiting",
		Version: install.Version, ManifestSHA256: install.ManifestSHA256}
}

func (t *addonTarget) clearPrepare() {
	t.PrepareID, t.PrepareStartedMS = sql.NullString{}, sql.NullInt64{}
}

// recomputeAddonInstallState is the only place that sums targets up into the
// installation's state and keeps a primary computer among them.
func recomputeAddonInstallState(install *addonInstall, targets []addonTarget) {
	primary := -1
	for i, t := range targets {
		switch {
		case t.MachineID == install.RunMachineID.String:
			primary = i
		}
	}
	if primary < 0 {
		for i, t := range targets {
			if primary < 0 || t.State == "active" && targets[primary].State != "active" {
				primary = i
			}
		}
		install.RunMachineID = sql.NullString{}
		if primary >= 0 {
			install.RunMachineID = mcpNullableString(targets[primary].MachineID)
		}
	}
	if install.State == "disabled" || install.State == "revoked" {
		return
	}
	if len(targets) == 0 && addonLocalMachine(install.Origin) != "" {
		// The folder went with its computer: no other one can take it over.
		install.State, install.Code = "failed", mcpNullableString("plugin_run_location_not_allowed")
		install.PendingVersion = sql.NullString{}
		return
	}
	has := func(state string) bool {
		return slices.ContainsFunc(targets, func(t addonTarget) bool { return t.State == state })
	}
	switch {
	case has("active"):
		if install.State != "active" { // an ended update keeps its code
			install.State, install.Code = "active", sql.NullString{}
		}
	case has("installing"):
		install.State, install.Code = "installing", sql.NullString{}
	case len(targets) == 0 || has("waiting"):
		install.State, install.Code = "installing", mcpNullableString(addonWaitingMachine)
	default:
		install.State = "failed"
		install.Code = sql.NullString{}
		if primary >= 0 {
			install.Code = targets[primary].Code
		}
	}
}

// changeAddonTargetsTx applies change to a locked installation and its targets
// and writes what they now add up to. It reports whether the installation
// itself changed.
func changeAddonTargetsTx(ctx context.Context, tx *sql.Tx, installID string,
	change func(install *addonInstall, targets []addonTarget) error) (addonInstall, bool, error) {
	install, err := scanAddonInstall(tx.QueryRowContext(ctx,
		"SELECT "+addonInstallColumns+" FROM addon_installs WHERE id=? FOR UPDATE", installID))
	if err != nil {
		return install, false, err
	}
	targets, err := queryAddonTargets(ctx, tx, "WHERE install_id=? ORDER BY machine_id FOR UPDATE", installID)
	if err != nil {
		return install, false, err
	}
	before := install
	if change != nil {
		if err := change(&install, targets); err != nil {
			return install, false, err
		}
		if targets, err = queryAddonTargets(ctx, tx, "WHERE install_id=? ORDER BY machine_id", installID); err != nil {
			return install, false, err
		}
	}
	recomputeAddonInstallState(&install, targets)
	if !install.PendingVersion.Valid {
		install.PendingSinceMS, install.PendingCandidateJSON = sql.NullInt64{}, nil
	}
	changed := before.State != install.State || before.Code != install.Code || before.RunMachineID != install.RunMachineID ||
		before.PendingVersion != install.PendingVersion || before.PrepareID != install.PrepareID ||
		!bytes.Equal(before.PendingCandidateJSON, install.PendingCandidateJSON)
	if !changed {
		return install, false, nil
	}
	install.UpdatedAtMS = max(mcpNow(), before.UpdatedAtMS+1)
	_, err = tx.ExecContext(ctx, `UPDATE addon_installs SET state=?, code=?, run_machine_id=?, pending_version=?,
		pending_since_ms=?, pending_candidate_json=?, prepare_id=?, updated_at_ms=? WHERE id=?`,
		install.State, install.Code, install.RunMachineID, install.PendingVersion, install.PendingSinceMS,
		nullableJSON(install.PendingCandidateJSON), install.PrepareID, install.UpdatedAtMS, install.ID)
	return install, true, err
}

func (a *App) changeAddonTargets(ctx context.Context, installID string,
	change func(tx *sql.Tx, install *addonInstall, targets []addonTarget) error) (addonInstall, error) {
	tx, err := a.addons.db.BeginTx(ctx, nil)
	if err != nil {
		return addonInstall{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var apply func(*addonInstall, []addonTarget) error
	if change != nil {
		apply = func(install *addonInstall, targets []addonTarget) error { return change(tx, install, targets) }
	}
	install, changed, err := changeAddonTargetsTx(ctx, tx, installID, apply)
	if err != nil {
		return install, err
	}
	if err := tx.Commit(); err != nil {
		return install, err
	}
	if changed {
		a.notifyMCPChanged(ctx, []string{install.InstalledBy})
	}
	return install, nil
}

// lockAddonInstall serializes what this relay concludes from the reports of
// several computers about one installation.
func (a *App) lockAddonInstall(id string) func() {
	lock, _ := a.addons.installLocks.LoadOrStore(id, &sync.Mutex{})
	lock.Lock()
	return lock.Unlock
}

// addonStoredCandidate is what an update keeps until it ends, so it can go on
// after a restart. View bodies and the icon are stored by content.
type addonStoredCandidate struct {
	Release  addon.Release   `json:"release"`
	Origin   string          `json:"origin"`
	Manifest *addon.Manifest `json:"manifest"`
	Skill    string          `json:"skill,omitempty"`
	Views    []appViewRecord `json:"views,omitempty"`
}

func encodeAddonCandidate(candidate addonCandidate) ([]byte, error) {
	return json.Marshal(addonStoredCandidate{Release: candidate.Release, Origin: candidate.Origin,
		Manifest: candidate.Manifest, Skill: candidate.Skill, Views: candidate.Views})
}

func (install addonInstall) pendingCandidate() (addonCandidate, bool) {
	var stored addonStoredCandidate
	if !install.PendingVersion.Valid || json.Unmarshal(install.PendingCandidateJSON, &stored) != nil ||
		stored.Manifest == nil || stored.Manifest.Version != install.PendingVersion.String {
		return addonCandidate{}, false
	}
	return addonCandidate{Release: stored.Release, Origin: stored.Origin, Manifest: stored.Manifest,
		Skill: stored.Skill, Views: stored.Views}, true
}

func (a *App) addonOnlineHost(machine string) (*wsConn, bool) {
	if a.hub == nil || machine == "" {
		return nil, false
	}
	conn, online := a.hub.DaemonConn(machine)
	return conn, online && conn.addonHost != nil
}

// dispatchAddonTargets sends a preparation to each picked computer that can
// take one; the others wait. During an update only computers that are online
// move.
func (a *App) dispatchAddonTargets(ctx context.Context, installID string, pick func(addonTarget) bool) {
	var sends []addonTarget
	install, err := a.changeAddonTargets(ctx, installID, func(tx *sql.Tx, install *addonInstall, targets []addonTarget) error {
		install.PrepareID = sql.NullString{} // computers answer through their own targets
		updating := install.PendingVersion.Valid
		off := install.State == "disabled"
		// A disabled plugin still takes an update and stays disabled.
		if off && !updating || install.State == "revoked" {
			return nil
		}
		for _, t := range targets {
			if pick != nil && !pick(t) {
				continue
			}
			// A change of computers leaves the healthy ones alone.
			if pick == nil && !updating && t.State == "active" && t.Version == install.Version {
				continue
			}
			conn, ready := a.addonOnlineHost(t.MachineID)
			switch {
			case !ready && updating:
				continue
			case !ready:
				t.State, t.Code, t.PendingVersion = "waiting", sql.NullString{}, sql.NullString{}
				t.clearPrepare()
				if conn != nil {
					t.Code = mcpNullableString(addonMachineOutdated)
				}
			default:
				// A repeated dispatch of the same preparation keeps its id and clock.
				if !t.PrepareID.Valid || t.PendingVersion != install.PendingVersion {
					t.PrepareID = mcpNullableString(newOpsID(time.Now())[3:])
					t.PrepareStartedMS = sql.NullInt64{Int64: mcpNow(), Valid: true}
				}
				t.Code, t.PendingVersion = sql.NullString{}, install.PendingVersion
				if !off && (!updating || t.State != "active") {
					t.State = "installing"
				}
				sends = append(sends, t)
			}
			if err := saveAddonTarget(ctx, tx, t); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			a.log.Warn("unable to prepare a plugin on its computers", zap.String("install", installID), zap.Error(err))
		}
		return
	}
	for _, t := range sends {
		next := install
		if t.PendingVersion.Valid {
			candidate, ok := install.pendingCandidate()
			if !ok {
				a.failAddonTarget(ctx, installID, t.MachineID, t.PrepareID.String, "prepare_timeout", 0)
				continue
			}
			next = addonUpgradeInstall(install, candidate)
		}
		next.RunMachineID, next.PrepareID = mcpNullableString(t.MachineID), t.PrepareID
		if err := a.sendMachineAddonPrepare(next); err != nil {
			a.failAddonTarget(ctx, installID, t.MachineID, t.PrepareID.String, opsFailureCode(err), 0)
		}
	}
}

// failAddonTarget records one computer's failed preparation. Before an update
// has taken over, the computer keeps what it ran.
func (a *App) failAddonTarget(ctx context.Context, installID, machine, prepareID, code string, retryAfterSec int) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var failed addonTarget
	var candidate *addonInstall
	install, err := a.changeAddonTargets(ctx, installID, func(tx *sql.Tx, install *addonInstall, targets []addonTarget) error {
		i := slices.IndexFunc(targets, func(t addonTarget) bool { return t.MachineID == machine && t.PrepareID.String == prepareID })
		if i < 0 {
			return nil
		}
		t := targets[i]
		t.clearPrepare()
		switch {
		case t.PendingVersion.Valid && t.PendingVersion == install.PendingVersion:
			if value, ok := install.pendingCandidate(); ok {
				next := addonUpgradeInstall(*install, value)
				candidate = &next
			}
			if code == "prepare_timeout" {
				code = "upgrade_timeout"
			}
			t.PendingVersion, t.Code = sql.NullString{}, mcpNullableString(code)
			if t.State != "active" && t.State != "disabled" {
				t.State = "failed"
			}
			if !slices.ContainsFunc(targets, func(other addonTarget) bool {
				return other.MachineID != machine && other.PrepareID.Valid && other.PendingVersion == install.PendingVersion
			}) {
				install.PendingVersion, install.Code = sql.NullString{}, mcpNullableString(code)
			}
		case code == "machine_offline":
			t.State, t.Code, t.PendingVersion = "waiting", sql.NullString{}, sql.NullString{}
		case code == addonMachineOutdated:
			t.State, t.Code, t.PendingVersion = "waiting", mcpNullableString(code), sql.NullString{}
		default:
			t.State, t.Code, t.PendingVersion = "failed", mcpNullableString(code), sql.NullString{}
		}
		failed = t
		return saveAddonTarget(ctx, tx, t)
	})
	if err != nil {
		a.log.Warn("unable to record plugin preparation failure", zap.String("install", installID), zap.Error(err))
		return
	}
	if failed.State == "failed" && addonAutoRetry(code) {
		a.addons.noteRetryFailure(installID+"/"+machine, retryAfterSec, time.Now())
	}
	if candidate != nil {
		if sha := installPackageSHA(*candidate, a.addonPlatformOf(machine)); sha != "" && sha != failed.PackageSHA256.String {
			a.stopAddonOn(machine, wire.AddonStop{InstallID: installID, Version: candidate.Version, PackageSha256: sha})
		}
	}
	if install.State == "failed" {
		if service, err := a.addonService(ctx, installID); err == nil {
			a.settleAddonConnectCards(ctx, install, service)
		}
	}
}

func (a *App) addonPlatformOf(machine string) string {
	if conn, ready := a.addonOnlineHost(machine); ready {
		return conn.addonHost.Platform
	}
	return ""
}

func (a *App) stopAddonOn(machine string, stop wire.AddonStop) {
	conn, ready := a.addonOnlineHost(machine)
	if !ready {
		return
	}
	if frame, err := wire.NewFrame(wire.TypeAddonStop, stop); err == nil {
		a.hub.sendToDaemonConn(conn, frame)
	}
}

// activateAddonTarget refuses a report whose computer was taken off the list, or
// whose preparation ended, while it was being read.
func activateAddonTarget(ctx context.Context, tx *sql.Tx, install addonInstall, machine, platform, prepareID string) error {
	targets, err := queryAddonTargets(ctx, tx, "WHERE install_id=? AND machine_id=? FOR UPDATE", install.ID, machine)
	if err != nil {
		return err
	}
	if len(targets) == 0 || targets[0].PrepareID.String != prepareID {
		return errAddonInstallChanged
	}
	t := targets[0]
	t.State, t.Code, t.PendingVersion = "active", sql.NullString{}, sql.NullString{}
	if install.State == "disabled" {
		t.State = "disabled"
	}
	t.Version, t.ManifestSHA256 = install.Version, install.ManifestSHA256
	t.PackageSHA256 = mcpNullableString(installPackageSHA(install, platform))
	t.clearPrepare()
	return saveAddonTarget(ctx, tx, t)
}

// sameAddonCatalog compares what two computers report for one version.
func sameAddonCatalog(prior, next []mcpCatalogTool) bool {
	normalized := func(tools []mcpCatalogTool) string {
		rows := make([][4]any, 0, len(tools))
		for _, tool := range tools {
			var schema any
			_ = json.Unmarshal(tool.InputSchema, &schema) // re-encoding sorts keys
			rows = append(rows, [4]any{tool.Name, tool.Description, schema, tool.Risk})
		}
		slices.SortFunc(rows, func(x, y [4]any) int { return strings.Compare(x[0].(string), y[0].(string)) })
		raw, _ := json.Marshal(rows)
		return string(raw)
	}
	return normalized(prior) == normalized(next)
}

// addonTargetReady settles one computer's report. The first computer of an
// installation or of an update activates it; the others must list the same
// tools.
func (a *App) addonTargetReady(ctx context.Context, conn *wsConn, machine string, ready wire.AddonReady) {
	defer a.lockAddonInstall(ready.InstallID)()
	a.settleAddonTarget(ctx, conn, machine, ready, false)
}

func (a *App) settleAddonTarget(ctx context.Context, conn *wsConn, machine string, ready wire.AddonReady, follow bool) {
	install, err := a.addons.getInstall(ctx, ready.InstallID)
	if err != nil {
		return
	}
	target, found, err := a.addonTargetOn(ctx, ready.InstallID, machine)
	if err != nil || !found || target.PrepareID.String != ready.PrepareID || install.State == "revoked" {
		return
	}
	updating := target.PendingVersion.Valid && target.PendingVersion == install.PendingVersion
	off := install.State == "disabled"
	// A disabled plugin only answers for an update and for what follows one.
	if off && !updating && !target.PendingVersion.Valid {
		return
	}
	next, candidate := install, addonCandidate{}
	if updating {
		var ok bool
		if candidate, ok = install.pendingCandidate(); !ok {
			return
		}
		next = addonUpgradeInstall(install, candidate)
	}
	platform := conn.addonHost.Platform
	if ready.Version != next.Version {
		a.stopAddonOn(machine, wire.AddonStop{InstallID: install.ID, Version: ready.Version, PackageSha256: ready.PackageSha256})
		return
	}
	if !a.addonReportMatches(install, ready.Version, installPackageSHA(next, platform), ready.PackageSha256) {
		return
	}
	service, err := a.addonService(ctx, install.ID)
	if err != nil || !a.hub.isCurrentDaemon(machine, conn) {
		return
	}
	manifest, err := next.manifest()
	fail := func(code string) {
		a.failAddonTarget(ctx, install.ID, machine, ready.PrepareID, code, 0)
	}
	if err != nil {
		fail("plugin_package_mismatch")
		return
	}
	activate := func(tx *sql.Tx, current addonInstall) error {
		return activateAddonTarget(ctx, tx, current, machine, platform, ready.PrepareID)
	}
	// Judged again on the locked row: another computer may have taken over, or
	// the person may have changed where the plugin runs.
	stillWanted := func(current addonInstall, next *addonInstall) error {
		switch {
		case current.RunKind != "machine" || current.State == "revoked" || (current.State == "disabled") != off:
			return errAddonInstallChanged
		case updating && current.PendingVersion.Valid && current.PendingVersion.String == next.Version:
		case current.Version == next.Version && !current.PendingVersion.Valid && (updating || current.State == "active"):
			return errAddonInstallFlipped
		case !updating && current.Version == next.Version:
		default:
			return errAddonInstallChanged
		}
		next.RunMachineID, next.RunAllMachines = current.RunMachineID, current.RunAllMachines
		return nil
	}
	switch {
	case updating:
		a.finishAddonUpgradeWith(ctx, install, service, candidate, ready.Tools, &addonFinishHooks{fail: fail, merge: stillWanted,
			commit: func(tx *sql.Tx, current addonInstall) error {
				if err := activate(tx, current); err != nil {
					return err
				}
				// The other computers catch up with the version that took over.
				_, err := tx.ExecContext(ctx, `UPDATE addon_install_targets SET pending_version=?, code=NULL,
					state=IF(state='disabled',state,IF(prepare_id IS NULL,'waiting','installing')) WHERE install_id=? AND machine_id<>?`,
					current.Version, current.ID, machine)
				return err
			}})
	case service.State == "disabled" && !off:
		a.finishAddonPrepareWith(ctx, install, service, manifest, ready.Tools,
			&addonFinishHooks{fail: fail, commit: activate, merge: stillWanted})
	default:
		catalog, err := a.collectAddonTools(ctx, next, service, manifest, ready.Tools)
		if err != nil {
			fail(opsFailureCode(err))
			return
		}
		prior, err := a.mcp.store.listTools(ctx, service.ID)
		if err != nil {
			fail(opsFailureCode(err))
			return
		}
		if !sameAddonCatalog(prior, catalog.tools) {
			fail("plugin_package_mismatch")
			return
		}
		if _, err := a.changeAddonTargets(ctx, install.ID, func(tx *sql.Tx, current *addonInstall, _ []addonTarget) error {
			if current.RunKind != "machine" || current.State == "revoked" || current.Version != ready.Version {
				return errAddonInstallChanged
			}
			return activate(tx, *current)
		}); errors.Is(err, errAddonInstallChanged) {
			return
		} else if err != nil {
			a.log.Warn("unable to commit plugin preparation", zap.String("install", install.ID), zap.Error(err))
			return
		}
	}
	current, found, err := a.addonTargetOn(ctx, install.ID, machine)
	if err != nil || !found {
		return
	}
	if current.PrepareID.String == ready.PrepareID {
		// Another computer took the version over first: answer again as one that follows.
		if row, err := a.addons.getInstall(ctx, install.ID); err == nil && !follow &&
			row.Version == ready.Version && !row.PendingVersion.Valid && (updating || install.State != row.State) {
			a.settleAddonTarget(ctx, conn, machine, ready, true)
		}
		return
	}
	if off {
		a.stopAddonOn(machine, wire.AddonStop{InstallID: install.ID})
	}
	if current.State != "active" && current.State != "disabled" {
		return
	}
	a.addons.clearRetry(install.ID + "/" + machine)
	if target.PackageSHA256.Valid && target.PackageSHA256 != current.PackageSHA256 {
		a.addonInvokes.waitForPackage(a.backgroundParent(), install.ID, target.Version, target.PackageSHA256.String)
		a.stopAddonOn(machine, wire.AddonStop{InstallID: install.ID, Version: target.Version, PackageSha256: target.PackageSHA256.String})
	}
}

// eligibleAddonMachines lists the computers that can take a call now, the
// primary one first.
func (a *App) eligibleAddonMachines(ctx context.Context, install addonInstall, needFile bool) ([]string, error) {
	targets, err := a.addonTargets(ctx, install.ID)
	if err != nil {
		return nil, err
	}
	var machines []string
	for _, t := range targets {
		conn, ready := a.addonOnlineHost(t.MachineID)
		if t.State != "active" || t.Version != install.Version || !ready || needFile && !conn.addonFileCap {
			continue
		}
		if t.MachineID == install.RunMachineID.String {
			machines = slices.Insert(machines, 0, t.MachineID)
		} else {
			machines = append(machines, t.MachineID)
		}
	}
	return machines, nil
}

// resolveAddonTarget picks the computer one call goes to. A file of a
// conversation is only ever handled on the computer that has it (want).
func (a *App) resolveAddonTarget(ctx context.Context, install addonInstall, want string, needFile bool) (string, error) {
	machines, err := a.eligibleAddonMachines(ctx, install, false)
	if err != nil {
		return "", addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	if want != "" {
		if _, found, _ := a.addonTargetOn(ctx, install.ID, want); found && a.hub != nil {
			if conn, online := a.hub.DaemonConn(want); online && (conn.addonHost == nil || needFile && !conn.addonFileCap) {
				return "", addonProblem{Code: "host_outdated"}
			}
		}
		if !slices.Contains(machines, want) {
			return "", addonProblem{Code: "handler_not_installed"}
		}
		return want, nil
	}
	if needFile {
		machines, err = a.eligibleAddonMachines(ctx, install, true)
		if err != nil {
			return "", addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
		}
	}
	if len(machines) == 0 {
		return "", mcpError{code: "mcp_machine_unavailable", machineState: "offline",
			machineName: a.machineDisplayName(install.RunMachineID.String)}
	}
	return machines[0], nil
}

// addonRunsOn reports that machine is one of the installation's computers with
// the current version.
func (a *App) addonRunsOn(ctx context.Context, install addonInstall, machine string) bool {
	if !install.multiTarget() {
		return install.RunKind == "machine" && install.RunMachineID.String == machine
	}
	t, found, err := a.addonTargetOn(ctx, install.ID, machine)
	return err == nil && found && t.State == "active" && t.Version == install.Version
}

// addonAnyMachineReady reports that some computer can take a call now.
func (a *App) addonAnyMachineReady(ctx context.Context, install addonInstall) bool {
	if !install.multiTarget() {
		return a.addonMachineReady(install.RunMachineID.String)
	}
	machines, err := a.eligibleAddonMachines(ctx, install, false)
	return err == nil && len(machines) > 0
}

// ownedMachines are the computers the account itself owns, not shared ones.
func (a *App) ownedMachines(owner string) []string {
	var machines []string
	for _, m := range a.registry.List() {
		if got, found, err := lookupMachineOwner(a.authn, m.ID); err == nil && found && got == owner {
			machines = append(machines, m.ID)
		}
	}
	slices.Sort(machines)
	return machines
}

// addonRunMachines turns a requested run location into the computers it names.
func (a *App) addonRunMachines(actor string, runOn wire.PluginRunOn, manifest *addon.Manifest, source wire.PluginSource,
	scope wire.MCPSource, origin string) ([]string, error) {
	refused := addonProblem{Code: "plugin_run_location_not_allowed", Field: "runOn"}
	multi, folder := addonMultiCapable(manifest), addonLocalMachine(origin)
	var machines []string
	if runOn.AllMachines {
		if !multi || scope != "user" || source != "official" || folder != "" {
			return nil, refused
		}
		machines = a.ownedMachines(actor)
	} else {
		for _, id := range append([]string{runOn.MachineID}, runOn.MachineIDs...) {
			if id != "" && !slices.Contains(machines, id) {
				machines = append(machines, id)
			}
		}
	}
	if len(machines) == 0 || !multi && len(machines) > 1 ||
		folder != "" && (len(machines) != 1 || machines[0] != folder) {
		return nil, refused
	}
	for _, id := range machines {
		if err := a.authorizeAddonRunOn(actor, wire.PluginRunOn{Kind: "machine", MachineID: id}); err != nil {
			return nil, err
		}
	}
	// An online computer makes the best primary one.
	slices.SortStableFunc(machines, func(x, y string) int {
		_, onX := a.addonOnlineHost(x)
		_, onY := a.addonOnlineHost(y)
		switch {
		case onX == onY:
			return 0
		case onX:
			return -1
		default:
			return 1
		}
	})
	return machines, nil
}

// setAddonTargetsState switches a file handler on or off and changes which
// computers it runs on.
func (a *App) setAddonTargetsState(ctx context.Context, actor string, install addonInstall, service mcpService,
	manifest *addon.Manifest, state string, runOn *wire.PluginRunOn) (wire.PluginView, error) {
	var none wire.PluginView
	prior := install
	existing, err := a.addonTargets(ctx, install.ID)
	if err != nil {
		return none, err
	}
	fromCloud := install.RunKind != "machine"
	var desired []string
	if runOn != nil {
		if state != "active" || runOn.Kind != "machine" {
			return none, addonProblem{Code: "plugin_run_location_not_allowed"}
		}
		desired, err = a.addonRunMachines(actor, *runOn, manifest, install.Source, install.Scope, install.Origin)
		if err != nil {
			return none, err
		}
		install.RunKind, install.RunAllMachines = "machine", runOn.AllMachines
		if !slices.Contains(desired, install.RunMachineID.String) {
			install.RunMachineID = mcpNullableString(desired[0])
		}
	} else {
		for _, t := range existing {
			desired = append(desired, t.MachineID)
		}
		if install.RunAllMachines && state == "active" {
			for _, id := range a.ownedMachines(install.InstalledBy) {
				if !slices.Contains(desired, id) {
					desired = append(desired, id)
				}
			}
		}
	}
	switch state {
	case "active":
		switch {
		case fromCloud || install.State == "disabled":
			install.State = "installing"
			install.PendingVersion = sql.NullString{}
		case addonPermanent(install.Code.String) && (install.State == "failed" || install.State == "broken"):
			return none, addonProblem{Code: install.Code.String}
		}
	case "disabled":
		if install.State != "active" && install.State != "disabled" && install.Code.String != addonWaitingMachine {
			return none, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
		}
		install.State, install.Code = "disabled", sql.NullString{}
		install.PendingVersion = sql.NullString{}
	default:
		return none, addonProblem{Code: "mcp_input_invalid", Field: "state"}
	}
	var targets []addonTarget
	var removed []string
	for _, t := range existing {
		if !slices.Contains(desired, t.MachineID) {
			removed = append(removed, t.MachineID)
			continue
		}
		if state == "disabled" {
			t.State, t.Code, t.PendingVersion = "disabled", sql.NullString{}, sql.NullString{}
			t.clearPrepare()
		} else if t.State == "disabled" || t.State == "failed" || t.State == "broken" {
			t.State, t.Code = "waiting", sql.NullString{}
		}
		targets = append(targets, t)
	}
	for _, id := range desired {
		if !slices.ContainsFunc(existing, func(t addonTarget) bool { return t.MachineID == id }) {
			targets = append(targets, newAddonTarget(install, id))
		}
	}
	install.PrepareID = sql.NullString{}
	if state == "active" {
		install.Code = sql.NullString{}
	}
	recomputeAddonInstallState(&install, targets)
	previous := install.UpdatedAtMS
	install.UpdatedAtMS = max(mcpNow(), previous+1)
	var withdrawn []opsCall
	if err := a.addons.updateInstall(ctx, install, previous, func(tx *sql.Tx) error {
		for _, id := range removed {
			if _, err := tx.ExecContext(ctx, "DELETE FROM addon_install_targets WHERE install_id=? AND machine_id=?", install.ID, id); err != nil {
				return err
			}
		}
		for _, t := range targets {
			if err := saveAddonTarget(ctx, tx, t); err != nil {
				return err
			}
		}
		linked := "disabled"
		if install.State == "active" {
			linked = "enabled"
		}
		if state == "disabled" || fromCloud || prior.State == "disabled" {
			if err := setAddonLinkedState(ctx, tx, service.ID, install.ID, linked); err != nil {
				return err
			}
		}
		if state != "disabled" {
			return nil
		}
		var err error
		withdrawn, err = withdrawAppOpsCallsTx(ctx, tx, install.ID, "", actor, "web")
		return err
	}); err != nil {
		return none, err
	}
	a.postWithdrawnOpsCalls(ctx, withdrawn)
	for _, id := range removed {
		a.addons.clearRetry(install.ID + "/" + id)
		a.stopAddonOn(id, wire.AddonStop{InstallID: install.ID, Remove: true})
	}
	if fromCloud {
		a.stopAddon(prior, "", true)
	}
	if state == "disabled" {
		a.addons.clearRetry(install.ID)
		for _, t := range targets {
			a.stopAddonOn(t.MachineID, wire.AddonStop{InstallID: install.ID})
		}
		a.mcp.upstream.dropService(service.ID)
		a.notifyMCPChanged(ctx, []string{install.InstalledBy})
	} else {
		a.notifyMCPChanged(ctx, []string{install.InstalledBy})
		go a.prepareAddon(a.backgroundParent(), install, service, manifest)
	}
	return a.addonView(ctx, actor, install, service, manifest), nil
}

// ensureAllMachineTargets adds a computer that just reported to every
// installation meant for all of its owner's computers.
func (a *App) ensureAllMachineTargets(ctx context.Context, machine string) {
	owner, found, err := lookupMachineOwner(a.authn, machine)
	if err != nil || !found {
		return
	}
	rows, err := a.addons.db.QueryContext(ctx, "SELECT "+addonInstallColumns+` FROM addon_installs
		WHERE scope='user' AND scope_id=? AND run_all_machines=1 AND run_kind='machine' AND state NOT IN ('disabled','revoked')
		ORDER BY id`, owner)
	installs, err := mcpRows(rows, err, scanAddonInstall)
	if err != nil {
		a.log.Warn("unable to list plugins for all computers", zap.Error(err))
		return
	}
	for _, install := range installs {
		if !install.multiTarget() {
			continue
		}
		if _, err := a.changeAddonTargets(ctx, install.ID, func(tx *sql.Tx, current *addonInstall, targets []addonTarget) error {
			if !current.RunAllMachines || current.State == "disabled" || current.State == "revoked" ||
				slices.ContainsFunc(targets, func(t addonTarget) bool { return t.MachineID == machine }) {
				return nil
			}
			return saveAddonTarget(ctx, tx, newAddonTarget(*current, machine))
		}); err != nil {
			a.log.Warn("unable to add a computer to a plugin", zap.String("install", install.ID), zap.Error(err))
		}
	}
}

// reconcileAddonTarget applies the reconnect table to one computer's target.
// versions is what that computer holds, by version and package.
func (a *App) reconcileAddonTarget(ctx context.Context, holder addonHolder, install addonInstall, target addonTarget,
	versions map[string]map[string]bool) {
	off := install.State == "disabled" || install.State == "revoked" || target.State == "disabled" || target.State == "revoked"
	permanent := target.State == "failed" && addonPermanent(target.Code.String)
	if off || permanent {
		if len(versions) > 0 {
			holder.stop(wire.AddonStop{InstallID: install.ID})
		}
		return
	}
	current := installPackageSHA(install, holder.platform)
	pending := ""
	if candidate, ok := install.pendingCandidate(); ok {
		pending = addonPackageSHA(candidate.Release.Artifacts, holder.platform)
	}
	for version, packages := range versions {
		for pkg := range packages {
			keep := version == install.Version && (pkg == "" || pkg == current || pkg == pending) ||
				install.PendingVersion.Valid && version == install.PendingVersion.String ||
				version == target.Version && pkg == target.PackageSHA256.String
			if !keep {
				holder.stop(wire.AddonStop{InstallID: install.ID, Version: version, PackageSha256: pkg})
			}
		}
	}
	// A computer that reports no package digest still holds the version.
	held := versions[install.Version][""] || versions[install.Version][current]
	if target.State == "active" && held && target.Version == install.Version && !install.PendingVersion.Valid {
		return
	}
	a.addons.clearRetry(install.ID + "/" + target.MachineID)
	a.dispatchAddonTargets(ctx, install.ID, func(t addonTarget) bool { return t.MachineID == target.MachineID })
}

// sweepAddonTargets ends preparations a computer never answered and retries
// failed computers whose backoff is due.
func (a *App) sweepAddonTargets(ctx context.Context, now time.Time) {
	// Only the listing spans accounts; what follows settles one installation.
	stale, err := queryAddonTargets(dbpolicy.WithCrossCut(ctx, "addon_targets.go", dbpolicy.CrossRead), a.addons.db, `WHERE prepare_id IS NOT NULL AND prepare_started_at_ms<=?
		ORDER BY prepare_started_at_ms LIMIT 100`, now.Add(-addonTargetTimeout).UnixMilli())
	if err != nil {
		a.log.Warn("unable to check pending plugin preparations", zap.Error(err))
		return
	}
	for _, t := range stale {
		a.failAddonTarget(ctx, t.InstallID, t.MachineID, t.PrepareID.String, "prepare_timeout", 0)
		// Only a first preparation leaves nothing worth keeping; an update that
		// timed out stops its candidate alone.
		if !t.PendingVersion.Valid && t.State != "active" {
			a.stopAddonOn(t.MachineID, wire.AddonStop{InstallID: t.InstallID, Version: t.Version})
		}
	}
}

func (a *App) retryAddonTargets(ctx context.Context, now time.Time) {
	failed, err := queryAddonTargets(dbpolicy.WithCrossCut(ctx, "addon_targets.go", dbpolicy.CrossRead), a.addons.db, "WHERE state='failed' ORDER BY updated_at_ms LIMIT 100")
	if err != nil {
		a.log.Warn("unable to list recoverable plugins", zap.Error(err))
		return
	}
	for _, t := range failed {
		if next, scheduled := a.addons.retryAt(t.InstallID + "/" + t.MachineID); scheduled && now.Before(next) {
			continue
		}
		if _, ready := a.addonOnlineHost(t.MachineID); !ready || !addonAutoRetry(t.Code.String) {
			continue
		}
		a.dispatchAddonTargets(ctx, t.InstallID, func(other addonTarget) bool { return other.MachineID == t.MachineID })
	}
}

// removeAddonTargetsForMachineTx drops a removed computer from every
// installation. An installation left without one waits; one meant for all
// computers takes the next that reports.
func removeAddonTargetsForMachineTx(ctx context.Context, tx *sql.Tx, machine string) error {
	ctx = dbpolicy.WithCrossCut(ctx, "addon_targets.go", dbpolicy.CrossMerge)
	rows, err := tx.QueryContext(ctx, "SELECT install_id FROM addon_install_targets WHERE machine_id=? ORDER BY install_id", machine)
	ids, err := mcpRows(rows, err, func(row interface{ Scan(...any) error }) (string, error) {
		var id string
		return id, row.Scan(&id)
	})
	if err != nil {
		return err
	}
	for _, id := range ids {
		_, _, err := changeAddonTargetsTx(ctx, tx, id, func(install *addonInstall, _ []addonTarget) error {
			_, err := tx.ExecContext(ctx, "DELETE FROM addon_install_targets WHERE install_id=? AND machine_id=?", id, machine)
			return err
		})
		if errors.Is(err, sql.ErrNoRows) {
			_, err = tx.ExecContext(ctx, "DELETE FROM addon_install_targets WHERE install_id=?", id)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// dropRemovedMachineTargets serves the removal paths without a transaction of
// their own; startup repairs what it misses.
func (a *App) dropRemovedMachineTargets(machine string) {
	if a.addons.db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(a.backgroundParent(), 10*time.Second)
	defer cancel()
	tx, err := a.addons.db.BeginTx(ctx, nil)
	if err == nil {
		defer func() { _ = tx.Rollback() }()
		if err = removeAddonTargetsForMachineTx(ctx, tx, machine); err == nil {
			err = tx.Commit()
		}
	}
	if err != nil {
		a.log.Warn("unable to remove a computer from its plugins", zap.String("machine", machine), zap.Error(err))
	}
}

// mergeAddonTargetsTx moves a merged computer's targets to the one that stays.
// Its packages are not there, so what moves waits. A folder installed on the
// old computer stays behind with its files.
func mergeAddonTargetsTx(ctx context.Context, tx *sql.Tx, from, into string) error {
	ctx = dbpolicy.WithCrossCut(ctx, "addon_targets.go", dbpolicy.CrossMerge)
	rows, err := tx.QueryContext(ctx, `SELECT `+addonInstallColumns+` FROM addon_installs i WHERE i.run_machine_id=?
		OR EXISTS (SELECT 1 FROM addon_install_targets t WHERE t.install_id=i.id AND t.machine_id=?) ORDER BY i.id FOR UPDATE`, from, from)
	installs, err := mcpRows(rows, err, scanAddonInstall)
	if err != nil {
		return err
	}
	for _, install := range installs {
		if addonLocalMachine(install.Origin) == from {
			if _, err := tx.ExecContext(ctx, "DELETE FROM addon_install_targets WHERE install_id=? AND machine_id=?", install.ID, from); err != nil {
				return err
			}
			if install.multiTarget() {
				if _, _, err := changeAddonTargetsTx(ctx, tx, install.ID, nil); err != nil {
					return err
				}
			}
			continue
		}
		targets, err := queryAddonTargets(ctx, tx, "WHERE install_id=? ORDER BY machine_id FOR UPDATE", install.ID)
		if err != nil {
			return err
		}
		has := func(id string) bool {
			return slices.ContainsFunc(targets, func(t addonTarget) bool { return t.MachineID == id })
		}
		if i := slices.IndexFunc(targets, func(t addonTarget) bool { return t.MachineID == from }); i >= 0 {
			if _, err := tx.ExecContext(ctx, "DELETE FROM addon_install_targets WHERE install_id=? AND machine_id=?", install.ID, from); err != nil {
				return err
			}
			if !has(into) {
				t := targets[i]
				t.MachineID, t.Code, t.PackageSHA256 = into, sql.NullString{}, sql.NullString{}
				if t.State != "disabled" && t.State != "revoked" {
					t.State = "waiting"
				}
				t.clearPrepare()
				if err := saveAddonTarget(ctx, tx, t); err != nil {
					return err
				}
			}
		}
		if install.RunMachineID.String == from {
			if _, err := tx.ExecContext(ctx, `UPDATE addon_installs SET run_machine_id=?, updated_at_ms=GREATEST(updated_at_ms+1,?)
				WHERE id=?`, into, mcpNow(), install.ID); err != nil {
				return err
			}
		}
		if len(targets) > 0 {
			if _, _, err := changeAddonTargetsTx(ctx, tx, install.ID, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// dispatchWaitingTargets prepares what waits on a computer that is online now.
func (a *App) dispatchWaitingTargets(ctx context.Context, machine string) {
	if a.addons.db == nil {
		return
	}
	targets, err := queryAddonTargets(dbpolicy.WithCrossCut(ctx, "addon_targets.go", dbpolicy.CrossRead), a.addons.db, "WHERE machine_id=? AND state='waiting'", machine)
	if err != nil {
		a.log.Warn("unable to prepare waiting plugins", zap.Error(err))
		return
	}
	for _, t := range targets {
		a.dispatchAddonTargets(ctx, t.InstallID, func(other addonTarget) bool { return other.MachineID == machine })
	}
}

// startAddonTargets repairs targets once per process, before requests are
// served; a failed repair is tried again by the next caller.
func (a *App) startAddonTargets(ctx context.Context) {
	if a.addons.db == nil || a.addons.targetsStarted.Load() {
		return
	}
	a.addons.targetsMu.Lock()
	defer a.addons.targetsMu.Unlock()
	if a.addons.targetsStarted.Load() {
		return
	}
	if err := a.reconcileAddonTargetsOnStartup(ctx); err != nil {
		a.log.Warn("unable to reconcile plugin computers", zap.Error(err))
		return
	}
	a.addons.targetsStarted.Store(true)
}

// reconcileAddonTargetsOnStartup also restores targets after a rollback to a
// version that did not keep them.
func (a *App) reconcileAddonTargetsOnStartup(ctx context.Context) error {
	ctx = dbpolicy.WithCrossCut(ctx, "addon_targets.go", dbpolicy.CrossMerge)
	for _, query := range []string{
		"DELETE FROM addon_install_targets WHERE install_id NOT IN (SELECT id FROM addon_installs)",
		"DELETE FROM addon_file_handler_prefs WHERE install_id NOT IN (SELECT id FROM addon_installs)",
	} {
		if _, err := a.addons.db.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	all, err := queryAddonTargets(ctx, a.addons.db, "ORDER BY machine_id")
	if err != nil {
		return err
	}
	gone := make(map[string]bool)
	for _, t := range all {
		if _, known := gone[t.MachineID]; known {
			continue
		}
		_, registered := a.registry.Get(t.MachineID)
		_, owned, err := lookupMachineOwner(a.authn, t.MachineID)
		gone[t.MachineID] = !registered && !owned && err == nil
		if gone[t.MachineID] {
			a.dropRemovedMachineTargets(t.MachineID)
		}
	}
	rows, err := a.addons.db.QueryContext(ctx, "SELECT "+addonInstallColumns+` FROM addon_installs WHERE run_kind='machine' ORDER BY id`)
	installs, err := mcpRows(rows, err, scanAddonInstall)
	if err != nil {
		return err
	}
	for _, install := range installs {
		// A folder's files stay on its computer; nothing is rebuilt for it.
		if !install.multiTarget() || addonLocalMachine(install.Origin) != "" {
			continue
		}
		if _, err := a.changeAddonTargets(ctx, install.ID, func(tx *sql.Tx, current *addonInstall, targets []addonTarget) error {
			machine := current.RunMachineID.String
			if len(targets) > 0 || machine == "" {
				return nil
			}
			t := newAddonTarget(*current, machine)
			_, online := a.addonOnlineHost(machine)
			switch current.State {
			case "disabled", "revoked":
				t.State = current.State
			case "failed", "broken":
				t.State, t.Code = "failed", current.Code
			case "active":
				if online {
					t.State, t.PackageSHA256 = "active", mcpNullableString(installPackageSHA(*current, a.addonPlatformOf(machine)))
				}
			}
			return saveAddonTarget(ctx, tx, t)
		}); err != nil {
			return err
		}
	}
	return nil
}
