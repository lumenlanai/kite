package relay

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// A dependency is another plugin an app uses. Its state is worked out from the
// installed plugins on every read and never stored, so an app recovers by itself
// once the dependency is back. Nothing here takes a lock, and none of it may be
// called while a binding lock is held.

// pluginAt is an installed package a member can reach.
type pluginAt struct {
	install  addonInstall
	service  mcpService
	manifest *addon.Manifest
	// unconfirmed: the directory or the revocation list could not be read, so
	// the state beside it is not proof that the dependency cannot be had.
	unconfirmed bool
	// unnamed: neither an install nor the directory gave the plugin a name.
	unnamed bool
}

// pluginIndex is one member's installed packages, by plugin name.
type pluginIndex struct {
	mcp    mcpEffective
	byName map[string][]pluginAt
	all    []pluginAt
}

type pluginIndexKey struct{}

// withPluginIndex lets one read of many plugins look the member's installs up once.
func withPluginIndex(ctx context.Context) context.Context {
	return context.WithValue(ctx, pluginIndexKey{}, make(map[string]*pluginIndex))
}

func (a *App) pluginIndexFor(ctx context.Context, member string) (*pluginIndex, error) {
	cache, _ := ctx.Value(pluginIndexKey{}).(map[string]*pluginIndex)
	if found := cache[member]; found != nil {
		return found, nil
	}
	e, err := a.resolveMCP(ctx, member)
	if err != nil {
		return nil, err
	}
	index := &pluginIndex{mcp: e, byName: make(map[string][]pluginAt)}
	for _, service := range e.services {
		if service.AddonInstallID == "" || e.serviceWinners[service.Name] != service.Scope {
			continue
		}
		install, err := a.addons.getInstall(ctx, service.AddonInstallID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		manifest, err := install.manifest()
		if err != nil {
			return nil, err
		}
		at := pluginAt{install: install, service: service, manifest: manifest}
		index.byName[install.Name] = append(index.byName[install.Name], at)
		index.all = append(index.all, at)
	}
	if cache != nil {
		cache[member] = index
	}
	return index, nil
}

// trustedPlugin: only the directory and the release itself vouch for a name.
func trustedPlugin(source wire.PluginSource) bool {
	return source == "official" || source == "builtin"
}

// choose picks the install that stands for a plugin name: a trusted one before
// any other, then the widest scope. minRank leaves out scopes too narrow to
// serve everyone an app is being installed for.
func (i *pluginIndex) choose(name string, minRank int) (pluginAt, bool) {
	var chosen pluginAt
	found := false
	rank := func(at pluginAt) int {
		value := mcpScopeRank(at.service.Scope)
		if trustedPlugin(at.install.Source) {
			value += 10
		}
		return value
	}
	for _, at := range i.byName[name] {
		if mcpScopeRank(at.service.Scope) >= minRank && (!found || rank(at) > rank(chosen)) {
			chosen, found = at, true
		}
	}
	return chosen, found
}

// dependencyStates is for showing an installed app. A dependency nothing else
// has a name for goes by the one the app gives it.
func (a *App) dependencyStates(ctx context.Context, member string, m *addon.Manifest) ([]wire.PluginDependency, error) {
	states, installs, err := a.dependencyStatesFrom(ctx, member, m, 0)
	for i, at := range installs {
		if declared := m.Dependencies[i].DisplayName; at.unnamed && declared.EN != "" {
			states[i].Name = wire.LocalText(declared)
		}
	}
	return states, err
}

// dependencyStatesFrom also returns the install behind each state, empty where
// there is none. Its names come from installs and the directory only, never from
// the app's own manifest, so it is the one to use for anything a person confirms.
func (a *App) dependencyStatesFrom(ctx context.Context, member string, m *addon.Manifest, minRank int) ([]wire.PluginDependency, []pluginAt, error) {
	if m == nil || len(m.Dependencies) == 0 {
		return nil, nil, nil
	}
	index, err := a.pluginIndexFor(ctx, member)
	if err != nil {
		return nil, nil, err
	}
	states := make([]wire.PluginDependency, 0, len(m.Dependencies))
	installs := make([]pluginAt, 0, len(m.Dependencies))
	for _, dep := range m.Dependencies {
		out := wire.PluginDependency{
			Plugin: dep.Plugin, MinVersion: dep.MinVersion, Optional: dep.Optional, Purpose: wire.LocalText(dep.Purpose),
		}
		at, found := index.choose(dep.Plugin, minRank)
		if !found {
			name, named := a.findPluginName(ctx, index, dep.Plugin)
			out.State, out.Name = "not_in_catalog", name
			offers, known, needCore := a.catalogOffers(ctx, dep.Plugin, dep.MinVersion, "")
			if offers || needCore != "" || !known {
				out.State = "missing"
			}
			at.unconfirmed, at.unnamed = !known, !named
		} else {
			unconfirmed, err := a.installedDependencyState(ctx, index, at, dep, &out)
			if err != nil {
				return nil, nil, err
			}
			at.unconfirmed = unconfirmed
		}
		states, installs = append(states, out), append(installs, at)
	}
	return states, installs, nil
}

// installedDependencyState takes the first state that applies, in a fixed order.
// A state only asks for what can work: an update only where the directory has
// one, and switching on for a preparation that may succeed on another try.
// unconfirmed reports that something needed to judge it could not be read.
func (a *App) installedDependencyState(ctx context.Context, index *pluginIndex, at pluginAt, dep addon.Dependency,
	out *wire.PluginDependency) (unconfirmed bool, err error) {
	install := at.install
	out.Name, out.InstallID, out.Version = wire.LocalText(at.manifest.DisplayName), install.ID, install.Version
	if install.RunKind == "machine" {
		out.MachineName = a.machineDisplayName(install.RunMachineID.String)
		if out.MachineName == "" {
			out.MachineName = install.RunMachineID.String
		}
	}
	// A revocation list that cannot be read revokes nothing here; calls still
	// check it and refuse on their own.
	var problem addonProblem
	revoked := a.appInstallRevoked(ctx, install)
	unconfirmed = errors.As(revoked, &problem) && problem.Code == "plugin_unavailable"
	current := !newerAddonVersion(dep.MinVersion, install.Version) && (revoked == nil || unconfirmed)
	failed := install.State == "failed" || install.State == "broken"
	switch {
	case !trustedPlugin(install.Source):
		out.State, unconfirmed = "untrusted", false
	case install.State == "installing" && !install.awaitsAccount() || install.PendingVersion.Valid && !current:
		out.State = "preparing"
	case !current || failed && addonPermanent(install.Code.String):
		out.State = "not_in_catalog"
		offers, known, needCore := a.catalogOffers(ctx, dep.Plugin, dep.MinVersion, install.Version)
		if offers || needCore != "" || !known {
			out.State = "outdated"
		}
		unconfirmed = unconfirmed || !known
	case failed:
		out.State = "failed"
	case install.State == "disabled" || install.State == "active" && at.service.State == "disabled":
		out.State = "disabled"
	case install.RunKind == "machine" && !a.addonAnyMachineReady(ctx, install):
		out.State = "machine_offline"
	default:
		connected, err := a.dependencyConnected(ctx, index, at)
		if err != nil {
			return false, err
		}
		if !connected {
			out.State = "not_connected"
			return unconfirmed, nil
		}
		callable, err := a.callableTools(ctx, index, at)
		if err != nil {
			return false, err
		}
		out.State = "ready"
		for _, tool := range dep.Tools {
			if _, ok := callable[tool]; !ok {
				out.State = "tools_missing"
				out.MissingTools = append(out.MissingTools, toolLabel(at.manifest, tool))
			}
		}
	}
	return unconfirmed, nil
}

// dependencyConnected reports whether this member's account reaches the plugin.
func (a *App) dependencyConnected(ctx context.Context, index *pluginIndex, at pluginAt) (bool, error) {
	if at.service.AuthKind == "none" {
		return !at.install.awaitsAccount(), nil
	}
	// The service row stays off until preparation ends; only the account is
	// being asked about here.
	service := at.service
	service.State = "enabled"
	access, binding, err := index.mcp.serviceAccess(ctx, service)
	if err != nil {
		return false, err
	}
	if access != "authorized" && access != "available" {
		return false, nil
	}
	if _, ok := at.manifest.ConnectSite(); ok && mcpBindingAccess(service, binding, mcpNow()) == "authorized" {
		status := connectionStatus(at.install, at.manifest, service, binding, mcpNow())
		return status != "expired" && status != "not_connected", nil
	}
	return true, nil
}

// callableTools are the tools of an installed plugin that can be called now, by
// their names in its manifest. A plugin with dependencies of its own offers
// none: apps never nest.
func (a *App) callableTools(ctx context.Context, index *pluginIndex, at pluginAt) (map[string]mcpCatalogTool, error) {
	out := make(map[string]mcpCatalogTool)
	if at.install.State != "active" || len(at.manifest.Dependencies) > 0 {
		return out, nil
	}
	rows, err := index.mcp.tools(ctx, at.service.ID)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.Access != "blocked" && !a.addonToolInternal(ctx, at.service, row.Name) {
			out[row.Name] = row
		}
	}
	return out, nil
}

func toolLabel(m *addon.Manifest, name string) wire.LocalText {
	if tool, ok := m.Tools[name]; ok {
		return wire.LocalText(tool.Label)
	}
	return wire.LocalText{ZH: name, EN: name}
}

// catalogOffers reports whether the directory has a version this core can run
// that is new enough, and newer than the installed one where there is one.
// needCore names the core a satisfying release needs when this core can run
// none of them. known is false when the answer could not be read, which is not
// the same as "no".
func (a *App) catalogOffers(ctx context.Context, name, minVersion, installed string) (offers, known bool, needCore string) {
	a.addons.mu.RLock()
	index := a.addons.catalog.index
	a.addons.mu.RUnlock()
	if index == nil {
		return false, a.cfg.addonIndexURL == "", "" // none configured offers nothing
	}
	revoked, failed := a.addonRevokedCheck(ctx)
	usable, found, _ := a.latestAddonReleaseForCore(index, name, "", revoked)
	if *failed {
		return false, false, ""
	}
	if found && trustedPlugin(wire.PluginSource(usable.Source)) && !newerAddonVersion(minVersion, usable.Version) &&
		(installed == "" || newerAddonVersion(usable.Version, installed)) {
		return true, true, ""
	}
	needCore = a.catalogCoreNeed(index, name, minVersion, installed, revoked)
	if *failed {
		return false, false, ""
	}
	return false, true, needCore
}

// catalogCoreNeed returns the core the newest trusted release satisfying
// minVersion needs when this core cannot run any such release.
func (a *App) catalogCoreNeed(index *addon.Index, name, minVersion, installed string,
	revoked func(name, version string) bool) string {
	var newest addon.Release
	for _, release := range index.Plugins {
		if release.Name != name || revoked(name, release.Version) || !trustedPlugin(wire.PluginSource(release.Source)) ||
			newerAddonVersion(minVersion, release.Version) || installed != "" && !newerAddonVersion(release.Version, installed) ||
			!a.addonNeedsNewerCore(release.MinCore) {
			continue
		}
		if newest.Version == "" || newerAddonVersion(release.Version, newest.Version) {
			newest = release
		}
	}
	return newest.MinCore
}

func (a *App) dependencyCoreNeed(ctx context.Context, name, minVersion, installed string) string {
	a.addons.mu.RLock()
	index := a.addons.catalog.index
	a.addons.mu.RUnlock()
	if index == nil {
		return ""
	}
	revoked, failed := a.addonRevokedCheck(ctx)
	needCore := a.catalogCoreNeed(index, name, minVersion, installed, revoked)
	if *failed {
		return ""
	}
	return needCore
}

// unconfirmedDependency refuses, for now, an install whose required dependency
// could not be judged.
func unconfirmedDependency(states []wire.PluginDependency, installs []pluginAt) error {
	for i, dep := range states {
		if !dep.Optional && installs[i].unconfirmed {
			return addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
		}
	}
	return nil
}

// pluginName is a plugin's display name, from the install or the directory.
func (a *App) pluginName(ctx context.Context, installed *pluginIndex, name string) wire.LocalText {
	found, _ := a.findPluginName(ctx, installed, name)
	return found
}

// findPluginName also reports whether either has the plugin. If not, it goes by
// its own name.
func (a *App) findPluginName(ctx context.Context, installed *pluginIndex, name string) (wire.LocalText, bool) {
	if installed != nil {
		if at, found := installed.choose(name, 0); found {
			return wire.LocalText(at.manifest.DisplayName), true
		}
	}
	if index, local := a.addonDirectoryNow(); index != nil {
		revoked, failed := a.addonRevokedCheck(ctx)
		if release, found, _ := a.latestAddonReleaseForCore(index, name, "", revoked); found && !*failed {
			if summary, described := a.releaseSummary(index, release, local); described {
				return wire.LocalText(summary.DisplayName), true
			}
		}
	}
	return wire.LocalText{ZH: name, EN: name}, false
}

// appDependencyState sums the dependencies up for the app.
func appDependencyState(states []wire.PluginDependency) string {
	state := "ready"
	for _, dep := range states {
		switch {
		case dep.State == "ready":
		case !dep.Optional:
			return "blocked"
		default:
			state = "limited"
		}
	}
	return state
}

// affectedApps are the member's apps that lose something when this install is
// switched off or removed (next nil), or replaced by next.
func (a *App) affectedApps(ctx context.Context, member string, install addonInstall, next *addon.Manifest) ([]wire.PluginAffectedApp, error) {
	if !trustedPlugin(install.Source) {
		return nil, nil
	}
	index, err := a.pluginIndexFor(ctx, member)
	if err != nil {
		return nil, err
	}
	// A copy that no app is using can change without anyone noticing.
	if at, found := index.choose(install.Name, 0); !found || at.install.ID != install.ID {
		return nil, nil
	}
	var out []wire.PluginAffectedApp
	for _, at := range index.all {
		if at.manifest.App == nil {
			continue
		}
		for _, dep := range at.manifest.Dependencies {
			if dep.Plugin != install.Name {
				continue
			}
			item := wire.PluginAffectedApp{InstallID: at.install.ID, Name: wire.LocalText(at.manifest.DisplayName), Effect: "blocked"}
			if dep.Optional {
				item.Effect = "limited"
			}
			current, err := install.manifest()
			if err != nil {
				return nil, err
			}
			for _, tool := range dep.Tools {
				// Under a new prefix every tool the app declared is renamed.
				if next != nil && next.ToolPrefix == install.ToolPrefix {
					if definition, kept := next.Tools[tool]; kept && !definition.Internal && len(next.Dependencies) == 0 {
						continue
					}
				}
				item.LostTools = append(item.LostTools, toolLabel(current, tool))
			}
			if next == nil || len(item.LostTools) > 0 {
				out = append(out, item)
			}
		}
	}
	slices.SortFunc(out, func(x, y wire.PluginAffectedApp) int { return cmp.Compare(x.InstallID, y.InstallID) })
	return out, nil
}

// affectedGrew reports whether now holds an app, or a harsher effect, that the
// person confirming was not shown.
func affectedGrew(shown, now []wire.PluginAffectedApp) bool {
	for _, app := range now {
		if !slices.ContainsFunc(shown, func(old wire.PluginAffectedApp) bool {
			return old.InstallID == app.InstallID && (old.Effect == app.Effect || old.Effect == "blocked")
		}) {
			return true
		}
	}
	return false
}

// addDependencyView fills in what an app needs and which apps need this plugin.
// A failed read leaves them out rather than failing the whole plugin.
func (a *App) addDependencyView(ctx context.Context, member string, install addonInstall, manifest *addon.Manifest, view *wire.PluginView) {
	ctx = withPluginIndexIfAbsent(ctx)
	if manifest.App != nil {
		if states, err := a.dependencyStates(ctx, member, manifest); err == nil {
			view.Dependencies, view.AppState = states, appDependencyState(states)
		}
	}
	if used, err := a.affectedApps(ctx, member, install, nil); err == nil {
		view.UsedBy = used
	}
	a.fillDiffDependencies(ctx, member, view.AvailableDiff, nil)
}

func withPluginIndexIfAbsent(ctx context.Context) context.Context {
	if ctx.Value(pluginIndexKey{}) != nil {
		return ctx
	}
	return withPluginIndex(ctx)
}

// fillDiffDependencies gives a diff's dependencies their names and states for
// this member. It runs when the diff is read, so a stored diff carries nothing
// about any one member. Without the next manifest, tools are not compared.
func (a *App) fillDiffDependencies(ctx context.Context, member string, diff *wire.PluginDiff, next *addon.Manifest) {
	if diff == nil || len(diff.DependenciesAdded)+len(diff.DependenciesChanged)+len(diff.DependenciesRemoved) == 0 {
		return
	}
	index, err := a.pluginIndexFor(ctx, member)
	if err != nil {
		return
	}
	for _, list := range [][]wire.PluginDependency{diff.DependenciesAdded, diff.DependenciesChanged} {
		for i := range list {
			dep := addon.Dependency{Plugin: list[i].Plugin, MinVersion: list[i].MinVersion, Optional: list[i].Optional,
				Purpose: addon.LocalText(list[i].Purpose)}
			if next != nil {
				for _, declared := range next.Dependencies {
					if declared.Plugin == dep.Plugin {
						dep = declared
					}
				}
			}
			probe := &addon.Manifest{Extension: addon.Extension{Dependencies: []addon.Dependency{dep}}}
			if states, _, err := a.dependencyStatesFrom(ctx, member, probe, 0); err == nil {
				list[i] = states[0]
			}
		}
	}
	// The diff names a removed dependency by its plugin name.
	for i, name := range diff.DependenciesRemoved {
		diff.DependenciesRemoved[i] = a.pluginName(ctx, index, name.EN)
	}
}

// addonPlan is what installing an app would do about its dependencies.
type addonPlan struct {
	states   []wire.PluginDependency
	installs []pluginAt
	steps    []wire.PluginPlanStep
	affected []wire.PluginAffectedApp
	// targets are the checked releases to install or update, by plugin.
	targets map[string]addonTargetRelease
	// hash is what a person confirms; empty without dependencies.
	hash string
}

// addonTargetRelease is the release a step was judged by, or why it cannot be had.
type addonTargetRelease struct {
	candidate addonCandidate
	hash      string
	err       error
}

// dependencyPlan is what installing an app would do about its dependencies for
// everyone in the target scope, and which apps would lose a tool to the updates.
// A detail that cannot be read now fails the whole plan: half a plan is never shown.
func (a *App) dependencyPlan(ctx context.Context, member string, scope wire.MCPSource, m *addon.Manifest) (addonPlan, error) {
	plan := addonPlan{targets: make(map[string]addonTargetRelease)}
	var err error
	plan.states, plan.installs, err = a.dependencyStatesFrom(ctx, member, m, mcpScopeRank(scope))
	if err == nil {
		err = cmp.Or(nestedInstalled(plan.installs), unconfirmedDependency(plan.states, plan.installs))
	}
	if err != nil || len(m.Dependencies) == 0 {
		return plan, err
	}
	add := func(dep wire.PluginDependency, action string) {
		plan.steps = append(plan.steps, wire.PluginPlanStep{Plugin: dep.Plugin, Action: action, Optional: dep.Optional})
	}
	// keep records what was judged, and passes on only "could not be read".
	keep := func(plugin string, target addonTargetRelease) error {
		var problem addonProblem
		if errors.As(target.err, &problem) && problem.Code == "plugin_unavailable" {
			return target.err
		}
		if target.err == nil {
			target.hash = target.candidate.preview(addonInstallInput{}).PreviewHash
		}
		plan.targets[plugin] = target
		return nil
	}
	for i, dep := range plan.states {
		at := plan.installs[i]
		switch dep.State {
		case "missing":
			add(dep, "install")
			candidate, err := a.readAddonDetail(ctx, addonInstallInput{Name: dep.Plugin, Scope: scope, actor: member})
			if err == nil && len(candidate.Manifest.Dependencies) > 0 {
				return plan, nestedProblem(dep.Plugin)
			}
			connects := err == nil && candidate.Manifest.TakesConnection()
			if err == nil && newerAddonVersion(dep.MinVersion, candidate.Manifest.Version) {
				err = a.dependencyTooOld(ctx, dep, "")
			}
			if err := keep(dep.Plugin, addonTargetRelease{candidate: candidate, err: err}); err != nil {
				return plan, err
			}
			if connects {
				add(dep, "connect")
			}
		case "outdated":
			candidate, diff, err := a.addonUpdateCandidate(ctx, member, at.install, at.manifest, "", false)
			if err == nil && (newerAddonVersion(dep.MinVersion, candidate.Manifest.Version) ||
				!newerAddonVersion(candidate.Manifest.Version, at.install.Version)) {
				err = a.dependencyTooOld(ctx, dep, at.install.Version)
			}
			if err := keep(dep.Plugin, addonTargetRelease{candidate: candidate, err: err}); err != nil {
				return plan, err
			}
			switch {
			case err != nil:
				add(dep, "upgrade") // installing reports why
			case diff.Widens():
				add(dep, "update_first")
			default:
				add(dep, "upgrade")
				lost, err := a.affectedApps(ctx, member, at.install, candidate.Manifest)
				if err != nil {
					return plan, err
				}
				plan.affected = mergeAffected(plan.affected, lost)
			}
		case "disabled", "failed":
			add(dep, "enable")
		case "not_connected":
			add(dep, "connect")
		}
	}
	plan.hash = plan.digest()
	return plan, nil
}

// dependencyTooOld says why the directory has nothing new enough.
func (a *App) dependencyTooOld(ctx context.Context, dep wire.PluginDependency, installed string) error {
	if needCore := a.dependencyCoreNeed(ctx, dep.Plugin, dep.MinVersion, installed); needCore != "" {
		return addonProblem{Code: "plugin_protocol_unsupported", NeedCore: needCore}
	}
	return addonProblem{Code: "plugin_dependency_unavailable"}
}

// digest covers each change, the apps that lose something and the exact release
// of each dependency. Connecting an account is left out: installing never does it.
func (p addonPlan) digest() string {
	var covered []string
	for _, step := range p.steps {
		if step.Action == "connect" {
			continue
		}
		target, code := p.targets[step.Plugin], ""
		if target.err != nil {
			code = mcpFailureCode(target.err)
		}
		covered = append(covered, step.Plugin, step.Action, strconv.FormatBool(step.Optional), code)
		if target.err == nil && target.candidate.Manifest != nil {
			covered = append(covered, target.candidate.Manifest.Version, target.hash)
		}
	}
	for _, app := range p.affected {
		covered = append(covered, app.InstallID, app.Effect)
	}
	raw, _ := json.Marshal(covered)
	return opsDigest(raw)
}

// confirmAddonPlan works the plan out again before anything changes. What cannot
// be done is said first, as it is clearer than "look again".
func (a *App) confirmAddonPlan(ctx context.Context, member string, scope wire.MCPSource, m *addon.Manifest, shown string) (addonPlan, error) {
	ctx, cancel := context.WithTimeout(ctx, addonLookWait)
	defer cancel()
	plan, err := a.dependencyPlan(ctx, member, scope, m)
	if err == nil {
		err = plan.refused()
	}
	if err == nil && plan.hash != shown {
		err = addonProblem{Code: "plugin_preview_stale"}
	}
	return plan, err
}

// refused is a required dependency that installing cannot bring up.
func (p addonPlan) refused() error {
	for _, step := range p.steps {
		if step.Action == "update_first" && !step.Optional {
			return updateFirstProblem(step.Plugin)
		}
	}
	for _, dep := range p.states {
		if !dep.Optional && (dep.State == "not_in_catalog" || dep.State == "untrusted") {
			return addonProblem{Code: "plugin_dependency_unavailable", Field: "dependencies." + dep.Plugin}
		}
	}
	return nil
}

// mergeAffected adds up what several updates take from each app.
func mergeAffected(all, more []wire.PluginAffectedApp) []wire.PluginAffectedApp {
	for _, app := range more {
		i := slices.IndexFunc(all, func(old wire.PluginAffectedApp) bool { return old.InstallID == app.InstallID })
		if i < 0 {
			all = append(all, app)
			continue
		}
		if app.Effect == "blocked" {
			all[i].Effect = app.Effect
		}
		all[i].LostTools = append(all[i].LostTools, app.LostTools...)
	}
	slices.SortFunc(all, func(x, y wire.PluginAffectedApp) int { return cmp.Compare(x.InstallID, y.InstallID) })
	return all
}

func nestedProblem(plugin string) error {
	return addonProblem{Code: "plugin_dependency_nested", Field: "dependencies." + plugin}
}

// nestedInstalled refuses an installed dependency that has dependencies of its
// own: apps never nest, so none of its tools could ever be called.
func nestedInstalled(installs []pluginAt) error {
	for _, at := range installs {
		if at.manifest != nil && trustedPlugin(at.install.Source) && len(at.manifest.Dependencies) > 0 {
			return nestedProblem(at.install.Name)
		}
	}
	return nil
}

func updateFirstProblem(plugin string) error {
	return addonProblem{Code: "plugin_dependency_update_first", Field: "dependencies." + plugin}
}

// describeDependencies adds what an app needs and what installing it would do.
func (a *App) describeDependencies(ctx context.Context, member string, scope wire.MCPSource, manifest *addon.Manifest, out *wire.PluginInstallPreview) error {
	a.nameAppReach(ctx, out.Permissions.Reach)
	if len(manifest.Dependencies) == 0 {
		return nil
	}
	plan, err := a.dependencyPlan(withPluginIndex(ctx), member, scope, manifest)
	if err != nil {
		return err
	}
	states := plan.states
	out.Dependencies, out.Plan, out.AffectedApps, out.PlanHash = states, plan.steps, plan.affected, plan.hash
	out.Listing.Dependencies = slices.Clone(out.Listing.Dependencies)
	for i := range out.Listing.Dependencies {
		out.Listing.Dependencies[i].Name = states[i].Name
	}
	return nil
}

// planChangesPlugins reports whether a plan installs, updates or enables
// anything, which the person has to see and confirm.
func planChangesPlugins(plan []wire.PluginPlanStep) bool {
	return slices.ContainsFunc(plan, func(step wire.PluginPlanStep) bool { return step.Action != "connect" })
}

// planGrew reports whether installing now would change a plugin the card did
// not list.
func planGrew(shown, now []wire.PluginPlanStep) bool {
	return slices.ContainsFunc(now, func(step wire.PluginPlanStep) bool {
		return step.Action != "connect" && !slices.Contains(shown, step)
	})
}

func (input addonInstallInput) withDependencies() bool {
	return input.WithDependencies == nil || *input.WithDependencies
}

// installDependencies brings an app's dependencies up one by one as the
// confirmed plan says, each in its own transaction. A required one that fails
// stops there: what is installed stays, and stopped tells the caller to leave
// the app out.
func (a *App) installDependencies(ctx context.Context, who mcpCaller, input addonInstallInput, m *addon.Manifest,
	runOn wire.PluginRunOn, plan addonPlan) (steps []wire.PluginStep, stopped bool, err error) {
	// An update that needs its own confirmation stops everything before the first step.
	for _, step := range plan.steps {
		if step.Action == "update_first" && !step.Optional {
			return nil, false, updateFirstProblem(step.Plugin)
		}
	}
	for i, dep := range plan.states {
		step := wire.PluginStep{Plugin: dep.Plugin, Status: "pending"}
		if slices.Contains(plan.steps, wire.PluginPlanStep{Plugin: dep.Plugin, Action: "update_first", Optional: true}) {
			step.Status = "skipped"
		} else if !stopped {
			var failure error
			step.Status, step.Code, failure = a.installDependency(ctx, who, input, runOn, dep, plan.installs[i], plan.targets[dep.Plugin])
			stopped = step.Status == "failed" && !dep.Optional
			if failure != nil && !dep.Optional {
				steps = append(steps, step)
				return steps, stopped, failure
			}
		}
		steps = append(steps, step)
	}
	return steps, stopped, nil
}

// addonPlanToRun is the plan an install carries out. A card already checked
// hands it over; the server's own default installs have nobody who confirmed
// one; an app that is installed and needs nothing done is not asked again.
func (a *App) addonPlanToRun(ctx context.Context, actor string, input addonInstallInput, m *addon.Manifest) (addonPlan, error) {
	if !input.withDependencies() {
		_, installs, err := a.dependencyStatesFrom(ctx, actor, m, mcpScopeRank(input.Scope))
		if err == nil {
			err = nestedInstalled(installs)
		}
		return addonPlan{}, err
	}
	if input.plan != nil {
		return *input.plan, nil
	}
	if len(m.Dependencies) == 0 {
		return addonPlan{}, nil
	}
	if input.defaultInstall {
		return a.dependencyPlan(ctx, actor, input.Scope, m)
	}
	plan, err := a.confirmAddonPlan(ctx, actor, input.Scope, m, input.PlanHash)
	var problem addonProblem
	if errors.As(err, &problem) && problem.Code == "plugin_preview_stale" && !planChangesPlugins(plan.steps) {
		if _, notInstalled := a.addonInstallNamed(ctx, input.Scope, input.ScopeID, m.Name); notInstalled == nil {
			return plan, nil
		}
	}
	return plan, err
}

// installDependency returns how one dependency ended: done, skipped, or failed
// with its code. A failure that names a needed core is returned itself so the
// caller can tell which core is required.
func (a *App) installDependency(ctx context.Context, who mcpCaller, app addonInstallInput, runOn wire.PluginRunOn,
	dep wire.PluginDependency, at pluginAt, target addonTargetRelease) (status, code string, failure error) {
	var err error
	switch dep.State {
	case "missing":
		if err = target.err; err == nil {
			status, err = a.addDependency(ctx, who, app, runOn, dep, target)
		}
	case "outdated":
		if err = target.err; err == nil {
			status = "done"
			_, err = a.upgradeAddon(ctx, who.member, at.install.ID, target.candidate.Manifest.Version, target.hash, false)
		}
	case "disabled", "failed":
		status = "done"
		_, err = a.setAddonState(ctx, who.member, at.install.ID, "active", nil)
	case "not_in_catalog", "untrusted":
		return "failed", "plugin_dependency_unavailable", nil
	default:
		return "skipped", "", nil
	}
	if err != nil {
		code = mcpFailureCode(err)
		var problem addonProblem
		if code == "plugin_protocol_unsupported" || errors.As(err, &problem) && problem.NeedCore != "" {
			failure = err
		}
		return "failed", code, failure
	}
	return status, "", nil
}

// addDependency installs one missing dependency, the release that was checked.
// Two apps installing the same one at once take turns, and the second finds it
// installed.
func (a *App) addDependency(ctx context.Context, who mcpCaller, app addonInstallInput, runOn wire.PluginRunOn,
	dep wire.PluginDependency, target addonTargetRelease) (string, error) {
	input := addonInstallInput{Name: dep.Plugin, Version: target.candidate.Manifest.Version, PreviewHash: target.hash,
		Scope: app.Scope, ScopeID: app.ScopeID,
		IdempotencyKey: opsDigest([]byte(app.IdempotencyKey), []byte(dep.Plugin)), actor: who.member}
	options := addonRunOptions(target.candidate)
	switch {
	case slices.Contains(options, runOn.Kind):
		input.RunOn = runOn
	case slices.Contains(options, "remote"):
		input.RunOn.Kind = "remote"
	default:
		input.RunOn.Kind = "cloud"
	}
	release, err := a.mcp.dependencyLocks.LockCtx(ctx, string(app.Scope)+"|"+app.ScopeID+"|"+dep.Plugin)
	if err != nil {
		return "", err
	}
	defer release()
	result, err := a.installAddon(ctx, who, input)
	if err == nil && result.Status == "already_installed" {
		return "skipped", nil
	}
	return "done", err
}

// incompleteInstall is the receipt of an install that stopped partway.
func incompleteInstall(steps []wire.PluginStep, app, status, code string) wire.PluginInstallResult {
	return wire.PluginInstallResult{Status: "incomplete",
		Steps: append(steps, wire.PluginStep{Plugin: app, Status: status, Code: code})}
}

// failedStepCode is why an install stopped.
func failedStepCode(steps []wire.PluginStep) string {
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].Status == "failed" {
			return steps[i].Code
		}
	}
	return "plugin_dependency_unavailable"
}

// keptPlugins names the dependencies that stay after their app is removed.
func (a *App) keptPlugins(ctx context.Context, member, id string) []wire.LocalText {
	install, err := a.addons.getInstall(ctx, id)
	if err != nil {
		return nil
	}
	manifest, err := install.manifest()
	if err != nil {
		return nil
	}
	states, err := a.dependencyStates(ctx, member, manifest)
	if err != nil {
		return nil
	}
	var names []wire.LocalText
	for _, dep := range states {
		if dep.InstallID != "" {
			names = append(names, dep.Name)
		}
	}
	return names
}

// dependencyLines is what a confirmation card says about other plugins and apps.
func dependencyLines(frozen addonFrozenChange) []wire.LocalText {
	lines := []wire.LocalText{}
	line := func(key string, name wire.LocalText) {
		text := func(locale agenttext.Locale, value string) string {
			return agenttext.T(locale, key, agenttext.P{"name": value})
		}
		lines = append(lines, wire.LocalText{ZH: text(agenttext.ZH, name.ZH), EN: text(agenttext.EN, cmp.Or(name.EN, name.ZH))})
	}
	if preview := frozen.Preview; preview != nil {
		for _, step := range preview.Plan {
			for _, dep := range preview.Dependencies {
				if dep.Plugin != step.Plugin {
					continue
				}
				key := "plugin.approval.dependency." + step.Action
				if step.Optional {
					key += ".optional"
				}
				line(key, dep.Name)
			}
		}
	}
	if preview := frozen.Preview; preview != nil {
		for _, permission := range preview.Permissions.App {
			line("plugin.approval.permission", permission.Name)
		}
	}
	if diff := frozen.Diff; diff != nil {
		for _, name := range diff.PermissionsAdded {
			line("plugin.approval.permission_added", name)
		}
	}
	if len(frozen.Affected) > 0 {
		var zh, en []string
		for _, app := range frozen.Affected {
			zh, en = append(zh, app.Name.ZH), append(en, cmp.Or(app.Name.EN, app.Name.ZH))
		}
		line("plugin.approval.affected", wire.LocalText{ZH: strings.Join(zh, "、"), EN: strings.Join(en, ", ")})
	}
	return lines
}

// frozenDependencies keeps only what a card shows of a dependency. Its state
// changes on its own, and a repeated request has to find the same card.
func frozenDependencies(states []wire.PluginDependency) []wire.PluginDependency {
	out := make([]wire.PluginDependency, 0, len(states))
	for _, dep := range states {
		out = append(out, wire.PluginDependency{Plugin: dep.Plugin, Name: dep.Name, Optional: dep.Optional})
	}
	return out
}

// changeAffects lists the apps a confirmed change would touch.
func (a *App) changeAffects(ctx context.Context, member, op string, change addonChangeInput, install addonInstall,
	manifest, next *addon.Manifest) ([]wire.PluginAffectedApp, error) {
	switch {
	case op == addonUninstallOp, op == addonSetStateOp && change.State == "disabled":
		return a.affectedApps(ctx, member, install, nil)
	case op == addonUpgradeOp:
		if next == nil {
			candidate, _, err := a.addonUpdateCandidate(ctx, member, install, manifest, change.Version, false)
			if err != nil {
				return nil, err
			}
			next = candidate.Manifest
		}
		return a.affectedApps(ctx, member, install, next)
	}
	return nil, nil
}

// confirmationStale reports a card that no longer says what running it would
// do. A plan it worked out is handed to the install. What cannot be read now is
// an error: nothing runs unchecked.
func (a *App) confirmationStale(ctx context.Context, member, op string, frozen addonFrozenChange) (*addonPlan, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, addonLookWait)
	defer cancel()
	if input := frozen.Install; input != nil && frozen.Preview != nil && input.withDependencies() {
		request := *input
		request.actor = member
		candidate, err := a.readAddonDetail(ctx, request)
		var problem addonProblem
		if errors.As(err, &problem) && problem.Code == "plugin_unavailable" {
			return nil, false, err
		}
		if err != nil || len(candidate.Manifest.Dependencies) == 0 {
			return nil, false, nil // installing reports why
		}
		if input.PlanHash != "" {
			plan, err := a.confirmAddonPlan(ctx, member, input.Scope, candidate.Manifest, input.PlanHash)
			if errors.As(err, &problem) && problem.Code == "plugin_preview_stale" {
				return nil, true, nil
			}
			return &plan, false, err
		}
		// compat: T-49 (scripts/guards/transitions.md) — a card opened before plans had a confirmation value.
		plan, err := a.dependencyPlan(ctx, member, input.Scope, candidate.Manifest)
		return &plan, planGrew(frozen.Preview.Plan, plan.steps) || affectedGrew(frozen.Affected, plan.affected), err
	}
	if frozen.Change == nil || op == addonDisconnectOp {
		return nil, false, nil
	}
	install, _, manifest, err := a.getAddon(ctx, member, frozen.Change.InstallID, false)
	if err != nil {
		return nil, false, nil // applying the change reports why
	}
	affected, err := a.changeAffects(ctx, member, op, *frozen.Change, install, manifest, nil)
	return nil, affectedGrew(frozen.Affected, affected), err
}

// auditDependencyBlocked records an app's call refused because the plugin behind
// it is not ready.
func (a *App) auditDependencyBlocked(actor string, app *appIdentity, tool, view string, dep wire.PluginDependency) {
	if a.audit == nil {
		return
	}
	display := a.appDisplayName(a.backgroundParent(), app.installID, a.accountAgentLocale(actor))
	detail, _ := json.Marshal(map[string]string{
		"appInstallId": app.installID, "app": cmp.Or(display, app.name), "tool": tool, "view": view,
		"plugin": dep.Plugin, "state": dep.State,
	})
	a.audit.Log(AuditEntry{At: time.Now().UTC(), Kind: "plugin.dependency_blocked", Actor: actor, Target: app.installID, Result: "denied", Detail: string(detail)})
}
