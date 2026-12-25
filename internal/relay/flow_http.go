package relay

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/internal/relay/flows"
	"github.com/lumenlanai/kite/wire"
)

// The routes of release flows and test environments. Each one checks who is
// asking first. Flows are saved, read and previewed, and runs read, requested
// and controlled; the others answer that the feature is not available yet.
func (a *App) registerFlowRoutes(web *gin.RouterGroup) {
	if a.cfg.opsOff || a.cfg.mcpServicesOff {
		return
	}
	a.flow.planner, a.flow.tools = a.previewFlow, flowPlugins{a}
	read, write := a.flowStub(false), a.flowStub(true)
	web.GET("/flows", a.getFlows)
	web.POST("/flows", a.postFlow)
	web.GET("/flows/:id", a.getFlow)
	web.POST("/flows/:id/preview", a.postFlowPreview)
	web.GET("/flow-runs", a.getFlowRuns)
	web.POST("/flow-runs", a.postFlowRun)
	web.GET("/flow-runs/:id", a.getFlowRun)
	web.GET("/flow-runs/:id/events", a.getFlowRunEvents)
	web.POST("/flow-runs/:id/decide", a.postFlowDecide)
	web.POST("/flow-runs/:id/control", a.postFlowControl)
	web.GET("/flow-grants", read)
	// Letting agents start runs on their own also takes the operation password.
	// Taking that back does not.
	web.POST("/flow-grants", a.postFlowGrant)
	web.DELETE("/flow-grants", write)
}

// flowStub admits a reader, or for a write only the user's own web session.
func (a *App) flowStub(write bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := a.mcpWebActor(c, write); ok {
			writeFlowError(c, flowUnavailable())
		}
	}
}

func (a *App) postFlowGrant(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if ok && a.requireOpPassword(c, actor) {
		writeFlowError(c, flowUnavailable())
	}
}

func (a *App) postFlowRun(c *gin.Context) {
	owner, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	var in wire.RequestRun
	if err := c.ShouldBindJSON(&in); err != nil {
		writeFlowError(c, flowRefusal(wire.FlowErrInvalid))
		return
	}
	writeFlowRun(c)(a.flowRequest(c.Request.Context(), flowWebCaller(owner), in))
}

// postFlowDecide takes the user's own answer to what a run asks.
func (a *App) postFlowDecide(c *gin.Context) {
	owner, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	var in wire.FlowDecision
	if err := c.ShouldBindJSON(&in); err != nil {
		writeFlowError(c, flowRefusal(wire.FlowErrInvalid))
		return
	}
	writeFlowRun(c)(a.decideFlowUndo(c.Request.Context(), owner, c.Param("id"), in.PlanDigest, in.Approve))
}

func (a *App) postFlowControl(c *gin.Context) {
	owner, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	var in wire.FlowControl
	if err := c.ShouldBindJSON(&in); err != nil {
		writeFlowError(c, flowRefusal(wire.FlowErrInvalid))
		return
	}
	writeFlowRun(c)(a.flowControl(c.Request.Context(), flowWebCaller(owner), c.Param("id"), in.Action, in.ExpectedRev))
}

func flowWebCaller(owner string) flows.Caller {
	return flows.Caller{Kind: flows.CallerWeb, Owner: owner, Actor: wire.OpsActor{Kind: "me"}}
}

func writeFlowRun(c *gin.Context) func(wire.FlowRun, error) {
	return func(run wire.FlowRun, err error) {
		if err != nil {
			writeFlowError(c, err)
			return
		}
		c.JSON(http.StatusOK, run)
	}
}

func flowUnavailable() error {
	return &flows.Error{FlowErrorResponse: wire.FlowErrorResponse{Code: wire.FlowErrUnavailable}}
}

// writeFlowError sends a flow refusal with its details. Anything else is an
// internal error: the cause is not sent.
func writeFlowError(c *gin.Context, err error) {
	body := wire.FlowErrorResponse{Code: "internal_error"}
	var refused *flows.Error
	if errors.As(err, &refused) {
		body = refused.FlowErrorResponse
	}
	c.JSON(mcpWebStatus(body.Code), body)
}
