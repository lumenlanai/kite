package relay

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// action_dependency_api.go —— 草稿先后依赖的网页接口。薄壳：校验、求值、成环检测都在 action_dependency.go，
// MCP（action_dependency_mcp.go）走同一批服务层方法，两边是同一份服务端状态。失败只回稳定码，文案由前端按码查。

func (a *App) installActionDependencyRoutes(web *gin.RouterGroup) {
	web.GET("/tasks/:id/dependencies", a.getActionDependencies)
	web.POST("/tasks/:id/dependencies", a.denyDemoCode("action.dependency.write"), a.postActionDependency)
	web.DELETE("/tasks/:id/dependencies/:depId", a.denyDemoCode("action.dependency.write"), a.deleteActionDependencyHandler)
}

// actionDependenciesView 是行动页读的那一份：依赖列表加「现在能不能启动」。
type actionDependenciesView struct {
	Dependencies []dependencyView `json:"dependencies"`
	// CanLaunch：依赖全部满足（没有依赖也算）。启动本身还要过启动闸门，这里只是给界面决定按钮可不可点。
	CanLaunch bool `json:"canLaunch"`
}

func newDependenciesView(views []dependencyView) actionDependenciesView {
	if views == nil {
		views = []dependencyView{}
	}
	ok := true
	for _, v := range views {
		ok = ok && v.Satisfied
	}
	return actionDependenciesView{Dependencies: views, CanLaunch: ok}
}

func (a *App) getActionDependencies(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	ctx := c.Request.Context()
	t, err := a.loadCodenameTask(ctx, owner, c.Param("id"))
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	// 启动过的行动不再等任何事；草稿以外一律回空。
	if t.codenameState() != actionStateDraft {
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, newDependenciesView(nil))
		return
	}
	deps, err := a.dossier.ListDependencies(ctx, owner, t.ID)
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	views := a.evaluateDependencyList(ctx, a.newSharedDependencyEvaluator(owner), deps)
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, newDependenciesView(views))
}

func (a *App) postActionDependency(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if !a.requireHumanAction(c, "human_identity_required") {
		return
	}
	var req struct {
		DependsOn dependencyInput `json:"dependsOn"`
	}
	if decodeStrictJSONBody(c, 16<<10, &req) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	view, created, err := a.addActionDependency(c.Request.Context(), owner, codenameActor(true), c.Param("id"), req.DependsOn)
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"dependency": view, "created": created})
}

func (a *App) deleteActionDependencyHandler(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if !a.requireHumanAction(c, "human_identity_required") {
		return
	}
	if err := a.removeActionDependency(c.Request.Context(), owner, codenameActor(true), c.Param("id"), c.Param("depId")); err != nil {
		a.writeDossierError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "removed"})
}
