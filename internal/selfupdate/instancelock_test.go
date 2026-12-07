package selfupdate

import "testing"

// 单实例锁：首获成功；同目录第二次获取失败；释放后可再获；不同目录互不干扰。
// flock 锁挂在 open file description 上——同进程两次独立 open 也互斥，故可进程内自测真锁语义。
func TestTryInstanceLock(t *testing.T) {
	dir := t.TempDir()

	l1, held, err := TryInstanceLock(dir, "daemon")
	if err != nil || !held || l1 == nil {
		t.Fatalf("首实例应获锁：held=%v err=%v", held, err)
	}
	if l1.Path() == "" {
		t.Error("锁应报路径（日志/指引用）")
	}

	// 同目录第二次：被占。
	l2, held2, err := TryInstanceLock(dir, "daemon")
	if err != nil {
		t.Fatalf("第二次尝试不应报错：%v", err)
	}
	if held2 || l2 != nil {
		t.Fatal("锁被占时第二次获取应失败（双实例互斥）")
	}

	// 不同目录（不同 machine 身份）互不干扰。
	other := t.TempDir()
	l3, held3, err := TryInstanceLock(other, "daemon")
	if err != nil || !held3 {
		t.Fatalf("不同目录应可各自持锁：held=%v err=%v", held3, err)
	}
	l3.Release()

	// 释放后可再获（接管语义）。
	l1.Release()
	l4, held4, err := TryInstanceLock(dir, "daemon")
	if err != nil || !held4 {
		t.Fatalf("释放后应可再获（等待者接管）：held=%v err=%v", held4, err)
	}
	l4.Release()

	// Release 幂等。
	l4.Release()
}
