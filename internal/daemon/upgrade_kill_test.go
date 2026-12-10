package daemon

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func TestResumeKillDuringPreflight(t *testing.T) {
	t.Run("terminal", func(t *testing.T) {
		const sid = "s-preflight-kill"
		l := newResumeTestLink(t)
		if err := l.sup.state.upsertChecked(persistedSession{
			SessionID: sid, Workspace: l.cfg.Workspace, Agent: "codex", Vendor: "codex", ResumeKey: "fixture-native",
		}); err != nil {
			t.Fatal(err)
		}
		l.sup.state.markEnded(sid, true)
		entered := make(chan struct{})
		canceled := make(chan struct{})
		release := make(chan struct{})
		settled := make(chan struct{}, 2)
		previous := preflightPermissionModeFn
		preflightPermissionModeFn = func(ctx context.Context, _ AgentSpec, _ string, _ wire.PermissionMode, _ ...string) error {
			close(entered)
			select {
			case <-ctx.Done():
				close(canceled)
				return ctx.Err()
			case <-release:
				return errors.New("release failed regression case")
			}
		}
		l.sup.sessionSettled = func(id string) {
			if id == sid {
				settled <- struct{}{}
			}
		}
		t.Cleanup(func() { preflightPermissionModeFn = previous })
		dispatchResumeTestFrame(t, l, wire.TypeSessionResume, wire.SessionResume{SessionID: sid, RunID: "N"})
		defer func() {
			close(release)
			select {
			case <-settled:
			case <-time.After(time.Second):
				t.Error("resume cleanup did not settle")
			}
		}()
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("resume did not reach permission preflight")
		}
		dispatchResumeTestFrame(t, l, wire.TypeSessionKill, wire.SessionKill{SessionID: sid})
		select {
		case <-canceled:
		case <-time.After(time.Second):
			t.Fatal("kill did not cancel the in-flight resume context")
		}
	})
}

// ── 测试桩：会话 ──────────────────────────────────────────────────────────────

// fakeForceKillSession 实现 adapter.Session + forceKiller：记下是否被 ForceKill（同步组杀路径）。
type fakeForceKillSession struct {
	fakeSession
	forceKilled bool
}

func (s *fakeForceKillSession) ForceKill() error { s.forceKilled = true; return nil }

// fakeKillTermSession 是最小 termSession 桩（用于 stub newTermSession，不起真 PTY）：Run 阻塞在 park 上
// 避免收尾 goroutine 竞态清 map/state；ForceKill 记录被强杀（验 draining 拒新会话时同步强杀刚起的子进程）。
// 与 ws6_residual_test.go 的 fakeTermSession 区分命名（同包不可重声明）。
type fakeKillTermSession struct {
	id          string
	park        chan struct{}
	forceKilled bool
}

func (f *fakeKillTermSession) ID() string { return f.id }
func (f *fakeKillTermSession) Run() {
	if f.park != nil {
		<-f.park
	}
}
func (f *fakeKillTermSession) Prompt(wire.SessionPrompt) error                      { return nil }
func (f *fakeKillTermSession) Resolve(wire.PermissionResponse) error                { return nil }
func (f *fakeKillTermSession) AnswerQuestion(wire.QuestionAnswer) error             { return nil }
func (f *fakeKillTermSession) Stop() error                                          { return nil }
func (f *fakeKillTermSession) Close() error                                         { return nil }
func (f *fakeKillTermSession) ForceKill() error                                     { f.forceKilled = true; return nil }
func (f *fakeKillTermSession) WriteInput([]byte) error                              { return nil }
func (f *fakeKillTermSession) Resize(uint16, uint16) error                          { return nil }
func (f *fakeKillTermSession) Snapshot() ([]byte, int64, uint16, uint16)            { return nil, 0, 0, 0 }
func (f *fakeKillTermSession) AttachFile(string, string, []byte) (string, error)    { return "", nil }
func (f *fakeKillTermSession) ComposeDraft(string, []composeAttachment, bool) error { return nil }
func (f *fakeKillTermSession) AttachFileRef(string, string) (string, error)         { return "", nil }
func (f *fakeKillTermSession) SelectMenu(string, int) error                         { return nil }

var (
	_ forceKiller = (*fakeForceKillSession)(nil)
	_ forceKiller = (*fakeKillTermSession)(nil)
	_ termSession = (*fakeKillTermSession)(nil)
)

// ── 设计 B：同步强制清理 ──────────────────────────────────────────────────────

// 早退不碰会话：替换二进制前的任何早退（此处防降级）绝不调 cleanup——
// 否则过 cap 的机器每次重连「杀会话却零升级进度」反复屠杀。
func TestUpgradeEarlyExitDoesNotKillSessions(t *testing.T) {
	// 目标比当前旧 → 防降级预检即拒，绝不走到替换/cleanup。
	fr := newFakeRelease(t, "v0.1.0-rc1", "v0.1.0-rc1", false, "")
	ex, _, exited, _ := newExec(t, fr, "v0.1.0-rc3")
	cleanupCalled := false
	ex.cleanup = func() { cleanupCalled = true }
	ex.run(wire.DaemonUpgrade{TargetVersion: "v0.1.0-rc1"})
	if *exited {
		t.Fatal("降级应早退，不 exit")
	}
	if cleanupCalled {
		t.Error("[红线] 替换前早退绝不能调 cleanup 杀会话（否则杀会话却零升级进度、反复屠杀）")
	}
}

// ── 设计 B.6：draining 拒新会话 ──────────────────────────────────────────────

// recordingPTYBackend 记录 Close / ForceKill 是否被调（不起真进程）。
type recordingPTYBackend struct {
	closeCalled     bool
	forceKillCalled bool
}

func (b *recordingPTYBackend) Read([]byte) (int, error)    { return 0, errors.New("eof") }
func (b *recordingPTYBackend) Write([]byte) (int, error)   { return 0, nil }
func (b *recordingPTYBackend) Resize(uint16, uint16) error { return nil }
func (b *recordingPTYBackend) Close() error                { b.closeCalled = true; return nil }
func (b *recordingPTYBackend) ForceKill() error            { b.forceKillCalled = true; return nil }
func (b *recordingPTYBackend) Wait() error                 { return nil }

var _ ptyBackend = (*recordingPTYBackend)(nil)
