package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/opsconn"
	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

type mcpSessionIdentity struct {
	member       string
	attended, en bool
	via          string
	asker        string
	botRunID     string
	botServices  []string
	machine      string
}

func (a *App) mcpSessionFor(ctx context.Context, origin, sessionID string) (mcpSessionIdentity, error) {
	if caller, recognized, err := a.botToolCaller(ctx, origin, sessionID); recognized {
		if err != nil {
			return mcpSessionIdentity{}, err
		}
		if !botsEnabled() {
			return mcpSessionIdentity{}, mcpFailure("mcp_feature_off", "")
		}
		bot, err := a.bots.get(ctx, caller.owner, caller.botID)
		if err != nil {
			return mcpSessionIdentity{}, mcpFailure(sessiontools.CodeBotNotFound, "")
		}
		return mcpSessionIdentity{member: caller.owner, botRunID: caller.runID, botServices: bot.Services,
			en: a.accountAgentLocale(caller.owner) == agenttext.EN}, nil
	}
	if strings.HasPrefix(sessionID, headlessLeadReqPrefix) {
		identity, err := a.actionIdentityFor(ctx, origin, sessionID)
		if err != nil {
			return mcpSessionIdentity{}, err
		}
		if identity.role != wire.ActionRoleWorker {
			return mcpSessionIdentity{}, mcpFailure("mcp_tool_not_found", "")
		}
		return mcpSessionIdentity{member: identity.owner}, nil
	}
	s, found := a.sessions.Get(sessionID)
	if !found || !s.Running || s.MachineID != origin {
		return mcpSessionIdentity{}, errActionSessionIdentity
	}
	if s.Kind == wire.SessionKindShell {
		return mcpSessionIdentity{}, mcpFailure("mcp_tool_not_found", "")
	}
	identity := mcpSessionIdentity{attended: attendedSession(s), en: strings.HasPrefix(strings.ToLower(s.AgentLocale), "en")}
	if s.ActionRole == "" {
		member, err := a.actionTrackingOwnerFor(origin, sessionID)
		identity.member = member
		return identity, err
	}
	caller, err := a.actionIdentityFor(ctx, origin, sessionID)
	if err != nil {
		return mcpSessionIdentity{}, err
	}
	identity.member = caller.owner
	if caller.role == wire.ActionRoleOrchestrator {
		// The legacy helper excludes action roles. This carrier was already
		// authenticated as the orchestrator, so check its terminal/ACP facts.
		carrier := caller.session
		carrier.ActionRole = ""
		identity.attended = attendedSession(carrier)
	}
	return identity, nil
}

func (a *App) handleMCPServiceAction(machine string, req wire.ActionToolRequest) {
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	defer cancel()
	response := wire.ActionToolResponse{ReqID: req.ReqID, SessionID: req.SessionID, Status: wire.ActionToolStatusOK}
	identity, err := a.mcpSessionFor(ctx, machine, req.SessionID)
	if err == nil && identity.botRunID != "" && !botMethodAllowed(req.Method) {
		err = mcpFailure(sessiontools.CodeBotToolNotAllowed, "")
	}
	if err == nil {
		var release func()
		ctx, release, err = a.operationHooks().Admit(ctx, identity.member)
		if err == nil {
			defer release()
		}
	}
	var denied *wire.MCPServicesDenied
	switch {
	case err != nil:
		code := "session_identity_denied"
		var known mcpError
		if errors.As(err, &known) {
			code = known.code
		}
		denied = a.mcpDenial(code, mcpService{}, mcpCatalogTool{}, identity.en)
	case !a.mcpEnabled():
		denied = a.mcpDenial("mcp_feature_off", mcpService{}, mcpCatalogTool{}, identity.en)
	case req.Method == wire.MethodMCPServicesList:
		var list wire.MCPServicesList
		identity.machine = machine
		list, err = a.mcpServicesList(ctx, identity)
		if err == nil {
			response.Data, err = json.Marshal(list)
		}
	case req.Method == wire.MethodMCPServicesCall:
		response.Data, denied = a.mcpServicesCall(ctx, identity, machine, req.SessionID, req.Arguments)
		if identity.botRunID != "" && denied != nil {
			switch denied.Code {
			case "ops_pending_limit":
				a.appendBotBlocked(ctx, identity.member, identity.botRunID, botBlockedOpsLimit, denied.Tool)
			case "mcp_attended_required":
				a.appendBotBlocked(ctx, identity.member, identity.botRunID, botBlockedAttended, denied.Tool)
			}
		}
	}
	if denied == nil && err != nil {
		denied = a.mcpDenial("mcp_upstream_error", mcpService{}, mcpCatalogTool{}, identity.en)
	}
	if denied != nil {
		response.Status = wire.ActionToolStatusDenied
		response.ErrorCode, response.Message = denied.Code, denied.Next
		response.Detail, _ = json.Marshal(denied)
	}
	a.sendActionToolResponse(machine, response)
}

func (a *App) mcpServicesList(ctx context.Context, identity mcpSessionIdentity) (wire.MCPServicesList, error) {
	a.startAddonDefaults(identity.member)
	e, err := a.resolveMCP(ctx, identity.member)
	if err != nil {
		return wire.MCPServicesList{}, err
	}
	list := wire.MCPServicesList{LimitsManageable: a.hasRole(identity.member, RoleSystemAdmin),
		Tools: make([]wire.MCPServiceTool, 0), AddonToolsComplete: true}
	canHostAddons := true
	if identity.machine != "" {
		conn, online := a.hub.DaemonConn(identity.machine)
		canHostAddons = online && conn.addonHost != nil
	}
	for _, s := range e.services {
		if !identity.botAllowsService(s) {
			continue
		}
		if s.AddonInstallID == "" {
			if _, known := a.opsPin(s.CatalogID); known {
				continue
			}
		}
		if s.AddonInstallID != "" {
			// compat: T-13 (scripts/guards/transitions.md) — daemons without
			// addon.host.v1 cannot run plugin tools, so their names are left out.
			if !canHostAddons {
				continue
			}
			install, err := a.addons.getInstall(ctx, s.AddonInstallID)
			if err != nil || a.addonInvocationState(ctx, install) != nil {
				continue
			}
		}
		access, _, err := e.serviceAccess(ctx, s)
		if err != nil {
			return list, err
		}
		switch access {
		case "disabled", "shadowed", "revoked":
			continue
		}
		tools, err := e.tools(ctx, s.ID)
		if err != nil {
			return list, err
		}
		for _, tool := range tools {
			if s.AddonInstallID != "" && a.pluginToolUnavailable(tool.ExposedName, s) {
				continue
			}
			tool = a.opsCurrentToolRisk(s, tool)
			if tool.Access == "blocked" || (!a.opsEnabled() && !identity.attended && !tool.ReadOnly) {
				continue
			}
			if a.opsEnabled() && opsPolicyFor(s, tool) == "off" {
				continue
			}
			mine := e.toolState(s, tool, access)
			if mine == "needs_grant" || mine == "grant_revoked" || mine == "unknown" {
				continue
			}
			if s.AddonInstallID != "" {
				if len(list.AddonTools) < 1024 {
					list.AddonTools = append(list.AddonTools, tool.ExposedName)
				} else {
					list.AddonToolsComplete = false
				}
			}
			if len(list.Tools) >= mcpCatalogLimit {
				list.Omitted++
				continue
			}
			suffix := ""
			if mine == "needs_binding" {
				locale := agenttext.ZH
				if identity.en {
					locale = agenttext.EN
				}
				suffix = agenttext.T(locale, "mcp.binding.suffix", nil)
			}
			description := mcpTrimRunes("["+s.DisplayName+"] "+tool.Description, 1024-len([]rune(suffix))) + suffix
			list.Tools = append(list.Tools, wire.MCPServiceTool{
				Name: tool.ExposedName, Service: s.Name, ServiceTitle: s.DisplayName, Source: s.Scope, Title: tool.Title,
				Description: description, InputSchema: tool.InputSchema, ReadOnly: tool.ReadOnly, NeedsBinding: mine == "needs_binding",
				Risk: tool.Risk, Plugin: s.AddonInstallID,
			})
		}
	}
	list.Skills, list.SkillsOmitted = e.skillIndex()
	if identity.botRunID != "" {
		list.LimitsManageable = false
		list.Skills = nil
	}
	list.Rev = mcpRevision(list)
	return list, nil
}

func (a *App) mcpServicesCall(ctx context.Context, identity mcpSessionIdentity, machine, session string, args json.RawMessage) (raw json.RawMessage, denied *wire.MCPServicesDenied) {
	begin := time.Now()
	ctx, cancel := context.WithTimeout(withMCPEgressActor(ctx, identity.member, "catalog"), 60*time.Second)
	defer cancel()
	var responseBytes atomic.Int64
	ctx = context.WithValue(ctx, mcpCallBytesKey{}, &responseBytes)
	var service mcpService
	var tool mcpCatalogTool
	var call opsCall
	ops := a.opsEnabled()
	if identity.botRunID != "" {
		session = opsBotSessionPrefix + identity.botRunID
	}
	if ops {
		via := identity.via
		if via == "" {
			via = "session"
		}
		action := ""
		if identity.botRunID == "" {
			if existing, found := a.sessions.Get(session); found {
				action = existing.TaskID
			}
		}
		call = newOpsCall(identity.member, session, action, via, args)
		call.AskerCredential = identity.asker
	}
	defer func() {
		if ops && denied != nil && call.Status == "" {
			a.recordDeniedOpsCall(ctx, call, denied.Code)
		}
		a.mcpAuditCall(identity.member, machine, session, service, tool, denied, len(args), int(responseBytes.Load()), time.Since(begin), call)
	}()
	reject := func(code string) (json.RawMessage, *wire.MCPServicesDenied) {
		return nil, a.mcpDenial(code, service, tool, identity.en)
	}
	rejectRequest := func(err error) (json.RawMessage, *wire.MCPServicesDenied) {
		code := mcpNetworkCode(err)
		if ops {
			code = opsFailureCode(err)
		}
		d := a.mcpDenial(code, service, tool, identity.en)
		d.Field = opsInputField(err)
		if d.Code == "mcp_input_invalid" && d.Field != "" {
			locale := agenttext.ZH
			if identity.en {
				locale = agenttext.EN
			}
			d.Next = agenttext.T(locale, "ops.error.mcp_input_invalid", nil)
		}
		var you ext.OpsNeedsYou
		if errors.As(err, &you) {
			d.Reason = you.Reason
		}
		var upstream *opsconn.UpstreamError
		if errors.As(err, &upstream) {
			d.VendorCode = mcpTrimRunes(upstream.VendorCode, 64)
		}
		var reason mcpError
		if errors.As(err, &reason) {
			d.MachineState, d.Machine = reason.machineState, reason.machineName
		}
		var addonErr addonProblem
		if errors.As(err, &addonErr) {
			d.RetryAfterSec = addonErr.RetryAfterSec
			d.Retryable, d.Use = addonRetryable(addonErr.Code), addonErr.Use
			d.AvailableVersion = addonErr.AvailableVersion
		}
		if d.Code == "mcp_upstream_not_allowed" {
			var refused *mcpEgressNotAllowedError
			if errors.As(err, &refused) {
				reason = refused.problem(d.Code, "")
			}
			d.Next = mcpCheckMessage(d.Code, identity.en, reason, true)
		}
		if d.Machine == "" && d.MachineState != "removed" && service.EgressMachineID != "" {
			d.Machine = a.machineDisplayName(service.EgressMachineID)
		}
		if d.Code == "mcp_machine_unavailable" {
			locale := agenttext.ZH
			if identity.en {
				locale = agenttext.EN
			}
			d.Next = agenttext.T(locale, "mcp.machine.unavailable."+d.MachineState, agenttext.P{"machine": d.Machine})
		}
		return nil, d
	}
	var input wire.MCPServicesCall
	if len(args) > 64<<10 || decodeActionArguments(args, &input) != nil || len(input.Name) > 48 {
		return reject("mcp_input_invalid")
	}
	if len(input.Arguments) > 0 {
		params := bytes.TrimSpace(input.Arguments)
		if len(params) == 0 || params[0] != '{' {
			return reject("mcp_input_invalid")
		}
	}
	e, err := a.resolveMCP(ctx, identity.member)
	if err != nil {
		return reject(mcpFailureCode(err))
	}
	// compat: remove in v0.52.0 after the production audit window in transitions.md.
	if catalog, name, old := strings.Cut(input.Name, "__"); old && name != "" {
		for _, candidate := range e.services {
			if candidate.Name != catalog || e.serviceWinners[candidate.Name] != candidate.Scope ||
				candidate.CatalogID != catalog || candidate.AddonInstallID == "" || !identity.botAllowsService(candidate) {
				continue
			}
			if _, known := a.opsPin(catalog); known {
				entry := "daemon"
				if identity.via == "delegated" {
					entry = "delegated"
				}
				a.recordCompatHit(entry, input.Name, identity.member, "vendor")
				return rejectRequest(addonProblem{Code: sessiontools.ErrToolRenamed, Use: catalog + "_" + name})
			}
		}
	}
	service, tool, err = e.lookupExposed(ctx, input.Name)
	if err != nil {
		if identity.botRunID != "" {
			return reject("mcp_tool_grant_required")
		}
		name, suffix, hasPrefix := strings.Cut(input.Name, "__")
		legacyPrefix := hasPrefix
		if !hasPrefix {
			name, suffix, hasPrefix = strings.Cut(input.Name, "_")
		}
		if hasPrefix && suffix != "" {
			for _, candidate := range e.services {
				if candidate.AddonInstallID == "" && e.serviceWinners[candidate.Name] == candidate.Scope &&
					(candidate.Name == name || candidate.CatalogID == name) {
					if _, known := a.opsPin(candidate.CatalogID); known {
						return rejectRequest(addonProblem{Code: "plugin_unavailable", ServiceID: candidate.ID})
					}
				}
			}
		}
		if legacyPrefix && suffix != "" && mcpFailureCode(err) == "mcp_tool_not_found" {
			for _, candidate := range e.services {
				if candidate.Name != name || e.serviceWinners[name] != candidate.Scope || !candidate.CatalogNeedsBinding {
					continue
				}
				catalog, catalogErr := e.tools(ctx, candidate.ID)
				if catalogErr != nil {
					return reject(mcpFailureCode(catalogErr))
				}
				if len(catalog) != 0 {
					continue
				}
				access, _, accessErr := e.serviceAccess(ctx, candidate)
				if accessErr != nil {
					return reject(mcpFailureCode(accessErr))
				}
				if access == "unbound" {
					service, tool.ExposedName = candidate, input.Name
					return reject("mcp_binding_required")
				}
			}
		}
		return reject(mcpFailureCode(err))
	}
	if !identity.botAllowsService(service) {
		return reject("mcp_tool_grant_required")
	}
	if service.AddonInstallID == "" {
		if _, known := a.opsPin(service.CatalogID); known {
			return rejectRequest(addonProblem{Code: "plugin_unavailable", ServiceID: service.ID})
		}
	}
	if service.AddonInstallID != "" && a.pluginToolUnavailable(input.Name, service) {
		return reject("unknown_tool")
	}
	if identity.botRunID != "" && !ops && !tool.ReadOnly {
		return reject("mcp_attended_required")
	}
	if ops {
		tool = a.opsCurrentToolRisk(service, tool)
		call.setTool(service, tool, input.Arguments)
		if service.Scope != "user" && call.Via == "session" {
			call.Via = "team_member"
		}
	}
	if service.AddonInstallID != "" {
		install, err := a.addons.getInstall(ctx, service.AddonInstallID)
		if err != nil {
			return rejectRequest(addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5})
		}
		// Recorded before the state check so refused calls carry it too.
		call.AddonVersion = install.Version
		if err := a.addonInvocationState(ctx, install); err != nil {
			return rejectRequest(err)
		}
		// A computer that cannot run the plugin now refuses the call before any
		// card or running row exists.
		if install.RunKind == "machine" {
			machine := install.RunMachineID.String
			if conn, online := a.hub.DaemonConn(machine); !online || conn.addonHost == nil {
				state := "offline"
				if online {
					state = "outdated"
				}
				return rejectRequest(mcpError{code: "mcp_machine_unavailable", machineState: state, machineName: a.machineDisplayName(machine)})
			}
		}
	}
	if service.State == "disabled" || service.CatalogID != "" && service.AddonInstallID == "" && !ops {
		return reject("mcp_service_disabled")
	}
	if ops && a.opsToolInternal(service, tool.Name) {
		return reject("mcp_tool_unknown")
	}
	if tool.Access == "grant" && (slices.Contains(e.scope.Revoked[service.ID], tool.Name) || !slices.Contains(e.scope.Grants[service.ID], tool.Name)) {
		return reject("mcp_tool_grant_required")
	}
	if !ops && !identity.attended && !tool.ReadOnly {
		return reject("mcp_attended_required")
	}
	access, _, err := e.serviceAccess(ctx, service)
	if err != nil {
		return reject(mcpFailureCode(err))
	}
	switch access {
	case "revoked":
		return reject("mcp_access_revoked")
	case "unbound", "pending":
		return reject("mcp_binding_required")
	case "expired":
		return reject("mcp_binding_expired")
	}
	if err := a.checkMCPEgress(ctx, service, false); err != nil {
		return rejectRequest(err)
	}
	if len(service.Auth.EgressPendingHosts) != 0 {
		return reject("mcp_machine_egress_denied")
	}
	limits, _, _, _, err := a.mcp.store.limits(ctx)
	if err != nil {
		return reject("mcp_quota_unavailable")
	}
	if limits.quotaLimits() != [3]int{} {
		window, retry, err := a.mcp.quota.take(ctx, limits, identity.member, service.ID)
		if err != nil {
			return reject(mcpFailureCode(err))
		}
		if window != "" {
			d := a.mcpDenial("mcp_rate_limited", service, tool, identity.en)
			d.Window = window
			d.RetryAfterSec = int((retry + time.Second - 1) / time.Second)
			locale := agenttext.ZH
			if identity.en {
				locale = agenttext.EN
			}
			d.Next = agenttext.T(locale, "mcp.rate."+window+".next", agenttext.P{
				"n": fmt.Sprint(d.RetryAfterSec), "h": fmt.Sprint(max(1, (d.RetryAfterSec+3599)/3600)),
			})
			if a.hasRole(identity.member, RoleSystemAdmin) {
				d.Next += " " + agenttext.T(locale, "mcp.rate.admin.next", nil)
			}
			return nil, d
		}
	}
	if ops {
		normalized, err := normalizedOpsArgs(input.Arguments)
		if err != nil {
			return rejectRequest(err)
		}
		input.Arguments = normalized
		call.setTool(service, tool, normalized)
		verdict := opsGate(service, tool, call.Via, identity.attended, true)
		if verdict == opsDeny {
			return reject("ops_not_allowed")
		}
		confirm := verdict == opsAsk
		if !confirm && call.Risk != "read" {
			confirm, err = a.opsCalls().priorUnknown(ctx, call)
			if err != nil {
				return rejectRequest(err)
			}
		}
		if confirm {
			opened, ids, err := a.openOpsCall(ctx, call, service, tool, normalized, "", "")
			if err != nil {
				return rejectRequest(err)
			}
			call = opened
			if opsIsTerminal(opened.Status) {
				if len(opened.Result) != 0 {
					return opened.Result, nil
				}
				return reject("ops_call_settled")
			}
			result, err := opsConfirmationResult(call, ids, identity.en)
			if err != nil {
				return rejectRequest(err)
			}
			return result, nil
		}
		call.Status = "running"
		if err := a.retainAddonOpsArguments(ctx, &call, service, normalized); err != nil {
			call.Status = ""
			return rejectRequest(err)
		}
		if err := insertOpsCall(ctx, a.opsCalls().db, call); err != nil {
			call.Status = ""
			return rejectRequest(err)
		}
		result, executionErr := a.executeOpsTool(ctx, call, service, tool, input.Arguments, identity.en)
		if err := a.recordOpsOutcome(ctx, &call, result, executionErr, "running"); err != nil {
			return rejectRequest(err)
		}
		if executionErr != nil {
			return rejectRequest(executionErr)
		}
		return result, nil
	}
	credential, b, err := a.credentialFor(ctx, service, identity.member, 0)
	if err != nil {
		return rejectRequest(err)
	}
	result, cut, err := a.mcp.upstream.callTool(ctx, service, identity.member, b.UpdatedAt, credential, tool.Name, input.Arguments)
	if mcpUpstreamStatus(err, http.StatusUnauthorized) && service.AuthKind == "oauth" {
		credential, b, err = a.credentialFor(ctx, service, identity.member, b.UpdatedAt)
		if err != nil {
			return rejectRequest(err)
		}
		result, cut, err = a.mcp.upstream.callTool(ctx, service, identity.member, b.UpdatedAt, credential, tool.Name, input.Arguments)
	}
	if mcpUpstreamStatus(err, http.StatusUnauthorized) && b.State == "authorized" {
		return reject(mcpFailureCode(a.markExpired(ctx, b)))
	}
	if err != nil {
		return rejectRequest(err)
	}
	result, err = frameResult(result, service.DisplayName, identity.en, cut, credential)
	if err != nil {
		return reject("mcp_upstream_error")
	}
	return result, nil
}

func mcpFailureCode(err error) string {
	var addonErr addonProblem
	if errors.As(err, &addonErr) {
		return addonErr.Code
	}
	var result mcpError
	if errors.As(err, &result) {
		return result.code
	}
	return "mcp_upstream_error"
}

func (a *App) mcpBindingURL(service string) string {
	if a.cfg.WebAppBaseURL == "" {
		return ""
	}
	base, err := url.Parse(strings.TrimRight(a.cfg.WebAppBaseURL, "/") + "/settings/agents")
	if err != nil || !mcpHTTPURL(base) {
		return ""
	}
	base.RawQuery = url.Values{"mcp": {service}}.Encode()
	return base.String()
}

func (a *App) mcpDenial(code string, s mcpService, t mcpCatalogTool, en bool) *wire.MCPServicesDenied {
	d := &wire.MCPServicesDenied{Code: code, Service: s.Name, Tool: t.ExposedName, Next: code}
	locale := agenttext.ZH
	if en {
		locale = agenttext.EN
	}
	switch code {
	case "mcp_binding_required", "mcp_binding_expired", "mcp_credential_gone":
		d.BindURL = a.mcpBindingURL(s.ID)
		d.Next = agenttext.T(locale, "mcp.binding.next", nil)
	case "mcp_tool_grant_required", "mcp_access_revoked":
		d.Next = agenttext.T(locale, "mcp.grant.next", nil)
	case "mcp_attended_required":
		d.Next = agenttext.T(locale, "mcp.attended.next", nil)
	case "ops_not_allowed":
		d.Next = agenttext.T(locale, "ops.error.ops_not_allowed", nil)
	}
	return d
}

func (a *App) mcpAuditMutation(kind ext.AuditKind, member, target string) {
	if a.audit != nil {
		a.audit.Log(AuditEntry{At: time.Now().UTC(), Kind: kind, Actor: member, Target: target, Result: "ok"})
	}
}

func (a *App) mcpAuditCall(actor, machine, session string, s mcpService, t mcpCatalogTool, denied *wire.MCPServicesDenied, argBytes, respBytes int, duration time.Duration, call opsCall) {
	if a.audit == nil {
		return
	}
	code, result := "ok", "ok"
	if denied != nil {
		code, result = denied.Code, "denied"
	}
	details := map[string]any{"tool": t.ExposedName, "code": code, "elapsedMs": duration.Milliseconds(), "argumentBytes": argBytes,
		"respBytes": respBytes, "egress": s.egressAuditPoint()}
	if endpoint, err := url.Parse(s.Endpoint); err == nil {
		details["host"] = endpoint.Hostname()
	}
	if call.ID != "" {
		details["risk"], details["callId"], details["actionId"], details["via"] = call.Risk, call.ID, call.ActionID, call.Via
		if s.AddonInstallID != "" {
			if install, err := a.addons.getInstall(a.backgroundParent(), s.AddonInstallID); err == nil {
				if manifest, err := install.manifest(); err == nil {
					details["hosts"] = manifest.Hosts
				}
			}
		} else if entry, ok := a.mcp.catalog.Find(s.CatalogID); ok && strings.HasPrefix(s.Endpoint, "builtin:") {
			details["hosts"] = entry.Hosts
		}
	}
	if denied != nil && denied.Window != "" {
		details["window"] = denied.Window
	}
	detail, _ := json.Marshal(details)
	a.audit.Log(AuditEntry{At: time.Now().UTC(), Kind: "mcp.tool.call", Actor: actor, MachineID: machine, SessionID: session, Target: s.ID, Result: result, Detail: string(detail)})
}

func (a *App) notifyMCPChanged(ctx context.Context, members []string) {
	if a.hub == nil || a.sessions == nil || ctx.Err() != nil {
		return
	}
	byMachine := make(map[string][]string)
	for _, s := range a.sessions.List() {
		if !s.Running || s.Kind == wire.SessionKindShell || (len(members) > 0 && !slices.Contains(members, s.StartedBy)) {
			continue
		}
		byMachine[s.MachineID] = append(byMachine[s.MachineID], s.ID)
	}
	rev := uuid.NewString()
	for machine, ids := range byMachine {
		conn, ok := a.hub.DaemonConn(machine)
		if !ok || !conn.mcpServicesCap {
			continue
		}
		frame, err := wire.NewFrame(wire.TypeMCPServicesChanged, wire.MCPServicesChanged{SessionIDs: ids, Rev: rev})
		if err == nil {
			a.hub.sendToDaemonConn(conn, frame)
		}
	}
}
