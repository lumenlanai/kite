package daemon

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	daemonext "github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/mcptools/argcheck"
	"github.com/lumenlanai/kite/wire"
)

func TestRequestReviewMCPArguments(t *testing.T) {
	delegate := &mockDelegate{reviewResp: wire.ReviewAnswer{Status: wire.ReviewStatusPending, ReqID: "dc_fixture"}}
	server := newMCPServer(delegate, nil)
	server.plugins = assembleDaemonPlugins([]daemonext.DaemonPlugin{&stubSessionHubPlugin{}})
	const sessionID = "s-review-fixture"
	identity, _, err := server.identities.issue(sessionID, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := withMCPIdentity(withMCPSessionID(t.Context(), sessionID), identity)
	access := &wire.AppMCPAccess{Hub: &wire.AppMCPHub{ConnectionID: "hub", Endpoint: "https://example.invalid/mcp"}}
	defer server.plugins.registerSessionHub(ctx, sessionID, access, nil, "codex")()

	const point = `{"point":"是否采用方案","recommend":"采用","basis":["验收已经完成"]}`
	const points = `[{"point":"是否采用方案","recommend":"采用","basis":["验收已经完成"]}]`
	for _, entry := range []string{"kite_request_review", "call_tool"} {
		t.Run(entry, func(t *testing.T) {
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
				{"valid", `{"question":"　确认采用方案　","points":` + points + `,"context":"　测试已完成等你决定吧　","timeout_seconds":2}`, "", ""},
			} {
				t.Run(tc.name, func(t *testing.T) {
					delegate.gotReview = wire.ReviewRequest{}
					args := tc.args
					if entry == "call_tool" {
						args = `{"name":"kite_request_review","arguments":` + args + `}`
					}
					body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + entry + `","arguments":` + args + `}}`
					reply, _ := server.handleMessage(ctx, []byte(body))
					var envelope struct {
						Result struct {
							IsError bool              `json:"isError"`
							Detail  argcheck.ArgError `json:"structuredContent"`
						} `json:"result"`
					}
					if err := json.Unmarshal(reply, &envelope); err != nil {
						t.Fatalf("decode MCP response: %v, %s", err, reply)
					}
					got := envelope.Result
					request := delegate.gotReview
					if tc.issue != "" {
						if !got.IsError || got.Detail.Code != "invalid_arguments" || got.Detail.Example == nil ||
							len(got.Detail.Problems) != 1 || got.Detail.Problems[0].Path != tc.path || got.Detail.Problems[0].Issue != tc.issue || request.Question != "" {
							t.Fatalf("expected %s for %s before creating a card, got %s and request %+v", tc.issue, tc.path, reply, request)
						}
						return
					}
					want := []wire.ReviewPoint{{Point: "是否采用方案", Recommend: "采用", Basis: []string{"验收已经完成"}}}
					if got.IsError || request.SessionID != sessionID || !request.Persistent || request.TimeoutMs != 2000 ||
						request.Question != "确认采用方案" || request.Context != "测试已完成等你决定吧" ||
						request.Brief == nil || !reflect.DeepEqual(request.Brief.Points, want) {
						t.Fatalf("expected a persistent review with the trimmed text, got %+v, response %s", request, reply)
					}
				})
			}
		})
	}
}
