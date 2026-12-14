package relay

import (
	"context"
	"slices"
	"strings"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) groupMemberView(ctx context.Context, g groupState, m groupMember) wire.GroupMemberView {
	v := wire.GroupMemberView{MemberID: m.ID, Kind: m.Kind, DisplayName: m.DisplayName, SessionID: m.SessionID,
		MachineID: m.MachineID, Name: m.Name, Agent: m.Agent, Vendor: m.Vendor, Role: m.Role, CanInvite: m.CanInvite,
		JoinState: m.JoinState, JoinFailCode: m.JoinFail, PendingReason: m.PendingReason, JoinedAt: m.JoinedAt}
	if m.Kind == "human" {
		v.State = "external"
		v.Name = m.DisplayName
		return v
	}
	if m.Kind == "bot" {
		v.State = "idle"
		v.BotID = strings.TrimPrefix(m.PrincipalID, "bot:")
		return v
	}
	v.CreatedForGroup = m.Kind == "agent" && m.Start.MachineID != ""
	session, ok := a.sessions.Get(m.SessionID)
	v.Ended = m.Kind == "agent" && (m.Start.ClosePending || m.SessionID != "" && (!ok || session.EndedAt != nil))
	if ok {
		session = applySessionModelView(session)
		v.Model, v.Effort = session.Model, session.Effort
	}
	v.Offline = !a.hub.DaemonOnline(m.MachineID)
	ask := g.Asks[m.ID]
	switch {
	case m.JoinState == "starting" || ask.Reason == "join" && ask.open():
		v.State = "joining"
	case m.JoinState == "failed":
		v.State = "join_failed"
	case g.Topic.State == "ending" && g.Topic.Writer == m.ID:
		v.State = "writing_minutes"
	case g.Topic.State == "ending" || g.Topic.State == "ended":
		v.State = "idle"
	case g.Topic.State == "paused" && ask.State != "delivered":
		v.State = "paused"
	case ask.State == "delivered":
		v.State = "thinking"
	case ask.open():
		v.State = "queued"
	case ask.State == "failed":
		v.State = "failed"
	case ask.State == "skipped":
		v.State = "skipped"
	default:
		v.State = "read"
	}
	if v.State == "queued" || v.State == "thinking" || v.State == "failed" {
		v.WaitingSince = &ask.CreatedAt
		v.DeliveryState, v.DeliveryReason = ask.State, ask.Failure
		if ask.State == "staged" {
			if list, err := a.staged.snapshot(ctx, m.SessionID); err == nil && list.Mode == wire.StagedModeHeld {
				v.DeliveryReason = "held"
			}
		} else if d, err := a.deliveries.lookup(ctx, g.Owner, m.SessionID, ask.deliveryID()); err == nil {
			v.DeliveryState, v.DeliveryReason = d.State, publicDeliveryReason(d.Reason)
		}
	}
	return v
}

func (a *App) groupTopicView(g groupState) wire.GroupTopicView {
	t := g.Topic
	v := wire.GroupTopicView{TopicID: t.ID, Title: t.Title, State: t.State, PauseReason: t.PauseReason, Round: t.Round, MaxRounds: t.MaxRounds,
		BudgetUsd: float64(t.Budget) / 1e6, UsedUsd: float64(t.Used) / 1e6, UsageMode: "rounds_only",
		WriterMemberID: t.Writer, DraftActionID: t.DraftID, PlanDocURL: t.PlanLink, StartedAt: t.CreatedAt, EndedAt: t.EndedAt}
	var agent, reported int
	for _, member := range g.Members {
		if member.LeftAt == nil && member.Kind == "agent" {
			agent++
			if !a.groupLatestCost(member.SessionID, member.Cost).At.IsZero() {
				reported++
			}
		}
	}
	if a.actionUsageSummaryEnabledUS() && reported > 0 {
		v.UsageMode = "partial"
		if reported == agent {
			v.UsageMode = "full"
		}
	}
	if t.MinutesPath != "" {
		v.MinutesLink = groupFileLink(g.ID, t.MinutesPath, t.MinutesVersion)
	}
	return v
}

func (a *App) groupView(ctx context.Context, g groupState) wire.GroupView {
	out := wire.GroupView{GroupID: g.ID, Name: g.Name, Purpose: g.Purpose, MaxChars: g.MaxChars,
		ModeratorMemberID: g.Moderator, NextSeq: g.NextSeq, Rev: g.Rev, CreatedAt: g.CreatedAt, LatestAt: g.UpdatedAt,
		Members: make([]wire.GroupMemberView, 0, len(g.Members))}
	var members []groupMember
	for _, m := range g.Members {
		if m.LeftAt == nil {
			members = append(members, m)
		}
	}
	slices.SortFunc(members, groupMemberOrder)
	for _, m := range members {
		out.Members = append(out.Members, a.groupMemberView(ctx, g, m))
	}
	if g.Topic.ID != "" {
		topic := a.groupTopicView(g)
		out.Topic = &topic
	}
	if g.Topic.MinutesSeq > 0 {
		rows, err := a.groups.store.messages(ctx, g.Owner, g.ID, groupMessageQuery{Min: g.Topic.MinutesSeq, Max: g.Topic.MinutesSeq, Limit: 1})
		if err == nil && len(rows) == 1 && rows[0].Minutes != nil {
			out.LatestMinutes = &wire.GroupLatestMinutesView{GroupMinutesView: *rows[0].Minutes, TopicID: g.Topic.ID, Title: g.Topic.Title}
		}
	}
	return out
}

func groupMessageView(id string, m groupMessage) wire.GroupMessageView {
	v := m.GroupMessageView
	if m.FullPath != "" {
		v.FullLink = groupFileLink(id, m.FullPath, m.FullVersion)
	}
	return v
}

func (a *App) broadcastGroupEvent(owner string, event wire.GroupEvent) {
	frame, err := wire.NewFrame(wire.TypeGroupEvent, event)
	if err == nil {
		a.hub.BroadcastFilteredConn(frame, func(c *wsConn) bool {
			return c.actor == owner && c.groupsCap && c.userWeb
		})
	}
}

func (a *App) groupPublish(ctx context.Context, g groupState) {
	groups := a.groups
	groups.waitMu.Lock()
	close(groups.changed)
	groups.changed = make(chan struct{})
	groups.waitMu.Unlock()
	view := a.groupView(ctx, g)
	a.broadcastGroupEvent(g.Owner, wire.GroupEvent{GroupID: g.ID, Rev: g.Rev, Kind: "group", Group: &view})
	for _, m := range g.Messages {
		msg := groupMessageView(g.ID, m)
		a.broadcastGroupEvent(g.Owner, wire.GroupEvent{GroupID: g.ID, Rev: g.Rev, Kind: "message", Message: &msg})
	}
	for _, member := range view.Members {
		a.broadcastGroupEvent(g.Owner, wire.GroupEvent{GroupID: g.ID, Rev: g.Rev, Kind: "member", Member: &member})
	}
	for _, f := range g.Files {
		a.broadcastGroupEvent(g.Owner, wire.GroupEvent{GroupID: g.ID, Rev: g.Rev, Kind: "file", File: &f.GroupFileView})
	}
}

func (a *App) groupStateChanged(ctx context.Context, g groupState) {
	a.groups.membersMu.Lock()
	for _, m := range g.Members {
		if m.SessionID != "" && m.LeftAt == nil {
			a.groups.sessions[m.SessionID] = true
		}
	}
	a.groups.membersMu.Unlock()
	a.groupRemoveStaged(ctx, g.RemoveStaged)
	a.groupPublish(ctx, g)
	for _, member := range g.Members {
		if member.Start.ClosePending && member.SessionID != "" && member.LeftAt == nil {
			go func(m groupMember) {
				closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				defer cancel()
				a.groupCloseMember(closeCtx, g.Owner, m)
			}(member)
		}
	}
	for _, ask := range g.Asks {
		if ask.State == "created" {
			a.groupDispatchAsk(ctx, g.Owner, g.ID, ask)
		}
	}
}

func (a *App) groupCloseMember(ctx context.Context, owner string, member groupMember) {
	session, found := a.sessions.Get(member.SessionID)
	if found && session.EndedAt == nil && session.Running && a.hub.DaemonOnline(session.MachineID) {
		if _, _, pending := a.closeSettleState(session.ID); !pending {
			_, _, _ = a.executeSessionControl(ctx, owner, sessiontools.Close, sessionToolArgs{SessionID: session.ID})
		}
	}
}
