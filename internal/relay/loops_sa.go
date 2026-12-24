package relay

import "context"

func init() {
	registerLoop("sa", "runSessionDeliveries", loopPhase("main.runSessionDeliveries"), func(ctx context.Context, a *App) { a.runSessionDeliveries(ctx) })
	registerLoop("sa", "startStaged", loopPhase("main.startStaged"), func(ctx context.Context, a *App) { a.startStaged(ctx) })
	registerLoop("sa", "runStagedExpiry", loopPhase("main.runStagedExpiry"), func(ctx context.Context, a *App) { a.runStagedExpiry(ctx) })
	registerLoop("sa", "runMemberNotices", loopPhase("main.runMemberNotices"), func(ctx context.Context, a *App) { a.runMemberNotices(ctx) })
	registerLoop("sa", "runHandoverFallbacks", loopPhase("main.runHandoverFallbacks"), func(ctx context.Context, a *App) { a.runHandoverFallbacks(ctx) })
	registerLoop("sa", "runDecisionSweeper", loopPhase("main.runDecisionSweeper"), func(ctx context.Context, a *App) { a.runDecisionSweeper(ctx) })
	registerLoop("sa", "sweepOpsCalls", loopPhase("main.sweepOpsCalls"), func(ctx context.Context, a *App) { a.runOpsSweeper(ctx) })
	registerLoop("sa", "runConnectionSweeper", loopPhase("main.sweepOpsCalls"), func(ctx context.Context, a *App) { a.runConnectionSweeper(ctx) })
	registerLoop("sa", "runTerminalPushOutbox", loopPhase("main.runTerminalPushOutbox"), func(ctx context.Context, a *App) { a.runTerminalPushOutbox(ctx) })
	registerLoop("sa", "runRobinSync", loopPhase("main.runRobinSync"), func(ctx context.Context, a *App) { a.runRobinSync(ctx) })
	registerLoop("sa", "runTerminalFinalizationOutbox", loopPhase("main.runTerminalFinalizationOutbox"), func(ctx context.Context, a *App) { a.runTerminalFinalizationOutbox(ctx) })
	registerLoop("sa", "runLifecycleWorkers", loopPhase("main.runLifecycleWorkers"), func(ctx context.Context, a *App) { a.runLifecycleWorkers(ctx) })
	registerLoop("sa", "runNotifyMaterialization", loopPhase("main.runNotifyMaterialization"), func(ctx context.Context, a *App) { a.runNotifyMaterialization(ctx) })
	registerLoop("sa", "lifecycle.worker", loopPhase("lifecycle.lifecycle.worker"), func(ctx context.Context, a *App) { a.infSAState.lifecycleWorker.Run(ctx) })
}
