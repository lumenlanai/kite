package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
)

var errGroupNotFound = errors.New("group_not_found")

type groupRow struct {
	ID, Owner, Name, Purpose, Moderator, IdemKey string
	MaxChars, MaxRounds                          int
	Budget                                       int64
	NextSeq, Rev                                 uint64
	CreatedAt, UpdatedAt                         time.Time
}

type groupTopic struct {
	ID, Title, State, PauseReason, Writer, MinutesPath, DraftID, PlanLink string
	Round, MaxRounds, MinutesVersion                                      int
	Budget, Used                                                          int64
	StartedSeq, MinutesSeq                                                uint64
	CreatedAt                                                             time.Time
	EndedAt                                                               *time.Time
}

type groupMemberStart struct {
	MachineID    string `json:"machineId"`
	Agent        string `json:"agent"`
	Model        string `json:"model"`
	Effort       string `json:"effort"`
	Tier         string `json:"tier"`
	Workspace    string `json:"workspace"`
	Role         string `json:"role"`
	ClosePending bool   `json:"closePending,omitempty"`
}

type groupCost struct {
	NativeID string
	Micros   int64
	At       time.Time
	Revision uint64
}

type groupMember struct {
	ID, SessionID, MachineID, Name, Agent, Vendor, Role string
	Kind, PrincipalID, DisplayName                      string
	JoinState, JoinFail, PendingReason                  string
	CanInvite                                           bool
	JoinAttempt, PendingRound                           int
	Start                                               groupMemberStart
	DispatchResolved                                    bool
	Cost                                                groupCost
	Cursor                                              uint64
	JoinedAt                                            time.Time
	LeftAt                                              *time.Time
}

type groupAsk struct {
	ID, TopicID, MemberID, SessionID, Reason, State, Failure, Usage string
	Round, MaxRounds, MaxChars, Dispatches                          int
	FromSeq, ToSeq, ReplySeq                                        uint64
	OpenCost                                                        *int64
	OpenNative                                                      string
	Used                                                            int64
	CreatedAt, UpdatedAt                                            time.Time
	DeliveredAt, DoneAt                                             *time.Time
}

func (ask groupAsk) deliveryID() string { return "group:" + ask.ID }
func (ask groupAsk) open() bool {
	switch ask.State {
	case "created", "staged", "sent", "delivered":
		return true
	default:
		return false
	}
}

type groupMessage struct {
	wire.GroupMessageView
	FullPath    string
	FullVersion int
	IdemKey     string
}

type groupFile struct {
	wire.GroupFileView
	Key string
}

type groupState struct {
	groupRow
	PriorAsks    []groupAsk
	RemoveStaged []groupAsk
	Topic        groupTopic
	Members      map[string]groupMember
	Asks         map[string]groupAsk // latest ask per member
	Messages     []groupMessage      // additions in this transaction
	Files        []groupFile         // additions in this transaction
}

type groupFileQuery struct {
	Path, After string
	Version     int
	Limit       int
}

type groupMessageQuery struct {
	Min, Max, Before uint64
	MemberID, Query  string
	Limit            int
	Ascending        bool
}

type groupStore struct {
	mysql  *sql.DB
	mu     sync.RWMutex
	groups map[string]*memGroup
}

type memGroup struct {
	groupState
	topics   map[string]groupTopic
	messages []groupMessage
	files    []groupFile
}

type groupTransaction struct {
	ctx   context.Context
	sql   *sql.Tx
	mem   *memGroup
	state *groupState
}

func newGroupStore(pg *MySQLStore) *groupStore {
	s := &groupStore{groups: make(map[string]*memGroup)}
	if pg != nil {
		s.mysql = pg.db
	}
	return s
}

func emptyGroupState(row groupRow) groupState {
	return groupState{groupRow: row, Members: make(map[string]groupMember), Asks: make(map[string]groupAsk)}
}

func (s *groupStore) create(ctx context.Context, row groupRow, change func(*groupTransaction) error) (groupState, bool, error) {
	if s.mysql != nil {
		return s.mysqlCreate(ctx, row, change)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, group := range s.groups {
		if row.IdemKey != "" && group.Owner == row.Owner && group.IdemKey == row.IdemKey {
			return cloneGroupState(group.groupState), false, nil
		}
	}
	mem := &memGroup{groupState: emptyGroupState(row), topics: make(map[string]groupTopic)}
	state := cloneGroupState(mem.groupState)
	if err := change(&groupTransaction{ctx: ctx, mem: mem, state: &state}); err != nil {
		return groupState{}, false, err
	}
	mem.commit(state)
	s.groups[row.ID] = mem
	return state, true, nil
}

func cloneGroupState(s groupState) groupState {
	s.Members = maps.Clone(s.Members)
	s.Asks = maps.Clone(s.Asks)
	s.Messages = nil
	s.Files = nil
	s.PriorAsks, s.RemoveStaged = nil, nil
	return s
}

func (m *memGroup) commit(state groupState) {
	m.messages = append(m.messages, state.Messages...)
	m.files = append(m.files, state.Files...)
	if state.Topic.ID != "" {
		m.topics[state.Topic.ID] = state.Topic
	}
	m.groupState = cloneGroupState(state)
}

func (s *groupStore) mutate(ctx context.Context, owner, id string, change func(*groupTransaction) error) (groupState, error) {
	if s.mysql != nil {
		return s.mysqlMutate(ctx, owner, id, change)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.groups[id]
	if m == nil || m.Owner != owner {
		return groupState{}, errGroupNotFound
	}
	state := cloneGroupState(m.groupState)
	if err := change(&groupTransaction{ctx: ctx, mem: m, state: &state}); err != nil {
		return groupState{}, err
	}
	m.commit(state)
	return state, nil
}

func (s *groupStore) get(ctx context.Context, owner, id string) (groupState, error) {
	if s.mysql != nil {
		return loadSQLGroup(ctx, s.mysql, owner, id, false)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	m := s.groups[id]
	if m == nil || m.Owner != owner {
		return groupState{}, errGroupNotFound
	}
	return cloneGroupState(m.groupState), nil
}

func (s *groupStore) list(ctx context.Context, owner, sid, after string, limit int) ([]groupRow, error) {
	if s.mysql != nil {
		return s.mysqlList(ctx, owner, sid, after, limit)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows := make([]groupRow, 0)
	for _, m := range s.groups {
		if m.Owner == owner && (after == "" || m.ID < after) && (sid == "" || groupMemberBySession(m.groupState, sid).ID != "") {
			rows = append(rows, m.groupRow)
		}
	}
	slices.SortFunc(rows, func(a, b groupRow) int { return strings.Compare(b.ID, a.ID) })
	return rows[:min(limit, len(rows))], nil
}

func (s *groupStore) topic(ctx context.Context, owner, id, topicID string) (groupTopic, error) {
	if s.mysql != nil {
		return loadSQLTopic(ctx, s.mysql, owner, id, topicID)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	m := s.groups[id]
	if m == nil || m.Owner != owner {
		return groupTopic{}, errGroupNotFound
	}
	topic, ok := m.topics[topicID]
	if !ok {
		return groupTopic{}, errGroupTopicNotOpen
	}
	return topic, nil
}

func (s *groupStore) messages(ctx context.Context, owner, id string, query groupMessageQuery) ([]groupMessage, error) {
	if s.mysql != nil {
		return loadSQLMessages(ctx, s.mysql, owner, id, query)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	m := s.groups[id]
	if m == nil || m.Owner != owner {
		return nil, errGroupNotFound
	}
	return filterGroupMessages(m.messages, query), nil
}

func (t *groupTransaction) messages(query groupMessageQuery) ([]groupMessage, error) {
	if t.sql != nil {
		rows, err := loadSQLMessages(t.ctx, t.sql, t.state.Owner, t.state.ID, query)
		if err != nil {
			return nil, err
		}
		return filterGroupMessages(append(rows, t.state.Messages...), query), nil
	}
	history := slices.Concat(t.mem.messages, t.state.Messages)
	return filterGroupMessages(history, query), nil
}

func filterGroupMessages(messages []groupMessage, q groupMessageQuery) []groupMessage {
	out := make([]groupMessage, 0)
	for _, m := range messages {
		if m.Seq >= q.Min && (q.Max == 0 || m.Seq <= q.Max) && (q.Before == 0 || m.Seq < q.Before) &&
			(q.MemberID == "" || q.MemberID == m.AuthorMemberID) && (q.Query == "" || strings.Contains(m.Text, q.Query)) {
			out = append(out, m)
		}
	}
	slices.SortFunc(out, func(a, b groupMessage) int {
		if a.Seq == b.Seq {
			return 0
		}
		if (a.Seq < b.Seq) == q.Ascending {
			return -1
		}
		return 1
	})
	return out[:min(len(out), q.Limit)]
}

func (t *groupTransaction) byIdem(key string) (groupMessage, bool, error) {
	if key == "" {
		return groupMessage{}, false, nil
	}
	for _, m := range t.state.Messages {
		if m.IdemKey == key {
			return m, true, nil
		}
	}
	if t.sql != nil {
		row := t.sql.QueryRowContext(t.ctx, "SELECT "+groupMessageColumns+" FROM kite_group_messages WHERE group_id=? AND idem_key=?", t.state.ID, key)
		msg, err := scanGroupMessage(row)
		if errors.Is(err, sql.ErrNoRows) {
			return groupMessage{}, false, nil
		}
		return msg, err == nil, err
	}
	for _, m := range t.mem.messages {
		if m.IdemKey == key {
			return m, true, nil
		}
	}
	return groupMessage{}, false, nil
}

func (t *groupTransaction) appendMessage(m groupMessage) groupMessage {
	m.Seq, m.TopicID, m.At = t.state.NextSeq, t.state.Topic.ID, time.Now().UTC()
	t.state.NextSeq++
	t.state.Messages = append(t.state.Messages, m)
	return m
}

func (s *groupStore) files(ctx context.Context, owner, id string, query groupFileQuery) ([]groupFile, error) {
	if s.mysql != nil {
		return loadSQLGroupFiles(ctx, s.mysql, owner, id, query)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	m := s.groups[id]
	if m == nil || m.Owner != owner {
		return nil, errGroupNotFound
	}
	return filterGroupFiles(m.files, query), nil
}

func filterGroupFiles(files []groupFile, q groupFileQuery) []groupFile {
	out := make([]groupFile, 0)
	for _, f := range files {
		if f.Path > q.After && (q.Path == "" || f.Path == q.Path) && (q.Version == 0 || f.Version == q.Version) {
			out = append(out, f)
		}
	}
	slices.SortFunc(out, func(a, b groupFile) int {
		if cmp := strings.Compare(a.Path, b.Path); cmp != 0 {
			return cmp
		}
		return b.Version - a.Version
	})
	return out[:min(len(out), q.Limit)]
}

func (t *groupTransaction) files(q groupFileQuery) ([]groupFile, error) {
	if t.sql != nil {
		rows, err := loadSQLGroupFiles(t.ctx, t.sql, t.state.Owner, t.state.ID, q)
		if err != nil {
			return nil, err
		}
		return filterGroupFiles(append(rows, t.state.Files...), q), nil
	}
	return filterGroupFiles(slices.Concat(t.mem.files, t.state.Files), q), nil
}

func (t *groupTransaction) fileBytes() (int64, error) {
	var out int64
	if t.sql != nil {
		if err := t.sql.QueryRowContext(t.ctx, "SELECT COALESCE(SUM(size),0) FROM kite_group_files WHERE group_id=?", t.state.ID).Scan(&out); err != nil {
			return 0, err
		}
	} else {
		for _, row := range t.mem.files {
			out += row.Size
		}
	}
	for _, row := range t.state.Files {
		out += row.Size
	}
	return out, nil
}

func groupMemberBySession(g groupState, id string) groupMember {
	for _, m := range g.Members {
		if id != "" && m.SessionID == id && m.LeftAt == nil {
			return m
		}
	}
	return groupMember{}
}

func (a *App) groupMemberEnded(m groupMember) bool {
	if m.Kind != "agent" {
		return false
	}
	if m.Start.ClosePending {
		return true
	}
	if m.SessionID == "" {
		return false
	}
	session, found := a.sessions.Get(m.SessionID)
	return !found || session.EndedAt != nil
}

func (a *App) groupMemberTargets(g groupState, id string, includeStarting bool) []groupMember {
	members := make([]groupMember, 0)
	for _, m := range g.Members {
		if m.LeftAt == nil && m.Kind == "agent" && (includeStarting && m.JoinState == "starting" || m.JoinState == "" && m.SessionID != "") && m.ID != id && !a.groupMemberEnded(m) {
			members = append(members, m)
		}
	}
	slices.SortFunc(members, func(a, b groupMember) int { return strings.Compare(a.ID, b.ID) })
	return members
}

func groupMemberOrder(x, y groupMember) int {
	if c := x.JoinedAt.Compare(y.JoinedAt); c != 0 {
		return c
	}
	return strings.Compare(x.ID, y.ID)
}

func groupNullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func groupJSON(v any) []byte {
	raw, _ := json.Marshal(v)
	return raw
}
