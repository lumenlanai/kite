package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// agent_action_create.go —— 智能体经 MCP 新建行动（AI Native 硬门）。
//
// 与网页「新建行动」同一套规则：陪同走 startCompanionTask，
// 深度校验、机器可见性、并发与账号额度都在同一处。区别只在：智能体不能直接起——先预览（把占用的名额、
// 生效的智能体与深度说清楚），用户同意后凭确认票执行，确认幂等（同一张票再调回同一个结果）。

// companionStartSpec 是 start_companion 预览下来、确认时原样执行的那次新建。
type companionStartSpec struct {
	InitialAttachments *[]wire.DeliverAttachment `json:"initialAttachments,omitempty"`
	InitialDeliveryID  string                    `json:"initialDeliveryId,omitempty"`
	Goal               string                    `json:"goal"`
	MachineID          string                    `json:"machineId"`
	Workspace          string                    `json:"workspace"`
	Agent              string                    `json:"agent"`
	Effort             string                    `json:"effort,omitempty"`
	Model              string                    `json:"model,omitempty"`
	// Tier 是点名的派活分档（牵线 H-2）；预览时按它补全 agent / model / effort，确认执行的是补全后的取值。
	Tier string `json:"tier,omitempty"`
	// MemberGrant 是预览里一并列给用户的「这条行动里派任务对话不用逐个问我」授权（牵线 H-3）；用户同意那一次确认就同时签下。
	MemberGrant *actionGrantSpec `json:"memberGrant,omitempty"`
}

// agentActionCreateTool 分发这一组工具。c 是调用身份：远程凭据，或「会话里的智能体」（localSessionAgent）。
func (a *App) agentActionCreateTool(ctx context.Context, c agentCredential, name string, raw json.RawMessage) (any, error) {
	switch name {
	case sessiontools.ListActionOptions:
		return a.agentListActionOptions(ctx, c, raw)
	case sessiontools.StartCompanion:
		return a.agentStartCompanion(ctx, c, raw)
	case sessiontools.RefreshModelOptions:
		return a.agentRefreshModelOptions(ctx, c, raw)
	case sessiontools.GetDispatchPolicy:
		return a.agentGetDispatchPolicy(ctx, c, raw)
	case sessiontools.UpdateDispatchPolicy:
		return a.agentUpdateDispatchPolicy(ctx, c, raw)
	case sessiontools.GrantActionDispatch:
		return a.agentGrantActionDispatch(ctx, c, raw)
	case sessiontools.RevokeActionGrant:
		return a.agentRevokeActionGrant(ctx, c, raw)
	case sessiontools.SetActionConcurrency:
		return a.agentSetActionConcurrency(ctx, c, raw)
	case sessiontools.GetActionDefaults:
		return a.agentGetActionDefaults(ctx, c, raw)
	case sessiontools.SetActionDefaults:
		return a.agentSetActionDefaults(ctx, c, raw)
	case sessiontools.GetUIPreferences:
		return a.agentGetUIPreferences(ctx, c, raw)
	case sessiontools.SetUIPreferences:
		return a.agentSetUIPreferences(ctx, c, raw)
	}
	return nil, errors.New("unknown_tool")
}

func (a *App) agentListActionOptions(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p struct {
		MachineID string `json:"machineId"`
		// Purpose 按用途筛机器候选（用途名或 id，可多个，任一匹配）：缺省 = 只列能派活的；含 all = 全列；
		// none = 没指定用途的电脑。点名 machineId 时不筛——问的就是那一台，用途照实写在行里。
		Purpose []string `json:"purpose"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil || len(p.MachineID) > 160 || !validPurposeFilter(p.Purpose) {
		return nil, errors.New("invalid_arguments")
	}
	if p.MachineID != "" && !a.agentMachineAllowed(c, p.MachineID) {
		return nil, errors.New("machine_denied")
	}
	// 候选机器的用途：一次取全，两张表共用。
	type purposeRow struct {
		agents       []AgentInfo
		purposes     []MachinePurpose
		dispatchable bool
	}
	rows := map[string]purposeRow{}
	for _, m := range a.buildFleetSnapshotFor(c.Owner).Machines {
		rows[m.ID] = purposeRow{agents: m.Agents, purposes: m.Purposes, dispatchable: m.Dispatchable}
	}
	listed := func(machineID string) bool {
		if !a.agentMachineAllowed(c, machineID) {
			return false
		}
		if p.MachineID != "" {
			return machineID == p.MachineID
		}
		row := rows[machineID]
		return purposeFilter(p.Purpose).matches(row.purposes, row.dispatchable)
	}
	options := []effortOptionView{}
	for _, item := range a.effortOptionsFor(ctx, c.Owner) {
		if listed(item.MachineID) {
			item.Purposes, item.Dispatchable = rows[item.MachineID].purposes, purposeBoolPtr(rows[item.MachineID].dispatchable)
			options = append(options, item)
		}
	}
	models := []modelOptionView{}
	for _, item := range a.modelOptionsFor(ctx, c.Owner) {
		if listed(item.MachineID) {
			item.Purposes, item.Dispatchable = rows[item.MachineID].purposes, purposeBoolPtr(rows[item.MachineID].dispatchable)
			models = append(models, item)
		}
	}
	agents := make(map[string][]AgentInfo)
	for machineID, row := range rows {
		if listed(machineID) {
			agents[machineID] = row.agents
		}
	}
	out := map[string]any{
		"capabilities": actionCapabilities(), "effortOptions": options, "modelOptions": models, "agents": agents,
	}
	// 派活分档：只带摘要（哪一类活用哪家哪个模型、默认档位），可用性要看各机器请读 get_dispatch_policy。
	if rec, err := a.readDispatchPolicy(ctx, c.Owner); err == nil {
		tiers := shownDispatchTiers(rec.Policy.Tiers, func(t dispatchTier) modelFields {
			return a.modelFieldsOf(ctx, c.Owner, "", t.Agent, t.Model, t.ModelLabel, t.Provider)
		})
		out["dispatchPolicy"] = map[string]any{"revision": rec.Revision, "defaultTier": rec.Policy.DefaultTier, "tiers": tiers}
	}
	return out, nil
}

// agentSlotQuote 是「再起一个会话要占多少、还剩多少」的报价（与 start_session 同一口径）。
func (a *App) agentSlotQuote(ctx context.Context, owner string) (map[string]any, error) {
	limit, _, denied := a.gateProvider().Concurrency(ctx, owner, ext.GateDispatchPreview)
	if denied != nil {
		return nil, errors.New(denied.Code)
	}
	running, err := a.runningSessionCountForActorChecked(owner)
	if err != nil {
		return nil, errors.New("quota_unavailable")
	}
	remaining, unlimited := concurrentSlots(limit, running)
	out := map[string]any{"concurrentSlotsRequired": 1, "concurrentSlotsRemaining": remaining}
	if unlimited {
		out["concurrentSlotsUnlimited"] = true
	}
	return out, nil
}

// validateCompanionSpec 是网页 POST /v1/tasks 的同一组检查（预览与确认各过一次：确认时机器与清单可能已经变了）。
func (a *App) validateCompanionSpec(ctx context.Context, c agentCredential, spec companionStartSpec) error {
	if !attachmentsOK(companionAttachments(spec)) || len([]rune(spec.InitialDeliveryID)) > 160 || strings.ContainsAny(spec.InitialDeliveryID, "\x00\r\n") {
		return errors.New("invalid_arguments")
	}
	if strings.TrimSpace(spec.Goal) == "" || len(spec.Goal) > 16000 || strings.ContainsAny(spec.Goal, "\x00\x1b") ||
		spec.MachineID == "" || strings.TrimSpace(spec.Workspace) == "" || spec.Agent == "" || len(spec.Effort) > 40 || len(spec.Model) > wire.ModelValueMaxLen {
		return errors.New("invalid_arguments")
	}
	if !a.agentMachineAllowed(c, spec.MachineID) {
		return errors.New("machine_denied")
	}
	if code, msg := a.machinePurposeGate(spec.MachineID); code != "" {
		return hintedError{code: code, hint: msg}
	}
	if m, ok := a.registry.Get(spec.MachineID); !ok || !machineHasInstalledAgent(m, spec.Agent) {
		return errors.New("agent_unavailable")
	}
	if err := a.requireAgentReadiness(ctx, spec.MachineID, spec.Agent); err != nil {
		return err
	}
	if err := a.checkSessionEffort(ctx, spec.MachineID, spec.Agent, spec.Model, spec.Effort); err != nil {
		return err
	}
	if code := a.checkSessionModel(ctx, spec.MachineID, spec.Agent, spec.Model); code != "" {
		return modelRejection(code)
	}
	return nil
}

const approvalCompanionStart = "companion_start"

type frozenCompanionStart struct {
	Spec      companionStartSpec `json:"spec"`
	Effective dispatchEffective  `json:"effective"`
	Defaults  actionDefaults     `json:"defaults"`
}

func (a *App) agentStartCompanion(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	input, err := a.consentToolInput(ctx, c, sessiontools.StartCompanion, raw)
	if err != nil {
		return nil, err
	}
	id, replay, err := a.lookupConsent(ctx, c, approvalCompanionStart, input)
	if err != nil || replay != nil {
		return replay, err
	}
	var spec companionStartSpec
	if jsonx.DecodeStrict(input.Raw, &spec) != nil {
		return nil, errInvalidArguments
	}
	if a.tasks == nil {
		return nil, errors.New("request_unavailable")
	}
	spec.Effort = strings.TrimSpace(spec.Effort)
	spec.Model = strings.TrimSpace(spec.Model)
	// 派活分档：先看机器能不能用（machine_denied 在补全之前），再按「显式 > 点名的分档 > 账号默认档位 > 智能体默认」补全；
	// 补全后的取值写进预览，确认时原样执行。
	if spec.MachineID == "" {
		return nil, errors.New("invalid_arguments")
	}
	if !a.agentMachineAllowed(c, spec.MachineID) {
		return nil, errors.New("machine_denied")
	}
	eff, err := a.resolveDispatch(ctx, c.Owner, spec.MachineID, dispatchRequest{Tier: spec.Tier, Agent: spec.Agent, Model: spec.Model, Effort: spec.Effort, Scene: "unattended"})
	if err != nil {
		return nil, err
	}
	spec.Agent, spec.Model, spec.Effort, spec.Tier = eff.Agent, eff.Model, eff.Effort, ""
	if err := a.validateCompanionSpec(ctx, c, spec); err != nil {
		return nil, err
	}
	if spec.MemberGrant != nil {
		norm, err := a.normalizeGrantSpec(c.Owner, &c, *spec.MemberGrant)
		if err != nil {
			return nil, err
		}
		spec.MemberGrant = &norm
	}
	quote, err := a.agentSlotQuote(ctx, c.Owner)
	if err != nil {
		return nil, err
	}
	defaults, err := a.actionGrants.getDefaults(ctx, c.Owner)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	out := map[string]any{
		"machineId": spec.MachineID, "workspace": spec.Workspace, "goal": spec.Goal,
		"effective":     a.withModelFields(ctx, c.Owner, spec.MachineID, taskEffectiveView{Agent: spec.Agent, Effort: spec.Effort, Model: spec.Model, Source: eff.Source, Tier: eff.Tier}),
		"effortOptions": a.interactiveEffortOptions(ctx, spec.MachineID, spec.Agent),
		"modelOptions":  a.interactiveModelOptions(ctx, spec.MachineID, spec.Agent),
	}
	if table := a.modelEffortsOf(ctx, spec.MachineID, spec.Agent); len(table) > 0 {
		out["modelEfforts"] = table
	}
	for k, v := range quote {
		out[k] = v
	}
	if spec.MemberGrant != nil {
		out["memberGrant"] = a.grantSpecView(c.Owner, *spec.MemberGrant)
	}
	payload := actionApprovalPayload{
		Kind: approvalCompanionStart, Subject: cleanGoal(spec.Goal), MachineIDs: []string{spec.MachineID},
	}
	if spec.MemberGrant != nil {
		payload.Facts = []ext.DecisionApprovalFact{a.grantMachineFact(c.Owner, *spec.MemberGrant)}
		payload.MachineIDs = append(payload.MachineIDs, spec.MemberGrant.Machines...)
	}
	frozen := frozenCompanionStart{Spec: spec, Effective: eff, Defaults: defaults}
	ap := actionApproval{Kind: approvalCompanionStart, Payload: payload}
	return a.createConsent(ctx, c, id, input, ap, frozen, out, approvalAsk(approvalCompanionStart, "", agenttext.P{"goal": cleanGoal(spec.Goal)}), spec.Workspace)
}

func (a *App) executeCompanionStartApproval(ctx context.Context, d AgentDecision, ap actionApproval) actionApprovalOutcome {
	frozen, err := decodeFrozenApproval[frozenCompanionStart](ap)
	if err != nil {
		return approvalFailure(err)
	}
	current, err := a.actionGrants.getDefaults(ctx, d.Owner)
	if err != nil {
		return approvalFailure(errors.New("storage_unavailable"))
	}
	if current.Revision != frozen.Defaults.Revision {
		return approvalFailure(errors.New("preview_stale"))
	}
	initiator := ap.Payload.Initiator
	caller := agentCredential{ID: initiator.ID, Owner: d.Owner, ClientID: initiator.ClientID, Machines: initiator.Machines}
	spec := frozen.Spec
	if err := a.validateCompanionSpec(ctx, caller, spec); err != nil {
		return approvalFailure(err)
	}
	opts := initialStartOptions{Attachments: companionAttachments(spec), DeliveryID: spec.InitialDeliveryID, Origin: originFor(ctx, "mcp", nil)}
	opts.ModelOrigin, opts.ModelTier = dispatchOriginOf(frozen.Effective)
	taskID := companionApprovalTaskID(d.ID)
	_, sessionID, code, err := a.startCompanionTaskAs(ctx, taskID, d.Owner,
		strings.TrimSpace(spec.Goal), spec.MachineID, spec.Workspace, spec.Agent, spec.Effort, spec.Model, opts)
	if err != nil || code != "" {
		if code == "" {
			code = "start_failed"
		}
		return approvalFailure(errors.New(code))
	}
	return a.finishCompanionStartApproval(ctx, d, ap, frozen, taskID, sessionID)
}

func companionApprovalTaskID(decisionID string) string {
	return "tk_" + digest.SHA256Hex(decisionID)[:24]
}

func (a *App) finishCompanionStartApproval(ctx context.Context, d AgentDecision, ap actionApproval, frozen frozenCompanionStart, taskID, sessionID string) actionApprovalOutcome {
	initiator := ap.Payload.Initiator
	caller := agentCredential{ID: initiator.ID, Owner: d.Owner, ClientID: initiator.ClientID}
	if err := a.actionGrants.setDispatcher(ctx, taskID, d.Owner, dispatcherOf(caller)); err != nil {
		return approvalFailure(errors.New("storage_unavailable"))
	}
	task, err := a.liveOwnedTask(ctx, d.Owner, taskID)
	if err != nil {
		return approvalFailure(err)
	}
	ctx = context.WithValue(ctx, approvalDefaultsKey{}, frozen.Defaults)
	if err := a.applyActionDefaults(ctx, task, frozen.Spec.MemberGrant != nil); err != nil {
		return approvalFailure(errors.New("storage_unavailable"))
	}
	if frozen.Spec.MemberGrant != nil {
		if _, err := a.createActionGrant(ctx, task, *frozen.Spec.MemberGrant, caller.ID, grantViaCompanion, writeGrantFirst); err != nil && !errors.Is(err, errActionGrantChanged) {
			return approvalFailure(err)
		}
	}
	a.broadcastFleet()
	return actionApprovalOutcome{Status: "started", SessionID: sessionID, Receipt: map[string]string{"taskId": taskID, "sessionId": sessionID}}
}

func (a *App) reconcileCompanionStartApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	frozen, err := decodeFrozenApproval[frozenCompanionStart](ap)
	if err != nil {
		return approvalFailure(err), true
	}
	taskID := companionApprovalTaskID(d.ID)
	t, found, err := a.tasks.GetTask(ctx, taskID)
	if err != nil || !found || t.Owner != d.Owner || t.MainSessionID == "" {
		return actionApprovalOutcome{}, false
	}
	if _, running := a.sessionRowState(ctx, t.MainSessionID); !running {
		return actionApprovalOutcome{}, false
	}
	return a.finishCompanionStartApproval(ctx, d, ap, frozen, taskID, t.MainSessionID), true
}

func companionAttachments(s companionStartSpec) []wire.DeliverAttachment {
	if s.InitialAttachments == nil {
		return nil
	}
	return *s.InitialAttachments
}
