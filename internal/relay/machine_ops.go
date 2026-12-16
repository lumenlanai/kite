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
	sessiontools "github.com/lumenlanai/kite/mcptools"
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
}

type machineUpgradeResult struct {
	NextAt  time.Time
	RunID   string
	Unknown bool
	Code    int // 非 0 = 失败，按状态码与文案回
	Err     string
	Target  string
	Planned int
	Changed bool // 与预览冻结的范围不一致，没有下发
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
	// Serialize both legacy and confirmed dispatch against automatic and scheduled sends.
	unlock := a.lockMachineLifecycle(id)
	defer unlock()
	target := a.manualTargetFor(id)
	if target == "" {
		return machineUpgradeResult{Code: http.StatusConflict, Err: "服务端未配置接入程序目标版本，无法立即升级"}
	}
	machine, found := a.registry.Get(id)
	if !found || !machine.Online {
		return machineUpgradeResult{Code: http.StatusConflict, Err: "machine_offline"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	activity := a.machineActivity(ctx, machine)
	cancel()
	if !machine.UpgradeBlockersKnown || !activity.known || activity.busy {
		if tokenHash != "" {
			return machineUpgradeResult{Changed: true}
		}
		return machineUpgradeResult{Code: http.StatusConflict, Err: "preview_stale"}
	}
	if expect != nil {
		running := nonNilStrings(activity.ids)
		sort.Strings(running)
		if target != expect.Target || !reflect.DeepEqual(running, nonNilStrings(expect.Sessions)) {
			return machineUpgradeResult{Changed: true}
		}
	}
	if !a.hasMachineUpdatePersistence() {
		return machineUpgradeResult{Code: http.StatusServiceUnavailable, Err: "request_unavailable"}
	}
	conn, _ := a.hub.DaemonConn(id)
	now := a.sessions.now()
	if tokenHash != "" {
		a.upgradeScheduler.clearFailureBackoff(id)
	}
	if reason, source := a.upgradeSendWaitReason(id, target, now, true); reason.Code != "" {
		a.logUpgradeBlocked(id, reason, source)
		switch reason.Code {
		case "update_in_progress":
			return machineUpgradeResult{Code: http.StatusConflict, Err: "update_in_progress"}
		case "backoff":
			return machineUpgradeResult{Code: http.StatusConflict, Err: "backoff", NextAt: reason.NextAt}
		default:
			return machineUpgradeResult{Code: http.StatusConflict, Err: "no_update_pending"}
		}
	}
	// 决定执行：关停名单先落库，再发升级帧。同一台电脑、同一个目标同时只允许一份名单。
	if active, ok := a.activeUpgradeShutdownList(id); ok && active != upgradeShutdownListKey(id, target) {
		return machineUpgradeResult{Code: http.StatusConflict, Err: "update_in_progress"}
	}
	if a.beginUpgradeShutdown(id, target, actor, true) {
		a.closeUpdateWindowLocked(id, updateWindowHandedOff, a.sessions.now())
	}
	if !a.hub.isCurrentDaemon(id, conn) {
		return machineUpgradeResult{Code: http.StatusConflict, Err: "machine_offline"}
	}
	runID := uuid.NewString()
	startedAt := time.Now().UTC()
	rows, continuable := a.updateRunSessionRows(id)
	planned := len(continuable)
	receipt, _ := json.Marshal(map[string]any{"status": "update_started", "runId": runID, "target": target, "sessionsToResume": planned})
	dbCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.saveMachineUpdateRun(dbCtx, machineUpdateRunRecord{RunID: runID, MachineID: id, AccountID: actor,
		ConfirmationHash: tokenHash, CredentialID: credential, Receipt: receipt, Target: target, Mode: "now",
		StartedAt: startedAt, DispatchedAt: startedAt, Outcome: "dispatched", Sessions: rows}); err != nil {
		return machineUpgradeResult{Code: http.StatusServiceUnavailable, Err: "request_unavailable"}
	}
	f, err := wire.NewFrame(wire.TypeDaemonUpgrade, wire.DaemonUpgrade{
		TargetVersion: target, NoDelta: !a.cfg.UpdateDelta, Force: true, RunID: runID, Reason: wire.UpgradeReasonUserForced,
		ExpiresAt: startedAt.Add(fleetUpdatePolicy.InstallTimeout).Format(time.RFC3339Nano),
	})
	if err != nil {
		return machineUpgradeResult{RunID: runID, Target: target, Unknown: true}
	}
	f.MachineID = id
	// 在线才下发；离线机 SendToDaemon 返 false → 明确告知，不假装已触发。
	// 名单留着：兜底扫描会在电脑上线后继续这次关停 / 升级。
	if !a.enqueueMachineUpgradeLocked(id, f, target, conn, now) {
		receipt, _ := json.Marshal(map[string]any{"status": "result_unknown", "runId": runID, "target": target})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if a.upgradeWaiting.db == nil {
			if err := a.updateRunRepo.MarkUnknown(runID, "send_unavailable", receipt); err == nil {
				return machineUpgradeResult{RunID: runID, Target: target, Unknown: true}
			}
			return machineUpgradeResult{RunID: runID, Target: target, Planned: planned}
		}
		if _, err := a.upgradeWaiting.db.ExecContext(ctx, `UPDATE machine_update_runs SET outcome='unknown',reason='send_unavailable',finished_at=?,receipt_json=? WHERE run_id=? AND outcome='dispatched'`, time.Now().UTC(), string(receipt), runID); err == nil {
			return machineUpgradeResult{RunID: runID, Target: target, Unknown: true}
		}
		// A persisted receipt remains authoritative when the result write fails.
		return machineUpgradeResult{RunID: runID, Target: target, Planned: planned}
	}
	a.upgradeScheduler.markShutdownForced(id, target)
	a.audit.Log(origin.entry(AuditEntry{
		Kind: AuditDaemonUpgrade, MachineID: id, Actor: actor,
		Detail: fmt.Sprintf("user-forced -> %s (Force=true) resume=%d", target, planned),
	}))
	return machineUpgradeResult{Target: target, Planned: planned, RunID: runID}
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
	// [汇流 DC-5b · V2-1] 默认智能体变了：目标是这台电脑、仍在等的智能体类授权卡逐张重推（卡上的参考值跟着变）。
	// 网页与 MCP 的机器设置写入都落到这个函数，不另挂钩子。
	if plan.before.DefaultAgent != plan.after.DefaultAgent {
		owner := actor
		if o, found, err := lookupMachineOwner(a.authn, id); err == nil && found && o != "" {
			owner = o
		}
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
	raw, _ := json.Marshal(map[string]any{"machineId": c.Param("id"), "mode": c.Query("mode")})
	out, err := a.workbenchMachineToolCall(c.Request.Context(), webActor(c), "user", sessiontools.PreviewMachineUpdate, raw)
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
	raw, _ := json.Marshal(req)
	out, err := a.workbenchMachineToolCall(c.Request.Context(), webActor(c), "user", sessiontools.UpdateMachine, raw)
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
	if a.upgradeWaiting.db == nil {
		return nil, errors.New("request_unavailable")
	}
	unlock := a.lockMachineLifecycle(machineID)
	defer unlock()
	if code, _ := a.checkMachineOwner(machineID, owner); code != 0 {
		return nil, errors.New("not_owner")
	}
	current := append([]string{}, a.sessions.RunningByMachine(machineID)...)
	sort.Strings(current)
	if target != a.manualTargetFor(machineID) || a.upgradeScheduler.pendingStarts(machineID) != 0 || !reflect.DeepEqual(current, nonNilStrings(sessions)) {
		return map[string]any{"status": "preview_stale"}, nil
	}
	now := time.Now().UTC()
	until := now.Add(fleetUpdatePolicy.ScheduleWindow)
	runID := uuid.NewString()
	receipt, _ := json.Marshal(map[string]any{"status": "scheduled", "runId": runID, "until": until})
	tx, err := a.upgradeWaiting.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	defer func() { _ = tx.Rollback() }()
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
	_, err = tx.ExecContext(ctx, `INSERT INTO machine_update_runs (run_id,machine_id,account_id,confirmation_hash,credential_id,receipt_json,target,mode,started_at,outcome,reason,sessions_json) VALUES (?,?,?,?,?,?,?,'when_idle',?,'scheduled','','[]')`, runID, machineID, owner, tokenHash, credential, string(receipt), target, now)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if err = tx.Commit(); err != nil {
		return nil, errors.New("request_unavailable")
	}
	u := &a.upgradeWaiting
	u.mu.Lock()
	if u.rows == nil {
		u.rows = map[string]upgradeWaitRecord{}
	}
	rec := u.rows[machineID]
	if rec.Since.IsZero() {
		rec.Since = now
	}
	rec.State, rec.StateSince, rec.ScheduledBy, rec.ScheduledUntil, rec.ScheduleRunID = "scheduled", now, owner, until, runID
	u.rows[machineID] = rec
	u.mu.Unlock()
	a.closeUpdateWindowLocked(machineID, updateWindowTargetGone, a.sessions.now())
	a.broadcastFleet()
	return decodePreviewResult(receipt)
}

func (a *App) skipMachineUpdateWindow(owner, machineID, target, windowID string) (any, error) {
	unlock := a.lockMachineLifecycle(machineID)
	defer unlock()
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
	if expectedRunID == "" {
		// 自动更新已经开始关停：不能取消（U5），回 update_in_progress；还没开始就没有可取消的。
		unlock := a.lockMachineLifecycle(machineID)
		defer unlock()
		defer a.broadcastFleet()
		if a.hasOpenUpgradeShutdown(machineID) || a.upgradeScheduler.isDraining(machineID) {
			return nil, errors.New("update_in_progress")
		}
		return nil, errors.New("nothing_scheduled")
	}
	if a.upgradeWaiting.db == nil {
		return nil, errors.New("request_unavailable")
	}
	unlock := a.lockMachineLifecycle(machineID)
	defer unlock()
	u := &a.upgradeWaiting
	defer a.broadcastFleet()
	u.mu.Lock()
	defer u.mu.Unlock()
	rec, ok := u.rows[machineID]
	if !ok || rec.ScheduleRunID == "" {
		return nil, errors.New("nothing_scheduled")
	}
	if rec.ScheduleRunID != expectedRunID || rec.ScheduledBy != owner {
		return map[string]any{"status": "preview_stale"}, nil
	}
	// 已经开始关停 / 已下发：取消不了（U5）。
	if a.hasOpenUpgradeShutdown(machineID) || a.upgradeScheduler.isDraining(machineID) {
		return nil, errors.New("update_in_progress")
	}
	tx, err := u.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, `UPDATE machine_upgrade_waiting SET scheduled_by='',scheduled_until=NULL,schedule_run_id='',updated_at=? WHERE machine_id=? AND schedule_run_id=?`, time.Now().UTC(), machineID, expectedRunID)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	n, err := result.RowsAffected()
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if n != 1 {
		return map[string]any{"status": "preview_stale"}, nil
	}
	result, err = tx.ExecContext(ctx, `UPDATE machine_update_runs SET outcome='cancelled',finished_at=? WHERE run_id=? AND account_id=? AND machine_id=? AND outcome='scheduled'`, time.Now().UTC(), expectedRunID, owner, machineID)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	n, err = result.RowsAffected()
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if n != 1 {
		return map[string]any{"status": "preview_stale"}, nil
	}
	receipt, _ := json.Marshal(map[string]any{"status": "schedule_cancelled"})
	_, err = tx.ExecContext(ctx, `INSERT INTO machine_update_runs (run_id,machine_id,account_id,confirmation_hash,credential_id,receipt_json,target,mode,started_at,finished_at,outcome,reason,sessions_json) VALUES (?,?,?,?,?,?,?,'cancel',?,?,'cancelled','','[]')`, uuid.NewString(), machineID, owner, tokenHash, credential, string(receipt), target, time.Now().UTC(), time.Now().UTC())
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if err = tx.Commit(); err != nil {
		return nil, errors.New("request_unavailable")
	}
	rec.ScheduledBy, rec.ScheduleRunID, rec.ScheduledUntil = "", "", time.Time{}
	u.rows[machineID] = rec
	return map[string]any{"status": "schedule_cancelled"}, nil
}
