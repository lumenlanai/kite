package daemon

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// watchHarness 经 relaylink 的 watch.start 入口驱动真实子进程，并收下它上报的全部帧。
type watchHarness struct {
	t      *testing.T
	link   *RelayLink
	dir    string
	mu     sync.Mutex
	frames []wire.Frame
	// offline 为真时帧发不出去（relay 没有声明观察能力）：和生产里 send 返回 false 同一条路。
	offline atomic.Bool
}

func newWatchHarness(t *testing.T) *watchHarness {
	t.Helper()
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.env"))
	h := &watchHarness{t: t, dir: t.TempDir()}
	h.link = &RelayLink{cfg: &Config{AllowShell: true, MachineID: "m1"}, log: zap.NewNop(), ctx: context.Background(), remote: newRemoteInitiator()}
	h.link.sup = &ProcSupervisor{sessMeta: map[string]sessionMeta{
		"s1": {lifecycleRunID: "run1", workspace: h.dir, vendor: "claude-code", permissionMode: "bypassPermissions"},
		"s2": {lifecycleRunID: "run2", workspace: h.dir, vendor: "codex", permissionMode: "readOnly"},
		"s3": {lifecycleRunID: "run3", workspace: h.dir, vendor: "claude-code", permissionMode: "manual"},
	}}
	h.link.watches().sendFn = func(f wire.Frame) bool {
		if h.offline.Load() {
			return false
		}
		h.mu.Lock()
		h.frames = append(h.frames, f)
		h.mu.Unlock()
		return true
	}
	t.Cleanup(h.link.watches().journal.flush) // 临时目录删除之前，写盘协程已收手
	return h
}

func watchTestID(name string) string { return "w_" + (name + strings.Repeat("A", 22))[:22] }

func (h *watchHarness) send(typ wire.Type, payload any) {
	f, err := wire.NewFrame(typ, payload)
	if err != nil {
		h.t.Fatal(err)
	}
	h.link.dispatch(f)
}

// start 下发一条观察；mut 可改掉默认参数（默认：s1、5 秒截止）。
func (h *watchHarness) start(name string, mut func(*wire.WatchStart)) string {
	now := time.Now()
	st := wire.WatchStart{WatchID: watchTestID(name), SessionID: "s1", RunID: "run1", Shell: "auto", DeadlineAt: now.Add(5 * time.Second).UnixMilli(),
		NotAfter: now.Add(time.Minute).UnixMilli(), PermissionKind: wire.WatchPermissionKindRemoteShell, WorkspacePolicy: &wire.WorkspacePolicy{}}
	if mut != nil {
		mut(&st)
	}
	h.send(wire.TypeWatchStart, st)
	return st.WatchID
}

func (h *watchHarness) wait(pred func(wire.Frame) bool) wire.Frame {
	h.t.Helper()
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		h.mu.Lock()
		for _, f := range h.frames {
			if pred(f) {
				h.mu.Unlock()
				return f
			}
		}
		h.mu.Unlock()
	}
	h.t.Fatal("等不到期望的帧")
	return wire.Frame{}
}

// result 等这条观察的结局帧。
func (h *watchHarness) result(id string) wire.WatchStateFrame {
	h.t.Helper()
	var out wire.WatchStateFrame
	h.wait(func(f wire.Frame) bool {
		var s wire.WatchStateFrame
		if f.Type == wire.TypeWatchState && f.Decode(&s) == nil && s.WatchID == id && s.State.IsTerminal() {
			out = s
			return true
		}
		return false
	})
	return out
}

func (h *watchHarness) until(cond func() bool, msg string) {
	h.t.Helper()
	for end := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			h.t.Fatal(msg)
		}
	}
}

func (h *watchHarness) count(typ wire.Type) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, f := range h.frames {
		if f.Type == typ {
			n++
		}
	}
	return n
}
