//go:build !windows

package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// 清理 Kite 会话在临时目录中的遗留文件。
//
// 三类：
//   - kite-mcp-*/          每个 daemon 进程一个，里面是 m.sock；daemon 异常退出就整个遗留。
//     判据：m.sock 拨不通（或不存在）。
//   - kite-tui-completion-*/ 每个 TUI 会话一个，里面 events.jsonl 持续追加。没有 socket 可拨，
//     目录 mtime 又不随文件内追加更新，所以用 flock：建目录的 daemon 在 owner.lock 上持有排他锁直到
//     会话收尾，内核在进程消亡时自动释放，崩溃也不例外。回收器对它做非阻塞排他锁：拿到 = 所有者已不在。
//     这对同一用户的**另一个 daemon** 同样安全。
//   - kite-mcp-*.json / kite-headless-mcp-*.json  含会话密钥的注入配置，沿用既有口径。
//
// 所有规则都要求：本用户所有、Lstat 看是真实的目录/普通文件（不跟符号链接）、早于 minAge。

const (
	ownerLockName      = "owner.lock"
	ownerLockVoidName  = "owner.lock.void"
	tmpRecycleInterval = time.Hour
	// noOwnerLockDirAge 是「没有 owner.lock」的完成事件目录（旧版建的、或加锁失败后退化的）被当作遗弃的年龄。
	noOwnerLockDirAge = 7 * 24 * time.Hour
)

// errOwnerLockLeftBehind：加锁失败之后，连 owner.lock 也删不掉、改不了名。此时回收器拿得到这把没人持有的锁，
// 会把仍在使用的目录当成无主删掉——调用方必须按错误处理，不是警告。
var errOwnerLockLeftBehind = errors.New("owner.lock 加锁失败且无法移除，回收器可能误删仍在使用的目录")

// ownerLocks 记着本进程替各个完成事件目录持有的锁；锁随进程消亡由内核释放。
var ownerLocks = struct {
	sync.Mutex
	files map[string]*os.File
}{files: map[string]*os.File{}}

// removeOwnerLockFile / renameOwnerLockFile 单独成变量，只为让单测能模拟「删不掉」「改不了名」。
var (
	removeOwnerLockFile = os.Remove
	renameOwnerLockFile = os.Rename
)

// flockExclusiveNB 是对 flock(LOCK_EX|LOCK_NB) 的一层薄封装；单独成变量只为让单测能模拟「加锁失败」。
var flockExclusiveNB = func(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// acquireOwnerLock 在 dir 里建 owner.lock 并持有排他锁。
//
// 加锁失败（文件系统不支持 flock、ENOLCK 等）时**必须把刚建的 owner.lock 删掉**：留着一个没人持锁的
// owner.lock，回收器会拿到锁、当作「所有者已不在」，把这个仍在使用的目录删了。删掉之后目录退化为
// 「没有 owner.lock」那一类，只在遗弃满 noOwnerLockDirAge 后才会被回收。
// 删不掉就改名（回收器只认 owner.lock 这个名字）；删与改名都失败，返回 errOwnerLockLeftBehind。
func acquireOwnerLock(dir string) error {
	path := filepath.Join(dir, ownerLockName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := flockExclusiveNB(f); err != nil {
		_ = f.Close()
		if rmErr := removeOwnerLockFile(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			if mvErr := renameOwnerLockFile(path, filepath.Join(dir, ownerLockVoidName)); mvErr != nil {
				return errors.Join(err, errOwnerLockLeftBehind, rmErr, mvErr)
			}
		}
		return err
	}
	ownerLocks.Lock()
	ownerLocks.files[dir] = f
	ownerLocks.Unlock()
	return nil
}

// releaseOwnerLock 放掉 dir 的锁（幂等）。必须在删目录**之前**调：先放锁再删，回收器才不会拿到锁
// 去删一个正在被我们自己删除的目录。
func releaseOwnerLock(dir string) {
	ownerLocks.Lock()
	f := ownerLocks.files[dir]
	delete(ownerLocks.files, dir)
	ownerLocks.Unlock()
	if f != nil {
		_ = f.Close()
	}
}

// kiteTempBases 是回收器要看的三处基址，顺序与 mcpSocketPath 一致，去重。
func kiteTempBases() []string {
	candidates := []string{strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")), os.TempDir(), "/tmp"}
	seen := make(map[string]struct{}, len(candidates))
	out := make([]string, 0, len(candidates))
	for _, base := range candidates {
		if base == "" {
			continue
		}
		abs, err := filepath.Abs(base)
		if err != nil {
			continue
		}
		abs = filepath.Clean(abs)
		if _, dup := seen[abs]; dup {
			continue
		}
		seen[abs] = struct{}{}
		out = append(out, abs)
	}
	return out
}

// sweepKiteTempDirs 对给定基址跑一遍全部回收规则，返回删掉的条目数。
func sweepKiteTempDirs(bases []string, minAge time.Duration, now time.Time) int {
	removed := 0
	for _, base := range bases {
		removed += cleanStaleMCPConfigs(base, minAge, now)
		removed += cleanStaleMCPSocketDirs(base, minAge, now)
		removed += cleanStaleCompletionDirs(base, minAge, now)
	}
	return removed
}

// ownRealDir 报告 path 是不是本用户所有的真实目录（符号链接不算）。
func ownRealDir(path string) (os.FileInfo, bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return nil, false
	}
	return info, true
}

func cleanStaleMCPSocketDirs(base string, minAge time.Duration, now time.Time) int {
	dirs, _ := filepath.Glob(filepath.Join(base, "kite-mcp-*"))
	removed := 0
	for _, dir := range dirs {
		if strings.HasSuffix(dir, ".json") {
			continue
		}
		info, ok := ownRealDir(dir)
		if !ok || now.Sub(info.ModTime()) < minAge {
			continue
		}
		if mcpSocketAlive(filepath.Join(dir, "m.sock")) {
			continue
		}
		if os.RemoveAll(dir) == nil {
			removed++
		}
	}
	return removed
}

func cleanStaleCompletionDirs(base string, minAge time.Duration, now time.Time) int {
	dirs, _ := filepath.Glob(filepath.Join(base, "kite-tui-completion-*"))
	removed := 0
	for _, dir := range dirs {
		info, ok := ownRealDir(dir)
		if !ok || now.Sub(info.ModTime()) < minAge {
			continue
		}
		lockPath := filepath.Join(dir, ownerLockName)
		lock, err := os.OpenFile(lockPath, os.O_RDWR, 0)
		switch {
		case err == nil:
			// 拿到排他锁 = 所有者已不在；被占着（EWOULDBLOCK）或别的错 = 不动。
			if flockExclusiveNB(lock) == nil && os.RemoveAll(dir) == nil {
				removed++
			}
			_ = lock.Close()
		case errors.Is(err, os.ErrNotExist):
			// 旧版本建的目录没有 owner.lock：不知道谁在用，只回收明显遗弃很久的。
			if now.Sub(newestMTime(dir, info)) >= noOwnerLockDirAge && os.RemoveAll(dir) == nil {
				removed++
			}
		}
	}
	return removed
}

// newestMTime 取目录与其事件文件里较新的修改时间（事件文件追加只更新它自己的 mtime）。
func newestMTime(dir string, info os.FileInfo) time.Time {
	newest := info.ModTime()
	if ev, err := os.Lstat(filepath.Join(dir, "events.jsonl")); err == nil && ev.ModTime().After(newest) {
		newest = ev.ModTime()
	}
	return newest
}
