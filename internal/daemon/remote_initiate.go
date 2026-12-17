package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// remote_initiate.go —— 跨机双向委派的**发起方**。
//
// 本机智能体通过 MCP 调用 RemoteExec 或 RemoteAgent，生成请求 ID 并打包
// remote.*.request 经 relaylink 上行、按 reqID 等目标机回投的 remote.*.response，回给调用方。目标离线 /
// 超时 → relay 侧看门狗回诚实 error 响应（不 hang）；本机断连 / 上下文超时 → 本地诚实 error（不 hang）。
//
// RemoteExec 和 RemoteAgent 由同进程的 MCP 端点调用。
// 此处只负责委派的请求与回执。

var (
	// errRelayNotConnected 表示上行时本机与 relay 未连（send 通道 nil）→ 无处投递，诚实 error（不 hang）。
	errRelayNotConnected = errors.New("kite-daemon: 未连接 relay，无法发起跨机请求")
	// errRelayConnectionReset —— 长等待进行中与云鸢的连接断开了（多半是云鸢在更新）。这次等待不会再有
	// 回音。立即返回，让调用方使用同一 cursor 继续等待，无需等到超时。
	// 事件仍可按该游标取回。
	errRelayConnectionReset = errors.New("与云鸢的连接刚刚中断（云鸢可能在更新），这次等待没有结果；事件不会丢，请带同一个 cursor 立刻再等一次")

	// remoteInitiateSlack 是发起方在「请求执行超时」之外多等的余量（等目标机把恰好卡在超时点的响应传回来）。
	remoteInitiateSlack = 30 * time.Second
	// remoteInitiateFallbackCap 是发起方在无显式超时时的整体等待安全网上限（防 relay 静默丢帧永久 hang；
	// relay 正常总会回 ok/error/denied/timeout 终态响应，此上限仅兜底）。略大于 relay 默认看门狗（2min）。
	remoteInitiateFallbackCap = 3 * time.Minute
	// remoteAgentInitiateCap 是 remote_agent 发起方的整体等待安全网上限（agent 任务更耗时）。
	remoteAgentInitiateCap = 5 * time.Minute
	// remoteApprovalBudget 是发起方额外让给 relay「park-等审批」的时间预算：撞授权门时
	// relay 不再秒回，而是挂起本次请求最多 remoteParkWindow（relay 侧 90s）等用户批准。发起方的等待上限须
	// **叠上本预算**，否则 daemon 会在 park 未决前先超时、收不到 relay 的终态回执（批准后的真结果 / 拒绝）。
	// 取 2min（> relay park 窗 90s，留网络余量）。exec/agent 的 waitCap 都叠它；list 秒回不叠。
	remoteApprovalBudget = 2 * time.Minute
	// remoteListInitiateCap 是 remote_list 发起方的等待上限：relay 直接据 registry
	// 应答（免门、不路由到别的 daemon），秒回；给 30s 兜底防 relay 静默丢帧永久 hang。
	remoteListInitiateCap = 30 * time.Second
	// actionToolInitiateCap covers the longest coordinator path: target workspace
	// canonicalization followed by bounded provider quota probes. It remains finite,
	// but must exceed the relay-side action tool budget so a valid terminal response
	// is not discarded by the daemon first.
	actionToolInitiateCap = 45 * time.Second
	// wait_for_inbox is intentionally a bounded long poll: the model sleeps inside one MCP call
	// until a durable project event arrives instead of spending turns polling read_inbox.
	actionInboxWaitInitiateCap = 10*time.Minute + 15*time.Second
)

// remoteInitiator 关联 reqID → 等待响应的通道，供 dispatch 收到 remote.*.response 时唤醒发起协程。
type remoteInitiator struct {
	mu      sync.Mutex
	waiters map[string]chan wire.Frame
}

func newRemoteInitiator() *remoteInitiator {
	return &remoteInitiator{waiters: make(map[string]chan wire.Frame)}
}

// register 登记一个 reqID 的等待通道（缓冲 1：deliver 永不阻塞，即便发起协程已因超时离开）。
func (r *remoteInitiator) register(reqID string) chan wire.Frame {
	ch := make(chan wire.Frame, 1)
	r.mu.Lock()
	r.waiters[reqID] = ch
	r.mu.Unlock()
	return ch
}

// unregister 注销一个 reqID（发起协程 defer 调，防泄漏）。
func (r *remoteInitiator) unregister(reqID string) {
	r.mu.Lock()
	delete(r.waiters, reqID)
	r.mu.Unlock()
}

// deliver 把回投的响应帧交给等待该 reqID 的发起协程，返回此刻有没有人在等（未登记 / 已注销 → 丢弃并返回
// false。调用方可据此改把晚到的待决项答复送进发问会话。
//
// 投递在锁内完成：unregister 返回之后，这个 reqID 再也不会有帧落进通道。持久待决项的发起方据此在注销后
// 再看一眼通道，把恰好卡在等待窗末尾送到的答复捞回来，而不是让它两头落空。
func (r *remoteInitiator) deliver(reqID string, f wire.Frame) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	ch := r.waiters[reqID]
	if ch == nil {
		return false
	}
	select {
	case ch <- f: // 缓冲 1，首帧必成功；重复回投（不应发生）落 default 丢弃
	default:
	}
	return true
}

// RemoteExec 发起「在目标机跑一条 shell 命令」的跨机调用，阻塞等回投响应。
//
//	参数：ctx 调用方上下文（取消 / 超时即返回）；target 目标机 machineID；command 命令原文；
//	      timeout 目标机侧期望执行超时（≤0 = 用目标机默认，见 remoteExecTimeout）。
//	返回：目标机回投的 RemoteExecResponse（Status=ok/op_password_required/denied/error）+ 传输层 error
//	      （未连 relay / ctx 取消 / 本地安全网超时；此类 error 时 response 为零值）。
//
// 签名（供 MCP endpoint 对接）：
//
//	func (l *RelayLink) RemoteExec(ctx context.Context, target, command, workdir string, timeout time.Duration) (wire.RemoteExecResponse, error)
func (l *RelayLink) RemoteExec(ctx context.Context, target, command, workdir string, timeout time.Duration) (wire.RemoteExecResponse, error) {
	if timeout > wire.RemoteShellMaxTimeout {
		return wire.RemoteExecResponse{}, errors.New("shell execution timeout exceeds maximum 3600 seconds")
	}
	req := wire.RemoteExecRequest{
		SessionID:       mcpSessionIDFrom(ctx),
		ReqID:           uuid.NewString(),
		OriginMachineID: l.cfg.MachineID, // relay 会以连接登记身份为准复核，此处自报仅便于目标机审计留证
		TargetMachineID: target,
		Command:         command,
		Workdir:         workdir, // [F 批] 空=目标机默认工作区
		TimeoutMs:       timeout.Milliseconds(),
	}
	f, err := wire.NewFrame(wire.TypeRemoteExecRequest, req)
	if err != nil {
		return wire.RemoteExecResponse{}, err
	}
	// 本地安全网：显式超时 → 该超时 + 余量；无显式超时 → 兜底上限（防 relay 静默丢帧永久 hang）。
	// 两路都叠 remoteApprovalBudget——撞授权门时 relay park 挂起最多 90s 等审批，
	// 发起方须等够「审批预算 + 执行时间」才能收到批准后的真结果 / 拒绝终态，否则先超时白等。
	waitCap := remoteApprovalBudget + remoteInitiateFallbackCap
	if timeout > 0 {
		waitCap = remoteApprovalBudget + timeout + remoteInitiateSlack
	}
	rf, err := l.awaitRemoteResponse(ctx, req.ReqID, f, waitCap, string(f.Type))
	if err != nil {
		return wire.RemoteExecResponse{}, err
	}
	var resp wire.RemoteExecResponse
	if err := rf.Decode(&resp); err != nil {
		return wire.RemoteExecResponse{}, err
	}
	return resp, nil
}

// RemoteAgent 发起「委派一个 agent 任务给目标机」的跨机调用，阻塞等回投响应。
//
//	参数：ctx 调用方上下文；target 目标机 machineID；prompt 任务原文；agent 指定 agent（空 = 目标机默认 claude）；
//	      workdir 目标机侧工作目录（空 = 目标机默认工作区，[F 批]）。
//	返回：目标机回投的 RemoteAgentResponse（Status + Result）+ 传输层 error（同 RemoteExec 语义）。
//
// 签名（供 MCP endpoint 对接）：
//
//	func (l *RelayLink) RemoteAgent(ctx context.Context, target, prompt, agent, workdir string) (wire.RemoteAgentResponse, error)
func (l *RelayLink) RemoteAgent(ctx context.Context, target, prompt, agent, workdir string) (wire.RemoteAgentResponse, error) {
	req := wire.RemoteAgentRequest{
		SessionID:       mcpSessionIDFrom(ctx),
		ReqID:           uuid.NewString(),
		OriginMachineID: l.cfg.MachineID,
		TargetMachineID: target,
		Agent:           agent,
		Workdir:         workdir, // [F 批] 空=目标机默认工作区
		Prompt:          prompt,
	}
	f, err := wire.NewFrame(wire.TypeRemoteAgentRequest, req)
	if err != nil {
		return wire.RemoteAgentResponse{}, err
	}
	rf, err := l.awaitRemoteResponse(ctx, req.ReqID, f, remoteApprovalBudget+remoteAgentInitiateCap, string(f.Type))
	if err != nil {
		return wire.RemoteAgentResponse{}, err
	}
	var resp wire.RemoteAgentResponse
	if err := rf.Decode(&resp); err != nil {
		return wire.RemoteAgentResponse{}, err
	}
	return resp, nil
}

// RemoteList 发起「列出自有机群」的跨机调用，阻塞等回投响应。
//
// 复用 remoteInitiator 生成请求 ID，
// 上行 remote.list.request、按 reqID 等 relay 直接据 registry+owner 回的 remote.list.response。只读免门，
// relay 不路由到别的 daemon（见 relay handleRemoteListRequest）。
//
//	返回：relay 回投的 RemoteListResponse（自有机群列表）+ 传输层 error（未连 relay / ctx 取消 / 安全网超时）。
//
// 签名（供 MCP endpoint 对接）：
//
//	func (l *RelayLink) RemoteList(ctx context.Context) (wire.RemoteListResponse, error)
func (l *RelayLink) RemoteList(ctx context.Context) (wire.RemoteListResponse, error) {
	req := wire.RemoteListRequest{
		ReqID:           uuid.NewString(),
		OriginMachineID: l.cfg.MachineID, // relay 以连接登记身份为准，此处自报仅便于审计留证
	}
	f, err := wire.NewFrame(wire.TypeRemoteListRequest, req)
	if err != nil {
		return wire.RemoteListResponse{}, err
	}
	rf, err := l.awaitRemoteResponseOrReset(ctx, req.ReqID, f, remoteListInitiateCap, l.remoteConnectionGeneration())
	if err != nil {
		return wire.RemoteListResponse{}, err
	}
	var resp wire.RemoteListResponse
	if err := rf.Decode(&resp); err != nil {
		return wire.RemoteListResponse{}, err
	}
	return resp, nil
}

// ActionCall invokes a relay-local action coordinator method for the MCP-bound session.
// The daemon deliberately does not accept a project id or role: those are resolved by relay.
//
// 发帧前从内部方法名构造正名。
func (l *RelayLink) ActionCall(
	ctx context.Context,
	sessionID, method string,
	arguments json.RawMessage,
) (wire.ActionToolResponse, error) {
	wireMethod := sessiontools.Canonical(method)
	req := wire.ActionToolRequest{
		ReqID: uuid.NewString(), SessionID: sessionID, Method: wireMethod, Arguments: arguments,
	}
	f, err := wire.NewFrame(wire.TypeActionToolRequest, req)
	if err != nil {
		return wire.ActionToolResponse{}, err
	}
	var rf wire.Frame
	if actionCallResetOnDrop(method) {
		rf, err = l.awaitRemoteResponseOrReset(ctx, req.ReqID, f, actionCallWaitCap(method), l.remoteConnectionGeneration())
	} else {
		rf, err = l.awaitRemoteResponse(ctx, req.ReqID, f, actionCallWaitCap(method), wireMethod)
	}
	if err != nil {
		return wire.ActionToolResponse{}, err
	}
	var response wire.ActionToolResponse
	if err := rf.Decode(&response); err != nil {
		return wire.ActionToolResponse{}, err
	}
	if response.ReqID != req.ReqID || response.SessionID != sessionID {
		return wire.ActionToolResponse{}, errors.New("action tool response identity mismatch")
	}
	return response, nil
}

// actionCallResetOnDrop 标出只读的长等待方法：连接一断就该立刻返回让调用方续等。会产生副作用的调用不在此列——
// 它们断线时结果未知，照旧等到上限，免得调用方以为没做而重做一遍。
func actionCallResetOnDrop(method string) bool {
	switch method {
	case sessiontools.MethodWaitEvents, "kite_list_member_events", actionMethodWaitInbox,
		wire.MethodConversationToolsList, wire.MethodMCPServicesList, actionMethodIdentity:
		return true
	}
	return false
}

func (l *RelayLink) remoteConnectionGeneration() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.tunDone == nil {
		return 0
	}
	return l.connectionGen
}

// awaitRemoteResponseOrReset enqueues on the connection that owns the registration.
func (l *RelayLink) awaitRemoteResponseOrReset(ctx context.Context, reqID string, f wire.Frame, safetyCap time.Duration, gen uint64) (wire.Frame, error) {
	if gen == 0 {
		return wire.Frame{}, errRelayNotConnected
	}
	l.mu.Lock()
	connDone := l.tunDone
	if connDone == nil || l.connectionGen != gen {
		l.mu.Unlock()
		return wire.Frame{}, errRelayConnectionReset
	}
	ch := l.remote.register(reqID)
	l.mu.Unlock()
	defer l.remote.unregister(reqID)
	switch l.enqueueOrdinaryJSONForGeneration(f, gen, secretExitOrdinaryJSON).status {
	case 0:
		return wire.Frame{}, errRelayConnectionReset
	case 2:
		return wire.Frame{}, errRelayNotConnected
	}
	waitCtx, cancel := context.WithTimeout(ctx, safetyCap)
	defer cancel()
	select {
	case rf := <-ch:
		select {
		case <-connDone:
			return wire.Frame{}, errRelayConnectionReset
		default:
			return rf, nil
		}
	case <-connDone:
		return wire.Frame{}, errRelayConnectionReset
	case <-waitCtx.Done():
		return wire.Frame{}, waitCtx.Err()
	case <-l.ctx.Done():
		return wire.Frame{}, l.ctx.Err()
	}
}

// actionCallWaitCap 是一次 ActionCall 在 daemon 侧的等待上限：长轮询类方法要比 relay 那一侧的等待上限多出
// 网络余量，否则 relay 还在合法地等，daemon 先把调用判成超时。
func actionCallWaitCap(method string) time.Duration {
	switch method {
	case wire.MethodMCPServicesCall:
		return 80 * time.Second
	case sessiontools.CheckAgentReadiness:
		return readinessToolWait()
	case "at_finish_attachment":
		return wire.FileTransferTimeout + 30*time.Second
	case "kite_finish_storage_upload":
		return 10*time.Minute + 30*time.Second
	case actionMethodWaitInbox:
		return actionInboxWaitInitiateCap
	case sessiontools.GroupWait:
		return sessiontools.WaitEventsRemoteMax + 30*time.Second
	case sessiontools.MethodWaitEvents, "kite_list_member_events":
		// wait_events：relay 最多等 9 分钟，到点返回 timedOut 与续等游标。
		return sessiontools.WaitEventsLocalMax + 30*time.Second
	}
	return actionToolInitiateCap
}

// remoteAttachInitiateCap 是 request_attach 发起方的等待上限：relay 生成待审批请求后
// **秒回 pending**（不等用户批准，批准后 agent 重试 run_remote_shell 即命中 grant），故给 30s 兜底即可。
var remoteAttachInitiateCap = 30 * time.Second

// RequestAttach 发起「主动请求接入某自有机」的跨机调用：agent 请求 kite 授权它接管目标机
// 的 shell/agent；relay owner 强校验后生成一条**待审批**接入请求（不自动放行），推给用户在控制台批准。
// 批准后 relay 装 blanket grant，agent 重试其 run_remote_shell/agent 即自动放行。
//
// 返回：relay 回投的 AttachRequestResult（Status=pending/denied/error）+ 传输层 error（同 RemoteExec 语义）。
func (l *RelayLink) RequestAttach(ctx context.Context, target, mode, kind, root, agent, reason string) (wire.AttachRequestResult, error) {
	req := wire.AttachRequest{
		ReqID:           uuid.NewString(),
		OriginMachineID: l.cfg.MachineID, // relay 以连接登记身份为准，此处自报仅便于审计留证
		TargetMachineID: target,
		Mode:            mode,
		Kind:            kind,
		Root:            root,
		Agent:           agent,
		Reason:          reason,
	}
	f, err := wire.NewFrame(wire.TypeAttachRequest, req)
	if err != nil {
		return wire.AttachRequestResult{}, err
	}
	rf, err := l.awaitRemoteResponse(ctx, req.ReqID, f, remoteAttachInitiateCap, string(f.Type))
	if err != nil {
		return wire.AttachRequestResult{}, err
	}
	var resp wire.AttachRequestResult
	if err := rf.Decode(&resp); err != nil {
		return wire.AttachRequestResult{}, err
	}
	return resp, nil
}

// reviewInitiateSlack 是评审发起方在用户答复窗之外多等的**小网络余量**（等 relay 把恰好卡在窗口末尾
// 的答复回投过来）。权威超时是 agent 指定的评审窗（req.TimeoutMs）——relay 不主动回超时，故 daemon 侧
// 等满「评审窗 + 余量」即诚实超时。余量取小值（数秒），不喧宾夺主把 3s 的评审窗撑成十几秒。
var reviewInitiateSlack = 5 * time.Second

// RequestReview 发起「请真实用户评审并等答复」调用：上行 review.request →
// relay 落 pending + 推送用户 → 阻塞等 review.response 回流。等待窗 = req.TimeoutMs + 余量（daemon 侧
// 权威超时）。超时/取消时 best-effort 上行 review.cancel 让 relay 清 pending + web 收卡（不留幽灵卡），
// 并返回原错误——调用方（MCP 工具面）据此渲染诚实超时文案，**绝不默认放行**（红线 G1）。
//
// req.Persistent=true 时是一条持久待决项，走 awaitPersistentReview：等待窗到点**不撤销**，
// 返回 Status=pending（不是错误）；编号以 dc_ 开头（即 decisionId）。
func (l *RelayLink) RequestReview(ctx context.Context, req wire.ReviewRequest) (wire.ReviewAnswer, error) {
	if req.ReqID == "" {
		req.ReqID = uuid.NewString()
		if req.Persistent {
			req.ReqID = reviewDecisionIDPrefix + req.ReqID
		}
	}
	req.MachineID = l.cfg.MachineID // relay 会以连接登记身份为准复核，此处自报仅便于审计留证
	f, err := wire.NewFrame(wire.TypeReviewRequest, req)
	if err != nil {
		return wire.ReviewAnswer{}, err
	}
	waitCap := time.Duration(req.TimeoutMs)*time.Millisecond + reviewInitiateSlack
	if req.Persistent {
		return l.awaitPersistentReview(ctx, req, f, waitCap)
	}
	rf, err := l.awaitRemoteResponse(ctx, req.ReqID, f, waitCap, string(f.Type))
	if err != nil {
		// 超时 / 取消：撤销 relay 侧 pending（best-effort——emit 断连丢弃无害，relay 侧另有惰性过期兜底）。
		if cf, cerr := wire.NewFrame(wire.TypeReviewCancel, wire.ReviewCancel{
			ReqID: req.ReqID, Reason: "timeout",
		}); cerr == nil {
			l.emit(cf)
		}
		return wire.ReviewAnswer{}, err
	}
	var ans wire.ReviewAnswer
	if err := rf.Decode(&ans); err != nil {
		return wire.ReviewAnswer{}, err
	}
	// relay 明说「没送到人手上」：当错误交给调用方，绝不当成答复。
	if strings.TrimSpace(ans.Error) != "" {
		return wire.ReviewAnswer{}, errors.New(ans.Error)
	}
	return ans, nil
}

// awaitRemoteResponse 登记 reqID → 上行请求帧 → 等回投响应（reqID 关联 + ctx / 本地安全网 / daemon 关停三重退出）。
// 未连 relay 立即诚实 error（不 hang）。返回原始响应帧供各调用方解码成对应结构。
func (l *RelayLink) awaitRemoteResponse(ctx context.Context, reqID string, f wire.Frame, safetyCap time.Duration, label string) (wire.Frame, error) {
	ch := l.remote.register(reqID)
	defer l.remote.unregister(reqID)

	if !l.trySend(f) {
		return wire.Frame{}, errRelayNotConnected
	}

	waitCtx, cancel := context.WithTimeout(ctx, safetyCap)
	defer cancel()
	select {
	case rf := <-ch:
		return rf, nil
	case <-waitCtx.Done():
		l.log.Warn("跨机请求等待响应超时 / 取消", zap.String("reqId", reqID), zap.String("type", string(f.Type)), zap.String("method", label), zap.Error(waitCtx.Err()))
		return wire.Frame{}, waitCtx.Err()
	case <-l.ctx.Done():
		return wire.Frame{}, l.ctx.Err()
	}
}

// trySend 非阻塞地把一帧写进当前连接的 JSON 发送队列：未连（send==nil）/ 队列满 → 返回 false（供发起方
// 据此诚实 error，区别于 emit 的「静默丢弃 + 仅队列满时告警」）。
func (l *RelayLink) trySend(f wire.Frame) bool {
	return l.enqueueOrdinaryJSON(f) == 1
}

// AskToShowDebugPage 替 agent 向用户转告「想让你看一眼这个端口的调试页」并等回执。
//
// 一问一答：带 reqId 上行，relay 处理完回 debug.tunnel.request.result。等待有上限——用户什么时候点开
// 是用户的事，这里等的只是「relay 收到并处置了」这一步，几秒内必有下落。
func (l *RelayLink) AskToShowDebugPage(ctx context.Context, sessionID string, req wire.DebugTunnelRequest) (wire.DebugTunnelRequestResult, error) {
	req.ReqID = uuid.NewString()
	req.SessionID = sessionID
	f, err := wire.NewFrame(wire.TypeDebugTunnelRequest, req)
	if err != nil {
		return wire.DebugTunnelRequestResult{}, err
	}
	rf, err := l.awaitRemoteResponse(ctx, req.ReqID, f, askToShowWaitCap, string(f.Type))
	if err != nil {
		return wire.DebugTunnelRequestResult{}, err
	}
	var res wire.DebugTunnelRequestResult
	if err := rf.Decode(&res); err != nil {
		return wire.DebugTunnelRequestResult{}, err
	}
	return res, nil
}
