package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/jsonx"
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

// ── 应用桥接：守则 ───────────────────────────────────────────────────────────
//
// 应用里保存守则与网页是同一份状态：写入者记为用户本人（不受「成员不能写」限制），
// 走 agentRuleTool 以留下 auditRuleWrite 审计；幂等键由桥接填，出处与网页同样只收本人行动。

func init() {
	card := func(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
		return appRuleCard(a, ctx, call)
	}
	appWriteRegisterAll(map[string]appWrite{
		sessiontools.WriteRule:   {class: appWriteDirect, run: appRuleWrite, card: card},
		sessiontools.UpdateRule:  {class: appWriteDirect, run: appRuleWrite, card: card},
		sessiontools.MergeRules:  {class: appWriteDirect, run: appRuleWrite, card: card},
		sessiontools.RetireRule:  {class: appWriteDirect, run: appRuleWrite, card: card},
		sessiontools.RestoreRule: {class: appWriteDirect, run: appRuleWrite, card: card},
	})
}

func appRuleWrite(a *App, ctx context.Context, call appWriteCall) (any, error) {
	if a.rules == nil {
		return nil, errors.New("request_unavailable")
	}
	if call.key != "" {
		call.args = appWriteArgsWithKey(call.args, call.key)
	}
	if err := checkAppRuleSources(call.args); err != nil {
		return nil, err
	}
	cred, _ := ctx.Value(sessionToolAgentKey{}).(agentCredential)
	if cred.Owner == "" {
		cred = agentCredential{ID: "user:" + call.actor, Owner: call.actor, Scopes: agentScopes}
	}
	ctx = context.WithValue(ctx, ruleWebWriterKey{}, ruleWriter{Kind: ruleWriterUser, ID: call.actor})
	return a.agentRuleTool(ctx, cred, call.tool, call.args)
}

// checkAppRuleSources mirrors the web API: an application may cite only the
// user's own actions. Ownership itself is checked by verifyRuleSources inside
// the shared rule commit path.
func checkAppRuleSources(raw json.RawMessage) error {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil // 形态不对交给守则工具的严格解码报 invalid_arguments。
	}
	var sourceKeys []string
	for key := range fields {
		if strings.EqualFold(key, "sources") {
			sourceKeys = append(sourceKeys, key)
		}
	}
	if len(sourceKeys) == 0 {
		return nil
	}
	if len(sourceKeys) > 1 {
		return errInvalidArguments
	}
	sources := fields[sourceKeys[0]]
	if strings.TrimSpace(string(sources)) == "null" {
		return &ruleError{code: ruleCodeSourceInvalid, field: "sources"}
	}
	var list []ruleSourceArg
	if json.Unmarshal(sources, &list) != nil {
		return &ruleError{code: ruleCodeSourceInvalid, field: "sources"}
	}
	for _, source := range list {
		if source.Kind != "action" {
			return &ruleError{code: ruleCodeSourceInvalid, field: "sources"}
		}
	}
	return nil
}

func appRuleCard(a *App, ctx context.Context, call appWriteCall) (appCardFace, error) {
	if a.rules == nil {
		return appCardFace{}, errors.New("request_unavailable")
	}
	if err := checkAppRuleSources(call.args); err != nil {
		return appCardFace{}, err
	}
	var face appCardFace
	var facts []ext.DecisionApprovalFact
	addSeq := func(rule AccountRule) {
		facts = append(facts, ext.DecisionApprovalFact{Code: "ruleSeq", Params: map[string]string{"seq": strconv.Itoa(rule.Seq)}})
	}
	addLine := func(line string) {
		line = strings.TrimSpace(line)
		if line == "" {
			return
		}
		facts = append(facts, ext.DecisionApprovalFact{Code: "ruleLine", Params: map[string]string{"line": line}})
	}
	load := func() (*ruleSnapshot, error) {
		snap, err := a.rules.Snapshot(ctx, call.actor)
		if err != nil {
			return nil, errors.New("request_unavailable")
		}
		return snap, nil
	}
	findRule := func(snap *ruleSnapshot, id string) (AccountRule, error) {
		id = strings.TrimSpace(id)
		if id == "" {
			return AccountRule{}, errInvalidArguments
		}
		idx, ok := snap.find(id)
		if !ok {
			return AccountRule{}, ruleNotFound(id)
		}
		return snap.Rules[idx], nil
	}
	switch call.tool {
	case sessiontools.WriteRule:
		var p writeRuleArgs
		if jsonx.DecodeStrict(call.args, &p) != nil {
			return appCardFace{}, errInvalidArguments
		}
		face.Variant = appActionRuleWrite
		if p.OneLine != nil {
			addLine(*p.OneLine)
		}
	case sessiontools.UpdateRule:
		var p updateRuleArgs
		if jsonx.DecodeStrict(call.args, &p) != nil || strings.TrimSpace(p.RuleID) == "" || p.ExpectedVersion == 0 {
			return appCardFace{}, errInvalidArguments
		}
		snap, err := load()
		if err != nil {
			return appCardFace{}, err
		}
		rule, err := findRule(snap, p.RuleID)
		if err != nil {
			return appCardFace{}, err
		}
		face.Variant = appActionRuleUpdate
		addSeq(rule)
		line := rule.OneLine
		if p.OneLine != nil {
			line = *p.OneLine
		}
		addLine(line)
	case sessiontools.MergeRules:
		var p mergeRulesArgs
		if jsonx.DecodeStrict(call.args, &p) != nil || len(p.RuleIDs) < sessiontools.RuleMergeMin {
			return appCardFace{}, errInvalidArguments
		}
		snap, err := load()
		if err != nil {
			return appCardFace{}, err
		}
		var seqs []string
		seen := map[string]bool{}
		for _, id := range p.RuleIDs {
			id = strings.TrimSpace(id)
			if id == "" || seen[id] {
				return appCardFace{}, errInvalidArguments
			}
			seen[id] = true
			rule, err := findRule(snap, id)
			if err != nil {
				return appCardFace{}, err
			}
			seqs = append(seqs, "#"+strconv.Itoa(rule.Seq))
		}
		face.Variant = appActionRuleMerge
		facts = append(facts, ext.DecisionApprovalFact{Code: "ruleMerged", Params: map[string]string{"seqs": strings.Join(seqs, ", ")}})
		if p.OneLine != nil {
			addLine(*p.OneLine)
		}
	case sessiontools.RetireRule:
		var p retireRuleArgs
		if jsonx.DecodeStrict(call.args, &p) != nil || strings.TrimSpace(p.RuleID) == "" || p.ExpectedVersion == 0 {
			return appCardFace{}, errInvalidArguments
		}
		snap, err := load()
		if err != nil {
			return appCardFace{}, err
		}
		rule, err := findRule(snap, p.RuleID)
		if err != nil {
			return appCardFace{}, err
		}
		face.Variant = appActionRuleRetire
		addSeq(rule)
		addLine(rule.OneLine)
	case sessiontools.RestoreRule:
		var p restoreRuleArgs
		if jsonx.DecodeStrict(call.args, &p) != nil || strings.TrimSpace(p.RuleID) == "" || p.ExpectedVersion == 0 {
			return appCardFace{}, errInvalidArguments
		}
		snap, err := load()
		if err != nil {
			return appCardFace{}, err
		}
		rule, err := findRule(snap, p.RuleID)
		if err != nil {
			return appCardFace{}, err
		}
		face.Variant = appActionRuleRestore
		addSeq(rule)
		addLine(rule.OneLine)
	default:
		return appCardFace{}, errors.New("unknown_tool")
	}
	face.Facts = facts
	return face, nil
}
