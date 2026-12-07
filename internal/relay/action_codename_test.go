package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
	"github.com/lumenlanai/kite/wire"
)

// ── 代号规范化 ──────────────────────────────────────────────────────────────

var userActor = dossierActor{Kind: dossierActorUser}

func ptrStr(s string) *string { return &s }

// seedCodenameTask 建一条进行中的代号行动：sLead 主持，sMember 在跑（挂在路 J 下）。返回行动号。
func seedCodenameTask(t *testing.T, a *App, codename string) string {
	t.Helper()
	// Legacy action fixtures still need an authoritative ownership source when
	// their kept conversations move into fresh light actions on end.
	if _, owned, err := lookupMachineOwner(a.authn, "m1"); err == nil && !owned {
		a.authn.Issue("m1", MachineScope{})
		a.authn.BindOwner("m1", "userA")
	}
	ctx := context.Background()
	seedTUISession(t, a, "m1", "sLead", "claude-code")
	head, err := a.createActionDraft(ctx, "userA", userActor, createDraftInput{Codename: codename, Brief: "测试行动", Goal: "# 目标\n把事做完"})
	if err != nil {
		t.Fatal(err)
	}
	empty := ""
	// 把更新时间推到宽限期之前，状态机才会据实判断。
	cur, changed, err := a.tasks.TransitionTask(ctx, "userA", head.ID, TaskTransition{From: []string{actionStateDraft}, To: actionStateActive, ExpectedMain: &empty, NextMain: ptrStr("sLead"), At: time.Now().Add(-time.Hour)})
	if err != nil || !changed {
		t.Fatalf("draft→active: %v changed=%v", err, changed)
	}
	a.cacheTask(cur)
	sessionMutationOK(a.sessions.SetTask("sLead", head.ID, taskRoleMain))
	a.sessions.NoteDispatch("sMember", sessionDispatch{BySession: "sLead", Goal: "J 设计", TaskID: head.ID, TaskRole: taskRoleMember, TaskLane: "J"})
	seedTUISession(t, a, "m1", "sMember", "claude-code")
	if _, err := a.dossier.UpsertLane(ctx, ActionLane{TaskID: head.ID, Owner: "userA", LaneKey: "J", Title: "J 设计", Status: laneStatusRunning, SessionID: "sMember", UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	return head.ID
}

// 「继续 / 换主持」主路：预览不因档案大而失败；新主持的第一句只给身份与读法，不附档案正文（用户 11-06）。
// 生产 11-06：「智能体顺手」42 个对话，续接包装不下，预览 start-plan 回 503「服务暂时没有响应」。
func TestActionStartOpensWithReadingGuideOnly(t *testing.T) {
	t.Run("store_before_limit", func(t *testing.T) {
		ctx := context.Background()
		store := newMemAgentTaskStore()
		now := time.Now().UTC()
		store.tasks["tk_own"] = AgentTask{ID: "tk_own", Owner: "alice", LaunchClient: "client-a", State: actionStateDraft, UpdatedAt: now}
		store.tasks["tk_other_client"] = AgentTask{ID: "tk_other_client", Owner: "alice", LaunchClient: "client-b", State: actionStateDraft, UpdatedAt: now.Add(time.Minute)}
		store.tasks["tk_other_owner"] = AgentTask{ID: "tk_other_owner", Owner: "bob", LaunchClient: "client-a", State: actionStateDraft, UpdatedAt: now.Add(2 * time.Minute)}
		store.tasks["tk_account"] = AgentTask{ID: "tk_account", Owner: "alice", State: actionStateDraft, UpdatedAt: now.Add(3 * time.Minute)}
		rows, err := store.ListTasksForClient(ctx, "alice", "client-a", actionStateDraft, 1)
		if err != nil || len(rows) != 1 || rows[0].ID != "tk_own" {
			t.Fatalf("scoped list = %#v, %v", rows, err)
		}
		for _, id := range []string{"tk_other_client", "tk_other_owner", "tk_account"} {
			if _, found, err := store.GetTaskForClient(ctx, "alice", "client-a", id); err != nil || found {
				t.Fatalf("unexpected access to %s: found=%v err=%v", id, found, err)
			}
		}
		if _, found, err := store.GetTaskForClient(ctx, "alice", "", "tk_account"); err != nil || found {
			t.Fatalf("empty client must not access account actions: found=%v err=%v", found, err)
		}
	})
	t.Run("start_ownership", func(t *testing.T) {
		a := &App{}
		task := AgentTask{Codename: "app-action", LaunchClient: "client-a", State: actionStateDraft}
		actor := dossierActor{Kind: dossierActorApp, ID: "client-a", Confirmed: true}
		if err := a.authorizeStart(task, actor); err != nil {
			t.Fatalf("own draft: %v", err)
		}
		actor.ID = "client-b"
		if err := a.authorizeStart(task, actor); err == nil {
			t.Fatal("another client can start the draft")
		}
		actor.ID = "client-a"
		task.State = actionStateActive
		if err := a.authorizeStart(task, actor); err == nil {
			t.Fatal("app can resume an active action")
		}
	})
	ctx := context.Background()
	a := newTestApp()
	dc := seedOwnedMachine(a, "userA", "m1", "")
	id := seedCodenameTask(t, a, "接手开场")
	seedResumeScale(t, a, id)
	now := time.Now()
	for i := 0; i < 80; i++ { // 必备内容（开着的待办）自己就超过 24 KB
		if _, _, err := upsertTodoForTest(ctx, a.dossier, ActionTodo{TaskID: id, Owner: "userA", Body: scaleSentence("待办", i, actionTodoBodyMaxRunes), Who: "user", State: "open", CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	req := actionStartParams{TaskID: id, MachineID: "m1", Workspace: "~/work", Agent: "claude"}
	if _, err := a.planActionStart(ctx, "userA", userActor, req); err != nil {
		t.Fatalf("预览不能因为档案大而失败：%v", err)
	}
	drain(dc)
	if _, err := a.executeActionStart(ctx, "userA", codenameActor(true), req); err != nil { // 网页与 MCP 都是确认之后才执行
		t.Fatalf("接手失败：%v", err)
	}
	var opening string
	for _, f := range collectDaemonFrames(dc) {
		var s wire.SessionStart
		if f.Type == wire.TypeSessionStart && f.Decode(&s) == nil {
			opening = s.InitialPrompt
		}
	}
	if opening == "" {
		t.Fatal("没有发出新主持的对话")
	}
	for _, want := range []string{"接手开场", id, "kite_get_action_resume_pack", "kite_list_action_log", "接手第一步"} {
		if !strings.Contains(opening, want) {
			t.Fatalf("开场缺「%s」：%s", want, opening)
		}
	}
	if strings.Contains(opening, "把事做完") || len(opening) > 2<<10 {
		t.Fatalf("开场不该附档案正文（%d 字节）：%s", len(opening), opening)
	}
}

func TestActionFilesLayerFoldersCountOnlyActionFilesWithPlan(t *testing.T) {
	var deps AppDeps
	if testMySQLConfigured() {
		pg, done := openTestMySQL(t, requireMySQLDSN(t))
		t.Cleanup(done)
		deps.DB = pg
	}
	a := NewAppWithDeps(&Config{}, zap.NewNop(), deps)
	owner := storageNewID("zqr-")
	task, err := a.createActionDraft(t.Context(), owner, userActor, createDraftInput{Codename: "文件按层", Brief: "测试目录"})
	if err != nil {
		t.Fatal(err)
	}
	router := coreLifecycleRouter(a, Identity{Actor: owner, Kind: credentialWeb})
	w := lifecycleRequest(router, "GET", "/v1/tasks/tk_missing/files?dir=&kinds=action_file", nil)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "action_not_found") {
		t.Fatalf("missing action: %d %s", w.Code, w.Body.String())
	}
	base := "/v1/tasks/" + task.ID + "/files?dir=&kinds=action_file"
	if deps.DB == nil {
		w := lifecycleRequest(router, "GET", base, nil)
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "storage_usage_unavailable") {
			t.Fatalf("storage unavailable: %d %s", w.Code, w.Body.String())
		}
		t.Log("Light CI has no MySQL; the targeted run checks stored files, folder counts and pagination.")
		return
	}
	ctx := dbpolicytest.FixtureContext(t.Context())
	for _, path := range []string{generatedActionPlanPath, "报告/a.md", "报告/归档/b.md"} {
		if _, err := a.storage.db.ExecContext(ctx, `INSERT INTO agent_task_docs(task_id,path,version,owner,sha256,size,content,created_at)
 VALUES (?,?,1,?,?,1,'x',UTC_TIMESTAMP(6))`, task.ID, path, owner, digest.Bytes([]byte("x"))); err != nil {
			t.Fatal(err)
		}
	}
	key := owner + "/artifact.txt"
	hash := digest.Bytes([]byte(key))
	if _, err := a.storage.db.ExecContext(ctx, `INSERT INTO storage_inventory(object_hash,owner,registry_id,bucket,object_key,revision,present,size_bytes,etag,resource_ref,observed_at,seq)
 VALUES (?,?,'kite-artifacts-v1','private',?,1,1,1,'','',UTC_TIMESTAMP(6),1)`, hash, owner, key); err != nil {
		t.Fatal(err)
	}
	if _, err := a.storage.db.ExecContext(ctx, `INSERT INTO storage_project_object_refs(owner,project_id,object_hash,object_key) VALUES (?,?,?,?)`, owner, task.ID, hash, key); err != nil {
		t.Fatal(err)
	}
	read := func(query string) storageFilePage {
		t.Helper()
		w := lifecycleRequest(router, "GET", base+query, nil)
		var page storageFilePage
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil {
			t.Fatalf("file layer: %d %s", w.Code, w.Body.String())
		}
		return page
	}
	page := read("")
	if len(page.Folders) != 1 || page.Folders[0].Path != "报告" || page.Folders[0].Count != 2 {
		t.Fatalf("expected only 报告/ with two action files, got %+v", page.Folders)
	}
	first := read("&limit=1")
	if len(first.Files) != 0 || first.NextAfter == "" {
		t.Fatalf("first page included files or lost its cursor: %+v", first)
	}
	last := read("&limit=1&after=" + url.QueryEscape(encodePathCursor(first.NextAfter)))
	if last.NextAfter != "" || len(last.Files) != 2 || last.Files[0].Path != legacyActionPlanPath || last.Files[1].Path != generatedActionPlanPath {
		t.Fatalf("last page should end with the generated plan after the legacy plan: %+v", last)
	}
}
