package selfupdate

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/shirou/gopsutil/v4/process"
)

// ── 单实例锁 ────────────────────────────────────────────────────────
//
// 同机双 daemon 实例连接互顶（每 ~30s 轮流替换同一 machine id、版本跳变）——根因是 daemon/launcher
// 均无单实例约束。锁 key = **配置目录**（daemon.env 所在，machine 身份一一对应）：事故正是「同一
// 两实例若使用同一 machine ID 但分处不同 payload 目录，按目录加锁无法防止互相顶替。
//
// 机制 = 文件锁双平台对称（unix flock / Windows LockFileEx，同一路径 `<dir>/<role>.lock`）：
// 跨会话（文件系统天然全局）、进程退出（含崩溃）内核自动释放、无残留状态污染。

// InstanceLock 持有一把跨进程排他锁；进程存活期间持有，Release/进程退出释放。
type InstanceLock struct {
	f *os.File
}

// Path 返回锁文件路径（日志/指引用）。
func (l *InstanceLock) Path() string {
	if l == nil || l.f == nil {
		return ""
	}
	return l.f.Name()
}

// Release 释放锁并关闭文件（幂等；进程退出内核也会自动释放）。
func (l *InstanceLock) Release() {
	if l == nil || l.f == nil {
		return
	}
	unlockFile(l.f)
	_ = l.f.Close()
	l.f = nil
}

// TryInstanceLock 非阻塞尝试获取 `<dir>/<role>.lock` 排他锁。
// 返回 (锁, 是否获得, 错误)：锁被其它进程持有 → (nil, false, nil)；目录/文件系统异常 → err
// 任何错误均须拒绝启动。
func TryInstanceLock(dir, role string) (*InstanceLock, bool, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, false, err
	}
	path := filepath.Join(dir, role+".lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	writable := err == nil
	if err != nil && (errors.Is(err, os.ErrPermission) || isReadOnlyFS(err)) {
		// Existing files may be locked through a read-only handle on Unix and Windows.
		f, err = os.Open(path)
	}
	if err != nil {
		return nil, false, err
	}
	held, err := tryLockFile(f)
	if err != nil {
		_ = f.Close()
		return nil, false, err
	}
	if !held {
		_ = f.Close()
		return nil, false, nil
	}
	if writable {
		p, _ := process.NewProcess(int32(os.Getpid()))
		var started int64
		if p != nil {
			started, _ = p.CreateTime()
		}
		data, _ := json.Marshal(lockOwner{PID: os.Getpid(), Started: started})
		// Byte zero is the Windows lock range; metadata lives after it.
		data = append(data, '\n')
		if _, err := f.WriteAt(data, 1); err == nil {
			_ = f.Truncate(int64(1 + len(data)))
		}
	}
	return &InstanceLock{f: f}, true, nil
}

type lockOwner struct {
	PID     int   `json:"pid"`
	Started int64 `json:"started"`
}

// InstanceLockOwner returns only live, verifiable metadata; stale data is not authoritative.
func InstanceLockOwner(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	if _, err = f.Seek(1, io.SeekStart); err != nil {
		return 0
	}
	var owner lockOwner
	if json.NewDecoder(io.LimitReader(f, 1024)).Decode(&owner) != nil || owner.PID <= 0 || owner.Started <= 0 {
		return 0
	}
	alive, err := process.PidExists(int32(owner.PID))
	if err != nil || !alive {
		return 0
	}
	if owner.Started != 0 {
		p, err := process.NewProcess(int32(owner.PID))
		if err == nil {
			if started, err := p.CreateTime(); err == nil && started != owner.Started {
				return 0
			}
		}
	}
	return owner.PID
}
