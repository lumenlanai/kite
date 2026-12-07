package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/lib/runtimedl"
	"github.com/lumenlanai/kite/wire"
)

type runtimeDownloadKey struct{}
type runtimeDownloadMeter struct {
	mu     sync.Mutex
	value  wire.UpdateDownload
	update func(wire.UpdateDownload)
}

func runtimeTrackDownload(ctx context.Context, version string, mu *sync.Mutex, snapshot *runtimeInstallSnapshot) (context.Context, *runtimeDownloadMeter) {
	meter := &runtimeDownloadMeter{value: wire.UpdateDownload{Version: version, Mode: wire.UpdateDownloadFull}, update: func(value wire.UpdateDownload) {
		mu.Lock()
		snapshot.Download = &value
		mu.Unlock()
	}}
	mu.Lock()
	snapshot.Progress = nil
	mu.Unlock()
	meter.update(meter.value)
	ctx = context.WithValue(ctx, runtimeDownloadKey{}, meter)
	return runtimedl.WithByteObserver(ctx, func(n int64) {
		meter.mu.Lock()
		defer meter.mu.Unlock()
		meter.value.Bytes += n
		meter.update(meter.value)
	}), meter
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
