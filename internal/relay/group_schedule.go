package relay

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/stagedq"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

const groupDigestMaxRunes = 16000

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

func (a *App) groupScheduleAfterMessage(tx *groupTransaction, targets []groupMember, reason string) {
	g := tx.state
	if len(targets) == 0 || g.Topic.State != "discussing" {
		return
	}
	round := g.Topic.Round + 1
	for _, target := range targets {
		m := g.Members[target.ID]
		if m.PendingReason != "" && (m.PendingRound < round ||
			m.PendingRound == round && groupReasonRank(m.PendingReason) >= groupReasonRank(reason)) {
			continue
		}
		m.PendingReason, m.PendingRound = reason, round
		g.Members[m.ID] = m
	}
	a.groupAdvanceTurn(tx)
}

func (a *App) groupAdvanceTurn(tx *groupTransaction) {
	g := tx.state
	if g.Topic.State != "discussing" {
		return
	}
	for _, ask := range g.Asks {
		if ask.open() && ask.Reason != "join" && ask.Reason != "minutes" {
			return
		}
	}

	var next groupMember
	for id, m := range g.Members {
		if m.PendingReason == "" {
			continue
		}
		if m.LeftAt != nil || m.Kind != "agent" || m.JoinState == "failed" || a.groupMemberEnded(m) {
			m.PendingReason, m.PendingRound = "", 0
			g.Members[id] = m
			g.touch()
			continue
		}
		if next.ID == "" || m.PendingRound < next.PendingRound ||
			m.PendingRound == next.PendingRound && groupMemberOrder(m, next) < 0 {
			next = m
		}
	}
	if next.ID == "" {
		return
	}
	if next.PendingRound > g.Topic.Round {
		if g.Topic.Round >= g.Topic.MaxRounds {
			g.Topic.State, g.Topic.PauseReason = "paused", "rounds"
			groupSystem(tx, "paused_rounds", nil)
			g.RemoveStaged = append(g.RemoveStaged, groupWithdraw(tx, "rounds")...)
			g.touch()
			return
		}
		g.Topic.Round = next.PendingRound
		g.touch()
	}
	if next.JoinState == "starting" || g.Asks[next.ID].open() {
		return
	}
	a.groupNewAsk(g, next, next.PendingReason, g.NextSeq-1)
	g.touch()
}

func (a *App) groupSettle(tx *groupTransaction, ask groupAsk, status, failure string, reply uint64) ([]groupAsk, error) {
	g := tx.state
	current := g.Asks[ask.MemberID]
	if current.ID != ask.ID || !current.open() {
		return nil, nil
	}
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
	}
	a.groupAdvanceTurn(tx)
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
		return ""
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
	if name == "" {
		return text
	}
	key := "group.message.line"
	if m.AuthorKind == "human" {
		key = "group.message.external"
	}
	return agenttext.T(loc, key, agenttext.P{"name": name, "text": text})
}

func groupRenderedDigest(g groupState, ask groupAsk, messages []groupMessage, runeLimit, byteLimit int, english bool) string {
	const omittedReserve = 256
	replies := make(map[uint64]bool)
	for _, earlier := range g.Asks {
		if earlier.TopicID == ask.TopicID && earlier.Round == ask.Round {
			replies[earlier.ReplySeq] = true
		}
	}
	type entry struct {
		line     string
		seq      uint64
		priority int
	}
	lines := make([]entry, 0, len(messages))
	for _, m := range messages {
		if m.AuthorMemberID == ask.MemberID {
			continue
		}
		priority := 2
		switch {
		case m.Seq == ask.ToSeq, m.Kind == "system" && (m.Text == "topic_start" ||
			m.Text == "nominate" && m.Meta["memberId"] == ask.MemberID), m.ToAll, slices.Contains(m.Mentions, ask.MemberID):
			priority = 0
		case replies[m.Seq], m.Kind == "system", m.AuthorKind == "owner" || m.AuthorMemberID != "" && m.AuthorMemberID == g.Moderator:
			priority = 1
		}
		lines = append(lines, entry{groupRenderMessage(g, m, english), m.Seq, priority})
	}
	slices.SortStableFunc(lines, func(x, y entry) int { return x.priority - y.priority })
	selected := make([]entry, 0, len(lines))
	omitted := ask.ToSeq - ask.FromSeq - uint64(len(messages))
	runeLimit -= omittedReserve
	byteLimit -= omittedReserve
	for _, item := range lines {
		size := utf8.RuneCountInString(item.line) + 1
		bytes := len(item.line) + 1
		if size > runeLimit || bytes > byteLimit {
			omitted++
			continue
		}
		selected = append(selected, item)
		runeLimit -= size
		byteLimit -= bytes
	}
	slices.SortFunc(selected, func(x, y entry) int { return cmp.Compare(x.seq, y.seq) })
	out := make([]string, 0, len(selected)+1)
	if omitted > 0 {
		out = append(out, agenttext.T(groupLocale(english), "group.digest.earlier",
			agenttext.P{"count": omitted, "from": ask.FromSeq + 1, "to": ask.ToSeq}))
	}
	for _, item := range selected {
		out = append(out, item.line)
	}
	return strings.Join(out, "\n")
}

func (a *App) groupDigestText(ctx context.Context, g groupState, ask groupAsk) (string, error) {
	loc := a.agentLocaleOf(ask.SessionID)
	english := loc == agenttext.EN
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
	nickname := ""
	member := g.Members[ask.MemberID]
	if member.Name == "" {
		nickname = agenttext.T(loc, "group.prompt.nickname", agenttext.P{"groupId": g.ID})
	}
	opening := ask.Reason != "join" && ask.Reason != "minutes" && member.Cursor < g.Topic.StartedSeq
	instruction := groupPrompt(g, ask, loc, opening)
	title := agenttext.T(loc, "group.digest.head", agenttext.P{"name": g.Name, "topic": g.Topic.Title, "round": ask.Round, "max": ask.MaxRounds})
	format := func(body string) string { return groupJoinParts(nickname, title, body, instruction) }
	if opening || ask.Reason == "join" {
		files, err := a.groups.store.files(ctx, g.Owner, g.ID, groupFileQuery{Limit: 11})
		if err != nil {
			return "", err
		}
		format = func(body string) string {
			return groupJoinParts(nickname, groupJoinText(g, ask, body, files, loc, instruction))
		}
	}
	base := format("")
	if opening || ask.Reason == "join" {
		base = format(" ") // Include the localized recent-discussion heading in the budget.
	}
	body := groupRenderedDigest(g, ask, messages, groupDigestMaxRunes-utf8.RuneCountInString(base)-4, (64<<10)-len(base)-4, english)
	return format(body), nil
}

func groupPrompt(g groupState, ask groupAsk, loc agenttext.Locale, opening bool) string {
	params := agenttext.P{"groupId": g.ID, "topicId": ask.TopicID, "max": ask.MaxChars}
	key := "group.prompt.answer"
	switch {
	case ask.Reason == "minutes":
		params["path"] = groupTopicPath(groupFolder("record"), g.Topic.Title)
		return agenttext.T(loc, "group.prompt.minutes", params)
	case ask.Reason == "join":
		return groupJoinParts(agenttext.T(loc, "group.join.rules", params), agenttext.T(loc, "group.join.end", params))
	case opening:
		key = "group.prompt.opening"
	case ask.Reason == "broadcast":
		key = "group.prompt.broadcast"
	}
	return groupJoinParts(agenttext.T(loc, key, params), agenttext.T(loc, "group.prompt.reply", params),
		agenttext.T(loc, "group.prompt.pass", params))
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

func groupJoinText(g groupState, ask groupAsk, body string, files []groupFile, loc agenttext.Locale, instruction string) string {
	member := g.Members[ask.MemberID]
	headKey := "group.join.head"
	if ask.Reason != "join" {
		headKey = "group.opening.head"
	}
	head := agenttext.T(loc, headKey, agenttext.P{"name": g.Name, "purpose": g.Purpose, "topic": g.Topic.Title, "round": ask.Round, "max": ask.MaxRounds})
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
	return groupJoinParts(head, roleText, discussion, fileList, instruction)
}

func (a *App) groupDispatchAsk(ctx context.Context, owner, id string, candidate groupAsk) {
	dispatchGate := &a.groups.dispatchGates[groupGateIndex(candidate.ID)]
	dispatchGate.Lock()
	locked := true
	defer func() {
		if locked {
			dispatchGate.Unlock()
		}
	}()
	g, err := a.groups.store.get(ctx, owner, id)
	if err != nil {
		return
	}
	ask := g.Asks[candidate.MemberID]
	if ask.ID != candidate.ID || ask.State != "created" {
		return
	}
	state, reason := "sent", ""
	origin := &wire.DeliveryOrigin{Kind: wire.OriginGroup}
	staged := false
	if a.hasTeamPolicy() && !a.teamPolicy().TeamMemberActive(ctx, owner) {
		// 归属人停用期间不派问；先清掉可能半提交残留的同编号 waiting 暂存项，失败则保持 created 等下一轮重试。
		if err := a.removeGroupStagedAsk(ctx, ask); err != nil {
			a.log.Warn("group: 清理停用成员旧暂存项失败，稍后重试", zap.String("ask", ask.ID), zap.Error(err))
			return
		}
		state, reason = "failed", "member_disabled"
	} else if text, derr := a.groupDigestText(ctx, g, ask); derr != nil {
		return
	} else if !sessionMessageValid(text) {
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
		dispatchGate.Unlock()
		locked = false
		if state == "failed" {
			for _, next := range updated.Asks {
				if next.State == "created" {
					a.groupStateChanged(ctx, updated)
					return
				}
			}
		}
		a.groupPublish(ctx, updated)
		a.groupEnqueue(groupWork{SessionID: ask.SessionID, DeliveryID: ask.deliveryID()})
	}
}
