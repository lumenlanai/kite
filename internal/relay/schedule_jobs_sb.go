package relay

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/schedule"
)

func sbSpec(name string, every time.Duration, budget schedule.Budget, probe schedule.ProbeFunc, run schedule.RunFunc) schedule.Job {
	return schedule.BackgroundJob(name, every, budget, probe, run)
}
func sbWork(fn func(context.Context)) schedule.RunFunc {
	return schedule.RunWork(fn)
}
func sbResult(n int, err error) (schedule.Outcome, error) {
	return schedule.WorkResult(n, err)
}
func (a *App) sbJobs() []schedule.Job {
	a.jobOnceSB.Do(func() { a.jobsSB = a.buildSBJobs() })
	return a.jobsSB
}
func init() {
	registerScheduleGroup("sb", func(a *App, s *schedule.Scheduler) {
		a.jobMuSB.Lock()
		if a.enabledSB == nil {
			a.enabledSB = make(map[string]bool)
		}
		a.handlesSB = make(map[string]*schedule.Handle)
		a.jobMuSB.Unlock()
		for _, job := range a.sbJobs() {
			spec := job.Spec
			probe := spec.Probe
			spec.Probe = func(ctx context.Context) (bool, error) {
				a.jobMuSB.Lock()
				enabled := a.enabledSB[spec.Name]
				a.jobMuSB.Unlock()
				if !enabled {
					return false, nil
				}
				ready, err := probe(ctx)
				if err != nil {
					a.log.Warn("background probe failed", zap.String("source", schedule.SourceOf(ctx)), zap.Bool("probe", schedule.InProbe(ctx)), zap.Error(err))
				}
				return ready, err
			}
			h, err := s.Register(spec, job.Run)
			if err != nil {
				panic(err)
			}
			a.jobMuSB.Lock()
			a.handlesSB[spec.Name] = h
			a.jobMuSB.Unlock()
		}
	})
}

// The existing loop phases activate already-registered jobs. A direct worker
// invocation without main uses the identical Spec on the public scheduler.
// Neither path owns a timer, and wake signals coalesce through Handle.Kick.
func (a *App) startSBJob(ctx context.Context, name string, wake <-chan struct{}) {
	a.jobMuSB.Lock()
	if a.enabledSB == nil {
		a.enabledSB = make(map[string]bool)
	}
	a.enabledSB[name] = true
	h := a.handlesSB[name]
	a.jobMuSB.Unlock()
	if h == nil {
		local := schedule.New(nil)
		for _, job := range a.sbJobs() {
			if job.Spec.Name == name {
				var err error
				h, err = local.Register(job.Spec, job.Run)
				if err != nil {
					panic(err)
				}
				break
			}
		}
		if h == nil {
			panic("unknown SB job: " + name)
		}
		a.jobMuSB.Lock()
		if a.handlesSB == nil {
			a.handlesSB = make(map[string]*schedule.Handle)
		}
		a.handlesSB[name] = h
		a.jobMuSB.Unlock()
		defer func() {
			a.jobMuSB.Lock()
			if a.handlesSB[name] == h {
				delete(a.handlesSB, name)
			}
			a.jobMuSB.Unlock()
		}()
		local.Start(ctx)
		defer local.Wait()
	}
	h.Kick()
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
			h.Kick()
		}
	}
}
func (a *App) buildSBJobs() []schedule.Job {
	slots := make(chan struct{}, memoryCadenceMaxConcurrent)
	// Budgets are per-minute at the retained cadence and bounded page size.
	small := schedule.Budget{Reads: 600, Writes: 600, Tx: 300, RowsWritten: 6000}
	jobs := []schedule.Job{
		sbSpec("sb.admin_runs.sweep", 30*time.Second, small, func(context.Context) (bool, error) {
			s := &a.adminRuns
			s.mu.Lock()
			defer s.mu.Unlock()
			return len(s.byID) != 0 || len(s.idem) != 0 || len(s.orphans) != 0, nil
		}, sbWork(func(context.Context) { a.sweepAdminRunsOnce() })),
		sbSpec("sb.member.followups", memberFollowupTick, small, func(context.Context) (bool, error) {
			f := a.memberFollowups
			if f == nil {
				return false, nil
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			return !f.resumed || len(f.watches) > 0, nil
		}, sbWork(a.stepMemberFollowups)),
		sbSpec("sb.machine.offline", time.Second, small, func(context.Context) (bool, error) {
			a.offlineRecoveryMu.Lock()
			defer a.offlineRecoveryMu.Unlock()
			now := time.Now()
			for _, task := range a.offlineRecoveries {
				if !task.nextAt.After(now) {
					return true, nil
				}
			}
			return false, nil
		}, sbWork(func(ctx context.Context) { a.processMachineOfflineRecoveries(ctx, time.Now().UTC()) })),
		a.hydrationJobSB(),
		sbSpec("sb.file.expiry", fileXferSweepInterval, schedule.Budget{Reads: 1024, Writes: 1024, Tx: 256, RowsWritten: 1024}, func(ctx context.Context) (bool, error) {
			if a.fileXferObjects == nil {
				return false, nil
			}
			rows, err := a.fileXferObjects.ExpiredPage(ctx, time.Now(), time.Time{}, "", 1)
			return len(rows) > 0, err
		}, func(ctx context.Context) (schedule.Outcome, error) {
			return sbResult(a.sweepFileXferObjects(ctx, time.Now()), ctx.Err())
		}),
		sbSpec("sb.share.expiry", max(a.cfg.ShareExpirySweepInterval, time.Second), small, func(context.Context) (bool, error) {
			if a.cfg.ShareExpirySweepInterval <= 0 || a.shares == nil {
				return false, nil
			}
			a.shares.mu.RLock()
			defer a.shares.mu.RUnlock()
			return len(a.shares.grants) > 0, nil
		}, sbWork(a.sweepShares)),
		sbSpec("sb.action.claims", actionClaimSweepInterval, schedule.Budget{Reads: 40000, Writes: 20000, Tx: 20000, RowsWritten: 50000}, func(context.Context) (bool, error) { return a.actionRuntime != nil && len(a.registry.List()) > 0, nil }, sbWork(func(ctx context.Context) { a.reconcileActionClaims(ctx); a.reconcileActionLeadSettlements(ctx) })),
		sbSpec("sb.action.quota.pool", actionQuotaPoolTick, schedule.Budget{Reads: 64, Writes: 64, Tx: 32, RowsWritten: 128}, func(context.Context) (bool, error) {
			return a.actionQuotaReqs != nil && len(a.actionQuotaReqs.dueForRefresh(time.Now(), actionQuotaPoolTick, 1)) > 0, nil
		}, func(ctx context.Context) (schedule.Outcome, error) {
			return sbResult(a.refreshActionQuotaPoolOnce(ctx), ctx.Err())
		}),
		sbSpec("sb.action.quota.pause", actionQuotaPauseSweepInterval, schedule.Budget{Reads: 4000, Writes: 2000, Tx: 1000, RowsWritten: 10000}, func(context.Context) (bool, error) { return a.actionRuntime != nil && len(a.registry.List()) > 0, nil }, sbWork(a.reconcileActionQuotaPauses)),
		sbSpec("sb.memory.cadence", memoryCadenceTick, schedule.Budget{Reads: 1000, Writes: 1000, Tx: 400, RowsWritten: 2000}, func(ctx context.Context) (bool, error) {
			if len(slots) >= cap(slots) || a.memories == nil {
				return false, nil
			}
			due, err := a.memories.ListDueForDigest(ctx, memoryCadenceScanLimit, a.hasTeamPolicy())
			return len(due) > 0, err
		}, sbWork(func(ctx context.Context) { a.sweepMemoryCadence(ctx, time.Now().UTC(), slots) })),
		sbSpec("sb.journey.retention", time.Minute, schedule.Budget{Reads: 7, Writes: 101, Tx: 1, RowsWritten: 1100}, func(ctx context.Context) (bool, error) { return a.journeyDueSB(ctx, time.Now().UTC()) }, func(ctx context.Context) (schedule.Outcome, error) {
			err := a.journey.Prune(ctx, time.Now().UTC())
			if err != nil {
				return schedule.Failed, err
			}
			return schedule.Worked, nil
		}),
	}
	jobs = append(jobs, a.trashRefsJobSB(), a.trashJobSB())
	if a.storageJobSource != nil {
		jobs = append(jobs, a.storageJobSource()...)
	}
	jobs = append(jobs, a.reporterJobsSB()...)
	jobs = append(jobs, a.controlJobsSB()...)
	if a.streamJobSource != nil {
		jobs = append(jobs, a.streamJobSource()...)
	}
	jobs = append(jobs, a.snapshotAttemptRetentionJobSB())
	jobs = append(jobs, a.modelStateRetentionJobsSB()...)
	jobs = append(jobs, a.pluginJobsSB...)
	jobs = append(jobs, a.categoryJobSB())
	return append(jobs, a.legacyRetentionJobsSB()...)
}
