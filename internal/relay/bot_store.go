package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
)

type botRow struct {
	wire.BotView
	Owner, IdemKey, ActiveRunID, CatchupSlot, GroupMemberID string
	DeletedAt                                               *time.Time
}

type botRunRow struct {
	wire.BotRunView
	Owner, SlotKey, ClaimID, ReqID string
	Settled                        bool
	AllOK                          bool // 智能体报了一切正常：这次不发结果通知
	UpdatedAt                      time.Time
}

type botRunCursor struct {
	At time.Time
	ID string
}

type botMonth struct {
	Owner     string
	USD       int64
	Runs      int
	LastRunID string
}

type botStore struct {
	db           *sql.DB
	mu           sync.Mutex
	bots         map[string]botRow
	runs         map[string]botRunRow
	months       map[[2]string]botMonth
	timezones    map[string]accountTimezoneRow
	eventCursors map[string]uint64
	// 测试缝：读任务之后插入并发动作、让读运行出错。
	afterGet     func()
	runReadFault func(botRunRow) error
}

func newBotStore(pg *MySQLStore) *botStore {
	s := &botStore{
		bots: make(map[string]botRow), runs: make(map[string]botRunRow), months: make(map[[2]string]botMonth),
		timezones: make(map[string]accountTimezoneRow), eventCursors: make(map[string]uint64),
	}
	if pg != nil {
		s.db = pg.db
	}
	return s
}

const botColumns = "bot_id,owner,name,brief,triggers_json,has_event,machine_id,agent,model,effort,workdir,offline_policy,services_json,deliver_json,run_usd_micros,month_usd_micros,run_minutes,month_runs,state,pause_kind,resume_at,next_due_at,active_run_id,catchup_slot,group_member_id,rev,idem_key,deleted_at,created_at,updated_at"
const botRunColumns = "run_id,bot_id,owner,slot_key,source,event,source_ref,slot_at,state,reason,attempt,max_attempts,retry_at,late_ms,missed_count,claim_id,req_id,started_at,finished_at,duration_ms,carrier,session_id,follow_up_session_id,blocked_json,merged_count,quiet,cost_usd_micros,settled,summary,result_ref,delivered_json,unapplied_json,created_at,updated_at"

func botHasEvent(triggers []wire.BotTrigger) bool {
	return slices.ContainsFunc(triggers, func(t wire.BotTrigger) bool { return t.Kind == "event" })
}

func botJSON(value any) string {
	// All callers pass wire values composed of strings, booleans and integers.
	data, _ := json.Marshal(value)
	return string(data)
}

// botDeliverColumn 是 deliver_json 列的内容：权限档与投递设置放在一起，不另加列。
// 旧版本读到多出的字段会忽略，按只看跑。
type botDeliverColumn struct {
	wire.BotDelivery
	Files string `json:"files,omitempty"`
}

// 权限档与「一切正常」记在 unapplied_json 里，旧界面会跳过认不得的码。
const (
	botRunFilesMark = "files:"
	botRunAllOKMark = "allOk"
)

func botRunMarks(r botRunRow) []string {
	out := slices.Clone(r.Unapplied)
	if r.Files != "" {
		out = append(out, botRunFilesMark+r.Files)
	}
	if r.AllOK {
		out = append(out, botRunAllOKMark)
	}
	return out
}

func (r *botRunRow) readMarks(stored []string) {
	r.Unapplied = nil
	for _, code := range stored {
		if files, ok := strings.CutPrefix(code, botRunFilesMark); ok {
			r.Files = files
		} else if code == botRunAllOKMark {
			r.AllOK = true
		} else {
			r.Unapplied = append(r.Unapplied, code)
		}
	}
}

func botNullable(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func botArgs(b botRow) []any {
	return []any{b.BotID, b.Owner, b.Name, b.Brief, botJSON(b.Triggers), botHasEvent(b.Triggers),
		b.MachineID, b.Agent, b.Model, b.Effort, b.Workdir, b.Offline, botJSON(b.Services), botJSON(botDeliverColumn{b.Deliver, b.Files}),
		b.Limits.RunUSDMicros, b.Limits.MonthUSDMicros, b.Limits.RunMinutes, b.Limits.MonthRuns, b.State, b.PauseKind,
		b.ResumeAt, b.NextAt, botNullable(b.ActiveRunID), botNullable(b.CatchupSlot), botNullable(b.GroupMemberID),
		b.Rev, botNullable(b.IdemKey), b.DeletedAt, b.CreatedAt, b.UpdatedAt}
}

func scanBot(row rowScanner) (botRow, error) {
	var b botRow
	var triggers, services, delivery []byte
	var active, catchup, member, idem sql.NullString
	var hasEvent bool
	err := row.Scan(&b.BotID, &b.Owner, &b.Name, &b.Brief, &triggers, &hasEvent,
		&b.MachineID, &b.Agent, &b.Model, &b.Effort, &b.Workdir, &b.Offline, &services, &delivery,
		&b.Limits.RunUSDMicros, &b.Limits.MonthUSDMicros, &b.Limits.RunMinutes, &b.Limits.MonthRuns,
		&b.State, &b.PauseKind, &b.ResumeAt, &b.NextAt, &active, &catchup, &member, &b.Rev, &idem,
		&b.DeletedAt, &b.CreatedAt, &b.UpdatedAt)
	if err != nil {
		return b, err
	}
	b.ActiveRunID, b.CatchupSlot, b.GroupMemberID, b.IdemKey = active.String, catchup.String, member.String, idem.String
	var column botDeliverColumn
	for _, field := range []struct {
		data []byte
		dest any
	}{
		{triggers, &b.Triggers}, {services, &b.Services}, {delivery, &column},
	} {
		if err := json.Unmarshal(field.data, field.dest); err != nil {
			return b, err
		}
	}
	b.Deliver, b.Files = column.BotDelivery, column.Files
	b.Running = b.ActiveRunID != ""
	return b, nil
}

func botRunArgs(r botRunRow) []any {
	return []any{r.RunID, r.BotID, r.Owner, r.SlotKey, r.Source, r.Event, r.SourceRef, r.SlotAt,
		r.State, r.Reason, r.Attempt, r.MaxAttempts, r.RetryAt, r.LateMs, r.MissedCount, r.ClaimID, r.ReqID,
		r.StartedAt, r.FinishedAt, r.DurationMs, r.Carrier, r.SessionID, r.FollowUpSessionID, botJSON(r.Blocked),
		r.MergedCount, r.Quiet, r.CostUSDMicros, r.Settled, r.Summary, r.ResultRef, botJSON(r.Delivered),
		botJSON(botRunMarks(r)), r.CreatedAt, r.UpdatedAt}
}

func scanBotRun(row rowScanner) (botRunRow, error) {
	var r botRunRow
	var blocked, delivered, unapplied []byte
	var marks []string
	err := row.Scan(&r.RunID, &r.BotID, &r.Owner, &r.SlotKey, &r.Source, &r.Event, &r.SourceRef, &r.SlotAt,
		&r.State, &r.Reason, &r.Attempt, &r.MaxAttempts, &r.RetryAt, &r.LateMs, &r.MissedCount, &r.ClaimID,
		&r.ReqID, &r.StartedAt, &r.FinishedAt, &r.DurationMs, &r.Carrier, &r.SessionID, &r.FollowUpSessionID,
		&blocked, &r.MergedCount, &r.Quiet, &r.CostUSDMicros, &r.Settled, &r.Summary, &r.ResultRef,
		&delivered, &unapplied, &r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return r, err
	}
	for _, field := range []struct {
		data []byte
		dest any
	}{
		{blocked, &r.Blocked}, {delivered, &r.Delivered}, {unapplied, &marks},
	} {
		if err := json.Unmarshal(field.data, field.dest); err != nil {
			return r, err
		}
	}
	r.readMarks(marks)
	return r, nil
}

func botPlaceholders(count int) string {
	return strings.TrimSuffix(strings.Repeat("?,", count), ",")
}

func (s *botStore) transaction(ctx context.Context, outer *sql.Tx, change func(*sql.Tx) error) error {
	if outer != nil {
		return change(outer)
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		return change(nil)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := change(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *botStore) create(ctx context.Context, b botRow) (botRow, error) {
	err := s.transaction(ctx, nil, func(tx *sql.Tx) error {
		if tx == nil {
			total := 0
			for _, existing := range s.bots {
				if existing.Owner != b.Owner {
					continue
				}
				if b.IdemKey != "" && existing.IdemKey == b.IdemKey {
					b = existing
					return nil
				}
				if existing.DeletedAt == nil {
					total++
				}
			}
			if total >= 50 {
				return errBotTooMany
			}
			b.NextAt = botTimePointer(nextDue(b.Triggers, accountTimezoneLocation(s.timezones[b.Owner]), b.CreatedAt))
			s.bots[b.BotID] = b
			return nil
		}
		// Lock the owner's index range to serialize creates with the quota check.
		owned, err := groupSQLRows(tx, ctx, scanBot,
			"SELECT "+botColumns+" FROM kite_bots WHERE owner=? AND deleted_at IS NULL FOR UPDATE", b.Owner)
		if err != nil {
			return err
		}
		if b.IdemKey != "" {
			existing, err := scanBot(tx.QueryRowContext(ctx, "SELECT "+botColumns+
				" FROM kite_bots WHERE owner=? AND idem_key=? FOR UPDATE", b.Owner, b.IdemKey))
			if err == nil {
				b = existing
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if len(owned) >= 50 {
			return errBotTooMany
		}
		tz, err := s.timezoneLocked(ctx, tx, b.Owner)
		if err != nil {
			return err
		}
		b.NextAt = botTimePointer(nextDue(b.Triggers, tz, b.CreatedAt))
		args := botArgs(b)
		_, err = tx.ExecContext(ctx, "INSERT INTO kite_bots ("+botColumns+") VALUES ("+botPlaceholders(len(args))+")", args...)
		return err
	})
	return b, err
}

func (s *botStore) bot(ctx context.Context, tx *sql.Tx, owner, id string, includeDeleted bool) (botRow, error) {
	if s.db == nil {
		b, ok := s.bots[id]
		if !ok || b.Owner != owner || (!includeDeleted && b.DeletedAt != nil) {
			return botRow{}, errBotNotFound
		}
		b.Running = b.ActiveRunID != ""
		return b, nil
	}
	var db groupSQLReader = s.db
	query := "SELECT " + botColumns + " FROM kite_bots WHERE owner=? AND bot_id=?"
	if !includeDeleted {
		query += " AND deleted_at IS NULL"
	}
	if tx != nil {
		db = tx
		query += " FOR UPDATE"
	}
	b, err := scanBot(db.QueryRowContext(ctx, query, owner, id))
	if errors.Is(err, sql.ErrNoRows) {
		err = errBotNotFound
	}
	return b, err
}

func (s *botStore) get(ctx context.Context, owner, id string) (botRow, error) {
	if s.afterGet != nil {
		defer s.afterGet() // 解锁之后才跑
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
	}
	return s.bot(ctx, nil, owner, id, false)
}

func (s *botStore) list(ctx context.Context, owner string) ([]botRow, error) {
	if s.db != nil {
		return groupSQLRows(s.db, ctx, scanBot, "SELECT "+botColumns+
			" FROM kite_bots WHERE owner=? AND deleted_at IS NULL ORDER BY bot_id LIMIT 50", owner)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := make([]botRow, 0)
	for _, b := range s.bots {
		if b.Owner == owner && b.DeletedAt == nil {
			b.Running = b.ActiveRunID != ""
			rows = append(rows, b)
		}
	}
	slices.SortFunc(rows, func(a, b botRow) int { return strings.Compare(a.BotID, b.BotID) })
	return rows, nil
}

func (s *botStore) saveBot(ctx context.Context, tx *sql.Tx, row botRow) error {
	if tx == nil {
		s.bots[row.BotID] = row
		return nil
	}
	args := botArgs(row)
	fields := strings.Split(botColumns, ",")[2:]
	_, err := tx.ExecContext(ctx, "UPDATE kite_bots SET "+strings.Join(fields, "=?,")+"=? WHERE bot_id=? AND owner=?",
		append(args[2:], args[0], args[1])...)
	return err
}

func (s *botStore) mutate(ctx context.Context, owner, id string, change func(*botRow) error) (botRow, error) {
	var b botRow
	err := s.transaction(ctx, nil, func(tx *sql.Tx) error {
		var err error
		b, err = s.bot(ctx, tx, owner, id, true)
		if err != nil {
			return err
		}
		if err := change(&b); err != nil {
			return err
		}
		return s.saveBot(ctx, tx, b)
	})
	return b, err
}

func (s *botStore) update(ctx context.Context, owner, id string, rev uint64, now time.Time, edit func(*botRow)) (botRow, error) {
	return s.mutate(ctx, owner, id, func(row *botRow) error {
		if row.DeletedAt != nil {
			return errBotNotFound
		}
		if row.Rev != rev {
			return errBotRevConflict
		}
		edit(row)
		row.Rev++
		row.UpdatedAt = now
		return nil
	})
}

func (s *botStore) setState(ctx context.Context, owner, id, state string, now time.Time) (botRow, bool, error) {
	var row botRow
	changed := false
	err := s.transaction(ctx, nil, func(tx *sql.Tx) error {
		b, err := s.bot(ctx, tx, owner, id, false)
		if err != nil {
			return err
		}
		row = b
		if b.State == state {
			return nil
		}
		var next *time.Time
		if state == "enabled" {
			tz, err := s.timezoneLocked(ctx, tx, owner)
			if err != nil {
				return err
			}
			currentMonth := now.In(tz).Format("2006-01")
			month, err := s.monthLocked(ctx, tx, owner, id, currentMonth)
			if err != nil {
				return err
			}
			if botMonthLimit(b.Limits, month) {
				return errBotOverLimit
			}
			next = botTimePointer(nextDue(b.Triggers, tz, now))
		}
		b.State, b.PauseKind, b.ResumeAt = state, "", nil
		b.CatchupSlot = ""
		b.NextAt = next
		b.Rev++
		b.UpdatedAt = now
		changed = true
		row = b
		return s.saveBot(ctx, tx, row)
	})
	return row, changed, err
}

func (s *botStore) softDelete(ctx context.Context, owner, id string, now time.Time, expected ...uint64) (botRow, bool, error) {
	changed := false
	row, err := s.mutate(ctx, owner, id, func(b *botRow) error {
		if b.DeletedAt == nil {
			if len(expected) > 0 && b.Rev != expected[0] {
				return errBotRevConflict
			}
			b.State, b.DeletedAt, b.NextAt = "deleted", &now, nil
			b.CatchupSlot = ""
			b.Rev++
			b.UpdatedAt = now
			changed = true
		}
		return nil
	})
	return row, changed, err
}

func (s *botStore) run(ctx context.Context, tx *sql.Tx, owner, runID string) (botRunRow, error) {
	if s.db == nil {
		r, ok := s.runs[runID]
		if !ok || r.Owner != owner {
			return botRunRow{}, errBotNotFound
		}
		return r, nil
	}
	var db groupSQLReader = s.db
	query := "SELECT " + botRunColumns + " FROM kite_bot_runs WHERE owner=? AND run_id=?"
	if tx != nil {
		db = tx
		query += " FOR UPDATE"
	}
	r, err := scanBotRun(db.QueryRowContext(ctx, query, owner, runID))
	if errors.Is(err, sql.ErrNoRows) {
		err = errBotNotFound
	}
	return r, err
}

func (s *botStore) getRun(ctx context.Context, owner, id string) (botRunRow, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
	}
	r, err := s.run(ctx, nil, owner, id)
	if err == nil && s.runReadFault != nil {
		err = s.runReadFault(r)
	}
	return r, err
}

func (s *botStore) saveRun(ctx context.Context, tx *sql.Tx, row botRunRow) error {
	if tx == nil {
		s.runs[row.RunID] = row
		return nil
	}
	args := botRunArgs(row)
	fields := strings.Split(botRunColumns, ",")[3:]
	_, err := tx.ExecContext(ctx, "UPDATE kite_bot_runs SET "+strings.Join(fields, "=?,")+"=? WHERE run_id=? AND bot_id=? AND owner=?",
		append(args[3:], args[0], args[1], args[2])...)
	return err
}

func (s *botStore) casRun(ctx context.Context, owner, id, from, to string, patch func(*botRunRow), accept ...func(botRunRow) bool) (botRunRow, bool, error) {
	var run botRunRow
	changed := false
	err := s.transaction(ctx, nil, func(tx *sql.Tx) error {
		var err error
		run, err = s.run(ctx, tx, owner, id)
		if err != nil || run.State != from {
			return err
		}
		for _, valid := range accept {
			if !valid(run) {
				return nil
			}
		}
		run.State = to
		if patch != nil {
			patch(&run)
		}
		changed = true
		return s.saveRun(ctx, tx, run)
	})
	return run, changed, err
}

func botRunDescending(a, b botRunRow) int {
	if order := b.CreatedAt.Compare(a.CreatedAt); order != 0 {
		return order
	}
	return strings.Compare(b.RunID, a.RunID)
}

func (s *botStore) listRuns(ctx context.Context, owner, id string, before botRunCursor, limit int) ([]botRunRow, error) {
	if s.db != nil {
		query := "SELECT " + botRunColumns + " FROM kite_bot_runs WHERE owner=? AND bot_id=?"
		args := []any{owner, id}
		if !before.At.IsZero() {
			query += " AND (created_at<? OR (created_at=? AND run_id<?))"
			args = append(args, before.At, before.At, before.ID)
		}
		return groupSQLRows(s.db, ctx, scanBotRun, query+" ORDER BY created_at DESC,run_id DESC LIMIT ?", append(args, limit)...)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := make([]botRunRow, 0)
	for _, r := range s.runs {
		if r.Owner == owner && r.BotID == id && (before.At.IsZero() || r.CreatedAt.Before(before.At) ||
			(r.CreatedAt.Equal(before.At) && r.RunID < before.ID)) {
			rows = append(rows, r)
		}
	}
	slices.SortFunc(rows, botRunDescending)
	return rows[:min(len(rows), limit)], nil
}

func (s *botStore) newestRun(ctx context.Context, tx *sql.Tx, b botRow, filter string, args []any, match func(botRunRow) bool) (botRunRow, error) {
	if tx != nil {
		r, err := scanBotRun(tx.QueryRowContext(ctx, "SELECT "+botRunColumns+
			" FROM kite_bot_runs WHERE owner=? AND bot_id=? AND "+filter+" ORDER BY created_at DESC,run_id DESC LIMIT 1 FOR UPDATE",
			append([]any{b.Owner, b.BotID}, args...)...))
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
		return r, err
	}
	var newest botRunRow
	for _, r := range s.runs {
		if r.Owner == b.Owner && r.BotID == b.BotID && match(r) && (newest.RunID == "" || botRunDescending(r, newest) < 0) {
			newest = r
		}
	}
	return newest, nil
}

func (s *botStore) insertRun(ctx context.Context, outer *sql.Tx, owner, id string, r botRunRow, online ...bool) (botRunRow, bool, error) {
	created := false
	err := s.transaction(ctx, outer, func(tx *sql.Tx) error {
		b, err := s.bot(ctx, tx, owner, id, false)
		if err != nil {
			return err
		}
		if len(online) != 0 && !online[0] && r.Source == "try" {
			existing, err := s.newestRun(ctx, tx, b, "slot_key=?", []any{r.SlotKey}, func(old botRunRow) bool { return old.SlotKey == r.SlotKey })
			if err != nil || existing.RunID != "" {
				r = existing
				return err
			}
			return errBotMachineOffline
		}
		r, created, err = s.insertRunLocked(ctx, tx, &b, r)
		if err != nil || !created {
			return err
		}
		return s.saveBot(ctx, tx, b)
	})
	return r, created, err
}

func (s *botStore) insertRunLocked(ctx context.Context, tx *sql.Tx, b *botRow, r botRunRow) (botRunRow, bool, error) {
	existing, err := s.newestRun(ctx, tx, *b, "slot_key=?", []any{r.SlotKey}, func(old botRunRow) bool { return old.SlotKey == r.SlotKey })
	if err != nil || existing.RunID != "" {
		return existing, false, err
	}
	if b.State != "enabled" {
		if r.Source != "try" {
			return r, false, nil
		}
		// 用户自己暂停的只停触发，试跑照样能跑，本月上限照算；因上限停下的不能试跑。
		if b.State != "paused" {
			return r, false, errBotPaused
		}
		tz, err := s.timezoneLocked(ctx, tx, b.Owner)
		if err != nil {
			return r, false, err
		}
		month, err := s.monthLocked(ctx, tx, b.Owner, b.BotID, r.CreatedAt.In(tz).Format("2006-01"))
		if err != nil {
			return r, false, err
		}
		if botMonthLimit(b.Limits, month) {
			return r, false, errBotOverLimit
		}
	}
	if r.Event != "" && r.Event != "group_mention" && r.Source == "event" {
		cutoff := r.CreatedAt.Add(-30 * time.Minute)
		existing, err = s.newestRun(ctx, tx, *b, "event=? AND source_ref=? AND created_at>=?",
			[]any{r.Event, r.SourceRef, cutoff}, func(old botRunRow) bool {
				return old.Event == r.Event && old.SourceRef == r.SourceRef && !old.CreatedAt.Before(cutoff)
			})
		if err != nil {
			return r, false, err
		}
	}
	if existing.RunID == "" && b.ActiveRunID != "" {
		if r.Source == "try" {
			return r, false, errBotBusy
		}
		active, err := s.run(ctx, tx, b.Owner, b.ActiveRunID)
		if err != nil {
			return r, false, err
		}
		existing, err = s.newestRun(ctx, tx, *b, "state='skipped' AND created_at>=?", []any{active.CreatedAt}, func(old botRunRow) bool {
			return old.State == "skipped" && !old.CreatedAt.Before(active.CreatedAt)
		})
		if err != nil {
			return r, false, err
		}
		r.State, r.Reason = "skipped", "previous_running"
	}
	if existing.RunID != "" {
		existing.MergedCount++
		return existing, false, s.saveRun(ctx, tx, existing)
	}
	r.BotID, r.Owner = b.BotID, b.Owner
	if tx != nil {
		args := botRunArgs(r)
		_, err := tx.ExecContext(ctx, "INSERT INTO kite_bot_runs ("+botRunColumns+") VALUES ("+botPlaceholders(len(args))+")", args...)
		if groupDuplicateRow(err) {
			return s.findExistingSlot(ctx, tx, *b, r.SlotKey)
		}
		if err != nil {
			return r, false, err
		}
	} else {
		s.runs[r.RunID] = r
	}
	switch {
	case r.State == "queued":
		b.ActiveRunID = r.RunID
	case r.State == "missed" && b.Offline == "catch_up" && !strings.HasPrefix(r.SlotKey, "ev:gap:"):
		b.CatchupSlot = r.SlotKey
	}
	return r, true, nil
}

func (s *botStore) findExistingSlot(ctx context.Context, tx *sql.Tx, b botRow, slot string) (botRunRow, bool, error) {
	r, err := s.newestRun(ctx, tx, b, "slot_key=?", []any{slot}, func(r botRunRow) bool { return r.SlotKey == slot })
	return r, false, err
}

func (s *botStore) monthOf(ctx context.Context, owner, id, month string) (botMonth, error) {
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
	}
	return s.monthLocked(ctx, nil, owner, id, month)
}

func (s *botStore) monthLocked(ctx context.Context, tx *sql.Tx, owner, id, month string) (botMonth, error) {
	if s.db == nil {
		value := s.months[[2]string{id, month}]
		if value.Owner != owner {
			return botMonth{}, nil
		}
		return value, nil
	}
	var db groupSQLReader = s.db
	if tx != nil {
		db = tx
	}
	var value botMonth
	err := db.QueryRowContext(ctx, "SELECT owner,usd_micros,runs,last_run_id FROM kite_bot_months WHERE owner=? AND bot_id=? AND month=?",
		owner, id, month).Scan(&value.Owner, &value.USD, &value.Runs, &value.LastRunID)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return value, err
}

func (s *botStore) settleCost(ctx context.Context, owner, botID, runID string, now time.Time) (string, error) {
	pauseKind := ""
	err := s.transaction(ctx, nil, func(tx *sql.Tx) error {
		b, err := s.bot(ctx, tx, owner, botID, true)
		if err != nil {
			return err
		}
		r, err := s.run(ctx, tx, owner, runID)
		if err != nil || r.Settled || r.BotID != botID || (r.State != "done" && r.State != "failed") {
			return err
		}
		var cost int64
		if r.CostUSDMicros != nil {
			cost = *r.CostUSDMicros
		}
		tz, err := s.timezoneLocked(ctx, tx, owner)
		if err != nil {
			return err
		}
		local := now.In(tz)
		month := local.Format("2006-01")
		var value botMonth
		if tx == nil {
			key := [2]string{botID, month}
			value = s.months[key]
			if value.LastRunID != runID {
				value = botMonth{Owner: owner, USD: value.USD + cost, Runs: value.Runs + 1, LastRunID: runID}
				s.months[key] = value
			}
		} else {
			_, err := tx.ExecContext(ctx, `INSERT INTO kite_bot_months (bot_id,month,owner,usd_micros,runs,last_run_id,updated_at)
				VALUES (?,?,?,?,1,?,?) ON DUPLICATE KEY UPDATE usd_micros=usd_micros+IF(last_run_id=?,0,?),
				runs=runs+IF(last_run_id=?,0,1),last_run_id=?,updated_at=?`, botID, month, owner, cost, runID, now,
				runID, cost, runID, runID, now)
			if err != nil {
				return err
			}
			if err := tx.QueryRowContext(ctx, "SELECT usd_micros,runs FROM kite_bot_months WHERE owner=? AND bot_id=? AND month=?",
				owner, botID, month).Scan(&value.USD, &value.Runs); err != nil {
				return err
			}
		}
		r.Settled = true
		if b.ActiveRunID == runID {
			b.ActiveRunID = ""
		}
		if b.State == "enabled" {
			switch {
			case botMonthLimit(b.Limits, value):
				pauseKind = "month"
				resume := botWallTime(time.Date(local.Year(), local.Month()+1, 1, 0, 0, 0, 0, time.UTC), tz)
				b.ResumeAt = &resume
			case r.Reason == botReasonRunTimeCap || r.Reason == "bot_limit_reached" || (b.Limits.RunUSDMicros > 0 && cost > b.Limits.RunUSDMicros):
				pauseKind = "run"
			}
			if pauseKind != "" {
				b.State, b.PauseKind, b.NextAt, b.CatchupSlot = "paused_limit", pauseKind, nil, ""
				b.Rev++
				b.UpdatedAt = now
			}
		}
		if err := s.saveRun(ctx, tx, r); err != nil {
			return err
		}
		return s.saveBot(ctx, tx, b)
	})
	return pauseKind, err
}

func botMonthLimit(limits wire.BotLimits, month botMonth) bool {
	return (limits.MonthUSDMicros > 0 && month.USD >= limits.MonthUSDMicros) ||
		(limits.MonthRuns > 0 && month.Runs >= limits.MonthRuns)
}

func (s *botStore) purgeMemoryOwner(owner string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, b := range s.bots {
		if b.Owner == owner {
			delete(s.bots, id)
		}
	}
	for id, r := range s.runs {
		if r.Owner == owner {
			delete(s.runs, id)
		}
	}
	for key, month := range s.months {
		if month.Owner == owner {
			delete(s.months, key)
		}
	}
	delete(s.timezones, owner)
	delete(s.eventCursors, owner)
}
