package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/wire"

	"github.com/lumenlanai/kite/ext"
)

// machine_ops.go —— 机器「现在更新」与「改设置」的内部形态。
//
// 网页路由（POST /machines/:id/upgrade、PATCH /machines/:id）与智能体工具共用这里的函数：
// owner 校验、锁、写库、审计、广播只有这一份。来源（来源 IP / UA、经哪个智能体凭据）随 auditOrigin 传入，
// 每次操作只落一条审计。

// auditOrigin 是一次写操作的来源：网页请求带来源 IP 与 UA；经智能体工具时另带凭据标识。
type auditOrigin ext.AuditOrigin

func originFromGin(c *gin.Context) auditOrigin {
	ip, ua := auditFrom(c)
	return auditOrigin{IP: ip, UA: ua}
}

// entry 把来源补进一条审计。
func (o auditOrigin) entry(e AuditEntry) AuditEntry {
	e.SourceIP, e.UA = o.IP, o.UA
	if o.Via != "" {
		e.Detail = strings.TrimSpace(e.Detail + " · " + o.Via)
	}
	return e
}

// ── 现在更新 ──

// upgradeExpect 是预览时冻结的更新范围：确认时目标版本或在跑的会话变了，就不执行。
type upgradeExpect struct {
	Target        string
	Sessions      []string
	PendingStarts int
	ConnectedAt   int64
	ReleaseJobs   []machineUpdateReleaseJob
}

type machineUpgradeResult struct {
	NextAt         time.Time
	RunID          string
	Unknown        bool
	ScheduledUntil time.Time
	Code           int // 非 0 = 失败，按状态码与文案回
	Err            string
	Target         string
	Planned        int
	Changed        bool // 与预览冻结的范围不一致，没有下发
}

func (a *App) startMachineUpgrade(actor, id string, resume bool, origin auditOrigin, expect *upgradeExpect) machineUpgradeResult {
	if expect == nil {
		origin.Via = strings.TrimSpace(origin.Via + " legacy=1")
	}
	return a.startMachineUpgradeTracked(actor, id, resume, origin, expect, "", "")
}

func (a *App) startMachineUpgradeTracked(actor, id string, resume bool, origin auditOrigin, expect *upgradeExpect, tokenHash, credential string) machineUpgradeResult {
	if code, msg := a.checkMachineOwner(id, actor); code != 0 {
		return machineUpgradeResult{Code: code, Err: msg}
	}
	ctx, cancel := context.WithTimeout(context.Background(), a.updatePolicy.Heartbeat)
	defer cancel()
	rec := a.upgradeWaiting.schedule(id)
	var schedule machineUpdateRunRecord
	if rec.ScheduleRunID != "" && a.hasMachineUpdatePersistence() {
		var err error
		schedule, _, err = a.loadMachineUpdateRun(ctx, rec.ScheduledBy, id, rec.ScheduleRunID)
		if err != nil {
			return machineUpgradeResult{Code: http.StatusServiceUnavailable, Err: "request_unavailable"}
		}
	}
	unlock := a.lockMachineLifecycle(id)
	machine, found := a.registry.Get(id)
	conn, online := a.hub.DaemonConn(id)
	if !found || !machine.Online || !online {
		unlock()
		return machineUpgradeResult{Code: http.StatusConflict, Err: "machine_offline"}
	}
	target := a.manualPendingTargetFor(&machine)
	activity := a.machineActivity(ctx, machine)
	releaseJobs := machineUpdateReleaseJobs(machine.UpgradeBlockers)
	if expect == nil {
		if !machine.UpgradeBlockersKnown || !activity.known || activity.strictBusy {
			unlock()
			return machineUpgradeResult{Code: http.StatusConflict, Err: "preview_stale"}
		}
	} else {
		sort.Strings(activity.ids)
		if target == "" || expect.Target != target || expect.ConnectedAt == 0 || machine.ConnectedAt.UnixMilli() != expect.ConnectedAt ||
			!a.hub.isCurrentDaemon(id, conn) || !machine.UpgradeBlockersKnown || !activity.known ||
			activity.pending != expect.PendingStarts || !slices.Equal(activity.ids, expect.Sessions) ||
			slices.ContainsFunc(activity.reasons, func(r wire.UpdateWaitReason) bool { return r.Code == "unknown_session" }) ||
			!slices.Equal(releaseJobs, expect.ReleaseJobs) {
			unlock()
			return machineUpgradeResult{Changed: true}
		}
	}
	if target == "" {
		unlock()
		return machineUpgradeResult{Code: http.StatusConflict, Err: "no_update_pending"}
	}
	if !a.hasMachineUpdatePersistence() || a.upgradeWaiting.schedule(id).ScheduleRunID != rec.ScheduleRunID {
		unlock()
		return machineUpgradeResult{Code: http.StatusServiceUnavailable, Err: "request_unavailable"}
	}
	now := a.sessions.now()
	if len(releaseJobs) != 0 && expect != nil {
		unlock()
		out, err := a.writeMachineUpdateSchedule(ctx, actor, credential, id, target, tokenHash, "now", schedule)
		if err != nil {
			return machineUpgradeResult{Code: http.StatusServiceUnavailable, Err: "request_unavailable"}
		}
		runID, _ := out["runId"].(string)
		until, _ := out["until"].(time.Time)
		return machineUpgradeResult{RunID: runID, Target: target, ScheduledUntil: until, Changed: runID == ""}
	}
	if attempt := a.currentUpgradeAttempt(id); attempt != nil {
		connProgress := conn.upgradeProgress.Load()
		if expect != nil && attempt.Target == target && attempt.RunOwner == "" && attempt.ForcedAt.IsZero() &&
			attempt.Phase == "shutdown_sent" && !attempt.Legacy &&
			(connProgress == nil || !connProgress.InProgress) {
			attempt.Phase = "joining"
			rows, _ := a.updateRunSessionRows(id)
			run := machineUpdateRunRecord{RunID: attempt.RunID, MachineID: id, AccountID: actor, Target: target, Mode: "now",
				StartedAt: now.UTC(), DispatchedAt: now.UTC(), Outcome: "dispatched", Sessions: rows, CredentialID: credential, ConfirmationHash: tokenHash}
			unlock()
			return a.joinMachineUpgrade(ctx, attempt, run)
		}
		unlock()
		runID := attempt.RunID
		if attempt.Phase == "reserved" || attempt.RunOwner == "" {
			// CR D3: no run can be queried yet (still writing the list, or an unbound automatic attempt).
			runID = ""
		}
		return machineUpgradeResult{RunID: runID, Code: http.StatusConflict, Err: "update_in_progress"}
	}
	if reason, source := a.upgradeSendWaitReason(id, target, now, true); reason.Code != "" {
		unlock()
		a.logUpgradeBlocked(id, reason, source)
		return machineUpgradeResult{RunID: reason.RunID, NextAt: reason.NextAt, Code: http.StatusConflict, Err: reason.Code}
	}
	attempt := a.reserveAttemptLocked(machine, target, "manual", now, machineUpdateRunRecord{})
	if attempt == nil {
		unlock()
		return machineUpgradeResult{Code: http.StatusConflict, Err: "update_in_progress"}
	}
	rows, _ := a.updateRunSessionRows(id)
	run := machineUpdateRunRecord{RunID: uuid.NewString(), MachineID: id, AccountID: actor, Target: target, Mode: "now",
		StartedAt: now.UTC(), DispatchedAt: now.UTC(), Outcome: "dispatched", Sessions: rows, CredentialID: credential, ConfirmationHash: tokenHash}
	attempt.RunID, attempt.RunOwner, attempt.Manual = run.RunID, actor, &run
	if schedule.Outcome == "scheduled" && now.Before(rec.ScheduledUntil) {
		attempt.Schedule = schedule
	}
	unlock()
	result := a.prepareUpgradeAttempt(id, attempt)
	if result.Code == 0 && !result.Changed && !result.Unknown {
		a.audit.Log(origin.entry(AuditEntry{Kind: AuditDaemonUpgrade, MachineID: id, Actor: actor,
			Detail: fmt.Sprintf("user-forced -> %s (Force=true) resume=%d", target, result.Planned)}))
	}
	return result
}

// An unbound automatic attempt already has a unique provisional RunID.
func (a *App) joinMachineUpgrade(ctx context.Context, attempt *upgradeAttempt, run machineUpdateRunRecord) machineUpgradeResult {
	err := a.saveMachineUpdateRun(ctx, run)
	unlock := a.lockMachineLifecycle(run.MachineID)
	if a.currentUpgradeAttempt(run.MachineID) != attempt || !a.attemptTargetAvailable(run.MachineID, attempt) {
		if a.currentUpgradeAttempt(run.MachineID) == attempt {
			attempt.Phase = "shutdown_sent"
			if err == nil {
				attempt.RunOwner = run.AccountID
			}
		}
		unlock()
		if err == nil {
			a.cancelPreparedUpgradeRun(run.MachineID, attempt, "state_changed")
		}
		a.wakeUpgrade(run.MachineID)
		return machineUpgradeResult{Changed: true}
	}
	attempt.Phase = "shutdown_sent"
	if err != nil {
		unlock()
		a.wakeUpgrade(run.MachineID)
		return machineUpgradeResult{Code: http.StatusServiceUnavailable, Err: "request_unavailable"}
	}
	attempt.Owner, attempt.RunOwner = "manual", run.AccountID
	sent, reason := a.sendAttemptForceLocked(run.MachineID, attempt.ID, "user-forced")
	a.noteAttemptWait(run.MachineID, attempt, reason, a.sessions.now())
	rows := a.recordsForAttempt(run.MachineID, attempt)
	unlock()
	a.flushUpgradeAudit(run.MachineID)
	a.markShutdownListManual(ctx, rows)
	a.wakeUpgrade(run.MachineID)
	return machineUpgradeResult{RunID: run.RunID, Target: run.Target, Planned: attempt.ListSize, Unknown: !sent}
}

// markShutdownListManual records on the list that a manual run now owns the attempt, so a
// relay restart rebuilds it as bound to that run (CR D4).
func (a *App) markShutdownListManual(ctx context.Context, rows []Session) {
	for _, row := range rows {
		if _, err := a.sessions.updateSessionContext(ctx, row.ID, sessionUpdateAutoUpgradeResume, func(next *Session) bool {
			if next.AutoUpgradeResume == nil || next.AutoUpgradeResume.Result != upgradeResumePlanned ||
				next.AutoUpgradeResume.AttemptID != row.AutoUpgradeResume.AttemptID || next.AutoUpgradeResume.Owner == "manual" {
				return false
			}
			record := *next.AutoUpgradeResume
			record.Owner = "manual"
			next.AutoUpgradeResume = &record
			return true
		}); err != nil {
			a.log.Warn("shutdown list owner update failed", zap.String("session", row.ID), zap.Error(err))
		}
	}
}

// ── 改设置 ──

// machineSettingsReq 是改机器设置的请求体：present 才改（指针区分「不传」与「传空」）。
type machineSettingsReq struct {
	DisplayName *string   `json:"displayName"`
	Agents      *[]string `json:"agents"`
	Workspaces  *[]string `json:"workspaces"`
	// DefaultWorkspace —— 该机默认工作目录（present 才改；""=清空，沿用机器自己上报的目录）。必须落在可访问目录内。
	DefaultWorkspace *string   `json:"defaultWorkspace"`
	DefaultAgent     *string   `json:"defaultAgent"` // [B9] 该机默认 agent（present 才改；""=清空默认）
	AgentOrder       *[]string `json:"agentOrder"`   // agent 展示顺序（present 才改；[]=恢复产品默认顺序）
	// AgentPermissions —— 该机「各 agent 默认权限档」（present 才改；{}=清空全部定制）。
	AgentPermissions *map[string]string `json:"agentPermissions"`
}

type machineApplyResult struct {
	Code    int // 非 0 = 失败，按状态码与文案回
	Err     string
	Resp    gin.H
	Changed bool // 与预览冻结的设置不一致，没有写入
}

// scopeSettings 把「该机现在的接入范围 + 显示名」规整成工具看到的设置（与 currentMachineSettings 同口径）。
func scopeSettings(scope MachineScope, displayName string) machineSettings {
	return buildMachineSettings(displayName, resolveAllowedAgents(scope.Agents), scope.AgentShellAllowed(),
		scope.Workspaces, scope.DefaultAgent, scope.DefaultWorkspace, scope.AgentOrder, scope.AgentPermissions)
}

// machineSettingsPlan 是一次保存请求校验之后的完整计划：先把整个请求校验完（没有任何写入），再按固定顺序落地。
type machineSettingsPlan struct {
	name        *string // 已规整的显示名
	scopeChange bool
	before      MachineScope
	after       MachineScope
}

// planMachineSettings 只校验、不写任何东西：显示名、各项 scope 设置、预览之后的扩大判定。
// 任何一项不合法就整个请求失败，此时没有任何已生效的修改。
func (a *App) planMachineSettings(id string, req machineSettingsReq, scope MachineScope, foundScope bool, expect *machineSettings) (machineSettingsPlan, *machineApplyResult) {
	p := machineSettingsPlan{before: scope, after: scope}
	fail := func(code int, msg string) (machineSettingsPlan, *machineApplyResult) {
		return machineSettingsPlan{}, &machineApplyResult{Code: code, Err: msg}
	}
	if req.DisplayName != nil {
		if _, ok := a.registry.Get(id); !ok {
			return fail(http.StatusNotFound, "机器不存在")
		}
	}
	if req.DisplayName != nil {
		name := strings.TrimSpace(*req.DisplayName)
		if r := []rune(name); len(r) > 191 {
			name = string(r[:191])
		}
		p.name = &name
	}
	if req.Agents != nil {
		p.after.Agents = normalizeList(*req.Agents)
	}
	if slices.ContainsFunc(p.after.Agents, func(name string) bool { return strings.EqualFold(name, wire.SessionKindShell) }) {
		p.after.Agents = slices.DeleteFunc(slices.Clone(p.after.Agents), func(name string) bool {
			return strings.EqualFold(name, wire.SessionKindShell)
		})
		if len(p.after.Agents) == 0 {
			// A legacy shell-only list grants no regular agents. An empty list would grant all.
			p.after.Agents = []string{scopeNoneSentinel}
		}
		p.scopeChange = true
	}
	if req.Workspaces != nil {
		p.after.Workspaces = normalizeList(*req.Workspaces)
	}
	if req.DefaultAgent != nil {
		p.after.DefaultAgent = strings.TrimSpace(*req.DefaultAgent)
	}
	if req.DefaultWorkspace != nil {
		dir := strings.TrimSpace(*req.DefaultWorkspace)
		// 新设的目录必须落在（本次保存后的）可访问目录内；没改动的旧值不重复校验——白名单收窄后它只是回落，不拦保存。
		if dir != "" && dir != scope.DefaultWorkspace && !validDefaultWorkspace(dir, p.after.Workspaces) {
			return fail(http.StatusBadRequest, "默认工作目录必须是绝对路径，并落在这台机器可访问的目录之内")
		}
		p.after.DefaultWorkspace = dir
	}
	if req.AgentOrder != nil {
		order, err := sanitizeAgentOrder(*req.AgentOrder)
		if err != nil {
			return fail(http.StatusBadRequest, err.Error())
		}
		p.after.AgentOrder = order
	}
	if req.AgentPermissions != nil {
		machine, _ := a.registry.Get(id)
		permissions, err := sanitizeAgentPermissions(*req.AgentPermissions, machine.ReportedAgents)
		if err != nil {
			return fail(http.StatusBadRequest, err.Error())
		}
		p.after.AgentPermissions = permissions
	}
	p.scopeChange = p.scopeChange || req.Agents != nil || req.Workspaces != nil || req.DefaultAgent != nil || req.DefaultWorkspace != nil || req.AgentOrder != nil || req.AgentPermissions != nil
	// 带预览快照的写入（智能体工具）：以权威的原始接入范围复核「可驱动的智能体不扩大」，
	// 不靠两份已经压平的快照——空列表 = 不限，只开终端 = 没有智能体，压平后分不开。
	if p.scopeChange && expect != nil && foundScope && agentsWiden(scope, p.after) {
		return machineSettingsPlan{}, &machineApplyResult{Changed: true}
	}
	return p, nil
}

// writeMachineScope 落 scope（接入凭证上的范围）。失败返回要回给调用方的结果，此时 scope 没有改动。
func (a *App) writeMachineScope(actor, id string, origin auditOrigin, p machineSettingsPlan, foundScope bool) *machineApplyResult {
	updated := false
	if foundScope {
		var err error
		if updated, err = updateMachineScope(a.authn, id, p.after); err != nil {
			a.log.Warn("kite-relay: 保存机器 scope 暂不可用，拒绝自愈删除", zap.String("machine", id), zap.Error(err))
			return &machineApplyResult{Code: http.StatusServiceUnavailable, Err: "机器接入设置暂不可用，请稍后重试"}
		}
	}
	if updated {
		return nil
	}
	// 无有效 token（无主 / 未 enroll / 已吊销）→ 无可改 scope 的 token。 自愈：
	// 走到这里 ⟹ 无未吊销 token ⟹ OwnerOf 解不出 ⟹ 该条是「无主」的历史遗留重复僵尸（离线）。
	// 就地收尸让它从机群消失，并提示用户对当前在线机重配——而非硬 404 把用户卡死在死条上。
	if m, ok := a.registry.Get(id); ok && !m.Online {
		a.reapZombie(id, actor, "patch-selfheal")
		a.broadcastFleet()
		return &machineApplyResult{Code: http.StatusConflict, Err: "该机器是已失效的重复旧记录（已为你清理）；请对当前在线的机器重新配置。"}
	}
	// 失败保存也落审计：在线机走到真 404（条目在但无未吊销 token）此前不留痕，
	// 生产取证抓不到用户报错那一刻——留 no_active_token 便于下次撞门时区分
	// 「幂等误判（问题 A， 已修）」与「dup-zombie 死条（问题 B）」。
	a.audit.Log(origin.entry(AuditEntry{Kind: AuditMachineScope, MachineID: id, Actor: actor, Result: "no_active_token", Detail: scopeDetail(p.after)}))
	return &machineApplyResult{Code: http.StatusNotFound, Err: "机器无有效接入凭证，无法保存机器设置"}
}

func (a *App) applyMachineSettings(actor, id string, req machineSettingsReq, origin auditOrigin, expect *machineSettings) machineApplyResult {
	if code, msg := a.checkMachineOwner(id, actor); code != 0 {
		return machineApplyResult{Code: code, Err: msg}
	}
	scopeFields := req.Agents != nil || req.Workspaces != nil || req.DefaultAgent != nil || req.DefaultWorkspace != nil || req.AgentOrder != nil || req.AgentPermissions != nil

	// 改 scope 是「读—改—写」，要与 session.started 准入串行（见下）；带预览快照的写入整个都在锁里比对、再写。
	var scope MachineScope
	foundScope := false
	// 只改名称也进同一把锁：否则它能插进带快照写入的「比对—写入」之间。
	if scopeFields || expect != nil || req.DisplayName != nil {
		unlockMachine := a.lockMachineLifecycle(id)
		defer unlockMachine()
		var scopeErr error
		scope, foundScope, scopeErr = lookupMachineScope(a.authn, id)
		if scopeErr != nil {
			a.log.Warn("kite-relay: 保存机器设置前 scope 查询暂不可用",
				zap.String("machine", id), zap.Error(scopeErr))
			return machineApplyResult{Code: http.StatusServiceUnavailable, Err: "机器接入设置暂不可用，请稍后重试"}
		}
	}
	if expect != nil {
		name := ""
		if m, ok := a.registry.Get(id); ok {
			name = m.DisplayName
		}
		// 预览之后设置被别处改过（任何一项）：不覆盖，要求重新预览。
		now := scopeSettings(scope, name)
		if !machineSettingsEqual(now, *expect) {
			return machineApplyResult{Changed: true}
		}
	}

	// 先把整个请求校验完（没有任何写入），再按固定顺序落地：scope → 显示名；对外公开与审计最后一起做。
	plan, fail := a.planMachineSettings(id, req, scope, foundScope, expect)
	if fail != nil {
		return *fail
	}
	resp := gin.H{}
	if plan.scopeChange {
		if fail := a.writeMachineScope(actor, id, origin, plan, foundScope); fail != nil {
			return *fail
		}
	}
	if plan.name != nil {
		a.registry.SetDisplayName(id, *plan.name)
		a.audit.Log(origin.entry(AuditEntry{Kind: AuditMachineRename, MachineID: id, Actor: actor, Detail: textx.TruncForAudit(*plan.name)}))
		resp["displayName"] = *plan.name
	}
	if plan.scopeChange {
		// 就地按新 scope 重过滤可见 agents（不必等 daemon 重连）。
		a.registry.ApplyScope(id, plan.after)
		a.audit.Log(origin.entry(AuditEntry{Kind: AuditMachineScope, MachineID: id, Actor: actor, Detail: scopeDetail(plan.after)}))
		if plan.before.DefaultWorkspace != plan.after.DefaultWorkspace {
			a.audit.Log(origin.entry(AuditEntry{Kind: AuditMachineWorkspace, MachineID: id, Actor: actor, Detail: textx.TruncForAudit(plan.after.DefaultWorkspace)}))
		}
		resp["scope"] = plan.after
	}
	a.broadcastFleet()
	owner := actor
	if plan.scopeChange || plan.before.DefaultAgent != plan.after.DefaultAgent {
		if o, found, err := lookupMachineOwner(a.authn, id); err == nil && found && o != "" {
			owner = o
		}
	}
	if plan.scopeChange {
		a.announceFleetChange(owner, id)
	}
	// [汇流 DC-5b · V2-1] 默认智能体变了：目标是这台电脑、仍在等的智能体类授权卡逐张重推（卡上的参考值跟着变）。
	// 网页与 MCP 的机器设置写入都落到这个函数，不另挂钩子。
	if plan.before.DefaultAgent != plan.after.DefaultAgent {
		a.refreshAccessDecisionsForMachine(owner, id)
	}
	return machineApplyResult{Resp: resp}
}

// machineSettingsEqual 比对两份设置是否完全一致（全部 8 个字段）。
func machineSettingsEqual(x, y machineSettings) bool {
	return x.DisplayName == y.DisplayName && x.ShellAllowed == y.ShellAllowed && x.DefaultAgent == y.DefaultAgent && x.DefaultWorkspace == y.DefaultWorkspace &&
		reflect.DeepEqual(x.AllowedAgents, y.AllowedAgents) && reflect.DeepEqual(x.Workspaces, y.Workspaces) &&
		reflect.DeepEqual(x.AgentOrder, y.AgentOrder) && reflect.DeepEqual(x.AgentPermissions, y.AgentPermissions)
}

// agentsWiden 检查是否扩大可驱动的智能体范围，或新增智能体终端授权。
func agentsWiden(before, after MachineScope) bool {
	if after.AgentShellAllowed() && !before.AgentShellAllowed() {
		return true
	}
	if len(after.Agents) == 0 {
		return len(before.Agents) != 0
	}
	for _, name := range agentsOnly(after.Agents) {
		if !before.AllowsAgent(name) {
			return true
		}
	}
	return false
}

// machineUpdateHTTPError keeps the API and MCP error codes aligned.
func machineUpdateHTTPError(c *gin.Context, err error) {
	code, status := err.Error(), http.StatusServiceUnavailable
	switch code {
	case "invalid_arguments", "invalid_confirmation":
		status = http.StatusBadRequest
	case "not_found":
		status = http.StatusNotFound
	case "not_owner", "machine_scope_denied", "demo_denied":
		status = http.StatusForbidden
	case "machine_offline", "no_update_pending", "preview_stale", "nothing_scheduled", "update_in_progress", "backoff":
		status = http.StatusConflict
	}
	c.JSON(status, gin.H{"error": code})
}

func (a *App) getMachineUpdatePreview(c *gin.Context) {
	ctx, owner := c.Request.Context(), webActor(c)
	mode := c.Query("mode")
	switch mode {
	case "now", "when_idle", "cancel", "skip":
	default:
		machineUpdateHTTPError(c, errInvalidArguments)
		return
	}
	frozen, preview, err := a.planMachineUpdate(ctx, owner, machineToolArgs{MachineID: c.Param("id"), Mode: mode})
	if err != nil {
		machineUpdateHTTPError(c, err)
		return
	}
	out, err := a.issueWorkbenchPreview(ctx, owner, "user", wbUpdateMachine, frozen, preview)
	if err != nil {
		machineUpdateHTTPError(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

func (a *App) postMachineUpdate(c *gin.Context) {
	var req struct {
		ConfirmationToken string `json:"confirmationToken"`
	}
	if decodeStrictJSONBody(c, 4096, &req) != nil || req.ConfirmationToken == "" {
		machineUpdateHTTPError(c, errors.New("invalid_arguments"))
		return
	}
	ctx := c.Request.Context()
	owner := webActor(c)
	verified := false
	if a.upgradeWaiting.db != nil {
		run, found, err := a.loadMachineUpdateRunByToken(ctx, owner, digest.SHA256Hex(req.ConfirmationToken))
		if err != nil {
			machineUpdateHTTPError(c, errors.New("request_unavailable"))
			return
		}
		if found {
			verified = run.CredentialID == "user" && run.MachineID == c.Param("id")
		}
	}
	if !verified {
		ticket, err := a.loadAgentPreview(ctx, digest.SHA256Hex(req.ConfirmationToken))
		if err != nil || ticket.Credential != "user/"+owner || ticket.Tool != wbUpdateMachine {
			machineUpdateHTTPError(c, errors.New("invalid_confirmation"))
			return
		}
		var frozen struct {
			MachineID string `json:"machineId"`
		}
		if json.Unmarshal(ticket.Desktop, &frozen) != nil || frozen.MachineID != c.Param("id") {
			machineUpdateHTTPError(c, errors.New("invalid_confirmation"))
			return
		}
	}
	if verified {
		run, found, err := a.loadMachineUpdateRunByToken(ctx, owner, digest.SHA256Hex(req.ConfirmationToken))
		if err == nil && found {
			out, err := a.machineUpdateReceipt(run)
			if err != nil {
				machineUpdateHTTPError(c, err)
				return
			}
			c.JSON(http.StatusOK, out)
			return
		}
		machineUpdateHTTPError(c, errors.New("request_unavailable"))
		return
	}
	out, err := a.confirmAgentPreviewOnce(ctx, "user/"+owner, req.ConfirmationToken, wbUpdateMachine, func(key string, ticket agentStartPreview) (any, error) {
		var frozen frozenMachineUpdate
		if json.Unmarshal(ticket.Desktop, &frozen) != nil || frozen.MachineID != c.Param("id") {
			return nil, errors.New("invalid_confirmation")
		}
		return a.execMachineUpdatePlan(ctx, owner, "user", key, frozen)
	})
	if err != nil {
		machineUpdateHTTPError(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

func (a *App) getMachineUpdateStatus(c *gin.Context) {
	out, err := a.machineUpdateStatus(c.Request.Context(), webActor(c), c.Param("id"), c.Query("runId"))
	if err != nil {
		machineUpdateHTTPError(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

// putMachineUpdateFacts writes the update facts of one machine view. The status
// tool and kite_list_machines both use it, so web, MCP status and machine list
// report the same fields from the same snapshot.
func putMachineUpdateFacts(out map[string]any, m Machine) {
	if len(m.LegacyData) != 0 {
		out["legacyData"] = m.LegacyData
	}
	if len(m.UpdateWaitingFor) != 0 {
		out["updateWaitingFor"] = m.UpdateWaitingFor
	}
	if m.UpdateNotifiedTarget != "" {
		out["updateNotifiedTarget"] = m.UpdateNotifiedTarget
	}
	if !m.UpdateNotifiedAt.IsZero() {
		out["updateNotifiedAt"] = m.UpdateNotifiedAt
	}
	if m.UpdateFailures != 0 {
		out["updateFailures"] = m.UpdateFailures
	}
}

func (a *App) machineUpdateStatus(ctx context.Context, owner, machineID, runID string) (any, error) {
	m, err := a.ownedMachine(owner, machineID)
	if err != nil {
		return nil, err
	}
	if !machineInCredentialScope(ctx, machineID) {
		return nil, errors.New("machine_scope_denied")
	}
	a.populateMachineUpdateView(&m, time.Now())
	out := map[string]any{"state": m.UpdateState, "stateSince": m.UpdateStateSince, "waitingSince": m.UpdateWaitingSince, "scheduledUntil": m.UpdateScheduledUntil, "unavailableReason": m.UpdateUnavailable, "resumePlan": a.upgradeResumePlanView(machineID)}
	out["held"], out["actions"] = m.UpdateHeld, machineUpdateActions(m)
	putMachineUpdateFacts(out, m)
	if m.UpdateWindowUntil != nil {
		out["windowUntil"] = m.UpdateWindowUntil
	}
	if m.UpdateScheduleMode != "" {
		out["scheduleMode"] = m.UpdateScheduleMode
	}
	if target := a.manualPendingTargetFor(&m); target != "" {
		out["targetVersion"] = target
	}
	if m.LastUpdateDownload != nil {
		out["lastDownload"] = m.LastUpdateDownload
	}
	if a.upgradeWaiting.db != nil {
		run, found, err := a.loadMachineUpdateRun(ctx, owner, machineID, runID)
		if err != nil {
			return nil, errors.New("request_unavailable")
		}
		if found {
			out["lastRun"] = run
		} else if runID != "" {
			return nil, errors.New("not_found")
		}
	} else if runID != "" {
		return nil, errors.New("request_unavailable")
	}
	return out, nil
}

// scheduleMachineUpdate atomically persists the queue entry and its receipt.
// The lifecycle lock serializes it with new session admission on this relay.
func (a *App) scheduleMachineUpdate(ctx context.Context, owner, credential, machineID, target, tokenHash string, sessions []string, pendingStarts int) (any, error) {
	unlock := a.lockMachineLifecycle(machineID)
	if code, _ := a.checkMachineOwner(machineID, owner); code != 0 {
		unlock()
		return nil, errors.New("not_owner")
	}
	current := a.sessions.RunningByMachine(machineID)
	sort.Strings(current)
	valid := target == a.manualTargetFor(machineID) && a.upgradeScheduler.pendingStarts(machineID) == pendingStarts && slices.Equal(current, sessions)
	unlock()
	if !valid {
		return map[string]any{"status": "preview_stale"}, nil
	}
	return a.writeMachineUpdateSchedule(ctx, owner, credential, machineID, target, tokenHash, "when_idle", machineUpdateRunRecord{})
}

func (a *App) writeMachineUpdateSchedule(ctx context.Context, owner, credential, machineID, target, tokenHash, mode string, replaced machineUpdateRunRecord) (map[string]any, error) {
	u := &a.upgradeWaiting
	if u.db == nil {
		return nil, errors.New("request_unavailable")
	}
	now := a.sessions.now().UTC()
	until := now.Add(a.updatePolicy.ScheduleWindow)
	runID := uuid.NewString()
	out := map[string]any{"status": "scheduled", "runId": runID, "until": until}
	if mode == "now" {
		out["waitingFor"] = "release_job"
	}
	receipt, _ := json.Marshal(out)
	tx, err := u.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	defer func() { _ = tx.Rollback() }()
	if replaced.RunID != "" {
		if _, err := writeScheduleSettlement(ctx, tx, replaced, "cancelled", "replaced_by_now", now, nil); err != nil {
			return nil, errors.New("request_unavailable")
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT IGNORE INTO machine_upgrade_waiting (machine_id,since,updated_at) VALUES (?,?,?)`, machineID, now, now); err != nil {
		return nil, errors.New("request_unavailable")
	}
	changed, err := tx.ExecContext(ctx, `UPDATE machine_upgrade_waiting SET state='scheduled',state_since=?,scheduled_by=?,scheduled_until=?,schedule_run_id=?,updated_at=? WHERE machine_id=? AND schedule_run_id=''`, now, owner, until, runID, now, machineID)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	count, err := changed.RowsAffected()
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if count != 1 {
		return map[string]any{"status": "preview_stale"}, nil
	}
	run := machineUpdateRunRecord{RunID: runID, MachineID: machineID, AccountID: owner, ConfirmationHash: tokenHash,
		CredentialID: credential, Receipt: receipt, Target: target, Mode: mode, StartedAt: now, Outcome: "scheduled"}
	if err := insertMachineUpdateRun(ctx, tx, run); err != nil {
		return nil, errors.New("request_unavailable")
	}
	if err = tx.Commit(); err != nil {
		return nil, errors.New("request_unavailable")
	}
	if replaced.RunID != "" {
		a.clearSettledSchedule(machineID, replaced.RunID)
	}
	u.mu.Lock()
	if u.rows == nil {
		u.rows = map[string]upgradeWaitRecord{}
	}
	rec := u.rows[machineID]
	if rec.Since.IsZero() {
		rec.Since = now
	}
	rec.State, rec.StateSince, rec.ScheduledBy, rec.ScheduledUntil, rec.ScheduleRunID, rec.ScheduleMode = "scheduled", now, owner, until, runID, mode
	u.rows[machineID] = rec
	u.mu.Unlock()
	a.wakeUpgrade(machineID)
	a.broadcastFleet()
	return out, nil
}

func (a *App) settledScheduleCancelResult(ctx context.Context, owner, machineID, runID string) (any, error) {
	run, found, err := a.loadMachineUpdateRun(ctx, owner, machineID, runID)
	if err != nil || !found {
		return nil, errors.New("request_unavailable")
	}
	if run.Outcome == "scheduled" {
		return nil, errors.New("request_unavailable")
	}
	a.clearSettledSchedule(machineID, runID)
	switch run.Outcome {
	case "cancelled":
		return map[string]any{"status": "schedule_cancelled"}, nil
	case "expired":
		return nil, errors.New("nothing_scheduled")
	default:
		receipt, _ := a.machineUpdateReceipt(run)
		return receipt, nil
	}
}

func (a *App) skipMachineUpdateWindow(owner, machineID, target, windowID string) (any, error) {
	unlock := a.lockMachineLifecycle(machineID)
	defer func() {
		unlock()
		a.flushUpgradeWindowReleases(machineID)
		a.refreshMachineUpdateSnapshot(machineID, a.sessions.now())
		a.broadcastFleet()
	}()
	if code, _ := a.checkMachineOwner(machineID, owner); code != 0 {
		return nil, errors.New("not_owner")
	}
	if !a.hub.DaemonOnline(machineID) {
		return nil, errors.New("machine_offline")
	}
	window := a.upgradeScheduler.activeUpdateWindow(machineID)
	now := a.sessions.now()
	if window.id == "" || window.id != windowID || window.target != target || a.targetVersionFor(machineID) != target ||
		!a.releaseHooks().RolloutOpen() || !now.Before(window.until) {
		return map[string]any{"status": "preview_stale"}, nil
	}
	a.closeUpdateWindowLocked(machineID, updateWindowSkipped, now)
	return map[string]any{"status": "window_skipped"}, nil
}

func (a *App) cancelMachineUpdateSchedule(ctx context.Context, owner, credential, machineID, target, expectedRunID, tokenHash string) (any, error) {
	unlock := a.lockMachineLifecycle(machineID)
	rec := a.upgradeWaiting.schedule(machineID)
	if attempt := a.currentUpgradeAttempt(machineID); attempt != nil && (expectedRunID == "" || attempt.RunID == expectedRunID) {
		unlock()
		return nil, errors.New("update_in_progress")
	}
	unlock()
	if rec.ScheduleRunID == "" {
		return nil, errors.New("nothing_scheduled")
	}
	if expectedRunID != rec.ScheduleRunID || owner != rec.ScheduledBy {
		return map[string]any{"status": "preview_stale"}, nil
	}
	if a.upgradeWaiting.db == nil {
		return nil, errors.New("request_unavailable")
	}
	run, found, err := a.loadMachineUpdateRun(ctx, owner, machineID, expectedRunID)
	if err != nil || !found {
		return nil, errors.New("request_unavailable")
	}
	now := a.sessions.now().UTC()
	tx, err := a.upgradeWaiting.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	defer func() { _ = tx.Rollback() }()
	changed, err := writeScheduleSettlement(ctx, tx, run, "cancelled", "", now, nil)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !changed {
		// CR D5: someone else settled this schedule first; answer with what actually happened.
		_ = tx.Rollback()
		return a.settledScheduleCancelResult(ctx, owner, machineID, expectedRunID)
	}
	receipt, _ := json.Marshal(map[string]any{"status": "schedule_cancelled"})
	err = insertMachineUpdateRun(ctx, tx, machineUpdateRunRecord{
		RunID: uuid.NewString(), MachineID: machineID, AccountID: owner, Target: target, Mode: "cancel",
		StartedAt: now, FinishedAt: now, Outcome: "cancelled", ConfirmationHash: tokenHash, CredentialID: credential, Receipt: receipt,
	})
	if err != nil || tx.Commit() != nil {
		return nil, errors.New("request_unavailable")
	}
	a.clearSettledSchedule(machineID, expectedRunID)
	a.wakeUpgrade(machineID)
	a.broadcastFleet()
	return decodePreviewResult(receipt)
}
