//go:build darwin

package daemon

import (
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// mcpPeerCredSupported：macOS 用 LOCAL_PEERPID / LOCAL_PEERCRED 读 unix socket 对端的 pid / uid。
const mcpPeerCredSupported = true

func mcpPeerCred(conn *net.UnixConn) (mcpPeer, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return mcpPeer{}, err
	}
	var peer mcpPeer
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		pid, e := unix.GetsockoptInt(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERPID)
		if e != nil {
			sockErr = e
			return
		}
		cred, e := unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
		if e != nil {
			sockErr = e
			return
		}
		peer = mcpPeer{pid: pid, uid: int(cred.Uid)}
	}); err != nil {
		return mcpPeer{}, err
	}
	if sockErr == nil {
		if start, ok := mcpProcStartTime(peer.pid); ok {
			peer.startTime = start
		}
	}
	return peer, sockErr
}

// mcpProcStartTime 取进程启动的墙钟时间（kinfo_proc 的 p_starttime）。
func mcpProcStartTime(pid int) (time.Time, bool) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return time.Time{}, false
	}
	st := info.Proc.P_starttime
	if st.Sec == 0 && st.Usec == 0 {
		return time.Time{}, false
	}
	return time.Unix(int64(st.Sec), int64(st.Usec)*1000), true
}

func mcpPeerUIDAllowed(uid int) bool { return uid == os.Getuid() }

func mcpParentPID(pid int) (int, bool) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return 0, false
	}
	ppid := int(info.Eproc.Ppid)
	return ppid, ppid > 0
}
