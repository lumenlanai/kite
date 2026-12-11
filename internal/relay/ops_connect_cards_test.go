package relay

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/lumenlanai/kite/wire"
)

// 判据（运维接入「先选已有凭据」设计 §5.2）：智能体请用户连接服务时，同一会话对同一服务的重复请求只得到同一张卡
// （并发也只落一张），不同会话各一张；服务启用后服务端把这些卡结清，之后再请求得到新卡（卡号后缀加一）。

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
	app, _, daemon := setupMCP(t)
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

	// 并发请求同一张卡：只落一张。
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

	// 服务启用后结清同一服务的卡（别的服务的卡不动），再请求得到新卡。
	app.settleOpsConnectCards(t.Context(), "user-alice", "cloudflare")
	settled, found, err := app.decisions.GetDecision(t.Context(), "user-alice", first)
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, found)
	mcpCheck.Equal(t, decisionAnswered, settled.Status)
	mcpCheck.Equal(t, "connected", settled.Answer)
	still, found, err := app.decisions.GetDecision(t.Context(), "user-alice", aliyunCard)
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, found)
	mcpCheck.Equal(t, decisionPending, still.Status)
	next := opsConnectRequest(t, app, alice, "cloudflare")
	mcpCheck.True(t, strings.HasSuffix(next, "_2"))
	mcpCheck.Equal(t, strings.TrimSuffix(first, "_1"), strings.TrimSuffix(next, "_2"))

	// 到期的卡也换下一个号。
	_, _, err = app.decisions.ResolveDecision(t.Context(), "user-alice", next, decisionExpired, "", decisionByRelay, "deadline", time.Now())
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, strings.HasSuffix(opsConnectRequest(t, app, alice, "cloudflare"), "_3"))
}
