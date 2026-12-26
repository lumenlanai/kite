package relay

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
	"github.com/lumenlanai/kite/wire"
	"go.uber.org/zap/zaptest"
)

// ── N2：交接 / 主持没了时，还没送出的成员提醒怎么办 ──────────────────────────────

func TestResumePackStaysWithinLimit(t *testing.T) {
	a := newTestApp()
	seedOwnedMachine(a, "userA", "m1", "")
	ctx := context.Background()
	taskID := seedCodenameTask(t, a, "巨量")
	head, _ := a.loadCodenameTask(ctx, "userA", taskID)
	huge := strings.Repeat("很长的目标。", 5000)
	if _, err := a.updateActionDossier(ctx, "userA", userActor, taskID, head.DossierRev, []dossierOp{{Op: dossierOpSetGoal, Text: huge}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 80; i++ {
		_, _ = a.appendActionLog(ctx, "userA", userActor, taskID, logKindNote, strings.Repeat("记录", 300), nil)
		_, _, _ = a.putActionDoc(ctx, "userA", userActor, taskID, "报告/"+strings.Repeat("长", 20)+string(rune('A'+i%26))+string(rune('a'+i/26))+".md", "", []byte("x"), nil, nil)
	}
	pack, err := a.buildResumePack(ctx, "userA", taskID)
	if err != nil {
		t.Fatal(err)
	}
	if len(pack.Text) > resumePackMaxBytes {
		t.Fatalf("续接包超过 24KB: %d", len(pack.Text))
	}
	if !pack.GoalTruncated || !strings.Contains(pack.Text, "接手第一步") || !strings.Contains(pack.Text, "kite_read_action_doc") {
		t.Fatal("过长的目标应截断并指向 read_action_doc，且「接手第一步」不能被截掉")
	}
	if len(pack.Log)+pack.Truncated["log"] != resumePackLogTail {
		t.Fatalf("最近 %d 条记录应保留或明确计入省略数，got %d + %d", resumePackLogTail, len(pack.Log), pack.Truncated["log"])
	}
}

type resumeUnreadableTodos struct{ ActionDossierStore }

func (s resumeUnreadableTodos) ListTodos(context.Context, string, string, bool) ([]ActionTodo, error) {
	return nil, errors.New("fixture: todos could not be read")
}

func TestResumePackNamesUnreadablePart(t *testing.T) {
	a := newTestApp()
	seedOwnedMachine(a, "userA", "m1", "")
	id := seedCodenameTask(t, a, "待办读取失败")
	a.dossier = resumeUnreadableTodos{a.dossier}
	raw, _ := json.Marshal(map[string]string{"actionId": id})
	_, err := a.agentToolCall(t.Context(), localSessionAgent("userA", "sLead"), sessiontools.GetActionResumePack, raw)
	if err == nil || err.Error() != "request_unavailable" || !strings.Contains(mcpErrorText(err), "待办") {
		t.Fatalf("resume error: %v", err)
	}
	var detail struct {
		Part  string `json:"part"`
		Retry int    `json:"retryAfterSec"`
	}
	if json.Unmarshal(toolArgumentDetail(err), &detail) != nil || detail.Part != "todos" || detail.Retry != 5 {
		t.Fatalf("read error detail: %s", toolArgumentDetail(err))
	}
}

// ── 收编 ────────────────────────────────────────────────────────────────────

// 电脑更新重启：主持对话被更新关掉、等着接回的这段时间仍算有人主持；过了时限或用户自己结束才提醒。
// 帧的先后照真实更新：旧版收到关停 → 回 session.done → 断开 → 新版接入并报健康 → 接回。
func TestActionStaysHostedAcrossComputerUpdate(t *testing.T) {
	scenarios := []string{"resumed", "overdue", "user_ended", "gone_after_restart"}
	if testMySQLConfigured() {
		scenarios = append(scenarios, "resumed_mysql") // 同一条接回路径，提醒队列走 MySQL
	}
	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			const machine, from, to = "m1", "v0.1.0", "v9.9.9"
			ctx := context.Background()
			a := newTestApp()
			var elapsed atomic.Int64
			start := a.sessions.now()
			a.sessions.now = func() time.Time { return start.Add(time.Duration(elapsed.Load())) }
			a.cfg.DaemonAutoupdate, a.cfg.DaemonVersion = true, to
			seedOwnedMachine(a, "userA", machine, "")
			a.registry.SetDaemonVersion(machine, from, "")
			a.registry.SetUpgradeBlockers(machine, nil)
			taskID := seedCodenameTask(t, a, "更新接回")
			dbCtx := dbpolicytest.FixtureContext(ctx)
			if scenario == "resumed_mysql" {
				pg, closeDB := openTestMySQL(t, requireMySQLDSN(t))
				t.Cleanup(closeDB)
				if _, err := pg.db.ExecContext(dbCtx, "DELETE FROM agent_member_notice_queue WHERE owner='userA'"); err != nil {
					t.Fatal(err)
				}
				a.memberPrefs.db = pg.db
			}
			// check 先跑一轮清扫，再看行动状态与发给用户的提醒条数。
			check := func(step, state string, unhosted int) {
				t.Helper()
				a.taskEmptySweepLast = time.Time{}
				a.syncEmptyCompanionTasksThrottled()
				task, _ := a.taskOf(taskID)
				rows, err := testLocalNotificationCenter(t, a.notifyStore).List(ctx, "userA", notify.CategorySession, "", 20)
				if err != nil {
					t.Fatal(err)
				}
				got := 0
				for _, row := range rows {
					if strings.Contains(string(row.Payload), "action_unhosted") || strings.Contains(string(row.Payload), "action_submission") {
						got++
					}
				}
				if task.codenameState() != state || got != unhosted {
					t.Fatalf("%s: state=%s notices=%d, want %s %d", step, task.codenameState(), got, state, unhosted)
				}
			}
			old := openDaemonWS(t, a, machine)
			writeDaemonFrame(t, old, mustFrame(t, wire.TypeHello, wire.Hello{MachineID: machine, Version: from,
				HasRunningSessions: true, RunningSessions: []string{"sLead", "sMember"},
				Caps: []string{wire.CapAutoUpdate, wire.CapSessionUpgradeShutdown, wire.CapUpgradeStateInHeartbeat, wire.CapTermDeliverV2}}))
			writeDaemonFrame(t, old, mustFrame(t, wire.TypeHeartbeat, wire.Heartbeat{UpgradeBlockersKnown: true}))
			startDaemonFrameLog(old).wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeSessionUpgradeDrain }, 5*time.Second)
			// done 发出对话结束帧，并等云端处理完：帧是异步处理的，整个处理过程持有电脑的生命周期锁。
			done := func(id, code string) {
				t.Helper()
				writeDaemonFrame(t, old, mustFrame(t, wire.TypeSessionDone, wire.SessionDone{SessionID: id, Code: code, Resumable: true}))
				waitFor(t, func() bool { s, _ := a.sessions.Get(id); return s.EndedAt != nil }, "session.done was not applied")
				a.lockMachineLifecycle(machine)()
			}
			if scenario == "user_ended" {
				done("sLead", wire.SessionEndCloseForced)
				check("用户结束主持对话", actionStateUnhosted, 1)
				return
			}
			done("sLead", wire.DSRErrorDaemonUpgrading)
			done("sMember", wire.DSRErrorDaemonUpgrading)
			_ = old.Close()
			waitFor(t, func() bool { return !a.hub.DaemonOnline(machine) }, "old daemon still online")
			check("更新中", actionStateActive, 0)
			// 云端在电脑更新期间重启：会话从库里回填，可续接标记要等电脑对账才知道。
			if scenario != "overdue" {
				if err := a.sessions.Hydrate(); err != nil {
					t.Fatal(err)
				}
				check("云端重启后、电脑还没回来", actionStateActive, 0)
			}
			if scenario == "gone_after_restart" {
				back := openDaemonWS(t, a, machine)
				writeDaemonFrame(t, back, mustFrame(t, wire.TypeHello, wire.Hello{MachineID: machine, Version: to, HasRunningSessions: true}))
				startDaemonFrameLog(back)
				waitFor(t, func() bool { s, _ := a.sessions.Get("sLead"); return !s.resumableUnconfirmed }, "host was not reconciled")
				check("对账确认接不回来", actionStateUnhosted, 1)
				return
			}
			if scenario == "overdue" {
				elapsed.Store(int64(fleetUpdatePolicy.ResumeTTL + time.Minute))
				check("过了时限", actionStateUnhosted, 1)
				check("再清扫一轮", actionStateUnhosted, 1)
				return
			}
			member, _ := a.sessions.Get("sMember")
			if got := a.memberRecipient(member); got != holdRecipient(taskID) {
				t.Fatalf("更新中的成员提醒应暂存在会话名下: %q", got)
			}
			task, _ := a.taskOf(taskID)
			if err := a.notifyCredentialSubmission(task, ActionWorkRecord{ID: "sub1", Version: 1}, actionSubmission{LaneKey: "J", Kind: "report"}); err != nil {
				t.Fatal(err)
			}
			check("更新中交来成果", actionStateActive, 0)
			// submission 返回还没送出的那条成果提醒。
			submission := func() (found []memberNoticeRow) {
				t.Helper()
				rows, err := a.pendingMemberNotices(dbCtx)
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range rows {
					if row.Event.Kind == sessiontools.EventSubmissionRequested {
						found = append(found, row)
					}
				}
				return found
			}
			dispatch := func() {
				t.Helper()
				if err := a.dispatchMemberNotices(dbCtx); err != nil {
					t.Fatal(err)
				}
			}
			dispatch()
			held := submission()
			if len(held) != 1 || held[0].Recipient != holdRecipient(taskID) {
				t.Fatalf("等接回期间的成果提醒应暂存一条: %+v", held)
			}
			entry := "sLead:" + strconv.FormatUint(held[0].Event.Cursor, 10)
			conn, frames := dialShutdownDaemon(t, a, machine, to, nil, wire.CapMemberEventsV1, wire.CapTermDeliverJoinV1)
			check("新版接入、还没报健康", actionStateActive, 0)
			sendHealthyFrame(t, conn, to)
			resumed := expectResumed(t, frames, []string{"sLead", "sMember"})
			check("已发出接回", actionStateActive, 0)
			sendSessionStarted(t, conn, resumed, "sLead", "sMember")
			waitFor(t, func() bool { return mustResumeRecord(t, a, "sLead").Result == "ok" }, "host was not resumed")
			check("接回后", actionStateActive, 0)
			a.log = zaptest.NewLogger(t)
			dispatch()
			lead, _ := a.sessions.Get("sLead")
			t.Logf("DBG rows=%+v lead=%s/%v/%v pending=%d", submission(), lead.Phase, lead.Running, lead.TUI, len(a.memberQueue.pending))
			var notice wire.MemberNotice
			frames.wait(t, func(f wire.Frame) bool {
				return f.Type == wire.TypeMemberNotice && f.Decode(&notice) == nil && notice.SessionID == "sLead" &&
					slices.ContainsFunc(notice.Entries, func(e wire.MemberNoticeEntry) bool { return e.ID == entry })
			}, 5*time.Second)
			writeDaemonFrame(t, conn, mustFrame(t, wire.TypeMemberNoticeReceipt, wire.MemberNoticeReceipt{SessionID: "sLead", NoticeID: notice.NoticeID, Generation: notice.Generation, Status: "injected"}))
			waitFor(t, func() bool { return len(submission()) == 0 }, "submission notice was not settled")
			dispatch()
			if again := submission(); len(again) != 0 {
				t.Fatalf("主持应只收到一次: %+v", again)
			}
			entries, err := a.dossier.ListLogTail(ctx, "userA", taskID, 50)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if strings.Contains(entry.Body, "没人主持") {
					t.Fatalf("状态记录里出现过没人主持: %s", entry.Body)
				}
			}
			member, _ = a.sessions.Get("sMember")
			if got := a.memberRecipient(member); got != "sLead" {
				t.Fatalf("接回后的成员提醒应送到主持: %q", got)
			}
		})
	}
}
