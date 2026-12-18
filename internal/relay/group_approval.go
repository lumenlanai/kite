package relay

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

type groupApprovalPayload struct {
	GroupID     string                      `json:"groupId,omitempty"`
	RequestedBy string                      `json:"requestedBy"`
	Initiator   string                      `json:"initiator,omitempty"`
	Arguments   json.RawMessage             `json:"arguments"`
	FrozenRetry map[string]groupMemberStart `json:"frozenRetry,omitempty"`
}

func (a *App) groupRequestInvite(ctx context.Context, c agentCredential, g groupState, id string, input consentInput, update groupUpdateMembersInput) (any, error) {
	if g.Topic.State == "ending" || g.Topic.State == "ended" {
		return nil, errGroupTopicNotOpen
	}
	if _, err := a.groupPickMembers(c.Owner, update.Add.Pick, time.Now().UTC()); err != nil {
		return nil, err
	}
	members := append([]groupMemberStart(nil), update.Add.New...)
	for _, memberID := range update.Retry {
		m := g.Members[memberID]
		if m.ID == "" || m.LeftAt != nil || m.JoinState != "failed" {
			return nil, errInvalidArguments
		}
		members = append(members, m.Start)
	}
	frozen, effective, err := a.freezeGroupMembers(ctx, c, members)
	if err != nil {
		return nil, err
	}
	update.Add.New = frozen[:len(update.Add.New)]
	retry := make(map[string]groupMemberStart, len(update.Retry))
	for i, memberID := range update.Retry {
		retry[memberID] = frozen[len(update.Add.New)+i]
	}
	raw, _ := json.Marshal(struct {
		groupUpdateMembersInput
		GroupID string `json:"groupId"`
	}{update, g.ID})
	result, err := a.groupRequestApproval(ctx, c, id, input,
		groupApprovalPayload{GroupID: g.ID, Arguments: raw, FrozenRetry: retry}, g.Name, effective)
	if err != nil || callerSessionOf(c) == "" {
		return result, err
	}
	updated, err := a.groupMutate(ctx, c.Owner, g.ID, func(tx *groupTransaction) error {
		if _, exists, err := tx.byIdem("invite:" + id); err != nil {
			return err
		} else if exists {
			return nil
		}
		groupSystem(tx, "invite_requested", map[string]string{"decisionId": id})
		tx.state.Messages[len(tx.state.Messages)-1].IdemKey = "invite:" + id
		tx.state.touch()
		return nil
	})
	if err == nil {
		a.groupPublish(ctx, updated)
	}
	return result, nil
}

func (a *App) groupRequestCreate(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	input, err := a.consentToolInput(ctx, c, sessiontools.GroupCreate, raw)
	if err != nil {
		return nil, err
	}
	id, replay, err := a.lookupConsent(ctx, c, approvalGroupAddMember, input)
	if err != nil || replay != nil {
		return replay, err
	}
	var create groupCreateInput
	if json.Unmarshal(input.Raw, &create) != nil {
		return nil, errInvalidArguments
	}
	if err := create.check(); err != nil {
		return nil, err
	}
	if _, err := a.groupPickMembers(c.Owner, create.Members.Pick, time.Now().UTC()); err != nil {
		return nil, err
	}
	frozen, effective, err := a.freezeGroupMembers(ctx, c, create.Members.New)
	if err != nil {
		return nil, err
	}
	create.Members.New = frozen
	raw, _ = json.Marshal(create)
	return a.groupRequestApproval(ctx, c, id, input, groupApprovalPayload{Arguments: raw}, create.Name, effective)
}

func (a *App) freezeGroupMembers(ctx context.Context, c agentCredential, members []groupMemberStart) ([]groupMemberStart, []map[string]any, error) {
	effective, err := a.groupResolveNew(ctx, c.Owner, members)
	if err != nil {
		return nil, nil, err
	}
	frozen := make([]groupMemberStart, len(members))
	for i, member := range members {
		if !a.agentMachineAllowed(c, member.MachineID) {
			return nil, nil, errors.New("machine_denied")
		}
		dispatch := effective[i]["effective"].(dispatchEffective)
		member.Agent, member.Model, member.Effort, member.Tier = dispatch.Agent, dispatch.Model, dispatch.Effort, ""
		member.Workspace, _ = effective[i]["workspace"].(string)
		frozen[i] = member
	}
	if _, err := groupPrepareNewMembers(frozen, time.Now().UTC()); err != nil {
		return nil, nil, err
	}
	return frozen, effective, nil
}

func (a *App) groupRequestApproval(ctx context.Context, c agentCredential, id string, input consentInput,
	group groupApprovalPayload, name string, members []map[string]any) (any, error) {
	budget, _, denied := a.gateProvider().Concurrency(ctx, c.Owner, ext.GateDispatchPreview)
	if denied != nil {
		return nil, errors.New(denied.Code)
	}
	running, err := a.runningSessionCountForActorChecked(c.Owner)
	if err != nil {
		return nil, err
	}
	remaining, _ := concurrentSlots(budget, running)
	group.RequestedBy, group.Initiator = callerSessionOf(c), "account"
	if group.RequestedBy != "" {
		group.Initiator = "session"
	}
	loc := a.accountAgentLocale(c.Owner)
	if group.RequestedBy != "" {
		loc = a.agentLocaleOf(group.RequestedBy)
	}
	question, detail, variant := "group.approval.question", "group.approval.detail", "add"
	if group.GroupID == "" {
		question, detail, variant = "group.approval.create_question", "group.approval.create_detail", "create"
	}
	var machines []string
	for _, member := range members {
		if id, _ := member["machineId"].(string); id != "" {
			machines = append(machines, id)
		}
	}
	payload := actionApprovalPayload{Kind: approvalGroupAddMember, Subject: name, Variant: variant, Group: &group, MachineIDs: machines}
	var taskID string
	// 会话发起的卡跟着发起对话自己所在的行动走（主对话就是那条行动的主持）。
	if host, ok := a.sessions.Get(group.RequestedBy); ok && group.RequestedBy != "" {
		taskID = host.TaskID
		payload.TaskID, payload.Host = host.TaskID, host.ID
	}
	preview := map[string]any{
		"members": members, "concurrentSlotsRequired": len(members), "concurrentSlotsRemaining": remaining,
	}
	return a.createConsent(ctx, c, id, input, actionApproval{Kind: approvalGroupAddMember, TaskID: taskID, Payload: payload}, nil,
		preview, agenttext.T(loc, question, agenttext.P{"name": name}), agenttext.T(loc, detail, nil))
}

func (a *App) groupApprovalExecute(ctx context.Context, d AgentDecision, ap actionApproval) actionApprovalOutcome {
	out := actionApprovalOutcome{Status: "failed", At: time.Now().UTC()}
	payload := ap.Payload.Group
	if payload == nil {
		out.Code = "invalid_arguments"
		return out
	}
	raw := payload.Arguments
	method := sessiontools.GroupUpdateMembers
	if payload.GroupID == "" {
		method = sessiontools.GroupCreate
	}
	var args map[string]any
	if json.Unmarshal(raw, &args) != nil || args == nil {
		out.Code = "invalid_arguments"
		return out
	}
	args["idempotencyKey"] = d.ID
	raw, _ = json.Marshal(args)
	_, err := a.sessionCommands.run(ctx, ap.Owner, method, sessionToolArgs{Key: d.ID, Text: string(raw)}, func() (any, error) {
		if payload.GroupID != "" {
			g, err := a.groups.store.get(ctx, ap.Owner, payload.GroupID)
			if err != nil {
				return nil, err
			}
			member := groupMemberBySession(g, payload.RequestedBy)
			if (payload.RequestedBy != "" && !member.CanInvite) || g.Topic.State == "ended" || g.Topic.State == "ending" {
				return nil, errGroupInviteDenied
			}
		}
		return a.callGroupService(ctx, groupCaller{Owner: ap.Owner, FrozenStarts: payload.Initiator != "", FrozenRetries: payload.FrozenRetry}, method, raw)
	})
	if err != nil {
		_, out.Code = groupErrorCode(err)
		return out
	}
	out.Status = "applied"
	return out
}

func (a *App) reconcileGroupApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	record, found, err := a.sessionCommands.lookup(ctx, sessionCommandID(d.Owner, d.ID))
	if err != nil || !found {
		return actionApprovalOutcome{}, false
	}
	if record.Error != "" {
		return approvalFailure(record.toolError()), true
	}
	if len(record.Result) != 0 {
		return actionApprovalOutcome{Status: "applied"}, true
	}
	return actionApprovalOutcome{}, false
}
