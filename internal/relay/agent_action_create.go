package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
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
	if rec, err := a.dispatchPolicies.get(ctx, c.Owner); err == nil {
		out["dispatchPolicy"] = map[string]any{"revision": rec.Revision, "defaultTier": rec.Policy.DefaultTier, "tiers": rec.Policy.Tiers}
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

func (a *App) agentStartCompanion(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p struct {
		companionStartSpec
		ConfirmationToken string `json:"confirmationToken"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil {
		return nil, errors.New("invalid_arguments")
	}
	if a.tasks == nil {
		return nil, errors.New("request_unavailable")
	}
	if p.ConfirmationToken != "" {
		if p.companionStartSpec != (companionStartSpec{}) {
			return nil, errors.New("invalid_arguments")
		}
		return a.confirmAgentPreviewOnce(ctx, c.ID, p.ConfirmationToken, sessiontools.StartCompanion, func(key string, preview agentStartPreview) (any, error) {
			if preview.Companion == nil {
				return nil, errors.New("invalid_confirmation")
			}
			spec := *preview.Companion
			if err := a.validateCompanionSpec(ctx, c, spec); err != nil {
				return nil, err
			}
			var grantSpec *actionGrantSpec
			if spec.MemberGrant != nil {
				// 确认时按这枚凭据的机器范围再核一遍，并在建行动之前判完——不让一张签不下来的票留下半成品。
				norm, err := a.normalizeGrantSpec(c.Owner, &c, *spec.MemberGrant)
				if err != nil {
					return nil, err
				}
				grantSpec = &norm
			}
			// 任务号由确认票派生：即便结果没来得及落库、同票被再次执行，建任务（INSERT IGNORE）与主对话的会话号
			// （companion:<任务号> 推出）都落在同一处，下游自然去重。
			opts := initialStartOptions{Attachments: companionAttachments(spec), DeliveryID: spec.InitialDeliveryID, Origin: originFor(ctx, "mcp", nil)}
			if preview.Resolved != nil {
				// 快照来由沿用预览时解析出的那一份（tier 不因确认变成 explicit）。
				opts.ModelOrigin, opts.ModelTier = dispatchOriginOf(*preview.Resolved)
			}
			taskID, sessionID, code, err := a.startCompanionTaskAs(ctx, "tk_"+key[:24], c.Owner, strings.TrimSpace(spec.Goal), spec.MachineID, spec.Workspace, spec.Agent, spec.Effort, spec.Model, opts)
			if err != nil && code == "" {
				code = "start_failed"
			}
			if code != "" {
				return nil, errors.New(code)
			}
			a.broadcastFleet()
			view := taskEffectiveView{Agent: spec.Agent, Effort: spec.Effort, Model: a.actualSessionModel(sessionID, spec.Model)}
			if preview.Resolved != nil {
				view.Source, view.Tier = preview.Resolved.Source, preview.Resolved.Tier
			}
			// 派发者按调用身份由 relay 记；失败也不让行动白建（确认会被重试）——重试时任务按票号去重，这里再记一次。
			if err := a.actionGrants.setDispatcher(ctx, taskID, c.Owner, dispatcherOf(c)); err != nil {
				return nil, errors.New("request_unavailable")
			}
			out := map[string]any{"status": "started", "taskId": taskID, "sessionId": sessionID, "effective": view}
			if spec.Goal != "" || len(companionAttachments(spec)) > 0 {
				out["initialDeliveryId"] = initialDeliveryID(spec.InitialDeliveryID, sessionID)
			}
			// 账号默认：预览里带了 memberGrant 就是这次的审批方式，不再按默认签。
			a.applyActionDefaultsTo(ctx, c.Owner, taskID, spec.MemberGrant != nil, out)
			if grantSpec != nil {
				t, err := a.liveOwnedTask(ctx, c.Owner, taskID)
				if err != nil {
					return nil, err
				}
				g, err := a.createActionGrant(ctx, t, *grantSpec, c.ID, grantViaCompanion, writeGrantFirst)
				if err != nil {
					return nil, err
				}
				out["grant"] = a.actionGrantViewOf(ctx, g)
			}
			a.noteActionSettingsIfDefaultsFailed(ctx, taskID, out)
			return out, nil
		})
	}
	spec := p.companionStartSpec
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
	token, err := ids.Random("")
	if err != nil {
		return nil, errors.New("preview_unavailable")
	}
	preview := agentStartPreview{Credential: c.ID, Expires: a.agentAuth.now().Add(5 * time.Minute), Tool: sessiontools.StartCompanion, Companion: &spec, Resolved: &eff}
	if err := a.storeAgentPreview(ctx, digest.SHA256Hex(token), preview); err != nil {
		return nil, errors.New("preview_unavailable")
	}
	out := map[string]any{
		"status": "confirmation_required", "confirmationToken": token, "expiresAt": preview.Expires,
		"machineId": spec.MachineID, "workspace": spec.Workspace, "goal": spec.Goal,
		"effective":     taskEffectiveView{Agent: spec.Agent, Effort: spec.Effort, Model: spec.Model, Source: eff.Source, Tier: eff.Tier},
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
	return out, nil
}

func companionAttachments(s companionStartSpec) []wire.DeliverAttachment {
	if s.InitialAttachments == nil {
		return nil
	}
	return *s.InitialAttachments
}
