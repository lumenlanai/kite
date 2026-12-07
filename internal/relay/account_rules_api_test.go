package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	sessiontools "github.com/lumenlanai/kite/mcptools"
)

func TestAccountRulesWebShapes(t *testing.T) {
	ctx := context.Background()
	a := newTestApp()
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("identity", Identity{Actor: "userA", Kind: credentialWeb})
		c.Set("actor", "userA")
		c.Next()
	})
	a.installAccountRulesRoutes(r.Group("/v1"))
	now := time.Now().UTC()
	for i := 0; i < 32; i++ {
		ended := now.Add(time.Duration(i) * time.Minute)
		task := AgentTask{ID: fmt.Sprintf("tk_rule_%02d", i), Owner: "userA", Codename: fmt.Sprintf("行动%02d", i), State: actionStateEnded, CreatedAt: ended.Add(-time.Hour), UpdatedAt: ended, EndedAt: &ended}
		if err := a.tasks.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	foreign := AgentTask{ID: "tk_other_rules", Owner: "userB", Codename: "别人的行动", State: actionStateActive, CreatedAt: now.Add(time.Hour), UpdatedAt: now.Add(time.Hour)}
	if err := a.tasks.CreateTask(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	request := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var data []byte
		if body != nil {
			data, _ = json.Marshal(body)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, path, bytes.NewReader(data)))
		return w
	}
	sources := request("GET", "/v1/rules/sources", nil)
	var options []map[string]any
	if sources.Code != 200 || json.Unmarshal(sources.Body.Bytes(), &options) != nil || len(options) != 30 || len(options[0]) != 3 || options[0]["id"] != "tk_rule_31" || options[0]["codename"] != "行动31" || options[0]["endedAt"] == nil {
		t.Fatalf("sources: %d %s", sources.Code, sources.Body.String())
	}
	body := map[string]any{"oneLine": "提交前读取行动档案", "detail": "补充说明", "scenes": []string{"member"}, "sources": []any{map[string]any{"kind": "action", "id": "tk_rule_31", "label": "行动31", "at": now.Format(time.RFC3339)}}, "idempotencyKey": "create"}
	created := request("POST", "/v1/rules", body)
	var receipt struct {
		Rule struct {
			ID string `json:"id"`
		} `json:"rule"`
	}
	if created.Code != 200 || json.Unmarshal(created.Body.Bytes(), &receipt) != nil || receipt.Rule.ID == "" {
		t.Fatalf("create: %d %s", created.Code, created.Body.String())
	}
	seedOwnedMachine(a, "userA", "m-rule-source", "s-rule-source")
	if err := a.verifyRuleSources(ctx, "userA", []ruleSource{{Kind: "session", ID: "s-rule-source"}}); err != nil {
		t.Fatalf("owned session source fixture: %v", err)
	}
	badSource := map[string]any{"oneLine": "再次检查记录", "scenes": []string{"member"}, "sources": []any{map[string]any{"kind": "session", "id": "s-rule-source"}}, "idempotencyKey": "bad-source"}
	if rejected := request("POST", "/v1/rules", badSource); rejected.Code != http.StatusUnprocessableEntity {
		t.Fatalf("session source accepted: %d %s", rejected.Code, rejected.Body.String())
	}
	for i := 30; i <= 31; i++ {
		action := fmt.Sprintf("tk_rule_%02d", i)
		if err := a.rules.AppendEvents(ctx, "userA", []ruleEvent{{RuleID: receipt.Rule.ID, Kind: ruleEventInjected, ActionID: action, At: now}}); err != nil {
			t.Fatal(err)
		}
		args, _ := json.Marshal(map[string]any{"actionId": action, "ruleId": receipt.Rule.ID, "evidence": []map[string]string{{"type": "doc", "ref": "报告.md@1"}}, "idempotencyKey": fmt.Sprintf("recur-%d", i)})
		if _, err := a.agentToolCall(ctx, agentCredential{ID: "rule-fixture", Owner: "userA", Scopes: agentScopes}, sessiontools.RecordRuleRecurrence, args); err != nil {
			t.Fatalf("record recurrence: %v", err)
		}
	}
	for _, detail := range []string{"1", "true"} {
		w := request("GET", "/v1/rules?includeDetail="+detail, nil)
		var result struct {
			Rules []struct {
				Detail  string       `json:"detail"`
				Sources []ruleSource `json:"sources"`
				Flags   []ruleFlag   `json:"flags"`
			} `json:"rules"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Rules) != 1 || result.Rules[0].Detail != "补充说明" || len(result.Rules[0].Sources) != 1 || result.Rules[0].Sources[0].Kind != "action" || result.Rules[0].Sources[0].ID != "tk_rule_31" || result.Rules[0].Sources[0].Label != "行动31" || result.Rules[0].Sources[0].At.IsZero() || len(result.Rules[0].Flags) != 1 || len(result.Rules[0].Flags[0].Actions) != 2 || result.Rules[0].Flags[0].Actions[0] != "行动31" || result.Rules[0].Flags[0].Actions[1] != "行动30" {
			t.Fatalf("list: %d %s", w.Code, w.Body.String())
		}
	}
	for _, step := range []struct {
		method string
		path   string
		body   map[string]any
	}{
		{"PATCH", "/v1/rules/" + receipt.Rule.ID, map[string]any{"ruleId": receipt.Rule.ID, "expectedVersion": 1, "detail": "更新后的说明", "idempotencyKey": "edit"}},
		{"POST", "/v1/rules/" + receipt.Rule.ID + "/retire", map[string]any{"ruleId": receipt.Rule.ID, "expectedVersion": 2, "idempotencyKey": "retire"}},
		{"POST", "/v1/rules/" + receipt.Rule.ID + "/restore", map[string]any{"ruleId": receipt.Rule.ID, "expectedVersion": 3, "idempotencyKey": "restore"}},
	} {
		res := request(step.method, step.path, step.body)
		if res.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", step.method, step.path, res.Code, res.Body.String())
		}
	}
}

func TestListRulesToolArgumentShapes(t *testing.T) {
	a := newTestApp()
	ctx := context.Background()
	id := seedCodenameTask(t, a, "读取守则")
	cred := agentCredential{ID: "rule-fixture", Owner: "userA", Scopes: agentScopes}
	rawRule, _ := json.Marshal(map[string]any{"oneLine": "提交前读任务单", "scenes": []string{"member"}, "sources": []ruleSource{{Kind: "action", ID: id}}, "idempotencyKey": "rule-shapes"})
	created, err := a.agentToolCall(ctx, cred, sessiontools.WriteRule, rawRule)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(created)
	var receipt struct {
		Rule struct {
			ID string `json:"id"`
		} `json:"rule"`
	}
	if err := json.Unmarshal(encoded, &receipt); err != nil || receipt.Rule.ID == "" {
		t.Fatalf("rule fixture: %s %v", encoded, err)
	}
	call := func(raw json.RawMessage) (any, error) {
		checked, _, err := checkToolArguments(sessiontools.RuleTools(), sessiontools.ListRules, "", raw)
		if err != nil {
			return nil, err
		}
		return a.agentToolCall(ctx, cred, sessiontools.ListRules, checked)
	}
	for _, args := range []map[string]any{
		{}, {"scene": "member"}, {"state": "in_use", "includeDetail": true}, {"ruleId": receipt.Rule.ID},
		{"actionId": "ignored"}, {"codename": "ignored"}, {"actionId": id, "laneKey": "J"}, {"codename": "读取守则", "laneKey": "J"},
	} {
		raw, _ := json.Marshal(args)
		out, err := call(raw)
		if err != nil {
			t.Fatalf("list %s: %v", raw, err)
		}
		view := out.(map[string]any)
		if len(view["rules"].([]ruleView)) != 1 || (view["forLane"] != nil) != (args["laneKey"] != nil) {
			t.Fatalf("list %s: %+v", raw, view)
		}
	}
	for _, tc := range []struct {
		args  map[string]any
		field string
	}{
		{map[string]any{"laneKey": "J"}, "actionId"},
		{map[string]any{"actionId": id, "laneKey": "bad\nkey"}, "laneKey"},
		{map[string]any{"actionId": id, "laneKey": "J", "ruleId": receipt.Rule.ID}, "ruleId"},
	} {
		raw, _ := json.Marshal(tc.args)
		_, err := call(raw)
		var detail struct {
			Problems []struct {
				Path  string `json:"path"`
				Issue string `json:"issue"`
			} `json:"problems"`
		}
		if err == nil || err.Error() != "invalid_arguments" || json.Unmarshal(toolArgumentDetail(err), &detail) != nil || len(detail.Problems) == 0 || detail.Problems[0].Path != tc.field || detail.Problems[0].Issue == "" {
			t.Fatalf("missing field diagnostic for %s: %s %v", raw, toolArgumentDetail(err), err)
		}
	}
}
