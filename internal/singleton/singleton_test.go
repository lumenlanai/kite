package singleton

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// 第二个实例必须被明确挡住（busy），而不是悄悄跑起来 —— 这正是用户 Windows 机上
// 2 个 launcher + 2 个 daemon 互抢 relay 连接槽的根因。
func TestSecondInstanceIsRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kite-instance.lock")
	release, busy, err := Acquire(path)
	if err != nil || busy {
		t.Fatalf("首个实例应取得锁，got busy=%v err=%v", busy, err)
	}
	t.Cleanup(release)

	// 同进程内再取：flock 是进程级的，同进程重复加锁会成功，因此必须用真实子进程验。
	helper := exec.Command(os.Args[0], "-test.run=TestSecondInstanceHelperProcess")
	helper.Env = append(os.Environ(), "SINGLETON_HELPER=1", "SINGLETON_LOCK_PATH="+path)
	out, runErr := helper.CombinedOutput()
	if runErr != nil {
		t.Fatalf("子进程探测失败：%v\n%s", runErr, out)
	}
	if got := string(out); got != "busy\n" && got != "busy\r\n" {
		t.Fatalf("[红线] 第二个实例必须被判 busy 并干净退出，实测输出 %q", got)
	}
}

func TestSecondInstanceHelperProcess(t *testing.T) {
	if os.Getenv("SINGLETON_HELPER") != "1" {
		t.Skip("仅作为 TestSecondInstanceIsRejected 的子进程运行")
	}
	release, busy, err := Acquire(os.Getenv("SINGLETON_LOCK_PATH"))
	switch {
	case busy:
		os.Stdout.WriteString("busy\n")
	case err != nil:
		os.Stdout.WriteString("err\n")
	default:
		release()
		os.Stdout.WriteString("acquired\n")
	}
	os.Exit(0)
}

// 锁释放后下一个实例必须能拿到 —— 否则一次正常重启就把自己永久挡在门外。
func TestLockIsReusableAfterRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kite-instance.lock")
	release, busy, err := Acquire(path)
	if err != nil || busy {
		t.Fatalf("首次取锁失败：busy=%v err=%v", busy, err)
	}
	release()

	release2, busy2, err2 := Acquire(path)
	if err2 != nil || busy2 {
		t.Fatalf("[红线] 释放后必须可重新取得，否则重启即自锁：busy=%v err=%v", busy2, err2)
	}
	release2()
}

// 🔴 锁机制不可用时必须**放行启动**：返回 busy=false，让调用方照常启动。
// 把「偶尔互顶」换成「彻底掉线」是更坏的结果。
func TestUnusableLockDoesNotReportBusy(t *testing.T) {
	// 用一个不可能建目录的路径（父路径是个文件）触发锁机制失败。
	base := t.TempDir()
	blocker := filepath.Join(base, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	release, busy, err := Acquire(filepath.Join(blocker, "kite-instance.lock"))
	if busy {
		t.Fatal("[红线] 锁机制不可用不得报 busy —— 那会让机器彻底起不来")
	}
	if err == nil {
		t.Fatal("锁机制不可用应如实回错，供调用方记日志")
	}
	if release != nil {
		t.Fatal("失败路径不得返回 release")
	}
}

func TestLockPathLivesWithInstall(t *testing.T) {
	if got := LockPath("/opt/kite/bin"); got != filepath.Join("/opt/kite/bin", "kite-instance.lock") {
		t.Fatalf("锁须与该份安装同目录（同机多份独立安装应各跑各的），got %s", got)
	}
}
