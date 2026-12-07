package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/ids"
)

const maxActionProjectBodyBytes = 256 << 10

// actionListTimeout 与 list_actions（userActionToolCall）同一个上限：两条入口读的是同一份投影，
// 网页这边却只给一半时间，慢一点的时候就只有网页读不出来（生产：同一账号 MCP 能读、网页 503）。
const actionListTimeout = 10 * time.Second

func (a *App) getActionProjects(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), actionListTimeout)
	defer cancel()
	query := ActionProjectPageQuery{Cursor: c.Query("cursor")}
	if raw := c.Query("limit"); raw != "" {
		query.Limit, err = strconv.Atoi(raw)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
			return
		}
	}
	if _, _, err := query.decode(); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	projection, err := a.buildActionListPageProjection(ctx, actor, query)
	if err != nil {
		a.respondActionRuntimeUnavailable(c, err)
		return
	}
	c.JSON(http.StatusOK, projection)
}

// respondActionRuntimeUnavailable 回 503 action_runtime_unavailable，并把**原因**记一条结构化日志。
//
// 🔴 此前这些分支只回码、不记错： 生产上行动列表间歇 503，nginx 只看得到「503、38 字节」，
// 是超时、连不上库还是某行读不出来，只能事后猜。日志只带路由、错误类别与错误原文（库 / 解码错误，
// 不含用户写的内容），不带请求体。
func (a *App) respondActionRuntimeUnavailable(c *gin.Context, err error) {
	a.respondActionError(c, http.StatusServiceUnavailable, "action_runtime_unavailable", err)
}

// respondActionError 回 {"error": code}，原因只进日志。
func (a *App) respondActionError(c *gin.Context, status int, code string, err error) {
	if a.log != nil {
		a.log.Warn("relay: 行动接口内部错误",
			zap.String("route", c.FullPath()),
			zap.String("method", c.Request.Method),
			zap.Int("status", status),
			zap.String("code", code),
			zap.String("cause", actionRuntimeErrorCause(err)),
			zap.Duration("elapsed", actionRequestElapsed(c)),
			zap.Error(err))
	}
	c.JSON(status, gin.H{"error": code})
}

// actionRuntimeErrorCause 把错误归成几类，日志里按类计数就能看出是不是超时。
func actionRuntimeErrorCause(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, errActionRuntimeInvalid):
		return "invalid_row"
	default:
		return "other"
	}
}

// actionRequestStartKey 由 markRequestStart 在进鉴权之前写入；拿不到时耗时记 0，不影响回包。
const actionRequestStartKey = "kite.requestStart"

// markRequestStart 记下请求进 relay 的时刻：鉴权与排队等库的时间都算在 503 日志的耗时里。
func markRequestStart() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set(actionRequestStartKey, time.Now())
		c.Next()
	}
}

func actionRequestElapsed(c *gin.Context) time.Duration {
	if v, ok := c.Get(actionRequestStartKey); ok {
		if start, ok := v.(time.Time); ok {
			return time.Since(start)
		}
	}
	return 0
}

// arrangingActionProjects 报出「已经开工、但领队的第一版安排还没落下来」的那些行动。
//
// 🔴 判据是 **running + 没有计划**，一个状态都不多认：
//   - `draft` 还没开工，领队根本没被问过，说成「正在安排」是编造；
//   - `waiting_decision` 是「等你回复」——第一版安排定不下来时它正停在那条问话上，
//     再写「正在安排」就是自相矛盾（左边那个点说等你，右边那行字说在忙）；
//   - `paused` / `waiting_resource` 各有各的说法，不该被这一句盖掉。
//
// 读不到计划时返回空名单：宁可少标一个，也不要把一场已经在派活的行动说成还一步都没开始。
func (a *App) arrangingActionProjects(
	ctx context.Context,
	owner string,
	projects []ActionProject,
) []string {
	out := make([]string, 0, len(projects))
	// 先按状态筛出候选，再去问「它们有没有安排」：一个用了很久的账号里，这一屏绝大多数行动
	// 早已进历史，它们既不可能被标成「正在安排」，也不该让这次查询把它们的计划一并读回来。
	// 一个候选都没有时连查询都不发——那正是最常见的情形（大家都在跑，安排早就下来了）。
	candidates := make([]string, 0, len(projects))
	for _, project := range projects {
		if project.State != ActionProjectRunning || actionRunsOnLegacyLeadSession(project) ||
			project.DelegateMode == DelegateModeDirect || project.DelegateMode == DelegateModeRoute || project.DelegateMode == DelegateModeLegacySingle {
			continue
		}
		candidates = append(candidates, project.ID)
	}
	if len(candidates) == 0 {
		return out
	}
	planned, err := a.actionRuntime.ListActionPlansPresence(ctx, owner, candidates)
	if err != nil {
		return out
	}
	for _, projectID := range candidates {
		if !planned[projectID] {
			out = append(out, projectID)
		}
	}
	return out
}

// Visibility is owner-scoped by the repository queries. A delegation belongs to
// the user represented by its ticket, including a direct/route single execution.
func actionProjectVisibleInCenter(_ ActionProject) bool { return true }

func (a *App) getActionProject(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	afterSeq := uint64(0)
	if raw := strings.TrimSpace(c.Query("afterSeq")); raw != "" {
		parsed, parseErr := strconv.ParseUint(raw, 10, 64)
		if parseErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_after_seq"})
			return
		}
		afterSeq = parsed
	}
	projection, found, projectionErr := a.buildActionDetailProjection(
		ctx, actor, c.Param("id"), afterSeq,
	)
	if projectionErr != nil {
		a.respondActionRuntimeUnavailable(c, projectionErr)
		return
	}
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	c.JSON(http.StatusOK, projection)
}

// getActionImage 取一张贴图的字节。
//
// 🔴 owner 进查询条件而不是取出来再比：少一次「忘了比」的机会，
// 就少一条泄露别人截图的路。取不到一律 404，不暴露它存在与否。
func (a *App) getActionImage(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	image, err := a.actionImages.GetActionImage(ctx, actor, c.Param("imageId"))
	if err != nil || image.ProjectID != c.Param("id") {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	// 图是不可变的：贴上来那一刻就定了，浏览器可以放心缓存。
	c.Header("Cache-Control", "private, max-age=86400, immutable")
	c.Data(http.StatusOK, image.Mime, image.Bytes)
}

// getActionWorkOrderTurns 读一次执行的过程留存。
//
// 只读、不接管、不可输入：行动里看的是「它当时在干什么」，真要接管它有自己的会话入口。
func (a *App) getActionWorkOrderTurns(c *gin.Context) {
	actor, project, ok := a.webActionProject(c, 10*time.Second)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	order, found, err := a.actionRuntime.GetWorkOrder(ctx, actor, c.Param("workOrderId"))
	if err != nil {
		a.respondActionRuntimeUnavailable(c, err)
		return
	}
	// 跨行动取工单一律当不存在：不暴露它在别处存在这件事。
	if !found || order.ProjectID != project.ID {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	attempt := order.Attempt
	if raw := strings.TrimSpace(c.Query("attempt")); raw != "" {
		parsed, parseErr := strconv.ParseUint(raw, 10, 32)
		if parseErr != nil || parsed == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_attempt"})
			return
		}
		attempt = uint32(parsed)
	}
	if attempt == 0 {
		// 还没派过：没有过程可看，但这不是错——空列表就是如实的回答。
		c.JSON(http.StatusOK, gin.H{"turns": []ActionWorkerTurn{}, "attempt": 0})
		return
	}
	turns, err := a.actionRuntime.ListActionWorkerTurns(ctx, actor, order.ID, attempt, 0)
	if err != nil {
		a.respondActionRuntimeUnavailable(c, err)
		return
	}
	// PTY 那份是空的就去看 headless 那份。
	//
	// action_worker_turns 只在**会话**承载上有写入（recordWorkerTurn 挂在 turn.done 上）。
	// 行动派出去的活全部走 headless 一次性调用——那张表因此
	// 2026-08-28 复核时**全表 0 行**，而这个接口照旧返回空列表，
	// 界面上「看过程」点开是「这一步并没有可看的过程。」——入口在、内容永远没有。
	//
	// 两种承载各有一张表是对的（它们存的东西形状不同），但对用户来说是同一个问题：
	// 「这一步当时做了什么」。所以在这里合流，而不是让界面去猜该问哪一张。
	if len(turns) == 0 {
		callTurns, callErr := a.actionRuntime.ListActionCallTurnsByWorkOrder(
			ctx, actor, order.ID, attempt, 0,
		)
		if callErr == nil && len(callTurns) > 0 {
			c.JSON(http.StatusOK, gin.H{
				"turns": workerTurnsFromCallTurns(callTurns), "attempt": attempt,
			})
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{"turns": turns, "attempt": attempt})
}

// workerTurnsFromCallTurns 把 headless 那份过程按既有的「一轮」形状交出去。
//
// 🔴 形状不变，界面零改动：它问的是「这一步做了什么」，答案换了个来源，
// 但它读到的仍然是同一组字段。新形状要等界面也准备好了再谈，那是另一件事。
//
// 动作原文与 agent 说的话合成一行文本：既有的一轮只有一个 text，
// 而 headless 这边是「此刻在跑什么」和「它说了什么」两样。都留着，用换行分开。
func workerTurnsFromCallTurns(turns []ActionCallTurn) []ActionWorkerTurn {
	out := make([]ActionWorkerTurn, 0, len(turns))
	for _, turn := range turns {
		text := strings.TrimSpace(turn.Action)
		if said := strings.TrimSpace(turn.Text); said != "" {
			if text != "" {
				text += "\n"
			}
			text += said
		}
		if text == "" {
			// 只有阶段码的那一步：界面按码查话，正文留空不是错。
			text = ""
		}
		out = append(out, ActionWorkerTurn{
			ProjectID: turn.ProjectID, WorkOrderID: turn.WorkOrderID,
			Attempt: turn.Attempt, Seq: turn.Seq,
			MachineID: turn.MachineID, Agent: turn.Agent,
			Text: text, Code: turn.Code, CreatedAt: turn.CreatedAt,
		})
	}
	return out
}

// getActionCallTurns 读一次 headless 调用走过的步子。
//
// 🔴 它补的是领队那一半：执行体的过程能从工单进去看，而领队没有工单——
// 它的一轮只有一个 reqId。用户 2026-08-28 的原话是「同步都不知道领队历史做了什么」，
// 而在跑的时候能往回滚只解决了一半：调用一结束那份内存就没了。
func (a *App) getActionCallTurns(c *gin.Context) {
	actor, project, ok := a.webActionProject(c, 10*time.Second)
	if !ok {
		return
	}
	reqID := strings.TrimSpace(c.Param("reqId"))
	if !ids.ValidOpaqueID(reqID, 191) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_req_id"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	turns, err := a.actionRuntime.ListActionCallTurns(ctx, actor, reqID, 0)
	if err != nil {
		a.respondActionRuntimeUnavailable(c, err)
		return
	}
	// 🔴 跨行动取一次调用一律当不存在：不暴露它在别处存在这件事
	//（同 getActionWorkOrderTurns 的口径）。owner 隔离在仓储层已经做过一次，
	// 这里挡的是「同一个人的另一场行动」。
	for _, turn := range turns {
		if turn.ProjectID != project.ID {
			c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{"turns": turns})
}

// getActionPlanRevisions 读一场行动的修订链。
//
// 🔴 计划变了却说不出为什么，用户只能怀疑是不是自己看错了。每一版都带着它的由来
// （初次产出 / 某次评估后的修订）与改了什么，历史版本原样留着可读。
func (a *App) getActionPlanRevisions(c *gin.Context) {
	actor, project, ok := a.webActionProject(c, 10*time.Second)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	revisions, err := a.actionRuntime.ListActionPlanRevisions(ctx, actor, project.ID, 50)
	if err != nil {
		a.respondActionRuntimeUnavailable(c, err)
		return
	}
	requested := uint64(0)
	if raw := strings.TrimSpace(c.Query("revision")); raw != "" {
		parsed, parseErr := strconv.ParseUint(raw, 10, 64)
		if parseErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_revision"})
			return
		}
		requested = parsed
	}
	body := gin.H{"revisions": revisions}
	plan, nodes, found, err := a.actionRuntime.GetActionPlan(ctx, actor, project.ID, requested)
	if err != nil {
		a.respondActionRuntimeUnavailable(c, err)
		return
	}
	if found {
		body["plan"] = plan
		body["planNodes"] = nodes
	}
	c.JSON(http.StatusOK, body)
}

func (a *App) deleteActionProject(c *gin.Context) {
	actor, project, ok := a.webActionProject(c, 10*time.Second)
	if !ok {
		return
	}
	var req actionWorkOrderRevisionRequest
	if err := decodeStrictJSONBody(c, maxActionProjectBodyBytes, &req); err != nil {
		writeStrictBodyError(c, err)
		return
	}
	if req.Revision == 0 || req.Revision != project.Revision {
		c.JSON(http.StatusConflict, gin.H{"error": "conflict"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	if err := a.actionRuntime.DeleteProject(ctx, actor, project.ID, req.Revision); err != nil {
		writeActionAPIError(c, err)
		return
	}
	if a.storage != nil {
		var ticket string
		err := a.storage.db.QueryRowContext(ctx, "SELECT id FROM storage_cleanup_tickets WHERE owner=? AND JSON_UNQUOTE(JSON_EXTRACT(selections,'$[0].kind'))='project_purge' AND JSON_UNQUOTE(JSON_EXTRACT(selections,'$[0].id'))=? ORDER BY created_at DESC LIMIT 1", actor, project.ID).Scan(&ticket)
		if err == nil {
			t, e := a.storage.getStorageCleanup(ctx, actor, ticket)
			if e == nil {
				a.broadcastStorageDecision(t)
				c.JSON(200, gin.H{"deleted": true, "cleanup": t})
				return
			}
		}
	}
	c.Status(http.StatusNoContent)
}

func (a *App) getActionProjectResources(c *gin.Context) {
	actor, project, ok := a.webActionProject(c, 25*time.Second)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 25*time.Second)
	defer cancel()
	snapshot, err := a.buildActionResourceSnapshot(ctx, actor, project)
	if err != nil {
		// relay 只回码：错误原文（库 / 内部错误）进日志，不进回包。
		a.respondActionError(c, http.StatusServiceUnavailable, actionToolErrorCode(err), err)
		return
	}
	c.JSON(http.StatusOK, snapshot)
}

func (a *App) getActionProjectInbox(c *gin.Context) {
	actor, project, ok := a.webActionProject(c, 5*time.Second)
	if !ok {
		return
	}
	after, err := strconv.ParseUint(c.DefaultQuery("after", "0"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_after"})
		return
	}
	includeAcked := c.Query("includeAcked") == "true"
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	events, err := a.actionRuntime.ListDecisionInbox(
		ctx, actor, project.ID, after, includeAcked, 200,
	)
	if err != nil {
		a.respondActionRuntimeUnavailable(c, err)
		return
	}
	next := after
	if len(events) > 0 {
		next = events[len(events)-1].Seq
	}
	// 🔴 水位取**过滤之前**那一条：撤回的插话仍占着 seq（去重锚要它），把它从水位里抹掉
	// 会让下一次增量拉取从一个更早的位置重来，同一批事件反复送。
	visible := make([]DecisionInboxEvent, 0, len(events))
	for _, event := range events {
		// 撤回的插话对用户来说没有发生过：读接口不给它。
		if actionUserMessageWithdrawn(event) {
			continue
		}
		// 投递中的答复占位照「仍在等」给：时间线在那几秒里不翻成「你答复了」（汇流 DC-1 复审 C2）。
		visible = append(visible, actionDecisionEventAsSeen(event))
	}
	c.JSON(http.StatusOK, gin.H{"events": visible, "nextSeq": next})
}

type actionProjectStateRequest struct {
	State    string `json:"state"`
	Revision uint64 `json:"revision"`
}

func (a *App) postActionProjectStart(c *gin.Context) {
	a.managedActionUnavailable(c)
}

func (a *App) postActionProjectState(c *gin.Context) {
	actor, project, ok := a.webActionProject(c, 10*time.Second)
	if !ok {
		return
	}
	var req actionProjectStateRequest
	if err := decodeStrictJSONBody(c, maxActionProjectBodyBytes, &req); err != nil {
		writeStrictBodyError(c, err)
		return
	}
	if req.Revision == 0 || req.Revision != project.Revision {
		c.JSON(http.StatusConflict, gin.H{"error": "conflict"})
		return
	}
	req.State = strings.TrimSpace(req.State)
	switch req.State {
	case ActionProjectPaused, ActionProjectRunning, ActionProjectCancelled:
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_state"})
		return
	}
	project.State = req.State
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	project, err := a.actionRuntime.UpdateProject(ctx, project)
	if err != nil {
		writeActionAPIError(c, err)
		return
	}
	if project.State == ActionProjectCancelled {
		orders, listErr := a.actionRuntime.ListWorkOrders(ctx, actor, project.ID, 1000)
		if listErr != nil {
			a.respondActionRuntimeUnavailable(c, listErr)
			return
		}
		settled := 0
		for _, order := range orders {
			// 这一次取消来自「结束整场行动」，不是用户对这一步的判断：
			// 节点不写「已跳过」（那是在替他说一句他没说过的话）。
			if !actionWorkOrderTerminal(order.State) {
				settled++
			}
			_, _ = a.cancelActionWorkerIn(ctx, actionCaller{owner: actor, project: project},
				json.RawMessage(`{"work_order_id":`+strconv.Quote(order.ID)+`}`), true)
		}
		a.killActionSession(project.OrchestratorSnapshot.MachineID, project.OrchestratorSessionID)
		a.reclaimActionProjectSessions(actor, project.ID)
		// 结束整场行动要留一条审计。
		//
		// 开始有 action.start，结束却什么都没有。而这一下的后果比开始那一下大：
		// 杀会话、作废还在跑的工单、停在途的领队调用、还名额。2026-09-04 排查一张停在
		// queued 的遗留工单时，审计里查不到那场行动何时、被谁结束，只能靠 updated_at 反推。
		//
		// 只记事实与数量，正文与内部字段一个不进：谁按的、哪一场、收了几张还没落终态的单。
		a.audit.Log(AuditEntry{
			Kind: AuditActionCancel, MachineID: project.OrchestratorSnapshot.MachineID,
			Actor: actor, Target: project.ID,
			Detail: fmt.Sprintf("action cancelled by user · settledWorkOrders=%d", settled),
		})
		// 「到此为止」要真的到此为止：一次在途的领队调用不在
		// 任何会话里，杀会话碰不到它——它会一直烧到自己的超时，期间还占着目标机的订阅并发，
		// 而用户已经在界面上看到这场行动进了历史。执行体不受影响：它手上那一步跑完。
		a.stopActionLeadCallsInFlight(actor, project.ID)
		// 还在等你答复的提问由终态钩子一并作废（onActionProjectEnteredTerminal）。
	}
	// 暂停 / 继续 / 结束都会改变「等你」的口径（暂停与结束的行动不计）：权威计数与牌堆随之刷新。
	a.pushActionAttention(ctx, actor)
	// 行动进终态就把预留的名额还回去。对账循环也会兜底回收，
	// 但显式释放让名额立刻回到池子，别让下一场行动白等一轮租约。
	if actionProjectTerminal(project.State) {
		a.releaseActionSlotReservation(ctx, actor, project.ID)
	}
	// 按下「继续」就立刻推一步。
	//
	// 此前继续之后要等 20 秒的对账循环才动。这一版承诺了「暂停时说的那句话，点继续之后
	// 领队下一次安排就会读到」——让用户对着一个刚被自己恢复、却二十秒没有任何反应的行动
	// 干等，那句承诺就成了空话。kick 自带去重，重复按也只跑一轮。
	c.JSON(http.StatusOK, gin.H{"project": safeActionProject(project)})
}

type actionWorkOrderDecisionRequest struct {
	Decision       string `json:"decision"`
	Reason         string `json:"reason"`
	OrderRevision  uint64 `json:"orderRevision"`
	ReportRevision uint64 `json:"reportRevision"`
}

func (a *App) postActionWorkOrderDecision(c *gin.Context) {
	actor, project, ok := a.webActionProject(c, 10*time.Second)
	if !ok {
		return
	}
	var req actionWorkOrderDecisionRequest
	if err := decodeStrictJSONBody(c, maxActionProjectBodyBytes, &req); err != nil {
		writeStrictBodyError(c, err)
		return
	}
	orderID := strings.TrimSpace(c.Param("workOrderId"))
	order, found, err := a.actionRuntime.GetWorkOrder(c.Request.Context(), actor, orderID)
	if err != nil {
		a.respondActionRuntimeUnavailable(c, err)
		return
	}
	if !found || order.ProjectID != project.ID {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	order, event, changed, err := a.actionRuntime.DecideWorkReport(ctx, WorkReportDecision{
		Owner: actor, ProjectID: project.ID, WorkOrderID: order.ID,
		OrchestratorSessionID: project.OrchestratorSessionID,
		Decision:              strings.TrimSpace(req.Decision),
		Reason:                strings.TrimSpace(req.Reason),
		IdempotencyKey: actionResourceKey(
			"web-report-decision", project.ID, order.ID,
			uint64String(req.ReportRevision), strings.TrimSpace(req.Decision),
			uint64String(req.OrderRevision),
		),
		ReportRevision:            req.ReportRevision,
		ExpectedWorkOrderRevision: req.OrderRevision,
		Now:                       time.Now().UTC(),
	})
	if err != nil {
		writeActionAPIError(c, err)
		return
	}
	if changed {
		a.notifyActionInbox(event)
	}
	if changed && order.State == WorkOrderAccepted {
		a.killActionSession(order.TargetMachine, order.SessionID)
	}
	c.JSON(http.StatusOK, gin.H{
		"workOrder": order, "decisionEvent": event, "changed": changed,
	})
}

type actionWorkOrderRevisionRequest struct {
	Revision uint64 `json:"revision"`
}

// maxManualWorkOrderRetryAttempts 是人工重试的绝对上限。
//
// 它与 MaxAttemptsPerWorkOrder 是两件事：后者管「无人值守时别一直烧订阅」，
// 这一条只防呆——挡住脚本或误触把同一张单刷到天上去。人在屏幕前做的决定，
// 不该被为无人值守设的闸挡死。
const maxManualWorkOrderRetryAttempts = 20

// workOrderAttemptLimit 是这张工单**此刻**的尝试上限。
//
// 两个上限管的是两件事：
//
//	MaxAttemptsPerWorkOrder        无人值守时别一直烧订阅（默认 2）
//	maxManualWorkOrderRetryAttempts 人点重试的防呆上限（20）
//
// 🔴 判据挂在**工单**上，不挂在调用方身上。 已经在 HTTP 入口放开过一次人工重试，
// 但派发闸不知道这一次是人点的——2026-09-03 生产上那张单排回队列后被每 20 秒拒一次，
// 界面写着「进行中 · 正在安排」，躺了 17 分钟。挂在某个调用方身上的校验，换一条承载就消失。
func workOrderAttemptLimit(project ActionProject, order WorkOrder) int {
	limit := project.LimitsSnapshot.MaxAttemptsPerWorkOrder
	if order.ManualRetries > 0 && maxManualWorkOrderRetryAttempts > limit {
		return maxManualWorkOrderRetryAttempts
	}
	return limit
}

func (a *App) postActionWorkOrderRetry(c *gin.Context) {
	actor, _, order, _, ok := a.webActionWorkOrderRevision(c)
	if !ok {
		return
	}
	// 自动返工的上限不管人工重试。
	//
	// 那个上限（MaxAttemptsPerWorkOrder）存在的理由是「无人值守时别一直烧订阅」；
	// 而人点下这个按钮时，人就在屏幕前，钱是他的、判断也是他的。用它挡住手点的重试，
	// 结果是 relay 把工单交到 needs_review 上说「等你处置」，界面照规矩给出「重试」，
	// 一点却回 409 —— 界面上给的选项，底下不算数（那条主题）。
	//
	// 仍留一个绝对上限防呆：不是省钱，是挡住脚本或误触把同一张单刷到天上去。
	if int(order.Attempt) >= maxManualWorkOrderRetryAttempts {
		c.JSON(http.StatusConflict, gin.H{"error": "attempt_limit"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	// 手点重试同样要带上计划里现在的取值：他可能刚在设置里换了模型，
	// 领队也可能在上一轮评估里为这一步升了配。
	order = a.syncWorkOrderRunOptionsFromPlan(ctx, actor, order)
	// 人点的那一次要留下痕迹：派发闸据它按人工上限放行。
	order, err := a.actionRuntime.RetryWorkOrder(
		ctx, actor, order.ID, order.Revision, time.Now().UTC(), true,
	)
	if err != nil {
		writeActionAPIError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"workOrder": order})
}

func (a *App) postActionWorkOrderCancel(c *gin.Context) {
	actor, project, order, _, ok := a.webActionWorkOrderRevision(c)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	result, err := a.cancelActionWorker(
		ctx,
		actionCaller{owner: actor, project: project},
		json.RawMessage(`{"work_order_id":`+strconv.Quote(order.ID)+`}`),
	)
	if err != nil {
		current, found, getErr := a.actionRuntime.GetWorkOrder(ctx, actor, order.ID)
		if getErr == nil && found && current.State == WorkOrderCancelled {
			c.JSON(http.StatusAccepted, gin.H{
				"workOrderId": current.ID, "state": current.State,
				"warning": actionToolErrorCode(err),
			})
			return
		}
		writeActionAPIError(c, err)
		return
	}
	c.JSON(http.StatusOK, result)
}

func (a *App) webActionProject(c *gin.Context, timeout time.Duration) (string, ActionProject, bool) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return "", ActionProject{}, false
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
	defer cancel()
	project, found, err := a.actionRuntime.GetProject(ctx, actor, c.Param("id"))
	if err != nil {
		a.respondActionRuntimeUnavailable(c, err)
		return "", ActionProject{}, false
	}
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return "", ActionProject{}, false
	}
	project, err = a.reconcileActionProjectSession(ctx, project)
	if err != nil {
		a.respondActionRuntimeUnavailable(c, err)
		return "", ActionProject{}, false
	}
	return actor, project, true
}

func (a *App) webActionWorkOrderRevision(
	c *gin.Context,
) (string, ActionProject, WorkOrder, actionWorkOrderRevisionRequest, bool) {
	actor, project, ok := a.webActionProject(c, 10*time.Second)
	if !ok {
		return "", ActionProject{}, WorkOrder{}, actionWorkOrderRevisionRequest{}, false
	}
	var req actionWorkOrderRevisionRequest
	if err := decodeStrictJSONBody(c, maxActionProjectBodyBytes, &req); err != nil {
		writeStrictBodyError(c, err)
		return "", ActionProject{}, WorkOrder{}, actionWorkOrderRevisionRequest{}, false
	}
	order, found, err := a.actionRuntime.GetWorkOrder(
		c.Request.Context(), actor, strings.TrimSpace(c.Param("workOrderId")),
	)
	if err != nil {
		a.respondActionRuntimeUnavailable(c, err)
		return "", ActionProject{}, WorkOrder{}, actionWorkOrderRevisionRequest{}, false
	}
	if !found || order.ProjectID != project.ID {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return "", ActionProject{}, WorkOrder{}, actionWorkOrderRevisionRequest{}, false
	}
	if req.Revision == 0 || req.Revision != order.Revision {
		c.JSON(http.StatusConflict, gin.H{"error": "conflict"})
		return "", ActionProject{}, WorkOrder{}, actionWorkOrderRevisionRequest{}, false
	}
	return actor, project, order, req, true
}

func writeActionAPIError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, errActionRuntimeNoLead):
		c.JSON(http.StatusConflict, gin.H{"error": actionMessageNoLeadCode})
	case errors.Is(err, errActionRuntimeNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
	case errors.Is(err, errActionRuntimeConflict):
		c.JSON(http.StatusConflict, gin.H{"error": "conflict"})
	case errors.Is(err, errActionRuntimeInvalid):
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid"})
	default:
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": actionToolErrorCode(err)})
	}
}

func writeActionStartAPIError(c *gin.Context, err error) {
	status := http.StatusConflict
	code := actionToolErrorCode(err)
	switch code {
	case "invalid_project", "invalid":
		status = http.StatusBadRequest
	case profileReasonLeadAgentCannotOrchestrate:
		// 领队选了个当不了领队的智能体：这是配置前置条件不满足，不是这次请求写错了。
		status = http.StatusPreconditionFailed
	case "action_failed":
		status = http.StatusServiceUnavailable
	case errSessionStartRateLimited:
		status = http.StatusTooManyRequests
	}
	c.JSON(status, gin.H{"error": code, "message": err.Error()})
}
