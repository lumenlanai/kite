package relay

import "context"

func init() {
	registerLoop("gr", "runGroupWorker", loopPhase("main.runGroupWorker"), func(ctx context.Context, a *App) { a.runGroupWorker(ctx) })
	registerLoop("gr", "runGroupReconcile", loopPhase("main.runGroupReconcile"), func(ctx context.Context, a *App) { a.runGroupReconcile(ctx) })
}
