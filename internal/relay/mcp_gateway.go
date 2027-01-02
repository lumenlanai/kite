package relay

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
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
	"github.com/lumenlanai/kite/internal/relay/flows"

	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

type mcpSessionIdentity struct {
	member       string
	attended, en bool
	via          string
	compatEntry  string
	asker        string
	botRunID     string
	botServices  []string
	machine      string
	app          *appIdentity
	idemKey      string
	appTarget    *appDispatchTarget
}

func (a *App) mcpSessionFor(ctx context.Context, origin, sessionID string) (mcpSessionIdentity, error) {
	if caller, recognized, err := a.botToolCaller(ctx, origin, sessionID); recognized {
		if err != nil {
			return mcpSessionIdentity{}, err
		}
		if !a.botsEnabled() {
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
		response.Data, denied, _ = a.mcpServicesCall(ctx, identity, machine, req.SessionID, req.Arguments)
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
	a.startAddonDefaults(ctx, identity.member)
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

func (a *App) mcpServicesCall(ctx context.Context, identity mcpSessionIdentity, machine, session string, args json.RawMessage) (raw json.RawMessage, denied *wire.MCPServicesDenied, confirmation *wire.OpsNeedsConfirmation) {
	begin := time.Now()
	ctx, cancel := context.WithTimeout(withMCPEgressActor(ctx, identity.member, "catalog"), 60*time.Second)
	defer cancel()
	var responseBytes atomic.Int64
	ctx = context.WithValue(ctx, mcpCallBytesKey{}, &responseBytes)
	state := mcpServiceCallState{identity: identity, ops: a.opsEnabled()}
	if identity.botRunID != "" {
		session = opsBotSessionPrefix + identity.botRunID
	}
	extractCaller := addonExtractCaller{Member: identity.member, SessionID: session, Machine: machine}
	if identity.app != nil {
		extractCaller.AppInstallID = identity.app.installID
	}
	ctx = withAddonExtractCaller(ctx, extractCaller)
	if state.ops {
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
		state.call = newOpsCall(identity.member, session, action, via, args)
		state.call.AskerCredential = identity.asker
		if identity.app != nil {
			state.call.AppInstallID = identity.app.installID
		}
	}
	defer func() {
		if state.ops && denied != nil && state.call.Status == "" {
			a.recordDeniedOpsCall(ctx, state.call, denied.Code)
		}
		a.mcpAuditCall(identity.member, machine, session, state.service, state.tool, denied, len(args), int(responseBytes.Load()), time.Since(begin), state.call)
	}()
	var input wire.MCPServicesCall
	if len(args) > 64<<10 || decodeActionArguments(args, &input) != nil || len(input.Name) > 48 {
		return nil, a.mcpServiceDenial(&state, "mcp_input_invalid"), nil
	}
	if len(input.Arguments) > 0 {
		params := bytes.TrimSpace(input.Arguments)
		if len(params) == 0 || params[0] != '{' {
			return nil, a.mcpServiceDenial(&state, "mcp_input_invalid"), nil
		}
	}
	effective, denied := a.resolveMCPServiceCall(ctx, &state, input.Name)
	if denied != nil {
		return nil, denied, nil
	}
	if want := state.identity.appTarget; want != nil {
		if state.service.ID != want.serviceID || state.service.AddonInstallID != want.installID || state.tool.Name != want.toolName {
			return nil, a.mcpServiceDenial(&state, "mcp_tool_unknown"), nil
		}
	}
	if denied := a.checkMCPServiceCallAccess(ctx, &state, effective, input); denied != nil {
		return nil, denied, nil
	}
	if state.ops {
		return a.runMCPServiceOpsCall(ctx, &state, input.Arguments)
	}
	raw, denied = a.runMCPServiceUpstreamCall(ctx, &state, input.Arguments)
	return raw, denied, nil
}

type mcpServiceCallState struct {
	identity mcpSessionIdentity
	service  mcpService
	tool     mcpCatalogTool
	call     opsCall
	ops      bool
}

// refusalWords returns what a plugin said when it refused an application's
// call. Agents keep getting the code alone.
func (state *mcpServiceCallState) refusalWords(err error) json.RawMessage {
	var problem addonProblem
	if state.identity.app == nil || !errors.As(err, &problem) || problem.said == "" || problem.Next != "" {
		return nil
	}
	return json.RawMessage(problem.said)
}

func (a *App) mcpServiceDenial(state *mcpServiceCallState, code string) *wire.MCPServicesDenied {
	return a.mcpDenial(code, state.service, state.tool, state.identity.en)
}

func (a *App) mcpServiceError(state *mcpServiceCallState, err error) *wire.MCPServicesDenied {
	code := mcpNetworkCode(err)
	if state.ops {
		code = opsFailureCode(err)
	}
	d := a.mcpServiceDenial(state, code)
	d.Field = opsInputField(err)
	if d.Code == "mcp_input_invalid" && d.Field != "" {
		locale := agenttext.ZH
		if state.identity.en {
			locale = agenttext.EN
		}
		d.Next = agenttext.T(locale, "ops.error.mcp_input_invalid", nil)
	}
	var you ext.OpsNeedsYou
	if errors.As(err, &you) {
		d.Reason = you.Reason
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
		if addonErr.Next != "" {
			d.Next = addonErr.Next
		}
	}
	if d.Code == "mcp_upstream_not_allowed" {
		var refused *mcpEgressNotAllowedError
		if errors.As(err, &refused) {
			reason = refused.problem(d.Code, "")
		}
		d.Next = mcpCheckMessage(d.Code, state.identity.en, reason, true)
	}
	if d.Machine == "" && d.MachineState != "removed" && state.service.EgressMachineID != "" {
		d.Machine = a.machineDisplayName(state.service.EgressMachineID)
	}
	if d.Code == "mcp_machine_unavailable" {
		locale := agenttext.ZH
		if state.identity.en {
			locale = agenttext.EN
		}
		d.Next = agenttext.T(locale, "mcp.machine.unavailable."+d.MachineState, agenttext.P{"machine": d.Machine})
	}
	if d.Code == "host_outdated" {
		locale := agenttext.ZH
		if state.identity.en {
			locale = agenttext.EN
		}
		d.Next = agenttext.T(locale, "mcp.error.host_outdated.next", nil)
	}
	return d
}

func (a *App) resolveMCPServiceCall(ctx context.Context, state *mcpServiceCallState, name string) (mcpEffective, *wire.MCPServicesDenied) {
	identity := state.identity
	e, err := a.resolveMCP(ctx, identity.member)
	if err != nil {
		return e, a.mcpServiceDenial(state, mcpFailureCode(err))
	}
	// compat: legacy vendor names are tracked in T-15 of transitions.md.
	if catalog, suffix, old := strings.Cut(name, "__"); old && suffix != "" {
		for _, candidate := range e.services {
			if candidate.Name != catalog || e.serviceWinners[candidate.Name] != candidate.Scope ||
				candidate.CatalogID != catalog || candidate.AddonInstallID == "" || !identity.botAllowsService(candidate) {
				continue
			}
			if _, known := a.opsPin(catalog); known {
				entry := identity.compatEntry
				if entry == "" {
					entry = "daemon"
				}
				a.recordCompatHit(entry, name, identity.member, "vendor")
				return e, a.mcpServiceError(state, addonProblem{Code: sessiontools.ErrToolRenamed, Use: catalog + "_" + suffix})
			}
		}
	}
	state.service, state.tool, err = e.lookupExposed(ctx, name)
	if err != nil {
		if identity.botRunID != "" {
			return e, a.mcpServiceDenial(state, "mcp_tool_grant_required")
		}
		prefix, suffix, hasPrefix := strings.Cut(name, "__")
		legacyPrefix := hasPrefix
		if !hasPrefix {
			prefix, suffix, hasPrefix = strings.Cut(name, "_")
		}
		if hasPrefix && suffix != "" {
			for _, candidate := range e.services {
				if candidate.AddonInstallID == "" && e.serviceWinners[candidate.Name] == candidate.Scope &&
					(candidate.Name == prefix || candidate.CatalogID == prefix) {
					if _, known := a.opsPin(candidate.CatalogID); known {
						return e, a.mcpServiceError(state, addonProblem{Code: "plugin_unavailable", ServiceID: candidate.ID})
					}
				}
			}
		}
		if legacyPrefix && suffix != "" && mcpFailureCode(err) == "mcp_tool_not_found" {
			for _, candidate := range e.services {
				if candidate.Name != prefix || e.serviceWinners[prefix] != candidate.Scope || !candidate.CatalogNeedsBinding {
					continue
				}
				catalog, catalogErr := e.tools(ctx, candidate.ID)
				if catalogErr != nil {
					return e, a.mcpServiceDenial(state, mcpFailureCode(catalogErr))
				}
				if len(catalog) != 0 {
					continue
				}
				access, _, accessErr := e.serviceAccess(ctx, candidate)
				if accessErr != nil {
					return e, a.mcpServiceDenial(state, mcpFailureCode(accessErr))
				}
				if access == "unbound" {
					state.service, state.tool.ExposedName = candidate, name
					return e, a.mcpServiceDenial(state, "mcp_binding_required")
				}
			}
		}
		return e, a.mcpServiceDenial(state, mcpFailureCode(err))
	}
	return e, nil
}

func (a *App) checkMCPServiceCallAccess(ctx context.Context, state *mcpServiceCallState, e mcpEffective, input wire.MCPServicesCall) *wire.MCPServicesDenied {
	identity, service, tool := state.identity, state.service, state.tool
	if !identity.botAllowsService(service) {
		return a.mcpServiceDenial(state, "mcp_tool_grant_required")
	}
	if service.AddonInstallID == "" {
		if _, known := a.opsPin(service.CatalogID); known {
			return a.mcpServiceError(state, addonProblem{Code: "plugin_unavailable", ServiceID: service.ID})
		}
	}
	if service.AddonInstallID != "" && a.pluginToolUnavailable(input.Name, service) {
		return a.mcpServiceDenial(state, "unknown_tool")
	}
	if identity.botRunID != "" && !state.ops && !tool.ReadOnly {
		return a.mcpServiceDenial(state, "mcp_attended_required")
	}
	if state.ops {
		tool = a.opsCurrentToolRisk(service, tool)
		state.tool = tool
		state.call.setTool(service, tool, input.Arguments)
		if service.Scope != "user" && state.call.Via == "session" {
			state.call.Via = "team_member"
		}
	}
	if service.AddonInstallID != "" {
		install, err := a.addons.getInstall(ctx, service.AddonInstallID)
		if err != nil {
			return a.mcpServiceError(state, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5})
		}
		// Recorded before the state check so refused calls carry it too.
		state.call.AddonVersion = install.Version
		if err := a.addonInvocationState(ctx, install); err != nil {
			return a.mcpServiceError(state, err)
		}
		// A computer that cannot run the plugin now refuses the call before any
		// card or running row exists.
		if install.RunKind == "machine" && !(install.multiTarget() && a.addonAnyMachineReady(ctx, install)) {
			machine := install.RunMachineID.String
			// A plugin on several computers gets here only when none can take the call.
			if conn, online := a.hub.DaemonConn(machine); !online || conn.addonHost == nil {
				machineState := "offline"
				if online {
					machineState = "outdated"
				}
				return a.mcpServiceError(state, mcpError{code: "mcp_machine_unavailable", machineState: machineState, machineName: a.machineDisplayName(machine)})
			} else if install.multiTarget() {
				return a.mcpServiceError(state, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5})
			}
		}
	}
	if service.State == "disabled" || service.CatalogID != "" && service.AddonInstallID == "" && !state.ops {
		return a.mcpServiceDenial(state, "mcp_service_disabled")
	}
	if state.ops && a.opsToolInternal(service, tool.Name) {
		return a.mcpServiceDenial(state, "mcp_tool_unknown")
	}
	if tool.Access == "grant" && (slices.Contains(e.scope.Revoked[service.ID], tool.Name) || !slices.Contains(e.scope.Grants[service.ID], tool.Name)) {
		return a.mcpServiceDenial(state, "mcp_tool_grant_required")
	}
	if !state.ops && !identity.attended && !tool.ReadOnly {
		return a.mcpServiceDenial(state, "mcp_attended_required")
	}
	access, _, err := e.serviceAccess(ctx, service)
	if err != nil {
		return a.mcpServiceDenial(state, mcpFailureCode(err))
	}
	switch access {
	case "revoked":
		return a.mcpServiceDenial(state, "mcp_access_revoked")
	case "unbound", "pending":
		return a.mcpServiceDenial(state, "mcp_binding_required")
	case "expired":
		return a.mcpServiceDenial(state, "mcp_binding_expired")
	}
	if err := a.checkMCPEgress(ctx, service, false); err != nil {
		return a.mcpServiceError(state, err)
	}
	if len(service.Auth.EgressPendingHosts) != 0 {
		return a.mcpServiceDenial(state, "mcp_machine_egress_denied")
	}
	limits, _, _, _, err := a.mcp.store.limits(ctx)
	if err != nil {
		return a.mcpServiceDenial(state, "mcp_quota_unavailable")
	}
	if limits.quotaLimits() != [3]int{} {
		window, retry, err := a.mcp.quota.take(ctx, limits, identity.member, service.ID)
		if err != nil {
			return a.mcpServiceDenial(state, mcpFailureCode(err))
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
			if identity.app == nil && a.hasRole(identity.member, RoleSystemAdmin) {
				d.Next += " " + agenttext.T(locale, "mcp.rate.admin.next", nil)
			}
			return d
		}
	}
	return nil
}

func (a *App) runMCPServiceOpsCall(ctx context.Context, state *mcpServiceCallState, args json.RawMessage) (json.RawMessage, *wire.MCPServicesDenied, *wire.OpsNeedsConfirmation) {
	identity, service, tool := state.identity, state.service, state.tool
	call := &state.call
	normalized, err := normalizedOpsArgs(args)
	if err != nil {
		return nil, a.mcpServiceError(state, err), nil
	}
	call.setTool(service, tool, normalized)
	if identity.app != nil {
		call.IdemKey = identity.idemKey
		if call.IdemKey == "" {
			call.IdemKey = call.ID
		} else {
			previous, err := a.opsCalls().appCallByKey(ctx, *call)
			if err == nil {
				if !opsAppCallMatches(previous, *call) {
					return nil, a.mcpServiceError(state, mcpFailure("idempotency_conflict", "")), nil
				}
				return a.appReplayOpsCall(ctx, state, previous, normalized)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return nil, a.mcpServiceError(state, err), nil
			}
		}
	}
	// An application's call is judged like an agent's.
	verdict := opsGate(service, tool, call.Via, identity.attended, true)
	if verdict == opsDeny {
		return nil, a.mcpServiceDenial(state, "ops_not_allowed"), nil
	}
	confirm := verdict == opsAsk
	if !confirm && call.Risk != "read" {
		confirm, err = a.opsCalls().priorUnknown(ctx, *call)
		if err != nil {
			return nil, a.mcpServiceError(state, err), nil
		}
	}
	if confirm {
		key := ""
		rawKey := false
		if identity.app != nil && identity.idemKey != "" {
			key, rawKey = identity.idemKey, true
		}
		opened, ids, err := a.openOpsCallKey(ctx, *call, service, tool, normalized, "", key, rawKey)
		if err != nil {
			return nil, a.mcpServiceError(state, err), nil
		}
		*call = opened
		if opsIsTerminal(opened.Status) || opened.Status == "confirmed" || opened.Status == "running" {
			if identity.app != nil {
				return a.appReplayOpsCall(ctx, state, opened, normalized)
			}
		}
		if opsIsTerminal(opened.Status) {
			if len(opened.Result) != 0 {
				return opened.Result, nil, nil
			}
			return nil, a.mcpServiceDenial(state, "ops_call_settled"), nil
		}
		result, err := opsConfirmationResult(*call, ids, identity.en)
		if err != nil {
			return nil, a.mcpServiceError(state, err), nil
		}
		if identity.app != nil {
			conf := opsConfirmationForCall(*call, ids)
			return result, nil, &conf
		}
		return result, nil, nil
	}
	call.Status = "running"
	if err := a.retainAddonOpsArguments(ctx, call, service, normalized); err != nil {
		call.Status = ""
		return nil, a.mcpServiceError(state, err), nil
	}
	if identity.app != nil {
		existing, reused, err := a.claimRunningOpsCall(ctx, *call)
		if err != nil {
			call.Status = ""
			return nil, a.mcpServiceError(state, err), nil
		}
		if reused {
			*call = existing
			return a.appReplayOpsCall(ctx, state, existing, normalized)
		}
	} else if err := insertOpsCall(ctx, a.opsCalls().db, *call); err != nil {
		call.Status = ""
		return nil, a.mcpServiceError(state, err), nil
	}
	result, executionErr := a.runOpsTool(ctx, *call, service, tool, normalized, identity.en)
	record := boundOpsResult(result, identity.en, opsResultMaxBytes)
	if err := a.recordOpsOutcome(ctx, call, record, executionErr, "running"); err != nil {
		return nil, a.mcpServiceError(state, err), nil
	}
	if executionErr != nil && !opsRelayed(executionErr) {
		return state.refusalWords(executionErr), a.mcpServiceError(state, executionErr), nil
	}
	// The caller of a read gets more than the record keeps, an application too.
	// An application that changes something gets the record, which is all a
	// repeat of its request can return: it is never run again.
	if identity.app != nil && call.Risk != "read" {
		return call.Result, nil, nil
	}
	return boundOpsResult(result, identity.en, opsAgentResultMaxBytes), nil, nil
}

// appReplayOpsCall returns the first outcome for one application call key. A
// read whose record holds only part of the result is read again, and the record
// stays as it is.
func (a *App) appReplayOpsCall(ctx context.Context, state *mcpServiceCallState, previous opsCall, args json.RawMessage) (json.RawMessage, *wire.MCPServicesDenied, *wire.OpsNeedsConfirmation) {
	if a.appRereadsOpsCall(ctx, state, previous) {
		call := state.call
		call.ID = previous.ID
		result, err := a.runOpsTool(ctx, call, state.service, state.tool, args, state.identity.en)
		if err != nil && !opsRelayed(err) {
			return state.refusalWords(err), a.mcpServiceError(state, err), nil
		}
		return boundOpsResult(result, state.identity.en, opsAgentResultMaxBytes), nil, nil
	}
	ids, err := a.opsCalls().listDecisions(ctx, previous.ID)
	if err != nil {
		return nil, a.mcpServiceError(state, err), nil
	}
	switch previous.Status {
	case "awaiting_confirmation":
		result, err := opsConfirmationResult(previous, ids, state.identity.en)
		if err != nil {
			return nil, a.mcpServiceError(state, err), nil
		}
		conf := opsConfirmationForCall(previous, ids)
		return result, nil, &conf
	case "confirmed", "running":
		return nil, a.mcpServiceDenial(state, "app_call_in_progress"), nil
	case "succeeded":
		if len(previous.Result) != 0 {
			return previous.Result, nil, nil
		}
	case "rejected":
		return nil, a.mcpServiceDenial(state, "ops_call_rejected"), nil
	case "expired":
		return nil, a.mcpServiceDenial(state, "ops_call_expired"), nil
	case "denied":
		code := previous.Code
		if code == "" {
			code = "ops_not_allowed"
		}
		return nil, a.mcpServiceDenial(state, code), nil
	}
	if len(previous.Result) != 0 {
		return previous.Result, nil, nil
	}
	if previous.Code != "" {
		return nil, a.mcpServiceDenial(state, previous.Code), nil
	}
	return nil, a.mcpServiceDenial(state, "ops_call_settled"), nil
}

// appRereadsOpsCall requires a read both then and now, still allowed to run.
func (a *App) appRereadsOpsCall(ctx context.Context, state *mcpServiceCallState, previous opsCall) bool {
	if previous.Status != "succeeded" && previous.Status != "failed" || !opsResultCut(previous.Result) {
		return false
	}
	identity, service, tool := state.identity, state.service, state.tool
	return previous.Risk == "read" && opsRisk(tool) == "read" &&
		opsGate(service, tool, state.call.Via, identity.attended, true) == opsRun
}

func (a *App) runMCPServiceUpstreamCall(ctx context.Context, state *mcpServiceCallState, args json.RawMessage) (json.RawMessage, *wire.MCPServicesDenied) {
	identity, service, tool := state.identity, state.service, state.tool
	ctx = a.opsCredentialContext(ctx, service, cmp.Or(state.call.ID, newOpsID(time.Now())))
	credential, b, err := a.credentialFor(ctx, service, identity.member, 0)
	if err != nil {
		return nil, a.mcpServiceError(state, err)
	}
	result, cut, err := a.mcp.upstream.callTool(ctx, service, identity.member, b.UpdatedAt, credential, tool.Name, args)
	if mcpUpstreamStatus(err, http.StatusUnauthorized) && service.AuthKind == "oauth" {
		credential, b, err = a.credentialFor(ctx, service, identity.member, b.UpdatedAt)
		if err != nil {
			return nil, a.mcpServiceError(state, err)
		}
		result, cut, err = a.mcp.upstream.callTool(ctx, service, identity.member, b.UpdatedAt, credential, tool.Name, args)
	}
	if mcpUpstreamStatus(err, http.StatusUnauthorized) && b.State == "authorized" {
		expire := a.markExpired
		if service.AddonInstallID != "" {
			expire = a.expireAddonKey
		}
		return nil, a.mcpServiceDenial(state, mcpFailureCode(expire(ctx, b)))
	}
	if err != nil {
		return nil, a.mcpServiceError(state, err)
	}
	result, err = frameResult(result, a.withServiceLabel(ctx, service).nameFor(groupLocale(identity.en)), identity.en, cut, credential)
	if err != nil {
		return nil, a.mcpServiceDenial(state, "mcp_upstream_error")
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
	var refused *flows.Error
	if errors.As(err, &refused) {
		return refused.Code
	}
	return "mcp_upstream_error"
}

// addonBindingURL is the web app's deep link to one installed plugin's sign-in.
func (a *App) addonBindingURL(installID string) string {
	link := strings.TrimRight(a.cfg.WebAppBaseURL, "/") + "/?settings=plugins&plugin=" + url.QueryEscape(installID) + "&open=signin"
	if u, err := url.Parse(link); err != nil || !mcpHTTPURL(u) {
		return ""
	}
	return link
}

func (a *App) mcpBindingURL(s mcpService) string {
	if s.AddonInstallID != "" {
		return a.addonBindingURL(s.AddonInstallID)
	}
	if a.cfg.WebAppBaseURL == "" {
		return ""
	}
	base, err := url.Parse(strings.TrimRight(a.cfg.WebAppBaseURL, "/") + "/settings/agents")
	if err != nil || !mcpHTTPURL(base) {
		return ""
	}
	base.RawQuery = url.Values{"mcp": {s.ID}}.Encode()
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
		d.BindURL = a.mcpBindingURL(s)
		next := "mcp.binding.next"
		if s.AddonInstallID != "" {
			next = "mcp.binding.plugin.next"
		}
		d.Next = agenttext.T(locale, next, nil)
	case "mcp_tool_grant_required", "mcp_access_revoked":
		d.Next = agenttext.T(locale, "mcp.grant.next", nil)
	case "mcp_attended_required":
		d.Next = agenttext.T(locale, "mcp.attended.next", nil)
	case "ops_not_allowed":
		d.Next = agenttext.T(locale, "ops.error.ops_not_allowed", nil)
	case "connect_host_update_required", "connect_outcome_unknown", "connect_refresh_unavailable":
		d.Next = agenttext.T(locale, "mcp.error."+code+".next", nil)
	case "server_billing_unknown":
		if t.Name == "start_server" || t.Name == "preview_start_server" {
			d.Next = agenttext.T(locale, "ops.error.server_billing_unknown.start", nil)
		}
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
	switch {
	case denied != nil:
		code, result = denied.Code, "denied"
	case call.Status == "failed": // the reply is the product's own refusal
		code, result = call.Code, "denied"
	}
	details := map[string]any{"tool": t.ExposedName, "code": code, "elapsedMs": duration.Milliseconds(), "argumentBytes": argBytes,
		"respBytes": respBytes, "egress": s.egressAuditPoint()}
	if endpoint, err := url.Parse(s.Endpoint); err == nil {
		details["host"] = endpoint.Hostname()
	}
	if call.ID != "" {
		details["risk"], details["callId"], details["actionId"], details["via"] = call.Risk, call.ID, call.ActionID, call.Via
		if call.AppInstallID != "" {
			details["app"] = a.appDisplayName(a.backgroundParent(), call.AppInstallID, a.accountAgentLocale(actor))
		}
		if s.AddonInstallID != "" {
			if install, err := a.addons.getInstall(a.backgroundParent(), s.AddonInstallID); err == nil {
				if manifest, err := install.manifest(); err == nil {
					details["hosts"] = manifest.Hosts
				}
			}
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
