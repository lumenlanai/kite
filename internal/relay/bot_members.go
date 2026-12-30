package relay

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

func (a *App) ensureBotMember(ctx context.Context, owner, groupID string, bot botRow) (string, error) {
	var id string
	state, err := a.groupMutate(ctx, owner, groupID, func(tx *groupTransaction) error {
		g := tx.state
		if g.Topic.State != "discussing" && g.Topic.State != "paused" {
			return errBotGroupNotMember
		}
		principal := "bot:" + bot.BotID
		for _, member := range g.Members {
			if member.Kind == "bot" && member.PrincipalID == principal {
				member.LeftAt = nil
				member.Name, member.DisplayName, member.MachineID = bot.Name, bot.Name, bot.MachineID
				g.Members[member.ID], id = member, member.ID
				g.touch()
				return nil
			}
		}
		id = groupIDWithPrefix("gm_")
		g.Members[id] = groupMember{ID: id, Kind: "bot", PrincipalID: principal, Name: bot.Name,
			DisplayName: bot.Name, MachineID: bot.MachineID, Agent: bot.Agent, JoinedAt: a.botNow()}
		g.touch()
		return nil
	})
	if errors.Is(err, errGroupNotFound) {
		err = errBotGroupNotMember
	}
	if err == nil {
		a.groupPublish(ctx, state)
	}
	return id, err
}

func (a *App) removeBotMember(ctx context.Context, owner, groupID, id string) error {
	if groupID == "" || id == "" {
		return nil
	}
	changed := false
	state, err := a.groupMutate(ctx, owner, groupID, func(tx *groupTransaction) error {
		m, ok := tx.state.Members[id]
		if ok && m.Kind == "bot" && m.LeftAt == nil {
			now := a.botNow()
			m.LeftAt = &now
			tx.state.Members[id] = m
			tx.state.touch()
			changed = true
		}
		return nil
	})
	if changed && err == nil {
		a.groupPublish(ctx, state)
	}
	if errors.Is(err, errGroupNotFound) {
		return nil
	}
	return err
}

func (a *App) groupBotMentions(tx *groupTransaction, author groupMember, mentions []string, message groupMessage) ([]botRunRow, error) {
	if a.bots == nil || !a.botsEnabled() || author.Kind == "bot" {
		return nil, nil
	}
	var bots []string
	for _, id := range mentions {
		member := tx.state.Members[id]
		if member.Kind == "bot" {
			bots = append(bots, strings.TrimPrefix(member.PrincipalID, "bot:"))
		}
	}
	slices.Sort(bots)
	var created []botRunRow
	for _, id := range bots {
		b, err := a.bots.get(tx.ctx, tx.state.Owner, id)
		if errors.Is(err, errBotNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(b.Triggers, func(t wire.BotTrigger) bool {
			return t.Kind == "event" && t.Event == "group_mention" && t.GroupID == tx.state.ID
		}) {
			continue
		}
		ref := tx.state.ID + ":" + strconv.FormatUint(message.Seq, 10)
		r := botNewRun(a.botNow(), "event", "gm:"+ref)
		r.Event, r.SourceRef = "group_mention", ref
		if !a.botMachineOnline(b.Owner, b.MachineID) {
			r.State, r.Reason = "missed", "machine_offline"
		}
		r, inserted, err := a.bots.insertRun(tx.ctx, tx.sql, b.Owner, b.BotID, r)
		if err != nil && !errors.Is(err, errBotNotFound) {
			return nil, err
		}
		if inserted {
			created = append(created, r)
		}
	}
	return created, nil
}

func (a *App) botEventText(ctx context.Context, r botRunRow) string {
	if r.Event == "group_mention" {
		groupID, rawSeq, ok := strings.Cut(r.SourceRef, ":")
		seq, err := strconv.ParseUint(rawSeq, 10, 64)
		if !ok || err != nil || seq == 0 {
			return ""
		}
		messages, err := a.groups.store.messages(ctx, r.Owner, groupID, groupMessageQuery{Min: seq, Max: seq, Limit: 1})
		if err == nil && len(messages) != 0 {
			return messages[0].Text
		}
		return ""
	}
	if a.agentEvents != nil {
		_, suffix, ok := strings.Cut(r.SlotKey, "ev:")
		if cursor, err := strconv.ParseUint(suffix, 10, 64); ok && err == nil && cursor > 0 {
			events, err := a.readBotEvents(ctx, r.Owner, cursor-1, 1)
			if err == nil && len(events) != 0 && events[0].Cursor == cursor {
				return string(events[0].Payload)
			}
		}
	}
	return ""
}
