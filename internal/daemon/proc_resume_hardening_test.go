package daemon

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// ============================================================================
// （#558 会话可恢复）对抗性验收发现的 daemon 侧硬化回归测试：
//   R1：cleanExit 判据收窄——进程崩溃（非 kite kill 但退出码≠0）不得算 clean → 不得标 resumable。
//   Y3：ResumeSession 并发双击 check-then-act 竞态——同 sid 只允许一把 PTY。
//   N1：CloseAll 的 clearRunning 与收尾 goroutine markEnded 竞态——确定性收口。
//   N2：shell 会话（无 resume 原语）终结后不占 tui-sessions.json Ended LRU 配额。
// ============================================================================

// hardeningSup isolates persistence and uses a fixture login for PTY resume tests.
func hardeningSup(t *testing.T) (*ProcSupervisor, *frameSink) {
	t.Helper()
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.env"))
	// No user credential files are needed for the fake Codex terminal.
	t.Setenv("OPENAI_API_KEY", "kite-test-fixture")
	sink := &frameSink{}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel) // 收尾之后再取消：关闭看门等后台 goroutine 随之退出，不留到下一个测试
	sup := NewProcSupervisor(ctx, &Config{TUIResume: true, TUIMode: "off", MachineID: "m1"},
		sink.emit, nil, zap.NewNop())
	t.Cleanup(func() { releaseAndWaitTestSessions(t, sup, sup.CloseAll) })
	return sup, sink
}

// frameSink 并发安全地收集 emit 的帧。
type frameSink struct {
	mu     sync.Mutex
	frames []wire.Frame
}

func (s *frameSink) emit(f wire.Frame) {
	s.mu.Lock()
	s.frames = append(s.frames, f)
	s.mu.Unlock()
}

// K1（AU-FX2）：内置 DeepSeek（ACP）对话经升级关停后，重启的 daemon 必须在 hello 的可恢复集里如实报出它，
// relay 才能按名单接回。用真实 ProcSupervisor、真实关停入口（session.upgrade_drain{shutdown}）与真实
// dsh-state / 送达账本落盘；「重启」= 同一配置目录上新建的 supervisor，读的是 hello 取值用的 ResumableSessionIDs。
func TestACPUpgradeShutdownResumableAfterRestartK1(t *testing.T) {
	sup, sink := hardeningSup(t)
	workspace := t.TempDir()
	// add 的送达核心会把 sessionId 写入账本，供重启时核对。
	add := func(sid, nativeID, vendor, method string) *acpSession {
		s := newACPSession(dshOptions{
			SessionID: sid, Workspace: workspace, Agent: vendor, Vendor: vendor, Profile: agentRows[vendor].acp,
			LedgerDir: sup.deliveryDir(sid), Emit: sink.emit, EmitTerminal: sup.emitTerminal,
		})
		s.lifecycleRunID = "run-" + sid
		s.agentID, s.resumeMethod = nativeID, method
		s.state = dshRunning
		core := s.deliveryCoreLocked()
		// 只替换 ACP 写出这一步；收下、排队与账本落盘走生产的送达核心（同 TestDSHBusyMessageDeliveredOnceAtTurnEnd）。
		core.start = func(item *deliveryItem) { core.written(item) }
		core.accept(wire.TermDeliver{SessionID: sid, DeliveryID: "d-" + sid, Text: "hello", Source: "mcp", Generation: "g1"})
		s.state = dshIdle
		core.pump()
		if s.inflight == nil || !core.finish(s.inflight, wire.DeliverDelivered, "", true, true) {
			t.Fatalf("%s: message was not delivered", sid)
		}
		s.inflight = nil
		sup.mu.Lock()
		sup.sessions[sid] = s
		sup.sessMeta[sid] = sessionMeta{vendor: vendor, kind: wire.SessionKindAgent, transport: wire.SessionTransportACP, lifecycleRunID: s.lifecycleRunID}
		sup.mu.Unlock()
		return s
	}
	const deepSeek, agy = "deepseek-harness", "antigravity"
	upgraded := add("s-k1-upgraded", "native-1", deepSeek, "session/resume")
	noNative := add("s-k1-no-native", "", deepSeek, "session/resume")
	deleted := add("s-k1-deleted", "native-3", deepSeek, "session/resume")
	expired := add("s-k1-expired", "native-4", agy, "session/resume")
	crashed := add("s-k1-crashed", "native-5", agy, "session/resume")
	withMethod := add("s-k1-agy", "native-agy", agy, "session/load")
	legacy := add("s-k1-agy-legacy", "native-agy-legacy", agy, "session/resume")

	link := &RelayLink{sup: sup, ctx: context.Background(), log: zap.NewNop()}
	link.installPhaseDrainer()
	for _, s := range []*acpSession{upgraded, noNative, deleted, withMethod, legacy} {
		frame, err := wire.NewFrame(wire.TypeSessionUpgradeDrain, wire.SessionUpgradeDrain{SessionID: s.id, RunID: s.lifecycleRunID, Shutdown: true})
		if err != nil {
			t.Fatal(err)
		}
		link.dispatch(frame)
	}
	_ = expired.Close() // 普通关闭，随后把关闭时刻改到保留期之外
	// crashed 不关闭：daemon 崩溃时 dsh-state 停在运行中的样子。
	crashed.mu.Lock()
	crashed.saveStateLocked()
	crashed.mu.Unlock()

	wantDone := map[string]bool{upgraded.id: true, noNative.id: false, deleted.id: true, withMethod.id: true, legacy.id: true}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		got := map[string]bool{}
		sink.mu.Lock()
		for _, f := range sink.frames {
			var d wire.SessionDone
			if f.Type == wire.TypeSessionDone && f.Decode(&d) == nil && d.Code == wire.DSRErrorDaemonUpgrading {
				got[d.SessionID] = d.Resumable
			}
		}
		sink.mu.Unlock()
		if maps.Equal(got, wantDone) {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("K1: upgrade shutdown session.done resumable=%v, want %v", got, wantDone)
		}
	}
	st, err := loadDSHState(sup.deliveryDir(expired.id))
	if err != nil || st.ClosedAt.IsZero() {
		t.Fatalf("K1: closed session lost its state: %+v %v", st, err)
	}
	st.ClosedAt = time.Now().Add(-endedRecordTTL - time.Hour)
	if err := saveDurableJSON(sup.deliveryDir(expired.id), dshStateFile, st); err != nil {
		t.Fatal(err)
	}

	saved, err := loadDSHState(sup.deliveryDir(withMethod.id))
	if err != nil || saved.ResumeMethod != "session/load" || saved.NativeID != "native-agy" {
		t.Fatalf("Antigravity shutdown state = %+v, %v", saved, err)
	}
	saved, err = loadDSHState(sup.deliveryDir(legacy.id))
	if err != nil {
		t.Fatal(err)
	}
	saved.ResumeMethod = ""
	if err := saveDurableJSON(sup.deliveryDir(legacy.id), dshStateFile, saved); err != nil {
		t.Fatal(err)
	}

	restarted := NewProcSupervisor(t.Context(), &Config{TUIResume: true, TUIMode: "off", MachineID: "m1"}, func(wire.Frame) {}, nil, zap.NewNop())
	restarted.ForgetSession(deleted.id) // 用户删除了这张会话卡
	got := restarted.ResumableSessionIDs()
	slices.Sort(got)
	if !slices.Equal(got, []string{withMethod.id, legacy.id, upgraded.id}) {
		t.Fatalf("K1: hello resumable sessions after restart = %v", got)
	}
	if ok, reason := restarted.CheckResumable(legacy.id); !ok || reason != "" {
		t.Fatalf("legacy Antigravity state rejected: %s", reason)
	}
	saved.Workspace = filepath.Join(workspace, "missing")
	if err := saveDurableJSON(sup.deliveryDir(legacy.id), dshStateFile, saved); err != nil {
		t.Fatal(err)
	}
	if ok, reason := restarted.CheckResumable(legacy.id); ok || reason != wire.ContinueReasonWorkspaceMissing {
		t.Fatalf("missing Antigravity workspace check: %v %q", ok, reason)
	}
}
