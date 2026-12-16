package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/wire"
)

type mysqlConvStore struct{ db *sql.DB }

func init() {
	for _, table := range []string{"conv_streams", "conv_items", "conv_hides", "conv_blobs", "conv_paths", "conv_archive_parts"} {
		retention := agenttext.T(agenttext.ZH, "history.store_retention", nil)
		var refs []dbpolicy.CrossRef
		if table == "conv_items" {
			retention = agenttext.T(agenttext.ZH, "history.store_items_retention", nil)
		}
		if table == "conv_archive_parts" || table == "conv_blobs" {
			retention = agenttext.T(agenttext.ZH, "history.store_objects_retention", nil)
		}
		if table == "conv_streams" || table == "conv_archive_parts" || table == "conv_blobs" {
			refs = append(refs, dbpolicy.CrossRef{File: "storage_files_archive_batch.go", Kind: dbpolicy.CrossRead,
				Note: agenttext.T(agenttext.ZH, "history.store_purge_preview", nil)})
		}
		if table == "conv_streams" {
			refs = append(refs,
				dbpolicy.CrossRef{File: "storage_files_worker.go", Kind: dbpolicy.CrossPurge, Note: agenttext.T(agenttext.ZH, "history.store_purge_lock", nil)},
				dbpolicy.CrossRef{File: "storage_archive_shared_keys.go", Kind: dbpolicy.CrossPurge, Note: agenttext.T(agenttext.ZH, "history.store_purge_refs", nil)})
		}
		dbpolicy.Register(dbpolicy.Table{Name: table, Class: dbpolicy.Direct, Home: "cl", Reason: dbpolicy.Journal,
			Note: agenttext.T(agenttext.ZH, "history.store_policy", nil), Retention: retention, CrossCut: refs})
	}
}

const convStreamColumns = `session_id,owner,machine_id,vendor,state,gen,through_seq,max_seq,
	cursor_json,support_json,meta_json,nav_total,archived_through,pruned_through,ended_at`

func scanConvStream(row interface{ Scan(...any) error }) (convStoredStream, error) {
	var s convStoredStream
	var cursor, support, meta []byte
	err := row.Scan(&s.ID, &s.Owner, &s.Machine, &s.Vendor, &s.State, &s.Gen, &s.Through, &s.MaxSeq,
		&cursor, &support, &meta, &s.NavTotal, &s.ArchivedThrough, &s.PrunedThrough, &s.EndedAt)
	if err != nil {
		return s, err
	}
	for _, field := range []struct {
		raw  []byte
		dest any
	}{{cursor, &s.Cursor}, {support, &s.Support}, {meta, &s.Meta}} {
		if len(field.raw) > 0 {
			if err := json.Unmarshal(field.raw, field.dest); err != nil {
				return s, err
			}
		}
	}
	return s, nil
}

func (m mysqlConvStore) stream(ctx context.Context, id string) (convStoredStream, error) {
	return scanConvStream(m.db.QueryRowContext(ctx, `SELECT `+convStreamColumns+` FROM conv_streams WHERE session_id=?`, id))
}

func lockConvStream(ctx context.Context, tx *sql.Tx, id string) (convStoredStream, error) {
	return scanConvStream(tx.QueryRowContext(ctx, `SELECT `+convStreamColumns+` FROM conv_streams WHERE session_id=? FOR UPDATE`, id))
}

func saveConvStream(ctx context.Context, tx *sql.Tx, s convStoredStream) error {
	cursor, err := json.Marshal(s.Cursor)
	if err != nil {
		return err
	}
	support, err := json.Marshal(s.Support)
	if err != nil {
		return err
	}
	meta, err := json.Marshal(s.Meta)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE conv_streams SET state=?,gen=?,through_seq=?,max_seq=?,cursor_json=?,
		support_json=?,meta_json=?,nav_total=?,archived_through=?,pruned_through=?,ended_at=?,updated_at=NOW(6)
		WHERE session_id=?`, s.State, s.Gen, s.Through, s.MaxSeq, cursor, support, meta, s.NavTotal,
		s.ArchivedThrough, s.PrunedThrough, s.EndedAt, s.ID)
	return err
}

func (m mysqlConvStore) open(ctx context.Context, initial convStoredStream, req wire.ConvStreamOpen) (wire.ConvStreamState, error) {
	out := wire.ConvStreamState{SessionID: req.SessionID}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()
	if !req.Existing && initial.ID != "" && req.CommittedAfterSeq == 0 {
		meta, err := json.Marshal(initial.Meta)
		if err != nil {
			return out, err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO conv_streams(session_id,owner,machine_id,vendor,state,meta_json,updated_at)
			SELECT id,?,?,?,?,?,NOW(6) FROM sessions WHERE id=? AND machine_id=?
			ON DUPLICATE KEY UPDATE session_id=conv_streams.session_id`,
			initial.Owner, initial.Machine, initial.Vendor, initial.State, meta, initial.ID, initial.Machine)
		if err != nil {
			return out, err
		}
	}
	s, err := lockConvStream(ctx, tx, req.SessionID)
	if req.Existing && errors.Is(err, sql.ErrNoRows) {
		out.Code = "stream_absent"
		return out, nil
	}
	if errors.Is(err, sql.ErrNoRows) || err == nil && (s.Machine != initial.Machine || s.Owner != initial.Owner) {
		return out, errConvSessionUnknown
	}
	if err != nil {
		return out, err
	}
	out = openConvState(&s, req)
	if out.Code != "" {
		return out, nil
	}
	if s.State == convLive || s.State == convBackfilling {
		out.Committed, out.More, err = committedConvItems(ctx, tx, s, req.CommittedAfterSeq)
		if err != nil {
			return out, err
		}
	}
	if !req.Existing && req.CommittedAfterSeq == 0 {
		if err := saveConvStream(ctx, tx, s); err != nil {
			return out, err
		}
	}
	return out, tx.Commit()
}

func committedConvItems(ctx context.Context, tx *sql.Tx, s convStoredStream, after int64) ([]wire.ConvSeqID, bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT seq,id_hash,ver FROM conv_items
		WHERE session_id=? AND gen=? AND seq>? ORDER BY seq LIMIT ?`,
		s.ID, s.Gen, after, convCommittedPage+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var ids []wire.ConvSeqID
	for rows.Next() {
		var id wire.ConvSeqID
		if err := rows.Scan(&id.Seq, &id.IDHash, &id.Ver); err != nil {
			return nil, false, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	more := len(ids) > convCommittedPage
	if more {
		ids = ids[:convCommittedPage]
	}
	return ids, more, nil
}

const convVendorCodex = "codex"

func (m mysqlConvStore) apply(ctx context.Context, machine string, req wire.ConvIngest) (convIngestResult, error) {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return convIngestResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	s, err := lockConvStream(ctx, tx, req.SessionID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && s.Machine != machine {
		return convIngestResult{}, errConvSessionUnknown
	}
	if err != nil {
		return convIngestResult{}, err
	}
	apply := mysqlConvTx{ctx: ctx, tx: tx, stream: &s}
	out, err := applyConvIngest(&s, apply, req)
	if err != nil {
		return convIngestResult{}, err
	}
	if err := saveConvStream(ctx, tx, s); err != nil {
		return convIngestResult{}, err
	}
	return out, tx.Commit()
}

type mysqlConvTx struct {
	ctx    context.Context
	tx     *sql.Tx
	stream *convStoredStream
}

func (m mysqlConvTx) itemKey(seq int64) (convItemKey, error) {
	var key convItemKey
	err := m.tx.QueryRowContext(m.ctx, `SELECT seq,ver,gen,id_hash,body_hash FROM conv_items WHERE session_id=? AND seq=?`, m.stream.ID, seq).
		Scan(&key.Seq, &key.Ver, &key.Gen, &key.IDHash, &key.BodyHash)
	return key, err
}

func (m mysqlConvTx) itemSequence(gen int, idHash string) (int64, error) {
	var seq int64
	err := m.tx.QueryRowContext(m.ctx, `SELECT seq FROM conv_items WHERE session_id=? AND gen=? AND id_hash=?`, m.stream.ID, gen, idHash).Scan(&seq)
	return seq, err
}

func (m mysqlConvTx) writeLiveForkHide(src wire.ConvSrc, gen int, through int64) (wire.ConvSeqRange, error) {
	span := wire.ConvSeqRange{To: through}
	err := m.tx.QueryRowContext(m.ctx, `SELECT COALESCE(MIN(seq),0) FROM conv_items
		WHERE session_id=? AND gen=? AND src_file=? AND src_pos>=?`, m.stream.ID, gen, src.File, src.Pos).Scan(&span.From)
	if err != nil || span.From == 0 {
		return span, err
	}
	return span, m.writeHide(span, gen)
}

func (m mysqlConvTx) writeItem(it convStoredItem) error {
	var nav []byte
	if it.Nav != nil {
		var err error
		nav, err = json.Marshal(it.Nav)
		if err != nil {
			return err
		}
	}
	_, err := m.tx.ExecContext(m.ctx, `INSERT INTO conv_items
		(session_id,seq,gen,id_hash,ver,kind,src_file,src_pos,nav_off,nav_json,body_hash,body)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE ver=VALUES(ver),kind=VALUES(kind),nav_json=VALUES(nav_json),body_hash=VALUES(body_hash),body=VALUES(body)`,
		m.stream.ID, it.Item.Seq, it.Gen, it.IDHash, it.Item.Ver, it.Item.Kind, it.Src.File, it.Src.Pos,
		it.NavOff, nav, it.BodyHash, it.Body)
	if err != nil {
		return err
	}
	for _, path := range it.Paths {
		if path == "" {
			continue
		}
		if _, err := m.tx.ExecContext(m.ctx, `INSERT INTO conv_paths(session_id,path_hash) VALUES (?,?)
			ON DUPLICATE KEY UPDATE path_hash=VALUES(path_hash)`, m.stream.ID, sha256Hex([]byte(path))); err != nil {
			return err
		}
	}
	return nil
}

func (m mysqlConvTx) writeHide(span wire.ConvSeqRange, gen int) error {
	_, err := m.tx.ExecContext(m.ctx, `INSERT INTO conv_hides(session_id,from_seq,to_seq,gen,created_at)
		VALUES (?,?,?,?,NOW(6)) ON DUPLICATE KEY UPDATE from_seq=VALUES(from_seq)`,
		m.stream.ID, span.From, span.To, gen)
	return err
}

func (m mysqlConvTx) bumpStatePending() error {
	_, err := m.tx.ExecContext(m.ctx, `UPDATE session_archives SET record_state='pending'
		WHERE session_id=? AND account_id=? AND status='archived'
		ORDER BY archived_at DESC,id DESC LIMIT 1`, m.stream.ID, m.stream.Owner)
	return err
}

func (m mysqlConvStore) detach(ctx context.Context, machine string) error {
	_, err := m.db.ExecContext(ctx, `UPDATE conv_streams SET state='detached',updated_at=NOW(6)
		WHERE machine_id=? AND state IN ('live','backfilling')`, machine)
	return err
}

// The caller owns the stream row. A direct session deletion leaves the object
// keys for the same reaper that handles interrupted writes.
func deleteConvStreamTx(ctx context.Context, tx *sql.Tx, id string, objectsDeleted bool) error {
	for _, table := range []string{"conv_items", "conv_hides", "conv_paths"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE session_id=?`, id); err != nil {
			return err
		}
	}
	for _, table := range []string{"conv_archive_parts", "conv_blobs"} {
		query := `DELETE FROM ` + table + ` WHERE session_id=?`
		if !objectsDeleted {
			query = `UPDATE ` + table + ` SET state='writing', reserved_at=DATE_SUB(NOW(6),INTERVAL 2 HOUR) WHERE session_id=?`
		}
		if _, err := tx.ExecContext(ctx, query, id); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE conv_streams SET state='deleted', cursor_json=NULL, support_json=NULL,
		meta_json=NULL, updated_at=NOW(6) WHERE session_id=?`, id)
	return err
}

func (m mysqlConvStore) items(ctx context.Context, id string, after, before int64, limit int, newestFirst bool, kind string) ([]convStoredItem, error) {
	query := `SELECT seq,gen,id_hash,body_hash,src_file,src_pos,nav_off,nav_json,body FROM conv_items
		WHERE session_id=? AND seq>?`
	args := []any{id, after}
	if before > 0 {
		query += ` AND seq<?`
		args = append(args, before)
	}
	if kind != "" {
		query += ` AND kind=?`
		args = append(args, kind)
	}
	query += ` ORDER BY seq`
	if newestFirst {
		query += ` DESC`
	}
	query += ` LIMIT ?`
	args = append(args, limit)
	rows, err := m.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []convStoredItem
	for rows.Next() {
		var it convStoredItem
		var nav []byte
		if err := rows.Scan(&it.Item.Seq, &it.Gen, &it.IDHash, &it.BodyHash, &it.Src.File, &it.Src.Pos, &it.NavOff, &nav, &it.Body); err != nil {
			return nil, err
		}
		if len(nav) > 0 {
			if err := json.Unmarshal(nav, &it.Nav); err != nil {
				return nil, err
			}
			it.Nav.Off = it.NavOff
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (m mysqlConvStore) hides(ctx context.Context, id string, from, to int64) ([]wire.ConvSeqRange, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT from_seq,to_seq FROM conv_hides
		WHERE session_id=? AND to_seq>=? AND from_seq<=? ORDER BY from_seq,to_seq`, id, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hides []wire.ConvSeqRange
	for rows.Next() {
		var span wire.ConvSeqRange
		if err := rows.Scan(&span.From, &span.To); err != nil {
			return nil, err
		}
		hides = append(hides, span)
	}
	return hides, rows.Err()
}

func (m mysqlConvStore) nav(ctx context.Context, id string, since int64, limit int) ([]wire.ConvIndexEntry, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT nav_off,nav_json FROM conv_items
		WHERE session_id=? AND kind='user' AND seq>? AND nav_json IS NOT NULL ORDER BY seq LIMIT ?`, id, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []wire.ConvIndexEntry
	for rows.Next() {
		var off int64
		var raw []byte
		if err := rows.Scan(&off, &raw); err != nil {
			return nil, err
		}
		var entry wire.ConvIndexEntry
		if err := json.Unmarshal(raw, &entry); err != nil {
			return nil, err
		}
		entry.Off = off
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}
