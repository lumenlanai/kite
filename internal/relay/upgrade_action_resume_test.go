package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/lumenlanai/kite/internal/updatepolicy"
	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

func TestUpgradeNonTerminalConversationsK1(t *testing.T) {
	for _, tc := range []struct {
		name, agent, vendor          string
		advertisesResume, wantResume bool
		losesContext                 bool
	}{
		{name: "deepseek_rc4", agent: "deepseek", vendor: "deepseek-harness", wantResume: true},
		{name: "grok", agent: "grok", vendor: "grok", advertisesResume: true, wantResume: true},
		{name: "unsupported", agent: "grok", vendor: "grok"},
		{name: "context_not_saved", agent: "grok", vendor: "grok", advertisesResume: true, losesContext: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const machine, sid, owner = "m-k1", "s-k1", "userA"
			const from, to = "v0.43.0-rc.4", "v0.43.0-rc.5"
			ctx := context.Background()
			a := newTestApp()
			a.cfg.DaemonAutoupdate, a.cfg.DaemonVersion = true, to
			seedOwnedMachine(a, owner, machine, "")
			a.registry.SetDaemonVersion(machine, from, "")
			a.registry.SetUpgradeBlockers(machine, nil)
			started := wire.SessionStarted{SessionID: sid, MachineID: machine, Agent: tc.agent, Vendor: tc.vendor,
				Workspace: "~/work", StartedBy: owner, Transport: wire.SessionTransportACP}
			mustStartLegacySessionFixture(a.sessions, started)
			connect := func(version string, running, resumable []string) (*websocket.Conn, *daemonFrameLog, func()) {
				conn := openDaemonWS(t, a, machine)
				pong := make(chan struct{}, 1)
				conn.SetPongHandler(func(string) error {
					pong <- struct{}{}
					return nil
				})
				hello := wire.Hello{MachineID: machine, Version: version, HasRunningSessions: true,
					RunningSessions: running, ResumableSessions: resumable,
					Caps: []string{wire.CapAutoUpdate, wire.CapSessionUpgradeShutdown, wire.CapUpgradeStateInHeartbeat, wire.CapTermDeliverV2, wire.CapAgentACPV1},
					Agents: []wire.AgentInfo{{Name: tc.agent, Vendor: tc.vendor, Installed: true,
						Caps: &wire.AgentCaps{ACP: true, Resume: tc.advertisesResume}}}}
				writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHello, hello))
				writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHeartbeat, wire.Heartbeat{UpgradeBlockersKnown: true}))
				awaitRead := func() {
					t.Helper()
					if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)); err != nil {
						t.Fatal(err)
					}
					select {
					case <-pong:
					case <-time.After(5 * time.Second):
						t.Fatal("relay did not read through the upgrade frames")
					}
				}
				return conn, startDaemonFrameLog(conn), awaitRead
			}
			old, frames, _ := connect(from, []string{sid}, nil)
			first := frames.wait(t, func(f wire.Frame) bool {
				return f.Type == wire.TypeSessionUpgradeDrain || f.Type == wire.TypeDaemonUpgrade
			}, 5*time.Second)
			planned := a.openUpgradeShutdownRecords(machine)
			if tc.wantResume || tc.losesContext {
				var drain wire.SessionUpgradeDrain
				if first.Type != wire.TypeSessionUpgradeDrain || first.Decode(&drain) != nil || drain.SessionID != sid || !drain.Shutdown || len(planned) != 1 || planned[0].ID != sid {
					t.Fatalf("K1: resumable ACP missing from shutdown list: first=%s planned=%d", first.Type, len(planned))
				}
				writeDaemonFrame(t, old, mustFrame(t, wire.TypeSessionDone, wire.SessionDone{SessionID: sid, Code: wire.DSRErrorDaemonUpgrading, Resumable: tc.wantResume}))
				first = frames.wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeDaemonUpgrade }, 5*time.Second)
			} else if len(planned) != 0 {
				t.Fatalf("K1: unsupported ACP entered the shutdown list: %+v", planned)
			}
			var force wire.DaemonUpgrade
			if first.Type != wire.TypeDaemonUpgrade || first.Decode(&force) != nil || !force.Force || force.TargetVersion != to {
				t.Fatalf("K1: expected Force to %s, got %s %+v", to, first.Type, force)
			}
			_ = old.Close()
			// Model a full disconnect before the upgraded daemon reports its empty live set.
			for deadline := time.Now().Add(5 * time.Second); a.registry.OfflineSinceOf(machine).IsZero(); time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("old daemon did not disconnect")
				}
			}
			a.registry.mu.Lock()
			a.registry.machines[machine].OfflineSince = time.Now().Add(-2 * ghostFlapWindow)
			a.registry.mu.Unlock()
			var resumable []string
			if tc.wantResume {
				resumable = []string{sid}
			}
			conn, frames, awaitRead := connect(to, nil, resumable)
			sendHealthyFrame(t, conn, to)
			if tc.wantResume {
				frame := frames.wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeSessionResume }, 5*time.Second)
				var resume wire.SessionResume
				if frame.Decode(&resume) != nil || resume.SessionID != sid || resume.RequestID == "" {
					t.Fatalf("K1: expected the ACP resume request, got %+v", resume)
				}
				started.RequestID, started.RunID, started.AwaitReady = resume.RequestID, resume.RunID, true
				writeDaemonFrame(t, conn, mustFrame(t, wire.TypeSessionStarted, started))
				writeDaemonFrame(t, conn, mustFrame(t, wire.TypeSessionReady, wire.SessionReady{SessionID: sid, RunID: resume.RunID, RequestID: resume.RequestID}))
				notice := expectNotice(t, frames, sid, from)
				lead := agenttext.T(a.agentLocaleOf(sid), "upgrade.resumed_notice.lead.updated", agenttext.P{
					"from": from, "to": to, "at": planned[0].AutoUpgradeResume.DecidedAt.UTC().Format("2006-01-02 15:04:05"),
				})
				if !strings.HasPrefix(notice.Text, lead) || mustResumeRecord(t, a, sid).Result != "ok" {
					t.Fatalf("K1: restored ACP did not receive the updated notice: %q", notice.Text)
				}
				writeDaemonFrame(t, conn, mustFrame(t, wire.TypeTermDelivered, wire.TermDelivered{
					SessionID: sid, DeliveryID: notice.DeliveryID, Generation: notice.Generation, Outcome: wire.DeliverDelivered,
				}))
			}
			// Replay healthy on a subsequent hello. A restored conversation is now live.
			var live []string
			if tc.wantResume {
				live = []string{sid}
			}
			sendHealthyFrame(t, conn, to)
			// The read loop starts after hello reconciliation and handles healthy before
			// answering the ping. Replacing the link earlier can discard both inputs.
			awaitRead()
			conn, _, awaitRead = connect(to, live, nil)
			sendHealthyFrame(t, conn, to)
			awaitRead()
			a.sweepUpgradeShutdownLists(ctx, time.Now().Add(updatepolicy.UpgradeHealthBackstop+time.Second))
			center := testLocalNotificationCenter(t, a.notifyStore)
			failures := func() int {
				rows, err := center.List(ctx, owner, notify.CategorySession, "", 20)
				if err != nil {
					t.Fatal(err)
				}
				return len(slices.DeleteFunc(rows, func(row notify.Notification) bool {
					return row.Title != agenttext.T(a.agentLocaleOf(sid), "upgrade.resume_failed_title", nil)
				}))
			}
			wantNotices, wantFailures := 1, 0
			if !tc.wantResume {
				wantNotices, wantFailures = 0, 1
				for deadline := time.Now().Add(5 * time.Second); failures() == 0; time.Sleep(10 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatal("K1: missing upgrade failure notification for unsupported ACP")
					}
				}
			}
			a.sweepUpgradeShutdownLists(ctx, time.Now().Add(2*updatepolicy.UpgradeHealthBackstop))
			rows, err := a.deliveries.list(ctx, owner, sid, false)
			if err != nil {
				t.Fatal(err)
			}
			notices := slices.DeleteFunc(rows, func(row sessionDelivery) bool { return !strings.HasPrefix(row.DeliveryID, "upgrade-notice:"+sid+":") })
			if gotFailures := failures(); len(notices) != wantNotices || gotFailures != wantFailures {
				t.Fatalf("K1: updated notices=%d failure notices=%d, want %d/%d", len(notices), gotFailures, wantNotices, wantFailures)
			}
			resumes := a.audit.Query(AuditQuery{Kind: AuditSessionResume, MachineID: machine, SessionID: sid, Limit: 20})
			resumes = slices.DeleteFunc(resumes, func(entry AuditEntry) bool { return entry.Result != "ok" })
			if len(resumes) != wantNotices {
				t.Fatalf("K1: upgrade dispatched %d resume requests, want %d", len(resumes), wantNotices)
			}
			if !tc.wantResume {
				s, _ := a.sessions.Get(sid)
				if s.Running || s.EndedAt == nil || s.AutoUpgradeResume == nil || s.AutoUpgradeResume.Result != "failed" {
					t.Fatalf("K1: failed upgrade recovery did not settle the conversation: %+v", s)
				}
			}
		})
	}
}

// beginAutoUpgradeResumeForTest 造出「relay 重启前发起、还没落定」的待结算续接记录（生产里不再有人发起新的）。
func beginAutoUpgradeResumeForTest(s *SessionStore, id string) (bool, error) {
	return s.updateSession(id, sessionUpdateAutoUpgradeResume, func(next *Session) bool {
		if next.AutoUpgradeResume != nil || next.EndedAt == nil || next.Code != wire.DSRErrorDaemonUpgrading {
			return false
		}
		next.AutoUpgradeResume = &autoUpgradeResume{At: time.Now().UTC(), Result: "pending"}
		return true
	})
}

// 更新后不再替任何对话自动续接（行动主持 / 成员与普通对话同口径）：已结束的对话保持结束、由用户点「继续」；
// 旧版接入程序自行重挂出来的已结束对话（没有在途继续）收到 session.started 时，relay 让它被终结。
func TestUpgradeReconnectResumesActionConversations(t *testing.T) {
	// C16-b~e：升级关停名单 + 恢复（真实 hello / healthy 帧入口）。
	for _, scenario := range []string{"shutdown_mixed", "member_slot_full", "healthy_stable_target", "install_failed", "healthy_lost", "restart_midway", "reliable_ready", "rolled_back", "not_run", "resume_after_drain_not_run", "resume_after_drain_updated", "roster_write_retry"} {
		t.Run(scenario, func(t *testing.T) { runUpgradeShutdownResumeScenario(t, scenario) })
	}
	t.Run("partial_list_write", func(t *testing.T) {
		const machine, to = "m1", "v9.9.9"
		a := newTestApp()
		seedOwnedMachine(a, "userA", machine, "")
		ids := []string{"sSolo", "sWait"}
		for _, id := range ids {
			seedTUISession(t, a, machine, id, "claude-code")
			_, _, err := a.sessions.DoneDurable(id, wire.DSRErrorDaemonUpgrading, true)
			if err != nil {
				t.Fatal(err)
			}
			_, err = a.sessions.updateSession(id, sessionUpdateAutoUpgradeResume, func(s *Session) bool {
				now := time.Now().UTC()
				s.AutoUpgradeResume = &autoUpgradeResume{At: now, DecidedAt: now, Result: "planned", ListKey: machine + ":" + to, To: to, Kind: "solo",
					AttemptID: "attempt-partial", ListSize: 2, Owner: "auto", RunID: "run-partial"}
				return true
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		// A failed claim retries one heartbeat later: hold that timer and move the session clock past it.
		var elapsed atomic.Int64
		start := a.sessions.now()
		a.sessions.now = func() time.Time { return start.Add(time.Duration(elapsed.Load())) }
		heartbeatRetry := make(chan func(), 16)
		a.upgradeAfterFunc = func(delay time.Duration, run func()) *time.Timer {
			if delay == a.updatePolicy.Heartbeat {
				heartbeatRetry <- run
				timer := time.NewTimer(time.Hour)
				timer.Stop()
				return timer
			}
			return time.AfterFunc(delay, run)
		}
		var mu sync.Mutex
		var first, second string
		reject := true
		a.sessions.repo = shutdownResumeTestRepo{SessionRepo: a.sessions.repo, beforeUpdate: func(s Session, update sessionUpdate) error {
			mu.Lock()
			defer mu.Unlock()
			if update == sessionUpdateAutoUpgradeResume && s.AutoUpgradeResume.Result == "pending" && reject {
				if first == "" {
					first = s.ID
				} else if s.ID != first {
					second = s.ID
					return errors.New("second shutdown list update failed")
				}
			}
			return nil
		}}
		// The new version's healthy report ends the attempt the executor rebuilt from the list.
		conn, frames := dialShutdownDaemon(t, a, machine, to, nil)
		waitFor(t, func() bool { return a.currentUpgradeAttempt(machine) != nil }, "attempt was not rebuilt from the list")
		sendHealthyFrame(t, conn, to)
		waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return second != "" }, "second entry was never written")
		mu.Lock()
		firstID, secondID := first, second
		mu.Unlock()
		if mustResumeRecord(t, a, secondID).Result != "planned" || a.currentUpgradeAttempt(machine) == nil {
			t.Fatal("partial failure must leave the second entry planned and keep the attempt open")
		}
		if rec := mustResumeRecord(t, a, firstID); rec.Result != "pending" || rec.Code == "machine_upgrading" || !rec.At.IsZero() {
			t.Fatalf("first entry must wait without a resume attempt: %+v", rec)
		}
		mu.Lock()
		reject = false
		mu.Unlock()
		waitFor(t, func() bool { return len(heartbeatRetry) != 0 }, "no retry scheduled after the partial write")
		elapsed.Store(int64(a.updatePolicy.Heartbeat))
		for len(heartbeatRetry) != 0 {
			(<-heartbeatRetry)()
		}
		expectResumed(t, a, frames, ids)
		if a.upgradeScheduler.isDraining(machine) || upgradeShutdownForced(a, machine) {
			t.Fatal("retry must clear upgrade admission before dispatch")
		}
	})
	t.Run("legacy_planned_without_attempt_expires", func(t *testing.T) {
		const machine, to = "m1", "v9.9.9"
		a := newTestApp()
		seedOwnedMachine(a, "userA", machine, "")
		seedTUISession(t, a, machine, "s-legacy", "claude-code")
		if _, _, err := a.sessions.DoneDurable("s-legacy", wire.DSRErrorDaemonUpgrading, true); err != nil {
			t.Fatal(err)
		}
		if _, err := a.sessions.updateSession("s-legacy", sessionUpdateAutoUpgradeResume, func(s *Session) bool {
			now := time.Now().UTC()
			s.AutoUpgradeResume = &autoUpgradeResume{At: now, DecidedAt: now, Result: "planned", ListKey: machine + ":" + to, To: to, Kind: "solo"}
			return true
		}); err != nil {
			t.Fatal(err)
		}
		a.runUpgradeRound(machine, a.sessions.now())
		rec := mustResumeRecord(t, a, "s-legacy")
		if rec.Result != upgradeResumeExpired || rec.Code != "list_incomplete" || a.currentUpgradeAttempt(machine) != nil {
			t.Fatalf("legacy planned list without attemptId must expire: %+v attempt=%+v", rec, a.currentUpgradeAttempt(machine))
		}
	})
	for _, scenario := range []string{"host", "member", "ordinary", "already_attempted", "residual"} {
		t.Run(scenario, func(t *testing.T) {
			a := newTestApp()
			a.upgradeActionResumeConfirm = 300 * time.Millisecond
			seedOwnedMachine(a, "userA", "m1", "")
			seedCodenameTask(t, a, "升级续接")
			sid := "sLead"
			if scenario == "member" {
				sid = "sMember"
			} else if scenario == "ordinary" || scenario == "residual" {
				sid = "sOrdinary"
				seedTUISession(t, a, "m1", sid, "claude-code")
			}
			token, err := a.authn.(*memAuthn).IssueOwnedChecked("m1", "userA", MachineScope{})
			if err != nil {
				t.Fatal(err)
			}
			router := gin.New()
			router.GET("/v1/daemon/connect", a.handleDaemonConnect)
			server := httptest.NewServer(router)
			defer server.Close()
			connect := func(afterUpgrade bool) *websocket.Conn {
				conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/daemon/connect", http.Header{"Authorization": []string{"Bearer " + token.Token}})
				if err != nil {
					t.Fatal(err)
				}
				running := []string{"sLead", "sMember"}
				if scenario == "ordinary" || scenario == "residual" {
					running = append(running, sid)
				}
				if afterUpgrade {
					kept := running[:0]
					for _, id := range running {
						if id != sid {
							kept = append(kept, id)
						}
					}
					running = kept
				}
				resumable := []string(nil)
				if afterUpgrade {
					resumable = []string{sid}
				}
				hello, _ := wire.NewFrame(wire.TypeHello, wire.Hello{MachineID: "m1", Hostname: "test", RunningSessions: running, HasRunningSessions: true, ResumableSessions: resumable})
				if err := conn.WriteJSON(hello); err != nil {
					t.Fatal(err)
				}
				return conn
			}
			conn := connect(false)
			done, _ := wire.NewFrame(wire.TypeSessionDone, wire.SessionDone{SessionID: sid, Code: wire.DSRErrorDaemonUpgrading, Resumable: true})
			if err := conn.WriteJSON(done); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if s, ok := a.sessions.Get(sid); ok && s.EndedAt != nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if s, ok := a.sessions.Get(sid); !ok || s.EndedAt == nil {
				t.Fatal("upgrade done not persisted")
			}
			if scenario == "already_attempted" {
				if ok, err := beginAutoUpgradeResumeForTest(a.sessions, sid); err != nil || !ok {
					t.Fatalf("claim: %v %v", ok, err)
				}
			}
			_ = conn.Close()
			conn = connect(true)
			defer conn.Close()
			if scenario == "residual" {
				started, _ := wire.NewFrame(wire.TypeSessionStarted, wire.SessionStarted{SessionID: sid, MachineID: "m1", Agent: "claude", Vendor: "claude-code", StartedBy: "userA", TUI: true})
				if err := conn.WriteJSON(started); err != nil {
					t.Fatal(err)
				}
			}
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			gotResume, gotKill := false, false
			for !gotKill {
				var frame wire.Frame
				if err := conn.ReadJSON(&frame); err != nil {
					break
				}
				switch frame.Type {
				case wire.TypeSessionResume:
					var resume wire.SessionResume
					gotResume = gotResume || frame.Decode(&resume) == nil && resume.SessionID == sid
				case wire.TypeSessionKill:
					var kill wire.SessionKill
					gotKill = frame.Decode(&kill) == nil && kill.SessionID == sid
				}
			}
			if gotResume {
				t.Fatal("更新后不该替对话发起续接")
			}
			if gotKill != (scenario == "residual") {
				t.Fatalf("残留对话的 kill sent=%v scenario=%s", gotKill, scenario)
			}
			s, ok := a.sessions.Get(sid)
			if !ok || s.EndedAt == nil || s.Code != wire.DSRErrorDaemonUpgrading {
				t.Fatalf("对话应保持已结束、留给用户点继续: %+v", s)
			}
			if scenario != "already_attempted" && s.AutoUpgradeResume != nil {
				t.Fatalf("不该再登记自动续接: %+v", s.AutoUpgradeResume)
			}
		})
	}
	for _, item := range []struct {
		code, zh, en string
	}{
		{"machine_offline", "电脑已离线，请等电脑上线后打开对话手动继续。", "The computer is offline. Once it is back online, open the conversation to resume it manually."},
		{"machine_upgrading", "电脑仍在更新，请等更新完成后打开对话手动继续。", "The computer is still updating. Once it finishes, open the conversation to resume it manually."},
		{"execution_denied", "当前账号无法运行这个对话，请打开对话查看后手动继续。", "The current account cannot run this conversation. Open it to review and resume it manually."},
		{"not_resumable", "这个对话暂时无法继续，请打开对话查看详情。", "This conversation cannot be resumed right now. Open it for details."},
		{"not_found", "找不到这个对话，请打开云鸢查看会话记录。", "The conversation could not be found. Open Kite to check the session history."},
		{"session_not_ended", "这个对话的状态已经改变，请打开对话查看。", "The conversation's state has changed. Open it to check its status."},
		{"lifecycle_converging", "对话上一次结束还在处理中，请稍后打开对话手动继续。", "The previous conversation ending is still being processed. Try resuming it manually later."},
		{"workspace_jail_unavailable", "暂时无法确认工作目录的访问权限，请打开对话查看后手动继续。", "Access to the working directory cannot be confirmed. Open the conversation to review and resume it manually."},
		{"resume_unconfirmed", "暂时无法确认对话是否已继续，请打开对话查看。", "We could not confirm whether the conversation resumed. Open it to check."},
		{"unknown_failure_code", "请打开对话手动继续。", "Open the conversation to resume it manually."},
	} {
		for _, locale := range []string{"zh", "en"} {
			t.Run("notification/"+locale+"/"+item.code, func(t *testing.T) {
				a := newTestApp()
				a.sessions.SetLocaleResolver(func(string) string { return locale })
				seedOwnedMachine(a, "userA", "m1", "")
				seedCodenameTask(t, a, "续接提醒")
				if changed, _, err := a.sessions.DoneDurable("sLead", wire.DSRErrorDaemonUpgrading, true); err != nil || !changed {
					t.Fatalf("end: changed=%v err=%v", changed, err)
				}
				if claimed, err := beginAutoUpgradeResumeForTest(a.sessions, "sLead"); err != nil || !claimed {
					t.Fatalf("claim: claimed=%v err=%v", claimed, err)
				}
				a.finishUpgradeActionResume("sLead", "failed", item.code)
				rows, err := testLocalNotificationCenter(t, a.notifyStore).List(context.Background(), "userA", notify.CategorySession, "", 20)
				if err != nil {
					t.Fatal(err)
				}
				var found *notify.Notification
				for i := range rows {
					if rows[i].Type == TypeUpgradeWaiting {
						found = &rows[i]
					}
				}
				if found == nil {
					t.Fatal("missing failure notification")
					return
				}
				want := item.zh
				if locale == "en" {
					want = item.en
				}
				if found.Body != want || strings.Contains(found.Body, item.code) {
					t.Fatalf("body = %q, want %q", found.Body, want)
				}
				var payload struct {
					Reason string `json:"reason"`
				}
				if err := json.Unmarshal(found.Payload, &payload); err != nil || payload.Reason != item.code {
					t.Fatalf("payload = %s, err=%v", found.Payload, err)
				}
			})
		}
	}
}

type shutdownResumeTestRepo struct {
	SessionRepo
	beforeUpdate func(Session, sessionUpdate) error
}

func (r shutdownResumeTestRepo) UpdateSession(s Session, update sessionUpdate) error {
	if err := r.beforeUpdate(s, update); err != nil {
		return err
	}
	return r.SessionRepo.UpdateSession(s, update)
}

// runUpgradeShutdownResumeScenario 覆盖 C16-b~e：新版健康、兜底、中途重启、回滚、目标被撤
// 五种结局的恢复行为；入口是真实的 hello / healthy 帧。
type upgradeRosterFailOnceRepo struct {
	SessionRepo
	leadClaims atomic.Int32
}

// Only the claim (planned → pending, no attempt time yet) counts; stamping the attempt time when
// admission reopens is a separate write.
func (r *upgradeRosterFailOnceRepo) UpdateSession(row Session, update sessionUpdate) error {
	if update == sessionUpdateAutoUpgradeResume && row.ID == "sLead" && row.AutoUpgradeResume.Result == "pending" &&
		row.AutoUpgradeResume.At.IsZero() && r.leadClaims.Add(1) == 1 {
		return errors.New("roster write failed")
	}
	return r.SessionRepo.UpdateSession(row, update)
}

func runUpgradeShutdownResumeScenario(t *testing.T, scenario string) {
	a := newTestApp()
	var elapsed atomic.Int64
	roster := &upgradeRosterFailOnceRepo{SessionRepo: a.sessions.repo}
	heartbeatRetry := make(chan func(), 4)
	if scenario == "roster_write_retry" {
		start := a.sessions.now()
		a.sessions.now = func() time.Time { return start.Add(time.Duration(elapsed.Load())) }
		a.sessions.repo = roster
		a.upgradeAfterFunc = func(delay time.Duration, run func()) *time.Timer {
			if delay == 20*time.Second {
				heartbeatRetry <- run
				timer := time.NewTimer(time.Hour)
				timer.Stop()
				return timer
			}
			return time.AfterFunc(delay, run)
		}
	}
	a.upgradeActionResumeConfirm = 600 * time.Millisecond
	const machine, from, to = "m1", "v0.1.0", "v9.9.9"
	a.cfg.DaemonAutoupdate = true
	a.cfg.DaemonVersion = to
	oldDaemon := seedOwnedMachine(a, "userA", machine, "")
	a.registry.SetDaemonVersion(machine, from, "")
	ctx := context.Background()
	taskID := seedCodenameTask(t, a, "升级关停")
	task, _ := a.taskOf(taskID)
	loadBefore, err := a.actionLoad(ctx, task, "")
	if err != nil || loadBefore.Total() != 1 {
		t.Fatalf("member load before shutdown = %+v, err %v", loadBefore, err)
	}
	seedTUISession(t, a, machine, "sSolo", "codex")
	seedTUISession(t, a, machine, "sWait", "claude-code")
	for _, id := range []string{"sLead", "sWait"} {
		if _, _, err := a.sessions.transitionPhase(id, phaseTurnStarted, "", "gen-"+id, nil); err != nil {
			t.Fatalf("%s turn: %v", id, err)
		}
	}
	a.sessions.SetBlocked("sWait", true, "request_user_input")
	a.registry.SetUpgradeBlockers(machine, nil)
	// The executor round builds the list and sends the shutdown frames; Force waits for the sessions.
	a.upgradeScheduler.observeReconnect(machine, wire.Hello{Version: from, Caps: []string{wire.CapAutoUpdate, wire.CapSessionUpgradeShutdown, wire.CapUpgradeStateInHeartbeat}})
	a.runUpgradeRound(machine, a.sessions.now())
	if !a.sessions.hasUpgradeShutdownWork() {
		t.Fatal("关停名单没有建立")
	}
	records := a.openUpgradeShutdownRecords(machine)
	byID := map[string]Session{}
	for _, record := range records {
		byID[record.ID] = record
	}
	want := map[string][2]string{"sLead": {"host", "interrupted"}, "sSolo": {"solo", "idle"}, "sWait": {"solo", "waiting"}, "sMember": {"member", "idle"}}
	if len(records) != len(want) {
		t.Fatalf("shutdown list = %d, want %d", len(records), len(want))
	}
	for id, exp := range want {
		if rec := byID[id].AutoUpgradeResume; rec == nil || rec.Kind != exp[0] || rec.State != exp[1] {
			t.Fatalf("%s record = %+v", id, rec)
		}
	}
	host := byID["sLead"].AutoUpgradeResume
	if len(host.Members) != 1 || host.Members[0].SessionID != "sMember" || host.Members[0].Lane != "J" {
		t.Fatalf("host members = %+v", host.Members)
	}
	decidedAt := host.DecidedAt
	for _, id := range []string{"sLead", "sMember", "sSolo", "sWait"} {
		if _, _, err := a.sessions.DoneDurable(id, wire.DSRErrorDaemonUpgrading, true); err != nil {
			t.Fatalf("done %s: %v", id, err)
		}
	}
	ids := []string{"sLead", "sSolo", "sWait", "sMember"}
	// RC-FLK: the hook holds the executor until this batch of resumes has finished, so a
	// resume started before the finished attempt's drain is cleared is refused every time.
	holdResumes := func() { a.shutdownResumesStartedHook = func(_ string, wait func()) { wait() } }
	noRefusedResume := func() {
		t.Helper()
		for _, id := range ids {
			if rec := mustResumeRecord(t, a, id); rec.Code == "machine_upgrading" {
				t.Fatalf("%s resume was refused by the finished attempt's drain: %+v", id, rec)
			}
		}
	}
	switch scenario {
	case "roster_write_retry":
		conn, frames := dialShutdownDaemon(t, a, machine, to, nil)
		waitFor(t, func() bool { m, _ := a.registry.Get(machine); return m.UpgradeBlockersKnown }, "healthy connector heartbeat not observed")
		waitUpgradeExecutorIdle(t, a, machine)
		a.upgradeScheduler.cancelRetry(machine)
		sendHealthyFrame(t, conn, to)
		waitFor(t, func() bool { return roster.leadClaims.Load() != 0 }, "healthy report did not try to claim the roster")
		waitUpgradeExecutorIdle(t, a, machine)
		if got := roster.leadClaims.Load(); got != 1 {
			t.Fatalf("roster claims before the next heartbeat = %d, want 1", got)
		}
		elapsed.Store(int64(20*time.Second - time.Millisecond))
		a.sweepUpgradeShutdownLists(t.Context(), a.sessions.now())
		waitUpgradeExecutorIdle(t, a, machine)
		if got := roster.leadClaims.Load(); got != 1 {
			t.Fatalf("roster claims before the next heartbeat = %d, want 1", got)
		}
		var retry func()
		select {
		case retry = <-heartbeatRetry:
		default:
			t.Fatal("no retry scheduled one heartbeat after the failed claim")
		}
		elapsed.Store(int64(20 * time.Second))
		retry()
		expectResumed(t, a, frames, []string{"sLead"})
		if got := roster.leadClaims.Load(); got != 2 {
			t.Fatalf("roster claims after the next heartbeat = %d, want 2", got)
		}
	case "member_slot_full":
		const otherMachine = "m2"
		seedOwnedMachine(a, "userA", otherMachine, "")
		a.sessions.NoteDispatch("sOtherMember", sessionDispatch{BySession: "sLead", TaskID: taskID, TaskRole: taskRoleMember})
		seedTUISession(t, a, otherMachine, "sOtherMember", "claude-code")
		if err := a.actionGrants.setLimit(ctx, taskID, task.Owner, 1, task.Owner); err != nil {
			t.Fatal(err)
		}
		conn, frames := dialShutdownDaemon(t, a, machine, to, nil)
		sendHealthyFrame(t, conn, to)
		expectResumed(t, a, frames, []string{"sLead", "sSolo", "sWait"})
		for deadline := time.Now().Add(time.Second); ; time.Sleep(10 * time.Millisecond) {
			rec := mustResumeRecord(t, a, "sMember")
			if rec.Result == "failed" && rec.Code == codeActionConcurrencyFull {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("full member slot must block resume: %+v", rec)
			}
		}
		frames.mu.Lock()
		var memberFrame bool
		for _, frame := range frames.frames {
			var resume wire.SessionResume
			if frame.Type == wire.TypeSessionResume && frame.Decode(&resume) == nil && resume.SessionID == "sMember" {
				memberFrame = true
			}
		}
		frames.mu.Unlock()
		if memberFrame {
			t.Fatal("member received a resume frame with a full slot")
		}
		out, err := a.workbenchMachineToolCall(ctx, task.Owner, "user", sessiontools.GetMachineUpdateStatus, json.RawMessage(`{"machineId":"m1"}`))
		if err != nil {
			t.Fatal(err)
		}
		plan := out.(map[string]any)["resumePlan"].([]map[string]any)
		member, lead := false, false
		for _, row := range plan {
			switch row["sessionId"] {
			case "sMember":
				member = row["result"] == "failed" && row["code"] == codeActionConcurrencyFull
			case "sLead":
				lead = row["result"] == upgradeResumePending || row["result"] == "ok"
			}
		}
		if !member || !lead {
			t.Fatalf("resumePlan must show the member failure and host recovery: %+v", plan)
		}
	case "shutdown_mixed", "healthy_stable_target":
		conn, frames := dialShutdownDaemon(t, a, machine, to, nil)
		reported := to
		if scenario == "healthy_stable_target" {
			reported = to + "-rc1"
		}
		sendHealthyFrame(t, conn, reported)
		resumed := expectResumed(t, a, frames, ids)
		for _, id := range ids {
			noticeID := "upgrade-notice:" + id + ":" + strconv.FormatInt(decidedAt.UnixMilli(), 10)
			for deadline := time.Now().Add(time.Second); ; time.Sleep(10 * time.Millisecond) {
				queued, err := a.deliveries.lookup(context.Background(), "userA", id, noticeID)
				if err == nil && queued.State == "inflight" {
					if queued.Reason != wire.WaitStart || queued.Outcome != wire.DeliverWaiting || queued.Source != "resume" {
						t.Fatalf("%s: notice must be waiting for startup with resume source: %+v", id, queued)
					}
					break
				}
				if err != nil && !errors.Is(err, sql.ErrNoRows) || !time.Now().Before(deadline) {
					t.Fatalf("%s: notice must be queued before session.started: %+v (lookup: %v)", id, queued, err)
				}
			}
			started := wire.SessionStarted{SessionID: id, RunID: resumed[id].RunID, MachineID: machine, Agent: "claude", Vendor: "claude-code", TUI: true, StartedBy: "userA", AwaitReady: true}
			writeDaemonFrame(t, conn, mustFrame(t, wire.TypeSessionStarted, started))
			writeDaemonFrame(t, conn, mustFrame(t, wire.TypeSessionReady, wire.SessionReady{SessionID: id, RunID: resumed[id].RunID}))
		}
		for _, id := range ids {
			notice := expectNotice(t, frames, id, from)
			if !strings.Contains(notice.Text, to) || (id == "sLead" && (!strings.Contains(notice.Text, "sMember") || !strings.Contains(notice.Text, "J"))) {
				t.Fatalf("%s notice = %q", id, notice.Text)
			}
			rows, err := a.deliveries.list(context.Background(), "userA", id, false)
			if err != nil {
				t.Fatal(err)
			}
			notices := slices.DeleteFunc(rows, func(row sessionDelivery) bool {
				return !strings.HasPrefix(row.DeliveryID, "upgrade-notice:"+id+":")
			})
			if len(notices) != 1 {
				t.Fatalf("%s: notice deliveries = %d, want exactly one", id, len(notices))
			}
		}
		for deadline := time.Now().Add(time.Second); ; time.Sleep(10 * time.Millisecond) {
			reservation, found, err := a.actionGrants.reservationOf(ctx, "sMember")
			if err != nil {
				t.Fatal(err)
			}
			if found && reservation.State == reservationConsumed && mustResumeRecord(t, a, "sMember").Result == "ok" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("member recovery did not consume its slot: %+v", reservation)
			}
		}
		loadAfter, err := a.actionLoad(ctx, task, "")
		if err != nil || loadAfter != loadBefore {
			t.Fatalf("member load changed after recovery: before=%+v after=%+v err=%v", loadBefore, loadAfter, err)
		}
	case "install_failed":
		conn, frames := dialShutdownDaemon(t, a, machine, from, nil)
		frames.wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeDaemonUpgrade }, time.Second)
		status := func(event, detail string) {
			writeDaemonFrame(t, conn, mustFrame(t, wire.TypeDaemonUpgradeStatus, wire.DaemonUpgradeStatus{TargetVersion: to, Event: event, Level: "warn", Detail: detail}))
		}
		status(wire.UpgradeEventDeltaFallback, "delta_disabled")
		status(wire.UpgradeEventPackFallback, "pack_missing")
		waitDaemonUpgradeDetail(t, a, machine, "pack_missing")
		if rec := mustResumeRecord(t, a, "sLead"); rec.Result != upgradeResumePlanned || !upgradeShutdownForced(a, machine) {
			t.Fatalf("C3: fallback ended the shutdown attempt: %+v", rec)
		}
		status("binary-fetch-failed", "download failed")
		status("download-retry-wait", "更新下载未完成，稍后自动再试")
		expectResumed(t, a, frames, ids)
		waitDaemonUpgradeDetail(t, a, machine, "更新下载未完成，稍后自动再试")
		if rec := mustResumeRecord(t, a, "sLead"); rec.Outcome != upgradeOutcomeNotRun {
			t.Fatalf("failed install left list open: %+v", rec)
		}
		if upgradeShutdownForced(a, machine) {
			t.Fatal("failed install left shutdown force set")
		}
		if delay := a.upgradeBackoff.remaining(machine, to, time.Now()); delay <= 9*time.Minute {
			t.Fatalf("C2: failed continued Force left only %s of backoff", delay)
		}
	case "healthy_lost":
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		_, frames := dialShutdownDaemon(t, a, machine, to+"-rc1", nil)
		a.registry.mu.Lock()
		a.registry.machines[machine].ConnectedAt = time.Now().Add(-updatepolicy.UpgradeHealthBackstop - time.Second)
		a.registry.mu.Unlock()
		a.startLoops(ctx, loopPhase("main.runUpgradeShutdownSweeper"))
		expectResumed(t, a, frames, ids)
		if rec := mustResumeRecord(t, a, "sLead"); rec.Result != upgradeResumePending {
			t.Fatalf("registered sweeper did not recover: %+v", rec)
		}
		// The failure notice follows the timeout's lifecycle effects, if any.
		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if seen, err := a.notifyStore.MarkReadByDedupe(ctx, "userA", "kite:auto-upgrade-resume-failed:sLead"); seen {
				break
			} else if err != nil || time.Now().After(deadline) {
				t.Fatalf("T4: did not observe the resume timeout notice: %v", err)
			}
		}
		s, _ := a.sessions.Get("sLead")
		if rec := s.AutoUpgradeResume; rec == nil || rec.Result != "failed" || rec.Code != "resume_unconfirmed" || s.EndedAt != nil || !s.Running {
			t.Fatalf("T4: timeout must leave sLead running: result=%+v ended=%v running=%v", rec, s.EndedAt, s.Running)
		}
		// A marker on the same ordered socket proves all preceding commands have arrived.
		if err := a.hub.SendToDaemonChecked(machine, wire.Frame{Type: wire.TypeHeartbeat}); err != nil {
			t.Fatal(err)
		}
		frame := frames.wait(t, func(f wire.Frame) bool {
			var target wire.SessionStop
			return f.Type == wire.TypeHeartbeat || (f.Type == wire.TypeSessionKill || f.Type == wire.TypeSessionStop) &&
				f.Decode(&target) == nil && target.SessionID == "sLead"
		}, time.Second)
		if frame.Type != wire.TypeHeartbeat {
			t.Fatalf("T4: resume timeout sent %s for sLead", frame.Type)
		}
	case "restart_midway":
		isForce := func(f wire.Frame) bool {
			var up wire.DaemonUpgrade
			return f.Type == wire.TypeDaemonUpgrade && f.Decode(&up) == nil && up.Force && up.TargetVersion == to
		}
		noFurtherForce := func(frames *daemonFrameLog) {
			t.Helper()
			waitUpgradeExecutorIdle(t, a, machine)
			time.Sleep(300 * time.Millisecond)
			frames.mu.Lock()
			again := slices.ContainsFunc(frames.frames, isForce)
			frames.mu.Unlock()
			if again {
				t.Fatal("a forced attempt sent Force again") // D-UPD ruling 1 (I1)
			}
		}
		for i := range 2 {
			a.upgradeBackoff.mark(machine, to, time.Now().Add(-upgradeDispatchBackoff))
			var frames *daemonFrameLog
			if i == 0 {
				// The list continues on the replacement's first heartbeat with known
				// blockers, not on its hello: a release job only the heartbeat shows must not be cut off.
				conn := openDaemonWS(t, a, machine)
				writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHello, wire.Hello{
					MachineID: machine, Hostname: "test", Version: from,
					Caps:               []string{wire.CapAutoUpdate, wire.CapSessionUpgradeShutdown, wire.CapUpgradeStateInHeartbeat, wire.CapTermDeliverV2},
					HasRunningSessions: true, ResumableSessions: ids,
				}))
				frames = startDaemonFrameLog(conn)
				waitFor(t, func() bool { c, ok := a.upgradeScheduler.candidate(machine); return ok && c.Version == from }, "replacement hello was not observed")
				time.Sleep(300 * time.Millisecond)
				frames.mu.Lock()
				early := slices.ContainsFunc(frames.frames, isForce)
				frames.mu.Unlock()
				if early {
					t.Fatal("shutdown list continued before the replacement reported its blockers")
				}
				writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHeartbeat, wire.Heartbeat{UpgradeBlockersKnown: true}))
				frames.wait(t, isForce, 5*time.Second) // D-UPD 2.2: the first known heartbeat sends Force
			} else {
				_, frames = dialShutdownDaemon(t, a, machine, from, nil)
				waitFor(t, func() bool { m, _ := a.registry.Get(machine); return m.UpgradeBlockersKnown }, "second replacement heartbeat was not applied")
			}
			noFurtherForce(frames) // exactly one Force on the first reconnect, none on the second
			if rec := mustResumeRecord(t, a, "sLead"); rec.Result != upgradeResumePlanned {
				t.Fatalf("midway restart should keep the list planned: %+v", rec)
			}
		}
		conn, frames := dialShutdownDaemon(t, a, machine, to, nil)
		sendHealthyFrame(t, conn, to)
		sendHealthyFrame(t, conn, to)
		got := expectResumed(t, a, frames, ids)
		sendSessionStarted(t, conn, got, ids...)
		time.Sleep(300 * time.Millisecond)
		for _, id := range ids {
			if rec := mustResumeRecord(t, a, id); rec.Result != "ok" {
				t.Fatalf("%s resume result=%s", id, rec.Result)
			}
		}
		rows, err := a.deliveries.list(context.Background(), "userA", "sLead", false)
		if err != nil {
			t.Fatal(err)
		}
		notices := 0
		for _, row := range rows {
			if strings.HasPrefix(row.DeliveryID, "upgrade-notice:sLead:") {
				notices++
			}
		}
		if notices != 1 {
			t.Fatalf("host notices = %d, want exactly one", notices)
		}
	case "reliable_ready":
		a.upgradeActionResumeConfirm = 300 * time.Millisecond
		conn, frames := dialShutdownDaemon(t, a, machine, to, nil)
		a.registry.ApplyReportedAgents(machine, []AgentInfo{{Name: "claude", Vendor: "claude-code", Installed: true, State: AgentIdle, RunIDEcho: true}}, MachineScope{})
		sendHealthyFrame(t, conn, to)
		expectResumed(t, a, frames, ids)
		const sid = "sLead"
		s, ok := a.sessions.Get(sid)
		if !ok || s.RunID == "" || s.PhaseLegacy {
			t.Fatalf("reopen did not establish a RunID-enabled lifecycle: %+v", s)
		}
		ctx := context.Background()
		started := wire.SessionStarted{SessionID: sid, MachineID: machine, RunID: s.RunID,
			Agent: s.Agent, Vendor: s.Vendor, Workspace: s.Workspace, TUI: true, StartedBy: "userA", AwaitReady: true}
		inbox := TerminalInboxEvent{MachineID: machine, SessionID: sid, DeliveryID: "reliable-upgrade-started",
			Type: wire.TypeSessionStarted, Frame: mustFrame(t, wire.TypeSessionStarted, started), ReceivedAt: time.Now().UTC()}
		if err := a.applyReliableSessionStarted(ctx, inbox); err != nil {
			t.Fatal(err)
		}
		if _, registered, err := a.sessions.EventByDelivery(sid, "reliable-upgrade-started"); err != nil || !registered {
			t.Fatalf("reliable started not persisted: registered=%v err=%v", registered, err)
		}
		pending := mustResumeRecord(t, a, sid)
		if pending.Result != upgradeResumePending {
			t.Fatalf("before ready: %+v, want pending", pending)
		}
		if err := a.applySessionReady(machine, wire.SessionReady{SessionID: sid, RunID: s.RunID}); err != nil {
			t.Fatal(err)
		}
		if record := mustResumeRecord(t, a, sid); record.Result != "ok" {
			t.Errorf("after ready: %+v, want ok", record)
		}
		deadline := pending.At.Add(a.upgradeActionResumeConfirm)
		time.Sleep(time.Until(deadline))
		record := mustResumeRecord(t, a, sid)
		for record.Result == upgradeResumePending && time.Now().Before(deadline.Add(time.Second)) {
			time.Sleep(10 * time.Millisecond)
			record = mustResumeRecord(t, a, sid)
		}
		if record.Result != "ok" {
			t.Fatalf("after confirmation window: %+v, want ok", record)
		}
		rows, err := testLocalNotificationCenter(t, a.notifyStore).List(ctx, "userA", notify.CategorySession, "", 20)
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(rows, func(row notify.Notification) bool { return row.DedupeKey == "kite:auto-upgrade-resume-failed:"+sid }) {
			t.Fatal("successful upgrade resume emitted a failure notice")
		}
	case "rolled_back":
		_, frames := dialShutdownDaemon(t, a, machine, from, []string{to})
		a.sweepUpgradeShutdownLists(context.Background(), time.Now().Add(updatepolicy.UpgradeHealthBackstop+time.Second))
		expectResumed(t, a, frames, ids)
		// D-UPD 2.2: a target this computer marked as bad ends the attempt as not run.
		if rec := mustResumeRecord(t, a, "sLead"); rec.Outcome != "not_run" {
			t.Fatalf("outcome = %q, want not_run", rec.Outcome)
		}
	case "resume_after_drain_not_run":
		// The fleet target moved on while the list was open, so the attempt ends as not run.
		holdResumes()
		a.cfg.DaemonVersion, a.cfg.DaemonManualVersion = "v9.9.8", "v9.9.8"
		_, frames := dialShutdownDaemon(t, a, machine, from, nil)
		a.sweepUpgradeShutdownLists(context.Background(), time.Now().Add(updatepolicy.UpgradeHealthBackstop+time.Second))
		expectResumed(t, a, frames, ids)
		if rec := mustResumeRecord(t, a, "sLead"); rec.Outcome != upgradeOutcomeNotRun {
			t.Fatalf("outcome = %q, want not_run", rec.Outcome)
		}
		noRefusedResume()
		if slices.ContainsFunc(collectDaemonFrames(oldDaemon), func(f wire.Frame) bool { return f.Type == wire.TypeSessionResume }) {
			t.Fatal("a resume was sent to the previous daemon connection")
		}
	case "resume_after_drain_updated":
		// The first round on the new connection is already past the health backstop, so it
		// settles the list while this attempt's drain is still set.
		holdResumes()
		a.afterDaemonAdmissionPublished = func(string) {
			a.registry.mu.Lock()
			a.registry.machines[machine].ConnectedAt = time.Now().Add(-updatepolicy.UpgradeHealthBackstop - time.Second)
			a.registry.mu.Unlock()
		}
		_, frames := dialShutdownDaemon(t, a, machine, to+"-rc1", nil)
		expectResumed(t, a, frames, ids)
		if rec := mustResumeRecord(t, a, "sLead"); rec.Outcome != upgradeOutcomeUpdated {
			t.Fatalf("outcome = %q, want updated", rec.Outcome)
		}
		noRefusedResume()
	case "not_run":
		a.cfg.DaemonVersion = ""
		_, frames := dialShutdownDaemon(t, a, machine, from, nil)
		// The seeded daemon has the same version. A heartbeat from the replacement
		// proves its read loop opened after hello reconciliation.
		waitFor(t, func() bool {
			conn, ok := a.hub.DaemonConn(machine)
			return ok && conn != oldDaemon && conn.shutdownContinued.Load()
		}, "replacement daemon did not process its first heartbeat")
		a.sweepUpgradeShutdownLists(context.Background(), time.Now().Add(updatepolicy.UpgradeHealthBackstop+time.Second))
		expectResumed(t, a, frames, ids)
		for _, id := range ids {
			if rec := mustResumeRecord(t, a, id); rec.Outcome != upgradeOutcomeNotRun {
				t.Fatalf("%s: outcome = %q, want not_run", id, rec.Outcome)
			}
		}
		for _, frame := range collectDaemonFrames(oldDaemon) {
			if frame.Type == wire.TypeSessionResume {
				t.Fatal("a resume was sent to the previous daemon connection")
			}
		}
	}
}
func dialShutdownDaemon(t *testing.T, a *App, machine, version string, failed []string) (*websocket.Conn, *daemonFrameLog) {
	t.Helper()
	prev, _ := a.hub.DaemonConn(machine)
	conn := openDaemonWS(t, a, machine)
	hello, _ := wire.NewFrame(wire.TypeHello, wire.Hello{
		MachineID: machine, Hostname: "test", Version: version, FailedVersions: failed,
		Caps:               []string{wire.CapAutoUpdate, wire.CapSessionUpgradeShutdown, wire.CapUpgradeStateInHeartbeat, wire.CapTermDeliverV2},
		HasRunningSessions: true, ResumableSessions: []string{"sLead", "sSolo", "sWait", "sMember"},
	})
	writeDaemonFrame(t, conn, hello)
	writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHeartbeat, wire.Heartbeat{UpgradeBlockersKnown: true}))
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		// The previous connection may report the same version: return only once this one is current and its heartbeat applied.
		current, ok := a.hub.DaemonConn(machine)
		if candidate, seen := a.upgradeScheduler.candidate(machine); seen && candidate.Version == version && ok && current != prev && current.shutdownContinued.Load() {
			return conn, startDaemonFrameLog(conn)
		}
	}
	t.Fatalf("connection with version %s did not become current", version)
	return nil, nil
}
func writeDaemonFrame(t *testing.T, conn *websocket.Conn, frame wire.Frame) {
	t.Helper()
	if err := conn.WriteJSON(frame); err != nil {
		t.Fatal(err)
	}
}
func sendHealthyFrame(t *testing.T, conn *websocket.Conn, version string) {
	frame, _ := wire.NewFrame(wire.TypeDaemonUpgradeStatus, wire.DaemonUpgradeStatus{Event: wire.UpgradeEventHealthy, TargetVersion: version})
	writeDaemonFrame(t, conn, frame)
}
func sendSessionStarted(t *testing.T, conn *websocket.Conn, resumed map[string]wire.SessionResume, ids ...string) {
	t.Helper()
	for _, id := range ids {
		frame, _ := wire.NewFrame(wire.TypeSessionStarted, wire.SessionStarted{SessionID: id, RunID: resumed[id].RunID, MachineID: "m1", Agent: "claude", Vendor: "claude-code", TUI: true, StartedBy: "userA"})
		writeDaemonFrame(t, conn, frame)
	}
}

// expectResumed 读完每个会话的一次 session.resume。
func expectResumed(t *testing.T, a *App, frames *daemonFrameLog, ids []string) map[string]wire.SessionResume {
	t.Helper()
	got := map[string]wire.SessionResume{}
	defer func() {
		if len(got) < len(ids) {
			for _, id := range []string{"sLead", "sSolo", "sWait", "sMember"} {
				if session, ok := a.sessions.Get(id); ok && session.AutoUpgradeResume != nil {
					rec := session.AutoUpgradeResume
					t.Logf("%s resume: Result=%q Code=%q", id, rec.Result, rec.Code)
				}
			}
		}
	}()
	for len(got) < len(ids) {
		frame := frames.wait(t, func(f wire.Frame) bool {
			var resume wire.SessionResume
			return f.Type == wire.TypeSessionResume && f.Decode(&resume) == nil && containsStr(ids, resume.SessionID)
		}, 5*time.Second)
		var resume wire.SessionResume
		if err := frame.Decode(&resume); err != nil {
			t.Fatal(err)
		}
		if _, duplicate := got[resume.SessionID]; duplicate {
			t.Fatalf("%s received two resume frames", resume.SessionID)
		}
		got[resume.SessionID] = resume
	}
	return got
}
func expectNotice(t *testing.T, frames *daemonFrameLog, id, from string) wire.TermDeliver {
	t.Helper()
	frame := frames.wait(t, func(f wire.Frame) bool {
		var deliver wire.TermDeliver
		return f.Type == wire.TypeTermDeliver && f.Decode(&deliver) == nil && deliver.SessionID == id && strings.Contains(deliver.Text, from)
	}, 5*time.Second)
	var deliver wire.TermDeliver
	if err := frame.Decode(&deliver); err != nil {
		t.Fatal(err)
	}
	return deliver
}
func mustResumeRecord(t *testing.T, a *App, id string) *autoUpgradeResume {
	t.Helper()
	s, ok := a.sessions.Get(id)
	if !ok || s.AutoUpgradeResume == nil {
		t.Fatalf("%s: no resume record", id)
	}
	return s.AutoUpgradeResume
}
