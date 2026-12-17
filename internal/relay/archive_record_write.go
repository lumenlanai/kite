package relay

import (
	"context"
	"database/sql"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/go-sql-driver/mysql"
	"go.uber.org/zap"
)

var (
	errRecordOnlyGone   = errors.New("record_only_gone")
	errFrozenConvRecord = errors.New("conversation record is frozen")
)

// Every path that holds both locks takes the conversation stream before its
// archive rows: ingesting an End, sealing an overdue stream, publishing the last
// archive part, thawing, purging an item and this deletion ticket. A path that
// holds only archive rows may read the stream but never locks it.
func lockPurgeArchiveRows(ctx context.Context, tx *sql.Tx, owner string, ids []string) error {
	in, args := archiveIDPlaceholders(ids)
	rows, err := tx.QueryContext(ctx, `SELECT id FROM session_archives WHERE account_id=? AND id IN (`+in+`) ORDER BY id FOR UPDATE`,
		append([]any{owner}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Check the stream while holding the archive rows, before any callback can
// publish an object. The read does not lock the stream: a ticket freezing it
// waits for these rows, and lists this record's object once it gets them.
func checkConvRecordWritable(ctx context.Context, tx *sql.Tx, row SessionArchive) error {
	var frozen bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conv_streams
		WHERE session_id=? AND owner=? AND state='frozen')`, row.SessionID, row.AccountID).Scan(&frozen); err != nil {
		return err
	}
	if frozen {
		return errFrozenConvRecord
	}
	return nil
}

// WithArchiveUpload stores an uploaded archive's objects and index row while
// holding its stream; the row is inserted in the same transaction. Read
// committed keeps the lock on a missing stream from covering a gap.
func (r *mysqlArchiveRepo) WithArchiveUpload(ctx context.Context, row SessionArchive, owner string, put func(context.Context) error) error {
	tx, err := r.pg.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := convArchiveUploadAllowed(ctx, tx, row.SessionID, row.AccountID, owner); err != nil {
		return err
	}
	ctx = context.WithValue(ctx, recordTxKey{}, tx)
	if err := put(ctx); err != nil {
		return err
	}
	if err := r.Save(ctx, row); err != nil {
		return err
	}
	return tx.Commit()
}

// recordTxRetries bounds whole-transaction retries. Two uploads of the same
// missing row both take the gap lock in SELECT ... FOR UPDATE and then insert,
// so MySQL rolls one back with a deadlock (1213) or lock wait timeout (1205);
// the retried transaction can be chosen again while the winner finishes, so
// each retry waits a random, growing pause to spread the losers apart.
const recordTxRetries = 5

func (r *mysqlArchiveRepo) retryRecordTx(ctx context.Context, duplicate bool, write func() error) error {
	for attempt := 0; ; attempt++ {
		err := write()
		var me *mysql.MySQLError
		if !errors.As(err, &me) || !(me.Number == 1213 || me.Number == 1205 || duplicate && me.Number == 1062) {
			return err
		}
		if attempt == recordTxRetries || ctx.Err() != nil {
			if r.pg != nil && r.pg.log != nil {
				r.pg.log.Warn("会话记录写入事务重试后仍失败", zap.Uint16("mysqlError", me.Number), zap.Int("attempts", attempt+1))
			}
			return err
		}
		pause := time.Duration(attempt+1) * (10*time.Millisecond + time.Duration(rand.Int64N(int64(30*time.Millisecond))))
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pause):
		}
	}
}

// A record-only generation is inserted and indexed in the same transaction.
// A duplicate insert can arise when two transactions initially saw no rows.
// Retry the entire transaction; never upsert a deleted generation.
func (r *mysqlArchiveRepo) WithRecordOnlyWrite(ctx context.Context, row SessionArchive, fn func(context.Context) error) error {
	return r.retryRecordTx(ctx, true, func() error { return r.recordOnlyWrite(ctx, row, fn) })
}

func (r *mysqlArchiveRepo) recordOnlyWrite(ctx context.Context, row SessionArchive, fn func(context.Context) error) error {
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT id,status,state FROM session_archives WHERE account_id=? AND session_id=? ORDER BY archived_at,id FOR UPDATE`, row.AccountID, row.SessionID)
	if err != nil {
		return err
	}
	found, eligible := false, false
	for rows.Next() {
		var id, status, state string
		if err = rows.Scan(&id, &status, &state); err != nil {
			rows.Close()
			return err
		}
		if id == row.ID {
			found, eligible = true, status == archiveStatusArchived && state == "active"
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if found && !eligible {
		return errRecordOnlyGone
	}
	if err := checkConvRecordWritable(ctx, tx, row); err != nil {
		return err
	}
	if !found {
		_, err = tx.ExecContext(ctx, `INSERT INTO session_archives (id,session_id,account_id,machine_id,machine_name,title,vendor,workspace,key_jsonl,key_md,key_meta,status,archive_status,redacted,raw_size,archived_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, row.ID, row.SessionID, row.AccountID, row.MachineID, row.MachineName, row.Title, row.Vendor, row.Workspace, row.KeyJSONL, row.KeyMD, row.KeyMeta, row.Status, row.StorageStatus, row.Redacted, row.RawSize, row.ArchivedAt)
		if err != nil {
			return err
		}
	}
	if err = fn(context.WithValue(ctx, recordTxKey{}, tx)); err != nil {
		return err
	}
	return tx.Commit()
}

func (m *memArchiveRepo) WithRecordOnlyWrite(ctx context.Context, row SessionArchive, fn func(context.Context) error) error {
	m.recordWriteMu.Lock()
	defer m.recordWriteMu.Unlock()
	m.mu.Lock()
	old, found := m.rows[row.ID]
	if found && old.Status != archiveStatusArchived {
		m.mu.Unlock()
		return errRecordOnlyGone
	}
	states := make(map[string]ArchiveRecordState, len(m.recordState))
	for id, st := range m.recordState {
		states[id] = st
	}
	if !found {
		m.rows[row.ID] = row
	}
	m.mu.Unlock()
	if err := fn(ctx); err != nil {
		m.mu.Lock()
		if !found {
			delete(m.rows, row.ID)
		}
		m.recordState = states
		m.mu.Unlock()
		return err
	}
	return nil
}

type recordTxKey struct{}
type missingRecordKey struct{}

func recordTx(ctx context.Context) *sql.Tx { tx, _ := ctx.Value(recordTxKey{}).(*sql.Tx); return tx }

// Hold the session's archive rows through object replacement, state and text
// indexing. A native upload on another relay therefore cannot race a legacy
// backfill that discovered the row before that upload arrived.
func (r *mysqlArchiveRepo) WithRecordWrite(ctx context.Context, row SessionArchive, fn func(context.Context) error) error {
	return r.retryRecordTx(ctx, false, func() error { return r.recordWrite(ctx, row, fn) })
}

func (r *mysqlArchiveRepo) recordWrite(ctx context.Context, row SessionArchive, fn func(context.Context) error) error {
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT id,status,state FROM session_archives WHERE account_id=? AND session_id=? ORDER BY archived_at,id FOR UPDATE`, row.AccountID, row.SessionID)
	if err != nil {
		return err
	}
	eligible := false
	for rows.Next() {
		var id, status, state string
		if err = rows.Scan(&id, &status, &state); err != nil {
			rows.Close()
			return err
		}
		if id == row.ID && status == archiveStatusArchived && state == "active" {
			eligible = true
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if !eligible {
		return sql.ErrNoRows
	}
	if err := checkConvRecordWritable(ctx, tx, row); err != nil {
		return err
	}
	if err = fn(context.WithValue(ctx, recordTxKey{}, tx)); err != nil {
		return err
	}
	return tx.Commit()
}

func (m *memArchiveRepo) WithRecordWrite(ctx context.Context, _ SessionArchive, fn func(context.Context) error) error {
	m.recordWriteMu.Lock()
	defer m.recordWriteMu.Unlock()
	return fn(ctx)
}

func (r *mysqlArchiveRepo) ArchiveRecordState(ctx context.Context, id string) (ArchiveRecordState, bool, error) {
	var st ArchiveRecordState
	var err error
	if tx := recordTx(ctx); tx != nil {
		_, st, err = scanArchiveRecord(tx.QueryRowContext(ctx, `SELECT `+archiveRecordColumns+` FROM session_archives WHERE id=?`, id))
	} else {
		_, st, err = scanArchiveRecord(r.pg.db.QueryRowContext(ctx, `SELECT `+archiveRecordColumns+` FROM session_archives WHERE id=?`, id))
	}
	if err == sql.ErrNoRows {
		return st, false, nil
	}
	return st, err == nil, err
}

func (m *memArchiveRepo) ArchiveRecordState(_ context.Context, id string) (ArchiveRecordState, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.rows[id]
	return m.recordState[id], ok, nil
}
