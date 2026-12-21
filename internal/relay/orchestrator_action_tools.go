package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/ids"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

const (
	actionMethodStart               = "kite_start_action"
	actionMethodListActions         = ext.ActionMethodListActions
	actionMethodGetAction           = ext.ActionMethodGetAction
	actionMethodIdentity            = "kite_identity"
	actionMethodGetContext          = "kite_get_action_context"
	actionMethodGetResourceSnapshot = "kite_get_resource_snapshot"
	actionMethodListWorkOrders      = "kite_list_work_orders"
	actionMethodGetWorkReport       = "kite_get_work_report"
	actionMethodUpdatePlan          = "kite_update_action_plan"
	actionMethodSpawnWorker         = "kite_spawn_worker"
	actionMethodCancelWorker        = "kite_cancel_worker"
	actionMethodReadInbox           = "kite_read_inbox"
	actionMethodWaitInbox           = "kite_wait_for_inbox"
	actionMethodAckInbox            = "kite_ack_inbox"
	actionMethodAcceptWorkReport    = "kite_accept_work_report"
	actionMethodRequestUserDecision = "kite_request_user_decision"
	actionMethodSubmitWorkReport    = "kite_submit_work_report"
	actionMethodPrepareResultUpload = "kite_prepare_result_upload"
	actionMethodRequestDecision     = "kite_request_decision"
	actionClaimLease                = 90 * time.Second
	maxActionToolResponseBytes      = 4 << 20
)

type actionCaller struct {
	owner   string
	project ActionProject
	session Session
}

type actionIdentity struct {
	owner   string
	project ActionProject
	order   WorkOrder
	session Session
	role    wire.ActionRole
}

func (a *App) actionCallerFor(
	ctx context.Context,
	originMachine, sessionID string,
) (actionCaller, error) {
	owner, owned, err := lookupMachineOwner(a.authn, originMachine)
	if err != nil || !owned || owner == "" {
		return actionCaller{}, errActionSessionIdentity
	}
	session, found := a.sessions.Get(sessionID)
	if !found || !session.Running || session.MachineID != originMachine {
		return actionCaller{}, errActionSessionIdentity
	}
	project, found, err := a.actionRuntime.FindProjectBySession(ctx, owner, sessionID)
	if err != nil || !found ||
		project.OrchestratorSnapshot.MachineID != originMachine ||
		project.OrchestratorSessionID != sessionID {
		return actionCaller{}, errActionSessionIdentity
	}
	if session.ActionRole != wire.ActionRoleOrchestrator ||
		session.ActionProjectID != project.ID ||
		session.ActionWorkOrderID != "" ||
		session.ActionAttempt != 0 {
		return actionCaller{}, errActionSessionIdentity
	}
	return actionCaller{owner: owner, project: project, session: session}, nil
}

func (a *App) actionIdentityFor(
	ctx context.Context,
	originMachine, sessionID string,
) (actionIdentity, error) {
	owner, owned, err := lookupMachineOwner(a.authn, originMachine)
	if err != nil || !owned || owner == "" {
		return actionIdentity{}, errActionSessionIdentity
	}
	// 一次性调用没有会话：调用号走 headless 登记表反查身份。
	if strings.HasPrefix(sessionID, headlessLeadReqPrefix) {
		return a.headlessActionIdentityFor(ctx, owner, originMachine, sessionID)
	}
	session, found := a.sessions.Get(sessionID)
	if !found || !session.Running || session.MachineID != originMachine {
		return actionIdentity{}, errActionSessionIdentity
	}
	switch session.ActionRole {
	case wire.ActionRoleOrchestrator:
		caller, err := a.actionCallerFor(ctx, originMachine, sessionID)
		if err != nil {
			return actionIdentity{}, err
		}
		return actionIdentity{
			owner: caller.owner, project: caller.project, session: caller.session,
			role: wire.ActionRoleOrchestrator,
		}, nil
	case wire.ActionRoleWorker:
		if session.ActionProjectID == "" || session.ActionWorkOrderID == "" ||
			session.ActionAttempt == 0 {
			return actionIdentity{}, errActionSessionIdentity
		}
		order, found, err := a.actionRuntime.FindWorkOrderBySession(ctx, owner, sessionID)
		if err != nil || !found {
			return actionIdentity{}, errActionSessionIdentity
		}
		project, found, err := a.actionRuntime.GetProject(ctx, owner, order.ProjectID)
		if err != nil || !found ||
			project.ID != session.ActionProjectID ||
			order.ID != session.ActionWorkOrderID ||
			order.SessionID != sessionID ||
			order.Attempt != session.ActionAttempt ||
			!a.machineRefIs(owner, order.TargetMachine, originMachine) ||
			order.TargetAgent != session.Agent {
			return actionIdentity{}, errActionSessionIdentity
		}
		switch order.State {
		case WorkOrderRunning, WorkOrderReported, WorkOrderChangesRequested,
			WorkOrderAccepted, WorkOrderNeedsReview, WorkOrderBlocked,
			WorkOrderFailed, WorkOrderCancelled:
		default:
			return actionIdentity{}, errActionSessionIdentity
		}
		return actionIdentity{
			owner: owner, project: project, order: order, session: session,
			role: wire.ActionRoleWorker,
		}, nil
	default:
		return actionIdentity{}, errActionSessionIdentity
	}
}

func (a *App) handleActionToolRequest(originMachine string, frame wire.Frame) {
	var request wire.ActionToolRequest
	if frame.Decode(&request) != nil ||
		request.ReqID == "" || len(request.ReqID) > 160 ||
		request.SessionID == "" || len(request.SessionID) > 64 ||
		request.Method == "" || len(request.Method) > 64 {
		return
	}
	if request.Method == wire.MethodMCPServicesList || request.Method == wire.MethodMCPServicesCall {
		a.handleMCPServiceAction(originMachine, request)
		return
	}
	canonical, err := a.toolRenames.NormalizeCall(request.Method)
	if err != nil {
		code := "unknown_tool"
		var renamed *sessiontools.RenamedToolError
		if errors.As(err, &renamed) {
			code = sessiontools.ErrToolRenamed
			if renamed.Retire != "" {
				a.recordDaemonCompatHit(originMachine, request, "renamed")
				fields := map[string]any{"code": code, "use": renamed.Use, "retryable": false}
				if len(renamed.Hint) != 0 {
					fields["hint"] = renamed.Hint
				}
				detail, _ := json.Marshal(fields)
				a.sendActionToolResponse(originMachine, wire.ActionToolResponse{
					ReqID: request.ReqID, SessionID: request.SessionID, Status: wire.ActionToolStatusError,
					ErrorCode: code, Message: err.Error(), Detail: detail,
				})
				return
			}
		}
		a.finishActionToolRequest(originMachine, request, nil, actionError(code, err.Error()))
		return
	}
	request.Method = canonical
	if use, moved := sessiontools.MovedMCPOp(request.Method, request.Arguments); moved {
		a.recordDaemonCompatHit(originMachine, request, "op_moved")
		err := &sessiontools.MovedMCPOpError{Use: use}
		a.sendActionToolResponse(originMachine, wire.ActionToolResponse{
			ReqID: request.ReqID, SessionID: request.SessionID, Status: wire.ActionToolStatusError,
			ErrorCode: err.Error(), Message: err.Error(), Detail: toolArgumentDetail(err),
		})
		return
	}
	botCtx, cancelBot := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancelBot()
	if caller, recognized, err := a.botToolCaller(botCtx, originMachine, request.SessionID); recognized {
		var result any
		if err == nil {
			result, err = a.callAutomationTool(botCtx, caller, request.Method, request.Arguments)
		}
		a.finishActionToolRequest(originMachine, request, result, err)
		return
	}
	if method := sessiontools.BotToolForMethod(request.Method); method != "" {
		owner, err := a.actionTrackingOwnerFor(originMachine, request.SessionID)
		var result any
		if err == nil {
			s, ok := a.sessions.Get(request.SessionID)
			if method == sessiontools.BotPost || (!sessiontools.BotToolReadOnly(method) && (!ok || !attendedSession(s))) {
				err = errBotToolNotAllowed
			} else {
				result, err = a.callBotService(botCtx, botCaller{owner: owner, subject: "session:" + request.SessionID}, method, request.Arguments)
			}
		}
		a.finishActionToolRequest(originMachine, request, result, err)
		return
	}
	if sessiontools.IsMCPServiceRead(request.Method) || sessiontools.IsMCPServicePreview(request.Method) {
		a.handleMCPManagementAction(originMachine, request)
		return
	}
	if request.Method == wire.MethodConversationToolsList {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		tools, err := a.listConversationTools(ctx, originMachine, request.SessionID)
		a.finishActionToolRequest(originMachine, request, tools, err)
		return
	}
	if a.handleATAttachmentAction(originMachine, request) {
		return
	}
	// spawn_worker may first canonicalize a workspace on the target daemon and
	// then collect bounded quota projections. Keep this above those nested
	// budgets while still guaranteeing a terminal response.
	toolTimeout := 40 * time.Second
	if request.Method == sessiontools.CheckAgentReadiness {
		toolTimeout = readinessToolTimeout()
	}
	if request.Method == "kite_finish_storage_upload" {
		toolTimeout = 10 * time.Minute
	}
	if request.Method == actionMethodWaitInbox {
		toolTimeout = actionInboxWaitMax + 5*time.Second
	}
	if request.Method == sessiontools.GroupWait {
		var input struct {
			TimeoutSec int `json:"timeoutSec"`
		}
		_ = json.Unmarshal(request.Arguments, &input)
		wait := time.Duration(input.TimeoutSec) * time.Second
		if wait <= 0 || wait > sessiontools.WaitEventsRemoteMax {
			wait = sessiontools.WaitEventsRemoteMax
		}
		toolTimeout = wait + 5*time.Second
	}
	if request.Method == sessiontools.MethodGetSecretRequest {
		toolTimeout = secretMCPWaitMax + 10*time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), toolTimeout)
	defer cancel()

	// Authenticate only when the normalizer needs to claim a derived key.
	// Existing per-method guards still authorize execution (including headless
	// identities, which deliberately have no ordinary Session row).
	owner, owned, ownerErr := lookupMachineOwner(a.authn, originMachine)
	authorizeKey := func() error {
		if ownerErr != nil || !owned || owner == "" {
			return errActionSessionIdentity
		}
		if _, err := a.actionTrackingOwnerFor(originMachine, request.SessionID); err == nil {
			return nil
		}
		_, err := a.actionIdentityFor(ctx, originMachine, request.SessionID)
		return err
	}
	ctx = withStartCallerFacts(ctx)
	recordFailure := func(error) {}
	if authorizeKey() == nil {
		recordFailure = a.toolFailureRecorder(ctx, owner, request.SessionID, actionArgumentToolName(request.Method), request.Arguments)
	}
	// 超限要回话（不能静默丢帧让 daemon 干等到超时）：模型拿到的是一个说得清原因的错误。
	if len(request.Arguments) > maxActionToolArgumentBytes(request.Method) {
		recordFailure(errors.New("request_too_large"))
		a.finishActionToolRequest(originMachine, request, nil, actionError("request_too_large", "这次调用的参数太大，超过了单次上限。文本放进 content 不要超过 512 KB；更大的文件用 localPath，或者拆成几个文件。"))
		return
	}
	ctx, normalized, meta, argErr := a.prepareToolArguments(ctx, a.actionArgumentTools(request.SessionID), actionArgumentToolName(request.Method), owner, "session:"+request.SessionID, request.SessionID, request.Arguments, true, authorizeKey)
	finish := func(data any, err error) {
		recordFailure(err)
		note := a.completeToolArguments(ctx, meta)
		a.finishActionToolRequestWithMeta(originMachine, request, data, err, meta, note)
	}
	if request.Method == "kite_confirm_storage_cleanup" {
		finish(nil, storageErr("storage_confirm_requires_user"))
		return
	}
	if argErr != nil {
		finish(nil, argErr)
		return
	}
	request.Arguments = normalized
	ctx = withDerivedToolCall(ctx, meta)
	// The daemon's existing memory proposal tool uses its dedicated memory handler.
	if request.Method != sessiontools.TeamProposeMemory && a.gatedTools[request.Method].Gate == ext.ToolGateMember {
		owner, err := a.conversationCaller(ctx, originMachine, request.SessionID)
		if err != nil {
			finish(nil, err)
			return
		}
		caller := localSessionAgent(owner, request.SessionID)
		if !a.conversationToolOffered(a.toolAccess(ctx, reqOf(caller)), request.Method) {
			finish(nil, actionError("unknown_tool", "unknown_tool"))
			return
		}
		data, err := a.agentToolCall(ctx, caller, request.Method, request.Arguments)
		finish(data, err)
		return
	}
	if tool := a.contributedTools[request.Method]; tool.Conversation && tool.call != nil {
		owner, err := a.actionTrackingOwnerFor(originMachine, request.SessionID)
		if err != nil {
			finish(nil, localToolOwnerOnlyError())
			return
		}
		if s, ok := a.sessions.Get(request.SessionID); !ok || !attendedSession(s) {
			finish(nil, localToolAttendedOnlyError())
			return
		}
		caller := localSessionAgent(owner, request.SessionID)
		req := reqOf(caller)
		if !a.conversationScopeToolOffered(a.toolAccess(ctx, req), request.Method) {
			finish(nil, actionError("unknown_tool", "unknown_tool"))
			return
		}
		data, err := a.runDerivedTool(ctx, owner, request.Method, request.Arguments, meta, func() (any, error) {
			return tool.call(withSessionToolAgent(ctx, caller), sessionToolCall(req, request.Method, request.Arguments, ""))
		})
		finish(data, err)
		return
	}
	if request.Method == sessiontools.CheckAgentReadiness {
		data, err := a.actionCheckReadiness(ctx, originMachine, request.SessionID, request.Arguments)
		finish(data, err)
		return
	}
	if sessiontools.IsRead(request.Method) {
		owner, err := a.actionTrackingOwnerFor(originMachine, request.SessionID)
		if err != nil {
			finish(nil, actionError("session_identity_denied", "只有所有者的普通对话可以查询"))
			return
		}
		data, err := a.sessionToolRead(ctx, owner, request.Method, request.Arguments)
		finish(data, err)
		return
	}
	// 有人在看的会话里的智能体经本地 MCP 起、读、介入会话（经用户确认开放）：与远程智能体凭据同一条路
	// （agentToolCall：同一套预览→确认、守门与审计），身份是「这个会话里的智能体」。领队 / 执行体（行动角色）
	// 与无人值守的一次性调用一律拿不到——那会让无人值守的链路绕过 relay 的派发闸自起会话。
	if sessiontools.IsWrite(request.Method) || sessiontools.IsSSHServerTool(request.Method) || groupMethod(request.Method) != "" {
		owner, err := a.actionTrackingOwnerFor(originMachine, request.SessionID)
		if err != nil {
			finish(nil, actionError("session_identity_denied", "只有所有者的普通对话可以操作对话"))
			return
		}
		if caller, ok := a.sessions.Get(request.SessionID); !ok || !attendedSession(caller) {
			finish(nil, actionError("attended_session_required", "只有有人在看的交互对话里的智能体能操作对话"))
			return
		}
		data, err := a.agentToolCall(ctx, localSessionAgent(owner, request.SessionID), request.Method, request.Arguments)
		finish(data, err)
		return
	}
	// 闭环五件（待决项读 / 列 / 撤回、通知、等事件）：与远程凭据同一条路，身份是「这个会话里的智能体」。
	// 只开给有人在看的交互会话——领队、执行体与无人值守的一次性调用另有行动收件箱与汇报通道。
	// 行动档案的大文件分块（牵线 J3，localPath）：daemon 替有人在看的会话上传，不是工具、不对模型开放。
	if request.Method == sessiontools.MethodPutActionDocChunk {
		owner, err := a.actionTrackingOwnerFor(originMachine, request.SessionID)
		if err != nil {
			finish(nil, localToolOwnerOnlyError())
			return
		}
		if caller, ok := a.sessions.Get(request.SessionID); !ok || !attendedSession(caller) {
			finish(nil, localToolAttendedOnlyError())
			return
		}
		data, err := a.dossierUploadChunk(owner, request.SessionID, request.Arguments)
		finish(data, err)
		return
	}
	// 密钥请求（汇流 KY）：get / list / cancel / list_secrets 原样从会话转来，身份是「这个会话里的智能体」。
	// request_secret 由 daemon 本地处理（要生成一次性密钥对），转到这里的一律答「这台电脑需要更新」。
	if tool := sessiontools.AdminRunToolForMethod(request.Method); tool != "" {
		owner, err := a.actionTrackingOwnerFor(originMachine, request.SessionID)
		caller, ok := a.sessions.Get(request.SessionID)
		if err != nil || !ok || !attendedSession(caller) {
			finish(nil, actionError("scope_denied", agenttext.T(agenttext.ZH, "admin_run.attended_only", nil)))
			return
		}
		data, err := a.agentToolCall(ctx, localSessionAgent(owner, request.SessionID), tool, request.Arguments)
		finish(data, err)
		return
	}
	if tool := sessiontools.AgentInstallToolForMethod(request.Method); tool != "" {
		owner, err := a.actionTrackingOwnerFor(originMachine, request.SessionID)
		if err != nil {
			finish(nil, localToolOwnerOnlyError())
			return
		}
		if caller, ok := a.sessions.Get(request.SessionID); !ok || !attendedSession(caller) {
			finish(nil, localToolAttendedOnlyError())
			return
		}
		data, err := a.runDerivedTool(ctx, owner, tool, request.Arguments, meta, func() (any, error) {
			return a.agentToolCall(ctx, localSessionAgent(owner, request.SessionID), tool, request.Arguments)
		})
		finish(data, err)
		return
	}
	if tool := sessiontools.CustomAgentToolForMethod(request.Method); tool != "" {
		owner, err := a.actionTrackingOwnerFor(originMachine, request.SessionID)
		if err != nil {
			finish(nil, localToolOwnerOnlyError())
			return
		}
		if caller, ok := a.sessions.Get(request.SessionID); !ok || !attendedSession(caller) {
			finish(nil, localToolAttendedOnlyError())
			return
		}
		data, err := a.agentToolCall(ctx, localSessionAgent(owner, request.SessionID), tool, request.Arguments)
		finish(data, err)
		return
	}
	if tool := sessiontools.MachineEnrollToolForMethod(request.Method); tool != "" {
		owner, err := a.actionTrackingOwnerFor(originMachine, request.SessionID)
		if err != nil {
			finish(nil, localToolOwnerOnlyError())
			return
		}
		if caller, ok := a.sessions.Get(request.SessionID); !ok || !attendedSession(caller) {
			finish(nil, localToolAttendedOnlyError())
			return
		}
		// 不经过 runDerivedTool：那个重放日志会把结果（含接入凭证原文）留 7 天，违反 I-E6「凭证只以 sha256 存放」。
		// 幂等由申请登记处自己的 idempotencyKey 窗口负责。
		data, err := a.agentToolCall(ctx, localSessionAgent(owner, request.SessionID), tool, request.Arguments)
		finish(data, err)
		return
	}
	if tool := sessiontools.SecretToolForMethod(request.Method); tool != "" {
		owner, err := a.actionTrackingOwnerFor(originMachine, request.SessionID)
		if err != nil {
			finish(nil, localToolOwnerOnlyError())
			return
		}
		if caller, ok := a.sessions.Get(request.SessionID); !ok || !attendedSession(caller) {
			finish(nil, localToolAttendedOnlyError())
			return
		}
		data, err := a.runDerivedTool(ctx, owner, tool, request.Arguments, meta, func() (any, error) {
			return a.agentToolCall(ctx, localSessionAgent(owner, request.SessionID), tool, request.Arguments)
		})
		finish(data, err)
		return
	}
	if tool := sessiontools.LoopToolForMethod(request.Method); tool != "" {
		owner, err := a.actionTrackingOwnerFor(originMachine, request.SessionID)
		if err != nil {
			finish(nil, localToolOwnerOnlyError())
			return
		}
		if caller, ok := a.sessions.Get(request.SessionID); !ok || !attendedSession(caller) {
			finish(nil, localToolAttendedOnlyError())
			return
		}
		data, err := a.runDerivedTool(ctx, owner, tool, request.Arguments, meta, func() (any, error) {
			return a.agentToolCall(ctx, localSessionAgent(owner, request.SessionID), tool, request.Arguments)
		})
		finish(data, err)
		return
	}
	// 旧版 daemon 的会话里还列着 kite_start_action：明确回码，不当成未知方法。
	if request.Method == actionMethodStart {
		finish(nil,
			actionError(errManagedActionUnavailable, "云鸢不再提供托管会话，请改用陪同会话"))
		return
	}
	if request.Method == actionMethodListActions || request.Method == actionMethodGetAction {
		owner, ownerErr := a.actionTrackingOwnerFor(originMachine, request.SessionID)
		if ownerErr != nil {
			finish(nil,
				actionError("action_identity_denied", "只有机器所有者的普通运行对话可以查询会话"))
			return
		}
		data, trackingErr := a.handleActionTrackingTool(
			ctx, owner, request.Method, request.Arguments,
		)
		finish(data, trackingErr)
		return
	}
	// 一次性领队没有 Session 行，身份在 relay 自己登记的 headless 调用表中。
	// 它查询资源时只得到 effectiveActionScope；完整机群、排除目标与拒绝原因都不跨进模型。
	if request.Method == actionMethodGetResourceSnapshot {
		if call, ok := a.headlessLeadReqs.activeCall(request.SessionID); ok &&
			call.Kind == HeadlessKindLead && call.ProjectID != "" {
			owner, owned, ownerErr := lookupMachineOwner(a.authn, originMachine)
			if ownerErr != nil || !owned || owner != call.Owner || call.MachineID != originMachine {
				finish(nil,
					actionError("action_identity_denied", "当前调用没有匹配的会话身份"))
				return
			}
			project, found, projectErr := a.actionRuntime.GetProject(ctx, owner, call.ProjectID)
			if projectErr != nil || !found {
				finish(nil,
					actionError("not_found", "会话不存在"))
				return
			}
			snapshot, snapshotErr := a.buildActionResourceSnapshot(ctx, owner, project)
			if snapshotErr == nil {
				snapshot = effectiveActionScope(snapshot)
			}
			finish(snapshot, snapshotErr)
			return
		}
	}
	// 记忆与工作区的六个工具：**不按角色分权**，只认「这个会话属于哪个账号」。
	// 领队、执行体、用户自己开的会话拿到的是同一套——同一个工具在不同会话里行为不同，
	// 既难解释也难调试。写入的风险改用可追溯 + 可撤销兜底。
	// 分流放在行动身份解析**之前**：记忆跟行动没关系，要求一个行动身份会把
	// 「用户自己开一个会话让它整理记忆」这条路直接堵死。
	if isMemoryToolMethod(request.Method) {
		owner, ownerErr := a.memoryToolOwnerFor(originMachine, request.SessionID)
		if ownerErr != nil {
			a.sendActionToolResponse(originMachine, wire.ActionToolResponse{
				ReqID: request.ReqID, SessionID: request.SessionID,
				Status: wire.ActionToolStatusDenied, ErrorCode: "action_identity_denied",
				Message: "当前对话没有匹配的账号身份",
			})
			return
		}
		data, memErr := a.handleMemoryToolRequest(
			ctx, owner, request.SessionID, request.Method, request.Arguments)
		finish(data, memErr)
		return
	}
	if request.Method == actionMethodIdentity {
		if _, err := a.actionTrackingOwnerFor(originMachine, request.SessionID); err == nil {
			if caller, ok := a.sessions.Get(request.SessionID); ok && caller.ActionRole == "" {
				finish(map[string]any{
					"role":              "",
					"canRestartMachine": caller.TUI && caller.Kind != wire.SessionKindShell,
					"canInstallAgents":  attendedSession(caller),
					"canEnrollMachines": attendedSession(caller),
					// 语言跟对话走：daemon 据此决定 initialize 说明里加不加语言声明。
					"agentLocale": string(agenttext.Normalize(caller.AgentLocale)),
				}, nil)
				return
			}
		}
	}
	identity, err := a.actionIdentityFor(ctx, originMachine, request.SessionID)
	if err != nil {
		a.sendActionToolResponse(originMachine, wire.ActionToolResponse{
			ReqID: request.ReqID, SessionID: request.SessionID,
			Status: wire.ActionToolStatusDenied, ErrorCode: "action_identity_denied",
			Message: "当前对话没有匹配的权威会话身份",
		})
		return
	}

	var data any
	switch request.Method {
	case actionMethodIdentity:
		data = map[string]any{
			"projectId": identity.project.ID, "role": identity.role,
			"projectRevision": identity.project.Revision,
			// 语言跟对话走：行动对话与非行动对话两个分支都带。
			"agentLocale": string(a.agentLocaleOf(request.SessionID)),
		}
		if identity.role == wire.ActionRoleWorker {
			data.(map[string]any)["workOrderId"] = identity.order.ID
			data.(map[string]any)["workOrderRevision"] = identity.order.Revision
			data.(map[string]any)["attempt"] = identity.order.Attempt
			data.(map[string]any)["state"] = identity.order.State
			data.(map[string]any)["resultSchema"] = identity.order.ResultSchema
			if report, found, reportErr := a.actionRuntime.GetLatestWorkReport(
				ctx, identity.owner, identity.order.ID, identity.order.Attempt,
			); reportErr != nil {
				err = reportErr
			} else if found {
				data.(map[string]any)["reportRevision"] = report.Revision
			}
		}
	case actionMethodGetContext:
		if identity.role != wire.ActionRoleOrchestrator {
			err = errActionSessionIdentity
			break
		}
		methodology, methodologyErr := a.resolveProjectMethodology(identity.project)
		if methodologyErr != nil {
			err = methodologyActionError(methodologyErr)
			break
		}
		data = map[string]any{
			"projectId": identity.project.ID, "title": identity.project.Title,
			"objective": identity.project.Objective, "contextRefs": identity.project.ContextRefs,
			"contractRef":                 identity.project.ContractRef,
			"orchestratorProfileSnapshot": identity.project.OrchestratorSnapshot,
			"limitsSnapshot":              identity.project.LimitsSnapshot, "state": identity.project.State,
			"methodologyPack": methodology, "revision": identity.project.Revision,
		}
	case actionMethodGetResourceSnapshot:
		if identity.role != wire.ActionRoleOrchestrator {
			err = errActionSessionIdentity
			break
		}
		var snapshot ActionResourceSnapshot
		snapshot, err = a.buildActionResourceSnapshot(ctx, identity.owner, identity.project)
		if err == nil {
			data = effectiveActionScope(snapshot)
		}
	case actionMethodListWorkOrders:
		if identity.role != wire.ActionRoleOrchestrator {
			err = errActionSessionIdentity
			break
		}
		data, err = a.actionRuntime.ListWorkOrders(
			ctx, identity.owner, identity.project.ID, 1000,
		)
	case actionMethodGetWorkReport:
		// 领队与执行体都能取：执行体读上游的完整报告，领队读被摘录过的那份。
		data, err = a.actionToolGetWorkReport(ctx, identity, request.Arguments)
	// 领队的派发工具面**整批退役**。
	//
	// direct / route 压根不起领队；managed 里由 harness 自己派发——这正是本版的核心，
	// 把调度权从模型手里收回来。**不保留兼容路径**：留着只会诱导后续调整又滑回
	// 「模型自己派活」。
	//
	// 存量行动（升级前起的、仍挂着一把领队 PTY）撞到这里会收到一条能读懂的拒绝，
	// 而不是静默不响应——一场看着还在跑、其实谁也推不动的行动最难被发现。
	case actionMethodUpdatePlan, actionMethodSpawnWorker, actionMethodCancelWorker,
		actionMethodWaitInbox, actionMethodAckInbox, actionMethodAcceptWorkReport:
		err = errLeadDispatchToolsRetired()
	case actionMethodReadInbox:
		data, err = a.readActionInbox(ctx, identity, request.Arguments)
	case actionMethodRequestUserDecision:
		data, err = a.requestActionDecision(ctx, identity, request.Arguments, true)
	case actionMethodSubmitWorkReport:
		data, err = a.submitActionWorkReport(ctx, identity, request.Arguments)
	case actionMethodPrepareResultUpload:
		data, err = a.prepareActionResultUpload(ctx, identity, request.Arguments)
	case actionMethodRequestDecision:
		data, err = a.requestActionDecision(ctx, identity, request.Arguments, false)
	default:
		err = fmt.Errorf("unknown action method")
	}
	if err != nil {
		a.sendActionToolResponse(originMachine, wire.ActionToolResponse{
			ReqID: request.ReqID, SessionID: request.SessionID,
			Status: wire.ActionToolStatusError, ErrorCode: actionToolErrorCode(err),
			Message: err.Error(),
		})
		return
	}
	raw, err := json.Marshal(data)
	if err != nil {
		a.sendActionToolResponse(originMachine, wire.ActionToolResponse{
			ReqID: request.ReqID, SessionID: request.SessionID,
			Status: wire.ActionToolStatusError, ErrorCode: "encode_failed",
			Message: "会话工具响应编码失败",
		})
		return
	}
	if len(raw) > maxActionToolResponseBytes {
		a.sendActionToolResponse(originMachine, wire.ActionToolResponse{
			ReqID: request.ReqID, SessionID: request.SessionID,
			Status: wire.ActionToolStatusError, ErrorCode: "response_too_large",
			Message: "会话工具响应超过 4MB，请缩小项目或策略范围",
		})
		return
	}
	a.sendActionToolResponse(originMachine, wire.ActionToolResponse{
		ReqID: request.ReqID, SessionID: request.SessionID,
		Status: wire.ActionToolStatusOK, Data: raw,
	})
}

type prepareActionResultUploadArgs struct {
	WorkOrderID string `json:"work_order_id"`
	Schema      string `json:"schema"`
	SHA256      string `json:"sha256"`
	SizeBytes   int64  `json:"size_bytes"`
}

func (a *App) prepareActionResultUpload(
	ctx context.Context,
	identity actionIdentity,
	raw json.RawMessage,
) (any, error) {
	if identity.role != wire.ActionRoleWorker {
		return nil, errActionSessionIdentity
	}
	var args prepareActionResultUploadArgs
	if decodeActionArguments(raw, &args) != nil || args.WorkOrderID != identity.order.ID ||
		args.Schema != identity.order.ResultSchema || !identity.order.ResultDeclared {
		return nil, actionError("invalid_arguments", "结构化结果上传声明与当前 WorkOrder 不匹配")
	}
	ref, err := a.structuredResultRefForSubmission(identity, args.Schema, actionResultSubmissionRef{
		SHA256: args.SHA256, SizeBytes: args.SizeBytes,
	})
	if err != nil {
		return nil, err
	}
	if a.archiveStore == nil || a.archiveStore.Backend() == "noop" {
		return nil, actionError("result_store_unavailable", "结构化结果对象存储不可用")
	}
	if a.hasTeamPolicy() {
		return map[string]any{"putUrl": ""}, nil // Daemon uploads to /v1/action-results.
	}
	putURL, err := a.archiveStore.SignPut(
		ctx, strings.TrimPrefix(ref.StorageRef, "archive://"), wire.ActionResultContentType, false,
	)
	if err != nil {
		return nil, actionError("result_store_unavailable", "无法生成结构化结果上传坐标")
	}
	return map[string]any{"putUrl": putURL}, nil
}

func (a *App) finishActionToolRequest(
	machineID string,
	request wire.ActionToolRequest,
	data any,
	err error,
) {
	a.finishActionToolRequestWithMeta(machineID, request, data, err, nil)
}
func (a *App) finishActionToolRequestWithMeta(machineID string, request wire.ActionToolRequest, data any, err error, meta map[string]any, notes ...string) {
	note := ""
	if len(notes) > 0 {
		note = notes[0]
	}
	var rawMeta json.RawMessage
	if len(meta) > 0 {
		rawMeta, _ = json.Marshal(meta)
	}
	if err != nil {
		a.sendActionToolResponse(machineID, wire.ActionToolResponse{
			ReqID: request.ReqID, SessionID: request.SessionID,
			Status: wire.ActionToolStatusError, ErrorCode: actionToolErrorCode(err), Message: mcpErrorText(err) + replayNoteSuffix(note), Detail: actionToolErrorDetail(err), Meta: rawMeta,
		})
		return
	}
	raw, marshalErr := json.Marshal(data)
	if marshalErr != nil {
		a.sendActionToolResponse(machineID, wire.ActionToolResponse{
			ReqID: request.ReqID, SessionID: request.SessionID,
			Status: wire.ActionToolStatusError, ErrorCode: "encode_failed", Message: "会话工具响应编码失败",
		})
		return
	}
	a.sendActionToolResponse(machineID, wire.ActionToolResponse{
		ReqID: request.ReqID, SessionID: request.SessionID,
		Status: wire.ActionToolStatusOK, Data: raw, Message: note, Meta: rawMeta,
	})
}

func maxActionToolArgumentBytes(method string) int {
	if method == sessiontools.Send || method == sessiontools.Input || method == sessiontools.Resume || method == sessiontools.Start {
		// 16000 Unicode characters can exceed 64 KiB when JSON uses escaped text.
		return 400 << 10
	}

	if method == actionMethodSubmitWorkReport {
		return maxSubmitWorkReportArgumentBytes
	}
	// 行动档案工具（牵线 J3）：content ≤ 512 KB 加信封；大文件的分块（内部方法）每块 base64 后约 256 KB。
	if sessiontools.DossierToolForMethod(method) != "" {
		return dossierArgMaxBytes
	}
	if method == sessiontools.MethodPutActionDocChunk {
		return 300 << 10
	}
	return 64 << 10
}

func decodeActionArguments(raw json.RawMessage, dst any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	return requireActionJSONEOF(decoder)
}

func requireActionJSONEOF(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("multiple JSON values")
		}
		return err
	}
	return nil
}

func (a *App) sendActionToolResponse(machineID string, response wire.ActionToolResponse) {
	if frame, err := wire.NewFrame(wire.TypeActionToolResponse, response); err == nil {
		a.hub.SendToDaemon(machineID, frame)
	}
}

func actionToolErrorDetail(err error) json.RawMessage {
	var replay journalToolError
	if errors.As(err, &replay) && len(replay.detail) != 0 {
		return replay.detail
	}
	detail := toolArgumentDetail(err)
	var plugin pluginToolError
	if !errors.As(err, &plugin) {
		return detail
	}
	fields := map[string]json.RawMessage{}
	if len(detail) != 0 && (json.Unmarshal(detail, &fields) != nil || fields == nil) {
		return detail
	}
	if _, exists := fields["error"]; !exists {
		fields["error"], _ = json.Marshal(actionToolErrorCode(err))
	}
	structured, _ := json.Marshal(fields)
	return structured
}

func actionToolErrorCode(err error) string {
	var hinted *ext.HintedError
	if errors.As(err, &hinted) && hinted.Code != "" {
		return hinted.Code
	}
	var replay journalToolError
	if errors.As(err, &replay) && isToolBusinessCode(replay.code) {
		return replay.code
	}
	var automationErr botError
	if errors.As(err, &automationErr) {
		return automationErr.Error()
	}
	var storageFailure *storageFileError
	if errors.As(err, &storageFailure) {
		return storageFailure.Code
	}
	var objects *dossierConflictError
	if errors.As(err, &objects) {
		return "conflict"
	}
	if errors.Is(err, errInvalidArguments) {
		return "invalid_arguments"
	}
	if len(toolArgumentDetail(err)) > 0 {
		return err.Error()
	}
	var dispatchErr actionDispatchError
	if errors.As(err, &dispatchErr) {
		return dispatchErr.code
	}
	var memErr *memoryError
	if errors.As(err, &memErr) {
		return memErr.code
	}
	switch {
	case errors.Is(err, errActionRuntimeNoLead):
		return actionMessageNoLeadCode
	case errors.Is(err, errActionRuntimeConflict):
		return "conflict"
	case errors.Is(err, errActionRuntimeNotFound):
		return "not_found"
	case errors.Is(err, errActionRuntimeInvalid):
		return "invalid"
	default:
		return "action_failed"
	}
}

type actionDispatchError struct {
	code    string
	message string
}

func (e actionDispatchError) Error() string { return e.message }

func actionError(code, message string) error {
	return actionDispatchError{code: code, message: message}
}

func actionTargetDispatchError(target ActionResourceTargetSnapshot) error {
	reason := target.Reason
	if reason == "" && target.Blocker != nil {
		reason = target.Blocker.Code
	}
	if reason == "" {
		reason = ActionDispatchConcurrency
	}
	if target.Blocker == nil {
		return actionError("dispatch_"+reason, "调度硬门拒绝："+reason)
	}
	blocker := target.Blocker
	return actionError(
		"dispatch_"+reason,
		fmt.Sprintf(
			"调度硬门拒绝：%s（%s used=%d reserved=%d limit=%d remaining=%d）",
			blocker.Code, blocker.Scope, blocker.Used, blocker.Reserved,
			blocker.Limit, blocker.Remaining,
		),
	)
}

func actionResourceKey(kind string, parts ...string) string {
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return kind + ":" + base64.RawURLEncoding.EncodeToString(digest[:])
}

// actionStartCooldownArmedBy 判断一条会话是否参与「这台机器上这个智能体」的启动冷却计时。
//
// 只有执行会话算数，与执行名额同一个口径。用户在领队设置里配的是**执行智能体的调度策略**——
// 那一格挨着并发额与配额门槛，说的是「云鸢自己派出去的活别扎堆」。按该智能体的任何一次启动
// 计时（含用户自己开的终端、领队自己的会话）就会变成：人开一个终端，工单在冷却期内一律派不出去，
// 而界面上名额明明还空着，用户完全看不出为什么。
func actionStartCooldownArmedBy(session Session) bool {
	return session.Running && session.ActionRole == wire.ActionRoleWorker
}

func actionAgentSlotKey(owner, machineID, agent string) string {
	return actionResourceKey("agent-slot", owner, machineID, agent)
}

// errLeadDispatchToolsRetired 是撞到已退役工具时的那条拒绝。
//
// 它必须**说清接下来怎么办**：存量行动（升级前起的、仍挂着一把领队 PTY）撞到这里时，
// 一句「未知方法」只会让那场行动看着还在跑、其实谁也推不动。
func errLeadDispatchToolsRetired() error {
	return actionError(
		"lead_dispatch_tools_retired",
		agenttext.T(agenttext.ZH, "d1.legacy.dispatch_retired", nil),
	)
}

func (a *App) buildActionResourceSnapshot(
	ctx context.Context,
	owner string,
	project ActionProject,
) (ActionResourceSnapshot, error) {
	return a.buildActionResourceSnapshotIn(ctx, owner, project, actionQuotaReadOnly, actionLeadOwnHand{})
}

// buildActionResourceSnapshotForDispatch 是**消耗**入口：真要派活了，脏的或过了刷新节奏的
// 额度先刷新一次再求值。
func (a *App) buildActionResourceSnapshotForDispatch(
	ctx context.Context,
	owner string,
	project ActionProject,
) (ActionResourceSnapshot, error) {
	return a.buildActionResourceSnapshotIn(ctx, owner, project, actionQuotaEnsureFresh, actionLeadOwnHand{})
}

// actionLeadOwnHand 指名这一次求值里「由领队亲自动手」的那一档。
//
// 零值 = 这次派发与领队亲自做无关，全部目标按普通执行目标求值。
type actionLeadOwnHand struct {
	MachineID string
	Agent     string
}

func (l actionLeadOwnHand) matches(machineID, agent string) bool {
	if strings.TrimSpace(l.MachineID) == "" || strings.TrimSpace(l.Agent) == "" {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(machineID), strings.TrimSpace(l.MachineID)) &&
		strings.EqualFold(strings.TrimSpace(agent), strings.TrimSpace(l.Agent))
}

// fillTargetModelLabels 给候选目标贴上默认与可换模型的显示名，领队提示词在原值后面附上它。
func (a *App) fillTargetModelLabels(ctx context.Context, targets []ActionResourceTargetSnapshot) {
	for i := range targets {
		t := &targets[i]
		models := append(append([]string(nil), t.AvailableModels...), t.Model)
		t.ModelLabels = labelsForModelCatalog(t.Agent, models, "", a.modelLabelsOn(ctx, t.MachineID, t.Agent))
	}
}

func (a *App) buildActionResourceSnapshotIn(
	ctx context.Context,
	owner string,
	project ActionProject,
	mode actionQuotaMode,
	lead actionLeadOwnHand,
) (ActionResourceSnapshot, error) {
	policy := defaultOrchestratorDispatchPolicy()
	return a.buildActionResourceSnapshotInWithProfile(ctx, owner, project, policy, mode, true, lead)
}

// honorReservations 决定这一次求值要不要把**别的行动**预留的名额算作已占用。
//
// 🔴 只有行动语境才算。用户从控制台直接派一个执行智能体，属于他此刻的显式意图，
// 不该被一场后台行动的预留挡在门外——那会让用户看着还剩的额度却派不出去。
// 「行动优先拿名额」争的是行动之间不互相饿死，不是把用户自己挡住（拍板事项 4 的软占）。
// fillAgentRunOptions 把参数矩阵缓存贴到候选目标上。
//
// 🔴 只贴**真的问到过**的那一份：unsupported / unavailable / 空清单一律不贴——
// 那三种说的是「这一家列不出可选项」，此时用户是在设置里按 CLI 的写法手填的，
// 给领队一份空清单只会让它以为无从选起。缓存不可用、读失败一样静默跳过：
// 这一段没有不影响派发，编一段出来才会出事。
func (a *App) fillAgentRunOptions(ctx context.Context, targets []ActionResourceTargetSnapshot) {
	defer a.fillTargetModelLabels(ctx, targets) // 先登记、后执行：等清单都贴完再按最终的模型取显示名
	defer a.applyReadinessResourceTargets(targets)
	if a.agentOptions == nil || len(targets) == 0 {
		return
	}
	machineIDs := make([]string, 0, len(targets))
	for _, target := range targets {
		machineIDs = append(machineIDs, target.MachineID)
	}
	cached, err := a.agentOptions.ListAgentRunOptions(ctx, machineIDs)
	if err != nil || len(cached) == 0 {
		return
	}
	for i := range targets {
		snapshot, found := cached[agentRunOptionsKey(targets[i].MachineID, targets[i].Agent)]
		if !found || !snapshot.usable() {
			continue
		}
		targets[i].AvailableModels = snapshot.Models
		targets[i].AvailableEfforts = snapshot.Efforts
	}
}

func (a *App) buildActionResourceSnapshotInWithProfile(
	ctx context.Context,
	owner string,
	project ActionProject,
	policy OrchestratorDispatchPolicy,
	mode actionQuotaMode,
	honorReservations bool,
	lead actionLeadOwnHand,
) (ActionResourceSnapshot, error) {
	fleet := a.buildFleetSnapshotFor(owner)
	claims, err := a.actionRuntime.ListActiveClaims(ctx, owner, time.Now().UTC())
	if err != nil {
		return ActionResourceSnapshot{}, err
	}
	limit, limitCode, denied := a.gateProvider().Concurrency(ctx, owner, ext.GateDispatchCommit)
	if denied != nil {
		return ActionResourceSnapshot{}, errors.New(denied.Code)
	}
	now := time.Now().UTC()

	machines := make(map[string]Machine, len(fleet.Machines))
	for _, machine := range fleet.Machines {
		machines[machine.ID] = machine
	}
	// 🔴 执行名额只被执行智能体占用。
	//
	// 此前这里对 fleet 里每一条在跑会话无条件累加：用户自己开着一个终端、或领队自己的会话，
	// 就把该机该智能体的名额吃光，工单静默停在排队里永不开工（用户表现为「并发设了 3 只跑 1」
	// 「claude 派不出去」）。机器维度、机器×智能体维度、账号维度一律只数执行智能体；
	// 其余在跑会话单独计数，如实上报给界面——它们照常烧账号并发，只是不参与名额仲裁。
	runningByTarget := make(map[string]int)
	runningByMachine := make(map[string]int)
	runningByProject := make(map[string]int)
	otherRunningByTarget := make(map[string]int)
	otherRunningTotal := 0
	liveWorkers := make(map[string]Session)
	lastStartByTarget := make(map[string]time.Time)
	for _, session := range fleet.Sessions {
		if !session.Running {
			continue
		}
		targetKey := session.MachineID + "\x00" + session.Agent
		if actionStartCooldownArmedBy(session) &&
			session.StartedAt.After(lastStartByTarget[targetKey]) {
			lastStartByTarget[targetKey] = session.StartedAt
		}
		if session.ActionRole != wire.ActionRoleWorker {
			otherRunningByTarget[targetKey]++
			otherRunningTotal++
			continue
		}
		runningByTarget[targetKey]++
		runningByMachine[session.MachineID]++
		if session.ActionProjectID != "" &&
			session.ActionWorkOrderID != "" &&
			session.ActionAttempt > 0 {
			runningByProject[session.ActionProjectID]++
			liveWorkers[actionWorkerAttemptKey(
				session.ActionWorkOrderID, session.ActionAttempt,
			)] = session
		}
	}
	reservedByKey := make(map[string]int)
	reservedByProject := make(map[string]int)
	liveClaimedMachine := make(map[string]int)
	liveClaimedTarget := make(map[string]int)
	liveClaimedAccount := 0
	liveClaimedProject := 0
	exclusive := make([]ActionExclusiveResourceSnapshot, 0)
	for _, claim := range claims {
		if session, live := liveWorkers[actionWorkerAttemptKey(claim.WorkOrderID, claim.Attempt)]; live {
			targetKey := session.MachineID + "\x00" + session.Agent
			liveClaimedAccount++
			liveClaimedMachine[session.MachineID]++
			liveClaimedTarget[targetKey]++
			if claim.ProjectID == project.ID {
				liveClaimedProject++
			}
			for _, demand := range claim.Demands {
				if demand.Mode == ResourceExclusive {
					exclusive = append(exclusive, ActionExclusiveResourceSnapshot{
						Key: demand.Key, ProjectID: claim.ProjectID, WorkOrderID: claim.WorkOrderID,
						Attempt: claim.Attempt, LeaseUntil: claim.LeaseUntil,
					})
				}
			}
			continue
		}
		reservedByProject[claim.ProjectID]++
		for _, demand := range claim.Demands {
			reservedByKey[demand.Key] += demand.Units
			if demand.Mode == ResourceExclusive {
				exclusive = append(exclusive, ActionExclusiveResourceSnapshot{
					Key: demand.Key, ProjectID: claim.ProjectID, WorkOrderID: claim.WorkOrderID,
					Attempt: claim.Attempt, LeaseUntil: claim.LeaseUntil,
				})
			}
		}
	}

	// ── 行动级并发预留───────────────────────────────────
	//
	// 别的行动预留的名额，在这里算作已被占用——它们启动时就一次性要走了，本行动求可用量时
	// 必须看得见，否则两场行动会同时以为自己有名额。
	//
	// 🔴 **本行动自己的预留不计入**：那是给自己用的额度，从里面划扣才是「预留」的意思；
	// 把它也算成占用等于自己把自己挡在门外。
	reservedSlots := 0
	if reservations, reservationErr := a.actionRuntime.ListActiveSlotReservations(ctx, owner, now); honorReservations && reservationErr == nil {
		for _, reservation := range reservations {
			// 已经起来的执行智能体自己持有认领，若预留还按全额算，同一个名额会被数两次。
			consumed := runningByProject[reservation.ProjectID] + reservedByProject[reservation.ProjectID]
			remaining := effectiveReservedSlots(reservation, consumed)
			if remaining <= 0 {
				continue
			}
			if reservation.ProjectID == project.ID {
				reservedSlots = remaining
				continue
			}
			for _, demand := range reservation.Demands {
				reservedByKey[demand.Key] += remaining
			}
			reservedByProject[reservation.ProjectID] += remaining
		}
	}

	targets := make([]ActionResourceTargetSnapshot, 0, len(policy.AgentRules))
	for _, rule := range policy.AgentRules {
		machine := machines[rule.MachineID]
		// 设备用途：任一用途设了「不派活」的电脑不是派活对象，不进候选；派发入口另有同口径的硬拦。
		if _, known := machines[rule.MachineID]; known && !machine.Dispatchable {
			continue
		}
		target := ActionResourceTargetSnapshot{
			MachineID: rule.MachineID, Agent: rule.Agent, Online: machine.Online,
			QuotaStatus: ActionQuotaUnavailable, QuotaScopeConfidence: "low",
			Priority:     rule.Routing.Priority,
			SuitedFor:    append([]string(nil), rule.Routing.SuitedFor...),
			AvoidFor:     append([]string(nil), rule.Routing.AvoidFor...),
			RoutingNotes: rule.Routing.Notes,
			// 用户在设置里为这台机器上这一家选好的模型与思考深度：
			// 节点没写时派发按它取值。
			Model:  rule.Model,
			Effort: rule.Effort,
		}
		for _, agent := range machine.Agents {
			if agent.Name == rule.Agent {
				target.Installed = agent.Installed
				target.ReportChannel = agent.ReportChannel
				target.caps = agent.Caps
				target.DSHACP = a.machineDeclaresDSHACP(rule.MachineID)
				target.Vendor = wire.VendorOf(agent.Vendor)
				if target.Vendor == "" {
					target.Vendor = wire.VendorOf(agent.Name)
				}
				break
			}
		}
		if !a.hub.DaemonSupportsAgentQuota(rule.MachineID) {
			target.QuotaStatus = ActionQuotaUnsupported
		}
		key := rule.MachineID + "\x00" + rule.Agent
		target.Running = runningByTarget[key]
		target.OtherRunning = otherRunningByTarget[key]
		target.Reserved = reservedByKey[actionAgentSlotKey(owner, rule.MachineID, rule.Agent)]
		targets = append(targets, target)
	}
	// agent 参数矩阵：领队要知道这一步落到那台机器上还能换成什么。
	// 一次批量读，读不到的目标就没有这一段——它不影响派发，只影响领队看得见多少。
	a.fillAgentRunOptions(ctx, targets)
	// 🔴 只读模式下这里**一个往返都不发**：读缓存、如实标注数据截至何时，立即返回。
	// 用户宁愿看到两分钟前的额度，也不愿意为一个数字等 22 秒。
	if mode == actionQuotaReadOnly {
		for i := range targets {
			targets[i] = a.lookupActionQuota(
				owner, targets[i],
				actionQuotaStaleAfter(
					policy, targets[i].MachineID, targets[i].Agent,
				),
			)
		}
	} else {
		var quotaWG sync.WaitGroup
		for i := range targets {
			quotaWG.Add(1)
			go func(index int) {
				defer quotaWG.Done()
				targets[index] = a.queryActionQuotaWithRefresh(
					ctx, owner, project.OrchestratorSessionID, targets[index],
					actionQuotaStaleAfter(
						policy,
						targets[index].MachineID,
						targets[index].Agent,
					),
					actionQuotaRefreshAfter(
						policy,
						targets[index].MachineID,
						targets[index].Agent,
					),
				)
			}(i)
		}
		quotaWG.Wait()
	}
	accountByTarget := make(map[string]string, len(targets))
	runningByDetectedAccount := make(map[string]int)
	for i := range targets {
		target := &targets[i]
		if target.AccountID == "" {
			continue
		}
		if rule, found := orchestratorAccountRule(policy, target.AccountID); found {
			target.AccountLimit = rule.MaxParallelWorkers
		}
		key := target.MachineID + "\x00" + target.Agent
		accountByTarget[key] = target.AccountID
		runningByDetectedAccount[target.AccountID] += target.Running
	}
	liveClaimedDetectedAccount := make(map[string]int)
	for _, session := range liveWorkers {
		accountID := accountByTarget[session.MachineID+"\x00"+session.Agent]
		if accountID != "" {
			liveClaimedDetectedAccount[accountID]++
		}
	}
	for i := range targets {
		target := &targets[i]
		key := target.MachineID + "\x00" + target.Agent
		facts := OrchestratorDispatchFacts{
			Now: now, AccountLimitCode: limitCode, AccountLimit: accountLimitForDispatch(limit),
			AccountUnlimited:        concurrentIsUnlimited(limit),
			ProjectLimit:            project.LimitsSnapshot.MaxParallelWorkers,
			AccountRunning:          fleet.Running,
			AccountReserved:         reservedByKey[actionResourceKey("account-slot", owner)],
			ProjectRunning:          runningByProject[project.ID],
			ProjectReserved:         reservedByProject[project.ID],
			MachineRunning:          runningByMachine[target.MachineID],
			MachineReserved:         reservedByKey[actionResourceKey("machine-slot", owner, target.MachineID)],
			AgentRunning:            target.Running,
			AgentReserved:           target.Reserved,
			DetectedAccountRunning:  runningByDetectedAccount[target.AccountID],
			DetectedAccountReserved: reservedByKey[actionResourceKey("detected-account-slot", owner, target.AccountID)],
			LastAgentStartAt:        lastStartByTarget[key],
			LeadOwnHand:             lead.matches(target.MachineID, target.Agent),
			Target:                  *target,
		}
		decision := evaluateOrchestratorDispatch(facts)
		target.EffectiveLimit = decision.EffectiveLimit
		target.Available = decision.Available
		target.Capacities = decision.Capacities
		target.Blocker = decision.Blocker
		if !decision.Allowed {
			target.Reason = decision.Reason
		}
	}
	return ActionResourceSnapshot{
		ProjectID: project.ID, ProfileRevision: 0,
		AccountConcurrent: accountLimitForDispatch(limit),
		accountLimitCode:  accountCode(limitCode),
		ProjectConcurrent: project.LimitsSnapshot.MaxParallelWorkers,
		// AccountRunning 是**账号并发额**：这个数限制「同时能跑几个会话」，
		// 用户自己开的终端照样算数，这一条不随执行名额口径收窄。
		AccountRunning:  fleet.Running,
		AccountReserved: reservedByKey[actionResourceKey("account-slot", owner)],
		OtherRunning:    otherRunningTotal,
		ProjectRunning:  runningByProject[project.ID],
		ProjectReserved: reservedByProject[project.ID],
		ReservedSlots:   reservedSlots,
		CapturedAt:      now, Targets: targets, ExclusiveResources: exclusive,
		RoutingRules: append(
			[]OrchestratorRoutingRule(nil),
			policy.RoutingRules...,
		),
		liveClaimedAccount: liveClaimedAccount, liveClaimedProject: liveClaimedProject,
		liveClaimedMachine:         liveClaimedMachine,
		liveClaimedTarget:          liveClaimedTarget,
		liveClaimedDetectedAccount: liveClaimedDetectedAccount,
		runningByMachine:           runningByMachine,
		runningByDetectedAccount:   runningByDetectedAccount,
	}, nil
}

func actionWorkerAttemptKey(workOrderID string, attempt uint32) string {
	return workOrderID + "\x00" + fmt.Sprint(attempt)
}

type actionWorkerSessionOptions struct {
	initialPrompt string
	ephemeralEnv  map[string]string
	// unattended 说明这件活**没有人在旁边**。
	//
	// 它不是性能开关，是承载选择：无人值守的活走一次性非交互调用，因为交互式 PTY 的每一个
	// 审批点在这条链路上都是死点。声明它的是调用方——只有调用方知道这一轮结束之后，
	// 还有没有人会回来看一眼。
	unattended bool
	// appID 是委托方标识，用来把执行进展如实回给它。
	appID string
	// title 是这次执行在界面上的名字。它是标题位，必须短。
	title string
}

func (a *App) spawnActionWorker(
	ctx context.Context,
	caller actionCaller,
	raw json.RawMessage,
	options ...actionWorkerSessionOptions,
) (map[string]any, error) {
	var sessionOptions actionWorkerSessionOptions
	switch len(options) {
	case 0:
	case 1:
		sessionOptions = options[0]
	default:
		return nil, actionError("invalid_arguments", "会话 Worker 对话选项无效")
	}
	var args struct {
		PreloadTools       []string `json:"preloadTools,omitempty"`
		WorkOrderID        string   `json:"work_order_id"`
		Prompt             string   `json:"prompt"`
		TaskKind           string   `json:"task_kind"`
		ReadOnly           bool     `json:"read_only"`
		GitRef             string   `json:"git_ref"`
		ExclusiveResources []string `json:"exclusive_resources"`
		IdempotencyKey     string   `json:"idempotency_key"`
	}
	if decodeActionArguments(raw, &args) != nil {
		return nil, actionError("invalid_arguments", "kite_spawn_worker 参数无效")
	}
	args.WorkOrderID = strings.TrimSpace(args.WorkOrderID)
	args.Prompt = strings.TrimSpace(args.Prompt)
	// 同 updateActionPlan：任务类别是用户的词，与设置面共用规范化与校验；
	// 幂等键与独占资源仍是机器标识，继续走 ASCII 规则。
	args.TaskKind = normalizeTaskKind(args.TaskKind)
	args.GitRef = strings.TrimSpace(args.GitRef)
	args.IdempotencyKey = strings.TrimSpace(args.IdempotencyKey)
	if args.TaskKind == "" {
		args.TaskKind = "code"
	}
	if args.IdempotencyKey == "" && args.WorkOrderID != "" {
		args.IdempotencyKey = "spawn:" + args.WorkOrderID
	}
	if args.WorkOrderID == "" || args.Prompt == "" || len(args.Prompt) > 32<<10 {
		return nil, actionError("invalid_arguments", "work_order_id 与 prompt 必填，prompt 上限 32KB")
	}
	for i := range args.ExclusiveResources {
		args.ExclusiveResources[i] = strings.TrimSpace(args.ExclusiveResources[i])
	}
	exclusiveResources, validResources := normalizeStringSet(
		args.ExclusiveResources, 16, 128,
	)
	if len(exclusiveResources) == 0 {
		exclusiveResources = nil
	}
	if !validTaskKind(args.TaskKind) {
		return nil, actionError("invalid_task_kind", invalidTaskKindMessage)
	}
	if !validResources || !ids.ValidOpaqueID(args.IdempotencyKey, 191) {
		return nil, actionError("invalid_resources", "资源声明或幂等键包含重复、空白或越界标识")
	}
	intentJSON, err := json.Marshal(struct {
		Prompt             string   `json:"prompt"`
		TaskKind           string   `json:"taskKind"`
		ReadOnly           bool     `json:"readOnly"`
		GitRef             string   `json:"gitRef"`
		ExclusiveResources []string `json:"exclusiveResources"`
	}{args.Prompt, args.TaskKind, args.ReadOnly, args.GitRef, exclusiveResources})
	if err != nil {
		return nil, err
	}
	intentDigest := sha256.Sum256(intentJSON)
	intentSHA256 := hex.EncodeToString(intentDigest[:])
	order, found, err := a.actionRuntime.GetWorkOrder(ctx, caller.owner, args.WorkOrderID)
	if err != nil || !found || order.ProjectID != caller.project.ID {
		return nil, actionError("work_order_not_found", "WorkOrder 不存在或不属于当前项目")
	}
	if order.Mode != DelegationModeAttended {
		return nil, actionError("work_order_not_queued", "WorkOrder 不是可调度的 attended 状态")
	}
	if order.State != WorkOrderQueued {
		if order.ResourcePlan.DispatchIdempotencyKey != args.IdempotencyKey ||
			order.ResourcePlan.DispatchIntentSHA256 != intentSHA256 {
			return nil, actionError("dispatch_intent_conflict", "同一 WorkOrder 已由不同的启动意图领取")
		}
		if order.SessionID == "" {
			return nil, actionError("dispatch_in_progress", "启动意图已领取，session 回执尚在提交，请按同一幂等键重试")
		}
		return map[string]any{
			"projectId": caller.project.ID, "workOrderId": order.ID,
			"attempt": order.Attempt, "sessionId": order.SessionID,
			"state": order.State, "replayed": true,
		}, nil
	}
	// 工单上记的目标电脑若已被合并掉，按别名换成新电脑再派；库里的工单不改写。
	if resolved, routed := a.resolveTargetAlias(caller.owner, order.TargetMachine); routed {
		order.TargetMachine = resolved
	}
	// 「等待名额」是活跃状态而非暂停：它的意思正是「还想派、只是暂时没名额」。
	// 只认 running 会让一个本该自愈的等待变成永久停摆。
	if !actionProjectDispatchable(caller.project.State) {
		return nil, actionError("project_not_running", "会话当前不可调度")
	}
	if code := a.checkAgentLaunch(caller.owner, order.TargetMachine, order.TargetAgent, true, true); code != "" {
		return nil, actionError(code, agentCannotTakeWorkOrderMessage(order.TargetAgent))
	}
	// 交不回工作报告的智能体不能承接工单：派过去只会一直空等，领队也永远等不到结果。
	// 在占用任何资源之前就拒绝，并说清该换成谁。
	if err := a.workReportChannelError(order.TargetMachine, order.TargetAgent); err != nil {
		return nil, err
	}
	if order.ResourcePlan.DispatchIdempotencyKey != "" &&
		(order.ResourcePlan.DispatchIdempotencyKey != args.IdempotencyKey ||
			order.ResourcePlan.DispatchIntentSHA256 != intentSHA256) {
		return nil, actionError("dispatch_intent_conflict", "同一 WorkOrder 已接受不同的启动意图")
	}
	methodology, err := a.resolveProjectMethodology(caller.project)
	if err != nil {
		return nil, methodologyActionError(err)
	}
	// 人点过「重试」的工单按**人工上限**算。
	//
	// 自动返工那个上限（MaxAttemptsPerWorkOrder，默认 2）存在的理由是「无人值守时别一直
	// 烧订阅」；人点下那个按钮时人就在屏幕前，钱是他的、判断也是他的。 已经在
	// HTTP 入口放开过一次，但那道放开挂在**入口**上，这道闸不知道这一次是人点的——
	// 2026-09-03 生产实撞：工单排回队列后被每 20 秒拒一次 attempt_limit，
	// 界面写着「进行中 · 正在安排」，躺了 17 分钟，用户被给了一个永远不会生效的按钮。
	//
	// 仍留绝对上限防呆：不是省钱，是挡住脚本或误触把同一张单刷到天上去。
	if int(order.Attempt) >= workOrderAttemptLimit(caller.project, order) {
		return nil, actionError("attempt_limit", "WorkOrder attempt 已达项目硬上限")
	}
	for _, dependencyID := range order.DependencyIDs {
		dependency, found, dependencyErr := a.actionRuntime.GetWorkOrder(
			ctx, caller.owner, dependencyID,
		)
		if dependencyErr != nil || !found ||
			dependency.ProjectID != caller.project.ID ||
			dependency.State != WorkOrderAccepted {
			return nil, actionError(
				"dependencies_not_ready",
				"WorkOrder 依赖尚未全部 accepted",
			)
		}
	}
	depth, err := a.actionWorkOrderDepth(ctx, caller.owner, order)
	if err != nil || depth > caller.project.LimitsSnapshot.MaxDelegationDepth {
		return nil, actionError("delegation_depth", "WorkOrder 委派深度超过项目硬上限")
	}
	plan := WorkOrderResourcePlan{
		PreloadTools: append([]string(nil), args.PreloadTools...),
		TaskKind:     args.TaskKind, ReadOnly: args.ReadOnly,
		RequestedGitRef: args.GitRef, GitRef: args.GitRef,
		ExclusiveResources:     exclusiveResources,
		DispatchIdempotencyKey: args.IdempotencyKey,
		DispatchIntentSHA256:   intentSHA256,
	}
	resolved, err := a.resolveActionWorkspace(
		ctx, caller.owner, order.TargetMachine, order.Workspace, args.GitRef,
	)
	// 只读的活钉不上那个分支时照常派，如实回报「这一项没生效」。
	//
	// 2026-10-03 生产实撞：项目管理应用的计划复核（只读、带 gitRef、不带 repoRef）落在账号默认目录
	// /home/you/Projects 上——那是一个放着很多仓库的目录，本身不是仓库。目标机回「不是 git 仓库」，
	// 这一派当场 workspace_invalid；工单没留下派发意图，两分钟后被孤儿清扫作废，委托却一直 running，
	// 项目管理应用永远在等。同一路径的规划任务不带 gitRef，所以一直派得出去。
	//
	// 只读的活不改任何东西，钉不钉版本不影响安全；看不到那个版本，执行者会在提示词里知道该去哪儿看。
	// 要写的活不降级：在一个不是调用方指定的版本上改代码，比派不出去更糟。
	// 判定不靠匹配目标机的原话：带分支确认失败、不带分支确认成功，问题就只在「这个目录钉不了分支」。
	gitRefUnapplied := false
	if err != nil && args.ReadOnly && args.GitRef != "" {
		if plain, plainErr := a.resolveActionWorkspace(
			ctx, caller.owner, order.TargetMachine, order.Workspace, "",
		); plainErr == nil {
			resolved, err, gitRefUnapplied = plain, nil, true
		}
	}
	if err != nil {
		return nil, actionError("workspace_invalid", "目标 daemon 无法确认工作区："+err.Error())
	}
	plan.CanonicalWorkspace = resolved.CanonicalWorkspace
	plan.GitRef = resolved.CanonicalGitRef
	plan.RepoFingerprint = resolved.RepoFingerprint
	if emptyWorkOrderResourcePlan(order.ResourcePlan) {
		order.ResourcePlan = plan
		if gitRefUnapplied && !slices.Contains(order.UnappliedOptions, "gitRef") {
			order.UnappliedOptions = append(order.UnappliedOptions, "gitRef")
		}
		order, err = a.actionRuntime.UpdateWorkOrder(ctx, order)
		if err != nil {
			return nil, err
		}

	} else if order.ResourcePlan.DispatchIdempotencyKey == "" &&
		workOrderResourcePlanTransitionAllowed(order.ResourcePlan, plan) {
		// Add the replay identity to a queued plan written by an older
		// relay without changing any already-canonicalized scheduling field.
		order.ResourcePlan = plan
		order, err = a.actionRuntime.UpdateWorkOrder(ctx, order)
		if err != nil {
			return nil, err
		}
	} else if !jsonEqual(order.ResourcePlan, plan) {
		return nil, actionError("resource_plan_conflict", "WorkOrder 已声明不同的资源计划")
	}
	// 给执行者看的那一段：分支没钉上时先说清楚（这句不进启动意图摘要，续派时意图不变）。
	workerPrompt := args.Prompt
	if gitRefUnapplied || (order.ResourcePlan.RequestedGitRef != "" && order.ResourcePlan.GitRef == "") {
		workerPrompt = gitRefNotAppliedNote(args.GitRef, order.Workspace) + workerPrompt
	}

	policy := defaultOrchestratorDispatchPolicy()
	snapshot, err := a.buildActionResourceSnapshotForDispatch(ctx, caller.owner, caller.project)
	if err != nil {
		return nil, err
	}
	var target ActionResourceTargetSnapshot
	for _, candidate := range snapshot.Targets {
		if candidate.MachineID == order.TargetMachine && candidate.Agent == order.TargetAgent {
			target = candidate
			break
		}
	}
	if target.MachineID == "" {
		return nil, a.targetMissingError(order.TargetMachine)
	}
	if target.Reason != "" || target.Available == 0 {
		return nil, actionTargetDispatchError(target)
	}
	accountLimit := snapshot.AccountConcurrent
	projectLimit := minPositive(
		systemOrchestratorMaxParallelWorkers,
		snapshot.ProjectConcurrent,
	)
	targetKey := order.TargetMachine + "\x00" + order.TargetAgent
	accountCapacity := residualActionClaimCapacity(
		accountLimit, snapshot.AccountRunning, snapshot.liveClaimedAccount,
	)
	projectCapacity := residualActionClaimCapacity(
		projectLimit, snapshot.ProjectRunning, snapshot.liveClaimedProject,
	)
	agentLimit := target.Capacities[ActionCapacityAgent].Limit
	agentUnlimited := target.Capacities[ActionCapacityAgent].Unlimited
	agentCapacity := 0
	if !agentUnlimited {
		agentCapacity = residualActionClaimCapacity(
			agentLimit, target.Running, snapshot.liveClaimedTarget[targetKey],
		)
	}
	if accountCapacity < 1 {
		return nil, actionTargetDispatchError(ActionResourceTargetSnapshot{
			Reason: accountCode(snapshot.accountLimitCode),
			Blocker: capacityBlocker(
				ActionCapacityOwner, accountCode(snapshot.accountLimitCode),
				target.Capacities[ActionCapacityOwner],
			),
		})
	}
	if projectCapacity < 1 {
		return nil, actionTargetDispatchError(ActionResourceTargetSnapshot{
			Reason: ActionDispatchProjectLimit,
			Blocker: capacityBlocker(
				ActionCapacityProject, ActionDispatchProjectLimit,
				target.Capacities[ActionCapacityProject],
			),
		})
	}
	if !agentUnlimited && agentCapacity < 1 {
		return nil, actionTargetDispatchError(ActionResourceTargetSnapshot{
			Reason: ActionDispatchAgentLimit,
			Blocker: capacityBlocker(
				ActionCapacityAgent, ActionDispatchAgentLimit,
				target.Capacities[ActionCapacityAgent],
			),
		})
	}
	agentRule, found := orchestratorAgentRule(
		policy, order.TargetMachine, order.TargetAgent,
	)
	if !found {
		return nil, actionError("target_denied", "固定目标不在最新调度策略授权集")
	}
	demands := []ResourceDemand{
		{
			Key:  actionResourceKey("account-slot", caller.owner),
			Mode: ResourceShared, Units: 1, Capacity: accountCapacity,
		},
		{
			Key:  actionResourceKey("project-slot", caller.owner, caller.project.ID),
			Mode: ResourceShared, Units: 1, Capacity: projectCapacity,
		},
	}
	if !agentUnlimited {
		demands = append(demands, ResourceDemand{
			Key:  actionAgentSlotKey(caller.owner, order.TargetMachine, order.TargetAgent),
			Mode: ResourceShared, Units: 1, Capacity: agentCapacity,
			CooldownSeconds: agentRule.MinStartIntervalSeconds,
		})
	} else if agentRule.MinStartIntervalSeconds > 0 {
		// Cooldown needs a serialized resource key even when the concurrency layer is unbounded.
		demands = append(demands, ResourceDemand{
			Key:  actionAgentSlotKey(caller.owner, order.TargetMachine, order.TargetAgent),
			Mode: ResourceShared, Units: 1, Capacity: systemOrchestratorMaxParallelWorkers,
			CooldownSeconds: agentRule.MinStartIntervalSeconds,
		})
	}
	if machineRule, found := orchestratorMachineRule(policy, order.TargetMachine); found &&
		machineRule.MaxParallelWorkers > 0 {
		machineCapacity := residualActionClaimCapacity(
			machineRule.MaxParallelWorkers,
			snapshot.runningByMachine[order.TargetMachine],
			snapshot.liveClaimedMachine[order.TargetMachine],
		)
		if machineCapacity < 1 {
			return nil, actionTargetDispatchError(ActionResourceTargetSnapshot{
				Reason: ActionDispatchMachineLimit,
				Blocker: capacityBlocker(
					ActionCapacityMachine, ActionDispatchMachineLimit,
					target.Capacities[ActionCapacityMachine],
				),
			})
		}
		demands = append(demands, ResourceDemand{
			Key:  actionResourceKey("machine-slot", caller.owner, order.TargetMachine),
			Mode: ResourceShared, Units: 1, Capacity: machineCapacity,
		})
	}
	if target.AccountID != "" && target.AccountLimit > 0 {
		accountCapacity := residualActionClaimCapacity(
			target.AccountLimit,
			snapshot.runningByDetectedAccount[target.AccountID],
			snapshot.liveClaimedDetectedAccount[target.AccountID],
		)
		if accountCapacity < 1 {
			return nil, actionTargetDispatchError(ActionResourceTargetSnapshot{
				Reason: ActionDispatchAccountLimit,
				Blocker: capacityBlocker(
					ActionCapacityAccount, ActionDispatchAccountLimit,
					target.Capacities[ActionCapacityAccount],
				),
			})
		}
		demands = append(demands, ResourceDemand{
			Key: actionResourceKey(
				"detected-account-slot", caller.owner, target.AccountID,
			),
			Mode: ResourceShared, Units: 1, Capacity: accountCapacity,
		})
	}
	workspaceMode, workspaceCapacity := ResourceExclusive, 1
	if plan.ReadOnly {
		workspaceMode, workspaceCapacity = ResourceShared, systemOrchestratorMaxParallelWorkers
	}
	demands = append(demands, ResourceDemand{
		Key:  actionResourceKey("workspace", order.TargetMachine, plan.CanonicalWorkspace),
		Mode: workspaceMode, Units: 1, Capacity: workspaceCapacity,
	})
	if plan.GitRef != "" {
		demands = append(demands, ResourceDemand{
			Key: actionResourceKey(
				"git-ref", order.TargetMachine, plan.RepoFingerprint, plan.GitRef,
			),
			Mode: ResourceExclusive, Units: 1, Capacity: 1,
		})
	}
	for _, name := range plan.ExclusiveResources {
		demands = append(demands, ResourceDemand{
			Key:  actionResourceKey("exclusive", caller.owner, name),
			Mode: ResourceExclusive, Units: 1, Capacity: 1,
		})
	}
	// 设备用途（· S2-14）：环境机 / 生产机不跑智能体。认领资源之前就拒绝——候选过滤只读缓存的用途，
	// 不是权威准入；用途读不到也不往下走。认领之后另有最终准入，这里是为了不先占名额、写工单再被拒。
	if code, msg := a.denyMachinePurpose(caller.owner, order.TargetMachine); code != "" {
		return nil, actionError(code, msg)
	}
	now := time.Now().UTC()
	claimID := "ac_" + uuid.NewString()
	leaseOwner := "relay:" + claimID
	claim, acquired, err := a.actionRuntime.TryAcquireClaim(ctx, ResourceClaim{
		ID: claimID, Owner: caller.owner, ProjectID: caller.project.ID,
		WorkOrderID: order.ID, Attempt: order.Attempt + 1, Demands: demands,
		LeaseOwner: leaseOwner, LeaseUntil: now.Add(actionClaimLease),
	}, now)
	if err != nil {
		return nil, err
	}
	if !acquired {
		// 这句话曾经说的是「WorkOrder 保持 queued」——那是假的。
		// 调用方 discardUndispatchedWorkOrder 会把它作废掉（修好 CAS 之后
		// 作废真的成功了，于是这句话从「大致如此」变成了彻头彻尾的误导）。
		// 它只进日志、不进界面，但排查时会把人引向「工单还在队里」的错误方向。
		return nil, actionError("resource_busy", "资源当前被占用，这一轮的工单会被作废，等席位空出来再建一张")
	}
	// 分流点：到这里为止，无人值守与 attended 走的是**同一条**准入——
	// 机器归属、agent scope、工作区 jail、额度、并发、冷却、资源认领，一条不少、一条不放宽。
	// 分开的只是「怎么把活送到目标机」：有人在旁边的起交互 PTY，没人在旁边的走一次性非交互调用。
	//
	// 顺序不能倒：认领必须先拿到，否则无人值守那条路会绕开名额仲裁，变成一条谁也数不清的
	// 并发来源——那正是资源认领当初要解决的问题。
	if sessionOptions.unattended {
		// 重来一次的活要知道上一次哪里不对。只在真的是重来时查一次库：
		// attempt 0 是第一次做，没有可带的理由。
		rework := ""
		previousOutput := ""
		previousTimedOut := false
		previousTail := ""
		if order.Attempt > 0 {
			rework = a.changeRequestFeedback(ctx, caller.owner, caller.project.ID, order.ID)
			// 连**上一次的产出**一起交给它。
			//
			// 只给理由，它就会自己去找那份东西——2026-09-03 生产上那次找到的是用户本机的
			// Claude Code 会话记录目录（里面还有他在这个仓库的全部私人会话）。
			previousOutput = a.previousAttemptOutput(ctx, caller.owner, order)
		}
		// 这一步上一次是跑满预算被收割的，也要让它知道——不然它会从头再来。
		// 不限于同一张工单：领队 redo 失败的步骤会新开一张，那一步的历史仍然算数。
		previousTimedOut, previousTail = a.previousAttemptTimeout(ctx, caller.owner, order)
		return a.startUnattendedWorker(ctx, unattendedStartInput{
			caller: caller, order: order, claim: claim, plan: plan,
			prompt: workerPrompt, readOnly: args.ReadOnly,
			methodology: methodology, options: sessionOptions, rework: rework,
			previousOutput:   previousOutput,
			previousTimedOut: previousTimedOut, previousTail: previousTail,
		})
	}
	sessionID := "s_" + uuid.NewString()
	requestID := "action_" + uuid.NewString()
	pending := actionStartPending{
		owner: caller.owner, machineID: order.TargetMachine, projectID: caller.project.ID,
		workOrderID: order.ID, attempt: claim.Attempt, claimID: claim.ID,
		leaseOwner: claim.LeaseOwner, sessionID: sessionID,
		role: wire.ActionRoleWorker, createdAt: now,
	}
	dispatching, found, err := a.actionRuntime.GetWorkOrder(
		ctx, caller.owner, order.ID,
	)
	if err != nil || !found ||
		dispatching.State != WorkOrderDispatching ||
		dispatching.Attempt != claim.Attempt {
		a.failActionStart(pending)
		if err != nil {
			return nil, err
		}
		return nil, actionError("dispatch_conflict", "WorkOrder 调度状态已变化")
	}
	dispatching.SessionID = sessionID
	if _, err := a.actionRuntime.UpdateWorkOrder(ctx, dispatching); err != nil {
		a.failActionStart(pending)
		return nil, err
	}
	if !a.actionStarts.record(requestID, pending) {
		a.failActionStart(pending)
		return nil, actionError("relay_busy", "会话启动队列繁忙")
	}
	if allowed, code, message := a.evaluateAgentSessionStart(caller.owner, order.TargetMachine); !allowed {
		a.actionStarts.take(requestID)
		a.failActionStart(pending)
		return nil, actionError(code, message)
	}
	scope, active, err := a.effectiveScope(caller.owner, order.TargetMachine)
	if err != nil || !active || !scope.AllowsAgent(order.TargetAgent) ||
		!scope.AllowsWorkspace(plan.CanonicalWorkspace) {
		a.actionStarts.take(requestID)
		a.failActionStart(pending)
		return nil, actionError("scope_denied", "目标 Agent 或工作区不在当前机器 scope")
	}
	workspacePolicy, valid := workspacePolicyFromScope(scope)
	if !valid || !a.daemonCanEnforceWorkspacePolicy(order.TargetMachine, workspacePolicy) {
		a.actionStarts.take(requestID)
		a.failActionStart(pending)
		return nil, actionError("workspace_jail_required", "目标 daemon 不能执行当前工作区 jail")
	}
	permissionMode := permissionModeFromScope(
		scope, order.TargetAgent, false,
	)
	resultContract := fmt.Sprintf("schema=%s；本工单不要求额外结构化正文", order.ResultSchema)
	if order.ResultDeclared {
		required := "可选"
		if order.ResultRequired {
			required = "必须提交"
		}
		resultContract = fmt.Sprintf(
			"schema=%s；%s；结构说明（调用产品原文）：\n%s",
			order.ResultSchema, required, order.ResultContract,
		)
	}
	initialPrompt := fmt.Sprintf(
		agenttext.T(agenttext.ZH, "d1.legacy.worker_prompt", nil),
		caller.project.ID, order.ID, order.Objective,
		strings.Join(order.AcceptanceCriteria, "；"), workerPrompt,
		renderHistoricalCallerSkill(order.CallerSkill), resultContract,
		renderWorkerMethodologyPrompt(
			caller.project.OrchestratorSnapshot.MethodologyRef, methodology, a.textOverlay,
		),
	)
	if sessionOptions.initialPrompt != "" {
		initialPrompt = sessionOptions.initialPrompt + "\n\n" +
			renderHistoricalCallerSkill(order.CallerSkill) +
			renderWorkerMethodologyPrompt(
				caller.project.OrchestratorSnapshot.MethodologyRef, methodology, a.textOverlay,
			)
	}
	appMCP, appEnv, appsUnavailable := a.sessionAppProvider().SessionApps(ctx, caller.owner, "")
	if appMCP != nil && appMCP.Hub != nil {
		appMCP.Preload = append([]string(nil), order.ResourcePlan.PreloadTools...)
	}
	start := wire.SessionStart{
		RequestID: requestID, RequestedSessionID: sessionID,
		MachineID: order.TargetMachine, Agent: order.TargetAgent,
		Workspace: plan.CanonicalWorkspace, PermissionMode: permissionMode,
		StartedBy: caller.owner, InitialPrompt: initialPrompt, Transport: wire.SessionTransportPTY,
		InitialPromptClass: wire.ConvClassDispatch,
		Model:              order.Model, Effort: order.Effort,
		AppMCP: appMCP, AppEnv: appEnv, AppMCPUnavailable: appsUnavailable, WorkspacePolicy: workspacePolicy,
		ActionProjectID: caller.project.ID, ActionWorkOrderID: order.ID,
		ActionRole: wire.ActionRoleWorker, ActionAttempt: claim.Attempt,
		EphemeralEnv: sessionOptions.ephemeralEnv,
	}
	startFrame, err := wire.NewFrame(wire.TypeSessionStart, start)
	if err != nil {
		a.actionStarts.take(requestID)
		a.failActionStart(pending)
		return nil, err
	}
	route := a.routeSessionStart(order.TargetMachine, startFrame)
	if !route.Routed {
		a.actionStarts.take(requestID)
		a.failActionStart(pending)
		if route.KindCode != "" {
			return nil, actionError(route.KindCode, route.KindMessage)
		}
		if route.UpgradeDraining {
			return nil, actionError("machine_upgrading", "目标 daemon 正在升级")
		}
		return nil, actionError("route_unavailable", "启动请求未送达目标 daemon")
	}
	a.audit.Log(AuditEntry{
		Kind: AuditSessionStart, MachineID: order.TargetMachine, SessionID: sessionID,
		Actor: caller.owner, Target: plan.CanonicalWorkspace,
		Detail: "action worker · project=" + caller.project.ID + " · workOrder=" + order.ID,
	})
	return map[string]any{
		"projectId": caller.project.ID, "workOrderId": order.ID,
		"attempt": claim.Attempt, "claimId": claim.ID,
		"sessionId": sessionID, "state": WorkOrderDispatching, "replayed": false,
	}, nil
}

func jsonEqual(a, b any) bool {
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	return string(left) == string(right)
}

func residualActionClaimCapacity(limit, running, liveClaimed int) int {
	return limit - max(0, running-liveClaimed)
}

func (a *App) actionWorkOrderDepth(
	ctx context.Context,
	owner string,
	order WorkOrder,
) (int, error) {
	depth := 1
	seen := map[string]struct{}{order.ID: {}}
	for order.ParentID != "" {
		if _, duplicate := seen[order.ParentID]; duplicate {
			return 0, errActionRuntimeInvalid
		}
		seen[order.ParentID] = struct{}{}
		parent, found, err := a.actionRuntime.GetWorkOrder(ctx, owner, order.ParentID)
		if err != nil || !found {
			return 0, errActionRuntimeInvalid
		}
		order = parent
		depth++
		if depth > systemOrchestratorMaxDelegationDepth+1 {
			break
		}
	}
	return depth, nil
}

// cancelActionWorker 取消一张工单。这是**用户对这一步的判断**：他说这一步不做了。
func (a *App) cancelActionWorker(
	ctx context.Context,
	caller actionCaller,
	raw json.RawMessage,
) (map[string]any, error) {
	return a.cancelActionWorkerIn(ctx, caller, raw, false)
}

// cancelActionWorkerIn 是它的内部形态：cancellingWholeProject 说明这一次取消来自
// 「结束整场行动」，而不是用户对某一步的判断。
func (a *App) cancelActionWorkerIn(
	ctx context.Context,
	caller actionCaller,
	raw json.RawMessage,
	cancellingWholeProject bool,
) (map[string]any, error) {
	var args struct {
		WorkOrderID string `json:"work_order_id"`
	}
	if decodeActionArguments(raw, &args) != nil || strings.TrimSpace(args.WorkOrderID) == "" {
		return nil, actionError("invalid_arguments", "work_order_id 必填")
	}
	order, found, err := a.actionRuntime.GetWorkOrder(ctx, caller.owner, strings.TrimSpace(args.WorkOrderID))
	if err != nil || !found || order.ProjectID != caller.project.ID {
		return nil, actionError("work_order_not_found", "WorkOrder 不存在或不属于当前项目")
	}
	// 联系不上那台机器**不再中断这次取消**。
	//
	// 工单在上面每一支里都已经落成 cancelled 了，而此前只要 routeToDaemon 失败就当场
	// return——于是节点状态、后续推进、依赖放行这三件事一件都没做，节点指着一张已作废的
	// 工单停在「进行中」。而卡住的那一步恰恰最可能碰上目标机联系不上：这一版刚把
	// 「取消这一步」摆到用户面前，那个按钮不能点下去只成一半。
	//
	// 通知不到本身是事实，如实回给调用方；进程真起来了由租约巡检兜底收。
	agentNotified := true
	// 取消带上理由，仓储据此在同一事务里回写节点：
	// 取消这一步 = 节点 skipped；整场收口时收掉的单不动节点。
	cancelReason := WorkOrderCancelStep
	if cancellingWholeProject {
		cancelReason = WorkOrderCancelProject
	}
	switch order.State {
	case WorkOrderQueued:
		order.State = WorkOrderCancelled
		order.CancelReason = cancelReason
		order, err = a.actionRuntime.UpdateWorkOrder(ctx, order)
		if err != nil {
			return nil, err
		}
	case WorkOrderDispatching:
		order.State = WorkOrderCancelled
		order.CancelReason = cancelReason
		order, err = a.actionRuntime.UpdateWorkOrder(ctx, order)
		if err != nil {
			return nil, err
		}
		// The child may already exist behind daemon's reliable-start barrier.
		// Keep its claim quarantined until session.error, rejected
		// session.started, or the bounded start timeout proves it cannot overlap.
		kill, _ := wire.NewFrame(wire.TypeSessionKill, wire.SessionKill{
			RequestID: "action_cancel_" + uuid.NewString(), SessionID: order.SessionID,
		})
		agentNotified = a.routeToDaemon(order.TargetMachine, kill)
	case WorkOrderRunning:
		order.State = WorkOrderCancelled
		order.CancelReason = cancelReason
		order, err = a.actionRuntime.UpdateWorkOrder(ctx, order)
		if err != nil {
			return nil, err
		}
		kill, _ := wire.NewFrame(wire.TypeSessionKill, wire.SessionKill{
			RequestID: "action_cancel_" + uuid.NewString(), SessionID: order.SessionID,
		})
		agentNotified = a.routeToDaemon(order.TargetMachine, kill)
	case WorkOrderChangesRequested:
		order.State = WorkOrderCancelled
		order.CancelReason = cancelReason
		order, err = a.actionRuntime.UpdateWorkOrder(ctx, order)
		if err != nil {
			return nil, err
		}
		kill, _ := wire.NewFrame(wire.TypeSessionKill, wire.SessionKill{
			RequestID: "action_cancel_" + uuid.NewString(), SessionID: order.SessionID,
		})
		agentNotified = a.routeToDaemon(order.TargetMachine, kill)
	case WorkOrderNeedsReview, WorkOrderBlocked:
		order.State = WorkOrderCancelled
		order.CancelReason = cancelReason
		order, err = a.actionRuntime.UpdateWorkOrder(ctx, order)
		if err != nil {
			return nil, err
		}
	default:
		// 收不收，按**是不是终态**判，不按枚举里有没有列到。
		//
		// 上面那几支是逐个状态列出来的，于是没被列到的非终态一律掉进这里原样返回——
		// 而「非终态」不止 queued/running 那几种：reported（交了报告等裁决）
		// 也是。2026-09-04 生产查库实证：一张 reported 工单
		// 从 08-26 停到今天，它所属的那场行动早就被取消了。
		//
		// 枚举会漏，不变量不会：以后再加一个中间状态，这里自动收得到。
		// 这几种状态的执行体进程已经结束（报告都交回来了），不必再发 kill。
		if actionWorkOrderTerminal(order.State) {
			return map[string]any{"workOrderId": order.ID, "state": order.State}, nil
		}
		order.State = WorkOrderCancelled
		order.CancelReason = cancelReason
		order, err = a.actionRuntime.UpdateWorkOrder(ctx, order)
		if err != nil {
			return nil, err
		}
	}
	// 取消是一个**显式**动作，它的语义要显式落在节点上。
	//
	// 此前这一步靠 harness 从工单状态回填（cancelled → skipped）。那条推断已经取消——
	// 它分不出「用户不做了」和「云鸢没派成、要重来」，而后者被当成前者会让行动变僵尸。
	//
	// 但「结束整场行动」不是对某一步的判断。
	//
	// 那条路（postActionProjectState）会对每一张在途工单调这里，此前于是把每一步都写成
	// 「已跳过」——而跳过的语义是「有人判断它不必做」。2026-09-04 实际运行验证：用户按
	// 「到此为止」结束了一场卡住的行动，那一步从未被任何人判为不必做，界面上却写着「已跳过」。
	// 整场取消时节点保持原样：它确实没做，行动本身的终态已经说清了为什么。
	if order.PlanNodeID != "" && !cancellingWholeProject {
		if _, nodeErr := a.actionRuntime.UpdateActionPlanNodeState(
			ctx, caller.owner, caller.project.ID, order.PlanNodeID,
			ActionPlanNodeSkipped, order.ID, time.Now().UTC(),
		); nodeErr != nil {
			a.log.Warn("relay: 取消后落节点状态失败",
				zap.String("project", caller.project.ID),
				zap.String("node", order.PlanNodeID), zap.Error(nodeErr))
		}
		// 取消一步之后要**有人接着往下走**。
		//
		// 2026-09-03 生产实撞：跳过那一步之后 relay 既不派发、也不拉领队、也不问人，
		// 行动挂着「执行中」静默停摆 57 分钟。落一个终态不等于推进了这场行动——
		// 推一下，让下一批该跑的跑起来，或者让领队看见计划变了。

	}
	if !agentNotified {
		a.log.Warn("relay: 取消已落库，但没能通知到那台机器",
			zap.String("project", caller.project.ID), zap.String("workOrder", order.ID),
			zap.String("machine", order.TargetMachine))
	}
	return map[string]any{
		"workOrderId": order.ID, "state": order.State,
		// 如实说：这一步已经取消了，只是那台机器此刻联系不上。
		// 真起了进程的话由租约巡检兜底收，不靠这一次通知。
		"agentNotified": agentNotified,
	}, nil
}

// actionGetWorkReportArgs 是 get_work_report 的入参。
type actionGetWorkReportArgs struct {
	WorkOrderID string `json:"work_order_id"`
	Attempt     uint32 `json:"attempt"`
}

// actionToolGetWorkReport 交出某一步的**完整**报告。
//
// 摘录（前 8000 字）是给界面与提示词上下文的；全文只在真的截过时另存一份。这里优先给全文，
// 没截过时摘录就是全文。只能读同一场行动里的工单——跨行动的报告不在这条身份的范围里。
func (a *App) actionToolGetWorkReport(
	ctx context.Context,
	identity actionIdentity,
	raw json.RawMessage,
) (any, error) {
	if identity.role != wire.ActionRoleOrchestrator && identity.role != wire.ActionRoleWorker {
		return nil, errActionSessionIdentity
	}
	var args actionGetWorkReportArgs
	if err := decodeActionArguments(raw, &args); err != nil {
		return nil, actionError("invalid_argument", "入参不合法："+err.Error())
	}
	orderID := strings.TrimSpace(args.WorkOrderID)
	if orderID == "" {
		return nil, actionError("invalid_argument", "work_order_id 必填")
	}
	order, found, err := a.actionRuntime.GetWorkOrder(ctx, identity.owner, orderID)
	if err != nil {
		return nil, err
	}
	if !found || order.ProjectID != identity.project.ID {
		return nil, actionError("not_found", "这张工单不在这场会话里")
	}
	attempt := args.Attempt
	if attempt == 0 {
		attempt = order.Attempt
	}
	report, found, err := a.actionRuntime.GetLatestWorkReport(ctx, identity.owner, order.ID, attempt)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, actionError("not_found", "这一次尝试没有交回报告")
	}
	summary := report.SummaryFull
	if strings.TrimSpace(summary) == "" {
		summary = report.Summary
	}
	return map[string]any{
		"workOrderId":       order.ID,
		"planNodeId":        order.PlanNodeID,
		"attempt":           attempt,
		"workOrderState":    order.State,
		"completionState":   report.CompletionState,
		"reviewDecision":    report.ReviewDecision,
		"summary":           summary,
		"summaryRunes":      utf8.RuneCountInString(summary),
		"excerptRunes":      utf8.RuneCountInString(report.Summary),
		"summaryTotalRunes": report.SummaryTotalRunes,
		"evidenceRefs":      report.EvidenceRefs,
		"followUps":         report.FollowUps,
		"changes":           report.Changes,
		"reportRevision":    report.Revision,
	}, nil
}

// gitRefNotAppliedNote 是给执行者的说明：调用方要的那个版本没能钉上。不是界面文案。
func gitRefNotAppliedNote(gitRef, workspace string) string {
	return fmt.Sprintf("【云鸢说明】调用方要求在版本 %s 上做这件事，但工作目录 %s 不是一个 git 仓库，没能钉在那个版本上。"+
		"需要对照代码时，请自己找到对应的仓库，用 git show / git log 只读查看 %s；不要切换、创建或改动任何分支。\n\n",
		gitRef, workspace, gitRef)
}

// localToolOwnerOnlyError / localToolAttendedOnlyError 是「只有有人在看的会话里能用」的两句回绝：
// 文案走 agenttext，不在 Go 里写死中文（G-L1）；与上面几条既有分支回的是同一句话。
func localToolOwnerOnlyError() error {
	return actionError("session_identity_denied", agenttext.T(agenttext.ZH, "action.local.owner_only", nil))
}

func localToolAttendedOnlyError() error {
	return actionError("attended_session_required", agenttext.T(agenttext.ZH, "action.local.attended_only", nil))
}
