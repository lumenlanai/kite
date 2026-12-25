package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// headless 领队与 harness 编排 loop。
//
// 🔴 领队此前是一把长驻 PTY：调度节奏由模型的自觉决定，relay 不掌握主动权。
// 一切推进都靠往那把 PTY 注入新输入——代码注释里写得很直白：真 TUI 是交互式的，
// 没有新输入就没有新回合。

// harnessScene 是一场「领队机 + 执行机都在线、计划已就位」的最小行动现场。
type harnessScene struct {
	app     *App
	project ActionProject
	lead    *wsConn
	worker  *wsConn
}

func newHarnessScene(t *testing.T, projectID string, slots int) harnessScene {
	t.Helper()
	app := newTestApp()
	lead := seedOwnedMachine(app, "alice", "M-lead", "")
	workerScope := MachineScope{AgentPermissions: map[string]string{"codex": "fullAccess"}}
	worker := seedOwnedMachineScoped(app, "alice", "M-worker", workerScope)
	app.registry.Connect("M-lead", "lead", "", []AgentInfo{{
		Name: "codex", Vendor: "codex", Installed: true,
	}}, MachineScope{})
	app.registry.Connect("M-worker", "worker", "", []AgentInfo{{
		Name: "codex", Vendor: "codex", Installed: true,
	}}, workerScope)

	project := reservationTestProject(projectID, slots)
	project.OrchestratorSnapshot.MachineID = "M-lead"
	project.OrchestratorSnapshot.Agent = "codex"
	project.OrchestratorSnapshot.Workspace = "/work/lead"
	// 派发执行体时要把项目固定方法论整包交给它（renderWorkerMethodologyPrompt），
	// 没有引用时派发会以「方法论版本不存在」失败——生产上的项目一定有一份，场景也照此配齐。
	project.OrchestratorSnapshot.MethodologyRef = app.methodologies.DefaultRef()
	project, err := app.actionRuntime.CreateProject(context.Background(), project)
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	drain(lead)
	drain(worker)
	return harnessScene{app: app, project: project, lead: lead, worker: worker}
}

func leadPrompt(t *testing.T, scene harnessScene) (string, error) {
	t.Helper()
	promptCh := make(chan string, 1)
	go func() {
		for message := range scene.lead.send {
			if message.json.Type != wire.TypeRemoteAgentRequest {
				continue
			}
			var request wire.RemoteAgentRequest
			if message.json.Decode(&request) != nil {
				continue
			}
			promptCh <- request.Prompt
			scene.app.handleDaemonFrame("M-lead", mustFrame(t, wire.TypeRemoteAgentResponse, wire.RemoteAgentResponse{
				ReqID: request.ReqID, TargetMachineID: "M-lead", Status: wire.RemoteStatusOK, Result: "{}",
			}))
			return
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if _, err := scene.app.callHeadlessLead(ctx, headlessLeadCall{
		Owner: "alice", ProjectID: scene.project.ID, MachineID: "M-lead", Agent: "codex",
		Workspace: "~/work", Purpose: "di-locale-test", Prompt: "任务：这一步只写计划，不改文件。",
		MaxAttempts: 1, Timeout: 3 * time.Second,
	}); err != nil {
		return "", err
	}
	select {
	case prompt := <-promptCh:
		return prompt, nil
	case <-time.After(2 * time.Second):
		t.Fatal("没有发出 remote.agent.request")
		return "", nil
	}
}

func TestAgentLanguageDeclarationByLocale(t *testing.T) {
	scene := newHarnessScene(t, "tk_di_language", 4)
	app := scene.app
	en := "en"
	if err := app.uiPrefs.put(context.Background(), "alice", 0, uiPrefs{Locale: &en, Revision: 1}); err != nil {
		t.Fatal(err)
	}
	decl := agenttext.T(agenttext.EN, "instr.user_language", nil)
	prompt, err := leadPrompt(t, scene)
	if err != nil || !strings.HasPrefix(prompt, decl+"\n\n") {
		t.Fatalf("en 账号的一次性调用要以语言声明开头（err=%v）：%q", err, prompt)
	}
	if contract := wire.ActionReportEnvelopeContract() + workerWorkspaceAndGateLines(); strings.Contains(contract, "读你的中文") {
		t.Fatal("执行体契约里还留着「读你的中文」")
	}
	initialize := func(t *testing.T) string {
		t.Helper()
		r := gin.New()
		r.Use(func(c *gin.Context) { c.Set("identity", Identity{Actor: "alice", Kind: credentialWeb}); c.Next() })
		r.POST("/mcp", app.postSessionMCP)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)))
		var reply struct {
			Result struct {
				Instructions string `json:"instructions"`
			} `json:"result"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &reply) != nil {
			t.Fatalf("initialize: %d %s", w.Code, w.Body.String())
		}
		return reply.Result.Instructions
	}
	if got := initialize(t); !strings.HasPrefix(got, decl+"\n\n") {
		t.Fatalf("en 账号的远程 MCP 说明要以语言声明开头：%q", got)
	}
	zh := "zh"
	if err := app.uiPrefs.put(context.Background(), "alice", 1, uiPrefs{Locale: &zh, Revision: 2}); err != nil {
		t.Fatal(err)
	}
	if got := initialize(t); strings.Contains(got, decl) {
		t.Fatal("zh 账号的远程 MCP 说明不该带语言声明")
	}
	if prompt, err = leadPrompt(t, scene); err != nil || strings.Contains(prompt, decl) {
		t.Fatalf("zh 账号的一次性调用不该带语言声明（err=%v）：%q", err, prompt)
	}
}

func TestActionDocumentReferencesRecognizeEnglish(t *testing.T) {
	const docPath, docKind = "任务单/T.md", docKindBrief
	// @name: 形式的限定引用默认放行；写明「事实来源」才当成本机事实来源而拒绝——中英文同一口径。
	if _, err := actionDocContract(docPath, docKind, []byte("@design:/home/you/work/abc/design.md\n")); err != nil {
		t.Fatalf("限定引用不该被当成本机事实来源：%v", err)
	}
	for _, body := range []string{"先读 @design:/home/you/work/abc/design.md\n",
		"Read first @design:/home/you/work/abc/design.md\n", "Read this first @design:/home/you/work/abc/design.md\n",
		"The source of truth @design:/home/you/work/abc/design.md\n", "Task basis @design:/home/you/work/abc/design.md\n"} {
		if _, err := actionDocContract(docPath, docKind, []byte(body)); err == nil {
			t.Fatalf("事实来源声明没认出来：%q", body)
		}
	}
	if _, err := actionDocContract(docPath, docKind, []byte("随手记一个路径 /home/you/work/abc/design.md\n")); err == nil {
		t.Fatal("受保护文档里的裸本机路径仍要被拒")
	}
}

// A recognised reason does not change which kind of failure an unattended run records.
func TestHeadlessCallFailureCategories(t *testing.T) {
	scene := newHarnessScene(t, "tk_failure_categories", 1)
	for _, tc := range []struct {
		code             string
		noFinalMessage   bool
		unattended, seen string
	}{
		{"agent_login_required", false, "unattended_process_failed", "process_failed"},
		{"agent_version_unsupported", false, "unattended_process_failed", "process_failed"},
		{"agent_quota_exhausted", true, "unattended_bad_shape", "invalid_result_shape"},
	} {
		go func() {
			for message := range scene.lead.send {
				var request wire.RemoteAgentRequest
				if message.json.Type == wire.TypeRemoteAgentRequest && message.json.Decode(&request) == nil {
					scene.app.handleDaemonFrame("M-lead", mustFrame(t, wire.TypeRemoteAgentResponse, wire.RemoteAgentResponse{
						ReqID: request.ReqID, TargetMachineID: "M-lead", Status: wire.RemoteStatusError,
						Error: "agent stopped", ErrorCode: tc.code, NoFinalMessage: tc.noFinalMessage,
					}))
					return
				}
			}
		}()
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		_, err := scene.app.callHeadlessLead(ctx, headlessLeadCall{
			Owner: "alice", ProjectID: scene.project.ID, MachineID: "M-lead", Agent: "codex",
			Workspace: "~/work", Purpose: "failure-categories", Prompt: "probe", MaxAttempts: 1, Timeout: 3 * time.Second,
		})
		cancel()
		if got := unattendedFailureCodeOf(err); got != tc.unattended || headlessAuditErrorCode(err) != tc.seen {
			t.Errorf("%s noFinalMessage=%t: %q / %q (%v)", tc.code, tc.noFinalMessage, got, headlessAuditErrorCode(err), err)
		}
	}
}
