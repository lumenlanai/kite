package relay

import (
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

type mcpRouteHandlers interface {
	getMCPEffective(*gin.Context)
	getMCPLimits(*gin.Context)
	putMCPLimits(*gin.Context)
	getMCPEgressMachines(*gin.Context)
	listMCPServices(*gin.Context)
	postMCPService(*gin.Context)
	patchMCPService(*gin.Context)
	refreshMCPService(*gin.Context)
	deleteMCPService(*gin.Context)
	getMCPBinding(*gin.Context)
	putMCPBindingToken(*gin.Context)
	startMCPBinding(*gin.Context)
	completeMCPBinding(*gin.Context)
	deleteMCPBinding(*gin.Context)
	listSkills(*gin.Context)
	getSkill(*gin.Context)
	postSkill(*gin.Context)
	patchSkill(*gin.Context)
	deleteSkill(*gin.Context)
}

func (a *App) registerMCPRoutes(web *gin.RouterGroup) {
	registerMCPRoutes(web, a)
}

func registerMCPRoutes(web *gin.RouterGroup, h mcpRouteHandlers) {
	web.GET("/mcp/effective", h.getMCPEffective)
	web.GET("/mcp/limits", h.getMCPLimits)
	web.PUT("/mcp/limits", h.putMCPLimits)
	web.GET("/mcp/egress-machines", h.getMCPEgressMachines)
	web.GET("/mcp/services", h.listMCPServices)
	web.POST("/mcp/services", h.postMCPService)
	web.PATCH("/mcp/services/:id", h.patchMCPService)
	web.POST("/mcp/services/:id/refresh", h.refreshMCPService)
	web.DELETE("/mcp/services/:id", h.deleteMCPService)
	web.GET("/mcp/services/:id/binding", h.getMCPBinding)
	web.POST("/mcp/services/:id/binding/token", h.putMCPBindingToken)
	web.POST("/mcp/services/:id/binding/start", h.startMCPBinding)
	web.POST("/mcp/oauth/complete", h.completeMCPBinding)
	web.DELETE("/mcp/services/:id/binding", h.deleteMCPBinding)
	web.GET("/skills", h.listSkills)
	web.GET("/skills/:id", h.getSkill)
	web.POST("/skills", h.postSkill)
	web.PATCH("/skills/:id", h.patchSkill)
	web.DELETE("/skills/:id", h.deleteSkill)
}

type mcpError struct {
	usedBy                            []wire.VaultUse // vault_item_in_use: what still uses the item
	affected                          int             // connect_app_in_use: how many connections end
	cert                              *MCPCertProblem
	suggestedAuthKind, chosenAuthKind string
	allowedScopes                     []string
	scope                             wire.MCPSource
	machineState, machineName         string
	code, field                       string
	target                            string
	retryAfterSec                     int
	guidance                          func(en bool) string
	conflict                          wire.MCPSource
	limit                             int
}

func (e mcpError) Error() string { return e.code }

func mcpFailure(code, field string) error { return mcpError{code: code, field: field} }

func mcpInspectFailure(err error) error {
	if cert := mcpCertProblem(err); cert != nil {
		return mcpError{code: "mcp_endpoint_cert_untrusted", field: "endpoint", cert: cert}
	}
	var privateScope *mcpPrivateScopeError
	if errors.As(err, &privateScope) {
		return mcpError{code: "mcp_endpoint_private_scope", field: "scope", allowedScopes: privateScope.allowed}
	}
	var refused *mcpEgressNotAllowedError
	if errors.As(err, &refused) {
		return refused.problem("mcp_endpoint_not_allowed", "endpoint")
	}
	var known mcpError
	if errors.As(err, &known) {
		switch known.code {
		case "mcp_upstream_cert_untrusted":
			known.code, known.field = "mcp_endpoint_cert_untrusted", "endpoint"
			return known
		case "mcp_upstream_unreachable", "mcp_upstream_timeout":
			return mcpFailure("mcp_endpoint_unreachable", "endpoint")
		default:
			return err
		}
	}
	var extra *mcpExtraHostError
	if errors.As(err, &extra) {
		return err
	}
	var upstream *mcpUpstreamError
	if errors.As(err, &upstream) && (upstream.status == http.StatusTooManyRequests || upstream.status >= 500) {
		return mcpFailure("mcp_endpoint_unreachable", "endpoint")
	}
	switch mcpNetworkCode(err) {
	case "mcp_upstream_denied":
		return mcpFailure("mcp_endpoint_denied", "endpoint")
	case "mcp_upstream_unreachable", "mcp_upstream_timeout":
		return mcpFailure("mcp_endpoint_unreachable", "endpoint")
	default:
		return mcpFailure("mcp_endpoint_not_mcp", "endpoint")
	}
}

func mcpWebStatus(code string) int {
	switch code {
	// Release flows and test environments. Every flow code has a case here and
	// a text in web/src/api/flowErrors.ts.
	case wire.FlowErrInvalid:
		return http.StatusUnprocessableEntity
	case wire.FlowErrVersionConflict, wire.FlowErrPlanStale, wire.FlowErrBlocked, wire.FlowErrRunActive,
		wire.FlowErrRunEnded, wire.FlowErrRevConflict, wire.FlowErrGrantUnavailable, "idempotency_conflict":
		return http.StatusConflict
	case wire.FlowErrActionNotAllowed, wire.FlowErrUserOnly:
		return http.StatusForbidden
	case wire.FlowErrNotFound:
		return http.StatusNotFound
	case wire.FlowErrUnavailable:
		return http.StatusServiceUnavailable
	case "mcp_input_invalid", "mcp_trust_cert_private_key", "mcp_binding_invalid", "mcp_credential_not_found":
		return http.StatusBadRequest
	case "mcp_name_taken", "skill_name_taken", "mcp_service_disabled", "mcp_access_revoked", "mcp_catalog_needs_binding",
		"mcp_binding_required", "mcp_binding_expired", "mcp_credential_gone", "decision_stale", "mcp_limits_stale", "mcp_service_limit", "mcp_machine_unavailable",
		"plugin_disabled", "machine_offline", "machine_outdated":
		return http.StatusConflict
	case "mcp_endpoint_denied", "mcp_endpoint_unreachable", "mcp_endpoint_not_mcp", "mcp_auth_url_invalid", "mcp_machine_egress_denied",
		"mcp_machine_shared_plaintext", "mcp_endpoint_cert_untrusted", "mcp_auth_kind_unsupported", "mcp_auth_kind_required",
		"mcp_endpoint_private_scope", "mcp_endpoint_not_allowed", "mcp_upstream_unreachable", "mcp_upstream_timeout", "mcp_machine_interrupted",
		"mcp_upstream_cert_untrusted", "mcp_upstream_bad_status", "mcp_upstream_denied", "plugin_dependency_unavailable":
		return http.StatusUnprocessableEntity
	case "mcp_scope_forbidden", "mcp_oauth_flow_mismatch", "mcp_machine_not_owned":
		return http.StatusForbidden
	case "mcp_service_not_found", "mcp_feature_off":
		return http.StatusNotFound
	case "mcp_oauth_flow_expired":
		return http.StatusGone
	case "mcp_vault_unavailable", "mcp_quota_unavailable", "mcp_vault_unreachable":
		return http.StatusServiceUnavailable
	// Connecting an account. vault_item_not_found also covers another member's item.
	case "connect_app_required", "connect_app_in_use", "connect_use_vault", "connect_host_update_required",
		"connect_outcome_unknown", "vault_item_in_use", "vault_managed_elsewhere", "conflict":
		return http.StatusConflict
	case "connect_method_unavailable", "connect_scope_short", "connect_credential_rejected", "mcp_catalog_sensitive",
		"webhook_invalid_host":
		return http.StatusUnprocessableEntity
	case "connect_app_forbidden", "connect_issuer_mismatch":
		return http.StatusForbidden
	case "vault_item_not_found":
		return http.StatusNotFound
	case "connect_refresh_unavailable", "vault_storage_unconfigured", "vault_key_unavailable":
		return http.StatusServiceUnavailable
	case "skill_body_too_large":
		return http.StatusRequestEntityTooLarge
	case "mcp_rate_limited":
		return http.StatusTooManyRequests
	default:
		return http.StatusInternalServerError
	}
}

func mcpErrorMessage(code string, en bool, e mcpError) string {
	return mcpCheckMessage(code, en, e, false)
}

func mcpCheckMessage(code string, en bool, e mcpError, agent bool) string {
	locale := agenttext.ZH
	if en {
		locale = agenttext.EN
	}
	key := "mcp.error." + code
	var params agenttext.P
	switch code {
	case "mcp_endpoint_denied", "mcp_endpoint_unreachable", "mcp_name_taken", "mcp_binding_invalid", "mcp_oauth_flow_expired", "mcp_oauth_flow_mismatch", "mcp_auth_url_invalid", "mcp_trust_cert_private_key":
	case "mcp_endpoint_not_allowed", "mcp_upstream_not_allowed":
		if agent && code == "mcp_endpoint_not_allowed" {
			key += ".next"
		}
		params = agenttext.P{"target": e.target, "guidance": e.egressGuidance(en)}
	case "mcp_input_invalid":
		if e.field != "auth.trustCerts" {
			return ""
		}
		key += ".trust"
	case "mcp_endpoint_not_mcp":
		if agent {
			key += ".next"
		}
	case "mcp_auth_kind_required":
		if e.scope == "user" {
			key += ".mine"
		}
	case "mcp_auth_kind_unsupported":
		params = agenttext.P{"chosen": e.chosenAuthKind, "suggested": e.suggestedAuthKind}
		if agent {
			key += ".next"
		} else {
			params["chosen"] = agenttext.T(locale, "mcp.error.auth."+e.chosenAuthKind, nil)
			params["suggested"] = agenttext.T(locale, "mcp.error.auth."+e.suggestedAuthKind, nil)
		}
	case "mcp_endpoint_private_scope":
		if len(e.allowedScopes) == 0 {
			break
		}
		if agent {
			key += ".next"
			params = agenttext.P{"first": e.allowedScopes[0]}
		}
		layers := make([]string, 0, len(e.allowedScopes))
		for _, scope := range e.allowedScopes {
			layers = append(layers, agenttext.T(locale, "mcp.error.scope."+scope, nil))
		}
		delimiter := "、"
		if en {
			delimiter = ", "
		}
		if params == nil {
			key += ".layers"
			params = agenttext.P{}
		}
		params["layers"] = strings.Join(layers, delimiter)
	case "mcp_endpoint_cert_untrusted":
		if e.cert == nil {
			break
		}
		key += "." + e.cert.Problem
		switch e.cert.Problem {
		case "name_mismatch":
			if len(e.cert.Names) == 0 {
				key = "mcp.error." + code + ".name_missing"
			} else {
				params = agenttext.P{"names": strings.Join(e.cert.Names, ", ")}
			}
		case "expired":
			params = agenttext.P{"date": time.UnixMilli(e.cert.NotAfter).UTC().Format("2006-01-02") + " (UTC)"}
		case "self_signed", "issuer_unknown":
			if agent {
				key += ".next"
			}
		}
	default:
		message := agenttext.T(locale, "mcp.error."+code, nil)
		if message == "mcp.error."+code {
			return ""
		}
		return message
	}
	return agenttext.T(locale, key, params)
}

func (e mcpError) egressGuidance(en bool) string {
	if e.guidance == nil {
		return ""
	}
	if guidance := e.guidance(en); guidance != "" {
		return guidance
	}
	locale := agenttext.ZH
	if en {
		locale = agenttext.EN
	}
	return agenttext.T(locale, "mcp.error.egress_guidance", nil)
}

func (e mcpError) response(message string, en bool) MCPErrorResponse {
	return MCPErrorResponse{Code: e.code, Field: e.field, ConflictScope: e.conflict, Limit: e.limit,
		MachineState: e.machineState, Message: message, Cert: e.cert, SuggestedAuthKind: e.suggestedAuthKind,
		ChosenAuthKind: e.chosenAuthKind, AllowedScopes: e.allowedScopes, Target: e.target, Guidance: e.egressGuidance(en), UsedBy: e.usedBy, RetryAfterSec: e.retryAfterSec, Affected: e.affected}
}

func acceptsEnglish(c *gin.Context) bool {
	return strings.HasPrefix(strings.ToLower(c.GetHeader("Accept-Language")), "en")
}

func writeMCPError(c *gin.Context, err error) {
	var addonErr addonProblem
	if errors.As(err, &addonErr) {
		addonHTTPResult(c, nil, err)
		return
	}
	var e mcpError
	if !errors.As(err, &e) {
		var extra *mcpExtraHostError
		if errors.As(err, &extra) {
			e.code, e.field = "mcp_machine_egress_denied", "egressHosts"
		} else {
			e.code = "internal_error"
		}
	}
	en := acceptsEnglish(c)
	c.JSON(mcpWebStatus(e.code), e.response(mcpErrorMessage(e.code, en, e), en))
}

func (a *App) mcpWebActor(c *gin.Context, write bool) (string, bool) {
	if !a.mcpEnabled() {
		writeMCPError(c, mcpFailure("mcp_feature_off", ""))
		return "", false
	}
	c.Header("Cache-Control", "no-store")
	if write && (!a.isUserWebSession(c) || !a.checkWebOrigin(c.Request)) {
		c.JSON(http.StatusForbidden, gin.H{"code": "user_identity_required", "message": ""})
		return "", false
	}
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"code": "unauthorized", "message": ""})
		return "", false
	}
	return actor, true
}

func mcpScopeArgs(actor string, scope wire.MCPSource, id string) (wire.MCPSource, string, error) {
	switch scope {
	case "", "user":
		scope = "user"
		if id == "" || id == "me" {
			id = actor
		}
	case "org":
		if id == "" {
			id = "org"
		}
		if id != "org" {
			return "", "", mcpFailure("mcp_input_invalid", "scopeId")
		}
	case "team":
		if id == "" || utf8.RuneCountInString(id) > 255 {
			return "", "", mcpFailure("mcp_input_invalid", "scopeId")
		}
	default:
		return "", "", mcpFailure("mcp_input_invalid", "scope")
	}
	return scope, id, nil
}

func (a *App) mcpManageScope(ctx context.Context, actor string, scope wire.MCPSource, id string) (wire.MCPSource, string, error) {
	scope, id, err := mcpScopeArgs(actor, scope, id)
	if err != nil {
		return "", "", err
	}
	if !a.mcpScopePolicy().MCPAdmin(ctx, actor, ext.MCPScopeKind(scope), id) {
		return "", "", mcpFailure("mcp_scope_forbidden", "")
	}
	return scope, id, nil
}

// mcpReadScope 只给管理列表的读取用：参数归一化同 mcpManageScope；管理员 manage 为真，
// 插件另允许只读查看（MCPScopeReader）的 manage 为假；其余回 mcp_scope_forbidden。写路由一律仍走 mcpManageScope。
func (a *App) mcpReadScope(ctx context.Context, actor string, scope wire.MCPSource, id string) (wire.MCPSource, string, bool, error) {
	scope, id, err := mcpScopeArgs(actor, scope, id)
	if err != nil {
		return "", "", false, err
	}
	kind := ext.MCPScopeKind(scope)
	if a.mcpScopePolicy().MCPAdmin(ctx, actor, kind, id) {
		return scope, id, true, nil
	}
	if reader := a.mcpScopeReader(); reader != nil && reader.MCPRead(ctx, actor, kind, id) {
		return scope, id, false, nil
	}
	return "", "", false, mcpFailure("mcp_scope_forbidden", "")
}

func (a *App) getMCPEffective(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	result, err := a.mcpEffectiveView(c.Request.Context(), actor)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	c.JSON(http.StatusOK, result)
}

func (a *App) getMCPLimits(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	view, err := a.mcpLimitsView(c.Request.Context(), actor)
	if err != nil {
		writeMCPLimitsError(c, err)
		return
	}
	c.JSON(http.StatusOK, view)
}

func (a *App) putMCPLimits(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	if !a.hasRole(actor, RoleSystemAdmin) {
		writeMCPLimitsError(c, mcpFailure("mcp_scope_forbidden", ""))
		return
	}
	var in mcpLimitRequest
	if err := decodeStrictJSONBody(c, 4096, &in); err != nil {
		writeMCPError(c, mcpLimitInputError(err))
		return
	}
	if in.Version == nil || *in.Version < 0 {
		writeMCPError(c, mcpFailure("mcp_input_invalid", "version"))
		return
	}
	values, err := in.Values.merge(mcpLimitValues{}, true)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	view, err := a.setMCPLimits(c.Request.Context(), actor, "web", *in.Version, values)
	if err != nil {
		writeMCPLimitsError(c, err)
		return
	}
	c.JSON(http.StatusOK, view)
}

func writeMCPLimitsError(c *gin.Context, err error) {
	if mcpFailureCode(err) != "mcp_scope_forbidden" {
		writeMCPError(c, err)
		return
	}
	locale := agenttext.ZH
	if strings.HasPrefix(strings.ToLower(c.GetHeader("Accept-Language")), "en") {
		locale = agenttext.EN
	}
	c.JSON(http.StatusForbidden, MCPErrorResponse{Code: "mcp_scope_forbidden",
		Message: agenttext.T(locale, "mcp.limits.forbidden.next", nil)})
}

func (a *App) getMCPEgressMachines(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	if !a.mcpMachineEgressEnabled() {
		writeMCPError(c, mcpFailure("mcp_feature_off", ""))
		return
	}
	machines := make([]mcpEgressMachineView, 0)
	for _, machine := range a.registry.List() {
		state, name, err := a.machineEgressState(mcpService{Scope: "user", ScopeID: actor, EgressMachineID: machine.ID})
		if err != nil {
			writeMCPError(c, err)
			return
		}
		if state != "removed" {
			machines = append(machines, mcpEgressMachineView{ID: machine.ID, Name: name, State: state})
		}
	}
	c.JSON(http.StatusOK, gin.H{"machines": machines})
}

func (a *App) mcpEffectiveView(ctx context.Context, actor string) (MCPEffectiveView, error) {
	e, err := a.resolveMCP(ctx, actor)
	v := MCPEffectiveView{LimitsManageable: a.hasRole(actor, RoleSystemAdmin), Services: make([]MCPServiceView, 0), Skills: make([]SkillView, 0)}
	if err != nil {
		return v, err
	}
	for _, service := range e.services {
		manage := a.mcpScopePolicy().MCPAdmin(ctx, actor, ext.MCPScopeKind(service.Scope), service.ScopeID)
		view, err := e.serviceView(ctx, service, manage)
		if err != nil {
			return v, err
		}
		v.Services = append(v.Services, view)
	}
	for _, skill := range e.skills {
		manage := a.mcpScopePolicy().MCPAdmin(ctx, actor, ext.MCPScopeKind(skill.Scope), skill.ScopeID)
		view, err := e.skillView(ctx, skill, manage)
		if err != nil {
			return v, err
		}
		v.Skills = append(v.Skills, view)
	}
	limits, _, _, _, err := a.mcp.store.limits(ctx)
	if err != nil {
		return v, mcpFailure("mcp_quota_unavailable", "")
	}
	if limits.MaxUserServices > 0 {
		used, err := a.mcp.store.countUserServices(ctx, actor)
		if err != nil {
			return v, mcpFailure("mcp_quota_unavailable", "")
		}
		v.Limits = &mcpEffectiveLimitView{Services: mcpServiceLimitView{Used: used, Max: limits.MaxUserServices}}
	}
	v.Rev = mcpRevision(v)
	return v, nil
}

func (a *App) mcpManagementList(ctx context.Context, actor string, scope wire.MCPSource, id string) ([]MCPServiceView, error) {
	scope, id, manage, err := a.mcpReadScope(ctx, actor, scope, id)
	if err != nil {
		return nil, err
	}
	e, err := a.resolveMCP(ctx, actor)
	if err != nil {
		return nil, err
	}
	services, err := a.mcp.store.listServices(ctx, scope, id, nil, "")
	if err != nil {
		return nil, err
	}
	views := make([]MCPServiceView, 0, len(services))
	for _, s := range services {
		v, err := e.serviceView(ctx, s, manage)
		if err != nil {
			return nil, err
		}
		views = append(views, v)
	}
	return views, nil
}

func (a *App) listMCPServices(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	result, err := a.mcpManagementList(c.Request.Context(), actor, wire.MCPSource(c.Query("scope")), c.Query("scopeId"))
	if err != nil {
		writeMCPError(c, err)
		return
	}
	c.JSON(http.StatusOK, result)
}

var mcpServiceName = regexp.MustCompile(`^[a-z][a-z0-9-]{1,15}$`)

func validMCPServiceName(name string) bool {
	if !mcpServiceName.MatchString(name) {
		return false
	}
	switch name {
	case "kite", "lumenlan", "cli", "mcp", "ext":
		return false
	default:
		return !daemonext.IsHubProductName(name)
	}
}

// mcpGenericHostLabels never name a service: they say nothing about it.
var mcpGenericHostLabels = map[string]bool{"api": true, "www": true, "platform": true, "com": true, "net": true, "org": true,
	"co": true, "gov": true, "edu": true, "ac": true}

// suggestMCPServiceName names a service the person did not name after the
// first telling label of its address host.
func suggestMCPServiceName(endpoint string) string {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return "service"
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || strings.Contains(host, ":") || strings.Trim(host, "0123456789.") == "" {
		return "service"
	}
	labels := strings.Split(host, ".")
	if len(labels) > 1 {
		labels = labels[:len(labels)-1]
	}
	for _, label := range labels {
		if !mcpGenericHostLabels[label] && validMCPServiceName(label) {
			return label
		}
	}
	return "service"
}

// mcpNameCandidates is the suggested name, then up to eight numbered
// variants that still fit within limit characters.
func mcpNameCandidates(base string, limit int) []string {
	names := []string{base}
	for n := 2; n <= 9; n++ {
		names = append(names, base[:min(len(base), limit-2)]+"-"+string(rune('0'+n)))
	}
	return names
}

// freeMCPServiceName picks the first suggested name that is free in the
// scope, or that a replay of this same registration already holds.
func (a *App) freeMCPServiceName(ctx context.Context, actor string, in MCPServiceInput) (string, error) {
	for _, name := range mcpNameCandidates(suggestMCPServiceName(in.Endpoint), 16) {
		if !validMCPServiceName(name) {
			continue
		}
		in.Name = name
		_, _, err := a.mcpRegistrationConflict(ctx, actor, in)
		if err == nil {
			return name, nil
		}
		var taken mcpError
		if !errors.As(err, &taken) || taken.code != "mcp_name_taken" {
			return "", err
		}
	}
	return "", mcpError{code: "mcp_name_taken", field: "name", conflict: in.Scope}
}

func validateMCPService(in MCPServiceInput) error {
	if in.EgressMachineID != nil && (in.Scope != "user" || len(*in.EgressMachineID) > 64) {
		return mcpFailure("mcp_input_invalid", "egressMachineId")
	}
	if len(in.EgressHosts) != 0 && (in.EgressMachineID == nil || *in.EgressMachineID == "") {
		return mcpFailure("mcp_input_invalid", "egressHosts")
	}
	if !validMCPServiceName(in.Name) {
		return mcpFailure("mcp_input_invalid", "name")
	}
	if strings.TrimSpace(in.DisplayName) == "" || utf8.RuneCountInString(in.DisplayName) > 255 {
		return mcpFailure("mcp_input_invalid", "displayName")
	}
	u, err := url.Parse(in.Endpoint)
	if err != nil || len(in.Endpoint) > 4096 || !mcpHTTPURL(u) {
		return mcpFailure("mcp_input_invalid", "endpoint")
	}
	if in.Auth.TrustCerts != "" {
		if _, err := parseMCPTrustCerts(in.Auth.TrustCerts); err != nil {
			return err
		}
		if u.Scheme != "https" || in.EgressMachineID != nil && *in.EgressMachineID != "" {
			return mcpFailure("mcp_input_invalid", "auth.trustCerts")
		}
	}
	for key := range u.Query() {
		if addon.SecretKeyName(key) {
			return mcpFailure("mcp_input_invalid", "endpoint")
		}
	}
	switch in.Auth.Kind {
	case "auto", "none", "token", "oauth":
	default:
		return mcpFailure("mcp_input_invalid", "auth.kind")
	}
	if in.Auth.TokenHeader != "" {
		header := http.CanonicalHeaderKey(in.Auth.TokenHeader)
		switch header {
		case "Host", "Connection", "Content-Length", "Content-Type", "Accept", "Transfer-Encoding", "Upgrade", "Trailer", "Proxy-Authorization", "Proxy-Connection", "Mcp-Session-Id", "Mcp-Protocol-Version":
			return mcpFailure("mcp_input_invalid", "auth.tokenHeader")
		}
		if len(header) > 128 || !mcpHTTPHeaderName.MatchString(header) {
			return mcpFailure("mcp_input_invalid", "auth.tokenHeader")
		}
	}
	if len(in.Auth.TokenPrefix) > 128 || strings.ContainsFunc(in.Auth.TokenPrefix, func(r rune) bool { return r < 0x20 || r >= 0x7f }) {
		return mcpFailure("mcp_input_invalid", "auth.tokenPrefix")
	}
	if len(in.Auth.OAuthClientSecret) > 16<<10 {
		return mcpFailure("mcp_input_invalid", "auth.oauthClientSecret")
	}
	if len(in.Auth.OAuthClientID) > 1024 {
		return mcpFailure("mcp_input_invalid", "auth.oauthClientId")
	}
	return nil
}

var mcpHTTPHeaderName = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

func mcpRegistrationHash(in MCPServiceInput) string {
	in.Confirm = false
	in.Auth.OAuthClientSecret = ""
	return mcpRevision(in)
}

func (a *App) mcpRegistrationConflict(ctx context.Context, actor string, in MCPServiceInput) (mcpService, bool, error) {
	var visibleIDs []string
	if directory := a.mcpTeamDirectory(); in.Scope == "team" && directory != nil {
		ids, err := directory.MCPTeamServices(ctx, in.ScopeID)
		if err != nil {
			return mcpService{}, false, err
		}
		visibleIDs = ids
	} else {
		p, err := a.mcpScopeFor(ctx, actor)
		if err != nil {
			return mcpService{}, false, err
		}
		visibleIDs = p.Services
	}
	found, err := a.mcp.store.nameVisibleConflict(ctx, in.Scope, in.ScopeID, in.Name, visibleIDs)
	if errors.Is(err, sql.ErrNoRows) {
		return mcpService{}, false, nil
	}
	if err != nil {
		return mcpService{}, false, err
	}
	if found.Scope == in.Scope && found.ScopeID == in.ScopeID && found.Auth.RegistrationHash == mcpRegistrationHash(in) {
		if in.Auth.OAuthClientSecret == "" {
			return found, true, nil
		}
		got, ok, legacy := a.openMCP(found.ClientSecretCT, "mcp|"+found.ID+"|client")
		if ok && !legacy && subtle.ConstantTimeCompare([]byte(got), []byte(in.Auth.OAuthClientSecret)) == 1 {
			return found, true, nil
		}
	}
	return mcpService{}, false, mcpError{code: "mcp_name_taken", field: "name", conflict: found.Scope}
}

func (a *App) inspectMCPService(ctx context.Context, in MCPServiceInput, serviceID string) (mcpService, []mcpCatalogTool, error) {
	s := mcpService{
		ID: serviceID, Scope: in.Scope, ScopeID: in.ScopeID, Name: in.Name, DisplayName: in.DisplayName,
		Endpoint: in.Endpoint, AuthKind: in.Auth.Kind, State: "enabled",
		Auth: mcpAuthConfig{TokenHeader: in.Auth.TokenHeader, TokenPrefix: in.Auth.TokenPrefix, ClientID: in.Auth.OAuthClientID,
			RegistrationHash: mcpRegistrationHash(in), ConfiguredClientID: in.Auth.OAuthClientID, TrustCerts: in.Auth.TrustCerts},
	}
	if in.EgressMachineID != nil {
		s.EgressMachineID = *in.EgressMachineID
		s.EgressHosts = in.EgressHosts
		if err := a.checkMCPEgress(ctx, s, true); err != nil {
			return s, nil, err
		}
	}
	if s.Auth.TokenHeader == "" {
		s.Auth.TokenHeader = "Authorization"
	}
	if in.Auth.TokenPrefix == "" && strings.EqualFold(s.Auth.TokenHeader, "Authorization") {
		s.Auth.TokenPrefix = "Bearer "
	}
	if in.Auth.OAuthClientSecret != "" {
		if s.AuthKind != "oauth" && s.AuthKind != "auto" {
			return s, nil, mcpFailure("mcp_input_invalid", "auth.oauthClientSecret")
		}
		var err error
		s.ClientSecretCT, err = a.sealMCP("mcp|"+s.ID+"|client", in.Auth.OAuthClientSecret)
		if err != nil {
			return s, nil, err
		}
	}
	facts := a.mcp.upstream.initializeFacts(ctx, s, mcpCredential{})
	challenge, loginRequired := mcpLoginChallenge(facts.initializeErr)
	if facts.initializeErr != nil && !loginRequired {
		if mcpUpstreamStatus(facts.initializeErr, http.StatusForbidden) {
			return s, nil, mcpFailure("mcp_endpoint_unreachable", "endpoint")
		}
		return s, nil, mcpInspectFailure(facts.initializeErr)
	}
	if facts.notificationErr != nil {
		if mcpUpstreamStatus(facts.notificationErr, http.StatusUnauthorized) {
			challenge, loginRequired = resourceMetadataURL(facts.notificationErr), true
		} else {
			var upstream *mcpUpstreamError
			if errors.As(facts.notificationErr, &upstream) {
				return s, nil, mcpFailure("mcp_endpoint_not_mcp", "endpoint")
			}
			return s, nil, mcpInspectFailure(facts.notificationErr)
		}
	}
	if s.AuthKind == "auto" {
		if !loginRequired {
			return s, nil, mcpError{code: "mcp_auth_kind_required", field: "auth.kind", scope: s.Scope}
		}
		s.AuthKind = mcpSuggestedAuth(challenge)
	}
	if s.AuthKind != "oauth" && in.Auth.OAuthClientSecret != "" {
		return s, nil, mcpFailure("mcp_input_invalid", "auth.oauthClientSecret")
	}
	if s.AuthKind == "oauth" {
		base, err := url.Parse(a.cfg.WebAppBaseURL)
		if err != nil || !mcpHTTPURL(base) {
			return s, nil, mcpFailure("mcp_input_invalid", "auth.kind")
		}
		if err := a.discoverOAuth(ctx, &s, challenge); err != nil {
			return s, nil, err
		}
		if s.Auth.ClientID == "" && s.Auth.RegistrationURL == "" {
			return s, nil, mcpFailure("mcp_input_invalid", "auth.oauthClientId")
		}
	}
	var tools []mcpCatalogTool
	if !loginRequired {
		var err error
		tools, err = a.mcp.upstream.listToolsInSession(ctx, s, facts.session, mcpCredential{}, true)
		if err != nil {
			challenge, loginRequired = mcpLoginChallenge(err)
			if !loginRequired {
				return s, nil, mcpInspectFailure(err)
			}
		}
	}
	if loginRequired {
		if s.AuthKind == "none" {
			return s, nil, mcpAuthUnsupported(s.AuthKind, mcpSuggestedAuth(challenge))
		}
		s.CatalogNeedsBinding = true
		return s, []mcpCatalogTool{}, nil
	}
	s.CatalogAt = mcpNow()
	if in.Confirm {
		// Hints affect the inspection form only. The saved read-only flag
		// comes from the registerer's explicit confirmation for that tool.
		for i := range tools {
			tools[i].ReadOnly = false
			if s.Scope != "user" {
				tools[i].Access = "grant"
			}
		}
	}
	if err := configureMCPCatalog(s.Scope, tools, in.Tools); err != nil {
		return s, nil, err
	}
	return s, tools, nil
}

func mcpLoginChallenge(err error) (challenge string, required bool) {
	var upstream *mcpUpstreamError
	if !errors.As(err, &upstream) {
		return "", false
	}
	if upstream.status == http.StatusUnauthorized || upstream.status == http.StatusForbidden && strings.TrimSpace(upstream.challenge) != "" {
		return resourceMetadataURL(err), true
	}
	return "", false
}

func mcpSuggestedAuth(challenge string) string {
	if challenge != "" {
		return "oauth"
	}
	return "token"
}

func mcpAuthUnsupported(chosen, suggested string) error {
	return mcpError{code: "mcp_auth_kind_unsupported", field: "auth.kind", chosenAuthKind: chosen, suggestedAuthKind: suggested}
}

func (a *App) inspectMCPServiceStaged(ctx context.Context, in MCPServiceInput, id string) (mcpService, []mcpCatalogTool, error) {
	s, tools, err := a.inspectMCPService(ctx, in, id)
	var extra *mcpExtraHostError
	if errors.As(err, &extra) {
		s.Auth.EgressPendingHosts = []string{extra.destination}
		s.CatalogNeedsBinding = s.AuthKind != "none"
		return s, nil, nil
	}
	return s, tools, err
}

func mcpHostsSubset(requested, available []string) bool {
	for _, host := range requested {
		if !slices.Contains(available, host) {
			return false
		}
	}
	return len(requested) <= len(available)
}

func configureMCPCatalog(scope wire.MCPSource, tools []mcpCatalogTool, settings []MCPToolInput) error {
	index := make(map[string]int, len(tools))
	for i, t := range tools {
		index[t.Name] = i
	}
	seen := make(map[string]bool, len(settings))
	for _, v := range settings {
		i, ok := index[v.Name]
		if !ok || seen[v.Name] {
			return mcpFailure("mcp_input_invalid", "tools")
		}
		seen[v.Name] = true
		switch v.Access {
		case "open", "blocked":
		case "grant":
			if scope == "user" {
				return mcpFailure("mcp_input_invalid", "tools")
			}
		default:
			return mcpFailure("mcp_input_invalid", "tools")
		}
		tools[i].Access, tools[i].ReadOnly = v.Access, v.ReadOnly
	}
	return nil
}

func (a *App) registerMCPService(ctx context.Context, actor string, in MCPServiceInput) (mcpService, MCPServiceCheck, error) {
	var check MCPServiceCheck
	if in.EgressMachineID != nil && in.Scope != "" && in.Scope != "user" {
		return mcpService{}, check, mcpFailure("mcp_input_invalid", "egressMachineId")
	}
	scope, id, err := a.mcpManageScope(ctx, actor, in.Scope, in.ScopeID)
	if err != nil {
		return mcpService{}, check, err
	}
	in.Scope, in.ScopeID = scope, id
	if in.Name == "" {
		if in.Name, err = a.freeMCPServiceName(ctx, actor, in); err != nil {
			return mcpService{}, check, err
		}
	}
	if err := validateMCPService(in); err != nil {
		return mcpService{}, check, err
	}
	release, err := a.mcp.registrationLocks.LockCtx(ctx, string(scope)+"|"+id+"|"+in.Name)
	if err != nil {
		return mcpService{}, check, err
	}
	defer release()
	found, exists, err := a.mcpRegistrationConflict(ctx, actor, in)
	if err != nil {
		return found, check, err
	}
	if exists {
		tools, err := a.mcp.store.listTools(ctx, found.ID)
		return found, mcpRegistrationCheck(found, tools, true), err
	}
	ctx = withMCPEgressActor(ctx, actor, "check")
	serviceID := "mcp_" + uuid.NewString()
	first := in
	first.EgressHosts = nil
	s, tools, err := a.inspectMCPServiceStaged(ctx, first, serviceID)
	if err != nil {
		return s, check, err
	}
	if len(in.EgressHosts) != 0 {
		if !in.Confirm || !mcpHostsSubset(in.EgressHosts, s.Auth.EgressPendingHosts) {
			return s, check, mcpFailure("mcp_input_invalid", "egressHosts")
		}
		s, tools, err = a.inspectMCPServiceStaged(ctx, in, serviceID)
		if err != nil {
			return s, check, err
		}
	}
	s.Auth.RegistrationHash = mcpRegistrationHash(in)
	check = mcpRegistrationCheck(s, tools, false)
	if !in.Confirm {
		return mcpService{}, check, nil
	}
	if s.AuthKind == "oauth" && len(s.Auth.EgressPendingHosts) == 0 {
		if err := a.registerOAuthClient(ctx, &s); err != nil {
			return s, check, err
		}
	}
	if _, _, err := a.mcpManageScope(ctx, actor, scope, id); err != nil {
		return s, check, err
	}
	if scope == "user" {
		limits, _, _, _, err := a.mcp.store.limits(ctx)
		if err != nil {
			return s, check, mcpFailure("mcp_quota_unavailable", "")
		}
		if limits.MaxUserServices > 0 {
			unlock, err := a.lockUserMCPServices(ctx, actor)
			if err != nil {
				return s, check, err
			}
			defer unlock()
			count, err := a.mcp.store.countUserServices(ctx, actor)
			if err != nil {
				return s, check, mcpFailure("mcp_quota_unavailable", "")
			}
			if count >= limits.MaxUserServices {
				return s, check, mcpError{code: "mcp_service_limit", limit: limits.MaxUserServices}
			}
		}
	}
	now := mcpNow()
	s.CreatedBy, s.CreatedAt, s.UpdatedAt = actor, now, now
	if err := a.mcp.store.createService(ctx, s, tools); err != nil {
		if mcpDuplicate(err) {
			existing, exists, conflict := a.mcpRegistrationConflict(ctx, actor, in)
			if conflict != nil || !exists {
				return existing, check, conflict
			}
			stored, err := a.mcp.store.listTools(ctx, existing.ID)
			return existing, mcpRegistrationCheck(existing, stored, true), err
		}
		return s, check, err
	}
	a.mcpAuditMutation("mcp.service.create", actor, s.ID)
	a.notifyMCPChanged(ctx, mcpChangedMembers(s.Scope, s.ScopeID))
	return s, check, nil
}

func mcpRegistrationCheck(s mcpService, tools []mcpCatalogTool, stored bool) MCPServiceCheck {
	check := MCPServiceCheck{AuthKind: s.AuthKind, Tools: make([]MCPToolInput, 0, len(tools)), ExtraHosts: s.Auth.EgressPendingHosts}
	for _, tool := range tools {
		check.Tools = append(check.Tools, MCPToolInput{Name: tool.Name, Access: tool.Access, ReadOnly: tool.ReadOnly})
	}
	switch {
	case len(check.ExtraHosts) != 0:
		check.Setup = "egress_hosts_required"
		return check
	case mcpClientSecretRequired(s) && (stored || s.Auth.RegistrationURL == ""):
		check.Setup = "client_secret_required"
		return check
	case s.CatalogNeedsBinding:
		check.Setup = "catalog_needs_binding"
	}
	check.Outcome = "member_binding"
	if s.AuthKind == "none" {
		check.Outcome = "ready"
	}
	return check
}

func (a *App) postMCPService(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	var in MCPServiceInput
	if decodeStrictJSONBody(c, 64<<10, &in) != nil {
		writeMCPError(c, mcpFailure("mcp_input_invalid", ""))
		return
	}
	ctx := c.Request.Context()
	s, check, err := a.registerMCPService(ctx, actor, in)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	if !in.Confirm {
		c.JSON(http.StatusOK, MCPServiceCheckResponse{Check: check})
		return
	}
	a.writeMCPService(c, actor, s)
}

func (a *App) writeMCPService(c *gin.Context, actor string, s mcpService) {
	ctx := c.Request.Context()
	e, err := a.resolveMCP(ctx, actor)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	view, err := e.serviceView(ctx, s, true)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	c.JSON(http.StatusOK, view)
}

func (a *App) patchMCPService(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	var in MCPServicePatch
	if err := decodeStrictJSONBody(c, 64<<10, &in); err != nil {
		field := ""
		for _, name := range []string{"endpoint", "auth", "authKind", "trustCerts"} {
			if strings.Contains(err.Error(), `"`+name+`"`) {
				field = name
				if name == "trustCerts" {
					field = "auth.trustCerts"
				}
				break
			}
		}
		writeMCPError(c, mcpFailure("mcp_input_invalid", field))
		return
	}
	s, err := a.changeMCPService(c.Request.Context(), actor, c.Param("id"), in, 0)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	a.writeMCPService(c, actor, s)
}

func (a *App) changeMCPService(ctx context.Context, actor, id string, p MCPServicePatch, expected int64) (mcpService, error) {
	s, err := a.mcpAdminService(ctx, actor, id)
	if err != nil {
		return s, err
	}
	if s.AddonInstallID != "" {
		return s, addonProblem{Code: "mcp_service_managed_by_plugin", Use: "kite_set_plugin_state"}
	}
	if expected != 0 && s.UpdatedAt != expected {
		return s, mcpFailure("decision_stale", "")
	}
	if p.DisplayName != nil && (strings.TrimSpace(*p.DisplayName) == "" || utf8.RuneCountInString(*p.DisplayName) > 255) {
		return s, mcpFailure("mcp_input_invalid", "displayName")
	}
	if p.State != nil && *p.State != "enabled" && *p.State != "disabled" {
		return s, mcpFailure("mcp_input_invalid", "state")
	}
	if p.Tools != nil {
		tools, err := a.mcp.store.listTools(ctx, id)
		if err != nil {
			return s, err
		}
		if err = configureMCPCatalog(s.Scope, tools, p.Tools); err != nil {
			return s, err
		}
	}
	if p.EgressMachineID != nil || len(p.EgressHosts) != 0 {
		if s.Scope != "user" {
			return s, mcpFailure("mcp_input_invalid", "egressMachineId")
		}
		movedOrHosts := p.EgressMachineID != nil && *p.EgressMachineID != s.EgressMachineID || len(p.EgressHosts) != 0
		if movedOrHosts && p.TrustCerts != nil && *p.TrustCerts != "" &&
			(s.EgressMachineID != "" || *p.TrustCerts != s.Auth.TrustCerts) {
			if _, err := parseMCPTrustCerts(*p.TrustCerts); err != nil {
				return s, err
			}
			return s, mcpFailure("mcp_input_invalid", "auth.trustCerts")
		}
		return a.changeMCPEgress(ctx, actor, s, p)
	}
	if p.TrustCerts != nil && *p.TrustCerts != s.Auth.TrustCerts {
		if _, err := parseMCPTrustCerts(*p.TrustCerts); err != nil {
			return s, err
		}
		u, err := url.Parse(s.Endpoint)
		if err != nil || u.Scheme != "https" || s.EgressMachineID != "" {
			return s, mcpFailure("mcp_input_invalid", "auth.trustCerts")
		}
		next := s
		next.Auth.TrustCerts = *p.TrustCerts
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, next.Endpoint, bytes.NewBufferString(
			`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+mcpProtocolVersion+`","capabilities":{},"clientInfo":{"name":"kite","version":"1"}}}`))
		if err != nil {
			return s, mcpFailure("mcp_input_invalid", "auth.trustCerts")
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		response, err := a.mcp.upstream.outbound.do(next.outboundFor(actor, "check"), request)
		if err != nil {
			return s, mcpInspectFailure(err)
		}
		_ = response.Body.Close()
		s.Auth.TrustCerts = next.Auth.TrustCerts
	}
	if p.OAuthClientSecret != nil {
		if s.AuthKind != "oauth" || *p.OAuthClientSecret == "" || len(*p.OAuthClientSecret) > 16<<10 {
			return s, mcpFailure("mcp_input_invalid", "oauthClientSecret")
		}
		s.ClientSecretCT, err = a.sealMCP("mcp|"+s.ID+"|client", *p.OAuthClientSecret)
		if err != nil {
			return s, err
		}
		if s.Auth.ClientAuthMethod == "none" {
			return s, mcpFailure("mcp_input_invalid", "oauthClientSecret")
		}
	}
	if err = a.mcp.store.updateService(ctx, s, p); err != nil {
		if expected != 0 && errors.Is(err, errBindingStateChanged) {
			return s, mcpFailure("decision_stale", "")
		}
		return s, err
	}
	a.mcpAuditMutation("mcp.service.update", actor, id)
	a.notifyMCPChanged(ctx, mcpChangedMembers(s.Scope, s.ScopeID))
	return a.mcp.store.getService(ctx, id)
}

func (a *App) changeMCPEgress(ctx context.Context, actor string, old mcpService, patch MCPServicePatch) (mcpService, error) {
	machine := old.EgressMachineID
	if patch.EgressMachineID != nil {
		machine = *patch.EgressMachineID
	}
	moved := machine != old.EgressMachineID
	hosts := old.EgressHosts
	if moved {
		hosts = nil
	}
	if len(patch.EgressHosts) != 0 {
		if moved || machine == "" || !mcpHostsSubset(patch.EgressHosts, old.Auth.EgressPendingHosts) {
			return old, mcpFailure("mcp_input_invalid", "egressHosts")
		}
		hosts = slices.Concat(hosts, patch.EgressHosts)
	}
	if !moved && len(patch.EgressHosts) == 0 {
		patch.EgressMachineID = nil
		return a.changeMCPService(ctx, actor, old.ID, patch, old.UpdatedAt)
	}
	if len(machine) > 64 {
		return old, mcpFailure("mcp_input_invalid", "egressMachineId")
	}

	in := MCPServiceInput{Scope: old.Scope, ScopeID: old.ScopeID, Name: old.Name, DisplayName: old.DisplayName,
		Endpoint: old.Endpoint, EgressMachineID: &machine, EgressHosts: hosts,
		Auth: MCPAuthInput{Kind: old.AuthKind, TokenHeader: old.Auth.TokenHeader, TokenPrefix: old.Auth.TokenPrefix,
			OAuthClientID: old.Auth.ConfiguredClientID}, Confirm: true}
	if patch.OAuthClientSecret != nil {
		in.Auth.OAuthClientSecret = *patch.OAuthClientSecret
	}
	ctx = withMCPEgressActor(ctx, actor, "check")
	next, tools, err := a.inspectMCPServiceStaged(ctx, in, old.ID)
	if err != nil {
		return old, err
	}
	next.UpdatedAt = old.UpdatedAt
	next.Auth.TrustCerts = ""
	next.Auth.RegistrationHash = old.Auth.RegistrationHash
	if !moved && patch.OAuthClientSecret == nil {
		next.ClientSecretCT = old.ClientSecretCT
		if old.Auth.ClientID != "" && old.Auth.ClientAuthMethod != "" {
			next.Auth.ClientID = old.Auth.ClientID
			next.Auth.ClientAuthMethod = old.Auth.ClientAuthMethod
		}
	}
	if next.AuthKind == "oauth" && len(next.Auth.EgressPendingHosts) == 0 {
		if err := a.registerOAuthClient(ctx, &next); err != nil {
			return old, err
		}
	}
	if err := a.checkMCPEgress(ctx, next, true); err != nil {
		return old, err
	}
	previous, err := a.mcp.store.listTools(ctx, old.ID)
	if err != nil {
		return old, err
	}
	prior := make(map[string]mcpCatalogTool, len(previous))
	for _, tool := range previous {
		prior[tool.Name] = tool
	}
	for i := range tools {
		if existing, ok := prior[tools[i].Name]; ok {
			tools[i].Access, tools[i].ReadOnly = existing.Access, existing.ReadOnly
		}
	}
	if err := assignExposedNames(next.Name, tools, prior); err != nil {
		return old, err
	}
	if next.CatalogNeedsBinding {
		tools = previous
	}
	if err := configureMCPCatalog(next.Scope, tools, patch.Tools); err != nil {
		return old, err
	}
	if err := a.mcp.store.setEgress(ctx, next, patch, tools, moved); err != nil {
		if errors.Is(err, errBindingStateChanged) {
			return old, mcpFailure("decision_stale", "")
		}
		return old, err
	}
	a.mcp.upstream.dropSession(old.ID, actor)
	a.mcpAuditMutation("mcp.service.update", actor, old.ID)
	a.notifyMCPChanged(ctx, []string{actor})
	return a.mcp.store.getService(ctx, old.ID)
}

func (a *App) refreshServiceCatalog(ctx context.Context, s mcpService, actor string) error {
	if s.AddonInstallID != "" {
		return addonProblem{Code: "mcp_service_managed_by_plugin", Use: "kite_set_plugin_state"}
	}
	credential, b, err := a.credentialFor(a.opsCredentialContext(withMCPEgressActor(ctx, actor, "oauth"), s, newOpsID(time.Now())), s, actor, 0)
	if err != nil {
		var code mcpError
		if errors.As(err, &code) && (code.code == "mcp_binding_required" || code.code == "mcp_binding_expired") {
			return mcpFailure("mcp_catalog_needs_binding", "")
		}
		return err
	}
	tools, err := a.mcp.upstream.listTools(withMCPEgressActor(ctx, actor, "catalog"), s, actor, b.UpdatedAt, credential, false)
	if mcpUpstreamStatus(err, http.StatusUnauthorized) && b.State == "authorized" {
		_ = a.markExpired(ctx, b)
		return mcpFailure("mcp_catalog_needs_binding", "")
	}
	if err != nil {
		return mcpInspectFailure(err)
	}
	if err = a.mcp.store.replaceCatalog(ctx, s, tools); err != nil {
		return err
	}
	a.mcpAuditMutation("mcp.service.refresh", actor, s.ID)
	a.notifyMCPChanged(ctx, mcpChangedMembers(s.Scope, s.ScopeID))
	return nil
}

func (a *App) refreshMCPService(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	s, err := a.mcpAdminService(ctx, actor, c.Param("id"))
	if err == nil {
		err = a.refreshServiceCatalog(ctx, s, actor)
	}
	if err != nil {
		writeMCPError(c, err)
		return
	}
	s, err = a.mcp.store.getService(ctx, s.ID)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	a.writeMCPService(c, actor, s)
}

func (a *App) withdrawMCPService(ctx context.Context, actor, id string, expected int64) error {
	s, err := a.mcpAdminService(ctx, actor, id)
	if err != nil {
		return err
	}
	if s.AddonInstallID != "" {
		return addonProblem{Code: "mcp_service_managed_by_plugin", Use: "kite_uninstall_plugin"}
	}
	if expected != 0 && s.UpdatedAt != expected {
		return mcpFailure("decision_stale", "")
	}
	err = a.removeWithGrants(ctx, s, func(unmoved func(*sql.Tx) error) error {
		return a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
			if err := lockServiceRow(ctx, tx, id); err != nil {
				return err
			}
			if err := unmoved(tx); err != nil {
				return err
			}
			return deleteService(ctx, tx, id, expected)
		})
	})
	if err != nil {
		if errors.Is(err, errBindingStateChanged) || errors.Is(err, sql.ErrNoRows) {
			if expected != 0 {
				return mcpFailure("decision_stale", "")
			}
			return mcpFailure("mcp_service_not_found", "")
		}
		return err
	}
	a.mcp.upstream.dropSession(id, "")
	a.mcpAuditMutation("mcp.service.delete", actor, id)
	a.notifyMCPChanged(ctx, mcpChangedMembers(s.Scope, s.ScopeID))
	if s.Scope != "user" {
		a.mcpEntryWithdrawn(ctx, ext.MCPEntryRef{Kind: "service", ID: id, Scope: ext.MCPScopeKind(s.Scope), ScopeID: s.ScopeID})
	}
	return nil
}

func (a *App) deleteMCPService(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	if err := a.withdrawMCPService(c.Request.Context(), actor, c.Param("id"), 0); err != nil {
		writeMCPError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (a *App) mcpBindingView(ctx context.Context, actor, id string) (MCPBindingView, error) {
	e, err := a.resolveMCP(ctx, actor)
	if err != nil {
		return MCPBindingView{}, err
	}
	for _, s := range e.services {
		if s.ID == id {
			access, b, err := e.serviceAccess(ctx, s)
			return MCPBindingView{Access: access, RevokedBy: b.RevokedBy, RevokedAt: b.RevokedAt}, err
		}
	}
	return MCPBindingView{}, mcpFailure("mcp_service_not_found", "")
}

func (a *App) getMCPBinding(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	v, err := a.mcpBindingView(c.Request.Context(), actor, c.Param("id"))
	if err != nil {
		writeMCPError(c, err)
		return
	}
	c.JSON(http.StatusOK, v)
}

func (a *App) putMCPBindingToken(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	var in MCPBindingTokenInput
	if decodeStrictJSONBody(c, 32<<10, &in) != nil {
		writeMCPError(c, mcpFailure("mcp_input_invalid", "token"))
		return
	}
	ctx := c.Request.Context()
	s, err := a.mcpVisibleService(ctx, actor, c.Param("id"))
	if err == nil {
		err = a.bindToken(ctx, s, actor, in.Token, in.CredentialRef)
	}
	if err != nil {
		writeMCPError(c, err)
		return
	}
	if s.AddonInstallID == "" { // plugins are audited by connectSecret
		a.mcpAuditMutation("mcp.binding.token", actor, s.ID)
	}
	v, err := a.mcpBindingView(ctx, actor, s.ID)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	c.JSON(http.StatusOK, v)
}

func (a *App) startMCPBinding(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	s, err := a.mcpVisibleService(ctx, actor, c.Param("id"))
	if err != nil {
		writeMCPError(c, err)
		return
	}
	v, err := a.startOAuthBinding(ctx, s, actor)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	c.JSON(http.StatusOK, v)
}

func (a *App) completeMCPBinding(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	var in MCPOAuthInput
	if decodeUniqueJSONBody(c, 32<<10, &in) != nil {
		writeMCPError(c, mcpFailure("mcp_input_invalid", "state"))
		return
	}
	ctx := c.Request.Context()
	answer, err := a.completeOAuth(ctx, actor, in)
	if err != nil {
		writeMCPError(c, err)
		return
	}
	c.JSON(http.StatusOK, answer)
}

func (a *App) deleteMCPBinding(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	s, err := a.mcpVisibleService(ctx, actor, c.Param("id"))
	revoked := ""
	if err == nil {
		revoked, err = a.disconnect(ctx, s.ID, actor)
	}
	if err != nil {
		writeMCPError(c, err)
		return
	}
	a.auditConnect("mcp.binding.delete", actor, s.ID, map[string]any{"remoteRevoked": revoked})
	c.Status(http.StatusNoContent)
}

func mcpChangedMembers(scope wire.MCPSource, id string) []string {
	if scope == "user" {
		return []string{id}
	}
	return nil
}
