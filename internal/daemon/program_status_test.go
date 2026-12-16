package daemon

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/daemon/adapter"
	"github.com/lumenlanai/kite/wire"
)

func TestProgramStatusScanner(t *testing.T) {
	for _, tc := range []struct {
		path string
		want []string
	}{
		{"testdata/claude_delivery/2.1.322/00-startup.raw", []string{"query"}},
		{"testdata/codex-0.164.0-model-picker.raw", []string{"idle", "working"}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			b, err := os.ReadFile(tc.path)
			if err != nil {
				t.Fatal(err)
			}
			scanner := programStatusScanner{}
			observed := map[string]bool{}
			for i := range b {
				scanner.feed(b[i:i+1], func(row programStatusReport) {
					observed[row.state] = true
					if row.query {
						observed["query"] = true
					}
				})
			}
			for _, state := range tc.want {
				if !observed[state] {
					t.Errorf("recording did not contain %q", state)
				}
			}
		})
	}
	var reports []programStatusReport
	var scanner programStatusScanner
	input := "\x1b]7501;state=blocked:kind=permission:app=cli:msg=UmVhZHk\x1b\\" +
		"\x1b]7501;state=done:id=worker/one\a" +
		"\x1b]7501;state=clear:id=worker/one\a" +
		"\x1b]7501;state=working:id=\a" +
		"\x1b]7501;state=working:msg=d29yawo=\a" +
		"\x1b]7501;state=working\x18:app=cli\a" +
		"\x1b]7501;state=working\x1a:app=cli\x1b\\" +
		"\x1b]7501;state=working:ignored=" + strings.Repeat("a", 4097) + "\a" +
		"\x1b]133;A\a\x1bc"
	scanner.feed([]byte(input), func(row programStatusReport) { reports = append(reports, row) })
	want := []programStatusReport{
		{state: "blocked", kind: "permission", app: "cli", message: "Ready"},
		{state: "done", id: "worker/one"},
		{state: "clear", id: "worker/one"},
		{reset: true},
		{reset: true},
	}
	if !reflect.DeepEqual(reports, want) {
		t.Fatalf("reports = %#v, want %#v", reports, want)
	}
}

func TestStatusArbiterPrecedence(t *testing.T) {
	spec := programStatusSpec{app: "agent", states: []string{"idle", "working", "blocked", "done", "error"}, kinds: []string{"permission"}}
	now := time.Date(2026, time.December, 3, 0, 0, 0, 0, time.UTC)
	arb := statusArbiter{}
	cases := []struct {
		report programStatusReport
		hooks  bool
		stop   bool
		wait   time.Duration
		want   statusTransition
	}{
		{report: programStatusReport{state: "working"}},
		{report: programStatusReport{reset: true}},
		{report: programStatusReport{state: "idle"}},
		{report: programStatusReport{state: "working"}, want: statusOpen},
		{report: programStatusReport{state: "working"}, stop: true, hooks: true, wait: time.Second},
		{report: programStatusReport{state: "done", id: "child"}},
		{report: programStatusReport{state: "blocked", kind: "permission"}, hooks: true, wait: time.Second},
		{report: programStatusReport{state: "working"}, wait: programStatusHookSilence, want: statusUnblock},
		{report: programStatusReport{state: "blocked", kind: "permission"}, want: statusBlock},
		{report: programStatusReport{state: "idle"}, want: statusUnblock | statusClose},
		{report: programStatusReport{state: "working"}, want: statusOpen},
		{report: programStatusReport{state: "error"}, want: statusFail},
		{report: programStatusReport{reset: true}},
	}
	for i, tc := range cases {
		now = now.Add(tc.wait)
		if tc.stop {
			arb.noteHook(now, true)
		}
		if got := arb.apply(spec, tc.report, tc.hooks, tc.hooks, tc.hooks, now); got != tc.want {
			t.Errorf("transition %d = %b, want %b", i, got, tc.want)
		}
	}
	if arb.covers(spec, "idle", "") {
		t.Fatal("screen must regain coverage after reset")
	}
	arb.apply(spec, programStatusReport{state: "idle"}, false, false, false, now)
	if arb.covers(spec, "blocked", "question") {
		t.Fatal("an unreported block reason must still be detectable from the screen")
	}
	if got := arb.claimPromptID("delivery:abc", "run-1"); got != "delivery:abc" {
		t.Fatalf("pending prompt was not claimed: %s", got)
	}
	first, second := arb.claimPromptID("", "run-1"), arb.claimPromptID("", "run-1")
	if first != "native:osc7501:run-1:1" || second != "native:osc7501:run-1:2" {
		t.Fatalf("local prompt namespace = %q, %q", first, second)
	}
	var frames []wire.Type
	turns := newTurnArbiter("status", "claude-code", t.TempDir(), func(f wire.Frame) bool { frames = append(frames, f.Type); return true }, nil)
	if _, opened, err := turns.OpenNative("run-1", "", turns.lastTerminalAt+1); opened || err != nil {
		t.Fatalf("empty native prompt opened a turn, opened=%t err=%v", opened, err)
	}

	backend := &promptWriteRecorder{}
	sup := &ProcSupervisor{
		sessions:     make(map[string]adapter.Session),
		sessMeta:     map[string]sessionMeta{"status": {vendor: "claude-code", lifecycleRunID: "run-1", readyDue: true}},
		turnArbiters: map[string]*turnArbiter{"status": turns},
		emit:         func(f wire.Frame) { frames = append(frames, f.Type) },
	}
	tty := ttySpecFor("claude-code")
	tty.programStatus = spec
	ps := newPTYSession(sup, "status", tty, t.TempDir(), backend, 80, 24)
	t.Cleanup(func() { closeFixtureEmulator(ps) })
	sup.sessions[ps.sessionID] = ps
	frames = nil
	sup.openNativeTurn(ps.sessionID, first, turns.lastTerminalAt, programStatusSource)
	if len(frames) != 0 {
		t.Fatalf("a native turn went out before session.ready: %v", frames)
	}
	sup.emitSessionReady(ps.sessionID, sup.sessMeta[ps.sessionID])
	if len(frames) < 2 || frames[0] != wire.TypeSessionReady || frames[1] != wire.TypeTurnStarted {
		t.Fatalf("frames after ready = %v, want session.ready then turn.started", frames)
	}
	if turns.openPrompt != first {
		t.Fatalf("local status prompt did not open its turn: %q", turns.openPrompt)
	}
	latch := sup.tuiOutcomeLatchLocked(ps.sessionID)
	latch.epoch = 3
	ps.ring = []byte("\x1b]7501;?\a")
	_, _, _, _ = ps.Snapshot()
	if len(writesOf(backend, "")) != 0 {
		t.Fatal("rendering history answered a program-status query")
	}
	ps.replyProgramStatusQuery()
	if len(writesOf(backend, "")) != 1 || latch.epoch != 3 {
		t.Fatalf("query should write one response without moving the epoch, epoch=%d", latch.epoch)
	}
	sup.sessMeta[ps.sessionID] = sessionMeta{vendor: "claude-code", lifecycleRunID: "run-2"} // re-attached after a daemon restart: no ready due
	sup.openNativeTurn(ps.sessionID, second, turns.lastTerminalAt, programStatusSource)
	if held := sup.sessMeta[ps.sessionID].heldNativeTurns; len(held) != 0 {
		t.Fatalf("a re-attached session held its native turn: %v", held)
	}
	// With no sender for session.ready the held turns are still released, not kept forever.
	sup.sessMeta[ps.sessionID] = sessionMeta{vendor: "claude-code", lifecycleRunID: "run-3", readyDue: true}
	sup.emit = nil
	sup.openNativeTurn(ps.sessionID, arb.claimPromptID("", "run-3"), turns.lastTerminalAt, programStatusSource)
	sup.emitSessionReady(ps.sessionID, sup.sessMeta[ps.sessionID])
	if meta := sup.sessMeta[ps.sessionID]; meta.readyDue || len(meta.heldNativeTurns) != 0 {
		t.Fatalf("held native turns were not released without a ready sender: %+v", meta.heldNativeTurns)
	}
}
