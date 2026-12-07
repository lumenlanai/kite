package daemon

import "fmt"

// 🔴 这两段脚本都必须以显式 `exit 0` 收尾。
//
// 起因：用户在一台**干净的** Windows 上装不上，`service install` 只吐一行
// 「清理旧版 Windows 系统服务失败（请以管理员身份重试）: exit status 1:」——冒号后面是空的。
// 他已经是管理员，重试多少次都是同一句。
//
// 根因不在服务，恰恰在于**服务不存在**：`Get-Service -ErrorAction SilentlyContinue` 只压住了错误
// 的显示，没有压住 `$?`——找不到服务仍是一条 non-terminating error，`$?` 照样翻成 `$false`。而
// `powershell.exe -Command <script>` 在脚本结束时把 `$?` 直接当退出码用，于是**什么都没做的干净路径
// 反而以 1 退出，且因为错误被静默而输出为空**。同一个坑在 winStopProcessesScript 里也有：没有残留
// 进程时 `Get-Process` 同样让 `$?` 变 false，于是「停止残余 kite 进程失败」。
//
// 讽刺的是脏机器（服务真的在）能过这一步，干净机器过不去。 那轮只测了「服务存在但删不掉」，
// 没测「服务根本不存在」，因此漏掉了这一半。
//
// 显式 `exit 0` 让「本来就没什么可清理」如实成功；真正的失败仍由 `throw` / `-ErrorAction Stop` 抛出，
// PowerShell 对未捕获异常仍以非零码退出，fail closed 的边界一步没松。

// winStopProcessesScript 先停 launcher 再停 daemon，避免 launcher 在清理窗口把 daemon 再拉起。
// selfPID 只来自 os.Getpid，格式化为十进制常量，不接收用户输入。纯字符串构造独立于 Windows
// build tag，使停止边界可在本地测试门真实执行；Windows 调用点在 service_windows.go。
//
// 没有任何残留进程是**正常终态**（全新安装、或上一次已清理干净），必须成功返回——见文件头注释。
func winStopProcessesScript(selfPID int) string {
	return fmt.Sprintf(
		`$selfPID=%d; @("kite-launcher","kite-daemon") | ForEach-Object { Get-Process -Name $_ -ErrorAction SilentlyContinue | Where-Object { $_.Id -ne $selfPID } | Stop-Process -Force -ErrorAction Stop }; exit 0`,
		selfPID,
	)
}

// winRemoveLegacyServiceScript 清理以前由 kardianos 安装的 LocalSystem SCM 服务。
// 服务不存在（1060）或已经标记删除（1072）是正常幂等终态；存在但无管理员权限等其他错误仍
// fail closed，让 install/uninstall 明确失败，不能留下仍用旧账号凭据连接的后台执行者。
//
// 删除前显式 Dispose ServiceController：PowerShell 变量自己持有的 SCM handle 会延长
// marked-for-deletion 窗口，导致管理员重跑仍得到 1072。即使另有系统句柄令 1072 暂时持续，旧服务已经
// 停止且进入不可恢复的删除终态，也应继续迁移当前用户的计划任务/HKCU Run。
//
// 服务压根不存在是**最常见的正常终态**（新机器、或早已迁移过），必须成功返回——见文件头注释。
func winRemoveLegacyServiceScript() string {
	return `$service = Get-Service -Name "kite-daemon" -ErrorAction SilentlyContinue; if ($null -ne $service) { if ($service.Status -ne "Stopped") { Stop-Service -Name "kite-daemon" -Force -ErrorAction Stop; $service.WaitForStatus("Stopped", [TimeSpan]::FromSeconds(15)) }; $service.Dispose(); $service = $null; & sc.exe delete "kite-daemon" | Out-Null; if ($LASTEXITCODE -notin @(0, 1060, 1072)) { throw "sc.exe delete kite-daemon failed (exit=$LASTEXITCODE)" } }; exit 0`
}
