package relay

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/digest"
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

type groupPreview struct {
	owner, caller, method string
	raw                   json.RawMessage
	expires               time.Time
}

func (a *App) agentGroupTool(ctx context.Context, c agentCredential, method string, raw json.RawMessage) (result any, err error) {
	defer func() {
		if err != nil {
			err = asGroupMCPError(err)
		}
	}()
	who := groupCaller{Owner: c.Owner, SessionID: callerSessionOf(c)}
	var preview struct {
		GroupID           string              `json:"groupId"`
		ConfirmationToken string              `json:"confirmationToken"`
		Members           groupMembersRequest `json:"members"`
		Add               groupMembersRequest `json:"add"`
		Retry             []string            `json:"retry"`
	}
	if json.Unmarshal(raw, &preview) != nil {
		return nil, errInvalidArguments
	}
	if preview.ConfirmationToken != "" {
		if method != sessiontools.GroupCreate && method != sessiontools.GroupUpdateMembers {
			return nil, errInvalidArguments
		}
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(raw, &fields)
		delete(fields, "idempotencyKey")
		if len(fields) != 1 || who.SessionID != "" {
			return nil, errInvalidArguments
		}
		key := digest.SHA256Hex(preview.ConfirmationToken)
		a.groups.previewMu.Lock()
		plan, found := a.groups.previews[key]
		if found && plan.owner == c.Owner && plan.caller == c.ID && plan.method == method {
			delete(a.groups.previews, key)
		} else {
			found = false
		}
		a.groups.previewMu.Unlock()
		if !found || time.Now().After(plan.expires) {
			return nil, errors.New("preview_stale")
		}
		return a.callGroupService(ctx, who, method, plan.raw)
	}
	members := preview.Members.New
	if method == sessiontools.GroupUpdateMembers {
		members = preview.Add.New
		g, err := a.groups.store.get(ctx, c.Owner, preview.GroupID)
		if err != nil {
			return nil, err
		}
		member, err := groupAuthorize(g, who, "read")
		if err != nil {
			return nil, err
		}
		if who.SessionID != "" && (len(members) > 0 || len(preview.Add.Pick) > 0 || len(preview.Retry) > 0) {
			if !member.CanInvite {
				return nil, errGroupOwnerRequired
			}
			return a.groupRequestInvite(ctx, c, g, raw)
		}
		for _, id := range preview.Retry {
			if m := g.Members[id]; m.JoinState == "failed" {
				members = append(members, m.Start)
			}
		}
	}
	if method == sessiontools.GroupCreate && who.SessionID != "" && len(members) > 0 {
		return a.groupRequestCreate(ctx, c, raw)
	}
	if (method == sessiontools.GroupCreate || method == sessiontools.GroupUpdateMembers) && len(members) > 0 {
		return a.newGroupPreview(ctx, c, method, raw, members)
	}
	return a.callGroupService(ctx, who, method, raw)
}

// groupResolveNew resolves each new member's effective start options the way
// a session start would, returning the start's own error code on failure.
func (a *App) groupResolveNew(ctx context.Context, owner string, members []groupMemberStart) ([]map[string]any, error) {
	effective := make([]map[string]any, 0, len(members))
	for _, member := range members {
		eff, err := a.resolveDispatch(ctx, owner, member.MachineID, dispatchRequest{Tier: member.Tier, Agent: member.Agent, Model: member.Model, Effort: member.Effort})
		if err != nil {
			return nil, err
		}
		if code := a.checkAgentLaunch(owner, member.MachineID, eff.Agent, false, true); code != "" {
			return nil, errors.New(code)
		}
		effective = append(effective, map[string]any{
			"machineId": member.MachineID, "workspace": a.withDefaultWorkspace(member.MachineID, member.Workspace), "effective": eff,
		})
	}
	return effective, nil
}

func (a *App) newGroupPreview(ctx context.Context, c agentCredential, method string, raw json.RawMessage, members []groupMemberStart) (any, error) {
	effective, err := a.groupResolveNew(ctx, c.Owner, members)
	if err != nil {
		return nil, err
	}
	budget, _, denied := a.gateProvider().Concurrency(ctx, c.Owner, ext.GateDispatchPreview)
	if denied != nil {
		return nil, errors.New(denied.Code)
	}
	running, err := a.runningSessionCountForActorChecked(c.Owner)
	if err != nil {
		return nil, err
	}
	remaining, _ := concurrentSlots(budget, running)
	token := rand.Text()
	expiry := time.Now().Add(5 * time.Minute)
	a.groups.previewMu.Lock()
	defer a.groups.previewMu.Unlock()
	if a.groups.previews == nil {
		a.groups.previews = make(map[string]groupPreview)
	}
	for key, p := range a.groups.previews {
		if time.Now().After(p.expires) {
			delete(a.groups.previews, key)
		}
	}
	if len(a.groups.previews) >= 256 {
		return nil, errors.New("preview_unavailable")
	}
	a.groups.previews[digest.SHA256Hex(token)] = groupPreview{owner: c.Owner, caller: c.ID, method: method, raw: raw, expires: expiry}
	return map[string]any{"status": "confirmation_required", "confirmationToken": token, "members": effective, "expiresAt": expiry,
		"concurrentSlotsRequired": len(members), "concurrentSlotsRemaining": remaining}, nil
}

func groupMethod(name string) string {
	return sessiontools.GroupToolForMethod(strings.TrimSpace(sessiontools.Canonical(name)))
}
