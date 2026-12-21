//go:build !windows

package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
		h.send(wire.TypeWatchResume, wire.WatchResume{WatchID: id, K: 2})
		if res := h.result(id); res.State != wire.WatchSucceeded || len(res.Steps) != 3 || h.count(wire.TypeWatchStep) != 2 {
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
	})
}
