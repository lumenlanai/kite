package daemon

import (
	"strings"
	"testing"
)

func TestWinStopProcessesScriptStopsLauncherAndDaemonButNotCaller(t *testing.T) {
	script := winStopProcessesScript(4242)
	if !strings.Contains(script, `@("kite-launcher","kite-daemon")`) {
		t.Fatalf("停止脚本必须覆盖 launcher 与 daemon，got %s", script)
	}
	if !strings.Contains(script, "$selfPID=4242") || !strings.Contains(script, "$_.Id -ne $selfPID") {
		t.Fatalf("停止脚本必须排除当前 service CLI 进程，got %s", script)
	}
	if !strings.Contains(script, "Stop-Process -Force -ErrorAction Stop") {
		t.Fatalf("停止失败必须 fail closed，got %s", script)
	}
}

func TestWinRemoveLegacyServiceScriptIsIdempotentAndFailClosed(t *testing.T) {
	script := winRemoveLegacyServiceScript()
	for _, want := range []string{
		`Get-Service -Name "kite-daemon" -ErrorAction SilentlyContinue`,
		`Stop-Service -Name "kite-daemon" -Force -ErrorAction Stop`,
		`$service.Dispose()`,
		`sc.exe delete "kite-daemon"`,
		`$LASTEXITCODE -notin @(0, 1060, 1072)`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("旧 SCM 清理脚本缺少 %q: %s", want, script)
		}
	}
	if strings.Contains(script, `$LASTEXITCODE -ne 0`) {
		t.Fatalf("旧 SCM 清理不得把 1060（已不存在）或 1072（已标记删除）误判为权限失败: %s", script)
	}
	waitAt := strings.Index(script, `$service.WaitForStatus("Stopped"`)
	disposeAt := strings.Index(script, `$service.Dispose()`)
	deleteAt := strings.Index(script, `sc.exe delete "kite-daemon"`)
	if waitAt < 0 || disposeAt < 0 || deleteAt < 0 || !(waitAt < disposeAt && disposeAt < deleteAt) {
		t.Fatalf("旧服务必须先确认停止，再释放自身 SCM handle，最后删除：wait=%d dispose=%d delete=%d script=%s",
			waitAt, disposeAt, deleteAt, script)
	}
}

// 干净机器上「什么都不用清理」必须如实成功。
//
// 真机现场：用户在一台没有旧服务的 Windows 上装不上，只拿到一行
// 「清理旧版 Windows 系统服务失败（请以管理员身份重试）: exit status 1:」——冒号后面空的。
// 他已经是管理员。根因是 `-ErrorAction SilentlyContinue` 只压住错误显示、没压住 `$?`，
// 而 `powershell.exe -Command` 把 `$?` 直接翻成退出码，于是干净路径反而以 1 退出、且无任何输出。
// 显式 `exit 0` 是这条路径唯一的成功保证，删掉它现场立刻复现。
func TestWinScriptsExitZeroWhenNothingToClean(t *testing.T) {
	for name, script := range map[string]string{
		"停止残余进程":  winStopProcessesScript(4242),
		"清理旧 SCM": winRemoveLegacyServiceScript(),
	} {
		if !strings.HasSuffix(strings.TrimSpace(script), "exit 0") {
			t.Errorf("%s 脚本必须以 exit 0 收尾，否则「本来就没什么可清理」会被 $? 翻成失败退出码: %s", name, script)
		}
	}
}

// exit 0 只兜「无事可做」，不得把真正的失败也一并吞成成功：删服务拿到未知退出码仍须 throw，
// 停进程失败仍须 -ErrorAction Stop。两者都会让 PowerShell 以非零码退出，fail closed 不松动。
func TestWinScriptsStillFailClosedOnRealErrors(t *testing.T) {
	if !strings.Contains(winRemoveLegacyServiceScript(), "throw") {
		t.Error("旧 SCM 清理遇未知退出码仍须 throw，不能被 exit 0 吞掉")
	}
	if !strings.Contains(winStopProcessesScript(1), "Stop-Process -Force -ErrorAction Stop") {
		t.Error("停进程失败仍须 fail closed，不能被 exit 0 吞掉")
	}
}
