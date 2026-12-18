package relay

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestConsentRestartRunsFrozenPlan(t *testing.T) {
	a := newTestApp()
	ctx := t.Context()
	const owner, machine = "restart-owner", "restart-machine"
	daemon := seedOwnedMachine(a, owner, machine, "")
	daemon.restartPlanCap = true
	now := time.Now().UTC()
	a.agentAuth.now = func() time.Time { return now }
	caller := agentCredential{ID: "restart-credential", Owner: owner, Scopes: []string{"machines.read", "remote.exec"}, ExpiresAt: now.Add(time.Hour)}
	if err := a.agentAuth.createCredential(ctx, caller); err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.POST("/v1/mcp", func(c *gin.Context) {
		c.Set("identity", Identity{Actor: owner})
		c.Set("agentCredential", ext.AgentCredential(caller))
		a.postSessionMCP(c)
	})
	router.POST("/v1/decisions/:id/answer", func(c *gin.Context) {
		c.Set(ext.CtxActor, owner)
		a.postDecisionAnswer(c)
	})
	call := func(tool string) *httptest.ResponseRecorder {
		t.Helper()
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool +
			`","arguments":{"machineId":"restart-machine","mode":"now"}}}`
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(body)))
		return w
	}
	read := func(w *httptest.ResponseRecorder) map[string]any {
		t.Helper()
		var response struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != http.StatusOK ||
			response.Result.IsError || len(response.Result.Content) != 1 {
			t.Fatalf("MCP result: %d %s", w.Code, w.Body.String())
		}
		var result map[string]any
		if err := json.Unmarshal([]byte(response.Result.Content[0].Text), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	preview := read(call(sessiontools.PreviewMachineRestart))
	plan, _ := preview["plan"].(map[string]any)
	if preview["method"] != "daemon" || preview["confirmationToken"] != nil || plan["planToken"] != nil {
		t.Fatalf("expected a token-free plan: %+v", preview)
	}
	receipt := read(call(sessiontools.RestartMachine))
	id, _ := receipt["decisionId"].(string)
	if id == "" || receipt["status"] != "user_decision_required" || receipt["confirmationToken"] != nil {
		t.Fatalf("expected a decision receipt: %+v", receipt)
	}
	for _, frame := range collectDaemonFrames(daemon) {
		if frame.Type == wire.TypeDaemonRestart {
			t.Fatal("restart was sent before approval")
		}
	}
	now = now.Add(6 * time.Minute)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/decisions/"+id+"/answer", strings.NewReader(`{"answer":"approval.approve"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("approve after preview lifetime: %d %s", w.Code, w.Body.String())
	}
	count := 0
	for _, frame := range collectDaemonFrames(daemon) {
		if frame.Type == wire.TypeDaemonRestart {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("sent %d restart frames, want one", count)
	}
	caller.Scopes = []string{"machines.read"}
	if w := call(sessiontools.RestartMachine); w.Code != http.StatusForbidden {
		t.Fatalf("read-only credential initiated restart: %d %s", w.Code, w.Body.String())
	}
}
