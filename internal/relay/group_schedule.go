package relay

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/internal/stagedq"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

const groupDigestMaxRunes = 2400

func groupReasonRank(reason string) int {
	return slices.Index([]string{"", "broadcast", "nominate", "mention", "join", "minutes"}, reason)
}

func (a *App) groupLatestCost(sid string, existing groupCost) groupCost {
	group := a.groups
	group.membersMu.RLock()
	latest := group.costs[sid]
	group.membersMu.RUnlock()
	if latest.At.After(existing.At) {
		return latest
	}
	return existing
}

func (a *App) groupNewAsk(g *groupState, member groupMember, reason string, end uint64) groupAsk {
	now := time.Now().UTC()
	from := max(member.Cursor, g.Topic.StartedSeq-1)
	if reason == "join" {
		from = g.Topic.StartedSeq - 1
	}
	ask := groupAsk{ID: groupIDWithPrefix("ga_"), TopicID: g.Topic.ID, MemberID: member.ID, SessionID: member.SessionID,
		Reason: reason, State: "created", Round: g.Topic.Round, MaxRounds: g.Topic.MaxRounds, MaxChars: g.MaxChars,
		FromSeq: from, ToSeq: end, CreatedAt: now, UpdatedAt: now}
	member.Cost = a.groupLatestCost(member.SessionID, member.Cost)
	if !member.Cost.At.IsZero() {
		ask.OpenNative, ask.OpenCost = member.Cost.NativeID, &member.Cost.Micros
	}
	if previous := g.Asks[member.ID]; previous.ID != "" {
		g.PriorAsks = append(g.PriorAsks, previous)
	}
	member.PendingReason, member.PendingRound = "", 0
	g.Members[member.ID], g.Asks[member.ID] = member, ask
	return ask
}

func (a *App) groupScheduleAfterMessage(tx *groupTransaction, message groupMessage, targets []groupMember, reason string) []string {
	g := tx.state
	asked := make([]string, 0, len(targets))
	if len(targets) == 0 || g.Topic.State != "discussing" {
		return asked
	}
	if g.Topic.Round >= g.Topic.MaxRounds {
		g.Topic.State, g.Topic.PauseReason = "paused", "rounds"
		for _, m := range targets {
			m.PendingReason, m.PendingRound = reason, g.Topic.Round+1
			g.Members[m.ID] = m
		}
		groupSystem(tx, "paused_rounds", nil)
		g.RemoveStaged = append(g.RemoveStaged, groupWithdraw(tx, "rounds")...)
		return asked
	}
	g.Topic.Round++
	for _, m := range targets {
		m = g.Members[m.ID]
		if g.Asks[m.ID].open() {
			if groupReasonRank(reason) >= groupReasonRank(m.PendingReason) {
				m.PendingReason, m.PendingRound = reason, g.Topic.Round
				g.Members[m.ID] = m
			}
			continue
		}
		a.groupNewAsk(g, m, reason, message.Seq)
		asked = append(asked, m.ID)
	}
	return asked
}

func (a *App) groupSettle(tx *groupTransaction, ask groupAsk, status, failure string, reply uint64) ([]groupAsk, error) {
	g := tx.state
	now := time.Now().UTC()
	var remove []groupAsk
	if ask.State == "staged" && status != "withdrawn" {
		remove = append(remove, ask)
	}
	ask.State, ask.Failure, ask.ReplySeq, ask.DoneAt, ask.UpdatedAt = status, failure, reply, &now, now
	member := g.Members[ask.MemberID]
	if status == "answered" || status == "skipped" || status == "withdrawn" && failure == "merged" {
		member.Cursor = max(member.Cursor, ask.ToSeq)
	}
	member.Cost = a.groupLatestCost(member.SessionID, member.Cost)
	if ask.TopicID == g.Topic.ID && (status == "answered" || status == "skipped" || status == "failed") {
		ask.Usage = "none"
		if ask.OpenCost != nil && !member.Cost.At.IsZero() {
			ask.Usage = "statusline"
			openNative, _, _ := strings.Cut(ask.OpenNative, ".")
			lastNative, _, _ := strings.Cut(member.Cost.NativeID, ".")
			switch {
			case ask.OpenNative == member.Cost.NativeID:
				ask.Used = max(0, member.Cost.Micros-*ask.OpenCost)
			case openNative != lastNative:
				ask.Used = member.Cost.Micros
			}
			g.Topic.Used += ask.Used
		}
	}
	g.Asks[member.ID], g.Members[member.ID] = ask, member
	if g.Topic.State == "discussing" && g.Topic.Used >= g.Topic.Budget {
		g.Topic.State, g.Topic.PauseReason = "paused", "budget"
		groupSystem(tx, "paused_budget", nil)
		remove = append(remove, groupWithdraw(tx, "budget")...)
	}
	switch {
	case g.Topic.State == "ending" && ask.Reason == "minutes" && status == "failed" && g.Topic.Writer == member.ID:
		groupSystem(tx, "minutes_failed", map[string]string{"memberId": member.ID, "reason": failure})
	case g.Topic.State == "ending" && g.Topic.Writer == member.ID && member.PendingReason == "minutes":
		if err := a.groupNewMinutesAsk(tx, member); err != nil {
			return nil, err
		}
	case g.Topic.State == "discussing" && member.LeftAt == nil && member.PendingReason != "":
		a.groupNewAsk(g, member, member.PendingReason, g.NextSeq-1)
	}
	return remove, nil
}

func groupMessageName(g groupState, m groupMessage, loc agenttext.Locale) string {
	member := g.Members[m.AuthorMemberID]
	switch m.AuthorKind {
	case "member", "human":
		if member.DisplayName != "" {
			return member.DisplayName
		}
		if member.Name != "" {
			return member.Name
		}
		return m.AuthorMemberID
	case "owner":
		return agenttext.T(loc, "group.author.owner", nil)
	default:
		return agenttext.T(loc, "group.author.system", nil)
	}
}

func groupLocale(english bool) agenttext.Locale {
	if english {
		return agenttext.EN
	}
	return agenttext.ZH
}

func groupRenderMessage(g groupState, m groupMessage, english bool) string {
	loc := groupLocale(english)
	name := groupMessageName(g, m, loc)
	text := m.Text
	if m.Truncated {
		text += agenttext.T(loc, "group.message.full", agenttext.P{"link": groupFileLink(g.ID, m.FullPath, m.FullVersion)})
	}
	key := "group.message.line"
	if m.AuthorKind == "human" {
		key = "group.message.external"
	}
	return agenttext.T(loc, key, agenttext.P{"name": name, "text": text})
}

func groupRenderedDigest(g groupState, ask groupAsk, messages []groupMessage, limit int, english bool) string {
	var selected []string
	var omitted int
	used := 0
	for _, m := range messages {
		if m.AuthorMemberID == ask.MemberID {
			continue
		}
		line := groupRenderMessage(g, m, english)
		size := utf8.RuneCountInString(line) + 1
		if omitted > 0 || used+size > limit {
			omitted++
			continue
		}
		selected = append(selected, line)
		used += size
	}
	slices.Reverse(selected)
	if omitted > 0 {
		line := agenttext.T(groupLocale(english), "group.digest.earlier", agenttext.P{"count": omitted, "from": ask.FromSeq + 1, "to": ask.ToSeq})
		selected = append([]string{line}, selected...)
	}
	return strings.Join(selected, "\n")
}

func (a *App) groupDigestText(ctx context.Context, g groupState, ask groupAsk) (string, error) {
	english := a.agentLocaleOf(ask.SessionID) == agenttext.EN
	limit := 2400
	if ask.Reason == "join" {
		limit = 40
	}
	var messages []groupMessage
	if ask.ToSeq > ask.FromSeq {
		var err error
		messages, err = a.groups.store.messages(ctx, g.Owner, g.ID, groupMessageQuery{Min: ask.FromSeq + 1, Max: ask.ToSeq, Limit: limit})
		if err != nil {
			return "", err
		}
	}
	title := agenttext.T(groupLocale(english), "group.digest.head", agenttext.P{"name": g.Name, "topic": g.Topic.Title, "round": ask.Round, "max": ask.MaxRounds})
	body := groupRenderedDigest(g, ask, messages, groupDigestMaxRunes-320, english)
	instruction := groupPrompt(ask, english, g.Topic.Title)
	if ask.Reason == "join" {
		files, err := a.groups.store.files(ctx, g.Owner, g.ID, groupFileQuery{Limit: 11})
		if err != nil {
			return "", err
		}
		return groupJoinText(g, ask, body, files, english), nil
	}
	return groupJoinParts(title, body, instruction), nil
}

func groupPrompt(ask groupAsk, english bool, topic string) string {
	loc := groupLocale(english)
	switch ask.Reason {
	case "minutes":
		return agenttext.T(loc, "group.prompt.minutes", agenttext.P{"path": groupTopicPath(groupFolder("record"), topic)})
	case "broadcast":
		return agenttext.T(loc, "group.prompt.broadcast", agenttext.P{"max": ask.MaxChars})
	default:
		return agenttext.T(loc, "group.prompt.answer", agenttext.P{"max": ask.MaxChars})
	}
}

func groupJoinParts(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" {
			out = append(out, part)
		}
	}
	return strings.Join(out, "\n\n")
}

func groupJoinText(g groupState, ask groupAsk, body string, files []groupFile, english bool) string {
	loc := groupLocale(english)
	member := g.Members[ask.MemberID]
	head := agenttext.T(loc, "group.join.head", agenttext.P{"name": g.Name, "purpose": g.Purpose, "topic": g.Topic.Title, "round": ask.Round, "max": ask.MaxRounds})
	rules := agenttext.T(loc, "group.join.rules", agenttext.P{"max": ask.MaxChars})
	end := agenttext.T(loc, "group.join.end", nil)
	roleText, discussion, fileList := "", "", ""
	if member.Role != "" {
		roleText = agenttext.T(loc, "group.join.role", agenttext.P{"role": member.Role})
	}
	if body != "" {
		discussion = agenttext.T(loc, "group.join.recent", agenttext.P{"text": body})
	}
	if len(files) > 0 {
		lines := []string{agenttext.T(loc, "group.join.files", nil)}
		for _, f := range files[:min(len(files), 10)] {
			lines = append(lines, agenttext.T(loc, "group.join.file", agenttext.P{"path": f.Path, "version": f.Version}))
		}
		if len(files) > 10 {
			lines = append(lines, agenttext.T(loc, "group.join.files_more", nil))
		}
		fileList = strings.Join(lines, "\n")
	}
	return groupJoinParts(head, roleText, discussion, fileList, rules, end)
}

func (a *App) groupDispatchAsk(ctx context.Context, owner, id string, candidate groupAsk) {
	dispatchGate := &a.groups.dispatchGates[groupGateIndex(candidate.ID)]
	dispatchGate.Lock()
	defer dispatchGate.Unlock()
	g, err := a.groups.store.get(ctx, owner, id)
	if err != nil {
		return
	}
	ask := g.Asks[candidate.MemberID]
	if ask.ID != candidate.ID || ask.State != "created" {
		return
	}
	text, err := a.groupDigestText(ctx, g, ask)
	if err != nil {
		return
	}
	state, reason := "sent", ""
	origin := &wire.DeliveryOrigin{Kind: wire.OriginGroup}
	staged := false
	if !sessionMessageValid(text) {
		state, reason = "failed", "invalid_input"
	} else {
		var result stagedq.Outcome
		result, staged, err = a.admitQueuedSend(ctx, ask.SessionID, nil, stagedq.Message{
			ID: ask.deliveryID(), Text: text, Owner: owner, Source: "group", At: ask.CreatedAt.UnixMilli(),
		}, true, origin)
		switch {
		case err != nil:
			state, reason = "failed", err.Error()
		case staged && !result.OK:
			state, reason = "failed", result.Reason
		case staged:
			state = "staged"
		default:
			_, err = a.queueSessionDelivery(ctx, owner, ask.SessionID, ask.deliveryID(), text, "group", nil, deliveryOpts{WhenBusy: "queue", Origin: origin})
			if err != nil {
				state, reason = "failed", err.Error()
			}
		}
	}
	applied := false
	var removed []groupAsk
	updated, err := a.groupMutate(ctx, owner, id, func(tx *groupTransaction) error {
		current := tx.state.Asks[ask.MemberID]
		if current.ID != ask.ID || current.State != "created" {
			return nil
		}
		applied = true
		current.Dispatches++
		current.UpdatedAt = time.Now().UTC()
		if state == "failed" {
			var err error
			removed, err = a.groupSettle(tx, current, state, reason, 0)
			if err != nil {
				return err
			}
		} else {
			current.State = state
			tx.state.Asks[ask.MemberID] = current
		}
		tx.state.touch()
		return nil
	})
	if err == nil && !applied && staged && state == "staged" {
		a.groupRemoveStaged(ctx, []groupAsk{ask})
	}
	if err == nil && applied {
		a.groupRemoveStaged(ctx, removed)
		a.groupPublish(ctx, updated)
		a.groupEnqueue(groupWork{SessionID: ask.SessionID, DeliveryID: ask.deliveryID()})
	}
}
