//go:build windows

package daemon

import (
	"context"
	"strings"
)

// openURL 在默认浏览器打开 url（Windows）。
//
// 不用 pkg/browser：它在 Windows 是 `cmd /c start <url>`，cmd.exe 是控制台子系统程序、起进程没设无窗口
// 标志 → 弹出一个一闪而过的黑色 cmd 窗口（用户真机反馈：设备授权弹浏览器时闪黑框）。这里同样靠
// `cmd /c start` 经 ShellExecute 拉默认浏览器（最稳、能力等同 pkg/browser），但经 newSysCmd 工厂统一加
// 无窗口标志（CREATE_NO_WINDOW + HideWindow）把那个 cmd 控制台窗口压掉——cmd 隐藏运行、瞬退，`start`
// 照常拉起浏览器（独立 GUI 进程，不受无窗口标志影响）。此处是 fire-and-forget 普通子进程、**非 ConPTY**。
func openURL(url string) error {
	// `start` 把首个带引号参数当窗口标题，故传空标题 ""；url 里的 & 在 cmd 下需转义为 ^&。
	cmd := newSysCmd(context.Background(), "cmd", "/c", "start", "", strings.ReplaceAll(url, "&", "^&"))
	// cmd /c start 拉起浏览器后立即退出（start 非阻塞），Run 很快返回，不等浏览器关闭。
	return cmd.Run()
}
