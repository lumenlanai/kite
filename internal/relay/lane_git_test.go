package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

type laneGitFake struct {
	mu        sync.Mutex
	sha       string
	etag      string
	commitMsg string
	ciState   string // in_progress | completed
	ciConcl   string // failure | success
	rateLimit bool
	refCalls  int
	ciCalls   int
}

func newLaneGitFakeServer(t *testing.T, f *laneGitFake) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.URL.Path == "/repos/acme/repo/git/ref/heads/main":
			f.refCalls++
			if f.rateLimit {
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.Header().Set("X-RateLimit-Reset", "4102444800") // 2100；足够表明在退避
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if f.etag != "" && r.Header.Get("If-None-Match") == f.etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			f.etag = `"ref-1"`
			w.Header().Set("ETag", f.etag)
			_ = json.NewEncoder(w).Encode(map[string]any{"object": map[string]any{"sha": f.sha}})
		case r.URL.Path == "/repos/acme/repo/commits/"+f.sha:
			_ = json.NewEncoder(w).Encode(map[string]any{"commit": map[string]any{"message": f.commitMsg, "committer": map[string]any{"date": time.Now().UTC()}}})
		case r.URL.Path == "/repos/acme/repo/pulls":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"number": 7, "state": "open", "draft": false, "merged_at": nil, "html_url": "https://github.com/acme/repo/pull/7"}})
		case r.URL.Path == "/repos/acme/repo/actions/runs":
			f.ciCalls++
			_, _ = fmt.Fprint(w, `{"total_count":1,"workflow_runs":[{"id":1,"workflow_id":1,"run_number":1,"run_attempt":1}]}`)
		case r.URL.Path == "/repos/acme/repo/actions/runs/1/jobs":
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 1, "jobs": []map[string]any{{"name": "ci/test", "status": f.ciState, "conclusion": f.ciConcl, "html_url": "https://github.com/acme/repo/runs/1"}}})
		case len(r.URL.Path) > len("/repos/acme/repo/compare/") && r.URL.Path[:len("/repos/acme/repo/compare/")] == "/repos/acme/repo/compare/":
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "behind"})
		default:
			http.NotFound(w, r)
		}
	}))
}

func seedLaneGitCoordinator(t *testing.T, a *App, taskID, repo, branch string) ActionLane {
	t.Helper()
	a.accountReadableRepos = func(_ context.Context, owner string) (map[string]bool, error) {
		return map[string]bool{repo: owner == "userA"}, nil
	}
	ctx := context.Background()
	lane := ActionLane{
		Owner: "userA", TaskID: taskID, LaneKey: "J", Title: "J 设计", RoleUpdate: ptrStr("coordinator"),
		SessionID: "sMember", Status: laneStatusRunning, UpdatedAt: time.Now(),
		Contract: &LaneContract{Git: &LaneGit{Repo: repo, Branch: branch}},
	}
	got, err := a.dossier.UpsertLane(ctx, lane)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.laneGit.Upsert(ctx, laneGitRow{Owner: "userA", TaskID: taskID, LaneKey: got.LaneKey, Repo: repo, Branch: branch, CIState: laneGitCIStateNone, InBatch: laneGitInBatchUnknown, Rev: 1}); err != nil {
		t.Fatal(err)
	}
	return got
}

func laneEvents(t *testing.T, a *App) []AgentEvent {
	t.Helper()
	rows, err := a.agentEvents.ListAgentEvents(context.Background(), "userA", 0, 200)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]AgentEvent, 0, len(rows))
	for _, ev := range rows {
		if ev.Kind == sessiontools.EventLanePushed || ev.Kind == sessiontools.EventLaneCI {
			out = append(out, ev)
		}
	}
	return out
}

func TestLaneGitPollEmitsPushedThenCI(t *testing.T) {
	a := newTestApp()
	taskID := seedCodenameTask(t, a, "批次一")
	lane := seedLaneGitCoordinator(t, a, taskID, "acme/repo", "main")
	f := &laneGitFake{sha: "1111111111111111111111111111111111111111", commitMsg: "feat: x\n\nKite-Revert-Check: C1", ciState: "in_progress"}
	srv := newLaneGitFakeServer(t, f)
	defer srv.Close()
	a.laneGitHTTP = newLaneGitHTTPClient(srv.URL)

	ctx := context.Background()
	bot, err := a.bots.create(ctx, botRow{Owner: "userA", BotView: wire.BotView{
		BotID: groupIDWithPrefix("bot_"), Name: "CI automation", MachineID: "m-ci-offline", Agent: "claude", State: "enabled",
		Triggers: []wire.BotTrigger{{Kind: "event", Event: "ci_failed", TaskID: taskID}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.pollLaneGitRound(ctx); err != nil {
		t.Fatal(err)
	}
	if got := laneEvents(t, a); len(got) != 1 || got[0].Kind != sessiontools.EventLanePushed {
		t.Fatalf("第一轮应只有 lane.pushed，得到 %d 条", len(got))
	}
	row, ok, err := a.laneGit.Get(ctx, taskID, lane.LaneKey)
	if err != nil || !ok {
		t.Fatalf("观测行不存在: %v", err)
	}
	if row.HeadSHA != f.sha || row.PRState != laneGitPRStateOpen || !row.RevertCheck || row.InBatch != laneGitInBatchNA {
		t.Fatalf("观测字段不符: %+v", row)
	}

	f.mu.Lock()
	f.ciState, f.ciConcl = "completed", "failure"
	f.mu.Unlock()
	if err := a.pollLaneGitRound(ctx); err != nil {
		t.Fatal(err)
	}
	got := laneEvents(t, a)
	if len(got) != 2 || got[1].Kind != sessiontools.EventLaneCI {
		t.Fatalf("第二轮应有 lane.ci，得到 %d 条", len(got))
	}
	var detail map[string]any
	if json.Unmarshal(got[1].Payload, &detail) != nil || detail["conclusion"] != laneGitCIStateFailure {
		t.Fatalf("lane.ci detail 不符: %s", got[1].Payload)
	}
	failed, _ := detail["failed"].([]any)
	if len(failed) != 1 || failed[0] != "ci/test" {
		t.Fatalf("failed 检查名不符: %v", failed)
	}
	if err := a.consumeBotEvents(ctx, "userA"); err != nil {
		t.Fatal(err)
	}
	if rows := botTestRuns(t, a, bot.BotID); len(rows) != 1 || rows[0].Event != "ci_failed" || rows[0].SourceRef != taskID+":"+lane.LaneKey {
		t.Fatalf("CI notification runs = %+v", rows)
	}

	// 看板与观测同一份数据；主持看得到，普通成员被拒。
	task, ok := a.taskOf(taskID)
	if !ok {
		t.Fatal("任务不存在")
	}
	board, err := a.batchBoard(ctx, task, "sLead", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(board.Lanes) != 1 || board.Lanes[0].Head != f.sha || board.Lanes[0].CI == nil || board.Lanes[0].CI.State != laneGitCIStateFailure {
		t.Fatalf("看板字段不符: %+v", board.Lanes)
	}
	seedTUISession(t, a, "m1", "sWorker", "claude-code")
	a.sessions.NoteDispatch("sWorker", sessionDispatch{BySession: "sLead", Goal: "打杂", TaskID: taskID, TaskRole: taskRoleMember, TaskLane: "K"})
	if _, err := a.dossier.UpsertLane(ctx, ActionLane{Owner: "userA", TaskID: taskID, LaneKey: "K", Title: "K", Status: laneStatusRunning, SessionID: "sWorker", UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.batchBoard(ctx, task, "sWorker", "", false); err == nil {
		t.Fatal("普通成员不应看到看板")
	}
	for _, fixture := range []struct{ lane, result string }{{"OTHER", "failure"}, {"CANCELLED", "cancelled"}, {"SUCCESS", "success"}} {
		if _, err := a.dossier.UpsertLane(ctx, ActionLane{Owner: "userA", TaskID: taskID, LaneKey: fixture.lane, Title: fixture.lane, Status: laneStatusRunning}); err != nil {
			t.Fatal(err)
		}
		second := row
		second.LaneKey, second.CIState = fixture.lane, fixture.result
		if err := a.emitLaneGitEvent(ctx, second, laneGitEventCI, laneGitPending{SourceEventID: "automation-ci:" + fixture.lane}); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.consumeBotEvents(ctx, "userA"); err != nil {
		t.Fatal(err)
	}
	rows := botTestRuns(t, a, bot.BotID)
	// Keep this assertion independent of the parallel-run policy.
	if len(rows) != 3 {
		t.Fatalf("distinct failed/cancelled lane events = %+v, want three rows", rows)
	}
}

func TestLaneGitPollRateLimitBacksOff(t *testing.T) {
	a := newTestApp()
	taskID := seedCodenameTask(t, a, "批次二")
	lane := seedLaneGitCoordinator(t, a, taskID, "acme/repo", "main")
	f := &laneGitFake{sha: "2222222222222222222222222222222222222222", rateLimit: true}
	srv := newLaneGitFakeServer(t, f)
	defer srv.Close()
	a.laneGitHTTP = newLaneGitHTTPClient(srv.URL)
	if err := a.pollLaneGitRound(context.Background()); err != nil {
		t.Fatal(err)
	}
	row, _, _ := a.laneGit.Get(context.Background(), taskID, lane.LaneKey)
	if row.LastError != "github_rate_limited" {
		t.Fatalf("应记限流错误，得到 %q", row.LastError)
	}
	if a.laneGitBackoff.Load() <= time.Now().UnixNano() {
		t.Fatal("应退避到 reset 之后")
	}
}

func TestLaneEventRecipientRules(t *testing.T) {
	a := newTestApp()
	taskID := seedCodenameTask(t, a, "批次三")
	seedOwnedMachine(a, "userA", "m1", "") // 协理在跑 = 会话在跑 + 机器有 daemon 连接
	lane := seedLaneGitCoordinator(t, a, taskID, "acme/repo", "main")
	task, _ := a.taskOf(taskID)
	if got := a.laneEventRecipient(task, lane); got != "sMember" {
		t.Fatalf("协理在跑时应送给协理，得到 %q", got)
	}
	// 协理对话结束：成员路退回行动主对话。
	a.sessions.Done("sMember", "test_end")
	if got := a.laneEventRecipient(task, lane); got != "sLead" {
		t.Fatalf("协理结束后应送给主对话，得到 %q", got)
	}
}

func TestLaneConflictOfTable(t *testing.T) {
	now := time.Now()
	ended := &resumeSessionView{State: "ended"}
	running := &resumeSessionView{State: "running"}
	cases := []struct {
		name     string
		declared string
		sess     *resumeSessionView
		had      bool
		started  time.Time
		updated  time.Time
		want     string
	}{
		{"running 但对话已结束", laneStatusRunning, ended, true, now.Add(-time.Hour), now, "lane_status_conflict"},
		{"dispatched 但对话已移除", laneStatusDispatched, &resumeSessionView{State: "removed"}, true, now.Add(-time.Hour), now, "lane_status_conflict"},
		{"queued 且已有过对话、已结束", laneStatusQueued, ended, true, now.Add(-time.Hour), now, "lane_status_conflict"},
		{"queued 从未有对话", laneStatusQueued, nil, false, time.Time{}, now, ""},
		{"done 但新对话在跑", laneStatusDone, running, true, now.Add(time.Minute), now, "lane_status_conflict"},
		{"done 且对话在跑但早于最后更新", laneStatusDone, running, true, now.Add(-time.Hour), now, ""},
		{"delivered + 已关", laneStatusDelivered, ended, true, now.Add(-time.Hour), now, ""},
		{"in_review + 在跑", laneStatusInReview, running, true, now.Add(-time.Hour), now, ""},
		{"planned→queued", laneStatusPlanned, nil, false, time.Time{}, now, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := laneConflictOf(c.declared, c.sess, c.had, c.started, c.updated); got != c.want {
				t.Fatalf("want %q got %q", c.want, got)
			}
		})
	}
}

func TestLaneGitPendingSlotsIndependentCAS(t *testing.T) {
	ctx := context.Background()
	store := newMemLaneGitStore()
	row := laneGitRow{Owner: "u", TaskID: "task", LaneKey: "L", Repo: "acme/repo", Branch: "main", HeadSHA: "a", CISHA: "a", CIState: laneGitCIStateSuccess}
	if err := store.Upsert(ctx, row); err != nil {
		t.Fatal(err)
	}
	row, _, _ = store.Get(ctx, "task", "L")
	row.PendingPushed = newLaneGitPending(row, laneGitEventPushed, "b")
	row.PendingCI = newLaneGitPending(row, laneGitEventCI, "b")
	if ok, err := store.SaveCAS(ctx, row); err != nil || !ok {
		t.Fatalf("save %v %v", ok, err)
	}
	stale := row
	row, _, _ = store.Get(ctx, "task", "L")
	if !row.HasPending {
		t.Fatal("pending index flag missing")
	}
	if ok, err := store.ClearEvent(ctx, row, laneGitEventPushed); err != nil || !ok {
		t.Fatal("clear pushed", ok, err)
	}
	row, _, _ = store.Get(ctx, "task", "L")
	if row.PendingPushed != nil || row.PendingCI == nil || !row.HasPending {
		t.Fatalf("clearing pushed lost CI: %+v", row)
	}
	if row.PendingCI.PreviousHead != "b" {
		t.Fatal("previous head lost")
	}
	if ok, _ := store.SaveCAS(ctx, stale); ok {
		t.Fatal("stale CAS overwrote slots")
	}
	if ok, _ := store.ClearEvent(ctx, row, laneGitEventCI); !ok {
		t.Fatal("clear CI failed")
	}
	row, _, _ = store.Get(ctx, "task", "L")
	if row.hasPending() || row.HasPending {
		t.Fatal("pending flag not cleared")
	}
}

func TestLaneGitPendingEventsEmittedDuringBackoff(t *testing.T) {
	a := newTestApp()
	ctx := context.Background()
	task := seedCodenameTask(t, a, "退避发事件")
	lane := seedLaneGitCoordinator(t, a, task, "acme/repo", "main")
	row, _, _ := a.laneGit.Get(ctx, task, lane.LaneKey)
	row.HeadSHA = "a"
	row.CISHA = "a"
	row.CIState = laneGitCIStateFailure
	row.PendingPushed = newLaneGitPending(row, laneGitEventPushed, "b")
	row.PendingCI = newLaneGitPending(row, laneGitEventCI, "b")
	if ok, err := a.laneGit.SaveCAS(ctx, row); err != nil || !ok {
		t.Fatal(ok, err)
	}
	a.laneGitBackoff.Store(time.Now().Add(time.Hour).UnixNano())
	if err := a.pollLaneGitRound(ctx); err != nil {
		t.Fatal(err)
	}
	got := laneEvents(t, a)
	if len(got) != 2 {
		t.Fatalf("backoff suppressed pending events: %d", len(got))
	}
	for _, ev := range got {
		var d map[string]any
		if json.Unmarshal(ev.Payload, &d) != nil || d["previousHead"] != "b" {
			t.Fatalf("previousHead missing: %s", ev.Payload)
		}
	}
	row, _, _ = a.laneGit.Get(ctx, task, lane.LaneKey)
	if row.hasPending() || row.HasPending {
		t.Fatal("emitted slots remain pending")
	}
}

func TestLaneGitForcePushRestoreHasDistinctEventIdentity(t *testing.T) {
	a := newTestApp()
	ctx := context.Background()
	task := seedCodenameTask(t, a, "恢复推送")
	seedLaneGitCoordinator(t, a, task, "acme/repo", "main")
	fake := &laneGitFake{sha: "a", ciState: "completed", ciConcl: "success"}
	srv := newLaneGitFakeServer(t, fake)
	defer srv.Close()
	a.laneGitHTTP = newLaneGitHTTPClient(srv.URL)
	for _, head := range []string{"a", "b", "a"} {
		fake.mu.Lock()
		fake.sha = head
		fake.etag = ""
		fake.mu.Unlock()
		if err := a.pollLaneGitRound(ctx); err != nil {
			t.Fatal(err)
		}
	}
	got := laneEvents(t, a)
	if len(got) != 6 {
		t.Fatalf("restored head deduplicated or CI lost: %d", len(got))
	}
	var first, last map[string]any
	_ = json.Unmarshal(got[0].Payload, &first)
	_ = json.Unmarshal(got[4].Payload, &last)
	if first["sourceEventId"] == last["sourceEventId"] || last["previousHead"] != "b" {
		t.Fatalf("identity: %v / %v", first, last)
	}
}

func TestDigestConflictCountOnlyRealConflicts(t *testing.T) {
	data, err := os.ReadFile("testdata/action-digest-sample/action.json")
	if err != nil {
		t.Fatal(err)
	}
	var sample struct {
		Lanes []struct {
			LaneKey, DeclaredStatus, SessionID string
			History                            []string
			UpdatedAt                          time.Time
		}
	}
	if err = json.Unmarshal(data, &sample); err != nil {
		t.Fatal(err)
	}
	a := newTestApp()
	id := seedCodenameTask(t, a, "真实摘要投影")
	task, err := a.loadCodenameTask(context.Background(), "userA", id)
	if err != nil {
		t.Fatal(err)
	}
	var lanes []ActionLane
	for _, l := range sample.Lanes {
		lanes = append(lanes, ActionLane{Owner: "userA", TaskID: id, LaneKey: l.LaneKey, Status: l.DeclaredStatus, SessionID: l.SessionID, History: l.History, UpdatedAt: l.UpdatedAt})
	}
	got := a.projectActionLanes(task, lanes, time.Now())
	want := map[string]bool{"L01": true, "L02": true, "L03": true, "L04": true, "L05": true, "L06": true, "L07": true, "L08": true, "L10": true, "L11": true, "L12": true, "L13": true, "L14": true}
	count := 0
	for _, lane := range got {
		if actual := lane.Derived.Conflict != ""; actual != want[lane.LaneKey] {
			t.Errorf("%s declared=%s session=%+v conflict=%s expected=%v", lane.LaneKey, lane.DeclaredStatus, lane.Session, lane.Derived.Conflict, want[lane.LaneKey])
		}
		if lane.Derived.Conflict != "" {
			count++
		}
	}
	if len(got) != 24 || count != 13 {
		t.Fatalf("sample lanes=%d conflicts=%d", len(got), count)
	}
	digest := renderActionDigest(task, actionDigestState{Lanes: got}, "", 1<<20)
	if !strings.Contains(digest.Text, "状态冲突 13") {
		t.Fatalf("digest count mismatch: %s", digest.Text)
	}
}

func TestLaneNoticeHasDigestAndOnlyExplicitRecipient(t *testing.T) {
	a := newTestApp()
	seedOwnedMachine(a, "userA", "m1", "")
	ctx := context.Background()
	id := seedCodenameTask(t, a, "分支提醒")
	lane := seedLaneGitCoordinator(t, a, id, "acme/repo", "main")
	row := laneGitRow{Owner: "userA", TaskID: id, LaneKey: lane.LaneKey, Repo: "acme/repo", Branch: "main", HeadSHA: strings.Repeat("b", 40), CIState: "failure"}
	for _, kind := range []string{laneGitEventPushed, laneGitEventCI} {
		slot := laneGitPending{Head: row.HeadSHA, PreviousHead: strings.Repeat("a", 40), SourceEventID: "notice-" + kind, At: time.Now()}
		if err := a.emitLaneGitEvent(ctx, row, kind, slot); err != nil {
			t.Fatal(err)
		}
	}
	before, err := a.pendingMemberNotices(ctx)
	if err != nil || len(before) == 0 {
		t.Fatalf("no explicit notice: %+v %v", before, err)
	}
	if err := a.collectMemberNotices(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := a.pendingMemberNotices(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("lane event double routed: before=%+v after=%+v", before, after)
	}
	for _, r := range after {
		if r.Recipient != "sMember" {
			t.Fatalf("coordinator notification copied to host: %+v", r)
		}
	}
	rows := []memberNoticeRow{}
	for _, ev := range laneEvents(t, a) {
		rows = append(rows, memberNoticeRow{Owner: "userA", Recipient: "sMember", Member: "sMember", Event: ev})
	}
	body := memberSessionNoticeText(agenttext.ZH, rows, noticeNames{}).Body
	if !strings.Contains(body, "1 路有新推送") || !strings.Contains(body, "1 路检查有结论（1 路没过）") || !strings.Contains(body, lane.Title) || !strings.Contains(body, "检查没过") || strings.Contains(body, "：。") {
		t.Fatalf("empty lane digest: %s", body)
	}
}

func TestDeliveredWithoutFactsIgnoresPreviousDispatch(t *testing.T) {
	now := time.Now()
	dispatch := now.Add(-time.Minute)
	v := resumeLaneView{DeclaredStatus: laneStatusDelivered}
	v.Contract = &LaneContract{DispatchedAt: &dispatch, Deliverables: []LaneDeliverable{{At: dispatch.Add(-time.Second)}}}
	if !laneDeliveredWithoutFacts(v) {
		t.Fatal("old dispatch evidence counted")
	}
	v.Contract.Deliverables = append(v.Contract.Deliverables, LaneDeliverable{At: now})
	if laneDeliveredWithoutFacts(v) {
		t.Fatal("fresh evidence ignored")
	}
	v.Contract.Deliverables = nil
	v.Session = &resumeSessionView{State: "running"}
	if laneDeliveredWithoutFacts(v) {
		t.Fatal("active lane shown as delivered without facts")
	}
}

func TestLaneGitInBatchRecomputedOnMemberPush(t *testing.T) {
	ctx := context.Background()
	a := newTestApp()
	id := seedCodenameTask(t, a, "返工换头")
	coord, err := a.dossier.UpsertLane(ctx, ActionLane{Owner: "userA", TaskID: id, LaneKey: "CO", RoleUpdate: ptrStr("coordinator"), SessionID: "sLead", Status: laneStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	batch := strings.Repeat("a", 40)
	if err := a.laneGit.Upsert(ctx, laneGitRow{Owner: "userA", TaskID: id, LaneKey: coord.LaneKey, Repo: "acme/repo", Branch: "batch", HeadSHA: batch}); err != nil {
		t.Fatal(err)
	}
	lane, _, _ := a.dossier.GetLane(ctx, "userA", id, "J")
	lane.Coordinator = "CO"
	head := strings.Repeat("b", 40)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/git/ref/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"object": map[string]any{"sha": head}})
		case strings.HasSuffix(r.URL.Path, "/actions/runs"):
			_, _ = fmt.Fprint(w, `{"total_count":0,"workflow_runs":[]}`)
		case strings.HasSuffix(r.URL.Path, "/pulls"):
			_ = json.NewEncoder(w).Encode([]any{})
		case strings.Contains(r.URL.Path, "/compare/"):
			calls++
			state := "behind"
			if head == strings.Repeat("c", 40) {
				state = "ahead"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": state})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"commit": map[string]any{"committer": map[string]any{"date": time.Now().UTC()}}})
		}
	}))
	defer srv.Close()
	row := laneGitRow{Owner: "userA", TaskID: id, LaneKey: "J", Repo: "acme/repo", Branch: "member"}
	if err := a.laneGit.Upsert(ctx, row); err != nil {
		t.Fatal(err)
	}
	row, _, _ = a.laneGit.Get(ctx, id, "J")
	task, _ := a.taskOf(id)
	row, _, err = a.pollLaneGitRow(ctx, newLaneGitHTTPClient(srv.URL), task, lane, row, laneGitPollMaxHTTP)
	if err != nil || row.InBatch != laneGitInBatchYes {
		t.Fatalf("initial compare: %+v %v", row, err)
	}
	head = strings.Repeat("c", 40)
	row, _, err = a.pollLaneGitRow(ctx, newLaneGitHTTPClient(srv.URL), task, lane, row, laneGitPollMaxHTTP)
	if err != nil || row.InBatch != laneGitInBatchNo || row.BatchHeadSHA != batch || calls != 2 {
		t.Fatalf("member push did not recompute: %+v calls=%d err=%v", row, calls, err)
	}
}

func TestLaneGitChecksAppearLateStillEmitCI(t *testing.T) {
	ctx := context.Background()
	a := newTestApp()
	id := seedCodenameTask(t, a, "迟到检查")
	lane := seedLaneGitCoordinator(t, a, id, "acme/repo", "main")
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/git/ref/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"object": map[string]any{"sha": strings.Repeat("d", 40)}})
		case strings.HasSuffix(r.URL.Path, "/actions/runs"):
			calls++
			if calls == 1 {
				_, _ = fmt.Fprint(w, `{"total_count":0,"workflow_runs":[]}`)
			} else {
				_, _ = fmt.Fprint(w, `{"total_count":1,"workflow_runs":[{"id":1,"workflow_id":1,"run_number":1,"run_attempt":1}]}`)
			}
		case strings.HasSuffix(r.URL.Path, "/actions/runs/1/jobs"):
			_, _ = fmt.Fprint(w, `{"total_count":1,"jobs":[{"name":"late-check","status":"completed","conclusion":"failure"}]}`)
		case strings.HasSuffix(r.URL.Path, "/pulls"):
			_ = json.NewEncoder(w).Encode([]any{})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"commit": map[string]any{"committer": map[string]any{"date": time.Now().UTC()}}})
		}
	}))
	defer srv.Close()
	a.laneGitHTTP = newLaneGitHTTPClient(srv.URL)
	if err := a.pollLaneGitRound(ctx); err != nil {
		t.Fatal(err)
	}
	row, _, _ := a.laneGit.Get(ctx, id, lane.LaneKey)
	if row.CIState != laneGitCIStateNone {
		t.Fatalf("expected no initial checks: %+v", row)
	}
	if err := a.pollLaneGitRound(ctx); err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, ev := range laneEvents(t, a) {
		if ev.Kind == "lane.ci" {
			count++
		}
	}
	if count != 1 || calls != 2 {
		t.Fatalf("late CI lost: events=%d calls=%d", count, calls)
	}
}

func TestLaneGitPollSkipsEndedActionsWindow(t *testing.T) {
	ctx := context.Background()
	a := newTestApp()
	ended := seedCodenameTask(t, a, "结束行动")
	current, changed, err := a.tasks.TransitionTask(ctx, "userA", ended, TaskTransition{From: []string{actionStateActive}, To: actionStateEnded, At: time.Now()})
	if err != nil || !changed {
		t.Fatal(changed, err)
	}
	a.cacheTask(current)
	for i := 0; i < 201; i++ {
		if err := a.laneGit.Upsert(ctx, laneGitRow{Owner: "userA", TaskID: ended, LaneKey: fmt.Sprintf("E%03d", i), Repo: "acme/repo", Branch: "main", LastPollAt: time.Now().Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	live := seedCodenameTask(t, a, "在跑行动")
	seedLaneGitCoordinator(t, a, live, "acme/repo", "main")
	// A zero last-poll time sorts before the ended rows. Put the live row
	// behind that full window so the same round must advance past all 201.
	observed, found, err := a.laneGit.Get(ctx, live, "J")
	if err != nil || !found {
		t.Fatal(found, err)
	}
	observed.LastPollAt = time.Now().Add(-time.Minute)
	if ok, err := a.laneGit.SaveCAS(ctx, observed); err != nil || !ok {
		t.Fatal(ok, err)
	}
	f := &laneGitFake{sha: strings.Repeat("e", 40), ciState: "completed", ciConcl: "success"}
	srv := newLaneGitFakeServer(t, f)
	defer srv.Close()
	a.laneGitHTTP = newLaneGitHTTPClient(srv.URL)
	if err := a.pollLaneGitRound(ctx); err != nil {
		t.Fatal(err)
	}
	row, _, _ := a.laneGit.Get(ctx, live, "J")
	if row.HeadSHA != f.sha || f.refCalls != 1 {
		t.Fatalf("ended window starved live row: %+v calls=%d", row, f.refCalls)
	}
}

func TestLaneGit403WithoutRateHeadersIsPerRow(t *testing.T) {
	ctx := context.Background()
	a := newTestApp()
	id := seedCodenameTask(t, a, "无权仓库")
	seedLaneGitCoordinator(t, a, id, "acme/repo", "main")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer srv.Close()
	a.laneGitHTTP = newLaneGitHTTPClient(srv.URL)
	if err := a.pollLaneGitRound(ctx); err != nil {
		t.Fatal(err)
	}
	row, _, _ := a.laneGit.Get(ctx, id, "J")
	if row.LastError != "repo_unreadable" || a.laneGitBackoff.Load() != 0 {
		t.Fatalf("403 poisoned global poller: %+v backoff=%d", row, a.laneGitBackoff.Load())
	}
}

func TestLaneGitDeclarationThroughPublicTool(t *testing.T) {
	for _, durable := range []bool{false, true} {
		name := "memory"
		if durable {
			name = "mysql_8_0_13"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			repo := newMemoryReleaseProfiles()
			cfg := &Config{}
			cfg.release.enabled = true
			var becamePrivate, limited atomic.Bool
			var visibilityCalls, refCalls, dataCalls atomic.Int32
			const publicRepo = "acme/public"
			const mockToken = "test-github-reader"
			headSHA := strings.Repeat("a", 40)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/acme/public":
					visibilityCalls.Add(1)
					if limited.Load() {
						w.Header().Set("X-RateLimit-Remaining", "0")
						w.Header().Set("X-RateLimit-Reset", fmt.Sprint(time.Now().Add(time.Hour).Unix()))
						w.WriteHeader(http.StatusForbidden)
						return
					}
					visibility := "public"
					if becamePrivate.Load() {
						visibility = "private"
					}
					_, _ = fmt.Fprintf(w, `{"full_name":"acme/public","visibility":%q}`, visibility)
					return
				case "/repos/acme/repo", "/repos/acme/private":
					_, _ = fmt.Fprint(w, `{"full_name":"acme/private","private":true,"visibility":"private"}`)
					return
				case "/repos/acme/unknown":
					_, _ = fmt.Fprint(w, `{"full_name":"acme/unknown","private":false}`)
					return
				case "/repos/acme/moved":
					w.Header().Set("Location", "/repositories/42")
					w.WriteHeader(http.StatusMovedPermanently)
					return
				case "/repos/acme/forbidden":
					w.WriteHeader(http.StatusForbidden)
					return
				case "/repos/acme/limited":
					w.Header().Set("X-RateLimit-Remaining", "0")
					w.WriteHeader(http.StatusForbidden)
					return
				case "/repos/acme/slow":
					<-r.Context().Done()
					return
				case "/repos/acme/busy":
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				if !strings.HasPrefix(r.URL.Path, "/repos/acme/public/") {
					http.NotFound(w, r)
					return
				}
				dataCalls.Add(1)
				if r.Header.Get("Authorization") != "" {
					t.Errorf("shared token used to read %s", r.URL.Path)
				}
				if r.URL.Path == "/repos/acme/public/git/ref/heads/main" {
					refCalls.Add(1)
				}
				if becamePrivate.Load() && r.Header.Get("Authorization") == "" {
					http.NotFound(w, r)
					return
				}
				switch r.URL.Path {
				case "/repos/acme/public/git/ref/heads/main":
					_, _ = fmt.Fprintf(w, `{"object":{"sha":%q}}`, headSHA)
				case "/repos/acme/public/commits/" + headSHA:
					_, _ = fmt.Fprintf(w, `{"commit":{"committer":{"date":%q}}}`, time.Now().UTC().Format(time.RFC3339))
				case "/repos/acme/public/pulls":
					_, _ = fmt.Fprint(w, `[{"number":7,"state":"open","html_url":"https://github.com/acme/public/pull/7"}]`)
				case "/repos/acme/public/pulls/7":
					_, _ = fmt.Fprint(w, `{"state":"open","title":"Public PR","base":{"ref":"main"}}`)
				case "/repos/acme/public/actions/runs":
					_, _ = fmt.Fprint(w, `{"total_count":0,"workflow_runs":[]}`)
				default:
					t.Errorf("unexpected GitHub request: %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			cfg.release.githubAPI, cfg.release.githubToken = srv.URL, mockToken
			deps := AppDeps{}
			deps.ReleaseProfiles = repo
			a := NewAppWithDeps(cfg, zap.NewNop(), deps)
			if durable {
				pg, err := OpenMySQL(context.Background(), mysqlDSN(t), zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { pg.Close() })
				a.tasks = NewMysqlAgentTaskStore(pg)
				a.dossier = NewMysqlActionDossierStore(pg)
				a.laneGit = newMysqlLaneGitStore(pg)
			}
			id := seedCodenameTask(t, a, "公开工具登记分支")
			if err := repo.StoreReleaseProfile(ctx, ext.ReleaseProfile{Owner: "userA", Product: "tool-fixture", Repo: "acme/repo"}); err != nil {
				t.Fatal(err)
			}
			old, _, err := a.dossier.GetLane(ctx, "userA", id, "J")
			if err != nil {
				t.Fatal(err)
			}
			old.Contract = &LaneContract{Kind: "implementation", Tags: []string{"backend"}, Covers: []LaneCover{{Kind: "support", Reason: "public declaration regression"}}}
			if _, err := a.dossier.UpsertLane(ctx, old); err != nil {
				t.Fatal(err)
			}
			caller := agentCredential{ID: "session:sLead", Owner: "userA", Source: "session", Scopes: agentScopes}
			submit := func(lane map[string]any) error {
				t.Helper()
				head, err := a.loadCodenameTask(ctx, "userA", id)
				if err != nil {
					t.Fatal(err)
				}
				raw, _ := json.Marshal(map[string]any{"actionId": id, "expectedRevision": head.DossierRev, "ops": []any{map[string]any{"op": "upsert_lane", "lane": lane}}})
				_, err = a.agentToolCall(ctx, caller, sessiontools.UpdateActionDossier, raw)
				return err
			}
			if err := repo.StoreReleaseProfile(ctx, ext.ReleaseProfile{Owner: "other", Product: "private", Repo: "acme/private"}); err != nil {
				t.Fatal(err)
			}
			err = submit(map[string]any{"laneKey": "J", "git": map[string]any{"repo": "acme/repo", "branch": "-x"}})
			var detail struct {
				Problems []struct{ Path, Issue string }
			}
			if err == nil || err.Error() != "invalid_arguments" || json.Unmarshal(toolArgumentDetail(err), &detail) != nil ||
				len(detail.Problems) == 0 || !strings.HasSuffix(detail.Problems[0].Path, ".git.branch") || detail.Problems[0].Issue != "pattern" {
				t.Fatalf("invalid branch detail: %v %s", err, toolArgumentDetail(err))
			}
			call := func(lane map[string]any) {
				t.Helper()
				if err := submit(lane); err != nil {
					t.Fatal(mcpErrorText(err))
				}
			}
			call(map[string]any{"laneKey": "J", "git": map[string]any{"repo": "acme/repo", "branch": "feat/private"}})
			if row, ok, err := a.laneGit.Get(ctx, id, "J"); err != nil || !ok || row.Repo != "acme/repo" {
				t.Fatalf("configured private repository was not registered: %+v %v %v", row, ok, err)
			}
			call(map[string]any{"laneKey": "J", "git": map[string]any{"repo": publicRepo, "branch": "main"}})
			got, _, err := a.dossier.GetLane(ctx, "userA", id, "J")
			if err != nil || got.Contract == nil || got.Contract.Git == nil || got.Contract.Git.Branch != "main" || got.Contract.Kind != "implementation" || len(got.Contract.Covers) != 1 {
				t.Fatalf("public declaration lost: %+v err=%v", got.Contract, err)
			}
			if err := a.pollLaneGitRound(ctx); err != nil {
				t.Fatal(err)
			}
			if row, ok, err := a.laneGit.Get(ctx, id, "J"); err != nil || !ok || row.HeadSHA != headSHA || row.PRNumber != 7 || refCalls.Load() != 1 || visibilityCalls.Load() != 1 {
				t.Fatalf("public branch was not observed using cached visibility: %+v %v %v", row, ok, err)
			}
			got.Contract.Deliverables = []LaneDeliverable{{Type: "pr", Value: "https://github.com/acme/public/pull/7"}}
			if _, err := a.dossier.UpsertLane(ctx, got); err != nil {
				t.Fatal(err)
			}
			args, _ := json.Marshal(map[string]string{"actionId": id})
			checkReads := func(public bool) (resumePR, retroCIFacts) {
				t.Helper()
				value, err := a.agentToolCall(ctx, caller, sessiontools.GetActionResumePack, args)
				pack, ok := value.(actionResumePack)
				if err != nil || !ok || len(pack.PullRequests) != 1 || (pack.PullRequests[0].Title == "Public PR") != public {
					t.Fatalf("resume pack public=%v: PRs=%+v err=%v", public, pack.PullRequests, err)
				}
				value, err = a.agentToolCall(ctx, caller, sessiontools.GetActionRetroFacts, args)
				retro, ok := value.(actionRetroFacts)
				if err != nil || !ok || len(retro.CI) != 1 || (retro.CI[0].Runs != nil) != public {
					t.Fatalf("retro public=%v: CI=%+v err=%v", public, retro.CI, err)
				}
				return pack.PullRequests[0], retro.CI[0]
			}
			checkReads(true)
			expireVisibility := func() {
				a.actionGitHubRead.visibilityMu.Lock()
				clear(a.actionGitHubRead.visibility)
				a.actionGitHubRead.visibilityMu.Unlock()
			}
			poll := func() laneGitRow {
				t.Helper()
				if err := a.pollLaneGitRound(ctx); err != nil {
					t.Fatal(err)
				}
				row, found, err := a.laneGit.Get(ctx, id, "J")
				if err != nil || !found {
					t.Fatalf("lane registration lost: %v %v", found, err)
				}
				return row
			}
			before, calls := poll(), visibilityCalls.Load()
			limited.Store(true)
			expireVisibility()
			poll()
			poll()
			row := poll()
			if got, wait := visibilityCalls.Load()-calls, time.Until(time.Unix(0, a.laneGitBackoff.Load())); got != 1 || wait < 50*time.Minute {
				t.Fatalf("visibility ignored the shared backoff: calls=%d wait=%s", got, wait)
			}
			if row.LastError != before.LastError || row.HeadSHA != headSHA || !row.LastPollAt.Equal(before.LastPollAt) {
				t.Fatalf("rate limit replaced the last observation: %+v", row)
			}
			limited.Store(false)
			a.laneGitBackoff.Store(0)
			if row := poll(); visibilityCalls.Load()-calls != 2 || !row.LastPollAt.After(before.LastPollAt) {
				t.Fatalf("polling did not resume after the backoff: calls=%d %+v", visibilityCalls.Load()-calls, row)
			}
			becamePrivate.Store(true)
			if err := a.pollLaneGitRound(ctx); err != nil {
				t.Fatal(err)
			}
			if row, _, err := a.laneGit.Get(ctx, id, "J"); err != nil || row.LastError == "" || row.HeadSHA != headSHA {
				t.Fatalf("poll read repository after it became private: %+v %v", row, err)
			}
			checkReads(false)
			expireVisibility()
			reads := dataCalls.Load()
			if row := poll(); row.LastError != wire.LaneGitErrorRepoUnreadable {
				t.Fatalf("poll did not recheck visibility: %+v", row)
			}
			if pr, ci := checkReads(false); pr.Reason != "not_configured" || ci.Status != agenttext.T(agenttext.ZH, "retro.ci.not_connected", nil) || dataCalls.Load() != reads {
				t.Fatalf("private repository still read: %+v %+v requests=%d", pr, ci, dataCalls.Load()-reads)
			}
			call(map[string]any{"laneKey": "J", "title": "renamed"})
			got, _, _ = a.dossier.GetLane(ctx, "userA", id, "J")
			if got.Contract.Git == nil || got.Contract.Git.Branch != "main" {
				t.Fatal("omitted git erased declaration")
			}
			call(map[string]any{"laneKey": "J", "git": map[string]any{}})
			if _, ok, err := a.laneGit.Get(ctx, id, "J"); err != nil || ok {
				t.Fatalf("explicit clear kept observer: %v %v", ok, err)
			}
			var deniedText string
			for _, repository := range []string{"acme/private", "acme/missing", "acme/unknown", "acme/moved", "acme/forbidden", "acme/slow", "acme/busy", "acme/limited"} {
				err := submit(map[string]any{"laneKey": "J", "git": map[string]any{"repo": repository, "branch": "feat/private"}})
				message := mcpErrorText(err)
				if err == nil || err.Error() != "lane_repo_unreadable" || !strings.Contains(message, repository) {
					t.Fatalf("register %q: %s", repository, message)
				}
				if repository == "acme/slow" || repository == "acme/busy" || repository == "acme/limited" {
					if !strings.Contains(message, "稍后重试") {
						t.Fatalf("temporary failure did not ask for retry: %s", message)
					}
				} else if normalized := strings.ReplaceAll(message, repository, "owner/repo"); deniedText == "" {
					deniedText = normalized
				} else if deniedText != normalized {
					t.Fatalf("denials expose repository visibility or existence: %q vs %q", deniedText, normalized)
				}
				if _, found, err := a.laneGit.Get(ctx, id, "J"); err != nil || found {
					t.Fatalf("denied registration persisted: %v %v", found, err)
				}
			}
		})
	}
}

func TestLaneGitPublicToolRequiresCurrentHost(t *testing.T) {
	ctx := context.Background()
	repo := newMemoryReleaseProfiles()
	cfg := &Config{}
	cfg.release.enabled = true
	deps := AppDeps{}
	deps.ReleaseProfiles = repo
	a := NewAppWithDeps(cfg, zap.NewNop(), deps)
	id := seedCodenameTask(t, a, "分支登记主持权限")
	if err := repo.StoreReleaseProfile(ctx, ext.ReleaseProfile{Owner: "userA", Product: "tool-fixture", Repo: "acme/repo"}); err != nil {
		t.Fatal(err)
	}
	for _, caller := range []agentCredential{
		{ID: "session:sMember", Owner: "userA", Source: "session", Scopes: agentScopes},
		{ID: "remote-fixture", Owner: "userA", Source: "remote", Scopes: agentScopes},
	} {
		head, err := a.loadCodenameTask(ctx, "userA", id)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(map[string]any{"actionId": id, "expectedRevision": head.DossierRev, "ops": []any{map[string]any{"op": "upsert_lane", "lane": map[string]any{"laneKey": "J", "git": map[string]any{"repo": "acme/repo", "branch": "feat/unauthorized"}}}}})
		_, err = a.agentToolCall(ctx, caller, sessiontools.UpdateActionDossier, raw)
		if err == nil || !(strings.Contains(err.Error(), "not_action_host") || caller.ID == "session:sMember" && strings.Contains(err.Error(), "dossier_not_writable")) {
			t.Errorf("caller %s registered Git or wrong rejection: %v", caller.ID, err)
		}
		if row, ok, err := a.laneGit.Get(ctx, id, "J"); err != nil || ok {
			t.Errorf("unauthorized observer persisted: %+v %v %v", row, ok, err)
		}
	}
}

func TestLaneGitStoreMySQLCASAndReset(t *testing.T) {
	pg, err := OpenMySQL(context.Background(), mysqlDSN(t), zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Close() })
	ctx := context.Background()
	store := newMysqlLaneGitStore(pg)
	task := "tk_" + uuid.NewString()
	t.Cleanup(func() { _ = store.Delete(context.Background(), task, "L") })
	if err := store.Upsert(ctx, laneGitRow{Owner: "xkf-mysql", TaskID: task, LaneKey: "L", Repo: "acme/repo", Branch: "old"}); err != nil {
		t.Fatal(err)
	}
	row, _, err := store.Get(ctx, task, "L")
	if err != nil {
		t.Fatal(err)
	}
	row.HeadSHA = strings.Repeat("a", 40)
	row.CISHA = row.HeadSHA
	row.CIState = laneGitCIStateSuccess
	row.HeadSeen = time.Now().UTC()
	row.HeadCommittedAt = row.HeadSeen
	row.RevertCheck = true
	row.PRNumber = 42
	row.PRState = laneGitPRStateMerged
	row.InBatch = laneGitInBatchYes
	row.BatchHeadSHA = strings.Repeat("b", 40)
	row.ETagRef = "ref"
	row.ETagCI = "ci"
	row.ETagPR = "pr"
	row.LastError = "old_error"
	row.Checks = []wireBatchBoardCheckJSON{{Name: "check", Conclusion: "success"}}
	row.CIJSON, _ = json.Marshal(row.Checks)
	row.PendingPushed = newLaneGitPending(row, laneGitEventPushed, "")
	row.PendingCI = newLaneGitPending(row, laneGitEventCI, "")
	results := make(chan bool, 8)
	errs := make(chan error, 8)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); <-start; ok, err := store.SaveCAS(ctx, row); results <- ok; errs <- err }()
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)
	winners := 0
	for ok := range results {
		if ok {
			winners++
		}
	}
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if winners != 1 {
		t.Fatalf("CAS winners=%d", winners)
	}
	old, _, err := store.Get(ctx, task, "L")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Upsert(ctx, laneGitRow{Owner: old.Owner, TaskID: task, LaneKey: "L", Repo: "acme/repo", Branch: "replacement"}); err != nil {
		t.Fatal(err)
	}
	reset, ok, err := newMysqlLaneGitStore(pg).Get(ctx, task, "L")
	if err != nil || !ok || reset.Branch != "replacement" || reset.Rev <= old.Rev {
		t.Fatalf("reset registration: %+v %v", reset, err)
	}
	var ciIsNull bool
	if err := pg.db.QueryRow("SELECT ci_json IS NULL FROM agent_lane_git WHERE task_id=? AND lane_key='L'", task).Scan(&ciIsNull); err != nil || !ciIsNull {
		t.Fatalf("old branch CI JSON not reset: null=%v err=%v", ciIsNull, err)
	}
	if reset.HeadSHA != "" || !reset.HeadSeen.IsZero() || !reset.HeadCommittedAt.IsZero() || reset.RevertCheck || reset.PRNumber != 0 || reset.PRState != "" || reset.CISHA != "" || reset.CIState != laneGitCIStateNone || len(reset.Checks) != 0 || len(reset.CIJSON) != 0 || reset.InBatch != laneGitInBatchUnknown || reset.BatchHeadSHA != "" || reset.ETagRef != "" || reset.ETagCI != "" || reset.ETagPR != "" || reset.LastError != "" || reset.PendingPushed != nil || reset.PendingCI != nil || reset.HasPending {
		t.Fatalf("old branch observation leaked: %+v", reset)
	}
	if ok, err := store.SaveCAS(ctx, old); err != nil || ok {
		t.Fatalf("stale old-branch poll accepted: %v %v", ok, err)
	}
}

func TestMysqlLaneGitPendingSlotsSurviveRestartAndCAS(t *testing.T) {
	pg, err := OpenMySQL(context.Background(), mysqlDSN(t), zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Close() })
	ctx := context.Background()
	store := newMysqlLaneGitStore(pg)
	task := "tk_" + uuid.NewString()
	t.Cleanup(func() { _ = store.Delete(context.Background(), task, "L") })
	if err := store.Upsert(ctx, laneGitRow{Owner: "xkf-mysql", TaskID: task, LaneKey: "L", Repo: "acme/repo", Branch: "main"}); err != nil {
		t.Fatal(err)
	}
	row, _, err := store.Get(ctx, task, "L")
	if err != nil {
		t.Fatal(err)
	}
	row.HeadSHA, row.CISHA = strings.Repeat("a", 40), strings.Repeat("a", 40)
	row.Checks = []wireBatchBoardCheckJSON{{Name: "unit", Conclusion: "success"}}
	row.CIJSON, _ = json.Marshal(row.Checks)
	row.CIState = laneGitCIStateSuccess
	row.PendingPushed = newLaneGitPending(row, laneGitEventPushed, strings.Repeat("b", 40))
	row.PendingCI = newLaneGitPending(row, laneGitEventCI, strings.Repeat("b", 40))
	if ok, err := store.SaveCAS(ctx, row); err != nil || !ok {
		t.Fatalf("save=%v err=%v", ok, err)
	}
	// A fresh repository, with no process-local pending flags, must emit both slots.
	restored := newMysqlLaneGitStore(pg)
	pending, err := restored.ListPending(ctx, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, r := range pending {
		if r.TaskID == task {
			found = true
		}
	}
	if !found {
		t.Fatal("indexed pending row lost after restart")
	}
	row, _, err = restored.Get(ctx, task, "L")
	if err != nil {
		t.Fatal(err)
	}
	if row.PendingPushed == nil || row.PendingCI == nil || row.PendingCI.PreviousHead != strings.Repeat("b", 40) || !row.HasPending {
		t.Fatalf("slot identity lost: %+v", row)
	}
	stale := row
	if ok, err := restored.ClearEvent(ctx, row, laneGitEventPushed); err != nil || !ok {
		t.Fatal(ok, err)
	}
	row, _, _ = restored.Get(ctx, task, "L")
	if row.PendingPushed != nil || row.PendingCI == nil || !row.HasPending {
		t.Fatalf("clearing pushed dropped CI: %+v", row)
	}
	if ok, err := restored.SaveCAS(ctx, stale); err != nil || ok {
		t.Fatalf("stale CAS accepted=%v err=%v", ok, err)
	}
	var kind string
	if err := pg.db.QueryRow("SELECT JSON_TYPE(ci_json) FROM agent_lane_git WHERE task_id=? AND lane_key='L'", task).Scan(&kind); err != nil || kind != "ARRAY" {
		t.Fatalf("ci_json changed semantics: %s %v", kind, err)
	}
	if ok, err := restored.ClearEvent(ctx, row, laneGitEventCI); err != nil || !ok {
		t.Fatal(ok, err)
	}
	row, _, _ = restored.Get(ctx, task, "L")
	if row.HasPending || row.PendingCI != nil {
		t.Fatalf("pending flag not cleared: %+v", row)
	}
}
