//go:build linux

package daemon

import "golang.org/x/sys/unix"

// secretDaemonHarden 把 daemon 自己设成不可 dump：同用户的其它进程从此读不到它的内存、环境与
// 文件描述符（/proc/<pid>/mem、environ、fd），ptrace 也附不上，崩溃时不产生 core。
// daemon 自己读自己的 /proc/self/fdinfo、exe、stat 不受影响（Linux 7.0 探针实测）；子进程 exec 之后恢复可 dump，
// 会话进程不受影响。
func secretDaemonHarden() error {
	return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
}
