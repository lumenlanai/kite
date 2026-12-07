package relay

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// 真机用例整批找回（定）：自 清理前的 codex_questions_live_test.go 按声明抽回。

// An isolated real Codex sends screen facts through the production daemon WS;
// the dispatcher waits through MCP, reads its screen and submits native answers.
// This gate uses memory stores with the same production handlers and assertions.
// It does not cover durable ACK or restart recovery. Those storage guarantees stay
// covered by the MySQL-backed TestMysqlTerminalInboxRoundTripAndConcurrentDedupe,
// TestMysqlTerminalPushOutboxSurvivesRestartAndFencesLease and
// TestMysqlTerminalFinalizationRestartAppliesTrafficExactlyOnce. ACK negotiation
// itself also remains covered by TestReliableACKRequiresNegotiatedDurableInbox.
func TestRealCLICodexQuestionsDispatcherNetwork(t *testing.T) {
	requireRealCLI(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	a := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{
		Repo:          NewMemSessionRepo(),
		TerminalInbox: newMemTerminalEventInbox(),
		AgentEvents:   newMemAgentEventLog(),
		AgentTasks:    newMemAgentTaskStore(),
	})
	startCodexQuestionDeliveryWorker(t, ctx, a)
	owner := realCLIOwner("kq-native")
	mt := a.authn.Issue(owner, MachineScope{})
	a.authn.BindOwner(mt.MachineID, owner)
	parent := "kq-parent-" + owner
	seedTUISession(t, a, mt.MachineID, parent, "claude-code")
	workerDone := make(chan struct{})
	go func() { defer close(workerDone); runTerminalInboxTestSchedule(ctx, a) }()
	defer func() { cancel(); <-workerDone }()
	caller := localSessionAgent(owner, parent)
	r := gin.New()
	a.RegisterRoutes(r)
	r.POST("/fixture/start", func(c *gin.Context) {
		var p struct {
			SessionID string `json:"sessionId"`
			Workspace string `json:"workspace"`
			Model     string `json:"model"`
			Effort    string `json:"effort"`
		}
		if c.ShouldBindJSON(&p) != nil || p.SessionID == "" || p.Workspace == "" {
			c.JSON(400, gin.H{})
			return
		}
		args := sessionToolArgs{MachineID: mt.MachineID, Agent: "codex", Workspace: p.Workspace, Model: p.Model, Effort: p.Effort, Key: "native-start-" + p.SessionID, Goal: "KQ 原生待答问题"}
		raw, _ := json.Marshal(args)
		// The authenticated user start path performs registration, validation,
		// dispatch and the real daemon command, as the web start operation does.
		out, err := a.sessionToolWrite(withSessionToolAgent(c.Request.Context(), caller), owner, sessiontools.Start, raw)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, out)
	})
	r.POST("/fixture/close", func(c *gin.Context) {
		var p sessionToolArgs
		if c.ShouldBindJSON(&p) != nil {
			c.JSON(400, gin.H{})
			return
		}
		raw, _ := json.Marshal(p)
		out, err := a.sessionToolWrite(withSessionToolAgent(c.Request.Context(), caller), owner, sessiontools.Close, raw)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, out)
	})
	r.POST("/fixture/snapshot", func(c *gin.Context) {
		var p struct {
			SessionID    string `json:"sessionId"`
			IncludeQuota bool   `json:"includeQuota"`
		}
		if c.ShouldBindJSON(&p) != nil {
			c.JSON(400, gin.H{})
			return
		}
		raw, _ := json.Marshal(map[string]any{"sessionId": p.SessionID, "includeQuota": p.IncludeQuota})
		out, err := a.agentToolCall(c.Request.Context(), caller, sessiontools.Get, raw)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, out)
	})
	r.POST("/fixture/send", func(c *gin.Context) {
		var p sessionToolArgs
		if c.ShouldBindJSON(&p) != nil {
			c.JSON(400, gin.H{})
			return
		}
		raw, _ := json.Marshal(p)
		out, err := a.agentToolCall(c.Request.Context(), caller, sessiontools.Send, raw)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, out)
	})
	r.POST("/fixture/wait", func(c *gin.Context) {
		var p struct {
			SessionID   string `json:"sessionId"`
			Cursor      string `json:"cursor"`
			WaitSeconds *int   `json:"waitSeconds"`
		}
		if c.ShouldBindJSON(&p) != nil {
			c.JSON(400, gin.H{})
			return
		}
		waitSeconds := 45
		if p.WaitSeconds != nil {
			waitSeconds = *p.WaitSeconds
		}
		args, _ := json.Marshal(map[string]any{"sessionIds": []string{p.SessionID}, "cursor": p.Cursor, "kinds": []string{"session.waiting"}, "wait_seconds": waitSeconds})
		out, err := a.agentToolCall(c.Request.Context(), caller, sessiontools.WaitEvents, args)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, out)
	})
	r.POST("/fixture/waiting", func(c *gin.Context) {
		var p struct {
			SessionID string `json:"sessionId"`
		}
		_ = c.ShouldBindJSON(&p)
		c.JSON(200, gin.H{"waiting": a.agentEventWaiters.waitingNow(owner, parent, p.SessionID)})
	})
	r.POST("/fixture/interactions", func(c *gin.Context) {
		var p struct {
			SessionID string `json:"sessionId"`
		}
		if c.ShouldBindJSON(&p) != nil {
			c.JSON(400, gin.H{})
			return
		}
		raw, _ := json.Marshal(p)
		out, err := a.agentToolCall(c.Request.Context(), caller, sessiontools.Pending, raw)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, out)
	})
	r.POST("/fixture/screen", func(c *gin.Context) {
		var p struct {
			SessionID string `json:"sessionId"`
		}
		_ = c.ShouldBindJSON(&p)
		s, ok := a.sessions.Get(p.SessionID)
		if !ok || s.MachineID != mt.MachineID {
			c.JSON(404, gin.H{})
			return
		}
		raw, _ := json.Marshal(p)
		out, err := a.agentToolCall(c.Request.Context(), caller, sessiontools.Screen, raw)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		out.(map[string]any)["blocked"] = s.Blocked
		c.JSON(200, out)
	})
	r.POST("/fixture/input", func(c *gin.Context) {
		var p sessionToolArgs
		if c.ShouldBindJSON(&p) != nil {
			c.JSON(400, gin.H{})
			return
		}
		s, ok := a.sessions.Get(p.SessionID)
		if !ok || s.MachineID != mt.MachineID {
			c.JSON(404, gin.H{})
			return
		}
		raw, _ := json.Marshal(p)
		out, err := a.agentToolCall(c.Request.Context(), caller, sessiontools.Input, raw)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, out)
	})
	// X6 uses the web's raw-input route, retaining the real daemon write receipt.
	r.POST("/fixture/user-input", func(c *gin.Context) {
		var p wire.TermInput
		if c.ShouldBindJSON(&p) != nil {
			c.JSON(400, gin.H{})
			return
		}
		s, ok := a.sessions.Get(p.SessionID)
		if !ok || s.MachineID != mt.MachineID {
			c.JSON(404, gin.H{})
			return
		}
		if code := a.routeWebTermInput(owner, nil, p); code != "" {
			c.JSON(409, gin.H{"error": code})
			return
		}
		c.JSON(200, gin.H{"status": "queued"})
	})
	r.POST("/fixture/interrupt", func(c *gin.Context) {
		var p sessionToolArgs
		if c.ShouldBindJSON(&p) != nil {
			c.JSON(400, gin.H{})
			return
		}
		raw, _ := json.Marshal(p)
		out, err := a.agentToolCall(c.Request.Context(), caller, sessiontools.Interrupt, raw)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, out)
	})
	r.POST("/fixture/answer", func(c *gin.Context) {
		var p sessionToolArgs
		if c.ShouldBindJSON(&p) != nil {
			c.JSON(400, gin.H{})
			return
		}
		s, ok := a.sessions.Get(p.SessionID)
		if !ok || s.MachineID != mt.MachineID {
			c.JSON(404, gin.H{})
			return
		}
		raw, _ := json.Marshal(p)
		out, err := a.agentToolCall(c.Request.Context(), caller, sessiontools.Menu, raw)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, out)
	})
	r.POST("/fixture/events", func(c *gin.Context) {
		var p struct {
			SessionID string `json:"sessionId"`
		}
		_ = c.ShouldBindJSON(&p)
		events, err := a.agentEvents.ListAgentEvents(c.Request.Context(), owner, 0, 1000)
		if err != nil {
			c.JSON(500, gin.H{"error": err.Error()})
			return
		}
		own := []AgentEvent{}
		for _, event := range events {
			if event.SessionID == p.SessionID {
				own = append(own, event)
			}
		}
		c.JSON(200, gin.H{"events": own})
	})
	server := httptest.NewServer(r)
	defer server.Close()
	daemonTest := os.Getenv("KITE_DAEMON_TEST_BINARY")
	if daemonTest == "" || os.Getenv("KITE_PREBUILT_DAEMON") == "" {
		t.Fatal("真机门不在本机编译：把 KITE_DAEMON_TEST_BINARY 和 KITE_PREBUILT_DAEMON 指向执行器编好的二进制，见 docs/conventions/verification.md 真机门一节")
	}
	cmd := exec.CommandContext(ctx, daemonTest, "-test.v", "-test.run=^TestRealCLICodexQuestions$", "-test.count=1", "-test.timeout=5m")
	cmd.Dir = "../daemon"
	cmd.Env = append(os.Environ(), "KITE_REAL_CLI_TEST=1", "KITE_KQ_RELAY_URL="+server.URL, "KITE_KQ_RELAY_TOKEN="+mt.Token, "KITE_KQ_RELAY_MACHINE="+mt.MachineID)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("real native dispatcher chain: %v", err)
	}
	events, err := a.agentEvents.ListAgentEvents(ctx, owner, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	waiting := 0
	for _, event := range events {
		if event.Kind != sessiontools.EventSessionWaiting {
			continue
		}
		var detail map[string]any
		if json.Unmarshal(event.Payload, &detail) != nil {
			t.Fatalf("invalid persisted question detail: %+v", event)
		}
		prompt, _ := detail["prompt"].(string)
		if detail["reason"] != "question" || !strings.Contains(prompt, "Which ") {
			t.Fatalf("persisted question semantics: %+v", event)
		}
		waiting++
	}
	if waiting != 8 {
		t.Fatalf("eight actual batches must persist exactly eight times, got %d", waiting)
	}
	t.Logf("verified %d in-memory dispatcher question waits over real daemon WS", waiting)
}

// Match main's retry worker: deliveryWake wakes receipt waiters, but pending
// successors need this worker after a predecessor settles not_confirmed.
func startCodexQuestionDeliveryWorker(t *testing.T, parent context.Context, a *App) {
	t.Helper()
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.runSessionDeliveries(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}
