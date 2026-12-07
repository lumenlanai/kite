package ext

import (
	"context"

	"github.com/gin-gonic/gin"
)

// WorkloadScheduler supplies the queue runner and the deadline worker for managed workloads.
type WorkloadScheduler interface {
	RunWorkloadQueue(context.Context) error
	StartWorkloadDeadlines()
}

// RecoveryProvider supplies the HTTP panic handler for an installed reporter.
type RecoveryProvider interface {
	RecoveryMiddleware() gin.HandlerFunc
}

// BackgroundSourceProvider attaches external caches and job sources before the scheduler is built.
type BackgroundSourceProvider interface {
	BindBackgroundSources()
}

type InternalListener interface {
	StartInternalListener(context.Context) error
}
