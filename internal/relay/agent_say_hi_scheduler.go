package relay

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/wire"
)

const (
	agentSayHiSweepInterval = 20 * time.Second
	// daemon 单次执行硬顶为 90s；给 relay/WS 往返、持久化与短暂调度抖动留出余量，
	// 避免仍在正常收尾的执行槽被 sweep 提前判失败。过期槽仍坚持 at-most-once，不补投。
	agentSayHiRunLease        = 3 * time.Minute
	agentSayHiAfterResetDelay = ext.AgentSayHiAfterResetDelay
	agentSayHiOfflineGrace    = 10 * time.Minute

	// 当前各家 CLI 都没有向 Kite 暴露一个稳定、无敏感信息的账号标识。用 owner×vendor
	// 下的保守未知桶去重，能保证同一订阅不会因多机器同时开启而被重复问候；代价是同一 owner 若确有
	// 多个该厂商订阅，也只触发一次。后续拿到 provider 官方账户指纹后可替换此桶，不改账本主键语义。
	agentSayHiUnknownSubscription = "unknown"
)

// runAgentSayHiScheduler 每 20 秒扫一次 provider reset 窗口。没有可信 resetAt+period 的 vendor
// 不会出现在 due 集合，也没有每日 fallback。
func (a *App) runAgentSayHiScheduler(ctx context.Context) {
	if a.teamPolicy().EditionJobHidden("sb.agent.sayhi") {
		return
	}
	if a.cfg.ReleaseMaintenance {
		a.log.Info("agent say-hi: release maintenance active, scheduler disabled")
		return
	}
	a.startSBJob(ctx, "sb.agent.sayhi", nil)
}

// sweepAgentSayHi 执行一次确定性调度，独立接收 now 便于覆盖跨时区/DST/重复 sweep 测试。
func (a *App) sweepAgentSayHi(ctx context.Context, now time.Time) {
	if a.cfg.ReleaseMaintenance {
		return
	}
	// 先回收前一进程/前一次派发遗留的过期槽。该操作由持久仓做 claimed 条件更新，
	// 多 relay 并发 sweep 也只有一个赢家；终态槽仍占住当日唯一键，严格不补投。
	if expired, err := a.agentSayHi.ExpireClaimedRuns(ctx, now); err != nil {
		a.log.Warn("agent say-hi: 回收过期执行槽失败", zap.Error(err))
	} else if expired > 0 {
		a.log.Info("agent say-hi: 已回收过期执行槽", zap.Int64("count", expired))
	}

	configs, err := a.agentSayHi.ListEnabledConfigs(ctx)
	if err != nil {
		a.log.Warn("agent say-hi: 读取启用配置失败", zap.Error(err))
		return
	}
	for _, cfg := range configs {
		a.dispatchDueAgentSayHi(ctx, cfg, now)
	}
}

type agentSayHiCandidate struct {
	machineID string
	agent     string
	vendor    string
}

func (a *App) dispatchDueAgentSayHi(ctx context.Context, cfg AgentSayHiConfig, now time.Time) {
	byVendor := make(map[string][]agentSayHiCandidate)
	for _, policy := range cfg.Policies {
		if !policy.Enabled {
			continue
		}
		spec, ok := wire.VendorSpecByName(policy.Agent)
		if !ok {
			continue // 存量脏数据 fail-close；API 保存时已禁止未知 agent。
		}
		byVendor[spec.Vendor] = append(byVendor[spec.Vendor], agentSayHiCandidate{
			machineID: policy.MachineID,
			agent:     spec.Name,
			vendor:    spec.Vendor,
		})
	}
	vendors := make([]string, 0, len(byVendor))
	for vendor := range byVendor {
		vendors = append(vendors, vendor)
	}
	sort.Strings(vendors)

	for _, vendor := range vendors {
		window, found := sayHiWindowForVendor(cfg.Windows, vendor)
		if !found {
			continue
		}
		scheduledAt, due := dueAgentSayHiSlot(window, now)
		if !due {
			continue
		}
		candidates := byVendor[vendor]
		sort.Slice(candidates, func(i, j int) bool {
			if candidates[i].machineID != candidates[j].machineID {
				return candidates[i].machineID < candidates[j].machineID
			}
			return candidates[i].agent < candidates[j].agent
		})
		candidate, ok := a.firstEligibleAgentSayHiCandidate(cfg.AccountID, candidates)
		if !ok {
			// 不 claim：机器若在该分钟内上线/升级，下一个 sweep 仍有机会执行。
			continue
		}

		run := AgentSayHiRun{
			AccountID:       cfg.AccountID,
			Vendor:          candidate.vendor,
			SubscriptionKey: agentSayHiUnknownSubscription,
			ScheduleDate:    scheduledAt.UTC().Format("2006-01-02"),
			ScheduledAt:     scheduledAt.UTC(),
			RequestID:       uuid.NewString(),
			MachineID:       candidate.machineID,
			Agent:           candidate.agent,
			Status:          SayHiRunClaimed,
			LeaseUntil:      now.Add(agentSayHiRunLease),
		}
		inserted, err := a.agentSayHi.ClaimRun(ctx, &run)
		if err != nil {
			a.log.Warn("agent say-hi: 抢占执行槽失败",
				zap.String("account", cfg.AccountID), zap.String("vendor", vendor), zap.Error(err))
			continue
		}
		if !inserted {
			continue // 本进程重复 sweep 或另一 relay 已抢占。
		}

		request := wire.AgentSayHiRequest{
			ReqID:        run.RequestID,
			MachineID:    run.MachineID,
			Agent:        run.Agent,
			Vendor:       run.Vendor,
			ScheduleDate: run.ScheduleDate,
		}
		frame, err := wire.NewFrame(wire.TypeAgentSayHiRequest, request)
		if err != nil {
			a.finishAgentSayHiDispatchFailure(ctx, run, wire.AgentSayHiErrorProcessFailed, now)
			continue
		}
		frame.MachineID = run.MachineID
		if !a.hub.SendToDaemon(run.MachineID, frame) {
			// Claim 后坚持 at-most-once：断线不自动改投另一台，避免第一台其实已收到但 ack 丢失时重复消耗。
			a.finishAgentSayHiDispatchFailure(ctx, run, wire.AgentSayHiErrorAgentUnavailable, now)
			continue
		}
		a.audit.Log(AuditEntry{
			Kind: AuditAgentSayHiRun, MachineID: run.MachineID, Actor: run.AccountID,
			Target: run.Vendor, Result: "dispatched",
			Detail: fmt.Sprintf("agent=%s scheduledAt=%s source=provider_reset", run.Agent, run.ScheduledAt.Format(time.RFC3339)),
		})
	}
}

func sayHiWindowForVendor(windows []AgentSayHiWindow, vendor string) (AgentSayHiWindow, bool) {
	vendor = wire.VendorOf(vendor)
	for _, window := range windows {
		if wire.VendorOf(window.Vendor) == vendor && !window.ResetAt.IsZero() && window.WindowMinutes > 0 {
			return window, true
		}
	}
	return AgentSayHiWindow{}, false
}

// dueAgentSayHiSlot rolls from the provider-observed reset instant using its real window period.
// It tolerates a short offline interval, but never catches up older missed slots.
func dueAgentSayHiSlot(window AgentSayHiWindow, now time.Time) (time.Time, bool) {
	if now.IsZero() || window.ResetAt.IsZero() || window.WindowMinutes <= 0 {
		return time.Time{}, false
	}
	period := time.Duration(window.WindowMinutes) * time.Minute
	if period <= 0 {
		return time.Time{}, false
	}
	first := window.ResetAt.UTC().Add(agentSayHiAfterResetDelay)
	if now.Before(first) {
		return first, false
	}
	elapsed := now.UTC().Sub(first)
	slot := first.Add(time.Duration(int64(elapsed/period)) * period)
	return slot, now.UTC().Sub(slot) <= agentSayHiOfflineGrace
}

func (a *App) firstEligibleAgentSayHiCandidate(accountID string, candidates []agentSayHiCandidate) (agentSayHiCandidate, bool) {
	for _, candidate := range candidates {
		owner, owned, ownerErr := lookupMachineOwner(a.authn, candidate.machineID)
		if ownerErr != nil {
			a.log.Warn("agent say-hi: 机器归属暂不可用，本轮跳过候选并等待下轮重试",
				zap.String("machine", candidate.machineID), zap.Error(ownerErr))
			continue
		}
		if !owned || strings.TrimSpace(owner) != strings.TrimSpace(accountID) {
			continue // 配置写入后的机器转让/删除不能把调用带到别人的凭证上。
		}
		machine, ok := a.registry.Get(candidate.machineID)
		if !ok || !machine.Online || !machineHasInstalledAgent(machine, candidate.agent) {
			continue
		}
		if !a.hub.DaemonSupportsAgentSayHi(candidate.machineID) {
			continue
		}
		return candidate, true
	}
	return agentSayHiCandidate{}, false
}

func (a *App) finishAgentSayHiDispatchFailure(ctx context.Context, run AgentSayHiRun, errorCode wire.AgentSayHiErrorCode, now time.Time) {
	if errorCode == wire.AgentSayHiErrorNone || !errorCode.Valid() {
		errorCode = wire.AgentSayHiErrorProcessFailed
	}
	updated, err := a.agentSayHi.FinalizeRunResult(ctx, run.RequestID, SayHiRunFailed, string(errorCode), now)
	if err != nil {
		a.log.Warn("agent say-hi: 写入派发失败结果失败", zap.String("request", run.RequestID), zap.Error(err))
		return
	}
	if !updated {
		return
	}
	a.audit.Log(AuditEntry{
		Kind: AuditAgentSayHiRun, MachineID: run.MachineID, Actor: run.AccountID,
		Target: run.Vendor, Result: "failed", Detail: string(errorCode),
	})
}

// handleAgentSayHiResponse 只接受执行槽中记录的来源机器与身份。模型正文不在 wire schema 中，
// relay 仅持久化有限状态和安全错误码。
func (a *App) handleAgentSayHiResponse(machineID string, frame wire.Frame) {
	var response wire.AgentSayHiResponse
	if frame.Decode(&response) != nil {
		return
	}
	reqID := strings.TrimSpace(response.ReqID)
	// ReqID 来自 daemon，必须在碰持久仓或日志前做和运行账本一致的严格形状校验。
	// 不接受前后空白（避免查询时隐式归一而日志/审计仍保留原值），也不允许超出
	// VARCHAR(191) 上限的大帧把数据库驱动或结构化日志当成放大器。
	if reqID == "" || reqID != response.ReqID ||
		!textx.Bounded(reqID, maxIDLen) || !response.Status.Valid() {
		return
	}
	// daemon 帧处理跑在连接读循环上；持久仓异常时不能用无期限 Background 卡住同机后续终端帧。
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	run, ok, err := a.agentSayHi.GetRunByRequest(ctx, reqID)
	if err != nil || !ok {
		if err != nil {
			a.log.Warn("agent say-hi: 查询响应执行槽失败", zap.String("request", reqID), zap.Error(err))
		}
		return
	}
	if run.Status != SayHiRunClaimed {
		return // daemon 重投 / 跨 relay 重放不得覆盖已经落定的首次结果。
	}
	if run.MachineID != machineID ||
		(response.MachineID != "" && response.MachineID != run.MachineID) ||
		(response.Agent != "" && response.Agent != run.Agent) ||
		(response.Vendor != "" && wire.VendorOf(response.Vendor) != run.Vendor) ||
		(response.ScheduleDate != "" && response.ScheduleDate != run.ScheduleDate) {
		a.log.Warn("agent say-hi: 丢弃来源或执行身份不匹配的响应",
			zap.String("request", reqID), zap.String("sourceMachine", machineID))
		return
	}

	status := SayHiRunFailed
	errorCode := normalizedAgentSayHiResponseErrorCode(response.Status, response.ErrorCode)
	result := string(response.Status)
	if response.Status == wire.AgentSayHiStatusSucceeded {
		status = SayHiRunSucceeded
		result = "succeeded"
	}
	finishedAt := time.Now()
	updated, err := a.agentSayHi.FinalizeRunResult(ctx, run.RequestID, status, errorCode, finishedAt)
	if err != nil {
		a.log.Warn("agent say-hi: 写入执行结果失败", zap.String("request", reqID), zap.Error(err))
		return
	}
	if !updated {
		return // lease 回收或另一并发响应已先落定；迟到结果不得制造冲突审计。
	}
	a.audit.Log(AuditEntry{
		Kind: AuditAgentSayHiRun, MachineID: run.MachineID, Actor: run.AccountID,
		Target: run.Vendor, Result: result,
		Detail: fmt.Sprintf("agent=%s scheduleDate=%s errorCode=%s", run.Agent, run.ScheduleDate, errorCode),
	})
}

func normalizedAgentSayHiResponseErrorCode(status wire.AgentSayHiStatus, code wire.AgentSayHiErrorCode) string {
	if status == wire.AgentSayHiStatusSucceeded {
		return ""
	}
	if code == wire.AgentSayHiErrorNone || !code.Valid() {
		return string(wire.AgentSayHiErrorProcessFailed)
	}
	return string(code)
}
