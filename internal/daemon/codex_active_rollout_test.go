package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

type codexSyncBackend struct {
	*drivingBackend
	files []nativeWritableFile
	err   error
}

func (b *codexSyncBackend) nativeWritableFiles() ([]nativeWritableFile, error) { return b.files, b.err }

func TestCodexSyncPausesOnlyOnEvidence(t *testing.T) {
	sup, ps, backend, _ := drivingRig(t, codexAsyncTurnEnded)
	dir := t.TempDir()
	makeFile := func(id string, extra map[string]any) string {
		path := filepath.Join(dir, "rollout-2026-11-05T00-00-00-"+id+".jsonl")
		payload := map[string]any{"id": id, "cwd": dir, "thread_source": "cli"}
		for k, v := range extra {
			payload[k] = v
		}
		raw, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": payload})
		if err := os.WriteFile(path, append(raw, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	main := makeFile("11111111-1111-4111-8111-111111111111", nil)
	guardian := makeFile("22222222-2222-4222-8222-222222222222", map[string]any{"thread_source": "guardian_review"})
	one := makeFile("33333333-3333-4333-8333-333333333333", nil)
	two := makeFile("44444444-4444-4444-8444-444444444444", nil)
	backendSync := &codexSyncBackend{drivingBackend: backend}
	ps.be = backendSync
	var events []wire.SessionSyncState
	sup.emit = func(frame wire.Frame) {
		if frame.Type == wire.TypeSessionSyncState {
			var ev wire.SessionSyncState
			if frame.Decode(&ev) == nil {
				events = append(events, ev)
			}
		}
	}
	core, logs := observer.New(zap.InfoLevel)
	sup.log = zap.New(core)
	sup.mu.Lock()
	sup.sessMeta[ps.sessionID] = sessionMeta{vendor: "codex"}
	sup.mu.Unlock()
	tail := &codexPanelTailer{sup: sup, sess: ps, sessionID: ps.sessionID, workspace: dir, nativeTail: nativeTail{path: main}}
	old := nativeWritableFile{Handle: "1:1", Path: main}
	steps := []struct {
		files  []nativeWritableFile
		err    error
		paused bool
	}{
		{[]nativeWritableFile{old}, nil, false}, {nil, nil, false}, {nil, errors.New("probe"), false},
		{[]nativeWritableFile{old, {Handle: "1:2", Path: guardian}}, nil, false},
		{[]nativeWritableFile{old, {Handle: "1:3", Path: one}, {Handle: "1:4", Path: two}}, nil, true},
		{nil, nil, true}, {nil, errors.New("probe while paused"), true},
		{[]nativeWritableFile{old, {Handle: "1:3", Path: one}, {Handle: "1:4", Path: two}}, nil, true},
		{[]nativeWritableFile{{Handle: "1:5", Path: main}}, nil, false},
	}
	for i, step := range steps {
		backendSync.files, backendSync.err = step.files, step.err
		tail.checkActiveRollout()
		if tail.syncPaused != step.paused {
			t.Fatalf("step %d paused=%v", i, tail.syncPaused)
		}
	}
	if len(events) != 2 || events[0].State != wire.SyncStatePaused || events[1].State != wire.SyncStateFollowing || events[1].ObservedAtMs <= events[0].ObservedAtMs {
		t.Fatalf("states: %+v", events)
	}
	for _, branch := range []string{codexSyncAbsent, codexSyncProbeFailed, codexSyncAmbiguous, codexSyncUnique} {
		found := false
		for _, entry := range logs.All() {
			for _, field := range entry.Context {
				if field.Key == "branch" && field.String == branch {
					found = true
				}
			}
		}
		if !found {
			t.Fatalf("missing branch log %s", branch)
		}
	}
	sup.panelClaims.Store(one, "another-session")
	backendSync.files = []nativeWritableFile{{Handle: "1:6", Path: one}}
	tail.checkActiveRollout()
	if !tail.syncPaused || tail.path != main || tail.syncBranch != codexSyncClaimConflict || len(events) != 3 || events[2].State != wire.SyncStatePaused {
		t.Fatalf("claim conflict did not pause the original binding: %s %+v", tail.syncBranch, events)
	}
}

func feedHistoricalCodexTurn(t *testing.T, ps *ptySession) {
	t.Helper()
	ps.convProj = convproj.New(convproj.Options{SessionID: ps.sessionID, Vendor: convproj.VendorCodex, Epoch: "old-e"})
	raw, _ := json.Marshal(map[string]any{"type": "event_msg", "timestamp": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano), "payload": map[string]any{"type": "task_started", "turn_id": "historical"}})
	ps.convProj.FeedBatchNoDefer([]convproj.Line{{Data: raw, Off: 0, End: int64(len(raw) + 1)}}, time.Now().UnixMilli())
}

// 续接后重放出一轮没有结尾的历史：官方接口报线程空闲时收成「已停下」，报忙时保持进行中。
func TestResumeInterruptedRolloutIsReady(t *testing.T) {
	for _, idle := range []bool{true, false} {
		_, ps, _, _ := drivingRig(t, codexAsyncTurnEnded)
		feedHistoricalCodexTurn(t, ps)
		if _, state := ps.convProj.CurrentTurn(); state != wire.ConvTurnRunning {
			t.Fatalf("historical fixture state=%s", state)
		}
		attachCodexProtoPhase(ps, idle)
		ps.convProj.Replaying(true)
		ps.finishCodexReplay()
		want := wire.ConvTurnRunning
		if idle {
			want = wire.ConvTurnInterrupted
		}
		if _, state := ps.convProj.CurrentTurn(); state != want {
			t.Fatalf("idle=%v state=%s want %s", idle, state, want)
		}
	}
}

func TestCodexResumeInsideTerminalFollowsRollout(t *testing.T) {
	sup, ps, _, _ := drivingRig(t, codexAsyncTurnEnded)
	dir := t.TempDir()
	ps.workspace = dir
	state := &sessionStateStore{path: filepath.Join(dir, "tui-sessions.json")}
	sup.state = state
	oldID := "11111111-1111-4111-8111-111111111111"
	newID := "22222222-2222-4222-8222-222222222222"
	if err := state.writeAll([]persistedSession{{SessionID: ps.sessionID, ResumeKey: oldID, Workspace: dir, Cols: 160, Rows: 45}}); err != nil {
		t.Fatal(err)
	}
	makeFile := func(id string) string {
		path := filepath.Join(dir, "rollout-2026-11-05T00-00-00-"+id+".jsonl")
		raw, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": dir, "thread_source": "cli"}})
		if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	oldPath, newPath := makeFile(oldID), makeFile(newID)
	tail := &codexPanelTailer{sup: sup, sess: ps, sessionID: ps.sessionID, workspace: dir, state: newCodexPanelState(), nativeTail: nativeTail{path: oldPath}, root: oldPath}
	t.Cleanup(tail.releaseAllClaims)
	epoch := ps.convProj.Epoch()
	oldWriter := nativeWritableFile{Handle: "owned-pid:62", Path: oldPath}
	newWriter := nativeWritableFile{Handle: "owned-pid:71", Path: newPath}
	if err := tail.followActiveFiles([]nativeWritableFile{oldWriter}); err != nil {
		t.Fatal(err)
	}
	if err := tail.followActiveFiles([]nativeWritableFile{oldWriter, newWriter}); err != nil {
		t.Fatal(err)
	}
	if tail.path != newPath || ps.convProj.Epoch() == epoch || sup.sessionArchiveID(ps.sessionID) != newID {
		t.Fatalf("not rebound: path=%s epoch=%s native=%s", tail.path, ps.convProj.Epoch(), sup.sessionArchiveID(ps.sessionID))
	}
	saved := state.loadAll()
	if len(saved) != 1 || saved[0].ResumeKey != newID || saved[0].Cols != 160 || saved[0].Ended {
		t.Fatalf("persisted identity lost: %+v", saved)
	}
	resumedEpoch := ps.convProj.Epoch()
	if err := tail.followActiveFiles([]nativeWritableFile{oldWriter, newWriter}); err != nil || tail.path != newPath || ps.convProj.Epoch() != resumedEpoch {
		t.Fatalf("retained old writer toggled the projection: path=%s error=%v", tail.path, err)
	}
	// Returning to the original conversation opens another writer even if its
	// first descriptor remains retained. Identity must follow that new handle.
	back := append([]nativeWritableFile{oldWriter, newWriter}, nativeWritableFile{Handle: "owned-pid:80", Path: oldPath})
	if err := tail.followActiveFiles(back); err != nil || tail.path != oldPath || ps.convProj.Epoch() == resumedEpoch || sup.sessionArchiveID(ps.sessionID) != oldID {
		t.Fatalf("native switch back was not followed: path=%s error=%v", tail.path, err)
	}
	if _, err := codexActiveRollout([]string{oldPath, newPath}, dir); !errors.Is(err, errCodexRolloutAmbiguous) {
		t.Fatalf("ambiguous process ownership guessed: %v", err)
	}
}

// A real Mac long-echo gate exposed this: its first live task was treated as
// historical replay, so no running event arrived and the next input steered it.
func TestFreshCodexRolloutPublishesFirstTurn(t *testing.T) {
	for _, fresh := range []bool{true, false} {
		t.Run(fmt.Sprintf("fresh_%v", fresh), func(t *testing.T) {
			sup, ps, _, _ := drivingRig(t, codexAsyncTurnEnded)
			var turns []wire.ConvTurn
			ps.convProj = convproj.New(convproj.Options{SessionID: ps.sessionID, Vendor: convproj.VendorCodex, Epoch: "new-process", TurnSink: func(ev wire.ConvTurn) { turns = append(turns, ev) }})
			dir := t.TempDir()
			id := "33333333-3333-4333-8333-333333333333"
			path := filepath.Join(dir, "rollout-2026-11-05T00-00-00-"+id+".jsonl")
			origin := "current-process-origin"
			if !fresh {
				origin = "previous-process-origin"
			}
			meta, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": dir, "originator": origin}})
			event, _ := json.Marshal(map[string]any{"type": "event_msg", "ordinal": 1, "timestamp": time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano), "payload": map[string]any{"type": "task_started", "turn_id": "first-live-task"}})
			content := append(append(meta, '\n'), append(event, '\n')...)
			if err := os.WriteFile(path, content, 0o600); err != nil {
				t.Fatal(err)
			}
			attachCodexProtoPhase(ps, true) // 官方接口报线程空闲：重放出来的那一轮没有结尾就是已停下
			tail := &codexPanelTailer{sup: sup, sess: ps, sessionID: ps.sessionID, workspace: dir, origin: "current-process-origin", state: newCodexPanelState()}
			tail.follow([]string{path}, false)
			tail.drainAndEmit()
			_, state := ps.convProj.CurrentTurn()
			if fresh {
				if len(turns) != 1 || turns[0].State != wire.ConvTurnRunning || state != wire.ConvTurnRunning {
					t.Fatalf("fresh task was suppressed as history: turns=%+v state=%s", turns, state)
				}
			} else if len(turns) != 0 || state != wire.ConvTurnInterrupted {
				t.Fatalf("historical replay announced a live task: turns=%+v state=%s", turns, state)
			}
			if fresh {
				link := newDMTestLink(t)
				link.dmUsage.summaryCap.Store(true)
				sup.emitCritical = link.emitCritical
				billable := fmt.Sprintf(`{"type":"event_msg","ordinal":2,"timestamp":%q,"payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":50,"total_tokens":150},"last_token_usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":50,"total_tokens":150}}}}`, time.Now().UTC().Format(time.RFC3339Nano))
				if err := os.WriteFile(path, append(content, []byte(billable+"\n")...), 0o600); err != nil {
					t.Fatal(err)
				}
				ps.waitDone.Store(true)
				tail.finalDrainAndEmit()
				done, _ := wire.NewFrame(wire.TypeSessionDone, wire.SessionDone{SessionID: ps.sessionID})
				if !link.emitCritical(done) {
					t.Fatal("short Codex session did not finish")
				}
				final, ok := link.currentEventOutbox().nextEligible(1, true, true)
				var report wire.SessionUsageReport
				want := wire.UsageTokens{Input: 80, CacheRead: 20, Output: 50}
				if !ok || final.Type != wire.TypeSessionUsageSummary || final.Decode(&report) != nil ||
					!report.Final || report.NativeSessionID != id || report.Tokens != want || report.EstimatedUSD != nil {
					t.Fatalf("short Codex session final usage = %+v", report)
				}
			}
		})
	}
}

// attachCodexProtoPhase 给会话挂一个只带忙闲状态的协议承载（不连 app-server），供 rollout 侧用例使用。
func attachCodexProtoPhase(ps *ptySession, idle bool) {
	cs := newCodexProtoSession(ps.sup, ps.sessionID, codexAppServerLaunch{}, codexThreadParams{}, false)
	cs.phase = codexPhaseActive
	if idle {
		cs.phase = codexPhaseIdle
	}
	ps.codexProto.Store(cs)
}
