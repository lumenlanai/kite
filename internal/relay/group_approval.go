package relay

import (
	"context"
	"encoding/json"
	"time"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

type groupApprovalPayload struct {
	GroupID     string          `json:"groupId,omitempty"`
	RequestedBy string          `json:"requestedBy"`
	Arguments   json.RawMessage `json:"arguments"`
}

func (a *App) groupRequestInvite(ctx context.Context, c agentCredential, g groupState, raw json.RawMessage) (any, error) {
	var update groupUpdateMembersInput
	if json.Unmarshal(raw, &update) != nil || len(update.Remove) > 0 || len(update.Retry) > 0 ||
		len(update.Add.New)+len(update.Add.Pick) == 0 {
		return nil, errGroupInviteDenied
	}
	if g.Topic.State == "ending" || g.Topic.State == "ended" {
		return nil, errGroupTopicNotOpen
	}
	result, err := a.groupRequestApproval(ctx, c, g.ID, g.Name, raw)
	if err != nil {
		return nil, err
	}
	decisionID, _ := result["decisionId"].(string)
	updated, err := a.groupMutate(ctx, c.Owner, g.ID, func(tx *groupTransaction) error {
		if _, exists, err := tx.byIdem("invite:" + decisionID); err != nil {
			return err
		} else if exists {
			return nil
		}
		groupSystem(tx, "invite_requested", map[string]string{"decisionId": decisionID})
		tx.state.Messages[len(tx.state.Messages)-1].IdemKey = "invite:" + decisionID
		tx.state.touch()
		return nil
	})
	if err == nil {
		a.groupPublish(ctx, updated)
	}
	return result, nil
}

func (a *App) groupRequestCreate(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var create groupCreateInput
	if json.Unmarshal(raw, &create) != nil {
		return nil, errInvalidArguments
	}
	// Run the same checks as creating the group, so an approved card does not fail afterwards.
	if err := create.check(); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if _, err := a.groupPickMembers(c.Owner, create.Members.Pick, now); err != nil {
		return nil, err
	}
	if _, err := groupPrepareNewMembers(create.Members.New, now); err != nil {
		return nil, err
	}
	if _, err := a.groupResolveNew(ctx, c.Owner, create.Members.New); err != nil {
		return nil, err
	}
	return a.groupRequestApproval(ctx, c, "", create.Name, raw)
}

func (a *App) groupRequestApproval(ctx context.Context, c agentCredential, gid, name string, raw json.RawMessage) (map[string]any, error) {
	host, ok := a.sessions.Get(callerSessionOf(c))
	if !ok {
		return nil, errGroupMemberRequired
	}
	var input struct {
		IdempotencyKey string `json:"idempotencyKey"`
	}
	if json.Unmarshal(raw, &input) != nil {
		return nil, errInvalidArguments
	}
	id := approvalIDPrefix + digest.JSON([]string{c.Owner, c.ID, gid, input.IdempotencyKey, string(raw)})[:40]
	payload := actionApprovalPayload{Kind: approvalGroupAddMember, TaskID: host.TaskID, ActionTitle: name, Host: host.ID,
		Group: &groupApprovalPayload{GroupID: gid, RequestedBy: host.ID, Arguments: raw}}
	loc := a.agentLocaleOf(host.ID)
	question, detail := "group.approval.question", "group.approval.detail"
	if gid == "" {
		question, detail = "group.approval.create_question", "group.approval.create_detail"
	}
	d, err := a.createApprovalDecision(ctx, c.Owner, host, id, actionApproval{TaskID: host.TaskID, Kind: approvalGroupAddMember, Payload: payload},
		agenttext.T(loc, question, agenttext.P{"name": name}), agenttext.T(loc, detail, nil))
	if err != nil {
		return nil, err
	}
	return map[string]any{"status": "user_decision_required", "decisionId": d.ID, "hint": approvalWaitHint}, nil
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
			if !member.CanInvite || g.Topic.State == "ended" || g.Topic.State == "ending" {
				return nil, errGroupInviteDenied
			}
		}
		return a.callGroupService(ctx, groupCaller{Owner: ap.Owner}, method, raw)
	})
	if err != nil {
		_, out.Code = groupErrorCode(err)
		return out
	}
	out.Status = "applied"
	return out
}
