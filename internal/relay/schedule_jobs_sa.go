package relay

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/relay/robinsync"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) buildSAJobs() []schedule.Job {
	// A drain has at most 128 records, each bounded to eight storage operations.
	queueBudget := schedule.Budget{Reads: 60 * (1 + 128*8), Writes: 60 * 128 * 8, Tx: 60 * 128, RowsWritten: 60 * 128 * 16}
	maintenanceBudget := schedule.Budget{Reads: 4000, Writes: 4000, Tx: 2000, RowsWritten: 200000}
	var jobs []schedule.Job
	add := func(name string, every time.Duration, probe schedule.ProbeFunc, run schedule.RunFunc) {
		budget := queueBudget
		switch name {
		case "member.notices":
			budget = saBatchBudget(every, 500, 6)
		case "session.delivery", "session.delivery.bounds", "session.delivery.pairs", "session.delivery.unconfirmed":
			budget = saBatchBudget(every, 500, 0)
		case "lifecycle.queue":
			budget = saBatchBudget(every, lifecycleWorkerOwnerLimit*lifecycleWorkerBatchPerOwner, 0)
		}
		job := saJobSpec(name, every, budget, probe, run)
		job.Spec.Timeout = 30 * time.Minute
		jobs = append(jobs, job)
	}
	add("terminal.push", time.Second, a.saPushReady, saDrain(func(ctx context.Context) int { return a.drainTerminalPushOutbox(ctx, 128) }))
	add("terminal.finalization", time.Second, a.saFinalizationReady, saDrain(func(ctx context.Context) int { return a.drainTerminalFinalizationOutbox(ctx, 128) }))
	var finalizationReconciled bool
	add("terminal.finalization.reconcile", time.Minute, func(ctx context.Context) (bool, error) {
		if !finalizationReconciled && a.terminalFinalizationOutbox != nil && a.sessions != nil {
			cutoff, err := a.terminalFinalizationOutbox.ActivationTime(ctx)
			if err != nil {
				return false, err
			}
			for _, s := range a.sessions.List() {
				if s.EndedAt != nil && !s.EndedAt.Before(cutoff) {
					return true, nil
				}
			}
		}
		return a.saFinalizationReconcileReady(ctx)
	}, func(ctx context.Context) (schedule.Outcome, error) {
		err := a.reconcileTerminalFinalizations(ctx)
		if err == nil {
			finalizationReconciled = true
		}
		return schedule.Worked, err
	})
	var deliveryAfter string
	add("session.delivery", 2*time.Second, func(ctx context.Context) (bool, error) {
		if a.deliveries == nil {
			return false, nil
		}
		rows, err := a.deliveries.pendingPage(ctx, deliveryAfter)
		if len(rows) == 0 && deliveryAfter != "" {
			deliveryAfter = ""
			rows, err = a.deliveries.pendingPage(ctx, "")
		}
		return len(rows) > 0, err
	}, saWorked(func(ctx context.Context) { deliveryAfter = a.retrySessionDeliveryPage(ctx, deliveryAfter) }))
	add("session.delivery.bounds", 2*time.Second, func(ctx context.Context) (bool, error) {
		if a.deliveries == nil {
			return false, nil
		}
		rows, err := a.deliveries.nativeQueued(ctx, a.deliveries.timeNow().Add(-sessionDeliveryReplayWindow))
		return len(rows) > 0, err
	}, saWorked(a.settleNativeQueueBounds))
	add("session.delivery.pairs", 2*time.Second, a.saLostDeliveryPairsReady, saWorked(a.settleLostDeliveryPairs))
	add("session.delivery.unconfirmed", time.Minute, a.saUnconfirmedReady, saWorked(func(ctx context.Context) {
		a.expireUnconfirmedTurns(ctx)
		if ids, err := a.deliveries.legacyWrittenSessions(ctx); err == nil {
			for _, sid := range ids {
				if s, ok := a.sessions.Get(sid); ok && s.EndedAt != nil {
					a.settleLegacyInitial(sid, true)
				}
			}
		}
	}))
	jobs = append(jobs, saJobSpec("session.delivery.retention", failedTextSweepEvery, maintenanceBudget, a.saFailedDeliveryTextReady, saWorked(a.purgeExpiredFailedText)))
	add("member.notices", time.Second, a.saMemberNoticeReady, func(ctx context.Context) (schedule.Outcome, error) {
		err := a.dispatchMemberNotices(ctx)
		return schedule.Worked, err
	})
	// 协理路 GitHub 轮询：10 秒一轮，条件请求；预算与退避都在 pollLaneGitRound 里。
	add("lane.git.poll", laneGitPollEvery, func(ctx context.Context) (bool, error) {
		if a.laneGit == nil || a.dossier == nil {
			return false, nil
		}
		rows, err := a.laneGit.List(ctx, 1)
		return len(rows) > 0, err
	}, func(ctx context.Context) (schedule.Outcome, error) {
		if err := a.pollLaneGitRound(ctx); err != nil {
			return schedule.Failed, err
		}
		return schedule.Worked, nil
	})
	add("handoff.fallback", time.Minute, func(ctx context.Context) (bool, error) {
		due, err := a.handoffRequests.nextDeadline(ctx)
		if err == nil && !due.IsZero() {
			a.wakeSAAt("handoff.fallback", due)
		}
		return !due.IsZero() && !due.After(time.Now()), err
	}, func(ctx context.Context) (schedule.Outcome, error) {
		err := a.dispatchHandoverFallbacks(ctx)
		return schedule.Worked, err
	})
	add("deerlight.sync", ssotSyncWorkerInterval, a.saSSOTReady, saDrain(a.drainWriteback))
	add("robin.sync", 30*time.Second, func(ctx context.Context) (bool, error) {
		q, ok := a.robinSyncSQL()
		if !ok {
			return false, nil
		}
		delay, err := q.Delay(ctx, time.Now())
		if err == nil {
			a.wakeSAAt("robin.sync", time.Now().Add(delay))
		}
		return delay <= 0, err
	}, func(ctx context.Context) (schedule.Outcome, error) {
		q, ok := a.robinSyncSQL()
		if !ok {
			return schedule.Idle, nil
		}
		engine := robinsync.Engine{Queue: q, OnDead: func(j robinsync.Job) {
			a.log.Warn("relay: 项目管理应用未同步，重试已停止", zap.String("task", j.TaskID), zap.String("syncId", j.ID), zap.String("reason", j.ErrorCode))
		}, Deliver: func(ctx context.Context, j robinsync.Job) error {
			return robinsync.Deliver(ctx, a.projectsSource(), j)
		}}
		worked := false
		for n := 0; n < 100; n++ {
			ok, err := engine.Step(ctx, time.Now())
			if err != nil {
				return schedule.Failed, err
			}
			if !ok {
				break
			}
			worked = true
		}
		if worked {
			return schedule.Worked, nil
		}
		return schedule.Idle, nil
	})
	w := a.infSAState.lifecycleWorker
	add("lifecycle.reconcile", lifecycleReconcileInterval, func(ctx context.Context) (bool, error) { return a.saLifecycleReady(ctx, "reconcile") }, saWorked(func(ctx context.Context) {
		if w != nil {
			w.reconcile(ctx)
		}
	}))
	add("lifecycle.queue", lifecycleWorkerInterval, func(ctx context.Context) (bool, error) {
		if w == nil || w.repo == nil {
			return false, nil
		}
		owners, err := w.repo.ListOwnersWithPendingActions(ctx, time.Now().UTC(), 1)
		return len(owners) > 0, err
	}, saDrain(func(ctx context.Context) int {
		if w == nil {
			return 0
		}
		if ready, err := a.saLifecycleReady(ctx, "reconcile"); err == nil && ready {
			w.reconcile(ctx)
		}
		return w.drainOnce(ctx)
	}))
	jobs = append(jobs, saJobSpec("lifecycle.retention", lifecyclePruneInterval, maintenanceBudget, func(ctx context.Context) (bool, error) { return a.saLifecycleReady(ctx, "retention") }, saWorked(func(ctx context.Context) {
		if w != nil {
			w.prune(ctx)
		}
	})))
	if a.requestCleanupJobs != nil {
		jobs = append(jobs, a.requestCleanupJobs(queueBudget, maintenanceBudget)...)
	}
	add("session.staged.expiry", stagedExpirySweepEvery, func(ctx context.Context) (bool, error) {
		if a.staged == nil {
			return false, nil
		}
		rows, err := a.staged.expiredBefore(ctx, a.staged.nowMs()-sessionDeliveryReplayWindow.Milliseconds())
		return len(rows) > 0, err
	}, saDrain(a.expireStagedOnce))
	add("session.resume.expiry", stagedExpirySweepEvery, func(context.Context) (bool, error) {
		if a.sessions == nil {
			return false, nil
		}
		now := a.sessions.now()
		for _, s := range a.sessions.List() {
			if s.PendingResumeRequestID != "" && now.Sub(s.PendingResumeAt) > pendingResumeTTL {
				return true, nil
			}
		}
		return false, nil
	}, saDrain(a.expirePendingResumes))
	add("session.resume.run.expiry", time.Second, func(context.Context) (bool, error) {
		return a.resumeRunExpiryReady(), nil
	}, saWorked(func(context.Context) { a.expireResumeRuns() }))
	if a.notifyForwardJobs != nil {
		jobs = append(jobs, a.notifyForwardJobs()...)
	}
	if a.requestRetryJob != nil {
		jobs = append(jobs, a.requestRetryJob(queueBudget))
	}
	jobs = append(jobs, a.saDecisionJobs()...)
	jobs = append(jobs, saJobSpec(opsSweepJob, time.Minute, maintenanceBudget, a.opsSweepReady, saWorked(func(ctx context.Context) { a.sweepOpsCalls(ctx, time.Time{}) })))
	connections := saJobSpec(connectSweepJob, time.Minute, maintenanceBudget, a.opsSweepReady,
		saWorked(func(ctx context.Context) { a.sweepConnections(ctx, mcpNow()) }))
	connections.Spec.Timeout = renewSweepTime
	jobs = append(jobs, connections)
	jobs = append(jobs, saJobSpec(flowRunsJob, flowTick, maintenanceBudget, a.flowRunsReady, saWorked(a.tickFlows)))
	jobs = append(jobs, a.saAnnouncementJobs()...)
	jobs = append(jobs, a.saDelayedJobs()...)
	return jobs
}

// saLostDeliveryPairsReady reports written deliveries whose turn ended past the
// pairing window, including ones left behind by a relay restart.
func (a *App) saLostDeliveryPairsReady(ctx context.Context) (bool, error) {
	if a.deliveries == nil || a.sessions == nil {
		return false, nil
	}
	rows, err := a.deliveries.lostPairCandidates(ctx, a.deliveries.timeNow().Add(-wire.DeliverPairTimeout))
	return len(rows) > 0, err
}
