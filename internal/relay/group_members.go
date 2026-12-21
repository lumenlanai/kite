package relay

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

type groupUpdateMembersInput struct {
	Add    groupMembersRequest `json:"add"`
	Remove []string            `json:"remove"`
	Retry  []string            `json:"retry"`
}

func (a *App) groupUpdateMembers(ctx context.Context, who groupCaller, id string, input groupUpdateMembersInput) (groupState, error) {
	now := time.Now().UTC()
	picked, err := a.groupPickMembers(who.Owner, input.Add.Pick, now)
	if err != nil {
		return groupState{}, err
	}
	joining, err := groupPrepareNewMembers(input.Add.New, now)
	if err != nil {
		return groupState{}, err
	}
	var starts []groupMember
	state, err := a.groupMutate(ctx, who.Owner, id, func(tx *groupTransaction) error {
		g := tx.state
		if _, err := groupAuthorize(*g, who, "control"); err != nil {
			return err
		}
		if g.Topic.State == "ending" {
			return errGroupTopicNotOpen
		}
		for _, id := range input.Remove {
			member := g.Members[id]
			if member.ID == "" || member.LeftAt != nil {
				return errGroupMemberRequired
			}
			member.LeftAt = &now
			member.PendingReason, member.PendingRound = "", 0
			g.Members[id] = member
			if g.Moderator == id {
				g.Moderator = ""
			}
			if ask := g.Asks[id]; ask.open() {
				if ask.State == "staged" {
					g.RemoveStaged = append(g.RemoveStaged, ask)
				}
				ask.State, ask.Failure, ask.UpdatedAt, ask.DoneAt = "withdrawn", "member_left", now, &now
				g.Asks[id] = ask
			}
			groupSystem(tx, "left", map[string]string{"memberId": id})
		}
		active := 0
		for _, m := range g.Members {
			if m.LeftAt == nil {
				active++
			}
		}
		if active+len(picked)+len(joining) > 8 {
			return errGroupMaxMembers
		}
		for _, member := range picked {
			if groupMemberBySession(*g, member.SessionID).ID != "" {
				return errInvalidArguments
			}
			g.Members[member.ID] = member
			groupSystem(tx, "joined", map[string]string{"memberId": member.ID})
			if g.Topic.State == "discussing" {
				a.groupNewAsk(g, member, "join", g.NextSeq-1)
			}
		}
		for _, member := range joining {
			member.DispatchResolved = who.FrozenStarts
			g.Members[member.ID] = member
			starts = append(starts, member)
		}
		for _, id := range input.Retry {
			m := g.Members[id]
			if m.ID == "" || m.LeftAt != nil || m.JoinState != "failed" {
				return errInvalidArguments
			}
			if frozen, ok := who.FrozenRetries[id]; ok {
				m.Start, m.DispatchResolved = frozen, true
			}
			m.JoinState, m.JoinFail, m.JoinAttempt = "starting", "", m.JoinAttempt+1
			g.Members[id] = m
			starts = append(starts, m)
		}
		a.groupAdvanceTurn(tx)
		g.touch()
		return nil
	})
	if err == nil {
		a.groupStateChanged(ctx, state)
		a.groupStartMembers(ctx, state, starts)
	}
	return state, err
}

func (a *App) groupStartMembers(ctx context.Context, g groupState, members []groupMember) {
	for _, candidate := range members {
		go func(m groupMember) {
			startCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
			defer cancel()
			a.groupStartMember(startCtx, g, m)
		}(candidate)
	}
}

func (a *App) groupStartMember(ctx context.Context, g groupState, m groupMember) {
	start := m.Start
	workspace := start.Workspace
	if m.DispatchResolved {
		ctx = withDispatchResolved(ctx)
	} else {
		workspace = a.withDefaultWorkspace(start.MachineID, start.Workspace)
	}
	key := fmt.Sprintf("group:%s:member:%s:%d", g.ID, m.ID, m.JoinAttempt)
	// 群成员承载里存的模型可能是 0.51 之前的原值：按这台电脑的目录换成键再起会话。
	startModel, _ := a.readStoredModel(ctx, g.Owner, start.MachineID, start.Agent, start.Model)
	args := sessionToolArgs{MachineID: start.MachineID, Agent: start.Agent, Workspace: workspace, Model: startModel,
		Effort: start.Effort, Tier: start.Tier, Key: key, Standalone: true}
	result, err := a.executeSessionToolWrite(ctx, g.Owner, sessiontools.Start, args)
	var sid, failure string
	if err == nil {
		if receipt, ok := result.(map[string]any); ok {
			sid, _ = receipt["sessionId"].(string)
		}
		if sid == "" {
			failure = "session_unavailable"
		}
	} else {
		failure = strings.Fields(err.Error())[0]
	}
	if sid != "" && failure == "" {
		observed, found, _ := a.waitSessionSB(ctx, sid, func(session Session, found bool) bool { return found && session.Running })
		if !found || !observed.Running {
			failure = "session_unavailable"
		}
	}
	state, err := a.groupMutate(ctx, g.Owner, g.ID, func(tx *groupTransaction) error {
		current := tx.state.Members[m.ID]
		if current.JoinAttempt != m.JoinAttempt || current.JoinState != "starting" || current.LeftAt != nil {
			return nil
		}
		if failure != "" {
			current.JoinState, current.JoinFail = "failed", failure
			current.PendingReason, current.PendingRound = "", 0
			tx.state.Members[m.ID] = current
			groupSystem(tx, "join_failed", map[string]string{"memberId": m.ID, "reason": failure})
		} else {
			session, _ := a.sessions.Get(sid)
			current.SessionID, current.JoinState, current.JoinFail = sid, "", ""
			current.Agent, current.Vendor = session.Agent, session.Vendor
			endedAt := tx.state.Topic.EndedAt
			if current.Start.ClosePending || endedAt != nil && !current.JoinedAt.After(*endedAt) {
				current.Start.ClosePending = true
				tx.state.Members[m.ID] = current
			} else {
				tx.state.Members[m.ID] = current
				groupSystem(tx, "joined", map[string]string{"memberId": m.ID})
				if tx.state.Topic.State == "discussing" && current.PendingReason == "" {
					a.groupNewAsk(tx.state, current, "join", tx.state.NextSeq-1)
				}
			}
		}
		a.groupAdvanceTurn(tx)
		tx.state.touch()
		return nil
	})
	if err == nil {
		a.groupStateChanged(ctx, state)
	}
}

type builtinGroupAccess struct{}

func (builtinGroupAccess) AdmitHuman(context.Context, string, string, ext.GroupPrincipal) (ext.GroupPrincipal, error) {
	return ext.GroupPrincipal{}, ext.ErrGroupAccessDenied
}

func (builtinGroupAccess) CanAccess(_ context.Context, owner, _, principal, op string) error {
	if owner == "" || owner != principal || op != "read" && op != "say" {
		return ext.ErrGroupAccessDenied
	}
	return nil
}

type groupHumanPort struct{ app *App }

func (p groupHumanPort) AddHuman(ctx context.Context, owner, id string, who ext.GroupPrincipal) (string, error) {
	a := p.app
	principal, err := a.groups.access.AdmitHuman(ctx, owner, id, who)
	if err != nil {
		return "", ext.ErrGroupAccessDenied
	}
	principal.DisplayName = groupSanitizeText(principal.DisplayName)
	if !groupRuneRange(principal.PrincipalID, 1, 160) || !groupRuneRange(principal.DisplayName, 1, 40) {
		return "", errInvalidArguments
	}
	if err := scanDossierText(principal.DisplayName); err != nil {
		return "", err
	}
	if err := a.groups.access.CanAccess(ctx, owner, id, principal.PrincipalID, "say"); err != nil {
		return "", ext.ErrGroupAccessDenied
	}
	memberID := ""
	state, err := a.groupMutate(ctx, owner, id, func(tx *groupTransaction) error {
		g := tx.state
		if g.Topic.State == "ending" || g.Topic.State == "ended" {
			return errGroupTopicNotOpen
		}
		total := 0
		for _, m := range g.Members {
			if m.LeftAt != nil {
				continue
			}
			total++
			if m.PrincipalID == principal.PrincipalID {
				memberID = m.ID
				return nil
			}
		}
		if total >= 8 {
			return errGroupMaxMembers
		}
		memberID = groupIDWithPrefix("gm_")
		g.Members[memberID] = groupMember{ID: memberID, Kind: "human", PrincipalID: principal.PrincipalID,
			DisplayName: principal.DisplayName, JoinedAt: time.Now().UTC()}
		groupSystem(tx, "joined", map[string]string{"memberId": memberID})
		g.touch()
		return nil
	})
	if err != nil {
		return "", err
	}
	a.groupStateChanged(ctx, state)
	a.audit.Log(AuditEntry{Kind: AuditSessionPrompt, Actor: owner, Detail: "group external member via " + principal.Via, Result: "group_member_joined"})
	return memberID, nil
}

func (p groupHumanPort) PostAsHuman(ctx context.Context, owner, id, principal, text string, mentions []string, key string) (int64, error) {
	if err := p.app.groups.access.CanAccess(ctx, owner, id, principal, "say"); err != nil || principal == "" {
		return 0, ext.ErrGroupAccessDenied
	}
	if owner == principal {
		principal = ""
	}
	msg, _, err := p.app.groupSay(ctx, groupCaller{Owner: owner, PrincipalID: principal}, id, groupSayInput{
		Text: text, Mentions: mentions, IdempotencyKey: key,
	}, false)
	return int64(msg.Seq), err
}

func (p groupHumanPort) ReadAsHuman(ctx context.Context, owner, id, principal string, after int64, limit int) ([]wire.GroupMessageView, error) {
	if err := p.app.groups.access.CanAccess(ctx, owner, id, principal, "read"); err != nil || principal == "" {
		return nil, ext.ErrGroupAccessDenied
	}
	if after < 0 {
		return nil, errInvalidArguments
	}
	if owner == principal {
		principal = ""
	}
	messages, _, err := p.app.groupReadMessages(ctx, groupCaller{Owner: owner, PrincipalID: principal}, id,
		groupMessageQuery{Min: uint64(after) + 1, Limit: limit, Ascending: true})
	return messages, err
}

var _ ext.GroupHumanPort = groupHumanPort{}
