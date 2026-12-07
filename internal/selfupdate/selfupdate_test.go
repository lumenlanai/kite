package selfupdate

import (
	"os"
	"path/filepath"
	"testing"
)

// TestPendingRoundTrip 验证升级标记读写 + 清除（契约）。
func TestPendingRoundTrip(t *testing.T) {
	dir := t.TempDir()

	if _, present, err := ReadPending(dir); present || err != nil {
		t.Fatalf("空目录应无标记：present=%v err=%v", present, err)
	}

	want := Pending{FromVersion: "v0.1.0-rc5", ToVersion: "v0.1.0-rc6", UnixSeconds: 123}
	if err := WritePending(dir, want); err != nil {
		t.Fatalf("WritePending: %v", err)
	}
	got, present, err := ReadPending(dir)
	if err != nil || !present {
		t.Fatalf("写后应能读到标记：present=%v err=%v", present, err)
	}
	if got != want {
		t.Fatalf("标记内容 = %+v，want %+v", got, want)
	}

	if err := ClearPending(dir); err != nil {
		t.Fatalf("ClearPending: %v", err)
	}
	if _, present, _ := ReadPending(dir); present {
		t.Fatal("ClearPending 后标记应消失")
	}
	// 幂等：再清不报错。
	if err := ClearPending(dir); err != nil {
		t.Fatalf("重复 ClearPending 应幂等：%v", err)
	}
}

// TestAttempts 验证崩溃尝试计数自增 / 清零（launcher 回滚判据）。
func TestAttempts(t *testing.T) {
	dir := t.TempDir()
	if n := ReadAttempts(dir); n != 0 {
		t.Fatalf("初始计数应为 0，得 %d", n)
	}
	for want := 1; want <= 3; want++ {
		n, err := BumpAttempts(dir)
		if err != nil || n != want {
			t.Fatalf("第 %d 次 Bump = %d (err=%v)，want %d", want, n, err, want)
		}
	}
	if n := ReadAttempts(dir); n != 3 {
		t.Fatalf("自增后读回 = %d，want 3", n)
	}
	if err := ResetAttempts(dir); err != nil {
		t.Fatalf("ResetAttempts: %v", err)
	}
	if n := ReadAttempts(dir); n != 0 {
		t.Fatalf("Reset 后 = %d，want 0", n)
	}
	// ClearPending 也应清计数（健康确认时一并清）。
	_, _ = BumpAttempts(dir)
	_ = ClearPending(dir)
	if n := ReadAttempts(dir); n != 0 {
		t.Fatalf("ClearPending 后计数 = %d，want 0", n)
	}
}

// TestFailedVersions 验证坏版本名单去重 + 命中。
func TestFailedVersions(t *testing.T) {
	dir := t.TempDir()
	if IsFailedVersion(dir, "v9") {
		t.Fatal("空名单不应命中")
	}
	if err := AddFailedVersion(dir, "v0.1.0-rc6"); err != nil {
		t.Fatalf("AddFailedVersion: %v", err)
	}
	// 重复添加幂等、不重复写。
	if err := AddFailedVersion(dir, "v0.1.0-rc6"); err != nil {
		t.Fatalf("重复 Add 应幂等：%v", err)
	}
	if err := AddFailedVersion(dir, "v0.1.0-rc7"); err != nil {
		t.Fatalf("AddFailedVersion 2: %v", err)
	}
	if !IsFailedVersion(dir, "v0.1.0-rc6") || !IsFailedVersion(dir, "v0.1.0-rc7") {
		t.Fatal("应命中已加入的坏版本")
	}
	if got := ReadFailedVersions(dir); len(got) != 2 {
		t.Fatalf("名单条数 = %d，want 2（去重）：%v", len(got), got)
	}
	// 空版本号忽略。
	if err := AddFailedVersion(dir, "  "); err != nil {
		t.Fatalf("空版本号 Add 应空操作：%v", err)
	}
	if got := ReadFailedVersions(dir); len(got) != 2 {
		t.Fatalf("空版本号不应入名单，条数 = %d", len(got))
	}
}

// TestPaths 验证路径派生与 .exe 后缀（与 install 脚本同款命名）。
func TestPaths(t *testing.T) {
	dir := "/opt/kite/bin"
	if got := MarkerPath(dir); got != filepath.Join(dir, MarkerName) {
		t.Fatalf("MarkerPath = %s", got)
	}
	if got := OldPath(dir); got != DaemonPath(dir)+OldSuffix {
		t.Fatalf("OldPath = %s", got)
	}
}

// TestPayloadDirEnvOverride 验证 env 覆盖优先于编译期默认。
func TestPayloadDirEnvOverride(t *testing.T) {
	want := filepath.Join(t.TempDir(), "custom-payload")
	t.Setenv(PayloadDirEnv, want)
	if got := PayloadDir(); got != want {
		t.Fatalf("PayloadDir() = %s，want env 覆盖值 %s", got, want)
	}
	// 留个文件证明目录可用（仅冒烟）。
	_ = os.MkdirAll(want, 0o755)
}
