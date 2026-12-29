package relay

import (
	"context"
	"encoding/json"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// appIdentity is the installed application behind an application call.
type appIdentity struct {
	installID string
	name      string
	source    wire.PluginSource
	// view is the application view a call came from, for the audit.
	view string
}

// appSelfTools only ever touch the calling application itself, so an
// application from any source may use them. The flow tools read and control the
// app's own flows and runs, and save none: a saved flow is previewed with the
// account's connections. Other applications' runs are read with flow_runs only.
var appSelfTools = map[string]bool{
	sessiontools.GetAppData:     true,
	sessiontools.SetAppData:     true,
	sessiontools.GetPlugin:      true,
	sessiontools.ListFlows:      true,
	sessiontools.GetFlow:        true,
	sessiontools.PreviewFlowRun: true,
	sessiontools.RequestFlowRun: true,
	sessiontools.GetFlowRun:     true,
	sessiontools.ListFlowRuns:   true,
	sessiontools.ControlFlowRun: true,
	sessiontools.ListFlowGrants: true,
}

type appRateWindow struct {
	start time.Time
	count int
}

// Application calls are counted twice: for each member of an install, and for
// the whole install, which also protects an account the members share.
const (
	appCallsPerMember  = 120
	appCallsPerInstall = 600
)

type appRateLimiter struct {
	mu      sync.Mutex
	windows map[string]appRateWindow
	pruned  time.Time
}

// allowAppCall takes a call from the member's share first, so one member who
// has used theirs up takes nothing from the others.
func (r *appRateLimiter) allowAppCall(member, installID string, now time.Time) bool {
	return r.allow(installID+"\x00"+member, appCallsPerMember, time.Minute, now) &&
		r.allow(installID, appCallsPerInstall, time.Minute, now)
}

func (r *appRateLimiter) allow(key string, limit int, window time.Duration, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.windows == nil {
		r.windows = make(map[string]appRateWindow)
	}
	if len(r.windows) > 4096 && now.Sub(r.pruned) >= time.Minute {
		r.pruned = now
		for old, value := range r.windows {
			if now.Sub(value.start) >= window {
				delete(r.windows, old)
			}
		}
	}
	current := r.windows[key]
	if current.start.IsZero() || now.Sub(current.start) >= window {
		r.windows[key] = appRateWindow{start: now, count: 1}
		return true
	}
	if current.count >= limit {
		return false
	}
	current.count++
	r.windows[key] = current
	return true
}

// validateAddonAppManifest holds every source to the same rule: uses names the
// app's own tools and the ones about itself. What reaches further is asked for
// in permissions; LegacyOpsUse is how earlier protocols asked.
func (a *App) validateAddonAppManifest(m *addon.Manifest) error {
	if m == nil || m.App == nil {
		return nil
	}
	for _, selector := range m.App.Uses {
		name, core := strings.CutPrefix(selector, "kite:")
		if selector == "self:*" || core && appSelfTools[appCoreToolName(name)] || m.LegacyOpsUse(selector) {
			continue
		}
		tool, found := m.Tools[selector]
		if core || strings.HasPrefix(selector, "category:") || !found || tool.Internal {
			return addonProblem{Code: "plugin_app_uses_forbidden", Field: "app.uses"}
		}
	}
	return nil
}

type appToolTarget struct {
	core    bool
	service mcpService
	tool    mcpCatalogTool
	// blocked is the dependency that keeps this tool from being called now.
	blocked *wire.PluginDependency
	// permission is what the user has to have allowed to call a connected
	// operations tool.
	permission string
}

type appDispatchTarget struct {
	serviceID, installID, toolName string
}

func (a *App) expandAppUses(ctx context.Context, actor string, install addonInstall, manifest *addon.Manifest, service mcpService) (map[string]appToolTarget, error) {
	out := make(map[string]appToolTarget)
	if manifest.App == nil {
		return out, nil
	}
	e, err := a.resolveMCP(ctx, actor)
	if err != nil {
		return nil, err
	}
	ownRows := make(map[string]mcpCatalogTool)
	if rows, err := e.tools(ctx, service.ID); err != nil {
		return nil, err
	} else {
		for _, row := range rows {
			ownRows[row.Name] = row
		}
	}
	ownTool := func(name string) {
		if row, ok := ownRows[name]; ok {
			if row.Access == "blocked" || a.addonToolInternal(ctx, service, name) {
				return
			}
			out[row.ExposedName] = appToolTarget{service: service, tool: row}
			return
		}
		definition := manifest.Tools[name]
		if definition.Internal {
			return
		}
		out[install.ToolPrefix+"_"+name] = appToolTarget{
			service: service,
			tool: mcpCatalogTool{
				Name: name, ExposedName: install.ToolPrefix + "_" + name,
				Title: addOnLabel(definition.Label), Risk: definition.Risk,
				ReadOnly: definition.Risk == "read",
			},
		}
	}
	for _, selector := range manifest.App.Uses {
		switch {
		case selector == "self:*":
			names := mapsKeys(manifest.Tools)
			slices.Sort(names)
			for _, name := range names {
				if !manifest.Tools[name].Internal {
					ownTool(name)
				}
			}
		case strings.HasPrefix(selector, "kite:"):
			name := appCoreToolName(strings.TrimPrefix(selector, "kite:"))
			if appSelfTools[name] {
				out[name] = appToolTarget{core: true}
			}
		default:
			if _, found := manifest.Tools[selector]; found {
				ownTool(selector)
			}
		}
	}
	// Every application reaches these, and callToolAs alone judges them.
	for _, permission := range appPermissionTable {
		for _, name := range permission.tools {
			out[name] = appToolTarget{core: true}
		}
	}
	if err := a.expandDependencyUses(ctx, actor, manifest, out); err != nil {
		return nil, err
	}
	// After the dependencies, which the user approved by installing them.
	if slices.Contains(manifest.AppPermissions(), "ops_view") {
		a.addOpsUses(ctx, e, out)
	}
	return out, nil
}

// addOpsUses adds the tools of the connected operations plugins, each with the
// permission it takes. A name already taken stays.
func (a *App) addOpsUses(ctx context.Context, e mcpEffective, out map[string]appToolTarget) {
	for _, candidate := range e.services {
		if candidate.AddonInstallID == "" || candidate.State == "disabled" {
			continue
		}
		installed, err := a.addons.getInstall(ctx, candidate.AddonInstallID)
		// The plugin being reached, not the app: only a signed one's risk
		// labels decide which permission a tool takes.
		if err != nil || installed.Source != "official" && installed.Source != "builtin" {
			continue
		}
		man, err := installed.manifest()
		if err != nil || man.Category != "ops" || a.addonInvocationState(ctx, installed) != nil {
			continue
		}
		access, _, err := e.serviceAccess(ctx, candidate)
		if err != nil || access == "disabled" || access == "revoked" || access == "shadowed" {
			continue
		}
		tools, err := e.tools(ctx, candidate.ID)
		if err != nil {
			continue
		}
		for _, tool := range tools {
			if tool.Access == "blocked" || a.addonToolInternal(ctx, candidate, tool.Name) {
				continue
			}
			permission := "ops_act"
			if opsRisk(a.opsCurrentToolRisk(candidate, tool)) == "read" {
				permission = "ops_view"
			}
			if _, taken := out[tool.ExposedName]; !taken {
				out[tool.ExposedName] = appToolTarget{service: candidate, tool: tool, permission: permission}
			}
		}
	}
}

// expandDependencyUses adds the tools of the plugins the app depends on, by
// plugin name and source. One that is not ready is listed as blocked, so the
// refusal says why instead of calling the tool undeclared. A name already taken
// stays: the app's own tools come first, then the dependency declared earlier.
func (a *App) expandDependencyUses(ctx context.Context, actor string, manifest *addon.Manifest, out map[string]appToolTarget) error {
	ctx = withPluginIndex(ctx)
	states, installs, err := a.dependencyStatesFrom(ctx, actor, manifest, 0)
	if err != nil || len(states) == 0 {
		return err
	}
	index, err := a.pluginIndexFor(ctx, actor)
	if err != nil {
		return err
	}
	for i, dep := range manifest.Dependencies {
		at, state := installs[i], states[i]
		if state.State != "ready" {
			prefix := dep.Plugin
			if at.install.ID != "" {
				prefix = at.install.ToolPrefix
			}
			for _, name := range dep.Tools {
				if _, taken := out[prefix+"_"+name]; !taken {
					out[prefix+"_"+name] = appToolTarget{blocked: &state}
				}
			}
			continue
		}
		callable, err := a.callableTools(ctx, index, at)
		if err != nil {
			return err
		}
		for _, name := range dep.Tools {
			row := callable[name]
			if _, taken := out[row.ExposedName]; !taken {
				out[row.ExposedName] = appToolTarget{service: at.service, tool: row}
			}
		}
	}
	return nil
}

func appCoreToolName(name string) string {
	if strings.HasPrefix(name, "kite_") {
		return name
	}
	return "kite_" + name
}

func mapsKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for key := range m {
		out = append(out, key)
	}
	return out
}

func (a *App) appDisplayName(ctx context.Context, installID string, locale agenttext.Locale) string {
	if installID == "" {
		return ""
	}
	install, err := a.addons.getInstall(ctx, installID)
	if err != nil {
		return ""
	}
	manifest, err := install.manifest()
	if err != nil {
		return ""
	}
	label := manifest.DisplayName
	value := label.ZH
	if locale == agenttext.EN && label.EN != "" || value == "" {
		value = label.EN
	}
	return value
}

func (a *App) findAppByName(ctx context.Context, actor, name string) (addonInstall, *addon.Manifest, error) {
	e, err := a.resolveMCP(ctx, actor)
	if err != nil {
		return addonInstall{}, nil, err
	}
	var selected addonInstall
	var selectedManifest *addon.Manifest
	disabled := false
	rank := -1
	for _, service := range e.services {
		if service.AddonInstallID == "" || e.serviceWinners[service.Name] != service.Scope {
			continue
		}
		install, err := a.addons.getInstall(ctx, service.AddonInstallID)
		if err != nil || install.Name != name {
			continue
		}
		manifest, err := install.manifest()
		if err != nil || manifest.App == nil {
			continue
		}
		access, _, err := e.serviceAccess(ctx, service)
		if err != nil || access == "revoked" || access == "shadowed" {
			continue
		}
		if err := a.appInstallRevoked(ctx, install); err != nil {
			if _, ok := err.(addonProblem); ok {
				disabled = true
				continue
			}
			continue
		}
		if install.State == "disabled" || service.State == "disabled" {
			disabled = true
			continue
		}
		if current := mcpScopeRank(service.Scope); current > rank {
			selected, selectedManifest, rank = install, manifest, current
		}
	}
	if selected.ID == "" {
		if disabled {
			return addonInstall{}, nil, addonProblem{Code: wire.AppErrDisabled}
		}
		return addonInstall{}, nil, addonProblem{Code: wire.AppErrNotFound}
	}
	return selected, selectedManifest, nil
}

func (a *App) openAppTool(ctx context.Context, actor, name, subpath string, query map[string]string) (gin.H, error) {
	install, manifest, err := a.findAppByName(ctx, actor, name)
	if err != nil {
		return nil, err
	}
	if subpath == "" {
		subpath = "/"
	}
	if !strings.HasPrefix(subpath, "/") || path.Clean(subpath) != subpath || strings.Contains(subpath, "..") ||
		strings.ContainsAny(subpath, "?#\\") {
		return nil, addonProblem{Code: "mcp_input_invalid", Field: "path"}
	}
	locale := a.accountAgentLocale(actor)
	title := ""
	for _, view := range manifest.App.Views {
		if view.Name == manifest.App.Entry {
			title = view.Title.ZH
			if locale == agenttext.EN && view.Title.EN != "" || title == "" {
				title = view.Title.EN
			}
			break
		}
	}
	if title == "" {
		title = manifest.DisplayName.ZH
		if locale == agenttext.EN && manifest.DisplayName.EN != "" || title == "" {
			title = manifest.DisplayName.EN
		}
	}
	address := "/apps/" + url.PathEscape(install.Name)
	if subpath != "/" {
		address += subpath
	}
	if len(query) > 0 {
		values := url.Values{}
		for key, value := range query {
			values.Set(key, value)
		}
		address += "?" + values.Encode()
	}
	out := gin.H{"url": address, "title": title}
	states, err := a.dependencyStates(ctx, actor, manifest)
	if err != nil {
		return nil, err
	}
	if state := appDependencyState(states); state != "ready" {
		out["appState"] = state
		out["dependencies"] = slices.DeleteFunc(states, func(dep wire.PluginDependency) bool { return dep.State == "ready" })
	}
	return out, nil
}

func (a *App) auditAppUndeclared(actor string, app *appIdentity, name, view string) {
	if a.audit == nil {
		return
	}
	display := a.appDisplayName(a.backgroundParent(), app.installID, a.accountAgentLocale(actor))
	if display == "" {
		display = app.name
	}
	detail, _ := json.Marshal(map[string]string{
		"appInstallId": app.installID, "app": display, "tool": name, "view": view,
	})
	a.audit.Log(AuditEntry{At: time.Now().UTC(), Kind: "app.call_undeclared", Actor: actor, Target: app.installID, Result: "denied", Detail: string(detail)})
}

// appCallPermission reads the manifest and live grants on every call and picks
// the permission that opens name. When both action_files and action_insights
// are declared, a tool opened by both prefers action_insights; with only
// action_files allowed it stays on the linked-work path.
func (a *App) appCallPermission(ctx context.Context, actor string, app *appIdentity, name string, permissions []string) (string, error) {
	install, err := a.addons.getInstall(ctx, app.installID)
	if err != nil {
		return "", err
	}
	manifest, err := install.manifest()
	if err != nil {
		return "", err
	}
	asked := askedPermissions(manifest)
	declared := make([]string, 0, len(permissions))
	for _, permission := range permissions {
		if slices.Contains(asked, permission) {
			declared = append(declared, permission)
		}
	}
	if len(declared) == 0 {
		a.auditAppUndeclared(actor, app, name, app.view)
		return "", addonProblem{Code: wire.AppErrToolUndeclared}
	}
	allowed := map[string]bool{}
	for _, permission := range declared {
		ok, err := a.appPermissionAllowed(ctx, actor, app.installID, permission)
		if err != nil {
			return "", err
		}
		allowed[permission] = ok
	}
	for _, preferred := range []string{"action_insights", "action_files"} {
		if slices.Contains(declared, preferred) && allowed[preferred] {
			return preferred, nil
		}
	}
	for _, permission := range declared {
		if allowed[permission] {
			return permission, nil
		}
	}
	chosen := declared[0]
	if slices.Contains(declared, "action_files") {
		chosen = "action_files"
	}
	return "", addonProblem{Code: wire.AppErrPermissionRequired, Permission: chosen}
}

func (a *App) callToolAs(ctx context.Context, actor string, app *appIdentity, name string, raw json.RawMessage) (any, error) {
	who := mcpCaller{member: actor, attended: true, via: "app", app: app, en: a.accountAgentLocale(actor) == agenttext.EN}
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	if permissions := appToolPermissions(name); len(permissions) > 0 && app != nil {
		permission, err := a.appCallPermission(ctx, actor, app, name, permissions)
		if err != nil {
			return nil, err
		}
		if !appOpsPermission(permission) {
			return a.callAppPermissionTool(ctx, actor, app, name, permission, raw)
		}
		// Allowed, it is the same call anyone else makes.
	}
	switch {
	case sessiontools.IsFlow(name):
		if !a.opsEnabled() {
			return nil, mcpFailure("mcp_feature_off", "")
		}
		return a.callFlowTool(ctx, who, name, raw)
	case sessiontools.IsOps(name):
		if !a.opsEnabled() {
			return nil, mcpFailure("mcp_feature_off", "")
		}
		return a.callOpsTool(ctx, who, name, raw)
	case sessiontools.IsPluginTool(name) && !sessiontools.IsPluginChange(name):
		if a.pluginToolUnavailable(name) {
			return nil, mcpFailure("mcp_tool_unknown", "")
		}
		return a.callAddonTool(ctx, who, name, raw)
	case sessiontools.CloudServerToolScope(name) != "":
		if tool := a.contributedTools[name]; tool.call != nil {
			req := ext.ToolRequest{Principal: ext.Principal{Actor: actor, Kind: credentialWeb}}
			return tool.call(ctx, sessionToolCall(req, name, raw, ""))
		}
		if tool := a.gatedTools[name]; tool.call != nil {
			req := ext.ToolRequest{Principal: ext.Principal{Actor: actor, Kind: credentialWeb}}
			return tool.call(ctx, sessionToolCall(req, name, raw, ""))
		}
		return nil, mcpFailure("mcp_tool_unknown", "")
	default:
		return nil, mcpFailure("mcp_tool_unknown", "")
	}
}

func (a *App) runAppCoreCall(ctx context.Context, actor string, app *appIdentity, name string, raw json.RawMessage) (json.RawMessage, string, error) {
	result, err := a.callToolAs(ctx, actor, app, name, raw)
	if err != nil {
		return nil, mcpFailureCode(err), err
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil, "mcp_upstream_error", err
	}
	reply, _ := json.Marshal(gin.H{"content": []gin.H{{"type": "text", "text": string(encoded)}}})
	return reply, "", nil
}

func appIdentityOf(install addonInstall) *appIdentity {
	return &appIdentity{installID: install.ID, name: install.Name, source: install.Source}
}

func appCallDeniedCode(denied *wire.MCPServicesDenied) string {
	if denied == nil || denied.Code == "" {
		return wire.AppErrToolFailed
	}
	return denied.Code
}
