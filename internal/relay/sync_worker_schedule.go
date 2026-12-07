package relay

import (
	"context"
	"time"
)

const ssotSyncWorkerInterval = 5 * time.Second

func (a *App) drainWriteback(ctx context.Context) int {
	if a.writebackWorker == nil {
		return 0
	}
	return a.writebackWorker(ctx)
}
