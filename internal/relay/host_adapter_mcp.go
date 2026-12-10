package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

type hostMCP struct{ a *App }

func (a *App) MCP() ext.MCPHost { return hostMCP{a} }

func (h hostMCP) Ops() ext.OpsInternal { return opsInternalHost{h.a} }

func (h hostMCP) OpsEnabled() bool { return h.a.opsEnabled() }

func (h hostMCP) RevokeMemberAccess(ctx context.Context, id, member, by string) error {
	if !h.a.mcpEnabled() {
		return mcpFailure("mcp_feature_off", "")
	}
	if !h.a.mcpScopePolicy().MCPMemberAdmin(ctx, by, id, member) {
		return mcpFailure("mcp_scope_forbidden", "")
	}
	if err := h.a.revokeAccess(ctx, id, member, by); err != nil {
		return err
	}
	h.a.mcpAuditMutation("mcp.binding.revoke", by, id)
	return nil
}

func (h hostMCP) RestoreMemberAccess(ctx context.Context, id, member string) error {
	if !h.a.mcpEnabled() {
		return mcpFailure("mcp_feature_off", "")
	}
	return h.a.restoreAccess(ctx, id, member)
}

func (h hostMCP) ServicesChanged(ctx context.Context, members []string) {
	h.a.notifyMCPChanged(ctx, members)
}

func (h hostMCP) ServiceRecord(ctx context.Context, id string) (ext.MCPServiceRecord, bool, error) {
	if !h.a.mcpEnabled() {
		return ext.MCPServiceRecord{}, false, mcpFailure("mcp_feature_off", "")
	}
	s, err := h.a.mcp.store.getService(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return ext.MCPServiceRecord{}, false, nil
	}
	if err != nil {
		return ext.MCPServiceRecord{}, false, err
	}
	tools, err := h.a.mcp.store.listTools(ctx, id)
	if err != nil {
		return ext.MCPServiceRecord{}, false, err
	}
	out := ext.MCPServiceRecord{ID: s.ID, Scope: ext.MCPScopeKind(s.Scope), ScopeID: s.ScopeID, Name: s.Name, DisplayName: s.DisplayName, State: s.State,
		CatalogID: s.CatalogID, ServerKey: s.Auth.ServerKey}
	for _, t := range tools {
		out.Tools = append(out.Tools, ext.MCPToolRecord{Name: t.Name, Access: t.Access, ReadOnly: t.ReadOnly})
	}
	return out, true, nil
}

func (h hostMCP) SkillRecord(ctx context.Context, id string) (ext.SkillRecord, bool, error) {
	if !h.a.mcpEnabled() {
		return ext.SkillRecord{}, false, mcpFailure("mcp_feature_off", "")
	}
	s, err := h.a.mcp.store.getSkill(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return ext.SkillRecord{}, false, nil
	}
	if err != nil {
		return ext.SkillRecord{}, false, err
	}
	return ext.SkillRecord{ID: s.ID, Scope: ext.MCPScopeKind(s.Scope), ScopeID: s.ScopeID, Name: s.Name, Title: s.Title, State: s.State}, true, nil
}

func (h hostMCP) ServiceRecordsNamed(ctx context.Context, name string, teamIDs []string) ([]ext.MCPServiceRecord, error) {
	if !h.a.mcpEnabled() {
		return nil, mcpFailure("mcp_feature_off", "")
	}
	if !validMCPServiceName(name) {
		return nil, mcpFailure("mcp_input_invalid", "name")
	}
	if len(teamIDs) > 200 || slices.Contains(teamIDs, "") {
		return nil, mcpFailure("mcp_input_invalid", "teamIds")
	}
	services, err := h.a.mcp.store.findServicesNamed(ctx, name, teamIDs)
	if err != nil {
		return nil, err
	}
	records := make([]ext.MCPServiceRecord, 0, len(services))
	for _, s := range services {
		records = append(records, ext.MCPServiceRecord{ID: s.ID, Scope: ext.MCPScopeKind(s.Scope), ScopeID: s.ScopeID, Name: s.Name, DisplayName: s.DisplayName, State: s.State})
	}
	return records, nil
}

func (h hostMCP) MemberAccess(ctx context.Context, serviceID string, members []string) (map[string]string, error) {
	if !h.a.mcpEnabled() {
		return nil, mcpFailure("mcp_feature_off", "")
	}
	if len(members) == 0 || len(members) > 200 || slices.Contains(members, "") {
		return nil, mcpFailure("mcp_input_invalid", "members")
	}
	s, err := h.a.mcp.store.getService(ctx, serviceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, mcpFailure("mcp_service_not_found", "")
	}
	if err != nil {
		return nil, err
	}
	bindings, err := h.a.mcp.store.listBindings(ctx, serviceID, members)
	if err != nil {
		return nil, err
	}
	byMember := make(map[string]mcpBinding, len(bindings))
	for _, b := range bindings {
		byMember[b.Member] = b
	}
	access := make(map[string]string, len(members))
	now := mcpNow()
	for _, member := range members {
		access[member] = mcpBindingAccess(s, byMember[member], now)
	}
	return access, nil
}

func (a *App) mcpTeamDirectory() ext.MCPTeamDirectory {
	return installedProvider[ext.MCPTeamDirectory](a.plugins, nil)
}

func (a *App) mcpEntryWithdrawn(ctx context.Context, entry ext.MCPEntryRef) {
	directory := a.mcpTeamDirectory()
	if directory == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := directory.MCPEntryWithdrawn(ctx, entry); err != nil {
		a.log.Warn("MCP entry withdrawal notification failed", zap.String("kind", entry.Kind), zap.String("id", entry.ID), zap.Error(err))
	}
}

func (a *App) mcpScopeReader() ext.MCPScopeReader {
	return installedProvider[ext.MCPScopeReader](a.plugins, nil)
}

func (a *App) mcpScopePolicy() ext.MCPScopePolicy {
	return installedProvider[ext.MCPScopePolicy](a.plugins, absentHooks{})
}

func (absentHooks) MCPScope(context.Context, string) (ext.MCPScope, error) {
	return ext.MCPScope{}, nil
}

func (absentHooks) MCPAdmin(_ context.Context, actor string, scope ext.MCPScopeKind, scopeID string) bool {
	return actor != "" && scope == "user" && scopeID == actor
}

func (absentHooks) MCPMemberAdmin(context.Context, string, string, string) bool {
	return false
}

func (absentHooks) PreviewMCPScopeChange(context.Context, string, ext.MCPScopeChange) (json.RawMessage, error) {
	return nil, errors.New("mcp_scope_forbidden")
}

func (absentHooks) ApplyMCPScopeChange(context.Context, string, ext.MCPScopeChange) error {
	return errors.New("mcp_scope_forbidden")
}

// LinkServers exposes the core SSH matcher to an edition that also has its own servers.
func (h hostMCP) LinkServers(ctx context.Context, actor, serviceID string, rows []wire.OpsResource) error {
	return (defaultOpsServerLinker{h.a}).LinkServers(ctx, actor, serviceID, rows)
}
