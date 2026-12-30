package relay

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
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
	"github.com/lumenlanai/kite/kit/digest"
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
	// Every application reaches these; runAppCoreCall judges them.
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

// errAppMustAsk is returned by an own_card tool to the application write bridge
// when it judged it needs no own card. Nothing has been written yet; the bridge
// turns the call into an application app_action card instead.
var errAppMustAsk = errors.New("app_must_ask")

func appIsThirdParty(source wire.PluginSource) bool {
	return source != "official" && source != "builtin"
}

// appWriteKey names one application write idempotently. The install ID is part
// of it, so two applications sharing the user's identity never share a card.
func appWriteKey(installID, requestKey string) string {
	if strings.TrimSpace(requestKey) == "" {
		return ""
	}
	return digest.JSON([]string{installID, requestKey})
}

func appWriteMap(raw json.RawMessage) map[string]json.RawMessage {
	if len(raw) == 0 {
		return map[string]json.RawMessage{}
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil
	}
	return fields
}

// appWriteWithKey overrides an idempotencyKey the application put in its own
// arguments. It does not add the field to tools whose schema does not take it.
func appWriteWithKey(raw json.RawMessage, key string) json.RawMessage {
	if strings.TrimSpace(key) == "" {
		return raw
	}
	fields := appWriteMap(raw)
	if fields == nil {
		return raw
	}
	if _, ok := fields["idempotencyKey"]; !ok {
		return raw
	}
	encoded, _ := json.Marshal(key)
	fields["idempotencyKey"] = encoded
	out, err := json.Marshal(fields)
	if err != nil {
		return raw
	}
	return out
}

// appWriteArgsWithKey returns args with idempotencyKey set to key. Route bridges
// call it before handing arguments to a tool that takes an idempotency key.
func appWriteArgsWithKey(raw json.RawMessage, key string) json.RawMessage {
	if strings.TrimSpace(key) == "" {
		return raw
	}
	fields := appWriteMap(raw)
	if fields == nil {
		fields = map[string]json.RawMessage{}
	}
	encoded, _ := json.Marshal(key)
	fields["idempotencyKey"] = encoded
	out, err := json.Marshal(fields)
	if err != nil {
		return raw
	}
	return out
}

// appAuditDetail appends the application bridge marker to a business audit
// detail while the caller runs inside an application write context. Route
// bridges use it so the original audit entry names the install.
func appAuditDetail(ctx context.Context, detail string) string {
	cred, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential)
	if !ok || cred.App == nil || cred.App.InstallID == "" {
		return detail
	}
	return appAuditDetailForInstall(detail, cred.App.InstallID)
}

func appAuditDetailForInstall(detail, installID string) string {
	if strings.TrimSpace(installID) == "" {
		return detail
	}
	suffix := "via=app install=" + installID
	if strings.TrimSpace(detail) == "" {
		return suffix
	}
	return detail + " " + suffix
}

func (w appWriteCall) auditDetail(detail string) string {
	if w.app == nil || w.app.installID == "" {
		return detail
	}
	return appAuditDetailForInstall(detail, w.app.installID)
}

// appWriteTakesKey names the write tools whose handlers read an idempotencyKey
// from their arguments (directly, or via consentToolInput which strips it). For
// them the bridge puts its own key into the arguments and overrides whatever
// the application sent; tools whose schema takes no such field keep their args.
var appWriteTakesKey = map[string]bool{
	sessiontools.WriteRule:                   true,
	sessiontools.UpdateRule:                  true,
	sessiontools.MergeRules:                  true,
	sessiontools.RetireRule:                  true,
	sessiontools.RestoreRule:                 true,
	"kite_create_container":                  true,
	"kite_restore_storage_items":             true,
	sessiontools.PutActionDoc:                true,
	sessiontools.LaunchAction:                true,
	sessiontools.ResumeAction:                true,
	sessiontools.EndAction:                   true,
	sessiontools.UpdateActionDossier:         true,
	sessiontools.SetActionConcurrency:        true,
	sessiontools.SetActionDefaults:           true,
	sessiontools.SetActionTodoState:          true,
	sessiontools.ReplyActionTodo:             true,
	sessiontools.ProposeActionCriteriaChange: true,
}

func (a *App) appBridgeTitle(ctx context.Context, actor string, app *appIdentity) string {
	title := a.appDisplayName(ctx, app.installID, a.accountAgentLocale(actor))
	if title == "" {
		title = app.name
	}
	return title
}

// appBridgeCredential builds the application's own agent identity: the owner's
// data, with App set and ClientID empty (external OAuth applications keep their
// dossierActorApp rules unchanged).
func (a *App) appBridgeCredential(ctx context.Context, actor string, app *appIdentity, permission, title string, thirdParty, askFirst bool) agentCredential {
	_ = ctx
	return agentCredential{
		ID: "user:" + actor, Owner: actor, Scopes: agentScopes,
		App: &ext.AppBridge{InstallID: app.installID, Permission: permission, Title: title, ThirdParty: thirdParty, AskFirst: askFirst},
	}
}

func (a *App) appWriteCaller(ctx context.Context, actor string, app *appIdentity, permission, title string, thirdParty, askFirst bool) (agentCredential, context.Context) {
	cred := a.appBridgeCredential(ctx, actor, app, permission, title, thirdParty, askFirst)
	return cred, withSessionToolAgent(ctx, cred)
}

func appOwnCardDecisionID(result any) (string, bool) {
	if result == nil {
		return "", false
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return "", false
	}
	var v struct {
		Status      string   `json:"status"`
		DecisionID  string   `json:"decisionId"`
		DecisionIDs []string `json:"decisionIds"`
	}
	if json.Unmarshal(raw, &v) != nil || v.Status != "user_decision_required" {
		return "", false
	}
	id := v.DecisionID
	if id == "" && len(v.DecisionIDs) > 0 {
		id = v.DecisionIDs[0]
	}
	return id, id != ""
}

func appResultHasDecisionID(result any) bool {
	if result == nil {
		return false
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return false
	}
	var v struct {
		DecisionID  string   `json:"decisionId"`
		DecisionIDs []string `json:"decisionIds"`
	}
	if json.Unmarshal(raw, &v) != nil {
		return false
	}
	return v.DecisionID != "" || len(v.DecisionIDs) > 0
}

func appNeedsConfirmationReply(id string) wire.AppCallReply {
	return wire.AppCallReply{
		Status: "needs_confirmation", CallID: id,
		Decision: &wire.OpsNeedsConfirmation{Status: "needs_confirmation", CallID: id, DecisionIDs: []string{id}},
	}
}

func appActionSubjectText(variant, subject string) string {
	subject = strings.TrimSpace(subject)
	switch {
	case strings.HasPrefix(variant, "container_"):
		if subject != "" {
			return agenttext.T(agenttext.ZH, "approval.subject.container", agenttext.P{"name": subject})
		}
		return agenttext.T(agenttext.ZH, "approval.subject.container_any", nil)
	case strings.HasPrefix(variant, "debug_"):
		if subject != "" {
			return agenttext.T(agenttext.ZH, "approval.subject.debug", agenttext.P{"name": subject})
		}
		return agenttext.T(agenttext.ZH, "approval.subject.debug_any", nil)
	case variant == appActionDispatchPolicy || strings.HasPrefix(variant, "rule_"):
		return ""
	default:
		if subject != "" {
			return agenttext.T(agenttext.ZH, "approval.subject.action", agenttext.P{"name": subject})
		}
		return agenttext.T(agenttext.ZH, "approval.subject.action_any", nil)
	}
}

func appActionQuestion(face appCardFace) string {
	return approvalAsk(approvalAppAction, face.Variant, agenttext.P{"subject": appActionSubjectText(face.Variant, face.Subject)})
}

func (a *App) auditAppWrite(actor string, app *appIdentity, tool, permission string, class appWriteClass, result string) {
	if a.audit == nil || app == nil {
		return
	}
	detail, _ := json.Marshal(map[string]string{
		"appInstallId": app.installID, "app": app.name, "permission": permission, "class": string(class),
	})
	a.audit.Log(AuditEntry{At: time.Now().UTC(), Kind: AuditAppWrite, Actor: actor, Target: tool, Result: result, Detail: string(detail)})
}

// auditAppWriteDenied records a refused call to a recognised write tool (for
// example while its install is disabled or the caller is rate limited).
func (a *App) auditAppWriteDenied(actor string, app *appIdentity, manifest *addon.Manifest, tool string) {
	if app == nil {
		return
	}
	permissions := appToolPermissions(tool)
	class, write := appToolWriteClassOf(tool)
	if len(permissions) == 0 || !write {
		return
	}
	permission := permissions[0]
	if manifest != nil {
		asked := askedPermissions(manifest)
		for _, candidate := range permissions {
			if slices.Contains(asked, candidate) {
				permission = candidate
				break
			}
		}
	}
	a.auditAppWrite(actor, app, tool, permission, class, "denied")
}

func (a *App) auditApprovalAppWrite(ap actionApproval, outcome actionApprovalOutcome) {
	app := ap.Payload.App
	if app == nil {
		return
	}
	result := ""
	switch outcome.Status {
	case "applied", "started":
		result = "ok"
	case "unknown":
		result = "unknown"
	case "failed", "declined", "withdrawn", "expired":
		result = "denied"
	default:
		return
	}
	class := appWriteClass("")
	if entry, ok := appWriteTable[app.Tool]; ok {
		class = entry.class
	} else if known, ok := appToolWriteClassOf(app.Tool); ok {
		class = known
	}
	thirdParty := app.ThirdParty
	source := wire.PluginSource("official")
	if thirdParty {
		source = "third_party"
	}
	a.auditAppWrite(ap.Owner, &appIdentity{installID: app.InstallID, name: app.Title, source: source}, app.Tool, app.Permission, class, result)
}

// appCallErrorCode maps an error returned by a core tool to the stable code an
// application receives. Known error types first, then the stable-code shape.
func appCallErrorCode(err error) string {
	if err == nil {
		return ""
	}
	if code, _, _ := appErrorCode(err); code != "" && code != "mcp_upstream_error" {
		return code
	}
	var he hintedError
	if errors.As(err, &he) && he.code != "" {
		return he.code
	}
	var rule *ruleError
	if errors.As(err, &rule) && rule.code != "" {
		return rule.code
	}
	var storage *storageFileError
	if errors.As(err, &storage) && storage.Code != "" {
		return storage.Code
	}
	var failure mcpError
	if errors.As(err, &failure) && failure.code != "" {
		return failure.code
	}
	var addonErr addonProblem
	if errors.As(err, &addonErr) && addonErr.Code != "" {
		return addonErr.Code
	}
	if msg := err.Error(); stableCodeShape.MatchString(msg) {
		return msg
	}
	return "mcp_upstream_error"
}

func appFailureReply(err error) wire.AppCallReply {
	if err == nil {
		err = errors.New("mcp_tool_failed")
	}
	code := appCallErrorCode(err)
	_, field, reason := appErrorCode(err)
	result := appFailureResult(err)
	if len(result) == 0 {
		detail := gin.H{"code": code}
		if field != "" {
			detail["field"] = field
		}
		if reason != "" {
			detail["reason"] = reason
		}
		if raw := toolArgumentDetail(err); len(raw) > 0 {
			detail["detail"] = json.RawMessage(raw)
		}
		result, _ = json.Marshal(gin.H{
			"isError": true, "content": []gin.H{{"type": "text", "text": code}}, "structuredContent": detail,
		})
	}
	return wire.AppCallReply{Status: "failed", Code: code, Result: result, Detail: appErrorDetail(err)}
}

func appToolDoneReply(result any) wire.AppCallReply {
	encoded, err := json.Marshal(result)
	if err != nil {
		return appFailureReply(err)
	}
	reply, _ := json.Marshal(gin.H{"content": []gin.H{{"type": "text", "text": string(encoded)}}})
	return wire.AppCallReply{Status: "done", Result: reply}
}

// appCallPermission picks which permission a call is judged by. It returns the
// first permission the application declared for this tool whose live grant is
// allowed; when none is allowed it returns the first declared one so the
// permission check reports app_permission_required. A tool the application
// never declared is refused as undeclared and audited.
func appPermissionPriority(permission string) int {
	switch {
	case permission == "action_files":
		return 0
	case permission == "action_insights" || appManagePermission(permission):
		return 2
	default:
		return 1
	}
}

func (a *App) appCallPermission(ctx context.Context, actor string, app *appIdentity, tool string) (string, error) {
	if app == nil {
		return "", addonProblem{Code: wire.AppErrToolUndeclared}
	}
	permissions := appToolPermissions(tool)
	if len(permissions) == 0 {
		a.auditAppUndeclared(actor, app, tool, app.view)
		return "", addonProblem{Code: wire.AppErrToolUndeclared}
	}
	install, err := a.addons.getInstall(ctx, app.installID)
	if err != nil {
		return "", err
	}
	manifest, err := install.manifest()
	if err != nil {
		return "", err
	}
	asked := askedPermissions(manifest)
	declared := slices.DeleteFunc(slices.Clone(permissions), func(permission string) bool {
		return !slices.Contains(asked, permission)
	})
	if len(declared) == 0 {
		a.auditAppUndeclared(actor, app, tool, app.view)
		return "", addonProblem{Code: wire.AppErrToolUndeclared}
	}
	ordered := slices.Clone(declared)
	slices.SortStableFunc(ordered, func(left, right string) int {
		return cmp.Compare(appPermissionPriority(right), appPermissionPriority(left))
	})
	for _, permission := range ordered {
		allowed, err := a.appPermissionAllowed(ctx, actor, app.installID, permission)
		if err != nil {
			return "", err
		}
		if allowed {
			return permission, nil
		}
	}
	return declared[0], nil
}

func (a *App) callAppBoundTool(ctx context.Context, actor string, app *appIdentity, permission, name string, raw json.RawMessage) (any, error) {
	who := mcpCaller{member: actor, attended: true, via: "app", app: app, en: a.accountAgentLocale(actor) == agenttext.EN}
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	if permission != "" && !appOpsPermission(permission) {
		return a.callAppPermissionTool(ctx, actor, app, name, permission, raw)
	}
	if permission != "" {
		if err := a.checkAppPermission(ctx, actor, app, name, permission); err != nil {
			return nil, err
		}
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

func (a *App) callAppUserRead(ctx context.Context, actor string, app *appIdentity, permission, name string, raw json.RawMessage) (any, error) {
	if a.containerProduct.CallTool == nil && sessiontools.IsContainer(name) && sessiontools.IsContainerRead(name) {
		return nil, mcpFailure("mcp_tool_unknown", "")
	}
	title := a.appBridgeTitle(ctx, actor, app)
	cred, ctx := a.appWriteCaller(ctx, actor, app, permission, title, appIsThirdParty(app.source), false)
	return a.agentToolCall(ctx, cred, name, raw)
}

func (a *App) callAppWriteRun(ctx context.Context, actor string, app *appIdentity, permission, title string, thirdParty bool, entry appWrite, call appWriteCall, askFirst bool) (any, error) {
	if entry.run == nil {
		return nil, addonProblem{Code: wire.AppErrToolUndeclared}
	}
	_, ctx = a.appWriteCaller(ctx, actor, app, permission, title, thirdParty, askFirst)
	return entry.run(a, ctx, call)
}

// appActionPriorReply returns the answer for an application card that already
// exists under the same install and request key. It runs before reading the
// current object or deciding whether a card is needed, so an object deleted by
// an approved call still replays its original outcome.
func (a *App) appActionPriorReply(ctx context.Context, actor string, app *appIdentity, permission, title string, call appWriteCall, class appWriteClass) (wire.AppCallReply, bool) {
	cred := a.appBridgeCredential(ctx, actor, app, permission, title, appIsThirdParty(app.source), false)
	fingerprint := digest.JSON([]string{call.tool, string(call.args)})
	id := approvalDecisionID(actor, cred.ID, approvalAppAction+":"+call.key)
	existing, found, err := a.actionGrants.getApproval(ctx, id)
	if err != nil {
		a.auditAppWrite(actor, app, call.tool, permission, class, "denied")
		return appFailureReply(errors.New("request_unavailable")), true
	}
	if !found {
		return wire.AppCallReply{}, false
	}
	if existing.Owner != actor || existing.Kind != approvalAppAction || existing.Payload.Fingerprint != fingerprint ||
		existing.Payload.App == nil || existing.Payload.App.InstallID != app.installID || existing.Payload.App.Tool != call.tool {
		a.auditAppWrite(actor, app, call.tool, permission, class, "denied")
		return appFailureReply(errors.New("idempotency_key_reused")), true
	}
	d, ok, derr := a.decisions.GetDecision(ctx, actor, id)
	if derr != nil || !ok {
		return appFailureReply(errors.New("request_unavailable")), true
	}
	return a.appApprovalReply(d, existing), true
}

func (a *App) appActionCardReply(ctx context.Context, actor string, app *appIdentity, permission, title string, thirdParty bool, entry appWrite, call appWriteCall, class appWriteClass) wire.AppCallReply {
	if entry.card == nil {
		a.auditAppWrite(actor, app, call.tool, permission, class, "denied")
		return appFailureReply(errors.New("request_unavailable"))
	}
	cred, cardCtx := a.appWriteCaller(ctx, actor, app, permission, title, thirdParty, false)
	if reply, found := a.appActionPriorReply(ctx, actor, app, permission, title, call, class); found {
		return reply
	}
	face, err := entry.card(a, cardCtx, call)
	if err != nil {
		a.auditAppWrite(actor, app, call.tool, permission, class, "denied")
		return appFailureReply(err)
	}
	fingerprint := digest.JSON([]string{call.tool, string(call.args)})
	id := approvalDecisionID(actor, cred.ID, approvalAppAction+":"+call.key)
	ap := actionApproval{Kind: approvalAppAction, Payload: actionApprovalPayload{
		Kind: approvalAppAction, Subject: face.Subject, Variant: face.Variant, Facts: face.Facts, Irreversible: face.Irreversible,
	}}
	input := consentInput{Key: call.key, Tool: call.tool, Fingerprint: fingerprint, Raw: call.args}
	frozen := frozenAppAction{Tool: call.tool, Args: call.args, Key: call.key}
	if _, err := a.createConsent(ctx, cred, id, input, ap, frozen, nil, appActionQuestion(face), ""); err != nil {
		a.auditAppWrite(actor, app, call.tool, permission, class, "denied")
		return appFailureReply(err)
	}
	a.auditAppWrite(actor, app, call.tool, permission, class, "pending")
	d, found, err := a.decisions.GetDecision(ctx, actor, id)
	if err != nil || !found {
		return appFailureReply(errors.New("request_unavailable"))
	}
	got, ok := a.approvalOf(id)
	if !ok {
		return appFailureReply(errors.New("request_unavailable"))
	}
	if d.Status != decisionPending {
		return a.appApprovalReply(d, got)
	}
	return appNeedsConfirmationReply(id)
}

func (a *App) runAppWrite(ctx context.Context, actor string, app *appIdentity, permission string, class appWriteClass, entry appWrite, call appWriteCall) wire.AppCallReply {
	if entry.class != "" {
		class = entry.class
	}
	if appWriteTakesKey[call.tool] {
		call.args = appWriteArgsWithKey(call.args, call.key)
	} else {
		call.args = appWriteWithKey(call.args, call.key)
	}
	thirdParty := appIsThirdParty(app.source)
	title := a.appBridgeTitle(ctx, actor, app)
	switch class {
	case appWriteDirect:
		if !thirdParty {
			result, err := a.callAppWriteRun(ctx, actor, app, permission, title, thirdParty, entry, call, false)
			if err != nil {
				a.auditAppWrite(actor, app, call.tool, permission, class, "denied")
				return appFailureReply(err)
			}
			a.auditAppWrite(actor, app, call.tool, permission, class, "ok")
			return appToolDoneReply(result)
		}
		return a.appActionCardReply(ctx, actor, app, permission, title, thirdParty, entry, call, class)
	case appWriteCard:
		return a.appActionCardReply(ctx, actor, app, permission, title, thirdParty, entry, call, class)
	case appWriteOwnCard:
		if thirdParty {
			if reply, found := a.appActionPriorReply(ctx, actor, app, permission, title, call, class); found {
				return reply
			}
		}
		result, err := a.callAppWriteRun(ctx, actor, app, permission, title, thirdParty, entry, call, thirdParty)
		if errors.Is(err, errAppMustAsk) && thirdParty {
			return a.appActionCardReply(ctx, actor, app, permission, title, thirdParty, entry, call, class)
		}
		if err != nil {
			a.auditAppWrite(actor, app, call.tool, permission, class, "denied")
			return appFailureReply(err)
		}
		if id, ok := appOwnCardDecisionID(result); ok {
			d, found, derr := a.decisions.GetDecision(ctx, actor, id)
			ap, hasApproval := a.approvalOf(id)
			if derr != nil || !found || !hasApproval {
				return appFailureReply(errors.New("request_unavailable"))
			}
			if d.Status != decisionPending || ap.Outcome != nil {
				return a.appApprovalReply(d, ap)
			}
			a.auditAppWrite(actor, app, call.tool, permission, class, "pending")
			return appNeedsConfirmationReply(id)
		}
		a.auditAppWrite(actor, app, call.tool, permission, class, "ok")
		return appToolDoneReply(result)
	case appWriteOwnAsk:
		result, err := a.callAppWriteRun(ctx, actor, app, permission, title, thirdParty, entry, call, false)
		if err != nil {
			a.auditAppWrite(actor, app, call.tool, permission, class, "denied")
			return appFailureReply(err)
		}
		auditResult := "ok"
		if appResultHasDecisionID(result) {
			auditResult = "pending"
		}
		a.auditAppWrite(actor, app, call.tool, permission, class, auditResult)
		return appToolDoneReply(result)
	default:
		a.auditAppWrite(actor, app, call.tool, permission, class, "denied")
		return appFailureReply(addonProblem{Code: wire.AppErrToolUndeclared})
	}
}

func (a *App) runAppCoreCall(ctx context.Context, actor string, app *appIdentity, name string, raw json.RawMessage, key string) wire.AppCallReply {
	if app == nil {
		return appFailureReply(mcpFailure("mcp_tool_unknown", ""))
	}
	permissions := appToolPermissions(name)
	if len(permissions) == 0 {
		result, err := a.callAppBoundTool(ctx, actor, app, "", name, raw)
		if err != nil {
			return appFailureReply(err)
		}
		return appToolDoneReply(result)
	}
	permission, err := a.appCallPermission(ctx, actor, app, name)
	if err != nil {
		if class, write := appToolWriteClassOf(name); write {
			a.auditAppWrite(actor, app, name, permissions[0], class, "denied")
		}
		return appFailureReply(err)
	}
	class, isWrite := appToolWriteClassOf(name)
	if isWrite {
		if err := a.checkAppPermission(ctx, actor, app, name, permission); err != nil {
			a.auditAppWrite(actor, app, name, permission, class, "denied")
			return appFailureReply(err)
		}
		if a.isDemoActor(actor) {
			a.auditAppWrite(actor, app, name, permission, class, "denied")
			return appFailureReply(addonProblem{Code: wire.AppErrNotAllowed})
		}
		if strings.TrimSpace(key) == "" {
			a.auditAppWrite(actor, app, name, permission, class, "denied")
			return appFailureReply(mcpFailure("mcp_input_invalid", "idempotencyKey"))
		}
		entry, ok := appWriteTable[name]
		if !ok || entry.run == nil {
			a.auditAppWrite(actor, app, name, permission, class, "denied")
			return appFailureReply(addonProblem{Code: wire.AppErrToolUndeclared})
		}
		return a.runAppWrite(ctx, actor, app, permission, class, entry, appWriteCall{actor: actor, app: app, tool: name, args: raw, key: key})
	}
	if appManagePermission(permission) {
		if err := a.checkAppPermission(ctx, actor, app, name, permission); err != nil {
			return appFailureReply(err)
		}
		result, err := a.callAppUserRead(ctx, actor, app, permission, name, raw)
		if err != nil {
			return appFailureReply(err)
		}
		return appToolDoneReply(result)
	}
	result, err := a.callAppBoundTool(ctx, actor, app, permission, name, raw)
	if err != nil {
		return appFailureReply(err)
	}
	return appToolDoneReply(result)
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
