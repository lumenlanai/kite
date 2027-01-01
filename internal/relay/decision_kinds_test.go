package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// 待决种类只有一份：relay 按常量拼出的清单与 sessiontools 里给工具说明用的逐项一致，
// 网页接口与 list_decisions 用同一个校验。加一类待决漏改任何一边，这里就红。
func TestDecisionKindsSingleSource(t *testing.T) {
	if !validDecisionKind("bot_result") {
		t.Fatal("automation results are absent from the inbox decision kinds")
	}
	t.Run("inbox without external project source", func(t *testing.T) {
		app := NewAppWithDeps(&Config{DevAllowNoWebAuth: true}, zap.NewNop(), AppDeps{Plugins: []ext.RelayPlugin{}})
		router := gin.New()
		app.RegisterRoutes(router)
		req := httptest.NewRequest("GET", "/v1/decisions?kind=acceptance_plan", nil)
		req.Header.Set("X-Kite-User", "reader")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		var inbox struct {
			UnavailableSources []string
			Decisions          []decisionView
		}
		if err := json.Unmarshal(w.Body.Bytes(), &inbox); err != nil || w.Code != 200 || len(inbox.Decisions) != 0 || len(inbox.UnavailableSources) != 1 || inbox.UnavailableSources[0] != "flicker" {
			t.Fatalf("disconnected acceptance inbox: HTTP %d %s", w.Code, w.Body.String())
		}
	})
	t.Run("acceptance plan cannot be answered by an agent", func(t *testing.T) {
		source := &decisionFixtureProjects{}
		app := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{})
		app.projectDocuments = source
		router := gin.New()
		router.POST("/v1/decisions/:id/answer", func(c *gin.Context) {
			c.Set("identity", ext.Principal{Actor: "userA"})
			c.Set("actor", "userA")
			c.Set("agentCredential", true)
			app.postDecisionAnswer(c)
		})
		denied := httptest.NewRecorder()
		router.ServeHTTP(denied, httptest.NewRequest(http.MethodPost, "/v1/decisions/apc_pc_1/answer",
			strings.NewReader(`{"action":"confirm","cardVersion":7,"digest":"digest-1","redlines":[]}`)))
		if denied.Code != http.StatusForbidden || source.calls != 0 {
			t.Fatalf("agent answered: %d calls=%d", denied.Code, source.calls)
		}
	})
	t.Run("a run confirmation card is left alone by every other entry", func(t *testing.T) {
		app := newTestApp()
		app.delegatedPolicy = decisionAppPolicy{}
		past := time.Now().Add(-time.Hour)
		card, _, err := app.decisions.CreateDecision(t.Context(), AgentDecision{ID: "fr_card", Owner: "userA", Question: "Start this release?", Persistent: true, CreatedAt: past.Add(-time.Hour), ExpiresAt: &past})
		if err != nil {
			t.Fatal(err)
		}
		if view := app.decisionViewOf(card); view.Kind != "flow_run" {
			t.Fatalf("card kind = %q", view.Kind)
		}
		app.sweepDueDecisions(t.Context(), time.Now())
		phone := Identity{Actor: "userA", Kind: credentialDelegated}
		for _, id := range []Identity{phone, {Actor: "userA", Kind: credentialWeb}} {
			for path, body := range map[string]string{"answer": `{"answer":"yes"}`, "dismiss": `{}`} {
				w := lifecycleRequest(decisionCardRouter(app, id), http.MethodPost, "/v1/decisions/fr_card/"+path, json.RawMessage(body))
				if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "decision_kind_mismatch") {
					t.Fatalf("%q %s = %d %s", id.Kind, path, w.Code, w.Body.String())
				}
			}
		}
		app.handleWebCommandCtx("userA", "", "", nil, mustFrame(t, wire.TypeReviewResponse, wire.ReviewAnswer{ReqID: "fr_card", Answer: "yes"}))
		_, err = app.agentLoopTool(t.Context(), agentCredential{ID: "cred", Owner: "userA"}, sessiontools.WithdrawDecision, json.RawMessage(`{"decisionId":"fr_card"}`))
		if err == nil || err.Error() != "flow_user_only" {
			t.Fatalf("an agent withdrew the card: %v", err)
		}
		if d, _, _ := app.decisions.GetDecision(t.Context(), "userA", "fr_card"); !d.pending() {
			t.Fatalf("the card changed: %+v", d)
		}
	})
	t.Run("the database sweep leaves run confirmation cards alone", func(t *testing.T) {
		pg, err := OpenMySQL(t.Context(), mysqlDSN(t), zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pg.Close() })
		store := NewMysqlAgentDecisionStore(pg)
		// Older than anything else in the shared database, so both sit at the head of the sweep.
		past := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
		suffix := strings.ReplaceAll(uuid.NewString(), "-", "")
		for _, id := range []string{"fr_" + suffix, "dq_" + suffix} {
			if _, _, err := store.CreateDecision(t.Context(), AgentDecision{ID: id, Owner: "userA", Question: "due?", Persistent: true, CreatedAt: past, ExpiresAt: &past}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = pg.db.Exec("DELETE FROM agent_decisions WHERE id=?", id) })
		}
		due, err := store.DueDecisions(t.Context(), time.Now(), 200)
		if err != nil {
			t.Fatal(err)
		}
		var mine []string
		for _, d := range due {
			if strings.HasSuffix(d.ID, suffix) {
				mine = append(mine, d.ID)
			}
		}
		if !slices.Equal(mine, []string{"dq_" + suffix}) {
			t.Fatalf("due = %v", mine)
		}
		// Run cards are left out before the limit is applied, so they take no other card's place.
		owner := "hidden-" + suffix
		for i, id := range []string{"dq_app", "fr_wait", "fr_done"} {
			if _, _, err := store.CreateDecision(t.Context(), AgentDecision{ID: id + suffix, Owner: owner, Question: "?", Persistent: true, CreatedAt: past.Add(time.Duration(i) * time.Second)}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = pg.db.Exec("DELETE FROM agent_decisions WHERE id=?", id+suffix) })
		}
		if _, _, err := store.ResolveDecision(t.Context(), owner, "fr_done"+suffix, decisionWithdrawn, "", "user", "web", time.Now()); err != nil {
			t.Fatal(err)
		}
		for keep, want := range map[bool]string{false: "dq_app", true: "fr_wait"} {
			got, err := store.ListDecisionsHidingRunCards(t.Context(), owner, false, keep, 1)
			if err != nil || len(got) != 1 || got[0].ID != want+suffix {
				t.Fatalf("list hiding run cards (keep pending %v) = %+v %v", keep, got, err)
			}
		}
	})
	t.Run("persisted confirmation cards", func(t *testing.T) {
		const old = `{"acceptancePlan":{"confirmationId":"c","project":"p","projectName":"Project","deerlightProjectId":"linked","version":"v1","planId":"plan","digest":"digest","cardVersion":3,"round":2,"preview":{"total":1,"redline":1,"preRelease":1,"postRelease":0,"supersedesRevision":1},"expiresAt":"2030-01-01T00:00:00Z","items":[{"id":"1","statement":"ship","ownership":"team","verifyStage":"pre_release","redline":true}],"itemsTruncated":false,"webUrl":""},
		"storageCleanup":{"id":"sc_1","decisionId":"sc_1","mode":"trash","state":"awaiting_user","items":[],"bytes":0,"externalRefsUnknown":false,"expiresAt":"2030-01-02T00:00:00Z","createdAt":"2030-01-01T00:00:00Z","results":[],"selections":[]},
		"createConfirm":{"ref":"r","subject":"quote","tool":"music","summary":"preview","points":999999999999.001,"timePoints":0.001,"pricing":"fixed","funding":{"renewable":0.001,"permanent":3,"shortfall":0},"cardVersion":2,"digest":"digest","expiresAt":"2030-01-01T00:00:00Z","edit":{"sourceUrl":"source","maskUrl":"mask","instruction":"crop"},"reference":{"kind":"upload","title":"ref","thumbUrl":"thumb"},"music":{"title":"song","styles":["folk"],"vocal":"none","lyrics":"words","lyricsSource":"user","versions":2}}}`
		var card decisionView
		if err := json.Unmarshal([]byte(old), &card); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(card)
		if err != nil {
			t.Fatal(err)
		}
		var original, restored map[string]json.RawMessage
		if err := json.Unmarshal([]byte(old), &original); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &restored); err != nil {
			t.Fatal(err)
		}
		for key, want := range original {
			if !bytes.Equal(restored[key], want) {
				t.Errorf("persisted %s changed: %s", key, restored[key])
			}
		}
	})

	if decisionKindCreateConfirm != "create_confirm" || !validDecisionKind("create_confirm") {
		t.Fatal("create confirmation kind missing")
	}
	a, b := slices.Clone(decisionKinds), slices.Clone(sessiontools.DecisionKinds)
	slices.Sort(a)
	slices.Sort(b)
	if !slices.Equal(a, b) {
		t.Fatalf("relay %v\nsessiontools %v", a, b)
	}
	for _, k := range append(slices.Clone(decisionKinds), "all") {
		if !validDecisionKind(k) {
			t.Fatalf("%s 应被接受", k)
		}
	}
	if decisionKindServerAccess != "server_access" || !slices.Contains(a, decisionKindServerAccess) || !slices.Contains(b, decisionKindServerAccess) {
		t.Fatal("server access decision kind is missing or incorrect")
	}
	for _, k := range []string{"", "storage", "Release", "nope"} {
		if validDecisionKind(k) {
			t.Fatalf("%q 不应被接受", k)
		}
	}
}

// 智能体能只读地看到移除电脑这类待决（此前完全看不到），每条带 kind，按 kind 能单独列出。
func TestListDecisionsShowsMachineRemovalReadOnly(t *testing.T) {
	app := newTestApp()
	ctx := context.Background()
	owner := "u_q3"
	now := time.Now()
	for _, d := range []AgentDecision{
		{ID: "mr_q3", Owner: owner, Question: "移除这台电脑？", Options: []string{"移除", "保留"}, Context: `{"machineId":"m1"}`, CreatedAt: now},
		{ID: "dq_q3", Owner: owner, Question: "选哪个？", Options: []string{"甲", "乙"}, CreatedAt: now.Add(time.Second)},
	} {
		if _, _, err := app.decisions.CreateDecision(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	c := agentCredential{ID: "cred_q3", Owner: owner}
	list := func(kind string) []map[string]any {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"kind": kind})
		res, err := app.agentLoopTool(ctx, c, sessiontools.ListDecisions, raw)
		if err != nil {
			t.Fatalf("kind=%s: %v", kind, err)
		}
		return res.(map[string]any)["decisions"].([]map[string]any)
	}
	got := list(decisionKindMachineRemoval)
	if len(got) != 1 || got[0]["decisionId"] != "mr_q3" || got[0]["kind"] != decisionKindMachineRemoval {
		t.Fatalf("kind=machine_removal 应只列那一条并带 kind：%v", got)
	}
	got = list(decisionKindAsk)
	if len(got) != 1 || got[0]["decisionId"] != "dq_q3" || got[0]["kind"] != decisionKindAsk {
		t.Fatalf("kind=ask 不应混进移除电脑：%v", got)
	}
	for _, kind := range []string{decisionKindRelease, decisionKindMachineMerge, decisionKindStorage} {
		if _, err := app.agentLoopTool(ctx, c, sessiontools.ListDecisions, json.RawMessage(`{"kind":"`+kind+`"}`)); err != nil {
			t.Fatalf("kind=%s 应被接受：%v", kind, err)
		}
	}
}

func TestLegacyTruncatedApprovalCannotExecute(t *testing.T) {
	a := newTestApp()
	long := "ap_" + strings.Repeat("a", 64) // 67 字符：早期版本的审批号
	trunc := long[:64]
	if err := a.actionGrants.putApproval(context.Background(), actionApproval{DecisionID: trunc, Owner: "userA", TaskID: "tk_1", Kind: approvalRaiseLimit, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	ap, ok := a.approvalOf(long)
	if ok {
		t.Fatalf("truncated identity must not authorize execution: %+v", ap)
	}
	stored, found, err := a.actionGrants.getApproval(context.Background(), trunc)
	if err != nil || !found || stored.Outcome != nil {
		t.Fatalf("legacy record changed: %+v %v", stored, err)
	}
}

func TestRaiseApprovalApprovedAppliesMySQL(t *testing.T) {
	pg, err := OpenMySQL(context.Background(), mysqlDSN(t), zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Close() })
	ctx := context.Background()
	a := newTestApp()
	a.actionGrants = &actionGrantStore{db: pg.db}
	a.decisions = NewMysqlAgentDecisionStore(pg) // 发卡把审批行与决定写进同一个事务
	id := seedCodenameTask(t, a, "审批上限")
	task, err := a.loadCodenameTask(ctx, "userA", id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.db.Exec("DELETE FROM action_approvals WHERE task_id=?", id)
		_, _ = pg.db.Exec("DELETE FROM agent_task_concurrency WHERE task_id=?", id)
		_, _ = pg.db.Exec("DELETE FROM agent_decisions WHERE task_id=?", id)
	})
	caller := agentCredential{ID: "session:sLead", Source: "session", Owner: "userA"}
	// 只有调高才发卡（调低直接生效）：先把上限放到 2，再请求调到 6。
	if err := a.actionGrants.setLimit(ctx, id, "userA", 2, "web"); err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]any{"actionId": task.ID, "maxConcurrent": 6})
	result, err := a.agentSetActionConcurrency(ctx, caller, args)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(result)
	var receipt struct {
		DecisionID string `json:"decisionId"`
	}
	if err := json.Unmarshal(raw, &receipt); err != nil || receipt.DecisionID == "" || len(receipt.DecisionID) > 64 {
		t.Fatalf("generated approval identity does not fit: %s %v", raw, err)
	}
	ap, ok, err := a.actionGrants.getApproval(ctx, receipt.DecisionID)
	if err != nil || !ok {
		t.Fatalf("generated identity not readable: %+v %v", ap, err)
	}
	duplicate := ap
	duplicate.Payload.To = 9
	if err := a.actionGrants.putApproval(ctx, duplicate); err != nil {
		t.Fatalf("duplicate must be idempotent: %v", err)
	}
	read, ok, err := a.actionGrants.getApproval(ctx, ap.DecisionID)
	if err != nil || !ok || read.Payload.To != 6 {
		t.Fatalf("duplicate changed original payload: %+v %v", read, err)
	}
	tooLong := ap
	tooLong.DecisionID = "ap_" + strings.Repeat("a", 64)
	if err := a.actionGrants.putApproval(ctx, tooLong); err == nil {
		t.Fatal("oversized approval silently accepted")
	}
	if _, changed, err := a.finishDecision(ctx, "userA", ap.DecisionID, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web"); err != nil || !changed {
		t.Fatalf("finishDecision: %v %v", changed, err)
	}
	restarted := &actionGrantStore{db: pg.db}
	read, ok, err = restarted.getApproval(ctx, ap.DecisionID)
	if err != nil || !ok || read.Outcome == nil || read.Outcome.Status != "applied" || read.Outcome.Max != 6 {
		t.Fatalf("durable approval outcome: %+v %v", read, err)
	}
	if n, _, err := restarted.limitOf(ctx, id); err != nil || n != 6 {
		t.Fatalf("approved limit not durable: %d %v", n, err)
	}
	card := func(to int) string {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"actionId": task.ID, "maxConcurrent": to})
		out, err := a.agentSetActionConcurrency(ctx, caller, raw)
		cardID, _ := decodeJournalResult(out)["decisionId"].(string)
		if err != nil || cardID == "" {
			t.Fatalf("raise to %d: %v %v", to, out, err)
		}
		return cardID
	}
	// #21：发卡后用户先手改成 10，再点旧卡 → 情况已变，上限仍是用户写的 10。
	stale := card(8)
	if err := a.actionGrants.setLimit(ctx, id, "userA", 10, "web"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.finishDecision(ctx, "userA", stale, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web"); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := restarted.getApproval(ctx, stale); got.Outcome == nil || got.Outcome.Status != "failed" || got.Outcome.Code != "preview_stale" || got.Outcome.Retryable {
		t.Fatalf("stale raise outcome: %+v", got.Outcome)
	}
	if n, _, err := restarted.limitOf(ctx, id); err != nil || n != 10 {
		t.Fatalf("stale raise overwrote the user's limit: %d %v", n, err)
	}
	// #11：卡到期后迟到的同意被拒，不执行。
	late := card(12)
	if _, err := pg.db.Exec("UPDATE agent_decisions SET expires_at=? WHERE id=?", time.Now().Add(-48*time.Hour).UTC(), late); err != nil {
		t.Fatal(err)
	}
	if _, changed, err := a.finishDecision(ctx, "userA", late, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web"); err != nil || changed {
		t.Fatalf("late answer accepted: %v %v", changed, err)
	}
	if got, _, _ := restarted.getApproval(ctx, late); got.Outcome != nil {
		t.Fatalf("expired raise ran: %+v", got.Outcome)
	}
	if n, _, err := restarted.limitOf(ctx, id); err != nil || n != 10 {
		t.Fatalf("expired raise changed the limit: %d %v", n, err)
	}
}

func TestRetryFailedApprovalAppliesOnce(t *testing.T) {
	a := newTestApp()
	ctx := context.Background()
	id := seedCodenameTask(t, a, "并发重试只生效一次")
	now := time.Now()
	d := AgentDecision{ID: "ap_retry_execute_once", Owner: "userA", TaskID: id, SessionID: "sLead", Question: "调高？", Options: relayChoiceLabels("approval"), CreatedAt: now}
	if _, _, err := a.decisions.CreateDecision(ctx, d); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.decisions.ResolveDecision(ctx, d.Owner, d.ID, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web", now); err != nil {
		t.Fatal(err)
	}
	ap := actionApproval{DecisionID: d.ID, Owner: d.Owner, TaskID: id, Kind: approvalRaiseLimit, Payload: actionApprovalPayload{From: a.actionMaxConcurrent(ctx, id), To: 6}, CreatedAt: now, Outcome: &actionApprovalOutcome{Status: "failed", Code: "request_unavailable", Retryable: true, At: now}}
	if err := a.actionGrants.putApproval(ctx, ap); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 8)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := a.retryApproval(ctx, agentCredential{Owner: d.Owner}, d.ID)
			results <- err
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	succeeded := 0
	for err := range results {
		if err == nil {
			succeeded++
		} else if err.Error() != "decision_not_retryable" {
			t.Fatal(err)
		}
	}
	if succeeded != 1 {
		t.Fatalf("successful executions=%d", succeeded)
	}
	rows := a.audit.Query(AuditQuery{Kind: AuditActionGrant, Result: "limit_set", MaxRows: 100})
	applied := 0
	for _, row := range rows {
		if strings.Contains(row.Detail, "user:decision:"+d.ID) {
			applied++
		}
	}
	if applied != 1 || a.actionMaxConcurrent(ctx, id) != 6 {
		t.Fatalf("actual application count=%d limit=%d", applied, a.actionMaxConcurrent(ctx, id))
	}
}

func TestMissingApprovalPreservesActualDecision(t *testing.T) {
	cases := []struct{ name, status, by, answer, want string }{
		{"approved", decisionAnswered, decisionByUser, relayChoiceLabel("approval.approve"), "failed"},
		{"declined", decisionAnswered, decisionByUser, "不同意", "declined"},
		{"expired", decisionExpired, "", "", "expired"},
		{"withdrawn", decisionWithdrawn, "", "", "withdrawn"},
		{"agent answer", decisionAnswered, "agent", relayChoiceLabel("approval.approve"), "declined"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestApp()
			id := "ap_missing_regression"
			ctx := context.Background()
			if _, _, err := a.decisions.CreateDecision(ctx, AgentDecision{ID: id, Owner: "userA", TaskID: "tk-missing", Question: "是否同意？", Options: []string{relayChoiceLabel("approval.approve"), "不同意"}, Persistent: true, CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if _, changed, err := a.finishDecision(ctx, "userA", id, tc.status, tc.answer, tc.by, "web"); err != nil || !changed {
				t.Fatalf("finishDecision changed=%v err=%v", changed, err)
			}
			ap, ok := a.approvalOf(id)
			if !ok || ap.Outcome == nil || ap.Outcome.Status != tc.want {
				t.Fatalf("decision misreported: %+v", ap)
			}
			if tc.want != "failed" && ap.Outcome.Code != "" {
				t.Fatalf("rejected request reported as approved missing: %+v", ap.Outcome)
			}
		})
	}
}

func TestRetryApprovalUnknownStartRemainsApplyingAndReconciles(t *testing.T) {
	a := newTestApp()
	ctx := context.Background()
	task := seedCodenameTask(t, a, "审批恢复")
	id := "ap_start_retry_regression"
	d := AgentDecision{ID: id, Owner: "userA", TaskID: task, SessionID: "sLead", Question: "start?", Options: relayChoiceLabels("approval"), CreatedAt: time.Now().Add(-time.Hour)}
	if _, _, err := a.decisions.CreateDecision(ctx, d); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.decisions.ResolveDecision(ctx, d.Owner, d.ID, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web", time.Now()); err != nil {
		t.Fatal(err)
	}
	run := sessionToolArgs{MachineID: "m1", Agent: "claude", Workspace: "~/work", Key: "approval-start:" + id}
	res, err := a.sessionCommands.run(ctx, "userA", sessiontools.Start, run, func() (any, error) {
		return map[string]any{"status": "dispatch_unconfirmed", "sessionId": sessionCommandSessionID("userA", run.Key)}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if res == nil {
		t.Fatal("missing dispatch receipt")
	}
	payloadRun := run
	payloadRun.Key = ""
	ap := actionApproval{DecisionID: id, Owner: "userA", TaskID: task, Kind: approvalStartMember, CreatedAt: time.Now().Add(-time.Hour), Payload: actionApprovalPayload{Start: &payloadRun, Host: "sLead"}, Outcome: &actionApprovalOutcome{Status: "failed", Code: "machine_offline", Retryable: true, At: time.Now().Add(-time.Minute)}}
	if err := a.actionGrants.putApproval(ctx, ap); err != nil {
		t.Fatal(err)
	}
	if _, err := a.retryApproval(ctx, agentCredential{Owner: "userA"}, id); err != nil {
		t.Fatal(err)
	}
	current, ok := a.approvalOf(id)
	if !ok || current.Outcome == nil || current.Outcome.Status != "applying" || current.Outcome.Retryable || current.SettledAt != nil {
		t.Fatalf("uncertain start finalized: %+v", current)
	}
	if _, err := a.retryApproval(ctx, agentCredential{Owner: "userA"}, id); err == nil {
		t.Fatal("uncertain start became retryable")
	}
	// Simulate relay restart recovery with an old durable applying timestamp and late startup fact.
	out := *current.Outcome
	out.At = time.Now().Add(-3 * time.Minute)
	if changed, err := a.actionGrants.replaceApprovalOutcome(ctx, id, out); err != nil || !changed {
		t.Fatal(err)
	}
	sid := sessionCommandSessionID("userA", run.Key)
	seedTUISession(t, a, "m1", sid, "claude-code")
	a.sweepApprovals(ctx)
	current, ok = a.approvalOf(id)
	if !ok || current.Outcome == nil || current.Outcome.Status != "started" || current.Outcome.SessionID != sid {
		b, _ := json.Marshal(current)
		t.Fatalf("late start did not reconcile: %s", b)
	}
	// #13：行动外起对话（session_start）也按卡号派生的会话号对账，清扫后记为 started。
	startCard := AgentDecision{ID: "ap_session_start_reconcile", Owner: "userA", SessionID: "sLead", Question: "start?", Options: relayChoiceLabels("approval"), CreatedAt: time.Now().Add(-time.Hour)}
	if _, _, err := a.decisions.CreateDecision(ctx, startCard); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.decisions.ResolveDecision(ctx, "userA", startCard.ID, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web", time.Now()); err != nil {
		t.Fatal(err)
	}
	frozenStart, _ := json.Marshal(frozenSessionStart{Args: sessionToolArgs{MachineID: "m1", Agent: "claude", Workspace: "~/work"}})
	if err := a.actionGrants.putApproval(ctx, actionApproval{DecisionID: startCard.ID, Owner: "userA", Kind: approvalSessionStart, CreatedAt: startCard.CreatedAt,
		Payload: actionApprovalPayload{Kind: approvalSessionStart, MachineIDs: []string{"m1"}, Frozen: frozenStart},
		Outcome: &actionApprovalOutcome{Status: "applying", Attempt: 1, At: time.Now().Add(-3 * time.Minute)}}); err != nil {
		t.Fatal(err)
	}
	startSID := sessionCommandSessionID("userA", "approval-start:"+startCard.ID)
	seedTUISession(t, a, "m1", startSID, "claude-code")
	a.sweepApprovals(ctx)
	if got, ok := a.approvalOf(startCard.ID); !ok || got.Outcome == nil || got.Outcome.Status != "started" || got.Outcome.SessionID != startSID {
		t.Fatalf("session start did not reconcile: %+v", got.Outcome)
	}
	for _, row := range []struct{ target, agent, want string }{
		{"dc_dsh", "deepseek-harness", "deepseek"}, {"dc_opencode", "opencode", "opencode"}, {"", "claude-code", "claude-code"},
	} {
		ap.DecisionID = "ap_agent_" + row.target + row.want
		ap.Payload.Start = &sessionToolArgs{ContainerID: row.target, Agent: row.agent}
		if err := a.actionGrants.putApproval(ctx, ap); err != nil {
			t.Fatal(err)
		}
		if view := a.approvalViewOf(ap.DecisionID); view == nil || view.Agent != row.want {
			t.Fatalf("approval agent %s: %+v", row.agent, view)
		}
	}
}

func TestApplyingApprovalTimeoutReturnsRetryableFailure(t *testing.T) {
	a := newTestApp()
	ctx := context.Background()
	id := "ap_stale_apply_regression"
	d := AgentDecision{ID: id, Owner: "userA", Question: "change?", Options: relayChoiceLabels("approval"), CreatedAt: time.Now().Add(-time.Hour)}
	if _, _, err := a.decisions.CreateDecision(ctx, d); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.decisions.ResolveDecision(ctx, d.Owner, id, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web", time.Now()); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-3 * time.Minute)
	ap := actionApproval{DecisionID: id, Owner: "userA", Kind: approvalRaiseLimit, CreatedAt: time.Now().Add(-time.Hour), Outcome: &actionApprovalOutcome{Status: "applying", At: old}, SettledAt: &old}
	if err := a.actionGrants.putApproval(ctx, ap); err != nil {
		t.Fatal(err)
	}
	a.sweepApprovals(ctx)
	current, ok := a.approvalOf(id)
	// 调上限的下游没有幂等层：超时不自动重跑，记成「结果未知」交给用户核对后重试。
	if !ok || current.Outcome == nil || current.Outcome.Status != "unknown" || !current.Outcome.Retryable {
		t.Fatalf("applying permanently hidden: %+v", current.Outcome)
	}
	if rows := a.audit.Query(AuditQuery{Kind: AuditActionGrant, Result: "limit_set", MaxRows: 100}); len(rows) != 0 {
		t.Fatalf("timed-out approval ran again: %+v", rows)
	}
}

func TestMysqlApprovalRetryClaimIsAtomic(t *testing.T) {
	pg, err := OpenMySQL(context.Background(), mysqlDSN(t), zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Close() })
	ctx := context.Background()
	store := &actionGrantStore{db: pg.db}
	id := "ap_" + uuid.NewString()
	old := time.Now().Add(-time.Hour).UTC()
	t.Cleanup(func() { _, _ = pg.db.Exec("DELETE FROM action_approvals WHERE decision_id=?", id) })
	if err := store.putApproval(ctx, actionApproval{DecisionID: id, Owner: "xkf-mysql", TaskID: "tk_mysql", Kind: approvalRaiseLimit, CreatedAt: old}); err != nil {
		t.Fatal(err)
	}
	// 首次执行、清扫、重试三种认领各自并发 8 路，都只能有一个赢家。
	race := func(step string, claim func() (bool, error)) {
		t.Helper()
		results := make(chan error, 8)
		won := make(chan struct{}, 8)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				ok, err := claim()
				if ok {
					won <- struct{}{}
				}
				results <- err
			}()
		}
		close(start)
		wg.Wait()
		close(results)
		for err := range results {
			if err != nil {
				t.Fatal(step, err)
			}
		}
		if len(won) != 1 {
			t.Fatalf("%s: concurrent claims=%d", step, len(won))
		}
	}
	state := func(step string, attempt int) actionApproval {
		t.Helper()
		got, ok, err := store.getApproval(ctx, id)
		if err != nil || !ok || got.Outcome == nil || got.Outcome.Status != "applying" || got.Outcome.Attempt != attempt ||
			got.Outcome.Retryable || !got.Outcome.At.After(old) || got.SettledAt != nil {
			t.Fatalf("%s: claim state = %+v err=%v", step, got, err)
		}
		return got
	}
	race("first", func() (bool, error) { return store.claimApprovalAttempt(ctx, id, 1, false) })
	first := state("first", 1)
	race("sweep", func() (bool, error) { return store.claimApprovalReconcile(ctx, first) })
	if swept := state("sweep", 1); !swept.Outcome.At.After(first.Outcome.At) {
		t.Fatalf("sweep did not take the attempt: %+v", swept.Outcome)
	}
	if ok, err := store.replaceApprovalOutcome(ctx, id, actionApprovalOutcome{Status: "failed", Code: "machine_offline", Retryable: true, Attempt: 1, At: old}); err != nil || !ok {
		t.Fatalf("seed failed outcome: %v %v", ok, err)
	}
	race("retry", func() (bool, error) { return store.claimApprovalAttempt(ctx, id, 2, true) })
	state("retry", 2)
	if ok, err := store.claimApprovalAttempt(ctx, id, 1, false); err != nil || ok {
		t.Fatalf("first claim reran after retry: %v %v", ok, err)
	}
}

// ── DI-8：relay 自拟的五类决策卡按码判断──
func hasHan(s string) bool {
	for _, r := range s {
		if r >= 0x3400 && r <= 0x9fff {
			return true
		}
	}
	return false
}
func decisionChoiceRouter(a *App, owner string) *gin.Engine {
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("identity", Identity{Actor: owner, Kind: credentialWeb})
		c.Set("actor", owner)
		c.Next()
	})
	r.POST("/v1/decisions/:id/answer", a.postDecisionAnswer)
	return r
}
func postDecisionChoice(t *testing.T, r *gin.Engine, id, answer string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]any{"answer": answer})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/decisions/"+id+"/answer", bytes.NewReader(body)))
	return w
}
func mustAnswerOK(t *testing.T, r *gin.Engine, id, answer string) {
	if w := postDecisionChoice(t, r, id, answer); w.Code != http.StatusOK {
		t.Fatalf("答复 %q：%d %s", answer, w.Code, w.Body.String())
	}
}
func mustCreateChoiceCard(t *testing.T, app *App, card AgentDecision) {
	card.Persistent = true
	if card.CreatedAt.IsZero() {
		card.CreatedAt = time.Now().UTC()
	}
	if _, _, err := app.decisions.CreateDecision(context.Background(), card); err != nil {
		t.Fatal(err)
	}
}
func decisionChoiceTask(t *testing.T, app *App, id string) AgentTask {
	task := AgentTask{ID: id, Owner: "userA", Codename: "DI 卡", Title: "待决卡测试", State: actionStateActive, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if err := app.tasks.CreateTask(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	store, ok := app.dossier.(*memActionDossierStore)
	if !ok {
		t.Fatalf("dossier = %T", app.dossier)
	}
	store.ov().criteria[task.ID] = []ActionCriterion{{ID: "c1", TaskID: task.ID, Owner: task.Owner, Title: "还没做完", State: criterionPending, Version: 1}}
	return task
}

// TestRelayCardChoicesAnswerByCode 覆盖 DI-8。
func TestRelayCardChoicesAnswerByCode(t *testing.T) {
	ctx := context.Background()
	const owner = "userA"
	families := []struct {
		family, prefix, code string
		freeText             bool
	}{
		{"approval", "ap_", "approval.approve", false},
		{"force_end", "av_retro_", "force_end.force", false},
		{"criterion_drop", "av_drop_", "criterion_drop.drop", false},
		{"intake", "av_intake_", "intake.decline", false},
		{"intake_reopen", "av_reopen_", "intake_reopen.reopen", false},
		{"criteria_change", "cc_", "criteria_change.agree", true},
	}
	for _, tc := range families {
		card := AgentDecision{ID: tc.prefix + "di_table", Owner: owner, Question: "q", Options: relayChoiceLabels(tc.family)}
		set, ok := relayChoiceFamily(card)
		if !ok || len(set.Choices) != 2 {
			t.Fatalf("%s：生产选项要能被码表认出：%v", tc.family, card.Options)
		}
		stored, err := normalizeRelayChoice(card, tc.code)
		if err != nil || stored != relayChoiceLabel(tc.code) {
			t.Fatalf("%s：回码要归一成库里原文，拿到 %q/%v", tc.family, stored, err)
		}
		if again, err := normalizeRelayChoice(card, stored); err != nil || again != stored {
			t.Fatalf("%s：回原文要原样通过，拿到 %q/%v", tc.family, again, err)
		}
		card.Status, card.Answer = decisionAnswered, stored
		if code, ok := relayChoiceOf(card); !ok || code != tc.code {
			t.Fatalf("%s：已答复的卡要认出码 %s，拿到 %q/%v", tc.family, tc.code, code, ok)
		}
		if _, err := normalizeRelayChoice(card, "我自己写的一句话"); (err != nil) != !tc.freeText {
			t.Fatalf("%s：自由文字（freeText=%v）的接受口径不对：%v", tc.family, tc.freeText, err)
		}
	}
	legacy := AgentDecision{ID: "av_retro_legacy", Owner: owner, Status: decisionAnswered, Answer: "不复盘直接结束",
		Options: []string{"先不结束", "不复盘直接结束"}}
	if code, ok := relayChoiceOf(legacy); !ok || code != "force_end.force" {
		t.Fatalf("旧卡别名要归到 force_end.force，拿到 %q/%v", code, ok)
	}
	app := newTestApp()
	r := decisionChoiceRouter(app, owner)
	set, _ := relayChoiceSetByFamily("force_end")
	task := decisionChoiceTask(t, app, "tk_di_choices")
	forceCardID := forceEndDecisionID(task)
	mustCreateChoiceCard(t, app, AgentDecision{ID: forceCardID, Owner: owner, TaskID: task.ID, Question: "End this session now?", Options: relayChoiceLabels("force_end")})
	mustAnswerOK(t, r, forceCardID, "force_end.force")
	answered, found, err := app.decisions.GetDecision(ctx, owner, forceCardID)
	if err != nil || !found || answered.Status != decisionAnswered || answered.Answer != "强制结束" {
		t.Fatalf("回码后卡没落定 / 没存原文：%+v %v", answered, err)
	}
	view := app.decisionViewOf(answered)
	if view.AnswerCode != "force_end.force" || !slices.Equal(view.OptionCodes, relayChoiceCodes(set)) {
		t.Fatalf("视图码不对：answerCode=%q optionCodes=%v", view.AnswerCode, view.OptionCodes)
	}
	if gate, err := app.taskEndGate(ctx, task, false); err != nil || !gate.CanEnd() {
		t.Fatalf("强制结束该放行：%+v %v", forceGateCodes(gate), err)
	}
	freeCardID := forceEndDecisionID(task) + "_free"
	mustCreateChoiceCard(t, app, AgentDecision{ID: freeCardID, Owner: owner, TaskID: task.ID, Question: "End?", Options: relayChoiceLabels("force_end")})
	if w := postDecisionChoice(t, r, freeCardID, "我自己写的一句话"); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), errDecisionChoiceInvalid) {
		t.Fatalf("自由文字要 400 %s：%d %s", errDecisionChoiceInvalid, w.Code, w.Body.String())
	}
	if still, _, _ := app.decisions.GetDecision(ctx, owner, freeCardID); still.Status != decisionPending {
		t.Fatalf("自由文字被拒后卡不该出队，状态 %q", still.Status)
	}
	oldCardID := forceEndDecisionID(task) + "_old"
	mustCreateChoiceCard(t, app, AgentDecision{ID: oldCardID, Owner: owner, TaskID: task.ID, Question: "End?", Options: relayChoiceLabels("force_end")})
	mustAnswerOK(t, r, oldCardID, "强制结束")
	if got, _, _ := app.decisions.GetDecision(ctx, owner, oldCardID); got.Status != decisionAnswered || got.Answer != "强制结束" {
		t.Fatalf("回旧原文后卡没落定：%+v", got)
	}
	dropTask := decisionChoiceTask(t, app, "tk_di_drop")
	dropID := criterionDropDecisionID(dropTask, "c1", 1, 1)
	mustCreateChoiceCard(t, app, AgentDecision{ID: dropID, Owner: owner, TaskID: dropTask.ID, Question: "Drop?", Options: relayChoiceLabels("criterion_drop")})
	mustAnswerOK(t, r, dropID, "criterion_drop.drop")
	if got := app.dossier.(*memActionDossierStore).ov().criteria[dropTask.ID][0].State; got != criterionDropped {
		t.Fatalf("回码后条件状态要是 %q，拿到 %q", criterionDropped, got)
	}
	apID := approvalDecisionID(owner, "sess-di", "choices")
	ap := actionApproval{DecisionID: apID, Owner: owner, TaskID: task.ID, Kind: approvalRaiseLimit, CreatedAt: time.Now().UTC()}
	ap.Payload.To = 7
	if err := app.actionGrants.putApproval(ctx, ap); err != nil {
		t.Fatal(err)
	}
	mustCreateChoiceCard(t, app, AgentDecision{ID: apID, Owner: owner, TaskID: task.ID, Question: "Raise?", Options: relayChoiceLabels("approval")})
	mustAnswerOK(t, r, apID, "approval.approve")
	if settled, ok := app.approvalOf(apID); !ok || settled.Outcome == nil || settled.Outcome.Status == "declined" {
		t.Fatalf("回码要按同意执行，结局：%+v", settled.Outcome)
	}
	enBody := decisionNoticeText(agenttext.EN, answered, "Your pending decision", false).Body
	if !strings.Contains(enBody, agenttext.T(agenttext.EN, "choice.force_end.force", nil)) || hasHan(enBody) {
		t.Fatalf("en 答复正文要写英文选项名、不含汉字：%q", enBody)
	}
	if got := noticeSummaryOf("[Kite · reply from the user] the user answered: Approve"); got != "the user answered: Approve" {
		t.Fatalf("[Kite…] 开头没剥掉：%q", got)
	}
	if got := noticeSummaryOf("【云鸢】用户同意了"); got != "用户同意了" {
		t.Fatalf("【…】开头没剥掉：%q", got)
	}
}

func TestEditionRuntimeTextFollowsOverlay(t *testing.T) {
	raw, err := os.ReadFile("../../scripts/guards/oss-tidy.json")
	if err != nil {
		t.Fatal(err)
	}
	var guard struct {
		Rules map[string]string `json:"rules"`
	}
	if err := json.Unmarshal(raw, &guard); err != nil {
		t.Fatal(err)
	}
	ecoName := regexp.MustCompile(guard.Rules["eco-name"])
	overlay, err := sessiontools.NewTextOverlay(map[string]string{
		"eco.rt.install.linked":            "机器已接入你的灵澜账号",
		"eco.rt.tunnel.brand_zh":           "云鸢 Kite · 灵澜",
		"eco.rt.tunnel.brand_en":           "Kite by Lumenlan",
		"eco.rt.decision.acceptance_asker": "Flicker",
		"eco.rt.daemon.app_mcp_invalid":    "Lumenlan: invalid connection credentials or endpoint",
	})
	if err != nil {
		t.Fatal(err)
	}
	newHandler := func() (*App, http.Handler) {
		app := NewAppWithDeps(&Config{DevAllowNoWebAuth: true, TunnelDomain: "debug.invalid"}, zap.NewNop(), AppDeps{Plugins: []ext.RelayPlugin{}})
		app.acceptancePlans.entries = map[string]acceptancePlanEntry{
			"reader": {
				until: time.Now().Add(time.Hour),
				items: []ext.AcceptancePlanConfirmation{{ConfirmationID: "p1"}},
			},
		}
		router := gin.New()
		app.RegisterRoutes(router)
		seedInstallRelease(t, app, "", false, false, 1)
		return app, app.tunnelEdge.Wrap(router)
	}
	cloudApp, cloud := newHandler()
	hostRuntime{a: cloudApp}.InstallTextOverlay(overlay)
	_, solo := newHandler()
	read := func(h http.Handler, target string, status int) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Accept", "text/html")
		req.Header.Set("X-Kite-User", "reader")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s: got HTTP %d, want %d", target, w.Code, status)
		}
		return w.Body.String()
	}
	for _, tc := range []struct {
		target string
		status int
		solo   []string
		cloud  []string
	}{
		{"/install", http.StatusOK, []string{"机器已接入你的账号"}, []string{"机器已接入你的灵澜账号"}},
		{"https://kite-debug-abc.debug.invalid/", http.StatusForbidden,
			[]string{">云鸢 Kite</span>", ">Kite</span>"}, []string{"云鸢 Kite · 灵澜", "Kite by Lumenlan"}},
		{"/v1/decisions?kind=acceptance_plan", http.StatusOK,
			[]string{`"name":"Acceptance app"`}, []string{`"name":"Flicker"`}},
	} {
		cloudBody, soloBody := read(cloud, tc.target, tc.status), read(solo, tc.target, tc.status)
		for i, want := range tc.cloud {
			if !strings.Contains(cloudBody, want) || !strings.Contains(soloBody, tc.solo[i]) {
				t.Errorf("%s: missing cloud text %q or solo text %q", tc.target, want, tc.solo[i])
			}
		}
		if match := ecoName.FindString(soloBody); match != "" {
			t.Errorf("%s: solo response contains %q", tc.target, match)
		}
	}
	const appMCPInvalid = "eco.rt.daemon.app_mcp_invalid"
	if solo := (sessiontools.TextOverlay{}).Unit(appMCPInvalid, nil); overlay.Unit(appMCPInvalid, nil) != "Lumenlan: invalid connection credentials or endpoint" ||
		solo != "Ecosystem apps: invalid connection credentials or endpoint" || ecoName.MatchString(solo) {
		t.Errorf("daemon app connection hint does not follow the overlay: %q", solo)
	}
}

type decisionFixtureProjects struct {
	ext.DisconnectedProjects
	calls         int
	confirmations string // 创作服务回来的确认单原文
	createdAt     time.Time
}

func (f *decisionFixtureProjects) CreationConfirmationsEnabled() bool { return f.confirmations != "" }

func (f *decisionFixtureProjects) CreationConfirmations(context.Context, string, string) (items []ext.CreationConfirmation, err error) {
	err = json.Unmarshal([]byte(f.confirmations), &items)
	for i := range items {
		items[i].CreatedAt = f.createdAt
	}
	return items, err
}

func (f *decisionFixtureProjects) AnswerAcceptancePlan(context.Context, string, string, ext.AcceptancePlanAnswer) error {
	f.calls++
	return nil
}

// 确认卡带得出画多大、按什么比例：网页收件箱与智能体的待决列表读的是同一份，没给就不带这个字段。
func TestCreationConfirmationCanvas(t *testing.T) {
	for name, canvas := range map[string]string{
		"paper":  `{"id":"a4","kind":"paper","label":{"zh":"A4 竖版","en":"A4 portrait"},"unit":"mm","mm":{"width":210,"height":297},"width":2480,"height":3508}`,
		"custom": `{"id":"custom","kind":"custom","label":{"zh":"自定义","en":"Custom"},"unit":"mm","mm":{"width":100.5,"height":50.25},"width":1187,"height":594}`,
		"none":   ``,
		"ratio":  ``,
	} {
		item, want, wantRatio := `{"ref":"r","points":2,"funding":{"renewable":2,"permanent":0,"shortfall":0}`, any(nil), any(nil)
		if canvas != "" {
			item += `,"canvas":` + canvas
			if err := json.Unmarshal([]byte(canvas), &want); err != nil {
				t.Fatal(err)
			}
		}
		if name == "ratio" {
			item = `{"ref":"r","funding":{"renewable":120,"permanent":0,"shortfall":0},"ratio":{"id":"3:4","label":{"zh":"竖版 3:4","en":"Portrait 3:4"}},"subject":"quote","tool":"image","count":2,"points":120`
			wantRatio = map[string]any{"id": "3:4", "label": map[string]any{"zh": "竖版 3:4", "en": "Portrait 3:4"}}
		}
		app := NewAppWithDeps(&Config{DevAllowNoWebAuth: true}, zap.NewNop(), AppDeps{Plugins: []ext.RelayPlugin{}})
		createdAt, wantCreatedAt := time.Time{}, "0001-01-01T00:00:00Z"
		if name == "ratio" {
			createdAt, wantCreatedAt = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC), "2026-03-04T05:06:07Z"
		}
		app.projectDocuments = &decisionFixtureProjects{confirmations: "[" + item + "}]", createdAt: createdAt}
		router := gin.New()
		app.RegisterRoutes(router)
		req := httptest.NewRequest(http.MethodGet, "/v1/decisions?kind=create_confirm", nil)
		req.Header.Set("X-Kite-User", "reader")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		var inbox struct{ Decisions []map[string]any }
		if err := json.Unmarshal(w.Body.Bytes(), &inbox); err != nil {
			t.Fatal(err)
		}
		res, err := app.agentLoopTool(context.Background(), agentCredential{ID: "cred", Owner: "reader"}, sessiontools.ListDecisions, json.RawMessage(`{"kind":"create_confirm"}`))
		if err != nil {
			t.Fatal(err)
		}
		for entry, list := range map[string][]map[string]any{"inbox": inbox.Decisions, "agent": res.(map[string]any)["decisions"].([]map[string]any)} {
			if len(list) != 1 {
				t.Fatalf("%s %s: %v; HTTP %d %s", name, entry, list, w.Code, w.Body.String())
			}
			card := list[0]["createConfirm"].(map[string]any)
			if _, leaked := card["createdAt"]; leaked || list[0]["createdAt"] != wantCreatedAt {
				t.Errorf("%s %s createdAt = %v, in card: %v", name, entry, list[0]["createdAt"], leaked)
			}
			if got, ok := card["canvas"]; ok != (canvas != "") || !reflect.DeepEqual(got, want) {
				t.Errorf("%s %s canvas = %v", name, entry, got)
			}
			if got, ok := card["ratio"]; ok != (wantRatio != nil) || !reflect.DeepEqual(got, wantRatio) {
				t.Errorf("%s %s ratio = %v", name, entry, got)
			}
		}
	}
}

// decisionAppPolicy lets a delegated phone answer ordinary decision cards.
type decisionAppPolicy struct{ ext.DelegatedRequestPolicy }

func (decisionAppPolicy) AppDecisionIdentity(Identity, string) bool { return true }

func decisionCardRouter(a *App, id Identity) http.Handler {
	r := gin.New()
	set := func(c *gin.Context) {
		c.Set("identity", id)
		c.Set("actor", id.Actor)
		if id.Kind == credentialDelegated {
			c.Set("authMode", "delegated")
		}
	}
	r.POST("/v1/decisions/:id/answer", set, a.postDecisionAnswer)
	r.POST("/v1/decisions/:id/dismiss", set, a.postDecisionDismiss)
	return r
}

// handoffAuth：按票给身份。phone 是手机应用里的本人，phone-other 是另一个账号，other-product 是别的产品的委托票。
type handoffAuth struct{ stubWebAuthn }

func (handoffAuth) VerifyIdentity(_ context.Context, token string) (Identity, error) {
	id := Identity{Actor: adminFixtureOwner, Kind: ext.CredentialDelegated, SessionKey: token,
		Scopes: []string{scopeFleetRead, scopeApprovalsRead, scopeApprovalsWrite}}
	switch token {
	case "web":
		return Identity{Actor: adminFixtureOwner, Kind: credentialWeb}, nil
	case "phone-writer":
		id.Scopes = []string{scopeApprovalsWrite}
		return id, nil
	case "phone", "other-product":
		return id, nil
	case "phone-other":
		id.Actor = "user-other"
		return id, nil
	}
	return Identity{}, ErrWebTokenInvalid
}

type handoffPolicy struct{ managementDelegatedPolicy }

func (handoffPolicy) AppDecisionIdentity(id Identity, scope string) bool {
	return strings.HasPrefix(id.SessionKey, "phone") && slices.Contains(id.Scopes, scope)
}

type handoffQuotes struct {
	ext.RelayPlugin
	absentHooks
	reads *int
}

func (p handoffQuotes) RelayDecisions() ext.RelayDecisions { return p }
func (p handoffQuotes) DecisionRoute(id string) string {
	if strings.HasPrefix(id, "pmq_") {
		return decisionKindMediaQuote
	}
	return p.absentHooks.DecisionRoute(id)
}
func (p handoffQuotes) ListMediaQuotes(context.Context, string, string) ([]ext.DecisionProjection, error) {
	*p.reads++
	return nil, nil
}

type handoffPlans struct{ ext.DisconnectedProjects }

func (handoffPlans) AcceptancePlans(_ context.Context, owner, _ string) ([]ext.AcceptancePlanConfirmation, error) {
	if owner != adminFixtureOwner {
		return nil, nil
	}
	return []ext.AcceptancePlanConfirmation{{
		ConfirmationID: "pc_1", ProjectName: "机密项目名", Digest: "digest-secret", CardVersion: 1,
		ExpiresAt: time.Date(2099, 1, 2, 3, 4, 5, 0, time.UTC),
		Items:     []ext.AcceptancePlanItem{{ID: "C1", Statement: "机密方案正文"}},
	}}, nil
}

// 只能去网页办的卡：手机应用里的本人声明认得时列得到，只带约定字段，且仍不能在那里答。
func TestPhoneAppListsWebOnlyCards(t *testing.T) {
	f := newAdminRelayFixture(t)
	useTestWebAuthn(f.a, handoffAuth{})
	f.a.delegatedPolicy = handoffPolicy{}
	reads := 0
	f.a.plugins = append(f.a.plugins, handoffQuotes{reads: &reads})
	f.a.mediaQuotesConfigured = true
	f.a.projectDocuments = handoffPlans{}
	f.a.agentKeys = newAgentKeyService(newMemAgentKeyRepo(), &agentKeyStub{state: agentKeyState("rb_keyname", 1, true)})

	if err := f.a.sessions.Start(wire.SessionStarted{SessionID: "s-handoff", MachineID: adminFixtureMachine, Agent: "claude", Vendor: "claude-code", StartedBy: adminFixtureOwner, TUI: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.a.sessions.SetTitle("s-handoff", "整理服务器"); err != nil {
		t.Fatal(err)
	}
	cred := f.credential()
	cred.ID, cred.Source, cred.Scopes = "session:s-handoff", "session", []string{"sessions.write"}
	out, err := f.request(cred, "handoff-run")
	if err != nil {
		t.Fatal(err)
	}
	runID := out["runId"].(string)
	f.expectDown(wire.TypeAdminRunPrepare)
	f.a.handleDaemonFrame(adminFixtureMachine, mustFrame(t, wire.TypeAdminRunPrepared, wire.AdminRunPrepared{
		RunID: runID, Display: wire.AdminRunDisplay{Summary: map[string]string{"zh": "清掉 ¥98,765 的账单", "en": "Clear ¥98,765"}, Command: "wipe-secret-command", Full: "wipe-secret-command --all"},
		Fingerprint: strings.Repeat("e", 64), TimeoutSeconds: 30,
	}))
	ids := map[string]string{"acceptance_plan": "apc_pc_1", "access": "am_" + runID}
	// 实时推送接线同生产安装；三条连接：手机应用本人、网页本人、别的账号。
	f.a.agentKeys.decisionChanged = f.a.publishAgentKeyDecision
	phoneConn, webConn, otherConn := fakeWebConn(adminFixtureOwner, false), fakeWebConn(adminFixtureOwner, false), fakeWebConn("user-other", false)
	phoneConn.decisionApp, webConn.userWeb, otherConn.decisionApp = true, true, true
	for _, c := range []*wsConn{phoneConn, webConn, otherConn} {
		c.decisionKinds = true
		f.a.hub.addWeb(c)
	}
	pushed := func(c *wsConn) (cards map[string]map[string]any, raw string) {
		t.Helper()
		cards = map[string]map[string]any{}
		for _, fr := range collectDaemonFrames(c) {
			if fr.Type != wire.TypeDecisionUpdated {
				continue
			}
			var card map[string]any
			if err := json.Unmarshal(fr.Payload, &card); err != nil {
				t.Fatal(err)
			}
			cards[card["id"].(string)] = card
			raw += string(fr.Payload)
		}
		return cards, raw
	}
	for kind, in := range map[string]agentKeyRequest{"agent_key.fill": {Agent: "deepseek", Intent: "replace"}, "agent_key.stop": {Agent: "deepseek"}} {
		tool := "request"
		if kind == "agent_key.stop" {
			tool = "stop"
		}
		reply, err := f.a.agentKeys.RequestDecision(context.Background(), adminFixtureOwner, "caller", tool, in)
		if err != nil || reply.DecisionID == "" {
			t.Fatalf("%s: %+v %v", kind, reply, err)
		}
		ids[kind] = reply.DecisionID
	}

	list := func(token, query string) (map[string]map[string]any, map[string]any, string) {
		t.Helper()
		w := f.web(http.MethodGet, "/v1/decisions?"+query, token, "")
		var body map[string]any
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatalf("%s %s: %d %s", token, query, w.Code, w.Body.String())
		}
		cards := map[string]map[string]any{}
		for _, raw := range body["decisions"].([]any) {
			card := raw.(map[string]any)
			cards[card["id"].(string)] = card
		}
		return cards, body, w.Body.String()
	}
	cards, body, raw := list("phone", "kind=all&status=all&caps=other,web_handoff")
	if len(cards) != 4 || body["unavailableSources"] != nil || !reflect.DeepEqual(body["accessPending"], map[string]any{"total": 1.0, "complete": true}) {
		t.Errorf("phone list: %s", raw)
	}
	want := map[string]map[string]any{
		"acceptance_plan": {"question": "有一份验收方案等你确认", "createdAt": "0001-01-01T00:00:00Z", "expiresAt": "2099-01-02T03:04:05Z", "asker": map[string]any{"kind": "agent", "name": "Acceptance app"}, "webEntry": false},
		"agent_key.fill":  {"question": "智能体请你填写一个密钥", "asker": map[string]any{"kind": "agent", "name": ""}},
		"agent_key.stop":  {"question": "智能体请你停用一个密钥", "asker": map[string]any{"kind": "agent", "name": ""}},
		"access":          {"question": "有一项管理员操作等你确认", "sessionId": "s-handoff", "sessionTitle": "整理服务器", "asker": map[string]any{"kind": "agent", "name": "Fixture"}},
	}
	for kind, fields := range want {
		card := cards[ids[kind]]
		fields["id"], fields["kind"], fields["status"], fields["handoff"] = ids[kind], kind, "pending", "web"
		// 这几类卡的时刻由服务端当场生成：只要求带着。
		for _, key := range []string{"createdAt", "expiresAt"} {
			if _, fixed := fields[key]; !fixed {
				if _, err := time.Parse(time.RFC3339Nano, fmt.Sprint(card[key])); err != nil {
					t.Errorf("%s %s: %v", kind, key, card[key])
				}
				fields[key] = card[key]
			}
		}
		if !reflect.DeepEqual(card, fields) {
			t.Errorf("%s card = %v, want %v", kind, card, fields)
		}
		if single, _, _ := list("phone", "kind="+kind+"&caps=web_handoff"); len(single) != 1 || single[ids[kind]] == nil {
			t.Errorf("kind=%s: %v", kind, single)
		}
	}
	for _, secret := range []string{"98,765", "wipe-secret-command", "机密项目名", "机密方案正文", "digest-secret", "rb_keyname", "deepseek"} {
		if strings.Contains(raw, secret) {
			t.Errorf("phone list leaks %q: %s", secret, raw)
		}
	}
	phonePush, phoneRaw := pushed(phoneConn)
	webPush, _ := pushed(webConn)
	for _, kind := range []string{"agent_key.fill", "agent_key.stop"} {
		id := ids[kind]
		if !reflect.DeepEqual(phonePush[id], want[kind]) {
			t.Errorf("phone push %s = %v, want %v", kind, phonePush[id], want[kind])
		}
		if full, _ := webPush[id]["agentKey"].(map[string]any); full["agent"] != "deepseek" || full["status"] != "pending" {
			t.Errorf("web push %s = %v", kind, webPush[id])
		}
	}
	if quotes, _, _ := list("phone", "kind=media_quote&caps=web_handoff"); len(quotes) != 0 || reads != 0 {
		t.Errorf("phone media quotes: %v, reads %d", quotes, reads)
	}
	list("web", "kind=media_quote&caps=web_handoff")
	if reads != 1 {
		t.Errorf("web media quote reads = %d", reads)
	}

	// 不带 caps、别的账号、别的产品：一张也没有。
	for _, tc := range [][2]string{{"phone", ""}, {"phone-other", "&caps=web_handoff"}, {"other-product", "&caps=web_handoff"}} {
		if got, _, raw := list(tc[0], "kind=all"+tc[1]); len(got) != 0 {
			t.Errorf("%v: %s", tc, raw)
		}
	}
	// 网页本人带不带 caps 一样。
	full, _, plain := list("web", "kind=all")
	if card := full[ids["acceptance_plan"]]; card["webEntry"] != false {
		t.Errorf("web acceptance plan card = %v", card)
	}
	if _, _, with := list("web", "kind=all&caps=web_handoff"); with != plain || !strings.Contains(plain, "wipe-secret-command") {
		t.Errorf("web list changed with caps:\n%s\n%s", plain, with)
	}
	// 远程凭据进不了这个入口；即便带着凭据身份走到这里也不多列。
	if w := f.web(http.MethodGet, "/v1/decisions?kind=all&caps=web_handoff", "remote-credential", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("remote credential: %d %s", w.Code, w.Body.String())
	}
	agent := gin.New()
	agent.GET("/v1/decisions", func(c *gin.Context) { c.Set("agentCredential", true) }, f.a.webAuth(), f.a.getDecisions)
	req := httptest.NewRequest(http.MethodGet, "/v1/decisions?kind=all&caps=web_handoff", nil)
	req.Header.Set("Authorization", "Bearer phone")
	w := httptest.NewRecorder()
	agent.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"decisions":[]`) {
		t.Errorf("agent context: %d %s", w.Code, w.Body.String())
	}

	// 列得到不等于能答：答复入口仍回原来的拒绝码。
	for _, tc := range []struct {
		id, op string
		status int
		code   string
	}{
		{ids["acceptance_plan"], "answer", 403, "answer_in_app"},
		{ids["acceptance_plan"], "dismiss", 409, "decision_kind_mismatch"},
		{ids["agent_key.fill"], "answer", 409, "decision_kind_mismatch"},
		{ids["agent_key.stop"], "answer", 409, "decision_kind_mismatch"},
		{ids["access"], "answer", 409, "decision_kind_mismatch"},
		{ids["access"], "dismiss", 409, "decision_kind_mismatch"},
		// 报价的答复由云版处理；核心这份没装它，照旧回找不到。
		{"pmq_mq_1", "answer", 404, "not_found"},
		{"pmq_mq_1", "dismiss", 409, "decision_kind_mismatch"},
	} {
		w := f.web(http.MethodPost, "/v1/decisions/"+tc.id+"/"+tc.op, "phone", `{"answer":"confirm"}`)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), `"error":"`+tc.code+`"`) {
			t.Errorf("%s %s: %d %s", tc.op, tc.id, w.Code, w.Body.String())
		}
	}

	// 应用收掉密钥卡只要待决写权限，成功后直接回收掉的那张。
	if w := f.web(http.MethodPost, "/v1/decisions/"+ids["agent_key.stop"]+"/dismiss", "phone-writer", `{}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), ids["agent_key.stop"]) {
		t.Errorf("phone dismiss: %d %s", w.Code, w.Body.String())
	}
	pushed(phoneConn)
	pushed(webConn)

	// 发布 / 验收环境确认卡：手机应用只拿约定字段、结清的不列，其它委托票看不到；网页本人仍是完整卡。
	now := time.Now().UnixMilli()
	for _, id := range []string{"fr_waiting", "fr_done"} {
		card, err := newFlowCard(id, adminFixtureOwner, "发布机密版本 v9.8.7？", wire.FlowRunCard{
			Action:       wire.FlowCardRun,
			RunID:        "run_secret",
			VersionLabel: "v9.8.7",
			Cap:          wire.FlowCap{Total: wire.Money{AmountMinor: 7654321, Currency: "CNY"}},
			Steps:        []wire.FlowCardStep{{StepID: "one", Label: wire.LocalText{ZH: "机密步骤"}}},
		}, now, now+time.Hour.Milliseconds())
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.a.decisions.CreateDecision(t.Context(), card); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := f.a.decisions.ResolveDecision(t.Context(), adminFixtureOwner, "fr_done", decisionAnswered, "reject", adminFixtureOwner, "web", time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"kind=all&caps=web_handoff", "kind=all&status=all&caps=web_handoff", "kind=flow_run&status=all&caps=web_handoff"} {
		got, _, raw := list("phone", query)
		card := got["fr_waiting"]
		want := map[string]any{"id": "fr_waiting", "kind": "flow_run", "status": "pending", "handoff": "web",
			"question": "有一次发布或验收环境在等你确认", "asker": map[string]any{"kind": "session", "name": ""},
			"createdAt": card["createdAt"], "expiresAt": card["expiresAt"]}
		if card["createdAt"] == nil || card["expiresAt"] == nil || !reflect.DeepEqual(card, want) || got["fr_done"] != nil {
			t.Errorf("phone flow card (%s): %s", query, raw)
		}
		for _, secret := range []string{"v9.8.7", "7654321", "机密步骤", "run_secret"} {
			if strings.Contains(raw, secret) {
				t.Errorf("phone list leaks %q: %s", secret, raw)
			}
		}
	}
	for _, query := range []string{"kind=all&status=all", "kind=flow_run&status=all"} {
		if got, _, raw := list("phone", query); got["fr_waiting"] != nil || got["fr_done"] != nil {
			t.Errorf("phone without caps (%s): %s", query, raw)
		}
	}
	for _, query := range []string{"kind=all&status=all&caps=web_handoff", "kind=flow_run&status=all"} {
		if got, _, raw := list("other-product", query); got["fr_waiting"] != nil || got["fr_done"] != nil {
			t.Errorf("another delegated ticket (%s): %s", query, raw)
		}
	}
	for _, token := range []string{"phone", "other-product"} {
		if w := f.web(http.MethodGet, "/v1/decisions/fr_waiting", token, ""); w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "v9.8.7") {
			t.Errorf("%s single card: %d %s", token, w.Code, w.Body.String())
		}
	}
	if got, _, raw := list("web", "kind=flow_run&status=all&caps=web_handoff"); len(got) != 2 || got["fr_waiting"]["handoff"] != nil || !strings.Contains(raw, "v9.8.7") {
		t.Errorf("web flow cards: %s", raw)
	}
	// 实时推送同一口径：完整卡只到本人网页的连接。
	web, phone, other := fakeWebConn(adminFixtureOwner, false), fakeWebConn(adminFixtureOwner, false), fakeWebConn(adminFixtureOwner, false)
	web.userWeb, phone.delegated, phone.decisionApp, other.delegated = true, true, true, true
	for _, conn := range []*wsConn{web, phone, other} {
		f.a.hub.addWeb(conn)
	}
	f.a.announceFlowCards(t.Context(), adminFixtureOwner, []string{"fr_waiting"})
	updates := func(c *wsConn) (n int) {
		for _, frame := range collectDaemonFrames(c) {
			if frame.Type == wire.TypeDecisionUpdated {
				n++
			}
		}
		return n
	}
	if w, p, o := updates(web), updates(phone), updates(other); w != 1 || p != 0 || o != 0 {
		t.Errorf("flow card pushes: web %d, phone %d, other ticket %d", w, p, o)
	}
	// 网页本人结掉一张：两边都收到同一编号的新状态，手机那份仍不带卡片内容。
	if w := f.web(http.MethodPost, "/v1/decisions/"+ids["agent_key.fill"]+"/dismiss", "web", `{}`); w.Code != http.StatusOK {
		t.Fatalf("web dismiss: %d %s", w.Code, w.Body.String())
	}
	phonePush, settledRaw := pushed(phoneConn)
	webPush, _ = pushed(webConn)
	settled := phonePush[ids["agent_key.fill"]]
	if settled["status"] != "answered" || settled["kind"] != "agent_key.fill" || settled["agentKey"] != nil {
		t.Errorf("phone settled push = %v", settled)
	}
	if full, _ := webPush[ids["agent_key.fill"]]["agentKey"].(map[string]any); full["status"] != "declined" {
		t.Errorf("web settled push = %v", webPush[ids["agent_key.fill"]])
	}
	for _, secret := range []string{"agentKey", "rb_keyname", "deepseek"} {
		if strings.Contains(phoneRaw+settledRaw, secret) {
			t.Errorf("phone push leaks %q: %s%s", secret, phoneRaw, settledRaw)
		}
	}
	if other, raw := pushed(otherConn); len(other) != 0 {
		t.Errorf("other account push: %s", raw)
	}
}
