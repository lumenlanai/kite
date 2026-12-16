package relay

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func (conn *wsConn) recordAddonHost(hello wire.Hello) {
	if wire.HasCap(hello.Caps, wire.CapAddonHost) && hello.AddonHost != nil && hello.BootID != "" {
		conn.addonHost = hello.AddonHost
		conn.addonBootID = hello.BootID
	}
}

func (a *App) ackAddonHost(conn *wsConn, ack *wire.HelloAck) {
	if a.opsEnabled() && conn.addonHost != nil {
		ack.Caps = append(ack.Caps, wire.CapAddonHost)
	}
}

func (a *App) recoverDaemonAddons(machineID string, conn *wsConn) {
	if conn.addonHost != nil {
		go a.retryMachineAddons(machineID, conn)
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

func (a *App) recordAddonPrepareReady(machine string, conn *wsConn, ready wire.AddonReady) {
	ctx, cancel := context.WithTimeout(a.backgroundParent(), time.Minute)
	defer cancel()
	install, ok := a.addonPrepareFromMachine(ctx, machine, conn, ready.InstallID, ready.PrepareID, ready.Version)
	if !ok {
		return
	}
	service, err := a.addonService(ctx, install.ID)
	if err != nil || !a.hub.isCurrentDaemon(machine, conn) {
		return
	}
	if install.PendingVersion.Valid {
		value, ok := a.addons.pendingUpgrades.LoadAndDelete(ready.PrepareID)
		if !ok {
			return
		}
		a.finishAddonUpgrade(ctx, install, service, value, ready.Tools)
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
	install, ok := a.addonPrepareFromMachine(ctx, machine, conn, failed.InstallID, failed.PrepareID, failed.Version)
	if !ok {
		return
	}
	code := failed.Code
	switch code {
	case "plugin_package_mismatch", "plugin_signature_invalid", "plugin_protocol_unsupported", "plugin_unavailable",
		"package_missing":
	default:
		code = "plugin_unavailable"
	}
	a.failAddonPrepare(ctx, install, failed.Version, code)
}

func (a *App) failAddonPrepare(ctx context.Context, install addonInstall, version, code string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	prepareID := install.PrepareID.String
	if install.PendingVersion.Valid && install.PendingVersion.String == version {
		install.PendingVersion, install.PendingSinceMS = sql.NullString{}, sql.NullInt64{}
	} else if install.Version == version && install.State == "installing" {
		install.State = "failed"
		if install.RunKind == "remote" && code == "mcp_binding_required" {
			install.State = "installing"
		}
	} else {
		return
	}
	previous := install.UpdatedAtMS
	install.Code, install.PrepareID, install.UpdatedAtMS = mcpNullableString(code), sql.NullString{}, mcpNow()
	if err := a.addons.updateInstall(ctx, install, previous, nil); err != nil {
		if !errors.Is(err, errAddonInstallChanged) {
			a.log.Warn("unable to record plugin preparation failure", zap.String("install", install.ID), zap.String("code", code), zap.Error(err))
		}
		return
	}
	a.addons.pendingUpgrades.Delete(prepareID)
	if install.RunKind != "remote" {
		a.stopAddon(install, version, false)
	}
	a.notifyMCPChanged(ctx, []string{install.InstalledBy})
}

func (a *App) retryMachineAddons(machine string, conn *wsConn) {
	if a.addons.db == nil || !a.opsEnabled() || conn.addonHost == nil {
		return
	}
	ctx, cancel := context.WithTimeout(a.backgroundParent(), 20*time.Second)
	defer cancel()
	installs, err := a.addons.listMachineRecovery(ctx, machine)
	if err != nil {
		return
	}
	for _, install := range installs {
		if !a.hub.isCurrentDaemon(machine, conn) {
			return
		}
		service, err := a.addonService(ctx, install.ID)
		if err != nil {
			continue
		}
		previous := install.UpdatedAtMS
		oldPrepare := install.PrepareID.String
		install.UpdatedAtMS = max(mcpNow(), previous+1)
		install.PrepareID = mcpNullableString(newOpsID(time.Now())[3:])
		install.Code = sql.NullString{}
		if install.PendingVersion.Valid {
			value, ok := a.addons.pendingUpgrades.Load(oldPrepare)
			if !ok {
				install.PrepareID = mcpNullableString(oldPrepare)
				install.UpdatedAtMS = previous
				a.failAddonPrepare(ctx, install, install.PendingVersion.String, "prepare_timeout")
				continue
			}
			if a.addons.updateInstall(ctx, install, previous, nil) == nil {
				a.addons.pendingUpgrades.Delete(oldPrepare)
				go a.prepareAddonUpgrade(a.backgroundParent(), install, service, value)
			}
			continue
		}
		manifest, err := install.manifest()
		install.State = "installing"
		if err == nil && a.addons.updateInstall(ctx, install, previous, nil) == nil {
			go a.prepareAddon(a.backgroundParent(), install, service, manifest)
		}
	}
}
