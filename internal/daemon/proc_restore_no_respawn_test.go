package daemon

import (
	"io"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/wire"
)

// 用户关掉的对话，本机记录当场标为已结束，不依赖收尾有没有跑完；daemon 重启后也不再把任何没结束的记录拉起来——
// 记录与 ResumeKey 都留着，由用户在网页上点「继续」。
func TestKillEndsRecordAtOnceAndRestartRevivesNothing(t *testing.T) {
	sup, _ := hardeningSup(t)
	sup.state = &sessionStateStore{path: filepath.Join(t.TempDir(), "tui-sessions.json")}
	dir := t.TempDir()

	// ① 收尾 goroutine 一直没跑（桩会话的 Close 不触发收尾）时，Kill 之后记录也已经是已结束。
	if err := sup.state.upsertChecked(persistedSession{SessionID: "s-kill", Agent: "codex", Vendor: "codex", Workspace: dir, ResumeKey: "uuid-kill"}); err != nil {
		t.Fatal(err)
	}
	sup.mu.Lock()
	sup.sessions["s-kill"] = &fakeSession{id: "s-kill"}
	sup.mu.Unlock()
	if err := sup.Kill(wire.SessionKill{SessionID: "s-kill"}); err != nil {
		t.Fatal(err)
	}
	if rec, ok := sup.state.get("s-kill"); !ok || !rec.Ended || rec.ResumeKey != "uuid-kill" {
		t.Fatalf("Kill 之后记录 = %+v ok=%v，应已结束且保留 ResumeKey", rec, ok)
	}

	// ② 上次运行时没结束的记录（有 ResumeKey 的 codex）：启动不起进程，标已结束并上报，ResumeKey 保留。
	if err := sup.state.upsertChecked(persistedSession{SessionID: "s-live", Agent: "codex", Vendor: "codex", Workspace: dir, ResumeKey: "uuid-live"}); err != nil {
		t.Fatal(err)
	}
	sup.RestoreTUISessions()
	sup.mu.Lock()
	_, spawned := sup.sessions["s-live"]
	reported := slices.Contains(sup.endedOnRestore, "s-live")
	sup.mu.Unlock()
	if spawned {
		t.Fatal("启动不该把没结束的对话重新拉起来")
	}
	if rec, ok := sup.state.get("s-live"); !ok || !rec.Ended || rec.ResumeKey != "uuid-live" {
		t.Fatalf("重启后记录 = %+v ok=%v，应已结束且保留 ResumeKey", rec, ok)
	}
	if !reported {
		t.Fatal("没结束的记录应进 endedOnRestore，经 hello 告诉 relay")
	}
}

// stuckBackend：读一直阻塞，Close / ForceKill 都不能让它返回——关闭后 Run 卡在退出链路上（生产形态见根因 F1–F5）。
type stuckBackend struct {
	block chan struct{}
	waits atomic.Int32
}

func (b *stuckBackend) Read([]byte) (int, error)    { <-b.block; return 0, io.EOF }
func (b *stuckBackend) Write(p []byte) (int, error) { return len(p), nil }
func (b *stuckBackend) Resize(uint16, uint16) error { return nil }
func (b *stuckBackend) Close() error                { return nil }
func (b *stuckBackend) ForceKill() error            { return nil }
func (b *stuckBackend) Wait() error                 { b.waits.Add(1); return nil }

// C2：关闭以后 Run 一直不返回，daemon 也在时限内把这个对话从登记表移除，并且只报一次结束。
func TestKillFinishesSessionWhenRunNeverReturns(t *testing.T) {
	oldForce, oldAbandon, oldPoll := killForceAfter, killAbandonAfter, killWatchPoll
	t.Cleanup(func() { killForceAfter, killAbandonAfter, killWatchPoll = oldForce, oldAbandon, oldPoll })
	killForceAfter, killAbandonAfter, killWatchPoll = 20*time.Millisecond, 20*time.Millisecond, 5*time.Millisecond
	sup, sink := hardeningSup(t)
	sup.state = &sessionStateStore{path: filepath.Join(t.TempDir(), "tui-sessions.json")}
	core, logs := observer.New(zap.InfoLevel)
	sup.log = zap.New(core)
	be := &stuckBackend{block: make(chan struct{})}
	t.Cleanup(func() { close(be.block) })
	ps := &ptySession{sessionID: "s-stuck", sup: sup, be: be}
	var once sync.Once
	meta := sessionMeta{vendor: "codex", kind: wire.SessionKindAgent}
	ps.finishRun = func() { once.Do(func() { sup.finishTermSession("s-stuck", ps, meta) }) }
	sup.mu.Lock()
	sup.sessions["s-stuck"] = ps
	sup.mu.Unlock() // Run 一直没返回：收尾不会自己发生
	if err := sup.Kill(wire.SessionKill{SessionID: "s-stuck"}); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) { // poll-ok: 等看门收尾
		if !slices.Contains(sup.RunningSessionIDs(), "s-stuck") && be.waits.Load() == 1 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("关闭后应在时限内移出登记表并回收子进程: running=%v waits=%d", sup.RunningSessionIDs(), be.waits.Load())
		}
	}
	ps.AbandonRun("again") // 再弃置一次、卡住的 Run 之后自己报结束，都不会多报
	_ = ps.emitDone()
	var codes []string
	sink.mu.Lock()
	defer sink.mu.Unlock()
	for _, f := range sink.frames {
		var d wire.SessionDone
		if f.Type == wire.TypeSessionDone && f.Decode(&d) == nil {
			codes = append(codes, d.Code)
		}
	}
	if !slices.Equal(codes, []string{"killed"}) {
		t.Fatalf("session.done 应只报一次、码是 killed: %v", codes)
	}
	if got := logs.FilterMessage("会话关闭后收尾卡住，弃置 Run").Len(); got != 1 {
		t.Fatalf("栈转储应写进日志一次，实得 %d", got)
	}
}
