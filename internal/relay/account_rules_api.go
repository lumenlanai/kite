package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// Only handlers which have authenticated a human may install this context value.
type ruleWebWriterKey struct{}

func (a *App) installAccountRulesRoutes(web *gin.RouterGroup) {
	web.GET("/rules", a.getAccountRules)
	web.GET("/rules/sources", a.getAccountRuleSources)
	web.POST("/rules", a.denyDemoCode("rules.write"), a.writeAccountRule(sessiontools.WriteRule))
	web.PATCH("/rules/:id", a.denyDemoCode("rules.write"), a.writeAccountRule(sessiontools.UpdateRule))
	web.POST("/rules/merge", a.denyDemoCode("rules.write"), a.writeAccountRule(sessiontools.MergeRules))
	web.POST("/rules/:id/retire", a.denyDemoCode("rules.write"), a.writeAccountRule(sessiontools.RetireRule))
	web.POST("/rules/:id/restore", a.denyDemoCode("rules.write"), a.writeAccountRule(sessiontools.RestoreRule))
}

func (a *App) getAccountRules(c *gin.Context) {
	owner, ok := a.overviewWebOwner(c)
	if !ok {
		return
	}
	detail := c.Query("includeDetail")
	if detail != "" && detail != "0" && detail != "false" && detail != "1" && detail != "true" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	raw, _ := json.Marshal(listRulesArgs{State: c.Query("state"), Scene: c.Query("scene"), IncludeDetail: detail == "1" || detail == "true"})
	if a.rules == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return
	}
	out, err := a.listRulesTool(c.Request.Context(), owner, raw)
	if err != nil {
		a.writeAccountRuleError(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

func (a *App) getAccountRuleSources(c *gin.Context) {
	owner, ok := a.overviewWebOwner(c)
	if !ok {
		return
	}
	if a.tasks == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return
	}
	tasks, err := a.tasks.ListTasksByKind(c.Request.Context(), owner, "codename", 30)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return
	}
	type source struct {
		ID       string     `json:"id"`
		Codename string     `json:"codename"`
		EndedAt  *time.Time `json:"endedAt"`
	}
	out := make([]source, 0, len(tasks))
	for _, task := range tasks {
		out = append(out, source{task.ID, task.Codename, task.EndedAt})
	}
	c.JSON(http.StatusOK, out)
}

func (a *App) writeAccountRule(tool string) gin.HandlerFunc {
	return func(c *gin.Context) {
		owner, ok := a.overviewWebOwner(c)
		if !ok {
			return
		}
		var body map[string]json.RawMessage
		if decodeStrictJSONBody(c, 64<<10, &body) != nil || body == nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
			return
		}
		if id := c.Param("id"); id != "" {
			if supplied, exists := body["ruleId"]; exists {
				var ruleID string
				if json.Unmarshal(supplied, &ruleID) != nil || ruleID != id {
					c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
					return
				}
			}
			body["ruleId"], _ = json.Marshal(id)
		}
		if raw, present := body["sources"]; present {
			var sources []ruleSourceArg
			if string(raw) == "null" || json.Unmarshal(raw, &sources) != nil {
				c.JSON(http.StatusUnprocessableEntity, gin.H{"error": ruleCodeSourceInvalid})
				return
			}
			for _, source := range sources {
				if source.Kind != "action" {
					c.JSON(http.StatusUnprocessableEntity, gin.H{"error": ruleCodeSourceInvalid})
					return
				}
			}
		}
		if _, present := body["idempotencyKey"]; !present {
			body["idempotencyKey"], _ = json.Marshal("web:" + ruleArgsSHA(struct {
				Tool string
				Body map[string]json.RawMessage
			}{tool, body}))
		}
		raw, err := json.Marshal(body)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
			return
		}
		ctx := context.WithValue(c.Request.Context(), ruleWebWriterKey{}, ruleWriter{Kind: ruleWriterUser, ID: owner})
		out, err := a.dispatchRuleTool(ctx, agentCredential{Owner: owner}, tool, raw)
		if err != nil {
			a.writeAccountRuleError(c, err)
			return
		}
		c.JSON(http.StatusOK, out)
	}
}

func (a *App) writeAccountRuleError(c *gin.Context, err error) {
	var refusal *ruleError
	if errors.As(err, &refusal) {
		status := http.StatusUnprocessableEntity
		switch refusal.code {
		case ruleCodeNotFound, ruleCodeSourceNotFound:
			status = http.StatusNotFound
		case ruleCodeLimitReached, ruleCodeConflict, ruleCodeVersionConflict, ruleCodeIdemReused, ruleCodeRetired, ruleCodeNotRetired:
			status = http.StatusConflict
		case ruleCodeWriteNotAllowed:
			status = http.StatusForbidden
		}
		c.JSON(status, refusal.detail())
		return
	}
	if errors.Is(err, errInvalidArguments) || strings.Contains(err.Error(), "invalid_arguments") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
}
