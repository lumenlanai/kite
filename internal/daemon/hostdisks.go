package daemon

import (
	"regexp"
	"sort"
	"strings"

	"github.com/shirou/gopsutil/v4/disk"

	"github.com/lumenlanai/kite/wire"
)

// 本机磁盘占用：覆盖「用户看得见的本地固定磁盘」，而不是只看系统盘一块。
//   - Windows：各盘符（C: / D: …），只算固定盘；光驱、网络盘、可移动盘不算。
//   - Linux：真磁盘文件系统（ext4 / xfs / btrfs / zfs / ntfs…），排除 tmpfs / overlay / squashfs / loop / snap 等
//     伪文件系统与可移动介质挂载点；同一块设备挂多次（btrfs 子卷、容器里的 bind 挂载）只算一次。
//   - macOS：用户数据卷（/System/Volumes/Data，显示成「/」）与外接的本地卷；系统只读卷与隐藏卷不算，
//     同一 APFS 容器里的各个卷共享一份空间，按容器去重。
// 枚举与取用量都可注入（diskSource），按系统的过滤规则是纯函数（selectDisks），单测不用真机。

// maxReportedDisks 是一次心跳最多带几块盘（防异常机器把帧撑大）。
const maxReportedDisks = 16

// diskPart 是一个候选挂载点（尚未过滤）。
type diskPart struct {
	Device   string // 设备（/dev/sda1、C:、zpool/dataset）
	Mount    string // 挂载点（取用量的路径）
	Fstype   string
	ReadOnly bool
	Hidden   bool   // macOS nobrowse：系统隐藏卷
	Class    string // 仅 Windows 填：fixed / removable / remote / cdrom
	Label    string // 对用户显示的名字；空则用 Mount
	VolLabel string // 卷标（仅 Windows 读得到）；原样随明细上报，网页显示为盘符后的短标签
}

// diskSource 是磁盘枚举 + 取用量的两个注入点。
type diskSource struct {
	goos  string
	list  func() ([]diskPart, error)
	usage func(path string) (*disk.UsageStat, error)
}

// collect 采一轮：枚举 → 过滤 → 逐盘取用量。取用量失败的盘跳过；一块都没有则返回 nil（调用方回落到系统盘）。
func (s diskSource) collect() []wire.DiskUsage {
	parts, err := s.list()
	if err != nil && len(parts) == 0 {
		return nil
	}
	var out []wire.DiskUsage
	for _, p := range selectDisks(s.goos, parts) {
		u, err := s.usage(p.Mount)
		if err != nil || u == nil || u.Total == 0 {
			continue
		}
		name := p.Label
		if name == "" {
			name = p.Mount
		}
		out = append(out, wire.DiskUsage{Mount: name, Label: p.VolLabel, TotalBytes: u.Total, UsedBytes: u.Used, UsedPercent: u.UsedPercent})
		if len(out) >= maxReportedDisks {
			break
		}
	}
	return out
}

// worstDiskPercent 取各盘里最满的那块（旧字段 diskUsedPercent 的口径）。
func worstDiskPercent(disks []wire.DiskUsage) float64 {
	var worst float64
	for _, d := range disks {
		if d.UsedPercent > worst {
			worst = d.UsedPercent
		}
	}
	return worst
}

// linuxDiskFS 是认作「本地磁盘」的文件系统白名单。白名单比黑名单稳：新出现的伪文件系统默认不算。
var linuxDiskFS = map[string]bool{
	"ext2": true, "ext3": true, "ext4": true, "xfs": true, "btrfs": true, "zfs": true, "f2fs": true,
	"ntfs": true, "ntfs3": true, "fuseblk": true, "jfs": true, "reiserfs": true, "bcachefs": true,
}

// 可移动介质 / 容器与沙箱的挂载位置：不是用户自己的固定盘。
var linuxSkipMountPrefix = []string{"/media/", "/run/media/", "/snap/", "/var/snap/", "/var/lib/docker/", "/var/lib/containers/", "/var/lib/kubelet/", "/mnt/wsl"}

var darwinContainerRE = regexp.MustCompile(`^(/dev/disk\d+)`)

const darwinDataVolume = "/System/Volumes/Data"

// selectDisks 按系统规则过滤并去重，返回稳定顺序（Windows 按盘符；其余根在前、其余按挂载点）。
func selectDisks(goos string, parts []diskPart) []diskPart {
	var picked []diskPart
	switch goos {
	case "windows":
		for _, p := range parts {
			if p.Class == "fixed" && p.Mount != "" {
				p.Label = strings.TrimRight(strings.TrimRight(p.Mount, `\`), "/")
				picked = append(picked, p)
			}
		}
		sort.SliceStable(picked, func(i, j int) bool { return strings.ToUpper(picked[i].Label) < strings.ToUpper(picked[j].Label) })
		return dedupeBy(picked, func(p diskPart) string { return strings.ToUpper(p.Label) })
	case "darwin":
		for _, p := range parts {
			if p.Mount == darwinDataVolume {
				p.Label = "/"
			} else if p.ReadOnly || p.Hidden || strings.HasPrefix(p.Mount, "/System/Volumes/") || strings.HasPrefix(p.Mount, "/private/") {
				continue
			}
			if p.Fstype != "apfs" && p.Fstype != "hfs" && p.Fstype != "exfat" && p.Fstype != "msdos" && p.Fstype != "ntfs" {
				continue
			}
			picked = append(picked, p)
		}
		// 同一 APFS 容器共享空间：按 /dev/diskN 去重，用户数据卷优先。
		sort.SliceStable(picked, func(i, j int) bool { return (picked[i].Label == "/") && picked[j].Label != "/" })
		picked = dedupeBy(picked, func(p diskPart) string {
			if m := darwinContainerRE.FindString(p.Device); m != "" {
				return m
			}
			return p.Device + "|" + p.Mount
		})
	default: // linux 与其它类 Unix
		for _, p := range parts {
			if !linuxDiskFS[p.Fstype] || strings.HasPrefix(p.Device, "/dev/loop") || p.Mount == "" {
				continue
			}
			if p.Fstype != "zfs" && !strings.HasPrefix(p.Device, "/dev/") {
				continue
			}
			skip := false
			for _, pre := range linuxSkipMountPrefix {
				if strings.HasPrefix(p.Mount, pre) {
					skip = true
					break
				}
			}
			if !skip {
				picked = append(picked, p)
			}
		}
		// 同一设备的多次挂载只算一次，留最浅的挂载点（根优先）。zfs 按存储池算（数据集共享池空间）。
		sort.SliceStable(picked, func(i, j int) bool { return mountRank(picked[i].Mount) < mountRank(picked[j].Mount) })
		picked = dedupeBy(picked, func(p diskPart) string {
			if p.Fstype == "zfs" {
				return "zfs:" + strings.SplitN(p.Device, "/", 2)[0]
			}
			return p.Device
		})
	}
	sort.SliceStable(picked, func(i, j int) bool { return mountRank(mountOf(picked[i])) < mountRank(mountOf(picked[j])) })
	return picked
}

func mountOf(p diskPart) string {
	if p.Label != "" {
		return p.Label
	}
	return p.Mount
}

// mountRank：根最前，其余按路径深度再按字典序（拼成可比较的串）。
func mountRank(m string) string {
	if m == "/" {
		return "0"
	}
	return "1" + string(rune('0'+min(strings.Count(m, "/"), 9))) + m
}

func dedupeBy(in []diskPart, key func(diskPart) string) []diskPart {
	seen := map[string]bool{}
	out := make([]diskPart, 0, len(in))
	for _, p := range in {
		k := key(p)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, p)
	}
	return out
}
