//go:build !windows

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func TestWatchRunnerOutcomes(t *testing.T) {
	t.Setenv("KITE_DAEMON_TOKEN", "fake")
	t.Setenv("LUMENLAN_MCP_TOKEN", "fake")
	t.Setenv("KITE_MCP_SESSION_KEY", "fake")
	h := newWatchHarness(t)
	logPath := filepath.Join(h.dir, "out.log")
	for _, tc := range []struct {
		name, command, tail, absent string
		state                       wire.WatchState
		code                        int
		deadline                    time.Duration
	}{
		{"ok", "echo done; exit 0", "done", "", wire.WatchSucceeded, 0, 0},
		{"exit3", "exit 3", "", "", wire.WatchFailed, 3, 0},
		{"setE", "set -e; true; false; echo no", "", "no", wire.WatchFailed, 1, 0},
		{"stdin", "read x", "", "", wire.WatchFailed, 1, 0}, // stdin 是空设备：立刻读到 EOF，不会挂到超时
		{"env", "env", "CI=1", "=fake", wire.WatchSucceeded, 0, 0},
		{"streams", "echo out; sleep 0.3; echo err >&2; sleep 0.3; printf last", "out\nerr\nlast", "last\n", wire.WatchSucceeded, 0, 0}, // 标准输出与标准错误都进尾部，没有换行的末行保留
		{"timeout", "sleep 30", "", "", wire.WatchTimedOut, 0, 400 * time.Millisecond},
	} {
		began := time.Now()
		id := h.start(tc.name, func(st *wire.WatchStart) {
			st.Command, st.Shell, st.LogPath = tc.command, "sh", logPath
			if tc.deadline > 0 {
				st.DeadlineAt = time.Now().Add(tc.deadline).UnixMilli()
			}
		})
		res := h.result(id)
		if res.State != tc.state || time.Since(began) > 10*time.Second || (tc.state == wire.WatchFailed && (res.ExitCode == nil || *res.ExitCode != tc.code)) {
			t.Fatalf("%s: %+v after %s", tc.name, res, time.Since(began))
		}
		if !strings.Contains(res.Tail, tc.tail) || (tc.absent != "" && strings.Contains(res.Tail, tc.absent)) {
			t.Fatalf("%s: tail %q", tc.name, res.Tail)
		}
		if data, _ := os.ReadFile(logPath); tc.name == "ok" && string(data) != "done\n" {
			t.Fatalf("logPath 应得到完整输出，实得 %q", data)
		}
	}
	h.send(wire.TypeWatchAck, wire.WatchAck{WatchID: watchTestID("ok"), Seq: 99})
	if _, found := h.link.watches().journal.result(watchTestID("ok")); found {
		t.Fatal("确认之后结局还留在本机日志里")
	}

	t.Run("big output is cut with a marker", func(t *testing.T) {
		id := h.start("big", func(st *wire.WatchStart) {
			st.Command, st.Shell, st.LogPath, st.DeadlineAt = "head -c 68157440 /dev/zero | tr '\\0' x", "sh", logPath, time.Now().Add(time.Minute).UnixMilli()
		})
		res := h.result(id)
		info, err := os.Stat(logPath)
		if err != nil || !res.LogTruncated || !res.TailTruncated || res.TailBytes > wire.WatchTailMaxBytes || info.Size() > wire.WatchLogMaxBytes+256 {
			t.Fatalf("%+v %v", res, err)
		}
	})

	t.Run("admission refuses without running", func(t *testing.T) {
		for name, tc := range map[string]struct {
			reason string
			mut    func(*wire.WatchStart)
		}{
			"expired": {wire.WatchReasonStartExpired, func(st *wire.WatchStart) { st.NotAfter = time.Now().Add(-time.Second).UnixMilli() }},
			"runmove": {wire.WatchReasonRunChanged, func(st *wire.WatchStart) { st.RunID = "other" }},
			"permit":  {wire.WatchReasonPermissionChanged, func(st *wire.WatchStart) { st.SessionID, st.RunID = "s2", "run2" }},
			"outside": {wire.WatchReasonWorkdirOutside, func(st *wire.WatchStart) { st.Workdir = t.TempDir() }},
			"noshell": {wire.WatchReasonShellUnavailable, func(st *wire.WatchStart) { st.Shell = "nosuchsh" }},
		} {
			id := h.start(name, func(st *wire.WatchStart) {
				st.Command = "touch " + filepath.Join(h.dir, name)
				tc.mut(st)
			})
			res := h.result(id)
			if _, err := os.Stat(filepath.Join(h.dir, name)); res.State != wire.WatchFailed || res.Reason != tc.reason || !res.NotExecuted || err == nil {
				t.Fatalf("%s: %+v", name, res)
			}
		}
		m := h.link.watches()
		m.mu.Lock()
		for i := 0; i < wire.WatchMaxPerMachine; i++ {
			m.runs[watchTestID(string(rune('a'+i)))] = &watchRun{}
		}
		m.mu.Unlock()
		res := h.result(h.start("full", func(st *wire.WatchStart) { st.Command = "true" }))
		m.mu.Lock()
		clear(m.runs)
		m.mu.Unlock()
		if res.Reason != wire.WatchReasonMachineWatchLimit || !res.NotExecuted {
			t.Fatalf("%+v", res)
		}
	})

	t.Run("steps checkpoints and progress", func(t *testing.T) {
		every, gap, pause := watchProgressEvery, watchProgressGap, watchPauseLimit
		watchProgressEvery, watchProgressGap, watchPauseLimit = 20*time.Millisecond, 0, time.Second
		defer func() { watchProgressEvery, watchProgressGap, watchPauseLimit = every, gap, pause }()
		step := func(command, onSuccess string) wire.WatchStepSpec {
			return wire.WatchStepSpec{Label: command, Command: command, OnSuccess: onSuccess, OnFailure: wire.WatchOnFailureStop}
		}
		id := h.start("steps", func(st *wire.WatchStart) {
			st.Shell, st.Steps = "sh", []wire.WatchStepSpec{step(`echo one > "$KITE_WATCH_PROGRESS_FILE"; sleep 0.3`, "notify"), step("echo two", "pause"), step("echo three", "continue")}
		})
		h.wait(func(f wire.Frame) bool {
			return f.Type == wire.TypeWatchProgress && strings.Contains(string(f.Payload), `"line":"one"`)
		})
		h.wait(func(f wire.Frame) bool {
			return f.Type == wire.TypeWatchStep && strings.Contains(string(f.Payload), id) && strings.Contains(string(f.Payload), `"action":"pause"`)
		})
		h.link.watches().onConnected() // 重连：停在检查点的观察把最新一条暂停帧再报一次
		if h.count(wire.TypeWatchStep) != 3 {
			t.Fatalf("重连后应补报一次暂停帧：%d", h.count(wire.TypeWatchStep))
		}
		h.send(wire.TypeWatchResume, wire.WatchResume{WatchID: id, K: 2})
		if res := h.result(id); res.State != wire.WatchSucceeded || len(res.Steps) != 3 || h.count(wire.TypeWatchStep) != 3 {
			t.Fatalf("%+v", res)
		}
		id = h.start("pause", func(st *wire.WatchStart) {
			st.Shell, st.Steps = "sh", []wire.WatchStepSpec{step("true", "pause"), step("true", "continue")}
			st.DeadlineAt = time.Now().Add(45 * time.Second).UnixMilli() // 截止拉远，只有暂停上限能让它在 1 秒后收口
		})
		if res := h.result(id); res.State != wire.WatchCancelled || res.Reason != wire.WatchReasonPauseTimeout {
			t.Fatalf("%+v", res)
		}
		id = h.start("stop", func(st *wire.WatchStart) {
			st.Shell, st.Steps = "sh", []wire.WatchStepSpec{step("exit 2", "continue"), step("echo no", "continue")}
		})
		if res := h.result(id); res.State != wire.WatchFailed || len(res.Steps) != 1 || strings.Contains(res.Tail, "no") {
			t.Fatalf("%+v", res)
		}
	})

	t.Run("restart gate interrupts and refuses", func(t *testing.T) {
		drain := watchDrainLimit
		watchDrainLimit = 300 * time.Millisecond
		defer func() { watchDrainLimit = drain }()
		id := h.start("drain", func(st *wire.WatchStart) { st.Command, st.Shell = "sleep 30", "sh" })
		h.wait(func(f wire.Frame) bool {
			return f.Type == wire.TypeWatchState && strings.Contains(string(f.Payload), id) && strings.Contains(string(f.Payload), `"state":"running"`)
		})
		h.link.remoteWorkMu.Lock()
		h.link.remoteRestartGate = true
		h.link.remoteWorkMu.Unlock()
		h.link.watches().gateClosed(time.Now())
		if res := h.result(id); res.State != wire.WatchInterrupted || res.Reason != wire.WatchReasonDaemonRestarting {
			t.Fatalf("%+v", res)
		}
		if res := h.result(h.start("late", func(st *wire.WatchStart) { st.Command = "true" })); res.Reason != wire.WatchReasonDaemonRestarting || !res.NotExecuted {
			t.Fatalf("%+v", res)
		}
		h.link.upgradeGateOpen() // 开门：后面的用例照常受理（重启与升级共用同一道门）
	})

	t.Run("timeout takes the whole tree down", func(t *testing.T) {
		pidFile := filepath.Join(h.dir, "grandchild.pid")
		res := h.result(h.start("tree", func(st *wire.WatchStart) {
			st.Command, st.Shell, st.DeadlineAt = "sleep 60 & echo $! > "+pidFile+"; wait", "sh", time.Now().Add(1500*time.Millisecond).UnixMilli()
		}))
		data, _ := os.ReadFile(pidFile)
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if res.State != wire.WatchTimedOut || err != nil {
			t.Fatalf("%+v %v", res, err)
		}
		alive := func() bool { // 被杀但还没被收尸的僵尸不算活着
			out, _ := newSysCmd(context.Background(), "ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
			return syscall.Kill(pid, 0) == nil && !strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
		}
		h.until(func() bool { return !alive() }, "超时之后孙进程仍活着")
	})

	t.Run("old relay keeps the outcome until it can take it", func(t *testing.T) {
		m, before := h.link.watches(), h.count(wire.TypeWatchState)
		h.offline.Store(true)
		id := h.start("legacy", func(st *wire.WatchStart) { st.Command, st.Shell = "echo late", "sh" })
		h.until(func() bool { _, ok := m.journal.result(id); return ok && len(m.liveRuns()) == 0 }, "结局没有留在本机日志里")
		if h.count(wire.TypeWatchState) != before {
			t.Fatal("没有观察能力时不该有帧发出去")
		}
		h.offline.Store(false)
		m.onConnected() // 升级之后重连：补发
		res := h.result(id)
		h.send(wire.TypeWatchAck, wire.WatchAck{WatchID: id, Seq: res.Seq})
		m.resendPending()
		h.mu.Lock()
		sent := 0
		for _, f := range h.frames {
			if f.Type == wire.TypeWatchState && strings.Contains(string(f.Payload), id) && strings.Contains(string(f.Payload), `"state":"succeeded"`) {
				sent++
			}
		}
		h.mu.Unlock()
		if _, found := m.journal.result(id); found || res.State != wire.WatchSucceeded || sent != 1 {
			t.Fatalf("%+v 结局帧 %d 次", res, sent)
		}
	})

	t.Run("oversized frame is trimmed by encoded size", func(t *testing.T) {
		res := h.result(h.start("zeros", func(st *wire.WatchStart) { st.Command, st.Shell = "head -c 65536 /dev/zero", "sh" }))
		raw, _ := json.Marshal(res)
		if res.State != wire.WatchSucceeded || res.ExitCode == nil || *res.ExitCode != 0 || !res.TailTruncated || len(raw) > 192<<10 {
			t.Fatalf("%+v %d", res.State, len(raw))
		}
	})

	t.Run("secrets are masked before the cut and before the journal", func(t *testing.T) {
		every, gap := watchProgressEvery, watchProgressGap
		watchProgressEvery, watchProgressGap = 20*time.Millisecond, 0
		defer func() { watchProgressEvery, watchProgressGap = every, gap }()
		secret := "ghp_" + strings.Repeat("a1B2", 9)
		id := h.start("secret", func(st *wire.WatchStart) { // 密钥横跨进度行的第 200 字节
			st.Command, st.Shell = `printf '%s\n' "`+strings.Repeat("x", 190)+secret+`" > "$KITE_WATCH_PROGRESS_FILE"; sleep 0.5; echo `+secret, "sh"
		})
		prog := h.wait(func(f wire.Frame) bool {
			return f.Type == wire.TypeWatchProgress && strings.Contains(string(f.Payload), id)
		})
		h.result(id)
		saved, _ := h.link.watches().journal.result(id)
		if strings.Contains(string(prog.Payload), "ghp_") || strings.Contains(saved.Tail, "ghp_") || !strings.Contains(saved.Tail, "REDACTED") {
			t.Fatalf("%s | %q", prog.Payload, saved.Tail)
		}
	})

	t.Run("cancel and deadline take effect before release", func(t *testing.T) {
		marker := filepath.Join(h.dir, "side-effect")
		for _, stop := range []string{"cancel", "timeout"} {
			r := &watchRun{m: h.link.watches(), ctx: context.Background(), cancelCh: make(chan struct{}), changed: make(chan struct{}, 1), plan: watchPlan{dir: h.dir, env: os.Environ()},
				start: wire.WatchStart{WatchID: watchTestID(stop), DeadlineAt: time.Now().Add(time.Minute).UnixMilli()}}
			if stop == "cancel" {
				r.cancel(wire.WatchReasonByMember)
			} else {
				r.start.DeadlineAt = time.Now().Add(-time.Second).UnixMilli()
			}
			if out := r.runStep(watchStepPlan{argv: []string{"/bin/sh", "-c", "touch " + marker}}, io.Discard); out.stop != stop || !out.notRun {
				t.Fatalf("%s: %+v", stop, out)
			}
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("取消 / 截止之后命令还是执行了")
		}
	})

	t.Run("a failed registration never releases the command", func(t *testing.T) {
		j, marker := h.link.watches().journal, filepath.Join(h.dir, "unregistered")
		j.recordHook = func(string, int) error { return errors.New("disk full") }
		res := h.result(h.start("norec", func(st *wire.WatchStart) { st.Command, st.Shell = "touch "+marker, "sh" }))
		j.recordHook = nil
		if _, err := os.Stat(marker); res.State != wire.WatchFailed || res.Reason != wire.WatchReasonSpawnFailed || !res.NotExecuted || err == nil {
			t.Fatalf("%+v %v", res, err)
		}
	})

	t.Run("log path swapped for a symlink leaves the target alone", func(t *testing.T) {
		target, link := filepath.Join(h.dir, "precious"), filepath.Join(h.dir, "swapped.log")
		if os.WriteFile(target, []byte("keep"), 0o600) != nil || os.Symlink(target, link) != nil {
			t.Fatal("准备符号链接失败")
		}
		r := &watchRun{m: h.link.watches(), start: wire.WatchStart{WatchID: watchTestID("swap")}, plan: watchPlan{logPath: link, progressFile: filepath.Join(h.dir, "swap-progress")}}
		got := r.execute()
		if data, _ := os.ReadFile(target); string(data) != "keep" || got.State != wire.WatchFailed || !got.NotExecuted {
			t.Fatalf("%q %+v", data, got)
		}
	})

	t.Run("upgrade drain interrupts and refuses", func(t *testing.T) {
		l := h.link
		id := h.start("upgrade", func(st *wire.WatchStart) { st.Command, st.Shell = "sleep 30", "sh" })
		h.wait(func(f wire.Frame) bool {
			return f.Type == wire.TypeWatchState && strings.Contains(string(f.Payload), id) && strings.Contains(string(f.Payload), `"state":"running"`)
		})
		if b := l.withWatchBlockers(nil); len(b) != 1 || b[0].SessionID != "s1" {
			t.Fatalf("存活的观察应拦住自更新：%+v", b)
		}
		l.upgradeGateClose()
		l.drainWatchesForUpgrade()
		if res := h.result(id); res.State != wire.WatchInterrupted || res.Reason != wire.WatchReasonDaemonRestarting {
			t.Fatalf("%+v", res)
		}
		if res := h.result(h.start("closed", func(st *wire.WatchStart) { st.Command = "true" })); res.Reason != wire.WatchReasonDaemonRestarting || !res.NotExecuted {
			t.Fatalf("%+v", res)
		}
		l.upgradeGateOpen() // 升级没有落地：开门
		if res := h.result(h.start("reopened", func(st *wire.WatchStart) { st.Command, st.Shell = "true", "sh" })); res.State != wire.WatchSucceeded {
			t.Fatalf("%+v", res)
		}
	})

	t.Run("startup loads the journal and reaps without a relay", func(t *testing.T) {
		got := make(chan []watchProcRecord, 1)
		reap := watchReap
		watchReap = func(recs []watchProcRecord, _ *zap.Logger) { got <- recs }
		defer func() { watchReap = reap }()
		doc := `{"results":[],"procs":[{"watchId":"` + watchTestID("stale") + `","pid":4242,"procStart":"t"}]}`
		if err := os.WriteFile(filepath.Join(filepath.Dir(daemonConfPath()), "watches.json"), []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		link := NewRelayLinkWithProbe(ctx, &Config{MachineID: "m2"}, zap.NewNop(), func(context.Context, []string, agentDiscoveryFunc) []wire.AgentInfo { return nil })
		select {
		case recs := <-got:
			if len(recs) != 1 || recs[0].PID != 4242 {
				t.Fatalf("%+v", recs)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("启动之后没有收割残留进程（没连 relay 也该收割）")
		}
		link.watches().journal.flush()
	})
}
