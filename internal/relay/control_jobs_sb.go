package relay

import (
	"context"
	"fmt"
	"time"

	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) zombieDueSB(now time.Time) (bool, error) {
	if a.cfg.ZombieTokenGrace <= 0 || a.authn == nil {
		return false, nil
	}
	active := map[string]bool{}
	for _, m := range a.registry.List() {
		active[m.ID] = true
	}
	tokens, err := lookupMachineTokens(a.authn)
	if err != nil {
		return false, err
	}
	latest := map[string]time.Time{}
	for _, token := range tokens {
		if token.Revoked || token.Removed || active[token.MachineID] {
			continue
		}
		if token.IssuedAt.After(latest[token.MachineID]) {
			latest[token.MachineID] = token.IssuedAt
		}
	}
	for _, issued := range latest {
		if !now.Before(issued.Add(a.cfg.ZombieTokenGrace)) {
			return true, nil
		}
	}
	return false, nil
}
func (a *App) sayHiDueSB(ctx context.Context) (bool, error) {
	if a.cfg.ReleaseMaintenance || a.agentSayHi == nil {
		return false, nil
	}
	now := time.Now()
	switch r := a.agentSayHi.(type) {
	case *mysqlAgentSayHiRepo:
		due, err := sbExists(ctx, r.pg.db, `SELECT EXISTS(SELECT 1 FROM agent_say_hi_run WHERE status=? AND lease_until IS NOT NULL AND lease_until<=? LIMIT 1)`, SayHiRunClaimed, now)
		if err != nil || due {
			return due, err
		}
	case *memAgentSayHiRepo:
		r.mu.RLock()
		due := false
		for _, run := range r.runSlots {
			if run.Status == SayHiRunClaimed && !run.LeaseUntil.IsZero() && !run.LeaseUntil.After(now) {
				due = true
				break
			}
		}
		r.mu.RUnlock()
		if due {
			return true, nil
		}
	default:
		return false, fmt.Errorf("SB: unsupported say-hi repository %T", a.agentSayHi)
	}
	configs, err := a.agentSayHi.ListEnabledConfigs(ctx)
	if err != nil {
		return false, err
	}
	for _, cfg := range configs {
		for _, policy := range cfg.Policies {
			if !policy.Enabled {
				continue
			}
			vendor, ok := wire.VendorSpecByName(policy.Agent)
			if !ok {
				continue
			}
			window, ok := sayHiWindowForVendor(cfg.Windows, vendor.Vendor)
			if !ok {
				continue
			}
			slot, due := dueAgentSayHiSlot(window, now)
			if !due {
				continue
			}
			_, eligible := a.firstEligibleAgentSayHiCandidate(cfg.AccountID, []agentSayHiCandidate{{machineID: policy.MachineID, agent: vendor.Name, vendor: vendor.Vendor}})
			if !eligible {
				continue
			}
			run := AgentSayHiRun{AccountID: cfg.AccountID, Vendor: vendor.Vendor, SubscriptionKey: agentSayHiUnknownSubscription, ScheduledAt: slot.UTC().Truncate(time.Second)}
			switch r := a.agentSayHi.(type) {
			case *mysqlAgentSayHiRepo:
				exists, err := sbExists(ctx, r.pg.db, `SELECT EXISTS(SELECT 1 FROM agent_say_hi_run WHERE account_id=? AND vendor=? AND subscription_key=? AND scheduled_at=? LIMIT 1)`, run.AccountID, run.Vendor, run.SubscriptionKey, run.ScheduledAt)
				if err != nil {
					return false, err
				}
				if !exists {
					return true, nil
				}
			case *memAgentSayHiRepo:
				r.mu.RLock()
				_, exists := r.runSlots[sayHiRunSlotKey(run)]
				r.mu.RUnlock()
				if !exists {
					return true, nil
				}
			}
		}
	}
	return false, nil
}
func (a *App) sweepUpgradeWaitingSB(ctx context.Context, now time.Time) {
	call, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	a.checkUpgradeWaiting(call, now)
	changed := false
	for _, machine := range a.registry.List() {
		if a.refreshMachineUpdateSnapshot(machine.ID, now) {
			changed = true
		}
	}
	if changed {
		a.broadcastFleet()
	}
}
func (a *App) controlJobsSB() []schedule.Job {
	budget := schedule.Budget{Reads: 6000, Writes: 6000, Tx: 2000, RowsWritten: 24000}
	jobs := []schedule.Job{
		a.releaseGateJob(budget),
		a.daemonReleaseJob(budget),
		sbSpec("sb.machine.stale", max(a.cfg.HeartbeatTimeout/3, time.Second), budget, func(context.Context) (bool, error) { return len(a.registry.List()) > 0, nil }, sbWork(func(context.Context) { a.sweepStaleAndReap() })),
		sbSpec("sb.machine.upgrade", fleetUpdatePolicy.Heartbeat, budget, func(context.Context) (bool, error) { return len(a.registry.List()) > 0, nil }, sbWork(func(ctx context.Context) { a.sweepUpgradeWaitingSB(ctx, time.Now()) })),
		// 升级关停名单的兜底：healthy 丢了、relay 在恢复前重启、目标被撤或回滚，都由它转移。
		// 作业随 relay 启动；重启后的第一次执行就是「重扫名单」。
		sbSpec("sb.machine.upgrade_shutdown", fleetUpdatePolicy.Heartbeat, budget, func(context.Context) (bool, error) { return a.sessions.hasUpgradeShutdownWork(), nil }, sbWork(func(ctx context.Context) { a.sweepUpgradeShutdownLists(ctx, time.Now()) })),
	}
	for _, build := range a.controlJobExtensions {
		jobs = append(jobs, build(budget))
	}
	return append(jobs,
		sbSpec("sb.agent.sayhi", agentSayHiSweepInterval, budget, a.sayHiDueSB, sbWork(func(ctx context.Context) { a.sweepAgentSayHi(ctx, time.Now()) })),
		// 僵尸接入凭证回收原来搭在订阅对账那一轮里，节奏与开关沿用对账的配置；订阅对账随会员归公网插件。
		sbSpec("sb.machine.zombie_tokens", max(a.machineTokenSweepInterval, time.Second), budget, func(context.Context) (bool, error) {
			if a.machineTokenSweepInterval <= 0 {
				return false, nil
			}
			return a.zombieDueSB(time.Now())
		}, sbWork(func(context.Context) { a.reclaimZombieTokens(time.Now(), a.cfg.ZombieTokenGrace) })),
		sbSpec("sb.tunnel.expiry", max(a.cfg.TunnelSweepInterval, time.Second), budget, func(context.Context) (bool, error) {
			if a.cfg.TunnelSweepInterval <= 0 {
				return false, nil
			}
			a.tunnelStore.mu.Lock()
			any := len(a.tunnelStore.byID) > 0
			a.tunnelStore.mu.Unlock()
			return any || len(a.registry.List()) > 0, nil
		}, sbWork(func(ctx context.Context) { a.sweepExpiredDebugTunnels(); a.sweepDebugPorts(ctx) })),
	)
}
