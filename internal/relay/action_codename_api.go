package relay

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// action_codename_api.go —— 行动代号、定稿与续接的网页接口（牵线 J4）。
//
// 只做一层薄壳：权限、密钥形态、定稿、确认判断都在 action_dossier_service.go / action_resume.go 的服务层，
// 这里不再写一遍。网页是用户本人在弹框里点了确认，所以这几个入口在「登录会话 + 人在操作」之后才置 Confirmed；
// 委托短票和智能体凭据走不到这里（requireHumanAction 拒绝），它们要走预览票那条路。
// 失败只回稳定码，文案由前端按码查。

// installActionCodenameRoutes 在 web 组上挂代号行动的接口。
func (a *App) installActionCodenameRoutes(web *gin.RouterGroup) {
	web.GET("/codenames/check", a.getCodenameCheck)
	web.GET("/tasks/:id/dossier", a.getActionDossier)
	web.PATCH("/tasks/:id/dossier", a.denyDemoCode("action.dossier.write"), a.patchActionDossier)
	web.POST("/tasks/:id/dossier/expand", a.denyDemoCode("action.dossier.write"), a.postDossierExpand)
	web.GET("/tasks/:id/docs", a.getActionDoc)
	web.GET("/tasks/:id/docs/versions", a.getActionDocVersions)
	web.GET("/tasks/:id/files", a.getActionFiles)
	web.GET("/tasks/:id/docs/download", a.downloadActionFile)
	web.DELETE("/tasks/:id/draft", a.denyDemoCode("action.draft.delete"), a.deleteActionDraftHandler)
	web.POST("/tasks/:id/start-plan", a.postActionStartPlan)
	web.POST("/tasks/:id/start", a.denyDemoCode("action.start"), a.postActionStart)
	web.POST("/tasks/:id/rename", a.denyDemoCode("action.rename"), a.postActionRename)
	web.POST("/sessions/:id/codename", a.denyDemoCode("action.rename"), a.postSessionCodename)
	a.installActionDependencyRoutes(web)
	a.installActionOverviewRoutes(web)
	a.installAccountRulesRoutes(web)
}

// nosniff：所有网页接口都不许浏览器猜内容类型（纵深防御；接口只回 JSON）。
func nosniff() gin.HandlerFunc { return ext.Nosniff() }

// denyDemoCode 与 denyDemo 同一口径（演示账号不可写、落审计），区别是回稳定码 demo_denied：网页按码查文案。
func (a *App) denyDemoCode(op string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if actor := webActor(c); a.demoDeniedCode(c, actor, op) {
			c.Abort()
			return
		}
		c.Next()
	}
}

// demoDeniedCode：actor 是演示账号就回 403 demo_denied 并落审计，返回 true（调用方 return）。
func (a *App) demoDeniedCode(c *gin.Context, actor, op string) bool {
	if !a.isDemoActor(actor) {
		return false
	}
	ip, ua := auditFrom(c)
	a.audit.Log(AuditEntry{Kind: AuditDemoDenied, Actor: actor, SourceIP: ip, UA: ua, Result: "denied", Detail: op})
	c.JSON(http.StatusForbidden, gin.H{"error": "demo_denied"})
	return true
}

// writeDossierError 把档案 / 续接服务层的错误翻成 HTTP 状态（只回码）。
func (a *App) writeDossierError(c *gin.Context, err error) {
	code := a.dossierErrorCode(err)
	status := http.StatusConflict
	body := gin.H{}
	if _, rejected := criterionRejectionHints[code]; rejected {
		status = http.StatusBadRequest
	}
	var taken codenameTakenError
	var secret secretLikeError
	var confirm needsConfirmError
	var unmet dependencyUnmetError
	var objects *dossierConflictError
	var exited startExitedError
	var full dossierFullError
	switch {
	case errors.As(err, &full):
		body = full.fields()
	case errors.As(err, &objects):
		body["dossierRevision"], body["conflicts"] = objects.Revision, objects.Conflicts
	case errors.As(err, &exited):
		body["machineId"], body["machine"], body["agent"], body["reason"] = exited.MachineID, exited.Machine, exited.Agent, exited.Code
	case errors.As(err, &unmet):
		body["unmet"] = unmet.Items
	case errors.As(err, &taken):
		body["takenBy"] = taken.TaskID
	case errors.As(err, &secret):
		status = http.StatusBadRequest
		body["kind"] = secret.Kind
	case errors.As(err, &confirm):
		body["reasons"] = confirm.Reasons
	}
	switch code {
	case "invalid_arguments", "codename_invalid", "title_invalid", "brief_too_long", "doc_path_invalid", "doc_too_large", "dossier_full", "secret_like_content",
		"criteria_limit_reached", "reply_limit_reached", "todo_state_invalid", "decision_required", "image_metadata_invalid", "dependency_limit_reached", "dependency_target_invalid":
		status = http.StatusBadRequest
	case "action_not_found", "doc_not_found", "task_not_found", "not_found", "criterion_not_found", "todo_not_found", "dependency_not_found", "dependency_target_not_found":
		status = http.StatusNotFound
	case "action_not_writable", "dossier_not_writable", "machine_denied", "demo_denied", "not_action_host", "not_for_host", "criteria_needs_approval":
		status = http.StatusForbidden
	case "request_unavailable":
		status = http.StatusServiceUnavailable
	}
	body["error"] = code
	c.JSON(status, body)
}

// codenameActor 是网页上用户本人的写入身份。confirmed 只在用户于弹框里点了确认时为真。
func codenameActor(confirmed bool) dossierActor {
	return dossierActor{Kind: dossierActorUser, Confirmed: confirmed}
}

// getCodenameCheck：新建行动时输入代号当场查重。
// 返回 { valid, error?, takenBy? }；takenBy 是占着这个代号的行动（界面据此给链接，含已结束的）。
func (a *App) getCodenameCheck(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	display, key, nerr := normalizeCodename(c.Query("name"))
	if nerr != nil {
		c.JSON(http.StatusOK, gin.H{"valid": false, "error": nerr.Error()})
		return
	}
	if a.tasks == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return
	}
	t, _, found, ferr := a.tasks.FindTaskByCodename(c.Request.Context(), actor, key, a.agentAuth.now())
	if ferr != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return
	}
	c.Header("Cache-Control", "no-store")
	if found {
		c.JSON(http.StatusOK, gin.H{"valid": false, "codename": display, "error": "codename_taken", "takenBy": t.ID, "takenByCodename": t.Codename})
		return
	}
	c.JSON(http.StatusOK, gin.H{"valid": true, "codename": display})
}

// actionDossierView 是行动页「概览 / 文件 / 运行记录」与「查看目标」弹框读的那一份。
type actionDossierView struct {
	Dossier     ext.DossierUsage   `json:"dossier"`
	Digest      actionDigest       `json:"digest"`
	Intakes     []ActionWorkRecord `json:"intakes"`
	Submissions []ActionWorkRecord `json:"submissions"`
	BindingView actionBindingView  `json:"bindingView"`
	Action      actionHeadView     `json:"action"`
	Refs        []ActionRef        `json:"refs"`
	Lanes       []resumeLaneView   `json:"lanes"`
	Todos       []actionTodoView   `json:"todos"`
	Log         []ActionLogEntry   `json:"log"`
	// 档案文件不再整份目录随详情下发（一个行动可达一两百个文件）：详情只带概览与目标弹框要用的几份——
	// 目标 / 启动步骤 / 已定稿的文件（keyDocs，最新版本、不带正文）、文件总数（docsTotal，含按名册生成的计划）、
	// 写入戳（docsStamp，任何新文件 / 新版本都会变，文件页据此刷新）。完整目录走 GET /tasks/:id/files 按页取。
	KeyDocs   []ActionDoc `json:"keyDocs"`
	DocsTotal int         `json:"docsTotal"`
	DocsStamp int         `json:"docsStamp"`
	// 行动概览：达成条件与条件集修订号（申请修改的待决项据它判断期间有没有被改过）。
	Criteria    []ActionCriterion `json:"criteria"`
	CriteriaRev int64             `json:"criteriaRev"`
}

type actionDossierOverview struct {
	Dossier     ext.DossierUsage  `json:"dossier"`
	Action      actionHeadView    `json:"action"`
	KeyDocs     []ActionDoc       `json:"keyDocs"`
	DocsTotal   int               `json:"docsTotal"`
	DocsStamp   int               `json:"docsStamp"`
	Criteria    []ActionCriterion `json:"criteria"`
	CriteriaRev int64             `json:"criteriaRev"`
}

// actionTodoView 是待办加上用户对它的回复（含送达状态）。
type actionTodoView struct {
	ActionTodo
	Replies []ActionTodoReply `json:"replies"`
}

const dossierLogTail = 200

// dossierKeyDocPaths 是详情页要按名取的几份文件：目标（含行动自己指定的目标文件）与启动步骤。
func dossierKeyDocPaths(t AgentTask) []string {
	paths := []string{"目标.md", "启动步骤.md"}
	if t.GoalDocPath != "" && t.GoalDocPath != "目标.md" {
		paths = append(paths, t.GoalDocPath)
	}
	return paths
}

func (a *App) getActionDossier(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	viewName, hasView := c.GetQuery("view")
	if hasView && viewName != "overview" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_view"})
		return
	}
	ctx := c.Request.Context()
	t, err := a.loadCodenameTask(ctx, owner, c.Param("id"))
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	if viewName == "overview" {
		a.getActionDossierOverview(c, owner, t)
		return
	}
	view := actionDossierView{Action: actionHeadOf(t)}
	view.Action.StartFailure = a.startFailureOf(t)
	view.BindingView, err = a.projectActionBinding(ctx, t)
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	if a.dossier == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return
	}
	view.Dossier, err = a.dossierUsage(ctx, owner, t.ID)
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	var e1, e2, e3, e4, e5, e6, e7 error
	var docs ActionDocsSummary
	var todos []ActionTodo
	var lanes []ActionLane
	var replies []ActionTodoReply
	view.Refs, e1 = a.dossier.ListRefs(ctx, owner, t.ID)
	lanes, e2 = a.dossier.ListLanes(ctx, owner, t.ID)
	todos, e3 = a.dossier.ListTodos(ctx, owner, t.ID, false)
	view.Log, e4 = a.dossier.ListLogTail(ctx, owner, t.ID, dossierLogTail)
	docs, e5 = a.dossier.DocsSummary(ctx, owner, t.ID, dossierKeyDocPaths(t))
	view.Criteria, view.CriteriaRev, e6 = a.dossier.ListCriteria(ctx, owner, t.ID)
	replies, e7 = a.dossier.ListTodoReplies(ctx, owner, t.ID)
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil || e5 != nil || e6 != nil || e7 != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return
	}
	// 列表字段永远是数组，前端不必判 null。
	if view.Refs == nil {
		view.Refs = []ActionRef{}
	}
	view.Lanes = a.projectActionLanes(t, lanes, time.Now())
	view.Todos = groupTodoReplies(presentTodos(todos), replies)
	if view.Criteria == nil {
		view.Criteria = []ActionCriterion{}
	}
	if view.Log == nil {
		view.Log = []ActionLogEntry{}
	}
	view.KeyDocs = withLegacyPlanName(docs.KeyFiles)
	view.DocsTotal = docs.Files + 1 // 加上按名册当下生成的「计划.md」，同文件页列表里能看到的一致
	view.DocsStamp = docs.Writes
	projection, err := a.projectActionDigest(ctx, t, "")
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	view.Digest = renderActionDigest(t, projection, "", actionDigestFullBytes)
	view.Lanes = projection.Lanes
	view.Intakes = projection.Intakes
	view.Submissions = projection.Submissions
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, view)
}

func (a *App) getActionDossierOverview(c *gin.Context, owner string, t AgentTask) {
	ctx := c.Request.Context()
	docs, err := a.dossier.DocsSummary(ctx, owner, t.ID, dossierKeyDocPaths(t))
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return
	}
	criteria, rev, err := a.dossier.ListCriteria(ctx, owner, t.ID)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return
	}
	if criteria == nil {
		criteria = []ActionCriterion{}
	}
	usage, err := a.dossierUsage(ctx, owner, t.ID)
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	head := actionHeadOf(t)
	head.StartFailure = a.startFailureOf(t)
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, actionDossierOverview{
		Dossier: usage,
		Action:  head, KeyDocs: withLegacyPlanName(docs.KeyFiles),
		DocsTotal: docs.Files + 1, DocsStamp: docs.Writes,
		Criteria: criteria, CriteriaRev: rev,
	})
}

// patchActionDossier：改简介 / 目标 / 代号 / 启动设定 / 定稿。
//
//	{ "expectedRevision": 3, "confirmed": false, "ops": [ { "op": "set_goal", "text": "…" } ] }
//
// 改已定稿的内容、「定稿」本身、覆盖定稿文件需要确认：没带 confirmed 回 409 confirmation_required（带 reasons），
// 界面据此弹确认，用户点了再带 confirmed:true 重发。
func (a *App) patchActionDossier(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if !a.requireHumanAction(c, "human_identity_required") {
		return
	}
	var req struct {
		ExpectedRevision *uint64     `json:"expectedRevision"`
		Confirmed        bool        `json:"confirmed"`
		Ops              []dossierOp `json:"ops"`
	}
	if decodeStrictJSONBody(c, 4<<20, &req) != nil || req.ExpectedRevision == nil || len(req.Ops) == 0 || len(req.Ops) > 50 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	res, err := a.updateActionDossier(c.Request.Context(), owner, codenameActor(req.Confirmed), c.Param("id"), *req.ExpectedRevision, req.Ops)
	if err != nil {
		// 网页借 upsert_todo 改待办状态被拒时，响应里带一句该走哪个接口（给调用方看，界面不显示）。
		var he hintedError
		if errors.As(err, &he) && he.code == "invalid_arguments" && he.hint != "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": he.code, "hint": he.hint})
			return
		}
		a.writeDossierError(c, err)
		return
	}
	a.broadcastFleet()
	c.JSON(http.StatusOK, res)
}

// getActionDoc：读档案文件的一段。路径放在查询里（含中文与斜杠）。
func (a *App) getActionDoc(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	atoi := func(s string) int {
		n, _ := strconv.Atoi(s)
		return n
	}
	path := strings.TrimSpace(c.Query("path"))
	if !validDocPath(path) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "doc_path_invalid"})
		return
	}
	slice, err := a.readActionDoc(c.Request.Context(), owner, c.Param("id"), path, atoi(c.Query("version")), atoi(c.Query("offset")), atoi(c.Query("limit")))
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, slice)
}

// actionDocVersionView 是文件历史版本的一行：只给类别，不带写入者编号，也不带正文。
type actionDocVersionView struct {
	Version    int       `json:"version"`
	Size       int       `json:"size"`
	SHA256     string    `json:"sha256"`
	Kind       string    `json:"kind"`
	WriterKind string    `json:"writerKind"`
	CreatedAt  time.Time `json:"createdAt"`
}

// actionDocVersionsPage 是一个文件的新到旧版本分页。
type actionDocVersionsPage struct {
	Path       string                 `json:"path"`
	Versions   []actionDocVersionView `json:"versions"`
	NextBefore int                    `json:"nextBefore,omitempty"`
}

// actionDocVersions 是智能体、应用与网页共用的版本历史服务：新到旧、before 为更早版本的上界、不含写入者编号。
func (a *App) actionDocVersions(ctx context.Context, owner string, t AgentTask, path string, before, limit int) (actionDocVersionsPage, error) {
	out := actionDocVersionsPage{Path: path, Versions: []actionDocVersionView{}}
	if limit <= 0 {
		limit = 20
	}
	if limit > 500 {
		limit = 500
	}
	view := func(d ActionDoc) actionDocVersionView {
		return actionDocVersionView{Version: d.Version, Size: d.Size, SHA256: d.SHA256, Kind: d.Kind, WriterKind: d.WriterKind, CreatedAt: d.CreatedAt}
	}
	if path == generatedActionPlanPath {
		if before > 0 && 1 >= before {
			return out, nil
		}
		doc, err := a.generatedActionPlan(ctx, t)
		if err != nil {
			doc = generatedPlanDoc(t.Owner, t.ID)
			doc.Kind, doc.WriterKind = docKindOther, "generated"
		}
		v := view(doc)
		v.Version, v.WriterKind = 1, "generated"
		if v.CreatedAt.IsZero() {
			v.CreatedAt = t.UpdatedAt
		}
		out.Versions = append(out.Versions, v)
		return out, nil
	}
	storedPath := path
	if path == legacyActionPlanPath {
		storedPath = generatedActionPlanPath
	}
	if a.dossier == nil {
		return out, errors.New("request_unavailable")
	}
	docs, err := a.dossier.ListDocVersions(ctx, owner, t.ID, storedPath)
	if err != nil {
		return out, errors.New("request_unavailable")
	}
	if len(docs) == 0 {
		return out, errDocNotFound
	}
	sort.Slice(docs, func(i, j int) bool { return docs[i].Version > docs[j].Version })
	filtered := docs[:0]
	for _, d := range docs {
		if before <= 0 || d.Version < before {
			filtered = append(filtered, d)
		}
	}
	if len(filtered) > limit {
		filtered = filtered[:limit]
		out.NextBefore = filtered[len(filtered)-1].Version
	}
	for _, d := range filtered {
		out.Versions = append(out.Versions, view(d))
	}
	return out, nil
}

// getActionDocVersions：一个文件的全部版本（不带正文，也不带写入者编号）。
func (a *App) getActionDocVersions(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	path := strings.TrimSpace(c.Query("path"))
	if !validDocPath(path) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "doc_path_invalid"})
		return
	}
	t, err := a.loadCodenameTask(c.Request.Context(), owner, c.Param("id"))
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	page, err := a.actionDocVersions(c.Request.Context(), owner, t, path, 0, 500)
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"versions": page.Versions})
}

// deleteActionDraftHandler：删除一条还没启动的草稿（软删除，代号保留 30 天）。点了弹框里的确认才会到这里。
func (a *App) deleteActionDraftHandler(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if !a.requireHumanAction(c, "human_identity_required") {
		return
	}
	if err := a.deleteActionDraft(c.Request.Context(), owner, codenameActor(true), c.Param("id")); err != nil {
		a.writeDossierError(c, err)
		return
	}
	a.broadcastFleet()
	c.JSON(http.StatusOK, gin.H{"status": "deleted"})
}

// startRequest 是「启动 / 继续 / 换主持」弹框提交的内容。预览与执行共用同一组字段。
type startRequest struct {
	Tier         string `json:"tier,omitempty"`
	MachineID    string `json:"machineId"`
	Workspace    string `json:"workspace"`
	Agent        string `json:"agent"`
	Model        string `json:"model"`
	Effort       string `json:"effort"`
	KeepPrevious bool   `json:"keepPrevious"`
	// 发起方看到的情形：预览里的 mode / 当时的主持。此刻已经变了就回 handoff_conflict。
	ExpectedMode string `json:"expectedMode"`
	ExpectedMain string `json:"expectedMain"`
	// Key：这次确认的幂等键（弹框每次打开生成一个），重复点只起一个主持。
	Key string `json:"key"`
	// AskPrevious：换主持时先请原来的主持写一份交接说明。
	AskPrevious bool `json:"askPrevious"`
}

func (r startRequest) params(taskID string) actionStartParams {
	return actionStartParams{
		TaskID: taskID, Tier: strings.TrimSpace(r.Tier), MachineID: strings.TrimSpace(r.MachineID), Workspace: strings.TrimSpace(r.Workspace), Agent: strings.TrimSpace(r.Agent),
		Model: strings.TrimSpace(r.Model), Effort: strings.TrimSpace(r.Effort), KeepPrevious: r.KeepPrevious,
		ExpectedMode: r.ExpectedMode, ExpectedMain: r.ExpectedMain, Key: r.Key, By: handoffByUser,
	}
}

// postActionStartPlan：弹框要给用户看的预览（不改任何状态）。
func (a *App) postActionStartPlan(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	var req startRequest
	if decodeStrictJSONBody(c, 64<<10, &req) != nil || len(req.Key) > 128 || len(req.ExpectedMain) > 160 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	p := req.params(c.Param("id"))
	plan, err := a.planActionStart(c.Request.Context(), owner, codenameActor(false), p)
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	// 机器掉线 / 名额用完：预览里先说，不等点了确认才发现。
	if code := a.companionStartPrecheck(owner, plan.Params.MachineID); code != "" {
		plan.Warnings = append(plan.Warnings, "start_blocked:"+taskStartCode(code))
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, plan)
}

// postActionStart：用户在弹框里点了「开始主持」。
func (a *App) postActionStart(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if !a.requireHumanAction(c, "human_identity_required") {
		return
	}
	var req startRequest
	// 确认要绑定到用户看过的那份预览：情形必填；换主持时当时的主持也必填。
	if decodeStrictJSONBody(c, 64<<10, &req) != nil || len(req.Key) > 128 || len(req.ExpectedMain) > 160 || req.Key == "" ||
		req.ExpectedMode == "" || (req.ExpectedMode == startModeHandover && req.ExpectedMain == "") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	p := req.params(c.Param("id"))
	actor := codenameActor(true)
	var out map[string]any
	if req.AskPrevious {
		out, err = a.requestActionHandover(c.Request.Context(), owner, actor, p, true)
	} else {
		out, err = a.executeActionStart(c.Request.Context(), owner, actor, p)
	}
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	a.broadcastFleet()
	c.JSON(http.StatusOK, out)
}

// writeDossierErrorWithDraft：新建带代号的行动，启动那一步失败时草稿已经存下了，把它的编号一并回给界面。
func (a *App) writeDossierErrorWithDraft(c *gin.Context, err error, draftID string) {
	if draftID == "" {
		a.writeDossierError(c, err)
		return
	}
	code := a.dossierErrorCode(err)
	status := http.StatusConflict
	switch code {
	case "invalid_arguments", "codename_invalid", "title_invalid", "brief_too_long", "secret_like_content":
		status = http.StatusBadRequest
	case "machine_denied":
		status = http.StatusForbidden
	case "request_unavailable":
		status = http.StatusServiceUnavailable
	}
	c.JSON(status, gin.H{"error": code, "draftTaskId": draftID})
}

// postTaskDraft：新建行动时点了「先存下，稍后启动」。不起会话、不占名额。
func (a *App) postTaskDraft(c *gin.Context, owner, codename, brief, goal string, launch *actionLaunchSpec) {
	if launch != nil && launch.MachineID != "" && !a.ownsMachine(owner, launch.MachineID) {
		launch.MachineID = ""
	}
	head, err := a.createActionDraft(c.Request.Context(), owner, codenameActor(true), createDraftInput{Codename: codename, Brief: brief, Goal: goal, Launch: launch})
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	a.broadcastFleet()
	c.JSON(http.StatusOK, gin.H{"taskId": head.ID, "state": head.State, "codename": head.Codename})
}

// startCodenameTask：新建带代号的行动并马上启动。检查都在建草稿之前做完（一次失败的启动不该白留一条草稿）；
// 启动那一步仍可能失败（机器刚掉线），这时草稿保留、编号回给界面，用户可以稍后再启动。
// started 是启动那一步的返回（含 defaultsError / defaultsEffective），调用方挑要回给界面的字段。
func (a *App) startCodenameTask(ctx context.Context, owner, codename, brief, goal string, p actionStartParams) (taskID, sessionID, draftID string, started map[string]any, err error) {
	if err = a.validateStart(ctx, owner, codenameActor(true), p); err != nil {
		return
	}
	if code := a.companionStartPrecheck(owner, p.MachineID); code != "" {
		err = errors.New(taskStartCode(code))
		return
	}
	launch := &actionLaunchSpec{MachineID: p.MachineID, Workspace: p.Workspace, Agent: p.Agent, Model: p.Model, Effort: p.Effort}
	head, cerr := a.createActionDraft(ctx, owner, codenameActor(true), createDraftInput{Codename: codename, Brief: brief, Goal: goal, Launch: launch})
	if cerr != nil {
		err = cerr
		return
	}
	p.TaskID, p.Key, p.By = head.ID, newTaskID(), handoffByUser
	out, serr := a.executeActionStart(ctx, owner, codenameActor(true), p)
	if serr != nil {
		return "", "", head.ID, nil, serr
	}
	sid, _ := out["sessionId"].(string)
	return head.ID, sid, "", out, nil
}

// postActionRename：给行动改名 / 补代号（任何状态的行动都行，已结束的也一样）。
//
//	{ "name": "牵线", "asCodename": true, "expectedRevision": 3, "expectedTitle": "…" }
//
// 代号行动改的是代号（带 expectedRevision 做并发保护），普通行动改的是标题；asCodename 把普通行动升级为代号行动。
// 撞名回 409 codename_taken（带 takenBy）；别处先改过回 409 conflict（带现状）。
func (a *App) postActionRename(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if !a.requireHumanAction(c, "human_identity_required") {
		return
	}
	var req struct {
		Name             string  `json:"name"`
		AsCodename       bool    `json:"asCodename"`
		ExpectedRevision *uint64 `json:"expectedRevision"`
		ExpectedTitle    *string `json:"expectedTitle"`
	}
	if decodeStrictJSONBody(c, 16<<10, &req) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	res, err := a.renameAction(c.Request.Context(), owner, codenameActor(true), c.Param("id"), renameActionInput{
		Name: req.Name, AsCodename: req.AsCodename, ExpectedRev: req.ExpectedRevision, ExpectedTitle: req.ExpectedTitle,
	})
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	if res.Changed {
		a.broadcastFleet()
	}
	c.JSON(http.StatusOK, res)
}

// postSessionCodename：用户在一段对话上点「起代号」（对话还没有行动、也没派过活时就是这里）。
//
//	{ "name": "牵线" }
//
// 与 MCP 里主对话不传 actionId 起代号是同一套逻辑（renameConversationAction）：代号占用与建行动在同一个事务里，
// 撞名回 409 codename_taken（带 takenBy）、什么都不建；对话已经属于某条行动就走原来的改名 / 补代号。只收本人身份；
// 只有有人在看的交互会话能起（shell 终端、无人值守的一次性调用都不行），别人的会话回 403。
func (a *App) postSessionCodename(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if !a.requireHumanAction(c, "human_identity_required") {
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if decodeStrictJSONBody(c, 16<<10, &req) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	sid := c.Param("id")
	if s, ok := a.sessions.Get(sid); ok && a.ownsMachine(owner, s.MachineID) && (!s.TUI || s.Kind == wire.SessionKindShell || (s.EndedAt != nil && s.TaskID == "")) {
		c.JSON(http.StatusConflict, gin.H{"error": "session_not_nameable"})
		return
	}
	res, err := a.renameConversationAction(c.Request.Context(), owner, codenameActor(true), sid, renameActionInput{Name: req.Name, AsCodename: true})
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	if res.Changed {
		a.broadcastFleet()
	}
	c.JSON(http.StatusOK, res)
}
