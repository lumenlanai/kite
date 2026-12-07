//go:build !windows

package daemon

import "testing"

// 屏幕取自 2026-11-04 Claude Code 2.1.318 真机（tty-launch 组内运行）：/clear 已执行、回滚区仍留着旧对话。
func TestClearedScreenJudgesByLastBanner(t *testing.T) {
	const banner = " ▐▛███▛█   Claude Code v2.1.318\n"
	pending := banner + "❯ OK-ALPHA：番茄炒蛋\n● 需要准备：番茄、鸡蛋\n────\n❯ /clear\n────\n"
	done := pending + banner + "❯ /clear\n────\n❯ \n────\n"
	if clearedScreen(pending) {
		t.Fatal("/clear 还在输入框里、没执行时不应判清空")
	}
	if !clearedScreen(done) {
		t.Fatal("新横幅在旧对话之后：已清空（回滚区残留不算）")
	}
	if !clearedScreen(banner + "❯ \n") {
		t.Fatal("整屏清空也应判清空")
	}
}
