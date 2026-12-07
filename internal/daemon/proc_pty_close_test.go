//go:build linux

package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/wire"
)

// 外部进程仍持有 PTY 从端时，关闭操作也要唤醒读循环。通过非阻塞副本实现。
func TestPTYCloseUnblocksReadWhenSlaveHeldElsewhere(t *testing.T) {
	sup := NewProcSupervisor(context.Background(), &Config{}, func(wire.Frame) {}, nil, zap.NewNop())
	sess, err := startPTYSession(sup, "s-pty-close", ttySpecFor("codex"), "/bin/sh", []string{"-c", "sleep 60"}, t.TempDir(), nil, 120, 40)
	if err != nil {
		t.Fatalf("start PTY: %v", err)
	}
	ps := sess.(*ptySession)
	ps.configureConv("codex")
	base, ok := ps.be.(*unixPTYBackend)
	if !ok || base.cmd == nil || base.cmd.Process == nil {
		t.Fatalf("unexpected backend %T", ps.be)
	}
	slavePath, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/0", base.cmd.Process.Pid))
	if _, statErr := os.Stat(slavePath); err != nil || statErr != nil {
		t.Fatalf("resolve slave %s: %v", slavePath, err)
	}
	holder := exec.Command("setsid", "/bin/sh", "-c", "exec 3<"+slavePath+"; sleep 60")
	if err := holder.Start(); err != nil {
		t.Fatalf("start holder: %v", err)
	}
	t.Cleanup(func() {
		_ = holder.Process.Kill()
		_, _ = holder.Process.Wait()
	})
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(fmt.Sprintf("/proc/%d/fd/3", holder.Process.Pid)); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("外部持有者没有拿到从端")
		}
	}
	done := make(chan struct{})
	go func() {
		ps.Run()
		close(done)
	}()
	// 让读循环真正进入 read(2)：子进程没有输出，读会阻塞在这里。
	time.Sleep(150 * time.Millisecond)
	// 关闭前先调一次 Resize：旧的 Resize 实现走 pty.Setsize → Fd()，会把 ptmx 置回阻塞模式。
	if err := ps.Resize(100, 30); err != nil {
		t.Fatalf("resize: %v", err)
	}
	_ = ps.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("Close 后 3s Run 仍未返回（卡在 %s）", ps.endStepValue())
	}
	if got := ps.endStepValue(); got != "archived" {
		t.Fatalf("收尾没有走完，最后一步 = %q", got)
	}
}

// 关停时，忙、闲、卡住的会话均须交 session.done{daemon_upgrading}。关闭看门负责终止卡住的会话，日志记录阻塞位置。
func TestUpgradeShutdownClosesBusyIdleAndStuckTogether(t *testing.T) {
	oldForce, oldAbandon, oldPoll := killForceAfter, killAbandonAfter, killWatchPoll
	t.Cleanup(func() { killForceAfter, killAbandonAfter, killWatchPoll = oldForce, oldAbandon, oldPoll })
	killForceAfter, killAbandonAfter, killWatchPoll = time.Second, 500*time.Millisecond, 25*time.Millisecond
	sup, sink := hardeningSup(t)
	sup.state = &sessionStateStore{path: filepath.Join(t.TempDir(), "tui-sessions.json")}
	core, logs := observer.New(zap.InfoLevel)
	sup.log = zap.New(core)
	t.Cleanup(func() { releaseAndWaitTestSessions(t, sup, sup.CloseAll) })
	newStream := func() *streamBackend { return &streamBackend{ch: make(chan []byte), closed: make(chan struct{})} }
	add := func(id string, be ptyBackend) *ptySession {
		ps := newPTYSession(sup, id, ttySpecFor("codex"), t.TempDir(), be, 120, 40)
		ps.configureConv("codex")
		sup.mu.Lock()
		sup.sessions[id] = ps
		sup.sessMeta[id] = sessionMeta{vendor: "codex", kind: wire.SessionKindAgent}
		sup.mu.Unlock()
		return ps
	}
	idle, busy := add("s-idle", newStream()), add("s-busy", newStream())
	stuckBackend := &stuckBackend{block: make(chan struct{})}
	t.Cleanup(func() { close(stuckBackend.block) })
	stuck := add("s-stuck", stuckBackend)
	// 忙：仲裁者手上有没结束的一轮，HoldIdle 不会把它当空闲。
	arbiter := sup.sessionTurnArbiter("s-busy", "codex")
	arbiter.mu.Lock()
	arbiter.begun["\x00g-busy"] = struct{}{}
	arbiter.mu.Unlock()
	for _, ps := range []*ptySession{idle, busy, stuck} {
		go ps.Run()
	}
	link := &RelayLink{sup: sup, ctx: context.Background(), log: sup.log}
	link.installPhaseDrainer()
	for _, id := range []string{"s-idle", "s-busy", "s-stuck"} {
		frame, err := wire.NewFrame(wire.TypeSessionUpgradeDrain, wire.SessionUpgradeDrain{SessionID: id, Shutdown: true})
		if err != nil {
			t.Fatal(err)
		}
		link.dispatch(frame)
	}
	done := map[string]bool{}
	for end := time.Now().Add(3 * time.Second); len(done) < 3; {
		sink.mu.Lock()
		for _, f := range sink.frames {
			var d wire.SessionDone
			if f.Type == wire.TypeSessionDone && f.Decode(&d) == nil && d.Code == wire.DSRErrorDaemonUpgrading {
				done[d.SessionID] = true
			}
		}
		sink.mu.Unlock()
		if time.Now().After(end) {
			t.Fatalf("关停没有在时限内收齐三个结束: %v", done)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if stuck.endStepValue() == "" {
		t.Fatal("卡住会话的收尾日志应写明卡在哪一步")
	}
	if logs.FilterMessage("会话关闭后收尾卡住，弃置 Run").Len() == 0 {
		t.Fatal("卡住的会话应由关闭看门弃置并留日志")
	}
}
