package daemon

import (
	"context"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/mem"

	"github.com/lumenlanai/kite/wire"
)

// hostMetrics 是 daemon 周期采集的本机 host 资源指标（[#8]）：CPU% / 内存已用% / 各本地磁盘已用%（见 hostdisks.go）。
// 随心跳上行给 relay → web 机器卡片定时展示。常驻采样 goroutine 周期写缓存、心跳读缓存——避免每次心跳
// 现采（cpu.Percent 需两次采样差值、带 interval 会阻塞）。采集失败保留上次值（best-effort，绝不 panic
// 拖垮 daemon，红线 G1 降级可用）。跨平台：gopsutil/v4 对 linux/darwin/windows 全支持，磁盘枚举按 GOOS。
type hostMetrics struct {
	mu              sync.RWMutex
	fileDescriptors *wire.FileDescriptorUsage
	cpuPercent      float64
	memUsedPercent  float64
	diskUsedPercent float64 // 各盘里最满的一块
	disks           []wire.DiskUsage
	diskSrc         diskSource
}

// newHostMetrics 起常驻采样器，每 interval 采一次，立即返回（首采在后台 goroutine 里做）。
func newHostMetrics(ctx context.Context, interval time.Duration) *hostMetrics {
	h := &hostMetrics{diskSrc: systemDiskSource()}
	go h.run(ctx, interval)
	return h
}

func (h *hostMetrics) run(ctx context.Context, interval time.Duration) {
	h.sample() // 首采：cpu.Percent(0) 首次返 0、下一轮才有真值；其余指标即时可得
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			h.sample()
		}
	}
}

// sample 采一轮指标，单项失败仅跳过该项（保留上次值），不整体放弃、不 panic。
// 磁盘枚举与取用量放在锁外做，别让慢盘把心跳读缓存堵住。
func (h *hostMetrics) sample() {
	var cpuPct, memPct float64
	var cpuOK, memOK bool
	if p, err := cpu.Percent(0, false); err == nil && len(p) > 0 {
		cpuPct, cpuOK = p[0], true
	}
	if vm, err := mem.VirtualMemory(); err == nil && vm != nil {
		memPct, memOK = vm.UsedPercent, true
	}
	fds := sampleFileDescriptors()
	disks := h.diskSrc.collect()
	if len(disks) == 0 {
		// 枚举不出任何本地盘（受限环境）：回落到系统盘一块，和旧版同口径。
		if u, err := disk.Usage(systemDiskFallback()); err == nil && u != nil && u.Total > 0 {
			disks = []wire.DiskUsage{{Mount: systemDiskFallback(), TotalBytes: u.Total, UsedBytes: u.Used, UsedPercent: u.UsedPercent}}
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fileDescriptors = fds
	if cpuOK {
		h.cpuPercent = cpuPct
	}
	if memOK {
		h.memUsedPercent = memPct
	}
	if len(disks) > 0 {
		h.disks = disks
		h.diskUsedPercent = worstDiskPercent(disks)
	}
}

// snapshot 取当前缓存的指标（心跳填帧用）；disks 是拷贝，调用方可放心持有。
func (h *hostMetrics) snapshot() (cpuPct, memPct, diskPct float64, disks []wire.DiskUsage) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.cpuPercent, h.memUsedPercent, h.diskUsedPercent, append([]wire.DiskUsage(nil), h.disks...)
}

func (h *hostMetrics) descriptorSnapshot() *wire.FileDescriptorUsage {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.fileDescriptors == nil {
		return nil
	}
	copy := *h.fileDescriptors
	return &copy
}
