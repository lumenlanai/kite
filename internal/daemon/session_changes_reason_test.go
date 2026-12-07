//go:build !windows

package daemon

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

// file.stat 的 reason：不存在 / 工作目录外 / 目录 / 没权限 / 特殊文件分得开。
func TestStatPaths_Reason(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Fatal("这条用例要在非 root 账号下跑：root 不受目录权限限制，测不出 denied")
	}
	root := t.TempDir()
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "f.txt"), []byte("f"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "x.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	paths := []string{
		filepath.Join(root, "a.txt"),
		filepath.Join(root, "gone.txt"),
		filepath.Join(other, "x.txt"),
		filepath.Join(root, "sub"),
		filepath.Join(locked, "f.txt"),
		filepath.Join(root, "pipe"),
		"../escape.txt",
	}
	got, err := statPathsInRoot(root, nil, paths)
	if err != nil {
		t.Fatal(err)
	}
	want := []wire.FileStatEntry{
		{Path: paths[0], Exists: true, Kind: wire.FileStatKindFile, RelPath: "a.txt", Size: 1},
		{Path: paths[1], Reason: wire.FileStatReasonMissing},
		{Path: paths[2], Reason: wire.FileStatReasonOutside},
		{Path: paths[3], Exists: true, Kind: wire.FileStatKindDir, RelPath: "sub"},
		{Path: paths[4], Reason: wire.FileStatReasonDenied},
		{Path: paths[5], Reason: wire.FileStatReasonNotFile},
		{Path: paths[6], Reason: wire.FileStatReasonOutside},
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s: got %#v; want %#v", paths[i], got[i], want[i])
		}
	}
}
