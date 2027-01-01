package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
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
	decisionKindMCPChange   = "mcp_change"
	decisionKindSkillChange = "skill_change"
	mcpDecisionClaim        = "mcp_applying"
)

type mcpServiceChange struct {
	CustomPlugin    bool                `json:"customPlugin,omitempty"`
	EgressMachineID *string             `json:"egressMachineId,omitempty"`
	Op              string              `json:"op"`
	Scope           wire.MCPSource      `json:"scope,omitempty"`
	ServiceID       string              `json:"serviceId,omitempty"`
	Service         json.RawMessage     `json:"service,omitempty"`
	Tools           []MCPToolInput      `json:"tools,omitempty"`
	Change          *ext.MCPScopeChange `json:"change,omitempty"`
	Limits          *mcpLimitsChange    `json:"limits,omitempty"`
}

type mcpSkillChange struct {
	CustomPlugin bool                `json:"customPlugin,omitempty"`
	Op           string              `json:"op"`
	Scope        wire.MCPSource      `json:"scope"`
	SkillID      string              `json:"skillId,omitempty"`
	Skill        json.RawMessage     `json:"skill,omitempty"`
	Change       *ext.MCPScopeChange `json:"change,omitempty"`
}

type mcpFrozenChange struct {
	Request json.RawMessage `json:"request"`
	Preview json.RawMessage `json:"preview"`
	Hash    string          `json:"hash"`
}

type mcpCaller struct {
	member      string
	delegated   bool
	attended    bool
	en          bool
	session     string
	asker       string
	askerName   string
	requester   string // whose session it is, when another member confirms
	via         string
	compatEntry string
	app         *appIdentity
}

// userDirect reports whether the caller acts as the account owner directly: the
// web page. An application never does.
func (c mcpCaller) userDirect() bool {
	return c.via == "web"
}

func (a *App) handleMCPManagementAction(machine string, request wire.ActionToolRequest) {
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	defer cancel()
	if sessiontools.IsFlow(request.Method) {
		switch {
		case a.flowWorker(request.SessionID):
			a.finishActionToolRequest(machine, request, nil, actionError("unknown_tool", "unknown_tool"))
			return
		case len(request.Arguments) > maxActionToolArgumentBytes(request.Method):
			a.finishActionToolRequest(machine, request, nil, actionError("request_too_large", "request_too_large"))
			return
		}
	}
	identity, err := a.mcpSessionFor(ctx, machine, request.SessionID)
	if err != nil {
		a.finishActionToolRequest(machine, request, nil, actionError("session_identity_denied", ""))
		return
	}
	who := mcpCaller{member: identity.member, attended: identity.attended, en: identity.en, session: request.SessionID, via: identity.via}
	data, err := a.mcpManagementCall(ctx, who, request.Method, request.Arguments)
	if err != nil {
		if code, next, raw, refused := flowToolRefusal(err, who.en); refused {
			a.sendActionToolResponse(machine, wire.ActionToolResponse{
				ReqID: request.ReqID, SessionID: request.SessionID, Status: wire.ActionToolStatusError,
				ErrorCode: code, Message: next, Detail: raw,
			})
			return
		}
		code, next, detail := mcpManagementError(err, request.Method, who.en)
		var problem mcpError
		var addonErr addonProblem
		if errors.As(err, &problem) || errors.As(err, &addonErr) {
			raw, _ := json.Marshal(detail)
			a.sendActionToolResponse(machine, wire.ActionToolResponse{
				ReqID: request.ReqID, SessionID: request.SessionID, Status: wire.ActionToolStatusError,
				ErrorCode: code, Message: next, Detail: raw,
			})
			return
		}
		err = actionError(code, next)
	}
	a.finishActionToolRequest(machine, request, data, err)
}

func (a *App) mcpManagementCall(ctx context.Context, who mcpCaller, method string, raw json.RawMessage) (any, error) {
	ctx, release, err := a.operationHooks().Admit(ctx, who.member)
	if err != nil {
		return nil, actionError("session_identity_denied", "")
	}
	defer release()
	if !a.mcpEnabled() {
		return nil, actionError("mcp_feature_off", "")
	}
	if sessiontools.IsNotifyTool(method) {
		if a.notifyToolsUnavailable() {
			return nil, actionError("not_available", "")
		}
		return a.callNotifyChannelTool(ctx, who, method, raw)
	}
	if sessiontools.IsPluginTool(method) {
		if a.pluginToolUnavailable(method) {
			return nil, actionError("unknown_tool", "")
		}
		return a.callAddonTool(ctx, who, method, raw)
	}
	if sessiontools.IsOps(method) {
		if !a.opsEnabled() {
			return nil, actionError("mcp_feature_off", "")
		}
		return a.callOpsTool(ctx, who, method, raw)
	}
	if sessiontools.IsFlow(method) {
		if !a.opsEnabled() {
			return nil, actionError("mcp_feature_off", "")
		}
		return a.callFlowTool(ctx, who, method, raw)
	}
	if method == sessiontools.CallMCPTool && a.opsEnabled() {
		var machine string
		if session, found := a.sessions.Get(who.session); found {
			machine = session.MachineID
		}
		entry := who.compatEntry
		if who.delegated {
			entry = "delegated"
		}
		result, denied, _ := a.mcpServicesCall(ctx, mcpSessionIdentity{member: who.member, attended: who.attended, en: who.en,
			via: who.via, asker: who.asker, compatEntry: entry}, machine, who.session, raw)
		if denied != nil {
			return gin.H{"content": []gin.H{{"type": "text", "text": denied.Next}}, "isError": true, "structuredContent": denied}, nil
		}
		return result, nil
	}
	switch {
	case sessiontools.IsMCPServiceRead(method):
		return a.mcpManagementRead(ctx, who.member, method, raw)
	case method == sessiontools.PreviewMCPLimitsChange:
		return a.openMCPLimitsChangeCard(ctx, who, raw)
	case !who.attended:
		return nil, mcpFailure("mcp_attended_required", "")
	case method == sessiontools.PreviewMCPServiceChange:
		return a.openMCPChangeCard(ctx, who, raw)
	case method == sessiontools.PreviewSkillChange:
		return a.openSkillChangeCard(ctx, who, raw)
	default:
		return nil, actionError("unknown_tool", "")
	}
}

func mcpManagementError(err error, method string, en bool) (code, next string, detail MCPErrorResponse) {
	var dispatch actionDispatchError
	if errors.As(err, &dispatch) {
		return dispatch.code, dispatch.message, MCPErrorResponse{Code: dispatch.code, Message: dispatch.message}
	}
	code = mcpFailureCode(err)
	next = code
	locale := agenttext.ZH
	if en {
		locale = agenttext.EN
	}
	if code == "mcp_scope_forbidden" && (method == sessiontools.GetMCPLimits || method == sessiontools.PreviewMCPLimitsChange) {
		next = agenttext.T(locale, "mcp.limits.forbidden.next", nil)
	}
	switch code {
	case "ops_not_allowed", "ops_policy_invalid", "ops_policy_forbidden", "ops_policy_stale":
		next = agenttext.T(locale, "ops.error."+code, nil)
	}
	if code == "mcp_input_invalid" && method == sessiontools.ListOpsResources {
		next = agenttext.T(locale, "ops.error.mcp_input_invalid", nil)
	}
	if code == "mcp_members_too_many" {
		next = agenttext.T(locale, "mcp.error.mcp_members_too_many", nil)
	}
	var problem mcpError
	errors.As(err, &problem)
	problem.code = code
	if message := mcpCheckMessage(code, en, problem, true); message != "" {
		next = message
	}
	detail = problem.response(next, en)
	var addonErr addonProblem
	if errors.As(err, &addonErr) {
		detail.Field = addonErr.Field
		detail.Reason = addonErr.Reason
		detail.RetryAfterSec = addonErr.RetryAfterSec
		detail.InstallID, detail.ServiceID = addonErr.InstallID, addonErr.ServiceID
		detail.NeedCore = addonErr.NeedCore
		detail.Use = addonErr.Use
		detail.Retryable = addonRetryable(addonErr.Code)
		detail.AvailableVersion = addonErr.AvailableVersion
		detail.CurrentVersion = addonErr.CurrentVersion
		if message := addonAgentMessage(addonErr, locale); message != "" {
			next, detail.Message = message, message
		}
	}
	return code, next, detail
}

func isMCPChangeRef(id string) bool {
	return strings.HasPrefix(id, "mc_") || strings.HasPrefix(id, "sk_")
}

func mcpHasSecretFields(v any) bool {
	switch value := v.(type) {
	case map[string]any:
		for key, field := range value {
			if addon.SecretKeyName(key) || mcpHasSecretFields(field) {
				return true
			}
		}
	case []any:
		for _, field := range value {
			if mcpHasSecretFields(field) {
				return true
			}
		}
	}
	return false
}

func (a *App) openMCPChangeCard(ctx context.Context, who mcpCaller, raw json.RawMessage) (any, error) {
	var request mcpServiceChange
	if decodeActionArguments(raw, &request) != nil || request.Op == "set_limits" {
		return nil, mcpFailure("mcp_input_invalid", "op")
	}
	return a.openMCPChange(ctx, who, "mc_", agenttext.T(agenttext.ZH, "mcp.change.title", nil), raw)
}

func (a *App) openMCPLimitsChangeCard(ctx context.Context, who mcpCaller, raw json.RawMessage) (any, error) {
	actor := who.member
	if !a.hasRole(actor, RoleSystemAdmin) {
		return nil, mcpFailure("mcp_scope_forbidden", "")
	}
	if !who.attended {
		return nil, mcpFailure("mcp_attended_required", "")
	}
	var input mcpLimitRequest
	if err := decodeActionArguments(raw, &input); err != nil {
		return nil, mcpLimitInputError(err)
	}
	if input.Version == nil || *input.Version < 0 {
		return nil, mcpFailure("mcp_input_invalid", "version")
	}
	before, version, _, _, err := a.mcp.store.limits(ctx)
	if err != nil {
		return nil, mcpFailure("mcp_quota_unavailable", "")
	}
	if *input.Version != version {
		return nil, mcpFailure("mcp_limits_stale", "")
	}
	after, err := input.Values.merge(before, false)
	if err != nil {
		return nil, err
	}
	if before == after {
		return nil, mcpFailure("mcp_input_invalid", "values")
	}
	body, err := json.Marshal(mcpServiceChange{Op: "set_limits", Limits: &mcpLimitsChange{Version: version, Values: after}})
	if err != nil {
		return nil, err
	}
	locale := agenttext.ZH
	if who.en {
		locale = agenttext.EN
	}
	return a.openMCPChange(ctx, who, "mc_", agenttext.T(locale, "mcp.limits.change.title", nil), body)
}

func (a *App) previewMCPLimitsChange(ctx context.Context, actor string, change mcpLimitsChange, confirming bool) (wire.MCPChangePreview, int64, mcpChangeApply, error) {
	p := wire.MCPChangePreview{Op: "set_limits"}
	if !a.hasRole(actor, RoleSystemAdmin) {
		return p, 0, nil, mcpFailure("mcp_scope_forbidden", "")
	}
	before, version, _, _, err := a.mcp.store.limits(ctx)
	if err != nil {
		return p, 0, nil, mcpFailure("mcp_quota_unavailable", "")
	}
	if version != change.Version {
		return p, 0, nil, mcpFailure("mcp_limits_stale", "")
	}
	if before == change.Values {
		return p, 0, nil, mcpFailure("mcp_input_invalid", "values")
	}
	p.Limits = &wire.MCPChangeLimits{Version: version, Before: wire.MCPLimitValues(before), After: wire.MCPLimitValues(change.Values)}
	if !confirming {
		p.Limits.Recommended = wire.MCPLimitValues(mcpLimitRecommendation(a.mcp.resources()))
	}
	return p, version, func(ctx context.Context) error {
		id, _ := ctx.Value(mcpDecisionIDContextKey{}).(string)
		_, err := a.setMCPLimits(ctx, actor, id, version, change.Values)
		switch mcpFailureCode(err) {
		case "mcp_limits_stale", "mcp_scope_forbidden":
			return mcpFailure("decision_stale", "")
		}
		return err
	}, nil
}

func (a *App) openSkillChangeCard(ctx context.Context, who mcpCaller, raw json.RawMessage) (any, error) {
	return a.openMCPChange(ctx, who, "sk_", agenttext.T(agenttext.ZH, "mcp.skill.change.title", nil), raw)
}

func (a *App) openMCPChange(ctx context.Context, who mcpCaller, prefix, question string, raw json.RawMessage) (any, error) {
	actor := who.member
	var value map[string]any
	if len(raw) > 256<<10 || json.Unmarshal(raw, &value) != nil || value == nil || mcpHasSecretFields(value) {
		return nil, mcpFailure("mcp_input_invalid", "")
	}
	normalized, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	frozen, _, err := a.prepareMCPChange(ctx, actor, prefix, normalized, false)
	if err != nil {
		return nil, err
	}
	release, err := a.mcp.decisions.LockCtx(ctx, actor+"|"+prefix+"|"+frozen.Hash)
	if err != nil {
		return nil, err
	}
	defer release()
	pending, err := a.decisions.ListDecisions(ctx, actor, true, 200)
	if err != nil {
		return nil, err
	}
	for _, d := range pending {
		if strings.HasPrefix(d.ID, prefix) && (d.ExpiresAt == nil || time.Now().Before(*d.ExpiresAt)) {
			var saved mcpFrozenChange
			if json.Unmarshal([]byte(d.Context), &saved) == nil && saved.Hash == frozen.Hash {
				return gin.H{"decisionId": d.ID, "preview": saved.Preview}, nil
			}
		}
	}
	record, err := json.Marshal(frozen)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	exp := now.Add(24 * time.Hour)
	card, inserted, err := a.decisions.CreateDecision(ctx, AgentDecision{
		ID: prefix + uuid.NewString(), Owner: actor, SessionID: who.session, AskerCredential: who.asker, AskerName: who.askerName, Question: question, Context: string(record),
		Options: []string{agenttext.T(agenttext.ZH, "mcp.change.confirm", nil), agenttext.T(agenttext.ZH, "mcp.change.reject", nil)}, Persistent: true, CreatedAt: now, ExpiresAt: &exp,
	})
	if err != nil {
		return nil, err
	}
	if inserted {
		a.announceDecision(card)
	}
	return gin.H{"decisionId": card.ID, "preview": frozen.Preview}, nil
}

type mcpDecisionIDContextKey struct{}

type mcpCreatedServiceKey struct{}

type mcpCreatedService struct{ id string }

type mcpChangeApply func(context.Context) error

func (a *App) prepareMCPChange(ctx context.Context, actor, prefix string, raw json.RawMessage, confirming bool) (mcpFrozenChange, mcpChangeApply, error) {
	frozen := mcpFrozenChange{Request: raw}
	var apply mcpChangeApply
	var err error
	if prefix == "mc_" {
		var req mcpServiceChange
		if decodeActionArguments(raw, &req) != nil {
			return frozen, nil, mcpFailure("mcp_input_invalid", "")
		}
		if req.Change != nil {
			if err := normalizeMCPScopeMembers(req.Change); err != nil {
				return frozen, nil, err
			}
		}
		preview, version, run, err := a.previewMCPChange(ctx, actor, req, confirming)
		if err != nil {
			return frozen, nil, err
		}
		if preview.Limits != nil {
			frozen.Hash = mcpRevision([]any{"set_limits", version, preview.Limits.After})
		} else {
			frozen.Hash = mcpRevision([]any{raw, preview, version})
		}
		preview.PreviewHash = frozen.Hash
		frozen.Preview, err = json.Marshal(preview)
		return frozen, run, err
	}
	var req mcpSkillChange
	if decodeActionArguments(raw, &req) != nil {
		return frozen, nil, mcpFailure("mcp_input_invalid", "")
	}
	if req.Change != nil {
		if err := normalizeMCPScopeMembers(req.Change); err != nil {
			return frozen, nil, err
		}
	}
	preview, version, apply, err := a.previewMCPSkillChange(ctx, actor, req)
	if err != nil {
		return frozen, nil, err
	}
	frozen.Hash = mcpRevision([]any{raw, preview, version})
	preview.PreviewHash = frozen.Hash
	frozen.Preview, err = json.Marshal(preview)
	return frozen, apply, err
}

// mcpMaxScopeMembers 是一次发布最多能指定的成员数。
const mcpMaxScopeMembers = 200

// normalizeMCPScopeMembers 按首次出现顺序去重 change.MemberIDs，空串与超限都报错，不截断。
func normalizeMCPScopeMembers(change *ext.MCPScopeChange) error {
	if len(change.MemberIDs) == 0 {
		change.MemberIDs = nil
		return nil
	}
	seen := make(map[string]struct{}, len(change.MemberIDs))
	ids := make([]string, 0, len(change.MemberIDs))
	for _, id := range change.MemberIDs {
		if id == "" {
			return mcpFailure("mcp_input_invalid", "memberIds")
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) > mcpMaxScopeMembers {
		return mcpError{code: "mcp_members_too_many", field: "memberIds", limit: mcpMaxScopeMembers}
	}
	change.MemberIDs = ids
	return nil
}

func (a *App) previewMCPChange(ctx context.Context, actor string, r mcpServiceChange, confirming bool) (wire.MCPChangePreview, int64, mcpChangeApply, error) {
	if r.Op == "set_limits" {
		if r.Limits == nil {
			return wire.MCPChangePreview{}, 0, nil, mcpFailure("mcp_input_invalid", "limits")
		}
		return a.previewMCPLimitsChange(ctx, actor, *r.Limits, confirming)
	}
	if r.Limits != nil {
		return wire.MCPChangePreview{}, 0, nil, mcpFailure("mcp_input_invalid", "limits")
	}
	p := wire.MCPChangePreview{Op: r.Op, Scope: string(r.Scope), ScopeName: mcpScopeName(r.Scope), ServiceID: r.ServiceID}
	if r.Change != nil {
		err := a.previewPluginMCPChange(ctx, actor, r.Op, *r.Change, &p)
		return p, 0, a.applyPluginMCPChange(actor, *r.Change), err
	}
	if r.Op == "create" {
		var in MCPServiceInput
		if decodeActionArguments(r.Service, &in) != nil {
			return p, 0, nil, mcpFailure("mcp_input_invalid", "service")
		}
		in.Scope, in.Confirm = r.Scope, false
		if r.Tools != nil {
			in.Tools = r.Tools
		}
		apply := func(ctx context.Context) error {
			service, _, err := a.registerMCPService(ctx, actor, in)
			if holder, _ := ctx.Value(mcpCreatedServiceKey{}).(*mcpCreatedService); err == nil && holder != nil {
				holder.id = service.ID
			}
			return err
		}
		if in.EgressMachineID != nil && *in.EgressMachineID != "" {
			if err := validateMCPService(in); err != nil {
				return p, 0, nil, err
			}
			if _, _, err := a.mcpManageScope(ctx, actor, in.Scope, in.ScopeID); err != nil {
				return p, 0, nil, err
			}
			if len(in.EgressHosts) != 0 || len(in.Tools) != 0 {
				return p, 0, nil, mcpFailure("mcp_input_invalid", "service")
			}
			target := mcpService{Scope: in.Scope, ScopeID: actor, Endpoint: in.Endpoint, EgressMachineID: *in.EgressMachineID}
			if err := a.checkMCPEgress(ctx, target, true); err != nil {
				return p, 0, nil, err
			}
			p.Name, p.DisplayName, p.Endpoint = in.Name, in.DisplayName, in.Endpoint
			p.Egress = &wire.MCPChangeEgress{Machine: a.machineDisplayName(target.EgressMachineID),
				Plain: strings.HasPrefix(in.Endpoint, "http://")}
			p.CheckAfterConfirm = true
			in.Confirm = true
			return p, 0, apply, nil
		}
		existing, check, err := a.registerMCPService(ctx, actor, in)
		if err != nil {
			return p, 0, nil, err
		}
		p.Name, p.DisplayName, p.Endpoint, p.AuthKind = in.Name, in.DisplayName, in.Endpoint, check.AuthKind
		p.Outcome = check.Outcome
		for _, tool := range check.Tools {
			p.Tools = append(p.Tools, wire.MCPChangeTool{Name: tool.Name, Access: tool.Access, ReadOnly: tool.ReadOnly})
		}
		in.Confirm = true
		if existing.ID == "" {
			in.Tools = check.Tools
		}
		return p, 0, apply, nil
	}
	var service mcpService
	var err error
	if r.Op == "disconnect" {
		service, err = a.mcpVisibleService(ctx, actor, r.ServiceID)
	} else {
		service, err = a.mcpAdminService(ctx, actor, r.ServiceID)
	}
	if err != nil {
		return p, 0, nil, err
	}
	if r.Scope != service.Scope {
		return p, 0, nil, mcpFailure("mcp_input_invalid", "scope")
	}
	if r.CustomPlugin && (service.AddonInstallID != "" || service.CatalogID != "") {
		return p, 0, nil, mcpFailure("mcp_scope_forbidden", "")
	}
	if service.AddonInstallID != "" {
		return p, 0, nil, mcpFailure("mcp_service_managed_by_plugin", "")
	}
	p.Name, p.DisplayName, p.AuthKind = service.Name, service.DisplayName, service.AuthKind
	if r.Op == "set_egress" {
		if service.Scope != "user" || r.EgressMachineID == nil || len(*r.EgressMachineID) > 64 {
			return p, 0, nil, mcpFailure("mcp_input_invalid", "egressMachineId")
		}
		old := service
		service.EgressMachineID = *r.EgressMachineID
		if err := a.checkMCPEgress(ctx, service, true); err != nil {
			return p, 0, nil, err
		}
		p.Endpoint, p.AuthKind = service.Endpoint, ""
		p.Egress = &wire.MCPChangeEgress{Machine: a.machineDisplayName(service.EgressMachineID),
			Before: a.machineDisplayName(old.EgressMachineID),
			Plain:  service.EgressMachineID != "" && strings.HasPrefix(service.Endpoint, "http://")}
		p.CheckAfterConfirm = true
		return p, old.UpdatedAt, func(ctx context.Context) error {
			_, err := a.changeMCPService(ctx, actor, old.ID, MCPServicePatch{EgressMachineID: r.EgressMachineID}, old.UpdatedAt)
			return err
		}, nil
	}
	if r.EgressMachineID != nil {
		return p, 0, nil, mcpFailure("mcp_input_invalid", "egressMachineId")
	}
	tools, err := a.mcp.store.listTools(ctx, service.ID)
	if err != nil {
		return p, 0, nil, err
	}
	switch r.Op {
	case "delete":
		p.Endpoint = service.Endpoint
		p.Deletes = &wire.MCPChangeDeletes{}
		p.Deletes.Bindings, err = a.mcp.store.bindingCount(ctx, service.ID)
		for _, t := range tools {
			p.Tools = append(p.Tools, wire.MCPChangeTool{Name: t.Name, Access: t.Access, ReadOnly: t.ReadOnly})
		}
		return p, service.UpdatedAt, func(ctx context.Context) error {
			return a.withdrawMCPService(ctx, actor, service.ID, service.UpdatedAt)
		}, err
	case "refresh":
		return p, service.UpdatedAt, func(ctx context.Context) error { return a.refreshServiceCatalog(ctx, service, actor) }, nil
	case "disconnect":
		b, err := a.mcpReadBinding(ctx, service.ID, actor)
		if err != nil {
			return p, 0, nil, err
		}
		if b.State == "revoked" {
			return p, 0, nil, mcpFailure("mcp_access_revoked", "")
		}
		return p, b.UpdatedAt, func(ctx context.Context) error { return a.disconnectMCP(ctx, service.ID, actor) }, nil
	case "update", "enable", "disable":
		var patch MCPServicePatch
		if len(r.Service) > 0 && decodeActionArguments(r.Service, &patch) != nil {
			return p, 0, nil, mcpFailure("mcp_input_invalid", "service")
		}
		if patch.TrustCerts != nil {
			return p, 0, nil, mcpFailure("mcp_input_invalid", "auth.trustCerts")
		}
		if patch.EgressMachineID != nil || len(patch.EgressHosts) != 0 {
			return p, 0, nil, mcpFailure("mcp_input_invalid", "op")
		}
		if r.Tools != nil {
			patch.Tools = r.Tools
		}
		if r.Op == "enable" {
			state := "enabled"
			patch.State = &state
		}
		if r.Op == "disable" {
			state := "disabled"
			patch.State = &state
		}
		if patch.DisplayName != nil {
			p.DisplayName = *patch.DisplayName
		}
		before := append([]mcpCatalogTool(nil), tools...)
		if err := configureMCPCatalog(service.Scope, tools, patch.Tools); err != nil {
			return p, 0, nil, err
		}
		for i, t := range tools {
			old := before[i]
			if t.Access != old.Access || t.ReadOnly != old.ReadOnly {
				p.Tools = append(p.Tools, wire.MCPChangeTool{Name: t.Name, Access: t.Access, ReadOnly: t.ReadOnly,
					Before: &wire.MCPChangeTool{Name: old.Name, Access: old.Access, ReadOnly: old.ReadOnly}})
			}
		}
		return p, service.UpdatedAt, func(ctx context.Context) error {
			_, err := a.changeMCPService(ctx, actor, service.ID, patch, service.UpdatedAt)
			return err
		}, nil
	default:
		return p, 0, nil, mcpFailure("mcp_input_invalid", "op")
	}
}

func (a *App) previewMCPSkillChange(ctx context.Context, actor string, r mcpSkillChange) (wire.SkillChangePreview, int, mcpChangeApply, error) {
	p := wire.SkillChangePreview{Op: r.Op, Scope: string(r.Scope), ScopeName: mcpScopeName(r.Scope), SkillID: r.SkillID}
	if r.Change != nil {
		err := a.previewPluginMCPChange(ctx, actor, r.Op, *r.Change, &p)
		return p, 0, a.applyPluginMCPChange(actor, *r.Change), err
	}
	if r.Op == "create" {
		var in SkillInput
		if decodeActionArguments(r.Skill, &in) != nil {
			return p, 0, nil, mcpFailure("mcp_input_invalid", "skill")
		}
		in.Scope = r.Scope
		scope, id, err := a.mcpManageScope(ctx, actor, in.Scope, in.ScopeID)
		if err != nil {
			return p, 0, nil, err
		}
		s := newMCPSkill(actor, scope, id, in)
		if err := validateMCPSkill(s); err != nil {
			return p, 0, nil, err
		}
		p.Name, p.Title, p.Summary, p.Body, p.ToolRefs = s.Name, s.Title, s.Summary, s.Body, s.ToolRefs
		return p, 0, func(ctx context.Context) error { _, err := a.createMCPSkill(ctx, actor, in); return err }, nil
	}
	s, _, err := a.skillRecordFor(ctx, actor, r.SkillID, true)
	if err != nil {
		return p, 0, nil, err
	}
	if r.CustomPlugin && s.AddonInstallID != "" {
		return p, 0, nil, mcpFailure("mcp_scope_forbidden", "")
	}
	if r.Scope != s.Scope {
		return p, 0, nil, mcpFailure("mcp_input_invalid", "scope")
	}
	p.Name, p.Title, p.Summary = s.Name, s.Title, s.Summary
	switch r.Op {
	case "delete":
		return p, s.Version, func(ctx context.Context) error { return a.withdrawMCPSkill(ctx, actor, s.ID, s.Version) }, nil
	case "update", "enable", "disable":
		var patch SkillPatch
		if len(r.Skill) > 0 && decodeActionArguments(r.Skill, &patch) != nil {
			return p, 0, nil, mcpFailure("mcp_input_invalid", "skill")
		}
		if r.Op == "enable" {
			state := "enabled"
			patch.State = &state
		}
		if r.Op == "disable" {
			state := "disabled"
			patch.State = &state
		}
		next := applySkillPatch(s, patch)
		if err := validateMCPSkill(next); err != nil {
			return p, 0, nil, err
		}
		p.Title, p.Summary, p.Body, p.BodyBefore, p.ToolRefs = next.Title, next.Summary, next.Body, s.Body, next.ToolRefs
		return p, s.Version, func(ctx context.Context) error {
			_, err := a.updateMCPSkill(ctx, actor, s.ID, patch, s.Version)
			return err
		}, nil
	default:
		return p, 0, nil, mcpFailure("mcp_input_invalid", "op")
	}
}

func (a *App) previewPluginMCPChange(ctx context.Context, actor, op string, change ext.MCPScopeChange, out any) error {
	if op == "" || op != change.Op {
		return mcpFailure("mcp_input_invalid", "change")
	}
	raw, err := a.mcpScopePolicy().PreviewMCPScopeChange(ctx, actor, change)
	if err != nil {
		return mcpFailure(err.Error(), "")
	}
	return json.Unmarshal(raw, out)
}

func (a *App) applyPluginMCPChange(actor string, change ext.MCPScopeChange) mcpChangeApply {
	return func(ctx context.Context) error {
		return a.mcpScopePolicy().ApplyMCPScopeChange(ctx, actor, change)
	}
}

func (a *App) answerMCPChangeDecision(c *gin.Context)   { a.answerMCPChange(c, "mc_") }
func (a *App) answerSkillChangeDecision(c *gin.Context) { a.answerMCPChange(c, "sk_") }

// mcpChangeAnswerer：应用里的本人凭待决写权限进来（同意另验票）；其余沿用只给本人网页的门。
func (a *App) mcpChangeAnswerer(c *gin.Context) (string, bool) {
	if !a.appOwner(c, scopeApprovalsWrite) {
		return a.mcpWebActor(c, true)
	}
	// 功能关着对应用回 503：应用里 404 只表示没有这张卡。
	if !a.mcpEnabled() {
		cardError(c, http.StatusServiceUnavailable, codeUnavailable)
		return "", false
	}
	// 应用的原生请求没有网页 Origin；身份靠登录票，不靠浏览器自动带的凭据。
	return a.mcpWebActor(c, false)
}

func (a *App) answerMCPChange(c *gin.Context, prefix string) {
	actor, ok := a.mcpChangeAnswerer(c)
	if !ok {
		return
	}
	id := c.Param("id")
	raw, ok := readCardBody(c, 4096)
	if !ok {
		return
	}
	var input struct {
		Answer      string `json:"answer"`
		PreviewHash string `json:"previewHash"`
	}
	if decodeStrictJSONBody(c, 4096, &input) != nil || (input.Answer != "confirm" && input.Answer != "reject") {
		writeMCPError(c, mcpFailure("mcp_input_invalid", "answer"))
		return
	}
	proof, app := appWriteProof(), a.appOwner(c, scopeApprovalsWrite)
	if app && input.Answer == "confirm" {
		if proof, ok = a.ownerForCard(c, ext.ConfirmOp{Action: ext.ConfirmCardAnswer, Resource: id, Digest: sha256.Sum256(raw)}); !ok {
			return
		}
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 75*time.Second)
	defer cancel()
	release, err := a.mcp.decisions.LockCtx(ctx, id)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	defer release()
	card, found, err := a.decisions.GetDecision(ctx, actor, id)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	if !found {
		writeMCPError(c, mcpFailure("mcp_service_not_found", ""))
		return
	}
	if card, err = a.settleMCPClaim(ctx, actor, id); err != nil {
		writeMCPError(c, err)
		return
	}
	if card.Status == decisionAnswered {
		a.writeMCPChangeResult(c, card)
		return
	}
	var frozen mcpFrozenChange
	if !card.pending() || card.ExpiresAt != nil && time.Now().After(*card.ExpiresAt) ||
		json.Unmarshal([]byte(card.Context), &frozen) != nil || frozen.Hash == "" {
		writeMCPError(c, mcpFailure("decision_stale", ""))
		return
	}
	// 应用的同意必须带上它看到的那一版；网页不带则只靠下面的重算比对。
	switch {
	case input.Answer != "confirm":
	case app && input.PreviewHash == "":
		cardError(c, http.StatusBadRequest, "preview_required")
		return
	case input.PreviewHash != "" && input.PreviewHash != frozen.Hash:
		c.JSON(http.StatusConflict, gin.H{"error": "preview_stale", "code": "preview_stale", "message": "", "decision": a.decisionViewOf(card)})
		return
	}
	result := wire.MCPChangeResult{Status: "rejected"}
	var run mcpChangeApply
	if input.Answer == "confirm" {
		current, apply, previewErr := a.prepareMCPChange(ctx, actor, prefix, frozen.Request, true)
		if previewErr != nil || current.Hash != frozen.Hash {
			result = wire.MCPChangeResult{Status: "failed", Code: "decision_stale"}
		} else {
			run = apply
			result.Status = "applied"
		}
	}
	reply, _ := json.Marshal(result)
	answer := string(reply)
	if run != nil {
		if !a.consumeConfirm(c, proof) {
			return
		}
		answer = mcpDecisionClaim
	}
	card, changed, err := a.decisions.ResolveDecision(ctx, actor, id, decisionAnswered, answer, decisionByUser, "mcp_change", time.Now())
	if err != nil {
		writeMCPError(c, err)
		return
	}
	if !changed {
		a.writeMCPChangeResult(c, card)
		return
	}
	if run != nil {
		var created mcpCreatedService
		applyCtx := context.WithValue(ctx, mcpDecisionIDContextKey{}, id)
		applyCtx = context.WithValue(applyCtx, mcpCreatedServiceKey{}, &created)
		if err := run(applyCtx); err != nil {
			result = wire.MCPChangeResult{Status: "failed", Code: mcpFailureCode(err)}
		} else {
			result.ServiceID = created.id
		}
		reply, _ = json.Marshal(result)
		saveCtx, saveCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer saveCancel()
		err = sql.ErrNoRows
		if card.ResolvedAt != nil {
			err = a.storeMCPDecisionReceipt(saveCtx, actor, id, *card.ResolvedAt, string(reply))
		}
		if errors.Is(err, sql.ErrNoRows) {
			// 这一轮占位已经被核对收走：按现态回，不把自己这次记成成功。
			if card, _, err = a.decisions.GetDecision(saveCtx, actor, id); err == nil {
				a.writeMCPChangeResult(c, card)
				return
			}
		}
		if err != nil {
			writeMCPError(c, err)
			return
		}
		card.Answer = string(reply)
	}
	a.broadcastDecision(actor, card)
	a.emitDecisionEvent(actor, card, sessiontools.EventDecisionAnswered)
	a.writeMCPChangeResult(c, card)
}

func (a *App) writeMCPChangeResult(c *gin.Context, card AgentDecision) {
	var result wire.MCPChangeResult
	if card.Answer == mcpDecisionClaim {
		view := a.decisionViewOf(card)
		enrichMCPChangeStatus(card, &view)
		c.JSON(http.StatusConflict, gin.H{"error": "decision_processing", "code": "decision_processing", "message": "", "decision": view})
		return
	}
	if json.Unmarshal([]byte(card.Answer), &result) == nil && result.Code == "decision_stale" {
		c.JSON(http.StatusConflict, gin.H{"code": "decision_stale", "message": "", "decision": a.decisionViewOf(card)})
		return
	}
	view := a.decisionViewOf(card)
	if a.appOwner(c, scopeApprovalsRead) {
		enrichMCPChangeStatus(card, &view)
	}
	c.JSON(http.StatusOK, gin.H{"decision": view})
}

func fillMCPChangeView(view *decisionView, d AgentDecision) {
	var frozen mcpFrozenChange
	if json.Unmarshal([]byte(d.Context), &frozen) != nil || frozen.Hash == "" {
		return
	}
	var result *wire.MCPChangeResult
	if d.Answer != "" {
		if d.Answer == mcpDecisionClaim {
			view.Answer = ""
		} else {
			var decoded wire.MCPChangeResult
			// 结果不明只给应用与智能体看（enrichMCPChangeView），网页沿用「已处理过」。
			if json.Unmarshal([]byte(d.Answer), &decoded) == nil && decoded.Status != mcpResultUnknown {
				result = &decoded
			}
		}
	}
	view.Context = ""
	if strings.HasPrefix(d.ID, "mc_") {
		var preview wire.MCPChangePreview
		if json.Unmarshal(frozen.Preview, &preview) == nil {
			preview.Result = result
			view.Kind = decisionKindMCPChange
			view.MCPChange, _ = json.Marshal(preview)
		}
	} else {
		var preview wire.SkillChangePreview
		if json.Unmarshal(frozen.Preview, &preview) == nil {
			preview.Result = result
			view.Kind = decisionKindSkillChange
			view.SkillChange, _ = json.Marshal(preview)
		}
	}
}

func (a *App) mcpChangeRead(ctx context.Context, actor, prefix, id string) (any, error) {
	if !strings.HasPrefix(id, prefix) {
		return nil, mcpFailure("mcp_service_not_found", "")
	}
	card, found, err := a.decisions.GetDecision(ctx, actor, id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, mcpFailure("mcp_service_not_found", "")
	}
	if card, err = a.refreshMCPClaim(ctx, actor, card); err != nil {
		return nil, err
	}
	view := a.decisionViewOf(card)
	enrichMCPChangeStatus(card, &view)
	if prefix == "mc_" {
		return gin.H{"decisionId": id, "status": card.Status, "preview": view.MCPChange}, nil
	}
	return gin.H{"decisionId": id, "status": card.Status, "preview": view.SkillChange}, nil
}

func (a *App) mcpManagementRead(ctx context.Context, actor, method string, raw json.RawMessage) (any, error) {
	if !a.mcpEnabled() {
		return nil, mcpFailure("mcp_feature_off", "")
	}
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	switch method {
	case sessiontools.GetMCPLimits:
		if decodeActionArguments(raw, &struct{}{}) != nil {
			return nil, mcpFailure("mcp_input_invalid", "")
		}
		return a.mcpLimitsView(ctx, actor)
	case sessiontools.ReadSkill:
		var in struct{ Name string }
		if decodeActionArguments(raw, &in) != nil || in.Name == "" {
			return nil, mcpFailure("mcp_input_invalid", "name")
		}
		return a.readSkill(ctx, actor, in.Name)
	case sessiontools.GetMCPBindingLink:
		var in struct{ ServiceID string }
		if decodeActionArguments(raw, &in) != nil || in.ServiceID == "" {
			return nil, mcpFailure("mcp_input_invalid", "serviceId")
		}
		v, err := a.mcpBindingView(ctx, actor, in.ServiceID)
		if err != nil {
			return nil, err
		}
		s, err := a.mcp.store.getService(ctx, in.ServiceID)
		if err != nil {
			return nil, err
		}
		out := gin.H{"access": v.Access}
		if link := a.mcpBindingURL(s); link != "" {
			out["url"] = link
		}
		return out, nil
	case sessiontools.GetMCPServiceChange, sessiontools.GetSkillChange:
		var in struct{ DecisionID string }
		if decodeActionArguments(raw, &in) != nil || in.DecisionID == "" {
			return nil, mcpFailure("mcp_input_invalid", "decisionId")
		}
		prefix := "mc_"
		if method == sessiontools.GetSkillChange {
			prefix = "sk_"
		}
		return a.mcpChangeRead(ctx, actor, prefix, in.DecisionID)
	default:
		return nil, errors.New("unknown_tool")
	}
}
