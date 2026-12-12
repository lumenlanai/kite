package daemon

import (
	"context"
	"runtime/metrics"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

type runtimeSelfCheckCounts struct {
	ptyFlushes  atomic.Int64
	ptyBytes    atomic.Int64
	menuRenders atomic.Int64
	convFrames  atomic.Int64
	convBytes   atomic.Int64
}

func (p *ProcSupervisor) startRuntimeSelfCheck(ctx context.Context, log *zap.Logger) {
	if log == nil || ctx == nil {
		return
	}
	go func() {
		samples := []metrics.Sample{
			{Name: "/cpu/classes/gc/total:cpu-seconds"},
			{Name: "/cpu/classes/user:cpu-seconds"},
			{Name: "/cpu/classes/total:cpu-seconds"},
			{Name: "/gc/heap/live:bytes"},
			{Name: "/sched/goroutines:goroutines"},
		}
		metrics.Read(samples)
		lastGC, lastUser, lastTotal := samples[0].Value.Float64(), samples[1].Value.Float64(), samples[2].Value.Float64()
		ticker := time.NewTicker(10 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				metrics.Read(samples)
				gc, user, total := samples[0].Value.Float64(), samples[1].Value.Float64(), samples[2].Value.Float64()
				var gcPct, userPct float64
				if elapsed := total - lastTotal; elapsed > 0 {
					gcPct = 100 * (gc - lastGC) / elapsed
					userPct = 100 * (user - lastUser) / elapsed
				}
				lastGC, lastUser, lastTotal = gc, user, total
				p.mu.Lock()
				sessions := len(p.sessions)
				p.mu.Unlock()
				c := &p.runtimeCheck
				log.Info("daemon 资源自检", zap.Float64("gcCPUPct", gcPct), zap.Float64("userCPUPct", userPct),
					zap.Float64("heapLiveMB", float64(samples[3].Value.Uint64())/(1<<20)),
					zap.Uint64("goroutines", samples[4].Value.Uint64()), zap.Int("sessions", sessions),
					zap.Int64("ptyFlushes", c.ptyFlushes.Swap(0)), zap.Int64("ptyBytes", c.ptyBytes.Swap(0)),
					zap.Int64("menuRenders", c.menuRenders.Swap(0)), zap.Int64("convFrames", c.convFrames.Swap(0)),
					zap.Int64("convBytes", c.convBytes.Swap(0)))
			}
		}
	}()
}
