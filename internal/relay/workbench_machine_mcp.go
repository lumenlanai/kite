package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strings"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// 电脑页（设备）对应的智能体工具：现在更新、读 / 改机器设置。
//
// 与网页走同一条路：读的是同一份机群快照；写调用的是网页那两个处理函数共用的内部函数
// （startMachineUpgrade、applyMachineSettings，见 machine_ops.go），owner 校验、锁、审计、广播只有一份，
// 来源（凭据标识、来源 IP）随参数传入，每次操作只落一条审计。写类一律先预览、用户同意后凭确认票执行，
// 确认幂等（同一张票只执行一次）。
//
// 设置只接受「收紧」类改动：只要有一项会让这台电脑能做的事变多（放开 shell、不限目录或新增目录、新增可驱动的
// 智能体、权限档不是 attended），就不发确认票、不执行，请用户自己在网页「设备」页改——智能体不能给自己放权。
//
// 有意不提供：接入新电脑（要用户在那台电脑上自己运行安装命令，智能体不代执行、也不生成接入凭据）、
// 轮换接入凭证、永久移除机器。

// 与网页「现在更新」确认框同一句代价说明。
const machineUpdateEffect = "Current work on this computer is interrupted. After the update, conversations that support continuing are resumed; terminals and conversations that cannot continue are not resumed automatically."

func workbenchMachineTools() []sessiontools.Tool {
	str := map[string]any{"type": "string"}
	strs := map[string]any{"type": "array", "maxItems": 50, "items": map[string]any{"type": "string", "maxLength": 512}}
	tool := func(name, desc string, readOnly bool, props map[string]any) sessiontools.Tool {
		return sessiontools.Tool{Annotations: &sessiontools.ToolAnnotations{ReadOnlyHint: readOnly}, Name: name, Description: desc, InputSchema: map[string]any{"type": "object", "properties": props, "additionalProperties": false}}
	}
	return []sessiontools.Tool{
		tool(wbUpdateMachineSettings, "Change one computer's settings. Give machineId plus only the fields to change: displayName, allowedAgents (non-empty list of agent names), shellAllowed, workspaces (list of folder prefixes; [] = any folder), defaultAgent ('' clears = follow the computer; must be allowed and installed), defaultWorkspace (absolute folder used when a task or session does not say where to work; '' clears = use the folder the computer reports; must be inside the allowed workspace folders), agentOrder, agentPermissions (agent name → mode; {} clears all; 'default' removes one). Only changes that keep or reduce what the computer can do are accepted here (turn agent terminal access off, fewer agents, fewer folders or a limit where there was none, permission mode 'attended', name, order, default agent). A change that makes the computer able to do more (agent terminal access on, any folder or more folders, more agents, any other permission mode, or going back to the default mode) is refused with needs_user_confirmation_in_web: tell the user to change it themselves on the console's Devices page. This sends a decision showing each change to the user. The result arrives in your conversation, and get_decision also shows it. If any setting changes while the card is pending, the server asks for a fresh decision. Rotating the access credential and removing the computer are not available here; restart uses preview_machine_restart and restart_machine.", false, map[string]any{
			"machineId": str, "displayName": str, "allowedAgents": strs, "shellAllowed": map[string]any{"type": "boolean"},
			"workspaces": strs, "defaultAgent": str, "defaultWorkspace": str, "agentOrder": strs,
			"agentPermissions":  map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string", "maxLength": 64}},
			"confirmationToken": str,
		}),
	}
}

type machineToolArgs struct {
	RunID            string             `json:"runId,omitempty"`
	Mode             string             `json:"mode,omitempty"`
	MachineID        string             `json:"machineId,omitempty"`
	DisplayName      *string            `json:"displayName,omitempty"`
	AllowedAgents    *[]string          `json:"allowedAgents,omitempty"`
	ShellAllowed     *bool              `json:"shellAllowed,omitempty"`
	Workspaces       *[]string          `json:"workspaces,omitempty"`
	DefaultAgent     *string            `json:"defaultAgent,omitempty"`
	DefaultWorkspace *string            `json:"defaultWorkspace,omitempty"`
	AgentOrder       *[]string          `json:"agentOrder,omitempty"`
	AgentPermissions *map[string]string `json:"agentPermissions,omitempty"`
	Confirm          string             `json:"confirmationToken,omitempty"`
}

func (a *App) workbenchMachineToolCall(ctx context.Context, owner, credential, name string, raw json.RawMessage) (any, error) {
	if name == wbInstallAgent {
		return a.workbenchInstallAgent(ctx, owner, raw)
	}
	if name == wbListAgentInstalls {
		return a.workbenchListAgentInstalls(ctx, owner, credential, raw)
	}
	if name == wbUpdateMachine || name == sessiontools.PreviewMachineUpdate {
		return a.workbenchUpdateMachine(ctx, owner, name, raw)
	}
	if name == wbUpdateMachineSettings {
		return a.workbenchUpdateMachineSettings(ctx, owner, raw)
	}
	var args machineToolArgs
	if jsonx.DecodeStrict(raw, &args) != nil {
		return nil, errors.New("invalid_arguments")
	}
	if args.Confirm != "" {
		// 确认时只能带票：预览冻结了要做的事，不允许确认时再改。
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil || len(fields) != 1 {
			return nil, errors.New("invalid_arguments")
		}
	}
	switch name {
	case sessiontools.GetMachineUpdateStatus:
		return a.machineUpdateStatus(ctx, owner, args.MachineID, args.RunID)
	case wbGetMachineSettings:
		m, err := a.ownedMachine(owner, args.MachineID)
		if err != nil {
			return nil, err
		}
		if !machineInCredentialScope(ctx, m.ID) {
			return nil, errors.New("machine_scope_denied")
		}
		cur, err := a.machineSettingsNow(m)
		if err != nil {
			return nil, err
		}
		if a.adminOwns(owner, m.ID) {
			m.AdminRunActive = a.adminRunActiveView(owner, m.ID)
		} else {
			m.AdminRun, m.AdminRunActive = nil, nil
		}
		return machineSettingsView(m, cur), nil
	}
	return nil, errors.New("unknown_tool")
}

// ownedMachine 取一台自己拥有的机器的当前快照（与网页机群同源）。
// 看不见的（不存在、别人的）一律 not_found；经分享可见但不归自己的 not_owner。
func (a *App) ownedMachine(owner, id string) (Machine, error) {
	id = strings.TrimSpace(id)
	if id == "" || len(id) > 128 {
		return Machine{}, errors.New("invalid_arguments")
	}
	for _, m := range a.buildFleetSnapshotFor(owner).Machines {
		if m.ID != id {
			continue
		}
		if !m.Owned {
			return Machine{}, errors.New("not_owner")
		}
		// 本版 MCP 明确消费 runtime.v1，原始原因不经旧网页投影。
		if m.SupportedAgents != nil {
			m.SupportedAgents = a.buildSupportedAgents(nil, m.ID, m.ReportedAgents, true)
			a.enrichAgentKeyMachine(owner, &m)
		}
		return m, nil
	}
	return Machine{}, errors.New("not_found")
}

// workbenchOrigin 是这次写操作的来源：来源 IP / UA（postSessionMCP 放进上下文）+ 经哪个凭据（审计里认得出）。
func workbenchOrigin(ctx context.Context, credential string) auditOrigin {
	ip, ua, _ := sessiontools.MCPOriginFromContext(ctx)
	o := auditOrigin{IP: ip, UA: ua, Via: "source=workbench_mcp"}
	if credential != "" && credential != "user" {
		o.Via += " credential=" + credential
	}
	return o
}

// machineInCredentialScope 报告这次调用的凭据是否被允许碰这台电脑（凭据带机器范围时逐台校验）。
// 用户面（没有凭据）不受限。预览与确认都要查：预览之后范围可能被收窄。
func machineInCredentialScope(ctx context.Context, id string) bool {
	c, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential)
	if !ok {
		return true
	}
	return len(c.Machines) == 0 || hasScope(c.Machines, id)
}

// ── 现在更新 ──

type machineUpdateReleaseJob struct {
	JobID string `json:"jobId"`
}

func machineUpdateReleaseJobs(blockers []wire.UpgradeBlocker) []machineUpdateReleaseJob {
	seen := map[string]bool{}
	jobs := []machineUpdateReleaseJob{}
	for _, b := range blockers {
		if b.JobID != "" && !seen[b.JobID] {
			seen[b.JobID] = true
			jobs = append(jobs, machineUpdateReleaseJob{JobID: b.JobID})
		}
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].JobID < jobs[j].JobID })
	return jobs
}

// machineUpdateReceipt derives a confirmation's receipt from whether the run was committed,
// so the same ticket always gets the same answer.
func (a *App) machineUpdateReceipt(run machineUpdateRunRecord) (any, error) {
	if run.Mode == "cancel" || run.Mode == "when_idle" && run.Outcome == "scheduled" {
		return decodePreviewResult(run.Receipt)
	}
	if run.Mode == "now" && len(run.Receipt) != 0 {
		// Runs confirmed by an older relay stored their receipt at confirmation; replay it.
		// A mode=now schedule stores a "scheduled" receipt and is derived like any other run.
		if stored, err := decodePreviewResult(run.Receipt); err == nil {
			if receipt, _ := stored.(map[string]any); receipt["status"] != "scheduled" {
				return stored, nil
			}
		}
	}
	result := map[string]any{"runId": run.RunID, "target": run.Target}
	switch run.Outcome {
	case "dispatched", "updated", "unknown", "failed":
		count := 0
		for _, row := range run.Sessions {
			if row.AfterUpdate == "auto_resume" {
				count++
			}
		}
		result["status"], result["sessionsToResume"] = "update_started", count
	case "scheduled":
		result["status"], result["waitingFor"] = "scheduled", "release_job"
		result["until"] = run.StartedAt.Add(a.updatePolicy.ScheduleWindow)
	default:
		result["status"] = "preview_stale"
	}
	return result, nil
}

const approvalMachineUpdate = "machine_update"

type frozenMachineUpdate struct {
	MachineID     string                    `json:"machineId"`
	Mode          string                    `json:"mode"`
	ScheduleRunID string                    `json:"scheduleRunId,omitempty"`
	WindowID      string                    `json:"windowId,omitempty"`
	Target        string                    `json:"target"`
	Sessions      []string                  `json:"sessions"`
	PendingStarts *int                      `json:"pendingStarts,omitempty"`
	ConnectedAt   *int64                    `json:"connectedAt,omitempty"`
	ReleaseJobs   []machineUpdateReleaseJob `json:"releaseJobs"`
}

func (a *App) workbenchUpdateMachine(ctx context.Context, owner, name string, raw json.RawMessage) (any, error) {
	caller, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential)
	if !ok {
		caller = agentCredential{Owner: owner, ID: "user:" + owner}
	}
	var input consentInput
	var id string
	if name == wbUpdateMachine {
		var err error
		input, err = a.consentToolInput(ctx, caller, name, raw)
		if err != nil {
			return nil, err
		}
		cardID, replay, err := a.lookupConsent(ctx, caller, approvalMachineUpdate, input)
		if err != nil || replay != nil {
			return replay, err
		}
		id, raw = cardID, input.Raw
	}
	var args struct {
		MachineID string `json:"machineId"`
		Mode      string `json:"mode"`
	}
	if jsonx.DecodeStrict(raw, &args) != nil {
		return nil, errInvalidArguments
	}
	if args.Mode == "" && name == wbUpdateMachine {
		args.Mode = "now"
		a.audit.Log(AuditEntry{Kind: AuditReviewRequest, Actor: owner, MachineID: args.MachineID, Result: "no_mode", Detail: "reason=update_machine_without_mode"})
	}
	switch args.Mode {
	case "now", "when_idle", "cancel", "skip":
	default:
		return nil, errInvalidArguments
	}
	frozen, preview, err := a.planMachineUpdate(ctx, owner, machineToolArgs{MachineID: args.MachineID, Mode: args.Mode})
	if err != nil {
		return nil, err
	}
	if name == sessiontools.PreviewMachineUpdate {
		return preview, nil
	}
	subject := a.machineNameOnly(frozen.MachineID)
	ap := actionApproval{Kind: approvalMachineUpdate, Payload: actionApprovalPayload{
		Kind: approvalMachineUpdate, Subject: subject, Variant: args.Mode, MachineIDs: []string{frozen.MachineID},
	}}
	return a.createConsent(ctx, caller, id, input, ap, frozen, preview, approvalAsk(approvalMachineUpdate, args.Mode, agenttext.P{"machine": subject}), "")
}

func (a *App) execMachineUpdatePlan(ctx context.Context, owner, credential, key string, f frozenMachineUpdate) (any, error) {
	m, err := a.ownedMachine(owner, f.MachineID)
	if err != nil {
		return nil, err
	}
	if !machineInCredentialScope(ctx, f.MachineID) {
		return nil, errors.New("machine_scope_denied")
	}
	if f.Mode == "cancel" {
		return a.cancelMachineUpdateSchedule(ctx, owner, credential, f.MachineID, f.Target, f.ScheduleRunID, key)
	}
	if f.Mode == "skip" {
		return a.skipMachineUpdateWindow(owner, f.MachineID, f.Target, f.WindowID)
	}
	if f.PendingStarts == nil || f.Sessions == nil || f.Mode != "when_idle" && (f.ConnectedAt == nil || f.ReleaseJobs == nil) {
		return map[string]any{"status": "preview_stale"}, nil
	}
	if f.Mode == "when_idle" {
		if !m.Online {
			return nil, errors.New("machine_offline")
		}
		if m.UpdateUnavailable != "" {
			return nil, errors.New("update_unavailable")
		}
		return a.scheduleMachineUpdate(ctx, owner, credential, f.MachineID, f.Target, key, f.Sessions, *f.PendingStarts)
	}
	if f.Mode != "" && f.Mode != "now" {
		return nil, errors.New("request_unavailable")
	}
	// 预览之后状态可能变了：已经更新完、或掉线了，如实说，不硬发。
	if !m.Online {
		return nil, errors.New("machine_offline")
	}
	res := a.startMachineUpgradeTracked(owner, f.MachineID, true, workbenchOrigin(ctx, credential), &upgradeExpect{Target: f.Target, Sessions: f.Sessions, PendingStarts: *f.PendingStarts, ConnectedAt: *f.ConnectedAt, ReleaseJobs: f.ReleaseJobs}, key, credential)
	switch {
	case res.Changed:
		return map[string]any{"status": "preview_stale"}, nil
	case !res.ScheduledUntil.IsZero():
		return map[string]any{"status": "scheduled", "runId": res.RunID, "target": res.Target, "until": res.ScheduledUntil, "waitingFor": "release_job"}, nil
	case res.Code == 0:
		return map[string]any{"status": "update_started", "runId": res.RunID, "target": res.Target, "sessionsToResume": res.Planned}, nil
	case res.Code == http.StatusForbidden:
		return nil, errors.New("not_owner")
	case res.Err == "update_in_progress":
		if res.RunID == "" {
			return map[string]any{"status": res.Err}, nil
		}
		return map[string]any{"status": res.Err, "runId": res.RunID}, nil
	case res.Err == "backoff":
		return map[string]any{"status": res.Err, "nextAt": res.NextAt}, nil
	case res.Err == "no_update_pending":
		return map[string]any{"status": "preview_stale"}, nil
	case res.Code == http.StatusConflict:
		return nil, errors.New("machine_offline")
	case res.Code == http.StatusBadRequest:
		return nil, errors.New("invalid_arguments")
	}
	return nil, errors.New("request_unavailable")
}

func (a *App) planMachineUpdate(ctx context.Context, owner string, args machineToolArgs) (frozenMachineUpdate, map[string]any, error) {
	m, err := a.ownedMachine(owner, args.MachineID)
	if err != nil {
		return frozenMachineUpdate{}, nil, err
	}
	if !machineInCredentialScope(ctx, m.ID) {
		return frozenMachineUpdate{}, nil, errors.New("machine_scope_denied")
	}
	if !m.Online {
		return frozenMachineUpdate{}, nil, errors.New("machine_offline")
	}
	target := a.manualTargetFor(m.ID)
	if m.UpgradePendingTarget == "" || target == "" {
		return frozenMachineUpdate{}, nil, errors.New("no_update_pending")
	}
	snapshot, ok := a.registry.Get(m.ID)
	if !ok || !snapshot.Online {
		return frozenMachineUpdate{}, nil, errors.New("machine_offline")
	}
	releaseJobs := machineUpdateReleaseJobs(snapshot.UpgradeBlockers)
	pendingStarts := a.upgradeScheduler.pendingStarts(m.ID)
	running := append([]string{}, a.sessions.RunningByMachine(m.ID)...)
	sort.Strings(running)
	resumable := 0
	mode := args.Mode
	if mode == "now" || mode == "when_idle" {
		if !snapshot.UpgradeBlockersKnown || m.UpdateUnavailable == "activity_unknown" {
			return frozenMachineUpdate{}, nil, errors.New("request_unavailable")
		}
	}
	if mode == "skip" {
		window := a.upgradeScheduler.activeUpdateWindow(m.ID)
		if m.UpdateWindowUntil == nil || window.id == "" || window.target != target || !a.sessions.now().Before(window.until) {
			return frozenMachineUpdate{}, nil, errors.New("preview_stale")
		}
		preview := map[string]any{
			"mode": mode, "state": m.UpdateState, "windowUntil": window.until,
			"machine":  map[string]any{"id": m.ID, "name": machineName(m), "currentVersion": m.DaemonVersion, "targetVersion": target},
			"sessions": []any{}, "effect": "Release waiting messages without installing now. The computer will look for another quiet moment later.",
		}
		frozen := frozenMachineUpdate{MachineID: m.ID, Mode: mode, Target: target, WindowID: window.id}
		return frozen, preview, nil
	}
	rows := make([]map[string]any, 0, len(running))
	for _, id := range running {
		session, ok := a.sessions.Get(id)
		if !ok {
			return frozenMachineUpdate{}, nil, errors.New("request_unavailable")
		}
		reason, working, known := a.sessionUpdateActivity(session, snapshot.UpgradeBlockers, a.sessions.now())
		if !known {
			return frozenMachineUpdate{}, nil, errors.New("request_unavailable")
		}
		row := map[string]any{"sessionId": id, "title": a.sessionDisplayTitle(session), "agent": session.Agent, "activity": "idle"}
		if reason != "" {
			row["workingReason"] = reason
		}
		if working {
			row["activity"] = "working"
		}
		after, why := a.afterUpdateOf(session)
		row["afterUpdate"] = after
		if after == "auto_resume" {
			resumable++
		} else {
			row["notResumedReason"] = why
		}
		rows = append(rows, row)
	}
	remoteCommands := a.restartRemoteCommands(m.ID)
	if remoteCommands == nil {
		remoteCommands = []wire.ActiveRemoteCommand{}
	}
	preview := map[string]any{
		"mode":                 mode,
		"held":                 !a.releaseHooks().RolloutOpen(),
		"state":                m.UpdateState,
		"waitingSince":         m.UpdateWaitingSince,
		"sessions":             rows,
		"activeRemoteCommands": remoteCommands,
		"releaseJobs":          releaseJobs,
		"pendingStarts":        pendingStarts,
		"machine":              map[string]any{"id": m.ID, "name": machineName(m), "currentVersion": m.DaemonVersion, "targetVersion": m.UpgradePendingTarget},
		"runningSessions":      len(running),
		// 会自动恢复的对话与不会恢复的终端 / 其它会话分开说清。
		"resumedAfterUpdate":    resumable,
		"notResumedAfterUpdate": len(running) - resumable,
		"effect":                machineUpdateEffect,
		"note":                  "Automatic updates may start earlier on their own.",
	}
	if m.UpdateWindowUntil != nil {
		preview["windowUntil"] = m.UpdateWindowUntil
	}
	if !a.releaseHooks().RolloutOpen() {
		preview["note"] = "Automatic updates are paused; without this the computer stays on its current version."
	}
	if mode == "now" && len(releaseJobs) > 0 {
		preview["effect"] = "Installs after the release job finishes. Conversations continue until installation begins."
	}
	if hello, ok := a.upgradeScheduler.candidate(m.ID); ok && mode == "now" && containsStr(hello.FailedVersions, target) {
		// Only a confirmed install-now retries a version that failed here; automatic and idle-time installs don't.
		preview["failedHere"] = true
		preview["failedHereNote"] = "This version did not install on this computer last time."
	}
	if mode == "when_idle" {
		preview["effect"] = "Wait until work is idle. Open conversations will disconnect when installation begins; eligible conversations will be resumed."
		if !m.UpdateHeld {
			preview["effect"] = preview["effect"].(string) + " Automatic updates may still start earlier on their own."
		}
	} else if mode == "cancel" {
		preview["effect"] = "Cancels the scheduled update; no conversation is touched."
		if !m.UpdateHeld {
			preview["effect"] = "Cancels the idle-time schedule. Automatic updates still run and may start right away, interrupting working conversations and resuming those that can continue."
		}
	}
	if c, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential); ok {
		if sid := callerSessionOf(c); sid != "" && stringIn(running, sid) {
			preview["yourConversationInterrupted"] = true
			preview["callerNote"] = "The conversation you are in runs on this computer; it is interrupted too (and resumed afterwards if it supports continuing)."
		}
	}
	var scheduledRunID string
	if mode == "cancel" {
		a.upgradeWaiting.mu.Lock()
		scheduledRunID = a.upgradeWaiting.rows[m.ID].ScheduleRunID
		a.upgradeWaiting.mu.Unlock()
		if scheduledRunID == "" {
			// 系统自己开始的升级关停：已经开始就取消不了（U5）。
			if a.hasOpenUpgradeShutdown(m.ID) || a.upgradeScheduler.isDraining(m.ID) {
				return frozenMachineUpdate{}, nil, errors.New("update_in_progress")
			}
			return frozenMachineUpdate{}, nil, errors.New("nothing_scheduled")
		}
	}
	connectedAt := snapshot.ConnectedAt.UnixMilli()
	frozen := frozenMachineUpdate{
		MachineID: m.ID, Target: target, Sessions: running, PendingStarts: &pendingStarts,
		Mode: mode, ConnectedAt: &connectedAt, ReleaseJobs: releaseJobs, ScheduleRunID: scheduledRunID,
	}
	return frozen, preview, nil
}

func (a *App) executeMachineUpdateApproval(ctx context.Context, d AgentDecision, ap actionApproval) actionApprovalOutcome {
	frozen, err := decodeFrozenApproval[frozenMachineUpdate](ap)
	if err != nil {
		return approvalFailure(err)
	}
	res, err := a.execMachineUpdatePlan(ctx, d.Owner, ap.Payload.Initiator.ID, digest.SHA256Hex("approval:"+d.ID), frozen)
	if err != nil {
		return approvalFailure(err)
	}
	view := decodeJournalResult(res)
	status, _ := view["status"].(string)
	receipt := map[string]string{}
	if id, _ := view["runId"].(string); id != "" {
		receipt["runId"] = id
	}
	switch status {
	case "scheduled", "update_started":
		return actionApprovalOutcome{Status: "started", Receipt: receipt}
	case "schedule_cancelled", "window_skipped":
		return actionApprovalOutcome{Status: "applied", Receipt: receipt}
	case "preview_stale", "no_update_pending":
		return actionApprovalOutcome{Status: "failed", Code: "preview_stale", Cause: status}
	case "backoff", "update_in_progress":
		return actionApprovalOutcome{Status: "failed", Code: status}
	}
	return approvalFailure(errors.New("request_unavailable"))
}

func (a *App) reconcileMachineUpdateApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	if !a.hasMachineUpdatePersistence() {
		return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
	}
	run, found, err := a.loadMachineUpdateRunByToken(ctx, d.Owner, digest.SHA256Hex("approval:"+d.ID))
	if err != nil {
		return actionApprovalOutcome{}, false
	}
	if found {
		return actionApprovalOutcome{Status: "started", Receipt: map[string]string{"runId": run.RunID}}, true
	}
	return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
}

func machineName(m Machine) string {
	if m.DisplayName != "" {
		return m.DisplayName
	}
	if m.Hostname != "" {
		return m.Hostname
	}
	return m.ID
}

// ── 机器设置 ──

// machineSettings 是网页「机器设置」里可改的那几项的规整形态：对比「现在」与「想改成」用。
type machineSettings struct {
	DisplayName   string   `json:"displayName"`
	AllowedAgents []string `json:"allowedAgents"`
	ShellAllowed  bool     `json:"shellAllowed"`
	Workspaces    []string `json:"workspaces"`
	DefaultAgent  string   `json:"defaultAgent"`
	// DefaultWorkspace 是用户为这台电脑指定的默认工作目录；空 = 沿用电脑自己的目录。
	DefaultWorkspace string            `json:"defaultWorkspace"`
	AgentOrder       []string          `json:"agentOrder"`
	AgentPermissions map[string]string `json:"agentPermissions"`
}

func supportedAgentNames() []string {
	out := make([]string, 0, len(wire.SupportedVendors))
	for _, s := range wire.SupportedVendors {
		out = append(out, s.Name)
	}
	return out
}

func sortedCopy(in []string) []string {
	out := append([]string{}, in...)
	sort.Strings(out)
	return out
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// buildMachineSettings 把各项规整成设置。allowed 必须是已经分清「不限」与「没有任何智能体」之后的结果：
// 原始列表为空表示不限，剔除终端设置项和空集哨兵后为空表示空集。
func buildMachineSettings(displayName string, allowed []string, shell bool, workspaces []string, defaultAgent, defaultWorkspace string, order []string, perms map[string]string) machineSettings {
	p := map[string]string{}
	for k, v := range perms {
		p[k] = v
	}
	return machineSettings{
		DisplayName: displayName, AllowedAgents: sortedCopy(allowed), ShellAllowed: shell,
		Workspaces: nonNilStrings(append([]string{}, workspaces...)), DefaultAgent: defaultAgent, DefaultWorkspace: strings.TrimSpace(defaultWorkspace),
		AgentOrder: nonNilStrings(append([]string{}, order...)), AgentPermissions: p,
	}
}

// resolveAllowedAgents 由原始接入范围的允许集得到智能体允许集：原始为空 = 不限（全部支持的智能体）；
// 非空但剔除终端设置项和空集哨兵后为空 = 一个智能体都不允许。
func resolveAllowedAgents(rawAgents []string) []string {
	if len(rawAgents) == 0 {
		return supportedAgentNames()
	}
	return agentsOnly(rawAgents)
}

// currentMachineSettings 把快照里的机器规整成设置。快照里的允许集已经剔除终端设置项，分不清「不限」与「空集」，
// 只在拿不到原始接入范围时兜底；写类路径一律用 scopeSettings（原始接入范围）。
func currentMachineSettings(m Machine) machineSettings {
	return buildMachineSettings(m.DisplayName, resolveAllowedAgents(m.AllowedAgents), m.ShellAllowed, m.Workspaces, m.DefaultAgent, m.DefaultWorkspace, m.AgentOrder, m.AgentPermissions)
}

// machineSettingsNow 取一台机器此刻的设置：以原始接入范围为准；查不到记录（无主的引导机）才用快照。
func (a *App) machineSettingsNow(m Machine) (machineSettings, error) {
	scope, ok, err := lookupMachineScope(a.authn, m.ID)
	if err != nil {
		return machineSettings{}, errors.New("request_unavailable")
	}
	if !ok {
		return currentMachineSettings(m), nil
	}
	return scopeSettings(scope, m.DisplayName), nil
}

func machineSettingsView(m Machine, cur machineSettings) map[string]any {
	installed := map[string]bool{}
	supported := map[string]SupportedAgentView{}
	for _, s := range m.SupportedAgents {
		installed[s.Name] = s.Installed
		supported[s.Name] = s
	}
	allowed := map[string]bool{}
	for _, n := range cur.AllowedAgents {
		allowed[n] = true
	}
	agents := []map[string]any{}
	for _, s := range wire.SupportedVendors {
		row := map[string]any{"name": s.Name, "display": s.Display, "installed": installed[s.Name], "allowed": allowed[s.Name]}
		if sv := supported[s.Name]; sv.Sandbox != nil {
			row["sandbox"] = sv.Sandbox
		}
		// 云鸢替用户安装的那一家：给出能不能请求安装与安装进度，智能体据此决定下一步、并在请求之后读回结果。
		if sv, ok := supported[s.Name]; ok && sv.SelfInstall {
			row["selfInstall"] = true
			if sv.InstallDownload != nil {
				row["download"] = sv.InstallDownload
			}
			if sv.Install != "" {
				row["install"] = sv.Install
			}
			if sv.InstallReason != "" {
				row["installReason"] = sv.InstallReason
			}
			if sv.InstallState != "" {
				row["installState"] = sv.InstallState
				row["installReason"] = sv.InstallReason
				row["installPlatform"] = sv.InstallPlatform
				row["installProgress"] = sv.InstallProgress
				row["installPlan"] = sv.InstallPlan
				row["installNeedBytes"] = sv.InstallNeedBytes
				row["installRetryAt"] = sv.InstallRetryAt
			}
		}
		// 已装好但暂时不能用的原因（比如还没配密钥）：智能体据此告诉用户下一步，而不是只看到「已安装」。
		if sv, ok := supported[s.Name]; ok && sv.Status != "" {
			row["status"] = sv.Status
		}
		if sv, ok := supported[s.Name]; ok && sv.KeyResult != nil {
			row["keyResult"] = sv.KeyResult
			row["keySupport"] = sv.KeySupport
		}
		agents = append(agents, row)
	}
	gate := "unknown"
	if m.ShellEnabled != nil {
		gate = map[bool]string{true: "on", false: "off"}[*m.ShellEnabled]
	}
	out := map[string]any{
		"machineId": m.ID, "name": machineName(m), "displayName": cur.DisplayName, "purposes": m.Purposes, "dispatchable": m.Dispatchable, "online": m.Online, "os": m.OS,
		"agents": agents, "allowedAgents": cur.AllowedAgents, "shellAllowed": cur.ShellAllowed, "shellOnComputer": gate, "shellOffReason": m.ShellOffReason,
		"workspaces": cur.Workspaces, "defaultAgent": cur.DefaultAgent, "defaultWorkspace": cur.DefaultWorkspace,
		"effectiveWorkspace": m.Workspace, "workspaceSource": m.WorkspaceSource, "defaultWorkspaceStale": m.DefaultWorkspaceStale,
		"agentOrder": cur.AgentOrder, "agentPermissions": cur.AgentPermissions,
	}
	if m.DaemonVersion != "" {
		out["version"] = m.DaemonVersion
	}
	admin := map[string]any{"available": false, "reason": "admin_run_unsupported", "templates": []wire.AdminTemplateInfo{}}
	if m.AdminRun != nil {
		admin["templates"] = m.AdminRun.Templates
		if unavailable := adminMachineError(m); unavailable != nil {
			admin["reason"] = orDefault(unavailable.reason, unavailable.code)
		} else {
			admin["available"] = true
			delete(admin, "reason")
		}
	}
	if m.AdminRunActive != nil {
		admin["active"] = m.AdminRunActive
	}
	out["adminRun"] = admin
	return out
}

// settingsChange 是预览里的一项改动。
type settingsChange struct {
	Field string `json:"field"`
	From  any    `json:"from"`
	To    any    `json:"to"`
	// Broader 为真表示这一项让这台电脑能做的事变多了。
	Broader bool   `json:"broader"`
	Effect  string `json:"effect"`
}

func proposeMachineSettingsFrom(m Machine, cur machineSettings, args machineToolArgs) (machineSettings, []settingsChange, map[string]any, error) {
	next := cur
	body := map[string]any{}
	var changes []settingsChange

	if args.DisplayName != nil {
		name := strings.TrimSpace(*args.DisplayName)
		if len([]rune(name)) > 191 {
			return cur, nil, nil, errors.New("invalid_arguments")
		}
		next.DisplayName = name
	}
	if args.AllowedAgents != nil {
		if len(*args.AllowedAgents) == 0 {
			// 空列表在服务端表示「不限」；工具要求明确列出可驱动的智能体。
			return cur, nil, nil, errors.New("invalid_arguments")
		}
		seen := map[string]bool{}
		list := []string{}
		for _, raw := range *args.AllowedAgents {
			spec, ok := wire.VendorSpecByName(raw)
			if !ok {
				return cur, nil, nil, errors.New("invalid_arguments")
			}
			if !seen[spec.Name] {
				seen[spec.Name] = true
				list = append(list, spec.Name)
			}
		}
		next.AllowedAgents = sortedCopy(list)
	}
	if args.ShellAllowed != nil {
		next.ShellAllowed = *args.ShellAllowed
	}
	if args.Workspaces != nil {
		list := []string{}
		seen := map[string]bool{}
		for _, w := range *args.Workspaces {
			w = strings.TrimSpace(w)
			if w == "" || len(w) > 512 {
				return cur, nil, nil, errors.New("invalid_arguments")
			}
			if !seen[w] {
				seen[w] = true
				list = append(list, w)
			}
		}
		if len(list) > 50 {
			return cur, nil, nil, errors.New("invalid_arguments")
		}
		next.Workspaces = list
	}
	if args.AgentOrder != nil {
		order, err := sanitizeAgentOrder(*args.AgentOrder)
		if err != nil {
			return cur, nil, nil, errors.New("invalid_arguments")
		}
		next.AgentOrder = nonNilStrings(order)
	}
	if args.AgentPermissions != nil {
		perms, err := sanitizeAgentPermissions(*args.AgentPermissions, m.ReportedAgents)
		if err != nil {
			return cur, nil, nil, errors.New("invalid_arguments")
		}
		next.AgentPermissions = map[string]string{}
		for k, v := range perms {
			next.AgentPermissions[k] = v
		}
	}
	if args.DefaultAgent != nil {
		next.DefaultAgent = strings.TrimSpace(*args.DefaultAgent)
	}
	// 默认智能体只能从「允许且已装」里选（与网页一致）；允许集收窄后原来的默认不再合格也要明确改掉。
	if next.DefaultAgent != "" {
		okDefault := false
		for _, s := range m.SupportedAgents {
			if s.Name == next.DefaultAgent && s.Installed && stringIn(next.AllowedAgents, s.Name) {
				okDefault = true
			}
		}
		if !okDefault {
			return cur, nil, nil, errors.New("default_agent_unavailable")
		}
	}

	if args.DefaultWorkspace != nil {
		dir := strings.TrimSpace(*args.DefaultWorkspace)
		if len(dir) > 512 {
			return cur, nil, nil, errors.New("invalid_arguments")
		}
		next.DefaultWorkspace = dir
	}
	// 默认目录必须落在可访问的目录内（可访问目录为空 = 不限）；与网页同口径。目录收窄后容不下它的由 resolveDefaultWorkspace 回落。
	if next.DefaultWorkspace != "" && next.DefaultWorkspace != cur.DefaultWorkspace {
		if !validDefaultWorkspace(next.DefaultWorkspace, next.Workspaces) {
			return cur, nil, nil, hintedError{code: "default_workspace_outside_allowed",
				hint: "默认工作目录必须是绝对路径，并且落在这台电脑「可访问的目录」之内。请换一个目录，或先让用户调整可访问的目录。"}
		}
	}

	if next.DisplayName != cur.DisplayName {
		body["displayName"] = next.DisplayName
		changes = append(changes, settingsChange{Field: "displayName", From: cur.DisplayName, To: next.DisplayName, Effect: "Only the name shown in the console changes."})
	}
	if !reflect.DeepEqual(next.AllowedAgents, cur.AllowedAgents) || next.ShellAllowed != cur.ShellAllowed {
		agents := append([]string{}, next.AllowedAgents...)
		if next.ShellAllowed {
			agents = append(agents, wire.ScopeAgentShell)
		}
		if len(agents) == 0 {
			// Removing the sole terminal grant must preserve the empty agent set.
			agents = []string{scopeNoneSentinel}
		}
		body["agents"] = agents
	}
	if !reflect.DeepEqual(next.AllowedAgents, cur.AllowedAgents) {
		added := diffStrings(next.AllowedAgents, cur.AllowedAgents)
		eff := "Fewer agents can be driven on this computer."
		if len(added) > 0 {
			eff = "These agents can be driven on this computer from now on: " + strings.Join(added, ", ") + "."
		}
		changes = append(changes, settingsChange{Field: "allowedAgents", From: cur.AllowedAgents, To: next.AllowedAgents, Broader: len(added) > 0, Effect: eff})
	}
	if next.ShellAllowed != cur.ShellAllowed {
		eff := "Agents can no longer use this computer's terminal. Your own terminal is not affected."
		if next.ShellAllowed {
			eff = "Agents may run commands through this computer's terminal; each command still follows your authorization rules."
		}
		changes = append(changes, settingsChange{Field: "shellAllowed", From: cur.ShellAllowed, To: next.ShellAllowed, Broader: next.ShellAllowed, Effect: eff})
	}
	if !reflect.DeepEqual(next.Workspaces, cur.Workspaces) {
		body["workspaces"] = next.Workspaces
		// 从「限定几个目录」放宽到不限、或在限定里加了新目录，都算更宽；从不限收窄到几个目录不算。
		// 新增的目录如果本来就在原来允许的目录里面（子目录），不算更宽；其余新增都算。
		added := diffStrings(next.Workspaces, cur.Workspaces)
		wider := []string{}
		curScope := MachineScope{Workspaces: cur.Workspaces}
		for _, w := range added {
			if !curScope.AllowsWorkspace(w) {
				wider = append(wider, w)
			}
		}
		broader := len(cur.Workspaces) > 0 && (len(next.Workspaces) == 0 || len(wider) > 0)
		eff := "Sessions can only start inside these folders."
		if len(next.Workspaces) == 0 {
			eff = "Sessions can start in any folder on this computer."
		} else if broader {
			eff = "More folders are allowed: " + strings.Join(wider, ", ") + "."
		}
		changes = append(changes, settingsChange{Field: "workspaces", From: cur.Workspaces, To: next.Workspaces, Broader: broader, Effect: eff})
	}
	if next.DefaultAgent != cur.DefaultAgent {
		body["defaultAgent"] = next.DefaultAgent
		changes = append(changes, settingsChange{Field: "defaultAgent", From: cur.DefaultAgent, To: next.DefaultAgent, Effect: "Used when a task or session does not say which agent to use on this computer."})
	}
	if next.DefaultWorkspace != cur.DefaultWorkspace {
		body["defaultWorkspace"] = next.DefaultWorkspace
		changes = append(changes, settingsChange{Field: "defaultWorkspace", From: cur.DefaultWorkspace, To: next.DefaultWorkspace, Effect: "Used when a task or session does not say which folder to work in on this computer. Empty means the folder the computer itself reports."})
	}
	if !reflect.DeepEqual(next.AgentOrder, cur.AgentOrder) {
		body["agentOrder"] = next.AgentOrder
		changes = append(changes, settingsChange{Field: "agentOrder", From: cur.AgentOrder, To: next.AgentOrder, Effect: "Only the order agents are listed in changes."})
	}
	if !reflect.DeepEqual(next.AgentPermissions, cur.AgentPermissions) {
		body["agentPermissions"] = next.AgentPermissions
		changes = append(changes, settingsChange{Field: "agentPermissions", From: cur.AgentPermissions, To: next.AgentPermissions, Broader: permissionsBroader(cur.AgentPermissions, next.AgentPermissions),
			Effect: "Sessions started on this computer use these permission modes by default. Check what each mode lets the agent do without asking before agreeing."})
	}
	return next, changes, body, nil
}

func stringIn(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// diffStrings 返回 a 里有、b 里没有的项。
func diffStrings(a, b []string) []string {
	out := []string{}
	for _, x := range a {
		if !stringIn(b, x) {
			out = append(out, x)
		}
	}
	return out
}

// permissionsBroader 保守判定权限档的改动是否让这台电脑能做的事变多：任何一个智能体的档位有变化，
// 只有新值是 attended（每步都问人）才算收紧，其余一律算放宽——各家档位的宽严没有统一排序，
// 从 plan / readOnly 这类受限档改回默认、删掉某个智能体的定制、传 {} 清空，也都是放宽。
func permissionsBroader(cur, next map[string]string) bool {
	seen := map[string]bool{}
	for k, v := range next {
		seen[k] = true
		if cur[k] != v && v != "attended" {
			return true
		}
	}
	for k, v := range cur {
		if !seen[k] && v != "" {
			return true // 这个智能体的定制被去掉，回到原生默认
		}
	}
	return false
}

// 放宽类改动本轮不在智能体这边做：不发确认票、不执行，请用户自己在网页「设备」页改。
const needsUserConfirmationInWeb = "needs_user_confirmation_in_web"

// settingFieldLabels 是设置项在界面上的叫法：拒绝提示要原样转告用户，不能带字段原名（shellAllowed……）。
var settingFieldLabels = map[string]string{
	"displayName": "名称", "allowedAgents": "可用的智能体", "shellAllowed": agenttext.T(agenttext.ZH, "relay.shell.settings_label", nil),
	"workspaces": "可访问的目录", "defaultAgent": "默认智能体", "defaultWorkspace": "默认目录",
	"agentOrder": "智能体顺序", "agentPermissions": "智能体的默认权限",
}

func broaderRefusal(machineID string, changes []settingsChange) error {
	fields := []string{}
	for _, c := range changes {
		if c.Broader {
			label := settingFieldLabels[c.Field]
			if label == "" {
				label = "其他设置"
			}
			fields = append(fields, label)
		}
	}
	link := "/devices?machine=" + url.QueryEscape(machineID)
	return hintedError{code: needsUserConfirmationInWeb,
		hint: "这项设置会放宽权限，请你在云鸢「设备」页亲自修改：" + link + "（涉及：" + strings.Join(fields, "、") + "）。请把这句话和链接转告用户；不要重试，也不要换别的工具绕开。"}
}

const approvalMachineSettings = "machine_settings"

type frozenMachineSettings struct {
	MachineID string          `json:"machineId"`
	Body      json.RawMessage `json:"body"`
	Expect    machineSettings `json:"expect"`
	Desired   machineSettings `json:"desired"`
}

func (a *App) workbenchUpdateMachineSettings(ctx context.Context, owner string, raw json.RawMessage) (any, error) {
	caller, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential)
	if !ok {
		caller = agentCredential{Owner: owner, ID: "user:" + owner}
	}
	input, err := a.consentToolInput(ctx, caller, wbUpdateMachineSettings, raw)
	if err != nil {
		return nil, err
	}
	id, replay, err := a.lookupConsent(ctx, caller, approvalMachineSettings, input)
	if err != nil || replay != nil {
		return replay, err
	}
	var args machineToolArgs
	if jsonx.DecodeStrict(input.Raw, &args) != nil {
		return nil, errInvalidArguments
	}
	m, err := a.ownedMachine(owner, args.MachineID)
	if err != nil {
		return nil, err
	}
	if !machineInCredentialScope(ctx, m.ID) {
		return nil, errors.New("machine_scope_denied")
	}
	cur, err := a.machineSettingsNow(m)
	if err != nil {
		return nil, err
	}
	desired, changes, body, err := proposeMachineSettingsFrom(m, cur, args)
	if err != nil {
		return nil, err
	}
	if len(changes) == 0 {
		return map[string]any{"status": "no_changes", "machineId": m.ID}, nil
	}
	for _, c := range changes {
		if c.Broader {
			return nil, broaderRefusal(m.ID, changes)
		}
	}
	frozen := frozenMachineSettings{MachineID: m.ID, Expect: cur, Desired: desired}
	frozen.Body, _ = json.Marshal(body)
	preview := map[string]any{
		"machine": map[string]any{"id": m.ID, "name": machineName(m)},
		"changes": changes,
		"effect":  "Takes effect right away; the computer does not need to reconnect.",
	}
	ap := actionApproval{Kind: approvalMachineSettings, Payload: actionApprovalPayload{
		Kind: approvalMachineSettings, Subject: machineName(m), MachineIDs: []string{m.ID},
	}}
	return a.createConsent(ctx, caller, id, input, ap, frozen, preview, approvalAsk(approvalMachineSettings, "", agenttext.P{"machine": machineName(m)}), "")
}

func (a *App) executeMachineSettingsApproval(ctx context.Context, d AgentDecision, ap actionApproval) actionApprovalOutcome {
	frozen, err := decodeFrozenApproval[frozenMachineSettings](ap)
	if err != nil {
		return approvalFailure(err)
	}
	var req machineSettingsReq
	if json.Unmarshal(frozen.Body, &req) != nil {
		return approvalFailure(errors.New("invalid_approval"))
	}
	res := a.applyMachineSettings(d.Owner, frozen.MachineID, req, workbenchOrigin(ctx, ap.Payload.Initiator.ID), &frozen.Expect)
	switch {
	case res.Changed:
		return approvalFailure(errors.New("settings_changed_since_preview"))
	case res.Code == 0:
		return actionApprovalOutcome{Status: "applied"}
	case res.Code == http.StatusForbidden:
		return approvalFailure(errors.New("not_owner"))
	case res.Code == http.StatusNotFound:
		return approvalFailure(errors.New("not_found"))
	case res.Code == http.StatusBadRequest:
		return approvalFailure(errInvalidArguments)
	case res.Code == http.StatusConflict:
		return actionApprovalOutcome{Status: "failed", Code: "preview_stale", Cause: "not_saved"}
	}
	return approvalFailure(errors.New("request_unavailable"))
}

func (a *App) reconcileMachineSettingsApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	frozen, err := decodeFrozenApproval[frozenMachineSettings](ap)
	if err != nil {
		return approvalFailure(err), true
	}
	m, err := a.ownedMachine(d.Owner, frozen.MachineID)
	if err != nil {
		return approvalFailure(err), true
	}
	current, err := a.machineSettingsNow(m)
	if err != nil {
		return actionApprovalOutcome{}, false
	}
	if reflect.DeepEqual(current, frozen.Desired) {
		return actionApprovalOutcome{Status: "applied"}, true
	}
	return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
}
