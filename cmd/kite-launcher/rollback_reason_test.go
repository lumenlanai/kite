package main

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/internal/selfupdate"
)

// 造一个「刚自更新完、带着升级标记」的 payload 目录。
func stagePendingUpgrade(t *testing.T, withPayload, withBackup bool) (dir string, logs *bytes.Buffer, logger *log.Logger) {
	t.Helper()
	dir = t.TempDir()
	if err := selfupdate.WritePending(dir, selfupdate.Pending{
		FromVersion: "v0.10.32-rc1", ToVersion: "v0.11.0",
	}); err != nil {
		t.Fatalf("写升级标记失败：%v", err)
	}
	if withPayload {
		if err := os.WriteFile(selfupdate.DaemonPath(dir), []byte("new"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if withBackup {
		if err := os.WriteFile(selfupdate.OldPath(dir), []byte("old"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	logs = &bytes.Buffer{}
	return dir, logs, log.New(logs, "", 0)
}

// Windows Defender 可隔离刚落盘的二进制，导致 payload 消失。
// launcher 的监督循环「decideRollback → stat 不存在 → sleep → continue」每转一圈自增一次计数，
// 这会把空转算作启动失败，即使新版此前已经成功连上过 relay。
//
// 这一条钉住：payload 不在磁盘上时**一次都不许计数**，且要立刻按「二进制被删」回滚。
func TestVanishedPayloadRollsBackWithoutBurningAttempts(t *testing.T) {
	dir, logs, logger := stagePendingUpgrade(t, false /*payload 已被删*/, true)

	decideRollback(dir, selfupdate.DaemonPath(dir), logger)

	if n := selfupdate.ReadAttempts(dir); n != 0 {
		t.Fatalf("一次都没拉起来过，不该计数，得到 %d", n)
	}
	if got := logs.String(); strings.Contains(got, "连崩") {
		t.Fatalf("不该说成崩溃循环——它没崩，是文件被删了：%s", got)
	}
	if !strings.Contains(logs.String(), "rolled-back-payload-vanished") {
		t.Fatalf("要如实标成「二进制消失」这一类：%s", logs.String())
	}
	// 回滚要真的发生：.old 换回原名，机器能继续用。
	if b, err := os.ReadFile(selfupdate.DaemonPath(dir)); err != nil || string(b) != "old" {
		t.Fatalf("没有回滚到旧版：err=%v 内容=%q", err, string(b))
	}
	if _, err := os.Stat(selfupdate.OldPath(dir)); err == nil {
		t.Fatal(".old 应当已被换回原名")
	}
	// 原因要记下来，界面才说得出人话。
	if got := selfupdate.ReadRollbackReasons(dir)["v0.11.0"]; got != selfupdate.ReasonPayloadVanished {
		t.Fatalf("回滚原因该记成 %q，得到 %q", selfupdate.ReasonPayloadVanished, got)
	}
	if _, present, _ := selfupdate.ReadPending(dir); present {
		t.Fatal("回滚后升级标记该清掉")
	}
}

// 真正的崩溃循环仍按原语义走，且原因要记成 crash-loop——两类必须分得开。
func TestRealCrashLoopStillRollsBackAndIsLabelledDifferently(t *testing.T) {
	dir, logs, logger := stagePendingUpgrade(t, true /*payload 在，只是起不来*/, true)
	daemon := selfupdate.DaemonPath(dir)

	for i := 0; i <= selfupdate.MaxLaunchAttempts; i++ {
		decideRollback(dir, daemon, logger)
	}

	if got := selfupdate.ReadRollbackReasons(dir)["v0.11.0"]; got != selfupdate.ReasonCrashLoop {
		t.Fatalf("回滚原因该记成 %q，得到 %q", selfupdate.ReasonCrashLoop, got)
	}
	if !strings.Contains(logs.String(), "连崩") {
		t.Fatalf("真崩溃循环仍该如实说连崩：%s", logs.String())
	}
	if b, _ := os.ReadFile(daemon); string(b) != "old" {
		t.Fatalf("崩溃循环该回滚到旧版，得到 %q", string(b))
	}
}

// 连回滚源都没了：不谎报回滚成功，如实告警并止损。
func TestVanishedPayloadWithoutBackupStopsHonestly(t *testing.T) {
	dir, logs, logger := stagePendingUpgrade(t, false, false /*连 .old 也没有*/)

	decideRollback(dir, selfupdate.DaemonPath(dir), logger)

	if !strings.Contains(logs.String(), "payload-vanished-no-backup") {
		t.Fatalf("无回滚源要单独如实说：%s", logs.String())
	}
	if strings.Contains(logs.String(), "rolled-back-payload-vanished") {
		t.Fatalf("没回滚成就不许说已回滚：%s", logs.String())
	}
	if _, present, _ := selfupdate.ReadPending(dir); present {
		t.Fatal("止损也要清标记，避免无限计数")
	}
	_ = filepath.Join
}
