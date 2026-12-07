//go:build windows

package daemon

import (
	"runtime"

	"github.com/shirou/gopsutil/v4/disk"
	"golang.org/x/sys/windows"
)

// systemDiskSource 是真机的磁盘来源：按盘符逐个问 GetDriveType，只有固定盘会被 selectDisks 留下。
func systemDiskSource() diskSource {
	return diskSource{goos: runtime.GOOS, list: listDrives, usage: disk.Usage}
}

func listDrives() ([]diskPart, error) {
	mask, err := windows.GetLogicalDrives()
	if err != nil {
		return nil, err
	}
	var out []diskPart
	for i := 0; i < 26; i++ {
		if mask&(1<<uint(i)) == 0 {
			continue
		}
		root := string(rune('A'+i)) + `:\`
		p, perr := windows.UTF16PtrFromString(root)
		if perr != nil {
			continue
		}
		class := ""
		switch windows.GetDriveType(p) {
		case windows.DRIVE_FIXED:
			class = "fixed"
		case windows.DRIVE_REMOVABLE:
			class = "removable"
		case windows.DRIVE_REMOTE:
			class = "remote"
		case windows.DRIVE_CDROM:
			class = "cdrom"
		}
		part := diskPart{Device: root, Mount: root, Class: class}
		if class == "fixed" { // 只读固定盘的卷标：可移动 / 光驱 / 网络盘不去碰（会唤醒或卡住）
			part.VolLabel = volumeLabel(p)
		}
		out = append(out, part)
	}
	return out, nil
}

// systemDiskFallback 是枚举不出任何磁盘时回落的系统盘。
func systemDiskFallback() string { return `C:\` }

// volumeLabel 读卷标；没设卷标或读不到都返回空串。
func volumeLabel(root *uint16) string {
	buf := make([]uint16, windows.MAX_PATH+1)
	if err := windows.GetVolumeInformation(root, &buf[0], uint32(len(buf)), nil, nil, nil, nil, 0); err != nil {
		return ""
	}
	return windows.UTF16ToString(buf)
}
