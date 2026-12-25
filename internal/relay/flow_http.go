package relay

import (
	"errors"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/internal/relay/flows"
	"github.com/lumenlanai/kite/wire"
)

// The routes of release flows and test environments. Those of runs and grants
// check who is asking and then answer that the feature is not available yet:
// the engine behind them is not wired in.
func (a *App) registerFlowRoutes(web *gin.RouterGroup) {
	if a.cfg.opsOff || a.cfg.mcpServicesOff {
		return
	}
	read, write := a.flowStub(false), a.flowStub(true)
	web.GET("/flows", a.getFlows)
	web.POST("/flows", a.postFlow)
	web.GET("/flows/:id", a.getFlow)
	web.POST("/flows/:id/preview", a.postFlowPreview)
	web.GET("/flow-runs", read)
	web.POST("/flow-runs", write)
	web.GET("/flow-runs/:id", read)
	web.GET("/flow-runs/:id/events", read)
	web.POST("/flow-runs/:id/decide", write)
	web.POST("/flow-runs/:id/control", write)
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
