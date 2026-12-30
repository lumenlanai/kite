package relay

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// What an application may see of the user's own work, it has to ask for in its
// manifest and the user has to allow. Where the application came from plays no
// part.

// Each member's choices for one install are one reserved state row, which
// neither application data nor application view state can reach.
const appGrantsView = "~grants"

const (
	// The kind of the card asking for the choices, and its one outcome.
	appPermissionCard    = "app_permission"
	appPermissionDecided = "decided"
)

// The choices POST /v1/plugins/:id:set-permissions takes, and what each stores.
var appChoiceStates = map[string]string{"allow": wire.PluginPermissionAllowed, "deny": wire.PluginPermissionDenied}

// appPermission is one thing an application can ask to see. Its name and
// description are the core's own, under "app.permission.<id>" in the catalog.
// tools lists every core tool the permission opens; writes names the subset
// that changes state and the confirmation class each one takes. A write tool
// not registered in appWriteTable is refused, and a tool that changes a plugin,
// a permission or a grant never appears in the table at all.
type appPermission struct {
	id     string
	tools  []string
	writes map[string]appWriteClass
}

// appPermissionTable is every core tool an application can ask to use. Nothing
// that changes a plugin, a permission or a grant may ever be in it. Write tools
// under the manage permissions must be registered in appWriteTable; the tools
// of connected operations plugins are reached through addOpsUses and their own
// confirmation rules.
var appPermissionTable = []appPermission{
	{id: "conversations", tools: []string{sessiontools.GetLinkedWork, sessiontools.ReadConversation}},
	{id: "action_insights", tools: []string{sessiontools.ListActionInsights, sessiontools.FindAction, sessiontools.GetActionRetroFacts,
		sessiontools.GetUsageReport, sessiontools.ReadActionDoc, sessiontools.ListActionFiles, sessiontools.ListActionLog}},
	{id: "action_files", tools: []string{sessiontools.ListActionFiles}},
	{id: "ops_view", tools: []string{sessiontools.GetOpsOverview, sessiontools.ListOpsResources,
		sessiontools.ListOpsTools, sessiontools.ListOpsCalls, sessiontools.GetOpsCall, sessiontools.ListOpsCredentials,
		sessiontools.ListPluginCards, sessiontools.ListPlugins, "kite_list_servers", "kite_get_server"}},
	{id: "ops_act", tools: []string{sessiontools.TestOpsConnection}},
	// Reading other applications' runs; there is nothing to read yet.
	{id: "flow_runs"},
	{id: "debug_manage", tools: []string{
		"kite_list_debug_pages", "kite_list_listening_ports", "kite_check_debug_page", "kite_list_machines",
		"kite_renew_debug_page", "kite_close_debug_page", "kite_dismiss_debug_request",
	}, writes: map[string]appWriteClass{
		"kite_renew_debug_page":      appWriteDirect,
		"kite_close_debug_page":      appWriteDirect,
		"kite_dismiss_debug_request": appWriteDirect,
	}},
	{id: "container_manage", tools: []string{
		"kite_list_containers", "kite_get_container", "kite_list_machines",
		"kite_rename_container", "kite_export_container", "kite_restore_container",
		"kite_create_container", "kite_start_container", "kite_stop_container", "kite_restart_container", "kite_remove_container",
	}, writes: map[string]appWriteClass{
		"kite_rename_container":  appWriteDirect,
		"kite_export_container":  appWriteDirect,
		"kite_restore_container": appWriteDirect,
		"kite_create_container":  appWriteCard,
		"kite_start_container":   appWriteCard,
		"kite_stop_container":    appWriteCard,
		"kite_restart_container": appWriteCard,
		"kite_remove_container":  appWriteCard,
	}},
	{id: "dispatch_policy_manage", tools: []string{sessiontools.GetDispatchPolicy, sessiontools.UpdateDispatchPolicy},
		writes: map[string]appWriteClass{sessiontools.UpdateDispatchPolicy: appWriteDirect}},
	{id: "rules_manage", tools: []string{sessiontools.ListRules, sessiontools.FindAction, sessiontools.WriteRule,
		sessiontools.UpdateRule, sessiontools.MergeRules, sessiontools.RetireRule, sessiontools.RestoreRule},
		writes: map[string]appWriteClass{
			sessiontools.WriteRule:   appWriteDirect,
			sessiontools.UpdateRule:  appWriteDirect,
			sessiontools.MergeRules:  appWriteDirect,
			sessiontools.RetireRule:  appWriteDirect,
			sessiontools.RestoreRule: appWriteDirect,
		}},
	{id: "action_manage", tools: []string{
		sessiontools.FindAction, sessiontools.GetActionDigest, sessiontools.ListActionTodos,
		sessiontools.ListActionDependencies, sessiontools.ListActionProjects, sessiontools.ListActionOptions,
		sessiontools.GetActionDefaults, sessiontools.GetDecision, sessiontools.ListDecisions, "kite_list_machines",
		sessiontools.CreateActionDraft, sessiontools.RenameAction, sessiontools.SetActionTodoState,
		sessiontools.ReplyActionTodo, sessiontools.AddActionDependency, sessiontools.RemoveActionDependency,
		sessiontools.LaunchAction, sessiontools.ResumeAction, sessiontools.EndAction,
		sessiontools.UpdateActionDossier, sessiontools.SetActionConcurrency, sessiontools.SetActionDefaults,
		sessiontools.ProposeActionCriteriaChange, sessiontools.RequestActionCriterionDrop, sessiontools.RequestActionForceEnd,
	}, writes: map[string]appWriteClass{
		sessiontools.CreateActionDraft:           appWriteDirect,
		sessiontools.RenameAction:                appWriteDirect,
		sessiontools.SetActionTodoState:          appWriteDirect,
		sessiontools.ReplyActionTodo:             appWriteDirect,
		sessiontools.AddActionDependency:         appWriteDirect,
		sessiontools.RemoveActionDependency:      appWriteDirect,
		sessiontools.LaunchAction:                appWriteOwnCard,
		sessiontools.ResumeAction:                appWriteOwnCard,
		sessiontools.EndAction:                   appWriteOwnCard,
		sessiontools.UpdateActionDossier:         appWriteOwnCard,
		sessiontools.SetActionConcurrency:        appWriteOwnCard,
		sessiontools.SetActionDefaults:           appWriteOwnCard,
		sessiontools.ProposeActionCriteriaChange: appWriteOwnAsk,
		sessiontools.RequestActionCriterionDrop:  appWriteOwnAsk,
		sessiontools.RequestActionForceEnd:       appWriteOwnAsk,
	}},
	{id: "action_files_manage", tools: []string{
		sessiontools.ListActionFiles, sessiontools.ReadActionDoc, "kite_list_storage_trash",
		"kite_get_storage_cleanup", "kite_list_action_doc_versions",
		"kite_restore_storage_items", sessiontools.PutActionDoc,
		"kite_preview_storage_cleanup", sessiontools.RequestDossierExpansion,
	}, writes: map[string]appWriteClass{
		"kite_restore_storage_items":         appWriteDirect,
		sessiontools.PutActionDoc:            appWriteOwnCard,
		"kite_preview_storage_cleanup":       appWriteOwnAsk,
		sessiontools.RequestDossierExpansion: appWriteOwnAsk,
	}},
}

func appOpsPermission(id string) bool { return id == "ops_view" || id == "ops_act" }

// appManagePermission reports whether a permission is one of the six manage
// permissions whose calls go through the application bridge's write table or
// the app-credential core tool dispatch.
func appManagePermission(id string) bool {
	switch id {
	case "debug_manage", "container_manage", "dispatch_policy_manage", "rules_manage", "action_manage", "action_files_manage":
		return true
	}
	return false
}

// AuditAppWrite records every application write call, including cards and
// denials. Detail carries install, permission and class, never arguments.
const AuditAppWrite AuditKind = "app.write"

// appWriteClass decides how an application write is confirmed.
type appWriteClass string

const (
	appWriteDirect  appWriteClass = "direct"   // signed apps write directly; third-party apps get a card
	appWriteCard    appWriteClass = "card"     // always an application app_action card
	appWriteOwnCard appWriteClass = "own_card" // the tool makes its own consent card when needed
	appWriteOwnAsk  appWriteClass = "own_ask"  // the tool files a pending decision and returns at once
)

// appWrite is one write tool registered in appWriteTable. A tool that changes
// plugins, permissions or grants never enters the table.
type appWrite struct {
	class appWriteClass
	run   func(*App, context.Context, appWriteCall) (any, error)
	// card builds the application card face. Required for every class except
	// own_ask.
	card func(*App, context.Context, appWriteCall) (appCardFace, error)
}

// appWriteCall is one application write handed to a registered tool.
type appWriteCall struct {
	actor string
	app   *appIdentity
	tool  string
	args  json.RawMessage
	key   string // digest of install ID and request idempotency key, at most 80 chars
}

// appCardFace is what an application app_action card shows.
type appCardFace struct {
	Variant, Subject string
	Facts            []ext.DecisionApprovalFact
	Irreversible     bool
}

// appWriteTable holds every core tool an application may write through. It
// starts empty on purpose: each backend route registers its own tools from its
// own file with appWriteRegister, avoiding one shared registration list.
var appWriteTable = map[string]appWrite{}

// appWriteRegister adds one write tool to appWriteTable. It panics on a
// duplicate so two routes cannot silently replace each other.
func appWriteRegister(tool string, entry appWrite) {
	if _, exists := appWriteTable[tool]; exists {
		panic("duplicate app write tool: " + tool)
	}
	appWriteTable[tool] = entry
}

// appWriteRegisterAll adds several write tools registered by one route file.
func appWriteRegisterAll(entries map[string]appWrite) {
	for tool, entry := range entries {
		appWriteRegister(tool, entry)
	}
}

// approvalAppAction is the decision kind of an application action card.
const approvalAppAction = "app_action"

// app_action card variant codes, frozen by design for the host wording and the
// backend routes that build card faces.
const (
	appActionContainerCreate  = "container_create"
	appActionContainerStart   = "container_start"
	appActionContainerStop    = "container_stop"
	appActionContainerRestart = "container_restart"
	appActionContainerRemove  = "container_remove"
	appActionContainerRename  = "container_rename"
	appActionContainerExport  = "container_export"
	appActionContainerRestore = "container_restore"
	appActionDebugRenew       = "debug_renew"
	appActionDebugClose       = "debug_close"
	appActionDebugDismiss     = "debug_dismiss"
	appActionDispatchPolicy   = "dispatch_policy"
	appActionRuleWrite        = "rule_write"
	appActionRuleUpdate       = "rule_update"
	appActionRuleMerge        = "rule_merge"
	appActionRuleRetire       = "rule_retire"
	appActionRuleRestore      = "rule_restore"
	appActionActionDraft      = "action_draft"
	appActionActionRename     = "action_rename"
	appActionTodoState        = "todo_state"
	appActionTodoReply        = "todo_reply"
	appActionDependencyAdd    = "dependency_add"
	appActionDependencyRemove = "dependency_remove"
	appActionActionUpdate     = "action_update"
	appActionActionLimits     = "action_limits"
	appActionFilePut          = "file_put"
	appActionFileRestore      = "file_restore"
)

// New approval fact codes frozen for application cards.
const (
	approvalFactFileList     = "fileList"
	approvalFactFileListMore = "fileListMore"
)

// appPermissionNeeds is what has to be allowed for a permission to count:
// changing a service starts from seeing it.
func appPermissionNeeds(id string) []string {
	if id == "ops_act" {
		return []string{"ops_view", "ops_act"}
	}
	return []string{id}
}

// appToolPermissions returns every permission that opens a tool. A tool may be
// opened by more than one permission (kite_list_action_files: action_files and
// action_insights); callers arbitrate from the live grants.
func appToolPermissions(tool string) []string {
	var out []string
	for _, permission := range appPermissionTable {
		if slices.Contains(permission.tools, tool) {
			out = append(out, permission.id)
		}
	}
	return out
}

// appToolWriteClassOf returns how a tool would be confirmed. A registered
// table entry wins; the static permission table keeps the class available for
// denials and for a write tool a route forgot to register (which is refused).
func appToolWriteClassOf(tool string) (appWriteClass, bool) {
	if entry, ok := appWriteTable[tool]; ok && entry.class != "" {
		return entry.class, true
	}
	for _, permission := range appPermissionTable {
		if class, ok := permission.writes[tool]; ok {
			return class, true
		}
	}
	return "", false
}

func appToolIsWrite(tool string) bool {
	_, ok := appToolWriteClassOf(tool)
	return ok
}

func appToolHasManagePermission(tool string) bool {
	for _, permission := range appToolPermissions(tool) {
		if appManagePermission(permission) {
			return true
		}
	}
	return false
}

type appGrant struct {
	State string `json:"state"`
	At    int64  `json:"at"`
	// From is "upgrade" for what the upgrade to permissions allowed by itself
	// (migration 0374); the user's own choice clears it.
	From string `json:"from,omitempty"`
}

func parseAppGrants(body []byte) (map[string]appGrant, error) {
	grants := map[string]appGrant{}
	if body == nil {
		return grants, nil
	}
	err := json.Unmarshal(body, &grants)
	dropUnmetGrants(grants)
	return grants, err
}

// dropUnmetGrants turns what is allowed without the permission it needs into
// refused, so allowing that one again brings nothing back by itself.
func dropUnmetGrants(grants map[string]appGrant) {
	for id, grant := range grants {
		for _, need := range appPermissionNeeds(id) {
			if grant.State == wire.PluginPermissionAllowed && grants[need].State != wire.PluginPermissionAllowed {
				grants[id] = appGrant{State: wire.PluginPermissionDenied, At: grant.At}
			}
		}
	}
}

// appGrants reads a member's choices; no entry means not decided yet.
func (a *App) appGrants(ctx context.Context, member, installID string) (map[string]appGrant, error) {
	body, err := a.addons.getAppState(ctx, member, installID, appGrantsView)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return parseAppGrants(body)
}

// appPermissionAllowed reports whether the installed application asks for the
// permission and this member has allowed it. It reads every time: a choice
// taken back counts from the next call.
func (a *App) appPermissionAllowed(ctx context.Context, member, installID, permission string) (bool, error) {
	install, err := a.addons.getInstall(ctx, installID)
	if err != nil {
		return false, err
	}
	manifest, err := install.manifest()
	if err != nil {
		return false, err
	}
	if !slices.Contains(askedPermissions(manifest), permission) {
		return false, nil
	}
	grants, err := a.appGrants(ctx, member, installID)
	if err != nil {
		return false, err
	}
	for _, need := range appPermissionNeeds(permission) {
		if grants[need].State != wire.PluginPermissionAllowed {
			return false, nil
		}
	}
	return true, nil
}

func askedPermissions(manifest *addon.Manifest) []string {
	if manifest == nil {
		return nil
	}
	return manifest.AppPermissions()
}

// callAppPermissionTool is the one place deciding whether an application may
// call a tool that needs the user's permission. The arguments are checked
// first and what is linked last, by the tool itself.
func (a *App) callAppPermissionTool(ctx context.Context, actor string, app *appIdentity, name, permission string, raw json.RawMessage) (any, error) {
	if permission == "action_insights" {
		return a.callAppActionInsights(ctx, actor, app, name, raw)
	}
	allowed := func() error { return a.checkAppPermission(ctx, actor, app, name, permission) }
	if name != sessiontools.GetLinkedWork {
		return a.appReadCall(ctx, actor, app.installID, name, raw, allowed)
	}
	in, err := parseLinkedWork(raw)
	if err == nil {
		err = allowed()
	}
	if err != nil {
		return nil, err
	}
	return a.linkedWorkTool(ctx, mcpCaller{member: actor, app: app}, in)
}

func (a *App) checkAppPermission(ctx context.Context, actor string, app *appIdentity, name, permission string) error {
	install, err := a.addons.getInstall(ctx, app.installID)
	if err != nil {
		return err
	}
	manifest, err := install.manifest()
	if err != nil {
		return err
	}
	if !slices.Contains(askedPermissions(manifest), permission) {
		a.auditAppUndeclared(actor, app, name, app.view)
		return addonProblem{Code: wire.AppErrToolUndeclared}
	}
	for _, need := range appPermissionNeeds(permission) {
		allowed, err := a.appPermissionAllowed(ctx, actor, app.installID, need)
		if err == nil && !allowed {
			err = addonProblem{Code: wire.AppErrPermissionRequired, Permission: need}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// appPermissionViews lists what a manifest asks for with the member's choices.
func appPermissionViews(manifest *addon.Manifest, grants map[string]appGrant) []wire.PluginAppPermission {
	var out []wire.PluginAppPermission
	for _, id := range askedPermissions(manifest) {
		out = append(out, wire.PluginAppPermission{ID: id, Name: addon.PermissionText(id, "name"),
			Detail: addon.PermissionText(id, "detail"), State: cmp.Or(grants[id].State, wire.PluginPermissionPending),
			FromUpgrade: grants[id].From == "upgrade"})
	}
	return out
}

// appPermissions is appPermissionViews with what the member has stored.
func (a *App) appPermissions(ctx context.Context, member string, install addonInstall, manifest *addon.Manifest) ([]wire.PluginAppPermission, error) {
	if len(askedPermissions(manifest)) == 0 {
		return nil, nil
	}
	grants, err := a.appGrants(ctx, member, install.ID)
	if err != nil {
		return nil, err
	}
	return appPermissionViews(manifest, grants), nil
}

func (a *App) addAppPermissionView(ctx context.Context, member string, install addonInstall, manifest *addon.Manifest, out *wire.PluginPermissions) {
	permissions, err := a.appPermissions(ctx, member, install, manifest)
	if err != nil {
		// Shown as not decided; the check on a call reads for itself.
		a.log.Warn("unable to read app permissions", zap.String("install", install.ID), zap.Error(err))
		permissions = appPermissionViews(manifest, nil)
	}
	out.App = permissions
	a.nameAppReach(ctx, out.Reach)
}

// nameAppReach puts the display name on each plugin listed by its own name.
func (a *App) nameAppReach(ctx context.Context, reach []wire.PluginReach) {
	for _, item := range reach {
		if item.Kind == wire.PluginReachPlugin {
			*item.Name = a.pluginName(ctx, nil, item.Name.EN)
		}
	}
}

// checkAppChoices refuses a choice the manifest did not ask for.
func checkAppChoices(manifest *addon.Manifest, choices map[string]string) error {
	for id, choice := range choices {
		if !slices.Contains(askedPermissions(manifest), id) || appChoiceStates[choice] == "" {
			return addonProblem{Code: "mcp_input_invalid", Field: "choices"}
		}
	}
	return nil
}

func mergeAppGrants(body []byte, choices map[string]string, at int64) ([]byte, error) {
	grants, err := parseAppGrants(body)
	if err != nil {
		return nil, err
	}
	for id, choice := range choices {
		grants[id] = appGrant{State: appChoiceStates[choice], At: at}
	}
	dropUnmetGrants(grants)
	return json.Marshal(grants)
}

// insertAppGrants stores the choices made while installing, with the install.
func insertAppGrants(ctx context.Context, tx mcpSQLWriter, member string, install addonInstall, choices map[string]string) error {
	if len(choices) == 0 {
		return nil
	}
	body, err := mergeAppGrants(nil, choices, install.CreatedAtMS)
	if err != nil {
		return err
	}
	return writeAppState(ctx, tx, member, install.ID, appGrantsView, body, install.CreatedAtMS)
}

// setAppPermissions records a member's own choices. The web page is its only
// caller: no agent tool or card answer leads here.
func (a *App) setAppPermissions(ctx context.Context, member, installID string, choices map[string]string) error {
	var install addonInstall
	install.ID = installID
	now := time.Now()
	err := a.addons.updateAppStateFor(ctx, member, installID, appGrantsView, now, func(manifestJSON, body []byte) ([]byte, error) {
		install.ManifestJSON = manifestJSON
		manifest, err := install.manifest()
		if err != nil {
			return nil, err
		}
		if err := checkAppChoices(manifest, choices); err != nil {
			return nil, err
		}
		return mergeAppGrants(body, choices, now.UnixMilli())
	})
	if errors.Is(err, sql.ErrNoRows) {
		return addonProblem{Code: "not_found"}
	}
	return err
}

func (a *App) httpSetAppPermissions(c *gin.Context, actor, installID string) {
	var input struct {
		Choices map[string]string `json:"choices"`
	}
	if decodeStrictJSONBody(c, 4096, &input) != nil || len(input.Choices) == 0 {
		addonHTTPResult(c, nil, addonProblem{Code: "mcp_input_invalid", Field: "choices"})
		return
	}
	ctx := c.Request.Context()
	// Seeing the install is enough: each member decides for themselves.
	install, service, manifest, err := a.appInstallFor(ctx, actor, installID)
	if err != nil {
		addonHTTPResult(c, nil, addonProblem{Code: "not_found"})
		return
	}
	if err := a.setAppPermissions(ctx, actor, install.ID, input.Choices); err != nil {
		addonHTTPResult(c, nil, err)
		return
	}
	a.auditAppPermissions(actor, install, input.Choices)
	a.settleAppPermissionCards(ctx, actor, install.ID, decisionByUser)
	// The choice is stored first: if this fails nothing stays allowed, and
	// choosing again withdraws what is still waiting.
	if input.Choices["ops_view"] == "deny" || input.Choices["ops_act"] == "deny" {
		if err := a.withdrawAppOpsCalls(ctx, actor, install.ID); err != nil {
			addonHTTPResult(c, nil, err)
			return
		}
	}
	addonHTTPResult(c, a.addonView(ctx, actor, install, service, manifest), nil)
}

// withdrawAppOpsCalls takes back the confirmations a member has not answered
// yet for what this application asked to do.
func (a *App) withdrawAppOpsCalls(ctx context.Context, member, installID string) error {
	if a.mcp == nil || a.mcp.store.db == nil {
		return nil
	}
	var calls []opsCall
	err := a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		var err error
		calls, err = withdrawAppOpsCallsTx(ctx, tx, installID, member, member, "web")
		return err
	})
	if err == nil {
		a.postWithdrawnOpsCalls(ctx, calls)
	}
	return err
}

func (a *App) auditAppPermissions(member string, install addonInstall, choices map[string]string) {
	if a.audit == nil {
		return
	}
	for _, id := range slices.Sorted(maps.Keys(choices)) {
		detail, _ := json.Marshal(map[string]string{"app": install.Name, "permission": id, "choice": choices[id]})
		a.audit.Log(AuditEntry{At: time.Now().UTC(), Kind: "app.permission_set", Actor: member, Target: install.ID, Result: "ok", Detail: string(detail)})
	}
}

// appPermissionAsk is the step after an agent's install: undecided permissions
// put a card before the person installing, refused ones are only reported.
func (a *App) appPermissionAsk(ctx context.Context, who mcpCaller, install addonInstall, manifest *addon.Manifest) *wire.PluginPermissionAsk {
	// The web dialog asks by itself, and nobody asked for a default install.
	if who.via == "web" || who.via == "internal" || len(askedPermissions(manifest)) == 0 {
		return nil
	}
	// Someone else's confirmation: their card joins no conversation, and the
	// one that asked learns neither the card nor what they chose.
	others := who.requester != "" && who.requester != who.member
	if others {
		who.session, who.asker, who.askerName = "", "", ""
	}
	permissions, err := a.appPermissions(ctx, who.member, install, manifest)
	if err != nil {
		a.log.Warn("unable to read app permissions", zap.String("install", install.ID), zap.Error(err))
		return &wire.PluginPermissionAsk{Status: "needs_user"}
	}
	if slices.ContainsFunc(permissions, appPermissionUndecided) {
		id, err := a.askAppPermissions(ctx, who, install)
		if err != nil {
			a.log.Warn("unable to create the app permission card", zap.String("install", install.ID), zap.Error(err))
		}
		if others {
			id = ""
		}
		return &wire.PluginPermissionAsk{Status: "needs_user", DecisionID: id}
	}
	if !others && slices.ContainsFunc(permissions, func(p wire.PluginAppPermission) bool { return p.State == wire.PluginPermissionDenied }) {
		return &wire.PluginPermissionAsk{Status: "denied",
			Message: agenttext.T(a.accountAgentLocaleCtx(ctx, who.member), "app.permission.denied", nil)}
	}
	return nil
}

func appPermissionUndecided(p wire.PluginAppPermission) bool {
	return p.State == wire.PluginPermissionPending
}

// askAppPermissions puts one card in the person's "needs your decision" list.
// Answering, dismissing or letting it expire allows nothing.
func (a *App) askAppPermissions(ctx context.Context, who mcpCaller, install addonInstall) (string, error) {
	service, err := a.addonService(ctx, install.ID)
	if err != nil {
		return "", err
	}
	manifest, err := install.manifest()
	if err != nil {
		return "", err
	}
	locale := a.accountAgentLocaleCtx(ctx, who.member)
	name := addOnLabelFor(manifest.DisplayName, locale)
	title := func(loc agenttext.Locale) string {
		return agenttext.T(loc, "app.permission.card", agenttext.P{"app": addOnLabelFor(manifest.DisplayName, loc)})
	}
	now := time.Now().UTC()
	expires := now.Add(opsApprovalTTL)
	view := connectCardContext{OpsCallView: wire.OpsCallView{Kind: appPermissionCard, Tool: addonInstallOp,
		CatalogID: install.Name, ServiceID: service.ID, ServiceName: name, ToolLabel: title(locale), Risk: "read",
		Status: "awaiting_confirmation", InstallID: install.ID,
		Preview:   &wire.OpsPreview{Summary: wire.LocalText{ZH: title(agenttext.ZH), EN: title(agenttext.EN)}, Lines: []wire.LocalText{}},
		Who:       wire.OpsActor{Kind: "agent", SessionID: who.session, Name: a.opsAgentName(locale, who.session, who.askerName)},
		CreatedAt: now.Format(time.RFC3339Nano), ExpiresAt: expires.Format(time.RFC3339Nano)}}
	card, added, err := a.openOpsCard(ctx, who, view, expires, func(n int) string {
		return opsConnectCardID(who.member, who.session, install.Scope, install.ID, appPermissionCard, n)
	})
	if err != nil {
		return "", err
	}
	if added {
		a.broadcastDecision(card.Owner, card)
		a.emitDecisionEvent(card.Owner, card, "created")
	}
	return card.ID, nil
}

// settleAppPermissionCards closes the member's cards for an install once
// nothing it asks for is left to decide.
func (a *App) settleAppPermissionCards(ctx context.Context, member, installID, by string) {
	install, err := a.addons.getInstall(ctx, installID)
	if err != nil {
		return
	}
	manifest, err := install.manifest()
	if err != nil {
		return
	}
	permissions, err := a.appPermissions(ctx, member, install, manifest)
	if err != nil || slices.ContainsFunc(permissions, appPermissionUndecided) {
		return
	}
	a.closeAppPermissionCards(ctx, member, installID, appPermissionDecided, by)
}

func (a *App) closeAppPermissionCards(ctx context.Context, member, installID, answer, by string) {
	cards, err := a.decisions.ListDecisions(ctx, member, true, 200)
	if err != nil {
		a.log.Warn("unable to close app permission cards", zap.String("install", installID), zap.Error(err))
		return
	}
	var choices map[string]string
	if answer == appPermissionDecided {
		grants, err := a.appGrants(ctx, member, installID)
		if err != nil {
			a.log.Warn("unable to read app permissions", zap.String("install", installID), zap.Error(err))
		}
		choices = make(map[string]string, len(grants))
		for id, grant := range grants {
			choices[id] = grant.State
		}
	}
	for _, card := range cards {
		var view connectCardContext
		if !isOpsDecision(card.ID) || card.Status != decisionPending || json.Unmarshal([]byte(card.Context), &view) != nil ||
			view.Kind != appPermissionCard || view.InstallID != installID {
			continue
		}
		view.Choices = choices
		body, _ := json.Marshal(view)
		if _, err := a.decisions.UpdatePending(ctx, member, card.ID, string(body), card.Options); err != nil {
			a.log.Warn("unable to close an app permission card", zap.String("decision", card.ID), zap.Error(err))
			continue
		}
		if _, _, err := a.closeConnectCard(ctx, member, card.ID, answer, by, "web"); err != nil {
			a.log.Warn("unable to close an app permission card", zap.String("decision", card.ID), zap.Error(err))
		}
	}
}

// askAfterUpgrade asks the installer about what a new version newly wants and
// closes a card left with nothing to decide.
func (a *App) askAfterUpgrade(ctx context.Context, previous, next addonInstall, manifest *addon.Manifest) {
	old, err := previous.manifest()
	if err != nil {
		return
	}
	a.settleAppPermissionCards(ctx, next.InstalledBy, next.ID, decisionByRelay)
	if len(addon.Diff(old, manifest).PermissionsAdded) > 0 {
		a.appPermissionAsk(ctx, mcpCaller{member: next.InstalledBy}, next, manifest)
	}
}

// appPermissionNotice tells the asking conversation how its card ended.
func appPermissionNotice(loc agenttext.Locale, d AgentDecision, view connectCardContext, forwarded bool) noticeText {
	answer, prefix := connectCardAnswer(d), "answer.prefix.relay"
	if answer == appPermissionDecided {
		prefix = "answer.prefix.user"
		if forwarded {
			prefix = "answer.prefix.user_prev_host"
		}
	}
	var choices []string
	for _, id := range slices.Sorted(maps.Keys(view.Choices)) {
		choices = append(choices, agenttext.T(loc, "app.permission.outcome."+view.Choices[id],
			agenttext.P{"name": localText(loc, addon.PermissionText(id, "name"))}))
	}
	name := textx.TruncRunes(strings.Join(strings.Fields(view.ServiceName), " "), 80)
	return noticeText{
		Body: agenttext.T(loc, "app.permission.outcome."+answer, agenttext.P{
			"prefix": agenttext.T(loc, prefix, nil), "name": name, "choices": strings.Join(choices, "; "),
		}),
		Refs: []wire.NoticeRef{{Kind: wire.NoticeRefDecision, ID: d.ID, Label: noticeLabel(textx.TruncRunes(name, 24))}},
	}
}
