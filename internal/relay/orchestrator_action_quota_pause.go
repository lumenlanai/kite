package relay

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// ── 领队额度用尽 → 自动暂停 → 到点续跑───────────────────────────────────────────
//
// 在此之前，行动项目对「领队账号额度打满」完全无感知：agent 在自己的 TUI 里拒绝干活，可 relay 侧
// 项目仍是 running、派发继续尝试、用户只有主动去看左下额度挂件才知道为什么一切都停住了。
//
// 分层要与既有的派发门对齐，两者管的不是一件事：
//   - 派发门（orchestrator_dispatch_runtime.go）用**用户配置的水位**（如 80%）决定「还要不要往这个
//     账号上派新 worker」。它是预防性的，达标只是不再加码。
//   - 本协调器用**真正耗尽**（某个非无限窗口 100%）决定「整个项目先停下」。这是既成事实，不需要
//     也不应该由用户配阈值——80% 就把在跑的项目停掉过于激进。
//
// 自动恢复只认自己留下的标记（QuotaPausedAt 非零）。领队 PTY 结束等其它原因进的 paused 一律不碰——
// 那些暂停背后是「会话没了」，把状态拉回 running 只会造出一个没有领队的运行中项目。
const (
	// 扫描周期。额度探针是真的去问 agent（codex app-server / claude 隔离 PTY），不能密集打。
	// 5 分钟与 daemon 侧额度缓存 TTL 同量级：绝大多数扫描直接命中缓存、不产生新探针。
	actionQuotaPauseSweepInterval = 5 * time.Minute
	// 每轮每个 owner 最多检查多少个活跃项目——防一个账号堆了几百个项目时把探针打满。
	maxActionQuotaPauseChecks = 8
	// 额度窗口没给恢复时刻时的兜底复查间隔：宁可晚一点自己回来看，也不要永远卡在 paused。
	actionQuotaResumeFallback = 30 * time.Minute
	// 判定「真正耗尽」的水位。不做成配置项：100% 是服务商自己报的既成事实，没有解释空间。
	actionQuotaExhaustedPercent = 100.0
)

func (a *App) runActionQuotaPauseCoordinator(ctx context.Context) {
	a.startSBJob(ctx, "sb.action.quota.pause", nil)
}

func (a *App) reconcileActionQuotaPauses(parent context.Context) {
	if a.actionRuntime == nil {
		return
	}
	now := time.Now().UTC()
	for _, owner := range a.actionOwnerIDs() {
		ctx, cancel := context.WithTimeout(parent, 60*time.Second)
		projects, err := a.actionRuntime.ListLiveProjects(ctx, owner)
		if err != nil {
			cancel()
			a.log.Warn("relay: 行动项目额度扫描失败", zap.Error(err))
			continue
		}
		checked := 0
		for _, project := range projects {
			if checked >= maxActionQuotaPauseChecks {
				break
			}
			switch project.State {
			case ActionProjectRunning, ActionProjectWaitingDecision:
				if a.pauseActionProjectIfQuotaExhausted(ctx, owner, project, now) {
					checked++
				}
			case ActionProjectPaused:
				if a.resumeActionProjectIfQuotaRecovered(ctx, owner, project, now) {
					checked++
				}
			}
		}
		cancel()
	}
}

// pauseActionProjectIfQuotaExhausted 查领队账号额度，真耗尽就把项目停到 paused 并记下恢复时刻。
// 返回值是「本次是否真的去查了额度」——只用来给每轮的探针预算计数，不代表暂停发生了。
func (a *App) pauseActionProjectIfQuotaExhausted(
	ctx context.Context,
	owner string,
	project ActionProject,
	now time.Time,
) bool {
	target, ok := a.actionLeadQuotaTarget(ctx, owner, project)
	if !ok {
		return false
	}
	paused, changed := actionQuotaPauseUpdate(project, target, now)
	if !changed {
		return true
	}
	if _, err := a.actionRuntime.UpdateProject(ctx, paused); err != nil {
		a.log.Warn("relay: 领队额度耗尽后暂停行动项目失败",
			zap.String("project", project.ID), zap.Error(err))
		return true
	}
	a.log.Info("relay: 领队额度耗尽，行动项目已暂停",
		zap.String("project", paused.ID), zap.Time("resumeAt", paused.QuotaResumeAt))
	return true
}

// resumeActionProjectIfQuotaRecovered 把「因额度暂停且已到恢复时刻」的项目拉回 running。
// 恢复前必须复查一次真实额度：服务商报的 resetsAt 只是预告，到点未必真放开。
func (a *App) resumeActionProjectIfQuotaRecovered(
	ctx context.Context,
	owner string,
	project ActionProject,
	now time.Time,
) bool {
	if !actionQuotaResumeDue(project, now) {
		return false
	}
	target, ok := a.actionLeadQuotaTarget(ctx, owner, project)
	if !ok {
		return false
	}
	next, changed := actionQuotaResumeUpdate(project, target, now)
	if !changed {
		return true
	}
	updated, err := a.actionRuntime.UpdateProject(ctx, next)
	if err != nil {
		a.log.Warn("relay: 行动项目额度复查后更新失败",
			zap.String("project", project.ID), zap.Error(err))
		return true
	}
	if updated.State != ActionProjectRunning {
		return true
	}
	a.log.Info("relay: 额度已恢复，行动项目继续", zap.String("project", updated.ID))
	a.nudgeActionLeadAfterQuotaResume(updated)
	return true
}

// actionQuotaResumeDue 报告这个 paused 项目是否轮到额度协调器复查：必须是它自己停的
// （QuotaPausedAt 非零），而且已经到了预告的恢复时刻。
func actionQuotaResumeDue(project ActionProject, now time.Time) bool {
	return project.State == ActionProjectPaused &&
		!project.QuotaPausedAt.IsZero() &&
		!project.QuotaResumeAt.After(now)
}

// actionQuotaPauseUpdate 决定一个在跑的项目是否该因额度耗尽停下（纯函数，便于把判据钉在测试里）。
//
// 只有当下真读到的额度（fresh）才允许触发暂停：stale / unavailable 一律放过——探针失败就把用户在跑的
// 项目停掉，比漏停一次糟糕得多。失效方向必须朝「不动」。
func actionQuotaPauseUpdate(
	project ActionProject,
	target ActionResourceTargetSnapshot,
	now time.Time,
) (ActionProject, bool) {
	if target.QuotaStatus != ActionQuotaFresh {
		return project, false
	}
	resumeAt, exhausted, _ := actionQuotaExhaustedUntil(target.QuotaBuckets, now)
	if !exhausted {
		return project, false
	}
	project.State = ActionProjectPaused
	project.QuotaPausedAt = now
	project.QuotaResumeAt = resumeAt
	return project, true
}

// actionQuotaResumeUpdate 决定一个「等额度」的项目该恢复还是该顺延复查（纯函数）。
// 读不到额度时同样朝「不动」失效：只把复查推后，不擅自恢复。
func actionQuotaResumeUpdate(
	project ActionProject,
	target ActionResourceTargetSnapshot,
	now time.Time,
) (ActionProject, bool) {
	if !actionQuotaResumeDue(project, now) {
		return project, false
	}
	if target.QuotaStatus != ActionQuotaFresh {
		project.QuotaResumeAt = now.Add(actionQuotaResumeFallback)
		return project, true
	}
	if resumeAt, stillExhausted, _ := actionQuotaExhaustedUntil(target.QuotaBuckets, now); stillExhausted {
		project.QuotaResumeAt = resumeAt
		return project, true
	}
	project.State = ActionProjectRunning
	// QuotaPausedAt / QuotaResumeAt 由 normalizeActionProject 在离开 paused 时统一清零。
	return project, true
}

// nudgeActionLeadAfterQuotaResume 给领队会话递一句「可以继续了」。
//
// 额度耗尽时领队的 TUI 通常还活着，只是它最后一次请求被服务商拒了、然后就停在那里等人。
// 把项目状态改回 running 并不会让它自己动起来——真 TUI 是交互式的，没有新输入就没有新回合。
// 会话已经不在（用户关掉 / 机器离线）时这条自然投不出去，项目仍是 running，用户可以自己重开领队。
func (a *App) nudgeActionLeadAfterQuotaResume(project ActionProject) {
	// 只对**真的**领队 PTY 有意义：headless 领队与委托任务都没有可注入的会话。
	if !actionRunsOnLegacyLeadSession(project) || project.OrchestratorSnapshot.MachineID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a.sendInternalSessionMessage(ctx, project.Owner, project.OrchestratorSessionID, project.OrchestratorSnapshot.MachineID,
		"quota-resume:"+project.ID+":"+project.UpdatedAt.UTC().Format(time.RFC3339Nano),
		"账号额度已恢复。请先确认当前会话进度，再继续未完成的任务；不要重复已经完成的步骤。")

}

// actionLeadQuotaTarget 查这个项目的领队账号额度。领队身份取项目自己的快照（不跟随 profile 变更），
// 与启动时钉死的目标保持一致。
func (a *App) actionLeadQuotaTarget(
	ctx context.Context,
	owner string,
	project ActionProject,
) (ActionResourceTargetSnapshot, bool) {
	machineID := project.OrchestratorSnapshot.MachineID
	agent := project.OrchestratorSnapshot.Agent
	if machineID == "" || agent == "" {
		return ActionResourceTargetSnapshot{}, false
	}
	target := ActionResourceTargetSnapshot{
		MachineID: machineID, Agent: agent,
		QuotaStatus: ActionQuotaUnavailable, QuotaScopeConfidence: "low",
	}
	fleet := a.buildFleetSnapshotFor(owner)
	found := false
	for _, machine := range fleet.Machines {
		if machine.ID != machineID {
			continue
		}
		target.Online = machine.Online
		for _, installed := range machine.Agents {
			if installed.Name != agent {
				continue
			}
			target.Installed = installed.Installed
			target.Vendor = wire.VendorOf(installed.Vendor)
			if target.Vendor == "" {
				target.Vendor = wire.VendorOf(installed.Name)
			}
			found = true
			break
		}
		break
	}
	if !found || !target.Online {
		return ActionResourceTargetSnapshot{}, false
	}
	staleAfter := time.Duration(defaultOrchestratorQuotaStaleAfterSeconds) * time.Second
	return a.queryActionQuota(
		ctx, owner, project.OrchestratorSessionID, target, staleAfter,
	), true
}

// actionQuotaExhaustedUntil 判定额度是否真的用尽，并给出最晚的恢复时刻。
//
// 「最晚」是有意的：多个窗口同时打满时（比如 5 小时窗和周窗），必须等最后一个放开才算真恢复；
// 取最早的那个会在周窗还满着的时候把项目拉起来，然后立刻又被打回去。
// 窗口没报恢复时刻就给个兜底间隔；只有所有用尽的窗口都报了有效时刻，known 才为真。
func actionQuotaExhaustedUntil(
	buckets []wire.AgentQuotaBucket,
	now time.Time,
) (until time.Time, exhausted, known bool) {
	var resumeAt time.Time
	known = true
	for _, bucket := range buckets {
		for _, window := range bucket.Windows {
			if window.Unlimited || window.UsedPercent < actionQuotaExhaustedPercent {
				continue
			}
			exhausted = true
			candidate := now.Add(actionQuotaResumeFallback)
			if reset := time.Unix(window.ResetsAt, 0).UTC(); window.ResetsAt > 0 && reset.After(now) {
				candidate = reset
			} else {
				known = false
			}
			if candidate.After(resumeAt) {
				resumeAt = candidate
			}
		}
	}
	if !exhausted {
		return time.Time{}, false, false
	}
	return resumeAt, true, known
}
