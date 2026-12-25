//go:build !windows

package daemon

import (
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// checkTrustedReleasePath 核对入口及其整条父目录链：属主必须是当前用户或 root，且不可被其他用户写；
// 组可写只在「该组是当前用户独占的私有组」时放行（Ubuntu 等系统 umask 002 + 每用户一个同名组，用户自己
// 建的目录天然是 775，不应因此拒绝）；共享组可写一律拒绝。
// root 属主的粘滞目录如 /tmp 放行——粘滞位保证别人换不掉我们的子目录。入口自身还必须是常规文件。
func checkTrustedReleasePath(resolved string) error {
	check := newTrustCheck()
	if err := check(resolved, true); err != nil {
		return err
	}
	for dir := filepath.Dir(resolved); ; dir = filepath.Dir(dir) {
		if err := check(dir, false); err != nil {
			return err
		}
		if dir == filepath.Dir(dir) {
			return nil
		}
	}
}

// readPrivateReleaseFile 读只许本人读写的登记文件：不跟随符号链接，属主须是本人、组与其他用户没有任何权限，
// 父目录链同样须可信。属主与权限按打开后的文件核对，读到的就是核对过的那一份。
func readPrivateReleaseFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.Mode().IsRegular() || st.Uid != uint32(os.Getuid()) || fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s must be a regular file private to its owner (mode 0600)", path)
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	if err := checkTrustedReleasePath(filepath.Join(dir, filepath.Base(path))); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(f, 64<<10))
}

// checkTrustedGitMeta 核对决定「git 怎么看这棵树」的仓内元数据（.git、config、info/attributes、info/exclude…）：
// 存在的每一项都必须属主可信、不可被他人写。不存在的跳过。
func checkTrustedGitMeta(paths ...string) error {
	check := newTrustCheck()
	for _, p := range paths {
		if _, err := os.Lstat(p); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		if err := check(p, false); err != nil {
			return err
		}
	}
	return nil
}

// newTrustCheck 返回单个路径的信任检查函数；wantRegular 时要求它是常规文件且粘滞目录豁免不适用。
func newTrustCheck() func(p string, wantRegular bool) error {
	me := uint32(os.Getuid())
	private := privateGroupChecker(me)
	return func(p string, wantRegular bool) error {
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("无法读取 %s 的属主", p)
		}
		if st.Uid != me && st.Uid != 0 {
			return fmt.Errorf("%s 的属主不是当前用户或 root", p)
		}
		perm := fi.Mode().Perm()
		if perm&0o002 != 0 {
			if wantRegular || fi.Mode()&os.ModeSticky == 0 || st.Uid != 0 {
				return fmt.Errorf("%s 可被其他用户写", p)
			}
		}
		if perm&0o020 != 0 && !(st.Uid == me && private(st.Gid)) {
			if wantRegular || fi.Mode()&os.ModeSticky == 0 || st.Uid != 0 {
				return fmt.Errorf("%s 可被共享组写", p)
			}
		}
		if wantRegular && !fi.Mode().IsRegular() {
			return fmt.Errorf("%s 不是常规文件", p)
		}
		return nil
	}
}

// privateGroupChecker 返回「某 gid 是否是当前用户独占的私有组」的判定函数（结果按 gid 缓存）。
func privateGroupChecker(uid uint32) func(gid uint32) bool {
	name := ""
	if u, err := user.LookupId(strconv.Itoa(int(uid))); err == nil {
		name = u.Username
	}
	groupData, _ := os.ReadFile("/etc/group")
	passwdData, _ := os.ReadFile("/etc/passwd")
	cache := map[uint32]bool{}
	return func(gid uint32) bool {
		if v, ok := cache[gid]; ok {
			return v
		}
		v := groupIsPrivate(string(groupData), string(passwdData), gid, uid, name)
		cache[gid] = v
		return v
	}
}

// groupIsPrivate 判 gid 是否只属于 uid 这一个用户：/etc/group 里该组没有别的成员，
// /etc/passwd 里也没有别的用户把它当主组。查不到该组时按「不私有」处理。
func groupIsPrivate(groupData, passwdData string, gid, uid uint32, username string) bool {
	found := false
	for _, line := range strings.Split(groupData, "\n") {
		f := strings.Split(line, ":")
		if len(f) < 4 || f[2] != strconv.Itoa(int(gid)) {
			continue
		}
		found = true
		for _, m := range strings.Split(f[3], ",") {
			if m = strings.TrimSpace(m); m != "" && m != username {
				return false
			}
		}
	}
	if !found {
		return false
	}
	for _, line := range strings.Split(passwdData, "\n") {
		f := strings.Split(line, ":")
		if len(f) < 4 || f[3] != strconv.Itoa(int(gid)) {
			continue
		}
		if f[2] != strconv.Itoa(int(uid)) {
			return false
		}
	}
	return true
}
