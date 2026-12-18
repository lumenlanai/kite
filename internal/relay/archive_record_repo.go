package relay

import (
	"context"
	"database/sql"
	"sort"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// ArchiveRecordState 是归档行上的记录索引（session_archives 的 record_* 列）。
// 记录对象本身在 sessions/ 前缀下，这里只有状态与元信息。
type ArchiveRecordState struct {
	State   string // ready / pending / failed / superseded / none；空 = 还没整理
	Source  string // native / legacy / legacy_text
	Version int
	Items   int
	Digest  string // gzip 前 JSON 的 sha256，也是历史视图的纪元（rec:<digest>）
	Failure string // object_missing / decode_failed / schema_invalid / message_loss
	At      time.Time
}

// archiveRecordStore 是记录索引的读写面。单独一个小接口、不进 ArchiveRepo 主契约：
// 只有回看这一路用它，让归档主契约替它变宽不划算（与 archiveTitleStore 同一取法）。
type archiveRecordStore interface {
	WithRecordWrite(context.Context, SessionArchive, archiveCredentialHold, func(context.Context) error) error
	WithRecordOnlyWrite(context.Context, SessionArchive, string, archiveCredentialHold, func(context.Context) error) error
	ArchiveRecordState(context.Context, string) (ArchiveRecordState, bool, error)
	// CurrentRecordArchive 取某会话最新的一条未删归档与它的记录状态（R1：一份对话一份当前记录）。
	CurrentRecordArchive(ctx context.Context, accountID, sessionID string) (SessionArchive, ArchiveRecordState, bool, error)
	// LatestArchiveBySession 按会话编号取最新一条未删归档（不带 owner 过滤；调用方再用 archiveVisibleTo 守门）。
	LatestArchiveBySession(ctx context.Context, sessionID string) (SessionArchive, bool, error)
	ArchiveDeletedBySession(ctx context.Context, sessionID string) (bool, error)
	// SetArchiveRecord 写一条归档行的记录状态；state=ready 时把同会话其它 ready 行标为 superseded。
	SetArchiveRecord(ctx context.Context, row SessionArchive, st ArchiveRecordState) error
	// ClearArchiveRecord 把一条归档行的记录置回「还没整理」（record_* 全部 NULL），并删掉它的检索块。
	// 脱敏重洗之后用：旧记录是从洗前正文派生的，留着会一直读旧派生。
	ClearArchiveRecord(ctx context.Context, row SessionArchive) error
	// ArchivesMissingRecord 取还没整理过的归档行（record_state IS NULL），按 (archived_at,id) 升序，
	// 从游标 (afterArchivedAt, afterID) 之后开始，limit 条；游标零值表示从头。
	ArchivesMissingRecord(ctx context.Context, afterArchivedAt time.Time, afterID string, limit int) ([]SessionArchive, error)
	// RecordStateCounts 数各记录状态的行数（后台补算的进度读回）。
	RecordStateCounts(ctx context.Context) (map[string]int, error)
	// RecordFailures 取最近失败的归档编号与原因码（进度读回用）。
	RecordFailures(ctx context.Context, limit int) (map[string]string, error)
}

func (r *mysqlArchiveRepo) CurrentRecordArchive(_ context.Context, accountID, sessionID string) (SessionArchive, ArchiveRecordState, bool, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	row, st, err := scanArchiveRecord(r.pg.db.QueryRowContext(ctx, `
		SELECT `+archiveRecordColumns+`
		  FROM session_archives
		  WHERE account_id=? AND session_id=? AND status='archived'
		  ORDER BY archived_at DESC, id DESC LIMIT 1`, accountID, sessionID))
	if err == sql.ErrNoRows {
		return SessionArchive{}, ArchiveRecordState{}, false, nil
	}
	if err != nil {
		return SessionArchive{}, ArchiveRecordState{}, false, err
	}
	return row, st, true, nil
}

func (r *mysqlArchiveRepo) LatestArchiveBySession(_ context.Context, sessionID string) (SessionArchive, bool, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	row, _, err := scanArchiveRecord(r.pg.db.QueryRowContext(ctx, `
		SELECT `+archiveRecordColumns+`
		  FROM session_archives
		  WHERE session_id=? AND status='archived'
		  ORDER BY archived_at DESC, id DESC LIMIT 1`, sessionID))
	if err == sql.ErrNoRows {
		return SessionArchive{}, false, nil
	}
	if err != nil {
		return SessionArchive{}, false, err
	}
	return row, true, nil
}

func (r *mysqlArchiveRepo) ArchiveDeletedBySession(_ context.Context, sessionID string) (bool, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	var found int
	err := r.pg.db.QueryRowContext(ctx, `SELECT 1 FROM session_archives WHERE session_id=? AND status='deleted' LIMIT 1`, sessionID).Scan(&found)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

func (m *memArchiveRepo) ArchiveDeletedBySession(_ context.Context, sessionID string) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, a := range m.rows {
		if a.SessionID == sessionID && a.Status == archiveStatusDeleted {
			return true, nil
		}
	}
	return false, nil
}

const archiveRecordColumns = `id, session_id, account_id, machine_id, machine_name, title, vendor, workspace,
	key_jsonl, key_md, key_meta, status, archive_status, redacted, raw_size, archived_at,
	COALESCE(record_state,''), COALESCE(record_source,''), COALESCE(record_version,0),
	COALESCE(record_items,0), COALESCE(record_digest,''), COALESCE(record_failure,''), record_at`

func scanArchiveRecord(row interface{ Scan(...any) error }) (SessionArchive, ArchiveRecordState, error) {
	var a SessionArchive
	var st ArchiveRecordState
	var recordAt sql.NullTime
	err := row.Scan(&a.ID, &a.SessionID, &a.AccountID, &a.MachineID, &a.MachineName, &a.Title, &a.Vendor, &a.Workspace,
		&a.KeyJSONL, &a.KeyMD, &a.KeyMeta, &a.Status, &a.StorageStatus, &a.Redacted, &a.RawSize, &a.ArchivedAt,
		&st.State, &st.Source, &st.Version, &st.Items, &st.Digest, &st.Failure, &recordAt)
	if err != nil {
		return SessionArchive{}, ArchiveRecordState{}, err
	}
	a.ArchivedAt = a.ArchivedAt.UTC()
	if recordAt.Valid {
		st.At = recordAt.Time.UTC()
	}
	return a, st, nil
}

func (r *mysqlArchiveRepo) SetArchiveRecord(ctx context.Context, row SessionArchive, st ArchiveRecordState) error {
	if recordTx(ctx) == nil {
		return r.WithRecordWrite(ctx, row, nil, func(ctx context.Context) error { return r.SetArchiveRecord(ctx, row, st) })
	}
	tx := recordTx(ctx)
	if st.State == wire.ConvRecordStateReady {
		var newer bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM session_archives WHERE account_id=? AND session_id=? AND status='archived' AND (archived_at>? OR (archived_at=? AND id>?)))`, row.AccountID, row.SessionID, row.ArchivedAt, row.ArchivedAt, row.ID).Scan(&newer); err != nil {
			return err
		}
		if newer {
			st.State = wire.ConvRecordStateSuperseded
		}
	}
	where := "id=?"
	if missing, _ := ctx.Value(missingRecordKey{}).(bool); missing {
		where += " AND record_state IS NULL"
	}
	result, err := tx.ExecContext(ctx, `UPDATE session_archives SET record_state=?, record_source=?, record_version=?, record_items=?, record_digest=?, record_failure=?, record_at=? WHERE `+where, st.State, nullableRecordString(st.Source), st.Version, st.Items, nullableRecordString(st.Digest), nullableRecordString(st.Failure), st.At.UTC(), row.ID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	if st.State == wire.ConvRecordStateReady {
		if _, err = tx.ExecContext(ctx, `UPDATE session_archives SET record_state='superseded' WHERE account_id=? AND session_id=? AND record_state='ready' AND (archived_at<? OR (archived_at=? AND id<?))`, row.AccountID, row.SessionID, row.ArchivedAt, row.ArchivedAt, row.ID); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `DELETE t FROM session_record_text t JOIN session_archives a ON a.id=t.archive_id WHERE a.account_id=? AND a.session_id=? AND a.record_state='superseded'`, row.AccountID, row.SessionID)
	return err
}

func nullableRecordString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (r *mysqlArchiveRepo) ClearArchiveRecord(_ context.Context, row SessionArchive) error {
	ctx, cancel := r.queryCtx()
	defer cancel()
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `DELETE FROM session_record_text WHERE archive_id=?`, row.ID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE session_archives
		   SET record_state=NULL, record_source=NULL, record_version=NULL, record_items=NULL,
		       record_digest=NULL, record_failure=NULL, record_at=NULL
		 WHERE id=?`, row.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// ArchivesMissingRecord 只挑加锁写入时也认的那些行（status=archived 且 state=active，见 WithRecordWrite）：
// 回收站里的归档补不了，挑出来就会永远卡在队头，后面的全轮不到；恢复后回到 active 自然会被补上。
func (r *mysqlArchiveRepo) ArchivesMissingRecord(_ context.Context, afterArchivedAt time.Time, afterID string, limit int) ([]SessionArchive, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	if afterArchivedAt.IsZero() {
		// MySQL DATETIME 的最小值：零值游标等同于从头扫，比较式不用分支。
		afterArchivedAt = time.Date(1000, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	rows, err := r.pg.db.QueryContext(ctx, `
		SELECT id, session_id, account_id, machine_id, machine_name, title, vendor, workspace,
		       key_jsonl, key_md, key_meta, status, archive_status, redacted, raw_size, archived_at, digested_at
		  FROM session_archives
		 WHERE status='archived' AND state='active' AND record_state IS NULL
		   AND (archived_at > ? OR (archived_at = ? AND id > ?))
		 ORDER BY archived_at ASC, id ASC LIMIT ?`, afterArchivedAt, afterArchivedAt, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanArchives(rows)
}

func (r *mysqlArchiveRepo) RecordStateCounts(_ context.Context) (map[string]int, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	rows, err := r.pg.db.QueryContext(ctx, `
		SELECT COALESCE(record_state,'pending'), COUNT(*)
		  FROM session_archives WHERE status='archived' GROUP BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			return nil, err
		}
		out[state] = n
	}
	return out, rows.Err()
}

func (r *mysqlArchiveRepo) RecordFailures(_ context.Context, limit int) (map[string]string, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	rows, err := r.pg.db.QueryContext(ctx, `
		SELECT id, COALESCE(record_failure,'')
		  FROM session_archives
		 WHERE status='archived' AND record_state='failed'
		 ORDER BY record_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, code string
		if err := rows.Scan(&id, &code); err != nil {
			return nil, err
		}
		out[id] = code
	}
	return out, rows.Err()
}

// ── 内存实现（dev / 无 DSN / 单测）──

func (m *memArchiveRepo) CurrentRecordArchive(_ context.Context, accountID, sessionID string) (SessionArchive, ArchiveRecordState, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var best SessionArchive
	var found bool
	for _, a := range m.rows {
		if a.AccountID != accountID || a.SessionID != sessionID || a.Status != archiveStatusArchived {
			continue
		}
		if !found || a.ArchivedAt.After(best.ArchivedAt) || (a.ArchivedAt.Equal(best.ArchivedAt) && a.ID > best.ID) {
			best, found = a, true
		}
	}
	if !found {
		return SessionArchive{}, ArchiveRecordState{}, false, nil
	}
	return best, m.recordState[best.ID], true, nil
}

func (m *memArchiveRepo) LatestArchiveBySession(_ context.Context, sessionID string) (SessionArchive, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var best SessionArchive
	var found bool
	for _, a := range m.rows {
		if a.SessionID != sessionID || a.Status != archiveStatusArchived {
			continue
		}
		if !found || a.ArchivedAt.After(best.ArchivedAt) || (a.ArchivedAt.Equal(best.ArchivedAt) && a.ID > best.ID) {
			best, found = a, true
		}
	}
	return best, found, nil
}

func (m *memArchiveRepo) SetArchiveRecord(ctx context.Context, row SessionArchive, st ArchiveRecordState) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.recordState == nil {
		m.recordState = map[string]ArchiveRecordState{}
	}
	if missing, _ := ctx.Value(missingRecordKey{}).(bool); missing && m.recordState[row.ID].State != "" {
		return nil
	}
	if st.State == wire.ConvRecordStateReady {
		for _, a := range m.rows {
			if a.AccountID != row.AccountID || a.SessionID != row.SessionID || a.Status != archiveStatusArchived || a.ID == row.ID {
				continue
			}
			if a.ArchivedAt.After(row.ArchivedAt) || (a.ArchivedAt.Equal(row.ArchivedAt) && a.ID > row.ID) {
				st.State = wire.ConvRecordStateSuperseded
				break
			}
		}
	}
	m.recordState[row.ID] = st
	if st.State == wire.ConvRecordStateReady {
		for _, a := range m.rows {
			if a.AccountID == row.AccountID && a.SessionID == row.SessionID && (a.ArchivedAt.Before(row.ArchivedAt) || (a.ArchivedAt.Equal(row.ArchivedAt) && a.ID < row.ID)) {
				cur := m.recordState[a.ID]
				if cur.State == wire.ConvRecordStateReady {
					cur.State = wire.ConvRecordStateSuperseded
					m.recordState[a.ID] = cur
				}
			}
		}
	}
	return nil
}

func (m *memArchiveRepo) ClearArchiveRecord(_ context.Context, row SessionArchive) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.recordState, row.ID)
	return nil
}

func (m *memArchiveRepo) ArchivesMissingRecord(_ context.Context, afterArchivedAt time.Time, afterID string, limit int) ([]SessionArchive, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []SessionArchive{}
	for _, a := range m.rows {
		if a.Status != archiveStatusArchived || m.recordState[a.ID].State != "" {
			continue
		}
		if !afterArchivedAt.IsZero() && (a.ArchivedAt.Before(afterArchivedAt) || (a.ArchivedAt.Equal(afterArchivedAt) && a.ID <= afterID)) {
			continue
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ArchivedAt.Equal(out[j].ArchivedAt) {
			return out[i].ArchivedAt.Before(out[j].ArchivedAt)
		}
		return out[i].ID < out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *memArchiveRepo) RecordStateCounts(_ context.Context) (map[string]int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := map[string]int{}
	for _, a := range m.rows {
		if a.Status != archiveStatusArchived {
			continue
		}
		state := m.recordState[a.ID].State
		if state == "" {
			state = wire.ConvRecordStatePending
		}
		out[state]++
	}
	return out, nil
}

func (m *memArchiveRepo) RecordFailures(_ context.Context, limit int) (map[string]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := map[string]string{}
	for id, st := range m.recordState {
		if st.State == wire.ConvRecordStateFailed {
			out[id] = st.Failure
		}
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}
