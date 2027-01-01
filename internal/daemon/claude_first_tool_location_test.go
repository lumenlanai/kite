package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/internal/daemon/adapter"
	"github.com/lumenlanai/kite/wire"
)

func TestClaudeFirstToolLocatesWithoutPollingDelay(t *testing.T) {
	config, workspace := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	synctest.Test(t, func(t *testing.T) {
		ps, tail, path, stop := coldClaudeTail(t, config, workspace)
		defer stop()
		// The first polling attempt ran before the native file existed. Its next
		// fallback is 24 ticks away; the hook must not wait for another tick.
		advanceClaudeFakeClock(nativeTick)
		if tail.path != "" || tail.ticks != 1 {
			t.Fatalf("cold fixture already attached: path=%s ticks=%d", tail.path, tail.ticks)
		}
		writeColdClaudeInput(t, path)
		hookAt := time.Now()
		ps.observeTool(convproj.ToolSignal{Event: convproj.ToolPre, ToolUseID: "first-read", ToolName: "Read", Input: convproj.ToolInput{FilePath: filepath.Join(workspace, "notes.txt")}, ObservedAt: hookAt.UnixMilli()})
		synctest.Wait()
		if tail.path != path || !time.Now().Equal(hookAt) || tail.ticks != 1 {
			t.Fatalf("first hook waited for polling: path=%s want=%s elapsed=%s ticks=%d", tail.path, path, time.Since(hookAt), tail.ticks)
		}
		snapshot := ps.convProj.Snapshot(wire.ConvSnapshotRequest{})
		if snapshot.Turn == nil || len(snapshot.Items) == 0 {
			t.Fatalf("first native snapshot absent after hook scheduling step: %#v", snapshot)
		}
	})
}

func TestClaudePreToolPublishesAfterDelayWithoutMoreEvents(t *testing.T) {
	config, workspace := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	synctest.Test(t, func(t *testing.T) {
		ps, tail, path, stop := coldClaudeTail(t, config, workspace)
		defer stop()
		writeColdClaudeInput(t, path)
		advanceClaudeFakeClock(nativeTick)
		if tail.path != path {
			t.Fatal("fixture transcript was not attached")
		}
		hookAt := time.Now()
		// Exactly one Pre hook. No further native lines or hooks advance the
		// projection clock; the existing one-shot timer must publish the item.
		ps.observeTool(convproj.ToolSignal{Event: convproj.ToolPre, ToolUseID: "only-pre", ToolName: "Read", Input: convproj.ToolInput{FilePath: filepath.Join(workspace, "notes.txt")}, ObservedAt: hookAt.UnixMilli()})
		visible := func() bool {
			snapshot := ps.conversationSnapshot(wire.ConvSnapshotRequest{})
			if snapshot.Live != nil {
				for _, item := range snapshot.Live.Actions {
					if item.Tool == "Read" && item.Provisional {
						return true
					}
				}
			}
			return false
		}
		advanceClaudeFakeClock(time.Duration(convproj.LivePublishDelay-1) * time.Millisecond)
		if visible() {
			t.Fatal("Read published before publishAt")
		}
		advanceClaudeFakeClock(22 * time.Millisecond)
		if !visible() {
			t.Fatalf("one-shot clock arrived before publishAt: Read absent after %s without more events", time.Since(hookAt))
		}
	})
}

func TestClaudeTranscriptPollingRemainsNoHookFallback(t *testing.T) {
	config, workspace := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	for _, attach := range []bool{false, true} {
		t.Run(fmt.Sprintf("attached_%v", attach), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, tail, path, stop := coldClaudeTail(t, config, workspace)
				advanceClaudeFakeClock(nativeTick)
				writeColdClaudeInput(t, path)
				ticks := claudeTodoLocateEvery - 1
				if attach {
					ticks++
				}
				advanceClaudeFakeClock(time.Duration(ticks) * nativeTick)
				// File-system work can still be in a syscall when synctest.Wait returns.
				// Join the owner before observing its private counters and attachment.
				stop()
				if !attach && (tail.path != "" || tail.ticks != claudeTodoLocateEvery) {
					t.Fatalf("no-hook fallback cadence changed: path=%s ticks=%d", tail.path, tail.ticks)
				}
				if attach && tail.path != path {
					t.Fatalf("no-hook polling never attached: %s", tail.path)
				}
			})
		})
	}
	// A conversation that sat empty, then got its first input. The file lands a moment later.
	for _, tc := range []struct {
		name     string
		after    int // ticks between the input and the file
		attached bool
	}{{"input_then_file", 2, true}, {"input_long_ago", claudeTodoLocateHot + 1, false}} {
		t.Run(tc.name, func(t *testing.T) {
			config := t.TempDir() // every case here uses the same native ID
			t.Setenv("CLAUDE_CONFIG_DIR", config)
			synctest.Test(t, func(t *testing.T) {
				ps, tail, path, stop := coldClaudeTail(t, config, workspace)
				ps.sup.sessions = map[string]adapter.Session{ps.sessionID: ps}
				ps.sup.sessMeta = map[string]sessionMeta{ps.sessionID: {vendor: "claude-code"}}
				// Tick 110: the slow looks are at 121 and 145, clear of both cases below.
				advanceClaudeFakeClock(110*nativeTick + nativeTick/2)
				if err := ps.sup.withTUIInputEpoch(ps.sessionID, ps, func() error { return nil }); err != nil {
					t.Fatal(err)
				}
				advanceClaudeFakeClock(time.Duration(tc.after) * nativeTick)
				writeColdClaudeInput(t, path)
				advanceClaudeFakeClock(claudeTodoLocateHotEvery * nativeTick)
				stop()
				if (tail.path == path) != tc.attached {
					t.Fatalf("attached=%v after %d ticks, want %v", tail.path == path, tc.after, tc.attached)
				}
				if tc.attached && len(ps.convProj.Snapshot(wire.ConvSnapshotRequest{}).Items) == 0 {
					t.Fatal("first message is not in the conversation")
				}
			})
		})
	}
	// A first message passed on the command line has no later input to wake the reader. Only
	// StartAgent knows that, so this one runs in real time: without the wake the next look is 6 s out.
	t.Run("argv_prompt", func(t *testing.T) {
		home, workspace := t.TempDir(), t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("CLAUDE_CONFIG_DIR", "")
		t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "fixture")
		t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.env"))
		bin := filepath.Join(home, "claude")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\necho '2.1.330 (Claude Code)'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		old := newTermSession
		t.Cleanup(func() { newTermSession = old })
		var ps *ptySession
		var argv []string
		newTermSession = func(p *ProcSupervisor, id string, tty ttySpec, _ string, args []string, dir string, _ []string, _, _ uint16) (termSession, error) {
			argv, ps = args, newPTYSession(p, id, tty, dir, &slowInputClaude{exited: make(chan struct{}), reading: true}, 100, 30)
			return ps, nil
		}
		sup := NewProcSupervisor(t.Context(), &Config{ClaudeBin: bin, MachineID: "m1"}, func(wire.Frame) {}, nil, zap.NewNop())
		t.Cleanup(func() { releaseAndWaitTestSessions(t, sup, sup.CloseAll) })
		if _, err := sup.StartAgent(wire.SessionStart{Agent: "claude", Workspace: workspace, StartedBy: "owner", InitialPrompt: "say hello"}); err != nil || ps == nil {
			t.Fatalf("start: %v", err)
		}
		at := slices.Index(argv, "--session-id")
		if at < 0 || !slices.Contains(argv, "say hello") {
			t.Fatalf("first message did not go on the command line: %q", argv)
		}
		time.Sleep(2 * nativeTick) // the first look has happened and found nothing
		path := filepath.Join(home, ".claude", "projects", encodeClaudeCwd(workspace), argv[at+1]+".jsonl")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		writeColdClaudeInput(t, path)
		for deadline := time.Now().Add(3 * time.Second); ps.convSrcPath.Load() == nil; time.Sleep(nativeTick / 5) {
			if time.Now().After(deadline) {
				t.Fatal("transcript was not picked up soon after it appeared")
			}
		}
	})
}

// synctest supplies a fake clock and a deterministic scheduling barrier. No
// sleep, native process, network, or user-home transcript is used by these tests.
func advanceClaudeFakeClock(d time.Duration) {
	timer := time.NewTimer(d)
	<-timer.C
	synctest.Wait()
}

func coldClaudeTail(t *testing.T, config, workspace string) (*ptySession, *claudeTodoTailer, string, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	sup := &ProcSupervisor{ctx: ctx, cfg: &Config{}, emit: func(wire.Frame) {}, log: zap.NewNop()}
	ps := newPTYSession(sup, "cold-hook-session", ttySpecFor("claude-code"), workspace, &promptWriteRecorder{}, 100, 30)
	ps.convVendor = convproj.VendorClaude
	ps.convProj = convproj.New(convproj.Options{SessionID: ps.sessionID, Vendor: convproj.VendorClaude, Pairing: convproj.NewPairing()})
	path := filepath.Join(config, "projects", encodeClaudeCwd(workspace), "cold-native.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	tail := &claudeTodoTailer{sup: sup, sess: ps, sessionID: ps.sessionID, workspace: workspace, transcript: "cold-native", stop: make(chan struct{}), done: make(chan struct{}), state: newClaudeTodoState()}
	// Usage is independent of the location test. An empty native ID keeps its
	// existing reader inactive and avoids loading a user's usage ledger.
	tail.usageTail = &usageTranscriptTail{nativeTail: nativeTail{path: path}}
	go tail.run()
	synctest.Wait()
	return ps, tail, path, func() {
		close(tail.stop)
		cancel()
		synctest.Wait()
		<-tail.done
		closeFixtureEmulator(ps)
	}
}

func writeColdClaudeInput(t *testing.T, path string) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"type": "user", "uuid": "cold-user", "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "message": map[string]any{"role": "user", "content": "start"}})
	if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}
