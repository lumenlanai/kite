//go:build windows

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
	h := newWatchHarness(t)
	marker := filepath.Join(h.dir, "orphan.txt")
	for _, tc := range []struct {
		name, command, tail string
		state               wire.WatchState
		code                int
		deadline            time.Duration
	}{
		{"ok", "Write-Output '你好 done'", "你好 done", wire.WatchSucceeded, 0, 0},
		{"exit3", "exit 3", "", wire.WatchFailed, 3, 0},
		// 超时：整棵树收掉，孙进程延时之后写的文件不该出现。
		{"timeout", "Start-Process pwsh -ArgumentList '-NoProfile','-Command','Start-Sleep 4; Set-Content \"" + marker + "\" x' -NoNewWindow; Start-Sleep 30", "", wire.WatchTimedOut, 0, 1500 * time.Millisecond},
	} {
		id := h.start(tc.name, func(st *wire.WatchStart) {
			st.Command, st.Shell = tc.command, "pwsh"
			if tc.deadline > 0 {
				st.DeadlineAt = time.Now().Add(tc.deadline).UnixMilli()
			}
		})
		res := h.result(id)
		if res.State != tc.state || (tc.state == wire.WatchFailed && (res.ExitCode == nil || *res.ExitCode != tc.code)) || !strings.Contains(res.Tail, tc.tail) {
			t.Fatalf("%s: %+v", tc.name, res)
		}
	}
	time.Sleep(5 * time.Second)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("超时之后孙进程仍在运行")
	}
	// 盘符大小写不同的同一目录算同一个目录。
	root := h.dir
	if len(root) > 2 && root[1] == ':' {
		other := strings.ToLower(root[:1]) + root[1:]
		if root[0] >= 'a' && root[0] <= 'z' {
			other = strings.ToUpper(root[:1]) + root[1:]
		}
		canon, err := canonicalWorkspacePath(other) // 与受理时一样先取真实路径（8.3 短名、盘符大小写都在这一步归一）
		if err != nil || !watchWithinRoots(watchAllowedRoots(root), canon) {
			t.Fatalf("%s 与 %s 应是同一目录：%q %v", root, other, canon, err)
		}
	}
}
