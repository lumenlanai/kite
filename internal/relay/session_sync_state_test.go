package relay

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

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
	shape := wire.ConvShape{SessionID: "s1", RecordType: "update:kite_probe", Vendor: "antigravity", Version: "1.5.25", Count: 2}
	sendShape := func(machine string, c wire.ConvShape) {
		a.handleDaemonFrame(machine, mustFrame(t, wire.TypeConvShape, c))
	}
	core, logs := observer.New(zap.InfoLevel)
	previousLog := a.log
	a.log = zap.New(core)
	sendShape("m1", shape)
	unknownFatal := shape
	unknownFatal.RecordType, unknownFatal.Fatal = "kite_fatal_probe", true
	sendShape("m1", unknownFatal)
	a.log = previousLog
	entries := logs.FilterMessage("relay: 对话记录形态不符").All()
	if len(entries) != 2 || entries[0].Level != zap.InfoLevel || entries[1].Level != zap.WarnLevel ||
		entries[0].ContextMap()["recordType"] != "update:kite_probe" || entries[0].ContextMap()["count"] != int64(2) {
		t.Fatalf("shape log levels = %+v", entries)
	}
	a.sessions.mu.Lock()
	a.sessions.sessions["s1"].convDiagnostics = nil
	a.sessions.mu.Unlock()
	sendShape("m1", shape)
	view, err = a.sessionToolRead(t.Context(), "userA", sessiontools.Get, json.RawMessage(`{"sessionId":"s1"}`))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err = json.Marshal(view)
	const want = `"conversationDiagnostics":[{"recordType":"update:kite_probe","count":2,"vendor":"antigravity","version":"1.5.25"}]`
	if err != nil || !strings.Contains(string(encoded), want) {
		t.Fatalf("MCP diagnostics = %s, err = %v", encoded, err)
	}
	foreign := shape
	foreign.Count = 3
	sendShape("other-machine", foreign)
	if got := a.sessions.ConvDiagnostics("s1"); len(got) != 1 || got[0].Count != 2 {
		t.Fatalf("another machine changed diagnostics: %+v", got)
	}
	a.sessions.mu.Lock()
	a.sessions.sessions["s1"].convDiagnostics = nil
	a.sessions.mu.Unlock()
	if !a.applyHelloSessionStates("m1", []wire.SessionLiveState{{SessionID: "s1", ConvShapes: []wire.ConvShape{shape}}}) {
		t.Fatal("hello did not restore diagnostics")
	}
	fatal := shape
	fatal.Fatal, fatal.Count = true, 0
	sendShape("m1", fatal)
	sendShape("m1", foreign)
	oversize := shape
	oversize.RecordType = strings.Repeat("x", 97)
	sendShape("m1", oversize)
	if got := a.sessions.ConvDiagnostics("s1"); len(got) != 1 || !got[0].Fatal || got[0].Count != 0 {
		t.Fatalf("fatal priority or length bound failed: %+v", got)
	}
	for i := range 32 {
		shape.RecordType = "z" + strconv.Itoa(i)
		sendShape("m1", shape)
	}
	if got := a.sessions.ConvDiagnostics("s1"); len(got) != 32 || slices.ContainsFunc(got, func(c wire.ConvShape) bool { return c.RecordType == "z31" }) {
		t.Fatalf("diagnostic key limit failed: %+v", got)
	}
}
