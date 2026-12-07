//go:build !windows

package daemon

import (
	"runtime"
	"slices"

	"github.com/shirou/gopsutil/v4/disk"
)

// systemDiskSource 是真机的磁盘来源：gopsutil 取全部挂载（all=true），过滤交给 selectDisks。
func systemDiskSource() diskSource {
	return diskSource{goos: runtime.GOOS, list: listMounts, usage: disk.Usage}
}

func listMounts() ([]diskPart, error) {
	ps, err := disk.Partitions(true)
	out := make([]diskPart, 0, len(ps))
	for _, p := range ps {
		out = append(out, diskPart{
			Device: p.Device, Mount: p.Mountpoint, Fstype: p.Fstype,
			ReadOnly: slices.Contains(p.Opts, "ro"), Hidden: slices.Contains(p.Opts, "nobrowse"),
		})
	}
	return out, err
}

// systemDiskFallback 是枚举不出任何磁盘时回落的系统盘。
func systemDiskFallback() string { return "/" }
