package relay

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

func customCredentialState(service mcpService, access string) string {
	if service.AuthKind == "none" {
		return "none"
	}
	switch access {
	case "authorized", "available":
		return "ready"
	case "expired", "revoked":
		return access
	default:
		return "needs_binding"
	}
}

func addonCustomKind(id string) wire.PluginKind {
	switch {
	case strings.HasPrefix(id, "mcp_"):
		return "custom_tools"
	case strings.HasPrefix(id, "skill_"):
		return "custom_guide"
	default:
		return ""
	}
}

func customServiceAddon(ctx context.Context, e *mcpEffective, service mcpService, editable bool) (wire.PluginView, error) {
	view := wire.PluginView{InstallID: service.ID, ServiceID: service.ID, Kind: "custom_tools", Source: "custom",
		Name: service.Name, Scope: service.Scope, Category: "custom", State: "active", Editable: editable,
		DisplayName: wire.LocalText{ZH: service.DisplayName, EN: service.DisplayName},
		RunOn:       wire.PluginRunOn{Kind: "remote", MachineID: service.EgressMachineID}, Cards: []wire.PluginCard{},
		Custom: &wire.PluginCustom{AuthKind: service.AuthKind, Audience: customAddonAudience(service.Scope)}}
	if service.State == "disabled" {
		view.State = "disabled"
	}
	if service.CatalogAt == 0 {
		view.Code = "catalog_unread"
	}
	if endpoint, err := url.Parse(service.Endpoint); err == nil {
		view.Custom.EndpointHost = endpoint.Hostname()
	}
	if service.EgressMachineID != "" {
		view.RunOn.MachineName = e.app.machineDisplayName(service.EgressMachineID)
	}
	binding, err := e.binding(ctx, service.ID)
	if err != nil {
		return wire.PluginView{}, err
	}
	view.CredentialState = customCredentialState(service, mcpBindingAccess(service, binding, mcpNow()))
	rows, err := e.tools(ctx, service.ID)
	if err != nil {
		return wire.PluginView{}, err
	}
	view.Permissions = wire.PluginPermissions{Tools: make([]wire.PluginTool, 0, len(rows)),
		Hosts: []string{}, RunOptions: []string{"remote"}}
	for _, row := range rows {
		view.Permissions.Tools = append(view.Permissions.Tools, wire.PluginTool{
			Name: row.ExposedName, Label: wire.LocalText{ZH: row.Title, EN: row.Title}, Risk: opsRisk(row),
			ConfirmWrite: row.Access == "grant" || row.WriteMode == "ask",
		})
	}
	return view, nil
}

func customSkillAddon(e *mcpEffective, skill mcpSkill, editable bool) wire.PluginView {
	view := wire.PluginView{InstallID: skill.ID, SkillID: skill.ID, Kind: "custom_guide", Source: "custom",
		Name: skill.Name, Scope: skill.Scope, Category: "custom", State: "active", Editable: editable,
		DisplayName: wire.LocalText{ZH: skill.Title, EN: skill.Title},
		Description: wire.LocalText{ZH: skill.Summary, EN: skill.Summary}, CredentialState: "none",
		Cards: []wire.PluginCard{}, Permissions: wire.PluginPermissions{Tools: []wire.PluginTool{}, Hosts: []string{}, RunOptions: []string{}},
		Custom: &wire.PluginCustom{When: skill.Summary, Body: skill.Body, Audience: customAddonAudience(skill.Scope),
			ToolRefs: make([]wire.PluginToolRef, 0, len(skill.ToolRefs))}}
	if skill.State == "disabled" {
		view.State = "disabled"
	} else if effect := e.skillEffect(skill); effect == "shadowed" || effect == "team_off" {
		view.Code = effect
	}
	for _, ref := range skill.ToolRefs {
		view.Custom.ToolRefs = append(view.Custom.ToolRefs, wire.PluginToolRef{Name: ref, Ref: ref})
	}
	return view
}

func customAddonAudience(scope wire.MCPSource) wire.PluginAudience {
	if scope == "user" {
		return wire.PluginAudience{Scope: "user"}
	}
	return wire.PluginAudience{Scope: "team"}
}

func (a *App) getCustomAddon(ctx context.Context, actor, id string) (wire.PluginView, error) {
	e, err := a.resolveMCP(ctx, actor)
	if err != nil {
		return wire.PluginView{}, err
	}
	switch addonCustomKind(id) {
	case "custom_tools":
		svc, err := a.mcpVisibleService(ctx, actor, id)
		if err != nil {
			return wire.PluginView{}, err
		}
		if svc.CatalogID != "" || svc.AddonInstallID != "" {
			return wire.PluginView{}, mcpFailure("mcp_scope_forbidden", "")
		}
		editable := a.mcpScopePolicy().MCPAdmin(ctx, actor, ext.MCPScopeKind(svc.Scope), svc.ScopeID)
		return customServiceAddon(ctx, &e, svc, editable)
	case "custom_guide":
		skill, editable, err := a.skillRecordFor(ctx, actor, id, false)
		if err != nil {
			return wire.PluginView{}, err
		}
		if skill.AddonInstallID != "" {
			return wire.PluginView{}, mcpFailure("mcp_scope_forbidden", "")
		}
		return customSkillAddon(&e, skill, editable), nil
	default:
		return wire.PluginView{}, addonProblem{Code: "not_found"}
	}
}

func (a *App) customPluginLifecycle(ctx context.Context, who mcpCaller, id, op string) (any, error) {
	if who.delegated {
		return nil, mcpFailure("mcp_scope_forbidden", "")
	}
	if !who.attended {
		return nil, mcpFailure("mcp_attended_required", "")
	}
	switch addonCustomKind(id) {
	case "custom_tools":
		service, err := a.mcpAdminService(ctx, who.member, id)
		if err != nil || service.AddonInstallID != "" || service.CatalogID != "" {
			return nil, mcpFailure("mcp_scope_forbidden", "")
		}
		raw, _ := json.Marshal(mcpServiceChange{Op: op, Scope: service.Scope, ServiceID: id, CustomPlugin: true})
		return a.openMCPChangeCard(ctx, who, raw)
	case "custom_guide":
		skill, _, err := a.skillRecordFor(ctx, who.member, id, true)
		if err != nil || skill.AddonInstallID != "" {
			return nil, mcpFailure("mcp_scope_forbidden", "")
		}
		raw, _ := json.Marshal(mcpSkillChange{Op: op, Scope: skill.Scope, SkillID: id, CustomPlugin: true})
		return a.openSkillChangeCard(ctx, who, raw)
	default:
		return nil, addonProblem{Code: "not_found"}
	}
}

func (a *App) changeCustomAddonWeb(ctx context.Context, actor, id, state string) (wire.PluginView, error) {
	next := "enabled"
	if state == "disabled" {
		next = "disabled"
	}
	switch addonCustomKind(id) {
	case "custom_tools":
		service, err := a.mcpAdminService(ctx, actor, id)
		if err != nil || service.AddonInstallID != "" || service.CatalogID != "" {
			return wire.PluginView{}, mcpFailure("mcp_scope_forbidden", "")
		}
		if state == "delete" {
			return wire.PluginView{}, a.withdrawMCPService(ctx, actor, id, service.UpdatedAt)
		}
		if _, err := a.changeMCPService(ctx, actor, id, MCPServicePatch{State: &next}, service.UpdatedAt); err != nil {
			return wire.PluginView{}, err
		}
	case "custom_guide":
		skill, _, err := a.skillRecordFor(ctx, actor, id, true)
		if err != nil || skill.AddonInstallID != "" {
			return wire.PluginView{}, mcpFailure("mcp_scope_forbidden", "")
		}
		if state == "delete" {
			return wire.PluginView{}, a.withdrawMCPSkill(ctx, actor, id, skill.Version)
		}
		if _, err := a.updateMCPSkill(ctx, actor, id, SkillPatch{State: &next}, skill.Version); err != nil {
			return wire.PluginView{}, err
		}
	}
	return a.getCustomAddon(ctx, actor, id)
}
