package daemon

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// toolNotFoundResult answers a tool the session's profile does not list.
func toolNotFoundResult() any {
	result := textResult("mcp_tool_not_found", true)
	result.StructuredContent = wire.MCPServicesDenied{Code: "mcp_tool_not_found"}
	return result
}

func (s *mcpServer) routePluginOrHubTool(ctx context.Context, p toolCallParams) (addonRoute, any, bool) {
	route := addonRouteNotAddon
	if mcpServiceToolPattern.MatchString(p.Name) || p.Name == sessiontools.CallMCPTool {
		if secretEgressArgsHit(mcpSessionIDFrom(ctx), p.Arguments) {
			return route, textResult(secretArgsRejected, true), true
		}
		return route, s.callServiceTool(ctx, p.Name, p.Arguments), true
	}
	productTool := strings.Contains(p.Name, "_") && daemonext.IsHubProductName(p.Name)
	if mcpSessionIDFrom(ctx) != "" && s.mcpServicesOffered() {
		route = s.addonRoute(ctx, p.Name)
	}
	if route != addonRouteNotAddon && secretEgressArgsHit(mcpSessionIDFrom(ctx), p.Arguments) {
		return route, textResult(secretArgsRejected, true), true
	}
	if route == addonRouteUnknown && productTool {
		route = s.refreshAddonRoute(ctx, p.Name)
		if route == addonRouteUnknown {
			result := textResult("plugin_unavailable", true)
			result.StructuredContent = wire.MCPServicesDenied{Code: "plugin_unavailable", RetryAfterSec: 2}
			return route, result, true
		}
	}
	if route == addonRouteAddon {
		return route, s.callServiceTool(ctx, p.Name, p.Arguments), true
	}
	if hub := s.sessionHub(ctx); hub != nil {
		if secretEgressArgsHit(mcpSessionIDFrom(ctx), p.Arguments) {
			return route, textResult(secretArgsRejected, true), true
		}
		entry := p.Name == "search_tools" || p.Name == "load_tools" || p.Name == "call_tool" || p.Name == "get_skill"
		if entry || productTool {
			return route, hub.ToolsCall(ctx, hubLocal{s}, p.Name, p.Arguments), true
		}
	}
	return route, nil, false
}

func (s *mcpServer) dispatchVerifiedTool(ctx context.Context, id json.RawMessage, p toolCallParams, route addonRoute) ([]byte, bool) {
	// 行动代号与续接（牵线 J3）：十一件工具原样转给 relay；put_action_doc 的 localPath 在本机先读成 content / 分块上传。
	if method := sessiontools.GroupToolForMethod(p.Name); method != "" {
		if link, ok := s.del.(*RelayLink); !ok || !link.groupsCap.Load() {
			return s.encode(id, textResult("not_offered", true), nil)
		}
		return s.encode(id, s.callActionTool(ctx, method, p.Arguments), nil)
	}
	if method := sessiontools.BotToolForMethod(p.Name); method != "" {
		if link, ok := s.del.(*RelayLink); !ok || !link.botsCap.Load() || method == sessiontools.BotPost || s.actionRoleForSession(ctx) != "" {
			return s.encode(id, textResult("not_offered", true), nil)
		}
		return s.encode(id, s.callActionTool(ctx, method, p.Arguments), nil)
	}
	if method := sessiontools.AgentInstallToolForMethod(p.Name); method != "" {
		if !s.localSessionCaps(ctx).canInstall {
			return s.encode(id, textResult(localSessionOnlyText(), true), nil)
		}
		return s.encode(id, s.callActionTool(ctx, method, p.Arguments), nil)
	}
	if method := sessiontools.AdminRunToolForMethod(p.Name); method != "" {
		if !s.localSessionCaps(ctx).canInstall {
			return s.encode(id, textResult("scope_denied", true), nil)
		}
		return s.encode(id, s.callActionTool(ctx, method, p.Arguments), nil)
	}
	if method := sessiontools.CustomAgentToolForMethod(p.Name); method != "" {
		if !s.localSessionCaps(ctx).canEnroll {
			return s.encode(id, textResult(localSessionOnlyText(), true), nil)
		}
		return s.encode(id, s.callActionTool(ctx, method, p.Arguments), nil)
	}
	if method := sessiontools.MachineEnrollToolForMethod(p.Name); method != "" {
		if !s.localSessionCaps(ctx).canEnroll {
			return s.encode(id, textResult(localSessionOnlyText(), true), nil)
		}
		return s.encode(id, s.callActionTool(ctx, method, p.Arguments), nil)
	}
	if method := sessiontools.MachineUpdateMethod(p.Name); method != "" {
		if !s.localRestartToolsAllowed(ctx) {
			return s.encode(id, textResult(localSessionOnlyText(), true), nil)
		}
		return s.encode(id, s.callActionTool(ctx, method, p.Arguments), nil)
	}
	if sessiontools.IsSSHServerTool(p.Name) {
		return s.encode(id, s.callActionTool(ctx, p.Name, p.Arguments), nil)
	}
	if sessiontools.IsAgentKey(p.Name) {
		return s.encode(id, s.callActionTool(ctx, sessiontools.LoopMethod(p.Name), p.Arguments), nil)
	}
	if result, ok := s.plugins.callLocalTool(s, ctx, p.Name, p.Arguments); ok {
		return s.encode(id, result, nil)
	}
	if sessiontools.IsNotifyTool(p.Name) {
		return s.encode(id, s.callActionTool(ctx, p.Name, p.Arguments), nil)
	}
	if sessiontools.IsDossier(p.Name) {
		return s.encode(id, s.callDossierTool(ctx, p.Name, p.Arguments), nil)
	}
	return s.dispatchNamedSessionTool(ctx, id, p, route)
}

func (s *mcpServer) dispatchNamedSessionTool(ctx context.Context, id json.RawMessage, p toolCallParams, route addonRoute) ([]byte, bool) {
	switch p.Name {
	case sessiontools.ATStageAttachment, sessiontools.ATUploadAttachment:
		return s.encode(id, s.callATAttachment(ctx, p.Name, p.Arguments), nil)
	case toolDSHAskUser:
		return s.encode(id, s.callDSHAsk(ctx, p.Arguments), nil)
	case sessiontools.List, sessiontools.Get, sessiontools.Content, sessiontools.Pending, sessiontools.Screen,
		sessiontools.CheckAgentReadiness,
		sessiontools.Changes, sessiontools.FileDiff, sessiontools.RunCommand, sessiontools.ListStaged,
		sessiontools.EditStaged, sessiontools.DeleteStaged, sessiontools.SendStagedNow, sessiontools.MergeStaged, sessiontools.UndoStagedMerge, sessiontools.ResumeStaged, sessiontools.OpenDeviceShell,
		sessiontools.Send, sessiontools.SendQueuedNow, sessiontools.Reply, sessiontools.Start, sessiontools.Input, sessiontools.Interrupt, sessiontools.Withdraw,
		sessiontools.Menu, sessiontools.Close, sessiontools.Remove, sessiontools.Resume, sessiontools.Rename,
		sessiontools.SwitchModel, sessiontools.CancelSwitch, sessiontools.RequestPermissionSwitch,
		sessiontools.ListHistory, sessiontools.SearchHistory, sessiontools.ReadConversation, sessiontools.ReadConversationFile, sessiontools.ListConversationUtterances:
		return s.encode(id, s.callActionTool(ctx, p.Name, p.Arguments), nil)
	case sessiontools.ReadReviewImage, sessiontools.GetDecision, sessiontools.ListDecisions, sessiontools.WithdrawDecision, sessiontools.RetryDecision,
		sessiontools.NotifyUser, sessiontools.HandoffTask, sessiontools.EndAction, sessiontools.ListMemberEvents, sessiontools.SetMemberEvents, sessiontools.SetDispatchNotify, sessiontools.ReportStatus,
		sessiontools.ListActionOptions, sessiontools.StartCompanion, sessiontools.RefreshModelOptions,
		sessiontools.GetDispatchPolicy, sessiontools.UpdateDispatchPolicy,
		sessiontools.GrantActionDispatch, sessiontools.RevokeActionGrant, sessiontools.SetActionConcurrency,
		sessiontools.ListAccountDeletionFailures, sessiontools.RedeliverAccountDeletion,
		sessiontools.GetActionDefaults, sessiontools.SetActionDefaults,
		sessiontools.ListActionDevices, sessiontools.PreviewMachineRestart, sessiontools.RestartMachine, sessiontools.GetMachineRestartResult,
		sessiontools.ListCreatorComputers, sessiontools.GetUIPreferences, sessiontools.SetUIPreferences,
		sessiontools.ListRules, sessiontools.WriteRule, sessiontools.UpdateRule, sessiontools.MergeRules, sessiontools.RetireRule, sessiontools.RestoreRule, sessiontools.RecordRuleRecurrence,
		sessiontools.ReleaseList, sessiontools.ReleaseGates, sessiontools.ReleaseRehearse, sessiontools.ReleaseQuote,
		sessiontools.ReleaseRequest, sessiontools.ReleaseStatus, sessiontools.ReleasePause, sessiontools.ReleaseRollbackRequest,
		sessiontools.StartWatch, sessiontools.GetWatch, sessiontools.CancelWatch, sessiontools.ResumeWatch, sessiontools.SetTimer, sessiontools.CancelTimer:
		// 原样转给 relay（守门、限频、审计都在那边），方法名去掉 kite_ 前缀。
		return s.encode(id, s.callActionTool(ctx, sessiontools.LoopMethod(p.Name), p.Arguments), nil)
	case toolListActions:
		return s.encode(id, s.callActionTool(ctx, actionMethodListActions, p.Arguments), nil)
	case toolGetAction:
		return s.encode(id, s.callActionTool(ctx, actionMethodGetAction, p.Arguments), nil)
	case toolListMachines:
		return s.encode(id, s.callListMachines(ctx, p.Arguments), nil)
	case toolRemoteShell:
		return s.encode(id, s.callRemoteShell(ctx, p.Arguments), nil)
	case toolRemoteAgent:
		return s.encode(id, s.callRemoteAgent(ctx, p.Arguments), nil)
	case toolRemotePutFile:
		return s.encode(id, s.callRemotePutFile(ctx, p.Arguments), nil)
	case toolRemoteReadFile:
		return s.encode(id, s.callRemoteReadFile(ctx, p.Arguments), nil)
	case toolRequestAttach:
		return s.encode(id, s.callRequestAttach(ctx, p.Arguments), nil)
	case toolRequestReview:
		return s.encode(id, s.callRequestReview(ctx, p.Arguments), nil)
	case toolActionContext:
		return s.encode(id, s.callActionTool(ctx, actionMethodGetContext, p.Arguments), nil)
	case toolActionWorkReport:
		return s.encode(id, s.callActionTool(ctx, actionMethodGetWorkReport, p.Arguments), nil)
	case toolActionSnapshot:
		return s.encode(id, s.callActionTool(ctx, actionMethodGetResourceSnapshot, p.Arguments), nil)
	case toolActionList:
		return s.encode(id, s.callActionTool(ctx, actionMethodListWorkOrders, p.Arguments), nil)
	case toolActionUpdatePlan:
		return s.encode(id, s.callActionTool(ctx, actionMethodUpdatePlan, p.Arguments), nil)
	case toolActionSpawn:
		return s.encode(id, s.callActionTool(ctx, actionMethodSpawnWorker, p.Arguments), nil)
	case toolActionCancel:
		return s.encode(id, s.callActionTool(ctx, actionMethodCancelWorker, p.Arguments), nil)
	case toolActionReadInbox:
		return s.encode(id, s.callActionTool(ctx, actionMethodReadInbox, p.Arguments), nil)
	case toolActionWaitInbox:
		return s.encode(id, s.callActionTool(ctx, actionMethodWaitInbox, p.Arguments), nil)
	case toolActionAckInbox:
		return s.encode(id, s.callActionTool(ctx, actionMethodAckInbox, p.Arguments), nil)
	case toolActionAcceptReport:
		return s.encode(id, s.callActionTool(ctx, actionMethodAcceptWorkReport, p.Arguments), nil)
	case toolActionRequestUserDecision:
		return s.encode(id, s.callActionTool(ctx, actionMethodRequestUserDecision, p.Arguments), nil)
	case toolActionSubmitReport:
		return s.encode(id, s.callActionTool(ctx, actionMethodSubmitWorkReport, p.Arguments), nil)
	case toolActionRequestDecision:
		return s.encode(id, s.callActionTool(ctx, actionMethodRequestDecision, p.Arguments), nil)
	case toolCheckWorkspace:
		return s.encode(id, s.callActionTool(ctx, memoryMethodCheckWorkspace, p.Arguments), nil)
	case toolCheckHost:
		return s.encode(id, s.callCheckHost(ctx, p.Arguments), nil)
	case sessiontools.ListNotifyChannels, sessiontools.SetNotifySubscription:
		return s.encode(id, s.callActionTool(ctx, p.Name, p.Arguments), nil)
	case toolDiagnoseDaemon:
		return s.encode(id, callDiagnoseDaemon(), nil)
	case toolAskToShow:
		if !s.debugPagesOffered() {
			return s.encode(id, textResult("tunnel.unconfigured", true), nil)
		}
		return s.encode(id, s.callAskToShow(ctx, p.Arguments), nil)
	case toolLookupWorkspace:
		return s.encode(id, s.callActionTool(ctx, memoryMethodLookupWorkspace, p.Arguments), nil)
	case toolListWorkspaces:
		return s.encode(id, s.callActionTool(ctx, memoryMethodListWorkspaces, p.Arguments), nil)
	case toolRememberWorkspace:
		return s.encode(id, s.callActionTool(ctx, memoryMethodRememberWorkspace, p.Arguments), nil)
	case toolMemorySearch:
		return s.encode(id, s.callActionTool(ctx, memoryMethodSearch, p.Arguments), nil)
	case sessiontools.TeamProposeMemory:
		if !s.plugins.localToolOffered(sessiontools.TeamProposeMemory) {
			return s.encode(id, textResult("not_offered", true), nil)
		}
		return s.encode(id, s.callActionTool(ctx, sessiontools.TeamProposeMemory, p.Arguments), nil)
	case toolMemoryWrite:
		return s.encode(id, s.callActionTool(ctx, memoryMethodWrite, p.Arguments), nil)
	case toolMemoryForget:
		return s.encode(id, s.callActionTool(ctx, memoryMethodForget, p.Arguments), nil)
	case toolMemoryUpdate:
		return s.encode(id, s.callActionTool(ctx, memoryMethodUpdate, p.Arguments), nil)
	case toolMemoryOverview:
		return s.encode(id, s.callActionTool(ctx, memoryMethodOverview, p.Arguments), nil)
	case toolArchiveList:
		return s.encode(id, s.callActionTool(ctx, memoryMethodArchiveList, p.Arguments), nil)
	case toolArchiveSearch:
		return s.encode(id, s.callActionTool(ctx, memoryMethodArchiveSearch, p.Arguments), nil)
	case toolArchiveRead:
		return s.encode(id, s.callActionTool(ctx, memoryMethodArchiveRead, p.Arguments), nil)
	case toolArchiveMarkDigested:
		return s.encode(id, s.callActionTool(ctx, memoryMethodArchiveMarkDigested, p.Arguments), nil)
	default:
		if route == addonRouteUnknown {
			return s.encode(id, s.callServiceTool(ctx, p.Name, p.Arguments), nil)
		}
		// 本地工具已先行分派。适用的对话清单按需刷新后，才确认剩余工具名是否未知。
		found, listUnavailable := s.conversationToolForCall(ctx, p.Name)
		if listUnavailable {
			message := agenttext.T(s.agentLocale(ctx), "mcp.conversation.tools_unavailable", nil)
			return s.encode(id, textResult(message, true), nil)
		}
		if found {
			return s.encode(id, s.callActionTool(ctx, p.Name, p.Arguments, true), nil)
		}
		return s.encode(id, textResult(agenttext.T(s.agentLocale(ctx), "mcp.local.unknown_tool", agenttext.P{"tool": p.Name}), true), nil)
	}
}
