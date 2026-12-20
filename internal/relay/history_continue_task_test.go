package relay

import (
	"context"
	"testing"
	"time"
)

func testContinueReopensTask(t *testing.T, codename string) {
	t.Helper()
	a := newTestApp()
	const owner, machine, sid = "xkg-continue", "m-xkg-continue", "s-xkg-continue"
	seedOwnedMachine(a, owner, machine, sid)
	ctx := context.Background()
	ended, history, created := time.Now().Add(-time.Hour).UTC(), time.Now().Add(-30*time.Minute).UTC(), time.Now().Add(-24*time.Hour).UTC()
	task := AgentTask{ID: "tk_xkg_continue", Owner: owner, MainSessionID: sid, Codename: codename, State: actionStateEnded, CreatedAt: created, UpdatedAt: ended, EndedAt: &ended, HistoryAt: &history, EndReason: taskEndSessionsEnded, EndNote: "previous end", EndedBy: "system"}
	if err := a.tasks.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	sessionMutationOK(a.sessions.SetTask(sid, task.ID, taskRoleMain))
	if _, _, err := a.sessions.DoneDurable(sid, "", true); err != nil {
		t.Fatal(err)
	}
	if got := a.reopenSessionAs(ctx, owner, sid, "", ""); got != "" {
		t.Fatalf("resume=%q", got)
	}
	got, ok, err := a.tasks.GetTask(ctx, task.ID)
	if err != nil || !ok {
		t.Fatalf("get=%v/%v", ok, err)
	}
	if got.EndedAt != nil || got.EndReason != "" || got.EndNote != "" || got.EndedBy != "" || got.State != actionStateActive {
		t.Fatalf("continued task still ended: %+v", got)
	}
	if got.MainSessionID != sid || !got.CreatedAt.Equal(created) || got.HistoryAt == nil || !got.HistoryAt.Equal(history) {
		t.Fatalf("continue replaced host or history dates: %+v", got)
	}
	if view := a.decorateSessionTask(nil, mustGetContinueSession(t, a, sid)).Task; view == nil || view.Ended {
		t.Fatal("fleet label still says ended")
	}
	if got := a.reopenSessionAs(ctx, owner, sid, "", ""); got != "resuming" {
		t.Fatalf("repeat=%q", got)
	}
}

func mustGetContinueSession(t *testing.T, a *App, sid string) Session {
	t.Helper()
	s, ok := a.sessions.Get(sid)
	if !ok {
		t.Fatal("session missing")
	}
	return s
}
func TestContinueReopensLightTask(t *testing.T)      { testContinueReopensTask(t, "") }
func TestContinueCodenameTaskKeepsHost(t *testing.T) { testContinueReopensTask(t, "XKG-CONTINUE") }
