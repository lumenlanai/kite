package relay

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

var mcpSkillName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)

func validateMCPSkill(s mcpSkill) error {
	if !mcpSkillName.MatchString(s.Name) {
		return mcpFailure("mcp_input_invalid", "name")
	}
	if strings.TrimSpace(s.Title) == "" || utf8.RuneCountInString(s.Title) > 255 {
		return mcpFailure("mcp_input_invalid", "title")
	}
	if len(s.Body) > 64<<10 {
		return mcpFailure("skill_body_too_large", "body")
	}
	if len(s.Summary) > 8<<10 {
		return mcpFailure("mcp_input_invalid", "summary")
	}
	if s.State != "enabled" && s.State != "disabled" {
		return mcpFailure("mcp_input_invalid", "state")
	}
	if len(s.ToolRefs) > 128 {
		return mcpFailure("mcp_input_invalid", "toolRefs")
	}
	for _, ref := range s.ToolRefs {
		service, tool, ok := strings.Cut(ref, "/")
		if !ok || !mcpServiceName.MatchString(service) || tool == "" || len(tool) > 512 {
			return mcpFailure("mcp_input_invalid", "toolRefs")
		}
	}
	return nil
}

func newMCPSkill(actor string, scope wire.MCPSource, scopeID string, in SkillInput) mcpSkill {
	now := mcpNow()
	refs := append([]string{}, in.ToolRefs...)
	return mcpSkill{
		ID: "skill_" + uuid.NewString(), Scope: scope, ScopeID: scopeID, Name: in.Name, Title: in.Title, Summary: in.Summary,
		Body: in.Body, ToolRefs: refs, State: "enabled", Version: 1, CreatedBy: actor, UpdatedBy: actor, CreatedAt: now, UpdatedAt: now,
	}
}

func (a *App) effectiveSkills(ctx context.Context, actor string, scope wire.MCPSource, scopeID string) ([]SkillView, error) {
	e, err := a.resolveMCP(ctx, actor)
	if err != nil {
		return nil, err
	}
	skills := e.skills
	if scope != "" {
		s, id, _, err := a.mcpReadScope(ctx, actor, scope, scopeID)
		if err != nil {
			return nil, err
		}
		skills, err = a.mcp.store.listSkills(ctx, s, id, nil, "")
		if err != nil {
			return nil, err
		}
	}
	views := make([]SkillView, 0, len(skills))
	for _, s := range skills {
		manage := a.mcpScopePolicy().MCPAdmin(ctx, actor, ext.MCPScopeKind(s.Scope), s.ScopeID)
		view, err := e.skillView(ctx, s, manage)
		if err != nil {
			return nil, err
		}
		views = append(views, view)
	}
	return views, nil
}

func (a *App) readSkill(ctx context.Context, actor, name string) (SkillDetail, error) {
	e, err := a.resolveMCP(ctx, actor)
	if err != nil {
		return SkillDetail{}, err
	}
	for _, s := range e.skills {
		if s.Name == name && e.skillEffect(s) == "active" {
			manage := a.mcpScopePolicy().MCPAdmin(ctx, actor, ext.MCPScopeKind(s.Scope), s.ScopeID)
			view, err := e.skillView(ctx, s, manage)
			return SkillDetail{SkillView: view, Body: s.Body}, err
		}
	}
	return SkillDetail{}, mcpFailure("mcp_service_not_found", "")
}

func (a *App) skillRecordFor(ctx context.Context, actor, id string, admin bool) (mcpSkill, bool, error) {
	s, err := a.mcp.store.getSkill(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return s, false, mcpFailure("mcp_service_not_found", "")
	}
	if err != nil {
		return s, false, err
	}
	manage := a.mcpScopePolicy().MCPAdmin(ctx, actor, ext.MCPScopeKind(s.Scope), s.ScopeID)
	if manage {
		return s, true, nil
	}
	p, err := a.mcpScopeFor(ctx, actor)
	if err != nil {
		return s, false, err
	}
	if !mcpSkillVisible(s, actor, p) {
		return s, false, mcpFailure("mcp_service_not_found", "")
	}
	if admin {
		return s, false, mcpFailure("mcp_scope_forbidden", "")
	}
	return s, false, nil
}

// suggestSkillName names a guide the person did not name after the ASCII
// words of its title; a title without any gets a random name.
func suggestSkillName(title string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(strings.TrimSpace(title)) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			b.WriteRune(r)
			dash = false
			continue
		}
		dash = true
	}
	name := b.String()
	if len(name) > 40 {
		name = strings.TrimRight(name[:40], "-")
	}
	if name == "" || name[0] < 'a' || name[0] > 'z' {
		return "guide-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:6]
	}
	return name
}

// freeSkillName picks the first suggested guide name not yet used in scope.
func (a *App) freeSkillName(ctx context.Context, scope wire.MCPSource, scopeID, title string) (string, error) {
	for _, name := range mcpNameCandidates(suggestSkillName(title), 64) {
		_, err := a.mcp.store.getSkillNamed(ctx, scope, scopeID, name)
		if errors.Is(err, sql.ErrNoRows) {
			return name, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", mcpError{code: "skill_name_taken", field: "name", conflict: scope}
}

func (a *App) createMCPSkill(ctx context.Context, actor string, in SkillInput) (mcpSkill, error) {
	scope, scopeID, err := a.mcpManageScope(ctx, actor, in.Scope, in.ScopeID)
	if err != nil {
		return mcpSkill{}, err
	}
	if in.Name == "" {
		if in.Name, err = a.freeSkillName(ctx, scope, scopeID, in.Title); err != nil {
			return mcpSkill{}, err
		}
	}
	s := newMCPSkill(actor, scope, scopeID, in)
	if err := validateMCPSkill(s); err != nil {
		return s, err
	}
	if scope == "team" {
		p, err := a.mcpScopeFor(ctx, actor)
		if err != nil {
			return s, err
		}
		candidates, err := a.mcp.store.listSkills(ctx, scope, scopeID, slices.Concat(p.Skills, p.OptionalSkills), "")
		if err != nil {
			return s, err
		}
		for _, other := range candidates {
			if other.Scope == "org" && other.Name == s.Name {
				return s, mcpError{code: "skill_name_taken", field: "name", conflict: "org"}
			}
		}
	}
	if err = a.mcp.store.createSkill(ctx, s); err != nil {
		if !mcpDuplicate(err) {
			return s, err
		}
		saved, err := a.mcp.store.getSkillNamed(ctx, scope, scopeID, in.Name)
		if err != nil {
			return s, err
		}
		if saved.Title == s.Title && saved.Summary == s.Summary && saved.Body == s.Body && slices.Equal(saved.ToolRefs, s.ToolRefs) {
			return saved, nil
		}
		return s, mcpError{code: "skill_name_taken", field: "name", conflict: scope}
	}
	a.mcpAuditMutation("skill.create", actor, s.ID)
	a.notifyMCPChanged(ctx, mcpChangedMembers(s.Scope, s.ScopeID))
	return s, nil
}

func applySkillPatch(s mcpSkill, patch SkillPatch) mcpSkill {
	if patch.Title != nil {
		s.Title = *patch.Title
	}
	if patch.Summary != nil {
		s.Summary = *patch.Summary
	}
	if patch.Body != nil {
		s.Body = *patch.Body
	}
	if patch.State != nil {
		s.State = *patch.State
	}
	if patch.ToolRefs != nil {
		s.ToolRefs = append([]string{}, (*patch.ToolRefs)...)
	}
	return s
}

func (a *App) updateMCPSkill(ctx context.Context, actor, id string, patch SkillPatch, expected int) (mcpSkill, error) {
	before, _, err := a.skillRecordFor(ctx, actor, id, true)
	if err != nil {
		return before, err
	}
	if expected != 0 && before.Version != expected {
		return before, mcpFailure("decision_stale", "")
	}
	s := applySkillPatch(before, patch)
	if err = validateMCPSkill(s); err != nil {
		return s, err
	}
	if s.Title == before.Title && s.Summary == before.Summary && s.Body == before.Body && s.State == before.State && slices.Equal(s.ToolRefs, before.ToolRefs) {
		return before, nil
	}
	s.UpdatedBy = actor
	if err = a.mcp.store.updateSkill(ctx, s); err != nil {
		if expected != 0 && errors.Is(err, errBindingStateChanged) {
			return s, mcpFailure("decision_stale", "")
		}
		return s, err
	}
	s.Version++
	a.mcpAuditMutation("skill.update", actor, s.ID)
	a.notifyMCPChanged(ctx, mcpChangedMembers(s.Scope, s.ScopeID))
	return s, nil
}

func (a *App) withdrawMCPSkill(ctx context.Context, actor, id string, expected int) error {
	s, _, err := a.skillRecordFor(ctx, actor, id, true)
	if err != nil {
		return err
	}
	if expected != 0 && s.Version != expected {
		return mcpFailure("decision_stale", "")
	}
	if err = a.mcp.store.deleteSkill(ctx, id, expected); err != nil {
		if expected != 0 && errors.Is(err, errBindingStateChanged) {
			return mcpFailure("decision_stale", "")
		}
		return err
	}
	a.mcpAuditMutation("skill.delete", actor, id)
	a.notifyMCPChanged(ctx, mcpChangedMembers(s.Scope, s.ScopeID))
	if s.Scope != "user" {
		a.mcpEntryWithdrawn(ctx, ext.MCPEntryRef{Kind: "skill", ID: id, Scope: ext.MCPScopeKind(s.Scope), ScopeID: s.ScopeID})
	}
	return nil
}

func (a *App) listSkills(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	v, err := a.effectiveSkills(c.Request.Context(), actor, wire.MCPSource(c.Query("scope")), c.Query("scopeId"))
	if err != nil {
		writeMCPError(c, err)
		return
	}
	c.JSON(http.StatusOK, v)
}

func (a *App) getSkill(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	s, manage, err := a.skillRecordFor(c.Request.Context(), actor, c.Param("id"), false)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	a.writeSkillDetail(c, actor, s, manage)
}

func (a *App) writeSkillDetail(c *gin.Context, actor string, s mcpSkill, manage bool) {
	ctx := c.Request.Context()
	e, err := a.resolveMCP(ctx, actor)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	view, err := e.skillView(ctx, s, manage)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	c.JSON(http.StatusOK, SkillDetail{SkillView: view, Body: s.Body})
}

func (a *App) postSkill(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	var in SkillInput
	if decodeStrictJSONBody(c, 256<<10, &in) != nil {
		writeMCPError(c, mcpFailure("mcp_input_invalid", ""))
		return
	}
	s, err := a.createMCPSkill(c.Request.Context(), actor, in)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	a.writeSkillDetail(c, actor, s, true)
}

func (a *App) patchSkill(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	var patch SkillPatch
	if decodeStrictJSONBody(c, 256<<10, &patch) != nil {
		writeMCPError(c, mcpFailure("mcp_input_invalid", ""))
		return
	}
	s, err := a.updateMCPSkill(c.Request.Context(), actor, c.Param("id"), patch, 0)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	a.writeSkillDetail(c, actor, s, true)
}

func (a *App) deleteSkill(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	if err := a.withdrawMCPSkill(c.Request.Context(), actor, c.Param("id"), 0); err != nil {
		writeMCPError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}
