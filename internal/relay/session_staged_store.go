package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/lumenlanai/kite/internal/stagedq"
)

// 忙时暂存的仓储。session_staged / session_staged_items / session_staged_turns
// 三张表只在这个文件里写：网页、MCP、一轮结束三个入口都经 apply 这一个函数，
// 它在一个事务里「锁住这个会话的头行 → 读出列表 → 过 stagedq.Apply → 写回」，约束不依赖 CHECK
// （CI 的 MySQL 8.0.13 不执行 CHECK），也不挂在某个调用方身上。
//
// 内存后端（db 为空）走同一个 stagedq.Apply，只用于没有数据库的单测与本地调试。

// stagedPending 是已经标了「送出」、但还没确认交给送达入口的那一条（relay 在两步之间重启时靠它补上）。
type stagedPending struct {
	SessionID string
	Message   stagedq.Message
}

type stagedState struct {
	list stagedq.List
	// undispatched 是已标送出、还没确认交给送达入口的消息，按编号。
	undispatched map[string]stagedq.Message
}

type stagedStore struct {
	db  *sql.DB
	now func() time.Time
	mu  sync.Mutex
	mem map[string]*stagedState
}

func newStagedStore(db *sql.DB) *stagedStore {
	return &stagedStore{db: db, now: time.Now, mem: map[string]*stagedState{}}
}

func (s *stagedStore) nowMs() int64 { return s.now().UnixMilli() }

// snapshot reads one consistent list without reconciling or changing it.
func (s *stagedStore) snapshot(ctx context.Context, sid string) (stagedq.List, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if state := s.mem[sid]; state != nil {
			return state.list, nil
		}
		return stagedq.Empty(), nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return stagedq.List{}, err
	}
	defer func() { _ = tx.Rollback() }()
	state, _, err := loadStaged(ctx, tx, sid)
	if errors.Is(err, sql.ErrNoRows) {
		return stagedq.Empty(), nil
	}
	if err != nil {
		return stagedq.List{}, err
	}
	return state.list, tx.Commit()
}

// apply 在一个会话的列表上做一件事。返回结果、做之前的列表（调用方据此判断要不要推给页面、是不是刚停住）。
func (s *stagedStore) apply(ctx context.Context, sid string, op stagedq.Op) (stagedq.Outcome, stagedq.List, error) {
	if op.Now == 0 {
		op.Now = s.nowMs()
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		st := s.mem[sid]
		if st == nil {
			st = &stagedState{list: stagedq.Empty(), undispatched: map[string]stagedq.Message{}}
			s.mem[sid] = st
		}
		before := st.list
		out := stagedq.Apply(st.list, op)
		if out.Dirty {
			st.list = out.List
			for _, m := range out.Sends {
				st.undispatched[m.ID] = m
			}
			if op.Kind == stagedq.OpRestore {
				delete(st.undispatched, op.Message.ID)
			}
		}
		return out, before, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return stagedq.Outcome{}, stagedq.List{}, err
	}
	defer func() { _ = tx.Rollback() }()
	// 先插一条零行：同一个会话第一次的并发写也被它串行化（MySQL 8.0.13 同样成立）。
	if _, err = tx.ExecContext(ctx, `INSERT INTO session_staged(session_id,updated_at) VALUES(?,?) ON DUPLICATE KEY UPDATE session_id=session_id`, sid, s.now().UTC()); err != nil {
		return stagedq.Outcome{}, stagedq.List{}, err
	}
	st, rows, err := loadStaged(ctx, tx, sid)
	if err != nil {
		return stagedq.Outcome{}, stagedq.List{}, err
	}
	before := st.list
	out := stagedq.Apply(st.list, op)
	if !out.Dirty {
		return out, before, tx.Commit()
	}
	if err = saveStaged(ctx, tx, sid, st, rows, out, op, s.now().UTC()); err != nil {
		return stagedq.Outcome{}, stagedq.List{}, err
	}
	return out, before, tx.Commit()
}

// stagedRows 是读出来时每一行的原样，写回时「已送出」那些要原样留着。
type stagedRows struct {
	sent       map[string]stagedq.Message
	dispatched map[string]bool
	turnSeq    uint64
	turns      map[string]bool
}

// The existing JSON column keeps its original merge keys so older relays can
// still read merge undo data during a rollback.
type stagedListState struct {
	*stagedq.Undo
	UpdateHold string `json:"updateHold,omitempty"`
	EndedFrom  string `json:"endedFrom,omitempty"`
}

type stagedQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func loadStaged(ctx context.Context, q stagedQuerier, sid string) (*stagedState, *stagedRows, error) {
	l := stagedq.Empty()
	var undo sql.NullString
	var owed bool
	rows := &stagedRows{sent: map[string]stagedq.Message{}, dispatched: map[string]bool{}, turns: map[string]bool{}}
	// running 列不再读写（忙不忙只看会话阶段）；列保留，回滚到旧版本时由旧代码自己维护。
	if err := q.QueryRowContext(ctx, `SELECT rev,mode,owed,turn_seq,undo_state FROM session_staged WHERE session_id=? FOR UPDATE`, sid).Scan(&l.Rev, &l.Mode, &owed, &rows.turnSeq, &undo); err != nil {
		return nil, nil, err
	}
	l.Owed = owed
	if undo.Valid && undo.String != "" {
		var head stagedListState
		if err := json.Unmarshal([]byte(undo.String), &head); err != nil {
			return nil, nil, err
		}
		l.Undo, l.UpdateHold, l.EndedFrom = head.Undo, head.UpdateHold, head.EndedFrom
	}
	items, err := q.QueryContext(ctx, `SELECT id,state,text,attachments,at_ms,from_session,owner,source,expand_mentions,edit_lease_until,dispatched FROM session_staged_items WHERE session_id=? ORDER BY state,pos`, sid)
	if err != nil {
		return nil, nil, err
	}
	defer items.Close()
	for items.Next() {
		var m stagedq.Message
		var state string
		var atts sql.NullString
		var dispatched bool
		if err := items.Scan(&m.ID, &state, &m.Text, &atts, &m.At, &m.From, &m.Owner, &m.Source, &m.ExpandMentions, &m.LeaseUntil, &dispatched); err != nil {
			return nil, nil, err
		}
		if atts.Valid && atts.String != "" {
			if err := json.Unmarshal([]byte(atts.String), &m.Attachments); err != nil {
				return nil, nil, err
			}
		}
		switch state {
		case "waiting":
			l.Items = append(l.Items, m)
		case "sent":
			l.Sent = append(l.Sent, m.ID)
			rows.sent[m.ID], rows.dispatched[m.ID] = m, dispatched
		case "void":
			l.Void = append(l.Void, m.ID)
		}
	}
	if err := items.Err(); err != nil {
		return nil, nil, err
	}
	turns, err := q.QueryContext(ctx, `SELECT turn_key FROM session_staged_turns WHERE session_id=? ORDER BY n DESC LIMIT ?`, sid, stagedq.KeepTurns)
	if err != nil {
		return nil, nil, err
	}
	defer turns.Close()
	for turns.Next() {
		var k string
		if err := turns.Scan(&k); err != nil {
			return nil, nil, err
		}
		l.Turns = append(l.Turns, k)
		rows.turns[k] = true
	}
	if err := turns.Err(); err != nil {
		return nil, nil, err
	}
	slices.Reverse(l.Turns)
	st := &stagedState{list: l, undispatched: map[string]stagedq.Message{}}
	for id, m := range rows.sent {
		if !rows.dispatched[id] {
			st.undispatched[id] = m
		}
	}
	return st, rows, nil
}

func saveStaged(ctx context.Context, tx *sql.Tx, sid string, st *stagedState, rows *stagedRows, out stagedq.Outcome, op stagedq.Op, now time.Time) error {
	l := out.List
	var undo any
	if l.Undo != nil || l.UpdateHold != "" || l.EndedFrom != "" {
		raw, err := json.Marshal(stagedListState{Undo: l.Undo, UpdateHold: l.UpdateHold, EndedFrom: l.EndedFrom})
		if err != nil {
			return err
		}
		undo = string(raw)
	}
	// 新出现的结束信号逐个记下（唯一键兜底：同一个信号只会有一行）。
	seq := rows.turnSeq
	for _, k := range l.Turns {
		if rows.turns[k] {
			continue
		}
		seq++
		if _, err := tx.ExecContext(ctx, `INSERT INTO session_staged_turns(session_id,turn_key,n) VALUES(?,?,?)`, sid, k, seq); err != nil {
			return err
		}
	}
	if seq > stagedq.KeepTurns {
		if _, err := tx.ExecContext(ctx, `DELETE FROM session_staged_turns WHERE session_id=? AND n<=?`, sid, seq-stagedq.KeepTurns); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE session_staged SET rev=?,mode=?,owed=?,turn_seq=?,undo_state=?,updated_at=? WHERE session_id=?`,
		l.Rev, l.Mode, l.Owed, seq, undo, now, sid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_staged_items WHERE session_id=?`, sid); err != nil {
		return err
	}
	insert := func(m stagedq.Message, state string, pos int, keepBody, dispatched bool) error {
		text, atts := "", sql.NullString{}
		if keepBody {
			text = m.Text
			if len(m.Attachments) > 0 {
				raw, err := json.Marshal(m.Attachments)
				if err != nil {
					return err
				}
				atts = sql.NullString{String: string(raw), Valid: true}
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO session_staged_items(session_id,id,state,pos,text,attachments,at_ms,from_session,owner,source,expand_mentions,edit_lease_until,dispatched) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			sid, m.ID, state, pos, text, atts, m.At, m.From, m.Owner, m.Source, m.ExpandMentions, m.LeaseUntil, dispatched)
		return err
	}
	for i, m := range l.Items {
		if err := insert(m, "waiting", i, true, true); err != nil {
			return err
		}
	}
	fresh := map[string]stagedq.Message{}
	for _, m := range out.Sends {
		fresh[m.ID] = m
	}
	for i, id := range l.Sent {
		if m, ok := fresh[id]; ok {
			if err := insert(m, "sent", i, true, false); err != nil {
				return err
			}
			continue
		}
		prev, ok := rows.sent[id]
		if !ok {
			prev = stagedq.Message{ID: id}
		}
		// 已经确认交给送达入口的，正文不再留（送达记录里有）。
		if err := insert(prev, "sent", i, !rows.dispatched[id] && ok, rows.dispatched[id] || !ok); err != nil {
			return err
		}
	}
	for i, id := range l.Void {
		if err := insert(stagedq.Message{ID: id}, "void", i, false, true); err != nil {
			return err
		}
	}
	return nil
}

// markDispatched：这一条已经确认交给送达入口，正文不必再留。
func (s *stagedStore) markDispatched(ctx context.Context, sid, id string) error {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if st := s.mem[sid]; st != nil {
			delete(st.undispatched, id)
		}
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE session_staged_items SET dispatched=1,text='',attachments=NULL WHERE session_id=? AND id=? AND state='sent'`, sid, id)
	return err
}

// undispatchedFor 回这个会话里已标送出、却没确认交给送达入口的那些（按送出先后）。
func (s *stagedStore) undispatchedFor(ctx context.Context, sid string) ([]stagedq.Message, error) {
	all, err := s.undispatchedAll(ctx, sid)
	out := make([]stagedq.Message, 0, len(all))
	for _, p := range all {
		out = append(out, p.Message)
	}
	return out, err
}

// undispatchedAll：sid 为空取全部会话（relay 启动时补一遍）。
func (s *stagedStore) undispatchedAll(ctx context.Context, sid string) ([]stagedPending, error) {
	var out []stagedPending
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		for id, st := range s.mem {
			if sid != "" && id != sid {
				continue
			}
			for _, m := range st.undispatched {
				out = append(out, stagedPending{id, m})
			}
		}
		sortPending(out)
		return out, nil
	}
	query, args := `SELECT session_id,id,text,attachments,at_ms,from_session,owner,source,expand_mentions FROM session_staged_items WHERE dispatched=0 AND state='sent'`, []any(nil)
	if sid != "" {
		query, args = query+` AND session_id=?`, []any{sid}
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY session_id,pos`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p stagedPending
		var atts sql.NullString
		if err := rows.Scan(&p.SessionID, &p.Message.ID, &p.Message.Text, &atts, &p.Message.At, &p.Message.From, &p.Message.Owner, &p.Message.Source, &p.Message.ExpandMentions); err != nil {
			return nil, err
		}
		if atts.Valid && atts.String != "" {
			if err := json.Unmarshal([]byte(atts.String), &p.Message.Attachments); err != nil {
				return nil, err
			}
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func sortPending(p []stagedPending) {
	slices.SortFunc(p, func(a, b stagedPending) int {
		if a.SessionID != b.SessionID {
			if a.SessionID < b.SessionID {
				return -1
			}
			return 1
		}
		return int(a.Message.At - b.Message.At)
	})
}

// leasedSessions 回有编辑租约的会话编号。
func (s *stagedStore) leasedSessions(ctx context.Context) ([]string, error) {
	var out []string
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		for id, st := range s.mem {
			if stagedq.NextLeaseExpiry(st.list) > 0 {
				out = append(out, id)
			}
		}
		slices.Sort(out)
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT session_id FROM session_staged_items WHERE state='waiting' AND edit_lease_until>0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// deleteSession：会话被移除时，它的暂存一并删除。
func (s *stagedStore) deleteSession(ctx context.Context, sid string) error {
	if s.db == nil {
		s.mu.Lock()
		delete(s.mem, sid)
		s.mu.Unlock()
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := deleteStagedTx(ctx, tx, sid); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// deleteStagedTx 是会话仓储删会话那个事务里用的同一段删除。
func deleteStagedTx(ctx context.Context, tx *sql.Tx, sid string) error {
	for _, table := range []string{"session_staged_turns", "session_staged_items", "session_staged"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE session_id=?", sid); err != nil {
			return err
		}
	}
	return nil
}

// migrateStagedUndoMentions 只在0213未记账时执行；存量撤销快照同样固定正文语义。
// 保留其余字段，不让升级丢掉用户刚做的合并撤销。
func (p *MySQLStore) migrateStagedUndoMentions(ctx context.Context) error {
	rows, err := p.db.QueryContext(ctx, "SELECT session_id,undo_state FROM session_staged WHERE undo_state IS NOT NULL")
	if err != nil {
		return err
	}
	type change struct{ sid, old, next string }
	var changes []change
	for rows.Next() {
		var sid, raw string
		if err = rows.Scan(&sid, &raw); err != nil {
			rows.Close()
			return err
		}
		var undo map[string]json.RawMessage
		if err = json.Unmarshal([]byte(raw), &undo); err != nil {
			rows.Close()
			return err
		}
		var before []map[string]json.RawMessage
		if err = json.Unmarshal(undo["before"], &before); err != nil {
			rows.Close()
			return err
		}
		for _, m := range before {
			if _, exists := m["expandMentions"]; exists {
				continue
			}
			m["expandMentions"] = json.RawMessage("false")
		}
		undo["before"], err = json.Marshal(before)
		if err != nil {
			rows.Close()
			return err
		}
		next, e := json.Marshal(undo)
		if e != nil {
			rows.Close()
			return e
		}
		changes = append(changes, change{sid, raw, string(next)})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, c := range changes {
		if _, err = p.db.ExecContext(ctx, "UPDATE session_staged SET undo_state=? WHERE session_id=? AND undo_state=?", c.next, c.sid, c.old); err != nil {
			return err
		}
	}
	return nil
}

// stagedExpired 是一条到了截止的暂存消息。Sent 为真：它已经被标了「送出」、还没确认交给送达入口。
type stagedExpired struct {
	SessionID string
	Message   stagedq.Message
	Sent      bool
}

// expiredBefore 取所有受理时刻不晚于 cutoffMs 的暂存消息：排队中的（不论自动 / 停止 / 已结束），
// 加上标了送出却没确认交出去的。按会话、受理先后排。
func (s *stagedStore) expiredBefore(ctx context.Context, cutoffMs int64) ([]stagedExpired, error) {
	var out []stagedExpired
	if s.db == nil {
		s.mu.Lock()
		for sid, st := range s.mem {
			for _, m := range st.list.Items {
				if m.At <= cutoffMs {
					out = append(out, stagedExpired{sid, m, false})
				}
			}
			for _, m := range st.undispatched {
				if m.At <= cutoffMs {
					out = append(out, stagedExpired{sid, m, true})
				}
			}
		}
		s.mu.Unlock()
	} else {
		rows, err := s.db.QueryContext(ctx, `SELECT session_id,id,state,text,attachments,at_ms,from_session,owner,source,expand_mentions FROM session_staged_items WHERE at_ms<=? AND (state='waiting' OR state='sent' AND dispatched=0)`, cutoffMs)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var e stagedExpired
			var state string
			var atts sql.NullString
			if err := rows.Scan(&e.SessionID, &e.Message.ID, &state, &e.Message.Text, &atts, &e.Message.At, &e.Message.From, &e.Message.Owner, &e.Message.Source, &e.Message.ExpandMentions); err != nil {
				return nil, err
			}
			if atts.Valid && atts.String != "" {
				if err := json.Unmarshal([]byte(atts.String), &e.Message.Attachments); err != nil {
					return nil, err
				}
			}
			e.Sent = state == "sent"
			out = append(out, e)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(out, func(a, b stagedExpired) int {
		if a.SessionID != b.SessionID {
			if a.SessionID < b.SessionID {
				return -1
			}
			return 1
		}
		return int(a.Message.At - b.Message.At)
	})
	return out, nil
}
