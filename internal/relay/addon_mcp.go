package relay

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

const (
	addonInstallOp   = "kite.install_plugin"
	addonUpgradeOp   = "kite.upgrade_plugin"
	addonSetStateOp  = "kite.set_plugin_state"
	addonUninstallOp = "kite.uninstall_plugin"
	// 断开账号与卸载走同一种确认卡，确认人是账号本人。
	addonDisconnectOp = "kite.disconnect_plugin"
	// 选定应用等于允许它读这类文件，总是由本人确认。
	addonFileHandlerOp = "kite.set_file_handler"
)

type addonChangeInput struct {
	InstallID string            `json:"installId"`
	State     string            `json:"state,omitempty"`
	Version   string            `json:"version,omitempty"`
	Reason    string            `json:"reason"`
	RunOn     *wire.PluginRunOn `json:"runOn,omitempty"`
	Extension string            `json:"extension,omitempty"`
	Selected  *bool             `json:"selected,omitempty"`
}

type addonFrozenChange struct {
	Install       *addonInstallInput         `json:"install,omitempty"`
	Change        *addonChangeInput          `json:"change,omitempty"`
	Preview       *wire.PluginInstallPreview `json:"preview,omitempty"`
	Diff          *wire.PluginDiff           `json:"diff,omitempty"`
	UpdatedAt     int64                      `json:"updatedAt,omitempty"`
	CandidateHash string                     `json:"candidateHash,omitempty"`
	Affected      []wire.PluginAffectedApp   `json:"affected,omitempty"`
}

func isAddonOperation(tool string) bool {
	switch tool {
	case addonInstallOp, addonUpgradeOp, addonSetStateOp, addonUninstallOp, addonDisconnectOp, addonFileHandlerOp:
		return true
	default:
		return false
	}
}

func (a *App) callAddonTool(ctx context.Context, who mcpCaller, method string, raw json.RawMessage) (any, error) {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	switch method {
	case sessiontools.SearchPlugins:
		var in addonCatalogQuery
		if decodeActionArguments(raw, &in) != nil {
			return nil, addonProblem{Code: "mcp_input_invalid"}
		}
		return a.addonCatalogPage(ctx, who.member, in)
	case sessiontools.ListPlugins:
		var in struct {
			Scope      wire.MCPSource
			ScopeID    string
			Kind       wire.PluginKind
			Manageable bool
		}
		if decodeActionArguments(raw, &in) != nil {
			return nil, addonProblem{Code: "mcp_input_invalid"}
		}
		items, err := a.listAddons(ctx, who.member, in.Scope, in.ScopeID, in.Kind, in.Manageable)
		rows := make([]any, 0, len(items))
		for i := range items {
			items[i] = agentPluginView(items[i])
			// Apps draw from the cards, tool prefix and tool table, and published
			// operations apps read them from this list.
			if who.app != nil {
				rows = append(rows, appPluginItem{items[i], len(items[i].Permissions.Tools)})
			} else {
				rows = append(rows, pluginListItem(items[i]))
			}
		}
		return gin.H{"plugins": rows, "needsAccount": connectionsNeedingAction(items)}, err
	case sessiontools.OpenApp:
		var in struct {
			Name  string            `json:"name"`
			Path  string            `json:"path"`
			Query map[string]string `json:"query"`
		}
		if decodeActionArguments(raw, &in) != nil || strings.TrimSpace(in.Name) == "" {
			return nil, addonProblem{Code: "mcp_input_invalid"}
		}
		return a.openAppTool(ctx, who.member, in.Name, in.Path, in.Query)
	case sessiontools.GetAppData, sessiontools.SetAppData:
		return a.appDataTool(ctx, who, method, raw)
	case sessiontools.GetLinkedWork:
		in, err := parseLinkedWork(raw)
		if err != nil {
			return nil, err
		}
		return a.linkedWorkTool(ctx, who, in)
	case sessiontools.GetPlugin:
		var in struct{ InstallID, Name, Version string }
		if decodeActionArguments(raw, &in) != nil {
			return nil, addonProblem{Code: "mcp_input_invalid"}
		}
		if who.app != nil {
			// An application learns about itself and nothing else.
			if in.InstallID != "" && in.InstallID != who.app.installID || in.Name != "" && in.Name != who.app.name || in.Version != "" {
				return nil, addonProblem{Code: "not_found"}
			}
			install, service, manifest, err := a.getAddon(ctx, who.member, who.app.installID, false)
			if err != nil {
				return nil, err
			}
			return agentPluginView(a.addonView(ctx, who.member, install, service, manifest)), nil
		}
		if (in.InstallID == "") == (in.Name == "") {
			return nil, addonProblem{Code: "mcp_input_invalid"}
		}
		if in.InstallID != "" {
			if service, err := a.mcpVisibleService(ctx, who.member, in.InstallID); err == nil && a.opsEnabled() {
				if view, known := a.backfillView(service, a.opsPolicyEditable(ctx, who.member, service)); known {
					return view, nil
				}
				if service.AddonInstallID != "" {
					in.InstallID = service.AddonInstallID
				}
			}
			if addonCustomKind(in.InstallID) != "" {
				return a.getCustomAddon(ctx, who.member, in.InstallID)
			}
			install, service, manifest, err := a.getAddon(ctx, who.member, in.InstallID, false)
			if err != nil {
				return nil, err
			}
			return agentPluginView(a.addonView(ctx, who.member, install, service, manifest)), nil
		}
		ctx, cancel := context.WithTimeout(ctx, addonLookWait)
		defer cancel()
		input := addonInstallInput{Name: in.Name, Version: in.Version, Scope: "user", actor: who.member}
		candidate, err := a.readAddonDetail(ctx, input)
		if err != nil {
			return nil, err
		}
		preview := candidate.preview(input)
		a.describePreviewConnect(ctx, who.member, input, candidate, &preview.Permissions)
		if err := a.describeDependencies(ctx, who.member, "user", candidate.Manifest, &preview); err != nil {
			return nil, err
		}
		out := gin.H{"listing": preview.Listing, "permissions": preview.Permissions}
		if entry, ok := a.opsEntryOf(candidate); ok {
			out["ops"] = a.opsCatalogView(entry)
		}
		if len(preview.Dependencies) > 0 {
			out["dependencies"], out["plan"] = preview.Dependencies, preview.Plan
		}
		if len(preview.AffectedApps) > 0 {
			out["affectedApps"] = preview.AffectedApps
		}
		return out, nil
	case sessiontools.InstallPlugin:
		var in addonInstallInput
		if decodeActionArguments(raw, &in) != nil || strings.TrimSpace(in.Reason) == "" ||
			in.InspectID != "" || in.PreviewHash != "" || in.PlanHash != "" || in.Policy != (wire.OpsPolicy{}) {
			return nil, addonProblem{Code: "mcp_input_invalid", Field: "reason"}
		}
		result, err := a.openAddonInstall(ctx, who, in)
		if result.Plugin != nil {
			view := agentPluginView(*result.Plugin)
			result.Plugin = &view
		}
		return result, err
	case sessiontools.SetPluginConnection:
		return a.setPluginConnectionTool(ctx, who, raw)
	case sessiontools.UpgradePlugin, sessiontools.SetPluginState, sessiontools.UninstallPlugin, sessiontools.SetFileHandler:
		var in addonChangeInput
		if decodeActionArguments(raw, &in) != nil || in.InstallID == "" || strings.TrimSpace(in.Reason) == "" {
			return nil, addonProblem{Code: "mcp_input_invalid", Field: "reason"}
		}
		return a.openAddonChange(ctx, who, method, in)
	default:
		return nil, addonProblem{Code: "unknown_tool"}
	}
}

func (a *App) openAddonInstall(ctx context.Context, who mcpCaller, input addonInstallInput) (wire.PluginInstallResult, error) {
	scope, scopeID, err := mcpScopeArgs(who.member, input.Scope, input.ScopeID)
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	policy := installedProvider[ext.AddonPolicy](a.plugins, personalAddonPolicy{})
	selfInstall := policy.SelfInstall(ctx, scope, scopeID, who.member)
	if selfInstall != "on" && selfInstall != "approval" {
		return wire.PluginInstallResult{}, mcpFailure("mcp_scope_forbidden", "")
	}
	if (input.URL != "" || input.Path != "") && !policy.ThirdPartyAllowed(ctx, scope, scopeID, who.member) {
		return wire.PluginInstallResult{}, addonProblem{Code: "plugin_run_location_not_allowed"}
	}
	if input.Path != "" && input.MachineID == "" && who.session != "" {
		if session, found := a.sessions.Get(who.session); found {
			input.MachineID = session.MachineID
		}
	}
	input.Scope, input.ScopeID, input.actor = scope, scopeID, who.member
	if err := a.addons.ready(); err != nil {
		return wire.PluginInstallResult{}, addonLoadProblem(err)
	}
	look, cancel := context.WithTimeout(ctx, addonLookWait)
	defer cancel()
	candidate, err := a.readAddonDetail(look, input)
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	if answered, err := a.claimOrAnswerInstalled(ctx, who, candidate, scope, scopeID); err != nil || answered != nil {
		if err != nil {
			return wire.PluginInstallResult{}, err
		}
		return *answered, nil
	}
	if _, err := a.addonCredentialSuggestion(ctx, who.member, scope, candidate, input.ConnectMethod, input.CredentialID); err != nil {
		return wire.PluginInstallResult{}, err
	}
	if input.IdempotencyKey == "" {
		input.IdempotencyKey = "ik_" + uuid.NewString()
	}
	preview := candidate.preview(input)
	input.PreviewHash = preview.PreviewHash
	var states []wire.PluginDependency
	var affected []wire.PluginAffectedApp
	if input.withDependencies() {
		if err := a.describeDependencies(look, who.member, scope, candidate.Manifest, &preview); err != nil {
			return wire.PluginInstallResult{}, err
		}
		// No card for an install that could only fail.
		for _, step := range preview.Plan {
			if step.Action == "update_first" && !step.Optional {
				return wire.PluginInstallResult{}, updateFirstProblem(step.Plugin)
			}
		}
		for _, dep := range preview.Dependencies {
			if !dep.Optional && (dep.State == "not_in_catalog" || dep.State == "untrusted") {
				return wire.PluginInstallResult{}, addonProblem{Code: "plugin_dependency_unavailable", Field: "dependencies." + dep.Plugin}
			}
		}
		input.PlanHash = preview.PlanHash
		states, preview.Dependencies = preview.Dependencies, frozenDependencies(preview.Dependencies)
		affected, preview.AffectedApps = preview.AffectedApps, nil
	}
	runOptions := addonRunOptions(candidate)
	if addonLocalMachine(candidate.Origin) != "" && slices.Contains(runOptions, "machine") {
		if input.RunOn.Kind == "" || input.RunOn.Kind == "machine" && input.RunOn.MachineID == "" {
			input.RunOn = wire.PluginRunOn{Kind: "machine", MachineID: input.MachineID}
		}
		if input.RunOn.Kind != "machine" || input.RunOn.MachineID != input.MachineID {
			return wire.PluginInstallResult{}, addonProblem{Code: "plugin_run_location_not_allowed"}
		}
	}
	if input.RunOn.Kind == "" && slices.Contains(runOptions, "remote") {
		input.RunOn.Kind = "remote"
	}
	if input.RunOn.Kind == "machine" && slices.Contains(runOptions, "machine") &&
		(input.RunOn.AllMachines || len(input.RunOn.MachineIDs) > 0) {
		machines, err := a.addonRunMachines(who.member, input.RunOn, candidate.Manifest,
			wire.PluginSource(candidate.Release.Source), scope, candidate.Origin)
		if err != nil {
			return wire.PluginInstallResult{}, err
		}
		input.RunOn.MachineID = machines[0]
	}
	if !slices.Contains(runOptions, input.RunOn.Kind) ||
		(input.RunOn.Kind == "machine") != (input.RunOn.MachineID != "") {
		return wire.PluginInstallResult{}, addonProblem{Code: "plugin_run_location_not_allowed"}
	}
	allRead := true
	for _, tool := range candidate.Manifest.Tools {
		if tool.Risk != "read" {
			allRead = false
			break
		}
	}
	if who.attended && who.via == "" && scope == "user" && selfInstall == "on" && preview.Signed &&
		!planChangesPlugins(preview.Plan) &&
		(input.RunOn.Kind == "remote" || input.RunOn.Kind == "cloud") &&
		candidate.Manifest.CredentialSpec("") == nil && !candidate.Manifest.TakesConnection() && allRead {
		return a.installAddon(ctx, who, input)
	}
	service := mcpService{ID: addonServiceID(who.member, input.IdempotencyKey), Name: candidate.Manifest.ToolPrefix,
		DisplayName: addOnLabel(candidate.Manifest.DisplayName), label: candidate.Manifest.DisplayName, Scope: scope, ScopeID: scopeID}
	call, ids, err := a.openAddonDecision(ctx, who, service, addonInstallOp, input.Reason, input.IdempotencyKey,
		addonFrozenChange{Install: &input, Preview: &preview, CandidateHash: input.PreviewHash, Affected: affected})
	if err != nil {
		return wire.PluginInstallResult{}, err
	}
	if opsIsTerminal(call.Status) {
		var settled wire.PluginInstallResult
		if len(call.Result) != 0 && json.Unmarshal(call.Result, &settled) == nil {
			return settled, nil
		}
		return wire.PluginInstallResult{}, mcpFailure("ops_call_settled", "")
	}
	var frozen opsStoredPreview
	_ = json.Unmarshal(call.Preview, &frozen)
	return wire.PluginInstallResult{Status: "needs_confirmation", CallID: call.ID, DecisionIDs: ids,
		Preview: &frozen.OpsPreview, IdempotencyKey: input.IdempotencyKey,
		Dependencies: states, Plan: preview.Plan, AffectedApps: affected}, nil
}

// pendingBackfill finds an operations connection whose migration to a plugin
// has not finished; starting it again retries that migration.
func (a *App) pendingBackfill(ctx context.Context, member, id string) (mcpService, bool) {
	if !a.opsEnabled() || addonCustomKind(id) != "custom_tools" {
		return mcpService{}, false
	}
	service, err := a.mcpVisibleService(ctx, member, id)
	if err != nil {
		return mcpService{}, false
	}
	_, pending := a.backfillView(service, false)
	return service, pending
}

func (a *App) openAddonChange(ctx context.Context, who mcpCaller, method string, change addonChangeInput) (any, error) {
	if method == sessiontools.SetPluginState && change.State == "active" && change.RunOn == nil {
		if service, pending := a.pendingBackfill(ctx, who.member, change.InstallID); pending {
			if who.attended && who.via == "" && service.Scope == "user" {
				return a.retryBackfillService(ctx, who.member, service)
			}
			return a.askAddonChange(ctx, who, service, addonSetStateOp, change.Reason,
				addonFrozenChange{Change: &change, UpdatedAt: service.UpdatedAt})
		}
	}
	if method == sessiontools.SetFileHandler {
		return a.openFileHandlerChange(ctx, who, change)
	}
	if kind := addonCustomKind(change.InstallID); kind != "" {
		switch method {
		case sessiontools.UpgradePlugin:
			use := sessiontools.PreviewMCPServiceChange
			if kind == "custom_guide" {
				use = sessiontools.PreviewSkillChange
			}
			return nil, addonProblem{Code: "plugin_kind_unsupported", Use: use}
		case sessiontools.UninstallPlugin:
			return a.customPluginLifecycle(ctx, who, change.InstallID, "delete")
		case sessiontools.SetPluginState:
			if change.RunOn != nil {
				return nil, addonProblem{Code: "plugin_kind_unsupported", Use: sessiontools.PreviewMCPServiceChange}
			}
			switch change.State {
			case "active":
				return a.customPluginLifecycle(ctx, who, change.InstallID, "enable")
			case "disabled":
				return a.customPluginLifecycle(ctx, who, change.InstallID, "disable")
			default:
				return nil, addonProblem{Code: "mcp_input_invalid", Field: "state"}
			}
		}
	}
	install, service, manifest, err := a.getAddon(ctx, who.member, change.InstallID, true)
	if err != nil {
		return nil, err
	}
	frozen := addonFrozenChange{Change: &change, UpdatedAt: install.UpdatedAtMS}
	direct := who.attended && who.via == "" && install.Scope == "user"
	op := addonSetStateOp
	var next *addon.Manifest
	switch method {
	case sessiontools.UpgradePlugin:
		op = addonUpgradeOp
		candidate, diff, err := a.addonUpdateCandidate(ctx, who.member, install, manifest, change.Version, false)
		if err != nil {
			return nil, err
		}
		if addonFolderUnchanged(install, candidate) {
			if err := a.dropAddonOffer(ctx, &install); err != nil {
				return nil, err
			}
			view := a.addonView(ctx, who.member, install, service, manifest)
			return wire.PluginInstallResult{Status: "already_installed", Plugin: &view}, nil
		}
		preview := candidate.preview(addonInstallInput{})
		wireDiff := diff.Wire()
		a.fillDiffDependencies(ctx, who.member, &wireDiff, candidate.Manifest)
		next = candidate.Manifest
		frozen.Diff, frozen.CandidateHash = &wireDiff, preview.PreviewHash
		direct = direct && !diff.Widens() && install.Source != "third_party"
	case sessiontools.UninstallPlugin:
		op = addonUninstallOp
	case sessiontools.SetPluginState:
		if change.State != "active" && change.State != "disabled" {
			return nil, addonProblem{Code: "mcp_input_invalid", Field: "state"}
		}
	}
	if frozen.Affected, err = a.changeAffects(ctx, who.member, op, change, install, manifest, next); err != nil {
		return nil, err
	}
	if direct {
		result, err := a.applyAddonChange(ctx, who.member, op, frozen)
		switch out := result.(type) {
		case wire.PluginInstallResult:
			out.AffectedApps = frozen.Affected
			return out, err
		case gin.H:
			out["affectedApps"] = frozen.Affected
		}
		return result, err
	}
	return a.askAddonChange(ctx, who, service, op, change.Reason, frozen)
}

func (a *App) openFileHandlerChange(ctx context.Context, who mcpCaller, change addonChangeInput) (any, error) {
	if change.Selected == nil {
		return nil, addonProblem{Code: "mcp_input_invalid", Field: "selected"}
	}
	install, ext, err := a.fileHandlerChoice(ctx, who.member, change.InstallID, change.Extension, *change.Selected)
	if err != nil {
		return nil, err
	}
	service, err := a.addonService(ctx, install.ID)
	if err != nil {
		return nil, err
	}
	change.Extension = ext
	return a.askAddonChange(ctx, who, service, addonFileHandlerOp, change.Reason,
		addonFrozenChange{Change: &change, UpdatedAt: install.UpdatedAtMS})
}

func (a *App) askAddonChange(ctx context.Context, who mcpCaller, service mcpService, op, reason string, frozen addonFrozenChange) (any, error) {
	call, ids, err := a.openAddonDecision(ctx, who, service, op, reason, "", frozen)
	if err != nil {
		return nil, err
	}
	var stored opsStoredPreview
	_ = json.Unmarshal(call.Preview, &stored)
	return wire.PluginInstallResult{Status: "needs_confirmation", CallID: call.ID, DecisionIDs: ids,
		Preview: &stored.OpsPreview, AffectedApps: frozen.Affected}, nil
}

func (a *App) openAddonDecision(ctx context.Context, who mcpCaller, service mcpService, op, reason, key string,
	frozen addonFrozenChange) (opsCall, []string, error) {
	args, err := json.Marshal(frozen)
	if err != nil {
		return opsCall{}, nil, err
	}
	via := who.via
	if via == "" {
		via = "session"
		if service.Scope != "user" {
			via = "team_member"
		}
	}
	var action string
	if session, ok := a.sessions.Get(who.session); ok {
		action = session.TaskID
	}
	call := newOpsCall(who.member, who.session, action, via, args)
	call.AskerCredential, call.AskerName = who.asker, who.askerName
	tool := mcpCatalogTool{Name: op, Title: service.DisplayName, Risk: "write"}
	call.setTool(service, tool, args)
	return a.openOpsCall(ctx, call, service, tool, args, reason, key)
}

func addonOpsPreview(call opsCall, service mcpService, args json.RawMessage, reason string) opsStoredPreview {
	keys := map[string]string{
		addonInstallOp:     "plugin.approval.install",
		addonUpgradeOp:     "plugin.approval.upgrade",
		addonSetStateOp:    "plugin.approval.state",
		addonUninstallOp:   "plugin.approval.uninstall",
		addonDisconnectOp:  "plugin.approval.disconnect",
		addonFileHandlerOp: "plugin.approval.file_handler",
	}
	var frozen addonFrozenChange
	_ = json.Unmarshal(args, &frozen)
	key, params := keys[call.Tool], agenttext.P{}
	if change := frozen.Change; change != nil && call.Tool == addonFileHandlerOp {
		params["ext"] = change.Extension
		if change.Selected != nil && !*change.Selected {
			key = "plugin.approval.file_handler_off"
		}
	}
	text := func(locale agenttext.Locale) string {
		params["plugin"] = service.nameFor(locale)
		return agenttext.T(locale, key, params)
	}
	summary := wire.LocalText{ZH: text(agenttext.ZH), EN: text(agenttext.EN)}
	return opsStoredPreview{OpsPreview: wire.OpsPreview{Summary: summary, Lines: dependencyLines(frozen),
		Reason: reason, PreviewHash: ext.OpsPreviewHash(call.Tool, args, nil)}, VendorFields: args}
}

func (a *App) addonInstallApprovers(ctx context.Context, scope wire.MCPSource, scopeID, initiator string) ([]string, error) {
	policy := installedProvider[ext.AddonPolicy](a.plugins, personalAddonPolicy{})
	approvers, err := policy.InstallApprovers(ctx, scope, scopeID, initiator)
	if err != nil {
		return nil, err
	}
	if len(approvers) == 0 || slices.Contains(approvers, "") {
		return nil, mcpFailure("ops_not_approver", "")
	}
	slices.Sort(approvers)
	return slices.Compact(approvers), nil
}

func (a *App) confirmAddonCall(ctx context.Context, call opsCall, svc mcpService, actor, hash string, args json.RawMessage) (opsCall, error) {
	var frozen addonFrozenChange
	if json.Unmarshal(args, &frozen) != nil || hash != call.PreviewHash ||
		addonOpsPreview(call, svc, args, "").PreviewHash != call.PreviewHash {
		return a.finishAddonDecision(ctx, call, nil, addonProblem{Code: "plugin_preview_stale"})
	}
	if frozen.Change != nil {
		updated := int64(-1)
		if service, pending := a.pendingBackfill(ctx, actor, frozen.Change.InstallID); pending {
			updated = service.UpdatedAt
		} else if install, _, _, err := a.getAddon(ctx, actor, frozen.Change.InstallID, call.Tool != addonDisconnectOp); err == nil {
			updated = install.UpdatedAtMS
		}
		if updated != frozen.UpdatedAt {
			return a.finishAddonDecision(ctx, call, nil, addonProblem{Code: "plugin_preview_stale"})
		}
	}
	// Judged as the requester saw it: the card listed their apps.
	plan, stale, err := a.confirmationStale(ctx, call.Member, call.Tool, frozen)
	if err != nil || stale {
		if err == nil {
			err = mcpFailure("ops_preview_stale", "")
		}
		return a.finishAddonDecision(ctx, call, nil, err)
	}
	var result any
	if call.Tool == addonInstallOp && frozen.Install != nil {
		// The confirmer installs: management rights are checked against them and
		// they become installed_by, since later retries act as installed_by. The
		// service keeps the id allotted when the card opened; the requester stays
		// on the ops_calls row.
		input := *frozen.Install
		input.serviceID = call.ServiceID
		input.plan = plan // what was just checked is what runs
		// The call row does not record which agent asked; its approval card does,
		// and that agent is told how connecting the account went.
		var asker, askerName string
		if asker, askerName, err = a.opsCallAsker(ctx, actor, call.ID); err == nil {
			result, err = a.installAddon(ctx, mcpCaller{member: actor, requester: call.Member, session: call.SessionID, asker: asker, askerName: askerName, via: call.Via}, input)
		}
	} else {
		result, err = a.applyAddonChange(ctx, actor, call.Tool, frozen)
	}
	return a.finishAddonDecision(ctx, call, result, err)
}

func (a *App) opsCallAsker(ctx context.Context, approver, callID string) (credential, name string, err error) {
	ids, err := a.opsCalls().listDecisions(ctx, callID)
	for _, id := range ids {
		card, found, readErr := a.decisions.GetDecision(ctx, approver, id)
		if readErr != nil {
			return "", "", readErr
		}
		if found {
			return card.AskerCredential, card.AskerName, nil
		}
	}
	return "", "", err
}

func (a *App) finishAddonDecision(ctx context.Context, call opsCall, result any, runErr error) (opsCall, error) {
	if runErr == nil {
		call.Status, call.Code = "succeeded", ""
		call.Result, runErr = json.Marshal(result)
		// The receipt stays: it says what did get installed.
		if out, ok := result.(wire.PluginInstallResult); ok && out.Status == "incomplete" {
			call.Status, call.Code = "failed", failedStepCode(out.Steps)
		}
	}
	if runErr != nil && opsFailureCode(runErr) == "ops_preview_stale" {
		call.Status, call.Code = "stale", "ops_preview_stale"
	} else if runErr != nil {
		call.Status, call.Code = "failed", opsFailureCode(runErr)
		var problem addonProblem
		if errors.As(runErr, &problem) && (problem.Code == "plugin_preview_stale" || problem.Code == "plugin_revoked") {
			call.Status, call.Code = "stale", "plugin_preview_stale"
		}
	}
	call.FinishedAt = mcpNow()
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := a.opsCalls().receipt(finish, call, "confirmed")
	if err == nil {
		a.logOpsCallToAction(finish, call)
	}
	return call, err
}

func (a *App) applyAddonChange(ctx context.Context, actor, op string, frozen addonFrozenChange) (any, error) {
	change := frozen.Change
	if change == nil {
		return nil, addonProblem{Code: "plugin_preview_stale"}
	}
	switch op {
	case addonUpgradeOp:
		return a.upgradeAddon(ctx, actor, change.InstallID, change.Version, frozen.CandidateHash, true)
	case addonSetStateOp:
		if change.State == "active" && change.RunOn == nil {
			if service, pending := a.pendingBackfill(ctx, actor, change.InstallID); pending {
				return a.retryBackfillService(ctx, actor, service)
			}
		}
		if change.State == "active" {
			// A manual retry starts the automatic backoff over.
			a.addons.clearRetry(change.InstallID)
		}
		return a.setAddonState(ctx, actor, change.InstallID, change.State, change.RunOn)
	case addonFileHandlerOp:
		if change.Selected == nil {
			return nil, addonProblem{Code: "plugin_preview_stale"}
		}
		err := a.setFileHandlerSelected(ctx, actor, change.InstallID, change.Extension, *change.Selected)
		return gin.H{"installId": change.InstallID, "extension": change.Extension, "selected": *change.Selected}, err
	case addonDisconnectOp:
		return a.applyDisconnect(ctx, actor, change.InstallID, agenttext.ZH)
	case addonUninstallOp:
		kept := a.keptPlugins(ctx, actor, change.InstallID)
		err := a.uninstallAddon(ctx, actor, change.InstallID, "web")
		return gin.H{"installId": change.InstallID, "removed": true, "keptPlugins": kept}, err
	default:
		return nil, addonProblem{Code: "unknown_tool"}
	}
}
