package relay

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/stagedq"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

type groupService struct {
	dispatchGates [64]sync.Mutex
	store         *groupStore
	access        ext.GroupAccess
	gates         [64]sync.Mutex
	work          chan groupWork
	dropped       atomic.Uint64
	membersMu     sync.RWMutex
	sessions      map[string]bool
	costs         map[string]groupCost
	joinSeen      map[string]time.Time
	waitMu        sync.Mutex
	changed       chan struct{}
}

type groupWork struct {
	SessionID, DeliveryID, Generation string
}

func newGroupService(pg *MySQLStore, plugins []ext.RelayPlugin) *groupService {
	g := &groupService{
		store: newGroupStore(pg), access: builtinGroupAccess{}, work: make(chan groupWork, 256),
		sessions: make(map[string]bool), costs: make(map[string]groupCost), changed: make(chan struct{}),
		joinSeen: make(map[string]time.Time),
	}
	for _, plugin := range plugins {
		if p, ok := plugin.(ext.GroupAccessProvider); ok {
			if access := p.GroupAccess(); access != nil {
				g.access = access
				break
			}
		}
	}
	return g
}

func (a *App) groupGate(id string) func() {
	gate := &a.groups.gates[groupGateIndex(id)]
	gate.Lock()
	return gate.Unlock
}

func groupGateIndex(id string) uint64 {
	var hash uint64 = 14695981039346656037
	for i := range len(id) {
		hash = (hash ^ uint64(id[i])) * 1099511628211
	}
	return hash % 64
}

type groupCaller struct {
	Owner, SessionID, PrincipalID string
	FrozenStarts                  bool
	FrozenRetries                 map[string]groupMemberStart
}

type groupMembersRequest struct {
	New  []groupMemberStart `json:"new"`
	Pick []string           `json:"pick"`
}

type groupCreateInput struct {
	Name               string              `json:"name"`
	Topic              string              `json:"topic"`
	Purpose            string              `json:"purpose"`
	Members            groupMembersRequest `json:"members"`
	MaxChars           int                 `json:"maxChars"`
	MaxRounds          int                 `json:"maxRounds"`
	BudgetUsd          *float64            `json:"budgetUsd"`
	IdempotencyKey     string              `json:"idempotencyKey"`
	ModeratorSessionID string              `json:"moderatorSessionId"`
}

type groupSayInput struct {
	Text           string   `json:"text"`
	Mentions       []string `json:"mentions"`
	ToAll          bool     `json:"toAll"`
	IdempotencyKey string   `json:"idempotencyKey"`
}

type groupControlInput struct {
	Op        string   `json:"op"`
	MemberID  string   `json:"memberId"`
	Allow     bool     `json:"allow"`
	MaxChars  int      `json:"maxChars"`
	MaxRounds int      `json:"maxRounds"`
	BudgetUsd *float64 `json:"budgetUsd"`
}

func groupAuthorize(g groupState, who groupCaller, need string) (groupMember, error) {
	if who.Owner != g.Owner {
		return groupMember{}, errGroupNotFound
	}
	if who.PrincipalID == "" && who.SessionID == "" {
		return groupMember{}, nil
	}
	var member groupMember
	if who.PrincipalID != "" {
		for _, m := range g.Members {
			if m.Kind == "human" && m.PrincipalID == who.PrincipalID && m.LeftAt == nil {
				member = m
				break
			}
		}
	} else {
		member = groupMemberBySession(g, who.SessionID)
	}
	if member.ID == "" {
		return groupMember{}, errGroupMemberRequired
	}
	if need == "control" && g.Moderator != member.ID {
		return groupMember{}, errGroupOwnerRequired
	}
	if need == "minutes" && g.Topic.Writer != member.ID {
		return groupMember{}, errGroupOwnerRequired
	}
	return member, nil
}

func groupSanitizeText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s))
}

func checkedGroupText(text string, maxBytes int) (string, error) {
	if !utf8.ValidString(text) || len(text) > maxBytes {
		return "", errInvalidArguments
	}
	text = groupSanitizeText(text)
	if text == "" {
		return "", errInvalidArguments
	}
	return text, scanDossierText(text)
}

func groupBudget(v *float64, fallback int64) (int64, error) {
	if v == nil {
		return fallback, nil
	}
	if math.IsNaN(*v) || math.IsInf(*v, 0) || *v <= 0 || *v > 1e9 {
		return 0, errInvalidArguments
	}
	return int64(math.Round(*v * 1e6)), nil
}

func (a *App) groupPickMembers(owner string, ids []string, now time.Time) ([]groupMember, error) {
	out := make([]groupMember, 0, len(ids))
	seen := make(map[string]bool)
	for _, id := range ids {
		if seen[id] {
			return nil, errInvalidArguments
		}
		seen[id] = true
		s, code := a.deliverySession(owner, id, true)
		if code != "" {
			return nil, errGroupSession
		}
		out = append(out, groupMember{ID: groupIDWithPrefix("gm_"), SessionID: s.ID, MachineID: s.MachineID,
			Agent: s.Agent, Vendor: s.Vendor, JoinedAt: now, Kind: "agent"})
	}
	return out, nil
}

func groupPrepareNewMembers(requests []groupMemberStart, now time.Time) ([]groupMember, error) {
	out := make([]groupMember, 0, len(requests))
	for _, start := range requests {
		start.ClosePending = false
		start.Role = groupSanitizeText(start.Role)
		if start.MachineID == "" || start.Agent == "" || !groupRuneRange(start.Role, 0, 400) {
			return nil, errInvalidArguments
		}
		if err := scanDossierText(start.Role); err != nil {
			return nil, err
		}
		out = append(out, groupMember{ID: groupIDWithPrefix("gm_"), MachineID: start.MachineID, Agent: start.Agent,
			Role: start.Role, Start: start, JoinAttempt: 1, JoinedAt: now, Kind: "agent", JoinState: "starting"})
	}
	return out, nil
}

// check cleans the request and applies the checks shared by creating a group
// and asking the user to approve one.
func (in *groupCreateInput) check() error {
	in.Name, in.Purpose, in.Topic = groupSanitizeText(in.Name), groupSanitizeText(in.Purpose), groupSanitizeText(in.Topic)
	if !groupRuneRange(in.Name, 1, 120) || !groupRuneRange(in.Topic, 1, 120) || !groupRuneRange(in.Purpose, 0, 400) ||
		!groupRuneRange(in.IdempotencyKey, 0, 160) || in.MaxChars < 0 || in.MaxChars > 2400 || in.MaxRounds < 0 {
		return errInvalidArguments
	}
	if err := scanDossierText(in.Name, in.Purpose, in.Topic); err != nil {
		return err
	}
	count := len(in.Members.Pick) + len(in.Members.New)
	if count < 2 {
		return errGroupMinMembers
	}
	if count > 8 {
		return errGroupMaxMembers
	}
	_, err := groupBudget(in.BudgetUsd, 5_000_000)
	return err
}

func (a *App) groupCreate(ctx context.Context, who groupCaller, in groupCreateInput) (groupState, error) {
	if err := in.check(); err != nil {
		return groupState{}, err
	}
	budget, err := groupBudget(in.BudgetUsd, 5_000_000)
	if err != nil {
		return groupState{}, err
	}
	now := time.Now().UTC()
	picked, err := a.groupPickMembers(who.Owner, in.Members.Pick, now)
	if err != nil {
		return groupState{}, err
	}
	start, err := groupPrepareNewMembers(in.Members.New, now)
	if err != nil {
		return groupState{}, err
	}
	for i := range start {
		start[i].DispatchResolved = who.FrozenStarts
	}
	row := groupRow{ID: groupIDWithPrefix("gg_"), Owner: who.Owner, Name: in.Name, Purpose: in.Purpose,
		MaxChars: in.MaxChars, MaxRounds: in.MaxRounds, Budget: budget, NextSeq: 1, Rev: 1,
		IdemKey: in.IdempotencyKey, CreatedAt: now, UpdatedAt: now}
	if row.MaxChars == 0 {
		row.MaxChars = 200
	}
	if row.MaxRounds == 0 {
		row.MaxRounds = 5
	}
	for _, m := range picked {
		if in.ModeratorSessionID != "" && m.SessionID == in.ModeratorSessionID {
			row.Moderator = m.ID
		}
	}
	if in.ModeratorSessionID != "" && row.Moderator == "" {
		return groupState{}, errGroupSession
	}
	state, created, err := a.groups.store.create(ctx, row, func(tx *groupTransaction) error {
		for _, m := range slices.Concat(picked, start) {
			tx.state.Members[m.ID] = m
		}
		a.groupOpenTopic(tx, in.Topic, row.MaxRounds, budget)
		return nil
	})
	if err == nil && created {
		a.groupStateChanged(ctx, state)
		a.groupStartMembers(ctx, state, start)
	}
	return state, err
}

func (a *App) groupOpenTopic(tx *groupTransaction, title string, maxRounds int, budget int64) {
	g := tx.state
	g.Topic = groupTopic{ID: groupIDWithPrefix("gt_"), Title: title, State: "discussing", MaxRounds: maxRounds,
		Budget: budget, StartedSeq: g.NextSeq, CreatedAt: time.Now().UTC()}
	tx.appendMessage(groupMessage{GroupMessageView: wire.GroupMessageView{Kind: "system", AuthorKind: "system", Text: "topic_start", ToAll: true}})
	for _, m := range a.groupMemberTargets(*g, "", true) {
		m.PendingReason, m.PendingRound = "broadcast", 1
		g.Members[m.ID] = m
	}
	a.groupAdvanceTurn(tx)
}

func (a *App) groupMutate(ctx context.Context, owner, id string, change func(*groupTransaction) error) (groupState, error) {
	unlock := a.groupGate(id)
	defer unlock()
	return a.groups.store.mutate(ctx, owner, id, change)
}

func groupSystem(tx *groupTransaction, text string, meta map[string]string) {
	tx.appendMessage(groupMessage{GroupMessageView: wire.GroupMessageView{
		Kind: "system", AuthorKind: "system", Text: text, Meta: meta,
	}})
}

func (a *App) groupMentionTargets(g groupState, mentions []string, author string) ([]groupMember, []string, error) {
	out := make([]groupMember, 0, len(mentions))
	ids := make([]string, 0, len(mentions))
	for _, mention := range mentions {
		if strings.TrimSpace(mention) == "" {
			continue
		}
		var target groupMember
		for _, m := range g.Members {
			if m.LeftAt != nil || m.ID == author || (m.Kind == "agent" && m.Name == "") || (m.ID != mention && m.Name != mention && m.DisplayName != mention) {
				continue
			}
			if target.ID != "" {
				return nil, nil, errInvalidArguments
			}
			target = m
		}
		if target.ID == "" {
			return nil, nil, errInvalidArguments
		}
		if a.groupMemberEnded(target) {
			return nil, nil, errGroupSession
		}
		if !slices.Contains(ids, target.ID) {
			ids = append(ids, target.ID)
			if target.Kind == "agent" && target.JoinState == "" {
				out = append(out, target)
			}
		}
	}
	return out, ids, nil
}

func (a *App) groupSay(ctx context.Context, who groupCaller, id string, in groupSayInput, pass bool) (groupMessage, []string, error) {
	var out groupMessage
	asked := make([]string, 0)
	if !pass {
		var err error
		in.Text, err = checkedGroupText(in.Text, 64<<10)
		if err != nil {
			return out, nil, err
		}
	}
	if !groupRuneRange(in.IdempotencyKey, 0, 160) || strings.HasPrefix(in.IdempotencyKey, "ask:") {
		return out, nil, errInvalidArguments
	}
	var withdrawn []groupAsk
	var botRuns []botRunRow
	state, err := a.groupMutate(ctx, who.Owner, id, func(tx *groupTransaction) error {
		g := tx.state
		member, err := groupAuthorize(*g, who, "say")
		if err != nil {
			if pass {
				return errGroupPendingAsk
			}
			return err
		}
		ask := g.Asks[member.ID]
		if member.Kind == "agent" && member.Name == "" {
			return errGroupNicknameRequired
		}
		if pass && (!ask.open() || member.SessionID == "") {
			return errGroupPendingAsk
		}
		if old, ok, err := tx.byIdem(in.IdempotencyKey); err != nil {
			return err
		} else if ok {
			out = old
			return nil
		}
		if g.Topic.State != "discussing" && g.Topic.State != "paused" && !(g.Topic.State == "ending" && ask.open() && ask.Reason != "minutes") {
			return errGroupTopicNotOpen
		}
		targets, mentions, err := a.groupMentionTargets(*g, in.Mentions, member.ID)
		if err != nil {
			return err
		}
		authorKind := "owner"
		if member.ID != "" {
			authorKind = "member"
			if member.Kind == "human" {
				authorKind = "human"
			}
		}
		reason := "mention"
		if len(mentions) == 0 && (authorKind == "owner" || member.ID == g.Moderator) && !pass {
			targets = a.groupMemberTargets(*g, member.ID, false)
			reason = "broadcast"
		}
		kind := "say"
		if pass {
			kind = "skip"
			in.Text = agenttext.T(a.agentLocaleOf(member.SessionID), "group.skip", nil)
		}
		if ask.open() && ask.Reason == "minutes" {
			return errGroupTopicNotOpen
		}
		out, err = a.groupAppendSay(tx, groupMessage{GroupMessageView: wire.GroupMessageView{
			Kind: kind, AuthorKind: authorKind, AuthorMemberID: member.ID, Text: in.Text, Mentions: mentions, ToAll: reason == "broadcast",
		}, IdemKey: in.IdempotencyKey})
		if err != nil {
			return err
		}
		previousAsks := make(map[string]string, len(targets))
		if !pass {
			for _, target := range targets {
				previousAsks[target.ID] = g.Asks[target.ID].ID
			}
			a.groupScheduleAfterMessage(tx, targets, reason)
		}
		if ask.open() {
			terminal := "answered"
			if pass {
				terminal = "skipped"
			}
			removed, err := a.groupSettle(tx, ask, terminal, "", out.Seq)
			if err != nil {
				return err
			}
			withdrawn = append(withdrawn, removed...)
		}
		if !pass {
			for _, target := range targets {
				if next := g.Asks[target.ID]; next.State == "created" && next.ID != previousAsks[target.ID] {
					asked = append(asked, target.ID)
				}
			}
		}
		g.touch()
		if !pass {
			botRuns, err = a.groupBotMentions(tx, member, mentions, out)
		}
		return err
	})
	if err == nil {
		a.groupRemoveStaged(ctx, withdrawn)
		a.groupStateChanged(ctx, state)
		for _, run := range botRuns {
			a.botRunChanged(run)
			if run.State == "missed" {
				a.botNotice(ctx, "bot.missed", run, a.botReasonText(run.Owner, run.Reason))
			}
		}
		if len(botRuns) != 0 {
			a.wakeBots()
		}
	}
	return out, asked, err
}

func (a *App) groupSetNickname(ctx context.Context, who groupCaller, id, nickname string) (wire.GroupMemberView, error) {
	if !groupRuneRange(id, 1, 40) || strings.ContainsAny(nickname, "@\r\n") {
		return wire.GroupMemberView{}, errInvalidArguments
	}
	nickname = groupSanitizeText(nickname)
	if !groupRuneRange(nickname, 1, 20) {
		return wire.GroupMemberView{}, errInvalidArguments
	}
	if err := scanDossierText(nickname); err != nil {
		return wire.GroupMemberView{}, err
	}
	var member groupMember
	changed := false
	state, err := a.groupMutate(ctx, who.Owner, id, func(tx *groupTransaction) error {
		g := tx.state
		var err error
		member, err = groupAuthorize(*g, who, "say")
		if err != nil {
			return err
		}
		if member.Kind != "agent" {
			return errGroupMemberRequired
		}
		if a.groupMemberEnded(member) {
			return errGroupSession
		}
		if member.Name == nickname {
			return nil
		}
		for _, m := range g.Members {
			if m.ID != member.ID && m.LeftAt == nil &&
				(strings.EqualFold(m.Name, nickname) || strings.EqualFold(m.DisplayName, nickname)) {
				return errGroupNicknameTaken
			}
		}
		member.Name = nickname
		g.Members[member.ID] = member
		g.touch()
		changed = true
		return nil
	})
	if err != nil {
		return wire.GroupMemberView{}, err
	}
	if changed {
		a.groupStateChanged(ctx, state)
	}
	return a.groupMemberView(ctx, state, member), nil
}

func (a *App) groupAppendSay(tx *groupTransaction, msg groupMessage) (groupMessage, error) {
	if utf8.RuneCountInString(msg.Text) > tx.state.MaxChars {
		runes := []rune(msg.Text)
		path := fmt.Sprintf("%s/%d.md", groupFolder("speech"), tx.state.NextSeq)
		file, err := a.groupWriteFile(tx, path, msg.Text, "system", "", nil, true)
		if err != nil {
			return groupMessage{}, err
		}
		msg.Text = string(runes[:tx.state.MaxChars])
		msg.Truncated, msg.FullPath, msg.FullVersion = true, path, file.Version
		msg.FullLink = groupFileLink(tx.state.ID, path, file.Version)
	}
	return tx.appendMessage(msg), nil
}

func groupFileLink(groupID, path string, version int) string {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return "kite-group://" + groupID + "/files/" + strings.Join(parts, "/") + "?version=" + strconv.Itoa(version)
}

func groupDocPath(path string, system bool) bool {
	if !validDocPath(path) || !groupRuneRange(path, 1, 120) {
		return false
	}
	if system {
		return true
	}
	for _, prefix := range []string{groupFolder("speech") + "/", groupFolder("record") + "/", groupFolder("minutes") + "/"} {
		if strings.HasPrefix(path, prefix) {
			return false
		}
	}
	return true
}

func (a *App) groupWriteFile(tx *groupTransaction, path, content, writer, writerID string, expected *int, system bool) (groupFile, error) {
	if !groupDocPath(path, system) {
		return groupFile{}, errGroupFilePath
	}
	if len(content) > 2<<20 {
		return groupFile{}, errDocTooLarge
	}
	if !utf8.ValidString(content) {
		return groupFile{}, errInvalidArguments
	}
	if err := scanDossierText(path, content); err != nil {
		return groupFile{}, err
	}
	found, err := tx.files(groupFileQuery{Path: path, Limit: 1})
	if err != nil {
		return groupFile{}, err
	}
	var prior groupFile
	if len(found) > 0 {
		prior = found[0]
	}
	if expected != nil && *expected != prior.Version {
		return groupFile{}, &ext.PlanConflict{Latest: prior.Version}
	}
	body := []byte(content)
	key, hash := objectContentKey(tx.state.Owner, "groups", tx.state.ID, body)
	if prior.Sha256 == hash {
		prior.Link = groupFileLink(tx.state.ID, prior.Path, prior.Version)
		return prior, nil
	}
	size, err := tx.fileBytes()
	if err != nil {
		return groupFile{}, err
	}
	if size+int64(len(body)) > 64<<20 {
		return groupFile{}, errGroupFilesFull
	}
	if err := a.groupObjects.putMarkdown(tx.ctx, key, body); err != nil {
		return groupFile{}, err
	}
	f := groupFile{GroupFileView: wire.GroupFileView{Path: path, Version: prior.Version + 1, Sha256: hash, Size: int64(len(body)),
		WriterKind: writer, WriterID: writerID, CreatedAt: time.Now().UTC()}, Key: key}
	f.Link = groupFileLink(tx.state.ID, path, f.Version)
	tx.state.Files = append(tx.state.Files, f)
	return f, nil
}

func (a *App) groupRemoveStaged(ctx context.Context, asks []groupAsk) {
	for _, ask := range asks {
		unlock := a.stagedGate(ask.SessionID)
		_, err := a.stagedDo(ctx, ask.SessionID, stagedq.Op{Kind: stagedq.OpRemove, ID: ask.deliveryID()}, nil)
		unlock()
		if err != nil {
			a.log.Warn("group: could not remove withdrawn staged delivery")
		}
	}
}

// removeGroupStagedAsk 在停用成员结案前清掉同编号仍处于 waiting 的暂存项；
// 读或撤回失败返回错误，让调用方保持 ask 为 created，下一轮对账可重试。
func (a *App) removeGroupStagedAsk(ctx context.Context, ask groupAsk) error {
	unlock := a.stagedGate(ask.SessionID)
	defer unlock()
	list, err := a.staged.snapshot(ctx, ask.SessionID)
	if err != nil {
		return err
	}
	if slices.Contains(list.Void, ask.deliveryID()) || !stagedHas(list.Items, ask.deliveryID()) {
		return nil
	}
	out, err := a.stagedDo(ctx, ask.SessionID, stagedq.Op{Kind: stagedq.OpRemove, ID: ask.deliveryID()}, nil)
	if err != nil {
		return err
	}
	if !out.OK {
		switch out.Reason {
		case wire.StagedMissing, wire.StagedVoid:
			return nil
		default:
			return fmt.Errorf("remove staged group ask %s: %s", ask.deliveryID(), out.Reason)
		}
	}
	return nil
}

func groupWithdraw(tx *groupTransaction, reason string) []groupAsk {
	var removed []groupAsk
	now := time.Now().UTC()
	for id, ask := range tx.state.Asks {
		if ask.State != "created" && ask.State != "staged" || ask.Reason == "minutes" {
			continue
		}
		if ask.State == "staged" {
			removed = append(removed, ask)
		}
		ask.State, ask.Failure, ask.DoneAt, ask.UpdatedAt = "withdrawn", reason, &now, now
		tx.state.Asks[id] = ask
		member := tx.state.Members[id]
		if member.PendingReason == "" || ask.Round < member.PendingRound ||
			ask.Round == member.PendingRound && groupReasonRank(ask.Reason) > groupReasonRank(member.PendingReason) {
			member.PendingReason, member.PendingRound = ask.Reason, ask.Round
			tx.state.Members[id] = member
		}
	}
	return removed
}

func groupFolder(name string) string { return agenttext.T(agenttext.ZH, "group.folder."+name, nil) }
