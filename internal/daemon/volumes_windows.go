//go:build windows

package daemon

import "golang.org/x/sys/windows"

// listVolumes 枚举本机所有盘符根（C:\、D:\…），供目录浏览器在 Windows 上横向切换盘符。
//
// Windows 多盘符无公共父目录：用户在 C:\Users\foo 浏览时无法靠「上级」走到 D 盘，
// 故每次目录响应都附带全部盘符列表（GetLogicalDrives 返回 26 位 bitmask，bit i=1 表示盘符 A+i 存在）。
func listVolumes() []string {
	mask, err := windows.GetLogicalDrives()
	if err != nil || mask == 0 {
		return nil
	}
	var vols []string
	for i := 0; i < 26; i++ {
		if mask&(1<<uint(i)) != 0 {
			vols = append(vols, string(rune('A'+i))+":\\")
		}
	}
	return vols
}

// listFixedVolumes 只留本机固定盘（DRIVE_FIXED），供 git 仓库扫描当默认扫描根。
//
// 与 listVolumes 分成两个函数是有理由的：**切换条该列全，扫描根不该**。
// 切换条是用户自己点的，他要去 U 盘或网络盘上翻就该翻得到；扫描是代替用户遍历，
// 把一块无响应的网络盘或空光驱放进扫描根，一次 Stat 就能占掉逐操作 deadline 的一整格，
// 代价却落在别的盘上——它们因此扫不完，而用户看到的只是「仓不全」。
func listFixedVolumes() []string {
	var fixed []string
	for _, vol := range listVolumes() {
		root, err := windows.UTF16PtrFromString(vol)
		if err != nil {
			continue
		}
		if windows.GetDriveType(root) == windows.DRIVE_FIXED {
			fixed = append(fixed, vol)
		}
	}
	return fixed
}
