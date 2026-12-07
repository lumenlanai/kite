package relay

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestSessionSyncStateFollowsDaemonFacts(t *testing.T) {
	a := newTestApp()
	seedOwnedMachine(a, "userA", "m1", "s1")
	web := fakeWebConn("userA", false)
	a.hub.addWeb(web)
	send := func(state string, at int64) {
		a.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionSyncState, wire.SessionSyncState{SessionID: "s1", State: state, ObservedAtMs: at}))
	}
	send(wire.SyncStatePaused, 200)
	sess, _ := a.sessions.Get("s1")
	view, err := a.sessionToolRead(context.Background(), "userA", sessiontools.Get, json.RawMessage(`{"sessionId":"s1"}`))
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(view)
	if sess.SyncState != wire.SyncStatePaused || !strings.Contains(string(encoded), `"syncState":"paused"`) {
		t.Fatalf("paused: %s", encoded)
	}
	send(wire.SyncStateFollowing, 199)
	sess, _ = a.sessions.Get("s1")
	if sess.SyncState != wire.SyncStatePaused {
		t.Fatal("stale state won")
	}
	send(wire.SyncStateFollowing, 201)
	sess, _ = a.sessions.Get("s1")
	if sess.SyncState != "" {
		t.Fatal("following did not clear pause")
	}
	a.sessions.mu.Lock()
	a.sessions.sessions["s1"].PendingResumeRequestID = "pending"
	a.sessions.mu.Unlock()
	before, _ := a.sessions.History("s1", 0, 100)
	a.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionError, wire.SessionError{SessionID: "s1", Code: "conversation_detached"}))
	after, _ := a.sessions.History("s1", 0, 100)
	sess, _ = a.sessions.Get("s1")
	if len(after) != len(before) || sess.PendingResumeRequestID != "pending" || sess.SyncState != "" {
		t.Fatalf("legacy error changed state: %+v history=%d/%d", sess, len(before), len(after))
	}
	found := false
	for _, frame := range collectDaemonFrames(web) {
		if frame.Type == wire.TypeSessionError && frame.Seq == 0 {
			found = true
		}
	}
	if !found {
		t.Fatal("legacy error was not broadcast")
	}
	if !a.applyHelloSessionStates("m1", []wire.SessionLiveState{{SessionID: "s1", SyncState: wire.SyncStatePaused, SyncObservedAtMs: 202}}) {
		t.Fatal("hello did not restore paused state")
	}
	sess, _ = a.sessions.Get("s1")
	if sess.SyncState != wire.SyncStatePaused {
		t.Fatal("hello did not update session snapshot")
	}
	a.handleDaemonFrame("other-machine", mustFrame(t, wire.TypeSessionSyncState, wire.SessionSyncState{SessionID: "s1", State: wire.SyncStateFollowing, ObservedAtMs: 203}))
	if sess, _ = a.sessions.Get("s1"); sess.SyncState != wire.SyncStatePaused {
		t.Fatal("another machine changed sync state")
	}
	a.sessions.Done("s1", "completed")
	mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{SessionID: "s1", MachineID: "m1", Agent: "claude", Vendor: "claude-code", Workspace: "~/work", TUI: true, StartedBy: "userA"})
	sess, _ = a.sessions.Get("s1")
	if sess.SyncState != "" {
		t.Fatalf("resume retained old sync state: %+v", sess)
	}
}
