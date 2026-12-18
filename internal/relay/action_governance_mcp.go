package relay

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/mcptools/argcheck"
	"github.com/lumenlanai/kite/wire"
)

type bindActionArgs struct {
	dossierTarget
	IncludeAllCriteria bool           `json:"includeAllCriteria,omitempty"`
	Include            []string       `json:"include,omitempty"`
	RobinProjectID     string         `json:"robinProjectId,omitempty"`
	Binding            *ActionBinding `json:"binding,omitempty"`
	ExpectedRevision   *uint64        `json:"expectedRevision,omitempty"`
	ConfirmationToken  string         `json:"confirmationToken,omitempty"`
}

func (a *App) bindAction(ctx context.Context, c agentCredential, tool string, raw json.RawMessage) (any, error) {
	var p bindActionArgs
	if jsonx.DecodeStrict(raw, &p) != nil {
		return nil, errInvalidArguments
	}
	apply := func(p bindActionArgs, actor dossierActor) (any, error) {
		t, err := a.resolveDossierTask(ctx, c.Owner, p.dossierTarget)
		if err != nil {
			return nil, err
		}
		g, err := governanceOf(t)
		if err != nil {
			return nil, err
		}
		before := g.Binding

		if tool == sessiontools.UnbindActionProject {
			if p.Binding != nil {
				return nil, dossierArgError(tool, argcheck.Problem{Path: "binding", Issue: "unexpected", Expected: "omit it; unbind takes robinProjectId"})
			}
			if p.IncludeAllCriteria {
				return nil, dossierArgError(tool, argcheck.Problem{Path: "includeAllCriteria", Issue: "unexpected", Expected: "omit it; it belongs to bind_action_project"})
			}
			if p.RobinProjectID == "" {
				return nil, dossierArgError(tool, argcheck.Problem{Path: "robinProjectId", Issue: "missing", Expected: "project id from list_action_projects"})
			}
			projects := []ActionProjectBinding{}
			found := false
			for _, v := range g.Binding.Projects {
				if v.RobinProjectID == p.RobinProjectID {
					found = true
				} else {
					projects = append(projects, v)
				}
			}
			if !found {
				return nil, errBindingProjectNotFound
			}
			p.Binding = &ActionBinding{Projects: projects}
		} else if p.RobinProjectID != "" {
			return nil, dossierArgError(tool, argcheck.Problem{Path: "robinProjectId", Issue: "unexpected", Expected: "use binding.projects to replace the full set"})
		}
		if p.Binding == nil {
			return nil, dossierArgError(tool, argcheck.Problem{Path: "binding", Issue: "missing", Expected: "object with projects array"})
		}
		if p.ExpectedRevision == nil {
			return nil, dossierArgError(tool, argcheck.Problem{Path: "expectedRevision", Issue: "missing", Expected: "latest dossierRevision from find_action or get_action_resume_pack"})
		}
		result, view, err := a.changeActionBindingWithCriteria(ctx, c.Owner, actor, t.ID, *p.ExpectedRevision, *p.Binding, p.IncludeAllCriteria)
		if bindingNeedsConfirm(err) {
			return a.dossierPreview(ctx, c, tool, actionDossierPreview{TaskID: t.ID, Args: raw}, map[string]any{"binding": view.Governance.Binding, "criteria": view.Criteria, "reason": "scope_change_requires_decision"})
		}
		if err != nil {
			return nil, err
		}
		out := bindingReceipt(t.ID, result.Revision, before, view.Governance.Binding, view.Governance.CriterionRefs, result.Objects)
		if len(result.Warnings) > 0 {
			out["warnings"] = result.Warnings
		}
		if includeRequested(p.Include, "binding") {
			out["binding"] = view.Governance.Binding
		}
		if includeRequested(p.Include, "criteria") {
			out["criteria"] = view.Criteria
		}
		if includeRequested(p.Include, "criterionRefs") {
			out["criterionRefs"] = view.Governance.CriterionRefs
		}
		return out, nil
	}
	if p.ConfirmationToken != "" {
		if p.ActionID != "" || p.Codename != "" || p.Binding != nil || p.ExpectedRevision != nil || p.RobinProjectID != "" || p.IncludeAllCriteria || len(p.Include) > 0 {
			return nil, errInvalidArguments
		}
		return a.dossierConfirm(ctx, c, tool, p.ConfirmationToken, func(_ string, spec actionDossierPreview, actor dossierActor) (any, error) {
			var original bindActionArgs
			if json.Unmarshal(spec.Args, &original) != nil {
				return nil, errors.New("invalid_confirmation")
			}
			return apply(original, actor)
		})
	}
	return apply(p, a.dossierActorOf(c))
}

func (a *App) dispatchLane(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p struct {
		dossierTarget
		actionLaunchSpec
		LaneKey        string              `json:"laneKey"`
		IdempotencyKey string              `json:"idempotencyKey"`
		OverrideReason string              `json:"overrideReason,omitempty"`
		PermissionMode wire.PermissionMode `json:"permissionMode,omitempty"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil || !validLaneKey(p.LaneKey) || !ids.ValidIdemKey(p.IdempotencyKey) {
		return nil, errInvalidArguments
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, p.dossierTarget)
	if err != nil {
		return nil, err
	}
	if callerSessionOf(c) != t.MainSessionID || t.MainSessionID == "" {
		return nil, errNotActionHost
	}
	// 同一个幂等键已经开过卡：原样回这张卡（含结局与重试指引），不重新校验、不再写派发记录。
	// 主持的对话刚被自动接回、会话还没回到「进行中」时，下面写派发记录会被拒绝，这里先回放才不会误报 not_action_host。
	if existing, found, err := a.decisions.GetDecision(ctx, c.Owner, approvalDecisionID(c.Owner, callerSessionOf(c), p.IdempotencyKey)); err == nil && found {
		markToolReplay(ctx, existing.CreatedAt)
		return a.approvalToolResult(t, existing, approvalWaitHint), nil
	}
	l, ok, err := a.dossier.GetLane(ctx, c.Owner, t.ID, p.LaneKey)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("lane_brief_required")
	}
	var notices laneDispatchWarnings
	finished := a.sessionCommands.finished(ctx, c.Owner, grantedStartKey(callerSessionOf(c), p.IdempotencyKey))
	if !finished {
		l, notices, err = a.validateLaneDispatch(ctx, t, p.LaneKey, p.OverrideReason)
		if err != nil {
			return nil, err
		}
	}
	var planned *LaneCarrier
	if l.Contract != nil {
		planned = l.Contract.Planned
	}
	explicit := p.actionLaunchSpec != (actionLaunchSpec{})
	next := LaneCarrier{}
	if planned != nil {
		next = *planned
	}
	if explicit {
		if !p.actionLaunchSpec.valid() {
			return nil, errInvalidArguments
		}
		launch, err := a.canonicalLaunchTier(ctx, t.Owner, &p.actionLaunchSpec)
		if err != nil {
			return nil, err
		}
		if launch.MachineID != "" && launch.MachineID != next.MachineID {
			next.Workspace = ""
		}
		if launch.MachineID != "" {
			next.MachineID = launch.MachineID
		}
		if launch.Workspace != "" {
			next.Workspace = launch.Workspace
		}
		if launch.Agent != "" || launch.Tier != "" {
			next.Agent, next.Model, next.Effort, next.Tier = launch.Agent, launch.Model, launch.Effort, launch.Tier
		} else {
			if launch.Model != "" {
				next.Model = launch.Model
			}
			if launch.Effort != "" {
				next.Effort = launch.Effort
			}
		}
		next.Source = "dispatch_lane"
	}
	needsDefaults := next.MachineID == "" || (next.Agent == "" && next.Tier == "")
	if needsDefaults {
		launch := decodeLaunch(t.LaunchJSON)
		if next.MachineID == "" {
			next.MachineID = launch.MachineID
		}
		if next.Workspace == "" && next.MachineID == launch.MachineID {
			next.Workspace = launch.Workspace
		}
		if next.Agent == "" && next.Tier == "" {
			next.Agent, next.Tier = launch.Agent, launch.Tier
			if next.Model == "" {
				next.Model = launch.Model
			}
			if next.Effort == "" {
				next.Effort = launch.Effort
			}
		}
		if next.MachineID == "" || (next.Agent == "" && next.Tier == "") {
			return nil, hintedError{code: "lane_carrier_required", hint: `缺计划承载，也没有可用的启动设定。最小正确示例：dispatch_lane({"actionId":"tk_example","laneKey":"A","machineId":"m_example","workspace":"/work","agent":"claude","idempotencyKey":"dispatch-example"})；也可通过 update_action_dossier 的 set_launch 设置默认，再沿原键重试。get_action_defaults 只保存审批方式与并发上限。`}
		}
		next.Source = "set_launch"
	}
	if code := a.checkAgentLaunch(c.Owner, next.MachineID, next.Agent, true, true); code != "" {
		return nil, errors.New(code)
	}
	if !finished && (explicit || needsDefaults) {
		_, err = a.dossier.RecordLaneFact(ctx, LaneFact{Owner: t.Owner, TaskID: t.ID, LaneKey: l.LaneKey, Host: callerSessionOf(c), DeclarationSHA: laneDeclarationSHA(l), DefaultPlanned: &next, At: time.Now()})
		if err != nil {
			return nil, err
		}
	}

	planned = &next
	args := sessionToolArgs{PermissionMode: p.PermissionMode, OverrideReason: p.OverrideReason, Lane: l.LaneKey, Key: p.IdempotencyKey, MachineID: planned.MachineID, Workspace: planned.Workspace, Agent: planned.Agent, Model: planned.Model, Effort: planned.Effort, Tier: planned.Tier, Goal: l.Title}
	encoded, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	result, err := a.agentStart(ctx, c, encoded)
	if data, ok := result.(json.RawMessage); ok {
		var receipt map[string]any
		if json.Unmarshal(data, &receipt) == nil {
			result = receipt
		}
	}
	if m, ok := result.(map[string]any); ok {
		warnings := notices.codes
		if len(notices.coverage) > 0 {
			m["coverageProblems"] = notices.coverage
		}
		switch existing := m["warnings"].(type) {
		case []string:
			warnings = append(warnings, existing...)
		case []any:
			for _, v := range existing {
				if warning, ok := v.(string); ok {
					warnings = append(warnings, warning)
				}
			}
		}
		m["rules"] = nil
		if err == nil {
			if a.rules == nil {
				warnings = append(warnings, "rules_unavailable")
			} else if snap, readErr := a.rules.Snapshot(ctx, t.Owner); readErr != nil {
				warnings = append(warnings, "rules_unavailable")
			} else {
				block := renderRulesBlock(snap, ruleTarget{Kind: "dispatch", Scenes: []string{"dispatch"}}, rulesBlockTokenBudget)
				if block.Text != "" {
					m["rules"] = map[string]any{"text": block.Text, "items": block.Items, "tokens": block.Tokens}
					if eventErr := a.recordRuleInjections(ctx, t, "dispatch", callerSessionOf(c), block, nil); eventErr != nil {
						warnings = append(warnings, "rules_event_unavailable")
					}
				}
			}
		}
		m["warnings"] = warnings
		if planned.Source == "set_launch" {
			m["carrierDefaults"] = map[string]any{"source": "set_launch", "planned": planned}
		}
	}
	return result, err
}
