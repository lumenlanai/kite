package relay

import (
	"context"
	"database/sql"
	"errors"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/go-sql-driver/mysql"
	"go.uber.org/zap"
)

var (
	errRecordOnlyGone   = errors.New("record_only_gone")
	errFrozenConvRecord = errors.New("conversation record is frozen")
)

// purgeArchiveAccountsTx returns the accounts in byte order, the order every
// caller taking several accounts' storage locks uses (see convThawAccounts);
// the table's collation does not decide it.
func purgeArchiveAccountsTx(ctx context.Context, tx *sql.Tx, machines []string) ([]string, error) {
	in, args := archiveIDPlaceholders(machines)
	accounts, err := readIDList(ctx, tx, `SELECT DISTINCT account_id FROM session_archives WHERE machine_id IN (`+in+`)
		AND status='archived' AND state='active'`, args...)
	slices.Sort(accounts)
	return slices.Compact(accounts), err
}

func lockMachinePurgeArchivesTx(ctx context.Context, tx *sql.Tx, machines []string) ([]SessionArchive, error) {
	in, args := archiveIDPlaceholders(machines)
	rows, err := tx.QueryContext(ctx, `SELECT id, session_id, account_id, machine_id, machine_name, title, vendor, workspace,
		key_jsonl, key_md, key_meta, status, archive_status, redacted, raw_size, archived_at, digested_at
		FROM session_archives WHERE machine_id IN (`+in+`) AND status='archived' AND state='active'
		ORDER BY account_id, id FOR UPDATE`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanArchives(rows)
}

func convPurgeArchiveStateTx(ctx context.Context, tx *sql.Tx, session string) (active, archived bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM session_archives WHERE session_id=? AND status='archived' AND state='active'),
		EXISTS(SELECT 1 FROM session_archives WHERE session_id=? AND status='archived' AND state<>'purged')`,
		session, session).Scan(&active, &archived)
	return
}

// Check the stream before taking archive row locks or publishing any objects.
func checkConvRecordWritable(ctx context.Context, tx *sql.Tx, session string) error {
	var state string
	err := tx.QueryRowContext(ctx, `SELECT state FROM conv_streams WHERE session_id=? FOR SHARE`, session).Scan(&state)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if state == convDeleted || state == convFrozen {
		return errFrozenConvRecord
	}
	return nil
}

// WithArchiveUpload stores an uploaded archive's objects and index row while
// holding its stream; the row is inserted in the same transaction. Read
// committed keeps the lock on a missing stream from covering a gap.
func (r *mysqlArchiveRepo) WithArchiveUpload(ctx context.Context, row SessionArchive, owner string, hold archiveCredentialHold, put func(context.Context) error) error {
	tx, err := r.pg.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := hold(ctx, tx); err != nil {
		return err
	}
	if _, err := convArchiveUploadAllowed(ctx, tx, row.SessionID, row.AccountID, owner); err != nil {
		return err
	}
	ctx = context.WithValue(ctx, recordTxKey{}, tx)
	if err := put(ctx); err != nil {
		return err
	}
	// The session may have opened a stream and been deleted while the objects
	// were written. Read committed sees that tombstone; on a live stream the
	// shared lock makes a later deletion wait for this row.
	streamed, err := convArchiveUploadAllowed(ctx, tx, row.SessionID, row.AccountID, owner)
	if err != nil {
		return err
	}
	if !streamed {
		if err := holdSessionWithoutStreamTx(ctx, tx, row.SessionID); err != nil {
			return err
		}
	}
	if err := r.Save(ctx, row); err != nil {
		return err
	}
	return tx.Commit()
}

var errArchiveUploadRaced = errors.New("conversation stream opened during archive upload")

// holdSessionWithoutStreamTx keeps a session that has no stream from getting
// one before this upload commits. A first open inserts its stream and then
// waits for this session lock, and a deletion waits on that uncommitted stream,
// so it finds the archive and keeps the conversation. A stream committed
// before the lock was taken refuses the upload instead of locking the stream
// after the session, against every other writer's order.
func holdSessionWithoutStreamTx(ctx context.Context, tx *sql.Tx, session string) error {
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id=? FOR UPDATE`, session).Scan(new(int))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var streamed bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conv_streams WHERE session_id=?)`, session).Scan(&streamed); err != nil {
		return err
	}
	if streamed {
		return errArchiveUploadRaced
	}
	return nil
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
func (r *mysqlArchiveRepo) WithRecordOnlyWrite(ctx context.Context, row SessionArchive, owner string, hold archiveCredentialHold, fn func(context.Context) error) error {
	return r.retryRecordTx(ctx, true, func() error { return r.recordOnlyWrite(ctx, row, owner, hold, fn) })
}

func (r *mysqlArchiveRepo) recordOnlyWrite(ctx context.Context, row SessionArchive, owner string, hold archiveCredentialHold, fn func(context.Context) error) error {
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := hold(ctx, tx); err != nil {
		return err
	}
	if err := checkConvRecordWritable(ctx, tx, row.SessionID); err != nil {
		return err
	}
	// A locking read leaves the transaction snapshot unset until the archive
	// row lock has ordered concurrent writes of the same generation.
	var sess Session
	err = tx.QueryRowContext(ctx, `SELECT machine_id, COALESCE(started_by,'') FROM sessions WHERE id=? FOR SHARE`, row.SessionID).
		Scan(&sess.MachineID, &sess.StartedBy)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if errors.Is(err, sql.ErrNoRows) || sess.MachineID != row.MachineID || archiveAccountFor(owner, sess) != row.AccountID {
		return errRecordOnlyGone
	}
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

func (m *memArchiveRepo) WithRecordOnlyWrite(ctx context.Context, row SessionArchive, _ string, hold archiveCredentialHold, fn func(context.Context) error) error {
	if err := hold(ctx, nil); err != nil {
		return err
	}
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
// backfill that discovered the row before that upload arrived. A daemon upload
// passes hold, which takes the uploading machine's credential first; the
// backfill passes nil.
func (r *mysqlArchiveRepo) WithRecordWrite(ctx context.Context, row SessionArchive, hold archiveCredentialHold, fn func(context.Context) error) error {
	return r.retryRecordTx(ctx, false, func() error { return r.recordWrite(ctx, row, hold, fn) })
}

func (r *mysqlArchiveRepo) recordWrite(ctx context.Context, row SessionArchive, hold archiveCredentialHold, fn func(context.Context) error) error {
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if hold != nil {
		if err := hold(ctx, tx); err != nil {
			return err
		}
	}
	if err := checkConvRecordWritable(ctx, tx, row.SessionID); err != nil {
		return err
	}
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
	covered, err := archivesCoveredByPurgeTicketTx(ctx, tx, row.AccountID, row.ID)
	if err != nil {
		return err
	}
	if covered {
		return errFrozenConvRecord
	}
	if err = fn(context.WithValue(ctx, recordTxKey{}, tx)); err != nil {
		return err
	}
	return tx.Commit()
}

func (m *memArchiveRepo) WithRecordWrite(ctx context.Context, _ SessionArchive, hold archiveCredentialHold, fn func(context.Context) error) error {
	if hold != nil {
		if err := hold(ctx, nil); err != nil {
			return err
		}
	}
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
