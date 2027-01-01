package relay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

// handleWebConnect 是 web 控制台订阅 / 下命令的 WS 端点。
//
//	GET /v1/web/connect
//
// 上行（relay→web）：fleet/approval 快照 + agent 事件流。
// 下行（web→relay）：session.prompt / session.stop / permission.response。
//
// Origin 白名单校验防 CSRF/跨站滥用（[architecture ]）；鉴权用 account JWT（EdDSA 验签 +
// aud/iss/exp 校验），actor = JWT sub。浏览器 WS 不能设 Authorization 头，故 WS 升级走 resolveWebActorWS
// （额外接受 ?token= query； 该 query 通道仅限此处，HTTP REST 一律 header-only）。
// 无效 / 缺失 token 在真校验模式下拒接。
func (a *App) handleWebConnect(c *gin.Context) {
	// 先鉴权再升级：失败直接 HTTP 401，不进入 WS。
	id, err := a.resolveWebIdentityWS(c)
	if err != nil {
		// [C1] 非网页的登录票（daemon 设备流登录票）握手即拒，一帧都进不来。不在读循环里按帧判：
		// 二进制终端输入、history、term.watch 等在 handleWebCommandCtx 之前就地处理，入口门挡不住。
		if errors.Is(err, ErrNonWebLogin) {
			denyNonWebLogin(c)
			return
		}
		// JWKS 断供 → 503 可重试（同 webAuth 中间件）：web 重连逻辑收 503 会退避
		// 重试，收 401 则可能判登录态失效——基础设施故障绝不冒充凭证无效。
		if errors.Is(err, ErrAuthUnavailable) {
			a.log.Warn("relay: web ws 鉴权后端不可用（JWKS 断供，非 token 无效）", zap.Error(err))
			c.Header("Retry-After", "5")
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "auth_unavailable"})
			return
		}
		a.log.Debug("web ws 鉴权失败", zap.Error(err))
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	actor := id.Actor
	// WS 连接级 scope 门（连接级受理，帧级授权靠既有 owner/session 守门）：delegated 短票须携
	// kite:ws.connect 才能开这条控制流；缺 → 升级前 403（非 delegated 的 account 面不受此门，零回归）。
	if id.IsDelegated() && !hasScope(id.Scopes, scopeWSConnect) {
		a.audit.Log(AuditEntry{
			Kind: AuditScopeDenied, Actor: actor, SourceIP: c.ClientIP(), UA: c.Request.UserAgent(),
			Target: scopeWSConnect, Result: "denied", Detail: "missing-scope: WS /v1/web/connect",
			AuthMode: "delegated", Scopes: id.Scopes,
		})
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "forbidden", "requiredScope": scopeWSConnect})
		return
	}

	upgrader := websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		CheckOrigin:     a.checkWebOrigin,
		// permessage-deflate 协商：浏览器原生支持 → 压 relay→web 终端镜像出向流量（计费大头）。
		EnableCompression: a.cfg.WSCompression,
	}
	ws, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		a.log.Debug("web ws 升级失败", zap.Error(err))
		return
	}
	if a.cfg.WSCompression {
		enableWSCompression(ws)
	}
	conn := newWSConn(ws, a.log)
	conn.observeWebQueue = true
	// 二进制 PTY 子流协商：web 在连接 query 带 termBinary=1 即启用——relay 把该连接的
	// PTY output 直发二进制（去 base64）、收 web 二进制 input 转发。浏览器 WS 不能设自定义头，故走 query。
	// 未带（默认）→ 维持 base64 over JSON（零回归，web 两路都能收）。须在 prepareRead 前置（放宽读上限）。
	conn.termBinary = webWantsBinary(c)
	conn.agentRuntimeView = webWantsAgentRuntime(c)
	// 网页传入 sessionPaging=1 时接收精简快照。未传入的客户端（如旧网页和手机应用）接收完整会话列表。
	conn.sessionPaging = webWantsSessionPaging(c)
	conn.fleetDelta = a.cfg.FleetDelta && webWantsFleetDelta(c)
	// 端到端流控声明：web 带 termAck=1 即启用在途封顶能力（该会话收到首个 term.ack
	// 才真正封顶）；未带 / 上限配 ≤0 → 全量转发（旧 web 零回归）。
	if webWantsTermAck(c) {
		conn.ackCap = a.cfg.TermInflightMax
	}
	conn.prepareRead()
	// 记下这条连接的已验签身份，供多租定向广播 / 快照过滤。
	conn.actor = actor
	conn.appEventsCap = webWantsCap(c, wire.CapAppEventsV1)
	conn.groupsCap = webWantsCap(c, wire.CapGroupsV1)
	conn.legacyConv = webReadsLegacyConv(c)
	conn.botsCap = a.botsEnabled() && webWantsCap(c, wire.CapBotsV1)
	conn.notifyRules = a.noticeRules
	conn.notifySessionCategory = wantsSessionNotifications(c)
	// 待看记录的 decision.updated 帧只发给声明了 caps=decision-kinds 的网页（旧标签页看不懂 kind=view 的帧，会画出问题为空的怪卡）。
	// 委托短票另须持有 fleet.read（与 /debug-asks 同档），否则连这类帧也不发。
	conn.delegated = id.IsDelegated()
	// 替经用户确认的帧（改条件申请的同意 / 不同意）只认这一位。daemon 登录票在上面握手时已拒，这里是纵深。
	conn.userWeb = a.isUserWebIdentity(id)
	conn.decisionApp = a.appDecisionIdentity(id, scopeApprovalsRead)
	conn.appWrite = conn.decisionApp && hasScope(id.Scopes, scopeSessionsWrite)
	conn.deviceConfirmCap = webWantsCap(c, wire.CapDeviceConfirmV1)
	conn.decisionKinds = wantsDecisionKinds(c) && (!id.IsDelegated() || hasScope(id.Scopes, scopeFleetRead))
	// 捕获来源 IP / UA，供本连接下行命令审计透传（移动 / 微信 UA 可辨）。
	conn.sourceIP = c.ClientIP()
	conn.ua = c.Request.UserAgent()
	// 新 web 声明 termWatch=1 时，在 addWeb **之前**把 watch 初值设为空集。
	// 否则未收到首个 term.watch 的极短窗口会按 legacy fail-open 观看全部会话，
	// viewers.syncAll 会短暂唤醒所有 daemon 上推，JSON 回落还可灌控制队列。
	if webDeclaresTermWatch(c) {
		conn.setTermWatch(nil)
	}
	if conn.termBinary {
		a.log.Info("web 启用二进制 PTY 子流", zap.String("actor", actor))
	}

	a.hub.addWeb(conn)
	if a.webOpGate().Allowed(c.Request.Context(), actor) != nil {
		conn.close()
		a.hub.removeWeb(conn)
		a.dropConvWaiter(conn)
		return
	}
	go conn.writePump()
	done := make(chan struct{})
	go a.greetWeb(conn, id, done)
	_ = conn.ws.SetReadDeadline(time.Now().Add(pongWait))
	a.log.Info("web 接入", zap.Int("webCount", a.hub.WebCount()))

	for {
		mt, data, err := conn.ws.ReadMessage()
		if err != nil {
			break
		}
		if mt == websocket.BinaryMessage {
			// PTY input 二进制帧：解头取 sessionId、owner 守门后路由给 daemon（按键流不落 audit，
			// 同 JSON term.input；操作审计在 session.start/kill 已覆盖「谁开了哪个 TUI」）。
			a.handleWebBinary(actor, conn, data)
			continue
		}
		var f wire.Frame
		if json.Unmarshal(data, &f) != nil {
			continue
		}
		if f.Type == wire.TypeTermInput || f.Type == wire.TypeSessionPrompt {
			activeAccounts.Observe(actor)
		}
		// 历史回灌只回当前这条 web 连接（不广播）；其余命令走通用路由。
		if f.Type == wire.TypeSessionHistoryWindowRequest {
			a.sendHistoryWindow(conn, f)
			continue
		}
		if f.Type == wire.TypeSessionHistoryRequest {
			a.sendHistory(conn, f)
			continue
		}
		// PTY watch 门控声明：连接级状态就地受理，不进通用命令路由。无需守门——
		// watch 只**收窄**本连接可收的 PTY 流（owner/scope 可见性守门仍在 BroadcastPTYOutput 的 allow 层）。
		if f.Type == wire.TypeTermWatch {
			var tw wire.TermWatch
			if f.Decode(&tw) == nil {
				conn.setTermWatch(tw.SessionIDs)
				// 切会话 = 观众在会话间转移：老会话可能失去最后一个观众（停上推）、
				// 新会话可能获得第一个（恢复 + 补屏）。故全量重算，不只算声明集里那几个。
				go a.viewers.syncAll()
			}
			continue
		}
		if f.Type == wire.TypeConvWatch {
			a.handleConvWatch(conn, f)
			continue
		}
		// 终端消费确认（端到端流控）：连接级账本就地受理。无需守门——ack 只**收窄**
		// 本连接可收的 PTY 流（在途封顶），不放大任何可见性；伪造/越权 sessionId 的 ack 至多让本连接
		// 自己的账本多一条无对应流的条目，无跨租影响。
		if f.Type == wire.TypeTermAck {
			var ta wire.TermAck
			if f.Decode(&ta) == nil {
				conn.noteTermAck(ta.SessionID, ta.Seq)
			}
			continue
		}
		if a.handleAdminWebFrame(c.Request.Context(), id, conn, f) {
			if f.Type == wire.TypeAdminInput {
				clear(data)
			}
			continue
		}
		// 通知回执：网页说「这条 notification.new 我收到了」。连接级就地受理、不进通用路由。
		// 只认本连接的 actor：回执按账号对账，别人的通知编号回执了也不会算到别人头上。
		if f.Type == wire.TypeNotificationReceived {
			var nr wire.NotificationReceived
			if f.Decode(&nr) == nil {
				a.noteNotificationReceived(actor, nr)
			}
			continue
		}
		// 待看记录的真实展示回执（第二步数据合并）：只接受非委托的网页登录连接；只收 vw_，别的编号静默忽略。
		if f.Type == wire.TypeInboxSurfaced {
			var is wire.InboxSurfaced
			if !id.IsDelegated() && f.Decode(&is) == nil {
				a.noteInboxSurfaced(actor, is.ID)
			}
			continue
		}
		// 保险丝：请求快照 = 隐式观看该会话——即使 term.watch 帧异常，也不让终端
		// 落入「快照有、live 流被门控拦死」的静默冻结。不 continue：请求照走通用路由转发 daemon。
		if f.Type == wire.TypeTermSnapshotReq {
			var req wire.TermSnapshotRequest
			if f.Decode(&req) == nil {
				conn.addTermWatch(req.SessionID)
			}
		}
		a.handleWebCommandCtx(actor, conn.sourceIP, conn.ua, conn, f)
	}

	a.adminRunsOnWebDisconnect(id, conn)
	conn.close()
	a.hub.removeWeb(conn)
	a.dropConvWaiter(conn)
	// 连接走了 → 某些会话可能「有观众→无观众」（关网页的主场景）→ 通知 daemon 停上推。
	// 须在 removeWeb 之后：判据要看到「这条连接已不在册」的 hub。
	go a.viewers.syncAll()
	a.dropInputOrigins(conn)
	a.fileReqs.dropConn(conn) // 连接断开即清其在途文件请求登记，及时回收内存（不等 10min TTL）
	for _, watch := range conn.fileTreeWatches {
		a.unwatchFileTree(watch)
	}
	a.agentQuotaReqs.dropConn(conn) // 额度响应只服务原请求连接的存活期；断开即撤 pending，不收迟到/重放帧
	<-done
	if a.notifyCenter != nil {
		a.notifyCenter.DisconnectWeb(actor)
	}
	// 连接审计：web 连接断开落 web.disconnect。 同标注 delegated 来源。
	a.observeJourney("web_disconnected", actor, "", "", "", "completed", "")
	logoutEntry := AuditEntry{Kind: AuditWebDisconnect, Actor: actor, SourceIP: conn.sourceIP, UA: conn.ua, Result: "ok"}
	annotateDelegated(&logoutEntry, id)
	a.audit.Log(logoutEntry)
	a.log.Info("web 断开", zap.Int("webCount", a.hub.WebCount()))
}

func (a *App) greetWeb(conn *wsConn, id Identity, done chan<- struct{}) {
	defer close(done)
	if a.notifyCenter != nil {
		a.notifyCenter.ConnectWeb(id.Actor)
	}
	if !conn.closedNow() {
		a.pushSnapshots(conn)
	}
	// 重连时补发网页版本和最低兼容版本，以及停在选项菜单上的会话。
	if !conn.closedNow() {
		a.pushWebVersion(conn)
	}
	if !conn.closedNow() {
		a.pushSessionMenus(conn)
	}
	if !conn.closedNow() {
		go a.viewers.syncAll()
	}
	// 即使网页已断开，接入旅程与审计也要先于断开记录。
	a.observeJourney("web_connected", id.Actor, "", "", "", "completed", "")
	entry := AuditEntry{Kind: AuditWebConnect, Actor: id.Actor, SourceIP: conn.sourceIP, UA: conn.ua, Result: "ok"}
	annotateDelegated(&entry, id)
	a.audit.Log(entry)
}

func (a *App) handleAdminWebFrame(ctx context.Context, id Identity, conn *wsConn, f wire.Frame) bool {
	switch f.Type {
	case wire.TypeAdminOpen:
		var req wire.AdminOpen
		if f.Decode(&req) == nil {
			code := a.openAdminRun(ctx, id, conn, req)
			sendAdminToWeb(conn, wire.TypeAdminOpenResult, wire.AdminOpenResult{RequestID: req.RequestID, RunID: req.RunID, OK: code == "", Code: code})
		}
	case wire.TypeAdminInput:
		a.relayAdminInput(id, conn, f)
	case wire.TypeAdminResize:
		a.relayAdminResize(id, conn, f)
	case wire.TypeAdminClose:
		var req wire.AdminClose
		if f.Decode(&req) == nil {
			a.closeAdminViewer(id, conn, req.RunID)
		}
	default:
		return false
	}
	return true
}

// wantsDecisionKinds 报告 web 连接是否声明认得待看记录（query caps 里含 decision-kinds，逗号分隔）。
func wantsDecisionKinds(c *gin.Context) bool {
	return webWantsCap(c, "decision-kinds")
}

func webWantsCap(c *gin.Context, name string) bool {
	for _, v := range strings.Split(c.Query("caps"), ",") {
		if strings.TrimSpace(v) == name {
			return true
		}
	}
	return false
}

// webReadsLegacyConv 报告这条连接是否只会旧的对话读法：首屏就是电脑端的整窗，纪元与实时增量同源。
// 新读法由客户端在 caps 里声明 conv.stored.v1。兼容分支为已装机的旧版 iOS / Android 应用（从不带 caps）
// 而留，待这些版本退出支持后连同 conn.legacyConv 一起删除。
// compat: T-29 (scripts/guards/transitions.md)
func webReadsLegacyConv(c *gin.Context) bool {
	if webWantsCap(c, wire.ConvFeatureStoredV1) {
		return false
	}
	// compat: T-31 (scripts/guards/transitions.md)，条件与到期版本见台账。
	// 0.49.17 之前加载、还没刷新的网页已经会新读法，但只声明过下面三项。
	return !(wantsDecisionKinds(c) && webWantsCap(c, wire.CapGroupsV1) && webWantsCap(c, wire.CapBotsV1))
}

// webWantsSessionPaging 报告 web 连接是否声明会话分页能力：query sessionPaging=1/true。
func webWantsSessionPaging(c *gin.Context) bool {
	v := strings.TrimSpace(c.Query("sessionPaging"))
	return v == "1" || strings.EqualFold(v, "true")
}

func webWantsFleetDelta(c *gin.Context) bool {
	v := strings.TrimSpace(c.Query("fleetDelta"))
	return v == "1" || strings.EqualFold(v, "true")
}

// webWantsBinary 报告 web 连接是否请求启用二进制 PTY 子流：query termBinary=1/true。
func webWantsBinary(c *gin.Context) bool {
	v := strings.TrimSpace(c.Query("termBinary"))
	return v == "1" || strings.EqualFold(v, "true")
}

// webWantsTermAck 报告 web 连接是否声明终端消费确认能力（端到端流控）：query termAck=1/true。
func webWantsTermAck(c *gin.Context) bool {
	v := strings.TrimSpace(c.Query("termAck"))
	return v == "1" || strings.EqualFold(v, "true")
}

func webDeclaresTermWatch(c *gin.Context) bool {
	v := strings.TrimSpace(c.Query("termWatch"))
	return v == "1" || strings.EqualFold(v, "true")
}

// handleWebBinary 处理 web 上行的一条二进制 PTY input 帧：解头取 sessionId，按 sessionId
// 反查机器 + owner 守门后路由给 daemon。守门**与 JSON term.input 路完全一致**（ownsMachine + denyCrossTenant）。
// 输入并进该机器连接的输入槽，写出时按 daemon 协商的格式选二进制子流或回落 base64 over JSON term.input。
// origin 是发起这条输入的连接：失败回执只回给它；没有连接可回（测试直调）时传 nil。
func (a *App) handleWebBinary(actor string, origin *wsConn, data []byte) {
	_, finish, admissionErr := a.webOpGate().Admit(schedule.WithSource(context.Background(), "frame:term.input"), actor)
	if admissionErr != nil {
		return
	}
	defer finish()

	sessionID, payload, err := wire.DecodeTermInputBinary(data)
	if err != nil || sessionID == "" {
		a.log.Debug("relay: 丢弃非法 web 二进制 input 帧", zap.String("actor", actor))
		return
	}
	if a.isHostedTerminal(sessionID) {
		if origin == nil || origin.IsUserWeb() && origin.Actor() == actor {
			_ = a.writeHostedTerminal(actor, sessionID, payload)
		}
		return
	}
	machineID, ok := a.sessions.MachineOf(sessionID)
	if !ok {
		return
	}
	if !a.ownsMachine(actor, machineID) {
		a.denyCrossTenant(actor, machineID, sessionID, "term.input")
		return
	}
	a.inputOrigins.note(sessionID, origin)
	// 会话级 scope：二进制按键写主漏点——grantee 不得对 grant 外会话写 PTY 输入
	// （与 WS-2 的 handleDaemonBinary 直播闸对称，二进制读写两路同收口）。
	if !a.sessionAccessibleTo(actor, sessionID) {
		a.denyCrossTenant(actor, machineID, sessionID, "term.input")
		return
	}
	if !a.activeSessionExecutionAllowed(actor, sessionID, "term.input.binary") {
		return
	}
	// 到期锁输入（二进制按键主路）：owner 订阅 expired → 丢弃 + 节流回 session.error 引导续费。
	// 置于 traffic.AddUp 前——被拒输入不计量。
	if !a.allowSessionInput(actor, machineID, sessionID) {
		return
	}
	activeAccounts.Observe(actor)
	a.noteUserInput(sessionID, payload) // 鉴权、执行态、到期锁都过了：用户在敲键（终端自动应答不算）
	// 独立 Enter 是真 TUI 的提交边界。起 turn 的输入强制用一条 JSON TermInput 下发，
	// generation 与 Enter 同帧；即使协商了 binary 也不能拆成 started+input 两个队列槽。
	if termInputStartsTurn(payload) && a.hub.DaemonOnline(machineID) && !a.termEnterJoinsRunningTurn(sessionID) {
		boundary, blocked, started := a.prepareUserTurnStartedReason(sessionID)
		if !started {
			a.emitTurnStartError(nil, sessionID, machineID, turnStartErrorCode(blocked))
			return
		}
		inputFrame, frameErr := wire.NewFrame(wire.TypeTermInput, wire.TermInput{
			SessionID:  sessionID,
			DataB64:    base64.StdEncoding.EncodeToString(payload),
			Generation: boundary.Generation,
		})
		if frameErr != nil {
			a.cancelTurnStarted(boundary)
			a.emitTurnStartError(nil, sessionID, machineID, "input_encode_failed")
			return
		}
		inputFrame.MachineID = machineID
		switch res := a.hub.SendInputJSONToDaemon(machineID, inputFrame); res {
		case inputQueued:
		case inputFull:
			// 队列满被拒：和「机器不在线」分开报，只告诉发起的这一页。
			a.cancelTurnStarted(boundary)
			a.replyLimitedTermInput(origin, sessionID, res.code())
			return
		default:
			a.cancelTurnStarted(boundary)
			a.emitTurnStartError(nil, sessionID, machineID, "machine_offline")
			return
		}
		a.traffic.AddUp(sessionID, machineID, len(payload))
		return
	}
	// 流量计量（计价底座）：上行主路（用户输入字节，一般远小于下行）。
	a.traffic.AddUp(sessionID, machineID, len(payload))
	switch res := a.hub.SendTermInputToDaemon(machineID, sessionID, payload, origin); res {
	case inputQueued:
	case inputFull:
		a.replyLimitedTermInput(origin, sessionID, res.code())
	default:
		a.noteBinaryInputOffline(machineID)
		a.replyLimitedTermInput(origin, sessionID, res.code())
	}
}

// termInputStartsTurn 只认独立提交键，避免 bracketed paste / 普通多行文本里的换行误开新 generation。
func termInputStartsTurn(data []byte) bool {
	return (len(data) == 1 && (data[0] == '\r' || data[0] == '\n')) ||
		(len(data) == 2 && data[0] == '\r' && data[1] == '\n')
}

func termInputStartsTurnB64(dataB64 string) bool {
	data, err := base64.StdEncoding.DecodeString(dataB64)
	return err == nil && termInputStartsTurn(data)
}

// resolveWebActor 校验 **HTTP** web 请求的 account JWT，返回 actor（account 用户 ID = JWT sub）。
//
//   - 真校验模式（配了 JWKS URL）：仅从 **Authorization: Bearer** 取 token（HTTP 不认 ?token= query，
//     防 JWT 落 nginx access log / 浏览器历史 / Referer），EdDSA 验签 + aud/iss/exp 校验通过则 actor=sub；
//     缺失 / 无效 token 返回错误（拒接）。
//   - dev 逃生模式（未配 JWKS 且 KITE_RELAY_DEV_ALLOW_NO_WEB_AUTH=true，仅 !prod）：
//     不校验，actor 退回 X-Kite-User header（缺省 "web"）。
//   - 既未配 JWKS 又未开逃生：直接拒（默认安全，红线：不裸放行）。
func (a *App) resolveWebActor(c *gin.Context) (string, error) {
	// webAuth already verified this request. Rechecking can turn a transient
	// backend failure between middleware and handler into an incorrect 401.
	if value, ok := c.Get("identity"); ok {
		if id, ok := value.(Identity); ok && id.Actor != "" {
			return id.Actor, nil
		}
	}
	return a.resolveWebActorWithToken(c, bearerToken(c.Request))
}

// resolveWebActorWithToken 是 resolveWebActor 的底层实现，token 由调用方按通道（HTTP / WS）取。
// WS 升级路径改走 resolveWebIdentityWS（需 delegated + scope）；HTTP REST 一律 header-only。
func (a *App) resolveWebActorWithToken(c *gin.Context, token string) (string, error) {
	id, err := a.resolveWebIdentityWithToken(c, token)
	return id.Actor, err
}

// resolveWebIdentity / resolveWebIdentityWS / resolveWebIdentityWithToken：与 resolveWebActor* 同路，
// 但返回完整已验签 Identity（actor + aud + scope + delegated 标记），供 webAuth / handleWebConnect 做 scope 门。
// resolveWebActor* = 这三者 .Actor 的便捷封装（保既有 30+ 直接调用点签名不变）。
// ctxKeyAllowDevicePreflight 由 allowDevicePreflightToken 写入：本次请求允许使用设备接入预检短票。
const (
	ctxKeyAllowDevicePreflight = ext.CtxKeyAllowDevicePreflight
	ctxKeyAllowLegacyDaemon    = ext.CtxKeyAllowLegacyDaemon
)

// allowDevicePreflightToken 只挂在 /v1/machines/enroll/preflight：平台在设备码批准时签的预检短票
// （token_kind=device_preflight）只在这一条路由被接受，其它路由一律按普通验票拒收。
// allowLegacyDaemonTicket 只挂在入册路由（enroll / enroll/preflight）：过渡期平台把 kite-daemon 登记成 third_party，
// 它的登录票只在这两条路由被接受（见 account_jwt_legacy.go）。
func allowLegacyDaemonTicket() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set(ctxKeyAllowLegacyDaemon, true)
		c.Next()
	}
}

func allowDevicePreflightToken() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set(ctxKeyAllowDevicePreflight, true)
		c.Next()
	}
}

func (a *App) resolveWebIdentity(c *gin.Context) (Identity, error) {
	return a.resolveWebIdentityWithToken(c, bearerToken(c.Request))
}

func (a *App) resolveWebIdentityWS(c *gin.Context) (Identity, error) {
	return a.resolveWebIdentityWithToken(c, wsToken(c))
}

func (a *App) resolveWebIdentityWithToken(c *gin.Context, token string) (Identity, error) {
	if a.webAuthn.Enabled() {
		ctx := c.Request.Context()
		if a.delegatedPolicy != nil {
			ctx = a.delegatedPolicy.VerificationContext(c)
		}
		id, err := a.webAuthn.VerifyIdentity(ctx, token)
		if err != nil {
			return id, err
		}
		// [C1] 请求入口的账号票都在这里验，门也只放这里：webAuth、网页 WS 握手、resolveWebActor 的回落以及以后
		// 新加的请求入口都自动带上它。非网页的登录票除了 allowDaemonLogin 声明过的路由一律不收。
		// 例外只有桌面语音（desktop_voice.go）对已建立连接的周期复验：那张票在建连时已经过这道门，复验只看它还有没有效。
		if a.loginNotAllowedHere(c, id) {
			a.auditNonWebLogin(c, id)
			return Identity{}, ErrNonWebLogin
		}
		if err := a.webOpGate().Allowed(ctx, id.Actor); err != nil {
			return Identity{}, err
		}
		return id, nil
	}
	// 未启用真校验（dev 逃生）：actor 退回 X-Kite-User header，Delegated=false（不受 scope 门约束）。
	if a.cfg.DevAllowNoWebAuth && !a.cfg.IsProd() {
		actor := strings.TrimSpace(c.GetHeader("X-Kite-User"))
		if actor == "" {
			actor = "web"
		}
		if err := a.webOpGate().Allowed(c.Request.Context(), actor); err != nil {
			return Identity{}, err
		}
		return Identity{Actor: actor}, nil
	}
	return Identity{}, ErrWebTokenInvalid
}

// webBearerToken 取 **HTTP** web 端 token：仅 Authorization: Bearer（不再回落 ?token= query）。
// 用于 HTTP handler 内向下游服务转发同一身份的 JWT；HTTP 鉴权由 webAuth 在 header
// 缺失时已拒，故此处恒拿到 header token。
func webBearerToken(c *gin.Context) string {
	return ext.WebBearer(c)
}

// wsToken 取 WebSocket 升级握手的 token：Authorization: Bearer 优先，缺失回落 ?token= query（浏览器 WS 限制）。
// 仅 WS 升级路径使用。
func wsToken(c *gin.Context) string {
	if t := bearerToken(c.Request); t != "" {
		return t
	}
	return strings.TrimSpace(c.Query("token"))
}

// checkWebOrigin 按配置白名单校验 web Origin。
//   - 生产：必须命中 WebOrigins 白名单（红线：不反射任意 Origin）。
//   - 开发：DevAllowAnyOrigin 时放行（仅 !prod 生效，见 LoadConfig）。
//   - 无 Origin 头（非浏览器 / 同源工具）放行。
func (a *App) checkWebOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	if a.cfg.DevAllowAnyOrigin {
		return true
	}
	for _, o := range a.cfg.WebOrigins {
		if o == origin {
			return true
		}
	}
	return false
}

// 沿用已有 caps query 协商；旧标签页不声明，始终收到旧字段投影。
func webWantsAgentRuntime(c *gin.Context) bool {
	for _, cap := range strings.Split(c.Query("caps"), ",") {
		if strings.TrimSpace(cap) == wire.CapAgentRuntimeV1 {
			return true
		}
	}
	return false
}
