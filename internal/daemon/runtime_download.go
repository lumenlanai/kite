package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/lib/runtimedl"
	"github.com/lumenlanai/kite/wire"
)

type runtimeDownloadKey struct{}

// runtimeProgressEvery 是同一家进度推送的最小间隔；状态变化与最后一次进度不受它限制。
const runtimeProgressEvery = 2 * time.Second

// runtimeDownloadMeter 是安装进度的唯一写者：它看得到这次安装尝试里所有真实入网的字节
// （含分包、Node、索引之外的一切下载），既记下载量统计，也写 snapshot.Progress 并限频推送。
type runtimeDownloadMeter struct {
	mu     sync.Mutex
	value  wire.UpdateDownload
	update func(wire.UpdateDownload)
	// total 是这次计划要下载的字节；0 = 总量未知（npm 树锁里没有包大小）。
	total       int64
	lastPublish time.Time
	snapMu      *sync.Mutex
	snapshot    *runtimeInstallSnapshot
	notify      func()
	now         func() time.Time
}

func runtimeTrackDownload(ctx context.Context, version string, mu *sync.Mutex, snapshot *runtimeInstallSnapshot, notify func(), now func() time.Time) (context.Context, *runtimeDownloadMeter) {
	meter := &runtimeDownloadMeter{value: wire.UpdateDownload{Version: version, Mode: wire.UpdateDownloadFull}, snapMu: mu, snapshot: snapshot, notify: notify, now: now, update: func(value wire.UpdateDownload) {
		mu.Lock()
		snapshot.Download = &value
		mu.Unlock()
	}}
	mu.Lock()
	snapshot.Progress = nil
	mu.Unlock()
	meter.update(meter.value)
	ctx = context.WithValue(ctx, runtimeDownloadKey{}, meter)
	return runtimedl.WithByteObserver(ctx, meter.add), meter
}

// writeProgressLocked 写 snapshot.Progress；调用方持有 meter.mu。总量已知时已下载量不超过总量。
func (meter *runtimeDownloadMeter) writeProgressLocked(done int64) {
	if meter.total > 0 {
		done = min(done, meter.total)
	}
	meter.snapMu.Lock()
	meter.snapshot.Progress = &wire.AgentInstallProgress{DoneBytes: done, TotalBytes: meter.total}
	meter.snapMu.Unlock()
}

// setTotal 在计划算出后调用：进度从 {0, n} 开始。
func (meter *runtimeDownloadMeter) setTotal(n int64) {
	meter.mu.Lock()
	meter.total = n
	meter.writeProgressLocked(meter.value.Bytes)
	meter.mu.Unlock()
	meter.notify()
}

// add 记下 n 个入网字节；进度推送每 runtimeProgressEvery 最多一次，推送时不持任何锁。
func (meter *runtimeDownloadMeter) add(n int64) {
	meter.mu.Lock()
	meter.value.Bytes += n
	meter.update(meter.value)
	meter.writeProgressLocked(meter.value.Bytes)
	now := meter.now()
	publish := meter.lastPublish.IsZero() || now.Sub(meter.lastPublish) >= runtimeProgressEvery
	if publish {
		meter.lastPublish = now
	}
	meter.mu.Unlock()
	if publish {
		meter.notify()
	}
}

// finish 在装好时把进度补满并推送一次。
func (meter *runtimeDownloadMeter) finish() {
	meter.mu.Lock()
	m := max(meter.total, meter.value.Bytes)
	meter.snapMu.Lock()
	meter.snapshot.Progress = &wire.AgentInstallProgress{DoneBytes: m, TotalBytes: m}
	meter.snapMu.Unlock()
	meter.mu.Unlock()
	meter.notify()
}
func runtimeDownloadMode(ctx context.Context, mode string) {
	meter, _ := ctx.Value(runtimeDownloadKey{}).(*runtimeDownloadMeter)
	if meter == nil {
		return
	}
	meter.mu.Lock()
	defer meter.mu.Unlock()
	meter.value.Mode = mode
	meter.update(meter.value)
}
func (meter *runtimeDownloadMeter) current() wire.UpdateDownload {
	meter.mu.Lock()
	defer meter.mu.Unlock()
	return meter.value
}
func (meter *runtimeDownloadMeter) persist(root string) {
	if err := runtimeAtomicJSON(filepath.Join(root, ".last-download"), meter.current()); err != nil {
		zap.L().Warn("cannot save runtime download reading", zap.Error(err))
	}
}
func runtimeLastDownload(root, version string) *wire.UpdateDownload {
	file := filepath.Join(root, ".last-download")
	st, err := os.Lstat(file)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 4096 {
		return nil
	}
	raw, err := os.ReadFile(file)
	var value wire.UpdateDownload
	if err != nil || json.Unmarshal(raw, &value) != nil || value.Version != version || value.Bytes < 0 {
		return nil
	}
	if value.Mode != wire.UpdateDownloadFull && value.Mode != wire.UpdateDownloadDelta && value.Mode != wire.UpdateDownloadCompressed {
		return nil
	}
	return &value
}
