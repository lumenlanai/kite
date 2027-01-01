package relay

// Checking for, preparing and taking over a newer package of an installation.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) addonUpdateCandidate(ctx context.Context, actor string, install addonInstall, old *addon.Manifest, version string, full bool) (addonCandidate, addon.PluginDiff, error) {
	input := addonInstallInput{Name: install.Name, Version: version, actor: actor}
	if machine := addonLocalMachine(install.Origin); machine != "" {
		rest, _ := strings.CutPrefix(install.Origin, "kite-local://")
		_, folder, _ := strings.Cut(rest, "/")
		input = addonInstallInput{Path: folder, MachineID: machine, Scope: "user", actor: actor}
	} else if install.Source == "third_party" {
		input = addonInstallInput{URL: install.Origin, Scope: install.Scope, actor: actor}
	}
	// Only updating needs the package; every look reads the detail.
	read := a.readAddonDetail
	if full {
		read = a.resolveAddonCandidate
	}
	candidate, err := read(ctx, input)
	if err != nil {
		return addonCandidate{}, addon.PluginDiff{}, err
	}
	unchanged := candidate.Manifest.Name == old.Name && candidate.Manifest.ToolPrefix == old.ToolPrefix
	if err := a.addonCanClaim(candidate.Manifest, install.Source, install.Scope, install.ScopeID, install.ID, unchanged); err != nil {
		return addonCandidate{}, addon.PluginDiff{}, err
	}
	if candidate.Manifest.Name != install.Name || candidate.Release.Source != string(install.Source) ||
		version != "" && version != candidate.Manifest.Version {
		return addonCandidate{}, addon.PluginDiff{}, addonProblem{Code: "plugin_preview_stale"}
	}
	diff := addon.Diff(old, candidate.Manifest)
	diff.ConnectChanged = connectionOutgrown(install, old, candidate.Manifest)
	if old.ToolPrefix != candidate.Manifest.ToolPrefix {
		diff.Changed = append(diff.Changed, wire.PluginRiskChange{Tool: old.ToolPrefix, Field: "toolPrefix", From: old.ToolPrefix, To: candidate.Manifest.ToolPrefix})
	}
	return candidate, diff, nil
}

func (a *App) upgradeAddon(ctx context.Context, actor, id, version, previewHash string, confirmed bool) (wire.PluginInstallResult, error) {
	install, service, manifest, err := a.getAddon(ctx, actor, id, true)
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	candidate, diff, err := a.addonUpdateCandidate(ctx, actor, install, manifest, version, true)
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	local := addonLocalMachine(install.Origin) != ""
	frozen := candidate.preview(addonInstallInput{}).PreviewHash
	if addonFolderUnchanged(install, candidate) {
		if err := a.dropAddonOffer(ctx, &install); err != nil {
			return wire.PluginInstallResult{}, err
		}
		// The person confirmed contents the folder no longer holds.
		if previewHash != "" && previewHash != frozen {
			return wire.PluginInstallResult{}, addonProblem{Code: "plugin_preview_stale"}
		}
		view := a.addonView(ctx, actor, install, service, manifest)
		return wire.PluginInstallResult{Status: "already_installed", Plugin: &view}, nil
	}
	if (!local && !newerAddonVersion(candidate.Manifest.Version, install.Version)) || install.PendingVersion.Valid {
		return wire.PluginInstallResult{}, addonProblem{Code: "plugin_preview_stale"}
	}
	if !confirmed && (diff.Widens() || install.Source == "third_party") {
		return wire.PluginInstallResult{}, addonProblem{Code: "plugin_preview_stale"}
	}
	if previewHash != "" && previewHash != frozen {
		shown := addonInstallInput{}
		if install.Source != "third_party" && !local {
			shown = addonInstallInput{Name: install.Name, Version: candidate.Manifest.Version, actor: actor}
		}
		return wire.PluginInstallResult{}, a.previewMismatch(ctx, shown, previewHash)
	}
	if !slices.Contains(addonRunOptions(candidate), install.RunKind) {
		return wire.PluginInstallResult{}, addonProblem{Code: "plugin_run_location_not_allowed"}
	}
	previous := install.UpdatedAtMS
	now := time.Now().UTC()
	install.UpdatedAtMS = max(now.UnixMilli(), previous+1)
	install.PendingVersion = mcpNullableString(candidate.Manifest.Version)
	if install.State == "active" {
		install.Code = sql.NullString{} // how the last update ended says nothing about this one
	}
	install.PendingSinceMS = sql.NullInt64{Int64: now.UnixMilli(), Valid: true}
	install.PrepareID = mcpNullableString(newOpsID(now)[3:])
	if install.multiTarget() {
		// With no computer to prepare it, the installed version stays as it is.
		// A broken or disabled one still updates: an online computer is enough.
		targets, err := a.addonTargets(ctx, install.ID)
		if err != nil {
			return wire.PluginInstallResult{}, err
		}
		if !slices.ContainsFunc(targets, func(t addonTarget) bool {
			_, ready := a.addonOnlineHost(t.MachineID)
			return ready
		}) {
			return wire.PluginInstallResult{}, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 30}
		}
		install.PrepareID = sql.NullString{}
	}
	if install.PendingCandidateJSON, err = encodeAddonCandidate(candidate); err != nil {
		return wire.PluginInstallResult{}, err
	}
	a.cacheAddonIcon(ctx, candidate)
	// The view bodies are stored by content now; the row only names them.
	if err := a.addons.updateInstall(ctx, install, previous, func(tx *sql.Tx) error {
		return storeAddonViews(ctx, tx, install, candidate, now.UnixMilli())
	}); err != nil {
		return wire.PluginInstallResult{}, err
	}
	go a.prepareAddonUpgrade(a.backgroundParent(), install, service, candidate)
	view := a.addonView(ctx, actor, install, service, manifest)
	return wire.PluginInstallResult{Status: "upgraded", Plugin: &view}, nil
}

func (a *App) prepareAddonUpgrade(parent context.Context, previous addonInstall, service mcpService, candidate addonCandidate) {
	ctx, cancel := context.WithTimeout(parent, time.Minute)
	defer cancel()
	next := addonUpgradeInstall(previous, candidate)
	if previous.RunKind == "cloud" {
		a.addons.cloudPreparing.Store(previous.PrepareID.String, struct{}{})
		defer a.addons.cloudPreparing.Delete(previous.PrepareID.String)
	}
	if next.Source != "third_party" {
		revoked, err := a.addonReleaseRevoked(ctx, next.Name, next.Version)
		switch {
		case err != nil:
			a.failAddonPrepare(ctx, previous, next.Version, "plugin_start_failed")
			return
		case revoked:
			a.failAddonPrepare(ctx, previous, next.Version, "plugin_revoked")
			return
		}
	}
	if previous.multiTarget() {
		a.dispatchAddonTargets(ctx, previous.ID, nil)
		return
	}
	if previous.RunKind == "machine" {
		if err := a.sendMachineAddonPrepare(next); err != nil {
			a.failAddonPrepare(ctx, previous, next.Version, opsFailureCode(err))
		}
		return
	}
	var local map[string]json.RawMessage
	if previous.RunKind == "cloud" {
		var err error
		local, err = a.prepareRunnerAddon(ctx, next)
		if err != nil {
			a.failAddonPrepare(ctx, previous, next.Version, opsFailureCode(err))
			return
		}
	}
	a.finishAddonUpgrade(ctx, previous, service, candidate, local)
}

func addonUpgradeInstall(previous addonInstall, candidate addonCandidate) addonInstall {
	next := previous
	next.Version = candidate.Manifest.Version
	next.ToolPrefix = candidate.Manifest.ToolPrefix
	next.ManifestSHA256 = candidate.Release.ManifestSHA256
	next.ManifestJSON, _ = json.Marshal(candidate.Manifest)
	next.ArtifactsJSON, _ = json.Marshal(candidate.Release.Artifacts)
	next.AppViewsJSON = candidate.appViewsJSON()
	return next
}

// addonFinishHooks lets one computer of several settle an installation:
// its failure stays its own and its target commits with the installation.
type addonFinishHooks struct {
	fail   func(code string)
	commit func(tx *sql.Tx, next addonInstall) error
	merge  func(current addonInstall, next *addonInstall) error
}

func (a *App) writeFinishedInstall(ctx context.Context, next addonInstall, ifUpdatedAtMS int64,
	hooks *addonFinishHooks, linked func(*sql.Tx) error) error {
	if hooks == nil {
		return a.addons.updateInstall(ctx, next, ifUpdatedAtMS, linked)
	}
	return a.addons.updateLockedInstall(ctx, next, hooks.merge, linked)
}

func (a *App) finishAddonUpgrade(ctx context.Context, previous addonInstall, service mcpService, candidate addonCandidate, local map[string]json.RawMessage) {
	a.finishAddonUpgradeWith(ctx, previous, service, candidate, local, nil)
}

func (a *App) finishAddonUpgradeWith(ctx context.Context, previous addonInstall, service mcpService, candidate addonCandidate,
	local map[string]json.RawMessage, hooks *addonFinishHooks) {
	fail := func(version, code string) { a.failAddonPrepare(ctx, previous, version, code) }
	if hooks != nil {
		fail = func(_, code string) { hooks.fail(code) }
	}
	next := addonUpgradeInstall(previous, candidate)
	// Before anything is read with a credential.
	if err := a.recordAgreedRecipients(ctx, previous, service); err != nil {
		fail(next.Version, opsFailureCode(err))
		return
	}
	service = addonServiceOf(service, next, candidate.Manifest)
	// A version that sends the account somewhere new takes over, then waits to
	// be connected again before it is prepared.
	var waiting bool
	var catalog addonToolCatalog
	var err error
	if needsBoundRemote(candidate.Manifest) {
		var agreed bool
		agreed, err = a.installerAgreed(ctx, next, service, candidate.Manifest)
		waiting = err == nil && !agreed
	}
	if err == nil && !waiting {
		catalog, err = a.collectAddonTools(ctx, next, service, candidate.Manifest, local)
	}
	// Nor does a version that needs an account wait for one to take over.
	if needsBoundRemote(candidate.Manifest) && opsFailureCode(err) == "mcp_binding_required" {
		waiting, catalog, err = true, addonToolCatalog{}, nil
	}
	if err != nil {
		fail(next.Version, opsFailureCode(err))
		return
	}
	next.UpdatedAtMS = mcpNow()
	next.PendingVersion, next.PendingSinceMS, next.PrepareID = sql.NullString{}, sql.NullInt64{}, sql.NullString{}
	next.AvailableVersion, next.AvailableDiff = sql.NullString{}, nil
	next.State, next.Code = "active", sql.NullString{}
	switch {
	case previous.State == "disabled":
		next.State = "disabled"
	case waiting:
		next.State, next.Code = "installing", mcpNullableString("mcp_binding_required")
	}
	next.storeToolCatalog(candidate.Manifest, catalog)
	prior, err := a.mcp.store.listTools(ctx, service.ID)
	if err != nil {
		fail(next.Version, opsFailureCode(err))
		return
	}
	prefixChanged := previous.ToolPrefix != next.ToolPrefix
	tools := catalog.tools
	if waiting {
		tools = slices.Clone(prior)
	}
	keepToolSettings(tools, prior, prefixChanged)
	if waiting && prefixChanged {
		for i := range tools {
			tools[i].ExposedName = next.ToolPrefix + "_" + tools[i].Name
		}
	}
	newKey := addonPrefixKey{scope: next.Scope, scopeID: next.ScopeID, prefix: next.ToolPrefix}
	if prefixChanged {
		err := a.addonCanClaim(candidate.Manifest, next.Source, next.Scope, next.ScopeID, next.ID, false)
		if err == nil {
			err = a.addons.claim(newKey, addon.PrefixConflict{InstallID: next.ID, ServiceID: service.ID})
		}
		if err != nil {
			fail(next.Version, opsFailureCode(addonLoadProblem(err)))
			return
		}
	}
	a.cacheAddonIcon(ctx, candidate)
	err = a.writeFinishedInstall(ctx, next, previous.UpdatedAtMS, hooks, func(tx *sql.Tx) error {
		if err := storeAddonViews(ctx, tx, next, candidate, next.UpdatedAtMS); err != nil {
			return err
		}
		state := "enabled"
		if next.State != "active" {
			state = "disabled"
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM addon_file_handler_prefs WHERE install_id=? AND ext NOT IN ("+
			mcpSQLSlots(len(manifestExtensions(candidate.Manifest))+1)+")", append([]any{next.ID, ""},
			manifestExtensions(candidate.Manifest)...)...); err != nil {
			return err
		}
		if hooks != nil {
			if err := hooks.commit(tx, next); err != nil {
				return err
			}
		}
		if err := updateAddonServiceManifest(ctx, tx, service); err != nil {
			return err
		}
		if err := replaceAddonSkill(ctx, tx, next, service, candidate, state); err != nil {
			return err
		}
		if err := pruneAppGrants(ctx, tx, next.ID, askedPermissions(candidate.Manifest), next.UpdatedAtMS); err != nil {
			return err
		}
		return replaceAddonCatalog(ctx, tx, service.ID, next.ID, state, tools)
	})
	if errors.Is(err, errAddonInstallFlipped) {
		return // the computer that took over holds the new prefix
	}
	if err != nil {
		if prefixChanged {
			a.addons.release(newKey, next.ID)
		}
		if hooks != nil && errors.Is(err, errAddonInstallChanged) {
			return
		}
		code := opsFailureCode(err)
		if mcpDuplicate(err) {
			code = "plugin_prefix_taken"
		}
		fail(next.Version, code)
		return
	}
	if prefixChanged {
		a.addons.release(addonPrefixKey{scope: previous.Scope, scopeID: previous.ScopeID, prefix: previous.ToolPrefix}, previous.ID)
	}
	a.mcp.upstream.dropService(service.ID)
	a.notifyMCPChanged(ctx, []string{next.InstalledBy})
	a.askAfterUpgrade(ctx, previous, next, candidate.Manifest)
	if hooks != nil {
		return // each computer drops its old package as it reaches the new one
	}
	parent := a.backgroundParent()
	a.addonInvokes.waitForPackage(parent, previous.ID, previous.Version, installPackageSHA(previous, a.addonPlatform(previous)))
	a.stopAddon(previous, previous.Version, false)
	if machine := addonLocalMachine(next.Origin); machine != "" {
		a.syncAddonLocalKeepForMachine(parent, machine)
	}
}

// keepToolSettings carries what the member set for a tool into its new listing.
func keepToolSettings(tools, prior []mcpCatalogTool, prefixChanged bool) {
	for i := range tools {
		for _, row := range prior {
			if row.Name == tools[i].Name {
				tools[i].Access, tools[i].WriteMode = row.Access, row.WriteMode
				if !prefixChanged {
					tools[i].ExposedName = row.ExposedName
				}
				break
			}
		}
	}
}
