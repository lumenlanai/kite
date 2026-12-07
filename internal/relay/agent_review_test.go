package relay

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/mcptools/argcheck"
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
	for _, tc := range []struct {
		name, args, path, issue string
	}{
		{"unknown", `{"question":"是否确认这份方案？","context":"测试已完成，请确认是否采用当前方案。","bogusField":true}`, "bogusField", "unknown"},
		{"short question", `{"question":"　 x      ","context":"测试已完成，请确认是否采用当前方案。"}`, "question", "too_short"},
		{"short context", `{"question":"是否确认这份方案？","context":"　😀😀😀😀😀😀😀😀😀　"}`, "context", "too_short"},
		{"missing context", `{"question":"是否确认这份方案？"}`, "context", "missing"},
		{"valid", `{"question":"　确认采用方案　","context":"　测试已完成等你决定吧　"}`, "", ""},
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
			if got.IsError || !found || err != nil || !d.pending() || d.Question != "确认采用方案" || d.Context != "测试已完成等你决定吧" {
				t.Fatalf("expected a pending decision with the trimmed text, got %+v, %v, response %s", d, err, resp.Body.String())
			}
		})
	}
}
