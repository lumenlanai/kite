package relay

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

// 判据：智能体请用户连接服务时，同一会话对同一服务的重复请求只得到同一张卡
// （并发也只落一张），不同会话各一张；服务启用后服务端把这些卡结清，之后再请求得到新卡（卡号后缀加一）。

// opsVaultPlugin 是装了密钥保管应用的部署。
type opsVaultPlugin struct {
	cardPlugin
	ext.MCPCredentialVault
}

func opsConnectRequest(t *testing.T, app *App, who mcpCaller, catalogID string) string {
	t.Helper()
	got, err := app.requestOpsConnection(t.Context(), who, catalogID, "", "Connect for the deployment", "")
	mcpCheck.NoError(t, err)
	out, ok := got.(gin.H)
	mcpCheck.True(t, ok)
	mcpCheck.Equal(t, "needs_confirmation", out["status"])
	id, ok := out["decisionId"].(string)
	mcpCheck.True(t, ok && strings.HasPrefix(id, "mx_"))
	return id
}

func TestOpsConnectCardsStayOnePerRequest(t *testing.T) {
	app, router, daemon := setupMCP(t)
	// 每次运行用新的会话号：卡号由会话号决定，重复运行不会撞上上一次留下的卡。
	suffix := uuid.NewString()
	alice := mcpCaller{member: "user-alice", session: "s-cards-a-" + suffix, attended: true}
	other := mcpCaller{member: "user-alice", session: "s-cards-b-" + suffix, attended: true}

	// 经 MCP 工具入口重复调用：同一张卡。
	call := func() string {
		reply := mcpTestCall(t, app, daemon, "s-mcp-fixture", "kite_connect_ops_service", gin.H{"catalogId": "cloudflare", "reason": "Deploy the site"})
		mcpCheck.Equal(t, wire.ActionToolStatusOK, reply.Status, reply.Message)
		var result struct {
			DecisionID string `json:"decisionId"`
		}
		mcpCheck.NoError(t, json.Unmarshal(reply.Data, &result))
		return result.DecisionID
	}
	viaTool := call()
	mcpCheck.True(t, strings.HasPrefix(viaTool, "mx_"))
	mcpCheck.Equal(t, viaTool, call())

	// 并发请求同一张卡：只落一张，也只提醒一次。
	page := fakeWebConn("user-alice", false)
	app.hub.addWeb(page)
	var wg sync.WaitGroup
	ids := make([]string, 8)
	errs := make([]error, len(ids))
	for i := range ids {
		wg.Go(func() {
			got, err := app.requestOpsConnection(t.Context(), alice, "cloudflare", "", "Connect for the deployment", "")
			errs[i] = err
			if out, ok := got.(gin.H); ok {
				ids[i], _ = out["decisionId"].(string)
			}
		})
	}
	wg.Wait()
	for i := range ids {
		mcpCheck.NoError(t, errs[i])
		mcpCheck.Equal(t, ids[0], ids[i])
	}
	first := ids[0]
	mcpCheck.Equal(t, []string{decisionPending}, decisionFrames(t, page, first))
	mcpCheck.Equal(t, 1, decisionNotices(t, app, "user-alice", first))
	mcpCheck.True(t, strings.HasPrefix(first, "mx_") && strings.HasSuffix(first, "_1"))
	pending := func() int {
		cards, err := app.decisions.ListDecisions(t.Context(), "user-alice", true, 500)
		mcpCheck.NoError(t, err)
		n := 0
		for _, card := range cards {
			if strings.HasSuffix(card.SessionID, suffix) && strings.Contains(card.Context, `"kind":"connect"`) {
				n++
			}
		}
		return n
	}
	mcpCheck.Equal(t, 1, pending())

	// 另一个会话、另一项服务：各自一张。
	otherCard := opsConnectRequest(t, app, other, "cloudflare")
	mcpCheck.NotEqual(t, first, otherCard)
	aliyunCard := opsConnectRequest(t, app, alice, "aliyun")
	mcpCheck.NotEqual(t, first, aliyunCard)
	mcpCheck.Equal(t, 3, pending())

	getCard := func(id string) wire.ActionToolResponse {
		t.Helper()
		return mcpTestCall(t, app, daemon, "s-mcp-fixture", "kite_get_ops_call", gin.H{"callId": id})
	}
	cardView := func(id string) map[string]json.RawMessage {
		t.Helper()
		reply := getCard(id)
		mcpCheck.Equal(t, wire.ActionToolStatusOK, reply.Status, reply.Message)
		var view map[string]json.RawMessage
		mcpCheck.NoError(t, json.Unmarshal(reply.Data, &view))
		return view
	}
	mcpCheck.True(t, cardView(first)["service"] == nil)
	// 装了密钥保管应用时，「去连接」卡要在它的输入框里才办得完，投影标 webEntry:false；直接填令牌时不标。
	webEntry := func() any {
		t.Helper()
		var inbox struct{ Decisions []map[string]any }
		body := relaytestHTTP(router, "alice").Request(http.MethodGet, "/v1/decisions?kind=all", nil).Body.Bytes()
		mcpCheck.NoError(t, json.Unmarshal(body, &inbox))
		for _, card := range inbox.Decisions {
			if card["id"] == first {
				return card["webEntry"]
			}
		}
		t.Fatalf("card %s not listed", first)
		return nil
	}
	mcpCheck.True(t, webEntry() == nil)
	installed := app.plugins
	app.plugins = append([]ext.RelayPlugin{opsVaultPlugin{cardPlugin: cardPlugin{fakeConfirm: &fakeConfirm{}}}}, installed...)
	mcpCheck.Equal(t, false, webEntry())
	app.plugins = installed
	bob := mcpCaller{member: "user-bob", session: "s-cards-bob-" + suffix, attended: true}
	mcpCheck.Equal(t, "mcp_tool_unknown", getCard(opsConnectRequest(t, app, bob, "cloudflare")).ErrorCode)
	for _, invalid := range []string{"invalid", "mx_" + strings.Repeat("x", 62)} {
		mcpCheck.Equal(t, "mcp_input_invalid", getCard(invalid).ErrorCode)
	}

	web := relaytestHTTP(router, "alice")
	added := web.Request(http.MethodPost, "/v1/ops/connections", opsConnectionInput{
		CatalogID: "cloudflare", Scope: "user", IdempotencyKey: "test-card-settlement",
		Fields: map[string]string{"token": "ops-connect-card-fixture"},
	})
	mcpCheck.Equal(t, http.StatusOK, added.Code, added.Body.String())
	var service struct{ ServiceID string }
	mcpCheck.NoError(t, json.Unmarshal(added.Body.Bytes(), &service))
	var healthy atomic.Bool
	client := app.mcp.upstream.outbound.client
	transport := client.Transport
	defer func() { client.Transport = transport }()
	client.Transport = opsTestTransport(func(req *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, `{"success":true,"result":[]}`
		if req.URL.Path == "/client/v4/user/tokens/verify" {
			body = `{"success":true,"result":{"status":"active"}}`
			if !healthy.Load() {
				status, body = http.StatusInternalServerError, `{"success":false}`
			}
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	testConnection := func(want string) {
		t.Helper()
		reply := web.Request(http.MethodPost, "/v1/ops/connections/"+service.ServiceID+"/test", nil)
		mcpCheck.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
		var conn wire.OpsConnection
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &conn))
		mcpCheck.Equal(t, want, conn.Health)
	}
	testConnection("unreachable")
	mcpCheck.Equal(t, 3, pending())

	// 试连成功后结清同一服务的卡，别的服务仍在等待。
	healthy.Store(true)
	testConnection("ok")
	view := cardView(first)
	mcpCheck.JSONEq(t, `{"id":"`+first+`","kind":"connect","catalogId":"cloudflare","status":"answered","answer":"connected"}`, string(view["card"]))
	mcpCheck.JSONEq(t, `{"serviceId":"`+service.ServiceID+`","health":"ok","healthCode":""}`, string(view["service"]))
	settled, found, err := app.decisions.GetDecision(t.Context(), "user-alice", first)
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, found)
	mcpCheck.Equal(t, decisionAnswered, settled.Status)
	mcpCheck.Equal(t, "connected", settled.Answer)
	still, found, err := app.decisions.GetDecision(t.Context(), "user-alice", aliyunCard)
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, found)
	mcpCheck.Equal(t, decisionPending, still.Status)

	// 「不用了」：别人点回查无此卡，确认不接受；本人点记为拒绝，再点回已结清。
	answer := func(client relaytest.Client, verb string, body any) (int, string) {
		t.Helper()
		reply := client.Request(http.MethodPost, "/v1/ops/calls/"+aliyunCard+"/"+verb, body)
		var out struct{ Code string }
		_ = json.Unmarshal(reply.Body.Bytes(), &out)
		return reply.Code, out.Code
	}
	code, failure := answer(relaytestHTTP(router, "bob"), "reject", nil)
	mcpCheck.Equal(t, http.StatusNotFound, code)
	mcpCheck.Equal(t, "mcp_tool_unknown", failure)
	_, failure = answer(web, "confirm", gin.H{"previewHash": strings.Repeat("a", 64)})
	mcpCheck.Equal(t, "mcp_input_invalid", failure)
	code, _ = answer(web, "reject", nil)
	mcpCheck.Equal(t, http.StatusOK, code)
	declined, _, err := app.decisions.GetDecision(t.Context(), "user-alice", aliyunCard)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, decisionAnswered, declined.Status)
	mcpCheck.Equal(t, "reject", declined.Answer)
	code, failure = answer(web, "reject", nil)
	mcpCheck.Equal(t, http.StatusConflict, code)
	mcpCheck.Equal(t, "ops_call_settled", failure)

	next := opsConnectRequest(t, app, alice, "cloudflare")
	mcpCheck.True(t, strings.HasSuffix(next, "_2"))
	mcpCheck.Equal(t, strings.TrimSuffix(first, "_1"), strings.TrimSuffix(next, "_2"))

	// 到期的卡也换下一个号。
	_, _, err = app.decisions.ResolveDecision(t.Context(), "user-alice", next, decisionExpired, "", decisionByRelay, "deadline", time.Now())
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, strings.HasSuffix(opsConnectRequest(t, app, alice, "cloudflare"), "_3"))
}
