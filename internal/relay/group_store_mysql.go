package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"
)

type groupSQLReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

const groupRowColumns = "group_id,owner,name,purpose,max_chars,max_rounds,budget_usd_micros,moderator_member_id,next_seq,rev,idem_key,created_at,updated_at"
const groupTopicColumns = "topic_id,title,state,pause_reason,round,max_rounds,budget_usd_micros,used_usd_micros,writer_member_id,minutes_path,minutes_version,minutes_seq,draft_task_id,plan_doc_ref,started_seq,created_at,ended_at"
const groupMemberColumns = "member_id,session_id,machine_id,name,agent,vendor,role,member_kind,principal_id,display_name,join_state,join_fail_code,join_attempt,start_json,can_invite,cursor_seq,pending_reason,pending_round,cost_native_id,cost_last_micros,cost_last_at,joined_at,left_at"
const groupAskColumns = "ask_id,topic_id,member_id,session_id,reason,state,fail_code,usage_source,round,max_rounds_at,max_chars_at,dispatch_attempts,from_seq,to_seq,reply_seq,cost_open_micros,cost_open_native_id,usd_micros,created_at,updated_at,delivered_at,done_at"
const groupMessageColumns = "seq,topic_id,kind,author_kind,author_member_id,text,truncated,full_path,full_version,mentions_json,to_all,meta_json,idem_key,created_at"
const groupFileColumns = "path,version,sha256,size,object_key,writer_kind,writer_id,created_at"

func scanGroupRow(s rowScanner) (groupRow, error) {
	var g groupRow
	var idem sql.NullString
	err := s.Scan(&g.ID, &g.Owner, &g.Name, &g.Purpose, &g.MaxChars, &g.MaxRounds, &g.Budget, &g.Moderator,
		&g.NextSeq, &g.Rev, &idem, &g.CreatedAt, &g.UpdatedAt)
	g.IdemKey = idem.String
	return g, err
}

func scanGroupTopic(s rowScanner) (groupTopic, error) {
	var t groupTopic
	var minutesSeq *uint64
	err := s.Scan(&t.ID, &t.Title, &t.State, &t.PauseReason, &t.Round, &t.MaxRounds, &t.Budget, &t.Used,
		&t.Writer, &t.MinutesPath, &t.MinutesVersion, &minutesSeq, &t.DraftID, &t.PlanLink, &t.StartedSeq, &t.CreatedAt, &t.EndedAt)
	if minutesSeq != nil {
		t.MinutesSeq = *minutesSeq
	}
	return t, err
}

func scanGroupMember(s rowScanner) (groupMember, error) {
	var m groupMember
	var sid, principal, display, native sql.NullString
	var cost sql.NullInt64
	var at sql.NullTime
	var start []byte
	err := s.Scan(&m.ID, &sid, &m.MachineID, &m.Name, &m.Agent, &m.Vendor, &m.Role, &m.Kind, &principal, &display,
		&m.JoinState, &m.JoinFail, &m.JoinAttempt, &start, &m.CanInvite, &m.Cursor, &m.PendingReason, &m.PendingRound,
		&native, &cost, &at, &m.JoinedAt, &m.LeftAt)
	m.SessionID, m.PrincipalID, m.DisplayName = sid.String, principal.String, display.String
	m.Cost = groupCost{NativeID: native.String, Micros: cost.Int64, At: at.Time}
	if err == nil && len(start) > 0 {
		err = json.Unmarshal(start, &m.Start)
	}
	return m, err
}

func scanGroupAsk(s rowScanner) (groupAsk, error) {
	var a groupAsk
	var native sql.NullString
	err := s.Scan(&a.ID, &a.TopicID, &a.MemberID, &a.SessionID, &a.Reason, &a.State, &a.Failure, &a.Usage, &a.Round,
		&a.MaxRounds, &a.MaxChars, &a.Dispatches, &a.FromSeq, &a.ToSeq, &a.ReplySeq, &a.OpenCost, &native, &a.Used,
		&a.CreatedAt, &a.UpdatedAt, &a.DeliveredAt, &a.DoneAt)
	a.OpenNative = native.String
	return a, err
}

func scanGroupMessage(s rowScanner) (groupMessage, error) {
	var m groupMessage
	var mentions, meta []byte
	var idem sql.NullString
	err := s.Scan(&m.Seq, &m.TopicID, &m.Kind, &m.AuthorKind, &m.AuthorMemberID, &m.Text, &m.Truncated,
		&m.FullPath, &m.FullVersion, &mentions, &m.ToAll, &meta, &idem, &m.At)
	m.IdemKey = idem.String
	if err != nil {
		return groupMessage{}, err
	}
	if len(mentions) > 0 {
		err = json.Unmarshal(mentions, &m.Mentions)
	}
	if err == nil && len(meta) > 0 {
		if m.Kind == "minutes" {
			err = json.Unmarshal(meta, &m.Minutes)
		} else {
			err = json.Unmarshal(meta, &m.Meta)
		}
	}
	return m, err
}

func scanGroupFile(s rowScanner) (groupFile, error) {
	var f groupFile
	err := s.Scan(&f.Path, &f.Version, &f.Sha256, &f.Size, &f.Key, &f.WriterKind, &f.WriterID, &f.CreatedAt)
	return f, err
}

func groupSQLRows[T any](db groupSQLReader, ctx context.Context, scan func(rowScanner) (T, error), q string, args ...any) ([]T, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]T, 0)
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func loadSQLGroup(ctx context.Context, db groupSQLReader, owner, id string, locked bool) (groupState, error) {
	q := "SELECT " + groupRowColumns + " FROM kite_groups WHERE owner=? AND group_id=?"
	if locked {
		q += " FOR UPDATE"
	}
	row, err := scanGroupRow(db.QueryRowContext(ctx, q, owner, id))
	if errors.Is(err, sql.ErrNoRows) {
		return groupState{}, errGroupNotFound
	}
	if err != nil {
		return groupState{}, err
	}
	g := emptyGroupState(row)
	g.Topic, err = loadSQLTopic(ctx, db, owner, id, "")
	if err != nil && !errors.Is(err, errGroupTopicNotOpen) {
		return groupState{}, err
	}
	members, err := groupSQLRows(db, ctx, scanGroupMember, "SELECT "+groupMemberColumns+" FROM kite_group_members WHERE group_id=? AND left_at IS NULL", id)
	if err != nil {
		return groupState{}, err
	}
	for _, m := range members {
		g.Members[m.ID] = m
	}
	asks, err := groupSQLRows(db, ctx, scanGroupAsk, "SELECT "+groupAskColumns+" FROM (SELECT "+groupAskColumns+
		",ROW_NUMBER() OVER(PARTITION BY member_id ORDER BY (state IN ('created','staged','sent','delivered')) DESC, created_at DESC, round DESC, ask_id DESC) AS rn FROM kite_group_asks WHERE group_id=?) AS a WHERE rn=1", id)
	if err != nil {
		return groupState{}, err
	}
	for _, ask := range asks {
		if _, found := g.Members[ask.MemberID]; found {
			g.Asks[ask.MemberID] = ask
		}
	}
	return g, nil
}

func loadSQLTopic(ctx context.Context, db groupSQLReader, owner, id, topicID string) (groupTopic, error) {
	q := "SELECT " + groupTopicColumns + " FROM kite_group_topics WHERE owner=? AND group_id=?"
	args := []any{owner, id}
	if topicID != "" {
		q += " AND topic_id=?"
		args = append(args, topicID)
	}
	row, err := scanGroupTopic(db.QueryRowContext(ctx, q+" ORDER BY started_seq DESC LIMIT 1", args...))
	if errors.Is(err, sql.ErrNoRows) {
		return groupTopic{}, errGroupTopicNotOpen
	}
	return row, err
}

func (s *groupStore) mysqlList(ctx context.Context, owner, sid, after string, limit int) ([]groupRow, error) {
	q := "SELECT " + groupRowColumns + " FROM kite_groups AS g WHERE g.owner=?"
	args := []any{owner}
	if sid != "" {
		q += " AND EXISTS (SELECT 1 FROM kite_group_members AS m WHERE m.group_id=g.group_id AND m.session_id=? AND m.left_at IS NULL)"
		args = append(args, sid)
	}
	if after != "" {
		q += " AND g.group_id<?"
		args = append(args, after)
	}
	return groupSQLRows(s.mysql, ctx, scanGroupRow, q+" ORDER BY g.group_id DESC LIMIT ?", append(args, limit)...)
}

func loadSQLMessages(ctx context.Context, db groupSQLReader, owner, id string, filters groupMessageQuery) ([]groupMessage, error) {
	q := "SELECT " + groupMessageColumns + " FROM kite_group_messages WHERE owner=? AND group_id=? AND seq>=?"
	args := []any{owner, id, filters.Min}
	if filters.MemberID != "" {
		q += " AND author_member_id=?"
		args = append(args, filters.MemberID)
	}
	if filters.Before != 0 {
		q += " AND seq<?"
		args = append(args, filters.Before)
	}
	if filters.Max != 0 {
		q += " AND seq<=?"
		args = append(args, filters.Max)
	}
	if filters.Query != "" {
		q += " AND MATCH(text) AGAINST(? IN BOOLEAN MODE)"
		args = append(args, `"`+strings.ReplaceAll(filters.Query, `"`, " ")+`"`)
	}
	order := " ORDER BY seq DESC LIMIT ?"
	if filters.Ascending {
		order = " ORDER BY seq LIMIT ?"
	}
	return groupSQLRows(db, ctx, scanGroupMessage, q+order, append(args, filters.Limit)...)
}

func loadSQLGroupFiles(ctx context.Context, db groupSQLReader, owner, id string, f groupFileQuery) ([]groupFile, error) {
	q := "SELECT " + groupFileColumns + " FROM kite_group_files WHERE owner=? AND group_id=? AND path>?"
	args := []any{owner, id, f.After}
	if f.Path != "" {
		q += " AND path=?"
		args = append(args, f.Path)
	}
	if f.Version > 0 {
		q += " AND version=?"
		args = append(args, f.Version)
	}
	return groupSQLRows(db, ctx, scanGroupFile, q+" ORDER BY path,version DESC LIMIT ?", append(args, f.Limit)...)
}

func (s *groupStore) mysqlCreate(ctx context.Context, row groupRow, change func(*groupTransaction) error) (groupState, bool, error) {
	tx, err := s.mysql.BeginTx(ctx, nil)
	if err != nil {
		return groupState{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, "INSERT INTO kite_groups ("+groupRowColumns+") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)",
		row.ID, row.Owner, row.Name, row.Purpose, row.MaxChars, row.MaxRounds, row.Budget, row.Moderator,
		row.NextSeq, row.Rev, groupNullable(row.IdemKey), row.CreatedAt, row.UpdatedAt)
	if row.IdemKey != "" && groupDuplicateRow(err) {
		if err := tx.Rollback(); err != nil {
			return groupState{}, false, err
		}
		var id string
		err := s.mysql.QueryRowContext(ctx, "SELECT group_id FROM kite_groups WHERE owner=? AND idem_key=?", row.Owner, row.IdemKey).Scan(&id)
		if err != nil {
			return groupState{}, false, err
		}
		state, err := s.get(ctx, row.Owner, id)
		return state, false, err
	}
	if err != nil {
		return groupState{}, false, err
	}
	before := emptyGroupState(row)
	state := cloneGroupState(before)
	if err := change(&groupTransaction{ctx: ctx, sql: tx, state: &state}); err != nil {
		return groupState{}, false, err
	}
	if err := saveSQLGroup(ctx, tx, before, state); err != nil {
		return groupState{}, false, err
	}
	return state, true, tx.Commit()
}

func (s *groupStore) mysqlMutate(ctx context.Context, owner, id string, change func(*groupTransaction) error) (groupState, error) {
	tx, err := s.mysql.BeginTx(ctx, nil)
	if err != nil {
		return groupState{}, err
	}
	defer func() { _ = tx.Rollback() }()
	before, err := loadSQLGroup(ctx, tx, owner, id, true)
	if err != nil {
		return groupState{}, err
	}
	state := cloneGroupState(before)
	if err := change(&groupTransaction{ctx: ctx, sql: tx, state: &state}); err != nil {
		return groupState{}, err
	}
	if err := saveSQLGroup(ctx, tx, before, state); err != nil {
		return groupState{}, err
	}
	return state, tx.Commit()
}

func saveSQLGroup(ctx context.Context, tx *sql.Tx, before, current groupState) error {
	if current.groupRow != before.groupRow {
		if _, err := tx.ExecContext(ctx, `UPDATE kite_groups SET name=?,purpose=?,max_chars=?,max_rounds=?,budget_usd_micros=?,
			moderator_member_id=?,next_seq=?,rev=?,updated_at=? WHERE group_id=? AND owner=?`,
			current.Name, current.Purpose, current.MaxChars, current.MaxRounds, current.Budget, current.Moderator,
			current.NextSeq, current.Rev, current.UpdatedAt, current.ID, current.Owner); err != nil {
			return err
		}
	}
	if !reflect.DeepEqual(before.Topic, current.Topic) {
		if err := saveSQLTopic(ctx, tx, current, before.Topic.ID != current.Topic.ID); err != nil {
			return err
		}
	}
	for id, member := range current.Members {
		if previous, found := before.Members[id]; !reflect.DeepEqual(previous, member) {
			if err := saveSQLMember(ctx, tx, current, member, !found); err != nil {
				return err
			}
		}
	}
	for _, ask := range current.PriorAsks {
		if err := saveSQLAsk(ctx, tx, current, ask, false); err != nil {
			return err
		}
	}
	for id, ask := range current.Asks {
		old := before.Asks[id]
		if !reflect.DeepEqual(old, ask) {
			if err := saveSQLAsk(ctx, tx, current, ask, old.ID != ask.ID); err != nil {
				return err
			}
		}
	}
	for _, m := range current.Messages {
		meta := groupJSON(m.Meta)
		if m.Minutes != nil {
			meta = groupJSON(m.Minutes)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO kite_group_messages (group_id,owner,"+groupMessageColumns+") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
			current.ID, current.Owner, m.Seq, m.TopicID, m.Kind, m.AuthorKind, m.AuthorMemberID, m.Text, m.Truncated,
			m.FullPath, m.FullVersion, groupJSON(m.Mentions), m.ToAll, meta, groupNullable(m.IdemKey), m.At); err != nil {
			return err
		}
	}
	for _, f := range current.Files {
		if _, err := tx.ExecContext(ctx, "INSERT INTO kite_group_files (group_id,owner,"+groupFileColumns+") VALUES (?,?,?,?,?,?,?,?,?,?)",
			current.ID, current.Owner, f.Path, f.Version, f.Sha256, f.Size, f.Key, f.WriterKind, f.WriterID, f.CreatedAt); err != nil {
			return err
		}
	}
	return nil
}

func saveSQLTopic(ctx context.Context, tx *sql.Tx, g groupState, insert bool) error {
	t := g.Topic
	var seq any
	if t.MinutesSeq > 0 {
		seq = t.MinutesSeq
	}
	if insert {
		_, err := tx.ExecContext(ctx, "INSERT INTO kite_group_topics (group_id,owner,"+groupTopicColumns+") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
			g.ID, g.Owner, t.ID, t.Title, t.State, t.PauseReason, t.Round, t.MaxRounds, t.Budget, t.Used, t.Writer,
			t.MinutesPath, t.MinutesVersion, seq, t.DraftID, t.PlanLink, t.StartedSeq, t.CreatedAt, t.EndedAt)
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE kite_group_topics SET title=?,state=?,pause_reason=?,round=?,max_rounds=?,
		budget_usd_micros=?,used_usd_micros=?,writer_member_id=?,minutes_path=?,minutes_version=?,minutes_seq=?,draft_task_id=?,plan_doc_ref=?,ended_at=?
		WHERE topic_id=? AND group_id=?`, t.Title, t.State, t.PauseReason, t.Round, t.MaxRounds, t.Budget, t.Used,
		t.Writer, t.MinutesPath, t.MinutesVersion, seq, t.DraftID, t.PlanLink, t.EndedAt, t.ID, g.ID)
	return err
}

func saveSQLMember(ctx context.Context, tx *sql.Tx, g groupState, m groupMember, insert bool) error {
	var at, micros, start any
	if !m.Cost.At.IsZero() {
		at, micros = m.Cost.At, m.Cost.Micros
	}
	if m.Start.MachineID != "" {
		start = groupJSON(m.Start)
	}
	core := []any{groupNullable(m.SessionID), m.MachineID, m.Name, m.Agent, m.Vendor, m.Role, m.Kind,
		groupNullable(m.PrincipalID), groupNullable(m.DisplayName), m.JoinState, m.JoinFail, m.JoinAttempt, start,
		m.CanInvite, m.Cursor, m.PendingReason, m.PendingRound, groupNullable(m.Cost.NativeID), micros, at, m.JoinedAt, m.LeftAt}
	if insert {
		_, err := tx.ExecContext(ctx, "INSERT INTO kite_group_members (group_id,owner,"+groupMemberColumns+") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
			append([]any{g.ID, g.Owner, m.ID}, core...)...)
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE kite_group_members SET session_id=?,machine_id=?,name=?,agent=?,vendor=?,role=?,member_kind=?,
		principal_id=?,display_name=?,join_state=?,join_fail_code=?,join_attempt=?,start_json=?,can_invite=?,cursor_seq=?,
		pending_reason=?,pending_round=?,cost_native_id=?,cost_last_micros=?,cost_last_at=?,joined_at=?,left_at=? WHERE group_id=? AND member_id=?`,
		append(core, g.ID, m.ID)...)
	return err
}

func saveSQLAsk(ctx context.Context, tx *sql.Tx, g groupState, a groupAsk, insert bool) error {
	if insert {
		_, err := tx.ExecContext(ctx, "INSERT INTO kite_group_asks (group_id,owner,delivery_id,"+groupAskColumns+") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
			g.ID, g.Owner, a.deliveryID(), a.ID, a.TopicID, a.MemberID, a.SessionID, a.Reason, a.State, a.Failure, a.Usage, a.Round,
			a.MaxRounds, a.MaxChars, a.Dispatches, a.FromSeq, a.ToSeq, a.ReplySeq, a.OpenCost, groupNullable(a.OpenNative), a.Used,
			a.CreatedAt, a.UpdatedAt, a.DeliveredAt, a.DoneAt)
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE kite_group_asks SET state=?,fail_code=?,usage_source=?,dispatch_attempts=?,
		reply_seq=?,usd_micros=?,updated_at=?,delivered_at=?,done_at=? WHERE ask_id=? AND group_id=?`,
		a.State, a.Failure, a.Usage, a.Dispatches, a.ReplySeq, a.Used, a.UpdatedAt, a.DeliveredAt, a.DoneAt, a.ID, g.ID)
	return err
}

func (s *groupStore) sessionGroups(ctx context.Context, sid string) ([]groupRow, error) {
	if s.mysql != nil {
		return groupSQLRows(s.mysql, ctx, scanGroupRow, "SELECT "+groupRowColumns+" FROM kite_groups AS g WHERE EXISTS "+
			"(SELECT 1 FROM kite_group_members AS m WHERE m.group_id=g.group_id AND m.session_id=? AND m.left_at IS NULL)", sid)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]groupRow, 0)
	for _, g := range s.groups {
		if groupMemberBySession(g.groupState, sid).ID != "" {
			out = append(out, g.groupRow)
		}
	}
	return out, nil
}

func (s *groupStore) activeSessions(ctx context.Context) ([]string, error) {
	if s.mysql != nil {
		return groupSQLRows(s.mysql, ctx, func(r rowScanner) (string, error) {
			var sid string
			err := r.Scan(&sid)
			return sid, err
		}, "SELECT DISTINCT session_id FROM kite_group_members WHERE session_id IS NOT NULL AND left_at IS NULL")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0)
	for _, g := range s.groups {
		for _, m := range g.Members {
			if m.LeftAt == nil && m.SessionID != "" {
				out = append(out, m.SessionID)
			}
		}
	}
	return out, nil
}

func (s *groupStore) startingGroups(ctx context.Context) ([]groupRow, error) {
	if s.mysql != nil {
		return groupSQLRows(s.mysql, ctx, func(r rowScanner) (groupRow, error) {
			var row groupRow
			err := r.Scan(&row.Owner, &row.ID)
			return row, err
		}, "SELECT DISTINCT owner, group_id FROM kite_group_members WHERE join_state='starting' AND left_at IS NULL")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []groupRow
	for _, g := range s.groups {
		for _, m := range g.Members {
			if m.JoinState == "starting" && m.LeftAt == nil {
				out = append(out, groupRow{Owner: g.Owner, ID: g.ID})
				break
			}
		}
	}
	return out, nil
}

func (s *groupStore) pendingGroups(ctx context.Context, after string, limit int) ([]groupRow, error) {
	if s.mysql != nil {
		return groupSQLRows(s.mysql, ctx, func(r rowScanner) (groupRow, error) {
			var row groupRow
			err := r.Scan(&row.Owner, &row.ID)
			return row, err
		}, `SELECT g.owner,g.group_id FROM kite_groups g
			WHERE g.group_id>? AND EXISTS (
				SELECT 1 FROM kite_group_members m WHERE m.group_id=g.group_id AND m.left_at IS NULL AND m.pending_reason<>''
			) AND 'discussing'=(
				SELECT t.state FROM kite_group_topics t WHERE t.group_id=g.group_id ORDER BY t.started_seq DESC LIMIT 1
			) ORDER BY g.group_id LIMIT ?`, after, limit)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []groupRow
	for _, g := range s.groups {
		if g.ID <= after || g.Topic.State != "discussing" {
			continue
		}
		for _, m := range g.Members {
			if m.LeftAt == nil && m.PendingReason != "" {
				out = append(out, groupRow{Owner: g.Owner, ID: g.ID})
				break
			}
		}
	}
	slices.SortFunc(out, func(x, y groupRow) int { return strings.Compare(x.ID, y.ID) })
	return out[:min(len(out), limit)], nil
}

func (g *groupState) touch() {
	g.Rev++
	g.UpdatedAt = time.Now().UTC()
}
