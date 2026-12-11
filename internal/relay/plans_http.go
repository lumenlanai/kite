package relay

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

type projectPlanInput struct {
	PlanID          string `json:"planId"`
	Project         string `json:"project"`
	Title           string `json:"title"`
	Markdown        string `json:"markdown"`
	ExpectedVersion *int   `json:"expectedVersion"`
}

func (in projectPlanInput) write() ext.PlanWrite {
	return ext.PlanWrite{
		PlanID: in.PlanID, Project: in.Project, Title: in.Title, Markdown: in.Markdown,
		ExpectedVersion: in.ExpectedVersion, SourceKind: "manual",
	}
}

func (a *App) registerProjectPlanRoutes(web *gin.RouterGroup) {
	web.GET("/plans", a.getProjectPlans)
	web.GET("/plans/:id", a.getProjectPlan)
	web.GET("/plans/:id/download", a.downloadProjectPlan)
	web.POST("/plans", a.denyDemo("plans.save"), a.postProjectPlan)
	web.GET("/object-storage", a.getObjectStorage)
}

func groupPageLimit(raw string, fallback, maximum int) int {
	n, _ := strconv.Atoi(raw)
	if n < 1 {
		return fallback
	}
	return min(n, maximum)
}

func (a *App) planSummaryView(owner string, plan ext.PlanSummary) wire.PlanSummaryView {
	out := wire.PlanSummaryView{
		PlanID: plan.PlanID, Project: plan.Project, Title: plan.Title, Version: plan.Version,
		From: wire.PlanSourceView{Kind: plan.SourceKind}, SavedAt: plan.SavedAt,
	}
	if plan.SourceKind == "group_topic" {
		out.From.TopicID = plan.SourceRef
	}
	return out
}

func (a *App) getProjectPlans(c *gin.Context) {
	owner := webActor(c)
	project, after := c.Query("project"), c.Query("after")
	limit := groupPageLimit(c.Query("limit"), 30, 50)
	plans, next, err := a.projectPlans().ListPlans(c.Request.Context(), owner, project, after, limit)
	if err != nil {
		groupHTTPError(c, err)
		return
	}
	views := make([]wire.PlanSummaryView, 0, len(plans))
	for _, plan := range plans {
		views = append(views, a.planSummaryView(owner, plan))
	}
	c.JSON(http.StatusOK, gin.H{"plans": views, "next": next})
}

func (a *App) readProjectPlan(c *gin.Context) (ext.PlanDoc, bool) {
	version := 0
	if raw := c.Query("version"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 {
			groupHTTPError(c, errInvalidArguments)
			return ext.PlanDoc{}, false
		}
		version = parsed
	}
	doc, err := a.projectPlans().ReadPlan(c.Request.Context(), webActor(c), c.Param("id"), version)
	if err != nil {
		groupHTTPError(c, err)
		return ext.PlanDoc{}, false
	}
	return doc, true
}

func (a *App) getProjectPlan(c *gin.Context) {
	if doc, ok := a.readProjectPlan(c); ok {
		c.JSON(http.StatusOK, wire.PlanDocView{PlanSummaryView: a.planSummaryView(webActor(c), doc.PlanSummary), Markdown: doc.Markdown})
	}
}

func (a *App) downloadProjectPlan(c *gin.Context) {
	if doc, ok := a.readProjectPlan(c); ok {
		filename := strings.ReplaceAll(url.QueryEscape(doc.Title+".md"), "+", "%20")
		c.Header("Content-Disposition", "attachment; filename*=UTF-8''"+filename)
		c.Data(http.StatusOK, "text/markdown; charset=utf-8", []byte(doc.Markdown))
	}
}

func (a *App) postProjectPlan(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 13<<20)
	var input projectPlanInput
	if err := c.ShouldBindJSON(&input); err != nil {
		groupHTTPError(c, errInvalidArguments)
		return
	}
	receipt, err := a.projectPlans().SavePlan(c.Request.Context(), webActor(c), input.write())
	if err != nil {
		groupHTTPError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"planId": receipt.PlanID, "version": receipt.Version, "created": receipt.Created, "link": projectPlanLink(receipt)})
}

func projectPlanLink(receipt ext.PlanReceipt) string {
	return "/v1/plans/" + url.PathEscape(receipt.PlanID) + "?version=" + strconv.Itoa(receipt.Version)
}

func (a *App) getObjectStorage(c *gin.Context) {
	view, err := a.objectStorageView(c.Request.Context(), webActor(c))
	if err != nil {
		groupHTTPError(c, err)
		return
	}
	c.JSON(http.StatusOK, view)
}
