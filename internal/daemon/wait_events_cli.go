package daemon

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/ext/daemonext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// wait_events_cli.go —— `kite-daemon wait-events` 已下线（v0.49.10）：成员与协理路的进展由云鸢直接推送进收件对话，
// 不再有同步阻塞的等待。照旧习惯调用的立即以退出码 2 结束，标准错误打印一句指向推送的提示（v0.52.0 删除）。

const (
	waitEventsSessionEnv = daemonext.SessionIDEnv
	waitEventsSocketEnv  = daemonext.SessionSocketEnv

	// waitExitRetired 是等待命令下线后的退出码（与原来的「参数 / 身份错误，不重试」同一个码）。
	waitExitRetired = 2
)

func runWaitEvents(_ []string, _ io.Writer, stderr io.Writer) int {
	fmt.Fprintln(stderr, "kite wait-events: "+sessiontools.WaitRetiredHint())
	return waitExitRetired
}

// parentPID 读 /proc/<pid>/stat 的父进程号；读不出返回 0。
func parentPID(procDir string) int {
	raw, err := os.ReadFile(filepath.Join(procDir, "stat"))
	if err != nil {
		return 0
	}
	// pid (comm) state ppid ...；comm 可能含空格与括号，从最后一个 ')' 之后切。
	s := string(raw)
	at := strings.LastIndexByte(s, ')')
	if at < 0 {
		return 0
	}
	fields := strings.Fields(s[at+1:])
	if len(fields) < 2 {
		return 0
	}
	ppid, _ := strconv.Atoi(fields[1])
	return ppid
}
