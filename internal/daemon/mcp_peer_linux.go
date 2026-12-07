//go:build linux

package daemon

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// mcpPeerCredSupported：Linux 用 SO_PEERCRED 读 unix socket 对端的 pid / uid。
const mcpPeerCredSupported = true

func mcpPeerCred(conn *net.UnixConn) (mcpPeer, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return mcpPeer{}, err
	}
	var cred *syscall.Ucred
	pidfd := -1
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		cred, sockErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
		if sockErr != nil {
			return
		}
		// SO_PEERPIDFD（Linux 6.5+）：连接建立时那个确切进程的句柄，PID 被复用也不会指到别的进程。
		// 内核不支持就保持 -1，调用方退回启动时间核对。
		if v, e := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_PEERPIDFD); e == nil {
			pidfd = v
		}
	}); err != nil {
		return mcpPeer{}, err
	}
	if sockErr != nil {
		return mcpPeer{}, sockErr
	}
	peer := mcpPeer{pid: int(cred.Pid), uid: int(cred.Uid)}
	if start, ok := mcpProcStartTime(peer.pid); ok {
		peer.startTime = start
	}
	if pidfd >= 0 {
		peer.alive = func() bool { return mcpPidfdPID(pidfd) == peer.pid }
		peer.closeFn = func() { _ = unix.Close(pidfd) }
	}
	return peer, nil
}

// mcpPidfdPID 读 pidfd 指向进程的 PID（/proc/self/fdinfo 的 Pid 行）；进程已退出时内核给 -1。读不到按已退出算。
func mcpPidfdPID(pidfd int) int {
	raw, err := os.ReadFile("/proc/self/fdinfo/" + strconv.Itoa(pidfd))
	if err != nil {
		return -1
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "Pid:"); ok {
			n, convErr := strconv.Atoi(strings.TrimSpace(v))
			if convErr != nil {
				return -1
			}
			return n
		}
	}
	return -1
}

func mcpPeerUIDAllowed(uid int) bool { return uid == os.Getuid() }

func mcpParentPID(pid int) (int, bool) {
	ppid := parentPID(filepath.Join("/proc", strconv.Itoa(pid)))
	return ppid, ppid > 0
}

// mcpProcStartTime 取进程启动的墙钟时间：/proc/<pid>/stat 第 22 列（自开机起的时钟节拍数）加开机时间。
// 同一进程每次算出的值逐位相同，PID 被复用后会不同。
func mcpProcStartTime(pid int) (time.Time, bool) {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return time.Time{}, false
	}
	s := string(raw)
	at := strings.LastIndexByte(s, ')')
	if at < 0 {
		return time.Time{}, false
	}
	fields := strings.Fields(s[at+1:]) // 从第 3 列（state）起
	if len(fields) < 20 {
		return time.Time{}, false
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	boot, ok := mcpBootTime()
	if !ok {
		return time.Time{}, false
	}
	// USER_HZ 在所有 Linux 架构上都是 100。
	return boot.Add(time.Duration(ticks) * (time.Second / 100)), true
}

// mcpBootTime 返回开机时刻，每个进程只读一次：/proc/stat 的 btime 是「当前墙钟 − 开机时长」按秒截断现算的，
// 时钟校准时会在相邻两秒之间来回跳（WSL2 上 30 秒里实测跳过多次）。每次现读，同一个进程的启动时间
// 前后两次算出来就可能差一秒，「根进程没被换过」的核对随之误判。启动时间只拿来比相等、比先后，
// 用同一个起点就够了。
func mcpBootTime() (time.Time, bool) {
	mcpBootOnce.Do(func() { mcpBootAt, mcpBootOK = readMCPBootTime() })
	return mcpBootAt, mcpBootOK
}

var (
	mcpBootOnce sync.Once
	mcpBootAt   time.Time
	mcpBootOK   bool
)

func readMCPBootTime() (time.Time, bool) {
	raw, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "btime "); ok {
			sec, convErr := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if convErr != nil {
				return time.Time{}, false
			}
			return time.Unix(sec, 0), true
		}
	}
	return time.Time{}, false
}
