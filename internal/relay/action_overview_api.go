package relay

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
)

// action_overview_api.go —— 行动概览的网页接口（W2，设计）。
//
// 只做一层薄壳：权限、幂等、审计、通知都在 action_overview_service.go。这些接口都是用户本人在网页上操作：
// 登录会话 + requireHumanAction（委托短票和智能体凭据走不到这里，它们用 MCP 工具）+ 演示账号不可写。
// 网页**没有**改状态与进度的入口：改条件的接口收到 state / progress / note / evidence 一律 invalid_arguments（严格解码）。
// 失败只回稳定码，文案由前端按码查。

func (a *App) installActionOverviewRoutes(web *gin.RouterGroup) {
	web.POST("/tasks/:id/todos/:todoId/state", a.denyDemoCode("action.todo.state"), a.postTodoState)
	web.POST("/tasks/:id/todos/:todoId/replies", a.denyDemoCode("action.todo.reply"), a.postTodoReply)
	web.POST("/tasks/:id/criteria", a.denyDemoCode("action.criteria.write"), a.postCriterion)
	web.PATCH("/tasks/:id/criteria/:cid", a.denyDemoCode("action.criteria.write"), a.patchCriterion)
	web.DELETE("/tasks/:id/criteria/:cid", a.denyDemoCode("action.criteria.write"), a.deleteCriterion)
	a.installCriterionResolveRoutes(web)
}

// overviewWebOwner：登录 + 人在操作。失败时已写响应。
func (a *App) overviewWebOwner(c *gin.Context) (string, bool) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return "", false
	}
	if !a.requireHumanAction(c, "human_identity_required") {
		return "", false
	}
	return owner, true
}

func todoIDParam(c *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(c.Param("todoId"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return 0, false
	}
	return id, true
}

func (a *App) postTodoState(c *gin.Context) {
	owner, ok := a.overviewWebOwner(c)
	if !ok {
		return
	}
	todoID, ok := todoIDParam(c)
	if !ok {
		return
	}
	var req struct {
		State           string `json:"state"`
		ExpectedVersion int    `json:"expectedVersion"`
		Key             string `json:"key"`
	}
	if decodeStrictJSONBody(c, 4<<10, &req) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	res, err := a.setTodoState(c.Request.Context(), owner, codenameActor(false), c.Param("id"), todoID, req.State, req.ExpectedVersion, req.Key)
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	a.broadcastFleet()
	c.JSON(http.StatusOK, gin.H{"todo": res.Todo, "changed": res.Changed})
}

func (a *App) postTodoReply(c *gin.Context) {
	owner, ok := a.overviewWebOwner(c)
	if !ok {
		return
	}
	todoID, ok := todoIDParam(c)
	if !ok {
		return
	}
	var req struct {
		Text string `json:"text"`
		Key  string `json:"key"`
	}
	if decodeStrictJSONBody(c, 16<<10, &req) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	res, err := a.replyTodo(c.Request.Context(), owner, codenameActor(false), c.Param("id"), todoID, req.Text, req.Key)
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	a.broadcastFleet()
	c.JSON(http.StatusOK, gin.H{"reply": res.Reply, "delivery": res.Reply.Delivery})
}

func (a *App) criteriaReply(c *gin.Context, res criteriaChangeResult) {
	a.broadcastFleet()
	items := res.Items
	if items == nil {
		items = []ActionCriterion{}
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "criteriaRev": res.CriteriaRev, "dossierRevision": res.Revision})
}

func (a *App) postCriterion(c *gin.Context) {
	owner, ok := a.overviewWebOwner(c)
	if !ok {
		return
	}
	var req struct {
		Title     string  `json:"title"`
		Detail    *string `json:"detail"`
		SortOrder *int    `json:"sortOrder"`
		Key       string  `json:"key"`
	}
	if decodeStrictJSONBody(c, 16<<10, &req) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	res, err := a.userEditCriteria(c.Request.Context(), owner, codenameActor(false), c.Param("id"),
		[]CriteriaOp{{Op: criteriaOpAdd, Title: &req.Title, Detail: req.Detail, SortOrder: req.SortOrder}}, req.Key)
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	a.criteriaReply(c, res)
}

func (a *App) patchCriterion(c *gin.Context) {
	owner, ok := a.overviewWebOwner(c)
	if !ok {
		return
	}
	var req struct {
		Title           *string `json:"title"`
		Detail          *string `json:"detail"`
		SortOrder       *int    `json:"sortOrder"`
		ExpectedVersion *int    `json:"expectedVersion"`
		Key             string  `json:"key"`
	}
	// 严格解码：带了 state / progress / note / evidence 之类网页没有入口的字段就是 invalid_arguments。
	if decodeStrictJSONBody(c, 16<<10, &req) != nil || req.ExpectedVersion == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	res, err := a.userEditCriteria(c.Request.Context(), owner, codenameActor(false), c.Param("id"),
		[]CriteriaOp{{Op: criteriaOpEdit, ID: c.Param("cid"), Title: req.Title, Detail: req.Detail, SortOrder: req.SortOrder, ExpectedVersion: req.ExpectedVersion}}, req.Key)
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	a.criteriaReply(c, res)
}

func (a *App) deleteCriterion(c *gin.Context) {
	owner, ok := a.overviewWebOwner(c)
	if !ok {
		return
	}
	var req struct {
		ExpectedVersion *int   `json:"expectedVersion"`
		Key             string `json:"key"`
	}
	if decodeStrictJSONBody(c, 4<<10, &req) != nil || req.ExpectedVersion == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	res, err := a.userEditCriteria(c.Request.Context(), owner, codenameActor(false), c.Param("id"),
		[]CriteriaOp{{Op: criteriaOpRemove, ID: c.Param("cid"), ExpectedVersion: req.ExpectedVersion}}, req.Key)
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	a.criteriaReply(c, res)
}
