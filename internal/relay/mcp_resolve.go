package relay

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

type mcpEffective struct {
	app            *App
	member         string
	scope          ext.MCPScope
	services       []mcpService
	skills         []mcpSkill
	toolRows       map[string][]mcpCatalogTool
	bindings       map[string]mcpBinding
	serviceWinners map[string]wire.MCPSource
	skillWinners   map[string]wire.MCPSource
}

func mcpScopeRank(scope wire.MCPSource) int {
	switch scope {
	case "org":
		return 3
	case "team":
		return 2
	case "user":
		return 1
	default:
		return 0
	}
}

func (a *App) mcpScopeFor(ctx context.Context, member string) (ext.MCPScope, error) {
	policy, err := a.mcpScopePolicy().MCPScope(ctx, member)
	if err != nil {
		return ext.MCPScope{}, err
	}
	if !policy.Active {
		return ext.MCPScope{}, nil
	}
	return policy, nil
}

func (a *App) resolveMCP(ctx context.Context, member string) (mcpEffective, error) {
	e := mcpEffective{
		app: a, member: member, toolRows: make(map[string][]mcpCatalogTool), bindings: make(map[string]mcpBinding),
		serviceWinners: make(map[string]wire.MCPSource), skillWinners: make(map[string]wire.MCPSource),
	}
	if !a.mcpEnabled() {
		return e, mcpFailure("mcp_feature_off", "")
	}
	policy, err := a.mcpScopeFor(ctx, member)
	if err != nil {
		return e, err
	}
	e.scope = policy
	var team string
	if policy.TeamLayer {
		team = policy.TeamID
	}
	e.services, err = a.mcp.store.listServices(ctx, "user", member, policy.Services, team)
	if err != nil {
		return e, err
	}
	skillIDs := slices.Concat(policy.Skills, policy.OptionalSkills)
	e.skills, err = a.mcp.store.listSkills(ctx, "user", member, skillIDs, team)
	if err != nil {
		return e, err
	}
	e.services = slices.DeleteFunc(e.services, func(s mcpService) bool { return !mcpServiceVisible(s, member, policy) })
	e.skills = slices.DeleteFunc(e.skills, func(s mcpSkill) bool { return !mcpSkillVisible(s, member, policy) })
	for _, s := range e.services {
		if mcpScopeRank(s.Scope) > mcpScopeRank(e.serviceWinners[s.Name]) {
			e.serviceWinners[s.Name] = s.Scope
		}
	}
	for _, s := range e.skills {
		if mcpScopeRank(s.Scope) > mcpScopeRank(e.skillWinners[s.Name]) {
			e.skillWinners[s.Name] = s.Scope
		}
	}
	return e, nil
}

func mcpServiceVisible(s mcpService, member string, p ext.MCPScope) bool {
	switch s.Scope {
	case "user":
		return s.ScopeID == member
	case "team":
		return p.Active && p.TeamID == s.ScopeID && (p.TeamLayer || slices.Contains(p.Services, s.ID))
	case "org":
		return p.Active && slices.Contains(p.Services, s.ID)
	default:
		return false
	}
}

func mcpSkillVisible(s mcpSkill, member string, p ext.MCPScope) bool {
	switch s.Scope {
	case "user":
		return s.ScopeID == member
	case "team":
		return p.Active && p.TeamID == s.ScopeID && (p.TeamLayer || slices.Contains(p.Skills, s.ID))
	case "org":
		return p.Active && (slices.Contains(p.Skills, s.ID) || slices.Contains(p.OptionalSkills, s.ID))
	default:
		return false
	}
}

func (a *App) mcpVisibleService(ctx context.Context, actor, id string) (mcpService, error) {
	if !a.mcpEnabled() {
		return mcpService{}, mcpFailure("mcp_feature_off", "")
	}
	service, err := a.mcp.store.getService(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return service, mcpFailure("mcp_service_not_found", "")
	}
	if err != nil {
		return service, err
	}
	policy, err := a.mcpScopeFor(ctx, actor)
	if err != nil {
		return service, err
	}
	if !mcpServiceVisible(service, actor, policy) {
		return mcpService{}, mcpFailure("mcp_service_not_found", "")
	}
	return service, nil
}

func (a *App) mcpAdminService(ctx context.Context, actor, id string) (mcpService, error) {
	if !a.mcpEnabled() {
		return mcpService{}, mcpFailure("mcp_feature_off", "")
	}
	service, err := a.mcp.store.getService(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return service, mcpFailure("mcp_service_not_found", "")
	}
	if err != nil {
		return service, err
	}
	if a.mcpScopePolicy().MCPAdmin(ctx, actor, ext.MCPScopeKind(service.Scope), service.ScopeID) {
		return service, nil
	}
	if _, err = a.mcpVisibleService(ctx, actor, id); err != nil {
		return mcpService{}, err
	}
	return mcpService{}, mcpFailure("mcp_scope_forbidden", "")
}

func (e *mcpEffective) tools(ctx context.Context, id string) ([]mcpCatalogTool, error) {
	if rows, ok := e.toolRows[id]; ok {
		return rows, nil
	}
	rows, err := e.app.mcp.store.listTools(ctx, id)
	if err == nil {
		for _, svc := range e.services {
			if svc.ID != id {
				continue
			}
			if svc.AddonInstallID != "" {
				install, loadErr := e.app.addons.getInstall(ctx, svc.AddonInstallID)
				if loadErr != nil {
					return nil, loadErr
				}
				rows, err = addonEffectiveTools(install, svc, rows)
				if err != nil {
					return nil, err
				}
			} else if svc.CatalogID == "aliyun" || svc.CatalogID == "cloudflare" {
				rows, err = e.app.currentOpsBuiltinTools(svc, rows)
				if err != nil {
					return nil, err
				}
			}
			break
		}
		e.toolRows[id] = rows
	}
	return rows, err
}

func (e *mcpEffective) binding(ctx context.Context, id string) (mcpBinding, error) {
	if b, ok := e.bindings[id]; ok {
		return b, nil
	}
	b, err := e.app.mcpReadBinding(ctx, id, e.member)
	if err == nil {
		e.bindings[id] = b
	}
	return b, err
}

func (e *mcpEffective) serviceAccess(ctx context.Context, s mcpService) (string, mcpBinding, error) {
	if winner := e.serviceWinners[s.Name]; mcpScopeRank(winner) > mcpScopeRank(s.Scope) {
		return "shadowed", mcpBinding{}, nil
	}
	if s.State == "disabled" {
		return "disabled", mcpBinding{}, nil
	}
	if (s.CatalogID != "" || s.AddonInstallID != "") && !e.app.opsEnabled() {
		return "disabled", mcpBinding{}, nil
	}
	b, err := e.binding(ctx, s.ID)
	if err != nil {
		return "", b, err
	}
	if s.CatalogID != "" && s.Scope != "user" && b.State != "revoked" {
		if variant := e.app.opsEdition(); variant != nil {
			shared, err := variant.HasSharedCredential(ctx, s.ID)
			if err != nil {
				return "", b, err
			}
			if shared {
				return "authorized", b, nil
			}
		}
	}
	return mcpBindingAccess(s, b, mcpNow()), b, nil
}

func (e *mcpEffective) toolState(s mcpService, tool mcpCatalogTool, access string) string {
	if tool.Access == "blocked" || e.app.opsToolInternal(s, tool.Name) {
		return "unknown"
	}
	if tool.Access == "grant" {
		if slices.Contains(e.scope.Revoked[s.ID], tool.Name) {
			return "grant_revoked"
		}
		if !slices.Contains(e.scope.Grants[s.ID], tool.Name) {
			return "needs_grant"
		}
	}
	switch access {
	case "available", "authorized":
		if tool.Access == "grant" {
			return "granted"
		}
		return "usable"
	case "unbound", "pending", "expired":
		return "needs_binding"
	default:
		return "unknown"
	}
}

func (e *mcpEffective) lookupExposed(ctx context.Context, exposed string) (mcpService, mcpCatalogTool, error) {
	for _, service := range e.services {
		separator := "__"
		if service.AddonInstallID != "" {
			separator = "_"
		}
		if !strings.HasPrefix(exposed, service.Name+separator) || e.serviceWinners[service.Name] != service.Scope {
			continue
		}
		tools, err := e.tools(ctx, service.ID)
		if err != nil {
			return mcpService{}, mcpCatalogTool{}, err
		}
		for _, tool := range tools {
			if tool.ExposedName == exposed && tool.Access != "blocked" {
				return service, tool, nil
			}
		}
	}
	return mcpService{}, mcpCatalogTool{}, mcpFailure("mcp_tool_not_found", "")
}

func (e *mcpEffective) skillEffect(s mcpSkill) string {
	if mcpScopeRank(e.skillWinners[s.Name]) > mcpScopeRank(s.Scope) {
		return "shadowed"
	}
	if s.State == "disabled" {
		return "disabled"
	}
	if slices.Contains(e.scope.OptionalSkills, s.ID) {
		return "team_off"
	}
	return "active"
}

func (e *mcpEffective) skillIndexRank(s mcpSkill) int {
	switch s.Scope {
	case "org":
		if slices.Contains(e.scope.Skills, s.ID) && slices.Contains(e.scope.EnabledOptionalSkills, s.ID) {
			return 2
		}
		return 4
	case "team":
		return 3
	default:
		return mcpScopeRank(s.Scope)
	}
}

func (e *mcpEffective) skillIndex() ([]wire.MCPSkillIndex, int) {
	active := make([]mcpSkill, 0, len(e.skills))
	for _, s := range e.skills {
		if e.skillEffect(s) == "active" {
			active = append(active, s)
		}
	}
	slices.SortFunc(active, func(a, b mcpSkill) int {
		if byScope := cmp.Compare(e.skillIndexRank(b), e.skillIndexRank(a)); byScope != 0 {
			return byScope
		}
		return cmp.Compare(a.Name, b.Name)
	})
	count := min(len(active), 20)
	items := make([]wire.MCPSkillIndex, 0, count)
	for _, s := range active[:count] {
		items = append(items, wire.MCPSkillIndex{Name: s.Name, Title: s.Title, Summary: mcpTrimRunes(s.Summary, 256), Source: s.Scope})
	}
	return items, len(active) - count
}

func mcpScopeName(scope wire.MCPSource) string {
	switch scope {
	case "org":
		return agenttext.T(agenttext.ZH, "mcp.scope.org", nil)
	case "team":
		return agenttext.T(agenttext.ZH, "mcp.scope.team", nil)
	default:
		return agenttext.T(agenttext.ZH, "mcp.scope.user", nil)
	}
}

func (e *mcpEffective) serviceView(ctx context.Context, s mcpService, manage bool) (MCPServiceView, error) {
	access, b, err := e.serviceAccess(ctx, s)
	if err != nil {
		return MCPServiceView{}, err
	}
	v := MCPServiceView{
		ID: s.ID, Name: s.Name, DisplayName: s.DisplayName, Source: s.Scope, SourceName: mcpScopeName(s.Scope),
		AuthKind: s.AuthKind, State: s.State, Access: access, RevokedBy: b.RevokedBy, RevokedAt: b.RevokedAt,
		Manageable: manage, CatalogAt: s.CatalogAt, Tools: make([]MCPServiceToolView, 0),
	}
	if access == "shadowed" {
		v.ShadowedBy = e.serviceWinners[s.Name]
	}
	if manage {
		v.Endpoint, v.TrustCerts = s.Endpoint, s.Auth.TrustCerts
	}
	if s.EgressMachineID != "" {
		state, name, err := e.app.machineEgressState(s)
		if err != nil {
			return v, err
		}
		v.Egress = &mcpServiceEgressView{MachineID: s.EgressMachineID, MachineName: name, State: state,
			Hosts: append([]string{}, s.EgressHosts...), PendingHosts: s.Auth.EgressPendingHosts}
	}
	switch {
	case len(s.Auth.EgressPendingHosts) != 0:
		v.Setup = "egress_hosts_required"
	case mcpClientSecretRequired(s):
		v.Setup = "client_secret_required"
	case s.CatalogNeedsBinding:
		v.Setup = "catalog_needs_binding"
	}
	tools, err := e.tools(ctx, s.ID)
	if err != nil {
		return v, err
	}
	for _, tool := range tools {
		if tool.Access == "blocked" && !manage {
			continue
		}
		mine := e.toolState(s, tool, access)
		if mine == "unknown" {
			mine = "needs_binding"
		}
		v.Tools = append(v.Tools, MCPServiceToolView{Name: tool.Name, ExposedName: tool.ExposedName, Title: tool.Title,
			Description: tool.Description, ReadOnly: tool.ReadOnly, Access: tool.Access, Mine: mine})
	}
	return v, nil
}

func (e *mcpEffective) skillView(ctx context.Context, s mcpSkill, manage bool) (SkillView, error) {
	v := SkillView{
		ID: s.ID, Name: s.Name, Title: s.Title, Summary: s.Summary, Source: s.Scope, SourceName: mcpScopeName(s.Scope),
		State: s.State, Effect: e.skillEffect(s), Manageable: manage, Version: s.Version, ToolRefs: make([]SkillToolRefView, 0, len(s.ToolRefs)),
	}
	if v.Effect == "shadowed" {
		v.ShadowedBy = e.skillWinners[s.Name]
	}
	if slices.Contains(e.scope.OptionalSkills, s.ID) {
		v.Publish = "optional"
	}
	for _, ref := range s.ToolRefs {
		status, err := e.skillToolState(ctx, ref)
		if err != nil {
			return v, err
		}
		v.ToolRefs = append(v.ToolRefs, SkillToolRefView{Ref: ref, Mine: status})
	}
	return v, nil
}

func (e *mcpEffective) skillToolState(ctx context.Context, ref string) (string, error) {
	name, toolName, ok := strings.Cut(ref, "/")
	if !ok {
		return "unknown", nil
	}
	for _, s := range e.services {
		if s.Name != name || e.serviceWinners[s.Name] != s.Scope {
			continue
		}
		tools, err := e.tools(ctx, s.ID)
		if err != nil {
			return "", err
		}
		for _, tool := range tools {
			if tool.Name != toolName {
				continue
			}
			access, _, err := e.serviceAccess(ctx, s)
			if err != nil {
				return "", err
			}
			return e.toolState(s, tool, access), nil
		}
	}
	return "unknown", nil
}

func mcpRevision(v any) string {
	raw, _ := json.Marshal(v)
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}
