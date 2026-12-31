package relay

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/mcptools/argcheck"
	"github.com/lumenlanai/kite/wire"
)

func TestAgentRequestReviewMCPArguments(t *testing.T) {
	a := newTestApp()
	caller := ext.AgentCredential{ID: "review-fixture", Name: "review fixture", Owner: "review-owner", Scopes: []string{"review.request"}}
	router := gin.New()
	router.POST("/v1/mcp", func(c *gin.Context) {
		c.Set("identity", Identity{Actor: caller.Owner})
		c.Set("agentCredential", caller)
		a.postSessionMCP(c)
	})
	const point = `{"point":"是否采用方案","recommend":"采用","basis":["验收已经完成"]}`
	const points = `[{"point":"是否采用方案","recommend":"采用","basis":["验收已经完成"]}]`
	for _, tc := range []struct {
		name, args, path, issue string
	}{
		{"unknown", `{"question":"是否确认这份方案？","points":` + points + `,"bogusField":true}`, "bogusField", "unknown"},
		{"short question", `{"question":"　 x      ","points":` + points + `}`, "question", "too_short"},
		{"missing points", `{"question":"是否确认这份方案？"}`, "points", "missing"},
		{"too many points", `{"question":"是否确认这份方案？","points":[` + strings.Repeat(point+",", 4) + point + `]}`, "points", "too_many"},
		{"long point", `{"question":"是否确认这份方案？","points":[{"point":"` + strings.Repeat("字", 61) + `","recommend":"采用","basis":["验收已经完成"]}]}`, "points[0].point", "too_long"},
		{"many points with options", `{"question":"是否确认这份方案？","points":[` + point + "," + point + `],"options":["采用"]}`, "options", "not_allowed"},
		{"recommendation outside options", `{"question":"是否确认这份方案？","points":` + points + `,"options":["稍后"]}`, "points[0].recommend", "not_in_options"},
		{"valid", `{"question":"　确认采用方案　","points":` + points + `,"context":"　测试已完成等你决定吧　"}`, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"kite_request_review","arguments":` + tc.args + `}}`
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(body)))
			var envelope struct {
				Result struct {
					IsError bool              `json:"isError"`
					Detail  argcheck.ArgError `json:"structuredContent"`
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"result"`
			}
			if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &envelope) != nil {
				t.Fatalf("MCP response: %d %s", resp.Code, resp.Body.String())
			}
			got := envelope.Result
			if tc.issue != "" {
				if !got.IsError || got.Detail.Code != "invalid_arguments" || got.Detail.Example == nil ||
					len(got.Detail.Problems) != 1 || got.Detail.Problems[0].Path != tc.path || got.Detail.Problems[0].Issue != tc.issue {
					t.Fatalf("expected %s for %s with an example, got %s", tc.issue, tc.path, resp.Body.String())
				}
				return
			}
			var receipt struct {
				DecisionID string `json:"decisionId"`
			}
			if len(got.Content) == 0 || json.Unmarshal([]byte(got.Content[0].Text), &receipt) != nil {
				t.Fatalf("expected decision receipt, got %s", resp.Body.String())
			}
			d, found, err := a.decisions.GetDecision(t.Context(), caller.Owner, receipt.DecisionID)
			want := []wire.ReviewPoint{{Point: "是否采用方案", Recommend: "采用", Basis: []string{"验收已经完成"}}}
			if got.IsError || !found || err != nil || !d.pending() || d.Question != "确认采用方案" || d.Context != "1. 是否采用方案 / 推荐：采用 / 依据：验收已经完成\n补充：测试已完成等你决定吧" ||
				d.Brief == nil || d.Brief.Note != "测试已完成等你决定吧" || !reflect.DeepEqual(d.Brief.Points, want) {
				t.Fatalf("expected a pending decision with the trimmed text, got %+v, %v, response %s", d, err, resp.Body.String())
			}
		})
	}
}

func TestReviewBriefAnswerAndOldFrame(t *testing.T) {
	const owner, machine, session = "brief-owner", "brief-machine", "brief-session"
	a := newTestApp()
	seedOwnedMachine(a, owner, machine, "")
	seedTUISession(t, a, machine, session, "claude-code")
	caller := ext.AgentCredential{ID: "brief-fixture", Owner: owner, Scopes: []string{"review.request"}}
	router := gin.New()
	router.POST("/v1/mcp", func(c *gin.Context) {
		c.Set("identity", Identity{Actor: owner})
		c.Set("agentCredential", caller)
		a.postSessionMCP(c)
	})
	router.POST("/v1/decisions/:id/answer", func(c *gin.Context) {
		c.Set(ext.CtxActor, owner)
		c.Set("identity", Identity{Actor: owner, Kind: credentialWeb})
		a.postDecisionAnswer(c)
	})
	mcpCall := func(name, args string) json.RawMessage {
		t.Helper()
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}`
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(body)))
		var envelope struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil || response.Code != http.StatusOK ||
			envelope.Result.IsError || len(envelope.Result.Content) == 0 {
			t.Fatalf("MCP %s: %d %s", name, response.Code, response.Body.String())
		}
		return json.RawMessage(envelope.Result.Content[0].Text)
	}
	var receipt struct {
		ID string `json:"decisionId"`
	}
	err := json.Unmarshal(mcpCall(sessiontools.RequestReview, `{
		"question":"是否采用本次处理方案？",
		"points":[
			{"point":"何时开始处理","recommend":"今天开始","basis":["验收已经完成"]},
			{"point":"谁来核对结果","recommend":"由值班同事核对","basis":["值班同事已接手"]}
		],
		"context":"单独保留值班记录"
	}`), &receipt)
	if err != nil || receipt.ID == "" {
		t.Fatalf("missing decision ID: %+v %v", receipt, err)
	}
	r := httptest.NewRecorder()
	router.ServeHTTP(r, httptest.NewRequest(http.MethodPost, "/v1/decisions/"+receipt.ID+"/answer",
		strings.NewReader(`{"answer":"brief.accept"}`)))
	var answerResponse struct {
		Decision decisionView `json:"decision"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &answerResponse); err != nil || r.Code != http.StatusOK ||
		answerResponse.Decision.AnswerCode != "brief.accept" {
		t.Fatalf("answer response: %d %s", r.Code, r.Body.String())
	}
	const want = "用户选择都按推荐：1. 何时开始处理：今天开始；2. 谁来核对结果：由值班同事核对"
	stored, found, err := a.decisions.GetDecision(t.Context(), owner, receipt.ID)
	if err != nil || !found || stored.Answer != want {
		t.Fatalf("stored answer: %+v %v", stored, err)
	}
	var view struct {
		Answer string             `json:"answer"`
		Brief  *ext.DecisionBrief `json:"brief"`
	}
	if err := json.Unmarshal(mcpCall(sessiontools.GetDecision, `{"decisionId":"`+receipt.ID+`"}`), &view); err != nil ||
		view.Answer != want || view.Brief == nil || view.Brief.Note != "单独保留值班记录" {
		t.Fatalf("readback: %+v %v", view, err)
	}
	legacy := wire.ReviewRequest{ReqID: "review-original", SessionID: session, Question: "旧版问题还接受吗？", Context: "原有背景", Persistent: true}
	a.handleDaemonFrame(machine, mustFrame(t, wire.TypeReviewRequest, legacy))
	stored, found, err = a.decisions.GetDecision(t.Context(), owner, legacy.ReqID)
	if err != nil || !found || !stored.pending() || stored.Context != legacy.Context || stored.Brief != nil {
		t.Fatalf("old frame did not create its card: %+v %v", stored, err)
	}
	entries := a.audit.Query(AuditQuery{Kind: AuditReviewRequest, MachineID: machine})
	if !slices.ContainsFunc(entries, func(entry AuditEntry) bool {
		return entry.Result == "no_points" && strings.Contains(entry.Detail, "reason=review_without_points")
	}) {
		t.Fatalf("old-frame audit missing: %+v", entries)
	}
}
