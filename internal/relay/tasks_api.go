package relay

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// tasks_api.go —— 陪同行动的网页接口。失败只回稳定码，文案在前端按码出。

// postTask：新建行动 · 陪同。在选定机器与目录起主对话，goal 是它收到的第一句。
func (a *App) postTask(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if !a.requireHumanAction(c, "human_identity_required") {
		return
	}
	// 严格解析：未知字段一律 400，新字段不会被静默吞掉。
	var req struct {
		Goal      string `json:"goal"`
		MachineID string `json:"machineId"`
		Workspace string `json:"workspace"`
		Agent     string `json:"agent"`
		// Effort：主对话的思考深度。空 = 智能体默认；非空必须在那台机器上这一家自报的可选清单里。
		Effort string `json:"effort"`
		// Model：主对话的模型。空 = 智能体默认；非空必须在那台机器上这一家的可选清单里，否则拒绝（不静默改成默认）。
		Model string `json:"model"`
		// MemberGrant：勾选了「这次行动里派任务对话不用逐个问我」时带上（牵线 H-3）；不带就照旧每个都要确认。
		MemberGrant *actionGrantSpec `json:"memberGrant"`
		// Codename / Brief / Draft（牵线 J4）：给行动起代号作标题；Draft=true 只先存下、稍后启动（不起会话、不占名额，机器等可以不填）。
		Codename string `json:"codename"`
		Brief    string `json:"brief"`
		Draft    bool   `json:"draft"`
	}
	if decodeStrictJSONBody(c, 64<<10, &req) != nil || strings.TrimSpace(req.Goal) == "" || len(req.Goal) > 16000 ||
		strings.ContainsAny(req.Goal, "\x00\x1b") || len(req.Effort) > 40 || len(req.Model) > wire.ModelValueMaxLen ||
		(req.Draft && strings.TrimSpace(req.Codename) == "") || (req.Brief != "" && strings.TrimSpace(req.Codename) == "") ||
		(!req.Draft && (req.MachineID == "" || strings.TrimSpace(req.Workspace) == "" || req.Agent == "")) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	// 带代号 / 先存下是新增的写面：演示账号不可写（无代号的新建是既有行为，不动）。
	if (req.Draft || strings.TrimSpace(req.Codename) != "") && a.demoDeniedCode(c, actor, "action.codename.create") {
		return
	}
	if req.Draft {
		a.postTaskDraft(c, actor, req.Codename, req.Brief, req.Goal, &actionLaunchSpec{MachineID: req.MachineID, Workspace: strings.TrimSpace(req.Workspace), Agent: req.Agent, Model: strings.TrimSpace(req.Model), Effort: strings.TrimSpace(req.Effort)})
		return
	}
	if !a.ownsMachine(actor, req.MachineID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if m, ok := a.registry.Get(req.MachineID); !ok || !machineHasInstalledAgent(m, req.Agent) {
		c.JSON(http.StatusConflict, gin.H{"error": "agent_unavailable"})
		return
	}
	model := strings.TrimSpace(req.Model)
	switch a.checkSessionModel(c.Request.Context(), req.MachineID, req.Agent, model) {
	case errModelUpgradeRequired:
		c.JSON(http.StatusConflict, gin.H{"error": errModelUpgradeRequired, "agent": req.Agent})
		return
	case errModelInvalid:
		c.JSON(http.StatusBadRequest, gin.H{"error": errModelInvalid, "agent": req.Agent, "models": a.interactiveModelOptions(c.Request.Context(), req.MachineID, req.Agent)})
		return
	}
	effort := strings.TrimSpace(req.Effort)
	if err := a.checkSessionEffort(c.Request.Context(), req.MachineID, req.Agent, model, effort); err != nil {
		code := errEffortUnsupported
		if e, ok := err.(hintedError); ok {
			code = e.code
		}
		body := gin.H{"error": code, "agent": req.Agent, "efforts": a.interactiveEffortOptions(c.Request.Context(), req.MachineID, req.Agent)}
		if table := a.modelEffortsOf(c.Request.Context(), req.MachineID, req.Agent); len(table) > 0 {
			body["modelEfforts"] = table
		}
		c.JSON(http.StatusBadRequest, body)
		return
	}
	// 票的范围在建行动之前判完：一张签不下来的票不该留下一条已经起了主对话的行动。
	var grantSpec *actionGrantSpec
	if req.MemberGrant != nil {
		norm, gerr := a.normalizeGrantSpec(actor, nil, *req.MemberGrant)
		if gerr != nil {
			writeGrantError(c, gerr)
			return
		}
		grantSpec = &norm
	}
	var taskID, sessionID, code string
	defaults := map[string]any{}
	if strings.TrimSpace(req.Codename) != "" {
		// 带代号：先存成行动（目标进档案），再按「启动」起主持。启动失败时草稿留着，回给界面一个 draftTaskId。
		var draftID string
		var started map[string]any
		taskID, sessionID, draftID, started, err = a.startCodenameTask(c.Request.Context(), actor, req.Codename, req.Brief, strings.TrimSpace(req.Goal), actionStartParams{
			MachineID: req.MachineID, Workspace: strings.TrimSpace(req.Workspace), Agent: req.Agent, Effort: effort, Model: model, ApprovalChosen: true,
		})
		if err != nil {
			a.writeDossierErrorWithDraft(c, err, draftID)
			return
		}
		if v, ok := started["defaultsError"]; ok {
			defaults["defaultsError"] = v
		}
	} else {
		taskID, sessionID, code, err = a.startCompanionTask(c.Request.Context(), actor, strings.TrimSpace(req.Goal), req.MachineID, req.Workspace, req.Agent, effort, model)
	}
	if code == "" && err == nil && strings.TrimSpace(req.Codename) == "" {
		// 弹框里的勾选就是这次的审批方式：只按默认落同时路数（带代号的那条在启动时套，见 executeActionStart）。
		a.applyActionDefaultsTo(c.Request.Context(), actor, taskID, true, defaults)
	}
	if err != nil && code == "" {
		code = "start_failed"
	}
	if code != "" {
		status := http.StatusConflict
		if code == "request_unavailable" {
			status = http.StatusServiceUnavailable
		}
		c.JSON(status, gin.H{"error": code})
		return
	}
	a.broadcastFleet()
	resp := gin.H{"taskId": taskID, "sessionId": sessionID, "effective": taskEffectiveView{Agent: req.Agent, Effort: effort, Model: a.actualSessionModel(sessionID, model)}}
	if grantSpec != nil {
		if t, found, gerr := a.tasks.GetTask(c.Request.Context(), taskID); gerr == nil && found {
			if g, perr := a.createActionGrant(c.Request.Context(), t, *grantSpec, actor, grantViaWeb, writeGrantFirst); perr == nil {
				resp["grant"] = a.actionGrantViewOf(c.Request.Context(), g)
			} else {
				resp["grantError"] = perr.Error()
			}
		}
	}
	// 默认没套上：带上码和这条行动此刻实际的设置（弹框的授权票已经写完）。
	a.noteActionSettingsIfDefaultsFailed(c.Request.Context(), taskID, defaults)
	for k, v := range defaults {
		resp[k] = v
	}
	c.JSON(http.StatusOK, resp)
}

type taskHandoffView struct {
	At            time.Time `json:"at"`
	FromSessionID string    `json:"fromSessionId"`
	ToSessionID   string    `json:"toSessionId"`
	By            string    `json:"by"`
	BriefSource   string    `json:"briefSource"`
	Brief         string    `json:"brief,omitempty"`
}

// getTask：陪同行动的完整记录（成员含已被移除的对话、结束信息、收尾记录、产出线索、交接）。
func (a *App) getTask(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	rec, found, err := a.buildTaskRecord(c.Request.Context(), actor, c.Param("id"))
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return
	}
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, rec)
}

// getTasks：陪同行动列表。网页的行动列表原来只靠机群里还剩下的会话拼，对话全被移除的
// 那条行动就从历史里消失了；这里由服务端列出，记录里的东西不会随会话一起没。
//
// 按页取（游标约定）：
//
//	GET /v1/tasks?state=open                     还没结束的行动（少数，一次给全，不翻页）
//	GET /v1/tasks?state=ended&limit=&after=      已结束的行动，最近结束的在前，滚动到底再取下一页
func (a *App) getTasks(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	state := c.Query("state")
	if state != "open" && state != "ended" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	kind := c.Query("kind")
	_, explicitKind := c.Request.URL.Query()["kind"]
	if explicitKind && kind != "codename" && kind != "light" && kind != "all" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	query := AgentTaskPageQuery{Kind: kind, Ended: state == "ended", Limit: taskListMaxLimit}
	limit := taskListMaxLimit
	if query.Ended {
		var ok bool
		limit, ok = parseCursorLimit(c, tasksEndedPageDefault, tasksEndedPageMax)
		if !ok {
			return
		}
		// 历史分组的排序键从 ended_at 换成了 history_at：旧游标没有新标记，
		// 按「解不出」处理——从头开始，不回 400。
		query.After = decodeTaskHistoryCursor(c.Query(cursorParamAfter))
		query.Limit = limit
	}
	page, err := a.taskListPage(c.Request.Context(), actor, query, limit)
	if err != nil {
		if a.log != nil {
			a.log.Warn("relay: 陪同行动列表内部错误，回 503", zap.String("cause", actionRuntimeErrorCause(err)),
				zap.Duration("elapsed", actionRequestElapsed(c)), zap.Error(err))
		}
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, page)
}

const (
	tasksEndedPageDefault = 20
	tasksEndedPageMax     = 100
)

// taskListPage 取一页行动并补成列表行；多取的那一行只用来决定有没有下一页，不补成列表行。
func (a *App) taskListPage(ctx context.Context, owner string, q AgentTaskPageQuery, limit int) (CursorPage[taskListItem], error) {
	page := CursorPage[taskListItem]{Items: []taskListItem{}}
	if a.tasks == nil {
		return page, nil
	}
	tasks, err := a.tasks.ListTasksPage(ctx, owner, q)
	if err != nil {
		return page, err
	}
	if len(tasks) > limit {
		tasks = tasks[:limit]
		if q.Ended {
			page.Next = encodeTaskHistoryCursor(agentTaskEndedKey(tasks[limit-1]), tasks[limit-1].ID)
		} else if a.log != nil {
			// state=open 一次给全、不翻页：没结束的行动超过上限时只能截断，不能悄悄截——记一条告警，免得有人
			// 的行动「消失」了却无从查起。
			a.log.Warn("relay: 没结束的行动超过单次上限，列表已截断（只给最近建立的这些）", zap.Int("limit", limit))
		}
	}
	items, err := a.taskItemsOf(ctx, owner, tasks, q.Ended && q.Kind == "all")
	if err != nil {
		return page, err
	}
	page.Items = items
	return page, nil
}

// getTaskEndPreview：结束对话框先看这一份（哪些对话在跑、默认关谁留谁、能不能请主对话写收尾记录）。
func (a *App) getTaskEndPreview(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	_, preview, err := a.previewTaskEnd(c.Request.Context(), actor, c.Param("id"))
	if err != nil {
		a.writeTaskEndError(c, actor, c.Param("id"), handoffByUser, endStagePreview, err)
		return
	}
	// 没过的门也记一条日志（预览只读，不写审计）：弹框每次打开都会走到这里，日志里要能查到当时为什么拦。
	if blockers, _ := preview["blockers"].([]endBlocker); len(blockers) > 0 {
		a.logTaskEndRefusal(actor, c.Param("id"), handoffByUser, endStagePreview, blockers[0].Code, blockerCodes(blockers), nil)
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, preview)
}

// postTaskEnd：结束这条行动。
//
//	{ "reason": "done", "note": "…", "summary": "self" | "none", "close": ["s_…"], "idempotencyKey": "…" }
//
// 首次提交只生成绑定用户、行动和选择的确认票；第二次仅提交 confirmationToken。
// 确认后 summary=self 请主对话收尾并回 asked；summary=none 结束并回 ended。
// 同一确认票幂等重放；任务本身也只会结束一次。
func (a *App) postTaskEnd(c *gin.Context) {
	if delegatedTicket(c) && !a.requireHumanAction(c, endHumanIdentity) {
		return
	}
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	var req struct {
		Force             *bool    `json:"force"`
		Reason            string   `json:"reason"`
		Note              string   `json:"note"`
		Summary           string   `json:"summary"`
		Close             []string `json:"close"`
		IdempotencyKey    string   `json:"idempotencyKey"`
		ConfirmationToken string   `json:"confirmationToken"`
	}
	if c.ShouldBindJSON(&req) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	if delegatedTicket(c) && req.Force != nil && *req.Force {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	if req.ConfirmationToken != "" {
		a.confirmTaskEnd(c, actor, req.ConfirmationToken, req.Reason != "" || req.Note != "" || req.Summary != "" || req.Close != nil || req.IdempotencyKey != "" || req.Force != nil)
		return
	}
	if !validTaskEndReason(req.Reason) || (req.Summary != "self" && req.Summary != "none") || len([]rune(req.Note)) > taskEndNoteMaxRunes || strings.ContainsAny(req.Note, "\x00\x1b") || len(req.Close) > 64 || req.IdempotencyKey == "" || len(req.IdempotencyKey) > 128 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	force := req.Force != nil && *req.Force
	if force && !a.requireHumanAction(c, endHumanIdentity) {
		return
	}
	if force && req.Summary != "none" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	taskID := c.Param("id")
	rec, found, recErr := a.buildTaskRecord(c.Request.Context(), actor, taskID)
	if recErr != nil || !found {
		code := "request_unavailable"
		if recErr == nil {
			code = "task_not_found"
		}
		a.writeTaskEndError(c, actor, taskID, handoffByUser, endStagePrepare, errors.New(code))
		return
	}
	t, found, getErr := a.tasks.GetTask(c.Request.Context(), taskID)
	if getErr != nil || !found {
		a.writeTaskEndError(c, actor, taskID, handoffByUser, endStagePrepare, errors.New("request_unavailable"))
		return
	}
	// 已经结束：不再发票，直接回现状（同一个键的重复提交、两个标签页各点一次，都落在这里）。
	if t.EndedAt != nil {
		c.JSON(http.StatusOK, gin.H{"status": "ended", "alreadyEnded": true, "taskId": taskID})
		return
	}
	// 和预览、确认同一道门：没过就不发票，用户处理完再来。
	gate, gateErr := a.taskEndGate(c.Request.Context(), t, force)
	if gateErr != nil {
		a.writeTaskEndError(c, actor, taskID, handoffByUser, endStagePrepare, gateErr)
		return
	}
	if !gate.CanEnd() {
		a.writeTaskEndError(c, actor, taskID, handoffByUser, endStagePrepare, &endGateError{Gate: gate})
		return
	}
	if req.Summary == "self" && !gate.Reach.CanAsk {
		a.writeTaskEndError(c, actor, taskID, handoffByUser, endStagePrepare, &endMainUnreachableError{Reach: gate.Reach})
		return
	}
	closing, validateErr := a.validateTaskEndClose(taskID, rec.Members, req.Close)
	if validateErr != nil {
		a.writeTaskEndError(c, actor, taskID, handoffByUser, endStagePrepare, validateErr)
		return
	}
	spec := taskEndSpec{TaskID: taskID, Reason: req.Reason, Note: strings.TrimSpace(req.Note), Close: closing, By: handoffByUser, AskMain: req.Summary == "self", Force: force, Digest: gate.Digest}
	// 同一个键（票还有效、选择没变）回同一张票；票过了、或选择变了，换一张新的。还没执行任何东西，换票不算重复执行。
	prepKey := "web-end-prepare:" + actor + ":" + taskID + ":" + req.IdempotencyKey
	specDigest := digest.JSON(spec)
	if v, ok := a.handoffDone.Load(prepKey); ok {
		if prev := v.(endPrepared); prev.SpecDigest == specDigest && a.agentAuth.now().Before(prev.Expires) {
			c.JSON(http.StatusOK, prev.Reply)
			return
		}
	}
	token, tokenErr := ids.Random("")
	if tokenErr != nil {
		a.writeTaskEndError(c, actor, taskID, handoffByUser, endStagePrepare, errors.New("request_unavailable"))
		return
	}
	expires := a.agentAuth.now().Add(5 * time.Minute)
	if err := a.storeAgentPreview(c.Request.Context(), digest.SHA256Hex(token), agentStartPreview{Credential: "web-end:" + actor, Expires: expires, Tool: sessiontools.EndAction, TaskEnd: &spec}); err != nil {
		a.writeTaskEndError(c, actor, taskID, handoffByUser, endStagePrepare, errors.New("request_unavailable"))
		return
	}
	reply := gin.H{"status": "confirmation_required", "confirmationToken": token, "expiresAt": expires, "taskId": taskID, "close": closing}
	a.handoffDone.Store(prepKey, endPrepared{SpecDigest: specDigest, Expires: expires, Reply: reply})
	c.JSON(http.StatusOK, reply)
}

// postTaskEndAskRetro：弹框里「请主对话写复盘」。
//
//	{ "key": "…" }
func (a *App) postTaskEndAskRetro(c *gin.Context) {
	if delegatedTicket(c) && !a.requireHumanAction(c, endHumanIdentity) {
		return
	}
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	var req struct {
		Key string `json:"key"`
	}
	if decodeStrictJSONBody(c, 4<<10, &req) != nil || !ids.ValidIdemKey(req.Key) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	out, askErr := a.askMainToWriteRetro(c.Request.Context(), actor, c.Param("id"), req.Key)
	if askErr != nil {
		a.writeTaskEndError(c, actor, c.Param("id"), handoffByUser, endStagePrepare, askErr)
		return
	}
	c.JSON(http.StatusOK, out)
}

// endPrepared 是「准备」一步按幂等键记下的回包：同键同选择在票有效期内回同一张票。
type endPrepared struct {
	SpecDigest string
	Expires    time.Time
	Reply      gin.H
}

// confirmTaskEnd：确认结束的第二段（只带 confirmationToken）。dirty = 同时带了别的字段。
func (a *App) confirmTaskEnd(c *gin.Context, actor, token string, dirty bool) {
	taskID := c.Param("id")
	if dirty {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	preview, loadErr := a.loadAgentPreview(c.Request.Context(), digest.SHA256Hex(token))
	if loadErr != nil || preview.Credential != "web-end:"+actor || preview.Tool != sessiontools.EndAction || preview.TaskEnd == nil || preview.TaskEnd.TaskID != taskID {
		a.writeTaskEndError(c, actor, taskID, handoffByUser, endStageConfirm, errors.New(endInvalidConfirmation))
		return
	}
	if !a.agentAuth.now().Before(preview.Expires) {
		a.writeTaskEndError(c, actor, taskID, handoffByUser, endStageConfirm, errors.New(endConfirmationExpired))
		return
	}
	key := "web-end-confirm:" + digest.SHA256Hex(token)
	if delegatedTicket(c) && preview.TaskEnd.Force {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	if preview.TaskEnd.Force && !a.requireHumanAction(c, endHumanIdentity) {
		return
	}
	if done, ok := a.handoffDone.Load(key); ok {
		c.JSON(http.StatusOK, done)
		return
	}
	var out map[string]any
	var err error
	if preview.TaskEnd.AskMain {
		out, err = a.askMainToEnd(c.Request.Context(), actor, *preview.TaskEnd)
	} else {
		out, err = a.performTaskEnd(c.Request.Context(), actor, *preview.TaskEnd)
	}
	if err != nil {
		a.writeTaskEndError(c, actor, taskID, handoffByUser, endStageConfirm, err)
		return
	}
	a.handoffDone.Store(key, out)
	c.JSON(http.StatusOK, out)
}

// postTaskHandoff：用户在网页上交接主对话。
//
//	{ "successor": "new" | { "sessionId": "…" }, "brief": "self" | "relay", "note": "…", "closePrevious": true }
func (a *App) postTaskHandoff(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if !a.requireHumanAction(c, "human_identity_required") {
		return
	}
	var req struct {
		Successor     any    `json:"successor"`
		Brief         string `json:"brief"`
		Note          string `json:"note"`
		ClosePrevious bool   `json:"closePrevious"`
		// ExpectedMainSessionID（可选）：发起方看到的当前主对话；已被别处换掉就回 handoff_conflict。
		ExpectedMainSessionID string `json:"expectedMainSessionId"`
	}
	if decodeStrictJSONBody(c, 64<<10, &req) != nil || len(req.ExpectedMainSessionID) > 160 || (req.Brief != handoffBriefSelf && req.Brief != handoffBriefRelay) || len(req.Note) > 4000 || strings.ContainsAny(req.Note, "\x00\x1b") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	successor := ""
	switch v := req.Successor.(type) {
	case string:
		if v != "new" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
			return
		}
	case map[string]any:
		id, _ := v["sessionId"].(string)
		if id == "" || len(id) > 160 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
			return
		}
		successor = id
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	spec := handoffSpec{TaskID: c.Param("id"), Successor: successor, Note: strings.TrimSpace(req.Note), ClosePrevious: req.ClosePrevious, By: handoffByUser, ExpectedMain: req.ExpectedMainSessionID}
	var out map[string]any
	if req.Brief == handoffBriefSelf {
		out, err = a.askMainToHandoff(c.Request.Context(), actor, spec)
	} else {
		out, err = a.performHandoff(c.Request.Context(), actor, spec)
	}
	if err != nil {
		status := http.StatusConflict
		switch err.Error() {
		case "task_not_found":
			status = http.StatusNotFound
		case "request_unavailable":
			status = http.StatusServiceUnavailable
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, out)
}

// 历史分组的游标带版本标记：排序键从 ended_at 换成 history_at 之前发的游标没有
// 这个标记，解不出就从头开始，不报错。
const taskHistoryCursorPrefix = "h1:"

func encodeTaskHistoryCursor(key int64, id string) string {
	raw := taskHistoryCursorPrefix + strconv.FormatInt(key, 10) + ":" + id
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// decodeTaskHistoryCursor：空串或旧游标 / 形态不对一律返回 nil（= 第一页），不向调用方报错。
func decodeTaskHistoryCursor(s string) *cursorPos {
	if s == "" {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil
	}
	rest, ok := strings.CutPrefix(string(raw), taskHistoryCursorPrefix)
	if !ok {
		return nil
	}
	keyStr, id, found := strings.Cut(rest, ":")
	if !found {
		return nil
	}
	key, err := strconv.ParseInt(keyStr, 10, 64)
	if err != nil || key < 0 {
		return nil
	}
	return &cursorPos{Key: key, ID: id}
}
