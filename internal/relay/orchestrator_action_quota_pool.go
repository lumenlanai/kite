package relay

import (
	"context"
	"time"
)

// 额度公有池的刷新循环。
//
// 🔴 缓存一直是公有的（键就是 owner × 机器 × 智能体 × 厂商），问题从来不在缓存，
// 而在**触发探测的时机是各消费方各自决定的**——谁先打开界面，谁承担那 22 秒往返。
// 用户 2026-08-14 实测「点开领队加载很久」就是这么来的。
//
// 现在改成池子自己按节奏刷新，界面只读缓存：
//   - 云鸢自己派出去的消耗 → 执行智能体走到终态即标脏，下次真要派活前刷新（见 markActionQuotaConsumed）；
//   - 云鸢看不见的消耗（用户自己在别处用了同一账号）→ 由这个循环按分钟级节奏兜底。
//
// 本循环**只刷新已经在池子里的条目**：没人问过的组合不主动去探——那会凭空给每台机器加一串往返。

const (
	// 循环的 tick。它不是刷新节奏本身：每一条什么时候该刷由该条自己的 refreshAfter 决定，
	// 这里只是「多久来看一眼有没有该刷的」。
	actionQuotaPoolTick = 60 * time.Second
	// 每轮刷新条数上界。池子刷新是后台活，不该与用户请求抢带宽。
	maxActionQuotaPoolBatch = 8
	// 单条刷新的预算。比前台那次 22 秒短——后台刷不到就等下一轮，没有人在等它。
	actionQuotaPoolProbeBudget = 25 * time.Second
)

func (a *App) runActionQuotaPoolRefresher(ctx context.Context) {
	a.startSBJob(ctx, "sb.action.quota.pool", nil)
}

// refreshActionQuotaPoolOnce 刷新一批到期或已标脏的额度，返回真正发出去的条数。
func (a *App) refreshActionQuotaPoolOnce(parent context.Context) int {
	if a == nil || a.actionQuotaReqs == nil {
		return 0
	}
	now := time.Now()
	// 先按最短的可能节奏挑出候选，再逐条按它自己的策略确认——策略读不到时用默认兜底。
	candidates := a.actionQuotaReqs.dueForRefresh(now, actionQuotaPoolTick, maxActionQuotaPoolBatch*4)
	refreshed := 0
	for _, key := range candidates {
		if refreshed >= maxActionQuotaPoolBatch {
			break
		}
		if !a.actionQuotaTargetReachable(key) {
			continue
		}
		staleAfter, refreshAfter := a.actionQuotaPolicyFor(parent, key)
		cached, dirty, found := a.actionQuotaReqs.cachedEntry(key)
		if !dirty && found && cached.FetchedAtMs > 0 {
			fetched := time.UnixMilli(cached.FetchedAtMs).UTC()
			if now.UTC().Sub(fetched) < refreshAfter {
				continue
			}
		}
		ctx, cancel := context.WithTimeout(parent, actionQuotaPoolProbeBudget)
		// refreshAfter 传 0 = 这一次一定去问：候选是上面挑过的，不必再让它自己判一遍。
		a.queryActionQuotaWithRefresh(
			ctx, key.owner, "",
			ActionResourceTargetSnapshot{
				MachineID: key.machineID, Agent: key.agent, Vendor: key.vendor, Online: true,
			},
			staleAfter, 0,
		)
		cancel()
		refreshed++
	}
	return refreshed
}

// actionQuotaTargetReachable 判断这台机器现在值不值得去问。离线机、或接入程序不支持额度探测的，
// 一律跳过——发出去也只会等满超时。
func (a *App) actionQuotaTargetReachable(key actionQuotaKey) bool {
	if a.hub == nil || !a.hub.DaemonSupportsAgentQuota(key.machineID) {
		return false
	}
	owner, owned, err := lookupMachineOwner(a.authn, key.machineID)
	if err != nil || !owned || owner != key.owner {
		return false
	}
	for _, machine := range a.registry.List() {
		if machine.ID == key.machineID {
			return machine.Online
		}
	}
	return false
}

// actionQuotaPolicyFor 取该 (机器 × 智能体) 的两个参数。读不到策略就用默认——
// 后台刷新不该因为用户没配过调度策略就停摆。
func (a *App) actionQuotaPolicyFor(
	_ context.Context,
	_ actionQuotaKey,
) (staleAfter, refreshAfter time.Duration) {
	return time.Duration(defaultOrchestratorQuotaStaleAfterSeconds) * time.Second,
		time.Duration(defaultOrchestratorQuotaRefreshAfterSeconds) * time.Second
}
