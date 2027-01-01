package relay

import (
	"context"
	rtmetrics "runtime/metrics"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/schedule"
)

const (
	memoryCheckEvery = 5 * time.Second
	// memoryWarnEvery：垃圾回收让占用来回起落，按时间限频，不按「降下去再升上来」重报。
	memoryWarnEvery = 5 * time.Minute
)

// memoryWatch 在占用接近上限时留一条记录，供事后查是什么占着内存。
type memoryWatch struct {
	limit    int64 // 字节；0 = 不知道上限，不检查
	warnedAt time.Time
}

func init() { registerSchedule("sb", memoryWatchJob) }

func memoryWatchJob(a *App) (schedule.Spec, schedule.RunFunc) {
	if res := readHostResources(); res.MemKnown {
		a.memoryWatch.limit = res.MemMiB << 20
	}
	return schedule.Spec{
			Name: "relay.memory.watch", Every: memoryCheckEvery, IdleMax: memoryCheckEvery, FixedInterval: true,
			Scope: schedule.Local, NoDB: true,
			Probe: func(context.Context) (bool, error) { return a.memoryWatch.limit > 0, nil },
		}, func(context.Context) (schedule.Outcome, error) {
			if a.checkMemory(time.Now()) {
				return schedule.Worked, nil
			}
			return schedule.Idle, nil
		}
}

// checkMemory 占用到上限的 85% 时记一条日志，返回是否记了。日志只有合计数，不带对话编号和用户信息。
func (a *App) checkMemory(now time.Time) bool {
	w := &a.memoryWatch
	used, live := processMemory()
	if w.limit <= 0 || used < w.limit/100*85 || (!w.warnedAt.IsZero() && now.Sub(w.warnedAt) < memoryWarnEvery) {
		return false
	}
	w.warnedAt = now
	fields := []zap.Field{zap.Int64("usedBytes", used), zap.Int64("limitBytes", w.limit), zap.Int64("liveHeapBytes", live)}
	for kind, held := range a.heldMemory() {
		fields = append(fields, zap.Int(kind+"Items", held.Items), zap.Int64(kind+"Bytes", held.Bytes))
	}
	a.log.Warn("kite-relay: 内存接近上限", fields...)
	return true
}

// processMemory 返回 Go 运行时占着的内存（与内存软上限同一口径）和上次回收后仍存活的堆。
func processMemory() (used, live int64) {
	samples := []rtmetrics.Sample{
		{Name: "/memory/classes/total:bytes"}, {Name: "/memory/classes/heap/released:bytes"}, {Name: "/gc/heap/live:bytes"},
	}
	rtmetrics.Read(samples)
	return int64(samples[0].Value.Uint64() - samples[1].Value.Uint64()), int64(samples[2].Value.Uint64())
}

// heldMemory 按种类汇总常驻内容：终端画面、最近事件、已解码记录、未写完的档案上传。
func (a *App) heldMemory() map[string]heldMemory {
	screens, events := a.sessions.heldMemory()
	recordCache.mu.Lock()
	records := heldMemory{Items: len(recordCache.entries), Bytes: int64(recordCache.bytes)}
	recordCache.mu.Unlock()
	var uploads heldMemory
	a.docUploadMu.Lock()
	for _, u := range a.docUploads {
		uploads.Items++
		uploads.Bytes += int64(u.buf.Cap())
	}
	a.docUploadMu.Unlock()
	return map[string]heldMemory{"screens": screens, "recentEvents": events, "records": records, "uploads": uploads}
}
