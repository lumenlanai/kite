package relay

import (
	"context"
	"strings"
	"time"

	"go.uber.org/zap"
)

// ── 记忆整理的节奏──────────────────────────────────────────
//
// 🔴 在这个文件出现之前，`manual / daily / idle` 三个选项有常量、有校验、有落库、
// 有单选框，**却没有任何一处读它来决定跑不跑**——`runMemoryDigest` 的唯一调用点是那个
// 手动 HTTP 入口。选「每天一次」和选「只在我点的时候」在服务端是同一件事：什么都不发生。
// 按用户要求把「现在整理一次」从设置里撤掉之后，那一栏成了纯粹的摆设。
//
// 这里补的只有一件事：**按点触发**。提炼逻辑一个字都不复制——自动与手动跑的是同一段代码，
// 单飞、成本闸、陈旧锁自解也都沿用 落在库上的那一套（relay 可能多副本）。

const (
	// memoryCadenceTick 是扫描间隔。多副本会各扫各的，靠 BeginDigest 的 CAS 收敛，
	// 不另建分布式锁——那把锁已经在库上了，再加一把只会多一处要维护的一致性。
	memoryCadenceTick = 5 * time.Minute
	// memoryCadenceDailyInterval 是「每天一次」的字面意思。
	memoryCadenceDailyInterval = 24 * time.Hour
	// memoryCadenceDailyGrace 是「到点之后先等一个安静时刻」的耐心上限。
	//
	// 🔴 忙不能成为永远不跑的理由：一台一直有人在用的机器，如果只在安静时才整理，
	// 「每天一次」就会变成「有空才有」。等满这段宽限就直接跑。
	memoryCadenceDailyGrace = 4 * time.Hour
	// memoryCadenceIdleFloor 是「闲下来的时候」的下界，一道成本闸：
	// 整理烧的是用户自己的额度，闲一整天不该换来一天跑八轮。
	memoryCadenceIdleFloor = 6 * time.Hour
	// memoryCadenceScanLimit 是一轮扫描的上界。
	memoryCadenceScanLimit = 200
	// memoryCadenceMaxConcurrent 限制同时在跑的自动整理数。
	// 一轮最长 4 分钟，拿不到位置就跳过这一轮，5 分钟后再看——不排队、不堆积。
	memoryCadenceMaxConcurrent = 2
)

// runMemoryCadenceWorker 按设置里的节奏触发整理。
func (a *App) runMemoryCadenceWorker(ctx context.Context) {
	a.startSBJob(ctx, "sb.memory.cadence", nil)
}

// sweepMemoryCadence 扫一遍「设置上说了要自动整理」的账号，把到点且够条件的跑起来。
func (a *App) sweepMemoryCadence(ctx context.Context, now time.Time, slots chan struct{}) {
	candidates, err := a.memories.ListDueForDigest(ctx, memoryCadenceScanLimit, a.hasTeamPolicy())
	if err != nil {
		a.log.Warn("relay: 记忆整理的候选没捞出来", zap.Error(err))
		return
	}
	// 🔴 「谁名下有会话在跑」在**一轮里算一次**就够（自省抓到）：
	// 原来每个候选都 a.sessions.List() 全量拷一遍，候选一多就是候选数 × 会话数。
	busy := a.ownersWithRunningSessions()
	for _, candidate := range candidates {
		if !a.memoryCadenceShouldRun(ctx, candidate, now, busy) {
			continue
		}
		select {
		case slots <- struct{}{}:
		default:
			// 并发位置满了：这一轮先放着，5 分钟后再看。不排队、不堆积。
			continue
		}
		go func(owner, trigger string) {
			defer func() { <-slots }()
			// 用独立 ctx：一轮整理最长 4 分钟，不该被扫描这一跳的生命周期左右。
			runCtx, cancel := context.WithTimeout(
				context.WithoutCancel(ctx), memoryDigestTimeout+time.Minute)
			defer cancel()
			if _, err := a.runMemoryDigest(runCtx, owner, trigger); err != nil {
				a.log.Info("relay: 这一轮自动整理没跑成",
					zap.String("trigger", trigger), zap.Error(err))
			}
		}(candidate.Owner, candidate.Cadence)
	}
}

// memoryCadenceShouldRun 判断这个候选此刻该不该起一轮。
//
// 它是自动这条路上**全部**的前置判断，抽成一个函数是为了能被确定性地测——
// 藏在扫描循环里的条件只能靠「起没起 goroutine」来断言，那是 flaky 的。
func (a *App) memoryCadenceShouldRun(
	ctx context.Context, candidate MemoryDigestCandidate, now time.Time, busy map[string]struct{},
) bool {
	// 已经有一轮在跑（含另一副本起的）——不再看第二眼。
	if candidate.DigestStartedAt != nil &&
		now.Sub(candidate.DigestStartedAt.UTC()) < memoryDigestStaleAfter {
		return false
	}
	due, requireQuiet := memoryCadenceDue(candidate, now)
	if !due {
		return false
	}
	// 🔴 机器不在线就跳过，**不记失败**：整理跑在用户自己的机器上，
	// 机器关着不是一次失败的整理，是压根没到能整理的时候。
	machineID := candidate.AgentMachineID
	if a.hasTeamPolicy() {
		var err error
		machineID, _, _, _, err = a.teamMemoryDigestTarget(ctx, candidate.Owner)
		if err != nil {
			return false
		}
	}
	if !a.memoryAgentMachineOnline(machineID) {
		return false
	}
	if requireQuiet && !a.memoryCadenceQuiet(ctx, candidate.Owner, busy) {
		return false
	}
	// 队列空就不跑：理由是可见性而不是成本——空轮次本来就不烧额度，
	// 但 `last_run_at` 是用户读「上次整理」那一行的依据，让一串空轮次把真正有产出的
	// 那次刷掉，等于把这行变成噪声。
	return a.memoryDigestHasPending(ctx, candidate.Owner)
}

// memoryCadenceDue 判断到没到点，以及这一次要不要等一个安静时刻。
//
// 纯函数：只看设置与时间。机器在不在线、忙不忙由调用方查——那些要读 registry 与会话，
// 混进来这里就没法单测了。
func memoryCadenceDue(candidate MemoryDigestCandidate, now time.Time) (due, requireQuiet bool) {
	switch candidate.Cadence {
	case MemoryCadenceDaily:
		if candidate.LastRunAt == nil {
			// 从来没整理过：到点了，但仍先找个安静时刻。
			return true, true
		}
		since := now.Sub(candidate.LastRunAt.UTC())
		if since < memoryCadenceDailyInterval {
			return false, false
		}
		// 到点之后先等安静；等满宽限就不再等了——忙不是永远不跑的理由。
		return true, since < memoryCadenceDailyInterval+memoryCadenceDailyGrace
	case MemoryCadenceIdle:
		if candidate.LastRunAt == nil {
			return true, true
		}
		if now.Sub(candidate.LastRunAt.UTC()) < memoryCadenceIdleFloor {
			return false, false
		}
		return true, true
	default:
		return false, false
	}
}

// memoryAgentMachineOnline 报告记忆智能体所在的机器此刻在不在线。
func (a *App) memoryAgentMachineOnline(machineID string) bool {
	machineID = strings.TrimSpace(machineID)
	if machineID == "" || a.registry == nil {
		return false
	}
	machine, ok := a.registry.Get(machineID)
	return ok && machine.Online
}

// memoryCadenceQuiet 报告这个账号此刻是不是「闲下来了」。
//
// 界面上写的是「闲下来的时候」，所以这里的判定必须说得出口。三条同时成立才算闲：
//
//	① 记忆智能体所在的那台机器在线（调用方已经查过，这里不重复）；
//	② 该账号名下没有在跑的会话；
//	③ 该账号名下没有还在推进的行动。
//
// 三条都是可查询的事实。**不写「系统会挑合适的时机」这种谁也验不了的话。**
func (a *App) memoryCadenceQuiet(ctx context.Context, owner string, busy map[string]struct{}) bool {
	if _, running := busy[owner]; running {
		return false
	}
	if a.actionRuntime == nil {
		return true
	}
	projects, err := a.actionRuntime.ListProjects(ctx, owner, 50)
	if err != nil {
		// 查不到就当作「不确定」，宁可不跑：自动整理晚一轮没有代价，
		// 在用户正忙的时候抢他的机器有。
		return false
	}
	for _, project := range projects {
		if !actionProjectTerminal(project.State) {
			return false
		}
	}
	return true
}

// ownersWithRunningSessions 数出此刻名下有会话在跑的账号，一轮扫描只算一次。
func (a *App) ownersWithRunningSessions() map[string]struct{} {
	out := map[string]struct{}{}
	if a.sessions == nil {
		return out
	}
	for _, sess := range a.sessions.List() {
		if !sess.Running {
			continue
		}
		if owner := a.ownerOfSession(sess); owner != "" {
			out[owner] = struct{}{}
		}
	}
	return out
}

// ownerOfSession 报告一个会话算谁的。
// 口径与归档一致（见 Session.StartedBy 的注释）：发起 actor 优先，旧档回落机器归属。
//
// 🔴 查不动归属时回 `""` **不代表没人在忙**——调用方拿不到 owner 就无从判断，
// 于是这个会话不会把任何账号标成忙。这里的取舍与下面 memoryCadenceQuiet 里
// 「行动查不动就当忙」相反，因为代价不同：会话归属查不动是少标一个忙（可能早跑一轮，
// 而整理本身有单飞与成本闸兜着），行动查不动则可能正撞在用户手上。
func (a *App) ownerOfSession(sess Session) string {
	if startedBy := strings.TrimSpace(sess.StartedBy); startedBy != "" {
		return startedBy
	}
	if a.authn == nil {
		return ""
	}
	owner, owned, err := lookupMachineOwner(a.authn, sess.MachineID)
	if err != nil || !owned {
		return ""
	}
	return owner
}

// memoryDigestHasPending 报告这个账号还有没有待提炼的归档。
// 拿不准（没有归档库、查不动）时回 false：自动这条路宁可不跑。
func (a *App) memoryDigestHasPending(ctx context.Context, owner string) bool {
	queue, ok := a.archiveRepo.(archiveDigestQueue)
	if !ok {
		return false
	}
	pending, err := queue.ListPendingDigest(ctx, owner, memoryDigestVersion, 1)
	return err == nil && len(pending) > 0
}
