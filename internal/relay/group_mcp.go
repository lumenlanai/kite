package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

type groupToolInput struct {
	GroupID         string   `json:"groupId"`
	TopicID         string   `json:"topicId"`
	SessionID       string   `json:"sessionId"`
	MemberID        string   `json:"memberId"`
	Title           string   `json:"title"`
	Writer          string   `json:"writer"`
	WriterMemberID  string   `json:"writerMemberId"`
	Nickname        string   `json:"nickname"`
	Markdown        string   `json:"markdown"`
	Codename        string   `json:"codename"`
	Project         string   `json:"project"`
	After           string   `json:"after"`
	AfterSeq        uint64   `json:"afterSeq"`
	FromSeq         uint64   `json:"fromSeq"`
	BeforeSeq       uint64   `json:"beforeSeq"`
	ToSeq           uint64   `json:"toSeq"`
	TimeoutSec      int      `json:"timeoutSec"`
	Limit           int      `json:"limit"`
	Offset          int      `json:"offset"`
	Version         int      `json:"version"`
	Query           string   `json:"query"`
	Path            string   `json:"path"`
	Content         string   `json:"content"`
	ExpectedVersion *int     `json:"expectedVersion"`
	MaxRounds       int      `json:"maxRounds"`
	BudgetUsd       *float64 `json:"budgetUsd"`
}

func (a *App) callGroupService(ctx context.Context, who groupCaller, method string, raw json.RawMessage) (any, error) {
	var in groupToolInput
	if err := json.Unmarshal(raw, &in); err != nil || who.Owner == "" {
		return nil, errInvalidArguments
	}
	switch method {
	case sessiontools.GroupCreate:
		var create groupCreateInput
		if json.Unmarshal(raw, &create) != nil {
			return nil, errInvalidArguments
		}
		g, err := a.groupCreate(ctx, who, create)
		return a.groupResult(ctx, g, err)
	case sessiontools.GroupList:
		return a.groupList(ctx, who, in)
	case sessiontools.GroupGet:
		g, err := a.groupAuthorizedRead(ctx, who, in.GroupID)
		return a.groupResult(ctx, g, err)
	case sessiontools.GroupUpdateMembers:
		var update groupUpdateMembersInput
		if json.Unmarshal(raw, &update) != nil {
			return nil, errInvalidArguments
		}
		g, err := a.groupUpdateMembers(ctx, who, in.GroupID, update)
		return a.groupResult(ctx, g, err)
	case sessiontools.GroupSetNickname:
		return a.groupSetNickname(ctx, who, in.GroupID, in.Nickname)
	case sessiontools.GroupSay, sessiontools.GroupPass:
		var say groupSayInput
		if json.Unmarshal(raw, &say) != nil {
			return nil, errInvalidArguments
		}
		m, asked, err := a.groupSay(ctx, who, in.GroupID, say, method == sessiontools.GroupPass)
		if err != nil {
			return nil, err
		}
		return map[string]any{"message": groupMessageView(in.GroupID, m), "asked": asked}, nil
	case sessiontools.GroupReadMessages:
		rows, next, err := a.groupReadMessages(ctx, who, in.GroupID, groupMessageQuery{Min: in.FromSeq, Max: in.ToSeq,
			Before: in.BeforeSeq, MemberID: in.MemberID, Query: in.Query, Limit: in.Limit})
		return map[string]any{"messages": rows, "nextBefore": next}, err
	case sessiontools.GroupListFiles:
		return a.groupListFiles(ctx, who, in)
	case sessiontools.GroupReadFile:
		return a.groupReadFile(ctx, who, in.GroupID, in.Path, in.Version, in.Offset, in.Limit)
	case sessiontools.GroupPutFile:
		return a.groupPutFile(ctx, who, in)
	case sessiontools.GroupControl:
		var control groupControlInput
		if json.Unmarshal(raw, &control) != nil {
			return nil, errInvalidArguments
		}
		g, err := a.groupControl(ctx, who, in.GroupID, control)
		return a.groupResult(ctx, g, err)
	case sessiontools.GroupStartTopic:
		g, err := a.groupStartTopic(ctx, who, in.GroupID, in.Title, in.MaxRounds, in.BudgetUsd)
		return a.groupTopicResult(g, err)
	case sessiontools.GroupEndTopic:
		g, err := a.groupEndTopic(ctx, who, in.GroupID, in.Writer, in.WriterMemberID)
		return a.groupTopicResult(g, err)
	case sessiontools.GroupSubmitMinutes:
		g, err := a.groupSubmitMinutes(ctx, who, in.GroupID, in.TopicID, in.Markdown)
		return a.groupTopicResult(g, err)
	case sessiontools.GroupToActionDraft:
		return a.groupToDraft(ctx, who, in.GroupID, in.TopicID, in.Codename)
	case sessiontools.GroupToProjectPlan:
		return a.groupToPlan(ctx, who, in.GroupID, in.TopicID, in.Project, in.Title)
	case sessiontools.GroupWait:
		return a.groupWait(ctx, who, in)
	case sessiontools.ListProjectPlans, sessiontools.ReadProjectPlan, sessiontools.SaveProjectPlan, sessiontools.GetObjectStorage:
		return a.callProjectPlanTool(ctx, who.Owner, method, raw)
	default:
		return nil, errors.New("unknown_tool")
	}
}

func (a *App) groupResult(ctx context.Context, g groupState, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return a.groupView(ctx, g), nil
}

func (a *App) groupTopicResult(g groupState, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return a.groupTopicView(g), nil
}

func (a *App) groupAuthorizedRead(ctx context.Context, who groupCaller, id string) (groupState, error) {
	g, err := a.groups.store.get(ctx, who.Owner, id)
	if err != nil {
		return g, err
	}
	_, err = groupAuthorize(g, who, "read")
	return g, err
}

func (a *App) groupList(ctx context.Context, who groupCaller, in groupToolInput) (any, error) {
	limit := in.Limit
	if limit <= 0 {
		limit = 30
	}
	limit = min(limit, 50)
	sid := in.SessionID
	if who.SessionID != "" {
		sid = who.SessionID
	}
	rows, err := a.groups.store.list(ctx, who.Owner, sid, in.After, limit+1)
	if err != nil {
		return nil, err
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		next = rows[limit-1].ID
	}
	views := make([]wire.GroupView, 0, len(rows))
	for _, row := range rows {
		state, err := a.groupAuthorizedRead(ctx, who, row.ID)
		if err != nil {
			return nil, err
		}
		views = append(views, a.groupView(ctx, state))
	}
	return map[string]any{"groups": views, "next": next}, nil
}

func (a *App) groupListFiles(ctx context.Context, who groupCaller, in groupToolInput) (any, error) {
	if _, err := a.groupAuthorizedRead(ctx, who, in.GroupID); err != nil {
		return nil, err
	}
	limit := in.Limit
	if limit < 1 {
		limit = 30
	}
	limit = min(limit, 50)
	rows, err := a.groups.store.files(ctx, who.Owner, in.GroupID, groupFileQuery{After: in.After, Limit: limit + 1})
	if err != nil {
		return nil, err
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		next = rows[limit-1].Path
	}
	out := make([]wire.GroupFileView, 0, len(rows))
	for _, row := range rows {
		f := row.GroupFileView
		f.Link = groupFileLink(in.GroupID, f.Path, f.Version)
		out = append(out, f)
	}
	return map[string]any{"files": out, "next": next}, nil
}

func (a *App) groupPutFile(ctx context.Context, who groupCaller, in groupToolInput) (any, error) {
	var file groupFile
	state, err := a.groupMutate(ctx, who.Owner, in.GroupID, func(tx *groupTransaction) error {
		member, err := groupAuthorize(*tx.state, who, "say")
		if err != nil {
			return err
		}
		writer := "owner"
		if member.ID != "" {
			writer = "member"
		}
		file, err = a.groupWriteFile(tx, in.Path, in.Content, writer, member.ID, in.ExpectedVersion, false)
		if err == nil && len(tx.state.Files) > 0 {
			tx.state.touch()
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(state.Files) > 0 {
		a.groupPublish(ctx, state)
	}
	return file.GroupFileView, nil
}

func (a *App) groupWait(ctx context.Context, who groupCaller, in groupToolInput) (any, error) {
	wait := min(time.Duration(in.TimeoutSec)*time.Second, sessiontools.WaitEventsRemoteMax)
	if wait <= 0 {
		wait = sessiontools.WaitEventsRemoteMax
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	g, err := a.groupAuthorizedRead(ctx, who, in.GroupID)
	if err != nil {
		return nil, err
	}
	initialRevision := g.Rev
	for {
		a.groups.waitMu.Lock()
		signal := a.groups.changed
		a.groups.waitMu.Unlock()
		g, err = a.groupAuthorizedRead(ctx, who, in.GroupID)
		if err != nil {
			return nil, err
		}
		if g.NextSeq > 0 && g.NextSeq-1 > in.AfterSeq || g.Rev != initialRevision {
			rows, _, err := a.groupReadMessages(ctx, who, in.GroupID, groupMessageQuery{Min: in.AfterSeq + 1, Limit: 100, Ascending: true})
			return map[string]any{"group": a.groupView(ctx, g), "messages": rows}, err
		}
		select {
		case <-ctx.Done():
			return map[string]any{"group": a.groupView(context.WithoutCancel(ctx), g), "messages": []wire.GroupMessageView{}}, nil
		case <-signal:
		}
	}
}

func (a *App) agentGroupTool(ctx context.Context, c agentCredential, method string, raw json.RawMessage) (result any, err error) {
	defer func() {
		if err != nil {
			err = asGroupMCPError(err)
		}
	}()
	who := groupCaller{Owner: c.Owner, SessionID: callerSessionOf(c)}
	switch method {
	case sessiontools.GroupCreate:
		// 只拉已有对话建群不新开对话，直接建；要新开对话才发卡。
		var create groupCreateInput
		if json.Unmarshal(raw, &create) == nil && len(create.Members.New) == 0 {
			return a.callGroupService(ctx, who, method, raw)
		}
		return a.groupRequestCreate(ctx, c, raw)
	case sessiontools.GroupUpdateMembers:
		var update groupUpdateMembersInput
		if json.Unmarshal(raw, &update) != nil {
			return nil, errInvalidArguments
		}
		if len(update.Add.New)+len(update.Add.Pick)+len(update.Retry) == 0 {
			return a.callGroupService(ctx, who, method, raw)
		}
		input, err := a.consentToolInput(ctx, c, method, raw)
		if err != nil {
			return nil, err
		}
		id, replay, err := a.lookupConsent(ctx, c, approvalGroupAddMember, input)
		if err != nil || replay != nil {
			return replay, err
		}
		var target struct {
			GroupID string `json:"groupId"`
		}
		if json.Unmarshal(input.Raw, &target) != nil {
			return nil, errInvalidArguments
		}
		g, err := a.groups.store.get(ctx, c.Owner, target.GroupID)
		if err != nil {
			return nil, err
		}
		member, err := groupAuthorize(g, who, "read")
		if err != nil {
			return nil, err
		}
		if who.SessionID != "" && (!member.CanInvite || len(update.Retry)+len(update.Remove) != 0) {
			return nil, errGroupInviteDenied
		}
		return a.groupRequestInvite(ctx, c, g, id, input, update)
	default:
		return a.callGroupService(ctx, who, method, raw)
	}
}

// groupResolveNew resolves each new member's effective start options the way
// a session start would, returning the start's own error code on failure.
func (a *App) groupResolveNew(ctx context.Context, owner string, members []groupMemberStart) ([]map[string]any, error) {
	effective := make([]map[string]any, 0, len(members))
	for _, member := range members {
		member.Model, _ = a.readStoredModel(ctx, owner, member.MachineID, member.Agent, member.Model)
		eff, err := a.resolveDispatch(ctx, owner, member.MachineID, dispatchRequest{Tier: member.Tier, Agent: member.Agent, Model: member.Model, Effort: member.Effort})
		if err != nil {
			return nil, err
		}
		if code := a.checkAgentLaunch(owner, member.MachineID, eff.Agent, false, true); code != "" {
			return nil, errors.New(code)
		}
		item := map[string]any{
			"machineId": member.MachineID, "workspace": a.withDefaultWorkspace(member.MachineID, member.Workspace), "effective": eff,
		}
		if fields := a.modelFieldsOf(ctx, owner, member.MachineID, eff.Agent, eff.Model, "", ""); fields.Model != "" {
			item["model"], item["modelLabel"] = fields.Model, fields.ModelLabel
			if fields.Provider != "" {
				item["provider"], item["providerLabel"] = fields.Provider, fields.ProviderLabel
			}
		}
		effective = append(effective, item)
	}
	return effective, nil
}

func groupMethod(name string) string {
	return sessiontools.GroupToolForMethod(strings.TrimSpace(sessiontools.Canonical(name)))
}
