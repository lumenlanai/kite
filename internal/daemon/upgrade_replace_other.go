//go:build !windows

package daemon

import (
	"fmt"
	"os"
)

// replaceInstalledBinary 把新二进制落到 installPath、把当前留为 oldPath（回滚源）。
//
// 非 Windows（Linux/macOS）：内核允许 rename 覆盖正在运行的可执行文件（旧 inode 被 unlink，运行中进程
// 仍持有旧映射照常跑）。故沿用已验证路径——先把当前**复制**为 .old（断电不留半截，copyFilePreserve 原子），
// 再 rename .new→当前。此实现与历史行为字节等价，不动已在 Linux 真栈验通的自更新主路。
func replaceInstalledBinary(installPath, newPath, oldPath string) error {
	if err := copyFilePreserve(installPath, oldPath); err != nil {
		return fmt.Errorf("备份当前二进制为 .old 失败：%w", err)
	}
	if err := os.Rename(newPath, installPath); err != nil {
		return fmt.Errorf("原子替换失败：%w", err)
	}
	return nil
}
