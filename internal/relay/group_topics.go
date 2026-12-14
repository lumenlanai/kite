package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) groupControl(ctx context.Context, who groupCaller, id string, in groupControlInput) (groupState, error) {
	state, err := a.groupMutate(ctx, who.Owner, id, func(tx *groupTransaction) error {
		g := tx.state
		if _, err := groupAuthorize(*g, who, "control"); err != nil {
			return err
		}
		if in.MaxChars < 0 || in.MaxChars > 2400 || in.MaxRounds < 0 {
			return errInvalidArguments
		}
		budget, err := groupBudget(in.BudgetUsd, g.Topic.Budget)
		if err != nil {
			return err
		}
		switch in.Op {
		case "set_can_invite", "set_moderator":
			member := g.Members[in.MemberID]
			if in.Op == "set_moderator" && in.MemberID == "" {
				g.Moderator = ""
				break
			}
			if member.ID == "" || member.LeftAt != nil || member.Kind != "agent" {
				return errGroupMemberRequired
			}
			if in.Op == "set_moderator" {
				g.Moderator = member.ID
			} else {
				member.CanInvite = in.Allow
				g.Members[member.ID] = member
				groupSystem(tx, "invite_allowed", map[string]string{"memberId": member.ID, "allow": strconv.FormatBool(in.Allow)})
			}
		case "pause":
			if g.Topic.State != "discussing" {
				return errGroupTopicNotOpen
			}
			g.Topic.State, g.Topic.PauseReason = "paused", "owner"
			g.RemoveStaged = append(g.RemoveStaged, groupWithdraw(tx, "owner")...)
			groupSystem(tx, "paused_owner", nil)
		case "resume", "set_rules":
			if g.Topic.State != "discussing" && g.Topic.State != "paused" {
				return errGroupTopicNotOpen
			}
			if in.MaxChars > 0 {
				g.MaxChars = in.MaxChars
			}
			if in.MaxRounds > 0 {
				g.Topic.MaxRounds = in.MaxRounds
				g.MaxRounds = in.MaxRounds
			}
			g.Topic.Budget = budget
			g.Budget = budget
			if in.Op == "resume" {
				if g.Topic.State != "paused" {
					return errGroupTopicNotOpen
				}
				if g.Topic.Used >= g.Topic.Budget || g.Topic.PauseReason == "rounds" && g.Topic.Round >= g.Topic.MaxRounds {
					return errGroupTopicLimit
				}
				g.Topic.State, g.Topic.PauseReason = "discussing", ""
				groupSystem(tx, "resumed", nil)
				a.groupAdvanceTurn(tx)
			}
		case "nominate":
			if g.Topic.State != "discussing" {
				return errGroupTopicNotOpen
			}
			member := g.Members[in.MemberID]
			if member.ID == "" || member.LeftAt != nil || member.Kind != "agent" || member.JoinState != "" {
				return errGroupMemberRequired
			}
			if a.groupMemberEnded(member) {
				return errGroupSession
			}
			groupSystem(tx, "nominate", map[string]string{"memberId": member.ID})
			a.groupScheduleAfterMessage(tx, []groupMember{member}, "nominate")
		default:
			return errInvalidArguments
		}
		g.touch()
		return nil
	})
	if err == nil {
		a.groupStateChanged(ctx, state)
	}
	return state, err
}

func (a *App) groupStartTopic(ctx context.Context, who groupCaller, id, title string, maxRounds int, budgetUsd *float64) (groupState, error) {
	title = groupSanitizeText(title)
	if !groupRuneRange(title, 1, 120) || maxRounds < 0 {
		return groupState{}, errInvalidArguments
	}
	if err := scanDossierText(title); err != nil {
		return groupState{}, err
	}
	state, err := a.groupMutate(ctx, who.Owner, id, func(tx *groupTransaction) error {
		g := tx.state
		if _, err := groupAuthorize(*g, who, "control"); err != nil {
			return err
		}
		if g.Topic.State != "ended" {
			return errGroupTopicOpen
		}
		budget, err := groupBudget(budgetUsd, g.Budget)
		if err != nil {
			return err
		}
		if maxRounds == 0 {
			maxRounds = g.MaxRounds
		}
		a.groupOpenTopic(tx, title, maxRounds, budget)
		g.touch()
		return nil
	})
	if err == nil {
		a.groupStateChanged(ctx, state)
	}
	return state, err
}

func (a *App) groupEndTopic(ctx context.Context, who groupCaller, id, writer, memberID string) (groupState, error) {
	state, err := a.groupMutate(ctx, who.Owner, id, func(tx *groupTransaction) error {
		g := tx.state
		if _, err := groupAuthorize(*g, who, "control"); err != nil {
			return err
		}
		if g.Topic.State == "ended" || g.Topic.State == "" {
			return errGroupTopicNotOpen
		}
		member := g.Members[memberID]
		if writer != "owner" && (member.ID == "" || member.LeftAt != nil || member.Kind != "agent" || member.JoinState != "") {
			return errGroupMemberRequired
		}
		if writer != "owner" && a.groupMemberEnded(member) {
			return errGroupSession
		}
		g.RemoveStaged = append(g.RemoveStaged, groupWithdraw(tx, "ending")...)
		for id, m := range g.Members {
			m.PendingReason, m.PendingRound = "", 0
			g.Members[id] = m
			ask := g.Asks[id]
			if ask.Reason == "minutes" && (ask.State == "created" || ask.State == "staged") {
				if ask.State == "staged" {
					g.RemoveStaged = append(g.RemoveStaged, ask)
				}
				now := time.Now().UTC()
				ask.State, ask.Failure, ask.DoneAt, ask.UpdatedAt = "withdrawn", "writer_changed", &now, now
				g.Asks[id] = ask
			}
		}
		g.Topic.State, g.Topic.PauseReason, g.Topic.Writer = "ending", "", ""
		if writer != "owner" {
			g.Topic.Writer = member.ID
			member = g.Members[member.ID]
			member.PendingReason = "minutes"
			g.Members[member.ID] = member
			if !g.Asks[member.ID].open() {
				if err := a.groupNewMinutesAsk(tx, member); err != nil {
					return err
				}
			}
		}
		groupSystem(tx, "minutes_writer", map[string]string{"memberId": g.Topic.Writer})
		g.touch()
		return nil
	})
	if err == nil {
		a.groupStateChanged(ctx, state)
	}
	return state, err
}

func groupTopicPath(folder, title string) string {
	title = strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || unicode.IsControl(r) {
			return '_'
		}
		return r
	}, title)
	runes := []rune(title)
	return folder + "/" + string(runes[:min(len(runes), 100)]) + ".md"
}

func (a *App) groupNewMinutesAsk(tx *groupTransaction, member groupMember) error {
	g := tx.state
	messages, err := tx.messages(groupMessageQuery{Min: g.Topic.StartedSeq, Limit: 10000, Ascending: true})
	if err != nil {
		return err
	}
	var body strings.Builder
	fmt.Fprintf(&body, "# %s\n\n", g.Topic.Title)
	for _, m := range messages {
		fmt.Fprintf(&body, "%s\n\n", groupRenderMessage(*g, m, false))
	}
	if _, err := a.groupWriteFile(tx, groupTopicPath(groupFolder("record"), g.Topic.Title), body.String(), "system", "", nil, true); err != nil {
		return err
	}
	a.groupNewAsk(g, member, "minutes", g.NextSeq-1)
	return nil
}

func (a *App) groupSubmitMinutes(ctx context.Context, who groupCaller, id, topicID, markdown string) (groupState, error) {
	markdown, err := checkedGroupText(markdown, 2<<20)
	if err != nil {
		return groupState{}, err
	}
	state, err := a.groupMutate(ctx, who.Owner, id, func(tx *groupTransaction) error {
		g := tx.state
		member, err := groupAuthorize(*g, who, "minutes")
		if err != nil {
			return err
		}
		if member.Kind == "agent" && member.Name == "" {
			return errGroupNicknameRequired
		}
		if topicID != "" && g.Topic.ID != topicID || g.Topic.State != "ending" {
			return errGroupTopicNotOpen
		}
		if err := a.groupCommitMinutes(tx, member.ID, markdown); err != nil {
			return err
		}
		if ask := g.Asks[g.Topic.Writer]; ask.open() && ask.Reason == "minutes" {
			removed, err := a.groupSettle(tx, ask, "answered", "", g.Topic.MinutesSeq)
			if err != nil {
				return err
			}
			g.RemoveStaged = append(g.RemoveStaged, removed...)
		}
		g.touch()
		return nil
	})
	if err == nil {
		a.groupStateChanged(ctx, state)
	}
	return state, err
}

func (a *App) groupCommitMinutes(tx *groupTransaction, memberID, body string) error {
	g := tx.state
	writer := "owner"
	if memberID != "" {
		writer = "member"
	}
	file, err := a.groupWriteFile(tx, groupTopicPath(groupFolder("minutes"), g.Topic.Title), body, writer, memberID, nil, true)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	msg := tx.appendMessage(groupMessage{GroupMessageView: wire.GroupMessageView{
		Kind: "minutes", AuthorKind: writer, AuthorMemberID: memberID,
		Minutes: &wire.GroupMinutesView{Path: file.Path, Version: file.Version, Summary: groupMinutesSummary(body)},
	}})
	g.Topic.State, g.Topic.EndedAt = "ended", &now
	for id, member := range g.Members {
		if member.LeftAt == nil && member.Kind == "agent" && member.Start.MachineID != "" {
			member.Start.ClosePending = true
			g.Members[id] = member
		}
	}
	g.Topic.MinutesPath, g.Topic.MinutesVersion, g.Topic.MinutesSeq = file.Path, file.Version, msg.Seq
	return nil
}

func groupMinutesSummary(markdown string) []string {
	lines := strings.Split(markdown, "\n")
	section := func(headings ...string) ([]string, bool) {
		for i, line := range lines {
			if !slicesContainsString(headings, strings.TrimSpace(line)) {
				continue
			}
			end := i + 1
			for end < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[end]), "## ") {
				end++
			}
			return lines[i+1 : end], true
		}
		return nil, false
	}
	summary, found := section(agenttext.T(agenttext.ZH, "group.minutes.heading.summary", nil), agenttext.T(agenttext.EN, "group.minutes.heading.summary", nil))
	if !found {
		summary, found = section(agenttext.T(agenttext.ZH, "group.minutes.heading.conclusions", nil), agenttext.T(agenttext.EN, "group.minutes.heading.conclusions", nil))
	}
	if !found {
		var body []string
		for _, line := range lines {
			if text := strings.TrimSpace(line); text != "" && !strings.HasPrefix(text, "#") {
				body = append(body, text)
			}
		}
		runes := []rune(strings.Join(body, " "))
		if len(runes) == 0 {
			return []string{}
		}
		return []string{string(runes[:min(150, len(runes))])}
	}
	out := make([]string, 0, 5)
	remaining := 150
	for _, line := range summary {
		line = strings.TrimSpace(line)
		for _, prefix := range []string{"- ", "* ", "1. "} {
			line = strings.TrimPrefix(line, prefix)
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if remaining == 0 {
			last := []rune(out[len(out)-1])
			out[len(out)-1] = string(last[:len(last)-1]) + "…"
			break
		}
		size := utf8.RuneCountInString(line)
		truncated := size > remaining
		if truncated {
			line = string([]rune(line)[:remaining-1]) + "…"
		}
		out = append(out, line)
		remaining -= min(size, remaining)
		if len(out) == 5 || truncated {
			break
		}
	}
	return out
}

func slicesContainsString(items []string, wanted string) bool {
	for _, item := range items {
		if item == wanted {
			return true
		}
	}
	return false
}

func (a *App) groupMinutesDoc(ctx context.Context, who groupCaller, id, tid string) (groupState, groupTopic, string, error) {
	g, err := a.groups.store.get(ctx, who.Owner, id)
	if err != nil {
		return g, groupTopic{}, "", err
	}
	if _, err := groupAuthorize(g, who, "control"); err != nil {
		return g, groupTopic{}, "", err
	}
	topic, err := a.groups.store.topic(ctx, who.Owner, id, tid)
	if err != nil {
		return g, topic, "", err
	}
	if topic.State != "ended" || topic.MinutesPath == "" || topic.MinutesVersion < 1 {
		return g, topic, "", errGroupMinutesMissing
	}
	files, err := a.groups.store.files(ctx, who.Owner, id, groupFileQuery{Path: topic.MinutesPath, Version: topic.MinutesVersion, Limit: 1})
	if err != nil {
		return g, topic, "", err
	}
	if len(files) == 0 {
		return g, topic, "", errGroupMinutesMissing
	}
	body, err := a.groupObjects.readMarkdown(ctx, files[0].Key, files[0].Sha256)
	return g, topic, body, err
}

func groupDerivedID(prefix, id string) string {
	sum := sha256.Sum256([]byte(id))
	return prefix + hex.EncodeToString(sum[:12])
}

func (a *App) groupToDraft(ctx context.Context, who groupCaller, id, tid, codename string) (map[string]any, error) {
	g, topic, body, err := a.groupMinutesDoc(ctx, who, id, tid)
	if err != nil {
		return nil, err
	}
	taskID := groupDerivedID("tk_", topic.ID)
	unlock := a.groupGate(id)
	defer unlock()
	task, found, err := a.tasks.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if !found {
		link := groupFileLink(g.ID, topic.MinutesPath, topic.MinutesVersion)
		goal := body + "\n\n[" + agenttext.T(agenttext.ZH, "group.minutes.link", nil) + "](" + link + ")\n"
		_, err = a.createActionDraft(ctx, who.Owner, dossierActor{Kind: dossierActorUser}, createDraftInput{TaskID: taskID, Codename: codename, Brief: topic.Title, Goal: goal})
		task, found, _ = a.tasks.GetTask(ctx, taskID)
		if err != nil && !found {
			return nil, err
		}
	}
	if !found || task.Owner != who.Owner {
		return nil, errGroupNotFound
	}
	return map[string]any{"actionId": taskID, "codename": task.Codename, "link": "kite-action://" + taskID}, nil
}

func (a *App) groupToPlan(ctx context.Context, who groupCaller, id, tid, project, title string) (map[string]any, error) {
	_, topic, body, err := a.groupMinutesDoc(ctx, who, id, tid)
	if err != nil {
		return nil, err
	}
	receipt, err := a.projectPlans().SavePlan(ctx, who.Owner, ext.PlanWrite{
		PlanID: groupDerivedID("pp_", topic.ID), Project: project, Title: title, Markdown: body,
		SourceKind: "group_topic", SourceRef: topic.ID,
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"planId": receipt.PlanID, "version": receipt.Version, "link": projectPlanLink(receipt)}, nil
}
