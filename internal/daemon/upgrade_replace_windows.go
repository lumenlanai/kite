//go:build windows

package daemon

import (
	"fmt"
	"os"
)

// replaceInstalledBinary 把新二进制落到 installPath、把当前留为 oldPath（回滚源）。
//
// Windows 真机修：Windows **不能覆盖/删除正在运行的 .exe**（文件被进程映像锁住）——
// 历史的「copyFilePreserve(当前→.old) + rename(.new→当前)」在 Windows 上必然 rename 失败（目标 .exe 被锁），
// 自更新永远卡在最后一步（rc3 收到 rc4 升级帧、下载+验签+自检全过，仅在 os.Rename(.new→.exe) 报错）。
//
// 但 Windows **允许 rename 运行中的 exe**（移动目录项，进程已打开的映像句柄/section 仍有效）——这正是
// Chrome 等自更新器的标准做法。故 Windows 路改为「把运行中的当前 exe **rename 走**作 .old（= 回滚源）→
// 再把新二进制 rename 到腾空的当前位置」。失败则回滚（.old rename 回原名，保 installPath 仍是可跑的旧版）。
func replaceInstalledBinary(installPath, newPath, oldPath string) error {
	// 清掉上次遗留的 .old（此时已无进程占用它）；残留且被占用时下面 rename 会失败 → 本轮放弃、下轮重试，
	// 不会变砖（installPath 仍是当前可跑的旧版）。
	_ = os.Remove(oldPath)
	// 把当前（正在运行的）exe rename 走作 .old——Windows 允许 rename 运行中 exe。
	if err := os.Rename(installPath, oldPath); err != nil {
		return fmt.Errorf("把运行中的 daemon.exe rename 为 .old 失败：%w", err)
	}
	// 目标名已腾空，把新二进制 rename 到当前位置。
	if err := os.Rename(newPath, installPath); err != nil {
		// 回滚：把刚挪走的旧版 rename 回原名，保证 installPath 仍是可执行的旧版（launcher 仍能拉起，不变砖）。
		if rbErr := os.Rename(oldPath, installPath); rbErr != nil {
			return fmt.Errorf("替换失败且回滚失败（installPath 缺失，须重跑 install）：替换=%v 回滚=%v", err, rbErr)
		}
		return fmt.Errorf("把新二进制 rename 到 daemon.exe 失败（已回滚旧版）：%w", err)
	}
	return nil
}
