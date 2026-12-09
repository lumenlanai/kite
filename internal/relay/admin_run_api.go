package relay

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) adminWebOwner(c *gin.Context) string {
	if !a.isUserWebSession(c) {
		return ""
	}
	owner, err := a.resolveWebActor(c)
	if err != nil || isDevEscapeActor(owner) {
		return ""
	}
	return owner
}

func replyAdminRunError(c *gin.Context, err *adminRunError) {
	status := http.StatusConflict
	switch err.code {
	case "not_found":
		status = http.StatusNotFound
	case "invalid_arguments", "template_args_invalid", "template_unknown":
		status = http.StatusBadRequest
	case "scope_denied":
		status = http.StatusForbidden
	}
	out := gin.H{"error": err.code}
	if err.reason != "" {
		out["reason"] = err.reason
	}
	if err.field != "" {
		out["field"] = err.field
	}
	if err.runID != "" {
		out["runId"] = err.runID
	}
	c.JSON(status, out)
}

func (a *App) postAdminRun(c *gin.Context) {
	owner := a.adminWebOwner(c)
	if owner == "" {
		replyAdminRunError(c, &adminRunError{code: "not_found"})
		return
	}
	var args struct {
		MachineID string            `json:"machineId"`
		Template  string            `json:"template"`
		Args      map[string]string `json:"args"`
		RequestID string            `json:"requestId"`
	}
	if c.ShouldBindJSON(&args) != nil || !ids.ValidIdemKey(args.RequestID) {
		replyAdminRunError(c, &adminRunError{code: "invalid_arguments"})
		return
	}
	locale := "en"
	if strings.HasPrefix(strings.ToLower(c.GetHeader("Accept-Language")), "zh") {
		locale = "zh"
	}
	r, err := a.createAdminRun(owner, args.MachineID, args.RequestID, locale,
		wire.AdminRunRequest{Kind: "template", Template: args.Template, Args: args.Args},
		adminInitiator{name: agenttext.T(agenttext.Normalize(locale), "admin_run.initiator_user", nil)})
	if err != nil {
		replyAdminRunError(c, err)
		return
	}
	out := gin.H{"runId": r.id, "state": r.state()}
	if decision := r.decisionID(); decision != "" {
		out["decisionId"] = decision
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusCreated, out)
}

func (a *App) getAdminRun(c *gin.Context) {
	owner := a.adminWebOwner(c)
	r, ok := a.adminRuns.lookup(owner, c.Param("runId"))
	if !ok || !a.adminOwns(owner, r.machineID) {
		replyAdminRunError(c, &adminRunError{code: "not_found"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, adminRunProjection(r, true))
}

func (a *App) postAdminRunCancel(c *gin.Context) {
	owner := a.adminWebOwner(c)
	r, err := a.cancelAdminRun(owner, c.Param("runId"), "")
	if err != nil {
		replyAdminRunError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"state": r.state()})
}
