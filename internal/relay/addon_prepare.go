package relay

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func (conn *wsConn) recordAddonHost(hello wire.Hello) {
	if wire.HasCap(hello.Caps, wire.CapAddonHost) && hello.AddonHost != nil && hello.BootID != "" {
		conn.addonHost = hello.AddonHost
		conn.addonBootID = hello.BootID
		conn.addonLocalCap = wire.HasCap(hello.Caps, wire.CapAddonLocal)
		conn.addonAppCap = wire.HasCap(hello.Caps, wire.CapAddonApp)
		conn.addonFetchCap = wire.HasCap(hello.Caps, wire.CapAddonFetch)
		conn.addonFileCap = wire.HasCap(hello.Caps, wire.CapAddonFile)
	}
}

func (a *App) ackAddonHost(conn *wsConn, ack *wire.HelloAck) {
	if a.opsEnabled() && conn.addonHost != nil {
		ack.Caps = append(ack.Caps, wire.CapAddonHost)
	}
}

func (a *App) authorizeAddonRunOn(actor string, runOn wire.PluginRunOn) error {
	switch runOn.Kind {
	case "machine":
		owner, found, err := lookupMachineOwner(a.authn, runOn.MachineID)
		if err != nil {
			return addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
		}
		if !found || owner != actor {
			return addonProblem{Code: "plugin_run_location_not_allowed"}
		}
	case "cloud":
		if a.addonRunner.Load() == nil {
			return addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
		}
	}
	return nil
}

func (a *App) sendMachineAddonPrepare(install addonInstall) error {
	conn, online := a.hub.DaemonConn(install.RunMachineID.String)
	if !online {
		return addonProblem{Code: "machine_offline"}
	}
	if conn.addonHost == nil {
		return addonProblem{Code: "machine_outdated"}
	}
	prepare, err := buildAddonPrepare(install, conn.addonHost.Platform)
	if err != nil {
		return err
	}
	frame, err := wire.NewFrame(wire.TypeAddonPrepare, prepare)
	if err != nil {
		return err
	}
	if !a.hub.sendToDaemonConn(conn, frame) {
		return addonProblem{Code: "machine_offline"}
	}
	return nil
}

func (a *App) addonPrepareFromMachine(ctx context.Context, machine string, conn *wsConn, installID, prepareID, version string) (addonInstall, bool) {
	if a.addons.db == nil || prepareID == "" || !a.hub.isCurrentDaemon(machine, conn) {
		return addonInstall{}, false
	}
	install, err := a.addons.getInstall(ctx, installID)
	if err != nil || install.RunKind != "machine" || install.RunMachineID.String != machine || install.PrepareID.String != prepareID {
		return addonInstall{}, false
	}
	return install, install.PendingVersion.Valid && install.PendingVersion.String == version ||
		!install.PendingVersion.Valid && install.State == "installing" && install.Version == version
}

// addonReportMatches checks a computer's preparation report against the
// package it was sent.
func (a *App) addonReportMatches(install addonInstall, version, expected, received string) bool {
	if expected != "" && strings.EqualFold(expected, received) {
		return true
	}
	a.log.Warn("plugin package report does not match", zap.String("install", install.ID), zap.String("version", version),
		zap.String("expected", fmt.Sprintf("%.12s", expected)), zap.String("received", fmt.Sprintf("%.12s", received)))
	return false
}

func (a *App) recordAddonPrepareReady(machine string, conn *wsConn, ready wire.AddonReady) {
	ctx, cancel := context.WithTimeout(a.backgroundParent(), time.Minute)
	defer cancel()
	if a.addons.db == nil || !a.hub.isCurrentDaemon(machine, conn) {
		return
	}
	if _, found, err := a.addonTargetOn(ctx, ready.InstallID, machine); err != nil || found {
		if found && conn.addonHost != nil {
			a.addonTargetReady(ctx, conn, machine, ready)
		}
		return
	}
	install, ok := a.addonPrepareFromMachine(ctx, machine, conn, ready.InstallID, ready.PrepareID, ready.Version)
	if !ok {
		return
	}
	service, err := a.addonService(ctx, install.ID)
	if err != nil || !a.hub.isCurrentDaemon(machine, conn) {
		return
	}
	if install.PendingVersion.Valid {
		value, ok := install.pendingCandidate()
		if !ok || !a.addonReportMatches(install, ready.Version, addonPackageSHA(value.Release.Artifacts, conn.addonHost.Platform), ready.PackageSha256) {
			return
		}
		a.finishAddonUpgrade(ctx, install, service, value, ready.Tools)
		return
	}
	if !a.addonReportMatches(install, ready.Version, installPackageSHA(install, conn.addonHost.Platform), ready.PackageSha256) {
		return
	}
	manifest, err := install.manifest()
	if err != nil {
		a.failAddonPrepare(ctx, install, ready.Version, "plugin_package_mismatch")
		return
	}
	a.finishAddonPrepare(ctx, install, service, manifest, ready.Tools)
}

func (a *App) recordAddonPrepareFailure(machine string, conn *wsConn, failed wire.AddonFailed) {
	ctx, cancel := context.WithTimeout(a.backgroundParent(), 5*time.Second)
	defer cancel()
	if a.addons.db == nil || !a.hub.isCurrentDaemon(machine, conn) {
		return
	}
	if _, found, err := a.addonTargetOn(ctx, failed.InstallID, machine); err != nil || found {
		if found && failed.PrepareID != "" {
			a.failAddonTarget(ctx, failed.InstallID, machine, failed.PrepareID, addonHostPrepareCode(failed.Code), failed.RetryAfterSec)
		}
		return
	}
	install, ok := a.addonPrepareFromMachine(ctx, machine, conn, failed.InstallID, failed.PrepareID, failed.Version)
	if !ok {
		return
	}
	expected := installPackageSHA(install, conn.addonHost.Platform)
	if install.PendingVersion.Valid {
		value, ok := install.pendingCandidate()
		if !ok {
			return
		}
		expected = addonPackageSHA(value.Release.Artifacts, conn.addonHost.Platform)
	}
	if !a.addonReportMatches(install, failed.Version, expected, failed.PackageSha256) {
		return
	}
	a.failAddonPrepareAfter(ctx, install, failed.Version, addonHostPrepareCode(failed.Code), failed.RetryAfterSec)
}

// addonHostPrepareCode keeps the preparation codes a daemon or runner can
// produce; anything else is recorded as plugin_start_failed.
func addonHostPrepareCode(code string) string {
	switch code {
	case "plugin_package_mismatch", "package_missing", "host_storage_failed", "plugin_start_failed", "host_busy":
		return code
	default:
		return "plugin_start_failed"
	}
}

func (a *App) failAddonPrepare(ctx context.Context, install addonInstall, version, code string) {
	a.failAddonPrepareAfter(ctx, install, version, code, 0)
}

// failAddonPrepareAfter records a failed preparation. A recoverable failure of
// the installed version is scheduled for automatic retry no earlier than the
// host's retryAfterSec.
func (a *App) failAddonPrepareAfter(ctx context.Context, install addonInstall, version, code string, retryAfterSec int) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	prepareID := install.PrepareID.String
	stopping, stop := install, true
	recorded := code
	if install.PendingVersion.Valid && install.PendingVersion.String == version {
		stopping, stop = a.failedAddonCandidate(install)
		install.PendingVersion, install.PendingSinceMS = sql.NullString{}, sql.NullInt64{}
		if install.awaitsAccount() {
			recorded = install.Code.String // the installed version still waits
			a.log.Info("plugin update failed", zap.String("install", install.ID), zap.String("version", version), zap.String("code", code))
		}
	} else if install.Version == version && install.State == "installing" {
		install.State = "failed"
		if manifest, err := install.manifest(); err == nil && needsBoundRemote(manifest) && code == "mcp_binding_required" {
			install.State = "installing"
		}
	} else {
		return
	}
	previous := install.UpdatedAtMS
	install.Code, install.PrepareID, install.UpdatedAtMS = mcpNullableString(recorded), sql.NullString{}, mcpNow()
	if err := a.addons.updateInstall(ctx, install, previous, nil); err != nil {
		if !errors.Is(err, errAddonInstallChanged) {
			a.log.Warn("unable to record plugin preparation failure", zap.String("install", install.ID), zap.String("code", code), zap.Error(err))
		}
		return
	}
	if install.State == "failed" && addonAutoRetry(code) {
		a.addons.noteRetryFailure(install.ID, retryAfterSec, time.Now())
	}
	if install.RunKind != "remote" && stop {
		a.stopAddon(stopping, version, false)
	}
	// 账号连上了但插件没准备好：等着结果的卡在这里结清。
	if install.State == "failed" {
		if service, err := a.addonService(ctx, install.ID); err == nil {
			a.settleAddonConnectCards(ctx, install, service)
		}
	}
	a.notifyMCPChanged(ctx, []string{install.InstalledBy})
}

// failedAddonCandidate is what a failed update leaves to stop: the install as
// the candidate would have made it. Nothing is stopped when the candidate is
// gone or is the package still in use; a later inventory clears leftovers.
func (a *App) failedAddonCandidate(install addonInstall) (addonInstall, bool) {
	candidate, ok := install.pendingCandidate()
	if !ok {
		return addonInstall{}, false
	}
	next, platform := addonUpgradeInstall(install, candidate), a.addonPlatform(install)
	sha := installPackageSHA(next, platform)
	return next, sha != "" && sha != installPackageSHA(install, platform)
}

// addonInventoryLimit caps each list read from an inventory.
const addonInventoryLimit = 1024

// addonHolder is a place that runs local plugins: one computer or the cloud
// runner. Reconciling only ever stops what the holder itself reported.
type addonHolder struct {
	machine  string // empty for the cloud runner
	platform string
	// realtime retries recoverable failures now: the holder just came back.
	realtime bool
	current  func() bool
	stop     func(wire.AddonStop)
}

// reconcileMachineAddons compares what a reconnected computer holds with the
// installs that run on it.
func (a *App) reconcileMachineAddons(machine string, conn *wsConn, inv wire.AddonInventory) {
	if a.addons.db == nil || !a.opsEnabled() || conn.addonHost == nil {
		return
	}
	ctx, cancel := context.WithTimeout(a.backgroundParent(), 20*time.Second)
	defer cancel()
	a.startAddonTargets(ctx)
	a.ensureAllMachineTargets(ctx, machine)
	a.reconcileAddonHolder(ctx, addonHolder{
		machine: machine, platform: conn.addonHost.Platform, realtime: true,
		current: func() bool { return a.hub.isCurrentDaemon(machine, conn) },
		stop: func(stop wire.AddonStop) {
			if frame, err := wire.NewFrame(wire.TypeAddonStop, stop); err == nil {
				a.hub.sendToDaemonConn(conn, frame)
			}
		},
	}, inv)
}

// reconcileAddonHolder applies the reconnect table of the design: resume what
// the holder lost, stop what it should no longer hold, and leave intact what it
// still runs.
func (a *App) reconcileAddonHolder(ctx context.Context, holder addonHolder, inv wire.AddonInventory) {
	held := make(map[string]map[string]map[string]bool)
	for i, item := range inv.Held {
		if i == addonInventoryLimit {
			break
		}
		if addonRunnerKeyPart(item.InstallID) && addonRunnerKeyPart(item.Version) {
			if held[item.InstallID] == nil {
				held[item.InstallID] = make(map[string]map[string]bool)
			}
			if held[item.InstallID][item.Version] == nil {
				held[item.InstallID][item.Version] = make(map[string]bool)
			}
			pkg := strings.ToLower(item.PackageSha256)
			held[item.InstallID][item.Version][pkg] = true
		}
	}
	reported := make(map[string]bool, len(held))
	for id := range held {
		reported[id] = true
	}
	for i, id := range inv.Data {
		if i == addonInventoryLimit {
			break
		}
		if addonRunnerKeyPart(id) {
			reported[id] = true
		}
	}
	installs, err := a.addons.listHeldInstalls(ctx, holder.machine)
	if err != nil {
		a.log.Warn("unable to reconcile plugins", zap.String("machine", holder.machine), zap.Error(err))
		return
	}
	cloud := holder.machine == ""
	for _, install := range installs {
		if !holder.current() {
			return
		}
		delete(reported, install.ID)
		versions := held[install.ID]
		if !cloud && install.RunKind == "machine" {
			target, found, err := a.addonTargetOn(ctx, install.ID, holder.machine)
			if err != nil {
				continue
			}
			if found {
				a.reconcileAddonTarget(ctx, holder, install, target, versions)
				continue
			}
		}
		currentPackage := installPackageSHA(install, holder.platform)
		pendingPackage := ""
		if install.PendingVersion.Valid {
			if value, ok := install.pendingCandidate(); ok {
				pendingPackage = addonPackageSHA(value.Release.Artifacts, holder.platform)
			}
		}
		for version, packages := range versions {
			for pkg := range packages {
				if version != install.Version && (!install.PendingVersion.Valid || version != install.PendingVersion.String) {
					holder.stop(wire.AddonStop{InstallID: install.ID, Version: version, PackageSha256: pkg})
					continue
				}
				if version == install.Version && pkg != "" && pkg != currentPackage && pkg != pendingPackage {
					holder.stop(wire.AddonStop{InstallID: install.ID, Version: version, PackageSha256: pkg})
				}
			}
		}
		hasCurrent := false
		for pkg := range versions[install.Version] {
			if pkg == "" || pkg == pendingPackage || pkg == currentPackage {
				hasCurrent = true
			}
		}
		failed := install.State == "failed" || install.State == "broken"
		switch {
		case install.State == "revoked", install.State == "disabled", failed && addonPermanent(install.Code.String):
			if len(versions) > 0 {
				holder.stop(wire.AddonStop{InstallID: install.ID})
			}
		case failed:
			if holder.realtime && addonAutoRetry(install.Code.String) {
				a.addons.clearRetry(install.ID)
				if !cloud {
					_, _ = a.setAddonState(ctx, install.InstalledBy, install.ID, "active", nil)
				}
			}
		case cloud && !holder.realtime:
			// Periodic runner checks only stop leftovers: preparations to the
			// runner are synchronous and may be in flight right now.
		case cloud && a.addonCloudPreparing(install.PrepareID.String):
			// The request to the runner is under way and records its own result.
		case install.PendingVersion.Valid:
			a.resumeAddonUpgrade(ctx, install)
		case install.awaitsAccount():
			// Only connecting the account lets it be prepared; that sends it.
		case install.State == "active" && (hasCurrent || cloud):
			// The runner prepares an active install it lacks on its next call.
		case install.State == "active", install.State == "installing":
			a.reprepareAddon(ctx, install)
		}
	}
	for id := range reported {
		if !holder.current() {
			return
		}
		holder.stop(wire.AddonStop{InstallID: id, Remove: true})
	}
}

func (a *App) addonCloudPreparing(prepareID string) bool {
	_, ok := a.addons.cloudPreparing.Load(prepareID)
	return ok
}

// reprepareAddon prepares the current version again under a new prepareId.
func (a *App) reprepareAddon(ctx context.Context, install addonInstall) {
	service, err := a.addonService(ctx, install.ID)
	if err != nil {
		return
	}
	manifest, err := install.manifest()
	if err != nil {
		return
	}
	previous := install.UpdatedAtMS
	install.UpdatedAtMS = max(mcpNow(), previous+1)
	install.PrepareID = mcpNullableString(newOpsID(time.Now())[3:])
	install.State, install.Code = "installing", sql.NullString{}
	if a.addons.updateInstall(ctx, install, previous, nil) == nil {
		go a.prepareAddon(a.backgroundParent(), install, service, manifest)
	}
}

// resumeAddonUpgrade resends a pending upgrade under a new prepareId from the
// candidate its row keeps, or ends it as prepare_timeout when there is none.
func (a *App) resumeAddonUpgrade(ctx context.Context, install addonInstall) {
	service, err := a.addonService(ctx, install.ID)
	if err != nil {
		return
	}
	value, ok := install.pendingCandidate()
	if !ok {
		a.failAddonPrepare(ctx, install, install.PendingVersion.String, "prepare_timeout")
		return
	}
	previous := install.UpdatedAtMS
	install.UpdatedAtMS = max(mcpNow(), previous+1)
	install.PrepareID = mcpNullableString(newOpsID(time.Now())[3:])
	if !install.awaitsAccount() {
		install.Code = sql.NullString{}
	}
	if a.addons.updateInstall(ctx, install, previous, nil) == nil {
		go a.prepareAddonUpgrade(a.backgroundParent(), install, service, value)
	}
}
