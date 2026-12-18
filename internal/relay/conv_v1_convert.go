package relay

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

const (
	convV1Batch    = 20
	convConverting = "converting"
	// Match CurrentRecordArchive, including its ordering of archived rows.
	convV1Eligible = `status='archived' AND state='active' AND record_state='ready' AND record_version=1`
	convV1Current  = `NOT EXISTS (SELECT 1 FROM session_archives newer
		WHERE newer.account_id=a.account_id AND newer.session_id=a.session_id AND newer.status='archived'
		AND (newer.archived_at>a.archived_at OR (newer.archived_at=a.archived_at AND newer.id>a.id)))`
)

var (
	convV1SwitchLockWait = 3
	errConvV1Ineligible  = errors.New("archive changed before staging conversion")
	errConvV1Busy        = errors.New("conversion database lock contention")
)

type convV1Converter struct {
	after        string
	beforeSwitch func() error
}

func v1cStagingID(archiveID string) string { return "v1c:" + archiveID }

func isConvV1Stage(id string) bool { return strings.HasPrefix(id, "v1c:") }

func legacyRecordProgress(ctx context.Context, db *sql.DB, owner *string) (wire.LegacyRecordProgress, error) {
	var progress wire.LegacyRecordProgress
	query := `SELECT COUNT(*),COALESCE(SUM(record_failure LIKE 'v1c!_%' ESCAPE '!'),0)
		FROM session_archives a WHERE ` + convV1Eligible + ` AND ` + convV1Current
	var args []any
	if owner != nil {
		query += ` AND account_id=?`
		args = append(args, *owner)
	}
	err := db.QueryRowContext(ctx, query, args...).Scan(&progress.Remaining, &progress.Failed)
	return progress, err
}

func (a *App) convertConvV1(ctx context.Context) (schedule.Outcome, error) {
	db := a.sqlDB()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := cleanAbandonedConvV1(ctx, db, time.Now().Add(convV1StageReapWork)); err != nil {
		return schedule.Failed, err
	}
	progress, err := legacyRecordProgress(ctx, db, nil)
	if err != nil {
		return schedule.Failed, err
	}
	a.metrics.convV1Remaining.Set(float64(progress.Remaining))
	state := &a.convV1
	rows, err := db.QueryContext(ctx, `SELECT `+archiveRecordColumns+` FROM session_archives WHERE `+convV1Eligible+`
		AND (record_failure IS NULL OR record_at<=NOW(6)-INTERVAL 1 HOUR) AND id>? ORDER BY id LIMIT ?`, state.after, convV1Batch)
	if err != nil {
		return schedule.Failed, err
	}
	defer rows.Close()
	var batch []SessionArchive
	for rows.Next() {
		row, _, err := scanArchiveRecord(rows)
		if err != nil {
			return schedule.Failed, err
		}
		batch = append(batch, row)
	}
	if err := rows.Err(); err != nil {
		return schedule.Failed, err
	}
	outcome := schedule.Idle
	for _, row := range batch {
		if ctx.Err() != nil {
			return outcome, nil
		}
		repo, ok := a.archiveRepo.(archiveRecordStore)
		if !ok {
			return schedule.Failed, errors.New("v1 record index unavailable")
		}
		current, _, found, err := repo.CurrentRecordArchive(ctx, row.AccountID, row.SessionID)
		if err != nil {
			return schedule.Failed, err
		}
		if found && current.ID == row.ID {
			code, detail := a.convertConvV1Record(ctx, db, row, state.beforeSwitch)
			if ctx.Err() != nil {
				return outcome, nil
			}
			if code != "" {
				a.log.Warn("v1 conversation conversion stopped", zap.String("archive", row.ID), zap.String("code", code),
					zap.String("detail", redact.SafeRequestError(detail)))
				if code != "v1c_busy" {
					if _, err := db.ExecContext(ctx, `UPDATE session_archives SET record_failure=?,record_at=NOW(6)
						WHERE id=? AND `+convV1Eligible, code, row.ID); err != nil {
						return schedule.Failed, err
					}
				}
			}
			outcome = schedule.Worked
		}
		state.after = row.ID
	}
	if len(batch) < convV1Batch {
		state.after = ""
	}
	return outcome, nil
}

func cleanAbandonedConvV1(ctx context.Context, db *sql.DB, until time.Time) (bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT session_id FROM conv_streams WHERE session_id LIKE 'v1c:%'
		AND (state='deleted' OR (state='converting' AND updated_at < NOW(6)-INTERVAL 1 HOUR))
		ORDER BY session_id LIMIT ?`, convV1Batch)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return false, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	var worked bool
	var failures []error
	for _, id := range ids {
		if !time.Now().Before(until) {
			break
		}
		err := func() error {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			err = reapAbandonedConvV1Stage(ctx, tx, id)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			worked = true
			return nil
		}()
		if err != nil {
			failures = append(failures, fmt.Errorf("reap conversion stage %q: %w", id, err))
		}
	}
	return worked, errors.Join(failures...)
}

func reapAbandonedConvV1Stage(ctx context.Context, tx *sql.Tx, id string) error {
	var state string
	var expired bool
	err := tx.QueryRowContext(ctx, `SELECT state, updated_at < NOW(6)-INTERVAL 1 HOUR
		FROM conv_streams WHERE session_id=? FOR UPDATE SKIP LOCKED`, id).Scan(&state, &expired)
	if err != nil {
		return err
	}
	if state != convDeleted && (state != convConverting || !expired) {
		return sql.ErrNoRows
	}
	return deleteConvV1Stage(ctx, tx, id)
}

func deleteConvV1Stage(ctx context.Context, tx *sql.Tx, id string) error {
	var state string
	err := tx.QueryRowContext(ctx, `SELECT state FROM conv_streams WHERE session_id=? FOR UPDATE`, id).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// compat: T-07
	if state != convConverting && state != convDeleted {
		return errors.New("staging stream has unexpected state")
	}
	for _, table := range []string{"conv_items", "conv_paths", "conv_hides", "conv_streams"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE session_id=?`, id); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) convertConvV1Record(ctx context.Context, db *sql.DB, row SessionArchive, beforeSwitch func() error) (string, error) {
	if utf8.RuneCountInString(row.ID) > 187 {
		return "v1c_refused", errors.New("archive ID exceeds staging column width")
	}
	rec, err := a.loadSessionRecord(ctx, row)
	if err != nil {
		var decode recordDecodeError
		if errors.As(err, &decode) {
			return "v1c_decode", err
		}
		return "v1c_read", err
	}
	if rec.Schema != wire.ConvRecordSchema || rec.Version != 1 || rec.SessionID != row.SessionID {
		return "v1c_decode", errors.New("record schema, version or session ID mismatch")
	}
	current, err := a.convStore.stream(ctx, row.SessionID)
	if err == nil {
		if current.State == convSealed || current.State == convArchived {
			return "", nil
		}
		return "v1c_stream_exists", errors.New("conversation stream already exists")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "v1c_publish", err
	}
	if rec.EndedAt == 0 {
		rec.EndedAt = row.ArchivedAt.UnixMilli()
	}
	items, err := prepareConvV1Items(rec.Items)
	if err != nil {
		return "v1c_decode", err
	}
	stage := v1cStagingID(row.ID)
	if err := writeConvV1Stage(ctx, db, stage, row, rec, items); err != nil {
		switch {
		case errors.Is(err, errConvV1Ineligible):
			return "v1c_refused", err
		case errors.Is(err, errConvV1Busy):
			return "v1c_busy", err
		default:
			return "v1c_publish", err
		}
	}
	if beforeSwitch != nil {
		if err := beforeSwitch(); err != nil {
			return "v1c_publish", err
		}
	}
	if code, err := switchConvV1Stage(ctx, db, stage, row); err != nil {
		return code, err
	}
	for ctx.Err() == nil {
		s, err := a.convStore.stream(ctx, row.SessionID)
		if err != nil || s.State != convSealed {
			break
		}
		outcome, err := a.archiveSealedConv(ctx, s)
		if err != nil {
			a.log.Warn("v1 conversation awaits archive publication", zap.String("archive", row.ID), zap.String("detail", redact.SafeRequestError(err)))
			break
		}
		if outcome != schedule.Worked {
			break
		}
	}
	return "", nil
}

// prepareConvV1Items normalizes a v1 record deterministically. Empty IDs get
// "v1:<position>"; for a repeated ID the highest Ver wins (the later one on a
// tie). Sequences are kept when they are all positive and strictly increasing
// (gaps allowed); otherwise the items are renumbered 1..N in array order. The
// display order always follows the v1 array.
func prepareConvV1Items(items []wire.ConvItem) ([]convStoredItem, error) {
	normalized := make([]wire.ConvItem, len(items))
	winner := make(map[string]int, len(items))
	for i, item := range items {
		if item.ID == "" {
			item.ID = "v1:" + strconv.FormatInt(int64(i+1), 10)
		}
		if item.Ver <= 0 {
			item.Ver = 1
		}
		normalized[i] = item
		if best, ok := winner[item.ID]; !ok || item.Ver >= normalized[best].Ver {
			winner[item.ID] = i
		}
	}
	kept := normalized[:0:0]
	increasing := true
	for i, item := range normalized {
		if winner[item.ID] != i {
			continue
		}
		if item.Seq <= 0 || len(kept) > 0 && item.Seq <= kept[len(kept)-1].Seq {
			increasing = false
		}
		kept = append(kept, item)
	}
	if !increasing {
		for i := range kept {
			kept[i].Seq = int64(i + 1)
		}
	}
	prepared := make([]convStoredItem, 0, len(kept))
	var navOff int64
	for _, item := range kept {
		var paths []string
		for _, attachment := range item.Attachments {
			paths = append(paths, attachment.Path)
		}
		for _, embed := range item.Embeds {
			if embed.Kind == "file" {
				paths = append(paths, embed.Path)
			}
		}
		for _, change := range item.Changes {
			paths = append(paths, change.Path)
		}
		if item.Image != nil {
			paths = append(paths, item.Image.Path)
		}
		it, code, err := prepareConvItem(wire.ConvIngestItem{Item: item, Paths: paths}, 0)
		if err != nil {
			return nil, err
		}
		if code != "" {
			return nil, fmt.Errorf("legacy item could not be encoded: %s", code)
		}
		it.NavOff = navOff
		navOff += convproj.NavWeight(&item)
		prepared = append(prepared, it)
	}
	return prepared, nil
}

func writeConvV1Stage(ctx context.Context, db *sql.DB, stage string, row SessionArchive, rec wire.ConvRecord, items []convStoredItem) (err error) {
	defer func() {
		if isMySQLErrorNumber(err, 1213) || isMySQLErrorNumber(err, 1205) {
			err = fmt.Errorf("%w: %w", errConvV1Busy, err)
		}
	}()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := deleteConvV1Stage(ctx, tx, stage); err != nil {
		return err
	}
	meta, err := json.Marshal(convStoreMeta{Title: row.Title, Workspace: row.Workspace, AgentVersion: rec.AgentVersion,
		StartedAt: rec.StartedAt, EndedAt: rec.EndedAt, Outcome: rec.Outcome, Complete: rec.Complete, Counts: rec.Counts})
	if err != nil {
		return err
	}
	var navTotal, lastSeq int64
	if n := len(items); n > 0 {
		navTotal = items[n-1].NavOff + convproj.NavWeight(&items[n-1].Item)
		lastSeq = items[n-1].Item.Seq
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO conv_streams
		(session_id,owner,machine_id,vendor,state,max_seq,through_seq,meta_json,nav_total,ended_at,updated_at)
		VALUES (?,?,?,?,'converting',?,?,?,?,?,NOW(6))`, stage, row.AccountID, row.MachineID, row.Vendor,
		lastSeq, lastSeq, meta, navTotal, time.UnixMilli(rec.EndedAt).UTC())
	if err != nil {
		return err
	}
	// compat: T-07
	// Insert the stream before locking the archive. The insert can wait on a
	// purge transaction that holds the staging gap and still needs the archive.
	var id string
	err = tx.QueryRowContext(ctx, `SELECT id FROM session_archives WHERE id=? AND account_id=? AND session_id=? AND `+convV1Eligible+` FOR SHARE`,
		row.ID, row.AccountID, row.SessionID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return errConvV1Ineligible
	}
	if err != nil {
		return err
	}
	writer := mysqlConvTx{ctx: ctx, tx: tx, stream: &convStoredStream{ID: stage}}
	for _, it := range items {
		if err := writer.writeItem(it); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func switchConvV1Stage(ctx context.Context, db *sql.DB, stage string, row SessionArchive) (code string, err error) {
	defer func() {
		if isMySQLErrorNumber(err, 1213) || isMySQLErrorNumber(err, 1205) {
			code = "v1c_busy"
		}
	}()
	conn, err := db.Conn(ctx)
	if err != nil {
		return "v1c_publish", err
	}
	defer conn.Close()
	defer func() { _ = conn.Raw(func(any) error { return driver.ErrBadConn }) }()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return "v1c_publish", err
	}
	defer func() { _ = tx.Rollback() }()
	refuse := func(code, reason string) (string, error) {
		if err := deleteConvV1Stage(ctx, tx, stage); err != nil {
			return "v1c_publish", err
		}
		if err := tx.Commit(); err != nil {
			return "v1c_publish", err
		}
		return code, errors.New(reason)
	}
	if err := storageFileLock(ctx, tx, row.AccountID); err != nil {
		return "v1c_publish", err
	}
	// compat: T-07
	if _, err := tx.ExecContext(ctx, `SET SESSION innodb_lock_wait_timeout=?`, convV1SwitchLockWait); err != nil {
		return "v1c_publish", err
	}
	// Lock both stream IDs before the archive. Keep the first consistent read
	// for the ticket check so its snapshot includes changes made under L.
	rows, err := tx.QueryContext(ctx, `SELECT session_id,state FROM conv_streams WHERE session_id IN (?,?) ORDER BY session_id FOR UPDATE`,
		row.SessionID, stage)
	if err != nil {
		return "v1c_publish", err
	}
	var id, state, stageState string
	var realExists bool
	for rows.Next() {
		if err = rows.Scan(&id, &state); err != nil {
			break
		}
		if id == row.SessionID {
			realExists = true
		} else {
			stageState = state
		}
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return "v1c_publish", err
	}
	if realExists {
		return refuse("v1c_stream_exists", "conversation data already exists under the real session ID")
	}
	if stageState != convConverting {
		return refuse("v1c_refused", "conversion staging stream is unavailable")
	}
	for _, table := range []string{"conv_items", "conv_paths", "conv_hides", "conv_archive_parts", "conv_blobs"} {
		err := tx.QueryRowContext(ctx, `SELECT session_id FROM `+table+` WHERE session_id=? LIMIT 1 FOR UPDATE`, row.SessionID).Scan(&id)
		if err == nil {
			return refuse("v1c_stream_exists", "conversation data already exists under the real session ID")
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "v1c_publish", err
		}
	}
	err = tx.QueryRowContext(ctx, `SELECT id FROM session_archives WHERE id=? AND account_id=? AND session_id=? AND `+convV1Eligible+` FOR UPDATE`,
		row.ID, row.AccountID, row.SessionID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return refuse("v1c_refused", "archive changed before conversion")
	}
	if err != nil {
		return "v1c_publish", err
	}
	err = tx.QueryRowContext(ctx, `SELECT id FROM session_archives WHERE account_id=? AND session_id=? AND status='archived'
		ORDER BY archived_at DESC,id DESC LIMIT 1 FOR UPDATE`, row.AccountID, row.SessionID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && id != row.ID {
		return refuse("v1c_refused", "archive is no longer current")
	}
	if err != nil {
		return "v1c_publish", err
	}
	pending, err := convV1PurgePendingTx(ctx, tx, row.AccountID, row.SessionID)
	if err != nil {
		return "v1c_publish", err
	}
	if pending {
		return refuse("v1c_refused", "purge ticket still covers the conversation")
	}
	renameError := func(err error) (string, error) {
		if isMySQLErrorNumber(err, 1062) {
			return "v1c_busy", err
		}
		return "v1c_publish", err
	}
	for _, table := range []string{"conv_items", "conv_paths"} {
		if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET session_id=? WHERE session_id=?`, row.SessionID, stage); err != nil {
			return renameError(err)
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE conv_streams SET session_id=?,state='sealed',updated_at=NOW(6)
		WHERE session_id=? AND state='converting'`, row.SessionID, stage)
	if err := requireV1ConversionRow(result, err); err != nil {
		return renameError(err)
	}
	if err := tx.Commit(); err != nil {
		return "v1c_publish", err
	}
	return "", nil
}

// compat: T-07
func convV1PurgePendingTx(ctx context.Context, tx *sql.Tx, owner, session string) (bool, error) {
	ids, err := purgeTicketArchivesNamingSessionTx(ctx, tx, owner, session)
	if err != nil || len(ids) == 0 {
		return false, err
	}
	in, args := archiveIDPlaceholders(ids)
	var pending bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM session_archives WHERE account_id=? AND id IN (`+in+`) AND state<>'purged')`,
		append([]any{owner}, args...)...).Scan(&pending)
	return pending, err
}

func requireV1ConversionRow(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("conversion affected %d rows (expected one): %v", n, err)
	}
	return nil
}
