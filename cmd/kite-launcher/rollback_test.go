package main

import (
	"io"
	"log"
	"os"
	"testing"

	"github.com/lumenlanai/kite/internal/selfupdate"
)

// quietLogger 是丢弃输出的 logger（测试不污染）。
func quietLogger() *log.Logger { return log.New(io.Discard, "", 0) }

// writeBin 在 dir 写一个内容为 content 的「二进制」文件（测试用占位，区分 new/old）。
func writeBin(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("写 %s: %v", path, err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s: %v", path, err)
	}
	return string(b)
}

// TestDecideRollback_NoMarker：稳态无升级标记 → 不计数、不动二进制。
func TestDecideRollback_NoMarker(t *testing.T) {
	dir := t.TempDir()
	daemon := selfupdate.DaemonPath(dir)
	writeBin(t, daemon, "NEW")

	decideRollback(dir, daemon, quietLogger())

	if readFile(t, daemon) != "NEW" {
		t.Fatal("无标记不应改动 daemon 二进制")
	}
	if n := selfupdate.ReadAttempts(dir); n != 0 {
		t.Fatalf("无标记不应计数，得 %d", n)
	}
}

// TestDecideRollback_GivesChances：有标记但未超上限 → 放行新版（仅累加计数，不回滚）。
func TestDecideRollback_GivesChances(t *testing.T) {
	dir := t.TempDir()
	daemon := selfupdate.DaemonPath(dir)
	writeBin(t, daemon, "NEW")
	writeBin(t, selfupdate.OldPath(dir), "OLD")
	if err := selfupdate.WritePending(dir, selfupdate.Pending{FromVersion: "vCUR", ToVersion: "vNEXT"}); err != nil {
		t.Fatal(err)
	}

	// 前 MaxLaunchAttempts 次带标记启动都应放行（给新版机会），不回滚。
	for i := 1; i <= selfupdate.MaxLaunchAttempts; i++ {
		decideRollback(dir, daemon, quietLogger())
		if readFile(t, daemon) != "NEW" {
			t.Fatalf("第 %d 次：上限内不应回滚（daemon 应仍是 NEW）", i)
		}
		if _, present, _ := selfupdate.ReadPending(dir); !present {
			t.Fatalf("第 %d 次：上限内标记不应被清", i)
		}
		if n := selfupdate.ReadAttempts(dir); n != i {
			t.Fatalf("第 %d 次：计数 = %d，want %d", i, n, i)
		}
	}
}

// TestDecideRollback_RollsBackAfterCrashLoop：超上限 + 有 .old → 回滚到旧版 + 记坏版本 + 清标记。
func TestDecideRollback_RollsBackAfterCrashLoop(t *testing.T) {
	dir := t.TempDir()
	daemon := selfupdate.DaemonPath(dir)
	writeBin(t, daemon, "NEW")
	writeBin(t, selfupdate.OldPath(dir), "OLD")
	if err := selfupdate.WritePending(dir, selfupdate.Pending{FromVersion: "vCUR", ToVersion: "vNEXT"}); err != nil {
		t.Fatal(err)
	}

	// 连续启动直到超过上限（上限内放行，第 N+1 次回滚）。
	for i := 0; i <= selfupdate.MaxLaunchAttempts; i++ {
		decideRollback(dir, daemon, quietLogger())
	}

	if got := readFile(t, daemon); got != "OLD" {
		t.Fatalf("超上限应回滚到 OLD，得 %q", got)
	}
	if !selfupdate.IsFailedVersion(dir, "vNEXT") {
		t.Fatal("回滚应把坏版本 vNEXT 记入 failed-versions")
	}
	if _, present, _ := selfupdate.ReadPending(dir); present {
		t.Fatal("回滚后应清升级标记")
	}
	if n := selfupdate.ReadAttempts(dir); n != 0 {
		t.Fatalf("回滚后应清计数，得 %d", n)
	}
	// .old 已被 rename 走，不应残留。
	if _, err := os.Stat(selfupdate.OldPath(dir)); !os.IsNotExist(err) {
		t.Fatal(".old 应已被 rename 为 daemon（不残留）")
	}
}

// TestDecideRollback_NoBackup：超上限但无 .old → 仅清标记止损，不动 daemon（诚实降级，不假装回滚）。
func TestDecideRollback_NoBackup(t *testing.T) {
	dir := t.TempDir()
	daemon := selfupdate.DaemonPath(dir)
	writeBin(t, daemon, "NEW")
	// 故意不写 .old。
	if err := selfupdate.WritePending(dir, selfupdate.Pending{FromVersion: "vCUR", ToVersion: "vNEXT"}); err != nil {
		t.Fatal(err)
	}

	for i := 0; i <= selfupdate.MaxLaunchAttempts; i++ {
		decideRollback(dir, daemon, quietLogger())
	}

	if got := readFile(t, daemon); got != "NEW" {
		t.Fatalf("无 .old 不应改动 daemon，得 %q", got)
	}
	if _, present, _ := selfupdate.ReadPending(dir); present {
		t.Fatal("无 .old 也应清标记止损（避免无限计数）")
	}
}
